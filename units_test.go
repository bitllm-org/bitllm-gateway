package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Amounts over maxUnits are left out of the books.
func TestAmountsOverMaxUnits(t *testing.T) {
	dir := t.TempDir()
	const pool = "0x1234567890abcdef1234567890abcdef12345678"
	b, err := OpenBilling(filepath.Join(dir, "billing.json"), pool, []ChainCfg{{Name: "ethereum", RPC: "http://main", VerifyRPC: "http://verify",
		Token: "0xtoken", Symbol: "USDC", Confirmations: 5, Overlap: 50, EthUSDFeed: "0xfeed"}}, 1, 0.25, 4)
	if err != nil {
		t.Fatal(err)
	}
	var logs, txs []string
	for i := range 3 {
		logs = append(logs, fmt.Sprintf(`{"address":"0xtoken","blockNumber":"0x3de","transactionHash":"0xa%d","logIndex":"0x1","topics":["%s","0x%064x","0x%024d%s"],"data":"0x7fffffffffffffff"}`, i, transferSig, 5, 0, pool[2:]))
		txs = append(txs, fmt.Sprintf(`{"hash":"0xc%d","from":"0x5","to":"%s","value":"0x1dcd64fffffffffe2329b00","blockNumber":"0x3df"}`, i, pool)) // MaxInt64 gwei
	}
	b.client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		var q struct{ Method string }
		json.NewDecoder(r.Body).Decode(&q)
		res := "null"
		if r.URL.Host == "main" {
			res = map[string]string{"eth_blockNumber": `"0x3e8"`, "eth_getLogs": "[" + strings.Join(logs, ",") + "]", "eth_getBalance": `"0x0"`,
				"eth_getBlockByNumber":      `{"timestamp":"0x6950","transactions":[` + strings.Join(txs, ",") + `]}`,
				"eth_getTransactionReceipt": `{"status":"0x1"}`}[q.Method]
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"result":` + res + `}`))}, nil
	})}
	b.SetETHPrice(2000, time.Now())
	b.st.Balances["k"] = 5_000_000
	for range 2 {
		b.scan(context.Background(), b.chains["ethereum"])
		b.scanETH(context.Background(), b.chains["ethereum"])
	}
	b.mu.Lock()
	b.saveLocked()
	b.mu.Unlock()
	usdc, gwei, err := (&settleCfg{data: dir}).heldForBuyers()
	if err != nil || usdc != 5_000_000 || gwei != 0 {
		t.Fatalf("%d micro-USDC and %d gwei, want 5000000 and 0 (%v)", usdc, gwei, err)
	}
}
