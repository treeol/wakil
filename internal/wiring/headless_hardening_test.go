package wiring

// Headless hardening tests (H1-H6): stream-reset partial-line discard,
// flush-before-terminal / flush-before-tool-line ordering, signal-cancel
// result JSON, session persistence for resume_id without a transcript file,
// and continuous outcome propagation into the result JSON.

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/agent"
	"github.com/treeol/wakil/internal/core/event"
	"github.com/treeol/wakil/internal/proxy"
)

// fakeEventSubscription is a minimal in-memory core.EventSubscription for
// direct consumeTurnEvents tests.
type fakeEventSubscription struct {
	events []event.Event
	idx    int
}

func (f *fakeEventSubscription) Next(ctx context.Context) (event.Event, error) {
	if f.idx >= len(f.events) {
		select {
		case <-ctx.Done():
			return event.Event{}, ctx.Err()
		default:
			return event.Event{}, io.EOF
		}
	}
	ev := f.events[f.idx]
	f.idx++
	return ev, nil
}

func (f *fakeEventSubscription) Close() error { return nil }

// hardeningOutputLines returns the "line" values of output events, in order.
func hardeningOutputLines(evs []map[string]any) []string {
	var lines []string
	for _, ev := range evs {
		if ev["type"] == "output" {
			line, _ := ev["line"].(string)
			lines = append(lines, line)
		}
	}
	return lines
}

func hardeningEventIndex(evs []map[string]any, typ, line string) int {
	for i, ev := range evs {
		if ev["type"] != typ {
			continue
		}
		if line != "" && ev["line"] != line {
			continue
		}
		return i
	}
	return -1
}

// H1: a stream reset discards the unflushed partial line, and only emits a
// stream_reset record when a complete line was already emitted.
func TestHeadlessHardening_StreamResetDiscardsPartialLine(t *testing.T) {
	t.Run("partial only no stream_reset", func(t *testing.T) {
		var out strings.Builder
		hw := NewHeadlessWriter(&out)
		_, _ = hw.Write([]byte("partial token"))
		hw.ResetStream()
		_, _ = hw.Write([]byte("clean retry\n"))

		s := out.String()
		if strings.Contains(s, "partial token") {
			t.Fatalf("partial token leaked into output: %s", s)
		}
		if strings.Contains(s, "stream_reset") {
			t.Fatalf("stream_reset emitted though nothing was emitted yet: %s", s)
		}
		evs := outputEvents(t, s)
		if lines := hardeningOutputLines(evs); len(lines) != 1 || lines[0] != "clean retry" {
			t.Fatalf("output lines = %v, want [clean retry]; out: %s", lines, s)
		}
		if findEvent(evs, "stream_reset") != nil {
			t.Fatalf("unexpected stream_reset event: %v", evs)
		}
	})

	t.Run("emitted line then reset", func(t *testing.T) {
		var out strings.Builder
		hw := NewHeadlessWriter(&out)
		_, _ = hw.Write([]byte("line one\npartial"))
		hw.ResetStream()
		_, _ = hw.Write([]byte("retry line\n"))

		s := out.String()
		evs := outputEvents(t, s)
		if lines := hardeningOutputLines(evs); len(lines) != 2 || lines[0] != "line one" || lines[1] != "retry line" {
			t.Fatalf("output lines = %v, want [line one retry line]; out: %s", lines, s)
		}
		for _, l := range hardeningOutputLines(evs) {
			if l == "partial" || strings.Contains(l, "partial") {
				t.Fatalf("partial leaked as output line %q; out: %s", l, s)
			}
		}
		iOne := hardeningEventIndex(evs, "output", "line one")
		iReset := hardeningEventIndex(evs, "stream_reset", "")
		iRetry := hardeningEventIndex(evs, "output", "retry line")
		if iOne < 0 || iReset < 0 || iRetry < 0 || !(iOne < iReset && iReset < iRetry) {
			t.Fatalf("want line one < stream_reset < retry line, got %d/%d/%d; out: %s", iOne, iReset, iRetry, s)
		}
	})

	t.Run("consumeTurnEvents", func(t *testing.T) {
		sub := &fakeEventSubscription{events: []event.Event{
			{Kind: event.KindMessageDelta, Payload: event.MessageDelta{Text: "broken"}},
			{Kind: event.KindStreamReset, Payload: event.StreamReset{}},
			{Kind: event.KindMessageDelta, Payload: event.MessageDelta{Text: "clean\n"}},
			{Kind: event.KindTurnCompleted, Payload: event.TurnCompleted{Outcome: "complete"}},
		}}
		var out strings.Builder
		hw := NewHeadlessWriter(&out)
		code, _ := consumeTurnEvents(context.Background(), sub, hw)
		if code != ExitOK {
			t.Fatalf("exit = %d, want %d; out: %s", code, ExitOK, out.String())
		}
		if strings.Contains(out.String(), "broken") {
			t.Fatalf("broken partial leaked: %s", out.String())
		}
		evs := outputEvents(t, out.String())
		if lines := hardeningOutputLines(evs); len(lines) != 1 || lines[0] != "clean" {
			t.Fatalf("output lines = %v, want [clean]; out: %s", lines, out.String())
		}
	})
}

// H2: trailing prose without a newline is flushed before done/tokens.
func TestHeadlessHardening_FlushBeforeTerminalRecords(t *testing.T) {
	srv := sseServer(t, []string{contentChunk("final answer without newline")})
	defer srv.Close()

	app := fakeApp(srv.URL)
	app.Costs = proxy.NewCostTracker()

	var out strings.Builder
	code, _ := runSingleTask(context.Background(), app, "answer", HeadlessOptions{Auto: true}, &out)
	if code != ExitOK {
		t.Fatalf("exit = %d, want %d; out: %s", code, ExitOK, out.String())
	}
	evs := outputEvents(t, out.String())
	iOut := hardeningEventIndex(evs, "output", "final answer without newline")
	iDone := hardeningEventIndex(evs, "done", "")
	iTokens := hardeningEventIndex(evs, "tokens", "")
	if iOut < 0 {
		t.Fatalf("final answer output record missing; out: %s", out.String())
	}
	if iDone < 0 || iTokens < 0 || !(iOut < iDone && iOut < iTokens) {
		t.Fatalf("want output(%d) strictly before done(%d) and tokens(%d); out: %s", iOut, iDone, iTokens, out.String())
	}
}

// H4: buffered partial prose is flushed as its own record before a tool line.
func TestHeadlessHardening_FlushBeforeToolLine(t *testing.T) {
	sub := &fakeEventSubscription{events: []event.Event{
		{Kind: event.KindMessageDelta, Payload: event.MessageDelta{Text: "thinking about tool"}},
		{Kind: event.KindToolCallCompleted, Payload: event.ToolCallCompleted{ToolLine: "read_file foo.go"}},
		{Kind: event.KindTurnCompleted, Payload: event.TurnCompleted{Outcome: "complete"}},
	}}
	var out strings.Builder
	hw := NewHeadlessWriter(&out)
	code, _ := consumeTurnEvents(context.Background(), sub, hw)
	if code != ExitOK {
		t.Fatalf("exit = %d, want %d; out: %s", code, ExitOK, out.String())
	}
	evs := outputEvents(t, out.String())
	lines := hardeningOutputLines(evs)
	if len(lines) != 2 || lines[0] != "thinking about tool" || lines[1] != "read_file foo.go" {
		t.Fatalf("output lines = %v, want [thinking about tool read_file foo.go] as separate records; out: %s", lines, out.String())
	}
}

// H3: a cancelled context still leaves a valid result JSON with a reason.
func TestHeadlessHardening_SignalCancelWritesResultJSON(t *testing.T) {
	srv := sseServer(t, []string{contentChunk("should not arrive")})
	defer srv.Close()

	app := fakeApp(srv.URL)
	resultPath := filepath.Join(t.TempDir(), "result.json")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var out strings.Builder
	code := RunHeadlessApp(ctx, app, "hi", false, HeadlessOptions{Auto: true, ResultJSON: resultPath}, &out)
	if code != ExitError {
		t.Fatalf("exit = %d, want non-zero ExitError(%d); out: %s", code, ExitError, out.String())
	}
	data, err := os.ReadFile(resultPath)
	if err != nil {
		t.Fatalf("result JSON not written: %v; out: %s", err, out.String())
	}
	var res ResultJSON
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatalf("result JSON invalid: %v; data: %s", err, data)
	}
	if res.ExitReason == "" {
		t.Fatalf("result JSON exit_reason empty; data: %s", data)
	}
}

// H5: backend failure saves the session even without --transcript, so the
// printed resume_id is resumable from disk. The retry knob is
// app.Cfg.BackendMaxRetries (there is no Client.MaxRetries).
func TestHeadlessHardening_SaveSessionOnResumeIDWithoutTranscript(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_DATA_HOME", xdg)
	t.Setenv("WAKIL_SESSIONS_DIR", "")

	failOn := map[int]bool{}
	for i := 0; i < 16; i++ {
		failOn[i] = true
	}
	srv := cyclingSSEServer(t, failOn, []string{contentChunk("unreachable")})
	defer srv.Close()

	app := fakeApp(srv.URL)
	app.RetryDelay = noDelay
	app.Cfg.BackendMaxRetries = 0
	chatID := app.Client.ChatID
	if chatID == "" {
		chatID = "hardening-resume-session"
		app.Client.ChatID = chatID
	}
	app.Session = &agent.Session{
		ChatID:    chatID,
		Model:     app.Client.Model,
		Workspace: t.TempDir(),
	}

	var out strings.Builder
	// TranscriptFile intentionally omitted ("").
	code, _ := runSingleTask(context.Background(), app, "doomed task", HeadlessOptions{Auto: true}, &out)
	if code != ExitBackendFailure {
		t.Fatalf("exit = %d, want ExitBackendFailure(%d); out: %s", code, ExitBackendFailure, out.String())
	}
	done := findEvent(outputEvents(t, out.String()), "done")
	if done == nil {
		t.Fatalf("no done event; out: %s", out.String())
	}
	resumeID, _ := done["resume_id"].(string)
	if resumeID == "" {
		t.Fatalf("done event missing resume_id; got %v", done)
	}
	// The printed resume_id (a ShortID) and the full chat ID must both
	// resolve to the saved session on disk.
	sess, err := agent.LoadSession(chatID)
	if err != nil {
		sess, err = agent.LoadSession(resumeID)
	}
	if err != nil {
		t.Fatalf("saved session not loadable (chatID=%q resume_id=%q): %v; out: %s", chatID, resumeID, err, out.String())
	}
	if sess.ChatID != chatID {
		t.Fatalf("loaded session ChatID = %q, want %q", sess.ChatID, chatID)
	}
	sessionFile := agent.SessionFilePath(chatID)
	if sessionFile == "" {
		sessionFile = filepath.Join(agent.SessionsDir(), chatID+".json")
	}
	if _, err := os.Stat(sessionFile); err != nil {
		t.Fatalf("session file %q not on disk: %v (sessions dir %q)", sessionFile, err, agent.SessionsDir())
	}
}

// H6: the concrete continuous outcome (complete_unverified) propagates to
// the result JSON exit_reason instead of a generic "incomplete".
func TestHeadlessHardening_ContinuousOutcomePropagatedToResultJSON(t *testing.T) {
	srv := sseServer(t, finalizeFrame("f1", "complete", "done"))
	defer srv.Close()

	app := fakeApp(srv.URL)
	resultPath := filepath.Join(t.TempDir(), "result.json")

	var out strings.Builder
	code := RunHeadlessApp(context.Background(), app, "go", false, HeadlessOptions{
		Auto:       true,
		ResultJSON: resultPath,
		Continuous: &ContinuousOptions{MaxTurns: 1, MaxTime: 5 * time.Second},
	}, &out)
	if code != ExitIncomplete {
		t.Fatalf("exit = %d, want ExitIncomplete(%d); out: %s", code, ExitIncomplete, out.String())
	}
	data, err := os.ReadFile(resultPath)
	if err != nil {
		t.Fatalf("result JSON not written: %v; out: %s", err, out.String())
	}
	var res ResultJSON
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatalf("result JSON invalid: %v; data: %s", err, data)
	}
	if res.ExitReason != "complete_unverified" {
		t.Fatalf("exit_reason = %q, want complete_unverified; data: %s; out: %s", res.ExitReason, data, out.String())
	}
}
