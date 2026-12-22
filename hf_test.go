package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeHF serves one public repo (org/model, commit abc123) with two shards
// listed in model.safetensors.index.json and an edit file that is not.
func fakeHF(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/models/org/private/"):
			json.NewEncoder(w).Encode(map[string]any{"sha": "x", "private": true})
		case strings.HasPrefix(r.URL.Path, "/api/models/org/model/revision/"):
			json.NewEncoder(w).Encode(map[string]any{"sha": "abc123", "private": false, "siblings": []any{
				map[string]any{"rfilename": "model.safetensors.index.json"},
				map[string]any{"rfilename": "a.safetensors", "lfs": map[string]any{"sha256": strings.Repeat("a", 64)}},
				map[string]any{"rfilename": "b.safetensors", "lfs": map[string]any{"sha256": strings.Repeat("b", 64)}},
				map[string]any{"rfilename": "edit.safetensors", "lfs": map[string]any{"sha256": strings.Repeat("e", 64)}},
			}})
		case strings.HasPrefix(r.URL.Path, "/api/models/org/lora/revision/"):
			json.NewEncoder(w).Encode(map[string]any{"sha": "def456", "siblings": []any{
				map[string]any{"rfilename": "adapter_model.safetensors", "lfs": map[string]any{"sha256": strings.Repeat("c", 64)}}}})
		case r.URL.Path == "/org/model/resolve/abc123/model.safetensors.index.json":
			json.NewEncoder(w).Encode(map[string]any{"weight_map": map[string]string{"x": "a.safetensors", "y": "b.safetensors", "z": "a.safetensors"}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestHFChecker(t *testing.T) {
	c := NewHFChecker()
	c.Base = fakeHF(t).URL
	w, err := c.Check(context.Background(), "org/model@main")
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256([]byte(strings.Repeat("a", 64) + "  a.safetensors\n" + strings.Repeat("b", 64) + "  b.safetensors\n"))
	if w.Revision != "abc123" || w.Files != 2 || w.Hash != hex.EncodeToString(h[:]) {
		t.Fatalf("got %+v (edit.safetensors must not count)", w)
	}
	if _, err := c.Check(context.Background(), "org/private@main"); err == nil {
		t.Fatal("private repo accepted")
	}
	if _, err := c.Check(context.Background(), "org/missing@main"); err == nil {
		t.Fatal("missing repo accepted")
	}
	if _, err := c.Check(context.Background(), "not-a-repo"); err == nil {
		t.Fatal("bad name accepted")
	}
	// a LoRA on public base weights: both public, and not the base's hash
	l, err := c.Check(context.Background(), "org/model@main+org/lora@main")
	if err != nil || l.Hash == w.Hash || l.String() != "org/model@abc123+org/lora@def456" {
		t.Fatalf("adapter: %+v %v", l, err)
	}
	for _, bad := range []string{"org/model@main+org/private@main", "org/model@main+", "org/model@main+org/lora@main+org/lora@main"} {
		if _, err := c.Check(context.Background(), bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}
