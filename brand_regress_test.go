package main

import (
	"strings"
	"testing"
)

// Buyers pin providers by brand, so a brand belongs to one node (TEE models
// aside) and "BitLLM" to the pool's own hardware only.
func TestBrandTaken(t *testing.T) {
	ob := &OfferBook{m: map[string]*Offer{}, Trusted: func(n string) bool { return n == "ring" }}
	ob.m["a"] = &Offer{Node: "ring", Model: "ds", Brand: "BitLLM ring"}
	ob.m["b"] = &Offer{Node: "phala1", Model: "tee/ds", Brand: "Phala"}
	ob.m["c"] = &Offer{Node: "acme", Model: "qwen", Brand: "Acme"}
	ob.m["d"] = &Offer{Node: "gone", Model: "glm", Brand: "Gone", Withdraw: true}
	for _, c := range []struct {
		o    Offer
		want string // "" = allowed, else a substring of the error
	}{
		{Offer{Node: "ring", Model: "ds2", Brand: "BitLLM ring"}, ""},
		{Offer{Node: "evil", Model: "ds", Brand: "BitLLM ring"}, "reserved"},
		{Offer{Node: "evil", Model: "ds", Brand: "bitllm-Studio"}, "reserved"},
		{Offer{Node: "evil", Model: "ds", Brand: "B i t L L M"}, "reserved"},
		{Offer{Node: "phala2", Model: "tee/ds", Brand: "Phala"}, ""},
		{Offer{Node: "evil", Model: "ds", Brand: "phala"}, "already used"},
		{Offer{Node: "evil", Model: "qwen", Brand: "ACME!"}, "already used"},
		{Offer{Node: "acme", Model: "qwen2", Brand: "Acme"}, ""},
		{Offer{Node: "evil", Model: "glm", Brand: "Gone"}, ""},
		{Offer{Node: "evil", Model: "ds", Brand: ""}, ""},
	} {
		err := ob.brandTakenLocked(&c.o)
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%+v: err %v, want %q", c.o, err, c.want)
		}
	}
}
