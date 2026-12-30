package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// settle pays out from the pool wallet with no person involved: refunds
// buyers asked for, and providers' weekly statements. It signs USDC
// transfers with Foundry's cast from the wallet's 12 words, and keeps a
// journal so that a crash between sending and recording never sends twice.
// Without gas it sends nothing.

type settleCfg struct {
	data, specPath, node, admin, adminToken string
	mnemonic, cast                          string
	chain                                   ChainCfg
	dryRun                                  bool
	minPayout                               float64
	minPayoutETH                            float64
	maxRefundGwei                           float64
	skip                                    map[string]bool                                                                // owner addresses paid to themselves: settled, not sent
	sendFn                                  func(chain ChainCfg, addr string, units int64, eth bool) (string, bool, error) // tests replace it
	walletFn                                func(chain ChainCfg) (usdc, gwei int64, err error)                             // tests replace it
	signed                                  *uint64                                                                        // the nonce of the transfer onSign is told of
	onSign                                  func(tx string) error                                                          // told the hash before a transfer goes out; an error stops it
	stuck                                   map[string]error                                                               // chains where an earlier transfer holds up the next
	gasFn                                   func(chain ChainCfg) (gwei float64, err error)                                 // tests replace it
}

// wallet reads what the pool wallet holds on a chain: micro-USDC and gwei.
func (c *settleCfg) wallet(chain ChainCfg) (usdc, gwei int64, err error) {
	if c.walletFn != nil {
		return c.walletFn(chain)
	}
	if c.sendFn != nil {
		return math.MaxInt64 / 4, math.MaxInt64 / 4, nil // tests with fake sends
	}
	out, err := exec.Command(c.cast, "balance", "--rpc-url", chain.RPC, c.walletAddress()).Output()
	if err != nil {
		return 0, 0, fmt.Errorf("cannot read the wallet's ETH: %v", err)
	}
	wei, ok := new(big.Int).SetString(strings.TrimSpace(string(out)), 10)
	if !ok {
		return 0, 0, fmt.Errorf("cannot read the wallet's ETH: %q", out)
	}
	out, err = exec.Command(c.cast, "call", chain.Token, "balanceOf(address)(uint256)", c.walletAddress(), "--rpc-url", chain.RPC).Output()
	f := strings.Fields(string(out))
	if err != nil || len(f) == 0 {
		return 0, 0, fmt.Errorf("cannot read the wallet's USDC: %v", err)
	}
	u, err := strconv.ParseInt(f[0], 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("cannot read the wallet's USDC: %q", out)
	}
	return u, new(big.Int).Div(wei, big.NewInt(1e9)).Int64(), nil
}

// heldForBuyers is what the pool wallet holds that is buyers' money, from
// the gateway's billing.json: unspent balances, refunds not yet paid,
// transfers waiting for the second RPC or for a person. Payouts and gas may
// only come from the rest.
func (c *settleCfg) heldForBuyers() (usdc, gwei int64, err error) {
	var st billingState
	b, err := os.ReadFile(filepath.Join(c.data, "billing.json"))
	if os.IsNotExist(err) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return 0, 0, err
	}
	for _, v := range st.Balances {
		usdc += max(v, 0)
	}
	for _, v := range st.ETH {
		gwei += max(v, 0)
	}
	add := func(currency string, units int64) {
		if currency == curETH {
			gwei += units
		} else {
			usdc += units
		}
	}
	for _, r := range st.Refunds {
		if r.PaidTx == "" {
			add(r.Currency, r.Units)
		}
	}
	for _, u := range st.Unmatched {
		add(u.Currency, u.Units)
	}
	for _, p := range st.Pending {
		if v := hexBig(p.Log.Data); p.Log.Address == curETH {
			gwei += new(big.Int).Div(v, big.NewInt(1e9)).Int64()
		} else {
			usdc += v.Int64()
		}
	}
	return usdc, gwei, nil
}

// poolOwn is what payouts may spend: the wallet less buyers' money, in
// micro-USDC and gwei. Negative means the pool is short.
func (c *settleCfg) poolOwn(chain ChainCfg) (usdc, gwei int64, err error) {
	wu, we, err := c.wallet(chain)
	if err != nil {
		return 0, 0, err
	}
	bu, be, err := c.heldForBuyers()
	if err != nil {
		return 0, 0, err
	}
	if chain.EthUSDFeed == "" {
		be = 0 // ETH is taken, held and given back only where there is a price for it
	}
	return wu - bu, we - be, nil
}

type journalEntry struct {
	Kind     string    `json:"kind"`  // refund | payout
	ID       string    `json:"id"`    // refund id, or run-to:address
	To       string    `json:"to"`    // address
	Units    int64     `json:"units"` // micro-USDC, or gwei with Currency ETH
	Currency string    `json:"currency,omitempty"`
	Chain    string    `json:"chain"`
	Stage    string    `json:"stage"` // intent | sent
	Tx       string    `json:"tx,omitempty"`
	At       time.Time `json:"at"`
	// Of a transfer that settle signed: the wallet and its nonce, by which it
	// can be shown later that the transfer can no longer land.
	From  string  `json:"from,omitempty"`
	Nonce *uint64 `json:"nonce,omitempty"`
	// Evidence: what a person's decision about the transfer was based on.
	Evidence string `json:"evidence,omitempty"`
}

func journalPath(data string) string { return filepath.Join(data, "settle-journal.jsonl") }

func readJournal(data string) (map[string]journalEntry, error) {
	f, err := os.Open(journalPath(data))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]journalEntry{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	last := map[string]journalEntry{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var e journalEntry
		if json.Unmarshal(sc.Bytes(), &e) == nil {
			last[e.Kind+":"+e.ID] = e
		} else if len(sc.Bytes()) > 0 {
			logger.Error("settle journal: a line cannot be read; look at it before paying anything by hand", "bytes", len(sc.Bytes()))
		}
	}
	return last, sc.Err()
}

func appendJournal(data string, e journalEntry) error {
	f, err := os.OpenFile(journalPath(data), os.O_APPEND|os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	b, _ := json.Marshal(e)
	b = append(b, '\n')
	// After a line cut short (full disk, power loss) start a new one, or this
	// one could not be read either and the transfer would look never started.
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if n := st.Size(); n > 0 {
		end := make([]byte, 1)
		if _, err := f.ReadAt(end, n-1); err != nil {
			return err
		}
		if end[0] != '\n' {
			b = append([]byte{'\n'}, b...)
		}
	}
	if _, err := f.Write(b); err != nil {
		return err
	}
	return f.Sync()
}

// noteBroadcast writes the line of a transfer that is about to go out.
func (c *settleCfg) noteBroadcast(e journalEntry) error {
	if c.signed != nil {
		e.From, e.Nonce = c.walletAddress(), c.signed
	}
	return appendJournal(c.data, e)
}

// lockJournal keeps "is this refund still to be sent" and the journal line
// that starts it together, against CancelRefund in the gateway.
func lockJournal(data string) (unlock func(), err error) {
	return lockFile(journalPath(data)+".lock", syscall.LOCK_EX)
}

// startRefund writes the intent line if the refund is still to be sent. The
// run's list may be minutes old: each transfer waits for its receipt, and
// meanwhile a key can be reported leaked or a refund cancelled or paid by hand.
func (c *settleCfg) startRefund(id string) (bool, error) {
	unlock, err := lockJournal(c.data)
	if err != nil {
		return false, err
	}
	defer unlock()
	var open []Refund
	if err := c.adminDo("GET", "/admin/refunds", nil, &open); err != nil {
		return false, err
	}
	for _, rf := range open {
		if rf.ID == id && !rf.Held && rf.Sending == "" {
			return true, appendJournal(c.data, journalEntry{Kind: "refund", ID: rf.ID, To: rf.Address, Units: rf.Units, Chain: rf.Chain, Stage: "intent", At: time.Now().UTC()})
		}
	}
	return false, nil
}

// gasOK: enough native coin on the chain to send a few transfers.
func (c *settleCfg) gasOK() (bool, string) { return c.gasOn(c.chain) }

func (c *settleCfg) gasOn(chain ChainCfg) (bool, string) {
	if c.sendFn != nil {
		return true, "" // tests
	}
	_, own, err := c.poolOwn(chain)
	if err != nil {
		c.unread(chain)
		return false, err.Error()
	}
	gwei, err := c.gasPrice(chain)
	if err != nil {
		c.unread(chain)
		return false, "cannot read the gas price: " + err.Error()
	}
	c.unblock(chain.Name + " (reading the wallet)")
	// Gas is paid from the pool's own ETH, never from buyers' ETH.
	if need := max(0.00002, 3*transferGas*gwei/1e9); float64(own)/1e9 < need { // a few transfers
		return false, fmt.Sprintf("the pool wallet has %.6f ETH of its own on %s (beyond buyers' ETH) and needs %.6f: add a little for gas", float64(own)/1e9, chain.Name, need)
	}
	return true, ""
}

const transferGas = 65_000 // a USDC transfer

func (c *settleCfg) gasPrice(chain ChainCfg) (gwei float64, err error) {
	out, err := exec.Command(c.cast, "gas-price", "--rpc-url", chain.RPC).Output()
	if err != nil {
		return 0, err
	}
	wei, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	return wei / 1e9, err
}

// refundGasOK: refunds may be small and a buyer can ask for many, so they
// wait for cheap gas; the hourly run tries again.
// A refund paid its own gas at rf.MaxGasGwei: while gas costs more it waits
// too, for a week at most, so the pool does not pay the difference.
func (c *settleCfg) refundGasOK(chain ChainCfg, rf Refund) (bool, string) {
	if ok, why := c.gasOn(chain); !ok {
		return ok, why
	}
	limit := c.maxRefundGwei
	if rf.MaxGasGwei > 0 && time.Since(rf.Asked) < refundGasWait && (limit <= 0 || rf.MaxGasGwei < limit) {
		limit = rf.MaxGasGwei
	}
	if limit <= 0 {
		return true, ""
	}
	gwei, err := c.gasNow(chain)
	if err != nil || gwei > limit {
		return false, fmt.Sprintf("gas is %.3f gwei on %s, above the %.3f this refund allows (%v)", gwei, chain.Name, limit, err)
	}
	return true, ""
}

// gasNow: the gas price in gwei (tests set gasFn).
func (c *settleCfg) gasNow(chain ChainCfg) (float64, error) {
	if c.gasFn != nil {
		return c.gasFn(chain)
	}
	if c.sendFn != nil {
		return 0, nil
	}
	return c.gasPrice(chain)
}

func (c *settleCfg) walletAddress() string {
	b, _ := os.ReadFile(filepath.Join(filepath.Dir(c.mnemonic), "address"))
	return strings.TrimSpace(string(b))
}

// sendGasUSDC: the gas limit of a USDC transfer. USDC's code is fixed, so a
// recipient cannot make it cost more; this only bounds the worst case.
const sendGasUSDC = 100_000

// send broadcasts a transfer of units of the chain's USDC to addr and
// waits for it to be mined. It returns broadcast=false when nothing left
// this machine (safe to try again), and the tx hash as soon as it did.
// The words are read by cast from the file, never logged.
// With eth, units are gwei of plain ETH instead.
//
// It signs first (cast mktx) and only then publishes, so the hash is known
// before anything goes out. A failure while signing sent nothing; any
// failure from publish on is left to a person: the node may have taken the
// transaction, and signing a new one would pay twice. (Publishing the same
// signed transaction again is always safe: it carries its nonce.)
func (c *settleCfg) send(chain ChainCfg, addr string, units int64, eth bool) (tx string, broadcast bool, err error) {
	// One transfer at a time, whichever run it is of: two would take the same
	// nonce, and only one of them could land.
	unlock, err := lockFile(filepath.Join(c.data, "settle-send.lock"), syscall.LOCK_EX)
	if err != nil {
		return "", false, err
	}
	defer unlock()
	nonce, err := c.nonce(chain)
	if err != nil {
		return "", false, err // nothing sent
	}
	args := []string{"mktx", chain.Token, "transfer(address,uint256)(bool)", addr, strconv.FormatInt(units, 10),
		"--gas-limit", strconv.Itoa(sendGasUSDC)}
	if eth {
		// A fixed limit: without it cast estimates against the recipient's
		// code, and a contract that burns gas in receive() would make the
		// pool pay millions of gas for one refund or payout. A plain
		// transfer needs 21000; a contract that needs more just fails.
		args = []string{"mktx", addr, "--value", strconv.FormatInt(units, 10) + "000000000", "--gas-limit", strconv.Itoa(refundGasETH)}
	}
	args = append(args, "--nonce", strconv.FormatUint(nonce, 10), "--mnemonic", c.mnemonic, "--rpc-url", chain.RPC)
	var stderr bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), castWait)
	defer cancel()
	mk := exec.CommandContext(ctx, c.cast, args...)
	mk.Stderr = &stderr
	out, err := mk.Output()
	raw := strings.TrimSpace(string(out))
	if err != nil || !strings.HasPrefix(raw, "0x") {
		return "", false, fmt.Errorf("cast mktx: %v: %s", err, strings.TrimSpace(stderr.String())) // nothing sent
	}
	h, err := exec.Command(c.cast, "keccak", raw).Output()
	tx = strings.TrimSpace(string(h))
	if err != nil || !strings.HasPrefix(tx, "0x") || len(tx) != 66 {
		return "", false, fmt.Errorf("cast keccak: %v", err) // nothing sent
	}
	c.signed = &nonce
	if c.onSign != nil {
		if err := c.onSign(tx); err != nil {
			return "", false, fmt.Errorf("cannot note the transfer: %w", err) // nothing sent
		}
	}
	// Publishing the same signed transfer again is safe. Without a node that has
	// it the run stops on this chain, or the rest would end up unknown as well.
	for try := 1; ; try++ {
		stderr.Reset()
		pctx, pcancel := context.WithTimeout(context.Background(), castWait)
		pub := exec.CommandContext(pctx, c.cast, "publish", raw, "--rpc-url", chain.RPC, "--async")
		pub.Stderr = &stderr
		out, err = pub.Output()
		pcancel()
		got := strings.TrimSpace(string(out))
		if err == nil && strings.EqualFold(got, tx) || c.knownTx(chain, tx) {
			c.unblock(chain.Name + " (publishing)")
			break
		}
		if try == 3 {
			err = fmt.Errorf("publish %s: %v %q: %s; it may have gone out, a person must check (never sign a new one for it)", tx, err, got, strings.TrimSpace(stderr.String()))
			c.block(chain.Name, " (publishing)", err)
			return tx, true, err
		}
		time.Sleep(min(confirmWait, 5*time.Second))
	}
	// Some transfers never land: dropped, or the fee is too low. Then this run
	// stops waiting, and the next transfer goes out once nonce finds the way free.
	rctx, rcancel := context.WithTimeout(context.Background(), receiptWait)
	defer rcancel()
	rc := exec.CommandContext(rctx, c.cast, "receipt", tx, "status", "--rpc-url", chain.RPC, "--confirmations", "1")
	st, err := rc.Output()
	if err != nil {
		return tx, true, fmt.Errorf("sent %s, no receipt yet: %v", tx, err)
	}
	if !okStatus(string(st)) {
		return tx, true, fmt.Errorf("transfer %s failed on chain (status %s)", tx, strings.TrimSpace(string(st)))
	}
	// Mined, so the next transfer can go out. It counts as paid once the
	// second RPC shows it too; if that takes longer, a later run finds it.
	for rpc, end := ownRPC(), time.Now().Add(confirmWait); ; time.Sleep(min(confirmWait, 5*time.Second)) {
		if err = paidOnChain(rpc, chain, tx); err == nil {
			return tx, true, nil
		}
		if time.Now().After(end) {
			return tx, true, fmt.Errorf("sent %s, not confirmed by both RPCs yet: %v", tx, err)
		}
	}
}

// castWait: how long signing or publishing may take; receiptWait: how long a
// run waits for a transfer to be mined.
var castWait, receiptWait = 2 * time.Minute, 10 * time.Minute

// nonce of the next transfer. It errs while an earlier transfer still waits to
// be mined (this one could not land before it, and with the same nonce would
// push it out or be refused), or while the RPCs disagree. After a transfer was
// dropped its nonce is free again: should both land, only one can.
func (c *settleCfg) nonce(chain ChainCfg) (uint64, error) {
	if err := c.stuck[chain.Name]; err != nil {
		return 0, err
	}
	for end := time.Now().Add(confirmWait); ; time.Sleep(min(confirmWait, 5*time.Second)) {
		n, err := c.lookNonce(chain)
		if err == nil {
			c.unblock(chain.Name)
			return n, nil
		}
		if time.Now().After(end) {
			c.block(chain.Name, "", err)
			return 0, err
		}
	}
}

// lookNonce: the wallet's next nonce if every RPC says the same, with nothing waiting.
func (c *settleCfg) lookNonce(chain ChainCfg) (uint64, error) {
	rpc, who := ownRPC(), c.walletAddress()
	var seen []uint64
	for i, url := range []string{chain.RPC, chain.VerifyRPC} {
		for _, tag := range []string{"latest", "pending"} {
			if url == "" {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			var h string
			err := rpc(ctx, url, "eth_getTransactionCount", []any{who, tag}, &h)
			cancel()
			if err != nil {
				return 0, fmt.Errorf("RPC %d does not give the wallet's nonce: %v", i+1, err)
			}
			n, err := hexU(h)
			if err != nil {
				return 0, fmt.Errorf("RPC %d: cannot read the wallet's nonce", i+1)
			}
			seen = append(seen, n)
		}
	}
	for _, n := range seen {
		if n != seen[0] {
			return 0, fmt.Errorf("an earlier transfer on %s still waits to be mined, or the RPCs disagree (nonces %v)", chain.Name, seen)
		}
	}
	return seen[0], nil
}

// knownTx: a node of the chain has the transaction.
func (c *settleCfg) knownTx(chain ChainCfg, tx string) bool {
	rpc := ownRPC()
	for _, url := range []string{chain.RPC, chain.VerifyRPC} {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		var t struct{ Hash string }
		err := rpc(ctx, url, "eth_getTransactionByHash", []any{tx}, &t)
		cancel()
		if err == nil && strings.EqualFold(t.Hash, tx) {
			return true
		}
	}
	return false
}

// block: this run sends nothing more on the chain.
func (c *settleCfg) block(chain, what string, why error) {
	if c.stuck == nil {
		c.stuck = map[string]error{}
	}
	c.stuck[chain] = why
	c.note(chain, what)
}

// unread: the wallet or the gas price could not be read, so one payment waits.
// The others of this run still try.
func (c *settleCfg) unread(chain ChainCfg) {
	what := " (reading the wallet)"
	if _, err := c.lookNonce(chain); err != nil {
		what = "" // the same trouble, looked at again every hour
	}
	c.note(chain.Name, what)
}

func (c *settleCfg) note(chain, what string) {
	if c.dryRun {
		return
	}
	unlock, err := lockFile(failedPath(c.data)+".lock", syscall.LOCK_EX)
	if err != nil {
		return
	}
	defer unlock()
	c.stillBlocked(readFailed(c.data), chain, what)
}

// stillBlocked notes that nothing can be sent on the chain now; what tells
// apart what is broken. A person is told once when that has been so for an hour.
// The caller holds the lock
// of settle-failed.json. A last time long ago was another matter: runs look
// every hour while it lasts.
func (c *settleCfg) stillBlocked(told map[string]time.Time, chain, what string) {
	key := chain + what
	now := time.Now().UTC()
	if last := told["blocked last:"+key]; now.Sub(last) > 3*unknownAfter {
		delete(told, "blocked told:"+key)
		told["blocked since:"+key] = now
	}
	told["blocked last:"+key] = now
	if err := writeJSONAtomic(failedPath(c.data), told); err != nil {
		logger.Error("cannot note that a chain is blocked", "err", err)
		return
	}
	if now.Sub(told["blocked since:"+key]) > unknownAfter {
		c.tell(told, "blocked told:"+key, "BitLLM: nothing can be sent on "+chain+" for over an hour, refunds and payouts there wait: an earlier transfer is not mined yet, or an RPC does not answer. See the log of settle and the README")
	}
}

func (c *settleCfg) unblock(key string) {
	if _, ok := readFailed(c.data)["blocked last:"+key]; !ok {
		return
	}
	unlock, err := lockFile(failedPath(c.data)+".lock", syscall.LOCK_EX)
	if err != nil {
		return
	}
	defer unlock()
	c.free(readFailed(c.data), key)
}

func (c *settleCfg) free(told map[string]time.Time, key string) {
	for _, k := range []string{"since:", "last:", "told:"} {
		delete(told, "blocked "+k+key)
	}
	if err := writeJSONAtomic(failedPath(c.data), told); err != nil {
		logger.Error("cannot note that a chain is free again", "err", err)
	}
}

// confirmWait: how long a run waits for a mined transfer to be confirmed.
var confirmWait = 4 * time.Minute

// payoutsWait: how long a payout run waits for another holder of its lock.
var payoutsWait = 2 * time.Minute

func (c *settleCfg) transfer(chain ChainCfg, addr string, units int64, eth bool) (string, bool, error) {
	if c.sendFn != nil {
		return c.sendFn(chain, addr, units, eth)
	}
	return c.send(chain, addr, units, eth)
}

func (c *settleCfg) adminDo(method, path string, body any, v any) error {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.admin+path, rd)
	req.Header.Set("X-Admin-Token", c.adminToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("%s %s: %d %s", method, path, resp.StatusCode, b)
	}
	if v != nil {
		return json.NewDecoder(resp.Body).Decode(v)
	}
	return nil
}

// gasNeedGwei: ETH to keep for a few transfers at today's gas price.
func (c *settleCfg) gasNeedGwei(chain ChainCfg) int64 {
	if c.sendFn != nil && c.walletFn == nil {
		return 0 // tests with fake sends
	}
	gwei := 0.0
	if c.sendFn == nil {
		var err error
		if gwei, err = c.gasPrice(chain); err != nil {
			gwei = 50 // cannot read it: assume dear
		}
	}
	return int64(max(20_000, 3*transferGas*gwei))
}

// unrecordedPayouts: payouts of earlier days that may have gone out (the
// journal has more than "failed" for them) but are in no ledger run, as
// address (with ":eth" for ETH) -> tx. A crash between sending and writing
// the ledger leaves one; paying that address again would pay it twice.
// One in settle-owed.json is left out: heldBack holds just the work it is for.
func unrecordedPayouts(j map[string]journalEntry, ledger *Ledger, owed map[string]owedPayout, to time.Time) map[string]string {
	recorded := ledger.txs()
	today := to.Format(time.DateOnly) + ":"
	out := map[string]string{}
	for k, e := range j {
		id, isPayout := strings.CutPrefix(k, "payout:")
		if !isPayout || e.Stage == "failed" || strings.HasPrefix(id, today) || (e.Tx != "" && recorded[strings.ToLower(e.Tx)]) {
			continue
		}
		if _, ok := noted(owed, e); ok {
			continue
		}
		_, rest, _ := strings.Cut(id, ":") // date:addr[:eth]
		out[rest] = cmp.Or(e.Tx, "(no tx recorded: "+e.Stage+")")
	}
	return out
}

// settleRefunds pays every refund the gateway has set aside.
func settleRefunds(c *settleCfg) error {
	var open []Refund
	if err := c.adminDo("GET", "/admin/refunds", nil, &open); err != nil {
		return err
	}
	j, err := readJournal(c.data)
	if err != nil {
		return err
	}
	c.tellFailed(j, open) // first: a transfer below can take long
	told := readFailed(c.data)
	var late error // paid, but the gateway could not note it yet
	for _, rf := range open {
		chain, ok := chainByName(rf.Chain)
		if !ok {
			logger.Error("refund on an unknown chain", "id", rf.ID, "chain", rf.Chain)
			continue
		}
		key := "refund:" + rf.ID
		if e, seen := j[key]; seen && e.Stage != "failed" {
			if e.Stage == "sent" { // sent before, not marked: just mark it
				if err := c.adminDo("POST", "/admin/refunds/paid", map[string]string{"id": rf.ID, "tx": e.Tx}, nil); err != nil {
					late = err // the next run marks it
				}
				continue
			}
			if _, ok := told[strings.ToLower(e.Tx)]; ok && e.Stage == "broadcast" {
				logger.Info("a refund that failed on chain waits for a person")
				continue
			}
			if e.Stage == "broadcast" && c.mined(chain, e.Tx) {
				appendJournal(c.data, journalEntry{Kind: "refund", ID: rf.ID, To: rf.Address, Units: rf.Units, Chain: rf.Chain, Stage: "sent", Tx: e.Tx, At: time.Now().UTC()})
				c.adminDo("POST", "/admin/refunds/paid", map[string]string{"id": rf.ID, "tx": e.Tx}, nil)
				continue
			}
			// it may or may not have gone out: never resend
			logger.Error("refund in flight with no confirmed result; not resending", "id", rf.ID, "stage", e.Stage, "tx", e.Tx)
			continue
		}
		if rf.Held {
			logger.Warn("refund held: its key was ended as leaked, or with no reason on file; a person must cancel it and refund the owner", "id", rf.ID, "key", rf.Key)
			continue
		}
		if ok, why := c.refundGasOK(chain, rf); !ok && !c.dryRun {
			logger.Warn("refund waits for gas", "id", rf.ID, "why", why)
			continue
		}
		if c.dryRun {
			logger.Info("dry run: would refund", "id", rf.ID, "currency", rf.Currency, "units", rf.Units, "to", rf.Address, "chain", rf.Chain)
			continue
		}
		if ok, err := c.startRefund(rf.ID); err != nil {
			return err
		} else if !ok {
			logger.Warn("refund changed since this run began, not sent", "id", rf.ID)
			continue
		}
		c.onSign = func(tx string) error {
			return c.noteBroadcast(journalEntry{Kind: "refund", ID: rf.ID, To: rf.Address, Units: rf.Units, Currency: rf.Currency, Chain: rf.Chain, Stage: "broadcast", Tx: tx, At: time.Now().UTC()})
		}
		tx, out, err := c.transfer(chain, rf.Address, rf.Units, rf.Currency == curETH)
		if !out {
			appendJournal(c.data, journalEntry{Kind: "refund", ID: rf.ID, Stage: "failed", At: time.Now().UTC()})
			logger.Error("refund not sent, will retry", "id", rf.ID, "err", err)
			continue
		}
		if err != nil {
			if c.sendFn != nil { // send has noted it itself
				c.onSign(tx)
			}
			logger.Error("refund sent, result unknown", "id", rf.ID, "tx", tx, "err", err)
			continue
		}
		appendJournal(c.data, journalEntry{Kind: "refund", ID: rf.ID, To: rf.Address, Units: rf.Units, Chain: rf.Chain, Stage: "sent", Tx: tx, At: time.Now().UTC()})
		if err := c.adminDo("POST", "/admin/refunds/paid", map[string]string{"id": rf.ID, "tx": tx}, nil); err != nil {
			late = err
			continue
		}
		logger.Info("refund paid", "id", rf.ID, "currency", rf.Currency, "units", rf.Units, "to", rf.Address, "tx", tx)
	}
	return late
}

// mined: both RPCs show that a transaction succeeded.
func (c *settleCfg) mined(chain ChainCfg, tx string) bool {
	return c.sendFn == nil && paidOnChain(ownRPC(), chain, tx) == nil
}

// okStatus reads a receipt status as cast prints it ("true", "1" or "0x1").
func okStatus(s string) bool {
	s = strings.TrimSpace(s)
	return s == "true" || s == "1" || s == "0x1" || strings.HasPrefix(s, "1 ")
}

func chainByName(name string) (ChainCfg, bool) {
	for _, c := range defaultChains {
		if c.Name == name {
			return c, true
		}
	}
	return ChainCfg{}, false
}

// settlePayouts pays this week's statement: every claimed owner owed at
// least minPayout gets one USDC transfer; the ledger then records it, with
// the transaction, so it is never paid twice. Unclaimed nodes and small
// amounts stay unsettled and carry over.
func settlePayouts(c *settleCfg, to time.Time) error {
	unlock, err := lockPayouts(c.data)
	for end := time.Now().Add(payoutsWait); err != nil && time.Now().Before(end); unlock, err = lockPayouts(c.data) {
		time.Sleep(200 * time.Millisecond) // the hourly run holds it for a moment
	}
	if err != nil {
		return err
	}
	defer unlock()
	if !c.dryRun {
		if err := c.recordPayouts(); err != nil {
			return err
		}
	}
	st, ledger, ledgerPath, err := prepareStatement(c.data, c.specPath, c.node, to, auditsWait)
	if err != nil {
		if _, bad := readForfeits(c.data); bad != nil && !c.dryRun {
			c.tellForfeitsUnreadable()
		}
		return err
	}
	if st.auditsErr != nil {
		if !c.dryRun {
			c.tellOnce("no audits:"+to.Format(time.DateOnly), "BitLLM: this week's payouts wait: the pool's node does not say which providers failed spot checks. Once it answers, start the payouts again")
		}
		return fmt.Errorf("no payouts: cannot read the audit states: %w", st.auditsErr)
	}
	j, err := readJournal(c.data)
	if err != nil {
		return err
	}
	run := LedgerRun{At: time.Now().UTC(), To: to, PayTo: map[string]float64{}, Chain: c.chain.Name, Txs: map[string]string{}}
	paidOwner := map[string]bool{}
	owedNow, err := readOwed(c.data)
	if err != nil {
		return err
	}
	unsettled := unrecordedPayouts(j, ledger, owedNow, to)
	held := c.heldBack(j, ledger, owedNow, st)
	st.without(held)
	recorded := ledger.txs()
	var ownUSDC, ownGwei int64
	if !c.dryRun {
		if ownUSDC, ownGwei, err = c.poolOwn(c.chain); err != nil {
			return err
		}
		ownGwei -= c.gasNeedGwei(c.chain) // what payouts leave for gas
	}
	for who, usd := range st.PayTo {
		addr := strings.ToLower(who)
		switch {
		case strings.HasPrefix(who, "node:"):
			logger.Info("payout held: node has no payout address yet", "node", strings.TrimPrefix(who, "node:"), "usd", usd)
			continue
		case c.skip[addr]:
			paidOwner[addr] = true // the pool's own hardware: settled, nothing to send
			run.PayTo[who] = usd
			continue
		case usd < c.minPayout:
			logger.Info("payout carried over: below the minimum", "to", who, "usd", usd)
			continue
		}
		units := int64(math.Floor(usd * 1e6))
		id := to.Format(time.DateOnly) + ":" + addr
		if tx := unsettled[addr]; tx != "" {
			logger.Error("an earlier payout to this address is in the journal but not the ledger; not paying again until a person reconciles it", "to", who, "tx", tx)
			continue
		}
		if e, seen := j["payout:"+id]; seen && e.Stage != "failed" {
			if _, ok := noted(owedNow, e); ok || e.Tx != "" && recorded[strings.ToLower(e.Tx)] {
				logger.Warn("payout waits for the next run: one for other work went to this address today", "currency", "usdc")
				continue
			}
			if e.Units != units {
				// A rerun the same day with a different statement: what went
				// out is not what is owed now. Marking it settled would drop
				// the difference for good.
				logger.Error("payout already made today for another amount; a person must reconcile", "to", who, "sent_units", e.Units, "owed_units", units, "tx", e.Tx)
				continue
			}
			if e.Stage == "sent" || (e.Stage == "broadcast" && c.mined(c.chain, e.Tx)) {
				paidOwner[addr], run.PayTo[who], run.Txs[who] = true, usd, e.Tx
			} else {
				logger.Error("payout in flight with no confirmed result; not resending", "to", who, "stage", e.Stage, "tx", e.Tx)
			}
			continue
		}
		if c.dryRun {
			logger.Info("dry run: would pay", "to", who, "usd", usd, "chain", c.chain.Name)
			continue
		}
		if units > ownUSDC {
			logger.Error("payout waits: the pool wallet's USDC beyond buyers' balances does not cover it", "to", who, "usd", usd, "own_usd", float64(ownUSDC)/1e6)
			continue
		}
		note := owedPayout{Who: who, Amount: usd, To: to, Chain: c.chain.Name, Settle: covers(st, held, addr, false)}
		if err := c.noteOwed(id, note); err != nil {
			return err
		}
		if err := appendJournal(c.data, journalEntry{Kind: "payout", ID: id, To: addr, Units: units, Chain: c.chain.Name, Stage: "intent", At: time.Now().UTC()}); err != nil {
			return err
		}
		ownUSDC -= units
		c.onSign = func(tx string) error {
			note.Tx = tx
			if err := c.noteOwed(id, note); err != nil {
				return err
			}
			return c.noteBroadcast(journalEntry{Kind: "payout", ID: id, To: addr, Units: units, Chain: c.chain.Name, Stage: "broadcast", Tx: tx, At: time.Now().UTC()})
		}
		tx, out, err := c.transfer(c.chain, addr, units, false)
		if !out {
			appendJournal(c.data, journalEntry{Kind: "payout", ID: id, Stage: "failed", At: time.Now().UTC()})
			logger.Error("payout not sent, will retry", "to", who, "err", err)
			continue
		}
		if err != nil {
			if c.sendFn != nil {
				c.onSign(tx)
			}
			logger.Error("payout sent, result unknown", "to", who, "tx", tx, "err", err)
			continue
		}
		appendJournal(c.data, journalEntry{Kind: "payout", ID: id, To: addr, Units: units, Chain: c.chain.Name, Stage: "sent", Tx: tx, At: time.Now().UTC()})
		paidOwner[addr], run.PayTo[who], run.Txs[who] = true, usd, tx
		logger.Info("payout sent", "to", who, "usd", usd, "tx", tx)
	}
	paidETH := c.payETH(st, to, j, &run, unsettled, held, owedNow, recorded, ownGwei)
	if c.dryRun {
		return nil
	}
	// Settle a provider's work only when what it was owed reached its owner
	// (or the owner is the pool itself). Unclaimed nodes, amounts carried
	// over and failed transfers stay unsettled and come back next time.
	owner, owed, owedETH := map[string]string{}, map[string]bool{}, map[string]bool{}
	for _, l := range st.Lines {
		if l.Owner != "" {
			owner[l.Provider] = strings.ToLower(l.Owner)
		}
		if l.Status == statusPaid && l.USD > 0 {
			owed[l.Provider] = true
		}
		if l.Status == statusPaid && l.ETH > 0 {
			owedETH[l.Provider] = true
		}
	}
	wait, err := c.forfeit(st, ledger, held, run.At)
	if err != nil {
		return err
	}
	for pm, t := range st.Settle {
		provider, _, _ := strings.Cut(pm, "\x00")
		if wait[provider] || held[settledProvider(pm)] {
			continue
		}
		if strings.HasSuffix(pm, ethSuffix) {
			if owedETH[provider] && !paidETH[owner[provider]] {
				continue
			}
		} else if owed[provider] && !paidOwner[owner[provider]] {
			continue
		}
		if t.After(ledger.Settled[pm]) {
			ledger.Settled[pm] = t
		}
	}
	ledger.Runs = append(ledger.Runs, run)
	if err := writeJSONAtomic(ledgerPath, ledger); err != nil {
		return err
	}
	c.tellForfeits()
	return nil
}

func settleCmd(args []string) error {
	fs := flag.NewFlagSet("settle", flag.ExitOnError)
	c := &settleCfg{skip: map[string]bool{}}
	fs.StringVar(&c.data, "data", defaultDataDir(), "gateway data directory")
	fs.StringVar(&c.specPath, "spec", "pool.json", "pool spec")
	fs.StringVar(&c.node, "node", env("BITLLM_GW_UPSTREAM", "http://127.0.0.1:7778"), "the pool's own node")
	fs.StringVar(&c.admin, "admin", "http://127.0.0.1:8896", "the gateway's admin listener")
	fs.StringVar(&c.mnemonic, "wallet", filepath.Join(os.Getenv("HOME"), ".config/bitllm/pool-wallet/account.words"), "the pool wallet's 12 words (address in the same directory)")
	fs.StringVar(&c.cast, "cast", "cast", "Foundry cast binary")
	chainName := fs.String("chain", "ethereum", "chain for provider payouts")
	refunds := fs.Bool("refunds", false, "pay refunds buyers asked for")
	payouts := fs.Bool("payouts", false, "pay providers' statements")
	fs.BoolVar(&c.dryRun, "dry-run", false, "log what would be sent, send nothing")
	fs.Float64Var(&c.minPayout, "min-payout", 1, "smallest payout in USD; less carries over")
	fs.Float64Var(&c.minPayoutETH, "min-payout-eth", 0.0005, "smallest payout in ETH (work buyers paid in ETH); less carries over")
	fs.Float64Var(&c.maxRefundGwei, "max-refund-gwei", 2, "refunds wait while gas costs more than this; 0 = never wait")
	skip := fs.String("skip", "", "comma-separated owner addresses that are the pool's own (settled, not sent)")
	fs.Parse(args)
	c.adminToken = os.Getenv("BITLLM_GW_ADMIN_TOKEN")
	for _, a := range strings.Split(*skip, ",") {
		if a = strings.ToLower(strings.TrimSpace(a)); a != "" {
			c.skip[a] = true
		}
	}
	ch, ok := chainByName(*chainName)
	if !ok {
		return fmt.Errorf("unknown chain %q", *chainName)
	}
	if v := os.Getenv("BITLLM_GW_SETTLE_RPC"); v != "" { // a local fork, for testing
		ch.RPC = v
		for i := range defaultChains {
			defaultChains[i].RPC, defaultChains[i].VerifyRPC = v, v
		}
	}
	c.chain = ch
	var failed error // of the refunds: the payouts do not wait for them
	if *refunds {    // each looks at the gas on its own chain
		if !c.dryRun {
			if unlock, err := lockPayouts(c.data); err == nil {
				if err := c.recordPayouts(); err != nil {
					logger.Error("payouts not written into the ledger", "err", err)
				}
				if err := c.noteFailures(); err != nil {
					logger.Warn("cannot note failed spot checks, next run looks again", "err", err)
				}
				c.tellForfeits()
				unlock()
			}
		}
		failed = settleRefunds(c)
	}
	if *payouts {
		if ok, why := c.gasOK(); !ok && !c.dryRun {
			logger.Warn("settle: paying nobody", "why", why)
			c.dryRun = true
		}
		return errors.Join(failed, settlePayouts(c, time.Now().UTC().Truncate(24*time.Hour)))
	}
	return failed
}

// servePayouts publishes every settled statement: what each address was
// paid and the transaction, so anyone can check them on chain.
func (g *Gateway) servePayouts(w http.ResponseWriter, r *http.Request) {
	l, err := loadLedger(filepath.Join(filepath.Dir(g.workPath), "payouts-ledger.json"))
	if err != nil {
		apiError(w, r, http.StatusInternalServerError, "upstream", "ledger unreadable")
		return
	}
	runs := l.Runs
	if runs == nil {
		runs = []LedgerRun{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"runs": runs,
		"note": "Every provider payout of this pool, with its transaction. Payouts to the pool's own hardware are settled without a transfer."})
}

// payETH pays the ETH part of a statement, as settlePayouts pays the USDC
// part, with its own journal entries (id ...:eth). It returns the owners
// whose ETH reached them, or who are the pool itself.
func (c *settleCfg) payETH(st Statement, to time.Time, j map[string]journalEntry, run *LedgerRun, unsettled map[string]string, held map[string]bool, owedNow map[string]owedPayout, recorded map[string]bool, own int64) map[string]bool {
	paid := map[string]bool{}
	for who, eth := range st.PayToETH {
		addr := strings.ToLower(who)
		switch {
		case strings.HasPrefix(who, "node:"):
			logger.Info("ETH payout held: node has no payout address yet", "node", strings.TrimPrefix(who, "node:"), "eth", eth)
			continue
		case c.skip[addr]:
			paid[addr] = true
			continue
		case eth < c.minPayoutETH:
			logger.Info("ETH payout carried over: below the minimum", "to", who, "eth", eth)
			continue
		}
		units := int64(math.Floor(eth * 1e9))
		id := to.Format(time.DateOnly) + ":" + addr + ":eth"
		if tx := unsettled[addr+":eth"]; tx != "" {
			logger.Error("an earlier ETH payout to this address is in the journal but not the ledger; not paying again until a person reconciles it", "to", who, "tx", tx)
			continue
		}
		record := func(tx string) {
			paid[addr] = true
			if run.PayToETH == nil {
				run.PayToETH, run.TxsETH = map[string]float64{}, map[string]string{}
			}
			run.PayToETH[who], run.TxsETH[who] = eth, tx
		}
		if e, seen := j["payout:"+id]; seen && e.Stage != "failed" {
			if _, ok := noted(owedNow, e); ok || e.Tx != "" && recorded[strings.ToLower(e.Tx)] {
				logger.Warn("payout waits for the next run: one for other work went to this address today", "currency", "eth")
				continue
			}
			if e.Units != units {
				logger.Error("ETH payout already made today for another amount; a person must reconcile", "to", who, "sent_gwei", e.Units, "owed_gwei", units, "tx", e.Tx)
				continue
			}
			if e.Stage == "sent" || (e.Stage == "broadcast" && c.mined(c.chain, e.Tx)) {
				record(e.Tx)
			} else {
				logger.Error("ETH payout in flight with no confirmed result; not resending", "to", who, "stage", e.Stage, "tx", e.Tx)
			}
			continue
		}
		if c.dryRun {
			logger.Info("dry run: would pay", "to", who, "eth", eth, "chain", c.chain.Name)
			continue
		}
		entry := func(stage, tx string) journalEntry {
			return journalEntry{Kind: "payout", ID: id, To: addr, Units: units, Currency: curETH, Chain: c.chain.Name, Stage: stage, Tx: tx, At: time.Now().UTC()}
		}
		if units > own {
			logger.Error("ETH payout waits: the pool wallet's ETH beyond buyers' balances and gas does not cover it", "to", who, "eth", eth, "own_eth", float64(own)/1e9)
			continue
		}
		note := owedPayout{Who: who, Amount: eth, To: to, Chain: c.chain.Name, Settle: covers(st, held, addr, true)}
		if err := c.noteOwed(id, note); err != nil {
			logger.Error("ETH payout waits: cannot note what it is for", "err", err)
			continue
		}
		if appendJournal(c.data, entry("intent", "")) != nil {
			continue
		}
		own -= units
		c.onSign = func(tx string) error {
			note.Tx = tx
			if err := c.noteOwed(id, note); err != nil {
				return err
			}
			return c.noteBroadcast(entry("broadcast", tx))
		}
		tx, out, err := c.transfer(c.chain, addr, units, true)
		switch {
		case !out:
			appendJournal(c.data, journalEntry{Kind: "payout", ID: id, Stage: "failed", At: time.Now().UTC()})
			logger.Error("ETH payout not sent, will retry", "to", who, "err", err)
		case err != nil:
			if c.sendFn != nil {
				c.onSign(tx)
			}
			logger.Error("ETH payout sent, result unknown", "to", who, "tx", tx, "err", err)
		default:
			appendJournal(c.data, entry("sent", tx))
			record(tx)
			logger.Info("ETH payout sent", "to", who, "eth", eth, "tx", tx)
		}
	}
	return paid
}
