// Package sqlstore implements sessionhost.Store backed by SQLite (P1).
//
// It replaces the P0 in-memory MemLog for production use. The Store interface
// (EventAppender + EventLog) is unchanged; the host injects SQLiteStore via
// WithStore. SessionCreated appends atomically create the sessions row + first
// event in one transaction; all other appends require an existing session row
// (enforced by the composite FK and a tenant-qualified UPDATE).
//
// The store uses modernc.org/sqlite (pure Go, no CGO) with WAL journaling and
// a single connection (SetMaxOpenConns(1)). PRAGMAs (foreign_keys, busy_timeout,
// journal_mode) are applied on every Open. The encoding column on events is
// 'json-v1' (PayloadEncoding); the reader dispatches on this value.
package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/treeol/wakil/internal/core"
	"github.com/treeol/wakil/internal/core/event"
	"github.com/treeol/wakil/internal/scrub"
	"github.com/treeol/wakil/internal/store/migrations"

	_ "modernc.org/sqlite"
)

// DSN builds a SQLite DSN for dbPath with the given raw query (e.g.
// _pragma entries), escaping path characters that would otherwise be
// interpreted as URI syntax (?, #, %, spaces). Relative paths are
// resolved to absolute paths via filepath.Abs so later
// working-directory changes cannot redirect the database.
func DSN(dbPath, rawQuery string) string {
	if dbPath == ":memory:" {
		if rawQuery == "" {
			return ":memory:"
		}
		return "file::memory:?" + rawQuery
	}
	if strings.HasPrefix(dbPath, "file:") {
		if rawQuery == "" {
			return dbPath
		}
		sep := "&"
		if !strings.Contains(dbPath, "?") {
			sep = "?"
		}
		return dbPath + sep + rawQuery
	}
	if dbPath != "" {
		if absPath, err := filepath.Abs(dbPath); err == nil {
			dbPath = absPath
		}
	}
	slashPath := filepath.ToSlash(dbPath)
	if slashPath != "" && !strings.HasPrefix(slashPath, "/") {
		slashPath = "/" + slashPath
	}
	return (&url.URL{Scheme: "file", Path: slashPath, RawQuery: rawQuery}).String()
}

// SQLiteStore implements sessionhost.Store backed by SQLite.
type SQLiteStore struct {
	db       *sql.DB
	mu       sync.Mutex     // serializes appends (defense-in-depth; SetMaxOpenConns(1) also serializes)
	scrubber scrub.Scrubber // applies secret scrubbing to event payloads before persistence (P4g)
}

// NewSQLiteStore opens (or creates) a SQLite database at dbPath, applies
// pending migrations, and returns a ready-to-use store. The caller owns the
// store and must call Close when done.
func NewSQLiteStore(ctx context.Context, dbPath string) (*SQLiteStore, error) {
	dir := filepath.Dir(dbPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("sqlstore: create db directory: %w", err)
	}

	// busy_timeout is set via the DSN (_busy_timeout, modernc shorthand)
	// so every pooled connection gets it BEFORE the WAL switch, which is
	// persistent (stored in the DB file) and needs an exclusive lock:
	// concurrent openers racing the first WAL switch would otherwise
	// fail with SQLITE_BUSY on an unprotected connection. busy_timeout
	// alone does not wait on the switch — two SHARED connections cannot
	// upgrade to EXCLUSIVE together, so SQLite returns SQLITE_BUSY
	// immediately — so the switch is retried until the peer's close
	// releases the lock.
	db, err := sql.Open("sqlite", DSN(dbPath, "_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)"))
	if err != nil {
		return nil, fmt.Errorf("sqlstore: open db: %w", err)
	}
	// Single connection: serializes all access and avoids pool-related
	// "database is locked" errors. Volume is negligible for P1's few-session
	// embedded mode.
	db.SetMaxOpenConns(1)

	// Per-connection pragmas (busy_timeout, foreign_keys, synchronous) arrive
	// via the DSN above so every pooled connection inherits them across resets.
	// PRAGMA journal_mode is persistent (stored in the DB file) and needs an
	// exclusive lock; it is retried on SQLITE_BUSY because busy_timeout alone
	// does not wait when two SHARED connections race the SHARED→EXCLUSIVE
	// upgrade.
	if err := ExecPragmaWithBusyRetry(ctx, db, "PRAGMA journal_mode = WAL"); err != nil {
		db.Close()
		return nil, fmt.Errorf("sqlstore: set pragma %q: %w", "PRAGMA journal_mode = WAL", err)
	}

	if err := migrations.Apply(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("sqlstore: apply migrations: %w", err)
	}
	if err := TightenSQLitePerms(dbPath); err != nil {
		db.Close()
		return nil, fmt.Errorf("sqlstore: tighten perms: %w", err)
	}

	return &SQLiteStore{db: db}, nil
}

// TightenSQLitePerms enforces 0o600 permissions on dbPath and any existing
// -wal/-shm sidecar files, ignoring os.ErrNotExist. It never chmods parent
// directories.
func TightenSQLitePerms(dbPath string) error {
	for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		if err := os.Chmod(p, 0o600); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("chmod %s: %w", p, err)
		}
	}
	return nil
}

// ExecPragmaWithBusyRetry runs a PRAGMA, retrying on SQLITE_BUSY with a
// bounded backoff. Concurrent openers racing the WAL switch all hold
// SHARED locks, so SQLite cannot grant the EXCLUSIVE the switch needs
// and returns SQLITE_BUSY immediately — busy_timeout does not wait in
// that case, so the caller must retry until the peer's close releases
// the lock. The backoff starts at 10 ms, doubles up to 200 ms, and is
// bounded by an overall 5 s deadline; the context is respected, and
// only SQLITE_BUSY/SQLITE_LOCKED errors are retried (any other error
// is returned immediately). Sleeping is injectable via
// execPragmaWithBusyRetry for tests.
func ExecPragmaWithBusyRetry(ctx context.Context, db *sql.DB, pragma string) error {
	return execPragmaWithBusyRetry(ctx,
		func() error { _, err := db.ExecContext(ctx, pragma); return err },
		sleepCtx, 5*time.Second)
}

// execPragmaWithBusyRetry is the injectable core of
// ExecPragmaWithBusyRetry: try runs one PRAGMA attempt, sleep waits
// for the backoff interval and reports context cancellation. It
// retries only on SQLITE_BUSY/SQLITE_LOCKED, starts the delay at
// 10 ms, doubles it up to 200 ms, never lets total slept time exceed
// the deadline, and returns ctx.Err() when the context is cancelled.
func execPragmaWithBusyRetry(ctx context.Context, try func() error, sleep func(ctx context.Context, d time.Duration) error, deadline time.Duration) error {
	var lastErr error
	delay := 10 * time.Millisecond
	var slept time.Duration
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := try(); err != nil {
			lastErr = err
			if !isBusyErr(err) {
				return err
			}
		} else {
			return nil
		}
		if slept+delay > deadline {
			return fmt.Errorf("busy-retry deadline exceeded (slept %v): %w", slept, lastErr)
		}
		if err := sleep(ctx, delay); err != nil {
			return err
		}
		slept += delay
		delay *= 2
		if delay > 200*time.Millisecond {
			delay = 200 * time.Millisecond
		}
	}
}

// sleepCtx sleeps for d or until ctx is done, returning ctx.Err().
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// isBusyErr reports whether err is a SQLITE_BUSY ("database is locked").
func isBusyErr(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "SQLITE_BUSY") || strings.Contains(msg, "database is locked")
}

// WithScrubber sets a scrubber to apply to event payloads before persistence.
// If not called, no scrubbing is applied (the default for backward compatibility).
func (s *SQLiteStore) WithScrubber(sc scrub.Scrubber) *SQLiteStore {
	if sc == nil {
		s.scrubber = scrub.NoOp()
	} else {
		s.scrubber = sc
	}
	return s
}

// Close releases the database handle.
func (s *SQLiteStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// DB returns the underlying *sql.DB. Used by the token store (P4c) to share
// the same database connection for auth queries (join_tokens, web_sessions).
// The caller must not close the returned handle — it is owned by the store.
func (s *SQLiteStore) DB() *sql.DB {
	if s == nil {
		return nil
	}
	return s.db
}

// Append implements core.EventAppender. It validates the draft, rejects
// ephemeral drafts, and atomically assigns the next sequence and persists the
// event. For KindSessionCreated, it also inserts the sessions row in the same
// transaction. For all other kinds, it requires an existing session row
// (enforced by a tenant-qualified UPDATE + the composite FK).
func (s *SQLiteStore) Append(ctx context.Context, draft event.Event) (event.Event, error) {
	if err := ctx.Err(); err != nil {
		return event.Event{}, err
	}
	if err := draft.ValidateDraft(); err != nil {
		return event.Event{}, err
	}
	if draft.Kind.Class() == event.ClassEphemeral {
		return event.Event{}, fmt.Errorf("sqlstore: append rejected ephemeral kind %q (durable log only)", draft.Kind)
	}

	// Scrub the payload before marshaling (P4g). We marshal first, then
	// scrub the JSON bytes, then store the scrubbed JSON. This is more
	// comprehensive than field-by-field scrubbing — it catches secrets in
	// any field, not just a cherry-picked list.
	rawBytes, err := event.MarshalPayload(draft.Kind, draft.Payload)
	if err != nil {
		return event.Event{}, err
	}
	payloadBytes := rawBytes
	if s.scrubber != nil {
		payloadBytes = []byte(s.scrubber.Scrub(string(rawBytes)))
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if draft.Kind == event.KindSessionCreated {
		return s.appendSessionCreated(ctx, draft, payloadBytes)
	}
	return s.appendEvent(ctx, draft, payloadBytes)
}

// appendSessionCreated atomically inserts the sessions row and the first event
// (seq=1) in one transaction.
func (s *SQLiteStore) appendSessionCreated(ctx context.Context, draft event.Event, payloadBytes []byte) (event.Event, error) {
	sc, ok := draft.Payload.(event.SessionCreated)
	if !ok {
		// The payload should already be validated by ValidateDraft, but a
		// pointer form would reach here. Normalize via type switch.
		if ptr, ok2 := draft.Payload.(*event.SessionCreated); ok2 && ptr != nil {
			sc = *ptr
		} else {
			return event.Event{}, fmt.Errorf("sqlstore: SessionCreated payload type %T is not event.SessionCreated", draft.Payload)
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return event.Event{}, fmt.Errorf("sqlstore: begin tx: %w", err)
	}
	defer tx.Rollback()

	// Insert the sessions row with last_seq=1.
	_, err = tx.ExecContext(ctx, `INSERT INTO sessions (id, tenant_id, workspace, created_by, created_at, last_seq)
		VALUES (?, ?, ?, ?, ?, 1)`,
		string(draft.SessionID),
		string(draft.TenantID),
		string(sc.WorkspaceID),
		string(sc.CreatedBy),
		draft.Ts.UnixNano(),
	)
	if err != nil {
		// PK violation = duplicate session creation.
		return event.Event{}, fmt.Errorf("sqlstore: insert session: %w", err)
	}

	committed := draft
	committed.Seq = 1

	// Insert the event row with seq=1.
	_, err = tx.ExecContext(ctx, `INSERT INTO events (tenant_id, session_id, seq, ts, kind, payload, encoding)
		VALUES (?, ?, 1, ?, ?, ?, ?)`,
		string(draft.TenantID),
		string(draft.SessionID),
		draft.Ts.UnixNano(),
		string(draft.Kind),
		payloadBytes,
		event.PayloadEncoding,
	)
	if err != nil {
		return event.Event{}, fmt.Errorf("sqlstore: insert session_created event: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return event.Event{}, fmt.Errorf("sqlstore: commit session_created: %w", err)
	}
	return committed, nil
}

// appendEvent increments last_seq and inserts the event in one transaction.
// The session must already exist and the tenant must match.
func (s *SQLiteStore) appendEvent(ctx context.Context, draft event.Event, payloadBytes []byte) (event.Event, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return event.Event{}, fmt.Errorf("sqlstore: begin tx: %w", err)
	}
	defer tx.Rollback()

	// Tenant-qualified UPDATE: fails (RowsAffected=0) if the session doesn't
	// exist or the tenant doesn't match.
	result, err := tx.ExecContext(ctx,
		"UPDATE sessions SET last_seq = last_seq + 1 WHERE id = ? AND tenant_id = ?",
		string(draft.SessionID), string(draft.TenantID))
	if err != nil {
		return event.Event{}, fmt.Errorf("sqlstore: update last_seq: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return event.Event{}, fmt.Errorf("sqlstore: rows affected: %w", err)
	}
	if affected != 1 {
		return event.Event{}, fmt.Errorf("%w: session %s not found for tenant %s",
			core.ErrSessionNotFound, draft.SessionID, draft.TenantID)
	}

	// Read the assigned seq.
	var seq uint64
	if err := tx.QueryRowContext(ctx,
		"SELECT last_seq FROM sessions WHERE id = ? AND tenant_id = ?",
		string(draft.SessionID), string(draft.TenantID)).Scan(&seq); err != nil {
		return event.Event{}, fmt.Errorf("sqlstore: read last_seq: %w", err)
	}

	committed := draft
	committed.Seq = event.Seq(seq)

	// Insert the event row.
	_, err = tx.ExecContext(ctx, `INSERT INTO events (tenant_id, session_id, seq, ts, kind, payload, encoding)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		string(draft.TenantID),
		string(draft.SessionID),
		seq,
		draft.Ts.UnixNano(),
		string(draft.Kind),
		payloadBytes,
		event.PayloadEncoding,
	)
	if err != nil {
		return event.Event{}, fmt.Errorf("sqlstore: insert event: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return event.Event{}, fmt.Errorf("sqlstore: commit: %w", err)
	}
	return committed, nil
}

// Read implements core.EventLog. It returns durable events with seq > after,
// ascending by seq, up to limit entries. limit <= 0 means no limit.
func (s *SQLiteStore) Read(ctx context.Context, sessionID event.SessionID, after event.Seq, limit int) ([]event.Event, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Build the query with optional LIMIT. When limit <= 0, omit the clause.
	// (SQLite LIMIT 0 returns zero rows; LIMIT -1 is invalid. Omitting the
	// clause returns all matching rows.)
	q := `SELECT tenant_id, session_id, seq, ts, kind, payload, encoding
		FROM events
		WHERE session_id = ? AND seq > ?
		ORDER BY seq ASC`
	var args []any
	args = append(args, string(sessionID), uint64(after))
	if limit > 0 {
		q += " LIMIT ?"
		args = append(args, limit)
	}

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("sqlstore: read: %w", err)
	}
	defer rows.Close()

	var out []event.Event
	for rows.Next() {
		var tenantID, sessID, kind, encoding string
		var seq, ts int64
		var payloadBytes []byte
		if err := rows.Scan(&tenantID, &sessID, &seq, &ts, &kind, &payloadBytes, &encoding); err != nil {
			return nil, fmt.Errorf("sqlstore: scan event: %w", err)
		}

		// Dispatch on encoding.
		if encoding != event.PayloadEncoding {
			return nil, fmt.Errorf("sqlstore: unknown encoding %q for event %s/%d", encoding, sessID, seq)
		}

		// Unmarshal the payload.
		payload, err := event.UnmarshalPayload(event.Kind(kind), payloadBytes)
		if err != nil {
			return nil, fmt.Errorf("sqlstore: decode payload for %s/%d: %w", sessID, seq, err)
		}

		ev := event.Event{
			TenantID:  event.TenantID(tenantID),
			SessionID: event.SessionID(sessID),
			Seq:       event.Seq(seq),
			Ts:        time.Unix(0, ts),
			Kind:      event.Kind(kind),
			Payload:   payload,
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// LastSeq implements core.EventLog. It returns the highest committed durable
// seq for the session, or 0 if none (or the session does not exist).
func (s *SQLiteStore) LastSeq(ctx context.Context, sessionID event.SessionID) (event.Seq, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	var seq int64
	err := s.db.QueryRowContext(ctx,
		"SELECT last_seq FROM sessions WHERE id = ?",
		string(sessionID)).Scan(&seq)
	if err == sql.ErrNoRows {
		return 0, nil // session doesn't exist → 0 (matches MemLog contract)
	}
	if err != nil {
		return 0, fmt.Errorf("sqlstore: last_seq: %w", err)
	}
	return event.Seq(seq), nil
}

// Compile-time proof that SQLiteStore implements sessionhost.Store.
var _ interface {
	core.EventAppender
	core.EventLog
} = (*SQLiteStore)(nil)

// ErrStoreClosed is returned by operations on a closed store. (Not currently
// reachable — Close just closes the *sql.DB — but defined for future use.)
var ErrStoreClosed = errors.New("sqlstore: store closed")
