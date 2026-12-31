package main

import (
	"io"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"
)

const smallChat = `{"model":"good","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`

// slowTwoKeys is slowBody with a second key in x-api-key.
func slowTwoKeys(f *fixture, path, body, second string) func() (int, string) {
	pr, pw := io.Pipe()
	req, _ := http.NewRequest("POST", f.srv.URL+path, pr)
	req.Header.Set("Authorization", "Bearer "+f.key)
	if second != "" {
		req.Header.Set("x-api-key", second)
	}
	req.Header.Set("Content-Type", "application/json")
	type ans struct {
		c int
		b string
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
	time.Sleep(200 * time.Millisecond)
	return func() (int, string) {
		go func() { io.WriteString(pw, body[len(body)-1:]); pw.Close() }()
		a := <-ch
		return a.c, a.b
	}
}

// Another key in the other header does not stand in for one that was ended.
func TestEndedTwoKeysSlowUpload(t *testing.T) {
	f, r, id := leakGateway(t, false, 1)
	_, other, err := CreateKey(r.b.KeysPath, "test:other", "")
	if err != nil {
		t.Fatal(err)
	}
	finish := slowTwoKeys(f, chatURL, smallChat, other)
	if err := RevokeKey(r.b.KeysPath, "k1", whyLeaked); err != nil {
		t.Fatal(err)
	}
	wait := r.cancelSoon(id)
	code, body := finish()
	f.idle()
	t.Logf("cancelled after %v: %d %.120s; balance %d", wait, code, body, r.balance())
	if code == 200 || r.balance() < 3_000_000 {
		t.Errorf("the leaked key spent %d micro-USD of the money put back", 3_000_001-r.balance())
	}
}

// Suspended while its body arrives.
func TestEndedSuspendedMeanwhile(t *testing.T) {
	f, r, _ := leakGateway(t, false, 2_000_000)
	finish := slowTwoKeys(f, chatURL, smallChat, "")
	if _, err := SuspendKey(r.b.KeysPath, "k1", time.Hour, "test", false); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1200 * time.Millisecond)
	code, body := finish()
	f.idle()
	if code == 200 {
		t.Errorf("a suspended key was served: %d %.80s, balance %d", code, body, r.balance())
	}
}

// The key file could not be read for a while; once it can, the key
// store looks again before it lets a key in.
func TestEndedUnreadableThenBack(t *testing.T) {
	f, r, id := leakGateway(t, false, 1)
	path := r.b.KeysPath
	f.do("GET", "/v1/models", "", f.bearer()) // the store knows the key
	if err := RevokeKey(path, "k1", whyLeaked); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(path); err == nil {
		t.Skip("root")
	}
	start := time.Now()
	for time.Since(start) < 11*time.Second {
		f.do("GET", "/v1/models", "", f.bearer())
		time.Sleep(100 * time.Millisecond)
	}
	if c := r.cancel(id, ""); c == 200 {
		t.Fatal("cancelled with an unreadable key file")
	}
	for i := 0; i < 20; i++ { // until the store has just looked
		s := f.gw.auth.(*KeyStore)
		f.do("GET", "/v1/models", "", f.bearer())
		s.mu.Lock()
		fresh := time.Since(s.checked) < 300*time.Millisecond
		s.mu.Unlock()
		if fresh {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	os.Chmod(path, 0o600)
	if c := r.cancel(id, ""); c != 200 {
		t.Fatal("not cancelled", c)
	}
	resp, body := f.do("POST", chatURL, smallChat, f.bearer())
	if resp.StatusCode == 200 || r.balance() < 3_000_000 {
		t.Errorf("the leaked key spent %d micro-USD: %d %.80s", 3_000_001-r.balance(), resp.StatusCode, body)
	}
}

// No key file at all: no cancel.
func TestEndedMissingKeyFile(t *testing.T) {
	f, r, id := leakGateway(t, false, 1)
	if err := RevokeKey(r.b.KeysPath, "k1", whyLeaked); err != nil {
		t.Fatal(err)
	}
	os.Rename(r.b.KeysPath, r.b.KeysPath+".x")
	c := r.cancel(id, "")
	resp, _ := f.do("POST", chatURL, smallChat, f.bearer())
	if c == 200 {
		t.Errorf("cancelled at once with the key file missing; then chat %d, balance %d", resp.StatusCode, r.balance())
	}
}

// Two keys at /billing/refund, slow.
func TestEndedTwoKeysSlowRefund(t *testing.T) {
	f, r, id := leakGateway(t, false, 0)
	_, other, _ := CreateKey(r.b.KeysPath, "test:other", "")
	finish := slowTwoKeys(f, "/billing/refund", `{"address":"`+otherAddr+`","chain":"ethereum"}`, other)
	RevokeKey(r.b.KeysPath, "k1", whyLeaked)
	r.cancelSoon(id)
	c, b := finish()
	t.Logf("%d %.100s", c, b)
	r.stays(t)
}

// A request already holding money when the key leaks takes no more than its hold.
func TestEndedHoldAcrossCancel(t *testing.T) {
	_, r, id := leakGateway(t, false, 500_000)
	h := r.b.Hold("k1", 400_000)
	RevokeKey(r.b.KeysPath, "k1", whyLeaked)
	aMinuteLater(t, r.b.KeysPath)
	if r.cancel(id, "") != 200 {
		t.Fatal("cancel")
	}
	r.b.Charge("k1", h)
	r.b.Release("k1", h)
	if r.balance() != 3_100_000 {
		t.Fatal(r.balance())
	}
	if _, err := r.b.requestRefund("k1", "ethereum", otherAddr, true); err != nil {
		t.Fatal("a person cannot refund the owner:", err)
	}
}

// Closed and abuse keys ask back, their cancel does not wait.
func TestEndedHonest(t *testing.T) {
	for _, why := range []string{"", whyClosed, whyAbuse} {
		f, r, id := leakGateway(t, false, 0)
		if why != "" {
			if err := RevokeKey(r.b.KeysPath, "k1", why); err != nil {
				t.Fatal(err)
			}
		}
		if c := r.cancel(id, ""); c != 200 {
			t.Errorf("%q: cancel delayed: %d", why, c)
		}
		if why == "" {
			if resp, b := f.do("POST", chatURL, smallChat, f.bearer()); resp.StatusCode != 200 {
				t.Error("active key", resp.StatusCode, b)
			}
		}
		time.Sleep(1100 * time.Millisecond)
		if resp, b := f.do("POST", "/billing/refund", `{"address":"`+otherAddr+`","chain":"ethereum"}`, f.bearer()); resp.StatusCode != 200 {
			t.Errorf("%q: %d %s", why, resp.StatusCode, b)
		}
	}
}

// Everything at once.
func TestEndedNoDeadlock(t *testing.T) {
	f, r, id := leakGateway(t, false, 2_000_000)
	done := make(chan bool)
	go func() {
		var wg sync.WaitGroup
		for w := 0; w < 6; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < 40; i++ {
					switch w {
					case 0:
						r.b.CancelRefund(id, "")
					case 1:
						r.b.RequestRefund("k1", "ethereum", otherAddr)
					case 2:
						SuspendKey(r.b.KeysPath, "k1", 0, "x", false)
					case 3:
						r.b.Release("k1", r.b.Hold("k1", 5))
					case 4:
						r.b.Flush()
						if i == 20 {
							RevokeKey(r.b.KeysPath, "k1", whyLeaked)
						}
					case 5:
						f.gw.auth.Lookup(f.key)
					}
				}
			}()
		}
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("stuck")
	}
}

// A refund refused under the lock leaves both assets, the holds and the refunds as they were, in memory and on disk.
func TestEndedRefusedRefundPutsBack(t *testing.T) {
	for _, c := range []struct{ usdc, eth, hold int64 }{
		{2_000_000, 5_000_000, 0}, {2_000_000, 5_000_000, 500_000}, {2_000_000, 5_000_000, 3_000_000},
		{2_000_000, 0, 0}, {0, 5_000_000, 0}, {-3_000, 5_000_000, 0},
	} {
		_, r, _ := leakGateway(t, false, c.usdc)
		b := r.b
		b.mu.Lock()
		if c.eth > 0 {
			b.st.ETH["k1"] = c.eth
		}
		b.holds["k1"] = c.hold
		n := len(b.st.Refunds)
		b.mu.Unlock()
		if err := RevokeKey(b.KeysPath, "k1", whyLeaked); err != nil {
			t.Fatal(err)
		}
		_, err := b.RequestRefund("k1", "ethereum", otherAddr)
		if err == nil || err.Error() != "this key was ended: a person sends its balance to the owner" {
			t.Errorf("%+v: %v", c, err)
		}
		b.mu.Lock()
		if b.st.Balances["k1"] != c.usdc || b.st.ETH["k1"] != c.eth || b.holds["k1"] != c.hold || len(b.st.Refunds) != n {
			t.Errorf("%+v: now %d %d %d, %d refunds", c, b.st.Balances["k1"], b.st.ETH["k1"], b.holds["k1"], len(b.st.Refunds))
		}
		b.saveLocked()
		b.mu.Unlock()
		r.open()
		if r.b.st.Balances["k1"] != c.usdc || r.b.st.ETH["k1"] != c.eth {
			t.Errorf("%+v: on disk %d %d", c, r.b.st.Balances["k1"], r.b.st.ETH["k1"])
		}
	}
}

// Refused at the second look, or served with two working keys: no slot, reservation or hold stays behind.
func TestEndedNothingLeftBehind(t *testing.T) {
	for _, how := range []string{"leaked", "suspended", "limits", "fine"} {
		f, r, _ := leakGateway(t, false, 2_000_000)
		_, other, _ := CreateKey(r.b.KeysPath, "test:other", "")
		for range 3 { // more than the two uploads a key may have
			finish := slowTwoKeys(f, chatURL, smallChat, other)
			switch how {
			case "leaked":
				RevokeKey(r.b.KeysPath, "k1", whyLeaked)
			case "suspended":
				SuspendKey(r.b.KeysPath, "k1", 3*time.Second, "x", false)
			case "limits":
				editKeys(r.b.KeysPath, func(kf *keyFile) error { kf.Keys[0].MaxConcurrent, kf.Keys[0].DailyTokens = 1, 5; return nil })
			}
			time.Sleep(1100 * time.Millisecond)
			code, body := finish()
			f.idle()
			if want := map[string]int{"leaked": 401, "suspended": 403, "limits": 200, "fine": 200}[how]; code != want {
				t.Errorf("%s: %d %.150s", how, code, body)
			}
			f.gw.mu.Lock()
			if len(f.gw.inflight) != 0 || len(f.gw.resv) != 0 {
				t.Errorf("%s: inflight %v, reserved %v", how, f.gw.inflight, f.gw.resv)
			}
			f.gw.mu.Unlock()
			r.b.mu.Lock()
			if len(r.b.holds) != 0 || len(f.gw.readSlots) != 0 || len(f.gw.slots) != 0 {
				t.Errorf("%s: holds %v, slots %d %d", how, r.b.holds, len(f.gw.readSlots), len(f.gw.slots))
			}
			r.b.mu.Unlock()
			if how == "leaked" {
				break // now the other key is let in at once
			}
			if how == "suspended" {
				time.Sleep(3 * time.Second)
			}
		}
	}
}
