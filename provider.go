package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Providers join a pool with no person in the loop. A provider's agent
// signs an offer with its BitLLM node's own key (the node id is the public
// key, so nothing needs registering): which model it sells and at what
// price. The gateway checks the signature, that the offer is fresh, and that
// the network shows that node serving that model, and lists it. Trust is
// then earned only by what can be checked: a TEE model is paid at once, a
// model with the pool's standard weights after spot checks and the holdback,
// and any other model after a longer holdback. Abuse reports work the same
// way: signed by the node, acted on automatically.

const (
	offerMaxAge       = 10 * time.Minute
	unverifiedHoldDay = 30 // a model nobody else can score is paid after this long without a failed check
)

// ---- node keys: libp2p Ed25519, without pulling in libp2p ----

const b58 = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

func base58Decode(s string) ([]byte, error) {
	n := new(big.Int)
	for _, c := range s {
		i := strings.IndexRune(b58, c)
		if i < 0 {
			return nil, fmt.Errorf("bad base58")
		}
		n.Mul(n, big.NewInt(58))
		n.Add(n, big.NewInt(int64(i)))
	}
	out := n.Bytes()
	for _, c := range s { // leading '1's are leading zero bytes
		if c != '1' {
			break
		}
		out = append([]byte{0}, out...)
	}
	return out, nil
}

// peerPubKey returns the Ed25519 key a node id ("12D3KooW...") embeds: an
// identity multihash of the protobuf public key {Type: Ed25519, Data: 32 B}.
func peerPubKey(id string) (ed25519.PublicKey, error) {
	b, err := base58Decode(id)
	if err != nil {
		return nil, err
	}
	// 0x00 identity, 0x24 length, 08 01 (Ed25519) 12 20 (32 bytes)
	if len(b) != 38 || b[0] != 0x00 || b[1] != 0x24 || !bytes.Equal(b[2:6], []byte{0x08, 0x01, 0x12, 0x20}) {
		return nil, fmt.Errorf("not an Ed25519 node id")
	}
	return ed25519.PublicKey(b[6:]), nil
}

// loadNodeKey reads a BitLLM identity.key (protobuf private key, Ed25519).
func loadNodeKey(path string) (ed25519.PrivateKey, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(b) != 68 || !bytes.Equal(b[:4], []byte{0x08, 0x01, 0x12, 0x40}) {
		return nil, fmt.Errorf("%s: not an Ed25519 BitLLM identity key", path)
	}
	return ed25519.PrivateKey(b[4:]), nil
}

// nodeID is the "12D3KooW..." id of a public key.
func nodeID(pub ed25519.PublicKey) string {
	b := append([]byte{0x00, 0x24, 0x08, 0x01, 0x12, 0x20}, pub...)
	n := new(big.Int).SetBytes(b)
	var out []byte
	mod := new(big.Int)
	for n.Sign() > 0 {
		n.DivMod(n, big.NewInt(58), mod)
		out = append(out, b58[mod.Int64()])
	}
	for _, c := range b {
		if c != 0 {
			break
		}
		out = append(out, '1')
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return string(out)
}

// ---- offers ----

type Offer struct {
	Node    string `json:"node"`
	Model   string `json:"model"` // the model's name on the network
	Price   Price  `json:"price_usd_per_m"`
	Brand   string `json:"brand,omitempty"`
	Weights string `json:"weights"`          // public Hugging Face repo of the exact weights served, org/name@revision
	PayTo   string `json:"pay_to,omitempty"` // EVM address paid in USDC (and ETH, for work buyers paid in ETH) for all of this node's work; empty = the one given before, else the node's linked account
	// PayToTS is when the node named PayTo, set by the book: an address taken
	// over from an earlier offer is no newer than that offer.
	PayToTS  int64  `json:"pay_to_ts,omitempty"`
	Withdraw bool   `json:"withdraw,omitempty"`
	TS       int64  `json:"ts"`
	Sig      string `json:"sig"` // base64 Ed25519 signature by the node key over Message()
	// Checked: the weights as the gateway resolved them (commit, hash).
	Checked *HFWeights `json:"checked,omitempty"`
}

func (o *Offer) Message() []byte {
	return fmt.Appendf(nil, "bitllm-pool-offer v3\nnode=%s\nmodel=%s\nin=%g\ncached=%g\nout=%g\nbrand=%s\nweights=%s\npay_to=%s\nwithdraw=%t\nts=%d\n",
		o.Node, o.Model, o.Price.In, o.Price.Cached, o.Price.Out, o.Brand, o.Weights, o.PayTo, o.Withdraw, o.TS)
}

// validPayTo: a 0x address of 20 bytes, not the zero address (USDC refuses
// transfers to it, so a payout there could never settle).
func validPayTo(s string) bool {
	if len(s) != 42 || !strings.HasPrefix(s, "0x") {
		return false
	}
	b, err := hex.DecodeString(s[2:])
	return err == nil && !bytes.Equal(b, make([]byte, 20))
}

func verifyNodeSig(node string, msg []byte, sig string) error {
	pub, err := peerPubKey(node)
	if err != nil {
		return err
	}
	s, err := base64.StdEncoding.DecodeString(sig)
	if err != nil || !ed25519.Verify(pub, msg, s) {
		return errors.New("signature does not verify for this node")
	}
	return nil
}

// offerName is the name a provider's offer is listed under in the pool, so
// several providers of one network model can each have their own price.
func offerName(model, node string) string { return model + "@" + node }

type OfferBook struct {
	path string
	mu   sync.Mutex
	m    map[string]*Offer // offerName -> offer
	// Trusted reports whether a node is the pool's own hardware (the
	// spec's trusted_providers); only those may use a "BitLLM" brand.
	Trusted func(node string) bool
	// PoolWeights is the weights hash of each model the operator's spec
	// itself has under a name ("": the spec does not say).
	PoolWeights func(model string) []string
}

// brandKey is a brand as buyers match it: letter case and anything but
// letters and digits ignored, so "BitLLM ring" and "bitllm-Ring" collide.
func brandKey(b string) string {
	var sb strings.Builder
	for _, r := range strings.ToLower(b) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

// validBrand: ASCII only, so that no two brands look the same to a buyer but
// not to brandKey; a brand of signs alone has no key.
func validBrand(b string) bool {
	return b == "" || brandKey(b) != "" && strings.IndexFunc(b, func(r rune) bool { return r < ' ' || r > '~' }) < 0
}

// brandTakenLocked: buyers pin providers by brand (provider.only / order /
// ignore), so a node must not offer under a brand another node already uses,
// or under the pool's own name. TEE models are the exception: a tee/ request
// goes only to an attested server whoever named it, and one TEE provider
// runs several nodes.
func (ob *OfferBook) brandTakenLocked(o *Offer) error {
	k := brandKey(o.Brand)
	if k == "" {
		return nil
	}
	if strings.Contains(k, "bitllm") && (ob.Trusted == nil || !ob.Trusted(o.Node)) {
		return fmt.Errorf("the brand %q is reserved for the pool's own hardware", o.Brand)
	}
	for _, x := range ob.m {
		if x.Node == o.Node || x.Withdraw || brandKey(x.Brand) != k {
			continue
		}
		if teeModel(o.Model) && teeModel(x.Model) {
			continue
		}
		return fmt.Errorf("the brand %q is already used by another node; pick your own", o.Brand)
	}
	return nil
}

// weightsDifferLocked: a model name stands for one set of weights, so a buyer
// gets the same model whoever answers. The first active offer of a name, or the
// operator's spec, sets which.
func (ob *OfferBook) weightsDifferLocked(o *Offer) error {
	var have []string
	if ob.PoolWeights != nil {
		have = ob.PoolWeights(o.Model)
	}
	for _, x := range ob.m {
		if x.Model == o.Model && x.Node != o.Node && !x.Withdraw {
			have = append(have, x.hash())
		}
	}
	for _, h := range have {
		if h == "" || h != o.hash() {
			return fmt.Errorf("%s is already offered here with other weights (sha256 %.12s, yours %.12s); serve yours under a name of its own, such as <your org>/<model>, and offer that", o.Model, cmp.Or(h, "unknown"), o.hash())
		}
	}
	return nil
}

// hash is the hash of the weights the offer names, "" when it was not resolved.
func (o *Offer) hash() string {
	if o.Checked == nil {
		return ""
	}
	return o.Checked.Hash
}

func OpenOfferBook(path string) (*OfferBook, error) {
	ob := &OfferBook{path: path, m: map[string]*Offer{}}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return ob, nil
	}
	if err != nil {
		return nil, err
	}
	var list []*Offer
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for _, o := range list {
		ob.m[offerName(o.Model, o.Node)] = o
	}
	return ob, nil
}

// List is the offers buyers can use now.
func (ob *OfferBook) List() []*Offer {
	out := []*Offer{}
	for _, o := range ob.All() {
		if !o.Withdraw {
			out = append(out, o)
		}
	}
	return out
}

// PayTo maps a node to the address it named last.
func (ob *OfferBook) PayTo() map[string]string {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	to := map[string]string{}
	for _, o := range ob.m {
		if a, _ := ob.payToLocked(o.Node); a != "" {
			to[o.Node] = a
		}
	}
	return to
}

// payToLocked is the address node named last, and when.
func (ob *OfferBook) payToLocked(node string) (addr string, at int64) {
	for _, o := range ob.m {
		if o.Node != node || o.PayTo == "" {
			continue
		}
		ts := o.PayToTS
		if ts == 0 { // stored before this was kept
			ts = o.TS
		}
		if ts > at || ts == at && o.PayTo > addr {
			addr, at = o.PayTo, ts
		}
	}
	return addr, at
}

// All also has withdrawn offers: work done before the withdrawal is still
// owed, and payouts need the offer's terms to pay it.
func (ob *OfferBook) All() []*Offer {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	out := make([]*Offer, 0, len(ob.m))
	for _, o := range ob.m {
		c := *o
		out = append(out, &c)
	}
	sort.Slice(out, func(i, j int) bool {
		return offerName(out[i].Model, out[i].Node) < offerName(out[j].Model, out[j].Node)
	})
	return out
}

// Accept checks and stores an offer. serves says whether the network shows
// node serving model.
func (ob *OfferBook) Accept(o *Offer, now time.Time, serves func(model, node string) bool, weights func(string) (HFWeights, error)) error {
	if err := verifyNodeSig(o.Node, o.Message(), o.Sig); err != nil {
		return err
	}
	if d := now.Sub(time.Unix(o.TS, 0)); d > offerMaxAge || d < -time.Minute {
		return fmt.Errorf("offer timestamp is not within the last %s; sign it again now", offerMaxAge)
	}
	if o.Model == "" || len(o.Model) > 200 || len(o.Brand) > 60 || strings.ContainsAny(o.Model+o.Brand, "\n\x00@") {
		return errors.New("bad model or brand name")
	}
	if !o.Withdraw && !validBrand(o.Brand) {
		return errors.New("a brand is written in ASCII, with at least one letter or digit")
	}
	if o.PayTo != "" && !validPayTo(o.PayTo) {
		return errors.New("pay_to must be a 0x... EVM address that can receive USDC and ETH on Ethereum mainnet")
	}
	if !o.Withdraw {
		if o.Price.In < 0 || o.Price.Cached < 0 || o.Price.Out <= 0 || o.Price.In > 1000 || o.Price.Out > 1000 {
			return errors.New("price must be USD per million tokens, output above 0 and at most 1000")
		}
		if o.Price.Cached > o.Price.In {
			return errors.New("the cached input price may not be above the input price")
		}
		if !serves(o.Model, o.Node) {
			return fmt.Errorf("the network does not show node %s serving %s; start serving it (and --announce your address), then offer again", o.Node, o.Model)
		}
		// Open weights only: the exact weights must be a public Hugging
		// Face repo, so anyone can fetch them and check the answers.
		if o.Weights == "" {
			return errors.New("name the public Hugging Face repo of the exact weights you serve (-weights org/name@revision); weights nobody can fetch are not listed")
		}
		w, err := weights(o.Weights)
		if err != nil {
			return fmt.Errorf("weights %s: %w", o.Weights, err)
		}
		o.Checked = &w
	}
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if !o.Withdraw {
		if err := ob.brandTakenLocked(o); err != nil {
			return err
		}
		if err := ob.weightsDifferLocked(o); err != nil {
			return err
		}
	}
	name := offerName(o.Model, o.Node)
	old := ob.m[name]
	if old != nil && old.TS >= o.TS {
		return errors.New("a newer offer from this node for this model is already in place")
	}
	if o.Withdraw && old == nil && o.PayTo != "" {
		return errors.New("this node has no offer for this model, so nothing was changed; to change pay_to, name a model it has offered")
	}
	o.PayToTS = o.TS
	if o.PayTo == "" { // the address this node named last, for whatever model
		o.PayTo, o.PayToTS = ob.payToLocked(o.Node)
	}
	switch {
	case !o.Withdraw:
		ob.m[name] = o
	case old != nil: // keep its terms: earlier work is still owed
		gone := *old
		gone.Withdraw, gone.TS, gone.PayTo, gone.PayToTS = true, o.TS, o.PayTo, o.PayToTS
		ob.m[name] = &gone
	}
	list := make([]*Offer, 0, len(ob.m))
	for _, x := range ob.m {
		list = append(list, x)
	}
	return writeJSONAtomic(ob.path, list)
}

// withOffers is the pool spec as the gateway serves it: the operator's
// spec plus every accepted offer, listed as its own model (passed through
// at the provider's price, never free) and added to a route under the
// network model's name, so a buyer asking for that model gets the best
// provider. A route has one set of weights: an offer with others than the
// operator's stays out of it, and when offers differ among themselves the route
// is empty, so the buyer gets an error and not a guess. How an offer is trusted
// follows from what can be checked.
func withOffers(base *PoolSpec, offers []*Offer) *PoolSpec {
	if base == nil {
		base = &PoolSpec{}
	}
	sp := *base
	sp.Models = map[string]*ModelSpec{}
	for k, v := range base.Models {
		sp.Models[k] = v
	}
	sp.Routes = map[string][]string{}
	for k, v := range base.Routes {
		sp.Routes[k] = append([]string(nil), v...)
	}
	differ := map[string]bool{} // names whose offers do not all have the same weights
	first := map[string]string{}
	for _, o := range offers {
		if h, ok := first[o.Model]; ok && (h == "" || h != o.hash()) {
			differ[o.Model] = true
		} else {
			first[o.Model] = o.hash()
		}
	}
	for _, o := range offers {
		name := offerName(o.Model, o.Node)
		ms := &ModelSpec{NetModel: o.Model, Peer: o.Node, Sell: o.Price, PassThrough: true, Brand: o.Brand}
		if o.Checked != nil {
			ms.HF, ms.WeightsSHA256 = o.Checked.String(), o.Checked.Hash
		}
		std := base.Models[o.Model]
		sameWeights := std != nil && !std.PassThrough && o.hash() != "" && o.hash() == std.WeightsSHA256
		switch {
		case teeModel(o.Model):
			ms.Verify = "tee"
		case sameWeights:
			// the pool's standard weights: spot-checked, the pool's holdback
			ms.Verify, ms.Fast = "spot_check", std.Fast
		default:
			ms.Verify = "time" // nobody else can score these weights
			hd := unverifiedHoldDay
			ms.HoldbackDays = &hd
		}
		sp.Models[name] = ms
		own := base.under(o.Model)
		if sp.Routes[o.Model] == nil {
			sp.Routes[o.Model] = append([]string{}, own...)
		}
		joins := len(own) > 0 || !differ[o.Model]
		for _, n := range own {
			joins = joins && o.hash() != "" && o.hash() == base.Models[n].WeightsSHA256
		}
		if joins {
			sp.Routes[o.Model] = append(sp.Routes[o.Model], name)
		}
	}
	return &sp
}

// under is what the spec has under a buyer-facing name: the models of its route,
// or the model itself.
func (s *PoolSpec) under(model string) []string {
	if r := s.Routes[model]; r != nil {
		return r
	}
	if s.Models[model] != nil {
		return []string{model}
	}
	return nil
}

// ---- HTTP: /providers ----

func (g *Gateway) serveProviders(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == "GET" && r.URL.Path == "/providers":
		json.NewEncoder(w).Encode(map[string]any{"offers": g.offers.List(), "pool_node": g.cfg.PoolNode,
			"how": "POST /providers/offer with an offer signed by your node key; see `bitllm-gateway provider -h`"})
	case r.Method == "POST" && r.URL.Path == "/providers/offer":
		var o Offer
		if json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&o) != nil {
			apiError(w, r, http.StatusBadRequest, "invalid", "send a signed offer (see GET /providers)")
			return
		}
		if err := g.offers.Accept(&o, time.Now(), g.serves, func(spec string) (HFWeights, error) {
			ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
			defer cancel()
			return g.hf.Check(ctx, spec)
		}); err != nil {
			apiError(w, r, http.StatusBadRequest, "invalid", err.Error())
			return
		}
		g.refreshSpec()
		logger.Info("provider offer", "node", o.Node, "model", o.Model, "withdraw", o.Withdraw, "in", o.Price.In, "out", o.Price.Out)
		res := map[string]any{"ok": true, "listed_as": offerName(o.Model, o.Node), "withdrawn": o.Withdraw}
		if to := g.offers.PayTo()[o.Node]; to != "" {
			res["pay_to"] = to
		} else {
			res["pay_to_missing"] = "no pay_to address: earnings are kept until you sign an offer with one (-pay-to 0x...) or link the node to an account"
		}
		json.NewEncoder(w).Encode(res)
	case r.Method == "POST" && r.URL.Path == "/providers/report":
		var rp AbuseReport
		if json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&rp) != nil {
			apiError(w, r, http.StatusBadRequest, "invalid", "send a signed report")
			return
		}
		// Anyone can mint a node key per report, so bound the work before
		// verifying the signature or reading work.jsonl.
		now := time.Now()
		if !g.reportIPLimit.allow("ip:"+g.ipBucket(r), now) {
			apiError(w, r, http.StatusTooManyRequests, "quota", "too many abuse reports from your address today (max 20); try again after 00:00 UTC")
			return
		}
		if !g.reportDayLimit.allow("all", now) {
			apiError(w, r, http.StatusTooManyRequests, "quota", "too many abuse reports for the pool today (max 500); try again after 00:00 UTC")
			return
		}
		res, err := g.handleReport(&rp, now)
		if err != nil {
			apiError(w, r, http.StatusBadRequest, "invalid", err.Error())
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"result": res})
	default:
		apiError(w, r, http.StatusNotFound, "not_found", "GET /providers, POST /providers/offer, POST /providers/report")
	}
}

// serves asks the pool's node whether the network shows node serving model.
func (g *Gateway) serves(model, node string) bool {
	m, err := g.serving(context.Background())
	return err == nil && m[offerName(model, node)]
}

// refreshSpec rebuilds the served spec from the operator's spec and offers.
func (g *Gateway) refreshSpec() {
	if g.offers == nil {
		return
	}
	g.specMu.Lock()
	defer g.specMu.Unlock()
	if g.baseSpec == nil {
		return
	}
	g.specPtr.Store(withOffers(g.baseSpec, g.offers.List()))
}

// ---- abuse reports from providers ----

type AbuseReport struct {
	Node     string `json:"node"`
	At       int64  `json:"at"`       // unix time of the request (its start, from the provider's log)
	Category string `json:"category"` // e.g. fraud_malware, minor_sexual, data_theft
	Reason   string `json:"reason"`
	TS       int64  `json:"ts"`
	Sig      string `json:"sig"`
}

func (a *AbuseReport) Message() []byte {
	return fmt.Appendf(nil, "bitllm-pool-report v1\nnode=%s\nat=%d\ncategory=%s\nreason=%s\nts=%d\n", a.Node, a.At, a.Category, a.Reason, a.TS)
}

// handleReport acts on the key that sent the reported request: the one key whose
// request this provider served around that time. A report from the pool's own
// hardware suspends the key, by the guard bridge's rules. Anybody can run a
// provider, and a report carries no evidence, so one from any other node only
// keeps the key away from that node. Several candidates: nothing happens, rather
// than act on the wrong buyer.
func (g *Gateway) handleReport(a *AbuseReport, now time.Time) (string, error) {
	if err := verifyNodeSig(a.Node, a.Message(), a.Sig); err != nil {
		return "", err
	}
	if d := now.Sub(time.Unix(a.TS, 0)); d > offerMaxAge || d < -time.Minute {
		return "", errors.New("report timestamp is not recent; sign it again now")
	}
	at := time.Unix(a.At, 0)
	if now.Sub(at) > 7*24*time.Hour || at.After(now.Add(time.Minute)) {
		return "", errors.New("the reported request must be from the last 7 days")
	}
	if len(a.Reason) > 500 || len(a.Category) > 40 {
		return "", errors.New("category or reason too long")
	}
	if !g.reportLimit.allow(a.Node, now) {
		return "", errors.New("too many reports from this node today")
	}
	ws, err := ReadWork(g.workPath, at.Add(-2*time.Minute), at.Add(2*time.Minute))
	if err != nil {
		return "", err
	}
	keys := map[string]bool{}
	for _, w := range ws {
		if w.Provider == a.Node && w.Key != "" {
			keys[w.Key] = true
		}
	}
	switch len(keys) {
	case 0:
		return "no request of this pool reached your node around that time", nil
	case 1:
	default:
		logger.Warn("provider report matches several keys: not acting", "node", a.Node, "at", at)
		return "several of this pool's keys used your node around that time, so nothing was done", nil
	}
	var key string
	for k := range keys {
		key = k
	}
	if !g.trustedNode(a.Node) {
		if err := RefuseKey(g.keysPath, key, a.Node); err != nil {
			return "", err
		}
		logger.Warn("provider report: key kept from the node", "node", a.Node, "key", key, "category", a.Category)
		return "requests of the key that sent it no longer go to your node", nil
	}
	red := redLines[a.Category]
	reason := strings.TrimSpace("reported by provider: " + a.Category + ": " + a.Reason)
	strikes, err := SuspendKey(g.keysPath, key, time.Hour, reason, red)
	if err != nil {
		return "", err
	}
	if !red && strikes >= 2 {
		SuspendKey(g.keysPath, key, 0, reason, true)
		red = true
	}
	act := "suspended for 1 hour"
	if red {
		act = "revoked"
	}
	logger.Warn("provider report: key "+act, "node", a.Node, "key", key, "category", a.Category)
	return "the key that sent it was " + act, nil
}

type dayLimit struct {
	mu  sync.Mutex
	day string
	n   map[string]int
	max int
}

func (d *dayLimit) allow(id string, now time.Time) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if day := now.UTC().Format(time.DateOnly); day != d.day {
		d.day, d.n = day, map[string]int{}
	}
	n, seen := d.n[id]
	if !seen && len(d.n) >= 10000 { // keep the day's map bounded: refuse new ids only
		return false
	}
	if n >= d.max {
		return false
	}
	d.n[id] = n + 1
	return true
}

// ---- CLI for a provider's agent ----

func providerCmd(args []string) error {
	fs := flag.NewFlagSet("provider", flag.ExitOnError)
	identity := fs.String("identity", filepath.Join(os.Getenv("HOME"), ".bitllm", "identity.key"), "your BitLLM node's identity.key")
	gateway := fs.String("gateway", "https://api.bitllm.org", "the pool's gateway")
	model := fs.String("model", "", "offer: the model's name on the network (as your node announces it)")
	in := fs.Float64("in", 0, "offer: USD per million input tokens")
	cached := fs.Float64("cached", 0, "offer: USD per million cached input tokens")
	out := fs.Float64("out", 0, "offer: USD per million output tokens")
	brand := fs.String("brand", "", "offer: name shown to buyers")
	weights := fs.String("weights", "", "offer: the public Hugging Face repo of the exact weights you serve, org/name@revision")
	payTo := fs.String("pay-to", "", "offer: your 0x address, paid weekly in USDC and ETH on Ethereum mainnet for all of this node's work (default: the one you gave before, else the account the node is linked to)")
	withdraw := fs.Bool("withdraw", false, "offer: take the model off this pool")
	report := fs.Bool("report", false, "report abuse instead of making an offer")
	at := fs.String("at", "", "report: when the request started (RFC 3339)")
	category := fs.String("category", "", "report: fraud_malware, attack_real_target, credential_abuse, minor_sexual, data_theft, other")
	reason := fs.String("reason", "", "report: one line on what happened")
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, `bitllm-gateway provider: join a pool or report abuse, signed with your node key.

  offer:   bitllm-gateway provider -model lyber/deepseek-v4.1-flash-1214-abliterated -in 0.3 -cached 0.02 -out 1.2 -brand lyber \
             -pay-to 0x<your address> \
             -weights <org>/<repo>@<commit>   (the public Hugging Face repo of exactly what you serve)
  remove:  bitllm-gateway provider -model ... -withdraw
  report:  bitllm-gateway provider -report -at 2026-12-18T10:04:00Z -category fraud_malware -reason "phishing kit"

Payouts go to -pay-to (USDC, and ETH for what buyers paid in ETH, on Ethereum mainnet), or without it to the account your node is linked to. The pool checks that the
network shows your node serving the model. Flags:
`)
		fs.PrintDefaults()
	}
	fs.Parse(args)
	key, err := loadNodeKey(*identity)
	if err != nil {
		return err
	}
	node := nodeID(key.Public().(ed25519.PublicKey))
	var path string
	var body any
	now := time.Now().Unix()
	if *report {
		t, err := time.Parse(time.RFC3339, *at)
		if err != nil {
			return fmt.Errorf("-at: %w", err)
		}
		a := &AbuseReport{Node: node, At: t.Unix(), Category: *category, Reason: *reason, TS: now}
		a.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(key, a.Message()))
		path, body = "/providers/report", a
	} else {
		if *model == "" {
			fs.Usage()
			return errors.New("-model is required")
		}
		o := &Offer{Node: node, Model: *model, Price: Price{In: *in, Cached: *cached, Out: *out}, Brand: *brand, Weights: *weights, PayTo: *payTo, Withdraw: *withdraw, TS: now}
		o.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(key, o.Message()))
		path, body = "/providers/offer", o
	}
	b, _ := json.Marshal(body)
	resp, err := http.Post(strings.TrimSuffix(*gateway, "/")+path, "application/json", bytes.NewReader(b))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	res, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	fmt.Printf("%s (node %s)\n%s", resp.Status, node, res)
	if resp.StatusCode != 200 {
		return errors.New("refused")
	}
	return nil
}
