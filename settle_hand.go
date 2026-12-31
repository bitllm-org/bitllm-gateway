package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Paying by hand uses settle's journal and locks: a person first registers
// what they will pay, which settle then takes as under way and leaves alone,
// and afterwards names the transaction, which both RPCs must confirm.

// settle-hand.json: "kind:id" -> when it was registered, which is also the
// time of its journal line. Only a line with that very time is by hand.
// "first:kind:id": when it was registered first.
func handPath(data string) string { return filepath.Join(data, "settle-hand.json") }

func readHand(data string) (map[string]time.Time, error) {
	m := map[string]time.Time{}
	b, err := os.ReadFile(handPath(data))
	if os.IsNotExist(err) {
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", handPath(data), err)
	}
	if m == nil {
		m = map[string]time.Time{}
	}
	return m, nil
}

// byHand: the journal's last word on e is that a person is paying it.
func byHand(hand map[string]time.Time, e journalEntry) bool {
	at, ok := hand[e.Kind+":"+e.ID]
	return ok && e.Stage == "intent" && e.Tx == "" && at.Equal(e.At)
}

// startByHand registers e. The caller holds lockJournal and has checked that
// nothing of it is under way.
func startByHand(data string, e journalEntry) error {
	hand, err := readHand(data)
	if err != nil {
		return err
	}
	e.Stage, e.Tx, e.At = "intent", "", time.Now().UTC()
	hand[e.Kind+":"+e.ID] = e.At
	if first := "first:" + e.Kind + ":" + e.ID; hand[first].IsZero() {
		hand[first] = e.At // it may be paid, undone by mistake and registered again
	}
	if err := writeJSONAtomic(handPath(data), hand); err != nil {
		return err
	}
	return appendJournal(data, e)
}

// undoByHand gives e back to settle: the person did not pay it.
func undoByHand(data, kind, id string) error {
	unlock, err := lockJournal(data)
	if err != nil {
		return err
	}
	defer unlock()
	j, err := readJournal(data)
	if err != nil {
		return err
	}
	hand, err := readHand(data)
	if err != nil {
		return err
	}
	e := j[kind+":"+id]
	if !byHand(hand, e) {
		return fmt.Errorf("%s %s is not registered as paid by hand", kind, id)
	}
	e.Stage, e.At = "failed", time.Now().UTC()
	return appendJournal(data, e)
}

// paidByHand checks that tx paid e, and gives the journal line that says so:
// either e was registered as paid by hand, or tx took the place of settle's own
// transfer (a person raised its fee in the wallet). The caller holds lockJournal.
func paidByHand(data string, rpc rpcFunc, c ChainCfg, j map[string]journalEntry, e journalEntry, tx string) (journalEntry, error) {
	e, err := checkPaidByHand(data, rpc, c, j, e, tx)
	if err != nil {
		return journalEntry{}, err
	}
	e.Stage, e.Tx, e.At = "sent", tx, time.Now().UTC()
	return e, nil
}

func checkPaidByHand(data string, rpc rpcFunc, c ChainCfg, j map[string]journalEntry, e journalEntry, tx string) (none journalEntry, err error) {
	hand, err := readHand(data)
	if err != nil {
		return none, err
	}
	registered := byHand(hand, e)
	if !registered && e.Stage != "broadcast" {
		return none, fmt.Errorf("not registered as paid by hand: register it before paying, so that settle does not send it too")
	}
	l, err := loadLedger(filepath.Join(data, "payouts-ledger.json"))
	if err != nil {
		return none, err
	}
	used := l.txs()[strings.ToLower(tx)]
	for _, o := range j {
		used = used || strings.EqualFold(o.Tx, tx)
	}
	if used {
		return none, fmt.Errorf("%s is on record for something else", tx)
	}
	if !registered {
		same, evidence, err := replacedBy(rpc, c, e, tx)
		if err != nil {
			return none, err
		}
		if !same {
			return none, fmt.Errorf("%s took the place of the transfer but did not pay this address", tx)
		}
		// A payment to this address that a person has under way may be what it was.
		for k, o := range j {
			if k != e.Kind+":"+e.ID && o.Stage == "intent" && (o.Chain == c.Name || o.Chain == "") && strings.EqualFold(o.To, e.To) {
				return none, fmt.Errorf("%s %s to the same address is under way: settle that one first", o.Kind, o.ID)
			}
		}
		e.Evidence = evidence
	}
	if failedOnChain(rpc, c, tx) == nil {
		return none, fmt.Errorf("%s failed on chain, it paid nothing", tx)
	}
	if err := paidOnChain(rpc, c, tx); err != nil {
		return none, fmt.Errorf("%s is not confirmed by both RPCs, try again later: %v", tx, err)
	}
	if err := paysFor(rpc, c, tx, e, !registered); err != nil {
		return none, err
	}
	if !registered {
		return e, nil
	}
	if k, err := standsFor(rpc, c, j, tx); err != nil {
		return none, err
	} else if k != "" {
		return none, fmt.Errorf("%s took the place of settle's transfer for %s and pays exactly that: record it there, and name the transaction that paid %s %s, or undo this one if there is none", tx, k, e.Kind, e.ID)
	}
	at, err := minedAt(rpc, c, tx)
	if err != nil {
		return none, fmt.Errorf("cannot read when %s was mined, try again later: %v", tx, err)
	}
	first := hand["first:"+e.Kind+":"+e.ID]
	if first.IsZero() { // a registration without it: the journal has its time too
		first = e.At
	}
	if at.Before(first.Add(-10 * time.Minute)) {
		return none, fmt.Errorf("%s is older than the registration: it paid something else", tx)
	}
	return e, nil
}

// standsFor: the open transfer of settle whose nonce tx took and whose exact
// amount it sends to that address, "" if none: its fee was raised, most likely.
func standsFor(rpc rpcFunc, c ChainCfg, j map[string]journalEntry, tx string) (string, error) {
	open := map[string]journalEntry{}
	for k, o := range j {
		if o.Stage == "broadcast" && o.Nonce != nil && o.Chain == c.Name {
			open[k] = o
		}
	}
	if len(open) == 0 {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	for _, url := range []string{c.RPC, c.VerifyRPC} {
		var t struct{ Hash, From, Nonce string }
		if err := rpc(ctx, url, "eth_getTransactionByHash", []any{tx}, &t); err != nil {
			return "", fmt.Errorf("cannot read %s, try again later: %v", tx, err)
		}
		n, err := hexU(t.Nonce)
		if err != nil || !strings.EqualFold(t.Hash, tx) {
			return "", fmt.Errorf("cannot read the nonce of %s, try again later", tx)
		}
		for k, o := range open {
			if *o.Nonce != n || !strings.EqualFold(o.From, t.From) {
				continue
			}
			if err := paysFor(rpc, c, tx, o, true); err == nil {
				return k, nil
			} else if !errors.Is(err, errPaysOther) {
				return "", err // not known
			}
		}
	}
	return "", nil
}

var errPaysOther = errors.New("does not send the amount to the address this is for (in one plain transfer, the right currency and chain)")

// paysFor: the transaction itself sends e's amount to e's address, as a plain
// ETH transfer or a transfer of the chain's USDC. The caller knows it succeeded.
// exact: not more either, as when only the fee of settle's transfer was raised.
func paysFor(rpc rpcFunc, c ChainCfg, tx string, e journalEntry, exact bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	got := new(big.Int)
	want := big.NewInt(e.Units)
	for _, url := range []string{c.RPC, c.VerifyRPC} {
		got.SetInt64(0)
		if e.Currency == curETH {
			var t ethTx
			if err := rpc(ctx, url, "eth_getTransactionByHash", []any{tx}, &t); err != nil {
				return fmt.Errorf("cannot read %s, try again later: %v", tx, err)
			}
			if !strings.EqualFold(t.Hash, tx) {
				return fmt.Errorf("an RPC does not show %s, try again later", tx)
			}
			if strings.EqualFold(t.To, e.To) {
				got.Div(hexBig(t.Value), big.NewInt(1e9))
			}
		} else {
			var rc struct {
				TransactionHash string
				Logs            []logEntry
			}
			if err := rpc(ctx, url, "eth_getTransactionReceipt", []any{tx}, &rc); err != nil {
				return fmt.Errorf("cannot read %s, try again later: %v", tx, err)
			}
			if !strings.EqualFold(rc.TransactionHash, tx) {
				return fmt.Errorf("an RPC has no receipt of %s, try again later", tx)
			}
			topic := "0x000000000000000000000000" + strings.ToLower(strings.TrimPrefix(e.To, "0x"))
			for _, l := range rc.Logs {
				if strings.EqualFold(l.Address, c.Token) && isTransferTo(l, topic) {
					got.Add(got, hexBig(l.Data))
				}
			}
		}
		if d := got.Cmp(want); d < 0 || exact && d != 0 {
			return fmt.Errorf("%s %w", tx, errPaysOther)
		}
	}
	return nil
}

// minedAt is the earlier of the times that both RPCs give: one alone cannot
// make a transfer look newer than it is.
func minedAt(rpc rpcFunc, c ChainCfg, tx string) (at time.Time, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	for _, url := range []string{c.RPC, c.VerifyRPC} {
		var rc struct{ BlockNumber string }
		if err := rpc(ctx, url, "eth_getTransactionReceipt", []any{tx}, &rc); err != nil {
			return time.Time{}, err
		}
		var blk struct{ Timestamp string }
		if err := rpc(ctx, url, "eth_getBlockByNumber", []any{rc.BlockNumber, false}, &blk); err != nil {
			return time.Time{}, err
		}
		n, err := hexU(blk.Timestamp)
		if err != nil {
			return time.Time{}, err
		}
		if t := time.Unix(int64(n), 0); at.IsZero() || t.Before(at) {
			at = t
		}
	}
	return at, nil
}

// RefundByHand registers an open refund as one a person will pay.
func (b *Billing) RefundByHand(id string) (*Refund, error) {
	dir := filepath.Dir(b.path)
	unlock, err := lockJournal(dir)
	if err != nil {
		return nil, err
	}
	defer unlock()
	j, err := readJournal(dir)
	if err != nil {
		return nil, err
	}
	var rf Refund
	b.mu.Lock()
	for _, x := range b.st.Refunds {
		if x.ID == id && x.PaidTx == "" {
			rf = *x
		}
	}
	b.mu.Unlock()
	if rf.ID == "" {
		return nil, fmt.Errorf("no open refund %s", id)
	}
	if e, ok := j["refund:"+id]; ok && e.Stage != "failed" {
		return nil, fmt.Errorf("refund %s is under way (%s %s): do not pay it", id, e.Stage, e.Tx)
	}
	if b.KeysPath != "" && !rf.ByPerson && refundHolds(b.KeysPath)(rf.Key) {
		return nil, fmt.Errorf("refund %s is held: its key was ended as leaked, or with no reason on file; cancel it and refund the owner", id)
	}
	return &rf, startByHand(dir, journalEntry{Kind: "refund", ID: id, To: rf.Address, Units: rf.Units, Currency: rf.Currency, Chain: rf.Chain})
}

func (b *Billing) handRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /admin/refunds/hand", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			http.Error(w, "Content-Type: application/json", 415)
			return
		}
		var req struct {
			ID      string
			Undo    bool
			NotSent bool `json:"not_sent"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req) != nil || req.ID == "" {
			http.Error(w, `send {"id": "..."}, or with "undo": true, "not_sent": true if you did not pay it`, 400)
			return
		}
		if req.Undo {
			if !req.NotSent {
				http.Error(w, `settle would pay it again. Only if nobody sent it: {"id": "...", "undo": true, "not_sent": true}`, 409)
				return
			}
			if err := undoByHand(filepath.Dir(b.path), "refund", req.ID); err != nil {
				http.Error(w, err.Error(), 409)
				return
			}
			fmt.Fprintln(w, "settle pays it again")
			return
		}
		rf, err := b.RefundByHand(req.ID)
		if err != nil {
			http.Error(w, err.Error(), 409)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(struct {
			*Refund
			Note string `json:"note"`
		}{rf, "send exactly units (micro-USDC, or gwei with currency ETH) to address in one plain transfer from an ordinary wallet; ETH from a contract wallet or an exchange cannot be confirmed"})
	})
}

// payoutByHand registers what the statement owes an address as paid by hand
// and says what to send. The caller holds lockPayouts.
func (c *settleCfg) payoutByHand(addr string, to time.Time) error {
	addr = strings.ToLower(strings.TrimSpace(addr))
	if to.After(time.Now()) {
		return errors.New("-to is in the future: work done until then would count as paid")
	}
	if !validPayTo(addr) {
		return errors.New("-hand needs the payout address")
	}
	if err := c.recordPayouts(); err != nil {
		return err
	}
	st, ledger, _, err := prepareStatement(c.data, c.specPath, c.node, to, auditsWait)
	if err != nil {
		return err
	}
	if st.auditsErr != nil {
		return fmt.Errorf("cannot read the audit states, try again later: %w", st.auditsErr)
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
	owed, err := readOwed(c.data)
	if err != nil {
		return err
	}
	unsettled := unrecordedPayouts(j, ledger, owed, to)
	held := c.heldBack(j, ledger, owed, st)
	st.without(held)
	n := 0
	for _, part := range []struct {
		pay  map[string]float64
		end  string
		unit float64
		cur  string
	}{{st.PayTo, "", 1e6, ""}, {st.PayToETH, ":eth", 1e9, curETH}} {
		for who, v := range part.pay {
			units := int64(math.Floor(v * part.unit))
			if strings.ToLower(who) != addr || units == 0 {
				continue
			}
			id := to.Format(time.DateOnly) + ":" + addr + part.end
			if tx := unsettled[addr+part.end]; tx != "" {
				return fmt.Errorf("an earlier payout to this address is not settled (%s): do not pay it", tx)
			}
			if e, ok := j["payout:"+id]; ok && e.Stage != "failed" {
				return fmt.Errorf("a payout to this address is under way or was made today (%s %s): do not pay it", e.Stage, e.Tx)
			}
			if err := c.noteOwed(id, owedPayout{Who: who, Amount: v, To: to, Chain: c.chain.Name, Settle: covers(st, held, addr, part.end != "")}); err != nil {
				return err
			}
			if err := startByHand(c.data, journalEntry{Kind: "payout", ID: id, To: addr, Units: units, Currency: part.cur, Chain: c.chain.Name}); err != nil {
				return err
			}
			n++
			sayByHand(id, units, part.unit, who, c.chain.Name)
		}
	}
	if n == 0 {
		return errors.New("nothing to pay to this address")
	}
	return nil
}

// sayByHand tells a person what to send for a payout they registered.
func sayByHand(id string, units int64, unit float64, who, chain string) {
	fmt.Printf("registered %s\n  send %.*f %s to %s on %s, then: payouts -paid %s -tx 0x...\n  in one plain transfer from an ordinary wallet: ETH from a contract wallet or an exchange cannot be confirmed\n  not paying it: payouts -undo %s -not-sent\n",
		id, int(math.Log10(unit)), float64(units)/unit, map[bool]string{true: "ETH", false: "USDC"}[unit == 1e9], who, chain, id, id)
}

// payoutPaid notes the transaction of a payout made by hand and writes it
// into the ledger. The caller holds lockPayouts.
func (c *settleCfg) payoutPaid(id, tx string) error {
	tx = strings.TrimSpace(tx)
	unlock, err := lockJournal(c.data)
	if err != nil {
		return err
	}
	defer unlock()
	j, err := readJournal(c.data)
	if err != nil {
		return err
	}
	e := j["payout:"+id]
	if e.Stage == "sent" && tx != "" && strings.EqualFold(e.Tx, tx) {
		return c.recordPayouts() // cut short last time
	}
	ch, ok := chainByName(e.Chain)
	if !ok {
		return fmt.Errorf("no payout %s", id)
	}
	paid, err := paidByHand(c.data, ownRPC(), ch, j, e, tx)
	if err != nil {
		return err
	}
	if e.Stage == "broadcast" { // the note names the transfer that was replaced
		owed, err := readOwed(c.data)
		if err != nil {
			return err
		}
		o, ok := noted(owed, e)
		if !ok {
			if o, ok = noted(owed, paid); !ok { // cut short last time
				return fmt.Errorf("payout %s does not say whose work it was for", id)
			}
		}
		o.Tx = tx
		if err := c.noteOwed(id, o); err != nil {
			return err
		}
	}
	if err := appendJournal(c.data, paid); err != nil {
		return err
	}
	return c.recordPayouts()
}

// once is a flag that may be given one time: of "-hand A -hand B" only B
// would be registered.
type once struct {
	v     string
	given bool
}

func (o *once) String() string { return o.v }

func (o *once) Set(v string) error {
	if o.given {
		return errors.New("given twice")
	}
	if o.v, o.given = strings.TrimSpace(v), true; o.v == "" {
		return errors.New("empty")
	}
	return nil
}

// handFlags are payouts' flags for paying by hand.
type handFlags struct {
	hand, paid, tx, undo, restore once
	chain                         *string
	notSent                       *bool
}

func addHandFlags(fs *flag.FlagSet) *handFlags {
	h := &handFlags{
		chain:   fs.String("chain", "ethereum", "chain you pay on, for -hand"),
		notSent: fs.Bool("not-sent", false, "with -undo: nobody sent it, settle may pay it"),
	}
	fs.Var(&h.hand, "hand", "before paying this `address` by hand: register it, so that settle does not pay it too")
	fs.Var(&h.paid, "paid", "after paying by hand: the `id` -hand gave; with -tx")
	fs.Var(&h.tx, "tx", "the `transaction` that paid it")
	fs.Var(&h.undo, "undo", "the `id` -hand gave, if nobody sent it; with -not-sent")
	fs.Var(&h.restore, "restore", "pay after all what a provider forfeited by mistake: the `id` in settle-forfeits.json; registers it as -hand does")
	return h
}

// run does what the flags ask for; false = none was given.
func (h *handFlags) run(data, specPath, node string, to time.Time) (bool, error) {
	n := 0
	for _, o := range []once{h.hand, h.paid, h.undo, h.restore} {
		if o.given {
			n++
		}
	}
	if n == 0 && !h.tx.given && !*h.notSent {
		return false, nil
	}
	if n != 1 || h.tx.given != h.paid.given {
		return true, errors.New("give one of -hand ADDRESS, -restore ID, -paid ID -tx 0x..., -undo ID -not-sent")
	}
	if h.undo.given && !*h.notSent {
		return true, errors.New("settle would pay it again: add -not-sent, only if nobody sent it")
	}
	ch, ok := chainByName(*h.chain)
	if !ok {
		return true, fmt.Errorf("unknown chain %q", *h.chain)
	}
	unlock, err := lockPayouts(data)
	if err != nil {
		return true, err
	}
	defer unlock()
	c := &settleCfg{data: data, specPath: specPath, node: node, chain: ch}
	switch {
	case h.restore.v != "":
		return true, c.restore(h.restore.v)
	case h.hand.v != "":
		return true, c.payoutByHand(h.hand.v, to)
	case h.paid.v != "":
		return true, c.payoutPaid(h.paid.v, h.tx.v)
	}
	return true, undoByHand(data, "payout", h.undo.v)
}
