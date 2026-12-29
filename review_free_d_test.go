package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"path/filepath"
	"testing"
	"time"
)

func TestFree3WithdrawPayTo(t *testing.T) {
	p := filepath.Join(t.TempDir(), "offers.json")
	ob, _ := OpenOfferBook(p)
	_, key, _ := ed25519.GenerateKey(nil)
	now := time.Now()
	node := nodeID(key.Public().(ed25519.PublicKey))
	do := func(model, to string, gone bool, age int) error {
		o := zzOffer(key, model, to, now.Add(-time.Duration(age)*time.Second))
		o.Withdraw = gone
		o.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(key, o.Message()))
		return ob.Accept(o, now, zzYes, zzHF)
	}
	if do("a", payA, true, 60) == nil {
		t.Error("never offered: accepted")
	}
	if err := do("a", payA, false, 50); err != nil {
		t.Fatal(err)
	}
	if do("b", payB, true, 40) == nil || ob.PayTo()[node] != payA {
		t.Error("typo accepted")
	}
	if err := do("a", payB, true, 30); err != nil || ob.PayTo()[node] != payB {
		t.Error("withdraw", err)
	}
	ob, _ = OpenOfferBook(p)
	if err := do("a", payA, true, 20); err != nil || ob.PayTo()[node] != payA {
		t.Error("again, after a restart", err)
	}
	if err := do("b", "", true, 10); err != nil {
		t.Error("without address", err)
	}
}
