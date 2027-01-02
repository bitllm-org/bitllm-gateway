package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Billing takes stablecoin payments to one address and turns them into a
// prepaid USD balance per key. No company, no card, no custody beyond the
// pool's own wallet: the buyer asks for an invoice, gets an exact amount with
// a unique tail (e.g. 10.003417 USDC), sends it from any wallet or exchange,
// and the watcher credits the key when a Transfer of exactly that amount to
// the pool address is final enough. Balances are in micro-USD; USDC has 6
// decimals, so one token unit is one micro-USD.
type Billing struct {
	path    string
	address string // lowercase 0x hex
	chains  map[string]ChainCfg
	// PriceIn / PriceCached / PriceOut: what paid usage costs, USD per
	// million tokens. Cached is input served from the prefix cache.
	PriceIn, PriceCached, PriceOut float64
	// TopupFee: the pool's income, a share of each top-up kept as a fee
	// (0.05 = 5%), as OpenRouter does; token prices pass through unmarked.
	TopupFee float64
	// GasPriceFn replaces reading the gas price from the chain (tests).
	GasPriceFn func(ChainCfg) (float64, error)
	// MaxBalance: a key's balance plus its unpaid invoices plus its refunds
	// not sent yet may not pass this (micro-USD), so what anyone can lose if the pool disappears is
	// bounded. 0 = no cap.
	MaxBalance int64
	// KeysPath: keys.json, to hold refunds of keys that leaked ("" = hold none).
	KeysPath string
	client   *http.Client
	now      func() time.Time

	mu     sync.Mutex
	st     billingState
	holds  map[string]int64    // micro-USD held by paid requests in flight, per key
	dirty  bool                // balances changed by Charge, saved by Flush
	window map[string]uint64   // blocks per eth_getLogs call, halved on errors
	redo   map[string]*scanGap // blocks whose second look failed

	gasMu    sync.Mutex // never held with mu
	gasCache map[string]gasQuote

	priceMu    sync.Mutex // taken inside mu, never the other way
	ethPrice   float64
	ethPriceAt time.Time
}

type ChainCfg struct {
	Name          string
	RPC           string
	Token         string // ERC-20 contract, lowercase
	Symbol        string
	Confirmations uint64
	// Overlap: blocks below the cursor scanned again on every round. A
	// load-balanced RPC can answer from a node that lags and return no logs
	// without an error; the next rounds catch what it missed. Seen keeps
	// a log from counting twice.
	Overlap uint64
	// VerifyRPC: a second RPC, run by someone else, that must show the same
	// transfer (successful, same block and log) before it is credited, so
	// one lying or broken endpoint cannot mint balance. Empty = no check.
	VerifyRPC string
	// EthUSDFeed: Chainlink's ETH/USD feed. Set on the one chain that takes
	// plain ETH as a second currency (eth.go); empty = USDC only.
	EthUSDFeed string
}

// Known chains. The pool uses Ethereum mainnet only unless -chains says
// otherwise: it depends on no single sequencer, and money comes in and goes
// out on the same chain.
var defaultChains = []ChainCfg{
	{Name: "ethereum", RPC: "https://ethereum-rpc.publicnode.com", Token: "0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48", Symbol: "USDC", Confirmations: 12, Overlap: 75, VerifyRPC: "https://eth.drpc.org", EthUSDFeed: "0x5f4ec3df9cbd43714fe2740f5e3616155c5b8419"},
	{Name: "arbitrum", RPC: "https://arb1.arbitrum.io/rpc", Token: "0xaf88d065e77c8cc2239327c5edb3a432268e5831", Symbol: "USDC", Confirmations: 40, Overlap: 2400, VerifyRPC: "https://arbitrum.drpc.org"},
	{Name: "base", RPC: "https://base-rpc.publicnode.com", Token: "0x833589fcd6edb6e08f4c7c32d4f71b54bda02913", Symbol: "USDC", Confirmations: 20, Overlap: 300, VerifyRPC: "https://mainnet.base.org"},
}

type Invoice struct {
	ID    string `json:"id"`
	Key   string `json:"key"`
	Chain string `json:"chain"`
	Units int64  `json:"units"` // token units = micro-USD; gwei for ETH
	// Currency: "" = the chain's token (USDC), "ETH" = plain ether.
	Currency string    `json:"currency,omitempty"`
	Created  time.Time `json:"created"`
	Expires  time.Time `json:"expires"`
	PaidTx   string    `json:"paid_tx,omitempty"`
	Fee      int64     `json:"fee,omitempty"`      // micro-USD kept by the pool when paid
	FeeRate  float64   `json:"fee_rate,omitempty"` // the fee when the invoice was made, which is what applies
	PaidAt   time.Time `json:"paid_at,omitzero"`
}

type Unmatched struct {
	Chain    string    `json:"chain"`
	Currency string    `json:"currency,omitempty"`
	Tx       string    `json:"tx"`
	From     string    `json:"from"`
	Units    int64     `json:"units"`
	At       time.Time `json:"at"`
}

type billingState struct {
	Invoices  []*Invoice        `json:"invoices"`
	Balances  map[string]int64  `json:"balances"`   // key id -> micro-USD
	ETH       map[string]int64  `json:"eth_gwei"`   // key id -> gwei of ETH
	Cursor    map[string]uint64 `json:"cursor"`     // chain -> last block scanned
	Seen      map[string]bool   `json:"seen"`       // chain:tx:logIndex
	SeenBlock map[string]uint64 `json:"seen_block"` // same ids -> block, to prune Seen below the rescan overlap
	Unmatched []Unmatched       `json:"unmatched"`
	// Refunds: unused balance a key asked back, to an address it named.
	// Paid by a person from the pool wallet, then marked with the tx.
	Refunds []*Refund `json:"refunds,omitempty"`
	// AssignedFees: the pool's fee on payments assigned by hand (paid
	// invoices carry theirs in Invoice.Fee).
	AssignedFees    int64 `json:"assigned_fees,omitempty"`
	AssignedFeesETH int64 `json:"assigned_fees_eth_gwei,omitempty"`
	// Kept: unmatched transfers a person declared the pool's own (the
	// owner topping up gas), so payouts may spend them.
	Kept []Unmatched `json:"kept,omitempty"`
	// Pending: transfers the second RPC has not confirmed yet, retried every
	// round (they may fall out of the rescan overlap meanwhile).
	Pending []pendingLog `json:"pending"`
}

type Refund struct {
	ID       string    `json:"id"`
	Currency string    `json:"currency,omitempty"` // "" = USDC (micro), "ETH" (gwei)
	Key      string    `json:"key"`
	Chain    string    `json:"chain"`
	Address  string    `json:"address"`
	Units    int64     `json:"units"` // what is sent, after Fee
	Asked    time.Time `json:"asked"`
	PaidTx   string    `json:"paid_tx,omitempty"`
	// Fee: the transfer's network fee, taken from the refund (same units),
	// worked out at MaxGasGwei per gas. settle waits while gas costs more,
	// so the pool never pays a refund's gas itself.
	Fee        int64   `json:"fee,omitempty"`
	MaxGasGwei float64 `json:"max_gas_gwei,omitempty"`
	// ByPerson: made through the admin API, to an address a person checked.
	ByPerson bool `json:"by_person,omitempty"`
	// Held: set only in the admin list. The key was ended as leaked after it
	// asked, so the address may be a thief's: settle does not send it.
	Held bool `json:"held,omitempty"`
	// Sending: set only in the admin list. settle's journal has a transfer for
	// it that went out or may have, so it can no longer be stopped.
	Sending   string  `json:"sending,omitempty"`
	SendNonce *uint64 `json:"nonce,omitempty"` // with Sending: the nonce of its transfer
	// Failed: set only in the admin list. That transfer failed on chain and
	// waits for a person (settle_failed.go).
	Failed bool `json:"failed_on_chain,omitempty"`
}

// Gas a refund's transfer may use: a USDC transfer, a plain ETH transfer.
const (
	refundGasUSDC = 65_000
	refundGasETH  = 21_000
	refundGasPad  = 1.5                // gas price margin between asking and sending
	refundGasMin  = 0.1                // gwei: never assume gas cheaper than this
	refundETHUSD  = 5000.0             // the ETH price a USDC-only pool assumes for refunds' gas
	refundGasWait = 7 * 24 * time.Hour // after this a refund goes out whatever gas costs
)

// gasPriceGwei reads a chain's gas price from both its RPCs and takes the
// dearer, so one RPC cannot make refunds' fees too small.
func (b *Billing) gasPriceGwei(c ChainCfg) (float64, error) {
	if b.GasPriceFn != nil {
		return b.GasPriceFn(c)
	}
	// Cached for a short while: refund requests must not each cost two
	// calls to the public RPCs.
	b.gasMu.Lock()
	if g, ok := b.gasCache[c.Name]; ok && time.Since(g.at) < 30*time.Second {
		b.gasMu.Unlock()
		return g.gwei, nil
	}
	b.gasMu.Unlock()
	g, err := b.readGasPrice(c)
	if err == nil {
		b.gasMu.Lock()
		if b.gasCache == nil {
			b.gasCache = map[string]gasQuote{}
		}
		b.gasCache[c.Name] = gasQuote{g, time.Now()}
		b.gasMu.Unlock()
	}
	return g, err
}

type gasQuote struct {
	gwei float64
	at   time.Time
}

func (b *Billing) readGasPrice(c ChainCfg) (float64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	best, ok := 0.0, false
	var last error
	for _, rpc := range []string{c.RPC, c.VerifyRPC} {
		if rpc == "" {
			continue
		}
		var h string
		if last = b.rpc(ctx, rpc, "eth_gasPrice", []any{}, &h); last != nil {
			continue
		}
		wei, err := hexU(h)
		if err != nil {
			last = err
			continue
		}
		best, ok = max(best, float64(wei)/1e9), true
	}
	if !ok {
		return 0, fmt.Errorf("cannot read the gas price on %s: %v", c.Name, last)
	}
	return best, nil
}

type pendingLog struct {
	Chain string    `json:"chain"`
	Log   logEntry  `json:"log"`
	Since time.Time `json:"since"`
	// Confirmed: it was confirmed once, only its block's time was missing.
	Confirmed bool `json:"confirmed,omitempty"`
}

// pendingLimit is how long a transfer waits for the second RPC before a person
// decides. One it has confirmed before is real: an outage must not end its wait.
func pendingLimit(confirmed bool) time.Duration {
	if confirmed {
		return 30 * 24 * time.Hour
	}
	return 24 * time.Hour
}

const (
	invoiceTTL     = 2 * time.Hour
	invoiceGrace   = 48 * time.Hour // a payment that arrives late still counts
	invoiceKeep    = 25 * time.Hour // past the grace, for a transfer sent in time that the watcher credits late (the second RPC has 24 h to confirm)
	maxOpenPerKey  = 3              // unpaid, until 2 h + 48 h after they were made
	maxOpenInvoice = 100_000        // a memory guard only: tails are unique per amount, so a crowd of free keys (3 open each) cannot fill it
	minUnits       = 500_000        // transfers under $0.50 are ignored and leave no record (dust)
	maxUnits       = 1e15           // more than anybody sends ($1 billion, or 1 million ETH in gwei): the RPC is wrong
	maxWindow      = 2000
	maxTail        = 9999 // unique tail, at most $0.009999
	transferSig    = "0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"
)

func OpenBilling(path, address string, chains []ChainCfg, priceIn, priceCached, priceOut float64) (*Billing, error) {
	address = strings.ToLower(strings.TrimSpace(address))
	if len(address) != 42 || !strings.HasPrefix(address, "0x") {
		return nil, fmt.Errorf("bad pay-to address %q", address)
	}
	b := &Billing{path: path, address: address, chains: map[string]ChainCfg{}, PriceIn: priceIn, PriceCached: priceCached, PriceOut: priceOut,
		client: &http.Client{Timeout: 20 * time.Second}, now: time.Now}
	for _, c := range chains {
		c.Token = strings.ToLower(c.Token)
		b.chains[c.Name] = c
	}
	b.st = billingState{Balances: map[string]int64{}, ETH: map[string]int64{}, Cursor: map[string]uint64{}, Seen: map[string]bool{}, SeenBlock: map[string]uint64{}}
	b.window = map[string]uint64{}
	b.holds = map[string]int64{}
	if raw, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(raw, &b.st); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if b.st.Balances == nil {
			b.st.Balances = map[string]int64{}
		}
		if b.st.ETH == nil {
			b.st.ETH = map[string]int64{}
		}
		if b.st.Cursor == nil {
			b.st.Cursor = map[string]uint64{}
		}
		if b.st.Seen == nil {
			b.st.Seen = map[string]bool{}
		}
		if b.st.SeenBlock == nil {
			b.st.SeenBlock = map[string]uint64{}
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	return b, nil
}

func (b *Billing) saveLocked() { b.saveErrLocked() }

// saveErrLocked saves and says whether it worked, for changes that must not
// stand unless they are on disk.
func (b *Billing) saveErrLocked() error {
	err := writeJSONAtomic(b.path, &b.st)
	if err != nil {
		logger.Error("billing save failed", "err", err)
		return err
	}
	b.dirty = false
	return nil
}

func (b *Billing) Balance(key string) int64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.valueLocked(key)
}

// Hold sets aside up to want micro-USD of a key's balance for a request in
// flight, so parallel paid requests cannot spend the same money. It returns
// what it held: at most the balance not yet held, never below zero.
func (b *Billing) Hold(key string, want int64) int64 {
	if b == nil || want <= 0 {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	h := min(want, max(0, b.valueLocked(key)-b.holds[key]))
	if h > 0 {
		b.holds[key] += h
	}
	return h
}

// Available is the balance not held by requests in flight.
func (b *Billing) Available(key string) int64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.valueLocked(key) - b.holds[key]
}

// Holds says whether key has any balance, also ETH that has no price right now
// and so counts for nothing in Balance.
func (b *Billing) Holds(key string) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.st.Balances[key] > 0 || b.st.ETH[key] > 0
}

// Release gives back a hold once the request's real cost is charged.
func (b *Billing) Release(key string, h int64) {
	if b == nil || h <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.holds[key] -= h; b.holds[key] <= 0 {
		delete(b.holds, key)
	}
}

// Cost is what a request costs in micro-USD. cached is the part of in that
// came from the prefix cache.
func (b *Billing) Cost(in, cached, out int64) int64 {
	return b.CostAt(Price{In: b.PriceIn, Cached: b.PriceCached, Out: b.PriceOut}, in, cached, out)
}

// CostAt is Cost at a given price (USD per million tokens).
func (b *Billing) CostAt(p Price, in, cached, out int64) int64 {
	in, out = max(in, 0), max(out, 0)
	cached = min(max(cached, 0), in)
	pc := min(p.Cached, p.In)                                                    // cached input is never dearer than input
	v := float64(in-cached)*p.In + float64(cached)*pc + float64(out)*p.Out + 0.5 // USD/M * tokens = micro-USD
	return int64(min(max(v, 0), 1e15))
}

// Charge takes micro-USD from a key: from its USDC first, the rest from its
// ETH at the current price. It returns what came from ETH, in gwei and in
// micro-USD, for the work log (the provider is paid that ETH). A balance may
// go below zero by at most the request that crossed it: the next request is
// then refused.
func (b *Billing) Charge(key string, micros int64) (ethGwei, ethMicros int64) {
	if b == nil || micros <= 0 {
		return 0, 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	take := min(micros, max(0, b.st.Balances[key]))
	rest := micros - take
	if have := b.st.ETH[key]; rest > 0 && have > 0 {
		if p, ok := b.ethUSD(); ok {
			ethGwei = min(microsToGwei(rest, p), have)
			ethMicros = rest
			if ethGwei == have {
				ethMicros = min(rest, gweiToMicros(have, p))
			}
			b.st.ETH[key] -= ethGwei
			rest -= ethMicros
		}
	}
	b.st.Balances[key] -= take + rest
	b.dirty = true // saved by Flush: one write per few seconds, not per request
	return ethGwei, ethMicros
}

// Flush saves balances changed since the last save.
func (b *Billing) Flush() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.dirty {
		b.saveLocked()
	}
}

// NewInvoice reserves a unique amount on a chain for a key.
func (b *Billing) NewInvoice(key, chain string, usd float64, currency string) (*Invoice, error) {
	c, ok := b.chains[chain]
	if !ok {
		return nil, fmt.Errorf("unknown chain %q: send \"chain\": \"ethereum\" or another chain listed by GET /billing", chain)
	}
	currency = strings.ToUpper(strings.TrimSpace(currency))
	if currency == "" || currency == c.Symbol {
		currency = ""
	} else if currency != curETH || c.EthUSDFeed == "" {
		if c.EthUSDFeed == "" {
			return nil, fmt.Errorf("%s takes %s only", chain, c.Symbol)
		}
		return nil, fmt.Errorf("%s takes %s or ETH", chain, c.Symbol)
	}
	if usd < 1 || usd > 10000 {
		return nil, fmt.Errorf("amount must be between 1 and 10000 USD")
	}
	base := int64(math.Round(usd*100)) * 10000 // whole cents; the tail is below a cent
	price, priced := b.ethUSD()
	if currency == curETH {
		if !priced {
			return nil, fmt.Errorf("no current ETH price; pay in %s, or try again later", c.Symbol)
		}
		base = int64(math.Round(usd/price*1e9/ethStep)) * ethStep // whole 0.0001 ETH
		base = max(base, minGwei)                                 // never below what the watcher counts
	}
	worth := func(inv *Invoice) int64 { // micro-USD
		if inv.Currency == curETH {
			return gweiToMicros(inv.Units, price)
		}
		return inv.Units
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	b.pruneLocked(now)
	taken := map[int64]bool{}
	open, mine := 0, 0
	for _, inv := range b.st.Invoices {
		if inv.PaidTx != "" {
			continue
		}
		if inv.Chain == chain && inv.Currency == currency {
			taken[inv.Units] = true
		}
		if inv.over(now) {
			continue
		}
		open++
		if inv.Key == key { // through the grace too: an expired invoice still holds its amount
			mine++
		}
	}
	if mine >= maxOpenPerKey {
		return nil, fmt.Errorf("this key has %d unpaid invoices; pay one, or each frees up 50 h after it was made", mine)
	}
	if b.MaxBalance > 0 && !priced && b.holdsETHLocked(key) {
		return nil, fmt.Errorf("no current ETH price to check this key's balance cap; try again later")
	}
	if b.MaxBalance > 0 {
		pending := int64(0)
		for _, inv := range b.st.Invoices {
			if inv.Key == key && inv.PaidTx == "" && (!inv.over(now) || b.paidSoonLocked(inv)) {
				pending += worth(inv)
			}
		}
		back := int64(0) // asked back, still in the pool's wallet
		for _, rf := range b.st.Refunds {
			if rf.Key == key && rf.PaidTx == "" {
				back += worth(&Invoice{Units: rf.Units + rf.Fee, Currency: rf.Currency})
			}
		}
		// Only here, before a new invoice: a payment that arrives is always credited.
		if have := b.valueLocked(key) + pending + back; have+worth(&Invoice{Units: base, Currency: currency}) > b.MaxBalance {
			least, step := int64(1e6), int64(0) // the smallest top-up, and what rounding may add to one
			if currency == curETH {
				least, step = max(least, gweiToMicros(minGwei, price)+1), gweiToMicros(ethStep, price)+1
			}
			return nil, b.overCap(have+step, have, back, least)
		}
	}
	if open >= maxOpenInvoice {
		return nil, fmt.Errorf("too many open invoices right now, try again later")
	}
	for range 100 {
		n, err := rand.Int(rand.Reader, big.NewInt(maxTail))
		if err != nil {
			return nil, err
		}
		units := base + n.Int64() + 1
		if currency == curETH {
			units = base + (n.Int64()+1)*ethTailUnit
		}
		if taken[units] {
			continue
		}
		inv := &Invoice{ID: randomHex(8), Key: key, Chain: chain, Currency: currency, Units: units, Created: now, Expires: now.Add(invoiceTTL), FeeRate: b.TopupFee}
		b.st.Invoices = append(b.st.Invoices, inv)
		b.saveLocked()
		return inv, nil
	}
	return nil, fmt.Errorf("too many open invoices for this amount, pick another amount")
}

// overCap tells a key that has have micro-USD in the pool, back of it in refunds
// not sent yet, why it gets no invoice, and what it can top up now and later: what
// stays free above used, when that is at least the smallest top-up.
func (b *Billing) overCap(used, have, back, least int64) error {
	usd := func(v int64) string { v = min(v, 10000e6); return fmt.Sprintf("$%d.%02d", v/1e6, v%1e6/1e4) } // rounded down; one invoice is at most $10000
	s := fmt.Sprintf("a key may hold at most $%d (balance plus unpaid invoices plus refunds not sent yet), so that what you could lose if this pool disappears stays small; you have $%.2f", b.MaxBalance/1e6, float64(have)/1e6)
	if back > 0 {
		s += fmt.Sprintf(". $%.2f of that is a refund you asked for that is not sent yet. Refunds go out every hour (later while gas is dear or if a transfer fails; GET /billing shows whether it was sent). Once sent, it no longer counts", float64(back)/1e6)
		if room := b.MaxBalance - used + back; room >= least {
			s += ": after that you can top up, up to " + usd(room)
		}
	}
	if room := b.MaxBalance - used; room >= least {
		s += ". You can top up up to " + usd(room) + " now"
	}
	return errors.New(s)
}

// holdsETHLocked: the key has ETH, or an unpaid ETH invoice it can still pay, or
// an ETH refund not sent yet.
func (b *Billing) holdsETHLocked(key string) bool {
	if b.st.ETH[key] > 0 {
		return true
	}
	for _, rf := range b.st.Refunds {
		if rf.Key == key && rf.PaidTx == "" && rf.Currency == curETH {
			return true
		}
	}
	for _, inv := range b.st.Invoices {
		if inv.Key == key && inv.PaidTx == "" && inv.Currency == curETH && (!inv.over(b.now()) || b.paidSoonLocked(inv)) {
			return true
		}
	}
	return false
}

// over: a transfer sent now no longer pays the invoice.
func (inv *Invoice) over(now time.Time) bool { return !now.Before(inv.Expires.Add(invoiceGrace)) }

// paidSoonLocked: a transfer for just this invoice was seen and waits.
func (b *Billing) paidSoonLocked(inv *Invoice) bool {
	name, unit := inv.Chain, big.NewInt(1)
	if inv.Currency == curETH {
		name, unit = inv.Chain+":eth", big.NewInt(1e9) // wei, invoiced in gwei
	}
	want := new(big.Int).Mul(big.NewInt(inv.Units), unit)
	for _, p := range b.st.Pending {
		if v, ok := new(big.Int).SetString(strings.TrimPrefix(p.Log.Data, "0x"), 16); ok && p.Chain == name && v.Cmp(want) == 0 {
			return true
		}
	}
	return false
}

// pruneLocked drops unpaid invoices some time past their grace, which also
// frees their amounts for reuse, and paid ones older than 90 days. The grace
// goes by block time and the watcher sees a block later, so an invoice stays
// until a transfer sent within the grace must have been credited.
func (b *Billing) pruneLocked(now time.Time) {
	waits := map[int64]bool{} // amounts of transfers seen and not credited yet
	for _, p := range b.st.Pending {
		if v, ok := new(big.Int).SetString(strings.TrimPrefix(p.Log.Data, "0x"), 16); ok {
			waits[v.Int64()] = true                                    // USDC units
			waits[new(big.Int).Div(v, big.NewInt(1e9)).Int64()] = true // wei, invoiced in gwei
		}
	}
	kept := b.st.Invoices[:0]
	for _, inv := range b.st.Invoices {
		if inv.PaidTx == "" && now.After(inv.Expires.Add(invoiceGrace+invoiceKeep)) && !waits[inv.Units] {
			continue
		}
		if inv.PaidTx != "" && now.Sub(inv.PaidAt) > 90*24*time.Hour {
			continue
		}
		kept = append(kept, inv)
	}
	b.st.Invoices = kept
}

// fee is the pool's share of a top-up, in micro-USD.
func (b *Billing) fee(units int64) int64 { return int64(float64(units)*b.TopupFee + 0.5) }

// credit matches one incoming transfer to an open invoice. Called with b.mu held.
func (b *Billing) creditLocked(chain, currency, tx, from string, units int64, at time.Time) {
	for _, inv := range b.st.Invoices {
		if inv.Chain == chain && inv.Currency == currency && inv.PaidTx == "" && inv.Units == units && !inv.over(at) &&
			!at.Before(inv.Created.Add(-5*time.Minute)) { // a transfer older than the invoice is not its payment
			inv.PaidTx, inv.PaidAt = tx, at
			inv.Fee = int64(float64(units)*inv.FeeRate + 0.5)
			if currency == curETH {
				b.st.ETH[inv.Key] += units - inv.Fee
				logger.Info("ETH payment credited", "key", inv.Key, "eth", fmtETH(units), "fee_gwei", inv.Fee, "tx", tx)
				return
			}
			b.st.Balances[inv.Key] += units - inv.Fee
			logger.Info("payment credited", "key", inv.Key, "chain", chain, "usd", float64(units)/1e6, "fee", float64(inv.Fee)/1e6, "tx", tx)
			return
		}
	}
	b.st.Unmatched = append(b.st.Unmatched, Unmatched{Chain: chain, Currency: currency, Tx: tx, From: from, Units: units, At: at})
	logger.Warn("payment without invoice", "chain", chain, "currency", currency, "units", units, "tx", tx, "from", from)
}

// --- chain watcher ---

// isTransferTo: an ERC-20 Transfer event to the pool. The topic filter of
// eth_getLogs is applied by the RPC, which may lie or err, so check it here:
// an Approval(owner, pool, value) log has the same shape and moves nothing.
func isTransferTo(l logEntry, topicTo string) bool {
	return len(l.Topics) == 3 && len(l.Topics[1]) == 66 && strings.EqualFold(l.Topics[0], transferSig) && strings.EqualFold(l.Topics[2], topicTo)
}

func (b *Billing) rpc(ctx context.Context, url, method string, params any, out any) error {
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	req, _ := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	var r struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	if r.Error != nil {
		return fmt.Errorf("%s: %s", method, r.Error.Message)
	}
	return json.Unmarshal(r.Result, out)
}

func hexU(s string) (uint64, error) { return strconv.ParseUint(strings.TrimPrefix(s, "0x"), 16, 64) }

type logEntry struct {
	Address     string   `json:"address"`
	BlockNumber string   `json:"blockNumber"`
	TxHash      string   `json:"transactionHash"`
	LogIndex    string   `json:"logIndex"`
	Topics      []string `json:"topics"`
	Data        string   `json:"data"`
	Removed     bool     `json:"removed,omitempty"`
}

// tidy gives a log one spelling for its transaction hash and log index, which
// together are the transfer's id, and says whether both are there.
func (l *logEntry) tidy() bool {
	n, err := hexU(strings.ToLower(l.LogIndex))
	l.TxHash, l.LogIndex = strings.ToLower(l.TxHash), fmt.Sprintf("0x%x", n)
	return err == nil && l.TxHash != ""
}

// confirmed asks the chain's second RPC whether it sees the same transfer:
// a successful transaction with this exact log in the same block, at least
// Confirmations deep. Any error or mismatch means "not yet".
func (b *Billing) confirmed(ctx context.Context, c ChainCfg, l logEntry) bool {
	if len(l.Topics) != 3 || !strings.EqualFold(l.Topics[0], transferSig) {
		return false // only a Transfer moves tokens (an Approval has the same shape)
	}
	if c.VerifyRPC == "" {
		return true
	}
	var rcpt struct {
		Status      string     `json:"status"`
		BlockNumber string     `json:"blockNumber"`
		Logs        []logEntry `json:"logs"`
	}
	if b.rpc(ctx, c.VerifyRPC, "eth_getTransactionReceipt", []any{l.TxHash}, &rcpt) != nil || rcpt.Status != "0x1" {
		return false
	}
	blk, err1 := hexU(rcpt.BlockNumber)
	want, err2 := hexU(l.BlockNumber)
	if err1 != nil || err2 != nil || blk != want {
		return false
	}
	var headHex string
	if b.rpc(ctx, c.VerifyRPC, "eth_blockNumber", []any{}, &headHex) != nil {
		return false
	}
	if head, err := hexU(headHex); err != nil || head < blk+c.Confirmations {
		return false
	}
	for _, x := range rcpt.Logs {
		if n, err := hexU(strings.ToLower(x.LogIndex)); err == nil && fmt.Sprintf("0x%x", n) == l.LogIndex && strings.EqualFold(x.Address, l.Address) && strings.EqualFold(x.Data, l.Data) &&
			len(x.Topics) == len(l.Topics) {
			same := true
			for i := range x.Topics {
				same = same && strings.EqualFold(x.Topics[i], l.Topics[i])
			}
			if same {
				return true
			}
		}
	}
	return false
}

// scanGap: blocks (lo, hi] below the cursor that had no second look, read
// win at a time.
type scanGap struct {
	lo, hi, win uint64
	fails       int // small reads refused in a row
}

const (
	gapReads = 4       // reads of a gap per round
	gapFails = 5       // small reads refused in a row before giving up a part
	gapMax   = 500_000 // blocks; the oldest beyond it are given up
)

// readGap keeps the chain's gap up to date after a second look at (from,
// cursor] that got to upTo, and, when that worked, reads a little of what is
// missing. Where an RPC refuses, it tries smaller reads, then gives up the
// older half: an RPC that no longer has those blocks must not hold up the rest.
func (b *Billing) readGap(chain string, from, upTo, cursor, safe, win uint64, failed error, fetch func(lo, hi uint64) ([]logEntry, uint64, error)) []logEntry {
	b.mu.Lock()
	g := b.redo[chain]
	b.mu.Unlock()
	if g == nil {
		if failed == nil {
			return nil
		}
		g = &scanGap{lo: upTo, win: maxWindow}
	}
	n := *g // the lock is not held while reading
	if failed != nil {
		n.hi = cursor
	} else {
		n.hi = min(n.hi, from) // the rest has just been read
	}
	if n.hi > n.lo+gapMax {
		logger.Warn("blocks not read a second time", "chain", chain, "from", n.lo+1, "to", n.hi-gapMax)
		n.lo = n.hi - gapMax
	}
	var out []logEntry
	for i := 0; failed == nil && i < gapReads && n.lo < n.hi && n.hi <= safe; i++ {
		size := min(n.win, win)
		part, _, err := fetch(n.lo, min(n.hi, n.lo+size))
		if err == nil {
			out = append(out, part...)
			n.lo = min(n.hi, n.lo+size)
			n.win, n.fails = min(2*size, maxWindow), 0
			continue
		}
		if size > 100 {
			n.win = size / 2
		} else if n.fails++; n.fails >= gapFails {
			n.fails = 0
			skip := (n.hi - n.lo + 1) / 2
			logger.Warn("blocks not read a second time", "chain", chain, "from", n.lo+1, "to", n.lo+skip, "err", err)
			n.lo += skip
		}
		break
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if n.lo >= n.hi {
		delete(b.redo, chain)
		return out
	}
	if b.redo == nil {
		b.redo = map[string]*scanGap{}
	}
	b.redo[chain] = &n
	return out
}

// scan reads Transfer logs to the pool address on a chain: Overlap blocks
// below the cursor again (a lagging RPC may have returned nothing for them),
// then up to one window past it, in chunks of at most the window, so the
// cursor moves on every round whatever the overlap.
func (b *Billing) scan(ctx context.Context, c ChainCfg) error {
	var headHex string
	if err := b.rpc(ctx, c.RPC, "eth_blockNumber", []any{}, &headHex); err != nil {
		return err
	}
	head, err := hexU(headHex)
	if err != nil || head < c.Confirmations {
		return fmt.Errorf("bad block number %q", headHex)
	}
	safe := head - c.Confirmations
	b.mu.Lock()
	cursor, started := b.st.Cursor[c.Name]
	win := b.window[c.Name]
	b.mu.Unlock()
	if !started {
		// First run: start shortly before now; earlier payments had no invoice.
		cursor = safe - min(safe, 200)
	}
	if win == 0 {
		win = maxWindow
	}
	from := cursor - min(cursor, c.Overlap) // exclusive
	to := min(safe, cursor+win)
	if to <= from || (started && to <= cursor && from >= cursor) {
		return nil
	}
	topicTo := "0x000000000000000000000000" + strings.TrimPrefix(b.address, "0x")
	fetch := func(lo, hi uint64) ([]logEntry, uint64, error) { // (lo, hi], in window-sized chunks
		var out []logEntry
		done := lo
		for done < hi {
			end := min(hi, done+win)
			var part []logEntry
			if err := b.rpc(ctx, c.RPC, "eth_getLogs", []any{map[string]any{
				"fromBlock": fmt.Sprintf("0x%x", done+1), "toBlock": fmt.Sprintf("0x%x", end),
				"address": c.Token, "topics": []any{transferSig, nil, topicTo},
			}}, &part); err != nil {
				return out, done, err
			}
			for _, l := range part { // only what was asked for
				if blk, perr := hexU(l.BlockNumber); perr == nil && blk > done && blk <= end {
					out = append(out, l)
				}
			}
			done = end
		}
		return out, done, nil
	}
	// The overlap below the cursor is a second look; an error there is
	// logged but does not hold the cursor back. Only the new range does. The
	// blocks it did not reach are kept as a gap and read a few at a time.
	var logs []logEntry
	if started && from < cursor {
		old, upTo, oerr := fetch(from, cursor)
		if oerr != nil {
			logger.Warn("chain rescan failed", "chain", c.Name, "err", oerr)
		}
		logs = append(old, b.readGap(c.Name, from, upTo, cursor, safe, win, oerr, fetch)...)
	}
	fresh, done, err := fetch(cursor, to)
	logs = append(logs, fresh...)
	// Keep only logs worth crediting before asking for block times, so dust
	// cannot turn into thousands of RPC calls.
	b.mu.Lock()
	kept := logs[:0]
	for _, l := range logs {
		// One spelling per transfer: Seen ids must not depend on how an RPC
		// wrote them (the second RPC looks hashes up case-insensitively).
		hasID := l.tidy()
		blk, perr := hexU(l.BlockNumber)
		if perr != nil || blk == 0 || !strings.EqualFold(l.Address, c.Token) || l.Removed || !isTransferTo(l, topicTo) {
			continue
		}
		v, ok := new(big.Int).SetString(strings.TrimPrefix(l.Data, "0x"), 16)
		if !ok || !v.IsInt64() || v.Int64() < minUnits || v.Int64() > maxUnits || b.st.Seen[c.Name+":"+l.TxHash+":"+l.LogIndex] {
			continue
		}
		if !hasID { // the next rounds read the same blocks again
			logger.Warn("transfer log without a transaction hash or log index", "chain", c.Name, "block", blk)
			continue
		}
		kept = append(kept, l)
	}
	b.mu.Unlock()
	logs = kept
	// Pending transfers from earlier rounds come back for another try.
	b.mu.Lock()
	retry := b.pendingOf(c.Name) // copied, not taken: a save meanwhile must keep them
	b.mu.Unlock()
	since, wasOK := map[string]time.Time{}, map[string]bool{}
	for _, p := range retry {
		id := p.Log.TxHash + ":" + p.Log.LogIndex
		if _, dup := since[id]; !dup {
			since[id], wasOK[id] = p.Since, p.Confirmed
			logs = append(logs, p.Log)
		}
	}
	// A second RPC must show the same transfer before it counts.
	var ok, unconfirmed []logEntry
	for _, l := range logs {
		if b.confirmed(ctx, c, l) {
			ok = append(ok, l)
		} else {
			unconfirmed = append(unconfirmed, l)
		}
	}
	logs = ok
	times := map[uint64]time.Time{}
	for _, l := range logs {
		blk, _ := hexU(l.BlockNumber)
		if _, ok := times[blk]; !ok {
			times[blk] = b.blockTime(ctx, c, blk)
		}
	}
	// Without the block's time a payment cannot be matched: it waits, as an
	// unconfirmed one does, but for as long as it takes: it is a real payment.
	ok = nil
	noTime := map[string]bool{}
	for _, l := range logs {
		if blk, _ := hexU(l.BlockNumber); times[blk].IsZero() {
			unconfirmed = append(unconfirmed, l)
			noTime[l.TxHash+":"+l.LogIndex] = true
		} else {
			ok = append(ok, l)
		}
	}
	logs = ok
	b.mu.Lock()
	defer b.mu.Unlock()
	if err != nil {
		// Too many logs in a chunk (dust spam) or a range limit: ask for less
		// next time instead of failing on the same range forever.
		b.window[c.Name] = max(win/2, 10)
	} else {
		b.window[c.Name] = min(win*2, maxWindow)
	}
	b.dropPendingLocked(c.Name, retry)
	changed := !started || len(retry) > 0
	now := b.now()
	seenNow := map[string]bool{}
	for _, l := range logs { // a log can come twice, from Pending and from the overlap: once confirmed is enough
		seenNow[c.Name+":"+l.TxHash+":"+l.LogIndex] = true
	}
	for _, l := range unconfirmed {
		id := c.Name + ":" + l.TxHash + ":" + l.LogIndex
		if b.st.Seen[id] || seenNow[id] {
			continue
		}
		seenNow[id] = true
		key := l.TxHash + ":" + l.LogIndex
		first, ok := since[key]
		if !ok {
			first = now
		}
		if noTime[key] && now.Sub(first) > time.Hour {
			first = now // confirmed: the day it may stay unconfirmed starts again
			logger.Warn("a confirmed transfer waits: no RPC gives the time of its block", "chain", c.Name, "tx", l.TxHash)
		}
		if now.Sub(first) > pendingLimit(wasOK[key]) {
			// Never confirmed: a person decides (admin/unmatched shows it).
			b.st.Seen[id] = true
			blk, _ := hexU(l.BlockNumber)
			b.st.SeenBlock[id] = blk
			v, _ := new(big.Int).SetString(strings.TrimPrefix(l.Data, "0x"), 16)
			b.st.Unmatched = append(b.st.Unmatched, Unmatched{Chain: c.Name, Tx: l.TxHash, From: "unconfirmed by " + c.VerifyRPC, Units: v.Int64(), At: now})
			logger.Warn("transfer never confirmed by the second RPC", "chain", c.Name, "tx", l.TxHash)
		} else {
			b.st.Pending = append(b.st.Pending, pendingLog{Chain: c.Name, Log: l, Since: first, Confirmed: wasOK[key] || noTime[key]})
		}
		changed = true
	}
	for _, l := range logs {
		blk, perr := hexU(l.BlockNumber)
		if perr != nil || blk == 0 || !strings.EqualFold(l.Address, c.Token) || l.Removed || !isTransferTo(l, topicTo) {
			continue
		}
		v, ok := new(big.Int).SetString(strings.TrimPrefix(l.Data, "0x"), 16)
		if !ok || !v.IsInt64() || v.Int64() < minUnits {
			continue // dust: no record, so it cannot fill the state
		}
		id := c.Name + ":" + l.TxHash + ":" + l.LogIndex
		if b.st.Seen[id] {
			continue
		}
		b.st.Seen[id], b.st.SeenBlock[id] = true, blk
		at := times[blk]
		fromAddr := "0x" + l.Topics[1][len(l.Topics[1])-40:]
		b.creditLocked(c.Name, "", l.TxHash, fromAddr, v.Int64(), at)
		changed = true
	}
	if done > cursor {
		b.st.Cursor[c.Name] = done
		changed = true
	}
	// Forget seen logs well below what any rescan can reach again.
	floor := b.st.Cursor[c.Name] - min(b.st.Cursor[c.Name], 2*c.Overlap+maxWindow)
	if g := b.redo[c.Name]; g != nil {
		floor = min(floor, g.lo) // these blocks are read again: what was credited must stay known
	}
	for id, blk := range b.st.SeenBlock {
		if strings.HasPrefix(id, c.Name+":") && blk < floor {
			delete(b.st.SeenBlock, id)
			delete(b.st.Seen, id)
		}
	}
	if changed {
		b.saveLocked()
	}
	return err
}

// pendingOf copies the pending transfers of a chain (b.mu held). They stay
// in the state until the round that retried them is done with them, so a
// save in between (the flusher) cannot drop them.
func (b *Billing) pendingOf(chain string) []pendingLog {
	var out []pendingLog
	for _, p := range b.st.Pending {
		if p.Chain == chain {
			out = append(out, p)
		}
	}
	return out
}

// dropPendingLocked removes what a round retried; the round adds back what
// is still unconfirmed.
func (b *Billing) dropPendingLocked(chain string, retried []pendingLog) {
	gone := map[string]bool{}
	for _, p := range retried {
		gone[p.Log.TxHash+":"+p.Log.LogIndex] = true
	}
	kept := b.st.Pending[:0]
	for _, p := range b.st.Pending {
		if p.Chain != chain || !gone[p.Log.TxHash+":"+p.Log.LogIndex] {
			kept = append(kept, p)
		}
	}
	b.st.Pending = kept
}

// blockTime is when a block was made, so a payment is matched by when it was
// sent, not when the watcher saw it (an outage must not make it late).
func (b *Billing) blockTime(ctx context.Context, c ChainCfg, blk uint64) time.Time {
	var h struct {
		Timestamp string `json:"timestamp"`
	}
	// From the second RPC when there is one: the time decides which invoice
	// a transfer may pay, so the RPC that found the log must not set it.
	url := c.RPC
	if c.VerifyRPC != "" {
		url = c.VerifyRPC
	}
	if b.rpc(ctx, url, "eth_getBlockByNumber", []any{fmt.Sprintf("0x%x", blk), false}, &h) != nil {
		return time.Time{}
	}
	ts, err := hexU(h.Timestamp)
	if err != nil || ts == 0 {
		return time.Time{}
	}
	return time.Unix(int64(ts), 0)
}

// Watch scans every chain until ctx ends.
func (b *Billing) Watch(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		for _, c := range b.chains {
			if err := b.scan(ctx, c); err != nil && ctx.Err() == nil {
				logger.Warn("chain scan failed", "chain", c.Name, "err", err)
			}
			if c.EthUSDFeed != "" {
				b.refreshPrice(ctx, c)
				if err := b.scanETH(ctx, c); err != nil && ctx.Err() == nil {
					logger.Warn("ETH scan failed", "chain", c.Name, "err", err)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// --- HTTP: /billing for the key holder ---

func (g *Gateway) serveBilling(w http.ResponseWriter, r *http.Request) {
	k, ok := g.authenticate(r)
	if !ok {
		// An ended key may see its balance and ask for it back, nothing else.
		k = g.ended(r)
		own := r.Method == "GET" && r.URL.Path == "/billing" || r.Method == "POST" && r.URL.Path == "/billing/refund"
		if k == nil || !own || g.billing == nil {
			g.refuseKey(w, r, "missing or invalid API key")
			return
		}
		if !k.SelfRefund() {
			apiError(w, r, http.StatusForbidden, "auth", endedByPerson(k))
			return
		}
	}
	if g.billing == nil {
		apiError(w, r, http.StatusNotFound, "not_found", "this gateway takes no payments")
		return
	}
	b := g.billing
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == "POST" && r.URL.Path == "/billing/invoice":
		var req struct {
			USD      float64 `json:"usd"`
			Chain    string  `json:"chain"`
			Currency string  `json:"currency"`
		}
		if json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req) != nil {
			apiError(w, r, http.StatusBadRequest, "invalid", `send {"usd": 10, "chain": "ethereum", "currency": "USDC"} (or "ETH")`)
			return
		}
		inv, err := b.NewInvoice(k.ID, req.Chain, req.USD, req.Currency)
		if err != nil {
			apiError(w, r, http.StatusBadRequest, "invalid", err.Error())
			return
		}
		json.NewEncoder(w).Encode(b.invoiceView(*inv))
	case r.Method == "POST" && r.URL.Path == "/billing/refund":
		var req struct {
			Address string `json:"address"`
			Chain   string `json:"chain"`
		}
		if json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req) != nil {
			apiError(w, r, http.StatusBadRequest, "invalid", `send {"address": "0x...", "chain": "ethereum"}`)
			return
		}
		rfs, err := b.RequestRefund(k.ID, req.Chain, req.Address)
		if err != nil {
			apiError(w, r, http.StatusBadRequest, "invalid", err.Error())
			return
		}
		out := map[string]any{"chain": rfs[0].Chain, "to": rfs[0].Address}
		for _, rf := range rfs {
			if rf.Currency == curETH {
				out["refund_eth"], out["eth"], out["eth_network_fee"] = rf.ID, fmtETH(rf.Units), fmtETH(rf.Fee)
			} else {
				out["refund"], out["usd"], out["usd_network_fee"] = rf.ID, float64(rf.Units)/1e6, float64(rf.Fee)/1e6
			}
		}
		out["note"] = "Your unused balance is set aside for you and sent from the pool wallet automatically, usually within an hour, in the currency you paid: USDC as USDC, ETH as ETH. The transfer's network fee is taken from it (shown above); if gas gets dearer before it is sent, it waits for gas to come back down, at most a week. This is the pool's promise, not a guarantee enforced by a contract."
		json.NewEncoder(w).Encode(out)
	case r.Method == "GET" && r.URL.Path == "/billing":
		b.mu.Lock()
		bal, usdc, eth := b.valueLocked(k.ID), b.st.Balances[k.ID], b.st.ETH[k.ID]
		open := []map[string]any{}
		now := b.now()
		for _, inv := range b.st.Invoices {
			if inv.Key == k.ID && (inv.PaidTx != "" || !inv.over(now)) {
				v := b.invoiceView(*inv)
				delete(v, "note")
				open = append(open, v)
			}
		}
		refunds := []map[string]any{}
		for _, rf := range b.st.Refunds {
			if rf.Key != k.ID {
				continue
			}
			v := map[string]any{"id": rf.ID, "chain": rf.Chain, "to": rf.Address, "asked": rf.Asked, "status": "waiting to be sent, usually within an hour"}
			if rf.Currency == curETH {
				v["eth"], v["eth_network_fee"] = fmtETH(rf.Units), fmtETH(rf.Fee)
			} else {
				v["usd"], v["usd_network_fee"] = float64(rf.Units)/1e6, float64(rf.Fee)/1e6
			}
			if rf.PaidTx != "" {
				v["status"], v["tx"] = "sent", rf.PaidTx
			}
			refunds = append(refunds, v)
		}
		b.mu.Unlock()
		chains := []string{}
		for n := range b.chains {
			chains = append(chains, n)
		}
		out := map[string]any{"balance_usd": float64(bal) / 1e6, "usdc": float64(usdc) / 1e6, "invoices": open, "refunds": refunds, "currencies": []string{"USDC"}}
		if _, ok := b.ethChain(); ok {
			out["currencies"], out["eth"] = []string{"USDC", curETH}, fmtETH(eth)
			if p, ok := b.ethUSD(); ok {
				out["eth_usd"] = p
			}
		}
		if sp := g.sp(); sp == nil {
			out["price_usd_per_m"] = Price{In: b.PriceIn, Cached: b.PriceCached, Out: b.PriceOut}
		} else { // each model has its own price, as in /v1/models
			prices := map[string]Price{}
			for _, name := range slices.AppendSeq(slices.Collect(maps.Keys(sp.Models)), maps.Keys(sp.Routes)) {
				if strings.Contains(name, "@") {
					continue // one provider's offer, listed under the model's name
				}
				if c, err := g.candidates(name, ProviderPrefs{}, false); err == nil {
					prices[name] = g.sellPrice(c[0]) // cheapest first
				}
			}
			out["model_prices_usd_per_m"] = prices
		}
		out["chains"] = chains
		out["note"] = "Requests are priced in USD and paid from USDC first, then from ETH at the Chainlink ETH/USD price of that moment."
		if !k.Active() {
			out["ended"] = true
			out["note"] = "This key was ended. Its unused balance can be asked back: POST /billing/refund. Do not pay an open invoice now; a payment already sent is still credited once the chain confirms it, and can then be asked back too."
		}
		json.NewEncoder(w).Encode(out)
	default:
		apiError(w, r, http.StatusNotFound, "not_found", "GET /billing or POST /billing/invoice")
	}
}

// RequestRefund moves a key's whole balance into refunds to address on
// chain, one per currency it holds: USDC back as USDC, ETH as ETH. It is a
// promise: the hourly settle run pays them from the pool wallet. Paying back
// to the address a top-up came from would often reach an exchange's hot
// wallet, not the buyer. What requests in flight hold, and what the key
// owes, stays behind.
func (b *Billing) RequestRefund(key, chain, address string) ([]*Refund, error) {
	return b.requestRefund(key, chain, address, false)
}

func (b *Billing) requestRefund(key, chain, address string, byPerson bool) ([]*Refund, error) {
	address = strings.ToLower(strings.TrimSpace(address))
	if len(address) != 42 || !strings.HasPrefix(address, "0x") {
		return nil, fmt.Errorf("address must be a 0x... EVM address of your own wallet (not an exchange deposit address unless it accepts USDC and ETH on that chain)")
	}
	if _, err := hex.DecodeString(address[2:]); err != nil {
		return nil, fmt.Errorf("address is not hex")
	}
	c, ok := b.chains[chain]
	if !ok {
		return nil, fmt.Errorf("unknown chain %q: send \"chain\": \"ethereum\" or another chain listed by GET /billing", chain)
	}
	// Nothing to refund: answer before reading gas, so a key cannot make the
	// gateway hammer the public RPCs (and get its IP rate-limited there).
	b.mu.Lock()
	empty := b.st.Balances[key] < minUnits && b.st.ETH[key] < minGwei
	b.mu.Unlock()
	if empty {
		return nil, fmt.Errorf("nothing to refund (at least $%.2f of USDC or %s ETH not in use)", float64(minUnits)/1e6, fmtETH(minGwei))
	}
	// The refund pays its own transfer's gas: otherwise topping up and
	// asking it back, again and again, would spend the pool's ETH.
	gas, err := b.gasPriceGwei(c)
	if err != nil {
		return nil, fmt.Errorf("%v; try again later", err)
	}
	capGwei := math.Ceil(max(gas, refundGasMin)*refundGasPad*1e4-1e-6) / 1e4 // 0.0001 gwei steps
	b.mu.Lock()
	defer b.mu.Unlock()
	usdc, eth := b.st.Balances[key], b.st.ETH[key]
	p, priced := b.ethUSD()
	// Keep back what requests in flight hold (they are charged USDC first,
	// then ETH) and what the key owes (out of its ETH).
	keep := b.holds[key] + max(0, -usdc)
	keepU := min(keep, max(0, usdc))
	keepE := int64(0)
	if rest := keep - keepU; rest > 0 && eth > 0 {
		if !priced {
			return nil, fmt.Errorf("no current ETH price to keep back what this key owes or has in flight; try again later")
		}
		keepE = min(eth, microsToGwei(rest, p))
	}
	var out []*Refund
	var short []string
	if u := max(0, usdc) - keepU; u >= minUnits {
		pf := p
		if !priced {
			if _, eth := b.ethChain(); eth {
				return nil, fmt.Errorf("no current ETH price to work out the network fee of a USDC refund; try again later")
			}
			pf = refundETHUSD // a pool that takes USDC only reads no ETH price: assume a dear one
		}
		fee := gweiToMicros(int64(math.Ceil(refundGasUSDC*capGwei-1e-6)), pf) + 1
		if fee >= u {
			short = append(short, fmt.Sprintf("$%.2f of USDC is less than its transfer's network fee now ($%.2f)", float64(u)/1e6, float64(fee)/1e6))
		} else {
			out = append(out, &Refund{ID: randomHex(8), Key: key, Chain: chain, Address: address, Units: u - fee, Fee: fee, MaxGasGwei: capGwei, Asked: b.now(), ByPerson: byPerson})
			b.st.Balances[key] -= u
		}
	}
	if e := eth - keepE; e >= minGwei && c.EthUSDFeed != "" {
		fee := int64(math.Ceil(refundGasETH*capGwei - 1e-6))
		if fee >= e {
			short = append(short, fmt.Sprintf("%s ETH is less than its transfer's network fee now (%s ETH)", fmtETH(e), fmtETH(fee)))
		} else {
			out = append(out, &Refund{ID: randomHex(8), Key: key, Chain: chain, Currency: curETH, Address: address, Units: e - fee, Fee: fee, MaxGasGwei: capGwei, Asked: b.now(), ByPerson: byPerson})
			b.st.ETH[key] -= e
		}
	}
	if len(out) == 0 {
		if len(short) > 0 {
			return nil, fmt.Errorf("nothing refunded: %s; ask again when gas is cheaper", strings.Join(short, "; "))
		}
		return nil, fmt.Errorf("nothing to refund (at least $%.2f of USDC or %s ETH not in use)", float64(minUnits)/1e6, fmtETH(minGwei))
	}
	if !byPerson && b.KeysPath != "" && refundHolds(b.KeysPath)(key) { // the file as it is now: the request may be older
		b.st.Balances[key], b.st.ETH[key] = usdc, eth
		return nil, fmt.Errorf("this key was ended: a person sends its balance to the owner")
	}
	b.st.Refunds = append(b.st.Refunds, out...)
	if err := b.saveErrLocked(); err != nil {
		// Not on disk: undo, or a crash after settle pays it would leave the
		// balance in place to be refunded again.
		b.st.Refunds = b.st.Refunds[:len(b.st.Refunds)-len(out)]
		b.st.Balances[key], b.st.ETH[key] = usdc, eth
		return nil, fmt.Errorf("could not record the refund, nothing was changed; try again later")
	}
	for _, rf := range out {
		logger.Warn("refund requested", "key", key, "currency", rf.Currency, "units", rf.Units, "chain", chain, "to", address)
	}
	return out, nil
}

// CancelRefund puts a refund that was not sent, or whose transfer certainly
// moved no money and never will, back on its key's balance, fee included. by is the
// transaction that took the nonce of one that was dropped. The journal lock keeps
// settle, and a person who has it sent again, from starting it meanwhile. One
// write of billing.json decides: the refund goes and the balance grows, or neither.
func (b *Billing) CancelRefund(id, by string) error {
	dir := filepath.Dir(b.path)
	unlock, err := lockJournal(dir)
	if err != nil {
		return err
	}
	defer unlock()
	if b.justLeaked(id) {
		return fmt.Errorf("the key of refund %s was reported leaked a moment ago, or the key file cannot be read: try again in %d seconds", id, leakedWait/time.Second)
	}
	j, err := readJournal(dir)
	if err != nil {
		return err
	}
	again, earlier, err := refundSends(dir, id)
	if err != nil {
		return err
	} else if again {
		return fmt.Errorf("refund %s was set to be sent again: it can no longer be cancelled", id)
	}
	for _, e := range earlier { // looked at once more: none of them may have paid, or still land
		if _, err := b.gone(j, e, cmp.Or(tookNonce(e), by)); err != nil {
			return fmt.Errorf("refund %s: its earlier transfer %s went out or may have: it cannot be cancelled: %v", id, e.Tx, err)
		}
	}
	if e, ok := j["refund:"+id]; ok && (e.Stage != "failed" || e.Tx != "") {
		if e.Stage != "failed" && e.Stage != "broadcast" {
			return fmt.Errorf("refund %s went out or may have (%s %s): it cannot be cancelled", id, e.Stage, e.Tx)
		}
		evidence, err := b.gone(j, e, cmp.Or(by, tookNonce(e)))
		if err != nil {
			return fmt.Errorf("refund %s went out or may have (%s %s): it cannot be cancelled: %v", id, e.Stage, e.Tx, err)
		}
		if evidence != "" { // the same line once more: by itself it changes nothing
			if !b.isOpen(id) {
				return fmt.Errorf("refund %s is paid or cancelled", id)
			}
			e.Evidence = "a person asked to cancel: " + evidence
			if err := appendJournal(dir, e); err != nil {
				return err
			}
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, rf := range b.st.Refunds {
		if rf.ID != id {
			continue
		}
		if rf.PaidTx != "" {
			return fmt.Errorf("refund %s already paid by %s", id, rf.PaidTx)
		}
		bal := b.st.Balances
		if rf.Currency == curETH {
			bal = b.st.ETH
		}
		old := b.st.Refunds
		bal[rf.Key] += rf.Units + rf.Fee
		b.st.Refunds = append(append([]*Refund(nil), old[:i]...), old[i+1:]...)
		if err := b.saveErrLocked(); err != nil {
			bal[rf.Key] -= rf.Units + rf.Fee
			b.st.Refunds = old
			return fmt.Errorf("could not save, nothing was changed; try again")
		}
		logger.Warn("refund cancelled", "id", id, "key", rf.Key)
		return nil
	}
	return fmt.Errorf("no refund %s", id)
}

// leakedWait: within it every part of the gateway has seen that a key was ended.
// The key file is read again after a second, and the date in it has whole seconds.
const leakedWait = 11 * time.Second

// justLeaked: what a cancel puts on the balance could still be used with the key.
func (b *Billing) justLeaked(id string) bool {
	if b.KeysPath == "" {
		return false
	}
	kf, err := readKeyFile(b.KeysPath)
	if err != nil || len(kf.Keys) == 0 { // a missing file reads as one without keys
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.ContainsFunc(b.st.Refunds, func(rf *Refund) bool {
		return rf.ID == id && slices.ContainsFunc(kf.Keys, func(k *Key) bool {
			return k.ID == rf.Key && k.RevokedWhy == whyLeaked && time.Since(k.Revoked) < leakedWait
		})
	})
}

func (b *Billing) isOpen(id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.ContainsFunc(b.st.Refunds, func(rf *Refund) bool { return rf.ID == id && rf.PaidTx == "" })
}

// MarkRefundPaid records the transaction that paid a refund: settle's own, or
// one a person registered first (RefundByHand).
func (b *Billing) MarkRefundPaid(id, tx string) error {
	tx = strings.TrimSpace(tx)
	if tx == "" {
		return fmt.Errorf("no transaction given")
	}
	dir := filepath.Dir(b.path)
	unlock, err := lockJournal(dir)
	if err != nil {
		return err
	}
	defer unlock()
	j, err := readJournal(dir)
	if err != nil {
		return err
	}
	b.mu.Lock()
	var rf *Refund
	for _, x := range b.st.Refunds {
		if x.ID == id {
			rf = x
		}
	}
	b.mu.Unlock()
	if rf == nil {
		return fmt.Errorf("no refund %s", id)
	}
	b.mu.Lock()
	for _, x := range b.st.Refunds {
		if x.ID != id && strings.EqualFold(x.PaidTx, tx) {
			b.mu.Unlock()
			return fmt.Errorf("%s paid refund %s", tx, x.ID)
		}
	}
	b.mu.Unlock()
	e := j["refund:"+id]
	switch own := strings.EqualFold(e.Tx, tx); {
	case e.Stage == "sent" && own:
	case own:
		return fmt.Errorf("%s is settle's own transfer: settle marks refund %s paid once its receipt shows success", tx, id)
	case e.Stage == "sent":
		return fmt.Errorf("refund %s was paid by %s", id, e.Tx)
	default:
		e.Currency = rf.Currency // settle's own lines do not say it
		paid, err := paidByHand(dir, b.rpc, b.chainNamed(rf.Chain), j, e, tx)
		if err == nil {
			err = appendJournal(dir, paid)
		}
		if err != nil {
			return fmt.Errorf("refund %s: %w", id, err)
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if rf.PaidTx != "" {
		return fmt.Errorf("refund %s already paid by %s", id, rf.PaidTx)
	}
	rf.PaidTx = tx
	if err := b.saveErrLocked(); err != nil {
		rf.PaidTx = ""
		return fmt.Errorf("could not save, refund %s is not marked paid; try again before settle runs", id)
	}
	return nil
}

// --- admin, on a separate listener that the public tunnel does not reach ---

// Assign credits an unmatched transfer to a key, e.g. when an exchange
// rounded the amount and the tail no longer matched an invoice.
func (b *Billing) Assign(tx, key string) (int64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, inv := range b.st.Invoices {
		if strings.EqualFold(inv.PaidTx, tx) {
			return 0, fmt.Errorf("%s already paid invoice %s", tx, inv.ID)
		}
	}
	for i, u := range b.st.Unmatched {
		if strings.EqualFold(u.Tx, tx) {
			fee := b.fee(u.Units)
			if u.Currency == curETH {
				b.st.ETH[key] += u.Units - fee
				b.st.AssignedFeesETH += fee
			} else {
				b.st.Balances[key] += u.Units - fee
				b.st.AssignedFees += fee
			}
			b.st.Unmatched = append(b.st.Unmatched[:i], b.st.Unmatched[i+1:]...)
			b.saveLocked()
			logger.Info("unmatched payment assigned", "key", key, "currency", u.Currency, "units", u.Units, "fee", fee, "tx", tx)
			return u.Units - fee, nil
		}
	}
	return 0, fmt.Errorf("no unmatched transfer %s", tx)
}

// Keep declares an unmatched transfer the pool's own money: the owner sending
// ETH for gas, say. Until then settle counts it as a buyer's and never spends it.
func (b *Billing) Keep(tx string) (Unmatched, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, u := range b.st.Unmatched {
		if strings.EqualFold(u.Tx, tx) {
			b.st.Kept = append(b.st.Kept, u)
			b.st.Unmatched = append(b.st.Unmatched[:i], b.st.Unmatched[i+1:]...)
			b.saveLocked()
			logger.Info("unmatched payment kept as the pool's own", "currency", u.Currency, "units", u.Units, "tx", tx)
			return u, nil
		}
	}
	return Unmatched{}, fmt.Errorf("no unmatched transfer %s", tx)
}

// AdminHandler serves the admin API. Every call needs the token as
// X-Admin-Token (a browser page cannot set it without a preflight, which
// this listener does not answer), and assign needs JSON and a real key.
func (b *Billing) AdminHandler(token string, keyExists func(string) bool) http.Handler {
	mux := http.NewServeMux()
	b.failedRoutes(mux)
	mux.HandleFunc("GET /admin/unmatched", func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		u := append([]Unmatched(nil), b.st.Unmatched...)
		b.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(u)
	})
	mux.HandleFunc("GET /admin/refunds", func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		var open []Refund
		for _, rf := range b.st.Refunds {
			if rf.PaidTx == "" {
				open = append(open, *rf)
			}
		}
		b.mu.Unlock()
		j, err := readJournal(filepath.Dir(b.path))
		if err != nil {
			http.Error(w, "cannot read the settle journal: "+err.Error(), 500)
			return
		}
		held := func(string) bool { return false }
		if b.KeysPath != "" && len(open) > 0 {
			held = refundHolds(b.KeysPath)
		}
		told := readFailed(filepath.Dir(b.path))
		for i, rf := range open {
			if e, ok := j["refund:"+rf.ID]; ok && e.Stage != "failed" {
				open[i].Sending = strings.TrimSpace(e.Stage + " " + e.Tx)
				open[i].SendNonce = e.Nonce
				_, open[i].Failed = told[strings.ToLower(e.Tx)]
			} else {
				open[i].Held = !rf.ByPerson && held(rf.Key)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(open)
	})
	mux.HandleFunc("POST /admin/refunds/cancel", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			http.Error(w, "Content-Type: application/json", 415)
			return
		}
		var req struct {
			ID string
			By string `json:"replaced_by"`
		}
		if json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req) != nil || req.ID == "" {
			http.Error(w, `send {"id": "..."}; one whose transfer was dropped needs "replaced_by": "0x...", the transaction that took its nonce`, 400)
			return
		}
		if err := b.CancelRefund(req.ID, strings.TrimSpace(req.By)); err != nil {
			http.Error(w, err.Error(), 409)
			return
		}
		fmt.Fprintln(w, "cancelled; the amount and its network fee are back on the key's balance")
	})
	mux.HandleFunc("POST /admin/refunds", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			http.Error(w, "Content-Type: application/json", 415)
			return
		}
		var req struct{ Key, Chain, Address string }
		if json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req) != nil || req.Key == "" {
			http.Error(w, `send {"key": "k_...", "chain": "ethereum", "address": "0x..."}`, 400)
			return
		}
		if !keyExists(req.Key) {
			http.Error(w, "no key "+req.Key, 404)
			return
		}
		rfs, err := b.requestRefund(req.Key, req.Chain, req.Address, true)
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(rfs)
	})
	mux.HandleFunc("POST /admin/refunds/paid", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			http.Error(w, "Content-Type: application/json", 415)
			return
		}
		var req struct{ ID, Tx string }
		if json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req) != nil || req.ID == "" || req.Tx == "" {
			http.Error(w, `send {"id": "...", "tx": "0x..."}`, 400)
			return
		}
		if err := b.MarkRefundPaid(req.ID, req.Tx); err != nil {
			http.Error(w, err.Error(), 404)
			return
		}
		fmt.Fprintln(w, "marked paid")
	})
	mux.HandleFunc("POST /admin/assign", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			http.Error(w, "Content-Type: application/json", 415)
			return
		}
		var req struct{ Tx, Key string }
		if json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req) != nil || req.Tx == "" || req.Key == "" {
			http.Error(w, `send {"tx": "0x...", "key": "k_..."}`, 400)
			return
		}
		if !keyExists(req.Key) {
			http.Error(w, "no key "+req.Key, 404)
			return
		}
		units, err := b.Assign(req.Tx, req.Key)
		if err != nil {
			http.Error(w, err.Error(), 404)
			return
		}
		fmt.Fprintf(w, "credited %d units (micro-USDC, or gwei for ETH) to %s\n", units, req.Key)
	})
	mux.HandleFunc("POST /admin/keep", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			http.Error(w, "Content-Type: application/json", 415)
			return
		}
		var req struct{ Tx string }
		if json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req) != nil || req.Tx == "" {
			http.Error(w, `send {"tx": "0x..."}`, 400)
			return
		}
		u, err := b.Keep(req.Tx)
		if err != nil {
			http.Error(w, err.Error(), 404)
			return
		}
		fmt.Fprintf(w, "kept %d units (micro-USDC, or gwei for ETH) as the pool's own\n", u.Units)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Admin-Token")), []byte(token)) != 1 {
			http.Error(w, "X-Admin-Token required", 401)
			return
		}
		mux.ServeHTTP(w, r)
	})
}
