package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// An ETH invoice that can no longer be paid must not stop the key buying USDC
// credit while there is no ETH price.
func TestReviewOverETHInvoiceBlocksUSDC(t *testing.T) {
	b := ethBilling(t, "http://127.0.0.1:9")
	b.MaxBalance = 100_000_000
	if _, err := b.NewInvoice("k", "ethereum", 10, "ETH"); err != nil {
		t.Fatal(err)
	}
	b.now = func() time.Time { return time.Now().Add(invoiceTTL + invoiceGrace + time.Hour) } // price is stale by now
	if _, err := b.NewInvoice("k", "ethereum", 10, ""); err != nil {
		t.Fatalf("USDC invoice refused though the key holds no ETH and its ETH invoice is over: %v", err)
	}
}

// revFlaky passes calls on to url, but fails block reads while on.
func revFlaky(t *testing.T, url string, on *atomic.Bool) string {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if on.Load() && strings.Contains(string(body), "eth_getBlockByNumber") {
			io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":null}`)
			return
		}
		resp, err := http.Post(url, "application/json", bytes.NewReader(body))
		if err != nil {
			w.WriteHeader(502)
			return
		}
		defer resp.Body.Close()
		io.Copy(w, resp.Body)
	}))
	t.Cleanup(s.Close)
	return s.URL
}

// A payment waits for its confirmation; the gateway (or its main RPC) is away
// for 25 h; back, the second RPC confirms it but one block read fails once.
func TestReviewOneBlockTimeMissAfterOutage(t *testing.T) {
	now := scanEpoch
	b, sc := scanNew(t, t.TempDir(), 1000, scanEpoch, func() time.Time { return now })
	var on atomic.Bool
	c := b.chains["base"]
	c.VerifyRPC = revFlaky(t, sc.verifyURL, &on)
	b.chains["base"] = c
	inv := scanInvoice(t, b, "k1", 5)
	sc.setBlockTime(990, scanEpoch.Add(time.Minute))
	sc.addLog(scanLog{Tx: "0xpay", Block: 990, Units: inv.Units})
	sc.setKnown(map[string]bool{})
	now = scanEpoch.Add(2 * time.Minute)
	b.scan(t.Context(), c)
	if len(b.st.Pending) != 1 {
		t.Fatalf("pending %+v", b.st.Pending)
	}
	now = now.Add(25 * time.Hour)
	sc.setKnown(nil)
	on.Store(true)
	b.scan(t.Context(), c)
	on.Store(false)
	b.scan(t.Context(), c)
	if got := b.Balance("k1"); got != inv.Units {
		t.Fatalf("balance %d, want %d; unmatched %+v", got, inv.Units, b.st.Unmatched)
	}
}

// The ETH block the main RPC gave has no time: the payment must wait or be
// timed by the second RPC, not be dated 1970.
func TestReviewETHFreshBlockWithoutTime(t *testing.T) {
	main := &ethNode{head: 100, txs: map[uint64][]ethTx{}, internal: map[uint64]int64{}, knows: true}
	var on atomic.Bool
	ms := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		main.serve(rec, r)
		s := rec.Body.String()
		if on.Load() {
			s = strings.Replace(s, `"timestamp":`, `"x":`, 1)
		}
		io.WriteString(w, s)
	}))
	defer ms.Close()
	vs := httptest.NewServer(http.HandlerFunc(main.serve))
	defer vs.Close()
	b := ethBilling(t, ms.URL)
	c := b.chains["ethereum"]
	c.VerifyRPC = vs.URL
	b.scanETH(t.Context(), c)
	inv, _ := b.NewInvoice("k", "ethereum", 10, "ETH")
	main.txs[99] = []ethTx{{Hash: "0xpay", From: "0xbuyer", To: testPayTo, Value: fmt.Sprintf("0x%x", inv.Units*1e9), BlockNumber: "0x63"}}
	main.head = 102
	on.Store(true)
	b.scanETH(t.Context(), c)
	on.Store(false)
	b.scanETH(t.Context(), c)
	if b.st.ETH["k"] == 0 {
		t.Fatalf("not credited; unmatched %+v", b.st.Unmatched)
	}
}

// Control: an ETH payment confirmed late is credited by its block's time.
func TestReviewETHLateConfirm(t *testing.T) {
	main := &ethNode{head: 100, txs: map[uint64][]ethTx{}, internal: map[uint64]int64{}, knows: true}
	verify := &ethNode{head: 100, txs: main.txs, internal: main.internal}
	ms, vs := httptest.NewServer(http.HandlerFunc(main.serve)), httptest.NewServer(http.HandlerFunc(verify.serve))
	defer ms.Close()
	defer vs.Close()
	b := ethBilling(t, ms.URL)
	c := b.chains["ethereum"]
	c.VerifyRPC = vs.URL
	b.scanETH(t.Context(), c)
	inv, _ := b.NewInvoice("k", "ethereum", 10, "ETH")
	main.txs[99] = []ethTx{{Hash: "0xpay", From: "0xbuyer", To: testPayTo, Value: fmt.Sprintf("0x%x", inv.Units*1e9), BlockNumber: "0x63"}}
	main.head, verify.head = 102, 102
	b.now = func() time.Time { return time.Now().Add(49 * time.Hour) }
	b.scanETH(t.Context(), c)
	// restart from disk
	b2, err := OpenBilling(b.path, testPayTo, []ChainCfg{c}, 1, 1, 1)
	if err != nil || len(b2.st.Pending) == 0 {
		t.Fatalf("%v pending %+v", err, b2.st.Pending)
	}
	verify.knows = true
	b2.now = func() time.Time { return time.Now().Add(72 * time.Hour) }
	b2.scanETH(t.Context(), c)
	b2.scanETH(t.Context(), c)
	if got := b2.st.ETH["k"]; got != inv.Units-int64(float64(inv.Units)*0.01+0.5) {
		t.Fatalf("eth %d unmatched %+v pending %+v", got, b2.st.Unmatched, b2.st.Pending)
	}
}

// All of the pool's ETH on Ethereum is buyers'; Base has gas. A Base refund
// must go out ("Without gas on a chain nothing is sent on it").
func TestReviewBaseRefundWithoutEthereumGas(t *testing.T) {
	bothShowPaid(t)
	dir := t.TempDir()
	b, _ := newTestBilling(t, dir)
	b.st.Balances["k1"] = 3_000_000
	b.st.ETH["other"] = 1_000_000_000 // 1 ETH of a buyer
	if _, err := b.RequestRefund("k1", "base", "0x1234567890abcdef1234567890abcdef12345678"); err != nil {
		t.Fatal(err)
	}
	admin := httptest.NewServer(b.AdminHandler("tok", func(string) bool { return true }))
	defer admin.Close()
	hash := "0x" + strings.Repeat("ab", 32)
	cast := filepath.Join(dir, "cast")
	os.WriteFile(cast, []byte(`#!/bin/sh
case "$1" in
balance) echo 1000000000000000000;;
call) echo 100000000;;
gas-price) echo 100000000;;
mktx) echo 0x01;;
keccak|publish) echo `+hash+`;;
receipt) echo 1;;
esac
`), 0o755)
	t.Setenv("BITLLM_GW_ADMIN_TOKEN", "tok")
	t.Setenv("BITLLM_GW_SETTLE_RPC", "")
	for _, chain := range []string{"base", "ethereum"} {
		b.st.Refunds[0].PaidTx = ""
		os.Remove(journalPath(dir))
		if err := settleCmd([]string{"-refunds", "-data", dir, "-admin", admin.URL, "-cast", cast, "-wallet", filepath.Join(dir, "w"), "-chain", chain}); err != nil {
			t.Fatal(err)
		}
		if b.st.Refunds[0].PaidTx == "" {
			t.Errorf("-chain %s: the Base refund was not sent", chain)
		}
	}
}

// Control: an offer's audits, and owners written in two spellings.
func TestReviewStatementHolds(t *testing.T) {
	old := time.Now().UTC().AddDate(0, 0, -40)
	to := time.Now().UTC()
	spec := &PoolSpec{HoldbackDays: 7, Models: map[string]*ModelSpec{
		"m@P": {NetModel: "m", Peer: "P", PassThrough: true, Verify: "spot_check", Sell: Price{Out: 1}},
		"m@Q": {NetModel: "m", Peer: "Q", PassThrough: true, Verify: "spot_check", Sell: Price{Out: 1}},
		"m@S": {NetModel: "m", Peer: "S", PassThrough: true, Verify: "spot_check", Sell: Price{Out: 1}},
		"m@F": {NetModel: "m", Peer: "F", PassThrough: true, Verify: "spot_check", Sell: Price{Out: 1}},
	}}
	var work []Work
	for _, p := range []string{"P", "Q", "S", "F"} {
		work = append(work, Work{TS: old, Model: "m@" + p, Provider: p, Out: 1_000_000, ETHGwei: 100, ETHMicros: 500_000},
			Work{TS: to.Add(-26 * time.Hour), Model: "m@" + p, Provider: p, Out: 1_000_000})
	}
	aud := map[string]string{"P\x00m": "pass", "Q\x00m": "pass", "S\x00m": "suspect", "F\x00m": "fail"}
	own := map[string][2]string{"P": {payA, ""}, "Q": {"0x" + strings.ToUpper(payA[2:]), ""}}
	st := BuildStatement(spec, work, to, aud, own, map[string]time.Time{})
	raw, _ := json.Marshal(st)
	if len(st.PayTo) != 1 || st.Total[statusPaid] != 1 || st.Total[statusForfeited] != 1.5 || st.Total[statusHeld] != 3.5 {
		t.Fatalf("%s", raw)
	}
	if _, ok := st.Settle["S\x00m@S"]; ok {
		t.Fatal("suspect work settled")
	}
	if again := BuildStatement(spec, work, to, aud, own, st.Settle); again.Total[statusPaid] != 0 {
		t.Fatal("paid twice")
	}
}
