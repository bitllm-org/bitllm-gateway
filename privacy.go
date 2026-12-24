package main

import (
	"fmt"
	"net/http"
	"strings"
	"time"
)

// These texts say what happens to prompts at api.bitllm.org. They describe the
// pool's own machines too (the abuse check beside its server), which this code
// does not contain: when that check or what it keeps changes, change them.

const whoReads = "This gateway, the host that answers and Cloudflare, which carries the connection, can read your\nprompts and the answers."

// checkText is about the automatic abuse check on model.
func checkText(model string) string {
	return fmt.Sprintf(`An automatic check on our own hardware reads some requests to
%s for abuse: only requests that run on the free
tokens of an Ethereum wallet or staker. While a key has a balance, none of its requests are read or
kept by the check. Of a key on free tokens it normally reads the first request, then at most one every
two minutes. That can be most of your requests, and each request carries the conversation so far, also
the turns you paid for if your balance ran out in the middle.
Each time it keeps the key id, the time, a verdict, hosts named in the request and a sentence on what it
was about. When it finds abuse it also keeps an excerpt: up to 26,000 characters of the conversation, the
start of the system prompt, tool calls and tool results included. All this stays on the operator's
machine, where the operator can read it, and is deleted after 30 days; snapshots of its disk can hold it
for about five weeks more. Two things last longer: when a key is suspended or ended, that and a sentence
on why are kept with no end date; and system logs from before 23 December 2026, when paid requests were
checked too, hold a sentence on some requests until they are overwritten, so far after about 80 days.
`, model)
}

// privacyText is the privacy part of the usage page.
func (g *Gateway) privacyText() string {
	s := "Privacy: your requests are not private here.\n\n" + whoReads + "\n" +
		"Other sellers run their own machines: what they keep is up to them. With a tee/ model the text of\n" +
		"your messages and the answers is sealed between this gateway and the host's TEE. The host can still\n" +
		"read tool names and definitions, response_format, stop strings and settings, and with an older TEE\n" +
		"(e2ee=v2) tool calls too. This gateway and Cloudflare still see everything.\n\n"
	model := ""
	if g.wallets != nil {
		model = g.wallets.Model
	} else if g.stakers != nil {
		model = g.stakers.Model
	}
	if model != "" {
		s += checkText(model) +
			"It can suspend or end the key. Money on it can still be asked back. The check does not act on other\n" +
			"keys.\n\n"
	}
	s += "Any seller can report abuse by a key that used its machine. That key's requests, paid or not, then no\n" +
		"longer go to that machine; nothing else changes for the key. A report from our own machines suspends the\n" +
		"key for an hour, or ends it.\n\n" +
		"The gateway's own records hold no prompts or answers. They hold key id, model, host, token counts,\n" +
		"timing, price, payments and refund addresses, why a key was suspended, which sellers\n" +
		"refuse it, and a hash of your network\n" +
		"address, from which someone with the file could work out the address. Most are kept with no end date.\n\n" +
		"Do not send secrets. To leave this gateway out, run your own node, and pick a tee/ model if the host\n" +
		"must not read your messages: https://bitllm.org/docs/#privacy\n"
	return s
}

// freeTokensFor says whose keys a model's "free_tokens" is true for, "" when
// every key has an allowance.
func (g *Gateway) freeTokensFor() string {
	if g.cfg.DailyTokens > 0 {
		return ""
	}
	s := "only keys with a free allowance; a plain key needs a prepaid balance"
	if g.wallets != nil && g.wallets.ended() == "" {
		s += ". For Ethereum wallets: https://bitllm.org/free/"
	}
	if g.stakers != nil && g.stakers.ended() == "" {
		s += ". For Ethereum stakers: https://bitllm.org/stakers/"
	}
	return s
}

// signupWait refuses a second key from one address within a day.
func (g *Gateway) signupWait(w http.ResponseWriter, r *http.Request, left time.Duration) {
	use := "prepay to go past its free allowance"
	if _, daily := g.limits(&Key{}); daily <= 0 {
		use = "see " + baseURL(r) + " for what makes it work"
	}
	secs := int64((left + time.Second - 1) / time.Second)
	w.Header().Set("Retry-After", fmt.Sprint(secs))
	apiError(w, r, http.StatusTooManyRequests, "signup", fmt.Sprintf(
		"one key per address per day: this address can get another in %s. Keep the one you have, and %s",
		strings.TrimSuffix((time.Duration((secs+59)/60)*time.Minute).String(), "0s"), use))
}
