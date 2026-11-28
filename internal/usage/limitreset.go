package usage

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// The rate-limit reset ("cedar_ember") calls are undocumented and sit behind
// an Anthropic experiment, so everything here tolerates missing blocks, new
// enum values and unknown fields. Nothing was verified against a live account.

// ResetStatus is the cedar_ember block of GET /api/oauth/usage: whether this
// account may spend a reset grant right now, and which grants exist.
type ResetStatus struct {
	Eligible         bool         `json:"eligible"`
	IneligibleReason string       `json:"ineligible_reason"`
	CooldownUntil    *string      `json:"cooldown_until"`
	WeeklyResetsAt   *string      `json:"weekly_resets_at"`
	Grants           []ResetGrant `json:"grants"`

	// absent marks a response without the block: the feature is off for this
	// account, which reads as unavailable with reason "unsupported".
	absent bool
}

// ResetGrant is one spendable reset. Clears lists the limit types it lifts;
// GivesBackWeekly also lifts seven_day.
type ResetGrant struct {
	ID                string   `json:"id"`
	Label             string   `json:"label"`
	ResetsTotal       int      `json:"resets_total"`
	ResetsLeft        int      `json:"resets_left"`
	StartsAt          *string  `json:"starts_at"`
	EndsAt            *string  `json:"ends_at"`
	Clears            []string `json:"clears"`
	Paused            bool     `json:"paused"`
	UsableNow         bool     `json:"usable_now"`
	Type              string   `json:"type"`
	GivesBackWeekly   bool     `json:"gives_back_weekly"`
	UnavailableReason string   `json:"unavailable_reason"`
}

// FetchResetStatus calls GET /api/oauth/usage?cedar_ember=1&skip_spend=1. A
// response without the cedar_ember block returns a status whose Pick reports
// "unsupported", not an error.
func FetchResetStatus(ctx context.Context, client *http.Client, accessToken string) (*ResetStatus, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		BaseURL+"/api/oauth/usage?cedar_ember=1&skip_spend=1", nil)
	if err != nil {
		return nil, err
	}
	setOAuthHeaders(req, accessToken)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, fmt.Errorf("rate limited (429)")
	}
	if resp.StatusCode != http.StatusOK {
		// The body is not echoed: it can reach the browser through the 502.
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	var r struct {
		CedarEmber *ResetStatus `json:"cedar_ember"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("parse response: %w", err)
	}
	if r.CedarEmber == nil {
		return &ResetStatus{absent: true}, nil
	}
	return r.CedarEmber, nil
}

// Pick returns the first grant that clears every limit in limits (for example
// {"five_hour"}), or the reason none can, in the words the UI shows.
func (s *ResetStatus) Pick(limits []string, now time.Time) (*ResetGrant, string) {
	return s.pick(limits, "", now)
}

// PickGrant is Pick restricted to one grant id, for checking that a grant the
// operator chose is still offered.
func (s *ResetStatus) PickGrant(grantID string, limits []string, now time.Time) (*ResetGrant, string) {
	return s.pick(limits, grantID, now)
}

func (s *ResetStatus) pick(limits []string, grantID string, now time.Time) (*ResetGrant, string) {
	joined := strings.Join(limits, "+")
	if s.absent {
		return nil, "unsupported"
	}
	if t, ok := parseInstant(s.CooldownUntil); ok && t.After(now) {
		return nil, "cooldown"
	}
	if !s.Eligible {
		if s.IneligibleReason != "" {
			return nil, s.IneligibleReason
		}
		return nil, "ineligible"
	}
	reason, found := "", false
	for i := range s.Grants {
		g := &s.Grants[i]
		if grantID != "" && g.ID != grantID {
			continue
		}
		found = true
		switch {
		case !g.clearsAll(limits):
			if grantID != "" {
				reason = "grant does not clear " + joined
			}
		case g.UnavailableReason != "":
			if reason == "" {
				reason = g.UnavailableReason
			}
		case !g.usable(now):
			if reason == "" {
				reason = "no resets left"
			}
		default:
			return g, ""
		}
	}
	switch {
	case grantID != "" && !found:
		reason = "grant not offered"
	case reason != "":
	case len(s.Grants) == 0:
		reason = "no resets left"
	default:
		reason = "no grant clears " + joined
	}
	return nil, reason
}

// clearsAll reports whether spending g lifts every limit. Only seven_day is
// lifted by gives_back_weekly.
func (g *ResetGrant) clearsAll(limits []string) bool {
	for _, limit := range limits {
		if slices.Contains(g.Clears, limit) || (limit == "seven_day" && g.GivesBackWeekly) {
			continue
		}
		return false
	}
	return len(limits) > 0
}

// usable mirrors the CLI's grant test: not paused, with a reset left or one
// usable right now, and not past its end.
func (g *ResetGrant) usable(now time.Time) bool {
	if g.Paused || (g.ResetsLeft <= 0 && !g.UsableNow) {
		return false
	}
	if t, ok := parseInstant(g.EndsAt); ok && !t.After(now) {
		return false
	}
	return true
}

func parseInstant(s *string) (time.Time, bool) {
	if s == nil || *s == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, *s)
	return t, err == nil
}

// ClaimResult is the answer of POST reset_rate_limits. Result is what Anthropic
// reported, or rate_limited (429) / auth_error (401/403) when the call was refused.
type ClaimResult struct {
	Result         string   `json:"result"`
	Reason         string   `json:"reason,omitempty"`
	ResetsLeft     *int     `json:"resets_left,omitempty"`
	Cleared        []string `json:"cleared,omitempty"`
	WeeklyResetsAt *string  `json:"weekly_resets_at,omitempty"`
	CooldownUntil  *string  `json:"cooldown_until,omitempty"`
}

// ClaimReset spends grantID for orgUUID. requestID is the idempotency key, reused
// when retrying a claim of unknown outcome. Transport and parse failures are
// errors; HTTP refusals are results (rate_limited, auth_error, unavailable).
func ClaimReset(ctx context.Context, client *http.Client, accessToken, orgUUID, grantID, requestID string) (*ClaimResult, error) {
	payload, err := json.Marshal(map[string]string{
		"program":    "cedar_ember",
		"grant_id":   grantID,
		"request_id": requestID,
	})
	if err != nil {
		return nil, err
	}
	endpoint := BaseURL + "/api/organizations/" + url.PathEscape(orgUUID) + "/reset_rate_limits"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	setOAuthHeaders(req, accessToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusTooManyRequests:
		return &ClaimResult{Result: "rate_limited", Reason: "HTTP 429"}, nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return &ClaimResult{Result: "auth_error", Reason: fmt.Sprintf("HTTP %d", resp.StatusCode)}, nil
	default:
		// Includes 3xx, which the client does not follow.
		return &ClaimResult{Result: "unavailable", Reason: fmt.Sprintf("HTTP %d", resp.StatusCode)}, nil
	}

	var r ClaimResult
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("parse response: %w", err)
	}
	if r.Result == "" {
		return nil, fmt.Errorf("parse response: no result")
	}
	return &r, nil
}

func setOAuthHeaders(req *http.Request, accessToken string) {
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("anthropic-beta", "oauth-2025-04-20")
}
