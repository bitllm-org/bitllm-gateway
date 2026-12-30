package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"
)

// captureLog collects the log until the returned function is called.
func captureLog(w io.Writer) (restore func()) {
	old := logger
	logger = slog.New(slog.NewTextHandler(w, nil))
	return func() { logger = old }
}

// signupRig starts gateways one after the other over one data directory.
type signupRig struct {
	t   *testing.T
	dir string
	g   *Gateway
	srv *httptest.Server
}

func newSignupRig(t *testing.T) *signupRig {
	r := &signupRig{t: t, dir: t.TempDir()}
	if _, _, err := CreateKey(r.keys(), "test:a", ""); err != nil {
		t.Fatal(err)
	}
	r.restart()
	return r
}

func (r *signupRig) keys() string { return filepath.Join(r.dir, "keys.json") }
func (r *signupRig) seen() string { return filepath.Join(r.dir, "signup-seen.json") }

func (r *signupRig) restart() {
	r.t.Helper()
	keys, err := OpenKeyStore(r.keys())
	if err != nil {
		r.t.Fatal(err)
	}
	usage, err := OpenUsage(filepath.Join(r.dir, "usage.json"))
	if err != nil {
		r.t.Fatal(err)
	}
	u, _ := url.Parse(newFakeUpstream(r.t).URL)
	r.g = NewGateway(Config{Upstream: u, UpstreamKey: upKey, MaxConcurrent: 2, DailyTokens: 1000, MinFreeOutput: 1}, keys, usage, nil)
	r.g.signup = NewSignup(r.keys(), "X-Real-IP")
	r.srv = httptest.NewServer(r.g.Handler())
	r.t.Cleanup(r.srv.Close)
}

func (r *signupRig) ask(ip string) *http.Response {
	r.t.Helper()
	req, _ := http.NewRequest("POST", r.srv.URL+"/keys", nil)
	req.Header.Set("X-Real-IP", ip)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp
}

func (r *signupRig) want(ip string, status int, when string) *http.Response {
	r.t.Helper()
	resp := r.ask(ip)
	if resp.StatusCode != status {
		r.t.Fatalf("%s: %s got %d, want %d", when, ip, resp.StatusCode, status)
	}
	return resp
}

func (r *signupRig) entries() map[string]int64 {
	r.t.Helper()
	b, err := os.ReadFile(r.seen())
	if err != nil {
		r.t.Fatal(err)
	}
	m := map[string]int64{}
	if err := json.Unmarshal(b, &m); err != nil {
		r.t.Fatal(err)
	}
	return m
}

func TestSignupLimitOutlivesRestart(t *testing.T) {
	r := newSignupRig(t)
	r.want("203.0.113.9", 201, "first")
	r.want("2001:db8:1:2::3", 201, "first over IPv6")
	r.restart()
	if s := r.want("203.0.113.9", 429, "after a restart").Header.Get("Retry-After"); s == "" || s == "0" {
		t.Errorf("Retry-After %q", s)
	}
	r.want("2001:db8:1:ffff::1", 429, "same /48 after a restart")
	r.want("203.0.113.10", 201, "another address")
	r.g.signup.now = func() time.Time { return time.Now().Add(24*time.Hour + time.Second) }
	r.want("203.0.113.9", 201, "a day later")
}

// What is stored cannot be traced to an address without the secret, which is
// in a file of its own that only the gateway's user can read.
func TestSignupStoreHoldsNoAddress(t *testing.T) {
	r := newSignupRig(t)
	const ip = "203.0.113.9"
	r.want(ip, 201, "first")
	b, _ := os.ReadFile(r.seen())
	if s := string(b); strings.Contains(s, ip) || strings.Contains(s, hashedBucket(ip)) {
		t.Fatalf("the address or its plain hash is stored: %s", s)
	}
	secret, err := os.ReadFile(filepath.Join(r.dir, "signup.secret"))
	if err != nil || len(secret) != 32 {
		t.Fatalf("secret: %d bytes, %v", len(secret), err)
	}
	for _, f := range []string{r.seen(), filepath.Join(r.dir, "signup.secret")} {
		if st, err := os.Stat(f); err != nil || st.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v", f, st.Mode(), err)
		}
	}
	other := newSignupRig(t)
	other.want(ip, 201, "elsewhere")
	for k := range r.entries() {
		if _, same := other.entries()[k]; same || len(k) != 64 {
			t.Errorf("entry %q is the same under another secret, or no HMAC-SHA256", k)
		}
	}
}

func TestSignupEntriesGoAfterADay(t *testing.T) {
	r := newSignupRig(t)
	r.want("203.0.113.9", 201, "first")
	start := time.Now()
	r.g.signup.now = func() time.Time { return start.Add(23 * time.Hour) }
	r.want("203.0.113.10", 201, "second")
	r.g.signup.tidy()
	if n := len(r.entries()); n != 2 {
		t.Fatalf("%d entries after 23 hours, want 2", n)
	}
	// Nobody signs up any more: they go all the same.
	r.g.signup.now = func() time.Time { return start.Add(24*time.Hour + time.Second) }
	r.g.signup.tidy()
	if n := len(r.entries()); n != 1 {
		t.Fatalf("%d entries after a day, want 1", n)
	}
	// Also what is too old when the gateway starts.
	old, _ := json.Marshal(map[string]int64{strings.Repeat("a", 64): start.Add(-25 * time.Hour).UnixNano()})
	os.WriteFile(r.seen(), old, 0o600)
	r.restart()
	if n := len(r.entries()); n != 0 {
		t.Fatalf("%d old entries after a start, want 0", n)
	}
}

// A clock that was ahead when an address signed up must not refuse it for
// longer than a day, nor keep its entry longer.
func TestSignupClockSetBack(t *testing.T) {
	r := newSignupRig(t)
	r.g.signup.now = func() time.Time { return time.Now().Add(1000 * time.Hour) }
	r.want("203.0.113.9", 201, "clock ahead")
	r.restart()
	r.want("203.0.113.9", 429, "clock right again")
	r.g.signup.now = func() time.Time { return time.Now().Add(24*time.Hour + time.Minute) }
	r.want("203.0.113.9", 201, "a day later")
}

// A store that cannot be used is no reason to refuse people or to hand out two
// keys: the gateway goes on from memory and says so.
func TestSignupStoreUnreadable(t *testing.T) {
	for name, spoil := range map[string]func(dir string){
		"garbage":       func(d string) { os.WriteFile(filepath.Join(d, "signup-seen.json"), []byte(`{"a":`), 0o600) },
		"null":          func(d string) { os.WriteFile(filepath.Join(d, "signup-seen.json"), []byte(`null`), 0o600) },
		"a directory":   func(d string) { os.MkdirAll(filepath.Join(d, "signup-seen.json", "x"), 0o700) },
		"short secret":  func(d string) { os.WriteFile(filepath.Join(d, "signup.secret"), []byte("x"), 0o600) },
		"secret is dir": func(d string) { os.MkdirAll(filepath.Join(d, "signup.secret", "x"), 0o700) },
	} {
		t.Run(name, func(t *testing.T) {
			r := &signupRig{t: t, dir: t.TempDir()}
			if _, _, err := CreateKey(r.keys(), "test:a", ""); err != nil {
				t.Fatal(err)
			}
			spoil(r.dir)
			var log strings.Builder
			restore := captureLog(&log)
			r.restart()
			r.want("203.0.113.9", 201, "first")
			r.want("203.0.113.9", 429, "again")
			r.want("203.0.113.10", 201, "another")
			restore()
			if name != "null" && !strings.Contains(log.String(), "ERROR") {
				t.Errorf("nothing said loudly: %s", log.String())
			}
			if strings.Contains(log.String(), "203.0.113") {
				t.Errorf("the log names an address: %s", log.String())
			}
			if name == "short secret" {
				if b, _ := os.ReadFile(filepath.Join(r.dir, "signup.secret")); string(b) != "x" {
					t.Error("a secret that could not be used was replaced")
				}
			}
		})
	}
}

// "Try again later" has to be true.
func TestSignupFailedKeyDoesNotCount(t *testing.T) {
	r := newSignupRig(t)
	good, _ := os.ReadFile(r.keys())
	os.WriteFile(r.keys(), []byte("{"), 0o600)
	r.want("203.0.113.9", 500, "keys.json broken")
	os.WriteFile(r.keys(), good, 0o600)
	r.want("203.0.113.9", 201, "repaired")
	r.want("203.0.113.9", 429, "again")
}

func TestSignupManyAtOnce(t *testing.T) {
	r := newSignupRig(t)
	got := make(chan int, 20)
	for range 20 {
		go func() { got <- r.ask("203.0.113.9").StatusCode }()
	}
	n := 0
	for range 20 {
		if <-got == 201 {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d keys for one address", n)
	}
}

// The pool moves a model to another of its hosts by saving pool.json. What the
// first host answered says nothing about the second.
func TestMovedModelIsJudgedByItsNewHost(t *testing.T) {
	specWith := func(peer string) *PoolSpec {
		return &PoolSpec{Trusted: []string{"A", "B"}, Models: map[string]*ModelSpec{
			"m": {NetModel: "m", Peer: peer, Brand: "ring", Sell: Price{In: 1, Out: 1}, WeightsSHA256: "h"}}}
	}
	for _, first := range []int{502, 200} {
		n := newHostNet(t, allFailed, specWith("A"))
		n.set("A", first, "m")
		n.set("B", 702-first, "m")
		now := time.Now()
		n.g.lookAtHosts(context.Background(), now)
		n.g.lookAtHosts(context.Background(), now.Add(time.Minute))
		if up := n.list(t) == "m"; up != (first == 200) {
			t.Fatalf("setup: A answers %d, listed %v", first, up)
		}
		n.g.setSpec(specWith("B"))
		if n.g.hostDown("m") {
			t.Error("B is down before it was asked")
		}
		n.g.lookAtHosts(context.Background(), now.Add(2*time.Minute))
		n.g.lookAtHosts(context.Background(), now.Add(3*time.Minute))
		if n.asked["B"] == 0 {
			t.Error("B was not asked")
		}
		if up := n.list(t) == "m"; up != (first != 200) {
			t.Errorf("B answers %d, listed %v", 702-first, up)
		}
	}
}

// A stream that ends early is charged by its text, whatever case its type is in.
func TestStreamTypeInAnyCaseIsMeteredAsStream(t *testing.T) {
	spec := &PoolSpec{Models: map[string]*ModelSpec{
		"m@12D3p": {NetModel: "m", Peer: "12D3p", PassThrough: true, Sell: Price{In: 1, Out: 100}, Verify: "time"},
	}}
	cut := strings.Repeat(delta("content", strings.Repeat("abcdef", 10)), 20)
	g, srv, tok, id, b, _ := metGW(t, spec, 1_000_000_000, 1, func(w http.ResponseWriter, raw []byte) {
		w.Header().Set("Content-Type", "Text/Event-Stream")
		w.Header().Set("X-Bitllm-Peer", "12D3p")
		io.WriteString(w, cut)
	})
	before := b.Balance(id)
	if code := post(t, srv, tok, `{"model":"m@12D3p","stream":true,"max_tokens":1000,"messages":[{"role":"user","content":"hi"}]}`); code != 200 {
		t.Fatalf("status %d", code)
	}
	var w Work
	for range 100 {
		if raw, _ := os.ReadFile(g.workPath); len(raw) > 0 {
			if ws, _ := ReadWork(g.workPath, time.Time{}, time.Now().Add(time.Hour)); len(ws) == 1 {
				w = ws[0]
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	charged := before - b.Balance(id)
	if w.Out != 200 || !w.Estimated || charged != w.In+100*200 {
		t.Fatalf("SSE with Content-Type %q: out %d, estimated %v, charged %d (in %d), want out 200 estimated true charged %d; work %+v",
			"Text/Event-Stream", w.Out, w.Estimated, charged, w.In, w.In+100*200, w)
	}
}

// stepped moves only the wall clock of t, as setting the clock does.
func stepped(t time.Time, d time.Duration) time.Time {
	p := (*struct {
		wall uint64
		ext  int64
		loc  *time.Location
	})(unsafe.Pointer(&t))
	if p.wall>>63 == 0 {
		panic("no monotonic reading")
	}
	p.wall += uint64(int64(d/time.Second)) << 30
	return t
}

// One key a day, by the time that really went by: whatever the clock is set to.
func TestSignupWhenTheClockIsSet(t *testing.T) {
	base := time.Now()
	const h = time.Hour
	for _, c := range []struct {
		name            string
		offFirst, later time.Duration // the clock's error at the first key and after
	}{
		{"right", 0, 0}, {"set ahead", 0, 25 * h}, {"was ahead", 48 * h, 0}, {"was behind", -72 * h, 0}, {"set back", 0, -72 * h},
	} {
		for _, restart := range []bool{false, true} {
			dir := t.TempDir()
			at := func(real, off time.Duration) func() time.Time {
				return func() time.Time { return stepped(base.Add(real), off) }
			}
			s := openSignupSeen(dir, at(0, c.offFirst))
			if w, _ := s.take("1.2.3.4"); w != 0 {
				t.Fatal("first key refused")
			}
			if restart { // while the clock is wrong; set right in the next process
				s = openSignupSeen(dir, at(time.Minute, c.offFirst))
			}
			s.now = at(23*h, c.later)
			if w, _ := s.take("1.2.3.4"); w <= 0 || w > signupEvery {
				t.Errorf("%s, restart %v: after 23 hours: wait %v", c.name, restart, w)
			}
			s.now = at(24*h+2*time.Minute, c.later)
			if w, _ := s.take("1.2.3.4"); w != 0 && !restart {
				t.Errorf("%s: after a day: wait %v", c.name, w)
			}
		}
	}
}

// Nothing about an address stays on disk for longer than a day.
func TestSignupLeavesNothingBehind(t *testing.T) {
	for name, spoil := range map[string]func(dir string, seen []byte){
		"a save cut short": func(d string, b []byte) { os.WriteFile(filepath.Join(d, "signup-seen.json.tmp12"), b, 0o600) },
		"half a file":      func(d string, b []byte) { os.WriteFile(filepath.Join(d, "signup-seen.json"), b[:len(b)-3], 0o600) },
		"no usable secret": func(d string, _ []byte) { os.WriteFile(filepath.Join(d, "signup.secret"), nil, 0o600) },
	} {
		t.Run(name, func(t *testing.T) {
			defer captureLog(io.Discard)()
			dir := t.TempDir()
			s := openSignupSeen(dir, time.Now)
			s.take("1.2.3.4")
			b, _ := os.ReadFile(filepath.Join(dir, "signup-seen.json"))
			var m map[string]int64
			if json.Unmarshal(b, &m); len(m) != 1 {
				t.Fatalf("%s", b)
			}
			spoil(dir, b)
			s = openSignupSeen(dir, time.Now)
			s.now = func() time.Time { return time.Now().Add(25 * time.Hour) }
			s.tidy()
			files, _ := filepath.Glob(filepath.Join(dir, "*"))
			for _, f := range files {
				b, _ := os.ReadFile(f)
				for k := range m {
					if strings.Contains(string(b), k) {
						t.Errorf("still in %s", f)
					}
				}
			}
		})
	}
}

// How often a host was asked today still counts when a model comes back to it.
func TestHostAskedCountSurvivesAMove(t *testing.T) {
	var b hostBook
	now := time.Date(2026, 12, 30, 0, 1, 0, 0, time.UTC)
	asked := 0
	for i := range 700 { // a day
		at := now.Add(time.Duration(i) * 2 * time.Minute)
		if i%4 == 3 {
			b.look(map[string]bool{"glm@B": true}, at)
			continue
		}
		if len(b.look(map[string]bool{"glm@A": true}, at)) > 0 {
			asked++
			b.asked("glm@A", at, nil)
		}
	}
	if asked > hostDaily {
		t.Errorf("asked %d times in a day, at most %d allowed", asked, hostDaily)
	}
	b.look(map[string]bool{}, now.Add(24*time.Hour))
	b.look(map[string]bool{}, now.Add(24*time.Hour))
	if len(b.m) != 0 {
		t.Errorf("%d hosts kept the next day", len(b.m))
	}
}

func TestEventStreamHeaders(t *testing.T) {
	for _, ct := range []string{"text/event-stream", "Text/Event-Stream", " TEXT/EVENT-STREAM; charset=utf-8", "text/event-stream charset=utf-8", "text/event-stream, text/event-stream"} {
		if !isEventStream(ct) {
			t.Errorf("%q is not taken for a stream", ct)
		}
	}
	for _, ct := range []string{"", "application/json", "text/plain; x=text/event-stream"} {
		if isEventStream(ct) {
			t.Errorf("%q is taken for a stream", ct)
		}
	}
}
