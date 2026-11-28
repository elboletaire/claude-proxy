# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What This Project Is

`claude-proxy` is a sticky multi-subscription credential proxy for Claude Code. It sits between Claude Code clients and its upstream providers, managing OAuth subscriptions, API keys, custom-host model declarations, and a sidecar-backed Codex gateway with **usage-aware weighted-random selection** and stable per-conversation credential pinning. The main service is a single static Go binary backed by SQLite; OpenAI Codex account OAuth is delegated to a private sidecar.

It serves `/v1/*` as a transparent pass-through for Anthropic-compatible upstreams, swapping in a managed credential's `Authorization` header. Custom OpenAI-compatible hosts are translated at the boundary while clients still speak the Anthropic Messages API. This is what Claude Code clients connect to.

Eight provider modes are supported (`internal/provider`): **Anthropic** OAuth subscriptions, **Z.AI GLM** coding plans, **Xiaomi MiMo** token plans, **OpenAI Codex** and **Google Gemini** subscriptions through a private CLIProxyAPI sidecar, **Privatemode** confidential inference through Edgeless Systems' attesting privatemode-proxy sidecar, and dynamic **custom Anthropic** or **custom OpenAI-compatible** hosts. The provider that serves a request is decided by the model the client asked for, so a user picks a GLM, GPT, Gemini, or custom-host model in Claude Code's `/model` picker and it just works. See [Providers](#providers-multi-upstream).

## Build & Test Commands

```bash
# Run tests (host Go toolchain required)
make test           # go test -race ./...
go test -race -run TestName ./internal/pool/   # single test in one package
make lint           # gofmt + go vet + golangci-lint

# Install golangci-lint v2 (CI version)
make lint-install

# Verify/build all Go packages without Docker
go build ./...
# Run locally in the foreground (Ctrl-C to stop)
go run ./cmd/claude-proxy serve --addr 127.0.0.1:8787 --db ./data/proxy.db

# Build Docker image from source
make build

# Pull latest published image
make pull
```

The module and Docker build use Go 1.26.2 (`go.mod` / `Dockerfile`).

Running the proxy (Docker-based workflow):
```bash
make env            # Bootstrap .env from .env.example (run once)
make up             # Start containers
make health         # Verify proxy is running
make logs           # Tail proxy logs
make down           # Stop and remove containers
make help           # Every target with its arguments (token, rotate-token, fix-perms, tui, …)
```

### Web UI development

`internal/webui/static/` is plain ES modules + CSS with **no build step** — there
is no `package.json`, and the tree is compiled in via `go:embed`, so changing a
`.js`/`.css` file requires only rebuilding the Go binary.

Appending **`?mock=1`** to the UI URL makes `index.html` import
`static/js/mock.js`, which intercepts `fetch` for `/api/*` and serves realistic
sample credentials, users, and usage series. That is the fast path for frontend
work: no proxy, no database, no real subscriptions. The mock keeps per-session
state for the toggles it exposes (`full_capture`, `block_suggestions`,
`spread_subagents`, the usage limit) so switch behaviour can be exercised
end-to-end. When adding an endpoint to `/api`, add it to `mock.js` too or the UI
silently loses its offline mode.

## Architecture

### Request Flow (`/v1/*`)

```
Claude Code (ANTHROPIC_BASE_URL → proxy)
  → AuthMiddleware (internal/proxy/auth.go): admin token OR per-user bearer token
  → proxy handler (internal/proxy/)
      → providerFor(): the request body's "model" selects the upstream
        (internal/proxy/routing.go); everything below is scoped to it
      → blockSuggestion(): POST /v1/messages only — for users with
        block_suggestions set, Claude Code's prompt-suggestion requests are
        answered locally with an empty completion + X-Router-Reason:
        suggestion-blocked, never forwarded (internal/proxy/suggestions.go)
      → enforceUserLimit(): POST /v1/messages only — 429 + X-Router-Reason: user-quota
        when the user is over their rolling usage cap (internal/proxy/userlimit.go)
      → router.Derive(): compute stable conversation key (4-priority algorithm)
      → subagentChild(): a subagent candidate (Anthropic, keyed by metadata.user_id,
        valid X-Claude-Code-Agent-Id, user's spread_subagents on) passes
        RequestOptions{Family, Child, StartChild}; the pool binds the child key
        (internal/proxy/subagent.go, internal/pool/subagent.go)
      → pool.AcquireScoped(): get/create the sticky binding + request lease;
        emergency rebind for unusable or saturated pins; when enabled, announce
        and later revalidate a proactive rebalance of long-lived Anthropic pins
      → forward to the provider's base URL with swapped Authorization header
      → GET /v1/models: union of every provider that has a usable credential,
        Anthropic entries augmented with "[1m]" variants, cached 5min
        (internal/proxy/models1m.go) for Claude Code gateway model discovery;
        it strips an incoming Anthropic-Version while querying providers and
        reinjects it only for Anthropic, because the Codex sidecar's translated
        catalogue becomes obfuscated when that header is forwarded
      → on 401: OAuth credential → RefreshRejected: refresh + retry once only
        if /api/oauth/profile also rejects the token, else relay upstream's 401;
        API key → marked revoked immediately (nothing to refresh);
        delegated-auth gateway (Codex sidecar) → relayed, status untouched
      → on 429: mark credential "limited", synthesize Retry-After if missing → pass 429 to client
      → on 200: heal "limited" → "active" immediately; a generation success also
        resets the error streak, and lifts a suspension only if that suspension
        predates the request's start (an in-flight success proves nothing now)
      → on a failed upstream response (post-relay, `noteUpstreamError`): every
        non-429 error bumps `error_count`. A 401/402/403 counts toward suspension
        only on a generation request (`POST /v1/messages`, `/openai/v1/chat/completions`)
        and never for a model-scoped 403, and only when its bounded type names the
        credential (`authentication_error`, `permission_error`, `billing_error`):
        a region block or an HTML WAF page describes the host, so it never counts.
        400/404/413/422/5xx/529/429/transport never count.
        Five consecutive identical counted errors over two minutes, or one known
        org-level refusal (`provider.AccountFailure`), set `suspended` with a fixed
        reason. Codex/Gemini (DelegatedAuth) and Privatemode (AttestingGateway) are
        never suspended (`provider.ErrorsDescribeCredential`). Raw upstream messages
        are never stored or logged.
  → SSE response streamed back verbatim
  → request_log row written (user, cred, status, bytes, latency)
```

### Providers (multi-upstream)

`internal/provider` is the single place per-upstream behaviour is declared;
nothing else tests for a provider by name.

| | Anthropic | Z.AI GLM | Xiaomi MiMo |
|---|---|---|---|
| Base URL | `api.anthropic.com` | `api.z.ai/api/anthropic` | `token-plan-<region>.xiaomimimo.com/anthropic` |
| Model prefix | `claude-` | `glm-` | `mimo-` |
| Credential | OAuth (access + refresh) | static API key | static API key |
| Refreshable | yes | no — a 401 means a bad key | no |
| Usage API | `/api/oauth/usage` | none | none |
| `GET /v1/models` | yes | yes | **no** — nginx 404; static catalogue |
| `count_tokens` | yes | yes | **no** — nginx 404 |
| `[1m]` variants | yes | no — 400s on the suffixed form | no — 400s on the suffixed form |
| Advertised as | native ID | `claude-`-prefixed alias | `claude-`-prefixed alias |
| Endpoints | one | global / cn | sgp / ams / cn / payg |

The provider registry also contains these non-default modes:

| Mode | Base URL / model source | Boundary behavior | Picker alias |
|---|---|---|---|
| OpenAI Codex | private CLIProxyAPI sidecar; accounts live there | sidecar translates the Anthropic request to OpenAI | `gpt-*` → `claude-gpt-*` |
| Google Gemini | same sidecar, Antigravity OAuth accounts | sidecar translates the Anthropic request to Gemini | `gemini-*` → `claude-gemini-*` (+ `[1m]`) |
| Custom Anthropic | per-credential URL and model catalogue | Anthropic Messages pass-through | native ID → `claude-<id>` |
| Custom OpenAI | per-credential URL and model catalogue | `internal/proxy/openai.go` translates Chat Completions | native ID → `claude-openai-<id>` |

Codex uses the private sidecar described below; `custom` and `custom_openai` get
their base URL and model catalogue from each credential rather than from the
fixed registry defaults.

**Endpoints are per credential, not per provider** (`credentials.base_url`,
empty = the provider default). A MiMo Token Plan key is bound to one regional
cluster and answers every other with a bare `Invalid API Key` that says nothing
about the region, so the operator picks the endpoint when adding the key —
`creds add-key --endpoint sgp`, the TUI's endpoint prompt, or the web UI's
selector. `provider.ResolveEndpoint` accepts a short name or a full URL, so a
cluster added after this build is still reachable without a registry edit.
`ResolveBaseURL` then resolves the stored override at forward time.

**Presets are a convenience, not a constraint.** Every surface accepts a custom
`https://` URL as well as a preset name, and an existing credential can be moved
afterwards — `creds set-endpoint <id> <name|url>`, the TUI's `e`, or the web UI's
per-row *Endpoint* button (`POST /api/credentials/{id}/endpoint`). The UI fetches
the preset list from `GET /api/credentials/endpoints` rather than keeping its own
copy, so it cannot drift from the registry.

`ingest.UpdateKeyEndpoint` **re-verifies the key against the new endpoint before
committing**, and leaves the credential untouched if it fails — swapping one
broken endpoint for another would be worse than refusing. On success it also
heals a `revoked`/`expired`/`limited` status back to `active`, because the usual
reason to move a credential is that it was added against the wrong cluster and
was marked revoked by that cluster's rejections. Only the stored override is
written, and only when it differs from the provider default, so a
default-endpoint credential keeps following the registry.

**Key verification uses `POST /v1/messages`, not `GET /v1/models`.**
`api.z.ai/api/anthropic/v1/models` returns **200 for a garbage bearer token**,
so verifying against it admitted any string and defeated the whole point of the
check; MiMo has no `/v1/models` at all. A `max_tokens:1` completion is the
smallest request both providers accept and both reject with 401, and it is what
catches a right-key/wrong-cluster mistake at add time rather than in production.

**GLM models are advertised under a `claude-` alias, and must be.** Claude Code
filters the gateway model list client-side; its `/v1/models` bootstrap runs

```js
.filter(o => /^(claude|anthropic)/i.test(o.id))
.filter(o => { let i = QQ(o.id); return i === null || i === kot })
```

so a bare `glm-4.7` is discarded in the CLI and never reaches the `/model`
picker, no matter what this proxy returns. The second filter admits IDs the CLI
does not recognise (`QQ` returns `null` outside its built-in table), so
`claude-glm-4.7` passes both. `provider.AdvertisePrefix` drives this:
`AdvertisedID` applies it in the merged model list (with the display name tagged
`(Z.AI GLM)` so the picker stays honest about the upstream), and `WireModel`
strips it again in `rewriteModel` before forwarding — Z.AI rejects the prefixed
name, so the alias must never escape the proxy **towards the upstream**. The
native `glm-4.7` keeps routing normally for clients that address it directly
(raw API calls, or `ANTHROPIC_DEFAULT_SONNET_MODEL=glm-4.7`).

**The alias is deliberately reinstated on the way back**
(`internal/proxy/responsemodel.go`). Claude Code copies the model a response
reports into the session record and tries to restore it on resume; upstreams
answer with their native name (`glm-4.7`, `gpt-6-astra`, or — on one custom
host — the literal `"assistant"`), a string the client never picked, so the
session falls back with a "Session model … could not be restored" warning. When
the wire model differs from what the client asked for, the proxy rewrites the
`message_start` event's model (or the JSON body's top-level field) back to the
client's own string and strips `Accept-Encoding` so Go's transport decodes the
gzip transparently. Anthropic passthrough stays byte-identical (wire ==
requested), the usage capture keeps reading the original bytes (so
`request_log` records the native model), and the OpenAI-compatible surface is
untouched — there the upstream's own string is the honest one.

Ordering in `ForModel` is load-bearing: aliases are matched **before** native
prefixes, because `claude-glm-4.7` also starts with Anthropic's `claude-`, so a
naive single pass would hand every GLM model to the wrong upstream.

**The client must be in gateway mode or none of this is reachable.** Claude Code
fetches `GET /v1/models` from the configured base URL only when its provider
mode is `gateway`:

```js
function Hn(){ if(Cy()) return "gateway"; ... return "firstParty" }   // Cy() = gatewayAuth
async function AXi(){ if (Z.CLAUDE_CODE_USE_GATEWAY) { ... U5e({url, jwt, ...}) } }
```

so **both** `CLAUDE_CODE_USE_GATEWAY=1` (which promotes `ANTHROPIC_BASE_URL` +
`ANTHROPIC_AUTH_TOKEN` into a gateway credential) and
`CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1` (a second gate *inside* the
gateway branch) are required. With only `ANTHROPIC_BASE_URL` set the client is
`firstParty`, never requests the list, and nothing this proxy serves can affect
the picker — which is equally true of the pre-existing `MODELS_1M` feature.

**Some Anthropic models need a `-gw` picker alias** (`gatewayPickerHidden` in
`internal/proxy/models1m.go`). Claude Code's gateway discovery drops models its
bundled catalog recognises by exact ID (assuming a built-in picker row covers
them), while in gateway mode the built-in rows resolve through the catalog's
per-provider alias table, which pins gateway users to older models — as of
Claude Code 2.1.259, `aliases.opus.per_provider.gateway = claude-opus-4-7` and
`aliases.sonnet.per_provider.gateway = claude-sonnet-4-6`. Net effect: the
"Opus" row labelled *Opus 5* silently selects Opus 4.7, and the real
`claude-opus-5` / `claude-sonnet-5` are unreachable. The proxy therefore
advertises extra `<id>-gw` rows for those models (unknown IDs survive the
client dedup, exactly like the `[1m]` and `claude-glm-*` aliases) and
`stripPickerAlias` removes the suffix in `rewriteModel` before forwarding —
only IDs in `gatewayPickerHidden` are ever stripped, so a real model name
ending in `-gw` cannot be mangled.
Verified end-to-end: the discovered entries land in `~/.claude.json` under
`additionalModelOptionsCache`, which is what the picker renders.

**Natively-1M models still need a `[1m]` row** (`entry1M` in the same file).
In gateway mode Claude Code trusts a bare ID's 1M catalog window only when its
baked-in catalog marks the model native-1M on all three third-party clouds;
otherwise it "believes" 200K and auto-compacts there, whatever the upstream
actually allows. Fable 5.1, Opus 5 and Opus 5.5 are not so marked, so a plain
`claude-fable-5-1` pick gives a 200K session while `claude-fable-5-1[1m]`
gives 1M.

**New 1M models are discovered, not listed.** Anthropic's `/v1/models` publishes
`max_input_tokens` per entry (1000000 for every 1M-capable model — natively or
through the context-1m beta, which is why Sonnet 4.5 reports it — and 200000
otherwise), so `entry1M` reads the window from the catalogue and a model shipped
after this binary gets its `[1m]` row with no release. `oneMillionModels`
remains only as the fallback for upstreams that omit the field (older Anthropic
deployments, custom Anthropic hosts). The `[1m]` suffix also works on IDs the
*client* has never heard of, so a new model is reachable at 1M from a Claude
Code that predates it. The `-gw` list cannot be derived the same way: whether a
bare ID is deduplicated depends on the client's baked-in catalog, which
`/v1/models` says nothing about.

**Neither needs a translation layer.** Both surfaces were verified live against
`/v1/messages`, SSE streaming, tool use, `cache_control` and Claude Code's
`anthropic-beta` headers (GLM additionally serves `/v1/models` and
`count_tokens`; MiMo serves neither, and returns `thinking` content blocks).
Only the base URL and the credential differ, so `usagecapture.go`,
`promptcapture.go`, the 429 handling and the SSE relay all work unmodified.

> MiMo's missing `count_tokens` is forwarded and 404s back to the client.
> Claude Code tolerates that (it falls back to estimating), so it is passed
> through honestly rather than synthesized.

**Routing is by model, resolved before any credential is chosen.**
`provider.ForModel` prefix-matches the request body's `model` (trimming a
trailing `[1m]`, which Claude Code normally strips client-side). Unknown models
fall to Anthropic, so future Claude IDs keep working without a registry edit.
Provider is then a **hard filter** in `pool.pickActiveLocked` — a GLM model can
only be served by a GLM key, so the two never compete on weight or usage score.
No credential for the requested provider ⇒ 503 +
`X-Router-Reason: provider-unavailable`, naming the provider.

**Sticky keys are provider-scoped** (`pool.Key`). A Claude Code session sends its
main-model turns and its background haiku calls under one derived conversation
ID; once those can land on different providers, a single key is not enough —
each request would find the other provider's credential pinned and migrate it,
so neither would ever be sticky. Anthropic keeps the bare ID (existing rows and
dashboard links are untouched); other providers are prefixed (`glm:<id>`). The
qualified value is used for `conversations`, `request_log` and `prompt_log`
alike, so a GLM and a Claude thread in one session show as two conversations —
which is truthful, they are two independent credential bindings.

**Balancing GLM keys: weight only, reactive to 429.** Z.AI publishes no usage
endpoint and no rate-limit response headers (confirmed by probing; the DevPack
docs describe only a web dashboard). The poller therefore **skips** providers
without a usage API rather than writing zeroed snapshots — a 0% row is
indistinguishable from a genuinely idle credential and would make an exhausted
key look like the most attractive one in the pool. With no snapshot, selection
takes the existing `headroom = 1.0` bootstrap path and picks on weight; a 429
marks the key limited until `Retry-After`. Since provider is a hard filter,
weights only ever compete within one provider, so GLM keys default to weight 1.

**Their tokens are still counted.** `usagecapture.go` has no provider gating, so
every GLM and MiMo response is parsed for the four token counts and written to
`request_log` exactly like Anthropic traffic — the dashboard's per-credential
token stats already include them. What is missing is only a *percentage*, since
neither upstream publishes an allowance. `/api/usage/current` therefore carries a
`metered` block for these providers (rolling 5h/7d sums straight from
`request_log`, one grouped query per window), and the Subscriptions card renders
it in the same slot the utilization meters occupy — same label, same value
position, **no bar**, because there is no published cap to fill against and a
fabricated denominator would read as authoritative. Credentials that do have a
real usage API omit `metered` entirely rather than carry a worse second number.

> Note the metered figure only counts traffic through this proxy; a key also
> used elsewhere has consumed more than it shows.

> Possible future refinement, deliberately not implemented: Z.AI publishes a
> credit formula (`(in×Min + cached×Mcached + out×Mout)/10000`), per-model
> multipliers, and per-plan 5h/weekly caps, which would turn the metered totals
> into a genuine utilization % feeding `pool.Score`. MiMo publishes per-MTok
> prices but no quota formula, so it could only ever show estimated spend.

### Custom hosts (`provider.Custom`, `provider.CustomOpenAI`, `internal/proxy/custom.go`)

An endpoint may speak Anthropic Messages (`custom`) or OpenAI Chat Completions
(`custom_openai`). Unlike registry providers, a custom host has **no fixed base
URL and no fixed model list** — both live on the credential, because each host
*is* its own upstream.

**Routing is dynamic, not prefix-based.** `provider.ForModel` places `glm-4.7`
from a compile-time prefix; a custom host serves whatever its operator declared
(`Qwen3.6-fable`, `my-llama`, …), so `matchCustomModel` asks which credential
declares the requested name. That lookup runs against the credential list the
request path already loaded. Anthropic hosts advertise `claude-<model>`;
OpenAI hosts advertise `claude-openai-<model>` so their names cannot collide
with Codex or an Anthropic host. The declared native name goes upstream.

**The mapping is model → credential IDs, not just model → provider.** Multiple
hosts of one protocol share a provider while serving disjoint models, so
`pool.BindScoped` takes an explicit candidate allowlist and additionally scopes
the sticky key by model. A conversation switching custom models cannot reuse a
pin to a host that cannot serve the new one.

**Adding a host is a probe, not a form.** `ingest.ProbeCustomHost` interrogates
the endpoint and fills in everything it can discover, because a translation shim
commonly ignores the requested model and answers as whatever it fronts — a name
the operator would have to guess otherwise. It checks, in order:

| Probe | Why |
|---|---|
| `GET /v1/models` | The only source of **context windows**; taken wholesale when present |
| `POST /v1/messages` (`max_tokens:1`) | Liveness, key validity, and the model name the host reports |
| same, **without** the key | Whether auth is actually enforced — flags an accidentally open endpoint |
| `POST /v1/messages/count_tokens` | Presence only |

Context window is **omitted rather than guessed** when the host publishes no
`/v1/models`: nothing short of binary-searching the input size could find it,
and a wrong window misconfigures the client's context management. Discovered
values are editable — the probe is a starting point, not a verdict.

`ProbeCustomOpenAIHost` performs the parallel OpenAI checks at `GET /models`
and `POST /chat/completions`. `openai.go` translates normal and streaming text,
images, tools/results, stop reasons, errors, and usage. Chat Completions has no
token-count operation, so the Anthropic count endpoint returns a local context
preflight estimate, never a billing figure.

Surfaces: `creds add-custom --url … [--model ID]…` for Anthropic hosts, and the
web UI's two custom-host credential types (`POST /api/credentials/probe` then
`/custom`).

**Declared models are editable after creation** (`POST
/api/credentials/{id}/models`, the web UI's *Edit models* on a custom row): a
full-list replace through `creds.SetModels` — rename an id, set a context
window the probe could not discover, add or drop entries. Validation keeps the
stored list honest: trimmed non-empty ids, unique within the credential,
non-negative windows (0 = unknown, the "omit rather than guess" rule), no
advertise prefix and no `[1m]` suffix; the same id on several hosts stays
allowed, that is pooling. `catalogueFingerprint` hashes the full model entries,
not just ids, so an edit shows on the next `/v1/models` request instead of the
5-minute TTL later. Renaming changes the advertised id — conversations pinned
to the old name fail to resolve until the client switches models, which is
inherent to a rename and only noted in the modal, not blocked.

### OpenAI Codex subscriptions (`internal/codexgateway/`)

Codex is a separate provider backed by a private, pinned CLIProxyAPI Docker
sidecar. The sidecar owns the OpenAI OAuth files under `data/cliproxy-auth/`;
the main database stores only one synthetic `gateway_codex` credential with the
sidecar URL and internal API key. `codexgateway.ReconcileCredential` creates or
disables that row at startup, so the existing proxy authentication, sticky
bindings, request logs, usage parsing, and per-user limits remain in the main
request path without copying Codex tokens into `proxy.db` or the browser.

`gpt-*` models route to the Codex provider and are advertised as
`claude-gpt-*` so Claude Code's gateway model filter accepts them. The alias is
removed before the request reaches CLIProxyAPI. Codex weights compete only with
other Codex accounts inside the sidecar; the proxy sees the gateway as one
credential.

**Per-Codex-account balancing reuses the Anthropic pool math.** The sidecar
captures per-account quota from OpenAI's `X-Codex-*` response headers
(primary/secondary used-percent, reset-at, window-minutes). CLIProxyAPI
≥ 7.2.149 records them under `model_quotas.<model>.signals` — one block per
model that served a request — and leaves the top-level `quota.signals` empty,
so `latestQuota` takes the top-level block when it has signals and otherwise
the most recently observed per-model block (the account-level windows are the
same in every model's block). A background loop
(`codexgateway.RebalanceLoop`, every 90s) reads accounts, scores each with
`codexgateway.AccountScore`, normalizes to an integer in `[1, 1000]`, and
pushes it via `SetWeight`. `AccountScore` is `pool.EffectiveScore(base_weight,
sd%, sd_resets_at, now)` — the same function `weightedRandPick` uses, so only
the 7-day window weighs — for a plan that publishes a 7-day window, and
`base_weight × room_5h` for an account that publishes none (Gemini, see
below). As in the pool, the 5-hour window is a ceiling: an account at 100% of
it scores 0, which `EffectiveWeights` floors to weight 1. The sidecar's
routing strategy must therefore be
`weighted-round-robin`
(`config/cliproxy.yaml.tmpl`); with `round-robin` the computed weights are
ignored. Windows are picked by their published length (300 min → 5h, 10080
min → 7d), not by primary/secondary name, because the mapping is
plan-dependent (`prolite` puts the weekly window under `primary`).

The operator's base weight lives in a new table `codex_account_weight(name PK,
weight INT)` — not in the sidecar. The web UI's *Weight* input for Codex
accounts writes only to that table (`SetBaseWeight`); the rebalance loop is
the sole writer to the sidecar's weight field, so the previous tick's score
can never become the next tick's input. `GET /api/codex/accounts` is
decorated with `base_weight` (from DB) and `effective_weight` (what the loop
will push next), so the browser view matches the sidecar's next state. `internal/codexgateway` exposes only the typed, sanitized management
operations used by the web UI (start/poll/cancel OAuth, callback submission,
list/disable/weight/delete accounts).

**A sidecar 401 never revokes `gateway_codex`** (`provider.DelegatedAuth`). The
sidecar refreshes and retries every account itself before answering 401, so the
error describes the accounts behind it (or an OpenAI-side auth hiccup), not the
local credential. Revoking it once took Codex offline for days: one request on
2026-09-25 hit a transient OpenAI rejection (`Incorrect API key provided:
sk-svcac…`, the same key for all four accounts, even though CLIProxyAPI had sent
fresh OAuth JWTs), the proxy marked the gateway revoked, and every Codex request
afterwards failed before reaching the sidecar. Re-adding accounts in the web UI
could not help, since they live in the sidecar; only `ReconcileCredential` at
startup resets the row to `active`.

**The sidecar's `unavailable`/`status:"error"` flags go stale.** After an
error CLIProxyAPI sets them with a `next_retry_after`, but it only clears them
when the account next serves a successful request; its selector already treats
the account as available once the retry time passes. `Account.BlockedAt`
mirrors that rule (`availabilityBlock` in the sidecar's `selector.go`), and the
rebalance loop, `/api/usage/current` and the Credentials table all use it (the
API exposes it as `blocked`). Keying off the raw `unavailable` flag froze three
healthy accounts after the 2026-09-26 incident: the loop never pushed them a
weight, so nothing routed the request that would have cleared the flag.

The web UI starts a fresh sidecar-owned OAuth flow; it must not upload
`~/.codex/auth.json`. The OAuth callback listener is bound to host loopback on
`127.0.0.1:1455` because OpenAI's registered redirect is fixed to localhost.
For a remote browser, forward that port over SSH or use the UI's manual
loopback-callback handoff. `CLIPROXY_MANAGEMENT_KEY` is server-side only, and
port 8317 is kept off the host network.

### Google Gemini subscriptions (same sidecar, `codexgateway.GeminiChannel`)

A Google account's Gemini subscription (free, AI Pro or Ultra tier — usage
counts against the account's tier, never against Gemini API billing) signs in
through **Antigravity's** OAuth client and is served by the same CLIProxyAPI
process as Codex. Gemini CLI's OAuth is not an option: v7 of the sidecar
dropped that provider. The sidecar already carries the Antigravity OAuth flow,
token refresh and the Anthropic⇄Gemini translator (tool use, streaming and
signed thinking blocks verified end to end on 2026-10-01), so this proxy adds
no translation layer — only routing, catalogue filtering, quota and the UI.

**One sidecar, several channels.** `codexgateway.Channel` describes each
sidecar-backed provider: the sidecar's provider key (`codex`, `antigravity`),
its login route, its two accepted callback shapes, and its own synthetic
gateway credential (`gateway_codex`, `gateway_gemini`) — so routing, sticky
bindings and `DelegatedAuth` 401 handling stay independent per provider. The
client's `Accounts`/`StartOAuth`/`SubmitCallback` take a channel; the rebalance
loop normalises weights per channel (a Codex and a Gemini account never serve
the same model); the web UI serves `/api/codex/*` and `/api/gemini/*` from one
handler and refuses mutations on an account that belongs to another channel,
since the sidecar's endpoints accept any file name.

**The shared catalogue must be split** (`Provider.CatalogOwner`). The sidecar's
`/v1/models` is the union of every signed-in account, and Antigravity's own
catalogue includes `claude-*` and `gpt-oss-*` models (`owned_by:"antigravity"`)
— unfiltered they would collide with the Anthropic route and Codex's `gpt-`
prefix. `filterCatalog` keeps only entries whose `owned_by` matches *and* whose
ID has the provider's prefix (a missing `owned_by` falls back to the prefix),
drops `CatalogExclude` matches (Gemini's image model), and `enrichFromSidecar`
fills display names and context sizes from the management
`model-definitions/<channel>` route — the OpenAI-shaped list has neither, and
the Anthropic-shaped one rewrites IDs into opaque aliases. Every Gemini chat
model is 1,048,576 tokens, so `Augment1M` gives each a `[1m]` row; without it
Claude Code would assume 200K for an ID it does not know.

**The sidecar's catalogue is per channel, not per account** (`filterUnoffered`,
`codexgateway.AvailableModels`). It lists `gemini-4-argon-high` for every
Antigravity sign-in, but Google serves Argon in Antigravity only to AI Ultra /
Enterprise and answers `404 Requested entity was not found` to everyone else;
the sidecar then cools the account down and each retry is a `503
auth_unavailable`. `GET /v1/models` therefore advertises only the Gemini models
that `fetchAvailableModels` (already read for quota, so no extra call) lists for
at least one enabled account. It fails open: no readable account list, or a
filter that would leave nothing, keeps the full catalogue.

**Quota comes from Google, not response headers.** Antigravity sends nothing
like `X-Codex-*`. `fetchAvailableModels` reports per-model
`quotaInfo{remainingFraction,resetTime}`; every `gemini-*` model shares one
bucket (they move together), so `parseGeminiQuota` keeps the scarcest and maps
it onto the `five_hour` slot (the card labels it "Gemini quota" — Google does
not name the window). `loadCodeAssist` gives the tier (`free-tier` → "free").
Both calls go through the sidecar's management `api-call` tool with `$TOKEN$`
substitution, so **this proxy never holds a Google token**. Google answers 403
without an Antigravity `User-Agent` (any version works). Protobuf JSON omits
zero values: an exhausted bucket arrives without `remainingFraction` and must
read as 0% remaining. Readings are cached a minute (tier an hour); a failed
fetch serves the last good reading rather than a zero, which would attract
traffic to a spent account.

**Gemini weights follow the quota.** `codexgateway.AccountScore` weighs the
7-day window when the account publishes one. Gemini reports a single bucket,
which `parseGeminiQuota` maps onto `five_hour`, so a Gemini account is scored
`base_weight × room_5h` instead, and `EffectiveWeights` floors a spent one at
1. Reading only the 7-day window, as `7249548` did, makes every Gemini account
score its base weight whatever quota remains;
`TestEffectiveWeightsFollowsQuotaWithoutWeeklyWindow` pins the quota-aware
result.

**`antigravity-credits: false`** in `config/cliproxy.yaml.tmpl`: when the
subscription quota runs out the sidecar must not silently fall back to paid
Google AI credits. Antigravity's registered redirect is `localhost:51121`,
published on host loopback next to Codex's 1455; the forwarder hop is
`127.0.0.1:8317/antigravity/callback`.

**Known upstream behaviours** (observed on a free-tier account, 2026-10-01):

- Google rejects any request whose system prompt contains Claude Agent SDK's
  identity line (`You are a Claude agent, built on Anthropic's Claude Agent
  SDK.`) with `429 RESOURCE_EXHAUSTED`, regardless of quota. Interactive Claude
  Code sends `You are Claude Code, Anthropic's official CLI for Claude.`, which
  passes; headless `claude -p` and Agent SDK apps send the SDK line. The proxy
  therefore **removes that sentence from every request, for every provider**
  (`strippedSystemPhrases` in `internal/proxy/systemstrip.go`), so `claude -p`
  works on Gemini like interactive use (verified on Flash and 3.1 Pro).
  Anthropic subscriptions accept requests with and without it. Requests that
  do not contain it — every interactive one — pass through byte for byte.
- Free tier rate-limits Gemini 3.1 Pro (`gemini-pro-agent`) per minute, apart
  from the shared bucket; Flash models take large Claude Code requests fine.
  A Google 429 also puts the account in the sidecar's own cooldown, so a client
  retrying quickly can keep extending it.
- On the free tier Google's notice says prompts and code may be used to
  improve its models and read by human reviewers.

### Privatemode confidential inference (`provider.Privatemode`)

[Privatemode](https://docs.privatemode.ai) (Edgeless Systems) serves
open-weights models (GLM-5.3, GLM-5.3-Flash, gpt-oss-120b) inside attested
confidential VMs, billed per token. Its guarantee rests on the **client-side**
`privatemode-proxy`: it verifies the deployment by remote attestation, agrees a
key that only attested GPU workers receive, AES-GCM-encrypts every request field
except routing metadata (`model`, `stream`, `max_tokens`…) and decrypts the
reply. That proxy runs as the `privatemode-proxy` Compose sidecar (pinned by
digest, no host port, private `privatemode-internal` network); the provider's
base URL is the sidecar, **never** `api.privatemode.ai` or the hosted
`proxyless-api`, which has no client-side attestation. The Go code lives under
`internal/` of another module, so it cannot be imported — a sidecar is the only
way in. The plaintext boundary is this host: prompts are encrypted from here to
the attested worker, but claude-proxy itself reads them to route.

- **Keys are ordinary credentials.** The sidecar runs with
  `--api-key-fallback=never` and no key of its own, so it forwards each
  request's `Authorization: Bearer` unchanged (and offers the first key it sees
  for the attested key exchange). Add keys like GLM's — web UI, TUI `k`,
  `creds add-key --provider privatemode` — verified with an encrypted
  `max_tokens:1` message through the sidecar (`glm-flash-latest`).
- **Alias-only routing** (`AliasOnly`): models are advertised and routed as
  `claude-pm-<id>`, any `<id>`. Native `glm-*`/`gpt-oss-*` names stay Z.AI's and
  Codex's. The catalogue is the sidecar's `/v1/models`, kept to entries tagged
  `generate` (`CatalogTask`) minus OCR, the `openai/`-namespaced duplicates and
  the deprecated `glm-5.2` (all still route); windows come from `ContextWindows`
  (GLM 1M, gpt-oss 128K — the API publishes none), so GLM gets `[1m]` rows.
- **Never captured** (`NoPromptCapture`): Privatemode requests skip
  `prompt_log` and full-conversation capture regardless of retention or the
  user's opt-in. `request_log` metadata and token counts are still written.
- **Per-user prompt cache** (`InjectCacheSalt`, `proxy/privatemode.go`): the
  sidecar salts a request without `cache_salt` randomly, which disables caching
  (input is ~10× the cached price). The proxy adds
  `cache_salt = HMAC-SHA256(api_key, label ‖ user_token_id)`: stable per user,
  so a user's sessions cache, but unguessable across users, who therefore cannot
  probe each other's cache. A client's own `cache_salt` is kept.
- **401s are split** (`AttestingGateway`, `provider.GatewayAuthFailure`): the
  sidecar answers 401 `trying API key: …` both when the key is rejected (the
  message ends `Unauthorized (status code: 401)`, verified against v1.59.0 with
  a fake key) and when attestation, the manifest CDN or the network fails. Only
  the first revokes the key; the others return 502 and leave it active.
- `count_tokens` is not served (plain 404), like MiMo; Claude Code estimates.
  Privatemode has no usage API, so the card shows proxy-metered totals.
- Upgrade the image deliberately (`PRIVATEMODE_PROXY_IMAGE`); a deployment
  manifest newer than the sidecar fails with "unmarshaling" errors until it is.
  Watchtower only updates `claude-proxy`. `data/privatemode/` holds the
  sidecar's manifest transparency log.

### OpenAI-compatible API (`proxy/openaiapi.go`, base `/openai/v1`)

Non-Claude-Code agents (Pi, opencode, any OpenAI SDK) connect to
`https://<host>/openai/v1` with a **user token** as the API key:
`GET /openai/v1/models` and `POST /openai/v1/chat/completions`. It is its own
prefix because Claude Code owns `/v1/models` with an Anthropic-shaped, alias-laden
list; `AuthMiddleware` treats it like `/v1/*` (user tokens accepted, never handed
to the UI's cookie auth).

- **Pass-through, not translation.** Only providers whose upstream natively
  speaks Chat Completions are offered (`provider.OpenAIChat`): Privatemode (the
  sidecar encrypts `/v1/chat/completions` like `/v1/messages`, and gets the same
  per-user `cache_salt`), Codex and Gemini (CLIProxyAPI's `/v1/chat/completions`,
  verified on production 2026-10-15 with an unknown-model probe), and custom
  OpenAI hosts (`base_url` already ends in its version, so `/chat/completions` is
  appended). Anthropic, GLM and MiMo would need a reverse translator and are
  not listed; they stay on the Anthropic surface.
- **Model IDs are `<provider>/<native id>`** (`privatemode/glm-5.3`,
  `codex/gpt-5.5`, `custom_openai/<declared>`); the claude-* aliases also route.
  The list is derived from the shared catalogue (`GetCatalogue`), minus
  `[1m]`/`-gw` picker rows, with `context_length` where known.
- **Same request path otherwise:** `enforceUserLimit`, sticky binding
  (`router.Derive` hashes the first user message), `forward()` — so 401/429
  credential handling and status healing are identical — and `request_log`
  under path `/openai/v1/chat/completions`. `forward()` maps the path to the
  upstream's and parses OpenAI usage (`newOpenAIUsageCapture`): `prompt_tokens`
  minus `cached_tokens` → `input_tokens`, the cached part → `cache_read`.
- **Streamed usage is requested** (`withStreamUsage`): a streaming request
  without `stream_options.include_usage` gets it set, or every stream would meter
  zero tokens and per-user limits would treat it as free. Nothing is captured to
  `prompt_log` on this surface.

**Connect panel** (Users → *Connect*, `static/js/connect.js`): base URLs from the
page origin, the user's token (`GET /api/users/{id}/token`, `no-store`), the
user's model list fetched from `/openai/v1/models` with that token, and
copy-paste settings for env vars, curl, Pi (`~/.pi/agent/models.json`,
`api: "openai-completions"`) and Claude Code gateway mode.

**The model catalogue cache follows the credentials** (`catalogueFingerprint`
in `models1m.go`). Beside its 5-minute TTL, the cached `/v1/models` body is
tied to a hash of the usable credentials (active or limited — the `pickFrom`
rule, so a 429 does not refetch), their provider, endpoint and declared custom
models. It is recomputed from the credential list on every read, so a key added
or a credential disabled from the web UI, CLI or TUI — any process on the same
database — shows on the next `/v1/models` (and `/openai/v1/models`) request.
Before this, a key added seconds after a refresh stayed invisible for 5 minutes.

### Conversation Key Derivation (4-priority, `internal/router/`)

1. `X-Router-Conversation-ID` header (explicit override)
2. `$.metadata.user_id` from request JSON body
3. SHA256(system_prompt + first_user_message)
4. SHA256(remote_addr + body[:4096]) — fallback

A subagent request keyed by `metadata.user_id` binds a child key under the
session key, `router.SubagentKey(parent, agentID)` = `parent + "/a_" +
shorten(agentID)`; see [Subagents on their own subscriptions](#subagents-on-their-own-subscriptions-internalpoolsubagentgo).

### Package Responsibilities

| Package | Role |
|---|---|
| `cmd/claude-proxy/` | CLI entry point; `serve`, `tui`, `creds`, `users` and `plugins` subcommands |
| `internal/tui/` | Interactive Bubble Tea management UI (credentials + users tabs) for `claude-proxy tui` |
| `internal/webui/` | Embedded browser dashboard (`go:embed`), served at `/` when `CLAUDE_PROXY_UI_PASSWORD` or single sign-on (`CLAUDE_PROXY_OAUTH_*`, replaces the password) is set (old `/ui` 308-redirects); cookie-authenticated JSON API under `/api` (contract: `docs/WEBUI.md`) |
| `internal/provider/` | Per-upstream behaviour table (base URL, model prefixes, refreshability, usage API, `[1m]` support) |
| `internal/codexgateway/` | Private CLIProxyAPI client, sanitized Codex OAuth/account management, and synthetic gateway-credential reconciliation |
| `internal/proxy/` | Proxy-mode HTTP handler + `AuthMiddleware` (two-tier auth, request logging); `routing.go` maps model → provider |
| `internal/pool/` | Usage-aware weighted-random selection + sticky conversation→credential binding |
| `internal/creds/` | Credential model, status management, proactive/reactive token refresh |
| `internal/router/` | Conversation key derivation |
| `internal/store/` | SQLite wrapper, schema, migrations (WAL mode), lock-contention retry |
| `internal/ingest/` | OAuth `.credentials.json` parser/importer; stores web OAuth sign-ins (`ImportOAuth`, `UpdateFromOAuth`) |
| `internal/claudeoauth/` | Anthropic subscription sign-in from the web UI: Claude Code's manual-code OAuth flow (PKCE verifier kept in memory, code exchange, profile-based plan detection) |
| `internal/admin/` | Admin REST API (`/admin/*` routes) |
| `internal/claudioapi/` | `/v1/claudio/*` API for the claudio client, its raw-path namespace guard, and the in-memory device-login store (see [Claudio API](#claudio-api-internalclaudioapi)) |
| `internal/sessionbind/` | In-memory LRU of Claude Code session ID → credential and pool route, behind `/v1/claudio/session` and `/session/switch` |
| `internal/subscriptionstats/` | Read-only traffic and observed-quota report behind the web UI's subscription-value page (`GET /api/stats/subscriptions`); never touches routing |
| `internal/plugins/` | Plugins served to claudio (`plugins`, `plugin_env` tables): every validation limit; CLI, `/api/plugins` and `/v1/claudio/plugins` all call it. Env values only leave through `ListForClient` |
| `internal/usertoken/` | Named per-user bearer tokens (optional unique `email`, `CreateForEmail`/`LookupByEmail` for the claudio login); request identity (`Identity{IsAdmin,FullCapture,...}` in context); output-token usage limits (`limit.go`) |
| `internal/usage/` | Anthropic usage API client, background poller, history storage + asciigraph chart |
| `internal/prettylog/` | Custom slog handler with per-credential color output |

### Background Goroutines

- **Credential Refresher** (`internal/creds/refresh.go`): every 60s refreshes only tokens whose `expires_at < now+5min`, logging failures and revocations; on an upstream 401 it refreshes and retries only after `/api/oauth/profile` confirms the token is dead (`RefreshRejected`)
- **Pool Janitor** (`internal/pool/pool.go`): cleans up stale conversation→credential bindings
- **Usage Poller** (`internal/usage/`): periodically fetches 5h/7d utilization per credential into `usage_history` (this feeds the selection score)
- **Routing loop** (`pool.RoutingLoop`): drains the `routing_event` queue, prunes it, and records expiry shadow forecasts when `EXPIRY_POLICY=shadow`
- **Codex/Gemini rebalance** (`codexgateway.RebalanceLoop`, 90s): pushes per-account effective weights to the sidecar; only when the sidecar is configured
- **Prompt janitor** (`proxy.PromptJanitor`): hourly retention purge of `prompt_log`/`conversation_message`; off when `PROMPT_RETENTION_DAYS=0`
- **Catalogue refresh** (`proxy.Handler.StartCatalogueRefresh`): warms and renews the `/v1/models` cache every 5 min
- **claudio login sweeper** (`claudioapi.Logins.Run`): expires pending device logins; only with SSO

All are started from `cmd/claude-proxy/main.go` (`serve`).

### Selection Algorithm (`internal/pool/pool.go`)

`pickActiveLocked` → `weightedRandPick`: each candidate gets `score = weight × room_7d^1.5 × (1 + urgency)`, where `room_7d = max(0, 1 − utilization/100)`. Only the 7-day window weighs the share (owner decision, 2026-11-16): the 5-hour window resets within hours and is only a **ceiling**, so a credential at ≥100% of either window is excluded (the hard saturation cutoff below), but a busy 5h window never shrinks a credential's share. Before, `room_5h` multiplied the score, and a busy 5h window outweighed a weekly allowance about to expire unspent. The `^1.5` protects the slow-resetting weekly quota (`SevenDayExp` constant). The model-scoped weekly cap (`seven_day_scoped_pct`, the Fable limit — see `usage.ScopedWeekly`) is recorded and displayed but deliberately not scored: it only blocks requests for that one model, while selection is model-agnostic. (It replaced `seven_day_sonnet_pct`, which the usage API now always returns as `null`.) The most recent `usage_history` snapshot is used regardless of age — stale data beats assuming 0% usage; `headroom=1.0` when no snapshot exists (newly imported creds).

**Urgency — use it or lose it** (`pool.Urgency`): `urgency = max(0, room_7d / remaining_fraction_7d − 1)`, i.e. how much faster than even pace the weekly allowance would have to be burned to be used up before it resets. On or ahead of pace → 0; 0% used with 2.5 days left → ~1.8 (×2.8); 0% used with 1h45m left → ~95 (×96). It is deliberately hyperbolic in time-to-reset: quota in a window about to reset is *free* to spend, while a window with days left will still be there tomorrow, so an about-to-reset unspent account should take nearly all new bindings. The remaining fraction is floored at one hour of the week so the term stays finite. **Only the 7-day window counts** — spending inside an about-to-reset 5-hour window still charges the weekly allowance, so it is not free; the 5h window is a ceiling (excluded at ≥100%), neither an expiring budget nor a weight. Zero when the reset time is unknown or already past (the snapshot describes the previous window). `pool.EffectiveScore` bundles `Score × (1 + Urgency)` and is the **single function** used by `weightedRandPick`, the web UI's `/api/usage/current` selection view (which therefore shows the real routing share, not a baseline), and the Codex rebalance loop. An earlier version used a bounded "behind linear pace" boost capped at 3×; it gave a fresh account with days left nearly the same boost as one resetting within the hour, which is exactly the case that matters.

**Hard saturation cutoff:** a credential whose latest snapshot reports either window at **≥100%** is excluded from the active candidate set *before* scoring (`NOT EXISTS` clause in the active query) — a maxed-out subscription is never selected, regardless of weight. If every active credential is saturated, the pool falls through to `limited` credentials (to obtain a real 429 + Retry-After), and returns `ErrNoCredentials` only if there are none.

**Sticky rebinding:** the ≥100% cutoff also applies to *existing* bindings. On each `Bind()`, if the pinned credential's latest snapshot is saturated, the conversation is migrated onto a fresh non-saturated credential (the `conversations` row's `credential_id` is updated and the caller sees `isNew=true`). When no healthy alternative exists the saturated pin is kept, so the request still reaches Anthropic for a real 429. The scoring math (`Score`, `Room`, `Saturated`, `SevenDayExp`) is exported from `internal/pool` and reused verbatim by the web UI's `/api/usage/current` selection view, so the two can never drift.

**Proactive long-session rebalancing** (`internal/pool/rebalance.go`): long-lived
pins may move to a substantially better-provisioned Anthropic subscription after
an API header notice — on by default (`REBALANCE_SESSIONS`, `--rebalance-sessions`);
the Codex sidecar is untouched; ordinary portable conversations retain emergency
failover, while account-bound conversations must keep their account (see below). Dwell/
cooldown both key off the durable `bound_at` timestamp: pins must be at least
an hour old, with at most one proactive switch per conversation per hour; this
survives restart. A separate per-process gate allows at most one elective move
per destination per 5 min and resets on restart. These are request-time checks,
not a fixed-time scheduler. A destination qualifies when its token expiry is
> 5 min in the future, its 5h/7d usage is ≤ 60%, its effective score is
≥ 4× the source's **and** (unweighted room score ≥ 2× **or** weekly urgency
factor ≥ 4×), required for the two latest usage samples (≥ 5 min apart,
latest ≤ 15 min old, older ≤ 30 min old, resets consistent within 2 seconds and
future when known; unknown-to-known transitions and real rollovers are rejected).
Only a completed successful response acknowledges the notice (SSE must reach
`message_stop` without a detected error/read/write failure). The first successful
response on the old account announces the
move (`X-Router-Rebalance: pending` + a generic `X-Router-Message`); a later
eligible request revalidates and switches after this conversation binding's
prior in-flight responses drain, and the header reads `switched`. `count_tokens` and
background Haiku calls join the lease but never drive a switch. The pending
announcement expires after 15 min and restarts discard it (re-announced);
if the destination stops qualifying the pending switch is cancelled. The
cancellable drain wait has a 2-second budget; timeout defers the move and serves
the still-usable source, never interrupts an old stream or forces a switch.
SQLite contention may add its own latency. The new account's prompt cache may
need a cold rebuild. Account-scoped files/containers/server tools latch durable
`conversations.account_bound`: later thin helpers and restarted pools cannot
move that binding, even with elective balancing off. A saturated bound pin stays
on its account for an honest upstream error; an unusable one returns the existing
orphaned-credential error instead of silently moving resources to another account.
This protects known bindings, not resources imported from an unknown account;
operator deletion of a credential/binding discards that association.
In-flight tracking is local to one pool/process — a single serving instance
is recommended (not cross-process safe). The headers are not necessarily
displayed by Claude Code, and no account IDs/names/usage are exposed in them.

**Compaction-aware handoffs** (`proxy/compaction.go`, `proxy/compaction_response.go`,
`pool/compaction.go`): both gateway hint headers and headerless inference actively
prefer the first compacted main request for an otherwise eligible elective move.
A summary request can prepare/announce a plan but never execute it. It gives
ordinary requests a fixed 60-second preference hold, and all elective execution
is suppressed while a summary lease is in flight; ordinary fallback then resumes
without changing existing thresholds. A confirmed boundary bypasses only the
one-minute evaluation debounce and preference hold, not quota checks, durable
cooldown, completed notice, affinity, or bounded draining. A boundary without a
previously completed notice does not create an immediate move.

The header path recognizes `x-claude-code-request-class: compaction` plus
`x-claude-code-compaction: manual|auto|reactive`, then `class: main` plus
`x-claude-code-context-compacted`. Gateway clients can optionally enable these
with **client-side** `CLAUDE_CODE_GATEWAY_HINT_HEADERS=1`; the body path needs no
client setup. Explicit helper classes, Haiku and count-only calls never consume
evidence. Both paths require stable `router.SourceHeader`/`SourceMetadataUID`;
never join content-derived keys by IP, user, or similar summaries.

Body inference recognizes the known CLI summary template only in the final
user message, validates the completed normal-stop assistant summary (JSON/SSE,
including gzip), applies the CLI's analysis/summary-tag and whitespace
normalization, and matches its SHA-256 digest and byte length to the leading
compacted user wrapper with a changed history prefix. The detector is independent
of full capture, keeps no raw summary in correlation state, and fails closed on
unsupported templates/protocol shapes or outputs above its 1 MiB cap. Evidence
publication and lease release share the pool mutex; older completions cannot
overwrite newer generations. The one-use boundary is consumed at dispatch, not
response success, so repeated hints/retries cannot rearm it. Evidence is capped
at 4,096 records with a 15-minute TTL; losing it on eviction/restart only loses
the optimization. Compaction never clears durable `account_bound`. Transactional
switch audit reasons distinguish `compaction-header` and `compaction-inferred`.
No client commands, prompts, or responses are injected or rewritten by this
feature; Codex/Gemini and shared scoring are untouched.

**Routing history and expiry shadow observations** (`pool/routing.go`, `pool/expiry.go`):
`EXPIRY_POLICY=shadow` (`--expiry-policy`, `CLAUDE_PROXY_EXPIRY_POLICY`) records
per-account forecasts once a minute; `off` disables the forecasts, not live
handoff history. There is deliberately **no enforcement mode**. Three observed
quota samples establish a destination-local range of percentage-point burn rates;
projection is limited to weekly resets within two hours and does not cross a 5h
reset. New bindings, pending handoffs, in-flight work and changing request rates
make incremental demand uncertain; counts/cache tokens are evidence, never quota
denominators. Missing quota, incomplete scoped limits, stream-success knowledge,
incremental demand and cold-cache cost remain explicit blockers. These are spare
capacity observations, **not per-conversation allocation recommendations** or
claims that a safe aggressive move is ready. No simulated reservations or source
relief are applied; a future enforcement design still needs destination-local
calibration and complete model-scoped eligibility.

The observer never changes pins, headers, selection RNG, `EffectiveScore`, or
Codex/Gemini balancing. Work is bounded (128 accounts, 20,000 recent requests,
4,096 local sessions, 500ms read budget); incomplete reads report uncertainty.
Same-reason observations are coalesced for 15 minutes, at most 64 writes/tick.
`usage_history.*_observed` distinguishes new valid measurements from historical
zeros of unknown provenance without changing normal scoring.

`routing_event` records hashed conversation references and bounded metadata only.
Actual elective switches commit their event atomically with the pin update;
other lifecycle observations use a 256-entry best-effort queue, with logged gaps
on overload/failure. Seven-day/50,000-row retention is pruned in 1,000-row batches.
The cookie-authenticated Control room **Routing activity** panel shows live moves,
pending/deferred/cancelled plans, and explicitly nonexecuted shadow forecasts.
This is operator visibility, not guaranteed inline Claude Code notification.
Error request logs now retain the requested model when no response model exists;
429 diagnostics distinguish upstream retry timing from the proxy's fallback,
without storing raw upstream error text.

> Selection stays **weighted-random** rather than greedy-best on purpose: bindings are sticky and usage is only polled every 10 min, so greedy would dump every new conversation onto one cred between polls (thundering herd) and overshoot. Weighted-random spreads load and self-corrects each poll cycle.

### Storage Schema (SQLite)

Tables (`internal/store/schema.go`), among them `plugins` and `plugin_env` (claudio plugins, env values are secrets), `routing_event` (hashed routing audit, see Selection Algorithm), `codex_account_weight` (operator base weights for sidecar accounts), `app_secret` (secrets generated once and kept across restarts, e.g. UI session signing; never exposed) and `user_tokens.email` (unique when set, partial index added in the ALTER list): `credentials` (incl. `provider`:
`anthropic` | `glm` | `mimo` | `codex` | `gemini` | `privatemode` | `custom` | `custom_openai`, added via
the swallow-duplicate `ALTER TABLE` mechanism — its `DEFAULT 'anthropic'` is
what migrates existing rows, no backfill needed),
`credentials.status_reason` / `status_since` and the `error_streak*` columns hold account-level suspension state (`suspended` is set only by `creds.RecordError`, and lifted by `SetStatus`, an endpoint change (`ingest.UpdateKeyEndpoint`), a token reconnect (`UpdateTokensWithSubscription`), or a generation success that started after the suspension (`MarkSuccess`)); `conversations` (whose `id` is the provider-qualified sticky key), `rr_cursor` (legacy round-robin state), `user_tokens` (named bearer tokens, plus the per-user usage cap `limit_output_tokens` / `limit_window_seconds`, `0` = unlimited, `block_suggestions` = suppress Claude Code's prompt-suggestion requests, and `spread_subagents` = give each Claude Code subagent its own binding, default `1`), `request_log` (one row per forwarded request, for per-user stats), `usage_history` (utilization snapshots driving selection), `prompt_log` (last user prompt per `POST /v1/messages`, `user_token_id` FK `ON DELETE SET NULL`; never stores responses, gated + retained by `CLAUDE_PROXY_PROMPT_RETENTION_DAYS`, captured in `internal/proxy/promptcapture.go` and pruned by its hourly janitor), `conversation_message` (opt-in whole-conversation capture: `UNIQUE(conv_id, seq)` where `seq` is the message's index in the request's `messages` array, so re-sent history is idempotent; same retention window and janitor as `prompt_log`). Deleting a credential cascades to `usage_history` (`ON DELETE CASCADE`); `conversations` bindings are cleared inside `creds.Delete`'s transaction, since older DBs created that FK without a cascade clause. `request_log` additionally carries per-request token usage columns (`model`, `input_tokens`, `output_tokens`, `cache_creation_tokens`, `cache_read_tokens`), added via the existing swallow-duplicate `ALTER TABLE` migration mechanism and populated by `internal/proxy/usagecapture.go` from the tee'd response stream (SSE and non-streaming JSON) — this feeds the web UI's token stats and never affects what the client receives. Core dependency: `modernc.org/sqlite` (pure Go, no CGO required); `guptarohit/asciigraph` for usage charts and `charmbracelet/bubbletea`+`lipgloss`+`bubbles` for the management TUI.

### Write contention (`internal/store/store.go`, `retry.go`)

SQLite allows exactly one writer at a time, and this proxy has many: the request
logger, the prompt/conversation capture writers, the usage poller, the pool and
credential janitors, and any `claude-proxy` CLI or TUI run against the same file
from another process. Losing a write race is normal; the connection is
configured so that losing one is survivable.

**`_txlock=immediate` is the load-bearing setting.** Every explicit transaction
takes the write lock at `BEGIN`. Without it, a transaction that reads before it
writes — `pool.Bind`, `creds.Delete` — pins a read snapshot, and any commit by
another connection in the gap makes the later write fail with
`SQLITE_BUSY_SNAPSHOT`. That error is returned **instantly and unconditionally**:
`busy_timeout` is never consulted, because no amount of waiting can make a stale
snapshot valid again. It surfaced to clients as `502 proxy: database is locked`,
since `Bind` is the only DB failure `failBind` maps to a 502. Taking the lock up
front converts that unretryable error into an ordinary wait.
`TestDeferredTxFailsOnConcurrentCommit` pins the hazard and
`TestConcurrentBindShapedWritesSucceed` pins the fix — the latter fails within
seconds if the DSN reverts to deferred.

Supporting settings: `synchronous=NORMAL` (the standard WAL pairing — durability
narrows to "the last commits may be lost on power loss", never corruption — and
dropping the per-commit fsync shortens every lock hold), `busy_timeout` 15s,
`SetMaxOpenConns(8)` (writers serialise anyway, so an unbounded pool only
deepens the queue each writer must outwait). `store.Retry` re-runs a
self-contained transaction on `store.IsBusy` with jittered backoff — jitter
matters, since writers backing off on identical schedules keep colliding on
identical schedules. `Bind` is wrapped in it; `ErrNoCredentials` and
`ErrCredentialOrphaned` are not busy errors, so they still fail fast.

**Deletes are batched, not unbounded.** `purgeExpired` removes retention-expired
rows `purgeBatch` at a time with a pause between batches. One unbounded `DELETE`
over a retention window holds the write lock for as long as it takes to finish,
which is precisely how a background janitor starves live requests past their
busy timeout.

## Configuration

The Docker/Compose workflow reads runtime configuration from `.env` (copy from
`.env.example`; `make env` also generates missing auth and Codex keys). A direct
`go run`/binary invocation reads flags and `CLAUDE_PROXY_*` environment variables
instead; it does not load `.env` automatically. The Codex/Gemini sidecar is
enabled for a direct run only when `CLAUDE_PROXY_CODEX_BASE_URL`,
`CLAUDE_PROXY_CODEX_API_KEY` and `CLAUDE_PROXY_CODEX_MANAGEMENT_KEY` are all set;
with any missing the sidecar is off and its two gateway credentials are marked
`disabled`, so Codex and Gemini models are neither listed nor served. Key
Compose variables:

| Variable | Default | Notes |
|---|---|---|
| `HOST_BIND` | `127.0.0.1` | Bind address; change to `0.0.0.0` only when behind TLS |
| `HOST_PORT` | `8787` | Listening port |
| `PROXY_AUTH_TOKEN` | _(empty)_ | Admin bearer token (`CLAUDE_PROXY_AUTH_TOKEN`, or `--auth-token`); empty = no auth. Per-user tokens (see `users`) authenticate alongside this. |
| `LOG_LEVEL` | `info` | `debug\|info\|warn\|error` |
| `LOG_FORMAT` | `auto` | `pretty\|text\|json\|auto` |
| `LOG_COLOR` | `auto` | `auto\|always\|never` |
| `UI_PASSWORD` | _(empty)_ | Web UI password (`CLAUDE_PROXY_UI_PASSWORD`); empty = UI disabled unless SSO (below) is set; ignored when it is. UI is served at `/` (old `/ui/*` paths 308-redirect); API prefixes `/v1/`, `/admin/`, `/api/`, `/health` are reserved |
| `MODELS_1M` | _(enabled)_ | Append `[1m]` model variants to `GET /v1/models` for Claude Code gateway model discovery (`CLAUDE_PROXY_MODELS_1M`); set `0` to disable |
| `REBALANCE_SESSIONS` | `1` | Proactive long-session rebalance for direct Anthropic subscriptions, announced via an API header notice (`CLAUDE_PROXY_REBALANCE_SESSIONS`; `0` disables it). Account-bound conversations never migrate. |
| `EXPIRY_POLICY` | `shadow` | `off` or `shadow` only (`CLAUDE_PROXY_EXPIRY_POLICY`, `--expiry-policy`). Records bounded unused-quota forecasts in Routing activity; never changes routing. |
| `OAUTH_CLIENT_ID` (+ `OAUTH_ISSUER`, `_CLIENT_SECRET`, `_REDIRECT_URL`, `_COOKIE_KEYS`, `_ALLOWED_EMAILS`) | _(empty)_ | Web UI single sign-on via OpenID Connect (`CLAUDE_PROXY_OAUTH_*`, env only; issuer default `https://oauth.vocdoni.org`). Set ⇒ replaces the password: `/api/login` 404s, sign-in at `/auth/login` (`internal/webui/sso.go`, `vocauth` kit). `_ALLOWED_EMAILS` = the administrators (empty ⇒ every signed-in account, warned at start); `CLAUDE_PROXY_LOGIN_DOMAINS` (default `vocdoni.org`) = who may sign in at all. Unset ⇒ password login, the open-source default; `CLAUDE_PROXY_OAUTH_INSECURE=1` allows `http://` URLs and drops the `Secure` cookie attribute. Contract in `docs/WEBUI.md` |
| `UI_SECURE_COOKIES` | _(empty)_ | Force `Secure` UI session cookies (`CLAUDE_PROXY_UI_SECURE_COOKIES`); auto-detected behind Traefik via `X-Forwarded-Proto` |
| `PROMPT_RETENTION_DAYS` | `7` | Retain prompt/full-capture rows; `0` disables capture (`CLAUDE_PROXY_PROMPT_RETENTION_DAYS`) |
| `CLIPROXY_API_KEY` | _(generated)_ | Private proxy-to-CLIProxyAPI API key; never sent to OpenAI (`CLAUDE_PROXY_CODEX_API_KEY` for a direct run) |
| `CLIPROXY_MANAGEMENT_KEY` | _(generated)_ | Server-side key for Codex OAuth/account management; never expose to browsers (`CLAUDE_PROXY_CODEX_MANAGEMENT_KEY` for a direct run) |
| `CLIPROXY_IMAGE` | pinned digest in `.env.example` | CLIProxyAPI sidecar image; upgrade deliberately and rerun Codex translation/tool/streaming tests |
| `CLAUDIO_DEFAULT_LIMIT` | _(empty)_ | Usage limit for members created by their first `claudio proxy login`: the same arguments as `claude-proxy users limit`, e.g. `"--tokens 1M --window 24h"`; empty or `0` = unlimited |
| `TLS_DOMAIN` | _(empty)_ | Set (with `TLS_EMAIL`) to enable Traefik + Let's Encrypt |
| `TLS_EMAIL` | _(empty)_ | Required contact address when `TLS_DOMAIN` is set |
| `TLS_CASERVER` | Let's Encrypt production | Use the staging directory while diagnosing certificate issuance |
| `TRAEFIK_LOG_LEVEL` | `INFO` | Traefik log level |
| `CLAUDE_PROXY_IMAGE` | `ghcr.io/p4u/claude-proxy:latest` | Override to use local build |

## Credential Management

For interactive management, prefer the TUI over individual Makefile targets:

```bash
make tui                         # Bubble Tea UI: credentials + users (needs a TTY)
# or, locally without docker:
go run ./cmd/claude-proxy tui --db ./data/proxy.db
```

TUI keys — Credentials tab: `r` refresh token, `u` update token from a fresh login file,
`w` set weight, `d` disable/enable (also re-enables a suspended credential), `x` delete, `i` import from file, `p` paste a
`.credentials.json` directly (multi-line; `ctrl+s` to import). Users tab: `c` create,
`R` rotate token, `d` disable/enable, `x` delete. `tab` switches tabs, `q` quits.

TUI keys also include `k` — add a static API key (GLM or MiMo).

### Adding a GLM (Z.AI) or MiMo API key

```bash
# Reads the key from stdin, which keeps it out of shell history and out of
# `ps` output (where a --key flag would be visible to any local user).
echo "$ZAI_KEY" | claude-proxy creds add-key --provider glm --label zai-main --plan pro
make add-key PROVIDER=glm LABEL=zai-main            # prompts for the key
make add-key PROVIDER=mimo LABEL=mimo-main ENDPOINT=sgp  # regional Token Plan key
```

The key is verified with a live `POST /v1/messages` using `max_tokens:1` before
it is stored. `GET /v1/models` is not an authentication check: some providers
return 200 for a garbage bearer token, and MiMo does not expose that endpoint at
all. A credential that cannot authenticate must never enter the pool, because the
selector would then hand live conversations to it. Duplicates are rejected by
access token (`creds.HasAccessToken`) — `HasRefreshToken` cannot work here, since
every API-key row stores an empty refresh token and would collide with every
other.

Key credentials store `expires_at` ~100 years out: the column is `NOT NULL` and
the refresher compares against it, so a date the refresh window can never reach
is simpler than threading a nullable expiry through every caller. The refresher
also skips non-refreshable providers outright. CLI, TUI and web UI all render it
as "never" rather than a date in 2126.

### Adding an Anthropic subscription from the web UI

*Add credential → Anthropic subscription* offers two methods. **Sign in with
Claude** runs the same OAuth login as Claude Code's `/login` from the proxy's
page: it opens claude.com's authorize page, the operator approves, Anthropic's
callback page shows an authentication code, and pasting it back finishes the
import — nothing to copy out of a terminal. **Paste credentials.json** is the
original method. *Update tokens* offers the same choice for reconnecting an
existing credential.

The flow uses Claude Code's client ID and its manual redirect
(`platform.claude.com/oauth/code/callback`), the only registered redirect that
is not a localhost port, so it works for a proxy on a remote host. The PKCE
verifier never leaves the server, a session is single-use and expires after 10
minutes, and the new token must read `/api/oauth/profile` — which also yields
the plan (`max`/`pro`/`team`/`enterprise`) — before anything is stored. Once
the exchange starts it completes even if the browser disconnects
(`context.WithoutCancel`), because the code cannot be used twice. A fresh
sign-in creates a new grant; it does not invalidate the account's other Claude
Code logins, unlike re-importing a `.credentials.json` that another process
also refreshes.

**Long-lived logins.** The sign-in asks only for `user:profile user:inference`
(`claudeoauth.Scopes`): the narrowest grant that serves `/v1/messages`,
`/v1/models`, plan detection and the usage API, so it no longer mirrors Claude
Code's scope set. It sends `expires_in: 31536000` (`LoginLifetimeSeconds`) at
the code exchange, which Anthropic answers with a one-year access token. Every
Anthropic login also has an absolute refresh deadline
(`refresh_token_expires_in`, about 27 days): a refresh never moves it, returns
an 8-hour token whatever `expires_in` it is sent, and is refused (400) once the
deadline has passed. The deadline is stored in `credentials.refresh_expires_at`
(0 = unknown, as for every login that predates the column) with Claude Code's
rule (`creds.nextDeadline`): a new login replaces it, a refresh only ever
lowers it, and an unknown one stays unknown. The web UI shows "login ends"
(`Credential.LoginEndsAt`, the later of the token expiry and the deadline,
warning under 7 days) and "refresh until"; `creds list` prints `LOGIN_ENDS` and
`REFRESH_UNTIL`; `creds export` carries `refreshTokenExpiresAt`.

**A working token is never refreshed**, since one refresh drops a year-long
token to 8 hours for good. The refresher calls the token endpoint only when the
stored expiry is within 5 minutes, for a `revoked` login, or after an upstream
401 that a liveness check confirms (`Refresher.RefreshRejected`). A 401 can
describe the request rather than the token (its headers and path come from the
client), so the proxy first reads `/api/oauth/profile` with the stored token
(`creds.CheckToken`, the sign-in's headers): a 200, or any answer other than
401, relays upstream's 401 and changes nothing; only a confirmed 401 refreshes
and retries once, and concurrent 401s on one token share one refresh. Manual
refresh (web UI, TUI `r`, `creds refresh`) follows the same rule and reports
the token as still valid instead. Imports never rotate a long-lived file: a
`.credentials.json` or export line whose `expiresAt` is more than a day away is
checked with `CheckToken` and stored as it is. A token-endpoint 400/401 revokes
the credential (`creds.ErrLoginRejected`, logged at ERROR); every other failure
is transient: the status stays, `retry_after` moves 60 s out so new
conversations avoid the credential, and the error is replayed for 30 s without
another token call. A refresh Anthropic has answered is stored on a context the
caller cannot cancel, with `store.Retry`. `expired` is no longer produced, and
legacy `expired` Anthropic rows are healed to `active` at startup.

> Not yet observed: a one-year token serving past its login's refresh deadline.
> Until a production credential passes its deadline (the canary, about 27 days
> after the first reconnect; record the result here), "refresh until" stays
> visible and an early rejection logs at ERROR "long-lived token rejected
> before its expiry". The proxy cannot revoke a token at Anthropic: deleting or
> reconnecting a credential leaves its old token valid, and whether the account
> can end that session from its Claude settings is unverified.

```bash
make import FROM=path/to/.credentials.json LABEL=myaccount [WEIGHT=5]
make update ID=cred_xxx FROM=path/to/new.credentials.json  # replace tokens from a fresh login
make list                        # Show all credentials with status/counters
make usage                       # Fetch live Anthropic 5h/7d usage for credentials
                                # (non-Anthropic providers have no usage API)
make usage ID=cred_xxx           # Fetch Anthropic usage for one credential
make usage-history PERIOD=24h    # Chart stored usage history (optional ID=cred_xxx)
make disable ID=...              # Exclude from selection
make enable ID=...               # Back to active; also lifts an automatic suspension
make rm ID=...                   # Delete credential
make refresh ID=...              # Refresh a token near expiry (skips a working one)
make weight ID=... W=N           # Adjust selection weight
make export-credentials > f.jsonl  # Backup current tokens to file
cat f.jsonl | make import-credentials  # Restore from backup
```

Weights default: `max/team/enterprise=5`, `pro=1` (derived from subscription tier in the credential file).

CLI equivalents live under `claude-proxy creds <import|add-key|set-endpoint|add-custom|update|export|import-bulk|list|usage|usage-history|disable|enable|rm|refresh|set-weight>`.

## User Token Management (multi-user auth)

Per-user named bearer tokens authenticate alongside `PROXY_AUTH_TOKEN`. Each forwarded request is attributed to a user in `request_log` for stats.

```bash
make user-create NAME=alice          # Create a user, prints its bearer token
make user-list                       # List all user tokens
make user-stats ID=utok_xxx PERIOD=24h  # Per-user request aggregation (omit ID for all)
make user-token ID=utok_xxx          # Print a user's bearer token
make user-disable / user-enable / user-rm / user-refresh ID=utok_xxx
```

CLI equivalents live under `claude-proxy users <create|list|stats|token|email|disable|enable|rm|refresh|limit|suggestions|subagents>`; `users email <id> <email>` sets a token's unique e-mail, which is how a claudio login finds an existing member.

### Blocking prompt suggestions per user

```bash
claude-proxy users suggestions utok_xxx on    # answer them locally, no quota spent
claude-proxy users suggestions utok_xxx off   # forward to Anthropic (default)
claude-proxy users list                       # SUGG column shows block/fwd
```

Also a switch in the web UI's Users table. See the section below for what these
requests are and why suppressing them is safe.

### Subagents on their own subscriptions per user

```bash
claude-proxy users subagents utok_xxx off   # subagents share the session's subscription
claude-proxy users subagents utok_xxx on    # each subagent gets its own binding (default)
claude-proxy users list                     # SUBAGENTS column shows spread/share
```

Also a switch in the web UI's Users table (`POST /api/users/{id}/subagents`). See
[Subagents on their own subscriptions](#subagents-on-their-own-subscriptions-internalpoolsubagentgo).

### Per-user usage limits

Each user token can carry a cap on how much they may spend over a **rolling
window**. Default is no limit; existing users are unaffected.

```bash
claude-proxy users limit utok_xxx --tokens 1M --window 24h  # set
claude-proxy users limit utok_xxx --none                     # clear
claude-proxy users list                                      # shows LIMIT + USED
```

**Metric — output tokens only.** `SUM(output_tokens)`; input, cache creation and
cache read are ignored. An earlier version counted weighted "billable units"
across all four token kinds, but cache reads dominate real traffic by two orders
of magnitude, which made the cap unrelatable to anything on the dashboard.
Values come from the `request_log` token columns populated by `usagecapture.go`.
Because no deployed database ever carried the old `limit_units` column, it was
renamed to `limit_output_tokens` rather than migrated.

**Rolling window, not calendar.** Usage is `SUM(output_tokens)` over `request_log` where
`user_token_id = ?` and `ts >= now - window` (the `(user_token_id, ts)` index
already exists). There is no counter state to drift and no calendar-boundary
burst hole; `request_log` is never pruned, so lookback is always safe.

**Unblock time is computed exactly, never estimated.** `usertoken.LimitStatus`
reads the window's rows ascending by `ts`, accumulates their output tokens, and finds
the first row where `total - accumulated < limit`; that row's `ts + window + 1s`
is the instant the user drops back under. It feeds both the `Retry-After` header
and the error message. This second pass only runs when the user is actually
blocked; a user with no limit configured performs **zero** queries.
`GET /api/users/{id}/usage?window_seconds=N` exposes the same rolling sum for an
arbitrary window (no limit required), which is what the web UI's *Edit limit*
modal shows so an operator can size a cap against real traffic.

Enforcement sits in `ServeHTTP` after the identity is known and *before*
`pool.Bind`, so a blocked request never touches credential state — no binding,
no counters, no status change. The blocked attempt is written to `request_log`
with status 429, empty `credential_id`/`conv_id` and zero tokens, so it shows up
as an error in per-user stats while contributing nothing to usage. Metering
errors fail open.

> **Known limitation:** token counts are only known after a response completes,
> so one large response can overshoot the cap — enforcement blocks the *next*
> request rather than truncating the current one. The client's `max_tokens` is
> deliberately never mutated to compensate.

## Blocking prompt-suggestion traffic (`internal/proxy/suggestions.go`)

Claude Code emits an extra `POST /v1/messages` per turn asking the model to
guess what the user will type next. In the CLI bundle it is
`querySource:"prompt_suggestion"`: a fork of the conversation with one appended
user message opening `[SUGGESTION MODE:`. It therefore carries the **entire
history**, costs a real round trip, and — because `promptcapture.go` records the
last user message — buries the user's actual prompts in the capture log.

`user_tokens.block_suggestions` opts a user out. The check sits in `ServeHTTP`
before both `enforceUserLimit` and `pool.Bind`, so a suppressed request spends
no quota, binds no credential, and is never captured. Users without the flag pay
one cheap body check.

Detection requires the marker to open the **last** message and that message to
be from the user — the exact shape the CLI produces. Quoting the marker later in
a prompt (asking about it, say) is deliberately left alone; `TestIsSuggestionRequest`
pins both directions.

The reply is a well-formed but empty completion — SSE or JSON, matching the
request's `stream` flag — reporting zero tokens, which is true since nothing was
sent upstream. Claude Code already treats an empty answer as a normal outcome
(it looks for a text block, finds none, and records `suppressed`, the same branch
as when its own filter rejects a too-long or evaluative suggestion), so nothing
errors and nothing retries. The user simply stops seeing typing suggestions.

Matching only the opening marker rather than the whole prompt means a reworded
body still matches; a **renamed** marker stops matching and requests are
forwarded exactly as before. That is the intended failure direction — a miss
costs one request, a false positive would silently swallow a real prompt.

## Subagents on their own subscriptions (`internal/pool/subagent.go`)

Claude Code sends `X-Claude-Code-Agent-Id` on every request a subagent makes,
side calls such as WebFetch's haiku request included, with the session's
`metadata.user_id`. A request is a **subagent candidate** (`proxy.subagentChild`)
when it is sticky, Anthropic with no custom host, keyed by `metadata.user_id`,
carries a valid agent id (1-128 of `[0-9A-Za-z_-]`, `router.ValidAgentID`) and
`usertoken.SpreadSubagentsFor` is true (no identity and the admin token: always;
a user token: `user_tokens.spread_subagents`, default 1). The proxy still passes
the session key; `AcquireScoped` swaps in the child key (`subagentKey`) and
reports it in `Lease.ConvID`. The subagent's first request decides how the
child row is created, inside the bind transaction:

- `StartChild` (portable and no `assistant` message: a fresh subagent's first
  turn): the anti-affinity pick;
- anything else (a fork, a subagent running before this shipped, an
  account-scoped first turn): the session row's credential while it is active
  or limited, else the ordinary pick. Its side requests and post-compaction
  turns then stay on that binding and its prompt cache.

The anti-affinity pick excludes the **family's credentials** (`familyQuery`: the
session row at any age, plus child rows seen in the last 15 minutes, a
primary-key range `id >= F||'/' AND id < F||'0'` bound as Go strings) while
another candidate keeps headroom `Score(1, 7d%) = Room(7d)^1.5 ≥ 0.25`; candidates
below the floor are dropped, and with none left the ordinary pick runs.
`account_bound` latches on a child row as on any binding. A child binding on a
`limited` credential (retry_after in the future, not account-bound) moves to an
active credential on its next request; a main binding keeps waiting for
claudio's switch. Subagent requests skip `Sessions.RecordRequest`, so
`/v1/claudio/session` keeps describing the main conversation. `request_log`,
`prompt_log` and `conversation_message` record the child key, and the `bind`
line adds `agent` and `family`. Rows are pruned only with their credential.

## Admin API

`AuthMiddleware` accepts either the admin `PROXY_AUTH_TOKEN` or any active per-user token; `/admin/*` routes require the admin token (or no token configured). Identity is carried in request context (`usertoken.Identity`).

- `GET /health` — liveness check
- `GET /admin/credentials` — credential list with status
- `GET /admin/conversations` — active conversation bindings
- `GET /admin/stats` — aggregate counters
- `POST /admin/credentials/:id/disable` — disable a credential
- `DELETE /admin/credentials/:id` — delete credential

A separate, cookie-authenticated API backs the web UI at `/api/*` (password
login, not `PROXY_AUTH_TOKEN`/user tokens); see [`docs/WEBUI.md`](./docs/WEBUI.md)
for the full contract (auth model, endpoints, response shapes).

## CI/CD

GitHub Actions (`.github/workflows/ci.yml`): lint → test → multi-arch Docker image (`linux/amd64` + `linux/arm64`) pushed to GHCR.

Image tags: `:latest` and `:sha-<short>` on `main`; semver tags on `v*.*.*` pushes.


## Claudio API (`internal/claudioapi`)

The `claudioapi` package implements the session-manager API consumed by the
[claudio](https://github.com/p4u/claudio) TUI client. It is guarded by a
**namespace reservation layer** that intercepts requests before `http.ServeMux`
sees them (see "Namespace reservation" below).

### Routes

| Method | Path | Auth required | Notes |
|--------|------|---------------|-------|
| `GET` | `/v1/claudio` | same as /v1/* | Discovery — `{version, capabilities}` |
| `GET` | `/v1/claudio/config` | same as /v1/* | Recommended client env vars |
| `GET` | `/v1/claudio/models` | same as /v1/* | Augmented model catalogue |
| `GET` | `/v1/claudio/me/stats` | user token only | Per-user stats (24h/7d/30d) |
| `GET` | `/v1/claudio/pool/health` | same as /v1/* | Coarse provider availability |
| `GET` | `/v1/claudio/session?id=<claude_session_id>` | same as /v1/* | Which credential serves a Claude Code session |
| `POST` | `/v1/claudio/session/switch` | same as /v1/* | Move a Claude Code session to another credential |
| `GET` | `/v1/claudio/plugins` | user token only | Enabled plugins: bundle `{url,sha256}`, `installed_id`, env (secrets); `no-store` |
| `POST` | `/v1/claudio/login/start` | **none** (SSO configured, else 404) | Device login: `{device_code,user_code,verify_url,interval_s:3,expires_in_s:600}` |
| `POST` | `/v1/claudio/login/poll` | **none** (SSO configured, else 404) | `{device_code}` → 428/429/200 `{token,email,name}`/410/403/404 |

Unknown paths return a local 404; wrong methods return 405. Neither is written
to `request_log`.

### Device login (`login.go`, `internal/webui/claudiologin.go`)

`AuthMiddleware` exempts exactly the escaped paths `/v1/claudio/login/start`
and `/v1/claudio/login/poll`: no identity is attached and a bearer on them is
ignored, never validated (a stale token must not 401 a login). `ServeHTTP`
dispatches them before the per-identity bucket, with per-IP fixed-window
limits instead (start 5/min, poll 40/min; `clientIP` = first
`X-Forwarded-For`). `claudioapi.Logins` holds pending logins in memory keyed by
`SHA-256(device_code)` plus the user code (never the plaintext device code,
never a token): ≤ 8 pending per IP (`429 too_many_pending`), ≤ 4096 total
(oldest evicted), swept every minute; denied/expired entries answer 403/410
for 10 min. A poll < 3 s after the previous one is `429 slow_down` without
touching the IP budget. Approval happens on the web UI page `/claudio/login`
(`vocauth.Require`, login-domain re-check, same-origin POST — `Origin: null`
is accepted only with `Sec-Fetch-Site: same-origin`, because the page's
`Referrer-Policy: no-referrer` makes browsers send null — CSP/XFO/no-store
headers, no script): it finds or creates the member's token by e-mail
(`usertoken.CreateForEmail`, `CLAUDIO_DEFAULT_LIMIT`) and stores only the user
id on the entry. Redemption moves approved → redeeming under the lock (one
poll wins), re-reads the user (missing → 404, not active → 403 denied) and
returns its current token. `main.go` wires one `Logins` into both
(`claudioH.SetLogins`, `webui.Options.Logins`) only when SSO is on.

### Session → credential (`/v1/claudio/session`)

Claude Code sends `X-Claude-Code-Session-Id` on every request. After the
sticky path picks a credential, `proxy.Handler` records
`(caller identity, session id) → credential` in `internal/sessionbind`, a
4096-entry in-memory LRU (no DB; lost on restart, refilled by the next request
of each live session). Invalid headers (not 8-64 chars of `[0-9A-Za-z_-]`) are
ignored, and observe-only requests (haiku, `count_tokens`) are not recorded
because they may be served by a different provider than the main model. The
endpoint returns `{session_id, credential{id,label,provider,plan}, bound_at,
last_seen, switched_at?, utilization{five_hour_pct,seven_day_pct,captured_at}?}`;
`utilization` is the latest `usage_history` row and only appears for providers
that poll usage. 400 for a bad `id`, 404 for an unknown session, a session
recorded under another user token, or a deleted credential (identical bodies,
so existence is not leaked). `main.go` wires it with
`claudioH.SetSessions(proxyH.Sessions)`.

### User-requested switch (`/v1/claudio/session/switch`)

`POST {"id":"<claude_session_id>"}` (capability `session_switch`) asks the pool
to move one session to another credential. `sessionbind` also records the pool
route of each session's latest main request (derived conversation ID, provider,
custom scope and allowed set), so the handler can find the binding; owner
scoping and the 404 rules are those of `GET /session`. `pool.RequestSwitch`
picks the destination with the normal picker (`activeCandidates` +
`weightedRandPick`: same provider and allowed set, active, not cooling down,
not saturated) with the current pin excluded, and installs a **user plan**
(`rebalancePlan.user`, routing reason `user`) that supersedes any elective
notice. Nothing moves yet: the reply is `202 {session_id, from, to, state:
"pending"}` (`to` null if the destination is no longer known). The session's
next generation request executes it through the existing `AcquireScoped`
drain path — it waits up to 2 s for in-flight requests on the old credential,
defers on timeout (old streams are never interrupted), then commits the pin
change and its audit event in one transaction and answers with
`X-Router-Rebalance: switched` (message "…switched subscriptions as
requested…"). A user plan skips the elective policy (`REBALANCE_SESSIONS`,
dwell, usage advantage, notice TTL, Anthropic-only), is not executed by
count-only/haiku requests, and is idempotent while pending. It is cancelled by a
pin change, account binding, or no eligible destination at execution time. No
alternative, or an account-bound conversation, is `409 no_alternative`.

### Namespace reservation

Any path whose **raw/escaped** form (before ServeMux canonicalises it) starts
with `/v1/claudio` is reserved and handled locally — it is **never** forwarded
to an upstream provider, logged to `request_log`, or forwarded to the `/v1/`
catch-all.

This covers the following bypass vectors that ServeMux would otherwise
misroute:

| Path | ServeMux behaviour without guard | Guard result |
|------|----------------------------------|--------------|
| `/v1/claudio%2Fmodels` | falls to `/v1/` catch-all | local 404 |
| `/v1/claudiox` | falls to `/v1/` catch-all | local 404 |
| `/v1/claudio/../messages` | 301 redirect → `/v1/messages` | local 404 |
| `/v1/claudio/%2e%2e/messages` | local mux match after decode | local 404 |
| `//v1/claudio/config` | 301 redirect (double slash) | mux redirect (count=0) |
| `HEAD /v1/claudio/*` | not covered by mux patterns | local 405 |

The guard is implemented as `Handler.WrapHandler(next http.Handler)`, which
checks `r.URL.EscapedPath()` before delegating to `next`. `ServeHTTP` adds a
second layer: it rejects any request whose `RawPath` is non-empty (encoded
chars in path) or whose decoded path contains `..` or `//`.

**Deliberate decision on `/v1/claudiox`**: any path whose first two segments
are `v1` and `claudio*` (i.e. the raw escaped path starts with `/v1/claudio`)
is treated as reserved. A client probing `/v1/claudiox` gets a local 404
rather than reaching the upstream. This is intentional: the namespace is
claimed in full to prevent future collisions and enumeration attacks.

### Authentication change (pre-existing fix)

When `adminToken` is empty, the `AuthMiddleware` previously allowed an
explicitly-supplied but disabled/revoked/unknown user token to pass through as
anonymous.  The fix:

1. Any bearer/x-api-key credential that fails both the admin and user-token
   checks is **always rejected with 401**, even when `adminToken == ""`.
2. The anonymous passthrough now additionally requires that **no user tokens
   exist in the database** — once any token is created, unauthenticated
   requests require a valid credential.

### Isolation guarantees

1. **No upstream forwarding.** `claudioapi.Handler` never calls `pool.Bind`,
   never selects a credential, and never makes an outbound HTTP request.
2. **No `request_log` writes.** The handler does not call `logRequest`. A test
   asserts zero rows after hitting all endpoints (including bypass paths).
3. **`/me/stats` and `/plugins` identity check.** Admin tokens and anonymous
   callers (nil or empty `UserTokenID`) receive 403. Queries are scoped by `user_token_id` so
   user A cannot see user B's data.
4. **`/pool/health` opacity.** Only a coarse status string per provider is
   returned (`ok|busy|saturated|unavailable`). No credential IDs, labels, raw
   percentages or counts are exposed. A 30 s in-memory cache prevents probing.
   Cache is only updated on a fully successful DB query (failed queries keep
   the last good snapshot). Concurrent refreshes are coalesced.
5. **Rate limiting.** A per-identity token bucket (1 req/s, burst 10) prevents
   enumeration.
6. **Limited credentials.** A credential with `status='limited'` and a
   `retry_after` deadline in the future is always counted as saturated —
   absent usage_history snapshots never imply health for limited credentials.
7. **`by_model` serialisation.** Always emits an array (`[]`), never `null`.

### Model catalogue sharing

`proxy.Handler.GetCatalogue()` exposes the already-cached `/v1/models` body as
parsed `[]map[string]any` entries. `claudioapi` calls this method directly
instead of making a synthetic HTTP request through the forwarding path.

`proxy.Handler.StartCatalogueRefresh(ctx)` is called at startup to warm the
cache before any client sends GET /v1/models.  It calls `refreshCatalogueOnce`
immediately and then repeats on `modelsCacheTTL` (5 min). The background fetch
uses a provider credential (exactly as `/v1/models` does); claudio requests
never trigger upstream forwarding of their own request.

### Default model IDs

`/v1/claudio/config` derives `ANTHROPIC_DEFAULT_*_MODEL` values by scanning the
augmented catalogue for the **first `[1m]` entry per family** (fable, opus,
sonnet, haiku). "First" means catalogue order, which is newest-first: Anthropic
returns models sorted newest-first, and `augment1M` inserts `[1m]` rows before
their base entry, preserving that order. A family with no `[1m]` entry is
omitted from the env — model IDs are never hardcoded.

### Provider labels

`/v1/claudio/models` determines the `provider` field for each entry via
`provider.ForModel(id)`, which handles advertised aliases (`claude-glm-*` →
`glm`, `claude-gemini-*` → `gemini`, etc.) using the canonical routing table
rather than a hand-rolled prefix switch.

### Registration

`cmd/claude-proxy/main.go` wires things up in this order:

```go
claudioH := claudioapi.New(mux, db, proxyH)   // registers on mux + returns *Handler
proxyH.StartCatalogueRefresh(ctx)              // warm catalogue at startup
// ...
srv.Handler = proxy.AuthMiddleware(..., claudioH.WrapHandler(mux))
```

Request flow: `AuthMiddleware` → `WrapHandler` (raw-path guard) → `ServeMux`.
