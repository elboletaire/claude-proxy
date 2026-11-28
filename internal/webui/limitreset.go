package webui

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"sync"
	"time"

	"github.com/p4u/claude-proxy/internal/creds"
	"github.com/p4u/claude-proxy/internal/pool"
	"github.com/p4u/claude-proxy/internal/provider"
	"github.com/p4u/claude-proxy/internal/usage"
)

// The rate-limit reset routes wrap an undocumented Anthropic experiment (see
// usage.FetchResetStatus). They are Anthropic-only and offered only while the
// latest snapshot shows a saturated window.
const (
	// resetStatusTTL bounds how often GET re-reads the reset status.
	resetStatusTTL = 60 * time.Second
	// resetRetryWindow is how long a claim keeps its idempotency key after a
	// failed attempt, so a retry cannot spend a grant twice.
	resetRetryWindow = 10 * time.Minute
)

var (
	resetGrantIDPattern = regexp.MustCompile(`^[a-z0-9_-]{1,40}$`)
	// limitResetClient follows no redirects: OAuth bearer headers must not be
	// sent to a Location the upstream chose.
	limitResetClient = &http.Client{Timeout: 30 * time.Second, CheckRedirect: creds.RefuseRedirects}
)

// limitResets is the per-process state of the reset routes: the status cache,
// one lock per credential so claims serialise, and the open idempotency keys.
type limitResets struct {
	mu      sync.Mutex
	locks   map[string]*sync.Mutex
	status  map[string]cachedResetStatus
	pending map[string]openClaim
}

type cachedResetStatus struct {
	st *usage.ResetStatus
	at time.Time
}

// openClaim is a claim whose last attempt failed without a final answer; its
// request_id is reused until resetRetryWindow after that failure.
type openClaim struct {
	requestID string
	failedAt  time.Time
}

func newLimitResets() *limitResets {
	return &limitResets{
		locks:   map[string]*sync.Mutex{},
		status:  map[string]cachedResetStatus{},
		pending: map[string]openClaim{},
	}
}

func (l *limitResets) lockFor(credID string) *sync.Mutex {
	l.mu.Lock()
	defer l.mu.Unlock()
	m, ok := l.locks[credID]
	if !ok {
		m = &sync.Mutex{}
		l.locks[credID] = m
	}
	return m
}

func (l *limitResets) cachedStatus(credID string, now time.Time) (*usage.ResetStatus, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	c, ok := l.status[credID]
	if !ok || now.Sub(c.at) >= resetStatusTTL {
		return nil, false
	}
	return c.st, true
}

func (l *limitResets) storeStatus(credID string, st *usage.ResetStatus, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.status[credID] = cachedResetStatus{st: st, at: now}
}

func (l *limitResets) dropStatus(credID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.status, credID)
}

func openKey(credID, grantID string) string { return credID + "\x00" + grantID }

// requestIDFor returns the idempotency key for a claim of grantID: the open
// one when a failed attempt is still within its retry window, else a new one.
func (l *limitResets) requestIDFor(credID, grantID string, now time.Time) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	key := openKey(credID, grantID)
	if p, ok := l.pending[key]; ok && now.Sub(p.failedAt) < resetRetryWindow {
		return p.requestID, nil
	}
	delete(l.pending, key)
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// keepOpen records requestID for a retry after a failure with no final answer.
// It also prunes other keys whose retry window has passed.
func (l *limitResets) keepOpen(credID, grantID, requestID string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for k, p := range l.pending {
		if now.Sub(p.failedAt) >= resetRetryWindow {
			delete(l.pending, k)
		}
	}
	l.pending[openKey(credID, grantID)] = openClaim{requestID: requestID, failedAt: now}
}

// settle forgets the key of a claim that got a final answer.
func (l *limitResets) settle(credID, grantID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.pending, openKey(credID, grantID))
}

// limitResetGrant is the grant the UI offers, with the fields it shows.
type limitResetGrant struct {
	ID         string  `json:"id"`
	Label      string  `json:"label"`
	Kind       string  `json:"kind"`
	ResetsLeft int     `json:"resets_left"`
	EndsAt     *string `json:"ends_at"`
}

// limitResetView is the body of GET and of a refused POST. Available false
// carries a Reason; the grant, cooldown and weekly fields appear only when the
// reset status was read.
type limitResetView struct {
	Available       bool             `json:"available"`
	Reason          string           `json:"reason,omitempty"`
	SaturatedWindow string           `json:"saturated_window,omitempty"`
	Grant           *limitResetGrant `json:"grant,omitempty"`
	CooldownUntil   *string          `json:"cooldown_until,omitempty"`
	WeeklyResetsAt  *string          `json:"weekly_resets_at,omitempty"`
}

// saturatedWindow names the window that blocks requests, five_hour first, or
// "" when the latest snapshot has neither at 100%.
func saturatedWindow(snap *usage.Snapshot) string {
	switch {
	case snap == nil:
		return ""
	case snap.FiveHourPct >= 100:
		return "five_hour"
	case snap.SevenDayPct >= 100:
		return "seven_day"
	}
	return ""
}

// resetCredential loads the credential and the window that needs clearing. It
// returns a non-empty reason when no reset can apply, without any upstream call.
func (s *Server) resetCredential(ctx context.Context, id string) (c *creds.Credential, window, reason string, err error) {
	c, err = creds.Get(ctx, s.db, id)
	if err != nil {
		return nil, "", "", err
	}
	if c.Provider != provider.Anthropic {
		return c, "", "unsupported", nil
	}
	snap, err := usage.LastSnapshot(ctx, s.db, id)
	if err != nil {
		return nil, "", "", err
	}
	if snap == nil || !pool.Saturated(snap.FiveHourPct, snap.SevenDayPct) {
		return c, "", "not_saturated", nil
	}
	return c, saturatedWindow(snap), "", nil
}

// viewFrom builds the response for a status read for window. The grant is
// the one Pick chooses, or nil with the reason it cannot be spent.
func viewFrom(st *usage.ResetStatus, window string, now time.Time) limitResetView {
	g, reason := st.Pick(window, now)
	v := limitResetView{CooldownUntil: st.CooldownUntil, WeeklyResetsAt: st.WeeklyResetsAt}
	if g == nil {
		v.Reason = reason
		return v
	}
	v.Available = true
	v.SaturatedWindow = window
	v.Grant = &limitResetGrant{
		ID: g.ID, Label: g.Label, Kind: g.Type,
		ResetsLeft: g.ResetsLeft, EndsAt: g.EndsAt,
	}
	return v
}

// handleLimitResetGet answers GET /api/credentials/{id}/limit-reset.
func (s *Server) handleLimitResetGet(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()
	now := time.Now()
	c, window, reason, err := s.resetCredential(ctx, id)
	if err != nil {
		writeCredErr(w, err)
		return
	}
	if reason != "" {
		writeJSON(w, limitResetView{Reason: reason})
		return
	}
	st, ok := s.resets.cachedStatus(id, now)
	if !ok {
		st, err = usage.FetchResetStatus(ctx, limitResetClient, c.AccessToken)
		if err != nil {
			writeErr(w, http.StatusBadGateway, err.Error())
			return
		}
		s.resets.storeStatus(id, st, now)
	}
	writeJSON(w, viewFrom(st, window, now))
}

// handleLimitResetPost answers POST /api/credentials/{id}/limit-reset with
// {"grant_id": "..."}. A claim is sent only if the window is still saturated
// and the chosen grant is still offered; both are checked under the
// credential's lock, after any claim in progress has finished.
func (s *Server) handleLimitResetPost(w http.ResponseWriter, r *http.Request, id string) {
	var body struct {
		GrantID string `json:"grant_id"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !resetGrantIDPattern.MatchString(body.GrantID) {
		writeErr(w, http.StatusBadRequest, "grant_id must be 1-40 characters of [a-z0-9_-]")
		return
	}
	ctx := r.Context()
	lock := s.resets.lockFor(id)
	lock.Lock()
	defer lock.Unlock()

	c, window, reason, err := s.resetCredential(ctx, id)
	if err != nil {
		writeCredErr(w, err)
		return
	}
	if reason != "" {
		writeRefusedReset(w, limitResetView{Reason: reason})
		return
	}
	now := time.Now()
	st, err := usage.FetchResetStatus(ctx, limitResetClient, c.AccessToken)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	s.resets.storeStatus(id, st, now)
	if _, refusal := st.PickGrant(body.GrantID, window, now); refusal != "" {
		writeRefusedReset(w, viewFrom(st, window, now))
		return
	}

	orgID, err := creds.OrgUUID(ctx, limitResetClient, c.AccessToken)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	requestID, err := s.resets.requestIDFor(id, body.GrantID, now)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// The claim completes even if the browser goes away: a grant Anthropic
	// has spent must not be left without its result.
	claimCtx := context.WithoutCancel(ctx)
	res, err := usage.ClaimReset(claimCtx, limitResetClient, c.AccessToken, orgID, body.GrantID, requestID)
	if err != nil {
		s.resets.keepOpen(id, body.GrantID, requestID, time.Now())
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	switch res.Result {
	case "unavailable", "rate_limited", "auth_error":
		s.resets.keepOpen(id, body.GrantID, requestID, time.Now())
	default:
		s.resets.settle(id, body.GrantID)
	}
	if res.Result == "reset" {
		s.afterReset(claimCtx, c)
	}
	writeJSON(w, res)
}

// afterReset records the outcome of a successful reset straight away: the
// window is no longer saturated, so the pool must see a fresh snapshot and a
// limited credential must serve again. The next GET must not show the old
// status either.
func (s *Server) afterReset(ctx context.Context, c *creds.Credential) {
	s.resets.dropStatus(c.ID)
	if c.Status == creds.StatusLimited {
		_ = creds.MarkSuccess(ctx, s.db, c.ID)
	}
	if r, err := usage.Fetch(ctx, limitResetClient, c.AccessToken); err == nil {
		_ = usage.Save(ctx, s.db, c.ID, r)
	}
}

// writeRefusedReset answers a POST that sent no claim. The 409 says the
// request conflicts with the credential's current state, not that it is malformed.
func writeRefusedReset(w http.ResponseWriter, v limitResetView) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusConflict)
	_ = json.NewEncoder(w).Encode(v)
}

func writeCredErr(w http.ResponseWriter, err error) {
	if errors.Is(err, creds.ErrNotFound) {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	writeErr(w, http.StatusInternalServerError, err.Error())
}
