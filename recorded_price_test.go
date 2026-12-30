package main

import (
	"io"
	"net/http"
	"testing"
	"time"
)

const bhAddr = "0xAAAA000000000000000000000000000000000001"

// A pass-through partner served this model at its own price, and the work
// line records that price (Work.Price). When pool.json later drops
// pass_through (the pool runs the model itself), the work already served was
// still sold and owed at its price of that moment, not at the new pay table.
func TestPassThroughRemovedKeepsRecordedPrice(t *testing.T) {
	specA := &PoolSpec{Name: "t", Models: map[string]*ModelSpec{"m": {
		Verify: "trusted", PassThrough: true, Sell: Price{In: 10, Out: 20},
	}}}
	g, srv, tok, _, _, _ := metGW(t, specA, 1_000_000, 1, func(w http.ResponseWriter, raw []byte) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Bitllm-Peer", "P")
		io.WriteString(w, "{\"choices\":[{\"message\":{\"content\":\"hi\"}}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}")
	})
	body := "{\"model\":\"m\",\"max_tokens\":8,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}"
	if code := post(t, srv, tok, body); code != 200 {
		t.Fatalf("status %d", code)
	}
	ws := waitWork(t, g.workPath, 1)
	if ws[0].Price == nil || ws[0].Price.Out != 20 {
		t.Fatalf("test setup: no recorded partner price: %+v", ws[0])
	}
	// The operator now runs the model itself: no pass_through, own pay table.
	specB := &PoolSpec{Name: "t", Models: map[string]*ModelSpec{"m": {
		Verify: "trusted",
		Pay:    map[string]Price{laneFast: {Out: 4}, laneEconomy: {Out: 2}},
		Fast:   FastBar{MaxTTFTms: 2000, MinTokS: 20},
	}}}
	to := time.Now().UTC().Add(400 * 24 * time.Hour)
	st := BuildStatement(specB, ws, to, nil, map[string][2]string{"P": {bhAddr, ""}}, nil)
	// 10 in at $10/M + 5 out at $20/M = 200 micro-USD, what the buyer paid.
	if got := st.PayTo[bhAddr]; got != 2e-4 {
		t.Fatalf("work served at its recorded price ($20/M out) paid %v USD, want 2e-4; lines %+v", got, st.Lines)
	}
}
