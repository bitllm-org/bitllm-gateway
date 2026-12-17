package main

import (
	"context"
	"encoding/hex"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// Paying an invoice in ETH. The pool never holds ETH or sets a price for it:
// the buyer sends one transaction to Uniswap's router, which swaps just
// enough ETH for exactly the invoice's USDC, delivers that USDC to the pool
// address, and returns the unspent ETH to the sender. On chain it is the same
// USDC transfer as any other payment, so the watcher credits it unchanged.

const (
	uniFee      = 500              // the 0.05% WETH/USDC pool, the deepest one
	ethSlack    = 100              // ETH sent above the quote, in basis points; what the swap does not use comes back
	ethQuoteTTL = 15 * time.Second // one quote serves every invoice in between
	ethDeadline = 30 * time.Minute
	quoteUnits  = 100_000_000 // quote $100 and scale: at most $10000 is far too small to move this pool
)

type ethQuote struct {
	wei *big.Int // for quoteUnits
	at  time.Time
}

type ethPayment struct {
	To       string    `json:"to"`
	ValueWei string    `json:"value_wei"`
	ValueETH string    `json:"value_eth"`
	Data     string    `json:"data"`
	ChainID  int       `json:"chain_id"`
	ValidTo  time.Time `json:"valid_until"`
	Note     string    `json:"note"`
}

func word(n *big.Int) string { return fmt.Sprintf("%064x", n) }
func wordN(n int64) string   { return word(big.NewInt(n)) }
func wordA(a string) string {
	return strings.Repeat("0", 24) + strings.ToLower(strings.TrimPrefix(a, "0x"))
}

// ethFor returns the ETH (wei) that buys units of USDC now, without slack.
func (b *Billing) ethFor(ctx context.Context, c ChainCfg, units int64) (*big.Int, error) {
	b.quoteMu.Lock()
	defer b.quoteMu.Unlock()
	q := b.quotes[c.Name]
	if q.wei == nil || b.now().Sub(q.at) > ethQuoteTTL {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		// quoteExactOutputSingle((tokenIn, tokenOut, amount, fee, sqrtPriceLimitX96))
		data := "0xbd21704a" + wordA(c.WETH) + wordA(c.Token) + wordN(quoteUnits) + wordN(uniFee) + wordN(0)
		var out string
		if err := b.rpc(ctx, c.RPC, "eth_call", []any{map[string]string{"to": c.Quoter, "data": data}, "latest"}, &out); err != nil {
			return nil, err
		}
		raw, err := hex.DecodeString(strings.TrimPrefix(out, "0x"))
		if err != nil || len(raw) < 32 {
			return nil, fmt.Errorf("bad quote %.80q", out)
		}
		wei := new(big.Int).SetBytes(raw[:32])
		if wei.Sign() <= 0 || wei.BitLen() > 80 {
			return nil, fmt.Errorf("absurd quote %s wei", wei)
		}
		q = ethQuote{wei, b.now()}
		b.quotes[c.Name] = q
	}
	n := new(big.Int).Mul(q.wei, big.NewInt(units))
	return n.Div(n, big.NewInt(quoteUnits)), nil
}

// ethPay builds the transaction that pays inv in ETH; nil when the chain has
// no router configured, the invoice is over, or no quote can be had (USDC
// still works then).
func (b *Billing) ethPay(ctx context.Context, inv *Invoice) *ethPayment {
	c := b.chains[inv.Chain]
	now := b.now()
	if c.Router == "" || inv.PaidTx != "" || !now.Before(inv.Expires) {
		return nil
	}
	wei, err := b.ethFor(ctx, c, inv.Units)
	if err != nil {
		logger.Warn("no ETH quote", "chain", c.Name, "err", err)
		return nil
	}
	wei.Mul(wei, big.NewInt(10000+ethSlack))
	wei.Div(wei, big.NewInt(10000))
	until := now.Add(ethDeadline)
	if inv.Expires.Before(until) {
		until = inv.Expires
	}
	// exactOutputSingle((tokenIn, tokenOut, fee, recipient, amountOut, amountInMaximum, sqrtPriceLimitX96))
	swap := "5023b4df" + wordA(c.WETH) + wordA(c.Token) + wordN(uniFee) + wordA(b.address) + wordN(inv.Units) + word(wei) + wordN(0)
	// multicall(deadline, [swap, refundETH()]): an array of two byte strings, each padded to 32 bytes
	pad := func(h string) string { return h + strings.Repeat("0", (64-len(h)%64)%64) }
	s := wordN(int64(len(swap)/2)) + pad(swap)
	data := "0x5ae401dc" + wordN(until.Unix()) + wordN(0x40) +
		wordN(2) + wordN(0x40) + wordN(int64(0x40+len(s)/2)) + s + wordN(4) + pad("12210e8a")
	eth := new(big.Rat).SetFrac(wei, big.NewInt(1e18))
	return &ethPayment{To: c.Router, ValueWei: wei.String(), ValueETH: eth.FloatString(8), Data: data, ChainID: c.ChainID, ValidTo: until,
		Note: "Send this one transaction (to, value, data) from your own wallet. Uniswap turns the ETH into exactly the invoice's USDC for the pool " +
			"and returns the unspent ETH to you. An exchange withdrawal cannot do this, and plain ETH sent to pay_to is not credited. " +
			"If it expires or reverts, GET /billing/invoice/" + inv.ID + " for a fresh one."}
}

// invoiceOf finds a key's own invoice.
func (b *Billing) invoiceOf(key, id string) (Invoice, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, inv := range b.st.Invoices {
		if inv.ID == id && inv.Key == key {
			return *inv, true
		}
	}
	return Invoice{}, false
}

// invoiceView is what a buyer sees of an invoice.
func (b *Billing) invoiceView(ctx context.Context, inv Invoice) map[string]any {
	c := b.chains[inv.Chain]
	v := map[string]any{
		"invoice": inv.ID, "chain": c.Name, "token": c.Symbol, "token_contract": c.Token,
		"pay_to": b.address, "amount": fmt.Sprintf("%d.%06d", inv.Units/1e6, inv.Units%1e6),
		"expires_at":  inv.Expires,
		"credit_usd":  float64(inv.Units-int64(float64(inv.Units)*inv.FeeRate+0.5)) / 1e6,
		"fee_percent": inv.FeeRate * 100,
		"note": "Send exactly this amount of " + c.Symbol + ", in one transfer, on this chain. The last digits identify your payment. " +
			"It is credited after the chain confirms it, usually within a few minutes.",
	}
	if inv.PaidTx != "" {
		v["paid_tx"] = inv.PaidTx
	}
	if p := b.ethPay(ctx, &inv); p != nil {
		v["pay_with_eth"] = p
	}
	return v
}
