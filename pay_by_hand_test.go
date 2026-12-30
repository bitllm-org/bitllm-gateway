package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// A refund paid by hand while settle runs: whoever is first, one transfer.
func TestRefundByHandOrBySettle(t *testing.T) {
	r := newFailRig(t)
	id := r.refund().ID
	tx := map[string]string{"id": id, "tx": failTx(70)}
	r.pays(70, failTo, 3_000_000, false)
	if c, _ := r.post("/admin/refunds/paid", tx); c == 200 {
		t.Fatal("marked paid by hand without having been registered")
	}
	if c, m := r.post("/admin/refunds/hand", map[string]string{"id": id}); c != 200 || !strings.Contains(m, failTo) {
		t.Fatal(c, m)
	}
	if c, _ := r.post("/admin/refunds/hand", map[string]string{"id": id}); c == 200 {
		t.Fatal("registered twice")
	}
	if c, _ := r.post("/admin/refunds/cancel", map[string]string{"id": id}); c == 200 {
		t.Fatal("cancelled while a person pays it")
	}
	r.chain(1, "0x1")
	r.settle("-refunds")
	if r.sent() != 0 {
		t.Fatal("settle paid it too")
	}
	r.chain(70, "")
	if c, _ := r.post("/admin/refunds/paid", tx); c == 200 {
		t.Fatal("paid with no receipt")
	}
	r.pays(70, failTo, 3_000_000, false)
	r.n2.set(func() { r.n2.down = true })
	if c, _ := r.post("/admin/refunds/paid", tx); c == 200 {
		t.Fatal("paid on the word of one RPC")
	}
	r.n2.set(func() { r.n2.down = false })
	if c, m := r.post("/admin/refunds/paid", tx); c != 200 || r.refund().PaidTx != failTx(70) {
		t.Fatal(c, m)
	}
	r.settle("-refunds")
	if r.sent() != 0 {
		t.Fatal("settle paid it after")
	}
}

func TestRefundByHandUndone(t *testing.T) {
	r := newFailRig(t)
	id := r.refund().ID
	undo := map[string]any{"id": id, "undo": true, "not_sent": true}
	r.post("/admin/refunds/hand", map[string]string{"id": id})
	if c, m := r.postAny("/admin/refunds/hand", undo); c != 200 {
		t.Fatal(c, m)
	}
	if c, _ := r.postAny("/admin/refunds/hand", undo); c == 200 {
		t.Fatal("undone twice")
	}
	r.chain(1, "0x1")
	r.settle("-refunds")
	if r.sent() != 1 || r.refund().PaidTx != failTx(1) {
		t.Fatal(r.sent(), r.refund())
	}
	// settle's own transfer cannot be taken over or undone
	r2 := newFailRig(t)
	id = r2.refund().ID
	r2.settle("-refunds")
	for _, body := range []map[string]any{{"id": id}, {"id": id, "undo": true, "not_sent": true}} {
		if c, _ := r2.postAny("/admin/refunds/hand", body); c == 200 {
			t.Fatal("took over a transfer that may land", body)
		}
	}
}

// One transaction pays one thing.
func TestOneTransactionPaysOnce(t *testing.T) {
	r := newFailRig(t)
	r.b.mu.Lock()
	r.b.st.Balances["k2"] = 3_000_000
	r.b.mu.Unlock()
	if _, err := r.b.RequestRefund("k2", "ethereum", failTo); err != nil {
		t.Fatal(err)
	}
	r.pays(70, failTo, 3_000_000, false)
	ok := 0
	for _, rf := range r.b.st.Refunds {
		r.post("/admin/refunds/hand", map[string]string{"id": rf.ID})
		if c, _ := r.post("/admin/refunds/paid", map[string]string{"id": rf.ID, "tx": failTx(70)}); c == 200 {
			ok++
		}
	}
	if ok != 1 {
		t.Fatalf("one transaction paid %d refunds", ok)
	}
}

func (p *payRig) hand(args ...string) error {
	n := len(p.args)
	return payoutsCmd(append([]string{"-data", p.dir, "-spec", filepath.Join(p.dir, "pool.json"), "-node", p.args[n-1]}, args...))
}

// The same for a provider payout, also when its address changes meanwhile.
func TestPayoutByHand(t *testing.T) {
	p := newPayRig(t)
	p.work("P", 5, 3)
	p.owner["R"] = ownrC
	p.work("R", 4, 3)
	p.pays(70, ownrA, 5_000_000, false)
	id := payDay(0) + ":" + ownrA
	if p.hand("-paid", id, "-tx", failTx(70)) == nil {
		t.Fatal("paid without having been registered")
	}
	if err := p.hand("-hand", ownrA); err != nil {
		t.Fatal(err)
	}
	if p.hand("-hand", ownrA) == nil {
		t.Fatal("registered twice")
	}
	p.owner["P"] = ownrB
	p.chain(1, "0x1")
	p.run(0)
	p.run(7)
	if m, _ := p.paid(); p.sent() != 1 || m[ownrC] != 4 {
		t.Fatalf("sent %d, ledger %v: only R's is settle's to pay", p.sent(), m)
	}
	p.n1.set(func() { p.n1.down = true })
	if p.hand("-paid", id, "-tx", failTx(70)) == nil {
		t.Fatal("paid on the word of one RPC")
	}
	p.n1.set(func() { p.n1.down = false })
	if p.hand("-paid", id, "-tx", failTx(1)) == nil {
		t.Fatal("settle's transfer to R paid P too")
	}
	if err := p.hand("-paid", id, "-tx", failTx(70)); err != nil {
		t.Fatal(err)
	}
	p.run(14)
	if m, sum := p.paid(); p.sent() != 1 || m[ownrA] != 5 || sum != 9 {
		t.Fatalf("sent %d, ledger %v", p.sent(), m)
	}
}

func TestPayoutByHandUndone(t *testing.T) {
	p := newPayRig(t)
	p.work("P", 5, 3)
	if err := p.hand("-hand", ownrA); err != nil {
		t.Fatal(err)
	}
	if err := p.hand("-undo", payDay(0)+":"+ownrA, "-not-sent"); err != nil {
		t.Fatal(err)
	}
	p.chain(1, "0x1")
	p.run(0)
	p.run(7)
	if m, sum := p.paid(); p.sent() != 1 || m[ownrA] != 5 || sum != 5 {
		t.Fatalf("sent %d, ledger %v", p.sent(), m)
	}
	if p.hand("-hand", ownrA) == nil {
		t.Fatal("registered with nothing owed")
	}
	if p.hand("-commit") == nil {
		t.Fatal("-commit still records without a check")
	}
}

// Register by hand and settle at the very same time.
func TestByHandAndSettleTogether(t *testing.T) {
	for i := range 25 {
		r := newFailRig(t)
		id := r.refund().ID
		r.chain(1, "0x1")
		var wg sync.WaitGroup
		var code int
		wg.Add(2)
		go func() { defer wg.Done(); r.settle("-refunds") }()
		go func() {
			defer wg.Done()
			time.Sleep(time.Duration(i) * time.Millisecond)
			code, _ = r.post("/admin/refunds/hand", map[string]string{"id": id})
		}()
		wg.Wait()
		if (code == 200) == (r.sent() == 1) {
			t.Fatalf("by hand: %d, settle sent %d", code, r.sent())
		}
	}
}

// A transfer that never lands holds up neither the run nor, once the way is
// free, the next; and none goes out while it still waits.
func TestDroppedTransferLetsOthersPass(t *testing.T) {
	r := newFailRig(t)
	castWait, receiptWait = 5*time.Second, 300*time.Millisecond
	t.Cleanup(func() { castWait, receiptWait = 2*time.Minute, 10*time.Minute })
	c := filepath.Join(r.dir, "cast")
	b, _ := os.ReadFile(c)
	os.WriteFile(c, []byte(strings.Replace(string(b), ` 2>/dev/null || exit 1 ;;`, ` 2>/dev/null || exec sleep 60 ;;`, 1)), 0o755)
	start := time.Now()
	r.settle("-refunds")
	if time.Since(start) > 20*time.Second || r.sent() != 1 {
		t.Fatalf("waited %v, sent %d", time.Since(start), r.sent())
	}
	r.b.mu.Lock()
	r.b.st.Balances["k2"] = 3_000_000
	r.b.mu.Unlock()
	if _, err := r.b.RequestRefund("k2", "ethereum", failTo); err != nil {
		t.Fatal(err)
	}
	r.chain(2, "0x1")
	for _, n := range []*failNode{r.n2, r.n1} { // one RPC that sees it wait is enough
		n.set(func() { n.waiting = true })
		r.settle("-refunds")
		if r.sent() != 1 {
			t.Fatal("sent behind a transfer that still waits")
		}
		n.set(func() { n.waiting = false })
	}
	r.settle("-refunds") // dropped
	if r.sent() != 2 || r.b.st.Refunds[1].PaidTx != failTx(2) || r.b.st.Refunds[0].PaidTx != "" {
		t.Fatalf("sent %d, %+v %+v", r.sent(), r.b.st.Refunds[0], r.b.st.Refunds[1])
	}
}

// A run cut short before the transfer had a hash: told once.
func TestStartedWithoutTransactionIsTold(t *testing.T) {
	r := newFailRig(t)
	appendJournal(r.dir, journalEntry{Kind: "refund", ID: r.refund().ID, To: failTo, Chain: "ethereum", Stage: "intent", At: time.Now().UTC().Add(-2 * time.Hour)})
	for range 3 {
		r.settle("-refunds")
	}
	if a := r.alertLines(); r.sent() != 0 || len(a) != 1 || !strings.Contains(a[0], "no transaction on record") || strings.Contains(a[0], "0x") {
		t.Fatalf("sent %d, alerts %q", r.sent(), a)
	}
}

func (r *failRig) postAny(path string, body map[string]any) (int, string) {
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", r.admin.URL+path, bytes.NewReader(raw))
	req.Header.Set("X-Admin-Token", "tok")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Error(err)
		return 0, ""
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out)
}

// bothConfirm: b's chains have a second RPC, and both show every transaction as paid.
func bothConfirm(b *Billing, to string) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if !bytes.Contains(raw, []byte("eth_getTransactionReceipt")) {
			r.Body = io.NopCloser(bytes.NewReader(raw))
			showPaid(w, r)
			return
		}
		var q struct{ Params []any }
		json.Unmarshal(raw, &q)
		logs := usdcLogs(to, 1e12)
		logs[0].Address = "0xtoken"
		json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"transactionHash": q.Params[0], "status": "0x1", "blockHash": "0xb1", "blockNumber": "0x1", "logs": logs}})
	}))
	for n, c := range b.chains {
		c.RPC, c.VerifyRPC = srv.URL, srv.URL
		b.chains[n] = c
	}
}

// With no word on the wallet's nonce, or two, nothing goes out; later it does.
func TestNoNonceNothingSent(t *testing.T) {
	r := newFailRig(t)
	r.chain(1, "0x1")
	old := defaultChains[0].VerifyRPC
	defaultChains[0].VerifyRPC = "http://127.0.0.1:1"
	r.settle("-refunds")
	if r.sent() != 0 {
		t.Fatal("sent without the second RPC's nonce")
	}
	defaultChains[0].VerifyRPC = old
	r.settle("-refunds")
	if r.sent() != 1 || r.refund().PaidTx == "" {
		t.Fatal("not sent once it was back")
	}
}

// Only a transfer of the amount to the address, in the right currency, pays.
func TestByHandChecksTheTransfer(t *testing.T) {
	for name, set := range map[string]func(r *failRig, u int64){
		"another address": func(r *failRig, u int64) { r.pays(70, ownrB, u, false) },
		"too little":      func(r *failRig, u int64) { r.pays(70, failTo, u-1, false) },
		"ETH, not USDC":   func(r *failRig, u int64) { r.pays(70, failTo, u, true) },
		"no transfer":     func(r *failRig, u int64) { r.chain(70, "0x1") },
	} {
		r := newFailRig(t)
		rf := r.refund()
		r.post("/admin/refunds/hand", map[string]string{"id": rf.ID})
		set(r, rf.Units)
		tx := map[string]string{"id": rf.ID, "tx": failTx(70)}
		if c, _ := r.post("/admin/refunds/paid", tx); c == 200 {
			t.Error(name, "counts as the payment")
		}
		r.pays(70, failTo, rf.Units, false)
		if c, m := r.post("/admin/refunds/paid", tx); c != 200 {
			t.Error(name, m)
		}
	}
	// ETH
	p := newPayRig(t)
	e := journalEntry{To: ownrA, Units: 2_000_000, Currency: curETH}
	ch, _ := chainByName("ethereum")
	p.pays(71, ownrA, 2_000_000, true)
	if err := paysFor(ownRPC(), ch, failTx(71), e, false); err != nil {
		t.Error(err)
	}
	p.pays(72, ownrA, 1_999_999, true)
	p.pays(73, ownrA, 2_000_000, false)
	for _, n := range []int{72, 73, 74} {
		if paysFor(ownRPC(), ch, failTx(n), e, false) == nil {
			t.Error(n, "counts as the payment")
		}
	}
}

func TestByHandAsksTwice(t *testing.T) {
	r := newFailRig(t)
	id := r.refund().ID
	r.post("/admin/refunds/hand", map[string]string{"id": id})
	if c, _ := r.postAny("/admin/refunds/hand", map[string]any{"id": id, "undo": true}); c == 200 {
		t.Error("undone without a word that nobody sent it")
	}
	p := newPayRig(t)
	p.work("P", 5, 3)
	if p.hand("-hand", ownrA, "-to", payDay(3)) == nil {
		t.Error("registered up to a day in the future")
	}
	p.hand("-hand", ownrA)
	if p.hand("-undo", payDay(0)+":"+ownrA) == nil {
		t.Error("undone without a word that nobody sent it")
	}
}

// A node that takes no transfers: one is unknown, not all of them.
func TestPublishDownStopsTheRun(t *testing.T) {
	r := newFailRig(t)
	for _, k := range []string{"k2", "k3"} {
		r.b.mu.Lock()
		r.b.st.Balances[k] = 3_000_000
		r.b.mu.Unlock()
		if _, err := r.b.RequestRefund(k, "ethereum", failTo); err != nil {
			t.Fatal(err)
		}
	}
	c := filepath.Join(r.dir, "cast")
	b, _ := os.ReadFile(c)
	os.WriteFile(c, []byte(strings.Replace(string(b), "keccak|publish)", "publish) exit 1 ;;\n keccak)", 1)), 0o755)
	r.settle("-refunds")
	if r.sent() != 1 {
		t.Fatalf("%d signed", r.sent())
	}
}

// earlier moves settle's notes on what is blocked back in time.
func (r *failRig) earlier(d time.Duration) {
	told := readFailed(r.dir)
	for k, at := range told {
		if strings.HasPrefix(k, "blocked") && !at.IsZero() {
			told[k] = at.Add(-d)
		}
	}
	writeJSONAtomic(failedPath(r.dir), told)
}

// hours runs settle -refunds every hour; it may fail.
func (r *failRig) hours(n int) {
	for range n {
		r.earlier(time.Hour)
		settleCmd(append(r.args, "-admin", r.admin.URL, "-refunds"))
	}
}

func (r *failRig) blockedAlerts() (n int) {
	for _, a := range r.alertLines() {
		if strings.Contains(a, "nothing can be sent on ethereum") {
			n++
		}
	}
	return n
}

// Nothing can be sent for over an hour: told once, whatever the reason and
// whoever waits; not for two moments days apart.
func TestBlockedChainIsTold(t *testing.T) {
	r := newFailRig(t)
	r.n1.set(func() { r.n1.waiting = true })
	r.settle("-refunds")
	if r.blockedAlerts() != 0 {
		t.Fatal("told at once")
	}
	r.hours(5)
	if r.sent() != 0 || r.blockedAlerts() != 1 {
		t.Fatalf("sent %d, alerts %q", r.sent(), r.alertLines())
	}
	r.n1.set(func() { r.n1.waiting = false })
	r.chain(1, "0x1")
	r.settle("-refunds")
	if len(readFailed(r.dir)) != 0 || r.sent() != 1 {
		t.Fatal(readFailed(r.dir), r.sent())
	}
}

func TestBlockedNoFirstRPC(t *testing.T) {
	r := newFailRig(t)
	c := filepath.Join(r.dir, "cast")
	b, _ := os.ReadFile(c)
	os.WriteFile(c, []byte("#!/bin/sh\nexit 1\n"), 0o755)
	r.hours(5)
	if r.blockedAlerts() != 1 {
		t.Fatalf("alerts %q", r.alertLines())
	}
	os.WriteFile(c, b, 0o755)
	r.chain(1, "0x1")
	r.settle("-refunds")
	if len(readFailed(r.dir)) != 0 || r.sent() != 1 {
		t.Fatal(readFailed(r.dir), r.sent())
	}
}

func TestBlockedOnlyPayoutsWait(t *testing.T) {
	p := newPayRig(t)
	p.work("P", 5, 3)
	p.n2.set(func() { p.n2.waiting = true })
	p.run(0)
	p.hours(5)
	if p.sent() != 0 || p.blockedAlerts() != 1 {
		t.Fatalf("sent %d, alerts %q", p.sent(), p.alertLines())
	}
}

func TestBlockedNotTwoMoments(t *testing.T) {
	r := newFailRig(t)
	told := map[string]time.Time{}
	for _, k := range []string{"since:", "last:"} {
		told["blocked "+k+"ethereum"] = time.Now().Add(-72 * time.Hour)
	}
	writeJSONAtomic(failedPath(r.dir), told)
	r.n1.set(func() { r.n1.waiting = true })
	r.settle("-refunds")
	if r.blockedAlerts() != 0 {
		t.Fatal("two failed looks three days apart are told as an hour")
	}
}

func TestBlockedPublishing(t *testing.T) {
	r := newFailRig(t)
	for i := range 8 {
		k := "p" + strings.Repeat("x", i)
		r.b.mu.Lock()
		r.b.st.Balances[k] = 3_000_000
		r.b.mu.Unlock()
		if _, err := r.b.RequestRefund(k, "ethereum", failTo); err != nil {
			t.Fatal(err)
		}
	}
	c := filepath.Join(r.dir, "cast")
	b, _ := os.ReadFile(c)
	os.WriteFile(c, []byte(strings.Replace(string(b), "keccak|publish)", "publish) exit 1 ;;\n keccak)", 1)), 0o755)
	r.hours(5)
	if r.blockedAlerts() != 1 {
		t.Fatalf("alerts %q", r.alertLines())
	}
}

// Flags that would leave out a payment without a word.
func TestByHandFlags(t *testing.T) {
	for _, args := range [][]string{
		{"-hand", ownrA, ownrB}, {"x", "-hand", ownrA}, {"-tx", failTx(1)}, {"-hand", ownrA, "-tx", failTx(1)}, {"-paid", "x"}, {"-not-sent"},
	} {
		p := newPayRig(t)
		p.work("P", 5, 3)
		if p.hand(args...) == nil {
			t.Error("accepted", args)
		}
	}
	h, fs := (*handFlags)(nil), flag.NewFlagSet("x", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	h = addHandFlags(fs)
	if fs.Parse([]string{"-hand", ownrA, "-hand", ownrB}) == nil {
		t.Error("the first of two addresses is dropped: ", h.hand.v)
	}
}

// A transfer from before the registration paid something else.
func TestByHandOldTransfer(t *testing.T) {
	r := newFailRig(t)
	rf := r.refund()
	r.post("/admin/refunds/hand", map[string]string{"id": rf.ID})
	r.pays(70, failTo, rf.Units, false)
	r.n1.set(func() { r.n1.age = 3600 })
	if c, _ := r.post("/admin/refunds/paid", map[string]string{"id": rf.ID, "tx": failTx(70)}); c == 200 {
		t.Fatal("a transfer of an hour before counts")
	}
}

// The gateway cannot note one refund as paid: the others still go out, and the
// next run notes it.
func TestMarkPaidFailureDoesNotEndTheRun(t *testing.T) {
	r := newFailRig(t)
	r.b.mu.Lock()
	r.b.st.Balances["k2"] = 3_000_000
	r.b.mu.Unlock()
	if _, err := r.b.RequestRefund("k2", "ethereum", failTo); err != nil {
		t.Fatal(err)
	}
	r.chain(1, "0x1")
	r.chain(2, "0x1")
	h := r.admin.Config.Handler
	n := 0
	r.admin.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.URL.Path == "/admin/refunds/paid" {
			if n++; n == 1 {
				http.Error(w, "busy", 503)
				return
			}
		}
		h.ServeHTTP(w, q)
	})
	if err := settleCmd(append(r.args, "-admin", r.admin.URL, "-refunds")); err == nil {
		t.Error("the run does not say that something is left")
	}
	if r.sent() != 2 {
		t.Fatalf("sent %d of 2", r.sent())
	}
	r.settle("-refunds")
	if r.sent() != 2 || r.b.st.Refunds[0].PaidTx != failTx(1) || r.b.st.Refunds[1].PaidTx != failTx(2) {
		t.Fatal(r.sent(), r.b.st.Refunds[0].PaidTx, r.b.st.Refunds[1].PaidTx)
	}
}

// One gas price that cannot be read holds up one refund, not the run.
func TestOneGasReadFails(t *testing.T) {
	r := newFailRig(t)
	for _, k := range []string{"k2", "k3"} {
		r.b.mu.Lock()
		r.b.st.Balances[k] = 3_000_000
		r.b.mu.Unlock()
		if _, err := r.b.RequestRefund(k, "ethereum", failTo); err != nil {
			t.Fatal(err)
		}
	}
	for n := 1; n < 5; n++ {
		r.chain(n, "0x1")
	}
	c := filepath.Join(r.dir, "cast")
	b, _ := os.ReadFile(c)
	os.WriteFile(c, []byte(strings.Replace(string(b), "gas-price)", "gas-price) [ -e "+r.dir+"/blip ] || { touch "+r.dir+"/blip; exit 1; };", 1)), 0o755)
	r.settle("-refunds")
	if r.sent() != 2 {
		t.Fatalf("sent %d of the other 2", r.sent())
	}
	r.settle("-refunds")
	if r.sent() != 3 || len(readFailed(r.dir)) != 0 {
		t.Fatal(r.sent(), readFailed(r.dir))
	}
}

// Paid, undone by mistake, registered again: the payment still counts.
func TestByHandRegisteredAgain(t *testing.T) {
	r := newFailRig(t)
	rf := r.refund()
	r.post("/admin/refunds/hand", map[string]string{"id": rf.ID})
	hand, _ := readHand(r.dir)
	hand["first:refund:"+rf.ID] = time.Now().Add(-time.Hour)
	writeJSONAtomic(handPath(r.dir), hand)
	r.pays(70, failTo, rf.Units, false)
	r.n1.set(func() { r.n1.age = 1800 })
	r.postAny("/admin/refunds/hand", map[string]any{"id": rf.ID, "undo": true, "not_sent": true})
	r.post("/admin/refunds/hand", map[string]string{"id": rf.ID})
	if c, m := r.post("/admin/refunds/paid", map[string]string{"id": rf.ID, "tx": failTx(70)}); c != 200 {
		t.Fatal(m)
	}
}
