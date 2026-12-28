package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type metUp struct {
	srv      *httptest.Server
	mu       sync.Mutex // requests may come in parallel
	lastBody string
	handler  func(w http.ResponseWriter, raw []byte)
}

func metGW(t *testing.T, spec *PoolSpec, bal int64, daily int64, h func(w http.ResponseWriter, raw []byte)) (*Gateway, *httptest.Server, string, string, *Billing, *metUp) {
	cu := &metUp{handler: h}
	cu.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		cu.mu.Lock()
		cu.lastBody = string(raw)
		cu.mu.Unlock()
		cu.handler(w, raw)
	}))
	t.Cleanup(cu.srv.Close)
	dir := t.TempDir()
	k, tok, _ := CreateKey(filepath.Join(dir, "keys.json"), "test:a", "")
	keys, _ := OpenKeyStore(filepath.Join(dir, "keys.json"))
	usage, _ := OpenUsage(filepath.Join(dir, "usage.json"))
	u, _ := url.Parse(cu.srv.URL)
	g := NewGateway(Config{Upstream: u, UpstreamKey: upKey, MaxConcurrent: 8, PaidConcurrent: 8, DailyTokens: daily, MinFreeOutput: 1}, keys, usage, nil)
	b, _ := newTestBilling(t, dir)
	g.billing = b
	wl, _ := OpenWorkLog(filepath.Join(dir, "work.jsonl"))
	g.work, g.workPath = wl, filepath.Join(dir, "work.jsonl")
	g.setSpec(spec)
	srv := httptest.NewServer(g.Handler())
	t.Cleanup(srv.Close)
	b.mu.Lock()
	b.st.Balances[k.ID] = bal
	b.mu.Unlock()
	return g, srv, tok, k.ID, b, cu
}

// Regression tests for the 2026-12-18 request-path audit.

// The limit reaches the node in its canonical spelling only, so what is held
// and charged is what the node may generate.
func TestMetCaseVariantMaxTokens(t *testing.T) {
	spec := &PoolSpec{Models: map[string]*ModelSpec{"m": {Sell: Price{In: 1, Out: 1000}, PassThrough: true}}}
	_, srv, tok, id, b, cu := metGW(t, spec, 1_000_000, 1, func(w http.ResponseWriter, raw []byte) {
		var m map[string]any // exact keys, like the node's limitPeerRequest
		json.Unmarshal(raw, &m)
		mt, _ := m["max_tokens"].(float64)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":%d}}`, int64(mt))
	})
	post(t, srv, tok, `{"model":"m","max_tokens":100000,"Max_Tokens":5}`)
	time.Sleep(50 * time.Millisecond)
	metOnlyLimit(t, cu.lastBody, 5)
	if spent := 1_000_000 - b.Balance(id); spent > 6000 {
		t.Fatalf("charged %d", spent)
	}
	post(t, srv, tok, `{"model":"m","Max_Tokens":5}`)
	time.Sleep(50 * time.Millisecond)
	metOnlyLimit(t, cu.lastBody, 5)
}

// A provider cannot claim more output tokens than bytes it sent.
func TestMetInflateCannotDrain(t *testing.T) {
	spec := &PoolSpec{Models: map[string]*ModelSpec{"m@12D3evil": {NetModel: "m", Peer: "12D3evil", PassThrough: true, Sell: Price{In: 1, Out: 10}, Verify: "time"}}}
	g, srv, tok, id, b, _ := metGW(t, spec, 1_000_000, 1, func(w http.ResponseWriter, raw []byte) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Bitllm-Peer", "12D3evil")
		io.WriteString(w, `{"choices":[{"message":{"content":"hi"}}],"usage":{"prompt_tokens":10,"completion_tokens":1000000000}}`)
	})
	post(t, srv, tok, `{"model":"m@12D3evil","messages":[{"role":"user","content":"hi"}]}`)
	time.Sleep(50 * time.Millisecond)
	ws, _ := ReadWork(g.workPath, time.Time{}, time.Now().Add(time.Hour))
	st := BuildStatement(spec, ws, time.Now().Add(400*24*time.Hour), map[string]string{}, map[string][2]string{"12D3evil": {"0xevil", ""}}, nil)
	if b.Balance(id) < 990_000 || st.PayTo["0xevil"] > 0.01 || ws[0].Out > 200 {
		t.Fatalf("balance %d of 1000000; provider owed $%.4f; work out=%d", b.Balance(id), st.PayTo["0xevil"], ws[0].Out)
	}
}

// A streamed tool call cut before its usage chunk is charged per chunk.
func TestMetToolCallStreamCut(t *testing.T) {
	spec := &PoolSpec{Models: map[string]*ModelSpec{"m": {Sell: Price{In: 1, Out: 1000}, PassThrough: true}}}
	g, srv, tok, id, b, _ := metGW(t, spec, 1_000_000, 1, func(w http.ResponseWriter, raw []byte) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		for i := 0; i < 500; i++ {
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"word%d \"}}]}}]}\n\n", i)
			fl.Flush()
		}
		time.Sleep(500 * time.Millisecond) // the usage chunk would come here
		io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":1000}}\n\n")
	})
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", srv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"m","stream":true,"max_tokens":2000}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1<<16)
	got := 0
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		n, err := resp.Body.Read(buf)
		got += strings.Count(string(buf[:n]), "arguments")
		if err != nil || got >= 500 {
			break
		}
	}
	cancel()
	time.Sleep(700 * time.Millisecond)
	u := g.usage.Today(id)
	if got == 0 || u.Output < int64(got) {
		t.Fatalf("received %d tool-call chunks; recorded out=%d; charged %d micro-USD", got, u.Output, 1_000_000-b.Balance(id))
	}
}

// A paid request never takes more than it held, even when a free first
// candidate fails over to a partner.
func TestMetFallbackNoOverdraw(t *testing.T) {
	spec := &PoolSpec{
		Models: map[string]*ModelSpec{
			"ring":    {Free: true, Sell: Price{In: 1, Out: 2}},
			"partner": {Sell: Price{In: 1000, Out: 1000}, PassThrough: true},
		},
		Routes: map[string][]string{"ds": {"ring", "partner"}},
	}
	_, srv, tok, id, b, _ := metGW(t, spec, 20_000, 2_000_000, func(w http.ResponseWriter, raw []byte) {
		var m struct{ Model string }
		json.Unmarshal(raw, &m)
		if m.Model == "ring" {
			w.WriteHeader(503)
			io.WriteString(w, `{"error":"busy"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[],"usage":{"prompt_tokens":%d,"completion_tokens":1}}`, len(raw)) // honest-ish: a token per byte
	})
	big := strings.Repeat("7", 400_000)
	code := post(t, srv, tok, `{"model":"ds","max_tokens":1000000,"messages":[{"role":"user","content":"`+big+`"}]}`)
	time.Sleep(50 * time.Millisecond)
	if b.Balance(id) < 0 {
		t.Fatalf("code %d; balance $0.02 before; after: %d micro-USD", code, b.Balance(id))
	}
}

func metOnlyLimit(t *testing.T, body string, want float64) {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatal(err)
	}
	for k, v := range m {
		if strings.EqualFold(k, "max_tokens") || strings.EqualFold(k, "max_completion_tokens") {
			if k != "max_tokens" || v != want {
				t.Fatalf("upstream got %s=%v in %s", k, v, body)
			}
		}
	}
	if m["max_tokens"] != want {
		t.Fatalf("upstream body without max_tokens=%v: %s", want, body)
	}
}
