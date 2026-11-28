package webui

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/p4u/claude-proxy/internal/codexgateway"
	"github.com/p4u/claude-proxy/internal/creds"
	"github.com/p4u/claude-proxy/internal/ingest"
	"github.com/p4u/claude-proxy/internal/provider"
	"github.com/p4u/claude-proxy/internal/store"
)

type credView struct {
	ID               string `json:"id"`
	Label            string `json:"label,omitempty"`
	SubscriptionType string `json:"subscription_type,omitempty"`
	RateLimitTier    string `json:"rate_limit_tier,omitempty"`
	Provider         string `json:"provider"`
	// HasUsageAPI is false for providers that publish no utilization endpoint.
	// The dashboard uses it to render "—" rather than 0%, which would otherwise
	// read as "completely idle" for a credential we simply cannot measure.
	HasUsageAPI bool `json:"has_usage_api"`
	// Endpoint is the resolved base URL this credential talks to, and
	// EndpointName the matching preset name ("" when it is a custom URL).
	// Editable for API-key providers; OAuth credentials have a fixed endpoint.
	Endpoint     string `json:"endpoint,omitempty"`
	EndpointName string `json:"endpoint_name,omitempty"`
	Editable     bool   `json:"endpoint_editable"`
	// Models is the credential's own catalogue, populated for custom hosts,
	// which declare their models rather than publishing a /v1/models.
	Models []creds.Model `json:"models,omitempty"`
	Status string        `json:"status"`
	// StatusReason and StatusSince (RFC3339) are set only while suspended.
	StatusReason        string `json:"status_reason,omitempty"`
	StatusSince         string `json:"status_since,omitempty"`
	ExpiresAt           string `json:"expires_at"`
	RetryAfter          string `json:"retry_after,omitempty"`
	LastSuccessAt       string `json:"last_success_at,omitempty"`
	Last429At           string `json:"last_429_at,omitempty"`
	LastRequestAt       string `json:"last_request_at,omitempty"`
	RequestCount        int64  `json:"request_count"`
	SuccessCount        int64  `json:"success_count"`
	ErrorCount          int64  `json:"error_count"`
	Weight              int    `json:"weight"`
	ActiveConversations int    `json:"active_conversations"`

	// LoginEndsAt (creds.LoginEndsAt) and RefreshDeadlineAt, RFC3339 UTC, are
	// present only when the login's deadline is known.
	LoginEndsAt       string `json:"login_ends_at,omitempty"`
	RefreshDeadlineAt string `json:"refresh_deadline_at,omitempty"`
}

// handleCredentials routes /credentials and /credentials/{id}/{action}. `rest`
// is the path after "/credentials" (e.g. "", "/cred_x/disable", "/cred_x").
func (s *Server) handleCredentials(w http.ResponseWriter, r *http.Request, rest string) {
	switch {
	case rest == "" && r.Method == http.MethodGet:
		s.listCreds(w, r)
	case rest == "" && r.Method == http.MethodPost:
		s.importCred(w, r)
	case rest == "/keys" && r.Method == http.MethodPost:
		s.addKeyCred(w, r)
	case rest == "/endpoints" && r.Method == http.MethodGet:
		s.listEndpoints(w, r)
	case rest == "/probe" && r.Method == http.MethodPost:
		s.probeCustom(w, r)
	case rest == "/custom" && r.Method == http.MethodPost:
		s.addCustomCred(w, r)
	case strings.HasPrefix(rest, "/oauth/"):
		s.handleClaudeLogin(w, r, strings.TrimPrefix(rest, "/oauth"))
	default:
		// /{id} or /{id}/{action}
		trimmed := strings.TrimPrefix(rest, "/")
		id, action, _ := strings.Cut(trimmed, "/")
		if id == "" {
			writeErr(w, http.StatusNotFound, "not found")
			return
		}
		s.credAction(w, r, id, action)
	}
}

func (s *Server) credAction(w http.ResponseWriter, r *http.Request, id, action string) {
	if codexgateway.IsGatewayCredential(id) {
		writeErr(w, http.StatusConflict, "sidecar gateways (OpenAI Codex, Google Gemini) are managed through their accounts panels")
		return
	}
	ctx := r.Context()
	switch {
	case action == "disable" && r.Method == http.MethodPost:
		if err := creds.SetStatus(ctx, s.db, id, creds.StatusDisabled); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, map[string]any{"ok": true, "id": id})
	case action == "enable" && r.Method == http.MethodPost:
		if err := creds.SetStatus(ctx, s.db, id, creds.StatusActive); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, map[string]any{"ok": true, "id": id})
	case action == "refresh" && r.Method == http.MethodPost:
		// Not forced: refreshing a working long-lived token would replace it
		// with an 8-hour one for good, so only a token near expiry (or a
		// revoked login) reaches the token endpoint.
		c, refreshed, err := s.refresher.Refresh(ctx, id)
		if err != nil {
			writeErr(w, http.StatusBadGateway, err.Error())
			return
		}
		writeJSON(w, map[string]any{
			"ok": true, "id": id, "refreshed": refreshed,
			"expires_at": c.ExpiresAt.UTC().Format(time.RFC3339),
		})
	case action == "endpoint" && r.Method == http.MethodPost:
		var body struct {
			Endpoint string `json:"endpoint"`
		}
		if err := decodeJSON(w, r, &body); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		c, err := ingest.UpdateKeyEndpoint(ctx, s.db, id, body.Endpoint)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, map[string]any{
			"ok": true, "id": c.ID, "status": string(c.Status),
			"endpoint": provider.ResolveBaseURL(c.Provider, c.BaseURL),
		})
	case action == "models" && r.Method == http.MethodPost:
		s.setCustomModels(w, r, id)
	case action == "weight" && r.Method == http.MethodPost:
		var body struct {
			Weight int `json:"weight"`
		}
		if err := decodeJSON(w, r, &body); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := creds.SetWeight(ctx, s.db, id, body.Weight); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, map[string]any{"ok": true, "id": id, "weight": body.Weight})
	case action == "tier" && r.Method == http.MethodPost:
		s.setCredentialTier(w, r, id)
	case action == "settings" && r.Method == http.MethodPost:
		var body struct {
			Label  string `json:"label"`
			Weight int    `json:"weight"`
		}
		if err := decodeJSON(w, r, &body); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		body.Label = strings.TrimSpace(body.Label)
		if utf8.RuneCountInString(body.Label) > 200 {
			writeErr(w, http.StatusBadRequest, "label must be 200 characters or fewer")
			return
		}
		if body.Weight < 1 {
			writeErr(w, http.StatusBadRequest, "weight must be >= 1")
			return
		}
		if err := setCredSettings(ctx, s.db, id, body.Label, body.Weight); err != nil {
			if errors.Is(err, creds.ErrNotFound) {
				writeErr(w, http.StatusNotFound, err.Error())
				return
			}
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, map[string]any{"ok": true, "id": id, "label": body.Label, "weight": body.Weight})
	case action == "tokens" && r.Method == http.MethodPut:
		var body struct {
			CredentialsJSON string `json:"credentials_json"`
		}
		if err := decodeJSON(w, r, &body); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		// Verifying may rotate the file's single-use refresh token, so once it
		// starts a browser disconnect must not discard its result.
		c, err := ingest.UpdateFromJSON(context.WithoutCancel(ctx), s.db, id, []byte(body.CredentialsJSON))
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, map[string]any{"ok": true, "id": c.ID, "status": string(c.Status)})
	case action == "" && r.Method == http.MethodDelete:
		if err := creds.Delete(ctx, s.db, id); err != nil {
			if errors.Is(err, creds.ErrNotFound) {
				writeErr(w, http.StatusNotFound, err.Error())
				return
			}
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, map[string]any{"ok": true, "id": id})
	default:
		writeErr(w, http.StatusNotFound, "not found")
	}
}

// setCustomModels replaces a custom host's declared model list wholesale. The
// host is not re-probed: the operator is correcting what the probe found (or
// could not), so the submitted list is taken as the truth. The same id on
// several credentials is allowed, since that is how hosts are pooled; only a
// repeat within one list is refused.
func (s *Server) setCustomModels(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()
	var body struct {
		Models []creds.Model `json:"models"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	c, err := creds.Get(ctx, s.db, id)
	if err != nil {
		if errors.Is(err, creds.ErrNotFound) {
			writeErr(w, http.StatusNotFound, err.Error())
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if c.Provider != provider.Custom && c.Provider != provider.CustomOpenAI {
		writeErr(w, http.StatusBadRequest, "provider "+string(c.Provider)+" has no editable model list")
		return
	}
	models, err := validateCustomModels(c.Provider, body.Models)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := creds.SetModels(ctx, s.db, id, models); err != nil {
		if errors.Is(err, creds.ErrNotFound) {
			writeErr(w, http.StatusNotFound, err.Error())
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	c, err = creds.Get(ctx, s.db, id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": true, "id": id, "models": c.Models})
}

// validateCustomModels normalises and checks a submitted model list. An id may
// not carry the provider's advertised prefix or a trailing "[1m]": AdvertisedID
// leaves an already-prefixed id alone, so the first would be advertised bare
// and read as an Anthropic (or Codex) model while routing to this host, and
// matchCustomModel strips the second when it routes, so a declared name with
// it could never match. Zero context_window / max_output mean "unknown" and
// are kept as such.
func validateCustomModels(p provider.ID, in []creds.Model) ([]creds.Model, error) {
	if len(in) == 0 {
		return nil, errors.New("at least one model is required")
	}
	prefix := strings.ToLower(provider.Get(p).AdvertisePrefix)
	seen := make(map[string]bool, len(in))
	out := make([]creds.Model, 0, len(in))
	for _, m := range in {
		m.ID = strings.TrimSpace(m.ID)
		m.DisplayName = strings.TrimSpace(m.DisplayName)
		if m.ID == "" {
			return nil, errors.New("model id must not be blank")
		}
		low := strings.ToLower(m.ID)
		if seen[low] {
			return nil, errors.New("duplicate model id " + m.ID)
		}
		seen[low] = true
		if strings.HasSuffix(low, "[1m]") {
			return nil, errors.New("model id " + m.ID + " must not end in [1m]")
		}
		if prefix != "" && strings.HasPrefix(low, prefix) {
			return nil, errors.New("model id " + m.ID + " must not start with " + prefix)
		}
		if m.ContextWindow < 0 || m.MaxOutput < 0 {
			return nil, errors.New("context_window and max_output must not be negative")
		}
		out = append(out, m)
	}
	return out, nil
}

func (s *Server) listCreds(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	list, err := creds.List(ctx, s.db)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]credView, 0, len(list))
	for _, c := range list {
		// The sidecar gateway credentials (Codex, Gemini) are internal hops to
		// CLIProxyAPI, not an owner's subscription. Exposing it here makes it look like an account
		// whose tokens can be edited or deleted. Real Codex accounts are listed
		// by /api/codex/accounts and managed through their OAuth controls.
		if codexgateway.IsGatewayCredential(c.ID) {
			continue
		}
		v := credView{
			ID: c.ID, Label: c.Label,
			SubscriptionType: c.SubscriptionType,
			RateLimitTier:    c.RateLimitTier,
			Provider:         string(provider.Get(c.Provider).ID),
			HasUsageAPI:      provider.Get(c.Provider).PollsUsage,
			Endpoint:         provider.ResolveBaseURL(c.Provider, c.BaseURL),
			EndpointName:     provider.EndpointName(c.Provider, c.BaseURL),
			// OAuth credentials have a fixed endpoint; key-based ones can be
			// moved between clusters.
			Editable:     !provider.Get(c.Provider).Refreshable,
			Models:       c.Models,
			Status:       string(c.Status),
			ExpiresAt:    c.ExpiresAt.Format(time.RFC3339),
			RequestCount: c.RequestCount,
			SuccessCount: c.SuccessCount,
			ErrorCount:   c.ErrorCount,
			Weight:       c.Weight,
		}
		if c.LastRequestAt != nil {
			v.LastRequestAt = c.LastRequestAt.Format(time.RFC3339)
		}
		if t, ok := c.LoginEndsAt(); ok {
			v.LoginEndsAt = t.UTC().Format(time.RFC3339)
		}
		if !c.RefreshExpiresAt.IsZero() {
			v.RefreshDeadlineAt = c.RefreshExpiresAt.UTC().Format(time.RFC3339)
		}
		if c.RetryAfter != nil {
			v.RetryAfter = c.RetryAfter.Format(time.RFC3339)
		}
		if c.LastSuccessAt != nil {
			v.LastSuccessAt = c.LastSuccessAt.Format(time.RFC3339)
		}
		if c.Last429At != nil {
			v.Last429At = c.Last429At.Format(time.RFC3339)
		}
		if c.Status == creds.StatusSuspended {
			v.StatusReason = c.StatusReason
			if !c.StatusSince.IsZero() {
				v.StatusSince = c.StatusSince.UTC().Format(time.RFC3339)
			}
		}
		var n int
		_ = s.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM conversations WHERE credential_id=? AND status='active'`, c.ID).Scan(&n)
		v.ActiveConversations = n
		out = append(out, v)
	}
	writeJSON(w, out)
}

func (s *Server) importCred(w http.ResponseWriter, r *http.Request) {
	var body struct {
		CredentialsJSON string `json:"credentials_json"`
		Label           string `json:"label"`
		Weight          int    `json:"weight"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// Verifying may rotate the file's single-use refresh token, so once it
	// starts a browser disconnect must not discard its result.
	c, err := ingest.ImportFromJSON(context.WithoutCancel(r.Context()), s.db, []byte(body.CredentialsJSON), body.Label, body.Weight)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, map[string]any{
		"ok": true, "id": c.ID, "label": c.Label,
		"subscription_type": c.SubscriptionType, "weight": c.Weight,
	})
}

// addKeyCred adds a static API-key credential (POST /api/credentials/keys).
// Separate from importCred because the two carry different payloads and
// different verification: an OAuth import is proven alive by refreshing it, a
// key by calling the provider's /v1/models.
func (s *Server) addKeyCred(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Provider string `json:"provider"`
		APIKey   string `json:"api_key"`
		Label    string `json:"label"`
		Plan     string `json:"plan"`
		Endpoint string `json:"endpoint"`
		Weight   int    `json:"weight"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	c, err := ingest.ImportKey(r.Context(), s.db,
		provider.ID(body.Provider), body.Label, body.Plan, body.APIKey, body.Endpoint, body.Weight)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, map[string]any{
		"ok": true, "id": c.ID, "label": c.Label,
		"provider": string(c.Provider), "weight": c.Weight,
	})
}

// probeCustom interrogates a candidate host without storing anything, so the
// modal can show what was found and let the operator correct it before saving.
func (s *Server) probeCustom(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Provider string `json:"provider"`
		BaseURL  string `json:"base_url"`
		APIKey   string `json:"api_key"`
		Model    string `json:"model"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	switch provider.ID(body.Provider) {
	case "", provider.Custom:
		writeJSON(w, ingest.ProbeCustomHost(r.Context(), body.BaseURL, body.APIKey, body.Model))
	case provider.CustomOpenAI:
		writeJSON(w, ingest.ProbeCustomOpenAIHost(r.Context(), body.BaseURL, body.APIKey, body.Model))
	default:
		writeErr(w, http.StatusBadRequest, "provider must be custom or custom_openai")
	}
}

// addCustomCred stores a custom Anthropic- or OpenAI-compatible host. The host
// is probed again rather than trusting the modal's earlier probe: the operator may
// have edited the URL or key since, and storing an unusable host is the failure
// this check exists to prevent.
func (s *Server) addCustomCred(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Provider string        `json:"provider"`
		Label    string        `json:"label"`
		BaseURL  string        `json:"base_url"`
		APIKey   string        `json:"api_key"`
		Models   []creds.Model `json:"models"`
		Weight   int           `json:"weight"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var c *creds.Credential
	var probe ingest.Probe
	var err error
	switch provider.ID(body.Provider) {
	case "", provider.Custom:
		c, probe, err = ingest.ImportCustomHost(r.Context(), s.db,
			body.Label, body.BaseURL, body.APIKey, body.Models, body.Weight)
	case provider.CustomOpenAI:
		c, probe, err = ingest.ImportCustomOpenAIHost(r.Context(), s.db,
			body.Label, body.BaseURL, body.APIKey, body.Models, body.Weight)
	default:
		writeErr(w, http.StatusBadRequest, "provider must be custom or custom_openai")
		return
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, map[string]any{
		"ok": true, "id": c.ID, "label": c.Label,
		"provider": string(c.Provider), "base_url": c.BaseURL, "models": c.Models, "probe": probe,
	})
}

// listEndpoints serves the endpoint presets per provider, so the UI does not
// keep its own copy of the registry and drift from it.
func (s *Server) listEndpoints(w http.ResponseWriter, _ *http.Request) {
	out := map[string]any{}
	for _, p := range provider.All() {
		if p.Refreshable || len(p.Endpoints) == 0 {
			continue
		}
		eps := make([]map[string]string, 0, len(p.Endpoints))
		for _, e := range p.Endpoints {
			eps = append(eps, map[string]string{"name": e.Name, "desc": e.Desc, "url": e.URL})
		}
		out[string(p.ID)] = map[string]any{"name": p.Name, "default": p.BaseURL, "endpoints": eps}
	}
	writeJSON(w, out)
}

// setCredSettings atomically updates a credential's display label and selection
// weight. label may be empty (clearing any previous label); weight must be >= 1.
func setCredSettings(ctx context.Context, db *store.DB, id, label string, weight int) error {
	var labelVal any = label
	if label == "" {
		labelVal = nil // store NULL so COALESCE returns "" on read
	}
	res, err := db.ExecContext(ctx,
		`UPDATE credentials SET label=?, weight=? WHERE id=?`, labelVal, weight, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return creds.ErrNotFound
	}
	return nil
}

// decodeJSON decodes a bounded request body into v.
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(v); err != nil && err != io.EOF {
		return err
	}
	return nil
}
