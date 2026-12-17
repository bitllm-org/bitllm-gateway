package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A crash after a payout went out but before the ledger was written must not
// pay again on a later day, when the journal id (dated) differs.
func TestSettleNoDoublePayNextDay(t *testing.T) {
	c, sent := settleFixture(t)
	to := time.Now().UTC().Truncate(24 * time.Hour)
	appendJournal(c.data, journalEntry{Kind: "payout", ID: to.AddDate(0, 0, -1).Format(time.DateOnly) + ":0xaaaa000000000000000000000000000000000001", Stage: "sent", Tx: "0xold"})
	if err := settlePayouts(c, to); err != nil {
		t.Fatal(err)
	}
	if len(*sent) != 0 {
		t.Fatalf("paid again after a crash on an earlier day: %v", *sent)
	}
	// Once the ledger records that tx, payouts go on as usual.
	l, _ := loadLedger(filepath.Join(c.data, "payouts-ledger.json"))
	l.Runs = append(l.Runs, LedgerRun{Txs: map[string]string{"x": "0xold"}})
	writeJSONAtomic(filepath.Join(c.data, "payouts-ledger.json"), l)
	if err := settlePayouts(c, to); err != nil {
		t.Fatal(err)
	}
	if len(*sent) != 1 {
		t.Fatalf("recorded tx still blocks: %v", *sent)
	}
}

// Payouts come only from what the wallet holds beyond buyers' money.
func TestSettleLeavesBuyersMoney(t *testing.T) {
	c, sent := settleFixture(t)
	to := time.Now().UTC().Truncate(24 * time.Hour)
	// buyers hold $5 of USDC; the wallet has $6: only $1 is the pool's, P is owed $2
	os.WriteFile(filepath.Join(c.data, "billing.json"), []byte(`{"balances":{"k":5000000},"eth_gwei":{"k":1000000}}`), 0o600)
	c.walletFn = func(ChainCfg) (int64, int64, error) { return 6_000_000, 1_000_000 + 20_000, nil }
	if err := settlePayouts(c, to); err != nil {
		t.Fatal(err)
	}
	if len(*sent) != 0 {
		t.Fatalf("paid out of buyers' USDC: %v", *sent)
	}
	c.walletFn = func(ChainCfg) (int64, int64, error) { return 7_000_000, 1_000_000 + 20_000, nil }
	if err := settlePayouts(c, to); err != nil {
		t.Fatal(err)
	}
	if len(*sent) != 1 {
		t.Fatalf("enough of its own, still not paid: %v", *sent)
	}
	u, g, err := c.heldForBuyers()
	if err != nil || u != 5_000_000 || g != 1_000_000 {
		t.Fatalf("held for buyers %d %d %v", u, g, err)
	}
}

// Above ~$6,667 per ETH a $1 invoice used to fall under the watcher's dust
// floor and be dropped.
func TestETHInvoiceNeverDust(t *testing.T) {
	for _, p := range []float64{1500, 7000, 25000, 200000} {
		b := ethBilling(t, "http://127.0.0.1:9")
		b.SetETHPrice(p, time.Now())
		inv, err := b.NewInvoice("k", "ethereum", 1, "ETH")
		if err != nil {
			t.Fatal(err)
		}
		if inv.Units < minGwei {
			t.Fatalf("at $%v an invoice of %d gwei is under the %d floor", p, inv.Units, minGwei)
		}
	}
}

// A payment waiting for the second RPC must survive a save made while a scan
// is retrying it.
func TestPendingSurvivesFlushMidScan(t *testing.T) {
	main := &ethNode{head: 100, txs: map[uint64][]ethTx{}, internal: map[uint64]int64{}, knows: true}
	verify := &ethNode{head: 100, txs: main.txs, internal: main.internal}
	slow := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { time.Sleep(300 * time.Millisecond); verify.serve(w, r) })
	ms, vs := httptest.NewServer(http.HandlerFunc(main.serve)), httptest.NewServer(slow)
	defer ms.Close()
	defer vs.Close()
	b := ethBilling(t, ms.URL)
	c := b.chains["ethereum"]
	c.VerifyRPC = vs.URL
	b.chains["ethereum"] = c
	b.scanETH(t.Context(), c)
	b.SetETHPrice(2000, time.Now())
	inv, _ := b.NewInvoice("k", "ethereum", 10, "ETH")
	main.txs[99] = []ethTx{{Hash: "0xpay", From: "0xb", To: testPayTo, Value: fmt.Sprintf("0x%x", inv.Units*1_000_000_000), BlockNumber: "0x63"}}
	main.head, verify.head = 102, 102
	b.scanETH(t.Context(), c) // the second RPC does not know it yet
	b.mu.Lock()
	n := len(b.st.Pending)
	b.mu.Unlock()
	if n != 1 {
		t.Fatalf("pending %d", n)
	}
	done := make(chan struct{})
	go func() { b.scanETH(t.Context(), c); close(done) }()
	time.Sleep(100 * time.Millisecond)
	b.mu.Lock()
	b.dirty = true
	b.mu.Unlock()
	b.Flush()
	b2, err := OpenBilling(b.path, testPayTo, []ChainCfg{c}, 1, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	<-done
	if len(b2.st.Pending) != 1 {
		t.Fatalf("saved mid-scan without the waiting payment: %d pending", len(b2.st.Pending))
	}
}

// One RPC inventing an outgoing pool transaction must not turn the balance
// it "explains" into credit for an open invoice.
func TestInternalCreditNeedsSecondRPCsOwnSum(t *testing.T) {
	main := &ethNode{head: 100, txs: map[uint64][]ethTx{}, internal: map[uint64]int64{}, knows: true}
	verify := &ethNode{head: 100, txs: map[uint64][]ethTx{}, internal: main.internal, knows: true}
	ms, vs := httptest.NewServer(http.HandlerFunc(main.serve)), httptest.NewServer(http.HandlerFunc(verify.serve))
	defer ms.Close()
	defer vs.Close()
	b := ethBilling(t, ms.URL)
	c := b.chains["ethereum"]
	c.VerifyRPC = vs.URL
	b.chains["ethereum"] = c
	b.scanETH(t.Context(), c)
	b.SetETHPrice(2000, time.Now())
	inv, _ := b.NewInvoice("k", "ethereum", 10, "ETH")
	wei := inv.Units * 1_000_000_000
	// The lying primary shows the pool sending ETH out in block 100.
	// Its balances still match the honest RPC's: the fake send plus gas is
	// exactly offset, so balance minus what it explains comes out at wei.
	main.txs[100] = []ethTx{{Hash: "0xfakeout", From: testPayTo, To: "0xelse", Value: fmt.Sprintf("0x%x", wei-testFee), BlockNumber: "0x64"}}
	main.internal[100] = wei
	verify.internal = map[uint64]int64{}
	main.head, verify.head = 120, 120
	for i := 0; i < 3; i++ {
		b.scanETH(t.Context(), c)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.st.ETH["k"] > 0 {
		t.Fatalf("credited %d gwei that the second RPC cannot explain", b.st.ETH["k"])
	}
}

// The owner's own top-up for gas: unmatched (so held for buyers) until kept.
func TestKeepUnmatchedAsPoolOwn(t *testing.T) {
	c, _ := settleFixture(t)
	b, err := OpenBilling(filepath.Join(c.data, "billing.json"), testPayTo, defaultChains[:1], 1, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	b.st.Unmatched = append(b.st.Unmatched, Unmatched{Chain: "ethereum", Currency: curETH, Tx: "0xgas", Units: 5_000_000})
	b.saveLocked()
	b.mu.Unlock()
	if _, g, _ := c.heldForBuyers(); g != 5_000_000 {
		t.Fatalf("unmatched ETH not held: %d", g)
	}
	h := b.AdminHandler("tok", func(string) bool { return true })
	req := httptest.NewRequest("POST", "/admin/keep", strings.NewReader(`{"tx":"0xgas"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Admin-Token", "tok")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if _, g, _ := c.heldForBuyers(); g != 0 {
		t.Fatalf("kept ETH still held for buyers: %d", g)
	}
}
