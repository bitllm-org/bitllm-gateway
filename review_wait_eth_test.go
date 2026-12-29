package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// zzRevETH: two RPCs over bhNode; mainBad/verBad decide per method which calls fail.
func zzRevETH(t *testing.T) (b *Billing, c ChainCfg, main, verify *bhNode, now *time.Time, mainBad, verBad *atomic.Value) {
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	n := base
	now = &n
	main = &bhNode{head: 100, txs: map[uint64][]ethTx{}, ts: map[uint64]uint64{}, know: true}
	verify = &bhNode{head: 100, txs: main.txs, ts: main.ts, know: true}
	mainBad, verBad = &atomic.Value{}, &atomic.Value{}
	ok := func(string) bool { return false }
	mainBad.Store(ok)
	verBad.Store(ok)
	srv := func(nd *bhNode, bad *atomic.Value) string {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var q struct{ Method string }
			json.Unmarshal(raw, &q)
			if bad.Load().(func(string) bool)(q.Method) {
				http.Error(w, "busy", 503)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
			nd.serve(w, r)
		}))
		t.Cleanup(s.Close)
		return s.URL
	}
	b = ethBilling(t, srv(main, mainBad))
	c = b.chains["ethereum"]
	c.VerifyRPC = srv(verify, verBad)
	b.chains["ethereum"] = c
	b.now = func() time.Time { return *now }
	b.SetETHPrice(2000, base)
	if err := b.scanETH(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	return
}

// A block is read twice (the first RPC failed on the pool's balance in round 1).
// In round 2 the second RPC confirms the payment, then goes down for 25 h.
// It was confirmed once, so it must wait, and be credited when the RPC is back.
func TestWaitETHConfirmedOnceForgotten(t *testing.T) {
	b, c, main, verify, now, mainBad, verBad := zzRevETH(t)
	never := func(string) bool { return false }
	all := func(string) bool { return true }
	inv, err := b.NewInvoice("k", "ethereum", 10, "ETH")
	if err != nil {
		t.Fatal(err)
	}
	main.txs[99] = []ethTx{{Hash: "0xpay", From: "0xbuyer", To: testPayTo, Value: fmt.Sprintf("0x%x", inv.Units*1_000_000_000), BlockNumber: "0x63"}}
	main.ts[99] = uint64(now.Add(10 * time.Minute).Unix())
	main.head, verify.head = 102, 102

	*now = now.Add(15 * time.Minute)
	mainBad.Store(func(m string) bool { return m == "eth_getBalance" })
	verBad.Store(all)
	b.scanETH(t.Context(), c)
	if len(b.st.Pending) != 1 {
		t.Fatalf("setup: pending %+v", b.st.Pending)
	}

	*now = now.Add(time.Minute)
	var down atomic.Bool // the outage starts right after the first confirmation
	verBad.Store(func(m string) bool {
		was := down.Load()
		if m == "eth_blockNumber" { // the last call of the first confirmation
			down.Store(true)
		}
		return was
	})
	b.scanETH(t.Context(), c)
	t.Logf("after round 2: credited %d, pending %+v", b.st.ETH["k"], b.st.Pending)

	*now = now.Add(25 * time.Hour)
	mainBad.Store(never)
	verBad.Store(all)
	b.scanETH(t.Context(), c)
	verBad.Store(never)
	*now = now.Add(time.Minute)
	b.scanETH(t.Context(), c)
	if b.st.ETH["k"] == 0 {
		t.Fatalf("a payment confirmed once was given up after 25 h: unmatched %+v", b.st.Unmatched)
	}
}

// The transaction moves to a later block (reorg) while the second RPC is down.
func TestWaitETHReorgKeepsOldBlock(t *testing.T) {
	b, c, main, verify, now, _, verBad := zzRevETH(t)
	inv, err := b.NewInvoice("k", "ethereum", 10, "ETH")
	if err != nil {
		t.Fatal(err)
	}
	tx := ethTx{Hash: "0xpay", From: "0xbuyer", To: testPayTo, Value: fmt.Sprintf("0x%x", inv.Units*1_000_000_000), BlockNumber: "0x63"}
	main.txs[99] = []ethTx{tx}
	at := uint64(now.Add(10 * time.Minute).Unix())
	main.ts[99], main.ts[103] = at, at
	main.head, verify.head = 101, 101
	verBad.Store(func(string) bool { return true })
	*now = now.Add(15 * time.Minute)
	b.scanETH(t.Context(), c)
	delete(main.txs, 99)
	tx.BlockNumber = "0x67"
	main.txs[103] = []ethTx{tx}
	main.head, verify.head = 106, 106
	*now = now.Add(time.Minute)
	b.scanETH(t.Context(), c)
	verBad.Store(func(string) bool { return false })
	*now = now.Add(time.Minute)
	b.scanETH(t.Context(), c)
	if b.st.ETH["k"] == 0 {
		t.Fatalf("not credited although both RPCs show it in block 103: pending %+v unmatched %+v", b.st.Pending, b.st.Unmatched)
	}
}
