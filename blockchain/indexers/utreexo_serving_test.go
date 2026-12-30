package indexers

import (
	"sort"
	"testing"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
	"github.com/utreexo/utreexo"
	"github.com/utreexo/utreexo/forest"
	"github.com/utreexo/utreexod/bip182"
	"github.com/utreexo/utreexod/bip183"
	"github.com/utreexo/utreexod/blockchain"
	"github.com/utreexo/utreexod/btcutil"
)

// servingIndex is the subset of the proof index serving surface this test
// drives. Both the DB-backed UtreexoProofIndex and the FlatUtreexoProofIndex
// implement it.
type servingIndex interface {
	ProveUtxos([]*blockchain.UtxoEntry, *[]wire.OutPoint) (*blockchain.ChainTipProof, error)
	GetLeafHashPositions([]utreexo.Hash) []uint64
	GenerateUDataPartial([]bip182.LeafData, []uint64) (*bip183.UData, error)
	VerifyAccProof([]utreexo.Hash, *utreexo.Proof) error
}

// adversarialServingPositions returns positions a malicious peer could pack into
// a proof request: edge values and every power-of-two boundary across the uint64
// range. GenerateUDataPartial feeds these straight into the accumulator's
// GetHash, so it must absorb them without panicking.
func adversarialServingPositions() []uint64 {
	out := []uint64{0, 1, 2, ^uint64(0), ^uint64(0) - 1, 1 << 62, 1 << 63}
	for r := uint8(0); r < 64; r++ {
		out = append(out, uint64(1)<<r)
	}
	return out
}

// buildLeafDatas reconstructs the LeafData for each utxo the same way ProveUtxos
// does, so the serving methods can be driven with real confirmed leaves.
func buildLeafDatas(t *testing.T, chain *blockchain.BlockChain,
	utxos []*blockchain.UtxoEntry, outpoints []wire.OutPoint) []bip182.LeafData {

	t.Helper()
	dels := make([]bip182.LeafData, 0, len(utxos))
	for i, utxo := range utxos {
		blockHash, err := chain.BlockHashByHeight(utxo.BlockHeight())
		require.NoError(t, err)
		dels = append(dels, bip182.LeafData{
			BlockHash:  *blockHash,
			OutPoint:   outpoints[i],
			Amount:     utxo.Amount(),
			PkScript:   utxo.PkScript(),
			Height:     utxo.BlockHeight(),
			IsCoinBase: utxo.IsCoinBase(),
		})
	}
	return dels
}

// checkServing drives one index through the serving paths and verifies the
// proofs it hands out.
func checkServing(t *testing.T, name string, si servingIndex, state *forest.Forest,
	chain *blockchain.BlockChain, utxos []*blockchain.UtxoEntry, outpoints []wire.OutPoint) {

	t.Helper()

	// ProveUtxos (the RPC chain-tip-inclusion path) returns a full proof that
	// verifies against the live accumulator.
	proof, err := si.ProveUtxos(utxos, &outpoints)
	require.NoErrorf(t, err, "%s: ProveUtxos", name)
	require.NoErrorf(t, si.VerifyAccProof(proof.HashesProven, proof.AccProof),
		"%s: ProveUtxos proof must verify", name)

	// Reconstruct the leaves and order them by accumulator position, the order a
	// proof's targets must be in.
	dels := buildLeafDatas(t, chain, utxos, outpoints)
	hashes := make([]utreexo.Hash, len(dels))
	for i := range dels {
		hashes[i] = dels[i].LeafHash()
	}
	pos := si.GetLeafHashPositions(hashes)
	order := make([]int, len(dels))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(a, b int) bool { return pos[order[a]] < pos[order[b]] })
	sortedDels := make([]bip182.LeafData, len(dels))
	for i, o := range order {
		sortedDels[i] = dels[o]
	}
	sortedHashes := make([]utreexo.Hash, len(sortedDels))
	for i := range sortedDels {
		sortedHashes[i] = sortedDels[i].LeafHash()
	}

	// GetLeafHashPositions returns the position each leaf actually reads back at.
	targets := si.GetLeafHashPositions(sortedHashes)
	require.Lenf(t, targets, len(sortedHashes), "%s: positions length", name)
	for i, p := range targets {
		require.Equalf(t, sortedHashes[i], state.GetHash(p),
			"%s: leaf %d does not read back at served position %d", name, i, p)
	}

	// The partial-proof round trip: a peer asks for the proof positions it needs
	// to verify these targets, the index fills them via GenerateUDataPartial, and
	// the resulting proof verifies. This is the relay-serving path end to end.
	numLeaves := state.GetNumLeaves()
	treeRows := utreexo.TreeRows(numLeaves)
	treeTargets := utreexo.TranslatePositions(targets, forest.DefaultForestRows, treeRows)
	proofPos, _ := utreexo.ProofPositions(treeTargets, numLeaves, treeRows)
	proofPos = utreexo.TranslatePositions(proofPos, treeRows, forest.DefaultForestRows)
	ud, err := si.GenerateUDataPartial(sortedDels, proofPos)
	require.NoErrorf(t, err, "%s: GenerateUDataPartial", name)
	require.Equalf(t, targets, ud.AccProof.Targets, "%s: partial proof targets", name)
	require.NoErrorf(t, si.VerifyAccProof(sortedHashes, &ud.AccProof),
		"%s: partial proof from GenerateUDataPartial must verify", name)

	// Adversarial peer positions do not panic the serving method.
	require.NotPanicsf(t, func() { si.GenerateUDataPartial(nil, adversarialServingPositions()) },
		"%s: GenerateUDataPartial panicked on adversarial positions", name)
}

// TestUtreexoServedProofsVerify drives the proof index serving methods through a
// real chain and confirms they hand out correct, verifiable proofs: ProveUtxos
// yields a full proof that verifies, and a peer that requests the proof
// positions it needs gets a partial proof from GenerateUDataPartial that also
// verifies. GetLeafHashPositions is checked to resolve each leaf to the position
// it reads back at, and GenerateUDataPartial is checked not to panic on
// adversarial peer positions. Both the DB-backed and flat indexes are exercised.
func TestUtreexoServedProofsVerify(t *testing.T) {
	chain, indexes, params, _, tearDown := indexersTestChain(t)
	defer tearDown()

	// Build coinbase-only blocks so every coinbase output stays unspent and
	// present in the accumulator.
	tip := btcutil.NewBlock(params.GenesisBlock)
	tip.SetHeight(0)
	var spendable []*blockchain.SpendableOut
	for b := 0; b < 20; b++ {
		var newSpends []*blockchain.SpendableOut
		var err error
		tip, newSpends, err = blockchain.AddBlock(chain, tip, nil)
		require.NoErrorf(t, err, "AddBlock at height %d", b+1)
		spendable = append(spendable, newSpends...)
	}
	require.GreaterOrEqual(t, len(spendable), 5, "need several spendable outputs")

	// Collect a handful of unspent outputs to prove.
	var utxos []*blockchain.UtxoEntry
	var outpoints []wire.OutPoint
	for _, s := range spendable[:5] {
		entry, err := chain.FetchUtxoEntry(s.PrevOut)
		require.NoError(t, err)
		require.NotNil(t, entry)
		require.False(t, entry.IsSpent(), "output %v unexpectedly spent", s.PrevOut)
		utxos = append(utxos, entry)
		outpoints = append(outpoints, s.PrevOut)
	}

	for _, indexer := range indexes {
		switch idx := indexer.(type) {
		case *UtreexoProofIndex:
			checkServing(t, "utreexoproofindex", idx, idx.utreexoState.state, chain, utxos, outpoints)
		case *FlatUtreexoProofIndex:
			checkServing(t, "flatutreexoproofindex", idx, idx.utreexoState.state, chain, utxos, outpoints)
		}
	}
}
