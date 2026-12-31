package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// leak: the refund's key was reported leaked an hour ago.
func (r *failRig) leak() { r.end(whyLeaked, time.Hour) }

func (r *failRig) end(why string, ago time.Duration) {
	r.t.Helper()
	r.b.KeysPath = filepath.Join(r.dir, "leaked-keys.json")
	if err := writeJSONAtomic(r.b.KeysPath, keyFile{Keys: []*Key{{ID: "k1", Hash: "x", Revoked: time.Now().Add(-ago), RevokedWhy: why}}}); err != nil {
		r.t.Fatal(err)
	}
}

// ways tries everything a person has for a held refund; true = one of them worked.
func (r *failRig) ways(id string, n int, by string) bool {
	r.t.Helper()
	for range 2 {
		r.settle("-refunds")
	}
	ok := false
	for p, m := range map[string]map[string]string{
		"cancel": {"id": id, "replaced_by": by}, "retry": {"id": id, "tx": failTx(n), "replaced_by": by}, "hand": {"id": id}} {
		c, msg := r.post("/admin/refunds/"+p, m)
		r.t.Log(p, c, strings.TrimSpace(msg))
		ok = ok || c == 200 && !strings.Contains(msg, "nothing changed")
	}
	return ok
}

// README, "Refunding a leaked key": a transfer that certainly did not pay and
// can no longer land gets a line by hand, then the refund is cancelled.
func TestRefundsMoreReadmeLineThenCancel(t *testing.T) {
	for _, nonce := range []bool{true, false} {
		r, id := droppedRefund(t)
		if !nonce { // of a version that noted none
			j, _ := readJournal(r.dir)
			e := j["refund:"+id]
			e.Nonce, e.From = nil, ""
			os.Remove(journalPath(r.dir))
			appendJournal(r.dir, e)
		}
		r.took(50, 7, poolWallet, 0, "0x1")
		r.leak()
		appendJournal(r.dir, journalEntry{Kind: "refund", ID: id, Stage: "failed"})
		if !r.ways(id, 1, failTx(50)) {
			t.Errorf("nonce on record %v: stuck for good: sent %d, balance %d", nonce, r.sent(), r.balance())
		}
	}
}

// Resent, the new one failed, and the evidence of the first has another wording
// or is gone: cancel may be refused, sending again and paying by hand must work.
func TestRefundsMoreOtherWording(t *testing.T) {
	for _, how := range []string{"retry", "leaked"} {
		r, id := resentAndFailed(t)
		b, _ := os.ReadFile(journalPath(r.dir))
		os.WriteFile(journalPath(r.dir), []byte(strings.ReplaceAll(string(b), `"evidence":"0x`, `"evidence":"checked: 0x`)), 0o600)
		if c := r.cancel(id, ""); c == 200 {
			t.Error("cancelled on evidence that cannot be read")
		}
		if how == "leaked" {
			r.leak()
			if !r.ways(id, 2, failTx(50)) {
				t.Errorf("leaked: stuck for good: sent %d, balance %d", r.sent(), r.balance())
			}
			continue
		}
		if c, m := r.post("/admin/refunds/retry", map[string]string{"id": id, "tx": failTx(2)}); c != 200 {
			t.Fatal(m)
		}
		r.chain(3, "0x1")
		r.settle("-refunds")
		if r.sent() != 3 || r.refund().PaidTx != failTx(3) {
			t.Error("not sent again", r.sent())
		}
	}
}

// The first transfer's nonce went to a payment of another debt at the same address.
func TestRefundsMoreEarlierTakenByAnotherDebt(t *testing.T) {
	r, id := droppedRefund(t)
	r.b.mu.Lock()
	r.b.st.Balances["k2"] = 9_000_000
	r.b.mu.Unlock()
	o, err := r.b.RequestRefund("k2", "ethereum", failTo)
	if err != nil {
		t.Fatal(err)
	}
	r.post("/admin/refunds/hand", map[string]string{"id": o[0].ID})
	r.took(50, 7, defaultChains[0].Token, 0, "0x1")
	r.pays(50, failTo, o[0].Units, false)
	if c, m := r.post("/admin/refunds/paid", map[string]string{"id": o[0].ID, "tx": failTx(50)}); c != 200 {
		t.Fatal(m)
	}
	if c, m := r.retry(id, failTx(50)); c != 200 {
		t.Fatal(m)
	}
	r.chain(2, "0x0")
	r.settle("-refunds")
	r.open()
	if c := r.cancel(id, ""); c != 200 || r.balance() != 3_000_000 {
		t.Error("not cancelled", c, r.balance())
	}
}

// By hand between: retry, registered, undone, sent, failed; or registered and paid.
func TestRefundsMoreHandBetween(t *testing.T) {
	for _, pay := range []bool{true, false} {
		r, id := resentAndFailed(t)
		if c, m := r.post("/admin/refunds/retry", map[string]string{"id": id, "tx": failTx(2)}); c != 200 {
			t.Fatal(m)
		}
		if c, m := r.post("/admin/refunds/hand", map[string]string{"id": id}); c != 200 {
			t.Fatal("by hand:", m)
		}
		if r.cancel(id, "") == 200 {
			t.Fatal("cancelled while a person pays")
		}
		if pay {
			r.pays(77, failTo, r.refund().Units, false)
			if r.paid77(id) != 200 || r.cancel(id, "") == 200 || r.balance() != 0 {
				t.Error("paid by hand")
			}
			continue
		}
		if c, m := r.postAny("/admin/refunds/hand", map[string]any{"id": id, "undo": true, "not_sent": true}); c != 200 {
			t.Fatal(m)
		}
		if r.cancel(id, "") == 200 {
			t.Error("an undo takes the choice back")
		}
		r.chain(3, "0x0")
		r.settle("-refunds")
		if r.sent() != 3 || r.cancel(id, "") != 200 || r.balance() != 3_000_000 {
			t.Error("third failed, not cancelled", r.sent(), r.balance())
		}
	}
}

// Without "first:": an honest payment made after the registration, named days
// later, counts; and what happens when it was registered twice.
func TestRefundsMoreNoFirstHonest(t *testing.T) {
	r, id := byHandRig(t)
	reg := time.Now().UTC().Add(-72 * time.Hour)
	j, _ := readJournal(r.dir)
	e := j["refund:"+id]
	e.At = reg
	appendJournal(r.dir, e)
	writeJSONAtomic(handPath(r.dir), map[string]time.Time{"refund:" + id: reg})
	for _, n := range []*failNode{r.n1, r.n2} {
		n.set(func() { n.age = 71 * 3600 })
	}
	if r.paid77(id) != 200 {
		t.Error("an honest payment is refused")
	}
}

// retriedAndLeaked: a transfer failed on chain, or was dropped, a person had it
// sent again, and the key was reported leaked before settle did.
func retriedAndLeaked(t *testing.T, dropped bool) (*failRig, string) {
	r, id := (*failRig)(nil), ""
	if dropped {
		r, id = droppedRefund(t)
		r.took(50, 7, poolWallet, 0, "0x1")
		if c, m := r.retry(id, failTx(50)); c != 200 {
			t.Fatal(m)
		}
	} else {
		r = newFailRig(t)
		r.chain(1, "0x0")
		r.settle("-refunds")
		id = r.refund().ID
		if c, m := r.post("/admin/refunds/retry", map[string]string{"id": id, "tx": failTx(1)}); c != 200 {
			t.Fatal(m)
		}
	}
	r.leak()
	return r, id
}

// Sent again by a person, then the key was reported leaked: settle holds it, and
// the choice is not taken back. It waits for a person, and no money moves.
func TestLeakedRetryStaysHeld(t *testing.T) {
	for _, dropped := range []bool{false, true} {
		r, id := retriedAndLeaked(t, dropped)
		if r.ways(id, 1, failTx(50)) || r.sent() != 1 || r.balance() != 0 || r.refund().ID != id {
			t.Errorf("dropped %v: sent %d, balance %d", dropped, r.sent(), r.balance())
		}
	}
}

// What a cancel puts back on a leaked key's balance is out of reach of
// whoever has the key. Only a person refunds it.
func TestLeakedBalanceIsFrozen(t *testing.T) {
	f, b := endedFixture(t, whyClosed)
	if resp, body := f.do("POST", "/billing/refund", refundBody, f.bearer()); resp.StatusCode != 200 {
		t.Fatal(body)
	}
	f.end(whyLeaked)
	aMinuteLater(t, b.KeysPath)
	id := b.st.Refunds[0].ID
	if err := b.CancelRefund(id, ""); err != nil || b.Balance(f.keyID) != 7_000_000 {
		t.Fatal(err, b.Balance(f.keyID))
	}
	for _, c := range [][3]string{{"POST", chatURL, oaBody}, {"POST", msgURL, anBody}, {"GET", "/v1/models", ""}, {"GET", "/billing", ""},
		{"POST", "/billing/refund", refundBody}, {"POST", "/billing/invoice", `{"usd":5,"chain":"base"}`}} {
		for _, auth := range []map[string]string{f.bearer(), f.xkey()} {
			if resp, body := f.do(c[0], c[1], c[2], auth); resp.StatusCode != 401 && resp.StatusCode != 403 {
				t.Errorf("%s %s: %d %s", c[0], c[1], resp.StatusCode, body)
			}
		}
	}
	if f.up.hits.Load() != 0 || len(b.st.Refunds) != 0 || b.Balance(f.keyID) != 7_000_000 {
		t.Fatal("the leaked key moved money", b.st.Refunds, b.Balance(f.keyID))
	}
}
