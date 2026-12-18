package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// hard1ModelsGateway starts a gateway with up as its upstream and returns the
// gateway and the public URL.
func hard1ModelsGateway(t *testing.T, up http.Handler) (*Gateway, string) {
	t.Helper()
	upSrv := httptest.NewServer(up)
	t.Cleanup(upSrv.Close)
	u, err := url.Parse(upSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	usage, _ := OpenUsage("")
	g := NewGateway(Config{Upstream: u, UpstreamKey: "k"}, nil, usage, nil)
	srv := httptest.NewServer(g.Handler())
	t.Cleanup(srv.Close)
	return g, srv.URL
}

// hard1GetModels sends 20 keyless GET /v1/models at once and returns the
// status and body of each.
func hard1GetModels(t *testing.T, base string) ([]int, []string) {
	t.Helper()
	const n = 20
	codes, bodies := make([]int, n), make([]string, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			resp, err := http.Get(base + "/v1/models")
			if err != nil {
				t.Errorf("request %d: %v", i, err)
				return
			}
			defer resp.Body.Close()
			b, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Errorf("read %d: %v", i, err)
				return
			}
			codes[i], bodies[i] = resp.StatusCode, string(b)
		}(i)
	}
	close(start)
	wg.Wait()
	return codes, bodies
}

func TestHard1PublicModelsSingleFlight(t *testing.T) {
	const list = `{"object":"list","data":[{"id":"good","object":"model"}]}`
	var mu sync.Mutex
	hits := 0
	delaying := false
	release := make(chan struct{})
	g, base := hard1ModelsGateway(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		hits++
		if delaying && hits == 20 { // let the old code's 20 fetches all through
			close(release)
		}
		rel, delay := release, delaying
		mu.Unlock()
		if delay {
			select {
			case <-rel:
			case <-time.After(80 * time.Millisecond):
			}
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, list)
	}))

	// Warm the cache, then expire it.
	resp, err := http.Get(base + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("warm request: %d", resp.StatusCode)
	}
	mu.Lock()
	hits = 0
	delaying = true
	release = make(chan struct{})
	mu.Unlock()
	g.pubMu.Lock()
	g.pubAt = time.Now().Add(-2 * publicTTL)
	g.pubMu.Unlock()

	codes, bodies := hard1GetModels(t, base)
	mu.Lock()
	got := hits
	mu.Unlock()
	if got != 1 {
		t.Fatalf("upstream /v1/models fetched %d times, want 1", got)
	}
	for i := range codes {
		if codes[i] != http.StatusOK || bodies[i] != bodies[0] {
			t.Fatalf("response %d: %d %q, want 200 %q", i, codes[i], bodies[i], bodies[0])
		}
	}
	if !strings.Contains(bodies[0], `"good"`) {
		t.Fatalf("unexpected body: %q", bodies[0])
	}
}

func TestHard1PublicModelsFailedRefreshShared(t *testing.T) {
	var mu sync.Mutex
	hits := 0
	release := make(chan struct{})
	_, base := hard1ModelsGateway(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		if hits == 20 { // let the old code's 20 fetches all through
			close(release)
		}
		rel := release
		mu.Unlock()
		select {
		case <-rel:
		case <-time.After(80 * time.Millisecond):
		}
		http.Error(w, "down", http.StatusInternalServerError)
	}))

	codes, bodies := hard1GetModels(t, base)
	mu.Lock()
	got := hits
	mu.Unlock()
	if got != 1 {
		t.Fatalf("upstream /v1/models fetched %d times, want 1", got)
	}
	for i := range codes {
		if codes[i] != http.StatusBadGateway || bodies[i] != bodies[0] {
			t.Fatalf("response %d: %d %q, want 502 %q", i, codes[i], bodies[i], bodies[0])
		}
	}
	if !strings.Contains(bodies[0], `"api_error"`) {
		t.Fatalf("unexpected error body: %q", bodies[0])
	}
}

func TestHard1ParseHF(t *testing.T) {
	accept := []struct{ in, repo, rev string }{
		{"OpenUncensored/DeepSeek-V4.1-Flash-1214-Uncensored@fd9ada7", "OpenUncensored/DeepSeek-V4.1-Flash-1214-Uncensored", "fd9ada7"},
		{"org/name", "org/name", "main"},
		{"a_b/c.d-e@main", "a_b/c.d-e", "main"},
	}
	for _, c := range accept {
		repo, rev, err := parseHF(c.in)
		if err != nil || repo != c.repo || rev != c.rev {
			t.Errorf("parseHF(%q) = %q, %q, %v; want %q, %q, nil", c.in, repo, rev, err, c.repo, c.rev)
		}
	}
	const wantErr = "weights must be a Hugging Face repo as org/name@revision, e.g. OpenUncensored/DeepSeek-V4.1-Flash-1214-Uncensored@fd9ada7"
	reject := []string{
		"../x", "org/..", "org/na%2fme", "org/name@../../x",
		"org//name", ".hidden/x", "org/name@a%20b",
	}
	for _, in := range reject {
		repo, rev, err := parseHF(in)
		if err == nil || err.Error() != wantErr || repo != "" || rev != "" {
			t.Errorf("parseHF(%q) = %q, %q, %v; want the existing error", in, repo, rev, err)
		}
	}
}

func TestHard1WriteJSONAtomic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	v := map[string]any{"hello": "world", "n": 3}
	if err := writeJSONAtomic(path, v); err != nil {
		t.Fatalf("writeJSONAtomic: %v", err)
	}
	raw, _ := json.MarshalIndent(v, "", "  ")
	want := append(raw, '\n')
	got, err := os.ReadFile(path)
	if err != nil || string(got) != string(want) {
		t.Fatalf("file = %q, %v; want %q", got, err, want)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %04o, want 0600", st.Mode().Perm())
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "state.json" {
		t.Fatalf("dir entries = %v, want only state.json (no .tmp left)", entries)
	}

	// A directory that cannot be opened for syncing does not turn a save
	// that is on disk into a failure (a caller would undo it in memory).
	locked := filepath.Join(t.TempDir(), "locked")
	if err := os.Mkdir(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o300); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(locked, 0o700)
	lockedPath := filepath.Join(locked, "state.json")
	if err := writeJSONAtomic(lockedPath, v); err != nil {
		t.Fatalf("a saved file reported as failed: %v", err)
	}
	if got, err := os.ReadFile(lockedPath); err != nil || string(got) != string(want) {
		t.Fatalf("renamed file = %q, %v; want %q", got, err, want)
	}
}
