package indexers

import (
	"errors"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/stretchr/testify/require"
	"github.com/utreexo/utreexod/blockchain"
	"github.com/utreexo/utreexod/btcutil"
	"github.com/utreexo/utreexod/database"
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
