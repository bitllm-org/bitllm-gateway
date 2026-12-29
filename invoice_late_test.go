package main

import (
	"testing"
	"time"
)

// A payment sent inside the grace window is the key's money on its way in even
// after the grace ends, until the watcher credits it (it waits in Pending for
// the second RPC). MaxBalance bounds "a key's balance plus its unpaid
// invoices" (billing.go), so an invoice that such a payment is about to pay
// must count against the cap: a new invoice that would take the key over the
// cap must be refused.
func TestMaxBalanceCountsLatePaymentInFlight(t *testing.T) {
	now := scanEpoch
	b, sc := scanNew(t, t.TempDir(), 1000, scanEpoch, func() time.Time { return now })
	b.MaxBalance = 100_000_000 // $100
	invA := scanInvoice(t, b, "k1", 60)
	deadline := invA.Expires.Add(invoiceGrace)

	// The buyer sends $60 just before the grace ends; the second RPC has not
	// confirmed it yet, so the watcher keeps the transfer in Pending.
	sc.setKnown(map[string]bool{})
	sc.setBlockTime(990, deadline.Add(-time.Minute))
	sc.addLog(scanLog{Tx: "0xlate", Index: 0, Block: 990, Units: invA.Units})
	now = deadline.Add(time.Second)
	scanOnce(t, b)
	if len(b.st.Pending) != 1 || b.Balance("k1") != 0 {
		b.mu.Lock()
		p, n, bal := len(b.st.Pending), len(b.st.Invoices), b.st.Balances["k1"]
		b.mu.Unlock()
		t.Fatalf("setup: pending %d invoices %d balance %d", p, n, bal)
	}

	// The grace is over by the wall clock. The key already has $60 coming in,
	// so another $60 would put it at $120, over the $100 cap.
	now = deadline.Add(2 * time.Second)
	invB, err := b.NewInvoice("k1", "base", 60, "")
	if err != nil {
		return // refused: the cap holds
	}
	// On the present code the invoice is granted; once the sent payment is
	// credited the key holds more than the cap.
	sc.setKnown(nil)
	scanOnce(t, b)
	bal := b.Balance("k1")
	if bal != invA.Units {
		t.Fatalf("setup: balance %d, want %d; unmatched %+v", bal, invA.Units, b.st.Unmatched)
	}
	t.Fatalf("cap %d bypassed: invoice of %d units granted while %d units of a payment sent inside the grace were in flight; key now holds %d (balance %d + open invoice %d) > %d",
		b.MaxBalance, invB.Units, invA.Units, bal+invB.Units, bal, invB.Units, b.MaxBalance)
}
