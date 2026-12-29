package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A node that does not know the answer to eth_call (result: null) must not be
// taken for a "no": the next RPC node in -stakers-rpc is asked, as it is for
// the transactions that link a wallet.
func TestSignedByNodeWithoutAnswer(t *testing.T) {
	r := newStakerRig(t, 11)
	safe := "0x" + strings.Repeat("ab", 20)
	r.s.list.Addresses[safe] = StakerEntry{Validators: 1, ETH: 32}
	unknown := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":null}`)
	}))
	defer unknown.Close()
	knows := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":"0x1626ba7e`+strings.Repeat("0", 56)+`"}`)
	}))
	defer knows.Close()
	r.s.RPC = unknown.URL + "," + knows.URL
	iss := r.get(safe)["issued"].(string)
	code, out := r.post(safe, iss, "0x"+strings.Repeat("cd", 130))
	if code != 201 {
		t.Errorf("the second node confirms the contract wallet's signature: got %d %v", code, out)
	}
}
