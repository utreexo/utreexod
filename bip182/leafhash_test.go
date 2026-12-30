// Copyright (c) 2026 The utreexo developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package bip182

import (
	"bytes"
	"crypto/sha512"
	"encoding/hex"
	"io"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

func TestTaggedHash512_256(t *testing.T) {
	tests := []struct {
		tagStr string
		msg    string
	}{
		{tagStr: "UtreexoV1", msg: "hi"},
		{tagStr: "UtreexoV1", msg: "12354561654"},
		{tagStr: "hi", msg: "12354561654"},
	}

	for _, test := range tests {
		var serialized bytes.Buffer
		tag, found := precomputedUtreexoTags[test.tagStr]
		if !found {
			tag = sha512.Sum512([]byte(test.tagStr))
		}
		serialized.Write(tag[:])
		serialized.Write(tag[:])
		serialized.Write([]byte(test.msg))

		expect := sha512.Sum512_256(serialized.Bytes())

		got := TaggedHash512_256([]byte(test.tagStr), func(w io.Writer) { w.Write([]byte(test.msg)) })
		if !bytes.Equal(got[:], expect[:]) {
			t.Fatalf("expected %s, got %s", hex.EncodeToString(expect[:]), hex.EncodeToString(got[:]))
		}
	}
}

func TestLeafHasherZeroAllocs(t *testing.T) {
	ld := LeafData{
		BlockHash:  chainhash.Hash{1, 2, 3, 4},
		OutPoint:   wire.OutPoint{Hash: chainhash.Hash{5, 6, 7, 8}, Index: 2},
		Height:     123456,
		IsCoinBase: false,
		Amount:     50_000_000,
		PkScript:   []byte{0x00, 0x14, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20},
	}

	lh := NewLeafHasher()
	want := ld.LeafHash()
	got := lh.HashLeaf(&ld)
	if got != want {
		t.Fatalf("LeafHasher mismatch: got %x, want %x", got, want)
	}

	allocs := testing.AllocsPerRun(100, func() {
		_ = lh.HashLeaf(&ld)
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs/op from LeafHasher.HashLeaf, got %v", allocs)
	}
}
