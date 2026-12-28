package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func zzUp(down string) func(w http.ResponseWriter, raw []byte) {
	return func(w http.ResponseWriter, raw []byte) {
		var m struct {
			Model string
			Max   int64 `json:"max_tokens"`
		}
		json.Unmarshal(raw, &m)
		w.Header().Set("Content-Type", "application/json")
		if m.Model == down {
			w.WriteHeader(503)
			io.WriteString(w, `{"error":"busy"}`)
			return
		}
		n := min(m.Max, 3000)
		fmt.Fprintf(w, `{"choices":[{"message":{"content":"%s"}}],"usage":{"prompt_tokens":10,"completion_tokens":%d}}`, strings.Repeat("ab ", int(n)), n)
	}
}

func zzSet(b *Billing, id string, v int64) { b.mu.Lock(); b.st.Balances[id] = v; b.mu.Unlock() }

// AGENTS.md: "Never mark a request of a key with a balance." README: "requests
// of a key with a balance are not marked and not read".
func TestReviewTagWithBalance(t *testing.T) {
	for _, c := range []struct {
		name       string
		bal, holds int64
	}{{"dust", 10, 0}, {"held by a parallel request", 5_000_000, 5_000_000}} {
		f := newFixture(t, Config{}, nil)
		f.gw.stakers = &Stakers{salt: make([]byte, 32)}
		f.gw.setSpec(&PoolSpec{Trusted: []string{"OURS"}, Models: map[string]*ModelSpec{"good": {Free: true, NetModel: "good", Peer: "OURS"}}})
		b, _ := newTestBilling(t, f.dir)
		f.gw.billing = b
		zzSet(b, f.keyID, c.bal)
		b.Hold(f.keyID, c.holds)
		resp, _ := f.do("POST", chatURL, `{"model":"good","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`, f.bearer())
		if strings.Contains(f.up.lastBody, f.keyID) {
			t.Errorf("%s: status %d, balance %d: the request is marked for the abuse check: %s", c.name, resp.StatusCode, b.Balance(f.keyID), f.up.lastBody)
		}
	}
}

// README: "When a provider cannot answer before anything reached the buyer, the next one is tried."
func TestReviewFallbackLostBigLimit(t *testing.T) {
	for _, lim := range []string{`"max_tokens":32000,`, ``} {
		spec := &PoolSpec{Models: map[string]*ModelSpec{
			"a": {PassThrough: true, Sell: Price{In: 1, Out: 10}},
			"b": {PassThrough: true, Sell: Price{In: 1, Out: 10.1}}},
			Routes: map[string][]string{"ds": {"a", "b"}}}
		bal := int64(300_000) // $0.30: 30k tokens at a, 29.7k at b
		if lim == "" {
			bal = 80_000
		}
		_, srv, tok, _, _, _ := metGW(t, spec, bal, 1, zzUp("a"))
		if code := post(t, srv, tok, `{"model":"ds",`+lim+`"messages":[{"role":"user","content":"hi"}]}`); code != 200 {
			t.Errorf("%q: %d, want 200 from b, which the balance covers for about as many tokens", lim, code)
		}
	}
}

// The first candidate is a partner, the pool's own free model is the fallback.
func TestReviewFreeModelBehindPartner(t *testing.T) {
	spec := &PoolSpec{Models: map[string]*ModelSpec{
		"partner": {PassThrough: true, Sell: Price{In: 0.3, Out: 1}},
		"ring":    {Free: true, Sell: Price{In: 0.5, Out: 2}}},
		Routes: map[string][]string{"ds": {"partner", "ring"}}}
	for _, bal := range []int64{0, 10, 10_000, 1_000_000} {
		_, srv, tok, _, _, _ := metGW(t, spec, bal, 2_000_000, zzUp("partner"))
		if code := post(t, srv, tok, `{"model":"ds","max_tokens":8000,"messages":[{"role":"user","content":"hi"}]}`); code != 200 {
			t.Errorf("balance %d micro-USD, 2M free tokens, partner busy: %d, want 200 from the free model", bal, code)
		}
	}
}

// 2M free tokens cover the whole answer; a small balance must not shorten it.
func TestReviewSmallBalanceShortensFreeAnswer(t *testing.T) {
	spec := &PoolSpec{Models: map[string]*ModelSpec{"ring": {Free: true, Sell: Price{In: 0.5, Out: 2}}}}
	for _, bal := range []int64{0, 1000, 1_000_000} {
		_, srv, tok, _, _, cu := metGW(t, spec, bal, 2_000_000, zzUp(""))
		code := post(t, srv, tok, `{"model":"ring","max_tokens":2000,"messages":[{"role":"user","content":"hi"}]}`)
		if !strings.Contains(cu.lastBody, `"max_tokens":2000`) {
			t.Errorf("balance %d: %d, the node was sent %s", bal, code, cu.lastBody)
		}
	}
}

// Random mixes, some in parallel, some cut: nothing leaks, nothing is overdrawn,
// free tokens stay in the limit, partners are always paid by the buyer.
func TestReviewRandomMix(t *testing.T) {
	r := rand.New(rand.NewPCG(7, 9))
	prices := []Price{{In: 0.3, Out: 1}, {In: 5, Out: 20}, {In: 100, Out: 900}, {In: 1, Out: 0}, {In: 0, Out: 3}}
	for i := 0; i < 250; i++ {
		spec := &PoolSpec{Models: map[string]*ModelSpec{}, Routes: map[string][]string{}}
		var names []string
		for j := 0; j < 1+r.IntN(4); j++ {
			n := fmt.Sprintf("m%d", j)
			free := r.IntN(2) == 0
			spec.Models[n] = &ModelSpec{Free: free, PassThrough: !free, Sell: prices[r.IntN(len(prices))]}
			names = append(names, n)
		}
		spec.Routes["ds"] = names
		bal := []int64{0, 1, 50, 1000, 20_000, 1_000_000}[r.IntN(6)]
		daily := []int64{1, 300, 5000, 2_000_000}[r.IntN(4)]
		down := names[r.IntN(len(names))]
		g, srv, tok, id, b, _ := metGW(t, spec, bal, daily, zzUp(down))
		g.cfg.MinFreeOutput = 64
		var wg sync.WaitGroup
		par := 1 + r.IntN(4)
		for p := 0; p < par; p++ {
			lim := []string{``, `"max_tokens":1,`, `"max_tokens":500,`, `"max_tokens":9223372036854775807,`, `"max_tokens":-5,`, `"max_completion_tokens":3000,`}[r.IntN(6)]
			body := `{"model":"ds",` + lim + `"messages":[{"role":"user","content":"` + strings.Repeat("x", r.IntN(3000)) + `"}]}`
			wg.Add(1)
			go func() { defer wg.Done(); post(t, srv, tok, body) }()
		}
		wg.Wait()
		for w := 0; w < 200; w++ {
			g.mu.Lock()
			n := len(g.inflight)
			g.mu.Unlock()
			if n == 0 && len(g.slots) == 0 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		g.mu.Lock()
		if len(g.resv) != 0 || len(g.inflight) != 0 || len(g.slots) != 0 {
			t.Errorf("%d: leaked %v %v %d", i, g.resv, g.inflight, len(g.slots))
		}
		g.mu.Unlock()
		b.mu.Lock()
		if len(b.holds) != 0 {
			t.Errorf("%d: holds %v", i, b.holds)
		}
		b.mu.Unlock()
		if got := b.Balance(id); got < 0 {
			t.Errorf("%d: overdrawn %d from %d", i, got, bal)
		}
		ws, _ := ReadWork(g.workPath, time.Time{}, time.Now().Add(time.Hour))
		var charged int64
		for _, w := range ws {
			ms := spec.Models[w.Model]
			if w.Charged != nil {
				charged += *w.Charged
			}
			if !ms.Free {
				cost := b.CostAt(ms.Sell, w.In, w.Cached, w.Out)
				if w.Charged == nil || *w.Charged < cost-1 || *w.Charged > cost+1 {
					t.Errorf("%d: partner work cost %d charged %v", i, cost, w.Charged)
				}
			}
		}
		if bal-b.Balance(id) != charged {
			t.Errorf("%d: balance fell %d, work says %d", i, bal-b.Balance(id), charged)
		}
	}
}
