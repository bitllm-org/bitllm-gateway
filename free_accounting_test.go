package main

import (
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// A finished free request's tokens are counted as used in ipUsage while its
// reservation in g.resv is still held (it is released only after the work log
// is written). While that lasts, another request of the same key sees both and
// is refused, though the key still has the free tokens it needs.
func TestFreeTokensCountedTwiceWhileAccounting(t *testing.T) {
	spec := &PoolSpec{Models: map[string]*ModelSpec{"ring": {Free: true, Sell: Price{In: 1, Out: 1}}}}
	g, srv, tok, id, _, _ := metGW(t, spec, 0, 10_000, func(w http.ResponseWriter, raw []byte) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":2000,"completion_tokens":2}}`)
	})
	g.cfg.MinFreeOutput = 64

	// The work log blocks on a full pipe, so the finished request stays in its
	// accounting after its tokens are counted and before its reservation is
	// given back.
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pr.Close(); pw.Close() })
	g.work = &WorkLog{f: pw}
	blk := make([]byte, 4096)
	for {
		pw.SetWriteDeadline(time.Now().Add(2 * time.Millisecond))
		if _, err := pw.Write(blk); err != nil {
			break
		}
	}
	pw.SetWriteDeadline(time.Time{})

	first := r3Body("ring", 8000, 500)   // about 2018 tokens estimated
	second := r3Body("ring", 24000, 100) // about 6018 tokens estimated
	done := make(chan int, 1)
	go func() { done <- post(t, srv, tok, first) }()

	deadline := time.Now().Add(5 * time.Second)
	for g.ipUsage.Today(freeKey(id)).Total() < 2002 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if u := g.ipUsage.Today(freeKey(id)).Total(); u < 2002 {
		t.Fatalf("the first request was never counted: %d", u)
	}

	// 7998 free tokens are left; the second request needs about 6018 of them.
	// A connection of its own: the one the first request used is held by its
	// handler.
	c2 := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	req, _ := http.NewRequest("POST", srv.URL+"/v1/chat/completions", strings.NewReader(second))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := c2.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	rb, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	c2.CloseIdleConnections()
	if resp.StatusCode != 200 {
		t.Errorf("second request: %d %s, though 7998 free tokens are left and it needs about 6018", resp.StatusCode, rb)
	}
	pr.Close()
	if c := <-done; c != 200 {
		t.Errorf("first request: %d", c)
	}
}
