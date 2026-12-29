package main

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// An RPC answers one fresh range short (a lagging node, returning no logs),
// so a payment in that range is missed and the watcher relies on the overlap
// below the cursor to catch it next round. The next round's overlap read
// fails once while the fresh read succeeds. The payment must not be lost for
// good: the watcher's documented promise is that it "rescans an overlap below
// its cursor every round, so an RPC node that lags once cannot lose a payment".
func TestScanFailedOverlapIsReadAgain(t *testing.T) {
	now := scanEpoch
	b, sc := scanNew(t, t.TempDir(), 1000, scanEpoch, func() time.Time { return now })
	inv := scanInvoice(t, b, "k1", 5)
	scanOnce(t, b) // cursor 995, window 2000, overlap 50

	sc.setBlockTime(2990, scanEpoch.Add(10*time.Minute))
	sc.addLog(scanLog{Tx: "0xpay", Index: 0, Block: 2990, Units: inv.Units})
	sc.setHead(3000) // safe 2995; fresh range 996..2995
	sc.setLag(func(call int, from, to uint64) bool { return from == 996 && to == 2995 })
	scanOnce(t, b)

	sc.setLag(nil)
	sc.setHead(5000) // safe 4995; old overlap 2946..2995, fresh 2996..4995
	sc.setFail(func(call int, from, to uint64) bool { return from == 2946 && to == 2995 })
	c := b.chains["base"]
	if err := b.scan(context.Background(), c); err != nil {
		t.Fatalf("overlap error must not fail the round: %v", err)
	}
	sc.setFail(nil)
	scanOnce(t, b)
	if got := b.Balance("k1"); got != inv.Units {
		t.Fatalf("balance %d, want %d: a payment in the overlap lost after its one rescan failed (unmatched %d, pending %d)",
			got, inv.Units, len(b.st.Unmatched), len(b.st.Pending))
	}
}

// The same with the second look failing for many rounds: still found, once.
func TestScanOverlapFailsForLong(t *testing.T) {
	now := scanEpoch
	b, sc := scanNew(t, t.TempDir(), 1000, scanEpoch, func() time.Time { return now })
	inv := scanInvoice(t, b, "k1", 5)
	scanOnce(t, b)
	sc.setBlockTime(2990, scanEpoch.Add(10*time.Minute))
	sc.addLog(scanLog{Tx: "0xpay", Index: 0, Block: 2990, Units: inv.Units})
	sc.setHead(3000)
	sc.setLag(func(int, uint64, uint64) bool { return true })
	scanOnce(t, b)
	sc.setLag(nil)
	for i := range uint64(10) {
		start := b.st.Cursor["base"]
		sc.setHead(5000 + 2000*i)
		sc.setFail(func(_ int, from, _ uint64) bool { return from <= start })
		if err := b.scan(context.Background(), b.chains["base"]); err != nil {
			t.Fatal(err)
		}
	}
	sc.setFail(nil)
	for range 3 {
		scanOnce(t, b)
	}
	if got := b.Balance("k1"); got != inv.Units || len(b.redo) != 0 {
		t.Fatalf("balance %d, want %d once; redo %v", got, inv.Units, b.redo)
	}
}

// Credited, then read again from far below after a long failure: not twice.
func TestScanReadAgainCreditsOnce(t *testing.T) {
	now := scanEpoch
	b, sc := scanNew(t, t.TempDir(), 1000, scanEpoch, func() time.Time { return now })
	inv := scanInvoice(t, b, "k1", 5)
	scanOnce(t, b)
	sc.setBlockTime(1500, scanEpoch.Add(10*time.Minute))
	sc.addLog(scanLog{Tx: "0xpay", Index: 0, Block: 1500, Units: inv.Units})
	sc.setHead(1505)
	scanOnce(t, b)
	for i := range uint64(10) {
		start := b.st.Cursor["base"]
		sc.setHead(3500 + 2000*i)
		sc.setFail(func(_ int, from, _ uint64) bool { return from <= start })
		if err := b.scan(context.Background(), b.chains["base"]); err != nil {
			t.Fatal(err)
		}
	}
	sc.setFail(nil)
	scanOnce(t, b)
	if got := b.Balance("k1"); got != inv.Units || len(b.st.Unmatched) != 0 {
		t.Fatalf("balance %d, want %d; unmatched %d", got, inv.Units, len(b.st.Unmatched))
	}
}

// An RPC that no longer has the blocks of a failed second look: later ones still get theirs.
func TestScanOldRangesRefused(t *testing.T) {
	b, sc, step := scanAt1000(t)
	head := uint64(1000)
	bad := true
	sc.setFail(func(_ int, from, _ uint64) bool { return bad && from <= b.st.Cursor["base"] || from+1000 < sc.head })
	for range 200 { // 1200 blocks while the second look fails
		head += 6
		if err := step(head); err != nil {
			t.Fatal(err)
		}
	}
	bad = false // healthy again for everything recent
	for range 5 {
		head += 6
		step(head)
	}
	scanLatePayment(t, b, sc, step, head+6)
}

// A long gap is read a little per round.
func TestScanCallsPerRound(t *testing.T) {
	for _, win := range []uint64{0, 10} {
		b, sc, step := scanAt1000(t)
		head := uint64(1000)
		sc.setFail(func(_ int, from, _ uint64) bool { return from <= b.st.Cursor["base"] })
		for range 173 {
			head += 2000
			if err := step(head); err != nil {
				t.Fatal(err)
			}
		} // 346k blocks: a day on arbitrum
		sc.setFail(nil)
		if win > 0 {
			b.window["base"] = win
		}
		c0, _ := sc.counts()
		step(head + 6)
		c1, _ := sc.counts()
		if c1-c0 > 10 {
			t.Errorf("window %d: %d reads in one round", win, c1-c0)
		}
	}
}

// A waiting transfer on another chain or in another currency is not this invoice's.
func TestScanCapUnrelated(t *testing.T) {
	for _, kind := range []string{"none", "arbitrum USDC", "ethereum:eth"} {
		now := scanEpoch
		b, _ := scanNew(t, t.TempDir(), 1000, scanEpoch, func() time.Time { return now })
		b.MaxBalance = 100_000_000
		inv := scanInvoice(t, b, "k1", 60)
		now = inv.Expires.Add(invoiceGrace + time.Second)
		l := logEntry{TxHash: "0xother", LogIndex: "0x0", BlockNumber: "0x1", Data: fmt.Sprintf("0x%x", inv.Units)}
		switch kind {
		case "arbitrum USDC":
			b.st.Pending = append(b.st.Pending, pendingLog{Chain: "arbitrum", Log: l, Since: now})
		case "ethereum:eth":
			l.Data = fmt.Sprintf("0x%x%09x", 0, 0)
			l.Data = "0x" + hexBig(fmt.Sprintf("0x%x", inv.Units)).Text(16)
			v := hexBig(l.Data)
			v.Mul(v, hexBig("0x3b9aca00"))
			l.Data = "0x" + v.Text(16)
			b.st.Pending = append(b.st.Pending, pendingLog{Chain: kind, Log: l, Since: now})
		}
		if _, err := b.NewInvoice("k1", "base", 60, ""); err != nil {
			t.Errorf("CAP %s waiting: %.90s", kind, err)
		}
	}
}

func scanAt1000(t *testing.T) (*Billing, *scanChain, func(uint64) error) {
	b, sc := scanNew(t, t.TempDir(), 1000, scanEpoch, func() time.Time { return scanEpoch.Add(time.Hour) })
	scanOnce(t, b)
	return b, sc, func(h uint64) error { sc.setHead(h); return b.scan(context.Background(), b.chains["base"]) }
}

func scanLatePayment(t *testing.T, b *Billing, sc *scanChain, step func(uint64) error, head uint64) {
	t.Helper()
	inv := scanInvoice(t, b, "k1", 5)
	sc.setBlockTime(head-6, scanEpoch.Add(70*time.Minute))
	sc.addLog(scanLog{Tx: "0xpay", Block: head - 6, Units: inv.Units})
	sc.setLag(func(_ int, from, _ uint64) bool { return true })
	step(head)
	sc.setLag(nil)
	for i := uint64(1); i <= 40; i++ {
		step(head + 6*i)
	}
	if got := b.Balance("k1"); got != inv.Units {
		t.Errorf("payment missed by one lagging answer never found: balance %d want %d; redo-stuck; cursor %d", got, inv.Units, b.st.Cursor["base"])
	}
}
