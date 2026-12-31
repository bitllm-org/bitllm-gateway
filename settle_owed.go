package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The journal names a payout by its day and address, not by whose work it
// pays. settle-owed.json adds that for payouts not yet in the ledger, so a
// transfer with no known end holds back exactly the work it was for, also
// after its provider named another address, and can be written into the ledger
// when it turns out to have landed.

type owedPayout struct {
	Who    string               `json:"who"`    // as the ledger will name it
	Amount float64              `json:"amount"` // USD, or ETH for an id ending in :eth
	To     time.Time            `json:"to"`     // the statement's end
	Chain  string               `json:"chain"`
	Settle map[string]time.Time `json:"settle"` // the Ledger.Settled entries it pays for
	Tx     string               `json:"tx,omitempty"`
}

func owedPath(data string) string { return filepath.Join(data, "settle-owed.json") }

func readOwed(data string) (map[string]owedPayout, error) {
	m := map[string]owedPayout{}
	b, err := os.ReadFile(owedPath(data))
	if os.IsNotExist(err) {
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", owedPath(data), err)
	}
	if m == nil {
		m = map[string]owedPayout{}
	}
	return m, nil
}

// noted: what a payout in the journal was for. A note of another amount or
// transaction is of another try: an older version, which writes none, sent
// this one. One written by hand may be a unit off.
func noted(owed map[string]owedPayout, e journalEntry) (owedPayout, bool) {
	o, ok := owed[e.ID]
	unit := 1e6
	if strings.HasSuffix(e.ID, ":eth") {
		unit = 1e9
	}
	return o, ok && math.Abs(o.Amount*unit-float64(e.Units)) < 1.5 && (o.Tx == "" || e.Tx == "" || strings.EqualFold(o.Tx, e.Tx))
}

// noteOwed is written before a payout's first journal line.
func (c *settleCfg) noteOwed(id string, o owedPayout) error {
	m, err := readOwed(c.data)
	if err != nil {
		return err
	}
	m[id] = o
	return writeJSONAtomic(owedPath(c.data), m)
}

// owedKey is a provider's part in one currency.
func owedKey(provider string, eth bool) string {
	if eth {
		return provider + ethSuffix
	}
	return provider
}

func settledProvider(pm string) string {
	provider, _, _ := strings.Cut(pm, "\x00")
	return owedKey(provider, isETHPart(pm))
}

// isETHPart: pm is provider, model and ethSuffix. A model may be called eth.
func isETHPart(pm string) bool {
	return strings.HasSuffix(pm, ethSuffix) && strings.Count(pm, "\x00") > 1
}

// covers: the ledger entries a payout to addr settles.
func covers(st Statement, held map[string]bool, addr string, eth bool) map[string]time.Time {
	in := map[string]bool{}
	for _, l := range st.Lines {
		if l.Status == statusPaid && strings.ToLower(l.Owner) == addr && (eth && l.ETH > 0 || !eth && l.USD > 0) {
			in[owedKey(l.Provider, eth)] = !held[owedKey(l.Provider, eth)]
		}
	}
	out := map[string]time.Time{}
	for pm, t := range st.Settle {
		if in[settledProvider(pm)] {
			out[pm] = t
		}
	}
	return out
}

// heldBack: the providers' parts (owedKey) that an earlier payout may have
// paid: it has no known end, or is not in the ledger yet.
func (c *settleCfg) heldBack(j map[string]journalEntry, ledger *Ledger, owed map[string]owedPayout, st Statement) map[string]bool {
	done, held := ledger.txs(), map[string]bool{}
	for _, e := range j {
		if e.Kind != "payout" || e.Stage == "failed" || e.Tx != "" && done[strings.ToLower(e.Tx)] {
			continue
		}
		eth := strings.HasSuffix(e.ID, ":eth")
		if o, ok := noted(owed, e); ok {
			for pm := range o.Settle {
				held[settledProvider(pm)] = true
			}
			continue
		}
		// An older version sent it and did not say for whom: it may be for
		// anyone with unpaid work from before it, whatever their address now.
		logger.Error("a payout with no known end does not say whose work it was for: older work in its currency waits until a person settles it", "eth", eth)
		lines, day := st.Lines, strings.SplitN(e.ID, ":", 2)[0]
		if to, err := time.Parse(time.DateOnly, day); err == nil {
			if then, _, _, err := prepareStatement(c.data, c.specPath, c.node, to, 0); err == nil {
				lines = then.Lines
			}
		}
		for _, l := range lines {
			held[owedKey(l.Provider, eth)] = true
		}
	}
	return held
}

// without takes the held parts out of what a statement pays.
func (st *Statement) without(held map[string]bool) {
	if len(held) == 0 {
		return
	}
	name := map[string]string{}
	for _, m := range []map[string]float64{st.PayTo, st.PayToETH} {
		for who := range m {
			name[strings.ToLower(who)] = who
		}
	}
	usd, eth := map[string]float64{}, map[string]float64{}
	for _, l := range st.Lines {
		if l.Status != statusPaid {
			continue
		}
		who := name[strings.ToLower(l.Owner)]
		if l.Owner == "" {
			who = "node:" + l.Provider
		}
		if held[owedKey(l.Provider, false)] && l.USD > 0 {
			logger.Warn("payout held: an earlier one for the same work has no known end", "usd", l.USD)
		} else {
			usd[who] += l.USD
		}
		if l.ETH > 0 && !held[owedKey(l.Provider, true)] {
			eth[who] += l.ETH
		}
	}
	st.PayTo, st.PayToETH = usd, eth
}

// recordPayouts writes payouts into the ledger that were paid without getting
// there: their proof came later than their run, or the run was cut short.
// The caller holds lockPayouts.
func (c *settleCfg) recordPayouts() error {
	owed, err := readOwed(c.data)
	if err != nil || len(owed) == 0 {
		return err
	}
	j, err := readJournal(c.data)
	if err != nil {
		return err
	}
	path := filepath.Join(c.data, "payouts-ledger.json")
	l, err := loadLedger(path)
	if err != nil {
		return err
	}
	done, told, before := l.txs(), readFailed(c.data), len(owed)
	for id, o := range owed {
		e, ok := j["payout:"+id]
		tx := strings.ToLower(e.Tx)
		if !ok || e.Stage == "failed" || tx != "" && done[tx] {
			delete(owed, id) // never sent, to be paid anew, or in the ledger
			continue
		}
		if _, ok := noted(owed, e); !ok {
			continue
		}
		_, failed := told[tx]
		ch, known := chainByName(e.Chain)
		if tx == "" || failed || e.Stage != "sent" && !(known && e.Stage == "broadcast" && c.mined(ch, e.Tx)) {
			continue
		}
		run := LedgerRun{At: time.Now().UTC(), To: o.To, PayTo: map[string]float64{}, Chain: o.Chain}
		if strings.HasSuffix(id, ":eth") {
			run.PayToETH, run.TxsETH = map[string]float64{o.Who: o.Amount}, map[string]string{o.Who: e.Tx}
		} else {
			run.PayTo[o.Who], run.Txs = o.Amount, map[string]string{o.Who: e.Tx}
		}
		for pm, t := range o.Settle {
			if isETHPart(pm) == strings.HasSuffix(id, ":eth") && t.After(l.Settled[pm]) {
				l.Settled[pm] = t
			}
		}
		l.Runs = append(l.Runs, run)
		if err := writeJSONAtomic(path, l); err != nil {
			return err
		}
		done[tx] = true
		delete(owed, id)
		logger.Info("a payout of an earlier run is now in the ledger", "tx", e.Tx)
	}
	if len(owed) == before {
		return nil
	}
	return writeJSONAtomic(owedPath(c.data), owed)
}
