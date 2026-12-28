package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// bhShortBlockTime is a chain (main and verify RPC, same fake) whose
// eth_getBlockByNumber answers short — a null result, no block body — while
// switched on. Every other call (head, logs, receipt) is answered as usual.
func bhShortBlockTime(t *testing.T) (*scanChain, *atomic.Bool) {
	t.Helper()
	sc := &scanChain{head: 1000, defaultTS: uint64(scanEpoch.Unix()), times: map[uint64]uint64{}}
	var short atomic.Bool
	wrap := func(next http.Handler) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			var q struct {
				Method string `json:"method"`
			}
			json.Unmarshal(body, &q)
			if short.Load() && q.Method == "eth_getBlockByNumber" {
				json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": nil})
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			next.ServeHTTP(w, r)
		}
	}
	ms := httptest.NewServer(wrap(http.HandlerFunc(sc.serve)))
	vs := httptest.NewServer(wrap(http.HandlerFunc(sc.serve)))
	t.Cleanup(ms.Close)
	t.Cleanup(vs.Close)
	sc.mainURL, sc.verifyURL = ms.URL, vs.URL
	return sc, &short
}

// The block time is what decides whether a transfer may still pay its
// invoice; blockTime exists "so a payment is matched by when it was sent, not
// when the watcher saw it (an outage must not make it late)". When the RPC
// answers short for eth_getBlockByNumber, the watcher must not fall back to
// the wall clock: a payment sent in time, confirmed by the second RPC, must
// still be credited once the block time can be read again.
func TestShortBlockTimeAnswerDoesNotMakePaymentLate(t *testing.T) {
	sc, short := bhShortBlockTime(t)
	now := scanEpoch
	b := scanOpen(t, t.TempDir(), sc, func() time.Time { return now })
	inv := scanInvoice(t, b, "k1", 5) // created at scanEpoch, expires +2 h, +48 h grace
	sc.setBlockTime(990, scanEpoch.Add(10*time.Minute))
	sc.addLog(scanLog{Tx: "0xpay", Index: 0, Block: 990, Units: inv.Units})

	// The watcher was away for 60 h and catches up; the block-time call gets
	// a short answer (a pruned or restricted node), everything else answers.
	now = scanEpoch.Add(60 * time.Hour)
	short.Store(true)
	scanOnce(t, b)
	short.Store(false)
	if len(b.st.Unmatched)+len(b.st.Seen) != 0 || len(b.st.Pending) != 1 {
		t.Fatalf("without the block time: unmatched %+v, seen %d, pending %d; want it to wait", b.st.Unmatched, len(b.st.Seen), len(b.st.Pending))
	}
	// Once the RPC answers again the transfer must still be credited; only
	// the block-time answer was missing.
	scanOnce(t, b)
	if got := b.Balance("k1"); got != inv.Units {
		t.Fatalf("after the RPC answered again: balance %d, want %d", got, inv.Units)
	}
	if len(b.st.Unmatched) != 0 {
		t.Fatalf("after the RPC answered again: unmatched %+v", b.st.Unmatched)
	}
}
