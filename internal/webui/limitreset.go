package webui

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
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

// limitResetView is the body of GET and of a refused POST. Grant is set only
// when one is offered; SaturatedWindow joins the windows with "+".
type limitResetView struct {
	Available       bool             `json:"available"`
	Reason          string           `json:"reason,omitempty"`
	SaturatedWindow string           `json:"saturated_window,omitempty"`
	Grant           *limitResetGrant `json:"grant,omitempty"`
	CooldownUntil   *string          `json:"cooldown_until,omitempty"`
	WeeklyResetsAt  *string          `json:"weekly_resets_at,omitempty"`
}

// finalResults are the claim outcomes that end an attempt. Any other result
// keeps its request_id open for a retry.
var finalResults = map[string]bool{
	"reset": true, "already_used": true, "not_limited": true,
	"cooldown": true, "ineligible": true,
}

// saturatedWindows lists the windows at 100% in snap, five_hour first. A
// credential serves again only once every one of them is cleared.
func saturatedWindows(snap *usage.Snapshot) []string {
	var out []string
	if snap.FiveHourPct >= 100 {
		out = append(out, "five_hour")
	}
	if snap.SevenDayPct >= 100 {
		out = append(out, "seven_day")
	}
	return out
}

// resetWindows returns the windows a reset must clear, or a reason no reset
// can apply, without any upstream call.
func (s *Server) resetWindows(ctx context.Context, c *creds.Credential) ([]string, string, error) {
	if c.Provider != provider.Anthropic {
		return nil, "unsupported", nil
	}
	snap, err := usage.LastSnapshot(ctx, s.db, c.ID)
	if err != nil {
		return nil, "", err
	}
	if snap == nil || !pool.Saturated(snap.FiveHourPct, snap.SevenDayPct) {
		return nil, "not_saturated", nil
	}
	return saturatedWindows(snap), "", nil
}

// refusedView is the body for a state that offers no grant: the reason, plus
// the cooldown and weekly times when the status was read.
func refusedView(st *usage.ResetStatus, windows []string, reason string) limitResetView {
	v := limitResetView{Reason: reason}
	if st != nil {
		v.CooldownUntil = st.CooldownUntil
		v.WeeklyResetsAt = st.WeeklyResetsAt
	}
	if len(windows) > 0 {
		v.SaturatedWindow = strings.Join(windows, "+")
	}
	return v
}

// viewFrom builds the GET response: the grant Pick chooses, or the reason
// there is none.
func viewFrom(st *usage.ResetStatus, windows []string, now time.Time) limitResetView {
	g, reason := st.Pick(windows, now)
	if g == nil {
		return refusedView(st, windows, reason)
	}
	v := refusedView(st, windows, "")
	v.Available = true
	v.Grant = &limitResetGrant{
		ID: g.ID, Label: g.Label, Kind: g.Type,
		ResetsLeft: g.ResetsLeft, EndsAt: g.EndsAt,
	}
	return v
}

// handleLimitResetGet answers GET /api/credentials/{id}/limit-reset.
func (s *Server) handleLimitResetGet(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()
	c, err := creds.Get(ctx, s.db, id)
	if err != nil {
		writeCredErr(w, err)
		return
	}
	windows, reason, err := s.resetWindows(ctx, c)
	if err != nil {
		writeCredErr(w, err)
		return
	}
	if reason != "" {
		writeJSON(w, refusedView(nil, nil, reason))
		return
	}
	now := time.Now()
	st, ok := s.resets.cachedStatus(id, now)
	if !ok {
		st, err = usage.FetchResetStatus(ctx, limitResetClient, c.AccessToken)
		if err != nil {
			writeErr(w, http.StatusBadGateway, err.Error())
			return
		}
		s.resets.storeStatus(id, st, now)
	}
	writeJSON(w, viewFrom(st, windows, now))
}

// handleLimitResetPost answers POST /api/credentials/{id}/limit-reset with
// {"grant_id": "..."}. The window and the grant are checked again under the
// credential's lock, so concurrent POSTs send at most one claim.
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
	// Existence first, so unknown ids never get a lock entry.
	if _, err := creds.Get(ctx, s.db, id); err != nil {
		writeCredErr(w, err)
		return
	}
	lock := s.resets.lockFor(id)
	lock.Lock()
	defer lock.Unlock()

	// Read again under the lock: a refresh may have replaced the token.
	c, err := creds.Get(ctx, s.db, id)
	if err != nil {
		writeCredErr(w, err)
		return
	}
	windows, reason, err := s.resetWindows(ctx, c)
	if err != nil {
		writeCredErr(w, err)
		return
	}
	if reason != "" {
		writeRefusedReset(w, refusedView(nil, nil, reason))
		return
	}
	now := time.Now()
	st, err := usage.FetchResetStatus(ctx, limitResetClient, c.AccessToken)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	s.resets.storeStatus(id, st, now)
	if _, refusal := st.PickGrant(body.GrantID, windows, now); refusal != "" {
		writeRefusedReset(w, refusedView(st, windows, refusal))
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
	// Finish even if the browser goes away: a grant Anthropic spent must not
	// be left without its result.
	claimCtx := context.WithoutCancel(ctx)
	res, err := usage.ClaimReset(claimCtx, limitResetClient, c.AccessToken, orgID, body.GrantID, requestID)
	if err != nil {
		s.resets.keepOpen(id, body.GrantID, requestID, time.Now())
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	if finalResults[res.Result] {
		s.resets.settle(id, body.GrantID)
	} else {
		s.resets.keepOpen(id, body.GrantID, requestID, time.Now())
	}
	if res.Result == "reset" {
		s.afterReset(claimCtx, c)
	}
	writeJSON(w, res)
}

// afterReset makes a successful reset visible at once: the status cache is
// dropped, a limited credential serves again, and the pool gets a fresh snapshot.
func (s *Server) afterReset(ctx context.Context, c *creds.Credential) {
	s.resets.dropStatus(c.ID)
	if err := creds.HealLimited(ctx, s.db, c.ID); err != nil {
		slog.Warn("limit reset: heal credential", "cred", c.ID, "err", err)
	}
	snap, err := usage.Fetch(ctx, limitResetClient, c.AccessToken)
	if err == nil {
		err = usage.Save(ctx, s.db, c.ID, snap)
	}
	if err != nil {
		slog.Warn("limit reset: refresh usage snapshot", "cred", c.ID, "err", err)
	}
}

// writeRefusedReset answers a POST that sent no claim. The 409 reports a state
// conflict, not a malformed request.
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
