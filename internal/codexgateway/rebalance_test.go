package codexgateway

import (
	"math"
	"testing"
	"time"

	"github.com/p4u/claude-proxy/internal/pool"
)

func TestParseCodexQuotaMapsByWindowMinutes(t *testing.T) {
	// prolite plan: primary is the 7-day window, secondary is zero.
	prolite := rawQuotaBlob{
		ObservedAt: "2026-09-05T04:31:21.399327709+08:00",
		Signals: map[string]string{
			"X-Codex-Primary-Used-Percent":     "7",
			"X-Codex-Primary-Window-Minutes":   "10080",
			"X-Codex-Primary-Reset-At":         "1789082556",
			"X-Codex-Secondary-Used-Percent":   "0",
			"X-Codex-Secondary-Window-Minutes": "0",
			"X-Codex-Plan-Type":                "prolite",
		},
	}
	q := parseCodexQuota(prolite)
	if q.PlanType != "prolite" {
		t.Fatalf("plan type: got %q", q.PlanType)
	}
	if q.SevenDayPct != 7 || q.SevenDayResets != 1789082556 {
		t.Fatalf("primary 10080min should map to seven-day; got pct=%v resets=%v", q.SevenDayPct, q.SevenDayResets)
	}
	if q.FiveHourPct != 0 || q.FiveHourResets != 0 {
		t.Fatalf("no 5h data → zero; got pct=%v resets=%v", q.FiveHourPct, q.FiveHourResets)
	}

	// team plan: primary is 5h, secondary is 7d.
	team := rawQuotaBlob{
		Signals: map[string]string{
			"X-Codex-Primary-Used-Percent":     "12",
			"X-Codex-Primary-Window-Minutes":   "300",
			"X-Codex-Primary-Reset-At":         "1788569818",
			"X-Codex-Secondary-Used-Percent":   "3",
			"X-Codex-Secondary-Window-Minutes": "10080",
			"X-Codex-Secondary-Reset-At":       "1789156618",
			"X-Codex-Plan-Type":                "team",
		},
	}
	q2 := parseCodexQuota(team)
	if q2.FiveHourPct != 12 || q2.FiveHourResets != 1788569818 {
		t.Fatalf("primary 300min should map to 5h; got pct=%v resets=%v", q2.FiveHourPct, q2.FiveHourResets)
	}
	if q2.SevenDayPct != 3 || q2.SevenDayResets != 1789156618 {
		t.Fatalf("secondary 10080min should map to 7d; got pct=%v resets=%v", q2.SevenDayPct, q2.SevenDayResets)
	}

	if q.HasFiveHour || !q.HasSevenDay {
		t.Fatalf("prolite publishes only the weekly window; got 5h=%v 7d=%v", q.HasFiveHour, q.HasSevenDay)
	}
	if !q2.HasFiveHour || !q2.HasSevenDay {
		t.Fatalf("team publishes both windows; got 5h=%v 7d=%v", q2.HasFiveHour, q2.HasSevenDay)
	}

	if empty := parseCodexQuota(rawQuotaBlob{}); empty.HasSignals {
		t.Fatal("empty signals must be marked HasSignals=false")
	}
}

// Live shape from CLIProxyAPI v7.2.149: the top-level quota block is
// `{"signals":{}}` and the real headers sit under model_quotas keyed by model.
func TestLatestQuotaFallsBackToNewestModelBlock(t *testing.T) {
	file := rawAccount{
		RawQuota: rawQuotaBlob{Signals: map[string]string{}},
		ModelQuotas: map[string]rawQuotaBlob{
			"gpt-5.6-luna": {
				ObservedAt: "2026-09-05T04:31:21.399327709+08:00",
				Signals:    map[string]string{"X-Codex-Primary-Used-Percent": "7", "X-Codex-Primary-Window-Minutes": "10080"},
			},
			"gpt-5.3-codex": {
				ObservedAt: "2026-09-05T02:00:00+08:00",
				Signals:    map[string]string{"X-Codex-Primary-Used-Percent": "3", "X-Codex-Primary-Window-Minutes": "10080"},
			},
			"stale": {ObservedAt: "2026-09-06T00:00:00Z"},
		},
	}
	q := parseCodexQuota(latestQuota(file))
	if !q.HasSignals || q.SevenDayPct != 7 {
		t.Fatalf("expected newest model block (7%%), got %+v", q)
	}
	if none := latestQuota(rawAccount{}); none.Signals != nil {
		t.Fatalf("no blocks → empty, got %+v", none)
	}
	// Top-level wins when present.
	file.RawQuota.Signals = map[string]string{"X-Codex-Primary-Used-Percent": "42", "X-Codex-Primary-Window-Minutes": "10080"}
	if q := parseCodexQuota(latestQuota(file)); q.SevenDayPct != 42 {
		t.Fatalf("top-level quota must take precedence, got %+v", q)
	}
}

func TestEffectiveWeightsScalesByScore(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	accounts := []Account{
		// Fresh 5h+7d, weight 1 → score 1
		{Name: "A", Quota: CodexQuota{HasSignals: true, HasFiveHour: true, HasSevenDay: true}},
		// 5h nearly fresh, 7d half used: scored on the 7-day window alone
		{Name: "B", Quota: CodexQuota{HasSignals: true, HasFiveHour: true, HasSevenDay: true, FiveHourPct: 10, SevenDayPct: 50}},
		// Fully saturated → floor 1
		{Name: "C", Quota: CodexQuota{HasSignals: true, HasFiveHour: true, HasSevenDay: true, FiveHourPct: 100, SevenDayPct: 100}},
		// Disabled → skipped
		{Name: "D", Disabled: true},
	}
	base := map[string]int64{"A": 1, "B": 1, "C": 1}
	got := EffectiveWeights(accounts, base, now)

	if _, ok := got["D"]; ok {
		t.Fatal("disabled accounts must be omitted")
	}
	if got["A"] != effectiveWeightMax {
		t.Fatalf("A should get max weight; got %d", got["A"])
	}
	if want := int64(math.Round(effectiveWeightMax * math.Pow(0.5, pool.SevenDayExp))); got["B"] != want {
		t.Fatalf("B should be scored on its 7-day window; got %d, want %d", got["B"], want)
	}
	if got["C"] != 1 {
		t.Fatalf("saturated C should floor to 1; got %d", got["C"])
	}
}

func TestEffectiveWeightsUsesBaseWeightInScore(t *testing.T) {
	// Identical quota; base 1 vs 5. Base enters pool.Score linearly, so the
	// integer ratio must be 1:5 (± one from rounding).
	now := time.Unix(1_700_000_000, 0)
	q := CodexQuota{HasSignals: true, HasFiveHour: true, HasSevenDay: true, FiveHourPct: 20, SevenDayPct: 20}
	accounts := []Account{{Name: "small", Quota: q}, {Name: "big", Quota: q}}
	base := map[string]int64{"small": 1, "big": 5}
	got := EffectiveWeights(accounts, base, now)
	if got["big"] != effectiveWeightMax {
		t.Fatalf("higher base should win max; got big=%d", got["big"])
	}
	want := int64(effectiveWeightMax / 5)
	if got["small"] != want && got["small"] != want+1 {
		t.Fatalf("small should be ~1/5 of big; got small=%d big=%d", got["small"], got["big"])
	}
}

// Gemini reports one quota bucket, which parseGeminiQuota maps onto the
// 5-hour slot; it has no 7-day window. An account without a weekly window
// must be weighed by the window it does publish: from 7249548 (2026-11-16)
// the score read only the 7-day one, so every Gemini account scored its base
// weight and a spent account kept its full share.
func TestAccountScoreWeighsFiveHourWithoutWeeklyWindow(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	for _, c := range []struct {
		pct  float64
		want float64
	}{{0, 5}, {40, 3}, {100, 0}} {
		q := CodexQuota{HasSignals: true, HasFiveHour: true, FiveHourPct: c.pct, FiveHourResets: now.Unix() + 3600}
		if got := AccountScore(5, q, now); math.Abs(got-c.want) > 1e-9 {
			t.Errorf("5-hour-only quota at %.0f%%: score %v, want %v", c.pct, got, c.want)
		}
	}
}

func TestEffectiveWeightsFollowsQuotaWithoutWeeklyWindow(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	quota := func(pct float64) CodexQuota {
		return CodexQuota{HasSignals: true, HasFiveHour: true, FiveHourPct: pct, FiveHourResets: now.Unix() + 3600}
	}
	accounts := []Account{
		{Name: "fresh", Quota: quota(10)},
		{Name: "low", Quota: quota(90)},
		{Name: "spent", Quota: quota(100)},
	}
	got := EffectiveWeights(accounts, map[string]int64{"fresh": 1, "low": 1, "spent": 1}, now)
	if got["fresh"] != effectiveWeightMax {
		t.Fatalf("fresh should get max weight; got %d", got["fresh"])
	}
	if want := int64(math.Round(effectiveWeightMax * 0.1 / 0.9)); got["low"] != want {
		t.Fatalf("low should get about a ninth of fresh; got %d, want %d", got["low"], want)
	}
	if got["spent"] != 1 {
		t.Fatalf("spent should floor to 1; got %d", got["spent"])
	}
}

// A plan that publishes a weekly window is scored on that window alone: its
// exponent, the weekly urgency, and no share for a busy 5-hour window below
// the ceiling.
func TestAccountScoreWeighsWeeklyWindowWhenPublished(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	q := CodexQuota{
		HasSignals: true, HasFiveHour: true, HasSevenDay: true,
		FiveHourPct: 90, FiveHourResets: now.Unix() + 3600,
		SevenDayPct: 50, SevenDayResets: now.Unix() + 36*3600,
	}
	want := pool.EffectiveScore(5, 50, q.SevenDayResets, now)
	if got := AccountScore(5, q, now); math.Abs(got-want) > 1e-9 {
		t.Fatalf("score %v, want the weekly effective score %v", got, want)
	}
	if want <= 5*math.Pow(0.5, pool.SevenDayExp) {
		t.Fatal("the weekly window must be close enough to its reset for urgency to add to the score")
	}
}

// The 5-hour window is a ceiling here as in the pool: an account at 100% of
// it scores 0 whatever room its weekly window has, so EffectiveWeights floors
// it to 1 instead of giving it a full share.
func TestAccountScoreFloorsASaturatedFiveHourWindow(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	saturated := CodexQuota{
		HasSignals: true, HasFiveHour: true, HasSevenDay: true,
		FiveHourPct: 100, FiveHourResets: now.Unix() + 3600,
		SevenDayPct: 20, SevenDayResets: now.Unix() + 48*3600,
	}
	if got := AccountScore(5, saturated, now); got != 0 {
		t.Fatalf("account at 100%% of its 5-hour window: score %v, want 0", got)
	}
	got := EffectiveWeights([]Account{{Name: "saturated", Quota: saturated}, {Name: "fresh"}}, nil, now)
	if got["saturated"] != 1 || got["fresh"] != effectiveWeightMax {
		t.Fatalf("saturated should floor to 1 next to a fresh account; got %v", got)
	}
}

// The sidecar leaves Unavailable set after its cooldown ends, until the
// account next serves a request. Production case: three accounts hit one
// transient 401 on 2026-09-26 with a 30-minute retry window; three days later
// they were still Unavailable, the loop never pushed them a weight, and so
// nothing ever routed the request that would have cleared the flag.
func TestBlockedAtFollowsSidecarCooldown(t *testing.T) {
	now := time.Date(2026, 9, 29, 13, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		acc  Account
		want bool
	}{
		{"healthy", Account{}, false},
		{"disabled", Account{Disabled: true}, true},
		{"cooldown pending", Account{Unavailable: true, NextRetryAfter: "2026-09-29T21:30:00+08:00"}, true},
		{"cooldown elapsed", Account{Unavailable: true, NextRetryAfter: "2026-09-26T07:22:37.312949958+08:00"}, false},
		{"unavailable without retry time", Account{Unavailable: true}, true},
		{"unparseable retry time", Account{Unavailable: true, NextRetryAfter: "soon"}, true},
	}
	for _, c := range cases {
		if got := c.acc.BlockedAt(now); got != c.want {
			t.Errorf("%s: BlockedAt = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestEffectiveWeightsIncludesAccountsPastCooldown(t *testing.T) {
	now := time.Date(2026, 9, 29, 13, 0, 0, 0, time.UTC)
	accounts := []Account{
		{Name: "fresh"},
		{Name: "stale", Unavailable: true, NextRetryAfter: "2026-09-26T07:22:37+08:00"},
		{Name: "cooling", Unavailable: true, NextRetryAfter: "2026-09-29T22:00:00+08:00"},
	}
	got := EffectiveWeights(accounts, map[string]int64{"fresh": 1, "stale": 1, "cooling": 1}, now)
	if got["stale"] != effectiveWeightMax {
		t.Errorf("account past its cooldown must be weighted like a healthy one; got %d", got["stale"])
	}
	if _, ok := got["cooling"]; ok {
		t.Error("account still in cooldown must be omitted")
	}
}

// Signals only refresh when an account serves a request. Production case: the
// team accounts last ran on 2026-09-26, so on 2026-09-29 their 5h reset was
// days in the past (the UI showed "resetting…") and elboletaire still carried
// 71% of a weekly window that had reset on 2026-09-26, depressing its weight.
func TestQuotaCurrentRollsOverElapsedWindows(t *testing.T) {
	now := time.Date(2026, 9, 29, 13, 0, 0, 0, time.UTC)
	stale := CodexQuota{
		HasSignals: true, HasFiveHour: true, HasSevenDay: true, PlanType: "team",
		FiveHourPct: 40, FiveHourResets: 1790394751, // 2026-09-26
		SevenDayPct: 71, SevenDayResets: 1790420920, // 2026-09-26
	}
	got := stale.Current(now)
	if got.FiveHourPct != 0 || got.FiveHourResets != 0 || got.SevenDayPct != 0 || got.SevenDayResets != 0 {
		t.Fatalf("elapsed windows must roll over to 0%% / unknown reset; got %+v", got)
	}
	if !got.HasFiveHour || !got.HasSevenDay || !got.HasSignals || got.PlanType != "team" {
		t.Fatalf("rollover must keep which windows the plan has; got %+v", got)
	}

	live := CodexQuota{FiveHourPct: 40, FiveHourResets: now.Add(time.Hour).Unix(), SevenDayPct: 71, SevenDayResets: now.Add(48 * time.Hour).Unix()}
	if live.Current(now) != live {
		t.Fatal("windows that have not reset yet must be left untouched")
	}

	if AccountScore(1, stale, now) != AccountScore(1, CodexQuota{}, now) {
		t.Error("score must not penalise usage from a window that has already reset")
	}
}
