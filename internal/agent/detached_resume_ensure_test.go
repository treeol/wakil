package agent

// Block 1 (0.8.19, session resume): the detached start ensures the sandbox
// session BEFORE it reads the journal cursor. After a Wakil restart the
// backend has no active session, so the cursor read fails with
// "no active session" and — before the fix — nothing ever called Start, so
// every later detached shell command failed identically (RC1 in
// docs/plans/session-resume-sandbox.md).

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/treeol/wakil/internal/config"
)

// ensureSessionExecer is the optional hook the agent calls before the
// first detached call that needs a session. fakeDetachedExecer records it.
type ensureSessionExecer interface {
	EnsureSession(ctx context.Context) error
}

// resumedComposite wraps the composite so the cursor FAILS exactly like the
// production backend until EnsureSession ran (a resumed chat: no active
// session).
type resumedComposite struct {
	*composite
	ensureCalls int
	ensureErr   error
}

func (r *resumedComposite) EnsureSession(ctx context.Context) error {
	r.f.record("ensure-session")
	r.ensureCalls++
	return r.ensureErr
}

func (r *resumedComposite) DetachedJournalCursor(ctx context.Context) (int64, error) {
	r.f.mu.Lock()
	ensured := r.ensureCalls > 0
	r.f.mu.Unlock()
	if !ensured {
		r.f.record("journal-cursor-FAILED-no-session")
		return 0, errors.New("sandbox: detached exec lost: no active session")
	}
	return r.composite.DetachedJournalCursor(ctx)
}

func newResumedApp(t *testing.T) (*App, *resumedComposite) {
	t.Helper()
	f := newFakeDetachedExecer()
	base := newFakeExecutor()
	rc := &resumedComposite{composite: wrapComposite(f, base)}
	app := &App{
		Exec:    rc,
		Out:     io.Discard,
		Confirm: func(_, _, _ string, _ bool) bool { return true },
		Cfg:     config.DefaultConfig(),
	}
	return app, rc
}

// TestDetachedStart_EnsuresSessionBeforeCursor: a resumed chat's first
// detached shell command starts the session first, then runs.
func TestDetachedStart_EnsuresSessionBeforeCursor(t *testing.T) {
	app, rc := newResumedApp(t)
	res := app.handleToolCall(context.Background(), detachedTC("run_shell", `{"command":"echo resumed"}`))
	if strings.Contains(res.text, "ERROR") {
		t.Fatalf("resumed detached shell failed: %s", res.text)
	}
	if rc.ensureCalls != 1 {
		t.Fatalf("EnsureSession calls = %d, want 1", rc.ensureCalls)
	}
	calls := strings.Join(rc.f.GetCalls(), "\n")
	// Order: ensure, then cursor, then start.
	ei := strings.Index(calls, "ensure-session")
	ci := strings.Index(calls, "journal-cursor")
	si := strings.Index(calls, "start ")
	if ei < 0 || ci < 0 || si < 0 || !(ei < ci && ci < si) {
		t.Fatalf("call order wrong (want ensure < cursor < start): %s", calls)
	}
	if strings.Contains(calls, "journal-cursor-FAILED-no-session") {
		t.Errorf("cursor read before the session was ensured: %s", calls)
	}
}

// TestDetachedBackground_EnsuresSessionBeforeCursor: same for run_background.
func TestDetachedBackground_EnsuresSessionBeforeCursor(t *testing.T) {
	app, rc := newResumedApp(t)
	res := app.handleToolCall(context.Background(), detachedTC("run_background", `{"command":"sleep 1","label":"bg"}`))
	if strings.Contains(res.text, "ERROR") {
		t.Fatalf("resumed run_background failed: %s", res.text)
	}
	if rc.ensureCalls != 1 {
		t.Fatalf("EnsureSession calls = %d, want 1", rc.ensureCalls)
	}
}

// TestDetachedStart_EnsureErrorSurfaces: when the session cannot be started
// the tool says so, names the cause, and writes no starting record.
func TestDetachedStart_EnsureErrorSurfaces(t *testing.T) {
	app, rc := newResumedApp(t)
	rc.ensureErr = errors.New("chat X is active in Wakil process 42")
	res := app.handleToolCall(context.Background(), detachedTC("run_shell", `{"command":"echo x"}`))
	if !strings.Contains(res.text, "sandbox session could not be started") || !strings.Contains(res.text, "process 42") {
		t.Fatalf("error text: %s", res.text)
	}
	if app.detachedRecord("bg1") != nil {
		t.Errorf("a starting record was persisted despite the failed ensure")
	}
	if calls := strings.Join(rc.f.GetCalls(), "\n"); strings.Contains(calls, "start ") {
		t.Errorf("a detached start was attempted after a failed ensure: %s", calls)
	}
}
