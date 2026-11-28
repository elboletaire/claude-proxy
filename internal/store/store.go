package store

import (
	"database/sql"
	"fmt"
	"time"

	_ "modernc.org/sqlite"
)

// maxOpenConns bounds how many connections may contend for the single write
// lock. SQLite serialises writers regardless, so an unbounded pool does not buy
// throughput — it just deepens the queue every writer must outwait within
// busyTimeout. The cap sits comfortably above the number of concurrent readers
// the dashboard's aggregation queries need.
const maxOpenConns = 8

// busyTimeout is how long a blocked writer retries before returning
// SQLITE_BUSY. It must exceed the longest single write in the system; the
// retention janitor deletes in bounded batches specifically so that holds.
const busyTimeout = 15 * time.Second

type DB struct {
	*sql.DB
}

func Open(path string) (*DB, error) {
	// _txlock=immediate makes every explicit transaction take the write lock at
	// BEGIN. Without it, a transaction that reads before it writes (pool.Bind,
	// creds.Delete) pins a read snapshot, and any commit by another connection
	// in the gap makes the later write fail with SQLITE_BUSY_SNAPSHOT —
	// immediately and unconditionally, because no amount of waiting can rescue
	// a stale snapshot. busy_timeout is never consulted for that error, so
	// taking the lock up front is the only fix.
	//
	// synchronous=NORMAL is the standard pairing for WAL: commits stop fsyncing
	// individually (durability narrows to "the last commits may be lost on
	// power loss", never corruption), which shortens every write-lock hold and
	// so shrinks the window in which anyone else can collide.
	dsn := fmt.Sprintf(
		"file:%s?_txlock=immediate"+
			"&_pragma=journal_mode(WAL)"+
			"&_pragma=synchronous(NORMAL)"+
			"&_pragma=busy_timeout(%d)"+
			"&_pragma=foreign_keys(1)",
		path, busyTimeout.Milliseconds())
	sdb, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	sdb.SetMaxOpenConns(maxOpenConns)
	// Idle count matches the open cap: every new connection re-runs the DSN
	// pragmas, so recycling connections is pure overhead here.
	sdb.SetMaxIdleConns(maxOpenConns)
	sdb.SetConnMaxIdleTime(5 * time.Minute)
	if err := sdb.Ping(); err != nil {
		_ = sdb.Close()
		return nil, err
	}
	if _, err := sdb.Exec(schema); err != nil {
		_ = sdb.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	for _, alter := range []string{
		`ALTER TABLE credentials ADD COLUMN subscription_type TEXT`,
		// Legacy subscriptions lack a verified tier; never infer it from weight.
		`ALTER TABLE credentials ADD COLUMN rate_limit_tier TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE credentials ADD COLUMN last_request_at INTEGER`,
		`ALTER TABLE credentials ADD COLUMN request_count INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE credentials ADD COLUMN success_count INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE credentials ADD COLUMN error_count INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE credentials ADD COLUMN weight INTEGER NOT NULL DEFAULT 1`,
		`ALTER TABLE request_log ADD COLUMN model TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE request_log ADD COLUMN input_tokens INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE request_log ADD COLUMN output_tokens INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE request_log ADD COLUMN cache_creation_tokens INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE request_log ADD COLUMN cache_read_tokens INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE user_tokens ADD COLUMN full_capture INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE user_tokens ADD COLUMN limit_output_tokens INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE user_tokens ADD COLUMN limit_window_seconds INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE user_tokens ADD COLUMN block_suggestions INTEGER NOT NULL DEFAULT 0`,
		// Multi-provider support. The DEFAULT is what migrates existing rows:
		// every credential that predates this column is an Anthropic OAuth
		// subscription, so no backfill is needed.
		`ALTER TABLE credentials ADD COLUMN provider TEXT NOT NULL DEFAULT 'anthropic'`,
		// Per-credential endpoint override. Empty = the provider default; set
		// when a provider runs regional clusters and a key is bound to one.
		`ALTER TABLE credentials ADD COLUMN base_url TEXT NOT NULL DEFAULT ''`,
		// Per-credential model catalogue, JSON, for custom Anthropic- or
		// OpenAI-compatible hosts. Empty for registry providers.
		`ALTER TABLE credentials ADD COLUMN models TEXT NOT NULL DEFAULT ''`,
		// Current pin age, not conversation age. Legacy rows use created_at
		// until their first rebind, avoiding an unbounded startup backfill.
		`ALTER TABLE conversations ADD COLUMN bound_at INTEGER NOT NULL DEFAULT 0`,
		// Once a request uses account-scoped resources, even thin helpers must
		// retain that account. Survives pool-state pruning and restarts.
		`ALTER TABLE conversations ADD COLUMN account_bound INTEGER NOT NULL DEFAULT 0`,
		// Historical zeros did not distinguish absent buckets from measured zero.
		// Only new, validated usage readings may establish forecast coverage.
		`ALTER TABLE usage_history ADD COLUMN five_hour_observed INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE usage_history ADD COLUMN seven_day_observed INTEGER NOT NULL DEFAULT 0`,
		// Model-scoped weekly limit from the usage API's limits[] array
		// ("weekly_scoped", e.g. Fable). NULL = none published; the old
		// seven_day_sonnet_* columns are no longer written (the API returns
		// seven_day_sonnet: null).
		`ALTER TABLE usage_history ADD COLUMN seven_day_scoped_pct REAL`,
		`ALTER TABLE usage_history ADD COLUMN seven_day_scoped_resets_at INTEGER`,
		`ALTER TABLE usage_history ADD COLUMN seven_day_scoped_label TEXT`,
		// The member a user token belongs to, set by the claudio browser login
		// (or by an admin). NULL for admin-created tokens; stored lower-cased
		// and trimmed. The index must follow the column for older databases.
		`ALTER TABLE user_tokens ADD COLUMN email TEXT`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_user_tokens_email ON user_tokens(email) WHERE email IS NOT NULL`,
		// Login refresh deadline in Unix seconds. The default 0 means unknown,
		// which is what every row that predates the column reads as.
		`ALTER TABLE credentials ADD COLUMN refresh_expires_at INTEGER NOT NULL DEFAULT 0`,
		// Account-level suspension (creds.RecordError). status_reason is a fixed
		// proxy phrase, never an upstream message; the streak counts consecutive
		// counted errors of one kind, persisted so a restart does not reset it.
		`ALTER TABLE credentials ADD COLUMN status_reason TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE credentials ADD COLUMN status_since INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE credentials ADD COLUMN error_streak INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE credentials ADD COLUMN error_streak_kind TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE credentials ADD COLUMN error_streak_since INTEGER NOT NULL DEFAULT 0`,
		// Subagent spreading is on by default; the DEFAULT turns it on for
		// every user that predates the column.
		`ALTER TABLE user_tokens ADD COLUMN spread_subagents INTEGER NOT NULL DEFAULT 1`,
	} {
		if _, err := sdb.Exec(alter); err != nil && !isDuplicateColumn(err) {
			_ = sdb.Close()
			return nil, fmt.Errorf("migrate %q: %w", alter, err)
		}
	}
	// A failed refresh no longer produces "expired": it is either a rejection
	// (revoked) or transient (status unchanged). Legacy rows go back to active
	// so the refresher and the 401 path judge their tokens again.
	if _, err := sdb.Exec(`UPDATE credentials SET status='active' WHERE status='expired' AND provider='anthropic'`); err != nil {
		_ = sdb.Close()
		return nil, fmt.Errorf("heal expired credentials: %w", err)
	}
	// Must follow the bound_at migration for databases created before it existed.
	if _, err := sdb.Exec(`CREATE INDEX IF NOT EXISTS idx_conversations_bound_at ON conversations(bound_at)`); err != nil {
		_ = sdb.Close()
		return nil, fmt.Errorf("index conversation binding times: %w", err)
	}
	return &DB{sdb}, nil
}

func isDuplicateColumn(err error) bool {
	s := err.Error()
	return contains(s, "duplicate column name") || contains(s, "already exists")
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
