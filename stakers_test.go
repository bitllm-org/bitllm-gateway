package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"math/big"
)

// Signatures and hashes made by Foundry's cast 1.10.1.
func TestEthSigMatchesCast(t *testing.T) {
	for in, want := range map[string]string{
		"":    "c5d2460186f7233c927e7db2dcc703c0e500b653ca82273b7bfad8045d85a470",
		"abc": "4e03657aea45a94fc7d47ba826c8d667c0d1e6e33a64a036ec44f58fa12d6c45",
	} {
		if h := keccak256([]byte(in)); hex.EncodeToString(h[:]) != want {
			t.Errorf("keccak(%q) = %x", in, h)
		}
	}
	if h := personalHash("hello"); hex.EncodeToString(h[:]) != "50b2c43fd39106bafbba0da34fc430e1f91e3c96ea2acee2bc34119f92b37750" {
		t.Errorf("personalHash = %x", h)
	}
	long := "a longer message, over one hundred and thirty six bytes so that the hash needs a second block of input: 0123456789 0123456789 0123456789 0123456789"
	for _, c := range [][3]string{
		{"0x7E5F4552091A69125d5DfCb7b8C2659029395Bdf", "hello", "0xe5ddc160e4c8f92de507c7db9b982d4f9b7197bfa421864aeadc586bc96b09ae0ba0c5b131650ae4994cff1839341d00f3735ef5abc62ac8fe2cf50f65208e2a1b"},
		{"0x7E5F4552091A69125d5DfCb7b8C2659029395Bdf", long, "0x953d8f09f553cb033d974dc1168b92e377af1f8210b277dc3d5bfe796f5882440503134b1c61b174a2bc1e4f75726400befef5b7f7813befc5635980839b71491b"},
		{"0x2c7536E3605D9C16a7a3D7b1898e529396a65c23", "hello", "0xa5d58782075bdf09490159d634d1aae66a8f6777c7247d2f233e9511cfd7c64c34f288cdbcea5370e4863fdbe9f4d86654c2ba1d86589e9ebb64494c649008591b"},
		{"0x2c7536E3605D9C16a7a3D7b1898e529396a65c23", long, "0x0f672ccea1627737d98aaf535c6c40faf47588494ef7bb93308a825c7ebb335f123c84248d3bc967678e1dce6680e02531c70a31e2527ebe12355784dc2cbeca1c"},
		{"0x80C0dbf239224071c59dD8970ab9d542E3414aB2", "hello", "0x8648246ef6426fcf581e12142a8ca3ff42ba15e5c01c8e64c184aa2a12883df24ccae02753833791cdf68e695fbfbc50f1a812f2485e735286d530bfdea9e47e1b"},
		{"0x80C0dbf239224071c59dD8970ab9d542E3414aB2", long, "0x70e98e22a84cb59262e17c828367a52ac79f89131fe2b6d5a7f087cb42750f3a0994ba819e74b63cf16461ee27c68d9f2a1c5e37ee02bb6b50cb9fecb6b3f9e11c"},
	} {
		sig, err := parseSig(c[2])
		if err != nil {
			t.Fatal(err)
		}
		got, err := recoverAddress(personalHash(c[1]), sig)
		if err != nil || checksumAddress(got) != c[0] {
			t.Errorf("%s: recovered %s, %v", c[0], got, err)
		}
		sig[40] ^= 1
		if bad, err := recoverAddress(personalHash(c[1]), sig); err == nil && bad == got {
			t.Error("a changed signature still recovers the signer")
		}
	}
}

func TestRecoverRefusesJunk(t *testing.T) {
	h := personalHash("x")
	noS := append(secpGx.FillBytes(make([]byte, 32)), make([]byte, 33)...) // s = 0 would "recover" a key anyone can work out
	for _, b := range [][]byte{nil, make([]byte, 64), make([]byte, 65), noS, append(secpN.Bytes(), append(secpN.Bytes(), 27)...), append(big.NewInt(1).FillBytes(make([]byte, 64)), 99)} {
		if a, err := recoverAddress(h, b); err == nil {
			t.Errorf("%x recovered %s", b, a)
		}
	}
}

// signAs signs like a wallet. Tests only: fixed nonce, not constant time.
func signAs(d int64, msg string) (addr, sig string) {
	priv, k := big.NewInt(d), big.NewInt(987654321)
	pt := secpMul(point{secpGx, secpGy}, priv)
	pub := append(pt.x.FillBytes(make([]byte, 32)), pt.y.FillBytes(make([]byte, 32))...)
	ph := keccak256(pub)
	h := personalHash(msg)
	R := secpMul(point{secpGx, secpGy}, k)
	s := new(big.Int).Mul(R.x, priv)
	s.Add(s, new(big.Int).SetBytes(h[:])).Mul(s, new(big.Int).ModInverse(k, secpN)).Mod(s, secpN)
	b := append(R.x.FillBytes(make([]byte, 32)), s.FillBytes(make([]byte, 32))...)
	return "0x" + hex.EncodeToString(ph[12:]), "0x" + hex.EncodeToString(append(b, 27+byte(R.y.Bit(0))))
}

type stakerRig struct {
	t   *testing.T
	g   *Gateway
	s   *Stakers
	srv *httptest.Server
	dir string
	now time.Time
	up  int // requests that reached the node
}

func newStakerRig(t *testing.T, who ...int64) *stakerRig {
	t.Helper()
	rig := &stakerRig{t: t, dir: t.TempDir(), now: time.Now().UTC().Truncate(time.Second)}
	l := StakerList{Taken: rig.now, MaxETH: 320, Addresses: map[string]StakerEntry{}}
	for _, d := range who {
		a, _ := signAs(d, "")
		l.Addresses[a] = StakerEntry{Validators: 1, ETH: 32}
	}
	path := filepath.Join(rig.dir, "stakers.json")
	if err := writeJSONAtomic(path, l); err != nil {
		t.Fatal(err)
	}
	s, err := OpenStakers(path, rig.dir)
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return rig.now }
	s.Origin, s.Model, s.Daily = "https://bitllm.org", "ring", 1000
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rig.up++
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"hi"}}],"usage":{"prompt_tokens":100,"completion_tokens":100}}`)
	}))
	t.Cleanup(node.Close)
	u, _ := url.Parse(node.URL)
	keys, _ := OpenKeyStore(filepath.Join(rig.dir, "keys.json"))
	usage, _ := OpenUsage("")
	rig.g = NewGateway(Config{Upstream: u, MaxConcurrent: 2}, keys, usage, NewProbes("", time.Minute))
	rig.g.setSpec(&PoolSpec{Models: map[string]*ModelSpec{"ring": {Free: true}, "partner": {PassThrough: true, Sell: Price{In: 1, Out: 1}}}})
	rig.g.stakers, rig.s = s, s
	rig.srv = httptest.NewServer(rig.g.Handler())
	t.Cleanup(rig.srv.Close)
	return rig
}

// reread makes the server look at keys.json now instead of within a second.
func (r *stakerRig) reread() {
	ks := r.g.auth.(*KeyStore)
	ks.mu.Lock()
	defer ks.mu.Unlock()
	ks.checked = time.Time{}
}

func (r *stakerRig) get(addr string) map[string]any {
	resp, err := http.Get(r.srv.URL + "/stakers?address=" + addr)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	var m map[string]any
	json.NewDecoder(resp.Body).Decode(&m)
	return m
}

func (r *stakerRig) post(addr, issued, sig string) (int, map[string]any) {
	b, _ := json.Marshal(map[string]string{"address": addr, "issued": issued, "signature": sig})
	resp, err := http.Post(r.srv.URL+"/stakers", "application/json", strings.NewReader(string(b)))
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	var m map[string]any
	json.NewDecoder(resp.Body).Decode(&m)
	return resp.StatusCode, m
}

// claim does the whole flow and returns the key and its id.
func (r *stakerRig) claim(d int64) (string, string) {
	r.t.Helper()
	a, _ := signAs(d, "")
	m := r.get(a)
	_, sig := signAs(d, m["message"].(string))
	code, out := r.post(a, m["issued"].(string), sig)
	if code != 201 {
		r.t.Fatalf("claim: %d %v", code, out)
	}
	return out["key"].(string), out["id"].(string)
}

func (r *stakerRig) chat(key, model string) int {
	req, _ := http.NewRequest("POST", r.srv.URL+"/v1/chat/completions", strings.NewReader(fmt.Sprintf(`{"model":%q,"max_tokens":100,"messages":[]}`, model)))
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func TestStakerClaimAndUse(t *testing.T) {
	r := newStakerRig(t, 11)
	key, id := r.claim(11)
	if c := r.chat(key, "ring"); c != 200 {
		t.Fatalf("free request: %d", c)
	}
	if c := r.chat(key, "partner"); c != 402 {
		t.Errorf("a partner's model must not be free: %d", c)
	}
	_, plain, _ := CreateKey(r.s.keysPath, "anon", "")
	r.reread()
	if c := r.chat(plain, "ring"); c != 402 {
		t.Errorf("an ordinary key got free tokens: %d", c)
	}
	// The address is nowhere on disk but in the public snapshot.
	a, _ := signAs(11, "")
	raw, _ := os.ReadFile(r.s.keysPath)
	if strings.Contains(strings.ToLower(string(raw)), a[2:]) {
		t.Error("keys.json holds the withdrawal address")
	}

	// Lost key: a newer message replaces the secret, and nothing else.
	for r.chat(key, "ring") == 200 {
	}
	used := r.g.usage.Today(id).Total()
	r.now = r.now.Add(time.Minute)
	key2, id2 := r.claim(11)
	r.reread()
	if id2 != id || key2 == key {
		t.Errorf("id %s -> %s", id, id2)
	}
	if c := r.chat(key, "ring"); c != 401 {
		t.Errorf("the replaced key still works: %d", c)
	}
	if c := r.chat(key2, "ring"); c != 429 || r.g.usage.Today(id).Total() != used {
		t.Errorf("claiming again gave a fresh allowance: %d", c)
	}
	if kf, _ := readKeyFile(r.s.keysPath); len(kf.Keys) != 2 {
		t.Errorf("%d keys", len(kf.Keys))
	}
}

func TestStakerClaimRefusals(t *testing.T) {
	r := newStakerRig(t, 11, 12)
	a, _ := signAs(11, "")
	b, _ := signAs(12, "")
	out, _ := signAs(13, "")
	m := r.get(a)
	msg, issued := m["message"].(string), m["issued"].(string)
	_, good := signAs(11, msg)
	if e := r.get(out); e["eligible"] != false || e["message"] != nil {
		t.Errorf("not a staker: %v", e)
	}
	bm := r.get(b)["message"].(string)
	_, outSig := signAs(13, strings.Replace(msg, checksumAddress(a), checksumAddress(out), 1))
	_, aOverB := signAs(11, bm)
	_, text := signAs(11, "hello")
	late := r.now.Add(-25 * time.Hour).Format(time.RFC3339)
	ia, _ := time.Parse(time.RFC3339, late)
	_, lateSig := signAs(11, stakerMessage(a, ia))
	soon := r.now.Add(time.Hour)
	_, soonSig := signAs(11, stakerMessage(a, soon))
	for name, c := range map[string][4]any{
		"not a staker":             {out, issued, outSig, 403},
		"someone else's signature": {b, issued, good, 403},
		"signed the wrong address": {b, issued, aOverB, 403},
		"signed another text":      {a, issued, text, 403},
		"issued changed after":     {a, r.now.Add(-time.Hour).Format(time.RFC3339), good, 403},
		"older than a day":         {a, late, lateSig, 400},
		"dated ahead":              {a, soon.Format(time.RFC3339), soonSig, 400},
		"no signature":             {a, issued, "", 400},
		"short signature":          {a, issued, "0x1234", 403},
		"bad address":              {"0x12", issued, good, 400},
	} {
		if code, out := r.post(c[0].(string), c[1].(string), c[2].(string)); code != c[3].(int) {
			t.Errorf("%s: %d %v, want %d", name, code, out, c[3])
		}
	}
	if kf, _ := readKeyFile(r.s.keysPath); len(kf.Keys) != 0 {
		t.Fatalf("a refused claim made a key")
	}
	if code, out := r.post(a, issued, good); code != 201 {
		t.Fatalf("%d %v", code, out)
	}
	if code, _ := r.post(a, issued, good); code != 409 { // someone who saw the signature
		t.Errorf("replay: %d", code)
	}
}

func TestStakerBanAndEnd(t *testing.T) {
	r := newStakerRig(t, 11, 12)
	key, id := r.claim(11)
	if err := RevokeKey(r.s.keysPath, id, whyAbuse); err != nil {
		t.Fatal(err)
	}
	r.now = r.now.Add(time.Minute)
	a, _ := signAs(11, "")
	m := r.get(a)
	_, sig := signAs(11, m["message"].(string))
	if code, _ := r.post(a, m["issued"].(string), sig); code != 403 {
		t.Errorf("a banned staker got a new key: %d", code)
	}
	_ = key
	// The free tokens stop by themselves; the key stays, for prepaid use.
	r.s.Until = time.Now().Add(-time.Second)
	r.now = r.s.Until.Add(-time.Hour)
	key, _ = r.claim(12)
	r.reread()
	if c := r.chat(key, "ring"); c != 402 {
		t.Errorf("free after the end: %d", c)
	}
	b, _ := signAs(12, "")
	m = r.get(b)
	_, sig = signAs(12, m["message"].(string))
	r.now = time.Now()
	if code, _ := r.post(b, m["issued"].(string), sig); code != 403 {
		t.Errorf("claim after the end: %d", code)
	}
}

func TestStakerClaimsAtOnce(t *testing.T) {
	r := newStakerRig(t, 11)
	a, _ := signAs(11, "")
	m := r.get(a)
	_, sig := signAs(11, m["message"].(string))
	var wg sync.WaitGroup
	var mu sync.Mutex
	made := 0
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, _ := r.post(a, m["issued"].(string), sig)
			mu.Lock()
			defer mu.Unlock()
			if code == 201 {
				made++
			}
		}()
	}
	wg.Wait()
	if kf, _ := readKeyFile(r.s.keysPath); made != 1 || len(kf.Keys) != 1 {
		t.Errorf("%d claims went through, %d keys", made, len(kf.Keys))
	}
}

func TestStakerContractWalletAndLimits(t *testing.T) {
	r := newStakerRig(t, 11)
	safe := "0x" + strings.Repeat("ab", 20)
	r.s.list.Addresses[safe] = StakerEntry{Validators: 2, ETH: 64}
	answer, calls := `"0x1626ba7e`+strings.Repeat("0", 56)+`"`, 0
	rpc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		calls++
		b, _ := io.ReadAll(q.Body)
		if !strings.Contains(string(b), `"to":"`+safe+`"`) && !strings.Contains(string(b), `"to":"0x`) {
			t.Errorf("rpc call: %s", b)
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":%s}`, answer)
	}))
	defer rpc.Close()
	r.s.RPC = rpc.URL
	iss := r.get(safe)["issued"].(string)
	answer, good := `"0x"`, answer
	if code, _ := r.post(safe, iss, "0x"+strings.Repeat("cd", 130)); code != 403 {
		t.Errorf("a wallet that answers nothing: %d", code)
	}
	answer = `"0x` + strings.Repeat("f", 64) + `"`
	if code, _ := r.post(safe, iss, "0x"+strings.Repeat("cd", 130)); code != 403 {
		t.Errorf("a wallet that says no: %d", code)
	}
	answer = good
	if code, out := r.post(safe, iss, "0x"+strings.Repeat("cd", 130)); code != 201 {
		t.Errorf("safe: %d %v", code, out)
	}
	for range stakerMaxTries {
		r.post(safe, iss, "0x00")
	}
	n := calls
	if code, _ := r.post(safe, iss, "0x00"); code != 429 || calls != n {
		t.Errorf("no limit on claims: %d", code)
	}
}

func TestStakersOffAndCORS(t *testing.T) {
	r := newStakerRig(t, 11)
	req, _ := http.NewRequest("OPTIONS", r.srv.URL+"/stakers", nil)
	resp, _ := http.DefaultClient.Do(req)
	if resp.StatusCode != 204 || resp.Header.Get("Access-Control-Allow-Origin") != "https://bitllm.org" {
		t.Errorf("preflight: %d %v", resp.StatusCode, resp.Header)
	}
	r.g.stakers = nil
	if resp, _ := http.Get(r.srv.URL + "/stakers"); resp.StatusCode != 404 {
		t.Errorf("off: %d", resp.StatusCode)
	}
}

func TestReadValidators(t *testing.T) {
	v := func(status, wc, bal, exit string) string {
		return fmt.Sprintf(`{"index":"1","balance":"1","status":%q,"validator":{"pubkey":"0x`+strings.Repeat("AB", 48)+`","withdrawal_credentials":%q,"effective_balance":%q,"slashed":false,"exit_epoch":%q}}`, status, wc, bal, exit)
	}
	a, b := strings.Repeat("a", 40), strings.Repeat("B", 40)
	in := `{"execution_optimistic":false,"finalized":true,"data":[` + strings.Join([]string{
		v("active_ongoing", "0x01"+strings.Repeat("0", 22)+a, "32000000000", farFuture),
		v("active_ongoing", "0x02"+strings.Repeat("0", 22)+a, "31000000000", farFuture),
		v("active_ongoing", "0x02"+strings.Repeat("0", 22)+b, "64000000000", farFuture),
		v("active_ongoing", "0x00"+strings.Repeat("0", 22)+a, "32000000000", farFuture),
		v("active_exiting", "0x01"+strings.Repeat("0", 22)+a, "32000000000", "9"),
	}, ",") + `]}`
	m, n, err := readValidators(strings.NewReader(in))
	if err != nil || n != 4 || len(m) != 2 || fmt.Sprint(m["0x"+a]) != "{2 63 [abababababababab abababababababab] }" || fmt.Sprint(m["0x"+strings.ToLower(b)]) != "{1 64 [abababababababab] }" {
		t.Errorf("%v %d %v", m, n, err)
	}
	for _, cut := range []int{200, 2} { // inside a validator, and right after one
		if _, _, err := readValidators(strings.NewReader(in[:len(in)-cut])); err == nil {
			t.Errorf("an answer missing its last %d bytes passed", cut)
		}
	}
}

func TestStakersNeedASharedCap(t *testing.T) {
	err := serve([]string{"-stakers", "any.json", "-data", t.TempDir(), "-network-json", ""})
	if err == nil || !strings.Contains(err.Error(), "-free-pool") {
		t.Errorf("serve without a shared cap: %v", err)
	}
}

// Free tokens reach the pool's own node only: the network routes by name, and
// anybody may serve the same name.
func TestFreeModelIsPinnedToOurNode(t *testing.T) {
	dir := t.TempDir()
	n := 0
	write := func(model string) string {
		n++
		p := filepath.Join(dir, fmt.Sprintf("pool%d.json", n))
		os.WriteFile(p, []byte(`{"trusted_providers":["OURS"],"models":{"good":{"pay_usd_per_m":{"fast":{},"economy":{}}`+model+`}}}`), 0o600)
		return p
	}
	for _, bad := range []string{`,"free":true`, `,"free":true,"peer":"OURS"`, `,"free":true,"net_model":"good"`, `,"free":true,"net_model":"good","peer":"THEIRS"`} {
		if _, err := LoadSpec(write(bad)); err == nil || !strings.Contains(err.Error(), "trusted_providers") {
			t.Errorf("%s: %v", bad, err)
		}
	}
	sp, err := LoadSpec(write(`,"free":true,"net_model":"good","peer":"OURS"`))
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, Config{}, nil)
	f.gw.setSpec(sp)
	resp, body := f.do("POST", chatURL, oaBody, hdr{"Authorization": "Bearer " + f.key, "X-Bitllm-Ask-Peer": "THEIRS"})
	if resp.StatusCode != 200 || f.up.lastPeer != "OURS" {
		t.Errorf("a free request went to %q: %d %s", f.up.lastPeer, resp.StatusCode, body)
	}

	snap := filepath.Join(dir, "stakers.json")
	writeJSONAtomic(snap, StakerList{Taken: time.Now(), Addresses: map[string]StakerEntry{"0x01": {Validators: 1, ETH: 32}}})
	args := []string{"-stakers", snap, "-free-pool", "1", "-data", dir, "-network-json", ""}
	for _, more := range [][]string{nil, {"-spec", write(``), "-stakers-model", "good"}, {"-spec", write(`,"free":true,"net_model":"good","peer":"OURS"`), "-stakers-model", "other"}} {
		if err := serve(append(args, more...)); err == nil || !strings.Contains(err.Error(), "-stakers-model") {
			t.Errorf("serve %v: %v", more, err)
		}
	}
}

// The signed text has whole seconds: a fraction must not make it a newer one.
func TestStakerReplayWithFraction(t *testing.T) {
	r := newStakerRig(t, 11)
	a, _ := signAs(11, "")
	m := r.get(a)
	issued := m["issued"].(string)
	_, sig := signAs(11, m["message"].(string))
	if code, out := r.post(a, issued, sig); code != 201 {
		t.Fatalf("claim: %d %v", code, out)
	}
	for _, f := range []string{".5Z", ".000000001Z", ".999+00:00"} {
		if code, out := r.post(a, strings.TrimSuffix(issued, "Z")+f, sig); code != 409 {
			t.Errorf("%s: %d %v", f, code, out)
		}
	}
}

func TestContractWalletNodeAnswers(t *testing.T) {
	yes := `"result":"0x1626ba7e` + strings.Repeat("0", 56) + `"`
	for _, c := range []struct {
		body    string
		ok, bad bool
	}{
		{yes, true, false},
		{yes + `,"error":null`, true, false},
		{`"result":"0x"`, false, false},
		{`"result":"0x` + strings.Repeat("0", 64) + `"`, false, false},
		{`"error":{"code":3,"message":"execution reverted"}`, false, false},
		{`"error":{"code":-32005,"message":"rate limit exceeded"}`, false, true}, // not the signer's fault
	} {
		rpc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			io.WriteString(w, `{"jsonrpc":"2.0","id":1,`+c.body+`}`)
		}))
		s := &ethNodes{RPC: rpc.URL, client: rpc.Client()}
		ok, err := s.signedBy(t.Context(), "0x"+strings.Repeat("ab", 20), "m", make([]byte, 65))
		rpc.Close()
		if ok != c.ok || (err != nil) != c.bad {
			t.Errorf("%s: %v %v", c.body, ok, err)
		}
	}
}

// Free requests fill their own slots only: a buyer who pays still gets through.
func TestFreeRequestsLeaveRoomForPaid(t *testing.T) {
	g := NewGateway(Config{Upstream: &url.URL{}, MaxInflight: 8, FreeInflight: 2, FreeWait: 20 * time.Millisecond}, nil, nil, NewProbes("", time.Minute))
	ctx := t.Context()
	if !g.acquireFree(ctx) || !g.acquireFree(ctx) {
		t.Fatal("the first two must pass")
	}
	if start := time.Now(); g.acquireFree(ctx) || time.Since(start) < 15*time.Millisecond {
		t.Error("the third must wait, then be refused")
	}
	if len(g.slots) != 0 || len(g.freeQueue) != 0 {
		t.Errorf("a refused request left something held: %d %d", len(g.slots), len(g.freeQueue))
	}
	g.cfg.FreeWait = 10 * time.Second
	got := make(chan bool)
	go func() { got <- g.acquireFree(ctx) }()
	for len(g.freeQueue) == 0 {
		time.Sleep(time.Millisecond)
	}
	g.releaseFree()
	if !<-got {
		t.Error("a waiting request must get the slot that comes free")
	}
	gone, cancel := context.WithCancel(ctx)
	go func() { got <- g.acquireFree(gone) }()
	for len(g.freeQueue) == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	if <-got || len(g.freeQueue) != 0 {
		t.Error("a client that left still waits")
	}
	for range cap(g.freeQueue) {
		g.freeQueue <- struct{}{}
	}
	if start := time.Now(); g.acquireFree(ctx) || time.Since(start) > time.Second {
		t.Error("with the queue full it must be refused at once")
	}
}

// The same over HTTP: both outcomes, and nothing stays reserved.
func TestFreeSlotsOverHTTP(t *testing.T) {
	f := newFixture(t, Config{FreeInflight: 1, FreeWait: 20 * time.Millisecond}, nil)
	f.gw.freeSlots <- struct{}{} // somebody else's request
	resp, body := f.do("POST", chatURL, oaBody, f.bearer())
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") == "" || !strings.Contains(body, "free requests") {
		t.Errorf("busy: %d %s", resp.StatusCode, body)
	}
	if len(f.gw.resv) != 0 || len(f.gw.slots) != 0 || len(f.gw.inflight) != 0 {
		t.Errorf("left behind: %v %d %v", f.gw.resv, len(f.gw.slots), f.gw.inflight)
	}
	<-f.gw.freeSlots
	if resp, body := f.do("POST", chatURL, oaBody, f.bearer()); resp.StatusCode != 200 || len(f.gw.freeSlots) != 0 {
		t.Errorf("free again: %d %d %s", resp.StatusCode, len(f.gw.freeSlots), body)
	}
}

func TestStakerLookupAfterTheEnd(t *testing.T) {
	r := newStakerRig(t, 11)
	a, _ := signAs(11, "")
	r.s.Until = r.now
	if m := r.get(a); m["eligible"] != true {
		t.Errorf("at the last moment: %v", m)
	}
	r.now = r.now.Add(time.Second)
	if m := r.get(a); m["eligible"] != false || !strings.Contains(m["reason"].(string), "ended") || m["message"] != nil {
		t.Errorf("after the end: %v", m)
	}
}

// The pool's own node learns which key sent a request; a partner's does not.
func TestKeyTagReachesOurNodeOnly(t *testing.T) {
	f := newFixture(t, Config{}, nil)
	f.gw.stakers = &Stakers{salt: make([]byte, 32)}
	f.gw.setSpec(&PoolSpec{Trusted: []string{"OURS"}, Models: map[string]*ModelSpec{"good": {Free: true, NetModel: "good", Peer: "OURS"}}})
	tag := f.keyID + "." + f.gw.stakers.mac("guard-free:"+f.keyID)
	sent := func(path, extra string) map[string]any {
		t.Helper()
		resp, out := f.do("POST", path, `{"model":"good","max_tokens":8,"messages":[{"role":"user","content":"hi"}]`+extra+`}`, f.bearer())
		if resp.StatusCode != 200 {
			t.Fatalf("%s: %d %s", path, resp.StatusCode, out)
		}
		var m map[string]any
		json.Unmarshal([]byte(f.up.lastBody), &m)
		return m
	}
	if m := sent(chatURL, `,"user":"k_victim.ff","User":"x","metadata":{"user_id":"k_victim.ff"}`); m["user"] != tag || m["User"] != nil || m["metadata"] != nil {
		t.Errorf("chat: %v", m)
	}
	if m := sent("/v1/messages", `,"user":"k_victim.ff","metadata":{"user_id":"k_victim.ff"}`); m["user"] != nil || fmt.Sprint(m["metadata"]) != "map[user_id:"+tag+"]" {
		t.Errorf("messages: %v", m)
	}
	// With a balance the key may pay: nothing marks the request, though free
	// tokens would cover it, and a tag the buyer sends does not get through.
	b, _ := newTestBilling(t, f.dir)
	f.gw.billing = b
	b.mu.Lock()
	b.st.Balances[f.keyID] = 5_000_000
	b.mu.Unlock()
	for _, path := range []string{chatURL, "/v1/messages"} {
		if m := sent(path, `,"user":"`+tag+`","metadata":{"user_id":"`+tag+`"}`); m["user"] != nil || m["metadata"] != nil || strings.Contains(f.up.lastBody, f.keyID) {
			t.Errorf("%s: a paying key's request is marked: %v", path, m)
		}
	}
	// Spent: free tokens again, marked again.
	b.mu.Lock()
	b.st.Balances[f.keyID] = 0
	b.mu.Unlock()
	if m := sent(chatURL, ""); m["user"] != tag {
		t.Errorf("a free request is not marked: %v", m)
	}
	f.gw.billing = nil
	f.gw.setSpec(&PoolSpec{Trusted: []string{"OURS"}, Models: map[string]*ModelSpec{"good": {Free: true, NetModel: "good", Peer: "THEIRS"}}})
	if m := sent(chatURL, `,"user":"mine"`); m["user"] != "mine" {
		t.Errorf("a partner's node got the tag: %v", m["user"])
	}
}

// A key works from the moment it is issued.
func TestNewKeyWorksAtOnce(t *testing.T) {
	r := newStakerRig(t, 11, 12)
	k1, _ := r.claim(11)
	r.chat(k1, "ring") // the store has just looked at the file
	k2, _ := r.claim(12)
	if c := r.chat(k2, "ring"); c != 200 {
		t.Errorf("a key used right after the claim: %d", c)
	}
}

// A request admitted on free tokens costs nothing, also when it used more
// than was estimated; and all of it counts against the daily limits.
func TestFreeRequestLeavesNoDebt(t *testing.T) {
	f := newFixture(t, Config{}, nil)
	b, err := OpenBilling(filepath.Join(f.dir, "billing.json"), "0x"+strings.Repeat("11", 20), nil, 1, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	f.gw.billing = b
	f.gw.setSpec(&PoolSpec{Models: map[string]*ModelSpec{"good": {Free: true, Sell: Price{In: 1000, Out: 1000}}}})
	if resp, out := f.do("POST", chatURL, `{"model":"good","max_tokens":1,"messages":[]}`, f.bearer()); resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	used := f.gw.usage.Today(f.keyID).Total()
	if used <= 1+int64(len(`{"model":"good","max_tokens":1,"messages":[]}`))/4+1 {
		t.Fatalf("setup: the answer must use more than the estimate, used %d", used)
	}
	if bal := b.st.Balances[f.keyID]; bal != 0 {
		t.Errorf("a free request left a balance of %d", bal)
	}
	if got := f.gw.ipUsage.Today("ip:" + f.gw.ipBucket(&http.Request{RemoteAddr: "127.0.0.1:1"})).Total(); got != used {
		t.Errorf("counted %d of %d tokens for the address", got, used)
	}
}
