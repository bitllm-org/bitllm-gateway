package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

const (
	smallIndex = `{"metadata":{"total_size":7,"x":[{"weight_map":{"q":"no"}}]},"weight_map":{"x":"a.safetensors","y":"b.safetensors","z":"a.safetensors"}}`
	lfsPointer = "version https://git-lfs.github.com/spec/v1\noid sha256:00\nsize 5\n"
)

// indexedRepo is Hugging Face with one repo of two weight files and a third the
// index does not name. Every host name leads to it, over TLS, so the checker
// runs with its own rules. lfs is what the metadata says of the index ("" = not
// in LFS), and from is where /resolve/ sends the reader ("" = nowhere).
func indexedRepo(t *testing.T, index io.WriterTo, lfs, from string) (c *HFChecker, asked *[]string) {
	asked = new([]string)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const file = "/org/model/%s/abc123/model.safetensors.index.json"
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/models/org/model/revision/"):
			files := []any{map[string]any{"rfilename": "model.safetensors.index.json"}}
			if lfs != "" {
				files = []any{json.RawMessage(`{"rfilename":"model.safetensors.index.json","lfs":` + lfs + `}`)}
			}
			for _, f := range []string{"a", "b", "edit"} {
				files = append(files, map[string]any{"rfilename": f + ".safetensors", "lfs": map[string]any{"sha256": strings.Repeat(f[:1], 64)}})
			}
			json.NewEncoder(w).Encode(map[string]any{"sha": "abc123", "siblings": files})
		case r.URL.Path == fmt.Sprintf(file, "raw") && lfs != "":
			io.WriteString(w, lfsPointer)
		case r.URL.Path == fmt.Sprintf(file, "resolve") && from != "":
			http.Redirect(w, r, from, http.StatusFound)
		case r.URL.Path == fmt.Sprintf(file, "resolve"), r.URL.Path == "/blob":
			index.WriteTo(w)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}}
	t.Cleanup(tr.CloseIdleConnections)
	c = NewHFChecker()
	c.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		*asked = append(*asked, r.URL.Scheme+"://"+r.URL.Host)
		return tr.RoundTrip(r)
	})
	return c, asked
}

type doc string

func (s doc) WriteTo(w io.Writer) (int64, error) {
	n, err := io.WriteString(w, string(s))
	return int64(n), err
}

// filler writes before, then n bytes of piece over and over, then after.
type filler struct {
	before, piece, after string
	n                    int
}

func (f filler) WriteTo(w io.Writer) (int64, error) {
	io.WriteString(w, f.before)
	block := strings.Repeat(f.piece, 1+64<<10/len(f.piece))
	for sent := 0; sent < f.n; sent += len(block) {
		if _, err := io.WriteString(w, block); err != nil {
			return 0, err
		}
	}
	io.WriteString(w, f.after)
	return 0, nil
}

func lfsOf(s string) string {
	h := sha256.Sum256([]byte(s))
	return fmt.Sprintf(`{"sha256":%q,"size":%d}`, hex.EncodeToString(h[:]), len(s))
}

func TestHFIndex(t *testing.T) {
	want := sha256.Sum256([]byte(strings.Repeat("a", 64) + "  a.safetensors\n" + strings.Repeat("b", 64) + "  b.safetensors\n"))
	for name, tc := range map[string]struct {
		index     io.WriterTo
		lfs, from string
		err       string // "" = accepted
	}{
		"in git":                 {index: doc(smallIndex)},
		"in LFS":                 {index: doc(smallIndex), lfs: lfsOf(smallIndex)},
		"in LFS, from the CDN":   {index: doc(smallIndex), lfs: lfsOf(smallIndex), from: "https://us.aws.cdn.hf.co/blob?X=1"},
		"relative redirect":      {index: doc(smallIndex), from: "/blob"},
		"64 MB":                  {index: filler{`{"weight_map":{"y":"b.safetensors"`, `,"` + strings.Repeat("x", 2000) + `":"a.safetensors"`, `}}`, 64 << 20}},
		"wrong hash":             {index: doc(smallIndex + " "), lfs: lfsOf(smallIndex), err: "sha256"},
		"wrong hash from CDN":    {index: doc(smallIndex + "\n"), lfs: lfsOf(smallIndex), from: "https://cdn-lfs.huggingface.co/blob", err: "sha256"},
		"too large":              {index: filler{`{"weight_map":{"y":"b.safetensors"`, `,"` + strings.Repeat("x", 2000) + `":"a.safetensors"`, `}}`, maxHFIndex}, err: "larger than the 128 MB"},
		"too large, says so":     {index: doc(smallIndex), lfs: fmt.Sprintf(`{"sha256":"x","size":%d}`, maxHFIndex+1), err: "larger than the 128 MB"},
		"another domain":         {index: doc(smallIndex), from: "https://example.com/blob", err: "not its own"},
		"a domain that looks it": {index: doc(smallIndex), from: "https://evilhf.co/blob", err: "not its own"},
		"its name in front":      {index: doc(smallIndex), from: "https://huggingface.co.example.com/blob", err: "not its own"},
		"its name as the user":   {index: doc(smallIndex), from: "https://huggingface.co@example.com/blob", err: "not its own"},
		"another port":           {index: doc(smallIndex), from: "https://huggingface.co:8443/blob", err: "not its own"},
		"no TLS":                 {index: doc(smallIndex), from: "http://cdn.hf.co/blob", err: "not its own"},
		"a loop":                 {index: doc(smallIndex), from: "https://huggingface.co/org/model/resolve/abc123/model.safetensors.index.json", err: "too many redirects"},
		"only a pointer":         {index: doc(lfsPointer), err: "invalid character"},
		"cut short":              {index: doc(smallIndex[:len(smallIndex)-1]), err: "unexpected EOF"},
		"text after it":          {index: doc(smallIndex + "{}"), err: "after the index"},
		"a file not in the repo": {index: doc(`{"weight_map":{"x":"c.safetensors"}}`), err: "no sha256"},
		"not a file name":        {index: doc(`{"weight_map":{"x":["a.safetensors"]}}`), err: "not an index"},
		"two weight maps":        {index: doc(`{"weight_map":{"x":"a.safetensors"},"weight_map":{"x":"b.safetensors"}}`), err: "one object"},
		"no weight map":          {index: doc(`{"metadata":{}}`), err: "no weight files"},
		"one endless name":       {index: filler{`{"weight_map":{"`, "x", `":"a.safetensors"}}`, 100 << 20}, err: "too long"},
		"endless depth":          {index: filler{`{"metadata":`, "[", ``, 100 << 20}, err: "not an index"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, asked := indexedRepo(t, tc.index, tc.lfs, tc.from)
			w, err := c.Check(context.Background(), "org/model@main")
			if tc.err == "" && (err != nil || w.Files != 2 || w.Hash != hex.EncodeToString(want[:])) {
				t.Fatalf("%+v %v", w, err)
			}
			if tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
				t.Fatalf("%v, want %q", err, tc.err)
			}
			for _, host := range *asked {
				if host != "https://huggingface.co" && host != "https://us.aws.cdn.hf.co" && host != "https://cdn-lfs.huggingface.co" {
					t.Errorf("asked %s", host)
				}
			}
		})
	}
}

// What a check holds does not grow with the index.
func TestHFIndexMemory(t *testing.T) {
	pr, pw := io.Pipe()
	go func() {
		filler{`{"weight_map":{"y":"a"`, `,"` + strings.Repeat("x", 200) + `":"a"`, `}}`, 100 << 20}.WriteTo(pw)
		pw.Close()
	}()
	var peak uint64
	read := 0
	watch := readerFunc(func(p []byte) (int, error) {
		n, err := pr.Read(p)
		if read++; read%1000 == 0 {
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			peak = max(peak, m.HeapInuse)
		}
		return n, err
	})
	files, err := indexFiles(watch, map[string]string{"a": strings.Repeat("a", 64)})
	if err != nil || len(files) != 1 || peak == 0 || peak > 40<<20 {
		t.Fatalf("%v %v, %d MB in use", files, err, peak>>20)
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func TestHFChecksWaitForASlot(t *testing.T) {
	c, asked := indexedRepo(t, doc(smallIndex), "", "")
	for range maxHFChecks {
		c.slots <- struct{}{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := c.Check(ctx, "org/model@main"); err == nil || !strings.Contains(err.Error(), "too many") || len(*asked) != 0 {
		t.Fatalf("no slot: %v, asked %v", err, *asked)
	}
	<-c.slots
	for range 3 { // a check gives its slot back, a failed one too
		if _, err := c.Check(context.Background(), "org/none@main"); err == nil {
			t.Fatal("missing repo accepted")
		}
	}
	if _, err := c.Check(context.Background(), "org/model+org/model"); err != nil || len(c.slots) != maxHFChecks-1 {
		t.Fatalf("%v, %d slots taken", err, len(c.slots))
	}
}
