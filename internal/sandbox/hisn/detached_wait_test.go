package hisn

// Block 2 tests: the journal wait against fake journal streams.
// The right exit binds; another exec's exit does not; timeout;
// session ended; a gap naming the cursor; a cursor that advances.

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeEntries(t *testing.T, fe *fakeEnv, lines ...string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(detachedDir(fe.state), "journal_entries.ndjson"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func rec(kind, execID, reqID string, wseq int, extra map[string]any) string {
	m := map[string]any{
		"kind":   kind,
		"wseq":   wseq,
		"client": map[string]any{"req_id": reqID},
		"data":   map[string]any{"exec_id": execID, "exit_code": 0},
	}
	for k, v := range extra {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func TestJournalWait_BindsOnlyOwnExit(t *testing.T) {
	b, fe := openDetachedChat(t)
	ctx := ctxT(t)
	idA, _, _ := b.startDetached(ctx, []string{"sh", "-c", "true"})
	idB, _, _ := b.startDetached(ctx, []string{"sh", "-c", "true"})
	// B exits first, then A. The wait for A must ignore B's record and
	// bind A's exit 7.
	writeEntries(t, fe,
		rec("exec/exit", idB, "req-b", 11, map[string]any{"data": map[string]any{"exec_id": idB, "exit_code": 9}}),
		rec("exec/exit", idA, "req-a", 12, map[string]any{"data": map[string]any{"exec_id": idA, "exit_code": 7}}),
	)
	got, err := b.journalWait(ctx, 10, idA, 1)
	if err != nil {
		t.Fatal(err)
	}
	if got.ExecID != idA || got.ExitCode != 7 {
		t.Errorf("bound = %+v, want exec %s exit 7", got, idA)
	}
	if got.ReqID != "req-a" {
		t.Errorf("req id = %q, want req-a", got.ReqID)
	}
	if got.Cursor != 12 {
		t.Errorf("cursor = %d, want 12 (advanced over B's record)", got.Cursor)
	}
}

func TestJournalWait_TimeoutIsRetriable(t *testing.T) {
	b, _ := openDetachedChat(t)
	_, err := b.journalWait(ctxT(t), 50, "ex-1", 1)
	var to DetachedTimeoutError
	if !errors.As(err, &to) || to.Cursor != 50 {
		t.Fatalf("want DetachedTimeoutError{50}, got %v", err)
	}
	// The caller re-loops: a second wait advances and can then bind.
}

func TestJournalWait_SessionEndedTerminal(t *testing.T) {
	b, fe := openDetachedChat(t)
	writeState(t, fe, "wait_mode", "closed")
	_, err := b.journalWait(ctxT(t), 50, "ex-1", 1)
	var se DetachedSessionEndedError
	if !errors.As(err, &se) || se.SessionID != "test-session-1" {
		t.Fatalf("want DetachedSessionEndedError, got %v", err)
	}
}

func TestJournalWait_GapNamesCursor(t *testing.T) {
	b, fe := openDetachedChat(t)
	writeState(t, fe, "wait_mode", "gap")
	_, err := b.journalWait(ctxT(t), 31415, "ex-1", 1)
	var ge DetachedGapError
	if !errors.As(err, &ge) || ge.Cursor != 31415 {
		t.Fatalf("want DetachedGapError{31415}, got %v", err)
	}
	if !strings.Contains(err.Error(), "31415") {
		t.Errorf("gap error must name the cursor: %v", err)
	}
}

func TestJournalWait_CursorAdvancesAcrossRecords(t *testing.T) {
	b, fe := openDetachedChat(t)
	ctx := ctxT(t)
	id, _, _ := b.startDetached(ctx, []string{"sh", "-c", "true"})
	// Other execs' exit records only: the wait advances past them with no
	// bind (a timeout slice), and the cursor comes back advanced. The
	// --kind exec/exit filter keeps only exit records on the wire.
	writeEntries(t, fe,
		rec("exec/exit", "ex-other", "req-x", 21, nil),
		rec("exec/exit", "ex-other", "req-x", 22, nil),
		rec("exec/exit", "ex-other", "req-x", 23, nil),
	)
	_, err := b.journalWait(ctx, 20, id, 1)
	var to DetachedTimeoutError
	if !errors.As(err, &to) {
		t.Fatalf("want timeout with advanced cursor, got %v", err)
	}
	if to.Cursor != 23 {
		t.Errorf("cursor = %d, want 23 (advanced over three records)", to.Cursor)
	}
}

// TestWaitDetachedReturnsAdvancedCursor pins the busy-loop fix (Mashūra
// F1): the advancing cursor must come back through WaitDetached on a
// timeout, or the waiter re-runs the same --after-wseq forever.
func TestWaitDetachedReturnsAdvancedCursor(t *testing.T) {
	b, fe := openDetachedChat(t)
	ctx := ctxT(t)
	writeEntries(t, fe,
		rec("exec/exit", "ex-other", "req-x", 21, nil),
		rec("exec/exit", "ex-other", "req-x", 22, nil),
	)
	_, nc, err := b.WaitDetached(ctx, "test-session-1", "ex-mine", "1", 20, 1)
	var to DetachedTimeoutError
	if !errors.As(err, &to) {
		t.Fatalf("want timeout, got %v", err)
	}
	if nc != 22 {
		t.Errorf("WaitDetached cursor = %d, want 22 (advanced over other records)", nc)
	}
}

// TestJournalWait_SessionStopInBatchIsTerminal pins the missed-session-
// death fix (Mashūra F5): a session/stop arriving in an exit-0 batch
// with records of others must NOT be skipped.
func TestJournalWait_SessionStopInBatchIsTerminal(t *testing.T) {
	b, fe := openDetachedChat(t)
	ctx := ctxT(t)
	writeEntries(t, fe,
		rec("exec/request", "ex-other", "req-x", 21, nil),
		rec("session/stop", "", "", 22, nil),
	)
	_, err := b.journalWait(ctx, 20, "ex-mine", 1)
	var se DetachedSessionEndedError
	if !errors.As(err, &se) {
		t.Fatalf("want DetachedSessionEndedError from in-batch stop, got %v", err)
	}
}

func TestJournalWait_ResetReBases(t *testing.T) {
	b, fe := openDetachedChat(t)
	writeState(t, fe, "wait_mode", "rotate")
	_, err := b.journalWait(ctxT(t), 9999, "ex-1", 1)
	if err == nil || !strings.Contains(err.Error(), "journal reset") {
		t.Fatalf("want journal reset, got %v", err)
	}
}

func TestJournalWait_WaitSecsPassed(t *testing.T) {
	b, fe := openDetachedChat(t)
	ctx := ctxT(t)
	id, _, _ := b.startDetached(ctx, []string{"sh", "-c", "true"})
	writeEntries(t, fe,
		rec("exec/exit", id, "req-", 5, map[string]any{"data": map[string]any{"exec_id": id, "exit_code": 0}}),
	)
	if _, err := b.journalWait(ctx, 4, id, 0); err != nil {
		t.Fatalf("wait with secs 0 must still bind existing records: %v", err)
	}
	calls, _ := os.ReadFile(filepath.Join(detachedDir(fe.state), "calls.log"))
	if !strings.Contains(string(calls), "journal --wait") {
		t.Errorf("calls: %s", calls)
	}
}
