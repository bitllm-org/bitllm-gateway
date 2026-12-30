package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func openSignup(t *testing.T, f *fixture) *Signup {
	t.Helper()
	f.gw.signup = NewSignup(filepath.Join(f.dir, "keys.json"), "X-Real-IP")
	return f.gw.signup
}

func askKey(f *fixture, ip string) (int, string) {
	resp, _ := f.do("POST", "/keys", "", hdr{"X-Real-IP": ip})
	return resp.StatusCode, resp.Header.Get("Retry-After")
}

// The clock is set while the gateway runs, then the gateway restarts.
func TestSignupClockSetThenRestart(t *testing.T) {
	f := newFixture(t, Config{}, nil)
	s := openSignup(t, f)
	s.now = func() time.Time { return stepped(time.Now().Add(-10*time.Minute), -48*time.Hour) }
	if c, _ := askKey(f, "203.0.113.7"); c != 201 {
		t.Fatal(c)
	}
	s.now = time.Now // the clock is right again, 10 minutes later
	for range 5 {
		s.tidy()
	}
	if c, _ := askKey(f, "203.0.113.7"); c != 429 {
		t.Fatal("same process:", c)
	}
	openSignup(t, f) // restart
	if c, _ := askKey(f, "203.0.113.7"); c != 429 {
		t.Errorf("the limit must hold across a restart: %d, want 429", c)
	}
}

// The clock was 20 h ahead at the signup and is then set right. 23 h after the
// signup the gateway restarts: 1 h is left, not 21 h.
func TestSignupWaitIsNeverLongerThanADay(t *testing.T) {
	f := newFixture(t, Config{}, nil)
	s := openSignup(t, f)
	s.now = func() time.Time { return stepped(time.Now().Add(-23*time.Hour), 20*time.Hour) }
	if c, _ := askKey(f, "203.0.113.7"); c != 201 {
		t.Fatal(c)
	}
	s.now = time.Now
	s.tidy()
	s = openSignup(t, f)
	c, left := askKey(f, "203.0.113.7")
	if c == 429 {
		if d, _ := time.ParseDuration(left + "s"); d > time.Hour+time.Minute {
			t.Errorf("23 h after its key the address must still wait %v: %v in all, want at most 24h", d, 23*time.Hour+d)
		}
	}
}

// The operator turns -signup off: the entries must still go after 24 hours.
func TestSignupEntriesGoWhenSignupIsOff(t *testing.T) {
	dir := t.TempDir()
	seen := filepath.Join(dir, "signup-seen.json")
	os.WriteFile(filepath.Join(dir, "signup.secret"), make([]byte, 32), 0o600)
	k := strings.Repeat("ab", 32)
	os.WriteFile(seen, []byte(`{"`+k+`": 1767225600000000000}`), 0o600) // 2026-01-01
	err := serve([]string{"-data", dir, "-listen", "256.0.0.1:1", "-network-json", "", "-upstream", "http://127.0.0.1:1"})
	t.Log("serve ended:", err)
	if b, _ := os.ReadFile(seen); strings.Contains(string(b), k) {
		t.Error("an address's entry from a year ago is still on disk after a start without -signup")
	}
}

// A data directory with [ ] in its name: the leftover of a save cut short is
// not found, and that of ANOTHER directory is deleted.
func TestSignupTidiesOnlyItsOwnDirectory(t *testing.T) {
	root := t.TempDir()
	mine, other := filepath.Join(root, "gw[12]"), filepath.Join(root, "gw1")
	os.Mkdir(mine, 0o700)
	os.Mkdir(other, 0o700)
	os.WriteFile(filepath.Join(mine, "signup-seen.json.tmp1"), []byte("{}"), 0o600)
	os.WriteFile(filepath.Join(other, "signup-seen.json.tmp1"), []byte("{}"), 0o600)
	NewSignup(filepath.Join(mine, "keys.json"), "")
	if _, err := os.Stat(filepath.Join(mine, "signup-seen.json.tmp1")); err == nil {
		t.Error("own leftover (addresses' HMACs) stays for ever")
	}
	if _, err := os.Stat(filepath.Join(other, "signup-seen.json.tmp1")); err != nil {
		t.Error("deleted a file of another directory")
	}
}

// Rule 2: the model moved, the speed shown and sorted by is the old host's.
// Real streamed requests: host A is quick, C slow, B (where x goes) unknown.
func TestMovedModelIsNotSortedByItsOldHost(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		wait := time.Millisecond
		if r.Header.Get("X-Bitllm-Ask-Peer") == "C" || r.Header.Get("X-Bitllm-Ask-Peer-Gw") == "C" {
			wait = 40 * time.Millisecond
		}
		for range 6 {
			io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hello \"}}]}\n\n")
			w.(http.Flusher).Flush()
			time.Sleep(wait)
		}
		io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":6}}\n\ndata: [DONE]\n\n")
	}))
	defer up.Close()
	spec := func(peer string) *PoolSpec {
		return &PoolSpec{Models: map[string]*ModelSpec{
			"x": {NetModel: "glm", Peer: peer, Brand: "x", Sell: Price{In: 1, Out: 1}},
			"y": {NetModel: "glm", Peer: "C", Brand: "y", Sell: Price{In: 1, Out: 1}}},
			Routes: map[string][]string{"glm": {"x", "y"}}}
	}
	f := newFixture(t, Config{}, nil)
	f.gw.cfg.Upstream, _ = url.Parse(up.URL)
	f.gw.proxy = NewGateway(f.gw.cfg, nil, nil, nil).proxy
	f.gw.billing, _ = newTestBilling(t, f.dir)
	f.gw.billing.st.Balances[f.keyID] = 1_000_000
	f.gw.setSpec(spec("A"))
	for _, m := range []string{"x", "y"} {
		if resp, body := f.do("POST", chatURL, `{"model":"`+m+`","stream":true,"max_tokens":50,"messages":[{"role":"user","content":"hi"}]}`, f.bearer()); resp.StatusCode != 200 {
			t.Fatal(resp.StatusCode, body)
		}
	}
	first := func() string {
		c, err := f.gw.candidates("glm", ProviderPrefs{Sort: "throughput"}, false)
		if err != nil {
			t.Fatal(err)
		}
		return c[0]
	}
	if first() != "x" {
		t.Fatal("setup: x on A is the quick one")
	}
	f.gw.setSpec(spec("B")) // nothing is known of B's speed
	if first() != "y" {
		t.Error("sort=throughput still prefers x for A's speed: it is on B now, which never answered")
	}
	b, _ := f.gw.addPricing([]byte(`{"data":[{"id":"x"}]}`))
	if strings.Contains(string(b), "throughput_tok_s") {
		t.Errorf("/v1/models shows A's speed for B: %s", b)
	}
}
