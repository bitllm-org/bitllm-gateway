package main

import (
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"testing"
	"time"
)

// leakGateway: the public gateway and settle's rig on one billing.json. Key k1 had
// $3, asked for a refund to failTo, its transfer failed on chain and a person had
// it sent again (retried). left micro-USD stay on the balance.
func leakGateway(t *testing.T, retried bool, left int64) (*fixture, *failRig, string) {
	r := newFailRig(t)
	f := newFixture(t, Config{DailyTokens: 1}, nil)
	path := filepath.Join(f.dir, "keys.json")
	if err := editKeys(path, func(kf *keyFile) error { kf.Keys[0].ID = "k1"; return nil }); err != nil {
		t.Fatal(err)
	}
	f.keyID = "k1"
	r.b.KeysPath, r.b.PriceIn, r.b.PriceOut = path, 1000, 1000
	f.gw.billing = r.b
	id := r.refund().ID
	if retried {
		r.chain(1, "0x0")
		r.settle("-refunds")
		if c, m := r.post("/admin/refunds/retry", map[string]string{"id": id, "tx": failTx(1)}); c != 200 {
			t.Fatal(m)
		}
	}
	r.b.mu.Lock()
	r.b.st.Balances["k1"] = left
	r.b.mu.Unlock()
	return f, r, id
}

// slowBody sends all of body but its last byte, and the rest when told to.
func slowBody(f *fixture, path, body string) (finish func() (int, string)) {
	pr, pw := io.Pipe()
	req, _ := http.NewRequest("POST", f.srv.URL+path, pr)
	req.Header.Set("Authorization", "Bearer "+f.key)
	req.Header.Set("Content-Type", "application/json")
	type ans struct {
		code int
		body string
	}
	ch := make(chan ans, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			ch <- ans{0, err.Error()}
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		ch <- ans{resp.StatusCode, string(b)}
	}()
	io.WriteString(pw, body[:len(body)-1])
	time.Sleep(200 * time.Millisecond) // let in
	return func() (int, string) {
		go func() { io.WriteString(pw, body[len(body)-1:]); pw.Close() }()
		a := <-ch
		return a.code, a.body
	}
}

func (r *failRig) cancelSoon(id string) time.Duration {
	r.t.Helper()
	start := time.Now()
	for time.Since(start) < 14*time.Second {
		if r.cancel(id, "") == 200 {
			return time.Since(start)
		}
		time.Sleep(50 * time.Millisecond)
	}
	r.t.Fatal("never cancelled")
	return 0
}

const otherAddr = "0x6666666666666666666666666666666666666666"

// A request whose upload began before its key was reported leaked does not spend
// what a cancel puts back.
func TestLeakedSlowUploadSpendsReturnedBalance(t *testing.T) {
	for _, retried := range []bool{false} {
		t.Run(fmt.Sprintf("retried=%v", retried), func(t *testing.T) {
			f, r, id := leakGateway(t, retried, 1)
			finish := slowBody(f, chatURL, `{"model":"good","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`)
			if err := RevokeKey(r.b.KeysPath, "k1", whyLeaked); err != nil {
				t.Fatal(err)
			}
			wait := r.cancelSoon(id)
			code, body := finish()
			f.idle()
			t.Logf("cancelled after %v; the old request: %d %.100s; balance %d of 3000001", wait, code, body, r.balance())
			if r.balance() < 3_000_000 {
				t.Errorf("the leaked key spent %d micro-USD of the money put back", 3_000_001-r.balance())
			}
		})
	}
}

// Nor does a POST /billing/refund that began before it.
func TestLeakedSlowRefundRequestTakesReturnedBalance(t *testing.T) {
	for _, retried := range []bool{false} {
		t.Run(fmt.Sprintf("retried=%v", retried), func(t *testing.T) {
			f, r, id := leakGateway(t, retried, 0)
			finish := slowBody(f, "/billing/refund", `{"address":"`+otherAddr+`","chain":"ethereum"}`)
			if err := RevokeKey(r.b.KeysPath, "k1", whyLeaked); err != nil {
				t.Fatal(err)
			}
			r.cancelSoon(id)
			code, body := finish()
			t.Logf("%d %.120s", code, body)
			r.stays(t)
		})
	}
}

func (r *failRig) stays(t *testing.T) {
	t.Helper()
	before := r.sent()
	r.settle("-refunds")
	rf := r.refund()
	if rf.ID != "" || r.balance() < 3_000_000 {
		t.Errorf("the leaked key moved the returned balance: refund to %s, balance %d, settle sent %d while leaked", rf.Address, r.balance(), r.sent()-before)
	}
}

// Ended as closed, then corrected to leaked: the balance is out of reach at once.
func TestLeakedClosedThenLeakedHasNoWait(t *testing.T) {
	f, r, id := leakGateway(t, false, 0)
	if err := editKeys(r.b.KeysPath, func(kf *keyFile) error {
		kf.Keys[0].Revoked, kf.Keys[0].RevokedWhy = time.Now().UTC().Add(-time.Hour), whyClosed
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond)
	if resp, body := f.do("GET", "/billing", "", f.bearer()); resp.StatusCode != 200 { // the key file is looked at now
		t.Fatal(body)
	}
	if err := RevokeKey(r.b.KeysPath, "k1", whyLeaked); err != nil {
		t.Fatal(err)
	}
	if c := r.cancel(id, ""); c != 200 {
		t.Fatal("not cancelled at once", c)
	}
	resp, body := f.do("POST", "/billing/refund", `{"address":"`+otherAddr+`","chain":"ethereum"}`, f.bearer())
	t.Logf("%d %.120s", resp.StatusCode, body)
	r.stays(t)
}

// aMinuteLater: the keys in the file were ended a minute earlier.
func aMinuteLater(t *testing.T, path string) {
	t.Helper()
	if err := editKeys(path, func(kf *keyFile) error {
		for _, k := range kf.Keys {
			if !k.Active() {
				k.Revoked = k.Revoked.Add(-time.Minute)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// Reported a moment ago: not yet. An unreadable key file: not at all.
func TestLeakedCancelWaitsAMoment(t *testing.T) {
	_, r, id := leakGateway(t, false, 0)
	if err := RevokeKey(r.b.KeysPath, "k1", whyLeaked); err != nil {
		t.Fatal(err)
	}
	if r.cancel(id, "") == 200 || r.balance() != 0 {
		t.Fatal("cancelled at once")
	}
	aMinuteLater(t, r.b.KeysPath)
	path := r.b.KeysPath
	r.b.KeysPath = t.TempDir() // a folder cannot be read as a file
	if r.cancel(id, "") == 200 {
		t.Fatal("cancelled without a look at the keys")
	}
	r.b.KeysPath = path
	if r.cancel(id, "") != 200 || r.balance() != 3_000_000 {
		t.Fatal("not cancelled", r.balance())
	}
}
