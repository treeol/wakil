package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/treeol/wakil/internal/exec"
)

func TestLiveTail_MonotonicRevisionAndSkipDuplicate(t *testing.T) {
	dir := t.TempDir()
	exe, err := exec.NewDirectExecutor(dir)
	if err != nil {
		t.Fatalf("NewDirectExecutor: %v", err)
	}
	defer exe.Close()

	logPath := filepath.Join(dir, "proc.log")
	if err := os.WriteFile(logPath, []byte("line 1\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	var events []any
	app := &App{
		Exec: exe,
		EventSink: func(m any) {
			events = append(events, m)
		},
	}
	app.bgProcs = make(map[string]*bgEntry)
	entry := &bgEntry{
		id:           "bg1",
		logPath:      logPath,
		originChatID: "chat-test",
		toolName:     "run_background",
	}
	app.bgProcs["bg1"] = entry

	// 1. First emission -> Revision 1
	app.emitLiveJobTailSnapshot("bg1", entry)
	if len(events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(events))
	}
	chunk1, ok := events[0].(AsyncJobChunkMsg)
	if !ok {
		t.Fatalf("expected AsyncJobChunkMsg, got %T", events[0])
	}
	if chunk1.Revision != 1 {
		t.Errorf("chunk1.Revision = %d, want 1", chunk1.Revision)
	}
	if chunk1.TailText != "line 1\n" {
		t.Errorf("chunk1.TailText = %q, want %q", chunk1.TailText, "line 1\n")
	}
	if !chunk1.IsTailSnapshot {
		t.Error("chunk1.IsTailSnapshot = false, want true")
	}

	// 2. Second emission without modifying file -> duplicate skipped (no new events)
	app.emitLiveJobTailSnapshot("bg1", entry)
	if len(events) != 1 {
		t.Fatalf("expected duplicate to be skipped; events count = %d, want 1", len(events))
	}

	// 3. Append to file -> Revision 2 with updated tail
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	if _, err := f.WriteString("line 2\n"); err != nil {
		f.Close()
		t.Fatalf("WriteString: %v", err)
	}
	f.Close()

	app.emitLiveJobTailSnapshot("bg1", entry)
	if len(events) != 2 {
		t.Fatalf("expected 2 events after update, got %d", len(events))
	}
	chunk2, ok := events[1].(AsyncJobChunkMsg)
	if !ok {
		t.Fatalf("expected AsyncJobChunkMsg, got %T", events[1])
	}
	if chunk2.Revision != 2 {
		t.Errorf("chunk2.Revision = %d, want 2", chunk2.Revision)
	}
	if chunk2.TailText != "line 1\nline 2\n" {
		t.Errorf("chunk2.TailText = %q, want %q", chunk2.TailText, "line 1\nline 2\n")
	}
}

func TestLiveTail_FinalFlushOnExitBeforeDone(t *testing.T) {
	dir := t.TempDir()
	exe, err := exec.NewDirectExecutor(dir)
	if err != nil {
		t.Fatalf("NewDirectExecutor: %v", err)
	}
	defer exe.Close()

	logPath := filepath.Join(dir, "fast.log")
	if err := os.WriteFile(logPath, []byte("fast command complete\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	var events []any
	app := &App{
		Exec: exe,
		EventSink: func(m any) {
			events = append(events, m)
		},
	}
	app.bgProcs = make(map[string]*bgEntry)
	entry := &bgEntry{
		id:           "bg2",
		logPath:      logPath,
		originChatID: "chat-test",
		toolName:     "run_background",
	}
	app.bgProcs["bg2"] = entry

	// Calling announceShellDone triggers flushLiveJobTailFinal before AsyncJobDoneMsg
	app.announceShellDone("bg2", entry, "exited OK\n", "")

	if len(events) < 2 {
		t.Fatalf("expected at least 2 events (chunk + done), got %d: %+v", len(events), events)
	}
	chunk, ok := events[0].(AsyncJobChunkMsg)
	if !ok {
		t.Fatalf("events[0] should be AsyncJobChunkMsg, got %T", events[0])
	}
	if chunk.Revision != 1 || chunk.TailText != "fast command complete\n" {
		t.Errorf("final flush chunk unexpected: %+v", chunk)
	}
	done, ok := events[1].(AsyncJobDoneMsg)
	if !ok {
		t.Fatalf("events[1] should be AsyncJobDoneMsg, got %T", events[1])
	}
	if done.OpID != "job-bg2" || !done.ExitKnown || done.ExitCode != 0 {
		t.Errorf("done message unexpected: %+v", done)
	}
}

func TestLiveTail_SanitizationPreserved(t *testing.T) {
	dir := t.TempDir()
	exe, err := exec.NewDirectExecutor(dir)
	if err != nil {
		t.Fatalf("NewDirectExecutor: %v", err)
	}
	defer exe.Close()

	logPath := filepath.Join(dir, "progress.log")
	rawContent := "step 1/3\rstep 2/3\rstep 3/3\ndone\n\n[wakil-exit:0:noncesecret]\n"
	if err := os.WriteFile(logPath, []byte(rawContent), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	var events []any
	app := &App{
		Exec: exe,
		EventSink: func(m any) {
			events = append(events, m)
		},
	}
	app.bgProcs = make(map[string]*bgEntry)
	entry := &bgEntry{
		id:           "bg3",
		logPath:      logPath,
		exitNonce:    "noncesecret",
		originChatID: "chat-test",
		toolName:     "run_background",
	}
	app.bgProcs["bg3"] = entry

	app.emitLiveJobTailSnapshot("bg3", entry)
	if len(events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(events))
	}
	chunk, ok := events[0].(AsyncJobChunkMsg)
	if !ok {
		t.Fatalf("events[0] should be AsyncJobChunkMsg, got %T", events[0])
	}
	wantTail := "step 3/3\ndone\n"
	if chunk.TailText != wantTail {
		t.Errorf("chunk.TailText = %q, want %q", chunk.TailText, wantTail)
	}
	if strings.Contains(chunk.TailText, "noncesecret") || strings.Contains(chunk.TailText, "wakil-exit") {
		t.Errorf("tail leaked exit marker: %q", chunk.TailText)
	}
}

func TestLiveTail_NoObserverNoop(t *testing.T) {
	dir := t.TempDir()
	exe, err := exec.NewDirectExecutor(dir)
	if err != nil {
		t.Fatalf("NewDirectExecutor: %v", err)
	}
	defer exe.Close()

	logPath := filepath.Join(dir, "test.log")
	_ = os.WriteFile(logPath, []byte("data\n"), 0o644)

	app := &App{
		Exec:      exe,
		EventSink: nil, // headless run
	}
	entry := &bgEntry{
		id:      "bg4",
		logPath: logPath,
	}

	// Should not panic or perform work when EventSink is nil
	app.emitLiveJobTailSnapshot("bg4", entry)
	if entry.tailRevision != 0 {
		t.Errorf("entry.tailRevision = %d, want 0 when no observer", entry.tailRevision)
	}
}
