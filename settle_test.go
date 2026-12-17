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

func settleFixture(t *testing.T) (*settleCfg, *[]string) {
	dir := t.TempDir()
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/audits":
			json.NewEncoder(w).Encode(map[string]any{"enabled": true, "peers": []any{}})
		case "/credits":
			json.NewEncoder(w).Encode([]any{
				map[string]any{"owner": "0xAAAA000000000000000000000000000000000001", "nodes": []any{map[string]any{"node": "P"}}},
				map[string]any{"owner": "0xBBBB000000000000000000000000000000000002", "nodes": []any{map[string]any{"node": "OWN"}}},
			})
		}
	}))
	t.Cleanup(node.Close)
	spec := `{"name":"t","models":{"m":{"verify":"trusted","pay_usd_per_m":{"fast":{"out":4},"economy":{"out":2}}}}}`
	os.WriteFile(filepath.Join(dir, "pool.json"), []byte(spec), 0o600)
	wl, _ := OpenWorkLog(filepath.Join(dir, "work.jsonl"))
	old := time.Now().UTC().AddDate(0, 0, -3)
	wl.Add(Work{TS: old, Model: "m", Provider: "P", Out: 1_000_000})   // 2 USD to P's owner
	wl.Add(Work{TS: old, Model: "m", Provider: "OWN", Out: 1_000_000}) // the pool's own
	wl.Add(Work{TS: old, Model: "m", Provider: "Q", Out: 1_000_000})   // unclaimed: held
	wl.Close()
	var sent []string
	c := &settleCfg{data: dir, specPath: filepath.Join(dir, "pool.json"), node: node.URL, minPayout: 1,
		chain: defaultChains[2], skip: map[string]bool{"0xbbbb000000000000000000000000000000000002": true}}
	c.sendFn = func(ch ChainCfg, addr string, units int64, _ bool) (string, bool, error) {
		sent = append(sent, addr)
		return "0xtx" + addr[2:6], true, nil
	}
	return c, &sent
}

func TestSettlePayoutsOnce(t *testing.T) {
	c, sent := settleFixture(t)
	to := time.Now().UTC().Truncate(24 * time.Hour)
	if err := settlePayouts(c, to); err != nil {
		t.Fatal(err)
	}
	if len(*sent) != 1 || (*sent)[0] != "0xaaaa000000000000000000000000000000000001" {
		t.Fatalf("sent %v, want one transfer to P's owner", *sent)
	}
	// again: nothing new is owed
	if err := settlePayouts(c, to); err != nil {
		t.Fatal(err)
	}
	if len(*sent) != 1 {
		t.Fatalf("paid twice: %v", *sent)
	}
	l, _ := loadLedger(filepath.Join(c.data, "payouts-ledger.json"))
	if l.Runs[0].Txs["0xAAAA000000000000000000000000000000000001"] == "" {
		t.Fatalf("no tx recorded: %+v", l.Runs[0])
	}
	if _, settled := l.Settled["Q\x00m"]; settled {
		t.Fatal("an unclaimed node's work was settled without being paid")
	}
}

func TestSettleNeverResendsAfterCrash(t *testing.T) {
	c, sent := settleFixture(t)
	to := time.Now().UTC().Truncate(24 * time.Hour)
	// a previous run wrote its intent and died before the result
	appendJournal(c.data, journalEntry{Kind: "payout", ID: to.Format(time.DateOnly) + ":0xaaaa000000000000000000000000000000000001", Stage: "intent"})
	if err := settlePayouts(c, to); err != nil {
		t.Fatal(err)
	}
	if len(*sent) != 0 {
		t.Fatalf("resent after a crash: %v", *sent)
	}
}

func TestSettleRefunds(t *testing.T) {
	c, sent := settleFixture(t)
	b, _ := newTestBilling(t, c.data)
	b.mu.Lock()
	b.st.Balances["k1"] = 3_000_000
	b.mu.Unlock()
	if _, err := b.RequestRefund("k1", "base", "0x1234567890abcdef1234567890abcdef12345678"); err != nil {
		t.Fatal(err)
	}
	admin := httptest.NewServer(b.AdminHandler("tok", func(string) bool { return true }))
	defer admin.Close()
	c.admin, c.adminToken = admin.URL, "tok"
	if err := settleRefunds(c); err != nil {
		t.Fatal(err)
	}
	if len(*sent) != 1 || len(b.st.Refunds) != 1 || b.st.Refunds[0].PaidTx == "" {
		t.Fatalf("refund: sent %v, refunds %+v", *sent, b.st.Refunds)
	}
	if err := settleRefunds(c); err != nil || len(*sent) != 1 {
		t.Fatalf("refund paid twice: %v %v", *sent, err)
	}
}

// A transfer that never left (e.g. no gas) is retried; one that left with
// an unknown result is never resent.
func TestSettleRetriesOnlyWhatNeverLeft(t *testing.T) {
	c, _ := settleFixture(t)
	to := time.Now().UTC().Truncate(24 * time.Hour)
	tries := 0
	c.sendFn = func(ChainCfg, string, int64, bool) (string, bool, error) {
		tries++
		return "", false, os.ErrDeadlineExceeded // nothing broadcast
	}
	settlePayouts(c, to)
	settlePayouts(c, to)
	if tries != 2 {
		t.Fatalf("a transfer that never left was tried %d times, want 2", tries)
	}
	c.sendFn = func(ChainCfg, string, int64, bool) (string, bool, error) {
		tries++
		return "0x" + strings.Repeat("ab", 32), true, os.ErrDeadlineExceeded // out, result unknown
	}
	settlePayouts(c, to)
	settlePayouts(c, to)
	if tries != 3 {
		t.Fatalf("a broadcast transfer was resent: %d tries", tries)
	}
}

// The address in a node's signed offer is where its payout goes, before
// the account it is linked to; an unreadable offer book pays nobody.
func TestSettlePaysOfferAddress(t *testing.T) {
	c, sent := settleFixture(t)
	book := filepath.Join(c.data, "offers.json")
	os.WriteFile(book, []byte(`[{"node":"P","model":"x","price_usd_per_m":{"out":1},"pay_to":"`+payA+`","ts":1},
		{"node":"Q","model":"x","price_usd_per_m":{"out":1},"pay_to":"`+payB+`","withdraw":true,"ts":1}]`), 0o600)
	to := time.Now().UTC().Truncate(24 * time.Hour)
	if err := settlePayouts(c, to); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(*sent, " ")
	if len(*sent) != 2 || !strings.Contains(got, payA) || !strings.Contains(got, payB) {
		t.Fatalf("sent to %v", *sent)
	}
	os.WriteFile(book, []byte("{broken"), 0o600)
	if settlePayouts(c, to) == nil {
		t.Fatal("an unreadable offer book must stop the run")
	}
}
