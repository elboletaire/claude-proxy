# Web UI — architecture & API contract

Management/monitoring dashboard served by the same `claude-proxy` binary, embedded
via `go:embed`. No Node toolchain: the frontend is hand-written ES modules + a
vendored chart library, committed to the repo under `internal/webui/static/`.

## Auth model

- Env var `CLAUDE_PROXY_UI_PASSWORD` (compose maps `.env` `UI_PASSWORD`). Empty ⇒ UI disabled
  (root serves nothing; pre-UI behavior).
- `POST /api/login` `{"password":"..."}` → constant-time compare → on success sets
  `HttpOnly; SameSite=Strict; Path=/` session cookie (`cpui_session`), HMAC-SHA256-signed
  value `expiry|nonce|mac`, key derived at startup: `HMAC(SHA256(password), secret)`, where
  `secret` is 32 random bytes generated once and persisted in the `app_secret` table. Sessions
  therefore survive restarts and deploys, and changing the password ends all of them.
  Sessions last 30 days. 429 after 5 failed attempts per IP per minute.
- `POST /api/logout` clears the cookie. `GET /api/session` → `{"authenticated":bool}`
  (plus `"admin":true` when authenticated: the password is the administrator's); a
  valid session past half its lifetime is re-issued there (sliding expiry), so the page-load
  check keeps a regularly used dashboard logged in. The token stays in an `HttpOnly` cookie —
  not `localStorage` — so page scripts can never read it.
- All other `/api/*` require a valid cookie → 401 otherwise.
- **Single sign-on (optional, replaces the password).** Setting `CLAUDE_PROXY_OAUTH_CLIENT_ID`
  (compose: `.env` `OAUTH_*`) switches sign-in to an OpenID Connect provider through the
  `vocauth` kit (`github.com/vocdoni/oauth/go`, `internal/webui/sso.go`): issuer
  `CLAUDE_PROXY_OAUTH_ISSUER` (default `https://oauth.vocdoni.org`), `_CLIENT_SECRET`,
  `_REDIRECT_URL` (must be `https://<host>/auth/callback`, exactly as registered), `_COOKIE_KEYS`
  (comma-separated base64 32-byte keys), optional `_ALLOWED_EMAILS` (the administrators;
  empty makes every signed-in account one), `CLAUDE_PROXY_LOGIN_DOMAINS` (who may sign in at
  all, default `vocdoni.org`), `_INSECURE=1` for a localhost dev provider only. Read from the
  environment only, never flags. A half-configured SSO stops the server instead of falling back
  to the password. In this mode:
  - Sign-in and administration are split: every verified account of a login domain gets a
    session, but every `/api/*` route except `/api/session` (and `/api/login`, `/api/logout`, which stay 404 under SSO) answers `403 {"error":"not an
    administrator"}` unless the e-mail is in `_ALLOWED_EMAILS` (when that list is set). Every
    `_ALLOWED_EMAILS` address must belong to a login domain: otherwise the server refuses to
    start, naming the address and the domains.
  - `GET /auth/login` (302 to the provider, PKCE S256), `GET /auth/callback`, `POST /auth/logout`
    (same-origin form only) are the kit's routes; `POST /api/login` and `/api/logout` answer 404
    and no password or `cpui_session` cookie opens anything.
  - The session is the kit's encrypted `vocauth_session` cookie (HttpOnly, Secure, SameSite=Lax),
    absolute 7 days (the kit's maximum; it does not slide).
  - `GET /api/session` → `{"authenticated":bool,"method":"sso","user":{"email","name"},"admin":bool}`
    (`user` and `admin` only when authenticated; password mode answers `"method":"password"`).
    `admin` is whether the e-mail may use `/api/*`; when it is `false` the SPA shows one line,
    "Signed in as <e-mail>. This account is not an administrator; claudio login is at
    /claudio/login.", instead of the admin shell. Otherwise the SPA shows a *Sign in with Vocdoni* link
    instead of the password field, the signed-in e-mail in the sidebar, and signs out with a
    same-origin form POST (which does not end the browser's Google session).
  - Because Lax lets the cookie ride a top-level cross-site navigation, every non-GET `/api/*`
    call must also carry `Origin` equal to the redirect URL's origin (or, without `Origin`,
    `Sec-Fetch-Site: same-origin`) → 403 otherwise. Each such change is logged with the
    operator's e-mail.
  - Sign-in starts and callbacks are rate-limited to 20 per IP per minute.
- **Routing:** the UI is served at the root `/`. Reserved prefixes `/v1/`, `/admin/`, `/health`, `/api/` route to their handlers; every other path serves the SPA (deep-link fallback to index.html). `/ui` and `/ui/*` permanently redirect to `/`. `proxy.AuthMiddleware` passes non-`/v1/` non-`/admin/` paths through untouched when the UI is enabled (webui does its own cookie auth); with the UI disabled, unknown paths keep the pre-UI 401/404 behavior;
  same-origin only, no CORS headers needed.
- If `TLS_DOMAIN` is set the cookie gets `Secure`. (Detected via `X-Forwarded-Proto: https`
  from traefik, or new optional env `CLAUDE_PROXY_UI_SECURE_COOKIES=1`.)

## Token usage capture (proxy change)

`request_log` gains additive columns (existing swallow-duplicate ALTER mechanism in
`internal/store/store.go`): `model TEXT NOT NULL DEFAULT ''`, `input_tokens INTEGER NOT NULL
DEFAULT 0`, `output_tokens INTEGER NOT NULL DEFAULT 0`, `cache_creation_tokens INTEGER NOT
NULL DEFAULT 0`, `cache_read_tokens INTEGER NOT NULL DEFAULT 0`.

`internal/proxy/proxy.go` `forward()` tees the response body while streaming:
- SSE (`text/event-stream`): scan `data:` lines; `message_start` → model +
  `usage.input_tokens` + cache tokens; `message_delta` → final `usage.output_tokens`.
- Non-stream JSON: buffer up to 1 MiB, parse top-level `model` + `usage`.
- `Content-Encoding: gzip` → parse side wraps a streaming gzip reader (client still
  receives original bytes verbatim). Parse failures are silent (usage stays 0) and must
  never affect the client stream.

## REST API (all JSON, cookie-auth, prefix `/api`)

Periods: `1h|6h|24h|7d|30d` (reuse `usage.ParsePeriod`), **or a custom window via
`from`+`to` (unix seconds, `from<to`, span ≤ 90d), which overrides `period`**. This
applies to every endpoint taking `period` (stats/*, usage/history). Timeseries
endpoints take optional `buckets` (default 60, max 200); server buckets rows over
the selected window into equal intervals.

### Overview
- `GET /api/overview` → totals for header tiles:
  `{requests_24h, tokens_24h:{input,output,cache_read,cache_creation}, active_conversations,
    credentials:{total,active,limited,errored}, users_total, avg_latency_ms_24h,
    error_rate_24h}`.

### Statistics
- `GET /api/stats/requests?period&buckets&group_by=user|credential|none` →
  `{buckets:[ts...], series:[{id,label,requests,errors,tokens_in,tokens_out}...]}`
  (per bucket arrays; aggregated over `request_log`).
- `GET /api/stats/tokens?period&buckets&group_by=user|credential` → same shape,
  values = token sums.
- `GET /api/stats/users?period` → per-user scalar table (lift the CLI query from
  `cmd/claude-proxy/main.go` `usersStats` into a reusable func):
  `[{id,name,requests,ok,errors,tokens_in,tokens_out,cache_read,cache_creation,
     bytes_sent,bytes_received,avg_latency_ms,conversations}]`.
- `GET /api/stats/latency?period&buckets` → `{buckets:[...], avg_ms:[...], p95_ms:[...]}`.

### Subscription value (recorded tokens and quota-equivalent estimates)

The separate `#/subscription-value` page compares providers and subscription
cohorts without treating quota percentage as a fixed token ledger.

- `GET /api/stats/subscriptions?period=30d&quota_window=seven_day` →
  `{from,to,as_of,window,requests,tokens,groups,accounts,daily,capacity_history,models,notes,truncated}`.
  This endpoint defaults to **30d**, also accepts **90d** in addition to the
  common periods, and supports custom `from`+`to`. The quota window is
  `seven_day` (default) or `five_hour`. Historical totals use `[from,to)`;
  current-window figures are independent of that historical selection. Bounds
  must be nonnegative, ordered and not in the future. Responses are `no-store`;
  queries have a **10-second** server budget and stop when the request is
  canceled. Interrupted/over-budget queries return `503` rather than fabricated
  empty data.
- `tokens` always has integer fields
  `{input,output,cache_creation,cache_read,total}`. Input means uncached input:
  for custom OpenAI hosts the cached subset is subtracted from the inclusive
  stored prompt count **in this report only**. Categories and total are additive
  for recorded totals and individual estimates.
- `groups[]`: `{key,provider,provider_name,plan,tier,label,attribution,credentials,
  requests,tokens,estimate,estimate_samples,estimate_low,estimate_high}`.
  Groups use **current** provider/plan/tier metadata, never selection weight.
  `attribution` is `credential`, `gateway` or `unknown`. Estimate/low/high are
  per-field median/Q1/Q3 across valid account-cycle samples; the median total
  need not equal the sum of category medians. Missing estimates are `null`,
  not zero. Raw future tiers remain distinct; recognized 5×/20× tiers normalize.
- `accounts[]`: `{id,name,provider,plan,tier,group_key,attribution,requests,tokens,current}`.
  `current`, when available, contains
  `{start,reset_at,observed_at,used_pct,requests,tokens,estimate,delta_pct,samples,reason}`.
  Its recorded tokens cover the nominal quota-window start through the quota
  observation, inclusive, so the percentage and tokens have the **same as-of
  timestamp**. The estimate uses a separate matched observation interval.
  Reasons explain absent evidence, stale readings or partial coverage.
  **`observed_at == 0` is an unavailable-data placeholder**: clients must not
  render its zero percentage/counters as measurements. A genuine observed 0%
  has a positive timestamp. When an older valid reading is retained behind an
  invalid or stale latest observation, the UI labels it "Last observed" and
  marks current quota unknown.
- `daily[]`: `{ts,group_key,requests,tokens}` (UTC days).
  `models[]`: `{group_key,model,requests,tokens}`. Model mix is descriptive:
  an all-model quota delta does not establish a per-model allowance.
- `capacity_history[]`: `{group_key,credential_id,start,end,reset_at,observed_at,
  tokens,estimate,delta_pct,samples}`. Each sample is the longest qualifying
  contiguous interval in one account/reset cycle, with endpoints in the report
  range. The inference is **recorded tokens in `(start,end]` × 100 / percentage
  points consumed**. It requires at least two valid distinct observations,
  10 percentage points and 30 minutes. There is no invented zero baseline;
  reset changes, decreases, invalid/unobserved readings and conflicting
  timestamps break continuity. Reset jitter is tolerated only within 2 seconds
  of a canonical reset. Current estimates are suppressed after reset or when
  the latest reading is older than 30 minutes.

All counters are **proxy-observed**, not a provider billing ledger. External
traffic is invisible, old zero counters may mean missing accounting, and
interrupted streams can retain only partial usage. Request timestamps are
response-log times, not exact upstream billing timestamps. Historical quota
rows without valid observation flags are not calibration evidence. Changes in
model/cache mix or unseen traffic can change estimates without a plan change.

Codex/Gemini requests are attributed only to their shared gateway; no local
per-account token correlation or stored quota history exists, so these cohorts
show all-plan provider totals, never an invented account allocation. Other
providers without quota history show recorded tokens only. Deleted credentials
remain explicit unknown cohorts rather than disappearing. History is grouped
retrospectively using current metadata, not plan-at-request-time snapshots.
`truncated` and `notes` disclose bounded/incomplete evidence. The report does
not change routing, selection weights, quotas or limits and makes no monetary
value claims.

### Subscription usage (remote limits)
- `GET /api/usage/current` → per credential, latest snapshot + live counters:
  `[{credential_id,label,subscription_type,provider,has_usage_api,status,weight,
     five_hour:{pct,resets_at},seven_day:{pct,resets_at},
     seven_day_scoped?:{pct,resets_at,label},captured_at,selection:{...}}]`
  (from `usage_history` latest row per cred; include resets_at).
  `seven_day_scoped` is the model-scoped weekly cap Anthropic publishes as a
  `weekly_scoped` entry in the usage API's `limits[]` — `label` names the model
  (`"Fable"` today). It is omitted when the plan has none. It replaces
  `seven_day_sonnet`, which the usage API now always returns as `null`.
  A window Anthropic returned as `null` carries `unreported: true` with a
  placeholder `pct: 0`. Team seats are the common case: they publish only a
  5-hour session and the model-scoped weekly cap, so `seven_day` is unreported
  and the UI says so instead of drawing 0%. The scoped cap is not substituted
  for it, since it counts only that model's traffic. Selection scoring is
  unchanged and still reads the stored 0 (full weekly room).
  Credentials with `has_usage_api: false` never have a snapshot, so their
  percentages are 0 and `captured_at` is null. They instead carry
  `metered:{five_hour,seven_day}` — each `{requests,input_tokens,output_tokens,
  cache_read_tokens,cache_creation_tokens}` summed from `request_log` over that
  rolling window. The UI renders these where the meters would go, with no bar:
  there is no published allowance, so there is deliberately no percentage, and
  the figure counts only traffic through this proxy. Credentials with a real
  usage API omit `metered`. Codex rows (`provider: "codex"`) carry OpenAI's
  plan name in `subscription_type` (`team`, `prolite`, …) and only the windows
  OpenAI enforces: `seven_day_scoped` is never present, and a plan without a
  5-hour limit (`prolite`) sets `five_hour.absent: true`, which the UI reads
  as "do not draw this meter". A window whose last known reset has already
  passed is rolled over — `pct: 0`, `resets_at: null` — because the sidecar
  only refreshes signals when the account serves a request, and an idle
  account's old reading describes an allowance that has since reset.
  `selection.share_pct` is totalled **per provider**, matching the pool's provider-scoped candidate set: a lone
  GLM key takes 100% of GLM traffic, not a few percent of the global total.
- `GET /api/usage/history?period&credential_id?` → time series of pct values per
  credential for charts: `{series:[{credential_id,label,points:[{ts,five_hour_pct,
  seven_day_pct,seven_day_scoped_pct}]}]}`.

### Credential management (wraps `internal/creds`, `internal/ingest`)
- `GET /api/credentials` → extended `credView` (reuse fields from `internal/admin`),
  including `provider` (`anthropic` | `glm` | `mimo` | `codex` | `gemini` |
  `privatemode` | `custom` | `custom_openai`), optional `rate_limit_tier`, and `has_usage_api`. The latter is
  false for providers publishing no utilization endpoint; the UI uses it to hide
  the usage meters, the expiry date and the OAuth-only row actions (Refresh,
  Update tokens) rather than showing 0% and a synthetic far-future date.
  `refresh_deadline_at` and `login_ends_at` (RFC3339 UTC) are present only when
  the login's refresh deadline is known: the first is that deadline, after
  which the token endpoint refuses the refresh token; the second is when the
  login stops serving, the later of the deadline and `expires_at`. The UI shows
  them as "refresh until" and "login ends" (warning style under 7 days,
  "login ended — sign in again" once past).
- `POST /api/credentials` `{credentials_json, label, weight?}` → import pasted
  `.credentials.json` (use `ingest.ImportFromJSON`; verifies liveness, rejects dupes).
- `POST /api/credentials/{id}/tier` `{tier:string}` → `{ok:true}`. Updates only
  the statistics label (such as `5x` or `20x`), never weight/status/quota. Empty
  clears it. Labels must be valid UTF-8, at most 128 trimmed bytes, without
  control characters; invalid input returns `400`, unknown credentials `404`,
  and synthetic sidecar gateways `409`. New Anthropic imports retain
  `claudeAiOauth.rateLimitTier`; browser sign-in reads
  `organization.rate_limit_tier`. Same-plan reconnects retain known metadata
  when a tier is missing; a changed plan clears an obsolete tier unless the
  new login supplies a replacement. JSONL backups preserve the tier.
- `POST /api/credentials/keys` `{provider, api_key, endpoint?, label?, plan?, weight?}`
  → add a static API key (`ingest.ImportKey`). `provider` is `glm`, `mimo` or
  `privatemode` (verified through the privatemode-proxy sidecar).
  `endpoint` is a short name from the provider's endpoint list (`sgp`, `ams`,
  `cn`, `payg`, `global`) or a full `https://` URL; empty selects the provider
  default. Verified before storing with a live `max_tokens:1 POST /v1/messages`
  — **not** `GET /v1/models`, which `api.z.ai` answers 200 for any bearer token
  and MiMo does not serve at all. Duplicates rejected by access token. `400` on
  a rejected key (the message names the endpoint that rejected it, since a
  right-key/wrong-cluster mistake otherwise looks identical to a bad key), an
  unknown provider or endpoint, or an OAuth provider (which needs `POST
  /api/credentials` instead).
- `GET /api/credentials/endpoints` → endpoint presets per key-based provider:
  `{glm:{name,default,endpoints:[{name,desc,url}]}, mimo:{...}, privatemode:{...}}`. Served from the
  Go registry so the UI keeps no copy of it. OAuth providers are omitted.
- `POST /api/credentials/{id}/endpoint` `{endpoint}` → move an API-key credential
  to another cluster (`ingest.UpdateKeyEndpoint`). Accepts a preset name or a
  full `https://` URL. The key is **re-verified against the new endpoint before
  anything is written**; on failure the credential is left untouched and the
  `400` names the endpoint that rejected it. On success a `revoked`/`expired`/
  `limited` status is healed to `active`. `400` for OAuth credentials, whose
  endpoint is fixed.
- `POST /api/credentials/probe` `{provider?, base_url, api_key?, model?}` →
  interrogate a candidate custom host **without storing anything**, so the modal can show what was found
  and let the operator correct it: `{ok, error?, auth_required, has_models_api,
  has_count_tokens, reported_model, models:[{id,display_name,context_window?,
  max_output?}]}`. `context_window` is absent when the host publishes no
  `/v1/models` — it is undiscoverable there and is never guessed. Set provider
  to `custom_openai` to probe `/models` and `/chat/completions`; omitted means
  the existing `custom` Anthropic protocol.
- `POST /api/credentials/custom` `{provider?, base_url, api_key?, label?, models?, weight?}`
  → add a custom Anthropic or OpenAI API host. The host
  is probed again here rather than trusting the modal's earlier probe, since the
  URL or key may have changed since. `models` overrides discovery; omitted, the
  discovered catalogue is used. `400` if the host is unusable or no model could
  be determined.
- `POST /api/credentials/{id}/models` `{models:[{id,display_name?,context_window?,max_output?}]}`
  → replace a custom host's declared model list after creation
  (`creds.SetModels`): rename an id, set a context window the probe could not
  discover, or add/remove entries. Ids are trimmed and must be non-empty and
  unique within the credential (case-insensitive); `context_window`/`max_output`
  must not be negative (0 = unknown, omitted from `/v1/models`); an id carrying
  the advertise prefix (`claude-`, `claude-openai-`) or a trailing `[1m]` is
  rejected — the former would be advertised as if it were a native
  Anthropic/Codex model, the latter can never match a request. The same id on
  several hosts stays allowed: that is pooling.
  Renaming or removing an id changes what `/v1/models` advertises; sessions
  addressed to the old id stop resolving until they switch models. `400` for
  non-custom providers or an invalid list, `404` unknown id, `409` for
  synthetic gateway rows. The catalogue cache follows on the next
  `/v1/models` request: its fingerprint hashes the full model entries.
- `POST /api/credentials/oauth/start` → `{session, url}`. Begins an Anthropic
  subscription sign-in from the browser (`internal/claudeoauth`), using Claude
  Code's own OAuth client and its manual-code flow: `url` is claude.com's
  authorize page with a PKCE challenge, and the redirect is
  `platform.claude.com/oauth/code/callback`, which shows the operator an
  authentication code instead of calling a localhost port — so it works for a
  remote proxy. The PKCE verifier stays in server memory (10-minute sessions,
  at most 32 in flight); the browser holds only the opaque `session`.
- `POST /api/credentials/oauth/exchange` `{session, code, label?, weight?, credential_id?}`
  → `{ok,id,label,status,subscription_type,weight}`. `code` is what Anthropic
  displayed (`code#state`), a full callback URL, or a bare code; a state from a
  different sign-in is refused before contacting Anthropic. The code is
  exchanged at the token endpoint the refresher uses, for the scopes
  `user:profile user:inference` and with `expires_in: 31536000` (a one-year
  access token; Anthropic honours it only at the exchange, never on a
  refresh), and the login's refresh deadline (`refresh_token_expires_in`) is
  stored with it. Once the exchange starts it completes even if the browser
  disconnects, since the code cannot be used twice. Then
  `GET api.anthropic.com/api/oauth/profile` proves the token works and maps
  `organization_type` to the plan (`claude_max` → `max`, …; an account without a
  subscription is refused). Without `credential_id` a new credential is added
  (label defaults to the account e-mail, weight to the plan default); with one,
  that credential's tokens are replaced and its status set active, keeping its
  label, weight and history. Sessions are single-use — any failure needs a new
  sign-in. An unknown `credential_id` (`404`) or a sidecar gateway (`409`) is
  rejected before the code is spent. Responses never contain tokens.
- `POST /api/credentials/oauth/cancel` `{session}` → forget a pending sign-in.
- `POST /api/credentials/{id}/disable` | `/enable` (SetStatus disabled/active)
- `POST /api/credentials/{id}/refresh` → `{ok,id,refreshed,expires_at}`. Not
  forced (`Refresher.Refresh`): the token endpoint is called only when the
  access token expires within 5 minutes or the login is `revoked`, because a
  refresh replaces a year-long token with an 8-hour one for good. Otherwise
  nothing changes and `refreshed` is false; the UI toasts "Token refreshed" or
  "Token still valid, nothing to refresh". `502` with the error on a failed
  refresh.
- `POST /api/credentials/{id}/weight` `{weight}` (creds.SetWeight)
- `POST /api/credentials/{id}/settings` `{label, weight}` → atomically edit the
  native credential's display name and selection weight. Labels are trimmed,
  limited to 200 characters, and an empty label clears the name; weight is an
  integer ≥ 1. Returns `{ok,id,label,weight}` without tokens. `400` for invalid
  input, `404` for a missing credential, `409` for synthetic gateway rows.
  Does not alter provider, endpoint, status, models, or OAuth/API-key secrets.
  Endpoint changes use the independently verified `/endpoint` operation.
- `GET /api/credentials/{id}/limit-reset` → rate-limit reset availability for a
  saturated Anthropic subscription. **Experimental and undocumented**: it wraps
  an Anthropic experiment (the `cedar_ember` block of `GET /api/oauth/usage`, and
  `POST /api/organizations/{org}/reset_rate_limits`) that the Claude Code CLI
  reads but Anthropic does not document. It may change or disappear without
  notice, and it was not exercised against a live account when written; every
  response is tolerated defensively, and any failure simply means no reset is
  offered. Only Anthropic OAuth credentials can reset. The route answers without
  contacting Anthropic unless the latest `usage_history` snapshot has a window
  at 100%. Every saturated window must be cleared: with both five-hour and
  seven-day at 100%, only a grant clearing both is offered (a `gives_back_weekly`
  grant counts for seven-day). The reset status is cached for 60 seconds.
  Response (HTTP 200):
  - `{"available":false,"reason":"not_saturated"}`: no window at 100%; no upstream call.
  - `{"available":false,"reason":"unsupported"}`: not an Anthropic credential, or
    the account publishes no `cedar_ember` block.
  - `{"available":false,"reason":"<why>"}` otherwise, with `cooldown_until` and
    `weekly_resets_at` when the status has them. `<why>` is the grant's
    `unavailable_reason`, the account's `ineligible_reason`, `cooldown`,
    `no resets left`, `no grant clears five_hour`, and so on.
  - `{"available":true,"saturated_window":"five_hour"|"seven_day"|"five_hour+seven_day","grant":{"id","label","kind","resets_left","ends_at"},"cooldown_until"?,"weekly_resets_at"?}`:
    `saturated_window` joins every window at 100% with `+`;
    `kind` is the grant's type (`session`, `weekly` or `full`), `ends_at` is
    RFC3339 or null.
  `502` when the status request to Anthropic fails.
- `POST /api/credentials/{id}/limit-reset` `{grant_id}` → spend the grant
  (`usage.ClaimReset`). **Experimental, as above.** `grant_id` must match
  `[a-z0-9_-]{1,40}`, else `400`. The credential's lock serialises concurrent
  POSTs, so only one claim is sent. Under that lock the route re-reads the
  latest snapshot and the reset status, and sends nothing unless the window is
  still saturated and the named grant is still offered. Otherwise it answers
  `409` with `{"available":false,"reason":"<why>"}` (the GET shape, with no
  grant; a grant that is no longer offered reports `grant not offered`). The
  claim's `request_id` is an idempotency key: it is reused for the same
  credential and grant for 10 minutes after a claim that ended in `unavailable`,
  `rate_limited`, `auth_error` or a transport error, and is fresh otherwise.
  The organization UUID comes from `GET /api/oauth/profile`. The response is
  `200` with Anthropic's answer, whatever its value:
  `{"result":"reset"|"already_used"|"not_limited"|"cooldown"|"ineligible"|"unavailable"|...,"reason"?,"resets_left"?,"cleared"?,"weekly_resets_at"?,"cooldown_until"?}`.
  `rate_limited` (Anthropic answered 429) and `auth_error` (401/403) are
  returned the same way, with `reason` set to the HTTP status. Other non-200
  statuses come back as `unavailable`. `502` when the profile lookup or the
  claim fails in transport. On `reset` the route heals a `limited` credential to
  `active` (`creds.MarkSuccess`), takes a fresh usage snapshot, and drops the
  status cache. `400` for an invalid body, `404` for an unknown credential.
- `PUT  /api/credentials/{id}/tokens` `{credentials_json}` → `ingest.UpdateFromFile` logic
- `DELETE /api/credentials/{id}` (creds.Delete)

### OpenAI Codex account management

These routes are available only when the CLIProxyAPI sidecar URL and both
internal keys are configured. The browser never receives the management key or
OAuth tokens; list responses are rebuilt from an allowlist of safe fields.

- `GET /api/codex/accounts` → `{configured,accounts:[{name,auth_index,email,label,
  status,status_message,account_type,account,disabled,unavailable,next_retry_after,
  blocked,success,failed,last_refresh,weight}]}`. Non-Codex sidecar auth files and
  token/JWT fields are dropped; a missing weight is displayed as the sidecar
  default of 1. `blocked` is the field to render as errored: the sidecar leaves
  `status:"error"` and `unavailable:true` in place after its cooldown
  (`next_retry_after`) has passed, until the account next serves a request, while
  it is already selectable again. `blocked` applies the sidecar's own rule
  (disabled, or unavailable with a retry time still in the future or none at
  all).
- `POST /api/codex/oauth/start` → `{url,state,callback_uri,callback_uris,
  callback_mode}`. Starts
  CLIProxyAPI's PKCE flow and is globally rate-limited to one start per 3 seconds.
- `GET /api/codex/oauth/status?state=...` → `{status:"wait"|"ok"|"error",error?}`.
- `POST /api/codex/oauth/callback` `{state,redirect_url}` → accepts only the
  Codex loopback callback shapes (`localhost:1455/auth/callback` or the Web UI
  forwarder's `127.0.0.1:8317/codex/callback`) with a matching state before
  completing a remote-browser flow.
- `POST /api/codex/oauth/cancel` `{state}` → cancels an abandoned flow.
- `POST /api/codex/accounts/status` `{name,auth_index?,disabled}` and
  `POST /api/codex/accounts/weight` `{name,weight}` update account routing;
  `POST /api/codex/accounts/delete` `{name}` removes the persisted sidecar auth.

OpenAI's registered Codex redirect URI is loopback-only and cannot be changed
to `TLS_DOMAIN`. The UI supports a validated manual callback-URL handoff for
remote browsers and for the sidecar's final private-port redirect.

### Google Gemini account management

The same routes under **`/api/gemini/*`** manage Google accounts signed in
through Antigravity's OAuth, served by the same sidecar
(`codexgateway.GeminiChannel`):

- `GET /api/gemini/accounts` lists only `antigravity` auth files. Each
  account's `quota` is read from Google (`fetchAvailableModels`, through the
  sidecar's `api-call`, cached 1 min): one shared bucket carried as
  `five_hour_pct`/`five_hour_resets_at` with `five_hour_window: true`, and
  `plan_type` from `loadCodeAssist` (`"free"` for the free tier).
- `POST /api/gemini/oauth/start` returns `callback_uri:
  "http://localhost:51121/oauth-callback"` and accepts that URL or
  `http://127.0.0.1:8317/antigravity/callback?...` in `/oauth/callback`; a
  Codex callback is rejected here, and vice versa.
- `POST /api/gemini/accounts/{status,weight,delete}` answer `404` for an
  account name that is not a Gemini account — the sidecar itself would accept
  any file name, so without this check one channel's panel could delete
  another's account.

`/api/usage/current` adds one row per Gemini account with `provider:"gemini"`,
`credential_id:"gemini:<file>"`, the bucket in `five_hour` and
`seven_day.absent: true`; the Subscriptions card draws a single "Gemini quota"
meter.

### Proxy user management (wraps `internal/usertoken`)
- `GET /api/users` → list incl. `email` (`""` for admin-created tokens), status, created_at, last_used_at.
- `POST /api/users` `{name}` → `{id,name,token}`.
- `GET /api/users/{id}/token` → `{id,name,token}`, `Cache-Control: no-store`.
  Backs the Users page *Connect* panel, which builds copy-paste client settings
  (OpenAI base URL `/openai/v1`, Anthropic base URL, env/curl/Pi/Claude Code
  snippets) and lists the user's models by calling `GET /openai/v1/models` with
  that token. `404` for an unknown user.
- `POST /api/users/{id}/disable` | `/enable`
- `POST /api/users/{id}/rotate` → `{token}`
- `DELETE /api/users/{id}`

### Plugins served to claudio (wraps `internal/plugins`)
- `GET /api/plugins` → `{plugins:[{name,version,bundle_url,bundle_sha256,installed_id,enabled,updated_at,env_keys:[…]}]}`.
- `PUT /api/plugins/{name}` `{version,bundle_url,bundle_sha256,installed_id}` → create or replace the
  bundle reference; env and `enabled` untouched. Returns the plugin view.
- `POST /api/plugins/{name}/enable` | `/disable`; `DELETE /api/plugins/{name}` (env cascades).
- `PUT /api/plugins/{name}/env` `{"KEY":"value",…}` → upsert the listed keys only.
- `DELETE /api/plugins/{name}/env/{KEY}`.
- Validation errors are `400 {"error":…}` (limits in `internal/plugins`: name `[a-z0-9-]{1,40}`,
  version 1–64 printable ASCII, https URL, 64 lowercase hex, `installed_id` empty or
  `name@marketplace`, keys `[A-Z_][A-Z0-9_]{0,63}`, values ≤ 4 KiB without C0 controls other than
  `\n`/`\t`, ≤ 64 keys, ≤ 32 plugins); unknown plugin or key `404`. **No route ever returns a
  value**: the Plugins page shows keys with a *replace* action, values go in password fields.

### Routing activity
- `GET /api/routing/events?limit=50&before=123` →
  `{items:[{id,ts,policy,mode,kind,reason,conversation,source_id,target_id,evidence}],next_before,retention_days:7}`.
  UI cookie authentication is required; no user-token or public session lookup.
  `limit` is 1–200; `before` is an optional positive event ID (exclusive).
  `ts` uses Unix seconds. `conversation` is a hashed reference, not the client ID.
  Results are newest-ID first; `next_before:null` ends pagination (an exact full
  final page may be followed by an empty page). Responses are `no-store`.
- `policy=rebalance,mode=live`: `pending`, `switched`, `deferred`, `cancelled`.
  Only `switched` confirms a pin change; it commits in the same transaction as
  the binding. A switched event's `reason=compaction-header` or
  `compaction-inferred` identifies an elective move at a confirmed compacted
  request; `usage-advantage` is the ordinary handoff path. No summary text or
  client transcript path is recorded by compaction detection. Pending records
  mean a plan was prepared, not client acknowledgement.
  Other events use a bounded best-effort queue; shutdown/overflow/write failure can
  leave gaps. `coverage_gap` reports observed queue overflow.
- `policy=expiry,mode=shadow,kind=shadow_decision`: per-account unused-weekly-quota
  forecasts, **never actual moves or per-conversation allocation recommendations**.
  Evidence carries numeric observations and readiness blockers; missing quota is
  unknown, not 0%. No prompts, credential secrets, endpoints or raw error messages are recorded.
- Retention targets seven days or 50,000 newest events, purged in batches of 1,000.
  History survives account deletion. The dashboard shows the latest history
  independently of the traffic-chart period, with Refresh and bounded Load older.

### Conversations
- `GET /api/conversations?limit=100` → recent bindings (reuse admin listConvs query).

Errors: non-2xx with `{"error":"message"}`. All handlers take context from request;
queries must use the indexes on `request_log(ts)` / `usage_history(credential_id,captured_at)`.

## Frontend layout (SPA, hash-routing: #/dashboard #/usage #/credentials #/users)

- **Login screen**: single password field, or a *Sign in with Vocdoni* link in SSO mode
  (`?mock=1&sso=1` previews it offline).
- **Dashboard**: header stat tiles and six aligned, equally sized chart panels:
  token totals, request totals, requests by user/credential, tokens by user/credential,
  latency, and new-session credential picks. A shared period selector
  (1h/6h/24h/7d/30d/custom) drives all charts. The grid stacks on small screens.
  A full-width Routing activity panel below them has independent cursor paging,
  live-vs-shadow badges, reason/evidence details, and a local Refresh control.
- **Subscriptions**: provider-grouped account cards, local provider badges, provider
  filters, and an availability overview. Actual quota windows retain their reset
  countdowns; providers without a quota API show observed tokens without invented
  percentage bars. History/selection charts have a separate period selector;
  account cards always show the latest snapshot.
> **Add credential is one modal for every kind** (`addCredentialModal`). A type
> selector switches between Anthropic subscription (paste `credentials.json`),
> OpenAI Codex subscription (OAuth plus callback handoff), a provider API key
> (GLM/MiMo), a Custom Anthropic API Host, and a Custom OpenAI API Host; the fields follow the
> selection. The endpoint is an `<input list>` backed by a
> `<datalist>` of the provider's presets — one editable control that both
> suggests and accepts anything, rather than a `<select>` plus a separate
> "custom URL" field. Presets come from `GET /api/credentials/endpoints`, so
> the UI keeps no copy of the registry. Every field carries help text, optional
> settings (label/plan/weight) are folded into an `Advanced` disclosure, and
> "Test connection" runs `POST /api/credentials/probe` for any key-based kind —
> the only way to tell a bad key from a right key aimed at the wrong cluster.

- **Credentials**: responsive provider-grouped cards without a horizontal table
  scroller. Anthropic subscriptions are added — and reconnected via *Update
  tokens* — by either method, chosen in the modal: **Sign in with Claude** (the
  default; open the sign-in window, approve, paste the code Anthropic shows) or
  **Paste credentials.json** (the original import). One keyboard-accessible Actions menu holds editing and provider-specific
  enable/disable/refresh/delete operations. Native credentials support label/weight
  editing and key-based credentials retain verified endpoint editing. Codex/Gemini
  account identities and endpoints remain provider-managed; their weights are editable.
  The add modal contains the complete form or OAuth callback flow selected by type.
- **Users**: a descending token-consumption chart-table above the management table.
  Periods include 24h (1 day), 7d and rolling 30d (1 month), plus shorter/custom
  windows. Metrics are total, input, output, and cache read; total includes input,
  output, cache creation and cache read. Ranking uses `/api/stats/users`, not users'
  differently configured quota windows. Disabled users remain visible. The existing
  create/reveal, rotate/disable/delete, privacy switches and output-token limits remain.

## Env / compose

- `.env.example` + compose: `UI_PASSWORD=` → container env `CLAUDE_PROXY_UI_PASSWORD`.
- `CLIPROXY_API_KEY` and `CLIPROXY_MANAGEMENT_KEY` are generated by `make env`.
  Compose renders the data key into a tmpfs config, passes the management key by
  environment, mounts `data/cliproxy-auth`, and exposes only callback port 1455
  on `127.0.0.1`. CLIProxyAPI runs non-root with all capabilities dropped and a
  read-only root filesystem.
- Served on the same port 8787 at `/` ⇒ existing traefik labels/TLS cover it automatically.
- Makefile: `make ui-url` prints the UI address (uses BASE), README + CLAUDE.md sections.

## Chart interactions

- Legend/series click on any multi-series chart **solos** that series (click again to
  restore all); a second series click while soloed switches the solo target.
- The period selector offers the presets plus **Custom** (from/to datetime-local
  inputs), driving all charts via `from`/`to` params.

## v2 additions (2026-07-24)

- **`GET /api/overview`** now takes the standard window params (`period` | `from`+`to`);
  fields lose the `_24h` suffix: `{requests, tokens:{input,output,cache_read,cache_creation},
  active_conversations, credentials:{total,active,limited,errored}, users_total,
  avg_latency_ms, error_rate}`. Tiles reflect the selected window.
- **`GET /api/stats/totals?period|from,to&buckets`** → aggregate (no grouping) series:
  `{buckets:[ts...], requests:[...], errors:[...],
    tokens:{input:[...],output:[...],cache_read:[...],cache_creation:[...]}}`.
- **`GET /api/usage/current`**: each entry gains
  `"selection": {room_5h, room_7d, urgency, score, share_pct, saturated}` — score
  mirrors the pool exactly (`pool.EffectiveScore` = `weight × room_7d^1.5
  × (1 + urgency)`, where `urgency = max(0, room_7d / remaining_fraction_7d − 1)`
  favours weekly windows about to reset with allowance unspent; `room_5h` is shown, not weighed (the 5-hour window only excludes a credential at 100%); the same
  function drives `weightedRandPick` and scores sidecar accounts that publish a 7-day window, while one that publishes none (Gemini, whose single bucket is mapped onto `five_hour`) is scored `weight × room_5h` by `codexgateway.AccountScore`),
  `share_pct` = score/Σscore×100 across active credentials of the same provider,
  `saturated` = latest snapshot ≥100% on either window (excluded from new bindings).
- **`GET /api/stats/selection?period|from,to&buckets`** → how often each credential is
  picked for NEW conversations (from `conversations.created_at`):
  `{buckets:[ts...], series:[{credential_id,label,picks:[...]}],
    totals:[{credential_id,label,picks,share_pct}]}`.
- **`GET /api/usage/history`** response is now an aligned grid (fixes the broken
  multi-credential chart): `{buckets:[ts...], series:[{credential_id,label,
  five_hour_pct:[...], seven_day_pct:[...], seven_day_scoped_pct:[...],
  seven_day_scoped_label?}]}` — one value
  per bucket per series, `null` where a credential has no snapshot in that bucket
  or its snapshot had no reading for that window (`unreported`, see above);
  buckets downsampled to ≤200.
- **Prompt logging**: new table `prompt_log(id, user_token_id→SET NULL, conv_id, ts,
  model, prompt)` — the proxy stores the LAST `role:"user"` text (string or first text
  block, trimmed to 4096 chars) from `POST /v1/messages` request bodies. Never responses.
  Retention: env `CLAUDE_PROXY_PROMPT_RETENTION_DAYS` (`.env` `PROMPT_RETENTION_DAYS`,
  default 7; `0` disables capture entirely); hourly janitor deletes older rows.
  `GET /api/users/{id}/prompts?limit=50` → `[{ts,conv_id,model,prompt}]` (newest first).
- **Pool rebinding**: `Bind()` re-picks when the sticky credential's latest snapshot is
  ≥100% on either window — existing conversations migrate off saturated credentials.
- **Frontend**: overview tiles follow the global window; Subscriptions page scopes its
  period picker to the History + Selection charts only (cards always show latest);
  cards show the selection score/share and a "saturated" badge; new stacked Totals
  chart (tokens by type + requests) on the dashboard; credentials table reads
  `last_request_at` (fixes perpetual "never"); Users page gains a per-user "Prompts"
  button + modal (newest prompts, ts + model).

## v3 additions — full conversation capture (2026-07-24)

Gated by the existing `CLAUDE_PROXY_PROMPT_RETENTION_DAYS` (`0` => no capture of
any kind, per-user flag ignored) and pruned by the same hourly janitor.

### Per-user capture mode

`user_tokens` gains `full_capture INTEGER NOT NULL DEFAULT 0` (additive ALTER,
existing swallow-duplicate mechanism). Default **0** = today's behavior: one
`prompt_log` row per request holding the last user message.

When **1**, the proxy additionally records the whole conversation, both roles:

- **Request side** - `POST /v1/messages` carries the full `messages` array (the
  API is stateless, so every prior turn is re-sent). Store messages not yet
  stored for this `conv_id`: keep a per-conversation `seq` and insert from
  `stored_count` onward. Idempotent by construction.
- **Response side** - extend `internal/proxy/usagecapture.go` to accumulate
  assistant output text (SSE `content_block_delta` of type `text_delta`, and the
  `content[]` text blocks of non-streaming JSON) **only when full capture is on
  for that request**; append it as the next `assistant` message once the stream
  completes. Thinking blocks and tool payloads are NOT stored. Parse failures
  stay silent and must never affect the client stream.
- Per-message cap 32768 runes (truncate, append a truncation marker).
- Document the limitation: server-side context compaction/editing can rewrite
  history, so `seq` alignment may drift on very long conversations.

New table:

    conversation_message(
      id INTEGER PK AUTOINCREMENT,
      conv_id TEXT NOT NULL,
      user_token_id TEXT REFERENCES user_tokens(id) ON DELETE SET NULL,
      seq INTEGER NOT NULL,          -- 0-based position within the conversation
      role TEXT NOT NULL,            -- "user" | "assistant"
      content TEXT NOT NULL DEFAULT '',
      model TEXT NOT NULL DEFAULT '',
      ts INTEGER NOT NULL,
      UNIQUE(conv_id, seq)
    )
    INDEX (conv_id, seq), INDEX (user_token_id, ts), INDEX (ts)

`usertoken.UserToken` and `usertoken.Identity` gain `FullCapture bool`
(populated by the existing `LookupByToken` in AuthMiddleware - no extra query).

### API

- `GET /api/users` - each entry gains `"full_capture": bool`.
- `POST /api/users/{id}/capture` `{"full": bool}` -> `{"ok":true,"full_capture":bool}`.
- `GET /api/users/{id}/prompts?limit&offset` - **paginated over ALL rows** for
  that user (not just the newest 50): `{items:[{ts,conv_id,model,prompt}],
  total, limit, offset, has_more}`. Newest first. `limit` default 50, max 500.
- `GET /api/users/{id}/conversations?limit&offset` ->
  `{items:[{conv_id, first_ts, last_ts, messages, prompts, model, source}],
  total, limit, offset, has_more}` - newest `last_ts` first. `messages` counts
  `conversation_message` rows, `prompts` counts `prompt_log` rows; `source` is
  `"full"` when full messages exist for that conversation, else `"prompts"`.
- `GET /api/conversations/{convID}/messages?limit&offset` ->
  `{items:[{seq,role,content,model,ts}], total, limit, offset, has_more,
  source, conv_id, user:{id,name}}` - ascending `seq`. When no
  `conversation_message` rows exist, fall back to that conversation's
  `prompt_log` rows rendered as `role:"user"` items with `source:"prompts"`, so
  the viewer works in both modes.
- `GET /api/conversations/{convID}/export.md` -> `text/markdown; charset=utf-8`
  with `Content-Disposition: attachment; filename="conversation-<short>.md"`.
  Same full-vs-prompts fallback.

Export format - readable in any markdown viewer. Do **not** fence message bodies
(they already contain code fences); separate turns with `---` and a heading
carrying index, role, and timestamp:

    # Conversation 4f2a9c1b
    
    | | |
    |---|---|
    | **User** | alice |
    | **Model** | claude-fable-5 |
    | **Messages** | 24 |
    | **Started** | 2026-07-24 10:12:03 UTC |
    | **Last activity** | 2026-07-24 10:41:55 UTC |
    | **Exported** | 2026-07-24 11:02:10 UTC |
    | **Source** | full conversation |
    
    ---
    
    ### 1 - User - 2026-07-24 10:12:03 UTC
    
    <content verbatim>
    
    ---
    
    ### 2 - Assistant - 2026-07-24 10:12:20 UTC
    
    <content verbatim>

`Source` renders as `full conversation` or `user prompts only`; in the
prompts-only case add a note under the table stating assistant replies were not
captured for this conversation.

### Frontend (Users page)

- Row gains a **Full capture** toggle -> `POST .../capture`, with a short helper
  making the privacy tradeoff explicit ("stores both sides of every
  conversation, including pasted file contents").
- The existing **Prompts** button opens a modal with two tabs: **Prompts** (all
  rows, paginated - prev/next with a range indicator) and **Conversations**
  (paginated list; click a row -> paginated message viewer, role-labelled,
  whitespace-preserving; a **Download .md** button hitting the export endpoint
  via a normal anchor so the browser saves the file).
- Message content is rendered with `textContent` (never `innerHTML`).

## v4 additions — per-user usage limits (2026-07-26)

Blocks a user once their recent usage exceeds a configured cap. Default is
**no limit** (existing users unaffected).

### Metric: output tokens only

    usage = SUM(output_tokens) over the rolling window

Input, cache-creation and cache-read tokens are deliberately NOT counted. An
earlier revision of this contract specified weighted "billable units"
(`output*5 + input*1 + cache_creation*1.25 + cache_read*0.1`); real traffic
showed cache reads dominating by roughly two orders of magnitude (~380M cache
reads against ~948K output tokens in 24h), which made the cap tens of times
larger than any number on the dashboard and impossible to set sensibly. Output
tokens are already displayed everywhere, so a cap can be reasoned about.
Computed from the `request_log` columns populated by usagecapture.go.

### Rolling window (not calendar)

Usage = SUM(output_tokens) over `request_log` where `user_token_id = ?` AND
`ts >= now - window`. Rolling, so there is no calendar-boundary burst hole, no
counter state to drift, and `request_log` is never pruned so lookback is safe.
The `(user_token_id, ts)` index already exists.

**Unblock time** is exact and must be computed, not estimated: read the window's
rows ascending by ts, accumulate their output tokens, and find the first row
where `total - accumulated < limit`. That row's `ts + window` (+1s) is when the
user drops back under. This value goes in the error message and `Retry-After`.

### Schema

`user_tokens` gains (additive ALTER + CREATE TABLE, `0` = unlimited):

    limit_output_tokens  INTEGER NOT NULL DEFAULT 0
    limit_window_seconds INTEGER NOT NULL DEFAULT 0

A limit is active only when BOTH are > 0. `usertoken.UserToken` and
`usertoken.Identity` gain `LimitOutputTokens int64` and `LimitWindowSeconds
int64`, populated by the existing LookupByToken/List/Get (no extra query).

No deployed database ever carried the earlier `limit_units` column, so it was
renamed rather than migrated. A database that happens to have `limit_units`
simply keeps it as an unused column.

### Enforcement

In `internal/proxy` ServeHTTP, after identity is known and **before**
`pool.Bind`, for `POST /v1/messages` ONLY (`count_tokens` is free; admin-token
identity is exempt). When the identity carries no active limit, skip entirely —
unlimited users must incur zero extra queries.

Over the cap => respond **429** with:
- header `Retry-After: <seconds until unblock>` (minimum 1)
- header `X-Router-Reason: user-quota` (distinguishes this from an upstream 429;
  it must NOT touch credential status or counters)
- Anthropic-shaped body:

    {"type":"error","error":{"type":"rate_limit_error","message":
     "proxy: usage limit reached - 1,000,000 output tokens per 24h (used 1,043,882). Resets at 2026-07-25 14:32 UTC (in 3h 12m)."}}

Log the blocked attempt to `request_log` with status 429, empty `credential_id`
and empty `conv_id`, `bytes_received` 0, and zero token columns — so it appears
in per-user stats as an error, contributes nothing to usage, and never
attributes to a credential.

Known limitation to document: token counts are only known after a response
completes, so a single large response can overshoot the cap; enforcement blocks
the NEXT request. Do not mutate the client's `max_tokens` to compensate.

### API

- `GET /api/users` — each entry gains `limit_output_tokens`,
  `limit_window_seconds`, `usage_output_tokens` (current rolling window, 0 when
  unlimited), `usage_pct` (0-100+, 0 when unlimited), `blocked` (bool),
  `blocked_until` (RFC3339 or null). Do NOT emit a fake reset time when the user
  is under the cap — rolling windows have no reset instant; `blocked_until` is
  non-null only while blocked.
- `POST /api/users/{id}/limit` `{"output_tokens": int, "window_seconds": int}`
  -> `{"ok":true,"limit_output_tokens":int,"limit_window_seconds":int}`. Both 0
  clears the limit. Reject negatives with 400; reject one-zero-one-nonzero with
  400 and a message explaining both are required.
- `GET /api/users/{id}/usage?window_seconds=N` ->
  `{"id":string,"window_seconds":int,"output_tokens":int}`. The same rolling sum
  for an arbitrary window, whether or not a limit is configured. 400 when
  `window_seconds` is missing, non-numeric or <= 0; 404 for an unknown user.
  This exists so the limit editor can show real usage before a cap is chosen.

### CLI

`claude-proxy users limit <id> --tokens 1M --window 24h` (accept K/M/G suffixes
and the existing period vocabulary) and `--none` to clear. `users list` shows
`LIMIT (OUT TOK)` and `USED (OUT TOK)` columns.

### Frontend (Users page)

- **Usage limit** column: a meter reusing the Subscriptions utilization-meter
  styling — `740K / 1M out tok · 74%` — warning tint >=80%, critical >=100%,
  plus `blocked until HH:MM` while blocked. Unlimited users show a muted
  "no limit".
- **Cache read** column next to Tokens in/out, sourced from the existing
  `GET /api/stats/users` `cache_read` field, with a tooltip stating it is not
  counted towards the limit. Cache reads being invisible is what made the
  original units metric so confusing; they must be on screen.
- Row action opens an **Edit limit** modal: an output-token field accepting
  `1M`/`500K` shorthand, window presets (1h/6h/24h/7d), a "No limit" clear
  action, and the caption "Counts output tokens only — input and cache tokens
  are ignored."
- The modal MUST show the user's current usage for the selected window before
  saving — "alice used 948K output tokens in the last 24h" — refetched from
  `GET /api/users/{id}/usage` whenever the window preset changes, with
  out-of-order responses discarded. Without this the operator has no basis for
  a number and the feature is unusable.
- Labels everywhere say "output tokens", never "units".
- Mock coverage for: unlimited user, healthy user, >=80% user, blocked user,
  plus the arbitrary-window usage route (scaled sub-linearly with the window so
  switching presets visibly changes the number).

## v5 additions — blocking prompt-suggestion traffic

### Schema

`user_tokens` gains `block_suggestions INTEGER NOT NULL DEFAULT 0` (additive
ALTER, same swallow-duplicate mechanism as `full_capture`). Existing rows read
as 0, i.e. unchanged behaviour.

### Model

`usertoken.UserToken` and `usertoken.Identity` gain `BlockSuggestions bool`;
`usertoken.SetBlockSuggestions(ctx, db, id, block)` writes it. `auth.go` copies
it into the request identity, so enforcement needs no extra lookup.

### API

- `GET /api/users` — each entry gains `"block_suggestions": bool`.
- `POST /api/users/{id}/suggestions` `{"block": bool}` ->
  `{"ok":true,"block_suggestions":bool}`. 404 for an unknown user, mirroring
  `/capture`.

### Frontend

- Users table gains a **Block suggestions** column between *Full capture* and
  *Usage limit*, using the same switch component. `captureToggle` and
  `suggestionsToggle` are now thin wrappers over a shared `switchToggle`
  helper — optimistic flip, painted from the server's returned value, reverted
  on failure.
- Column header carries the explanation: these are the per-turn requests that
  ask what you might type next, they carry the whole conversation, and blocking
  them costs only the typing suggestions themselves.
- Mock backend: `block_suggestions` on all four fixture users (bob and
  ci-runner on, so both states render) plus a stateful
  `POST /users/{id}/suggestions` route.

### Proxy behaviour

`internal/proxy/suggestions.go` short-circuits in `ServeHTTP` before
`enforceUserLimit` and `pool.Bind`. Detection requires the `[SUGGESTION MODE:`
marker to open the LAST message and that message to be from the user. The
response is an empty completion matching the request's `stream` flag (SSE or
JSON), reporting zero tokens. The attempt is logged to `request_log` with an
empty `credential_id`/`conv_id` and zero tokens, and carries
`X-Router-Reason: suggestion-blocked`.

## v6 additions — subagents on their own subscriptions (2026-11-14)

### Schema

`user_tokens` gains `spread_subagents INTEGER NOT NULL DEFAULT 1` (in
`CREATE TABLE` and the additive ALTER list). The default is what turns it on
for every existing user.

### Model

`usertoken.UserToken` and `usertoken.Identity` gain `SpreadSubagents bool`;
`usertoken.SetSpreadSubagents(ctx, db, id, on)` writes it (`ErrNotFound` for an
unknown id). `usertoken.SpreadSubagentsFor(id)` is its only reader on the
request path: true for no identity (no auth configured) and the admin token,
else the user's flag. `auth.go` copies the flag into the request identity.

### API

- `GET /api/users` — each entry gains `"spread_subagents": bool`.
- `POST /api/users/{id}/subagents` `{"spread": bool}` ->
  `{"ok":true,"spread_subagents":bool}`. 404 for an unknown user, mirroring
  `/suggestions`.

### Frontend

- Users table gains a **Subagents** column after *Block suggestions*, built
  with `switchToggle` (`subagentsToggle`), and `api.setUserSubagents`.
- The column header explains it: on, each subagent Claude Code launches gets
  its own binding, preferring a subscription the session is not using while
  one has room; off, subagents share the session's subscription; Anthropic
  subscriptions only.
- Mock backend: `spread_subagents` on all four fixture users (ci-runner off,
  so both states render), in the `/users` list, plus a stateful
  `POST /users/{id}/subagents` route.

### Proxy behaviour

A sticky Anthropic request (no custom host) keyed by `metadata.user_id` that
carries a valid `X-Claude-Code-Agent-Id` (1-128 of `[0-9A-Za-z_-]`), from a
caller with the switch on, is a subagent candidate. The pool keys every such request `<session key>/a_<agent id>`. A fresh
subagent's first request (portable, no assistant turn) gets a binding that
avoids the session's own credential and those of its subagents seen in the last
15 minutes while another subscription keeps headroom ≥ 0.25; any other first
request (a fork, a subagent already running) is bound to the session's
credential, so its later requests, side calls included, stay there. Such a request is logged under the
child key in `request_log`, `prompt_log` and `conversation_message`, does not
update the `/v1/claudio/session` record, and its `bind` log line adds `agent`
and `family`. A child binding on a `limited` credential (`retry_after` in the future, not
account-bound) moves to an active credential on its next request; the main
binding keeps its pin.
