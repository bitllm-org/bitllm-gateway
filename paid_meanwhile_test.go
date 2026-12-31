package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A key with no balance sends a request; its prepayment is credited while the
// request body is still uploading. When the body has arrived the key has a
// positive balance, so the request must be served and paid from that balance.
func TestPaidDuringUpload(t *testing.T) {
	f := newFixture(t, Config{DailyTokens: -1, MaxConcurrent: 8, PaidConcurrent: 8}, nil)
	b, _ := newTestBilling(t, f.dir)
	f.gw.billing = b
	spec := &PoolSpec{Models: map[string]*ModelSpec{}}
	spec.Models["good"] = &ModelSpec{PassThrough: true, Sell: Price{In: 1, Out: 1}}
	f.gw.setSpec(spec)
	release := make(chan struct{})
	gate := &hard2GateBody{
		body:    `{"model":"good","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`,
		release: release,
		started: make(chan struct{}),
	}
	code := make(chan int, 1)
	go func() {
		req := httptest.NewRequest("POST", chatURL, gate)
		req.Header.Set("Authorization", "Bearer "+f.key)
		rec := httptest.NewRecorder()
		f.gw.Handler().ServeHTTP(rec, req)
		code <- rec.Code
	}()
	<-gate.started // the key and its balance were read; the upload is still going
	b.mu.Lock()
	b.st.Balances[f.keyID] = 1_000_000 // the payment is credited during the upload
	b.mu.Unlock()
	close(release)
	if got := <-code; got != http.StatusOK {
		t.Fatalf("request after the payment arrived during its upload: %d, want 200", got)
	}
	if spent := 1_000_000 - b.Balance(f.keyID); spent != 15 {
		t.Fatalf("charged %d micro-USD, want 15 (10 input + 5 output at the model's price)", spent)
	}
}

// The same with real causes: a key owes $0.02 and holds ETH worth more. While
// its request uploads the ETH price gets too old, so the ETH counts for nothing.
func TestDebtDuringUpload(t *testing.T) {
	f := newFixture(t, Config{DailyTokens: 1_000_000, MaxConcurrent: 1, PaidConcurrent: 8}, nil)
	b, _ := newTestBilling(t, f.dir)
	f.gw.billing = b
	f.gw.setSpec(&PoolSpec{Models: map[string]*ModelSpec{"good": {Free: true, Sell: Price{In: 1, Out: 1}}}})
	b.st.Balances[f.keyID], b.st.ETH[f.keyID] = -20_000, 1_000_000 // $2 of ETH
	rec := uploadMeanwhile(t, f, "good", func() { b.SetETHPrice(2000, time.Now().Add(-4*time.Hour)) })
	if rec.Code != 402 {
		t.Errorf("a key that owes $0.02 got %d and used %d free tokens", rec.Code, f.gw.ipUsage.Today(freeKey(f.keyID)).Total())
	}
}

func uploadMeanwhile(t *testing.T, f *fixture, model string, mid func()) *httptest.ResponseRecorder {
	gate := &hard2GateBody{body: `{"model":"` + model + `","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`,
		release: make(chan struct{}), started: make(chan struct{})}
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		req := httptest.NewRequest("POST", chatURL, gate)
		req.Header.Set("Authorization", "Bearer "+f.key)
		f.gw.Handler().ServeHTTP(rec, req)
	}()
	select {
	case <-gate.started:
		mid()
	case <-done:
	}
	close(gate.release)
	<-done
	return rec
}
