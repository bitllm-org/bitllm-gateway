package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// scanEpoch is a fixed wall clock for scan tests: invoice Created/Expires and
// block timestamps are all expressed relative to it.
var scanEpoch = time.Unix(1_700_000_000, 0).UTC()

// scanPayer is the default sender address used by fake transfer logs.
const scanPayer = "0xabababababababababababababababababababab"

// scanLog is one fake ERC-20 Transfer log.
type scanLog struct {
	Tx      string
	Index   uint32
	Block   uint64
	Units   int64
	Token   string // "" = the chain's token ("0xtoken")
	To      string // "" = the pool address
	From    string // "" = scanPayer
	Removed bool
}

// scanChain is a fake JSON-RPC endpoint that honors eth_getLogs fromBlock and
// toBlock. It acts as the chain's main RPC (eth_blockNumber, eth_getLogs,
// eth_getBlockByNumber) and as its verify RPC (eth_getTransactionReceipt,
// eth_blockNumber).
type scanChain struct {
	mainURL, verifyURL string

	mu        sync.Mutex
	head      uint64
	logs      []scanLog
	times     map[uint64]uint64 // block -> unix timestamp
	defaultTS uint64
	knows     map[string]bool // receipts known by the verify RPC; nil = all
	calls     int             // eth_getLogs calls so far
	sent      int             // log entries returned by eth_getLogs
	fail      func(call int, from, to uint64) bool
	lag       func(call int, from, to uint64) bool
	wide      bool // eth_getLogs answers with every log, whatever range was asked
}

func (sc *scanChain) serve(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Method string            `json:"method"`
		Params []json.RawMessage `json:"params"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	sc.mu.Lock()
	defer sc.mu.Unlock()
	write := func(res any) {
		json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": res})
	}
	switch req.Method {
	case "eth_blockNumber":
		write(fmt.Sprintf("0x%x", sc.head))
	case "eth_getBlockByNumber":
		var tag string
		json.Unmarshal(req.Params[0], &tag)
		n, _ := hexU(tag)
		ts := sc.defaultTS
		if v, ok := sc.times[n]; ok {
			ts = v
		}
		write(map[string]any{"timestamp": fmt.Sprintf("0x%x", ts)})
	case "eth_getLogs":
		var f struct{ FromBlock, ToBlock string }
		json.Unmarshal(req.Params[0], &f)
		from, _ := hexU(f.FromBlock)
		to, _ := hexU(f.ToBlock)
		sc.calls++
		call := sc.calls
		if sc.fail != nil && sc.fail(call, from, to) {
			json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "error": map[string]any{"message": "fake eth_getLogs failure"}})
			return
		}
		out := []map[string]any{}
		if sc.lag == nil || !sc.lag(call, from, to) {
			// Deliberately no address/topic filtering: the scanner must
			// validate those itself in case an RPC returns junk.
			for _, l := range sc.logs {
				if sc.wide || l.Block >= from && l.Block <= to {
					out = append(out, scanLogJSON(l))
					sc.sent++
				}
			}
		}
		write(out)
	case "eth_getTransactionReceipt":
		var tx string
		json.Unmarshal(req.Params[0], &tx)
		if sc.knows != nil && !sc.knows[tx] {
			write(nil)
			return
		}
		logs := []map[string]any{}
		var blk uint64
		for _, l := range sc.logs {
			if l.Tx == tx {
				if len(logs) == 0 {
					blk = l.Block
				}
				logs = append(logs, scanLogJSON(l))
			}
		}
		if len(logs) == 0 {
			write(nil)
			return
		}
		write(map[string]any{"status": "0x1", "blockNumber": fmt.Sprintf("0x%x", blk), "logs": logs})
	default:
		write(nil)
	}
}

func (sc *scanChain) setHead(h uint64) {
	sc.mu.Lock()
	sc.head = h
	sc.mu.Unlock()
}

func (sc *scanChain) addLog(l scanLog) {
	sc.mu.Lock()
	sc.logs = append(sc.logs, l)
	sc.mu.Unlock()
}

func (sc *scanChain) setBlockTime(blk uint64, ts time.Time) {
	sc.mu.Lock()
	sc.times[blk] = uint64(ts.Unix())
	sc.mu.Unlock()
}

func (sc *scanChain) setKnown(known map[string]bool) {
	sc.mu.Lock()
	sc.knows = known
	sc.mu.Unlock()
}

func (sc *scanChain) setFail(fn func(call int, from, to uint64) bool) {
	sc.mu.Lock()
	sc.fail = fn
	sc.mu.Unlock()
}

func (sc *scanChain) setLag(fn func(call int, from, to uint64) bool) {
	sc.mu.Lock()
	sc.lag = fn
	sc.mu.Unlock()
}

func (sc *scanChain) counts() (callCount, sent int) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	return sc.calls, sc.sent
}

func scanTopicOf(addr string) string {
	a := strings.ToLower(strings.TrimPrefix(addr, "0x"))
	if len(a) < 64 {
		a = strings.Repeat("0", 64-len(a)) + a
	}
	return "0x" + a
}

func scanLogJSON(l scanLog) map[string]any {
	token := l.Token
	if token == "" {
		token = "0xtoken"
	}
	to := l.To
	if to == "" {
		to = testPayTo
	}
	from := l.From
	if from == "" {
		from = scanPayer
	}
	m := map[string]any{
		"address":         token,
		"blockNumber":     fmt.Sprintf("0x%x", l.Block),
		"transactionHash": l.Tx,
		"logIndex":        fmt.Sprintf("0x%x", l.Index),
		"topics":          []string{transferSig, scanTopicOf(from), scanTopicOf(to)},
		"data":            fmt.Sprintf("0x%064x", l.Units),
	}
	if l.Removed {
		m["removed"] = true
	}
	return m
}

// scanOpen opens a Billing pointed at sc, with Overlap 50 / Confirmations 5.
func scanOpen(t *testing.T, dir string, sc *scanChain, nowFn func() time.Time) *Billing {
	t.Helper()
	b, err := OpenBilling(filepath.Join(dir, "billing.json"), testPayTo, []ChainCfg{{
		Name: "base", RPC: sc.mainURL, VerifyRPC: sc.verifyURL, Token: "0xtoken", Symbol: "USDC",
		Confirmations: 5, Overlap: 50,
	}}, 1, 0.25, 4)
	if err != nil {
		t.Fatal(err)
	}
	if nowFn != nil {
		b.now = nowFn
	}
	return b
}

// scanNew builds a fresh fake chain (two HTTP servers: main and verify) and
// a fresh Billing in a temp dir.
func scanNew(t *testing.T, dir string, head uint64, base time.Time, nowFn func() time.Time) (*Billing, *scanChain) {
	t.Helper()
	sc := &scanChain{head: head, defaultTS: uint64(base.Unix()), times: map[uint64]uint64{}}
	h := http.HandlerFunc(sc.serve)
	mainSrv := httptest.NewServer(h)
	verifySrv := httptest.NewServer(h)
	t.Cleanup(mainSrv.Close)
	t.Cleanup(verifySrv.Close)
	sc.mainURL, sc.verifyURL = mainSrv.URL, verifySrv.URL
	return scanOpen(t, dir, sc, nowFn), sc
}

func scanInvoice(t *testing.T, b *Billing, key string, usd float64) *Invoice {
	t.Helper()
	inv, err := b.NewInvoice(key, "base", usd, "")
	if err != nil {
		t.Fatalf("NewInvoice(%s, %v): %v", key, usd, err)
	}
	if inv.Units <= 0 {
		t.Fatalf("invoice units %d", inv.Units)
	}
	return inv
}

func scanOnce(t *testing.T, b *Billing) {
	t.Helper()
	if err := b.scan(context.Background(), b.chains["base"]); err != nil {
		t.Fatalf("scan: %v", err)
	}
}

// 1. The same transfer returned on many scans as the head advances inside the
// overlap is credited exactly once.
func TestScanExactlyOnceOverlap(t *testing.T) {
	now := scanEpoch
	b, sc := scanNew(t, t.TempDir(), 1000, scanEpoch, func() time.Time { return now })
	inv := scanInvoice(t, b, "k1", 5)
	sc.setBlockTime(990, scanEpoch.Add(time.Minute))
	sc.addLog(scanLog{Tx: "0xpay", Index: 0, Block: 990, Units: inv.Units})

	r := rand.New(rand.NewPCG(1, 2))
	for i := 0; i < 16; i++ {
		if i > 0 {
			sc.setHead(1000 + uint64(i*3+r.IntN(3))) // strictly advancing head
		}
		scanOnce(t, b)
		if got := b.Balance("k1"); got != inv.Units {
			t.Fatalf("scan %d: balance %d, want exactly %d", i, got, inv.Units)
		}
	}
	_, sent := sc.counts()
	if sent < 5 {
		t.Fatalf("payment log was returned only %d times, overlap never re-read it", sent)
	}
	if len(b.st.Unmatched) != 0 || len(b.st.Pending) != 0 {
		t.Fatalf("unexpected records: unmatched %d pending %d", len(b.st.Unmatched), len(b.st.Pending))
	}
	if inv.PaidTx != "0xpay" {
		t.Fatalf("paid tx %q, want 0xpay", inv.PaidTx)
	}
	if len(b.st.Seen) != 1 {
		t.Fatalf("seen %d entries, want 1", len(b.st.Seen))
	}
}

// 2. Reopening the Billing from the same file between scans never credits the
// same payment twice.
func TestScanRestartCreditsOnce(t *testing.T) {
	dir := t.TempDir()
	now := scanEpoch
	nowFn := func() time.Time { return now }
	b, sc := scanNew(t, dir, 1000, scanEpoch, nowFn)
	inv := scanInvoice(t, b, "k1", 5)
	sc.setBlockTime(990, scanEpoch.Add(time.Minute))
	sc.addLog(scanLog{Tx: "0xpay", Index: 0, Block: 990, Units: inv.Units})
	scanOnce(t, b)
	if got := b.Balance("k1"); got != inv.Units {
		t.Fatalf("balance %d, want %d", got, inv.Units)
	}
	for i := 1; i <= 3; i++ {
		sc.setHead(uint64(1000 + 7*i))
		b2 := scanOpen(t, dir, sc, nowFn)
		if got := b2.Balance("k1"); got != inv.Units {
			t.Fatalf("reopen %d: balance %d, want %d", i, got, inv.Units)
		}
		scanOnce(t, b2)
		if got := b2.Balance("k1"); got != inv.Units {
			t.Fatalf("reopen %d after rescan: balance %d, want %d", i, got, inv.Units)
		}
		if len(b2.st.Unmatched) != 0 || len(b2.st.Pending) != 0 || len(b2.st.Seen) != 1 {
			t.Fatalf("reopen %d: unmatched %d pending %d seen %d", i, len(b2.st.Unmatched), len(b2.st.Pending), len(b2.st.Seen))
		}
		b = b2
	}
	if b.st.Invoices[0].PaidTx != "0xpay" {
		t.Fatalf("paid tx %q", b.st.Invoices[0].PaidTx)
	}
}

// 3. A lagging RPC returns nothing for the fresh range once; a later scan
// re-reads it through the overlap and credits it once.
func TestScanLaggingRPC(t *testing.T) {
	now := scanEpoch
	b, sc := scanNew(t, t.TempDir(), 1000, scanEpoch, func() time.Time { return now })
	inv := scanInvoice(t, b, "k1", 5)
	scanOnce(t, b) // starts the cursor at 995
	if got := b.st.Cursor["base"]; got != 995 {
		t.Fatalf("cursor %d, want 995", got)
	}
	sc.setBlockTime(1002, scanEpoch.Add(time.Minute))
	sc.addLog(scanLog{Tx: "0xlate", Index: 0, Block: 1002, Units: inv.Units})
	sc.setHead(1010) // safe = 1005
	sc.setLag(func(call int, from, to uint64) bool { return from == 996 && to == 1005 })
	scanOnce(t, b)
	if got := b.Balance("k1"); got != 0 {
		t.Fatalf("lagging RPC still credited: %d", got)
	}
	if got := b.st.Cursor["base"]; got != 1005 {
		t.Fatalf("cursor %d, want 1005", got)
	}
	sc.setLag(nil)
	scanOnce(t, b) // block 1002 is now in the overlap (955..1005)
	if got := b.Balance("k1"); got != inv.Units {
		t.Fatalf("after overlap rescan: balance %d, want %d", got, inv.Units)
	}
	if inv.PaidTx != "0xlate" {
		t.Fatalf("paid tx %q, want 0xlate", inv.PaidTx)
	}
	sc.setHead(1020)
	scanOnce(t, b)
	if got := b.Balance("k1"); got != inv.Units {
		t.Fatalf("credited twice: %d, want %d", got, inv.Units)
	}
	if len(b.st.Unmatched) != 0 || len(b.st.Pending) != 0 {
		t.Fatalf("unexpected records: unmatched %d pending %d", len(b.st.Unmatched), len(b.st.Pending))
	}
}

// 4. A transfer the second RPC does not know waits in Pending (also across a
// reopen); once it knows the tx, the transfer is credited exactly once.
func TestScanSecondRPCUnknownPending(t *testing.T) {
	dir := t.TempDir()
	now := scanEpoch
	nowFn := func() time.Time { return now }
	b, sc := scanNew(t, dir, 1000, scanEpoch, nowFn)
	sc.setKnown(map[string]bool{}) // verify RPC knows no tx yet
	inv := scanInvoice(t, b, "k1", 5)
	sc.setBlockTime(990, scanEpoch.Add(time.Minute))
	sc.addLog(scanLog{Tx: "0xwait", Index: 0, Block: 990, Units: inv.Units})
	scanOnce(t, b)
	if got := b.Balance("k1"); got != 0 {
		t.Fatalf("credited without verify RPC: %d", got)
	}
	if len(b.st.Pending) != 1 || b.st.Pending[0].Log.TxHash != "0xwait" || !b.st.Pending[0].Since.Equal(scanEpoch) {
		t.Fatalf("pending %+v", b.st.Pending)
	}
	if len(b.st.Unmatched) != 0 {
		t.Fatalf("unmatched %+v", b.st.Unmatched)
	}
	b2 := scanOpen(t, dir, sc, nowFn)
	if got := b2.Balance("k1"); got != 0 {
		t.Fatalf("after reopen credited: %d", got)
	}
	if len(b2.st.Pending) != 1 || b2.st.Pending[0].Log.TxHash != "0xwait" {
		t.Fatalf("pending lost across reopen: %+v", b2.st.Pending)
	}
	sc.setKnown(map[string]bool{"0xwait": true})
	scanOnce(t, b2)
	if got := b2.Balance("k1"); got != inv.Units {
		t.Fatalf("after verify knows tx: balance %d, want %d", got, inv.Units)
	}
	if len(b2.st.Pending) != 0 || len(b2.st.Unmatched) != 0 {
		t.Fatalf("after credit: unmatched %d pending %d", len(b2.st.Unmatched), len(b2.st.Pending))
	}
	sc.setHead(1005)
	scanOnce(t, b2)
	if got := b2.Balance("k1"); got != inv.Units {
		t.Fatalf("credited twice: %d, want %d", got, inv.Units)
	}
}

// 5. A transfer never confirmed for more than 24 h goes to Unmatched, is not
// credited, and is still never credited if the verify RPC learns it later.
func TestScanNeverConfirmed24h(t *testing.T) {
	now := scanEpoch
	b, sc := scanNew(t, t.TempDir(), 1000, scanEpoch, func() time.Time { return now })
	sc.setKnown(map[string]bool{})
	inv := scanInvoice(t, b, "k1", 5)
	sc.setBlockTime(990, scanEpoch.Add(time.Minute))
	sc.addLog(scanLog{Tx: "0xghost", Index: 0, Block: 990, Units: inv.Units})
	scanOnce(t, b)
	if len(b.st.Pending) != 1 || b.Balance("k1") != 0 {
		t.Fatalf("after first scan: pending %d balance %d", len(b.st.Pending), b.Balance("k1"))
	}
	now = scanEpoch.Add(24*time.Hour + time.Second)
	scanOnce(t, b)
	if got := b.Balance("k1"); got != 0 {
		t.Fatalf("never-confirmed transfer credited: %d", got)
	}
	if len(b.st.Pending) != 0 {
		t.Fatalf("still pending: %+v", b.st.Pending)
	}
	if len(b.st.Unmatched) != 1 {
		t.Fatalf("unmatched %+v, want 1 entry", b.st.Unmatched)
	}
	u := b.st.Unmatched[0]
	if u.Tx != "0xghost" || u.Units != inv.Units || u.Chain != "base" || !strings.Contains(u.From, "unconfirmed by") {
		t.Fatalf("unmatched entry %+v", u)
	}
	// Even if the verify RPC now knows the tx, it stays uncredited.
	sc.setKnown(map[string]bool{"0xghost": true})
	sc.setHead(1005)
	scanOnce(t, b)
	if got := b.Balance("k1"); got != 0 {
		t.Fatalf("credited after never-confirmed: %d", got)
	}
	if len(b.st.Unmatched) != 1 || len(b.st.Pending) != 0 || len(b.st.Seen) != 1 {
		t.Fatalf("after later verify: unmatched %d pending %d seen %d", len(b.st.Unmatched), len(b.st.Pending), len(b.st.Seen))
	}
}

// 6. Two logs in one transaction (different logIndex) paying two different
// invoices credit both.
func TestScanTwoLogsOneTx(t *testing.T) {
	b, sc := scanNew(t, t.TempDir(), 1000, scanEpoch, func() time.Time { return scanEpoch })
	inv1 := scanInvoice(t, b, "k1", 5)
	inv2 := scanInvoice(t, b, "k2", 6)
	sc.setBlockTime(990, scanEpoch.Add(time.Minute))
	sc.addLog(scanLog{Tx: "0xmulti", Index: 0, Block: 990, Units: inv1.Units})
	sc.addLog(scanLog{Tx: "0xmulti", Index: 1, Block: 990, Units: inv2.Units})
	scanOnce(t, b)
	if got := b.Balance("k1"); got != inv1.Units {
		t.Fatalf("k1 balance %d, want %d", got, inv1.Units)
	}
	if got := b.Balance("k2"); got != inv2.Units {
		t.Fatalf("k2 balance %d, want %d", got, inv2.Units)
	}
	if len(b.st.Unmatched) != 0 || len(b.st.Pending) != 0 {
		t.Fatalf("unmatched %d pending %d", len(b.st.Unmatched), len(b.st.Pending))
	}
	if b.st.Invoices[0].PaidTx != "0xmulti" || b.st.Invoices[1].PaidTx != "0xmulti" {
		t.Fatalf("paid txs %q %q", b.st.Invoices[0].PaidTx, b.st.Invoices[1].PaidTx)
	}
	for _, id := range []string{"base:0xmulti:0x0", "base:0xmulti:0x1"} {
		if !b.st.Seen[id] {
			t.Fatalf("seen missing %s: %+v", id, b.st.Seen)
		}
	}
	if len(b.st.Seen) != 2 {
		t.Fatalf("seen %d entries, want 2", len(b.st.Seen))
	}
	// A later scan must not credit either log again.
	sc.setHead(1010)
	scanOnce(t, b)
	if b.Balance("k1") != inv1.Units || b.Balance("k2") != inv2.Units {
		t.Fatalf("after rescan: k1 %d k2 %d", b.Balance("k1"), b.Balance("k2"))
	}
}

// 7. Removed logs, wrong token, wrong recipient and dust (< minUnits) are
// ignored: no balance change, no Unmatched entry; dust leaves no Seen record.
func TestScanIgnoresJunk(t *testing.T) {
	b, sc := scanNew(t, t.TempDir(), 1000, scanEpoch, func() time.Time { return scanEpoch })
	inv := scanInvoice(t, b, "k1", 5)
	sc.setBlockTime(990, scanEpoch.Add(time.Minute))
	other := "0x2222222222222222222222222222222222222222"
	sc.addLog(scanLog{Tx: "0xremoved", Index: 0, Block: 990, Units: inv.Units, Removed: true})
	sc.addLog(scanLog{Tx: "0xtoken", Index: 0, Block: 990, Units: inv.Units, Token: "0xother"})
	sc.addLog(scanLog{Tx: "0xwrongto", Index: 0, Block: 990, Units: inv.Units, To: other})
	sc.addLog(scanLog{Tx: "0xdustmax", Index: 0, Block: 990, Units: minUnits - 1})
	r := rand.New(rand.NewPCG(1, 2))
	for i := 0; i < 5; i++ {
		u := r.Int64N(minUnits-1) + 1 // 1 .. minUnits-1
		sc.addLog(scanLog{Tx: fmt.Sprintf("0xdust%d", i), Index: 0, Block: 990, Units: u})
	}
	scanOnce(t, b)
	if got := b.Balance("k1"); got != 0 {
		t.Fatalf("junk credited: %d", got)
	}
	if len(b.st.Unmatched) != 0 {
		t.Fatalf("junk recorded as unmatched: %+v", b.st.Unmatched)
	}
	if len(b.st.Pending) != 0 || len(b.st.Seen) != 0 {
		t.Fatalf("junk left records: pending %d seen %d", len(b.st.Pending), len(b.st.Seen))
	}
	if b.st.Invoices[0].PaidTx != "" {
		t.Fatalf("invoice paid by junk: %q", b.st.Invoices[0].PaidTx)
	}
	// A real payment in the same range is still found normally.
	sc.setBlockTime(991, scanEpoch.Add(2*time.Minute))
	sc.addLog(scanLog{Tx: "0xreal", Index: 0, Block: 991, Units: inv.Units})
	scanOnce(t, b)
	if got := b.Balance("k1"); got != inv.Units {
		t.Fatalf("real payment: balance %d, want %d", got, inv.Units)
	}
	if len(b.st.Seen) != 1 || !b.st.Seen["base:0xreal:0x0"] {
		t.Fatalf("seen after real payment: %+v", b.st.Seen)
	}
}

// Logs outside the range that was asked for are left out, and one inside it
// is still found.
func TestScanKeepsToRange(t *testing.T) {
	b, sc := scanNew(t, t.TempDir(), 100_000, scanEpoch, func() time.Time { return scanEpoch })
	sc.wide = true
	inv := scanInvoice(t, b, "k1", 5)
	sc.addLog(scanLog{Tx: "0xold", Index: 0, Block: 14, Units: inv.Units})
	sc.addLog(scanLog{Tx: "0xnew", Index: 0, Block: 99_999, Units: inv.Units}) // not deep enough yet
	for range 3 {
		scanOnce(t, b)
	}
	if got := b.Balance("k1"); got != 0 || len(b.st.Unmatched) != 0 {
		t.Fatalf("balance %d, unmatched %+v", got, b.st.Unmatched)
	}
	sc.setHead(100_010)
	for range 3 {
		scanOnce(t, b)
	}
	if got := b.Balance("k1"); got != inv.Units {
		t.Fatalf("balance %d, want %d", got, inv.Units)
	}
}

// 8. Timing is judged by the block time: after Expires+grace, or more than
// 5 minutes before the invoice was created, goes to Unmatched, not credited.
func TestScanTimingWindow(t *testing.T) {
	deadline := scanEpoch.Add(invoiceTTL + invoiceGrace)
	cases := []struct {
		name    string
		at      time.Time
		matched bool
	}{
		{"within", scanEpoch.Add(10 * time.Minute), true},
		{"fiveMinBeforeExact", scanEpoch.Add(-5 * time.Minute), true},
		{"fiveMinOneSecBefore", scanEpoch.Add(-5*time.Minute - time.Second), false},
		{"oneSecBeforeDeadline", deadline.Add(-time.Second), true},
		{"pastDeadline", deadline.Add(time.Second), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, sc := scanNew(t, t.TempDir(), 1000, scanEpoch, func() time.Time { return scanEpoch })
			inv := scanInvoice(t, b, "k1", 5)
			sc.setBlockTime(990, tc.at)
			sc.addLog(scanLog{Tx: "0xtimed", Index: 0, Block: 990, Units: inv.Units})
			scanOnce(t, b)
			if tc.matched {
				if got := b.Balance("k1"); got != inv.Units {
					t.Fatalf("block time %s: balance %d, want %d", tc.at, got, inv.Units)
				}
				if len(b.st.Unmatched) != 0 || b.st.Invoices[0].PaidTx != "0xtimed" {
					t.Fatalf("block time %s: unmatched %d paid %q", tc.at, len(b.st.Unmatched), b.st.Invoices[0].PaidTx)
				}
			} else {
				if got := b.Balance("k1"); got != 0 {
					t.Fatalf("block time %s: balance %d, want 0", tc.at, got)
				}
				if len(b.st.Unmatched) != 1 || b.st.Unmatched[0].Tx != "0xtimed" || b.st.Unmatched[0].Units != inv.Units {
					t.Fatalf("block time %s: unmatched %+v", tc.at, b.st.Unmatched)
				}
				if b.st.Invoices[0].PaidTx != "" {
					t.Fatalf("block time %s: invoice paid by %q", tc.at, b.st.Invoices[0].PaidTx)
				}
			}
		})
	}
}

// 9. One transfer pays at most one invoice; a second transfer of the same
// amount with no open invoice goes to Unmatched.
func TestScanOneTransferOneInvoice(t *testing.T) {
	b, sc := scanNew(t, t.TempDir(), 1000, scanEpoch, func() time.Time { return scanEpoch })
	inv := scanInvoice(t, b, "k1", 5)
	sc.setBlockTime(990, scanEpoch.Add(time.Minute))
	sc.addLog(scanLog{Tx: "0xfirst", Index: 0, Block: 990, Units: inv.Units})
	sc.addLog(scanLog{Tx: "0xsecond", Index: 1, Block: 990, Units: inv.Units})
	scanOnce(t, b)
	if got := b.Balance("k1"); got != inv.Units {
		t.Fatalf("balance %d, want %d", got, inv.Units)
	}
	if len(b.st.Unmatched) != 1 || b.st.Unmatched[0].Tx != "0xsecond" || b.st.Unmatched[0].Units != inv.Units {
		t.Fatalf("unmatched %+v", b.st.Unmatched)
	}
	if b.st.Invoices[0].PaidTx != "0xfirst" {
		t.Fatalf("invoice paid by %q, want 0xfirst", b.st.Invoices[0].PaidTx)
	}
	// A third transfer of the same amount after the invoice is paid also goes
	// to Unmatched and leaves the balance untouched.
	sc.setBlockTime(992, scanEpoch.Add(2*time.Minute))
	sc.addLog(scanLog{Tx: "0xthird", Index: 0, Block: 992, Units: inv.Units})
	scanOnce(t, b)
	if got := b.Balance("k1"); got != inv.Units {
		t.Fatalf("after third transfer: balance %d, want %d", got, inv.Units)
	}
	if len(b.st.Unmatched) != 2 {
		t.Fatalf("unmatched %+v, want 2 entries", b.st.Unmatched)
	}
	if b.st.Unmatched[1].Tx != "0xthird" || b.st.Unmatched[1].Units != inv.Units {
		t.Fatalf("second unmatched %+v", b.st.Unmatched[1])
	}
}

// 10. With a TopupFee, the sum of credited balances plus the sum of
// Invoice.Fee equals the sum of matched transfer units, exactly.
func TestScanConservationWithFee(t *testing.T) {
	b, sc := scanNew(t, t.TempDir(), 1000, scanEpoch, func() time.Time { return scanEpoch })
	b.TopupFee = 0.05
	r := rand.New(rand.NewPCG(1, 2))
	type item struct {
		inv *Invoice
		key string
		tx  string
	}
	var items []item
	var sumUnits int64
	for i := 0; i < 5; i++ {
		key := fmt.Sprintf("k%d", i)
		usd := float64(1 + r.IntN(5)) // $1 .. $5
		inv := scanInvoice(t, b, key, usd)
		tx := fmt.Sprintf("0xpay%d", i)
		blk := uint64(950 + r.IntN(41))
		sc.setBlockTime(blk, scanEpoch.Add(time.Duration(blk-900)*time.Second))
		sc.addLog(scanLog{Tx: tx, Index: uint32(i), Block: blk, Units: inv.Units})
		items = append(items, item{inv, key, tx})
		sumUnits += inv.Units
	}
	sc.setBlockTime(990, scanEpoch.Add(time.Minute))
	sc.addLog(scanLog{Tx: "0xextra", Index: 9, Block: 990, Units: 9_000_000})
	scanOnce(t, b)

	var sumBal, sumFees int64
	for _, it := range items {
		if it.inv.PaidTx != it.tx {
			t.Fatalf("%s: paid tx %q, want %q", it.key, it.inv.PaidTx, it.tx)
		}
		wantFee := int64(float64(it.inv.Units)*0.05 + 0.5)
		if it.inv.Fee != wantFee {
			t.Fatalf("%s: fee %d, want %d", it.key, it.inv.Fee, wantFee)
		}
		bal := b.Balance(it.key)
		if bal != it.inv.Units-it.inv.Fee {
			t.Fatalf("%s: balance %d, want %d", it.key, bal, it.inv.Units-it.inv.Fee)
		}
		sumBal += bal
		sumFees += it.inv.Fee
	}
	if sumBal+sumFees != sumUnits {
		t.Fatalf("conservation broken: balances %d + fees %d = %d, want transfer units %d", sumBal, sumFees, sumBal+sumFees, sumUnits)
	}
	if len(b.st.Unmatched) != 1 || b.st.Unmatched[0].Tx != "0xextra" || b.st.Unmatched[0].Units != 9_000_000 {
		t.Fatalf("unmatched %+v", b.st.Unmatched)
	}
}

// 11. eth_getLogs failing on the fresh chunk leaves the cursor at the last
// fully fetched chunk boundary and halves the window; a later successful scan
// credits everything exactly once.
func TestScanLogsFailureHalvesWindow(t *testing.T) {
	b, sc := scanNew(t, t.TempDir(), 1000, scanEpoch, func() time.Time { return scanEpoch })
	inv := scanInvoice(t, b, "k1", 5)
	scanOnce(t, b) // cursor 995, window maxWindow
	if got := b.st.Cursor["base"]; got != 995 {
		t.Fatalf("cursor %d, want 995", got)
	}
	if got := b.window["base"]; got != maxWindow {
		t.Fatalf("window %d, want %d", got, maxWindow)
	}
	sc.setBlockTime(1002, scanEpoch.Add(time.Minute))
	sc.addLog(scanLog{Tx: "0xdelayed", Index: 0, Block: 1002, Units: inv.Units})
	sc.setHead(1010) // safe = 1005
	sc.setFail(func(call int, from, to uint64) bool { return from == 996 && to == 1005 })
	c := b.chains["base"]
	if err := b.scan(context.Background(), c); err == nil {
		t.Fatal("scan succeeded despite eth_getLogs failure")
	}
	if got := b.st.Cursor["base"]; got != 995 {
		t.Fatalf("cursor moved to %d past the failed chunk, want 995", got)
	}
	if got := b.window["base"]; got != maxWindow/2 {
		t.Fatalf("window %d, want %d", got, maxWindow/2)
	}
	if got := b.Balance("k1"); got != 0 {
		t.Fatalf("credited on a failed scan: %d", got)
	}
	sc.setFail(nil)
	scanOnce(t, b)
	if got := b.Balance("k1"); got != inv.Units {
		t.Fatalf("after recovery: balance %d, want %d", got, inv.Units)
	}
	if got := b.st.Cursor["base"]; got != 1005 {
		t.Fatalf("cursor %d, want 1005", got)
	}
	if got := b.window["base"]; got != maxWindow {
		t.Fatalf("window after recovery %d, want %d", got, maxWindow)
	}
	if len(b.st.Unmatched) != 0 || len(b.st.Pending) != 0 {
		t.Fatalf("unmatched %d pending %d", len(b.st.Unmatched), len(b.st.Pending))
	}
	sc.setHead(1020)
	scanOnce(t, b)
	if got := b.Balance("k1"); got != inv.Units {
		t.Fatalf("credited twice after recovery: %d, want %d", got, inv.Units)
	}
}
