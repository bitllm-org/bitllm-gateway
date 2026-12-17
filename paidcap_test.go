// Paid requests cannot cost more than they hold, whatever the serving node reports (from the payment audit, 12-17).
package main

import (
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

// upstream that "uses" the whole output limit, times n, after a barrier.
func greedyGateway(t *testing.T, barrier chan struct{}) (*Gateway, *httptest.Server, string, string, *Billing) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			MaxTokens int64 `json:"max_tokens"`
			N         int64 `json:"n"`
		}
		json.Unmarshal(raw, &req)
		if req.N == 0 {
			req.N = 1
		}
		if barrier != nil {
			time.Sleep(300 * time.Millisecond)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":%d}}`, req.MaxTokens*req.N)
	}))
	t.Cleanup(up.Close)
	dir := t.TempDir()
	k, tok, _ := CreateKey(filepath.Join(dir, "keys.json"), "test:a", "")
	keys, _ := OpenKeyStore(filepath.Join(dir, "keys.json"))
	usage, _ := OpenUsage(filepath.Join(dir, "usage.json"))
	u, _ := url.Parse(up.URL)
	g := NewGateway(Config{Upstream: u, UpstreamKey: upKey, MaxConcurrent: 8, PaidConcurrent: 8, DailyTokens: 1, MinFreeOutput: 1}, keys, usage, nil)
	b, _ := newTestBilling(t, dir)
	g.billing = b
	srv := httptest.NewServer(g.Handler())
	t.Cleanup(srv.Close)
	b.mu.Lock()
	b.st.Balances[k.ID] = 1_000_000 // $1
	b.mu.Unlock()
	return g, srv, tok, k.ID, b
}

func post(t *testing.T, srv *httptest.Server, tok, body string) int {
	req, _ := http.NewRequest("POST", srv.URL+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

func TestPaidConcurrentOverspend(t *testing.T) {
	barrier := make(chan struct{})
	_, srv, tok, id, b := greedyGateway(t, barrier)
	var wg sync.WaitGroup
	codes := make([]int, 8)
	for i := range 8 {
		wg.Add(1)
		go func() { defer wg.Done(); codes[i] = post(t, srv, tok, `{"model":"good"}`) }()
	}
	wg.Wait()
	if bal := b.Balance(id); bal < 0 {
		t.Fatalf("parallel requests overdrew: codes %v, balance %d", codes, bal)
	}
	if b.Balance(id) < -100_000 {
		t.Errorf("overspent: balance %d", b.Balance(id))
	}
}

func TestPaidNChoices(t *testing.T) {
	_, srv, tok, id, b := greedyGateway(t, nil)
	code := post(t, srv, tok, `{"model":"good","n":20}`)
	if bal := b.Balance(id); bal < 0 {
		t.Fatalf("n multiplied the cost past the balance: code %d, balance %d", code, bal)
	}
	if b.Balance(id) < -100_000 {
		t.Errorf("one request with n=20 overspent: balance %d", b.Balance(id))
	}
}

// A provider's node reports whatever usage it likes; the charge is not capped
// by the hold and the work log pays the provider for the reported count.
func TestPaidInflatedUsagePaysProvider(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Bitllm-Peer", "12D3evil")
		io.WriteString(w, `{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":1000000000}}`)
	}))
	defer up.Close()
	dir := t.TempDir()
	k, tok, _ := CreateKey(filepath.Join(dir, "keys.json"), "test:a", "")
	keys, _ := OpenKeyStore(filepath.Join(dir, "keys.json"))
	usage, _ := OpenUsage(filepath.Join(dir, "usage.json"))
	u, _ := url.Parse(up.URL)
	g := NewGateway(Config{Upstream: u, UpstreamKey: upKey, MaxConcurrent: 8, PaidConcurrent: 8, DailyTokens: 1, MinFreeOutput: 1}, keys, usage, nil)
	b, _ := newTestBilling(t, dir)
	g.billing = b
	wl, _ := OpenWorkLog(filepath.Join(dir, "work.jsonl"))
	g.work, g.workPath = wl, filepath.Join(dir, "work.jsonl")
	spec := &PoolSpec{Models: map[string]*ModelSpec{"m@12D3evil": {NetModel: "m", Peer: "12D3evil", PassThrough: true, Sell: Price{In: 1, Out: 1000}, Verify: "time"}}}
	g.setSpec(spec)
	srv := httptest.NewServer(g.Handler())
	defer srv.Close()
	b.mu.Lock()
	b.st.Balances[k.ID] = 1_000_000 // $1
	b.mu.Unlock()
	code := post(t, srv, tok, `{"model":"m@12D3evil","max_tokens":5}`)
	time.Sleep(100 * time.Millisecond)
	ws, _ := ReadWork(g.workPath, time.Time{}, time.Now().Add(time.Hour))
	st := BuildStatement(spec, ws, time.Now().Add(400*24*time.Hour), map[string]string{}, map[string][2]string{"12D3evil": {"0xevil", ""}}, nil)
	if b.Balance(k.ID) < 0 || st.PayTo["0xevil"] > 0.01 {
		t.Fatalf("reported usage beyond the hold was paid: code %d balance %d, statement pays %v", code, b.Balance(k.ID), st.PayTo)
	}
	if st.PayTo["0xevil"] > 1 {
		t.Errorf("$1 prepaid, max_tokens 5, provider owed $%.0f", st.PayTo["0xevil"])
	}
}
