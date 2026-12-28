package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Two providers whose payout address is the same address written in a
// different letter case: one owner is paid, the other amount is carried
// over (below -min-payout). The carried-over provider work must not be
// marked settled, or its money is lost for good.
func TestCaseVariantOwnerCarryIsNotLost(t *testing.T) {
	dir := t.TempDir()
	lower := "0x" + strings.Repeat("a", 40)
	upper := "0x" + strings.Repeat("A", 40) // same address, other case
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/audits":
			json.NewEncoder(w).Encode(map[string]any{"enabled": true, "peers": []any{}})
		case "/credits":
			json.NewEncoder(w).Encode([]any{
				map[string]any{"owner": upper, "nodes": []any{map[string]any{"node": "P"}}},
				map[string]any{"owner": lower, "nodes": []any{map[string]any{"node": "Q"}}},
			})
		}
	}))
	t.Cleanup(node.Close)
	// trusted model: paid without checks or holdback
	spec := `{"name":"t","models":{"m":{"verify":"trusted","pay_usd_per_m":{"fast":{"out":4},"economy":{"out":2}}}}}`
	os.WriteFile(filepath.Join(dir, "pool.json"), []byte(spec), 0o600)
	wl, _ := OpenWorkLog(filepath.Join(dir, "work.jsonl"))
	old := time.Now().UTC().AddDate(0, 0, -3)
	wl.Add(Work{TS: old, Model: "m", Provider: "P", Out: 300_000})   // $0.60 to the shared address
	wl.Add(Work{TS: old, Model: "m", Provider: "Q", Out: 1_500_000}) // $3.00 to the same address
	wl.Close()

	type sent struct {
		to    string
		units int64
		eth   bool
	}
	var got []sent
	txn := 0
	c := &settleCfg{data: dir, specPath: filepath.Join(dir, "pool.json"), node: node.URL,
		minPayout: 1, chain: defaultChains[2], skip: map[string]bool{}}
	c.sendFn = func(_ ChainCfg, addr string, units int64, eth bool) (string, bool, error) {
		txn++
		got = append(got, sent{addr, units, eth})
		return "0x" + strings.Repeat(strconv.Itoa(txn), 32), true, nil
	}
	to := time.Now().UTC().Truncate(24 * time.Hour)
	if err := settlePayouts(c, to); err != nil {
		t.Fatal(err)
	}
	// More work for P, enough on its own to clear -min-payout next day.
	wl2, _ := OpenWorkLog(filepath.Join(dir, "work.jsonl"))
	wl2.Add(Work{TS: to, Model: "m", Provider: "P", Out: 500_000}) // $1.00
	wl2.Close()
	if err := settlePayouts(c, to.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	// The owner address is owed $0.60 + $3.00 + $1.00 = $4.60 in all, and
	// every transfer goes to that same address: all of it must be sent.
	var total int64
	for _, s := range got {
		if s.eth || strings.ToLower(s.to) != lower {
			t.Fatal("transfer to " + s.to + " eth=" + fmt.Sprint(s.eth) + ", want USDC to " + lower)
		}
		total += s.units
	}
	if total != 4_600_000 {
		t.Fatal("paid " + strconv.FormatInt(total, 10) + " micro-USDC in all, want 4600000 ($4.60): the $0.60 carried over was marked settled and lost; transfers " + fmt.Sprint(got))
	}
}
