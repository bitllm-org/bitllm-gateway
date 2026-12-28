package main

import (
	"math/rand/v2"
	"testing"
)

// The hold covers whatever the request may be charged, up to its limits, and a
// higher output limit would not be covered.
func TestAffordCoversEveryCharge(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	b, _ := newTestBilling(t, t.TempDir())
	g := &Gateway{cfg: Config{MinFreeOutput: 8}, billing: b}
	for range 3000 {
		p := Price{In: r.Float64() * 5, Out: r.Float64() * 20}
		in, credit := 1+r.Int64N(300), r.Int64N(600)
		avail, outCap := r.Int64N(4000), r.Int64N(400)
		out, cost, ok := g.afford(p, avail, in, credit, outCap)
		if !ok {
			continue
		}
		if cost > avail {
			t.Fatalf("holds %d of %d", cost, avail)
		}
		b.mu.Lock()
		b.st.Balances["k"] = 1 << 40
		b.mu.Unlock()
		for range 20 { // any use within the limits
			i, o := r.Int64N(in+1), r.Int64N(min(out, 5000)+1)
			if got, _, _ := g.chargePaid("k", p, min(i+o, credit), i, 0, o, 0); got > cost {
				t.Fatalf("price %+v: %d in, %d out, %d free: charged %d, held %d", p, i, o, credit, got, cost)
			}
		}
		if outCap > 0 && out < outCap {
			if _, c2, ok := g.afford(p, avail, in, credit, out+1); ok && c2 <= avail && c2 > cost {
				t.Fatalf("limit %d although %d is covered too (%d of %d)", out, out+1, c2, avail)
			}
		}
	}
}
