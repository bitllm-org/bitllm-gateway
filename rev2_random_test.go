package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Random paid and free requests in parallel: every API, streams, clients that
// leave, providers that fail, nil spec. No overdraft, no leak, free tokens
// within the pool, limits kept, charges as the work log says.
func TestReview2RandomTraffic(t *testing.T) {
	for seed := int64(0); seed < 25 && !t.Failed(); seed++ {
		r := rand.New(rand.NewSource(seed))
		pr := []float64{0, 0.05, 1, 3, 40, 900}
		p := func() Price { return Price{In: pr[r.Intn(6)], Out: pr[1+r.Intn(5)]} }
		var spec *PoolSpec
		if seed%5 != 0 {
			spec = &PoolSpec{Models: map[string]*ModelSpec{"a": {Free: true, Sell: p()}, "b": {Sell: p(), PassThrough: true}, "c": {Free: seed%2 == 0, Sell: p()}},
				Routes: map[string][]string{"ds": {"a", "b", "c"}}}
		}
		bal := int64(1) << uint(r.Intn(27))
		var mu sync.Mutex
		served := map[string]int64{} // request id -> limit forwarded where it was served
		g, _, tok, id, b, _ := metGW(t, spec, bal, int64(r.Intn(3))*60_000-1, func(w http.ResponseWriter, raw []byte) {
			var m struct {
				Model  string
				Stream bool
				MT     int64  `json:"max_tokens"`
				MC     int64  `json:"max_completion_tokens"`
				Rid    string `json:"rid"`
				Fail   string `json:"fail"`
			}
			json.Unmarshal(raw, &m)
			if strings.Contains(m.Fail, m.Model) {
				w.WriteHeader(503)
				io.WriteString(w, `{"error":"busy"}`)
				return
			}
			lim := max(m.MT, m.MC)
			mu.Lock()
			served[m.Rid] = lim
			mu.Unlock()
			n := min(lim, 3000)
			if m.Stream {
				w.Header().Set("Content-Type", "text/event-stream")
				for i := 0; i < 4; i++ {
					fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"%s\"}}]}\n\n", strings.Repeat("x", int(n/4)))
					w.(http.Flusher).Flush()
					time.Sleep(time.Millisecond)
				}
				fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":%d}}\n\n", len(raw), n)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"choices":[{"message":{"content":"%s"}}],"usage":{"prompt_tokens":%d,"completion_tokens":%d}}`, strings.Repeat("x", int(n)), len(raw), n)
		})
		dir := filepath.Dir(g.workPath)
		s, _ := OpenUsage(filepath.Join(dir, "pool.json"))
		const pool = 90_000
		g.ipUsage, g.free = s, &freePool{limit: pool, store: s}
		g.cfg.PaidConcurrent = 6
		var wg sync.WaitGroup
		for i := 0; i < 60; i++ {
			rid := fmt.Sprint(i)
			lim := []int64{0, 1, 50, 2000, 1 << 40, -5}[r.Intn(6)]
			model := []string{"a", "b", "c", "ds", "ds", "ds"}[r.Intn(6)]
			path := []string{"/v1/chat/completions", "/v1/completions", "/v1/messages"}[r.Intn(3)]
			field := "max_tokens"
			if r.Intn(3) == 0 {
				field = "max_completion_tokens"
			}
			body := fmt.Sprintf(`{"model":"%s","rid":"%s","fail":"%s","stream":%v,"%s":%d,"n":%d,"messages":[{"role":"user","content":"%s"}]}`, model, rid,
				[]string{"", "", "a", "b", "ab", "abc"}[r.Intn(6)], r.Intn(2) == 0, field, lim, 1+r.Intn(3), strings.Repeat("w ", r.Intn(6000)))
			quit := time.Duration(0)
			if r.Intn(4) == 0 {
				quit = time.Duration(r.Intn(4)) * time.Millisecond
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { recover() }()
				ctx := context.Background()
				if quit > 0 {
					c, cancel := context.WithTimeout(ctx, quit)
					defer cancel()
					ctx = c
				}
				req := httptest.NewRequest("POST", path, strings.NewReader(body)).WithContext(ctx)
				req.Header.Set("Authorization", "Bearer "+tok)
				req.RemoteAddr = "192.0.2.1:1"
				g.Handler().ServeHTTP(httptest.NewRecorder(), req)
				mu.Lock()
				defer mu.Unlock()
				if got, ok := served[rid]; ok && lim > 0 && got > lim {
					t.Errorf("seed %d: limit %d passed on as %d", seed, lim, got)
				}
			}()
			if i%5 == 0 {
				time.Sleep(3 * time.Millisecond)
			}
		}
		wg.Wait()
		if got := b.Balance(id); got < 0 {
			t.Errorf("seed %d: balance %d of %d", seed, got, bal)
		}
		if len(g.resv)+len(b.holds)+len(g.inflight) != 0 {
			t.Errorf("seed %d: left over: %v %v %v", seed, g.resv, b.holds, g.inflight)
		}
		if got := s.Today(poolCounter).Input; got > pool+3000 {
			t.Errorf("seed %d: %d free tokens of a pool of %d", seed, got, pool)
		}
		g.work.Close()
		ws, _ := ReadWork(g.workPath, time.Time{}, time.Now().Add(time.Hour))
		sum := int64(0)
		for _, w := range ws {
			if w.Charged != nil {
				sum += *w.Charged
			}
		}
		if spent := bal - b.Balance(id); sum != spent {
			t.Errorf("seed %d: the work log charged %d, the balance lost %d", seed, sum, spent)
		}
	}
}
