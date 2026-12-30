// Copyright (c) 2021 The utreexo developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash"
	"io"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/utreexo/utreexo"
	"github.com/utreexo/utreexod/bip182"
	"github.com/utreexo/utreexod/bip183"
	"github.com/utreexo/utreexod/blockchain/internal/aggregator"
	"github.com/utreexo/utreexod/btcutil"
	"github.com/utreexo/utreexod/database"
	"github.com/utreexo/utreexod/txscript"
	"github.com/utreexo/utreexod/utreexoblock"
	"golang.org/x/crypto/ripemd160" //nolint:staticcheck // Bitcoin HASH160 requires RIPEMD-160
)

// UtreexoViewpoint is the compact state of the chainstate using the utreexo accumulator
type UtreexoViewpoint struct {
	// accumulator is the utreexo accumulator for the utxo set.
	// It holds the root hashes, the number of elements in the
	// accumulator, and any number of cached leaves.
	accumulator utreexo.MapPollard

	// agg is the utxo aggregator for verifying that the utxos that are marked as spent
	// by the ttls are indeed spent in the downloaded Bitcoin blocks.
	// This is part of the swiftsync implementation.
	agg aggregator.Agg512
}

// CopyWithRoots returns a new utreexo viewpoint that holds only the
// accumulator roots. The result is a plain stump with no cached internal
// nodes, so any caller that advances the accumulator must supply a proof
// that carries the needed sibling hashes, as VerifyUData and ProcessUData
// do. PruneAll intentionally keeps only the roots.
func (uview *UtreexoViewpoint) CopyWithRoots() *UtreexoViewpoint {
	newUview := NewUtreexoViewpoint()
	newUview.accumulator = *utreexo.InitWithStump(uview.accumulator.GetStump())
	newUview.accumulator.TotalRows = uview.accumulator.TotalRows
	newUview.agg = uview.agg
	return newUview
}

// ProcessUData updates the underlying accumulator. It does NOT check if the verification passes.
func (uview *UtreexoViewpoint) ProcessUData(block *utreexoblock.Block,
	bestChain *chainView, ud *bip183.UData) error {

	// Extracts the block into additions and deletions that will be processed.
	// Adds correspond to newly created UTXOs and dels correspond to STXOs.
	adds := ExtractAccumulatorAdds(block.Block)

	ttls := block.UtreexoTTLs()
	if ttls != nil {
		// Check the count before spent additions change the aggregator.
		if len(ttls.TTLs) != len(adds) {
			return fmt.Errorf("block has %d accumulator additions but %d ttls",
				len(adds), len(ttls.TTLs))
		}

		// Generate the addHashes. Add empty hashes if the utxo has already been
		// spent.
		addHashes := make([]utreexo.Hash, len(adds))
		for i, add := range adds {
			addHash := add.LeafHash()
			if ttls.TTLs[i].DeathHeight == 0 {
				addHashes[i] = addHash
			} else {
				var empty [32]byte
				addHashes[i] = empty

				// Add the deleted utxo hash to the aggregator.
				uview.agg.Add256(&addHash)
			}
		}

		// If we have any leafdatas, reconstruct them and subtract the delHashes
		// from the aggregator.
		if len(ud.LeafDatas) > 0 {
			var err error
			_, _, inskip, _ := DedupeBlock(block.Block)
			delHashes, err := reconstructUData(ud, block.Block, bestChain, inskip)
			if err != nil {
				return err
			}

			// Remove the delHashes from the aggregator.
			for _, delHash := range delHashes {
				delVal := ([32]byte)(delHash)
				uview.agg.Sub256(&delVal)
			}
		}

		// Since only the stump supports adding empty hashes, we grab the stump
		// from the mappollard and re-init the mappollard with the modified stump.
		stump := uview.accumulator.GetStump()
		stump.Add(addHashes)
		uview.accumulator = *utreexo.InitWithStump(stump)

		return nil
	}

	dels, err := ExtractAccumulatorDels(block, bestChain)
	if err != nil {
		return err
	}

	addHashes := make([]utreexo.Leaf, len(adds))
	for i, add := range adds {
		addHashes[i] = utreexo.Leaf{Hash: add.LeafHash(), Remember: false}
	}

	// Update the underlying accumulator.
	updateData, err := uview.Modify(ud, addHashes, dels)
	if err != nil {
		return fmt.Errorf("ProcessUData fail. Error: %v", err)
	}

	// Add the utreexo data to the block.
	block.SetUtreexoUpdateData(updateData)
	block.SetUtreexoAdds(addHashes)

	return nil
}

// VerifyUData checks the accumulator proof to ensure that the leaf preimages exist in the
// accumulator.
func (uview *UtreexoViewpoint) VerifyUData(block *utreexoblock.Block,
	bestChain *chainView, ud *bip183.UData) error {

	// Extracts the block into additions and deletions that will be processed.
	// Adds correspond to newly created UTXOs and dels correspond to STXOs.
	dels, err := ExtractAccumulatorDels(block, bestChain)
	if err != nil {
		return err
	}

	// Return error if the length of the dels we've extracted do not match the targets.
	if len(dels) != len(ud.AccProof.Targets) {
		return fmt.Errorf("have %d dels but proof proves %d dels",
			len(dels), len(ud.AccProof.Targets))
	}

	// For checking if the block is spending the unspendable utxos that were written
	// over with the historical BIP0030 violations.
	for _, del := range dels {
		if del == block91722UnspendableUtreexoLeafHash {
			return fmt.Errorf("ProcessUData fail. Block %s(%d) attempts "+
				"to spend unspendable leaf %s", block.Hash().String(),
				block.Height(), block91722UnspendableUtreexoLeafHash.String())
		}

		if del == block91812UnspendableUtreexoLeafHash {
			return fmt.Errorf("ProcessUData fail. Block %s(%d) attempts "+
				"to spend unspendable leaf %s", block.Hash().String(),
				block.Height(), block91812UnspendableUtreexoLeafHash.String())
		}
	}

	return uview.accumulator.Verify(dels, ud.AccProof, false)
}

// AddProof first checks that the utreexo proofs are valid. If it is valid,
// it readys the utreexo accumulator for additions/deletions by ingesting the proof.
func (uview *UtreexoViewpoint) AddProof(delHashes []utreexo.Hash, accProof *utreexo.Proof) error {
	err := uview.accumulator.Verify(delHashes, *accProof, true)
	if err != nil {
		return err
	}

	return nil
}

// Modify modifies the utreexo state by adding and deleting elements from the utreexo state.
// The deletions are marked by the accumulator proof in the utreexo data and the additions
// are the leaves passed in.
//
// This function is NOT safe for concurrent access.
func (uview *UtreexoViewpoint) Modify(ud *bip183.UData,
	adds []utreexo.Leaf, dels []utreexo.Hash) (*utreexo.UpdateData, error) {

	addHashes := make([]utreexo.Hash, len(adds))
	for i, add := range adds {
		addHashes[i] = add.Hash
	}

	// We have to do this in order to generate the update data for the wallet.
	// TODO: get rid of this once the pollard can generate the update data.
	s := uview.accumulator.GetStump()
	var updateData utreexo.UpdateData
	updateData, err := s.Update(dels, addHashes, ud.AccProof)
	if err != nil {
		return nil, err
	}

	// Ingest and modify the accumulator.
	err = uview.accumulator.Ingest(dels, ud.AccProof)
	if err != nil {
		return nil, err
	}
	err = uview.accumulator.Modify(adds, dels, ud.AccProof)
	if err != nil {
		return nil, err
	}

	return &updateData, nil
}

// blockToDelOPs gives all the UTXOs in a block that need proofs in order to be
// deleted.  All txinputs except for the coinbase input and the inputs on
// DedupeBlock's inskip list.
func BlockToDelOPs(
	blk *btcutil.Block) []wire.OutPoint {

	transactions := blk.Transactions()
	inCount, _, inskip, _ := DedupeBlock(blk)

	delOPs := make([]wire.OutPoint, 0, inCount-len(inskip))

	var blockInIdx uint32
	for txinblock, tx := range transactions {
		if txinblock == 0 {
			blockInIdx += uint32(len(tx.MsgTx().TxIn)) // coinbase can have many inputs
			continue
		}

		// loop through inputs
		for _, txin := range tx.MsgTx().TxIn {
			// check if on skiplist.  If so, don't make leaf
			if len(inskip) > 0 && inskip[0] == blockInIdx {
				inskip = inskip[1:]
				blockInIdx++
				continue
			}

			delOPs = append(delOPs, txin.PreviousOutPoint)
			blockInIdx++
		}
	}
	return delOPs
}

// DedupeBlock takes a bitcoin block, and returns two int slices: the indexes of
// inputs, and indexes of outputs which can be removed.  These are indexes
// within the block as a whole, even the coinbase tx.
// So the coinbase tx in & output numbers affect the skip lists even though
// the coinbase ins/outs can never be deduped.  it's simpler that way.
//
// An input is on the inskip list when it references a transaction in the
// block or repeats an earlier input's outpoint.  An output is on the outskip
// list when an input in the block references it.
//
// DedupeBlock doesn't check that a referenced output exists, comes earlier in
// the block, or is spent only once.  Block validation rejects those spends,
// so don't use the skip lists to decide what a block may spend.
func DedupeBlock(blk *btcutil.Block) (inCount, outCount int, inskip []uint32, outskip []uint32) {
	txs := blk.Transactions()
	if len(txs) == 0 {
		return 0, 0, nil, nil
	}
	if len(txs) == 1 {
		// Coinbase-only block: cannot be deduped, zero map allocations.
		msgTx := txs[0].MsgTx()
		return len(msgTx.TxIn), len(msgTx.TxOut), nil, nil
	}

	// 1. Collect all transaction hashes so the input loop can recognize
	// a reference to a transaction anywhere in this block, and count
	// non-coinbase inputs to pre-size inmap.
	txids := make(map[chainhash.Hash]struct{}, len(txs))
	nonCbIns := 0
	for idx, tx := range txs {
		txids[*tx.Hash()] = struct{}{}
		if idx > 0 {
			nonCbIns += len(tx.MsgTx().TxIn)
		}
	}

	// 2. Record each outpoint referenced by a non-coinbase input. Only
	// the first reference to an output from an earlier block needs a
	// proof. Put the other input indexes on the inskip list.
	var i uint32
	inmap := make(map[wire.OutPoint]struct{}, nonCbIns)

	for coinbase, tx := range txs {
		if coinbase == 0 { // coinbase tx can't be deduped
			i += uint32(len(tx.MsgTx().TxIn)) // coinbase can have many inputs
			continue
		}
		for _, in := range tx.MsgTx().TxIn {
			_, inBlock := txids[in.PreviousOutPoint.Hash]
			_, repeated := inmap[in.PreviousOutPoint]
			if inBlock || repeated {
				inskip = append(inskip, i)
			}
			inmap[in.PreviousOutPoint] = struct{}{}
			i++
		}
	}
	inCount = int(i)

	// 3. Put each referenced non-coinbase output on the outskip list so
	// BlockToAddLeaves omits it. Count the coinbase outputs when
	// computing each output's index.
	i = 0
	for coinbase, tx := range txs {
		txOut := tx.MsgTx().TxOut
		if coinbase == 0 { // coinbase tx can't be deduped
			i += uint32(len(txOut)) // coinbase can have multiple outputs
			continue
		}

		for outidx := range txOut {
			op := wire.OutPoint{Hash: *tx.Hash(), Index: uint32(outidx)}
			if _, exists := inmap[op]; exists {
				outskip = append(outskip, i)
			}
			i++
		}
	}
	outCount = int(i)
	return
}

// ExtractAccumulatorDels extracts the deletions that will be used to modify the utreexo accumulator.
func ExtractAccumulatorDels(block *utreexoblock.Block, bestChain *chainView) (
	[]utreexo.Hash, error) {

	// Check that UData field isn't nil before doing anything else.
	ud := block.UtreexoData()
	if ud == nil {
		return nil, fmt.Errorf("ExtractAccumulatorDels(): Utreexo data is nil. " +
			"Cannot extract utreexo accumulator deletions")
	}

	_, _, inskip, _ := DedupeBlock(block.Block)

	// Reconstruction indexes one leaf data for each outpoint needing a proof.
	OPsToProve := BlockToDelOPs(block.Block)
	if len(OPsToProve) != len(ud.LeafDatas) {
		return nil, fmt.Errorf("ExtractAccumulatorDels(): expected %d leaf datas, got %d",
			len(OPsToProve), len(ud.LeafDatas))
	}

	// Make slice of hashes from the LeafDatas. These are the hash commitments
	// to be proven.
	//
	// NOTE Trying to call ProofSanity() before reconstructUData() will result
	// in an error.
	var delHashes []utreexo.Hash
	if len(ud.LeafDatas) > 0 {
		var err error
		delHashes, err = reconstructUData(ud, block.Block, bestChain, inskip)
		if err != nil {
			return nil, err
		}
	}

	// Check that the reconstructed udata matches the outpoints.
	err := ProofSanity(ud, OPsToProve)
	if err != nil {
		return nil, err
	}

	return delHashes, nil
}

// ExtractAccumulatorAdds extracts the additions that will beused to modify the utreexo accumulator.
func ExtractAccumulatorAdds(block *btcutil.Block) []bip182.LeafData {
	// outskip is all the txOuts that are referenced by a txIn in the same block
	// outCount is the count of all outskips.
	_, outCount, _, outskip := DedupeBlock(block)

	// Make the now verified utxos into the leaf preimages that will be added into the
	// utreexo accumulator.
	return BlockToAddLeaves(block, outskip, outCount)
}

// ProofSanity checks that the UData that was given proves the same outPoints that
// is included in the corresponding block.
func ProofSanity(ud *bip183.UData, outPoints []wire.OutPoint) error {
	// Check that the length is the same.
	if len(outPoints) != len(ud.LeafDatas) {
		err := fmt.Errorf("ProofSanity error. %d outpoints need proofs but %d proven\n",
			len(outPoints), len(ud.LeafDatas))
		return err
	}

	// Check that all the outpoints match up.
	for i := range ud.LeafDatas {
		if outPoints[i].Hash != ud.LeafDatas[i].OutPoint.Hash ||
			outPoints[i].Index != ud.LeafDatas[i].OutPoint.Index {
			err := fmt.Errorf("ProofSanity err: OutPoint mismatch. Expect %s, got %s\n",
				outPoints[i].String(), ud.LeafDatas[i].OutPoint.String())
			return err
		}
	}

	return nil
}

// ReconstructUData is a wrapper around reconstructUData and provides a convenient
// function for udata reconstruction.
// NOTE: ReconstructUData will only work on udata for blocks that are part of the
// best chain. It will return an error when trying to reconstruct a udata for a
// block in a side chain.
//
// This function is safe for concurrent access.
func (b *BlockChain) ReconstructUData(ud *bip183.UData, blockHash chainhash.Hash) ([]utreexo.Hash, error) {
	block, err := b.BlockByHash(&blockHash)
	if err != nil {
		return nil, err
	}

	_, _, inskip, _ := DedupeBlock(block.Block)
	delHashes, err := reconstructUData(ud, block.Block, b.bestChain, inskip)
	if err != nil {
		return nil, err
	}

	return delHashes, nil
}

// reconstructUData adds in missing information to the passed in compact UData and
// makes it full. The hashes returned are the hashes of the individual leaf data
// that were commited into the accumulator.
//
// This function is safe for concurrent access.
func reconstructUData(ud *bip183.UData, block *btcutil.Block, chainView *chainView,
	inskip []uint32) ([]utreexo.Hash, error) {
	if chainView == nil {
		return nil, fmt.Errorf("Passed in chainView is nil. Cannot make compact udata to full")
	}

	// blockInIdx is used to get the indexes of the skips.  ldIdx is used
	// as a separate idx for the LeafDatas.  We need both of them because
	// LeafDatas have already been deduped while the transactions are not.
	var blockInIdx, ldIdx uint32
	delHashes := make([]utreexo.Hash, 0, len(ud.LeafDatas))
	for idx, tx := range block.Transactions() {
		if idx == 0 {
			// coinbase can have many inputs
			blockInIdx += uint32(len(tx.MsgTx().TxIn))
			continue
		}
		for _, txIn := range tx.MsgTx().TxIn {
			// Skip txos on the skip list
			if len(inskip) > 0 && inskip[0] == blockInIdx {
				inskip = inskip[1:]
				blockInIdx++
				continue
			}

			ld := &ud.LeafDatas[ldIdx]
			var err error
			ld, err = reconstructLeafData(ld, txIn, chainView)
			if err != nil {
				return nil, err
			}
			delHashes = append(delHashes, ld.LeafHash())

			blockInIdx++
			ldIdx++
		}
	}

	return delHashes, nil
}

// ReconstructLeafDatas reconstruct the passed in leaf datas with the given txIns.
//
// NOTE: the length of the leafdatas MUST match the TxIns. Otherwise it'll return an error.
func (b *BlockChain) ReconstructLeafDatas(lds []bip182.LeafData, txIns []*wire.TxIn) ([]bip182.LeafData, error) {
	if len(lds) == 0 {
		return lds, nil
	}

	if len(lds) != len(txIns) {
		err := fmt.Errorf("Can't reconstruct leaf datas.  Have %d txins but %d leaf datas",
			len(txIns), len(lds))
		return nil, err
	}

	for i, txIn := range txIns {
		if lds[i].IsUnconfirmed() {
			continue
		}

		ld, err := reconstructLeafData(&lds[i], txIn, b.bestChain)
		if err != nil {
			return nil, err
		}
		lds[i] = *ld
	}

	return lds, nil
}

// reconstructLeafData reconstructs a single leafdata given the associated txIn and the chainview.
func reconstructLeafData(ld *bip182.LeafData, txIn *wire.TxIn, chainView *chainView) (*bip182.LeafData, error) {
	// Get BlockHash.
	blockNode := chainView.NodeByHeight(ld.Height)
	if blockNode == nil {
		return nil, fmt.Errorf("Couldn't find blockNode for height %d",
			ld.Height)
	}
	ld.BlockHash = blockNode.hash

	// Get OutPoint.
	ld.OutPoint = txIn.PreviousOutPoint

	if ld.ReconstructablePkType != bip182.OtherTy &&
		ld.PkScript == nil {

		var class txscript.ScriptClass

		switch ld.ReconstructablePkType {
		case bip182.PubKeyHashTy:
			class = txscript.PubKeyHashTy
		case bip182.ScriptHashTy:
			class = txscript.ScriptHashTy
		case bip182.WitnessV0PubKeyHashTy:
			class = txscript.WitnessV0PubKeyHashTy
		case bip182.WitnessV0ScriptHashTy:
			class = txscript.WitnessV0ScriptHashTy
		}

		scriptToUse, err := reconstructScript(
			txIn.SignatureScript, txIn.Witness, class)
		if err != nil {
			return nil, err
		}

		ld.PkScript = scriptToUse
	}

	return ld, nil
}

// getReconstructScriptType returns the script class of the passed in pkscript. It'll attempt to
// first reconstruct the pkscript from the sigScript or the witness and if it's able to reconstruct
// it, only then will it be considered reconstructable. The types of pkscripts that are eligible are:
// p2pkh, p2sh, p2wpkh, p2wsh.
func getReconstructScriptType(sigScript, pkScript []byte, witness wire.TxWitness) (txscript.ScriptClass, error) {
	class := txscript.GetScriptClass(pkScript)
	switch class {
	case txscript.PubKeyHashTy:
		if len(sigScript) == 0 {
			return txscript.NonStandardTy,
				fmt.Errorf("Have %v script but sigscript is %v", class.String(), sigScript)
		}
		if len(pkScript) == 25 && bytes.Equal(btcutil.Hash160(lastScriptPushData(sigScript)), pkScript[3:23]) {
			return txscript.PubKeyHashTy, nil
		}
		return txscript.NonStandardTy, nil

	case txscript.ScriptHashTy:
		if len(sigScript) == 0 {
			return txscript.NonStandardTy,
				fmt.Errorf("Have %v script but sigscript is %v", class.String(), sigScript)
		}
		if len(pkScript) == 23 && bytes.Equal(btcutil.Hash160(lastScriptPushData(sigScript)), pkScript[2:22]) {
			return txscript.ScriptHashTy, nil
		}
		return txscript.NonStandardTy, nil

	case txscript.WitnessV0PubKeyHashTy:
		if len(witness) == 0 {
			return txscript.NonStandardTy,
				fmt.Errorf("Have %v script but witness is %v", class.String(), witness)
		}
		if len(pkScript) == 22 && bytes.Equal(btcutil.Hash160(witness[len(witness)-1]), pkScript[2:22]) {
			return txscript.WitnessV0PubKeyHashTy, nil
		}
		return txscript.NonStandardTy, nil

	case txscript.WitnessV0ScriptHashTy:
		if len(witness) == 0 {
			return txscript.NonStandardTy,
				fmt.Errorf("Have %v script but witness is %v", class.String(), witness)
		}
		hash := chainhash.HashH(witness[len(witness)-1])
		if len(pkScript) == 34 && bytes.Equal(hash[:], pkScript[2:34]) {
			return txscript.WitnessV0ScriptHashTy, nil
		}
		return txscript.NonStandardTy, nil
	default:
	}

	return txscript.NonStandardTy, nil
}

func lastScriptPushData(script []byte) []byte {
	var data []byte
	tokenizer := txscript.MakeScriptTokenizer(0, script)
	for tokenizer.Next() {
		data = tokenizer.Data()
	}
	return data
}

// reconstructScript reconstructs the script from the witness for standard
// transactions.  This function only works for p2pkh, p2wpkh, p2sh and p2wsh.
// Only version 0 witness scripts are supported.  Returns nil for types that
// are not supported
func reconstructScript(sigScript []byte, witness wire.TxWitness, class txscript.ScriptClass) ([]byte, error) {
	var script []byte
	var err error

	getLastData := func(bytes []byte) []byte {
		var data []byte
		tokenizer := txscript.MakeScriptTokenizer(0, bytes)
		for tokenizer.Next() {
			data = tokenizer.Data()
		}

		return data
	}

	switch class {
	case txscript.PubKeyHashTy:
		hash := btcutil.Hash160(getLastData(sigScript))
		script, err = payToPubKeyHashScript(hash)
		if err != nil {
			return nil, err
		}
	case txscript.ScriptHashTy:
		hash := btcutil.Hash160(getLastData(sigScript))
		script, err = payToScriptHashScript(hash)
		if err != nil {
			return nil, err
		}
	case txscript.WitnessV0PubKeyHashTy:
		if len(witness) == 0 {
			return nil, fmt.Errorf("unable to reconstruct script due to missing witness: %v", witness)
		}
		last := witness[len(witness)-1]
		hash := btcutil.Hash160(last)

		script, err = payToWitnessPubKeyHashScript(hash)
		if err != nil {
			return nil, err
		}
	case txscript.WitnessV0ScriptHashTy:
		if len(witness) == 0 {
			return nil, fmt.Errorf("unable to reconstruct script due to missing witness: %v", witness)
		}
		last := witness[len(witness)-1]
		hash := chainhash.HashH(last)

		script, err = payToWitnessScriptHashScript(hash[:])
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unsupported scriptclass %v", class.String())
	}

	return script, nil
}

// payToPubKeyHashScript creates a new script to pay a transaction
// output to a 20-byte pubkey hash. It is expected that the input is a valid
// hash.
func payToPubKeyHashScript(pubKeyHash []byte) ([]byte, error) {
	return txscript.NewScriptBuilder().AddOp(txscript.OP_DUP).AddOp(txscript.OP_HASH160).
		AddData(pubKeyHash).AddOp(txscript.OP_EQUALVERIFY).AddOp(txscript.OP_CHECKSIG).
		Script()
}

// payToWitnessPubKeyHashScript creates a new script to pay to a version 0
// pubkey hash witness program. The passed hash is expected to be valid.
func payToWitnessPubKeyHashScript(pubKeyHash []byte) ([]byte, error) {
	return txscript.NewScriptBuilder().AddOp(txscript.OP_0).AddData(pubKeyHash).Script()
}

// payToScriptHashScript creates a new script to pay a transaction output to a
// script hash. It is expected that the input is a valid hash.
func payToScriptHashScript(scriptHash []byte) ([]byte, error) {
	return txscript.NewScriptBuilder().AddOp(txscript.OP_HASH160).AddData(scriptHash).
		AddOp(txscript.OP_EQUAL).Script()
}

// payToWitnessScriptHashScript creates a new script to pay to a version 0
// script hash witness program. The passed hash is expected to be valid.
func payToWitnessScriptHashScript(scriptHash []byte) ([]byte, error) {
	return txscript.NewScriptBuilder().AddOp(txscript.OP_0).AddData(scriptHash).Script()
}

// IsUnspendable determines whether a tx is spendable or not.
// returns true if spendable, false if unspendable.
func IsUnspendable(o *wire.TxOut) bool {
	switch {
	case len(o.PkScript) > 10000: //len 0 is OK, spendable
		return true
	case len(o.PkScript) > 0 && o.PkScript[0] == 0x6a: // OP_RETURN is 0x6a
		return true
	default:
		return false
	}
}

// BlockToAdds turns the newly created utxos in a block into leaves that will
// be commited to the utreexo accumulator.
//
// skiplist will cause skip indexes of the utxos that match with the ones
// included in the slice. For example, if [0, 3, 11] is given as the skiplist,
// then utxos that appear in the 0th, 3rd, and 11th in the block will
// be skipped over.
func BlockToAddLeaves(block *btcutil.Block, skiplist []uint32, outCount int) []bip182.LeafData {
	// We're overallocating a little bit since all the unspendables
	// won't be appended. It's ok though for the pre-allocation savings.
	leaves := make([]bip182.LeafData, 0, outCount-len(skiplist))

	var txonum uint32
	for coinbase, tx := range block.Transactions() {
		for outIdx, txOut := range tx.MsgTx().TxOut {
			// Skip all the OP_RETURNs
			if IsUnspendable(txOut) {
				txonum++
				continue
			}
			// Skip txos on the skip list
			if len(skiplist) > 0 && skiplist[0] == txonum {
				skiplist = skiplist[1:]
				txonum++
				continue
			}

			op := wire.OutPoint{
				Hash:  *tx.Hash(),
				Index: uint32(outIdx),
			}

			var leaf = bip182.LeafData{
				BlockHash:  *block.Hash(),
				OutPoint:   op,
				Amount:     txOut.Value,
				PkScript:   txOut.PkScript,
				Height:     block.Height(),
				IsCoinBase: coinbase == 0,
			}

			leaves = append(leaves, leaf)
			txonum++
		}
	}

	return leaves
}

// ExcludedUtxo is the utxo that was excluded because it was spent and created
// within a given block interval.  It includes the creation height and the outpoint
// of the utxo.
type ExcludedUtxo struct {
	// Height is where this utxo was created.
	Height int32

	// Outpoint represents the utxo txid:vout.
	Outpoint wire.OutPoint
}

// BlockToDelLeaves takes a non-utreexo block and stxos and turns the block into
// leaves that are to be deleted.
//
// inskip is an optional argument. inskip will skip indexes of the txIns that match
// with the ones included in the slice. For example, if [0, 3, 11] is given as the
// inskip list, then txIns that appear in the 0th, 3rd, and 11th in the block will
// be skipped over.
//
// NOTE To opt out of the optional arguments inskip, just pass nil.
func BlockToDelLeaves(stxos []SpentTxOut, chain *BlockChain, block *btcutil.Block,
	inskip []uint32) (delLeaves []bip182.LeafData, err error) {

	if chain == nil {
		return nil, fmt.Errorf("Passed in chain is nil. Cannot make delLeaves")
	}

	var blockInIdx uint32
	for idx, tx := range block.Transactions() {
		if idx == 0 {
			// coinbase can have many inputs
			blockInIdx += uint32(len(tx.MsgTx().TxIn))
			continue
		}

		for _, txIn := range tx.MsgTx().TxIn {
			// Skip txos on the skip list
			if len(inskip) > 0 && inskip[0] == blockInIdx {
				inskip = inskip[1:]
				blockInIdx++
				continue
			}

			op := wire.OutPoint{
				Hash:  txIn.PreviousOutPoint.Hash,
				Index: txIn.PreviousOutPoint.Index,
			}

			stxo := stxos[blockInIdx-1]

			blockHash, err := chain.BlockHashByHeight(stxo.Height)
			if err != nil {
				return nil, err
			}
			if blockHash == nil {
				return nil, fmt.Errorf("Couldn't find blockhash for height %d",
					stxo.Height)
			}

			var pkType bip182.PkType

			scriptType, err := getReconstructScriptType(
				txIn.SignatureScript, stxo.PkScript, txIn.Witness)
			if err != nil {
				log.Debugf("getReconstructScriptType error. %v. "+
					"Defaulting to bip182.OtherTy", err)
				scriptType = txscript.NonStandardTy
			}
			switch scriptType {
			case txscript.PubKeyHashTy:
				pkType = bip182.PubKeyHashTy
			case txscript.WitnessV0PubKeyHashTy:
				pkType = bip182.WitnessV0PubKeyHashTy
			case txscript.ScriptHashTy:
				pkType = bip182.ScriptHashTy
			case txscript.WitnessV0ScriptHashTy:
				pkType = bip182.WitnessV0ScriptHashTy
			default:
				pkType = bip182.OtherTy
			}

			var leaf = bip182.LeafData{
				BlockHash:             *blockHash,
				OutPoint:              op,
				Amount:                stxo.Amount,
				ReconstructablePkType: pkType,
				PkScript:              stxo.PkScript,
				Height:                stxo.Height,
				IsCoinBase:            stxo.IsCoinBase,
			}

			delLeaves = append(delLeaves, leaf)
			blockInIdx++
		}
	}

	return
}

// BlockToDelLeavesWithHashes is equivalent to BlockToDelLeaves but resolves
// creation block hashes from a pre-snapshotted height->hash slice instead of
// acquiring chainView locks on every spent input.
func BlockToDelLeavesWithHashes(stxos []SpentTxOut, hashes []chainhash.Hash,
	block *btcutil.Block, inskip []uint32) ([]bip182.LeafData, error) {

	var delLeaves []bip182.LeafData
	if capEst := len(stxos) - len(inskip); capEst > 0 {
		delLeaves = make([]bip182.LeafData, 0, capEst)
	}

	var blockInIdx uint32
	for idx, tx := range block.Transactions() {
		if idx == 0 {
			blockInIdx += uint32(len(tx.MsgTx().TxIn))
			continue
		}

		for _, txIn := range tx.MsgTx().TxIn {
			if len(inskip) > 0 && inskip[0] == blockInIdx {
				inskip = inskip[1:]
				blockInIdx++
				continue
			}

			stxo := stxos[blockInIdx-1]
			if stxo.Height < 0 || int(stxo.Height) >= len(hashes) {
				return nil, fmt.Errorf("Couldn't find blockhash for height %d",
					stxo.Height)
			}

			var pkType bip182.PkType
			scriptType, err := getReconstructScriptType(
				txIn.SignatureScript, stxo.PkScript, txIn.Witness)
			if err != nil {
				log.Debugf("getReconstructScriptType error. %v. "+
					"Defaulting to bip182.OtherTy", err)
				scriptType = txscript.NonStandardTy
			}
			switch scriptType {
			case txscript.PubKeyHashTy:
				pkType = bip182.PubKeyHashTy
			case txscript.WitnessV0PubKeyHashTy:
				pkType = bip182.WitnessV0PubKeyHashTy
			case txscript.ScriptHashTy:
				pkType = bip182.ScriptHashTy
			case txscript.WitnessV0ScriptHashTy:
				pkType = bip182.WitnessV0ScriptHashTy
			default:
				pkType = bip182.OtherTy
			}

			delLeaves = append(delLeaves, bip182.LeafData{
				BlockHash:             hashes[stxo.Height],
				OutPoint:              txIn.PreviousOutPoint,
				Amount:                stxo.Amount,
				ReconstructablePkType: pkType,
				PkScript:              stxo.PkScript,
				Height:                stxo.Height,
				IsCoinBase:            stxo.IsCoinBase,
			})
			blockInIdx++
		}
	}

	return delLeaves, nil
}

// BlockUtreexoScratch holds reusable per-worker buffers for zero-allocation
// bulk extraction of Utreexo add/del leaves and txid computation.
type BlockUtreexoScratch struct {
	txBuf   []byte
	txids   []chainhash.Hash
	txidSet map[chainhash.Hash]struct{}
	inmap   map[wire.OutPoint]struct{}
	inskip  []uint32
	adds    []bip182.LeafData
	dels    []bip182.LeafData
	ripemd  hash.Hash
	h160Buf [20]byte
}

func (s *BlockUtreexoScratch) hash160(data []byte) []byte {
	sha := sha256.Sum256(data)
	if s.ripemd == nil {
		s.ripemd = ripemd160.New()
	} else {
		s.ripemd.Reset()
	}
	_, _ = s.ripemd.Write(sha[:])
	return s.ripemd.Sum(s.h160Buf[:0])
}

func (s *BlockUtreexoScratch) reconstructScriptType(sigScript, pkScript []byte, witness wire.TxWitness) (txscript.ScriptClass, error) {
	class := txscript.GetScriptClass(pkScript)
	switch class {
	case txscript.PubKeyHashTy:
		if len(sigScript) == 0 {
			return txscript.NonStandardTy,
				fmt.Errorf("Have %v script but sigscript is %v", class.String(), sigScript)
		}
		if len(pkScript) == 25 && bytes.Equal(s.hash160(lastScriptPushData(sigScript)), pkScript[3:23]) {
			return txscript.PubKeyHashTy, nil
		}
		return txscript.NonStandardTy, nil

	case txscript.ScriptHashTy:
		if len(sigScript) == 0 {
			return txscript.NonStandardTy,
				fmt.Errorf("Have %v script but sigscript is %v", class.String(), sigScript)
		}
		if len(pkScript) == 23 && bytes.Equal(s.hash160(lastScriptPushData(sigScript)), pkScript[2:22]) {
			return txscript.ScriptHashTy, nil
		}
		return txscript.NonStandardTy, nil

	case txscript.WitnessV0PubKeyHashTy:
		if len(witness) == 0 {
			return txscript.NonStandardTy,
				fmt.Errorf("Have %v script but witness is %v", class.String(), witness)
		}
		if len(pkScript) == 22 && bytes.Equal(s.hash160(witness[len(witness)-1]), pkScript[2:22]) {
			return txscript.WitnessV0PubKeyHashTy, nil
		}
		return txscript.NonStandardTy, nil

	case txscript.WitnessV0ScriptHashTy:
		if len(witness) == 0 {
			return txscript.NonStandardTy,
				fmt.Errorf("Have %v script but witness is %v", class.String(), witness)
		}
		h := sha256.Sum256(witness[len(witness)-1])
		if len(pkScript) == 34 && bytes.Equal(h[:], pkScript[2:34]) {
			return txscript.WitnessV0ScriptHashTy, nil
		}
		return txscript.NonStandardTy, nil
	default:
	}

	return txscript.NonStandardTy, nil
}

// ClearLeaves zeroes and resets the adds/dels slices so PkScript references
// can be garbage collected immediately after leaf hashing and encoding.
func (s *BlockUtreexoScratch) ClearLeaves() {
	clear(s.adds)
	s.adds = s.adds[:0]
	clear(s.dels)
	s.dels = s.dels[:0]
}

func appendCompactSize(dst []byte, v uint64) []byte {
	switch {
	case v < 0xfd:
		return append(dst, byte(v))
	case v <= 0xffff:
		return binary.LittleEndian.AppendUint16(append(dst, 0xfd), uint16(v))
	case v <= 0xffffffff:
		return binary.LittleEndian.AppendUint32(append(dst, 0xfe), uint32(v))
	default:
		return binary.LittleEndian.AppendUint64(append(dst, 0xff), v)
	}
}

// computeTxHashFast computes the non-witness double-SHA256 txid directly into a
// reusable byte buffer without wire.BtcEncode's binaryFreeList channel pool or
// per-tx sha256.New() heap allocations.
func computeTxHashFast(tx *wire.MsgTx, buf []byte) (chainhash.Hash, []byte) {
	buf = buf[:0]
	buf = binary.LittleEndian.AppendUint32(buf, uint32(tx.Version))
	buf = appendCompactSize(buf, uint64(len(tx.TxIn)))
	for _, in := range tx.TxIn {
		buf = append(buf, in.PreviousOutPoint.Hash[:]...)
		buf = binary.LittleEndian.AppendUint32(buf, in.PreviousOutPoint.Index)
		buf = appendCompactSize(buf, uint64(len(in.SignatureScript)))
		buf = append(buf, in.SignatureScript...)
		buf = binary.LittleEndian.AppendUint32(buf, in.Sequence)
	}
	buf = appendCompactSize(buf, uint64(len(tx.TxOut)))
	for _, out := range tx.TxOut {
		buf = binary.LittleEndian.AppendUint64(buf, uint64(out.Value))
		buf = appendCompactSize(buf, uint64(len(out.PkScript)))
		buf = append(buf, out.PkScript...)
	}
	buf = binary.LittleEndian.AppendUint32(buf, tx.LockTime)

	first := sha256.Sum256(buf)
	return chainhash.Hash(sha256.Sum256(first[:])), buf
}

// ExtractBlockUtreexoLeaves performs DedupeBlock + BlockToAddLeaves +
// BlockToDelLeavesWithHashes in a single pass using reusable worker scratch
// buffers, eliminating per-block map/slice allocations and wire.BtcEncode
// tx-hashing overhead during bulk catch-up.
//
// The returned adds and dels slices are backed by s and remain valid until the
// next call to ExtractBlockUtreexoLeaves or s.ClearLeaves().
func ExtractBlockUtreexoLeaves(
	s *BlockUtreexoScratch,
	block *btcutil.Block,
	blockHash chainhash.Hash,
	stxos []SpentTxOut,
	hashes []chainhash.Hash,
	chain *BlockChain,
) ([]bip182.LeafData, []bip182.LeafData, error) {
	txs := block.MsgBlock().Transactions
	nTx := len(txs)
	s.adds = s.adds[:0]
	s.dels = s.dels[:0]
	if nTx == 0 {
		return s.adds, s.dels, nil
	}

	if cap(s.txids) < nTx {
		s.txids = make([]chainhash.Hash, nTx)
	} else {
		s.txids = s.txids[:nTx]
	}

	height := block.Height()

	// Fast path: coinbase-only block (no inputs to dedupe or delete, no maps).
	if nTx == 1 {
		txid, buf := computeTxHashFast(txs[0], s.txBuf)
		s.txBuf = buf
		for outIdx, txOut := range txs[0].TxOut {
			if IsUnspendable(txOut) {
				continue
			}
			s.adds = append(s.adds, bip182.LeafData{
				BlockHash: blockHash,
				OutPoint: wire.OutPoint{
					Hash:  txid,
					Index: uint32(outIdx),
				},
				Amount:     txOut.Value,
				PkScript:   txOut.PkScript,
				Height:     height,
				IsCoinBase: true,
			})
		}
		return s.adds, s.dels, nil
	}

	// 1. Compute all txids once and populate reusable txidSet.
	if s.txidSet == nil {
		s.txidSet = make(map[chainhash.Hash]struct{}, nTx)
	} else {
		clear(s.txidSet)
	}
	nonCbIns := 0
	for idx, msgTx := range txs {
		txid, buf := computeTxHashFast(msgTx, s.txBuf)
		s.txBuf = buf
		s.txids[idx] = txid
		s.txidSet[txid] = struct{}{}
		if idx > 0 {
			nonCbIns += len(msgTx.TxIn)
		}
	}

	// 2. Dedupe inputs using reusable inmap and build inskip.
	if s.inmap == nil {
		s.inmap = make(map[wire.OutPoint]struct{}, nonCbIns)
	} else {
		clear(s.inmap)
	}
	s.inskip = s.inskip[:0]
	var inIdx uint32
	for idx, msgTx := range txs {
		if idx == 0 {
			inIdx += uint32(len(msgTx.TxIn))
			continue
		}
		for _, in := range msgTx.TxIn {
			_, inBlock := s.txidSet[in.PreviousOutPoint.Hash]
			_, repeated := s.inmap[in.PreviousOutPoint]
			if inBlock || repeated {
				s.inskip = append(s.inskip, inIdx)
			}
			s.inmap[in.PreviousOutPoint] = struct{}{}
			inIdx++
		}
	}

	// 3. Build dels directly while skipping inskip.
	inskip := s.inskip
	var blockInIdx uint32
	for idx, msgTx := range txs {
		if idx == 0 {
			blockInIdx += uint32(len(msgTx.TxIn))
			continue
		}
		for _, txIn := range msgTx.TxIn {
			if len(inskip) > 0 && inskip[0] == blockInIdx {
				inskip = inskip[1:]
				blockInIdx++
				continue
			}
			stxo := stxos[blockInIdx-1]
			var createHash chainhash.Hash
			if hashes != nil {
				if stxo.Height < 0 || int(stxo.Height) >= len(hashes) {
					return nil, nil, fmt.Errorf("Couldn't find blockhash for height %d", stxo.Height)
				}
				createHash = hashes[stxo.Height]
			} else {
				if chain == nil {
					return nil, nil, fmt.Errorf("Passed in chain is nil. Cannot make delLeaves")
				}
				bh, err := chain.BlockHashByHeight(stxo.Height)
				if err != nil {
					return nil, nil, err
				}
				if bh == nil {
					return nil, nil, fmt.Errorf("Couldn't find blockhash for height %d", stxo.Height)
				}
				createHash = *bh
			}

			var pkType bip182.PkType
			scriptType, err := s.reconstructScriptType(
				txIn.SignatureScript, stxo.PkScript, txIn.Witness)
			if err != nil {
				log.Debugf("getReconstructScriptType error. %v. "+
					"Defaulting to bip182.OtherTy", err)
				scriptType = txscript.NonStandardTy
			}
			switch scriptType {
			case txscript.PubKeyHashTy:
				pkType = bip182.PubKeyHashTy
			case txscript.WitnessV0PubKeyHashTy:
				pkType = bip182.WitnessV0PubKeyHashTy
			case txscript.ScriptHashTy:
				pkType = bip182.ScriptHashTy
			case txscript.WitnessV0ScriptHashTy:
				pkType = bip182.WitnessV0ScriptHashTy
			default:
				pkType = bip182.OtherTy
			}

			s.dels = append(s.dels, bip182.LeafData{
				BlockHash:             createHash,
				OutPoint:              txIn.PreviousOutPoint,
				Amount:                stxo.Amount,
				ReconstructablePkType: pkType,
				PkScript:              stxo.PkScript,
				Height:                stxo.Height,
				IsCoinBase:            stxo.IsCoinBase,
			})
			blockInIdx++
		}
	}

	// 4. Build adds directly, skipping unspendable outputs and outputs spent
	// within the same block (present in s.inmap).
	for idx, msgTx := range txs {
		txid := s.txids[idx]
		isCb := idx == 0
		for outIdx, txOut := range msgTx.TxOut {
			if IsUnspendable(txOut) {
				continue
			}
			op := wire.OutPoint{
				Hash:  txid,
				Index: uint32(outIdx),
			}
			if !isCb {
				if _, spentInBlock := s.inmap[op]; spentInBlock {
					continue
				}
			}
			s.adds = append(s.adds, bip182.LeafData{
				BlockHash:  blockHash,
				OutPoint:   op,
				Amount:     txOut.Value,
				PkScript:   txOut.PkScript,
				Height:     height,
				IsCoinBase: isCb,
			})
		}
	}

	return s.adds, s.dels, nil
}

// TxToDelLeaves takes a tx and generates the leaf datas for all the inputs.  The
// leaf datas represent a utxoviewpoinnt just for the tx, along with the accumulator
// proof that proves all the txIns' inclusion.
func TxToDelLeaves(tx *btcutil.Tx, chain *BlockChain) ([]bip182.LeafData, error) {
	confirmedUtxoView, err := chain.FetchUtxoView(tx)
	if err != nil {
		return nil, err
	}

	// TODO this is dumb since FetchUtxoView never needs to
	// add the outputs.
	prevOut := wire.OutPoint{Hash: *tx.Hash()}
	for txOutIdx := range tx.MsgTx().TxOut {
		prevOut.Index = uint32(txOutIdx)
		confirmedUtxoView.RemoveEntry(prevOut)
	}

	viewLen := len(confirmedUtxoView.Entries())

	// We should have fetched the exact same count as there are txins
	// since unconfimred txs will be in the map as well.
	if viewLen != len(tx.MsgTx().TxIn) {
		err = fmt.Errorf("utxoview fetch fail.  Have %d txIns but %d view entries",
			len(tx.MsgTx().TxIn), viewLen)
		return nil, err
	}

	// Prep the UDatas to be sent over.  These will also be
	// used to generate the accumulator proofs.
	leafDatas := make([]bip182.LeafData, 0, viewLen)
	for _, txIn := range tx.MsgTx().TxIn {
		entry := confirmedUtxoView.LookupEntry(txIn.PreviousOutPoint)
		// Only initialize with height of -1 to mark that this
		// tx has not yet been included in a block.
		if entry == nil {
			log.Debugf("Marking %s as uncomfirmed for tx %s",
				txIn.PreviousOutPoint.String(), tx.Hash().String())
			ld := bip182.LeafData{}
			ld.SetUnconfirmed()
			leafDatas = append(leafDatas, ld)
			continue
		}
		// Error out if the input being reference is already spent.
		if entry.IsSpent() {
			err := fmt.Errorf("Couldn't generate UData for tx %s "+
				"as input %s being referenced is marked as spent",
				tx.Hash().String(), txIn.PreviousOutPoint.String())
			return nil, err
		}

		blockHash, err := chain.BlockHashByHeight(entry.BlockHeight())
		if err != nil {
			return nil, err
		}
		if blockHash == nil {
			err := fmt.Errorf("Couldn't find blockhash for height %d",
				entry.BlockHeight())
			return nil, err
		}

		var pkType bip182.PkType

		scriptType, err := getReconstructScriptType(
			txIn.SignatureScript, entry.PkScript(), txIn.Witness)
		if err != nil {
			log.Debugf("getReconstructScriptType error. %v. "+
				"Defaulting to bip182.OtherTy", err)
			scriptType = txscript.NonStandardTy
		}
		switch scriptType {
		case txscript.PubKeyHashTy:
			pkType = bip182.PubKeyHashTy
		case txscript.WitnessV0PubKeyHashTy:
			pkType = bip182.WitnessV0PubKeyHashTy
		case txscript.ScriptHashTy:
			pkType = bip182.ScriptHashTy
		case txscript.WitnessV0ScriptHashTy:
			pkType = bip182.WitnessV0ScriptHashTy
		default:
			pkType = bip182.OtherTy
		}

		leaf := bip182.LeafData{
			BlockHash:             *blockHash,
			OutPoint:              txIn.PreviousOutPoint,
			Amount:                entry.Amount(),
			Height:                entry.BlockHeight(),
			IsCoinBase:            entry.IsCoinBase(),
			ReconstructablePkType: pkType,
		}
		// Copy the key over so it doesn't get dropped while
		// we're still using it.
		//
		// TODO check if this copy actually needs to happen.
		// Might not need it and could save a bit of memory.
		leaf.PkScript = make([]byte, len(entry.PkScript()))
		copy(leaf.PkScript, entry.PkScript())

		leafDatas = append(leafDatas, leaf)
	}

	// The count of leaf datas and txins should always be the same as
	// we account for unconfirmed referenced outputs for tx udata
	// serialization.
	if len(leafDatas) != len(tx.MsgTx().TxIn) {
		err = fmt.Errorf("Failed to generate UData.  Have %d txins but %d leaf datas",
			len(tx.MsgTx().TxIn), len(leafDatas))
		return nil, err
	}

	return leafDatas, nil
}

// GetRoots returns the utreexo roots of the current UtreexoViewpoint.
//
// This function is NOT safe for concurrent access. GetRoots should not
// be called when the UtreexoViewpoint is being modified.
func (uview *UtreexoViewpoint) GetRoots() []*chainhash.Hash {
	roots := uview.accumulator.GetRoots()

	chainhashRoots := make([]*chainhash.Hash, len(roots))

	for i, root := range roots {
		newRoot := chainhash.Hash(root)
		chainhashRoots[i] = &newRoot
	}

	return chainhashRoots
}

// Equal compares the UtreexoViewpoint with the roots that were passed in.
// returns true if they are equal.
//
// This function is NOT safe for concurrent access. Equal should not be called
// when the UtreexoViewpoint is being modified.
func (uview *UtreexoViewpoint) Equal(compRoots []*chainhash.Hash) bool {
	uViewRoots := uview.accumulator.GetRoots()
	if len(uViewRoots) != len(compRoots) {
		log.Criticalf("Length of the given roots differs from the one" +
			"fetched from the utreexoViewpoint.")
		return false
	}

	passedInRoots := make([]utreexo.Hash, len(compRoots))

	for i, compRoot := range compRoots {
		passedInRoots[i] = utreexo.Hash(*compRoot)
	}

	for i, root := range passedInRoots {
		if !bytes.Equal(root[:], uViewRoots[i][:]) {
			log.Criticalf("The compared Utreexo roots differ."+
				"Passed in root:%x\nRoot from utreexoViewpoint:%x\n", uViewRoots[i], root)
			return false
		}
	}

	return true
}

// VerifyAccProof verifies the given accumulator proof.  Returns an error if the
// verification failed.
func (uview *UtreexoViewpoint) VerifyAccProof(toProve []utreexo.Hash,
	proof *utreexo.Proof) error {
	return uview.accumulator.Verify(toProve, *proof, false)
}

// ToString outputs a string of the underlying accumulator.
func (uview *UtreexoViewpoint) ToString() string {
	return uview.accumulator.String()
}

// compareRoots is the underlying method that calls the utreexo accumulator code
func (uview *UtreexoViewpoint) compareRoots(compRoot []utreexo.Hash) bool {
	uviewRoots := uview.accumulator.GetRoots()

	if len(uviewRoots) != len(compRoot) {
		log.Criticalf("Length of the given roots differs from the one" +
			"fetched from the utreexoViewpoint.")
		return false
	}

	for i, root := range compRoot {
		if !bytes.Equal(root[:], uviewRoots[i][:]) {
			log.Debugf("The compared Utreexo roots differ."+
				"Passed in root:%x\nRoot from utreexoViewpoint:%x\n", root, uviewRoots[i])
			return false
		}
	}

	return true
}

// PruneAll deletes all the cached leaves in the utreexo viewpoint, leaving only the
// roots of the accumulator.
func (uview *UtreexoViewpoint) PruneAll() {
	newUView := uview.CopyWithRoots()
	uview.accumulator = newUView.accumulator
}

// NewUtreexoViewpoint returns an empty UtreexoViewpoint
func NewUtreexoViewpoint() *UtreexoViewpoint {
	return &UtreexoViewpoint{
		accumulator: utreexo.NewMapPollard(false),
	}
}

// GetUtreexoView returns the underlying utreexo viewpoint.
func (b *BlockChain) GetUtreexoView() *UtreexoViewpoint {
	return b.utreexoView
}

// NumLeaves returns the total number of elements (aka leaves) in the accumulator.
func (uview *UtreexoViewpoint) NumLeaves() uint64 {
	return uview.accumulator.NumLeaves
}

// IsUtreexoViewActive returns true if the node depends on the utreexoView
// instead of a full UTXO set.  Returns false if it's not.
func (b *BlockChain) IsUtreexoViewActive() bool {
	var utreexoActive bool
	b.chainLock.Lock()
	if b.utreexoView != nil {
		utreexoActive = true
	}
	b.chainLock.Unlock()

	return utreexoActive
}

// IsAssumeUtreexo returns true if the assume utreexo points are set.
func (b *BlockChain) IsAssumeUtreexo() bool {
	return len(b.assumeUtreexoPoint.Roots) > 0 && len(b.utreexoView.GetRoots()) == 0
}

// VerifyUData processes the given UData and then verifies that the proof validates
// with the underlying UtreexoViewpoint for the txIns that are given.
//
// NOTE: the caller must not include any txIns for tx that isn't already included
// a block (ex: CPFP txs) as this will make the accumulator verification fail.
//
// The passed in txIns must be in the same order they appear in the transaction.
// A mixed up ordering will make the verification fail.
//
// This function does not modify the underlying UtreexoViewpoint.
// This function is safe for concurrent access.
func (b *BlockChain) VerifyUData(ud *bip183.UData, txIns []*wire.TxIn, remember bool) error {
	// Nothing to prove.
	if len(txIns) == 0 {
		return nil
	}

	// If there is something to prove but ud is nil, return an error.
	if ud == nil {
		return fmt.Errorf("VerifyUData(): passed in UData is nil. " +
			"Cannot validate utreexo accumulator proof")
	}

	var err error
	ud.LeafDatas, err = b.ReconstructLeafDatas(ud.LeafDatas, txIns)
	if err != nil {
		return err
	}

	delHashes := make([]utreexo.Hash, 0, len(ud.LeafDatas))
	for _, ld := range ud.LeafDatas {
		if ld.IsCompact() || ld.IsUnconfirmed() {
			continue
		}

		delHashes = append(delHashes, ld.LeafHash())
	}

	// Acquire read lock before accessing the accumulator state.
	b.chainLock.RLock()
	defer b.chainLock.RUnlock()

	// VerifyBatchProof checks that the utreexo proofs are valid without
	// mutating the accumulator.
	err = b.utreexoView.accumulator.VerifyPartialProof(ud.AccProof.Targets, delHashes, ud.AccProof.Proof, remember)
	if err != nil {
		str := "Verify fail. All txIns-leaf datas:\n"
		for i, txIn := range txIns {
			leafHash := ud.LeafDatas[i].LeafHash()
			str += fmt.Sprintf("txIn: %s, leafdata: %s, hash %s\n", txIn.PreviousOutPoint.String(),
				ud.LeafDatas[i].String(), hex.EncodeToString(leafHash[:]))
		}
		str += fmt.Sprintf("err: %s", err.Error())
		return fmt.Errorf("%v", str)
	}

	if remember {
		log.Debugf("cached hashes: %v", delHashes)
	}

	return nil
}

// GenerateUDataPartial generates a utreexo data based on the current state of the utreexo viewpoint.
// It leaves out the full proof hashes and only fetches the requested positions.
//
// This function is safe for concurrent access.
func (b *BlockChain) GenerateUDataPartial(dels []bip182.LeafData, positions []uint64) (*bip183.UData, error) {
	b.chainLock.RLock()
	defer b.chainLock.RUnlock()

	ud := new(bip183.UData)
	ud.LeafDatas = dels

	delHashes := make([]utreexo.Hash, 0, len(dels))
	for _, del := range dels {
		// We can't calculate the correct hash if the leaf data is in
		// the compact state.
		if !del.IsUnconfirmed() {
			delHashes = append(delHashes, del.LeafHash())
		}
	}
	targets := b.getLeafHashPositions(delHashes)

	// Fetch the requested hashes.
	hashes := make([]utreexo.Hash, len(positions))
	for i, pos := range positions {
		hashes[i] = b.utreexoView.accumulator.GetHash(pos)
	}

	// Put the proof together and return.
	ud.AccProof = utreexo.Proof{
		Targets: targets,
		Proof:   hashes,
	}

	return ud, nil
}

// GenerateUData generates a utreexo data based on the current state of the utreexo viewpoint.
//
// This function is safe for concurrent access.
func (b *BlockChain) GenerateUData(dels []bip182.LeafData) (*bip183.UData, error) {
	b.chainLock.RLock()
	defer b.chainLock.RUnlock()

	ud, err := bip183.GenerateUData(dels, &b.utreexoView.accumulator)
	if err != nil {
		return nil, err
	}

	return ud, nil
}

// PruneFromAccumulator uncaches the given hashes from the accumulator.  No action is taken
// if the hashes are not already cached.
func (b *BlockChain) PruneFromAccumulator(leaves []bip182.LeafData) error {
	if b.utreexoView == nil {
		return fmt.Errorf("This blockchain instance doesn't have an " +
			"accumulator. Cannot prune leaves")
	}

	b.chainLock.Lock()
	defer b.chainLock.Unlock()

	hashes := make([]utreexo.Hash, 0, len(leaves))
	for i := range leaves {
		// Unconfirmed leaves aren't present in the accumulator.
		if leaves[i].IsUnconfirmed() {
			continue
		}

		if leaves[i].IsCompact() {
			return fmt.Errorf("Cannot generate hash as " +
				"the leafdata is compact")
		}

		hashes = append(hashes, leaves[i].LeafHash())
	}

	log.Debugf("uncaching hashes: %v", hashes)

	err := b.utreexoView.accumulator.Prune(hashes)
	if err != nil {
		return err
	}

	return nil
}

// packedPositions fetches and returns the positions of the leafHashes as chainhash.Hash.
//
// This function is NOT safe for concurrent access.
func (b *BlockChain) packedPositions(leafHashes []utreexo.Hash) []chainhash.Hash {
	positions := b.utreexoView.accumulator.GetLeafHashPositions(leafHashes)
	return bip183.Uint64sToPackedHashes(positions)
}

// PackedPositions fetches and returns the positions of the leafHashes as chainhash.Hash.
//
// This function is safe for concurrent access.
func (b *BlockChain) PackedPositions(leafHashes []utreexo.Hash) []chainhash.Hash {
	b.chainLock.RLock()
	defer b.chainLock.RUnlock()

	return b.packedPositions(leafHashes)
}

// getLeafHashPositions returns the positions of the passed in leaf hashes.
//
// This function is NOT safe for concurrent access.
func (b *BlockChain) getLeafHashPositions(leafHashes []utreexo.Hash) []uint64 {
	return b.utreexoView.accumulator.GetLeafHashPositions(leafHashes)
}

// GetLeafHashPositions returns the positions of the passed in leaf hashes.
//
// This function is safe for concurrent access.
func (b *BlockChain) GetLeafHashPositions(leafHashes []utreexo.Hash) []uint64 {
	b.chainLock.RLock()
	defer b.chainLock.RUnlock()

	return b.getLeafHashPositions(leafHashes)
}

// GetNeededPositions returns the positions of the needed hashes in order to verify the
// positions passed in.
//
// This function is safe for concurrent access.
func (b *BlockChain) GetNeededPositions(packedPositions []chainhash.Hash) []chainhash.Hash {
	b.chainLock.RLock()
	defer b.chainLock.RUnlock()

	positions := bip183.PackedHashesToUint64(packedPositions)
	missing := b.utreexoView.accumulator.GetMissingPositions(positions)
	return bip183.Uint64sToPackedHashes(missing)
}

// FetchUtreexoViewpoint returns the utreexo viewpoint at the given block hash.
// returns nil if it wasn't found.
//
// This function is safe for concurrent access.
func (b *BlockChain) FetchUtreexoViewpoint(blockHash *chainhash.Hash) (*UtreexoViewpoint, error) {
	b.chainLock.RLock()
	defer b.chainLock.RUnlock()

	// Quick check to not panic.
	if b.utreexoView == nil {
		return nil, nil
	}

	var utreexoView *UtreexoViewpoint
	err := b.db.View(func(dbTx database.Tx) error {
		var err error
		utreexoView, err = dbFetchUtreexoView(dbTx, blockHash)
		return err
	})
	if err != nil {
		return nil, err
	}

	return utreexoView, nil
}

// IsAggZero returns true if the underlying aggregator in the utreexoViewpoint is 0. False if not.
func (b *BlockChain) IsAggZero() bool {
	return b.utreexoView.agg.IsAggZero()
}

// ChainTipProof represents all the information that is needed to prove that a
// utxo exists in the chain tip with utreexo accumulator proof.
type ChainTipProof struct {
	ProvedAtHash *chainhash.Hash
	AccProof     *utreexo.Proof
	HashesProven []utreexo.Hash
}

// Serialize encodes the chain-tip proof into the passed in writer.
func (ctp *ChainTipProof) Serialize(w io.Writer) error {
	_, err := w.Write(ctp.ProvedAtHash[:])
	if err != nil {
		return err
	}

	err = bip183.BatchProofSerialize(w, ctp.AccProof)
	if err != nil {
		return err
	}

	buf := make([]byte, 4)
	binary.LittleEndian.PutUint32(buf, uint32(len(ctp.HashesProven)))

	_, err = w.Write(buf)
	if err != nil {
		return err
	}

	for _, hash := range ctp.HashesProven {
		_, err = w.Write(hash[:])
		if err != nil {
			return err
		}
	}

	return nil
}

// Deserialize decodes a chain-tip proof from the given reader.
func (ctp *ChainTipProof) Deserialize(r io.Reader) error {
	var provedAtHash chainhash.Hash
	_, err := r.Read(provedAtHash[:])
	if err != nil {
		return err
	}

	ctp.ProvedAtHash = &provedAtHash

	bp, err := bip183.BatchProofDeserialize(r)
	if err != nil {
		return err
	}
	ctp.AccProof = bp

	countBuf := make([]byte, 4)
	_, err = r.Read(countBuf)
	if err != nil {
		return err
	}

	hashesProven := make([]utreexo.Hash, binary.LittleEndian.Uint32(countBuf))
	for i := range hashesProven {
		_, err = r.Read(hashesProven[i][:])
		if err != nil {
			return err
		}
	}
	ctp.HashesProven = hashesProven

	return nil
}

// String returns a hex encoded string of the chain-tip proof.
func (ctp *ChainTipProof) String() string {
	var buf bytes.Buffer
	err := ctp.Serialize(&buf)
	if err != nil {
		return fmt.Sprintf("err: %v", err)
	}

	return hex.EncodeToString(buf.Bytes())
}

// DecodeString takes a string and decodes and deserializes the chain-tip proof
// from the string.
func (ctp *ChainTipProof) DecodeString(proof string) error {
	proofBytes, err := hex.DecodeString(proof)
	if err != nil {
		return err
	}

	r := bytes.NewReader(proofBytes)
	err = ctp.Deserialize(r)
	if err != nil {
		return err
	}

	return nil
}
