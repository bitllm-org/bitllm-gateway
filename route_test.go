package main

import (
	"strings"
	"testing"
)

func routeFixture(t *testing.T) *fixture {
	f := newFixture(t, Config{}, nil)
	f.gw.spec = &PoolSpec{
		Models: map[string]*ModelSpec{
			"ring":  {Free: true, Brand: "BitLLM ring", Sell: Price{In: 1, Out: 2}},
			"lyber": {Brand: "lyber", Sell: Price{In: 10, Out: 40}, PassThrough: true},
			"phala": {Brand: "Phala", Sell: Price{In: 20, Out: 50}, PassThrough: true},
		},
		Routes: map[string][]string{"ds": {"phala", "lyber", "ring"}},
	}
	b, _ := newTestBilling(t, f.dir)
	f.gw.billing = b
	return f
}

func setBalance(f *fixture, micros int64) {
	b := f.gw.billing
	b.mu.Lock()
	b.st.Balances[f.keyID] = micros
	b.mu.Unlock()
}

func TestRouteCheapestFirstAndProviderOrder(t *testing.T) {
	f := routeFixture(t)
	setBalance(f, 1_000_000)
	if resp, _ := f.do("POST", chatURL, `{"model":"ds"}`, f.bearer()); resp.StatusCode != 200 || f.up.lastModel != "ring" {
		t.Fatalf("default: %d served %q", resp.StatusCode, f.up.lastModel)
	}
	if strings.Contains(f.up.lastBody, "provider") {
		t.Fatalf("provider field forwarded: %s", f.up.lastBody)
	}
	resp, _ := f.do("POST", chatURL, `{"model":"ds","provider":{"order":["Lyber"]}}`, f.bearer())
	if resp.StatusCode != 200 || f.up.lastModel != "lyber" || resp.Header.Get("X-Pool-Provider") != "lyber" {
		t.Fatalf("order lyber: %d served %q", resp.StatusCode, f.up.lastModel)
	}
	if resp, _ := f.do("POST", chatURL, `{"model":"ds","provider":{"ignore":["BitLLM ring"],"max_price":{"completion":45}}}`, f.bearer()); resp.StatusCode != 200 || f.up.lastModel != "lyber" {
		t.Fatalf("ignore ring, max 45: served %q", f.up.lastModel)
	}
}

func TestRouteFallbackAndCharge(t *testing.T) {
	f := routeFixture(t)
	setBalance(f, 1_000_000)
	f.up.failWith, f.up.failModel = 404, "lyber" // lyber's node is down
	resp, _ := f.do("POST", chatURL, `{"model":"ds","provider":{"order":["lyber","phala"]}}`, f.bearer())
	if resp.StatusCode != 200 || f.up.lastModel != "phala" || resp.Header.Get("X-Pool-Provider") != "Phala" {
		t.Fatalf("fallback: %d served %q brand %q", resp.StatusCode, f.up.lastModel, resp.Header.Get("X-Pool-Provider"))
	}
	// charged at Phala's price, all paid: 10*20 + 5*50 = 450
	if got := f.gw.billing.Balance(f.keyID); got != 1_000_000-450 {
		t.Fatalf("balance %d", got)
	}
	resp, body := f.do("POST", chatURL, `{"model":"ds","provider":{"order":["lyber"],"allow_fallbacks":false}}`, f.bearer())
	if resp.StatusCode != 503 || !strings.Contains(body, "temporarily unavailable") {
		t.Fatalf("no fallbacks: %d %s", resp.StatusCode, body)
	}
}

func TestRouteFreeTokensOnlyOnOwnHardware(t *testing.T) {
	f := routeFixture(t) // no balance: free tier
	resp, _ := f.do("POST", chatURL, `{"model":"ds","provider":{"order":["lyber"]}}`, f.bearer())
	if resp.StatusCode != 200 || f.up.lastModel != "ring" {
		t.Fatalf("free key routed to %q (%d), want ring", f.up.lastModel, resp.StatusCode)
	}
	resp, body := f.do("POST", chatURL, `{"model":"ds","provider":{"only":["lyber"]}}`, f.bearer())
	if resp.StatusCode != 402 || !strings.Contains(body, "prepay") {
		t.Fatalf("free key, only lyber: %d %s", resp.StatusCode, body)
	}
}

func TestTopupFee(t *testing.T) {
	b, fc := newTestBilling(t, t.TempDir())
	b.TopupFee = 0.05
	inv, _ := b.NewInvoice("k1", "base", 10)
	fc.units = []int64{inv.Units}
	b.scan(t.Context(), b.chains["base"])
	want := inv.Units - int64(float64(inv.Units)*0.05+0.5)
	if got := b.Balance("k1"); got != want {
		t.Fatalf("credited %d, want %d", got, want)
	}
}

func TestRouteListedInModels(t *testing.T) {
	f := newFixture(t, Config{}, nil)
	f.gw.spec = &PoolSpec{Models: map[string]*ModelSpec{"good": {Free: true, Brand: "ring"}},
		Routes: map[string][]string{"deepseek-any": {"good"}}}
	_, body := f.do("GET", "/v1/models", "", f.bearer())
	if !strings.Contains(body, `"deepseek-any"`) || !strings.Contains(body, `"good"`) {
		t.Fatalf("models: %s", body)
	}
	_, page := f.do("GET", "/", "", nil)
	if !strings.Contains(page, "deepseek-any") || !strings.Contains(page, "own hardware only") {
		t.Fatalf("usage page: %s", page)
	}
}
