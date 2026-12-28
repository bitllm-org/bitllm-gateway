package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Every model a pool lists must be weights anyone can fetch and check: a
// public Hugging Face repo at a fixed commit. From the repo's metadata
// alone (no download) the gateway computes the BitLLM weights hash, the
// same one `bitllm hash-model DIR` prints for a copy of those files, so a
// spot-check auditor anywhere can load exactly those weights.

// HFWeights is "org/repo@revision".
type HFWeights struct {
	Repo     string `json:"repo"`
	Revision string `json:"revision"` // resolved to a commit
	Hash     string `json:"weights_sha256"`
	Files    int    `json:"files"`
	Adapter  string `json:"adapter,omitempty"` // a LoRA served on top, org/name@commit
}

func (h HFWeights) String() string {
	s := h.Repo + "@" + h.Revision
	if h.Adapter != "" {
		s += "+" + h.Adapter
	}
	return s
}

func parseHF(s string) (repo, rev string, err error) {
	repo, rev, _ = strings.Cut(strings.TrimSpace(s), "@")
	if rev == "" {
		rev = "main"
	}
	validPart := func(p string) bool {
		if len(p) == 0 || len(p) > 96 || strings.Contains(p, "..") {
			return false
		}
		for i := 0; i < len(p); i++ {
			c := p[i]
			alnum := c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
			if !alnum && (i == 0 || (c != '.' && c != '_' && c != '-')) {
				return false
			}
		}
		return true
	}
	validRev := func(v string) bool {
		if len(v) == 0 || len(v) > 100 {
			return false
		}
		for i := 0; i < len(v); i++ {
			c := v[i]
			if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
				return false
			}
		}
		return true
	}
	org, name, ok := strings.Cut(repo, "/")
	if !ok || strings.Contains(name, "/") || !validPart(org) || !validPart(name) || !validRev(rev) {
		return "", "", fmt.Errorf("weights must be a Hugging Face repo as org/name@revision, e.g. OpenUncensored/DeepSeek-V4.1-Flash-1214-Uncensored@fd9ada7")
	}
	return repo, rev, nil
}

// isWeightFile matches bitllm's internal/models weightFile.
func isWeightFile(name string) bool {
	for _, ext := range []string{".safetensors", ".gguf", ".bin", ".pt", ".pth", ".npz"} {
		if strings.HasSuffix(name, ext) {
			return true
		}
	}
	return false
}

// HFChecker looks up repos on the Hugging Face API, with a small cache by
// commit (a commit never changes).
type HFChecker struct {
	Base   string // https://huggingface.co
	client *http.Client
	slots  chan struct{} // one per check at work: anyone can ask for one
	mu     sync.Mutex
	cache  map[string]HFWeights
}

const (
	maxHFMeta   = 32 << 20
	maxHFIndex  = 128 << 20 // a model of a trillion weights has one of 60 MB
	maxHFToken  = 1 << 20   // of one name in the index
	maxHFDepth  = 32
	maxHFChecks = 2
)

func NewHFChecker() *HFChecker {
	return &HFChecker{Base: "https://huggingface.co", cache: map[string]HFWeights{}, slots: make(chan struct{}, maxHFChecks),
		client: &http.Client{Timeout: 45 * time.Second, CheckRedirect: stayOnHF}}
}

// stayOnHF follows a redirect only to Hugging Face, which sends large files
// from hosts of its own such as us.aws.cdn.hf.co.
func stayOnHF(req *http.Request, via []*http.Request) error {
	if len(via) > 5 {
		return errors.New("too many redirects")
	}
	host := strings.ToLower(req.URL.Host) // with its port, if it names one
	for _, d := range []string{"huggingface.co", "hf.co"} {
		if req.URL.Scheme == "https" && (host == d || strings.HasSuffix(host, "."+d)) {
			return nil
		}
	}
	return fmt.Errorf("Hugging Face redirected to %s://%s, which is not its own", req.URL.Scheme, host)
}

// get gives the answer to read, and fails when it is longer than limit.
func (c *HFChecker) get(ctx context.Context, path string, limit int64, read func(io.Reader) error) error {
	req, err := http.NewRequestWithContext(ctx, "GET", c.Base+path, nil)
	if err != nil {
		return err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 401 || resp.StatusCode == 403 || resp.StatusCode == 404 {
		return fmt.Errorf("Hugging Face answered %d: the repo must exist and be public", resp.StatusCode)
	}
	if resp.StatusCode != 200 {
		return fmt.Errorf("Hugging Face answered %d", resp.StatusCode)
	}
	err = read(http.MaxBytesReader(nil, resp.Body, limit))
	if tooLong := (*http.MaxBytesError)(nil); errors.As(err, &tooLong) {
		return tooLarge(limit)
	}
	return err
}

func tooLarge(limit int64) error {
	return fmt.Errorf("larger than the %d MB this pool reads", limit>>20)
}

// tokenReader fails when one JSON token takes more than maxHFToken: the
// decoder would hold all of it in memory.
type tokenReader struct {
	io.Reader
	left int
}

func (t *tokenReader) Read(p []byte) (int, error) {
	if t.left <= 0 {
		return 0, errors.New("a name in it is too long")
	}
	n, err := t.Reader.Read(p[:min(len(p), t.left)])
	t.left -= n
	return n, err
}

// indexFiles returns the files a model.safetensors.index.json names, each
// once. It keeps nothing else, since the index has a line for every tensor,
// and stops at a file that is not in shas, the weight files of the repo.
func indexFiles(r io.Reader, shas map[string]string) ([]string, error) {
	tr := &tokenReader{Reader: r}
	dec := json.NewDecoder(tr)
	files := map[string]bool{}
	var key string // the last name at the top level
	found := false
	for depth, inMap, isKey := 0, false, false; ; {
		tr.left = maxHFToken
		tok, err := dec.Token()
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		if err != nil {
			return nil, err
		}
		if d, ok := tok.(json.Delim); ok {
			if d == '{' || d == '[' {
				if depth++; depth > maxHFDepth || depth == 1 && d != '{' || inMap {
					return nil, errors.New("not an index of weight files")
				}
				if depth == 2 && key == "weight_map" {
					if d != '{' || found {
						return nil, errors.New("weight_map must be one object")
					}
					inMap, found = true, true
				}
				isKey = depth == 1 || inMap
				continue
			}
			depth--
			inMap = false
			if isKey = depth == 1; depth > 0 {
				continue
			}
			break
		}
		switch {
		case depth == 0:
			return nil, errors.New("not an index of weight files")
		case isKey:
			if depth == 1 {
				key = tok.(string)
			}
			isKey = false
		case inMap:
			f, _ := tok.(string)
			if len(shas[f]) != 64 {
				return nil, fmt.Errorf("no sha256 for %.200q in the repo metadata", f)
			}
			files[f], isKey = true, true
		case depth == 1:
			isKey = true
		}
	}
	tr.left = maxHFToken
	if _, err := dec.Token(); err != io.EOF { // reads to the end, for the hash
		if err == nil {
			err = errors.New("text after the index")
		}
		return nil, err
	}
	return slices.Collect(maps.Keys(files)), nil
}

// Check resolves repo@rev and computes the weights hash over the files the
// model loads: those in model.safetensors.index.json when there is one
// (a repo may also carry a patch or an adapter the engine does not load),
// else every weight file.
//
// "base@rev+adapter@rev" is a public LoRA served on public base weights.
// Its hash covers both, so it never counts as the base model's weights.
func (c *HFChecker) Check(ctx context.Context, spec string) (HFWeights, error) {
	base, adapter, both := strings.Cut(spec, "+")
	w, err := c.checkRepo(ctx, base)
	if err != nil || !both {
		return w, err
	}
	a, err := c.checkRepo(ctx, adapter)
	if err != nil {
		return HFWeights{}, fmt.Errorf("adapter %s: %w", adapter, err)
	}
	h := sha256.Sum256([]byte(w.Hash + "+" + a.Hash))
	w.Hash, w.Adapter, w.Files = hex.EncodeToString(h[:]), a.String(), w.Files+a.Files
	return w, nil
}

func (c *HFChecker) checkRepo(ctx context.Context, spec string) (HFWeights, error) {
	repo, rev, err := parseHF(spec)
	if err != nil {
		return HFWeights{}, err
	}
	c.mu.Lock()
	if w, ok := c.cache[repo+"@"+rev]; ok { // only commits are cached: a branch moves
		c.mu.Unlock()
		return w, nil
	}
	c.mu.Unlock()
	select {
	case c.slots <- struct{}{}:
		defer func() { <-c.slots }()
	case <-ctx.Done():
		return HFWeights{}, errors.New("too many repos are being checked; try again in a minute")
	}
	var meta struct {
		SHA      string `json:"sha"`
		Private  bool   `json:"private"`
		Siblings []struct {
			Name string `json:"rfilename"`
			LFS  *struct {
				SHA256 string `json:"sha256"`
				Size   int64  `json:"size"`
			} `json:"lfs"`
		} `json:"siblings"`
	}
	org, name, _ := strings.Cut(repo, "/")
	repoPath := url.PathEscape(org) + "/" + url.PathEscape(name)
	if err := c.get(ctx, "/api/models/"+repoPath+"/revision/"+url.PathEscape(rev)+"?blobs=true", maxHFMeta,
		func(r io.Reader) error { return json.NewDecoder(r).Decode(&meta) }); err != nil {
		return HFWeights{}, err
	}
	if meta.Private || meta.SHA == "" {
		return HFWeights{}, errors.New("the repo must be public")
	}
	shas := map[string]string{}
	var all []string
	hasIndex, indexSHA, indexSize := false, "", int64(0)
	for _, s := range meta.Siblings {
		if s.Name == "model.safetensors.index.json" {
			hasIndex = true
			if s.LFS != nil {
				indexSHA, indexSize = s.LFS.SHA256, s.LFS.Size
			}
		}
		if isWeightFile(s.Name) {
			all = append(all, s.Name)
			if s.LFS != nil {
				shas[s.Name] = s.LFS.SHA256
			}
		}
	}
	files := all
	if hasIndex {
		// Not /raw/: for a large index that is only a pointer to it.
		err := tooLarge(maxHFIndex)
		if indexSize <= maxHFIndex {
			err = c.get(ctx, "/"+repoPath+"/resolve/"+url.PathEscape(meta.SHA)+"/model.safetensors.index.json", maxHFIndex, func(r io.Reader) (err error) {
				h := sha256.New()
				if files, err = indexFiles(io.TeeReader(r, h), shas); err != nil {
					return err
				}
				if got := hex.EncodeToString(h.Sum(nil)); indexSHA != "" && got != indexSHA {
					return fmt.Errorf("its sha256 is %s, the repo metadata says %s", got, indexSHA)
				}
				return nil
			})
		}
		if err != nil {
			return HFWeights{}, fmt.Errorf("model.safetensors.index.json: %w", err)
		}
	}
	if len(files) == 0 {
		return HFWeights{}, errors.New("no weight files in the repo")
	}
	sort.Strings(files)
	h := sha256.New()
	for _, f := range files {
		s, ok := shas[f]
		if !ok || len(s) != 64 {
			return HFWeights{}, fmt.Errorf("no sha256 for %s in the repo metadata", f)
		}
		if strings.IndexFunc(f, unicode.IsControl) >= 0 { // a name is one line of the hash
			return HFWeights{}, fmt.Errorf("bad weight file name %q", f)
		}
		fmt.Fprintf(h, "%s  %s\n", s, f)
	}
	w := HFWeights{Repo: repo, Revision: meta.SHA, Hash: hex.EncodeToString(h.Sum(nil)), Files: len(files)}
	c.mu.Lock()
	c.cache[repo+"@"+meta.SHA] = w
	c.mu.Unlock()
	return w, nil
}
