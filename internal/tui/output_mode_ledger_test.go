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
