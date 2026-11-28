package pool

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/p4u/claude-proxy/internal/creds"
	"github.com/p4u/claude-proxy/internal/provider"
	"github.com/p4u/claude-proxy/internal/store"
)

// suspend takes a credential out of selection the way an account-level
// upstream refusal does.
func suspend(t *testing.T, db *store.DB, id string) {
	t.Helper()
	tripped, err := creds.RecordError(context.Background(), db, id, "", true, "organization refused", creds.SuspendPolicy{}, time.Now())
	if err != nil || !tripped {
		t.Fatalf("suspend %s: tripped=%v err=%v", id, tripped, err)
	}
}

// A conversation pinned to a suspended credential moves to a healthy one.
func TestSuspendedPinRebinds(t *testing.T) {
	db, _ := setup(t)
	p := New(db)
	ctx := context.Background()
	first, _, err := p.Bind(ctx, "conv-suspended", provider.Anthropic)
	if err != nil {
		t.Fatal(err)
	}
	suspend(t, db, first.ID)

	next, isNew, err := p.Bind(ctx, "conv-suspended", provider.Anthropic)
	if err != nil || !isNew || next.ID == first.ID {
		t.Fatalf("after suspension: cred %v isNew=%v err=%v, want a rebind to another credential", next, isNew, err)
	}
	if next.Status != creds.StatusActive {
		t.Fatalf("rebound to %q, want active", next.Status)
	}
}

// An account-bound conversation keeps its account, so a suspended one is
// orphaned rather than silently moved.
func TestSuspendedAccountBoundOrphaned(t *testing.T) {
	db, _ := setup(t)
	p := New(db)
	ctx := context.Background()
	first, _, err := p.Bind(ctx, "conv-bound", provider.Anthropic)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE conversations SET account_bound=1 WHERE id=?`, "conv-bound"); err != nil {
		t.Fatal(err)
	}
	suspend(t, db, first.ID)

	if _, _, err := p.Bind(ctx, "conv-bound", provider.Anthropic); err != ErrCredentialOrphaned {
		t.Fatalf("account-bound conversation on a suspended credential: err = %v, want ErrCredentialOrphaned", err)
	}
}

// New conversations never land on a suspended credential.
func TestNewBindsSkipSuspended(t *testing.T) {
	db, cs := setup(t)
	p := New(db)
	suspend(t, db, cs[0].ID)
	suspend(t, db, cs[1].ID)
	for i := range 20 {
		c, _, err := p.Bind(context.Background(), fmt.Sprintf("fresh-%d", i), provider.Anthropic)
		if err != nil {
			t.Fatal(err)
		}
		if c.ID != cs[2].ID {
			t.Fatalf("new conversation bound to suspended credential %s", c.Label)
		}
	}
}
