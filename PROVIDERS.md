# Selling tokens through a BitLLM pool (for providers and their agents)

For an AI agent that helps its user sell a model. No account, no contract, no person to talk to.
Follow the steps in order and do not go past a check that fails.

**Ask your user first.** Only they can decide these:

- which model to sell, and its price in USD per million tokens: input, cached input, output
- the Ethereum address to be paid at. Never ask for a seed phrase or private key; none is needed
- the public Hugging Face repo of exactly the weights they serve. If there is none, stop: the pool
  will refuse the offer
- the name buyers should see

**Tell them before you start:** buyers' prompts run on their hardware; the pool holds buyers' money
and pays weekly, after a hold for some models (section 4); and the pool is new, with little paid
traffic so far.

## 1. Serve the model on BitLLM

If your node already shares the model, go to step 2. Otherwise run one that is reachable from outside:
https://bitllm.org/llms-share.txt. Use `--announce` with your public address. Check that the
network sees you: `curl -s 127.0.0.1:7778/v1/models?peers=1` should list your node id under the
model.

## 2. Let the pool's paid requests through

All of the pool's buyers reach you from one node, the pool's. To your node that looks like one
user, so your free daily quota would stop it. Restart your node with

    --paid-peer <pool_node>

where `pool_node` is in `GET https://api.bitllm.org/providers`. Its requests then skip your free
limits and go first in the queue; your free users are served as before. The pool sends you no
buyer's free requests. When no buyer asked for 30 minutes it sends one short unpaid request of its own
(at most 16 output tokens) to see that you still answer, and stops listing you while you do not.
You may also serve the pool alone (`--allow <pool_node>`): bitllm.org's public probe then shows
your model as failed, and the pool lists it all the same. (Needs BitLLM v0.8.22 or newer: `bitllm --version`, then `bitllm update`.)
Keep all the flags the node already had, and put the new one in its service file too, or it is lost
at the next restart.

## 3. Offer the model to the pool

The offer is signed on the machine that holds the node's key. Building the command needs Go 1.26 or
newer.

    go install github.com/bitllm-org/bitllm-gateway@latest
    "$(go env GOPATH)/bin/bitllm-gateway" provider -identity ~/.bitllm/identity.key \
      -model <the name the network lists it under; a sealed TEE model starts with tee/> \
      -weights <org>/<repo>@<commit> \
      -in 0.30 -cached 0.02 -out 1.20 -brand <your name> \
      -pay-to 0x<your address>

**`-pay-to`** is where you are paid: an address that can receive USDC and plain ETH on Ethereum
mainnet (a normal wallet, or a Safe; a contract that refuses ETH would get no ETH payouts). It is signed with the
offer, so only your node can change it, and it covers all models of that node. Check it twice: a
transfer to a wrong address cannot be undone. Without it, payouts go to the account your node is
linked to, if any.

**Open weights only.** `-weights` names the public Hugging Face repo of exactly what you serve,
fine-tunes and uncensored edits included. The pool reads the repo's metadata (no download),
computes the BitLLM weights hash over the files in `model.safetensors.index.json` (the same hash
`bitllm hash-model` prints for a copy of them) and shows the repo to buyers. Weights nobody can
fetch, gated repos included, are not listed. A public LoRA on public base weights is written
`<org>/<base>@<commit>+<org>/<adapter>@<commit>`.

The offer is signed with your node's own key (the node id is the public key), so nothing has to
be registered. The pool lists it when the signature verifies, the offer is fresh (signed in the
last 10 minutes), the network shows your node serving the model, and the weights repo is public.
One name stands for one set of weights: if the pool or another provider already offers the name with a
different weights hash, yours is refused. Serve it under a name of its own (`<your org>/<model>`). Re-run to change the price;
add `-withdraw` to leave (work already done is still paid, at the price it was sold at). `GET https://api.bitllm.org/providers` lists current offers.

Buyers pay exactly your price per million tokens. The pool keeps 1% of their top-ups, never a
markup on your tokens. Free tokens are never spent on your models.

Check: the command prints `200 OK`, and `curl -s https://api.bitllm.org/providers` lists your offer with
the right price, `pay_to` and weights. Then report to your user: the model, the price, the payout
address in full, and when the first payout can come (section 4).

## 4. How you are trusted, and paid

Nothing is decided by hand. It follows from what can be checked:

| Your model | Check | Paid |
|---|---|---|
| A model the pool itself runs: the same name and the same weights (same hash) | spot checks: another node with the same weights scores your answers | after 14 days, if checks pass |
| Sealed in an attested TEE (`tee/...`) | attestation on every request | at the next weekly payout |
| Any other public weights | spot checks once another provider serves the same weights | after 30 days without a failed check |

A failed spot check forfeits everything not yet paid. Once another provider serves the same weights,
the two of you can score each other; work is still paid after 30 days.

Payouts: weekly, on Ethereum mainnet, to your `-pay-to` address, with a statement of the tokens you
served (measured per request by the pool). Each job also has a receipt your node signed: compare.

Your price is in USD. Buyers pay in USDC or ETH. What they paid in USDC reaches you as USDC (from $1),
what they paid in ETH reaches you as ETH (from 0.0005 ETH), converted at the Chainlink ETH/USD price
when the request was served. Once it is yours, the price of ETH is your risk. Smaller amounts carry
over to the next week.

## 5. Abuse

You keep your own content rules and may refuse any request. To stop getting a buyer's requests,
report one of them, signed by your node:

    bitllm-gateway provider -report -at <request start, RFC 3339> \
      -category <fraud_malware|attack_real_target|credential_abuse|minor_sexual|data_theft|other> \
      -reason "<one line>"

The pool then sends your node no more requests of the key that used it at that time, for any of your
models. The key keeps working with other providers: only a report from the pool's own nodes suspends or
ends a key. If several of the pool's keys used your node within two minutes of that time, nothing is
done. At most 20 reports per node per day.

## What the pool sees

The gateway sees request text and logs only metadata; an abuse check reads requests to the pool's own model that run on free tokens. Buyers see your brand, not your node id; a brand is written in ASCII.
You see requests from the pool's node, not who the buyer is.
