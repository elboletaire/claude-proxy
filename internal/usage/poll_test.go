package usage

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/p4u/claude-proxy/internal/creds"
	"github.com/p4u/claude-proxy/internal/store"
)

type pollTransport func(*http.Request) (*http.Response, error)

func (f pollTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The poller asks the usage API for every credential except a suspended one.
func TestPollSkipsSuspendedCredentials(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := creds.Insert(ctx, db, "active", "max", "sk-ant-oat-a", "rt-a", time.Now().Add(time.Hour), 1); err != nil {
		t.Fatal(err)
	}
	suspended, err := creds.Insert(ctx, db, "suspended", "max", "sk-ant-oat-s", "rt-s", time.Now().Add(time.Hour), 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := creds.RecordError(ctx, db, suspended.ID, "", true, "org", creds.SuspendPolicy{}, time.Now()); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	asked := map[string]bool{}
	p := NewPoller(db, slog.New(slog.NewTextHandler(io.Discard, nil)))
	p.client = &http.Client{Transport: pollTransport(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		asked[r.Header.Get("Authorization")] = true
		mu.Unlock()
		return nil, errors.New("offline")
	})}
	p.poll(ctx)

	if !asked["Bearer sk-ant-oat-a"] {
		t.Fatal("the active credential was not polled")
	}
	if asked["Bearer sk-ant-oat-s"] {
		t.Fatal("the suspended credential was polled")
	}
}
