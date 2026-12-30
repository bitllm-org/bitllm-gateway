package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// zeroDaily is a gateway whose new keys get no free tokens (-daily-tokens 0),
// with prepay and the wallets' offer on.
func zeroDaily(t *testing.T) (*walletRig, *fixture) {
	r := newWalletRig(t, nil, map[int64][2]string{21: {"1", "1"}})
	r.g.cfg.DailyTokens = 0
	b, _ := newTestBilling(t, r.dir)
	r.g.billing = b
	r.g.signup = NewSignup(r.s.keysPath, "")
	k, tok, err := CreateKey(r.s.keysPath, "anon", "")
	if err != nil {
		t.Fatal(err)
	}
	r.reread()
	return r, &fixture{t: t, gw: r.g, srv: r.srv, up: &fakeUpstream{}, dir: r.dir, key: tok, keyID: k.ID}
}

func TestNewKeyWithoutAllowance(t *testing.T) {
	r, f := zeroDaily(t)
	const oa = `{"model":"ring","messages":[{"role":"user","content":"hi"}],"max_tokens":8}`
	resp, body := f.do("POST", chatURL, oa, f.bearer())
	if resp.StatusCode != 402 || resp.Header.Get("Retry-After") != "" {
		t.Fatalf("%d retry %q %s", resp.StatusCode, resp.Header.Get("Retry-After"), body)
	}
	if typ, code := openAIError(t, body); typ != "insufficient_quota" || code != "insufficient_balance" {
		t.Errorf("openai shape: %s", body)
	}
	for _, want := range []string{"no free tokens", "/billing/invoice", "https://bitllm.org/free/", "at least 0.1 ETH", "500 free tokens"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q: %s", want, body)
		}
	}
	for _, bad := range []string{"reset", "00:00 UTC.", "cap reached", "today"} {
		if strings.Contains(body, bad) {
			t.Errorf("says %q: %s", bad, body)
		}
	}
	resp, body = f.do("POST", msgURL, oa, f.xkey())
	if resp.StatusCode != 402 || anthropicError(t, body) != "billing_error" {
		t.Errorf("anthropic: %d %s", resp.StatusCode, body)
	}

	// A partner's model gives the same answer to such a key.
	resp, body = f.do("POST", chatURL, `{"model":"partner","max_tokens":8}`, f.bearer())
	if _, code := openAIError(t, body); resp.StatusCode != 402 || code != "insufficient_balance" || !strings.Contains(body, "bitllm.org/free") {
		t.Errorf("partner: %d %s", resp.StatusCode, body)
	}

	// The invoice request it names is one this gateway accepts.
	_, body = f.do("POST", chatURL, oa, f.bearer())
	var e struct{ Error struct{ Message string } }
	json.Unmarshal([]byte(body), &e)
	msg := e.Error.Message
	inv := msg[strings.Index(msg, "{") : strings.Index(msg, "}")+1]
	if resp, body = f.do("POST", "/billing/invoice", inv, f.bearer()); resp.StatusCode/100 != 2 {
		t.Errorf("invoice %s: %d %s", inv, resp.StatusCode, body)
	}

	// The offer is not advertised once it ended, or where there is none.
	r.w.Until = r.now.AddDate(0, 0, -1)
	if _, body = f.do("POST", chatURL, oa, f.bearer()); strings.Contains(body, "bitllm.org/free") {
		t.Errorf("ended offer: %s", body)
	}
	r.g.wallets = nil
	if _, body = f.do("POST", chatURL, oa, f.bearer()); strings.Contains(body, "bitllm.org/free") {
		t.Errorf("no offer: %s", body)
	}

	// A balance makes the same key work.
	b := r.g.billing
	b.mu.Lock()
	b.st.Balances[f.keyID] = 1_000_000
	b.mu.Unlock()
	if resp, body = f.do("POST", chatURL, oa, f.bearer()); resp.StatusCode != 200 {
		t.Errorf("prepaid: %d %s", resp.StatusCode, body)
	}
}

// A wallet's key keeps its allowance, and past it the answer is still the
// daily cap, which does reset.
func TestWalletKeyWhereNewKeysGetNothing(t *testing.T) {
	r, f := zeroDaily(t)
	code, m := r.wclaim(21)
	if code != 201 {
		t.Fatalf("claim: %d %v", code, m)
	}
	r.reread()
	h := hdr{"Authorization": "Bearer " + m["key"].(string)}
	if resp, body := f.do("POST", chatURL, `{"model":"ring","max_tokens":8}`, h); resp.StatusCode != 200 {
		t.Fatalf("free request: %d %s", resp.StatusCode, body)
	}
	r.g.ipUsage.Add(freeKey(m["id"].(string)), 500, 0)
	resp, body := f.do("POST", chatURL, `{"model":"ring","max_tokens":8}`, h)
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") == "" || !strings.Contains(body, "00:00 UTC") {
		t.Errorf("allowance used up: %d %s", resp.StatusCode, body)
	}
}

func TestTextsWithoutAllowance(t *testing.T) {
	r, f := zeroDaily(t)
	_, page := f.do("GET", "/", "", nil)
	for _, bad := range []string{"if you need more", "past the free allowance", "0 free tokens", "Prepay for more", "%!"} {
		if strings.Contains(strings.ReplaceAll(page, "500 free tokens", ""), bad) {
			t.Errorf("home says %q:\n%s", bad, page)
		}
	}
	for _, want := range []string{"no free tokens", "https://bitllm.org/free/", "3. Prepay (", "/billing/invoice"} {
		if !strings.Contains(page, want) {
			t.Errorf("home misses %q:\n%s", want, page)
		}
	}
	resp, body := f.do("POST", "/keys", "", nil)
	if resp.StatusCode != 201 || strings.Contains(body, "Past the free allowance") || !strings.Contains(body, "no free tokens") {
		t.Errorf("signup: %d %s", resp.StatusCode, body)
	}
	if resp, body = f.do("POST", "/keys", "", nil); resp.StatusCode != 429 || strings.Contains(body, "free allowance") {
		t.Errorf("second signup: %d %s", resp.StatusCode, body)
	}

	// Without billing nothing says to prepay.
	bl := r.g.billing
	r.g.billing = nil
	_, page = f.do("GET", "/", "", nil)
	_, body = f.do("POST", chatURL, `{"model":"ring"}`, f.bearer())
	if s := strings.ToLower(page + body); strings.Contains(s, "prepa") || strings.Contains(s, "step 3") {
		t.Errorf("no billing: %s %s", page, body)
	}
	r.g.billing = bl

	// With an allowance the texts stay as they were.
	r.g.cfg.DailyTokens = 1000
	_, page = f.do("GET", "/", "", nil)
	for _, want := range []string{"if you need more", "past the free allowance", "Each key has 1000 free tokens", "3. Prepay for more"} {
		if !strings.Contains(page, want) {
			t.Errorf("home with an allowance misses %q", want)
		}
	}
	r.g.signup.now = func() time.Time { return time.Now().Add(25 * time.Hour) } // this address may again
	if _, body = f.do("POST", "/keys", "", nil); !strings.Contains(body, "Past the free allowance") {
		t.Errorf("signup with an allowance: %s", body)
	}
}
