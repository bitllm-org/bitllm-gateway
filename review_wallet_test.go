package main

import (
	"testing"
	"time"
)

// Before this version an address with a staker key got a second key on /wallets
// while the stakers' offer was off. It uses that second one, W.
func zzTwoKeys(t *testing.T) (r *walletRig, w *Key) {
	r = newWalletRig(t, []int64{5}, map[int64][2]string{5: {"1", "1"}})
	if code, m := r.wclaim(5); code != 201 {
		t.Fatal(code, m)
	}
	w, _ = newKey([]byte("0123456789abcdef0123456789abcdef"), walletOwner(r.w.mac, "ethereum", r.addr[5]), "")
	w.Claimed, w.DailyTokens, w.MaxConcurrent = r.now.Add(time.Hour).UTC(), 500, 2
	if err := editKeys(r.s.keysPath, func(kf *keyFile) error { kf.Keys = append(kf.Keys, w); return nil }); err != nil {
		t.Fatal(err)
	}
	r.now = r.now.Add(2 * time.Hour)
	r.w.stakers, r.g.stakers = nil, nil
	return r, w
}

func TestReviewTwoOldKeysReclaim(t *testing.T) {
	r, w := zzTwoKeys(t)
	code, m := r.wclaim(5)
	if code != 201 || m["id"] != w.ID {
		t.Errorf("lost the key in use (%s, with its balance): claiming again gave %d %v", w.ID, code, m["id"])
	}
	if r.key(w.ID).Hash == w.Hash {
		t.Error("the lost secret still works after a new claim")
	}
}

func TestReviewTwoOldKeysBanned(t *testing.T) {
	r, w := zzTwoKeys(t)
	if err := RevokeKey(r.s.keysPath, w.ID, whyAbuse); err != nil {
		t.Fatal(err)
	}
	if code, m := r.wclaim(5); code != 403 {
		t.Errorf("the address's key was revoked for abuse, a new claim got %d %v", code, m["id"])
	}
}
