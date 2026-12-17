package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Config struct {
	Upstream      *url.URL
	UpstreamKey   string
	MaxConcurrent int
	DailyTokens   int64
	MaxBody       int64
	// PaidConcurrent: concurrent requests for a key with a positive balance.
	PaidConcurrent int
}

type Gateway struct {
	cfg     Config
	auth    Authenticator
	usage   *Usage
	work    *WorkLog  // nil: no work log
	billing *Billing  // nil: free only
	signup  *Signup   // nil: keys only by hand
	spec    *PoolSpec // nil: every model the node offers; set: only the pool's standard models
	free    *freePool
	probes  *Probes
	proxy   *httputil.ReverseProxy
	client  *http.Client

	mu       sync.Mutex
	inflight map[string]int

	healthMu sync.Mutex
	healthAt time.Time
	healthOK bool
}

// apiRoutes are the only paths forwarded. The node's gateway also serves its
// dashboard and account endpoints, which must never be reachable from here.
var apiRoutes = map[string]string{
	"/v1/chat/completions": "POST",
	"/v1/completions":      "POST",
	"/v1/messages":         "POST",
	"/v1/models":           "GET",
}

func NewGateway(cfg Config, auth Authenticator, usage *Usage, probes *Probes) *Gateway {
	if cfg.MaxBody == 0 {
		cfg.MaxBody = 16 << 20 // the node's own request limit
	}
	g := &Gateway{cfg: cfg, auth: auth, usage: usage, probes: probes,
		inflight: map[string]int{}, client: &http.Client{Timeout: 3 * time.Second}}
	g.proxy = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(cfg.Upstream) // also sets Host to the upstream's, which the node insists be local
			h := pr.Out.Header
			for _, k := range []string{"Authorization", "X-Api-Key", "Origin", "Referer", "Cookie",
				"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Real-Ip"} {
				h.Del(k)
			}
			if cfg.UpstreamKey != "" {
				h.Set("Authorization", "Bearer "+cfg.UpstreamKey)
			}
		},
		FlushInterval: -1, // write every chunk through at once
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				w.WriteHeader(499) // client went away; nobody reads this
				return
			}
			logger.Warn("upstream error", "path", r.URL.Path, "err", err)
			apiError(w, r, http.StatusBadGateway, "upstream", "the BitLLM node behind this gateway is unreachable")
		},
	}
	return g
}

func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", g.health)
	mux.HandleFunc("GET /{$}", g.serveIndex)
	mux.HandleFunc("/keys", g.serveSignup)
	mux.HandleFunc("/billing", g.serveBilling)
	mux.HandleFunc("/billing/", g.serveBilling)
	mux.HandleFunc("/", g.serveAPI)
	return mux
}

// --- errors in the caller's API shape ---

// anthropicShape tells whether to answer in Anthropic's error format: always
// on /v1/messages, and on /v1/models when the client is an Anthropic SDK.
func anthropicShape(r *http.Request) bool {
	if r.URL.Path == "/v1/messages" {
		return true
	}
	return r.Header.Get("anthropic-version") != "" ||
		(r.Header.Get("x-api-key") != "" && r.Header.Get("Authorization") == "")
}

// kind is one of: auth, quota, concurrency, invalid, not_found, upstream.
func apiError(w http.ResponseWriter, r *http.Request, status int, kind, msg string) {
	var body any
	if anthropicShape(r) {
		t := map[string]string{
			"auth": "authentication_error", "quota": "rate_limit_error", "concurrency": "rate_limit_error",
			"invalid": "invalid_request_error", "not_found": "not_found_error", "upstream": "api_error",
		}[kind]
		body = map[string]any{"type": "error", "error": map[string]string{"type": t, "message": msg}}
	} else {
		tc := map[string][2]string{ // OpenAI error type, code
			"auth":        {"invalid_request_error", "invalid_api_key"},
			"quota":       {"insufficient_quota", "daily_token_cap"},
			"concurrency": {"rate_limit_error", "concurrency_limit"},
			"invalid":     {"invalid_request_error", ""},
			"not_found":   {"invalid_request_error", "not_found"},
			"upstream":    {"api_error", "upstream_unavailable"},
		}[kind]
		e := map[string]any{"message": msg, "type": tc[0], "param": nil, "code": nil}
		if tc[1] != "" {
			e["code"] = tc[1]
		}
		body = map[string]any{"error": e}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

// --- request path ---

func bearer(r *http.Request) string {
	if scheme, tok, ok := strings.Cut(r.Header.Get("Authorization"), " "); ok && strings.EqualFold(scheme, "Bearer") {
		return strings.TrimSpace(tok)
	}
	return ""
}

// authenticate accepts the key in either header: Authorization: Bearer (OpenAI
// clients, Claude Code with ANTHROPIC_AUTH_TOKEN) or x-api-key (Anthropic SDKs,
// Claude Code with ANTHROPIC_API_KEY).
func (g *Gateway) authenticate(r *http.Request) (*Key, bool) {
	for _, tok := range []string{bearer(r), strings.TrimSpace(r.Header.Get("x-api-key"))} {
		if k, ok := g.auth.Lookup(tok); ok {
			return k, true
		}
	}
	return nil, false
}

// chargePaid bills the part of a request that went past the free daily cap.
func (g *Gateway) chargePaid(key string, freeLeft, in, cached, out int64) {
	if g.billing == nil || in+out == 0 {
		return
	}
	over := max(0, in+out-freeLeft)
	if over == 0 {
		return
	}
	frac := float64(over) / float64(in+out)
	g.billing.Charge(key, int64(float64(g.billing.Cost(in, cached, out))*frac+0.5))
}

func (g *Gateway) limits(k *Key) (int, int64) {
	c, d := g.cfg.MaxConcurrent, g.cfg.DailyTokens
	if k.MaxConcurrent > 0 {
		c = k.MaxConcurrent
	}
	if k.DailyTokens > 0 {
		d = k.DailyTokens
	}
	return c, d
}

func (g *Gateway) acquire(id string, max int) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.inflight[id] >= max {
		return false
	}
	g.inflight[id]++
	return true
}

func (g *Gateway) release(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.inflight[id]--; g.inflight[id] <= 0 {
		delete(g.inflight, id)
	}
}

func secondsToUTCMidnight() int {
	now := time.Now().UTC()
	next := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
	return int(next.Sub(now).Seconds()) + 1
}

// statusWriter records the status for the log. Unwrap lets the reverse proxy
// reach the real writer's Flush.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (s *statusWriter) WriteHeader(c int) {
	if s.status == 0 {
		s.status = c
	}
	s.ResponseWriter.WriteHeader(c)
}

func (s *statusWriter) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = 200
	}
	return s.ResponseWriter.Write(b)
}

func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }

func (g *Gateway) serveAPI(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	sw := &statusWriter{ResponseWriter: w}
	rec := logRecord{Method: r.Method, Path: r.URL.Path}
	defer func() {
		rec.Status = sw.status
		rec.LatencyMS = time.Since(start).Milliseconds()
		rec.emit()
	}()
	w = sw

	method, ok := apiRoutes[r.URL.Path]
	if !ok {
		apiError(w, r, http.StatusNotFound, "not_found", "no such endpoint on this gateway")
		return
	}
	k, ok := g.authenticate(r)
	if !ok {
		apiError(w, r, http.StatusUnauthorized, "auth", "missing or invalid API key: send it as Authorization: Bearer <key> or x-api-key: <key>")
		return
	}
	rec.KeyID = k.ID
	if time.Now().Before(k.Suspended) {
		w.Header().Set("Retry-After", strconv.Itoa(int(time.Until(k.Suspended).Seconds())+1))
		apiError(w, r, http.StatusForbidden, "auth", fmt.Sprintf("this key is suspended until %s: %s. A second time revokes it", k.Suspended.Format(time.RFC3339), k.Reason))
		return
	}
	if r.Method != method {
		w.Header().Set("Allow", method)
		apiError(w, r, http.StatusMethodNotAllowed, "invalid", "use "+method+" for "+r.URL.Path)
		return
	}
	maxConc, daily := g.limits(k)
	// Free tokens first; past the daily cap a key with a positive balance
	// goes on and pays per token.
	paid := g.billing.Balance(k.ID) > 0
	if paid && g.cfg.PaidConcurrent > maxConc {
		maxConc = g.cfg.PaidConcurrent
	}
	usedBefore := g.usage.Today(k.ID).Total()
	freeLeft := max(0, daily-usedBefore)
	poolOpen := g.free.room(time.Now())
	if !poolOpen {
		freeLeft = 0
	}
	if freeLeft == 0 && !paid {
		w.Header().Set("Retry-After", strconv.Itoa(secondsToUTCMidnight()))
		msg := fmt.Sprintf("daily free token cap reached (%d of %d tokens); it resets at 00:00 UTC. Run your own node for more: https://bitllm.org", usedBefore, daily)
		if !poolOpen {
			msg = "today's free tokens for all keys are used up; they reset at 00:00 UTC. Run your own node for more: https://bitllm.org"
		}
		if g.billing != nil {
			msg += `. Or prepay in USDC: POST /billing/invoice {"usd": 10, "chain": "base"} with this key`
		}
		apiError(w, r, http.StatusTooManyRequests, "quota", msg)
		return
	}
	if !g.acquire(k.ID, maxConc) {
		w.Header().Set("Retry-After", "2")
		apiError(w, r, http.StatusTooManyRequests, "concurrency",
			fmt.Sprintf("too many concurrent requests for this key (max %d); retry when one finishes", maxConc))
		return
	}
	defer g.release(k.ID)

	if r.URL.Path == "/v1/models" {
		g.models(w, r)
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, g.cfg.MaxBody))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			apiError(w, r, http.StatusRequestEntityTooLarge, "invalid", "request body too large")
		} else {
			apiError(w, r, http.StatusBadRequest, "invalid", "could not read request body")
		}
		return
	}
	var meta struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	if err := json.Unmarshal(body, &meta); err != nil {
		apiError(w, r, http.StatusBadRequest, "invalid", "request body is not valid JSON")
		return
	}
	rec.Model, rec.Stream = meta.Model, meta.Stream
	if teeModel(meta.Model) {
		apiError(w, r, http.StatusBadRequest, "invalid",
			"tee/ models are not offered through the public gateway: the gateway would see the plaintext. Use your own node for end-to-end sealed requests")
		return
	}
	if g.spec != nil && g.spec.Models[meta.Model] == nil {
		apiError(w, r, http.StatusBadRequest, "invalid",
			fmt.Sprintf("model %q is not offered by this pool; GET /v1/models lists what is. Every model on the network is reachable from your own node: https://bitllm.org", meta.Model))
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))

	var m *meter
	var provider string
	proxy := *g.proxy
	proxy.ModifyResponse = func(resp *http.Response) error {
		if resp.StatusCode/100 != 2 {
			return nil // errors carry no usage and are not charged
		}
		provider = resp.Header.Get("X-Bitllm-Peer")
		sse := strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream")
		m = newMeter(resp.Body, sse, nil)
		resp.Body = m
		return nil
	}
	proxy.ServeHTTP(w, r)

	if m != nil {
		m.Close() // idempotent; makes sure the tail is parsed
		in, out, est := m.tokens()
		g.usage.Add(k.ID, in, out)
		g.chargePaid(k.ID, freeLeft, in, m.cached, out)
		g.free.add(time.Now(), min(in+out, freeLeft))
		rec.In, rec.Out, rec.Estimated = in, out, est
		rec.Provider = provider
		if in+out > 0 {
			wk := Work{TS: start.UTC(), Key: k.ID, Model: meta.Model, Provider: provider, In: in, Cached: min(m.cached, in), Out: out,
				Estimated: est, Stream: meta.Stream, Canceled: r.Context().Err() != nil}
			wk.measure(start, m)
			rec.TTFTms, rec.TokS = wk.TTFTms, wk.TokS
			g.work.Add(wk)
		}
	} else {
		g.usage.Add(k.ID, 0, 0)
	}
	if r.Context().Err() != nil {
		rec.Canceled = true
	}
}

// models serves /v1/models from the upstream, filtered by the public probe.
func (g *Gateway) models(w http.ResponseWriter, r *http.Request) {
	usable := g.probes.Usable(r.Context())
	if g.spec != nil {
		std := map[string]bool{}
		for name := range g.spec.Models {
			if usable == nil || usable[name] {
				std[name] = true
			}
		}
		usable = std
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	u := *g.cfg.Upstream
	u.Path = strings.TrimSuffix(u.Path, "/") + "/v1/models"
	req, _ := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	if g.cfg.UpstreamKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.cfg.UpstreamKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		apiError(w, r, http.StatusBadGateway, "upstream", "the BitLLM node behind this gateway is unreachable")
		return
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil || resp.StatusCode != 200 {
		apiError(w, r, http.StatusBadGateway, "upstream", fmt.Sprintf("the BitLLM node answered %d", resp.StatusCode))
		return
	}
	out, err := filterModels(b, usable)
	if err != nil {
		apiError(w, r, http.StatusBadGateway, "upstream", "the BitLLM node sent a model list this gateway cannot read")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(out)
}

// health reports whether the upstream node answers, checked at most every 5s.
func (g *Gateway) health(w http.ResponseWriter, r *http.Request) {
	g.healthMu.Lock()
	if time.Since(g.healthAt) > 5*time.Second {
		g.healthOK = g.pingUpstream(r.Context())
		g.healthAt = time.Now()
	}
	ok := g.healthOK
	g.healthMu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if !ok {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	json.NewEncoder(w).Encode(map[string]any{"ok": ok, "upstream": ok})
}

func (g *Gateway) pingUpstream(ctx context.Context) bool {
	u := *g.cfg.Upstream
	u.Path = strings.TrimSuffix(u.Path, "/") + "/v1/models"
	req, _ := http.NewRequestWithContext(context.WithoutCancel(ctx), "GET", u.String(), nil)
	if g.cfg.UpstreamKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.cfg.UpstreamKey)
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == 200
}

// --- metadata-only log ---

type logRecord struct {
	KeyID     string
	Method    string
	Path      string
	Model     string
	Stream    bool
	Status    int
	In, Out   int64
	Estimated bool
	Canceled  bool
	LatencyMS int64
	Provider  string
	TTFTms    int64
	TokS      float64
}

func (l logRecord) emit() {
	logger.Info("request", "key", l.KeyID, "method", l.Method, "path", l.Path, "model", l.Model,
		"stream", l.Stream, "status", l.Status, "in", l.In, "out", l.Out, "estimated", l.Estimated,
		"canceled", l.Canceled, "latency_ms", l.LatencyMS, "provider", l.Provider, "ttft_ms", l.TTFTms,
		"tok_s", l.TokS)
}
