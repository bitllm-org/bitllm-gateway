package main

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestPrivacyTexts(t *testing.T) {
	r, f := zeroDaily(t)
	get := func(p string) string {
		_, body := f.do("GET", p, "", nil)
		if strings.Contains(body, "%!") {
			t.Errorf("%s: bad format:\n%s", p, body)
		}
		return strings.Join(strings.Fields(body), " ")
	}
	for _, p := range []string{"/", "/wallets", "/stakers"} {
		page := get(p)
		for _, want := range []string{"only requests that run on the free tokens", "While a key has a balance, none of its requests are read", "a sentence on what it was about",
			"26,000 characters", "deleted after 30 days", "kept with no end date", "system logs from before 23 December 2026", "Cloudflare", "most of your requests", "Do not send secrets"} {
			if !strings.Contains(page, want) {
				t.Errorf("%s misses %q", p, want)
			}
		}
		if strings.Contains(page, "only when it finds some") || strings.Contains(page, "paid and free keys alike") || strings.Contains(page, "not deleted automatically") {
			t.Errorf("%s has the old claim", p)
		}
	}
	if home := get("/"); !strings.Contains(home, "Money on it can still be asked back") || !strings.Contains(home, "Any seller can report") {
		t.Errorf("home: %s", home)
	}
	// Without the offers nothing tags requests for the check.
	r.g.wallets, r.g.stakers = nil, nil
	if strings.Contains(get("/"), "automatic check") {
		t.Error("a check is described where there is none")
	}
}

func TestSecondSignupSaysWhen(t *testing.T) {
	r, f := zeroDaily(t)
	now := time.Now()
	r.g.signup.now = func() time.Time { return now }
	if resp, body := f.do("POST", "/keys", "", nil); resp.StatusCode != 201 {
		t.Fatal(body)
	}
	now = now.Add(5*time.Hour + 30*time.Minute)
	resp, body := f.do("POST", "/keys", "", nil)
	if s, _ := strconv.Atoi(resp.Header.Get("Retry-After")); resp.StatusCode != 429 || s != 18*3600+1800 {
		t.Errorf("%d retry %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	if typ, code := openAIError(t, body); typ != "rate_limit_error" || code != "signup_limit" || !strings.Contains(body, "18h30m") {
		t.Errorf("body: %s", body)
	}
	now = now.Add(18*time.Hour + 30*time.Minute)
	if resp, body := f.do("POST", "/keys", "", nil); resp.StatusCode != 201 {
		t.Errorf("when it said: %d %s", resp.StatusCode, body)
	}
}

func TestModelsSayWhoseTokensAreFree(t *testing.T) {
	r, _ := zeroDaily(t)
	models := func() []map[string]any {
		t.Helper()
		raw, err := r.g.addPricing([]byte(`{"data":[{"id":"ring"},{"id":"partner"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		var d struct{ Data []map[string]any }
		json.Unmarshal(raw, &d)
		if len(d.Data) < 2 {
			t.Fatalf("models: %s", raw)
		}
		return d.Data
	}
	for _, m := range models() {
		who, has := m["free_tokens_for"].(string)
		if free := m["free_tokens"].(bool); free != has {
			t.Errorf("%v: free_tokens %v, for %q", m["id"], free, who)
		} else if free && (!strings.Contains(who, "/free/") || !strings.Contains(who, "/stakers/")) {
			t.Errorf("for: %q", who)
		}
	}
	r.g.cfg.DailyTokens = 1000
	for _, m := range models() {
		if m["free_tokens_for"] != nil {
			t.Errorf("every key has an allowance: %v", m)
		}
	}
}

func TestModelsSayWhoReadsSealedText(t *testing.T) {
	r, _ := zeroDaily(t)
	r.g.setSpec(&PoolSpec{Models: map[string]*ModelSpec{"ring": {Free: true}, "tee/x": {Verify: "tee"}}})
	raw, err := r.g.addPricing([]byte(`{"data":[{"id":"ring"},{"id":"tee/x","privacy":"tee-e2ee"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	var d struct{ Data []map[string]any }
	json.Unmarshal(raw, &d)
	if d.Data[0]["privacy_note"] != nil || d.Data[1]["privacy"] != "tee-e2ee" || !strings.Contains(d.Data[1]["privacy_note"].(string), "this gateway") {
		t.Errorf("%s", raw)
	}
}
