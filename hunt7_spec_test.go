package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// The file changes again right after the watcher has read it: what was read is
// what gets loaded, so the last good content is always picked up.
func TestSpecLoadsWhatItRead(t *testing.T) {
	dir := t.TempDir()
	initPath := filepath.Join(dir, "init.json")
	writeSpec(t, initPath, fmt.Sprintf(specJSON, "0.005"))
	sp, err := LoadSpec(initPath)
	if err != nil {
		t.Fatal(err)
	}
	g := &Gateway{}
	g.setSpec(sp)

	path := filepath.Join(dir, "pool.json")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	good := fmt.Sprintf(specJSON, "0.02")
	bad := good[:len(good)/2]
	go func() {
		serve := func(s string) bool {
			f, err := os.OpenFile(path, os.O_WRONLY, 0)
			if err != nil {
				return false // the test is over and its folder gone
			}
			f.WriteString(s)
			f.Close()
			time.Sleep(20 * time.Millisecond)
			return true
		}
		serve(good)
		serve(bad)
		for serve(good) {
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go g.watchSpec(ctx, path, 20*time.Millisecond)

	for end := time.Now().Add(time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if g.sellPrice("m").In == 0.02 {
			return
		}
	}
	t.Fatalf("the good pool spec served after a failed load was never applied: price in = %v, want 0.02", g.sellPrice("m").In)
}
