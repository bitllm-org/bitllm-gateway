package main

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
)

// baseURL is this gateway's address as the caller reached it.
func baseURL(r *http.Request) string {
	if r.TLS == nil && strings.HasPrefix(r.Host, "127.0.0.1") {
		return "http://" + r.Host
	}
	return "https://" + r.Host
}

// serveIndex is the plain-text page at /: how to use this gateway, for a
// person or an agent reading it.
func (g *Gateway) serveIndex(w http.ResponseWriter, r *http.Request) {
	base := baseURL(r)
	var models []string
	if g.sp() != nil {
		for name := range g.sp().Models {
			models = append(models, name)
		}
		sort.Strings(models)
	}
	_, daily := g.limits(&Key{}) // what a new key gets
	var b strings.Builder
	fmt.Fprintf(&b, "BitLLM pool gateway\n===================\n\n")
	fmt.Fprintf(&b, "Open-weight models served by independent hardware on the BitLLM network (https://bitllm.org).\n")
	pay, past := "pay in USDC or ETH if you need more", " past the free allowance"
	if daily <= 0 {
		pay, past = "prepay in crypto to use it", ""
		if g.billing == nil {
			pay = "ask its operator for an allowance"
		}
	}
	fmt.Fprintf(&b, "OpenAI- and Anthropic-compatible. No account, no email: get a key, %s.\n", pay)
	fmt.Fprintf(&b, "Compare before you buy, no key needed: GET https://api.bitllm.org/v1/models (prices, providers), and speed and uptime per model at https://bitllm.org.\n\n")
	if len(models) > 0 {
		fmt.Fprintf(&b, "Models (USD per million tokens%s: input / cached input / output):\n", past)
		for _, name := range models {
			p := g.sellPrice(name)
			line := fmt.Sprintf("  %s  $%g / $%g / $%g", name, p.In, p.Cached, p.Out)
			if br := g.sp().Models[name].Brand; br != "" {
				line += "  (served by " + br + ")"
			}
			if hf := g.sp().Models[name].HF; hf != "" {
				repo, adapter, both := strings.Cut(hf, "+")
				line += "\n      weights: https://huggingface.co/" + strings.Replace(repo, "@", "/tree/", 1)
				if both {
					line += "\n      adapter: https://huggingface.co/" + strings.Replace(adapter, "@", "/tree/", 1)
				}
			}
			if g.listedTEE(name) {
				line += "  [TEE at the host; this gateway still sees the text]"
			}
			fmt.Fprintln(&b, line)
		}
		if len(g.sp().Routes) > 0 {
			fmt.Fprintf(&b, "\nModels with several providers (one name; the gateway picks the cheapest that answers,\nor follow OpenRouter-style \"provider\": {\"order\", \"only\", \"ignore\", \"sort\", \"max_price\", \"allow_fallbacks\"}):\n")
			rn := make([]string, 0, len(g.sp().Routes))
			for n := range g.sp().Routes {
				rn = append(rn, n)
			}
			sort.Strings(rn)
			for _, n := range rn {
				if len(g.sp().Routes[n]) == 0 {
					continue
				}
				var parts []string
				for _, c := range g.sp().Routes[n] {
					br := c
					if ms := g.sp().Models[c]; ms != nil && ms.Brand != "" {
						br = ms.Brand
					}
					p := g.sellPrice(c)
					parts = append(parts, fmt.Sprintf("%s $%g/$%g", br, p.In, p.Out))
				}
				fmt.Fprintf(&b, "  %s  (%s)\n", n, strings.Join(parts, ", "))
			}
		}
		if daily > 0 {
			fmt.Fprintln(&b, "\nFree tokens apply to the pool's own hardware only; partner models need a prepaid balance.")
		} else if g.billing != nil {
			fmt.Fprintln(&b, "\nEvery model needs a prepaid balance, unless your key has free tokens (step 1).")
		}
		fmt.Fprintln(&b, "Check the weights: GET /v1/models gives each provider's Hugging Face repo at a commit and its weights_sha256;")
		fmt.Fprintln(&b, "download that commit and compare `bitllm hash-model DIR`. That proves what the repo holds, not what a host runs:")
		fmt.Fprintln(&b, "a BitLLM node with --audit spot-checks answers against those weights. A tee/ model's attestation proves the TEE")
		fmt.Fprintln(&b, "build your text is sealed to, not which weights it loads.")
		fmt.Fprintln(&b)
	}
	fmt.Fprintf(&b, "1. Get a key (one per address per day, shown once):\n\n    curl -X POST %s/keys\n\n", base)
	use, prepay := "Use it", "Prepay for more"
	if daily > 0 {
		fmt.Fprintf(&b, "   Each key has %d free tokens per UTC day.\n\n", daily)
	} else {
		fmt.Fprintf(&b, "   This key has no free tokens")
		if g.billing != nil {
			fmt.Fprintf(&b, ": it answers once it has a prepaid balance (step 3)")
			use, prepay = "Use it, once it has a balance", "Prepay"
		}
		fmt.Fprintln(&b, ".")
		if offer := g.walletOffer(); offer != "" {
			fmt.Fprintf(&b, "   %s\n   (for agents: GET %s/wallets)\n", offer, base)
		}
		fmt.Fprintln(&b)
	}
	fmt.Fprintf(&b, "2. %s.\n\n   Claude Code:\n    ANTHROPIC_BASE_URL=%s ANTHROPIC_AUTH_TOKEN=<key> ANTHROPIC_MODEL=<model> claude\n\n", use, base)
	fmt.Fprintf(&b, "   OpenAI clients: base URL %s/v1, API key <key>.\n\n", base)
	if bl := g.billing; bl != nil {
		chains := make([]string, 0, len(bl.chains))
		for n := range bl.chains {
			chains = append(chains, n)
		}
		sort.Strings(chains)
		cur := "USDC"
		if _, ok := bl.ethChain(); ok {
			cur = "USDC or ETH"
		}
		fmt.Fprintf(&b, "3. %s (%s on %s; the pool keeps %g%% of each top-up as its fee,\n   token prices are the providers' own):\n\n", prepay, cur, strings.Join(chains, ", "), bl.TopupFee*100)
		fmt.Fprintf(&b, "    curl -H \"Authorization: Bearer <key>\" -d '{\"usd\":10,\"chain\":\"ethereum\",\"currency\":\"USDC\"}' %s/billing/invoice\n\n", base)
		fmt.Fprintf(&b, "   Send exactly the amount it returns, in one plain transfer, from any wallet or exchange. It is credited\n")
		fmt.Fprintf(&b, "   after the chain confirms it. Balance: GET %s/billing with the key.\n", base)
		if cur != "USDC" {
			fmt.Fprintf(&b, "   With \"currency\":\"ETH\" you send ETH instead and hold ETH. Prices stay in USD; each request is paid\n")
			fmt.Fprintf(&b, "   from USDC first, then from ETH at the Chainlink ETH/USD price of that moment. Any wallet works,\n")
			fmt.Fprintf(&b, "   smart wallets (Safe, smart accounts) and exchanges included.\n")
		}
		if bl.MaxBalance > 0 {
			fmt.Fprintf(&b, "   A key holds at most $%d. Money sits in the pool's wallet until used: that is trust in\n   this pool, so the cap keeps what anyone could lose small. A refund you\n   asked for counts until it is sent.\n", bl.MaxBalance/1e6)
		}
		fmt.Fprintf(&b, "   Unused balance back: POST %s/billing/refund {\"address\": \"0x...your wallet\", \"chain\": \"ethereum\"}.\n", base)
		fmt.Fprintf(&b, "   At least $%.2f of USDC or %s ETH; the transfer's network fee is taken from it. GET %s/billing shows its progress.\n", float64(minUnits)/1e6, strings.TrimRight(fmtETH(minGwei), "0"), base)
		fmt.Fprintf(&b, "   This works for a suspended or ended key too, unless it was ended because it leaked or was stolen,\n   or the reason is not on file: then a person sends the balance to its owner.\n")
		fmt.Fprintf(&b, "   Sent automatically, usually within an hour, USDC as USDC and ETH as ETH; a promise of this pool,\n   not a contract guarantee.\n\n")
	}
	fmt.Fprintf(&b, "Selling tokens: any BitLLM host can join by itself, no contract: https://github.com/bitllm-org/bitllm-gateway/blob/main/PROVIDERS.md\n\n")
	b.WriteString(g.privacyText())
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprint(w, b.String())
}
