package main

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

const r3OK = `{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":2500,"completion_tokens":1}}`

func r3Spec(ring, partner float64) *PoolSpec {
	return &PoolSpec{Models: map[string]*ModelSpec{
		"ring":    {Free: true, Sell: Price{In: ring, Out: ring}},
		"partner": {Sell: Price{In: partner, Out: partner}, PassThrough: true},
	}, Routes: map[string][]string{"ds": {"ring", "partner"}}}
}

func r3Body(model string, chars, out int) string {
	return fmt.Sprintf(`{"model":%q,"max_tokens":%d,"messages":[{"role":"user","content":"%s"}]}`, model, out, strings.Repeat("a", chars))
}

// Parallel requests that free tokens cover many times over must all pass.
func TestReview3ParallelFree(t *testing.T) {
	for _, bal := range []int64{12_000, 20_000, 100_000} {
		_, srv, tok, id, b, _ := metGW(t, r3Spec(1, 10), bal, 50_000_000, func(w http.ResponseWriter, raw []byte) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, r3OK)
		})
		bad := map[int]int{}
		var mu sync.Mutex
		for range 150 {
			var wg sync.WaitGroup
			for range 2 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if c := post(t, srv, tok, r3Body("ring", 10000, 1000)); c != 200 {
						mu.Lock()
						bad[c]++
						mu.Unlock()
					}
				}()
			}
			wg.Wait()
		}
		if len(bad) > 0 {
			t.Errorf("balance %d: refused %v of 300, though the key has millions of free tokens left (balance now %d)", bal, bad, b.Balance(id))
		}
	}
}

// Free tokens reserved for a candidate that is not tried anyway are of no use.
func TestReview3ReserveForDropped(t *testing.T) {
	gate, in := make(chan struct{}), make(chan struct{}, 1)
	g, srv, tok, id, _, _ := metGW(t, r3Spec(100, 1), 60_000, 5_000, func(w http.ResponseWriter, raw []byte) {
		in <- struct{}{}
		<-gate
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, r3OK)
	})
	done := make(chan int)
	go func() { done <- post(t, srv, tok, r3Body("ds", 10_000, 1000)) }()
	<-in
	g.mu.Lock()
	r := g.resv[id]
	g.mu.Unlock()
	close(gate)
	if c := <-done; c != 200 {
		t.Fatal(c)
	}
	if r != 0 {
		t.Errorf("%d free tokens reserved while the partner serves and the free model was dropped", r)
	}
	time.Sleep(50 * time.Millisecond)
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.resv) != 0 {
		t.Errorf("leak %v", g.resv)
	}
}

// The transfer waits for its block's time for days; it pays its own invoice
// once, nobody else gets the amount, and the invoice then goes as usual.
func TestReview3LongWait(t *testing.T) {
	sc, short := bhShortBlockTime(t)
	now := scanEpoch
	b := scanOpen(t, t.TempDir(), sc, func() time.Time { return now })
	inv := scanInvoice(t, b, "k1", 5)
	units := inv.Units
	sc.setBlockTime(990, scanEpoch.Add(10*time.Minute))
	sc.addLog(scanLog{Tx: "0xpay", Index: 0, Block: 990, Units: units})
	short.Store(true)
	for range 24 * 10 {
		scanOnce(t, b)
		now = now.Add(30 * time.Minute)
		if _, err := b.NewInvoice("k2", "base", 5, ""); err != nil && !strings.Contains(err.Error(), "unpaid") {
			t.Fatal(err)
		}
	}
	short.Store(false)
	scanOnce(t, b)
	scanOnce(t, b)
	if b.Balance("k1") != units || b.Balance("k2") != 0 || len(b.st.Unmatched)+len(b.st.Pending) != 0 {
		t.Fatalf("k1 %d want %d, k2 %d, unmatched %v pending %v", b.Balance("k1"), units, b.Balance("k2"), b.st.Unmatched, b.st.Pending)
	}
	now = now.Add(100 * 24 * time.Hour)
	b.NewInvoice("k3", "base", 5, "")
	if len(b.st.Invoices) != 1 {
		t.Fatalf("%d invoices left", len(b.st.Invoices))
	}
}
