package integration

import (
	"net"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/utreexo/utreexod/bip183"
	"github.com/utreexo/utreexod/btcutil"
	"github.com/utreexo/utreexod/integration/rpctest"
	"github.com/utreexo/utreexod/peer"
	"github.com/utreexo/utreexod/txscript"
)

func TestGetUtreexoProofRequestMask(t *testing.T) {
	bridgeNodeArgs := []string{
		"--flatutreexoproofindex",
		"--noutreexo",
		"--nobdkwallet",
		"--prune=0",
	}
	bridgeNode, err := rpctest.New(&chaincfg.RegressionNetParams, nil, bridgeNodeArgs, "")
	if err != nil {
		t.Fatalf("unable to create bridge harness: %v", err)
	}
	if err := bridgeNode.SetUp(true, 0); err != nil {
		t.Fatalf("unable to set up bridge node: %v", err)
	}
	defer bridgeNode.TearDown()

	if _, err := bridgeNode.Client.Generate(105); err != nil {
		t.Fatalf("generate initial blocks: %v", err)
	}

	addr, err := bridgeNode.NewAddress()
	if err != nil {
		t.Fatalf("new address: %v", err)
	}
	pkScript, err := txscript.PayToAddrScript(addr)
	if err != nil {
		t.Fatalf("pkscript: %v", err)
	}
	out := wire.NewTxOut(10*btcutil.SatoshiPerBitcoin, pkScript)
	if _, err := bridgeNode.SendOutputs([]*wire.TxOut{out}, 10); err != nil {
		t.Fatalf("send outputs: %v", err)
	}
	hashes, err := bridgeNode.Client.Generate(1)
	if err != nil {
		t.Fatalf("generate spend block: %v", err)
	}
	targetBlock := *hashes[0]

	verackCh := make(chan struct{}, 1)
	proofCh := make(chan *bip183.MsgUtreexoProof, 8)
	p, err := peer.NewOutboundPeer(&peer.Config{
		UserAgentName:    "getutreexoproof-test",
		UserAgentVersion: "0.0.1",
		ChainParams:      &chaincfg.RegressionNetParams,
		Services:         bip183.SFNodeUtreexo,
		Listeners: peer.MessageListeners{
			OnVerAck: func(_ *peer.Peer, _ *wire.MsgVerAck) {
				verackCh <- struct{}{}
			},
			OnUtreexoProof: func(_ *peer.Peer, msg *bip183.MsgUtreexoProof) {
				proofCh <- msg
			},
		},
	}, bridgeNode.P2PAddress())
	if err != nil {
		t.Fatalf("NewOutboundPeer: %v", err)
	}
	conn, err := net.Dial("tcp", bridgeNode.P2PAddress())
	if err != nil {
		t.Fatalf("net.Dial: %v", err)
	}
	p.AssociateConnection(conn)
	defer p.Disconnect()

	select {
	case <-verackCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for verack")
	}

	request := func(name string, req *bip183.MsgGetUtreexoProof) *bip183.MsgUtreexoProof {
		t.Helper()
		p.QueueMessage(req, nil)
		select {
		case resp := <-proofCh:
			return resp
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: timed out waiting for uproof", name)
			return nil
		}
	}

	reqAll := &bip183.MsgGetUtreexoProof{BlockHash: targetBlock}
	reqAll.SetTargetRequestBit()
	reqAll.SetProofHashRequestBit()
	reqAll.SetLeafDataRequestBit()
	full := request("all", reqAll)
	if len(full.Targets) == 0 || len(full.ProofHashes) == 0 || len(full.LeafDatas) == 0 {
		t.Fatalf("expected non-empty baseline proof, got targets=%d proof_hashes=%d leaf_datas=%d",
			len(full.Targets), len(full.ProofHashes), len(full.LeafDatas))
	}

	tests := []struct {
		name            string
		setBits         func(*bip183.MsgGetUtreexoProof)
		wantTargets     int
		wantProofHashes int
		wantLeafDatas   int
	}{
		{
			name: "proof hashes only",
			setBits: func(m *bip183.MsgGetUtreexoProof) {
				m.SetProofHashRequestBit()
			},
			wantProofHashes: len(full.ProofHashes),
		},
		{
			name: "leaf data only",
			setBits: func(m *bip183.MsgGetUtreexoProof) {
				m.SetLeafDataRequestBit()
			},
			wantLeafDatas: len(full.LeafDatas),
		},
		{
			name: "targets and proof hashes",
			setBits: func(m *bip183.MsgGetUtreexoProof) {
				m.SetTargetRequestBit()
				m.SetProofHashRequestBit()
			},
			wantTargets:     len(full.Targets),
			wantProofHashes: len(full.ProofHashes),
		},
	}

	for _, tc := range tests {
		req := &bip183.MsgGetUtreexoProof{BlockHash: targetBlock}
		tc.setBits(req)
		resp := request(tc.name, req)

		if len(resp.Targets) != tc.wantTargets ||
			len(resp.ProofHashes) != tc.wantProofHashes ||
			len(resp.LeafDatas) != tc.wantLeafDatas {
			t.Errorf("%s: got targets=%d proof_hashes=%d leaf_datas=%d, want %d/%d/%d",
				tc.name, len(resp.Targets), len(resp.ProofHashes), len(resp.LeafDatas),
				tc.wantTargets, tc.wantProofHashes, tc.wantLeafDatas)
		}
	}
}
