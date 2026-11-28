package tui

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/p4u/claude-proxy/internal/creds"
	"github.com/p4u/claude-proxy/internal/store"
)

// The d key re-enables a suspended credential and says why it was suspended.
func TestToggleEnablesSuspendedCredential(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c, err := creds.Insert(ctx, db, "acct", "max", "sk-ant-oat-x", "rt-x", time.Now().Add(time.Hour), 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := creds.RecordError(ctx, db, c.ID, "", true, "organization refused", creds.SuspendPolicy{}, time.Now()); err != nil {
		t.Fatal(err)
	}
	suspended, err := creds.Get(ctx, db, c.ID)
	if err != nil {
		t.Fatal(err)
	}

	m := &model{db: db}
	done, ok := m.toggleCred(suspended)().(actionDoneMsg)
	want := "enabled " + c.ID + " (was suspended: organization refused)"
	if !ok || done.err != nil || done.msg != want {
		t.Fatalf("toggle = %+v, want %q", done, want)
	}
	if got, _ := creds.Get(ctx, db, c.ID); got.Status != creds.StatusActive || got.StatusReason != "" {
		t.Fatalf("after toggle = %+v, want active with no reason", got)
	}
}
