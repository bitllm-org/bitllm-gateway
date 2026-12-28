package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A key's secret replaced in keys.json (as a newer staker/wallet claim does:
// the hash and prefix keep their lengths, so the file's size is unchanged)
// must stop the old token from working and make the new token work. On a
// machine whose clock ticks coarser than the write rate (Linux inode times
// come from the coarse clock), the replacement carries the same mtime as the
// file the store last looked at, so the store's "same mtime and same size"
// test says nothing changed.
func TestReplacedSecretStillWorks(t *testing.T) {
	f := newFixture(t, Config{}, nil)
	keysPath := filepath.Join(f.dir, "keys.json")
	if resp, body := f.do("POST", chatURL, oaBody, f.bearer()); resp.StatusCode != 200 {
		t.Fatalf("setup: %d %s", resp.StatusCode, body)
	}
	st, err := os.Stat(keysPath)
	if err != nil {
		t.Fatal(err)
	}
	newRaw := make([]byte, 32)
	for i := range newRaw {
		newRaw[i] = byte(i + 1)
	}
	nk, newTok := newKey(newRaw, "test:alice", "")
	err = editKeys(keysPath, func(kf *keyFile) error {
		for _, k := range kf.Keys {
			if k.ID == f.keyID {
				k.Hash, k.Prefix = nk.Hash, nk.Prefix
				return nil
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	st2, err := os.Stat(keysPath)
	if err != nil {
		t.Fatal(err)
	}
	if st2.Size() != st.Size() {
		t.Fatalf("setup: the replacement changed the file size %d -> %d", st.Size(), st2.Size())
	}
	// The replacement landed in the same clock tick as the file the store has.
	if !st2.ModTime().Equal(st.ModTime()) {
		if err := os.Chtimes(keysPath, st.ModTime(), st.ModTime()); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(1100 * time.Millisecond) // the file is looked at once a second
	if resp, body := f.do("POST", chatURL, oaBody, f.bearer()); resp.StatusCode != 401 {
		t.Fatalf("the replaced secret still works: %d %s", resp.StatusCode, body)
	}
	if resp, body := f.do("POST", chatURL, oaBody, hdr{"Authorization": "Bearer " + newTok}); resp.StatusCode != 200 {
		t.Fatalf("the new secret does not work: %d %s", resp.StatusCode, body)
	}
}
