# claude-proxy

[![CI](https://github.com/p4u/claude-proxy/actions/workflows/ci.yml/badge.svg)](https://github.com/p4u/claude-proxy/actions/workflows/ci.yml)
[![GHCR](https://img.shields.io/badge/ghcr.io-claude--proxy-blue?logo=docker)](https://github.com/p4u/claude-proxy/pkgs/container/claude-proxy)
[![License: AGPL v3](https://img.shields.io/badge/License-AGPL%20v3-blue.svg)](./LICENSE)

A sticky multi-subscription HTTP proxy for [Claude Code](https://docs.claude.com/en/docs/agents-and-tools/claude-code/overview).
It pools multiple Claude subscription OAuth credentials, assigns each new
conversation to one of them via usage-aware weighted selection, and pins that
conversation to the chosen credential (persisted across restarts); a long-lived
pin may move to a substantially better-provisioned Anthropic subscription after
an API header notice (`REBALANCE_SESSIONS`).

> [!WARNING]
> **Research and educational proof-of-concept.** This project exists
> exclusively to study and document the security and authentication model
> of Claude Code's subscription tokens. It is **not** a product, **not**
> intended for production use, and **not** intended to enable circumvention
> of any service's terms of use. See the [Disclaimer](#disclaimer) below
> before running any of this code.

---

## Why

Claude Code authenticates against your Pro / Max / Team / Enterprise
subscription with an OAuth Bearer token stored in `~/.claude/.credentials.json`.
A single token has a per-account usage cap. If you legitimately own multiple
subscriptions (CI, separate work/personal accounts, …) and want to use them
from one machine without juggling environment variables, you need a router
that:

- holds the OAuth credentials for you,
- keeps refreshing them so they don't expire,
- transparently swaps the `Authorization` header on every outbound request to Anthropic,
- decides which credential a *new* conversation should bind to,
- pins each conversation to one credential so prompt caching and conversation continuity stay intact,
- automatically reroutes around credentials that hit a rate limit (`429`) or break (`401`).

`claude-proxy` is exactly that.

## Architecture

```
                          ┌─────────────────────────────────────┐
  Claude Code agent A ───►│  /v1/*                              │──► api.anthropic.com
  Claude Code agent B ───►│  • model → provider routing         │      (claude-* models)
  Claude Code agent C ───►│  • sticky conv → cred binding       │──► api.z.ai/api/anthropic
                          │  • usage-aware weighted selection   │      (glm-* models)
                          │  • 401 → refresh + retry            │──► *.xiaomimimo.com/anthropic
                          │  • 429 → mark limited + reroute     │      (mimo-* models)
                          └─────────────────────────────────────┘
```

Each Claude Code instance is configured with `ANTHROPIC_BASE_URL` pointing at
the proxy. The proxy receives the request, picks/keeps a credential for the
conversation, replaces only the `Authorization` header (everything else passes
through unmodified — including `anthropic-beta`, `user-agent: claude-cli/...`,
`x-app: cli`, and the `"You are Claude Code"` system block that Anthropic's
OAuth backend requires), and streams the SSE response back unchanged.

The proxy itself **never performs OAuth.** Operators run `claude /login` once
per subscription, then import the resulting `.credentials.json` into the
proxy. From then on, the proxy refreshes access tokens on its own
(`grant_type=refresh_token` against `https://platform.claude.com/v1/oauth/token`)
to keep them alive.

## Features

- **Multiple providers** — Anthropic subscriptions, OpenAI-compatible custom
  hosts, [Z.AI GLM](https://docs.z.ai/devpack/tool/claude) coding plans, and
  [Xiaomi MiMo](https://mimo.mi.com/docs/en-US/tokenplan/integration/claudecode)
  token plans in one pool. Their models appear in Claude Code's `/model` picker
  and are selectable transparently.
- **Sticky binding** — each Claude Code conversation pins to a single credential (the binding is persisted across restarts); a long-lived pin may move to a substantially better-provisioned Anthropic subscription after an API header notice; `REBALANCE_SESSIONS=0` disables it.
- **Usage-aware weighted selection** for new conversations: each credential's score combines its configured weight with its live 7-day usage headroom and how close that window is to resetting, and a credential that has hit either the 5h or the 7d limit is excluded entirely. Default weights: `max`/`team`/`enterprise` = 5, `pro` = 1.
- **Automatic refresh** — proactive (every 60 s if `expires_at < now+5min`) and reactive (on `401` retry once with a fresh token).
- **Automatic reroute** — when a pinned credential becomes permanently invalid (`expired`/`revoked`), the conversation auto-rebinds to a healthy credential.
- **Rate-limit awareness** — `429` from Anthropic flips the credential to `limited` and excludes it from new-conversation selection until `Retry-After` elapses (heals automatically).
- **Downstream auth** — single shared bearer token enforced on `/v1/*` and `/admin/*`, configurable via `.env`.
- **Pretty logging** with per-credential color so multiple parallel conversations are visually distinguishable, plus `text` and `json` formats.
- **Admin API** for inspection (credentials, conversations, distribution stats).
- **Single static binary** (~22 MB), pure Go, no CGO, SQLite for state. Distroless Docker image with `make`-driven workflow.

## Quick start (Docker, recommended)

Requires `docker` (with the `compose` plugin) and `make`. **No Go toolchain
needed** — the published image at
[`ghcr.io/p4u/claude-proxy`](https://github.com/p4u/claude-proxy/pkgs/container/claude-proxy)
is built and pushed by CI on every commit to `main`.

```bash
git clone https://github.com/p4u/claude-proxy.git
cd claude-proxy
make env                         # generates .env with current UID/GID + auth token
make pull                        # pulls the latest GHCR image
make up                          # starts the proxy
make health                      # → {"ok":true}
```

Pin a specific version in `.env` for production:

```dotenv
CLAUDE_PROXY_IMAGE=ghcr.io/p4u/claude-proxy:v0.2.0
```

Or build from source if you've changed the code:

```bash
make build                       # builds locally; sets the same image tag
make up
```

Now import a credential. For each Claude subscription you want in the pool:

### Generating credentials (do this once per account)

> [!IMPORTANT]
> Each subscription account needs its **own isolated login** in a dedicated
> directory. Never share a `credentials.json` between the proxy and a local
> `claude` installation. Anthropic issues a new refresh token on every renewal
> and immediately invalidates the old one — two consumers of the same token
> chain will fight, and whichever loses ends up with a permanently revoked
> credential.

```bash
# 1. Log in using a dedicated config directory — one per account.
#    This keeps the proxy's token chain completely separate from your
#    local claude installation.
CLAUDE_CONFIG_DIR=~/cp-creds/acct-A claude /login
#    Follow the browser prompt to authenticate with the Claude account
#    you want to add to the pool.

# 2. Copy the resulting credentials into ./creds (the proxy's bind mount).
#    Use cp, not mv — keep the original as a fallback until import succeeds.
cp ~/cp-creds/acct-A/.credentials.json ./creds/acct-A.json
chmod 600 ./creds/acct-A.json

# 3. Import into the pool. The proxy verifies the credential is alive and
#    performs an immediate token refresh before storing it.
make import FROM=acct-A.json LABEL=acct-A

# 4. Once import succeeds, delete the original file. The proxy now owns
#    the token chain; any other user of the same file will cause revocation.
rm -f ~/cp-creds/acct-A/.credentials.json
```

> [!WARNING]
> After a successful import the proxy **owns** that refresh token chain.
> Delete the source `credentials.json` and never use `CLAUDE_CONFIG_DIR=~/cp-creds/acct-A`
> again for that account — logging in again there or running any `claude`
> command with it will rotate the refresh token and silently invalidate the
> proxy's copy, causing `401 → refresh failed: invalid_grant → revoked`.
>
> **Backup instead of re-importing:** Before wiping the database, always run
> `make export-credentials > backup.jsonl` to capture the current (rotated)
> tokens. Re-importing the original `credentials.json` after the proxy has
> been running will not work — the original refresh token is long since
> superseded.
>
> Logins added with *Sign in with Claude* carry a one-year access token, so an
> export holds tokens usable for up to a year: guard `backup.jsonl` like a
> password file. `import-bulk` restores such a login exactly as exported,
> verified against Anthropic's profile endpoint and never refreshed. The proxy
> cannot revoke a token at Anthropic: deleting or reconnecting a credential
> leaves its old token valid, and whether the account can end that session from
> its Claude settings is unverified.

Repeat for each account. Then point Claude Code at the proxy:

```bash
ANTHROPIC_BASE_URL=http://<proxy-host>:8787 \
ANTHROPIC_AUTH_TOKEN=$(make token) \
claude
```

To make the 1M-context model variants show up in Claude Code's `/model`
picker, enable gateway model discovery on the client:

```bash
CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1
```

Claude Code then fetches `GET /v1/models` from the proxy at startup, and the
proxy augments Anthropic's response with `[1m]` variants (e.g.
`claude-fable-5[1m]`, `claude-opus-4-8[1m]`) for every 1M-capable model.
Discovery only populates the picker — the *default* model is still resolved
client-side, so keep `ANTHROPIC_MODEL` / `ANTHROPIC_DEFAULT_*_MODEL` exports
(or a `model` entry in `settings.json`) if you want clients to start on a
`[1m]` variant without picking it once via `/model`. Set `MODELS_1M=0` in
`.env` to turn the augmentation off.

> **Why the picker's "Opus" row is not Opus 5 behind a proxy.** Claude Code
> drops gateway-discovered models its bundled catalog recognises (assuming its
> built-in rows cover them), and in gateway mode those built-in rows resolve
> through a per-provider alias table that pins **older** models: "Opus"
> (labelled *Opus 5*) actually selects `claude-opus-4-7`, "Sonnet" selects
> `claude-sonnet-4-6` (verified against Claude Code 2.1.259). The proxy
> counters by advertising `claude-opus-5-gw` / `claude-sonnet-5-gw` rows —
> shown as *Claude Opus 5* / *Claude Sonnet 5* in the picker — whose `-gw`
> suffix survives the client's dedup; the suffix is stripped again before the
> request goes upstream, so the wire model is the real `claude-opus-5`.
> Selecting those rows is the reliable way to use Opus 5 / Sonnet 5 through
> the proxy — they need no client configuration.

Client-side alternatives (all verified against the Claude Code 2.1.259
binary) for machines you control:

```bash
# Repin the built-in "Opus"/"Sonnet" rows — these are consulted BEFORE the
# catalog's gateway alias table, so the rows then mean what their labels say.
export ANTHROPIC_DEFAULT_OPUS_MODEL=claude-opus-5
export ANTHROPIC_DEFAULT_SONNET_MODEL=claude-sonnet-5

# Or set the session's default model outright, bypassing the picker.
export ANTHROPIC_MODEL=claude-opus-5

# Or add one custom picker row with your own label.
export ANTHROPIC_CUSTOM_MODEL_OPTION=claude-opus-5
export ANTHROPIC_CUSTOM_MODEL_OPTION_NAME="Opus 5"
```

The most thorough client-side fix is the `modelPicker` setting in
`~/.claude/settings.json` (honored from user, managed, or `--settings`
sources; project settings are ignored). It curates the picker independently
of the built-in lineup, and with `replaceBuiltInOptions` the mispinned
built-in rows disappear entirely:

```json
{
  "modelPicker": {
    "options": [
      { "model": "claude-opus-5",      "label": "Opus 5" },
      { "model": "claude-sonnet-5",    "label": "Sonnet 5" },
      { "model": "claude-fable-5[1m]", "label": "Fable 5 (1M)" }
    ],
    "replaceBuiltInOptions": true
  }
}
```

`CLAUDE_CODE_MODEL_CATALOG` / `CLAUDE_CODE_MODEL_CATALOG_URL` do **not**
help: they only control the downloaded catalog, a path that is already
disabled for gateway clients — the pinned alias table is compiled into the
binary.

Open a second `claude` in another terminal — it will be assigned a different
credential. Watch what's happening live:

```bash
make logs            # pretty, color-coded per credential
make conversations   # JSON dump of bindings
make stats
```

## Quick start (from source)

Requires Go 1.22+ (the repo currently builds with the toolchain in `go.mod`).

```bash
git clone https://github.com/p4u/claude-proxy.git
cd claude-proxy
go build -o ./bin/claude-proxy ./cmd/claude-proxy
./bin/claude-proxy creds import --from ~/cp-creds/acct-A/.credentials.json --label acct-A
./bin/claude-proxy serve --addr 127.0.0.1:8787 --db ./proxy.db --log-level debug
```

## Configuration (`.env`)

`.env.example` is the source of truth. Key fields:

| variable | default | meaning |
|---|---|---|
| `HOST_BIND` | `127.0.0.1` | host interface to bind. Use `0.0.0.0` to expose to a LAN/tailnet — only with `PROXY_AUTH_TOKEN` set. |
| `HOST_PORT` | `8787` | host port mapped to the container's `:8787`. |
| `PROXY_UID` / `PROXY_GID` | host's `id -u`/`id -g` | UID/GID the container runs as. Must own `./data` and `./creds`. `make env` syncs these to your shell. |
| `LOG_LEVEL` | `info` | `debug` / `info` / `warn` / `error`. |
| `LOG_FORMAT` | `auto` | `auto` (pretty on tty, json otherwise) / `pretty` / `text` / `json`. |
| `LOG_COLOR` | `auto` | `auto` (on whenever format is `pretty`) / `always` / `never`. |
| `PROXY_AUTH_TOKEN` | (generated by `make env`) | shared bearer token clients must send. Empty = no downstream auth (loopback only). |
| `UI_PASSWORD` | (generated by `make env`) | password for the web UI served at the root URL. Empty = UI disabled (unless SSO is configured). |
| `OAUTH_CLIENT_ID` etc. | _(empty)_ | web UI single sign-on through an OpenID Connect provider; replaces the password when set (see [Web UI](#web-ui)). |
| `UI_SECURE_COOKIES` | (empty) | force `Secure` UI session cookies. Usually leave empty — auto-detected behind Traefik. |
| `PROMPT_RETENTION_DAYS` | `7` | days to retain captured user prompts (last user message of each request only, never responses) and, for users with full capture enabled, whole conversations. `0` disables all capture. |
| `REBALANCE_SESSIONS` | `1` | Proactive long-session rebalance for direct Anthropic subscriptions, announced with an API header notice. `0` disables it; emergency failover is unchanged. |
| `CLIPROXY_API_KEY` | (generated by `make env`) | authenticates claude-proxy to the private CLIProxyAPI data API. |
| `CLIPROXY_MANAGEMENT_KEY` | (generated by `make env`) | authenticates the narrow server-side Codex account-management bridge. Never expose it to browsers. |
| `CLIPROXY_IMAGE` | pinned `v7.2.149` digest | CLIProxyAPI sidecar image. Upgrade deliberately and rerun translation/tool/streaming tests. |
| `TLS_DOMAIN` | (empty) | FQDN that resolves to this host. Setting it activates Traefik + Let's Encrypt on `:80`/`:443`. |
| `TLS_EMAIL` | (empty) | contact email for Let's Encrypt expiry notices (required when `TLS_DOMAIN` is set). |
| `TLS_CASERVER` | LE production | switch to LE staging URL while debugging to avoid rate limits. |
| `TRAEFIK_LOG_LEVEL` | `INFO` | `DEBUG` while diagnosing cert issuance. |
| `CLAUDE_PROXY_IMAGE` | `ghcr.io/p4u/claude-proxy:latest` | which container image to use. Pin a tag for production; switch to `claude-proxy:dev` if you `make build` from source. |

## Downstream auth

When `PROXY_AUTH_TOKEN` is set, all requests except `/health` must include
`Authorization: Bearer <token>`. Claude Code uses whatever is in
`ANTHROPIC_AUTH_TOKEN`, so:

```bash
ANTHROPIC_AUTH_TOKEN=$(make token) ANTHROPIC_BASE_URL=http://<proxy>:8787 claude
```

Comparison is constant-time (`crypto/subtle.ConstantTimeCompare`); `Bearer ` prefix matching is case-insensitive.

To rotate:

```bash
make rotate-token        # generates a new token in .env and recreates the container
make token               # prints the new value
```

> [!IMPORTANT]
> Always set `PROXY_AUTH_TOKEN` when `HOST_BIND=0.0.0.0` or the proxy is
> reachable beyond loopback. Without it, anyone who can reach the listener
> can spend your subscription quota.

## Per-user usage limits

Any user token can be capped: once their usage over a **rolling window** exceeds
the cap, the proxy answers their requests with a 429 until enough old usage ages
out. Users start with **no limit**, so this changes nothing until you set one.

**Set a limit** from the web UI (Users page → *Edit limit*), or from the CLI:

```bash
claude-proxy users limit utok_xxx --tokens 1M --window 24h  # 1M output tokens per rolling 24h
claude-proxy users limit utok_xxx --none                     # remove the limit
claude-proxy users list                                      # LIMIT and USED columns
```

`--tokens` accepts `K`/`M`/`G` shorthand (`500K`, `1M`, `1.5M`); `--window` uses
the usual period vocabulary (`1h`, `6h`, `24h`, `7d`, `30d`).

**What is counted?** Output tokens, and nothing else. Input, cache writes and
cache reads are ignored — cache reads in particular run hundreds of times larger
than output on a normal Claude Code workload, so including them produced a
number nobody could reason about. Output tokens are the figure already shown on
the dashboard, so a cap can be picked by looking at it. The *Edit limit* modal
shows the user's current output tokens over the selected window while you type,
so the cap is set against real traffic rather than a guess.

The window is rolling — there is no reset hour to burst against; usage falls off
continuously as individual requests pass out of the window.

**What the user sees** when they are over the cap — a standard Anthropic-shaped
rate-limit error, so Claude Code handles it the way it handles any 429:

```
HTTP/1.1 429 Too Many Requests
Retry-After: 11520
X-Router-Reason: user-quota

{"type":"error","error":{"type":"rate_limit_error","message":
 "proxy: usage limit reached - 1,000,000 output tokens per 24h (used 1,043,882). Resets at 2026-07-25 14:32 UTC (in 3h 12m)."}}
```

`Retry-After` and the reset time are computed exactly — they are the moment
enough earlier requests age out of the window, not an estimate. The
`X-Router-Reason: user-quota` header distinguishes a proxy-side quota block from
an upstream rate limit; a quota block never consumes or penalizes a credential.

> [!NOTE]
> Token counts are only known once a response finishes, so a single very large
> response can push a user past their cap; the *next* request is what gets
> blocked. The proxy never rewrites your `max_tokens` to prevent this.

## HTTPS via Traefik + Let's Encrypt (optional)

`docker-compose.yml` ships a Traefik service that terminates HTTPS for the
proxy. It activates automatically whenever `TLS_DOMAIN` is set in `.env`
(via the compose `tls` profile, which the Makefile turns on for you).

Requirements:

- A DNS A/AAAA record for `TLS_DOMAIN` pointing at this host's public IP.
- TCP `:80` and `:443` reachable from the public internet (Let's Encrypt's
  TLS-ALPN-01 challenge needs to hit `:443`).
- A real address in `TLS_EMAIL` — Let's Encrypt sends expiry notices there.

Setup:

```bash
make env          # ensures .env has TLS_DOMAIN / TLS_EMAIL placeholders
$EDITOR .env      # set TLS_DOMAIN=proxy.example.com and TLS_EMAIL=ops@…
make up           # auto-detects TLS, starts traefik on :80/:443

make tls-info     # shows status: domain, profiles, ACME storage
make logs-traefik # tail traefik logs while the cert is issued
```

While debugging DNS / firewall, switch to the Let's Encrypt **staging**
endpoint to avoid hitting production rate limits:

```bash
TLS_CASERVER=https://acme-staging-v02.api.letsencrypt.org/directory
```

Once `curl -v https://$TLS_DOMAIN/health` succeeds, switch back to the
production CA URL (default in `.env.example`) and either delete
`./data/letsencrypt/acme.json` or rename it; Traefik will then re-issue a
trusted production certificate.

When TLS is enabled, all `make` inspection commands (`make health`,
`make credentials`, …) automatically hit `https://$TLS_DOMAIN` instead of
the loopback HTTP listener. You almost certainly want to keep
`HOST_BIND=127.0.0.1` so the plain-HTTP port is not exposed alongside HTTPS.

> [!IMPORTANT]
> Always combine TLS with `PROXY_AUTH_TOKEN`. HTTPS protects the *transport*
> but anyone who learns your domain name can still reach the listener — the
> bearer token is what stops them from spending your subscription quota.

## Custom Anthropic API hosts

Anything speaking the Anthropic Messages API can join the pool — a self-hosted
model behind a translation shim, an internal gateway, another vendor:

```bash
claude-proxy creds add-custom --url http://10.0.0.5:3456 --key sk-xxx
```

or **Credentials → Add credential → Custom Anthropic API Host**. The host is probed and everything
discoverable is filled in for you:

```
probing http://10.0.0.5:3456...
  reachable      yes
  auth enforced  yes
  /v1/models     no
  count_tokens   yes
  reports model  Qwen3.6-fable
  model          Qwen3.6-fable (context unknown)
```

The **model name is discovered, not typed**: shims routinely ignore the model
you ask for and answer as whatever they front, so the proxy asks the host and
records the name it reports. Add `--model ID` (or edit the field in the modal)
to override or to declare several.

Where a host serves `GET /v1/models`, its catalogue and **context windows** are
taken wholesale. Where it doesn't, the context window is left unset rather than
guessed — a wrong window misconfigures the client's context management.

### Custom OpenAI API hosts

Choose **Credentials → Add credential → Custom OpenAI API Host** to connect a
self-hosted or third-party OpenAI-compatible endpoint. Enter the API base URL
including its version prefix (for example `http://localhost:8000/v1`) and, when
required, its bearer token. The token is stored like other API credentials and
is never returned by the management API.

The proxy discovers models from `GET /models`, verifies one with
`POST /chat/completions`, and translates Anthropic Messages requests and replies
at runtime. Text, images, system prompts, streaming, function tools/results,
stop reasons, errors, and usage counters are supported. Because Chat
Completions has no token-count endpoint, `/v1/messages/count_tokens` returns a
local estimate for context preflight; it is not used for billing. Anthropic-only
features such as signed thinking blocks and cache-control semantics cannot be
preserved by a generic OpenAI-compatible API.

Models appear in Claude Code as `claude-openai-<model>` and are restored to the
host's native model ID on the wire. The protocol-specific prefix prevents a
custom OpenAI model from colliding with Codex or a custom Anthropic host.

The models then appear in the `/model` picker like any other, and requests route
to the host that declared them. Two hosts declaring the same model name pool and
load-balance.

## Privatemode (confidential inference)

[Privatemode](https://docs.privatemode.ai) runs open-weights models (GLM-5.3,
GLM-5.3-Flash, gpt-oss-120b) inside attested confidential VMs. Prompts are
encrypted end to end by Edgeless Systems' `privatemode-proxy`, which ships as the
`privatemode-proxy` service in `docker-compose.yml`: it verifies the deployment
by remote attestation before any prompt leaves this host, and only attested GPU
workers can decrypt it. Billing is per token, by Privatemode.

```bash
make up                                          # also starts the sidecar
make add-key PROVIDER=privatemode LABEL=pm-team  # prompts for the API key
```

The key is verified with an encrypted one-token request through the sidecar.
Models appear in `/model` as `claude-pm-glm-5.3`, `claude-pm-glm-5.3[1m]`,
`claude-pm-gpt-oss-120b` and so on. Privatemode prompts are **never stored** by
this proxy, whatever the prompt-retention or full-capture settings; token counts
are still recorded for the stats. Each user gets their own prompt cache.

## OpenAI-compatible API

Agents that speak OpenAI Chat Completions (Pi, opencode, the OpenAI SDKs)
connect to `https://<your-host>/openai/v1`, using a **user token** as the API
key. It serves the providers whose upstream speaks Chat Completions natively —
Privatemode, Codex and Gemini subscriptions, custom OpenAI hosts — with models
named `<provider>/<model>`:

```bash
curl https://<your-host>/openai/v1/models -H "Authorization: Bearer $USER_TOKEN"
export OPENAI_BASE_URL=https://<your-host>/openai/v1 OPENAI_API_KEY=$USER_TOKEN
```

Requests count against the user's limit and show in their stats like Claude
Code traffic. In the web UI, **Users → Connect** shows the base URLs, the token,
the user's model list and ready-to-paste settings for env vars, curl, Pi and
Claude Code.

## GLM (Z.AI) and MiMo support

The proxy can serve [Z.AI GLM coding plans](https://docs.z.ai/devpack/tool/claude)
and [Xiaomi MiMo token plans](https://mimo.mi.com/docs/en-US/tokenplan/integration/claudecode)
alongside Anthropic subscriptions. Both expose Anthropic-compatible APIs, so no
translation layer is involved — only the base URL and the credential differ.

### Adding a key

```bash
make add-key PROVIDER=glm LABEL=zai-main PLAN=pro            # prompts for the key
make add-key PROVIDER=mimo LABEL=mimo-main ENDPOINT=sgp

# or, without docker:
echo "$ZAI_KEY"  | claude-proxy creds add-key --provider glm  --label zai-main
echo "$MIMO_KEY" | claude-proxy creds add-key --provider mimo --label mimo-main --endpoint sgp
```

**Pick the right endpoint.** MiMo runs regional clusters (`sgp`, `ams`, `cn`,
plus pay-as-you-go `payg`) and a Token Plan key works on exactly one of them —
the others reply `Invalid API Key` with no hint that the region is the problem.
Z.AI offers `global` (default) and `cn`. The endpoint is stored per credential,
so keys from different regions can share one pool.

Presets are a shortcut, not a limit: anywhere an endpoint is accepted you can
pass a full `https://` URL instead, and you can move a credential later.

```bash
claude-proxy creds set-endpoint cred_abc123 ams
claude-proxy creds set-endpoint cred_abc123 https://your-cluster.example.com/anthropic
```

The TUI does the same with `e`, and the web UI has an **Endpoint** button on
each API-key row plus a *Custom…* option in the picker. In every case the key is
**re-verified against the new endpoint before anything is written** — a wrong
choice is rejected and the credential is left exactly as it was:

```
set-endpoint: key is not usable at that endpoint: Xiaomi MiMo rejected the API key at
https://token-plan-ams.xiaomimimo.com/anthropic (HTTP 401) — check the key and that
the endpoint matches the one it was issued for
```

If the move succeeds, a credential that was sitting `revoked` because it was
originally added against the wrong cluster is healed back to `active` in the
same step.

The key is read from stdin so it stays out of your shell history and out of
`ps` output. It is verified with a live `GET /v1/models` before being stored —
a key that cannot authenticate never enters the pool. Add as many as you like;
they are balanced against each other exactly like Anthropic credentials, and
`creds set-weight` differentiates plan tiers.

The TUI (`make tui`) adds keys with `k`, and the web UI has an **Add API key**
button on the Credentials page.

### Using it

The client must be in **gateway mode** for the `/model` picker to be populated
by the proxy (see [Client setup](#client-setup-for-the-model-picker) — this is
also what the `[1m]` variants need). With that set, GLM models appear in the
picker next to the Claude ones:

```
$ curl -s $PROXY/v1/models -H "Authorization: Bearer $TOKEN" | jq -r '.data[].id'
claude-opus-4-8[1m]
claude-opus-4-8
...
claude-glm-4.7
claude-glm-5.2
```

Pick one and it just works. The proxy routes each request by the model it names:
GLM models go to Z.AI, everything else to Anthropic. Claude Code's background
haiku calls keep going to Anthropic even while your main model is GLM, each with
its own sticky credential binding.

**Why the `claude-` prefix?** Claude Code filters the gateway model list
client-side and drops any entry whose ID doesn't match `/^(claude|anthropic)/i`,
so a bare `glm-4.7` is discarded by the CLI before it ever reaches the picker.
The proxy therefore advertises GLM models under a `claude-glm-*` alias — shown
as *"GLM-4.7 (Z.AI GLM)"* so it's clear which upstream serves it — and strips
the prefix again before forwarding, since Z.AI rejects the prefixed name. The
alias never leaves the proxy, and `glm-4.7` still works for anything addressing
it directly:

```bash
# Both of these reach Z.AI and are billed to your GLM key:
curl $PROXY/v1/messages -d '{"model":"claude-glm-4.7", ...}'   # via the picker
curl $PROXY/v1/messages -d '{"model":"glm-4.7", ...}'          # direct
```

**Models you cannot use are never offered.** A provider contributes entries to
`/v1/models` only when it has a usable credential, so with no GLM key configured
no `glm-*` model appears at all. If a client asks for one anyway, the proxy
answers `503` with `X-Router-Reason: provider-unavailable` and a message naming
the provider — it never silently substitutes a different model.

### Client setup for the `/model` picker

For the proxy's model list to reach Claude Code's picker at all, the client must
run in **gateway mode**:

```bash
export ANTHROPIC_BASE_URL=https://your-proxy
export ANTHROPIC_AUTH_TOKEN=<your token>
export CLAUDE_CODE_USE_GATEWAY=1                    # ← required
export CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1 # ← required
```

**Both** are needed, and neither is sufficient alone. Claude Code only fetches
`GET /v1/models` from the configured base URL when its provider mode is
`gateway`, and it enters that mode only when `CLAUDE_CODE_USE_GATEWAY=1`
promotes `ANTHROPIC_BASE_URL` + `ANTHROPIC_AUTH_TOKEN` into a gateway
credential. With only `ANTHROPIC_BASE_URL` set, the client is in `firstParty`
mode and never requests the model list — so nothing the proxy returns can
influence the picker. `CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY` is a
second gate *inside* the gateway branch, which is why setting it by itself
appears to do nothing.

This applies equally to the `[1m]` variants from `MODELS_1M` — they reach the
picker through the same mechanism.

The discovered options are cached client-side in `~/.claude.json`
(`additionalModelOptionsCache`), so restart the CLI after adding a credential.

None of this affects **routing**: `--model glm-4.7`, `/model glm-4.7`, or
`ANTHROPIC_DEFAULT_SONNET_MODEL=glm-4.7` work in any mode, because the proxy
routes on whatever model name the request carries.

### What differs from an Anthropic credential

| | Anthropic | GLM |
|---|---|---|
| Credential | OAuth, auto-refreshed | static API key, never expires |
| `401` handling | refresh token, retry once | key marked revoked — replace it |
| Usage meters | live 5h/7d from Anthropic's usage API | none (see below) |
| Selection | weight × usage headroom | weight only |
| Model list | live `/v1/models` | live (GLM) / static catalogue (MiMo) |
| `count_tokens` | yes | yes (GLM) / 404 (MiMo) |

Neither publishes a usage/quota API and no rate-limit response headers, so there
is nothing to poll. Rather than record 0% snapshots — which the selector could
not distinguish from a genuinely idle key, making an exhausted one look like the
most attractive in the pool — GLM keys carry no usage data at all. They are
picked by weight, and a `429` marks the key limited until `Retry-After` elapses,
exactly like a rate-limited Anthropic credential.

**Tokens are still counted.** Every response is parsed for input/output/cache
tokens regardless of provider, so the dashboard charts GLM and MiMo traffic like
any other, and the Subscriptions card shows rolling 5-hour and 7-day token
totals where the utilization meters would be. There is no percentage — neither
provider publishes an allowance to measure against — and the figure only counts
traffic through this proxy, so a key used elsewhere has spent more than shown.

## Sticky binding & conversation detection

The proxy derives a stable "conversation key" per request, in priority order:

1. **`X-Router-Conversation-ID` header** — explicit override (for tests and bespoke launchers; Claude Code does not send this).
2. **`$.metadata.user_id`** from the JSON body — what Claude Code currently emits per session.
3. **`sha256(system_prompt + first_user_message)[:8]`** — stable across turns of one session.
4. **Fallback**: `sha256(remote_addr + body[:4096])[:8]`.

The first time a key is seen, it's bound to a credential via weighted RR. All
subsequent requests with the same key reuse that credential. Bindings persist
in SQLite across restarts.

| pinned credential state | next request behavior |
|---|---|
| `active` | normal forward (sticky) |
| `limited` (rate-limited) | sticky: pass `429` through to client; the credential heals when `Retry-After` elapses |
| `expired` / `revoked` / `disabled` | **auto-rebind** to a healthy active credential and continue |
| no active credential exists | `503` with `X-Router-Reason: credential-orphaned` |

### Proactive long-session rebalancing

Long-lived pins may move to a substantially better-provisioned Anthropic
subscription after an API header notice. On by default; disable with
`REBALANCE_SESSIONS=0` in `.env`, or `CLAUDE_PROXY_REBALANCE_SESSIONS=0` /
`--rebalance-sessions=false` for direct runs. Direct Anthropic subscriptions
only — the Codex sidecar and the pre-existing emergency failover (a pinned
credential that expires or gets revoked) are unchanged.

- **Dwell/cooldown** share the durable `bound_at` timestamp: a pin must be at
  least an hour old, with at most one proactive switch per conversation per
  hour. This survives restart. A separate, per-process gate allows at most one
  elective move per destination per 5 minutes and resets on restart. These
  are request-time eligibility gates, not a fixed-time scheduler.
- Source and destination must be active and resolve to the same endpoint.
  A destination **qualifies** when its token expiry is more than 5 minutes in
  the future, both 5h/7d usage ≤ 60%, its effective score is ≥ 4× the
  source's **and** (its unweighted room score is ≥ 2× **or** its weekly
  urgency factor is ≥ 4×) — the condition must hold for the two latest usage
  samples (≥ 5 min apart; latest ≤ 15 min old, older ≤ 30 min old; resets
  consistent/future when known).
- The first successful response on the old account announces the move with
  `X-Router-Rebalance: pending` and a generic `X-Router-Message`. A later
  eligible request revalidates the destination; once this conversation binding's
  earlier in-flight responses drain, the pin is switched and the header reads
  `switched`. `count_tokens` and background Haiku calls join the lease but
  never trigger a switch.
- A pending announcement expires after 15 min and is discarded on restart
  (re-announced). If the destination stops qualifying, the pending switch is
  cancelled.
- The migration may add latency: the switch waits (cancellably) for in-flight
  responses to drain — in-flight streams are never interrupted — and the prompt
  cache on the new account may need a cold rebuild. Requests with account-scoped
  files/containers/server tools are excluded from elective migration.
- In-flight tracking is local to one process, so a single serving instance is
  recommended (not cross-process safe). Claude Code does not necessarily
  display the header, and no account ID/name/usage is exposed.

### Prefer a handoff after compaction

A recognized `/compact` or automatic compaction is a preferred opportunity to
complete an **already justified** rebalance. The summary request stays on the
current account (unless emergency failover is necessary), so its full history
can still use that account's cache. It can prepare and announce a handoff; the
first confirmed compacted main request can then switch after revalidation and
in-flight draining. Compaction alone never justifies a rotation, bypasses the
one-hour cooldown, or removes a conversation's account-resource affinity.

Both detection paths are active:

- **Explicit hints:** `x-claude-code-request-class: compaction` with
  `x-claude-code-compaction: manual|auto|reactive`, followed by a `main` request
  with `x-claude-code-context-compacted`. On clients supporting gateway hints,
  optionally set `export CLAUDE_CODE_GATEWAY_HINT_HEADERS=1` **where Claude Code
  runs**, not on the proxy. No hook or client modification is required.
- **Without hints:** recognize the known Claude Code summary prompt, validate
  the successfully delivered summary, and match its normalized SHA-256 digest
  and byte length to the leading continuation wrapper on the same binding.
  A quoted marker, shorter body, failed summary, or inherited summary without
  the observed generation is not sufficient. This is conservative recognition
  of known templates (verified with Claude Code 2.1.280), not support for every
  historical or future compaction format.

Both require stable identity from `X-Router-Conversation-ID` or
`metadata.user_id`; content-hash fallback sessions are never joined across a
compaction. Helpers (`count_tokens`, Haiku, and explicitly classified auxiliary,
subagent or workflow requests) do not consume the opportunity. Retries cannot
rearm it. If no pending notice completed before the first compacted request,
the proxy keeps the pin rather than inventing an immediate move.

A summary attempt gives the resumed request a fixed **60-second preference**;
ordinary elective switching is also held while that summary is in flight.
Afterward, ordinary requests can use the existing policy, so a failed or
abandoned compaction does not stall balancing forever. Clients without detected
compaction retain ordinary rebalancing. Correlation is in memory, capped at
4,096 records and 15 minutes; restart or eviction loses only the optimization.
The detector retains hashes, not summary text, and works with prompt/full
capture disabled. Existing capture settings remain independent.

Routing activity identifies completed handoffs as `compaction-header` or
`compaction-inferred`. A smaller compacted history can reduce the new account's
cold-cache rebuild, but does not guarantee token or subscription-quota savings.
Codex/Gemini balancing and emergency failover are unchanged.

## Usage-aware weighted selection

Each credential carries an integer `weight`. Defaults derive from the
subscription tier:

| tier | default weight |
|---|---|
| `max`, `team`, `enterprise` | 5 |
| `pro` | 1 |
| (unknown) | 1 |

When a *new* conversation needs a credential, the pool scores every healthy
candidate and picks one by weighted-random draw:

```
score = weight × room_7d^1.5 × (1 + urgency)        room_7d = max(0, 1 − utilization/100)
```

The usage windows are polled from Anthropic every 10 min. The 7-day room and
the urgency term set a credential's share: the `^1.5` protects the
slow-resetting weekly quota, and urgency favours a weekly window about to reset
with allowance unspent. The 5-hour window is only a ceiling and does not weigh
the score. A credential whose latest snapshot shows **either window at ≥100%**
is excluded from selection entirely. Selection stays weighted-random (not greedy) so load
spreads smoothly across credentials and self-corrects each poll cycle.

Override the weight at import time or at runtime:

```bash
./bin/claude-proxy creds import --from ... --weight 3
make weight ID=cred_xxx W=8
```

## Interactive management (TUI)

Everything below can be driven one command at a time, but the easiest way to
manage the pool is the full-screen TUI. It runs **entirely inside the Docker
image** — the host only needs `docker`, `make`, and `bash`; no Go toolchain.

```bash
make tui
```

`make tui` is smart about where it runs:

- If the proxy container is **already running** (`make up`), it attaches with
  `docker compose exec` — the TUI runs as a second process inside the live
  container, against the same `/data/proxy.db`.
- If the proxy is **stopped**, it starts a throwaway one-off container
  (`docker compose run --rm`) that mounts the same `./data` volume, so you can
  manage credentials without the proxy being up.

It needs an interactive terminal (a TTY); it won't start from a pipe or CI job.

**Keys**

| Context | Keys |
|---|---|
| Global | `tab` switch Credentials/Users · `↑`/`↓` move · `q` quit |
| Credentials | `r` refresh token · `u` update token from a file · `w` weight · `d` disable/enable · `x` delete · `i` import from file · `p` **paste** a `.credentials.json` |
| Users | `c` create · `R` rotate token · `d` disable/enable · `x` delete |

The `p` (paste) action opens a multi-line box — paste the raw contents of a
`.credentials.json` and press `ctrl+s` to import. This avoids having to copy the
file into the `./creds` bind mount first.

Prefer to run it without Docker (e.g. a dev box with Go)? `go run
./cmd/claude-proxy tui --db ./data/proxy.db` works too.

## Web UI

For operators who'd rather click than type, the same binary also serves a
browser dashboard, embedded via `go:embed` — no separate service, no Node
toolchain on the host.

Enable it by setting `UI_PASSWORD` in `.env` (`make env` generates one for
you if it's missing) and restarting (`make up` / `make restart`). The UI is
then reachable at:

```
http://<HOST_BIND>:<HOST_PORT>/      # plain HTTP
https://<TLS_DOMAIN>/                # when Traefik/TLS is enabled — same port, no extra config
```

`make ui` prints the URL and whether `UI_PASSWORD` is currently set. Leaving
`UI_PASSWORD` empty disables the UI entirely (nothing is
mounted).

**Single sign-on instead of the password (optional).** The UI can sign
operators in through an OpenID Connect provider rather than a shared
password. Register a client at the provider with the exact callback URL
`https://<TLS_DOMAIN>/auth/callback`, then set in `.env`:

```sh
OAUTH_ISSUER=https://oauth.vocdoni.org     # the default; any OIDC provider works
OAUTH_CLIENT_ID=claude-proxy
OAUTH_CLIENT_SECRET=...                     # from the provider registration
OAUTH_REDIRECT_URL=https://<TLS_DOMAIN>/auth/callback
OAUTH_COOKIE_KEYS=$(openssl rand -base64 32)
OAUTH_ALLOWED_EMAILS=alice@vocdoni.org,bob@vocdoni.org     # the administrators
# CLAUDE_PROXY_LOGIN_DOMAINS=vocdoni.org                   # who may sign in (default)
```

With `OAUTH_CLIENT_ID` set the password login is switched off (`UI_PASSWORD`
is ignored and `/api/login` answers 404); without it nothing changes.
Sign-in and administration are separate: every verified account of a
`CLAUDE_PROXY_LOGIN_DOMAINS` domain (default `vocdoni.org`) can sign in, which
is what the claudio browser login needs, but only the addresses in
`OAUTH_ALLOWED_EMAILS` may use the web UI and its `/api` (anyone else gets
`403 not an administrator`). When `OAUTH_ALLOWED_EMAILS` is empty every
signed-in account is an administrator, as before; the proxy logs a warning
at start in that case, and it must be set before members use `claudio proxy
login`. Every administrator's domain must be in `CLAUDE_PROXY_LOGIN_DOMAINS`;
the proxy refuses to start otherwise. Sessions last 7 days.

**Features:**

- **Dashboard** — request/token/error/latency stats over a selectable window
  (1h–30d), including per-user token usage.
- **Subscriptions** — live 5h/7d utilization per credential with reset-time
  countdowns, plus historical utilization charts (the same data driving the
  usage-aware selection algorithm above).
- **Subscription value** — recorded input, output, cache-write and cache-read
  tokens grouped by provider and subscription tier (such as Max 20× or Team 5×),
  current quota-window totals, daily trends and model mix over 7/30/90 days.
  Matched changes in quota percentage estimate a workload-dependent
  **100%-quota equivalent**, with evidence counts and interquartile ranges—not
  a published token allowance. Only proxy-observed traffic is counted; Codex
  and Gemini remain gateway-level totals without per-account attribution.
  New Anthropic sign-ins/imports retain the reported tier; existing labels can
  be corrected here without changing routing weights.
- **Credentials** — the same actions as the TUI (import, enable/disable,
  refresh, re-weight, update tokens, delete), plus OpenAI Codex OAuth account
  connection and management, from a browser.
- **Plugins** — the plugins served to claudio: bundle reference, enable,
  delete, and write-only environment variables (keys shown, values never).
- **Users** — create/rotate/disable/delete per-user bearer tokens (with the
  member's e-mail when the token came from a claudio login), with
  per-user stats, a per-user prompt history, an opt-in full-conversation
  capture toggle with a message viewer and markdown export (see below), and a
  per-user usage limit with a live meter (see below).

**Prompt logging:** when `PROMPT_RETENTION_DAYS` is non-zero (default `7`), the
proxy stores the last user message of each `POST /v1/messages` request — never
model responses, trimmed to 4096 chars — so the Users page can show a per-user
prompt history. An hourly janitor purges rows older than the retention window;
set `PROMPT_RETENTION_DAYS=0` to disable capture entirely.

**Full conversation capture (per user, opt-in):** each user token carries a
`full_capture` flag, toggled from the Users page. It is **off** by default, and
`PROMPT_RETENTION_DAYS=0` overrides it (with retention disabled nothing is
captured for anyone). When on, the proxy additionally records the whole
conversation for that user — both sides — in the `conversation_message` table:
every user turn from the request's `messages` array (the Messages API is
stateless, so each request re-sends the full history) plus the assistant's
reply, reconstructed from the response stream. The Users page then offers a
message viewer and a `.md` export per conversation.

What is stored: the visible **text** of user and assistant turns, capped at
32768 characters per message. What is not: tool calls and tool results, images,
thinking blocks, system prompts, and anything from a request whose user has the
flag off. Rows share the `prompt_log` retention window and the same hourly
janitor.

Privacy caveat: this stores the literal content of conversations, including
whatever a user pastes into them — file contents, logs, credentials. Enable it
per user, with their knowledge, and keep the retention window short.

**Session model:** the UI has a single password (no per-user UI logins) —
logging in sets an `HttpOnly` session cookie good for 24h. The cookie is
`Secure` automatically when Traefik/TLS is in front of the proxy (detected via
`X-Forwarded-Proto`), or force it with `UI_SECURE_COOKIES=1`. Failed login
attempts are rate-limited per IP. See [`docs/WEBUI.md`](./docs/WEBUI.md) for
the full auth model and REST API contract.

Note: to power the per-request token figures shown in the dashboard, the
proxy now parses `model`/`usage` out of every forwarded response (SSE and
non-streaming JSON alike) and stores input/output/cache token counts in
`request_log` — this happens on the tee'd response stream and never affects
what the client actually receives.

### OpenAI Codex subscriptions

`make up` starts a pinned [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI)
sidecar on a dedicated Docker network. Its API port is not published. OpenAI
OAuth tokens are stored only under ignored `data/cliproxy-auth/`; the main
database contains one internal gateway credential so its existing sticky
routing, request logs and per-user limits keep working.

Each connected OpenAI account has its own auth file and independent OAuth
access/refresh token pair. `CLIPROXY_API_KEY` authenticates only the private
proxy-to-sidecar hop; CLIProxyAPI replaces it with the selected account's OAuth
token and never sends the internal key to OpenAI. Do not derive account tokens
from this shared internal key.

Open **Credentials → Add credential → OpenAI Codex subscription** and complete
the browser login. Do not upload `~/.codex/auth.json`.

The Codex OAuth client registers `http://localhost:1455/auth/callback`; OpenAI
does not permit replacing it with `TLS_DOMAIN`. Port 1455 is therefore bound to
host loopback only. In Web UI mode CLIProxyAPI forwards that callback to
`http://127.0.0.1:8317/codex/callback`. Because the main API port stays private,
copy the final failed loopback URL from the browser address bar into the modal.
The backend accepts either exact callback shape, verifies the OAuth state, and
passes the one-time result to the sidecar without storing it.

For a browser on another machine, forwarding port 1455 can still receive the
first callback:

```bash
ssh -L 1455:127.0.0.1:1455 <proxy-host>
```

The final `127.0.0.1:8317/codex/callback?...` redirect still needs the modal's
manual handoff unless that second loopback port is forwarded as well. Connected
accounts appear in the main Credentials table, where they can be disabled,
weighted, reauthorized, or deleted. Codex weights compete only with other
Codex accounts. GPT models are advertised to Claude Code as
`claude-gpt-*` and restored to `gpt-*` on the sidecar wire.

## claudio: browser login and plugins

[claudio](https://github.com/p4u/claudio) talks to the proxy under
`/v1/claudio` (local routes, never forwarded upstream nor written to
`request_log`). Two of them onboard a member without an admin:

**Browser login** (needs single sign-on, see [Web UI](#web-ui); without it
both routes answer 404). `claudio proxy login` calls
`POST /v1/claudio/login/start`, prints `https://<host>/claudio/login` and an
8-character code, and polls `POST /v1/claudio/login/poll` every 3 s. The
member opens the page, signs in with Google, types the code and approves it.
A verified account of a `CLAUDE_PROXY_LOGIN_DOMAINS` domain with no user
token gets one on its first approval (name = e-mail, limit =
`CLAUDIO_DEFAULT_LIMIT`, e.g. `"--tokens 1M --window 24h"`, the arguments of
`users limit`; empty = unlimited); later logins return the same token. A
disabled user is refused. Codes live 10 minutes, in memory only (a restart
drops pending logins), and only the terminal that started a login can redeem
it. The two login routes are the only `/v1/claudio` routes without a
credential; a bearer sent to them is ignored. Limits: 5 starts and 40 polls
per minute per client IP, 8 pending logins per IP, 4096 in total.

The approval page needs a browser that sends `Sec-Fetch-Site` (Safari before
16.4 does not): such a browser cannot approve a login and sees "your browser
is too old for this flow"; use a current Chrome, Firefox or Safari 16.4+.
The per-IP limits read the first `X-Forwarded-For` entry, so they are
meaningful only when the proxy is reached through Traefik (the compose
default) or another reverse proxy that overwrites that header; do not expose
port 8787 directly. A Traefik configured to trust forwarded headers from
clients (`forwardedHeaders.insecure` or `trustedIPs` covering them) defeats
the per-IP limits.

| Poll reply | Meaning |
|---|---|
| `428 {"error":"authorization_pending"}` | not approved yet |
| `429 {"error":"slow_down"}` | polled faster than every 3 s (or the IP budget is spent) |
| `200 {token,email,name}` | approved; the login is consumed |
| `410 {"error":"expired"}` / `403 {"error":"denied"}` | expired / denied (or the user is disabled) |
| `404 {"error":"unknown_code"}` | never existed, already used, or the proxy restarted |

Set `OAUTH_ALLOWED_EMAILS` to the administrators **before** members use the
browser login, or every member who signs in can use the web UI.

**Plugins.** `GET /v1/claudio/plugins` (user tokens only; admin and
anonymous get 403; `Cache-Control: no-store`) lists the enabled plugins each
member's claudio loads: a pinned bundle (a release zip of the content repo,
URL and SHA-256; the proxy never downloads it) and the environment its MCP
servers and hooks need, secrets included. Every enabled plugin's env goes to
every active user token; disabling or deleting the user is the revocation.
Manage them from the web UI's **Plugins** page (values are entered once and
never shown again) or the CLI, which opens the database directly:

```bash
claude-proxy plugins set vocdoni-internal --version 1.4.0 \
  --url https://github.com/vocdoni/skills/releases/download/v1.4.0/vocdoni-internal.zip \
  --sha256 "$(sha256sum vocdoni-internal.zip | cut -d' ' -f1)" \
  --installed-id vocdoni-internal@vocdoni
printf '%s\n' "$KB_TOKEN" "$NOTION_TOKEN" | \
  claude-proxy plugins env set vocdoni-internal VOCDONI_KB_TOKEN=- NOTION_TOKEN=-
claude-proxy plugins env set vocdoni-internal --env-file ./plugin.env   # KEY=VALUE lines
claude-proxy plugins env list vocdoni-internal                          # keys only
claude-proxy plugins list | enable | disable | delete <name>
```

`KEY=VALUE` on the command line is accepted but visible in `ps`; prefer
`KEY=-` (stdin) or `--env-file`.

## Operator workflow with `make`

```
Setup
  make help                 Show this help
  make env                  Create/upgrade .env (UID/GID/auth token)
  make token                Print the configured PROXY_AUTH_TOKEN
  make rotate-token         Generate a new token and recreate the container
  make fix-perms            chown ./data and ./creds to the host UID:GID
  make build                Build the docker image locally (source-tree dev)
  make pull                 Pull the latest published image from GHCR

Service lifecycle
  make up                   Start the proxy (and traefik, if TLS_DOMAIN is set)
  make down                 Stop and remove the container
  make restart              Restart the proxy
  make logs                 Tail logs (Ctrl-C to stop)
  make logs-traefik         Tail traefik logs (TLS only)
  make tls-info             Show TLS / Traefik status + ACME storage info
  make ps                   Container status

Interactive management (recommended)
  make tui                  Full-screen TUI to manage credentials + users.
                              Attaches to the running proxy container if one is
                              up (docker compose exec), otherwise starts a
                              one-off container sharing the same /data volume.
                              No Go on the host — runs entirely in the image.

Credentials
  make import FROM=foo.json LABEL=acct-A [WEIGHT=N]
                            Import a credential from ./creds/foo.json
  make update ID=cred_xxx FROM=new.json
                            Replace a credential's tokens from a fresh login
  make list                 List credentials with status, weight, counters
  make usage                Fetch 5h/7d usage % for all credentials from Anthropic
  make usage ID=cred_xxx    Fetch usage % for a single credential
  make disable ID=cred_xxx  Mark a credential disabled (excluded from selection)
  make rm ID=cred_xxx       Remove a credential row
  make refresh ID=cred_xxx  Refresh a credential's tokens if near expiry or revoked
  make weight ID=... W=...  Set the selection weight

User tokens (per-user bearer auth)
  make user-create NAME=alice   Create a user token (prints the bearer token)
  make user-list                List all user tokens
  make user-stats [ID=...] [PERIOD=24h]   Per-user request stats
  make user-token ID=utok_xxx   Print a user's bearer token
  make user-disable / user-enable / user-rm / user-refresh ID=utok_xxx
  (usage limits are set via the CLI or the web UI — see "Per-user usage limits")

Credential backup / restore
  make export-credentials   Dump all credentials (with current tokens) to stdout
                              e.g. make export-credentials > backup.jsonl
  make import-credentials   Import credentials from JSONL on stdin
                              e.g. cat backup.jsonl | make import-credentials

Inspection
  make health               GET /health
  make credentials          GET /admin/credentials (running service)
  make conversations        GET /admin/conversations
  make stats                GET /admin/stats
  make ui                   Print the web UI URL and whether UI_PASSWORD is set

Maintenance
  make test                 go test ./... (host, not docker)
  make clean                down + delete proxy.db
  make distclean            clean + remove image and .env
```

## CLI reference

```
claude-proxy serve [--addr :8787] [--db ./proxy.db]
                   [--auth-token TOKEN]
                   [--on-limited passthrough]
                   [--log-level debug|info|warn|error]
                   [--log-format auto|pretty|text|json]
                   [--log-color  auto|always|never]

claude-proxy tui                 [--db PATH]   # interactive management UI

claude-proxy creds import        --from FILE [--label NAME] [--weight N]
claude-proxy creds update        <id> --from FILE   # replace tokens from a fresh login
claude-proxy creds export        [--db PATH]   # JSONL to stdout
claude-proxy creds import-bulk   [--db PATH]   # JSONL from stdin
claude-proxy creds list
claude-proxy creds usage         [<id>]
claude-proxy creds usage-history [--period 1h|6h|24h|7d|30d] [<id>]
claude-proxy creds disable       <id>
claude-proxy creds rm            <id>
claude-proxy creds refresh       <id>
claude-proxy creds set-weight    <id> <weight>

claude-proxy users create        --name NAME [--email ADDR]
claude-proxy users list                        # includes each token's e-mail
claude-proxy users email         <id> <addr>   # refuses an address on another token
claude-proxy users stats         [<id>] [--period 1h|6h|24h|7d|30d]
claude-proxy users token         <id>
claude-proxy users disable|enable|rm|refresh  <id>
claude-proxy users limit         <id> --tokens 1M --window 24h | --none

claude-proxy plugins list
claude-proxy plugins set         <name> --version V --url https://… --sha256 HEX [--installed-id ID]
claude-proxy plugins enable|disable|delete <name>
claude-proxy plugins env set     <name> KEY=-… | --env-file PATH | KEY=VALUE
claude-proxy plugins env unset   <name> KEY…
claude-proxy plugins env list    <name>
```

`--auth-token` falls back to `CLAUDE_PROXY_AUTH_TOKEN` env var. All `creds`
subcommands accept `--db` (defaults to `./proxy.db`).

### Backup and restore

`creds export` outputs JSONL with current tokens (not the original import file —
tokens rotate on every refresh, so only the DB copy is valid after initial import):

```bash
# Backup
make export-credentials > backup.jsonl

# Restore after a wipe
cat backup.jsonl | make import-credentials

# Migrate to a new host
make export-credentials | ssh newhost 'cd claude-proxy && cat | make import-credentials'
```

## Admin API

Loopback by default. Honors `PROXY_AUTH_TOKEN` (the same bearer token clients
use). `/health` is always reachable so the docker healthcheck keeps working.

```
GET    /health                        → {"ok":true}
GET    /admin/credentials             list with status, weight, counters
GET    /admin/conversations           last 200 conversations
GET    /admin/stats                   totals + RR distribution
POST   /admin/credentials/:id/disable
DELETE /admin/credentials/:id
```

Sample `/admin/credentials` row:

```json
{
  "id": "cred_4b016e0489fc0ef34972e9f9",
  "label": "acct-A",
  "subscription_type": "max",
  "status": "active",
  "expires_at": "2026-05-07T05:01:55Z",
  "last_success_at": "2026-05-06T23:06:01Z",
  "last_request_at": "2026-05-06T23:05:57Z",
  "request_count": 6,
  "success_count": 6,
  "error_count": 0,
  "weight": 5,
  "active_conversations": 2
}
```

## Logging

Default `--log-format=auto` picks `pretty` on a tty and `json` when stderr is
a pipe. Pretty output renders one line per event:

```
22:48:00.449 INF [e1d300…eaaf acct-A] bind conv=u_e2e-alpha src=metadata.user_id new=true sub=max weight=1
22:48:00.699 DBG [e1d300…eaaf acct-A] upstream resp status=401 req_id=req_011…
22:48:00.920 INF [e1d300…eaaf acct-A] forwarded conv=u_e2e-alpha status=401 latency_ms=471
```

The bracketed `[<credShort> <label>]` prefix is **colorized per credential**
(stable hash of the credential ID into a fixed palette), so log lines from
the same credential are visually grouped. Levels are color-coded: dim DBG,
cyan INF, yellow WRN, red ERR.

For docker, `LOG_FORMAT=pretty` keeps colors visible through `make logs`.
Switch to `LOG_FORMAT=json` for log shippers (Loki, etc).

## Storage schema

SQLite (WAL mode, pure-Go via `modernc.org/sqlite` — no CGO):

```sql
credentials(
  id, label, subscription_type, access_token, refresh_token,
  expires_at, status, retry_after, last_success_at, last_429_at,
  last_request_at, request_count, success_count, error_count,
  weight, created_at
)

conversations(
  id, credential_id, created_at, last_seen_at, request_count, status
)

rr_cursor(k, idx)

user_tokens(
  id, name, token, status, created_at, last_used_at, full_capture,
  limit_units, limit_window_seconds,  -- per-user usage cap; 0/0 = unlimited
  email                               -- member e-mail, unique when set
)

plugins(name, version, bundle_url, bundle_sha256, installed_id, enabled, updated_at)
plugin_env(plugin, key, value)        -- secrets served to claudio
```

Tokens are stored in plaintext (file mode 0600). KMS / vault integration is
intentionally out of scope for this PoC.

## Forwarding semantics

For an Anthropic-compatible upstream the proxy changes a request only in these
places and forwards everything else as sent.

Headers:

- `Authorization` — replaced with `Bearer <bound_credential.access_token>`
- `X-Api-Key` — stripped (never mixed with OAuth)
- `X-Router-*` — stripped (router-internal headers)
- `Anthropic-Version`, `Anthropic-Beta` and `Accept-Encoding` — stripped only for
  custom OpenAI hosts and the `/openai/v1` surface, where the request is translated
- `Accept-Encoding` — stripped when the response's model name has to be rewritten
  back to the one the client asked for (Go's transport then decompresses gzip itself)

Body:

- `model` — the name shown in the picker (`claude-glm-*`, `claude-gpt-*`,
  `claude-<custom>`…) is replaced by the upstream's own
- `system` — Claude Agent SDK's identity line is removed when present, for every
  provider; a request without it goes upstream byte for byte
- custom OpenAI hosts and `/openai/v1` — translated between the Anthropic
  Messages and Chat Completions formats
- Privatemode — a per-user `cache_salt` is added to `/v1/messages`

SSE responses are passed byte-for-byte with per-chunk `http.Flusher.Flush()` so
streaming feels native. The one response change: when upstream reports a model
name other than the one the client asked for, the client's own name is restored
in it. The request body is buffered once (16 MiB cap) so the proxy can replay it
on a 401-retry with a refreshed token.

## Layout

```
cmd/claude-proxy/main.go    subcommand dispatch
internal/store/             sqlite open + schema + idempotent migrations
internal/creds/             credential model + refresh-token client
internal/ingest/            .credentials.json importer
internal/router/            conversation key derivation
internal/pool/              usage-aware weighted selection + sticky binding + janitor
internal/proxy/             forwarder, header rewrites, retries, downstream auth
internal/admin/             /admin/* JSON endpoints
internal/usertoken/         named per-user bearer tokens + request identity
internal/usage/             Anthropic usage API client, poller, history chart
internal/prettylog/         tty-friendly slog handler with per-credential color
```

## Continuous integration & releases

GitHub Actions runs on every push and pull request:

| job | runs |
|---|---|
| `lint` | `gofmt -l`, `go vet`, `golangci-lint run` |
| `test` | `go build ./...`, `go test -race -covermode=atomic ./...` |
| `image` | multi-arch (`linux/amd64` + `linux/arm64`) `docker buildx`, push to `ghcr.io/p4u/claude-proxy` — only on push to `main` and on `v*.*.*` tags |

Image tags published:

| event | tags pushed |
|---|---|
| commit on `main` | `:latest`, `:main`, `:sha-<short>` |
| tag `v1.2.3` | `:v1.2.3`, `:1.2.3`, `:1.2`, `:1`, `:latest`, `:sha-<short>` |

Pull a specific commit's build from GHCR by short sha:

```bash
docker pull ghcr.io/p4u/claude-proxy:sha-abc1234
```

Workflow file: [`.github/workflows/ci.yml`](./.github/workflows/ci.yml).
Lint config: [`.golangci.yml`](./.golangci.yml).

## Testing

```bash
make test                 # or: go test ./...
```

Covers conversation key derivation, weighted-RR distribution (asserts exact
500/100 split with weights 5/1 over 600 binds), interleaved expansion shape,
sticky binding, limited-skip on new conversations, sticky-on-limited for
existing ones, auto-rebind on permanent failure, end-to-end forwarding
through a fake upstream, 429 → limited, 401 → refresh → retry → 200 with
token rotation, and downstream auth behavior on `/v1/*`, `/admin/*`, `/health`.

### Blocking prompt suggestions (per user, opt-in)

Claude Code sends an **extra** `POST /v1/messages` per turn asking the model to
guess what you might type next — the request whose prompt opens
`[SUGGESTION MODE: ...]`. It carries the whole conversation, so it costs a real
round trip, and because the proxy records the last user message of each request,
these blocks also crowd out your actual prompts in the capture log.

Each user token carries a `block_suggestions` flag, **off** by default. When on,
the proxy answers those requests itself with an empty completion: nothing is
forwarded to Anthropic, no credential is bound, no quota is spent, and nothing
is captured. Claude Code already handles an empty suggestion as a normal
outcome, so nothing errors — the only visible change is that typing suggestions
stop appearing for that user.

```bash
claude-proxy users suggestions utok_xxx on    # stop forwarding them
claude-proxy users suggestions utok_xxx off   # back to the default
claude-proxy users list                       # SUGG column: block | fwd
```

Or flip the **Block suggestions** switch on the Users page. Suppressed requests
are still written to `request_log` with zero tokens and no credential, so you
can see how many were blocked.

Only requests whose *last* message opens with the marker match, so quoting the
suggestion prompt inside a real question is unaffected. If Anthropic renames the
marker the match stops firing and requests are forwarded as before.

### Subagents on their own subscriptions (per user, on by default)

Claude Code sends every request of a subagent (the Agent tool, workflows) with
the session's `metadata.user_id`, so without help all of a session's subagents
run on the main conversation's subscription. The proxy reads the
`X-Claude-Code-Agent-Id` header Claude Code adds to subagent requests and gives
each subagent its own sticky binding. Its first binding prefers an Anthropic
subscription the session is not already using, for the main conversation or
another live subagent, as long as one has room; with more subagents than
subscriptions they share. Forks and subagents already running start on
the session's subscription and keep its prompt cache. A subagent whose
subscription hits a usage limit moves to another active one on its next
request; the main conversation waits for claudio's switch instead.

Each user token carries a `spread_subagents` flag, **on** by default (also for
the admin token and for deployments without auth). Only Anthropic models and
subscriptions are affected.

```bash
claude-proxy users subagents utok_xxx off   # subagents share the session's subscription
claude-proxy users subagents utok_xxx on    # back to the default
claude-proxy users list                     # SUBAGENTS column: spread | share
```

Or flip the **Subagents** switch on the Users page. A subagent shows as its own
conversation in stats and captured transcripts, and its `bind` log line carries
`agent` and `family` fields.

## Operational gotchas

- **Don't reuse a `credentials.json` after import** — see [Generating credentials](#generating-credentials-do-this-once-per-account) for the full explanation. Short version: the proxy owns the token chain after import; any other consumer of the same file causes immediate revocation.
- **Back up before wiping the DB.** The original `credentials.json` will not work after the proxy has been running — the refresh token has rotated. Always run `make export-credentials > backup.jsonl` before `make clean`.
- **`HOST_BIND=127.0.0.1`** binds loopback only. If Claude Code runs on a
  different host, set `HOST_BIND=0.0.0.0` *and* set `PROXY_AUTH_TOKEN`.
- **Permission errors on `/data/proxy.db`** mean the container user (uid 65532) doesn't own `./data`. Run `make fix-perms` to fix it.
- **Refresh-token rotation is one-shot.** Anthropic invalidates old refresh
  tokens immediately on use. Two consumers of the same token chain will
  fight; whichever loses ends up `expired`.
- **Multiple Claude Code sessions on the same host with the same login**
  may emit the same `metadata.user_id` and therefore collapse onto the
  same credential. Use distinct logins / `CLAUDE_CONFIG_DIR`s, or a
  launcher that injects `X-Router-Conversation-ID` if you need
  guaranteed split routing.

## Out of scope

- KMS-backed token storage
- Multi-tenant isolation (the proxy assumes a single trusting operator)
- Anthropic API-key (`x-api-key`) credentials in the pool — only OAuth subscription tokens are pooled; `x-api-key` on incoming requests is accepted as the downstream auth token only
- Bedrock / Vertex / Foundry pass-through
- Metrics export (Prometheus / OTel)

## Disclaimer

This software is published **for research and educational purposes only**.

- It exists to document and study how Claude Code's subscription authentication
  works, as a learning resource for security researchers, students, and
  developers interested in OAuth proxy patterns and Anthropic's CLI internals.
- It is **not** a hosted service, **not** a commercial product, and **not**
  endorsed by, affiliated with, or sponsored by Anthropic.
- The author makes **no representation** that running this code is permitted
  by your Claude subscription's terms of service or by any law in your
  jurisdiction. **It is entirely your responsibility** to read Anthropic's
  [Acceptable Use Policy](https://www.anthropic.com/legal/aup) and
  [Consumer Terms](https://www.anthropic.com/legal/consumer-terms) (or the
  Commercial / Enterprise terms that apply to you) and to determine whether
  your intended use is allowed.
- You must only use credentials that you personally own. You must not use
  this software to access any account that you are not authorized to access,
  to share access to a paid subscription with people not entitled to it, to
  bypass usage limits in violation of any agreement, or to facilitate any
  unauthorized resale of model capacity.
- The software is provided **"as is", without warranty of any kind**, as
  stated in the [LICENSE](./LICENSE). The author and any contributors
  expressly **disclaim all liability** for any direct, indirect, incidental,
  consequential, or other damages arising from the use, misuse, or inability
  to use this software, including (without limitation) account suspension,
  data loss, financial loss, or legal consequences.
- By cloning, building, running, or otherwise using this code, **you accept
  full and sole responsibility** for the consequences. If you do not accept
  these terms, do not use this software.

## Credits & references

- [Claude Code documentation](https://docs.claude.com/en/docs/agents-and-tools/claude-code/overview) for `ANTHROPIC_BASE_URL`, `ANTHROPIC_AUTH_TOKEN`, `claude /login`, `claude setup-token`.
- [`@mariozechner/pi-mono`](https://github.com/badlogic/pi-mono) — reference TypeScript implementation of the Anthropic OAuth flow, used to confirm the OAuth client_id, scopes, and refresh-token endpoint shape.

## License

[GNU Affero General Public License v3.0](./LICENSE).
