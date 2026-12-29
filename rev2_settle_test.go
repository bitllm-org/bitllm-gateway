package main

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// No gas on ethereum: a refund on base still goes out, and nobody is paid on ethereum.
func TestReview2SettleRefundsWithoutPayoutGas(t *testing.T) {
	bothShowPaid(t)
	c, sent := settleFixture(t)
	_ = sent
	b, _ := newTestBilling(t, c.data)
	b.mu.Lock()
	b.st.Balances["k1"] = 3_000_000
	b.mu.Unlock()
	if _, err := b.RequestRefund("k1", "base", "0x1234567890abcdef1234567890abcdef12345678"); err != nil {
		t.Fatal(err)
	}
	admin := httptest.NewServer(b.AdminHandler("tok", func(string) bool { return true }))
	defer admin.Close()
	t.Setenv("BITLLM_GW_ADMIN_TOKEN", "tok")
	bin := t.TempDir()
	log, cast, hash := filepath.Join(bin, "args"), filepath.Join(bin, "cast"), "0x"+strings.Repeat("a", 64)
	os.WriteFile(cast, []byte("#!/bin/sh\necho \"$@\" >> "+log+"\ncase \"$*\" in\n gas-price*) echo 100000000;;\n balance*base*) echo 1000000000000000;;\n balance*) echo 0;;\n"+
		" call*) echo 50000000;;\n mktx*) echo 0xf86b01;;\n keccak*) echo "+hash+";;\n publish*) echo "+hash+";;\n receipt*) echo '1 (success)';;\nesac\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "address"), []byte(testPayTo), 0o600)
	if err := settleCmd([]string{"-data", c.data, "-spec", c.specPath, "-node", c.node, "-admin", admin.URL, "-wallet", filepath.Join(bin, "account.words"),
		"-cast", cast, "-chain", "ethereum", "-refunds", "-payouts"}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(log)
	if b.st.Refunds[0].PaidTx == "" || strings.Count(string(raw), "mktx") != 1 {
		t.Errorf("refund %+v\n%s", b.st.Refunds[0], raw)
	}
	if _, err := os.Stat(filepath.Join(c.data, "payouts-ledger.json")); err == nil {
		t.Error("a payout run was recorded")
	}
}
