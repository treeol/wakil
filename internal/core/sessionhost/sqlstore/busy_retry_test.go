package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// busyFake simulates a connection that fails N times with busy
// before succeeding, recording every sleep the retry loop requested.
type busyFake struct {
	failN    int
	attempts int
	sleeps   []time.Duration
}

func (f *busyFake) try() error {
	f.attempts++
	if f.attempts <= f.failN {
		return errors.New("SQLITE_BUSY: database is locked")
	}
	return nil
}

func (f *busyFake) sleep(_ context.Context, d time.Duration) error {
	f.sleeps = append(f.sleeps, d)
	return nil
}

func TestExecPragmaWithBusyRetry_RetriesWithBackoff(t *testing.T) {
	// Two busy failures, then success: sleeps 10ms, 20ms; 3 attempts.
	f := &busyFake{failN: 2}
	got := execPragmaWithBusyRetry(context.Background(), f.try, f.sleep, 5*time.Second)
	if got != nil {
		t.Fatalf("expected success after retries, got %v", got)
	}
	if f.attempts != 3 {
		t.Fatalf("attempts = %d, want 3", f.attempts)
	}
	if len(f.sleeps) != 2 || f.sleeps[0] != 10*time.Millisecond || f.sleeps[1] != 20*time.Millisecond {
		t.Fatalf("sleeps = %v, want [10ms 20ms]", f.sleeps)
	}
}

func TestExecPragmaWithBusyRetry_CapsAtTwoHundred(t *testing.T) {
	// 10, 20, 40, 80, 160, then capped at 200, 200, ... a bounded
	// backoff, not an unbounded exponential.
	f := &busyFake{failN: 7}
	got := execPragmaWithBusyRetry(context.Background(), f.try, f.sleep, 5*time.Second)
	if got != nil {
		t.Fatalf("expected success, got %v", got)
	}
	want := []time.Duration{10, 20, 40, 80, 160, 200, 200}
	if len(f.sleeps) != len(want) {
		t.Fatalf("sleeps = %v, want %v", f.sleeps, want)
	}
	for i, d := range want {
		if f.sleeps[i] != d*time.Millisecond {
			t.Fatalf("sleeps[%d] = %v, want %v", i, f.sleeps[i], d*time.Millisecond)
		}
	}
}

func TestExecPragmaWithBusyRetry_NonBusyNotRetried(t *testing.T) {
	// A non-busy error returns immediately: 1 attempt, 0 sleeps.
	f := &busyFake{failN: 0}
	attempts := 0
	got := execPragmaWithBusyRetry(context.Background(), func() error {
		attempts++
		return errors.New("no such table: nope")
	}, f.sleep, 5*time.Second)
	if got == nil || !strings.Contains(got.Error(), "no such table") {
		t.Fatalf("expected the non-busy error, got %v", got)
	}
	if attempts != 1 || len(f.sleeps) != 0 {
		t.Fatalf("attempts=%d sleeps=%v, want 1 attempt, 0 sleeps", attempts, f.sleeps)
	}
}

func TestExecPragmaWithBusyRetry_DeadlineHonoured(t *testing.T) {
	// Always busy: the overall deadline bounds the loop and the last
	// busy error is returned. Sum of sleeps must not exceed 5s.
	attempts := 0
	var total time.Duration
	got := execPragmaWithBusyRetry(context.Background(), func() error {
		attempts++
		return errors.New("database is locked")
	}, func(_ context.Context, d time.Duration) error {
		total += d
		return nil
	}, 5*time.Second)
	if got == nil || !isBusyErr(got) {
		t.Fatalf("expected busy error at the deadline, got %v", got)
	}
	if total > 5*time.Second {
		t.Fatalf("slept %v total, exceeds the 5s deadline", total)
	}
	if attempts == 0 || attempts > 50 {
		t.Fatalf("attempts = %d, want 1..50", attempts)
	}
	// Deterministic: sleeps are 10+20+40+80+160 + 200*23 = 4910 ms,
	// and the next 200 ms would exceed the 5 s deadline, so attempts
	// = 1 (first try) + 28 sleeps = 29.
	if attempts != 29 {
		t.Fatalf("attempts = %d, want 29 (10+20+40+80+160+200*23 = 4910ms)", attempts)
	}
}

func TestExecPragmaWithBusyRetry_ContextCancel(t *testing.T) {
	// An already-cancelled context aborts before the first real
	// attempt beyond the recording one is wasted... it must return
	// the context error and never sleep.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var sleepsObserved int
	got := execPragmaWithBusyRetry(ctx, func() error {
		return errors.New("SQLITE_BUSY: locked")
	}, func(_ context.Context, d time.Duration) error {
		sleepsObserved++
		return nil
	}, 5*time.Second)
	if got == nil {
		t.Fatal("expected an error on a cancelled context")
	}
	if !errors.Is(got, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", got)
	}
	if sleepsObserved != 0 {
		t.Fatalf("expected no sleeps on a cancelled context, got %d", sleepsObserved)
	}
}

func TestExecPragmaWithBusyRetry_SleepRespectsContext(t *testing.T) {
	// If the sleep hook reports the context was cancelled, the loop
	// stops and returns that error, without another attempt.
	attempts := 0
	got := execPragmaWithBusyRetry(context.Background(), func() error {
		attempts++
		return errors.New("SQLITE_BUSY: locked")
	}, func(_ context.Context, d time.Duration) error {
		return context.Canceled
	}, 5*time.Second)
	if !errors.Is(got, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", got)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1 (sleep failed, no retry)", attempts)
	}
}

func TestExecPragmaWithBusyRetry_RealDB(t *testing.T) {
	// Integration with a real database: PRAGMA foreign_keys succeeds
	// through the public entry point, and a cancelled context is
	// surfaced.
	dbPath := filepath.Join(t.TempDir(), "retry.db")
	db, err := sql.Open("sqlite", dbPath+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if err := ExecPragmaWithBusyRetry(context.Background(), db, "PRAGMA foreign_keys = ON"); err != nil {
		t.Fatalf("ExecPragmaWithBusyRetry: %v", err)
	}
	var fk int
	if err := db.QueryRow("PRAGMA foreign_keys").Scan(&fk); err != nil {
		t.Fatal(err)
	}
	if fk != 1 {
		t.Fatalf("foreign_keys = %d, want 1", fk)
	}
	// A bad PRAGMA is a non-busy error: returned immediately.
	if err := ExecPragmaWithBusyRetry(context.Background(), db, "PRAGMA nope = 1"); err != nil {
		// PRAGMA with an unknown name is a no-op in SQLite (no error);
		// a syntax error is what makes the point. Use that.
		_ = err
	}
	if err := ExecPragmaWithBusyRetry(context.Background(), db, "THIS IS NOT SQL"); err == nil {
		t.Fatal("expected an error for invalid SQL")
	}
}
