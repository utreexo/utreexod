// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package btcjson_test

import (
	"encoding/json"
	"testing"

	"github.com/utreexo/utreexod/btcjson"
)

// TestInvalidScriptPubKeyAddress checks malformed registered RPC parameters.
func TestInvalidScriptPubKeyAddress(t *testing.T) {
	for _, address := range []string{"{}", `{"address":null}`, `{"address":4}`} {
		t.Run(address, func(t *testing.T) {
			request := &btcjson.Request{
				Method: "importmulti",
				Params: []json.RawMessage{json.RawMessage(
					`[{"scriptPubKey":` + address + `}]`,
				)},
			}
			if _, err := btcjson.UnmarshalCmd(request); err == nil {
				t.Fatal("expected invalid scriptPubKey address error")
			}
		})
	}
}
