// Single API surface. All requests are same-origin with the session cookie.
// The app is served at the root "/", so the API lives at "/api".

export const API_BASE = "/api";
// The OpenAI-compatible API (proxy.OpenAIBasePath), same origin as the UI.
export const OPENAI_BASE = "/openai/v1";

// Build the time-window query fragment. Accepts either a bare period string
// (e.g. "24h") or a selection object {mode,period,from,to}. A valid custom
// window ({mode:"custom",from,to} with unix seconds) overrides `period`.
export function winParams(win) {
  if (win && typeof win === "object") {
    if (win.mode === "custom" && win.from != null && win.to != null) {
      return `from=${win.from}&to=${win.to}`;
    }
    return `period=${win.period || "24h"}`;
  }
  return `period=${win || "24h"}`;
}

// Listeners notified when a request is rejected with 401 (session expired).
const unauthedListeners = new Set();
export function onUnauthorized(fn) {
  unauthedListeners.add(fn);
  return () => unauthedListeners.delete(fn);
}

class ApiError extends Error {
  constructor(message, status, body) {
    super(message);
    this.status = status;
    // The parsed response body, for callers that read more than the message
    // (a 409 refusal carries its reason there, not in `error`).
    this.body = body;
  }
}

async function request(method, path, body) {
  const opts = {
    method,
    credentials: "same-origin",
    headers: {},
  };
  if (body !== undefined) {
    opts.headers["Content-Type"] = "application/json";
    opts.body = JSON.stringify(body);
  }
  let res;
  try {
    res = await fetch(API_BASE + path, opts);
  } catch (e) {
    throw new ApiError("Network error — is the proxy reachable?", 0);
  }
  // A 401 on /login is a wrong password, not an expired session — let it fall
  // through to the generic error path so the form can show the message.
  if (res.status === 401 && path !== "/login") {
    unauthedListeners.forEach((fn) => fn());
    throw new ApiError("Session expired", 401);
  }
  let data = null;
  const text = await res.text();
  if (text) {
    try {
      data = JSON.parse(text);
    } catch {
      data = text;
    }
  }
  if (!res.ok) {
    const msg = (data && data.error) || res.statusText || "Request failed";
    throw new ApiError(msg, res.status, data);
  }
  return data;
}

export const api = {
  get: (p) => request("GET", p),
  post: (p, b) => request("POST", p, b),
  put: (p, b) => request("PUT", p, b),
  del: (p) => request("DELETE", p),

  // Auth
  login: (password) => request("POST", "/login", { password }),
  logout: () => request("POST", "/logout"),
  session: () => request("GET", "/session"),

  // Data
  overview: (win) => request("GET", `/overview?${winParams(win)}`),
  statsRequests: (win, buckets, groupBy) =>
    request("GET", `/stats/requests?${winParams(win)}&buckets=${buckets}&group_by=${groupBy}`),
  statsTokens: (win, buckets, groupBy) =>
    request("GET", `/stats/tokens?${winParams(win)}&buckets=${buckets}&group_by=${groupBy}`),
  statsTotals: (win, buckets) =>
    request("GET", `/stats/totals?${winParams(win)}&buckets=${buckets}`),
  statsLatency: (win, buckets) =>
    request("GET", `/stats/latency?${winParams(win)}&buckets=${buckets}`),
  statsUsers: (win) => request("GET", `/stats/users?${winParams(win)}`),
  statsSubscriptions: (win = "30d", quotaWindow = "seven_day") =>
    request("GET", `/stats/subscriptions?${winParams(win)}&quota_window=${enc(quotaWindow)}`),
  setCredentialTier: (id, tier) => request("POST", `/credentials/${enc(id)}/tier`, { tier }),
  statsSelection: (win, buckets) =>
    request("GET", `/stats/selection?${winParams(win)}&buckets=${buckets}`),
  usageCurrent: () => request("GET", "/usage/current"),
  usageHistory: (win, credId) =>
    request("GET", `/usage/history?${winParams(win)}` + (credId ? `&credential_id=${credId}` : "")),
  credentials: () => request("GET", "/credentials"),
  // Static API keys (GLM). OAuth subscriptions use POST /credentials instead.
  addKey: (body) => request("POST", "/credentials/keys", body),
  // Endpoint presets, served from the Go registry so the UI never keeps its
  // own copy of it.
  endpoints: () => request("GET", "/credentials/endpoints"),
  // Interrogate a candidate custom host without storing anything.
  probeHost: (body) => request("POST", "/credentials/probe", body),
  addCustom: (body) => request("POST", "/credentials/custom", body),
  // Anthropic subscription sign-in from the browser (Claude Code's manual-code
  // OAuth flow). The PKCE verifier stays on the server; the browser holds only
  // the session ID and the code Anthropic displays.
  claudeLogin: {
    start: () => request("POST", "/credentials/oauth/start"),
    exchange: (body) => request("POST", "/credentials/oauth/exchange", body),
    cancel: (session) => request("POST", "/credentials/oauth/cancel", { session }),
  },
  // Atomically update a credential's display label and selection weight.
  updateCredSettings: (id, { label = "", weight } = {}) =>
    request("POST", `/credentials/${enc(id)}/settings`, { label, weight }),
  // Replace a custom-host credential's declared model list.
  updateCredModels: (id, models) =>
    request("POST", `/credentials/${enc(id)}/models`, { models }),
  // Rate-limit reset for a saturated Anthropic subscription (experimental,
  // undocumented upstream). GET says whether a grant is offered; POST spends it.
  limitReset: (id) => request("GET", `/credentials/${enc(id)}/limit-reset`),
  claimLimitReset: (id, grantID) =>
    request("POST", `/credentials/${enc(id)}/limit-reset`, { grant_id: grantID }),
  // Sidecar channels (CLIProxyAPI): "codex" for OpenAI Codex, "gemini" for
  // Google Gemini via Antigravity. Same endpoints under /api/<channel>/.
  sidecar: (ch) => ({
    accounts: () => request("GET", `/${ch}/accounts`),
    startOAuth: () => request("POST", `/${ch}/oauth/start`),
    oauthStatus: (state) => request("GET", `/${ch}/oauth/status?state=${enc(state)}`),
    submitCallback: (state, redirectURL) =>
      request("POST", `/${ch}/oauth/callback`, { state, redirect_url: redirectURL }),
    cancelOAuth: (state) => request("POST", `/${ch}/oauth/cancel`, { state }),
    setDisabled: (name, authIndex, disabled) =>
      request("POST", `/${ch}/accounts/status`, { name, auth_index: authIndex || "", disabled: !!disabled }),
    setWeight: (name, weight) => request("POST", `/${ch}/accounts/weight`, { name, weight }),
    remove: (name) => request("POST", `/${ch}/accounts/delete`, { name }),
  }),
  users: () => request("GET", "/users"),

  // Plugins served to claudio. Env values are write-only: the API returns keys.
  plugins: () => request("GET", "/plugins"),
  setPlugin: (name, meta) => request("PUT", `/plugins/${enc(name)}`, meta),
  setPluginEnv: (name, env) => request("PUT", `/plugins/${enc(name)}/env`, env),

  // Per-user capture mode. `full` true ⇒ store both sides of every conversation.
  setUserCapture: (id, full) => request("POST", `/users/${enc(id)}/capture`, { full: !!full }),

  // Per-user prompt-suggestion handling. `block` true ⇒ the proxy answers
  // Claude Code's suggestion requests itself instead of forwarding them.
  setUserSuggestions: (id, block) =>
    request("POST", `/users/${enc(id)}/suggestions`, { block: !!block }),

  // Per-user subagent spreading. `spread` true ⇒ each Claude Code subagent gets
  // its own binding, preferring a subscription its session is not using.
  setUserSubagents: (id, spread) =>
    request("POST", `/users/${enc(id)}/subagents`, { spread: !!spread }),

  // Per-user rolling usage limit, in output tokens. Both values 0 clears the
  // limit; the backend rejects a negative value, or one set and the other zero,
  // with a 400 whose message is meant to be shown to the operator verbatim.
  setUserLimit: (id, { outputTokens = 0, windowSeconds = 0 } = {}) =>
    request("POST", `/users/${enc(id)}/limit`, {
      output_tokens: Math.trunc(Number(outputTokens) || 0),
      window_seconds: Math.trunc(Number(windowSeconds) || 0),
    }),

  // Output tokens this user produced over an arbitrary rolling window,
  // whether or not a limit is configured. Lets the limit editor show real
  // usage for the window being capped instead of asking for a blind guess.
  // A user's bearer token, for the Connect panel's copy-paste settings.
  userToken: (id) => request("GET", `/users/${enc(id)}/token`),

  // Models the user can reach on the OpenAI-compatible API, fetched from the
  // proxy surface itself with the user's own token: the list is what that
  // client will actually see, and fetching it proves the token works.
  openAIModels: async (token) => {
    const r = await fetch(`${OPENAI_BASE}/models`, { headers: { Authorization: `Bearer ${token}` } });
    if (!r.ok) throw new ApiError(`OpenAI API answered HTTP ${r.status}`, r.status);
    return (await r.json()).data || [];
  },

  userWindowUsage: (id, windowSeconds) =>
    request("GET", `/users/${enc(id)}/usage?window_seconds=${Math.trunc(Number(windowSeconds) || 0)}`),

  // Paginated envelopes: {items, total, limit, offset, has_more}.
  userPrompts: (id, { limit = 50, offset = 0 } = {}) =>
    request("GET", `/users/${enc(id)}/prompts?${page(limit, offset)}`),
  userConversations: (id, { limit = 25, offset = 0 } = {}) =>
    request("GET", `/users/${enc(id)}/conversations?${page(limit, offset)}`),
  conversationMessages: (convID, { limit = 20, offset = 0 } = {}) =>
    request("GET", `/conversations/${enc(convID)}/messages?${page(limit, offset)}`),

  conversations: (limit = 100) => request("GET", `/conversations?limit=${limit}`),

  // Routing decision log: what the elective router did (live) or only
  // considered (shadow). Cursor-paginated by descending event id — pass the
  // previous response's next_before as `before` to continue, omit it to start
  // at the newest. Envelope: {items, next_before, retention_days}.
  routingEvents: ({ limit = 50, before } = {}) => {
    const lim = Number(limit);
    // Number(null) is 0, which would page past every row — only real values
    // (number or numeric string) may become a cursor.
    const cur = before != null && before !== "" ? Number(before) : NaN;
    return request(
      "GET",
      `/routing/events?limit=${Number.isFinite(lim) ? Math.min(Math.max(Math.trunc(lim), 1), 200) : 50}` +
        (Number.isFinite(cur) ? `&before=${Math.trunc(cur)}` : ""),
    );
  },
};

// Markdown export is a normal navigation, not an XHR: same-origin cookie auth
// applies and the browser handles the download + filename from
// Content-Disposition. Never fetch+blob this.
export function conversationExportUrl(convID) {
  return `${API_BASE}/conversations/${enc(convID)}/export.md`;
}

function enc(v) {
  return encodeURIComponent(String(v == null ? "" : v));
}

function page(limit, offset) {
  return `limit=${Math.max(1, limit | 0)}&offset=${Math.max(0, offset | 0)}`;
}

export { ApiError };
