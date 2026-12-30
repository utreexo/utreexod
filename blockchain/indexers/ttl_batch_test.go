// Copyright (c) 2026 The utreexo developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexers

import (
	"bytes"
	"crypto/sha256"
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/stretchr/testify/require"
	"github.com/utreexo/utreexo"
	"github.com/utreexo/utreexod/bip182"
	"github.com/utreexo/utreexod/bip183"
)

func initTTLFlatFile(t *testing.T, dataDir string) *FlatFileState {
	t.Helper()
	ff := NewFlatFileState()
	require.NoError(t, ff.Init(flatFilePath(dataDir, flatTTLsName), flatTTLsName))
	t.Cleanup(func() { _ = ff.Close() })
	return ff
}

// sequentialInitTTLStateRef is the original reference implementation of
// initTTLState used to verify parallel initTTLState bit-for-bit parity.
func sequentialInitTTLStateRef(t *testing.T, idx *FlatUtreexoProofIndex, height int32) *utreexo.Pollard {
	t.Helper()
	p := utreexo.NewAccumulator()

	emptyTTL := bip183.UtreexoTTL{}
	buf := bytes.NewBuffer(make([]byte, 0, emptyTTL.SerializeSize()))
	require.NoError(t, emptyTTL.Serialize(buf))
	rootHash := sha256.Sum256(buf.Bytes())
	require.NoError(t, p.Modify([]utreexo.Leaf{{Hash: rootHash}}, nil, utreexo.Proof{}))

	for h := int32(1); h <= height; h++ {
		ttls, err := idx.fetchTTLs(h)
		require.NoError(t, err)
		for i, ttl := range ttls {
			if ttl.DeathHeight > uint32(height) {
				ttls[i].DeathHeight = 0
				ttls[i].DeathBlkIndex = 0
			}
		}
		ttl := bip183.UtreexoTTL{BlockHeight: uint32(h), TTLs: ttls}
		b := bytes.NewBuffer(make([]byte, 0, ttl.SerializeSize()))
		require.NoError(t, ttl.Serialize(b))
		rh := sha256.Sum256(b.Bytes())
		require.NoError(t, p.Modify([]utreexo.Leaf{{Hash: rh}}, nil, utreexo.Proof{}))
	}
	return &p
}

// TestTTLBatchStraddleResumeAndSpoolParity exercises:
//   - Resuming from H0 > 0
//   - Block records straddling 16 MiB stripe boundaries
//   - Both hot-tail RAM hits and spool-to-disk paths (tailMaxParts=1 and tailMaxParts=0)
//   - Mid-catchup spool compaction triggered by a tiny maxSpoolDisk threshold
//   - Bit-for-bit file parity of ttls.dat and offset.dat against StoreData + writeTTLs
//   - Parallel initTTLState parity against sequential reference
func TestTTLBatchStraddleResumeAndSpoolParity(t *testing.T) {
	for _, tc := range []struct {
		name      string
		tailParts int
	}{
		{name: "hot_tail_1_stripe", tailParts: 1},
		{name: "direct_zero_tail", tailParts: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refDir := t.TempDir()
			batchDir := t.TempDir()

			refFF := initTTLFlatFile(t, refDir)
			batchFF := initTTLFlatFile(t, batchDir)

			// Seed heights 1..10 identically into both flat files so we test
			// resuming from H0 = 10 > 0.
			const h0 = int32(10)
			rng := rand.New(rand.NewSource(42))

			addCounts := make([]int32, 0, 80)
			// Heights 1..10: small initial blocks.
			for h := int32(1); h <= h0; h++ {
				n := 100 + h*7
				addCounts = append(addCounts, n)
				require.NoError(t, refFF.StoreData(h, make([]byte, int(n)*ttlSize)))
				require.NoError(t, batchFF.StoreData(h, make([]byte, int(n)*ttlSize)))
			}

			// Heights 11..70: large blocks (~500 KiB each, ~30 MiB total) so
			// multiple records straddle the 16 MiB stripe boundary and evict
			// partition 0 when tailParts == 1.
			const totalBlocks = int32(70)
			for h := h0 + 1; h <= totalBlocks; h++ {
				var n int32
				if h == 35 {
					n = 0 // empty block edge case
				} else {
					n = int32(60_000 + rng.Intn(10_000)) // ~480-560 KiB per block
				}
				addCounts = append(addCounts, n)
			}

			budget := ttlBudget{
				tailMaxParts:     tc.tailParts,
				spoolStageBudget: 4 << 10, // force frequent staging spills
				applyWorkers:     4,
				maxSpoolDisk:     2 << 10, // force mid-catchup compaction
			}
			w := newTTLBatchWriter(batchFF, batchDir, budget)
			t.Cleanup(func() { _ = w.Close() })

			type utxo struct {
				h   int32
				idx int32
			}
			var live []utxo
			for h := int32(1); h <= h0; h++ {
				for i := int32(0); i < addCounts[h-1]; i += 5 {
					live = append(live, utxo{h: h, idx: i})
				}
			}

			compactions := 0
			for h := h0 + 1; h <= totalBlocks; h++ {
				n := addCounts[h-1]
				require.NoError(t, refFF.StoreData(h, make([]byte, int(n)*ttlSize)))
				require.NoError(t, w.AppendEmptyBlocks(h, []int32{n}))

				// Sample newly created UTXOs (including boundary slots 0 and n-1).
				if n > 0 {
					live = append(live, utxo{h: h, idx: 0}, utxo{h: h, idx: n - 1})
					for k := 0; k < 40; k++ {
						live = append(live, utxo{h: h, idx: int32(rng.Intn(int(n)))})
					}
				}

				// Spend a mix of ancient (H <= 10, evicted partition 0) and fresh (hot tail) UTXOs.
				var createHeights []int32
				var createIndexes []int32
				var lds []bip182.LeafData
				spendN := 25
				if spendN > len(live) {
					spendN = len(live)
				}
				for k := 0; k < spendN; k++ {
					pick := rng.Intn(len(live))
					u := live[pick]
					live[pick] = live[len(live)-1]
					live = live[:len(live)-1]

					createHeights = append(createHeights, u.h)
					createIndexes = append(createIndexes, u.idx)
					lds = append(lds, bip182.LeafData{Height: u.h})
				}

				require.NoError(t, writeTTLs(h, createIndexes, lds, refFF))
				require.NoError(t, w.RecordSpends(h, createHeights, createIndexes))

				// Simulate window checkpoint boundaries every 20 blocks.
				if h == 30 || h == 50 {
					require.NoError(t, w.CheckpointSync())
					if w.NeedsCompaction() {
						require.NoError(t, w.MaterializeAll())
						compactions++
					}
				}
			}

			require.NoError(t, w.CheckpointSync())
			require.NoError(t, w.MaterializeAll())
			require.GreaterOrEqual(t, compactions, 1, "expected mid-catchup spool compaction")

			// Spool file must be removed after MaterializeAll.
			_, err := os.Stat(ttlSpoolFilePath(batchDir))
			require.True(t, os.IsNotExist(err))

			// Verify exact bit-for-bit equality of ttls.dat and offset.dat!
			refData, err := os.ReadFile(filepath.Join(flatFilePath(refDir, flatTTLsName), flatTTLsName+dataFileSuffix))
			require.NoError(t, err)
			gotData, err := os.ReadFile(filepath.Join(flatFilePath(batchDir, flatTTLsName), flatTTLsName+dataFileSuffix))
			require.NoError(t, err)
			require.Equal(t, refData, gotData, "ttls.dat byte mismatch")

			refOff, err := os.ReadFile(filepath.Join(flatFilePath(refDir, flatTTLsName), offsetFileName))
			require.NoError(t, err)
			gotOff, err := os.ReadFile(filepath.Join(flatFilePath(batchDir, flatTTLsName), offsetFileName))
			require.NoError(t, err)
			require.Equal(t, refOff, gotOff, "ttls offset.dat byte mismatch")

			// Verify parallel initTTLState matches sequential reference at multiple checkpoints.
			idx := &FlatUtreexoProofIndex{
				ttlState: *batchFF,
				config:   &UtreexoConfig{Params: &chaincfg.RegressionNetParams},
			}
			for _, cp := range []int32{0, 1, 10, 35, 50, totalBlocks} {
				wantP := sequentialInitTTLStateRef(t, idx, cp)
				gotP, err := idx.initTTLState(cp)
				require.NoError(t, err)
				require.Equal(t, wantP.NumLeaves, gotP.NumLeaves, "checkpoint %d NumLeaves", cp)
				require.Equal(t, wantP.GetRoots(), gotP.GetRoots(), "checkpoint %d Roots", cp)
			}
		})
	}
}

// TestTTLSpoolRecoveryTornCRCIdempotencyAndReorgImmunity verifies:
//   - Pre-checkpoint bytes in ttls.dat are untouched before MaterializeAll
//   - Torn/bad-CRC spool tail chunks are cleanly ignored on recovery
//   - Patches with deathHeight > tipHeight are filtered out (crash + reorg safety)
//   - Materialization + recovery is 100% idempotent
func TestTTLSpoolRecoveryTornCRCIdempotencyAndReorgImmunity(t *testing.T) {
	dataDir := t.TempDir()
	ff := initTTLFlatFile(t, dataDir)

	// Window 1: heights 1..10 committed cleanly at tipHeight = 10.
	budget := ttlBudget{
		tailMaxParts:     2,
		spoolStageBudget: 4 << 10,
		applyWorkers:     2,
		maxSpoolDisk:     1 << 30,
	}
	w := newTTLBatchWriter(ff, dataDir, budget)
	for h := int32(1); h <= 10; h++ {
		require.NoError(t, w.AppendEmptyBlocks(h, []int32{16}))
	}
	// Spend height 1 slot 0 at height 5 (inside Window 1 hot tail).
	require.NoError(t, w.RecordSpends(5, []int32{1}, []int32{0}))
	require.NoError(t, w.CheckpointSync())

	// Snapshot pre-Window-2 ttls.dat bytes for heights 1..10.
	ttlsPath := filepath.Join(flatFilePath(dataDir, flatTTLsName), flatTTLsName+dataFileSuffix)
	snapshotAt10, err := os.ReadFile(ttlsPath)
	require.NoError(t, err)

	// Window 2: heights 11..15, spending UTXOs from Window 1 (heights 2 and 3)
	// AND spending a UTXO from Window 2 (height 11).
	for h := int32(11); h <= 15; h++ {
		require.NoError(t, w.AppendEmptyBlocks(h, []int32{16}))
	}
	// Historical spends at deathHeight 12 (from height 2) and 14 (from height 3).
	require.NoError(t, w.RecordSpends(12, []int32{2}, []int32{3}))
	require.NoError(t, w.RecordSpends(14, []int32{3}, []int32{7}))
	// Hot-tail spend at deathHeight 15 (from height 11).
	require.NoError(t, w.RecordSpends(15, []int32{11}, []int32{2}))
	// CheckpointSync flushes tail (heights 11..15) and spills Window 2 historical
	// patches to spool, WITHOUT mutating bytes < committedFloorOff (heights 1..10)!
	require.NoError(t, w.CheckpointSync())
	require.NoError(t, w.Close())

	// Assert pre-checkpoint bytes [0..len(snapshotAt10)) in ttls.dat were NEVER mutated!
	afterWin2, err := os.ReadFile(ttlsPath)
	require.NoError(t, err)
	require.Equal(t, snapshotAt10, afterWin2[:len(snapshotAt10)],
		"pre-checkpoint ttls.dat bytes must not be mutated before MaterializeAll")

	// Append a valid chunk + a corrupt-CRC chunk + a torn trailing header to the spool.
	spoolPath := ttlSpoolFilePath(dataDir)
	origSpool, err := os.ReadFile(spoolPath)
	require.NoError(t, err)

	// Corrupt-CRC tail chunk targeting height 4 slot 0 with bogus deathHeight 99.
	badChunk := make([]byte, ttlSpoolChunkHdrSize+ttlSpoolRecSize)
	copy(badChunk[0:4], ttlSpoolMagic[:])
	badChunk[8] = 1 // count = 1
	badChunk[12] = 0xde
	badChunk[13] = 0xad
	corruptSpool := append(append([]byte(nil), origSpool...), badChunk...)
	corruptSpool = append(corruptSpool, []byte("UTTLpartial")...)

	// Scenario 1: Crash + Reorg back to tipHeight = 10!
	// Roll flatfile back to 10 (like consistentFlatFileState), leave corruptSpool in place.
	require.NoError(t, os.WriteFile(spoolPath, corruptSpool, 0o600))
	for h := int32(15); h > 10; h-- {
		require.NoError(t, ff.DisconnectBlock(h))
	}
	require.NoError(t, RecoverPendingTTLSpool(ff, dataDir, 10, 2))

	// Height 2 slot 3 (deathHeight=12 > 10) and height 3 slot 7 (deathHeight=14 > 10)
	// must remain 0 (unspent); height 1 slot 0 (deathHeight=5 <= 10) remains 5!
	h1, err := ff.FetchData(1)
	require.NoError(t, err)
	require.Equal(t, uint32(5), byteOrder.Uint32(h1[0:4]))

	h2, err := ff.FetchData(2)
	require.NoError(t, err)
	require.Equal(t, uint32(0), byteOrder.Uint32(h2[3*ttlSize:3*ttlSize+4]))

	h3, err := ff.FetchData(3)
	require.NoError(t, err)
	require.Equal(t, uint32(0), byteOrder.Uint32(h3[7*ttlSize:7*ttlSize+4]))

	// Scenario 2: Crash mid-materialization at tipHeight = 15 with corrupt tail.
	// Re-add heights 11..15, restore corruptSpool, run RecoverPendingTTLSpool TWICE
	// (simulating crash before unlink) and verify idempotency and exact result.
	for h := int32(11); h <= 15; h++ {
		require.NoError(t, ff.StoreData(h, make([]byte, 16*ttlSize)))
	}
	require.NoError(t, os.WriteFile(spoolPath, corruptSpool, 0o600))
	require.NoError(t, RecoverPendingTTLSpool(ff, dataDir, 15, 2))
	// Re-write spool and run again to prove idempotency.
	require.NoError(t, os.WriteFile(spoolPath, corruptSpool, 0o600))
	require.NoError(t, RecoverPendingTTLSpool(ff, dataDir, 15, 2))

	h2, err = ff.FetchData(2)
	require.NoError(t, err)
	require.Equal(t, uint32(12), byteOrder.Uint32(h2[3*ttlSize:3*ttlSize+4]))
	require.Equal(t, uint32(0), byteOrder.Uint32(h2[3*ttlSize+4:3*ttlSize+8]))

	h3, err = ff.FetchData(3)
	require.NoError(t, err)
	require.Equal(t, uint32(14), byteOrder.Uint32(h3[7*ttlSize:7*ttlSize+4]))

	// Height 4 slot 0 (from corrupt-CRC chunk) must NOT have been applied.
	h4, err := ff.FetchData(4)
	require.NoError(t, err)
	require.Equal(t, uint32(0), byteOrder.Uint32(h4[0:4]))

	// Spool must be deleted after recovery.
	_, err = os.Stat(spoolPath)
	require.True(t, os.IsNotExist(err))
}
