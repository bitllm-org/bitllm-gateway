package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 12-21: pool.json paid 0.012 per million input against a 0.005 sell price;
// a provider with a long prompt would have drawn USDC out of the pool.
func TestPayCap(t *testing.T) {
	def := Price{In: 0.005, Cached: 0.001, Out: 0.25}
	load := func(t *testing.T, body string) *PoolSpec {
		t.Helper()
		path := filepath.Join(t.TempDir(), "pool.json")
		writeSpec(t, path, body)
		sp, err := LoadSpec(path)
		if err != nil {
			t.Fatal(err)
		}
		return sp
	}
	// The live spec of 12-21: every input pay above the sell price.
	old := load(t, `{"models":{"m":{"pay_usd_per_m":{"fast":{"in":0.012,"cached_in":0.0032,"out":0.16},"economy":{"in":0.006,"cached_in":0.0016,"out":0.08}},"price_usd_per_m":{"in":0.005,"cached_in":0.001,"out":0.25}}}}`)
	err := old.checkPayCap(def)
	if err == nil {
		t.Fatal("pay above the sell price was accepted")
	}
	for _, want := range []string{"lane fast in: pays 0.012", "lane fast cached_in", "lane economy in", "lane economy cached_in"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not name %q:\n%v", want, err)
		}
	}
	if strings.Contains(err.Error(), "out:") {
		t.Errorf("out (0.16 <= 0.25/1.25) was reported:\n%v", err)
	}

	// Exactly sell / 1.25 is allowed (no float noise).
	ok := `{"models":{"m":{"pay_usd_per_m":{"fast":{"in":0.004,"cached_in":0.0008,"out":0.2},"economy":{"in":0.002,"cached_in":0.0004,"out":0.08}},"price_usd_per_m":{"in":0.005,"cached_in":0.001,"out":0.25}}}}`
	if err := load(t, ok).checkPayCap(def); err != nil {
		t.Fatal(err)
	}
	// No price_usd_per_m: checked against the gateway's defaults.
	noSell := `{"models":{"m":{"pay_usd_per_m":{"fast":{"in":0.004,"out":0.21},"economy":{"in":0.002,"out":0.08}}}}}`
	if err := load(t, noSell).checkPayCap(def); err == nil || !strings.Contains(err.Error(), "lane fast out") {
		t.Fatalf("default sell price not used: %v", err)
	}
	if err := load(t, noSell).checkPayCap(Price{In: 0.01, Out: 1}); err != nil {
		t.Fatal(err)
	}
	// Cached pay is paid at no more than input pay, so a high cached_in
	// counts as the input pay.
	if err := load(t, `{"models":{"m":{"pay_usd_per_m":{"fast":{"in":0.0008,"cached_in":0.5,"out":0.2},"economy":{"in":0.0008,"out":0.2}},"price_usd_per_m":{"in":0.005,"cached_in":0.001,"out":0.25}}}}`).checkPayCap(def); err != nil {
		t.Fatal(err)
	}
	// pass_through: the partner is paid the sell price, not pay.
	if err := load(t, `{"models":{"p":{"pass_through":true,"pay_usd_per_m":{"fast":{"in":9,"out":9}},"price_usd_per_m":{"in":1,"out":2}}}}`).checkPayCap(def); err != nil {
		t.Fatal(err)
	}
}

// A saved pool.json that pays above the sell price keeps the last good spec.
func TestPayCapOnReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pool.json")
	writeSpec(t, path, `{"models":{"m":{"pay_usd_per_m":{"fast":{"in":0.004,"out":0.2},"economy":{"in":0.002,"out":0.1}}}}}`)
	sp, err := LoadSpec(path)
	if err != nil {
		t.Fatal(err)
	}
	g := &Gateway{defaultSell: Price{In: 0.005, Cached: 0.001, Out: 0.25}}
	g.setSpec(sp)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go g.watchSpec(ctx, path, 10*time.Millisecond)
	time.Sleep(30 * time.Millisecond)
	writeSpec(t, path, `{"models":{"m":{"pay_usd_per_m":{"fast":{"in":0.012,"out":0.2},"economy":{"in":0.002,"out":0.1}}}}}`)
	time.Sleep(100 * time.Millisecond)
	if got := g.sp().Models["m"].Pay[laneFast].In; got != 0.004 {
		t.Fatalf("a spec paying above the sell price was loaded: fast in %v", got)
	}
}
