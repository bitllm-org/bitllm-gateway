package main

import (
	"context"
	"crypto/hmac"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Free tokens for Ethereum stakers. Whoever controls the withdrawal address of
// an active validator signs a text message with it and gets an API key with a
// daily allowance. Eligibility comes from a snapshot of the beacon chain taken
// once (`bitllm-gateway stakers`), so a lookup calls nobody, and nobody can
// move stake around to claim twice.

// StakerList is the snapshot file.
type StakerList struct {
	Taken     time.Time              `json:"taken"`
	MaxETH    float64                `json:"max_eth"`
	Addresses map[string]StakerEntry `json:"addresses"` // lowercase 0x address
}

type StakerEntry struct {
	Validators int     `json:"n"`
	ETH        float64 `json:"eth"`
	// Keys: the first 8 bytes of each validator's public key. A deposit made
	// before its withdrawal address was set names only the key.
	Keys []string `json:"k,omitempty"`
	// Deposit: a transaction in which another wallet paid a validator's deposit,
	// so that the user need not look for one.
	Deposit string `json:"d,omitempty"`
}

// Stakers serves /stakers.
type Stakers struct {
	list     *StakerList
	keysPath string
	salt     []byte // keeps withdrawal addresses out of keys.json
	Daily    int64
	Until    time.Time // the free tokens end here; zero = no end
	Origin   string    // the web page allowed to call this from a browser
	Model    string    // the model the free tokens are for, shown to the user
	ethNodes           // for contract wallets (EIP-1271) and linked wallets; no RPC = neither
	now      func() time.Time

	mu    sync.Mutex
	tries map[string]int // claims per client address this hour
	hour  int64
}

const (
	stakerMsgTTL   = 24 * time.Hour // long enough to fetch a hardware wallet
	stakerMaxTries = 60
)

func OpenStakers(listPath, dataDir string) (*Stakers, error) {
	b, err := os.ReadFile(listPath)
	if err != nil {
		return nil, err
	}
	var l StakerList
	if err := json.Unmarshal(b, &l); err != nil {
		return nil, fmt.Errorf("%s: %w", listPath, err)
	}
	if len(l.Addresses) == 0 {
		return nil, fmt.Errorf("%s: no addresses", listPath)
	}
	salt, err := openSalt(dataDir)
	if err != nil {
		return nil, err
	}
	return &Stakers{list: &l, keysPath: filepath.Join(dataDir, "keys.json"), salt: salt, Daily: 5_000_000,
		ethNodes: ethNodes{client: &http.Client{Timeout: 15 * time.Second}}, now: time.Now, tries: map[string]int{}}, nil
}

// openSalt reads the secret that keys addresses in keys.json, made on first
// use. It must outlive restarts: it is how a returning claimant's key is found,
// and the pool guard checks request tags with it.
func openSalt(dataDir string) ([]byte, error) {
	sp := filepath.Join(dataDir, "stakers.salt")
	salt, err := os.ReadFile(sp)
	if errors.Is(err, os.ErrNotExist) {
		salt = make([]byte, 32)
		crand.Read(salt)
		err = os.WriteFile(sp, salt, 0o600)
	}
	if err != nil {
		return nil, err
	}
	if len(salt) != 32 {
		return nil, fmt.Errorf("%s: want 32 bytes, have %d", sp, len(salt))
	}
	return salt, nil
}

// owner names a staker in keys.json without revealing the address.
func (s *Stakers) owner(addr string) string {
	return stakerOwner(s.mac, addr)
}

func stakerOwner(mac func(string) string, addr string) string { return "staker:" + mac(addr) }

func (s *Stakers) mac(text string) string {
	m := hmac.New(sha256.New, s.salt)
	m.Write([]byte(text))
	return hex.EncodeToString(m.Sum(nil)[:16])
}

// message is the text to sign: one line of plain ASCII, safe to paste into a
// shell between double quotes.
func stakerMessage(addr string, issued time.Time) string {
	return fmt.Sprintf("bitllm.org: give a BitLLM API key to the staker %s. This is only a text message: it is not a transaction and approves nothing. Issued %s, valid for 24 hours.",
		checksumAddress(addr), issued.UTC().Format(time.RFC3339))
}

var errStakerBanned = errors.New("the key of this address was ended, and it cannot get another")
var errStakerTaken = errors.New("this address already has a key from another wallet: only that wallet, or the withdrawal address itself, can replace it")
var errWalletUsed = errors.New("this wallet already has a key for another staker: a linked wallet can claim for one address")
var errStakerReplay = errors.New("this message was already used: ask for a new one and sign that")

// issue gives addr its key. An address has one key for good: claiming again
// replaces the secret and keeps the key's id, and with it today's usage, any
// prepaid balance and any suspension. wallet is the linked wallet that signed,
// "" for the withdrawal address itself, which always has the last word.
func (s *Stakers) issue(addr, wallet string, issued time.Time) (k *Key, tok string, err error) {
	via := ""
	if wallet != "" {
		via = s.mac("via:" + wallet)
	}
	raw := make([]byte, 32)
	crand.Read(raw)
	k, tok = newKey(raw, s.owner(addr), "")
	err = editKeys(s.keysPath, func(kf *keyFile) error {
		for _, old := range kf.Keys {
			if via != "" && old.Via == via && old.Owner != k.Owner {
				return errWalletUsed
			}
		}
		// The same address may have claimed as a holder on /wallets: that key is its key.
		holder := walletOwner(s.mac, "ethereum", addr)
		old, err := addressKey(kf, k.Owner, holder)
		if err != nil {
			return err
		}
		if old != nil {
			if via != "" && old.Via != via {
				return errStakerTaken
			}
			if !issued.After(old.Claimed) {
				return errStakerReplay
			}
			old.Hash, old.Prefix, old.Claimed, old.DailyTokens, old.FreeUntil, old.Via = k.Hash, k.Prefix, issued, s.Daily, s.Until, via
			old.MaxConcurrent = 0
			k = old
			return nil
		}
		k.Claimed, k.DailyTokens, k.FreeUntil, k.Via = issued, s.Daily, s.Until, via
		kf.Keys = append(kf.Keys, k)
		return nil
	})
	return k, tok, err
}

// signedBy checks the signature of a plain wallet, then of a contract wallet
// such as a Safe, which answers for itself (EIP-1271).
func (s *ethNodes) signedBy(ctx context.Context, addr, msg string, sig []byte) (bool, error) {
	hash := personalHash(msg)
	if got, err := recoverAddress(hash, sig); err == nil && got == addr {
		return true, nil
	}
	if s.RPC == "" || len(sig) > 8192 {
		return false, nil
	}
	const magic = "1626ba7e" // isValidSignature(bytes32,bytes)
	data := magic + hex.EncodeToString(hash[:]) + fmt.Sprintf("%064x%064x", 64, len(sig)) + hex.EncodeToString(sig)
	if pad := len(sig) % 32; pad != 0 {
		data += strings.Repeat("00", 32-pad)
	}
	// A contract that does not know the call reverts, and a plain wallet
	// answers "0x": both mean no. Any other error (a rate limit) says nothing
	// about the signature, so the next node is asked.
	var last error
	for _, node := range strings.Split(s.RPC, ",") {
		raw, err := s.askOne(ctx, strings.TrimSpace(node), "eth_call", []any{map[string]string{"to": addr, "data": "0x" + data}, "latest"})
		var re *rpcError
		if errors.As(err, &re) && re.reverted() {
			return false, nil
		}
		if err == nil && (len(raw) == 0 || string(raw) == "null") { // it does not know, as in ask
			err = errors.New("a node gave no answer to eth_call")
		}
		if last = err; err == nil {
			return string(raw) == `"0x`+magic+strings.Repeat("0", 56)+`"`, nil
		}
	}
	return false, last
}

// allow counts claims per client address and hour: a failed one costs an RPC call.
func (s *Stakers) allow(ip string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if h := s.now().Unix() / 3600; h != s.hour {
		s.hour, s.tries = h, map[string]int{}
	}
	s.tries[ip]++
	return s.tries[ip] <= stakerMaxTries
}

func (g *Gateway) serveStakers(w http.ResponseWriter, r *http.Request) {
	s := g.stakers
	if s == nil {
		apiError(w, r, http.StatusNotFound, "not_found", "this gateway has no offer for stakers")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if s.Origin != "" {
		w.Header().Set("Access-Control-Allow-Origin", s.Origin)
		w.Header().Set("Vary", "Origin")
	}
	base := "https://" + r.Host
	if strings.HasPrefix(r.Host, "127.0.0.1") || strings.HasPrefix(r.Host, "localhost") {
		base = "http://" + r.Host
	}
	reply := func(code int, v map[string]any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(v)
	}
	switch r.Method {
	case "OPTIONS":
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		w.WriteHeader(http.StatusNoContent)
	case "GET":
		q := r.URL.Query().Get("address")
		if q == "" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			fmt.Fprint(w, s.howTo(base))
			return
		}
		addr, err := parseAddress(q)
		if err != nil {
			apiError(w, r, http.StatusBadRequest, "invalid", err.Error())
			return
		}
		if why := s.ended(); why != "" {
			reply(200, map[string]any{"eligible": false, "address": checksumAddress(addr), "reason": why})
			return
		}
		e, ok := s.list.Addresses[addr]
		if !ok {
			reply(200, map[string]any{"eligible": false, "address": checksumAddress(addr), "reason": s.why()})
			return
		}
		issued := s.now().UTC().Truncate(time.Second)
		m := map[string]any{"eligible": true, "address": checksumAddress(addr), "validators": e.Validators, "signer": checksumAddress(addr), "before": s.list.Taken.UTC().Format(time.RFC3339),
			"message": stakerMessage(addr, issued), "issued": issued.Format(time.RFC3339)}
		if e.Deposit != "" {
			m["deposit"] = e.Deposit
		}
		if tx := r.URL.Query().Get("tx"); tx != "" {
			wallet, ok := g.linkedWallet(w, r, addr, tx)
			if !ok {
				return
			}
			m["signer"], m["message"] = checksumAddress(wallet), linkedMessage(addr, wallet, issued)
		}
		reply(200, s.terms(m))
	case "POST":
		if !g.allowClaim(w, r) {
			return
		}
		var req struct{ Address, Issued, Signature, Tx string }
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&req) != nil {
			apiError(w, r, http.StatusBadRequest, "invalid", `send {"address", "issued", "signature"} as JSON`)
			return
		}
		addr, err := parseAddress(req.Address)
		if err != nil {
			apiError(w, r, http.StatusBadRequest, "invalid", err.Error())
			return
		}
		if _, ok := s.list.Addresses[addr]; !ok {
			apiError(w, r, http.StatusForbidden, "auth", s.why())
			return
		}
		now := s.now()
		if why := s.ended(); why != "" {
			apiError(w, r, http.StatusForbidden, "auth", why)
			return
		}
		issued, err := time.Parse(time.RFC3339, req.Issued)
		issued = issued.Truncate(time.Second) // as signed: ".5Z" would pass one signature off as a newer one
		if err != nil || issued.After(now.Add(time.Minute)) || now.Sub(issued) > stakerMsgTTL {
			apiError(w, r, http.StatusBadRequest, "invalid", "the message is older than 24 hours or its date is wrong: ask for a new one and sign that")
			return
		}
		sig, err := parseSig(req.Signature)
		if err != nil {
			apiError(w, r, http.StatusBadRequest, "invalid", err.Error())
			return
		}
		signer, wallet, msg := addr, "", stakerMessage(addr, issued)
		if req.Tx != "" {
			var ok bool
			if wallet, ok = g.linkedWallet(w, r, addr, req.Tx); !ok {
				return
			}
			signer, msg = wallet, linkedMessage(addr, wallet, issued)
		}
		ok, err := s.signedBy(r.Context(), signer, msg, sig)
		if err != nil {
			logger.Warn("staker signature check", "err", err)
			apiError(w, r, http.StatusBadGateway, "upstream", "could not check a contract wallet's signature right now; try again in a minute")
			return
		}
		if !ok {
			apiError(w, r, http.StatusForbidden, "auth", "the signature is not from "+checksumAddress(signer)+" over exactly this message. Sign the text as it is, with that address")
			return
		}
		k, tok, err := s.issue(addr, wallet, issued)
		switch {
		case errors.Is(err, errStakerBanned):
			apiError(w, r, http.StatusForbidden, "auth", err.Error())
			return
		case errors.Is(err, errStakerReplay), errors.Is(err, errStakerTaken), errors.Is(err, errWalletUsed):
			apiError(w, r, http.StatusConflict, "invalid", err.Error())
			return
		case err != nil:
			logger.Error("staker claim failed", "err", err)
			apiError(w, r, http.StatusInternalServerError, "upstream", "could not create a key, try again later")
			return
		}
		logger.Info("staker key issued", "key", k.ID) // never the address
		reply(http.StatusCreated, s.terms(map[string]any{"key": tok, "id": k.ID, "base_url": base,
			"note": "Shown once. Lost it? Sign a new message: the new key replaces this one."}))
	default:
		w.Header().Set("Allow", "GET, POST, OPTIONS")
		apiError(w, r, http.StatusMethodNotAllowed, "invalid", "use GET or POST")
	}
}

func (g *Gateway) allowClaim(w http.ResponseWriter, r *http.Request) bool {
	if g.stakers.allow(g.ipBucket(r)) {
		return true
	}
	w.Header().Set("Retry-After", "3600")
	apiError(w, r, http.StatusTooManyRequests, "quota", "too many claims from your address; try again in an hour")
	return false
}

// linkedWallet finds the wallet that tx links to addr, or answers why not.
func (g *Gateway) linkedWallet(w http.ResponseWriter, r *http.Request, addr, tx string) (string, bool) {
	if r.Method == "GET" && !g.allowClaim(w, r) { // it costs calls to a node; a POST is already counted
		return "", false
	}
	wallet, err := g.stakers.linked(r.Context(), addr, tx)
	var no errNoLink
	switch {
	case errors.As(err, &no):
		apiError(w, r, http.StatusBadRequest, "invalid", no.Error())
	case err != nil:
		logger.Warn("staker transaction lookup", "err", err)
		apiError(w, r, http.StatusBadGateway, "upstream", "could not look up the transaction right now; try again in a minute")
	}
	return wallet, err == nil
}

func (s *Stakers) terms(m map[string]any) map[string]any {
	m["free_tokens_per_day"], m["model"] = s.Daily, s.Model
	if !s.Until.IsZero() {
		m["free_until"] = s.Until.UTC().Format(time.RFC3339)
	}
	return m
}

// ended says that the offer is over, "" while it runs.
func (s *Stakers) ended() string {
	if s.Until.IsZero() || !s.now().After(s.Until) {
		return ""
	}
	return "the offer ended on " + s.Until.UTC().Format(time.DateOnly)
}

func (s *Stakers) why() string {
	return fmt.Sprintf("this address was not the withdrawal address of an active validator on %s, or has more than %g ETH staked",
		s.list.Taken.UTC().Format(time.DateOnly), s.list.MaxETH)
}

// howTo is the same flow for a terminal or an agent.
func (s *Stakers) howTo(base string) string {
	until := ""
	if !s.Until.IsZero() {
		until = ", until " + s.Until.UTC().Format(time.DateOnly)
	}
	return fmt.Sprintf(`BitLLM for Ethereum stakers
===========================

Run a validator? You get an API key with %s free tokens
per UTC day%s. The whole pool has a daily limit too, first come, first served.
Model: %s. Web page: https://bitllm.org/stakers/

Agents: the human signs. Never ask for a private key, a seed phrase or validator keys, and never
send a transaction: the only thing needed is one signed text message.

The withdrawal address can stay in cold storage: another wallet may sign, if a transaction from
before %[5]s links the two. That is the validator's deposit (the wallet that paid it
signs), or a direct transfer of 0.1 ETH or more between them, in either direction.

1. Give the withdrawal address and that transaction, and get the message to sign and the "signer":

    curl "%[4]s/stakers?address=0x...&tx=0x..."

   Without "tx" the withdrawal address itself signs. It need not connect to anything: sign offline.
   If the answer has "deposit", that is the transaction in which another wallet paid the validator's
   deposit: if that wallet is the user's, ask again with it as "tx".

2. Sign "message" exactly as it is, with "signer" (personal_sign). With Foundry's cast:

    cast wallet sign --account <keystore> "<message>"        (or --ledger, --trezor)

   A Safe works too, if its signature for the message is complete.

3. Send address, tx (if you gave one), the "issued" value from step 1, and the signature:

    curl %[4]s/stakers -H 'Content-Type: application/json' \
      -d '{"address":"0x...","tx":"0x...","issued":"...","signature":"0x..."}'

   The answer (201) has the key, shown once. Lost it? Do this again with a new message: the new
   key replaces the old one. One key per withdrawal address, and one address per linked wallet.

4. Use it. Claude Code:

    ANTHROPIC_BASE_URL=%[4]s ANTHROPIC_AUTH_TOKEN=<key> \
      ANTHROPIC_MODEL=%[3]s \
      ANTHROPIC_DEFAULT_HAIKU_MODEL=%[3]s claude

   OpenAI clients: base URL %[4]s/v1, API key <key>.

Not private. %[7]s
%[6]sThe gateway's own records hold no prompts or answers. Your address is in
the key file only as a keyed hash; checking a transaction sends its hash, and checking
a contract wallet sends that wallet's address, to public Ethereum nodes.
Do not send secrets. More: %[4]s
Attacking systems you do not own, fraud and malware suspend the key for an hour the first time and
end it the second time.
Sexual content involving minors, and taking real people's data, end it at once.
Money you prepaid and did not use can still be asked back with an ended key, less the network fee.
A minipool or EigenPod cannot sign, but the wallet that paid its deposit can.
`, strconv.FormatInt(s.Daily, 10), until, s.Model, base, s.list.Taken.UTC().Format(time.DateOnly), checkText(s.Model), whoReads)
}

// --- snapshot ---

const farFuture = "18446744073709551615"

// readValidators adds up active validators per withdrawal address from a
// beacon API /validators answer, read as a stream (it is some 300 MB).
func readValidators(r io.Reader) (map[string]StakerEntry, int, error) {
	dec := json.NewDecoder(r)
	for { // up to the array under "data"
		t, err := dec.Token()
		if err != nil {
			return nil, 0, err
		}
		if t == "data" {
			if t, err = dec.Token(); err != nil || t != json.Delim('[') {
				return nil, 0, errors.New("the beacon node sent no validator list")
			}
			break
		}
	}
	m, total := map[string]StakerEntry{}, 0
	for dec.More() {
		var v struct {
			Status    string
			Validator struct {
				Pubkey  string
				WC      string `json:"withdrawal_credentials"`
				Balance string `json:"effective_balance"`
				Exit    string `json:"exit_epoch"`
			}
		}
		if err := dec.Decode(&v); err != nil {
			return nil, 0, err
		}
		if v.Status != "active_ongoing" || v.Validator.Exit != farFuture {
			continue
		}
		total++
		wc := strings.ToLower(v.Validator.WC)
		// 0x01 and 0x02 credentials hold an address; 0x00 ones a BLS key.
		if len(wc) != 66 || !strings.HasPrefix(wc, "0x01") && !strings.HasPrefix(wc, "0x02") {
			continue
		}
		gwei, err := strconv.ParseInt(v.Validator.Balance, 10, 64)
		if err != nil {
			return nil, 0, err
		}
		e := m["0x"+wc[26:]]
		e.Validators++
		if len(v.Validator.Pubkey) == 98 {
			e.Keys = append(e.Keys, strings.ToLower(v.Validator.Pubkey[2:18]))
		}
		e.ETH += float64(gwei) / 1e9
		m["0x"+wc[26:]] = e
	}
	if _, err := dec.Token(); err != nil { // a cut-off answer is not a snapshot
		return nil, 0, err
	}
	return m, total, nil
}

func stakersCmd(args []string) error {
	fs := flag.NewFlagSet("stakers", flag.ExitOnError)
	out := fs.String("out", "stakers.json", "file to write")
	beacon := fs.String("beacon", "https://ethereum-beacon-api.publicnode.com", "beacon node API")
	maxETH := fs.Float64("max-eth", 320, "leave out addresses with more ETH staked than this (pools, exchanges)")
	fs.Parse(args)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", strings.TrimSuffix(*beacon, "/")+"/eth/v1/beacon/states/finalized/validators?status=active_ongoing", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("the beacon node answered %d", resp.StatusCode)
	}
	m, total, err := readValidators(resp.Body)
	if err != nil {
		return err
	}
	all := len(m)
	for a, e := range m {
		if e.ETH > *maxETH {
			delete(m, a)
		}
	}
	if len(m) == 0 {
		return errors.New("no eligible address: nothing written")
	}
	if err := writeJSONAtomic(*out, StakerList{Taken: time.Now().UTC().Truncate(time.Second), MaxETH: *maxETH, Addresses: m}); err != nil {
		return err
	}
	fmt.Printf("%d active validators, %d withdrawal addresses, %d with at most %g ETH written to %s\n", total, all, len(m), *maxETH, *out)
	return nil
}
