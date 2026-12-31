package main

import "testing"

// The shipped example spec, named in README and serve's -spec help, must load.
func TestPoolExampleLoads(t *testing.T) {
	if _, err := LoadSpec("pool.example.json"); err != nil {
		t.Fatalf("pool.example.json does not load: %v", err)
	}
}
