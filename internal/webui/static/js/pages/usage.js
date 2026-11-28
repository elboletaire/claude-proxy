import { api, ApiError } from "../api.js";
import { el, clear, spinner, errorState, emptyState, statusBadge, button, modal, toast } from "../ui.js";
import { providerInfo, providerMark, groupProviders } from "../providers.js";
import { meter, chartFrame, periodControl, segmented, sectionHead } from "../components.js";
import { getWindow, setWindowPeriod, setWindowCustom } from "../store.js";
import { timeChart } from "../charts.js";
import { pct, relTime, countdown, compactNum, localTime } from "../format.js";

export async function render(root) {
  clear(root);
  let rows = [];
  let selected = "all";
  let scopedLabel = "";
  // Reset status per saturated credential, read once per load (see loadResetStatus).
  const resetStatus = new Map();
  const refresh = button("Refresh snapshots", { onClick: load });
  const head = sectionHead("Subscriptions", "Your upstream capacity, organized by provider. Quota windows are independent: either one reaching 100% can block requests.", [refresh]);
  const overview = el("div", { class: "subscription-overview" });
  const filters = el("div", { class: "provider-filters", role: "group", "aria-label": "Filter subscriptions by provider" });
  const cards = el("div", { class: "provider-sections" }, spinner("Reading utilization…"));
  const chartsWrap = el("div", { class: "usage-charts" });
  root.append(head, overview, filters, cards, chartsWrap);

  function draw() {
    const groups = groupProviders(rows);
    const pendingResets = [];
    clear(overview);
    const ready = rows.filter((r) => r.status === "active" && !r.selection?.saturated).length;
    for (const [label, value] of [["Connected accounts", rows.length], ["Available", ready], ["Providers", groups.length]]) {
      overview.append(el("div", { class: "subscription-overview__item" }, [
        el("strong", { text: String(value) }), el("span", { text: label }),
      ]));
    }
    overview.append(el("p", { class: "subscription-overview__note", text: "Selection shares are within each provider, not across the whole pool." }));
    clear(filters);
    const filterButton = (id, name, count) => el("button", {
      type: "button", class: "provider-filter" + (selected === id ? " is-active" : ""),
      "aria-pressed": String(selected === id),
      onClick: () => { selected = id; draw(); [...filters.children].find((node) => node.dataset.provider === id)?.focus(); },
      dataset: { provider: id },
    }, [id !== "all" ? providerMark(id) : null, el("span", { text: name }), el("span", { class: "provider-filter__count", text: String(count) })]);
    filters.append(filterButton("all", "All providers", rows.length));
    for (const [id, list] of groups) filters.append(filterButton(id, providerInfo(id).name, list.length));
    clear(cards);
    if (!rows.length) {
      cards.append(emptyState("No subscriptions yet", "Add a credential to see its quota or observed usage here."));
      return;
    }
    for (const [id, list] of groups) {
      if (selected !== "all" && selected !== id) continue;
      const p = providerInfo(id);
      const headingID = `subscriptions-${id}`;
      const available = list.filter((r) => r.status === "active" && !r.selection?.saturated).length;
      cards.append(el("section", { class: "provider-section", style: `--provider-color:${p.color}`, "aria-labelledby": headingID }, [
        el("div", { class: "provider-section__head" }, [
          providerMark(id, "lg"),
          el("div", { class: "provider-section__identity" }, [
            el("h2", { id: headingID, text: p.name }),
            el("p", { text: p.description }),
          ]),
          el("span", { class: "provider-section__count", text: `${available} / ${list.length} available` }),
        ]),
        el("div", { class: "subscription-grid" }, list.map((r) => subCard(r, pendingResets))),
      ]));
    }
    for (const { slot, row } of pendingResets) {
      const st = resetStatus.get(row.credential_id);
      if (st) mountReset(slot, row, st, load);
    }
  }

  // One status read per saturated card per load, so filter clicks that only
  // redraw never call the upstream again.
  async function loadResetStatus() {
    resetStatus.clear();
    await Promise.all(rows.filter(canOfferReset).map(async (r) => {
      try {
        resetStatus.set(r.credential_id, await api.limitReset(r.credential_id));
      } catch {
        // No button for this card: the reset is experimental.
      }
    }));
  }

  async function load() {
    refresh.disabled = true;
    refresh.textContent = "Refreshing…";
    try {
      const result = await api.usageCurrent();
      if (!cards.isConnected) return;
      rows = result || [];
      if (selected !== "all" && !rows.some((r) => (r.provider || "anthropic") === selected)) selected = "all";
      scopedLabel = rows.find((r) => r.seven_day_scoped?.label)?.seven_day_scoped.label || "";
      await loadResetStatus();
      draw();
      renderCharts(chartsWrap, scopedLabel);
    } catch (e) {
      if (cards.isConnected) clear(cards).append(errorState(e.message, load));
    } finally {
      refresh.disabled = false;
      refresh.textContent = "Refresh snapshots";
    }
  }
  await load();
}

// Charts section: a scoped period picker driving the History + Selection charts.
function renderCharts(wrap, scopedLabel) {
  clear(wrap);
  const win = getWindow();
  const picker = el("div", { class: "usage-charts__head" }, [
    el("div", {}, [
      el("div", { class: "eyebrow", text: "time window" }),
      el("p", { class: "usage-charts__note", text: "Scopes the history and selection charts below. Cards above always reflect the latest snapshot." }),
    ]),
    periodControl(win, (sel) => {
      if (sel.mode === "custom") setWindowCustom(sel.from, sel.to);
      else setWindowPeriod(sel.period);
      renderCharts(wrap, scopedLabel);
    }),
  ]);
  const grid = el("div", { class: "grid grid--charts" });
  wrap.append(picker, grid);
  historyChart(grid, win, scopedLabel);
  selectionChart(grid, win);
}

// meteredRows renders observed token usage in the same slot the utilization
// meters occupy, so the card reads consistently across providers.
function meteredRows(m) {
  const w = (label, d) => {
    d = d || {};
    const total = (d.input_tokens || 0) + (d.output_tokens || 0) +
      (d.cache_read_tokens || 0) + (d.cache_creation_tokens || 0);
    return el("div", { class: "metered" }, [
      el("div", { class: "meter__top" }, [
        el("span", { class: "meter__label", text: label }),
        el("span", { class: "meter__pct", text: compactNum(total) + " tok" }),
      ]),
      el("div", { class: "metered__break", text:
        `${compactNum(d.input_tokens || 0)} in · ${compactNum(d.output_tokens || 0)} out · ` +
        `${compactNum(d.cache_read_tokens || 0)} cache · ${compactNum(d.requests || 0)} req` }),
    ]);
  };
  return el("div", { class: "sub-card__meters" }, [
    w("5-hour window", m?.five_hour),
    w("7-day window", m?.seven_day),
  ]);
}

// unreportedRow takes a meter's slot for a window the upstream sent no reading
// for. Same label and value position, no bar: a bar would imply a measurement.
function unreportedRow(label, note) {
  return el("div", { class: "metered" }, [
    el("div", { class: "meter__top" }, [
      el("span", { class: "meter__label", text: label }),
      el("span", { class: "meter__pct", text: "not reported" }),
    ]),
    el("div", { class: "metered__break", text: note }),
  ]);
}

function subCard(r, pendingResets) {
  const five = r.five_hour || {};
  const seven = r.seven_day || {};
  const scoped = r.seven_day_scoped || null;
  const sel = r.selection || null;
  const noUsageAPI = r.has_usage_api === false;
  // Its button is filled in after draw() has placed the card (see mountReset).
  const resetSlot = canOfferReset(r) ? el("span", { class: "sub-card__reset" }) : null;
  if (resetSlot) pendingResets.push({ slot: resetSlot, row: r });
  return el("article", { class: "card sub-card" + (r.status === "disabled" ? " sub-card--disabled" : ""), "aria-label": r.label || r.credential_id }, [
    el("div", { class: "sub-card__head" }, [
      el("div", { class: "sub-card__identity" }, [
        el("h3", { class: "sub-card__name", text: r.label || r.credential_id }),
        el("div", { class: "sub-card__meta", text: [r.subscription_type, `weight ${r.weight}`].filter(Boolean).join(" · ") }),
      ]),
      el("div", { class: "sub-card__badges" }, [
        sel && sel.saturated ? el("span", { class: "badge badge--critical", title: "Excluded from new sessions" }, [
          el("span", { class: "badge__dot" }), el("span", { text: "saturated" }),
        ]) : null,
        resetSlot,
        statusBadge(r.status),
      ]),
    ]),
    // Providers with no utilization API get metered rows instead of meters:
    // same layout and position, but the value is what this proxy actually
    // observed, and there is no bar — there is no published allowance to fill
    // against, and inventing one would read as authoritative when it is not.
    noUsageAPI
      ? meteredRows(r.metered)
      : el("div", { class: "sub-card__meters" }, quotaMeters(r, five, seven, scoped)),
    sel ? selectionRow(sel) : null,
    el("div", { class: "sub-card__foot", text: noUsageAPI
      ? "metered by this proxy — no quota API upstream"
      : (r.captured_at ? `snapshot ${relTime(tsOf(r.captured_at))}` : "no snapshot yet") }),
  ]);
}

// mountReset asks the server whether a saturated Anthropic card has a reset
// grant and fills the slot with a button. The reset is experimental, so any
// failure leaves the slot empty: no button is the normal outcome, not an error.
function mountReset(slot, r, st, reload) {
  if (!slot.isConnected || st.reason === "unsupported") return;
  const btn = button("Reset", {
    disabled: !st.available,
    title: st.available ? grantTitle(st.grant) : refusalText(st.reason, st.cooldown_until),
    onClick: () => confirmReset(r, st, reload),
  });
  btn.classList.add("btn--sm");
  slot.append(btn);
  // The reason is visible text too, so touch, keyboard and phone users see it.
  if (!st.available) {
    const note = el("span", { class: "sub-card__reset-note", id: `reset-hint-${r.credential_id}`, text: refusalText(st.reason, st.cooldown_until) });
    btn.setAttribute("aria-describedby", note.id);
    slot.append(note);
  }
}

// Only a saturated Anthropic card can offer a reset.
function canOfferReset(r) {
  return r.provider === "anthropic" && !!r.has_usage_api && !!r.selection?.saturated;
}

function grantTitle(g) {
  const parts = [g.label, `${g.resets_left} left`];
  if (g.ends_at) parts.push(`use by ${localTime(Date.parse(g.ends_at) / 1000)}`);
  return parts.join(" · ");
}

function refusalText(reason, cooldownUntil) {
  if (reason === "cooldown") {
    return cooldownUntil ? `Cooling down until ${localTime(Date.parse(cooldownUntil) / 1000)}` : "Cooling down";
  }
  if (reason === "not_saturated") return "Not at its limit";
  return `Unavailable: ${reason || "unknown"}`;
}

// windowNames turns "five_hour+seven_day" into "5-hour and 7-day".
function windowNames(joined) {
  const names = { five_hour: "5-hour", seven_day: "7-day" };
  return (joined || "").split("+").map((w) => names[w] || w).join(" and ");
}

function confirmReset(r, st, reload) {
  const g = st.grant;
  const useBy = g.ends_at ? ` · use by ${localTime(Date.parse(g.ends_at) / 1000)}` : "";
  let m;
  const cancel = button("Cancel", { onClick: () => m.close() });
  const ok = button("Reset limit", {
    kind: "primary",
    onClick: () => {
      m.close();
      claimReset(r, g.id, reload);
    },
  });
  m = modal({
    title: `Reset rate limit · ${r.label || r.credential_id}`,
    subtitle: "Experimental Anthropic feature: it is undocumented and may change or disappear without notice.",
    body: el("p", { class: "confirm-msg", text: `Refills your ${windowNames(st.saturated_window)} limit now · ${g.resets_left} left${useBy}` }),
    actions: [cancel, ok],
  });
}

// Result toasts by Anthropic's answer; anything else gets a generic line.
const RESET_RESULTS = {
  reset: ["good", "Limit reset: the rate limit was refilled."],
  already_used: ["warning", "That reset was already used."],
  not_limited: ["info", "The account is not limited any more; nothing to reset."],
  cooldown: ["warning", "Resets are cooling down for this account. Try again later."],
  ineligible: ["warning", "This account is not eligible for a reset."],
  unavailable: ["warning", "Anthropic has no reset available right now."],
  rate_limited: ["warning", "Anthropic is rate-limiting reset requests. Try again later."],
  auth_error: ["critical", "Anthropic rejected this account's login. Reconnect the subscription."],
};

async function claimReset(r, grantID, reload) {
  try {
    const out = await api.claimLimitReset(r.credential_id, grantID);
    const [kind, text] = RESET_RESULTS[out.result] || ["warning", `Anthropic answered "${out.result}".`];
    toast(text, kind, 6000);
  } catch (e) {
    // A 409 is a refusal before any claim was sent; its body carries the reason.
    if (e instanceof ApiError && e.status === 409 && e.body) {
      toast(`Reset not applied: ${refusalText(e.body.reason, e.body.cooldown_until).toLowerCase()}.`, "warning", 6000);
    } else {
      toast(e.message, "critical", 6000);
    }
  } finally {
    reload();
  }
}

// quotaMeters lists the utilization windows the upstream actually enforces.
// Anthropic publishes 5h, 7d and, on plans that have one, a weekly cap scoped
// to one model (`seven_day_scoped`, labelled by the API — "Fable" today; the
// per-model seven_day_sonnet bucket it replaced is always null now). OpenAI
// Codex publishes a 5-hour and a weekly limit — and not every plan has both:
// "prolite" has no 5-hour limit, which the server marks `absent`, so that
// meter is not drawn.
// A Codex window with a null reset is a different case: the account has been
// idle since its last reset, the server has rolled the reading over to 0%,
// and the next reset is only learned from the next request through it.
// Before the first request there are no signals at all; then both are drawn
// empty so the card has the same shape it will have once traffic arrives.
function quotaMeters(r, five, seven, scoped) {
  // Google Gemini (Antigravity) has one quota bucket shared by every Gemini
  // model, read from Google's fetchAvailableModels; the server carries it in
  // the five_hour slot. Google does not name the window, so neither do we.
  if (r.provider === "gemini") {
    const resets = five.resets_at ? countdown(five.resets_at) : (r.captured_at ? "full, no reset pending" : "—");
    return [meter({ label: "Gemini quota", value: five.pct, resets })];
  }
  if (r.provider !== "codex") {
    // A window Anthropic returned as null (`unreported`) has no reading at
    // all — Team seats publish no general weekly limit — so it gets a row with
    // no bar instead of a meter stuck at 0%. The model-scoped cap is not
    // substituted for it: it only counts that model's traffic.
    const sevenNote = scoped
      ? `no general weekly limit published · only the ${scoped.label || "model"} cap below applies`
      : "no general weekly limit published";
    return [
      five.unreported
        ? unreportedRow("5-hour window", "not published for this plan")
        : meter({ label: "5-hour window", value: five.pct, resets: countdown(five.resets_at) }),
      seven.unreported
        ? unreportedRow("7-day window", sevenNote)
        : meter({ label: "7-day window", value: seven.pct, resets: countdown(seven.resets_at) }),
      scoped ? meter({ label: `7-day ${scoped.label || "model"}`, value: scoped.pct, resets: countdown(scoped.resets_at) }) : null,
    ].filter(Boolean);
  }
  const resets = (w) => w.resets_at ? countdown(w.resets_at) : (r.captured_at ? "reset, unused since" : "—");
  const out = [];
  if (!five.absent) out.push(meter({ label: "5-hour limit", value: five.pct, resets: resets(five) }));
  if (!seven.absent) out.push(meter({ label: "Weekly limit", value: seven.pct, resets: resets(seven) }));
  return out;
}

// Selection metric row: pool share + effective score
// (weight × room_7d^1.5 × (1 + urgency)). The score shown is the one
// the pool actually weighs, so the share matches routing. When the 7-day
// urgency term is doing real work (weekly allowance unspent faster than the
// window runs out, not necessarily a reset that is close) the multiplier is
// called out, since it is what pulls a low-usage credential ahead.
function selectionRow(sel) {
  const share = sel.share_pct == null ? "—" : pct(sel.share_pct, sel.share_pct >= 10 ? 0 : 1);
  const saturated = !!sel.saturated;
  const urgency = Number(sel.urgency) || 0;
  const scoreText = sel.score == null ? null
    : `score ${sel.score.toFixed(2)}` + (urgency >= 0.05 ? ` · ×${(1 + urgency).toFixed(1)} unused weekly quota` : "");
  return el("div", { class: "sub-card__sel" + (saturated ? " sub-card__sel--sat" : "") }, [
    el("span", { class: "sub-card__sel-lbl", text: saturated ? "excluded from new sessions" : "selection share" }),
    el("span", { class: "sub-card__sel-val", text: saturated ? "0%" : share }),
    scoreText ? el("span", { class: "sub-card__sel-score", text: scoreText,
      title: "weight × room_7d^1.5 × (1 + urgency); the 5-hour window only excludes a credential at 100%, except for an account with no weekly window (Gemini), which is weighed by it: weight × room_5h; urgency = room_7d ÷ remaining share of the 7-day window − 1 (0 when on pace)" }) : null,
  ]);
}

function tsOf(v) {
  if (typeof v === "number") return v;
  const t = Date.parse(v);
  return isNaN(t) ? 0 : t / 1000;
}

// History chart — consumes the aligned-grid shape:
// {buckets:[ts...], series:[{credential_id,label,five_hour_pct:[...], ...}]}.
// One value per bucket per series, null where a credential has no snapshot;
// uPlot renders the gaps natively.
async function historyChart(wrap, win, scopedLabel) {
  let metric = "five_hour_pct";
  let requestID = 0;
  const metricOpts = [
    { value: "five_hour_pct", label: "5-hour" },
    { value: "seven_day_pct", label: "7-day" },
  ];
  if (scopedLabel) metricOpts.push({ value: "seven_day_scoped_pct", label: `7-day ${scopedLabel}` });
  const frame = chartFrame({
    eyebrow: "history",
    title: "Utilization history",
    toolbar: [segmented(metricOpts, metric, (m) => { metric = m; draw(); }, "Metric")],
  });
  frame.root.classList.add("chart--wide");
  wrap.append(frame.root);

  async function draw() {
    const request = ++requestID;
    clear(frame.plot);
    clear(frame.legendSlot);
    frame.plot.append(spinner());
    try {
      const d = await api.usageHistory(win);
      if (!frame.root.isConnected || request !== requestID) return;
      clear(frame.plot);
      const buckets = d.buckets || [];
      const seriesRaw = d.series || [];
      const hasData = buckets.length && seriesRaw.some((s) => (s[metric] || []).some((v) => v != null));
      if (!hasData) {
        frame.plot.append(emptyState("No history yet", "The poller records utilization every 10 minutes — check back after the next cycle."));
        return;
      }
      const series = seriesRaw.map((s) => ({
        label: s.label || s.credential_id,
        values: s[metric] || [],
      }));
      const ch = timeChart(frame.plot, {
        buckets, series, mode: "line", fmt: (v) => pct(v), height: 260,
        yRange: [0, 100],
      });
      markCeiling(frame.plot);
      frame.legendSlot.append(ch.legendEl);
    } catch (e) {
      if (frame.root.isConnected && request === requestID) clear(frame.plot).append(errorState(e.message, draw));
    }
  }
  draw();
}

// Selection chart — how often each credential was picked for NEW conversations,
// stacked over time. Legend labels carry each credential's total share_pct.
async function selectionChart(wrap, win) {
  const frame = chartFrame({ eyebrow: "selection", title: "New-session picks by credential" });
  frame.root.classList.add("chart--wide");
  wrap.append(frame.root);

  async function draw() {
    clear(frame.plot);
    clear(frame.legendSlot);
    frame.plot.append(spinner());
    try {
      const d = await api.statsSelection(win, 60);
      if (!frame.root.isConnected) return;
      clear(frame.plot);
      const buckets = d.buckets || [];
      const seriesRaw = d.series || [];
      const hasData = buckets.length && seriesRaw.some((s) => (s.picks || []).some((v) => v));
      if (!hasData) {
        frame.plot.append(emptyState("No picks yet", "Selection is recorded when a new conversation binds to a credential."));
        return;
      }
      const shareById = new Map((d.totals || []).map((t) => [t.credential_id, t.share_pct]));
      const series = seriesRaw.map((s) => {
        const share = shareById.get(s.credential_id);
        const base = s.label || s.credential_id;
        return {
          label: share == null ? base : `${base} · ${pct(share, share >= 10 ? 0 : 1)}`,
          values: s.picks || [],
        };
      });
      const ch = timeChart(frame.plot, { buckets, series, mode: "stack", fmt: (v) => String(v), height: 260 });
      frame.legendSlot.append(ch.legendEl);
    } catch (e) {
      if (frame.root.isConnected) clear(frame.plot).append(errorState(e.message, draw));
    }
  }
  draw();
}

// Draw a dashed 100% ceiling line + label over the plot area.
function markCeiling(container) {
  // The history scale is fixed at [0, 100], so the ceiling is the plot's top.
  container.querySelector(".u-over")?.append(el("div", { class: "ceiling", text: "100% ceiling", style: "top:0" }));
}
