package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

// A transaction to the pool that failed on chain moved no ETH: once both RPCs
// show it final it is no payment. As long as only one says so it waits, and a
// day later a person looks at it.
// So it does while the receipts are left over from a block that was replaced.
func TestFailedETHIsNoPayment(t *testing.T) {
	for _, c := range []struct{ both, replaced bool }{{true, false}, {false, false}, {true, true}} {
		both, block := c.both, "0xb99"
		if c.replaced {
			block = "0xc99"
		}
		base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
		now := base
		node := &bhFailNode{head: 100, ts: map[uint64]uint64{}, txs: map[uint64][]ethTx{}}
		final := uint64(0)
		serve := func(knows bool) *httptest.Server {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				var req struct {
					Method string
					Params []any
				}
				json.Unmarshal(raw, &req)
				var res any
				switch {
				case req.Method == "eth_getTransactionReceipt" && node.txs[99] != nil:
					if knows {
						res = map[string]any{"transactionHash": failTx(9), "status": "0x0", "blockHash": "0xb99", "blockNumber": "0x63",
							"gasUsed": "0x5208", "effectiveGasPrice": "0x3b9aca00"}
					}
				case req.Method == "eth_getBlockByNumber" && req.Params[0] == "finalized":
					res = map[string]any{"number": fmt.Sprintf("0x%x", final)}
				case req.Method == "eth_getBlockByNumber" && req.Params[0] == "0x63" && req.Params[1] == false:
					res = map[string]any{"number": "0x63", "hash": block, "timestamp": fmt.Sprintf("0x%x", node.ts[99])}
				default:
					rec := httptest.NewRecorder()
					r2 := httptest.NewRequest("POST", "/", nil)
					r2.Body = io.NopCloser(bytes.NewReader(raw))
					node.serve(rec, r2)
					w.Write(rec.Body.Bytes())
					return
				}
				json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": res})
			}))
			t.Cleanup(s.Close)
			return s
		}
		b, err := OpenBilling(filepath.Join(t.TempDir(), "billing.json"), testPayTo,
			[]ChainCfg{{Name: "ethereum", RPC: serve(true).URL, VerifyRPC: serve(both).URL, Token: "0xtoken", Symbol: "USDC", Confirmations: 2, EthUSDFeed: "0xfeed"}}, 1, 1, 1)
		if err != nil {
			t.Fatal(err)
		}
		testGas(b)
		eth := b.chains["ethereum"]
		b.now = func() time.Time { return now }
		b.SetETHPrice(2000, base)
		scan := func(after time.Duration) (held int64) {
			t.Helper()
			now = base.Add(after)
			if err := b.scanETH(t.Context(), eth); err != nil {
				t.Fatal(err)
			}
			b.mu.Lock()
			b.saveLocked()
			b.mu.Unlock()
			_, held, err := (&settleCfg{data: filepath.Dir(b.path)}).heldForBuyers()
			if err != nil {
				t.Fatal(err)
			}
			return held
		}
		scan(0)
		node.txs[99] = []ethTx{{Hash: failTx(9), From: "0xbuyer", To: testPayTo, Value: "0x11c37937e08000", BlockNumber: "0x63"}} // 0.005 ETH
		node.ts[99] = uint64(base.Add(time.Minute).Unix())
		node.head = 101
		if held := scan(2 * time.Minute); held != 5_000_000 {
			t.Errorf("%+v: not final yet, held %d", c, held)
		}
		node.head, final = 200, 150
		want := int64(5_000_000)
		if both && !c.replaced {
			want = 0
		}
		for _, at := range []time.Duration{20 * time.Minute, 25 * time.Hour, 26 * time.Hour} {
			if held := scan(at); held != want {
				t.Errorf("%+v: after %v held %d, want %d", c, at, held, want)
			}
		}
		if n := len(b.st.Unmatched); n != map[bool]int{true: 0, false: 1}[both && !c.replaced] {
			t.Errorf("%+v: %d unmatched", c, n)
		}
		if b.st.ETH["k"] != 0 {
			t.Error("credited")
		}
	}
}
