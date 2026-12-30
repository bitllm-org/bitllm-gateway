package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Regression tests for the 2026-12-18 money-path audit.

const secApprovalSig = "0x8c5be1e5ebec7d5bd14f71427d1e84f3dd0314c0f7b2291e5b200ac8c7c3b925"

// secFake: the primary RPC returns whatever logs are set (it may lie); the
// verify RPC finds receipts by case-insensitive hash, as geth does, holding
// the log that is really on chain.
type secFake struct {
	head uint64
	logs []map[string]any
	real map[string]map[string]any // lowercase tx -> on-chain log
}

func (f *secFake) serve(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Method string            `json:"method"`
		Params []json.RawMessage `json:"params"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	var res any
	switch req.Method {
	case "eth_getTransactionReceipt":
		var tx string
		json.Unmarshal(req.Params[0], &tx)
		if l, ok := f.real[strings.ToLower(tx)]; ok {
			res = map[string]any{"status": "0x1", "blockNumber": l["blockNumber"], "logs": []any{l}}
		}
	case "eth_getBlockByNumber":
		res = map[string]any{"timestamp": fmt.Sprintf("0x%x", time.Now().Unix())}
	case "eth_blockNumber":
		res = fmt.Sprintf("0x%x", f.head)
	case "eth_getLogs":
		res = f.logs
	}
	json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": res})
}

func secSetup(t *testing.T) (*Billing, *secFake, ChainCfg) {
	f := &secFake{head: 1000, real: map[string]map[string]any{}}
	p := httptest.NewServer(http.HandlerFunc(f.serve))
	v := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(p.Close)
	t.Cleanup(v.Close)
	c := ChainCfg{Name: "base", RPC: p.URL, VerifyRPC: v.URL, Token: "0xtoken", Symbol: "USDC", Confirmations: 5, Overlap: 50}
	b, err := OpenBilling(filepath.Join(t.TempDir(), "billing.json"), testPayTo, []ChainCfg{c}, 1, 0.25, 4)
	if err != nil {
		t.Fatal(err)
	}
	return b, f, b.chains["base"]
}

func secLog(sig, tx string, blk uint64, units int64) map[string]any {
	return map[string]any{
		"address": "0xtoken", "blockNumber": fmt.Sprintf("0x%x", blk), "transactionHash": tx, "logIndex": "0x0",
		"topics": []string{sig, "0x000000000000000000000000" + strings.Repeat("ab", 20), "0x000000000000000000000000" + testPayTo[2:]},
		"data":   fmt.Sprintf("0x%064x", units),
	}
}

// USDC.approve(pool, X) leaves a real log shaped like a Transfer to the pool
// but moves nothing. A lying primary RPC returning it must not mint balance.
func TestSecApprovalDoesNotMint(t *testing.T) {
	b, f, c := secSetup(t)
	inv, _ := b.NewInvoice("attacker", "base", 100, "")
	l := secLog(secApprovalSig, "0xaaaa", f.head-10, inv.Units)
	f.real["0xaaaa"], f.logs = l, []map[string]any{l}
	b.scan(context.Background(), c)
	if got := b.Balance("attacker"); got != 0 {
		t.Fatalf("an Approval log credited %d micro-USD", got)
	}
}

// One real Transfer replayed with its hash in other letter case pays once.
func TestSecHashCaseReplayPaysOnce(t *testing.T) {
	b, f, c := secSetup(t)
	inv, _ := b.NewInvoice("attacker", "base", 10, "")
	l := secLog(transferSig, "0xabcdef", f.head-10, inv.Units)
	f.real["0xabcdef"], f.logs = l, []map[string]any{l}
	b.scan(context.Background(), c)
	if b.Balance("attacker") != inv.Units {
		t.Fatalf("genuine payment not credited: %d", b.Balance("attacker"))
	}
	b.mu.Lock()
	b.st.Invoices = append(b.st.Invoices, &Invoice{ID: "x", Key: "attacker2", Chain: "base", Units: inv.Units, Created: time.Now().Add(-time.Minute), Expires: time.Now().Add(time.Hour)})
	b.mu.Unlock()
	l2 := secLog(transferSig, "0xABCDEF", f.head-10, inv.Units)
	f.logs = []map[string]any{l2}
	f.head += 5
	b.scan(context.Background(), c)
	if got := b.Balance("attacker2"); got != 0 {
		t.Fatalf("one transfer paid a second invoice: %d", got)
	}
}

// A malformed log from the primary RPC (short sender topic) neither credits
// nor crashes the watcher.
func TestSecShortTopicNoPanic(t *testing.T) {
	b, f, c := secSetup(t)
	inv, _ := b.NewInvoice("k", "base", 10, "")
	l := secLog(transferSig, "0xbbbb", f.head-10, inv.Units)
	l["topics"] = []string{transferSig, "0x01", "0x000000000000000000000000" + testPayTo[2:]}
	f.real["0xbbbb"], f.logs = l, []map[string]any{l}
	b.scan(context.Background(), c)
	if got := b.Balance("k"); got != 0 {
		t.Fatalf("malformed log credited %d", got)
	}
}

// secCast writes a fake cast that logs its arguments and answers mktx,
// keccak, publish and receipt; publish fails when failPublish is set, mktx
// when failSign is.
func secCast(t *testing.T, failSign, failPublish bool) (*settleCfg, string) {
	dir := t.TempDir()
	args := filepath.Join(dir, "args")
	cast := filepath.Join(dir, "cast")
	hash := "0x" + strings.Repeat("a", 64)
	sign, pub := "echo 0xf86b01", "echo "+hash
	if failSign {
		sign = "echo 'no RPC' >&2; exit 1"
	}
	if failPublish {
		pub = "echo 'timeout' >&2; exit 1"
	}
	script := "#!/bin/sh\necho \"$@\" >> " + args + "\ncase \"$1\" in\n mktx) " + sign + ";;\n keccak) echo " + hash + ";;\n publish) " + pub + ";;\n receipt) echo 1;;\nesac\n"
	if err := os.WriteFile(cast, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "address"), []byte(testPayTo), 0o600)
	return &settleCfg{data: dir, cast: cast, mnemonic: filepath.Join(dir, "account.words")}, args
}

func secCalls(t *testing.T, args, verb string) []string {
	raw, _ := os.ReadFile(args)
	var out []string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, verb+" ") {
			out = append(out, line)
		}
	}
	return out
}

var secChain = ChainCfg{Name: "ethereum", RPC: "http://127.0.0.1:1", Token: "0xtoken"}

// Every transfer settle signs carries a fixed gas limit, so a recipient
// contract cannot make the pool pay for gas it burns.
func TestSecSendHasGasLimit(t *testing.T) {
	chain := secChain
	chain.VerifyRPC = bothShowPaid(t)
	chain.RPC = chain.VerifyRPC
	c, args := secCast(t, false, false)
	for _, eth := range []bool{true, false} {
		if _, _, err := c.send(chain, "0x"+strings.Repeat("cd", 20), 1000, eth); err != nil {
			t.Fatalf("eth=%v: %v", eth, err)
		}
	}
	mk := secCalls(t, args, "mktx")
	if len(mk) != 2 {
		t.Fatalf("mktx calls: %q", mk)
	}
	if !strings.Contains(mk[0], "--gas-limit 21000") {
		t.Errorf("ETH transfer without a 21000 gas limit: %s", mk[0])
	}
	if !strings.Contains(mk[1], fmt.Sprintf("--gas-limit %d", sendGasUSDC)) {
		t.Errorf("USDC transfer without a gas limit: %s", mk[1])
	}
}

// Once a signed transfer was handed to publish, a failure is never "nothing
// sent": settle would sign a new one and pay twice. A failure while signing
// is.
func TestSecPublishFailureIsBroadcast(t *testing.T) {
	chain := secChain
	chain.VerifyRPC = bothShowPaid(t)
	chain.RPC = chain.VerifyRPC
	c, _ := secCast(t, false, true)
	tx, broadcast, err := c.send(chain, "0x"+strings.Repeat("cd", 20), 1000, false)
	if err == nil || !broadcast || tx != "0x"+strings.Repeat("a", 64) {
		t.Fatalf("publish failure: tx %q broadcast %v err %v", tx, broadcast, err)
	}
	c, args := secCast(t, true, false)
	tx, broadcast, err = c.send(chain, "0x"+strings.Repeat("cd", 20), 1000, false)
	if err == nil || broadcast || tx != "" || len(secCalls(t, args, "publish")) != 0 {
		t.Fatalf("sign failure: tx %q broadcast %v err %v", tx, broadcast, err)
	}
}

// A key with nothing to refund gets its answer without the gateway reading
// gas from the public RPCs.
func TestSecRefundEmptyNoRPC(t *testing.T) {
	b, _ := newTestBilling(t, t.TempDir())
	calls := 0
	b.GasPriceFn = func(ChainCfg) (float64, error) { calls++; return 0.1, nil }
	for range 5 {
		if _, err := b.RequestRefund("nobody", "base", "0x"+strings.Repeat("cd", 20)); err == nil {
			t.Fatal("refunded an empty key")
		}
	}
	if calls != 0 {
		t.Fatalf("read gas %d times for an empty key", calls)
	}
}

// A refund that cannot be saved is undone: otherwise a crash after settle
// pays it leaves the balance to be refunded again.
func TestSecRefundSaveFailureRollsBack(t *testing.T) {
	dir := t.TempDir()
	b, _ := newTestBilling(t, dir)
	b.mu.Lock()
	b.st.Balances["k"] = 5_000_000
	b.mu.Unlock()
	b.path = filepath.Join(dir, "missing-dir", "billing.json") // writes fail
	if _, err := b.RequestRefund("k", "base", "0x"+strings.Repeat("cd", 20)); err == nil {
		t.Fatal("refund reported as made though it was not saved")
	}
	if got := b.Balance("k"); got != 5_000_000 || len(b.st.Refunds) != 0 {
		t.Fatalf("after a failed save: balance %d, refunds %d", got, len(b.st.Refunds))
	}
}

// The block time that decides which invoice a transfer may pay comes from
// the second RPC, not the one that returned the log.
func TestSecBlockTimeFromVerifyRPC(t *testing.T) {
	var asked []string
	mk := func(name string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct{ Method string }
			json.NewDecoder(r.Body).Decode(&req)
			if req.Method == "eth_getBlockByNumber" {
				asked = append(asked, name)
			}
			json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"timestamp": "0x10"}})
		}))
	}
	p, v := mk("primary"), mk("verify")
	defer p.Close()
	defer v.Close()
	b, _ := newTestBilling(t, t.TempDir())
	b.blockTime(context.Background(), ChainCfg{RPC: p.URL, VerifyRPC: v.URL}, 5)
	if len(asked) != 1 || asked[0] != "verify" {
		t.Fatalf("block time asked of %v", asked)
	}
}

// Each key gets its own cache_salt; whatever salt a buyer sends, in any
// letter case, is replaced.
func TestSecCacheSaltPerKey(t *testing.T) {
	g := &Gateway{}
	g.saltKey[0] = 1
	a, b := g.cacheSalt("k_a"), g.cacheSalt("k_b")
	if a == b || len(a) != 32 || g.cacheSalt("k_a") != a {
		t.Fatalf("salts %q %q", a, b)
	}
	out := setCacheSalt([]byte(`{"model":"m","cache_salt":"victim","Cache_Salt":"x"}`), a)
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatal(err)
	}
	if m["cache_salt"] != a || len(m) != 2 {
		t.Fatalf("body %s", out)
	}
}
