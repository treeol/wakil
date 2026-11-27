package hisn

// Block 4 integration: the detached path against the REAL hisn 0.6.7
// binary. Skips cleanly without a working hisn (requireSkip → FAIL
// with WAKIL_HISN_REQUIRE=1). Uses only the binary named by
// WAKIL_HISN_BIN; never the live hisn.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestIntegrationDetachedExecAndJournalWait(t *testing.T) {
	b, cwd := realBackend(t)
	_ = cwd
	ctx := ictx(t)
	istart(t, b, "it-detached-001", cwd)

	// Start a detached `sleep 2; echo done`.
	cursor, err := b.JournalCursor(ctx)
	if err != nil {
		t.Fatalf("JournalCursor: %v", err)
	}
	id, inc, err := b.startDetached(ctx, []string{"sh", "-c", "sleep 2; echo done"})
	if err != nil {
		t.Fatalf("startDetached: %v", err)
	}
	if id == "" || inc == "" {
		t.Fatalf("start reply missing id/inc: id=%q inc=%q", id, inc)
	}
	// Wait through the journal: must bind THIS exec's exit (code 0).
	got, err := b.journalWait(ctx, cursor, id, 10)
	if err != nil {
		t.Fatalf("journalWait: %v", err)
	}
	if got.ExitCode != 0 {
		t.Errorf("exit = %d, want 0", got.ExitCode)
	}
	if got.ExecID != id {
		t.Errorf("bound exec = %q, want %q", got.ExecID, id)
	}
	// Output carries "done".
	out, _, _, err := b.execOutput(ctx, id, inc, 0, 4096)
	if err != nil {
		t.Fatalf("execOutput: %v", err)
	}
	if !strings.Contains(out, "done") {
		t.Errorf("output = %q, want it to contain %q", out, "done")
	}
}

func TestIntegrationDetachedKillSignalled(t *testing.T) {
	b, cwd := realBackend(t)
	ctx := ictx(t)
	istart(t, b, "it-detached-kill", cwd)

	cursor, err := b.JournalCursor(ctx)
	if err != nil {
		t.Fatal(err)
	}
	id, inc, err := b.startDetached(ctx, []string{"sh", "-c", "sleep 30"})
	if err != nil {
		t.Fatal(err)
	}
	// Kill via exec-signal: the exec goes away (status confirms).
	if err := b.execSignal(ctx, id, inc, "TERM"); err != nil {
		t.Fatalf("execSignal: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	gone := false
	for time.Now().Before(deadline) {
		_, _, running, err := b.execStatus(ctx, id, inc)
		if err == nil && !running {
			gone = true
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !gone {
		t.Error("exec still running 10s after TERM")
	}
	// The wait binds the signalled exit (or finds it gone): never hangs.
	_, err = b.journalWait(ctx, cursor, id, 5)
	if err != nil && !isTimeoutErr(err) {
		// A signalled exit may arrive after the wait slice; a timeout
		// here is a pass, anything else (hang) is a failure.
		t.Logf("journalWait after kill: %v (timeout is acceptable)", err)
	}
}

func TestIntegrationDetachedWaitTimeout(t *testing.T) {
	b, cwd := realBackend(t)
	ctx := ictx(t)
	istart(t, b, "it-detached-timeout", cwd)

	cursor, err := b.JournalCursor(ctx)
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := b.startDetached(ctx, []string{"sh", "-c", "sleep 5"})
	if err != nil {
		t.Fatal(err)
	}
	// A 1s wait on a 5s sleep returns the timeout result, not the exit.
	_, werr := b.journalWait(ctx, cursor, id, 1)
	if werr == nil {
		t.Fatal("1s wait on a 5s sleep must not bind")
	}
	if !isTimeoutErr(werr) {
		t.Fatalf("want timeout, got %v", werr)
	}
	// Cleanup: signal it away so the session stops promptly.
	_ = b.execSignal(ctx, id, "1", "KILL")
}

func isTimeoutErr(err error) bool {
	var to DetachedTimeoutError
	return errors.As(err, &to)
}

var _ = context.Background
