// bitllm-gateway is a public HTTPS front for one BitLLM node: per-user API
// keys, per-key quotas and concurrency, metadata-only logs. TLS is left to a
// front proxy (Caddy or Cloudflare); this binary speaks plain HTTP.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
)

var logger = slog.New(slog.NewJSONHandler(os.Stdout, nil))

func env(name, def string) string {
	if v, ok := os.LookupEnv(name); ok {
		return v
	}
	return def
}

func envInt(name string, def int64) int64 {
	if v := os.Getenv(name); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
		fmt.Fprintf(os.Stderr, "ignoring %s=%q: not a number\n", name, v)
	}
	return def
}

func defaultDataDir() string {
	if d := os.Getenv("BITLLM_GW_DATA"); d != "" {
		return d
	}
	return "./data"
}

const usageText = `usage:
  bitllm-gateway serve   [flags]          run the proxy
  bitllm-gateway key create -owner WHO [-label TEXT]
  bitllm-gateway key revoke -why abuse|closed|leaked ID   (leaked: whoever has the key cannot ask for its
                                           balance; run again on an ended key to correct why)
  bitllm-gateway key list
  bitllm-gateway usage   [-days N]        tokens per key per day
  bitllm-gateway provider -model M -in X -out Y [-brand B]   (a provider's agent: offer a model, signed by the node key)
  bitllm-gateway stakers -out FILE [-max-eth 320]   snapshot of Ethereum stakers, for serve -stakers
  bitllm-gateway snapshot-block -at TIME   the last Ethereum block at or before TIME, for serve -wallets-block
  bitllm-gateway payouts -spec pool.json [-to D] [-json] [-commit]
  bitllm-gateway settle -refunds -payouts [-dry-run]   pay refunds and statements from the pool wallet
                                           what each provider is owed, from work.jsonl

Every command takes -data DIR (env BITLLM_GW_DATA, default ./data), where
keys.json, usage.json and work.jsonl live. Run "bitllm-gateway serve -h" for server flags.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usageText)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "serve":
		err = serve(os.Args[2:])
	case "key":
		err = keyCmd(os.Args[2:])
	case "usage":
		err = usageCmd(os.Args[2:])
	case "payouts":
		err = payoutsCmd(os.Args[2:])
	case "provider":
		err = providerCmd(os.Args[2:])
	case "stakers":
		err = stakersCmd(os.Args[2:])
	case "snapshot-block":
		err = snapshotBlockCmd(os.Args[2:])
	case "settle":
		err = settleCmd(os.Args[2:])
	case "-h", "--help", "help":
		fmt.Print(usageText)
	default:
		fmt.Fprint(os.Stderr, usageText)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	listen := fs.String("listen", env("BITLLM_GW_LISTEN", "127.0.0.1:8899"), "address to listen on (env BITLLM_GW_LISTEN)")
	upstream := fs.String("upstream", env("BITLLM_GW_UPSTREAM", "http://127.0.0.1:7778"), "the node's gateway URL (env BITLLM_GW_UPSTREAM)")
	upKey := fs.String("upstream-key", env("BITLLM_GW_UPSTREAM_KEY", ""), "the node's --gateway-key (env BITLLM_GW_UPSTREAM_KEY; prefer the env var: flags show in ps)")
	conc := fs.Int("max-concurrent", int(envInt("BITLLM_GW_MAX_CONCURRENT", 2)), "concurrent requests per key (env BITLLM_GW_MAX_CONCURRENT)")
	daily := fs.Int64("daily-tokens", envInt("BITLLM_GW_DAILY_TOKENS", 2_000_000), "free tokens per key per UTC day (env BITLLM_GW_DAILY_TOKENS)")
	netURL := fs.String("network-json", env("BITLLM_GW_NETWORK_JSON", "https://data.bitllm.org/network.json"), "public probe results; empty = no model filter")
	ttl := fs.Duration("network-ttl", 2*time.Minute, "how long to cache network.json")
	data := fs.String("data", defaultDataDir(), "directory for keys.json and usage.json")
	payTo := fs.String("pay-to", env("BITLLM_GW_PAY_TO", ""), "EVM address that receives USDC and ETH prepayments; empty = free only (env BITLLM_GW_PAY_TO)")
	chainsF := fs.String("chains", env("BITLLM_GW_CHAINS", "ethereum"), "chains to accept USDC on, of ethereum, arbitrum, base (ETH is taken on ethereum)")
	chainsFile := fs.String("chains-file", "", "JSON list of chains [{Name,RPC,Token,Symbol,Confirmations}] replacing the built-in ones (testnets, a local fork)")
	priceIn := fs.Float64("price-in", 0.015, "paid usage: USD per million input tokens")
	priceCached := fs.Float64("price-cached", 0.004, "paid usage: USD per million input tokens served from the prefix cache")
	priceOut := fs.Float64("price-out", 0.20, "paid usage: USD per million output tokens")
	maxBal := fs.Float64("max-balance", 100, "most USD a key may hold (balance plus unpaid invoices plus refunds not sent yet); bounds what anyone can lose if the pool disappears")
	topupFee := fs.Float64("topup-fee", 0.01, "share of each top-up (USDC or ETH) kept by the pool as its fee (token prices pass through)")
	freeConc := fs.Int("free-concurrent", 0, "requests on free tokens served at once, for all keys together, so they cannot crowd out buyers who pay; 0 = no limit")
	paidConc := fs.Int("paid-concurrent", 8, "concurrent requests for a key with a positive balance")
	openSignup := fs.Bool("signup", false, "let anyone get a key with POST /keys (one per IP per day)")
	ipHeader := fs.String("client-ip-header", "", "take the client IP from this header, e.g. CF-Connecting-IP behind a Cloudflare tunnel")
	freePoolF := fs.Int64("free-pool", 0, "free tokens per UTC day for all keys together; 0 = no shared cap")
	adminF := fs.String("admin", "127.0.0.1:8896", "admin listener (unmatched payments); never expose it through the tunnel")
	guardF := fs.String("guard-verdicts", "", "the ring guard's verdicts.jsonl: suspend the key a ban of -pool-node names")
	poolNode := fs.String("pool-node", "", "peer id of the node this gateway sends through (for -guard-verdicts, and shown to providers)")
	specF := fs.String("spec", env("BITLLM_GW_SPEC", ""), "pool spec (see pool.example.json): offer only its standard models; empty = every model the node offers")
	stakersF := fs.String("stakers", "", "snapshot written by 'bitllm-gateway stakers': give free tokens to the Ethereum stakers in it (GET /stakers); empty = off")
	stakerDaily := fs.Int64("stakers-daily", 5_000_000, "free tokens per staker per UTC day")
	stakerUntil := fs.String("stakers-until", "", "when the stakers' free tokens end, RFC 3339; empty = no end")
	stakerOrigin := fs.String("stakers-origin", "https://bitllm.org", "the web page that may call /stakers from a browser")
	stakerModel := fs.String("stakers-model", "", "the model the free tokens are for, as shown to stakers")
	stakerRPC := fs.String("stakers-rpc", "https://eth.drpc.org,https://rpc.mevblocker.io,https://cloudflare-eth.com", "Ethereum RPCs, tried in order, for contract wallets' signatures and the transactions that link a wallet; they must keep old receipts")
	walletsF := fs.Bool("wallets", false, "give free tokens to wallets that held coins at a snapshot (GET /wallets); needs -free-pool and -wallets-block")
	walletBlock := fs.Uint64("wallets-block", 0, "Ethereum snapshot block: the balance there counts (bitllm-gateway snapshot-block -at TIME)")
	walletBlockTime := fs.String("wallets-block-time", "", "the snapshot time -wallets-block stands for (the state after it), RFC 3339, shown to people")
	walletMin := fs.String("wallets-min-eth", "0.1", "ETH an address must have held at -wallets-block")
	walletDaily := fs.Int64("wallets-daily", 2_000_000, "free tokens per wallet per UTC day")
	walletConc := fs.Int("wallets-concurrent", 2, "concurrent requests per wallet key")
	walletUntil := fs.String("wallets-until", "", "when the wallets' free tokens end, RFC 3339; empty = no end")
	walletModel := fs.String("wallets-model", "", "the model the free tokens are for (a free model of -spec); default -stakers-model")
	fs.Parse(args)
	if *walletModel == "" {
		*walletModel = *stakerModel
	}

	u, err := url.Parse(*upstream)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("bad -upstream %q", *upstream)
	}
	if err := os.MkdirAll(*data, 0o700); err != nil {
		return err
	}
	keys, err := OpenKeyStore(filepath.Join(*data, "keys.json"))
	if err != nil {
		return err
	}
	usage, err := OpenUsage(filepath.Join(*data, "usage.json"))
	if err != nil {
		return err
	}
	g := NewGateway(Config{PoolNode: *poolNode, Upstream: u, UpstreamKey: *upKey, MaxConcurrent: *conc, DailyTokens: *daily, PaidConcurrent: *paidConc, FreeInflight: *freeConc},
		keys, usage, NewProbes(*netURL, *ttl))
	g.defaultSell = Price{In: *priceIn, Cached: *priceCached, Out: *priceOut}
	if *openSignup {
		g.signup = NewSignup(filepath.Join(*data, "keys.json"), *ipHeader)
	} else {
		os.Remove(filepath.Join(*data, "signup-seen.json")) // nobody would tidy it
	}
	if *stakersF != "" {
		if *freePoolF <= 0 { // thousands of keys: without a shared cap they own the hardware
			return errors.New("-stakers needs -free-pool, the most free tokens all keys may use per day")
		}
		st, err := OpenStakers(*stakersF, *data)
		if err != nil {
			return err
		}
		if *stakerUntil != "" {
			if st.Until, err = time.Parse(time.RFC3339, *stakerUntil); err != nil {
				return fmt.Errorf("-stakers-until: %w", err)
			}
		}
		st.Daily, st.Origin, st.Model, st.RPC = *stakerDaily, *stakerOrigin, *stakerModel, *stakerRPC
		g.stakers = st
		logger.Info("free tokens for stakers", "addresses", len(st.list.Addresses), "snapshot", st.list.Taken, "daily", st.Daily, "until", *stakerUntil)
	}
	if *walletsF {
		if *freePoolF <= 0 {
			return errors.New("-wallets needs -free-pool, the most free tokens all keys may use per day")
		}
		var at time.Time
		if *walletBlockTime != "" {
			if at, err = time.Parse(time.RFC3339, *walletBlockTime); err != nil {
				return fmt.Errorf("-wallets-block-time: %w", err)
			}
		}
		eth, err := newEthHolders(&ethNodes{RPC: *stakerRPC, client: &http.Client{Timeout: 15 * time.Second}}, *walletBlock, at, *walletMin)
		if err != nil {
			return err
		}
		wl, err := OpenWallets(*data, eth)
		if err != nil {
			return err
		}
		if *walletUntil != "" {
			if wl.Until, err = time.Parse(time.RFC3339, *walletUntil); err != nil {
				return fmt.Errorf("-wallets-until: %w", err)
			}
		}
		if wl.funnel, err = OpenFunnel(filepath.Join(*data, "funnel.json")); err != nil {
			return err
		}
		wl.Daily, wl.Concurrent, wl.Origin, wl.Model, wl.stakers = *walletDaily, *walletConc, *stakerOrigin, *walletModel, g.stakers
		g.wallets = wl
		logger.Info("free tokens for wallets", "block", *walletBlock, "min_eth", *walletMin, "daily", wl.Daily, "concurrent", wl.Concurrent, "until", *walletUntil)
	}
	ipUsage, err := OpenUsage(filepath.Join(*data, "free-usage.json"))
	if err != nil {
		return err
	}
	g.ipUsage = ipUsage
	g.free = &freePool{limit: *freePoolF, store: ipUsage}
	g.cfg.ClientIPHeader = *ipHeader
	g.workPath, g.keysPath = filepath.Join(*data, "work.jsonl"), filepath.Join(*data, "keys.json")
	ob, err := OpenOfferBook(filepath.Join(*data, "offers.json"))
	if err != nil {
		return err
	}
	g.offers = ob
	ob.Trusted, ob.PoolWeights = g.trustedNode, g.poolWeights
	if *specF != "" {
		spec, err := LoadSpec(*specF)
		if err != nil {
			return err
		}
		if err := spec.checkPayCap(g.defaultSell); err != nil {
			return fmt.Errorf("%s: %w", *specF, err)
		}
		g.setSpec(spec)
	} else {
		g.setSpec(nil)
	}
	if ms := g.sp().model(*stakerModel); *stakersF != "" && (ms == nil || !ms.Free) {
		return fmt.Errorf("-stakers needs -stakers-model to be a free model of -spec, or the free tokens go to any node; %q is not", *stakerModel)
	}
	if ms := g.sp().model(*walletModel); *walletsF && (ms == nil || !ms.Free) {
		return fmt.Errorf("-wallets needs -wallets-model to be a free model of -spec, or the free tokens go to any node; %q is not", *walletModel)
	}
	work, err := OpenWorkLog(filepath.Join(*data, "work.jsonl"))
	if err != nil {
		return err
	}
	defer work.Close()
	g.work = work

	var live liveRequests
	srv := &http.Server{
		Addr:              *listen,
		Handler:           live.wrap(g.Handler()),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		// No WriteTimeout: streamed answers can run for many minutes.
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *specF != "" {
		go g.watchSpec(ctx, *specF, 5*time.Second)
	}
	go g.watchHosts(ctx)
	if g.signup != nil {
		go g.signup.keepTidy(ctx)
	}
	if *payTo != "" {
		var cs []ChainCfg
		known := defaultChains
		if *chainsFile != "" {
			raw, err := os.ReadFile(*chainsFile)
			if err != nil {
				return err
			}
			known = nil
			if err := json.Unmarshal(raw, &known); err != nil {
				return fmt.Errorf("%s: %w", *chainsFile, err)
			}
		}
		for _, name := range strings.Split(*chainsF, ",") {
			for _, c := range known {
				if c.Name == strings.TrimSpace(name) {
					cs = append(cs, c)
				}
			}
		}
		b, err := OpenBilling(filepath.Join(*data, "billing.json"), *payTo, cs, *priceIn, *priceCached, *priceOut)
		if err != nil {
			return err
		}
		if *topupFee < 0 || *topupFee >= 0.5 {
			return fmt.Errorf("-topup-fee %g: want a share between 0 and 0.5", *topupFee)
		}
		b.TopupFee = *topupFee
		b.MaxBalance = int64(*maxBal * 1e6)
		b.KeysPath = filepath.Join(*data, "keys.json")
		g.billing = b
		every := 30 * time.Second
		if v := os.Getenv("BITLLM_GW_SCAN_EVERY"); v != "" {
			if d, err := time.ParseDuration(v); err == nil {
				every = d
			}
		}
		go b.Watch(ctx, every)
		if *adminF != "" {
			go func() {
				keysPath := filepath.Join(*data, "keys.json")
				exists := func(id string) bool {
					kf, err := readKeyFile(keysPath)
					if err != nil {
						return false
					}
					for _, k := range kf.Keys {
						if k.ID == id { // ended ones too: a payment may still belong to them
							return true
						}
					}
					return false
				}
				admin := &http.Server{Addr: *adminF, Handler: b.AdminHandler(os.Getenv("BITLLM_GW_ADMIN_TOKEN"), exists),
					ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 60 * time.Second}
				if err := admin.ListenAndServe(); err != nil {
					logger.Error("admin listener", "err", err)
				}
			}()
		}
		logger.Info("taking USDC and ETH prepayments", "pay_to", *payTo, "chains", *chainsF, "price_in", *priceIn, "price_cached", *priceCached, "price_out", *priceOut)
	}
	flush := func() {
		if err := usage.Flush(); err != nil {
			logger.Error("usage flush failed", "err", err)
		}
		g.billing.Flush()
		if err := g.ipUsage.Flush(); err != nil {
			logger.Error("free usage flush failed", "err", err)
		}
		if g.wallets != nil {
			if err := g.wallets.funnel.Flush(); err != nil {
				logger.Error("funnel flush failed", "err", err)
			}
		}
	}
	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				flush()
			}
		}
	}()
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	if *guardF != "" && *poolNode != "" {
		gb := &GuardBridge{Verdicts: *guardF, PoolNode: *poolNode,
			Keys: filepath.Join(*data, "keys.json"), Suspend: time.Hour, MinConf: 0.65}
		go gb.Run(ctx)
		logger.Info("following guard verdicts", "file", *guardF, "pool_node", *poolNode)
	}
	logger.Info("listening", "addr", *listen, "upstream", u.String(), "max_concurrent", *conc,
		"daily_tokens", *daily, "upstream_key_set", *upKey != "")
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	logger.Info("shutting down")
	// Both together stay under systemd's default 90 s before it kills.
	err = live.stop(srv, 30*time.Second, 15*time.Second)
	flush()
	return err
}

func keyCmd(args []string) error {
	if len(args) < 1 {
		return errors.New("key needs create, revoke or list")
	}
	fs := flag.NewFlagSet("key "+args[0], flag.ExitOnError)
	data := fs.String("data", defaultDataDir(), "data directory")
	owner := fs.String("owner", "", "who the key belongs to (e.g. github:octocat)")
	label := fs.String("label", "", "free-text note")
	why := fs.String("why", "", "revoke: abuse or closed (the key can still ask for its unused balance back) or leaked (it cannot: a person refunds the owner)")
	fs.Parse(args[1:])
	path := filepath.Join(*data, "keys.json")
	switch args[0] {
	case "create":
		if *owner == "" {
			return errors.New("key create needs -owner")
		}
		k, tok, err := CreateKey(path, *owner, *label)
		if err != nil {
			return err
		}
		fmt.Printf("id:    %s\nowner: %s\nkey:   %s\n\nThe key is shown only this once; only its hash is stored.\n", k.ID, k.Owner, tok)
	case "revoke":
		if fs.NArg() != 1 {
			return errors.New("key revoke needs the key id")
		}
		if err := RevokeKey(path, fs.Arg(0), *why); err != nil {
			return err
		}
		fmt.Println("revoked", fs.Arg(0)+":", *why)
		if *why == whyLeaked {
			fmt.Println("Refunds this key asked for that are not being sent yet are now held; a transfer already on its way cannot be\nstopped. To pay the owner: README, \"Refunding a leaked key\".")
		}
	case "list":
		kf, err := readKeyFile(path)
		if err != nil {
			return err
		}
		today := map[string]Counts{}
		if u, err := OpenUsage(filepath.Join(*data, "usage.json")); err == nil {
			today = u.Snapshot()[day(time.Now())]
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tPREFIX\tOWNER\tLABEL\tCREATED\tSTATUS\tTODAY_TOKENS\tTODAY_REQS")
		for _, k := range kf.Keys {
			st := "active"
			if !k.Active() {
				st = strings.TrimSpace("revoked " + k.Revoked.Format(time.DateOnly) + " " + k.RevokedWhy)
			}
			c := today[k.ID]
			fmt.Fprintf(tw, "%s\t%s…\t%s\t%s\t%s\t%s\t%d\t%d\n", k.ID, k.Prefix, k.Owner, k.Label,
				k.Created.Format(time.DateOnly), st, c.Total(), c.Requests)
		}
		tw.Flush()
	default:
		return fmt.Errorf("unknown key command %q", args[0])
	}
	return nil
}

func usageCmd(args []string) error {
	fs := flag.NewFlagSet("usage", flag.ExitOnError)
	data := fs.String("data", defaultDataDir(), "data directory")
	days := fs.Int("days", 7, "how many most recent days to show")
	fs.Parse(args)
	u, err := OpenUsage(filepath.Join(*data, "usage.json"))
	if err != nil {
		return err
	}
	snap := u.Snapshot()
	var ds []string
	for d := range snap {
		ds = append(ds, d)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(ds)))
	if len(ds) > *days {
		ds = ds[:*days]
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "DAY (UTC)\tKEY\tREQUESTS\tINPUT\tOUTPUT\tTOTAL")
	for _, d := range ds {
		var ids []string
		for id := range snap[d] {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			c := snap[d][id]
			fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%d\t%d\n", d, id, c.Requests, c.Input, c.Output, c.Total())
		}
	}
	tw.Flush()
	fmt.Println("(the server writes usage.json every 5s)")
	return nil
}
