package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The real chain configs (Arbitrum's overlap is larger than the window):
// the cursor must move on every round (re-review #1).
func TestCursorAdvancesWithRealConfigs(t *testing.T) {
	for _, c := range defaultChains {
		fc := &fakeChain{head: 1_000_000}
		srv := httptest.NewServer(http.HandlerFunc(fc.serve))
		c.RPC = srv.URL
		c.Token = "0xtoken"
		b, _ := OpenBilling(filepath.Join(t.TempDir(), "b.json"), testPayTo, []ChainCfg{c}, 1, 0.25, 4)
		b.scan(context.Background(), c)
		first := b.st.Cursor[c.Name]
		for range 3 {
			fc.head += 5000
			if err := b.scan(context.Background(), c); err != nil {
				t.Fatalf("%s: %v", c.Name, err)
			}
		}
		// one window per round at most, so it catches up over rounds
		if got := b.st.Cursor[c.Name]; got < first+3*maxWindow {
			t.Fatalf("%s: cursor %d after 3 rounds (start %d), want +%d", c.Name, got, first, 3*maxWindow)
		}
		srv.Close()
	}
}

// A free request's output limit is lowered to what is left, and parallel
// requests cannot both reserve the same tokens (re-review #2).
func TestAdmitFreeReservesOutput(t *testing.T) {
	f := newFixture(t, Config{DailyTokens: 1000, MinFreeOutput: 64}, nil)
	g := f.gw
	left, out, res, _ := g.admitFree("k", "ip:x", 1000, 100, 0, false)
	if left != 1000 || out != 900 || res != 1000 {
		t.Fatalf("no max_tokens: left %d out %d reserved %d", left, out, res)
	}
	if _, _, res2, _ := g.admitFree("k", "ip:x", 1000, 100, 0, false); res2 != 0 {
		t.Fatalf("second request got %d free tokens already reserved", res2)
	}
	g.unreserve("k", "ip:x", res)
	if _, out, res, _ := g.admitFree("k", "ip:x", 1000, 100, 200, false); out != 200 || res != 300 {
		t.Fatalf("max_tokens 200: out %d reserved %d", out, res)
	}
	b := setMaxTokens([]byte(`{"model":"m","max_completion_tokens":5000}`), true, 900)
	var m map[string]int64
	json.Unmarshal(b, &m)
	if m["max_completion_tokens"] != 900 {
		t.Fatalf("rewritten body %s", b)
	}
}

func TestAdminAuth(t *testing.T) {
	b, fc := newTestBilling(t, t.TempDir())
	fc.units = []int64{7_000_000}
	b.scan(context.Background(), b.chains["base"])
	tx := b.st.Unmatched[0].Tx
	h := b.AdminHandler("secret", func(id string) bool { return id == "k1" })
	do := func(tok, ctype, body string) int {
		req := httptest.NewRequest("POST", "/admin/assign", strings.NewReader(body))
		if tok != "" {
			req.Header.Set("X-Admin-Token", tok)
		}
		req.Header.Set("Content-Type", ctype)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr.Code
	}
	if c := do("", "application/json", `{"tx":"`+tx+`","key":"k1"}`); c != 401 {
		t.Fatalf("no token: %d", c)
	}
	if c := do("secret", "text/plain", `{"tx":"`+tx+`","key":"k1"}`); c != 415 {
		t.Fatalf("text/plain: %d", c)
	}
	if c := do("secret", "application/json", `{"tx":"`+tx+`","key":"nope"}`); c != 404 {
		t.Fatalf("unknown key: %d", c)
	}
	if c := do("secret", "application/json", `{"tx":"`+tx+`","key":"k1"}`); c != 200 || b.Balance("k1") != 7_000_000 {
		t.Fatalf("assign: %d %d", c, b.Balance("k1"))
	}
}

func TestAssignRefusesPaidTx(t *testing.T) {
	b, fc := newTestBilling(t, t.TempDir())
	inv, _ := b.NewInvoice("k1", "base", 5, "")
	fc.units = []int64{inv.Units}
	b.scan(context.Background(), b.chains["base"])
	b.st.Unmatched = append(b.st.Unmatched, Unmatched{Chain: "base", Tx: inv.PaidTx, Units: inv.Units})
	if _, err := b.Assign(inv.PaidTx, "k2"); err == nil {
		t.Fatal("a paid tx was assigned again")
	}
}

func TestSetMaxTokensCaseVariants(t *testing.T) {
	b := setMaxTokens([]byte(`{"model":"m","max_tokens":100000,"Max_Tokens":10,"MAX_COMPLETION_TOKENS":5}`), false, 500)
	var m map[string]any
	json.Unmarshal(b, &m)
	if len(m) != 2 || m["max_tokens"] != float64(500) {
		t.Fatalf("rewritten body %s", b)
	}
}

func TestTransferOlderThanInvoiceDoesNotPayIt(t *testing.T) {
	b, _ := newTestBilling(t, t.TempDir())
	inv, _ := b.NewInvoice("k1", "base", 5, "")
	b.mu.Lock()
	b.creditLocked("base", "", "0xold", "0xabc", inv.Units, inv.Created.Add(-time.Hour))
	b.mu.Unlock()
	if b.Balance("k1") != 0 || len(b.st.Unmatched) != 1 {
		t.Fatalf("an older transfer paid a newer invoice")
	}
}

func TestFriendlyUpstreamErrors(t *testing.T) {
	f := newFixture(t, Config{}, nil)
	f.up.failWith = 404
	resp, body := f.do("POST", chatURL, oaBody, f.bearer())
	if resp.StatusCode != 503 || strings.Contains(body, "bitllm models") || !strings.Contains(body, "temporarily unavailable") ||
		resp.Header.Get("Retry-After") == "" {
		t.Fatalf("openai: %d %s", resp.StatusCode, body)
	}
	resp, body = f.do("POST", msgURL, anBody, f.xkey())
	if resp.StatusCode != 503 || !strings.Contains(body, `"type":"error"`) || !strings.Contains(body, "nothing was charged") {
		t.Fatalf("anthropic: %d %s", resp.StatusCode, body)
	}
	if u := f.gw.usage.Today(f.keyID); u.Total() != 0 {
		t.Fatalf("an error was charged: %+v", u)
	}
	f.up.failWith = 400 // a context too long: passes through as the model's own answer
	f.up.failBody = `{"error":{"message":"This model's maximum context length is 1048576 tokens"}}`
	resp, _ = f.do("POST", chatURL, oaBody, f.bearer())
	if resp.StatusCode != 400 {
		t.Fatalf("400 rewritten: %d", resp.StatusCode)
	}
}
