package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	// ClientIPHeader: take the client address from this header (e.g.
	// CF-Connecting-IP behind a Cloudflare tunnel). Empty = the TCP peer.
	ClientIPHeader string
	// MaxInflight: requests in flight for all keys together (0 = 64).
	MaxInflight int
	// FreeInflight: how many of those may be on free tokens at once (0 = no
	// limit). The serving node sees one peer and one queue, so without it a
	// crowd of free requests stands in front of the buyers who pay.
	FreeInflight int
	// FreeWait: how long a free request waits for one of those slots (0 = 30 s).
	FreeWait time.Duration
	// MinFreeOutput: a free request must leave at least this many tokens
	// for the answer (0 = 64).
	MinFreeOutput int64
	// PoolNode: peer id of the node requests go out through, shown to
	// providers so they can exempt it from their free limits.
	PoolNode string
}

type Gateway struct {
	cfg     Config
	auth    Authenticator
	usage   *Usage
	work    *WorkLog // nil: no work log
	billing *Billing // nil: free only
	// defaultSell: the -price-* defaults, the sell price of a spec model
	// without its own; pay is checked against it (checkPayCap).
	defaultSell Price
	signup      *Signup // nil: keys only by hand
	// The spec the gateway serves: the operator's spec (baseSpec) plus the
	// providers' signed offers, swapped atomically when an offer arrives.
	specMu         sync.Mutex // guards baseSpec and the swap of specPtr
	baseSpec       *PoolSpec
	specPtr        atomic.Pointer[PoolSpec]
	offers         *OfferBook // nil: no self-service offers
	hf             *HFChecker
	workPath       string
	keysPath       string
	reportLimit    dayLimit
	reportIPLimit  dayLimit
	reportDayLimit dayLimit
	free           *freePool
	stakers        *Stakers // nil: no offer for stakers
	wallets        *Wallets // nil: no offer for wallets
	probes         *Probes
	hosts          hostBook // whether each offer's host answers the pool
	proxy          *httputil.ReverseProxy
	client         *http.Client

	mu        sync.Mutex
	inflight  map[string]int
	slots     chan struct{}    // MaxInflight
	freeSlots chan struct{}    // FreeInflight; nil = no limit
	freeQueue chan struct{}    // free requests waiting for one, so they cannot fill slots
	readSlots chan struct{}    // request bodies being read at once
	resv      map[string]int64 // free tokens reserved by requests in flight, per key, per address and for the pool
	ipUsage   *Usage           // free tokens used per client address per day
	stats     statsBook        // recent speed per network model, for provider sort=throughput/latency

	healthMu  sync.Mutex
	pubMu     sync.Mutex // the keyless /v1/models answer, see publicModels
	pubBody   []byte
	pubAt     time.Time
	pubFlight *pubRefresh // refresh in flight, shared by concurrent callers

	saltKey  [32]byte // keys each buyer's cache_salt, random per process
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
		inflight: map[string]int{}, resv: map[string]int64{}, reportLimit: dayLimit{max: 20},
		reportIPLimit: dayLimit{max: 20}, reportDayLimit: dayLimit{max: 500}, client: &http.Client{Timeout: 3 * time.Second}}
	crand.Read(g.saltKey[:]) // never fails (Go 1.24+)
	if cfg.MaxInflight == 0 {
		cfg.MaxInflight = 64
		g.cfg.MaxInflight = 64
	}
	g.slots = make(chan struct{}, cfg.MaxInflight)
	if cfg.FreeInflight > 0 {
		g.freeSlots = make(chan struct{}, cfg.FreeInflight)
		g.freeQueue = make(chan struct{}, max(1, cfg.MaxInflight/2-cfg.FreeInflight))
	}
	if cfg.FreeWait == 0 {
		g.cfg.FreeWait = 30 * time.Second
	}
	g.hf = NewHFChecker()
	g.readSlots = make(chan struct{}, 16)
	if g.cfg.MinFreeOutput == 0 {
		g.cfg.MinFreeOutput = 64
	}
	g.ipUsage, _ = OpenUsage("") // in memory; serve swaps in a persisted one
	g.free = &freePool{store: g.ipUsage}
	g.proxy = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(cfg.Upstream) // also sets Host to the upstream's, which the node insists be local
			h := pr.Out.Header
			for k := range h { // only this gateway may steer the node (X-Bitllm-Ask-Peer)
				if strings.HasPrefix(strings.ToLower(k), "x-bitllm-") && k != "X-Bitllm-Ask-Peer-Gw" {
					h.Del(k)
				}
			}
			if p := pr.In.Header.Get("X-Bitllm-Ask-Peer-Gw"); p != "" {
				h.Del("X-Bitllm-Ask-Peer-Gw")
				h.Set("X-Bitllm-Ask-Peer", p)
			}
			for _, k := range []string{"Authorization", "X-Api-Key", "Origin", "Referer", "Cookie",
				"Accept-Encoding", // the transport asks for gzip itself and undoes it, so the meter sees text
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
	mux.HandleFunc("/stakers", g.serveStakers)
	mux.HandleFunc("/wallets", g.serveWallets)
	mux.HandleFunc("/wallets/event", g.serveWallets)
	mux.HandleFunc("/wallets/funnel", g.serveWallets)
	mux.HandleFunc("GET /payouts", g.servePayouts)
	mux.HandleFunc("/providers", g.serveProviders)
	mux.HandleFunc("/providers/", g.serveProviders)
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
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(errorBody(r, kind, msg))
}

// errorBody is an error in the caller's API shape (OpenAI or Anthropic).
func errorBody(r *http.Request, kind, msg string) []byte {
	var body any
	if anthropicShape(r) {
		t := map[string]string{
			"auth": "authentication_error", "quota": "rate_limit_error", "balance": "billing_error", "signup": "rate_limit_error", "concurrency": "rate_limit_error",
			"invalid": "invalid_request_error", "not_found": "not_found_error", "upstream": "api_error", "refused": "permission_error",
		}[kind]
		body = map[string]any{"type": "error", "error": map[string]string{"type": t, "message": msg}}
	} else {
		tc := map[string][2]string{ // OpenAI error type, code
			"auth":        {"invalid_request_error", "invalid_api_key"},
			"quota":       {"insufficient_quota", "daily_token_cap"},
			"balance":     {"insufficient_quota", "insufficient_balance"},
			"signup":      {"rate_limit_error", "signup_limit"},
			"concurrency": {"rate_limit_error", "concurrency_limit"},
			"invalid":     {"invalid_request_error", ""},
			"not_found":   {"invalid_request_error", "not_found"},
			"upstream":    {"api_error", "upstream_unavailable"},
			"refused":     {"invalid_request_error", "provider_refused"},
		}[kind]
		e := map[string]any{"message": msg, "type": tc[0], "param": nil, "code": nil}
		if tc[1] != "" {
			e["code"] = tc[1]
		}
		body = map[string]any{"error": e}
	}
	b, _ := json.Marshal(body)
	return append(b, '\n')
}

// friendlyUpstreamError rewrites what the node says when no host can answer
// (it speaks to node operators: "run bitllm models --test") into what a
// buyer can act on. Other errors, such as a request too long for the
// model, pass through unchanged. It returns the new status and body, or ok
// false to keep the original.
func friendlyUpstreamError(r *http.Request, status int, body []byte, model string) (int, []byte, bool) {
	text := strings.ToLower(string(body))
	switch {
	case strings.Contains(text, "no peer serves") || strings.Contains(text, "unreachable") ||
		strings.Contains(text, "no server") || status == 502 || status == 504:
		return 503, errorBody(r, "upstream", fmt.Sprintf(
			"%s is temporarily unavailable on this pool: its host is offline or restarting. Retry in a few minutes; nothing was charged", model)), true
	case status == 429 || status == 503:
		return 503, errorBody(r, "upstream", fmt.Sprintf(
			"the host of %s is busy right now. Retry in a few seconds; nothing was charged", model)), true
	}
	return 0, nil, false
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

// ended is the revoked key a request carries, nil if none.
func (g *Gateway) ended(r *http.Request) *Key {
	for _, tok := range []string{bearer(r), strings.TrimSpace(r.Header.Get("x-api-key"))} {
		if k, ok := g.auth.LookupEnded(tok); ok {
			return k
		}
	}
	return nil
}

// endedByPerson is what the holder of a key learns whose balance a person
// handles: the key may be in a thief's hands.
func endedByPerson(k *Key) string {
	return "this key was ended and cannot be used. It may not be in its owner's hands, so a person sends the balance to the owner: open an issue at https://github.com/bitllm-org/bitllm-gateway/issues with the key id " + k.ID + ", never the key itself. You will be asked to sign a message with the wallet that paid or claimed the key"
}

// refuseKey answers a request without a working key.
func (g *Gateway) refuseKey(w http.ResponseWriter, r *http.Request, msg string) {
	if k := g.ended(r); k == nil || g.billing == nil {
	} else if !k.SelfRefund() {
		msg = endedByPerson(k)
	} else {
		msg = "this key was ended and cannot be used. Money you prepaid and did not use can still be asked back with it: GET /billing, then POST /billing/refund {\"address\": \"0x...your wallet\", \"chain\": \"ethereum\"}"
	}
	apiError(w, r, http.StatusUnauthorized, "auth", msg)
}

// chargePaid bills the part of a request that went past the free daily cap.
// It returns what of it was paid in ETH (gwei, and micro-USD at the time).
// chargePaid charges what a request used beyond its free tokens, at most
// limit (micro-USD) when limit > 0: a paid request never costs more than it
// held, whatever token counts the serving node reports.
func (g *Gateway) chargePaid(key string, p Price, freeLeft, in, cached, out, limit int64) (charged, ethGwei, ethMicros int64) {
	if g.billing == nil || in+out == 0 {
		return 0, 0, 0
	}
	over := max(0, in+out-freeLeft)
	if over == 0 {
		return 0, 0, 0
	}
	frac := float64(over) / float64(in+out)
	charged = int64(float64(g.billing.CostAt(p, in, cached, out))*frac + 0.5)
	if limit > 0 {
		charged = min(charged, limit)
	}
	ethGwei, ethMicros = g.billing.Charge(key, charged)
	return charged, ethGwei, ethMicros
}

// trustedNode: the node is listed in the operator's trusted_providers.
// It reads the spec in force without specMu: the offer book calls it under
// its own lock, and setSpec takes the two the other way round.
func (g *Gateway) trustedNode(node string) bool {
	sp := g.sp()
	return sp != nil && slices.Contains(sp.Trusted, node)
}

// poolWeights is OfferBook.PoolWeights, from the spec in force like trustedNode.
func (g *Gateway) poolWeights(model string) (hashes []string) {
	sp := g.sp()
	if sp == nil {
		return nil
	}
	for _, n := range sp.under(model) {
		if ms := sp.Models[n]; ms != nil && !strings.Contains(n, "@") { // else an offer: the book has those
			hashes = append(hashes, ms.WeightsSHA256)
		}
	}
	return hashes
}

// sp is the spec in force (nil: every model the node offers).
func (g *Gateway) sp() *PoolSpec { return g.specPtr.Load() }

// setSpec installs the operator's spec, merged with any offers. Without a spec
// every model of the node is served already, and offers add nothing.
func (g *Gateway) setSpec(s *PoolSpec) {
	g.specMu.Lock()
	defer g.specMu.Unlock()
	g.baseSpec = s
	if s != nil && g.offers != nil {
		g.specPtr.Store(withOffers(s, g.offers.List()))
		return
	}
	g.specPtr.Store(s)
}

// listedTEE: a tee/ model the pool lists on purpose (verify "tee"). The
// host serves it sealed in its TEE, but this gateway sees the request text
// first; the usage page says so.
func (g *Gateway) listedTEE(model string) bool {
	if g.sp() == nil {
		return false
	}
	m := g.sp().Models[model]
	return m != nil && m.Verify == "tee"
}

// sellPrice is what buyers pay for a model: the spec's price, else the
// gateway's defaults.
func (g *Gateway) sellPrice(model string) Price { return g.sellPriceIn(g.sp(), model) }

func (g *Gateway) sellPriceIn(sp *PoolSpec, model string) Price {
	if sp != nil {
		if m := sp.Models[model]; m != nil && (m.Sell.In > 0 || m.Sell.Out > 0) {
			return m.Sell
		}
	}
	if g.billing == nil {
		return Price{}
	}
	return Price{In: g.billing.PriceIn, Cached: g.billing.PriceCached, Out: g.billing.PriceOut}
}

func (g *Gateway) limits(k *Key) (int, int64) {
	c, d := g.cfg.MaxConcurrent, g.cfg.DailyTokens
	if k.MaxConcurrent > 0 {
		c = k.MaxConcurrent
	}
	if k.DailyTokens > 0 && (k.FreeUntil.IsZero() || time.Now().Before(k.FreeUntil)) {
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

// acquireFree takes a slot for a request on free tokens, waiting FreeWait for
// one. False: none came free, too many wait already, or the client left.
func (g *Gateway) acquireFree(ctx context.Context) bool {
	if g.freeSlots == nil {
		return true
	}
	select {
	case g.freeSlots <- struct{}{}:
		return true
	default:
	}
	select {
	case g.freeQueue <- struct{}{}:
		defer func() { <-g.freeQueue }()
	default:
		return false
	}
	t := time.NewTimer(g.cfg.FreeWait)
	defer t.Stop()
	select {
	case g.freeSlots <- struct{}{}:
		return true
	case <-t.C:
	case <-ctx.Done():
	}
	return false
}

func (g *Gateway) releaseFree() {
	if g.freeSlots != nil {
		<-g.freeSlots
	}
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

func (g *Gateway) refuseSuspended(w http.ResponseWriter, r *http.Request, k *Key) bool {
	if !time.Now().Before(k.Suspended) {
		return false
	}
	w.Header().Set("Retry-After", strconv.Itoa(int(time.Until(k.Suspended).Seconds())+1))
	apiError(w, r, http.StatusForbidden, "auth", fmt.Sprintf("this key is suspended until %s: %s. A second time revokes it", k.Suspended.Format(time.RFC3339), k.Reason))
	return true
}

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
	// The model list with prices is public: a new user compares before buying.
	// A wrong key still gets 401, so a client learns its key is bad.
	if r.URL.Path == "/v1/models" && r.Method == "GET" && bearer(r) == "" && strings.TrimSpace(r.Header.Get("x-api-key")) == "" {
		g.publicModels(w, r)
		return
	}
	k, ok := g.authenticate(r)
	if !ok {
		g.refuseKey(w, r, "missing or invalid API key: send it as Authorization: Bearer <key> or x-api-key: <key>")
		return
	}
	rec.KeyID = k.ID
	if g.refuseSuspended(w, r, k) {
		return
	}
	if r.Method != method {
		w.Header().Set("Allow", method)
		apiError(w, r, http.StatusMethodNotAllowed, "invalid", "use "+method+" for "+r.URL.Path)
		return
	}
	maxConc, daily := g.limits(k)
	bal := g.billing.Balance(k.ID)
	if bal < -maxDebt {
		refuseDebt(w, r, bal)
		return
	}
	paid := bal > 0
	if paid && g.cfg.PaidConcurrent > maxConc {
		maxConc = g.cfg.PaidConcurrent
	}
	if r.URL.Path == "/v1/models" {
		if !g.acquire(k.ID, maxConc) {
			w.Header().Set("Retry-After", "2")
			apiError(w, r, http.StatusTooManyRequests, "concurrency", "too many concurrent requests for this key")
			return
		}
		defer g.release(k.ID)
		g.models(w, r)
		return
	}

	// The body is read before any slot is taken, under a short deadline of
	// its own, so a slow upload holds nothing. (A server-wide ReadTimeout
	// would also cut long streamed answers.)
	// At most 2 bodies per key, 4 per client address and 16 overall are
	// buffered at once, so parallel uploads cannot exhaust memory: keys are
	// free, so a few addresses with many keys must not hold every slot.
	bucket := g.ipBucket(r)
	if !g.acquire("read:"+k.ID, 2) {
		w.Header().Set("Retry-After", "2")
		apiError(w, r, http.StatusTooManyRequests, "concurrency", "too many uploads in flight for this key")
		return
	}
	if !g.acquire("readip:"+bucket, 4) {
		g.release("read:" + k.ID)
		w.Header().Set("Retry-After", "2")
		apiError(w, r, http.StatusTooManyRequests, "concurrency", "too many uploads in flight for this address")
		return
	}
	select {
	case g.readSlots <- struct{}{}:
	default:
		g.release("readip:" + bucket)
		g.release("read:" + k.ID)
		w.Header().Set("Retry-After", "2")
		apiError(w, r, http.StatusServiceUnavailable, "concurrency", "the gateway is at capacity; retry in a few seconds")
		return
	}
	rc := http.NewResponseController(w)
	rc.SetReadDeadline(time.Now().Add(15 * time.Second))
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, g.cfg.MaxBody))
	rc.SetReadDeadline(time.Time{})
	<-g.readSlots
	g.release("readip:" + bucket)
	g.release("read:" + k.ID)
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			apiError(w, r, http.StatusRequestEntityTooLarge, "invalid", "request body too large")
		} else {
			apiError(w, r, http.StatusBadRequest, "invalid", "could not read request body")
		}
		return
	}
	// A slow upload later: the key may have been ended, and another key in the
	// other header is not it.
	now, ok := g.authenticate(r)
	if !ok || now.ID != k.ID {
		g.refuseKey(w, r, "missing or invalid API key")
		return
	}
	if k = now; g.refuseSuspended(w, r, k) {
		return
	}
	bal = g.billing.Balance(k.ID) // refunded or spent meanwhile, or a payment came in
	if bal < -maxDebt {
		refuseDebt(w, r, bal)
		return
	}
	paid = bal > 0
	var meta struct {
		Model     string        `json:"model"`
		Stream    bool          `json:"stream"`
		MaxTokens int64         `json:"max_tokens"`
		MaxCompl  int64         `json:"max_completion_tokens"`
		Provider  ProviderPrefs `json:"provider"`
	}
	if err := json.Unmarshal(body, &meta); err != nil {
		apiError(w, r, http.StatusBadRequest, "invalid", "request body is not valid JSON")
		return
	}
	rec.Model, rec.Stream = meta.Model, meta.Stream
	// Which network models may answer, best first: one per provider of the
	// requested model, filtered and ordered by the buyer's "provider"
	// preferences. Free tokens only go to the pool's own hardware.
	meta.Provider.refusedBy = k.RefusedBy
	cands, cerr := g.candidates(meta.Model, meta.Provider, !paid)
	if cerr != nil {
		if errors.Is(cerr, errNeedsBalance) && daily <= 0 {
			apiError(w, r, http.StatusPaymentRequired, "balance", g.noFreeTokens(r))
		} else if errors.Is(cerr, errNeedsBalance) {
			apiError(w, r, http.StatusPaymentRequired, "quota", cerr.Error())
		} else if errors.Is(cerr, errHostDown) {
			w.Header().Set("Retry-After", "60")
			apiError(w, r, http.StatusServiceUnavailable, "upstream", cerr.Error())
		} else if errors.Is(cerr, errRefused) {
			apiError(w, r, http.StatusForbidden, "refused", cerr.Error())
		} else {
			apiError(w, r, http.StatusBadRequest, "invalid", cerr.Error())
		}
		return
	}
	// One spec for the whole request: an offer withdrawn or repriced while it
	// runs must not change what the buyer pays or lose the provider its work.
	sp := g.sp()
	kept := cands[:0]
	for _, c := range cands {
		if sp != nil && sp.Models[c] == nil {
			continue // withdrawn just now
		}
		if !teeModel(c) || g.listedTEE(c) {
			kept = append(kept, c)
		}
	}
	if cands = kept; len(cands) == 0 && !teeModel(meta.Model) {
		apiError(w, r, http.StatusServiceUnavailable, "upstream", "no provider offers this model right now")
		return
	}
	if len(cands) == 0 {
		apiError(w, r, http.StatusBadRequest, "invalid",
			"tee/ models are not offered through the public gateway: the gateway would see the plaintext. Use your own node for end-to-end sealed requests")
		return
	}
	freeOK := sp == nil || sp.Models[cands[0]].Free

	if !g.acquire(k.ID, maxConc) {
		w.Header().Set("Retry-After", "2")
		apiError(w, r, http.StatusTooManyRequests, "concurrency",
			fmt.Sprintf("too many concurrent requests for this key (max %d); retry when one finishes", maxConc))
		return
	}
	defer g.release(k.ID)
	select {
	case g.slots <- struct{}{}:
		defer func() { <-g.slots }()
	default:
		w.Header().Set("Retry-After", "5")
		apiError(w, r, http.StatusServiceUnavailable, "concurrency", "the gateway is at capacity; retry in a few seconds")
		return
	}

	// Free tokens first. They are counted per key, per client address (so
	// more keys from one address add nothing) and for all keys together. A
	// request reserves its input and its output limit up front, so parallel
	// requests cannot spend the same remainder; a free request's output
	// limit is lowered to what is left. Past the free tokens, a key with a
	// positive balance goes on and pays per token.
	outCap := meta.MaxTokens
	if meta.MaxCompl > 0 {
		outCap = meta.MaxCompl
	}
	// One answer per request: n or best_of would multiply the output past
	// what the request held and what its limits allow.
	body = dropFields(body, "n", "best_of")
	est := int64(len(body))/4 + 1 // of what is sent on
	// Input tokens can be no more than the body's bytes, plus room for
	// images sent by URL, which cost tokens without bytes. A paid request
	// holds input at this bound, not at the estimate, so what it is charged
	// can never pass what it held.
	// The chat template adds a few tokens per message.
	plain := plainLetters(body)
	inBound := int64(len(body)) + 4096*int64(bytes.Count(plain, []byte(`"image`))) + 16*int64(bytes.Count(plain, []byte(`"role"`))) + 64
	ip := "ip:" + g.ipBucket(r)
	var freeLeft, allowedOut, reserved int64
	var why string
	if freeOK {
		freeLeft, allowedOut, reserved, why = g.admitFree(k.ID, ip, daily, est, outCap, paid)
	}
	if !paid && reserved == 0 && daily <= 0 {
		// Nothing resets at midnight for this key, so no 429 and no Retry-After:
		// clients would retry a request that cannot succeed.
		apiError(w, r, http.StatusPaymentRequired, "balance", g.noFreeTokens(r))
		return
	}
	if !paid && reserved == 0 {
		w.Header().Set("Retry-After", strconv.Itoa(secondsToUTCMidnight()))
		msg := "daily free token cap reached: no free tokens left today " + why
		if freeLeft > 0 {
			msg = fmt.Sprintf("this request (about %d input tokens) does not fit in the %d free tokens left today %s", est, freeLeft, why)
		}
		msg += ". Free tokens reset at 00:00 UTC. Run your own node for more: https://bitllm.org"
		if g.billing != nil {
			msg += `. Or prepay in USDC or ETH: POST /billing/invoice {"usd": 5, "chain": "ethereum", "currency": "USDC"} with this key`
		}
		apiError(w, r, http.StatusTooManyRequests, "quota", msg)
		return
	}
	if !paid {
		if !g.acquireFree(r.Context()) {
			g.unreserve(k.ID, ip, reserved)
			w.Header().Set("Retry-After", "10")
			apiError(w, r, http.StatusTooManyRequests, "concurrency", "all slots for free requests are busy; retry in a few seconds")
			return
		}
		defer g.releaseFree()
		body = setMaxTokens(body, meta.MaxCompl > 0, allowedOut)
	}
	// A paid request holds its worst case against the balance before it
	// starts (input plus output limit, less the free tokens reserved for it, at
	// the dearest candidate), so a key cannot overdraw and leave the pool paying
	// a partner for it. Each candidate gets its own output limit, what the balance
	// covers there: a dear fallback does not shorten the answer of the first. One
	// the balance does not cover is not tried.
	var held int64
	var outCaps map[string]int64 // paid requests: the output limit at each candidate
	for try := 1; paid && g.billing != nil; try++ {
		avail := g.billing.Available(k.ID)
		outCaps = map[string]int64{}
		full := outCap
		if full <= 0 {
			full = 32768 // no limit asked for: a long answer
		}
		full = min(full, 1<<30) // as much as afford looks for
		var want int64
		for _, c := range cands {
			var credit int64
			if sp == nil || sp.Models[c].Free { // free tokens pay nothing at a partner
				if n, _, ok := g.afford(g.sellPriceIn(sp, c), avail, inBound, reserved, full); !ok || n < full {
					// A small balance: free tokens for the worst case too.
					// Only then, because other requests cannot use them
					// meanwhile.
					more := g.reserveMore(k.ID, ip, daily, inBound+full-reserved)
					if _, _, ok := g.afford(g.sellPriceIn(sp, c), avail, inBound, reserved+more, outCap); ok {
						reserved += more
					} else { // still not enough: this one is not tried
						g.unreserve(k.ID, ip, more)
					}
				}
				credit = reserved
			}
			if n, cost, ok := g.afford(g.sellPriceIn(sp, c), avail, inBound, credit, outCap); ok {
				outCaps[c], want = n, max(want, cost)
			}
		}
		if len(outCaps) == 0 {
			g.unreserve(k.ID, ip, reserved)
			apiError(w, r, http.StatusPaymentRequired, "quota", fmt.Sprintf(
				"the balance ($%.4f) does not cover this request (about %d input tokens) at this model's price; prepay: POST /billing/invoice", float64(avail)/1e6, est))
			return
		}
		// Check and hold in one step: parallel requests cannot all pass the
		// check above and overdraw together.
		if held = g.billing.Hold(k.ID, want); held < want {
			g.billing.Release(k.ID, held)
			held = 0
			if try < 5 {
				continue // another one took part of it meanwhile: look again at what is left
			}
			g.unreserve(k.ID, ip, reserved)
			apiError(w, r, http.StatusPaymentRequired, "quota", "the balance not held by this key's other requests in flight does not cover this one; wait for them or prepay: POST /billing/invoice")
			return
		}
		cands = slices.DeleteFunc(cands, func(c string) bool { _, ok := outCaps[c]; return !ok })
		break
	}

	// One prefix cache per key on servers that partition theirs (vLLM
	// cache_salt, which a server running bitllm --cache-salt mixes with the
	// pool's own peer id): a buyer cannot time other buyers' prompts against
	// the cache. A salt the buyer sent is replaced, never passed on.
	body = setCacheSalt(body, g.cacheSalt(k.ID))

	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))

	tools := offersTools(body)
	var m *meter
	var provider string
	served := cands[0]
	// Accounting runs in a defer: when the client goes away mid-stream the
	// reverse proxy aborts the handler with a panic, and whatever was
	// generated until then must still be counted, charged and logged.
	defer func() {
		defer func() { g.unreserve(k.ID, ip, reserved) }() // unless they were counted as used
		defer g.billing.Release(k.ID, held)                // after the charge below
		if r.Context().Err() != nil {
			rec.Canceled = true
		}
		if m == nil {
			g.usage.Add(k.ID, 0, 0)
			return
		}
		m.Close() // idempotent; makes sure the tail is parsed
		in, out, estimated := m.tokens()
		said := TokenPair{m.in, m.out}
		if paid { // the serving node reports usage: hold it to what it could be
			if n, ok := outCaps[served]; ok {
				out = min(out, n) // it was not allowed to write more
			}
			// A token takes at least a byte on the wire: a provider cannot
			// claim more output than it sent (a 2-byte answer reporting a
			// billion tokens would otherwise take the whole hold).
			out = min(out, m.bytes, m.text.limit())
			if said.Out > out || m.text.n == 0 && out > hiddenPerAnswer {
				logger.Warn("output count does not fit the answer", "provider", provider, "model", served, "key", k.ID,
					"reported_out", said.Out, "out", out, "text_bytes", m.text.n, "bytes", m.bytes)
			}
			in = min(in, inBound) // a token is at least a byte, images aside
			m.cached = min(m.cached, in)
		}
		if m.text.n > 0 {
			g.hosts.answered(hostID(served, sp.model(served)), time.Now())
		}
		total := in + out
		if paid && (sp == nil || sp.Models[served].Free) { // also after a fallback to a free model
			reserved += g.reserveMore(k.ID, ip, daily, total-reserved)
		}
		free := min(total, reserved)
		if !paid {
			free = total // admitted as free: what the estimate missed is not a debt
		}
		if sp != nil && !sp.Models[served].Free {
			free = 0 // a fallback to a partner's model is never free
		}
		g.usage.Add(k.ID, in, out)
		// From reserved to used in one step: a parallel request must not see
		// them as both.
		g.mu.Lock()
		g.ipUsage.Add(freeKey(k.ID), free, 0) // paid tokens use up no free ones
		g.ipUsage.Add(ip, free, 0)
		g.free.add(time.Now(), free)
		g.unreserveLocked(k.ID, ip, reserved)
		reserved = 0
		g.mu.Unlock()
		price := g.sellPriceIn(sp, served)
		charged, ethGwei, ethMicros := g.chargePaid(k.ID, price, free, in, m.cached, out, held) // never past what it held
		rec.In, rec.Out, rec.Estimated, rec.Provider = in, out, estimated, provider
		if total > 0 {
			wk := Work{TS: start.UTC(), Key: k.ID, Model: served, Provider: provider, In: in, Cached: min(m.cached, in), Out: out,
				Estimated: estimated, Stream: meta.Stream, Canceled: rec.Canceled, ETHGwei: ethGwei, ETHMicros: ethMicros, TextBytes: m.text.n}
			if m.reported {
				wk.Reported = &said
			}
			if paid && g.billing != nil {
				wk.Charged = &charged
			}
			if ms := sp.model(served); ms != nil {
				if ms.PassThrough {
					wk.Price = &price
				} else if len(ms.Pay) > 0 {
					wk.Pay = ms.Pay // paid at the rates of the day it was served
				}
			}
			wk.measure(start, m)
			if wk.Pay != nil {
				wk.Lane = sp.model(served).lane(wk)
			}
			rec.TTFTms, rec.TokS = wk.TTFTms, wk.TokS
			g.work.Add(wk)
			g.stats.add(hostID(served, sp.model(served)), wk.TokS, wk.TTFTms)
		}
	}()
	for i, cand := range cands {
		served = cand
		provider = ""
		if reserved > 0 && !slices.ContainsFunc(cands[i:], func(c string) bool { return sp == nil || sp.Models[c].Free }) {
			g.unreserve(k.ID, ip, reserved) // no model left that takes free tokens: others may have them
			reserved = 0
		}
		last := i == len(cands)-1
		net, peerID := cand, ""
		if sp != nil {
			if ms := sp.Models[cand]; ms != nil && ms.NetModel != "" {
				net, peerID = ms.NetModel, ms.Peer
			}
		}
		fwd := rewriteForProvider(body, net)
		if n, ok := outCaps[cand]; ok {
			// Always write the limit back in its one canonical spelling: the
			// gateway reads JSON keys case-insensitively, the serving node does
			// not, so {"Max_Tokens":5} would be held and charged for 5 tokens
			// while the node generated without a limit.
			fwd = setMaxTokens(fwd, meta.MaxCompl > 0, n)
		}
		if ms := sp.model(cand); ms != nil && !ms.PassThrough && peerID != "" && slices.Contains(sp.Trusted, peerID) {
			fwd = g.tagKey(fwd, r.URL.Path, k.ID, !paid && ms.Free && !g.billing.Holds(k.ID))
		}
		r.Header.Del("X-Bitllm-Ask-Peer-Gw")
		if peerID != "" {
			r.Header.Set("X-Bitllm-Ask-Peer-Gw", peerID) // set by us, after the buyer's headers were read
		}
		r.Body = io.NopCloser(bytes.NewReader(fwd))
		r.ContentLength = int64(len(fwd))
		retry := false
		proxy := *g.proxy
		proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, errRetry) {
				retry = true // nothing was written; the loop tries the next provider
				return
			}
			g.proxy.ErrorHandler(w, r, err)
		}
		proxy.ModifyResponse = func(resp *http.Response) error {
			for h := range resp.Header { // which node answered is the pool's business, not the buyer's
				if strings.HasPrefix(strings.ToLower(h), "x-bitllm-") {
					if strings.EqualFold(h, "X-Bitllm-Peer") && resp.StatusCode/100 == 2 {
						provider = resp.Header.Get(h)
					}
					resp.Header.Del(h)
				}
			}
			if sp != nil {
				if ms := sp.Models[cand]; ms != nil && ms.Brand != "" {
					resp.Header.Set("X-Pool-Provider", ms.Brand)
				}
			}
			if resp.StatusCode/100 != 2 {
				// errors carry no usage and are not charged
				if resp.StatusCode/100 == 5 || resp.StatusCode == 403 || resp.StatusCode == 404 {
					g.hosts.failed(hostID(cand, sp.model(cand)))
				}
				raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
				resp.Body.Close()
				if st, nb, ok := friendlyUpstreamError(r, resp.StatusCode, raw, meta.Model); ok {
					if !last {
						logger.Info("provider unavailable, trying the next", "model", cand, "status", resp.StatusCode)
						return errRetry
					}
					resp.StatusCode, raw = st, nb
					resp.Header.Set("Content-Type", "application/json")
					if st == 503 && resp.Header.Get("Retry-After") == "" {
						resp.Header.Set("Retry-After", "30")
					}
				}
				resp.Body = io.NopCloser(bytes.NewReader(raw))
				resp.ContentLength = int64(len(raw))
				resp.Header.Set("Content-Length", strconv.Itoa(len(raw)))
				return nil
			}
			if reserved > 0 && sp != nil && !sp.Models[cand].Free {
				g.unreserve(k.ID, ip, reserved) // this one answers, and it takes no free tokens
				reserved = 0
			}
			sse := isEventStream(resp.Header.Get("Content-Type"))
			m = newMeter(resp.Body, sse, nil)
			m.bodyIn = est
			m.text.tools = tools
			resp.Body = m
			return nil
		}
		proxy.ServeHTTP(w, r)
		if !retry {
			break
		}
	}
}

// plainLetters writes the JSON escapes of ASCII letters and "_" in body as the
// characters themselves, so a key is found however it was spelled.
func plainLetters(body []byte) []byte {
	if !bytes.Contains(body, []byte(`\u00`)) {
		return body
	}
	out := make([]byte, 0, len(body))
	for i := 0; i < len(body); i++ {
		if body[i] != '\\' || i+1 == len(body) {
			out = append(out, body[i])
			continue
		}
		if body[i+1] == 'u' && i+6 <= len(body) {
			c, err := strconv.ParseUint(string(body[i+2:i+6]), 16, 16)
			if err == nil && (c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_') {
				out = append(out, byte(c))
				i += 5
				continue
			}
		}
		out = append(out, body[i], body[i+1]) // both, so that `\\u0061` stays text
		i++
	}
	return out
}

// setMaxTokens rewrites the output limit of a request body (max_tokens, or
// max_completion_tokens when the client used that). Every case variant of
// both names goes first: Go reads them case-insensitively (the last one
// wins) while the node and vLLM read only the exact key, so a body with
// "max_tokens":100000 and "Max_Tokens":10 must not slip past the limit.
// cacheSalt is a key's cache_salt: an HMAC under a secret of this process,
// so no buyer can compute another's.
func (g *Gateway) cacheSalt(key string) string {
	m := hmac.New(sha256.New, g.saltKey[:])
	m.Write([]byte(key))
	return hex.EncodeToString(m.Sum(nil)[:16])
}

// tagKey tells the abuse check on the pool's own node which key sent a
// request, in the field each API has for that. Whatever the buyer put there is
// replaced. Only a request that runs on free tokens alone gets the tag, and the
// check reads nothing without it: a key with a balance may be charged, so its
// requests are not marked, also where free tokens turn out to cover them. The tag carries a MAC, so nobody else who reaches the node can put
// a request in another key's name. A partner's node never gets it.
func (g *Gateway) tagKey(body []byte, path, key string, free bool) []byte {
	var mac func(string) string
	switch {
	case g.stakers != nil:
		mac = g.stakers.mac
	case g.wallets != nil:
		mac = g.wallets.mac // the same salt
	default:
		return body
	}
	body = dropFields(body, "user", "metadata")
	if !free {
		return body
	}
	tag := key + "." + mac("guard-free:"+key)
	var m map[string]json.RawMessage
	if json.Unmarshal(body, &m) != nil {
		return body
	}
	if path == "/v1/messages" {
		m["metadata"], _ = json.Marshal(map[string]string{"user_id": tag})
	} else {
		m["user"], _ = json.Marshal(tag)
	}
	out, err := json.Marshal(m)
	if err != nil {
		return body
	}
	return out
}

// setCacheSalt replaces any cache_salt in the body, in any letter case, with salt.
func setCacheSalt(body []byte, salt string) []byte {
	var m map[string]json.RawMessage
	if json.Unmarshal(body, &m) != nil {
		return body
	}
	for k := range m {
		if strings.EqualFold(k, "cache_salt") {
			delete(m, k)
		}
	}
	m["cache_salt"], _ = json.Marshal(salt)
	out, err := json.Marshal(m)
	if err != nil {
		return body
	}
	return out
}

func setMaxTokens(body []byte, completion bool, n int64) []byte {
	var m map[string]json.RawMessage
	if json.Unmarshal(body, &m) != nil {
		return body
	}
	for k := range m {
		if strings.EqualFold(k, "max_tokens") || strings.EqualFold(k, "max_completion_tokens") {
			delete(m, k)
		}
	}
	name := "max_tokens"
	if completion {
		name = "max_completion_tokens"
	}
	m[name], _ = json.Marshal(n)
	out, err := json.Marshal(m)
	if err != nil {
		return body
	}
	return out
}

// dropFields removes top-level fields (any case) from a JSON body.
func dropFields(body []byte, names ...string) []byte {
	var m map[string]json.RawMessage
	if json.Unmarshal(body, &m) != nil {
		return body
	}
	changed := false
	for k := range m {
		for _, n := range names {
			if strings.EqualFold(k, n) {
				delete(m, k)
				changed = true
			}
		}
	}
	if !changed {
		return body
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false) // "<" as \u003c is six bytes for one
	if enc.Encode(m) != nil {
		return body
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n"))
}

// maxDebt: a key that owes more than this (micro-USD) is refused until it
// prepays. Debt comes only from the one request that ran past the free tokens.
const maxDebt = 10_000

func refuseDebt(w http.ResponseWriter, r *http.Request, bal int64) {
	apiError(w, r, http.StatusPaymentRequired, "quota", fmt.Sprintf(
		"this key owes $%.4f from requests that ran past its free tokens; prepay in USDC or ETH to go on: POST /billing/invoice {\"usd\": 5, \"chain\": \"ethereum\", \"currency\": \"USDC\"}", float64(-bal)/1e6))
}

// afford is the output limit a paid request gets at price p, at most outCap (<= 0:
// none asked for), and the most it can then be charged: in input tokens and out
// output tokens, with credit of them free (chargePaid takes the free share off the
// whole cost). ok is false when avail does not cover a useful answer.
func (g *Gateway) afford(p Price, avail, in, credit, outCap int64) (out, cost int64, ok bool) {
	at := func(out int64) int64 {
		if in+out <= credit {
			return 0
		}
		full := float64(in)*p.In + float64(out)*p.Out
		return int64(full*float64(in+out-credit)/float64(in+out)) + 2 // what rounding may add
	}
	most := int64(1 << 30)
	if p.Out <= 0 {
		most = g.cfg.MinFreeOutput * 1000
	}
	if outCap > 0 {
		most = min(most, outCap)
	}
	least := min(most, g.cfg.MinFreeOutput)
	if at(least) > max(0, avail) {
		return 0, 0, false
	}
	// The cost only grows with the output: the largest one avail covers.
	out = least + int64(sort.Search(int(most-least), func(i int) bool { return at(least+int64(i)+1) > max(0, avail) }))
	return out, at(out), true
}

// admitFree decides, under one lock, how many free tokens a request may use
// and reserves them, so that parallel requests cannot spend the same
// remainder. Left is the least of what remains to the key, to its client
// address and to everyone today, after what requests in flight reserved;
// why says which one binds. A paid request reserves what free tokens it may
// use (its input and output limit, at most what is left). A free request
// needs room for its input and MinFreeOutput of answer; it reserves its
// input plus an output limit lowered to what is left (allowedOut), or
// nothing when it does not fit (reserved 0: refuse it).
func (g *Gateway) admitFree(key, ip string, daily, est, outCap int64, paid bool) (left, allowedOut, reserved int64, why string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	left, why = g.freeLeftLocked(key, ip, daily)
	if paid {
		reserved = min(left, est)
		reserved += min(left-reserved, max(outCap, 0))
	} else {
		allowedOut = left - est
		if allowedOut < g.cfg.MinFreeOutput {
			return left, 0, 0, why
		}
		if outCap > 0 && outCap < allowedOut {
			allowedOut = outCap
		}
		reserved = est + allowedOut
	}
	if reserved > 0 {
		g.resv[key] += reserved
		g.resv[ip] += reserved
		g.resv[poolResv] += reserved
	}
	return left, allowedOut, reserved, why
}

// freeKey is where ipUsage counts the free tokens of a key.
func freeKey(id string) string { return "key:" + id }

// freeLeftLocked: the free tokens nobody has used or reserved yet (g.mu held).
func (g *Gateway) freeLeftLocked(key, ip string, daily int64) (left int64, why string) {
	left = daily - g.ipUsage.Today(freeKey(key)).Total() - g.resv[key]
	why = fmt.Sprintf("for this key (%d a day)", daily)
	if l := daily - g.ipUsage.Today(ip).Total() - g.resv[ip]; l < left {
		left, why = l, fmt.Sprintf("for your address (%d a day, whatever the number of keys)", daily)
	}
	if p := g.free.left(time.Now()) - g.resv[poolResv]; p < left {
		left, why = p, "for all keys together"
	}
	return max(0, left), why
}

// reserveMore takes up to n more free tokens: for a finished request that used
// more than it could reserve (with no output limit in the request, only its
// input was known), and for one that a small balance does not cover.
func (g *Gateway) reserveMore(key, ip string, daily, n int64) int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	left, _ := g.freeLeftLocked(key, ip, daily)
	n = max(0, min(n, left))
	if n > 0 {
		g.resv[key] += n
		g.resv[ip] += n
		g.resv[poolResv] += n
	}
	return n
}

const poolResv = "\x00pool"

func (g *Gateway) unreserve(key, ip string, n int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.unreserveLocked(key, ip, n)
}

func (g *Gateway) unreserveLocked(key, ip string, n int64) {
	for _, id := range []string{key, ip, poolResv} {
		if g.resv[id] -= n; g.resv[id] <= 0 {
			delete(g.resv, id)
		}
	}
}

// models serves /v1/models from the upstream, filtered by the public probe.
func (g *Gateway) models(w http.ResponseWriter, r *http.Request) {
	probed := g.probes.Usable(r.Context())
	usable, sp := probed, g.sp()
	if sp != nil {
		std := map[string]bool{}
		for name, ms := range sp.Models {
			if (ms.NetModel == "" || ms.NetModel == name) && g.listed(name, ms, probed) { // offers: addRoutes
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
	out, err := filterModels(b, usable, g.listedTEE)
	if err == nil && sp != nil && len(sp.Routes) > 0 {
		out, err = addRoutes(out, b, sp, func(name string, ms *ModelSpec) bool { return g.listed(name, ms, probed) })
	}
	if err == nil {
		out, err = g.addPricing(out)
	}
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
