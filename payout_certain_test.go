package main

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	ownrA = "0x1234567890abcdef1234567890abcdef12345678"
	ownrB = "0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	ownrC = "0xcccccccccccccccccccccccccccccccccccccccc"
)

// payRig is failRig with providers to pay: owner says where each is paid.
type payRig struct {
	*failRig
	owner map[string]string
	days  int // runs so far, each a week after the one before
}

func newPayRig(t *testing.T) *payRig {
	p := &payRig{failRig: newFailRig(t), owner: map[string]string{"P": ownrA}}
	p.b.mu.Lock()
	p.b.st.Refunds = nil
	p.b.saveLocked()
	p.b.mu.Unlock()
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.URL.Path == "/audits" {
			json.NewEncoder(w).Encode(map[string]any{"enabled": true, "peers": []any{}})
			return
		}
		out := []any{}
		for n, o := range p.owner {
			out = append(out, map[string]any{"owner": o, "nodes": []any{map[string]any{"node": n}}})
		}
		json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(node.Close)
	spec := filepath.Join(p.dir, "pool.json")
	os.WriteFile(spec, []byte(`{"name":"t","models":{"m":{"verify":"trusted","pay_usd_per_m":{"fast":{"out":4},"economy":{"out":2}}}}}`), 0o600)
	p.args = append(p.args, "-spec", spec, "-node", node.URL)
	return p
}

// work adds usd of work for a provider, done days ago.
func (p *payRig) work(provider string, usd float64, ago int) {
	wl, err := OpenWorkLog(filepath.Join(p.dir, "work.jsonl"))
	if err != nil {
		p.t.Fatal(err)
	}
	wl.Add(Work{TS: time.Now().UTC().AddDate(0, 0, -ago), Model: "m", Provider: provider, Out: int64(usd * 500_000)})
	wl.Close()
}

// run is a payout run on day d (0 = today).
func (p *payRig) run(d int) error {
	c := &settleCfg{data: p.dir, specPath: filepath.Join(p.dir, "pool.json"), node: p.args[len(p.args)-1], admin: p.admin.URL, adminToken: "tok",
		cast: filepath.Join(p.dir, "cast"), mnemonic: filepath.Join(p.dir, "account.words"), minPayout: 1, minPayoutETH: 0.0005, skip: map[string]bool{}}
	c.chain, _ = chainByName("ethereum")
	return settlePayouts(c, time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, d))
}

// paid is what the ledger says each address was paid, and the USD in all.
func (p *payRig) paid() (map[string]float64, float64) {
	l, err := loadLedger(filepath.Join(p.dir, "payouts-ledger.json"))
	if err != nil {
		p.t.Fatal(err)
	}
	m, sum := map[string]float64{}, 0.0
	for _, r := range l.Runs {
		for who, usd := range r.PayTo {
			m[strings.ToLower(who)] += usd
			sum += usd
		}
	}
	return m, math.Round(sum*1e6) / 1e6
}

// near: the RPC calls of a transfer whose receipts only one side has.
func (p *payRig) only(n int, who *failNode, status string) {
	p.chain(n, "")
	os.WriteFile(filepath.Join(p.dir, "receipt."+failTx(n)), []byte("1 (success)"), 0o600)
	for _, x := range []*failNode{p.n1, p.n2} {
		x.set(func() { delete(x.status, failTx(n)) })
	}
	who.set(func() { who.status[failTx(n)] = status })
}

func shortConfirm(t *testing.T) {
	old, oldLock := confirmWait, payoutsWait
	confirmWait, payoutsWait = 50*time.Millisecond, 3*time.Second
	t.Cleanup(func() { confirmWait, payoutsWait = old, oldLock })
}

// Work whose payment has no known end is not paid again to a new address.
func TestPayoutNewAddressWaitsForTheOldOne(t *testing.T) {
	shortConfirm(t)
	p := newPayRig(t)
	p.work("P", 5, 3)
	p.run(0) // no receipt anywhere: may have gone out
	p.owner["P"] = ownrB
	p.chain(2, "0x1")
	for _, d := range []int{0, 1, 7, 14} {
		p.run(d)
	}
	if p.sent() != 1 {
		t.Fatalf("%d transfers for one debt", p.sent())
	}
	// It landed after all: settled as paid to the first address, once.
	p.chain(1, "0x1")
	p.run(14)
	p.run(21)
	if m, sum := p.paid(); p.sent() != 1 || m[ownrA] != 5 || sum != 5 {
		t.Fatalf("sent %d, ledger %v", p.sent(), m)
	}
	p.work("P", 3, 0)
	p.run(28) // new work goes to the new address
	if m, sum := p.paid(); p.sent() != 2 || m[ownrB] != 3 || sum != 8 {
		t.Fatalf("sent %d, ledger %v", p.sent(), m)
	}
}

// Once the old one certainly failed and a person says so, the new address
// gets it, once.
func TestPayoutNewAddressAfterAFailedOne(t *testing.T) {
	shortConfirm(t)
	p := newPayRig(t)
	p.work("P", 5, 3)
	p.chain(1, "0x0")
	p.run(0)
	p.owner["P"] = ownrB
	p.chain(2, "0x1")
	p.run(7)
	if p.sent() != 1 {
		t.Fatalf("sent %d before a person decided", p.sent())
	}
	id := time.Now().UTC().Format(time.DateOnly) + ":" + ownrA
	if code, msg := p.post("/admin/payouts/retry", map[string]string{"id": id, "tx": failTx(1)}); code != 200 {
		t.Fatal(code, msg)
	}
	p.run(7)
	p.run(14)
	if m, sum := p.paid(); p.sent() != 2 || m[ownrB] != 5 || sum != 5 {
		t.Fatalf("sent %d, ledger %v", p.sent(), m)
	}
}

// Nobody else waits: not another owner, not another provider of the new one.
func TestPayoutOthersArePaidMeanwhile(t *testing.T) {
	shortConfirm(t)
	p := newPayRig(t)
	p.work("P", 5, 3)
	p.run(0)
	p.owner = map[string]string{"P": ownrB, "Q": ownrB, "R": ownrC}
	p.work("Q", 2, 3)
	p.work("R", 4, 3)
	p.chain(2, "0x1")
	p.chain(3, "0x1")
	p.run(7)
	p.run(14)
	if m, sum := p.paid(); p.sent() != 3 || m[ownrB] != 2 || m[ownrC] != 4 || sum != 6 {
		t.Fatalf("sent %d, ledger %v", p.sent(), m)
	}
	p.chain(1, "0x1")
	p.run(21)
	if m, sum := p.paid(); p.sent() != 3 || m[ownrA] != 5 || sum != 11 {
		t.Fatalf("sent %d, ledger %v", p.sent(), m)
	}
}

// Paid means both RPCs show it, in the same block and deep enough.
func TestPaidNeedsBothRPCs(t *testing.T) {
	shortConfirm(t)
	for name, set := range map[string]func(p *payRig, n int){
		"only the first has it":  func(p *payRig, n int) { p.only(n, p.n1, "0x1") },
		"only the second has it": func(p *payRig, n int) { p.only(n, p.n2, "0x1") },
		"the second says failed": func(p *payRig, n int) { p.chain(n, "0x1"); p.n2.set(func() { p.n2.status[failTx(n)] = "0x0" }) },
		"the second is down":     func(p *payRig, n int) { p.chain(n, "0x1"); p.n2.set(func() { p.n2.down = true }) },
		"the first is down":      func(p *payRig, n int) { p.chain(n, "0x1"); p.n1.set(func() { p.n1.down = true }) },
		"other blocks":           func(p *payRig, n int) { p.chain(n, "0x1"); p.n2.set(func() { p.n2.block = "0xb2" }) },
		"too new":                func(p *payRig, n int) { p.chain(n, "0x1"); p.n2.set(func() { p.n2.head = 101 }) },
	} {
		t.Run("payout "+name, func(t *testing.T) {
			p := newPayRig(t)
			p.work("P", 5, 3)
			set(p, 1)
			p.run(0)
			p.run(0)
			p.run(7)
			if m, sum := p.paid(); p.sent() != 1 || sum != 0 {
				t.Fatalf("sent %d, ledger %v", p.sent(), m)
			}
			p.n1.set(func() { p.n1.down = false })
			p.n2.set(func() { p.n2.down, p.n2.block, p.n2.head = false, "0xb1", 1100 })
			p.chain(1, "0x1")
			p.settle("-refunds") // the hourly run settles it
			p.run(14)
			if m, sum := p.paid(); p.sent() != 1 || m[ownrA] != 5 || sum != 5 {
				t.Fatalf("after both agree: sent %d, ledger %v", p.sent(), m)
			}
		})
		t.Run("refund "+name, func(t *testing.T) {
			p := &payRig{failRig: newFailRig(t)}
			set(p, 1)
			p.settle("-refunds")
			p.settle("-refunds")
			if p.sent() != 1 || p.refund().PaidTx != "" {
				t.Fatalf("sent %d, paid by %q", p.sent(), p.refund().PaidTx)
			}
			p.n1.set(func() { p.n1.down = false })
			p.n2.set(func() { p.n2.down, p.n2.block, p.n2.head = false, "0xb1", 1100 })
			p.chain(1, "0x1")
			p.settle("-refunds")
			if p.sent() != 1 || p.refund().PaidTx != failTx(1) {
				t.Fatalf("after both agree: sent %d, paid by %q", p.sent(), p.refund().PaidTx)
			}
		})
	}
}

// A transfer with no known end is told of once, with no address or key.
func TestUnknownOutcomeIsToldOnce(t *testing.T) {
	shortConfirm(t)
	p := newPayRig(t)
	p.work("P", 5, 3)
	p.run(0)
	p.settle("-refunds")
	if a := p.alertLines(); a[0] != "" {
		t.Fatalf("told at once: %q", a)
	}
	j, err := readJournal(p.dir) // three hours pass
	if err != nil || len(j) != 1 {
		t.Fatal(j, err)
	}
	os.Remove(journalPath(p.dir))
	for _, en := range j {
		en.At = en.At.Add(-3 * time.Hour)
		if err := appendJournal(p.dir, en); err != nil {
			t.Fatal(err)
		}
	}
	for range 3 {
		p.settle("-refunds")
	}
	a := p.alertLines()
	if len(a) != 1 || a[0] == "" || strings.Contains(a[0], "0x") || strings.Contains(a[0], "1234") {
		t.Fatalf("alerts %q, want one with no address", a)
	}
}

// A crash between the transfer and the ledger: the next run writes it down.
func TestPayoutCrashBeforeTheLedger(t *testing.T) {
	shortConfirm(t)
	p := newPayRig(t)
	p.work("P", 5, 3)
	p.chain(1, "0x1")
	if err := p.run(0); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(p.dir, "payouts-ledger.json"))
	p.owner["P"] = ownrB
	p.chain(2, "0x1")
	p.run(7)
	p.run(7)
	if m, sum := p.paid(); p.sent() != 1 || m[ownrA] != 5 || sum != 5 {
		t.Fatal(fmt.Sprintf("sent %d, ledger %v", p.sent(), m))
	}
}

// bothShowPaid: for fake casts, both RPCs of every chain show any
// transaction as paid. It returns their URL.
func bothShowPaid(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(showPaid))
	old := append([]ChainCfg(nil), defaultChains...)
	t.Cleanup(func() { copy(defaultChains, old); srv.Close() })
	for i := range defaultChains {
		u := srv.URL + "/" + defaultChains[i].Name
		defaultChains[i].RPC, defaultChains[i].VerifyRPC = u, u
	}
	shortConfirm(t)
	return srv.URL
}

func payDay(d int) string {
	return time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, d).Format(time.DateOnly)
}

func zzSends(p *payRig) string {
	b, _ := os.ReadFile(filepath.Join(p.dir, "sends"))
	return string(b)
}

// A second run on one day owes the same address the same amount for another
// provider: that is another debt.
func TestPayoutSameDaySameAmount(t *testing.T) {
	shortConfirm(t)
	p := newPayRig(t)
	p.work("P", 5, 3)
	p.work("Q", 5, 3)
	p.chain(1, "0x1")
	p.chain(2, "0x1")
	p.run(0) // Q has no address yet
	p.owner["Q"] = ownrA
	p.run(0)
	p.run(7)
	if _, sum := p.paid(); p.sent() != 2 || sum != 10 {
		t.Fatalf("owed 10 in two parts; %d transfers sent, ledger says %v paid", p.sent(), sum)
	}
}

// The same, the first confirmed only by the hourly run.
func TestPayoutSameDaySameAmountLate(t *testing.T) {
	shortConfirm(t)
	p := newPayRig(t)
	p.work("P", 5, 3)
	p.work("Q", 5, 3)
	p.run(0)
	p.chain(1, "0x1")
	p.chain(2, "0x1")
	p.settle("-refunds")
	p.owner["Q"] = ownrA
	p.run(0)
	p.run(7)
	if _, sum := p.paid(); p.sent() != 2 || sum != 10 {
		t.Fatalf("owed 10 in two parts; %d transfers sent, ledger says %v paid", p.sent(), sum)
	}
}

// A payout of an older version that never got into the ledger does not stop
// work done since.
func TestPayoutLegacyEntryStopsOthers(t *testing.T) {
	shortConfirm(t)
	for _, stage := range []string{"broadcast", "sent", "intent"} {
		t.Run(stage, func(t *testing.T) {
			p := newPayRig(t)
			tx := failTx(9)
			if stage == "intent" {
				tx = ""
			}
			appendJournal(p.dir, journalEntry{Kind: "payout", ID: payDay(-30) + ":" + ownrB, To: ownrB, Units: 1_000_000, Chain: "ethereum", Stage: stage, Tx: tx, At: time.Now().UTC().AddDate(0, 0, -30)})
			p.chain(9, "0x1")
			p.chain(1, "0x1")
			p.work("P", 5, 3)
			for w := 0; w < 10; w++ {
				p.settle("-refunds")
				p.run(7 * w)
			}
			if _, sum := p.paid(); sum != 5 {
				t.Errorf("P (never paid by the old entry) got %v of 5 in 10 weeks; alerts %q", sum, p.alertLines())
			}
			if a := p.alertLines(); len(a) != 1 || !strings.Contains(a[0], "does not say whose") || strings.Contains(a[0], "0x") {
				t.Errorf("alerts %q, want one with no address", a)
			}
		})
	}
}

// A provider that joins an address after its unknown payout is paid.
func TestPayoutLaterProviderOfSameAddress(t *testing.T) {
	shortConfirm(t)
	p := newPayRig(t)
	p.work("P", 5, 3)
	p.run(0)
	p.chain(2, "0x1")
	p.owner["Q"] = ownrA
	p.work("Q", 2, 0)
	p.run(7)
	p.run(14)
	if _, sum := p.paid(); sum != 2 {
		t.Fatalf("Q got %v of 2", sum)
	}
}

// The payout run waits for the hourly run, it does not give up.
func TestPayoutHourlyRunBlocksWeekly(t *testing.T) {
	shortConfirm(t)
	p := newPayRig(t)
	p.work("P", 5, 3)
	p.run(0)
	p.owner["Q"] = ownrC
	p.work("Q", 2, 0)
	p.chain(2, "0x1")
	p.n1.mu.Lock() // RPC hangs
	done := make(chan bool)
	go func() { p.settle("-refunds"); close(done) }()
	time.Sleep(300 * time.Millisecond)
	res := make(chan error, 1)
	go func() { res <- p.run(7) }()
	time.Sleep(300 * time.Millisecond)
	p.n1.mu.Unlock()
	err := <-res
	<-done
	if _, sum := p.paid(); err != nil || sum != 2 {
		t.Fatalf("weekly run: %v; Q got %v of 2", err, sum)
	}
}

// The journal has the hash before anything goes out.
func TestPayoutMinedButNoHashInJournal(t *testing.T) {
	p := newPayRig(t)
	p.work("P", 5, 3)
	p.only(1, p.n1, "0x1")
	waitConfirm(t, 2*time.Second)
	done := make(chan bool)
	go func() { p.run(0); close(done) }()
	time.Sleep(time.Second)
	j, _ := readJournal(p.dir)
	e := j["payout:"+payDay(0)+":"+ownrA]
	<-done
	if e.Tx == "" {
		t.Fatalf("mined a second ago, journal has stage %q and no hash", e.Stage)
	}
}

func waitConfirm(t *testing.T, d time.Duration) {
	old := confirmWait
	confirmWait = d
	t.Cleanup(func() { confirmWait = old })
}

// An older version sent another amount under the same id: the note is not of
// that transfer, so it settles nothing, and older work waits.
func TestPayoutNoteOfAnotherTry(t *testing.T) {
	shortConfirm(t)
	p := newPayRig(t)
	p.work("P", 5, 3)
	p.work("Q", 2, 3)
	p.run(0) // P's 5 to A
	p.owner["Q"] = ownrB
	appendJournal(p.dir, journalEntry{Kind: "payout", ID: payDay(0) + ":" + ownrA, To: ownrA, Units: 7_000_000, Chain: "ethereum", Stage: "broadcast", Tx: failTx(1), At: time.Now().UTC()})
	p.chain(1, "0x1")
	p.chain(2, "0x1")
	p.run(7)
	p.run(14)
	if m, sum := p.paid(); p.sent() != 1 || sum != 0 {
		t.Fatalf("sent %d, ledger %v", p.sent(), m)
	}
	// A person says what it was for: it is in the ledger, all else goes on.
	c := &settleCfg{data: p.dir}
	c.noteOwed(payDay(0)+":"+ownrA, owedPayout{Who: ownrA, Amount: 7, Chain: "ethereum", Settle: map[string]time.Time{"P\x00m": time.Now().UTC(), "Q\x00m": time.Now().UTC()}})
	p.work("Q", 3, 0)
	p.run(21)
	if m, sum := p.paid(); p.sent() != 2 || m[ownrA] != 7 || sum != 10 {
		t.Fatalf("sent %d, ledger %v", p.sent(), m)
	}
}

// A damaged settle-owed.json stops payouts, not what a person is told.
func TestDamagedNotesStillTellOfFailures(t *testing.T) {
	shortConfirm(t)
	p := newPayRig(t)
	p.work("P", 5, 3)
	p.chain(1, "0x0")
	p.run(0)
	os.WriteFile(owedPath(p.dir), []byte("{"), 0o600)
	if err := p.run(7); err == nil {
		t.Error("paid without knowing what is open")
	}
	p.settle("-refunds")
	if a := p.alertLines(); len(a) != 1 || !strings.Contains(a[0], "failed on chain") {
		t.Errorf("alerts %q", a)
	}
}

// Which note is of a journal entry: the amount as a person reads it, and the
// transaction when both have one.
func TestNoted(t *testing.T) {
	for units := int64(1_000_000); units < 1_100_000; units++ {
		id := "d:0xa"
		if _, ok := noted(map[string]owedPayout{id: {Amount: float64(units) / 1e6}}, journalEntry{ID: id, Units: units}); !ok {
			t.Fatal(units)
		}
	}
	o := map[string]owedPayout{"x": {Amount: 5, Tx: "0xA"}}
	for tx, want := range map[string]bool{"0xa": true, "": true, "0xb": false} {
		if _, ok := noted(o, journalEntry{ID: "x", Units: 5_000_000, Tx: tx}); ok != want {
			t.Error(tx, ok)
		}
	}
}

func showPaid(w http.ResponseWriter, r *http.Request) {
	var q struct {
		Method string
		Params []any
	}
	json.NewDecoder(r.Body).Decode(&q)
	var res any = "0x1000"
	switch q.Method {
	case "eth_getBlockByNumber":
		res = map[string]any{"number": "0x1", "timestamp": fmt.Sprintf("0x%x", time.Now().Unix())}
	case "eth_getTransactionReceipt":
		res = map[string]any{"transactionHash": q.Params[0], "status": "0x1", "blockHash": "0xb1", "blockNumber": "0x1"}
	}
	json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": res})
}
