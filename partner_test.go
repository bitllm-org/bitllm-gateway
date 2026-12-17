package main

import (
	"strings"
	"testing"
	"time"
)

func TestPartnerModelPricingAndBrand(t *testing.T) {
	f := newFixture(t, Config{DailyTokens: 1}, nil)
	b, _ := newTestBilling(t, f.dir) // gateway default: 1 / 0.25 / 4
	f.gw.billing = b
	f.gw.setSpec(&PoolSpec{Models: map[string]*ModelSpec{
		"good": {Sell: Price{In: 10, Cached: 1, Out: 40}, Brand: "lyber"},
	}})
	b.mu.Lock()
	b.st.Balances[f.keyID] = 1_000_000
	b.mu.Unlock()
	resp, _ := f.do("POST", chatURL, `{"model":"good"}`, f.bearer())
	if resp.StatusCode != 200 || resp.Header.Get("X-Pool-Provider") != "lyber" {
		t.Fatalf("status %d brand %q", resp.StatusCode, resp.Header.Get("X-Pool-Provider"))
	}
	// 10 in + 5 out at the partner's price, none of it free (free tokens
	// are for the pool's own hardware): 10*10 + 5*40 = 300
	if got := b.Balance(f.keyID); got != 1_000_000-300 {
		t.Fatalf("balance %d, want %d", got, 1_000_000-300)
	}
}

func TestVerifyTiersAndHoldbackOverride(t *testing.T) {
	two := 2
	spec := &PoolSpec{HoldbackDays: 14, Models: map[string]*ModelSpec{
		"tee":     {Verify: "tee", Pay: map[string]Price{laneFast: {Out: 4}, laneEconomy: {Out: 2}}},
		"partner": {HoldbackDays: &two, Pay: map[string]Price{laneFast: {Out: 4}, laneEconomy: {Out: 2}}},
	}}
	to := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	work := []Work{
		{TS: to.AddDate(0, 0, -1), Model: "tee", Provider: "P", Out: 1_000_000},     // unchecked, but TEE: paid now
		{TS: to.AddDate(0, 0, -5), Model: "partner", Provider: "L", Out: 1_000_000}, // checks passed, 2-day holdback: paid
		{TS: to.AddDate(0, 0, -1), Model: "partner", Provider: "L", Out: 1_000_000}, // inside 2 days: held
	}
	st := BuildStatement(spec, work, to, map[string]string{"L\x00partner": "pass"}, nil, nil)
	if st.PayTo["node:P"] != 2 || st.PayTo["node:L"] != 2 || st.Total[statusHeld] != 2 {
		t.Fatalf("P %v L %v held %v: %+v", st.PayTo["node:P"], st.PayTo["node:L"], st.Total[statusHeld], st.Lines)
	}
}

func TestListedTEEModel(t *testing.T) {
	f := newFixture(t, Config{}, nil)
	if resp, _ := f.do("POST", chatURL, `{"model":"tee/secret"}`, f.bearer()); resp.StatusCode != 400 {
		t.Fatalf("unlisted tee/: %d", resp.StatusCode)
	}
	f.gw.setSpec(&PoolSpec{Models: map[string]*ModelSpec{"tee/secret": {Verify: "tee", Brand: "Phala"}, "good": {Free: true}}})
	if resp, _ := f.do("POST", chatURL, `{"model":"tee/secret"}`, f.bearer()); resp.StatusCode != 402 {
		t.Fatalf("partner tee/ on free tokens: %d", resp.StatusCode)
	}
	b, _ := newTestBilling(t, f.dir)
	f.gw.billing = b
	b.mu.Lock()
	b.st.Balances[f.keyID] = 1_000_000
	b.mu.Unlock()
	if resp, _ := f.do("POST", chatURL, `{"model":"tee/secret"}`, f.bearer()); resp.StatusCode != 200 {
		t.Fatalf("listed tee/ with a balance: %d", resp.StatusCode)
	}
	_, body := f.do("GET", "/v1/models", "", f.bearer())
	if !strings.Contains(body, "tee/secret") {
		t.Fatalf("listed tee/ missing from models: %s", body)
	}
	_, page := f.do("GET", "/", "", nil)
	if !strings.Contains(page, "gateway still sees the text") {
		t.Fatalf("usage page does not say the gateway sees the text")
	}
}
