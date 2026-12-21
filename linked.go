package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A staker should not have to take a cold wallet out for free tokens. A wallet
// that a transaction from before the snapshot links to the withdrawal address
// may sign instead: the one that paid the validator's deposit, or one that a
// transfer of at least linkMinWei connects to it, in either direction. Nobody
// can make such a link after the snapshot.

const (
	depositContract = "0x00000000219ab540356cbb839cbe05303d7705fa"
	depositTopic    = "0x649bbc62d0e31342afea4e5cd82d4049e7e1ee912fc0889aa790803be39038c5"
)

var linkMinWei = big.NewInt(100_000_000_000_000_000) // 0.1 ETH

var txHash = regexp.MustCompile(`0x[0-9a-fA-F]{64}`)

// errNoLink is a reason to tell the user, unlike a node that did not answer.
type errNoLink string

func (e errNoLink) Error() string { return string(e) }

// linkedMessage is the text for a linked wallet. It names both addresses, so a
// signature is good for this pair only.
func linkedMessage(addr, wallet string, issued time.Time) string {
	return fmt.Sprintf("bitllm.org: give a BitLLM API key for the staker %s to its linked wallet %s. This is only a text message: it is not a transaction and approves nothing. Issued %s, valid for 24 hours.",
		checksumAddress(addr), checksumAddress(wallet), issued.UTC().Format(time.RFC3339))
}

// linked returns the wallet that tx (a hash, or a link with one in it) ties to
// the withdrawal address addr.
func (s *Stakers) linked(ctx context.Context, addr, tx string) (string, error) {
	h := txHash.FindString(tx)
	if h == "" {
		return "", errNoLink("that is not a transaction: paste its hash (0x and 64 characters) or an Etherscan link to it")
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	var rc *struct {
		Status, From, To, BlockNumber string
		Logs                          []struct {
			Address, Data string
			Topics        []string
		}
	}
	var t *struct{ Value string }
	if err := s.ask(ctx, &rc, "eth_getTransactionReceipt", h); err != nil {
		return "", err
	}
	if err := s.ask(ctx, &t, "eth_getTransactionByHash", h); err != nil {
		return "", err
	}
	if rc == nil || t == nil {
		return "", errNoLink("no such transaction on Ethereum mainnet")
	}
	if rc.Status != "0x1" { // before October 2017 there was no status, nor staking
		return "", errNoLink("that transaction failed, so it links nothing")
	}
	var b *struct{ Timestamp string }
	if err := s.ask(ctx, &b, "eth_getBlockByNumber", rc.BlockNumber, false); err != nil {
		return "", err
	}
	if b == nil {
		return "", errors.New("no node has the transaction's block")
	}
	sec, err := strconv.ParseInt(b.Timestamp, 0, 64)
	if err != nil {
		return "", err
	}
	if time.Unix(sec, 0).After(s.list.Taken) {
		return "", errNoLink("that transaction is too new: it must be from before " + s.list.Taken.UTC().Format("2006-01-02 15:04") + " UTC")
	}
	from, to := strings.ToLower(rc.From), strings.ToLower(rc.To)
	wallet := ""
	for _, l := range rc.Logs {
		if strings.ToLower(l.Address) != depositContract || len(l.Topics) == 0 || l.Topics[0] != depositTopic {
			continue
		}
		pub, wc := depositFields(l.Data)
		if len(pub) == 48 && slices.Contains(s.list.Addresses[addr].Keys, hex.EncodeToString(pub[:8])) ||
			len(wc) == 32 && (wc[0] == 1 || wc[0] == 2) && "0x"+hex.EncodeToString(wc[12:]) == addr {
			wallet = from
		}
	}
	if v, ok := new(big.Int).SetString(t.Value, 0); wallet == "" && ok && v.Cmp(linkMinWei) >= 0 {
		switch addr {
		case from:
			wallet = to
		case to:
			wallet = from
		}
	}
	switch wallet {
	case "", depositContract:
		return "", errNoLink("that transaction does not link a wallet to this address: use the validator's deposit, or a direct transfer of 0.1 ETH or more between the two")
	case addr:
		return "", errNoLink("that transaction was made by the withdrawal address itself: use one with another wallet, or sign with this address")
	}
	return wallet, nil
}

// depositFields reads the public key and the withdrawal credentials out of a
// DepositEvent(bytes pubkey, bytes withdrawal_credentials, ...).
func depositFields(data string) (pubkey, wc []byte) {
	b, err := hex.DecodeString(strings.TrimPrefix(data, "0x"))
	if err != nil {
		return nil, nil
	}
	field := func(i int) []byte {
		word := func(at int) int { // -1: not a small number inside the data
			if at < 0 || at+32 > len(b) {
				return -1
			}
			n := new(big.Int).SetBytes(b[at : at+32])
			if !n.IsInt64() || n.Int64() > int64(len(b)) {
				return -1
			}
			return int(n.Int64())
		}
		at := word(32 * i)
		n := word(at)
		if at < 0 || n < 0 || at+32+n > len(b) {
			return nil
		}
		return b[at+32 : at+32+n]
	}
	return field(0), field(1)
}

// ethNodes are Ethereum RPCs, comma separated, tried in order.
type ethNodes struct {
	RPC    string
	client *http.Client
}

// ask calls an Ethereum node, and the next one when a node fails or does not
// know the answer (many keep no old receipts). out stays nil if none knows it.
func (s *ethNodes) ask(ctx context.Context, out any, method string, params ...any) error {
	var last error
	known := false
	for _, u := range strings.Split(s.RPC, ",") {
		raw, err := s.askOne(ctx, strings.TrimSpace(u), method, params)
		if err != nil {
			last = err
			continue
		}
		known = true
		if len(raw) > 0 && string(raw) != "null" {
			return json.Unmarshal(raw, out)
		}
	}
	if !known {
		return last
	}
	return nil
}

func (s *ethNodes) askOne(ctx context.Context, node, method string, params []any) (json.RawMessage, error) {
	if node == "" {
		return nil, errors.New("no Ethereum node is set")
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	req, err := http.NewRequestWithContext(ctx, "POST", node, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var r struct {
		Result json.RawMessage
		Error  *rpcError
	}
	// Some nodes send an error with its own HTTP status; the body says more.
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&r); err != nil {
		return nil, fmt.Errorf("the Ethereum node answered %d", resp.StatusCode)
	}
	if r.Error != nil {
		return nil, r.Error
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("the Ethereum node answered %d", resp.StatusCode)
	}
	return r.Result, nil
}

type rpcError struct {
	Code    int
	Message string
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("the Ethereum node answered: %.100s", e.Message)
}

// reverted: the contract said no, which is an answer, not a failure.
func (e *rpcError) reverted() bool {
	m := strings.ToLower(e.Message)
	return e.Code == 3 || strings.Contains(m, "revert") || strings.Contains(m, "opcode")
}
