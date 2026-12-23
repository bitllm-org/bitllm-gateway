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

// checkText is about the automatic abuse check on model.
func checkText(model string) string {
	return fmt.Sprintf(`An automatic check on our own hardware reads some of the requests to
%s for abuse, from paid and free keys alike.
Each time it keeps a verdict with a sentence on what the request was about. When it finds abuse it
also keeps an excerpt of the conversation. Both stay on the operator's machine, where the operator
can read them, and are not deleted automatically.
`, model)
}

// privacyText is the privacy part of the usage page.
func (g *Gateway) privacyText() string {
	s := "Privacy: your requests are not private here.\n\n"
	s += "This gateway and the host that answers can read your prompts and the answers.\n"
	if g.cfg.ClientIPHeader == "CF-Connecting-IP" {
		s += "So can Cloudflare, which carries the connection to this gateway.\n"
	}
	s += "Other sellers run their own machines: what they keep is up to them. With a tee/ model your messages\n" +
		"are sealed between this gateway and the host's TEE: the host cannot read them, this gateway can.\n\n"
	model := ""
	if g.wallets != nil {
		model = g.wallets.Model
	} else if g.stakers != nil {
		model = g.stakers.Model
	}
	if model != "" {
		s += checkText(model) + "It can suspend or end a free key, not a paid one.\n\n"
	}
	s += "The gateway's own records hold no prompts or answers, only metadata: key id, model, token counts, timing,\n" +
		"price, and a hash of your network address.\n\n" +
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
