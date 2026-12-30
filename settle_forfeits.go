package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// A provider that failed spot checks of any model forfeits its unpaid work of all
// models in a statement; the pool's own hardware does not. Every run of settle
// writes down the failures it sees, with the node's checks. What was forfeited is
// on record before the ledger moves past it, so that a person can restore it.

// checkFailure is one failure of a provider's spot checks for a model.
type checkFailure struct {
	Provider string            `json:"provider"`
	Model    string            `json:"model"`
	Key      string            `json:"key"` // tells this failure from an earlier one
	Seen     time.Time         `json:"seen"`
	Checks   []json.RawMessage `json:"checks"` // as the node reported them
}

type settledSpan struct {
	From    time.Time `json:"from,omitzero"` // the ledger's mark before; zero: from the start
	Through time.Time `json:"through"`
}

// forfeiture is what one statement took from a provider.
type forfeiture struct {
	ID       string                 `json:"id"`
	Run      time.Time              `json:"run"` // LedgerRun.At of the run that took it
	At       time.Time              `json:"at"`
	To       time.Time              `json:"to"` // the statement's end
	Provider string                 `json:"provider"`
	Owner    string                 `json:"owner,omitempty"`
	USD      float64                `json:"usd"`
	ETH      float64                `json:"eth,omitempty"`
	Failures []checkFailure         `json:"failures"`
	Lines    []Line                 `json:"lines"`
	Settle   map[string]settledSpan `json:"settle"` // as Ledger.Settled: the work in work.jsonl it was for
}

type forfeitBook struct {
	Failures  []checkFailure `json:"failures"`
	Forfeited []forfeiture   `json:"forfeited"`
	Looked    time.Time      `json:"looked"` // when the node last said who failed
}

func forfeitsPath(data string) string { return filepath.Join(data, "settle-forfeits.json") }

func readForfeits(data string) (*forfeitBook, error) {
	fb := &forfeitBook{}
	b, err := os.ReadFile(forfeitsPath(data))
	if os.IsNotExist(err) {
		return fb, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, fb); err != nil {
		return nil, fmt.Errorf("%s: %w", forfeitsPath(data), err)
	}
	return fb, nil
}

// failures of an audit report that a check on record shows.
func (ad *auditDoc) failures(now time.Time) []checkFailure {
	var out []checkFailure
	for _, p := range ad.Peers {
		if p.State != "fail" {
			continue
		}
		f := checkFailure{Provider: p.Peer, Model: p.Model, Seen: now, Checks: p.Checks}
		var last time.Time
		for _, raw := range p.Checks {
			var c struct {
				Time  time.Time
				Bad   bool
				Stats *struct{}
			}
			if json.Unmarshal(raw, &c) == nil && c.Bad && c.Stats != nil && c.Time.After(last) {
				last = c.Time
			}
		}
		if last.IsZero() {
			continue
		}
		if !p.Until.IsZero() { // set once, when it failed
			last = p.Until
		}
		f.Key = p.Peer + " " + p.Model + " " + last.UTC().Format(time.RFC3339Nano)
		out = append(out, f)
	}
	return out
}

// add notes failures that are new.
func (fb *forfeitBook) add(fs []checkFailure) (changed bool) {
	for _, f := range fs {
		if !slices.ContainsFunc(fb.Failures, func(o checkFailure) bool { return o.Key == f.Key }) {
			fb.Failures, changed = append(fb.Failures, f), true
		}
	}
	return changed
}

// inForce: the run that took the work is in the ledger. If not, it was cut short
// and took nothing: that work is unpaid, or was settled by another run.
func (f *forfeiture) inForce(l *Ledger) bool {
	return slices.ContainsFunc(l.Runs, func(r LedgerRun) bool { return r.At.Equal(f.Run) })
}

// pending: the failures that no statement has counted yet, per provider.
func (fb *forfeitBook) pending(l *Ledger) map[string][]checkFailure {
	counted := map[string]bool{}
	for _, f := range fb.Forfeited {
		if f.inForce(l) {
			for _, c := range f.Failures {
				counted[c.Key] = true
			}
		}
	}
	out := map[string][]checkFailure{}
	for _, f := range fb.Failures {
		if !counted[f.Key] {
			out[f.Provider] = append(out[f.Provider], f)
		}
	}
	return out
}

// states is what BuildStatement goes by: "fail" is a failure to be counted now.
func (fb *forfeitBook) states(ad *auditDoc, l *Ledger) map[string]string {
	audits := map[string]string{}
	for _, p := range ad.Peers {
		st := p.State
		if st == "fail" {
			st = auditFailedBefore
		}
		audits[p.Peer+"\x00"+p.Model] = st
	}
	for _, fs := range fb.pending(l) {
		for _, f := range fs {
			audits[f.Provider+"\x00"+f.Model] = "fail"
		}
	}
	return audits
}

// auditFailedBefore: the node still calls it failed, and a statement has counted
// it, or no check on record shows it. The model's work waits for a pass.
const auditFailedBefore = "failed, nothing new"

// lookedWithin: longer without the node's answer than this, and a person is told.
const lookedWithin = 6 * time.Hour

// auditFailLasts: how long the node reports a failure, at least.
const auditFailLasts = 24 * time.Hour

// noteFailures writes down the failures the pool's node reports now. The caller
// holds lockPayouts.
func (c *settleCfg) noteFailures() error {
	now := time.Now().UTC()
	fb, err := readForfeits(c.data)
	if err != nil {
		c.tellForfeitsUnreadable()
		return err
	}
	if fb.Looked.IsZero() || fb.Looked.After(now) { // count from now
		fb.Looked = now
	}
	gap := now.Sub(fb.Looked)
	spec, err := LoadSpec(c.specPath)
	var ad auditDoc
	if err == nil {
		ad, err = fetchAudits(c.node, 0)
	}
	if gap > lookedWithin && err != nil || gap > auditFailLasts {
		c.tellOnce("audits unread:"+now.Format(time.DateOnly), "BitLLM: for hours settle could not read which providers failed spot checks. Look at settle's log and at the node's log for failures since then, before the next payouts")
	}
	if err != nil {
		return errors.Join(err, writeJSONAtomic(forfeitsPath(c.data), fb))
	}
	fb.Looked = now
	fb.add(ad.failures(now))
	fb.Failures = slices.DeleteFunc(fb.Failures, func(f checkFailure) bool { return slices.Contains(spec.Trusted, f.Provider) })
	return writeJSONAtomic(forfeitsPath(c.data), fb)
}

func (c *settleCfg) tellForfeitsUnreadable() {
	c.tellOnce("forfeits unreadable:"+time.Now().UTC().Format(time.DateOnly), "BitLLM: settle-forfeits.json cannot be read, and nobody is paid until a person repairs it")
}

// forfeit writes down what st takes from providers that failed, before the run
// goes into the ledger. It returns the providers whose work waits instead,
// because an earlier payout for it has no known end or its owner is not known now.
func (c *settleCfg) forfeit(st Statement, l *Ledger, held map[string]bool, run time.Time) (wait map[string]bool, err error) {
	wait = map[string]bool{}
	fb, err := readForfeits(c.data)
	if err != nil {
		return nil, err
	}
	n := len(fb.Forfeited)
	fb.Forfeited = slices.DeleteFunc(fb.Forfeited, func(f forfeiture) bool { return !f.inForce(l) })
	changed := len(fb.Forfeited) != n
	day := st.To.Add(settleMargin).Format(time.DateOnly)
	for provider, fs := range st.failed {
		changed = fb.add(fs) || changed
		if st.ownersErr != nil || held[owedKey(provider, false)] || held[owedKey(provider, true)] {
			wait[provider] = true
			continue
		}
		f := forfeiture{Run: run, At: time.Now().UTC(), To: st.To, Provider: provider, Failures: fs, Settle: map[string]settledSpan{}}
		for _, ln := range st.Lines {
			if ln.Provider != provider || ln.Status != statusForfeited || ln.Reason != reasonFailedChecks {
				continue
			}
			f.Lines = append(f.Lines, ln)
			f.USD, f.ETH, f.Owner = f.USD+ln.USD, f.ETH+ln.ETH, ln.Owner
			for _, pm := range []string{provider + "\x00" + ln.Model, provider + "\x00" + ln.Model + ethSuffix} {
				if t := st.Settle[pm]; t.After(l.Settled[pm]) {
					f.Settle[pm] = settledSpan{l.Settled[pm], t}
				}
			}
		}
		// With nothing to take, a failure after the statement's end is for the next.
		if len(f.Lines) == 0 && slices.ContainsFunc(fs, func(c checkFailure) bool { return !c.Seen.Before(st.To) }) {
			continue
		}
		if c.skip[strings.ToLower(f.Owner)] { // the pool's own: nothing was owed
			f.Lines, f.USD, f.ETH, f.Settle = nil, 0, 0, nil
		}
		f.ID = day + ":" + provider
		for n := 2; slices.ContainsFunc(fb.Forfeited, func(o forfeiture) bool { return o.ID == f.ID }); n++ {
			f.ID = fmt.Sprintf("%s:%s:%d", day, provider, n)
		}
		fb.Forfeited, changed = append(fb.Forfeited, f), true
		if len(f.Lines) > 0 {
			logger.Warn("unpaid work forfeited: failed spot checks", "id", f.ID, "usd", f.USD, "eth", f.ETH)
		}
	}
	if !changed {
		return wait, nil
	}
	return wait, writeJSONAtomic(forfeitsPath(c.data), fb)
}

// tellForfeits tells a person once of each forfeiture in force.
func (c *settleCfg) tellForfeits() {
	fb, err := readForfeits(c.data)
	if err != nil {
		logger.Error("forfeited work", "err", err)
		return
	}
	l, err := loadLedger(filepath.Join(c.data, "payouts-ledger.json"))
	if err != nil {
		return
	}
	for _, f := range fb.Forfeited {
		if len(f.Lines) > 0 && f.inForce(l) {
			c.tellOnce("forfeited:"+f.ID, fmt.Sprintf("BitLLM: a provider failed its spot checks and forfeits $%.4f and %.6f ETH of unpaid work. If that was a mistake, a person can pay it after all: see settle-forfeits.json and the README", f.USD, f.ETH))
		}
	}
}

// tellOnce is tell for one who does not hold the lock of settle-failed.json.
func (c *settleCfg) tellOnce(key, text string) {
	unlock, err := lockFile(failedPath(c.data)+".lock", syscall.LOCK_EX)
	if err != nil {
		logger.Error(text)
		return
	}
	defer unlock()
	c.tell(readFailed(c.data), key, text)
}

// restore registers what a forfeiture took as paid by hand: the failure was a
// mistake. The ledger stays as it is, so the work is never paid by settle too.
// The caller holds lockPayouts.
func (c *settleCfg) restore(id string) error {
	if err := c.recordPayouts(); err != nil {
		return err
	}
	fb, err := readForfeits(c.data)
	if err != nil {
		return err
	}
	l, err := loadLedger(filepath.Join(c.data, "payouts-ledger.json"))
	if err != nil {
		return err
	}
	i := slices.IndexFunc(fb.Forfeited, func(f forfeiture) bool { return f.ID == id })
	if i < 0 {
		return fmt.Errorf("nothing was forfeited under %s", id)
	}
	f := fb.Forfeited[i]
	if !f.inForce(l) {
		return fmt.Errorf("%s is not in force: its run was cut short, and that work is still unpaid", id)
	}
	owners, err := payoutOwners(c.data, c.node)
	if err != nil {
		return fmt.Errorf("cannot read where this provider is paid, try again later: %w", err)
	}
	who := owners[f.Provider][0]
	if who == "" {
		who = f.Owner
	}
	if !validPayTo(who) {
		return errors.New("this provider has no payout address")
	}
	unlock, err := lockJournal(c.data)
	if err != nil {
		return err
	}
	defer unlock()
	j, err := readJournal(c.data)
	if err != nil {
		return err
	}
	n := 0
	for _, part := range []struct {
		v    float64
		end  string
		unit float64
		cur  string
	}{{f.USD, "", 1e6, ""}, {f.ETH, ":eth", 1e9, curETH}} {
		units := int64(math.Floor(part.v*part.unit + 1e-6))
		if units == 0 {
			continue
		}
		pid := restoredPrefix + id + part.end
		if e, ok := j["payout:"+pid]; ok && e.Stage != "failed" {
			fmt.Printf("%s was registered before (%s %s)\n", pid, e.Stage, e.Tx)
			if e.Tx == "" {
				sayByHand(pid, e.Units, part.unit, e.To, e.Chain)
			}
			continue
		}
		if err := c.noteOwed(pid, owedPayout{Who: who, Amount: part.v, To: f.To, Chain: c.chain.Name, Settle: map[string]time.Time{}}); err != nil {
			return err
		}
		if err := startByHand(c.data, journalEntry{Kind: "payout", ID: pid, To: strings.ToLower(who), Units: units, Currency: part.cur, Chain: c.chain.Name}); err != nil {
			return err
		}
		n++
		sayByHand(pid, units, part.unit, who, c.chain.Name)
	}
	if n == 0 {
		return errors.New("nothing more to pay for it")
	}
	return nil
}

const restoredPrefix = "restored:"

// auditsWait: how long settle asks for the audit states before it pays nobody.
var auditsWait = 30 * time.Second

func fetchAudits(node string, wait time.Duration) (ad auditDoc, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	for {
		ad = auditDoc{}
		if err = fetchJSON(strings.TrimSuffix(node, "/")+"/audits", &ad); err == nil && (!ad.Enabled || ad.Peers == nil) {
			err = errors.New("the node does not report spot checks (it needs --audit)")
		}
		if err == nil {
			return ad, nil
		}
		if ctx.Err() != nil {
			return ad, err
		}
		select {
		case <-ctx.Done():
			return ad, err
		case <-time.After(min(wait, 5*time.Second)):
		}
	}
}
