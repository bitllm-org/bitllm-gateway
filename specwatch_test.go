package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const specJSON = `{"name":"t","models":{"m":{"pay_usd_per_m":{"fast":{"in":0.004,"out":3},"economy":{"in":0.002,"out":2}},"price_usd_per_m":{"in":%s,"out":4}}}}`

func writeSpec(t *testing.T, path, body string) {
	t.Helper()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

func waitPrice(t *testing.T, g *Gateway, want float64) {
	t.Helper()
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if g.sellPrice("m").In == want {
			return
		}
	}
	t.Fatalf("price in = %v, want %v", g.sellPrice("m").In, want)
}

// The operator changes a price by saving pool.json, without a restart; a
// broken file keeps the last good spec (12-17: ring and Studio prices).
func TestSpecHotReload(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pool.json")
	writeSpec(t, path, fmt.Sprintf(specJSON, "0.005"))
	spec, err := LoadSpec(path)
	if err != nil {
		t.Fatal(err)
	}
	g := &Gateway{}
	g.setSpec(spec)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go g.watchSpec(ctx, path, 10*time.Millisecond)

	time.Sleep(30 * time.Millisecond) // a size change alone must be seen too
	writeSpec(t, path, fmt.Sprintf(specJSON, "0.02"))
	waitPrice(t, g, 0.02)

	writeSpec(t, path, `{"models":{"m":{"pay_usd_per_m":{}}}}`) // no lanes: refused
	time.Sleep(100 * time.Millisecond)
	if got := g.sellPrice("m").In; got != 0.02 {
		t.Fatalf("a bad spec replaced the good one: price in %v", got)
	}
	writeSpec(t, path, fmt.Sprintf(specJSON, "0.03"))
	waitPrice(t, g, 0.03)
}

// Work is paid at the pay recorded when it was served, not at today's spec.
func TestPayoutUsesRecordedPay(t *testing.T) {
	spec := testSpec()
	spec.Trusted = []string{"OWN"}
	to := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	w := Work{TS: to.AddDate(0, 0, -1), Model: "m", Provider: "OWN", Out: 1_000_000,
		Pay: map[string]Price{laneFast: {Out: 8}, laneEconomy: {Out: 3}}}
	st := BuildStatement(spec, []Work{w}, to, nil, nil, nil)
	if l, ok := find(st, "OWN", statusPaid); !ok || l.USD != 3 {
		t.Fatalf("want the recorded economy pay 3, got %+v", st.Lines)
	}
}
