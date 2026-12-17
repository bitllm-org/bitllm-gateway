package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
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
// network, and the public probe, know it by the plain model name.
func addRoutes(body, full []byte, sp *PoolSpec, probed map[string]bool) ([]byte, error) {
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
			if ms := sp.Models[c]; !ok && ms != nil && ms.NetModel != "" && (probed == nil || probed[ms.NetModel]) {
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
