package main

import (
	"context"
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

// A host may serve the pool's node and turn everyone else away, so the public
// probe, which asks as a stranger, cannot say whether buyers get answers from
// it. For a model bound to one host (every accepted offer is) the gateway goes
// by what the pool's own node gets: buyers' answers, and a short request of its
// own when there was none for a while. Only its own requests count against a
// host: a buyer could send ones that fail.
const (
	hostTick   = time.Minute
	hostFresh  = 90 * time.Minute // how long an answer, or a failure, stands
	hostQuiet  = 30 * time.Minute // without an answer, then ask
	hostRetry  = 15 * time.Minute // asks of a host that is down
	hostDoubt  = 5 * time.Minute  // asks after a buyer's request failed
	hostWait   = 45 * time.Second // for one answer
	hostDaily  = 100              // asks of one host for one model, per UTC day
	hostsDaily = 1000             // asks of all hosts
	hostTokens = 16
)

type hostState struct {
	okAt, askedAt time.Time
	fails         int // of our own requests, since the last answer
	misses        int // looks at the network in a row that did not show it
	doubt         bool
	today         int
}

type hostBook struct {
	mu    sync.Mutex
	m     map[string]*hostState // by hostID
	day   string
	total int
}

// hostID names what the book is about: a model on one host. A model that the
// spec moves to another host keeps its name there, but not its record.
func hostID(name string, ms *ModelSpec) string {
	if ms != nil && ms.Peer != "" && ms.NetModel != "" {
		return offerName(ms.NetModel, ms.Peer)
	}
	return name
}

func (g *Gateway) hostDown(name string) bool { return g.hosts.down(hostID(name, g.sp().model(name))) }

// up says whether the host of a model answers the pool. known is false when
// nothing recent tells: then the public probe decides.
func (b *hostBook) up(name string, now time.Time) (up, known bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.m[name]
	switch {
	case s == nil:
		return false, false
	case s.misses >= 2 || s.fails >= 2 && now.Sub(s.askedAt) < hostFresh:
		return false, true
	case now.Sub(s.okAt) < hostFresh:
		return true, true
	}
	return false, false
}

func (b *hostBook) down(name string) bool {
	up, known := b.up(name, time.Now())
	return known && !up
}

// answered and failed record a buyer's request. A failed one only brings the
// gateway's own forward.
func (b *hostBook) answered(name string, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if s := b.m[name]; s != nil {
		s.okAt, s.fails, s.doubt = now, 0, false
	}
}

func (b *hostBook) failed(name string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if s := b.m[name]; s != nil {
		s.doubt = true
	}
}

// look takes in which hosts the network shows, by hostID, forgets
// those no longer in it, and returns the names to ask now.
func (b *hostBook) look(shown map[string]bool, now time.Time) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if day := now.UTC().Format(time.DateOnly); day != b.day {
		b.day, b.total = day, 0
		for _, s := range b.m {
			s.today = 0
		}
	}
	if b.m == nil {
		b.m = map[string]*hostState{}
	}
	for name, s := range b.m {
		if _, ok := shown[name]; ok {
			continue
		}
		if s.today == 0 {
			delete(b.m, name)
		} else { // it may come back today: only how often it was asked still counts
			*s = hostState{today: s.today}
		}
	}
	var ask []string
	for name, here := range shown {
		s := b.m[name]
		if s == nil {
			s = &hostState{}
			b.m[name] = s
		}
		if !here {
			s.misses++
			continue
		}
		if s.misses >= 2 { // it is back: what was known is of before
			*s = hostState{today: s.today}
		}
		s.misses = 0
		since := now.Sub(s.askedAt)
		due := since >= hostQuiet && now.Sub(s.okAt) >= hostQuiet
		switch {
		case s.fails == 1:
			due = true // once may be chance
		case s.fails > 1:
			due = since >= hostRetry
		case s.doubt && s.today < hostDaily/2: // the other half is for the quiet hours
			due = due || since >= hostDoubt
		}
		if due && s.today < hostDaily {
			ask = append(ask, name)
		}
	}
	sort.Slice(ask, func(i, j int) bool { // the longest wait first
		if x, y := b.m[ask[i]].askedAt, b.m[ask[j]].askedAt; !x.Equal(y) {
			return x.Before(y)
		}
		return ask[i] < ask[j]
	})
	ask = ask[:min(len(ask), max(0, hostsDaily-b.total))]
	for _, name := range ask {
		s := b.m[name]
		s.askedAt, s.doubt = now, false
		s.today++
		b.total++
	}
	return ask
}

var errHostBusy = errors.New("busy")

// asked records what the gateway's own request got.
func (b *hostBook) asked(name string, now time.Time, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.m[name]
	switch {
	case s == nil || errors.Is(err, errHostBusy): // says nothing: full, or this pool's quota there is spent
	case err == nil:
		if s.fails > 1 {
			logger.Info("host answers again", "model", name)
		}
		s.okAt, s.fails = now, 0
	default:
		if s.fails++; s.fails == 2 {
			logger.Warn("host does not answer the pool; not offered until it does", "model", name, "err", err)
		}
	}
}

// watchHosts keeps the hosts' state until ctx ends.
func (g *Gateway) watchHosts(ctx context.Context) {
	t := time.NewTicker(hostTick)
	defer t.Stop()
	for {
		g.lookAtHosts(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (g *Gateway) lookAtHosts(ctx context.Context, now time.Time) {
	sp := g.sp()
	if sp == nil {
		return
	}
	serving, err := g.serving(ctx)
	if err != nil {
		return // the pool's own node: no host's fault
	}
	shown, models := map[string]bool{}, map[string]*ModelSpec{}
	for name, ms := range sp.Models {
		if ms.Peer != "" && ms.NetModel != "" {
			id := hostID(name, ms)
			shown[id], models[id] = serving[id], ms
		}
	}
	var wg sync.WaitGroup
	slots := make(chan struct{}, 4)
	for _, name := range g.hosts.look(shown, now) {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			err := g.askHost(ctx, models[name])
			var node *url.Error
			if ctx.Err() != nil || errors.As(err, &node) && !node.Timeout() {
				return // stopping, or the pool's own node did not take it
			}
			g.hosts.asked(name, time.Now(), err)
		})
	}
	wg.Wait()
}

// askHost sends a host one short request through the pool's node.
func (g *Gateway) askHost(ctx context.Context, ms *ModelSpec) error {
	ctx, cancel := context.WithTimeout(ctx, hostWait)
	defer cancel()
	body, _ := json.Marshal(map[string]any{"model": ms.NetModel, "max_tokens": hostTokens,
		"messages": []any{map[string]string{"role": "user", "content": fmt.Sprintf("Reply with the number %d and nothing else.", time.Now().UnixMilli()%1_000_000)}}})
	resp, err := g.askNode(ctx, "POST", "/v1/chat/completions", "", body, ms.Peer)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return errHostBusy
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("status %d: %.200q", resp.StatusCode, b)
	case err != nil:
		return errors.New("the answer was cut short")
	}
	var doc struct {
		Choices []json.RawMessage `json:"choices"`
	}
	if json.Unmarshal(b, &doc) != nil || len(doc.Choices) == 0 {
		return errors.New("no answer in the response")
	}
	return nil
}

// askNode sends a request of the gateway's own to the pool's node.
func (g *Gateway) askNode(ctx context.Context, method, path, query string, body []byte, peer string) (*http.Response, error) {
	u := *g.cfg.Upstream
	u.Path, u.RawQuery = strings.TrimSuffix(u.Path, "/")+path, query
	req, err := http.NewRequestWithContext(ctx, method, u.String(), strings.NewReader(string(body)))
	if err != nil {
		return nil, err
	}
	if g.cfg.UpstreamKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.cfg.UpstreamKey)
	}
	if peer != "" {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Bitllm-Ask-Peer", peer) // this host or none
	}
	return http.DefaultClient.Do(req)
}

// serving is what the network shows: offerName(model, node) of each host.
func (g *Gateway) serving(ctx context.Context) (map[string]bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, err := g.askNode(ctx, "GET", "/v1/models", "peers=1", nil, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var doc struct {
		Data []struct {
			ID    string   `json:"id"`
			Peers []string `json:"peers"`
		} `json:"data"`
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&doc); err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, m := range doc.Data {
		for _, p := range m.Peers {
			out[offerName(m.ID, p)] = true
		}
	}
	return out, nil
}

// listed says whether buyers see a model of the spec: what the pool's node
// knows of its host decides, else the public probe (nil: unknown, show it).
func (g *Gateway) listed(name string, ms *ModelSpec, probed map[string]bool) bool {
	if up, known := g.hosts.up(hostID(name, ms), time.Now()); known {
		return up
	}
	if ms.NetModel != "" {
		name = ms.NetModel
	}
	return probed == nil || probed[name]
}
