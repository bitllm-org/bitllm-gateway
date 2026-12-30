package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// replacedBy shows that settle's transfer e can no longer land, because the
// transaction by has its nonce and is final: both RPCs must say so, and neither
// may have a receipt of e's. same: by went to e's own address, so it may be this
// very payment with a higher fee. evidence is for the journal. Whatever is not
// certain is an error, also when it cannot be told where by's money went.
func replacedBy(rpc rpcFunc, c ChainCfg, e journalEntry, by string) (same bool, evidence string, err error) {
	switch {
	case e.Nonce == nil || e.From == "" || e.Tx == "":
		return false, "", errors.New("its nonce is not on record")
	case strings.EqualFold(by, e.Tx):
		return false, "", errors.New("that is the transfer itself")
	}
	ok := true
	if err := onChain(rpc, c, by, "0x1", true); err != nil {
		if onChain(rpc, c, by, "0x0", true) != nil {
			return false, "", fmt.Errorf("%s is not final on both RPCs: %v", by, err)
		}
		ok = false // it used the nonce and moved nothing
	}
	ctx, cancel := context.WithTimeout(context.Background(), 16*time.Second)
	defer cancel()
	block := ""
	for i, url := range []string{c.RPC, c.VerifyRPC} {
		var own json.RawMessage
		if err := rpc(ctx, url, "eth_getTransactionReceipt", []any{e.Tx}, &own); err != nil {
			return false, "", fmt.Errorf("RPC %d does not say whether the transfer was mined: %v", i+1, err)
		}
		if string(own) != "null" { // whatever it is, it is not "never mined"
			return false, "", fmt.Errorf("RPC %d has a receipt of the transfer", i+1)
		}
		var t struct{ Hash, From, To, Nonce, Value, Input, BlockNumber string }
		if err := rpc(ctx, url, "eth_getTransactionByHash", []any{by}, &t); err != nil || !strings.EqualFold(t.Hash, by) {
			return false, "", fmt.Errorf("RPC %d does not show %s: %v", i+1, by, err)
		}
		n, err := hexU(t.Nonce)
		if err != nil || n != *e.Nonce || !strings.EqualFold(t.From, e.From) {
			return false, "", fmt.Errorf("%s is not of the pool's wallet with nonce %d", by, *e.Nonce)
		}
		block = t.BlockNumber
		if !ok {
			continue
		}
		var rc struct {
			Logs *[]logEntry
		}
		if err := rpc(ctx, url, "eth_getTransactionReceipt", []any{by}, &rc); err != nil || rc.Logs == nil {
			return false, "", fmt.Errorf("RPC %d does not show what %s did: %v", i+1, by, err)
		}
		to := strings.EqualFold(t.To, e.To)
		topic := "0x000000000000000000000000" + strings.ToLower(strings.TrimPrefix(e.To, "0x"))
		for _, l := range *rc.Logs {
			to = to || isTransferTo(l, topic)
		}
		same = same || to
		if strings.EqualFold(t.To, c.Token) || strings.EqualFold(t.To, e.To) || strings.EqualFold(t.To, e.From) && (t.Input == "0x" || t.Input == "") {
			continue
		}
		// ETH that a contract passes on leaves no log, also beside a transfer that does
		var code string
		if err := rpc(ctx, url, "eth_getCode", []any{t.To, "latest"}, &code); err != nil || code != "0x" || t.To == "" || to {
			return false, "", fmt.Errorf("%s went to a contract: it cannot be told whom it paid", by)
		}
	}
	return same, fmt.Sprintf("%s of the same wallet took nonce %d and is final in block %s on both RPCs, neither has a receipt of %s; it %s", strings.ToLower(by), *e.Nonce, block, strings.ToLower(e.Tx),
		map[bool]string{true: "went to the same address", false: "did not pay this address"}[same]), nil
}
