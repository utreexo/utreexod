// Copyright (c) 2026 The utreexo developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

//go:build !amd64

package bip182

func hashLeavesDispatch(lh *LeafHasher, leaves []LeafData, dst [][32]byte) {
	hashLeavesScalar(lh, leaves, dst)
}
