package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestDroppedFieldsAreNotCounted(t *testing.T) {
	t.Run("paid no-usage charge", func(t *testing.T) {
		spec := &PoolSpec{Models: map[string]*ModelSpec{"m": {Sell: Price{In: 1000, Out: 0}, PassThrough: true}}}
		var last []byte
		g, srv, tok, id, b, _ := metGW(t, spec, 1_000_000, 0, func(w http.ResponseWriter, raw []byte) {
			last = append([]byte(nil), raw...)
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"choices":[{"message":{"content":"ok"}]}`)
		})
		send := func(body string) (int64, Work) {
			n0 := workLines(t, g.workPath)
			before := b.Balance(id)
			if code := post(t, srv, tok, body); code != 200 {
				t.Fatalf("status %d", code)
			}
			ws := waitWork(t, g.workPath, n0+1)
			return before - b.Balance(id), ws[len(ws)-1]
		}
		plain := `{"model":"m","max_tokens":50,"messages":[{"role":"user","content":"hi"}]}`
		padded := `{"model":"m","max_tokens":50,"best_of":` + strings.Repeat("9", 4000) + `,"messages":[{"role":"user","content":"hi"}]}`
		c1, w1 := send(plain)
		body1 := string(last)
		c2, w2 := send(padded)
		body2 := string(last)
		if body1 != body2 {
			t.Fatalf("gateway forwarded different requests:\n%s\n%s", body1, body2)
		}
		if c1 != c2 || w1.In != w2.In {
			t.Fatalf("same forwarded request cost %d (in %d) without best_of and %d (in %d) with it; best_of is dropped", c1, w1.In, c2, w2.In)
		}
	})
	t.Run("free output limit", func(t *testing.T) {
		spec := &PoolSpec{Models: map[string]*ModelSpec{"m": {Free: true, Sell: Price{In: 1, Out: 1}, PassThrough: true}}}
		var gotMax int64
		g, srv, tok, _, _, _ := metGW(t, spec, 0, 1000, func(w http.ResponseWriter, raw []byte) {
			var req struct {
				MaxTokens int64 `json:"max_tokens"`
			}
			json.Unmarshal(raw, &req)
			gotMax = req.MaxTokens
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"choices":[{"message":{"content":"ok"}],"usage":{"prompt_tokens":10,"completion_tokens":1}`)
		})
		send := func(body string) int64 {
			n0 := workLines(t, g.workPath)
			if code := post(t, srv, tok, body); code != 200 {
				t.Fatalf("status %d", code)
			}
			waitWork(t, g.workPath, n0+1)
			return gotMax
		}
		plain := `{"model":"m","max_tokens":500,"messages":[{"role":"user","content":"hi"}]}`
		padded := `{"model":"m","max_tokens":500,"best_of":` + strings.Repeat("9", 2000) + `,"messages":[{"role":"user","content":"hi"}]}`
		if m := send(plain); m != 500 {
			t.Fatalf("plain max_tokens forwarded as %d, want 500", m)
		}
		if m := send(padded); m != 500 {
			t.Fatalf("max_tokens forwarded as %d, want 500; best_of is dropped and takes no free tokens", m)
		}
	})
}
