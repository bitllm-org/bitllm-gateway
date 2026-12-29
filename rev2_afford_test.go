package main

import (
	"math/rand"
	"path/filepath"
	"testing"
)

func TestReview2AffordBounds(t *testing.T) {
	g := &Gateway{cfg: Config{MinFreeOutput: 64}}
	b, _ := newTestBilling(t, filepath.Clean(t.TempDir()))
	r := rand.New(rand.NewSource(1))
	prices := []float64{0, 1e-9, 0.01, 0.1, 0.3, 1.1, 2, 15, 1000, 1e6}
	n := func(max int64) int64 { // log-uniform
		return r.Int63n(1 + r.Int63n(1+max>>uint(r.Intn(40))))
	}
	bad := 0
	for i := 0; i < 400000 && bad < 10; i++ {
		p := Price{In: prices[r.Intn(len(prices))], Out: prices[r.Intn(len(prices))]}
		p.Cached = p.In * r.Float64()
		avail, in, credit := n(1e13)-5, 1+n(1<<33), n(1<<34)
		caps := []int64{-1 << 63, -1, 0, 1, 63, 64, 65, 4096, 1 << 40, 1<<63 - 1, n(1 << 32)}
		oc := caps[r.Intn(len(caps))]
		out, cost, ok := g.afford(p, avail, in, credit, oc)
		if !ok {
			continue
		}
		if cost > max(0, avail) || cost < 0 || out <= 0 || oc > 0 && out > oc {
			bad++
			t.Errorf("p=%v avail=%d in=%d credit=%d cap=%d: out=%d cost=%d", p, avail, in, credit, oc, out, cost)
		}
		for j := 0; j < 4; j++ {
			i2, o2 := in, out
			if j > 0 {
				i2, o2 = r.Int63n(in+1), r.Int63n(out+1)
			}
			if i2+o2 == 0 {
				continue
			}
			c := int64(0)
			if j%2 == 1 {
				c = r.Int63n(i2 + 1)
			}
			over := max(0, i2+o2-credit)
			ch := int64(float64(b.CostAt(p, i2, c, o2))*float64(over)/float64(i2+o2) + 0.5)
			if ch > cost {
				bad++
				t.Errorf("charge %d > hold %d: p=%v in=%d/%d out=%d/%d credit=%d", ch, cost, p, i2, in, o2, out, credit)
			}
		}
	}
}
