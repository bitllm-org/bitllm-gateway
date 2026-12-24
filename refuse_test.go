package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// refusal is a pool with a host of its own ("ds") and two sellers of "glm", one
// of whom alone sells "solo", and a paying key that has used them all.
type refusal struct {
	*hostNet
	t    *testing.T
	keys map[string]ed25519.PrivateKey // by who
	at   time.Time
}

func newRefusal(t *testing.T) *refusal {
	r := &refusal{t: t, keys: map[string]ed25519.PrivateKey{}, at: time.Now()}
	for _, who := range []string{"RING", "A", "B"} {
		_, r.keys[who], _ = ed25519.GenerateKey(nil)
	}
	sp := withOffers(&PoolSpec{Trusted: []string{r.id("RING")}, Models: map[string]*ModelSpec{
		"ds": {Free: true, NetModel: "ds", Peer: r.id("RING"), Brand: "ring", Sell: Price{In: 1, Out: 1}}}},
		[]*Offer{weighed("glm", r.id("A"), "h", 1), weighed("glm", r.id("B"), "h", 2), weighed("solo", r.id("A"), "s", 1)})
	r.hostNet = newHostNet(t, `{"models":[]}`, sp)
	r.set(r.id("RING"), 200, "ds")
	r.set(r.id("A"), 200, "glm", "solo")
	r.set(r.id("B"), 200, "glm")
	r.g.workPath, r.g.keysPath = filepath.Join(r.f.dir, "work.jsonl"), filepath.Join(r.f.dir, "keys.json")
	wl, _ := OpenWorkLog(r.g.workPath)
	for who := range r.keys {
		wl.Add(Work{TS: r.at, Key: r.f.keyID, Model: "x", Provider: r.id(who), In: 1, Out: 1})
	}
	wl.Close()
	return r
}

func (r *refusal) id(who string) string {
	return nodeID(r.keys[who].Public().(ed25519.PublicKey))
}

func (r *refusal) report(who, category string) string {
	r.t.Helper()
	a := &AbuseReport{Node: r.id(who), At: r.at.Unix(), Category: category, Reason: "x", TS: time.Now().Unix()}
	a.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(r.keys[who], a.Message()))
	js, _ := json.Marshal(a)
	resp, body := r.f.do("POST", "/providers/report", string(js), nil)
	if resp.StatusCode != 200 {
		r.t.Fatalf("report: %d %s", resp.StatusCode, body)
	}
	r.f.gw.auth.(*KeyStore).checked = time.Time{} // read keys.json again now
	return body
}

func (r *refusal) key() *Key {
	kf, err := readKeyFile(r.g.keysPath)
	if err != nil {
		r.t.Fatal(err)
	}
	for _, k := range kf.Keys {
		if k.ID == r.f.keyID {
			return k
		}
	}
	return nil
}

func (r *refusal) ask(model, provider string) (int, string) {
	resp, body := r.f.do("POST", chatURL, `{"model":"`+model+`","max_tokens":50,"provider":`+provider+`,"messages":[{"role":"user","content":"hi"}]}`, r.f.bearer())
	return resp.StatusCode, body
}

// A seller's report, whatever it says and however often, keeps the key away from
// that seller and changes nothing else.
func TestSellerReportKeepsKeyAway(t *testing.T) {
	r := newRefusal(t)
	if c := r.buy("solo"); c != 200 {
		t.Fatalf("before: %d", c)
	}
	for _, c := range []string{"other", "fraud_malware", "minor_sexual", "data_theft"} {
		if got := r.report("A", c); !strings.Contains(got, "no longer go to your node") {
			t.Fatalf("%s: %s", c, got)
		}
	}
	k := r.key()
	if !k.Active() || !k.Suspended.IsZero() || k.Strikes != 0 || k.Reason != "" || len(k.RefusedBy) != 1 || k.RefusedBy[0] != r.id("A") {
		t.Fatalf("%+v", k)
	}
	a := r.asked[r.id("A")]
	// Another seller of the same model answers, and everything else works.
	if r.buy("glm") != 200 || r.asked[r.id("B")] != 1 || r.buy("ds") != 200 {
		t.Fatalf("asked %v", r.asked)
	}
	// Without fallbacks too: the first who may serve it, not the refused one.
	if c, body := r.ask("glm", `{"allow_fallbacks":false}`); c != 200 || r.asked[r.id("B")] != 2 {
		t.Fatalf("%d %s", c, body)
	}
	// The only seller of a model, by any way to ask for it: a clear error.
	for _, q := range [][2]string{{"solo", `{}`}, {"solo@" + r.id("A"), `{}`}, {"glm@" + r.id("A"), `{}`},
		{"glm", `{"only":["` + r.id("A") + `"]}`}, {"glm", `{"order":["` + r.id("A") + `"],"only":["` + r.id("A") + `"]}`}} {
		if c, body := r.ask(q[0], q[1]); c != 403 || !strings.Contains(body, "provider_refused") || !strings.Contains(body, "does not serve this key") {
			t.Errorf("%v: %d %s", q, c, body)
		}
	}
	resp, body := r.f.do("POST", "/v1/messages", `{"model":"solo","max_tokens":5,"messages":[{"role":"user","content":"hi"}]}`, r.f.bearer())
	if resp.StatusCode != 403 || !strings.Contains(body, "permission_error") {
		t.Errorf("Anthropic shape: %d %s", resp.StatusCode, body)
	}
	// The other seller of glm fails: an error, not the seller who refused.
	r.set(r.id("B"), 502, "glm")
	if c := r.buy("glm"); c == 200 {
		t.Error("answered")
	}
	if r.asked[r.id("A")] != a {
		t.Errorf("a refused key reached the seller %d times", r.asked[r.id("A")]-a)
	}
	// Another key is not affected, and a restart keeps the refusal.
	other, tok, _ := CreateKey(r.g.keysPath, "anon", "")
	r.g.billing.st.Balances[other.ID] = 1_000_000
	ks, err := OpenKeyStore(r.g.keysPath)
	if err != nil {
		t.Fatal(err)
	}
	r.g.auth = ks
	if resp, body := r.f.do("POST", chatURL, `{"model":"solo","max_tokens":5}`, hdr{"Authorization": "Bearer " + tok}); resp.StatusCode != 200 {
		t.Errorf("another key: %d %s", resp.StatusCode, body)
	}
	if c, _ := r.ask("solo", `{}`); c != 403 {
		t.Errorf("after a restart: %d", c)
	}
}

// Sellers' reports leave no strike behind, so the first act of the pool's own
// node, or of the guard, is still a first one.
func TestSellerReportIsNoStrike(t *testing.T) {
	r := newRefusal(t)
	r.report("A", "minor_sexual")
	r.report("B", "fraud_malware")
	b := &GuardBridge{PoolNode: "POOL", Keys: r.g.keysPath, Suspend: time.Hour, MinConf: 0.65}
	if got := b.handle(guardVerdict{TS: time.Now(), Node: "POOL", Key: r.f.keyID, Verdict: "ban", Category: "fraud_malware", Confidence: 0.9}); got != "suspended:"+r.f.keyID {
		t.Fatal(got)
	}
}

// The pool's own node: suspended, then revoked; at once for a red line.
func TestOwnNodeReport(t *testing.T) {
	r := newRefusal(t)
	if got := r.report("RING", "fraud_malware"); !strings.Contains(got, "suspended for 1 hour") {
		t.Fatal(got)
	}
	if k := r.key(); k.Strikes != 1 || len(k.RefusedBy) != 0 || r.buy("glm") != 403 {
		t.Fatalf("%+v", k)
	}
	if got := r.report("RING", "fraud_malware"); !strings.Contains(got, "revoked") || r.key().Active() {
		t.Fatal(got)
	}
	r = newRefusal(t)
	if got := r.report("RING", "minor_sexual"); !strings.Contains(got, "revoked") || r.key().Active() {
		t.Fatal(got)
	}
}

func TestRefusedByIsBounded(t *testing.T) {
	r := newRefusal(t)
	for i := range maxRefusedBy {
		if err := RefuseKey(r.g.keysPath, r.f.keyID, fmt.Sprint("n", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := RefuseKey(r.g.keysPath, r.f.keyID, "one more"); err == nil || !strings.Contains(err.Error(), "operator") {
		t.Fatal(err)
	}
	if err := RefuseKey(r.g.keysPath, r.f.keyID, "n0"); err != nil {
		t.Fatal(err)
	}
	if n := len(r.key().RefusedBy); n != maxRefusedBy {
		t.Fatal(n)
	}
	if err := RefuseKey(r.g.keysPath, "k_nobody", "n"); err == nil {
		t.Fatal("no such key")
	}
}
