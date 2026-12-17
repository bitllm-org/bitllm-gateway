package main

import (
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func ethBilling(t *testing.T, rpc string) *Billing {
	b, err := OpenBilling(filepath.Join(t.TempDir(), "b.json"), testPayTo,
		[]ChainCfg{{Name: "ethereum", RPC: rpc, Token: "0xtoken", Symbol: "USDC", Confirmations: 2, EthUSDFeed: "0xfeed"}}, 1, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	b.TopupFee = 0.01
	testGas(b)
	return b
}

func TestETHChargeSplit(t *testing.T) {
	b := ethBilling(t, "http://127.0.0.1:9")
	b.st.Balances["k"], b.st.ETH["k"] = 1_000_000, 1_000_000 // $1 + 0.001 ETH ($2)
	if v := b.Balance("k"); v != 3_000_000 {
		t.Fatalf("value %d", v)
	}
	if g, m := b.Charge("k", 2_000_000); g != 500_000 || m != 1_000_000 || b.st.Balances["k"] != 0 || b.st.ETH["k"] != 500_000 {
		t.Fatalf("USDC first, then ETH: %d %d, left %d %d", g, m, b.st.Balances["k"], b.st.ETH["k"])
	}
	if g, m := b.Charge("k", 2_000_000); g != 500_000 || m != 1_000_000 || b.st.Balances["k"] != -1_000_000 || b.st.ETH["k"] != 0 {
		t.Fatalf("past the ETH: %d %d, left %d %d", g, m, b.st.Balances["k"], b.st.ETH["k"])
	}
	b.st.Balances["k"], b.st.ETH["k"] = 0, 1_000_000
	b.SetETHPrice(2000, time.Now().Add(-4*time.Hour)) // stale: ETH buys nothing
	if v := b.Balance("k"); v != 0 {
		t.Fatalf("stale price counted: %d", v)
	}
	if g, _ := b.Charge("k", 100); g != 0 || b.st.ETH["k"] != 1_000_000 {
		t.Fatal("charged ETH at a stale price")
	}
	if _, err := b.NewInvoice("k", "ethereum", 5, "eth"); err == nil {
		t.Fatal("invoiced ETH at a stale price")
	}
}

func TestETHInvoiceAndRefund(t *testing.T) {
	b := ethBilling(t, "http://127.0.0.1:9")
	inv, err := b.NewInvoice("k", "ethereum", 10, "ETH")
	if err != nil {
		t.Fatal(err)
	}
	if inv.Currency != curETH || inv.Units <= 5_000_000 || inv.Units > 5_100_000 || inv.Units%10 != 0 {
		t.Fatalf("$10 at $2000 is about 0.005 ETH in steps of 10 gwei: %d", inv.Units)
	}
	if _, err := b.NewInvoice("k", "ethereum", 10, "DOGE"); err == nil {
		t.Fatal("took an unknown currency")
	}
	v := b.invoiceView(*inv)
	if v["currency"] != "ETH" || !strings.HasPrefix(v["amount"].(string), "0.0050") || len(v["amount"].(string)) != 10 {
		t.Fatalf("view %v", v)
	}
	b.mu.Lock()
	b.creditLocked("ethereum", "", "0xusdc", "0xa", inv.Units, time.Now()) // same number in USDC: not this invoice
	b.creditLocked("ethereum", curETH, "0xeth", "0xa", inv.Units, time.Now())
	b.mu.Unlock()
	if want := inv.Units - int64(float64(inv.Units)*0.01+0.5); b.st.ETH["k"] != want || b.st.Balances["k"] != 0 || len(b.st.Unmatched) != 1 {
		t.Fatalf("eth %d want %d, usdc %d, unmatched %v", b.st.ETH["k"], want, b.st.Balances["k"], b.st.Unmatched)
	}
	// Refund keeps back what a request in flight holds, from USDC first.
	b.st.Balances["k"], b.st.ETH["k"] = 3_000_000, 1_000_000
	b.Hold("k", 4_000_000)
	rfs, err := b.RequestRefund("k", "ethereum", "0x1234567890abcdef1234567890abcdef12345678")
	if err != nil || len(rfs) != 1 || rfs[0].Currency != curETH || rfs[0].Units != 500_000-3_150 || rfs[0].Fee != 3_150 {
		t.Fatalf("refund %v %+v", err, rfs)
	}
	if b.st.Balances["k"] != 3_000_000 || b.st.ETH["k"] != 500_000 {
		t.Fatalf("kept %d %d", b.st.Balances["k"], b.st.ETH["k"])
	}
}

// ethNode answers like an Ethereum RPC: blocks of transactions, receipts,
// and the pool's balance, which follows the transactions plus what arrives
// inside contract calls (internal).
type ethNode struct {
	head     uint64
	txs      map[uint64][]ethTx
	internal map[uint64]int64 // wei arriving per block inside contract calls
	knows    bool             // as the verify RPC: knows the transactions
	liar     int64            // as the verify RPC: adds this to balances
}

const testFee = 21_000 * 1_000_000_000 // gasUsed x 1 gwei

func (n *ethNode) balance(at uint64) *big.Int {
	v := big.NewInt(n.liar)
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
		v.Add(v, big.NewInt(n.internal[blk]))
	}
	return v
}

func (n *ethNode) serve(w http.ResponseWriter, r *http.Request) {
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
			res = map[string]any{"timestamp": fmt.Sprintf("0x%x", time.Now().Unix()), "transactions": append([]ethTx{}, n.txs[num]...)}
		}
	case "eth_getTransactionReceipt", "eth_getTransactionByHash":
		var h string
		json.Unmarshal(req.Params[0], &h)
		for _, txs := range n.txs {
			for _, t := range txs {
				if t.Hash == h && n.knows {
					res = map[string]any{"status": "0x1", "blockNumber": t.BlockNumber, "to": t.To, "value": t.Value,
						"gasUsed": "0x5208", "effectiveGasPrice": "0x3b9aca00"}
				}
			}
		}
	}
	json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": res})
}

func TestETHTransfersSeen(t *testing.T) {
	tx := func(h string, blk uint64, wei string) ethTx {
		return ethTx{Hash: h, From: "0xbuyer", To: testPayTo, Value: wei, BlockNumber: fmt.Sprintf("0x%x", blk)}
	}
	main := &ethNode{head: 100, txs: map[uint64][]ethTx{}, internal: map[uint64]int64{}, knows: true}
	verify := &ethNode{head: 100, txs: main.txs, internal: main.internal}
	ms, vs := httptest.NewServer(http.HandlerFunc(main.serve)), httptest.NewServer(http.HandlerFunc(verify.serve))
	defer ms.Close()
	defer vs.Close()
	b := ethBilling(t, ms.URL)
	c := b.chains["ethereum"]
	c.VerifyRPC = vs.URL
	b.chains["ethereum"] = c
	want := func(inv *Invoice) int64 { return inv.Units - int64(float64(inv.Units)*0.01+0.5) }
	if err := b.scanETH(t.Context(), c); err != nil { // first run starts near the head
		t.Fatal(err)
	}
	inv, _ := b.NewInvoice("k", "ethereum", 10, "ETH")
	wei := func(g int64) string { return fmt.Sprintf("0x%x", g*1_000_000_000) }
	main.txs[99] = []ethTx{tx("0xpay", 99, wei(inv.Units)), tx("0xdust", 99, "0x1000"), tx("0xodd", 99, wei(inv.Units)+"1"),
		{Hash: "0xout", From: testPayTo, To: "0xprovider", Value: wei(3_000_000), BlockNumber: "0x63"}} // the pool pays someone
	main.head, verify.head = 102, 102
	if err := b.scanETH(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	if b.st.ETH["k"] != 0 || len(b.st.Pending) != 2 {
		t.Fatalf("credited before the second RPC confirmed: %d, pending %v", b.st.ETH["k"], b.st.Pending)
	}
	verify.knows = true
	if err := b.scanETH(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	if b.st.ETH["k"] != want(inv) {
		t.Fatalf("credited %d, want %d", b.st.ETH["k"], want(inv))
	}
	if len(b.st.Unmatched) != 1 || b.st.Unmatched[0].Tx != "0xodd" || b.st.Unmatched[0].Currency != curETH {
		t.Fatalf("an amount not in whole gwei must wait for a person: %v", b.st.Unmatched)
	}
	b.scanETH(t.Context(), c)
	if b.st.ETH["k"] != want(inv) {
		t.Fatal("credited twice")
	}

	// A Safe pays from inside a contract call: no transaction to the pool.
	inv2, _ := b.NewInvoice("k2", "ethereum", 20, "ETH")
	main.internal[104] = inv2.Units * 1_000_000_000
	verify.liar = 7 // the second RPC disagrees: wait
	main.head, verify.head = 107, 107
	b.scanETH(t.Context(), c)
	if b.st.ETH["k2"] != 0 {
		t.Fatal("credited a balance the second RPC does not show")
	}
	verify.liar = 0
	b.scanETH(t.Context(), c)
	if b.st.ETH["k2"] != want(inv2) || b.st.ETH["k"] != want(inv) {
		t.Fatalf("ETH from a contract: k2 %d want %d", b.st.ETH["k2"], want(inv2))
	}
	if v := b.invoiceView(*b.st.Invoices[len(b.st.Invoices)-1]); v["paid_tx"] != "internal:104" {
		t.Fatalf("paid_tx %v", v["paid_tx"])
	}

	cur := b.st.Cursor["ethereum:eth"]
	verify.head, main.head = 200, 200
	b.scanETH(t.Context(), c)
	if b.st.Cursor["ethereum:eth"] != cur+ethScanBlocks {
		t.Fatalf("cursor %d, want %d", b.st.Cursor["ethereum:eth"], cur+ethScanBlocks)
	}
	if len(b.st.Unmatched) != 1 {
		t.Fatalf("false payments: %v", b.st.Unmatched)
	}
}

// Work a buyer paid partly in ETH is paid on partly in ETH. USDC and ETH
// settle apart: one failing never pays the other twice.
func TestETHPayouts(t *testing.T) {
	c, _ := settleFixture(t)
	spec := `{"name":"t","models":{"m":{"verify":"tee","pass_through":true,"price_usd_per_m":{"out":2}}}}`
	os.WriteFile(c.specPath, []byte(spec), 0o600)
	os.Remove(filepath.Join(c.data, "work.jsonl"))
	wl, _ := OpenWorkLog(filepath.Join(c.data, "work.jsonl"))
	old := time.Now().UTC().AddDate(0, 0, -3)
	p := Price{Out: 2}
	wl.Add(Work{TS: old, Model: "m", Provider: "P", Out: 1_000_000, Price: &p, ETHGwei: 500_000, ETHMicros: 1_000_000}) // $2: $1 USDC + 0.0005 ETH
	wl.Add(Work{TS: old, Model: "m", Provider: "P", Out: 1_000_000, Price: &p})                                         // $2 USDC
	wl.Close()
	type sent struct {
		units int64
		eth   bool
	}
	var got []sent
	ethFails := true
	c.minPayoutETH = 0.0001
	c.sendFn = func(_ ChainCfg, _ string, units int64, eth bool) (string, bool, error) {
		if eth && ethFails {
			return "", false, os.ErrDeadlineExceeded
		}
		got = append(got, sent{units, eth})
		return fmt.Sprintf("0x%d", len(got)), true, nil
	}
	to := time.Now().UTC().Truncate(24 * time.Hour)
	if err := settlePayouts(c, to); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != (sent{3_000_000, false}) {
		t.Fatalf("first run: %v, want $3 in USDC", got)
	}
	ethFails = false
	if err := settlePayouts(c, to.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[1] != (sent{500_000, true}) {
		t.Fatalf("second run: %v, want only the ETH", got)
	}
	if err := settlePayouts(c, to.Add(48*time.Hour)); err != nil || len(got) != 2 {
		t.Fatalf("paid again: %v %v", got, err)
	}
}
