//go:build rpctest

package integration

import (
	"net"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
	"github.com/utreexo/utreexod/bip183"
	"github.com/utreexo/utreexod/integration/rpctest"
	"github.com/utreexo/utreexod/peer"
)

func TestPrunedNodeServesRecentProofs(t *testing.T) {
	bridge, err := rpctest.New(&chaincfg.RegressionNetParams, nil, []string{
		"--flatutreexoproofindex", "--nobdkwallet", "--prune=0",
	}, "")
	require.NoError(t, err)
	defer bridge.TearDown()
	require.NoError(t, bridge.SetUp(true, 0))

	hashes, err := bridge.Client.Generate(300)
	require.NoError(t, err)

	csn, err := rpctest.New(&chaincfg.RegressionNetParams, nil, []string{
		"--nobdkwallet", "--prune=550",
	}, "")
	require.NoError(t, err)
	defer csn.TearDown()
	require.NoError(t, csn.SetUp(true, 0))
	require.NoError(t, rpctest.ConnectNode(csn, bridge))
	require.NoError(t, rpctest.JoinNodes([]*rpctest.Harness{csn, bridge}, rpctest.Blocks))

	verack := make(chan struct{}, 1)
	proofs := make(chan chainhash.Hash, 2)
	p, err := peer.NewOutboundPeer(&peer.Config{
		UserAgentName:    "prunedproof-test",
		UserAgentVersion: "0.0.1",
		ChainParams:      &chaincfg.RegressionNetParams,
		Services:         bip183.SFNodeUtreexo,
		Listeners: peer.MessageListeners{
			OnVerAck: func(*peer.Peer, *wire.MsgVerAck) {
				verack <- struct{}{}
			},
			OnUtreexoProof: func(_ *peer.Peer, msg *bip183.MsgUtreexoProof) {
				proofs <- msg.BlockHash
			},
		},
	}, csn.P2PAddress())
	require.NoError(t, err)
	conn, err := net.Dial("tcp", csn.P2PAddress())
	require.NoError(t, err)
	p.AssociateConnection(conn)
	defer p.Disconnect()

	select {
	case <-verack:
	case <-time.After(5 * time.Second):
		t.Fatal("no verack")
	}

	// the old block is skipped, so the first answer is for the tip
	old, tip := *hashes[0], *hashes[len(hashes)-1]
	for _, hash := range []chainhash.Hash{old, tip} {
		req := &bip183.MsgGetUtreexoProof{BlockHash: hash}
		req.SetTargetRequestBit()
		req.SetProofHashRequestBit()
		req.SetLeafDataRequestBit()
		p.QueueMessage(req, nil)
	}

	select {
	case got := <-proofs:
		require.Equal(t, tip, got)
	case <-time.After(5 * time.Second):
		t.Fatal("no proof for the tip")
	}
}
