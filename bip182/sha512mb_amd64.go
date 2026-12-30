// Copyright (c) 2026 The utreexo developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

//go:build amd64

package bip182

import "encoding/binary"

//go:noescape
func hasCPUFeatures() (hasAVX2 bool, hasAVX512 bool)

//go:noescape
func sha512Block8AVX512(state *[8][8]uint64, msg *[16][8]uint64)

//go:noescape
func sha512Block4AVX2(state *[8][4]uint64, msg *[16][4]uint64)

var (
	cpuHasAVX2   bool
	cpuHasAVX512 bool
)

func init() {
	cpuHasAVX2, cpuHasAVX512 = hasCPUFeatures()
}

func hashLeavesDispatch(lh *LeafHasher, leaves []LeafData, dst [][32]byte) {
	if cpuHasAVX512 {
		hashLeavesAVX512(lh, leaves, dst)
		return
	}
	if cpuHasAVX2 {
		hashLeavesAVX2(lh, leaves, dst)
		return
	}
	hashLeavesScalar(lh, leaves, dst)
}

func hashLeavesAVX512(lh *LeafHasher, leaves []LeafData, dst [][32]byte) {
	var q1 [8]int
	var q2 [8]int
	n1, n2 := 0, 0

	var state [8][8]uint64
	var msg1 [16][8]uint64
	var msg2 [16][8]uint64

	flush1 := func(cnt int) {
		if cnt == 1 {
			idx := q1[0]
			dst[idx] = lh.HashLeaf(&leaves[idx])
			return
		}
		for lane := 0; lane < cnt; lane++ {
			l := &leaves[q1[lane]]
			w0, w1, w2, w3, w4, w5, w6, w7, w8, w9 := packLeafHeaderWords(l)
			msg1[0][lane] = w0
			msg1[1][lane] = w1
			msg1[2][lane] = w2
			msg1[3][lane] = w3
			msg1[4][lane] = w4
			msg1[5][lane] = w5
			msg1[6][lane] = w6
			msg1[7][lane] = w7
			msg1[8][lane] = w8
			msg1[9][lane] = w9

			var tail [40]byte // bytes 80..119 (words 10..14)
			pkLen := len(l.PkScript)
			tail[0] = byte(pkLen)
			copy(tail[1:], l.PkScript)
			tail[1+pkLen] = 0x80
			msg1[10][lane] = binary.BigEndian.Uint64(tail[0:8])
			msg1[11][lane] = binary.BigEndian.Uint64(tail[8:16])
			msg1[12][lane] = binary.BigEndian.Uint64(tail[16:24])
			msg1[13][lane] = binary.BigEndian.Uint64(tail[24:32])
			msg1[14][lane] = binary.BigEndian.Uint64(tail[32:40])
			msg1[15][lane] = uint64(128+81+pkLen) * 8
		}
		state = utreexoTagV1Midstate8
		sha512Block8AVX512(&state, &msg1)
		for lane := 0; lane < cnt; lane++ {
			out := &dst[q1[lane]]
			binary.BigEndian.PutUint64(out[0:8], state[0][lane])
			binary.BigEndian.PutUint64(out[8:16], state[1][lane])
			binary.BigEndian.PutUint64(out[16:24], state[2][lane])
			binary.BigEndian.PutUint64(out[24:32], state[3][lane])
		}
	}

	flush2 := func(cnt int) {
		if cnt == 1 {
			idx := q2[0]
			dst[idx] = lh.HashLeaf(&leaves[idx])
			return
		}
		for lane := 0; lane < cnt; lane++ {
			l := &leaves[q2[lane]]
			w0, w1, w2, w3, w4, w5, w6, w7, w8, w9 := packLeafHeaderWords(l)
			msg1[0][lane] = w0
			msg1[1][lane] = w1
			msg1[2][lane] = w2
			msg1[3][lane] = w3
			msg1[4][lane] = w4
			msg1[5][lane] = w5
			msg1[6][lane] = w6
			msg1[7][lane] = w7
			msg1[8][lane] = w8
			msg1[9][lane] = w9

			var tail [168]byte // bytes 80..247 (block1 words 10..15 + block2 words 0..14)
			pkLen := len(l.PkScript)
			tail[0] = byte(pkLen)
			copy(tail[1:], l.PkScript)
			tail[1+pkLen] = 0x80

			msg1[10][lane] = binary.BigEndian.Uint64(tail[0:8])
			msg1[11][lane] = binary.BigEndian.Uint64(tail[8:16])
			msg1[12][lane] = binary.BigEndian.Uint64(tail[16:24])
			msg1[13][lane] = binary.BigEndian.Uint64(tail[24:32])
			msg1[14][lane] = binary.BigEndian.Uint64(tail[32:40])
			msg1[15][lane] = binary.BigEndian.Uint64(tail[40:48])

			for w := 0; w < 15; w++ {
				off := 48 + w*8
				msg2[w][lane] = binary.BigEndian.Uint64(tail[off : off+8])
			}
			msg2[15][lane] = uint64(128+81+pkLen) * 8
		}
		state = utreexoTagV1Midstate8
		sha512Block8AVX512(&state, &msg1)
		sha512Block8AVX512(&state, &msg2)
		for lane := 0; lane < cnt; lane++ {
			out := &dst[q2[lane]]
			binary.BigEndian.PutUint64(out[0:8], state[0][lane])
			binary.BigEndian.PutUint64(out[8:16], state[1][lane])
			binary.BigEndian.PutUint64(out[16:24], state[2][lane])
			binary.BigEndian.PutUint64(out[24:32], state[3][lane])
		}
	}

	for i := range leaves {
		pkLen := len(leaves[i].PkScript)
		if pkLen <= leaf1BlockMaxPkScript {
			q1[n1] = i
			n1++
			if n1 == 8 {
				flush1(8)
				n1 = 0
			}
		} else if pkLen <= leaf2BlockMaxPkScript {
			q2[n2] = i
			n2++
			if n2 == 8 {
				flush2(8)
				n2 = 0
			}
		} else {
			dst[i] = lh.HashLeaf(&leaves[i])
		}
	}
	if n1 > 0 {
		flush1(n1)
	}
	if n2 > 0 {
		flush2(n2)
	}
}

func hashLeavesAVX2(lh *LeafHasher, leaves []LeafData, dst [][32]byte) {
	var q1 [4]int
	var q2 [4]int
	n1, n2 := 0, 0

	var state [8][4]uint64
	var msg1 [16][4]uint64
	var msg2 [16][4]uint64

	flush1 := func(cnt int) {
		if cnt == 1 {
			idx := q1[0]
			dst[idx] = lh.HashLeaf(&leaves[idx])
			return
		}
		for lane := 0; lane < cnt; lane++ {
			l := &leaves[q1[lane]]
			w0, w1, w2, w3, w4, w5, w6, w7, w8, w9 := packLeafHeaderWords(l)
			msg1[0][lane] = w0
			msg1[1][lane] = w1
			msg1[2][lane] = w2
			msg1[3][lane] = w3
			msg1[4][lane] = w4
			msg1[5][lane] = w5
			msg1[6][lane] = w6
			msg1[7][lane] = w7
			msg1[8][lane] = w8
			msg1[9][lane] = w9

			var tail [40]byte
			pkLen := len(l.PkScript)
			tail[0] = byte(pkLen)
			copy(tail[1:], l.PkScript)
			tail[1+pkLen] = 0x80
			msg1[10][lane] = binary.BigEndian.Uint64(tail[0:8])
			msg1[11][lane] = binary.BigEndian.Uint64(tail[8:16])
			msg1[12][lane] = binary.BigEndian.Uint64(tail[16:24])
			msg1[13][lane] = binary.BigEndian.Uint64(tail[24:32])
			msg1[14][lane] = binary.BigEndian.Uint64(tail[32:40])
			msg1[15][lane] = uint64(128+81+pkLen) * 8
		}
		state = utreexoTagV1Midstate4
		sha512Block4AVX2(&state, &msg1)
		for lane := 0; lane < cnt; lane++ {
			out := &dst[q1[lane]]
			binary.BigEndian.PutUint64(out[0:8], state[0][lane])
			binary.BigEndian.PutUint64(out[8:16], state[1][lane])
			binary.BigEndian.PutUint64(out[16:24], state[2][lane])
			binary.BigEndian.PutUint64(out[24:32], state[3][lane])
		}
	}

	flush2 := func(cnt int) {
		if cnt == 1 {
			idx := q2[0]
			dst[idx] = lh.HashLeaf(&leaves[idx])
			return
		}
		for lane := 0; lane < cnt; lane++ {
			l := &leaves[q2[lane]]
			w0, w1, w2, w3, w4, w5, w6, w7, w8, w9 := packLeafHeaderWords(l)
			msg1[0][lane] = w0
			msg1[1][lane] = w1
			msg1[2][lane] = w2
			msg1[3][lane] = w3
			msg1[4][lane] = w4
			msg1[5][lane] = w5
			msg1[6][lane] = w6
			msg1[7][lane] = w7
			msg1[8][lane] = w8
			msg1[9][lane] = w9

			var tail [168]byte
			pkLen := len(l.PkScript)
			tail[0] = byte(pkLen)
			copy(tail[1:], l.PkScript)
			tail[1+pkLen] = 0x80

			msg1[10][lane] = binary.BigEndian.Uint64(tail[0:8])
			msg1[11][lane] = binary.BigEndian.Uint64(tail[8:16])
			msg1[12][lane] = binary.BigEndian.Uint64(tail[16:24])
			msg1[13][lane] = binary.BigEndian.Uint64(tail[24:32])
			msg1[14][lane] = binary.BigEndian.Uint64(tail[32:40])
			msg1[15][lane] = binary.BigEndian.Uint64(tail[40:48])

			for w := 0; w < 15; w++ {
				off := 48 + w*8
				msg2[w][lane] = binary.BigEndian.Uint64(tail[off : off+8])
			}
			msg2[15][lane] = uint64(128+81+pkLen) * 8
		}
		state = utreexoTagV1Midstate4
		sha512Block4AVX2(&state, &msg1)
		sha512Block4AVX2(&state, &msg2)
		for lane := 0; lane < cnt; lane++ {
			out := &dst[q2[lane]]
			binary.BigEndian.PutUint64(out[0:8], state[0][lane])
			binary.BigEndian.PutUint64(out[8:16], state[1][lane])
			binary.BigEndian.PutUint64(out[16:24], state[2][lane])
			binary.BigEndian.PutUint64(out[24:32], state[3][lane])
		}
	}

	for i := range leaves {
		pkLen := len(leaves[i].PkScript)
		if pkLen <= leaf1BlockMaxPkScript {
			q1[n1] = i
			n1++
			if n1 == 4 {
				flush1(4)
				n1 = 0
			}
		} else if pkLen <= leaf2BlockMaxPkScript {
			q2[n2] = i
			n2++
			if n2 == 4 {
				flush2(4)
				n2 = 0
			}
		} else {
			dst[i] = lh.HashLeaf(&leaves[i])
		}
	}
	if n1 > 0 {
		flush1(n1)
	}
	if n2 > 0 {
		flush2(n2)
	}
}
