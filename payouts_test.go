package main

import (
	"math"
	"strings"
	"testing"
	"time"
)

func testSpec() *PoolSpec {
	return &PoolSpec{Name: "t", HoldbackDays: 14, Models: map[string]*ModelSpec{
		"m": {Pay: map[string]Price{laneFast: {In: 1, Out: 4}, laneEconomy: {In: 0.5, Out: 2}},
			Fast: FastBar{MaxTTFTms: 2000, MinTokS: 20}},
	}}
}

func find(st Statement, provider, status string) (Line, bool) {
	for _, l := range st.Lines {
		if l.Provider == provider && l.Status == status {
			return l, true
		}
	}
	return Line{}, false
}

func TestStatement(t *testing.T) {
	to := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	old := to.AddDate(0, 0, -20) // past the holdback
	recent := to.AddDate(0, 0, -2)
	fast := Work{TS: old, Model: "m", Provider: "A", In: 1_000_000, Out: 1_000_000, Stream: true, TTFTms: 500, TokS: 40}
	slow := Work{TS: old, Model: "m", Provider: "A", In: 1_000_000, Out: 0, Stream: true, TTFTms: 9000, TokS: 5}
	work := []Work{
		fast, slow,
		{TS: recent, Model: "m", Provider: "A", In: 1_000_000, Stream: true, TTFTms: 500, TokS: 40}, // holdback
		{TS: old, Model: "m", Provider: "B", Out: 1_000_000},                                        // B unchecked
		{TS: old, Model: "m", Provider: "C", Out: 1_000_000},                                        // C failed
		{TS: old, Model: "other", Provider: "A", Out: 1_000_000},                                    // not standard
	}
	audits := map[string]string{"A\x00m": "pass", "C\x00x": "fail"}
	owners := map[string][2]string{"A": {"0xA", "alice"}}
	st := BuildStatement(testSpec(), work, to, audits, owners, nil)

	// A: 1M in + 1M out fast (1 + 4) and 1M in economy (0.5) = 5.5 paid
	if got := st.PayTo["0xA"]; math.Abs(got-5.5) > 1e-9 {
		t.Fatalf("A paid %v, want 5.5; lines %+v", got, st.Lines)
	}
	if l, ok := find(st, "A", statusHeld); !ok || l.USD == 0 {
		t.Fatalf("recent work of A should be held: %+v", st.Lines)
	}
	if _, ok := find(st, "B", statusHeld); !ok {
		t.Fatalf("unchecked B should be held")
	}
	// C failed on another model and still forfeits its work on m
	if l, ok := find(st, "C", statusForfeited); !ok || !strings.Contains(l.Reason, "spot") {
		t.Fatalf("C should be forfeited: %+v", st.Lines)
	}
	if _, ok := st.PayTo["node:C"]; ok {
		t.Fatalf("C must not be paid")
	}
	for _, l := range st.Lines {
		if l.Model == "other" && l.Status != statusForfeited {
			t.Fatalf("non-standard model should be forfeited: %+v", l)
		}
	}
}

func TestLane(t *testing.T) {
	s := testSpec().Models["m"]
	for _, c := range []struct {
		w    Work
		want string
	}{
		{Work{Stream: true, TTFTms: 500, TokS: 40}, laneFast},
		{Work{Stream: true, TTFTms: 5000, TokS: 40}, laneEconomy},
		{Work{Stream: true, TTFTms: 500, TokS: 5}, laneEconomy},
		{Work{Stream: false, DurMS: 100}, laneEconomy}, // no timing without a stream
	} {
		if got := s.lane(c.w); got != c.want {
			t.Errorf("%+v: %s, want %s", c.w, got, c.want)
		}
	}
}

func TestCarriesText(t *testing.T) {
	yes := []string{`{"choices":[{"delta":{"content":"Hi"}}]}`, `{"type":"content_block_delta","delta":{"type":"text_delta","text":"Hi"}}`,
		`{"choices":[{"delta":{"reasoning_content":"hm"}}]}`, `{"choices":[{"delta":{"reasoning":"We need"}}]}`}
	no := []string{`{"choices":[{"delta":{"role":"assistant","content":""}}]}`, `{"type":"message_start","message":{"usage":{"input_tokens":3}}}`, `{"type":"ping"}`}
	for _, s := range yes {
		if !carriesText([]byte(s)) {
			t.Errorf("want text: %s", s)
		}
	}
	for _, s := range no {
		if carriesText([]byte(s)) {
			t.Errorf("want no text: %s", s)
		}
	}
}

func TestTrustedProviderPaidWithoutChecks(t *testing.T) {
	spec := testSpec()
	spec.Trusted = []string{"OWN"}
	to := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	st := BuildStatement(spec, []Work{{TS: to.AddDate(0, 0, -1), Model: "m", Provider: "OWN", Out: 1_000_000}}, to, nil, nil, nil)
	if l, ok := find(st, "OWN", statusPaid); !ok || l.USD != 2 {
		t.Fatalf("own hardware should be paid, no holdback: %+v", st.Lines)
	}
}

// Held work is paid once it leaves the holdback, and settled work is never
// paid twice (review #7). Unchecked providers stay unsettled.
func TestLedgerCarriesAndSettles(t *testing.T) {
	spec := testSpec() // 14-day holdback
	day0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	work := []Work{
		{TS: day0, Model: "m", Provider: "A", Out: 1_000_000}, // economy: 2 USD
		{TS: day0.AddDate(0, 0, 10), Model: "m", Provider: "A", Out: 1_000_000},
		{TS: day0, Model: "m", Provider: "B", Out: 1_000_000}, // B never checked
	}
	audits := map[string]string{"A\x00m": "pass"}
	settled := map[string]time.Time{}
	commit := func(st Statement) {
		for pm, t := range st.Settle {
			if t.After(settled[pm]) {
				settled[pm] = t
			}
		}
	}
	// Week 1 (to = day 7): everything is inside the holdback.
	st := BuildStatement(spec, work, day0.AddDate(0, 0, 7), audits, nil, settled)
	if st.Total[statusPaid] != 0 {
		t.Fatalf("week 1 paid %v", st.Total[statusPaid])
	}
	commit(st)
	// Day 20: the day-0 work of A is out of the holdback; the day-10 work is not.
	st = BuildStatement(spec, work, day0.AddDate(0, 0, 20), audits, nil, settled)
	if st.PayTo["node:A"] != 2 {
		t.Fatalf("day 20 pays A %v, want 2", st.PayTo["node:A"])
	}
	commit(st)
	// Same day again: nothing twice.
	st = BuildStatement(spec, work, day0.AddDate(0, 0, 20), audits, nil, settled)
	if st.PayTo["node:A"] != 0 {
		t.Fatalf("paid twice: %v", st.PayTo["node:A"])
	}
	// Day 30: the day-10 work now. B is still held (never checked), then passes.
	st = BuildStatement(spec, work, day0.AddDate(0, 0, 30), audits, nil, settled)
	if st.PayTo["node:A"] != 2 || st.Total[statusHeld] != 2 {
		t.Fatalf("day 30: A %v held %v", st.PayTo["node:A"], st.Total[statusHeld])
	}
	commit(st)
	audits["B\x00m"] = "pass"
	st = BuildStatement(spec, work, day0.AddDate(0, 0, 31), audits, nil, settled)
	if st.PayTo["node:B"] != 2 {
		t.Fatalf("B after passing: %v", st.PayTo["node:B"])
	}
}
