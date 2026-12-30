package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Probes caches which models the public probe shows usable (ok or busy) in
// network.json. A failed fetch yields nil, meaning "don't filter", and is
// retried after retryAfter rather than on every /v1/models call.
type Probes struct {
	url        string
	ttl        time.Duration
	retryAfter time.Duration
	client     *http.Client

	mu      sync.Mutex
	usable  map[string]bool
	fetched time.Time
	failed  time.Time
}

func NewProbes(url string, ttl time.Duration) *Probes {
	return &Probes{url: url, ttl: ttl, retryAfter: 30 * time.Second,
		client: &http.Client{Timeout: 10 * time.Second}}
}

// Usable returns the set of usable model ids, or nil if it is unknown.
func (p *Probes) Usable(ctx context.Context) map[string]bool {
	if p == nil || p.url == "" {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if p.usable != nil && now.Sub(p.fetched) < p.ttl {
		return p.usable
	}
	if now.Sub(p.failed) < p.retryAfter {
		return nil
	}
	m, err := p.fetch(ctx)
	if err != nil {
		logger.Warn("network.json fetch failed; /v1/models unfiltered", "err", err)
		p.failed, p.usable = now, nil
		return nil
	}
	p.usable, p.fetched = m, now
	return m
}

func (p *Probes) fetch(ctx context.Context) (map[string]bool, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", p.url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	var doc struct {
		Models []struct {
			ID    string `json:"id"`
			Probe *struct {
				State string `json:"state"`
			} `json:"probe"`
		} `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&doc); err != nil {
		return nil, err
	}
	if len(doc.Models) == 0 {
		return nil, fmt.Errorf("no models in network.json")
	}
	m := map[string]bool{}
	for _, x := range doc.Models {
		if x.Probe != nil && (x.Probe.State == "ok" || x.Probe.State == "busy") {
			m[x.ID] = true
		}
	}
	return m, nil
}

// teeModel reports a model whose requests are sealed end to end to a TEE. The
// gateway's own node does the sealing, so the gateway would still see the
// plaintext: such models are kept off the gateway rather than mislabelled.
func teeModel(id string) bool { return strings.HasPrefix(id, "tee/") }

// filterModels rewrites an upstream /v1/models body, keeping only entries in
// usable (all of them when usable is nil) and never tee/ models. Everything
// else in the document is kept as is.
func filterModels(body []byte, usable map[string]bool, allowTEE func(string) bool) ([]byte, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	var data []json.RawMessage
	if err := json.Unmarshal(doc["data"], &data); err != nil {
		return nil, err
	}
	kept := make([]json.RawMessage, 0, len(data))
	for _, raw := range data {
		var m struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &m) != nil || (teeModel(m.ID) && (allowTEE == nil || !allowTEE(m.ID))) {
			continue
		}
		if usable != nil && !usable[m.ID] {
			continue
		}
		kept = append(kept, raw)
	}
	doc["data"], _ = json.Marshal(kept)
	return json.Marshal(doc)
}

// addRoutes lists each route (a buyer-facing model served by several
// providers) as a model, shaped like the first of its providers that is
// listed, so OpenAI and Anthropic clients read it like any other. full is the
// node's own list: a provider's offer is named model@node here, while the
// network knows it by the plain model name.
func addRoutes(body, full []byte, sp *PoolSpec, listed func(string, *ModelSpec) bool) ([]byte, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	var data []json.RawMessage
	if err := json.Unmarshal(doc["data"], &data); err != nil {
		return nil, err
	}
	var all struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(full, &all); err != nil {
		return nil, err
	}
	index := func(list []json.RawMessage) map[string]json.RawMessage {
		out := map[string]json.RawMessage{}
		for _, raw := range list {
			var m struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(raw, &m) == nil {
				out[m.ID] = raw
			}
		}
		return out
	}
	byID, network := index(data), index(all.Data)
	names := make([]string, 0, len(sp.Routes))
	for n := range sp.Routes {
		if byID[n] == nil { // else listed already, as a model of the pool
			names = append(names, n)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		for _, c := range sp.Routes[name] {
			raw, ok := byID[c]
			if ms := sp.Models[c]; !ok && ms != nil && ms.NetModel != "" && listed(c, ms) {
				raw, ok = network[ms.NetModel]
			}
			if !ok {
				continue
			}
			var m map[string]json.RawMessage
			if json.Unmarshal(raw, &m) != nil {
				break
			}
			m["id"], _ = json.Marshal(name)
			if _, ok := m["display_name"]; ok {
				m["display_name"], _ = json.Marshal(name)
			}
			if b, err := json.Marshal(m); err == nil {
				data = append(data, b)
			}
			break
		}
	}
	doc["data"], _ = json.Marshal(data)
	return json.Marshal(doc)
}

// addPricing gives each listed model what a buyer pays for it, so a new user
// (or their agent) can compare before buying: price_usd_per_m with the
// cheapest provider's price, OpenRouter's "pricing" (USD per token, as
// strings), whether free tokens apply, and each provider by brand, with the
// speed this gateway measured on recent requests when it has any.
func (g *Gateway) addPricing(body []byte) ([]byte, error) {
	sp := g.sp()
	if sp == nil {
		return body, nil
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	var data []map[string]any
	if err := json.Unmarshal(doc["data"], &data); err != nil {
		return nil, err
	}
	perToken := func(perM float64) string { return strconv.FormatFloat(perM/1e6, 'f', -1, 64) }
	for _, m := range data {
		id, _ := m["id"].(string)
		cands, err := g.candidates(id, ProviderPrefs{}, false)
		if err != nil || len(cands) == 0 {
			continue
		}
		var providers []map[string]any
		free := false
		for _, c := range cands {
			ms := sp.Models[c]
			if ms == nil {
				continue
			}
			p := g.sellPrice(c)
			name := ms.Brand
			if name == "" {
				name = c
			}
			pr := map[string]any{"name": name, "price_usd_per_m": p}
			if ms.Free {
				pr["free_tokens"] = true
				if who := g.freeTokensFor(); who != "" {
					pr["free_tokens_for"] = who
				}
				free = true
			}
			// What a buyer needs to check the weights: the public repo at a
			// commit and the `bitllm hash-model` hash of its weight files.
			if ms.HF != "" {
				pr["weights"] = ms.HF
			}
			if ms.WeightsSHA256 != "" {
				pr["weights_sha256"] = ms.WeightsSHA256
			}
			if st, ok := g.stats.get(hostID(c, ms)); ok {
				if st.tokS > 0 {
					pr["throughput_tok_s"] = math.Round(st.tokS*10) / 10
				}
				if st.ttftMS > 0 {
					pr["latency_ms"] = math.Round(st.ttftMS)
				}
			}
			providers = append(providers, pr)
		}
		if len(providers) == 0 {
			continue
		}
		best := providers[0]["price_usd_per_m"].(Price) // candidates come cheapest first
		m["price_usd_per_m"] = best
		m["pricing"] = map[string]string{"prompt": perToken(best.In), "completion": perToken(best.Out),
			"input_cache_read": perToken(best.Cached)}
		if teeModel(id) { // the node's "privacy" is true from one's own node only
			m["privacy_note"] = "sealed to the host's TEE by this gateway: this gateway and Cloudflare still see the text"
		}
		m["free_tokens"] = free
		if who := g.freeTokensFor(); free && who != "" {
			m["free_tokens_for"] = who
		}
		m["providers"] = providers
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	doc["data"] = raw
	return json.Marshal(doc)
}

// publicModels serves /v1/models to a caller without a key: the same list,
// kept for publicTTL, so browsing prices needs no key and costs the node little.
const publicTTL = 30 * time.Second

// pubRefresh is one refresh of the keyless /v1/models list. Concurrent
// callers wait for done and serve the same outcome instead of all fetching.
type pubRefresh struct {
	done   chan struct{}
	body   []byte
	code   int
	header http.Header
}

func (g *Gateway) publicModels(w http.ResponseWriter, r *http.Request) {
	g.pubMu.Lock()
	if g.pubBody != nil && time.Since(g.pubAt) < publicTTL {
		body := g.pubBody
		g.pubMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=30")
		w.Write(body)
		return
	}
	var f *pubRefresh
	if g.pubFlight != nil {
		f = g.pubFlight
		g.pubMu.Unlock()
		select {
		case <-f.done:
		case <-r.Context().Done():
			return
		}
	} else {
		f = &pubRefresh{done: make(chan struct{})}
		g.pubFlight = f
		g.pubMu.Unlock()
		f.code, f.body, f.header = http.StatusBadGateway, []byte(`{"error":{"message":"model list unavailable","type":"api_error"}}`), http.Header{}
		func() {
			// Whatever happens in the fetch (even a panic), the waiters are
			// released and the next request may refresh again.
			defer func() {
				g.pubMu.Lock()
				if f.code == 0 {
					g.pubBody, g.pubAt = f.body, time.Now()
				}
				g.pubFlight = nil
				close(f.done)
				g.pubMu.Unlock()
			}()
			rec := httptest.NewRecorder()
			g.models(rec, r)
			if rec.Code == http.StatusOK {
				f.code, f.body, f.header = 0, rec.Body.Bytes(), nil
			} else {
				f.code, f.body, f.header = rec.Code, rec.Body.Bytes(), rec.Header()
			}
		}()
	}
	if f.code != 0 {
		for k, v := range f.header {
			w.Header()[k] = v
		}
		w.WriteHeader(f.code)
		w.Write(f.body)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=30")
	w.Write(f.body)
}
