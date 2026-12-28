package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Free tokens come first: when a paid key's request ends up on the pool's free
// model after the first candidate (a partner's paid model) failed over, the
// tokens it used are still the key's free tokens, so the buyer pays nothing.
func TestFreeTokensOnFallbackToFreeModel(t *testing.T) {
	spec := &PoolSpec{
		Models: map[string]*ModelSpec{
			"partner": {Sell: Price{In: 1, Out: 1}, PassThrough: true},
			"ring":    {Free: true, Sell: Price{In: 1000, Out: 1000}},
		},
		Routes: map[string][]string{"ds": {"partner", "ring"}},
	}
	_, srv, tok, id, b, cu := metGW(t, spec, 3_000_000, 2_000_000, func(w http.ResponseWriter, raw []byte) {
		var m struct{ Model string }
		json.Unmarshal(raw, &m)
		if m.Model == "partner" {
			w.WriteHeader(503)
			io.WriteString(w, `{"error":"busy"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"content":"hello there"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
	})
	code := post(t, srv, tok, `{"model":"ds","max_tokens":1000,"messages":[{"role":"user","content":"hi"}]}`)
	if code != http.StatusOK {
		t.Fatalf("code %d", code)
	}
	time.Sleep(100 * time.Millisecond)
	if !strings.Contains(cu.lastBody, `"model":"ring"`) {
		t.Fatalf("the free model did not answer: %s", cu.lastBody)
	}
	if got := 3_000_000 - b.Balance(id); got != 0 {
		t.Errorf("charged %d micro-USD for 15 tokens although the free model answered and the key had 2000000 free tokens a day", got)
	}
}
