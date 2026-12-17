package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func routeFixture(t *testing.T) *fixture {
	f := newFixture(t, Config{}, nil)
	f.gw.setSpec(&PoolSpec{
		Models: map[string]*ModelSpec{
			"ring":  {Free: true, Brand: "BitLLM ring", Sell: Price{In: 1, Out: 2}},
			"lyber": {Brand: "lyber", Sell: Price{In: 10, Out: 40}, PassThrough: true},
			"phala": {Brand: "Phala", Sell: Price{In: 20, Out: 50}, PassThrough: true},
		},
		Routes: map[string][]string{"ds": {"phala", "lyber", "ring"}},
	})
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
	inv, _ := b.NewInvoice("k1", "base", 10, "")
	fc.units = []int64{inv.Units}
	b.scan(t.Context(), b.chains["base"])
	want := inv.Units - int64(float64(inv.Units)*0.05+0.5)
	if got := b.Balance("k1"); got != want {
		t.Fatalf("credited %d, want %d", got, want)
	}
}

func TestRouteListedInModels(t *testing.T) {
	f := newFixture(t, Config{}, nil)
	f.gw.setSpec(&PoolSpec{Models: map[string]*ModelSpec{"good": {Free: true, Brand: "ring"}},
		Routes: map[string][]string{"deepseek-any": {"good"}}})
	_, body := f.do("GET", "/v1/models", "", f.bearer())
	if !strings.Contains(body, `"deepseek-any"`) || !strings.Contains(body, `"good"`) {
		t.Fatalf("models: %s", body)
	}
	_, page := f.do("GET", "/", "", nil)
	if !strings.Contains(page, "deepseek-any") || !strings.Contains(page, "own hardware only") {
		t.Fatalf("usage page: %s", page)
	}
}

// The reviewer's case: a key with 1 micro-USD cannot run a partner request
// and leave the pool paying the gap; a real balance holds its worst case
// and lowers max_tokens to what it covers.
func TestPaidRequestsCannotOverdraw(t *testing.T) {
	f := routeFixture(t)
	setBalance(f, 1)
	resp, body := f.do("POST", chatURL, `{"model":"ds","provider":{"only":["Phala"]}}`, f.bearer())
	if resp.StatusCode != 402 || !strings.Contains(body, "does not cover") {
		t.Fatalf("1 micro-USD on Phala: %d %s", resp.StatusCode, body)
	}
	// $0.01 at Phala's 20/50 per million: about 200 output tokens fit
	setBalance(f, 10_000)
	resp, _ = f.do("POST", chatURL, `{"model":"ds","provider":{"only":["Phala"]},"max_tokens":100000,"messages":[{"role":"user","content":"hi"}]}`, f.bearer())
	if resp.StatusCode != 200 {
		t.Fatalf("paid request: %d", resp.StatusCode)
	}
	var sent struct {
		MaxTokens int64 `json:"max_tokens"`
	}
	json.Unmarshal([]byte(f.up.lastBody), &sent)
	if sent.MaxTokens <= 0 || sent.MaxTokens > 200 {
		t.Fatalf("max_tokens sent %d, want lowered to what $0.01 covers", sent.MaxTokens)
	}
	if bal := f.gw.billing.Balance(f.keyID); bal < 0 {
		t.Fatalf("overdrawn: %d", bal)
	}
	if h := f.gw.billing.Available(f.keyID); h != f.gw.billing.Balance(f.keyID) {
		t.Fatalf("hold not released: available %d balance %d", h, f.gw.billing.Balance(f.keyID))
	}
}

func TestSpecChecks(t *testing.T) {
	dir := t.TempDir()
	write := func(js string) string {
		p := dir + "/s.json"
		os.WriteFile(p, []byte(js), 0o600)
		return p
	}
	if _, err := LoadSpec(write(`{"models":{"p":{"pass_through":true}}}`)); err == nil {
		t.Fatal("pass_through without a price accepted")
	}
	if _, err := LoadSpec(write(`{"models":{"p":{"pass_through":true,"free":true,"price_usd_per_m":{"out":1}}}}`)); err == nil {
		t.Fatal("free partner model accepted")
	}
	if _, err := LoadSpec(write(`{"models":{"p":{"pass_through":true,"price_usd_per_m":{"out":1}}},"routes":{"r":["p","nope"]}}`)); err == nil {
		t.Fatal("route to an unknown model accepted")
	}
}

// A new user sees what each model costs, and who sells it, without a key.
func TestModelsListPricesWithoutKey(t *testing.T) {
	f := newFixture(t, Config{}, nil)
	f.gw.setSpec(&PoolSpec{
		Models: map[string]*ModelSpec{
			"good":     {Brand: "BitLLM ring", Sell: Price{In: 0.005, Cached: 0.001, Out: 0.25}},
			"busy-one": {Brand: "Phala", Sell: Price{In: 0.3, Out: 1.2}, PassThrough: true},
		},
		Routes: map[string][]string{"ds": {"busy-one", "good"}},
	})
	resp, body := f.do("GET", "/v1/models", "", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	var doc struct {
		Data []struct {
			ID        string            `json:"id"`
			Price     Price             `json:"price_usd_per_m"`
			Pricing   map[string]string `json:"pricing"`
			Providers []struct {
				Name string `json:"name"`
			} `json:"providers"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for i, m := range doc.Data {
		got[m.ID] = i
	}
	g, ok := got["good"]
	if !ok || doc.Data[g].Price.Out != 0.25 || doc.Data[g].Pricing["prompt"] != "0.000000005" ||
		doc.Data[g].Pricing["completion"] != "0.00000025" || doc.Data[g].Providers[0].Name != "BitLLM ring" {
		t.Fatalf("good: %s", body)
	}
	d, ok := got["ds"]
	if !ok || doc.Data[d].Price.Out != 0.25 || len(doc.Data[d].Providers) != 2 || doc.Data[d].Providers[1].Name != "Phala" {
		t.Fatalf("route ds: cheapest first, both providers: %s", body)
	}
}
