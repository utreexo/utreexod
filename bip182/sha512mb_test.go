// Copyright (c) 2026 The utreexo developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

//go:build amd64

package bip182

import (
	"math/rand"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

func makeRandomLeaf(rng *rand.Rand, pkLen int, coinbase bool) LeafData {
	var bh, th chainhash.Hash
	rng.Read(bh[:])
	rng.Read(th[:])
	pk := make([]byte, pkLen)
	rng.Read(pk)
	return LeafData{
		BlockHash:  bh,
		OutPoint:   wire.OutPoint{Hash: th, Index: rng.Uint32()},
		Height:     rng.Int31n(1_000_000),
		IsCoinBase: coinbase,
		Amount:     rng.Int63(),
		PkScript:   pk,
	}
}

func TestLeafHasherSIMDParityAndZeroAllocs(t *testing.T) {
	avx2, avx512 := hasCPUFeatures()
	t.Logf("bip182 SIMD support: AVX2=%v AVX512=%v", avx2, avx512)

	rng := rand.New(rand.NewSource(12345))

	// Cover every script length boundary: empty, P2WPKH(22), P2SH(23), P2PKH(25),
	// 1-block boundary (29, 30, 31, 32), P2TR/P2WSH(34), P2PK(65), multisig(105),
	// 2-block boundary (157, 158, 159), varint boundary (252, 253), oversized(500).
	pkLens := []int{0, 1, 20, 22, 23, 25, 29, 30, 31, 32, 34, 65, 105, 157, 158, 159, 252, 253, 500}
	leaves := make([]LeafData, 0, len(pkLens)*4)
	for _, pkLen := range pkLens {
		for rep := 0; rep < 4; rep++ {
			leaves = append(leaves, makeRandomLeaf(rng, pkLen, rep%2 == 1))
		}
	}

	lh := NewLeafHasher()
	want := make([][32]byte, len(leaves))
	for i := range leaves {
		want[i] = leaves[i].LeafHash()
	}

	// Test every prefix size 0..len(leaves) across Scalar, AVX2, AVX-512, and Dispatch.
	checkBackend := func(name string, fn func(*LeafHasher, []LeafData, [][32]byte)) {
		t.Helper()
		for _, n := range []int{0, 1, 2, 3, 4, 5, 7, 8, 9, 15, 16, 17, 33, len(leaves)} {
			got := make([][32]byte, n)
			fn(lh, leaves[:n], got)
			for i := 0; i < n; i++ {
				if got[i] != want[i] {
					t.Fatalf("%s n=%d idx=%d (pkLen=%d coinbase=%v) mismatch:\n got  %x\n want %x",
						name, n, i, len(leaves[i].PkScript), leaves[i].IsCoinBase, got[i], want[i])
				}
			}
		}
	}

	checkBackend("Scalar", hashLeavesScalar)
	if avx2 {
		checkBackend("AVX2", hashLeavesAVX2)
	}
	if avx512 {
		checkBackend("AVX512", hashLeavesAVX512)
	}
	checkBackend("Dispatch", func(lh *LeafHasher, ls []LeafData, dst [][32]byte) {
		lh.HashLeaves(ls, dst)
	})

	// Verify 0 heap allocs/op on mixed 1-block + 2-block batch!
	mixed := make([]LeafData, 32)
	for i := 0; i < 16; i++ {
		mixed[i] = makeRandomLeaf(rng, 22, false) // P2WPKH (1-block)
	}
	for i := 16; i < 32; i++ {
		mixed[i] = makeRandomLeaf(rng, 34, false) // P2TR (2-block)
	}
	dst := make([][32]byte, len(mixed))
	allocs := testing.AllocsPerRun(50, func() {
		lh.HashLeaves(mixed, dst)
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs/op from HashLeaves, got %v", allocs)
	}
}

func BenchmarkHashLeaves64(b *testing.B) {
	rng := rand.New(rand.NewSource(77))
	leaves1 := make([]LeafData, 64)
	leaves2 := make([]LeafData, 64)
	for i := 0; i < 64; i++ {
		leaves1[i] = makeRandomLeaf(rng, 22, false)
		leaves2[i] = makeRandomLeaf(rng, 34, false)
	}
	lh := NewLeafHasher()
	dst := make([][32]byte, 64)

	b.Run("P2WPKH_Scalar", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			hashLeavesScalar(lh, leaves1, dst)
		}
	})
	if cpuHasAVX2 {
		b.Run("P2WPKH_AVX2", func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				hashLeavesAVX2(lh, leaves1, dst)
			}
		})
	}
	if cpuHasAVX512 {
		b.Run("P2WPKH_AVX512", func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				hashLeavesAVX512(lh, leaves1, dst)
			}
		})
	}
	b.Run("P2TR_Scalar", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			hashLeavesScalar(lh, leaves2, dst)
		}
	})
	if cpuHasAVX512 {
		b.Run("P2TR_AVX512", func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				hashLeavesAVX512(lh, leaves2, dst)
			}
		})
	}
}
