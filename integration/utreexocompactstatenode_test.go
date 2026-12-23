// This file is ignored during the regular tests due to the following build tag.
//go:build rpctest
// +build rpctest

package integration

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/utreexo/utreexo"
	"github.com/utreexo/utreexod/bip182"
	"github.com/utreexo/utreexod/bip183"
	"github.com/utreexo/utreexod/btcjson"
	"github.com/utreexo/utreexod/btcutil"
	"github.com/utreexo/utreexod/integration/rpctest"
	"github.com/utreexo/utreexod/txscript"
)

// fetchBlocks fetches the blocks for the given block hashes and
// returns the blocks and their corresponding UData separately. This is needed for
// testing SubmitBlockAndUtreexoProof which takes block and UData as separate parameters.
func fetchBlocks(blockhashes []*chainhash.Hash, harness *rpctest.Harness) (
	[]*btcutil.Block, []*bip183.UData, error) {

	blocks := make([]*btcutil.Block, 0, len(blockhashes))
	udatas := make([]*bip183.UData, 0, len(blockhashes))

	for _, blockhash := range blockhashes {
		msgBlock, err := harness.Client.GetBlock(blockhash)
		if err != nil {
			return nil, nil, err
		}

		utreexoProof, err := harness.Client.GetUtreexoProof(blockhash)
		if err != nil {
			return nil, nil, err
		}

		udata, err := jsonToUData(utreexoProof)
		if err != nil {
			return nil, nil, err
		}

		block := btcutil.NewBlock(msgBlock)
		blocks = append(blocks, block)
		udatas = append(udatas, udata)
	}

	return blocks, udatas, nil
}

// jsonToUData converts the JSON utreexo proof result to bip183.UData.
func jsonToUData(utreexoProof *btcjson.GetUtreexoProofVerboseResult) (*bip183.UData, error) {
	lds := []bip182.LeafData{}
	for _, ldString := range utreexoProof.TargetPreimages {
		raw, err := hex.DecodeString(ldString)
		if err != nil {
			return nil, err
		}

		ld := new(bip182.LeafData)
		err = ld.Deserialize(bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}

		lds = append(lds, *ld)
	}
	proofHashes := []utreexo.Hash{}
	for _, proofString := range utreexoProof.ProofHashes {
		raw, err := hex.DecodeString(proofString)
		if err != nil {
			return nil, err
		}
		proofHashes = append(proofHashes, *((*utreexo.Hash)(raw)))
	}
	accProof := utreexo.Proof{Targets: utreexoProof.ProofTargets, Proof: proofHashes}

	udata := bip183.UData{
		AccProof:  accProof,
		LeafDatas: lds,
	}

	return &udata, nil
}

func TestUtreexoCSN(t *testing.T) {
	bridgeNodeArgs := []string{
		"--flatutreexoproofindex",
		"--noutreexo",
		"--nobdkwallet",
		"--prune=0",
	}
	// Set up regtest chain for the bridge node.
	bridgeNode, err := rpctest.New(&chaincfg.RegressionNetParams, nil, bridgeNodeArgs, "")
	if err != nil {
		t.Fatal("TestUtreexoCSN fail. Unable to create primary harness: ", err)
	}
	if err := bridgeNode.SetUp(true, 0); err != nil {
		t.Fatalf("TestUtreexoCSN fail. Unable to setup test chain: %v", err)
	}
	defer bridgeNode.TearDown()

	// Helper function for generating spends.
	genSpend := func(amt btcutil.Amount) (btcutil.Address, *chainhash.Hash, error) {
		// Grab a fresh address from the wallet.
		addr, err := bridgeNode.NewAddress()
		if err != nil {
			t.Fatalf("unable to get new address: %v", err)
		}

		// Next, send amt BTC to this address, spending from one of our mature
		// coinbase outputs.
		addrScript, err := txscript.PayToAddrScript(addr)
		if err != nil {
			t.Fatalf("unable to generate pkscript to addr: %v", err)
		}
		output := wire.NewTxOut(int64(amt), addrScript)
		txid, err := bridgeNode.SendOutputs([]*wire.TxOut{output}, 10)
		if err != nil {
			return addr, txid, fmt.Errorf("coinbase spend failed: %v", err)
		}
		return addr, txid, nil
	}

	// Generate 10 mature coinbases.
	mainBranchBlockHashes, err := bridgeNode.Client.Generate(110)
	if err != nil {
		t.Fatal(err)
	}

	// Generate blocks and spends. Generates up to block 170.
	watchAddrs := []btcutil.Address{}
	for i := 0; i < 12; i++ {
		blockhashes, err := bridgeNode.Client.Generate(5)
		if err != nil {
			t.Fatal(err)
		}

		mainBranchBlockHashes = append(mainBranchBlockHashes, blockhashes...)

		// generate spends and append the addresses to watchaddrs so it can be
		// watched by the watch only wallet with utreexo csn.
		//
		// it's ok if we fail to spend.  the spend amount is hardcoded so
		// sometimes it might fail. just skip appending the address in that case.
		addr, _, err := genSpend(btcutil.Amount(20 * btcutil.SatoshiPerBitcoin))
		if err == nil {
			watchAddrs = append(watchAddrs, addr)
		}
		addr2, _, err := genSpend(btcutil.Amount(20 * btcutil.SatoshiPerBitcoin))
		if err == nil {
			watchAddrs = append(watchAddrs, addr2)
		}
	}

	// Invalidate block 151 and create a side branch that will reorg out the
	// main branch for the CSN.
	invalidateBlockHash := mainBranchBlockHashes[150]
	err = bridgeNode.Client.InvalidateBlock(invalidateBlockHash)
	if err != nil {
		t.Fatal(err)
	}

	// Side branch now up to block 160.
	var sideBranchBlockHashes []*chainhash.Hash
	for i := 0; i < 2; i++ {
		blockhashes, err := bridgeNode.Client.Generate(5)
		if err != nil {
			t.Fatal(err)
		}

		sideBranchBlockHashes = append(sideBranchBlockHashes, blockhashes...)

		// generate spends and append the addresses to watchaddrs so it can be
		// watched by the watch only wallet with utreexo csn.
		//
		// it's ok if we fail to spend.  the spend amount is hardcoded so
		// sometimes it might fail. just skip appending the address in that case.
		addr, _, err := genSpend(btcutil.Amount(20 * btcutil.SatoshiPerBitcoin))
		if err == nil {
			watchAddrs = append(watchAddrs, addr)
		}
		addr2, _, err := genSpend(btcutil.Amount(20 * btcutil.SatoshiPerBitcoin))
		if err == nil {
			watchAddrs = append(watchAddrs, addr2)
		}

		watchAddrs = append(watchAddrs, addr)
		watchAddrs = append(watchAddrs, addr2)
	}

	// Set up the CSN.
	csnArgs := []string{
		"--watchonlywallet",
		"--nobdkwallet",
	}
	for _, addr := range watchAddrs {
		csnArgs = append(csnArgs, fmt.Sprintf("--registeraddresstowatchonlywallet=%s", addr.String()))
	}
	csn, err := rpctest.New(&chaincfg.RegressionNetParams, nil, csnArgs, "")
	if err != nil {
		t.Fatal("TestUtreexoCSN fail. Unable to create primary harness: ", err)
	}
	if err := csn.SetUp(true, 0); err != nil {
		t.Fatalf("TestUtreexoCSN fail. Unable to setup test chain: %v", err)
	}
	defer csn.TearDown()

	// Sync the CSN up to block 150.
	blocks, udatas, err := fetchBlocks(mainBranchBlockHashes[:150], bridgeNode)
	if err != nil {
		t.Fatal(err)
	}
	for i, block := range blocks {
		err = csn.Client.SubmitBlockAndUtreexoProof(block, udatas[i])
		if err != nil {
			t.Fatal(err)
		}
	}

	// Submit side chain to the CSN. This will become the main chain.
	sideBranchBlocks, sideBranchUdatas, err := fetchBlocks(sideBranchBlockHashes, bridgeNode)
	if err != nil {
		t.Fatal(err)
	}
	for i, block := range sideBranchBlocks {
		err = csn.Client.SubmitBlockAndUtreexoProof(block, sideBranchUdatas[i])
		if err != nil {
			t.Fatal(err)
		}
	}

	// Reconsider block 151 on the bridge node.
	err = bridgeNode.Client.ReconsiderBlock(invalidateBlockHash)
	if err != nil {
		t.Fatal(err)
	}

	// Sync the CSN up to block 170 on the now active chain.
	mainBranchBlocks, mainBranchUdatas, err := fetchBlocks(mainBranchBlockHashes[150:], bridgeNode)
	if err != nil {
		t.Fatal(err)
	}
	for i, block := range mainBranchBlocks {
		submitErr := csn.Client.SubmitBlockAndUtreexoProof(block, mainBranchUdatas[i])

		// If we errored out on a submitblock, write all the blocks that we used in this test to a file.
		if submitErr != nil {
			t.Errorf("TestUtreexoCSN fail on block %s. Error %v",
				block.Hash().String(), submitErr)

			str := ""
			for _, block := range blocks {
				bBytes, err := block.Bytes()
				if err != nil {
					t.Fatalf("Error while writing the blocks that caused the submitblock error. Error: %v", err)
				}
				str += fmt.Sprintf("shared block %s\n", hex.EncodeToString(bBytes))
			}
			for _, block := range sideBranchBlocks {
				bBytes, err := block.Bytes()
				if err != nil {
					t.Fatalf("Error while writing the blocks that caused the submitblock error. Error: %v", err)
				}
				str += fmt.Sprintf("side branch block %s\n", hex.EncodeToString(bBytes))
			}

			for _, block := range mainBranchBlocks {
				bBytes, err := block.Bytes()
				if err != nil {
					t.Fatalf("Error while writing the blocks that caused the submitblock error. Error: %v", err)
				}
				str += fmt.Sprintf("main branch block %s\n", hex.EncodeToString(bBytes))
			}
			currentDir, err := os.Getwd()
			if err != nil {
				t.Fatalf("Error while writing the blocks that caused the submitblock error. Error: %v", err)
			}

			fileName := "TestUtreexoCSNBlocks"
			filePath := filepath.Join(currentDir, fileName)

			f, err := os.Create(filePath)
			if err != nil {
				t.Fatalf("Error while writing the blocks that caused the submitblock error. Error: %v", err)
			}
			_, err = f.WriteString(str)
			if err != nil {
				t.Fatalf("Error while writing the blocks that caused the submitblock error. Error: %v", err)
			}

			t.Fatalf("TestUtreexoCSN fail on block %s. Error %v "+
				"Wrote the blocks that caused the error to %s",
				block.Hash().String(), submitErr, filePath)
		}
	}

	// Get bridgenode and csn chain tips and assert they are the same.
	bridgeNodeChainTips, err := bridgeNode.Client.GetChainTips()
	if err != nil {
		t.Fatal(err)
	}
	bridgeNodeChainTipsMap := make(map[string]*btcjson.GetChainTipsResult, len(bridgeNodeChainTips))
	for _, tip := range bridgeNodeChainTips {
		bridgeNodeChainTipsMap[tip.Hash] = tip
	}

	csnChainTips, err := csn.Client.GetChainTips()
	if err != nil {
		t.Fatal(err)
	}
	for _, csnChainTip := range csnChainTips {
		bridgeNodeTip, found := bridgeNodeChainTipsMap[csnChainTip.Hash]
		if !found {
			t.Fatalf("TestUtreexoCSN fail. Have chain tip with hash %s "+
				"in csn but not in the bridge node", csnChainTip.Hash)
		}

		if bridgeNodeTip.BranchLen != csnChainTip.BranchLen ||
			bridgeNodeTip.Status != csnChainTip.Status ||
			bridgeNodeTip.Height != csnChainTip.Height {

			t.Fatalf("TestUtreexoCSN fail. Chain tip %s mismatch. "+
				"BridgeNode: branchlen %d, status %s, height %d "+
				"CSN: branchlen %d, status %s, height %d", bridgeNodeTip.Hash,
				bridgeNodeTip.BranchLen, bridgeNodeTip.Status, bridgeNodeTip.Height,
				csnChainTip.BranchLen, csnChainTip.Status, csnChainTip.Height,
			)
		}
	}

	// Verify that the proof in the wallet is correct.
	chainTipProof, err := csn.Client.ProveWatchOnlyChainTipInclusion()
	if err != nil {
		t.Fatal(err)
	}
	err = bridgeNode.Client.VerifyUtxoChainTipInclusionProof(chainTipProof.Hex)
	if err != nil {
		t.Fatalf("TestUtreexoCSN fail while verifying chain tip proof for the CSN. Error: %v", err)
	}
}
