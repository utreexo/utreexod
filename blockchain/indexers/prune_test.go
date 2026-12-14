package indexers

import (
	"errors"
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
	"github.com/utreexo/utreexod/blockchain"
	"github.com/utreexo/utreexod/btcutil"
	"github.com/utreexo/utreexod/database"
	"github.com/utreexo/utreexod/database/ffldb"
	"github.com/utreexo/utreexod/txscript"
	"github.com/utreexo/utreexod/utreexoblock"
)

type pruningDB struct {
	database.DB
	inUpdate   bool
	keepHeight int32
	attempts   int
}

var pruneMarker = []byte("prune-test-marker")

func (db *pruningDB) Update(fn func(database.Tx) error) error {
	return db.DB.Update(func(tx database.Tx) error {
		db.inUpdate = true
		defer func() { db.inUpdate = false }()
		return fn(&pruningTx{Tx: tx, db: db})
	})
}

type pruningTx struct {
	database.Tx
	db *pruningDB
}

func (tx *pruningTx) PruneBlocks(_ uint64, _ int32) (int32, error) {
	if tx.db.keepHeight == 0 {
		return -1, nil
	}
	tx.db.attempts++
	if err := tx.Metadata().Put(pruneMarker, []byte{1}); err != nil {
		return 0, err
	}
	return tx.db.keepHeight, nil
}

func TestPruneFlushOutsideTransaction(t *testing.T) {
	modes := []struct {
		name string
		flat bool
	}{
		{name: "database"},
		{name: "flat", flat: true},
	}
	for _, mode := range modes {
		for _, failFlush := range []bool{false, true} {
			name := mode.name
			if failFlush {
				name += "/flush_failure"
			} else {
				name += "/success"
			}
			t.Run(name, func(t *testing.T) {
				params := chaincfg.RegressionNetParams
				dbPath := t.TempDir()
				base, err := database.Create(testDbType, dbPath, blockDataNet)
				require.NoError(t, err)
				t.Cleanup(func() { base.Close() })
				db := &pruningDB{DB: base}
				flushFailure := errors.New("injected pre-prune flush failure")
				flushCalls := 0
				flushMainDB := func() error {
					if db.inUpdate {
						return errors.New("main database flush inside transaction")
					}
					if db.keepHeight != 0 {
						flushCalls++
						err := base.View(func(tx database.Tx) error {
							require.Nil(t, tx.Metadata().Get(pruneMarker),
								"pending pruning must roll back before flushing")
							return nil
						})
						if err != nil {
							return err
						}
						if failFlush {
							return flushFailure
						}
					}
					return base.Flush()
				}

				var idx Indexer
				var flatIdx *FlatUtreexoProofIndex
				if mode.flat {
					flatIdx, err = NewFlatUtreexoProofIndex(true, &params,
						50*1024*1024, dbPath, flushMainDB)
					require.NoError(t, err)
					idx = flatIdx
					t.Cleanup(func() { flatIdx.CloseUtreexoState() })
				} else {
					dbIdx, err := NewUtreexoProofIndex(db, true,
						50*1024*1024, &params, dbPath, flushMainDB)
					require.NoError(t, err)
					idx = dbIdx
					t.Cleanup(func() { dbIdx.CloseUtreexoState() })
				}
				chain, err := blockchain.New(&blockchain.Config{
					DB: db, ChainParams: &params,
					TimeSource:       blockchain.NewMedianTime(),
					SigCache:         txscript.NewSigCache(1000),
					UtxoCacheMaxSize: 10 * 1024 * 1024,
					IndexManager:     NewManager(db, []Indexer{idx}),
					Prune:            128 * 1024 * 1024,
				})
				require.NoError(t, err)
				prev := btcutil.NewBlock(params.GenesisBlock)
				prev.SetHeight(0)
				first, _ := blockchain.NewBlock(chain, prev, nil)
				_, _, err = chain.ProcessBlock(utreexoblock.New(first), blockchain.BFNone)
				require.NoError(t, err)
				second, _ := blockchain.NewBlock(chain, first, nil)
				_, _, err = chain.ProcessBlock(utreexoblock.New(second), blockchain.BFNone)
				require.NoError(t, err)
				third, _ := blockchain.NewBlock(chain, second, nil)

				db.keepHeight = 1
				_, _, err = chain.ProcessBlock(utreexoblock.New(third), blockchain.BFNone)
				require.Equal(t, 1, flushCalls)
				if failFlush {
					require.ErrorIs(t, err, flushFailure)
					require.Equal(t, 1, db.attempts)
					require.Equal(t, *second.Hash(), chain.BestSnapshot().Hash)
				} else {
					require.NoError(t, err)
					require.Equal(t, 2, db.attempts,
						"pruning must retry after the out-of-transaction flush")
					require.Equal(t, *third.Hash(), chain.BestSnapshot().Hash)
				}
				err = base.View(func(tx database.Tx) error {
					if failFlush {
						require.Nil(t, tx.Metadata().Get(pruneMarker))
					} else {
						require.Equal(t, []byte{1}, tx.Metadata().Get(pruneMarker))
					}
					return nil
				})
				require.NoError(t, err)
			})
		}
	}
}

func TestPrunedBridgeSync(t *testing.T) {
	const (
		maxBlockFileSize = 2048

		numBlocks = 700

		driftHeight = 350
	)

	modes := []struct {
		name  string
		flat  bool
		drift bool
	}{
		{name: "database"},
		{name: "flat", flat: true},
		{name: "database_drifted", drift: true},
		{name: "flat_drifted", flat: true, drift: true},
	}
	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			params := chaincfg.RegressionNetParams
			dbPath := t.TempDir()
			db, err := database.Create(testDbType, dbPath, blockDataNet)
			require.NoError(t, err)

			flushes := 0
			flushMainDB := func() error {
				flushes++
				return db.Flush()
			}

			var idx Indexer
			var flatIdx *FlatUtreexoProofIndex
			var dbIdx *UtreexoProofIndex
			if mode.flat {
				flatIdx, err = NewFlatUtreexoProofIndex(true, &params,
					50*1024*1024, dbPath, flushMainDB)
				require.NoError(t, err)
				idx = flatIdx
			} else {
				dbIdx, err = NewUtreexoProofIndex(db, true,
					50*1024*1024, &params, dbPath, flushMainDB)
				require.NoError(t, err)
				idx = dbIdx
			}

			chain, err := blockchain.New(&blockchain.Config{
				DB:               db,
				ChainParams:      &params,
				TimeSource:       blockchain.NewMedianTime(),
				SigCache:         txscript.NewSigCache(1000),
				UtxoCacheMaxSize: 10 * 1024 * 1024,
				IndexManager:     NewManager(db, []Indexer{idx}),
				Prune:            2 * maxBlockFileSize,
			})
			require.NoError(t, err)
			flushesBefore := flushes

			var state *UtreexoState
			if mode.flat {
				state = flatIdx.utreexoState
			} else {
				state = dbIdx.utreexoState
			}

			earliest := int32(0)
			checkRecoverable := func() error {
				return db.View(func(dbTx database.Tx) error {
					tip := chain.BestSnapshot().Height
					for ; earliest <= tip; earliest++ {
						hash, err := chain.BlockHashByHeight(earliest)
						if err != nil {
							return err
						}
						has, err := dbTx.HasBlock(hash)
						if err != nil {
							return err
						}
						if has {
							break
						}
					}

					consistencyHash, err := state.state.ReadConsistencyHash()
					if err != nil {
						return err
					}
					flushHeight := int32(0)
					if consistencyHash != [32]byte{} {
						flushHash := chainhash.Hash(consistencyHash)
						flushHeight, err = chain.BlockHeightByHash(&flushHash)
						if err != nil {
							return err
						}
					}
					if earliest > flushHeight+1 {
						return fmt.Errorf("saved utreexo state is at "+
							"height %d, but the earliest block on disk "+
							"is %d", flushHeight, earliest)
					}
					return nil
				})
			}

			done := make(chan error, 1)
			go func() {
				ffldb.TstRunWithMaxBlockFileSize(db, maxBlockFileSize, func() {
					prev := btcutil.NewBlock(params.GenesisBlock)
					prev.SetHeight(0)
					for height := int32(1); height <= numBlocks; height++ {
						next, _, err := blockchain.AddBlock(chain, prev, nil)
						if err != nil {
							done <- err
							return
						}
						prev = next

						if mode.drift && height == driftHeight {
							err = db.Update(func(dbTx database.Tx) error {
								return dbPutIndexerEarliest(dbTx,
									idx.Key(), next.Hash(), height)
							})
							if err != nil {
								done <- err
								return
							}
						}

						if err := checkRecoverable(); err != nil {
							done <- fmt.Errorf("after block %d: %w",
								height, err)
							return
						}
					}
					done <- nil
				})
			}()
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(time.Minute):
				buf := make([]byte, 1<<20)
				n := runtime.Stack(buf, true)
				t.Fatalf("block processing did not finish, pruning is "+
					"likely deadlocked:\n%s", buf[:n])
			}

			require.Equal(t, int32(numBlocks), chain.BestSnapshot().Height)
			require.Greater(t, earliest, int32(1), "no blocks were pruned")
			require.LessOrEqual(t, earliest, int32(numBlocks-287),
				"pruning must keep the last 288 blocks")
			require.GreaterOrEqual(t, flushes-flushesBefore, 2,
				"pruning must flush the index more than once")

			if mode.flat {
				require.NoError(t, flatIdx.CloseUtreexoState())
			} else {
				require.NoError(t, dbIdx.CloseUtreexoState())
			}
			require.NoError(t, db.Close())
		})
	}
}

func TestPrunedCfIndexSync(t *testing.T) {
	const (
		maxBlockFileSize = 2048
		numBlocks        = 700
	)

	params := chaincfg.RegressionNetParams
	db, err := database.Create(testDbType, t.TempDir(), blockDataNet)
	require.NoError(t, err)
	defer db.Close()

	cfIndex := NewCfIndex(db, &params)
	chain, err := blockchain.New(&blockchain.Config{
		DB:               db,
		ChainParams:      &params,
		TimeSource:       blockchain.NewMedianTime(),
		SigCache:         txscript.NewSigCache(1000),
		UtxoCacheMaxSize: 10 * 1024 * 1024,
		IndexManager:     NewManager(db, []Indexer{cfIndex}),
		Prune:            2 * maxBlockFileSize,
	})
	require.NoError(t, err)

	ffldb.TstRunWithMaxBlockFileSize(db, maxBlockFileSize, func() {
		prev := btcutil.NewBlock(params.GenesisBlock)
		prev.SetHeight(0)
		for i := 0; i < numBlocks; i++ {
			next, _, err := blockchain.AddBlock(chain, prev, nil)
			require.NoError(t, err)
			prev = next
		}
	})

	var pruned []*chainhash.Hash
	err = db.View(func(dbTx database.Tx) error {
		for height := int32(0); height <= numBlocks; height++ {
			hash, err := chain.BlockHashByHeight(height)
			if err != nil {
				return err
			}
			has, err := dbTx.HasBlock(hash)
			if err != nil {
				return err
			}
			if has {
				return nil
			}
			pruned = append(pruned, hash)
		}
		return nil
	})
	require.NoError(t, err)
	require.Greater(t, len(pruned), 1, "no blocks were pruned")

	for height, hash := range pruned {
		filter, err := cfIndex.FilterByBlockHash(hash, wire.GCSFilterRegular)
		require.NoError(t, err)
		require.Empty(t, filter, "pruned block %d still has a filter", height)
	}
}
