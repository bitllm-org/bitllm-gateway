package main

import (
	"testing"
	"time"
)

// One key per address, shared with the stakers' offer: an address that
// already claimed on /stakers and comes to /wallets keeps that key, also when
// the gateway runs the wallets' offer alone (no -stakers).
func TestWalletKeepsItsStakerKey(t *testing.T) {
	holders := map[int64][2]string{}
	holders[11] = [2]string{"1", "2"} // it held ETH at the snapshot too
	r := newWalletRig(t, []int64{11}, holders)
	_, id := r.claim(11) // the staker's key
	if kf, _ := readKeyFile(r.s.keysPath); len(kf.Keys) != 1 {
		t.Fatalf("%d keys after the staker claim", len(kf.Keys))
	}
	// The gateway now runs the wallets' offer alone: no -stakers.
	r.w.stakers = nil
	r.g.stakers = nil
	r.now = r.now.Add(time.Minute)
	code, m := r.wclaim(11)
	if code != 201 {
		t.Fatalf("claim: %d %v", code, m)
	}
	if m["id"] != id {
		t.Errorf("the wallet got a second key %v; its staker key was %s", m["id"], id)
	}
	if kf, _ := readKeyFile(r.s.keysPath); len(kf.Keys) != 1 {
		t.Errorf("%d keys for one address", len(kf.Keys))
	}
}
