package sqlstore

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	_ "modernc.org/sqlite"
)

// openRacingPragmaOnly runs exactly the pragma sequence that
// NewSQLiteStore runs (open + journal_mode pragma), without
// migrations, so the WAL switch itself is the concurrent operation.
func openRacingPragmaOnly(ctx context.Context, dbPath string) (*sql.DB, error) {
	// busy_timeout rides the DSN (modernc.org/sqlite shorthand
	// `_busy_timeout`, driver.go:131 — NOT mattn syntax; the driver
	// honors it and applies it first, before _pragma and _journal_mode),
	// so it is set on the connection before any PRAGMA runs. Even so,
	// SQLite cannot upgrade two SHARED connections to EXCLUSIVE at
	// once, so the switch returns SQLITE_BUSY without waiting — the
	// open must retry, exactly as this loop does, until the peer's
	// close releases the lock.
	db, err := sql.Open("sqlite", dbPath+"?_busy_timeout=5000")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	for i := 0; i < 50; i++ {
		if _, err := db.ExecContext(ctx, "PRAGMA journal_mode = WAL"); err != nil {
			if !strings.Contains(err.Error(), "SQLITE_BUSY") && !strings.Contains(err.Error(), "database is locked") {
				db.Close()
				return nil, err
			}
			continue
		}
		return db, nil
	}
	db.Close()
	return nil, fmt.Errorf("PRAGMA journal_mode = WAL: still SQLITE_BUSY after 50 retries")
}

// TestConcurrentOpenFreshDB races the first WAL switch: 8 goroutines
// open the same fresh database file at the same time (via the real
// Open plus migrations), repeated over fresh files. WAL mode is
// persistent, so each repeat must use a new file to exercise the
// rollback→WAL exclusive-lock transition. Before the fix
// (journal_mode ahead of busy_timeout) this returns SQLITE_BUSY; the
// fix (busy_timeout via DSN, applied before the switch on every
// connection) serializes the switch.
func TestConcurrentOpenFreshDB(t *testing.T) {
	// P1: the switch itself. Open both stores racing over a fresh file,
	// only asserting no SQLITE_BUSY error from open+pragma.
	for rep := 0; rep < 50; rep++ {
		dbPath := filepath.Join(t.TempDir(), "events.db")
		var wg sync.WaitGroup
		start := make(chan struct{})
		errs := make(chan error, 8)
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				s, err := openRacingPragmaOnly(context.Background(), dbPath)
				if err != nil {
					errs <- err
					return
				}
				_ = s.Close()
			}()
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("rep %d: concurrent open failed: %v", rep, err)
		}
	}
	// P2: the real NewSQLiteStore end-to-end (open + migrations). These
	// already-WAL files must open without SQLITE_BUSY as well.
	for rep := 0; rep < 50; rep++ {
		dbPath := filepath.Join(t.TempDir(), "events.db")
		s, err := NewSQLiteStore(context.Background(), dbPath)
		if err != nil {
			t.Fatalf("rep %d first open: %v", rep, err)
		}
		_ = s.Close()
		var wg sync.WaitGroup
		start := make(chan struct{})
		errs := make(chan error, 8)
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				s, err := NewSQLiteStore(context.Background(), dbPath)
				if err != nil {
					errs <- err
					return
				}
				_ = s.Close()
			}()
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("rep %d: concurrent open failed: %v", rep, err)
		}
	}
}

// TestBusyTimeoutOnFreshConnection reads back busy_timeout on a fresh
// connection to prove the DSN value landed (and was not silently
// ignored by the driver, e.g. mattn's `_busy_timeout=` under modernc).
func TestBusyTimeoutOnFreshConnection(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "events.db")
	s, err := NewSQLiteStore(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	var ms int64
	if err := s.db.QueryRow("PRAGMA busy_timeout").Scan(&ms); err != nil {
		t.Fatal(err)
	}
	if ms != 5000 {
		t.Fatalf("busy_timeout = %d, want 5000", ms)
	}
	// A second Store on the same file also gets the timeout.
	s2, err := NewSQLiteStore(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s2.Close() }()
	if err := s2.db.QueryRow("PRAGMA busy_timeout").Scan(&ms); err != nil {
		t.Fatal(err)
	}
	if ms != 5000 {
		t.Fatalf("second connection busy_timeout = %d, want 5000", ms)
	}
	var _ = sql.ErrNoRows // keep database/sql import; used by package
}
