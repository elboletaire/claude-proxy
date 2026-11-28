import { api } from "../api.js";
import {
  el, clear, spinner, errorState, emptyState, statusBadge, toast, modal, confirmDialog, button,
  actionMenu,
} from "../ui.js";
import { providerInfo, providerMark } from "../providers.js";
import { sectionHead } from "../components.js";
import { compactNum, relTime, localTime } from "../format.js";

// parseTokenCount accepts "262000", "262k", "262K", "1m", "1M", "1_000_000".
// Returns 0 on empty/invalid so callers can treat it as "unknown".
function parseTokenCount(raw) {
  if (raw == null) return 0;
  const s = String(raw).trim().toLowerCase().replace(/_/g, "");
  if (!s) return 0;
  const m = s.match(/^(\d+(?:\.\d+)?)\s*([km])?$/);
  if (!m) return 0;
  const n = parseFloat(m[1]);
  if (!isFinite(n) || n < 0) return 0;
  const mult = m[2] === "m" ? 1_000_000 : m[2] === "k" ? 1_000 : 1;
  return Math.round(n * mult);
}

// parseModelSpec parses one token of the Models field. Accepts:
//   qwen38-27b                  -> { id }
//   qwen38-27b[262k]            -> { id, context_window: 262000 }
//   qwen38-27b[262k/8k]         -> { id, context_window, max_output: 8000 }
//   qwen38-27b [ 1M / 128000 ]  -> whitespace tolerated
// Returns null when the token has no id.
function parseModelSpec(token) {
  const t = String(token || "").trim();
  if (!t) return null;
  const m = t.match(/^([^\[\s]+)\s*(?:\[\s*([^\]]*)\s*\])?\s*$/);
  if (!m) return null;
  const id = m[1];
  const out = { id, display_name: id };
  if (m[2]) {
    const [ctx, mx] = m[2].split("/").map((s) => s.trim());
    const ctxN = parseTokenCount(ctx);
    if (ctxN > 0) out.context_window = ctxN;
    const mxN = parseTokenCount(mx);
    if (mxN > 0) out.max_output = mxN;
  }
  return out;
}

// formatModelSpec renders a creds.Model back into the wizard's compact syntax
// so probed results are round-trippable through the Models input.
function formatModelSpec(m) {
  const id = m.id || "";
  const ctx = Number(m.context_window || 0);
  const mx = Number(m.max_output || 0);
  if (ctx <= 0 && mx <= 0) return id;
  const humanize = (n) => (n % 1_000_000 === 0 ? (n / 1_000_000) + "M"
                        : n % 1_000 === 0 ? (n / 1_000) + "k" : String(n));
  const parts = [];
  if (ctx > 0) parts.push(humanize(ctx));
  if (mx > 0) parts.push(humanize(mx));
  return `${id}[${parts.join("/")}]`;
}

export async function render(root) {
  clear(root);
  const head = sectionHead("Credentials", "Managed subscriptions and API keys in the rotation pool.", [
    button("Add credential", { kind: "primary", onClick: () => addCredentialModal(root) }),
  ]);
  const body = el("div", { class: "cred-list" }, spinner("Loading credentials…"));
  root.append(head, body);

  try {
    const [rows, , ...sidecars] = await Promise.all([
      api.credentials(), loadEndpoints(),
      ...SIDECAR_CHANNELS.map((ch) => api.sidecar(ch).accounts().catch((error) => ({ configured: true, error }))),
    ]);
    if (!root.isConnected) return;
    clear(body);
    const credentials = [
      ...(rows || []),
      ...SIDECAR_CHANNELS.flatMap((ch, i) => sidecarCredentialRows(sidecars[i], ch)),
    ];
    if (!credentials.length) {
      body.append(emptyState(
        "No credentials yet",
        'Click "Add credential" to connect a subscription, provider API key, or custom API host.',
      ));
    } else {
      body.append(buildCardList(credentials, root));
    }
    SIDECAR_CHANNELS.forEach((ch, i) => {
      if (!sidecars[i]?.error) return;
      body.append(el("p", {
        class: "table-card__note table-card__note--error",
        text: `${SIDECAR[ch].name} accounts could not be loaded: ${sidecars[i].error.message}`,
      }));
    });
  } catch (e) {
    if (!root.isConnected) return;
    clear(body).append(errorState(e.message, () => render(root)));
  }
}

// ---------------------------------------------------------------------------
// Sidecar channels — OpenAI Codex and Google Gemini via CLIProxyAPI
// ---------------------------------------------------------------------------

const SIDECAR = {
  codex: {
    name: "OpenAI Codex", vendor: "OpenAI",
    connect: "Connect with OpenAI",
    intro: "Connect the owner's ChatGPT/Codex subscription. OAuth tokens remain in the private sidecar and refresh automatically.",
    registered: "localhost:1455",
    forwarded: "127.0.0.1:8317/codex/callback",
  },
  gemini: {
    name: "Google Gemini", vendor: "Google",
    connect: "Connect with Google",
    intro: "Connect a Google account's Gemini subscription (free, AI Pro or Ultra tier) through Antigravity's sign-in. OAuth tokens remain in the private sidecar and refresh automatically. On the free tier Google may use prompts and code to improve its models.",
    registered: "localhost:51121",
    forwarded: "127.0.0.1:8317/antigravity/callback",
  },
};
const SIDECAR_CHANNELS = Object.keys(SIDECAR);

function sidecarCredentialRows(data, ch) {
  if (!data?.configured || data.error) return [];
  return (data.accounts || []).map((account) => ({
    id: `${ch}:${account.name}`,
    label: account.email || account.label || account.account || account.name,
    provider: ch,
    subscription_type: account.quota?.plan_type || account.account_type || "subscription",
    status: account.disabled ? "disabled" : (account.blocked ? "errored" : "active"),
    weight: account.base_weight ?? 1,
    effective_weight: account.effective_weight ?? null,
    request_count: (account.success || 0) + (account.failed || 0),
    sidecar_account: account,
    sidecar_channel: ch,
  }));
}

// ---------------------------------------------------------------------------
// Provider metadata
// ---------------------------------------------------------------------------

let ENDPOINTS = {};
async function loadEndpoints() {
  try {
    ENDPOINTS = (await api.endpoints()) || {};
  } catch {
    ENDPOINTS = {};
  }
}

const PROVIDER_LABELS = {
  anthropic: "Anthropic", glm: "GLM", mimo: "MiMo", privatemode: "Privatemode", custom: "Custom Anthropic",
  custom_openai: "Custom OpenAI", codex: "OpenAI Codex", gemini: "Google Gemini",
};
function providerLabel(id) {
  return PROVIDER_LABELS[id] || id || "Anthropic";
}

// ---------------------------------------------------------------------------
// Card list — grouped by provider
// ---------------------------------------------------------------------------

function buildCardList(credentials, root) {
  // Group all credentials by provider ID.
  const groups = new Map();
  for (const c of credentials) {
    const p = c.provider || "anthropic";
    if (!groups.has(p)) groups.set(p, []);
    groups.get(p).push(c);
  }

  // Sort by providerInfo().order (always available from ../providers.js).
  const sorted = [...groups.keys()].sort((a, b) =>
    (providerInfo(a).order ?? 99) - (providerInfo(b).order ?? 99),
  );

  const container = el("div", { class: "cred-page" });
  for (const p of sorted) {
    container.append(providerSection(p, groups.get(p), root));
  }
  return container;
}

function providerSection(provId, creds, root) {
  const info = providerInfo(provId);
  const name = info.name || providerLabel(provId);
  const mark = providerMark(provId, "sm");

  const head = el("div", { class: "cred-group__head" }, [
    mark,
    el("h2", { class: "cred-group__name", text: name }),
    el("span", { class: "cred-group__count", text: `(${creds.length})` }),
  ]);

  const cards = el("div", { class: "cred-cards" });
  for (const c of creds) {
    cards.append(c.sidecar_account ? sidecarCredCard(c, root) : credCard(c, root));
  }

  return el("div", { class: "cred-group" }, [head, cards]);
}

// ---------------------------------------------------------------------------
// Individual credential cards
// ---------------------------------------------------------------------------

// endpointLabel keeps the meta column compact.
function endpointLabel(c) {
  if (!c.endpoint) return "—";
  if (c.endpoint_name) return c.endpoint_name;
  try { return new URL(c.endpoint).host; } catch { return c.endpoint; }
}

function stat(val, label, warn = false) {
  return el("div", { class: "cred-stat" + (warn ? " cred-stat--warn" : "") }, [
    el("span", { class: "cred-stat__val", text: val }),
    el("span", { class: "cred-stat__label", text: label }),
  ]);
}

// A suspended credential is off like a disabled one, but the proxy turned it
// off, so the badge says why and when.
function statusCell(c) {
  const badge = statusBadge(c.status);
  if ((c.status || "").toLowerCase() !== "suspended") return badge;
  const reason = c.status_reason || "";
  badge.title = reason;
  const since = c.status_since ? `suspended ${relTime(tsOf(c.status_since))}` : "";
  return el("div", { class: "cred-card__status" }, [
    badge,
    el("div", { class: "cred-card__reason", text: [reason, since].filter(Boolean).join(" · ") }),
  ]);
}

function credCard(c, root) {
  const id = c.id || c.credential_id;
  const disabled = (c.status || "").toLowerCase() === "disabled";
  const suspended = (c.status || "").toLowerCase() === "suspended";
  const off = disabled || suspended;
  // OAuth subscriptions have a usage API; static API keys do not.
  const isKey = c.has_usage_api === false;

  const items = [
    {
      label: "Edit label & weight",
      onClick: () => editSettingsModal(c, root),
    },
    ...(c.endpoint_editable ? [{
      label: "Change endpoint",
      onClick: () => endpointModal(c, root),
    }] : []),
    ...(c.provider === "custom" || c.provider === "custom_openai" ? [{
      label: "Edit models",
      onClick: () => editModelsModal(c, root),
    }] : []),
    ...(!isKey ? [
      {
        label: "Refresh token",
        onClick: () => act(
          () => api.post(`/credentials/${id}/refresh`),
          (out) => (out && out.refreshed === false ? "Token still valid, nothing to refresh" : "Token refreshed"),
          root,
        ),
      },
      {
        label: "Update tokens",
        onClick: () => updateModal(id, root),
      },
    ] : []),
    {
      label: suspended ? "Re-enable" : (disabled ? "Enable" : "Disable"),
      onClick: () => act(
        () => api.post(`/credentials/${id}/${off ? "enable" : "disable"}`),
        off ? "Enabled" : "Disabled",
        root,
      ),
    },
    {
      label: "Delete",
      danger: true,
      onClick: async () => {
        const ok = await confirmDialog({
          title: "Delete credential?",
          message: `"${c.label || id}" will be removed from the pool and its conversation bindings cleared. This can't be undone.`,
          confirmLabel: "Delete",
        });
        if (ok) act(() => api.del(`/credentials/${id}`), "Credential deleted", root);
      },
    },
  ];

  const modelIDs = (c.models || []).map((m) => m.id).join(", ");
  const typeText = c.subscription_type || (modelIDs ? `${(c.models || []).length} model(s)` : "—");
  const wt = c.weight ?? "—";
  const lastUsed = c.last_request_at ? relTime(tsOf(c.last_request_at)) : "never";
  const expires = isKey ? "never" : (c.expires_at ? whenOf(tsOf(c.expires_at)) : "—");

  return el("article", { class: "card cred-card" + (off ? " cred-card--disabled" : "") }, [
    el("div", { class: "cred-card__identity" }, [
      el("div", { class: "cred-card__label", text: c.label || "(no label)" }),
      el("div", { class: "cred-card__id", text: id }),
    ]),
    el("div", { class: "cred-card__meta" }, [
      el("div", { class: "cred-card__endpoint", text: endpointLabel(c), title: c.endpoint || "" }),
      el("div", { class: "cred-card__type", text: typeText, title: modelIDs || typeText }),
    ]),
    el("div", { class: "cred-card__right" }, [
      statusCell(c),
      actionMenu(`Actions for ${c.label || id}`, items),
    ]),
    el("div", { class: "cred-card__stats" }, [
      stat(String(wt), "weight"),
      stat(compactNum(c.request_count ?? c.requests ?? 0), "requests"),
      stat(lastUsed, "last used"),
      stat(expires, "expires"),
      ...loginStats(c),
    ]),
  ]);
}

// "login ends" (warning under a week out, and once past) and "refresh until",
// shown only when the login's deadline is known.
function loginStats(c) {
  const out = [];
  if (c.login_ends_at) {
    const left = tsOf(c.login_ends_at) - Date.now() / 1000;
    out.push(left <= 0
      ? stat("login ended — sign in again", "login ends", true)
      : stat(dateOf(tsOf(c.login_ends_at)), "login ends", left < 7 * 86400));
  }
  if (c.refresh_deadline_at) out.push(stat(dateOf(tsOf(c.refresh_deadline_at)), "refresh until"));
  return out;
}

// A date with its year: a login can end a year out, which localTime's
// month-day form would make read as this year.
function dateOf(tsSec) {
  return new Date(tsSec * 1000).toLocaleDateString(undefined, { year: "numeric", month: "short", day: "numeric" });
}

// An expiry: the time of day within the next 24 h, otherwise the dated form.
function whenOf(tsSec) {
  return tsSec - Date.now() / 1000 > 86400 ? dateOf(tsSec) : localTime(tsSec);
}

function sidecarCredCard(c, root) {
  const a = c.sidecar_account;
  const ch = c.sidecar_channel;
  const cfg = SIDECAR[ch];
  const sc = api.sidecar(ch);
  const disabled = c.status === "disabled";
  const label = c.label || a.name;

  // Sidecar accounts: weight is operator-adjustable; name/email are managed by
  // the provider's OAuth system and cannot be renamed here.
  const items = [
    {
      label: "Edit weight",
      onClick: () => weightModal(c.id, c.weight, root, {
        save: (weight) => sc.setWeight(a.name, weight),
        help: "Operator bias — one input to the usage/reset-aware selection formula. The effective weight is recomputed every 90 s from base × quota.",
      }),
    },
    {
      label: disabled ? "Enable" : "Disable",
      onClick: () => act(
        () => sc.setDisabled(a.name, a.auth_index, !disabled),
        disabled ? `${cfg.vendor} account enabled` : `${cfg.vendor} account disabled`,
        root,
      ),
    },
    {
      label: "Refresh login",
      onClick: () => sidecarOAuthModal(ch, root),
    },
    {
      label: "Delete",
      danger: true,
      onClick: async () => {
        const ok = await confirmDialog({
          title: `Delete ${cfg.vendor} credential?`,
          message: `"${label}" and its OAuth tokens will be removed from the sidecar. This can't be undone.`,
          confirmLabel: "Delete",
        });
        if (ok) act(() => sc.remove(a.name), `${cfg.vendor} account deleted`, root);
      },
    },
  ];

  const wt = c.effective_weight != null
    ? `${c.weight}→${c.effective_weight}`
    : String(c.weight);
  const wtTitle = c.effective_weight != null
    ? `Base weight ${c.weight} (operator) × quota → ${c.effective_weight} pushed to sidecar. Refreshes every 90s.`
    : "Operator base weight";
  const refreshed = a.last_refresh ? relTime(tsOf(a.last_refresh)) : "never";

  return el("article", { class: "card cred-card" + (disabled ? " cred-card--disabled" : "") }, [
    el("div", { class: "cred-card__identity" }, [
      el("div", { class: "cred-card__label", text: label }),
      el("div", {
        class: "cred-card__id",
        text: "name/email managed by provider",
        title: "Account identity comes from the OAuth provider. Only the selection weight can be adjusted here.",
      }),
    ]),
    el("div", { class: "cred-card__meta" }, [
      el("div", { class: "cred-card__endpoint", text: "Private sidecar", title: "OAuth tokens are stored by CLIProxyAPI" }),
      el("div", { class: "cred-card__type", text: c.subscription_type || "subscription" }),
    ]),
    el("div", { class: "cred-card__right" }, [
      statusBadge(c.status),
      actionMenu(`Actions for ${label}`, items),
    ]),
    el("div", { class: "cred-card__stats" }, [
      el("div", { class: "cred-stat", title: wtTitle }, [
        el("span", { class: "cred-stat__val", text: wt }),
        el("span", { class: "cred-stat__label", text: "weight" }),
      ]),
      stat(compactNum(c.request_count), "requests"),
      stat(refreshed, "refreshed"),
    ]),
  ]);
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

function tsOf(v) {
  if (v == null) return 0;
  if (typeof v === "number") return v;
  const t = Date.parse(v);
  return isNaN(t) ? 0 : t / 1000;
}

// okMsg is a string, or a function of the response returning one.
async function act(fn, okMsg, root) {
  try {
    const out = await fn();
    toast(typeof okMsg === "function" ? okMsg(out) : okMsg, "good");
    render(root);
  } catch (e) {
    toast(e.message, "critical", 6000);
  }
}

// ---------------------------------------------------------------------------
// Edit settings modal — label and weight (atomic POST /credentials/{id}/settings)
// ---------------------------------------------------------------------------

function editSettingsModal(c, root) {
  const id = c.id || c.credential_id;
  const labelInId = `cred-label-${++uid}`;
  const weightInId = `cred-weight-${++uid}`;
  const labelIn = el("input", {
    id: labelInId, class: "input", type: "text", maxlength: "200",
    value: c.label || "", placeholder: "Optional display name",
  });
  const weightIn = el("input", {
    id: weightInId, class: "input input--sm", type: "number",
    min: "1", max: "1000000", step: "1", value: String(c.weight ?? 1),
  });
  const err = el("p", { class: "form-err", role: "alert" });

  const labelRow = field("Label", labelIn,
    "Shown in listings and charts. Leave blank to use the provider default. Max 200 characters.");
  labelRow.querySelector(".field-label").htmlFor = labelInId;

  const weightRow = field("Weight", weightIn,
    "Weights only compete within one provider. Anthropic defaults: pro 1, max/team/enterprise 5.");
  weightRow.querySelector(".field-label").htmlFor = weightInId;

  async function save(btn) {
    const w = Number(weightIn.value);
    if (!Number.isInteger(w) || w < 1 || w > 1_000_000) {
      err.textContent = "Weight must be an integer from 1 to 1 000 000.";
      return;
    }
    if (btn) btn.disabled = true;
    err.textContent = "";
    try {
      await api.updateCredSettings(id, { label: labelIn.value.trim(), weight: w });
      m.close();
      toast("Saved", "good");
      render(root);
    } catch (e) {
      err.textContent = e.message || "Could not save.";
    } finally {
      if (btn) btn.disabled = false;
    }
  }

  // Enter in either input submits the form.
  const onEnter = (e) => { if (e.key === "Enter") { e.preventDefault(); save(null); } };
  labelIn.addEventListener("keydown", onEnter);
  weightIn.addEventListener("keydown", onEnter);

  const m = modal({
    title: "Edit credential",
    body: el("div", { class: "form" }, [labelRow, weightRow, err]),
    actions: [
      button("Cancel", { onClick: () => m.close() }),
      button("Save", { kind: "primary", onClick: (ev) => save(ev.currentTarget) }),
    ],
  });
  return m;
}

// ---------------------------------------------------------------------------
// Weight-only modal (sidecar accounts — name/email managed by provider)
// ---------------------------------------------------------------------------

function weightModal(id, current, root, options = {}) {
  const input = el("input", {
    class: "input", type: "number",
    min: "1", max: "1000000", step: "1",
    value: String(current ?? 1),
  });
  const m = modal({
    title: "Set selection weight",
    subtitle: "Higher weight → more new conversations.",
    body: el("div", { class: "form" }, [
      field("Weight", input,
        options.help || "Weights only compete within one provider. Anthropic defaults: pro 1, max/team/enterprise 5."),
    ]),
    actions: [
      button("Cancel", { onClick: () => m.close() }),
      button("Save", {
        kind: "primary",
        onClick: async () => {
          const w = parseInt(input.value, 10);
          if (isNaN(w) || w < 1 || w > 1_000_000) return toast("Enter an integer from 1 to 1000000", "warning");
          m.close();
          act(
            () => options.save ? options.save(w) : api.post(`/credentials/${id}/weight`, { weight: w }),
            "Weight updated", root,
          );
        },
      }),
    ],
  });
  return m;
}

// ---------------------------------------------------------------------------
// Add credential modal
// ---------------------------------------------------------------------------

const KINDS = {
  anthropic: {
    label: "Anthropic subscription",
    blurb: "A Pro/Max/Team/Enterprise login, valid for up to a year.",
    needsJSON: true,
    claudeLogin: true,
  },
  codex: {
    label: "OpenAI Codex subscription",
    blurb: "Authorize a personal ChatGPT/Codex subscription with OAuth. Tokens stay in the private sidecar.",
    managedOAuth: "codex",
  },
  gemini: {
    label: "Google Gemini subscription",
    blurb: "Authorize a Google account's Gemini subscription through Antigravity's OAuth. Tokens stay in the private sidecar.",
    managedOAuth: "gemini",
  },
  glm: {
    label: "Z.AI GLM",
    blurb: "A GLM coding-plan API key.",
    keyHelp: "From z.ai → API Keys. Verified against the endpoint below before it is stored.",
    endpointHelp: "Pick the cluster your key belongs to, or type any other URL.",
    plan: true,
  },
  mimo: {
    label: "Xiaomi MiMo",
    blurb: "A MiMo token-plan API key.",
    keyHelp: "Token Plan keys start with tp-. Verified against the endpoint below before it is stored.",
    endpointHelp:
      "A Token Plan key works on exactly one cluster — the others answer “Invalid API Key” without saying why. Type a URL directly for a cluster not listed.",
    plan: true,
  },
  privatemode: {
    label: "Privatemode",
    blurb: "A Privatemode API key. Prompts are encrypted end to end by the privatemode-proxy sidecar, which attests the confidential deployment first; they are never stored by this proxy.",
    keyHelp: "From portal.privatemode.ai. Verified with an encrypted request through the sidecar before it is stored.",
    endpointHelp: "The privatemode-proxy sidecar, not api.privatemode.ai — only the sidecar attests the deployment and encrypts prompts.",
    plan: true,
  },
  custom: {
    label: "Custom Anthropic API Host",
    blurb: "Any endpoint speaking the Anthropic Messages API — a self-hosted model, a gateway, another vendor.",
    keyHelp: "Leave blank if the host needs no key.",
    endpointHelp: "Base URL of the host, e.g. http://10.0.0.5:3456 or https://host/anthropic.",
    models: true,
    freeEndpoint: true,
  },
  custom_openai: {
    label: "Custom OpenAI API Host",
    blurb: "Any endpoint speaking the OpenAI Chat Completions API. The proxy translates it to Anthropic Messages for clients.",
    keyHelp: "Bearer token sent as Authorization: Bearer …. Leave blank if the host needs no authentication.",
    endpointHelp: "API base URL including its version prefix, e.g. http://10.0.0.5:8000/v1 or https://host/v1.",
    models: true,
    freeEndpoint: true,
    openAIProtocol: true,
  },
};

let uid = 0;

function field(labelText, control, help) {
  const input = control.matches("input,select,textarea") ? control : control.querySelector("input,select,textarea");
  const helpID = `field-help-${++uid}`;
  if (input) {
    if (!input.id) input.id = `field-${++uid}`;
    input.setAttribute("aria-describedby", helpID);
  }
  return el("div", { class: "form-row" }, [
    el("label", { class: "field-label", text: labelText, for: input?.id }),
    control,
    el("p", { class: "field-help", id: helpID, text: help || "" }),
  ]);
}

function setHelp(row, text) {
  const p = row.querySelector(".field-help");
  if (p) p.textContent = text || "";
}

function endpointInput(kind, value) {
  const input = el("input", {
    class: "input combo__input", type: "text", spellcheck: "false",
    placeholder: "https://host/anthropic", value: value || "",
    autocomplete: "off", role: "combobox", "aria-expanded": "false",
  });
  const menu = el("ul", { class: "combo__menu", role: "listbox", hidden: "hidden", id: `ep-${++uid}` });
  const toggle = el("button", {
    class: "combo__toggle", type: "button", "aria-label": "Show endpoint presets",
    "aria-controls": menu.id, text: "▾",
  });
  const root = el("div", { class: "combo" }, [input, toggle, menu]);

  const open = (on) => {
    menu.hidden = !on || !menu.childElementCount;
    input.setAttribute("aria-expanded", String(!menu.hidden));
  };
  const choose = (url) => { input.value = url; open(false); input.focus(); };

  const fill = (k) => {
    clear(menu);
    for (const e of ENDPOINTS[k]?.endpoints || []) {
      menu.append(el("li", { class: "combo__opt", role: "option", onClick: () => choose(e.url) }, [
        el("span", { class: "combo__opt-name", text: e.desc || e.name }),
        el("span", { class: "combo__opt-url", text: e.url }),
      ]));
    }
    toggle.hidden = !menu.childElementCount;
    open(false);
    if (!input.value) input.value = ENDPOINTS[k]?.default || "";
    input.placeholder = k === "custom_openai" ? "https://host/v1" : "https://host/anthropic";
  };

  toggle.addEventListener("click", () => open(menu.hidden));
  input.addEventListener("keydown", (e) => { if (e.key === "Escape") open(false); });
  document.addEventListener("click", (e) => {
    if (!root.isConnected) return;
    if (!root.contains(e.target)) open(false);
  });

  fill(kind);
  return { input, root, setKind: fill, value: () => input.value.trim() };
}

function probePanel() {
  const root = el("div", { class: "probe" });
  const line = (k, v, tone) => el("div", { class: "probe__row" }, [
    el("span", { class: "probe__k", text: k }),
    el("span", { class: "probe__v" + (tone ? ` probe__v--${tone}` : ""), text: v }),
  ]);
  return {
    root,
    clear: () => clear(root),
    render: (p, kind) => {
      clear(root);
      const yn = (b) => (b ? "yes" : "no");
      root.append(
        line("reachable", yn(p.ok), p.ok ? "good" : "bad"),
        line("auth enforced", yn(p.auth_required), p.auth_required ? "good" : "warn"),
        line("/v1/models", yn(p.has_models_api)),
        line(kind === "custom_openai" ? "/chat/completions" : "count_tokens",
          kind === "custom_openai" ? yn(p.ok) : yn(p.has_count_tokens)),
      );
      if (p.reported_model) root.append(line("reports model", p.reported_model));
      if (p.error) root.append(line("error", p.error, "bad"));
      for (const m of p.models || []) {
        root.append(line("model", m.id + (m.context_window ? ` · ${m.context_window} ctx` : " · context unknown")));
      }
    },
  };
}

function addCredentialModal(root) {
  let m;
  const kindSel = el("select", { class: "input" },
    Object.entries(KINDS).map(([k, v]) => el("option", { value: k, text: v.label })));

  const ep = endpointInput("glm", "");
  const key = el("input", { class: "input", type: "password", spellcheck: "false", placeholder: "API key" });
  const json = el("textarea", {
    class: "input input--code", rows: "9", spellcheck: "false",
    placeholder: '{\n  "claudeAiOauth": {\n    "accessToken": "...",\n    "refreshToken": "...",\n    "expiresAt": ...\n  }\n}',
  });
  const models = el("input", {
    class: "input", type: "text", spellcheck: "false",
    placeholder: "e.g. qwen38-27b[262k/8k], llama-3.3[128k] — comma-separated",
  });
  const label = el("input", { class: "input", type: "text", placeholder: "defaults to the provider or host name" });
  const plan = el("input", { class: "input", type: "text", placeholder: "lite | pro | max" });
  const weight = el("input", { class: "input input--sm", type: "number", min: "0", placeholder: "auto" });

  const probe = probePanel();
  const err = el("p", { class: "form-err", role: "alert" });

  const kindRow = field("Type", kindSel, "");
  const endpointRow = field("Endpoint", ep.root, "");
  const keyRow = field("API key", key, "");
  const jsonRow = field("credentials.json", json,
    "Get a fresh file with: CLAUDE_CONFIG_DIR=/tmp/claude.proxy.tmp claude /login; cat /tmp/claude.proxy.tmp/.credentials.json — then paste the output here. Liveness is verified and duplicates are rejected.");
  const modelsRow = field("Models", models,
    "Left blank, the host is asked what it serves. Append [ctx] or [ctx/max_output] per model to declare context sizes the host doesn't publish itself — accepts 262000, 262k, 1M, etc. Claude Code uses these for its context management.");
  const planRow = field("Plan", plan, "Display only — it does not affect routing.");

  const advanced = el("details", { class: "form-adv" }, [
    el("summary", { text: "Advanced" }),
    el("div", { class: "form-adv__body" }, [
      field("Label", label, "Shown in listings and charts."),
      planRow,
      field("Weight", weight, "Higher weight takes more new conversations. Weights only compete within one provider."),
    ]),
  ]);

  const flows = Object.fromEntries(SIDECAR_CHANNELS.map((ch) => [ch, sidecarOAuthControls(ch, () => {
    m.close();
    render(root);
  })]));

  // Anthropic offers two equivalent ways in: sign in from this page, or paste
  // a .credentials.json copied from a Claude Code login.
  const method = claudeMethodChoice((v) => sync(v));
  const claudeFlow = claudeLoginControls({
    label: () => label.value.trim(),
    weight: () => parseInt(weight.value, 10),
    onDone: () => { m.close(); render(root); },
    onBusy: (on) => { method.setDisabled(on); kindSel.disabled = on; },
  });
  const cancelFlows = () => {
    Object.values(flows).forEach((f) => f.cancel());
    claudeFlow.cancel();
  };

  const body = el("div", { class: "form" }, [
    kindRow, method.root, claudeFlow.root, endpointRow, keyRow, jsonRow, modelsRow, advanced, probe.root,
    ...Object.values(flows).map((f) => f.root), err,
  ]);

  const busy = async (btn, verb, fn) => {
    err.textContent = "";
    btn.disabled = true;
    const orig = btn.textContent;
    btn.textContent = verb;
    try {
      await fn();
    } catch (e) {
      err.textContent = e.message || "Something went wrong.";
    } finally {
      btn.disabled = false;
      btn.textContent = orig;
    }
  };

  const testBtn = button("Test connection", {
    onClick: (ev) => busy(ev.currentTarget, "Testing…", async () => {
      if (!ep.value()) throw new Error("Enter an endpoint first.");
      const model = (parseModelSpec(models.value.split(",")[0] || "") || {}).id || "";
      const p = await api.probeHost({ provider: kindSel.value, base_url: ep.value(), api_key: key.value.trim(), model });
      probe.render(p, kindSel.value);
      if ((p.models || []).length && !models.value.trim()) {
        models.value = p.models.map(formatModelSpec).join(", ");
      }
    }),
  });

  const submit = button("Add", {
    kind: "primary",
    onClick: (ev) => busy(ev.currentTarget, "Verifying…", async () => {
      const k = kindSel.value;
      if (k === "anthropic") {
        const raw = json.value.trim();
        if (!raw) throw new Error("Paste a credentials.json first.");
        try { JSON.parse(raw); } catch { throw new Error("That isn't valid JSON."); }
        const payload = { credentials_json: raw };
        if (label.value.trim()) payload.label = label.value.trim();
        const w = parseInt(weight.value, 10);
        if (!isNaN(w)) payload.weight = w;
        await api.post("/credentials", payload);
      } else if (k === "custom" || k === "custom_openai") {
        if (!ep.value()) throw new Error("Enter the host's base URL.");
        await api.addCustom({
          provider: k,
          base_url: ep.value(),
          api_key: key.value.trim(),
          label: label.value.trim(),
          models: models.value.split(",").map(parseModelSpec).filter(Boolean),
          weight: Number(weight.value) || 0,
        });
      } else {
        if (!key.value.trim()) throw new Error("Enter the API key.");
        await api.addKey({
          provider: k,
          endpoint: ep.value(),
          api_key: key.value.trim(),
          label: label.value.trim(),
          plan: plan.value.trim(),
          weight: Number(weight.value) || 0,
        });
      }
      m.close();
      toast("Credential added", "good");
      render(root);
    }),
  });

  const sync = (methodOnly) => {
    const k = kindSel.value;
    const cfg = KINDS[k];
    const signIn = !!cfg.claudeLogin && method.value() === "oauth";
    method.root.hidden = !cfg.claudeLogin;
    claudeFlow.root.hidden = !signIn;
    if (!signIn) claudeFlow.cancel();
    jsonRow.hidden = !cfg.needsJSON || signIn;
    submit.hidden = !!cfg.managedOAuth || signIn;
    err.textContent = "";
    if (methodOnly) return;
    setHelp(kindRow, cfg.blurb);
    endpointRow.hidden = !!cfg.needsJSON || !!cfg.managedOAuth;
    keyRow.hidden = !!cfg.needsJSON || !!cfg.managedOAuth;
    modelsRow.hidden = !cfg.models;
    planRow.hidden = !cfg.plan;
    testBtn.hidden = !!cfg.needsJSON || !!cfg.managedOAuth;
    advanced.hidden = !!cfg.managedOAuth;
    for (const [ch, flow] of Object.entries(flows)) {
      flow.root.hidden = cfg.managedOAuth !== ch;
      if (cfg.managedOAuth !== ch) flow.cancel();
    }
    setHelp(endpointRow, cfg.endpointHelp);
    setHelp(keyRow, cfg.keyHelp);
    keyRow.querySelector(".field-label").textContent = cfg.openAIProtocol ? "Bearer token" : "API key";
    ep.input.value = "";
    ep.setKind(k);
    probe.clear();
    err.textContent = "";
  };
  kindSel.addEventListener("change", () => sync());

  m = modal({
    title: "Add credential",
    subtitle: "Subscription logins, provider API keys, and custom Anthropic or OpenAI API hosts.",
    wide: true,
    body,
    actions: [button("Cancel", { onClick: () => { cancelFlows(); m.close(); } }), testBtn, submit],
    onClose: cancelFlows,
  });
  sync();
  return m;
}

// ---------------------------------------------------------------------------
// Sidecar OAuth
// ---------------------------------------------------------------------------

function sidecarOAuthControls(ch, onConnected) {
  const cfg = SIDECAR[ch];
  const sc = api.sidecar(ch);
  const status = el("p", { class: "field-help", text: cfg.intro });
  const manual = el("textarea", {
    class: "input input--code", rows: "4", spellcheck: "false",
    placeholder: `http://${cfg.forwarded}?code=…&state=…`,
  });
  const manualRow = field(
    "Callback URL",
    manual,
    `If the final loopback page cannot open, paste its complete ${cfg.registered} or 127.0.0.1:8317 URL here. The authorization code is accepted once and is never stored.`,
  );
  manualRow.hidden = true;
  const err = el("p", { class: "form-err", role: "alert" });
  const submitCallback = button("Submit callback URL", {
    onClick: async (ev) => {
      err.textContent = "";
      if (!state) { err.textContent = `Start ${cfg.vendor} sign-in first.`; return; }
      if (!manual.value.trim()) { err.textContent = "Paste the complete callback URL first."; return; }
      ev.currentTarget.disabled = true;
      try {
        await sc.submitCallback(state, manual.value.trim());
        status.textContent = "Callback accepted. Finishing authorization…";
      } catch (e) {
        err.textContent = e.message || "Could not submit the callback.";
      } finally {
        ev.currentTarget.disabled = false;
      }
    },
  });
  submitCallback.hidden = true;
  const start = button(cfg.connect, { kind: "primary", onClick: () => begin() });
  const controls = el("div", { class: "codex-oauth__actions" }, [start, submitCallback]);
  const flowRoot = el("div", { class: "codex-oauth" }, [
    status,
    el("p", { class: "field-help", text: `${cfg.vendor} first returns to ${cfg.registered}. CLIProxyAPI may then redirect the browser to ${cfg.forwarded}; either complete URL is accepted below.` }),
    controls,
    manualRow,
    err,
  ]);
  let state = "";
  let popup = null;
  let run = 0;

  async function begin() {
    const previousState = state;
    const thisRun = ++run;
    state = "";
    if (previousState) sc.cancelOAuth(previousState).catch(() => {});
    if (popup && !popup.closed) popup.close();
    popup = window.open("about:blank", `${ch}-oauth`, "popup,width=720,height=800");
    err.textContent = "";
    manual.value = "";
    manualRow.hidden = true;
    submitCallback.hidden = true;
    start.disabled = true;
    start.textContent = "Starting…";
    status.textContent = `Starting a secure ${cfg.vendor} authorization…`;
    try {
      const started = await sc.startOAuth();
      if (run !== thisRun || !flowRoot.isConnected) {
        await sc.cancelOAuth(started.state).catch(() => {});
        return;
      }
      state = started.state;
      manualRow.hidden = false;
      submitCallback.hidden = false;
      status.textContent = `Complete sign-in in the ${cfg.vendor} window. This page will detect completion automatically.`;
      if (popup) popup.location.href = started.url;
      else throw new Error("The sign-in window was blocked. Allow popups and try again.");
      start.disabled = false;
      start.textContent = "Restart sign-in";

      const deadline = Date.now() + 5 * 60 * 1000;
      while (flowRoot.isConnected && run === thisRun && Date.now() < deadline) {
        await new Promise((resolve) => setTimeout(resolve, 1000));
        if (!flowRoot.isConnected || run !== thisRun) return;
        const current = await sc.oauthStatus(state);
        if (current.status === "wait") continue;
        if (current.status === "ok") {
          if (popup && !popup.closed) popup.close();
          state = "";
          toast(`${cfg.name} account connected`, "good");
          onConnected();
          return;
        }
        throw new Error(current.error || `${cfg.vendor} authorization failed.`);
      }
      if (!flowRoot.isConnected && run === thisRun) { cancel(); return; }
      if (flowRoot.isConnected && run === thisRun) {
        await sc.cancelOAuth(state).catch(() => {});
        state = "";
        err.textContent = "Authorization timed out. Start sign-in again.";
      }
    } catch (e) {
      if (popup && !popup.closed) popup.close();
      state = "";
      err.textContent = e.message || `Could not start ${cfg.vendor} authorization.`;
      status.textContent = "Authorization was not completed.";
      start.disabled = false;
      start.textContent = "Try again";
    }
  }

  function cancel() {
    run++;
    const pending = state;
    state = "";
    if (pending) sc.cancelOAuth(pending).catch(() => {});
    if (popup && !popup.closed) popup.close();
  }

  return { root: flowRoot, cancel };
}

function sidecarOAuthModal(ch, root) {
  const cfg = SIDECAR[ch];
  let m;
  const flow = sidecarOAuthControls(ch, () => { m.close(); render(root); });
  m = modal({
    title: `Refresh ${cfg.name} login`,
    subtitle: `Run OAuth again for the owner's ${cfg.vendor} account.`,
    wide: true,
    body: flow.root,
    actions: [button("Close", { onClick: () => { flow.cancel(); m.close(); } })],
  });
  return m;
}

// ---------------------------------------------------------------------------
// Anthropic sign-in — Claude Code's manual-code OAuth flow, run from this page
// ---------------------------------------------------------------------------

// claudeMethodChoice offers both ways to bring in an Anthropic subscription.
function claudeMethodChoice(onChange) {
  const name = `claude-method-${++uid}`;
  const option = (value, title, hint, checked) => {
    const input = el("input", { type: "radio", name, value, checked: checked || null });
    input.addEventListener("change", () => onChange(value));
    return el("label", { class: "method-choice__opt" }, [
      input,
      el("span", { class: "method-choice__text" }, [
        el("strong", { text: title }),
        el("span", { class: "field-help", text: hint }),
      ]),
    ]);
  };
  const root = el("fieldset", { class: "method-choice" }, [
    el("legend", { class: "field-label", text: "Method" }),
    option("oauth", "Sign in with Claude", "Approve access on claude.com and paste back the code it shows. Nothing to copy from a terminal.", true),
    option("json", "Paste credentials.json", "Import the file a Claude Code login writes.", false),
  ]);
  return {
    root,
    value: () => root.querySelector("input:checked")?.value || "oauth",
    setDisabled: (on) => { root.disabled = on; },
  };
}

// claudeLoginControls runs one sign-in. With credentialId it reconnects that
// credential; otherwise it adds a new one using the optional label/weight
// getters. Anthropic's page shows the code after access is approved; the
// verifier that makes the code redeemable never leaves the server.
function claudeLoginControls({ credentialId = "", label = () => "", weight = () => NaN, onDone, onBusy = () => {} }) {
  let session = "";
  let popup = null;
  // gen invalidates in-flight /start responses when the operator restarts or
  // abandons the flow; committing blocks a second sign-in while a code is
  // being redeemed, since two exchanges could add or reconnect twice.
  let gen = 0;
  let committing = false;
  const err = el("p", { class: "form-err", role: "alert" });
  const status = el("p", { class: "field-help", text: "1. Open the Claude sign-in and approve access for the account to use." });
  const link = el("a", { href: "#", target: "_blank", rel: "noopener noreferrer", text: "Open the sign-in page" });
  const linkRow = el("p", { class: "field-help", hidden: "hidden" }, ["If no window opened, ", link, "."]);
  const code = el("input", {
    class: "input input--code", type: "text", spellcheck: "false", autocomplete: "off",
    placeholder: "Paste the authentication code", disabled: "disabled",
  });
  const codeRow = field("Authentication code", code,
    "2. After you approve, Anthropic shows a code — copy it and paste it here. It works once and is never stored.");
  const open = button("Open Claude sign-in", { kind: "primary", onClick: () => begin() });
  const connect = button(credentialId ? "Reconnect" : "Connect account", {
    kind: "primary", disabled: true, onClick: () => finish(),
  });
  const root = el("div", { class: "codex-oauth claude-login" }, [
    status, el("div", { class: "codex-oauth__actions" }, [open]), linkRow, codeRow,
    el("div", { class: "codex-oauth__actions" }, [connect]), err,
  ]);
  code.addEventListener("input", () => { connect.disabled = !session || !code.value.trim(); });
  code.addEventListener("keydown", (e) => {
    if (e.key === "Enter" && !connect.disabled) { e.preventDefault(); finish(); }
  });

  async function begin() {
    if (committing) return;
    err.textContent = "";
    cancel();
    const mine = gen;
    // Open the window synchronously with the click so popup blockers allow it.
    popup = window.open("about:blank", "claude-oauth", "popup,width=560,height=760");
    open.disabled = true;
    open.textContent = "Starting…";
    try {
      const started = await api.claudeLogin.start();
      if (mine !== gen || !root.isConnected) { api.claudeLogin.cancel(started.session).catch(() => {}); return; }
      session = started.session;
      link.href = started.url;
      linkRow.hidden = false;
      if (popup && !popup.closed) popup.location.href = started.url;
      code.disabled = false;
      code.value = "";
      code.focus();
      status.textContent = "1. Approve access in the Claude window (sign in first if asked).";
      open.textContent = "Restart sign-in";
    } catch (e) {
      if (mine !== gen) return;
      if (popup && !popup.closed) popup.close();
      err.textContent = e.message || "Could not start the sign-in.";
      open.textContent = "Open Claude sign-in";
    } finally {
      if (mine === gen) open.disabled = false;
    }
  }

  async function finish() {
    err.textContent = "";
    const pasted = code.value.trim();
    if (!session) { err.textContent = "Open the Claude sign-in first."; return; }
    if (!pasted) { err.textContent = "Paste the authentication code first."; return; }
    connect.disabled = true;
    open.disabled = true;
    code.disabled = true;
    committing = true;
    onBusy(true);
    const mine = gen;
    const orig = connect.textContent;
    connect.textContent = "Verifying…";
    const payload = { session, code: pasted };
    // The server consumes the session whatever the outcome: a code is single-use.
    session = "";
    if (credentialId) payload.credential_id = credentialId;
    else {
      if (label()) payload.label = label();
      if (!isNaN(weight())) payload.weight = weight();
    }
    try {
      const out = await api.claudeLogin.exchange(payload);
      if (popup && !popup.closed) popup.close();
      // Reported even if the dialog was dismissed meanwhile: the credential
      // was stored, so the list must refresh.
      toast(credentialId ? "Subscription reconnected" : `Added ${out.label || "subscription"} (${out.subscription_type || "subscription"})`, "good");
      onDone(out);
    } catch (e) {
      if (mine === gen) err.textContent = `${e.message || "Sign-in failed."} Start the sign-in again to get a new code.`;
    } finally {
      committing = false;
      onBusy(false);
      open.disabled = false;
      connect.textContent = orig;
    }
  }

  function cancel() {
    gen++;
    const pending = session;
    session = "";
    connect.disabled = true;
    if (pending) api.claudeLogin.cancel(pending).catch(() => {});
    if (popup && !popup.closed) popup.close();
  }

  return { root, cancel };
}

// ---------------------------------------------------------------------------
// Endpoint modal — move a key to another cluster (re-verified before commit)
// ---------------------------------------------------------------------------

function endpointModal(c, root) {
  const id = c.id || c.credential_id;
  const ep = endpointInput(c.provider, c.endpoint);
  const err = el("p", { class: "form-err", role: "alert" });
  const body = el("div", { class: "form" }, [
    field("Endpoint", ep.root,
      "Pick a preset or type any URL. The key is re-verified there before the move — if it fails, nothing changes."),
    err,
  ]);
  const m = modal({
    title: "Change endpoint",
    subtitle: `Move ${c.label || id} to another cluster.`,
    body,
    actions: [
      button("Cancel", { onClick: () => m.close() }),
      button("Verify & apply endpoint", {
        kind: "primary",
        onClick: async (ev) => {
          const btn = ev.currentTarget;
          err.textContent = "";
          if (!ep.value()) { err.textContent = "Pick a preset or enter a URL."; return; }
          btn.disabled = true;
          const orig = btn.textContent;
          btn.textContent = "Verifying…";
          try {
            await api.post(`/credentials/${id}/endpoint`, { endpoint: ep.value() });
            m.close();
            toast("Endpoint updated", "good");
            render(root);
          } catch (e) {
            err.textContent = e.message || "Could not change the endpoint.";
          } finally {
            btn.disabled = false;
            btn.textContent = orig;
          }
        },
      }),
    ],
  });
  return m;
}

// ---------------------------------------------------------------------------
// Edit models modal — replace a custom host's declared model list
// ---------------------------------------------------------------------------

function editModelsModal(c, root) {
  const id = c.id || c.credential_id;
  const prefix = c.provider === "custom_openai" ? "claude-openai-" : "claude-";
  const err = el("p", { class: "form-err", role: "alert" });
  const list = el("div", { class: "form" });

  const numVal = (n) => (Number(n) > 0 ? String(n) : "");
  function addRow(m = {}) {
    const row = el("div", { class: "model-row", style: "display:flex;gap:6px;align-items:center;margin-bottom:6px" });
    const mk = (cls, ph, value, label, extra = "") => el("input", {
      class: `input input--sm ${cls}`, type: "text", placeholder: ph, value,
      "aria-label": label, style: extra,
    });
    row.append(
      mk("model-id", "id", m.id || "", "Model id", "flex:2;min-width:0"),
      mk("model-name", "Name", m.display_name && m.display_name !== m.id ? m.display_name : "", "Display name", "flex:2;min-width:0"),
      mk("model-ctx", "ctx", numVal(m.context_window), "Context window", "flex:1;min-width:0"),
      mk("model-out", "out", numVal(m.max_output), "Max output", "flex:1;min-width:0"),
      button("Remove", { onClick: () => row.remove() }),
    );
    list.append(row);
    return row;
  }
  (c.models || []).forEach(addRow);
  if (!list.children.length) addRow();

  function collect() {
    const models = [];
    const seen = new Set();
    for (const row of list.querySelectorAll(".model-row")) {
      const mid = row.querySelector(".model-id").value.trim();
      const name = row.querySelector(".model-name").value.trim();
      const ctxRaw = row.querySelector(".model-ctx").value.trim();
      const outRaw = row.querySelector(".model-out").value.trim();
      if (!mid && !name && !ctxRaw && !outRaw) continue; // blank row
      if (!mid) throw new Error("Every model needs an id.");
      if (seen.has(mid.toLowerCase())) throw new Error(`Duplicate model id "${mid}".`);
      seen.add(mid.toLowerCase());
      if (mid.toLowerCase().startsWith(prefix)) throw new Error(`Model id "${mid}" must not start with "${prefix}".`);
      if (mid.toLowerCase().endsWith("[1m]")) throw new Error(`Model id "${mid}" must not end with "[1m]".`);
      const ctx = parseTokenCount(ctxRaw);
      const out = parseTokenCount(outRaw);
      if ((ctxRaw && !ctx && ctxRaw !== "0") || (outRaw && !out && outRaw !== "0")) {
        throw new Error(`Model "${mid}": use numbers like 262000, 262k or 1M for ctx/out.`);
      }
      models.push({ id: mid, display_name: name || mid, context_window: ctx, max_output: out });
    }
    if (!models.length) throw new Error("Declare at least one model.");
    return models;
  }

  const m = modal({
    title: "Edit models",
    subtitle: `Models declared by ${c.label || id}.`,
    body: el("div", { class: "form" }, [
      list,
      button("Add model", { onClick: () => addRow() }),
      el("p", { class: "field-help", text: "Renaming or removing an id changes the advertised model; existing sessions on it must switch. ctx/out accept 262000, 262k or 1M; leave blank if unknown." }),
      err,
    ]),
    actions: [
      button("Cancel", { onClick: () => m.close() }),
      button("Save models", {
        kind: "primary",
        onClick: async (ev) => {
          const btn = ev.currentTarget;
          err.textContent = "";
          let models;
          try { models = collect(); } catch (e) { err.textContent = e.message; return; }
          btn.disabled = true;
          try {
            await api.updateCredModels(id, models);
            m.close();
            toast("Models updated", "good");
            render(root);
          } catch (e) {
            err.textContent = e.message || "Could not update models.";
          } finally {
            btn.disabled = false;
          }
        },
      }),
    ],
  });
  return m;
}

// ---------------------------------------------------------------------------
// Update tokens modal — replace tokens from a fresh login
// ---------------------------------------------------------------------------

function updateModal(id, root) {
  let m;
  const method = claudeMethodChoice((v) => syncMethod(v));
  const flow = claudeLoginControls({
    credentialId: id,
    onDone: () => { m.close(); render(root); },
    onBusy: (on) => method.setDisabled(on),
  });
  const ta = el("textarea", {
    class: "input input--code", rows: "9", spellcheck: "false",
    placeholder: '{\n  "claudeAiOauth": {\n    "accessToken": "...",\n    "refreshToken": "...",\n    "expiresAt": ...\n  }\n}',
  });
  const err = el("p", { class: "form-err", role: "alert" });
  const jsonRow = field("credentials.json", ta,
    "Use this when the subscription was re-logged-in elsewhere and the stored refresh token no longer works.");
  const update = button("Update", {
    kind: "primary",
    onClick: async (ev) => {
      const btn = ev.currentTarget;
      const raw = ta.value.trim();
      err.textContent = "";
      if (!raw) { err.textContent = "Paste a credentials JSON first."; return; }
      try { JSON.parse(raw); } catch { err.textContent = "That isn't valid JSON."; return; }
      btn.disabled = true;
      const orig = btn.textContent;
      btn.textContent = "Verifying…";
      try {
        await api.put(`/credentials/${id}/tokens`, { credentials_json: raw });
        m.close();
        toast("Tokens updated", "good");
        render(root);
      } catch (e) {
        err.textContent = e.message || "Update failed.";
      } finally {
        btn.disabled = false;
        btn.textContent = orig;
      }
    },
  });
  const syncMethod = (v) => {
    const signIn = v === "oauth";
    flow.root.hidden = !signIn;
    jsonRow.hidden = signIn;
    update.hidden = signIn;
    err.textContent = "";
    if (!signIn) flow.cancel();
  };
  m = modal({
    title: "Update tokens",
    subtitle: "Replace this credential's tokens from a fresh login. Identity, weight and history are kept.",
    wide: true,
    body: el("div", { class: "form" }, [method.root, flow.root, jsonRow, err]),
    actions: [button("Cancel", { onClick: () => m.close() }), update],
    onClose: () => flow.cancel(),
  });
  syncMethod(method.value());
  return m;
}
