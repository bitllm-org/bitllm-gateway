package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
)

// A buyer with a small balance and free tokens left asks for the largest
// output limit an int64 can hold (as clients do to mean "no limit"). The first
// candidate is a partner that is busy, so the pool's free model serves as the
// fallback; 2M free tokens cover the answer many times over. The request must
// be served, exactly as it is with max_tokens 8000 (TestReviewFreeModelBehindPartner)
// or with no max_tokens at all. The hold arithmetic must not overflow and turn
// the free fallback into a 402.
func TestHugeMaxTokensFallbackFreeModel(t *testing.T) {
	spec := &PoolSpec{Models: map[string]*ModelSpec{
		"partner": {PassThrough: true, Sell: Price{In: 0.3, Out: 1}},
		"ring":    {Free: true, Sell: Price{In: 0.5, Out: 2}}},
		Routes: map[string][]string{"ds": {"partner", "ring"}}}
	for _, lim := range []int64{8000, 9223372036854775807} {
		_, srv, tok, _, _, _ := metGW(t, spec, 10, 2_000_000, func(w http.ResponseWriter, raw []byte) {
			var m struct {
				Model string `json:"model"`
				Max   int64  `json:"max_tokens"`
			}
			json.Unmarshal(raw, &m)
			w.Header().Set("Content-Type", "application/json")
			if m.Model == "partner" {
				w.WriteHeader(503)
				io.WriteString(w, `{"error":"busy"}`)
				return
			}
			n := min(m.Max, 100)
			fmt.Fprintf(w, `{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":%d}}`, n)
		})
		code := post(t, srv, tok, fmt.Sprintf(`{"model":"ds","max_tokens":%d,"messages":[{"role":"user","content":"hi"}]}`, lim))
		if code != http.StatusOK {
			t.Errorf("max_tokens %d: got %d, want 200 (partner busy; the free model and 2M free tokens cover it)", lim, code)
		}
	}
}
