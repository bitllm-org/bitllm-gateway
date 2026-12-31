package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const refundBody = `{"address":"0x1234567890abcdef1234567890abcdef12345678","chain":"base"}`

// endedFixture: a key with $7 prepaid, ended for why ("" = none on file).
func endedFixture(t *testing.T, why string) (*fixture, *Billing) {
	f := newFixture(t, Config{}, nil)
	b, _ := newTestBilling(t, f.dir)
	f.gw.billing = b
	path := filepath.Join(f.dir, "keys.json")
	b.KeysPath = path
	b.mu.Lock()
	b.st.Balances[f.keyID] = 7_000_000
	b.mu.Unlock()
	f.end(why)
	return f, b
}

func (f *fixture) end(why string) {
	f.t.Helper()
	err := editKeys(filepath.Join(f.dir, "keys.json"), func(kf *keyFile) error {
		kf.Keys[0].Revoked, kf.Keys[0].RevokedWhy = time.Now().UTC(), why
		return nil
	})
	if err != nil {
		f.t.Fatal(err)
	}
	f.gw.auth.(*KeyStore).mu.Lock()
	f.gw.auth.(*KeyStore).reload(true)
	f.gw.auth.(*KeyStore).mu.Unlock()
}

func TestEndedKeyGetsItsMoneyBackOnce(t *testing.T) {
	for _, why := range []string{whyAbuse, whyClosed} {
		f, b := endedFixture(t, why)
		// Everything but its balance is refused as before.
		for _, c := range [][3]string{{"POST", chatURL, oaBody}, {"POST", msgURL, anBody}, {"GET", "/v1/models", ""},
			{"POST", "/billing/invoice", `{"usd":5,"chain":"base"}`}, {"POST", "/billing", ""}, {"GET", "/billing/refund", ""}, {"GET", "/billing/invoice", ""}} {
			if resp, body := f.do(c[0], c[1], c[2], f.bearer()); resp.StatusCode != 401 {
				t.Errorf("%s: %s %s: %d %s", why, c[0], c[1], resp.StatusCode, body)
			}
		}
		if f.up.hits.Load() != 0 || len(b.st.Invoices) != 0 {
			t.Fatalf("%s: an ended key reached the model or made an invoice", why)
		}
		resp, body := f.do("GET", "/billing", "", f.bearer())
		if resp.StatusCode != 200 || !strings.Contains(body, `"balance_usd":7`) || !strings.Contains(body, `"ended":true`) {
			t.Fatalf("%s: billing %d %s", why, resp.StatusCode, body)
		}
		if resp, body = f.do("POST", "/billing/refund", refundBody, f.bearer()); resp.StatusCode != 200 {
			t.Fatalf("%s: refund %d %s", why, resp.StatusCode, body)
		}
		if _, body = f.do("GET", "/billing", "", f.bearer()); !strings.Contains(body, `"status":"waiting to be sent`) || !strings.Contains(body, b.st.Refunds[0].ID) {
			t.Fatalf("%s: the refund cannot be followed: %s", why, body)
		}
		if resp, body = f.do("POST", "/billing/refund", refundBody, f.xkey()); resp.StatusCode != 400 || !strings.Contains(body, "nothing to refund") {
			t.Fatalf("%s: second refund %d %s", why, resp.StatusCode, body)
		}
		if len(b.st.Refunds) != 1 || b.st.Refunds[0].Units+b.st.Refunds[0].Fee != 7_000_000 || b.Balance(f.keyID) != 0 {
			t.Fatalf("%s: refunds %+v, balance %d", why, b.st.Refunds, b.Balance(f.keyID))
		}
	}
}

func TestEndedKeyConcurrentRefunds(t *testing.T) {
	f, b := endedFixture(t, whyAbuse)
	var ok atomic.Int32
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest("POST", f.srv.URL+"/billing/refund", strings.NewReader(refundBody))
			req.Header.Set("Authorization", "Bearer "+f.key)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Error(err)
				return
			}
			resp.Body.Close()
			if resp.StatusCode == 200 {
				ok.Add(1)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 1 || len(b.st.Refunds) != 1 || b.Balance(f.keyID) != 0 {
		t.Fatalf("%d accepted, %d refunds, balance %d", ok.Load(), len(b.st.Refunds), b.Balance(f.keyID))
	}
}

func TestLeakedKeyCannotTakeTheMoney(t *testing.T) {
	for _, why := range []string{whyLeaked, "", "something new"} {
		f, b := endedFixture(t, why)
		if resp, body := f.do("POST", "/billing/refund", refundBody, f.bearer()); resp.StatusCode != 403 || strings.Contains(body, f.key) {
			t.Errorf("%q: refund %d %s", why, resp.StatusCode, body)
		}
		if resp, body := f.do("GET", "/billing", "", f.bearer()); resp.StatusCode != 403 || strings.Contains(body, "balance_usd") {
			t.Errorf("%q: billing %d %s", why, resp.StatusCode, body)
		}
		if resp, body := f.do("POST", chatURL, oaBody, f.bearer()); resp.StatusCode != 401 || !strings.Contains(body, "sign a message") {
			t.Errorf("%q: model %d %s", why, resp.StatusCode, body)
		}
		if len(b.st.Refunds) != 0 || b.Balance(f.keyID) != 7_000_000 {
			t.Errorf("%q: money moved", why)
		}
	}
}

// A payment sent before the key ended but credited after it is refundable,
// also when the first refund is already out.
func TestPaymentCreditedAfterTheEnd(t *testing.T) {
	f, b := endedFixture(t, "")
	inv, err := b.NewInvoice(f.keyID, "base", 10, "")
	if err != nil {
		t.Fatal(err)
	}
	f.end(whyAbuse)
	if resp, body := f.do("POST", "/billing/refund", refundBody, f.bearer()); resp.StatusCode != 200 {
		t.Fatalf("first: %d %s", resp.StatusCode, body)
	}
	b.mu.Lock()
	b.creditLocked("base", "", "0xlate", "0xfrom", inv.Units, b.now())
	b.mu.Unlock()
	if resp, body := f.do("POST", "/billing/refund", refundBody, f.bearer()); resp.StatusCode != 200 {
		t.Fatalf("after the late payment: %d %s", resp.StatusCode, body)
	}
	want := inv.Units - b.st.Invoices[0].Fee
	if rf := b.st.Refunds; len(rf) != 2 || rf[1].Units+rf[1].Fee != want {
		t.Fatalf("refunds %+v, want the second worth %d", rf, want)
	}
}

// A request still running when the key ends keeps its hold: only the rest goes.
func TestEndedKeyInFlightHoldStays(t *testing.T) {
	f, b := endedFixture(t, whyAbuse)
	held := b.Hold(f.keyID, 2_000_000)
	if resp, body := f.do("POST", "/billing/refund", refundBody, f.bearer()); resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	b.Charge(f.keyID, 500_000)
	b.Release(f.keyID, held)
	if got := b.Balance(f.keyID); got != 1_500_000 {
		t.Fatalf("left %d", got)
	}
	if resp, _ := f.do("POST", "/billing/refund", refundBody, f.bearer()); resp.StatusCode != 200 {
		t.Fatal("the rest was not refundable")
	}
	var sum int64
	for _, rf := range b.st.Refunds {
		sum += rf.Units + rf.Fee
	}
	if sum != 6_500_000 || b.Balance(f.keyID) != 0 {
		t.Fatalf("refunded %d, balance %d", sum, b.Balance(f.keyID))
	}
}

func TestRevokeWhy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	k, _, _ := CreateKey(path, "anon", "")
	get := func() *Key { kf, _ := readKeyFile(path); return kf.Keys[0] }
	for _, why := range []string{"", "abused"} {
		if RevokeKey(path, k.ID, why) == nil || !get().Active() {
			t.Fatalf("revoked for %q", why)
		}
	}
	// The automatic path: the holder may ask for the balance.
	if _, err := SuspendKey(path, k.ID, 0, "fraud", true); err != nil || !get().SelfRefund() {
		t.Fatalf("%v %+v", err, get())
	}
	// Then the owner says it leaked: corrected, and no abuse report undoes that.
	when := get().Revoked
	if err := RevokeKey(path, k.ID, whyLeaked); err != nil || get().SelfRefund() || !get().Revoked.Equal(when) {
		t.Fatalf("%v %+v", err, get())
	}
	SuspendKey(path, k.ID, 0, "fraud", true)
	if RevokeKey(path, k.ID, whyAbuse) == nil {
		t.Fatal("leaked was changed back")
	}
	if get().SelfRefund() {
		t.Fatal("an abuse report opened a leaked key's balance")
	}
}

// A thief who asked for a refund before the key was ended does not get it.
func TestLeakedKeyPendingRefundIsHeld(t *testing.T) {
	c, sent := settleFixture(t)
	path := filepath.Join(c.data, "keys.json")
	k, _, _ := CreateKey(path, "anon", "")
	b, _ := newTestBilling(t, c.data)
	b.KeysPath = path
	b.mu.Lock()
	b.st.Balances[k.ID] = 3_000_000
	b.mu.Unlock()
	if _, err := b.RequestRefund(k.ID, "base", "0x"+strings.Repeat("ee", 20)); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	b.st.Balances[k.ID] = 4_000_000 // paid in since
	b.mu.Unlock()
	if err := RevokeKey(path, k.ID, whyLeaked); err != nil {
		t.Fatal(err)
	}
	aMinuteLater(t, path)
	h := b.AdminHandler("tok", func(id string) bool { return id == k.ID })
	admin := httptest.NewServer(h)
	defer admin.Close()
	c.admin, c.adminToken = admin.URL, "tok"
	if err := settleRefunds(c); err != nil || len(*sent) != 0 {
		t.Fatalf("sent %v (%v)", *sent, err)
	}
	// What a person refunds, to an address they checked, goes out.
	owner := "0x" + strings.Repeat("aa", 20)
	var made []Refund
	if err := c.adminDo("POST", "/admin/refunds", map[string]string{"key": k.ID, "chain": "base", "address": owner}, &made); err != nil || len(made) != 1 {
		t.Fatalf("by a person: %v %+v", err, made)
	}
	if err := settleRefunds(c); err != nil || len(*sent) != 1 {
		t.Fatalf("sent %v (%v)", *sent, err)
	}
	var open []Refund
	req := httptest.NewRequest("GET", "/admin/refunds", nil)
	req.Header.Set("X-Admin-Token", "tok")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	json.Unmarshal(rr.Body.Bytes(), &open)
	if len(open) != 1 || !open[0].Held || open[0].Address == owner {
		t.Fatalf("still open: %+v", open)
	}
	// Cancelled, it is back on the balance in full, once.
	for i, want := range []bool{true, false} {
		if err := c.adminDo("POST", "/admin/refunds/cancel", map[string]string{"id": open[0].ID}, nil); (err == nil) != want {
			t.Fatalf("cancel %d: %v", i, err)
		}
	}
	if got := b.Balance(k.ID); got != 3_000_000 {
		t.Fatalf("balance %d after the cancel", got)
	}
	if err := b.CancelRefund(made[0].ID, ""); err == nil {
		t.Fatal("cancelled a refund that was sent")
	}
	if !refundHolds(filepath.Join(c.data, "gone.json"))(k.ID) {
		t.Fatal("a missing key file releases refunds")
	}
}

// Reported leaked, or cancelled, while settle is busy with an earlier refund:
// not sent. One that may have gone out is shown as such and cannot be cancelled.
func TestRefundChangedDuringSettle(t *testing.T) {
	c, _ := settleFixture(t)
	path := filepath.Join(c.data, "keys.json")
	b, _ := newTestBilling(t, c.data)
	b.KeysPath = path
	var ids []string
	for range 4 {
		k, _, _ := CreateKey(path, "anon", "")
		b.mu.Lock()
		b.st.Balances[k.ID] = 3_000_000
		b.mu.Unlock()
		if _, err := b.RequestRefund(k.ID, "base", "0x"+strings.Repeat("ee", 20)); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, k.ID)
	}
	admin := httptest.NewServer(b.AdminHandler("tok", func(string) bool { return true }))
	defer admin.Close()
	c.admin, c.adminToken = admin.URL, "tok"
	n := 0
	c.sendFn = func(ChainCfg, string, int64, bool) (string, bool, error) {
		if n++; n > 1 {
			t.Error("sent a refund that was held, cancelled or paid meanwhile")
		}
		if err := RevokeKey(path, ids[1], whyLeaked); err != nil {
			t.Error(err)
		}
		if err := b.CancelRefund(b.st.Refunds[2].ID, ""); err != nil {
			t.Error(err)
		}
		bothConfirm(b, "0x"+strings.Repeat("ee", 20))
		if _, err := b.RefundByHand(b.st.Refunds[2].ID); err != nil {
			t.Error(err)
		}
		if err := b.MarkRefundPaid(b.st.Refunds[2].ID, failTx(5)); err != nil {
			t.Error(err)
		}
		return "0x1", true, http.ErrHandlerTimeout // out, result unknown
	}
	if err := settleRefunds(c); err != nil || n != 1 {
		t.Fatalf("%d sent, %v", n, err)
	}
	RevokeKey(path, ids[0], whyLeaked)
	var open []Refund
	if err := c.adminDo("GET", "/admin/refunds", nil, &open); err != nil || len(open) != 2 {
		t.Fatalf("%v %+v", err, open)
	}
	if open[0].Held || open[0].Sending != "broadcast 0x1" || !open[1].Held {
		t.Fatalf("%+v", open)
	}
	if b.CancelRefund(open[0].ID, "") == nil {
		t.Fatal("cancelled a transfer that may land")
	}
}

// A journal line cut short does not swallow the one after it.
func TestJournalAfterACutLine(t *testing.T) {
	dir := t.TempDir()
	appendJournal(dir, journalEntry{Kind: "refund", ID: "a", Stage: "sent"})
	f, _ := os.OpenFile(journalPath(dir), os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString(`{"kind":"refund","id":"b","sta`)
	f.Close()
	if err := appendJournal(dir, journalEntry{Kind: "refund", ID: "c", Stage: "intent"}); err != nil {
		t.Fatal(err)
	}
	j, err := readJournal(dir)
	if err != nil || len(j) != 2 || j["refund:c"].Stage != "intent" {
		t.Fatalf("%v %+v", err, j)
	}
}
