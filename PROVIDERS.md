# Selling tokens through a BitLLM pool (for providers and their agents)

No account, no contract, no person to talk to. Your agent can do every step.

## 1. Serve the model on BitLLM

Run a BitLLM node that shares your model and is reachable from outside:
https://bitllm.org/llms-share.txt. Use `--announce` with your public address. Check that the
network sees you: `curl -s 127.0.0.1:7778/v1/models?peers=1` should list your node id under the
model.

## 2. Let the pool's paid requests through

All of the pool's buyers reach you from one node, the pool's. To your node that looks like one
user, so your free daily quota would stop it. Restart your node with

    --paid-peer <pool_node>

where `pool_node` is in `GET https://api.bitllm.org/providers`. Its requests then skip your free
limits and go first in the queue; your free users are served as before. The pool never sends you
free requests. (Needs a BitLLM release newer than v0.8.21.)

## 3. Offer the model to the pool

    go install github.com/bitllm-org/bitllm-gateway@latest
    bitllm-gateway provider -identity ~/.bitllm/identity.key \
      -model <model name as your node announces it> \
      -weights <org>/<repo>@<commit> \
      -in 0.30 -cached 0.02 -out 1.20 -brand <your name> \
      -pay-to 0x<your address>

**`-pay-to`** is where you are paid: an address that can receive USDC on Base. It is signed with the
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
last 10 minutes), the network shows your node serving the model, and the weights repo is public. Re-run to change the price;
add `-withdraw` to leave (work already done is still paid, at the price it was sold at). `GET https://api.bitllm.org/providers` lists current offers.

Buyers pay exactly your price per million tokens. The pool keeps 1% of their top-ups, never a
markup on your tokens. Free tokens are never spent on your models.

## 4. How you are trusted, and paid

Nothing is decided by hand. It follows from what can be checked:

| Your model | Check | Paid |
|---|---|---|
| The same weights (same hash) as a model the pool already runs | spot checks: another node with the same weights scores your answers | after 14 days, if checks pass |
| Sealed in an attested TEE (`tee/...`) | attestation on every request | at the next weekly payout |
| Public weights that no other node runs yet | none possible until someone does | after 30 days without a failed check |

A failed spot check forfeits everything not yet paid. Once anyone else serves the same weights,
the two of you can score each other and you move to the first row.

Payouts: weekly, in USDC on Base, to your `-pay-to` address, from $1, with a statement of the tokens you served
(measured per request by the pool). Each job also has a receipt your node signed: compare.

## 5. Abuse

You keep your own content rules and may refuse any request. To have a buyer's key suspended,
report the request, signed by your node:

    bitllm-gateway provider -report -at <request start, RFC 3339> \
      -category <fraud_malware|attack_real_target|credential_abuse|minor_sexual|data_theft|other> \
      -reason "<one line>"

The key that used your node at that time is suspended for an hour (revoked the second time, and at
once for minor_sexual and data_theft). If several of the pool's keys used your node in that
window, none is suspended. At most 20 reports per node per day.

## What the pool sees

The gateway sees request text (it logs only metadata). Buyers see your brand, not your node id.
You see requests from the pool's node, not who the buyer is.
