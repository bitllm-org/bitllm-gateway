package main

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A paid request reserves its input and then its output limit, never more than
// is left, whatever limit it names, and gives all of it back.
func TestReserveAtMostWhatIsLeft(t *testing.T) {
	for _, limit := range []string{"9223372036854775807", "9223372036854775800", "4611686018427387904"} {
		for _, name := range []string{"max_tokens", "max_completion_tokens"} {
			f := newFixture(t, Config{DailyTokens: -1}, nil) // like the live pool: a bought key has no free tokens
			b, _ := newTestBilling(t, f.dir)
			f.gw.billing = b
			f.gw.free = &freePool{limit: 1_000_000, store: f.gw.ipUsage}
			f.gw.setSpec(&PoolSpec{Models: map[string]*ModelSpec{"good": {Free: true, Sell: Price{In: 1, Out: 100}}}})
			setBalance(f, 1_000_000)
			ask := func(tok, from, limit string) int {
				req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"good","messages":[],"`+name+`":`+limit+`}`))
				req.Header.Set("Authorization", "Bearer "+tok)
				req.RemoteAddr = from
				rec := httptest.NewRecorder()
				f.gw.Handler().ServeHTTP(rec, req)
				return rec.Code
			}
			if code := ask(f.key, "192.0.2.1:1", limit); code != 200 {
				t.Fatalf("%s %s: %d", name, limit, code)
			}
			if len(f.gw.resv) != 0 {
				t.Errorf("%s %s: still reserved: %v", name, limit, f.gw.resv)
			}
			if got := 1_000_000 - b.Balance(f.keyID); got != 510 { // 10 in, 5 out
				t.Errorf("%s %s: charged %d micro-USD, want 510", name, limit, got)
			}
			for id, c := range f.gw.ipUsage.Snapshot()[day(time.Now())] {
				if c.Input < 0 {
					t.Errorf("%s %s: %s counts %d free tokens", name, limit, id, c.Input)
				}
			}
			_, tok, _ := CreateKey(f.dir+"/keys.json", "wallet:x", "")
			editKeys(f.dir+"/keys.json", func(kf *keyFile) error { kf.Keys[1].DailyTokens = 100_000; return nil })
			f.gw.auth, _ = OpenKeyStore(f.dir + "/keys.json")
			if code := ask(tok, "198.51.100.7:1", "10"); code != 200 {
				t.Errorf("%s %s: a second key got %d", name, limit, code)
			}
		}
	}
}
