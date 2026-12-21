package main

import (
	"path/filepath"
	"testing"
)

// Without -spec the gateway serves every model the node offers, as the flag's
// help says, also with an offer book open and after an offer comes in.
func TestNoSpecServesEveryModel(t *testing.T) {
	g := &Gateway{}
	ob, err := OpenOfferBook(filepath.Join(t.TempDir(), "offers.json"))
	if err != nil {
		t.Fatal(err)
	}
	g.offers = ob
	g.setSpec(nil)
	if g.sp() != nil {
		t.Fatal("no spec became an empty one, which refuses every model")
	}
	g.refreshSpec()
	if g.sp() != nil {
		t.Fatal("an offer turned no spec into one that refuses every other model")
	}
}
