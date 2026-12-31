package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ethModelRig: one provider P, paid to ownrA, serving a single model, and a send
// that goes out with an unknown result.
func ethModelRig(t *testing.T, model string) (*settleCfg, string) {
	dir := t.TempDir()
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/audits":
			json.NewEncoder(w).Encode(map[string]any{"enabled": true, "peers": []any{}})
		case "/credits":
			json.NewEncoder(w).Encode([]any{
				map[string]any{"owner": ownrA, "nodes": []any{map[string]any{"node": "P"}}},
			})
		}
	}))
	t.Cleanup(node.Close)
	spec := `{"name":"t","models":{"` + model + `":{"verify":"trusted","pay_usd_per_m":{"fast":{"out":4},"economy":{"out":2}}}}}`
	os.WriteFile(filepath.Join(dir, "pool.json"), []byte(spec), 0o600)
	wl, _ := OpenWorkLog(filepath.Join(dir, "work.jsonl"))
	wl.Add(Work{TS: time.Now().UTC().AddDate(0, 0, -3), Model: model, Provider: "P", Out: 1_000_000}) // 2 USD
	wl.Close()
	c := &settleCfg{data: dir, specPath: filepath.Join(dir, "pool.json"), node: node.URL, minPayout: 1,
		minPayoutETH: 0.0005, chain: defaultChains[2], skip: map[string]bool{}}
	c.sendFn = func(ChainCfg, string, int64, bool) (string, bool, error) {
		return "0x" + strings.Repeat("ab", 32), true, os.ErrDeadlineExceeded // went out, result unknown
	}
	return c, dir
}

// A payout whose transfer has no known result has paid nobody: the work it was
// for must stay unsettled in the ledger.
func TestUnknownPayoutLeavesWorkUnsettled(t *testing.T) {
	for _, tc := range []struct {
		model string
		key   string
	}{{"m", "P\x00m"}, {"eth", "P\x00eth"}} {
		t.Run(tc.model, func(t *testing.T) {
			c, dir := ethModelRig(t, tc.model)
			to := time.Now().UTC().Truncate(24 * time.Hour)
			if err := settlePayouts(c, to); err != nil {
				t.Fatal(err)
			}
			l, err := loadLedger(filepath.Join(dir, "payouts-ledger.json"))
			if err != nil {
				t.Fatal(err)
			}
			j, err := readJournal(dir)
			if err != nil || len(j) == 0 {
				t.Fatalf("no payout transfer on record: %v %v", j, err)
			}
			if when, ok := l.Settled[tc.key]; ok {
				t.Fatalf("work of model %q marked settled at %v although the transfer's result is unknown (nobody is known to have been paid)", tc.model, when)
			}
			owed, err := readOwed(dir)
			if err != nil || len(owed) != 1 {
				t.Fatalf("settle-owed.json: %v %v", owed, err)
			}
			for id, o := range owed {
				if o.Settle[tc.key].IsZero() {
					t.Fatalf("the payout's note %s does not hold the work it paid for (%q): settle %v", id, tc.key, o.Settle)
				}
			}
		})
	}
}

// A note from before the change: its ETH payout also names P+eth, the USDC part
// of model eth. When that ETH lands, the USDC work must not count as paid.
func TestOldNoteOfEthModel(t *testing.T) {
	c, dir := ethModelRig(t, "eth") // 2 USD of USDC work on model eth, unpaid
	to := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	id, tx := to.Format(time.DateOnly)+":"+ownrA+":eth", failTx(5)
	c.noteOwed(id, owedPayout{Who: ownrA, Amount: 0.001, To: to, Chain: c.chain.Name, Tx: tx,
		Settle: map[string]time.Time{"P\x00m\x00eth": to, "P\x00eth": to}})
	appendJournal(dir, journalEntry{Kind: "payout", ID: id, To: ownrA, Units: 1_000_000, Currency: curETH, Chain: c.chain.Name, Stage: "sent", Tx: tx, At: to})
	if err := c.recordPayouts(); err != nil {
		t.Fatal(err)
	}
	l, _ := loadLedger(filepath.Join(dir, "payouts-ledger.json"))
	if _, ok := l.Settled["P\x00eth"]; ok {
		t.Error("USDC work of model eth is settled by an ETH payout: nobody was paid for it")
	}
}
