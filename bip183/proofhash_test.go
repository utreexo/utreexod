// Copyright (c) 2026 The utreexo developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package bip183

import (
	"bytes"
	"math"
	"reflect"
	"testing"

	"github.com/utreexo/utreexo"
	"github.com/utreexo/utreexod/bip182"
)

func TestProofHashesSerializeZeroAllocs(t *testing.T) {
	hashes := make([]utreexo.Hash, 64)
	for i := range hashes {
		hashes[i][0] = byte(i)
		hashes[i][31] = byte(i ^ 0xff)
	}
	var buf bytes.Buffer
	buf.Grow(len(hashes)*32 + 16)

	allocs := testing.AllocsPerRun(100, func() {
		buf.Reset()
		if err := ProofHashesSerialize(&buf, hashes); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs/op from ProofHashesSerialize, got %v", allocs)
	}

	roundTrip, err := ProofHashesDeserialize(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(hashes, roundTrip) {
		t.Fatalf("ProofHashesSerialize round-trip mismatch")
	}
}

func TestPackedHashes(t *testing.T) {
	tests := []struct {
		uints []uint64
	}{
		{uints: []uint64{0, 1, 2, 3}},
		{uints: []uint64{0, 1, 2, 3, 4}},
		{uints: []uint64{0, 1, 2, 3, 4, 5}},
		{uints: []uint64{0, 1, 2, 3, 4, 5, 6}},
		{uints: []uint64{0, 1, 2, 3, 4, 5, 6, 7}},
		{uints: []uint64{11, 22, 33, 44, 55}},
	}

	for _, test := range tests {
		hashes := Uint64sToPackedHashes(test.uints)
		got := PackedHashesToUint64(hashes)

		if !reflect.DeepEqual(test.uints, got) {
			t.Fatalf("expected %v but got %v", test.uints, got)
		}
	}
}

func TestAppendEncodersBitForBitParity(t *testing.T) {
	// 1. AppendProofTargets across empty and every varint boundary.
	targetCases := [][]uint64{
		nil,
		{0},
		{0, 1, 0xfc, 0xfd, 0xfe, 0xffff, 0x10000, 0xffffffff, 0x100000000, math.MaxUint64},
	}
	for i, targets := range targetCases {
		var want bytes.Buffer
		if err := ProofTargetsSerialize(&want, targets); err != nil {
			t.Fatalf("case %d ProofTargetsSerialize: %v", i, err)
		}
		got := AppendProofTargets(nil, targets)
		if !bytes.Equal(want.Bytes(), got) {
			t.Fatalf("case %d AppendProofTargets mismatch: want %x, got %x", i, want.Bytes(), got)
		}
	}

	// 2. AppendProofHashes across empty and non-empty.
	hashCases := [][]utreexo.Hash{
		nil,
		{{0x01, 0x02}, {0xff, 0xfe, 0xfd}},
	}
	for i, hashes := range hashCases {
		var want bytes.Buffer
		if err := ProofHashesSerialize(&want, hashes); err != nil {
			t.Fatalf("case %d ProofHashesSerialize: %v", i, err)
		}
		got := AppendProofHashes(nil, hashes)
		if !bytes.Equal(want.Bytes(), got) {
			t.Fatalf("case %d AppendProofHashes mismatch: want %x, got %x", i, want.Bytes(), got)
		}
	}

	// 3. AppendUtxoData across empty, all 5 PkTypes, unconfirmed, coinbase, large script, and error.
	longScript := bytes.Repeat([]byte{0xab}, 300) // triggers 0xfd varint length
	lds := []bip182.LeafData{
		{Height: 1, IsCoinBase: true, Amount: 50_0000_0000, ReconstructablePkType: bip182.OtherTy, PkScript: []byte{0x51}},
		{Height: 100, IsCoinBase: false, Amount: 12345, ReconstructablePkType: bip182.PubKeyHashTy},
		{Height: 200, IsCoinBase: false, Amount: 67890, ReconstructablePkType: bip182.WitnessV0PubKeyHashTy},
		{Height: 300, IsCoinBase: false, Amount: 11111, ReconstructablePkType: bip182.ScriptHashTy},
		{Height: 400, IsCoinBase: false, Amount: 22222, ReconstructablePkType: bip182.WitnessV0ScriptHashTy},
		{Height: 500, IsCoinBase: false, Amount: 33333, ReconstructablePkType: bip182.OtherTy, PkScript: longScript},
		{Height: 600, IsCoinBase: false, Amount: 0, ReconstructablePkType: bip182.OtherTy, PkScript: nil},
		{Height: -1, IsCoinBase: false, Amount: 999, ReconstructablePkType: bip182.OtherTy, PkScript: []byte{0x00}},
	}
	for _, tc := range [][]bip182.LeafData{nil, lds} {
		var want bytes.Buffer
		if err := SerializeUtxoData(&want, tc); err != nil {
			t.Fatalf("SerializeUtxoData: %v", err)
		}
		got, err := AppendUtxoData(nil, tc)
		if err != nil {
			t.Fatalf("AppendUtxoData: %v", err)
		}
		if !bytes.Equal(want.Bytes(), got) {
			t.Fatalf("AppendUtxoData mismatch: want %x, got %x", want.Bytes(), got)
		}
	}

	// MaxScriptSize error parity.
	oversize := []bip182.LeafData{{
		Height:                10,
		ReconstructablePkType: bip182.OtherTy,
		PkScript:              make([]byte, bip182.MaxScriptSize+1),
	}}
	if _, err := AppendUtxoData(nil, oversize); err == nil {
		t.Fatal("expected error for oversized pkScript")
	}

	// Zero allocs verification with pre-sized buffers.
	buf := make([]byte, 0, 4096)
	targets := targetCases[2]
	if allocs := testing.AllocsPerRun(50, func() {
		buf = AppendProofTargets(buf[:0], targets)
	}); allocs != 0 {
		t.Fatalf("AppendProofTargets allocs = %v, want 0", allocs)
	}
	hashes := hashCases[1]
	if allocs := testing.AllocsPerRun(50, func() {
		buf = AppendProofHashes(buf[:0], hashes)
	}); allocs != 0 {
		t.Fatalf("AppendProofHashes allocs = %v, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(50, func() {
		var err error
		buf, err = AppendUtxoData(buf[:0], lds)
		if err != nil {
			t.Fatal(err)
		}
	}); allocs != 0 {
		t.Fatalf("AppendUtxoData allocs = %v, want 0", allocs)
	}
}
