package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A payment the second RPC has already confirmed, whose block time no RPC
// gives, waits as long as it takes (billing.go scan): it is a real payment.
// The watcher being away for more than a day must not end that, and one
// missed confirmation of the second RPC when it comes back must not mark the
// payment unmatched and seen for good.
func TestConfirmedPaymentWaitsThroughHiccupAfterOutage(t *testing.T) {
	sc, short := bhShortBlockTime(t)
	now := scanEpoch
	b := scanOpen(t, t.TempDir(), sc, func() time.Time { return now })
	inv := scanInvoice(t, b, "k1", 5)
	sc.setBlockTime(990, scanEpoch.Add(10*time.Minute))
	sc.addLog(scanLog{Tx: "0xpay", Index: 0, Block: 990, Units: inv.Units})
	short.Store(true)
	scanOnce(t, b) // confirmed by the second RPC, no block time yet: it waits
	if len(b.st.Pending) != 1 || len(b.st.Unmatched) != 0 {
		t.Fatalf("after first scan: pending %d unmatched %+v", len(b.st.Pending), b.st.Unmatched)
	}

	now = scanEpoch.Add(25 * time.Hour)
	sc.setKnown(map[string]bool{})
	scanOnce(t, b)
	if len(b.st.Unmatched) != 0 || len(b.st.Pending) != 1 {
		t.Fatalf("after 25 h away and one missed confirmation: unmatched %+v pending %d", b.st.Unmatched, len(b.st.Pending))
	}

	sc.setKnown(nil)
	short.Store(false)
	scanOnce(t, b)
	if got := b.Balance("k1"); got != inv.Units {
		t.Fatalf("once the block time is known: balance %d, want %d; unmatched %+v", got, inv.Units, b.st.Unmatched)
	}
}

// The block time that decides whether an ETH payment still pays its invoice
// must come from the second RPC, not from the one that returned the block (as
// for USDC logs: blockTime asks VerifyRPC, and TestSecBlockTimeFromVerifyRPC
// spells out the rule). Here the main RPC dates the block inside the invoice's
// grace, the second RPC dates it one hour after the grace ended, so the
// payment is late and must not pay the invoice.
func TestETHBlockTimeFromVerifyRPC(t *testing.T) {
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	now := base
	main := &bhNode{head: 100, txs: map[uint64][]ethTx{}, ts: map[uint64]uint64{}, know: true}
	verify := &bhNode{head: 100, txs: main.txs, ts: map[uint64]uint64{}, know: true}
	ms, vs := httptest.NewServer(http.HandlerFunc(main.serve)), httptest.NewServer(http.HandlerFunc(verify.serve))
	defer ms.Close()
	defer vs.Close()
	b := ethBilling(t, ms.URL)
	c := b.chains["ethereum"]
	c.VerifyRPC = vs.URL
	b.chains["ethereum"] = c
	b.now = func() time.Time { return now }
	b.SetETHPrice(2000, base)
	if err := b.scanETH(t.Context(), c); err != nil { // puts the cursor before the head
		t.Fatal(err)
	}
	inv, err := b.NewInvoice("k", "ethereum", 10, "ETH")
	if err != nil {
		t.Fatal(err)
	}
	// The main RPC says 10 minutes after the invoice was made (inside the grace).
	main.ts[99] = uint64(base.Add(10 * time.Minute).Unix())
	// The second RPC says one hour after the 48 h grace ended: too late.
	verify.ts[99] = uint64(base.Add(invoiceTTL + invoiceGrace + time.Hour).Unix())
	main.txs[99] = []ethTx{{Hash: "0xpay", From: "0xbuyer", To: testPayTo,
		Value: fmt.Sprintf("0x%x", inv.Units*1_000_000_000), BlockNumber: "0x63"}}
	main.head, verify.head = 102, 102
	now = base.Add(invoiceTTL + invoiceGrace + 2*time.Hour)
	if err := b.scanETH(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.st.ETH["k"] != 0 || inv.PaidTx != "" {
		t.Fatalf("the main RPC dated block 99 inside the grace, the second RPC at %s (grace ended %s): credited %d gwei, paid by %q, unmatched %+v; a late payment must not pay the invoice",
			time.Unix(int64(verify.ts[99]), 0).UTC().Format(time.RFC3339), base.Add(invoiceTTL+invoiceGrace).Format(time.RFC3339),
			b.st.ETH["k"], inv.PaidTx, b.st.Unmatched)
	}
}

func bhOffer(key ed25519.PrivateKey, model, payTo string, withdraw bool, ts time.Time) *Offer {
	o := &Offer{Node: nodeID(key.Public().(ed25519.PublicKey)), Model: model,
		Price: Price{In: 1, Out: 2}, Brand: "acme", Weights: "org/m@main",
		PayTo: payTo, Withdraw: withdraw, TS: ts.Unix()}
	o.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(key, o.Message()))
	return o
}

func TestWithdrawPayToOnUnlistedModel(t *testing.T) {
	ob, _ := OpenOfferBook(filepath.Join(t.TempDir(), "offers.json"))
	_, key, _ := ed25519.GenerateKey(nil)
	node := nodeID(key.Public().(ed25519.PublicKey))
	now := time.Now()
	if err := ob.Accept(bhOffer(key, "a", zzOld, false, now.Add(-2*time.Minute)), now, zzYes, zzHF); err != nil {
		t.Fatal(err)
	}
	err := ob.Accept(bhOffer(key, "ghost", zzNew, true, now.Add(-time.Minute)), now, zzYes, zzHF)
	if got := ob.PayTo()[node]; err == nil && got != zzNew {
		t.Errorf("accepted, but pay to %s, not %s", got, zzNew)
	}
	if err := ob.Accept(bhOffer(key, "ghost", "", true, now.Add(-time.Minute)), now, zzYes, zzHF); err != nil {
		t.Errorf("a plain withdrawal of a model it does not offer: %v", err)
	}
	if err := ob.Accept(bhOffer(key, "a", zzNew, true, now.Add(-time.Minute)), now, zzYes, zzHF); err != nil || ob.PayTo()[node] != zzNew {
		t.Errorf("a new address in the withdrawal of a model it offers: %v, pay to %s", err, ob.PayTo()[node])
	}
}

// Free tokens reserved when a paid request starts are meant for the pool's own
// free candidate. When that candidate is dropped as unaffordable and a partner
// serves, the reservation is of no use and must be given back, or the pool's
// shared free tokens refuse an honest free user meanwhile.
func TestDroppedFreeModelReservationReturned(t *testing.T) {
	spec := &PoolSpec{
		Models: map[string]*ModelSpec{
			"ring":    {Free: true, Sell: Price{In: 1, Out: 0.1}},
			"partner": {PassThrough: true, Sell: Price{In: 0.2, Out: 1}},
		},
		Routes: map[string][]string{"ds": {"ring", "partner"}},
	}
	gate := make(chan struct{})
	in := make(chan struct{}, 1)
	g, srv, tok, _, _, _ := metGW(t, spec, 3000, 2_000_000, func(w http.ResponseWriter, raw []byte) {
		var m struct {
			Model string `json:"model"`
		}
		json.Unmarshal(raw, &m)
		if m.Model == "partner" {
			in <- struct{}{}
			<-gate
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":1}}`)
	})
	g.free = &freePool{limit: 1000, store: g.ipUsage}
	defer func() {
		select {
		case <-gate:
		default:
			close(gate)
		}
	}()
	dir := filepath.Dir(g.workPath)
	_, tok2, err := CreateKey(filepath.Join(dir, "keys.json"), "test:b", "")
	if err != nil {
		t.Fatal(err)
	}
	g.auth, _ = OpenKeyStore(filepath.Join(dir, "keys.json"))

	paidBody := `{"model":"ds","max_tokens":100,"messages":[{"role":"user","content":"` + strings.Repeat("a", 10000) + `"}]}`
	done := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest("POST", srv.URL+"/v1/chat/completions", strings.NewReader(paidBody))
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			done <- 0
			return
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		done <- resp.StatusCode
	}()
	select {
	case <-in:
	case c := <-done:
		t.Fatalf("paid request ended with %d before reaching the partner", c)
	}
	code := post(t, srv, tok2, `{"model":"ring","max_tokens":10,"messages":[]}`)
	close(gate)
	if pc := <-done; pc != 200 {
		t.Fatalf("paid request: %d", pc)
	}
	if code != 200 {
		t.Errorf("free request to the pool's own model got %d while 1000 of the pool's free tokens are unspent and a partner is serving the paid request", code)
	}
}

// The operator replaces pool.json with a file of the same size and the same
// mtime (a coarse filesystem clock, or a copy that keeps the timestamp). The
// running gateway must still apply the new price.
func TestSpecReloadSameSizeAndTime(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pool.json")
	if err := os.WriteFile(path, []byte(fmt.Sprintf(specJSON, "0.005")), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Minute).Truncate(time.Second)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	spec, err := LoadSpec(path)
	if err != nil {
		t.Fatal(err)
	}
	g := &Gateway{}
	g.setSpec(spec)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go g.watchSpec(ctx, path, 10*time.Millisecond)

	time.Sleep(40 * time.Millisecond) // the watcher has read the old file's stat
	tmp := path + ".new"
	if err := os.WriteFile(tmp, []byte(fmt.Sprintf(specJSON, "0.020")), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(tmp, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
	waitPrice(t, g, 0.02)
}

// Tokens paid for at a partner leave the free tokens of the key alone, and so
// do paid tokens of the pool's own model; free tokens still count once.
func TestPaidTokensUseNoFreeOnes(t *testing.T) {
	f := zzPool(t, 20)
	f.gw.cfg.MinFreeOutput = 1
	setBalance(f, 1_000_000)
	left := func() int64 {
		f.gw.mu.Lock()
		defer f.gw.mu.Unlock()
		n, _ := f.gw.freeLeftLocked(f.keyID, "ip:none", 20)
		return n
	}
	f.do("POST", chatURL, `{"model":"lyber","messages":[]}`, f.bearer())
	if n := left(); n != 20 {
		t.Errorf("%d free tokens left after a request paid at a partner, want 20", n)
	}
	if f.gw.usage.Today(f.keyID).Total() == 0 {
		t.Error("the paid request is missing from the usage")
	}
	bal := f.gw.billing.Balance(f.keyID)
	f.do("POST", chatURL, `{"model":"ring","messages":[]}`, f.bearer())
	if got := bal - f.gw.billing.Balance(f.keyID); got != 0 {
		t.Errorf("15 tokens at the pool's model, with 20 free ones left, cost %d micro-USD", got)
	}
	if n := left(); n != 5 {
		t.Errorf("%d free tokens left, want 5", n)
	}
}
