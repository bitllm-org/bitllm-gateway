package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPayWithETH(t *testing.T) {
	calls, fail := 0, false
	rpc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if fail {
			http.Error(w, "down", 500)
			return
		}
		// $100 costs 0.05 ETH
		json.NewEncoder(w).Encode(map[string]any{"result": fmt.Sprintf("0x%064x", int64(50_000_000_000_000_000)) + strings.Repeat("0", 192)})
	}))
	defer rpc.Close()
	c := defaultChains[0]
	c.RPC = rpc.URL
	b, err := OpenBilling(filepath.Join(t.TempDir(), "b.json"), testPayTo, []ChainCfg{c}, 1, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	b.now = func() time.Time { return now }
	inv, err := b.NewInvoice("k", "ethereum", 10)
	if err != nil {
		t.Fatal(err)
	}
	p := b.ethPay(context.Background(), inv)
	if p == nil || p.To != c.Router || p.ChainID != 1 {
		t.Fatalf("payment %+v", p)
	}
	if !strings.HasPrefix(p.ValueETH, "0.00505") { // 0.005 + 1%
		t.Fatalf("value %s", p.ValueETH)
	}
	if !strings.Contains(p.Data, wordA(testPayTo)+wordN(inv.Units)) {
		t.Fatal("the swap must deliver exactly the invoice to the pool address")
	}
	if b.ethPay(context.Background(), inv); calls != 1 {
		t.Fatalf("%d quotes, want one shared", calls)
	}
	now = now.Add(invoiceTTL - time.Minute)
	if p = b.ethPay(context.Background(), inv); p == nil || p.ValidTo.After(inv.Expires) {
		t.Fatalf("must not outlive the invoice: %+v", p)
	}
	if _, ok := b.invoiceOf("other", inv.ID); ok {
		t.Fatal("another key read the invoice")
	}
	// No quote: the invoice still works in USDC.
	fail, now = true, now.Add(30*time.Second)
	v := b.invoiceView(context.Background(), *inv)
	if v["pay_with_eth"] != nil || v["amount"] == "" {
		t.Fatalf("%v", v)
	}
	if now = now.Add(time.Hour); b.ethPay(context.Background(), inv) != nil {
		t.Fatal("expired invoice offered in ETH")
	}
}
