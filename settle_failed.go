package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// Transfers that were mined but failed on chain. They moved no money. settle
// does not send them again by itself: the same transfer would mostly fail
// again and cost gas each time. It tells a person once, who has it sent again
// or, for a refund, puts it back on the key's balance.
//
// The journal keeps such a transfer as "broadcast", as before, so any version
// of settle reads it as one that may have gone out: not paid, not to be sent.
// Whether it failed is read from the chain each time it matters.

// rpcFunc is Billing.rpc.
type rpcFunc func(ctx context.Context, url, method string, params any, out any) error

// onChain is nil only when both of the chain's RPCs show a transaction's
// receipt with this status, in the same block, deep enough on both: the
// chain's Confirmations, or the final block. No receipt, an error, a
// transaction that was replaced or still waits all mean "not known".
func onChain(rpc rpcFunc, c ChainCfg, tx, status string, final bool) error {
	if len(tx) != 66 || !strings.HasPrefix(tx, "0x") {
		return errors.New("no transaction is on record for it")
	}
	if c.RPC == "" || c.VerifyRPC == "" {
		return fmt.Errorf("%s has no second RPC to check with", c.Name)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second) // a person may wait for the answer
	defer cancel()
	block := ""
	for i, url := range []string{c.RPC, c.VerifyRPC} {
		var rc struct{ TransactionHash, Status, BlockHash, BlockNumber string }
		if err := rpc(ctx, url, "eth_getTransactionReceipt", []any{tx}, &rc); err != nil {
			return fmt.Errorf("RPC %d gives no receipt: %v", i+1, err)
		}
		if !strings.EqualFold(rc.TransactionHash, tx) || rc.BlockHash == "" {
			return fmt.Errorf("RPC %d has no receipt for it", i+1)
		}
		if rc.Status != status {
			return fmt.Errorf("RPC %d shows status %q, not %s", i+1, rc.Status, status)
		}
		at, err := hexU(rc.BlockNumber)
		if err != nil {
			return fmt.Errorf("RPC %d: cannot read the receipt's block", i+1)
		}
		if block != "" && !strings.EqualFold(block, rc.BlockHash) {
			return errors.New("the two RPCs show it in different blocks")
		}
		block = rc.BlockHash
		var head string
		if final {
			var fin struct{ Number string }
			err = rpc(ctx, url, "eth_getBlockByNumber", []any{"finalized", false}, &fin)
			head = fin.Number
		} else {
			err = rpc(ctx, url, "eth_blockNumber", []any{}, &head)
			at += c.Confirmations
		}
		if err != nil {
			return fmt.Errorf("RPC %d does not say how deep it is: %v", i+1, err)
		}
		if n, err := hexU(head); err != nil || n < at {
			return fmt.Errorf("RPC %d: its block is not final yet", i+1)
		}
	}
	return nil
}

func failedOnChain(rpc rpcFunc, c ChainCfg, tx string) error { return onChain(rpc, c, tx, "0x0", true) }

func paidOnChain(rpc rpcFunc, c ChainCfg, tx string) error { return onChain(rpc, c, tx, "0x1", false) }

// ownRPC is for settle, which has no Billing.
func ownRPC() rpcFunc { return (&Billing{client: &http.Client{Timeout: 15 * time.Second}}).rpc }

// lockPayouts keeps what is owed, sending it and the ledger together: a second
// run, or a statement committed by hand meanwhile, would work on an old ledger.
func lockPayouts(data string) (unlock func(), err error) {
	unlock, err = lockFile(filepath.Join(data, "settle-payouts.lock"), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		return nil, fmt.Errorf("another payout run is under way: %w", err)
	}
	return unlock, nil
}

func lockFile(path string, how int) (unlock func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil // closing drops the lock
}

func failedPath(data string) string { return filepath.Join(data, "settle-failed.json") }

// readFailed: the transactions known to have failed, and when a person was
// told (zero: not yet); "unknown:" before one tells of no known end, "whose:"
// before a payout that does not say whose work it was for, "started:" before
// one with no transaction, "blocked ..." before a chain where nothing can be sent. Only a note, for
// telling once and for the admin lists: nothing is paid or cancelled on it.
func readFailed(data string) map[string]time.Time {
	m := map[string]time.Time{}
	if b, err := os.ReadFile(failedPath(data)); err == nil && json.Unmarshal(b, &m) != nil || m == nil {
		return map[string]time.Time{}
	}
	return m
}

// unknownAfter: a transfer with no known end by then is told of.
const unknownAfter = time.Hour

// tellFailed tells a person, once per transaction and finding, of open refunds
// and payouts whose transfer failed on chain, or has had no known end for an
// hour. BITLLM_GW_ALERT names a program that is given the text; without it the
// log line is all.
func (c *settleCfg) tellFailed(j map[string]journalEntry, open []Refund) {
	if c.dryRun || c.sendFn != nil {
		return
	}
	unlock, err := lockFile(failedPath(c.data)+".lock", syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		return // another run is at it
	}
	defer unlock()
	isOpen := map[string]bool{}
	for _, rf := range open {
		isOpen["refund:"+rf.ID] = true
	}
	owed, err := readOwed(c.data) // before the ledger: a note goes only once the ledger has it
	if err != nil {
		logger.Error("what payouts are for", "err", err) // all else is still told
	}
	l, lerr := loadLedger(filepath.Join(c.data, "payouts-ledger.json"))
	if lerr != nil {
		logger.Error("payouts ledger", "err", lerr)
		return
	}
	done := l.txs()
	told := readFailed(c.data)
	rpc := ownRPC()
	for _, ch := range defaultChains { // also when nothing tries to send meanwhile
		if _, ok := told["blocked last:"+ch.Name]; !ok {
			continue
		}
		free, err := lockFile(filepath.Join(c.data, "settle-send.lock"), syscall.LOCK_EX|syscall.LOCK_NB)
		if err != nil {
			continue // a run is sending: its own transfer waits, that is no trouble
		}
		for try := 1; ; try++ { // one bad answer is none either
			if _, err = c.lookNonce(ch); err == nil || try == 3 {
				break
			}
			time.Sleep(min(confirmWait, 3*time.Second))
		}
		free()
		if err != nil {
			c.stillBlocked(told, ch.Name, "")
		} else {
			c.free(told, ch.Name)
		}
	}
	for k, e := range j {
		tx := strings.ToLower(e.Tx)
		if _, ok := noted(owed, e); err == nil && e.Kind == "payout" && !ok && e.Stage != "failed" && !done[tx] {
			c.tell(told, "whose:"+cmp.Or(tx, e.ID), "BitLLM: a provider payout of an older version is not in the ledger and does not say whose work it was for. Older unpaid work waits until a person settles it: see GET /admin/payouts and the README")
		}
		if _, ok := noted(owed, e); e.Stage == "intent" && (ok || e.Kind == "refund") && time.Since(e.At) > unknownAfter && (e.Kind == "payout" || isOpen[k]) {
			c.tell(told, "started:"+k+e.At.Format(time.RFC3339), "BitLLM: a "+e.Kind+" was started over an hour ago and has no transaction on record: a run was cut short, or a person is paying it by hand. It is held and nothing is sent for it: see GET /admin/"+e.Kind+"s and the README")
		}
		if e.Stage != "broadcast" || e.Kind == "refund" && !isOpen[k] || done[tx] {
			continue
		}
		ch, _ := chainByName(e.Chain)
		_, failed := told[tx]
		what := map[bool]string{true: "a provider payout", false: "a refund"}[e.Kind == "payout"]
		if failed || failedOnChain(rpc, ch, tx) == nil {
			do := "Send it again or cancel it"
			if e.Kind == "payout" {
				do = "Send it again"
			}
			c.tell(told, tx, "BitLLM: "+what+"'s transfer failed on chain, no money moved. "+do+": see GET /admin/"+e.Kind+"s")
			continue
		}
		if time.Since(e.At) > unknownAfter && paidOnChain(rpc, ch, tx) != nil {
			c.tell(told, "unknown:"+tx, "BitLLM: "+what+"'s transfer has had no known end for an hour. It is held and nothing is sent for it again: see GET /admin/"+e.Kind+"s")
		}
	}
}

// tell gives the text to a person unless told says it was given before. It is
// noted first: where no note can be written, nobody is told again and again.
func (c *settleCfg) tell(told map[string]time.Time, key, text string) {
	at, known := told[key]
	if !at.IsZero() {
		return
	}
	if !known {
		told[key] = time.Time{}
		if err := writeJSONAtomic(failedPath(c.data), told); err != nil {
			delete(told, key)
			logger.Error("cannot note what a person is to be told, will try again next run", "err", err)
			return
		}
	}
	logger.Error(text)
	if p := os.Getenv("BITLLM_GW_ALERT"); p != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := exec.CommandContext(ctx, p, text).Run(); err != nil {
			logger.Error("the alert program failed, will try again next run", "err", err)
			return
		}
	}
	told[key] = time.Now().UTC()
	if err := writeJSONAtomic(failedPath(c.data), told); err != nil {
		logger.Error("cannot note that a person was told", "err", err)
	}
}

func (b *Billing) chainNamed(name string) ChainCfg {
	if c, ok := b.chains[name]; ok {
		return c
	}
	c, _ := chainByName(name)
	return c
}

// resend sets a transfer to be sent again by the next settle run, for kind
// "refund" or "payout": one that failed on chain, or one that can no longer land
// because the transaction by took its nonce. It names the transfer, so a click
// that comes twice or late counts once. again is true when it was set already.
func (b *Billing) resend(kind, id, tx, by string) (again bool, err error) {
	dir := filepath.Dir(b.path)
	unlock, err := lockJournal(dir)
	if err != nil {
		return false, err
	}
	defer unlock()
	j, err := readJournal(dir)
	if err != nil {
		return false, err
	}
	e, ok := j[kind+":"+id]
	if !ok || e.Tx == "" || !strings.EqualFold(e.Tx, tx) {
		return false, fmt.Errorf("%s %s has no transfer %s waiting", kind, id, tx)
	}
	if kind == "refund" {
		var rf Refund
		b.mu.Lock()
		for _, x := range b.st.Refunds {
			if x.ID == id && x.PaidTx == "" {
				rf = *x
			}
		}
		b.mu.Unlock()
		if rf.ID == "" {
			return false, fmt.Errorf("refund %s is paid or cancelled", id)
		}
		if b.KeysPath != "" && !rf.ByPerson && refundHolds(b.KeysPath)(rf.Key) {
			return false, fmt.Errorf("refund %s is held: its key was ended as leaked, or with no reason on file; cancel it and refund the owner", id)
		}
	}
	switch e.Stage {
	case "failed":
		return true, nil
	case "broadcast":
	default:
		return false, fmt.Errorf("%s %s is %s: it cannot be sent again", kind, id, e.Stage)
	}
	evidence, err := b.gone(j, e, by)
	if err != nil {
		return false, fmt.Errorf("%s %s may still have paid, or may still land: %v", kind, id, err)
	}
	e.Evidence = evidence
	e.Stage, e.At = "failed", time.Now().UTC() // what settle sends (again)
	if err := appendJournal(dir, e); err != nil {
		return false, err
	}
	logger.Warn("a transfer that moved no money will be sent again", "kind", kind)
	return false, nil
}

// refundSends reads a refund's lines in the journal. again: a person had it sent
// again and no new transfer is known yet; that choice is not taken back. Once
// there is a new transfer, its own end decides. earlier: of a refund sent more
// than once, the transfers before the one the journal ends with.
func refundSends(data, id string) (again bool, earlier []journalEntry, err error) {
	b, err := os.ReadFile(journalPath(data))
	if err != nil && !os.IsNotExist(err) {
		return false, nil, err
	}
	var all []journalEntry // one per transaction, with all that its lines say
	last, retried := "", false
	for _, line := range strings.Split(string(b), "\n") {
		var e journalEntry
		if json.Unmarshal([]byte(line), &e) != nil || e.Kind != "refund" || e.ID != id {
			continue
		}
		if last = strings.ToLower(e.Tx); last == "" {
			continue
		}
		i := slices.IndexFunc(all, func(x journalEntry) bool { return strings.EqualFold(x.Tx, e.Tx) })
		if e.Stage == "failed" { // only a person's word that it be sent again names a transaction
			again, retried = true, true
		} else if e.Stage == "broadcast" && i < 0 {
			again = false
		}
		if i < 0 {
			all = append(all, e)
			continue
		}
		if e.Nonce == nil {
			e.From, e.Nonce = all[i].From, all[i].Nonce
		}
		if e.Evidence == "" {
			e.Evidence = all[i].Evidence
		}
		all[i] = e
	}
	for _, e := range all {
		if retried && !strings.EqualFold(e.Tx, last) {
			earlier = append(earlier, e)
		}
	}
	return again, earlier, nil
}

// tookNonce is the transaction that the evidence of a transfer names, or "".
func tookNonce(e journalEntry) string {
	by, _, _ := strings.Cut(strings.TrimPrefix(e.Evidence, "a person asked to cancel: "), " ")
	if len(by) != 66 || !strings.HasPrefix(by, "0x") {
		return ""
	}
	return by
}

// gone: settle's transfer e moved no money and never will. It failed on chain
// (no evidence needed, the chain keeps it), or the transaction by took its nonce.
// The caller holds lockJournal.
func (b *Billing) gone(j map[string]journalEntry, e journalEntry, by string) (evidence string, err error) {
	c := b.chainNamed(e.Chain)
	if err := failedOnChain(b.rpc, c, e.Tx); err == nil || by == "" {
		return "", err
	}
	same, evidence, err := replacedBy(b.rpc, c, e, by)
	if err != nil || !same {
		return evidence, err
	}
	// It went to the same address. Only when it is on record as having paid
	// another debt there, and did pay exactly that one, was it not for this.
	other := ""
	l, err := loadLedger(filepath.Join(filepath.Dir(b.path), "payouts-ledger.json"))
	if err != nil {
		return "", err
	}
	done := l.txs() // a payout confirmed late is in the ledger, its line stays "broadcast"
	for k, o := range j {
		if k == e.Kind+":"+e.ID || !strings.EqualFold(o.Tx, by) {
			continue
		}
		if other != "" {
			return "", fmt.Errorf("%s is on record for more than one payment", by)
		}
		other = k
		if o.Kind == "refund" { // its journal lines do not say the currency
			b.mu.Lock()
			known := false
			for _, rf := range b.st.Refunds {
				if rf.ID == o.ID && strings.EqualFold(rf.PaidTx, by) {
					o.Currency, known = rf.Currency, true
				}
			}
			b.mu.Unlock()
			if !known {
				return "", fmt.Errorf("%s is not marked paid by %s yet", k, by)
			}
		}
		paid := o.Stage == "sent" || o.Kind == "payout" && o.Stage == "broadcast" && done[strings.ToLower(by)]
		if !paid || o.Chain != e.Chain || !strings.EqualFold(o.To, e.To) {
			return "", fmt.Errorf("%s is on record for %s, which is not confirmed as paid to this address", by, k)
		}
		if err := paysFor(b.rpc, c, by, o, true); err != nil {
			return "", fmt.Errorf("%s is on record for %s: %v", by, k, err)
		}
	}
	if other == "" {
		return "", fmt.Errorf("%s went to the same address and is on record for nothing else. If it was this payment with a higher fee, record it as paid by that transaction", by)
	}
	return evidence + ", for " + other, nil
}

// txs: every transaction in the ledger, lowercase.
func (l *Ledger) txs() map[string]bool {
	done := map[string]bool{}
	for _, r := range l.Runs {
		for _, txs := range []map[string]string{r.Txs, r.TxsETH} {
			for _, tx := range txs {
				done[strings.ToLower(tx)] = true
			}
		}
	}
	return done
}

// openPayout is a payout transfer with no known good end.
type openPayout struct {
	journalEntry
	Failed bool `json:"failed_on_chain,omitempty"`
}

func (b *Billing) openPayouts() ([]openPayout, error) {
	dir := filepath.Dir(b.path)
	j, err := readJournal(dir)
	if err != nil {
		return nil, err
	}
	l, err := loadLedger(filepath.Join(dir, "payouts-ledger.json"))
	if err != nil {
		return nil, err
	}
	done := l.txs()
	told := readFailed(dir)
	out := []openPayout{}
	for _, e := range j {
		if e.Kind == "payout" && e.Stage != "failed" && (e.Tx == "" || !done[strings.ToLower(e.Tx)]) {
			_, failed := told[strings.ToLower(e.Tx)]
			out = append(out, openPayout{e, failed})
		}
	}
	return out, nil
}

func (b *Billing) failedRoutes(mux *http.ServeMux) {
	b.handRoutes(mux)
	mux.HandleFunc("GET /admin/payouts", func(w http.ResponseWriter, r *http.Request) {
		out, err := b.openPayouts()
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(out)
	})
	for _, kind := range []string{"refund", "payout"} {
		mux.HandleFunc("POST /admin/"+kind+"s/retry", func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
				http.Error(w, "Content-Type: application/json", 415)
				return
			}
			var req struct {
				ID, Tx string
				By     string `json:"replaced_by"`
			}
			if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req) != nil || req.ID == "" || req.Tx == "" {
				http.Error(w, `send {"id": "...", "tx": "0x..."}, the transfer that failed; one that was dropped needs "replaced_by": "0x...", the transaction that took its nonce`, 400)
				return
			}
			again, err := b.resend(kind, req.ID, req.Tx, strings.TrimSpace(req.By))
			switch {
			case err != nil:
				http.Error(w, err.Error(), 409)
			case again:
				fmt.Fprintln(w, "this was asked for before; nothing changed")
			default:
				fmt.Fprintln(w, "the next settle run sends it again")
			}
		})
	}
}
