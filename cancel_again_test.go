package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A dropped refund whose resend then failed on chain can still be cancelled by
// a person: the chain shows the current transfer moved no money, so the money
// goes back on the key's balance and nothing more is sent.
func TestCancelAfterResentTransferFailed(t *testing.T) {
	r := newFailRig(t)
	os.WriteFile(filepath.Join(r.dir, "address"), []byte(poolWallet+"\n"), 0o600)
	id := r.refund().ID
	r.settle("-refunds") // failTx(1) dropped: no receipt, journal broadcast, nonce 7
	// another transaction of the wallet took its nonce and paid nothing
	r.took(50, 7, poolWallet, 0, "0x1")
	if c, m := r.retry(id, failTx(50)); c != 200 {
		t.Fatalf("retry: %d %s", c, m)
	}
	// the resent transfer goes out and fails on chain
	r.chain(2, "0x0")
	r.settle("-refunds")
	j, _ := readJournal(r.dir)
	if e := j["refund:"+id]; e.Stage != "broadcast" || e.Tx != failTx(2) {
		t.Fatalf("setup: journal %+v", e)
	}
	if r.sent() != 2 {
		t.Fatalf("setup: sent %d", r.sent())
	}
	if c, m := r.post("/admin/refunds/cancel", map[string]string{"id": id}); c != 200 {
		t.Fatalf("cancel after the resent transfer failed on chain: %d %s", c, m)
	}
	if r.balance() != 3_000_000 {
		t.Fatalf("balance %d, want it back on the key", r.balance())
	}
	if r.sent() != 2 {
		t.Fatalf("sent %d after cancel", r.sent())
	}
}

// resentAndFailed: a refund whose first transfer was dropped and whose second
// one failed on chain.
func resentAndFailed(t *testing.T) (*failRig, string) {
	r, id := droppedRefund(t)
	r.took(50, 7, poolWallet, 0, "0x1")
	if c, m := r.retry(id, failTx(50)); c != 200 {
		t.Fatal(m)
	}
	r.chain(2, "0x0")
	r.settle("-refunds")
	return r, id
}

// Cancelling after a second transfer needs both RPCs on both transfers.
func TestCancelAfterResendNeedsCertainty(t *testing.T) {
	for name, x := range map[string]func(r *failRig, n *failNode){
		"down":                          func(r *failRig, n *failNode) { n.down = true },
		"the new one is not known":      func(r *failRig, n *failNode) { delete(n.status, failTx(2)) },
		"the new one paid":              func(r *failRig, n *failNode) { n.status[failTx(2)] = "0x1" },
		"the new one is not final":      func(r *failRig, n *failNode) { n.final = 99 },
		"the dropped one landed":        func(r *failRig, n *failNode) { n.status[failTx(1)] = "0x1" },
		"what took its place is unseen": func(r *failRig, n *failNode) { delete(n.status, failTx(50)) },
	} {
		for i := range 2 {
			t.Run(name, func(t *testing.T) {
				r, id := resentAndFailed(t)
				n := []*failNode{r.n1, r.n2}[i]
				n.set(func() { x(r, n) })
				if c := r.cancel(id, ""); c == 200 || r.balance() != 0 {
					t.Fatalf("RPC %d: cancelled, balance %d", i+1, r.balance())
				}
			})
		}
	}
	r, id := resentAndFailed(t)
	if c := r.cancel(id, ""); c != 200 || r.balance() != 3_000_000 {
		t.Fatal(c, r.balance())
	}
}

// Resent, and settle died after it sent and before it noted the transaction: it
// may be out, so it is not cancelled, whatever a person names, and not sent again.
func TestCancelAfterResendWithoutATransaction(t *testing.T) {
	r, id := droppedRefund(t)
	r.took(50, 7, poolWallet, 0, "0x1")
	if c, m := r.retry(id, failTx(50)); c != 200 {
		t.Fatal(m)
	}
	j, _ := readJournal(r.dir)
	e := j["refund:"+id]
	appendJournal(r.dir, journalEntry{Kind: "refund", ID: id, To: e.To, Units: e.Units, Chain: e.Chain, Stage: "intent", At: time.Now()})
	r.open()
	for _, by := range []string{"", failTx(1), failTx(2), failTx(50)} {
		if c := r.cancel(id, by); c == 200 || r.balance() != 0 {
			t.Fatalf("cancelled with %q, balance %d", by, r.balance())
		}
	}
	r.settle("-refunds")
	if r.sent() != 1 {
		t.Fatal("sent", r.sent())
	}
}

// The choice after a second failure is one or the other as well.
func TestSecondFailureResendOrCancel(t *testing.T) {
	r, id := resentAndFailed(t)
	if c, m := r.post("/admin/refunds/retry", map[string]string{"id": id, "tx": failTx(2)}); c != 200 {
		t.Fatal(m)
	}
	if r.cancel(id, "") == 200 || r.balance() != 0 {
		t.Fatal("cancelled after the choice to send again")
	}
	r, id = resentAndFailed(t)
	if r.cancel(id, "") != 200 {
		t.Fatal("not cancelled")
	}
	if c, _ := r.post("/admin/refunds/retry", map[string]string{"id": id, "tx": failTx(2)}); c == 200 {
		t.Fatal("sent again after it was cancelled")
	}
	r.settle("-refunds")
	if r.sent() != 2 || r.balance() != 3_000_000 {
		t.Fatal(r.sent(), r.balance())
	}
}
