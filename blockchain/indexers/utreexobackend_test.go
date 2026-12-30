// Copyright (c) 2024 The utreexo developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexers

import (
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/stretchr/testify/require"
	"github.com/utreexo/utreexo/forest"
	"github.com/utreexo/utreexod/blockchain"
	"github.com/utreexo/utreexod/btcutil"
	"github.com/utreexo/utreexod/database"
	"github.com/utreexo/utreexod/txscript"
	"github.com/utreexo/utreexod/utreexoblock"
)

// TestFlatFlushBeforeMainDB checks that Flush reaches the main database when
// flat-file syncing succeeds, but stops before it when a flat-file sync fails.
// Both archive and pruned indexes must work; pruned indexes have fewer files.
func TestFlatFlushBeforeMainDB(t *testing.T) {
	modes := []struct {
		name   string
		pruned bool
	}{
		{name: "archive", pruned: false},
		{name: "pruned", pruned: true},
	}
	cases := []struct {
		name          string
		closeRootFile bool
	}{
		{name: "flat_files_sync_successfully", closeRootFile: false},
		{name: "flat_file_sync_fails", closeRootFile: true},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			for _, test := range cases {
				t.Run(test.name, func(t *testing.T) {
					// Record whether Flush reaches the main database. Return a
					// recognizable error to stop there: this test does not set up
					// the forest that Flush would otherwise persist next.
					stopAtMainDB := errors.New("stop after reaching the main database")
					mainDBFlushCalled := false
					flushMainDB := func() error {
						mainDBFlushCalled = true
						return stopAtMainDB
					}

					// Each case gets its own index and files.
					idx, err := NewFlatUtreexoProofIndex(mode.pruned,
						&chaincfg.MainNetParams, 0, t.TempDir(), flushMainDB)
					require.NoError(t, err)
					files := []*FlatFileState{
						&idx.undoState,
						&idx.rootsState,
					}
					if !mode.pruned {
						files = append(files, &idx.targetState, &idx.proofState,
							&idx.leafDataState, &idx.ttlState, &idx.proofStatsState)
					}
					t.Cleanup(func() {
						for _, file := range files {
							file.dataFile.Close()
							file.offsetFile.Close()
						}
					})

					// Syncing a closed file must fail. This simulates a storage
					// error before the main database can be flushed.
					if test.closeRootFile {
						require.NoError(t, idx.rootsState.dataFile.Close())
					}

					// Force a flush as if we had just connected a block.
					err = idx.Flush(chaincfg.MainNetParams.GenesisHash,
						blockchain.FlushRequired, true)

					if test.closeRootFile {
						require.Error(t, err)
						require.NotErrorIs(t, err, stopAtMainDB)
						require.False(t, mainDBFlushCalled,
							"a flat-file sync failure must stop the main database flush")
					} else {
						require.True(t, mainDBFlushCalled,
							"successful flat-file syncing must allow the main database flush")
						require.ErrorIs(t, err, stopAtMainDB)
					}
				})
			}
		})
	}
}

func TestReadConsistencyHash(t *testing.T) {
	dbPath := t.TempDir()
	f, err := forest.Open(dbPath)
	require.NoError(t, err)

	// Close with a known hash so it is persisted via the superblock.
	hash := chaincfg.MainNetParams.GenesisHash
	require.NoError(t, f.Close([32]byte(*hash)))

	// Reopen and read the hash back, mirroring how production callers
	// recover the consistency hash after a restart.
	f, err = forest.Open(dbPath)
	require.NoError(t, err)
	defer func() { _ = f.Close([32]byte(*hash)) }()

	gotBytes, err := f.ReadConsistencyHash()
	require.NoError(t, err)
	gotHash := chainhash.Hash(gotBytes)

	require.Equal(t, *hash, gotHash)
}

// TestFlatEpochPipelineCatchupParity builds a chain of 160 blocks (crossing the
// 128-block Manager.Init batch commit boundary) without indexes, then initializes
// BOTH FlatUtreexoProofIndex (which runs the 3-stage Preprocess -> forest.ApplyBatch
// -> Store epoch pipeline) and UtreexoProofIndex (single-block Prove + Modify) to
// catch up from genesis to height 160. Asserts identical roots and byte-identical
// canonical BIP-0181 proofs at every single height, plus clean disconnect/reorg!
func TestFlatEpochPipelineCatchupParity(t *testing.T) {
	params := regtestParams()
	db, dbPath, err := createDB(t)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })

	// Step 1: Build 160 blocks with spends (no indexes yet).
	chain, err := blockchain.New(&blockchain.Config{
		DB:               db,
		ChainParams:      &params,
		TimeSource:       blockchain.NewMedianTime(),
		SigCache:         txscript.NewSigCache(1000),
		UtxoCacheMaxSize: 10 * 1024 * 1024,
	})
	require.NoError(t, err)

	tip := btcutil.NewBlock(params.GenesisBlock)
	tip.SetHeight(0)
	var spendable []*blockchain.SpendableOut
	const numBlocks = 160
	for h := 1; h <= numBlocks; h++ {
		var toSpend []*blockchain.SpendableOut
		// Spend mature coinbase outputs once past coinbase maturity (100 blocks).
		if len(spendable) > 105 {
			toSpend = []*blockchain.SpendableOut{spendable[0]}
			spendable = spendable[1:]
		}
		var newSpends []*blockchain.SpendableOut
		tip, newSpends, err = blockchain.AddBlock(chain, tip, toSpend)
		require.NoError(t, err, "AddBlock height %d", h)
		spendable = append(spendable, newSpends...)
	}

	// Step 2: Catch up BOTH FlatUtreexoProofIndex (3-stage epoch pipeline) and
	// UtreexoProofIndex (single-block path) via Manager.Init!
	flatIdx, err := NewFlatUtreexoProofIndex(false, &params, 50<<20, dbPath, db.Flush)
	require.NoError(t, err)
	normIdx, err := NewUtreexoProofIndex(db, false, 50<<20, &params, dbPath, db.Flush)
	require.NoError(t, err)

	mgr := NewManager(db, []Indexer{flatIdx, normIdx})
	require.NoError(t, mgr.Init(chain, nil))
	t.Cleanup(func() {
		_ = flatIdx.CloseUtreexoState()
		_ = normIdx.CloseUtreexoState()
	})

	// Step 3: Verify identical roots and byte-identical proofs at EVERY height 1..160!
	for h := int32(1); h <= numBlocks; h++ {
		blkHash, err := chain.BlockHashByHeight(h)
		require.NoError(t, err)

		flatRoots, flatLeaves, err := flatIdx.FetchUtreexoState(h)
		require.NoError(t, err, "flat FetchUtreexoState height %d", h)

		var normRoots []*chainhash.Hash
		var normLeaves uint64
		err = db.View(func(dbTx database.Tx) error {
			var ferr error
			normRoots, normLeaves, ferr = normIdx.FetchUtreexoState(dbTx, blkHash)
			return ferr
		})
		require.NoError(t, err, "norm FetchUtreexoState height %d", h)

		require.Equal(t, normLeaves, flatLeaves, "numLeaves mismatch at height %d", h)
		require.Equal(t, normRoots, flatRoots, "roots mismatch at height %d", h)

		flatUD, err := flatIdx.FetchUtreexoProof(h)
		require.NoError(t, err, "flat FetchUtreexoProof height %d", h)
		normUD, err := normIdx.FetchUtreexoProof(blkHash)
		require.NoError(t, err, "norm FetchUtreexoProof height %d", h)

		require.Equal(t, normUD.AccProof.Targets, flatUD.AccProof.Targets, "targets mismatch at height %d", h)
		require.Equal(t, normUD.AccProof.Proof, flatUD.AccProof.Proof, "proof mismatch at height %d", h)
	}

	// Step 4: Disconnect the top 5 blocks (which include spends applied via ApplyBatch)
	// and verify both live forests unwind identically!
	for h := int32(numBlocks); h > numBlocks-5; h-- {
		blk, err := chain.BlockByHeight(h)
		require.NoError(t, err)
		stxos, err := chain.FetchSpendJournal(blk.Block)
		require.NoError(t, err)
		err = db.Update(func(dbTx database.Tx) error {
			if err := flatIdx.DisconnectBlock(dbTx, blk.Block, stxos); err != nil {
				return err
			}
			return normIdx.DisconnectBlock(dbTx, blk.Block, stxos)
		})
		require.NoError(t, err, "DisconnectBlock height %d", h)
		require.Equal(t, normIdx.utreexoState.state.GetNumLeaves(), flatIdx.utreexoState.state.GetNumLeaves(),
			"live numLeaves mismatch after disconnect height %d", h)
		require.Equal(t, normIdx.utreexoState.state.GetRoots(), flatIdx.utreexoState.state.GetRoots(),
			"live roots mismatch after disconnect height %d", h)
	}
}

// TestFlatPipelineFlushSyncsIndexerTip verifies that when FlushNeeded triggers
// during pipelined catch-up, Manager.Init drains the pipeline and commits the
// exact drained tip to LevelDB BEFORE FlushMainDB and forest.Flush run,
// preserving forest.savedHash <= LevelDB.indexerTip <= flatFiles.BestHeight()
// across multiple mid-catch-up flushes in both archival and pruned modes.
func TestFlatPipelineFlushSyncsIndexerTip(t *testing.T) {
	for _, pruned := range []bool{false, true} {
		name := "archival"
		if pruned {
			name = "pruned"
		}
		t.Run(name, func(t *testing.T) {
			params := regtestParams()
			db, dbPath, err := createDB(t)
			require.NoError(t, err)
			t.Cleanup(func() { db.Close() })

			chain, err := blockchain.New(&blockchain.Config{
				DB:               db,
				ChainParams:      &params,
				TimeSource:       blockchain.NewMedianTime(),
				SigCache:         txscript.NewSigCache(1000),
				UtxoCacheMaxSize: 10 * 1024 * 1024,
			})
			require.NoError(t, err)

			// Build 320 blocks so pruned mode crosses both multiple 128-block
			// batches and the trailing 288-block catchUpUndoStartHeight boundary.
			const numBlocks = int32(320)
			tip := btcutil.NewBlock(params.GenesisBlock)
			tip.SetHeight(0)
			var spendable []*blockchain.SpendableOut
			for h := int32(1); h <= numBlocks; h++ {
				var toSpend []*blockchain.SpendableOut
				if len(spendable) > 105 {
					toSpend = []*blockchain.SpendableOut{spendable[0]}
					spendable = spendable[1:]
				}
				var newSpends []*blockchain.SpendableOut
				tip, newSpends, err = blockchain.AddBlock(chain, tip, toSpend)
				require.NoError(t, err)
				spendable = append(spendable, newSpends...)
			}
			require.NoError(t, chain.FlushUtxoCache(blockchain.FlushRequired))

			var flatIdx *FlatUtreexoProofIndex
			var mainDBFlushes atomic.Int32
			flushMainDB := func() error {
				mainDBFlushes.Add(1)
				// At the moment FlushMainDB runs, LevelDB tip must already match
				// the drained StoredTip and flat files must cover it.
				var dbTipHash *chainhash.Hash
				var dbTipHeight int32
				err := db.View(func(dbTx database.Tx) error {
					var ferr error
					dbTipHash, dbTipHeight, ferr = dbFetchIndexerTip(dbTx, flatIdx.Key())
					return ferr
				})
				if err != nil {
					return err
				}
				storedHash, storedHeight, ok := flatIdx.StoredTip()
				if !ok {
					return errors.New("StoredTip not valid during FlushMainDB")
				}
				if dbTipHeight != storedHeight || !dbTipHash.IsEqual(&storedHash) {
					return errors.New("LevelDB tip does not match drained StoredTip during FlushMainDB")
				}
				if flatIdx.rootsState.BestHeight() < dbTipHeight {
					return errors.New("flat files behind LevelDB tip during FlushMainDB")
				}
				return db.Flush()
			}

			// Tiny 1024-byte memory budget and small epoch cap force multiple
			// epochs and mid-catchup FlushNeeded() triggers on this 320-block chain.
			flatIdx, err = NewFlatUtreexoProofIndex(pruned, &params, 1024, dbPath, flushMainDB)
			require.NoError(t, err)
			flatIdx.maxEpochBlocks = 64
			normIdx, err := NewUtreexoProofIndex(db, pruned, 50<<20, &params, dbPath, db.Flush)
			require.NoError(t, err)

			mgr := NewManager(db, []Indexer{flatIdx, normIdx})
			require.NoError(t, mgr.Init(chain, nil))
			t.Cleanup(func() {
				_ = flatIdx.CloseUtreexoState()
				_ = normIdx.CloseUtreexoState()
			})

			// Must have triggered at least one mid-catchup flush in addition to final flush.
			require.GreaterOrEqual(t, mainDBFlushes.Load(), int32(2))

			// Verify parity with UtreexoProofIndex and consistency hash at tip.
			require.Equal(t, normIdx.utreexoState.state.GetNumLeaves(), flatIdx.utreexoState.state.GetNumLeaves())
			require.Equal(t, normIdx.utreexoState.state.GetRoots(), flatIdx.utreexoState.state.GetRoots())

			savedBytes, err := flatIdx.utreexoState.state.ReadConsistencyHash()
			require.NoError(t, err)
			tipHash := chain.BestSnapshot().Hash
			require.Equal(t, tipHash[:], savedBytes[:])

			if pruned {
				undoStart := numBlocks - (prunedUndoBlockWindow - 1)
				for h := int32(1); h < undoStart; h++ {
					_, _, err := flatIdx.fetchUndoBlock(h)
					require.Error(t, err, "height %d before pruned undo window should be placeholder", h)
				}
				for h := undoStart; h <= numBlocks; h++ {
					_, _, err := flatIdx.fetchUndoBlock(h)
					require.NoError(t, err, "height %d in pruned undo window should have real undo block", h)
				}
			}
		})
	}
}

// interruptAtHeightIndexer is a tiny sibling indexer that closes an interrupt
// channel once it connects triggerHeight, allowing deterministic mid-catchup
// interrupt testing alongside FlatUtreexoProofIndex.
type interruptAtHeightIndexer struct {
	*CfIndex
	triggerHeight int32
	interrupt     chan struct{}
	closed        bool
}

func (idx *interruptAtHeightIndexer) ConnectBlock(dbTx database.Tx, block *btcutil.Block,
	stxos []blockchain.SpentTxOut) error {
	if err := idx.CfIndex.ConnectBlock(dbTx, block, stxos); err != nil {
		return err
	}
	if !idx.closed && block.Height() >= idx.triggerHeight {
		idx.closed = true
		close(idx.interrupt)
	}
	return nil
}

// TestFlatPipelineInterruptAndLaggingRecovery interrupts pipelined catch-up
// midway, simulates a lagging LevelDB tip (behind flat files) after an unclean
// crash, and verifies clean resume and full root/proof parity with a reference
// synchronous indexer.
func TestFlatPipelineInterruptAndLaggingRecovery(t *testing.T) {
	params := regtestParams()
	db, dbPath, err := createDB(t)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })

	chain, err := blockchain.New(&blockchain.Config{
		DB:               db,
		ChainParams:      &params,
		TimeSource:       blockchain.NewMedianTime(),
		SigCache:         txscript.NewSigCache(1000),
		UtxoCacheMaxSize: 10 * 1024 * 1024,
	})
	require.NoError(t, err)

	const numBlocks = int32(280)
	tip := btcutil.NewBlock(params.GenesisBlock)
	tip.SetHeight(0)
	var spendable []*blockchain.SpendableOut
	for h := int32(1); h <= numBlocks; h++ {
		var toSpend []*blockchain.SpendableOut
		if len(spendable) > 105 {
			toSpend = []*blockchain.SpendableOut{spendable[0]}
			spendable = spendable[1:]
		}
		var newSpends []*blockchain.SpendableOut
		tip, newSpends, err = blockchain.AddBlock(chain, tip, toSpend)
		require.NoError(t, err)
		spendable = append(spendable, newSpends...)
	}
	require.NoError(t, chain.FlushUtxoCache(blockchain.FlushRequired))

	// Phase 1: Start catch-up and interrupt at height 175 (after 128-block batch).
	flatIdx1, err := NewFlatUtreexoProofIndex(false, &params, 50<<20, dbPath, db.Flush)
	require.NoError(t, err)
	interrupt := make(chan struct{})
	cfInterrupt := &interruptAtHeightIndexer{
		CfIndex:       NewCfIndex(db, &params),
		triggerHeight: 175,
		interrupt:     interrupt,
	}
	mgr1 := NewManager(db, []Indexer{flatIdx1, cfInterrupt})
	require.ErrorIs(t, mgr1.Init(chain, interrupt), errInterruptRequested)

	// After clean interrupt drain + flush, LevelDB tip and forest savedHash
	// must both be at height 175.
	h175, err := chain.BlockHashByHeight(175)
	require.NoError(t, err)
	var tipHash *chainhash.Hash
	var tipHeight int32
	require.NoError(t, db.View(func(dbTx database.Tx) error {
		var ferr error
		tipHash, tipHeight, ferr = dbFetchIndexerTip(dbTx, flatIdx1.Key())
		return ferr
	}))
	require.Equal(t, int32(175), tipHeight)
	require.Equal(t, h175, tipHash)
	savedBytes, err := flatIdx1.utreexoState.state.ReadConsistencyHash()
	require.NoError(t, err)
	require.Equal(t, h175[:], savedBytes[:])

	// Close the forest at its actual indexed tip (175), not chain tip (280).
	require.NoError(t, flatIdx1.utreexoState.state.Close([32]byte(*h175)))
	for _, ff := range []*FlatFileState{
		&flatIdx1.targetState, &flatIdx1.proofState,
		&flatIdx1.leafDataState, &flatIdx1.ttlState,
		&flatIdx1.undoState, &flatIdx1.proofStatsState, &flatIdx1.rootsState,
	} {
		require.NoError(t, ff.Close())
	}

	// Simulate an unclean crash where LevelDB's persisted indexerTip (120)
	// and forest checkpoint (empty/missing) lag behind flat files (175),
	// verifying consistentFlatFileState + initConsistentUtreexoState + catchup.
	h120, err := chain.BlockHashByHeight(120)
	require.NoError(t, err)
	require.NoError(t, db.Update(func(dbTx database.Tx) error {
		return dbPutIndexerTip(dbTx, flatIdx1.Key(), h120, 120)
	}))
	require.NoError(t, deleteUtreexoState(utreexoBasePath(flatIdx1.config)))

	// Phase 2: Resume catch-up to numBlocks alongside a reference UtreexoProofIndex
	// and verify bit-for-bit parity across all heights 1..numBlocks.
	flatIdx2, err := NewFlatUtreexoProofIndex(false, &params, 50<<20, dbPath, db.Flush)
	require.NoError(t, err)
	normIdx, err := NewUtreexoProofIndex(db, false, 50<<20, &params, dbPath, db.Flush)
	require.NoError(t, err)

	mgr2 := NewManager(db, []Indexer{flatIdx2, normIdx})
	require.NoError(t, mgr2.Init(chain, nil))
	t.Cleanup(func() {
		_ = flatIdx2.CloseUtreexoState()
		_ = normIdx.CloseUtreexoState()
	})

	require.Equal(t, normIdx.utreexoState.state.GetNumLeaves(), flatIdx2.utreexoState.state.GetNumLeaves())
	require.Equal(t, normIdx.utreexoState.state.GetRoots(), flatIdx2.utreexoState.state.GetRoots())
	for h := int32(1); h <= numBlocks; h++ {
		blkHash, err := chain.BlockHashByHeight(h)
		require.NoError(t, err)
		flatUD, err := flatIdx2.FetchUtreexoProof(h)
		require.NoError(t, err)
		normUD, err := normIdx.FetchUtreexoProof(blkHash)
		require.NoError(t, err)
		require.Equal(t, normUD.AccProof.Targets, flatUD.AccProof.Targets, "targets mismatch at height %d", h)
		require.Equal(t, normUD.AccProof.Proof, flatUD.AccProof.Proof, "proof mismatch at height %d", h)
	}
}

// TestFlatPipelineBatchedTTLCheckpoints verifies that epoch-sorted & coalesced
// writeTTLs in Stage 3 produce bit-for-bit identical per-height TTLs and
// mid-epoch/tip TTL checkpoint Pollards compared to synchronous ConnectBlock,
// including multi-spend blocks touching adjacent and non-adjacent creation slots.
func TestFlatPipelineBatchedTTLCheckpoints(t *testing.T) {
	params := regtestParams()
	db, dbPath, err := createDB(t)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })

	refDir := t.TempDir()
	refDB, err := createDBAt(t, refDir)
	require.NoError(t, err)
	t.Cleanup(func() { refDB.Close() })

	refIdx, err := NewFlatUtreexoProofIndex(false, &params, 50<<20, refDir, refDB.Flush)
	require.NoError(t, err)
	refChain, err := blockchain.New(&blockchain.Config{
		DB:               refDB,
		ChainParams:      &params,
		TimeSource:       blockchain.NewMedianTime(),
		SigCache:         txscript.NewSigCache(1000),
		UtxoCacheMaxSize: 10 * 1024 * 1024,
		IndexManager:     NewManager(refDB, []Indexer{refIdx}),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = refIdx.CloseUtreexoState() })

	chain, err := blockchain.New(&blockchain.Config{
		DB:               db,
		ChainParams:      &params,
		TimeSource:       blockchain.NewMedianTime(),
		SigCache:         txscript.NewSigCache(1000),
		UtxoCacheMaxSize: 10 * 1024 * 1024,
	})
	require.NoError(t, err)

	// Build 180 blocks with multi-UTXO spends (spending 1-3 outputs per block
	// once mature, exercising both coalesced adjacent and out-of-order TTL writes).
	const numBlocks = int32(180)
	tip := btcutil.NewBlock(params.GenesisBlock)
	tip.SetHeight(0)
	var spendable []*blockchain.SpendableOut
	for h := int32(1); h <= numBlocks; h++ {
		var toSpend []*blockchain.SpendableOut
		if len(spendable) > 106 {
			take := 2
			if h%3 == 0 && len(spendable) > 108 {
				take = 3
			}
			toSpend = append(toSpend, spendable[:take]...)
			spendable = spendable[take:]
		}
		var newSpends []*blockchain.SpendableOut
		tip, newSpends, err = blockchain.AddBlock(chain, tip, toSpend)
		require.NoError(t, err)
		_, _, err = refChain.ProcessBlock(&utreexoblock.Block{Block: tip}, blockchain.BFNone)
		require.NoError(t, err)
		spendable = append(spendable, newSpends...)
	}
	require.NoError(t, chain.FlushUtxoCache(blockchain.FlushRequired))

	flatIdx, err := NewFlatUtreexoProofIndex(false, &params, 50<<20, dbPath, db.Flush)
	require.NoError(t, err)
	mgr := NewManager(db, []Indexer{flatIdx})
	require.NoError(t, mgr.Init(chain, nil))
	t.Cleanup(func() { _ = flatIdx.CloseUtreexoState() })

	// Every height's TTL slice must match synchronous ConnectBlock bit-for-bit.
	for h := int32(1); h <= numBlocks; h++ {
		wantTTLs, err := refIdx.fetchTTLs(h)
		require.NoError(t, err)
		gotTTLs, err := flatIdx.fetchTTLs(h)
		require.NoError(t, err)
		require.Equal(t, wantTTLs, gotTTLs, "TTL mismatch at height %d", h)
	}

	// TTL checkpoint Pollards at mid-epoch and tip heights must match bit-for-bit.
	for _, cpHeight := range []int32{64, 128, 150, numBlocks} {
		wantP, err := refIdx.initTTLState(cpHeight)
		require.NoError(t, err)
		gotP, err := flatIdx.initTTLState(cpHeight)
		require.NoError(t, err)
		require.Equal(t, wantP.NumLeaves, gotP.NumLeaves, "TTL checkpoint NumLeaves mismatch at %d", cpHeight)
		require.Equal(t, wantP.GetRoots(), gotP.GetRoots(), "TTL checkpoint Roots mismatch at %d", cpHeight)
	}

	wantRoots, err := refIdx.FetchTTLRoots()
	require.NoError(t, err)
	gotRoots, err := flatIdx.FetchTTLRoots()
	require.NoError(t, err)
	require.Equal(t, wantRoots, gotRoots)
}

func createDBAt(t *testing.T, dir string) (database.DB, error) {
	t.Helper()
	return database.Create(testDbType, dir, blockDataNet)
}

// TestFlatCloseUtreexoStateAfterEarlyInterrupt verifies the CloseUtreexoState
// regression fix: after an early catch-up interrupt at height H < chain tip,
// CloseUtreexoState must stamp H (StoredTip), NOT chain.BestSnapshot().Hash,
// so restarting and resuming succeeds without an unrecoverable-state error.
func TestFlatCloseUtreexoStateAfterEarlyInterrupt(t *testing.T) {
	params := regtestParams()
	db, dbPath, err := createDB(t)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })

	chain, err := blockchain.New(&blockchain.Config{
		DB:               db,
		ChainParams:      &params,
		TimeSource:       blockchain.NewMedianTime(),
		SigCache:         txscript.NewSigCache(1000),
		UtxoCacheMaxSize: 10 * 1024 * 1024,
	})
	require.NoError(t, err)

	const numBlocks = int32(160)
	tip := btcutil.NewBlock(params.GenesisBlock)
	tip.SetHeight(0)
	var spendable []*blockchain.SpendableOut
	for h := int32(1); h <= numBlocks; h++ {
		var toSpend []*blockchain.SpendableOut
		if len(spendable) > 105 {
			toSpend = []*blockchain.SpendableOut{spendable[0]}
			spendable = spendable[1:]
		}
		var newSpends []*blockchain.SpendableOut
		tip, newSpends, err = blockchain.AddBlock(chain, tip, toSpend)
		require.NoError(t, err)
		spendable = append(spendable, newSpends...)
	}
	require.NoError(t, chain.FlushUtxoCache(blockchain.FlushRequired))

	// Close interrupt right after the first 40-block window commits via FlushMainDB.
	interrupt := make(chan struct{})
	var closed atomic.Bool
	flushMainDB := func() error {
		if err := db.Flush(); err != nil {
			return err
		}
		if closed.CompareAndSwap(false, true) {
			close(interrupt)
		}
		return nil
	}

	flatIdx1, err := NewFlatUtreexoProofIndex(false, &params, 1024, dbPath, flushMainDB)
	require.NoError(t, err)
	flatIdx1.maxEpochBlocks = 40

	mgr1 := NewManager(db, []Indexer{flatIdx1})
	require.ErrorIs(t, mgr1.Init(chain, interrupt), errInterruptRequested)

	// Call CloseUtreexoState() (which previously stamped chain.BestSnapshot().Hash!).
	require.NoError(t, flatIdx1.CloseUtreexoState())
	for _, ff := range []*FlatFileState{
		&flatIdx1.targetState, &flatIdx1.proofState,
		&flatIdx1.leafDataState, &flatIdx1.ttlState,
		&flatIdx1.undoState, &flatIdx1.proofStatsState, &flatIdx1.rootsState,
	} {
		require.NoError(t, ff.Close())
	}

	// Verify LevelDB tip is strictly below chain tip and forest savedHash matches it.
	var dbTipHash *chainhash.Hash
	var dbTipHeight int32
	require.NoError(t, db.View(func(dbTx database.Tx) error {
		var ferr error
		dbTipHash, dbTipHeight, ferr = dbFetchIndexerTip(dbTx, flatIdx1.Key())
		return ferr
	}))
	require.Greater(t, dbTipHeight, int32(0))
	require.Less(t, dbTipHeight, numBlocks)
	wantTipHash, err := chain.BlockHashByHeight(dbTipHeight)
	require.NoError(t, err)
	require.Equal(t, wantTipHash, dbTipHash)

	// Reopen forest directly to confirm CloseUtreexoState stamped dbTipHash (not chain tip!).
	fCheck, err := forest.Open(utreexoBasePath(flatIdx1.config))
	require.NoError(t, err)
	savedBytes, err := fCheck.ReadConsistencyHash()
	require.NoError(t, err)
	require.Equal(t, dbTipHash[:], savedBytes[:])
	require.NoError(t, fCheck.Close(savedBytes))

	// Restart and catch up to full tip: must NOT fail with savedHash > tipHeight!
	flatIdx2, err := NewFlatUtreexoProofIndex(false, &params, 1024, dbPath, db.Flush)
	require.NoError(t, err)
	flatIdx2.maxEpochBlocks = 40
	mgr2 := NewManager(db, []Indexer{flatIdx2})
	require.NoError(t, mgr2.Init(chain, nil))
	t.Cleanup(func() { _ = flatIdx2.CloseUtreexoState() })

	require.Equal(t, numBlocks, flatIdx2.rootsState.BestHeight())
	_, err = os.Stat(filepath.Join(utreexoBasePath(flatIdx2.config), "bulk_tmp"))
	require.True(t, os.IsNotExist(err), "bulk_tmp must be removed after catch-up")
}

// TestFlatSoloCatchUpRangeOverlappedAndLowMemory exercises the solo CatchUpRange
// overlapped super-window engine under tiny memory budgets (64B / 1024B) in both
// archival and pruned modes, asserting exact bit-for-bit flat-file parity with
// synchronous ConnectBlock, clean pruned trailing-288 undo transition, and zero
// leftover bulk_tmp files.
func TestFlatSoloCatchUpRangeOverlappedAndLowMemory(t *testing.T) {
	for _, tc := range []struct {
		name   string
		pruned bool
		maxMem int64
	}{
		{name: "archival_64B_mem", pruned: false, maxMem: 64},
		{name: "archival_1024B_mem", pruned: false, maxMem: 1024},
		{name: "pruned_1024B_mem", pruned: true, maxMem: 1024},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := regtestParams()
			db, dbPath, err := createDB(t)
			require.NoError(t, err)
			t.Cleanup(func() { db.Close() })

			refDir := t.TempDir()
			refDB, err := createDBAt(t, refDir)
			require.NoError(t, err)
			t.Cleanup(func() { refDB.Close() })

			refIdx, err := NewFlatUtreexoProofIndex(tc.pruned, &params, 50<<20, refDir, refDB.Flush)
			require.NoError(t, err)
			refChain, err := blockchain.New(&blockchain.Config{
				DB:               refDB,
				ChainParams:      &params,
				TimeSource:       blockchain.NewMedianTime(),
				SigCache:         txscript.NewSigCache(1000),
				UtxoCacheMaxSize: 10 * 1024 * 1024,
				IndexManager:     NewManager(refDB, []Indexer{refIdx}),
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = refIdx.CloseUtreexoState() })

			chain, err := blockchain.New(&blockchain.Config{
				DB:               db,
				ChainParams:      &params,
				TimeSource:       blockchain.NewMedianTime(),
				SigCache:         txscript.NewSigCache(1000),
				UtxoCacheMaxSize: 10 * 1024 * 1024,
			})
			require.NoError(t, err)

			// 330 blocks exercises multiple overlapped windows AND the pruned
			// 288-block trailing undo transition (bulk: 1..42, sync: 43..330).
			const numBlocks = int32(330)
			tip := btcutil.NewBlock(params.GenesisBlock)
			tip.SetHeight(0)
			var spendable []*blockchain.SpendableOut
			for h := int32(1); h <= numBlocks; h++ {
				var toSpend []*blockchain.SpendableOut
				if len(spendable) > 106 {
					toSpend = append(toSpend, spendable[:2]...)
					spendable = spendable[2:]
				}
				var newSpends []*blockchain.SpendableOut
				tip, newSpends, err = blockchain.AddBlock(chain, tip, toSpend)
				require.NoError(t, err)
				_, _, err = refChain.ProcessBlock(&utreexoblock.Block{Block: tip}, blockchain.BFNone)
				require.NoError(t, err)
				spendable = append(spendable, newSpends...)
			}
			require.NoError(t, chain.FlushUtxoCache(blockchain.FlushRequired))

			// Force multiple overlapped super-windows via maxEpochBlocks = 25.
			flatIdx, err := NewFlatUtreexoProofIndex(tc.pruned, &params, tc.maxMem, dbPath, db.Flush)
			require.NoError(t, err)
			flatIdx.maxEpochBlocks = 25

			mgr := NewManager(db, []Indexer{flatIdx})
			require.NoError(t, mgr.Init(chain, nil))
			t.Cleanup(func() { _ = flatIdx.CloseUtreexoState() })

			// bulk_tmp must be completely removed.
			_, err = os.Stat(filepath.Join(utreexoBasePath(flatIdx.config), "bulk_tmp"))
			require.True(t, os.IsNotExist(err))

			// Roots state and live forest must match synchronous reference.
			require.Equal(t, refIdx.utreexoState.state.GetNumLeaves(), flatIdx.utreexoState.state.GetNumLeaves())
			require.Equal(t, refIdx.utreexoState.state.GetRoots(), flatIdx.utreexoState.state.GetRoots())

			if !tc.pruned {
				// Exact bit-for-bit flat-file parity across all 6 per-height stores!
				for _, name := range []string{
					flatUtreexoProofName,
					flatUtreexoTargetName,
					flatUtreexoLeafDataName,
					flatTTLsName,
					flatUtreexoRootsName,
					flatUtreexoUndoName,
				} {
					wantData, err := os.ReadFile(filepath.Join(flatFilePath(refDir, name), name+dataFileSuffix))
					require.NoError(t, err)
					gotData, err := os.ReadFile(filepath.Join(flatFilePath(dbPath, name), name+dataFileSuffix))
					require.NoError(t, err)
					require.Equal(t, wantData, gotData, "%s.dat byte mismatch", name)

					wantOff, err := os.ReadFile(filepath.Join(flatFilePath(refDir, name), offsetFileName))
					require.NoError(t, err)
					gotOff, err := os.ReadFile(filepath.Join(flatFilePath(dbPath, name), offsetFileName))
					require.NoError(t, err)
					require.Equal(t, wantOff, gotOff, "%s offset.dat byte mismatch", name)
				}

				// Verify serving RPC/P2P paths work cleanly.
				tipHash := chain.BestSnapshot().Hash
				msgRoot, err := flatIdx.FetchMsgUtreexoRoot(&tipHash)
				require.NoError(t, err)
				refRoot, err := refIdx.FetchMsgUtreexoRoot(&tipHash)
				require.NoError(t, err)
				require.Equal(t, refRoot, msgRoot)

				gotTTLRoots, err := flatIdx.FetchTTLRoots()
				require.NoError(t, err)
				wantTTLRoots, err := refIdx.FetchTTLRoots()
				require.NoError(t, err)
				require.Equal(t, wantTTLRoots, gotTTLRoots)
			} else {
				// Pruned mode: verify roots_flat bit-for-bit parity, no archival dirs,
				// placeholder undos before undoStart, and real undos in trailing 288.
				wantRootsData, err := os.ReadFile(filepath.Join(flatFilePath(refDir, flatUtreexoRootsName), flatUtreexoRootsName+dataFileSuffix))
				require.NoError(t, err)
				gotRootsData, err := os.ReadFile(filepath.Join(flatFilePath(dbPath, flatUtreexoRootsName), flatUtreexoRootsName+dataFileSuffix))
				require.NoError(t, err)
				require.Equal(t, wantRootsData, gotRootsData)

				for _, name := range archivalFlatFileNames {
					_, err := os.Stat(flatFilePath(dbPath, name))
					require.True(t, os.IsNotExist(err), "pruned mode must not create %s", name)
				}

				undoStart := numBlocks - (prunedUndoBlockWindow - 1)
				for h := int32(1); h < undoStart; h++ {
					_, _, err := flatIdx.fetchUndoBlock(h)
					require.Error(t, err, "height %d should be placeholder undo", h)
				}
				for h := undoStart; h <= numBlocks; h++ {
					_, _, err := flatIdx.fetchUndoBlock(h)
					require.NoError(t, err, "height %d should have real undo", h)
				}
			}

			// Verify DisconnectBlock works cleanly on top 5 blocks!
			for h := numBlocks; h > numBlocks-5; h-- {
				blk, err := chain.BlockByHeight(h)
				require.NoError(t, err)
				stxos, err := chain.FetchSpendJournal(blk.Block)
				require.NoError(t, err)
				require.NoError(t, db.Update(func(dbTx database.Tx) error {
					return flatIdx.DisconnectBlock(dbTx, blk.Block, stxos)
				}))
				require.NoError(t, refDB.Update(func(dbTx database.Tx) error {
					return refIdx.DisconnectBlock(dbTx, blk.Block, stxos)
				}))
				require.Equal(t, refIdx.utreexoState.state.GetRoots(), flatIdx.utreexoState.state.GetRoots())
			}
		})
	}
}

// TestFlatCoIndexedCfIndexParityAndNoDeadlock verifies the deadlock-free
// co-indexed Manager.Init loop with CfIndex + FlatUtreexoProofIndex under a
// small memory budget forcing mid-catchup flushes, and checks exact parity with
// solo CatchUpRange.
func TestFlatCoIndexedCfIndexParityAndNoDeadlock(t *testing.T) {
	params := regtestParams()
	dbSolo, soloDir, err := createDB(t)
	require.NoError(t, err)
	t.Cleanup(func() { dbSolo.Close() })

	dbCo, coDir, err := createDB(t)
	require.NoError(t, err)
	t.Cleanup(func() { dbCo.Close() })

	soloChain, err := blockchain.New(&blockchain.Config{
		DB:               dbSolo,
		ChainParams:      &params,
		TimeSource:       blockchain.NewMedianTime(),
		SigCache:         txscript.NewSigCache(1000),
		UtxoCacheMaxSize: 10 * 1024 * 1024,
	})
	require.NoError(t, err)
	coChain, err := blockchain.New(&blockchain.Config{
		DB:               dbCo,
		ChainParams:      &params,
		TimeSource:       blockchain.NewMedianTime(),
		SigCache:         txscript.NewSigCache(1000),
		UtxoCacheMaxSize: 10 * 1024 * 1024,
	})
	require.NoError(t, err)

	const numBlocks = int32(200)
	tip := btcutil.NewBlock(params.GenesisBlock)
	tip.SetHeight(0)
	var spendable []*blockchain.SpendableOut
	for h := int32(1); h <= numBlocks; h++ {
		var toSpend []*blockchain.SpendableOut
		if len(spendable) > 105 {
			toSpend = []*blockchain.SpendableOut{spendable[0]}
			spendable = spendable[1:]
		}
		var newSpends []*blockchain.SpendableOut
		tip, newSpends, err = blockchain.AddBlock(soloChain, tip, toSpend)
		require.NoError(t, err)
		_, _, err = coChain.ProcessBlock(&utreexoblock.Block{Block: tip}, blockchain.BFNone)
		require.NoError(t, err)
		spendable = append(spendable, newSpends...)
	}
	require.NoError(t, soloChain.FlushUtxoCache(blockchain.FlushRequired))
	require.NoError(t, coChain.FlushUtxoCache(blockchain.FlushRequired))

	soloIdx, err := NewFlatUtreexoProofIndex(false, &params, 1024, soloDir, dbSolo.Flush)
	require.NoError(t, err)
	soloIdx.maxEpochBlocks = 40
	require.NoError(t, NewManager(dbSolo, []Indexer{soloIdx}).Init(soloChain, nil))
	t.Cleanup(func() { _ = soloIdx.CloseUtreexoState() })

	coFlatIdx, err := NewFlatUtreexoProofIndex(false, &params, 1024, coDir, dbCo.Flush)
	require.NoError(t, err)
	coFlatIdx.maxEpochBlocks = 40
	cfIdx := NewCfIndex(dbCo, &params)
	require.NoError(t, NewManager(dbCo, []Indexer{coFlatIdx, cfIdx}).Init(coChain, nil))
	t.Cleanup(func() { _ = coFlatIdx.CloseUtreexoState() })

	require.Equal(t, soloIdx.utreexoState.state.GetRoots(), coFlatIdx.utreexoState.state.GetRoots())
	for h := int32(1); h <= numBlocks; h++ {
		blkHash, err := coChain.BlockHashByHeight(h)
		require.NoError(t, err)
		filter, err := cfIdx.FilterByBlockHash(blkHash, 0)
		require.NoError(t, err)
		require.NotNil(t, filter)

		wantUD, err := soloIdx.FetchUtreexoProof(h)
		require.NoError(t, err)
		gotUD, err := coFlatIdx.FetchUtreexoProof(h)
		require.NoError(t, err)
		require.Equal(t, wantUD.AccProof, gotUD.AccProof, "proof mismatch at height %d", h)

		wantTTLs, err := soloIdx.fetchTTLs(h)
		require.NoError(t, err)
		gotTTLs, err := coFlatIdx.fetchTTLs(h)
		require.NoError(t, err)
		require.Equal(t, wantTTLs, gotTTLs, "TTL mismatch at height %d", h)
	}
}

// TestFlatFastForwardCrashRecovery verifies that initConsistentUtreexoState
// replays a lagging/missing forest via BulkSession fast-forward mode
// (GenerateProofs: false) and restores exact roots, numLeaves, and TTLs.
func TestFlatFastForwardCrashRecovery(t *testing.T) {
	params := regtestParams()
	db, dbPath, err := createDB(t)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })

	chain, err := blockchain.New(&blockchain.Config{
		DB:               db,
		ChainParams:      &params,
		TimeSource:       blockchain.NewMedianTime(),
		SigCache:         txscript.NewSigCache(1000),
		UtxoCacheMaxSize: 10 * 1024 * 1024,
	})
	require.NoError(t, err)

	const numBlocks = int32(160)
	tip := btcutil.NewBlock(params.GenesisBlock)
	tip.SetHeight(0)
	var spendable []*blockchain.SpendableOut
	for h := int32(1); h <= numBlocks; h++ {
		var toSpend []*blockchain.SpendableOut
		if len(spendable) > 105 {
			toSpend = []*blockchain.SpendableOut{spendable[0]}
			spendable = spendable[1:]
		}
		var newSpends []*blockchain.SpendableOut
		tip, newSpends, err = blockchain.AddBlock(chain, tip, toSpend)
		require.NoError(t, err)
		spendable = append(spendable, newSpends...)
	}
	require.NoError(t, chain.FlushUtxoCache(blockchain.FlushRequired))

	flatIdx1, err := NewFlatUtreexoProofIndex(false, &params, 50<<20, dbPath, db.Flush)
	require.NoError(t, err)
	require.NoError(t, NewManager(db, []Indexer{flatIdx1}).Init(chain, nil))
	wantLeaves := flatIdx1.utreexoState.state.GetNumLeaves()
	wantRoots := flatIdx1.utreexoState.state.GetRoots()
	wantTTLRoots, err := flatIdx1.FetchTTLRoots()
	require.NoError(t, err)
	require.NoError(t, flatIdx1.CloseUtreexoState())
	for _, ff := range []*FlatFileState{
		&flatIdx1.targetState, &flatIdx1.proofState,
		&flatIdx1.leafDataState, &flatIdx1.ttlState,
		&flatIdx1.undoState, &flatIdx1.proofStatsState, &flatIdx1.rootsState,
	} {
		require.NoError(t, ff.Close())
	}

	// Wipe forest state completely while LevelDB tip and flat files remain at numBlocks.
	require.NoError(t, deleteUtreexoState(utreexoBasePath(flatIdx1.config)))

	flatIdx2, err := NewFlatUtreexoProofIndex(false, &params, 50<<20, dbPath, db.Flush)
	require.NoError(t, err)
	require.NoError(t, NewManager(db, []Indexer{flatIdx2}).Init(chain, nil))
	t.Cleanup(func() { _ = flatIdx2.CloseUtreexoState() })

	require.Equal(t, wantLeaves, flatIdx2.utreexoState.state.GetNumLeaves())
	require.Equal(t, wantRoots, flatIdx2.utreexoState.state.GetRoots())
	gotTTLRoots, err := flatIdx2.FetchTTLRoots()
	require.NoError(t, err)
	require.Equal(t, wantTTLRoots, gotTTLRoots)
}
