package main

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
)

func zzPool(t *testing.T, daily int64) *fixture {
	f := newFixture(t, Config{DailyTokens: daily, MinFreeOutput: 64}, nil)
	b, _ := newTestBilling(t, f.dir)
	f.gw.billing = b
	f.gw.free = &freePool{limit: 100_000_000, store: f.gw.ipUsage}
	f.gw.setSpec(&PoolSpec{Routes: map[string][]string{"ds": {"ring", "lyber"}}, Models: map[string]*ModelSpec{
		"ring":  {Free: true, Brand: "ring", Sell: Price{In: 0.15, Out: 0.6}},
		"lyber": {PassThrough: true, Brand: "lyber", Sell: Price{In: 0.3, Out: 1.2}}}})
	return f
}

func zzMax(t *testing.T, f *fixture) int64 {
	var m struct {
		Max int64 `json:"max_tokens"`
	}
	if err := json.Unmarshal([]byte(f.up.lastBody), &m); err != nil {
		t.Fatal(err)
	}
	return m.Max
}

// Free tokens cover the request in full on the first candidate; a partner that is
// only the fallback must not cut the answer short.
func TestReviewAnswerCutForUnusedFallback(t *testing.T) {
	body := `{"model":"ds","max_tokens":8000,"messages":[{"role":"user","content":"` + strings.Repeat("word ", 8000) + `"}]}`
	for _, bal := range []int64{0, 13_000, 20_000} {
		f := zzPool(t, 2_000_000)
		setBalance(f, bal)
		resp, b := f.do("POST", chatURL, body, f.bearer())
		if resp.StatusCode != 200 || f.up.lastModel != "ring" {
			t.Fatalf("balance %d: %d %s %s", bal, resp.StatusCode, f.up.lastModel, b)
		}
		if got := zzMax(t, f); got != 8000 {
			t.Errorf("balance %d micro-USD, 2M free tokens left: max_tokens 8000 became %d", bal, got)
		}
	}
}

// A dust balance must not be worse than none.
func TestReviewDustBalanceLocksFreeTokens(t *testing.T) {
	for _, bal := range []int64{0, 20} {
		f := zzPool(t, 2_000_000)
		setBalance(f, bal)
		resp, b := f.do("POST", chatURL, `{"model":"ring","max_tokens":1000,"messages":[{"role":"user","content":"hi"}]}`, f.bearer())
		if resp.StatusCode != 200 {
			t.Errorf("balance %d, 2M free tokens left: %d %s", bal, resp.StatusCode, b)
		}
	}
}

// Free tokens used up: the balance covers the pool's own model, not the partner.
func TestReviewSpentFreeOwnModelAffordable(t *testing.T) {
	f := zzPool(t, 1)
	f.gw.setSpec(&PoolSpec{Routes: map[string][]string{"ds": {"ring", "lyber"}}, Models: map[string]*ModelSpec{
		"ring":  {Free: true, Sell: Price{In: 0.15, Out: 0.6}},
		"lyber": {PassThrough: true, Sell: Price{In: 3, Out: 15}}}})
	f.gw.ipUsage.Add(freeKey(f.keyID), 10, 0)
	setBalance(f, 900)
	for _, m := range []string{"ring", "ds"} {
		resp, b := f.do("POST", chatURL, `{"model":"`+m+`","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`, f.bearer())
		if resp.StatusCode != 200 {
			t.Errorf("%s: %d %s", m, resp.StatusCode, b)
		}
	}
}

// Parallel: nothing leaks, free tokens never pass the limit, money adds up.
func TestReviewParallel(t *testing.T) {
	f := zzPool(t, 100)
	f.gw.cfg.PaidConcurrent, f.gw.cfg.MinFreeOutput = 100, 1
	setBalance(f, 1_000_000)
	var wg sync.WaitGroup
	for i := range 60 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b := `{"model":"ds","messages":[]}`
			if i%3 == 0 {
				b = `{"model":"ds","messages":[],"max_tokens":50}`
			}
			for range 50 {
				req, _ := newZZ(f, b)
				if req != 429 {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		}()
	}
	wg.Wait()
	f.idle()
	f.gw.mu.Lock()
	if len(f.gw.resv) != 0 {
		t.Errorf("leak %v", f.gw.resv)
	}
	f.gw.mu.Unlock()
	f.gw.billing.mu.Lock()
	if len(f.gw.billing.holds) != 0 {
		t.Errorf("holds %v", f.gw.billing.holds)
	}
	f.gw.billing.mu.Unlock()
	for id, c := range f.gw.ipUsage.Snapshot()[day(time.Now())] {
		if c.Input > 100 {
			t.Errorf("%s used %d free", id, c.Input)
		}
	}
}

func TestReviewPlain(t *testing.T) {
	for in, want := range map[string]string{`"\u0069mage"`: `"image"`, `\\u0069`: `\\u0069`, `\\\u0069`: `\\i`, `\u006`: `\u006`, `\u0022image`: `\u0022image`, `\u00`: `\u00`, `\u00e9\u005f`: `\u00e9_`, `\`: `\`, `\u+069`: `\u+069`} {
		if got := string(plainLetters([]byte(in))); got != want {
			t.Errorf("%s: %s", in, got)
		}
	}
}

// No max_tokens: a dear fallback must not leave room for a few words only.
func TestReviewNoLimitNotCutForFallback(t *testing.T) {
	f := zzPool(t, 0)
	f.gw.setSpec(&PoolSpec{Routes: map[string][]string{"ds": {"ring", "lyber"}}, Models: map[string]*ModelSpec{
		"ring":  {Free: true, Sell: Price{In: 0.1, Out: 0.5}},
		"lyber": {PassThrough: true, Sell: Price{In: 5, Out: 50}}}})
	setBalance(f, 10_000)
	resp, b := f.do("POST", chatURL, `{"model":"ds","messages":[{"role":"user","content":"hi"}]}`, f.bearer())
	if got := zzMax(t, f); resp.StatusCode != 200 || got < 8192 {
		t.Fatalf("%d %s: an answer of at most %d tokens, $0.01 pays for about 20000 at the pool's own model", resp.StatusCode, b, got)
	}
}
