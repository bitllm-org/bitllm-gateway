package main

import (
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// bhNode is an Ethereum RPC with explicit block timestamps.
type bhNode struct {
	head uint64
	txs  map[uint64][]ethTx
	ts   map[uint64]uint64
	know bool
}

func (n *bhNode) balance(at uint64) *big.Int {
	v := new(big.Int)
	for blk := uint64(0); blk <= at; blk++ {
		for _, t := range n.txs[blk] {
			if strings.EqualFold(t.To, testPayTo) {
				v.Add(v, hexBig(t.Value))
			}
			if strings.EqualFold(t.From, testPayTo) {
				v.Sub(v, hexBig(t.Value))
				v.Sub(v, big.NewInt(testFee))
			}
		}
	}
	return v
}

func (n *bhNode) serve(w http.ResponseWriter, r *http.Request) {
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
		var h string
		json.Unmarshal(req.Params[1], &h)
		num, _ := hexU(h)
		res = "0x" + n.balance(num).Text(16)
	case "eth_getBlockByNumber":
		var h string
		json.Unmarshal(req.Params[0], &h)
		num, _ := hexU(h)
		if num <= n.head {
			res = map[string]any{"timestamp": fmt.Sprintf("0x%x", n.ts[num]), "transactions": append([]ethTx{}, n.txs[num]...)}
		}
	case "eth_getTransactionReceipt", "eth_getTransactionByHash":
		var h string
		json.Unmarshal(req.Params[0], &h)
		for _, txs := range n.txs {
			for _, t := range txs {
				if t.Hash == h && n.know {
					res = map[string]any{"status": "0x1", "blockNumber": t.BlockNumber, "to": t.To, "value": t.Value,
						"gasUsed": "0x5208", "effectiveGasPrice": "0x3b9aca00"}
				}
			}
		}
	}
	json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": res})
}

// An ETH payment sent by block time inside the grace period of its invoice is
// credited even when the second RPC only confirms it after that grace has
// passed: "a late payment still counts for 48 hours after the invoice expires
// (by block time)", and "a payment is matched by when it was sent, not when
// the watcher saw it (an outage must not make it late)".
func TestETHPendingKeepsBlockTime(t *testing.T) {
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	now := base
	main := &bhNode{head: 100, txs: map[uint64][]ethTx{}, ts: map[uint64]uint64{}, know: true}
	verify := &bhNode{head: 100, txs: main.txs, ts: main.ts}
	ms, vs := httptest.NewServer(http.HandlerFunc(main.serve)), httptest.NewServer(http.HandlerFunc(verify.serve))
	defer ms.Close()
	defer vs.Close()
	b := ethBilling(t, ms.URL)
	c := b.chains["ethereum"]
	c.VerifyRPC = vs.URL
	b.chains["ethereum"] = c
	b.now = func() time.Time { return now }
	b.SetETHPrice(2000, base)
	if err := b.scanETH(t.Context(), c); err != nil { // starts the cursor before the head
		t.Fatal(err)
	}
	inv, err := b.NewInvoice("k", "ethereum", 10, "ETH")
	if err != nil {
		t.Fatal(err)
	}
	payAt := base.Add(invoiceTTL + invoiceGrace - time.Hour) // 1 h before the grace ends, by block time
	main.txs[99] = []ethTx{{Hash: "0xpay", From: "0xbuyer", To: testPayTo,
		Value: fmt.Sprintf("0x%x", inv.Units*1_000_000_000), BlockNumber: "0x63"}}
	main.ts[99] = uint64(payAt.Unix())
	main.head, verify.head = 102, 102
	now = payAt.Add(30 * time.Minute)
	verify.know = false // the second RPC is behind when the payment is found
	if err := b.scanETH(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	pend := len(b.st.Pending)
	b.mu.Unlock()
	if pend != 1 {
		t.Fatalf("pending %d, want 1", pend)
	}
	verify.know = true // it catches up after the grace period has passed
	now = base.Add(invoiceTTL + invoiceGrace + time.Hour)
	if err := b.scanETH(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	want := inv.Units - int64(float64(inv.Units)*0.01+0.5)
	if b.st.ETH["k"] != want {
		t.Fatalf("ETH credited %d gwei, want %d: paid by block time at %s, inside the grace ending %s; paid_tx %q, unmatched %+v",
			b.st.ETH["k"], want, payAt.Format(time.RFC3339), base.Add(invoiceTTL+invoiceGrace).Format(time.RFC3339), inv.PaidTx, b.st.Unmatched)
	}
	if inv.PaidTx != "0xpay" {
		t.Fatalf("paid_tx %q, want 0xpay", inv.PaidTx)
	}
}
