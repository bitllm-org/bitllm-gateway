# bitllm-gateway

A public API front for one BitLLM node. It lets developers try BitLLM from
Claude Code, Cline or any OpenAI/Anthropic client with just an API key and
nothing installed. It runs at https://api.bitllm.org.

- **Use models:** `curl https://api.bitllm.org` prints how to get a key and pay.
- **Sell your model's tokens:** give your agent [PROVIDERS.md](PROVIDERS.md).

    user --HTTPS + key--> [TLS: Caddy / Cloudflare] --> bitllm-gateway --> bitllm node gateway (127.0.0.1:7778, --gateway-key) --> p2p network

What it does:

- Forwards only `POST /v1/chat/completions`, `POST /v1/completions`,
  `POST /v1/messages` and `GET /v1/models`. The node's dashboard and account
  endpoints (`/`, `/account`, `/members`, ...) are never reachable; they get a 404.
- Accepts the user's key as `Authorization: Bearer <key>` or `x-api-key: <key>`,
  strips it, and sends the node's `--gateway-key` instead. It also strips
  `Origin`, `Referer`, `Cookie` and `X-Forwarded-*`, and sets `Host` to the
  upstream's, because the node refuses non-local hosts and cross-origin requests.
- Applies per-key limits: max concurrent requests (default 2) and a daily cap of free
  tokens (default 2,000,000, resets 00:00 UTC). Tokens are counted from the
  response `usage` in both OpenAI and Anthropic shapes, streamed or not
  (Anthropic `cache_*_input_tokens` count as input). SSE is metered on a copy
  as it passes through: nothing is held back. A 2xx response that carries no
  usage is charged at 4 bytes per token, which overcounts on purpose.
- Refuses over-limit requests with 429 and `Retry-After`, using the error shape
  of the endpoint: Anthropic `{"type":"error","error":{"type":"rate_limit_error",...}}`
  on `/v1/messages`, OpenAI `{"error":{"type":...,"code":"daily_token_cap"|"concurrency_limit"}}`
  elsewhere. A key with no daily allowance and no balance gets 402 without
  `Retry-After` (`billing_error`, `insufficient_balance`): waiting does not help it.
  Anthropic shape is also used on `/v1/models` for Anthropic SDK callers.
- Filters `/v1/models` to models whose public probe
  (`https://data.bitllm.org/network.json`) is `ok` or `busy`. The probe file
  is cached for 2 minutes. If it cannot be fetched, the upstream list is
  served unfiltered and the fetch is retried after 30 seconds.
- Goes by its own node instead for a model bound to one host, as every offer is:
  a host may serve the pool and turn strangers, the public probe included, away.
  The model is listed when that host answered a buyer, or a request of the
  gateway's own, in the last 90 minutes. It is neither listed nor routed to after
  two of the gateway's own requests in a row failed, or when the network no
  longer shows the host serving it. The gateway asks (at most 16 output tokens,
  not in the work log) after 30 minutes without an answer, sooner after a failure,
  at most 100 times a day per offer and 1000 in all.
- Refuses `tee/` models (400) unless the pool spec lists them. The gateway's own
  node does the sealing, so the gateway sees the plaintext either way.
- Streams without buffering and stops the upstream request when the client
  disconnects.
- Logs one JSON line per request with metadata only: time, key id, method,
  path, model, stream, status, input/output tokens, whether they were
  estimated, cancelled, latency. Prompts and completions are never logged here.
  At api.bitllm.org an abuse check beside the pool's own server reads requests to the
  pool's own model that run on a wallet's or staker's free tokens, often most of them, and keeps
  notes and excerpts for 30 days. The gateway marks those requests for it (`tagKey`); requests of a
  key with a balance are not marked and not read: see `privacy.go`.
- `POST /keys` a second time within a day gets 429 `signup_limit`, with the time left
  in `Retry-After`, also after a restart. For that the gateway keeps an HMAC of the address (IPv6:
  of its /48) and the time in `signup-seen.json` and deletes both after a day. The secret is
  `signup.secret` in the data directory. In `/v1/models`, `free_tokens_for` says whose keys `free_tokens`
  is for, where new keys have no allowance.
- Adds to each provider in `/v1/models` the public Hugging Face repo of its
  weights at a commit (`weights`) and their `weights_sha256`. Anyone can
  download that commit and compare with `bitllm hash-model DIR`. That proves
  what the repo holds, not what a host runs: a BitLLM node with `--audit`
  spot-checks answers against those weights. A `tee/` model's attestation
  proves the TEE build your text is sealed to, not which weights it loads.
  The hash covers every weight file in the repo (the files in
  `model.safetensors.index.json` when it has one), so a repo with several
  GGUF quants hashes all of them, not only the one served.
  Offers must name such a repo; the pool's own models set `hf` and
  `weights_sha256` in pool.json.
- Serves `GET /healthz` without a key: 200 `{"ok":true}` when the upstream
  node answers, otherwise 503. The upstream check runs at most every 5 seconds.

It is a single Go binary with no dependencies outside the standard library.

## Run

    go build -o bitllm-gateway .          # Go 1.25+; `mise.toml` pins 1.26
    ./bitllm-gateway key create -owner github:octocat -label "first key"
    BITLLM_GW_UPSTREAM_KEY=<node --gateway-key> ./bitllm-gateway serve

Then point a client at it:

    ANTHROPIC_BASE_URL=http://127.0.0.1:8899 ANTHROPIC_AUTH_TOKEN=<key> \
      ANTHROPIC_MODEL=deepseek-v4.1-flash-1214-uncensored claude
    # OpenAI clients: base URL http://127.0.0.1:8899/v1, API key <key>

Claude Code also sends background requests (titles, summaries) to its "small
fast model". Set `ANTHROPIC_DEFAULT_HAIKU_MODEL` to a BitLLM model too. Those
requests count against the same concurrency and token limits.

## Admin CLI

    bitllm-gateway key create -owner WHO [-label TEXT]   # prints the key once
    bitllm-gateway key revoke -why abuse|closed|leaked ID   # live within ~1s, no restart
    bitllm-gateway key list                              # with today's usage
    bitllm-gateway usage [-days N]                       # tokens per key per UTC day

Every command takes `-data DIR` (env `BITLLM_GW_DATA`, default `./data`).

Storage is two JSON files, chosen over SQLite to keep a stdlib-only single
binary:

- `keys.json` (mode 0600) holds the SHA-256 of each key, never the key itself.
  Keys are 256 random bits, so a fast hash is enough. Writers (the CLI, and later
  sign-up) hold an `flock` and replace the file atomically. The server only
  reads it and reloads it when its mtime or size changes. Each key can override
  the defaults with `max_concurrent` / `daily_tokens` (edit by hand for now).
- `usage.json` is written only by the server: every 5 seconds and at shutdown.
  It keeps 35 days, so the CLI sees counts up to about 5 seconds late.

**Sign-in seam:** the proxy authenticates through the `Authenticator`
interface (`store.go`). GitHub sign-in should be a separate small handler or
service that checks the account (age, one key per account) and calls
`CreateKey(path, "github:<login>", ...)`, then shows the key once. Nothing in
the proxy needs to change. Revoking a key is also how a bitllm-guard ban is
applied.

## Config

| flag | env | default |
|---|---|---|
| `-listen` | `BITLLM_GW_LISTEN` | `127.0.0.1:8899` |
| `-upstream` | `BITLLM_GW_UPSTREAM` | `http://127.0.0.1:7778` |
| `-upstream-key` | `BITLLM_GW_UPSTREAM_KEY` | empty (use the env var; flags show in `ps`) |
| `-max-concurrent` | `BITLLM_GW_MAX_CONCURRENT` | `2` |
| `-daily-tokens` | `BITLLM_GW_DAILY_TOKENS` | `2000000` |
| `-network-json` | `BITLLM_GW_NETWORK_JSON` | `https://data.bitllm.org/network.json` (empty = no filter) |
| `-network-ttl` | | `2m` |
| `-data` | `BITLLM_GW_DATA` | `./data` |

## Tests

    go test -race ./...

The unit tests run against a fake upstream (httptest). They cover:

- auth, both key headers, revocation, and that the upstream sees its own key
- the route allowlist and refusal of `tee/` models
- usage counting for OpenAI and Anthropic, streamed and not, including a usage
  chunk split across writes and CRLF framing
- the estimate when a response carries no usage
- that streams are not buffered and that client cancellation reaches the upstream
- the daily cap and the concurrency cap, each in both error shapes
- model filtering, network.json caching and the unfiltered fallback
- health, and that keys are hashed at rest and usage survives a restart

## Known limitation: every gateway user is one peer

All requests through the gateway reach hosts from the gateway node's one
peer id. Hosts cannot tell gateway users apart, so:

1. per-peer quotas and open slots on hosts treat all gateway users as one client;
2. one abusive key can get the gateway node banned by the abuse guard
   network-wide, which cuts off every gateway user;
3. hosts cannot ban an individual abuser.

The MVP's answer is option A from the design doc. The gateway enforces its own
per-key limits here, a bitllm-guard verdict becomes a key revoke, and the
gateway node is invited or exempted on our own servers (ring, Studio). Other
hosts see it as one heavy member. A real fix needs a protocol change: either a
per-key pseudonym that hosts can quota and deny (option B), or a node id per
key (option C, rejected).

Users must also be told that the gateway, and the host for non-tee models, can
read their requests. For privacy or volume, they should run their own node.

## Left for production

- **TLS:** put Caddy (`gw.bitllm.org { reverse_proxy 127.0.0.1:8899 }`) or a
  Cloudflare tunnel in front. Disable response buffering for SSE (Caddy streams
  by default; on Cloudflare use a tunnel or check that SSE is not buffered).
  Set a long proxy read timeout for streamed answers.
- **Sign-up:** GitHub OAuth, minimum account age, one key per account, and a
  "key shown once" page on bitllm.org.
- **Deploy:** a small VPS, not seed1/seed2. Run a normal `bitllm` node there
  with `--gateway 127.0.0.1:7778 --gateway-key …`, with this binary under
  systemd, and invite the node or exempt it on our own hosts.
- **Abuse:** apply bitllm-guard verdicts per key (auto-revoke). The guard rules
  are not ported here.
- **Usage limits:** limits are per process, so one instance only, or move
  counters to a shared store. The cap is checked before a request, so one
  request can overshoot it. Usage reported only at the end of a stream is
  counted when the stream ends. Concurrency 429s are immediate and not queued.
- **Upstream errors** pass through in the node's `{"error":{"message":...}}`
  shape, even on `/v1/messages`.
- `/v1/messages/count_tokens` is not offered, because the node does not serve
  it.
- Metrics and alerting (the logs are JSON lines on stdout, ready for journald
  or Loki).

## Pool A: who did the work, and what they are owed

The gateway is also the first BitLLM pool (design: `bitllm-plan/design-summary-2026-12-17.md`).
Each answered request adds one line to `work.jsonl` in the data directory: model, the provider node
(from the node's `X-Bitllm-Peer` header), tokens, and speed measured here, never taken from the
provider (time to first token and tokens per second, for streams). It has the key id, no prompt and no text.

    bitllm-gateway payouts -spec pool.json              # what is owed now
    bitllm-gateway payouts -spec pool.json -hand 0xADDR # before paying an address by hand: register it
    bitllm-gateway payouts -paid ID -tx 0x...           # after: its transaction, into the ledger
    bitllm-gateway payouts -undo ID -not-sent           # nobody sent it: settle pays it

prints what each provider is owed for all unsettled work before `-to` (default today). `payouts-ledger.json`
has how far each provider and model is paid, so no work is
paid twice and held work comes back in a later statement. **Never pay by hand what is not registered**: settle
could be paying it too. No answer to an undo or a registration (the gateway stopped): do not pay, look at the lists first. What is registered settle leaves alone, and `-paid` needs both RPCs to confirm the
transaction and that it sends the amount to the address in one plain transfer. Give `-hand` the same `-data`, `-spec` and `-node` as settle, and one transaction per payout. `pool.example.json` shows the spec: the pool's standard models
(weights hash, quant, engine family: MLX 4-bit and NVFP4 of the same weights are separate entries),
pay per million tokens in the fast and economy lane, and the fast bar (max time to first token, min
tokens per second). A running gateway reloads the `-spec` file within ~5 s of a save, no restart: a
price change applies to requests from then on, each request is paid at the pay of the moment it was
served, and a file that does not load keeps the last good spec. Rules:

- Only work by a provider that passed the spot checks of the pool's own node (`bitllm --audit`,
  `GET /audits`) for that model is paid. Unchecked or suspect: held until the checks pass.
  Non-standard model, or no provider named: forfeited. The pool's own hardware
  (`trusted_providers`) is paid without checks or holdback.
- Holdback: work from the last `holdback_days` is held, not paid. A provider that fails spot checks
  for any model forfeits everything in the statement. That includes its attested (`tee`)
  and `trusted` models and held work; `trusted_providers`, the pool's own hardware, are not affected. Nobody is
  paid while the pool's node does not report spot checks (it needs `--audit`).
- `settle-forfeits.json` keeps the failed checks and what was forfeited for them: the work, the amounts in USD
  and ETH, and an id. A person is told. If it was a mistake, `payouts -restore ID` registers those amounts to be
  paid by hand, as `-hand` does; after an `-undo`, run `-restore` again.
- A 1% spot check only deters a cheat that saves
  a little on every request (a coarser quant, a cut context) if getting caught costs far more than
  the one checked request.
- Payout address = the node's claimed owner (`GET /credits`); unclaimed nodes are listed by node id.
- `payouts` moves no money: it prints the statement. `settle -payouts` pays it from the pool wallet.

## Crypto prepayment (no company, no card)

With `-pay-to 0x...` the gateway takes USDC and plain ETH on Ethereum mainnet (USDC on more chains
with `-chains`) to that one address, and keeps a prepaid balance per key in `billing.json`: USDC
(micro-USD) and ETH (gwei).

    curl -H "Authorization: Bearer $KEY" -d '{"usd":10,"chain":"ethereum","currency":"USDC"}' https://GATEWAY/billing/invoice
    # -> {"pay_to":"0x...","amount":"10.003417","chain":"ethereum","token":"USDC",...}
    curl -H "Authorization: Bearer $KEY" -d '{"usd":10,"chain":"ethereum","currency":"ETH"}' https://GATEWAY/billing/invoice
    # -> {"pay_to":"0x...","amount":"0.00671230","amount_wei":"6712300000000000","token":"ETH",...}
    curl -H "Authorization: Bearer $KEY" https://GATEWAY/billing      # balance, invoices, price of each model

- The amount has a unique tail (below one cent), so any wallet or exchange withdrawal works and
  nothing needs signing. Send exactly that amount in one transfer; a late payment still counts for
  48 hours after the invoice expires (by block time). At most 3 unpaid invoices per key.
- **ETH** is never turned into dollars. An ETH invoice is about the USD amount at the Chainlink
  ETH/USD price, in whole 0.0001 ETH plus a unique tail of 10-gwei steps; paid, it is credited as ETH.
  Before a paid request starts it holds its worst case against the balance, in one locked step: input
  at the body's size in bytes (a token is at least a byte), output at its `max_tokens`, lowered to what
  the balance covers, less the free tokens reserved for it. When several providers may answer, each gets
  its own output limit and one the balance does not cover is not tried. The serving node reports usage, so the gateway holds it to those bounds and
  never charges past the hold; a provider is paid at most what the buyer was charged. `n` and
  `best_of` are dropped. Parallel requests that the balance does not cover get 402.
  Prices stay in USD per million tokens: a request is paid from USDC first, then from ETH at the feed's
  price of that moment (read through both RPCs, which must agree within 2%; no price newer than 3 h,
  no ETH payments or invoices). The work log records the ETH part of each charge, and a pass-through
  provider is paid that part in ETH. So the pool holds no ETH of its own beyond its 1% fee: the buyer
  bears the price while ETH sits in the balance, the provider after it was earned. The watcher reads
  every block whole for transfers to the pool address, and also checks the pool's balance after each
  block: what it rose beyond the block's own transactions (and withdrawals) arrived inside a contract
  call, from a Safe, a smart account or an exchange's batch, and is matched by amount like any payment
  (`paid_tx` is then `internal:<block>`). The second RPC works the same sum out on its own and must
  get the same amount. Two such payments in one block add up to one amount and go to a person, as do
  blocks too old for the RPC's state (after a long outage): both are listed in `/admin/unmatched`.
- A transfer that matches no invoice (e.g. an exchange rounded the amount) is kept as unmatched:
  `curl -H "X-Admin-Token: $BITLLM_GW_ADMIN_TOKEN" 127.0.0.1:8896/admin/unmatched`, then
  `curl -H "X-Admin-Token: $BITLLM_GW_ADMIN_TOKEN" -H 'Content-Type: application/json' -d '{"tx":"0x...","key":"k_..."}' 127.0.0.1:8896/admin/assign`.
  The admin listener is local only and needs the token; never route it through the tunnel. Transfers under $0.50 are ignored entirely.
- The watcher polls public RPCs every 30 s, credits after 12 (Ethereum), 40 (Arbitrum) or
  20 (Base) confirmations, and rescans an overlap below its cursor every round, so an RPC node that
  lags once cannot lose a payment. A second RPC run by someone else must show the same transfer. It reads logs only; the gateway holds no private key.
- Free tokens come first, and tokens paid from the balance do not use them up. They are counted per key, per client address (IPv6 by /48) and for all keys
  together (`-free-pool`). A request reserves its input (estimated) and output limit before it starts, more
  only where a small balance would not cover it; a free request's `max_tokens` is lowered to what is left. Past them, a
  key with a positive balance keeps going, gets `-paid-concurrent` slots and pays `-price-in`,
  `-price-cached`, `-price-out` per million tokens. A key owing more than a cent is refused until
  it prepays. A stream the client cuts is still charged for what it
  received: with no count from the server, one token per six characters or per event, whichever is
  more, which is on the buyer's side.

### Partner models

A pool can sell a partner's model next to its own hardware. Each entry in the spec's `models`
may set:

- `price_usd_per_m` (`in`, `cached_in`, `out`): what buyers pay for that model, e.g. the
  partner's ask plus the pool's margin. Empty = the gateway's `-price-*` defaults.
- `verify`: `spot_check` (default: paid after the pool node's checks pass, with the holdback),
  `trusted` (a partner under agreement, paid without checks), `tee` (served sealed in a TEE whose
  attestation the node checks on every request).
- `holdback_days`: overrides the pool's holdback for that model.
- `brand`: shown to buyers (usage page, `X-Pool-Provider` response header).

Partner models keep their own names on the network (`lyber/...`, `phala/...`), so only that
partner serves them. List one only with the partner's agreement.

### One model, several providers (OpenRouter conventions)

- `routes` in the spec maps a buyer-facing model name to the network models that may serve it,
  one per provider: `"routes": {"deepseek-v4.1-flash-1214": ["deepseek-v4.1-flash-1214-uncensored",
  "lyber/deepseek-v4.1-flash-1214-abliterated"]}`. Route only the same weights, or name the route
  so buyers know the provider may change behaviour.
- A provider's offer joins the route of its model name only when its `weights_sha256` equals that of
  every model the spec has there, so set `weights_sha256` on yours. An offer with other weights than
  the spec, or than another provider's active offer of that name, is refused with the reason.
- Buyers may send OpenRouter's `provider` object: `order`, `only`, `ignore` (brands or network
  names), `sort` (`price` default, `throughput`, `latency`, from measured speed), `max_price`
  (`prompt`, `completion`, USD per million) and `allow_fallbacks` (default true). When a provider
  cannot answer before anything reached the buyer, the next one is tried.
- Prices pass through: a partner model with `pass_through` is sold at its `price_usd_per_m` and the
  partner is paid exactly that. The pool's income is `-topup-fee` (default 1%) of each top-up.
- Free tokens apply only to models marked `free` (the pool's own hardware). A key without a
  balance is routed to those only; partner models need a prepaid balance (402 otherwise).
- A `free` model must name the pool's node that serves it: `net_model` (its name on the network)
  and `peer` (one of `trusted_providers`). The network routes by name, and anybody may serve a name.

### Free tokens for Ethereum stakers

`bitllm-gateway stakers -out stakers.json` asks a public beacon node for every active validator and
keeps the withdrawal addresses with at most 320 ETH (`-max-eth`). `serve -stakers stakers.json` then
gives each of them `-stakers-daily` free tokens a day on `-stakers-model`, until `-stakers-until`,
within `-free-pool` for all keys together. Set `-free-concurrent` below what the node serves at
once: to the node the whole gateway is one peer, so free requests would otherwise queue in front of
the buyers who pay.

- `GET /stakers` explains it, for people and agents. `GET /stakers?address=0x...` returns a text to
  sign, and `POST /stakers` with the signature returns the key. Plain wallets sign with
  `personal_sign`; contract wallets such as Safe are asked on chain (EIP-1271, `-stakers-rpc`).
- The withdrawal address can stay offline: with `tx=0x...` a linked wallet signs instead. The link is
  a transaction from before the snapshot: the validator's deposit (the wallet that paid it signs), or
  a direct transfer of at least 0.1 ETH between the two. A linked wallet can claim for one address
  only, and the withdrawal address itself can always replace its key. The nodes in `-stakers-rpc` are
  tried in order and must keep old receipts.
- One key per address. A newer signature replaces the secret and keeps the usage, balance and any
  suspension. A revoked key stays revoked.
- The key's owner is a keyed hash of the address. The salt is `stakers.salt` in the data directory:
  back it up, because with a new salt every address could claim again.

### Free tokens for crypto wallets

`serve -wallets -wallets-block N` gives a key to any Ethereum address that held at least
`-wallets-min-eth` (0.1) at block N: `-wallets-daily` (2 million) free tokens a day,
`-wallets-concurrent` (2) requests at a time, on `-wallets-model` (default `-stakers-model`), within the
same `-free-pool` and `-free-concurrent` as stakers. `bitllm-gateway snapshot-block -at 2026-12-01T00:00:00Z`
prints the block and the `-wallets-block-time` to show people.

- The balance at the snapshot block counts, never today's: otherwise one coin moved from wallet to
  wallet would claim many times. Each lookup is one `eth_getBalance(address, N)` on the nodes in
  `-stakers-rpc`, which must serve old state (archive). The answer is kept in memory: it never changes.
- `GET /wallets` explains it, `GET /wallets?address=0x...` checks and returns a text to sign,
  `POST /wallets {"address","issued","signature"}` returns the key. The signature is `personal_sign`,
  or EIP-1271 for a contract wallet. `chain` (default `ethereum`) names the chain: another chain is
  another `walletChain` in wallets.go (parse, show, message, signed, held).
- One key per address, shared with the stakers' offer: an address in the stakers' snapshot gets the
  stakers' terms here while their offer runs, and keeps its staker key either way.
- The owner is `wallet:` and a keyed hash under `stakers.salt`. The pool guard acts on `wallet:`
  keys as on `staker:` ones.
- `/wallets/funnel` counts, per UTC day, how far people got: `open`, `connect`, `sign_rejected` and
  `copied` come from the page (once per client address a day), `check`, `eligible`, `sign_failed`,
  `claimed` and `error` from the gateway. No address is kept. Stored in `funnel.json`.

### Acting on abuse

`-guard-verdicts FILE -pool-node ID` follows the verdicts of a checker that runs outside the
gateway. A ban with a `key` suspends that key for an hour, and revokes it the second time (at once for
sexual content involving minors and for stolen personal data). A ban without one is only logged.

`POST /providers/report` is a provider's signed report of a request it served. From one of
`trusted_providers` it suspends or revokes the key by the same rules. From any other node it only stops
sending that key's requests to that node (`refused_by` in `keys.json`, at most 50 nodes per key): no
suspension, no strike. When no other provider fits the request, the buyer gets 403 `provider_refused`.
A spec model without `peer` goes to any node that serves its name, so it cannot be kept from one.
Reports are counted per node and per address (20 a day each) and for the pool (500 a day).

### Balance cap and refunds

- `-max-balance` (default $100): a key's balance plus its unpaid invoices plus the refunds it
  asked for that are not sent yet may not pass it. Money sits in the pool wallet until used, so this
  bounds what anyone could lose if the pool vanished. Only a new invoice is refused, and the answer
  says what can be topped up now and after the refund; a payment that arrives is always credited.
- `POST /billing/refund {"address": "0x...", "chain": "ethereum"}` moves a key's unused balance (not
  held by requests in flight) into a refund to an address the buyer names: paying back to the
  address a top-up came from would often reach an exchange hot wallet. Each currency comes back as
  itself. A revoked key can still do this and `GET /billing`, nothing else, when its `revoked_why`
  is `abuse` (what the abuse checks write) or `closed`; `leaked`, or no reason on file, needs a person
  (below). `POST /admin/assign` works for revoked keys. The hourly `settle -refunds` run pays refunds
  from the pool wallet (below); by hand it is
  `GET /admin/refunds`, then by hand: `POST /admin/refunds/hand {"id"}` (settle leaves it alone from then on),
  send it, `POST /admin/refunds/paid {"id","tx"}`; not sent after all: `/admin/refunds/hand
  {"id","undo":true,"not_sent":true}`. This is a promise, not a
  contract guarantee; the contract escrow (x402 batch-settlement) is the plan once there are paying users.

### Refunding a leaked key

`key revoke -why leaked ID` stops whoever has the key from asking for its balance, and holds refunds it
asked for (`"held": true` in `GET /admin/refunds`). `leaked` cannot be changed back. The key itself proves
nothing here: ask for a signature from the wallet that paid the top-up, or from the wallet or staker
address the key was given to. Then, on the admin listener:

1. `POST /admin/refunds/cancel {"id"}` for each held refund, eleven seconds after the revoke at the earliest, puts it back on the balance. One with
   `"sending"` went out or may have, so it cannot be cancelled unless its transfer failed on chain (below).
   Check its transaction (without one, the pool
   wallet's history). Only if it certainly did not pay and can no longer land, add
   `{"kind":"refund","id":"...","stage":"failed"}` as a line to `settle-journal.jsonl`, then cancel it. Do not
   pay the owner before that is certain.
2. `POST /admin/refunds {"key","chain","address"}` refunds the balance to the owner; settle pays it. To send
   any refund by hand instead, stop `bitllm-settle-refunds.timer` until it is marked paid.

A binary from before 2026-12-23 knows none of this and would pay held refunds. Before going back to one,
stop `bitllm-settle-refunds.timer` and cancel them.

### Settling with no person involved

`bitllm-gateway settle` pays only from what the pool wallet holds beyond buyers' money (balances,
unpaid refunds, payments waiting to be confirmed or matched), gas included; a payout that would dip
into buyers' money waits, and so does a payout to an address with an earlier payout in the journal
but not in the ledger (a crash between the two) until a person reconciles it. ETH the owner sends for gas
matches no invoice, so it is unmatched (a buyer's, as far as settle knows) until declared the pool's own:
`curl -H "X-Admin-Token: $T" -H "Content-Type: application/json" -d '{"tx":"0x..."}' 127.0.0.1:8896/admin/keep`. It pays from the pool wallet (USDC and ETH, signed by Foundry's `cast` from the
wallet's 12 words, which are never logged):

- `-refunds` (hourly timer): every refund buyers asked for, to the address they named.
- `-payouts` (weekly timer): each provider owner's statement on Ethereum mainnet (`-chain`), at least `-min-payout`
  (default $1; less carries over), and the ETH part at least `-min-payout-eth` (0.0005). USDC and ETH
  settle apart, so one failing never pays the other twice. `-skip` lists the pool's own owner
  addresses: settled, not sent.
- Refunds go back in the currency paid: USDC as USDC, ETH as ETH. Each pays its own transfer's
  network fee: when it is asked for, the gateway reads gas on both RPCs (the dearer, at least 0.1
  gwei), adds half, and takes 65,000 gas (USDC) or 21,000 gas (ETH) at that price from the refund;
  the answer shows the fee. settle sends it only while gas is at or under that price (after a week,
  whatever it is), so topping up and asking back, again and again, costs the pool nothing. A
  balance smaller than its fee is not refunded until gas is cheaper.

A journal (`settle-journal.jsonl`) records each transfer before and after it is sent. A transfer
that never left (no gas, RPC down) is retried next time; one that left with an unknown result is
never resent, and counts as paid once both RPCs show its receipt with success, in the same block and
deep enough; a later run then writes it into the ledger. Until that is known the work it was for is not
paid again, whatever address its provider names meanwhile, and a person is told once after an hour, as of
one that was started an hour ago and has no transaction (a run was cut short, or a person is paying it by hand).
A run waits ten minutes at most for a transfer to be mined. The next one goes out only when both RPCs show the
wallet's earlier transfers mined or gone, so a stuck one delays the rest on its chain but is never doubled; a
person is told once when nothing could be sent there for an hour. To free it, send 0 ETH from the wallet to itself
with the stuck transfer's nonce and a higher fee; the stuck payment itself stays held.
A transfer that was dropped, and whose nonce another transaction of the wallet has used, can no longer land. A person can
have it sent again by naming that transaction: `POST /admin/refunds/retry` or `/admin/payouts/retry
{"id","tx","replaced_by"}` (the lists below show the transfer's nonce). It is refused unless both RPCs show the other transaction with
that nonce and final, and no receipt of the transfer. A refund can be cancelled instead on the same proof, `POST /admin/refunds/cancel
{"id","replaced_by"}`: one or the other, never both. If the other transaction went to the same address, both are refused, unless it is on
record as having paid exactly another refund or payout there. If it was this payment with a higher fee, record it with `POST /admin/refunds/paid {"id","tx"}` or `payouts -paid ID -tx`, with the
transaction that landed. The journal keeps the evidence. Transfers of a version before this have no nonce on record and stay held.
`settle-owed.json` says whose work each open payout is for. A payout of a version before it has no such
note: a person is told, and unpaid work from before that payout waits until a note is added by hand, under the
payout's id from `GET /admin/payouts`: `{"who": address, "amount": its units in USD or ETH, "to": the day,
"chain": ..., "settle": {"NODE\u0000MODEL": time}}`,
with the time of the last work it paid for at that node and model (from the statement of that day). **Before going back to a version without it, that file must
be empty (`{}`) or absent**, or the weekly payouts must stay off
until the newer version is back and has emptied it: the older one never does. One that failed on chain (both RPCs show
status 0 in the same, final block) moved no money and waits for a person, who is told once (the
program named in `BITLLM_GW_ALERT` gets the text; without it only the log). `GET /admin/refunds` and
`GET /admin/payouts` show it with `"failed_on_chain": true` and its transaction. Then
`POST /admin/refunds/retry {"id","tx"}` or `POST /admin/payouts/retry {"id","tx"}` has the next settle
run send it again, or `POST /admin/refunds/cancel {"id"}` puts a refund back on the key's balance.
Sending again and cancelling is one choice, once: after a retry a refund can be cancelled only when the new
transfer has failed on chain as well and every earlier one still cannot land. If its key is ended as leaked in
between, it is neither sent nor cancelled and stays held for a person to sort out by hand. Each
looks at the chain again first, and refuses while the outcome is not certain. Without gas on a chain nothing is sent
on it. `GET /payouts` publishes every settled statement with its transactions.
