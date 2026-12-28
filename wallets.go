package main

import (
	"context"
	"crypto/hmac"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Free tokens for crypto wallets. Whoever held enough on a chain at a snapshot
// signs a text message with that wallet and gets an API key with a daily
// allowance. The balance is read as it was at the snapshot, never as it is
// now, so the same coins cannot be moved from wallet to wallet to claim many
// times. Holding them cost something, which is what makes a wallet worth more
// than an IP address as an identity.
//
// Ethereum is the first chain; a chain is anything that can name an address,
// check a signature over a text and tell a balance at its snapshot
// (walletChain), so Solana or Bitcoin are another implementation of that.

// walletChain is one blockchain whose holders may claim.
type walletChain interface {
	name() string                      // in URLs and in keys.json's hashes: "ethereum"
	parse(addr string) (string, error) // the canonical form, which is hashed
	show(addr string) string           // the form shown to the user
	message(addr string, issued time.Time) string
	signed(ctx context.Context, addr, msg, sig string) (bool, error)
	held(ctx context.Context, addr string) (bool, error) // enough at the snapshot
	rule() string                                        // what "enough" means, for people
	snapshot() map[string]any                            // the snapshot, for the API
}

// Wallets serves /wallets.
type Wallets struct {
	chains     map[string]walletChain
	keysPath   string
	salt       []byte
	Daily      int64
	Concurrent int
	Until      time.Time // zero = no end
	Origin     string
	Model      string
	stakers    *Stakers // nil, or stakers keep their own, larger allowance
	funnel     *Funnel
	now        func() time.Time

	mu    sync.Mutex
	tries map[string]int // lookups and claims per client address this hour
	hour  int64
	held  map[string]bool // chain:address -> answer; a past balance never changes
}

const walletMaxTries = 60

func OpenWallets(dataDir string, chains ...walletChain) (*Wallets, error) {
	salt, err := openSalt(dataDir)
	if err != nil {
		return nil, err
	}
	w := &Wallets{chains: map[string]walletChain{}, keysPath: filepath.Join(dataDir, "keys.json"), salt: salt,
		Daily: 2_000_000, Concurrent: 2, now: time.Now, tries: map[string]int{}, held: map[string]bool{}}
	for _, c := range chains {
		w.chains[c.name()] = c
	}
	return w, nil
}

func (w *Wallets) mac(text string) string {
	m := hmac.New(sha256.New, w.salt)
	m.Write([]byte(text))
	return hex.EncodeToString(m.Sum(nil)[:16])
}

// walletOwner names a wallet in keys.json without revealing its address.
func walletOwner(mac func(string) string, chain, addr string) string {
	return "wallet:" + mac(chain+":"+addr)
}

func (w *Wallets) allow(ip string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if h := w.now().Unix() / 3600; h != w.hour {
		w.hour, w.tries = h, map[string]int{}
	}
	w.tries[ip]++
	return w.tries[ip] <= walletMaxTries
}

func (w *Wallets) heldAt(ctx context.Context, c walletChain, addr string) (bool, error) {
	k := c.name() + ":" + addr
	w.mu.Lock()
	v, ok := w.held[k]
	w.mu.Unlock()
	if ok {
		return v, nil
	}
	v, err := c.held(ctx, addr)
	if err != nil {
		return false, err
	}
	w.mu.Lock()
	if len(w.held) > 200_000 {
		w.held = map[string]bool{}
	}
	w.held[k] = v
	w.mu.Unlock()
	return v, nil
}

// staker: the address is in the stakers' snapshot and their offer still runs,
// so it gets their terms, and keeps any staker key it has.
func (w *Wallets) staker(c walletChain, addr string) bool {
	if w.stakers == nil || c.name() != "ethereum" || w.stakers.ended() != "" {
		return false
	}
	_, ok := w.stakers.list.Addresses[addr]
	return ok
}

// terms are the allowance this address gets.
func (w *Wallets) terms(staker bool) (daily int64, conc int, until time.Time) {
	if staker {
		return w.stakers.Daily, 0, w.stakers.Until
	}
	return w.Daily, w.Concurrent, w.Until
}

// issue gives addr its key: one per address for good, shared with the
// stakers' offer, so a staker who comes here keeps the staker key and its
// allowance. Claiming again replaces the secret and keeps the key's id, today's
// usage and any suspension.
func (w *Wallets) issue(c walletChain, addr string, staker bool, issued time.Time) (k *Key, tok string, err error) {
	owners := []string{walletOwner(w.mac, c.name(), addr)}
	if c.name() == "ethereum" { // also when the stakers' offer is off: its keys stay
		owners = append(owners, stakerOwner(w.mac, addr))
	}
	owner := owners[0]
	if staker {
		owner = owners[1]
	}
	daily, conc, until := w.terms(staker)
	raw := make([]byte, 32)
	crand.Read(raw)
	k, tok = newKey(raw, owner, "")
	err = editKeys(w.keysPath, func(kf *keyFile) error {
		old, err := addressKey(kf, owner, owners...)
		if err != nil {
			return err
		}
		if old != nil {
			if !issued.After(old.Claimed) {
				return errStakerReplay
			}
			// The address itself signed, so it has the last word over a linked wallet.
			old.Hash, old.Prefix, old.Claimed, old.Via = k.Hash, k.Prefix, issued, ""
			old.DailyTokens, old.MaxConcurrent, old.FreeUntil = daily, conc, until
			k = old
			return nil
		}
		k.Claimed, k.DailyTokens, k.MaxConcurrent, k.FreeUntil = issued, daily, conc, until
		kf.Keys = append(kf.Keys, k)
		return nil
	})
	return k, tok, err
}

func containsStr(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func (g *Gateway) serveWallets(rw http.ResponseWriter, r *http.Request) {
	w := g.wallets
	if w == nil {
		apiError(rw, r, http.StatusNotFound, "not_found", "this gateway has no offer for wallets")
		return
	}
	rw.Header().Set("Cache-Control", "no-store")
	if w.Origin != "" {
		rw.Header().Set("Access-Control-Allow-Origin", w.Origin)
		rw.Header().Set("Vary", "Origin")
	}
	if r.URL.Path == "/wallets/funnel" {
		g.serveFunnel(rw, r)
		return
	}
	base := "https://" + r.Host
	if strings.HasPrefix(r.Host, "127.0.0.1") || strings.HasPrefix(r.Host, "localhost") {
		base = "http://" + r.Host
	}
	reply := func(code int, v map[string]any) {
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(code)
		json.NewEncoder(rw).Encode(v)
	}
	limited := func() bool {
		if w.allow(g.ipBucket(r)) {
			return false
		}
		rw.Header().Set("Retry-After", "3600")
		apiError(rw, r, http.StatusTooManyRequests, "quota", "too many tries from your address; try again in an hour")
		return true
	}
	chainOf := func(name string) (walletChain, bool) {
		if name == "" {
			name = "ethereum"
		}
		c, ok := w.chains[name]
		if !ok {
			apiError(rw, r, http.StatusBadRequest, "invalid", "no offer for the chain "+strconv.Quote(name)+" yet; this one has "+strings.Join(w.chainNames(), ", "))
		}
		return c, ok
	}
	switch r.Method {
	case "OPTIONS":
		rw.Header().Set("Access-Control-Allow-Methods", "GET, POST")
		rw.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		rw.WriteHeader(http.StatusNoContent)
	case "GET":
		q := r.URL.Query()
		if q.Get("address") == "" {
			rw.Header().Set("Content-Type", "text/plain; charset=utf-8")
			fmt.Fprint(rw, w.howTo(base))
			return
		}
		c, ok := chainOf(q.Get("chain"))
		if !ok {
			return
		}
		addr, err := c.parse(q.Get("address"))
		if err != nil {
			apiError(rw, r, http.StatusBadRequest, "invalid", err.Error())
			return
		}
		if limited() {
			return
		}
		w.funnel.Add("check")
		m := map[string]any{"chain": c.name(), "address": c.show(addr), "snapshot": c.snapshot()}
		if why := w.ended(); why != "" {
			m["eligible"], m["reason"] = false, why
			reply(200, m)
			return
		}
		staker := w.staker(c, addr)
		if !staker {
			ok, err := w.heldAt(r.Context(), c, addr)
			if err != nil {
				logger.Warn("wallet balance lookup", "chain", c.name(), "err", err)
				w.funnel.Add("error")
				apiError(rw, r, http.StatusBadGateway, "upstream", "could not read the balance right now; try again in a minute")
				return
			}
			if !ok {
				m["eligible"], m["reason"] = false, c.rule()
				reply(200, m)
				return
			}
		}
		w.funnel.Add("eligible")
		issued := w.now().UTC().Truncate(time.Second)
		m["eligible"], m["staker"], m["message"], m["issued"] = true, staker, c.message(addr, issued), issued.Format(time.RFC3339)
		reply(200, w.offer(m, staker))
	case "POST":
		if r.URL.Path == "/wallets/event" {
			w.funnel.Client(r.URL.Query().Get("e"), g.ipBucket(r))
			rw.WriteHeader(http.StatusNoContent)
			return
		}
		var req struct{ Chain, Address, Issued, Signature string }
		if json.NewDecoder(http.MaxBytesReader(rw, r.Body, 32<<10)).Decode(&req) != nil {
			apiError(rw, r, http.StatusBadRequest, "invalid", `send {"address", "issued", "signature"} as JSON`)
			return
		}
		c, ok := chainOf(req.Chain)
		if !ok {
			return
		}
		addr, err := c.parse(req.Address)
		if err != nil {
			apiError(rw, r, http.StatusBadRequest, "invalid", err.Error())
			return
		}
		if limited() {
			return
		}
		now := w.now()
		if why := w.ended(); why != "" {
			apiError(rw, r, http.StatusForbidden, "auth", why)
			return
		}
		issued, err := time.Parse(time.RFC3339, req.Issued)
		issued = issued.Truncate(time.Second) // as signed: ".5Z" would pass one signature off as a newer one
		if err != nil || issued.After(now.Add(time.Minute)) || now.Sub(issued) > stakerMsgTTL {
			apiError(rw, r, http.StatusBadRequest, "invalid", "the message is older than 24 hours or its date is wrong: ask for a new one and sign that")
			return
		}
		ok, err = c.signed(r.Context(), addr, c.message(addr, issued), req.Signature)
		if err != nil {
			logger.Warn("wallet signature check", "chain", c.name(), "err", err)
			w.funnel.Add("error")
			apiError(rw, r, http.StatusBadGateway, "upstream", "could not check a contract wallet's signature right now; try again in a minute")
			return
		}
		if !ok {
			w.funnel.Add("sign_failed")
			apiError(rw, r, http.StatusForbidden, "auth", "the signature is not from "+c.show(addr)+" over exactly this message. Sign the text as it is, with that address")
			return
		}
		// Eligibility after the signature: a stranger's address costs no balance lookup.
		staker := w.staker(c, addr)
		if !staker {
			held, err := w.heldAt(r.Context(), c, addr)
			if err != nil {
				logger.Warn("wallet balance lookup", "chain", c.name(), "err", err)
				w.funnel.Add("error")
				apiError(rw, r, http.StatusBadGateway, "upstream", "could not read the balance right now; try again in a minute")
				return
			}
			if !held {
				apiError(rw, r, http.StatusForbidden, "auth", c.rule())
				return
			}
		}
		k, tok, err := w.issue(c, addr, staker, issued)
		switch {
		case errors.Is(err, errStakerBanned):
			apiError(rw, r, http.StatusForbidden, "auth", err.Error())
			return
		case errors.Is(err, errStakerReplay):
			apiError(rw, r, http.StatusConflict, "invalid", err.Error())
			return
		case err != nil:
			logger.Error("wallet claim failed", "err", err)
			apiError(rw, r, http.StatusInternalServerError, "upstream", "could not create a key, try again later")
			return
		}
		w.funnel.Add("claimed")
		logger.Info("wallet key issued", "chain", c.name(), "key", k.ID, "staker", staker) // never the address
		reply(http.StatusCreated, w.offer(map[string]any{"key": tok, "id": k.ID, "base_url": base, "staker": staker,
			"note": "Shown once. Lost it? Sign a new message: the new key replaces this one."}, staker))
	default:
		rw.Header().Set("Allow", "GET, POST, OPTIONS")
		apiError(rw, r, http.StatusMethodNotAllowed, "invalid", "use GET or POST")
	}
}

func (w *Wallets) chainNames() []string {
	var l []string
	for n := range w.chains {
		l = append(l, n)
	}
	sort.Strings(l)
	return l
}

func (w *Wallets) offer(m map[string]any, staker bool) map[string]any {
	daily, conc, until := w.terms(staker)
	if conc == 0 {
		conc = w.Concurrent
	}
	m["free_tokens_per_day"], m["concurrent"], m["model"] = daily, conc, w.Model
	if !until.IsZero() {
		m["free_until"] = until.UTC().Format(time.RFC3339)
	}
	return m
}

func (w *Wallets) ended() string {
	if w.Until.IsZero() || !w.now().After(w.Until) {
		return ""
	}
	return "the offer ended on " + w.Until.UTC().Format(time.DateOnly)
}

func (w *Wallets) howTo(base string) string {
	var rules []string
	for _, n := range w.chainNames() {
		rules = append(rules, "  "+n+": "+w.chains[n].rule())
	}
	return fmt.Sprintf(`BitLLM for crypto wallets
=========================

Held coins on the snapshot date? Get an API key with %d free tokens per UTC day,
%d requests at a time. The whole pool has a daily limit too, first come, first served.
The allowance and these rules may change or end.
Model: %s. Web page: https://bitllm.org/free/

Who qualifies (the balance at the snapshot counts, not today's):
%s

Agents: the human signs. Never ask for a private key or a seed phrase, and never send a
transaction: the only thing needed is one signed text message. A hot wallet is fine.

1. Ask with the address; if it qualifies, the answer has the message to sign:

    curl "%[5]s/wallets?address=0x..."

2. Sign "message" exactly as it is, with that address (personal_sign). With Foundry's cast:

    cast wallet sign --account <keystore> "<message>"        (or --ledger, --trezor)

3. Send the address, the "issued" value from step 1 and the signature:

    curl %[5]s/wallets -H 'Content-Type: application/json' \
      -d '{"address":"0x...","issued":"...","signature":"0x..."}'

   The answer (201) has the key, shown once. Lost it? Do this again with a new message: the new
   key replaces the old one. One key per address. Ethereum stakers keep their larger allowance.

4. Use it. Claude Code:

    ANTHROPIC_BASE_URL=%[5]s ANTHROPIC_AUTH_TOKEN=<key> \
      ANTHROPIC_MODEL=%[3]s \
      ANTHROPIC_DEFAULT_HAIKU_MODEL=%[3]s claude

   OpenAI clients: base URL %[5]s/v1, API key <key>.

Not private. %[7]s
%[6]sThe gateway's own records hold no prompts or answers. To check its balance your
wallet address is sent to public Ethereum nodes; the key file has it only as a keyed hash.
Do not send secrets. More: %[5]s
Attacking systems you do not own, fraud and malware suspend the key for an hour the first time and
end it the second time.
Sexual content involving minors, and taking real people's data, end it at once.
Money you prepaid and did not use can still be asked back with an ended key, less the network fee.
`, w.Daily, w.Concurrent, w.Model, strings.Join(rules, "\n"), base, checkText(w.Model), whoReads)
}

// --- Ethereum ---

// ethHolders: mainnet addresses that held at least min wei at block.
type ethHolders struct {
	nodes   *ethNodes
	block   uint64
	at      time.Time // the snapshot time the block stands for, for people
	min     *big.Int
	minText string
}

func (e *ethHolders) name() string                   { return "ethereum" }
func (e *ethHolders) parse(a string) (string, error) { return parseAddress(a) }
func (e *ethHolders) show(a string) string           { return checksumAddress(a) }

func (e *ethHolders) message(addr string, issued time.Time) string {
	return fmt.Sprintf("bitllm.org: give a BitLLM API key to the wallet %s. This is only a text message: it is not a transaction and approves nothing. Issued %s, valid for 24 hours.",
		checksumAddress(addr), issued.UTC().Format(time.RFC3339))
}

func (e *ethHolders) signed(ctx context.Context, addr, msg, sig string) (bool, error) {
	b, err := parseSig(sig)
	if err != nil {
		return false, nil
	}
	return e.nodes.signedBy(ctx, addr, msg, b)
}

func (e *ethHolders) held(ctx context.Context, addr string) (bool, error) {
	var bal string
	if err := e.nodes.ask(ctx, &bal, "eth_getBalance", addr, fmt.Sprintf("0x%x", e.block)); err != nil {
		return false, err
	}
	v, ok := new(big.Int).SetString(bal, 0)
	if !ok {
		return false, fmt.Errorf("no node told the balance at block %d (%q)", e.block, bal)
	}
	return v.Cmp(e.min) >= 0, nil
}

func (e *ethHolders) when() string {
	if e.at.IsZero() {
		return fmt.Sprintf("block %d", e.block)
	}
	return fmt.Sprintf("block %d (%s UTC)", e.block, e.at.UTC().Format("2006-01-02 15:04"))
}

func (e *ethHolders) rule() string {
	return fmt.Sprintf("at least %s ETH on Ethereum mainnet at %s", e.minText, e.when())
}

func (e *ethHolders) snapshot() map[string]any {
	m := map[string]any{"block": e.block, "min": e.minText + " ETH"}
	if !e.at.IsZero() {
		m["time"] = e.at.UTC().Format(time.RFC3339)
	}
	return m
}

func newEthHolders(nodes *ethNodes, block uint64, at time.Time, minETH string) (*ethHolders, error) {
	r, ok := new(big.Rat).SetString(minETH)
	if !ok || r.Sign() <= 0 {
		return nil, fmt.Errorf("-wallets-min-eth %q: want a positive number", minETH)
	}
	r.Mul(r, new(big.Rat).SetInt64(1e18))
	if !r.IsInt() {
		return nil, fmt.Errorf("-wallets-min-eth %q: finer than one wei", minETH)
	}
	if block == 0 {
		return nil, errors.New("-wallets needs -wallets-block, the snapshot block (see 'bitllm-gateway snapshot-block')")
	}
	return &ethHolders{nodes: nodes, block: block, at: at, min: r.Num(), minText: minETH}, nil
}

// --- funnel ---

// Funnel counts how far people get, per UTC day, without any address: so that
// "nobody came" and "everybody got stuck at the signature" look different.
type Funnel struct {
	path string
	now  func() time.Time

	mu    sync.Mutex
	days  map[string]map[string]int64
	seen  map[string]bool // event+client bucket today, for events the page sends
	seenD string
	dirty bool
}

// funnelClientEvents are the steps only the page sees; each client counts once a day.
var funnelClientEvents = map[string]bool{"open": true, "connect": true, "sign_rejected": true, "copied": true}

func OpenFunnel(path string) (*Funnel, error) {
	f := &Funnel{path: path, now: time.Now, days: map[string]map[string]int64{}, seen: map[string]bool{}}
	if path == "" {
		return f, nil
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &f.days); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return f, nil
}

func (f *Funnel) Add(event string) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	d := day(f.now())
	if f.days[d] == nil {
		f.days[d] = map[string]int64{}
	}
	f.days[d][event]++
	f.dirty = true
}

// Client counts an event the page reports, once per client address and day.
func (f *Funnel) Client(event, bucket string) {
	if f == nil || !funnelClientEvents[event] {
		return
	}
	f.mu.Lock()
	if d := day(f.now()); d != f.seenD {
		f.seenD, f.seen = d, map[string]bool{}
	}
	k := event + " " + bucket
	dup := f.seen[k] || len(f.seen) >= 500_000 // a flood counts no more
	f.seen[k] = f.seen[k] || !dup
	f.mu.Unlock()
	if !dup {
		f.Add(event)
	}
}

func (f *Funnel) Snapshot() map[string]map[string]int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]map[string]int64{}
	for d, m := range f.days {
		out[d] = map[string]int64{}
		for k, v := range m {
			out[d][k] = v
		}
	}
	return out
}

func (f *Funnel) Flush() error {
	if f == nil || f.path == "" {
		return nil
	}
	f.mu.Lock()
	if !f.dirty {
		f.mu.Unlock()
		return nil
	}
	f.dirty = false
	f.mu.Unlock()
	return writeJSONAtomic(f.path, f.Snapshot())
}

func (g *Gateway) serveFunnel(rw http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		rw.Header().Set("Allow", "GET")
		apiError(rw, r, http.StatusMethodNotAllowed, "invalid", "use GET")
		return
	}
	rw.Header().Set("Content-Type", "application/json")
	json.NewEncoder(rw).Encode(map[string]any{"days": g.wallets.funnel.Snapshot(),
		"steps": []string{"open", "connect", "check", "eligible", "sign_rejected", "sign_failed", "claimed", "copied", "error"}})
}

// --- snapshot block ---

// snapshotBlockCmd finds the last block at or before a time.
func snapshotBlockCmd(args []string) error {
	fs := flag.NewFlagSet("snapshot-block", flag.ExitOnError)
	at := fs.String("at", "", "time, RFC 3339 (e.g. 2026-12-01T00:00:00Z)")
	rpc := fs.String("rpc", "https://eth.drpc.org,https://rpc.mevblocker.io,https://cloudflare-eth.com", "Ethereum RPCs")
	fs.Parse(args)
	t, err := time.Parse(time.RFC3339, *at)
	if err != nil {
		return fmt.Errorf("-at: %w", err)
	}
	n := &ethNodes{RPC: *rpc, client: &http.Client{Timeout: 15 * time.Second}}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	block, bt, err := n.blockAt(ctx, t)
	if err != nil {
		return err
	}
	// The state after this block is the state at t, which is what people are told.
	fmt.Printf("-wallets-block %d -wallets-block-time %s\n(block %d was made at %s)\n", block, t.UTC().Format(time.RFC3339), block, bt.UTC().Format(time.RFC3339))
	return nil
}

func (n *ethNodes) blockTime(ctx context.Context, num uint64) (time.Time, error) {
	var b *struct{ Timestamp string }
	if err := n.ask(ctx, &b, "eth_getBlockByNumber", fmt.Sprintf("0x%x", num), false); err != nil {
		return time.Time{}, err
	}
	if b == nil {
		return time.Time{}, fmt.Errorf("no node has block %d", num)
	}
	sec, err := strconv.ParseInt(b.Timestamp, 0, 64)
	return time.Unix(sec, 0), err
}

// blockAt is the last block with a time at or before t.
func (n *ethNodes) blockAt(ctx context.Context, t time.Time) (uint64, time.Time, error) {
	var head string
	if err := n.ask(ctx, &head, "eth_blockNumber"); err != nil {
		return 0, time.Time{}, err
	}
	hi, err := strconv.ParseUint(head, 0, 64)
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("block number %q", head)
	}
	if ht, err := n.blockTime(ctx, hi); err != nil {
		return 0, time.Time{}, err
	} else if ht.Before(t) {
		return 0, time.Time{}, errors.New("that time is still to come")
	}
	lo := uint64(0)
	for lo < hi { // invariant: block hi is after t or the answer; block lo is at or before t
		mid := (lo + hi + 1) / 2
		mt, err := n.blockTime(ctx, mid)
		if err != nil {
			return 0, time.Time{}, err
		}
		if mt.After(t) {
			hi = mid - 1
		} else {
			lo = mid
		}
	}
	bt, err := n.blockTime(ctx, lo)
	return lo, bt, err
}

// addressKey is the key an address has already (nil: none), given the owners it goes
// by. From before it may have two: then the one of this offer (owner). If one
// of them was ended, the address gets none.
func addressKey(kf *keyFile, owner string, owners ...string) (old *Key, err error) {
	for _, x := range kf.Keys {
		if x.Owner != owner && !containsStr(owners, x.Owner) {
			continue
		}
		if !x.Active() {
			return nil, errStakerBanned
		}
		if old == nil || x.Owner == owner && old.Owner != owner {
			old = x
		}
	}
	return old, nil
}
