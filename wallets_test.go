package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testSnapBlock = 26531541

// balanceNode answers eth_getBalance: snap at the snapshot block, now at any other.
type balanceNode struct {
	snap, now map[string]*big.Int
	calls     atomic.Int64
	down      atomic.Bool
}

func (b *balanceNode) serve(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.calls.Add(1)
		var req struct {
			Method string
			Params []any
		}
		json.NewDecoder(r.Body).Decode(&req)
		if b.down.Load() {
			io.WriteString(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32005,"message":"rate limit exceeded"}}`)
			return
		}
		if req.Method == "eth_call" { // a plain wallet has no code: EIP-1271 says no
			io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":"0x"}`)
			return
		}
		if req.Method != "eth_getBalance" || len(req.Params) != 2 {
			io.WriteString(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"no"}}`)
			return
		}
		m := b.now
		if req.Params[1] == fmt.Sprintf("0x%x", testSnapBlock) {
			m = b.snap
		}
		v := m[req.Params[0].(string)]
		if v == nil {
			v = new(big.Int)
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":"0x%x"}`, v)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func wei(eth string) *big.Int {
	r, _ := new(big.Rat).SetString(eth)
	return new(big.Int).Div(r.Mul(r, new(big.Rat).SetInt64(1e18)).Num(), r.Denom())
}

type walletRig struct {
	*stakerRig
	w    *Wallets
	bal  *balanceNode
	eth  *ethHolders
	addr map[int64]string
}

// newWalletRig: stakers are the private keys in stakers, holders maps a
// private key to its balance at the snapshot and now.
func newWalletRig(t *testing.T, stakers []int64, holders map[int64][2]string) *walletRig {
	t.Helper()
	r := &walletRig{stakerRig: newStakerRig(t, append([]int64{98}, stakers...)...), bal: &balanceNode{snap: map[string]*big.Int{}, now: map[string]*big.Int{}}, addr: map[int64]string{}}
	for d, b := range holders {
		a, _ := signAs(d, "")
		r.addr[d] = a
		r.bal.snap[a], r.bal.now[a] = wei(b[0]), wei(b[1])
	}
	for _, d := range stakers {
		r.addr[d], _ = signAs(d, "")
	}
	nodes := &ethNodes{RPC: r.bal.serve(t), client: http.DefaultClient}
	var err error
	r.eth, err = newEthHolders(nodes, testSnapBlock, time.Date(2026, 11, 30, 23, 59, 59, 0, time.UTC), "0.1")
	if err != nil {
		t.Fatal(err)
	}
	r.w, err = OpenWallets(r.dir, r.eth)
	if err != nil {
		t.Fatal(err)
	}
	r.w.now = func() time.Time { return r.now }
	r.w.funnel, _ = OpenFunnel(filepath.Join(r.dir, "funnel.json"))
	r.w.Daily, r.w.Concurrent, r.w.Model, r.w.stakers, r.w.Origin = 500, 2, "ring", r.s, "https://bitllm.org"
	r.g.wallets = r.w
	return r
}

func (r *walletRig) wget(d int64) (int, map[string]any) {
	return r.ask("GET", "/wallets?address="+r.addr[d], nil)
}

func (r *walletRig) wpost(d int64, issued, sig string) (int, map[string]any) {
	return r.ask("POST", "/wallets", map[string]string{"address": r.addr[d], "issued": issued, "signature": sig})
}

// wclaim does the whole flow as the page does.
func (r *walletRig) wclaim(d int64) (int, map[string]any) {
	r.t.Helper()
	code, m := r.wget(d)
	if code != 200 || m["eligible"] != true {
		return code, m
	}
	_, sig := signAs(d, m["message"].(string))
	return r.wpost(d, m["issued"].(string), sig)
}

func (r *walletRig) key(id string) *Key {
	r.t.Helper()
	kf, err := readKeyFile(r.s.keysPath)
	if err != nil {
		r.t.Fatal(err)
	}
	for _, k := range kf.Keys {
		if k.ID == id {
			return k
		}
	}
	r.t.Fatalf("no key %s", id)
	return nil
}

func TestWalletEligibility(t *testing.T) {
	r := newWalletRig(t, nil, map[int64][2]string{
		21: {"0.1", "0"},                   // exactly enough at the snapshot, spent since
		22: {"0.099999999999999999", "50"}, // one wei short then, rich now
		23: {"0", "1"},                     // funded after the snapshot
		24: {"3", "3"},
	})
	for d, want := range map[int64]bool{21: true, 22: false, 23: false, 24: true} {
		code, m := r.wget(d)
		if code != 200 || m["eligible"] != want {
			t.Errorf("%d: %d %v, want eligible=%v", d, code, m, want)
		}
		if want && !strings.Contains(m["message"].(string), "not a transaction and approves nothing") {
			t.Errorf("message: %v", m["message"])
		}
		if !want && (m["message"] != nil || !strings.Contains(m["reason"].(string), "26531541")) {
			t.Errorf("%d: %v", d, m)
		}
	}
	// A claim that skips the lookup is checked all the same.
	for _, d := range []int64{22, 23} {
		issued := r.now.Format(time.RFC3339)
		_, sig := signAs(d, r.eth.message(r.addr[d], r.now))
		if code, m := r.wpost(d, issued, sig); code != 403 {
			t.Errorf("%d claimed: %d %v", d, code, m)
		}
	}
	code, m := r.wclaim(21)
	if code != 201 {
		t.Fatalf("claim: %d %v", code, m)
	}
	k := r.key(m["id"].(string))
	if k.DailyTokens != 500 || k.MaxConcurrent != 2 || !strings.HasPrefix(k.Owner, "wallet:") || m["free_tokens_per_day"] != 500.0 {
		t.Errorf("key %+v, answer %v", k, m)
	}
	raw, _ := os.ReadFile(r.s.keysPath)
	if strings.Contains(strings.ToLower(string(raw)), r.addr[21][2:]) {
		t.Error("keys.json holds the address")
	}
	key := m["key"].(string)
	r.reread()
	if c := r.chat(key, "ring"); c != 200 {
		t.Errorf("free request: %d", c)
	}
	if c := r.chat(key, "partner"); c != 402 {
		t.Errorf("a partner's model must not be free: %d", c)
	}
	// The past never changes, so it is asked once.
	before := r.bal.calls.Load()
	r.wget(21)
	r.wget(22)
	if n := r.bal.calls.Load() - before; n != 0 {
		t.Errorf("%d balance lookups for known answers", n)
	}
}

func TestWalletOneKeyPerAddress(t *testing.T) {
	r := newWalletRig(t, nil, map[int64][2]string{21: {"1", "1"}})
	code, m := r.wget(21)
	msg, issued := m["message"].(string), m["issued"].(string)
	_, sig := signAs(21, msg)
	code, first := r.wpost(21, issued, sig)
	if code != 201 {
		t.Fatalf("%d %v", code, first)
	}
	if code, _ := r.wpost(21, issued, sig); code != 409 {
		t.Errorf("the same signature twice: %d", code)
	}
	r.now = r.now.Add(time.Minute)
	code, second := r.wclaim(21)
	if code != 201 || second["id"] != first["id"] || second["key"] == first["key"] {
		t.Fatalf("again: %d %v / %v", code, first, second)
	}
	r.reread()
	if c := r.chat(first["key"].(string), "ring"); c != 401 {
		t.Errorf("the replaced key still works: %d", c)
	}
	if kf, _ := readKeyFile(r.s.keysPath); len(kf.Keys) != 1 {
		t.Errorf("%d keys", len(kf.Keys))
	}
	// Someone else's signature, or one over another address, gets nothing.
	_, other := signAs(99, msg)
	if code, _ := r.wpost(21, issued, other); code != 403 {
		t.Errorf("another wallet's signature: %d", code)
	}
	// A revoked key stays revoked.
	RevokeKey(r.s.keysPath, first["id"].(string), whyAbuse)
	r.now = r.now.Add(time.Minute)
	if code, _ := r.wclaim(21); code != 403 {
		t.Errorf("a banned address got a key: %d", code)
	}
}

// A staker keeps the staker allowance, whichever page they come through, and
// never holds two keys.
func TestWalletStakerKeepsTheirTerms(t *testing.T) {
	r := newWalletRig(t, []int64{11, 12}, map[int64][2]string{})
	r.bal.snap[r.addr[12]] = wei("5")
	r.s.Until = r.now.Add(24 * time.Hour)
	// A staker with nothing liquid: eligible here as a staker, with their terms.
	code, m := r.wclaim(11)
	if code != 201 || m["staker"] != true || m["free_tokens_per_day"] != 1000.0 {
		t.Fatalf("staker here: %d %v", code, m)
	}
	k := r.key(m["id"].(string))
	if k.DailyTokens != 1000 || !k.FreeUntil.Equal(r.s.Until) || !strings.HasPrefix(k.Owner, "staker:") {
		t.Errorf("staker key %+v", k)
	}
	// Then on /stakers: the same key.
	r.now = r.now.Add(time.Minute)
	_, id := r.claim(11)
	if id != m["id"] {
		t.Errorf("two keys for one staker: %s and %s", id, m["id"])
	}
	// A staker key first, then here: the same key, still the staker allowance.
	_, id12 := r.claim(12)
	r.now = r.now.Add(time.Minute)
	code, m = r.wclaim(12)
	if code != 201 || m["id"] != id12 || r.key(id12).DailyTokens != 1000 {
		t.Errorf("staker key then wallet: %d %v %+v", code, m, r.key(id12))
	}
	if kf, _ := readKeyFile(r.s.keysPath); len(kf.Keys) != 2 {
		t.Errorf("%d keys", len(kf.Keys))
	}
	// After the stakers' offer ends, a staker who held ETH gets a holder's terms on the same key.
	r.now = r.s.Until.Add(time.Minute)
	code, m = r.wclaim(12)
	if code != 201 || m["id"] != id12 || m["staker"] != false || r.key(id12).DailyTokens != 500 {
		t.Errorf("after the stakers' end: %d %v", code, m)
	}
	if code, m := r.wget(11); m["eligible"] != false {
		t.Errorf("a staker without ETH after the end: %d %v", code, m)
	}
}

// A holder's key, then the address turns out to be a staker: /stakers upgrades it.
func TestWalletThenStakers(t *testing.T) {
	r := newWalletRig(t, []int64{11}, map[int64][2]string{})
	r.bal.snap[r.addr[11]] = wei("1")
	r.w.stakers = nil // as if the stakers' offer were not on when the holder came
	code, m := r.wclaim(11)
	if code != 201 || r.key(m["id"].(string)).DailyTokens != 500 {
		t.Fatalf("%d %v", code, m)
	}
	r.now = r.now.Add(time.Minute)
	_, id := r.claim(11)
	if k := r.key(id); id != m["id"] || k.DailyTokens != 1000 || k.MaxConcurrent != 0 {
		t.Errorf("staker claim after a holder's: %s vs %s, %+v", id, m["id"], k)
	}
}

func TestWalletNodeDownAndLimits(t *testing.T) {
	r := newWalletRig(t, nil, map[int64][2]string{21: {"1", "1"}})
	r.bal.down.Store(true)
	if code, m := r.wget(21); code != 502 {
		t.Errorf("node down: %d %v", code, m)
	}
	r.bal.down.Store(false)
	if code, m := r.wget(21); code != 200 || m["eligible"] != true {
		t.Errorf("a failure must not be remembered as no: %d %v", code, m)
	}
	if code, _ := r.ask("GET", "/wallets?address=0x12", nil); code != 400 {
		t.Errorf("bad address: %d", code)
	}
	if code, _ := r.ask("GET", "/wallets?address="+r.addr[21]+"&chain=dogecoin", nil); code != 400 {
		t.Errorf("unknown chain: %d", code)
	}
	resp, _ := http.Get(r.srv.URL + "/wallets")
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(b), "personal_sign") || !strings.Contains(string(b), "may change or end") || resp.Header.Get("Access-Control-Allow-Origin") != "https://bitllm.org" {
		t.Errorf("how-to: %s", b)
	}
	for range walletMaxTries {
		r.wget(21)
	}
	if code, _ := r.wget(21); code != 429 {
		t.Errorf("no limit on lookups: %d", code)
	}
}

func TestWalletFunnel(t *testing.T) {
	r := newWalletRig(t, nil, map[int64][2]string{21: {"1", "1"}, 22: {"0", "0"}})
	for range 3 { // the same visitor opens the page three times
		r.ask("POST", "/wallets/event?e=open", nil)
	}
	r.ask("POST", "/wallets/event?e=nonsense", nil)
	r.wget(22)
	code, m := r.wget(21)
	r.wpost(21, m["issued"].(string), "0x"+strings.Repeat("11", 65))
	r.wclaim(21)
	_ = code
	got := r.w.funnel.Snapshot()[day(r.now)]
	want := map[string]int64{"open": 1, "check": 3, "eligible": 2, "sign_failed": 1, "claimed": 1}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %d, want %d (%v)", k, got[k], v, got)
		}
	}
	if len(got) != len(want) {
		t.Errorf("%v", got)
	}
	r.w.funnel.Flush()
	raw, _ := os.ReadFile(filepath.Join(r.dir, "funnel.json"))
	if strings.Contains(strings.ToLower(string(raw)), r.addr[21][2:]) || !strings.Contains(string(raw), `"claimed": 1`) {
		t.Errorf("funnel.json: %s", raw)
	}
	f, _ := OpenFunnel(filepath.Join(r.dir, "funnel.json"))
	if f.Snapshot()[day(r.now)]["claimed"] != 1 {
		t.Error("the funnel does not survive a restart")
	}
	code, out := r.ask("GET", "/wallets/funnel", nil)
	if code != 200 || out["days"] == nil {
		t.Errorf("funnel: %d %v", code, out)
	}
}

// Wallets alone, without the stakers' offer, still tag requests for the guard.
func TestWalletKeysAreTaggedForTheGuard(t *testing.T) {
	f := newFixture(t, Config{}, nil)
	dir := t.TempDir()
	w, err := OpenWallets(dir)
	if err != nil {
		t.Fatal(err)
	}
	f.gw.wallets = w
	f.gw.setSpec(&PoolSpec{Trusted: []string{"OURS"}, Models: map[string]*ModelSpec{"good": {Free: true, NetModel: "good", Peer: "OURS"}}})
	resp, out := f.do("POST", chatURL, `{"model":"good","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`, f.bearer())
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	var m map[string]any
	json.Unmarshal([]byte(f.up.lastBody), &m)
	if m["user"] != f.keyID+"."+w.mac("guard-free:"+f.keyID) {
		t.Errorf("tag %v", m["user"])
	}
	salt, _ := os.ReadFile(filepath.Join(dir, "stakers.salt"))
	if len(salt) != 32 {
		t.Error("no salt for the guard to read")
	}
}

func TestEthHoldersFlags(t *testing.T) {
	n := &ethNodes{}
	for _, c := range []struct {
		block uint64
		min   string
		ok    bool
	}{{1, "0.1", true}, {0, "0.1", false}, {1, "0", false}, {1, "abc", false}, {1, "0.0000000000000000001", false}} {
		if _, err := newEthHolders(n, c.block, time.Time{}, c.min); (err == nil) != c.ok {
			t.Errorf("%+v: %v", c, err)
		}
	}
	e, _ := newEthHolders(n, 1, time.Time{}, "0.1")
	if e.min.String() != "100000000000000000" {
		t.Errorf("min %s", e.min)
	}
}
