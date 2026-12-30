package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const poolWallet = "0x00000000000000000000000000000000000000aa"

// took: transaction n of the pool's wallet, mined with this nonce, sends value
// wei to an address.
func (r *failRig) took(n, nonce int, to string, value int64, status string) {
	r.chain(n, status)
	for _, x := range []*failNode{r.n1, r.n2} {
		x.set(func() {
			if x.txs == nil {
				x.txs, x.code = map[string]map[string]string{}, map[string]bool{}
			}
			x.txs[failTx(n)] = map[string]string{"hash": failTx(n), "from": poolWallet, "to": to, "nonce": fmt.Sprintf("0x%x", nonce),
				"value": fmt.Sprintf("0x%x", value), "input": "0x", "blockNumber": "0x64"}
		})
	}
}

// droppedRefund: settle's transfer failTx(1), nonce 7, went out and is gone.
func droppedRefund(t *testing.T) (*failRig, string) {
	r := newFailRig(t)
	os.WriteFile(filepath.Join(r.dir, "address"), []byte(poolWallet+"\n"), 0o600)
	id := r.refund().ID
	r.settle("-refunds")
	j, _ := readJournal(r.dir)
	e := j["refund:"+id]
	if e.Stage != "broadcast" || e.Tx != failTx(1) || e.Nonce == nil || *e.Nonce != 7 || e.From != poolWallet {
		t.Fatalf("%+v", e)
	}
	return r, id
}

func (r *failRig) retry(id, by string) (int, string) {
	return r.post("/admin/refunds/retry", map[string]string{"id": id, "tx": failTx(1), "replaced_by": by})
}

func TestDroppedTransferIsSentAgain(t *testing.T) {
	r, id := droppedRefund(t)
	if c, _ := r.retry(id, ""); c != 409 {
		t.Fatal("sent again with no proof", c)
	}
	r.took(50, 7, poolWallet, 0, "0x1")
	r.settle("-refunds")
	if r.sent() != 1 {
		t.Fatal("sent again with no person")
	}
	if c, m := r.retry(id, failTx(50)); c != 200 {
		t.Fatal(c, m)
	}
	if c, m := r.retry(id, failTx(50)); c != 200 || !strings.Contains(m, "before") {
		t.Fatal(c, m)
	}
	j, _ := readJournal(r.dir)
	if e := j["refund:"+id]; e.Stage != "failed" || !strings.Contains(e.Evidence, failTx(50)) || !strings.Contains(e.Evidence, "nonce 7") {
		t.Fatalf("%+v", e)
	}
	if c, _ := r.post("/admin/refunds/cancel", map[string]string{"id": id}); c == 200 {
		t.Fatal("sent again and cancelled")
	}
	r.chain(2, "0x1")
	r.settle("-refunds")
	r.settle("-refunds")
	if r.sent() != 2 || r.refund().PaidTx != failTx(2) {
		t.Fatal(r.sent(), r.refund())
	}
}

// Everything short of certain is refused.
func TestDroppedTransferNotCertain(t *testing.T) {
	both := func(r *failRig, f func(n *failNode)) {
		r.n1.set(func() { f(r.n1) })
		r.n2.set(func() { f(r.n2) })
	}
	other := "0x00000000000000000000000000000000000000bb"
	for name, f := range map[string]func(r *failRig){
		"other nonce":          func(r *failRig) { r.took(50, 8, poolWallet, 0, "0x1") },
		"other wallet":         func(r *failRig) { both(r, func(n *failNode) { n.txs[failTx(50)]["from"] = other }) },
		"not final":            func(r *failRig) { both(r, func(n *failNode) { n.final = 99 }) },
		"not final on one":     func(r *failRig) { r.n2.set(func() { r.n2.final = 99 }) },
		"one RPC gone":         func(r *failRig) { r.n2.set(func() { r.n2.down = true }) },
		"unknown to one":       func(r *failRig) { r.n2.set(func() { delete(r.n2.status, failTx(50)) }) },
		"other nonce on one":   func(r *failRig) { r.n2.set(func() { r.n2.txs[failTx(50)]["nonce"] = "0x8" }) },
		"mined on one":         func(r *failRig) { r.n2.set(func() { r.n2.status[failTx(1)] = "0x1" }) },
		"mined on the other":   func(r *failRig) { r.n1.set(func() { r.n1.status[failTx(1)] = "0x1" }) },
		"ETH to the same":      func(r *failRig) { r.took(50, 7, failTo, 5, "0x1") },
		"USDC to the same":     func(r *failRig) { r.pays(50, failTo, 1, false) },
		"to a contract":        func(r *failRig) { r.took(50, 7, other, 5, "0x1"); both(r, func(n *failNode) { n.code[other] = true }) },
		"creates a contract":   func(r *failRig) { r.took(50, 7, "", 5, "0x1") },
		"half a receipt":       func(r *failRig) { r.n1.set(func() { r.n1.half = true; r.n1.status[failTx(1)] = "0x1" }) },
		"no logs in a receipt": func(r *failRig) { both(r, func(n *failNode) { n.noLogs = true }) },
	} {
		t.Run(name, func(t *testing.T) {
			r, id := droppedRefund(t)
			r.took(50, 7, poolWallet, 0, "0x1")
			f(r)
			if c, m := r.retry(id, failTx(50)); c != 409 {
				t.Fatal(c, m)
			}
			r.n2.set(func() { r.n2.down = false })
			r.chain(2, "0x1")
			r.settle("-refunds")
			if r.sent() != 1 {
				t.Fatal("sent again")
			}
		})
	}
	t.Run("itself", func(t *testing.T) {
		r, id := droppedRefund(t)
		if c, _ := r.retry(id, failTx(1)); c != 409 {
			t.Fatal(c)
		}
	})
	t.Run("no nonce on record", func(t *testing.T) {
		r, id := droppedRefund(t)
		r.took(50, 7, poolWallet, 0, "0x1")
		j, _ := readJournal(r.dir)
		e := j["refund:"+id]
		e.Nonce = nil
		appendJournal(r.dir, e)
		if c, _ := r.retry(id, failTx(50)); c != 409 {
			t.Fatal(c)
		}
	})
}

// A speed-up that failed on chain paid nobody, whoever it was for.
func TestReplacementFailedOnChain(t *testing.T) {
	r, id := droppedRefund(t)
	r.took(50, 7, failTo, 5, "0x0")
	if c, m := r.retry(id, failTx(50)); c != 200 {
		t.Fatal(c, m)
	}
}

// The fee was raised in the wallet: the payment is recorded by the transaction
// that took its place, and never sent again.
func TestSpeedUpIsRecordedAsPaid(t *testing.T) {
	r, id := droppedRefund(t)
	units := r.refund().Units
	r.took(50, 7, defaultChains[0].Token, 0, "0x1")
	r.pays(50, failTo, units, false)
	if c, m := r.retry(id, failTx(50)); c != 409 || !strings.Contains(m, "record it as paid") {
		t.Fatal(c, m)
	}
	if c, m := r.post("/admin/refunds/paid", map[string]string{"id": id, "tx": failTx(50)}); c != 200 {
		t.Fatal(c, m)
	}
	j, _ := readJournal(r.dir)
	if e := j["refund:"+id]; e.Stage != "sent" || e.Tx != failTx(50) || e.Evidence == "" || r.refund().PaidTx != failTx(50) {
		t.Fatalf("%+v %+v", e, r.refund())
	}
	r.settle("-refunds")
	if r.sent() != 1 {
		t.Fatal("sent again")
	}
}

// Another transaction to the same address is not this payment.
func TestNotTheReplacement(t *testing.T) {
	r, id := droppedRefund(t)
	r.took(50, 8, defaultChains[0].Token, 0, "0x1")
	r.pays(50, failTo, r.refund().Units, false)
	if c, _ := r.post("/admin/refunds/paid", map[string]string{"id": id, "tx": failTx(50)}); c == 200 {
		t.Fatal("a transaction with another nonce counts")
	}
	r.took(51, 7, defaultChains[0].Token, 0, "0x1")
	r.pays(51, failTo, r.refund().Units-1, false)
	if c, _ := r.post("/admin/refunds/paid", map[string]string{"id": id, "tx": failTx(51)}); c == 200 {
		t.Fatal("too little counts")
	}
}

func droppedPayout(t *testing.T) (*payRig, string) {
	p := newPayRig(t)
	os.WriteFile(filepath.Join(p.dir, "address"), []byte(poolWallet), 0o600)
	p.work("P", 5, 3)
	p.run(0)
	return p, payDay(0) + ":" + ownrA
}

func TestDroppedPayout(t *testing.T) {
	p, id := droppedPayout(t)
	p.took(50, 7, poolWallet, 0, "0x1")
	p.run(7)
	if p.sent() != 1 {
		t.Fatal("sent again with no person")
	}
	if c, m := p.post("/admin/payouts/retry", map[string]string{"id": id, "tx": failTx(1), "replaced_by": failTx(50)}); c != 200 {
		t.Fatal(c, m)
	}
	p.chain(2, "0x1")
	p.run(7)
	p.run(14)
	if _, sum := p.paid(); p.sent() != 2 || sum != 5 {
		t.Fatal(p.sent(), sum)
	}
}

func TestSpeedUpOfAPayout(t *testing.T) {
	p, id := droppedPayout(t)
	p.took(50, 7, defaultChains[0].Token, 0, "0x1")
	p.pays(50, ownrA, 5_000_000, false)
	if c, _ := p.post("/admin/payouts/retry", map[string]string{"id": id, "tx": failTx(1), "replaced_by": failTx(50)}); c != 409 {
		t.Fatal(c)
	}
	// cut short after the note was changed: a second try finishes it
	owed, _ := readOwed(p.dir)
	o := owed[id]
	o.Tx = failTx(50)
	owed[id] = o
	writeJSONAtomic(owedPath(p.dir), owed)
	if err := p.hand("-paid", id, "-tx", failTx(50)); err != nil {
		t.Fatal(err)
	}
	p.run(7)
	p.run(14)
	if _, sum := p.paid(); p.sent() != 1 || sum != 5 {
		t.Fatal(p.sent(), sum)
	}
}

// Work keeps the lane it earned, also when the model changes kind or its bar.
func TestLaneIsRecorded(t *testing.T) {
	pay := map[string]Price{laneFast: {Out: 8}, laneEconomy: {Out: 2}}
	at := time.Now().UTC().AddDate(0, 0, -40)
	w := Work{TS: at, Model: "m", Provider: "P", Out: 1_000_000, Stream: true, TTFTms: 100, TokS: 50, Pay: pay, Lane: laneFast}
	usd := func(ms *ModelSpec, w Work) float64 {
		ms.Verify = "trusted"
		return BuildStatement(&PoolSpec{Models: map[string]*ModelSpec{"m": ms}}, []Work{w}, time.Now(), nil, map[string][2]string{"P": {ownrA, ""}}, nil).PayTo[ownrA]
	}
	strict, own := FastBar{MaxTTFTms: 1, MinTokS: 999}, FastBar{MaxTTFTms: 2000, MinTokS: 20}
	if got := usd(&ModelSpec{Pay: pay, Fast: strict}, w); got != 8 {
		t.Error("bar raised:", got)
	}
	if got := usd(&ModelSpec{PassThrough: true, Sell: Price{Out: 20}}, w); got != 8 {
		t.Error("now passed through:", got)
	}
	w.Lane = laneEconomy
	if got := usd(&ModelSpec{Pay: pay, Fast: own}, w); got != 2 {
		t.Error("bar lowered:", got)
	}
	w.Lane = "" // a line from before: as it was
	if a, b, c := usd(&ModelSpec{Pay: pay, Fast: own}, w), usd(&ModelSpec{Pay: pay, Fast: strict}, w), usd(&ModelSpec{PassThrough: true, Sell: Price{Out: 20}}, w); a != 8 || b != 2 || c != 20 {
		t.Error("lines without a lane:", a, b, c)
	}
}

// A pass-through model becomes the pool's own: the ETH part is still paid.
func TestETHPartAfterKindChange(t *testing.T) {
	charged := int64(20_000_000)
	w := Work{TS: time.Now().UTC().AddDate(0, 0, -40), Model: "m", Provider: "P", Out: 1_000_000, Price: &Price{Out: 20}, Charged: &charged, ETHGwei: 5_000_000, ETHMicros: 10_000_000}
	st := BuildStatement(&PoolSpec{Models: map[string]*ModelSpec{"m": {Verify: "trusted", Pay: map[string]Price{laneEconomy: {Out: 2}}}}},
		[]Work{w}, time.Now(), nil, map[string][2]string{"P": {ownrA, ""}}, nil)
	if st.PayTo[ownrA] != 10 || st.PayToETH[ownrA] != 0.005 {
		t.Fatal(st.PayTo, st.PayToETH)
	}
}

// Another payment to the same address took the nonce. It is not this payment.
func TestNonceTakenByAnotherPayment(t *testing.T) {
	r, id := droppedRefund(t)
	r.b.mu.Lock()
	r.b.st.Balances["k2"] = 9_000_000
	r.b.mu.Unlock()
	made, err := r.b.RequestRefund("k2", "ethereum", failTo)
	if err != nil {
		t.Fatal(err)
	}
	other := made[0]
	if c, m := r.post("/admin/refunds/hand", map[string]string{"id": other.ID}); c != 200 {
		t.Fatal(c, m)
	}
	r.took(50, 7, defaultChains[0].Token, 0, "0x1")
	r.pays(50, failTo, other.Units, false)
	paid := map[string]string{"id": id, "tx": failTx(50)}
	if c, _ := r.post("/admin/refunds/paid", paid); c == 200 {
		t.Fatal("the payment of another refund counts for this one")
	}
	if c, m := r.post("/admin/refunds/paid", map[string]string{"id": other.ID, "tx": failTx(50)}); c != 200 {
		t.Fatal(c, m)
	}
	if c, _ := r.post("/admin/refunds/paid", paid); c == 200 {
		t.Fatal("one transaction paid two")
	}
	// it is on record for exactly another refund, so it was not for this one
	r.took(50, 7, defaultChains[0].Token, 0, "0x1")
	for name, wrong := range map[string]failPay{"more": {to: failTo, units: other.Units + 1}, "less": {to: failTo, units: other.Units - 1}} {
		r.pays(50, wrong.to, wrong.units, false)
		if c, _ := r.retry(id, failTx(50)); c != 409 {
			t.Fatal(name)
		}
	}
	r.pays(50, failTo, other.Units, false)
	if c, m := r.retry(id, failTx(50)); c != 200 {
		t.Fatal(c, m)
	}
	j, _ := readJournal(r.dir)
	if e := j["refund:"+id]; !strings.Contains(e.Evidence, "for refund:"+other.ID) {
		t.Fatal(e.Evidence)
	}
	r.chain(2, "0x1")
	r.settle("-refunds")
	r.settle("-refunds")
	if r.sent() != 2 || r.refund().PaidTx != failTx(2) {
		t.Fatal(r.sent(), r.refund())
	}
}

// Not the exact amount: something else was paid.
func TestReplacementOfAnotherAmount(t *testing.T) {
	r, id := droppedRefund(t)
	r.took(50, 7, defaultChains[0].Token, 0, "0x1")
	r.pays(50, failTo, r.refund().Units+1, false)
	if c, _ := r.post("/admin/refunds/paid", map[string]string{"id": id, "tx": failTx(50)}); c == 200 {
		t.Fatal("counts")
	}
}

// The other payment must be confirmed, not only on its way.
func TestNonceTakenByAnUnconfirmedPayment(t *testing.T) {
	r, id := droppedRefund(t)
	units := r.refund().Units
	r.took(50, 7, defaultChains[0].Token, 0, "0x1")
	r.pays(50, failTo, units, false)
	for name, o := range map[string]journalEntry{
		"broadcast":      {Kind: "payout", ID: "a", To: failTo, Units: units, Chain: "ethereum", Stage: "broadcast", Tx: failTx(50)},
		"other address":  {Kind: "payout", ID: "a", To: ownrB, Units: units, Chain: "ethereum", Stage: "sent", Tx: failTx(50)},
		"other money":    {Kind: "payout", ID: "a", To: failTo, Units: units, Currency: curETH, Chain: "ethereum", Stage: "sent", Tx: failTx(50)},
		"other chain":    {Kind: "payout", ID: "a", To: failTo, Units: units, Chain: "base", Stage: "sent", Tx: failTx(50)},
		"no such refund": {Kind: "refund", ID: "a", To: failTo, Units: units, Chain: "ethereum", Stage: "sent", Tx: failTx(50)},
	} {
		appendJournal(r.dir, o)
		if c, m := r.retry(id, failTx(50)); c != 409 {
			t.Error(name, m)
		}
		o.Stage, o.Tx = "failed", ""
		appendJournal(r.dir, o)
	}
}

func (r *failRig) cancel(id, by string) int {
	c, _ := r.post("/admin/refunds/cancel", map[string]string{"id": id, "replaced_by": by})
	return c
}

func (r *failRig) balance() int64 {
	r.b.mu.Lock()
	defer r.b.mu.Unlock()
	return r.b.st.Balances["k1"]
}

func TestDroppedRefundIsCancelled(t *testing.T) {
	r, id := droppedRefund(t)
	if r.cancel(id, "") != 409 || r.cancel(id, failTx(50)) != 409 {
		t.Fatal("cancelled with no proof")
	}
	r.took(50, 7, failTo, 5, "0x1")
	if r.cancel(id, failTx(50)) != 409 {
		t.Fatal("cancelled though it went to the same address")
	}
	r.took(50, 7, poolWallet, 0, "0x1")
	if r.cancel(id, failTx(50)) != 200 || r.balance() != 3_000_000 {
		t.Fatal("not cancelled", r.balance())
	}
	r.open() // a restart
	if c, _ := r.retry(id, failTx(50)); c == 200 || r.cancel(id, failTx(50)) == 200 || r.balance() != 3_000_000 {
		t.Fatal("cancelled and sent again", r.balance())
	}
	r.settle("-refunds")
	if r.sent() != 1 {
		t.Fatal("sent")
	}
	b, _ := os.ReadFile(journalPath(r.dir))
	if !strings.Contains(string(b), "asked to cancel") {
		t.Fatal("no evidence")
	}
}

func TestSentAgainIsNotCancelled(t *testing.T) {
	r, id := droppedRefund(t)
	r.took(50, 7, poolWallet, 0, "0x1")
	if c, m := r.retry(id, failTx(50)); c != 200 {
		t.Fatal(m)
	}
	if r.cancel(id, failTx(50)) == 200 || r.balance() != 0 {
		t.Fatal("both", r.balance())
	}
}

// Killed between the evidence and the decision: nothing is decided, and either
// can still be asked for.
func TestCancelCutShort(t *testing.T) {
	r, id := droppedRefund(t)
	r.took(50, 7, poolWallet, 0, "0x1")
	j, _ := readJournal(r.dir)
	e := j["refund:"+id]
	e.Evidence = "a person asked to cancel: x"
	appendJournal(r.dir, e)
	r.open()
	r.settle("-refunds")
	if r.sent() != 1 || r.balance() != 0 {
		t.Fatal(r.sent(), r.balance())
	}
	if r.cancel(id, failTx(50)) != 200 || r.balance() != 3_000_000 {
		t.Fatal(r.balance())
	}
}

func TestCancelAndResendAtOnce(t *testing.T) {
	for range 15 {
		r, id := droppedRefund(t)
		r.took(50, 7, poolWallet, 0, "0x1")
		res := make(chan string, 8)
		for i := range 8 {
			go func() {
				if i%2 == 0 {
					res <- fmt.Sprint("cancel ", r.cancel(id, failTx(50)))
				} else {
					c, _ := r.retry(id, failTx(50))
					res <- fmt.Sprint("retry ", c)
				}
			}()
		}
		n := map[string]int{}
		for range 8 {
			n[<-res]++
		}
		r.chain(2, "0x1")
		r.settle("-refunds")
		cancelled, sent := r.balance() == 3_000_000, r.sent() == 2
		if cancelled == sent || r.balance() != 0 && !cancelled || cancelled != (n["cancel 200"] == 1) || sent != (n["retry 200"] == 4) {
			t.Fatal(n, r.balance(), r.sent())
		}
	}
}

func TestNonceTakenByALateConfirmedPayout(t *testing.T) {
	p, id := droppedPayout(t)
	eid := payDay(0) + ":" + ownrA + ":eth"
	c := &settleCfg{data: p.dir}
	c.noteOwed(eid, owedPayout{Who: ownrA, Amount: 0.001, To: time.Now(), Chain: "ethereum", Settle: map[string]time.Time{}, Tx: failTx(50)})
	appendJournal(p.dir, journalEntry{Kind: "payout", ID: eid, To: ownrA, Units: 1_000_000, Currency: curETH, Chain: "ethereum", Stage: "broadcast", Tx: failTx(50), At: time.Now()})
	p.took(50, 7, ownrA, 1_000_000e9, "0x1")
	p.run(7)
	l, _ := loadLedger(filepath.Join(p.dir, "payouts-ledger.json"))
	if !l.txs()[failTx(50)] {
		t.Fatal("setup: not in the ledger")
	}
	if c, m := p.post("/admin/payouts/retry", map[string]string{"id": id, "tx": failTx(1), "replaced_by": failTx(50)}); c != 200 {
		t.Fatal("the other payout is confirmed and in the ledger, still:", m)
	}
}

// I: one transaction through a contract paid the other debt in USDC and this one in ETH.
func TestNonceTakenByABatch(t *testing.T) {
	r := newFailRig(t)
	os.WriteFile(filepath.Join(r.dir, "address"), []byte(poolWallet), 0o600)
	r.b.mu.Lock()
	r.b.st.Refunds = nil
	r.b.st.ETH["k1"] = 5_000_000
	r.b.st.Balances["k2"] = 9_000_000
	r.b.mu.Unlock()
	a, err := r.b.RequestRefund("k1", "ethereum", failTo)
	if err != nil || a[0].Currency != curETH {
		t.Fatal(err, a)
	}
	r.settle("-refunds")
	b, err := r.b.RequestRefund("k2", "ethereum", failTo)
	if err != nil {
		t.Fatal(err)
	}
	if c, m := r.post("/admin/refunds/hand", map[string]string{"id": b[0].ID}); c != 200 {
		t.Fatal(m)
	}
	batch := "0x00000000000000000000000000000000000000cc"
	r.took(50, 7, batch, a[0].Units*1e9, "0x1") // carries the ETH of the first
	r.pays(50, failTo, b[0].Units, false)
	for _, x := range []*failNode{r.n1, r.n2} {
		x.set(func() { x.code[batch] = true; x.txs[failTx(50)]["input"] = "0xabcdef01" })
	}
	c, m := r.post("/admin/refunds/paid", map[string]string{"id": b[0].ID, "tx": failTx(50)})
	t.Log("other marked paid:", c, m)
	if c, m := r.retry(a[0].ID, failTx(50)); c == 200 {
		t.Fatal("sent again although the transaction went through a contract with this refund's ETH:", m)
	}
	if r.cancel(a[0].ID, failTx(50)) == 200 {
		t.Fatal("cancelled")
	}
}

// J: the speed-up of A is recorded for B, which was registered by hand and paid by another transaction.
func TestSpeedUpRecordedForAnother(t *testing.T) {
	r, id := droppedRefund(t)
	r.b.mu.Lock()
	r.b.st.Balances["k2"] = 3_000_000
	r.b.mu.Unlock()
	b, _ := r.b.RequestRefund("k2", "ethereum", failTo)
	r.post("/admin/refunds/hand", map[string]string{"id": b[0].ID})
	r.took(50, 7, defaultChains[0].Token, 0, "0x1")
	r.pays(50, failTo, r.refund().Units, false) // speed-up of A
	r.took(51, 8, defaultChains[0].Token, 0, "0x1")
	r.pays(51, failTo, b[0].Units, false) // the hand payment of B
	c, m := r.post("/admin/refunds/paid", map[string]string{"id": b[0].ID, "tx": failTx(50)})
	t.Log("B by the wrong one:", c, m)
	if c, m := r.retry(id, failTx(50)); c == 200 {
		t.Fatal("third payment for two debts:", m)
	}
}

// K: resent, settle cannot sign; now it may be cancelled.
func TestCancelAfterResendThatDidNotSign(t *testing.T) {
	r, id := droppedRefund(t)
	r.took(50, 7, poolWallet, 0, "0x1")
	r.retry(id, failTx(50))
	b, _ := os.ReadFile(filepath.Join(r.dir, "cast"))
	os.WriteFile(filepath.Join(r.dir, "cast"), []byte(strings.Replace(string(b), ` mktx)`, " mktx) exit 1 ;;\n mktxx)", 1)), 0o755)
	r.settle("-refunds")
	j, _ := readJournal(r.dir)
	t.Logf("%+v", j["refund:"+id])
	c := r.cancel(id, "")
	os.WriteFile(filepath.Join(r.dir, "cast"), b, 0o755)
	r.chain(2, "0x1")
	r.settle("-refunds")
	r.settle("-refunds")
	if (r.balance() == 3_000_000) == (r.sent() == 2) {
		t.Fatal("money", r.balance(), r.sent())
	}
	if c == 200 {
		t.Fatal("cancelled after a resend (balance once, sent once: money is right)")
	}
}

// Two debts of the same amount, one transaction: either may take it, the other
// is then paid once more, never both and never none.
func TestOneTransactionForTwoEqualDebts(t *testing.T) {
	r, id := droppedRefund(t)
	units := r.refund().Units
	r.b.mu.Lock()
	r.b.st.Balances["k2"] = 3_000_000
	r.b.mu.Unlock()
	made, err := r.b.RequestRefund("k2", "ethereum", failTo)
	if err != nil || made[0].Units != units {
		t.Fatal(made, err)
	}
	other := made[0].ID
	r.post("/admin/refunds/hand", map[string]string{"id": other})
	r.took(50, 7, defaultChains[0].Token, 0, "0x1")
	r.pays(50, failTo, units, false)
	if c, m := r.post("/admin/refunds/paid", map[string]string{"id": other, "tx": failTx(50)}); c == 200 || !strings.Contains(m, id) {
		t.Fatal(c, m)
	}
	if c, m := r.postAny("/admin/refunds/hand", map[string]any{"id": other, "undo": true, "not_sent": true}); c != 200 {
		t.Fatal(m)
	}
	if c, m := r.post("/admin/refunds/paid", map[string]string{"id": id, "tx": failTx(50)}); c != 200 {
		t.Fatal(m)
	}
	r.chain(2, "0x1")
	r.settle("-refunds")
	r.settle("-refunds")
	r.b.mu.Lock()
	defer r.b.mu.Unlock()
	for _, rf := range r.b.st.Refunds {
		if want := map[string]string{id: failTx(50), other: failTx(2)}[rf.ID]; rf.PaidTx != want {
			t.Error(rf.ID == id, rf.PaidTx)
		}
	}
	if r.sent() != 2 {
		t.Error(r.sent())
	}
}

func twoRefunds(t *testing.T) (*failRig, string, string) {
	r, id := droppedRefund(t)
	r.b.mu.Lock()
	r.b.st.Balances["k2"] = 3_000_000
	r.b.mu.Unlock()
	b, err := r.b.RequestRefund("k2", "ethereum", failTo)
	if err != nil {
		t.Fatal(err)
	}
	r.post("/admin/refunds/hand", map[string]string{"id": b[0].ID})
	r.took(50, 7, defaultChains[0].Token, 0, "0x1")
	r.pays(50, failTo, r.refund().Units, false)
	return r, id, b[0].ID
}

// An RPC that does not answer for a moment is "not known", never "another payment".
func TestStandsForRPCTrouble(t *testing.T) {
	for from := 0; from < 34; from += 3 {
		for _, long := range []int{1, 2} {
			r, _, b := twoRefunds(t)
			n, bad := 0, 0
			for i, x := range []*failNode{r.n1, r.n2} {
				s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
					raw, _ := io.ReadAll(q.Body)
					n++
					if n > from && bad < long && bytes.Contains(raw, []byte("Receipt")) {
						bad++
						http.Error(w, "busy", 503)
						return
					}
					q.Body = io.NopCloser(bytes.NewReader(raw))
					x.ServeHTTP(w, q)
				}))
				defer s.Close()
				ch := r.b.chains["ethereum"]
				if i == 0 {
					ch.RPC = s.URL
				} else {
					ch.VerifyRPC = s.URL
				}
				r.b.chains["ethereum"] = ch
			}
			if c, _ := r.post("/admin/refunds/paid", map[string]string{"id": b, "tx": failTx(50)}); c == 200 {
				t.Errorf("%d busy answers after call %d: the replacement of A is recorded for B", long, from)
			}
		}
	}
}

func TestStandsForNullAnswer(t *testing.T) {
	for from := 0; from < 34; from++ {
		for _, long := range []int{1, 2} {
			r, a, b := twoRefunds(t)
			n, bad := 0, 0
			for i, x := range []*failNode{r.n1, r.n2} {
				s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
					raw, _ := io.ReadAll(q.Body)
					n++
					if n > from && bad < long && bytes.Contains(raw, []byte("Receipt")) {
						bad++
						w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":null}`))
						return
					}
					q.Body = io.NopCloser(bytes.NewReader(raw))
					x.ServeHTTP(w, q)
				}))
				defer s.Close()
				ch := r.b.chains["ethereum"]
				if i == 0 {
					ch.RPC = s.URL
				} else {
					ch.VerifyRPC = s.URL
				}
				r.b.chains["ethereum"] = ch
			}
			if c, _ := r.post("/admin/refunds/paid", map[string]string{"id": b, "tx": failTx(50)}); c == 200 {
				c2, _ := r.retry(a, failTx(50))
				t.Errorf("%d null receipts after call %d: A's replacement is recorded for B; resend of A then: %d", long, from, c2)
			}
		}
	}
}
