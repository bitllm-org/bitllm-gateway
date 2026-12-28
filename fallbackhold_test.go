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

// A paid request whose free first candidate fails over to a partner pays the
// partner's price for the whole answer: no free token is spent on a partner.
func TestFallbackPaysFullPartnerPrice(t *testing.T) {
	spec := &PoolSpec{
		Models: map[string]*ModelSpec{
			"ring":    {Free: true, Sell: Price{In: 1, Out: 2}},
			"partner": {Sell: Price{In: 10, Out: 10}, PassThrough: true},
		},
		Routes: map[string][]string{"ds": {"ring", "partner"}},
	}
	const bal, daily = 100_000_000, 2_000_000
	const ask = 60_000 // output limit the buyer sets
	big := strings.Repeat("hi ", 13000)
	body := `{"model":"ds","max_tokens":60000,"messages":[{"role":"user","content":"` + big + `"}]}`
	inTok := int64(len(body)) / 4      // an honest count: about four bytes a token
	answer := strings.Repeat("a", ask) // the node writes up to the limit
	g, srv, tok, id, b, _ := metGW(t, spec, bal, daily, func(w http.ResponseWriter, raw []byte) {
		var m struct{ Model string }
		json.Unmarshal(raw, &m)
		if m.Model == "ring" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(503)
			io.WriteString(w, `{"error":"busy"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"message":{"content":"%s"}}],"usage":{"prompt_tokens":%d,"completion_tokens":%d}}`, answer, inTok, ask)
	})
	code := post(t, srv, tok, body)
	if code != 200 {
		t.Fatalf("served: %d", code)
	}
	for i := 0; i < 300; i++ {
		if ws, _ := ReadWork(g.workPath, time.Time{}, time.Now().Add(time.Hour)); len(ws) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	want := inTok*10 + ask*10 // the partner price for the whole answer: no free token applies
	if got := bal - b.Balance(id); got != want {
		t.Fatalf("charged %d micro-USD, want %d (the whole answer at the partner price, from a balance of $100 that covers it)", got, want)
	}
}

// A balance too small for the partner still reaches the model with free tokens,
// and is not passed on to the partner when that one is busy.
func TestSmallBalanceStaysOnFreeModel(t *testing.T) {
	spec := &PoolSpec{
		Models: map[string]*ModelSpec{
			"ring":    {Free: true, Sell: Price{In: 1, Out: 2}},
			"partner": {Sell: Price{In: 10, Out: 10}, PassThrough: true},
		},
		Routes: map[string][]string{"ds": {"ring", "partner"}},
	}
	busy := false
	var asked []string
	body := `{"model":"ds","max_tokens":100,"messages":[{"role":"user","content":"` + strings.Repeat("hi ", 1000) + `"}]}`
	_, srv, tok, id, b, _ := metGW(t, spec, 5_000, 2_000_000, func(w http.ResponseWriter, raw []byte) {
		var m struct{ Model string }
		json.Unmarshal(raw, &m)
		asked = append(asked, m.Model)
		w.Header().Set("Content-Type", "application/json")
		if busy {
			w.WriteHeader(503)
			io.WriteString(w, `{"error":"busy"}`)
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":750,"completion_tokens":1}}`)
	})
	if code := post(t, srv, tok, body); code != 200 {
		t.Fatalf("free model: %d", code)
	}
	busy = true
	if code := post(t, srv, tok, body); code != 503 {
		t.Fatalf("busy free model: %d, want 503", code)
	}
	if strings.Join(asked, " ") != "ring ring" || b.Balance(id) != 5_000 {
		t.Fatalf("asked %v, balance %d", asked, b.Balance(id))
	}
}
