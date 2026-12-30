package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// ProviderPrefs is OpenRouter's "provider" request field, so a buyer moving
// over changes only the base URL. Providers are named by their brand (as
// in the spec, case-insensitive) or by their network model name.
type ProviderPrefs struct {
	Order          []string `json:"order"`
	Only           []string `json:"only"`
	Ignore         []string `json:"ignore"`
	Sort           string   `json:"sort"` // price (default), throughput, latency
	AllowFallbacks *bool    `json:"allow_fallbacks"`
	MaxPrice       *struct {
		Prompt     float64 `json:"prompt"`     // USD per million input tokens
		Completion float64 `json:"completion"` // USD per million output tokens
	} `json:"max_price"`

	refusedBy []string // not the buyer's: nodes that do not serve this key (Key.RefusedBy)
}

func (p ProviderPrefs) fallbacks() bool { return p.AllowFallbacks == nil || *p.AllowFallbacks }

// errRetry: the chosen provider could not answer before anything reached
// the buyer; try the next one.
var errRetry = errors.New("retry with the next provider")

// modelStats: recent speed of one network model, for sort=throughput/latency.
type modelStats struct{ tokS, ttftMS float64 }

type statsBook struct {
	mu sync.Mutex
	m  map[string]modelStats
}

func (s *statsBook) add(model string, tokS float64, ttftMS int64) {
	if tokS <= 0 && ttftMS <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[string]modelStats{}
	}
	cur, ok := s.m[model]
	if !ok {
		s.m[model] = modelStats{tokS, float64(ttftMS)}
		return
	}
	if tokS > 0 {
		cur.tokS = cur.tokS*0.8 + tokS*0.2
	}
	if ttftMS > 0 {
		cur.ttftMS = cur.ttftMS*0.8 + float64(ttftMS)*0.2
	}
	s.m[model] = cur
}

func (s *statsBook) get(model string) (modelStats, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[model]
	return v, ok
}

func matches(list []string, name string, ms *ModelSpec) bool {
	for _, x := range list {
		if strings.EqualFold(x, name) || (ms.Brand != "" && strings.EqualFold(x, ms.Brand)) {
			return true
		}
	}
	return false
}

// candidates lists the network models that may serve a request for model,
// best first. A buyer model in the spec's routes has several (one per
// provider); a spec model names just itself. freeOnly keeps models on which
// free tokens may be spent (the pool's own hardware). The error says why
// nothing is left.
func (g *Gateway) candidates(model string, p ProviderPrefs, freeOnly bool) ([]string, error) {
	if g.sp() == nil {
		return []string{model}, nil
	}
	names := g.sp().Routes[model]
	if names == nil {
		if g.sp().Models[model] == nil {
			return nil, fmt.Errorf("model %q is not offered by this pool; GET /v1/models lists what is. Every model on the network is reachable from your own node: https://bitllm.org", model)
		}
		names = []string{model}
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("providers offer %q with different weights, so the name alone does not say which you want: ask for one as model@node, GET /providers lists them", model)
	}
	var out []string
	needPay, down, refused := false, false, false
	for _, n := range names {
		ms := g.sp().Models[n]
		if ms == nil {
			continue
		}
		if len(p.Only) > 0 && !matches(p.Only, n, ms) || matches(p.Ignore, n, ms) {
			continue
		}
		if mp := p.MaxPrice; mp != nil {
			sp := g.sellPrice(n)
			if (mp.Prompt > 0 && sp.In > mp.Prompt) || (mp.Completion > 0 && sp.Out > mp.Completion) {
				continue
			}
		}
		if ms.Peer != "" && contains(p.refusedBy, ms.Peer) {
			refused = true
			continue
		}
		if freeOnly && !ms.Free {
			needPay = true
			continue
		}
		if g.hostDown(n) {
			down = true
			continue
		}
		out = append(out, n)
	}
	if len(out) == 0 {
		if down {
			return nil, fmt.Errorf("%s: %w", model, errHostDown)
		}
		if needPay {
			return nil, errNeedsBalance
		}
		if refused {
			return nil, fmt.Errorf("%s: %w", model, errRefused)
		}
		return nil, fmt.Errorf("no provider of %q matches the request's provider preferences (only, ignore, max_price)", model)
	}
	// Sort, then pull the buyer's order to the front.
	key := func(n string) float64 {
		switch p.Sort {
		case "throughput":
			if st, ok := g.stats.get(hostID(n, g.sp().model(n))); ok && st.tokS > 0 {
				return -st.tokS
			}
			return 0
		case "latency":
			if st, ok := g.stats.get(hostID(n, g.sp().model(n))); ok && st.ttftMS > 0 {
				return st.ttftMS
			}
			return 1e12
		}
		sp := g.sellPrice(n)
		return sp.In + sp.Out*4 // output weighs more in a typical agent request
	}
	sort.SliceStable(out, func(i, j int) bool { return key(out[i]) < key(out[j]) })
	if len(p.Order) > 0 {
		var first, rest []string
		for _, o := range p.Order {
			for _, n := range out {
				if matches([]string{o}, n, g.sp().Models[n]) && !contains(first, n) {
					first = append(first, n)
				}
			}
		}
		for _, n := range out {
			if !contains(first, n) {
				rest = append(rest, n)
			}
		}
		if len(first) > 0 {
			out = first
			if p.fallbacks() {
				out = append(out, rest...)
			}
		}
	}
	if !p.fallbacks() {
		out = out[:1]
	}
	return out, nil
}

// errHostDown: every host that could serve the request is known not to answer.
var errHostDown = errors.New("its host is offline or does not answer right now; retry in a few minutes, nothing was charged")

// errRefused: whoever else could serve the request has refused this key.
var errRefused = errors.New("the provider of this model does not serve this key, and no other provider fits the request. The key still works with other providers: GET /v1/models. Nothing was charged")

var errNeedsBalance = errors.New("this model is not covered by free tokens; prepay to use it: POST /billing/invoice {\"usd\": 5, \"chain\": \"ethereum\"}")

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// rewriteForProvider sets the network model name and drops the "provider"
// field, which is for this gateway only.
func rewriteForProvider(body []byte, model string) []byte {
	var m map[string]json.RawMessage
	if json.Unmarshal(body, &m) != nil {
		return body
	}
	for k := range m {
		if strings.EqualFold(k, "provider") {
			delete(m, k)
		}
	}
	m["model"], _ = json.Marshal(model)
	out, err := json.Marshal(m)
	if err != nil {
		return body
	}
	return out
}
