package main

import (
	"testing"
)

// A dropped ethereum refund is replaced by a higher-fee transfer on ethereum.
// A person is paying another refund on base to the same address by hand: that
// intent is on another chain, so the ethereum transfer cannot be its payment
// and must not block recording the replacement.
func TestOtherChainIntentDoesNotBlockSpeedUp(t *testing.T) {
	r, id := droppedRefund(t)
	units := r.refund().Units

	r.b.mu.Lock()
	r.b.st.Balances["k2"] = 3_000_000
	r.b.mu.Unlock()
	made, err := r.b.RequestRefund("k2", "base", failTo)
	if err != nil {
		t.Fatal(err)
	}
	body := map[string]string{}
	body["id"] = made[0].ID
	if c, m := r.post("/admin/refunds/hand", body); c != 200 {
		t.Fatalf("registering the base refund by hand: %d %s", c, m)
	}

	r.took(50, 7, defaultChains[0].Token, 0, "0x1")
	r.pays(50, failTo, units, false)
	paid := map[string]string{}
	paid["id"] = id
	paid["tx"] = failTx(50)
	if c, m := r.post("/admin/refunds/paid", paid); c != 200 {
		t.Fatalf("recording the ethereum replacement was refused because of a base intent: %d %s", c, m)
	}
	if r.refund().PaidTx != failTx(50) {
		t.Fatalf("refund not marked paid: %+v", r.refund())
	}
}
