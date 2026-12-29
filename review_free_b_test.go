package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type zzETH struct {
	n, v         *bhNode
	noTime, down atomic.Bool
	b            *Billing
	c            ChainCfg
	inv          *Invoice
	now          time.Time
}

func zzEth(t *testing.T) *zzETH {
	base := time.Unix(1_700_000_000, 0)
	e := &zzETH{now: base}
	e.n = &bhNode{head: 100, txs: map[uint64][]ethTx{}, ts: map[uint64]uint64{}, know: true}
	e.v = &bhNode{head: 100, txs: e.n.txs, ts: map[uint64]uint64{}, know: true}
	ms := httptest.NewServer(http.HandlerFunc(e.n.serve))
	vs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if e.down.Load() || e.noTime.Load() && strings.Contains(string(raw), "eth_getBlockByNumber") {
			w.WriteHeader(502)
			return
		}
		r.Body = io.NopCloser(bytesR(raw))
		e.v.serve(w, r)
	}))
	t.Cleanup(ms.Close)
	t.Cleanup(vs.Close)
	e.b = ethBilling(t, ms.URL)
	e.c = e.b.chains["ethereum"]
	e.c.VerifyRPC = vs.URL
	e.b.chains["ethereum"] = e.c
	e.b.now = func() time.Time { return e.now }
	e.b.SetETHPrice(2000, base)
	e.b.scanETH(t.Context(), e.c)
	var err error
	if e.inv, err = e.b.NewInvoice("k", "ethereum", 10, "ETH"); err != nil {
		t.Fatal(err)
	}
	e.n.ts[99] = 5 // the first RPC lies
	e.v.ts[99] = uint64(base.Add(time.Minute).Unix())
	e.n.txs[99] = []ethTx{{Hash: "0xpay", From: "0xbuyer", To: testPayTo, Value: fmt.Sprintf("0x%x", e.inv.Units*1e9), BlockNumber: "0x63"}}
	e.n.head, e.v.head = 102, 102
	return e
}

func (e *zzETH) credited(t *testing.T) {
	t.Helper()
	if want := e.inv.Units - int64(float64(e.inv.Units)*0.01+0.5); e.b.st.ETH["k"] != want || len(e.b.st.Unmatched) != 0 || len(e.b.st.Pending) != 0 {
		t.Errorf("credited %d want %d; unmatched %+v pending %+v", e.b.st.ETH["k"], want, e.b.st.Unmatched, e.b.st.Pending)
	}
}

func TestFree3EthGapRestartOneFail(t *testing.T) {
	e := zzEth(t)
	e.noTime.Store(true)
	e.b.scanETH(t.Context(), e.c)
	e.b.Flush()
	b2, err := OpenBilling(e.b.path, testPayTo, []ChainCfg{e.c}, 1, 1, 1) // restart
	if err != nil {
		t.Fatal(err)
	}
	b2.TopupFee, b2.now = 0.01, e.b.now
	e.b = b2
	e.now = e.now.Add(40 * time.Hour)
	e.down.Store(true)
	b2.scanETH(t.Context(), e.c)
	e.down.Store(false)
	e.noTime.Store(false)
	b2.scanETH(t.Context(), e.c)
	b2.scanETH(t.Context(), e.c)
	e.credited(t)
}

func TestFree3EthFailGapFail(t *testing.T) {
	e := zzEth(t)
	e.noTime.Store(true)
	e.b.scanETH(t.Context(), e.c)
	e.down.Store(true)
	e.b.scanETH(t.Context(), e.c)
	e.now = e.now.Add(30 * time.Hour)
	e.b.scanETH(t.Context(), e.c)
	e.down.Store(false)
	e.noTime.Store(false)
	e.b.scanETH(t.Context(), e.c)
	e.credited(t)
}

func TestFree3NeverConfirmed24h(t *testing.T) {
	e := zzEth(t)
	e.v.know = false
	for range 30 {
		e.b.scanETH(t.Context(), e.c)
		e.now = e.now.Add(time.Hour)
	}
	if len(e.b.st.Unmatched) != 1 || len(e.b.st.Pending) != 0 || e.b.st.ETH["k"] != 0 {
		t.Errorf("%+v %+v", e.b.st.Unmatched, e.b.st.Pending)
	}
}

func TestFree3RandomLoad(t *testing.T) {
	const bal, daily = 50_000_000, 150_000
	spec := &PoolSpec{Models: map[string]*ModelSpec{
		"ring":    {Free: true, Sell: Price{In: 1, Out: 2}},
		"partner": {Sell: Price{In: 10, Out: 10}, PassThrough: true},
	}, Routes: map[string][]string{"ds": {"ring", "partner"}, "sd": {"partner", "ring"}}}
	g, srv, tok, id, b, _ := metGW(t, spec, bal, daily, func(w http.ResponseWriter, raw []byte) {
		if rand.IntN(3) == 0 {
			w.WriteHeader(503)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for range 5 {
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hello there\"}}]}\n\n")
			w.(http.Flusher).Flush()
			time.Sleep(time.Millisecond)
		}
		fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":12}}\n\ndata: [DONE]\n\n", len(raw)/4)
	})
	var wg sync.WaitGroup
	for range 7 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 25 {
				ctx, cancel := context.WithCancel(context.Background())
				if rand.IntN(4) == 0 {
					time.AfterFunc(time.Duration(rand.IntN(6))*time.Millisecond, cancel)
				}
				m := []string{"ring", "ds", "sd"}[rand.IntN(3)]
				mt := []string{"", `,"max_tokens":500`, `,"max_tokens":20000`}[rand.IntN(3)]
				r, _ := http.NewRequestWithContext(ctx, "POST", srv.URL+"/v1/chat/completions", strings.NewReader(rrBody(m, "", rand.IntN(12000), mt+`,"stream":true`)))
				r.Header.Set("Authorization", "Bearer "+tok)
				if res, err := http.DefaultClient.Do(r); err == nil {
					io.Copy(io.Discard, res.Body)
					res.Body.Close()
				}
				cancel()
			}
		}()
	}
	wg.Wait()
	time.Sleep(300 * time.Millisecond)
	g.mu.Lock()
	n := len(g.resv)
	g.mu.Unlock()
	ws, _ := ReadWork(g.workPath, time.Time{}, time.Now().Add(time.Hour))
	var tot, ch int64
	for _, w := range ws {
		tot += w.In + w.Out
		ch += *w.Charged
	}
	free := g.ipUsage.Today(freeKey(id)).Total()
	j, _ := json.Marshal(g.resv)
	if n != 0 || len(b.holds) != 0 || g.usage.Today(id).Total() != tot || bal-b.Balance(id) != ch || free > daily || free == 0 {
		t.Errorf("resv %s holds %v usage %d/%d charged %d/%d free %d", j, b.holds, g.usage.Today(id).Total(), tot, bal-b.Balance(id), ch, free)
	}
	t.Logf("requests %d tokens %d free %d charged %d", len(ws), tot, free, ch)
}
