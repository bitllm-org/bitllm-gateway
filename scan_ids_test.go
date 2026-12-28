package main

import (
	"context"
	"testing"
)

// A transfer is known by its transaction hash and log index: a log without
// them waits, and one index written in two ways is one transfer.
func TestScanTransferIDs(t *testing.T) {
	b, f, c := secSetup(t)
	inv, _ := b.NewInvoice("k", "base", 10, "")
	good := secLog(transferSig, "0xabcd", f.head-10, inv.Units)
	f.real[""], f.real["0xabcd"] = good, good
	with := func(field string, v any) map[string]any {
		l := secLog(transferSig, "0xabcd", f.head-10, inv.Units)
		l[field] = v
		return l
	}
	f.logs = []map[string]any{with("transactionHash", ""), with("logIndex", ""), with("logIndex", "x")}
	b.scan(context.Background(), c)
	if got := b.Balance("k"); got != 0 {
		t.Fatalf("credited %d from logs without an id", got)
	}
	// The complete log, seen on the next look at the same blocks, still pays.
	f.logs = []map[string]any{with("logIndex", "0x00"), with("logIndex", "0"), good}
	f.head += 5
	b.scan(context.Background(), c)
	if got := b.Balance("k"); got != inv.Units {
		t.Fatalf("credited %d, want %d", got, inv.Units)
	}
	if n := len(b.st.Unmatched); n != 0 {
		t.Fatalf("one transfer was counted %d more times", n)
	}
}
