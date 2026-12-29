package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// pool -> partner -> pool: the first pool model is busy, the partner answers and
// streams. Nothing else will be tried, yet the free tokens stay reserved, and the
// same key's parallel request on the pool's free model is charged.
func TestWaitReservedWhilePartnerStreams(t *testing.T) {
	spec := &PoolSpec{
		Models: map[string]*ModelSpec{
			"ring":    {Free: true, Sell: Price{In: 1, Out: 1}},
			"partner": {PassThrough: true, Sell: Price{In: 2, Out: 2}},
			"ring2":   {Free: true, Sell: Price{In: 3, Out: 3}},
			"solo":    {Free: true, Sell: Price{In: 100, Out: 100}},
		},
		Routes: map[string][]string{"ds": {"ring", "partner", "ring2"}},
	}
	started, finish := make(chan bool), make(chan bool)
	g, srv, tok, id, b, _ := metGW(t, spec, 100_000_000, 10_000, func(w http.ResponseWriter, raw []byte) {
		var m struct{ Model string }
		json.Unmarshal(raw, &m)
		const ans = `{"choices":[{"message":{"content":"hello there"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`
		switch m.Model {
		case "ring":
			w.WriteHeader(503)
			io.WriteString(w, `{"error":"busy"}`)
		case "partner":
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
			w.(http.Flusher).Flush()
			started <- true
			<-finish
		default:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, ans)
		}
	})
	done := make(chan int)
	go func() {
		done <- post(t, srv, tok, `{"model":"ds","stream":true,"max_tokens":20000,"messages":[{"role":"user","content":"hi"}]}`)
	}()
	<-started
	time.Sleep(200 * time.Millisecond)
	g.mu.Lock()
	resv := g.resv[id]
	g.mu.Unlock()
	code := post(t, srv, tok, `{"model":"solo","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`)
	time.Sleep(100 * time.Millisecond)
	charged := 100_000_000 - b.Balance(id)
	close(finish)
	<-done
	if resv != 0 || charged != 0 {
		t.Fatalf("while the partner answers: %d free tokens still reserved; parallel free-model request: code %d, charged %d micro-USD with no free token used today", resv, code, charged)
	}
}

func TestWaitSpecNullModel(t *testing.T) {
	p := filepath.Join(t.TempDir(), "pool.json")
	os.WriteFile(p, []byte(`{"models":{"m":null}}`), 0o600)
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("LoadSpec panics, in watchSpec that ends the process: %v", r)
		}
	}()
	LoadSpec(p)
}
