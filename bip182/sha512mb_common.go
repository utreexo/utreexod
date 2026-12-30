// Copyright (c) 2026 The utreexo developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package bip182

import (
	"encoding/binary"
	"math/bits"
)

// SHA-512/256 initial vector (FIPS 180-4 section 5.3.6.2).
var sha512_256IV = [8]uint64{
	0x22312194fc2bf72c, 0x9f555fa3c84c64c2,
	0x2393b86b6f53b151, 0x963877195940eabd,
	0x96283ee2a88effe3, 0xbe5e1e2553863992,
	0x2b0199fc2c85b8aa, 0x0eb72ddc81c52ca2,
}

var sha512K = [80]uint64{
	0x428a2f98d728ae22, 0x7137449123ef65cd, 0xb5c0fbcfec4d3b2f, 0xe9b5dba58189dbbc,
	0x3956c25bf348b538, 0x59f111f1b605d019, 0x923f82a4af194f9b, 0xab1c5ed5da6d8118,
	0xd807aa98a3030242, 0x12835b0145706fbe, 0x243185be4ee4b28c, 0x550c7dc3d5ffb4e2,
	0x72be5d74f27b896f, 0x80deb1fe3b1696b1, 0x9bdc06a725c71235, 0xc19bf174cf692694,
	0xe49b69c19ef14ad2, 0xefbe4786384f25e3, 0x0fc19dc68b8cd5b5, 0x240ca1cc77ac9c65,
	0x2de92c6f592b0275, 0x4a7484aa6ea6e483, 0x5cb0a9dcbd41fbd4, 0x76f988da831153b5,
	0x983e5152ee66dfab, 0xa831c66d2db43210, 0xb00327c898fb213f, 0xbf597fc7beef0ee4,
	0xc6e00bf33da88fc2, 0xd5a79147930aa725, 0x06ca6351e003826f, 0x142929670a0e6e70,
	0x27b70a8546d22ffc, 0x2e1b21385c26c926, 0x4d2c6dfc5ac42aed, 0x53380d139d95b3df,
	0x650a73548baf63de, 0x766a0abb3c77b2a8, 0x81c2c92e47edaee6, 0x92722c851482353b,
	0xa2bfe8a14cf10364, 0xa81a664bbc423001, 0xc24b8b70d0f89791, 0xc76c51a30654be30,
	0xd192e819d6ef5218, 0xd69906245565a910, 0xf40e35855771202a, 0x106aa07032bbd1b8,
	0x19a4c116b8d2d0c8, 0x1e376c085141ab53, 0x2748774cdf8eeb99, 0x34b0bcb5e19b48a8,
	0x391c0cb3c5c95a63, 0x4ed8aa4ae3418acb, 0x5b9cca4f7763e373, 0x682e6ff3d6b2b8a3,
	0x748f82ee5defb2fc, 0x78a5636f43172f60, 0x84c87814a1f0ab72, 0x8cc702081a6439ec,
	0x90befffa23631e28, 0xa4506cebde82bde9, 0xbef9a3f7b2c67915, 0xc67178f2e372532b,
	0xca273eceea26619c, 0xd186b8c721c0c207, 0xeada7dd6cde0eb1e, 0xf57d4f7fee6ed178,
	0x06f067aa72176fba, 0x0a637dc5a2c898a6, 0x113f9804bef90dae, 0x1b710b35131c471b,
	0x28db77f523047d84, 0x32caab7b40c72493, 0x3c9ebe0a15c9bebc, 0x431d67c49c100d4c,
	0x4cc5d4becb3e42b6, 0x597f299cfc657e2a, 0x5fcb6fab3ad6faec, 0x6c44198c4a475817,
}

// utreexoTagV1Midstate is the SHA-512/256 state immediately after absorbing the
// constant 128-byte UTREEXO_TAG_V1_APPEND prefix block. Starting every leaf
// hash from this precomputed midstate cuts SHA-512 block compressions in half!
var (
	utreexoTagV1Midstate  [8]uint64
	utreexoTagV1Midstate8 [8][8]uint64
	utreexoTagV1Midstate4 [8][4]uint64
)

func init() {
	utreexoTagV1Midstate = sha512_256IV
	sha512Block1Pure(&utreexoTagV1Midstate, &UTREEXO_TAG_V1_APPEND)
	for h := 0; h < 8; h++ {
		v := utreexoTagV1Midstate[h]
		for lane := 0; lane < 8; lane++ {
			utreexoTagV1Midstate8[h][lane] = v
		}
		for lane := 0; lane < 4; lane++ {
			utreexoTagV1Midstate4[h][lane] = v
		}
	}
}

func sha512Block1Pure(state *[8]uint64, block *[128]byte) {
	var w [80]uint64
	for i := 0; i < 16; i++ {
		w[i] = binary.BigEndian.Uint64(block[i*8 : i*8+8])
	}
	for i := 16; i < 80; i++ {
		v1 := w[i-15]
		s0 := bits.RotateLeft64(v1, -1) ^ bits.RotateLeft64(v1, -8) ^ (v1 >> 7)
		v2 := w[i-2]
		s1 := bits.RotateLeft64(v2, -19) ^ bits.RotateLeft64(v2, -61) ^ (v2 >> 6)
		w[i] = w[i-16] + s0 + w[i-7] + s1
	}

	a, b, c, d, e, f, g, h := state[0], state[1], state[2], state[3], state[4], state[5], state[6], state[7]
	for i := 0; i < 80; i++ {
		S1 := bits.RotateLeft64(e, -14) ^ bits.RotateLeft64(e, -18) ^ bits.RotateLeft64(e, -41)
		ch := (e & f) ^ ((^e) & g)
		t1 := h + S1 + ch + sha512K[i] + w[i]
		S0 := bits.RotateLeft64(a, -28) ^ bits.RotateLeft64(a, -34) ^ bits.RotateLeft64(a, -39)
		maj := (a & b) ^ (a & c) ^ (b & c)
		t2 := S0 + maj

		h = g
		g = f
		f = e
		e = d + t1
		d = c
		c = b
		b = a
		a = t1 + t2
	}

	state[0] += a
	state[1] += b
	state[2] += c
	state[3] += d
	state[4] += e
	state[5] += f
	state[6] += g
	state[7] += h
}

// packLeafHeaderWords packs the fixed 80-byte leaf payload header (BlockHash,
// OutPoint, HeaderCode, Amount) directly into big-endian SHA-512 words w0..w9.
func packLeafHeaderWords(l *LeafData) (w0, w1, w2, w3, w4, w5, w6, w7, w8, w9 uint64) {
	w0 = binary.BigEndian.Uint64(l.BlockHash[0:8])
	w1 = binary.BigEndian.Uint64(l.BlockHash[8:16])
	w2 = binary.BigEndian.Uint64(l.BlockHash[16:24])
	w3 = binary.BigEndian.Uint64(l.BlockHash[24:32])
	w4 = binary.BigEndian.Uint64(l.OutPoint.Hash[0:8])
	w5 = binary.BigEndian.Uint64(l.OutPoint.Hash[8:16])
	w6 = binary.BigEndian.Uint64(l.OutPoint.Hash[16:24])
	w7 = binary.BigEndian.Uint64(l.OutPoint.Hash[24:32])
	hcb := uint32(l.Height << 1)
	if l.IsCoinBase {
		hcb |= 1
	}
	w8 = (uint64(bits.ReverseBytes32(l.OutPoint.Index)) << 32) | uint64(bits.ReverseBytes32(hcb))
	w9 = bits.ReverseBytes64(uint64(l.Amount))
	return
}

// Max PkScript sizes fitting cleanly in 1 or 2 SHA-512 blocks after the
// 128-byte UTREEXO_TAG_V1_APPEND midstate block (single-byte varint < 0xfd):
//   - 1 block:  80 + 1 + pkLen + 1(0x80) + 16(len) <= 128 => pkLen <= 30 (P2WPKH, P2SH, P2PKH)
//   - 2 blocks: 80 + 1 + pkLen + 1(0x80) + 16(len) <= 256 => pkLen <= 158 (P2TR, P2WSH, P2PK, multisig)
const (
	leaf1BlockMaxPkScript = 30
	leaf2BlockMaxPkScript = 158
)

// HashLeaves hashes every leaf in leaves into dst (which must have len >= len(leaves)),
// batching 1-block and 2-block leaves into multi-buffer SIMD SHA-512/256 starting
// from the precomputed UTREEXO_TAG_V1_APPEND midstate with zero heap allocations.
func (lh *LeafHasher) HashLeaves(leaves []LeafData, dst [][32]byte) {
	n := len(leaves)
	if n == 0 {
		return
	}
	if n == 1 {
		dst[0] = lh.HashLeaf(&leaves[0])
		return
	}
	hashLeavesDispatch(lh, leaves, dst)
}

func hashLeavesScalar(lh *LeafHasher, leaves []LeafData, dst [][32]byte) {
	for i := range leaves {
		dst[i] = lh.HashLeaf(&leaves[i])
	}
}
