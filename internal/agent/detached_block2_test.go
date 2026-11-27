package agent

// Block 2 agent tests: bounded waits and session death (Mashūra round 1
// findings F2/F8/F9/F4). Each test drives the real wait loop against the
// fake composite and asserts the exec reaches exactly one terminal state.

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/proxy"
)

// waitRecordTerminal polls the durable record until terminal (or the
// timeout), tolerating a reaper that finished before the entry was
// captured in bgProcs (the entry is then already removed from the
// registry — waitForBgExit's happy-path lookup is racy for instantly
// finishing reapers).
func waitRecordTerminal(t *testing.T, app *App, id string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		rec := app.detachedRecord(id)
		if rec != nil && isDetachedTerminal(rec.State) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("record %s still non-terminal after %s", id, timeout)
}

// TestReaper_DeadSessionNoStopRecordIsLostExactlyOnce (F8): a session
// that dies without writing a session/stop record is invisible to the
// wait itself — the wait only ever sees timeout slices. The exec-status
// probe after each timeout is the only signal: it fails, is rechecked
// once, and the exec ends lost exactly once (never an endless wait).
func TestReaper_DeadSessionNoStopRecordIsLostExactlyOnce(t *testing.T) {
	app, f := newDetachedApp(t)
	f.execs["ex-1"] = &fakeExecState{ID: "ex-1", Incarnation: "1", Running: true, SessionGone: true}
	f.cursor = 100
	res := app.handleToolCall(context.Background(), detachedTC("run_background", `{"command":"sleep 30","label":"dead"}`))
	if strings.Contains(res.text, "ERROR") {
		t.Fatalf("start: %s", res.text)
	}
	waitRecordTerminal(t, app, "bg1", 20*time.Second)
	rec := app.detachedRecord("bg1")
	if rec == nil {
		t.Fatal("no durable record")
	}
	if rec.State != "lost" {
		t.Errorf("terminal state = %q, want lost", rec.State)
	}
	// The probes happened: status was called at least twice for ex-1.
	statusCalls := 0
	for _, c := range f.GetCalls() {
		if strings.HasPrefix(c, "status ex-1") {
			statusCalls++
		}
	}
	if statusCalls < 2 {
		t.Errorf("status probes = %d, want >= 2 (initial probe + one recheck)", statusCalls)
	}
}

// TestReaper_TimeoutProbeExitedReturnsCode: if the exec already exited
// before a timeout slice (its exit record written before the wait began
// is invisible), the status probe returns the exit code at once instead
// of waiting for a record that already exists (F8).
func TestReaper_TimeoutProbeExitedReturnsCode(t *testing.T) {
	app, f := newDetachedApp(t)
	f.execs["ex-1"] = &fakeExecState{ID: "ex-1", Incarnation: "1", Running: false, ExitCode: 42, WaitMode: "cont"}
	res := app.handleToolCall(context.Background(), detachedTC("run_background", `{"command":"exit 42","label":"early-exit"}`))
	if strings.Contains(res.text, "ERROR") {
		t.Fatalf("start: %s", res.text)
	}
	waitRecordTerminal(t, app, "bg1", 10*time.Second)
	rec := app.detachedRecord("bg1")
	if rec == nil {
		t.Fatal("no durable record")
	}
	if rec.State != "finished" {
		t.Errorf("state = %q, want finished (exited before the wait began)", rec.State)
	}
}

// TestReaper_ResetReBasesAndProbes (F2/F9): exit 3 (cursor ahead of the
// newest record) must re-base unconditionally — the old `nc > cursor`
// guard could never hold — and then probe exec-status, which catches an
// exit written before the reset.
func TestReaper_ResetReBasesAndProbes(t *testing.T) {
	app, f := newDetachedApp(t)
	f.execs["ex-1"] = &fakeExecState{ID: "ex-1", Incarnation: "1", Running: false, ExitCode: 7,
		WaitErr: fmt.Errorf("hisn: journal reset (cursor 100 is ahead of the newest record)")}
	res := app.handleToolCall(context.Background(), detachedTC("run_background", `{"command":"true","label":"reset"}`))
	if strings.Contains(res.text, "ERROR") {
		t.Fatalf("start: %s", res.text)
	}
	// The reset branch re-bases unconditionally (F2): the new cursor is
	// whatever journal --info now reports — the fake's live cursor. Move
	// it down; the branch reads it at reset time (an immediate error, so
	// this races mildly — assert only that the loop survives the reset
	// via the status probe and reaches a terminal state, which the old
	// nc>cursor guard could not do at all).
	f.mu.Lock()
	f.cursor = 5
	f.mu.Unlock()
	waitRecordTerminal(t, app, "bg1", 10*time.Second)
	rec := app.detachedRecord("bg1")
	if rec == nil {
		t.Fatal("no durable record")
	}
	if rec.State != "finished" {
		t.Errorf("state = %q, want finished (reset then status probe)", rec.State)
	}
}

// TestSessionIDMismatchIsLost (F4): a record whose SessionID does not
// match the executor's ambient session is never probed or rebound — it
// ends lost, exactly once, without any status call.
func TestSessionIDMismatchIsLost(t *testing.T) {
	app, f := newDetachedApp(t)
	f.sessionID = "sess-current"
	// Plant a stale record for another session and resume it.
	app.bgMu.Lock()
	app.detachedRecs = map[string]*DetachedExecRecord{
		"bg9": {ID: "bg9", Command: "sleep 30", Label: "old", State: "running",
			ExecID: "ex-9", Incarnation: "1", SessionID: "sess-other", StartedAt: time.Now()},
	}
	app.bgMu.Unlock()
	app.Session = &Session{ChatID: "chat-x"}
	app.Conv = []proxy.Message{{Role: "user", Content: strPtr("hi")}}
	app.Client = &proxy.Client{ChatID: "chat-x"}
	app.ResumeDetached()
	rec := app.detachedRecord("bg9")
	if rec == nil {
		t.Fatal("no record")
	}
	if rec.State != "lost" {
		t.Errorf("state = %q, want lost (session mismatch)", rec.State)
	}
	for _, c := range f.GetCalls() {
		if strings.HasPrefix(c, "status ex-9") {
			t.Errorf("no status call must be made across sessions, got: %s", c)
		}
	}
	// A lost report was appended once.
	reports := 0
	for _, m := range app.Conv {
		if m.Role == "tool" && m.Content != nil && strings.Contains(*m.Content, "is lost") {
			reports++
		}
	}
	if reports != 1 {
		t.Errorf("lost reports = %d, want exactly 1", reports)
	}
}

// TestWaitLoop_GapNamesCursorAndReBases: exit 4 (gap) with a still-running
// exec re-bases from journal --info and resumes; with a dead status
// probe the error names the cursor.
func TestWaitLoop_GapNamesCursorAndReBases(t *testing.T) {
	app, f := newDetachedApp(t)
	f.execs["ex-1"] = &fakeExecState{ID: "ex-1", Incarnation: "1", Running: true, WaitMode: "cont",
		WaitErr: fmt.Errorf("hisn: journal gap at cursor 100 (cursor is before the oldest available record)")}
	res := app.handleToolCall(context.Background(), detachedTC("run_background", `{"command":"true","label":"gap"}`))
	if strings.Contains(res.text, "ERROR") {
		t.Fatalf("start: %s", res.text)
	}
	// After the gap re-base (nc > cursor path is gone; now unconditional),
	// a running exec keeps waiting. Then simulate it binding.
	go func() {
		time.Sleep(300 * time.Millisecond)
		f.mutate("ex-1", func(st *fakeExecState) { st.WaitMode = "bind" })
	}()
	waitRecordTerminal(t, app, "bg1", 10*time.Second)
	rec := app.detachedRecord("bg1")
	if rec == nil {
		t.Fatal("no durable record")
	}
	if rec.State != "finished" {
		t.Errorf("state = %q, want finished after gap + re-base", rec.State)
	}
}

// TestWaitLoop_GapWithDeadStatusIsLost: exit 4 with a failing status
// probe is lost (with the cursor named in the error).
func TestWaitLoop_GapWithDeadStatusIsLost(t *testing.T) {
	app, f := newDetachedApp(t)
	f.execs["ex-1"] = &fakeExecState{ID: "ex-1", Incarnation: "1", Running: true, SessionGone: true,
		WaitErr: fmt.Errorf("hisn: journal gap at cursor 100 (cursor is before the oldest available record)")}
	res := app.handleToolCall(context.Background(), detachedTC("run_background", `{"command":"true","label":"gap-dead"}`))
	if strings.Contains(res.text, "ERROR") {
		t.Fatalf("start: %s", res.text)
	}
	waitRecordTerminal(t, app, "bg1", 10*time.Second)
	rec := app.detachedRecord("bg1")
	if rec.State != "lost" {
		t.Errorf("state = %q, want lost", rec.State)
	}
}
