package main

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// bhCast is a fake cast that logs its arguments and answers gas-price and the
// four verbs of send: mktx, keccak, publish and receipt.
func bhCast(t *testing.T) (*settleCfg, string) {
	dir := t.TempDir()
	log := filepath.Join(dir, "args")
	cast := filepath.Join(dir, "cast")
	hash := "0x" + strings.Repeat("a", 64)
	script := "#!/bin/sh\necho \"$@\" >> " + log + "\ncase \"$1\" in\n" +
		" gas-price) echo 100000000;;\n" +
		" mktx) echo 0xf86b01;;\n" +
		" keccak) echo " + hash + ";;\n" +
		" publish) echo " + hash + ";;\n" +
		" receipt) echo '1 (success)';;\n" +
		"esac\n"
	if err := os.WriteFile(cast, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return &settleCfg{data: dir, cast: cast, mnemonic: filepath.Join(dir, "account.words")}, log
}

// A buyer's ETH held on ethereum is money in the ethereum wallet, not in the
// base wallet. It must not stop a USDC refund requested on base, whose
// transfer pays its gas from the ETH the pool holds on base.
func TestBaseRefundNotBlockedByETHElsewhere(t *testing.T) {
	bothShowPaid(t)
	dir := t.TempDir()
	b, _ := newTestBilling(t, dir) // one chain: base
	b.mu.Lock()
	b.st.Balances["k1"] = 3_000_000
	b.st.ETH["ethbuyer"] = 5_000_000 // 0.005 ETH a buyer holds on ethereum
	b.mu.Unlock()
	if _, err := b.RequestRefund("k1", "base", "0x1234567890abcdef1234567890abcdef12345678"); err != nil {
		t.Fatal(err)
	}
	admin := httptest.NewServer(b.AdminHandler("tok", func(string) bool { return true }))
	defer admin.Close()
	c, log := bhCast(t)
	c.data = dir
	c.admin, c.adminToken = admin.URL, "tok"
	// The pool wallet on base holds $50 of its own USDC and 0.001 ETH for gas:
	// ten times the 0.000195 ETH a USDC transfer needs at 1 gwei.
	c.walletFn = func(ChainCfg) (int64, int64, error) { return 50_000_000, 1_000_000, nil }
	if err := settleRefunds(c); err != nil {
		t.Fatal(err)
	}
	if len(b.st.Refunds) != 1 || b.st.Refunds[0].PaidTx == "" {
		raw, _ := os.ReadFile(log)
		t.Fatalf("refund on base not sent: refunds %+v, cast calls %q", b.st.Refunds, strings.Split(strings.TrimSpace(string(raw)), "\n"))
	}
}

// Same setup with no buyer holding ETH: the base refund goes out, so the rest
// of the settle path (gas check, journal, transfer, mark paid) works.
func TestBaseRefundGoesOutWithoutETHElsewhere(t *testing.T) {
	bothShowPaid(t)
	dir := t.TempDir()
	b, _ := newTestBilling(t, dir)
	b.mu.Lock()
	b.st.Balances["k1"] = 3_000_000
	b.mu.Unlock()
	if _, err := b.RequestRefund("k1", "base", "0x1234567890abcdef1234567890abcdef12345678"); err != nil {
		t.Fatal(err)
	}
	admin := httptest.NewServer(b.AdminHandler("tok", func(string) bool { return true }))
	defer admin.Close()
	c, _ := bhCast(t)
	c.data = dir
	c.admin, c.adminToken = admin.URL, "tok"
	c.walletFn = func(ChainCfg) (int64, int64, error) { return 50_000_000, 1_000_000, nil }
	if err := settleRefunds(c); err != nil {
		t.Fatal(err)
	}
	if len(b.st.Refunds) != 1 || b.st.Refunds[0].PaidTx == "" {
		t.Fatalf("refund on base not sent: %+v", b.st.Refunds)
	}
}
