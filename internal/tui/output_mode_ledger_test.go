package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/core"
	"github.com/treeol/wakil/internal/core/event"
	"github.com/treeol/wakil/internal/core/sessionclient"
)

func TestNewTUIModelWithFacadeOutputMode(t *testing.T) {
	tests := []struct {
		name     string
		input    config.OutputMode
		wantMode config.OutputMode
	}{
		{
			name:     "simple mode",
			input:    config.OutputModeSimple,
			wantMode: config.OutputModeSimple,
		},
		{
			name:     "debug mode",
			input:    config.OutputModeDebug,
			wantMode: config.OutputModeDebug,
		},
		{
			name:     "empty fallback to debug",
			input:    "",
			wantMode: config.OutputModeDebug,
		},
		{
			name:     "invalid fallback to debug",
			input:    "unknown_mode",
			wantMode: config.OutputModeDebug,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeFacade{
				sid:    "s1",
				chatID: "c1",
				snap: sessionclient.ClientSnapshot{
					SessionID:  "s1",
					ChatID:     "c1",
					OutputMode: tt.input,
				},
			}
			m := NewTUIModelWithFacade(f, nil, core.Principal{})
			if m.outputMode != tt.wantMode {
				t.Errorf("NewTUIModelWithFacade outputMode = %q, want %q", m.outputMode, tt.wantMode)
			}
		})
	}
}

func TestOutputModeSimpleGroupedPhaseLedger(t *testing.T) {
	m, f := modelWithOutputMode(config.OutputModeSimple)

	// User prompt
	m.addItem(iUser, "run tasks")

	// Emit mixed tool calls
	m = step(m, evt(event.KindToolCallCompleted, event.ToolCallCompleted{
		ToolCallID: "t1",
		Name:       "read_file",
		Status:     "ok",
		Target:     "main.go",
		DurationMs: 200,
	}, f.sid))

	m = step(m, evt(event.KindToolCallCompleted, event.ToolCallCompleted{
		ToolCallID: "t2",
		Name:       "search_files",
		Status:     "ok",
		Target:     "foo",
		DurationMs: 300,
	}, f.sid))

	m = step(m, evt(event.KindToolCallCompleted, event.ToolCallCompleted{
		ToolCallID:   "t3",
		Name:         "edit_file",
		Status:       "ok",
		Target:       "main.go",
		AddedLines:   15,
		RemovedLines: 3,
		DurationMs:   50,
	}, f.sid))

	m = step(m, evt(event.KindToolCallCompleted, event.ToolCallCompleted{
		ToolCallID:   "t4",
		Name:         "edit_file",
		Status:       "ok",
		Target:       "pkg/util.go",
		AddedLines:   5,
		RemovedLines: 1,
		DurationMs:   30,
	}, f.sid))

	m = step(m, evt(event.KindToolCallCompleted, event.ToolCallCompleted{
		ToolCallID: "t5",
		Name:       "run_shell",
		Status:     "ok",
		Target:     "go test ./...",
		DurationMs: 1500,
	}, f.sid))

	m = step(m, evt(event.KindToolCallCompleted, event.ToolCallCompleted{
		ToolCallID:   "t6",
		Name:         "run_shell",
		Status:       "error",
		Target:       "make lint",
		DurationMs:   800,
		ErrorSnippet: "lint failed: syntax error\nline 42",
	}, f.sid))

	// Turn completed commits tool trail
	m = step(m, evt(event.KindTurnCompleted, event.TurnCompleted{
		TurnID:  "trn_1",
		Outcome: "completed",
	}, f.sid))

	m.refreshViewport()
	view := plain(m.View())

	// Explore group
	if !strings.Contains(view, "explored 1 file, 1 search (500ms)") {
		t.Errorf("view missing expected explore group line, got:\n%s", view)
	}

	// Edit group
	if !strings.Contains(view, "✎ main.go (+15 -3), pkg/util.go (+5 -1)") {
		t.Errorf("view missing expected edit group line, got:\n%s", view)
	}

	// Shell ok line
	if !strings.Contains(view, "✓ go test ./... (1.5s)") {
		t.Errorf("view missing expected shell success line, got:\n%s", view)
	}

	// Shell error line
	if !strings.Contains(view, "✗ make lint (800ms)") {
		t.Errorf("view missing expected shell error line, got:\n%s", view)
	}

	// Indented error tail
	if !strings.Contains(view, "lint failed: syntax error") || !strings.Contains(view, "line 42") {
		t.Errorf("view missing error snippet lines, got:\n%s", view)
	}

	// Debug-mode summary should NOT be visible in simple mode
	if strings.Contains(view, "6 tool calls:") {
		t.Errorf("simple mode view should not render debug tool summary, got:\n%s", view)
	}
}

func TestOutputModeLiveToggle(t *testing.T) {
	m, f := modelWithOutputMode(config.OutputModeSimple)
	m.addItem(iUser, "prompt")

	m = step(m, evt(event.KindToolCallCompleted, event.ToolCallCompleted{
		ToolCallID: "t1",
		Name:       "read_file",
		Status:     "ok",
		Target:     "foo.go",
		DurationMs: 100,
	}, f.sid))

	m = step(m, evt(event.KindTurnCompleted, event.TurnCompleted{
		TurnID:  "trn_1",
		Outcome: "completed",
	}, f.sid))

	m.refreshViewport()
	simpleView := plain(m.View())
	if !strings.Contains(simpleView, "· explored 1 file (100ms)") {
		t.Fatalf("simple mode view missing ledger, got:\n%s", simpleView)
	}
	if strings.Contains(simpleView, "1 tool call: read_file") {
		t.Fatalf("simple mode view unexpectedly has debug summary")
	}

	// 1. Toggle via alt+v key
	m = step(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'v'}, Alt: true})
	if m.outputMode != config.OutputModeDebug {
		t.Errorf("after alt+v, outputMode = %q, want debug", m.outputMode)
	}
	debugView := plain(m.View())
	if !strings.Contains(debugView, "1 tool call: read_file") {
		t.Errorf("debug mode view missing debug summary, got:\n%s", debugView)
	}
	if strings.Contains(debugView, "· explored") {
		t.Errorf("debug mode view unexpectedly has simple ledger")
	}

	// 2. Toggle via f3 key
	m = step(m, tea.KeyMsg{Type: tea.KeyF3})
	if m.outputMode != config.OutputModeSimple {
		t.Errorf("after f3, outputMode = %q, want simple", m.outputMode)
	}
	m.refreshViewport()
	if !strings.Contains(plain(m.View()), "· explored") {
		t.Errorf("switched back to simple mode, view should have ledger")
	}

	// 3. Toggle via /output slash command
	m = m.handleOutputCommand("/output debug")
	if m.outputMode != config.OutputModeDebug {
		t.Errorf("after /output debug, outputMode = %q, want debug", m.outputMode)
	}

	m = m.handleOutputCommand("/output simple")
	if m.outputMode != config.OutputModeSimple {
		t.Errorf("after /output simple, outputMode = %q, want simple", m.outputMode)
	}

	m = m.handleOutputCommand("/output")
	if m.outputMode != config.OutputModeDebug {
		t.Errorf("after bare /output, outputMode = %q, want debug", m.outputMode)
	}

	m = m.handleOutputCommand("/output   simple   ")
	if m.outputMode != config.OutputModeSimple {
		t.Errorf("after /output with whitespace, outputMode = %q, want simple", m.outputMode)
	}
}

func TestClassifyTool(t *testing.T) {
	tests := []struct {
		name string
		want string
	}{
		{"read_file", "explore"},
		{"read_file_full", "explore"},
		{"read_raw", "explore"},
		{"search_files", "explore"},
		{"git_diff", "explore"},
		{"lsp_definition", "explore"},
		{"browser_navigate", "explore"},
		{"edit_file", "edit"},
		{"write_file", "edit"},
		{"write", "edit"},
		{"revise", "edit"},
		{"delete_file", "edit"},
		{"run_shell", "shell"},
		{"run_background", "shell"},
		{"dispatch_subagent", "other"},
		{"unknown_tool_xyz", "other"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifyTool(tt.name); got != tt.want {
				t.Errorf("classifyTool(%q) = %q, want %q", tt.name, got, tt.want)
			}
		})
	}
}

func TestExploreAndEditFailuresVisible(t *testing.T) {
	m, f := modelWithOutputMode(config.OutputModeSimple)
	m.addItem(iUser, "do work")

	// Failed read_file with operational error (permission denied)
	m = step(m, evt(event.KindToolCallCompleted, event.ToolCallCompleted{
		ToolCallID:   "t1",
		Name:         "read_file",
		Status:       "error",
		Target:       "secret.key",
		DurationMs:   10,
		ErrorSnippet: "permission denied",
	}, f.sid))

	// Failed edit_file
	m = step(m, evt(event.KindToolCallCompleted, event.ToolCallCompleted{
		ToolCallID:   "t2",
		Name:         "edit_file",
		Status:       "error",
		Target:       "main.go",
		DurationMs:   20,
		ErrorSnippet: "old_string not found",
	}, f.sid))

	// Turn completed commits
	m = step(m, evt(event.KindTurnCompleted, event.TurnCompleted{
		TurnID:  "trn_1",
		Outcome: "completed",
	}, f.sid))

	m.refreshViewport()
	view := plain(m.View())

	// Failures must be explicitly shown with ✗ and error snippets, not counted as successful
	if !strings.Contains(view, "✗ secret.key") {
		t.Errorf("expected failed explore tool with ✗, view was:\n%s", view)
	}
	if !strings.Contains(view, "permission denied") {
		t.Errorf("expected explore error snippet, view was:\n%s", view)
	}
	if !strings.Contains(view, "✗ main.go") {
		t.Errorf("expected failed edit tool with ✗, view was:\n%s", view)
	}
	if !strings.Contains(view, "old_string not found") {
		t.Errorf("expected edit error snippet, view was:\n%s", view)
	}
	if strings.Contains(view, "explored 1 file") {
		t.Errorf("failed read_file must not be counted as successfully explored file")
	}
}

func TestOutputModeSlashCommandRealEnterDispatch(t *testing.T) {
	m, _ := modelWithOutputMode(config.OutputModeSimple)

	// 1. Submit "/output debug" via real Enter key in idle state
	m.ta.SetValue("/output debug")
	m = step(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.outputMode != config.OutputModeDebug {
		t.Errorf("after Enter on /output debug, outputMode = %q, want debug", m.outputMode)
	}
	if m.ta.Value() != "" {
		t.Errorf("textarea should be cleared after slash command, got %q", m.ta.Value())
	}

	// 2. Submit "/output simple" via real Enter key in idle state
	m.ta.SetValue("/output simple")
	m = step(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.outputMode != config.OutputModeSimple {
		t.Errorf("after Enter on /output simple, outputMode = %q, want simple", m.outputMode)
	}
	if m.ta.Value() != "" {
		t.Errorf("textarea should be cleared, got %q", m.ta.Value())
	}

	// 3. Submit "/output" (toggle)
	m.ta.SetValue("/output")
	m = step(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.outputMode != config.OutputModeDebug {
		t.Errorf("after Enter on bare /output, outputMode = %q, want debug", m.outputMode)
	}

	// 4. Invalid subcommand "/output invalid_arg"
	m.ta.SetValue("/output invalid_arg")
	m = step(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.outputMode != config.OutputModeDebug {
		t.Errorf("invalid arg must not change outputMode, got %q", m.outputMode)
	}
	lastItem := (*m.items)[len(*m.items)-1].text
	if !strings.Contains(lastItem, "usage is /output") {
		t.Errorf("expected usage message, got %q", lastItem)
	}

	// 5. Unknown command prefix like "/outputfoo" should NOT be intercepted by /output
	prevLen := len(*m.items)
	m.ta.SetValue("/outputfoo")
	m = step(m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(*m.items) > prevLen {
		lastItem = (*m.items)[len(*m.items)-1].text
		if strings.Contains(lastItem, "usage is /output") {
			t.Errorf("/outputfoo must not be treated as /output command, got %q", lastItem)
		}
	}
}

func TestStateConfirmBlocksToggleKeys(t *testing.T) {
	m, f := modelWithOutputMode(config.OutputModeSimple)

	// Simulate approval request -> enters stateConfirm
	m = step(m, evt(event.KindApprovalRequested, event.ApprovalRequested{
		ApprovalID: "apr_1",
		ToolName:   "run_shell",
		Headline:   "run rm -rf /",
	}, f.sid))

	if m.state != stateConfirm {
		t.Fatalf("expected stateConfirm, got %v", m.state)
	}

	// Pressing alt+v during approval confirm gate must NOT toggle outputMode
	m = step(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'v'}, Alt: true})
	if m.outputMode != config.OutputModeSimple {
		t.Errorf("stateConfirm should block alt+v, but outputMode changed to %q", m.outputMode)
	}

	// Pressing f3 during approval confirm gate must NOT toggle outputMode
	m = step(m, tea.KeyMsg{Type: tea.KeyF3})
	if m.outputMode != config.OutputModeSimple {
		t.Errorf("stateConfirm should block f3, but outputMode changed to %q", m.outputMode)
	}
}

func TestNonLedgerItemCachePreservedOnToggle(t *testing.T) {
	m, _ := modelWithOutputMode(config.OutputModeSimple)
	m.addItem(iUser, "user query")
	m.addItem(iAsst, "assistant answer")

	// Trigger initial prefix render to populate item cache
	m.refreshViewport()

	userCache := (*m.items)[0].cache
	asstCache := (*m.items)[1].cache
	if userCache == "" || asstCache == "" {
		t.Fatalf("caches should be populated after refreshViewport")
	}

	// Toggle output mode: simple (borderless, width w) and debug (boxed, width
	// innerW = w-2) use different framing and widths, so iUser and iAsst
	// re-render cleanly at their new mode's width without stale borders.
	m, _ = m.toggleOutputMode()
	m.refreshViewport()

	if (*m.items)[0].cache == "" || (*m.items)[1].cache == "" {
		t.Errorf("caches should remain populated after toggle and refreshViewport")
	}
	if (*m.items)[0].cacheW != m.vp.Width-turnBoxBorderW {
		t.Errorf("debug user cacheW = %d, want %d", (*m.items)[0].cacheW, m.vp.Width-turnBoxBorderW)
	}
}

func TestLiveLedgerTailBoundedHeight(t *testing.T) {
	trail := make([]completedToolLine, 0, 20)
	for i := 0; i < 20; i++ {
		trail = append(trail, completedToolLine{
			name:       "run_shell",
			class:      "shell",
			target:     "echo hi",
			durationMs: 10,
			ok:         true,
		})
	}

	tail := renderLiveLedgerTail(trail, 100)
	lines := strings.Split(plain(tail), "\n")
	if len(lines) > 3 {
		t.Errorf("live ledger tail must be bounded to at most 3 lines, got %d lines:\n%s", len(lines), tail)
	}
}

func TestIsExploratoryMiss(t *testing.T) {
	tests := []struct {
		name string
		line completedToolLine
		want bool
	}{
		{
			name: "read_file file not found",
			line: completedToolLine{name: "read_file", class: "explore", ok: false, errSnippet: "ERROR: file not found: foo.go"},
			want: true,
		},
		{
			name: "read_file_full file not found with hint",
			line: completedToolLine{name: "read_file_full", class: "explore", ok: false, errSnippet: "ERROR: file not found: bar.go (entries in .: baz.go)"},
			want: true,
		},
		{
			name: "list_dir no such file",
			line: completedToolLine{name: "list_dir", class: "explore", ok: false, errSnippet: "ERROR: no such file or directory"},
			want: true,
		},
		{
			name: "read_file permission denied",
			line: completedToolLine{name: "read_file", class: "explore", ok: false, errSnippet: "ERROR: open /root/secret: permission denied"},
			want: false,
		},
		{
			name: "read_file outside workspace",
			line: completedToolLine{name: "read_file", class: "explore", ok: false, errSnippet: "ERROR: path escapes workspace: /etc/passwd"},
			want: false,
		},
		{
			name: "edit_file file not found is not explore",
			line: completedToolLine{name: "edit_file", class: "edit", ok: false, errSnippet: "ERROR: could not read foo.go: file not found"},
			want: false,
		},
		{
			name: "run_shell not found is not explore",
			line: completedToolLine{name: "run_shell", class: "shell", ok: false, errSnippet: "bash: foo: command not found"},
			want: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isExploratoryMiss(tc.line); got != tc.want {
				t.Errorf("isExploratoryMiss(%+v) = %v, want %v", tc.line, got, tc.want)
			}
		})
	}
}

func TestExploratoryMissFolding_WithSuccesses(t *testing.T) {
	m, f := modelWithOutputMode(config.OutputModeSimple)
	m.addItem(iUser, "explore files")

	m = step(m, evt(event.KindToolCallCompleted, event.ToolCallCompleted{
		ToolCallID: "t1",
		Name:       "read_file",
		Status:     "ok",
		Target:     "main.go",
		DurationMs: 100,
	}, f.sid))

	m = step(m, evt(event.KindToolCallCompleted, event.ToolCallCompleted{
		ToolCallID:   "t2",
		Name:         "read_file",
		Status:       "error",
		Target:       "agent.go",
		DurationMs:   50,
		ErrorSnippet: "ERROR: file not found: agent.go (entries in .: main.go)",
	}, f.sid))

	m = step(m, evt(event.KindTurnCompleted, event.TurnCompleted{
		TurnID:  "trn_1",
		Outcome: "completed",
	}, f.sid))

	m.refreshViewport()
	view := plain(m.View())

	// Exploratory miss folded into single explore line
	if !strings.Contains(view, "· explored 1 file (1 not found, 150ms)") {
		t.Errorf("view missing folded explore line with miss count, got:\n%s", view)
	}

	// Must NOT contain failure mark ✗ for exploratory miss
	if strings.Contains(view, "✗ agent.go") {
		t.Errorf("view must not render failure ✗ for exploratory miss, got:\n%s", view)
	}
}

func TestExploratoryMissFolding_OnlyMisses(t *testing.T) {
	m, f := modelWithOutputMode(config.OutputModeSimple)
	m.addItem(iUser, "probe paths")

	m = step(m, evt(event.KindToolCallCompleted, event.ToolCallCompleted{
		ToolCallID:   "t1",
		Name:         "read_file",
		Status:       "error",
		Target:       "missing1.go",
		DurationMs:   20,
		ErrorSnippet: "ERROR: file not found: missing1.go",
	}, f.sid))

	m = step(m, evt(event.KindToolCallCompleted, event.ToolCallCompleted{
		ToolCallID:   "t2",
		Name:         "read_file_full",
		Status:       "error",
		Target:       "missing2.go",
		DurationMs:   25,
		ErrorSnippet: "ERROR: file not found: missing2.go",
	}, f.sid))

	m = step(m, evt(event.KindTurnCompleted, event.TurnCompleted{
		TurnID:  "trn_1",
		Outcome: "completed",
	}, f.sid))

	m.refreshViewport()
	view := plain(m.View())

	if !strings.Contains(view, "· probed 2 paths (none found, 45ms)") {
		t.Errorf("view missing probed line for only-misses turn, got:\n%s", view)
	}

	if strings.Contains(view, "✗") {
		t.Errorf("view must not render failure ✗ for exploratory misses, got:\n%s", view)
	}
}

func TestExploratoryMissFolding_WithRealErrors(t *testing.T) {
	m, f := modelWithOutputMode(config.OutputModeSimple)
	m.addItem(iUser, "mixed explore")

	m = step(m, evt(event.KindToolCallCompleted, event.ToolCallCompleted{
		ToolCallID: "t1",
		Name:       "read_file",
		Status:     "ok",
		Target:     "main.go",
		DurationMs: 80,
	}, f.sid))

	m = step(m, evt(event.KindToolCallCompleted, event.ToolCallCompleted{
		ToolCallID:   "t2",
		Name:         "read_file",
		Status:       "error",
		Target:       "speculative.go",
		DurationMs:   20,
		ErrorSnippet: "ERROR: file not found: speculative.go",
	}, f.sid))

	m = step(m, evt(event.KindToolCallCompleted, event.ToolCallCompleted{
		ToolCallID:   "t3",
		Name:         "read_file",
		Status:       "error",
		Target:       "/forbidden/file.txt",
		DurationMs:   15,
		ErrorSnippet: "ERROR: open /forbidden/file.txt: permission denied",
	}, f.sid))

	m = step(m, evt(event.KindTurnCompleted, event.TurnCompleted{
		TurnID:  "trn_1",
		Outcome: "completed",
	}, f.sid))

	m.refreshViewport()
	view := plain(m.View())

	// Exploratory miss folded with success
	if !strings.Contains(view, "· explored 1 file (1 not found, 100ms)") {
		t.Errorf("view missing folded explore line with miss count, got:\n%s", view)
	}

	// Genuine error rendered with ✗ and snippet
	if !strings.Contains(view, "✗ /forbidden/file.txt (15ms)") {
		t.Errorf("view missing failure mark for real error, got:\n%s", view)
	}
	if !strings.Contains(view, "permission denied") {
		t.Errorf("view missing error detail for real error, got:\n%s", view)
	}
}

func TestExploratoryMissFolding_DebugModePreserved(t *testing.T) {
	m, f := modelWithOutputMode(config.OutputModeDebug)
	m.addItem(iUser, "explore in debug mode")

	m = step(m, evt(event.KindToolCallCompleted, event.ToolCallCompleted{
		ToolCallID:   "t1",
		Name:         "read_file",
		Status:       "error",
		Target:       "missing.go",
		DurationMs:   25,
		ErrorSnippet: "ERROR: file not found: missing.go",
	}, f.sid))

	m = step(m, evt(event.KindTurnCompleted, event.TurnCompleted{
		TurnID:  "trn_1",
		Outcome: "completed",
	}, f.sid))

	m.refreshViewport()
	view := plain(m.View())

	// Debug mode must NOT render simple-mode folded ledger lines
	if strings.Contains(view, "· probed") || strings.Contains(view, "· explored") {
		t.Errorf("debug mode view unexpectedly rendered folded ledger line, got:\n%s", view)
	}
	// In debug mode, tool completion line with error status is preserved
	if !strings.Contains(view, "1 tool call: read_file") {
		t.Errorf("debug mode view missing debug tool call line, got:\n%s", view)
	}
}

func TestLedgerPlacement_AboveAssistantResponse(t *testing.T) {
	m, f := modelWithOutputMode(config.OutputModeSimple)
	m.addItem(iUser, "run task")

	// 1. Tool call
	m = step(m, evt(event.KindToolCallCompleted, event.ToolCallCompleted{
		ToolCallID: "t1",
		Name:       "read_file",
		Status:     "ok",
		Target:     "main.go",
		DurationMs: 50,
	}, f.sid))

	// 2. Stream assistant response
	m = step(m, evt(event.KindMessageDelta, event.MessageDelta{
		Text: "Here is the summary of changes.",
	}, f.sid))

	// 3. Complete turn
	m = step(m, evt(event.KindTurnCompleted, event.TurnCompleted{
		TurnID:  "trn_1",
		Outcome: "complete",
	}, f.sid))

	m.refreshViewport()
	view := plain(m.View())

	// Phase ledger must appear BEFORE the assistant's final response text
	ledgerIdx := strings.Index(view, "· explored 1 file")
	asstIdx := strings.Index(view, "Here is the summary of changes.")

	if ledgerIdx < 0 {
		t.Fatalf("view missing phase ledger line, got:\n%s", view)
	}
	if asstIdx < 0 {
		t.Fatalf("view missing assistant response, got:\n%s", view)
	}
	if ledgerIdx > asstIdx {
		t.Errorf("ledger (%d) must appear before assistant response (%d), view was:\n%s", ledgerIdx, asstIdx, view)
	}
}

func TestShellGroup_FoldingAndSupersededRetry(t *testing.T) {
	m, f := modelWithOutputMode(config.OutputModeSimple)
	m.addItem(iUser, "run tests")

	// Earlier failed shell command
	m = step(m, evt(event.KindToolCallCompleted, event.ToolCallCompleted{
		ToolCallID:   "t1",
		Name:         "run_shell",
		Status:       "error",
		Target:       "go test ./...",
		DurationMs:   1200,
		ErrorSnippet: "FAIL: TestFoo",
	}, f.sid))

	// Intermediate edit
	m = step(m, evt(event.KindToolCallCompleted, event.ToolCallCompleted{
		ToolCallID: "t2",
		Name:       "edit_file",
		Status:     "ok",
		Target:     "foo.go",
		DurationMs: 30,
	}, f.sid))

	// Subsequent successful shell command (re-run passed!)
	m = step(m, evt(event.KindToolCallCompleted, event.ToolCallCompleted{
		ToolCallID: "t3",
		Name:       "run_shell",
		Status:     "ok",
		Target:     "go test ./...",
		DurationMs: 1100,
	}, f.sid))

	m = step(m, evt(event.KindTurnCompleted, event.TurnCompleted{
		TurnID:  "trn_1",
		Outcome: "complete",
	}, f.sid))

	m.refreshViewport()
	view := plain(m.View())

	// Succeeded shell group should note recovered retry and not emit stale ✗ block
	if !strings.Contains(view, "✓ go test ./... (1 retry recovered, 2.3s)") {
		t.Errorf("view missing expected recovered shell summary, got:\n%s", view)
	}
	if strings.Contains(view, "✗ go test ./...") || strings.Contains(view, "FAIL: TestFoo") {
		t.Errorf("resolved failure must not expand stale failure block, got:\n%s", view)
	}
}

func TestOtherGroup_OrchestrationPlumbingFolded(t *testing.T) {
	m, f := modelWithOutputMode(config.OutputModeSimple)
	m.addItem(iUser, "plumbing test")

	// wait_for_completion (zero-op noise on ok, should be omitted)
	m = step(m, evt(event.KindToolCallCompleted, event.ToolCallCompleted{
		ToolCallID: "t1",
		Name:       "wait_for_completion",
		Status:     "ok",
		Target:     "",
		DurationMs: 10,
	}, f.sid))

	// memory_put
	m = step(m, evt(event.KindToolCallCompleted, event.ToolCallCompleted{
		ToolCallID: "t2",
		Name:       "memory_put",
		Status:     "ok",
		Target:     "plan/current",
		DurationMs: 15,
	}, f.sid))

	// mashura__review
	m = step(m, evt(event.KindToolCallCompleted, event.ToolCallCompleted{
		ToolCallID: "t3",
		Name:       "mashura__review",
		Status:     "ok",
		Target:     "plan",
		DurationMs: 800,
	}, f.sid))

	// Non-fatal memory_forget not found
	m = step(m, evt(event.KindToolCallCompleted, event.ToolCallCompleted{
		ToolCallID:   "t4",
		Name:         "memory_forget",
		Status:       "error",
		Target:       "plan/current",
		DurationMs:   5,
		ErrorSnippet: "ERROR: memory forget: not found",
	}, f.sid))

	m = step(m, evt(event.KindTurnCompleted, event.TurnCompleted{
		TurnID:  "trn_1",
		Outcome: "complete",
	}, f.sid))

	m.refreshViewport()
	view := plain(m.View())

	// Internal orchestration folded into single summary line
	if !strings.Contains(view, "· ran mashura__review, 1 memory op") {
		t.Errorf("view missing folded orchestration line, got:\n%s", view)
	}
	// Zero-op wait_for_completion and non-fatal memory_forget must not emit failure mark
	if strings.Contains(view, "✗") {
		t.Errorf("view must not contain failure mark for plumbing, got:\n%s", view)
	}
}

func TestEditGroup_TargetCorrelatedRecovery(t *testing.T) {
	t.Run("same file retry recovered", func(t *testing.T) {
		m, f := modelWithOutputMode(config.OutputModeSimple)
		m.addItem(iUser, "edit file")

		// First edit failed on main.go
		m = step(m, evt(event.KindToolCallCompleted, event.ToolCallCompleted{
			ToolCallID:   "t1",
			Name:         "edit_file",
			Status:       "error",
			Target:       "main.go",
			DurationMs:   20,
			ErrorSnippet: "old_string not found",
		}, f.sid))

		// Subsequent edit on main.go succeeded
		m = step(m, evt(event.KindToolCallCompleted, event.ToolCallCompleted{
			ToolCallID: "t2",
			Name:       "edit_file",
			Status:     "ok",
			Target:     "main.go",
			DurationMs: 25,
			AddedLines: 5,
		}, f.sid))

		m = step(m, evt(event.KindTurnCompleted, event.TurnCompleted{
			TurnID:  "trn_1",
			Outcome: "complete",
		}, f.sid))

		m.refreshViewport()
		view := plain(m.View())

		if !strings.Contains(view, "✎ main.go (+5) (1 retry recovered)") {
			t.Errorf("view missing recovered edit line, got:\n%s", view)
		}
		if strings.Contains(view, "✗ main.go") {
			t.Errorf("recovered edit must not emit failure mark, got:\n%s", view)
		}
	})

	t.Run("unrelated edit success does not hide failure", func(t *testing.T) {
		m, f := modelWithOutputMode(config.OutputModeSimple)
		m.addItem(iUser, "edit files")

		// Edit failed on foo.go
		m = step(m, evt(event.KindToolCallCompleted, event.ToolCallCompleted{
			ToolCallID:   "t1",
			Name:         "edit_file",
			Status:       "error",
			Target:       "foo.go",
			DurationMs:   20,
			ErrorSnippet: "old_string not found in foo.go",
		}, f.sid))

		// Edit succeeded on bar.go
		m = step(m, evt(event.KindToolCallCompleted, event.ToolCallCompleted{
			ToolCallID: "t2",
			Name:       "edit_file",
			Status:     "ok",
			Target:     "bar.go",
			DurationMs: 25,
			AddedLines: 8,
		}, f.sid))

		m = step(m, evt(event.KindTurnCompleted, event.TurnCompleted{
			TurnID:  "trn_1",
			Outcome: "complete",
		}, f.sid))

		m.refreshViewport()
		view := plain(m.View())

		if !strings.Contains(view, "✎ bar.go (+8)") {
			t.Errorf("view missing bar.go edit, got:\n%s", view)
		}
		if !strings.Contains(view, "✗ foo.go") || !strings.Contains(view, "old_string not found in foo.go") {
			t.Errorf("unrelated success must NOT hide foo.go failure, got:\n%s", view)
		}
	})
}

func TestShellGroup_UnrelatedSuccessDoesNotHideFailure(t *testing.T) {
	m, f := modelWithOutputMode(config.OutputModeSimple)
	m.addItem(iUser, "run checks")

	// go test failed
	m = step(m, evt(event.KindToolCallCompleted, event.ToolCallCompleted{
		ToolCallID:   "t1",
		Name:         "run_shell",
		Status:       "error",
		Target:       "go test ./...",
		DurationMs:   1500,
		ErrorSnippet: "FAIL: TestFlaky",
	}, f.sid))

	// git status succeeded
	m = step(m, evt(event.KindToolCallCompleted, event.ToolCallCompleted{
		ToolCallID: "t2",
		Name:       "run_shell",
		Status:     "ok",
		Target:     "git status",
		DurationMs: 30,
	}, f.sid))

	m = step(m, evt(event.KindTurnCompleted, event.TurnCompleted{
		TurnID:  "trn_1",
		Outcome: "complete",
	}, f.sid))

	m.refreshViewport()
	view := plain(m.View())

	// git status succeeded, but go test failure must NOT be hidden!
	if !strings.Contains(view, "✓ git status") {
		t.Errorf("view missing git status success, got:\n%s", view)
	}
	if !strings.Contains(view, "✗ go test ./...") || !strings.Contains(view, "FAIL: TestFlaky") {
		t.Errorf("unrelated shell success must NOT hide go test failure, got:\n%s", view)
	}
	if strings.Contains(view, "retry recovered") {
		t.Errorf("unrelated command must NOT claim retry recovered, got:\n%s", view)
	}
}
