package main

import "testing"

// A transfer the second RPC shows mined an hour before the registration paid
// something else: the first RPC's block time must not decide it alone.
func TestHandBlockTimeNeedsSecondRPC(t *testing.T) {
	r := newFailRig(t)
	rf := r.refund()
	if c, m := r.post("/admin/refunds/hand", map[string]string{"id": rf.ID}); c != 200 {
		t.Fatal(c, m)
	}
	r.pays(70, failTo, rf.Units, false)
	// The first RPC says the block is new; the second says it is an hour old,
	// long before the registration.
	r.n2.set(func() { r.n2.age = 3600 })
	if c, m := r.post("/admin/refunds/paid", map[string]string{"id": rf.ID, "tx": failTx(70)}); c == 200 {
		t.Fatalf("a transfer the second RPC shows before the registration counted: %s", m)
	}
	if r.refund().PaidTx != "" {
		t.Fatal("marked paid")
	}
}
