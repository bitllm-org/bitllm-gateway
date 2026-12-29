package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type rrEnv struct {
	g       *Gateway
	b       *Billing
	id, dir string
	paid    string
	free    string // second key, no balance
	hold    chan struct{}
	in      chan string
	open    func()
	models  []string
}

// rrNew: a gateway whose upstream answers "in=<body>/4 tokens, 2 out", and keeps
// requests with "HOLD" in the text open until hold is closed.
func rrNew(t *testing.T, bal, daily, pool int64) *rrEnv {
	e := &rrEnv{hold: make(chan struct{}), in: make(chan string, 16)}
	spec := &PoolSpec{
		Models: map[string]*ModelSpec{
			"ring":    {Free: true, Sell: Price{In: 10, Out: 10}},
			"partner": {Sell: Price{In: 1, Out: 1}, PassThrough: true},
		},
		Routes: map[string][]string{"ds": {"ring", "partner"}},
	}
	g, _, tok, id, b, _ := metGW(t, spec, bal, daily, func(w http.ResponseWriter, raw []byte) {
		if strings.Contains(string(raw), "HOLD") {
			var m struct{ Model string }
			json.Unmarshal(raw, &m)
			e.in <- m.Model
			<-e.hold
		}
		w.Header().Set("Content-Type", "application/json")
		b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": "okok"}}},
			"usage": map[string]any{"prompt_tokens": len(raw) / 4, "completion_tokens": 2}})
		w.Write(b)
	})
	e.g, e.b, e.id, e.paid = g, b, id, tok
	e.open = sync.OnceFunc(func() { close(e.hold) })
	t.Cleanup(e.open)
	e.dir = filepath.Dir(g.workPath)
	if pool > 0 {
		s, _ := OpenUsage(filepath.Join(e.dir, "pool.json"))
		g.ipUsage = s
		g.free = &freePool{limit: pool, store: s}
	}
	_, e.free, _ = CreateKey(filepath.Join(e.dir, "keys.json"), "test:b", "")
	g.auth, _ = OpenKeyStore(filepath.Join(e.dir, "keys.json"))
	return e
}

func (e *rrEnv) ask(tok, from, body string) (int, string) {
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.RemoteAddr = from
	rec := httptest.NewRecorder()
	e.g.Handler().ServeHTTP(rec, req)
	b, _ := io.ReadAll(rec.Body)
	return rec.Code, string(b)
}

func rrBody(model, mark string, bytes int, extra string) string {
	return `{"model":"` + model + `"` + extra + `,"messages":[{"role":"user","content":"` + mark + strings.Repeat("word ", bytes/5) + `"}]}`
}

// One paid request in flight (15k tokens, no limit named) must not make the pool
// tell another user, at another address, that today's free tokens are gone.
func TestReview2PaidInFlightRefusesFreeUser(t *testing.T) {
	e := rrNew(t, 100_000_000, 2_000_000, 100_000)
	done := make(chan int)
	go func() { c, _ := e.ask(e.paid, "192.0.2.1:1", rrBody("ring", "HOLD", 60_000, "")); done <- c }()
	<-e.in
	code, msg := e.ask(e.free, "198.51.100.7:1", rrBody("ring", "", 40_000, `,"max_tokens":100`))
	e.open()
	<-done
	if code != 200 {
		t.Errorf("a free request of 10k tokens, with 85k of the pool's 100k free tokens really unspent: %d %s", code, msg)
	}
}

// A paid request that goes to the partner first uses no free token there, so
// the free tokens it might need after a failover must not stop free users.
func TestReview2PartnerFirstBlocksFreeUser(t *testing.T) {
	e := rrNew(t, 100_000_000, 2_000_000, 100_000)
	done := make(chan int)
	go func() {
		c, _ := e.ask(e.paid, "192.0.2.1:1", rrBody("ds", "HOLD", 60_000, `,"max_tokens":40000`))
		done <- c
	}()
	if m := <-e.in; m != "partner" {
		t.Fatal(m)
	}
	code, msg := e.ask(e.free, "198.51.100.7:1", rrBody("ring", "", 40_000, `,"max_tokens":100`))
	e.open()
	<-done
	if code != 200 {
		t.Errorf("free user refused while nothing of the pool is spent: %d %s", code, msg)
	}
}

// Three parallel requests of one key, 15k tokens each and 100 of answer, fit its
// 100k free tokens: they cost nothing.
func TestReview2ParallelChargedThoughFreeLeft(t *testing.T) {
	e := rrNew(t, 100_000_000, 100_000, 0)
	done := make(chan int)
	for range 2 {
		go func() {
			c, _ := e.ask(e.paid, "192.0.2.1:1", rrBody("ring", "HOLD", 60_000, `,"max_tokens":100`))
			done <- c
		}()
		<-e.in
	}
	if c, m := e.ask(e.paid, "192.0.2.1:1", rrBody("ring", "", 60_000, `,"max_tokens":100`)); c != 200 {
		t.Fatal(c, m)
	}
	e.open()
	<-done
	<-done
	if spent := 100_000_000 - e.b.Balance(e.id); spent != 0 {
		t.Errorf("charged %d micro-USD; the day's use is %d of 100000 free tokens", spent, e.g.usage.Today(e.id).Total())
	}
	if len(e.g.resv) != 0 || len(e.b.holds) != 0 {
		t.Errorf("leak %v %v", e.g.resv, e.b.holds)
	}
}

// A key with ETH while the price feed is out still has a balance: not marked.
func TestReview2ETHBalanceNoPriceTagged(t *testing.T) {
	var last string
	spec := &PoolSpec{Trusted: []string{"N"}, Models: map[string]*ModelSpec{"m": {Free: true, NetModel: "m", Peer: "N", Sell: Price{In: 1, Out: 1}}}}
	g, srv, tok, id, b, _ := metGW(t, spec, 0, 2_000_000, func(w http.ResponseWriter, raw []byte) {
		last = string(raw)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":7,"completion_tokens":1}}`)
	})
	g.stakers = &Stakers{salt: make([]byte, 32)}
	b.mu.Lock()
	b.st.ETH[id] = 5_000_000
	b.mu.Unlock()
	b.SetETHPrice(2000, time.Now().Add(-4*time.Hour)) // too old to use
	if c := post(t, srv, tok, `{"model":"m","max_tokens":10,"messages":[]}`); c != 200 {
		t.Fatal(c)
	}
	if strings.Contains(last, `"user"`) {
		t.Errorf("a key holding 0.005 ETH was marked for the abuse check: %s", last)
	}
}

// Same, the first at the partner.
func TestReview2PartnerInFlightMakesFreeCost(t *testing.T) {
	e := rrNew(t, 100_000_000, 100_000, 0)
	done := make(chan int)
	go func() {
		c, _ := e.ask(e.paid, "192.0.2.1:1", rrBody("ds", "HOLD", 60_000, `,"max_tokens":40000`))
		done <- c
	}()
	<-e.in
	if c, m := e.ask(e.paid, "192.0.2.1:1", rrBody("ring", "", 60_000, `,"max_tokens":100`)); c != 200 {
		t.Fatal(c, m)
	}
	spent := 100_000_000 - e.b.Balance(e.id)
	e.open()
	<-done
	if spent != 0 {
		t.Errorf("charged %d micro-USD for a request on the free model with no free token used yet", spent)
	}
}
