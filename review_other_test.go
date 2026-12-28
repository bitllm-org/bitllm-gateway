package main

import (
	"crypto/ed25519"
	"testing"
	"time"
)

// A confirmed payment whose block time could not be read for a day waits "as
// long as it takes"; one failed answer of the second RPC must not end that.
func TestReviewNoTimeThenOneHiccup(t *testing.T) {
	sc, short := bhShortBlockTime(t)
	now := scanEpoch
	b := scanOpen(t, t.TempDir(), sc, func() time.Time { return now })
	inv := scanInvoice(t, b, "k1", 5)
	sc.setBlockTime(990, scanEpoch.Add(10*time.Minute))
	sc.addLog(scanLog{Tx: "0xpay", Index: 0, Block: 990, Units: inv.Units})
	short.Store(true)
	scanOnce(t, b)
	now = scanEpoch.Add(25 * time.Hour)
	scanOnce(t, b)
	if len(b.st.Pending) != 1 {
		t.Fatalf("at 25 h: pending %d unmatched %+v", len(b.st.Pending), b.st.Unmatched)
	}
	sc.setKnown(map[string]bool{}) // the second RPC misses the receipt once
	scanOnce(t, b)
	sc.setKnown(nil)
	short.Store(false)
	scanOnce(t, b)
	if b.Balance("k1") == 0 {
		t.Fatalf("never credited: unmatched %+v", b.st.Unmatched)
	}
}

// Two keys of one address, one of them ended: neither offer may renew the other.
func TestReviewTwoKeysOneEnded(t *testing.T) {
	for _, staker := range []bool{true, false} {
		r := newWalletRig(t, []int64{31}, nil)
		addr := r.addr[31]
		ended := time.Now()
		err := editKeys(r.s.keysPath, func(kf *keyFile) error {
			a, _ := newKey([]byte("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), stakerOwner(r.s.mac, addr), "")
			c, _ := newKey([]byte("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"), walletOwner(r.s.mac, "ethereum", addr), "")
			c.Revoked = ended
			kf.Keys = append(kf.Keys, a, c)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if staker {
			_, _, err = r.s.issue(addr, "", r.now)
		} else {
			_, _, err = r.w.issue(r.eth, addr, true, r.now)
		}
		if err != errStakerBanned {
			t.Errorf("via /stakers=%v: %v, want refused", staker, err)
		}
	}
}

func TestReviewPayToOrders(t *testing.T) {
	_, key, _ := ed25519.GenerateKey(nil)
	A, B := "0x1111111111111111111111111111111111111111", "0x2222222222222222222222222222222222222222"
	base := time.Now().Add(-5 * time.Minute)
	type st struct {
		model, to string
		at        int
		gone      bool
	}
	steps := []st{{"m1", A, 10, false}, {"m2", B, 20, false}, {"m1", "", 30, false}, {"m3", "", 40, false}, {"m1", "", 50, true}}
	var perm func(done, left []st)
	perm = func(done, left []st) {
		if len(left) > 0 {
			for i := range left {
				l := append(append([]st{}, left[:i]...), left[i+1:]...)
				perm(append(append([]st{}, done...), left[i]), l)
			}
			return
		}
		path := t.TempDir() + "/o.json"
		ob, _ := OpenOfferBook(path)
		var node string
		okB := false
		for _, s := range done {
			o := signedOffer(key, s.model, Price{In: 1, Out: 1}, "x", base.Add(time.Duration(s.at)*time.Second))
			o.PayTo, o.Withdraw, o.Weights = s.to, s.gone, "a/b@c"
			o.PayToTS = 1 << 40 // unsigned: a sender may put anything
			o.Sig = signAgain(key, o)
			node = o.Node
			err := ob.Accept(o, time.Now(), func(string, string) bool { return true }, func(string) (HFWeights, error) { return HFWeights{Hash: "h"}, nil })
			okB = okB || err == nil && s.to == B
			ob, _ = OpenOfferBook(path)
		}
		if okB && ob.PayTo()[node] != B {
			t.Errorf("%v: pays %s", done, ob.PayTo()[node])
		}
	}
	perm(nil, steps)
}
