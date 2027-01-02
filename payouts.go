package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"text/tabwriter"
	"time"
)

// PoolSpec is what a pool publishes: its standard models, what it pays per
// million tokens in each lane, and what a request must meet to count as fast.
type PoolSpec struct {
	Name   string                `json:"name"`
	Models map[string]*ModelSpec `json:"models"`
	// HoldbackDays: work this recent is held, not paid, so that a provider
	// caught cheating loses everything still held. A 1% spot check only
	// deters a cheat that saves a little on every request if getting caught
	// costs far more than the one checked request.
	HoldbackDays int `json:"holdback_days"`
	// Routes: a buyer-facing model name -> the network models (one per
	// provider) that may serve it. A request for a route is sent to the best
	// of them by the buyer's "provider" preferences, falling back to the
	// next when one cannot answer. List only models with the same weights,
	// or say plainly in the name that the provider may change behaviour.
	Routes map[string][]string `json:"routes,omitempty"`
	// Trusted: the pool's own hardware. Paid without spot checks: nobody
	// else can score it when it is the only server of a model, and the pool
	// would only be checking itself.
	Trusted []string `json:"trusted_providers,omitempty"`
}

type ModelSpec struct {
	// The model is the whole tuple: weights, quant format and engine family.
	// MLX 4-bit, GGUF Q4_K_M and NVFP4 of the same weights are different
	// models to a spot check, so a pool lists them as separate entries.
	WeightsSHA256 string `json:"weights_sha256,omitempty"` // as printed by `bitllm hash-model`
	HF            string `json:"hf,omitempty"`             // public Hugging Face repo of these weights, org/name@commit
	Quant         string `json:"quant,omitempty"`
	Engine        string `json:"engine,omitempty"` // engine family, e.g. "vllm", "mlx", "llama.cpp"
	// Pay is USD per million tokens paid to the provider, per lane.
	Pay  map[string]Price `json:"pay_usd_per_m"`
	Fast FastBar          `json:"fast"`
	// Sell: what buyers pay per million tokens for this model; zero = the
	// gateway's -price-* defaults. A partner's model is sold at its price
	// plus the pool's margin, not at the pool's own hardware price.
	Sell Price `json:"price_usd_per_m"`
	// Verify: how the pool trusts this model's providers.
	//   "spot_check" (default): paid after the pool node's spot checks pass,
	//                           with the holdback;
	//   "trusted":  the pool's own hardware or a partner under agreement,
	//               paid without checks;
	//   "tee":      served sealed in a TEE whose attestation the node checks
	//               on every request; paid without spot checks;
	//   "time":     weights nobody else runs, so nobody can score them: paid
	//               after the (longer) holdback unless a check failed.
	Verify string `json:"verify,omitempty"`
	// HoldbackDays overrides the pool's holdback for this model (e.g. a
	// shorter one for a known partner). Nil = the pool's.
	HoldbackDays *int `json:"holdback_days,omitempty"`
	// PassThrough: the provider is paid exactly what buyers pay (Sell), in
	// every lane: a partner who set its own price gets it in full.
	PassThrough bool `json:"pass_through,omitempty"`
	// Free: free tokens may be spent on this model. Only for the pool's
	// own hardware: on a partner's model the pool would be paying the
	// partner for what buyers got free.
	Free bool `json:"free,omitempty"`
	// NetModel and Peer: set for a provider's self-service offer, listed as
	// "<network model>@<node>": the request goes to that node for that model.
	NetModel string `json:"net_model,omitempty"`
	Peer     string `json:"peer,omitempty"`
	// Brand: who serves it, shown to buyers (X-Pool-Provider, the usage
	// page). Empty = not shown.
	Brand string `json:"brand,omitempty"`
}

// trustedModel: paid without spot checks or holdback.
func (s *ModelSpec) trustedModel() bool { return s.Verify == "trusted" || s.Verify == "tee" }

func (s *ModelSpec) holdback(pool int) int {
	if s.HoldbackDays != nil {
		return *s.HoldbackDays
	}
	return pool
}

type Price struct {
	In     float64 `json:"in"`
	Cached float64 `json:"cached_in"` // input served from the prefix cache
	Out    float64 `json:"out"`
}

// FastBar: a streamed request counts as fast when its first token came within
// MaxTTFTms and it then ran at MinTokS or more. Anything else is economy.
// reasonFailedChecks: see settle_forfeits.go.
const reasonFailedChecks = "failed spot checks"

type FastBar struct {
	MaxTTFTms int64   `json:"max_ttft_ms"`
	MinTokS   float64 `json:"min_tok_s"`
}

const (
	laneFast    = "fast"
	laneEconomy = "economy"
)

func (s *ModelSpec) lane(w Work) string {
	if w.Lane == laneFast || w.Lane == laneEconomy {
		return w.Lane // what it was when the work was served
	}
	if w.Stream && w.TTFTms > 0 && w.TTFTms <= s.Fast.MaxTTFTms && w.TokS >= s.Fast.MinTokS {
		return laneFast
	}
	return laneEconomy
}

func LoadSpec(path string) (*PoolSpec, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseSpec(path, b)
}

// parseSpec is LoadSpec for the content b of path.
func parseSpec(path string, b []byte) (*PoolSpec, error) {
	var s PoolSpec
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for name, m := range s.Models {
		if m == nil {
			return nil, fmt.Errorf("%s: model %s is null", path, name)
		}
		if m.PassThrough {
			if m.Sell.In <= 0 && m.Sell.Out <= 0 {
				return nil, fmt.Errorf("%s: model %s passes its price through but sets no price_usd_per_m", path, name)
			}
			if m.Free {
				return nil, fmt.Errorf("%s: model %s is a partner's (pass_through) and cannot be free: the pool would pay for free tokens", path, name)
			}
			continue // paid at its sell price
		}
		// The network routes by model name, and anybody may serve a name. Free
		// tokens are for the pool's own hardware, so they name the node.
		if m.Free && (m.NetModel == "" || !slices.Contains(s.Trusted, m.Peer)) {
			return nil, fmt.Errorf("%s: model %s is free, so it must name the pool's own node that serves it: set net_model, and peer to one of trusted_providers", path, name)
		}
		for _, l := range []string{laneFast, laneEconomy} {
			if _, ok := m.Pay[l]; !ok {
				return nil, fmt.Errorf("%s: model %s has no %q price", path, name, l)
			}
		}
	}
	for name, m := range s.Models {
		if m.Peer != "" && m.NetModel == "" && !teeModel(name) { // tee/ models are not offered here
			m.NetModel = name // a model bound to a node, under its own name
		}
	}
	for route, names := range s.Routes {
		for _, n := range names {
			if s.Models[n] == nil {
				return nil, fmt.Errorf("%s: route %s lists %s, which is not in models", path, route, n)
			}
		}
	}
	return &s, nil
}

// payMargin: the pool keeps at least this much over what it pays. Selling
// at 1.25x pay leaves 20% for the pool.
const payMargin = 1.25

// checkPayCap refuses a spec that pays a provider more per token than buyers
// pay, in any lane: a provider who serves long prompts (or long answers) for
// its own key would draw USDC out of the pool (12-21: input paid 0.012
// against a 0.005 sell price, harmless only while the peer was our own
// node). Pay must stay at or below the sell price / payMargin; a model with
// no price_usd_per_m sells at def, the gateway's -price-* defaults.
// pass_through models are exempt: the partner is paid the sell price itself.
func (s *PoolSpec) checkPayCap(def Price) error {
	if s == nil {
		return nil
	}
	names := make([]string, 0, len(s.Models))
	for n := range s.Models {
		names = append(names, n)
	}
	sort.Strings(names)
	var bad []string
	for _, name := range names {
		m := s.Models[name]
		if m.PassThrough {
			continue
		}
		sell := def
		if m.Sell.In > 0 || m.Sell.Out > 0 { // as sellPriceIn decides
			sell = m.Sell
		}
		for _, l := range []string{laneFast, laneEconomy} {
			p, ok := m.Pay[l]
			if !ok {
				continue
			}
			// Cached input is billed and paid at no more than input.
			for _, f := range []struct {
				field     string
				pay, sell float64
			}{
				{"in", p.In, sell.In},
				{"cached_in", min(p.Cached, p.In), min(sell.Cached, sell.In)},
				{"out", p.Out, sell.Out},
			} {
				if f.pay*payMargin > f.sell*(1+1e-9) {
					bad = append(bad, fmt.Sprintf("model %s lane %s %s: pays %g, sells at %g, so pay may be at most %g",
						name, l, f.field, f.pay, f.sell, f.sell/payMargin))
				}
			}
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("pay above sell price / %g (a provider could draw USDC out of the pool):\n  %s", payMargin, strings.Join(bad, "\n  "))
	}
	return nil
}

// Audit states come from the pool's own node (`bitllm --audit`, GET /audits).
// Only a provider that passed its spot checks for a model is paid for it.
// A suspect or unchecked one is held (carried to the next statement); a
// failed one forfeits the work in this statement.
const (
	statusPaid      = "paid"
	statusHeld      = "held"
	statusForfeited = "forfeited"
)

type auditDoc struct {
	Enabled bool `json:"enabled"`
	Peers   []struct {
		Peer   string            `json:"peer"`
		Model  string            `json:"model"`
		State  string            `json:"state"`
		Until  time.Time         `json:"until"` // of "fail": when the node uses it again
		Checks []json.RawMessage `json:"checks"`
	} `json:"peers"`
}

type ownerDoc []struct {
	Owner string `json:"owner"`
	Name  string `json:"name"`
	Nodes []struct {
		Node string `json:"node"`
	} `json:"nodes"`
}

// Line is one row of a statement: one provider, one model, one lane, one status.
type Line struct {
	Owner    string  `json:"owner,omitempty"` // payout address (the node's claimed owner)
	Name     string  `json:"name,omitempty"`
	Provider string  `json:"provider"`
	Model    string  `json:"model"`
	Lane     string  `json:"lane"`
	Status   string  `json:"status"`
	Reason   string  `json:"reason,omitempty"`
	Requests int     `json:"requests"`
	In       int64   `json:"in"`
	Out      int64   `json:"out"`
	USD      float64 `json:"usd"`
	ETH      float64 `json:"eth,omitempty"` // the part buyers paid in ETH, paid on in ETH
}

type Statement struct {
	Pool  string             `json:"pool"`
	To    time.Time          `json:"to"`
	Lines []Line             `json:"lines"`
	Total map[string]float64 `json:"usd_by_status"`
	// PayTo sums the paid lines per payout address; unclaimed nodes are keyed "node:<id>".
	PayTo map[string]float64 `json:"pay_to"`
	// The same in ETH, for work buyers paid in ETH.
	TotalETH map[string]float64 `json:"eth_by_status,omitempty"`
	PayToETH map[string]float64 `json:"pay_to_eth,omitempty"`
	// Settle: provider+"\x00"+model -> paid through, once this is paid; with
	// ethSuffix, how far its ETH part is (USDC and ETH settle apart, so that
	// one transfer failing never pays the other twice).
	Settle map[string]time.Time `json:"-"`

	ownersErr error                     // the owner table could not be read
	auditsErr error                     // the audit states could not be read: pay nothing by this
	failed    map[string][]checkFailure // the failures it counts, per provider
}

// BuildStatement turns work lines into what each provider is owed.
// audits maps provider+"\x00"+model to an audit state; owners maps a node to
// its claimed owner address and name.
// BuildStatement turns work into what each provider is owed, from the
// ledger on. settled maps provider+"\x00"+model to the time its work is paid
// through; earlier work is skipped. Work newer than the holdback is held and
// stays for a later statement; so does all work of a provider whose spot
// checks for that model have not passed yet. Statement.Settle says how far
// each provider+model is settled once this statement is paid (see -commit).
// audits maps provider+"\x00"+model to an audit state; owners maps a node to
// its claimed owner address and name.
func BuildStatement(spec *PoolSpec, work []Work, to time.Time, audits map[string]string, owners map[string][2]string, settled map[string]time.Time) Statement {
	type key struct{ provider, model, lane, status, reason string }
	acc := map[key]*Line{}
	// Work is logged when a request ends but stamped with its start; leave
	// a margin so a long stream still running at "to" is not settled past.
	to = to.Add(-settleMargin)
	// A provider that failed spot checks for any model forfeits all its
	// unsettled work, held or not, attested or not: that is what makes a 1%
	// check bite. Not so the pool's own hardware.
	failed := map[string]bool{}
	for k, st := range audits {
		if st == "fail" {
			p, _, _ := strings.Cut(k, "\x00")
			failed[p] = true
		}
	}
	trusted := map[string]bool{}
	for _, p := range spec.Trusted {
		trusted[p] = true
	}
	settle := map[string]time.Time{}
	stuck := map[string]bool{} // provider+model whose work is held whatever its age
	for _, w := range work {
		pm := w.Provider + "\x00" + w.Model
		ms, ok := spec.Models[w.Model]
		inUSD := !w.TS.Before(settled[pm])
		// What the work itself recorded goes first: the spec may have changed
		// since. Work of a pass-through model has a price, other work a lane.
		passThrough := ok && (w.Price != nil || ms.PassThrough && (w.Pay == nil || w.Lane == ""))
		inETH := passThrough && w.ETHGwei > 0 && !w.TS.Before(settled[pm+ethSuffix])
		if !w.TS.Before(to) || (!inUSD && !inETH) {
			continue
		}
		k := key{provider: w.Provider, model: w.Model}
		hold := spec.HoldbackDays
		if ok {
			hold = ms.holdback(hold)
		}
		cutoff := to.AddDate(0, 0, -hold)
		ownHW := trusted[w.Provider] || (ok && ms.trustedModel())
		switch {
		case !ok:
			k.lane, k.status, k.reason = "-", statusForfeited, "not a standard model of this pool"
		case w.Provider == "":
			k.lane, k.status, k.reason = ms.lane(w), statusForfeited, "node did not name the provider"
		case failed[w.Provider] && !trusted[w.Provider]:
			k.lane, k.status, k.reason = ms.lane(w), statusForfeited, reasonFailedChecks
		case ownHW:
			k.lane, k.status, k.reason = ms.lane(w), statusPaid, "trusted: "+map[bool]string{true: "pool's own hardware", false: ms.Verify}[trusted[w.Provider]]
		default:
			k.lane = ms.lane(w)
			st := audits[pm]
			if ok && ms.NetModel != "" { // an offer is listed as model@node; the node that checks it knows the model
				st = audits[w.Provider+"\x00"+ms.NetModel]
			}
			if ok && ms.Verify == "time" && st != auditFailedBefore {
				st = "pass" // paid on time alone; the holdback below still applies
			}
			switch st {
			case "pass":
				k.status = statusPaid
				if hold > 0 && !w.TS.Before(cutoff) {
					k.status, k.reason = statusHeld, fmt.Sprintf("holdback: last %d days", hold)
				}
			case "":
				k.status, k.reason = statusHeld, "not spot-checked yet"
				stuck[pm] = true
			default:
				k.status, k.reason = statusHeld, "spot checks: "+st
				stuck[pm] = true
			}
		}
		l := acc[k]
		if l == nil {
			o := owners[w.Provider]
			l = &Line{Owner: o[0], Name: o[1], Provider: w.Provider, Model: w.Model, Lane: k.lane, Status: k.status, Reason: k.reason}
			acc[k] = l
		}
		l.Requests++
		l.In += w.In
		l.Out += w.Out
		if ok {
			p := ms.Pay[k.lane]
			if lp, ok := w.Pay[k.lane]; ok {
				p = lp
			}
			if passThrough {
				p = ms.Sell
				if w.Price != nil {
					p = *w.Price
				}
			}
			c := min(w.Cached, w.In)
			v := (float64(w.In-c)*p.In + float64(c)*min(p.Cached, p.In) + float64(w.Out)*p.Out) / 1e6
			if w.Charged != nil {
				v = min(v, float64(*w.Charged)/1e6) // never more than the buyer paid
			}
			if passThrough && w.ETHGwei > 0 && v > 0 { // the buyer paid part of it in ETH: that part is paid in ETH
				v *= 1 - min(1, float64(w.ETHMicros)/1e6/v)
				if inETH {
					l.ETH += float64(w.ETHGwei) / 1e9
				}
			}
			if inUSD {
				l.USD += v
			}
		}
		if k.status != statusHeld || ownHW {
			through := cutoff
			if ownHW || k.status == statusForfeited {
				through = to
			}
			for _, k := range []string{pm, pm + ethSuffix} {
				if through.After(settle[k]) {
					settle[k] = through
				}
			}
		}
	}
	for pm := range stuck {
		delete(settle, pm) // nothing of it is settled until its checks pass
		delete(settle, pm+ethSuffix)
	}
	st := Statement{Pool: spec.Name, To: to, Total: map[string]float64{}, PayTo: map[string]float64{},
		TotalETH: map[string]float64{}, PayToETH: map[string]float64{}, Settle: settle}
	spelled := map[string]string{} // one address is one payout, however its nodes wrote it
	for _, l := range acc {
		if k := strings.ToLower(l.Owner); spelled[k] == "" || l.Owner < spelled[k] {
			spelled[k] = l.Owner
		}
	}
	for _, l := range acc {
		st.Lines = append(st.Lines, *l)
		st.Total[l.Status] += l.USD
		if l.ETH > 0 {
			st.TotalETH[l.Status] += l.ETH
		}
		if l.Status == statusPaid {
			who := spelled[strings.ToLower(l.Owner)]
			if who == "" {
				who = "node:" + l.Provider
			}
			st.PayTo[who] += l.USD
			if l.ETH > 0 {
				st.PayToETH[who] += l.ETH
			}
		}
	}
	sort.Slice(st.Lines, func(i, j int) bool {
		a, b := st.Lines[i], st.Lines[j]
		if a.Status != b.Status {
			return a.Status > b.Status // paid, held, forfeited
		}
		return a.USD > b.USD
	})
	return st
}

const settleMargin = time.Hour

// ethSuffix marks the ETH part's entry in Ledger.Settled and Statement.Settle.
const ethSuffix = "\x00eth"

// Ledger records how far each provider+model has been paid, and every
// committed statement.
type Ledger struct {
	Settled map[string]time.Time `json:"settled"`
	Runs    []LedgerRun          `json:"runs"`
}

// LedgerRun is one settled statement: what each address was paid, and the
// transaction that paid it (empty when paid by hand or not sent on chain).
type LedgerRun struct {
	At    time.Time          `json:"at"`
	To    time.Time          `json:"to"`
	PayTo map[string]float64 `json:"pay_to"`
	Chain string             `json:"chain,omitempty"`
	Txs   map[string]string  `json:"txs,omitempty"`
	// ETH paid, and its transactions, for work buyers paid in ETH.
	PayToETH map[string]float64 `json:"pay_to_eth,omitempty"`
	TxsETH   map[string]string  `json:"txs_eth,omitempty"`
}

func loadLedger(path string) (*Ledger, error) {
	l := &Ledger{Settled: map[string]time.Time{}}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return l, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, l); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if l.Settled == nil {
		l.Settled = map[string]time.Time{}
	}
	return l, nil
}

func fetchJSON(url string, v any) error {
	c := &http.Client{Timeout: 15 * time.Second}
	req, _ := http.NewRequest("GET", url, nil)
	if k := os.Getenv("BITLLM_GW_UPSTREAM_KEY"); k != "" {
		req.Header.Set("Authorization", "Bearer "+k) // the node's --gateway-key
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("%s: HTTP %d", url, resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(v)
}

func payoutsCmd(args []string) error {
	fs := flag.NewFlagSet("payouts", flag.ExitOnError)
	data := fs.String("data", defaultDataDir(), "directory with work.jsonl")
	specPath := fs.String("spec", "pool.json", "pool spec: standard models, pay per lane, fast bar")
	node := fs.String("node", env("BITLLM_GW_UPSTREAM", "http://127.0.0.1:7778"), "the pool's own node, for /audits and /credits")
	toS := fs.String("to", "", "pay work before this date YYYY-MM-DD (UTC); default today 00:00 UTC")
	asJSON := fs.Bool("json", false, "print the statement as JSON")
	commit := fs.Bool("commit", false, "gone: see -hand and -paid")
	hand := addHandFlags(fs)
	fs.Parse(args)
	if fs.NArg() > 0 {
		return fmt.Errorf("%q is not a flag of payouts", fs.Arg(0))
	}

	to := time.Now().UTC().Truncate(24 * time.Hour)
	if *toS != "" {
		t, err := time.Parse(time.DateOnly, *toS)
		if err != nil {
			return fmt.Errorf("bad -to: %w", err)
		}
		to = t
	}
	if *commit {
		return errors.New("-commit is gone: it recorded work as paid that settle could be paying too. Before paying by hand: -hand ADDRESS; after: -paid ID -tx 0x...")
	}
	if done, err := hand.run(*data, *specPath, *node, to); done {
		return err
	}
	st, _, _, err := prepareStatement(*data, *specPath, *node, to, 0)
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(st); err != nil {
			return err
		}
	} else {
		printStatement(st, to)
	}
	return nil
}

func short(s string) string {
	if len(s) > 14 {
		return s[:8] + "…" + s[len(s)-4:]
	}
	return s
}

func printStatement(st Statement, to time.Time) {
	fmt.Printf("pool %s, unsettled work before %s (UTC)\n\n", st.Pool, to.Format(time.DateOnly))
	tw := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "STATUS\tOWNER\tPROVIDER\tMODEL\tLANE\tREQ\tIN\tOUT\tUSD\tETH\tREASON")
	for _, l := range st.Lines {
		who := l.Name
		if who == "" {
			who = short(l.Owner)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%d\t%d\t%.4f\t%.6f\t%s\n", l.Status, who, short(l.Provider), l.Model, l.Lane, l.Requests, l.In, l.Out, l.USD, l.ETH, l.Reason)
	}
	tw.Flush()
	fmt.Printf("\npaid %.4f  held %.4f  forfeited %.4f USD\n", st.Total[statusPaid], st.Total[statusHeld], st.Total[statusForfeited])
	if len(st.PayTo) > 0 {
		fmt.Println("\npay to:")
		for who, usd := range st.PayTo {
			fmt.Printf("  %s  %.4f USD\n", who, usd)
		}
	}
	if len(st.PayToETH) > 0 {
		fmt.Printf("\npaid %.6f  held %.6f  forfeited %.6f ETH\npay to, in ETH:\n", st.TotalETH[statusPaid], st.TotalETH[statusHeld], st.TotalETH[statusForfeited])
		for who, eth := range st.PayToETH {
			fmt.Printf("  %s  %.6f ETH\n", who, eth)
		}
	}
}

// prepareStatement loads the spec (with offers), the ledger, the work log,
// the pool node's audit states and owner table, and builds the statement.
func prepareStatement(data, specPath, node string, to time.Time, wait time.Duration) (Statement, *Ledger, string, error) {
	spec, err := LoadSpec(specPath)
	if err != nil {
		return Statement{}, nil, "", err
	}
	// A book that cannot be read must stop the run: without its offers their
	// work would count as "not a model of this pool" and be forfeited.
	ob, err := OpenOfferBook(filepath.Join(data, "offers.json"))
	if err != nil {
		return Statement{}, nil, "", err
	}
	spec = withOffers(spec, ob.All())
	ledgerPath := filepath.Join(data, "payouts-ledger.json")
	ledger, err := loadLedger(ledgerPath)
	if err != nil {
		return Statement{}, nil, "", err
	}
	work, err := ReadWork(filepath.Join(data, "work.jsonl"), time.Time{}, to)
	if err != nil {
		return Statement{}, nil, "", err
	}
	fb, err := readForfeits(data)
	if err != nil {
		return Statement{}, nil, "", err
	}
	ad, auditsErr := fetchAudits(node, wait)
	if auditsErr != nil {
		fmt.Fprintln(os.Stderr, "warning: no audit states, nothing is paid by this:", auditsErr)
	}
	fb.add(ad.failures(time.Now().UTC()))
	owners, err := payoutOwners(data, node)
	if err != nil {
		fmt.Fprintln(os.Stderr, "warning: no owner table, paying by node id:", err)
	}
	st := BuildStatement(spec, work, to, fb.states(&ad, ledger), owners, ledger.Settled)
	st.auditsErr, st.ownersErr, st.failed = auditsErr, err, fb.pending(ledger)
	for _, p := range spec.Trusted {
		delete(st.failed, p)
	}
	return st, ledger, ledgerPath, nil
}

// payoutOwners: a node's payout address and name. With an error the addresses
// that nodes signed themselves are there all the same.
func payoutOwners(data, node string) (map[string][2]string, error) {
	ob, err := OpenOfferBook(filepath.Join(data, "offers.json"))
	if err != nil {
		return map[string][2]string{}, err
	}
	owners := map[string][2]string{}
	var od ownerDoc
	err = fetchJSON(strings.TrimSuffix(node, "/")+"/credits", &od)
	for _, o := range od {
		for _, n := range o.Nodes {
			if o.Owner != "" && validPayTo(o.Owner) { // it goes to cast as an argument
				owners[n.Node] = [2]string{o.Owner, o.Name}
			}
		}
	}
	for node, addr := range ob.PayTo() { // signed by the node itself: wins over the linked account
		owners[node] = [2]string{addr, owners[node][1]}
	}
	return owners, err
}
