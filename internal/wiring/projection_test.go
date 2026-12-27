package wiring

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/agent"
	"github.com/treeol/wakil/internal/core/event"
	"github.com/treeol/wakil/internal/core/sessionhost"
)

// fakeSessionEmitter is a test SessionEmitter that records all Emit and
// Notify calls. It is safe for concurrent use.
type fakeSessionEmitter struct {
	mu       sync.Mutex
	emitted  []recordedEvent
	notified []recordedEvent
	closed   bool
}

type recordedEvent struct {
	kind    event.Kind
	payload any
}

func (f *fakeSessionEmitter) Emit(kind event.Kind, payload any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return sessionhost.ErrEmitterClosed
	}
	f.emitted = append(f.emitted, recordedEvent{kind: kind, payload: payload})
	return nil
}

func (f *fakeSessionEmitter) Notify(kind event.Kind, payload any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return
	}
	f.notified = append(f.notified, recordedEvent{kind: kind, payload: payload})
}

func (f *fakeSessionEmitter) emitList() []recordedEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedEvent(nil), f.emitted...)
}

func (f *fakeSessionEmitter) notifyList() []recordedEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedEvent(nil), f.notified...)
}

func TestProjectNilEmitter(t *testing.T) {
	// nil emitter must not panic.
	projectAgentEvent(nil, "", agent.SysNoteMsg{Text: "hello"})
}

func TestProjectSubagentStart(t *testing.T) {
	emit := &fakeSessionEmitter{}
	projectAgentEvent(emit, "", agent.SubagentStartMsg{
		Task:       "find auth",
		ChatID:     "abc-123",
		Capability: "discovery",
	})
	got := emit.emitList()
	if len(got) != 1 {
		t.Fatalf("want 1 emit, got %d", len(got))
	}
	if got[0].kind != event.KindSubagentSpawned {
		t.Errorf("kind = %s, want %s", got[0].kind, event.KindSubagentSpawned)
	}
	p := got[0].payload.(event.SubagentSpawned)
	if p.Task != "find auth" {
		t.Errorf("Task = %q, want %q", p.Task, "find auth")
	}
	if p.Capability != "discovery" {
		t.Errorf("Capability = %q, want %q", p.Capability, "discovery")
	}
	if p.SubagentID != "sub_abc-123" {
		t.Errorf("SubagentID = %q, want %q", p.SubagentID, "sub_abc-123")
	}
}

func TestProjectSubagentStartDefaultCapability(t *testing.T) {
	emit := &fakeSessionEmitter{}
	projectAgentEvent(emit, "", agent.SubagentStartMsg{
		ChatID: "xyz",
	})
	p := emit.emitList()[0].payload.(event.SubagentSpawned)
	if p.Capability != "discovery" {
		t.Errorf("default Capability = %q, want %q", p.Capability, "discovery")
	}
}

func TestProjectSubagentActive(t *testing.T) {
	emit := &fakeSessionEmitter{}
	projectAgentEvent(emit, "", agent.SubagentActiveMsg{ChatID: "chat-1"})
	got := emit.notifyList()
	if len(got) != 1 {
		t.Fatalf("want 1 notify, got %d", len(got))
	}
	if got[0].kind != event.KindSubagentProgress {
		t.Errorf("kind = %s, want %s", got[0].kind, event.KindSubagentProgress)
	}
}

func TestProjectSubagentChunk(t *testing.T) {
	emit := &fakeSessionEmitter{}
	projectAgentEvent(emit, "", agent.SubagentChunkMsg{ChatID: "chat-1", Text: "found it"})
	got := emit.notifyList()
	if len(got) != 1 {
		t.Fatalf("want 1 notify, got %d", len(got))
	}
	p := got[0].payload.(event.SubagentProgress)
	if p.Text != "found it" {
		t.Errorf("Text = %q, want %q", p.Text, "found it")
	}
	if p.SubagentID != "sub_chat-1" {
		t.Errorf("SubagentID = %q, want %q", p.SubagentID, "sub_chat-1")
	}
}

func TestProjectSubagentFinished(t *testing.T) {
	emit := &fakeSessionEmitter{}
	projectAgentEvent(emit, "", agent.SubagentFinishedMsg{ChatID: "c1", Status: "ok"})
	got := emit.notifyList()
	if len(got) != 1 {
		t.Fatalf("want 1 notify, got %d", len(got))
	}
	if got[0].kind != event.KindSubagentProgress {
		t.Errorf("kind = %s, want %s", got[0].kind, event.KindSubagentProgress)
	}
}

func TestProjectSubagentDone(t *testing.T) {
	emit := &fakeSessionEmitter{}
	projectAgentEvent(emit, "", agent.SubagentDoneMsg{ChatID: "c1"})
	got := emit.emitList()
	if len(got) != 1 {
		t.Fatalf("want 1 emit, got %d", len(got))
	}
	if got[0].kind != event.KindSubagentCompleted {
		t.Errorf("kind = %s, want %s", got[0].kind, event.KindSubagentCompleted)
	}
	p := got[0].payload.(event.SubagentCompleted)
	if p.Status != "ok" {
		t.Errorf("Status = %q, want %q", p.Status, "ok")
	}
	if p.SubagentID != "sub_c1" {
		t.Errorf("SubagentID = %q, want %q", p.SubagentID, "sub_c1")
	}
}

func TestProjectSubagentDoneFailed(t *testing.T) {
	emit := &fakeSessionEmitter{}
	projectAgentEvent(emit, "", agent.SubagentDoneMsg{ChatID: "c1", Err: "timeout"})
	p := emit.emitList()[0].payload.(event.SubagentCompleted)
	if p.Status != "failed" {
		t.Errorf("Status = %q, want %q", p.Status, "failed")
	}
}

func TestProjectAsyncJobStart(t *testing.T) {
	emit := &fakeSessionEmitter{}
	startedAt := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	projectAgentEvent(emit, "", agent.AsyncJobStartMsg{
		OpID: "op-1", Label: "panel A", JobID: "bg1", Command: "make",
		PID: 1234, LogPath: "/tmp/bg.log", StartedAt: startedAt,
	})
	got := emit.emitList()
	if len(got) != 1 {
		t.Fatalf("want 1 emit, got %d", len(got))
	}
	if got[0].kind != event.KindAsyncJobStarted {
		t.Errorf("kind = %s, want %s", got[0].kind, event.KindAsyncJobStarted)
	}
	p := got[0].payload.(event.AsyncJobStarted)
	if p.Label != "panel A" {
		t.Errorf("Label = %q, want %q", p.Label, "panel A")
	}
	if p.OpID != "op_op-1" {
		t.Errorf("OpID = %q, want %q", p.OpID, "op_op-1")
	}
	if p.JobID != "bg1" || p.Command != "make" || p.PID != 1234 || p.LogPath != "/tmp/bg.log" || !p.StartedAt.Equal(startedAt) {
		t.Errorf("enriched fields not projected faithfully: %+v", p)
	}
}

func TestProjectAsyncJobChunk(t *testing.T) {
	emit := &fakeSessionEmitter{}
	projectAgentEvent(emit, "", agent.AsyncJobChunkMsg{
		OpID: "op-1", Text: "calling", Revision: 7, TailText: "tail",
		Truncated: true, IsTailSnapshot: true,
	})
	// Progress is ephemeral: via Notify, never Emit (0 durable events).
	if n := len(emit.emitList()); n != 0 {
		t.Errorf("AsyncJobChunkMsg must not Emit; got %d durable events", n)
	}
	for _, e := range emit.emitList() {
		if e.kind == event.KindAsyncJobProgress {
			t.Error("KindAsyncJobProgress must have 0 durable emitted events")
		}
	}
	got := emit.notifyList()
	if len(got) != 1 {
		t.Fatalf("want 1 notify, got %d", len(got))
	}
	if got[0].kind != event.KindAsyncJobProgress {
		t.Errorf("kind = %s, want %s", got[0].kind, event.KindAsyncJobProgress)
	}
	p := got[0].payload.(event.AsyncJobProgress)
	if p.Text != "calling" {
		t.Errorf("Text = %q, want %q", p.Text, "calling")
	}
	if p.Revision != 7 || p.TailText != "tail" || !p.Truncated || !p.IsTailSnapshot {
		t.Errorf("enriched fields not projected faithfully: %+v", p)
	}
	if p.OpID != "op_op-1" {
		t.Errorf("OpID = %q, want %q", p.OpID, "op_op-1")
	}
}

func TestProjectAsyncJobDone(t *testing.T) {
	emit := &fakeSessionEmitter{}
	projectAgentEvent(emit, "", agent.AsyncJobDoneMsg{
		OpID: "op-1", Result: "the answer", ExitCode: 3, ExitKnown: true,
	})
	got := emit.emitList()
	if len(got) != 1 {
		t.Fatalf("want 1 emit, got %d", len(got))
	}
	p := got[0].payload.(event.AsyncJobCompleted)
	if p.Status != "ok" {
		t.Errorf("Status = %q, want %q", p.Status, "ok")
	}
	if p.SummaryPreview != "the answer" {
		t.Errorf("SummaryPreview = %q, want %q", p.SummaryPreview, "the answer")
	}
	if p.ExitCode != 3 || !p.ExitKnown {
		t.Errorf("enriched fields not projected faithfully: %+v", p)
	}
}

func TestProjectAsyncJobDoneError(t *testing.T) {
	emit := &fakeSessionEmitter{}
	projectAgentEvent(emit, "", agent.AsyncJobDoneMsg{
		OpID: "op-1", Err: "boom", ExitCode: 1, ExitKnown: true,
	})
	p := emit.emitList()[0].payload.(event.AsyncJobCompleted)
	if p.Status != "error" {
		t.Errorf("Status = %q, want %q", p.Status, "error")
	}
	if p.Err != "boom" || p.ExitCode != 1 || !p.ExitKnown {
		t.Errorf("enriched fields not projected faithfully: %+v", p)
	}
}

func TestProjectSideQuestionChunk(t *testing.T) {
	emit := &fakeSessionEmitter{}
	projectAgentEvent(emit, "", agent.SideQuestionChunkMsg{ID: "sq-1", Text: "partial"})
	got := emit.notifyList()
	if len(got) != 1 {
		t.Fatalf("want 1 notify, got %d", len(got))
	}
	p := got[0].payload.(event.SideQuestionProgress)
	if p.Text != "partial" {
		t.Errorf("Text = %q, want %q", p.Text, "partial")
	}
	if p.OpID != "op_sq-1" {
		t.Errorf("OpID = %q, want %q", p.OpID, "op_sq-1")
	}
}

func TestProjectSideQuestionDone(t *testing.T) {
	emit := &fakeSessionEmitter{}
	projectAgentEvent(emit, "", agent.SideQuestionDoneMsg{ID: "sq-1"})
	got := emit.emitList()
	if len(got) != 1 {
		t.Fatalf("want 1 emit, got %d", len(got))
	}
	p := got[0].payload.(event.SideQuestionCompleted)
	if p.Status != "ok" {
		t.Errorf("Status = %q, want %q", p.Status, "ok")
	}
}

func TestProjectSideQuestionDoneError(t *testing.T) {
	emit := &fakeSessionEmitter{}
	projectAgentEvent(emit, "", agent.SideQuestionDoneMsg{ID: "sq-1", Err: errors.New("boom")})
	p := emit.emitList()[0].payload.(event.SideQuestionCompleted)
	if p.Status != "error" {
		t.Errorf("Status = %q, want %q", p.Status, "error")
	}
}

func TestProjectAgentDoneLearnNudge(t *testing.T) {
	emit := &fakeSessionEmitter{}
	projectAgentEvent(emit, "", agent.AgentDoneMsg{LearnNudge: "consider /learn"})
	got := emit.notifyList()
	if len(got) != 1 {
		t.Fatalf("want 1 notify, got %d", len(got))
	}
	if got[0].kind != event.KindLearnNudge {
		t.Errorf("kind = %s, want %s", got[0].kind, event.KindLearnNudge)
	}
	p := got[0].payload.(event.LearnNudge)
	if p.Text != "consider /learn" {
		t.Errorf("Text = %q, want %q", p.Text, "consider /learn")
	}
}

func TestProjectAgentDoneNoLearnNudge(t *testing.T) {
	emit := &fakeSessionEmitter{}
	projectAgentEvent(emit, "", agent.AgentDoneMsg{})
	if len(emit.emitList()) != 0 {
		t.Errorf("want 0 emits, got %d", len(emit.emitList()))
	}
	if len(emit.notifyList()) != 0 {
		t.Errorf("want 0 notifies, got %d", len(emit.notifyList()))
	}
}

func TestProjectDroppedMessages(t *testing.T) {
	// These message types produce no events.
	dropped := []any{
		agent.CompactedMsg{},
		agent.BackendCtxLimitMsg{},
		agent.ModelListUpdatedMsg{},
		agent.MCPReconnectedMsg{},
		agent.TokRateMsg{Tps: 42.5},
	}
	for _, msg := range dropped {
		emit := &fakeSessionEmitter{}
		projectAgentEvent(emit, "", msg)
		if len(emit.emitList()) != 0 || len(emit.notifyList()) != 0 {
			t.Errorf("message %T should produce no events", msg)
		}
	}
}

func TestProjectToolEventsOnTurnEmitter(t *testing.T) {
	// Tool events project onto the TURN emitter (routed by the hostTurn's
	// EventSink closure); on the session emitter they would be rejected
	// (turnScopedKinds). ToolStartMsg → tool_call_started (ArgDigest carries
	// the primary arg), ToolResultMsg → tool_call_completed (Result preview).
	start := &fakeSessionEmitter{}
	projectAgentEvent(start, "trn_1", agent.ToolStartMsg{ToolCallID: "call_9", Name: "run_shell", Command: "ls -la"})
	emitted := start.emitList()
	if len(emitted) != 1 || emitted[0].kind != event.KindToolCallStarted {
		t.Fatalf("want 1 tool_call_started, got %v", emitted)
	}
	started := emitted[0].payload.(event.ToolCallStarted)
	if started.TurnID != "trn_1" || started.ToolCallID != "tcl_call_9" || started.Name != "run_shell" {
		t.Errorf("ToolCallStarted = %+v", started)
	}

	done := &fakeSessionEmitter{}
	projectAgentEvent(done, "trn_1", agent.ToolResultMsg{
		ToolCallID:   "call_9",
		Name:         "run_shell",
		Result:       "file1\nfile2",
		ToolLine:     "· run_shell ls -la → 2 lines · 12B",
		Status:       "ok",
		DurationMs:   120,
		Target:       "ls -la",
		AddedLines:   10,
		RemovedLines: 2,
		ErrorSnippet: "err",
	})
	emitted = done.emitList()
	if len(emitted) != 1 || emitted[0].kind != event.KindToolCallCompleted {
		t.Fatalf("want 1 tool_call_completed, got %v", emitted)
	}
	completed := emitted[0].payload.(event.ToolCallCompleted)
	if completed.ToolCallID != "tcl_call_9" || completed.Status != "ok" || completed.ResultPreview != "file1\nfile2" {
		t.Errorf("ToolCallCompleted = %+v", completed)
	}
	if completed.ToolLine != "· run_shell ls -la → 2 lines · 12B" {
		t.Errorf("ToolLine not projected; got %q", completed.ToolLine)
	}
	if completed.DurationMs != 120 || completed.Target != "ls -la" || completed.AddedLines != 10 || completed.RemovedLines != 2 || completed.ErrorSnippet != "err" {
		t.Errorf("extended fields not projected; got %+v", completed)
	}

	// Empty Status (legacy caller) normalizes to "ok" so the payload still
	// passes Validate.
	done2 := &fakeSessionEmitter{}
	projectAgentEvent(done2, "trn_1", agent.ToolResultMsg{ToolCallID: "call_9", Name: "run_shell", Result: "x", Status: ""})
	emitted = done2.emitList()
	if len(emitted) != 1 {
		t.Fatal("legacy empty-status ToolResultMsg must still emit")
	}
	if got := emitted[0].payload.(event.ToolCallCompleted).Status; got != "ok" {
		t.Errorf("empty Status must normalize to ok; got %q", got)
	}
}

func TestProjectSysNote(t *testing.T) {
	// 7b3 m4: in-turn SysNoteMsg (workflow progress, handoff progress, policy
	// notices) projects to an ephemeral session_note so the wiring path shows
	// the same status lines the old TUI saw.
	emit := &fakeSessionEmitter{}
	projectAgentEvent(emit, "", agent.SysNoteMsg{Text: "· gather complete → plan phase"})
	notified := emit.notifyList()
	if len(notified) != 1 {
		t.Fatalf("want 1 notify, got %d", len(notified))
	}
	if notified[0].kind != event.KindSessionNote {
		t.Errorf("kind = %s, want %s", notified[0].kind, event.KindSessionNote)
	}
	p := notified[0].payload.(event.SessionNote)
	if p.Text != "· gather complete → plan phase" {
		t.Errorf("Text = %q, want the note text", p.Text)
	}
	if len(emit.emitList()) != 0 {
		t.Error("session_note is ephemeral; no durable emit expected")
	}
}

func TestProjectUnknownMessage(t *testing.T) {
	emit := &fakeSessionEmitter{}
	projectAgentEvent(emit, "", "some unknown type")
	if len(emit.emitList()) != 0 || len(emit.notifyList()) != 0 {
		t.Error("unknown message should produce no events")
	}
}

func TestProjectClosedEmitter(t *testing.T) {
	emit := &fakeSessionEmitter{closed: true}
	// Should not panic; Emit returns error, Notify drops.
	projectAgentEvent(emit, "", agent.SubagentStartMsg{ChatID: "c1"})
	if len(emit.emitList()) != 0 {
		t.Error("closed emitter should not record emits")
	}
}

// TestSubagentIDFromChatID verifies the ID mapping helper.
func TestSubagentIDFromChatID(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"abc-123", "sub_abc-123"},
		{"sub_already", "sub_already"},
		{"", ""},
		{"xyz", "sub_xyz"},
	}
	for _, tc := range tests {
		if got := subagentIDFromChatID(tc.in); string(got) != tc.want {
			t.Errorf("subagentIDFromChatID(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestOpIDFromString(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"op-1", "op_op-1"},
		{"op_already", "op_already"},
		{"", ""},
		{"job-bg1", "op_job-bg1"},
	}
	for _, tc := range tests {
		if got := opIDFromString(tc.in); string(got) != tc.want {
			t.Errorf("opIDFromString(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestToolCallIDFromString(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"call_0", "tcl_call_0"},
		{"tcl_already", "tcl_already"},
		{"", ""},
	}
	for _, tc := range tests {
		if got := toolCallIDFromString(tc.in); string(got) != tc.want {
			t.Errorf("toolCallIDFromString(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// Compile-time: ensure we use context (for future integration tests).
var _ = context.Background
