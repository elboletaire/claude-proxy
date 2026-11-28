package proxy

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/p4u/claude-proxy/internal/creds"
	"github.com/p4u/claude-proxy/internal/provider"
	"github.com/p4u/claude-proxy/internal/store"
)

// orgDisabledBody is the 403 Anthropic answers an organisation that does not
// allow subscription OAuth. Its message must never reach a log or the store.
const orgDisabledBody = `{"type":"error","error":{"type":"permission_error","message":"OAuth authentication is currently not allowed for this organization."}}`

// permissionBody is a plain 403 about the account, which counts toward a streak.
const permissionBody = `{"type":"error","error":{"type":"permission_error","message":"Your account cannot use this feature."}}`

// modelScopedBody is a 403 that refuses one model, which must not count.
const modelScopedBody = `{"type":"error","error":{"type":"permission_error","message":"Access to model: claude-fable-5-1 is suspended for this organization."}}`

// onlyCredential disables every credential but the first, so the conversation
// is pinned to it and the test can reason about that one account.
func onlyCredential(t *testing.T, db *store.DB, cs []*creds.Credential) {
	t.Helper()
	for _, c := range cs[1:] {
		if err := creds.SetStatus(context.Background(), db, c.ID, creds.StatusDisabled); err != nil {
			t.Fatal(err)
		}
	}
}

// statusOf reads one credential's status back from the store.
func statusOf(t *testing.T, db *store.DB, id string) *creds.Credential {
	t.Helper()
	c, err := creds.Get(context.Background(), db, id)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// answerWith returns an upstream that answers every request with status and body.
func answerWith(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}
}

func TestOrgOAuthDisabled403SuspendsImmediately(t *testing.T) {
	var mu sync.Mutex
	var tokens []string
	h, cs, db, _ := setupProxy(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		tokens = append(tokens, r.Header.Get("Authorization"))
		mu.Unlock()
		if r.Header.Get("Authorization") == "Bearer sk-ant-oat-fake-A" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, orgDisabledBody)
			return
		}
		okJSON(w, r)
	})
	ctx := context.Background()
	if err := creds.SetStatus(ctx, db, cs[1].ID, creds.StatusDisabled); err != nil {
		t.Fatal(err)
	}

	rw := postMessages(t, h, "claude-sonnet-4-5")
	if rw.Code != http.StatusForbidden || rw.Body.String() != orgDisabledBody {
		t.Fatalf("client got %d %q, want the upstream 403 verbatim", rw.Code, rw.Body.String())
	}
	a := statusOf(t, db, cs[0].ID)
	if a.Status != creds.StatusSuspended || !strings.Contains(a.StatusReason, "organization") || strings.Contains(a.StatusReason, "currently not allowed") {
		t.Fatalf("account A = %+v, want suspended with a fixed reason", a)
	}

	// The conversation was pinned to A; the suspension moves it to B.
	if err := creds.SetStatus(ctx, db, cs[1].ID, creds.StatusActive); err != nil {
		t.Fatal(err)
	}
	if rw := postMessages(t, h, "claude-sonnet-4-5"); rw.Code != http.StatusOK {
		t.Fatalf("follow-up = %d %s, want 200 from B", rw.Code, rw.Body.String())
	}
	if last := tokens[len(tokens)-1]; last != "Bearer sk-ant-oat-fake-B" {
		t.Fatalf("follow-up carried %q, want B's token", last)
	}
}

func TestOrgOAuthDisabled401LiveTokenSuspendsAndLogsNoMessage(t *testing.T) {
	f := &fake401{profileStatus: http.StatusOK, body: orgDisabledBody}
	h, c, db, logs := setup401(t, f)
	rw := send401(h)
	if rw.Code != http.StatusUnauthorized || rw.Body.String() != orgDisabledBody {
		t.Fatalf("client got %d %q, want the upstream 401 verbatim", rw.Code, rw.Body.String())
	}
	if got := statusOf(t, db, c.ID); got.Status != creds.StatusSuspended {
		t.Fatalf("status = %q, want suspended", got.Status)
	}
	if logs.count("ERROR", "acct-a") != 1 {
		t.Fatalf("want one ERROR line for the suspension, logs:\n%s", logs)
	}
	if strings.Contains(logs.String(), "not allowed for this organization") {
		t.Fatalf("upstream message reached the logs:\n%s", logs)
	}
}

func TestRepeated403SuspendsAfterThreshold(t *testing.T) {
	h, cs, db, _ := setupProxy(t, answerWith(http.StatusForbidden, permissionBody))
	onlyCredential(t, db, cs)
	h.Suspend = creds.SuspendPolicy{After: 3}

	for i := range 2 {
		postMessages(t, h, "claude-sonnet-4-5")
		if got := statusOf(t, db, cs[0].ID); got.Status != creds.StatusActive {
			t.Fatalf("after %d errors status = %q, want active", i+1, got.Status)
		}
	}
	postMessages(t, h, "claude-sonnet-4-5")
	got := statusOf(t, db, cs[0].ID)
	if got.Status != creds.StatusSuspended || got.StatusReason != "repeated upstream errors (403:permission_error)" {
		t.Fatalf("after 3 errors = %+v, want suspended", got)
	}
}

func TestRequestShapedErrorsNeverSuspend(t *testing.T) {
	statuses := []int{400, 404, 413, 422, 500, 503, 529}
	for _, status := range statuses {
		t.Run(http.StatusText(status), func(t *testing.T) {
			h, cs, db, _ := setupProxy(t, answerWith(status, `{"type":"error","error":{"type":"api_error","message":"x"}}`))
			onlyCredential(t, db, cs)
			h.Suspend = creds.SuspendPolicy{After: 1}
			for range 10 {
				postMessages(t, h, "claude-sonnet-4-5")
			}
			if got := statusOf(t, db, cs[0].ID); got.Status != creds.StatusActive {
				t.Fatalf("%d responses suspended the account: %+v", status, got)
			}
		})
	}
}

func TestModelScoped403NotCounted(t *testing.T) {
	h, cs, db, _ := setupProxy(t, answerWith(http.StatusForbidden, modelScopedBody))
	onlyCredential(t, db, cs)
	h.Suspend = creds.SuspendPolicy{After: 1}
	for range 10 {
		postMessages(t, h, "claude-sonnet-4-5")
	}
	if got := statusOf(t, db, cs[0].ID); got.Status != creds.StatusActive {
		t.Fatalf("model-scoped 403s suspended the account: %+v", got)
	}
}

// failOrServe answers 403 for generation and count_tokens while fail is set.
// Only count_tokens is served as 200 otherwise, so callers can tell a
// generation success from a non-generation one by path.
func failOrServe(fail *bool, mu *sync.Mutex) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		failing := *fail
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if failing && r.URL.Path == "/v1/messages" {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, permissionBody)
			return
		}
		okJSON(w, r)
	}
}

func TestGenerationSuccessResetsStreak(t *testing.T) {
	var mu sync.Mutex
	fail := true
	h, cs, db, _ := setupProxy(t, failOrServe(&fail, &mu))
	onlyCredential(t, db, cs)
	h.Suspend = creds.SuspendPolicy{After: 3}
	set := func(v bool) { mu.Lock(); fail = v; mu.Unlock() }

	postMessages(t, h, "claude-sonnet-4-5")
	postMessages(t, h, "claude-sonnet-4-5")
	set(false)
	postMessages(t, h, "claude-sonnet-4-5") // 200: resets the streak
	set(true)
	postMessages(t, h, "claude-sonnet-4-5")
	postMessages(t, h, "claude-sonnet-4-5")
	if got := statusOf(t, db, cs[0].ID); got.Status != creds.StatusActive {
		t.Fatalf("streak survived a generation success but account is %q", got.Status)
	}
	postMessages(t, h, "claude-sonnet-4-5")
	if got := statusOf(t, db, cs[0].ID); got.Status != creds.StatusSuspended {
		t.Fatalf("third error of the new streak should suspend, got %q", got.Status)
	}
}

func TestNonGenerationSuccessDoesNotResetStreak(t *testing.T) {
	var mu sync.Mutex
	fail := true
	h, cs, db, _ := setupProxy(t, failOrServe(&fail, &mu))
	onlyCredential(t, db, cs)
	h.Suspend = creds.SuspendPolicy{After: 3}

	postMessages(t, h, "claude-sonnet-4-5")
	postMessages(t, h, "claude-sonnet-4-5")
	countTokens := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens",
		strings.NewReader(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}]}`))
	countTokens.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(httptest.NewRecorder(), countTokens)
	postMessages(t, h, "claude-sonnet-4-5")
	if got := statusOf(t, db, cs[0].ID); got.Status != creds.StatusSuspended {
		t.Fatalf("a count_tokens success reset the streak: account is %q", got.Status)
	}
}

func TestCodexGatewayNeverSuspends(t *testing.T) {
	h := codexProxySetup(t, answerWith(http.StatusForbidden, orgDisabledBody))
	h.Suspend = creds.SuspendPolicy{After: 1}
	for range 3 {
		if w := postMessages(t, h, "claude-gpt-6-astra"); w.Code != http.StatusForbidden {
			t.Fatalf("gateway answered %d, want the 403 relayed", w.Code)
		}
	}
	list, err := creds.List(context.Background(), h.db)
	if err != nil {
		t.Fatal(err)
	}
	if list[0].Status != creds.StatusActive {
		t.Fatalf("gateway credential = %q after sidecar 403s, want active", list[0].Status)
	}
}

func TestPrivatemodeGatewayNeverSuspends(t *testing.T) {
	h, db, id := privatemodeSetup(t, answerWith(http.StatusForbidden, orgDisabledBody))
	h.Suspend = creds.SuspendPolicy{After: 1}
	for range 3 {
		postMessages(t, h, "claude-pm-glm-5.3")
	}
	if got := statusOf(t, db, id); got.Status != creds.StatusActive {
		t.Fatalf("privatemode credential = %q after 403s, want active", got.Status)
	}
}

// Host-level refusals say nothing about the account, so they must never count,
// however many arrive.
func TestHostLevelRefusalsNeverSuspend(t *testing.T) {
	const regionBody = `{"error":{"type":"forbidden","message":"Request not allowed"}}`
	const wafHTML = `<html><head><title>403 Forbidden</title></head><body>blocked</body></html>`
	for _, tc := range []struct{ name, body string }{
		{"region block", regionBody},
		{"edge html", wafHTML},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, cs, db, _ := setupProxy(t, answerWith(http.StatusForbidden, tc.body))
			onlyCredential(t, db, cs)
			h.Suspend = creds.SuspendPolicy{After: 1}
			for range 10 {
				postMessages(t, h, "claude-sonnet-4-5")
			}
			if got := statusOf(t, db, cs[0].ID); got.Status != creds.StatusActive {
				t.Fatalf("host-level 403 suspended the account: %+v", got)
			}
		})
	}
}

func TestErrorClassificationIsBoundedAndCounted(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"plain 401", 401, `{"error":{"type":"authentication_error","message":"x"}}`, "401:authentication_error"},
		{"plain 403", 403, permissionBody, "403:permission_error"},
		{"payment", 402, `{"error":{"type":"billing_error"}}`, "402:billing_error"},
		{"model-scoped 403", 403, modelScopedBody, ""},
		{"forbidden type", 403, `{"error":{"type":"forbidden","message":"Request not allowed"}}`, ""},
		{"html 403", 403, `<html>403 Forbidden</html>`, ""},
		{"html 401", 401, `<html>401</html>`, ""},
		{"request-shaped 400", 400, `{"error":{"type":"invalid_request_error"}}`, ""},
		{"rate limit", 429, `{"error":{"type":"rate_limit_error"}}`, ""},
		{"overloaded", 529, `{"error":{"type":"overloaded_error"}}`, ""},
		{"server error", 500, `{"error":{"type":"api_error"}}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := parseUpstreamError(provider.Anthropic, tc.status, []byte(tc.body), "")
			if got := countedKind(tc.status, f); got != tc.want {
				t.Errorf("countedKind = %q, want %q", got, tc.want)
			}
		})
	}
}
