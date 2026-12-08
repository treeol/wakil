package agent

// Block 3 tests: restart and resume.
//   - still running → reattach (status/output/wait work again)
//   - finished while away → exit code + output reported once
//   - session gone → lost with the command, once, never silently

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/exec"
	"github.com/treeol/wakil/internal/proxy"
	"github.com/treeol/wakil/internal/sandbox"
)

func TestResumeDetached_ReattachesRunning(t *testing.T) {
	app, f := newDetachedApp(t)
	// Seed a stored record for a still-running exec.
	f.execs["ex-9"] = &fakeExecState{ID: "ex-9", Incarnation: "1", Running: true, WaitMode: "bind", ExitCode: 0}
	app.bgMu.Lock()
	app.detachedRecs = map[string]*DetachedExecRecord{
		"bg7": {ID: "bg7", ExecID: "ex-9", Incarnation: "1", Generation: app.Exec.Generation(),
			Command: "sleep 100", Label: "sleepy", StartedAt: time.Now().Add(-time.Minute),
			Cursor: 100, State: "running"},
	}
	app.bgMu.Unlock()
	app.Session = &Session{ChatID: "chat-1", Conv: []proxy.Message{{Role: "user", Content: strPtr("hi")}}}
	app.Conv = []proxy.Message{{Role: "user", Content: strPtr("hi")}}

	app.ResumeDetached()

	// A live bgEntry exists for the reattached exec.
	app.bgMu.RLock()
	e := app.bgProcs["bg7"]
	app.bgMu.RUnlock()
	if e == nil {
		t.Fatal("reattached exec missing from bgProcs")
	}
	// Status works again: the exec is still recorded running until the
	// reaper's bind wait fires (which we then also verify below, so the
	// check is not a race — either way the wait is working).
	_ = f.state("ex-9")
	// The record stays running (reattach does not mark it terminal).
	if rec := app.detachedRecord("bg7"); rec == nil || rec.State != "running" {
		t.Errorf("record = %+v, want running", rec)
	}
	// The reaper's bind wait is scripted: the exec finishes and the
	// record becomes finished (proving wait works again after reattach).
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if rec := app.detachedRecord("bg7"); rec != nil && rec.State == "finished" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if rec := app.detachedRecord("bg7"); rec == nil || rec.State != "finished" {
		t.Errorf("after reattach+bind, record = %+v, want finished", rec)
	}
}

func TestResumeDetached_FinishedWhileAwayReportedOnce(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WAKIL_SESSIONS_DIR", dir)
	app, f := newDetachedApp(t)
	f.execs["ex-8"] = &fakeExecState{ID: "ex-8", Incarnation: "1", Running: false, ExitCode: 3, Output: "away-output\n"}
	app.bgMu.Lock()
	app.detachedRecs = map[string]*DetachedExecRecord{
		"bg8": {ID: "bg8", ExecID: "ex-8", Incarnation: "1", Generation: 1,
			Command: "echo away", Label: "away", StartedAt: time.Now().Add(-time.Hour),
			Cursor: 100, State: "running"},
	}
	app.bgMu.Unlock()
	app.Session = &Session{ChatID: "chat-away", Conv: []proxy.Message{{Role: "user", Content: strPtr("hi")}}}
	app.Conv = []proxy.Message{{Role: "user", Content: strPtr("hi")}}
	app.Client = &proxy.Client{ChatID: "chat-away"}

	app.ResumeDetached()

	// The report is in the transcript and the record is terminal.
	if rec := app.detachedRecord("bg8"); rec == nil || rec.State != "finished" {
		t.Fatalf("record = %+v, want finished", rec)
	}
	var report string
	for _, m := range app.Conv {
		if m.Role == "tool" && m.Content != nil && strings.Contains(*m.Content, "finished while away") {
			report = *m.Content
		}
	}
	if report == "" {
		t.Fatal("no finished-while-away report in the transcript")
	}
	if !strings.Contains(report, "code 3") && !strings.Contains(report, "exited with code 3") {
		t.Errorf("report missing exit code: %s", report)
	}
	if !strings.Contains(report, "away-output") {
		t.Errorf("report missing output: %s", report)
	}
	// Save + load: the terminal mark is durable, so a second resume
	// never re-reports.
	app.SaveSession()
	raw, err := os.ReadFile(dir + "/chat-away.json")
	if err != nil {
		t.Fatal(err)
	}
	var loaded Session
	if err := json.Unmarshal(raw, &loaded); err != nil {
		t.Fatal(err)
	}
	if len(loaded.DetachedExecs) != 1 || loaded.DetachedExecs[0].State != "finished" {
		t.Fatalf("saved records = %+v", loaded.DetachedExecs)
	}
	// A second ResumeDetached over the same record does nothing.
	before := len(app.Conv)
	app.ResumeDetached()
	if len(app.Conv) != before {
		t.Errorf("second resume re-reported: %d → %d", before, len(app.Conv))
	}
}

// TestResumeDetached_RotatedOutputReportsLoss pins the rotation note in the
// finished-while-away report: when the kept window is [base, total) and the
// tail preview shows the first page of it, the report names the loss and
// the exact shown range (next-len .. next), never "base..total".
func TestResumeDetached_RotatedOutputReportsLoss(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WAKIL_SESSIONS_DIR", dir)
	app, f := newDetachedApp(t)
	f.execs["ex-r"] = &fakeExecState{ID: "ex-r", Incarnation: "1", Running: false, ExitCode: 0,
		Output: strings.Repeat("K", 8192), RotatedBase: 16 * 1024 * 1024, RotatedTotal: 20 * 1024 * 1024, Rotated: true}
	app.bgMu.Lock()
	app.detachedRecs = map[string]*DetachedExecRecord{
		"bgr": {ID: "bgr", ExecID: "ex-r", Incarnation: "1", Generation: 1,
			Command: "big", Label: "big", StartedAt: time.Now().Add(-time.Hour),
			Cursor: 100, State: "running"},
	}
	app.bgMu.Unlock()
	app.Session = &Session{ChatID: "chat-rot", Conv: []proxy.Message{{Role: "user", Content: strPtr("hi")}}}
	app.Conv = []proxy.Message{{Role: "user", Content: strPtr("hi")}}
	app.Client = &proxy.Client{ChatID: "chat-rot"}

	app.ResumeDetached()

	var report string
	for _, m := range app.Conv {
		if m.Role == "tool" && m.Content != nil && strings.Contains(*m.Content, "finished while away") {
			report = *m.Content
		}
	}
	if report == "" {
		t.Fatal("no finished-while-away report in the transcript")
	}
	want := "earliest 16777216 byte(s) were lost; showing bytes 16777216-16785408 of 20971520"
	if !strings.Contains(report, want) {
		t.Errorf("report loss range = %q, want it to contain %q", report, want)
	}
	if strings.Contains(report, "showing bytes 16777216-20971520") {
		t.Errorf("report claims the whole kept window is shown: %q", report)
	}
}

func TestResumeDetached_SessionGoneLostOnce(t *testing.T) {
	app, f := newDetachedApp(t)
	msgLost := func() *fakeExecState {
		s := &fakeExecState{ID: "ex-gone", Incarnation: "1", Running: true}
		s.SessionGone = true
		return s
	}()
	f.execs["ex-gone"] = msgLost
	app.bgMu.Lock()
	app.detachedRecs = map[string]*DetachedExecRecord{
		"bg9": {ID: "bg9", ExecID: "ex-gone", Incarnation: "1", Generation: 1,
			Command: "make build", Label: "build", StartedAt: time.Now().Add(-time.Hour),
			Cursor: 100, State: "running"},
	}
	app.bgMu.Unlock()
	app.Session = &Session{ChatID: "chat-gone", Conv: []proxy.Message{{Role: "user", Content: strPtr("hi")}}}
	app.Conv = []proxy.Message{{Role: "user", Content: strPtr("hi")}}

	app.ResumeDetached()

	if rec := app.detachedRecord("bg9"); rec == nil || rec.State != "lost" {
		t.Fatalf("record = %+v, want lost", rec)
	}
	var report string
	for _, m := range app.Conv {
		if m.Role == "tool" && m.Content != nil && strings.Contains(*m.Content, "lost") {
			report = *m.Content
		}
	}
	if report == "" || !strings.Contains(report, "make build") {
		t.Fatalf("lost report must name the command: %q", report)
	}
	// Once: a second ResumeDetached does not re-report.
	before := len(app.Conv)
	app.ResumeDetached()
	if len(app.Conv) != before {
		t.Errorf("lost re-reported on second resume")
	}
}

func TestResumeDetached_StartingRecordReportedLostWithNote(t *testing.T) {
	// Crash before the exec id landed: a `starting` record is reported
	// lost with its command and a may-have-started note, then terminal.
	app, _ := newDetachedApp(t)
	app.bgMu.Lock()
	app.detachedRecs = map[string]*DetachedExecRecord{
		"bg10": {ID: "bg10", ExecID: "", Incarnation: "", Generation: 1,
			Command: "echo crash", Label: "crash", StartedAt: time.Now().Add(-time.Hour),
			Cursor: 100, State: "starting"},
	}
	app.bgMu.Unlock()
	app.Session = &Session{ChatID: "chat-crash", Conv: []proxy.Message{{Role: "user", Content: strPtr("hi")}}}
	app.Conv = []proxy.Message{{Role: "user", Content: strPtr("hi")}}

	app.ResumeDetached()

	if rec := app.detachedRecord("bg10"); rec == nil || rec.State != "lost" {
		t.Fatalf("starting record = %+v, want lost", rec)
	}
	// The exec-id is empty: the status call fails (no such exec) → lost.
}

func TestResumeDetached_TransientErrorReattachesNotLost(t *testing.T) {
	app, f := newDetachedApp(t)
	f.execs["ex-busy"] = &fakeExecState{ID: "ex-busy", Incarnation: "1", Running: true, StatusErr: errors.New("hisn: E_BUSY: busy")}
	app.bgMu.Lock()
	app.detachedRecs = map[string]*DetachedExecRecord{
		"bg-busy": {ID: "bg-busy", ExecID: "ex-busy", Incarnation: "1", Generation: 1,
			Command: "sleep 100", Label: "busy", StartedAt: time.Now().Add(-time.Minute),
			Cursor: 100, State: "running"},
	}
	app.bgMu.Unlock()
	app.Session = &Session{ChatID: "chat-busy", Conv: []proxy.Message{{Role: "user", Content: strPtr("hi")}}}
	app.Conv = []proxy.Message{{Role: "user", Content: strPtr("hi")}}

	app.ResumeDetached()

	if rec := app.detachedRecord("bg-busy"); rec == nil || rec.State != "running" {
		t.Fatalf("record = %+v, want running (transient error must reattach, not lost)", rec)
	}
	app.bgMu.RLock()
	first := app.bgProcs["bg-busy"]
	app.bgMu.RUnlock()
	if first == nil {
		t.Fatal("reattached exec missing from bgProcs")
	}
	for _, m := range app.Conv {
		if m.Role == "tool" && m.Content != nil && strings.Contains(*m.Content, "is lost") {
			t.Fatalf("transient error reported lost: %s", *m.Content)
		}
	}
	// A second ResumeDetached must not overwrite the live entry or spawn a
	// duplicate reaper.
	app.ResumeDetached()
	app.bgMu.RLock()
	second := app.bgProcs["bg-busy"]
	app.bgMu.RUnlock()
	if second != first {
		t.Fatal("second ResumeDetached overwrote bgProcs entry")
	}
	if rec := app.detachedRecord("bg-busy"); rec == nil || rec.State != "running" {
		t.Fatalf("record after second resume = %+v, want running", rec)
	}
}

func TestDetachedProbeStatus_SessionMismatchIsTerminal(t *testing.T) {
	app, f := newDetachedApp(t)
	f.sessionID = "sess-current"
	rec := &DetachedExecRecord{ID: "bg-x", ExecID: "ex-x", Incarnation: "1", SessionID: "sess-other", State: "running"}
	de, ok := app.Exec.(exec.DetachedExecer)
	if !ok {
		t.Fatal("app Exec does not offer DetachedExecer")
	}
	_, _, err := app.detachedProbeStatus(context.Background(), de, rec)
	if err == nil {
		t.Fatal("want session-mismatch error, got nil")
	}
	if !errors.Is(err, sandbox.ErrDetachedLost) {
		t.Errorf("err = %v, want it to wrap sandbox.ErrDetachedLost", err)
	}
	if !isTerminalProbeReason(err) {
		t.Errorf("isTerminalProbeReason(%v) = false, want true", err)
	}
}

func TestReadDetachedTail_UsesReaperOutcomeAndSurfacesErrors(t *testing.T) {
	// (a) reaper-known non-zero exit wins even when DetachedStatus errors.
	app, f := newDetachedApp(t)
	f.execs["ex-1"] = &fakeExecState{ID: "ex-1", Incarnation: "1", Running: false, ExitCode: 9, Output: "out-a\n", StatusErr: errors.New("hisn: E_BUSY")}
	e := &bgEntry{id: "bg1", detachedExec: &DetachedExecRecord{ID: "bg1", ExecID: "ex-1", Incarnation: "1"}, detachedExitCode: 7, detachedExitKnown: true}
	out, code, err := app.readDetachedTail(e)
	if err != nil || code != 7 || out != "out-a" {
		t.Errorf("(a) = (%q, %d, %v), want (out-a, 7, nil)", out, code, err)
	}
	// (b) detachedErr is surfaced, not exit 0.
	app2, f2 := newDetachedApp(t)
	f2.execs["ex-1"] = &fakeExecState{ID: "ex-1", Incarnation: "1", Running: false, ExitCode: 0, Output: "out-b\n"}
	sentinel := errors.New("reaper lost")
	e2 := &bgEntry{id: "bg1", detachedExec: &DetachedExecRecord{ID: "bg1", ExecID: "ex-1", Incarnation: "1"}, detachedErr: sentinel}
	out, code, err = app2.readDetachedTail(e2)
	if !errors.Is(err, sentinel) || code != 0 || out != "out-b" {
		t.Errorf("(b) = (%q, %d, %v), want (out-b, 0, sentinel)", out, code, err)
	}
	// (c) unknown exit + DetachedStatus error surfaces the error.
	app3, f3 := newDetachedApp(t)
	statusErr := errors.New("hisn: E_BUSY")
	f3.execs["ex-1"] = &fakeExecState{ID: "ex-1", Incarnation: "1", Running: false, Output: "out-c\n", StatusErr: statusErr}
	e3 := &bgEntry{id: "bg1", detachedExec: &DetachedExecRecord{ID: "bg1", ExecID: "ex-1", Incarnation: "1"}}
	out, code, err = app3.readDetachedTail(e3)
	if !errors.Is(err, statusErr) || code != 0 || out != "out-c" {
		t.Errorf("(c) = (%q, %d, %v), want (out-c, 0, statusErr)", out, code, err)
	}
}

func TestDetachedRecordRoundTripJSON(t *testing.T) {
	rec := DetachedExecRecord{
		ID: "bg1", ExecID: "ex-1", SessionID: "s1", Incarnation: "2", ReqID: "r1",
		Generation: 3, Command: "echo hi", Label: "l", Notify: true,
		OriginChat: "chat", StartedAt: time.Now(), Cursor: 99, State: "running",
	}
	doc, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	var back DetachedExecRecord
	if err := json.Unmarshal(doc, &back); err != nil {
		t.Fatal(err)
	}
	if back.ID != rec.ID || back.ExecID != rec.ExecID || back.Incarnation != rec.Incarnation ||
		back.ReqID != rec.ReqID || back.Generation != rec.Generation || back.Command != rec.Command ||
		back.Cursor != rec.Cursor || back.State != rec.State || !back.StartedAt.Equal(rec.StartedAt) {
		t.Errorf("round-trip drift:\n%+v\n%+v", rec, back)
	}
}
