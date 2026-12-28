package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A brand belongs to one node. Buyers pin providers with provider.only/order/
// ignore and the gateway matches a brand with strings.EqualFold (route.go
// matches), so two brands that EqualFold treats as the same are the same brand
// to a buyer: another node must not take it. "ro\u017Fe" is "rose" under
// Unicode simple fold (U+017F LATIN SMALL LETTER LONG S folds to 's').
func TestBrandFoldRefused(t *testing.T) {
	f := newFixture(t, Config{}, nil)
	ob, _ := OpenOfferBook(filepath.Join(f.dir, "offers.json"))
	f.gw.offers = ob
	f.gw.workPath, f.gw.keysPath = filepath.Join(f.dir, "work.jsonl"), filepath.Join(f.dir, "keys.json")
	f.gw.hf.Base = fakeHF(t).URL
	f.gw.setSpec(&PoolSpec{Models: map[string]*ModelSpec{"good": {Free: true, Sell: Price{In: 1, Out: 2}}}})
	_, keyA, _ := ed25519.GenerateKey(nil)
	_, keyB, _ := ed25519.GenerateKey(nil)
	nodeA := nodeID(keyA.Public().(ed25519.PublicKey))
	nodeB := nodeID(keyB.Public().(ed25519.PublicKey))
	f.up.peers = map[string][]string{"m": {nodeA, nodeB}}
	post := func(o *Offer) (int, string) {
		js, _ := json.Marshal(o)
		resp, body := f.do("POST", "/providers/offer", string(js), nil)
		return resp.StatusCode, body
	}
	if c, body := post(signedOffer(keyA, "m", Price{In: 1, Out: 2}, "rose", time.Now())); c != 200 {
		t.Fatalf("first offer: %d %s", c, body)
	}
	// node B offers under a brand a buyer cannot tell from node A's.
	if c, body := post(signedOffer(keyB, "m", Price{In: 0.1, Out: 0.1}, "ro\u017Fe", time.Now())); c != 400 || !strings.Contains(body, "ASCII") {
		t.Fatalf("a brand that matches node A's for buyers was accepted: %d %s", c, body)
	}
}

// Offering again without an address keeps the one the node named last, not the
// one this model had before.
func TestNewestPayToStays(t *testing.T) {
	ob, _ := OpenOfferBook(filepath.Join(t.TempDir(), "offers.json"))
	_, key, _ := ed25519.GenerateKey(nil)
	node := nodeID(key.Public().(ed25519.PublicKey))
	old, now := "0x"+strings.Repeat("1", 40), "0x"+strings.Repeat("2", 40)
	base := time.Now().Add(-time.Minute)
	for i, x := range []struct{ model, payTo string }{{"a", old}, {"b", now}, {"a", ""}, {"c", ""}} {
		o := signedOffer(key, x.model, Price{In: 1, Out: 2}, "acme", base.Add(time.Duration(i)*time.Second))
		o.PayTo = x.payTo
		o.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(key, o.Message()))
		if err := ob.Accept(o, time.Now(), func(string, string) bool { return true }, func(string) (HFWeights, error) { return HFWeights{Hash: x.model}, nil }); err != nil {
			t.Fatal(err)
		}
	}
	if got := ob.PayTo()[node]; got != now {
		t.Fatalf("paid to %s, want the address named last, %s", got, now)
	}
}
