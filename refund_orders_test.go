package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// (2) which orders of journal lines keep a refund from being cancelled.
func TestRefundsResentOrders(t *testing.T) {
	a, b := "0x"+strings.Repeat("ab", 32), "0x"+strings.Repeat("cd", 32)
	up := func(s string) string { return "0x" + strings.ToUpper(s[2:]) }
	bc := func(tx string) journalEntry { return journalEntry{Stage: "broadcast", Tx: tx} }
	again := func(tx string) journalEntry { return journalEntry{Stage: "failed", Tx: tx, Evidence: "x"} }
	asked := func(tx string) journalEntry {
		return journalEntry{Stage: "broadcast", Tx: tx, Evidence: "a person asked to cancel: x"}
	}
	intent, unsigned := journalEntry{Stage: "intent"}, journalEntry{Stage: "failed"}
	for name, c := range map[string]struct {
		want bool
		l    []journalEntry
	}{
		"nothing":                       {false, nil},
		"resent":                        {true, []journalEntry{intent, bc(a), again(a)}},
		"started":                       {true, []journalEntry{intent, bc(a), again(a), intent}},
		"could not sign":                {true, []journalEntry{intent, bc(a), again(a), intent, unsigned}},
		"by hand and undone":            {true, []journalEntry{bc(a), again(a), intent, unsigned, intent, unsigned}},
		"new one":                       {false, []journalEntry{bc(a), again(a), intent, bc(b)}},
		"new one twice":                 {false, []journalEntry{bc(a), again(a), intent, bc(b), bc(up(b))}},
		"old one again":                 {true, []journalEntry{bc(a), again(a), bc(a)}},
		"old one again, other case":     {true, []journalEntry{bc(a), again(up(a)), bc(up(a)), bc(a)}},
		"old one, asked to cancel":      {true, []journalEntry{bc(a), asked(a), again(a), asked(up(a))}},
		"twice resent":                  {true, []journalEntry{bc(a), again(a), intent, bc(b), again(b), intent}},
		"twice resent, first one again": {true, []journalEntry{bc(a), again(a), bc(b), again(up(b)), bc(up(a))}},
		"only the failed line is there": {true, []journalEntry{again(a), bc(up(a))}},
	} {
		dir := t.TempDir()
		for _, e := range c.l {
			e.Kind, e.ID = "refund", "r"
			appendJournal(dir, e)
			appendJournal(dir, journalEntry{Kind: "refund", ID: "other", Stage: "broadcast", Tx: "0x" + strings.Repeat("ee", 32)})
			appendJournal(dir, journalEntry{Kind: "payout", ID: "r", Stage: "broadcast", Tx: "0x" + strings.Repeat("ef", 32)})
		}
		if got, _, err := refundSends(dir, "r"); err != nil || got != c.want {
			t.Errorf("%s: %v %v", name, got, err)
		}
	}
}

// A refund dropped, sent again, and the new transfer failed or was dropped too.
func TestRefundsSecondTransfer(t *testing.T) {
	setup := func(t *testing.T) (*failRig, string) {
		r, id := droppedRefund(t)
		r.took(50, 7, poolWallet, 0, "0x1")
		if c, m := r.retry(id, failTx(50)); c != 200 {
			t.Fatal(m)
		}
		if r.cancel(id, "") == 200 || r.cancel(id, failTx(50)) == 200 {
			t.Fatal("cancelled before the new transfer is known")
		}
		r.settle("-refunds")
		if r.sent() != 2 {
			t.Fatal(r.sent())
		}
		if r.cancel(id, "") == 200 || r.cancel(id, failTx(1)) == 200 {
			t.Fatal("cancelled while the second may land")
		}
		return r, id
	}
	t.Run("failed on chain", func(t *testing.T) {
		r, id := setup(t)
		r.chain(2, "0x0")
		for _, x := range []*failNode{r.n1, r.n2} {
			x.set(func() { x.down = true })
			if r.cancel(id, "") == 200 {
				t.Fatal("silent RPC")
			}
			x.set(func() { x.down = false; x.status[failTx(2)] = "0x1" })
			if r.cancel(id, "") == 200 {
				t.Fatal("RPCs differ")
			}
			x.set(func() { x.status[failTx(2)] = "0x0" })
		}
		if r.cancel(id, "") != 200 || r.balance() != 3_000_000 {
			t.Fatal("not cancelled", r.balance())
		}
		r.settle("-refunds")
		if r.sent() != 2 || r.cancel(id, "") == 200 || r.balance() != 3_000_000 {
			t.Fatal(r.sent(), r.balance())
		}
	})
	t.Run("succeeded", func(t *testing.T) {
		r, id := setup(t)
		r.chain(2, "0x1")
		if r.cancel(id, "") == 200 || r.cancel(id, failTx(50)) == 200 {
			t.Fatal("cancelled a paid one")
		}
		r.settle("-refunds")
		if r.refund().PaidTx != failTx(2) || r.balance() != 0 {
			t.Fatal(r.refund())
		}
	})
}

func byHandRig(t *testing.T) (*failRig, string) {
	r := newFailRig(t)
	id := r.refund().ID
	if c, m := r.post("/admin/refunds/hand", map[string]string{"id": id}); c != 200 {
		t.Fatal(m)
	}
	r.pays(77, failTo, r.refund().Units, false)
	return r, id
}

func (r *failRig) paid77(id string) int {
	c, _ := r.post("/admin/refunds/paid", map[string]string{"id": id, "tx": failTx(77)})
	return c
}

// (3) either RPC saying old, or nothing, is enough to refuse.
func TestRefundsHandAge(t *testing.T) {
	for name, c := range map[string]struct {
		a1, a2 int64
		ok     bool
	}{"fresh": {0, 0, true}, "nine minutes": {540, 540, true}, "old on 1": {3600, 0, false}, "old on 2": {0, 3600, false}, "old": {3600, 3600, false},
		"1 in the future, 2 old": {-1 << 40, 3600, false}, "2 in the future, 1 old": {3600, -1 << 40, false}} {
		r, id := byHandRig(t)
		r.n1.set(func() { r.n1.age = c.a1 })
		r.n2.set(func() { r.n2.age = c.a2 })
		if got := r.paid77(id); (got == 200) != c.ok {
			t.Errorf("%s: %d", name, got)
		}
	}
}

// One RPC is honest and says old; the other answers the block or the receipt oddly.
func TestRefundsHandAgeOddAnswers(t *testing.T) {
	for _, odd := range []string{`null`, `{}`, `""`, `{"timestamp":""}`, `{"timestamp":"0x"}`, `{"timestamp":null}`, `{"timestamp":"0xffffffffffffffff"}`,
		`{"timestamp":"0x7fffffffffffffff"}`, `{"timestamp":"0xfffffff1886e0900"}`, `{"timestamp":"0xffffffffffffffffff"}`} {
		for _, first := range []bool{true, false} {
			r, id := byHandRig(t)
			r.n1.set(func() { r.n1.age = 3600 })
			r.n2.set(func() { r.n2.age = 3600 })
			n := map[bool]*failNode{true: r.n1, false: r.n2}[first]
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
				raw, _ := io.ReadAll(q.Body)
				if strings.Contains(string(raw), "eth_getBlockByNumber") && !strings.Contains(string(raw), "finalized") {
					fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":%s}`, odd)
					return
				}
				q.Body = io.NopCloser(strings.NewReader(string(raw)))
				n.ServeHTTP(w, q)
			}))
			defer s.Close()
			ch := r.b.chains["ethereum"]
			if first {
				ch.RPC = s.URL
			} else {
				ch.VerifyRPC = s.URL
			}
			r.b.chains["ethereum"] = ch
			if r.paid77(id) == 200 {
				t.Errorf("block %s on first=%v: an old transfer counts", odd, first)
			}
		}
	}
}

// settle-hand.json without the "first:" entry: is the age still looked at?
func TestRefundsHandNoFirst(t *testing.T) {
	r, id := byHandRig(t)
	h, _ := readHand(r.dir)
	delete(h, "first:refund:"+id)
	writeJSONAtomic(filepath.Join(r.dir, "settle-hand.json"), h)
	r.n1.set(func() { r.n1.age = 1 << 24 })
	r.n2.set(func() { r.n2.age = 1 << 24 })
	if r.paid77(id) == 200 {
		t.Error("a transfer from half a year before the registration counts")
	}
}

// (1) the same request with limits up to MaxInt64: what is reserved, held,
// charged and given back. Logged, to compare before and after.
func TestRefundsHugeLimits(t *testing.T) {
	for _, model := range []string{"ring", "partner", "ds"} {
		for _, bal := range []int64{100, 30_000, 100_000_000, 1 << 50} {
			for _, daily := range []int64{-1, 5_000, 40_000, 2_000_000, 1 << 29} {
				ref := ""
				for _, lim := range []int64{1 << 30, 1<<30 + 1, 1 << 40, math.MaxInt64 - 70_000, math.MaxInt64 - 1, math.MaxInt64} {
					e := rrNew(t, bal, daily, 0)
					done := make(chan string, 1)
					go func() {
						c, m := e.ask(e.paid, "192.0.2.1:1", rrBody(model, "HOLD", 20_000, fmt.Sprintf(`,"max_tokens":%-20d`, lim)))
						if c == 200 {
							m = ""
						}
						done <- fmt.Sprint(c, m)
					}()
					got, end := "", ""
					select {
					case m := <-e.in:
						e.g.mu.Lock()
						got = fmt.Sprint(m, " reserved ", e.g.resv[e.id])
						if daily >= 0 && e.g.resv[e.id] > daily {
							t.Error("more than the day allows")
						}
						e.g.mu.Unlock()
						e.open()
						end = <-done
					case end = <-done:
					}
					got += fmt.Sprint(" ", end, " spent ", bal-e.b.Balance(e.id), " free used ", e.g.ipUsage.Today(freeKey(e.id)).Total())
					if len(e.g.resv) != 0 || len(e.b.holds) != 0 {
						t.Errorf("leak %v %v", e.g.resv, e.b.holds)
					}
					if ref == "" {
						ref = got
						b, _ := json.Marshal(got)
						t.Logf("CMP %s bal %d daily %d: %s", model, bal, daily, b)
					} else if got != ref {
						t.Errorf("%s bal %d daily %d limit %d: %s\n want as with 1<<30: %s", model, bal, daily, lim, got, ref)
					}
				}
			}
		}
	}
}

// Free tokens come free between admitFree and reserveMore: direct look at the sum.
func TestRefundsReserveSum(t *testing.T) {
	e := rrNew(t, 100, 40_000, 0)
	const other = 35_000
	e.g.mu.Lock()
	e.g.resv[e.id] = other // another request of the key is running
	e.g.mu.Unlock()
	if c, m := e.ask(e.paid, "192.0.2.1:1", rrBody("ring", "", 20_000, fmt.Sprintf(`,"max_tokens":%d`, int64(math.MaxInt64)))); c == 200 {
		t.Log("answered", m)
	}
	e.g.mu.Lock()
	defer e.g.mu.Unlock()
	if e.g.resv[e.id] != other {
		t.Error("the other request's reservation changed:", e.g.resv[e.id])
	}
}
