package indexers

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
	"github.com/utreexo/utreexo"
	"github.com/utreexo/utreexod/bip183"
	"github.com/utreexo/utreexod/blockchain"
	"github.com/utreexo/utreexod/btcutil"
	"github.com/utreexo/utreexod/database"
	_ "github.com/utreexo/utreexod/database/ffldb"
	"github.com/utreexo/utreexod/txscript"
	"github.com/utreexo/utreexod/utreexoblock"
	"golang.org/x/exp/slices"
)

const (
	// testDbType is the database backend type to use for the tests.
	testDbType = "ffldb"

	// blockDataNet is the expected network in the test block data.
	blockDataNet = wire.MainNet
)

func createDB(t *testing.T) (database.DB, string, error) {
	if !blockchain.IsSupportedDbType(testDbType) {
		return nil, "", fmt.Errorf("unsupported db type %v", testDbType)
	}

	// Handle memory database specially since it doesn't need the disk
	// specific handling.
	var db database.DB
	var dbPath string
	if testDbType == "memdb" {
		ndb, err := database.Create(testDbType)
		if err != nil {
			return nil, "", fmt.Errorf("error creating db: %v", err)
		}
		db = ndb
	} else {
		// Create a new database to store the accepted blocks into.
		dbPath = t.TempDir()
		ndb, err := database.Create(testDbType, dbPath, blockDataNet)
		if err != nil {
			return nil, "", fmt.Errorf("error creating db: %v", err)
		}
		db = ndb
	}

	return db, dbPath, nil
}

func initIndexes(dbPath string, db database.DB, params *chaincfg.Params) (
	*Manager, []Indexer, error) {

	flatUtreexoProofIndex, err := NewFlatUtreexoProofIndex(false, params, 50*1024*1024, dbPath, db.Flush)
	if err != nil {
		return nil, nil, err
	}

	utreexoProofIndex, err := NewUtreexoProofIndex(db, false, 50*1024*1024, params, dbPath, db.Flush)
	if err != nil {
		return nil, nil, err
	}

	indexes := []Indexer{
		utreexoProofIndex,
		flatUtreexoProofIndex,
	}
	indexManager := NewManager(db, indexes)
	return indexManager, indexes, nil
}

// regtestParams returns a copy of the regression test network parameters with
// its own deployment starters and enders. A plain copy shares their pointers,
// and blockchain.New stores its chain in them, so parallel tests would race.
func regtestParams() chaincfg.Params {
	params := chaincfg.RegressionNetParams
	params.CoinbaseMaturity = 1
	for i := range params.Deployments {
		deployment := &params.Deployments[i]
		if starter, ok := deployment.DeploymentStarter.(*chaincfg.MedianTimeDeploymentStarter); ok {
			deployment.DeploymentStarter = chaincfg.NewMedianTimeDeploymentStarter(
				starter.StartTime())
		}
		if ender, ok := deployment.DeploymentEnder.(*chaincfg.MedianTimeDeploymentEnder); ok {
			deployment.DeploymentEnder = chaincfg.NewMedianTimeDeploymentEnder(
				ender.EndTime())
		}
	}
	return params
}

func indexersTestChain(t *testing.T) (*blockchain.BlockChain, []Indexer, *chaincfg.Params, *Manager, func()) {
	params := regtestParams()

	db, dbPath, err := createDB(t)
	tearDown := func() {
		db.Close()
	}
	if err != nil {
		tearDown()
		panic(fmt.Errorf("error creating database: %v", err))
	}

	// Create the indexes to be used in the chain.
	indexManager, indexes, err := initIndexes(dbPath, db, &params)
	if err != nil {
		tearDown()
		panic(fmt.Errorf("error creating indexes: %v", err))
	}

	// Create the main chain instance.
	chain, err := blockchain.New(&blockchain.Config{
		DB:               db,
		ChainParams:      &params,
		Checkpoints:      nil,
		TimeSource:       blockchain.NewMedianTime(),
		SigCache:         txscript.NewSigCache(1000),
		UtxoCacheMaxSize: 10 * 1024 * 1024,
		IndexManager:     indexManager,
	})
	if err != nil {
		tearDown()
		panic(fmt.Errorf("failed to create chain instance: %v", err))
	}

	return chain, indexes, &params, indexManager, tearDown
}

// csnTestChain creates a chain using the compact utreexo state.
func csnTestChain(t *testing.T) (*blockchain.BlockChain, *chaincfg.Params, func(), error) {
	params := regtestParams()

	db, _, err := createDB(t)
	tearDown := func() {
		db.Close()
	}
	if err != nil {
		return nil, nil, tearDown, err
	}

	// Create the main csn chain instance.
	chain, err := blockchain.New(&blockchain.Config{
		DB:          db,
		ChainParams: &params,
		Checkpoints: nil,
		TimeSource:  blockchain.NewMedianTime(),
		SigCache:    txscript.NewSigCache(1000),
		UtreexoView: blockchain.NewUtreexoViewpoint(),
	})
	if err != nil {
		err := fmt.Errorf("failed to create csn chain instance: %v", err)
		return nil, nil, tearDown, err
	}

	return chain, &params, tearDown, nil
}

// compareUtreexoIdx compares the indexed proof and the undo blocks from start
// to end.
func compareUtreexoIdx(start, end int32, pruned bool, chain *blockchain.BlockChain, indexes []Indexer) error {
	// Check that the newly added data to both of the indexes are equal.
	for b := start; b <= end; b++ {
		// Declare the utreexo data and the undo blocks that we'll be
		// comparing.
		var utreexoUD, flatUD *bip183.UData
		var stump, flatStump utreexo.Stump
		var numAdds, flatNumAdds uint64
		var proof, flatProof *utreexo.Proof
		var delHashes, flatDelHashes []utreexo.Hash

		for _, indexer := range indexes {
			switch idxType := indexer.(type) {
			case *UtreexoProofIndex:
				block, err := chain.BlockByHeight(b)

				err = idxType.db.View(func(dbTx database.Tx) error {
					stump, err = dbFetchUtreexoState(dbTx, block.Hash())
					if err != nil {
						return err
					}
					return nil
				})
				if err != nil {
					return err
				}

				if !idxType.config.Pruned {
					utreexoUD, err = idxType.FetchUtreexoProof(block.Hash())
					if err != nil {
						return err
					}

				} else {
					err = idxType.db.View(func(dbTx database.Tx) error {
						proof, delHashes, err = dbFetchUndoData(dbTx, block.Hash())
						if err != nil {
							return err
						}

						return nil
					})
				}

			case *FlatUtreexoProofIndex:
				var err error
				if !idxType.config.Pruned {
					flatUD, err = idxType.FetchUtreexoProof(b)
					if err != nil {
						return err
					}
				} else {
					var err error
					flatProof, flatDelHashes, err = idxType.fetchUndoBlock(b)
					if err != nil {
						return err
					}
				}

				flatStump, err = idxType.fetchRoots(b)
				if err != nil {
					return err
				}
			}
		}

		if pruned {
			if numAdds != flatNumAdds ||
				!slices.Equal(delHashes, flatDelHashes) {

				err := fmt.Errorf("Fetched undo data differ for "+
					"utreexo proof index and flat utreexo proof index at height %d", b)
				return err
			}

			if proof != nil {
				if !slices.Equal(proof.Targets, flatProof.Targets) ||
					!slices.Equal(proof.Proof, flatProof.Proof) {
					err := fmt.Errorf("Fetched undo data differ for "+
						"utreexo proof index and flat utreexo proof index at height %d", b)
					return err
				}
			}
		} else {
			if !reflect.DeepEqual(utreexoUD, flatUD) {
				err := fmt.Errorf("Fetched utreexo data differ for "+
					"utreexo proof index and flat utreexo proof index at height %d", b)
				return err
			}
		}

		if !reflect.DeepEqual(stump, flatStump) {
			err := fmt.Errorf("Fetched root data differ for "+
				"utreexo proof index and flat utreexo proof index at height %d", b)
			return err
		}
	}

	return nil
}

// syncCsnChain will take in two chains: one to sync from, one to sync.  Sync will
// be done from start to end.
func syncCsnChain(start, end int32, chainToSyncFrom, csnChain *blockchain.BlockChain,
	indexes []Indexer) error {

	for b := start; b <= end; b++ {
		// Fetch the raw block bytes from the database.
		block, err := chainToSyncFrom.BlockByHeight(b)
		if err != nil {
			str := fmt.Errorf("Fail at block height %d err:%s\n", b, err)
			return str
		}

		var flatUD, ud *bip183.UData
		for _, indexer := range indexes {
			switch idxType := indexer.(type) {
			case *FlatUtreexoProofIndex:
				flatUD, err = idxType.FetchUtreexoProof(b)
				if err != nil {
					return err
				}
			case *UtreexoProofIndex:
				ud, err = idxType.FetchUtreexoProof(block.Hash())
				if err != nil {
					return err
				}
			}
		}

		if !reflect.DeepEqual(ud, flatUD) {
			err := fmt.Errorf("Fetched utreexo data differ for "+
				"utreexo proof index and flat utreexo proof index at height %d", b)
			return err
		}

		block.SetUtreexoData(ud)

		// This will reset the serializedBlock inside the btcutil.Block.  It's needed because the
		// serializedBlock is already cached without the udata which is needed for the csn.
		_, _, err = csnChain.ProcessBlock(block, blockchain.BFNone)
		if err != nil {
			str := fmt.Errorf("ProcessBlock fail at block height %d err: %s\n", b, err)
			return str
		}
	}

	return nil
}

// testUtreexoProof tests the generated proof on the exact same accumulator,
// making sure that the verification code pass.
func testUtreexoProof(block *btcutil.Block, chain *blockchain.BlockChain, indexes []Indexer) error {
	if len(indexes) != 2 {
		err := fmt.Errorf("Expected 2 indexs but got %d", len(indexes))
		return err
	}

	// Fetch the proofs from each of the indexes.
	var flatUD, ud *bip183.UData
	var stump, flatStump utreexo.Stump
	for _, indexer := range indexes {
		switch idxType := indexer.(type) {
		case *FlatUtreexoProofIndex:
			var err error
			flatUD, err = idxType.FetchUtreexoProof(block.Height())
			if err != nil {
				return err
			}

			flatStump, err = idxType.fetchRoots(block.Height() - 1)
			if err != nil {
				return err
			}

		case *UtreexoProofIndex:
			var err error
			ud, err = idxType.FetchUtreexoProof(block.Hash())
			if err != nil {
				return err
			}

			prevHash, err := chain.BlockHashByHeight(block.Height() - 1)
			if err != nil {
				return err
			}
			err = idxType.db.View(func(dbTx database.Tx) error {
				stump, err = dbFetchUtreexoState(dbTx, prevHash)
				if err != nil {
					return err
				}
				return nil
			})
			if err != nil {
				return err
			}
		}
	}

	// Sanity check.
	if !reflect.DeepEqual(ud, flatUD) {
		err := fmt.Errorf("Fetched utreexo data differ for "+
			"utreexo proof index and flat utreexo proof "+
			"index at height %d", block.Height())
		return err
	}
	if !reflect.DeepEqual(stump, flatStump) {
		err := fmt.Errorf("Fetched root data differ for "+
			"utreexo proof index and flat utreexo proof "+
			"index at height %d", block.Height())
		return err
	}

	// Generate the additions and deletions to be made to the accumulator.
	stxos, err := chain.FetchSpendJournal(block)
	if err != nil {
		return err
	}

	_, outCount, inskip, outskip := blockchain.DedupeBlock(block)
	adds := blockchain.BlockToAddLeaves(block, outskip, outCount)

	dels, err := blockchain.BlockToDelLeaves(stxos, chain, block, inskip)
	if err != nil {
		return err
	}
	delHashes := make([]utreexo.Hash, 0, len(ud.LeafDatas))
	for _, del := range dels {
		if del.IsUnconfirmed() {
			continue
		}
		delHashes = append(delHashes, del.LeafHash())
	}

	addLeaves := make([]utreexo.Leaf, 0, len(adds))
	addHashes := make([]utreexo.Hash, 0, len(adds))
	for _, add := range adds {
		addLeaves = append(addLeaves, utreexo.Leaf{Hash: add.LeafHash(), Remember: false})
		addHashes = append(addHashes, add.LeafHash())
	}

	// Verify the proof on the accumulator.
	for _, indexer := range indexes {
		switch idxType := indexer.(type) {
		case *FlatUtreexoProofIndex:
			origRoots := idxType.utreexoState.state.GetRoots()

			// Undo back to the state where the proof was generated.
			err := idxType.utreexoState.state.Undo(addHashes, flatUD.AccProof, delHashes, flatStump.Roots)
			if err != nil {
				return err
			}
			// Verify the proof.
			err = idxType.utreexoState.state.Verify(delHashes, flatUD.AccProof, false)
			if err != nil {
				return err
			}
			// Go back to the original state.
			err = idxType.utreexoState.state.Modify(addLeaves, delHashes, flatUD.AccProof)
			if err != nil {
				return err
			}

			roots := idxType.utreexoState.state.GetRoots()
			if !reflect.DeepEqual(origRoots, roots) {
				return fmt.Errorf("Roots don't equal after undo")
			}

		case *UtreexoProofIndex:
			origRoots := idxType.utreexoState.state.GetRoots()

			// Undo back to the state where the proof was generated.
			err = idxType.utreexoState.state.Undo(addHashes, ud.AccProof, delHashes, stump.Roots)
			if err != nil {
				return err
			}
			// Verify the proof.
			err = idxType.utreexoState.state.Verify(delHashes, ud.AccProof, false)
			if err != nil {
				return err
			}
			// Go back to the original state.
			err = idxType.utreexoState.state.Modify(addLeaves, delHashes, ud.AccProof)
			if err != nil {
				return err
			}

			roots := idxType.utreexoState.state.GetRoots()
			if !reflect.DeepEqual(origRoots, roots) {
				return fmt.Errorf("Roots don't equal after undo")
			}
		}
	}

	return nil
}

// TestProveUtxos tests that the utxos that are proven by the utreexo proof index are verifiable
// by the compact state nodes.
func TestProveUtxos(t *testing.T) {
	t.Parallel()

	timenow := time.Now().UnixNano()
	source := rand.NewSource(timenow)
	rand := rand.New(source)

	chain, indexes, params, _, tearDown := indexersTestChain(t)
	defer tearDown()

	var allSpends []*blockchain.SpendableOut
	var nextSpends []*blockchain.SpendableOut

	// Create a chain with 101 blocks.
	nextBlock := btcutil.NewBlock(params.GenesisBlock)
	nextBlock.SetHeight(0)
	for i := 0; i < 100; i++ {
		newBlock, newSpendableOuts, err := blockchain.AddBlock(chain, nextBlock, nextSpends)
		if err != nil {
			t.Fatalf("timenow:%v. %v", timenow, err)
		}
		nextBlock = newBlock

		allSpends = append(allSpends, newSpendableOuts...)

		var nextSpendsTmp []*blockchain.SpendableOut
		for j := 0; j < len(allSpends); j++ {
			randIdx := rand.Intn(len(allSpends))

			spend := allSpends[randIdx]                                       // get
			allSpends = append(allSpends[:randIdx], allSpends[randIdx+1:]...) // delete
			nextSpendsTmp = append(nextSpendsTmp, spend)
		}
		nextSpends = nextSpendsTmp

		if i%10 == 0 {
			// Commit the two base blocks to DB
			if err := chain.FlushUtxoCache(blockchain.FlushRequired); err != nil {
				t.Fatalf("timenow %v. TestProveUtxos fail. Unexpected error while flushing cache: %v", timenow, err)
			}
		}
	}

	// Check that the newly added data to both of the indexes are equal.
	err := compareUtreexoIdx(1, 100, false, chain, indexes)
	if err != nil {
		t.Fatalf("timenow:%v. %v", timenow, err)
	}

	// Create a chain that consumes the data from the indexes and test that this
	// chain is able to consume the data properly.
	csnChain, _, csnTearDown, err := csnTestChain(t)
	defer csnTearDown()
	if err != nil {
		t.Fatalf("timenow:%v. %v", timenow, err)
	}

	// Sync the csn chain to the tip from block 1.
	err = syncCsnChain(1, chain.BestSnapshot().Height, chain, csnChain, indexes)
	if err != nil {
		t.Fatalf("timenow:%v. %v", timenow, err)
	}

	// Sanity checking.  The chains need to be at the same height for the proofs
	// to verify.
	csnHeight := csnChain.BestSnapshot().Height
	bridgeHeight := chain.BestSnapshot().Height
	if csnHeight != bridgeHeight {
		err := fmt.Errorf("TestProveUtxos fail. Height mismatch. csn chain is at %d "+
			"while bridge chain is at %d", csnHeight, bridgeHeight)
		t.Fatalf("timenow:%v. %v", timenow, err)
	}

	// Repeat verify and prove from the chain 20 times.
	for i := 0; i < 20; i++ {
		// Grab a range of spendables.
		min := 1
		max := len(allSpends)
		randIdxEnd := rand.Intn(max-min+1) + min
		randIdxStart := rand.Intn(randIdxEnd)
		spendables := allSpends[randIdxStart:randIdxEnd]

		// Prep the spendables into utxos and outpoints.
		var utxos []*blockchain.UtxoEntry
		var outpoints []wire.OutPoint
		for _, spendable := range spendables {
			utxo, err := chain.FetchUtxoEntry(spendable.PrevOut)
			if err != nil {
				t.Fatalf("timenow %v. TestProveUtxos fail. err: outpoint %s not found.",
					timenow, spendable.PrevOut.String())
			}

			utxos = append(utxos, utxo)
			outpoints = append(outpoints, spendable.PrevOut)
		}

		// Generate the proof and the hashes of the utxos that are in the accumulator.
		var proof, flatProof *blockchain.ChainTipProof
		for _, indexer := range indexes {
			switch idxType := indexer.(type) {
			case *FlatUtreexoProofIndex:
				var err error
				flatProof, err = idxType.ProveUtxos(utxos, &outpoints)
				if err != nil {
					t.Fatalf("timenow %v. TestProveUtxos fail."+
						"Failed to create proof. err: %v", timenow, err)
				}
			case *UtreexoProofIndex:
				var err error
				proof, err = idxType.ProveUtxos(utxos, &outpoints)
				if err != nil {
					t.Fatalf("timenow %v. TestProveUtxos fail."+
						"Failed to create proof. err: %v", timenow, err)
				}
			}
		}

		// Sanity check.
		if !reflect.DeepEqual(proof, flatProof) {
			err := fmt.Errorf("Generated utreexo proof differ for " +
				"utreexo proof index and flat utreexo proof index")
			t.Fatalf("timenow:%v. %v", timenow, err)
		}
		if !reflect.DeepEqual(proof.HashesProven, flatProof.HashesProven) {
			err := fmt.Errorf("Hashes proven for differ for " +
				"utreexo proof index and flat utreexo proof index")
			t.Fatalf("timenow:%v. %v", timenow, err)
		}

		// Verify the proof with the compact state node.
		uView := csnChain.GetUtreexoView()
		err = uView.VerifyAccProof(proof.HashesProven, proof.AccProof)
		if err != nil {
			t.Fatalf("timenow %v. TestProveUtxos fail. Failed to verify proof err: %v", timenow, err)
		}
	}
}

func TestUtreexoProofIndex(t *testing.T) {
	t.Parallel()

	timenow := time.Now().UnixNano()
	source := rand.NewSource(timenow)
	rand := rand.New(source)

	chain, indexes, params, _, tearDown := indexersTestChain(t)
	defer tearDown()

	tip := btcutil.NewBlock(params.GenesisBlock)
	tip.SetHeight(0)

	// Create block at height 1.
	var emptySpendableOuts []*blockchain.SpendableOut
	b1, spendableOuts1, err := blockchain.AddBlock(chain, tip, emptySpendableOuts)
	if err != nil {
		t.Fatalf("timenow:%v. %v", timenow, err)
	}

	var allSpends []*blockchain.SpendableOut
	nextBlock := b1
	nextSpends := spendableOuts1

	// Create a chain with 101 blocks.
	for b := 0; b < 100; b++ {
		newBlock, newSpendableOuts, err := blockchain.AddBlock(chain, nextBlock, nextSpends)
		if err != nil {
			t.Fatalf("timenow:%v. %v", timenow, err)
		}
		nextBlock = newBlock

		allSpends = append(allSpends, newSpendableOuts...)

		var nextSpendsTmp []*blockchain.SpendableOut
		for i := 0; i < len(allSpends); i++ {
			randIdx := rand.Intn(len(allSpends))

			spend := allSpends[randIdx]                                       // get
			allSpends = append(allSpends[:randIdx], allSpends[randIdx+1:]...) // delete
			nextSpendsTmp = append(nextSpendsTmp, spend)
		}
		nextSpends = nextSpendsTmp

		// Test that the proof that the indexes generated verify on those
		// same indexes.
		err = testUtreexoProof(newBlock, chain, indexes)
		if err != nil {
			t.Fatalf("timenow %v. TestUtreexoProofIndex failed testUtreexoProof at height %d. err: %v", timenow, b, err)
		}

		if b%10 == 0 {
			// Commit the two base blocks to DB
			if err := chain.FlushUtxoCache(blockchain.FlushRequired); err != nil {
				t.Fatalf("timenow %v. unexpected error while flushing cache: %v", timenow, err)
			}
		}
	}

	// Check that the added 100 blocks are equal for both indexes.
	err = compareUtreexoIdx(1, 100, false, chain, indexes)
	if err != nil {
		t.Fatalf("timenow:%v. %v", timenow, err)
	}

	// Create a chain that consumes the data from the indexes and test that this
	// chain is able to consume the data properly.
	csnChain, _, csnTearDown, err := csnTestChain(t)
	defer csnTearDown()
	if err != nil {
		t.Fatalf("timenow:%v. %v", timenow, err)
	}

	// Sync the csn chain to the tip from block 1.
	err = syncCsnChain(1, 100, chain, csnChain, indexes)
	if err != nil {
		t.Fatalf("timenow:%v. %v", timenow, err)
	}

	// We'll start adding a different chain starting from block 1. Once we reach block 102,
	// we'll switch over to this chain.
	altBlocks := make([]*btcutil.Block, 110)
	var altSpends []*blockchain.SpendableOut
	altNextSpends := spendableOuts1
	altNextBlock := b1
	for i := range altBlocks {
		var newSpends []*blockchain.SpendableOut
		altBlocks[i], newSpends, err = blockchain.AddBlock(chain, altNextBlock, altNextSpends)
		if err != nil {
			t.Fatalf("timenow:%v. %v", timenow, err)
		}
		altNextBlock = altBlocks[i]

		altSpends = append(altSpends, newSpends...)

		var nextSpendsTmp []*blockchain.SpendableOut
		for i := 0; i < len(altSpends); i++ {
			randIdx := rand.Intn(len(altSpends))

			spend := altSpends[randIdx]                                       // get
			altSpends = append(altSpends[:randIdx], altSpends[randIdx+1:]...) // delete
			nextSpendsTmp = append(nextSpendsTmp, spend)
		}
		altNextSpends = nextSpendsTmp
	}

	// Check that the newly added data to both of the indexes are equal.
	err = compareUtreexoIdx(1, 100, false, chain, indexes)
	if err != nil {
		t.Fatalf("timenow:%v. %v", timenow, err)
	}

	// Reorg the csn chain as well.
	err = syncCsnChain(2, chain.BestSnapshot().Height, chain, csnChain, indexes)
	if err != nil {
		t.Fatalf("timenow:%v. %v", timenow, err)
	}

	// Sanity check that the csn chain did reorg.
	if chain.BestSnapshot().Hash != csnChain.BestSnapshot().Hash {
		t.Fatalf("timenow %v. expected tip to be %s but got %s for the csn chain", timenow,
			chain.BestSnapshot().Hash.String(), csnChain.BestSnapshot().Hash.String())
	}
}

func TestBridgeNodePruneUndoDataGen(t *testing.T) {
	t.Parallel()

	chain, indexes, params, indexManager, tearDown := indexersTestChain(t)
	defer tearDown()

	var allSpends []*blockchain.SpendableOut
	var nextSpends []*blockchain.SpendableOut

	// Number of blocks we'll generate for the test.
	maxHeight := int32(300)

	// We'll use these to compare against the utreexo state after undo.
	utreexoStates := make([][]*chainhash.Hash, 0, maxHeight)
	utreexoNumLeaves := make([]uint64, 0, maxHeight)

	// Grab the utreexo state and numLeaves.
	for _, indexer := range indexes {
		state := chain.BestSnapshot()
		switch idxType := indexer.(type) {
		case *FlatUtreexoProofIndex:
			utreexoState, numLeaves, err := idxType.FetchUtreexoState(state.Height)
			if err != nil {
				t.Fatal(err)
			}
			utreexoStates = append(utreexoStates, utreexoState)
			utreexoNumLeaves = append(utreexoNumLeaves, numLeaves)
		}
	}

	nextBlock := btcutil.NewBlock(params.GenesisBlock)
	nextBlock.SetHeight(0)
	for i := int32(1); i <= maxHeight; i++ {
		newBlock, newSpendableOuts, err := blockchain.AddBlock(chain, nextBlock, nextSpends)
		if err != nil {
			t.Fatal(err)
		}
		nextBlock = newBlock

		allSpends = append(allSpends, newSpendableOuts...)

		var nextSpendsTmp []*blockchain.SpendableOut
		for j := 0; j < len(allSpends); j++ {
			randIdx := rand.Intn(len(allSpends))

			spend := allSpends[randIdx]                                       // get
			allSpends = append(allSpends[:randIdx], allSpends[randIdx+1:]...) // delete
			nextSpendsTmp = append(nextSpendsTmp, spend)
		}
		nextSpends = nextSpendsTmp

		// Grab the utreexo state and numLeaves.
		for _, indexer := range indexes {
			switch idxType := indexer.(type) {
			case *FlatUtreexoProofIndex:
				utreexoState, numLeaves, err := idxType.FetchUtreexoState(i)
				if err != nil {
					t.Fatal(err)
				}
				utreexoStates = append(utreexoStates, utreexoState)
				utreexoNumLeaves = append(utreexoNumLeaves, numLeaves)
			}
		}

		// Compare against the flatutreexo proof index.
		for _, indexer := range indexes {
			switch idxType := indexer.(type) {
			case *UtreexoProofIndex:
				expectRoots := utreexoStates[len(utreexoStates)-1]
				expectNumLeaves := utreexoNumLeaves[len(utreexoNumLeaves)-1]

				var utreexoState []*chainhash.Hash
				var numLeaves uint64
				err = idxType.db.View(func(dbTx database.Tx) error {
					hash, err := idxType.chain.BlockHashByHeight(i)
					if err != nil {
						t.Fatal(err)
					}
					utreexoState, numLeaves, err = idxType.FetchUtreexoState(dbTx, hash)
					return err
				})
				if err != nil {
					t.Fatal(err)
				}
				if expectNumLeaves != numLeaves {
					t.Fatalf("expected numLeaves of %v but got %v",
						expectNumLeaves, numLeaves)
				}

				if !reflect.DeepEqual(expectRoots, utreexoState) {
					t.Fatalf("block %v, expected roots of %v but got %v",
						i, expectRoots, utreexoState)
				}
			}
		}

		if i%10 == 0 {
			// Commit the two base blocks to DB
			if err := chain.FlushUtxoCache(blockchain.FlushRequired); err != nil {
				t.Fatalf("TestProveUtxos fail. Unexpected error while flushing cache: %v", err)
			}
		}
	}

	// Sanity checking that the proofs are equal.
	err := compareUtreexoIdx(1, maxHeight, false, chain, indexes)
	if err != nil {
		t.Fatal(err)
	}

	// Mark the indexes as pruned. We try fetching proofs just to make sure
	// it's possible to fetch them before marking them as pruned.
	for _, indexer := range indexes {
		switch idxType := indexer.(type) {
		case *FlatUtreexoProofIndex:
			for height := int32(1); height <= maxHeight; height++ {
				_, err := idxType.FetchUtreexoProof(height)
				if err != nil {
					t.Fatal(err)
				}
			}
			idxType.config.Pruned = true

		case *UtreexoProofIndex:
			for height := int32(1); height <= maxHeight; height++ {
				hash, err := chain.BlockHashByHeight(height)
				if err != nil {
					t.Fatal(err)
				}

				_, err = idxType.FetchUtreexoProof(hash)
				if err != nil {
					t.Fatal(err)
				}
			}
			idxType.config.Pruned = true
		}
	}

	// Close the databases so that they can be initialized again
	// to generate the undo data.
	for _, indexer := range indexes {
		switch idxType := indexer.(type) {
		case *FlatUtreexoProofIndex:
			err := idxType.CloseUtreexoState()
			if err != nil {
				t.Fatal(err)
			}
		case *UtreexoProofIndex:
			err := idxType.CloseUtreexoState()
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	// Here we generate the undo data and delete the proof files.
	err = indexManager.Init(chain, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Make sure that the migrated undo data (last 288 blocks) is the same
	// and older placeholder heights report missing undo data.
	err = compareUtreexoIdx(maxHeight-287, maxHeight, true, chain, indexes)
	if err != nil {
		t.Fatal(err)
	}
	for _, indexer := range indexes {
		if flatIdx, ok := indexer.(*FlatUtreexoProofIndex); ok {
			for h := int32(1); h <= maxHeight-288; h++ {
				if _, _, err := flatIdx.fetchUndoBlock(h); err == nil {
					t.Fatalf("expected missing undo error at placeholder height %d", h)
				}
			}
		}
	}

	// Sanity check that the proofs are not fetchable now.
	for _, indexer := range indexes {
		switch idxType := indexer.(type) {
		case *FlatUtreexoProofIndex:
			_, err := idxType.FetchUtreexoProof(maxHeight)
			if err == nil {
				t.Fatalf("expected an error when trying to" +
					"fetch proofs from pruned bridges")
			}
		case *UtreexoProofIndex:
			hash, err := chain.BlockHashByHeight(maxHeight)
			if err != nil {
				t.Fatal(err)
			}

			_, err = idxType.FetchUtreexoProof(hash)
			if err == nil {
				t.Fatalf("expected an error when trying to" +
					"fetch proofs from pruned bridges")
			}
		}
	}

	// Disconnect utreexostate to genesis. Since we only generate undo blocks
	// til maxHeight-288, don't go all the way to the genesis.
	for i := maxHeight; i > maxHeight-288; i-- {
		block, err := chain.BlockByHeight(i)
		if err != nil {
			t.Fatal(err)
		}

		stxos, err := chain.FetchSpendJournal(block.Block)
		if err != nil {
			t.Fatal(err)
		}

		// Pop off oen because we're gonna check the previous utreexo state.
		utreexoStates = utreexoStates[:len(utreexoStates)-1]
		utreexoNumLeaves = utreexoNumLeaves[:len(utreexoNumLeaves)-1]

		// Grab the last one.
		expectState := utreexoStates[len(utreexoStates)-1]
		expectNumLeaves := utreexoNumLeaves[len(utreexoNumLeaves)-1]

		for _, indexer := range indexes {
			switch idxType := indexer.(type) {
			case *FlatUtreexoProofIndex:
				err = idxType.DisconnectBlock(nil, block.Block, stxos)
				if err != nil {
					t.Fatal(err)
				}

				utreexoState, numLeaves, err := idxType.FetchUtreexoState(block.Height() - 1)
				if err != nil {
					t.Fatal(err)
				}
				if numLeaves != expectNumLeaves {
					t.Fatalf("expected numLeaves of %v but got %v",
						expectNumLeaves, numLeaves)
				}

				if !reflect.DeepEqual(expectState, utreexoState) {
					t.Fatalf("block %v, expected roots of %v but got %v",
						i, expectState, utreexoState)
				}

			case *UtreexoProofIndex:
				err = idxType.db.Update(func(dbTx database.Tx) error {
					return idxType.DisconnectBlock(dbTx, block.Block, stxos)
				})
				if err != nil {
					t.Fatal(err)
				}

				var utreexoState []*chainhash.Hash
				var numLeaves uint64
				err = idxType.db.Update(func(dbTx database.Tx) error {
					hash, err := idxType.chain.BlockHashByHeight(block.Height() - 1)
					if err != nil {
						t.Fatal(err)
					}
					utreexoState, numLeaves, err = idxType.FetchUtreexoState(dbTx, hash)
					return err
				})
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(expectState, utreexoState) {
					t.Fatalf("height %v, expected roots of:\n%v\nbut got:\n%v",
						i, expectState, utreexoState)
				}

				if numLeaves != expectNumLeaves {
					t.Fatalf("at height %d, expected numLeaves of %v but got %v",
						i, expectNumLeaves, numLeaves)
				}
			}
		}
	}
}

func compareSummary(this, other *bip183.UtreexoBlockSummary) error {
	if !this.BlockHash.IsEqual(&other.BlockHash) {
		return fmt.Errorf("expected %v, got %v", this.BlockHash, other.BlockHash)
	}

	if this.NumAdds != other.NumAdds {
		return fmt.Errorf("expected numadds of %v, got %v", this.NumAdds, other.NumAdds)
	}

	if len(this.BlockTargets) != len(other.BlockTargets) {
		return fmt.Errorf("expected %v, got %v", len(this.BlockTargets), len(other.BlockTargets))
	}
	for i := range this.BlockTargets {
		if this.BlockTargets[i] != other.BlockTargets[i] {
			return fmt.Errorf("expected %v, got %v", this.BlockTargets, other.BlockTargets)
		}
	}

	return nil
}

func compareBlockSummaryState(indexes []Indexer, blockHash *chainhash.Hash) error {
	var err error
	var flatMsg *bip183.UtreexoBlockSummary
	var msg *bip183.UtreexoBlockSummary

	for _, indexer := range indexes {
		switch idxType := indexer.(type) {
		case *FlatUtreexoProofIndex:
			flatMsg, err = idxType.fetchBlockSummary(blockHash)
			if err != nil {
				return err
			}

		case *UtreexoProofIndex:
			height, err := idxType.chain.BlockHeightByHash(blockHash)
			if err != nil {
				return err
			}
			prevHash, err := idxType.chain.BlockHashByHeight(height - 1)
			if err != nil {
				return err
			}

			msg, err = idxType.fetchBlockSummary(blockHash, prevHash)
			if err != nil {
				return err
			}
		}
	}

	return compareSummary(flatMsg, msg)
}

func compareUtreexoRootsState(indexes []Indexer, blockHash *chainhash.Hash) error {
	var err error
	var flatMsg *bip183.MsgUtreexoRoot
	var msg *bip183.MsgUtreexoRoot
	for _, indexer := range indexes {
		switch idxType := indexer.(type) {
		case *FlatUtreexoProofIndex:
			flatMsg, err = idxType.FetchMsgUtreexoRoot(blockHash)
			if err != nil {
				return err
			}

		case *UtreexoProofIndex:
			msg, err = idxType.FetchMsgUtreexoRoot(blockHash)
			if err != nil {
				return err
			}
		}
	}

	if flatMsg.NumLeaves != msg.NumLeaves {
		return fmt.Errorf("expected %v, got %v", flatMsg.NumLeaves, msg.NumLeaves)
	}

	if flatMsg.Target != msg.Target {
		return fmt.Errorf("expected %v, got %v", flatMsg.Target, msg.Target)
	}

	if !flatMsg.BlockHash.IsEqual(&msg.BlockHash) {
		return fmt.Errorf("expected %v, got %v", flatMsg.BlockHash, msg.BlockHash)
	}

	if len(flatMsg.Roots) != len(msg.Roots) {
		return fmt.Errorf("expected %v, got %v", len(flatMsg.Roots), len(msg.Roots))
	}
	for i := range flatMsg.Roots {
		if flatMsg.Roots[i] != msg.Roots[i] {
			return fmt.Errorf("expected %v, got %v", flatMsg.Roots[i], msg.Roots[i])
		}
	}

	if len(flatMsg.Proof) != len(msg.Proof) {
		return fmt.Errorf("expected %v, got %v", len(flatMsg.Proof), len(msg.Proof))
	}
	for i := range flatMsg.Proof {
		if flatMsg.Proof[i] != msg.Proof[i] {
			return fmt.Errorf("expected %v, got %v", flatMsg.Proof[i], msg.Proof[i])
		}
	}

	return nil
}

func TestUtreexoRootsAndSummaryState(t *testing.T) {
	t.Parallel()

	chain, indexes, params, _, tearDown := indexersTestChain(t)
	defer tearDown()

	var allSpends []*blockchain.SpendableOut
	var nextSpends []*blockchain.SpendableOut

	// Number of blocks we'll generate for the test.
	maxHeight := int32(300)

	nextBlock := btcutil.NewBlock(params.GenesisBlock)
	nextBlock.SetHeight(0)
	for i := int32(1); i <= maxHeight; i++ {
		newBlock, newSpendableOuts, err := blockchain.AddBlock(chain, nextBlock, nextSpends)
		if err != nil {
			t.Fatal(err)
		}
		nextBlock = newBlock

		allSpends = append(allSpends, newSpendableOuts...)

		var nextSpendsTmp []*blockchain.SpendableOut
		for j := 0; j < len(allSpends); j++ {
			randIdx := rand.Intn(len(allSpends))

			spend := allSpends[randIdx]                                       // get
			allSpends = append(allSpends[:randIdx], allSpends[randIdx+1:]...) // delete
			nextSpendsTmp = append(nextSpendsTmp, spend)
		}
		nextSpends = nextSpendsTmp

		err = compareUtreexoRootsState(indexes, newBlock.Hash())
		if err != nil {
			t.Fatal(err)
		}

		err = compareBlockSummaryState(indexes, newBlock.Hash())
		if err != nil {
			t.Fatal(err)
		}
	}

	bestHash := chain.BestSnapshot().Hash
	err := chain.InvalidateBlock(&bestHash)
	if err != nil {
		t.Fatal(err)
	}

	bestHash = chain.BestSnapshot().Hash
	err = compareUtreexoRootsState(indexes, &bestHash)
	if err != nil {
		t.Fatal(err)
	}

	err = compareBlockSummaryState(indexes, &bestHash)
	if err != nil {
		t.Fatal(err)
	}

	blockHeights := []int32{1, 2, 3, 4}
	blockHashes := make([]*chainhash.Hash, 0, len(blockHeights))
	for _, height := range blockHeights {
		hash, err := chain.BlockHashByHeight(height)
		if err != nil {
			t.Fatal(err)
		}

		blockHashes = append(blockHashes, hash)
	}
}

// checkTTLsAfterUndo undoes 20 blocks and checks that the ttls match up against the expected values.
func checkTTLsAfterUndo(t *testing.T, expected [][]bip183.TTLInfo, indexes []Indexer, chain *blockchain.BlockChain) {
	hashes := make([]chainhash.Hash, 0, len(expected))

	bestSnapshot := chain.BestSnapshot()
	for h := bestSnapshot.Height; h > bestSnapshot.Height-20; h-- {
		// Check if the ttls match up to the previous block.
		for _, indexer := range indexes {
			switch idxType := indexer.(type) {
			case *FlatUtreexoProofIndex:
				ttl, err := idxType.fetchTTLs(h)
				if err != nil {
					t.Fatal(err)
				}
				require.Equal(t, expected[h-1], ttl)
			}
		}

		// Undo a block.
		bestHash := chain.BestSnapshot().Hash
		hashes = append(hashes, bestHash)
		err := chain.InvalidateBlock(&bestHash)
		if err != nil {
			t.Fatal(err)
		}
	}

	for i := len(hashes) - 1; i >= 0; i-- {
		hash := hashes[i]

		// Re-do the block.
		err := chain.ReconsiderBlock(&hash)
		if err != nil {
			t.Fatal(err)
		}

		// Check if the ttls still match up.
		bestHeight := chain.BestSnapshot().Height
		for _, indexer := range indexes {
			switch idxType := indexer.(type) {
			case *FlatUtreexoProofIndex:
				ttl, err := idxType.fetchTTLs(bestHeight)
				if err != nil {
					t.Fatal(err)
				}
				require.Equal(t, expected[bestHeight-1], ttl)
			}
		}
	}
}

// checkTTLFetch checks that the FetchTTL method returns the correct ttls and proof for it.
func checkTTLFetch(t *testing.T, idx *FlatUtreexoProofIndex, pollard *utreexo.Pollard, stump utreexo.Stump, height int32) {
	// Set the block ttl state with the pollard.
	idx.blockTTLState = append(idx.blockTTLState, *pollard)

	for h := int32(1); h <= height; h++ {
		// Fetch a single ttl.
		msgTTL, err := idx.FetchTTLs(uint32(pollard.NumLeaves), uint32(h), 0)
		if err != nil {
			t.Fatal(err)
		}

		// Grab the targets and hashes.
		ttls := msgTTL.TTLs
		ttlHashes := make([]utreexo.Hash, 0, len(ttls))
		ttlTargets := make([]uint64, 0, len(ttls))
		for _, ttl := range ttls {
			buf := bytes.NewBuffer(make([]byte, 0, ttl.SerializeSize()))
			err := ttl.Serialize(buf)
			if err != nil {
				t.Fatal(err)
			}

			ttlTargets = append(ttlTargets, uint64(ttl.BlockHeight))
			ttlHashes = append(ttlHashes, sha256.Sum256(buf.Bytes()))
		}

		// Prove against the stump.
		proof := utreexo.Proof{Targets: ttlTargets, Proof: msgTTL.ProofHashes}
		_, err = utreexo.Verify(stump, ttlHashes, proof)
		if err != nil {
			t.Fatal(err)
		}
	}

	// reset the block ttl state.
	idx.blockTTLState = idx.blockTTLState[:0]
}

func checkTTLRoots(t *testing.T, maxHeight int32, expected []utreexo.Stump, indexes []Indexer) {
	for i := int32(1); i <= maxHeight; i++ {
		for _, indexer := range indexes {
			switch idxType := indexer.(type) {
			case *FlatUtreexoProofIndex:
				gotPollard, err := idxType.initTTLState(i)
				if err != nil {
					t.Fatal(err)
				}
				gotStump := utreexo.Stump{
					Roots:     gotPollard.GetRoots(),
					NumLeaves: gotPollard.GetNumLeaves(),
				}

				require.Equal(t, expected[i-1], gotStump)
				checkTTLFetch(t, idxType, gotPollard, gotStump, i)
			}
		}
	}
}

func TestTTLs(t *testing.T) {
	t.Parallel()

	chain, indexes, params, _, tearDown := indexersTestChain(t)
	defer tearDown()

	var allSpends []*blockchain.SpendableOut
	var nextSpends []*blockchain.SpendableOut

	// Number of blocks we'll generate for the test.
	maxHeight := int32(420)

	expectedStumps := make([]utreexo.Stump, 0, maxHeight)
	expectAfterUndoTTLs := make([][]bip183.TTLInfo, 0, maxHeight)

	nextBlock := btcutil.NewBlock(params.GenesisBlock)
	nextBlock.SetHeight(0)
	for i := int32(1); i <= maxHeight; i++ {
		newBlock, newSpendableOuts, err := blockchain.AddBlock(chain, nextBlock, nextSpends)
		if err != nil {
			t.Fatal(err)
		}
		nextBlock = newBlock

		allSpends = append(allSpends, newSpendableOuts...)

		var nextSpendsTmp []*blockchain.SpendableOut
		for j := 0; j < len(allSpends); j++ {
			randIdx := rand.Intn(len(allSpends))

			spend := allSpends[randIdx]                                       // get
			allSpends = append(allSpends[:randIdx], allSpends[randIdx+1:]...) // delete
			nextSpendsTmp = append(nextSpendsTmp, spend)
		}
		nextSpends = nextSpendsTmp

		for _, indexer := range indexes {
			switch idxType := indexer.(type) {
			case *FlatUtreexoProofIndex:
				ttl, err := idxType.fetchTTLs(i)
				if err != nil {
					t.Fatal(err)
				}
				expectAfterUndoTTLs = append(expectAfterUndoTTLs, ttl)
			}
		}

		for _, indexer := range indexes {
			switch idxType := indexer.(type) {
			case *FlatUtreexoProofIndex:
				stump := utreexo.Stump{}

				// Add block 0 ttls.
				emptyTTL := bip183.UtreexoTTL{}
				buf := bytes.NewBuffer(make([]byte, 0, emptyTTL.SerializeSize()))
				err = emptyTTL.Serialize(buf)
				if err != nil {
					t.Fatal(err)
				}
				_, err = stump.Update(nil, []utreexo.Hash{sha256.Sum256(buf.Bytes())}, utreexo.Proof{})
				if err != nil {
					t.Fatal(err)
				}

				for h := int32(1); h <= i; h++ {
					ttls, err := idxType.fetchTTLs(h)
					if err != nil {
						t.Fatal(err)
					}

					ttl := bip183.UtreexoTTL{
						BlockHeight: uint32(h),
						TTLs:        ttls,
					}

					buf := bytes.NewBuffer(make([]byte, 0, ttl.SerializeSize()))
					err = ttl.Serialize(buf)
					if err != nil {
						t.Fatal(err)
					}
					rootHash := sha256.Sum256(buf.Bytes())

					_, err = stump.Update(nil, []utreexo.Hash{rootHash}, utreexo.Proof{})
					if err != nil {
						t.Fatal(err)
					}
				}

				expectedStumps = append(expectedStumps, stump)
			}
		}
	}

	checkTTLRoots(t, maxHeight, expectedStumps, indexes)
	checkTTLsAfterUndo(t, expectAfterUndoTTLs, indexes, chain)
}

// TestIndexFlushFailurePreservesConnectedState checks that a committed block
// stays connected and is notified even when flushing its indexes fails.
func TestIndexFlushFailurePreservesConnectedState(t *testing.T) {
	// Boilerplate setup: create a chain with a utreexo proof index.
	setup := func(t *testing.T) (*blockchain.BlockChain, *UtreexoProofIndex, *btcutil.Block) {
		t.Helper()
		params := chaincfg.RegressionNetParams

		dbPath := t.TempDir()
		db, err := database.Create(testDbType, dbPath, blockDataNet)
		require.NoError(t, err)
		t.Cleanup(func() { db.Close() })

		// A one byte cache budget makes each block require an index flush.
		idx, err := NewUtreexoProofIndex(db, false, 1, &params, dbPath, db.Flush)
		require.NoError(t, err)
		chain, err := blockchain.New(&blockchain.Config{
			DB:               db,
			ChainParams:      &params,
			TimeSource:       blockchain.NewMedianTime(),
			SigCache:         txscript.NewSigCache(1000),
			UtxoCacheMaxSize: 10 * 1024 * 1024,
			IndexManager:     NewManager(db, []Indexer{idx}),
		})
		require.NoError(t, err)
		t.Cleanup(func() { idx.CloseUtreexoState() })

		prev := btcutil.NewBlock(params.GenesisBlock)
		prev.SetHeight(0)
		block, _ := blockchain.NewBlock(chain, prev, nil)
		return chain, idx, block
	}

	tests := []struct {
		name  string
		setup func(*testing.T) (*blockchain.BlockChain, *UtreexoProofIndex, *btcutil.Block)
		err   error
	}{
		{name: "flush error", setup: setup, err: errors.New("index flush failure")},
		{name: "database corruption", setup: setup, err: database.Error{
			ErrorCode: database.ErrCorruption, Description: "index corruption",
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			chain, idx, block := test.setup(t)

			// Test setup: check connected state and inject a flush failure.
			var notifications []blockchain.NotificationType
			chain.Subscribe(func(notification *blockchain.Notification) {
				notifications = append(notifications, notification.Type)
			})
			checkState := func() {
				t.Helper()

				// The snapshot and main chain must already reflect the committed block.
				state := chain.BestSnapshot()
				require.Equal(t, *block.Hash(), state.Hash)
				require.Equal(t, block.Height(), state.Height)
				require.True(t, chain.MainChainHasBlock(block.Hash()))

				// The indexer tip in the database must match the published snapshot.
				var tipHash *chainhash.Hash
				var tipHeight int32
				err := idx.db.View(func(dbTx database.Tx) error {
					var err error
					tipHash, tipHeight, err = dbFetchIndexerTip(dbTx, idx.Key())
					return err
				})
				require.NoError(t, err)
				require.Equal(t, state.Hash, *tipHash)
				require.Equal(t, state.Height, tipHeight)
			}
			idx.config.FlushMainDB = func() error {
				checkState()
				require.Empty(t, notifications)
				return test.err
			}

			// Test: the flush error reaches the caller after the committed
			// block's state and notification are published.
			_, _, err := chain.ProcessBlock(utreexoblock.New(block), blockchain.BFNone)
			require.Equal(t, test.err, err)
			checkState()

			// Subscribers must receive NTBlockConnected before the flush error is returned.
			require.Equal(t, []blockchain.NotificationType{
				blockchain.NTBlockConnected,
			}, notifications)
		})
	}
}

func TestBridgeNodeSSTableFlush(t *testing.T) {
	t.Parallel()

	chain, indexes, params, indexManager, tearDown := indexersTestChain(t)
	defer tearDown()

	var allSpends []*blockchain.SpendableOut
	var nextSpends []*blockchain.SpendableOut

	// Number of blocks we'll generate for the test.
	midHeight := int32(10)
	maxHeight := int32(300)

	nextBlock := btcutil.NewBlock(params.GenesisBlock)
	nextBlock.SetHeight(0)
	for i := int32(1); i <= midHeight; i++ {
		newBlock, newSpendableOuts, err := blockchain.AddBlock(chain, nextBlock, nextSpends)
		if err != nil {
			t.Fatal(err)
		}
		nextBlock = newBlock

		allSpends = append(allSpends, newSpendableOuts...)

		var nextSpendsTmp []*blockchain.SpendableOut
		for j := 0; j < len(allSpends); j++ {
			randIdx := rand.Intn(len(allSpends))

			spend := allSpends[randIdx]                                       // get
			allSpends = append(allSpends[:randIdx], allSpends[randIdx+1:]...) // delete
			nextSpendsTmp = append(nextSpendsTmp, spend)
		}
		nextSpends = nextSpendsTmp

		if i%10 == 0 {
			// Commit the two base blocks to DB
			if err := chain.FlushUtxoCache(blockchain.FlushRequired); err != nil {
				t.Fatalf("TestBridgeNodeSSTableFlush fail. Unexpected error while flushing cache: %v", err)
			}
		}
	}

	// Close the databases so that they can be initialized again
	// to generate the undo data.
	for _, indexer := range indexes {
		switch idxType := indexer.(type) {
		case *FlatUtreexoProofIndex:
			err := idxType.CloseUtreexoState()
			if err != nil {
				t.Fatal(err)
			}
		case *UtreexoProofIndex:
			err := idxType.CloseUtreexoState()
			if err != nil {
				t.Fatal(err)
			}
		}
	}

	// Here we generate the undo data and delete the proof files.
	err := indexManager.Init(chain, nil)
	if err != nil {
		t.Fatal(err)
	}

	for i := midHeight + 1; i <= maxHeight; i++ {
		newBlock, newSpendableOuts, err := blockchain.AddBlock(chain, nextBlock, nextSpends)
		if err != nil {
			t.Fatal(err)
		}
		nextBlock = newBlock

		allSpends = append(allSpends, newSpendableOuts...)

		var nextSpendsTmp []*blockchain.SpendableOut
		for j := 0; j < len(allSpends); j++ {
			randIdx := rand.Intn(len(allSpends))

			spend := allSpends[randIdx]                                       // get
			allSpends = append(allSpends[:randIdx], allSpends[randIdx+1:]...) // delete
			nextSpendsTmp = append(nextSpendsTmp, spend)
		}
		nextSpends = nextSpendsTmp

		if i%10 == 0 {
			// Commit the two base blocks to DB
			if err := chain.FlushUtxoCache(blockchain.FlushRequired); err != nil {
				t.Fatalf("TestBridgeNodeSSTableFlush fail. Unexpected error while flushing cache: %v", err)
			}
		}
	}
}

// cfIndexClosingInterrupt wraps a CfIndex so that its first ConnectBlock
// closes the supplied interrupt channel. The catchup loop's interrupt
// branch then fires on an iteration where the loop's blockhash is not
// the utreexo indexer's tip.
type cfIndexClosingInterrupt struct {
	*CfIndex
	interrupt chan struct{}
}

func (c *cfIndexClosingInterrupt) ConnectBlock(dbTx database.Tx, block *btcutil.Block, stxos []blockchain.SpentTxOut) error {
	close(c.interrupt)
	return c.CfIndex.ConnectBlock(dbTx, block, stxos)
}

// TestCatchupPreservesUtreexoConsistencyHash checks that the manager's
// catchup loop does not overwrite the on-disk utreexo consistency hash
// when utreexo is already at the chain tip and a different indexer is
// catching up. If it did, initConsistentUtreexoState would try to re-apply
// already-applied blocks on the next start and corrupt the forest.
func TestCatchupPreservesUtreexoConsistencyHash(t *testing.T) {
	t.Parallel()

	chain, indexes, params, mgr, tearDown := indexersTestChain(t)
	defer tearDown()

	// Mine one block so that the utreexo index is now at block 1.
	// The catchup loop will start at genesis for the lagging cfindex
	// below, so the blockhash the cfindex passes to Flush won't match
	// the utreexo indexer's tip.
	genesis := btcutil.NewBlock(params.GenesisBlock)
	genesis.SetHeight(0)
	_, _, err := blockchain.AddBlock(chain, genesis, nil)
	require.NoError(t, err)
	tipHash := chain.BestSnapshot().Hash

	// state.Close writes the chain tip as the consistency hash and
	// releases file handles so the next Init can re-open the forest.
	forEachUtreexoState := func(fn func(*UtreexoState)) {
		for _, indexer := range indexes {
			switch i := indexer.(type) {
			case *UtreexoProofIndex:
				fn(i.utreexoState)
			case *FlatUtreexoProofIndex:
				fn(i.utreexoState)
			}
		}
	}
	forEachUtreexoState(func(us *UtreexoState) {
		require.NoError(t, us.state.Close(tipHash))
	})

	// Append a lagging cfindex so that Manager.Init runs its catchup
	// loop, which feeds blocks to indexers whose tip is behind the
	// chain. On the first iteration (genesis), the cfindex closes the
	// interrupt channel from inside its ConnectBlock, so the loop's
	// interrupt branch fires and calls Flush with the genesis blockhash,
	// which is not the utreexo indexer's tip.
	interrupt := make(chan struct{})
	mgr.enabledIndexes = append(mgr.enabledIndexes,
		&cfIndexClosingInterrupt{CfIndex: NewCfIndex(mgr.db, params), interrupt: interrupt},
	)
	require.Equal(t, errInterruptRequested, mgr.Init(chain, interrupt))

	forEachUtreexoState(func(us *UtreexoState) {
		got, err := us.state.ReadConsistencyHash()
		require.NoError(t, err)
		require.Equal(t, tipHash[:], got[:])
	})
}

// flatForestTestSem bounds the number of concurrent FlatUtreexoProofIndex
// tests running in parallel. Each utreexo.Forest mmaps multi-terabyte sparse
// virtual regions (WAL + forest data), so unbounded t.Parallel() fan-out on
// high-core hosts can exhaust the 47-bit user virtual address space.
var flatForestTestSem = make(chan struct{}, 4)

func acquireFlatForestSlot(t *testing.T) {
	t.Helper()
	flatForestTestSem <- struct{}{}
	t.Cleanup(func() { <-flatForestTestSem })
}

// TestFlatUtreexoPrunedDisconnectEmptyBlock verifies that a pruned flat utreexo
// proof index disconnects coinbase-only (zero-spend) blocks without panicking,
// restores exact accumulator roots, and rejects missing/legacy placeholder undo
// records on spending blocks before mutating the forest.
func TestFlatUtreexoPrunedDisconnectEmptyBlock(t *testing.T) {
	t.Parallel()
	acquireFlatForestSlot(t)

	params := regtestParams()
	dbPath := t.TempDir()
	db, err := database.Create(testDbType, dbPath, blockDataNet)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })

	idx, err := NewFlatUtreexoProofIndex(true, &params, 50*1024*1024, dbPath, db.Flush)
	require.NoError(t, err)
	chain, err := blockchain.New(&blockchain.Config{
		DB:               db,
		ChainParams:      &params,
		TimeSource:       blockchain.NewMedianTime(),
		SigCache:         txscript.NewSigCache(1000),
		UtxoCacheMaxSize: 10 * 1024 * 1024,
		IndexManager:     NewManager(db, []Indexer{idx}),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = idx.CloseUtreexoState() })

	// snap records the utreexo accumulator state (roots and leaf count)
	// after connecting each block so we can verify that disconnecting
	// restores the exact prior state. snaps[h-1] holds the snapshot at
	// height h.
	type snap struct {
		roots     []utreexo.Hash
		numLeaves uint64
	}
	var snaps []snap
	var spends []*blockchain.SpendableOut

	// Connect: height 1 (empty), height 2 (empty), height 3 (spends height 1),
	// height 4 (empty).
	prev := btcutil.NewBlock(params.GenesisBlock)
	prev.SetHeight(0)
	for h := int32(1); h <= 4; h++ {
		var toSpend []*blockchain.SpendableOut
		if h == 3 {
			toSpend = spends[:1]
			spends = spends[1:]
		}
		blk, outs, err := blockchain.AddBlock(chain, prev, toSpend)
		require.NoError(t, err)
		spends = append(spends, outs...)
		prev = blk

		snaps = append(snaps, snap{
			roots:     slices.Clone(idx.utreexoState.state.GetRoots()),
			numLeaves: idx.utreexoState.state.GetNumLeaves(),
		})
	}

	// Disconnect heights 4 (empty), 3 (spending), and 2 (empty).
	for h := int32(4); h >= 2; h-- {
		blk, err := chain.BlockByHeight(h)
		require.NoError(t, err)
		stxos, err := chain.FetchSpendJournal(blk.Block)
		require.NoError(t, err)

		require.NoError(t, idx.DisconnectBlock(nil, blk.Block, stxos))

		want := snaps[h-2]
		require.Equal(t, want.numLeaves, idx.utreexoState.state.GetNumLeaves(), "height %d numLeaves", h-1)
		require.Equal(t, want.roots, idx.utreexoState.state.GetRoots(), "height %d roots", h-1)
	}
}

// TestFlatUtreexoPrunedRejectsPlaceholderUndo checks that DisconnectBlock
// rejects both the new zero-byte archival placeholder and legacy 12-byte
// empty-proof placeholders when disconnecting a block with spends, leaving the
// accumulator untouched.
func TestFlatUtreexoPrunedRejectsPlaceholderUndo(t *testing.T) {
	t.Parallel()
	acquireFlatForestSlot(t)

	legacySentinel, err := serializeUndoBlock(&utreexo.Proof{}, nil)
	require.NoError(t, err)

	cases := []struct {
		name        string
		placeholder []byte
	}{
		{name: "zero_byte_sentinel", placeholder: emptyUndoBlock},
		{name: "legacy_empty_proof_sentinel", placeholder: legacySentinel},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			params := regtestParams()
			dbPath := t.TempDir()
			db, err := database.Create(testDbType, dbPath, blockDataNet)
			require.NoError(t, err)
			t.Cleanup(func() { db.Close() })

			idx, err := NewFlatUtreexoProofIndex(true, &params, 50*1024*1024, dbPath, db.Flush)
			require.NoError(t, err)
			chain, err := blockchain.New(&blockchain.Config{
				DB:               db,
				ChainParams:      &params,
				TimeSource:       blockchain.NewMedianTime(),
				SigCache:         txscript.NewSigCache(1000),
				UtxoCacheMaxSize: 10 * 1024 * 1024,
				IndexManager:     NewManager(db, []Indexer{idx}),
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = idx.CloseUtreexoState() })

			// Mine a coinbase-only block followed by a block that spends its
			// output so disconnecting block 2 requires real undo data.
			prev := btcutil.NewBlock(params.GenesisBlock)
			prev.SetHeight(0)
			blk1, outs1, err := blockchain.AddBlock(chain, prev, nil)
			require.NoError(t, err)
			blk2, _, err := blockchain.AddBlock(chain, blk1, outs1[:1])
			require.NoError(t, err)

			// Snapshot the accumulator before attempting the disconnect so we
			// can confirm it stays untouched, then overwrite block 2's undo
			// entry with the placeholder to simulate missing/legacy undo data.
			rootsBefore := idx.utreexoState.state.GetRoots()
			leavesBefore := idx.utreexoState.state.GetNumLeaves()
			require.NoError(t, idx.undoState.DisconnectBlock(2))
			require.NoError(t, idx.undoState.StoreData(2, tc.placeholder))

			// Disconnecting a spending block against a placeholder must fail
			// before mutating the accumulator.
			stxos, err := chain.FetchSpendJournal(blk2)
			require.NoError(t, err)
			require.Error(t, idx.DisconnectBlock(nil, blk2, stxos))
			require.Equal(t, leavesBefore, idx.utreexoState.state.GetNumLeaves())
			require.Equal(t, rootsBefore, idx.utreexoState.state.GetRoots())
		})
	}
}

// TestFlatUtreexoArchivalToPrunedRestart verifies that restarting an archival
// flat utreexo proof index with a freshly constructed pruned instance migrates
// undo blocks cleanly without panicking on uninitialized flatfile states,
// removes archival proof/TTL directories, and supports reorgs afterwards.
//
// The test runs in five steps:
//  1. Build a 10-block chain with an archival index, mixing coinbase-only and
//     spending blocks, and snapshot the utreexo state at every height.
//  2. Flush and close the archival index to simulate a clean shutdown.
//  3. Restart against the same datadir with a fresh pruned index to trigger
//     archival-to-pruned migration during Init.
//  4. Verify that archival-only flat-file directories were removed and that
//     historical proof lookups fail.
//  5. Disconnect blocks backwards through the migrated undo data and confirm
//     the accumulator matches each pre-migration snapshot.
func TestFlatUtreexoArchivalToPrunedRestart(t *testing.T) {
	t.Parallel()
	acquireFlatForestSlot(t)

	// Create isolated regtest params (with CoinbaseMaturity=1) and a temporary
	// database directory so the test writes its own flat files and can run in
	// parallel with other tests.
	params := regtestParams()
	dbPath := t.TempDir()
	db, err := database.Create(testDbType, dbPath, blockDataNet)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })

	// Step 1: Start an archival flat utreexo proof index (pruned=false) and
	// attach it to a new blockchain. In archival mode the index stores full
	// proof, target, leaf-data, and TTL flat files while writing only empty
	// placeholders into undoState.
	archivalIdx, err := NewFlatUtreexoProofIndex(false, &params, 50*1024*1024, dbPath, db.Flush)
	require.NoError(t, err)
	chain, err := blockchain.New(&blockchain.Config{
		DB:               db,
		ChainParams:      &params,
		TimeSource:       blockchain.NewMedianTime(),
		SigCache:         txscript.NewSigCache(1000),
		UtxoCacheMaxSize: 10 * 1024 * 1024,
		IndexManager:     NewManager(db, []Indexer{archivalIdx}),
	})
	require.NoError(t, err)

	// Connect 10 blocks on top of genesis, alternating between coinbase-only
	// blocks (height 1 and even heights) and spending blocks (odd heights >= 3)
	// so migration is exercised on both empty and non-empty proofs. Capture the
	// accumulator roots and leaf count after each block for later comparison.
	type snap struct {
		roots     []utreexo.Hash
		numLeaves uint64
	}
	var snaps []snap
	var spends []*blockchain.SpendableOut
	prev := btcutil.NewBlock(params.GenesisBlock)
	prev.SetHeight(0)
	const maxHeight = int32(10)
	for h := int32(1); h <= maxHeight; h++ {
		// Spend the oldest available output on odd heights once one exists;
		// leave height 1 and even heights coinbase-only.
		var toSpend []*blockchain.SpendableOut
		if h%2 == 1 && len(spends) > 0 {
			toSpend = spends[:1]
			spends = spends[1:]
		}
		blk, outs, err := blockchain.AddBlock(chain, prev, toSpend)
		require.NoError(t, err)
		spends = append(spends, outs...)
		prev = blk

		// Record the live utreexo state at height h (stored at snaps[h-1]).
		snaps = append(snaps, snap{
			roots:     slices.Clone(archivalIdx.utreexoState.state.GetRoots()),
			numLeaves: archivalIdx.utreexoState.state.GetNumLeaves(),
		})
	}

	// Step 2: Simulate a clean shutdown of the archival node by flushing the
	// UTXO cache to disk, closing the utreexo accumulator state, and closing
	// every flat-file handle so the restarted index can re-open and delete
	// archival files cleanly.
	require.NoError(t, chain.FlushUtxoCache(blockchain.FlushRequired))
	require.NoError(t, archivalIdx.CloseUtreexoState())
	for _, ff := range []*FlatFileState{
		&archivalIdx.targetState, &archivalIdx.proofState,
		&archivalIdx.leafDataState, &archivalIdx.ttlState,
		&archivalIdx.undoState, &archivalIdx.proofStatsState, &archivalIdx.rootsState,
	} {
		require.NoError(t, ff.Close())
	}

	// Step 3: Re-open the same datadir with a brand-new pruned index
	// (pruned=true), mimicking a real restart after enabling --prune. Because
	// NewFlatUtreexoProofIndex skips loading targetState, proofState,
	// leafDataState, ttlState, and proofStatsState in pruned mode, Manager.Init
	// must detect the archival files, temporarily open them to reconstruct real
	// undo records from the archival proofs, and replace the undo placeholders
	// without panicking on uninitialized flat-file states.
	prunedIdx, err := NewFlatUtreexoProofIndex(true, &params, 50*1024*1024, dbPath, db.Flush)
	require.NoError(t, err)
	prunedMgr := NewManager(db, []Indexer{prunedIdx})
	require.NoError(t, prunedMgr.Init(chain, nil))
	t.Cleanup(func() { _ = prunedIdx.CloseUtreexoState() })

	// Step 4: Confirm that migration deleted the archival-only flat-file
	// directories (proofs, targets, leaf data, TTLs, and proof stats) from disk
	// and that flushing the migrated pruned index succeeds without touching
	// the closed/removed archival handles.
	for _, name := range []string{
		flatUtreexoProofName, flatUtreexoTargetName,
		flatUtreexoLeafDataName, flatTTLsName,
		flatUtreexoProofStatsName,
	} {
		_, statErr := os.Stat(flatFilePath(dbPath, name))
		require.True(t, os.IsNotExist(statErr), "expected %s to be deleted", name)
	}
	bestHash := chain.BestSnapshot().Hash
	require.NoError(t, prunedIdx.Flush(&bestHash, blockchain.FlushRequired, true))

	// Confirm that historical proof queries now return an error because the
	// pruned index no longer serves archival proofs.
	_, err = prunedIdx.FetchUtreexoProof(maxHeight)
	require.Error(t, err)

	// Step 5: Reorg backwards from maxHeight down to height 2 using the
	// migrated undo blocks and verify that disconnecting both spending and
	// coinbase-only blocks restores the exact pre-migration accumulator state.
	for h := maxHeight; h >= 2; h-- {
		// Fetch block h and its spend journal so DisconnectBlock can unwind
		// the block's UTXO additions and deletions.
		blk, err := chain.BlockByHeight(h)
		require.NoError(t, err)
		stxos, err := chain.FetchSpendJournal(blk.Block)
		require.NoError(t, err)

		require.NoError(t, prunedIdx.DisconnectBlock(nil, blk.Block, stxos))

		// Verify the live accumulator state at height h-1 matches the snapshot
		// recorded in Step 1 (snaps is 0-indexed starting at height 1, so
		// height h-1 is stored at snaps[h-2]).
		want := snaps[h-2]
		require.Equal(t, want.numLeaves, prunedIdx.utreexoState.state.GetNumLeaves(), "height %d numLeaves", h-1)
		require.Equal(t, want.roots, prunedIdx.utreexoState.state.GetRoots(), "height %d roots", h-1)
	}
}

// TestFlatUtreexoArchivalToPrunedInterruptedRecovery verifies that restarting
// archival-to-pruned migration after an interruption during disconnect, store,
// or truncation below the 288-block undo window still converges undoState to
// the persisted index tip, deletes archival files, allows connecting new
// blocks, and supports disconnecting through the migrated window.
func TestFlatUtreexoArchivalToPrunedInterruptedRecovery(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		maxHeight    int32
		truncateTo   int32
		rewriteUntil int32
		disconnectTo int32
	}{
		{
			name:         "interrupted_mid_disconnect",
			maxHeight:    10,
			truncateTo:   8,
			disconnectTo: 2,
		},
		{
			name:         "interrupted_at_zero",
			maxHeight:    10,
			truncateTo:   0,
			disconnectTo: 2,
		},
		{
			name:         "interrupted_mid_store",
			maxHeight:    10,
			truncateTo:   0,
			rewriteUntil: 5,
			disconnectTo: 2,
		},
		{
			name:         "truncated_below_undo_window",
			maxHeight:    295,
			truncateTo:   3,
			disconnectTo: 288,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			acquireFlatForestSlot(t)

			params := regtestParams()
			dbPath := t.TempDir()
			db, err := database.Create(testDbType, dbPath, blockDataNet)
			require.NoError(t, err)
			t.Cleanup(func() { db.Close() })

			archivalIdx, err := NewFlatUtreexoProofIndex(false, &params, 50*1024*1024, dbPath, db.Flush)
			require.NoError(t, err)
			chain, err := blockchain.New(&blockchain.Config{
				DB:               db,
				ChainParams:      &params,
				TimeSource:       blockchain.NewMedianTime(),
				SigCache:         txscript.NewSigCache(1000),
				UtxoCacheMaxSize: 10 * 1024 * 1024,
				IndexManager:     NewManager(db, []Indexer{archivalIdx}),
			})
			require.NoError(t, err)

			type snap struct {
				roots     []utreexo.Hash
				numLeaves uint64
			}
			snaps := make([]snap, 0, tc.maxHeight+1)
			var spends []*blockchain.SpendableOut
			prev := btcutil.NewBlock(params.GenesisBlock)
			prev.SetHeight(0)
			for h := int32(1); h <= tc.maxHeight; h++ {
				var toSpend []*blockchain.SpendableOut
				if h%2 == 1 && len(spends) > 0 {
					toSpend = spends[:1]
					spends = spends[1:]
				}
				blk, outs, err := blockchain.AddBlock(chain, prev, toSpend)
				require.NoError(t, err)
				spends = append(spends, outs...)
				prev = blk

				snaps = append(snaps, snap{
					roots:     slices.Clone(archivalIdx.utreexoState.state.GetRoots()),
					numLeaves: archivalIdx.utreexoState.state.GetNumLeaves(),
				})
			}

			// Simulate an interrupted migration by truncating undoState (and
			// optionally rewriting a partial prefix of real undo records) while
			// archival proof files remain on disk.
			for h := tc.maxHeight; h > tc.truncateTo; h-- {
				require.NoError(t, archivalIdx.undoState.DisconnectBlock(h))
			}
			for h := tc.truncateTo + 1; h <= tc.rewriteUntil; h++ {
				ud, err := archivalIdx.fetchUtreexoProof(h)
				require.NoError(t, err)
				blk, err := chain.BlockByHeight(h)
				require.NoError(t, err)
				delHashes, err := chain.ReconstructUData(ud, *blk.Hash())
				require.NoError(t, err)
				require.NoError(t, archivalIdx.storeUndoBlock(h, &ud.AccProof, delHashes))
			}
			require.NoError(t, archivalIdx.undoState.Sync())

			require.NoError(t, chain.FlushUtxoCache(blockchain.FlushRequired))
			require.NoError(t, archivalIdx.CloseUtreexoState())
			for _, ff := range []*FlatFileState{
				&archivalIdx.targetState, &archivalIdx.proofState,
				&archivalIdx.leafDataState, &archivalIdx.ttlState,
				&archivalIdx.undoState, &archivalIdx.proofStatsState, &archivalIdx.rootsState,
			} {
				require.NoError(t, ff.Close())
			}

			// Restart with a fresh pruned index through blockchain.New, which
			// triggers Manager.Init -> FlatUtreexoProofIndex.Init -> migration.
			prunedIdx, err := NewFlatUtreexoProofIndex(true, &params, 50*1024*1024, dbPath, db.Flush)
			require.NoError(t, err)
			restartedChain, err := blockchain.New(&blockchain.Config{
				DB:               db,
				ChainParams:      &params,
				TimeSource:       blockchain.NewMedianTime(),
				SigCache:         txscript.NewSigCache(1000),
				UtxoCacheMaxSize: 10 * 1024 * 1024,
				IndexManager:     NewManager(db, []Indexer{prunedIdx}),
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = prunedIdx.CloseUtreexoState() })

			// undoState must converge to maxHeight and archival dirs must be deleted.
			require.Equal(t, tc.maxHeight, prunedIdx.undoState.BestHeight())
			for _, name := range []string{
				flatUtreexoProofName, flatUtreexoTargetName,
				flatUtreexoLeafDataName, flatTTLsName,
				flatUtreexoProofStatsName,
			} {
				_, statErr := os.Stat(flatFilePath(dbPath, name))
				require.True(t, os.IsNotExist(statErr), "expected %s to be deleted", name)
			}

			// Heights before the 288-block undo window (including any padded
			// placeholders) must cleanly report missing undo blocks.
			for h := int32(1); h <= tc.maxHeight-prunedUndoBlockWindow; h++ {
				_, _, err := prunedIdx.fetchUndoBlock(h)
				require.Error(t, err, "expected missing undo error at placeholder height %d", h)
			}

			// Connecting a new block past maxHeight must succeed (would fail with
			// height mismatch if undoState remained behind the tip).
			var nextSpend []*blockchain.SpendableOut
			if len(spends) > 0 {
				nextSpend = spends[:1]
			}
			_, _, err = blockchain.AddBlock(restartedChain, prev, nextSpend)
			require.NoError(t, err)
			require.Equal(t, tc.maxHeight+1, prunedIdx.undoState.BestHeight())

			// Disconnecting backwards from maxHeight+1 through the migrated
			// window must restore exact pre-migration accumulator snapshots.
			for h := tc.maxHeight + 1; h >= tc.disconnectTo; h-- {
				blk, err := restartedChain.BlockByHeight(h)
				require.NoError(t, err)
				stxos, err := restartedChain.FetchSpendJournal(blk.Block)
				require.NoError(t, err)

				require.NoError(t, prunedIdx.DisconnectBlock(nil, blk.Block, stxos))

				want := snaps[h-2]
				require.Equal(t, want.numLeaves, prunedIdx.utreexoState.state.GetNumLeaves(), "height %d numLeaves", h-1)
				require.Equal(t, want.roots, prunedIdx.utreexoState.state.GetRoots(), "height %d roots", h-1)
			}
		})
	}
}

// TestFlatUtreexoPrunedPipelineCatchUp verifies that enabling a pruned flat
// utreexo proof index on an existing chain catches up through the proof
// pipeline without panicking on uninitialized archival flatfiles, writes
// emptyUndoBlock placeholders before the trailing 288-block window and real
// undo blocks (including for coinbase-only blocks) inside it, and supports
// connecting new blocks and reorging backwards afterwards.
func TestFlatUtreexoPrunedPipelineCatchUp(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		maxHeight    int32
		disconnectTo int32
	}{
		{
			name:         "short_chain",
			maxHeight:    10,
			disconnectTo: 2,
		},
		{
			name:         "over_288_blocks",
			maxHeight:    420,
			disconnectTo: 133,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			acquireFlatForestSlot(t)

			params := regtestParams()
			dbPath := t.TempDir()
			db, err := database.Create(testDbType, dbPath, blockDataNet)
			require.NoError(t, err)
			t.Cleanup(func() { db.Close() })

			// Step 1: Build a chain with no flat utreexo proof index yet,
			// alternating coinbase-only and spending blocks. Keep a reference
			// synchronous pruned index on a separate temp dir so we can verify
			// that every pipeline-computed root matches ConnectBlock exactly.
			refDir := t.TempDir()
			refDB, err := database.Create(testDbType, refDir, blockDataNet)
			require.NoError(t, err)
			t.Cleanup(func() { refDB.Close() })
			refIdx, err := NewFlatUtreexoProofIndex(true, &params, 50*1024*1024, refDir, refDB.Flush)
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

			type snap struct {
				roots     []utreexo.Hash
				numLeaves uint64
			}
			snaps := make([]snap, tc.maxHeight+1)
			var spends []*blockchain.SpendableOut
			prev := btcutil.NewBlock(params.GenesisBlock)
			prev.SetHeight(0)
			for h := int32(1); h <= tc.maxHeight; h++ {
				var toSpend []*blockchain.SpendableOut
				if h%2 == 1 && len(spends) > 0 {
					toSpend = spends[:1]
					spends = spends[1:]
				}
				blk, outs, err := blockchain.AddBlock(chain, prev, toSpend)
				require.NoError(t, err)
				_, _, err = refChain.ProcessBlock(&utreexoblock.Block{Block: blk}, blockchain.BFNone)
				require.NoError(t, err)

				refStump, err := refIdx.fetchRoots(h)
				require.NoError(t, err)
				snaps[h] = snap{roots: refStump.Roots, numLeaves: refStump.NumLeaves}

				spends = append(spends, outs...)
				prev = blk
			}
			require.NoError(t, chain.FlushUtxoCache(blockchain.FlushRequired))

			// Step 2: Restart with a freshly created pruned flat index so
			// Manager.Init runs the proof pipeline over heights 1..maxHeight.
			prunedIdx, err := NewFlatUtreexoProofIndex(true, &params, 50*1024*1024, dbPath, db.Flush)
			require.NoError(t, err)
			restartedChain, err := blockchain.New(&blockchain.Config{
				DB:               db,
				ChainParams:      &params,
				TimeSource:       blockchain.NewMedianTime(),
				SigCache:         txscript.NewSigCache(1000),
				UtxoCacheMaxSize: 10 * 1024 * 1024,
				IndexManager:     NewManager(db, []Indexer{prunedIdx}),
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = prunedIdx.CloseUtreexoState() })

			require.Equal(t, tc.maxHeight, prunedIdx.undoState.BestHeight())
			require.Equal(t, tc.maxHeight, prunedIdx.rootsState.BestHeight())

			// Pruned catch-up must not create archival-only flatfile directories.
			for _, name := range []string{
				flatUtreexoProofName, flatUtreexoTargetName,
				flatUtreexoLeafDataName, flatTTLsName,
				flatUtreexoProofStatsName,
			} {
				_, statErr := os.Stat(flatFilePath(dbPath, name))
				require.True(t, os.IsNotExist(statErr), "expected %s not to exist", name)
			}

			// Every height's stored roots (both pipeline and synchronous tail)
			// must match the synchronous reference index exactly.
			for h := int32(1); h <= tc.maxHeight; h++ {
				gotStump, err := prunedIdx.fetchRoots(h)
				require.NoError(t, err)
				require.Equal(t, snaps[h].numLeaves, gotStump.NumLeaves, "height %d stored numLeaves", h)
				require.Equal(t, snaps[h].roots, gotStump.Roots, "height %d stored roots", h)
			}

			// The in-memory utreexoRootsState accumulator must also match the
			// synchronous reference right after catch-up (before any
			// DisconnectBlock rebuilds it), and FetchMsgUtreexoRoot must serve
			// matching targets and proofs for both pipelined and tail heights.
			require.Equal(t, refIdx.utreexoRootsState.GetNumLeaves(),
				prunedIdx.utreexoRootsState.GetNumLeaves())
			require.Equal(t, refIdx.utreexoRootsState.GetRoots(),
				prunedIdx.utreexoRootsState.GetRoots())
			checkRootHeights := []int32{1, tc.maxHeight}
			if tc.maxHeight > prunedUndoBlockWindow {
				checkRootHeights = append(checkRootHeights, 50, tc.maxHeight-(prunedUndoBlockWindow-1))
			}
			for _, h := range checkRootHeights {
				blkHash, err := restartedChain.BlockHashByHeight(h)
				require.NoError(t, err)
				wantMsg, err := refIdx.FetchMsgUtreexoRoot(blkHash)
				require.NoError(t, err)
				gotMsg, err := prunedIdx.FetchMsgUtreexoRoot(blkHash)
				require.NoError(t, err)
				require.Equal(t, wantMsg, gotMsg, "FetchMsgUtreexoRoot mismatch at height %d", h)
			}

			// Heights before the trailing 288-block undo window should hold
			// emptyUndoBlock placeholders; heights inside it should hold valid
			// undo blocks (including coinbase-only blocks).
			undoStart := tc.maxHeight - (prunedUndoBlockWindow - 1)
			for h := int32(1); h < undoStart; h++ {
				_, _, err := prunedIdx.fetchUndoBlock(h)
				require.Error(t, err, "expected placeholder error at height %d", h)
			}
			if undoStart < 1 {
				undoStart = 1
			}
			for h := undoStart; h <= tc.maxHeight; h++ {
				_, _, err := prunedIdx.fetchUndoBlock(h)
				require.NoError(t, err, "expected real undo block at height %d", h)
			}

			// Step 3: Connect one more block via the synchronous ConnectBlock
			// path, then disconnect backwards through the entire trailing
			// window (both spending and coinbase-only blocks) and confirm the
			// live accumulator matches every reference snapshot.
			var nextSpend []*blockchain.SpendableOut
			if len(spends) > 0 {
				nextSpend = spends[:1]
			}
			_, _, err = blockchain.AddBlock(restartedChain, prev, nextSpend)
			require.NoError(t, err)
			require.Equal(t, tc.maxHeight+1, prunedIdx.undoState.BestHeight())

			for h := tc.maxHeight + 1; h >= tc.disconnectTo; h-- {
				blk, err := restartedChain.BlockByHeight(h)
				require.NoError(t, err)
				stxos, err := restartedChain.FetchSpendJournal(blk.Block)
				require.NoError(t, err)

				require.NoError(t, prunedIdx.DisconnectBlock(nil, blk.Block, stxos))

				want := snaps[h-1]
				require.Equal(t, want.numLeaves, prunedIdx.utreexoState.state.GetNumLeaves(), "height %d numLeaves", h-1)
				require.Equal(t, want.roots, prunedIdx.utreexoState.state.GetRoots(), "height %d roots", h-1)
			}
		})
	}
}

// TestFlatUtreexoArchivalToPrunedDeletionRecovery verifies recovery when a
// crash interrupts archival-to-pruned migration after undoState has been
// rewritten and synced (staged proof_flat.removing + leftover archival dirs,
// or a partially deleted proof_flat from an older binary), and confirms that an
// incomplete proof_flat does not silently delete archival files when undoState
// has not yet been migrated.
func TestFlatUtreexoArchivalToPrunedDeletionRecovery(t *testing.T) {
	t.Parallel()

	type recoveryMode int
	const (
		modeRemovingDirAndLeftovers recoveryMode = iota
		modePartialMissingOffset
		modePartialMissingData
		modePartialEmptyDir
		modeIncompleteWithoutUndo
	)

	cases := []struct {
		name      string
		mode      recoveryMode
		expectErr bool
	}{
		{name: "removing_dir_and_leftover_dirs", mode: modeRemovingDirAndLeftovers},
		{name: "partial_proof_missing_offset", mode: modePartialMissingOffset},
		{name: "partial_proof_missing_data", mode: modePartialMissingData},
		{name: "partial_proof_empty_dir", mode: modePartialEmptyDir},
		{name: "incomplete_proof_without_migrated_undo", mode: modeIncompleteWithoutUndo, expectErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			acquireFlatForestSlot(t)

			params := regtestParams()
			dbPath := t.TempDir()
			db, err := database.Create(testDbType, dbPath, blockDataNet)
			require.NoError(t, err)
			t.Cleanup(func() { db.Close() })

			archivalIdx, err := NewFlatUtreexoProofIndex(false, &params, 50*1024*1024, dbPath, db.Flush)
			require.NoError(t, err)
			chain, err := blockchain.New(&blockchain.Config{
				DB:               db,
				ChainParams:      &params,
				TimeSource:       blockchain.NewMedianTime(),
				SigCache:         txscript.NewSigCache(1000),
				UtxoCacheMaxSize: 10 * 1024 * 1024,
				IndexManager:     NewManager(db, []Indexer{archivalIdx}),
			})
			require.NoError(t, err)

			type snap struct {
				roots     []utreexo.Hash
				numLeaves uint64
			}
			const maxHeight = int32(10)
			snaps := make([]snap, maxHeight+1)
			var spends []*blockchain.SpendableOut
			prev := btcutil.NewBlock(params.GenesisBlock)
			prev.SetHeight(0)
			for h := int32(1); h <= maxHeight; h++ {
				var toSpend []*blockchain.SpendableOut
				if h%2 == 1 && len(spends) > 0 {
					toSpend = spends[:1]
					spends = spends[1:]
				}
				blk, outs, err := blockchain.AddBlock(chain, prev, toSpend)
				require.NoError(t, err)
				spends = append(spends, outs...)
				prev = blk

				snaps[h] = snap{
					roots:     slices.Clone(archivalIdx.utreexoState.state.GetRoots()),
					numLeaves: archivalIdx.utreexoState.state.GetNumLeaves(),
				}
			}

			// For post-sync deletion interruption modes, rewrite and sync
			// undoState just as migrateArchivalToPruned does right before
			// removeArchivalFlatFiles().
			if tc.mode != modeIncompleteWithoutUndo {
				for h := maxHeight; h >= 1; h-- {
					require.NoError(t, archivalIdx.undoState.DisconnectBlock(h))
				}
				for h := int32(1); h <= maxHeight; h++ {
					ud, err := archivalIdx.fetchUtreexoProof(h)
					require.NoError(t, err)
					blk, err := chain.BlockByHeight(h)
					require.NoError(t, err)
					delHashes, err := chain.ReconstructUData(ud, *blk.Hash())
					require.NoError(t, err)
					require.NoError(t, archivalIdx.storeUndoBlock(h, &ud.AccProof, delHashes))
				}
				require.NoError(t, archivalIdx.undoState.Sync())
			}

			require.NoError(t, chain.FlushUtxoCache(blockchain.FlushRequired))
			require.NoError(t, archivalIdx.CloseUtreexoState())
			for _, ff := range []*FlatFileState{
				&archivalIdx.targetState, &archivalIdx.proofState,
				&archivalIdx.leafDataState, &archivalIdx.ttlState,
				&archivalIdx.undoState, &archivalIdx.proofStatsState, &archivalIdx.rootsState,
			} {
				require.NoError(t, ff.Close())
			}

			proofDir := flatFilePath(dbPath, flatUtreexoProofName)
			switch tc.mode {
			case modeRemovingDirAndLeftovers:
				require.NoError(t, os.Rename(proofDir, proofRemovingPath(dbPath)))
			case modePartialMissingOffset:
				require.NoError(t, os.Remove(filepath.Join(proofDir, offsetFileName)))
			case modePartialMissingData:
				require.NoError(t, os.Remove(filepath.Join(proofDir, flatUtreexoProofName+dataFileSuffix)))
			case modePartialEmptyDir, modeIncompleteWithoutUndo:
				require.NoError(t, os.Remove(filepath.Join(proofDir, offsetFileName)))
				require.NoError(t, os.Remove(filepath.Join(proofDir, flatUtreexoProofName+dataFileSuffix)))
			}

			prunedIdx, err := NewFlatUtreexoProofIndex(true, &params, 50*1024*1024, dbPath, db.Flush)
			require.NoError(t, err)
			restartedChain, err := blockchain.New(&blockchain.Config{
				DB:               db,
				ChainParams:      &params,
				TimeSource:       blockchain.NewMedianTime(),
				SigCache:         txscript.NewSigCache(1000),
				UtxoCacheMaxSize: 10 * 1024 * 1024,
				IndexManager:     NewManager(db, []Indexer{prunedIdx}),
			})
			if tc.expectErr {
				require.Error(t, err)
				// Archival directories must not have been deleted on failure.
				_, statErr := os.Stat(flatFilePath(dbPath, flatUtreexoTargetName))
				require.NoError(t, statErr)
				if prunedIdx.utreexoState != nil {
					if savedHash, hErr := prunedIdx.utreexoState.state.ReadConsistencyHash(); hErr == nil {
						_ = prunedIdx.utreexoState.state.Close(savedHash)
					}
				}
				_ = prunedIdx.undoState.Close()
				_ = prunedIdx.rootsState.Close()
				return
			}
			require.NoError(t, err)
			t.Cleanup(func() { _ = prunedIdx.CloseUtreexoState() })

			// Both the staged proof_flat.removing dir and every archival-only dir must be gone.
			_, statErr := os.Stat(proofRemovingPath(dbPath))
			require.True(t, os.IsNotExist(statErr), "expected staged proof_flat.removing dir to be deleted")
			for _, name := range archivalFlatFileNames {
				_, statErr := os.Stat(flatFilePath(dbPath, name))
				require.True(t, os.IsNotExist(statErr), "expected %s to be deleted", name)
			}

			// Connecting a new block and disconnecting through the migrated
			// window must succeed and match the live accumulator snapshots.
			_, _, err = blockchain.AddBlock(restartedChain, prev, spends[:1])
			require.NoError(t, err)
			for h := maxHeight + 1; h >= 2; h-- {
				blk, err := restartedChain.BlockByHeight(h)
				require.NoError(t, err)
				stxos, err := restartedChain.FetchSpendJournal(blk.Block)
				require.NoError(t, err)
				require.NoError(t, prunedIdx.DisconnectBlock(nil, blk.Block, stxos))

				want := snaps[h-1]
				require.Equal(t, want.numLeaves, prunedIdx.utreexoState.state.GetNumLeaves(), "height %d numLeaves", h-1)
				require.Equal(t, want.roots, prunedIdx.utreexoState.state.GetRoots(), "height %d roots", h-1)
			}
		})
	}
}

// TestFlatUtreexoArchivalRestartAfterPrunedMigration verifies that restarting
// a migrated pruned datadir with archival mode (--prune=0) is rejected before
// recreating empty archival dirs or corrupting the forest, and that a
// subsequent pruned restart still succeeds (including when empty archival dirs
// already exist on disk from an older binary).
func TestFlatUtreexoArchivalRestartAfterPrunedMigration(t *testing.T) {
	t.Parallel()
	acquireFlatForestSlot(t)

	params := regtestParams()
	dbPath := t.TempDir()
	db, err := database.Create(testDbType, dbPath, blockDataNet)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })

	// Step 1: Build an archival index and migrate it cleanly to pruned mode.
	archivalIdx, err := NewFlatUtreexoProofIndex(false, &params, 50*1024*1024, dbPath, db.Flush)
	require.NoError(t, err)
	chain, err := blockchain.New(&blockchain.Config{
		DB:               db,
		ChainParams:      &params,
		TimeSource:       blockchain.NewMedianTime(),
		SigCache:         txscript.NewSigCache(1000),
		UtxoCacheMaxSize: 10 * 1024 * 1024,
		IndexManager:     NewManager(db, []Indexer{archivalIdx}),
	})
	require.NoError(t, err)

	var spends []*blockchain.SpendableOut
	prev := btcutil.NewBlock(params.GenesisBlock)
	prev.SetHeight(0)
	const maxHeight = int32(6)
	for h := int32(1); h <= maxHeight; h++ {
		var toSpend []*blockchain.SpendableOut
		if h%2 == 1 && len(spends) > 0 {
			toSpend = spends[:1]
			spends = spends[1:]
		}
		blk, outs, err := blockchain.AddBlock(chain, prev, toSpend)
		require.NoError(t, err)
		spends = append(spends, outs...)
		prev = blk
	}
	require.NoError(t, chain.FlushUtxoCache(blockchain.FlushRequired))
	require.NoError(t, archivalIdx.CloseUtreexoState())
	for _, ff := range []*FlatFileState{
		&archivalIdx.targetState, &archivalIdx.proofState,
		&archivalIdx.leafDataState, &archivalIdx.ttlState,
		&archivalIdx.undoState, &archivalIdx.proofStatsState, &archivalIdx.rootsState,
	} {
		require.NoError(t, ff.Close())
	}

	// Complete the archival-to-pruned migration and shut down cleanly.
	prunedIdx, err := NewFlatUtreexoProofIndex(true, &params, 50*1024*1024, dbPath, db.Flush)
	require.NoError(t, err)
	migratedChain, err := blockchain.New(&blockchain.Config{
		DB:               db,
		ChainParams:      &params,
		TimeSource:       blockchain.NewMedianTime(),
		SigCache:         txscript.NewSigCache(1000),
		UtxoCacheMaxSize: 10 * 1024 * 1024,
		IndexManager:     NewManager(db, []Indexer{prunedIdx}),
	})
	require.NoError(t, err)
	require.NoError(t, migratedChain.FlushUtxoCache(blockchain.FlushRequired))
	require.NoError(t, prunedIdx.CloseUtreexoState())
	require.NoError(t, prunedIdx.undoState.Close())
	require.NoError(t, prunedIdx.rootsState.Close())

	// Step 2: Attempting to open the migrated datadir in archival mode must
	// fail without creating any archival directories.
	_, err = NewFlatUtreexoProofIndex(false, &params, 50*1024*1024, dbPath, db.Flush)
	require.Error(t, err)
	for _, name := range archivalFlatFileNames {
		_, statErr := os.Stat(flatFilePath(dbPath, name))
		require.True(t, os.IsNotExist(statErr), "expected %s not to be recreated", name)
	}

	// Step 3: Even if empty archival dirs already exist on disk (e.g. from an
	// older binary's accidental --prune=0 start), Init in archival mode must
	// reject them before opening or mutating the forest.
	for _, name := range archivalFlatFileNames {
		ff, err := loadFlatFileState(dbPath, name)
		require.NoError(t, err)
		require.NoError(t, ff.Close())
	}
	badArchivalIdx, err := NewFlatUtreexoProofIndex(false, &params, 50*1024*1024, dbPath, db.Flush)
	require.NoError(t, err)
	_, err = blockchain.New(&blockchain.Config{
		DB:               db,
		ChainParams:      &params,
		TimeSource:       blockchain.NewMedianTime(),
		SigCache:         txscript.NewSigCache(1000),
		UtxoCacheMaxSize: 10 * 1024 * 1024,
		IndexManager:     NewManager(db, []Indexer{badArchivalIdx}),
	})
	require.Error(t, err)
	require.Nil(t, badArchivalIdx.utreexoState)
	require.NoError(t, badArchivalIdx.closeArchivalFlatFiles())
	require.NoError(t, badArchivalIdx.undoState.Close())
	require.NoError(t, badArchivalIdx.rootsState.Close())

	// Step 4: Restarting in pruned mode must recover cleanly, remove the empty
	// archival dirs, and continue connecting blocks.
	recoveredIdx, err := NewFlatUtreexoProofIndex(true, &params, 50*1024*1024, dbPath, db.Flush)
	require.NoError(t, err)
	recoveredChain, err := blockchain.New(&blockchain.Config{
		DB:               db,
		ChainParams:      &params,
		TimeSource:       blockchain.NewMedianTime(),
		SigCache:         txscript.NewSigCache(1000),
		UtxoCacheMaxSize: 10 * 1024 * 1024,
		IndexManager:     NewManager(db, []Indexer{recoveredIdx}),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = recoveredIdx.CloseUtreexoState() })

	for _, name := range archivalFlatFileNames {
		_, statErr := os.Stat(flatFilePath(dbPath, name))
		require.True(t, os.IsNotExist(statErr), "expected %s to be removed on pruned recovery", name)
	}
	_, _, err = blockchain.AddBlock(recoveredChain, prev, spends[:1])
	require.NoError(t, err)
	require.Equal(t, maxHeight+1, recoveredIdx.undoState.BestHeight())
}

// TestFlatUtreexoArchivalToPrunedRejectsOrphanedTip verifies that attempting
// to migrate an archival flat index to pruned mode while its persisted tip is
// on an orphaned fork fails with an error instead of panicking or writing
// mismatched undo records and deleting archival proof files.
func TestFlatUtreexoArchivalToPrunedRejectsOrphanedTip(t *testing.T) {
	t.Parallel()
	acquireFlatForestSlot(t)

	params := regtestParams()
	dbPath := t.TempDir()
	db, err := database.Create(testDbType, dbPath, blockDataNet)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })

	archivalIdx, err := NewFlatUtreexoProofIndex(false, &params, 50*1024*1024, dbPath, db.Flush)
	require.NoError(t, err)
	chain, err := blockchain.New(&blockchain.Config{
		DB:               db,
		ChainParams:      &params,
		TimeSource:       blockchain.NewMedianTime(),
		SigCache:         txscript.NewSigCache(1000),
		UtxoCacheMaxSize: 10 * 1024 * 1024,
		IndexManager:     NewManager(db, []Indexer{archivalIdx}),
	})
	require.NoError(t, err)

	// Build 4 common blocks plus a 2-block branch A (coinbase-only at height 6A).
	var commonSpends []*blockchain.SpendableOut
	prev := btcutil.NewBlock(params.GenesisBlock)
	prev.SetHeight(0)
	for h := int32(1); h <= 4; h++ {
		blk, outs, err := blockchain.AddBlock(chain, prev, nil)
		require.NoError(t, err)
		commonSpends = append(commonSpends, outs...)
		prev = blk
	}
	commonTip := prev
	forkA1, _, err := blockchain.AddBlock(chain, commonTip, nil)
	require.NoError(t, err)
	_, _, err = blockchain.AddBlock(chain, forkA1, nil)
	require.NoError(t, err)

	// Shut down the archival index at tip 6A.
	require.NoError(t, chain.FlushUtxoCache(blockchain.FlushRequired))
	require.NoError(t, archivalIdx.CloseUtreexoState())
	for _, ff := range []*FlatFileState{
		&archivalIdx.targetState, &archivalIdx.proofState,
		&archivalIdx.leafDataState, &archivalIdx.ttlState,
		&archivalIdx.undoState, &archivalIdx.proofStatsState, &archivalIdx.rootsState,
	} {
		require.NoError(t, ff.Close())
	}

	// Reopen without the index, invalidate branch A, and mine a longer branch B
	// whose height 5B/6B spend outputs (more inputs than 5A/6A, which would
	// previously panic in ReconstructUData during migration).
	noIdxChain, err := blockchain.New(&blockchain.Config{
		DB:               db,
		ChainParams:      &params,
		TimeSource:       blockchain.NewMedianTime(),
		SigCache:         txscript.NewSigCache(1000),
		UtxoCacheMaxSize: 10 * 1024 * 1024,
	})
	require.NoError(t, err)
	require.NoError(t, noIdxChain.InvalidateBlock(forkA1.Hash()))
	forkB := commonTip
	for i := 0; i < 3; i++ {
		blk, _, err := blockchain.AddBlock(noIdxChain, forkB, commonSpends[i:i+1])
		require.NoError(t, err)
		forkB = blk
	}
	require.NoError(t, noIdxChain.FlushUtxoCache(blockchain.FlushRequired))

	// Restarting in pruned mode must return an error without panicking and
	// without deleting archival proof files.
	prunedIdx, err := NewFlatUtreexoProofIndex(true, &params, 50*1024*1024, dbPath, db.Flush)
	require.NoError(t, err)
	_, err = blockchain.New(&blockchain.Config{
		DB:               db,
		ChainParams:      &params,
		TimeSource:       blockchain.NewMedianTime(),
		SigCache:         txscript.NewSigCache(1000),
		UtxoCacheMaxSize: 10 * 1024 * 1024,
		IndexManager:     NewManager(db, []Indexer{prunedIdx}),
	})
	require.Error(t, err)
	_, statErr := os.Stat(flatFilePath(dbPath, flatUtreexoProofName))
	require.NoError(t, statErr, "archival proof_flat must not be deleted when migration fails")
	require.Equal(t, int32(6), prunedIdx.undoState.BestHeight())
	_, _, undoErr := prunedIdx.fetchUndoBlock(6)
	require.Error(t, undoErr, "archival undo placeholders must remain untouched when migration fails")
	if prunedIdx.utreexoState != nil {
		if savedHash, hErr := prunedIdx.utreexoState.state.ReadConsistencyHash(); hErr == nil {
			_ = prunedIdx.utreexoState.state.Close(savedHash)
		}
	}
	require.NoError(t, prunedIdx.undoState.Close())
	require.NoError(t, prunedIdx.rootsState.Close())
}

// TestFlatUtreexoArchivalPipelineCatchUp verifies that catching up an archival
// flat utreexo proof index across more than 288 blocks runs older heights
// through the proof pipeline (storing matching roots and syncing
// utreexoRootsState) and switches to synchronous Forest.Modify for the
// trailing 288 blocks so reorgs immediately after catch-up unwind cleanly.
func TestFlatUtreexoArchivalPipelineCatchUp(t *testing.T) {
	t.Parallel()
	acquireFlatForestSlot(t)

	params := regtestParams()
	dbPath := t.TempDir()
	db, err := database.Create(testDbType, dbPath, blockDataNet)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })

	refDir := t.TempDir()
	refDB, err := database.Create(testDbType, refDir, blockDataNet)
	require.NoError(t, err)
	t.Cleanup(func() { refDB.Close() })
	refIdx, err := NewFlatUtreexoProofIndex(false, &params, 50*1024*1024, refDir, refDB.Flush)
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

	type snap struct {
		roots     []utreexo.Hash
		numLeaves uint64
	}
	const maxHeight = int32(320)
	snaps := make([]snap, maxHeight+1)
	var spends []*blockchain.SpendableOut
	prev := btcutil.NewBlock(params.GenesisBlock)
	prev.SetHeight(0)
	for h := int32(1); h <= maxHeight; h++ {
		var toSpend []*blockchain.SpendableOut
		if h%2 == 1 && len(spends) > 0 {
			toSpend = spends[:1]
			spends = spends[1:]
		}
		blk, outs, err := blockchain.AddBlock(chain, prev, toSpend)
		require.NoError(t, err)
		_, _, err = refChain.ProcessBlock(&utreexoblock.Block{Block: blk}, blockchain.BFNone)
		require.NoError(t, err)

		snaps[h] = snap{
			roots:     slices.Clone(refIdx.utreexoState.state.GetRoots()),
			numLeaves: refIdx.utreexoState.state.GetNumLeaves(),
		}
		spends = append(spends, outs...)
		prev = blk
	}
	require.NoError(t, chain.FlushUtxoCache(blockchain.FlushRequired))

	// Enable an archival flat index so Manager.Init catches up 1..320
	// (1..32 pipelined, 33..320 synchronous).
	archivalIdx, err := NewFlatUtreexoProofIndex(false, &params, 50*1024*1024, dbPath, db.Flush)
	require.NoError(t, err)
	restartedChain, err := blockchain.New(&blockchain.Config{
		DB:               db,
		ChainParams:      &params,
		TimeSource:       blockchain.NewMedianTime(),
		SigCache:         txscript.NewSigCache(1000),
		UtxoCacheMaxSize: 10 * 1024 * 1024,
		IndexManager:     NewManager(db, []Indexer{archivalIdx}),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = archivalIdx.CloseUtreexoState() })

	require.Equal(t, maxHeight, archivalIdx.rootsState.BestHeight())
	require.Equal(t, maxHeight, archivalIdx.proofState.BestHeight())
	require.Equal(t, maxHeight, archivalIdx.targetState.BestHeight())
	require.Equal(t, maxHeight, archivalIdx.leafDataState.BestHeight())
	require.Equal(t, maxHeight, archivalIdx.ttlState.BestHeight())
	require.Equal(t, maxHeight, archivalIdx.undoState.BestHeight())

	for h := int32(1); h <= maxHeight; h++ {
		gotStump, err := archivalIdx.fetchRoots(h)
		require.NoError(t, err)
		require.Equal(t, snaps[h].numLeaves, gotStump.NumLeaves, "height %d stored numLeaves", h)
		require.Equal(t, snaps[h].roots, gotStump.Roots, "height %d stored roots", h)
	}

	require.Equal(t, refIdx.utreexoRootsState.GetNumLeaves(),
		archivalIdx.utreexoRootsState.GetNumLeaves())
	require.Equal(t, refIdx.utreexoRootsState.GetRoots(),
		archivalIdx.utreexoRootsState.GetRoots())
	for _, h := range []int32{1, 20, maxHeight - (prunedUndoBlockWindow - 1), maxHeight} {
		blkHash, err := restartedChain.BlockHashByHeight(h)
		require.NoError(t, err)
		wantMsg, err := refIdx.FetchMsgUtreexoRoot(blkHash)
		require.NoError(t, err)
		gotMsg, err := archivalIdx.FetchMsgUtreexoRoot(blkHash)
		require.NoError(t, err)
		require.Equal(t, wantMsg, gotMsg, "FetchMsgUtreexoRoot mismatch at height %d", h)
	}

	// Disconnect immediately after catch-up (before connecting any new block)
	// across the tip blocks to verify Forest.Undo unwinds cleanly.
	for h := maxHeight; h >= maxHeight-20; h-- {
		blk, err := restartedChain.BlockByHeight(h)
		require.NoError(t, err)
		stxos, err := restartedChain.FetchSpendJournal(blk.Block)
		require.NoError(t, err)

		require.NoError(t, archivalIdx.DisconnectBlock(nil, blk.Block, stxos))

		want := snaps[h-1]
		require.Equal(t, want.numLeaves, archivalIdx.utreexoState.state.GetNumLeaves(), "height %d numLeaves", h-1)
		require.Equal(t, want.roots, archivalIdx.utreexoState.state.GetRoots(), "height %d roots", h-1)
	}
}

// TestFlatUtreexoResumeCatchUpNonEmptyForest verifies that resuming catch-up on
// an existing forest that already contains Forest.Modify-applied deletions does
// not enter record mode (which would hash stale interior nodes) and produces
// roots matching a synchronous reference across every caught-up height.
func TestFlatUtreexoResumeCatchUpNonEmptyForest(t *testing.T) {
	t.Parallel()

	for _, pruned := range []bool{true, false} {
		name := "archival"
		if pruned {
			name = "pruned"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			acquireFlatForestSlot(t)

			params := regtestParams()
			dbPath := t.TempDir()
			db, err := database.Create(testDbType, dbPath, blockDataNet)
			require.NoError(t, err)
			t.Cleanup(func() { db.Close() })

			refDir := t.TempDir()
			refDB, err := database.Create(testDbType, refDir, blockDataNet)
			require.NoError(t, err)
			t.Cleanup(func() { refDB.Close() })
			refIdx, err := NewFlatUtreexoProofIndex(pruned, &params, 50*1024*1024, refDir, refDB.Flush)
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

			// Step 1: Build 40 blocks synchronously with the flat index enabled
			// so the forest contains Modify-applied deletions.
			idx, err := NewFlatUtreexoProofIndex(pruned, &params, 50*1024*1024, dbPath, db.Flush)
			require.NoError(t, err)
			chain, err := blockchain.New(&blockchain.Config{
				DB:               db,
				ChainParams:      &params,
				TimeSource:       blockchain.NewMedianTime(),
				SigCache:         txscript.NewSigCache(1000),
				UtxoCacheMaxSize: 10 * 1024 * 1024,
				IndexManager:     NewManager(db, []Indexer{idx}),
			})
			require.NoError(t, err)

			type snap struct {
				roots     []utreexo.Hash
				numLeaves uint64
			}
			const (
				initialHeight = int32(40)
				finalHeight   = int32(340) // > initialHeight + 288 so pipeline would otherwise run
			)
			snaps := make([]snap, finalHeight+1)
			var spends []*blockchain.SpendableOut
			prev := btcutil.NewBlock(params.GenesisBlock)
			prev.SetHeight(0)
			for h := int32(1); h <= initialHeight; h++ {
				var toSpend []*blockchain.SpendableOut
				if h%2 == 1 && len(spends) > 0 {
					toSpend = spends[:1]
					spends = spends[1:]
				}
				blk, outs, err := blockchain.AddBlock(chain, prev, toSpend)
				require.NoError(t, err)
				_, _, err = refChain.ProcessBlock(&utreexoblock.Block{Block: blk}, blockchain.BFNone)
				require.NoError(t, err)

				snaps[h] = snap{
					roots:     slices.Clone(refIdx.utreexoState.state.GetRoots()),
					numLeaves: refIdx.utreexoState.state.GetNumLeaves(),
				}
				spends = append(spends, outs...)
				prev = blk
			}
			require.NoError(t, chain.FlushUtxoCache(blockchain.FlushRequired))
			require.NoError(t, idx.CloseUtreexoState())
			for _, ff := range []*FlatFileState{
				&idx.targetState, &idx.proofState,
				&idx.leafDataState, &idx.ttlState,
				&idx.undoState, &idx.proofStatsState, &idx.rootsState,
			} {
				require.NoError(t, ff.Close())
			}

			// Step 2: Mine 300 more blocks without the index enabled.
			noIdxChain, err := blockchain.New(&blockchain.Config{
				DB:               db,
				ChainParams:      &params,
				TimeSource:       blockchain.NewMedianTime(),
				SigCache:         txscript.NewSigCache(1000),
				UtxoCacheMaxSize: 10 * 1024 * 1024,
			})
			require.NoError(t, err)
			for h := initialHeight + 1; h <= finalHeight; h++ {
				var toSpend []*blockchain.SpendableOut
				if h%2 == 1 && len(spends) > 0 {
					toSpend = spends[:1]
					spends = spends[1:]
				}
				blk, outs, err := blockchain.AddBlock(noIdxChain, prev, toSpend)
				require.NoError(t, err)
				_, _, err = refChain.ProcessBlock(&utreexoblock.Block{Block: blk}, blockchain.BFNone)
				require.NoError(t, err)

				snaps[h] = snap{
					roots:     slices.Clone(refIdx.utreexoState.state.GetRoots()),
					numLeaves: refIdx.utreexoState.state.GetNumLeaves(),
				}
				spends = append(spends, outs...)
				prev = blk
			}
			require.NoError(t, noIdxChain.FlushUtxoCache(blockchain.FlushRequired))

			// Step 3: Re-enable the index; Manager.Init must catch up 41..340
			// synchronously without corrupting roots.
			resumedIdx, err := NewFlatUtreexoProofIndex(pruned, &params, 50*1024*1024, dbPath, db.Flush)
			require.NoError(t, err)
			restartedChain, err := blockchain.New(&blockchain.Config{
				DB:               db,
				ChainParams:      &params,
				TimeSource:       blockchain.NewMedianTime(),
				SigCache:         txscript.NewSigCache(1000),
				UtxoCacheMaxSize: 10 * 1024 * 1024,
				IndexManager:     NewManager(db, []Indexer{resumedIdx}),
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = resumedIdx.CloseUtreexoState() })

			require.Equal(t, snaps[finalHeight].numLeaves, resumedIdx.utreexoState.state.GetNumLeaves())
			require.Equal(t, snaps[finalHeight].roots, resumedIdx.utreexoState.state.GetRoots())
			for h := int32(1); h <= finalHeight; h++ {
				gotStump, err := resumedIdx.fetchRoots(h)
				require.NoError(t, err)
				require.Equal(t, snaps[h].numLeaves, gotStump.NumLeaves, "height %d stored numLeaves", h)
				require.Equal(t, snaps[h].roots, gotStump.Roots, "height %d stored roots", h)
			}

			// In pruned mode, resumed catch-up must still apply the 288-block
			// undo window even though record mode was skipped: placeholders
			// before undoStart, real undo blocks inside [undoStart..finalHeight],
			// and real undo blocks again for live blocks after catch-up.
			if pruned {
				undoStart := finalHeight - (prunedUndoBlockWindow - 1)
				for h := initialHeight + 1; h < undoStart; h++ {
					_, _, err := resumedIdx.fetchUndoBlock(h)
					require.Error(t, err, "expected placeholder undo error at height %d", h)
				}
				for h := undoStart; h <= finalHeight; h++ {
					_, _, err := resumedIdx.fetchUndoBlock(h)
					require.NoError(t, err, "expected real undo block at height %d", h)
				}

				var nextSpend []*blockchain.SpendableOut
				if len(spends) > 0 {
					nextSpend = spends[:1]
				}
				_, _, err = blockchain.AddBlock(restartedChain, prev, nextSpend)
				require.NoError(t, err)
				_, _, err = resumedIdx.fetchUndoBlock(finalHeight + 1)
				require.NoError(t, err, "expected real undo block for live block after catch-up")
			}
			require.Zero(t, resumedIdx.catchUpUndoStartHeight)
		})
	}
}

// TestFlatUtreexoCrashReplaySkipsGenesis verifies that re-initializing a flat
// index whose forest has no consistency hash (e.g. after a crash before the
// first forest flush) replays heights 1..tipHeight without applying genesis
// block 0, matching stored roots and leaf count exactly.
func TestFlatUtreexoCrashReplaySkipsGenesis(t *testing.T) {
	t.Parallel()

	for _, pruned := range []bool{true, false} {
		name := "archival"
		if pruned {
			name = "pruned"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			acquireFlatForestSlot(t)

			params := regtestParams()
			dbPath := t.TempDir()
			db, err := database.Create(testDbType, dbPath, blockDataNet)
			require.NoError(t, err)
			t.Cleanup(func() { db.Close() })

			idx, err := NewFlatUtreexoProofIndex(pruned, &params, 50*1024*1024, dbPath, db.Flush)
			require.NoError(t, err)
			chain, err := blockchain.New(&blockchain.Config{
				DB:               db,
				ChainParams:      &params,
				TimeSource:       blockchain.NewMedianTime(),
				SigCache:         txscript.NewSigCache(1000),
				UtxoCacheMaxSize: 10 * 1024 * 1024,
				IndexManager:     NewManager(db, []Indexer{idx}),
			})
			require.NoError(t, err)

			const maxHeight = int32(10)
			var spends []*blockchain.SpendableOut
			prev := btcutil.NewBlock(params.GenesisBlock)
			prev.SetHeight(0)
			for h := int32(1); h <= maxHeight; h++ {
				var toSpend []*blockchain.SpendableOut
				if h%2 == 1 && len(spends) > 0 {
					toSpend = spends[:1]
					spends = spends[1:]
				}
				blk, outs, err := blockchain.AddBlock(chain, prev, toSpend)
				require.NoError(t, err)
				spends = append(spends, outs...)
				prev = blk
			}

			wantLeaves := idx.utreexoState.state.GetNumLeaves()
			wantRoots := slices.Clone(idx.utreexoState.state.GetRoots())
			forestPath := utreexoBasePath(idx.config)

			require.NoError(t, chain.FlushUtxoCache(blockchain.FlushRequired))
			require.NoError(t, idx.CloseUtreexoState())
			for _, ff := range []*FlatFileState{
				&idx.targetState, &idx.proofState,
				&idx.leafDataState, &idx.ttlState,
				&idx.undoState, &idx.proofStatsState, &idx.rootsState,
			} {
				require.NoError(t, ff.Close())
			}

			// Remove the persisted forest state so the next Init sees no
			// consistency hash (savedHash == nil) while the DB index tip is at
			// maxHeight, forcing initConsistentUtreexoState to replay from -1.
			require.NoError(t, os.RemoveAll(forestPath))

			replayedIdx, err := NewFlatUtreexoProofIndex(pruned, &params, 50*1024*1024, dbPath, db.Flush)
			require.NoError(t, err)
			replayedChain, err := blockchain.New(&blockchain.Config{
				DB:               db,
				ChainParams:      &params,
				TimeSource:       blockchain.NewMedianTime(),
				SigCache:         txscript.NewSigCache(1000),
				UtxoCacheMaxSize: 10 * 1024 * 1024,
				IndexManager:     NewManager(db, []Indexer{replayedIdx}),
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = replayedIdx.CloseUtreexoState() })

			require.Equal(t, wantLeaves, replayedIdx.utreexoState.state.GetNumLeaves())
			require.Equal(t, wantRoots, replayedIdx.utreexoState.state.GetRoots())

			storedStump, err := replayedIdx.fetchRoots(maxHeight)
			require.NoError(t, err)
			require.Equal(t, storedStump.NumLeaves, replayedIdx.utreexoState.state.GetNumLeaves())
			require.Equal(t, storedStump.Roots, replayedIdx.utreexoState.state.GetRoots())

			// Connect and disconnect one more block to verify the replayed
			// forest continues working cleanly.
			blk11, _, err := blockchain.AddBlock(replayedChain, prev, spends[:1])
			require.NoError(t, err)
			stxos11, err := replayedChain.FetchSpendJournal(blk11)
			require.NoError(t, err)
			require.NoError(t, replayedIdx.DisconnectBlock(nil, blk11, stxos11))
			require.Equal(t, wantLeaves, replayedIdx.utreexoState.state.GetNumLeaves())
			require.Equal(t, wantRoots, replayedIdx.utreexoState.state.GetRoots())
		})
	}
}
