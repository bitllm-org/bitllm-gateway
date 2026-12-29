package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func zzFallback(t *testing.T, daily int64) (*rrEnv, chan bool) {
	e := rrNew(t, 100_000_000, daily, 100_000)
	in, hold := make(chan bool, 4), make(chan struct{})
	open := sync.OnceFunc(func() { close(hold) })
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m struct{ Model string }
		raw, _ := io.ReadAll(r.Body)
		json.Unmarshal(raw, &m)
		w.Header().Set("Content-Type", "application/json")
		if m.Model == "ring" && len(raw) > 50_000 {
			w.WriteHeader(503)
			io.WriteString(w, `{"error":"busy"}`)
			return
		}
		if m.Model == "partner" {
			in <- true
			<-hold
		}
		fmt.Fprintf(w, `{"choices":[{"message":{"content":"okok"}}],"usage":{"prompt_tokens":%d,"completion_tokens":2}}`, len(raw)/4)
	}))
	t.Cleanup(up.Close)
	t.Cleanup(open)
	u := *e.g.cfg.Upstream
	u.Host = up.Listener.Addr().String()
	*e.g.cfg.Upstream = u
	e.open = open
	e.g.setSpec(&PoolSpec{Models: map[string]*ModelSpec{
		"ring":    {Free: true, Sell: Price{In: 1, Out: 1}},
		"partner": {Sell: Price{In: 10, Out: 10}, PassThrough: true},
	}, Routes: map[string][]string{"ds": {"ring", "partner"}}})
	return e, in
}

// The pool's model was busy, only the partner is left: the free tokens must be free again.
func TestFree3FallbackToPartnerKeepsReservation(t *testing.T) {
	e, in := zzFallback(t, 2_000_000)
	done := make(chan int)
	go func() {
		c, _ := e.ask(e.paid, "192.0.2.1:1", rrBody("ds", "x", 60_000, `,"max_tokens":80000`))
		done <- c
	}()
	<-in
	e.g.mu.Lock()
	held := e.g.resv[poolResv]
	e.g.mu.Unlock()
	code, msg := e.ask(e.free, "198.51.100.7:1", rrBody("ring", "", 20_000, `,"max_tokens":100`))
	e.open()
	<-done
	if held != 0 || code != 200 {
		t.Errorf("partner streams, %d free tokens still reserved; a free user got %d %s", held, code, msg)
	}
}

func zzPend(t *testing.T, b *Billing, n int) {
	t.Helper()
	if len(b.st.Unmatched) != 0 || len(b.st.Pending) != n {
		t.Fatalf("unmatched %+v pending %+v", b.st.Unmatched, b.st.Pending)
	}
}

func zzUSDC(t *testing.T) (*scanChain, *atomic.Bool, *Billing, *Invoice, *time.Time) {
	sc, short := bhShortBlockTime(t)
	now := scanEpoch
	b := scanOpen(t, t.TempDir(), sc, func() time.Time { return now })
	inv := scanInvoice(t, b, "k1", 5)
	sc.setBlockTime(990, scanEpoch.Add(10*time.Minute))
	sc.addLog(scanLog{Tx: "0xpay", Index: 0, Block: 990, Units: inv.Units})
	return sc, short, b, inv, &now
}

// one failed confirmation: holds
func TestFree3GapOneFail(t *testing.T) {
	sc, short, b, inv, now := zzUSDC(t)
	short.Store(true)
	scanOnce(t, b)
	zzPend(t, b, 1)
	*now = now.Add(30 * time.Hour)
	sc.setKnown(map[string]bool{})
	scanOnce(t, b)
	zzPend(t, b, 1)
	sc.setKnown(nil)
	short.Store(false)
	scanOnce(t, b)
	if b.Balance("k1") != inv.Units {
		t.Fatal("not credited")
	}
}

// confirmed, a failure, the gap, a failure
func TestFree3FailGapFail(t *testing.T) {
	sc, short, b, inv, now := zzUSDC(t)
	short.Store(true)
	scanOnce(t, b)
	sc.setKnown(map[string]bool{})
	*now = now.Add(30 * time.Second)
	scanOnce(t, b)
	*now = now.Add(30 * time.Hour)
	scanOnce(t, b)
	sc.setKnown(nil)
	short.Store(false)
	scanOnce(t, b)
	if b.Balance("k1") != inv.Units {
		t.Fatalf("confirmed payment went to a person after two failed confirmations 30 h apart: %+v", b.st.Unmatched)
	}
}

// The transfer is read again by the overlap and is pending too: confirmed twice in
// a round. First call fails, second confirms it: it must be credited.
func TestFree3ConfirmedInSameRoundExpires(t *testing.T) {
	sc, _, b, inv, now := zzUSDC(t)
	var n atomic.Int32
	n.Store(100)
	vs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if n.Add(-1) >= 0 {
			w.WriteHeader(502)
			return
		}
		req, _ := http.NewRequest("POST", sc.verifyURL, bytesR(raw))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			w.WriteHeader(502)
			return
		}
		defer res.Body.Close()
		io.Copy(w, res.Body)
	}))
	t.Cleanup(vs.Close)
	c := b.chains["base"]
	c.VerifyRPC = vs.URL
	b.chains["base"] = c
	scanOnce(t, b)
	zzPend(t, b, 1)
	*now = now.Add(25 * time.Hour)
	n.Store(1) // one hiccup, then fine
	scanOnce(t, b)
	scanOnce(t, b)
	if b.Balance("k1") != inv.Units {
		t.Fatalf("balance %d, unmatched %+v", b.Balance("k1"), b.st.Unmatched)
	}
}

// ETH: balance reads fail while a block with a payment waits.
func TestFree3ETHPendingGrows(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	now := base
	n := &bhNode{head: 100, txs: map[uint64][]ethTx{}, ts: map[uint64]uint64{}, know: true}
	v := &bhNode{head: 100, txs: n.txs, ts: n.ts}
	var nobal atomic.Bool
	ms := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var q struct{ Method string }
		json.Unmarshal(raw, &q)
		if nobal.Load() && q.Method == "eth_getBalance" {
			w.WriteHeader(502)
			return
		}
		r.Body = io.NopCloser(bytesR(raw))
		n.serve(w, r)
	}))
	defer ms.Close()
	var calls atomic.Int32
	vs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); v.serve(w, r) }))
	defer vs.Close()
	b := ethBilling(t, ms.URL)
	c := b.chains["ethereum"]
	c.VerifyRPC = vs.URL
	b.chains["ethereum"] = c
	b.now = func() time.Time { return now }
	b.SetETHPrice(2000, base)
	b.scanETH(t.Context(), c)
	inv, err := b.NewInvoice("k", "ethereum", 10, "ETH")
	if err != nil {
		t.Fatal(err)
	}
	n.ts[99] = uint64(base.Add(time.Minute).Unix())
	n.txs[99] = []ethTx{{Hash: "0xpay", From: "0xbuyer", To: testPayTo, Value: fmt.Sprintf("0x%x", inv.Units*1e9), BlockNumber: "0x63"}}
	n.head, v.head = 102, 102
	nobal.Store(true)
	for range 20 {
		now = now.Add(30 * time.Second)
		b.scanETH(t.Context(), c)
	}
	if p := len(b.st.Pending); p > 1 {
		calls.Store(0)
		b.scanETH(t.Context(), c)
		t.Errorf("one payment is %d pending entries; %d second-RPC calls a round", p, calls.Load())
	}
	nobal.Store(false)
	v.know = true
	b.scanETH(t.Context(), c)
	b.scanETH(t.Context(), c)
	if want := inv.Units - int64(float64(inv.Units)*0.01+0.5); b.st.ETH["k"] != want || len(b.st.Unmatched) != 0 || len(b.st.Pending) != 0 {
		t.Errorf("credited %d want %d; %+v %+v", b.st.ETH["k"], want, b.st.Unmatched, b.st.Pending)
	}
}

// The file is saved between the load at start and the watcher's first read.
func TestFree3SpecSavedDuringStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pool.json")
	writeSpec(t, path, fmt.Sprintf(specJSON, "0.005"))
	spec, err := LoadSpec(path)
	if err != nil {
		t.Fatal(err)
	}
	g := &Gateway{}
	g.setSpec(spec)
	writeSpec(t, path, fmt.Sprintf(specJSON, "0.02")) // OpenWorkLog etc. run here in serve
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go g.watchSpec(ctx, path, 10*time.Millisecond)
	waitPrice(t, g, 0.02)
}

// same size and time, new content; unreadable for a while
func TestFree3SpecSameTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pool.json")
	writeSpec(t, path, fmt.Sprintf(specJSON, "0.005"))
	st, _ := os.Stat(path)
	spec, _ := LoadSpec(path)
	g := &Gateway{}
	g.setSpec(spec)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go g.watchSpec(ctx, path, 10*time.Millisecond)
	time.Sleep(40 * time.Millisecond)
	os.Remove(path)
	time.Sleep(40 * time.Millisecond)
	writeSpec(t, path+"2", fmt.Sprintf(specJSON, "0.006"))
	os.Chtimes(path+"2", st.ModTime(), st.ModTime())
	os.Rename(path+"2", path)
	waitPrice(t, g, 0.006)
}
