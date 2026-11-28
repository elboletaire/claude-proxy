package creds

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestOrgUUID(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
		err    error
	}{
		{name: "uuid", status: http.StatusOK, body: `{"organization":{"uuid":"org-1"}}`, want: "org-1"},
		{name: "unauthorized", status: http.StatusUnauthorized, body: `{}`, err: ErrTokenRejected},
		{name: "no uuid", status: http.StatusOK, body: `{"organization":{}}`},
		{name: "server error", status: http.StatusInternalServerError, body: `oops`},
		{name: "not json", status: http.StatusOK, body: `<html>`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.Header.Get("Authorization"); got != "Bearer tok" {
					t.Errorf("authorization %q", got)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			old := ProfileURL
			ProfileURL = srv.URL
			defer func() { ProfileURL = old }()

			got, err := OrgUUID(context.Background(), &http.Client{CheckRedirect: RefuseRedirects}, "tok")
			if tc.err != nil {
				if !errors.Is(err, tc.err) {
					t.Fatalf("err = %v, want %v", err, tc.err)
				}
				return
			}
			if tc.want == "" {
				if err == nil {
					t.Fatalf("uuid %q, want error", got)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("OrgUUID = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}
