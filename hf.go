package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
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
	mu     sync.Mutex
	cache  map[string]HFWeights
}

func NewHFChecker() *HFChecker {
	return &HFChecker{Base: "https://huggingface.co", client: &http.Client{Timeout: 30 * time.Second}, cache: map[string]HFWeights{}}
}

func (c *HFChecker) get(ctx context.Context, path string, v any) error {
	req, _ := http.NewRequestWithContext(ctx, "GET", c.Base+path, nil)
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
	return json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(v)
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
	var meta struct {
		SHA      string `json:"sha"`
		Private  bool   `json:"private"`
		Siblings []struct {
			Name string `json:"rfilename"`
			LFS  *struct {
				SHA256 string `json:"sha256"`
			} `json:"lfs"`
		} `json:"siblings"`
	}
	org, name, _ := strings.Cut(repo, "/")
	repoPath := url.PathEscape(org) + "/" + url.PathEscape(name)
	if err := c.get(ctx, "/api/models/"+repoPath+"/revision/"+url.PathEscape(rev)+"?blobs=true", &meta); err != nil {
		return HFWeights{}, err
	}
	if meta.Private || meta.SHA == "" {
		return HFWeights{}, errors.New("the repo must be public")
	}
	shas := map[string]string{}
	var all []string
	hasIndex := false
	for _, s := range meta.Siblings {
		if s.Name == "model.safetensors.index.json" {
			hasIndex = true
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
		var idx struct {
			WeightMap map[string]string `json:"weight_map"`
		}
		if err := c.get(ctx, "/"+repoPath+"/raw/"+url.PathEscape(meta.SHA)+"/model.safetensors.index.json", &idx); err != nil {
			return HFWeights{}, fmt.Errorf("model.safetensors.index.json: %w", err)
		}
		set := map[string]bool{}
		for _, f := range idx.WeightMap {
			set[f] = true
		}
		files = nil
		for f := range set {
			files = append(files, f)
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
		fmt.Fprintf(h, "%s  %s\n", s, f)
	}
	w := HFWeights{Repo: repo, Revision: meta.SHA, Hash: hex.EncodeToString(h.Sum(nil)), Files: len(files)}
	c.mu.Lock()
	c.cache[repo+"@"+meta.SHA] = w
	c.mu.Unlock()
	return w, nil
}
