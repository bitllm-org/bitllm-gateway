package main

import (
	"testing"
	"time"
)

// A transfer whose block time is inside the 48 h grace window pays its
// invoice.
// Pruning by wall clock in NewInvoice must not drop that invoice before the
// watcher has scanned the block: the block may already exist, or the watcher
// may be behind (normal with 12 confirmations, or after an outage).
func TestPaymentInGraceSurvivesPrune(t *testing.T) {
	now := scanEpoch
	b, sc := scanNew(t, t.TempDir(), 1000, scanEpoch, func() time.Time { return now })
	inv := scanInvoice(t, b, "k1", 5)
	deadline := inv.Expires.Add(invoiceGrace)
	at := deadline.Add(-time.Minute) // sent inside the grace window
	sc.setBlockTime(990, at)
	sc.addLog(scanLog{Tx: "0xlate", Index: 0, Block: 990, Units: inv.Units})

	// The grace is over by the gateway's clock, and another buyer asks for
	// an invoice through POST /billing/invoice before the watcher's next scan.
	now = deadline.Add(time.Second)
	if _, err := b.NewInvoice("k2", "base", 5, ""); err != nil {
		t.Fatal(err)
	}

	scanOnce(t, b)

	if got := b.Balance("k1"); got != inv.Units {
		t.Fatalf("a payment sent %v before the deadline credited %d, want %d", deadline.Sub(at), got, inv.Units)
	}
	if len(b.st.Unmatched) != 0 {
		t.Fatalf("a payment inside the grace went unmatched: %d entries", len(b.st.Unmatched))
	}
}

// Control: the same payment with the same clock, but nobody calls NewInvoice
// after the grace ends, is credited.
func TestControlPaymentInGraceWithoutPrune(t *testing.T) {
	now := scanEpoch
	b, sc := scanNew(t, t.TempDir(), 1000, scanEpoch, func() time.Time { return now })
	inv := scanInvoice(t, b, "k1", 5)
	deadline := inv.Expires.Add(invoiceGrace)
	at := deadline.Add(-time.Minute)
	sc.setBlockTime(990, at)
	sc.addLog(scanLog{Tx: "0xlate", Index: 0, Block: 990, Units: inv.Units})
	now = deadline.Add(time.Second)
	scanOnce(t, b)
	if got := b.Balance("k1"); got != inv.Units || len(b.st.Unmatched) != 0 {
		t.Fatalf("control: balance %d want %d, unmatched %d", got, inv.Units, len(b.st.Unmatched))
	}
}
