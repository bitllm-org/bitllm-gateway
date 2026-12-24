package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNodeIDRoundTrip(t *testing.T) {
	pub, _, _ := ed25519.GenerateKey(nil)
	id := nodeID(pub)
	if !strings.HasPrefix(id, "12D3KooW") {
		t.Fatalf("id %s", id)
	}
	back, err := peerPubKey(id)
	if err != nil || !back.Equal(pub) {
		t.Fatalf("round trip: %v", err)
	}
	// a real BitLLM identity file, if this machine has the pool node's
	if k, err := loadNodeKey(os.ExpandEnv("$HOME/.bitllm-pool/identity.key")); err == nil {
		if got := nodeID(k.Public().(ed25519.PublicKey)); got != "12D3KooWBoKcjeyjNauJu3e35g88n5puGYBjnUkn6mRvYktWpy76" {
			t.Fatalf("pool node id from its key file: %s", got)
		}
	}
}

func signedOffer(key ed25519.PrivateKey, model string, p Price, brand string, ts time.Time) *Offer {
	o := &Offer{Node: nodeID(key.Public().(ed25519.PublicKey)), Model: model, Price: p, Brand: brand, Weights: "org/model@main", TS: ts.Unix()}
	o.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(key, o.Message()))
	return o
}

// fakeHash is the hash of the repo signedOffer names.
func fakeHash(t *testing.T, g *Gateway) string {
	w, err := g.hf.Check(t.Context(), "org/model@main")
	if err != nil {
		t.Fatal(err)
	}
	return w.Hash
}

// A provider's agent lists itself with no person involved; buyers of the
// model reach its node; its abuse report suspends the right key.
func TestSelfServiceProvider(t *testing.T) {
	f := newFixture(t, Config{}, nil)
	b, _ := newTestBilling(t, f.dir)
	f.gw.billing = b
	ob, _ := OpenOfferBook(filepath.Join(f.dir, "offers.json"))
	f.gw.offers = ob
	f.gw.workPath, f.gw.keysPath = filepath.Join(f.dir, "work.jsonl"), filepath.Join(f.dir, "keys.json")
	f.gw.hf.Base = fakeHF(t).URL
	wl, _ := OpenWorkLog(f.gw.workPath)
	f.gw.work = wl
	f.gw.setSpec(&PoolSpec{Models: map[string]*ModelSpec{"good": {Free: true, Brand: "ring", Sell: Price{In: 1, Out: 2}, WeightsSHA256: fakeHash(t, f.gw)}}})

	_, key, _ := ed25519.GenerateKey(nil)
	node := nodeID(key.Public().(ed25519.PublicKey))
	post := func(o *Offer) (int, string) {
		js, _ := json.Marshal(o)
		resp, body := f.do("POST", "/providers/offer", string(js), nil)
		return resp.StatusCode, body
	}
	// not serving it yet: refused
	if c, body := post(signedOffer(key, "good", Price{In: 3, Out: 9}, "acme", time.Now())); c != 400 || !strings.Contains(body, "does not show") {
		t.Fatalf("not serving: %d %s", c, body)
	}
	f.up.peers = map[string][]string{"good": {node}}
	stale := signedOffer(key, "good", Price{In: 3, Out: 9}, "acme", time.Now().Add(-time.Hour))
	if c, _ := post(stale); c != 400 {
		t.Fatalf("stale offer: %d", c)
	}
	forged := signedOffer(key, "good", Price{In: 3, Out: 9}, "acme", time.Now())
	forged.Price.Out = 0.01 // changed after signing
	if c, _ := post(forged); c != 400 {
		t.Fatalf("forged offer: %d", c)
	}
	noWeights := signedOffer(key, "good", Price{In: 3, Out: 9}, "acme", time.Now())
	noWeights.Weights = ""
	noWeights.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(key, noWeights.Message()))
	if c, body := post(noWeights); c != 400 || !strings.Contains(body, "Hugging Face") {
		t.Fatalf("no weights: %d %s", c, body)
	}
	if c, body := post(signedOffer(key, "good", Price{In: 3, Out: 9}, "acme", time.Now())); c != 200 || !strings.Contains(body, "good@"+node) {
		t.Fatalf("offer: %d %s", c, body)
	}
	if o := ob.List()[0]; o.Checked == nil || o.Checked.Revision != "abc123" {
		t.Fatalf("weights not resolved: %+v", o.Checked)
	}
	// buyers find it in the model list, once, under the network's name
	if _, body := f.do("GET", "/v1/models", "", f.bearer()); strings.Count(body, `"id":"good"`) != 1 || strings.Contains(body, "broken") {
		t.Fatalf("offered model in /v1/models: %s", body)
	}
	// and can check the weights: the repo at its commit and their hash
	if _, body := f.do("GET", "/v1/models", "", f.bearer()); !strings.Contains(body, `"weights":"`+ob.List()[0].Checked.String()+`"`) ||
		!strings.Contains(body, `"weights_sha256":"`+ob.List()[0].Checked.Hash+`"`) {
		t.Fatalf("weights not in /v1/models: %s", body)
	}
	// a paying buyer who asks for acme reaches acme's node at acme's price
	setBalance(f, 1_000_000)
	resp, _ := f.do("POST", chatURL, `{"model":"good","provider":{"only":["acme"]}}`, f.bearer())
	if resp.StatusCode != 200 || f.up.lastPeer != node || f.up.lastModel != "good" || resp.Header.Get("X-Pool-Provider") != "acme" {
		t.Fatalf("routed: %d peer %q model %q", resp.StatusCode, f.up.lastPeer, f.up.lastModel)
	}
	if got := b.Balance(f.keyID); got != 1_000_000-(10*3+5*9) {
		t.Fatalf("charged at acme's price: balance %d", got)
	}
	// a buyer cannot steer the node itself
	req := `{"model":"good"}`
	resp, _ = f.do("POST", chatURL, req, hdr{"Authorization": "Bearer " + f.key, "X-Bitllm-Ask-Peer": "12D3KooWevil", "X-Bitllm-Ask-Peer-Gw": "12D3KooWevil"})
	if f.up.lastPeer == "12D3KooWevil" {
		t.Fatal("buyer header reached the node")
	}
	// the work line names the offer, so payouts pay acme's price
	wl.Close()
	ws, _ := ReadWork(f.gw.workPath, time.Time{}, time.Now().Add(time.Hour))
	found := false
	for _, w := range ws {
		found = found || w.Model == "good@"+node
	}
	if !found {
		t.Fatalf("no work line for the offer: %+v", ws)
	}
	// acme's signed report suspends the key that used its node
	for i := range ws { // the fake node does not send X-Bitllm-Peer: attribute by hand
		ws[i].Provider = node
	}
	wl2, _ := OpenWorkLog(f.gw.workPath + ".2")
	for _, w := range ws {
		wl2.Add(w)
	}
	wl2.Close()
	f.gw.workPath += ".2"
	rp := &AbuseReport{Node: node, At: ws[0].TS.Unix(), Category: "fraud_malware", Reason: "phishing", TS: time.Now().Unix()}
	rp.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(key, rp.Message()))
	js, _ := json.Marshal(rp)
	resp, body := f.do("POST", "/providers/report", string(js), nil)
	if resp.StatusCode != 200 || !strings.Contains(body, "suspended") {
		t.Fatalf("report: %d %s", resp.StatusCode, body)
	}
	// a red-line report from a node that is not the pool's own suspends,
	// it does not revoke: a report carries no evidence
	rp = &AbuseReport{Node: node, At: ws[0].TS.Unix(), Category: "minor_sexual", Reason: "x", TS: time.Now().Unix()}
	rp.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(key, rp.Message()))
	js, _ = json.Marshal(rp)
	resp, body = f.do("POST", "/providers/report", string(js), nil)
	if resp.StatusCode != 200 || !strings.Contains(body, "suspended") || strings.Contains(body, "revoked") {
		t.Fatalf("untrusted red-line report: %d %s", resp.StatusCode, body)
	}
	// withdraw
	w := signedOffer(key, "good", Price{}, "acme", time.Now().Add(time.Second))
	w.Withdraw = true
	w.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(key, w.Message()))
	if c, _ := post(w); c != 200 || len(ob.List()) != 0 {
		t.Fatalf("withdraw: %d %d", c, len(ob.List()))
	}
}

const payA, payB = "0x1111111111111111111111111111111111111111", "0x2222222222222222222222222222222222222222"

// A provider only types its address: it is signed with the offer, survives
// a price change, and wins over the linked account. Work already done is
// paid at the price it was sold at, also after the offer is gone.
func TestOfferPayTo(t *testing.T) {
	path := filepath.Join(t.TempDir(), "offers.json")
	ob, _ := OpenOfferBook(path)
	_, key, _ := ed25519.GenerateKey(nil)
	node := nodeID(key.Public().(ed25519.PublicKey))
	now := time.Now()
	accept := func(o *Offer) error {
		o.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(key, o.Message()))
		return ob.Accept(o, now, func(string, string) bool { return true }, func(string) (HFWeights, error) { return HFWeights{Hash: "h"}, nil })
	}
	offer := func(out float64, payTo string, age time.Duration) *Offer {
		o := signedOffer(key, "tee/x", Price{Out: out}, "acme", now.Add(-age))
		o.PayTo = payTo
		return o
	}
	for _, bad := range []string{"0x123", "acme.eth", "0x" + strings.Repeat("0", 40), "0x" + strings.Repeat("g", 40)} {
		if accept(offer(1, bad, 9*time.Minute)) == nil {
			t.Fatalf("accepted pay_to %q", bad)
		}
	}
	if err := accept(offer(4, payA, 8*time.Minute)); err != nil {
		t.Fatal(err)
	}
	swapped := offer(4, payA, 7*time.Minute)
	swapped.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(key, swapped.Message()))
	swapped.PayTo = payB // changed after signing
	if ob.Accept(swapped, now, func(string, string) bool { return true }, nil) == nil {
		t.Fatal("accepted a pay_to the node did not sign")
	}
	if err := accept(offer(9, "", 6*time.Minute)); err != nil || ob.PayTo()[node] != payA {
		t.Fatalf("price change lost the address: %v %v", err, ob.PayTo())
	}
	gone := offer(0, "", 5*time.Minute)
	gone.Withdraw = true
	if err := accept(gone); err != nil || len(ob.List()) != 0 {
		t.Fatalf("withdraw: %v %d", err, len(ob.List()))
	}
	ob, _ = OpenOfferBook(path) // as the payout run reads it
	to := now.Add(24 * time.Hour)
	work := []Work{{TS: now, Model: offerName("tee/x", node), Provider: node, Out: 1_000_000, Price: &Price{Out: 4}}}
	st := BuildStatement(withOffers(&PoolSpec{HoldbackDays: 14}, ob.All()), work, to, nil, map[string][2]string{node: {ob.PayTo()[node]}}, nil)
	if st.PayTo[payA] != 4 || st.Total[statusForfeited] != 0 {
		t.Fatalf("owed %v forfeited %v", st.PayTo, st.Total[statusForfeited])
	}
}

// Trust follows what can be checked: the pool's standard weights are
// spot-checked, unknown weights are paid on time alone, TEE at once.
func TestOfferTrustTiers(t *testing.T) {
	base := &PoolSpec{HoldbackDays: 14, Models: map[string]*ModelSpec{"std": {Free: true, WeightsSHA256: "s", Pay: map[string]Price{laneFast: {}, laneEconomy: {}}}}}
	sp := withOffers(base, []*Offer{
		{Node: "A", Model: "std", Price: Price{Out: 1}, Checked: &HFWeights{Hash: "s"}},
		{Node: "B", Model: "own-weights", Price: Price{Out: 1}},
		{Node: "C", Model: "tee/x", Price: Price{Out: 1}},
	})
	if v := sp.Models["std@A"].Verify; v != "spot_check" {
		t.Fatalf("std: %s", v)
	}
	if m := sp.Models["own-weights@B"]; m.Verify != "time" || *m.HoldbackDays != 30 {
		t.Fatalf("own weights: %+v", m)
	}
	if v := sp.Models["tee/x@C"].Verify; v != "tee" {
		t.Fatalf("tee: %s", v)
	}
	if r := sp.Routes["std"]; len(r) != 2 || r[0] != "std" {
		t.Fatalf("route: %v", r)
	}
	to := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	work := []Work{
		{TS: to.AddDate(0, 0, -40), Model: "own-weights@B", Provider: "B", Out: 1_000_000}, // past 30 days: paid
		{TS: to.AddDate(0, 0, -10), Model: "own-weights@B", Provider: "B", Out: 1_000_000}, // held
		{TS: to.AddDate(0, 0, -1), Model: "tee/x@C", Provider: "C", Out: 1_000_000},        // paid at once
	}
	st := BuildStatement(sp, work, to, nil, nil, nil)
	if st.PayTo["node:B"] != 1 || st.PayTo["node:C"] != 1 || st.Total[statusHeld] != 1 {
		t.Fatalf("B %v C %v held %v: %+v", st.PayTo["node:B"], st.PayTo["node:C"], st.Total[statusHeld], st.Lines)
	}
}

// A provider's model the pool itself does not run must be in /v1/models, or
// buyers' clients never find it; not when the public probe shows it failed.
func TestOfferedModelListed(t *testing.T) {
	f := newFixture(t, Config{}, nil)
	_, key, _ := ed25519.GenerateKey(nil)
	base := &PoolSpec{Models: map[string]*ModelSpec{"good": {Free: true}}}
	var offers []*Offer
	for _, m := range []string{"broken", "tee/secret"} {
		offers = append(offers, signedOffer(key, m, Price{In: 3, Out: 9}, "acme", time.Now()))
	}
	f.gw.setSpec(withOffers(base, offers))
	_, body := f.do("GET", "/v1/models", "", f.bearer())
	for _, m := range []string{"good", "broken", "tee/secret"} {
		if strings.Count(body, `"id":"`+m+`"`) != 1 {
			t.Fatalf("%s missing or doubled: %s", m, body)
		}
	}
	if strings.Contains(body, "@") || strings.Contains(body, "busy-one") {
		t.Fatalf("unexpected models: %s", body)
	}
	var full = []byte(`{"data":[{"id":"broken"},{"id":"good"}]}`)
	out, err := addRoutes([]byte(`{"data":[{"id":"good"}]}`), full, f.gw.sp(), func(_ string, ms *ModelSpec) bool { return ms.NetModel == "good" })
	if err != nil || strings.Contains(string(out), "broken") {
		t.Fatalf("a model the probe shows failed is listed: %s %v", out, err)
	}
}

func signAgain(key ed25519.PrivateKey, o *Offer) string {
	return base64.StdEncoding.EncodeToString(ed25519.Sign(key, o.Message()))
}
