package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testPayTo = "0x1111111111111111111111111111111111111111"

// fakeChain answers eth_blockNumber and eth_getLogs; logs holds transfers
// (units) to the pool address that the next scan returns once.
type fakeChain struct {
	head  uint64
	units []int64
	// as a verify RPC: which txs it knows (nil = all of units)
	knows map[string]bool
	blk   uint64 // block of the transfers; 0 = head-10
}

func (f *fakeChain) logsFor() []map[string]any {
	logs := []map[string]any{}
	blk := f.blk
	if blk == 0 {
		blk = f.head - 10
	}
	for i, u := range f.units {
		logs = append(logs, map[string]any{
			"address": "0xtoken", "blockNumber": fmt.Sprintf("0x%x", blk),
			"transactionHash": fmt.Sprintf("0xtx%d", i), "logIndex": "0x0",
			"topics": []string{transferSig, "0x000000000000000000000000" + strings.Repeat("ab", 20), "0x000000000000000000000000" + testPayTo[2:]},
			"data":   fmt.Sprintf("0x%064x", u),
		})
	}
	return logs
}

func (f *fakeChain) serve(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Method string            `json:"method"`
		Params []json.RawMessage `json:"params"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	var res any
	switch req.Method {
	case "eth_getTransactionReceipt":
		var tx string
		json.Unmarshal(req.Params[0], &tx)
		if f.knows != nil && !f.knows[tx] {
			break
		}
		for _, l := range f.logsFor() {
			if l["transactionHash"] == tx {
				res = map[string]any{"status": "0x1", "blockNumber": l["blockNumber"], "logs": []any{l}}
			}
		}
	case "eth_getBlockByNumber":
		res = map[string]any{"timestamp": fmt.Sprintf("0x%x", time.Now().Unix())}
	case "eth_blockNumber":
		res = fmt.Sprintf("0x%x", f.head)
	case "eth_getLogs":
		res = f.logsFor()
	}
	json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": res})
}

func newTestBilling(t *testing.T, dir string) (*Billing, *fakeChain) {
	fc := &fakeChain{head: 1000}
	srv := httptest.NewServer(http.HandlerFunc(fc.serve))
	t.Cleanup(srv.Close)
	b, err := OpenBilling(filepath.Join(dir, "billing.json"), testPayTo,
		[]ChainCfg{{Name: "base", RPC: srv.URL, Token: "0xtoken", Symbol: "USDC", Confirmations: 5}}, 1, 0.25, 4)
	if err != nil {
		t.Fatal(err)
	}
	testGas(b)
	return b, fc
}

func TestInvoicePaid(t *testing.T) {
	dir := t.TempDir()
	b, fc := newTestBilling(t, dir)
	inv, err := b.NewInvoice("k1", "base", 10, "")
	if err != nil {
		t.Fatal(err)
	}
	if inv.Units <= 10_000_000 || inv.Units > 10_009_999 {
		t.Fatalf("units %d", inv.Units)
	}
	other, _ := b.NewInvoice("k2", "base", 10, "")
	if other.Units == inv.Units {
		t.Fatal("two open invoices share an amount")
	}
	fc.units = []int64{inv.Units, 5_000_000} // ours + one with no invoice
	if err := b.scan(context.Background(), b.chains["base"]); err != nil {
		t.Fatal(err)
	}
	if got := b.Balance("k1"); got != inv.Units {
		t.Fatalf("balance %d, want %d", got, inv.Units)
	}
	if b.Balance("k2") != 0 || len(b.st.Unmatched) != 1 {
		t.Fatalf("k2 %d, unmatched %d", b.Balance("k2"), len(b.st.Unmatched))
	}
	// the same logs again are not counted twice; state survives a reopen
	fc.head = 1100
	b.scan(context.Background(), b.chains["base"])
	b2, err := OpenBilling(filepath.Join(dir, "billing.json"), testPayTo, nil, 1, 0.25, 4)
	if err != nil || b2.Balance("k1") != inv.Units {
		t.Fatalf("after rescan and reopen: %d %v", b2.Balance("k1"), err)
	}
}

func TestPaidPastFreeCap(t *testing.T) {
	f := newFixture(t, Config{DailyTokens: 20, PaidConcurrent: 5}, nil)
	b, _ := newTestBilling(t, f.dir)
	f.gw.billing = b
	auth := hdr{"Authorization": "Bearer " + f.key}
	// 15 tokens: within the free 20
	if resp, _ := f.do("POST", "/v1/chat/completions", `{"model":"good"}`, auth); resp.StatusCode != 200 {
		t.Fatalf("first %d", resp.StatusCode)
	}
	// 5 left, less than this request's input: refused, with a pointer to /billing
	resp, body := f.do("POST", "/v1/chat/completions", `{"model":"good"}`, auth)
	if resp.StatusCode != 429 || !strings.Contains(body, "/billing/invoice") {
		t.Fatalf("want 429 with billing hint, got %d %s", resp.StatusCode, body)
	}
	b.mu.Lock()
	b.st.Balances[f.keyID] = 1_000_000 // $1
	b.mu.Unlock()
	if resp, _ := f.do("POST", "/v1/chat/completions", `{"model":"good"}`, auth); resp.StatusCode != 200 {
		t.Fatalf("paid request %d", resp.StatusCode)
	}
	// 10 in + 5 out = 15 tokens, 5 of them still free: 10/15 of (10*1 + 5*4) = 20 micro-USD
	if got := b.Balance(f.keyID); got != 1_000_000-20 {
		t.Fatalf("balance %d, want %d", got, 1_000_000-20)
	}
	// /billing shows it
	resp, body = f.do("GET", "/billing", "", auth)
	if resp.StatusCode != 200 || !strings.Contains(body, `"balance_usd":0.99998`) {
		t.Fatalf("billing %d %s", resp.StatusCode, body)
	}
	resp, body = f.do("POST", "/billing/invoice", `{"usd":5,"chain":"base"}`, auth)
	if resp.StatusCode != 200 || !strings.Contains(body, testPayTo) || !strings.Contains(body, `"amount":"5.00`) {
		t.Fatalf("invoice %d %s", resp.StatusCode, body)
	}
	resp, _ = f.do("GET", "/billing", "", nil)
	if resp.StatusCode != 401 {
		t.Fatalf("billing without key: %d", resp.StatusCode)
	}
	_ = io.Discard
}

func TestCachedInputIsCheaper(t *testing.T) {
	b, _ := newTestBilling(t, t.TempDir())
	// 1000 in (800 cached), 100 out: 200*1 + 800*0.25 + 100*4 = 800 micro-USD
	if got := b.Cost(1000, 800, 100); got != 800 {
		t.Fatalf("cost %d, want 800", got)
	}
	m := newMeter(io.NopCloser(strings.NewReader(`{"usage":{"prompt_tokens":1000,"completion_tokens":100,"prompt_tokens_details":{"cached_tokens":800}}}`)), false, nil)
	io.ReadAll(m)
	m.Close()
	if m.cached != 800 || m.in != 1000 {
		t.Fatalf("meter cached %d in %d", m.cached, m.in)
	}
}

func TestSignupAndFreePool(t *testing.T) {
	f := newFixture(t, Config{DailyTokens: 1000}, nil)
	f.gw.signup = NewSignup(filepath.Join(f.dir, "keys.json"), "X-Real-IP")
	f.gw.free = &freePool{limit: 20, store: f.gw.ipUsage}
	resp, body := f.do("POST", "/keys", "", hdr{"X-Real-IP": "203.0.113.7"})
	if resp.StatusCode != 201 || !strings.Contains(body, `"key":"sk-bitllm-`) {
		t.Fatalf("signup %d %s", resp.StatusCode, body)
	}
	var got struct{ Key string }
	json.Unmarshal([]byte(body), &got)
	if resp, _ := f.do("POST", "/keys", "", hdr{"X-Real-IP": "203.0.113.7"}); resp.StatusCode != 429 {
		t.Fatalf("second key from the same IP: %d", resp.StatusCode)
	}
	if resp, _ := f.do("POST", "/keys", "", hdr{"X-Real-IP": "2001:db8::1"}); resp.StatusCode != 201 {
		t.Fatalf("other IP: %d", resp.StatusCode)
	}
	if resp, _ := f.do("POST", "/keys", "", hdr{"X-Real-IP": "2001:db8::2"}); resp.StatusCode != 429 {
		t.Fatalf("same IPv6 /64: %d", resp.StatusCode)
	}
	auth := hdr{"Authorization": "Bearer " + got.Key}
	// 15 tokens, then 15 more: the shared pool of 20 is now spent
	f.do("POST", "/v1/chat/completions", `{"model":"good"}`, auth)
	f.do("POST", "/v1/chat/completions", `{"model":"good"}`, auth)
	resp, body = f.do("POST", "/v1/chat/completions", `{"model":"good"}`, auth)
	if resp.StatusCode != 429 || !strings.Contains(body, "all keys together") {
		t.Fatalf("want shared-pool 429, got %d %s", resp.StatusCode, body)
	}
}

// The reviewer's case: a lagging RPC returns no logs for a window once; the
// overlap rescan still credits the payment (review #3). Dust, other tokens
// and removed logs are ignored and leave no record (review #4, #8).
func TestLaggingRPCAndJunk(t *testing.T) {
	b, fc := newTestBilling(t, t.TempDir())
	c := b.chains["base"]
	c.Overlap = 50
	b.chains["base"] = c
	inv, _ := b.NewInvoice("k1", "base", 5, "")
	b.scan(context.Background(), c) // starts the cursor
	fc.head += 20
	fc.units = nil // the lagging node: nothing
	b.scan(context.Background(), c)
	fc.units = []int64{inv.Units, 100} // the payment shows up late, plus dust
	fc.head += 20
	if err := b.scan(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	if got := b.Balance("k1"); got != inv.Units {
		t.Fatalf("late log not credited: %d", got)
	}
	if len(b.st.Unmatched) != 0 {
		t.Fatalf("dust recorded: %+v", b.st.Unmatched)
	}
	if len(b.st.Seen) != 1 {
		t.Fatalf("seen %d, want 1", len(b.st.Seen))
	}
}

func TestInvoiceLimitsAndRounding(t *testing.T) {
	b, _ := newTestBilling(t, t.TempDir())
	inv, err := b.NewInvoice("k1", "base", 10.01, "")
	if err != nil || inv.Units/10000 != 1001 {
		t.Fatalf("10.01 USD became %d units (%v)", inv.Units, err)
	}
	b.NewInvoice("k1", "base", 5, "")
	b.NewInvoice("k1", "base", 5, "")
	if _, err := b.NewInvoice("k1", "base", 5, ""); err == nil || !strings.Contains(err.Error(), "unpaid invoices") {
		t.Fatalf("fourth open invoice: %v", err)
	}
	if _, err := b.NewInvoice("k2", "base", 5, ""); err != nil {
		t.Fatalf("other key: %v", err)
	}
	// expired past the grace: pruned, its amount free again
	b.now = func() time.Time { return time.Now().Add(invoiceTTL + invoiceGrace + invoiceKeep + time.Hour) }
	if _, err := b.NewInvoice("k1", "base", 5, ""); err != nil {
		t.Fatalf("after expiry: %v", err)
	}
	if n := len(b.st.Invoices); n != 1 {
		t.Fatalf("%d invoices kept, want 1", n)
	}
}

func TestAssignUnmatched(t *testing.T) {
	b, fc := newTestBilling(t, t.TempDir())
	fc.units = []int64{7_000_000}
	b.scan(context.Background(), b.chains["base"])
	if len(b.st.Unmatched) != 1 {
		t.Fatal("no unmatched entry")
	}
	if _, err := b.Assign(b.st.Unmatched[0].Tx, "k9"); err != nil {
		t.Fatal(err)
	}
	if b.Balance("k9") != 7_000_000 || len(b.st.Unmatched) != 0 {
		t.Fatalf("assign: %d %d", b.Balance("k9"), len(b.st.Unmatched))
	}
}

// A transfer is credited only once a second RPC shows the same log; until
// then it waits in Pending and is retried every round.
func TestSecondRPCMustConfirm(t *testing.T) {
	b, fc := newTestBilling(t, t.TempDir())
	ver := &fakeChain{knows: map[string]bool{}}
	vs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ver.head, ver.units, ver.blk = fc.head, fc.units, fc.blk // same chain, but it may not know the tx yet
		ver.serve(w, r)
	}))
	defer vs.Close()
	c := b.chains["base"]
	c.VerifyRPC = vs.URL
	b.chains["base"] = c
	inv, _ := b.NewInvoice("k1", "base", 5, "")
	fc.units, fc.blk = []int64{inv.Units}, fc.head-10
	b.scan(context.Background(), c)
	if b.Balance("k1") != 0 || len(b.st.Pending) != 1 {
		t.Fatalf("credited without the second RPC: bal %d pending %d", b.Balance("k1"), len(b.st.Pending))
	}
	ver.knows["0xtx0"] = true
	fc.head += 5
	b.scan(context.Background(), c)
	if b.Balance("k1") != inv.Units || len(b.st.Pending) != 0 {
		t.Fatalf("after confirmation: bal %d pending %d", b.Balance("k1"), len(b.st.Pending))
	}
	fc.head += 5
	b.scan(context.Background(), c) // and not twice
	if b.Balance("k1") != inv.Units {
		t.Fatalf("credited twice: %d", b.Balance("k1"))
	}
}

func TestBalanceCap(t *testing.T) {
	b, _ := newTestBilling(t, t.TempDir())
	b.MaxBalance = 100_000_000
	if _, err := b.NewInvoice("k1", "base", 60, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := b.NewInvoice("k1", "base", 50, ""); err == nil || !strings.Contains(err.Error(), "at most $100") {
		t.Fatalf("60 + 50 over the cap: %v", err)
	}
	b.mu.Lock()
	b.st.Balances["k2"] = 95_000_000
	b.mu.Unlock()
	if _, err := b.NewInvoice("k2", "base", 10, ""); err == nil {
		t.Fatal("95 + 10 over the cap accepted")
	}
	if _, err := b.NewInvoice("k2", "base", 5, ""); err != nil {
		t.Fatalf("95 + 5: %v", err)
	}
}

func TestRefundFlow(t *testing.T) {
	f := newFixture(t, Config{}, nil)
	b, _ := newTestBilling(t, f.dir)
	f.gw.billing = b
	b.mu.Lock()
	b.st.Balances[f.keyID] = 7_000_000
	b.mu.Unlock()
	held := b.Hold(f.keyID, 1_000_000) // a request in flight keeps its share
	resp, body := f.do("POST", "/billing/refund", `{"address":"0x1234567890abcdef1234567890abcdef12345678","chain":"base"}`, f.bearer())
	if resp.StatusCode != 200 || !strings.Contains(body, `"usd":5.980499`) || !strings.Contains(body, `"usd_network_fee":0.019501`) || !strings.Contains(body, "promise") {
		t.Fatalf("refund: %d %s", resp.StatusCode, body)
	}
	if bal := b.Balance(f.keyID); bal != 1_000_000 {
		t.Fatalf("balance after refund %d, want the held 1000000", bal)
	}
	b.Release(f.keyID, held)
	if resp, _ := f.do("POST", "/billing/refund", `{"address":"nope","chain":"base"}`, f.bearer()); resp.StatusCode != 400 {
		t.Fatalf("bad address: %d", resp.StatusCode)
	}
	h := b.AdminHandler("t", func(string) bool { return true })
	req := httptest.NewRequest("GET", "/admin/refunds", nil)
	req.Header.Set("X-Admin-Token", "t")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	var open []Refund
	json.Unmarshal(rr.Body.Bytes(), &open)
	if len(open) != 1 || open[0].Units != 6_000_000-19_501 || open[0].Fee != 19_501 {
		t.Fatalf("admin refunds: %s", rr.Body.String())
	}
	bothConfirm(b, open[0].Address)
	if _, err := b.RefundByHand(open[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := b.MarkRefundPaid(open[0].ID, failTx(5)); err != nil {
		t.Fatal(err)
	}
	if _, body := f.do("GET", "/billing", "", f.bearer()); !strings.Contains(body, `"status":"sent"`) || !strings.Contains(body, `"tx":"`+failTx(5)+`"`) {
		t.Fatalf("a paid refund: %s", body)
	}
	if err := b.MarkRefundPaid(open[0].ID, failTx(6)); err == nil {
		t.Fatal("paid twice")
	}
}
