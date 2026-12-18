package main

import (
	"bufio"
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// A client that hangs up mid-stream is still charged for what it received,
// and the provider's work is still logged (review #1).
func TestDisconnectStillCounted(t *testing.T) {
	f := newFixture(t, Config{}, nil)
	wl, _ := OpenWorkLog(filepath.Join(f.dir, "work.jsonl"))
	f.gw.work = wl
	f.up.release = make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", f.srv.URL+chatURL, strings.NewReader(`{"model":"good","stream":true,"messages":[{"role":"user","content":"`+strings.Repeat("x", 400)+`"}]}`))
	req.Header.Set("Authorization", "Bearer "+f.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(resp.Body)
	for { // read up to the first text chunk, then hang up
		l, err := br.ReadString('\n')
		if err != nil || strings.Contains(l, `"content"`) {
			break
		}
	}
	cancel()
	resp.Body.Close()
	// The upstream stays held until it sees the gateway hang up; releasing it
	// here would race that and let it send its usage chunk, which is then
	// (rightly) trusted instead of the cut-stream estimate this test checks.
	defer close(f.up.release)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && f.gw.usage.Today(f.keyID).Total() == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	u := f.gw.usage.Today(f.keyID)
	if u.Input < 100 || u.Output < 1 {
		t.Fatalf("cut stream not counted: %+v", u)
	}
	time.Sleep(50 * time.Millisecond)
	ws, _ := ReadWork(filepath.Join(f.dir, "work.jsonl"), time.Time{}, time.Now().Add(time.Hour))
	if len(ws) != 1 || !ws[0].Canceled || !ws[0].Estimated {
		t.Fatalf("work line for a cut stream: %+v", ws)
	}
}

// Parallel free requests cannot all spend the same remainder (review #2).
func TestParallelFreeRequestsReserve(t *testing.T) {
	f := newFixture(t, Config{DailyTokens: 60, MaxConcurrent: 10}, nil)
	f.up.hold = make(chan struct{})
	body := `{"model":"good","messages":[{"role":"user","content":"` + strings.Repeat("y", 100) + `"}]}` // ~32 tokens estimated
	var wg sync.WaitGroup
	codes := make(chan int, 6)
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, _ := f.do("POST", chatURL, body, f.bearer())
			codes <- resp.StatusCode
		}()
	}
	time.Sleep(200 * time.Millisecond)
	close(f.up.hold)
	wg.Wait()
	close(codes)
	ok := 0
	for c := range codes {
		if c == 200 {
			ok++
		}
	}
	if ok > 1 {
		t.Fatalf("%d of 6 parallel requests got free tokens meant for about one", ok)
	}
}

// More keys from one address add no free tokens (review #6).
func TestFreeTokensPerAddress(t *testing.T) {
	f := newFixture(t, Config{DailyTokens: 45}, nil)
	_, tok2, _ := CreateKey(filepath.Join(f.dir, "keys.json"), "anon", "")
	f.gw.auth.(*KeyStore).checked = time.Time{}
	if resp, _ := f.do("POST", chatURL, oaBody, f.bearer()); resp.StatusCode != 200 { // 15 of 45
		t.Fatal(resp.StatusCode)
	}
	if resp, _ := f.do("POST", chatURL, oaBody, hdr{"Authorization": "Bearer " + tok2}); resp.StatusCode != 200 { // 30 of 45: still room for this address
		t.Fatal(resp.StatusCode)
	}
	resp, body := f.do("POST", chatURL, oaBody, hdr{"Authorization": "Bearer " + tok2})
	if resp.StatusCode != 429 || !strings.Contains(body, "address") {
		t.Fatalf("second key from the same address: %d %s", resp.StatusCode, body)
	}
}

// A key in debt is refused until it prepays; provider headers do not leak.
func TestDebtAndHeaders(t *testing.T) {
	f := newFixture(t, Config{}, nil)
	b, _ := newTestBilling(t, f.dir)
	f.gw.billing = b
	resp, _ := f.do("POST", chatURL, `{"model":"good","stream":true}`, f.bearer())
	if resp.Header.Get("X-Bitllm-Peer") != "" {
		t.Fatal("provider id leaked to the client")
	}
	b.mu.Lock()
	b.st.Balances[f.keyID] = -maxDebt - 1
	b.mu.Unlock()
	resp, body := f.do("POST", chatURL, oaBody, f.bearer())
	if resp.StatusCode != 402 || !strings.Contains(body, "owes") {
		t.Fatalf("key in debt: %d %s", resp.StatusCode, body)
	}
}
