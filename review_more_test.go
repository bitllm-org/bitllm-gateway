package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReviewFallbackMoney(t *testing.T) {
	for _, c := range []struct {
		order, fail, served string
		daily, cost         int64
	}{
		{"lyber", "lyber", "ring", 1000, 0},  // partner down, free tokens at the pool's own model
		{"ring", "ring", "lyber", 1000, 700}, // 10*10+5*120: never free at a partner
		{"ring", "", "ring", 1000, 0},        // free
		{"ring", "", "ring", 6, 24},          // 9 of 15 past the free ones, of 10*1+5*6
		{"lyber", "lyber", "ring", 6, 24},
	} {
		f := zzPool(t, c.daily)
		f.gw.cfg.MinFreeOutput = 1
		f.gw.setSpec(&PoolSpec{Routes: map[string][]string{"ds": {"ring", "lyber"}}, Models: map[string]*ModelSpec{
			"ring":  {Free: true, Brand: "ring", Sell: Price{In: 1, Out: 6}},
			"lyber": {PassThrough: true, Brand: "lyber", Sell: Price{In: 10, Out: 120}}}})
		setBalance(f, 1_000_000)
		if c.fail != "" {
			f.up.failWith, f.up.failModel = 503, c.fail
		}
		resp, b := f.do("POST", chatURL, `{"model":"ds","messages":[],"provider":{"order":["`+c.order+`"]}}`, f.bearer())
		if resp.StatusCode != 200 || f.up.lastModel != c.served {
			t.Fatalf("%+v: %d %s %s", c, resp.StatusCode, f.up.lastModel, b)
		}
		if got := 1_000_000 - f.gw.billing.Balance(f.keyID); got != c.cost {
			t.Errorf("%+v: charged %d", c, got)
		}
		if len(f.gw.resv) != 0 || len(f.gw.billing.holds) != 0 {
			t.Errorf("%+v: leak %v %v", c, f.gw.resv, f.gw.billing.holds)
		}
	}
}

func TestReviewKeyFileSwaps(t *testing.T) {
	p := filepath.Join(t.TempDir(), "keys.json")
	k, tok, _ := CreateKey(p, "o", "")
	s, _ := OpenKeyStore(p)
	st, _ := os.Stat(p)
	raw, _ := os.ReadFile(p)
	look := func(want bool, what string) {
		s.mu.Lock()
		s.checked = time.Time{}
		s.mu.Unlock()
		if _, ok := s.Lookup(tok); ok != want {
			t.Errorf("%s: %v", what, ok)
		}
	}
	RevokeKey(p, k.ID, whyAbuse)
	look(false, "revoked")
	os.WriteFile(p, raw, 0o600)
	look(true, "written in place")
	RevokeKey(p, k.ID, whyAbuse)
	os.Chtimes(p, st.ModTime(), st.ModTime())
	look(false, "revoked, old time")
	os.WriteFile(p, []byte("{"), 0o600)
	look(false, "half-written")
	os.WriteFile(p, raw, 0o600)
	look(true, "finished")
	os.Remove(p)
	look(false, "gone")
	os.WriteFile(p, raw, 0o600)
	look(true, "back")
}
