package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"math/rand"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The payout address is the one the node named last, whatever order offers come in.
func TestReview2OfferOrderOracle(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	for round := 0; round < 150 && !t.Failed(); round++ {
		ob, _ := OpenOfferBook(filepath.Join(t.TempDir(), "o.json"))
		_, key, _ := ed25519.GenerateKey(nil)
		now := time.Now()
		ts := r.Perm(400)
		var want string
		wantAt := int64(0)
		log := ""
		for i := 0; i < 10; i++ {
			o := signedOffer(key, fmt.Sprintf("tee/m%d", r.Intn(3)), Price{Out: 1}, "", now.Add(-time.Duration(ts[i])*time.Second))
			if r.Intn(2) == 0 {
				o.PayTo = "0x" + strings.Repeat(fmt.Sprintf("%02x", 1+r.Intn(200)), 20)
			}
			o.Withdraw = r.Intn(4) == 0 && ob.m[offerName(o.Model, o.Node)] != nil
			o.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(key, o.Message()))
			named := o.PayTo
			err := ob.Accept(o, now, func(string, string) bool { return true }, func(string) (HFWeights, error) { return HFWeights{Hash: "h"}, nil })
			log += fmt.Sprintf("%s ts-%d pay=%.6s wd=%v err=%v\n", o.Model, ts[i], named, o.Withdraw, err != nil)
			if err == nil && named != "" && o.TS > wantAt {
				want, wantAt = named, o.TS
			}
			ob, _ = OpenOfferBook(ob.path)
			if got := ob.PayTo()[o.Node]; got != want {
				t.Errorf("pay to %s, want %s after\n%s", got, want, log)
				break
			}
		}
	}
}

// A confirmed payment whose block time stays unknown for days is credited once it is known.
func TestReview2NoTimePaymentCredited(t *testing.T) {
	sc, short := bhShortBlockTime(t)
	now := scanEpoch
	b := scanOpen(t, t.TempDir(), sc, func() time.Time { return now })
	inv := scanInvoice(t, b, "k1", 5)
	sc.setBlockTime(990, scanEpoch.Add(10*time.Minute))
	sc.addLog(scanLog{Tx: "0xpay", Index: 0, Block: 990, Units: inv.Units})
	short.Store(true)
	for i := 0; i < 24*5; i++ {
		now = now.Add(time.Hour)
		scanOnce(t, b)
	}
	scanInvoice(t, b, "k2", 5) // any new invoice prunes the old one
	short.Store(false)
	scanOnce(t, b)
	if b.Balance("k1") != inv.Units {
		t.Errorf("paid 10 minutes after the invoice; when the time is known again: balance %d, unmatched %+v", b.Balance("k1"), b.st.Unmatched)
	}
}

// An address with two keys: every way to claim gives the offer's own key; one ended: none.
func TestReview2TwoKeys(t *testing.T) {
	for _, order := range [][]string{{"wallet", "staker"}, {"staker", "wallet"}} {
		for _, dead := range []string{"", "wallet", "staker"} {
			kf := &keyFile{}
			for _, o := range order {
				k := &Key{ID: o, Owner: o}
				if o == dead {
					k.Revoked = time.Now()
				}
				kf.Keys = append(kf.Keys, k)
			}
			for _, own := range order {
				old, err := addressKey(kf, own, "wallet", "staker")
				if dead != "" && err == nil || dead == "" && (err != nil || old.ID != own) {
					t.Errorf("%v dead=%q own=%s: %v %v", order, dead, own, old, err)
				}
			}
		}
	}
}
