package main

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

const capTo = "0x1234567890abcdef1234567890abcdef12345678"

// Money a key asked back counts against its cap until it is sent, and the
// answer says so and when it can top up again.
func TestCapCountsRefundNotSentYet(t *testing.T) {
	f := newFixture(t, Config{}, nil)
	b, _ := newTestBilling(t, f.dir)
	f.gw.billing = b
	b.MaxBalance = 100_000_000
	b.st.Balances[f.keyID] = 60_000_000
	b.st.Refunds = []*Refund{ // none of these counts: paid, or of another key
		{ID: "old", Key: f.keyID, Units: 90_000_000, PaidTx: "0xpaid"},
		{ID: "other", Key: "somebody", Units: 90_000_000},
	}
	if r, body := f.do("POST", "/billing/refund", `{"address":"`+capTo+`","chain":"base"}`, f.bearer()); r.StatusCode != 200 {
		t.Fatalf("refund: %d %s", r.StatusCode, body)
	}
	r, body := f.do("POST", "/billing/invoice", `{"usd":60,"chain":"base"}`, f.bearer())
	if r.StatusCode != 400 {
		t.Fatalf("60 asked back + 60 new over the cap: %d %s", r.StatusCode, body)
	}
	for _, want := range []string{"at most $100", "$60.00 of that is a refund you asked for that is not sent yet", "Refunds go out every hour", "up to $100.00", "up to $40.00 now", "GET /billing"} {
		if !strings.Contains(body, want) {
			t.Errorf("the answer lacks %q: %s", want, body)
		}
	}
	if r, body := f.do("POST", "/billing/invoice", `{"usd":40,"chain":"base"}`, f.bearer()); r.StatusCode != 200 {
		t.Fatalf("60 asked back + 40 new: %d %s", r.StatusCode, body)
	}
	b.mu.Lock()
	b.st.Refunds[2].PaidTx = "0xsent"
	b.mu.Unlock()
	if r, body := f.do("POST", "/billing/invoice", `{"usd":59,"chain":"base"}`, f.bearer()); r.StatusCode != 200 { // 40 and a tail below a cent are open
		t.Fatalf("after the refund was sent: %d %s", r.StatusCode, body)
	}
	// No refund waits: the answer does not speak of one.
	if _, body := f.do("POST", "/billing/invoice", `{"usd":60,"chain":"base"}`, f.bearer()); !strings.Contains(body, "at most $100") || strings.Contains(body, "you asked for") {
		t.Fatalf("no refund waits: %s", body)
	}
}

// What the refund leaves no room for is not promised.
func TestCapRefundPromisesNoMoreThanTheCap(t *testing.T) {
	b, _ := newTestBilling(t, t.TempDir())
	b.MaxBalance = 100_000_000
	b.st.Balances["k"] = 70_000_000
	b.st.Refunds = []*Refund{{ID: "r", Key: "k", Units: 19_900_000, Fee: 100_000}}
	_, err := b.NewInvoice("k", "base", 50, "")
	if err == nil || !strings.Contains(err.Error(), "up to $30.00") || !strings.Contains(err.Error(), "up to $10.00 now") {
		t.Fatalf("70 + 20 asked back: %v", err)
	}
	b.st.Balances["k"] = 99_900_000
	if _, err = b.NewInvoice("k", "base", 5, ""); err == nil || strings.Contains(err.Error(), "up to $") {
		t.Fatalf("nothing can be added even after the refund: %v", err)
	}
}

// An ETH refund counts at the price of the moment, and without one the cap
// cannot be checked.
func TestCapCountsETHRefund(t *testing.T) {
	b := ethBilling(t, "http://127.0.0.1:9")
	b.MaxBalance = 100_000_000
	p, ok := b.ethUSD()
	if !ok {
		t.Fatal("no price")
	}
	b.st.Refunds = []*Refund{{ID: "r", Key: "k", Currency: curETH, Units: microsToGwei(60_000_000, p)}}
	if _, err := b.NewInvoice("k", "ethereum", 50, ""); err == nil || !strings.Contains(err.Error(), "not sent yet") {
		t.Fatalf("60 in ETH asked back + 50: %v", err)
	}
	if _, err := b.NewInvoice("k", "ethereum", 30, ""); err != nil {
		t.Fatalf("60 in ETH asked back + 30: %v", err)
	}
	b.now = func() time.Time { return time.Now().Add(100 * time.Hour) } // the price is stale
	if _, err := b.NewInvoice("k", "ethereum", 10, ""); err == nil || !strings.Contains(err.Error(), "no current ETH price") {
		t.Fatalf("no price: %v", err)
	}
	b.st.Refunds[0].PaidTx = "0xsent"
	if _, err := b.NewInvoice("k", "ethereum", 10, ""); err != nil {
		t.Fatalf("sent, no price needed: %v", err)
	}
}

// Only a new invoice is refused: one that was open before the refund is paid
// and credited as always, also over the cap.
func TestCapNeverStopsAPaymentOnItsWay(t *testing.T) {
	now := scanEpoch
	b, sc := scanNew(t, t.TempDir(), 1000, scanEpoch, func() time.Time { return now })
	b.MaxBalance = 100_000_000
	inv := scanInvoice(t, b, "k", 60)
	b.mu.Lock()
	b.st.Refunds = []*Refund{{ID: "r", Key: "k", Units: 90_000_000}}
	b.mu.Unlock()
	if _, err := b.NewInvoice("k", "base", 5, ""); err == nil {
		t.Fatal("a new invoice over the cap")
	}
	sc.setBlockTime(990, now.Add(time.Minute))
	sc.addLog(scanLog{Tx: "0xpay", Index: 0, Block: 990, Units: inv.Units})
	now = now.Add(2 * time.Minute)
	scanOnce(t, b)
	if b.Balance("k") != inv.Units || len(b.st.Unmatched) != 0 {
		t.Fatalf("the payment was not credited: balance %d, unmatched %+v", b.Balance("k"), b.st.Unmatched)
	}
}

// The amounts a refusal names are accepted, in both currencies, and with too
// many open invoices it says that instead of naming any.
func TestCapNamesAmountsThatWork(t *testing.T) {
	named := regexp.MustCompile(`up to \$([0-9.]+) now`)
	for _, cur := range []string{"", curETH} {
		for i := range int64(400) {
			b := ethBilling(t, "http://127.0.0.1:9")
			b.MaxBalance = 100_000_000
			b.SetETHPrice(1500+float64(i)*7.77, time.Now())
			back := 1_000_000 + i*237_913
			b.st.Refunds = []*Refund{{ID: "r", Key: "k", Units: back}}
			_, err := b.NewInvoice("k", "ethereum", 101, cur)
			if err == nil {
				t.Fatal("not refused")
			}
			m := named.FindStringSubmatch(err.Error())
			if m == nil {
				if back < 98_000_000 {
					t.Fatalf("%s $%d asked back: no amount in %v", cur, back, err)
				}
				continue
			}
			usd, _ := strconv.ParseFloat(m[1], 64)
			if _, err := b.NewInvoice("k", "ethereum", usd, cur); err != nil {
				t.Fatalf("%s %s named, then refused: %v", cur, m[1], err)
			}
		}
	}
	b, _ := newTestBilling(t, t.TempDir())
	b.MaxBalance = 100_000_000
	b.st.Refunds = []*Refund{{ID: "r", Key: "k", Units: 40_000_000}}
	for range maxOpenPerKey {
		if _, err := b.NewInvoice("k", "base", 5, ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.NewInvoice("k", "base", 60, ""); err == nil || !strings.Contains(err.Error(), fmt.Sprint("this key has ", maxOpenPerKey, " unpaid invoices")) {
		t.Fatalf("%d open invoices: %v", maxOpenPerKey, err)
	}
}
