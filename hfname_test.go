package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A repo whose one weight file is named with a newline must not hash the same
// as the two-file repo whose shards it imitates: the hash stands for the set of
// weight files the model loads ("One name stands for one set of weights"), so a
// provider offering these other weights under the pool's model name must be
// refused, not listed in the route.
func TestWeightsHashFileNameNewline(t *testing.T) {
	shaA := strings.Repeat("a", 64)
	shaB := strings.Repeat("b", 64)
	// The pool's model: two shards a.safetensors and b.safetensors.
	realHash := sha256.Sum256([]byte(shaA + "  a.safetensors\n" + shaB + "  b.safetensors\n"))
	// One file named so that its sha256sum-style line reads as those two lines.
	newlineName := "a.safetensors\n" + shaB + "  b.safetensors"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/models/org/fake/revision/"):
			json.NewEncoder(w).Encode(map[string]any{"sha": "2222222222222222222222222222222222222222", "siblings": []any{
				map[string]any{"rfilename": "model.safetensors.index.json"},
				map[string]any{"rfilename": newlineName, "lfs": map[string]any{"sha256": shaA}},
			}})
		case r.URL.Path == "/org/fake/resolve/2222222222222222222222222222222222222222/model.safetensors.index.json":
			json.NewEncoder(w).Encode(map[string]any{"weight_map": map[string]string{"x": newlineName}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	f := newFixture(t, Config{}, nil)
	b, _ := newTestBilling(t, f.dir)
	f.gw.billing = b
	ob, _ := OpenOfferBook(filepath.Join(f.dir, "offers.json"))
	f.gw.offers = ob
	ob.PoolWeights = f.gw.poolWeights
	f.gw.workPath, f.gw.keysPath = filepath.Join(f.dir, "work.jsonl"), filepath.Join(f.dir, "keys.json")
	f.gw.hf.Base = srv.URL
	wl, _ := OpenWorkLog(f.gw.workPath)
	f.gw.work = wl
	f.gw.setSpec(&PoolSpec{Models: map[string]*ModelSpec{"good": {Brand: "ring", Sell: Price{In: 1, Out: 2},
		WeightsSHA256: hex.EncodeToString(realHash[:])}}})

	_, key, _ := ed25519.GenerateKey(nil)
	node := nodeID(key.Public().(ed25519.PublicKey))
	f.up.peers = map[string][]string{"good": {node}}
	o := &Offer{Node: node, Model: "good", Price: Price{In: 3, Out: 9}, Brand: "acme",
		Weights: "org/fake@main", TS: time.Now().Unix()}
	o.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(key, o.Message()))
	js, _ := json.Marshal(o)
	resp, body := f.do("POST", "/providers/offer", string(js), nil)
	if resp.StatusCode != 400 || !strings.Contains(body, "bad weight file name") {
		t.Fatalf("the offer with one newline-named file was listed under the standard model: %d %s", resp.StatusCode, body)
	}
}
