package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A provider that offers the pool's own weights is spot-checked by the
// pool's node under the network model name ("std"), and its work is logged
// under the listed name ("std@<node>"). The audit state must still be found.
func TestOfferSameWeightsAuditPaid(t *testing.T) {
	dir := t.TempDir()
	const provider = "12D3KooWtestprovider"
	const hash = "abc123"
	spec := `{"name":"p","holdback_days":14,"models":{"std":{` +
		`"weights_sha256":"` + hash + `",` +
		`"pay_usd_per_m":{"fast":{"in":1,"out":4},"economy":{"in":0.5,"out":2}},` +
		`"fast":{"max_ttft_ms":2000,"min_tok_s":20}}}}`
	if err := os.WriteFile(filepath.Join(dir, "pool.json"), []byte(spec), 0o600); err != nil {
		t.Fatal(err)
	}
	offers := `[{"node":"` + provider + `","model":"std","price_usd_per_m":{"in":10,"out":20},` +
		`"weights":"org/m@main","checked":{"repo":"org/m","revision":"deadbeef","weights_sha256":"` + hash + `","files":1},"ts":1}]`
	if err := os.WriteFile(filepath.Join(dir, "offers.json"), []byte(offers), 0o600); err != nil {
		t.Fatal(err)
	}
	wl, err := OpenWorkLog(filepath.Join(dir, "work.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	price := Price{In: 10, Out: 20}
	wl.Add(Work{TS: time.Now().UTC().AddDate(0, 0, -40), Model: "std@" + provider, Provider: provider, Out: 1_000_000, Price: &price})
	wl.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/audits":
			json.NewEncoder(w).Encode(map[string]any{"enabled": true, "peers": []any{
				map[string]any{"peer": provider, "model": "std", "state": "pass"},
			}})
		case "/credits":
			json.NewEncoder(w).Encode([]any{
				map[string]any{"owner": "0x1111111111111111111111111111111111111111", "nodes": []any{map[string]any{"node": provider}}},
			})
		}
	}))
	defer srv.Close()

	to := time.Now().UTC().Truncate(24 * time.Hour)
	st, _, _, err := prepareStatement(dir, filepath.Join(dir, "pool.json"), srv.URL, to, 0)
	if err != nil {
		t.Fatal(err)
	}
	const owner = "0x1111111111111111111111111111111111111111"
	if got := st.PayTo[owner]; got != 20 {
		t.Fatalf("provider paid %v USD, want 20 (work after holdback, spot checks passed); lines: %+v", got, st.Lines)
	}
}
