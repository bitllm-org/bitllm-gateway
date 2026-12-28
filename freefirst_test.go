package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// Free tokens come first, also for a request that names no output limit: a key
// with a balance pays only for what they do not cover.
func TestFreeTokensFirstWithoutLimit(t *testing.T) {
	spec := &PoolSpec{Models: map[string]*ModelSpec{"m": {Free: true, Sell: Price{In: 1, Out: 10}}}}
	const bal = 1_000_000
	for _, c := range []struct{ daily, charged int64 }{
		{2_000_000, 0},
		{400, 2069}, // 610 tokens cost 6010 micro-USD, 400 of them are free
	} {
		g, srv, tok, id, b, _ := metGW(t, spec, bal, c.daily, func(w http.ResponseWriter, raw []byte) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"choices":[{"message":{"content":"`+strings.Repeat("ab ", 400)+`"}}],"usage":{"prompt_tokens":10,"completion_tokens":600}}`)
		})
		if code := post(t, srv, tok, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`); code != 200 {
			t.Fatalf("status %d", code)
		}
		waitWork(t, g.workPath, 1)
		if got := bal - b.Balance(id); got != c.charged {
			t.Errorf("%d free a day: charged %d micro-USD, want %d", c.daily, got, c.charged)
		}
	}
}
