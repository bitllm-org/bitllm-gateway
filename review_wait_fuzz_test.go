package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// Random failures of single calls of both RPCs, restarts, steps of up to 9 h.
// Once a pending entry is Confirmed it must stay so until it is credited; one
// entry per transfer; credited exactly once after both RPCs are back.
func TestWaitFuzzUSDC(t *testing.T) { zzRevFuzz(t, false) }
func TestWaitFuzzETH(t *testing.T)  { zzRevFuzz(t, true) }

func zzRevFuzz(t *testing.T, eth bool) {
	for seed := uint64(0); seed < 400; seed++ {
		r := rand.New(rand.NewPCG(seed, 9))
		var mu sync.Mutex
		p := 0.0
		sc := &scanChain{head: 1000, defaultTS: uint64(scanEpoch.Unix()), times: map[uint64]uint64{}}
		nd := &bhNode{head: 1000, txs: map[uint64][]ethTx{}, ts: map[uint64]uint64{}, know: true}
		h := http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
			mu.Lock()
			bad := r.Float64() < p
			mu.Unlock()
			raw, _ := io.ReadAll(q.Body)
			if bad {
				http.Error(w, "busy", 503)
				return
			}
			q.Body = io.NopCloser(bytes.NewReader(raw))
			if eth {
				nd.serve(w, q)
			} else {
				sc.serve(w, q)
			}
		})
		ms, vs := httptest.NewServer(h), httptest.NewServer(h)
		now, dir, chain, cur := scanEpoch, t.TempDir(), "base", ""
		if eth {
			cur = "ETH"
		}
		open := func() *Billing {
			b, err := OpenBilling(dir+"/b.json", testPayTo, []ChainCfg{{Name: chain, RPC: ms.URL, VerifyRPC: vs.URL, Token: "0xtoken", Symbol: "USDC", Confirmations: 5, Overlap: 50, EthUSDFeed: "0xfeed"}}, 1, 1, 1)
			if err != nil {
				t.Fatal(err)
			}
			b.now = func() time.Time { return now }
			b.SetETHPrice(2000, scanEpoch)
			return b
		}
		b := open()
		scan := func() {
			if eth {
				b.scanETH(t.Context(), b.chains[chain])
			} else {
				b.scan(t.Context(), b.chains[chain])
			}
		}
		scan()
		var units int64
		for i := range 3 {
			inv, err := b.NewInvoice("k", chain, 5, cur)
			if err != nil {
				t.Fatal(err)
			}
			units += inv.Units
			blk, tx := uint64(998+i), fmt.Sprintf("0xpay%d", i)
			sc.logs = append(sc.logs, scanLog{Tx: tx, Block: blk, Units: inv.Units})
			nd.ts[blk] = uint64(scanEpoch.Unix())
			nd.txs[blk] = append(nd.txs[blk], ethTx{Hash: tx, From: "0xb", To: testPayTo, Value: fmt.Sprintf("0x%x", inv.Units*1e9), BlockNumber: fmt.Sprintf("0x%x", blk)})
		}
		b.mu.Lock()
		b.saveLocked()
		b.mu.Unlock()
		p = 0.1 + r.Float64()*0.5
		long := seed%2 == 1 // long: steps of hours; only entries once Confirmed must survive
		conf := map[string]bool{}
		check := func(step int) {
			n := map[string]int{}
			for _, x := range b.st.Pending {
				n[x.Log.TxHash]++
				if conf[x.Log.TxHash] && !x.Confirmed {
					t.Errorf("seed %d step %d: %s was Confirmed and is not any more", seed, step, x.Log.TxHash)
				}
				conf[x.Log.TxHash] = conf[x.Log.TxHash] || x.Confirmed
				if n[x.Log.TxHash] > 1 {
					t.Errorf("seed %d step %d: %s pending twice", seed, step, x.Log.TxHash)
				}
			}
			for _, u := range b.st.Unmatched {
				if !long || conf[u.Tx] {
					t.Errorf("seed %d step %d: given up %+v", seed, step, u)
				}
			}
		}
		for i := range 12 {
			nd.head += uint64(r.IntN(6))
			sc.setHead(nd.head)
			now = now.Add(time.Duration(r.IntN(90)) * time.Minute)
			if long {
				now = now.Add(time.Duration(r.IntN(9)) * time.Hour)
			}
			if r.IntN(4) == 0 {
				b = open()
			}
			scan()
			check(i)
		}
		p = 0
		nd.head = max(nd.head, 1010)
		sc.setHead(nd.head)
		for range 4 {
			scan()
		}
		check(99)
		got := b.st.Balances["k"]
		if eth {
			got = b.st.ETH["k"]
		}
		if !long && got != units || got > units || len(b.st.Pending) != 0 {
			t.Errorf("seed %d: credited %d want %d, pending %+v", seed, got, units, b.st.Pending)
		}
		ms.Close()
		vs.Close()
		if t.Failed() {
			return
		}
	}
}

// Random orders of pool and partner models, busy ones, parallel requests, cancels.
func TestWaitFuzzProxy(t *testing.T) {
	spec := &PoolSpec{Models: map[string]*ModelSpec{
		"r1": {Free: true, Sell: Price{In: 1, Out: 2}}, "p1": {PassThrough: true, Sell: Price{In: 2, Out: 3}},
		"r2": {Free: true, Sell: Price{In: 3, Out: 4}}, "p2": {PassThrough: true, Sell: Price{In: 4, Out: 5}}},
		Routes: map[string][]string{"ds": {"r1", "p1", "r2", "p2"}}}
	g, srv, tok, id, b, _ := metGW(t, spec, 3_000_000, 3_000, func(w http.ResponseWriter, raw []byte) {
		if rand.IntN(2) == 0 {
			w.WriteHeader(503)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		time.Sleep(time.Duration(rand.IntN(4)) * time.Millisecond)
		fmt.Fprint(w, `{"choices":[{"message":{"content":"hello there, this is some text"}}],"usage":{"prompt_tokens":10,"completion_tokens":7}}`)
	})
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cl := http.Client{}
			for range 60 {
				ord := []string{"r1", "p1", "r2", "p2"}
				rand.Shuffle(4, func(i, j int) { ord[i], ord[j] = ord[j], ord[i] })
				oj, _ := json.Marshal(ord)
				body := fmt.Sprintf(`{"model":"ds","max_tokens":%d,"provider":{"order":%s},"messages":[{"role":"user","content":"hi"}]}`, 1+rand.IntN(400), oj)
				req, _ := http.NewRequest("POST", srv.URL+chatURL, bytes.NewReader([]byte(body)))
				req.Header.Set("Authorization", "Bearer "+tok)
				cl.Timeout = time.Duration(1+rand.IntN(20)) * time.Millisecond
				if resp, err := cl.Do(req); err == nil {
					io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
				}
			}
		}()
	}
	wg.Wait()
	time.Sleep(500 * time.Millisecond)
	g.mu.Lock()
	if len(g.resv) != 0 {
		t.Errorf("reservations left: %v", g.resv)
	}
	g.mu.Unlock()
	b.mu.Lock()
	if len(b.holds) != 0 {
		t.Errorf("holds left: %v", b.holds)
	}
	b.mu.Unlock()
	free := g.ipUsage.Today(freeKey(id)).Total()
	t.Logf("free %d, total %d, balance %d", free, g.usage.Today(id).Total(), b.Balance(id))
	if free > 3000 || b.Balance(id) < 0 {
		t.Errorf("free %d of 3000, balance %d", free, b.Balance(id))
	}
}
