package webui

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/p4u/claude-proxy/internal/creds"
	"github.com/p4u/claude-proxy/internal/provider"
	"github.com/p4u/claude-proxy/internal/store"
	"github.com/p4u/claude-proxy/internal/usage"
)

// claimReply is one answer of the fake reset_rate_limits route. The last
// reply repeats once the queue is used up. resets marks a reset that lowers
// the five-hour window on the fake usage endpoint.
type claimReply struct {
	status int
	body   string
	resets bool
}

// fakeAnthropic stands in for api.anthropic.com for the reset routes.
type fakeAnthropic struct {
	mu            sync.Mutex
	fiveHour      float64
	sevenDay      float64
	grants        string
	cedarStatus   int
	cedarCalls    int
	usageCalls    int
	claimBodies   []map[string]string
	claimReplies  []claimReply
	profileStatus int
}

// defaultGrants offers one five-hour reset.
const defaultGrants = `[{"id":"g1","label":"Reset","resets_left":1,"clears":["five_hour"],"type":"session"}]`

func newFakeAnthropic(t *testing.T, fiveHour float64, replies ...claimReply) *fakeAnthropic {
	t.Helper()
	f := &fakeAnthropic{fiveHour: fiveHour, grants: defaultGrants, claimReplies: replies, profileStatus: http.StatusOK}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)

	oldBase, oldProfile := usage.BaseURL, creds.ProfileURL
	usage.BaseURL = srv.URL
	creds.ProfileURL = srv.URL + "/api/oauth/profile"
	t.Cleanup(func() { usage.BaseURL, creds.ProfileURL = oldBase, oldProfile })
	return f
}

func (f *fakeAnthropic) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.URL.Path == "/api/oauth/profile":
		w.WriteHeader(f.profileStatus)
		_, _ = io.WriteString(w, `{"organization":{"uuid":"org-1"}}`)
	case r.URL.Path == "/api/oauth/usage" && r.URL.Query().Get("cedar_ember") == "1":
		f.cedarCalls++
		if f.cedarStatus != 0 {
			w.WriteHeader(f.cedarStatus)
			_, _ = io.WriteString(w, "secret-echo")
			return
		}
		_, _ = fmt.Fprintf(w, `{"cedar_ember":{"eligible":true,"grants":%s}}`, f.grants)
	case r.URL.Path == "/api/oauth/usage":
		f.usageCalls++
		_, _ = fmt.Fprintf(w, `{"five_hour":{"utilization":%v},"seven_day":{"utilization":%v}}`, f.fiveHour, f.sevenDay)
	case r.URL.Path == "/api/organizations/org-1/reset_rate_limits" && r.Method == http.MethodPost:
		raw, _ := io.ReadAll(r.Body)
		var body map[string]string
		_ = json.Unmarshal(raw, &body)
		f.claimBodies = append(f.claimBodies, body)
		reply := f.claimReplies[min(len(f.claimBodies), len(f.claimReplies))-1]
		if reply.resets {
			f.fiveHour, f.sevenDay = 0, 0
		}
		w.WriteHeader(reply.status)
		_, _ = io.WriteString(w, reply.body)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeAnthropic) setGrants(grants string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.grants = grants
}

func (f *fakeAnthropic) claims() []map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]string(nil), f.claimBodies...)
}

func (f *fakeAnthropic) calls() (cedar, usageN int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cedarCalls, f.usageCalls
}

var resetOK = claimReply{status: http.StatusOK, body: `{"result":"reset","resets_left":0,"cleared":["five_hour"]}`, resets: true}

// anthropicCred stores an OAuth credential whose latest snapshot reads fiveHour,
// backdated so a later snapshot always sorts after it.
func anthropicCred(t *testing.T, db *store.DB, fiveHour float64) *creds.Credential {
	t.Helper()
	return anthropicCredWindows(t, db, fiveHour, 0)
}

func anthropicCredWindows(t *testing.T, db *store.DB, fiveHour, sevenDay float64) *creds.Credential {
	t.Helper()
	ctx := context.Background()
	c, err := creds.Insert(ctx, db, "main", "max", "access-tok", "refresh-tok", time.Now().Add(time.Hour), 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := usage.Save(ctx, db, c.ID, &usage.Response{
		FiveHour: usage.Bucket{Utilization: &fiveHour},
		SevenDay: usage.Bucket{Utilization: &sevenDay},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE usage_history SET captured_at = captured_at - 3600 WHERE credential_id=?`, c.ID); err != nil {
		t.Fatal(err)
	}
	return c
}

func saveSnapshot(t *testing.T, db *store.DB, id string, fiveHour float64) {
	t.Helper()
	if err := usage.Save(context.Background(), db, id, &usage.Response{
		FiveHour: usage.Bucket{Utilization: &fiveHour},
	}); err != nil {
		t.Fatal(err)
	}
}

func resetPath(id string) string { return "/api/credentials/" + id + "/limit-reset" }

func decodeView(t *testing.T, w *httptest.ResponseRecorder) limitResetView {
	t.Helper()
	var v limitResetView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode %q: %v", w.Body.String(), err)
	}
	return v
}

func TestLimitResetNotSaturatedMakesNoUpstreamCall(t *testing.T) {
	db, h := newTestServer(t)
	cookie := loginCookie(t, h)
	f := newFakeAnthropic(t, 40)
	c := anthropicCred(t, db, 40)

	w := do(t, h, http.MethodGet, resetPath(c.ID), "", cookie)
	if w.Code != http.StatusOK {
		t.Fatalf("GET: %d %s", w.Code, w.Body.String())
	}
	if v := decodeView(t, w); v.Available || v.Reason != "not_saturated" {
		t.Fatalf("GET view %+v", v)
	}
	w = do(t, h, http.MethodPost, resetPath(c.ID), `{"grant_id":"g1"}`, cookie)
	if w.Code != http.StatusConflict {
		t.Fatalf("POST: %d %s", w.Code, w.Body.String())
	}
	if v := decodeView(t, w); v.Reason != "not_saturated" {
		t.Fatalf("POST view %+v", v)
	}
	if cedar, usageN := f.calls(); cedar != 0 || usageN != 0 || len(f.claims()) != 0 {
		t.Fatalf("upstream called: cedar=%d usage=%d claims=%d", cedar, usageN, len(f.claims()))
	}
}

func TestLimitResetSaturatedGetOffersGrant(t *testing.T) {
	db, h := newTestServer(t)
	cookie := loginCookie(t, h)
	f := newFakeAnthropic(t, 100)
	c := anthropicCred(t, db, 100)

	for range 2 {
		w := do(t, h, http.MethodGet, resetPath(c.ID), "", cookie)
		if w.Code != http.StatusOK {
			t.Fatalf("GET: %d %s", w.Code, w.Body.String())
		}
		v := decodeView(t, w)
		if !v.Available || v.SaturatedWindow != "five_hour" || v.Grant == nil || v.Grant.ID != "g1" || v.Grant.Kind != "session" || v.Grant.ResetsLeft != 1 {
			t.Fatalf("view %+v", v)
		}
	}
	if cedar, _ := f.calls(); cedar != 1 {
		t.Fatalf("status fetched %d times within the cache TTL, want 1", cedar)
	}
}

func TestLimitResetNonAnthropicRejected(t *testing.T) {
	db, h := newTestServer(t)
	cookie := loginCookie(t, h)
	f := newFakeAnthropic(t, 100)
	c, err := creds.InsertKey(context.Background(), db, provider.GLM, "zai", "pro", "key-123", "", 1)
	if err != nil {
		t.Fatal(err)
	}
	saveSnapshot(t, db, c.ID, 100)

	w := do(t, h, http.MethodGet, resetPath(c.ID), "", cookie)
	if w.Code != http.StatusOK {
		t.Fatalf("GET: %d %s", w.Code, w.Body.String())
	}
	if v := decodeView(t, w); v.Available || v.Reason != "unsupported" {
		t.Fatalf("GET view %+v", v)
	}
	w = do(t, h, http.MethodPost, resetPath(c.ID), `{"grant_id":"g1"}`, cookie)
	if w.Code != http.StatusConflict {
		t.Fatalf("POST: %d %s", w.Code, w.Body.String())
	}
	if cedar, usageN := f.calls(); cedar != 0 || usageN != 0 || len(f.claims()) != 0 {
		t.Fatal("non-Anthropic credential reached Anthropic")
	}
}

func TestLimitResetRejectsBadGrantID(t *testing.T) {
	db, h := newTestServer(t)
	cookie := loginCookie(t, h)
	newFakeAnthropic(t, 100)
	c := anthropicCred(t, db, 100)
	for _, body := range []string{`{"grant_id":""}`, `{"grant_id":"G1"}`, `{"grant_id":"` + strings.Repeat("a", 41) + `"}`} {
		if w := do(t, h, http.MethodPost, resetPath(c.ID), body, cookie); w.Code != http.StatusBadRequest {
			t.Fatalf("body %s: %d %s", body, w.Code, w.Body.String())
		}
	}
}

func TestLimitResetConcurrentPostsSendOneClaim(t *testing.T) {
	db, h := newTestServer(t)
	cookie := loginCookie(t, h)
	f := newFakeAnthropic(t, 100, resetOK)
	c := anthropicCred(t, db, 100)

	const n = 6
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = do(t, h, http.MethodPost, resetPath(c.ID), `{"grant_id":"g1"}`, cookie).Code
		}()
	}
	wg.Wait()

	if got := len(f.claims()); got != 1 {
		t.Fatalf("%d claims sent, want 1", got)
	}
	var ok, refused int
	for _, code := range codes {
		switch code {
		case http.StatusOK:
			ok++
		case http.StatusConflict:
			refused++
		default:
			t.Fatalf("unexpected status %d in %v", code, codes)
		}
	}
	if ok != 1 || refused != n-1 {
		t.Fatalf("statuses %v: want one 200 and %d 409s", codes, n-1)
	}
}

func TestLimitResetSuccessWritesSnapshotAndHealsLimited(t *testing.T) {
	db, h := newTestServer(t)
	cookie := loginCookie(t, h)
	newFakeAnthropic(t, 100, resetOK)
	c := anthropicCred(t, db, 100)
	if err := creds.MarkLimited(context.Background(), db, c.ID, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	// Warm the status cache, so the reset must drop it.
	if w := do(t, h, http.MethodGet, resetPath(c.ID), "", cookie); decodeView(t, w).Grant == nil {
		t.Fatal("grant not offered before reset")
	}

	w := do(t, h, http.MethodPost, resetPath(c.ID), `{"grant_id":"g1"}`, cookie)
	if w.Code != http.StatusOK {
		t.Fatalf("POST: %d %s", w.Code, w.Body.String())
	}
	var res usage.ClaimResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || res.Result != "reset" {
		t.Fatalf("result %s (%v)", w.Body.String(), err)
	}

	got, err := creds.Get(context.Background(), db, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != creds.StatusActive || got.RetryAfter != nil {
		t.Fatalf("status %s retry_after %v after reset", got.Status, got.RetryAfter)
	}
	snap, err := usage.LastSnapshot(context.Background(), db, c.ID)
	if err != nil || snap == nil || snap.FiveHourPct != 0 {
		t.Fatalf("latest snapshot %+v (%v), want five_hour 0", snap, err)
	}
	if w := do(t, h, http.MethodGet, resetPath(c.ID), "", cookie); w.Code != http.StatusOK || decodeView(t, w).Reason != "not_saturated" {
		t.Fatalf("GET after reset: %d %s", w.Code, w.Body.String())
	}
}

func TestLimitResetRequestIDReusedAfterError(t *testing.T) {
	db, h := newTestServer(t)
	cookie := loginCookie(t, h)
	f := newFakeAnthropic(t, 100,
		claimReply{status: http.StatusServiceUnavailable, body: `oops`},
		resetOK,
	)
	c := anthropicCred(t, db, 100)

	w := do(t, h, http.MethodPost, resetPath(c.ID), `{"grant_id":"g1"}`, cookie)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"result":"unavailable"`) {
		t.Fatalf("first POST: %d %s", w.Code, w.Body.String())
	}
	if w := do(t, h, http.MethodPost, resetPath(c.ID), `{"grant_id":"g1"}`, cookie); w.Code != http.StatusOK {
		t.Fatalf("retry POST: %d %s", w.Code, w.Body.String())
	}

	claims := f.claims()
	if len(claims) != 2 {
		t.Fatalf("%d claims, want 2", len(claims))
	}
	if claims[0]["request_id"] == "" || claims[0]["request_id"] != claims[1]["request_id"] {
		t.Fatalf("request_ids %q and %q, want the same", claims[0]["request_id"], claims[1]["request_id"])
	}

	// Once settled, the next claim of the same grant gets a fresh key.
	f.mu.Lock()
	f.fiveHour = 100
	f.mu.Unlock()
	saveSnapshot(t, db, c.ID, 100)
	if w := do(t, h, http.MethodPost, resetPath(c.ID), `{"grant_id":"g1"}`, cookie); w.Code != http.StatusOK {
		t.Fatalf("third POST: %d %s", w.Code, w.Body.String())
	}
	claims = f.claims()
	if len(claims) != 3 || claims[2]["request_id"] == claims[0]["request_id"] {
		t.Fatalf("settled claim reused its key: %v", claims)
	}
}

func TestLimitResetBothWindowsNeedAGrantClearingBoth(t *testing.T) {
	db, h := newTestServer(t)
	cookie := loginCookie(t, h)
	f := newFakeAnthropic(t, 100, resetOK)
	f.mu.Lock()
	f.sevenDay = 100
	f.mu.Unlock()
	c := anthropicCredWindows(t, db, 100, 100)

	// The default grant clears five_hour only: spending it would not unblock.
	w := do(t, h, http.MethodGet, resetPath(c.ID), "", cookie)
	if v := decodeView(t, w); v.Available || v.Reason != "no grant clears five_hour+seven_day" || v.SaturatedWindow != "five_hour+seven_day" {
		t.Fatalf("GET view %+v", v)
	}
	w = do(t, h, http.MethodPost, resetPath(c.ID), `{"grant_id":"g1"}`, cookie)
	if w.Code != http.StatusConflict {
		t.Fatalf("POST: %d %s", w.Code, w.Body.String())
	}
	if len(f.claims()) != 0 {
		t.Fatalf("claimed a five-hour grant with seven_day still saturated")
	}
}

func TestLimitResetSevenDayOnlyUsesGivesBackWeekly(t *testing.T) {
	db, h := newTestServer(t)
	cookie := loginCookie(t, h)
	f := newFakeAnthropic(t, 40, resetOK)
	f.setGrants(`[{"id":"g2","label":"Weekly","resets_left":1,"gives_back_weekly":true,"type":"weekly"}]`)
	f.mu.Lock()
	f.sevenDay = 100
	f.mu.Unlock()
	c := anthropicCredWindows(t, db, 40, 100)

	w := do(t, h, http.MethodGet, resetPath(c.ID), "", cookie)
	if v := decodeView(t, w); !v.Available || v.SaturatedWindow != "seven_day" || v.Grant == nil || v.Grant.ID != "g2" {
		t.Fatalf("GET view %s", w.Body.String())
	}
	w = do(t, h, http.MethodPost, resetPath(c.ID), `{"grant_id":"g2"}`, cookie)
	if w.Code != http.StatusOK {
		t.Fatalf("POST: %d %s", w.Code, w.Body.String())
	}
	if claims := f.claims(); len(claims) != 1 || claims[0]["grant_id"] != "g2" {
		t.Fatalf("claims %v", claims)
	}
}

func TestLimitResetGrantNotOfferedIsRefusedWithoutClaim(t *testing.T) {
	db, h := newTestServer(t)
	cookie := loginCookie(t, h)
	f := newFakeAnthropic(t, 100, resetOK)
	c := anthropicCred(t, db, 100)

	w := do(t, h, http.MethodPost, resetPath(c.ID), `{"grant_id":"nope"}`, cookie)
	if w.Code != http.StatusConflict {
		t.Fatalf("POST: %d %s", w.Code, w.Body.String())
	}
	if v := decodeView(t, w); v.Available || v.Reason != "grant not offered" {
		t.Fatalf("refusal %s", w.Body.String())
	}
	if len(f.claims()) != 0 {
		t.Fatal("claimed a grant that is not offered")
	}
}

func TestLimitResetUnknownResultKeepsRequestIDOpen(t *testing.T) {
	db, h := newTestServer(t)
	cookie := loginCookie(t, h)
	f := newFakeAnthropic(t, 100,
		claimReply{status: http.StatusOK, body: `{"result":"something_new"}`},
		resetOK,
	)
	c := anthropicCred(t, db, 100)

	if w := do(t, h, http.MethodPost, resetPath(c.ID), `{"grant_id":"g1"}`, cookie); w.Code != http.StatusOK {
		t.Fatalf("first POST: %d %s", w.Code, w.Body.String())
	}
	if w := do(t, h, http.MethodPost, resetPath(c.ID), `{"grant_id":"g1"}`, cookie); w.Code != http.StatusOK {
		t.Fatalf("retry POST: %d %s", w.Code, w.Body.String())
	}
	claims := f.claims()
	if len(claims) != 2 || claims[0]["request_id"] == "" || claims[0]["request_id"] != claims[1]["request_id"] {
		t.Fatalf("claims %v: unknown result must keep its request_id", claims)
	}
}

func TestLimitResetUnknownCredentialTakesNoLock(t *testing.T) {
	_, h := newTestServer(t)
	cookie := loginCookie(t, h)
	newFakeAnthropic(t, 100)
	for range 3 {
		if w := do(t, h, http.MethodPost, resetPath("cred_missing"), `{"grant_id":"g1"}`, cookie); w.Code != http.StatusNotFound {
			t.Fatalf("POST: %d %s", w.Code, w.Body.String())
		}
	}
	if n := len(h.(*Server).resets.locks); n != 0 {
		t.Fatalf("%d lock entries for unknown credentials", n)
	}
}

func TestLimitResetDoesNotEchoUpstreamErrors(t *testing.T) {
	db, h := newTestServer(t)
	cookie := loginCookie(t, h)
	f := newFakeAnthropic(t, 100)
	f.mu.Lock()
	f.cedarStatus = http.StatusInternalServerError
	f.mu.Unlock()
	c := anthropicCred(t, db, 100)

	w := do(t, h, http.MethodGet, resetPath(c.ID), "", cookie)
	if w.Code != http.StatusBadGateway || strings.Contains(w.Body.String(), "secret-echo") {
		t.Fatalf("GET: %d %s", w.Code, w.Body.String())
	}
}

func TestLimitResetHealDoesNotCountSuccess(t *testing.T) {
	db, h := newTestServer(t)
	cookie := loginCookie(t, h)
	newFakeAnthropic(t, 100, resetOK)
	c := anthropicCred(t, db, 100)
	if err := creds.MarkLimited(context.Background(), db, c.ID, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	before, err := creds.Get(context.Background(), db, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if w := do(t, h, http.MethodPost, resetPath(c.ID), `{"grant_id":"g1"}`, cookie); w.Code != http.StatusOK {
		t.Fatalf("POST: %d %s", w.Code, w.Body.String())
	}
	after, err := creds.Get(context.Background(), db, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != creds.StatusActive || after.SuccessCount != before.SuccessCount || after.LastSuccessAt != before.LastSuccessAt {
		t.Fatalf("heal inflated counters: before %+v after %+v", before, after)
	}
}
