package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

func (s *Signup) clientIP(r *http.Request) string {
	if s.TrustProxyHeader != "" {
		if v := strings.TrimSpace(strings.Split(r.Header.Get(s.TrustProxyHeader), ",")[0]); v != "" {
			return v
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// ipBucket groups IPv6 clients by /64, which one user usually owns whole.
func ipBucket(ip string) string {
	p := net.ParseIP(ip)
	if p != nil && p.To4() == nil {
		return p.Mask(net.CIDRMask(64, 128)).String()
	}
	return ip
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
	h := sha256.Sum256([]byte("bitllm-gw-ip:" + ipBucket(s.clientIP(r))))
	ipKey := hex.EncodeToString(h[:8]) // never store the address itself
	s.mu.Lock()
	now := s.now()
	if last, ok := s.byIP[ipKey]; ok && now.Sub(last) < 24*time.Hour {
		s.mu.Unlock()
		w.Header().Set("Retry-After", "3600")
		apiError(w, r, http.StatusTooManyRequests, "quota", "one key per address per day; keep the one you have, and prepay to go past its free allowance")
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
	resp := map[string]any{
		"key": tok, "id": k.ID,
		"free_tokens_per_day": daily,
		"note": "Shown once: keep it. Use it as an OpenAI or Anthropic API key with this gateway as the base URL. " +
			"Past the free allowance, prepay in USDC: POST /billing/invoice with this key.",
	}
	if g.billing != nil {
		resp["billing"] = "/billing"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(resp)
}

// freePool caps the free tokens all keys together use per UTC day, so that
// many anonymous keys cannot add up to more than the pool chooses to give.
type freePool struct {
	mu    sync.Mutex
	day   string
	used  int64
	limit int64 // 0 = no shared cap
}

func (f *freePool) room(now time.Time) bool {
	if f == nil || f.limit <= 0 {
		return true
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.roll(now)
	return f.used < f.limit
}

func (f *freePool) add(now time.Time, n int64) {
	if f == nil || f.limit <= 0 || n <= 0 {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.roll(now)
	f.used += n
}

func (f *freePool) roll(now time.Time) {
	if d := now.UTC().Format(time.DateOnly); d != f.day {
		f.day, f.used = d, 0
	}
}
