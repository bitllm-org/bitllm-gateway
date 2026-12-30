package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// bhFailNode is an honest Ethereum RPC: block 99 holds a transaction to the
// pool that FAILED on chain (receipt status 0x0), so its value never moved
// and the pool's balance did not change.
type bhFailNode struct {
	head uint64
	ts   map[uint64]uint64
	txs  map[uint64][]ethTx
}

func (n *bhFailNode) serve(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Method string            `json:"method"`
		Params []json.RawMessage `json:"params"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	var res any
	switch req.Method {
	case "eth_blockNumber":
		res = fmt.Sprintf("0x%x", n.head)
	case "eth_getBalance":
		res = "0x0" // the failed transfer moved nothing
	case "eth_getBlockByNumber":
		var h string
		json.Unmarshal(req.Params[0], &h)
		num, _ := hexU(h)
		if num <= n.head {
			res = map[string]any{"timestamp": fmt.Sprintf("0x%x", n.ts[num]), "transactions": append([]ethTx{}, n.txs[num]...)}
		}
	case "eth_getTransactionReceipt":
		var h string
		json.Unmarshal(req.Params[0], &h)
		for _, txs := range n.txs {
			for _, t := range txs {
				if t.Hash == h {
					res = map[string]any{"status": "0x0", "blockNumber": t.BlockNumber, "to": t.To, "value": t.Value,
						"gasUsed": "0x5208", "effectiveGasPrice": "0x3b9aca00"}
				}
			}
		}
	}
	json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": res})
}

// A failed transaction to the pool (receipt status 0x0) is not a payment: no
// ETH moved. ethConfirmed must not credit it.
func TestFailedTxNotCredited(t *testing.T) {
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	now := base
	node := &bhFailNode{head: 100, ts: map[uint64]uint64{}, txs: map[uint64][]ethTx{}}
	ms := httptest.NewServer(http.HandlerFunc(node.serve))
	defer ms.Close()
	b := ethBilling(t, ms.URL)
	c := b.chains["ethereum"]
	b.now = func() time.Time { return now }
	b.SetETHPrice(2000, base)
	if err := b.scanETH(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	inv, err := b.NewInvoice("k", "ethereum", 10, "ETH")
	if err != nil {
		t.Fatal(err)
	}
	node.txs[99] = []ethTx{{Hash: "0xpay", From: "0xbuyer", To: testPayTo,
		Value: fmt.Sprintf("0x%x", inv.Units*1_000_000_000), BlockNumber: "0x63"}}
	node.ts[99] = uint64(base.Add(time.Minute).Unix())
	node.head = 101 // safe = 99
	now = base.Add(2 * time.Minute)
	if err := b.scanETH(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if inv.PaidTx != "" || b.st.ETH["k"] != 0 {
		t.Fatalf("a failed transaction (receipt status 0x0, pool balance unchanged) paid invoice %s: eth credited %d gwei, paid_tx %q",
			inv.ID, b.st.ETH["k"], inv.PaidTx)
	}
}
