package main

import (
	"crypto/ed25519"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func weighed(model, node, hash string, price float64) *Offer {
	o := &Offer{Model: model, Node: node, Brand: node, Price: Price{In: price, Out: price}}
	if hash != "" {
		o.Checked = &HFWeights{Hash: hash}
	}
	return o
}

// One name, one set of weights: who may answer for a name.
func TestRouteHasOneSetOfWeights(t *testing.T) {
	own := func(hash string) *PoolSpec {
		return &PoolSpec{Models: map[string]*ModelSpec{"m": {WeightsSHA256: hash, Sell: Price{In: 9, Out: 9}}}}
	}
	twoOfPool := &PoolSpec{Models: map[string]*ModelSpec{"a": {WeightsSHA256: "h"}, "b": {WeightsSHA256: "i"}}, Routes: map[string][]string{"m": {"a", "b"}}}
	for _, c := range []struct {
		name   string
		base   *PoolSpec
		offers []*Offer
		want   []string
	}{
		{"the same as the pool's", own("h"), []*Offer{weighed("m", "A", "h", 1)}, []string{"m@A", "m"}},
		{"others, and cheaper", own("h"), []*Offer{weighed("m", "A", "x", 1)}, []string{"m"}},
		{"one of each", own("h"), []*Offer{weighed("m", "A", "x", 1), weighed("m", "B", "h", 2)}, []string{"m@B", "m"}},
		{"offer unknown", own("h"), []*Offer{weighed("m", "A", "", 1)}, []string{"m"}},
		{"pool's unknown", own(""), []*Offer{weighed("m", "A", "h", 1)}, []string{"m"}},
		{"both unknown", own(""), []*Offer{weighed("m", "A", "", 1)}, []string{"m"}},
		{"a route of the operator's with two", twoOfPool, []*Offer{weighed("m", "A", "h", 1)}, []string{"a", "b"}},
		{"offers alike", nil, []*Offer{weighed("m", "A", "h", 2), weighed("m", "B", "h", 1)}, []string{"m@B", "m@A"}},
		{"offers differ", nil, []*Offer{weighed("m", "A", "h", 1), weighed("m", "B", "x", 2)}, nil},
		{"offers differ, last", nil, []*Offer{weighed("m", "A", "h", 1), weighed("m", "B", "h", 2), weighed("m", "C", "x", 2)}, nil},
		{"one offer unknown", nil, []*Offer{weighed("m", "A", "", 1), weighed("m", "B", "h", 2)}, nil},
		{"a lone offer", nil, []*Offer{weighed("m", "A", "x", 1)}, []string{"m@A"}},
	} {
		g := newFixture(t, Config{}, nil).gw
		g.setSpec(withOffers(c.base, c.offers))
		got, err := g.candidates("m", ProviderPrefs{}, false)
		slices.Sort(got)
		slices.Sort(c.want)
		if !slices.Equal(got, c.want) || (err != nil) != (c.want == nil) {
			t.Errorf("%s: %v %v, want %v", c.name, got, err, c.want)
		}
		if c.want == nil && !strings.Contains(err.Error(), "different weights") {
			t.Errorf("%s: %v", c.name, err)
		}
		for _, o := range c.offers { // still there for who asks for it, and to pay it
			if got, err := g.candidates("m@"+o.Node, ProviderPrefs{}, false); err != nil || len(got) != 1 {
				t.Errorf("%s: m@%s: %v %v", c.name, o.Node, got, err)
			}
		}
		// A buyer's wish does not open the route to other weights.
		if got, _ := g.candidates("m", ProviderPrefs{Only: []string{"A"}, Sort: "latency"}, false); slices.Contains(got, "m@A") && !slices.Contains(c.want, "m@A") {
			t.Errorf("%s: only A gave %v", c.name, got)
		}
	}
}

// No request for a name reaches a host with other weights, also when the right
// host fails, and a name whose offers differ is refused and not listed.
func TestBuyerNeverGetsOtherWeights(t *testing.T) {
	sp := func(offers ...*Offer) *PoolSpec {
		return withOffers(&PoolSpec{Trusted: []string{"RING"}, Models: map[string]*ModelSpec{
			"ds": {NetModel: "ds", Peer: "RING", WeightsSHA256: "h", Sell: Price{In: 5, Out: 5}}}}, offers)
	}
	n := newHostNet(t, `{"models":[{"id":"ds","probe":{"state":"ok"}},{"id":"glm","probe":{"state":"ok"}}]}`,
		sp(weighed("ds", "OTHER", "x", 0.1), weighed("ds", "SAME", "h", 1), weighed("glm", "A", "h", 1), weighed("glm", "B", "x", 1)))
	n.set("RING", 200, "ds")
	n.set("OTHER", 200, "ds")
	n.set("SAME", 200, "ds")
	n.set("A", 200, "glm")
	n.set("B", 200, "glm")
	if c := n.buy("ds"); c != 200 || n.asked["SAME"] != 1 {
		t.Fatalf("%d, asked %v", c, n.asked)
	}
	n.set("SAME", 502, "ds")
	n.set("RING", 502, "ds")
	if c := n.buy("ds"); c == 200 || n.asked["RING"] != 1 {
		t.Fatalf("%d, asked %v", c, n.asked)
	}
	if c := n.buy("glm"); c != 400 || n.asked["OTHER"]+n.asked["A"]+n.asked["B"] != 0 {
		t.Fatalf("%d, asked %v", c, n.asked)
	}
	if got := n.list(t); got != "ds" {
		t.Fatalf("listed %q", got)
	}
	if c := n.buy("glm@B"); c != 200 || n.asked["B"] != 1 {
		t.Fatalf("by its own name: %d, asked %v", c, n.asked)
	}
	if _, body := n.f.do("GET", "/", "", nil); strings.Contains(body, "()") {
		t.Fatal("an empty route on the front page")
	}
}

// An offer with other weights than its name stands for is refused.
func TestOfferWithOtherWeightsRefused(t *testing.T) {
	g := newFixture(t, Config{}, nil).gw
	path := filepath.Join(t.TempDir(), "offers.json")
	ob, _ := OpenOfferBook(path)
	ob.PoolWeights, g.offers = g.poolWeights, ob
	g.setSpec(&PoolSpec{Models: map[string]*ModelSpec{"pool": {WeightsSHA256: "p"}, "unsaid": {}}})
	now := time.Now()
	keys := map[string]ed25519.PrivateKey{}
	at := 0
	offer := func(who, model, hash string, withdraw bool) error {
		if keys[who] == nil {
			_, keys[who], _ = ed25519.GenerateKey(nil)
		}
		at++
		o := signedOffer(keys[who], model, Price{In: 1, Out: 1}, who, now.Add(-9*time.Minute+time.Duration(at)*time.Second))
		o.Withdraw = withdraw
		o.Sig = signAgain(keys[who], o)
		err := ob.Accept(o, now, func(string, string) bool { return true }, func(string) (HFWeights, error) { return HFWeights{Hash: hash}, nil })
		g.refreshSpec()
		return err
	}
	for i, c := range []struct {
		who, model, hash string
		withdraw, ok     bool
	}{
		{"a", "pool", "x", false, false},
		{"a", "pool", "p", false, true},
		{"a", "unsaid", "x", false, false},
		{"a", "m", "1", false, true},
		{"b", "m", "2", false, false},
		{"b", "b/m", "2", false, true},
		{"a", "m", "3", false, true}, // the only one there may change its weights
		{"b", "m", "3", false, true},
		{"a", "m", "4", false, false}, // now another answers for the name too
		{"b", "m", "", true, true},
		{"a", "m", "4", false, true},
		{"a", "m", "", true, true},
		{"b", "m", "2", false, true}, // a withdrawn offer does not hold the name
	} {
		err := offer(c.who, c.model, c.hash, c.withdraw)
		if (err == nil) != c.ok || err != nil && !strings.Contains(err.Error(), "name of its own") {
			t.Errorf("%d %+v: %v", i, c, err)
		}
	}
	ob, _ = OpenOfferBook(path)
	if n := len(ob.List()); n != 3 {
		t.Errorf("%d offers on file", n)
	}
}
