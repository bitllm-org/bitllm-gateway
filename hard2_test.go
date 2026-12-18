package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// hard2GateBody blocks its first Read until release is closed, so an upload
// can be held open while other requests are made.
type hard2GateBody struct {
	body    string
	release chan struct{}
	started chan struct{}
	once    sync.Once
}

func (b *hard2GateBody) Read(p []byte) (int, error) {
	b.once.Do(func() { close(b.started) })
	<-b.release
	if b.body == "" {
		return 0, io.EOF
	}
	n := copy(p, b.body)
	b.body = b.body[n:]
	return n, nil
}

type hard2Result struct {
	code int
	hdr  http.Header
	body string
}

func hard2IPHdr(ip string) hdr {
	h := hdr{}
	h["CF-Connecting-IP"] = ip
	return h
}

func hard2Post(g *Gateway, body io.Reader, key, ip string) hard2Result {
	req := httptest.NewRequest("POST", chatURL, body)
	req.Header.Set("Authorization", "Bearer "+key)
	if ip != "" {
		req.Header.Set("CF-Connecting-IP", ip)
	}
	rec := httptest.NewRecorder()
	g.serveAPI(rec, req)
	return hard2Result{rec.Code, rec.Header(), rec.Body.String()}
}

// One address can mint several free keys, so its uploads must not take every
// global read slot: 4 bodies at once per address, released on every path.
func TestHard2ReadIPLimit(t *testing.T) {
	f := newFixture(t, Config{ClientIPHeader: "CF-Connecting-IP"}, nil)
	keysPath := filepath.Join(f.dir, "keys.json")
	toks := []string{f.key}
	for range 5 {
		_, tok, err := CreateKey(keysPath, "anon", "")
		if err != nil {
			t.Fatal(err)
		}
		toks = append(toks, tok)
	}
	f.gw.auth.(*KeyStore).checked = time.Time{}
	os.Chtimes(keysPath, time.Now(), time.Now().Add(2*time.Second))

	const ipA, ipB = "203.0.113.7", "198.51.100.9"
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()

	bodies := make([]*hard2GateBody, 4)
	results := make([]hard2Result, 4)
	var wg sync.WaitGroup
	for i := range bodies {
		bodies[i] = &hard2GateBody{body: oaBody, release: release, started: make(chan struct{})}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = hard2Post(f.gw, bodies[i], toks[i], ipA)
		}(i)
	}
	for i, b := range bodies {
		select {
		case <-b.started:
		case <-time.After(2 * time.Second):
			t.Fatalf("upload %d never read its body", i)
		}
	}

	got := hard2Post(f.gw, strings.NewReader(oaBody), toks[4], ipA)
	if got.code != http.StatusTooManyRequests || got.hdr.Get("Retry-After") != "2" {
		t.Fatalf("5th upload from one address: %d retry %q %s", got.code, got.hdr.Get("Retry-After"), got.body)
	}
	if typ, code := openAIError(t, got.body); typ != "rate_limit_error" || code != "concurrency_limit" {
		t.Fatalf("5th upload error shape: %s", got.body)
	}
	if got := hard2Post(f.gw, strings.NewReader(oaBody), toks[5], ipB); got.code != http.StatusOK {
		t.Fatalf("upload from another address: %d %s", got.code, got.body)
	}

	unblock()
	wg.Wait()
	for i, r := range results {
		if r.code != http.StatusOK {
			t.Fatalf("held upload %d: %d %s", i, r.code, r.body)
		}
	}
	f.gw.mu.Lock()
	inflight, slots := len(f.gw.inflight), len(f.gw.readSlots)
	f.gw.mu.Unlock()
	if inflight != 0 || slots != 0 {
		t.Fatalf("slots leaked: inflight=%d readSlots=%d", inflight, slots)
	}
}

// Reports are limited per client address before the signature is checked or
// work.jsonl read, so fresh node keys cannot multiply the work.
func TestHard2ReportIPLimit(t *testing.T) {
	f := newFixture(t, Config{ClientIPHeader: "CF-Connecting-IP"}, nil)
	f.gw.workPath = filepath.Join(f.dir, "work.jsonl")
	if err := os.WriteFile(f.gw.workPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	const ipA, ipB = "203.0.113.7", "198.51.100.9"
	bad, _ := json.Marshal(&AbuseReport{Node: "bad-node", At: now.Add(-time.Minute).Unix(), Category: "other", Reason: "r", TS: now.Unix()})
	for i := 0; i < 20; i++ {
		resp, body := f.do("POST", "/providers/report", string(bad), hard2IPHdr(ipA))
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("report %d from %s: %d %s", i+1, ipA, resp.StatusCode, body)
		}
	}
	resp, body := f.do("POST", "/providers/report", string(bad), hard2IPHdr(ipA))
	low := strings.ToLower(body)
	if resp.StatusCode != http.StatusTooManyRequests || !strings.Contains(low, "report") || !strings.Contains(low, "address") {
		t.Fatalf("21st report from one address: %d %s", resp.StatusCode, body)
	}

	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	node := nodeID(priv.Public().(ed25519.PublicKey))
	rp := &AbuseReport{Node: node, At: now.Add(-time.Minute).Unix(), Category: "other", Reason: "r", TS: now.Unix()}
	rp.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(priv, rp.Message()))
	js, _ := json.Marshal(rp)
	resp, body = f.do("POST", "/providers/report", string(js), hard2IPHdr(ipB))
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "no request") {
		t.Fatalf("report from another address: %d %s", resp.StatusCode, body)
	}
}

// The daily global report cap bounds work even when every report comes from
// a new address and has a fresh node key.
func TestHard2ReportGlobalLimit(t *testing.T) {
	f := newFixture(t, Config{ClientIPHeader: "CF-Connecting-IP"}, nil)
	now := time.Now().Unix()
	bad, _ := json.Marshal(&AbuseReport{Node: "bad-node", At: now, Category: "other", Reason: "r", TS: now})
	for i := 0; i < 500; i++ {
		ip := fmt.Sprintf("10.0.0.%d", i/20+1) // 20 reports per address, 25 addresses
		resp, body := f.do("POST", "/providers/report", string(bad), hard2IPHdr(ip))
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("report %d from %s: %d %s", i+1, ip, resp.StatusCode, body)
		}
	}
	resp, body := f.do("POST", "/providers/report", string(bad), hard2IPHdr("10.0.1.1"))
	if resp.StatusCode != http.StatusTooManyRequests || !strings.Contains(strings.ToLower(body), "pool") {
		t.Fatalf("501st report: %d %s", resp.StatusCode, body)
	}
}

// dayLimit keeps its per-day map bounded at 10000 ids: new ids are refused,
// known ids keep counting up to their own max.
func TestHard2DayLimitBounded(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	d := dayLimit{max: 2}
	for i := 0; i < 10000; i++ {
		if !d.allow(fmt.Sprintf("id-%d", i), now) {
			t.Fatalf("id-%d refused below the map bound", i)
		}
	}
	if len(d.n) != 10000 {
		t.Fatalf("map has %d ids, want 10000", len(d.n))
	}
	if d.allow("new-id", now) {
		t.Fatal("a new id was allowed after the map reached 10000 entries")
	}
	if !d.allow("id-0", now) {
		t.Fatal("a known id stopped counting once the map was full")
	}
	if got := d.n["id-0"]; got != 2 {
		t.Fatalf("known id count = %d, want 2", got)
	}
	if d.allow("id-0", now) {
		t.Fatal("a known id passed its max")
	}
	if len(d.n) != 10000 {
		t.Fatalf("refused new ids were added: %d entries", len(d.n))
	}
}

// A new UTC day clears both the counts and the map bound.
func TestHard2DayLimitRollover(t *testing.T) {
	day1 := time.Date(2026, 12, 18, 23, 59, 0, 0, time.UTC)
	day2 := day1.Add(2 * time.Minute)
	d := dayLimit{max: 1}
	if !d.allow("id", day1) || d.allow("id", day1) {
		t.Fatal("limit not enforced within a day")
	}
	for i := 1; i < 10000; i++ {
		d.allow(fmt.Sprintf("fill-%d", i), day1)
	}
	if d.allow("fresh", day1) {
		t.Fatal("new id allowed past the 10000-entry map bound")
	}
	if !d.allow("id", day2) || !d.allow("fresh", day2) {
		t.Fatal("day rollover did not reset the counters")
	}
	if len(d.n) != 2 {
		t.Fatalf("old day's ids kept: %d entries", len(d.n))
	}
}
