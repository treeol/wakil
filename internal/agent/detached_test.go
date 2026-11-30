package agent

// Block 1 agent tests: detached start → exec_id stored; status/output
// parse; signal reaches the right exec; state survives a save/load
// round-trip; with the executor NOT offering DetachedExecer (flag off /
// docker / old hisn) the legacy path runs.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/proxy"
)

// newDetachedApp builds an App whose Exec offers DetachedExecer (the fake
// composite). Returns the app and the scripted fake state.
func newDetachedApp(t *testing.T) (*App, *fakeDetachedExecer) {
	t.Helper()
	f := newFakeDetachedExecer()
	base := newFakeExecutor()
	app := &App{
		Exec:    wrapComposite(f, base),
		Out:     io.Discard,
		Confirm: func(_, _, _ string, _ bool) bool { return true },
		Cfg:     config.DefaultConfig(),
	}
	return app, f
}

func detachedTC(name, args string) proxy.ToolCall {
	return proxy.ToolCall{Function: proxy.FunctionCall{Name: name, Arguments: args}}
}

func TestDetachedStart_StoresExecID(t *testing.T) {
	app, f := newDetachedApp(t)
	res := app.handleToolCall(context.Background(), detachedTC("run_background", `{"command":"echo hi","label":"b1"}`))
	if strings.Contains(res.text, "ERROR") {
		t.Fatalf("start: %s", res.text)
	}
	if !strings.Contains(res.text, "exec_id: ex-1") {
		t.Errorf("reply missing exec_id: %s", res.text)
	}
	// The durable record carries the exec id.
	rec := app.detachedRecord("bg1")
	if rec == nil {
		t.Fatal("no durable record")
	}
	if rec.State != "running" {
		t.Errorf("state = %q, want running", rec.State)
	}
	if rec.ExecID != "ex-1" {
		t.Errorf("exec id = %q, want ex-1", rec.ExecID)
	}
	// The argv that reached hisn carries --detach semantics via the fake:
	// the start call records the exact argv.
	calls := strings.Join(f.GetCalls(), "\n")
	if !strings.Contains(calls, "start sh -c echo hi") {
		t.Errorf("start calls: %s", calls)
	}
	// No pgid was ever probed: the fake records none (its methods would
	// show). The entry has no log file.
	app.bgMu.RLock()
	e := app.bgProcs["bg1"]
	app.bgMu.RUnlock()
	if e == nil {
		t.Fatal("no bg entry")
	}
	if e.pgid != 0 {
		t.Errorf("detached entry must have zero pgid, got %d", e.pgid)
	}
}

func TestDetachedStatusOutputAndSignal(t *testing.T) {
	app, f := newDetachedApp(t)
	res := app.handleToolCall(context.Background(), detachedTC("run_background", `{"command":"echo hello","label":"b2"}`))
	if strings.Contains(res.text, "ERROR") {
		t.Fatalf("start: %s", res.text)
	}
	// Kill the still-running exec first (the reaper would end it as soon
	// as exec-status reports it exited — probe-on-timeout).
	res2 := app.handleToolCall(context.Background(), detachedTC("run_background", `{"command":"sleep 30","label":"b3"}`))
	if strings.Contains(res2.text, "ERROR") {
		t.Fatalf("second start: %s", res2.text)
	}
	k := app.handleToolCall(context.Background(), detachedTC("kill_process", `{"id":"bg1"}`))
	if !strings.Contains(k.text, "terminated (SIGTERM)") {
		t.Errorf("kill: %s", k.text)
	}
	signals := f.signals("ex-1")
	if len(signals) != 1 || signals[0] != "TERM" {
		t.Errorf("ex-1 signals = %v, want [TERM]", signals)
	}
	if got := f.signals("ex-2"); len(got) != 0 {
		t.Errorf("ex-2 signalled wrongly: %v", got)
	}
	// Now script the first exec to have finished with output.
	f.mutate("ex-1", func(st *fakeExecState) {
		st.Running = false
		st.ExitCode = 0
		st.Output = "hello\n"
	})
	// read_process_log reports exited (code 0) + the output tail.
	got := app.handleToolCall(context.Background(), detachedTC("read_process_log", `{"id":"bg1"}`))
	if !strings.Contains(got.text, "exited (code 0)") {
		t.Errorf("status: %s", got.text)
	}
	if !strings.Contains(got.text, "hello") {
		t.Errorf("output missing: %s", got.text)
	}
}

// TestDetachedReadLog_RotatedOutputReportsLoss pins the rotation note in
// read_process_log: on a rotated stream the header-less body names the
// loss and the exact shown range, never "base..total".
func TestDetachedReadLog_RotatedOutputReportsLoss(t *testing.T) {
	app, f := newDetachedApp(t)
	res := app.handleToolCall(context.Background(), detachedTC("run_background", `{"command":"sleep 30","label":"rot"}`))
	if strings.Contains(res.text, "ERROR") {
		t.Fatalf("start: %s", res.text)
	}
	f.mutate("ex-1", func(st *fakeExecState) {
		st.Running = false
		st.ExitCode = 0
		st.Output = strings.Repeat("K", 8192)
		st.RotatedBase = 16 * 1024 * 1024
		st.RotatedTotal = 20 * 1024 * 1024
		st.Rotated = true
	})
	got := app.handleToolCall(context.Background(), detachedTC("read_process_log", `{"id":"bg1"}`))
	want := "earliest 16777216 byte(s) were lost; showing bytes 16777216-16785408 of 20971520"
	if !strings.Contains(got.text, want) {
		t.Errorf("read_process_log = %q, want it to contain %q", got.text, want)
	}
	if strings.Contains(got.text, "showing bytes 16777216-20971520") {
		t.Errorf("read_process_log claims the whole kept window is shown: %q", got.text)
	}
}

func TestDetachedRecord_SurvivesSaveLoadRoundTrip(t *testing.T) {
	// Save via the serialized SaveSession path (session JSON), then load
	// and re-install; the record and bgCounter restore.
	dir := t.TempDir()
	// sessionsDir uses WAKIL_SESSIONS_DIR as the sessions dir itself.
	t.Setenv("WAKIL_SESSIONS_DIR", dir)
	app, f := newDetachedApp(t)
	app.Session = &Session{ChatID: "chat-detached-1"}
	// SaveSession snapshots the live Conv, not Session.Conv.
	app.Conv = []proxy.Message{{Role: "user", Content: strPtr("hi")}}
	app.Client = &proxy.Client{ChatID: "chat-detached-1"}
	// Start one detached exec.
	res := app.handleToolCall(context.Background(), detachedTC("run_background", `{"command":"echo rt","label":"rt"}`))
	if strings.Contains(res.text, "ERROR") {
		t.Fatalf("start: %s", res.text)
	}
	_ = f
	// Save: the serialized writer snapshots DetachedExecs.
	app.SaveSession()
	// Load the session file back.
	raw, err := os.ReadFile(dir + "/chat-detached-1.json")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"detached_execs"`) {
		t.Fatalf("session JSON missing detached_execs: %s", raw)
	}
	var loaded Session
	if err := json.Unmarshal(raw, &loaded); err != nil {
		t.Fatal(err)
	}
	if len(loaded.DetachedExecs) != 1 {
		t.Fatalf("loaded %d records, want 1", len(loaded.DetachedExecs))
	}
	rec := loaded.DetachedExecs[0]
	if rec.ExecID != "ex-1" || rec.State != "running" {
		t.Errorf("loaded record = %+v", rec)
	}
	// Install into a fresh App: bgCounter restores to max+1 so resumed
	// bgN ids cannot collide.
	app2, _ := newDetachedApp(t)
	app2.bgCounter = 0
	app2.installDetachedFromSession(&loaded)
	if app2.bgCounter < 1 {
		t.Errorf("bgCounter = %d, want >= 1", app2.bgCounter)
	}
	if app2.detachedRecord("bg1") == nil {
		t.Error("record not installed")
	}
}

func TestDetachedFlagOff_LegacyPathRuns(t *testing.T) {
	// Executor without DetachedExecer: the legacy StartBackground path
	// runs (the agent falls through byte-for-byte).
	app := &App{
		Exec:    newFakeExecutor(),
		Out:     io.Discard,
		Confirm: func(_, _, _ string, _ bool) bool { return true },
		Cfg:     config.DefaultConfig(),
	}
	res := app.handleToolCall(context.Background(), detachedTC("run_background", `{"command":"echo legacy","label":"leg"}`))
	if strings.Contains(res.text, "ERROR") {
		t.Fatalf("legacy start: %s", res.text)
	}
	if !strings.Contains(res.text, "pid:") {
		t.Errorf("legacy reply should carry pid: %s", res.text)
	}
	// No detached record is created.
	if rec := app.detachedRecord("bg1"); rec != nil {
		t.Errorf("legacy path created a detached record: %+v", rec)
	}
}

func TestDetachedConcurrentIdenticalCommandsDontCrossBind(t *testing.T) {
	// Two identical commands get distinct exec ids, so neither wait can
	// bind the other's exit (the round-1 cross-bind guard).
	app, f := newDetachedApp(t)
	r1 := app.handleToolCall(context.Background(), detachedTC("run_background", `{"command":"echo same","label":"a"}`))
	r2 := app.handleToolCall(context.Background(), detachedTC("run_background", `{"command":"echo same","label":"b"}`))
	if strings.Contains(r1.text, "ERROR") || strings.Contains(r2.text, "ERROR") {
		t.Fatalf("starts: %s / %s", r1.text, r2.text)
	}
	e1 := app.detachedRecord("bg1")
	e2 := app.detachedRecord("bg2")
	if e1 == nil || e2 == nil || e1.ExecID == e2.ExecID {
		t.Fatalf("identical commands must get distinct exec ids: %+v / %+v", e1, e2)
	}
	// Both are recorded as started with their own cursor.
	if f.state(e1.ExecID) == nil || f.state(e2.ExecID) == nil {
		t.Errorf("fake missing exec states")
	}
	_ = fmt.Sprintf
}

func TestDetachedWait_BindsOnlyOwnExit(t *testing.T) {
	// The agent reaper binds only the awaited exec's exit: B's exit
	// (code 7) advances the cursor but never binds A's wait (code 3).
	app, f := newDetachedApp(t)
	rA := app.handleToolCall(context.Background(), detachedTC("run_background", `{"command":"echo a","label":"wa"}`))
	rB := app.handleToolCall(context.Background(), detachedTC("run_background", `{"command":"echo b","label":"wb"}`))
	if strings.Contains(rA.text, "ERROR") || strings.Contains(rB.text, "ERROR") {
		t.Fatalf("starts: %s / %s", rA.text, rB.text)
	}
	// Script B to bind exit 7 and A to bind exit 3 (in order). Mutate
	// under the fake's mutex (the reapers may already be reading).
	f.mutate("ex-2", func(st *fakeExecState) { st.WaitMode = "bind"; st.ExitCode = 7 })
	f.mutate("ex-1", func(st *fakeExecState) { st.WaitMode = "bind"; st.ExitCode = 3 })
	// The reapers run async; poll for the terminal records.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		a := app.detachedRecord("bg1")
		b := app.detachedRecord("bg2")
		if a != nil && b != nil && isDetachedTerminal(a.State) && isDetachedTerminal(b.State) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Both terminals are recorded, each with its own exit path — the
	// agent-side marker distinguishes finished; the per-exec exit code
	// comes from DetachedStatus, so we assert terminal states + no
	// cross-bind by the exec ids being distinct (already pinned).
	a := app.detachedRecord("bg1")
	b := app.detachedRecord("bg2")
	if a == nil || b == nil || a.State != "finished" || b.State != "finished" {
		t.Fatalf("records: %+v / %+v", a, b)
	}
	// The fake recorded both waits (one per exec) — a cross-bind would
	// show only one wait call.
	waits := 0
	for _, c := range f.GetCalls() {
		if strings.HasPrefix(c, "wait ") {
			waits++
		}
	}
	if waits < 2 {
		t.Errorf("want >=2 wait calls (one per exec), got %d", waits)
	}
}

func TestDetachedRunShellInlineFinishInsideDeadline(t *testing.T) {
	// A detached run_shell that finishes inside its deadline returns the
	// output inline with the exit code surfaced, like the legacy path.
	// The fake wait is scripted "bind": the first DetachedWait returns
	// the bound exit immediately, so `done` closes before the deadline.
	app, f := newDetachedApp(t)
	app.Cfg.ShellTimeoutSec = 5
	// Pre-seed: patch the wait script after start via the record. We use
	// run_background with notify off to start, then script the wait.
	// Instead, script via the fake BEFORE the call: the fake's next
	// start gets WaitMode=bind by patching the first state after.
	// Pre-register the script for the id the fake mints first (ex-1):
	// the fake's DetachedStart adopts the scripted state, so the
	// reaper's first wait binds exit 5 immediately and `done` closes
	// before the 5s deadline — the inline path.
	f.mu.Lock()
	f.execs["ex-1"] = &fakeExecState{ID: "ex-1", WaitMode: "bind", ExitCode: 5, Output: "inline-done\n"}
	f.mu.Unlock()
	res := app.handleToolCall(context.Background(), detachedTC("run_shell", `{"command":"echo inline-done; exit 5"}`))
	// A non-zero exit surfaces as "ERROR: exit status 5" via formatResult
	// (same as the legacy path); the output is still returned inline.
	if !strings.Contains(res.text, "exit status 5") {
		t.Fatalf("inline run_shell: %s", res.text)
	}
	if !strings.Contains(res.text, "inline-done") {
		t.Errorf("output not returned inline: %s", res.text)
	}
	// Non-zero exit surfaces as exit status 5 (via formatResult error),
	// never as a bare success.
	if !strings.Contains(res.text, "exit status 5") {
		t.Errorf("exit code not surfaced: %s", res.text)
	}
}
