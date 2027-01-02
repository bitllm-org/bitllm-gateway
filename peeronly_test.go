package main

import (
	"context"
	"testing"
	"time"
)

// A model that names its node but no net_model is bound to that node all the same.
func TestPeerWithoutNetModelIsBound(t *testing.T) {
	sp, err := parseSpec("pool.json", []byte(`{"trusted_providers":["A"],"models":{"m":{"peer":"A","brand":"ring",
		"price_usd_per_m":{"in":1,"out":1},"pay_usd_per_m":{"fast":{"in":0.1,"out":0.1},"economy":{"in":0.1,"out":0.1}}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	n := newHostNet(t, allFailed, sp)
	n.set("A", 200, "m")
	n.g.lookAtHosts(context.Background(), time.Now())
	if n.asked["A"] == 0 {
		t.Error("its node was not asked")
	}
	if got := n.list(t); got != "m" {
		t.Errorf("listed %q, want m: its node answered", got)
	}
}
