package main

import (
	"cmp"
	"context"
	"encoding/hex"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strings"
	"time"
)

// ETH as a second currency. A buyer pays an ETH invoice with a plain transfer
// (any wallet, any exchange) and holds an ETH balance; the pool never turns
// it into dollars. Prices stay in USD per million tokens: each request is
// charged in ETH at the Chainlink ETH/USD price of that moment, recorded in
// the work log, and the provider is paid that ETH. Whoever holds ETH bears its
// price: the buyer while it sits in the balance, the provider until payday.
// ETH amounts are kept in gwei (1e-9 ETH).

const (
	curETH        = "ETH"
	minGwei       = 200_000       // 0.0002 ETH: smaller transfers are dust, no record
	ethStep       = 100_000       // invoice amounts are whole 0.0001 ETH plus a tail
	ethTailUnit   = 10            // the tail counts in 10 gwei (8 decimals, what exchanges send)
	ethPriceStale = 3 * time.Hour // Chainlink updates at least hourly
	ethScanBlocks = 20            // blocks per round; each is fetched whole
	feedSelector  = "0xfeaf968c"  // latestRoundData()
	ethPriceMin   = 50.0          // outside these the feed is not believed
	ethPriceMax   = 1_000_000.0
	ethPriceAgree = 0.02 // the two RPCs' prices must agree this closely
)

// ethUSD is the current ETH price in USD; ok is false when there is none
// fresh enough, and then ETH can neither pay nor be invoiced.
func (b *Billing) ethUSD() (float64, bool) {
	if b == nil {
		return 0, false
	}
	b.priceMu.Lock()
	defer b.priceMu.Unlock()
	return b.ethPrice, b.ethPrice > 0 && b.now().Sub(b.ethPriceAt) < ethPriceStale
}

// SetETHPrice is for tests and the price watcher.
func (b *Billing) SetETHPrice(usd float64, at time.Time) {
	b.priceMu.Lock()
	b.ethPrice, b.ethPriceAt = usd, at
	b.priceMu.Unlock()
}

// ethChain is the chain ETH is taken on: the one with a price feed.
func (b *Billing) ethChain() (ChainCfg, bool) {
	for _, c := range b.chains {
		if c.EthUSDFeed != "" {
			return c, true
		}
	}
	return ChainCfg{}, false
}

func (b *Billing) readFeed(ctx context.Context, rpc, feed string) (float64, time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var out string
	if err := b.rpc(ctx, rpc, "eth_call", []any{map[string]string{"to": feed, "data": feedSelector}, "latest"}, &out); err != nil {
		return 0, time.Time{}, err
	}
	raw, err := hex.DecodeString(strings.TrimPrefix(out, "0x"))
	if err != nil || len(raw) < 160 {
		return 0, time.Time{}, fmt.Errorf("bad feed answer %.80q", out)
	}
	ans := new(big.Int).SetBytes(raw[32:64])
	upd := new(big.Int).SetBytes(raw[96:128])
	if raw[32]&0x80 != 0 || !ans.IsInt64() || !upd.IsInt64() {
		return 0, time.Time{}, fmt.Errorf("bad feed answer")
	}
	p := float64(ans.Int64()) / 1e8
	if p < ethPriceMin || p > ethPriceMax {
		return 0, time.Time{}, fmt.Errorf("feed price %g out of range", p)
	}
	return p, time.Unix(upd.Int64(), 0), nil
}

// refreshPrice reads the feed through both RPCs; they must agree.
func (b *Billing) refreshPrice(ctx context.Context, c ChainCfg) {
	p, at, err := b.readFeed(ctx, c.RPC, c.EthUSDFeed)
	if err == nil && c.VerifyRPC != "" {
		var p2 float64
		if p2, _, err = b.readFeed(ctx, c.VerifyRPC, c.EthUSDFeed); err == nil && math.Abs(p2-p)/p > ethPriceAgree {
			err = fmt.Errorf("RPCs disagree on the ETH price: %g vs %g", p, p2)
		}
	}
	if err != nil {
		logger.Warn("no ETH price", "err", err)
		return
	}
	b.SetETHPrice(p, at)
}

// gweiToMicros is what gwei of ETH is worth in micro-USD at price p.
func gweiToMicros(g int64, p float64) int64 { return int64(math.Floor(float64(g) * p / 1e3)) }

// microsToGwei is how much ETH (gwei) buys micro-USD at price p, rounded up.
func microsToGwei(m int64, p float64) int64 { return int64(math.Ceil(float64(m) * 1e3 / p)) }

func fmtETH(gwei int64) string { return fmt.Sprintf("%d.%09d", gwei/1e9, gwei%1e9) }

// valueLocked is a key's whole balance in micro-USD: USDC plus ETH at the
// current price (ETH counts for nothing without a price).
func (b *Billing) valueLocked(key string) int64 {
	v := b.st.Balances[key]
	if g := b.st.ETH[key]; g > 0 {
		if p, ok := b.ethUSD(); ok {
			v += gweiToMicros(g, p)
		}
	}
	return v
}

// --- watching plain ETH transfers to the pool address ---

type ethTx struct {
	Hash        string `json:"hash"`
	From        string `json:"from"`
	To          string `json:"to"`
	Value       string `json:"value"`
	BlockNumber string `json:"blockNumber"`
	// For ETH that arrived inside a contract call: the pool's balance
	// before and after the block, which the second RPC must also show.
	Bal0, Bal1 string `json:"-"`
}

// asLog stores a transfer in the pending list, which holds log entries.
func (t ethTx) asLog() logEntry {
	return logEntry{Address: curETH, BlockNumber: t.BlockNumber, TxHash: t.Hash, LogIndex: "eth", Topics: []string{t.From, t.Bal0, t.Bal1}, Data: t.Value}
}

const internalPrefix = "internal:" // id of ETH that arrived inside a contract call: internal:<block>

// balanceAt is the pool's ETH balance (wei) after block n.
func (b *Billing) balanceAt(ctx context.Context, rpc string, n uint64) (*big.Int, error) {
	var h string
	if err := b.rpc(ctx, rpc, "eth_getBalance", []any{b.address, fmt.Sprintf("0x%x", n)}, &h); err != nil {
		return nil, err
	}
	v, ok := new(big.Int).SetString(strings.TrimPrefix(h, "0x"), 16)
	if !ok {
		return nil, fmt.Errorf("bad balance %q", h)
	}
	return v, nil
}

func hexBig(s string) *big.Int {
	v, ok := new(big.Int).SetString(strings.TrimPrefix(s, "0x"), 16)
	if !ok {
		return new(big.Int)
	}
	return v
}

// explained is how the pool's ETH balance moved in a block through what the
// block shows: transactions to and from the pool (by their receipts) and
// validator withdrawals to it. What the balance moved beyond that arrived
// inside contract calls: a Safe, a smart account, an exchange's batch.
func (b *Billing) explained(ctx context.Context, rpc string, txs []ethTx, withdrawals []struct{ Address, Amount string }) (*big.Int, error) {
	sum := new(big.Int)
	for _, t := range txs {
		in, out := strings.EqualFold(t.To, b.address), strings.EqualFold(t.From, b.address)
		if !in && !out {
			continue
		}
		var rc struct{ Status, GasUsed, EffectiveGasPrice string }
		if err := b.rpc(ctx, rpc, "eth_getTransactionReceipt", []any{t.Hash}, &rc); err != nil || rc.Status == "" {
			return nil, fmt.Errorf("receipt %s: %v", t.Hash, err)
		}
		v := hexBig(t.Value)
		if rc.Status == "0x1" {
			if in {
				sum.Add(sum, v)
			}
			if out {
				sum.Sub(sum, v)
			}
		}
		if out {
			sum.Sub(sum, new(big.Int).Mul(hexBig(rc.GasUsed), hexBig(rc.EffectiveGasPrice)))
		}
	}
	for _, w := range withdrawals {
		if strings.EqualFold(w.Address, b.address) {
			sum.Add(sum, new(big.Int).Mul(hexBig(w.Amount), big.NewInt(1e9)))
		}
	}
	return sum, nil
}

func (b *Billing) ethConfirmed(ctx context.Context, c ChainCfg, t ethTx) bool {
	url := cmp.Or(c.VerifyRPC, c.RPC) // with one RPC, that one must say it succeeded
	if c.VerifyRPC == "" && strings.HasPrefix(t.Hash, internalPrefix) {
		return true
	}
	if strings.HasPrefix(t.Hash, internalPrefix) { // the second RPC must show the same balances
		n, err := hexU(t.BlockNumber)
		var headHex string
		if err != nil || n == 0 || b.rpc(ctx, c.VerifyRPC, "eth_blockNumber", []any{}, &headHex) != nil {
			return false
		}
		head, err := hexU(headHex)
		if err != nil || head < n+c.Confirmations {
			return false
		}
		// The second RPC works it out again on its own: the balances, and
		// what the block's transactions and withdrawals explain. One RPC
		// inventing a transaction cannot turn into credit.
		var blk *ethBlock
		if b.rpc(ctx, c.VerifyRPC, "eth_getBlockByNumber", []any{fmt.Sprintf("0x%x", n), true}, &blk) != nil || blk == nil {
			return false
		}
		b0, e0 := b.balanceAt(ctx, c.VerifyRPC, n-1)
		b1, e1 := b.balanceAt(ctx, c.VerifyRPC, n)
		if e0 != nil || e1 != nil || b0.Cmp(hexBig(t.Bal0)) != 0 || b1.Cmp(hexBig(t.Bal1)) != 0 {
			return false
		}
		exp, err := b.explained(ctx, c.VerifyRPC, blk.Transactions, blk.Withdrawals)
		if err != nil {
			return false
		}
		in := new(big.Int).Sub(new(big.Int).Sub(b1, b0), exp)
		return in.Cmp(hexBig(t.Value)) == 0
	}
	var rcpt struct {
		Status      string `json:"status"`
		BlockNumber string `json:"blockNumber"`
	}
	var tx ethTx
	if b.rpc(ctx, url, "eth_getTransactionReceipt", []any{t.Hash}, &rcpt) != nil || rcpt.Status != "0x1" ||
		b.rpc(ctx, url, "eth_getTransactionByHash", []any{t.Hash}, &tx) != nil {
		return false
	}
	blk, e1 := hexU(rcpt.BlockNumber)
	want, e2 := hexU(t.BlockNumber)
	var headHex string
	if e1 != nil || e2 != nil || blk != want || b.rpc(ctx, url, "eth_blockNumber", []any{}, &headHex) != nil {
		return false
	}
	head, err := hexU(headHex)
	return err == nil && head >= blk+c.Confirmations && strings.EqualFold(tx.To, t.To) && strings.EqualFold(tx.Value, t.Value)
}

// inChain: both RPCs have the block of tx's receipt in their chain now, so the
// receipt is not left over from a block that was replaced.
func (b *Billing) inChain(ctx context.Context, c ChainCfg, tx string) bool {
	for _, url := range []string{c.RPC, c.VerifyRPC} {
		var rc struct{ BlockHash, BlockNumber string }
		var blk struct{ Hash string }
		if b.rpc(ctx, url, "eth_getTransactionReceipt", []any{tx}, &rc) != nil || rc.BlockHash == "" ||
			b.rpc(ctx, url, "eth_getBlockByNumber", []any{rc.BlockNumber, false}, &blk) != nil || !strings.EqualFold(blk.Hash, rc.BlockHash) {
			return false
		}
	}
	return true
}

type ethBlock struct {
	Transactions []ethTx                            `json:"transactions"`
	Withdrawals  []struct{ Address, Amount string } `json:"withdrawals"`
}

// scanETH reads whole blocks past the cursor for transfers of ETH to the pool
// address. A block an RPC cannot give stops the round there, so nothing is
// skipped. ETH sent from inside a contract (a Safe, a smart account, an
// exchange's batch) leaves no transaction to the pool; it is found by the
// pool's balance moving more than the block's transactions explain.
func (b *Billing) scanETH(ctx context.Context, c ChainCfg) error {
	name := c.Name + ":eth"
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
	cursor, started := b.st.Cursor[name]
	retry := b.pendingOf(name) // copied, not taken: a save meanwhile must keep them
	b.mu.Unlock()
	if !started {
		cursor = safe - min(safe, 5)
	}
	type found struct {
		t     ethTx
		at    time.Time
		since time.Time
		wasOK bool // confirmed before, without its block's time
	}
	var got []found
	done := cursor
	var scanErr error
	var prev *big.Int // pool balance after the block before n
	var gaps []uint64
	for n := cursor + 1; n <= safe && n <= cursor+ethScanBlocks; n++ {
		var blk *ethBlock
		if scanErr = b.rpc(ctx, c.RPC, "eth_getBlockByNumber", []any{fmt.Sprintf("0x%x", n), true}, &blk); scanErr != nil {
			break
		}
		if blk == nil {
			scanErr = fmt.Errorf("block %d not available yet", n)
			break
		}
		if slices.ContainsFunc(blk.Transactions, func(t ethTx) bool { return t.Hash == "" }) {
			scanErr = fmt.Errorf("block %d has a transaction without a hash", n)
			break
		}
		for _, t := range blk.Transactions {
			if strings.EqualFold(t.To, b.address) && !strings.EqualFold(t.From, b.address) { // not the pool to itself
				got = append(got, found{t: t})
			}
		}
		// ETH from inside contract calls: the balance against what the block explains.
		var ierr error
		if prev == nil {
			prev, ierr = b.balanceAt(ctx, c.RPC, n-1)
		}
		var cur, exp *big.Int
		if ierr == nil {
			cur, ierr = b.balanceAt(ctx, c.RPC, n)
		}
		if ierr == nil {
			exp, ierr = b.explained(ctx, c.RPC, blk.Transactions, blk.Withdrawals)
		}
		if ierr != nil {
			if head-n < 100 { // recent: the RPC hiccuped, try again next round
				scanErr = ierr
				break
			}
			// Too old for a node without history: say so, and go on.
			gaps = append(gaps, n)
			prev = nil
			done = n
			continue
		}
		in := new(big.Int).Sub(new(big.Int).Sub(cur, prev), exp)
		switch in.Sign() {
		case 1:
			got = append(got, found{t: ethTx{Hash: fmt.Sprintf("%s%d", internalPrefix, n), From: "contract", To: b.address,
				Value: "0x" + in.Text(16), BlockNumber: fmt.Sprintf("0x%x", n), Bal0: "0x" + prev.Text(16), Bal1: "0x" + cur.Text(16)}})
		case -1:
			logger.Warn("pool ETH balance fell more than its transactions explain", "block", n, "wei", in.String())
		}
		prev = cur
		done = n
	}
	for _, p := range retry {
		t := ethTx{Hash: p.Log.TxHash, From: p.Log.Topics[0], To: b.address, Value: p.Log.Data, BlockNumber: p.Log.BlockNumber}
		if len(p.Log.Topics) == 3 {
			t.Bal0, t.Bal1 = p.Log.Topics[1], p.Log.Topics[2]
		}
		got = append(got, found{t: t, since: p.Since, wasOK: p.Confirmed})
	}
	type checked struct {
		found
		ok     bool
		failed bool // on chain, for good: it moved nothing
		noTime bool // confirmed, only its block's time is not known: it waits as long as it takes
	}
	var res []checked
	times := map[uint64]time.Time{} // zero: not known
	for _, f := range got {
		v, ok := new(big.Int).SetString(strings.TrimPrefix(f.t.Value, "0x"), 16)
		if !ok || v.Cmp(big.NewInt(minGwei*1e9)) < 0 || v.Cmp(new(big.Int).Mul(big.NewInt(maxUnits), big.NewInt(1e9))) > 0 {
			continue
		}
		if !b.ethConfirmed(ctx, c, f.t) {
			failed := !strings.HasPrefix(f.t.Hash, internalPrefix) && failedOnChain(b.rpc, c, f.t.Hash) == nil && b.inChain(ctx, c, f.t.Hash)
			res = append(res, checked{found: f, failed: failed})
			continue
		}
		n, _ := hexU(f.t.BlockNumber)
		if _, ok := times[n]; !ok {
			times[n] = b.blockTime(ctx, c, n) // not from the block above: that RPC must not set it
		}
		f.at = times[n]
		res = append(res, checked{found: f, ok: !f.at.IsZero(), noTime: f.at.IsZero()})
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	b.dropPendingLocked(name, retry)
	changed := !started || len(retry) > 0
	if len(gaps) > 0 { // a person checks these blocks by hand
		b.st.Unmatched = append(b.st.Unmatched, Unmatched{Chain: c.Name, Currency: curETH, Tx: fmt.Sprintf("blocks %d-%d", gaps[0], gaps[len(gaps)-1]),
			From: "not checked for ETH sent from inside contracts: the RPC has no state that old", At: now})
		logger.Warn("ETH from contracts not checked: blocks too old for the RPC", "from", gaps[0], "to", gaps[len(gaps)-1])
		changed = true
	}
	// A transfer comes twice when a round ended early and its block is read
	// again: once from the block, once from Pending. Confirmed is enough once;
	// if neither is, the block's copy waits on with what Pending knew.
	type wait struct {
		since         time.Time
		wasOK, noTime bool
	}
	waits := map[string]wait{}
	for _, r := range res {
		id := strings.ToLower(r.t.Hash)
		w := waits[id]
		if w.since.IsZero() {
			w.since = r.since
		}
		w.wasOK, w.noTime = w.wasOK || r.wasOK, w.noTime || r.noTime
		waits[id] = w
	}
	slices.SortStableFunc(res, func(x, y checked) int {
		switch {
		case x.ok == y.ok:
			return 0
		case x.ok:
			return -1
		}
		return 1
	})
	pended := map[string]bool{}
	for _, r := range res {
		id := name + ":" + strings.ToLower(r.t.Hash)
		if b.st.Seen[id] || pended[id] {
			continue
		}
		pended[id] = !r.ok
		v, _ := new(big.Int).SetString(strings.TrimPrefix(r.t.Value, "0x"), 16)
		wei := new(big.Int).Set(v)
		gwei := v.Div(v, big.NewInt(1e9))
		if !gwei.IsInt64() {
			continue
		}
		blk, _ := hexU(r.t.BlockNumber)
		changed = true
		if r.failed {
			b.st.Seen[id], b.st.SeenBlock[id] = true, blk
			logger.Info("a failed ETH transaction to the pool paid nothing", "tx", r.t.Hash)
			continue
		}
		if !r.ok {
			w := waits[strings.ToLower(r.t.Hash)]
			since := w.since
			if since.IsZero() {
				since = now
			}
			if w.noTime && now.Sub(since) > time.Hour {
				since = now // confirmed: the day it may stay unconfirmed starts again
				logger.Warn("a confirmed ETH transfer waits: no RPC gives the time of its block", "tx", r.t.Hash)
			}
			if now.Sub(since) > pendingLimit(w.wasOK) {
				b.st.Seen[id], b.st.SeenBlock[id] = true, blk
				b.st.Unmatched = append(b.st.Unmatched, Unmatched{Chain: c.Name, Currency: curETH, Tx: r.t.Hash, From: "unconfirmed by " + cmp.Or(c.VerifyRPC, c.RPC), Units: gwei.Int64(), At: now})
				logger.Warn("ETH transfer never confirmed", "tx", r.t.Hash)
			} else {
				b.st.Pending = append(b.st.Pending, pendingLog{Chain: name, Log: r.t.asLog(), Since: since, Confirmed: w.wasOK || w.noTime})
			}
			continue
		}
		b.st.Seen[id], b.st.SeenBlock[id] = true, blk
		at := r.at
		if new(big.Int).Mod(wei, big.NewInt(1e9)).Sign() != 0 { // invoices are whole gwei; this one is not
			b.st.Unmatched = append(b.st.Unmatched, Unmatched{Chain: c.Name, Currency: curETH, Tx: r.t.Hash, From: strings.ToLower(r.t.From), Units: gwei.Int64(), At: at})
			logger.Warn("ETH payment without invoice", "eth", fmtETH(gwei.Int64()), "tx", r.t.Hash)
			continue
		}
		b.creditLocked(c.Name, curETH, r.t.Hash, strings.ToLower(r.t.From), gwei.Int64(), at)
	}
	if done > cursor || !started {
		b.st.Cursor[name] = done
		changed = true
	}
	floor := b.st.Cursor[name] - min(b.st.Cursor[name], 50_000)
	for id, blk := range b.st.SeenBlock {
		if strings.HasPrefix(id, name+":") && blk < floor {
			delete(b.st.SeenBlock, id)
			delete(b.st.Seen, id)
		}
	}
	if changed {
		b.saveLocked()
	}
	return scanErr
}

// invoiceView is what a buyer sees of an invoice.
func (b *Billing) invoiceView(inv Invoice) map[string]any {
	c := b.chains[inv.Chain]
	net := inv.Units - int64(float64(inv.Units)*inv.FeeRate+0.5)
	v := map[string]any{
		"invoice": inv.ID, "chain": c.Name, "pay_to": b.address, "expires_at": inv.Expires, "fee_percent": inv.FeeRate * 100,
	}
	if inv.PaidTx != "" {
		v["paid_tx"] = inv.PaidTx
	}
	if inv.Currency == curETH {
		v["token"], v["currency"] = curETH, curETH
		v["amount"], v["amount_wei"] = fmtETH(inv.Units)[:len(fmtETH(inv.Units))-1], fmt.Sprintf("%d000000000", inv.Units)
		v["credit_eth"] = fmtETH(net)
		v["note"] = "Send exactly this much ETH, in one transfer, on this chain, from any wallet or exchange. The last digits identify your payment. " +
			"Smart wallets (Safe, smart accounts) work too. It is credited as ETH after the chain confirms it, usually within a few minutes."
		return v
	}
	v["token"], v["currency"], v["token_contract"] = c.Symbol, c.Symbol, c.Token
	v["amount"] = fmt.Sprintf("%d.%06d", inv.Units/1e6, inv.Units%1e6)
	v["credit_usd"] = float64(net) / 1e6
	v["note"] = "Send exactly this amount of " + c.Symbol + ", in one transfer, on this chain. The last digits identify your payment. " +
		"It is credited after the chain confirms it, usually within a few minutes."
	return v
}
