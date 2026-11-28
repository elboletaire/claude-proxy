package webui

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/p4u/claude-proxy/internal/creds"
)

const testSuspendReason = "Anthropic: organization does not allow Claude subscription (OAuth) access (org setting or past-due payment)"

// A suspended credential names its reason and when it began; /enable clears
// both, and the overview counts a suspended credential as errored.
func TestSuspendedCredentialFieldsAndEnable(t *testing.T) {
	ctx := context.Background()
	db, h := newTestServer(t)
	cookie := loginCookie(t, h)
	c, err := creds.Insert(ctx, db, "suspended", "team", "sk-ant-oat-s", "ref-s", time.Now().Add(time.Hour), 5)
	if err != nil {
		t.Fatal(err)
	}
	since := time.Now().Add(-time.Hour).Truncate(time.Second)
	if _, err := creds.RecordError(ctx, db, c.ID, "", true, testSuspendReason, creds.DefaultSuspendPolicy, since); err != nil {
		t.Fatal(err)
	}

	byID := func() map[string]any {
		t.Helper()
		rec := do(t, h, http.MethodGet, "/api/credentials", "", cookie)
		var list []map[string]any
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &list) != nil {
			t.Fatalf("list = %d %s", rec.Code, rec.Body.String())
		}
		for _, v := range list {
			if v["id"] == c.ID {
				return v
			}
		}
		t.Fatalf("credential %s missing from list", c.ID)
		return nil
	}

	v := byID()
	if v["status"] != "suspended" || v["status_reason"] != testSuspendReason || v["status_since"] != since.UTC().Format(time.RFC3339) {
		t.Fatalf("suspended credential = %v", v)
	}

	ov := do(t, h, http.MethodGet, "/api/overview?period=1h", "", cookie)
	var overview struct {
		Credentials map[string]int64 `json:"credentials"`
	}
	if ov.Code != http.StatusOK || json.Unmarshal(ov.Body.Bytes(), &overview) != nil {
		t.Fatalf("overview = %d %s", ov.Code, ov.Body.String())
	}
	if overview.Credentials["errored"] != 1 {
		t.Fatalf("errored = %d, want 1 (suspended counts as errored): %v", overview.Credentials["errored"], overview.Credentials)
	}

	if rec := do(t, h, http.MethodPost, "/api/credentials/"+c.ID+"/enable", "", cookie); rec.Code != http.StatusOK {
		t.Fatalf("enable = %d %s", rec.Code, rec.Body.String())
	}
	v = byID()
	if v["status"] != "active" {
		t.Fatalf("status after enable = %v", v["status"])
	}
	for _, field := range []string{"status_reason", "status_since"} {
		if _, ok := v[field]; ok {
			t.Fatalf("%s survives /enable: %v", field, v)
		}
	}
}
