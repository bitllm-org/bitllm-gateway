package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"path/filepath"
	"testing"
	"time"
)

const (
	zzOld = "0xffffffffffffffffffffffffffffffffffffff01"
	zzNew = "0x1111111111111111111111111111111111111102"
)

func zzOffer(key ed25519.PrivateKey, model, payTo string, ts time.Time) *Offer {
	o := &Offer{Node: nodeID(key.Public().(ed25519.PublicKey)), Model: model, Price: Price{In: 1, Out: 2}, Brand: "acme", Weights: "org/m@main", PayTo: payTo, TS: ts.Unix()}
	o.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(key, o.Message()))
	return o
}

func zzYes(string, string) bool      { return true }
func zzHF(string) (HFWeights, error) { return HFWeights{Repo: "org/m", Revision: "c", Hash: "h"}, nil }

// One script: a new model without -pay-to, then the new address on another, in one second.
func TestReviewPayToSameSecond(t *testing.T) {
	ob, _ := OpenOfferBook(filepath.Join(t.TempDir(), "offers.json"))
	_, key, _ := ed25519.GenerateKey(nil)
	now := time.Now()
	for _, o := range []*Offer{zzOffer(key, "a", zzOld, now.Add(-5*time.Minute)), zzOffer(key, "b", "", now), zzOffer(key, "a", zzNew, now)} {
		if err := ob.Accept(o, now, zzYes, zzHF); err != nil {
			t.Fatal(err)
		}
	}
	if got := ob.PayTo()[nodeID(key.Public().(ed25519.PublicKey))]; got != zzNew {
		t.Errorf("paid to %s, the node named %s last", got, zzNew)
	}
}

// The offer that names the new address waits for its weights check (up to 45 s)
// while a later one without an address goes through.
func TestReviewPayToSlowCheck(t *testing.T) {
	ob, _ := OpenOfferBook(filepath.Join(t.TempDir(), "offers.json"))
	_, key, _ := ed25519.GenerateKey(nil)
	now := time.Now()
	if err := ob.Accept(zzOffer(key, "a", zzOld, now.Add(-5*time.Minute)), now, zzYes, zzHF); err != nil {
		t.Fatal(err)
	}
	in, goOn, done := make(chan bool), make(chan bool), make(chan error)
	go func() {
		done <- ob.Accept(zzOffer(key, "a", zzNew, now.Add(-20*time.Second)), now, zzYes, func(s string) (HFWeights, error) { in <- true; <-goOn; return zzHF(s) })
	}()
	<-in
	if err := ob.Accept(zzOffer(key, "b", "", now), now, zzYes, zzHF); err != nil {
		t.Fatal(err)
	}
	goOn <- true
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := ob.PayTo()[nodeID(key.Public().(ed25519.PublicKey))]; got != zzNew {
		t.Errorf("paid to %s, the only address named since is %s", got, zzNew)
	}
}

// Stored by the old version with a non-ASCII brand: withdraw must work, list stays.
func TestReviewOldBrand(t *testing.T) {
	ob, _ := OpenOfferBook(filepath.Join(t.TempDir(), "offers.json"))
	_, key, _ := ed25519.GenerateKey(nil)
	now := time.Now()
	o := zzOffer(key, "a", zzOld, now.Add(-5*time.Minute))
	o.Brand = "Café"
	ob.m[offerName(o.Model, o.Node)] = o
	w := &Offer{Node: o.Node, Model: "a", Brand: "Café", Withdraw: true, TS: now.Unix()}
	w.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(key, w.Message()))
	if err := ob.Accept(w, now, zzYes, zzHF); err != nil || len(ob.List()) != 0 || ob.PayTo()[o.Node] != zzOld {
		t.Fatal(err, ob.List(), ob.PayTo())
	}
}
