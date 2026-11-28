package usage

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/p4u/claude-proxy/internal/creds"
)

var resetNow = time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

// useBaseURL points BaseURL at a fake server for the rest of the test.
func useBaseURL(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	old := BaseURL
	BaseURL = srv.URL
	t.Cleanup(func() { BaseURL = old })
}

func statusFrom(t *testing.T, body string) *ResetStatus {
	t.Helper()
	var r struct {
		CedarEmber *ResetStatus `json:"cedar_ember"`
	}
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		t.Fatal(err)
	}
	if r.CedarEmber == nil {
		return &ResetStatus{absent: true}
	}
	return r.CedarEmber
}

func TestFetchResetStatusRequest(t *testing.T) {
	useBaseURL(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/oauth/usage" {
			t.Errorf("request %s %s", r.Method, r.URL.Path)
		}
		if q := r.URL.Query(); q.Get("cedar_ember") != "1" || q.Get("skip_spend") != "1" {
			t.Errorf("query %q", r.URL.RawQuery)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer tok" {
			t.Errorf("authorization %q", got)
		}
		if got := r.Header.Get("anthropic-beta"); got != "oauth-2025-04-20" {
			t.Errorf("anthropic-beta %q", got)
		}
		_, _ = io.WriteString(w, `{"cedar_ember":{"eligible":true}}`)
	})
	st, err := FetchResetStatus(context.Background(), http.DefaultClient, "tok")
	if err != nil {
		t.Fatal(err)
	}
	if !st.Eligible || st.absent {
		t.Fatalf("status %+v", st)
	}
}

func TestFetchResetStatusErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"rate limited", http.StatusTooManyRequests, ""},
		{"unauthorized", http.StatusUnauthorized, "secret-echo"},
		{"server error", http.StatusInternalServerError, "secret-echo"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useBaseURL(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			_, err := FetchResetStatus(context.Background(), http.DefaultClient, "tok")
			if err == nil {
				t.Fatal("expected error")
			}
			if strings.Contains(err.Error(), "secret-echo") {
				t.Fatalf("error echoes the upstream body: %v", err)
			}
		})
	}
}

func TestPick(t *testing.T) {
	future := resetNow.Add(time.Hour).Format(time.RFC3339)
	past := resetNow.Add(-time.Hour).Format(time.RFC3339)
	for _, tc := range []struct {
		name   string
		body   string
		limit  string
		grant  string // expected grant id, "" when none
		reason string // expected reason when grant is ""
	}{
		{
			name:  "eligible",
			body:  `{"cedar_ember":{"eligible":true,"grants":[{"id":"g1","label":"Reset","resets_left":1,"clears":["five_hour"],"type":"session"}]}}`,
			limit: "five_hour", grant: "g1",
		},
		{
			name:   "ineligible",
			body:   `{"cedar_ember":{"eligible":false,"ineligible_reason":"tier","grants":[{"id":"g1","resets_left":1,"clears":["five_hour"]}]}}`,
			limit:  "five_hour",
			reason: "tier",
		},
		{
			name:   "ineligible without reason",
			body:   `{"cedar_ember":{"eligible":false}}`,
			limit:  "five_hour",
			reason: "ineligible",
		},
		{
			name:   "absent block",
			body:   `{"five_hour":{"utilization":100}}`,
			limit:  "five_hour",
			reason: "unsupported",
		},
		{
			name:   "paused",
			body:   `{"cedar_ember":{"eligible":true,"grants":[{"id":"g1","resets_left":1,"paused":true,"clears":["five_hour"]}]}}`,
			limit:  "five_hour",
			reason: "no resets left",
		},
		{
			name:   "no resets left",
			body:   `{"cedar_ember":{"eligible":true,"grants":[{"id":"g1","resets_left":0,"clears":["five_hour"]}]}}`,
			limit:  "five_hour",
			reason: "no resets left",
		},
		{
			name:  "usable now without resets left",
			body:  `{"cedar_ember":{"eligible":true,"grants":[{"id":"g1","resets_left":0,"usable_now":true,"clears":["five_hour"]}]}}`,
			limit: "five_hour", grant: "g1",
		},
		{
			name:   "expired",
			body:   `{"cedar_ember":{"eligible":true,"grants":[{"id":"g1","resets_left":1,"ends_at":"` + past + `","clears":["five_hour"]}]}}`,
			limit:  "five_hour",
			reason: "no resets left",
		},
		{
			name:  "ends in the future",
			body:  `{"cedar_ember":{"eligible":true,"grants":[{"id":"g1","resets_left":1,"ends_at":"` + future + `","clears":["five_hour"]}]}}`,
			limit: "five_hour", grant: "g1",
		},
		{
			name:   "cooldown",
			body:   `{"cedar_ember":{"eligible":true,"cooldown_until":"` + future + `","grants":[{"id":"g1","resets_left":1,"clears":["five_hour"]}]}}`,
			limit:  "five_hour",
			reason: "cooldown",
		},
		{
			name:  "elapsed cooldown is ignored",
			body:  `{"cedar_ember":{"eligible":true,"cooldown_until":"` + past + `","grants":[{"id":"g1","resets_left":1,"clears":["five_hour"]}]}}`,
			limit: "five_hour", grant: "g1",
		},
		{
			name:   "grant not clearing the saturated window",
			body:   `{"cedar_ember":{"eligible":true,"grants":[{"id":"g1","resets_left":1,"clears":["seven_day"]}]}}`,
			limit:  "five_hour",
			reason: "no grant clears five_hour",
		},
		{
			name:  "gives back weekly clears seven_day",
			body:  `{"cedar_ember":{"eligible":true,"grants":[{"id":"g1","resets_left":1,"gives_back_weekly":true,"type":"weekly"}]}}`,
			limit: "seven_day", grant: "g1",
		},
		{
			name:   "gives back weekly does not clear five_hour",
			body:   `{"cedar_ember":{"eligible":true,"grants":[{"id":"g1","resets_left":1,"gives_back_weekly":true}]}}`,
			limit:  "five_hour",
			reason: "no grant clears five_hour",
		},
		{
			name:   "unavailable reason",
			body:   `{"cedar_ember":{"eligible":true,"grants":[{"id":"g1","resets_left":1,"clears":["five_hour"],"unavailable_reason":"blocked_seven_day"}]}}`,
			limit:  "five_hour",
			reason: "blocked_seven_day",
		},
		{
			name:  "first offered grant wins",
			body:  `{"cedar_ember":{"eligible":true,"grants":[{"id":"g1","resets_left":1,"clears":["seven_day"],"unavailable_reason":"needs_limit"},{"id":"g2","resets_left":1,"clears":["five_hour"]}]}}`,
			limit: "five_hour", grant: "g2",
		},
		{
			name:  "unknown fields and enum values tolerated",
			body:  `{"cedar_ember":{"eligible":true,"future_field":{"x":1},"grants":[{"id":"g1","resets_left":1,"clears":["seven_day_brand_new"],"type":"novel","percent_used":{"five_hour":"n/a"}}]}}`,
			limit: "seven_day_brand_new", grant: "g1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := statusFrom(t, tc.body)
			g, reason := st.Pick([]string{tc.limit}, resetNow)
			if tc.grant != "" {
				if g == nil || g.ID != tc.grant || reason != "" {
					t.Fatalf("Pick = %v, %q; want grant %q", g, reason, tc.grant)
				}
				return
			}
			if g != nil || reason != tc.reason {
				t.Fatalf("Pick = %v, %q; want reason %q", g, reason, tc.reason)
			}
		})
	}
}

func TestPickMultipleWindows(t *testing.T) {
	both := []string{"five_hour", "seven_day"}
	for _, tc := range []struct {
		name   string
		body   string
		grant  string
		reason string
	}{
		{
			name:   "five-hour grant alone does not clear seven_day",
			body:   `{"cedar_ember":{"eligible":true,"grants":[{"id":"g1","resets_left":1,"clears":["five_hour"]}]}}`,
			reason: "no grant clears five_hour+seven_day",
		},
		{
			name:  "grant clearing both",
			body:  `{"cedar_ember":{"eligible":true,"grants":[{"id":"g1","resets_left":1,"clears":["five_hour","seven_day"]}]}}`,
			grant: "g1",
		},
		{
			name:  "gives_back_weekly plus five_hour",
			body:  `{"cedar_ember":{"eligible":true,"grants":[{"id":"g1","resets_left":1,"clears":["five_hour"],"gives_back_weekly":true}]}}`,
			grant: "g1",
		},
		{
			name:   "gives_back_weekly alone does not clear five_hour",
			body:   `{"cedar_ember":{"eligible":true,"grants":[{"id":"g1","resets_left":1,"gives_back_weekly":true}]}}`,
			reason: "no grant clears five_hour+seven_day",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, reason := statusFrom(t, tc.body).Pick(both, resetNow)
			if tc.grant != "" {
				if g == nil || g.ID != tc.grant || reason != "" {
					t.Fatalf("Pick = %v, %q", g, reason)
				}
				return
			}
			if g != nil || reason != tc.reason {
				t.Fatalf("Pick = %v, %q; want %q", g, reason, tc.reason)
			}
		})
	}
}

func TestPickGrant(t *testing.T) {
	st := statusFrom(t, `{"cedar_ember":{"eligible":true,"grants":[
		{"id":"g1","resets_left":1,"clears":["five_hour"]},
		{"id":"g2","resets_left":1,"clears":["seven_day"]}]}}`)
	if g, reason := st.PickGrant("g1", []string{"five_hour"}, resetNow); g == nil || reason != "" {
		t.Fatalf("g1: %v %q", g, reason)
	}
	if g, reason := st.PickGrant("g2", []string{"five_hour"}, resetNow); g != nil || reason != "grant does not clear five_hour" {
		t.Fatalf("g2: %v %q", g, reason)
	}
	if g, reason := st.PickGrant("g3", []string{"five_hour"}, resetNow); g != nil || reason != "grant not offered" {
		t.Fatalf("g3: %v %q", g, reason)
	}
}

func TestClaimReset(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		result string
		reason string
	}{
		{name: "reset", status: 200, body: `{"result":"reset","resets_left":0,"cleared":["five_hour"],"weekly_resets_at":"2026-12-01T00:00:00Z"}`, result: "reset"},
		{name: "already used", status: 200, body: `{"result":"already_used","reason":"dup"}`, result: "already_used", reason: "dup"},
		{name: "not limited", status: 200, body: `{"result":"not_limited"}`, result: "not_limited"},
		{name: "cooldown", status: 200, body: `{"result":"cooldown","cooldown_until":"2026-11-28T13:00:00Z"}`, result: "cooldown"},
		{name: "ineligible", status: 200, body: `{"result":"ineligible","reason":"seat"}`, result: "ineligible", reason: "seat"},
		{name: "unavailable", status: 200, body: `{"result":"unavailable"}`, result: "unavailable"},
		{name: "unknown result passes through", status: 200, body: `{"result":"something_new"}`, result: "something_new"},
		{name: "rate limited", status: 429, result: "rate_limited", reason: "HTTP 429"},
		{name: "unauthorized", status: 401, result: "auth_error", reason: "HTTP 401"},
		{name: "forbidden", status: 403, result: "auth_error", reason: "HTTP 403"},
		{name: "server error", status: 503, result: "unavailable", reason: "HTTP 503"},
		{name: "redirect not followed", status: 302, result: "unavailable", reason: "HTTP 302"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useBaseURL(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/api/organizations/org-1/reset_rate_limits" {
					t.Errorf("request %s %s", r.Method, r.URL.Path)
				}
				if got := r.Header.Get("Authorization"); got != "Bearer tok" {
					t.Errorf("authorization %q", got)
				}
				if got := r.Header.Get("Content-Type"); got != "application/json" {
					t.Errorf("content-type %q", got)
				}
				raw, _ := io.ReadAll(r.Body)
				var body map[string]string
				if err := json.Unmarshal(raw, &body); err != nil {
					t.Fatalf("body %q: %v", raw, err)
				}
				want := map[string]string{"program": "cedar_ember", "grant_id": "g1", "request_id": "req-1"}
				for k, v := range want {
					if body[k] != v {
						t.Errorf("body[%s] = %q, want %q (body %s)", k, body[k], v, raw)
					}
				}
				if len(body) != len(want) {
					t.Errorf("body has extra keys: %s", raw)
				}
				w.WriteHeader(tc.status)
				if tc.body != "" {
					_, _ = io.WriteString(w, tc.body)
				}
			})
			res, err := ClaimReset(context.Background(), &http.Client{CheckRedirect: creds.RefuseRedirects},
				"tok", "org-1", "g1", "req-1")
			if err != nil {
				t.Fatal(err)
			}
			if res.Result != tc.result || res.Reason != tc.reason {
				t.Fatalf("result %+v, want %q / %q", res, tc.result, tc.reason)
			}
		})
	}
}

func TestClaimResetErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"no result field", `{}`},
		{"not json", `<html>`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useBaseURL(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, tc.body) })
			if _, err := ClaimReset(context.Background(), http.DefaultClient, "tok", "org", "g1", "r"); err == nil {
				t.Fatal("expected error")
			}
		})
	}
	// A transport failure is an error, not a result.
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	base := srv.URL
	srv.Close()
	old := BaseURL
	BaseURL = base
	t.Cleanup(func() { BaseURL = old })
	if _, err := ClaimReset(context.Background(), http.DefaultClient, "tok", "org", "g1", "r"); err == nil || !strings.Contains(err.Error(), "request") {
		t.Fatalf("transport error = %v", err)
	}
}
