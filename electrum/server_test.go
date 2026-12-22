// Copyright (c) 2026 The utreexo developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package electrum

import (
	"bufio"
	"net"
	"testing"
	"time"
)

func TestHandleConnectionErrorResponse(t *testing.T) {
	tests := []struct {
		name    string
		request string
		want    string
	}{
		{
			name:    "request is not json",
			request: "hello",
			want:    `{"jsonrpc":"2.0","result":null,"error":{"code":-32700,"message":"Parse error"},"id":null}`,
		},
		{
			name:    "batch with an entry that is not a request",
			request: `[{"id":7,"method":"server.ping"},1]`,
			want:    `{"jsonrpc":"2.0","result":null,"error":{"code":-32700,"message":"Parse error"},"id":null}`,
		},
		{
			name:    "no params",
			request: `{"id":7,"method":"blockchain.scripthash.subscribe"}`,
			want:    `{"jsonrpc":"2.0","result":null,"error":{"code":-32602,"message":"Invalid parameters"},"id":7}`,
		},
		{
			name:    "fewer params than the method needs",
			request: `{"id":7,"method":"blockchain.block.headers","params":[0]}`,
			want:    `{"jsonrpc":"2.0","result":null,"error":{"code":-32602,"message":"Invalid parameters"},"id":7}`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := &ElectrumServer{
				quit:      make(chan int),
				writeChan: make(chan []connAndBytes),
			}
			defer close(s.quit)
			go s.writeToClient()

			client, server := net.Pipe()
			defer client.Close()
			go s.handleConnection(server)

			err := client.SetDeadline(time.Now().Add(10 * time.Second))
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.Write([]byte(test.request + "\n"))
			if err != nil {
				t.Fatal(err)
			}
			got, err := bufio.NewReader(client).ReadString(delim)
			if err != nil {
				t.Fatal(err)
			}
			if got != test.want+"\n" {
				t.Fatalf("got response %s, want %s", got, test.want)
			}
		})
	}
}
