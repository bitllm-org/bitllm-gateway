package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// failNode is an RPC node that knows some receipts. How it answers can be
// changed while a test runs.
type failNode struct {
	mu       sync.Mutex
	status   map[string]string // tx -> receipt status; none = no receipt
	block    string            // the receipts' block hash
	final    uint64            // the finalized block; the receipts are in block 100
	down     bool
	head     uint64
	age      int64 // of blocks, in seconds
	waiting  bool  // a transfer of the wallet is not mined
	pays     map[string]failPay
	receipts int
	half     bool // receipts without hashes
	noLogs   bool
	txs      map[string]map[string]string // whole transactions
	code     map[string]bool              // addresses that are contracts
}

func (n *failNode) set(f func()) { n.mu.Lock(); f(); n.mu.Unlock() }

func (n *failNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n.mu.Lock()
	defer n.mu.Unlock()
	var q struct {
		Method string
		Params []any
	}
	json.NewDecoder(r.Body).Decode(&q)
	if n.down && q.Method != "eth_getTransactionCount" { // down once a transfer is out
		http.Error(w, "busy", 503)
		return
	}
	var res any
	switch q.Method {
	case "eth_getTransactionReceipt":
		n.receipts++
		if st, ok := n.status[q.Params[0].(string)]; ok {
			res = map[string]any{"transactionHash": q.Params[0], "status": st, "blockHash": n.block, "blockNumber": "0x64", "logs": []logEntry{}}
			if p, ok := n.pays[q.Params[0].(string)]; ok && !p.eth {
				res = map[string]any{"transactionHash": q.Params[0], "status": st, "blockHash": n.block, "blockNumber": "0x64", "logs": usdcLogs(p.to, p.units)}
			}
		}
		if m, ok := res.(map[string]any); ok && n.half {
			delete(m, "transactionHash")
			delete(m, "blockHash")
		}
		if m, ok := res.(map[string]any); ok && n.noLogs {
			delete(m, "logs")
		}
	case "eth_getBlockByNumber":
		res = map[string]string{"number": fmt.Sprintf("0x%x", n.final), "hash": "0xf1", "timestamp": fmt.Sprintf("0x%x", time.Now().Unix()-n.age)}
	case "eth_blockNumber":
		res = fmt.Sprintf("0x%x", n.head)
	case "eth_getCode":
		res = "0x"
		if n.code[strings.ToLower(q.Params[0].(string))] {
			res = "0x6001"
		}
	case "eth_getTransactionByHash":
		if t, ok := n.txs[q.Params[0].(string)]; ok {
			res = t
			break
		}
		if p, ok := n.pays[q.Params[0].(string)]; ok && !p.eth {
			res = map[string]string{"hash": q.Params[0].(string), "from": "0x00000000000000000000000000000000000000cc", "nonce": "0x1"}
		} else if ok {
			res = map[string]string{"from": "0x00000000000000000000000000000000000000cc", "nonce": "0x1", "hash": q.Params[0].(string), "to": p.to, "value": fmt.Sprintf("0x%x", p.units*1e9)}
		}
	case "eth_getTransactionCount":
		res = "0x7"
		if q.Params[1] == "pending" && n.waiting {
			res = "0x8"
		}
	}
	json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": res})
}

// failPay: what a transaction sends.
type failPay struct {
	to    string
	units int64
	eth   bool
}

func usdcLogs(to string, units int64) []logEntry {
	pad := "0x000000000000000000000000"
	return []logEntry{{Address: defaultChains[0].Token, Topics: []string{transferSig, pad + testPayTo[2:], pad + strings.ToLower(to[2:])}, Data: fmt.Sprintf("0x%064x", units)}}
}

// pays: transaction n succeeded and sends this.
func (r *failRig) pays(n int, to string, units int64, eth bool) {
	r.chain(n, "0x1")
	for _, x := range []*failNode{r.n1, r.n2} {
		x.set(func() {
			if x.pays == nil {
				x.pays = map[string]failPay{}
			}
			x.pays[failTx(n)] = failPay{to, units, eth}
		})
	}
}

type failRig struct {
	t      *testing.T
	dir    string
	b      *Billing
	n1, n2 *failNode
	admin  *httptest.Server
	alerts string
	args   []string
}

const failTo = "0x1234567890abcdef1234567890abcdef12345678"

func failTx(n int) string { return fmt.Sprintf("0x%064d", n) }

// newFailRig: a gateway with $3 on key k1, a refund of it asked for, and a
// settle whose n-th transfer is failTx(n); cast sees the receipts of n1.
func newFailRig(t *testing.T) *failRig {
	r := &failRig{t: t, dir: t.TempDir()}
	shortConfirm(t)
	r.n1 = &failNode{status: map[string]string{}, block: "0xb1", final: 1000, head: 1100}
	r.n2 = &failNode{status: map[string]string{}, block: "0xb1", final: 1000, head: 1100}
	s1, s2 := httptest.NewServer(r.n1), httptest.NewServer(r.n2)
	t.Cleanup(s1.Close)
	t.Cleanup(s2.Close)
	old := append([]ChainCfg(nil), defaultChains...)
	t.Cleanup(func() { copy(defaultChains, old) })
	for i := range defaultChains {
		defaultChains[i].RPC, defaultChains[i].VerifyRPC = s1.URL, s2.URL
	}
	r.open()
	r.b.mu.Lock()
	r.b.st.Balances["k1"] = 3_000_000
	r.b.mu.Unlock()
	if _, err := r.b.RequestRefund("k1", "ethereum", failTo); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BITLLM_GW_ADMIN_TOKEN", "tok")
	t.Setenv("BITLLM_GW_SETTLE_RPC", "")
	r.alerts = filepath.Join(r.dir, "alerts")
	al := filepath.Join(r.dir, "alert")
	os.WriteFile(al, []byte("#!/bin/sh\necho \"$*\" >> '"+r.alerts+"'\n"), 0o755)
	t.Setenv("BITLLM_GW_ALERT", al)
	cast := filepath.Join(r.dir, "cast")
	os.WriteFile(cast, []byte(fmt.Sprintf(`#!/bin/sh
N=%s/n
n=$(cat "$N" 2>/dev/null || echo 0)
case "$1" in
 gas-price) echo 100000000 ;;
 balance) echo 1000000000000000000 ;;
 call) echo 50000000 ;;
 mktx) echo $((n+1)) > "$N"; echo "0xdead" ;;
 keccak|publish) printf '0x%%064d\n' "$n" ;;
 receipt) cat "%s/receipt.$2" 2>/dev/null || exit 1 ;;
esac
`, r.dir, r.dir)), 0o755)
	r.args = []string{"-data", r.dir, "-wallet", filepath.Join(r.dir, "account.words"), "-cast", cast, "-chain", "ethereum"}
	return r
}

// open starts the gateway's side again from disk, as after a restart.
func (r *failRig) open() {
	b, err := OpenBilling(filepath.Join(r.dir, "billing.json"), testPayTo, append([]ChainCfg(nil), defaultChains...), 1, 0.25, 4)
	if err != nil {
		r.t.Fatal(err)
	}
	testGas(b)
	r.b = b
	if r.admin != nil {
		r.admin.Close()
	}
	r.admin = httptest.NewServer(b.AdminHandler("tok", func(string) bool { return true }))
	r.t.Cleanup(r.admin.Close)
}

// chain sets what cast and both nodes say of a transaction ("" = nothing).
func (r *failRig) chain(n int, status string) {
	os.WriteFile(filepath.Join(r.dir, "receipt."+failTx(n)), []byte(map[string]string{"0x0": "0 (failed)", "0x1": "1 (success)"}[status]), 0o600)
	for _, x := range []*failNode{r.n1, r.n2} {
		x.set(func() { x.status[failTx(n)] = status })
	}
}

func (r *failRig) settle(more ...string) {
	r.t.Helper()
	if err := settleCmd(append(append([]string{"-admin", r.admin.URL}, r.args...), more...)); err != nil {
		r.t.Fatal(err)
	}
}

func (r *failRig) sent() int {
	b, _ := os.ReadFile(filepath.Join(r.dir, "n"))
	n := 0
	fmt.Sscan(string(b), &n)
	return n
}

func (r *failRig) post(path string, body map[string]string) (int, string) {
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", r.admin.URL+path, bytes.NewReader(raw))
	req.Header.Set("X-Admin-Token", "tok")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Error(err)
		return 0, ""
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out)
}

func (r *failRig) refund() Refund {
	r.b.mu.Lock()
	defer r.b.mu.Unlock()
	if len(r.b.st.Refunds) == 0 {
		return Refund{}
	}
	return *r.b.st.Refunds[0]
}

func (r *failRig) alertLines() []string {
	b, _ := os.ReadFile(r.alerts)
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

// A refund whose transfer failed on chain waits for a person: it is reported
// once, sent again only when a person says so, and then marked paid.
func TestFailedRefundIsSentAgainByAPerson(t *testing.T) {
	r := newFailRig(t)
	r.chain(1, "0x0")
	r.settle("-refunds")
	id := r.refund().ID
	for range 3 {
		r.settle("-refunds")
	}
	if r.sent() != 1 || r.refund().PaidTx != "" {
		t.Fatalf("sent %d times, paid %q: want one transfer, not paid", r.sent(), r.refund().PaidTx)
	}
	if a := r.alertLines(); len(a) != 1 || a[0] == "" || strings.Contains(a[0], "0x") || strings.Contains(a[0], "k1") || strings.Contains(a[0], id) {
		t.Fatalf("alerts %q, want one, with no address, key or id", a)
	}
	var wg sync.WaitGroup
	for range 8 { // clicked again and again
		wg.Add(1)
		go func() { defer wg.Done(); r.post("/admin/refunds/retry", map[string]string{"id": id, "tx": failTx(1)}) }()
	}
	wg.Wait()
	r.open()
	r.chain(2, "0x1")
	r.settle("-refunds")
	r.settle("-refunds")
	if r.sent() != 2 || r.refund().PaidTx != failTx(2) {
		t.Fatalf("sent %d times, paid by %q: want one more transfer that pays it", r.sent(), r.refund().PaidTx)
	}
	for _, p := range []string{"retry", "cancel"} { // a late click changes nothing
		if code, _ := r.post("/admin/refunds/"+p, map[string]string{"id": id, "tx": failTx(1)}); code == 200 {
			t.Fatalf("%s accepted after the refund was paid", p)
		}
	}
	r.settle("-refunds")
	if r.sent() != 2 || r.b.Balance("k1") != 0 {
		t.Fatalf("sent %d, balance %d", r.sent(), r.b.Balance("k1"))
	}
}

// Or a person cancels it: the money is back on the key once, nothing is sent.
func TestFailedRefundIsCancelledOnce(t *testing.T) {
	r := newFailRig(t)
	r.chain(1, "0x0")
	r.settle("-refunds")
	id := r.refund().ID
	var wg sync.WaitGroup
	ok := make(chan bool, 16)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, _ := r.post("/admin/refunds/cancel", map[string]string{"id": id})
			ok <- code == 200
		}()
	}
	wg.Wait()
	close(ok)
	n := 0
	for v := range ok {
		if v {
			n++
		}
	}
	if n != 1 || r.b.Balance("k1") != 3_000_000 {
		t.Fatalf("cancelled %d times, balance %d", n, r.b.Balance("k1"))
	}
	if code, _ := r.post("/admin/refunds/retry", map[string]string{"id": id, "tx": failTx(1)}); code == 200 {
		t.Fatal("a cancelled refund can be sent again")
	}
	r.open()
	r.settle("-refunds")
	if r.sent() != 1 || r.b.Balance("k1") != 3_000_000 {
		t.Fatalf("sent %d, balance %d", r.sent(), r.b.Balance("k1"))
	}
}

// Both at the same moment: the buyer gets the money one way only.
func TestFailedRefundRetryAndCancelTogether(t *testing.T) {
	for range 12 {
		r := newFailRig(t)
		r.chain(1, "0x0")
		r.settle("-refunds")
		r.chain(2, "0x1")
		id := r.refund().ID
		var wg sync.WaitGroup
		for _, f := range []func(){
			func() { r.post("/admin/refunds/retry", map[string]string{"id": id, "tx": failTx(1)}) },
			func() { r.post("/admin/refunds/cancel", map[string]string{"id": id}) },
			func() { settleCmd(append([]string{"-admin", r.admin.URL, "-refunds"}, r.args...)) },
		} {
			wg.Add(1)
			go func() { defer wg.Done(); f() }()
		}
		wg.Wait()
		r.settle("-refunds")
		back, paid := r.b.Balance("k1") > 0, r.sent() == 2
		if back == paid || r.sent() > 2 {
			t.Fatalf("back on the key %v, sent again %v (%d transfers): want exactly one", back, paid, r.sent())
		}
	}
}

// Anything but a plain, final failure that both nodes show keeps it sending.
func TestFailedRefundNeedsCertainty(t *testing.T) {
	for name, change := range map[string]func(r *failRig){
		"no receipt":                 func(r *failRig) { r.n1.status, r.n2.status = nil, nil },
		"second node has no receipt": func(r *failRig) { r.n2.status = nil },
		"first node has no receipt":  func(r *failRig) { r.n1.status = nil },
		"second node says it paid":   func(r *failRig) { r.n2.status[failTx(1)] = "0x1" },
		"first node says it paid":    func(r *failRig) { r.n1.status[failTx(1)] = "0x1" },
		"empty status":               func(r *failRig) { r.n1.status[failTx(1)], r.n2.status[failTx(1)] = "", "" },
		"other blocks":               func(r *failRig) { r.n2.block = "0xb2" },
		"not final yet":              func(r *failRig) { r.n1.final, r.n2.final = 99, 99 },
		"not final on the second":    func(r *failRig) { r.n2.final = 99 },
		"first node down":            func(r *failRig) { r.n1.down = true },
		"second node down":           func(r *failRig) { r.n2.down = true },
	} {
		t.Run(name, func(t *testing.T) {
			r := newFailRig(t)
			r.chain(1, "0x0")
			r.n1.set(func() { r.n2.set(func() { change(r) }) })
			r.settle("-refunds")
			r.settle("-refunds")
			id := r.refund().ID
			for _, p := range []string{"retry", "cancel"} {
				if code, msg := r.post("/admin/refunds/"+p, map[string]string{"id": id, "tx": failTx(1)}); code != 409 {
					t.Errorf("%s: %d %s, want 409", p, code, msg)
				}
			}
			r.settle("-refunds")
			if a := r.alertLines(); a[0] != "" {
				t.Errorf("alert %q", a)
			}
			if r.sent() != 1 || r.b.Balance("k1") != 0 || r.refund().PaidTx != "" {
				t.Errorf("sent %d, balance %d, paid %q", r.sent(), r.b.Balance("k1"), r.refund().PaidTx)
			}
		})
	}
}

// The chain is looked at again before a refund set to be sent again is cancelled.
func TestCancelLooksAgainAfterRetry(t *testing.T) {
	r := newFailRig(t)
	r.chain(1, "0x0")
	r.settle("-refunds")
	id := r.refund().ID
	if code, msg := r.post("/admin/refunds/retry", map[string]string{"id": id, "tx": failTx(1)}); code != 200 {
		t.Fatal(code, msg)
	}
	r.n2.set(func() { r.n2.down = true })
	if code, _ := r.post("/admin/refunds/cancel", map[string]string{"id": id}); code != 409 {
		t.Fatal("cancelled without a look at the chain")
	}
	r.n2.set(func() { r.n2.down = false })
	if code, msg := r.post("/admin/refunds/cancel", map[string]string{"id": id}); code != 200 || r.b.Balance("k1") != 3_000_000 {
		t.Fatal(code, msg, r.b.Balance("k1"))
	}
	r.settle("-refunds")
	if r.sent() != 1 {
		t.Fatalf("sent %d", r.sent())
	}
}

// What is on disk stays what an older binary reads as "may have gone out":
// it neither sends it again nor counts it as paid.
func TestFailedRefundKeepsTheOldRecord(t *testing.T) {
	r := newFailRig(t)
	r.chain(1, "0x0")
	r.settle("-refunds")
	r.settle("-refunds")
	j, err := readJournal(r.dir)
	if err != nil {
		t.Fatal(err)
	}
	if e := j["refund:"+r.refund().ID]; e.Stage != "broadcast" || e.Tx != failTx(1) {
		t.Fatalf("journal %+v", e)
	}
}

func (r *failRig) work() {
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.URL.Path == "/audits" {
			json.NewEncoder(w).Encode(map[string]any{"enabled": true, "peers": []any{}})
			return
		}
		json.NewEncoder(w).Encode([]any{map[string]any{"owner": failTo, "nodes": []any{map[string]any{"node": "P"}}}})
	}))
	r.t.Cleanup(node.Close)
	spec := filepath.Join(r.dir, "pool.json")
	os.WriteFile(spec, []byte(`{"name":"t","models":{"m":{"verify":"trusted","pay_usd_per_m":{"fast":{"out":4},"economy":{"out":2}}}}}`), 0o600)
	wl, _ := OpenWorkLog(filepath.Join(r.dir, "work.jsonl"))
	wl.Add(Work{TS: time.Now().UTC().AddDate(0, 0, -3), Model: "m", Provider: "P", Out: 1_000_000})
	wl.Close()
	r.args = append(r.args, "-spec", spec, "-node", node.URL)
}

// A provider's payout that failed on chain: a person can have it sent again,
// once, and there is no way to put it on a key.
func TestFailedPayoutIsSentAgainByAPerson(t *testing.T) {
	r := newFailRig(t)
	r.b.mu.Lock()
	r.b.st.Refunds = nil
	r.b.saveLocked()
	r.b.mu.Unlock()
	r.work()
	r.chain(1, "0x0")
	r.settle("-payouts")
	r.settle("-payouts")
	r.settle("-refunds") // the hourly run sees it too
	if r.sent() != 1 {
		t.Fatalf("sent %d", r.sent())
	}
	if a := r.alertLines(); len(a) != 1 || a[0] == "" || strings.Contains(a[0], "0x") {
		t.Fatalf("alerts %q, want one with no address", a)
	}
	id := time.Now().UTC().Format(time.DateOnly) + ":" + failTo
	if code, _ := r.post("/admin/payouts/cancel", map[string]string{"id": id}); code != 404 {
		t.Fatalf("payout cancel: %d", code)
	}
	r.n2.set(func() { r.n2.down = true })
	if code, _ := r.post("/admin/payouts/retry", map[string]string{"id": id, "tx": failTx(1)}); code != 409 {
		t.Fatalf("payout retry with one node down: %d", code)
	}
	r.n2.set(func() { r.n2.down = false })
	for range 3 {
		if code, msg := r.post("/admin/payouts/retry", map[string]string{"id": id, "tx": failTx(1)}); code != 200 {
			t.Fatal(code, msg)
		}
	}
	r.chain(2, "0x1")
	var wg sync.WaitGroup
	for range 4 { // two payout runs at once
		wg.Add(1)
		go func() {
			defer wg.Done()
			settleCmd(append([]string{"-admin", r.admin.URL, "-payouts"}, r.args...))
		}()
	}
	wg.Wait()
	if code, _ := r.post("/admin/payouts/retry", map[string]string{"id": id, "tx": failTx(1)}); code == 200 {
		t.Fatal("a late click counts again")
	}
	r.settle("-payouts")
	l, _ := loadLedger(filepath.Join(r.dir, "payouts-ledger.json"))
	paid := 0
	for _, x := range l.Runs {
		for _, tx := range x.Txs {
			if tx != failTx(2) {
				t.Fatalf("ledger names %s", tx)
			}
			paid++
		}
	}
	if r.sent() != 2 || paid != 1 {
		t.Fatalf("sent %d, in the ledger %d", r.sent(), paid)
	}
}

func TestFailedMarkPaidNotSaved(t *testing.T) {
	r := newFailRig(t)
	r.chain(1, "0x0")
	r.settle("-refunds")
	id := r.refund().ID
	r.post("/admin/refunds/retry", map[string]string{"id": id, "tx": failTx(1)})
	r.post("/admin/refunds/hand", map[string]string{"id": id})
	r.pays(77, failTo, 3_000_000, false)
	good := r.b.path
	r.b.mu.Lock()
	r.b.path = filepath.Join(r.dir, "nodir", "billing.json")
	r.b.mu.Unlock()
	code, msg := r.post("/admin/refunds/paid", map[string]string{"id": id, "tx": failTx(77)}) // paid by hand
	r.b.path = good
	r.open()
	r.chain(2, "0x1")
	r.settle("-refunds")
	if code == 200 && r.sent() == 2 {
		t.Fatalf("answered %d %s, then paid again after a restart", code, msg)
	}
}

func TestFailedMarkPaidWithFailedTx(t *testing.T) {
	r := newFailRig(t)
	r.chain(1, "0x0")
	r.settle("-refunds")
	if code, _ := r.post("/admin/refunds/paid", map[string]string{"id": r.refund().ID, "tx": failTx(1)}); code == 200 {
		t.Fatalf("refund counts as paid by %s, which failed on chain", r.refund().PaidTx)
	}
}

func TestFailedToldOnceWhenNoteCannotBeWritten(t *testing.T) {
	r := newFailRig(t)
	r.chain(1, "0x0")
	r.settle("-refunds")
	os.Mkdir(failedPath(r.dir), 0o700)
	for range 3 {
		r.settle("-refunds")
	}
	if a := r.alertLines(); len(a) != 1 {
		t.Fatalf("told %d times", len(a))
	}
}

func TestFailedListShowsFailedWhenAlertBroken(t *testing.T) {
	r := newFailRig(t)
	t.Setenv("BITLLM_GW_ALERT", "/bin/false")
	r.chain(1, "0x0")
	r.settle("-refunds")
	r.settle("-refunds")
	req, _ := http.NewRequest("GET", r.admin.URL+"/admin/refunds", nil)
	req.Header.Set("X-Admin-Token", "tok")
	resp, _ := http.DefaultClient.Do(req)
	var open []Refund
	json.NewDecoder(resp.Body).Decode(&open)
	if len(open) != 1 || !open[0].Failed {
		t.Fatalf("list does not show failed_on_chain: %+v", open)
	}
}

func TestFailedLeakedKeyRetry(t *testing.T) {
	r := newFailRig(t)
	r.chain(1, "0x0")
	r.settle("-refunds")
	r.b.KeysPath = filepath.Join(r.dir, "nokeys.json") // no key is known: all held
	id := r.refund().ID
	code, m := r.post("/admin/refunds/retry", map[string]string{"id": id, "tx": failTx(1)})
	r.settle("-refunds")
	if r.sent() != 1 {
		t.Fatal("a held refund was sent")
	}
	if code == 200 && strings.Contains(m, "sends it again") {
		t.Errorf("held refund, but the answer is %q", m)
	}
}

func TestFailedOldPayoutsDelayRefunds(t *testing.T) {
	r := newFailRig(t)
	for d := 1; d <= 2; d++ {
		appendJournal(r.dir, journalEntry{Kind: "payout", ID: fmt.Sprintf("2026-10-0%d:%s", d, failTo), To: failTo, Units: 1, Chain: "ethereum", Stage: "broadcast", Tx: failTx(50 + d)})
	}
	writeJSONAtomic(filepath.Join(r.dir, "payouts-ledger.json"), &Ledger{Runs: []LedgerRun{{Txs: map[string]string{"a": failTx(51), "b": failTx(52)}}}})
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		b, _ := io.ReadAll(q.Body)
		if bytes.Contains(b, []byte(failTx(51))) || bytes.Contains(b, []byte(failTx(52))) {
			time.Sleep(9 * time.Second)
		}
		q.Body = io.NopCloser(bytes.NewReader(b))
		r.n1.ServeHTTP(w, q)
	}))
	defer hang.Close()
	for i := range defaultChains {
		defaultChains[i].RPC = hang.URL
	}
	r.chain(1, "0x1")
	t0 := time.Now()
	r.settle("-refunds")
	if d := time.Since(t0); d > 5*time.Second {
		t.Fatalf("the refund waited %v for two payouts that are in the ledger", d)
	}
}

func TestFailedSlowRPCAnswerReachesThePerson(t *testing.T) {
	r := newFailRig(t)
	r.chain(1, "0x0")
	r.settle("-refunds")
	id := r.refund().ID
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		time.Sleep(2800 * time.Millisecond)
		r.n1.ServeHTTP(w, q)
	}))
	defer slow.Close()
	c := r.b.chains["ethereum"]
	c.RPC, c.VerifyRPC = slow.URL, slow.URL
	r.b.chains["ethereum"] = c
	srv := httptest.NewUnstartedServer(r.b.AdminHandler("tok", func(string) bool { return true }))
	srv.Config.ReadTimeout, srv.Config.WriteTimeout = 10*time.Second, 10*time.Second // main.go:326
	srv.Start()
	defer srv.Close()
	req, _ := http.NewRequest("POST", srv.URL+"/admin/refunds/cancel", strings.NewReader(`{"id":"`+id+`"}`))
	req.Header.Set("X-Admin-Token", "tok")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	time.Sleep(3 * time.Second)
	if err != nil {
		t.Fatalf("the person saw %v; balance now %d", err, r.b.Balance("k1"))
	}
	resp.Body.Close()
}

// settleEarly: a refund run while the failed transfer's block is not final.
func (r *failRig) settleEarly() {
	for _, n := range []*failNode{r.n1, r.n2} {
		n.set(func() { n.final = 99 })
	}
	r.settle("-refunds")
	for _, n := range []*failNode{r.n1, r.n2} {
		n.set(func() { n.final = 1000 })
	}
}

func TestFailedMarkPaidWithFirstFailedTx(t *testing.T) {
	r := newFailRig(t)
	r.chain(1, "0x0")
	r.settle("-refunds")
	id := r.refund().ID
	r.post("/admin/refunds/retry", map[string]string{"id": id, "tx": failTx(1)})
	r.chain(2, "0x0")
	r.settle("-refunds")
	if code, _ := r.post("/admin/refunds/paid", map[string]string{"id": id, "tx": failTx(1)}); code == 200 {
		t.Fatalf("counts as paid by %s; both transfers failed", r.refund().PaidTx)
	}
}

func TestFailedMarkPaidFailedTxRPCDown(t *testing.T) {
	r := newFailRig(t)
	r.chain(1, "0x0")
	r.settle("-refunds")
	r.n2.set(func() { r.n2.down = true })
	if code, _ := r.post("/admin/refunds/paid", map[string]string{"id": r.refund().ID, "tx": failTx(1)}); code == 200 {
		t.Fatalf("counts as paid by %s though the chain could not be asked", r.refund().PaidTx)
	}
}

func TestFailedMarkPaidFailedTxWithSpace(t *testing.T) {
	r := newFailRig(t)
	r.chain(1, "0x0")
	r.settle("-refunds")
	if code, _ := r.post("/admin/refunds/paid", map[string]string{"id": r.refund().ID, "tx": failTx(1) + " "}); code == 200 {
		t.Fatalf("counts as paid by %q", r.refund().PaidTx)
	}
}

func TestFailedOneWrongAnswerBlocksAllRefunds(t *testing.T) {
	r := newFailRig(t)
	r.chain(1, "0x0")
	r.settle("-refunds")
	f := filepath.Join(r.dir, "receipt."+failTx(1))
	os.WriteFile(f, []byte("true"), 0o600)
	run := func() error { return settleCmd(append([]string{"-admin", r.admin.URL, "-refunds"}, r.args...)) }
	run()
	os.WriteFile(f, []byte("false"), 0o600)
	r.b.mu.Lock()
	r.b.st.Balances["k2"] = 3_000_000
	r.b.mu.Unlock()
	if _, err := r.b.RequestRefund("k2", "ethereum", failTo); err != nil {
		t.Fatal(err)
	}
	r.chain(2, "0x1")
	run()
	err := run()
	id := r.b.st.Refunds[0].ID
	c, m := r.post("/admin/refunds/cancel", map[string]string{"id": id})
	if r.sent() != 2 || c != 200 {
		t.Fatalf("run ends with %v; transfers sent %d, so the other key's refund never goes out; cancel: %d %s", err, r.sent(), c, m)
	}
}

func TestFailedMarkPaidBlankTx(t *testing.T) {
	r := newFailRig(t)
	id := r.refund().ID
	code, msg := r.post("/admin/refunds/paid", map[string]string{"id": id, "tx": " "})
	r.chain(1, "0x1")
	r.settle("-refunds")
	if code == 200 && r.sent() == 1 {
		t.Fatalf("answered %q, then settle paid it", strings.TrimSpace(msg))
	}
}

func TestFailedMarkPaidFailedTxNotNoted(t *testing.T) {
	r := newFailRig(t)
	r.chain(1, "0x0")
	r.settleEarly()
	id := r.refund().ID
	r.post("/admin/refunds/retry", map[string]string{"id": id, "tx": failTx(1)})
	p := filepath.Join(r.dir, "cast")
	b, _ := os.ReadFile(p)
	os.WriteFile(p, []byte(strings.Replace(string(b), " mktx) ", " mktx) exit 1; ", 1)), 0o755)
	r.settle("-refunds")
	if c, _ := r.post("/admin/refunds/paid", map[string]string{"id": id, "tx": failTx(1)}); c == 200 {
		t.Fatalf("counts as paid by %s, which failed", r.refund().PaidTx)
	}
}

func TestFailedSlowTransferJamsTheNext(t *testing.T) {
	r := newFailRig(t)
	for i := 2; i <= 4; i++ {
		k := fmt.Sprint("k", i)
		r.b.mu.Lock()
		r.b.st.Balances[k] = 3_000_000
		r.b.mu.Unlock()
		if _, err := r.b.RequestRefund(k, "ethereum", failTo); err != nil {
			t.Fatal(err)
		}
	}
	for n := 1; n <= 4; n++ {
		r.chain(n, "0x1")
		os.Remove(filepath.Join(r.dir, "receipt."+failTx(n)))
	}
	os.WriteFile(filepath.Join(r.dir, "cast"), []byte(`#!/bin/sh
cd '`+r.dir+`'
n=$(cat n 2>/dev/null || echo 0); m=$(cat mined 2>/dev/null || echo 0)
case "$1" in
 gas-price) echo 100000000 ;;
 balance) echo 1000000000000000000 ;;
 call) echo 50000000 ;;
 mktx) echo $((n+1)) > n; echo $m > nonce.$((n+1)); echo 0xdead ;;
 keccak) printf '0x%064d\n' $n ;;
 publish) k=$(cat nonce.$n); [ -e used.$k ] && { echo "replacement transaction underpriced" >&2; exit 1; }
   touch used.$k; t=$(printf '0x%064d' $n); echo $t; [ $n = 1 ] || { echo true > receipt.$t; echo $((k+1)) > mined; } ;;
 receipt) while [ ! -e receipt.$2 ]; do sleep 0.05; done; cat receipt.$2 ;;
esac
`), 0o755)
	time.AfterFunc(2500*time.Millisecond, func() {
		os.WriteFile(filepath.Join(r.dir, "mined"), []byte("1"), 0o600)
		os.WriteFile(filepath.Join(r.dir, "receipt."+failTx(1)), []byte("true"), 0o600)
	})
	r.settle("-refunds")
	time.Sleep(3 * time.Second)
	for range 3 {
		r.settle("-refunds")
	}
	j, _ := readJournal(r.dir)
	stuck := 0
	for _, rf := range r.b.st.Refunds {
		if rf.PaidTx == "" {
			stuck++
			t.Logf("refund of %s: %s, never on chain, cannot be sent again or cancelled", rf.Key, j["refund:"+rf.ID].Stage)
		}
	}
	if stuck > 0 {
		t.Fatalf("%d of 4 refunds are stuck for good", stuck)
	}
}
