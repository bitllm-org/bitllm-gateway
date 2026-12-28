package main

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func bhPost(t *testing.T, f *fixture, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+f.key)
	rec := httptest.NewRecorder()
	f.gw.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// A request whose tokens fall inside the key's free daily allowance is free
// even when the buyer asks for the prepaid balance back while the request is
// still uploading. The balance is refunded "not held by requests in flight",
// and this request does not need the balance at all: its 15 tokens are within
// the 2,000,000 free tokens of the day.
func TestRefundMidUpload(t *testing.T) {
	f := newFixture(t, Config{DailyTokens: 2_000_000, MaxConcurrent: 8, PaidConcurrent: 8}, nil)
	b, _ := newTestBilling(t, f.dir)
	f.gw.billing = b
	b.mu.Lock()
	b.st.Balances[f.keyID] = 5_000_000
	b.mu.Unlock()

	// The same request with the balance in place: served, and free.
	if code, body := bhPost(t, f, `{"model":"good","max_tokens":8}`); code != 200 {
		t.Fatalf("request with the balance in place: %d %s", code, body)
	}
	if bal := b.Balance(f.keyID); bal != 5_000_000 {
		t.Fatalf("a request inside the free allowance charged the balance: %d", bal)
	}

	// Now the same request twice at once, with the buyer asking for the
	// balance back while both uploads are still going.
	release := make(chan struct{})
	gates := []*hard2GateBody{
		{body: `{"model":"good","max_tokens":8}`, release: release, started: make(chan struct{})},
		{body: `{"model":"good","max_tokens":8}`, release: release, started: make(chan struct{})},
	}
	codes := make(chan int, len(gates))
	for _, gate := range gates {
		go func(gate *hard2GateBody) {
			req := httptest.NewRequest("POST", "/v1/chat/completions", gate)
			req.Header.Set("Authorization", "Bearer "+f.key)
			rec := httptest.NewRecorder()
			f.gw.Handler().ServeHTTP(rec, req)
			codes <- rec.Code
		}(gate)
	}
	for _, gate := range gates {
		<-gate.started // the gateway has read the key and its balance, not the body yet
	}
	req := httptest.NewRequest("POST", "/billing/refund", strings.NewReader(refundBody))
	req.Header.Set("Authorization", "Bearer "+f.key)
	rec := httptest.NewRecorder()
	f.gw.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("refund: %d %s", rec.Code, rec.Body.String())
	}
	close(release)
	for range gates {
		if got := <-codes; got != 200 {
			t.Fatalf("a request inside the free allowance got %d after the refund", got)
		}
	}
	if bal := b.Balance(f.keyID); bal != 0 {
		t.Fatalf("balance %d, want 0 (the requests are within the free allowance)", bal)
	}
}
