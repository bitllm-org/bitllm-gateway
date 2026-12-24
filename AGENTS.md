# AGENTS.md

For an AI agent changing the code of this repository. If you only want to use the gateway, read
[README.md](README.md). If you want to sell a model through it, read [PROVIDERS.md](PROVIDERS.md).

## What this is

A public API front for one BitLLM node. It checks the caller's key, picks a provider, forwards the
request, counts tokens, charges the key's prepaid balance and records what each provider is owed.
It is one Go binary, one package, standard library only: do not add dependencies. The network itself (nodes,
relays, receipts) is another repository, [bitllm-org/bitllm](https://github.com/bitllm-org/bitllm).

**This repository is public.** No keys, hostnames, addresses of machines, customer data or
unfixed weaknesses in code, tests, commits or pull requests.

## Where things are

| file | what it does |
|---|---|
| `main.go` | commands and all `serve` flags; start and stop |
| `proxy.go` | the request path. `serveAPI` is the heart: key, limits, hold, forward, count, charge, log. It refuses in several separate places (key, address, whole gateway, free slots), each with its own status and `Retry-After` |
| `route.go` | which providers may answer a request, in what order (`candidates`) |
| `meter.go`, `textbytes.go` | read token counts and text size from a copy of the answer |
| `store.go`, `signup.go` | keys, usage per day, `POST /keys`, the shared free pool |
| `billing.go`, `eth.go` | balances, holds, invoices, refunds, the chain watcher; ETH prices and payments |
| `payouts.go`, `work.go` | the pool spec (`PoolSpec`, `LoadSpec`), the work log, what providers are owed |
| `settle.go` | the separate `settle` command: sends refunds and payouts |
| `specwatch.go` | reloads the pool spec while running |
| `provider.go`, `hf.go` | signed offers and abuse reports from providers; checks their public weights |
| `hosts.go`, `models.go` | which hosts answer; `/v1/models` with prices |
| `stakers.go`, `linked.go`, `wallets.go`, `ethsig.go` | free tokens for Ethereum stakers and wallets; signature checks |
| `abuse.go` | acts on verdicts of a check that runs outside this repository, when they name a key |
| `index.go`, `privacy.go` | the plain-text page at `/` and what it says about privacy |

## Verify a change

Use the Go version in `go.mod` (`mise.toml` pins it). From the repository root:

```sh
gofmt -l .                              # under 1 s; must print nothing
go vet ./...                            # a few seconds the first time; must print nothing
go test -count=1 ./...                  # about 10 s plus the first build; must end in "ok"
go test -count=1 -run 'TestDailyCap' .  # one test, while you work
```

CI runs the same with `go test -race` on every pull request and push to main, in about a minute.
Leave the race run to CI if your machine is small. Merge only when CI is green.

To see the real binary answer, without a node (use any free ports):

```sh
D=$(mktemp -d); go build -o "$D/gw" .
"$D/gw" serve -data "$D" -listen 127.0.0.1:18899 -admin 127.0.0.1:18896 \
  -upstream http://127.0.0.1:1 -network-json "" &
sleep 1
curl -s 127.0.0.1:18899/          # the usage page
curl -s 127.0.0.1:18899/healthz   # {"ok":false,...} with status 503: there is no node behind it
kill %1; wait; rm -r "$D"
```

Tests need no network. They use a fake node (`newFakeUpstream` and `newFixture` in `gateway_test.go`),
fake chain RPCs and a fake `cast`. So they do not cover a real node or model, a real chain or wallet,
the TLS proxy or tunnel in front (streaming through it, client addresses), or the abuse check outside
this repository. If you touch one of those edges, say in the pull request what you did not test.

A fix comes with a test that fails without it. The names `invariants_*`, `security_regress_test.go` and
`metering_regress_test.go` hold rules about money: if one fails, the change is wrong, not the test.
Put a new test next to the tests of the same subject, whatever the file is called (`hard*`, `review*` are old review rounds).
`hard2_test.go` can hold an upload open. If another test pins a value you change, look up why before you edit it.

## Going live and going back

Merging deploys nothing. The operator does it:

1. Build the binary from a green main. Keep the binary that is running now, and its flags.
2. Put the new binary in place and restart. On SIGTERM the server gives running requests 30 s, cuts
   the rest off, and waits up to 15 s more for their charges to be written. Do not kill it harder.
3. Check `/healthz`, `/`, `/v1/models` and one small request with a test key. Watch the log.

To go back, put the old binary and its old flags back and restart: an unknown flag stops the start.
Keep the data directory as it is. Restoring an older copy of it would lose payments and charges made since.
An older binary drops JSON fields it does not know when it saves, so a change to a stored format must
say in its pull request what going back needs (example: the end of "Refunding a leaked key" in the README).

Prices, models and providers live in the pool spec, not in code. A running gateway reloads the file
within about 5 s; a file that does not load is logged and the last good one stays in force.
Ending a key takes effect in about a second. Neither needs a restart.

## Principles

A change that breaks one of these is not merged, even when the tests pass.

- **Paid requests are not content-policed.** No keyword bans, no prompt filters. The gateway does not read
  prompts for their meaning, and never logs or stores prompts or answers: it parses the request and counts text.
  A separate check outside this repository reads some requests that run on free tokens only; `tagKey` marks them.
  Never mark a request of a key with a balance. If this changes, `privacy.go`, `README.md` and
  `PROVIDERS.md` must change with it.
- **A seller speaks for its own machine.** Its report keeps a key away from that machine and does nothing else to
  the key. Only the pool's own nodes, or a verdict that names the key, may suspend or end one.
- **Never silently swap the model.** The buyer gets the model they named or a clear error. Another
  provider may answer only for the same model. Do not add a fallback to a different one.
- **Charge as reported, never more than reserved.** The serving node reports the tokens. The gateway holds
  the worst case before a paid request starts and never charges past that hold. It estimates only
  when the report is missing or lower than the text it saw. Errors are not charged.
- **Pay out only what was earned.** No payment or work line counts twice, also after a crash. Buyers'
  money is never spent on payouts or gas.
- **Open weights only.** Every listed model names a public Hugging Face repo at a fixed commit.
- **The node stays hidden.** Only the paths in `apiRoutes` are forwarded; the admin listener stays local.
- **Bound what strangers can send.** Keys and node ids are free, so every new endpoint, map and cache needs a cap.

## Pull requests

Branch from main; one change per pull request. Say what changes for a buyer or a provider. When a caller can see the change (a status, header, limit, price or text), update
`README.md`, `PROVIDERS.md` and the texts the server prints (`index.go`, `howTo` in `stakers.go`
and `wallets.go`) in the same pull request, where they mention it. Plain sentences, no em dashes. Commit with a GitHub noreply address.
