package main

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// Dust and small balances with one free slot, a slow node and clients that leave: nothing leaks.
func TestReviewCancelMix(t *testing.T) {
	spec := &PoolSpec{Models: map[string]*ModelSpec{
		"ring": {Free: true, Sell: Price{In: 1, Out: 2}}, "partner": {PassThrough: true, Sell: Price{In: 3, Out: 5}}},
		Routes: map[string][]string{"ds": {"ring", "partner"}}}
	for _, bal := range []int64{10, 3000, 100_000} {
		up := zzUp("")
		g, srv, tok, id, b, _ := metGW(t, spec, bal, 50_000, func(w http.ResponseWriter, raw []byte) { time.Sleep(15 * time.Millisecond); up(w, raw) })
		g.cfg.MinFreeOutput, g.cfg.FreeWait = 64, 40*time.Millisecond
		g.freeSlots, g.freeQueue = make(chan struct{}, 1), make(chan struct{}, 4)
		var wg sync.WaitGroup
		for i := 0; i < 60; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ctx, c := context.WithTimeout(context.Background(), time.Duration(5+i%40)*time.Millisecond)
				defer c()
				rq, _ := http.NewRequestWithContext(ctx, "POST", srv.URL+chatURL, strings.NewReader(`{"model":"ds","max_tokens":700,"messages":[]}`))
				rq.Header.Set("Authorization", "Bearer "+tok)
				if resp, err := http.DefaultClient.Do(rq); err == nil {
					resp.Body.Close()
				}
			}()
			time.Sleep(time.Millisecond)
		}
		wg.Wait()
		time.Sleep(300 * time.Millisecond)
		g.mu.Lock()
		b.mu.Lock()
		if len(g.resv)+len(g.inflight)+len(g.slots)+len(g.freeSlots)+len(g.freeQueue)+len(b.holds) != 0 || b.st.Balances[id] < 0 {
			t.Errorf("bal %d: resv %v inflight %v slots %d free %d holds %v left %d", bal, g.resv, g.inflight, len(g.slots), len(g.freeSlots), b.holds, b.st.Balances[id])
		}
		b.mu.Unlock()
		g.mu.Unlock()
	}
}
