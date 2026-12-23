package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Signup hands out keys with no account: no GitHub, no email, no KYC, in
// line with paying in crypto. Abuse is bounded instead of gated: one key per
// client IP per day, a small free allowance per key, and a free budget for
// all keys together per day. Past those, a key keeps going only on a
// prepaid balance.
type Signup struct {
	keysPath string
	// TrustProxyHeader: take the client IP from this header (e.g.
	// CF-Connecting-IP behind a Cloudflare tunnel). Empty = the TCP peer.
	TrustProxyHeader string
	now              func() time.Time

	mu    sync.Mutex
	byIP  map[string]time.Time // hashed IP -> last key issued
	today string
}

func NewSignup(keysPath, proxyHeader string) *Signup {
	return &Signup{keysPath: keysPath, TrustProxyHeader: proxyHeader, now: time.Now, byIP: map[string]time.Time{}}
}

func (s *Signup) clientIP(r *http.Request) string { return clientIP(r, s.TrustProxyHeader) }

// ipBucket groups IPv6 clients by /48: providers often hand one user a /56
// or a /48, so a /64 would give one person thousands of addresses.
func ipBucket(ip string) string {
	p := net.ParseIP(ip)
	if p != nil && p.To4() == nil {
		return p.Mask(net.CIDRMask(48, 128)).String()
	}
	return ip
}

// clientIP is the caller's address: from header when the gateway sits behind
// a proxy that sets it (and nothing else can reach the gateway), else the TCP peer.
func clientIP(r *http.Request, header string) string {
	if header != "" {
		if v := strings.TrimSpace(strings.Split(r.Header.Get(header), ",")[0]); v != "" {
			return v
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// hashedBucket is what is stored about an address: a short hash of its
// bucket, never the address.
func hashedBucket(ip string) string {
	h := sha256.Sum256([]byte("bitllm-gw-ip:" + ipBucket(ip)))
	return hex.EncodeToString(h[:8])
}

func (g *Gateway) ipBucket(r *http.Request) string {
	return hashedBucket(clientIP(r, g.cfg.ClientIPHeader))
}

func (g *Gateway) serveSignup(w http.ResponseWriter, r *http.Request) {
	s := g.signup
	if s == nil {
		apiError(w, r, http.StatusNotFound, "not_found", "this gateway issues keys by hand")
		return
	}
	if r.Method != "POST" {
		w.Header().Set("Allow", "POST")
		apiError(w, r, http.StatusMethodNotAllowed, "invalid", "POST /keys to get a key")
		return
	}
	ipKey := hashedBucket(s.clientIP(r)) // never store the address itself
	s.mu.Lock()
	now := s.now()
	if last, ok := s.byIP[ipKey]; ok && now.Sub(last) < 24*time.Hour {
		s.mu.Unlock()
		w.Header().Set("Retry-After", "3600")
		use := "prepay to go past its free allowance"
		if _, daily := g.limits(&Key{}); daily <= 0 {
			use = "see " + baseURL(r) + " for what makes it work"
		}
		apiError(w, r, http.StatusTooManyRequests, "quota", "one key per address per day; keep the one you have, and "+use)
		return
	}
	s.byIP[ipKey] = now
	if d := now.UTC().Format(time.DateOnly); d != s.today { // forget old entries once a day
		for k, t := range s.byIP {
			if now.Sub(t) >= 24*time.Hour {
				delete(s.byIP, k)
			}
		}
		s.today = d
	}
	s.mu.Unlock()

	k, tok, err := CreateKey(s.keysPath, "anon", "")
	if err != nil {
		logger.Error("signup failed", "err", err)
		apiError(w, r, http.StatusInternalServerError, "upstream", "could not create a key, try again later")
		return
	}
	_, daily := g.limits(k)
	after := "Past the free allowance, prepay in USDC or ETH: POST /billing/invoice with this key."
	if daily <= 0 {
		after = "But " + g.noFreeTokens(r)
	}
	resp := map[string]any{
		"key": tok, "id": k.ID,
		"free_tokens_per_day": daily,
		"note":                "Shown once: keep it. Use it as an OpenAI or Anthropic API key with this gateway as the base URL. " + after,
	}
	if g.billing != nil {
		resp["billing"] = "/billing"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(resp)
}

// noFreeTokens tells the holder of a key with no daily allowance and no
// balance what makes it work.
func (g *Gateway) noFreeTokens(r *http.Request) string {
	msg := "this key has no free tokens and no balance"
	if bl := g.billing; bl != nil {
		chain, cur := "ethereum", "USDC"
		if _, ok := bl.chains[chain]; !ok {
			for n := range bl.chains {
				chain = n
			}
		}
		if _, ok := bl.ethChain(); ok {
			cur = "USDC or ETH"
		}
		msg += fmt.Sprintf(`. Prepay in %s to use it: POST /billing/invoice {"usd": 5, "chain": "%s", "currency": "USDC"} with this key, then send the amount it returns. Steps: %s`, cur, chain, baseURL(r))
	}
	if offer := g.walletOffer(); offer != "" {
		msg += ". " + offer
	}
	return msg
}

// walletOffer says who gets free tokens, "" when there is no such offer.
func (g *Gateway) walletOffer() string {
	w := g.wallets
	if w == nil || w.ended() != "" {
		return ""
	}
	var rules []string
	for _, n := range w.chainNames() {
		rules = append(rules, w.chains[n].rule())
	}
	return fmt.Sprintf("Free instead: a wallet that held %s can get its own key with %d free tokens per UTC day for %s, while the pool's shared daily limit lasts: https://bitllm.org/free/",
		strings.Join(rules, ", or "), w.Daily, w.Model)
}

// freePool caps the free tokens all keys together use per UTC day, so that
// many anonymous keys cannot add up to more than the pool chooses to give.
// It counts in the same persisted store as the per-address usage, so a
// restart does not hand out the day's free tokens again.
type freePool struct {
	limit int64 // 0 = no shared cap
	store *Usage
}

const poolCounter = "pool"

func (f *freePool) left(now time.Time) int64 {
	if f == nil || f.limit <= 0 || f.store == nil {
		return 1 << 62
	}
	return f.limit - f.store.Today(poolCounter).Input
}

func (f *freePool) add(now time.Time, n int64) {
	if f == nil || f.limit <= 0 || f.store == nil || n <= 0 {
		return
	}
	f.store.Add(poolCounter, n, 0)
}
