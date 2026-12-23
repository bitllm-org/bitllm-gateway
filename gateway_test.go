package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func init() { logger = slog.New(slog.NewJSONHandler(io.Discard, nil)) }

const upKey = "upstream-secret"

// fakeUpstream mimics a node gateway: it insists on the upstream key and a
// local Host, and answers by path and the request's stream flag.
type fakeUpstream struct {
	*httptest.Server
	mu       sync.Mutex
	lastAuth string
	lastXKey string
	hits     atomic.Int32
	// hold, when set, blocks each completion until it is closed or the
	// request is cancelled; canceled is signalled on cancellation.
	hold      chan struct{}
	canceled  chan struct{}
	release   chan struct{} // streaming: second chunk waits for this
	noUsage   bool
	failWith  int    // answer completions with this status and the node's "no peer" text
	failBody  string // or this body
	failModel string // only for this model ("" = all)
	lastBody  string // the last completion request body received
	lastModel string
	lastPeer  string              // X-Bitllm-Ask-Peer of the last completion
	peers     map[string][]string // /v1/models?peers=1: model -> serving nodes
}

func newFakeUpstream(t *testing.T) *fakeUpstream {
	f := &fakeUpstream{}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeUpstream) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.lastAuth, f.lastXKey = r.Header.Get("Authorization"), r.Header.Get("x-api-key")
	f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+upKey {
		http.Error(w, `{"error":{"message":"bad key"}}`, 401)
		return
	}
	if !strings.HasPrefix(r.Host, "127.0.0.1") {
		http.Error(w, `{"error":{"message":"non-local host"}}`, 403)
		return
	}
	if r.URL.Path == "/v1/models" && r.URL.Query().Get("peers") == "1" {
		var data []map[string]any
		for m, ps := range f.peers {
			data = append(data, map[string]any{"id": m, "peers": ps})
		}
		json.NewEncoder(w).Encode(map[string]any{"data": data})
		return
	}
	if r.URL.Path == "/v1/models" {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"object":"list","data":[{"id":"good","object":"model"},{"id":"busy-one","object":"model"},{"id":"broken","object":"model"},{"id":"tee/secret","object":"model"}]}`)
		return
	}
	f.hits.Add(1)
	raw, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(strings.NewReader(string(raw)))
	var peek struct {
		Model string `json:"model"`
	}
	json.Unmarshal(raw, &peek)
	f.mu.Lock()
	f.lastBody, f.lastModel, f.lastPeer = string(raw), peek.Model, r.Header.Get("X-Bitllm-Ask-Peer")
	f.mu.Unlock()
	if f.failWith != 0 && (f.failModel == "" || f.failModel == peek.Model) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(f.failWith)
		if f.failBody != "" {
			io.WriteString(w, f.failBody)
		} else {
			io.WriteString(w, `{"error":{"message":"no peer serves model good; see GET /v1/models. To see which models answer now, run: bitllm models --test"}}`)
		}
		return
	}
	var req struct {
		Stream bool `json:"stream"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	if f.hold != nil {
		select {
		case <-f.hold:
		case <-r.Context().Done():
			if f.canceled != nil {
				f.canceled <- struct{}{}
			}
			return
		}
	}
	anth := r.URL.Path == "/v1/messages"
	if !req.Stream {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case f.noUsage:
			io.WriteString(w, `{"choices":[{"message":{"content":"0123456789012345678901234567890123456789"}}]}`)
		case anth:
			io.WriteString(w, `{"id":"msg_1","type":"message","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":11,"cache_read_input_tokens":4,"output_tokens":7}}`)
		default:
			io.WriteString(w, `{"id":"c1","choices":[{"message":{"content":"hi"}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
		}
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Bitllm-Peer", "12D3KooWprovider")
	fl := w.(http.Flusher)
	send := func(s string) { io.WriteString(w, s); fl.Flush() }
	if anth {
		send("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"usage\":{\"input_tokens\":21,\"output_tokens\":1}}}\n\n")
		f.wait(r)
		send("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\n")
		send("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}\n\n")
		send("event: message_delta\r\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":9}}\r\n\r\n")
		send("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		return
	}
	send("data: {\"choices\":[{\"delta\":{\"content\":\"he\"}}]}\n\n")
	f.wait(r)
	send("data: {\"choices\":[{\"delta\":{\"content\":\"llo\"}}]}\n\n")
	// usage chunk split across two writes, as TCP may deliver it
	io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":")
	fl.Flush()
	send("30,\"completion_tokens\":12,\"total_tokens\":42}}\n\ndata: [DONE]\n\n")
}

func (f *fakeUpstream) wait(r *http.Request) {
	if f.release == nil {
		return
	}
	select {
	case <-f.release:
	case <-r.Context().Done():
	}
}

type fixture struct {
	t     *testing.T
	up    *fakeUpstream
	gw    *Gateway
	srv   *httptest.Server
	dir   string
	key   string
	keyID string
}

func newFixture(t *testing.T, cfg Config, probes *Probes) *fixture {
	t.Helper()
	up := newFakeUpstream(t)
	dir := t.TempDir()
	k, tok, err := CreateKey(filepath.Join(dir, "keys.json"), "test:alice", "")
	if err != nil {
		t.Fatal(err)
	}
	keys, err := OpenKeyStore(filepath.Join(dir, "keys.json"))
	if err != nil {
		t.Fatal(err)
	}
	usage, _ := OpenUsage(filepath.Join(dir, "usage.json"))
	u, _ := url.Parse(up.URL)
	cfg.Upstream, cfg.UpstreamKey = u, upKey
	if cfg.MaxConcurrent == 0 {
		cfg.MaxConcurrent = 2
	}
	if cfg.DailyTokens == 0 {
		cfg.DailyTokens = 2_000_000
	}
	if cfg.MinFreeOutput == 0 {
		cfg.MinFreeOutput = 1 // tests use tiny daily caps
	}
	g := NewGateway(cfg, keys, usage, probes)
	srv := httptest.NewServer(g.Handler())
	t.Cleanup(srv.Close)
	return &fixture{t: t, up: up, gw: g, srv: srv, dir: dir, key: tok, keyID: k.ID}
}

type hdr map[string]string

func (f *fixture) do(method, path, body string, h hdr) (*http.Response, string) {
	f.t.Helper()
	req, _ := http.NewRequest(method, f.srv.URL+path, strings.NewReader(body))
	for k, v := range h {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	f.idle()
	return resp, string(b)
}

// idle waits until no request of the fixture's key is in flight: the client
// can have the whole body before the handler has recorded the usage.
func (f *fixture) idle() {
	if f.up.hold != nil {
		return // concurrency tests hold requests on purpose
	}
	for range 200 {
		f.gw.mu.Lock()
		n := len(f.gw.inflight)
		f.gw.mu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	f.t.Fatal("requests still in flight")
}

func (f *fixture) bearer() hdr { return hdr{"Authorization": "Bearer " + f.key} }
func (f *fixture) xkey() hdr   { return hdr{"x-api-key": f.key, "anthropic-version": "2023-06-01"} }

const (
	oaBody  = `{"model":"good","messages":[{"role":"user","content":"hi"}],"max_tokens":8}`
	oaSSE   = `{"model":"good","stream":true,"messages":[{"role":"user","content":"hi"}],"max_tokens":8}`
	anBody  = `{"model":"good","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`
	anSSE   = `{"model":"good","stream":true,"max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`
	chatURL = "/v1/chat/completions"
	msgURL  = "/v1/messages"
)

// openAIError and anthropicError assert the body's shape and return the type.
func openAIError(t *testing.T, body string) (typ, code string) {
	t.Helper()
	var e struct {
		Type  *string `json:"type"`
		Error struct {
			Message string  `json:"message"`
			Type    string  `json:"type"`
			Code    *string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &e); err != nil || e.Error.Message == "" || e.Type != nil {
		t.Fatalf("not an OpenAI error: %s", body)
	}
	if e.Error.Code != nil {
		code = *e.Error.Code
	}
	return e.Error.Type, code
}

func anthropicError(t *testing.T, body string) string {
	t.Helper()
	var e struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &e); err != nil || e.Type != "error" || e.Error.Message == "" {
		t.Fatalf("not an Anthropic error: %s", body)
	}
	return e.Error.Type
}

func TestAuth(t *testing.T) {
	f := newFixture(t, Config{}, nil)

	resp, body := f.do("POST", chatURL, oaBody, nil)
	if resp.StatusCode != 401 {
		t.Fatalf("no key: %d", resp.StatusCode)
	}
	if typ, code := openAIError(t, body); code != "invalid_api_key" || typ != "invalid_request_error" {
		t.Fatalf("openai 401 shape: %s", body)
	}
	resp, body = f.do("POST", msgURL, anBody, hdr{"x-api-key": "sk-bitllm-wrong"})
	if resp.StatusCode != 401 || anthropicError(t, body) != "authentication_error" {
		t.Fatalf("anthropic 401: %d %s", resp.StatusCode, body)
	}
	if f.up.hits.Load() != 0 {
		t.Fatal("unauthenticated request reached upstream")
	}

	// Both headers work, on both APIs, and the user key never goes upstream.
	for _, c := range []struct {
		path, body string
		h          hdr
	}{
		{chatURL, oaBody, f.bearer()}, {chatURL, oaBody, hdr{"x-api-key": f.key}},
		{msgURL, anBody, f.bearer()}, {msgURL, anBody, f.xkey()},
		{msgURL, anBody, hdr{"Authorization": "Bearer junk", "x-api-key": f.key}},
	} {
		resp, body := f.do("POST", c.path, c.body, c.h)
		if resp.StatusCode != 200 {
			t.Fatalf("%s %v: %d %s", c.path, c.h, resp.StatusCode, body)
		}
		f.up.mu.Lock()
		if f.up.lastAuth != "Bearer "+upKey || f.up.lastXKey != "" {
			t.Fatalf("upstream saw auth %q x-api-key %q", f.up.lastAuth, f.up.lastXKey)
		}
		f.up.mu.Unlock()
	}

	// Revocation is picked up from the file without a restart.
	if err := RevokeKey(filepath.Join(f.dir, "keys.json"), f.keyID, whyAbuse); err != nil {
		t.Fatal(err)
	}
	f.gw.auth.(*KeyStore).checked = time.Time{}
	if resp, _ := f.do("POST", chatURL, oaBody, f.bearer()); resp.StatusCode != 401 {
		t.Fatalf("revoked key: %d", resp.StatusCode)
	}
}

func TestOnlyAPIRoutes(t *testing.T) {
	f := newFixture(t, Config{}, nil)
	// "/" is the gateway's own usage page, never the node's dashboard.
	hits := f.up.hits.Load()
	if resp, body := f.do("GET", "/", "", nil); resp.StatusCode != 200 || !strings.Contains(body, "POST") ||
		!strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") || f.up.hits.Load() != hits {
		t.Fatalf("/: %d %q", resp.StatusCode, body)
	}
	for _, p := range []string{"/index.html", "/account", "/members", "/credits", "/v1/foo"} {
		resp, body := f.do("GET", p, "", f.bearer())
		if resp.StatusCode != 404 {
			t.Fatalf("%s: %d", p, resp.StatusCode)
		}
		openAIError(t, body)
	}
	resp, body := f.do("GET", chatURL, "", f.bearer())
	if resp.StatusCode != 405 {
		t.Fatalf("GET chat: %d %s", resp.StatusCode, body)
	}
	resp, body = f.do("POST", chatURL, "not json", f.bearer())
	if resp.StatusCode != 400 {
		t.Fatalf("bad json: %d", resp.StatusCode)
	}
	resp, body = f.do("POST", msgURL, `{"model":"tee/secret","max_tokens":1,"messages":[]}`, f.xkey())
	if resp.StatusCode != 400 || anthropicError(t, body) != "invalid_request_error" {
		t.Fatalf("tee model: %d %s", resp.StatusCode, body)
	}
}

func TestUsageCounting(t *testing.T) {
	cases := []struct {
		name, path, body string
		in, out          int64
	}{
		{"openai", chatURL, oaBody, 10, 5},
		{"openai-stream", chatURL, oaSSE, 30, 12},
		{"anthropic", msgURL, anBody, 15, 7},
		{"anthropic-stream", msgURL, anSSE, 21, 9},
		{"completions", "/v1/completions", `{"model":"good","prompt":"x"}`, 10, 5},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, Config{}, nil)
			resp, body := f.do("POST", c.path, c.body, f.bearer())
			if resp.StatusCode != 200 {
				t.Fatalf("%d %s", resp.StatusCode, body)
			}
			if strings.Contains(c.body, "stream") && !strings.Contains(body, "data:") {
				t.Fatalf("stream body mangled: %s", body)
			}
			got := f.gw.usage.Today(f.keyID)
			if got.Input != c.in || got.Output != c.out || got.Requests != 1 {
				t.Fatalf("usage %+v, want in %d out %d", got, c.in, c.out)
			}
		})
	}
}

func TestUsageEstimatedWhenMissing(t *testing.T) {
	f := newFixture(t, Config{}, nil)
	f.up.noUsage = true
	resp, body := f.do("POST", chatURL, oaBody, f.bearer())
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	if got := f.gw.usage.Today(f.keyID); got.Output != int64(len(body)/4) || got.Output == 0 {
		t.Fatalf("estimate %+v for %d bytes", got, len(body))
	}
}

// The first SSE chunk must reach the client while upstream is still holding
// the rest: the proxy does not buffer.
func TestStreamingNotBuffered(t *testing.T) {
	for _, c := range []struct{ path, body string }{{chatURL, oaSSE}, {msgURL, anSSE}} {
		f := newFixture(t, Config{}, nil)
		f.up.release = make(chan struct{})
		req, _ := http.NewRequest("POST", f.srv.URL+c.path, strings.NewReader(c.body))
		req.Header.Set("Authorization", "Bearer "+f.key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
			t.Fatalf("content type %q", ct)
		}
		got := make(chan string, 1)
		go func() {
			line, _ := bufio.NewReader(resp.Body).ReadString('\n')
			got <- line
		}()
		select {
		case line := <-got:
			if !strings.HasPrefix(line, "data:") && !strings.HasPrefix(line, "event:") {
				t.Fatalf("first line %q", line)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s: first chunk held back", c.path)
		}
		close(f.up.release)
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
}

func TestClientCancellation(t *testing.T) {
	f := newFixture(t, Config{}, nil)
	f.up.release = make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", f.srv.URL+chatURL, strings.NewReader(oaSSE))
	req.Header.Set("Authorization", "Bearer "+f.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	bufio.NewReader(resp.Body).ReadString('\n')
	cancel()
	resp.Body.Close()
	// The slot is freed once the proxy sees the cancel; poll for it.
	deadline := time.Now().Add(3 * time.Second)
	for {
		f.gw.mu.Lock()
		n := f.gw.inflight[f.keyID]
		f.gw.mu.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("slot not released after client cancel")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Cancellation must also reach the upstream while it is still working.
	f2 := newFixture(t, Config{}, nil)
	f2.up.hold, f2.up.canceled = make(chan struct{}), make(chan struct{}, 1)
	ctx2, cancel2 := context.WithCancel(context.Background())
	req2, _ := http.NewRequestWithContext(ctx2, "POST", f2.srv.URL+chatURL, strings.NewReader(oaBody))
	req2.Header.Set("Authorization", "Bearer "+f2.key)
	go func() { time.Sleep(200 * time.Millisecond); cancel2() }()
	http.DefaultClient.Do(req2)
	select {
	case <-f2.up.canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream never saw the cancel")
	}
}

func TestDailyCap(t *testing.T) {
	f := newFixture(t, Config{DailyTokens: 20}, nil)
	if resp, _ := f.do("POST", chatURL, oaBody, f.bearer()); resp.StatusCode != 200 { // 15 tokens
		t.Fatal(resp.StatusCode)
	}
	// 5 free tokens left, and this request's input alone is estimated larger:
	// refused before it reaches the upstream, so the cap is not overrun.
	if resp, body := f.do("POST", msgURL, anBody, f.xkey()); resp.StatusCode != 429 || !strings.Contains(body, "does not fit in the 5 free tokens") {
		t.Fatalf("over-size request: %d %s", resp.StatusCode, body)
	}
	resp, body := f.do("POST", chatURL, oaBody, f.bearer())
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("openai over cap: %d", resp.StatusCode)
	}
	if typ, code := openAIError(t, body); typ != "insufficient_quota" || code != "daily_token_cap" {
		t.Fatalf("openai quota shape: %s", body)
	}
	resp, body = f.do("POST", msgURL, anBody, f.xkey())
	if resp.StatusCode != 429 || anthropicError(t, body) != "rate_limit_error" {
		t.Fatalf("anthropic over cap: %d %s", resp.StatusCode, body)
	}
	if n := f.up.hits.Load(); n != 1 {
		t.Fatalf("upstream hits %d, want 1", n)
	}
	// Per-key override lifts the cap for that key only.
	editKeys(filepath.Join(f.dir, "keys.json"), func(kf *keyFile) error {
		kf.Keys[0].DailyTokens = 1000
		return nil
	})
	f.gw.auth.(*KeyStore).checked = time.Time{}
	os.Chtimes(filepath.Join(f.dir, "keys.json"), time.Now(), time.Now().Add(time.Second))
	if resp, _ := f.do("POST", chatURL, oaBody, f.bearer()); resp.StatusCode != 200 {
		t.Fatalf("override: %d", resp.StatusCode)
	}
}

func TestConcurrencyLimit(t *testing.T) {
	f := newFixture(t, Config{MaxConcurrent: 2}, nil)
	f.up.hold = make(chan struct{})
	var wg sync.WaitGroup
	codes := make(chan int, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, _ := f.do("POST", chatURL, oaBody, f.bearer())
			codes <- resp.StatusCode
		}()
	}
	for f.up.hits.Load() < 2 {
		time.Sleep(5 * time.Millisecond)
	}
	resp, body := f.do("POST", chatURL, oaBody, f.bearer())
	if resp.StatusCode != 429 {
		t.Fatalf("third concurrent: %d", resp.StatusCode)
	}
	if typ, code := openAIError(t, body); typ != "rate_limit_error" || code != "concurrency_limit" {
		t.Fatalf("shape: %s", body)
	}
	resp, body = f.do("POST", msgURL, anBody, f.xkey())
	if resp.StatusCode != 429 || anthropicError(t, body) != "rate_limit_error" {
		t.Fatalf("anthropic third: %d %s", resp.StatusCode, body)
	}
	// Another key is not affected.
	_, tok2, _ := CreateKey(filepath.Join(f.dir, "keys.json"), "test:bob", "")
	f.gw.auth.(*KeyStore).checked = time.Time{}
	os.Chtimes(filepath.Join(f.dir, "keys.json"), time.Now(), time.Now().Add(2*time.Second))
	go func() { time.Sleep(100 * time.Millisecond); close(f.up.hold) }()
	if resp, _ := f.do("POST", chatURL, oaBody, hdr{"Authorization": "Bearer " + tok2}); resp.StatusCode != 200 {
		t.Fatalf("other key: %d", resp.StatusCode)
	}
	wg.Wait()
	close(codes)
	for c := range codes {
		if c != 200 {
			t.Fatalf("held request: %d", c)
		}
	}
	if resp, _ := f.do("POST", chatURL, oaBody, f.bearer()); resp.StatusCode != 200 {
		t.Fatalf("after release: %d", resp.StatusCode)
	}
}

func modelIDs(t *testing.T, body string) []string {
	t.Helper()
	var d struct {
		Object string `json:"object"`
		Data   []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &d); err != nil || d.Object != "list" {
		t.Fatalf("models body: %s", body)
	}
	var ids []string
	for _, m := range d.Data {
		ids = append(ids, m.ID)
	}
	return ids
}

func TestModelFiltering(t *testing.T) {
	var netHits atomic.Int32
	var fail atomic.Bool
	net := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		netHits.Add(1)
		if fail.Load() {
			http.Error(w, "down", 500)
			return
		}
		io.WriteString(w, `{"models":[{"id":"good","probe":{"state":"ok"}},{"id":"busy-one","probe":{"state":"busy"}},
			{"id":"broken","probe":{"state":"failed"}},{"id":"tee/secret","probe":{"state":"ok"}}]}`)
	}))
	defer net.Close()

	f := newFixture(t, Config{}, NewProbes(net.URL, time.Minute))
	_, body := f.do("GET", "/v1/models", "", f.bearer())
	if got := fmt.Sprint(modelIDs(t, body)); got != "[good busy-one]" {
		t.Fatalf("filtered: %s", got)
	}
	f.do("GET", "/v1/models", "", f.xkey())
	if netHits.Load() != 1 {
		t.Fatalf("network.json not cached: %d fetches", netHits.Load())
	}
	// Public without a key; a wrong key is still refused.
	if resp, body := f.do("GET", "/v1/models", "", nil); resp.StatusCode != 200 || fmt.Sprint(modelIDs(t, body)) != "[good busy-one]" {
		t.Fatalf("models without key: %d %s", resp.StatusCode, body)
	}
	if resp, body := f.do("GET", "/v1/models", "", hdr{"Authorization": "Bearer nope"}); resp.StatusCode != 401 {
		t.Fatalf("models with a wrong key: %d", resp.StatusCode)
	} else {
		openAIError(t, body)
	}
	if resp, body := f.do("GET", "/v1/models", "", hdr{"x-api-key": "nope"}); resp.StatusCode != 401 ||
		anthropicError(t, body) != "authentication_error" {
		t.Fatalf("anthropic models 401: %s", body)
	}

	// network.json down: the upstream list unfiltered (tee/ still dropped).
	fail.Store(true)
	f2 := newFixture(t, Config{}, NewProbes(net.URL, time.Minute))
	_, body = f2.do("GET", "/v1/models", "", f2.bearer())
	if got := fmt.Sprint(modelIDs(t, body)); got != "[good busy-one broken]" {
		t.Fatalf("fallback: %s", got)
	}
}

func TestHealth(t *testing.T) {
	f := newFixture(t, Config{}, nil)
	resp, body := f.do("GET", "/healthz", "", nil)
	if resp.StatusCode != 200 || !strings.Contains(body, `"ok":true`) {
		t.Fatalf("health: %d %s", resp.StatusCode, body)
	}
	f.up.Close()
	f.gw.healthAt = time.Time{}
	resp, _ = f.do("GET", "/healthz", "", nil)
	if resp.StatusCode != 503 {
		t.Fatalf("health with upstream down: %d", resp.StatusCode)
	}
	resp, body = f.do("POST", msgURL, anBody, f.xkey())
	if resp.StatusCode != 502 || anthropicError(t, body) != "api_error" {
		t.Fatalf("upstream down: %d %s", resp.StatusCode, body)
	}
}

func TestKeysHashedAtRestAndUsagePersisted(t *testing.T) {
	f := newFixture(t, Config{}, nil)
	raw, _ := os.ReadFile(filepath.Join(f.dir, "keys.json"))
	if strings.Contains(string(raw), f.key) || !strings.Contains(string(raw), hashToken(f.key)) {
		t.Fatal("key file holds the plaintext token or lacks the hash")
	}
	if st, _ := os.Stat(filepath.Join(f.dir, "keys.json")); st.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode %v", st.Mode())
	}
	f.do("POST", chatURL, oaBody, f.bearer())
	if err := f.gw.usage.Flush(); err != nil {
		t.Fatal(err)
	}
	u, err := OpenUsage(filepath.Join(f.dir, "usage.json"))
	if err != nil {
		t.Fatal(err)
	}
	if c := u.Today(f.keyID); c.Total() != 15 || c.Requests != 1 {
		t.Fatalf("reloaded usage %+v", c)
	}
}

// The meter must survive arbitrary chunking of the stream.
func TestMeterByteAtATime(t *testing.T) {
	s := "event: message_start\r\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":5,\"cache_creation_input_tokens\":2}}}\r\n\r\n" +
		"data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":4}}"
	m := newMeter(io.NopCloser(strings.NewReader("")), true, nil)
	for i := range len(s) {
		m.feed([]byte{s[i]})
	}
	m.Close()
	if in, out, est := m.tokens(); in != 7 || out != 4 || est {
		t.Fatalf("got %d %d %v", in, out, est)
	}
}

func TestWorkLogRecordsProviderAndTiming(t *testing.T) {
	f := newFixture(t, Config{}, nil)
	wl, err := OpenWorkLog(filepath.Join(f.dir, "work.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	f.gw.work = wl
	f.up.release = make(chan struct{})
	go func() { time.Sleep(150 * time.Millisecond); close(f.up.release) }()
	resp, _ := f.do("POST", "/v1/chat/completions", `{"model":"good","stream":true}`, hdr{"Authorization": "Bearer " + f.key})
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	// non-streamed: no provider header from the fake, no timing
	f.do("POST", "/v1/chat/completions", `{"model":"good"}`, hdr{"Authorization": "Bearer " + f.key})
	ws, err := ReadWork(filepath.Join(f.dir, "work.jsonl"), time.Time{}, time.Now().Add(time.Hour))
	if err != nil || len(ws) != 2 {
		t.Fatalf("work lines %d, err %v", len(ws), err)
	}
	w := ws[0]
	if w.Provider != "12D3KooWprovider" || w.Model != "good" || w.In != 30 || w.Out != 12 || !w.Stream {
		t.Fatalf("bad work line %+v", w)
	}
	// first token came before the 150 ms pause, the rest after it
	if w.TTFTms > 100 || w.DurMS < 140 || w.TokS <= 0 {
		t.Fatalf("bad timing %+v", w)
	}
	if ws[1].Provider != "" || ws[1].TTFTms != 0 || ws[1].Stream {
		t.Fatalf("bad non-stream line %+v", ws[1])
	}
}

func TestSpecLimitsModels(t *testing.T) {
	f := newFixture(t, Config{}, nil)
	f.gw.setSpec(&PoolSpec{Models: map[string]*ModelSpec{"good": {Free: true}}})
	resp, body := f.do("GET", "/v1/models", "", f.bearer())
	if resp.StatusCode != 200 || !strings.Contains(body, `"good"`) || strings.Contains(body, "busy-one") {
		t.Fatalf("models %d %s", resp.StatusCode, body)
	}
	resp, body = f.do("POST", chatURL, `{"model":"broken"}`, f.bearer())
	if resp.StatusCode != 400 || !strings.Contains(body, "not offered by this pool") {
		t.Fatalf("non-standard model: %d %s", resp.StatusCode, body)
	}
	if resp, _ := f.do("POST", chatURL, `{"model":"good"}`, f.bearer()); resp.StatusCode != 200 {
		t.Fatalf("standard model: %d", resp.StatusCode)
	}
}
