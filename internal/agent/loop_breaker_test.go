package agent

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/proxy"
	wtools "github.com/treeol/wakil/internal/tools"
)

func TestDuplicateReadLoopTripsInUnlimitedParentTurn(t *testing.T) {
	finalMsg := "Stopped repeating search_files; here is what was found."
	// 6 identical search_files calls (with varied key ordering/whitespace to verify
	// canonicalization) in a MaxToolIterations == 0 parent turn:
	// - call 1: executed normally
	// - call 2: executed with duplicateReadAdvisoryNote appended
	// - calls 3, 4, 5: soft-intercepted (returns synthetic suppressed message without re-execution)
	// - call 6: trips duplicateLoopThreshold hard wrap-up on request 7
	srv := sseServer(t,
		toolCallFrames("s1", "search_files", `{"pattern":"custom-override-id","path":"internal/agent"}`),
		toolCallFrames("s2", "search_files", `{"path":"./internal/agent","pattern":"custom-override-id"}`),
		toolCallFrames("s3", "search_files", `{"pattern": "custom-override-id", "path": "internal/agent"}`),
		toolCallFrames("s4", "search_files", `{"pattern":"custom-override-id","path":"internal/agent"}`),
		toolCallFrames("s5", "search_files", `{"pattern":"custom-override-id","path":"internal/agent"}`),
		toolCallFrames("s6", "search_files", `{"pattern":"custom-override-id","path":"internal/agent"}`),
		[]string{contentChunk(finalMsg)},
	)
	defer srv.Close()

	exec := newFakeExecutor()
	exec.files["internal/agent/app_test.go"] = "custom-override-id\n"

	cfg := config.DefaultConfig()
	cfg.MaxToolIterations = 0 // unlimited parent turn
	app := &App{
		Cfg:     cfg,
		Client:  newTestClient(srv.URL),
		Exec:    exec,
		Tools:   wtools.DefaultTools("/work"),
		Confirm: func(_, _, _ string, _ bool) bool { return true },
		Out:     io.Discard,
	}

	final, err := app.Send(context.Background(), "search for custom-override-id")
	if err != nil {
		t.Fatalf("Send returned unexpected error: %v", err)
	}
	if final != finalMsg {
		t.Errorf("final = %q, want %q", final, finalMsg)
	}
	if app.stopReason != "duplicate_read_loop" {
		t.Errorf("stopReason = %q, want %q", app.stopReason, "duplicate_read_loop")
	}

	var toolMsgs []proxy.Message
	var sawBreakerPrompt bool
	for _, m := range app.Conv {
		if m.Role == "tool" {
			toolMsgs = append(toolMsgs, m)
		}
		if m.Role == "user" && strings.HasPrefix(DerefStr(m.Content), duplicateLoopPromptPrefix) {
			sawBreakerPrompt = true
		}
	}
	if len(toolMsgs) != 6 {
		t.Fatalf("executed %d tool calls, want 6", len(toolMsgs))
	}
	if strings.Contains(DerefStr(toolMsgs[0].Content), "identical tool call already executed") {
		t.Errorf("1st call should not carry duplicate advisory: %q", DerefStr(toolMsgs[0].Content))
	}
	if !strings.Contains(DerefStr(toolMsgs[1].Content), "identical tool call already executed earlier in this turn") {
		t.Errorf("2nd identical call missing duplicate advisory suffix: %q", DerefStr(toolMsgs[1].Content))
	}
	// Calls 4, 5, 6 (1-based: toolMsgs[3], toolMsgs[4], toolMsgs[5]) are soft-intercepted
	for i := 3; i <= 5; i++ {
		if !strings.Contains(DerefStr(toolMsgs[i].Content), "[duplicate read/search suppressed:") {
			t.Errorf("call %d missing soft-intercept message: %q", i+1, DerefStr(toolMsgs[i].Content))
		}
	}
	if !sawBreakerPrompt {
		t.Error("expected duplicateLoopBreakerPrompt injected before forced wrap-up")
	}
}

func TestDuplicateReadLoopSoftInterceptSelfCorrection(t *testing.T) {
	finalMsg := "Recovered after soft-intercept and edited file successfully."
	// Call 1 & 2: read_file
	// Call 3 & 4: duplicate read_file -> soft-intercepted (fake executor not called!)
	// Call 5: model self-corrects and calls edit_file -> turn succeeds cleanly without abort error!
	srv := sseServer(t,
		toolCallFrames("r1", "read_file", `{"path":"target.go"}`),
		toolCallFrames("r2", "read_file", `{"path":"target.go"}`),
		toolCallFrames("r3", "read_file", `{"path":"target.go"}`),
		toolCallFrames("r4", "read_file", `{"path":"target.go"}`),
		toolCallFrames("e1", "edit_file", `{"path":"target.go","old_string":"v1","new_string":"v2"}`),
		[]string{contentChunk(finalMsg)},
	)
	defer srv.Close()

	exec := newFakeExecutor()
	exec.files["target.go"] = "package main\n// v1\n"

	cfg := config.DefaultConfig()
	cfg.MaxToolIterations = 0
	app := &App{
		Cfg:     cfg,
		Client:  newTestClient(srv.URL),
		Exec:    exec,
		Tools:   wtools.DefaultTools("/work"),
		Confirm: func(_, _, _ string, _ bool) bool { return true },
		Out:     io.Discard,
	}

	final, err := app.Send(context.Background(), "update target.go")
	if err != nil {
		t.Fatalf("Send returned unexpected error: %v", err)
	}
	if final != finalMsg {
		t.Errorf("final = %q, want %q", final, finalMsg)
	}
	if app.stopReason != "" {
		t.Errorf("stopReason = %q, want empty (clean completion)", app.stopReason)
	}
	if exec.files["target.go"] != "package main\n// v2\n" {
		t.Errorf("target.go was not updated: %q", exec.files["target.go"])
	}
}

func TestInterveningEditResetsDuplicateAndStagnationCounters(t *testing.T) {
	finalMsg := "All edit and re-verify cycles completed cleanly."
	// 3 identical reads -> edit_file -> 3 identical reads -> write_file -> 2 identical reads -> final.
	// Total identical reads across turn = 8 (twice the threshold of 4), and total
	// read iterations > stagnation override (4), yet intervening mutations reset
	// both counters so legitimate edit -> re-verify -> edit cycles never trip!
	srv := sseServer(t,
		toolCallFrames("r1", "read_file", `{"path":"target.go"}`),
		toolCallFrames("r2", "read_file", `{"path":"target.go"}`),
		toolCallFrames("r3", "read_file", `{"path":"target.go"}`),
		toolCallFrames("e1", "edit_file", `{"path":"target.go","old_string":"v1","new_string":"v2"}`),
		toolCallFrames("r4", "read_file", `{"path":"target.go"}`),
		toolCallFrames("r5", "read_file", `{"path":"target.go"}`),
		toolCallFrames("r6", "read_file", `{"path":"target.go"}`),
		toolCallFrames("w1", "write_file", `{"path":"target.go","content":"package main\n// v3\n"}`),
		toolCallFrames("r7", "read_file", `{"path":"target.go"}`),
		toolCallFrames("r8", "read_file", `{"path":"target.go"}`),
		[]string{contentChunk(finalMsg)},
	)
	defer srv.Close()

	exec := newFakeExecutor()
	exec.files["target.go"] = "package main\n// v1\n"

	cfg := config.DefaultConfig()
	cfg.MaxToolIterations = 0
	app := &App{
		Cfg:     cfg,
		Client:  newTestClient(srv.URL),
		Exec:    exec,
		Tools:   wtools.DefaultTools("/work"),
		Confirm: func(_, _, _ string, _ bool) bool { return true },
		Out:     io.Discard,
	}
	app.readStagnationLimitOverride = 4 // strict stagnation cap to prove mutations reset consecutiveReadOnlyIters too

	final, err := app.Send(context.Background(), "update target.go twice and verify")
	if err != nil {
		t.Fatalf("Send returned unexpected error: %v", err)
	}
	if final != finalMsg {
		t.Errorf("final = %q, want %q", final, finalMsg)
	}
	if app.stopReason != "" || app.exhausted {
		t.Errorf("expected normal completion (stopReason=\"\", exhausted=false), got stopReason=%q exhausted=%v", app.stopReason, app.exhausted)
	}
}

func TestDeclinedMutationDoesNotResetDuplicateCounter(t *testing.T) {
	finalMsg := "Wrapped up after duplicate reads despite declined write."
	srv := sseServer(t,
		toolCallFrames("s1", "search_files", `{"pattern":"needle","path":"."}`),
		toolCallFrames("s2", "search_files", `{"pattern":"needle","path":"."}`),
		toolCallFrames("s3", "search_files", `{"pattern":"needle","path":"."}`),
		toolCallFrames("w1", "write_file", `{"path":"out.txt","content":"blocked"}`),
		toolCallFrames("s4", "search_files", `{"pattern":"needle","path":"."}`),
		toolCallFrames("s5", "search_files", `{"pattern":"needle","path":"."}`),
		toolCallFrames("s6", "search_files", `{"pattern":"needle","path":"."}`),
		[]string{contentChunk(finalMsg)},
	)
	defer srv.Close()

	exec := newFakeExecutor()
	cfg := config.DefaultConfig()
	cfg.MaxToolIterations = 0
	app := &App{
		Cfg:    cfg,
		Client: newTestClient(srv.URL),
		Exec:   exec,
		Tools:  wtools.DefaultTools("/work"),
		Confirm: func(toolName, _, _ string, _ bool) bool {
			return toolName != "write_file" // decline write_file
		},
		Out: io.Discard,
	}

	final, err := app.Send(context.Background(), "find needle")
	if err != nil {
		t.Fatalf("Send returned unexpected error: %v", err)
	}
	if final != finalMsg {
		t.Errorf("final = %q, want %q", final, finalMsg)
	}
	if app.stopReason != "duplicate_read_loop" {
		t.Errorf("declined write_file must not reset epoch: stopReason = %q, want duplicate_read_loop", app.stopReason)
	}
}

func TestMixedBatchDuplicateThenMutationDoesNotFalseTrip(t *testing.T) {
	finalMsg := "Edited cleanly in mixed batch."
	// 5 prior reads, then a single assistant batch with [read_file (6th), edit_file (succeeds)].
	// Because the batch concludes with a state-advancing edit, the provisional
	// duplicate trip must be cleared so the next iteration is not force-finished.
	twoToolBatch := []string{
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"r6","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"mix.go\"}"}},{"index":1,"id":"e1","type":"function","function":{"name":"edit_file","arguments":"{\"path\":\"mix.go\",\"old_string\":\"old\",\"new_string\":\"new\"}"}}]},"finish_reason":null}]}`,
		`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
	}
	srv := sseServer(t,
		toolCallFrames("r1", "read_file", `{"path":"mix.go"}`),
		toolCallFrames("r2", "read_file", `{"path":"mix.go"}`),
		toolCallFrames("r3", "read_file", `{"path":"mix.go"}`),
		toolCallFrames("r4", "read_file", `{"path":"mix.go"}`),
		toolCallFrames("r5", "read_file", `{"path":"mix.go"}`),
		twoToolBatch,
		toolCallFrames("r7", "read_file", `{"path":"mix.go"}`),
		[]string{contentChunk(finalMsg)},
	)
	defer srv.Close()

	exec := newFakeExecutor()
	exec.files["mix.go"] = "package main // old\n"

	cfg := config.DefaultConfig()
	cfg.MaxToolIterations = 0
	app := &App{
		Cfg:     cfg,
		Client:  newTestClient(srv.URL),
		Exec:    exec,
		Tools:   wtools.DefaultTools("/work"),
		Confirm: func(_, _, _ string, _ bool) bool { return true },
		Out:     io.Discard,
	}

	final, err := app.Send(context.Background(), "edit mix.go")
	if err != nil {
		t.Fatalf("Send returned unexpected error: %v", err)
	}
	if final != finalMsg {
		t.Errorf("final = %q, want %q", final, finalMsg)
	}
	if app.stopReason != "" {
		t.Errorf("stopReason = %q, want empty (mutation in batch should clear provisional duplicate trip)", app.stopReason)
	}
}

func TestReadOnlyStagnationBackstopWarnsAndTrips(t *testing.T) {
	finalMsg := "Summarizing findings after reaching read-only exploration limit."
	// Distinct read queries (no duplicates!) in an unlimited MaxToolIterations == 0 turn:
	// With limit override = 6, warning threshold = 4 (6 * 3 / 4 = 4).
	var frames [][]string
	for i := 1; i <= 6; i++ {
		frames = append(frames, toolCallFrames(
			fmt.Sprintf("q%d", i),
			"search_files",
			fmt.Sprintf(`{"pattern":"distinct_symbol_%d","path":"internal"}`, i),
		))
	}
	frames = append(frames, []string{contentChunk(finalMsg)})

	srv := sseServer(t, frames...)
	defer srv.Close()

	exec := newFakeExecutor()
	cfg := config.DefaultConfig()
	cfg.MaxToolIterations = 0
	app := &App{
		Cfg:     cfg,
		Client:  newTestClient(srv.URL),
		Exec:    exec,
		Tools:   wtools.DefaultTools("/work"),
		Confirm: func(_, _, _ string, _ bool) bool { return true },
		Out:     io.Discard,
	}
	app.readStagnationLimitOverride = 6

	final, err := app.Send(context.Background(), "audit internal symbols")
	if err != nil {
		t.Fatalf("Send returned unexpected error: %v", err)
	}
	if final != finalMsg {
		t.Errorf("final = %q, want %q", final, finalMsg)
	}
	if app.stopReason != "read_only_stagnation" {
		t.Errorf("stopReason = %q, want %q", app.stopReason, "read_only_stagnation")
	}

	var toolMsgs []proxy.Message
	var warningCount int
	var sawStagnationPrompt bool
	for _, m := range app.Conv {
		if m.Role == "tool" {
			toolMsgs = append(toolMsgs, m)
			if strings.Contains(DerefStr(m.Content), "[warning: 4 consecutive read-only iterations") {
				warningCount++
			}
		}
		if m.Role == "user" && strings.HasPrefix(DerefStr(m.Content), readStagnationPromptPrefix) {
			sawStagnationPrompt = true
		}
	}
	if len(toolMsgs) != 6 {
		t.Fatalf("executed %d read-only iterations, want 6", len(toolMsgs))
	}
	if warningCount != 1 {
		t.Errorf("warningCount = %d, want 1 (injected at warn threshold iter 4)", warningCount)
	}
	if !sawStagnationPrompt {
		t.Error("expected readStagnationBreakerPrompt injected on forced wrap-up")
	}

	// M9: Verify SendOutcome produces TurnFinal when forceFinish synthesizes non-empty summary
	srv2 := sseServer(t, frames...)
	defer srv2.Close()
	app2 := &App{
		Cfg:     cfg,
		Client:  newTestClient(srv2.URL),
		Exec:    exec,
		Tools:   wtools.DefaultTools("/work"),
		Confirm: func(_, _, _ string, _ bool) bool { return true },
		Out:     io.Discard,
	}
	app2.readStagnationLimitOverride = 6
	out, err2 := app2.SendOutcome(context.Background(), "audit internal symbols")
	if err2 != nil {
		t.Fatalf("SendOutcome returned unexpected error: %v", err2)
	}
	if out.Kind != TurnFinal {
		t.Errorf("SendOutcome.Kind = %v, want TurnFinal after successful forceFinish summary", out.Kind)
	}
	if out.Text != finalMsg {
		t.Errorf("SendOutcome.Text = %q, want %q", out.Text, finalMsg)
	}
}

func TestReadStagnationWarnThresholdDefault60Is45(t *testing.T) {
	if got := readStagnationWarnThreshold(parentReadStagnationLimit); got != 45 {
		t.Errorf("readStagnationWarnThreshold(%d) = %d, want 45", parentReadStagnationLimit, got)
	}
}

func TestDuplicateReadLoopTripsSubagentBeforeHighIterationCap(t *testing.T) {
	finalMsg := `{"objective":"find symbol","status":"incomplete","findings":[]}`
	// Subagent turns have MaxToolIterations = 25 and ToolCache enabled (so the 2nd+
	// identical read produces a dedupRefusal). Repeating the same refused read 6 times
	// must trip duplicate_read_loop at iter 6 instead of burning all 25 iterations!
	srv := sseServer(t,
		toolCallFrames("c1", "read_file", `{"path":"sub.go"}`),
		toolCallFrames("c2", "read_file", `{"path":"sub.go"}`),
		toolCallFrames("c3", "read_file", `{"path":"sub.go"}`),
		toolCallFrames("c4", "read_file", `{"path":"sub.go"}`),
		toolCallFrames("c5", "read_file", `{"path":"sub.go"}`),
		toolCallFrames("c6", "read_file", `{"path":"sub.go"}`),
		[]string{contentChunk(finalMsg)},
	)
	defer srv.Close()

	exec := newFakeExecutor()
	exec.files["sub.go"] = "package sub\n"

	cfg := config.DefaultConfig()
	cfg.MaxToolIterations = 25
	app := &App{
		Cfg:        cfg,
		Client:     newTestClient(srv.URL),
		Exec:       exec,
		Tools:      wtools.DiscoveryTools("/work"),
		ToolCache:  map[string]*toolDedupEntry{},
		IsSubagent: true,
		Confirm:    func(_, _, _ string, _ bool) bool { return true },
		Out:        io.Discard,
	}

	final, err := app.Send(context.Background(), "read sub.go")
	if err != nil {
		t.Fatalf("Send returned unexpected error: %v", err)
	}
	if final != finalMsg {
		t.Errorf("final = %q, want %q", final, finalMsg)
	}
	if app.stopReason != "duplicate_read_loop" {
		t.Errorf("stopReason = %q, want %q", app.stopReason, "duplicate_read_loop")
	}
	toolResults := 0
	for _, m := range app.Conv {
		if m.Role == "tool" {
			toolResults++
		}
	}
	if toolResults != 6 {
		t.Errorf("toolResults = %d, want 6 (stopped well before MaxToolIterations=25)", toolResults)
	}
}

func TestCollapseNotePreservesSearchTargetsWithinBudget(t *testing.T) {
	w := []proxy.Message{
		tcMsg("tc1", "edit_file", `{"path":"internal/agent/app.go","old_string":"a","new_string":"b"}`),
		trMsg("tc1", "edit_file", "edited"),
		tcMsg("tc2", "search_files", `{"pattern":"custom-override-id","path":"internal/agent/app_test.go"}`),
		trMsg("tc2", "search_files", bigContent),
		tcMsg("tc3", "find_files", `{"pattern":"*breaker*.go","path":"internal/agent"}`),
		trMsg("tc3", "find_files", "internal/agent/confinement_breaker_test.go"),
	}
	note := buildCollapseNote(1, w, "/fake/archive/turn-1.txt")
	if len(note) > noteCapBytes {
		t.Errorf("len(note) = %d, exceeds noteCapBytes (%d)", len(note), noteCapBytes)
	}
	for _, want := range []string{
		"write targets: internal/agent/app.go",
		`searched: internal/agent/app_test.go ("custom-override-id"), internal/agent ("*breaker*.go")`,
	} {
		if !strings.Contains(note, want) {
			t.Errorf("collapse note missing %q:\n%s", want, note)
		}
	}

	// Verify huge search patterns never trigger the minimal-note fallback that drops write targets.
	var heavy []proxy.Message
	for i := 0; i < 12; i++ {
		heavy = append(heavy,
			tcMsg(fmt.Sprintf("w%d", i), "write_file", fmt.Sprintf(`{"path":"pkg/sub/long_filename_number_%02d.go","content":"x"}`, i)),
			trMsg(fmt.Sprintf("w%d", i), "write_file", "ok"),
		)
	}
	for i := 0; i < 10; i++ {
		heavy = append(heavy,
			tcMsg(fmt.Sprintf("s%d", i), "search_files", fmt.Sprintf(`{"pattern":%q,"path":"internal/very/deep/directory/structure/%02d"}`, strings.Repeat("regex_branch_", 20), i)),
			trMsg(fmt.Sprintf("s%d", i), "search_files", bigContent),
		)
	}
	heavyNote := buildCollapseNote(2, heavy, "/fake/archive/turn-2-long-archive-name.txt")
	if len(heavyNote) > noteCapBytes {
		t.Errorf("len(heavyNote) = %d, exceeds noteCapBytes (%d)", len(heavyNote), noteCapBytes)
	}
	if !strings.Contains(heavyNote, "write targets: pkg/sub/long_filename_number_00.go") {
		t.Errorf("heavyNote dropped concrete write targets due to search bloat:\n%s", heavyNote)
	}
}

func TestSingleBatchParallelDuplicatesDoNotImmediateTrip(t *testing.T) {
	finalMsg := "Completed after seeing parallel batch output."
	// 4 identical read_file calls emitted in a SINGLE assistant batch (iter 0)
	// must NOT force-finish before the model even sees the first result.
	fourInOneBatch := []string{
		`{"choices":[{"delta":{"tool_calls":[` +
			`{"index":0,"id":"p1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"one.go\"}"}},` +
			`{"index":1,"id":"p2","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"one.go\"}"}},` +
			`{"index":2,"id":"p3","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"one.go\"}"}},` +
			`{"index":3,"id":"p4","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"one.go\"}"}}` +
			`]},"finish_reason":null}]}`,
		`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
	}
	srv := sseServer(t,
		fourInOneBatch,
		[]string{contentChunk(finalMsg)},
	)
	defer srv.Close()

	exec := newFakeExecutor()
	exec.files["one.go"] = "package one\n"

	cfg := config.DefaultConfig()
	cfg.MaxToolIterations = 0
	app := &App{
		Cfg:     cfg,
		Client:  newTestClient(srv.URL),
		Exec:    exec,
		Tools:   wtools.DefaultTools("/work"),
		Confirm: func(_, _, _ string, _ bool) bool { return true },
		Out:     io.Discard,
	}

	final, err := app.Send(context.Background(), "inspect one.go")
	if err != nil {
		t.Fatalf("Send returned unexpected error: %v", err)
	}
	if final != finalMsg {
		t.Errorf("final = %q, want %q", final, finalMsg)
	}
	if app.stopReason != "" {
		t.Errorf("stopReason = %q, want empty (single-batch parallel duplicates count as 1 iteration)", app.stopReason)
	}
}

// TestLoopBreaker_ReReadAllowedAfterInterveningProgress (M9) verifies that re-reading
// a target after exploring 10+ distinct intervening targets or after wait_for_completion
// does not trigger duplicate_read_loop or soft suppression.
func TestLoopBreaker_ReReadAllowedAfterInterveningProgress(t *testing.T) {
	finalMsg := "Final summary after broad discovery."
	// Target file "main.go" is read at iter 1.
	// Then 10 distinct files "f1.go".."f10.go" are read.
	// Then "main.go" is re-read at iter 12.
	// Since 10 distinct files intervened, "main.go"'s repeat count was reset.
	var frames [][]string
	frames = append(frames, toolCallFrames("c0", "read_file", `{"path":"main.go"}`))
	for i := 1; i <= 10; i++ {
		frames = append(frames, toolCallFrames(fmt.Sprintf("c%d", i), "read_file", fmt.Sprintf(`{"path":"f%d.go"}`, i)))
	}
	frames = append(frames, toolCallFrames("c11", "read_file", `{"path":"main.go"}`))
	frames = append(frames, []string{contentChunk(finalMsg)})

	srv := sseServer(t, frames...)
	defer srv.Close()

	exec := newFakeExecutor()
	exec.files["main.go"] = "package main\n"
	for i := 1; i <= 10; i++ {
		exec.files[fmt.Sprintf("f%d.go", i)] = fmt.Sprintf("package p%d\n", i)
	}

	cfg := config.DefaultConfig()
	cfg.MaxToolIterations = 0
	app := &App{
		Cfg:     cfg,
		Client:  newTestClient(srv.URL),
		Exec:    exec,
		Tools:   wtools.DefaultTools("/work"),
		Confirm: func(_, _, _ string, _ bool) bool { return true },
		Out:     io.Discard,
	}

	final, err := app.Send(context.Background(), "read main, explore, re-read main")
	if err != nil {
		t.Fatalf("Send failed: %v", err)
	}
	if final != finalMsg {
		t.Errorf("final = %q, want %q", final, finalMsg)
	}
	if app.stopReason != "" {
		t.Errorf("stopReason = %q, want empty (re-read after 10 distinct targets allowed)", app.stopReason)
	}
	for _, m := range app.Conv {
		if m.Role == "tool" && strings.Contains(DerefStr(m.Content), "[duplicate read/search suppressed:") {
			t.Errorf("unexpected soft-suppression found in tool message: %s", DerefStr(m.Content))
		}
	}
}

// TestLoopBreaker_TwoFilePingPongStillTrips (M9) verifies that tight 2-file
// A -> B -> A -> B oscillation without 10 distinct intervening targets still trips
// duplicateLoopThreshold and triggers forceFinish.
func TestLoopBreaker_TwoFilePingPongStillTrips(t *testing.T) {
	finalMsg := "Ping pong stopped."
	// Alternate between A and B 6 times each (12 iterations total).
	var frames [][]string
	for i := 1; i <= 6; i++ {
		frames = append(frames, toolCallFrames(fmt.Sprintf("a%d", i), "read_file", `{"path":"a.go"}`))
		frames = append(frames, toolCallFrames(fmt.Sprintf("b%d", i), "read_file", `{"path":"b.go"}`))
	}
	frames = append(frames, []string{contentChunk(finalMsg)})

	srv := sseServer(t, frames...)
	defer srv.Close()

	exec := newFakeExecutor()
	exec.files["a.go"] = "package a\n"
	exec.files["b.go"] = "package b\n"

	cfg := config.DefaultConfig()
	cfg.MaxToolIterations = 0
	app := &App{
		Cfg:     cfg,
		Client:  newTestClient(srv.URL),
		Exec:    exec,
		Tools:   wtools.DefaultTools("/work"),
		Confirm: func(_, _, _ string, _ bool) bool { return true },
		Out:     io.Discard,
	}

	final, err := app.Send(context.Background(), "ping pong read")
	if err != nil {
		t.Fatalf("Send failed: %v", err)
	}
	if final != finalMsg {
		t.Errorf("final = %q, want %q", final, finalMsg)
	}
	if app.stopReason != "duplicate_read_loop" {
		t.Errorf("stopReason = %q, want %q", app.stopReason, "duplicate_read_loop")
	}
}
