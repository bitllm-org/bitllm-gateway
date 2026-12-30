package main

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func init() { os.Setenv("BITLLM_GW_UPSTREAM", "http://127.0.0.1:1") } // never a node that runs here

// checkRig: P serves "m" (spot-checked), "tee/x" and "part" (trusted partner);
// OWN is the pool's hardware. The node's audit report can be changed.
type checkRig struct {
	*payRig
	peers []any
	down  bool
}

func newCheckRig(t *testing.T) *checkRig {
	r := &checkRig{payRig: newPayRig(t)}
	old := auditsWait
	auditsWait = 10 * time.Millisecond
	t.Cleanup(func() { auditsWait = old })
	r.owner = map[string]string{"P": ownrA, "Q": ownrB}
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.URL.Path == "/audits" {
			if r.down {
				http.Error(w, "busy", 503)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"enabled": true, "peers": append([]any{}, r.peers...)})
			return
		}
		out := []any{}
		for n, o := range r.owner {
			out = append(out, map[string]any{"owner": o, "nodes": []any{map[string]any{"node": n}}})
		}
		json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(node.Close)
	pay := `"pay_usd_per_m":{"fast":{"out":2},"economy":{"out":2}}`
	os.WriteFile(filepath.Join(r.dir, "pool.json"), []byte(`{"name":"t","holdback_days":14,"trusted_providers":["OWN"],"models":{
		"m":{`+pay+`},"tee/x":{"verify":"tee",`+pay+`},"part":{"verify":"trusted",`+pay+`}}}`), 0o600)
	r.args[len(r.args)-1] = node.URL
	return r
}

func (r *checkRig) serve(provider, model string, usd float64, ago int) {
	wl, _ := OpenWorkLog(filepath.Join(r.dir, "work.jsonl"))
	defer wl.Close()
	wl.Add(Work{TS: time.Now().UTC().AddDate(0, 0, -ago), Model: model, Provider: provider, Out: int64(usd * 500_000)})
}

func failReport(peer, model string, until time.Time) any {
	bad := map[string]any{"time": until.Add(-24 * time.Hour), "auditor": "AUD", "bad": true, "stats": map[string]any{"tokens": 90, "top1": 0.5}}
	return map[string]any{"peer": peer, "model": model, "state": "fail", "until": until, "checks": []any{bad, bad, bad}}
}

func (r *checkRig) book() *forfeitBook {
	fb, err := readForfeits(r.dir)
	if err != nil {
		r.t.Fatal(err)
	}
	return fb
}

// A failure on one model takes the attested and the partner's work too, and is
// on record.
func TestFailedCheckForfeitsAll(t *testing.T) {
	r := newCheckRig(t)
	r.serve("P", "m", 3, 20)
	r.serve("P", "m", 1, 2) // in the holdback
	r.serve("P", "tee/x", 5, 3)
	r.serve("P", "part", 2, 3)
	r.serve("Q", "tee/x", 4, 3)
	r.peers = []any{failReport("P", "m", time.Now())}
	r.settle("-refunds")
	r.settle("-refunds")
	r.peers = []any{map[string]any{"peer": "P", "model": "m", "state": "pass"}}
	r.chain(1, "0x1")
	if err := r.run(0); err != nil {
		t.Fatal(err)
	}
	if m, sum := r.paid(); r.sent() != 1 || m[ownrB] != 4 || sum != 4 {
		t.Fatal(r.sent(), m)
	}
	fb := r.book()
	if len(fb.Failures) != 1 || len(fb.Forfeited) != 1 {
		t.Fatalf("%+v", fb)
	}
	f := fb.Forfeited[0]
	if f.USD != 11 || len(f.Lines) != 3 || f.Owner != ownrA || len(f.Failures) != 1 || f.Failures[0].Model != "m" || len(f.Failures[0].Checks) != 3 {
		t.Fatalf("%+v", f)
	}
	if n := strings.Count(strings.Join(r.alertLines(), "\n"), "forfeits $11.0000"); n != 1 {
		t.Fatal(r.alertLines())
	}
	r.serve("P", "tee/x", 6, 0)
	r.chain(2, "0x1")
	r.run(7)
	r.run(14)
	r.settle("-refunds")
	if m, _ := r.paid(); m[ownrA] != 6 || len(r.book().Forfeited) != 1 || len(r.alertLines()) != 1 {
		t.Fatal(m, r.book(), r.alertLines())
	}
	r.serve("P", "tee/x", 7, -8)
	r.peers = []any{failReport("P", "m", time.Now().Add(time.Hour))}
	r.run(21)
	if m, _ := r.paid(); m[ownrA] != 6 || len(r.book().Forfeited) != 2 {
		t.Fatal(m, r.book())
	}
}

func TestOnlyScoredFailuresCount(t *testing.T) {
	note := map[string]any{"time": time.Now(), "auditor": "AUD", "bad": false, "note": "canary: timeout"}
	for _, st := range []string{"suspect", "unchecked", "fail"} {
		r := newCheckRig(t)
		r.serve("P", "tee/x", 5, 3)
		r.serve("P", "m", 3, 20)
		r.peers = []any{map[string]any{"peer": "P", "model": "m", "state": st, "checks": []any{note, note, note, note}}}
		r.settle("-refunds")
		r.chain(1, "0x1")
		r.run(0)
		if m, _ := r.paid(); m[ownrA] != 5 || len(r.book().Forfeited)+len(r.book().Failures) != 0 {
			t.Fatal(st, m, r.book())
		}
	}
}

func TestOwnHardwareIsNotForfeited(t *testing.T) {
	r := newCheckRig(t)
	r.owner["OWN"] = ownrA
	r.serve("OWN", "tee/x", 5, 3)
	r.serve("OWN", "m", 3, 3)
	r.peers = []any{failReport("OWN", "m", time.Now())}
	r.chain(1, "0x1")
	r.run(0)
	if m, _ := r.paid(); m[ownrA] != 8 || len(r.book().Forfeited) != 0 {
		t.Fatal(m, r.book())
	}
}

// Not knowing who failed pays nobody, and says so once a day.
func TestNoAuditStatesNoPayouts(t *testing.T) {
	r := newCheckRig(t)
	r.serve("P", "tee/x", 5, 3)
	r.down = true
	for range 2 {
		if r.run(0) == nil {
			t.Fatal("no error")
		}
	}
	if r.hand("-hand", ownrA) == nil {
		t.Fatal("registered by hand")
	}
	if r.sent() != 0 || strings.Count(strings.Join(r.alertLines(), "\n"), "payouts wait") != 1 {
		t.Fatal(r.sent(), r.alertLines())
	}
	r.down = false
	r.chain(1, "0x1")
	r.run(0)
	if m, _ := r.paid(); m[ownrA] != 5 {
		t.Fatal(m)
	}
}

// Killed between the record and the ledger: the next run does it over.
func TestForfeitCutShort(t *testing.T) {
	r := newCheckRig(t)
	r.serve("P", "tee/x", 5, 3)
	r.peers = []any{failReport("P", "m", time.Now())}
	r.run(0)
	id := r.book().Forfeited[0].ID
	os.Remove(filepath.Join(r.dir, "payouts-ledger.json"))
	if err := r.hand("-restore", id); err == nil {
		t.Fatal("restored though it is not in force")
	}
	r.serve("P", "tee/x", 1, 0)
	r.run(7)
	fb := r.book()
	if m, _ := r.paid(); len(m) != 0 || len(fb.Forfeited) != 1 || fb.Forfeited[0].USD != 6 {
		t.Fatalf("%v %+v", m, fb.Forfeited)
	}
}

// A payout of the provider with no known end: nothing is taken before it is
// settled, and the failure is not forgotten.
func TestForfeitWaitsForAnOpenPayout(t *testing.T) {
	r := newCheckRig(t)
	r.serve("P", "tee/x", 5, 3)
	r.run(0) // sent, not confirmed
	r.serve("P", "tee/x", 2, 0)
	r.peers = []any{failReport("P", "m", time.Now())}
	r.run(7)
	if len(r.book().Forfeited) != 0 {
		t.Fatalf("%+v", r.book())
	}
	r.peers = nil
	r.settle("-refunds")
	r.chain(1, "0x1")
	r.run(14)
	if m, _ := r.paid(); m[ownrA] != 5 || len(r.book().Forfeited) != 1 || r.book().Forfeited[0].USD != 2 {
		t.Fatalf("%v %+v", m, r.book())
	}
}

// The failure was a mistake: a person pays exactly what was taken, once.
func TestForfeitRestored(t *testing.T) {
	r := newCheckRig(t)
	r.serve("P", "tee/x", 5, 3)
	charged := int64(20_000_000)
	wl, _ := OpenWorkLog(filepath.Join(r.dir, "work.jsonl"))
	wl.Add(Work{TS: time.Now().UTC().AddDate(0, 0, -3), Model: "tee/x", Provider: "P", Out: 1_000_000, Price: &Price{Out: 20}, Charged: &charged, ETHGwei: 5_000_000, ETHMicros: 10_000_000})
	wl.Close()
	r.peers = []any{failReport("P", "m", time.Now())}
	r.run(0)
	f := r.book().Forfeited[0]
	if f.USD != 15 || math.Abs(f.ETH-0.005) > 1e-12 {
		t.Fatalf("%+v", f)
	}
	if r.hand("-restore", "x") == nil {
		t.Fatal("restored something unknown")
	}
	if err := r.hand("-restore", f.ID); err != nil {
		t.Fatal(err)
	}
	if r.hand("-restore", f.ID) == nil {
		t.Fatal("restored twice")
	}
	r.peers = nil
	r.serve("P", "tee/x", 3, 0) // later work is paid meanwhile
	r.chain(1, "0x1")
	r.run(7)
	r.pays(70, ownrA, 15_000_000, false)
	r.pays(71, ownrA, 5_000_000, true)
	id := restoredPrefix + f.ID
	if err := r.hand("-paid", id, "-tx", failTx(70)); err != nil {
		t.Fatal(err)
	}
	if err := r.hand("-paid", id+":eth", "-tx", failTx(71)); err != nil {
		t.Fatal(err)
	}
	if r.hand("-restore", f.ID) == nil {
		t.Fatal("restored after it was paid")
	}
	r.run(14)
	l, _ := loadLedger(filepath.Join(r.dir, "payouts-ledger.json"))
	eth := 0.0
	for _, run := range l.Runs {
		eth += run.PayToETH[ownrA]
	}
	if m, _ := r.paid(); m[ownrA] != 18 || r.sent() != 1 || math.Abs(eth-0.005) > 1e-12 {
		t.Fatal(m, r.sent(), eth)
	}
}

// A failure after the statement's end is kept for the statement that covers it.
func TestLateFailureWaitsForWork(t *testing.T) {
	r := newCheckRig(t)
	r.serve("P", "tee/x", 6, -1) // after this statement's end
	r.peers = []any{failReport("P", "m", time.Now())}
	r.run(0)
	r.run(0)
	r.peers = nil
	r.run(7)
	fb := r.book()
	if r.sent() != 0 || len(fb.Forfeited) != 1 || fb.Forfeited[0].USD != 6 {
		t.Fatalf("%d %+v", r.sent(), fb)
	}
	r.serve("P", "tee/x", 2, -8) // nothing is left of it later
	r.chain(1, "0x1")
	r.run(14)
	if m, _ := r.paid(); m[ownrA] != 2 {
		t.Fatal(m)
	}
}

// A record whose run never reached the ledger stays void, whoever settles the work.
func TestVoidForfeitStaysVoid(t *testing.T) {
	r := newCheckRig(t)
	r.serve("P", "tee/x", 5, 3)
	r.peers = []any{failReport("P", "m", time.Now())}
	r.run(0)
	id := r.book().Forfeited[0].ID
	path := filepath.Join(r.dir, "payouts-ledger.json")
	l, _ := loadLedger(path)
	l.Runs = []LedgerRun{{At: time.Now(), PayTo: map[string]float64{ownrA: 5}}} // another run settled it
	writeJSONAtomic(path, l)
	r.settle("-refunds")
	if len(r.alertLines()) != 1 || r.hand("-restore", id) == nil { // one: the run that was undone here
		t.Fatal("in force again", r.alertLines())
	}
}

func TestEmptyAuditReportPaysNobody(t *testing.T) {
	for _, body := range []string{`{}`, `null`, `{"error":"starting"}`, `{"enabled":false,"peers":[]}`, `{"enabled":true}`} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(body)) }))
		if _, err := fetchAudits(s.URL, 0); err == nil {
			t.Error(body)
		}
		s.Close()
	}
}

func TestToldWhenFailuresCannotBeKept(t *testing.T) {
	r := newCheckRig(t)
	r.down = true
	r.settle("-refunds")
	r.settle("-refunds")
	if r.alertLines()[0] != "" {
		t.Fatal(r.alertLines())
	}
	fb := r.book()
	fb.Looked = fb.Looked.Add(-7 * time.Hour)
	writeJSONAtomic(forfeitsPath(r.dir), fb)
	r.settle("-refunds")
	r.settle("-refunds")
	if len(r.alertLines()) != 1 {
		t.Fatal(r.alertLines())
	}
	os.WriteFile(forfeitsPath(r.dir), []byte("{"), 0o600)
	r.serve("P", "tee/x", 5, 3)
	if r.run(0) == nil || r.sent() != 0 || len(r.alertLines()) != 2 {
		t.Fatal(r.sent(), r.alertLines())
	}
}

// Failures of the pool's own hardware are not kept.
func TestOwnFailureIsNotKept(t *testing.T) {
	r := newCheckRig(t)
	r.peers = []any{failReport("OWN", "m", time.Now())}
	r.settle("-refunds")
	if len(r.book().Failures) != 0 {
		t.Fatal(r.book())
	}
}

// Not knowing the spec, or not looking for longer than a failure is reported, is told too.
func TestToldOfGaps(t *testing.T) {
	for _, bad := range []bool{false, true} {
		r := newCheckRig(t)
		writeJSONAtomic(forfeitsPath(r.dir), &forfeitBook{Looked: time.Now().Add(map[bool]time.Duration{false: -25, true: -7}[bad] * time.Hour)})
		if bad {
			os.Remove(filepath.Join(r.dir, "pool.json"))
		}
		r.settle("-refunds")
		r.settle("-refunds")
		if a := r.alertLines(); len(a) != 1 || a[0] == "" {
			t.Fatal(bad, a)
		}
	}
}
