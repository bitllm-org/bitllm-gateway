package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// linkChain is an Ethereum node with the transactions a test gives it.
type linkTx struct {
	from, to, value, status string
	age                     time.Duration // before the snapshot
	logs                    []map[string]any
}

func linkChain(t *testing.T, taken time.Time, txs map[string]linkTx) string {
	t.Helper()
	byBlock := map[string]time.Duration{}
	for h, x := range txs {
		byBlock["0x"+h[60:]] = x.age
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Method string
			Params []any
		}
		json.NewDecoder(r.Body).Decode(&q)
		arg, _ := q.Params[0].(string)
		x, ok := txs[arg]
		var res any
		switch {
		case q.Method == "eth_getBlockByNumber":
			res = map[string]any{"timestamp": fmt.Sprintf("0x%x", taken.Add(-byBlock[arg]).Unix())}
		case q.Method == "eth_call":
			res = "0x"
		case !ok:
		case q.Method == "eth_getTransactionReceipt":
			res = map[string]any{"status": x.status, "from": x.from, "to": x.to, "blockNumber": "0x" + arg[60:], "logs": x.logs}
		case q.Method == "eth_getTransactionByHash":
			res = map[string]any{"value": x.value}
		}
		json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": res})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func txn(n int) string { return fmt.Sprintf("0x%064x", n) }

// depositLog encodes a DepositEvent as the deposit contract does.
func depositLog(contract, pubkey, wc string) map[string]any {
	word := func(n int) string { return fmt.Sprintf("%064x", n) }
	data := word(160) + word(256) + word(320) + word(384) + word(512) +
		word(48) + pubkey + strings.Repeat("0", 32) + word(32) + wc
	return map[string]any{"address": contract, "topics": []string{depositTopic}, "data": "0x" + data + strings.Repeat("0", 640)}
}

func (r *stakerRig) ask(method, path string, in map[string]string) (int, map[string]any) {
	r.t.Helper()
	b, _ := json.Marshal(in)
	req, _ := http.NewRequest(method, r.srv.URL+path, strings.NewReader(string(b)))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	json.Unmarshal(raw, &m)
	return resp.StatusCode, m
}

// claimVia claims for addr with the wallet of key d, linked by tx.
func (r *stakerRig) claimVia(addr, tx string, d int64) (int, map[string]any) {
	r.t.Helper()
	r.now = r.now.Add(time.Second)
	c, m := r.ask("GET", "/stakers?address="+addr+"&tx="+tx, nil)
	if c != 200 {
		return c, m
	}
	_, sig := signAs(d, m["message"].(string))
	return r.ask("POST", "/stakers", map[string]string{"address": addr, "tx": tx, "issued": m["issued"].(string), "signature": sig})
}

func TestLinkedWalletProofs(t *testing.T) {
	r := newStakerRig(t, 11, 13)
	cold, _ := signAs(11, "")
	other, _ := signAs(13, "")
	hot, _ := signAs(12, "")
	pub := strings.Repeat("ab", 48)
	e := r.s.list.Addresses[cold]
	e.Keys = []string{pub[:16]}
	r.s.list.Addresses[cold] = e
	wc := func(kind, a string) string { return kind + strings.Repeat("0", 22) + strings.TrimPrefix(a, "0x") }
	const tenth, less = "0x16345785d8a0000", "0x16345785d89ffff"
	up := func(a string) string { return "0x" + strings.ToUpper(a[2:]) }
	dep := func(contract, pubkey, creds string) []map[string]any {
		return []map[string]any{depositLog(contract, pubkey, creds)}
	}
	bls := "00" + strings.Repeat("7", 62)
	cases := []struct {
		name string
		tx   linkTx
		want string // the signer; "" = refused
	}{
		{"sent to the hot wallet", linkTx{from: cold, to: hot, value: tenth, status: "0x1"}, hot},
		{"received from the hot wallet, other case", linkTx{from: up(hot), to: up(cold), value: tenth, status: "0x1"}, hot},
		{"one wei too little", linkTx{from: cold, to: hot, value: less, status: "0x1"}, ""},
		{"failed", linkTx{from: cold, to: hot, value: tenth, status: "0x0"}, ""},
		{"a second after the snapshot", linkTx{from: cold, to: hot, value: tenth, status: "0x1", age: -time.Second}, ""},
		{"between two others", linkTx{from: other, to: hot, value: tenth, status: "0x1"}, ""},
		{"to itself", linkTx{from: cold, to: cold, value: tenth, status: "0x1"}, ""},
		{"contract creation", linkTx{from: cold, value: tenth, status: "0x1"}, ""},
		{"deposit naming the address", linkTx{from: hot, to: depositContract, value: "0x0", status: "0x1", logs: dep(depositContract, strings.Repeat("cd", 48), wc("01", cold))}, hot},
		{"compounding deposit through a batch contract", linkTx{from: hot, to: other, value: "0x0", status: "0x1", logs: dep(depositContract, strings.Repeat("cd", 48), wc("02", cold))}, hot},
		{"early deposit, known by its public key", linkTx{from: hot, to: depositContract, value: "0x0", status: "0x1", logs: dep(depositContract, pub, bls)}, hot},
		{"somebody else's deposit", linkTx{from: hot, to: depositContract, value: "0x0", status: "0x1", logs: dep(depositContract, strings.Repeat("cd", 48), wc("01", other))}, ""},
		{"a fake deposit contract", linkTx{from: hot, to: hot, value: "0x0", status: "0x1", logs: dep(hot, pub, wc("01", cold))}, ""},
		{"deposit paid by the address itself", linkTx{from: cold, to: depositContract, value: "0x1bc16d674ec800000", status: "0x1", logs: dep(depositContract, pub, wc("01", cold))}, ""},
		{"a deposit of the address for another one", linkTx{from: cold, to: depositContract, value: "0x1bc16d674ec800000", status: "0x1", logs: dep(depositContract, strings.Repeat("cd", 48), wc("01", other))}, ""},
		{"broken log data", linkTx{from: hot, to: depositContract, value: "0x0", status: "0x1", logs: []map[string]any{{"address": depositContract, "topics": []string{depositTopic}, "data": "0x" + strings.Repeat("f", 640)}}}, ""},
	}
	txs := map[string]linkTx{}
	for i, c := range cases {
		txs[txn(i+1)] = c.tx
	}
	r.s.RPC = linkChain(t, r.s.list.Taken, txs)
	for i, c := range cases {
		code, m := r.ask("GET", "/stakers?address="+cold+"&tx=https://etherscan.io/tx/"+txn(i+1), nil)
		if c.want == "" {
			if code != 400 {
				t.Errorf("%s: %d %v", c.name, code, m)
			}
			continue
		}
		if code != 200 || m["signer"] != checksumAddress(c.want) || !strings.Contains(m["message"].(string), checksumAddress(c.want)) || !strings.Contains(m["message"].(string), checksumAddress(cold)) {
			t.Errorf("%s: %d %v", c.name, code, m)
		}
	}
	for _, bad := range []string{"0x12", "hello", txn(999)} {
		if code, m := r.ask("GET", "/stakers?address="+cold+"&tx="+bad, nil); code != 400 {
			t.Errorf("%s: %d %v", bad, code, m)
		}
	}
}

func TestLinkedWalletClaims(t *testing.T) {
	r := newStakerRig(t, 11, 13)
	cold, _ := signAs(11, "")
	cold2, _ := signAs(13, "")
	hot, _ := signAs(12, "")
	hot2, _ := signAs(14, "")
	ok := func(a, b string) linkTx {
		return linkTx{from: a, to: b, value: "0x16345785d8a0000", status: "0x1", age: time.Hour}
	}
	r.s.RPC = linkChain(t, r.s.list.Taken, map[string]linkTx{txn(1): ok(cold, hot), txn(2): ok(cold, hot2), txn(3): ok(cold2, hot)})

	if _, m := r.ask("GET", "/stakers?address="+cold, nil); m["deposit"] != nil {
		t.Errorf("a deposit out of nowhere: %v", m["deposit"])
	}
	e := r.s.list.Addresses[cold]
	e.Deposit = txn(1)
	r.s.list.Addresses[cold] = e
	if _, m := r.ask("GET", "/stakers?address="+cold, nil); m["deposit"] != txn(1) || m["signer"] != checksumAddress(cold) {
		t.Errorf("the known deposit: %v", m)
	}

	// The wrong wallet, and a message for the address itself, do not count.
	if c, m := r.claimVia(cold, txn(1), 14); c != 403 {
		t.Fatalf("another wallet's signature: %d %v", c, m)
	}
	m0 := r.get(cold)
	_, sig := signAs(12, m0["message"].(string))
	if c, _ := r.post(cold, m0["issued"].(string), sig); c != 403 {
		t.Errorf("a linked wallet without its transaction: %d", c)
	}

	c, m := r.claimVia(cold, txn(1), 12)
	if c != 201 {
		t.Fatalf("claim: %d %v", c, m)
	}
	id, key := m["id"], m["key"].(string)
	r.reread()
	if c := r.chat(key, "ring"); c != 200 {
		t.Errorf("the key does not work: %d", c)
	}
	if c, _ := r.claimVia(cold2, txn(3), 12); c != 409 {
		t.Errorf("one wallet claimed for two addresses: %d", c)
	}
	if c, _ := r.claimVia(cold, txn(2), 14); c != 409 {
		t.Errorf("a second linked wallet took the key over: %d", c)
	}
	if c, m := r.claimVia(cold, txn(1), 12); c != 201 || m["id"] != id {
		t.Errorf("the same wallet must get a new secret for the same key: %d %v", c, m)
	}
	// The withdrawal address has the last word, and then the wallet is out.
	r.now = r.now.Add(time.Second)
	if _, got := r.claim(11); got != id {
		t.Errorf("the address itself: id %s, want %v", got, id)
	}
	if c, _ := r.claimVia(cold, txn(1), 12); c != 409 {
		t.Errorf("the linked wallet took it back: %d", c)
	}
	// A ban holds for every way in.
	if err := RevokeKey(r.s.keysPath, id.(string), whyAbuse); err != nil {
		t.Fatal(err)
	}
	if c, _ := r.claimVia(cold, txn(2), 14); c != 403 {
		t.Errorf("a banned address through another wallet: %d", c)
	}
	if b := readText(t, r.s.keysPath); strings.Contains(strings.ToLower(b), hot[2:]) || strings.Contains(strings.ToLower(b), cold[2:]) {
		t.Error("keys.json holds an address")
	}
}

// A node that prunes or fails is passed over; when none answers, it is not the user's fault.
func TestLinkedWalletNodes(t *testing.T) {
	r := newStakerRig(t, 11)
	cold, _ := signAs(11, "")
	hot, _ := signAs(12, "")
	good := linkChain(t, r.s.list.Taken, map[string]linkTx{txn(1): {from: cold, to: hot, value: "0x16345785d8a0000", status: "0x1", age: time.Hour}})
	node := func(code int, body string) string {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code); io.WriteString(w, body) }))
		t.Cleanup(s.Close)
		return s.URL
	}
	pruned := node(200, `{"jsonrpc":"2.0","id":1,"result":null}`)
	limited := node(429, `{"jsonrpc":"2.0","id":1,"error":{"code":-32005,"message":"rate limited"}}`)
	html := node(403, `<html>`)
	r.s.RPC = strings.Join([]string{pruned, limited, html, good}, ", ")
	if c, m := r.ask("GET", "/stakers?address="+cold+"&tx="+txn(1), nil); c != 200 {
		t.Errorf("the last node knows it: %d %v", c, m)
	}
	r.s.RPC = limited + "," + html
	if c, _ := r.ask("GET", "/stakers?address="+cold+"&tx="+txn(1), nil); c != 502 {
		t.Errorf("no node answers: %d", c)
	}
	r.s.tries = map[string]int{}
	for range stakerMaxTries {
		r.ask("GET", "/stakers?address="+cold+"&tx=0x1", nil)
	}
	if c, _ := r.ask("GET", "/stakers?address="+cold+"&tx="+txn(1), nil); c != 429 {
		t.Errorf("lookups without end: %d", c)
	}
}

func readText(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
