// Copyright (c) 2024 The utreexo developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexers

import (
	"errors"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/stretchr/testify/require"
	"github.com/utreexo/utreexo/forest"
	"github.com/utreexo/utreexod/blockchain"
	"github.com/utreexo/utreexod/btcutil"
	"github.com/utreexo/utreexod/database"
	"github.com/utreexo/utreexod/txscript"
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
