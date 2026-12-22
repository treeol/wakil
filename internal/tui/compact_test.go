package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
)

// forceColors makes lipgloss emit colour escapes (the test profile has none).
func forceColors(t *testing.T) {
	t.Helper()
	old := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.ANSI256)
	t.Cleanup(func() { lipgloss.SetColorProfile(old) })
}

func forceTruecolor(t *testing.T) {
	t.Helper()
	old := splashTruecolor
	splashTruecolor = func() bool { return true }
	t.Cleanup(func() { splashTruecolor = old })
}

func sizedModel(w, h int) tuiModel {
	m := newWiringModel(&fakeFacade{sid: "sess_tui_test", chatID: "chat123"})
	return step(m, tea.WindowSizeMsg{Width: w, Height: h})
}

func TestCompactThresholds(t *testing.T) {
	for _, c := range []struct {
		w, h    int
		compact bool
	}{
		{120, 40, false},
		{compactMinW, compactMinH, false},
		{compactMinW - 1, 40, true},
		{120, compactMinH - 1, true},
		{40, 12, true},
	} {
		m := sizedModel(c.w, c.h)
		if got := m.compact(); got != c.compact {
			t.Errorf("%dx%d: compact = %v, want %v", c.w, c.h, got, c.compact)
		}
	}
}

// Compact: one-row textarea, no status line, nothing beyond the terminal.
func TestCompactLayout(t *testing.T) {
	m := sizedModel(50, 14) // hadTurn=true, so the status line would normally show
	if m.ta.Height() != inputRowsCompact {
		t.Errorf("textarea height = %d, want %d", m.ta.Height(), inputRowsCompact)
	}
	if m.effectiveStatusRows() != 0 || m.statusVisible() {
		t.Error("status line must be hidden in compact mode")
	}
	v := m.View()
	if strings.Contains(ansi.Strip(v), "ctx") || strings.Contains(ansi.Strip(v), "•") {
		t.Errorf("status content rendered in compact mode:\n%s", ansi.Strip(v))
	}
	if h := lipgloss.Height(v); h != 14 {
		t.Errorf("View height = %d, want 14 (sizes() and View() must agree)", h)
	}
	// Growing the window brings the normal layout back.
	m = step(m, tea.WindowSizeMsg{Width: 120, Height: 40})
	if m.ta.Height() != inputRowsNormal || !m.statusVisible() {
		t.Errorf("normal layout not restored: ta=%d statusVisible=%v", m.ta.Height(), m.statusVisible())
	}
}

// Reverse search and the rotation indicator exist only in the status zone, so
// compact mode keeps it for them.
func TestCompactKeepsStatusForSearchAndRotation(t *testing.T) {
	m := sizedModel(50, 14)
	m.rotating = true
	if !m.statusVisible() {
		t.Error("rotation indicator must stay visible in compact mode")
	}
	m.rotating = false
	m.searchActive = true
	if !m.statusVisible() {
		t.Error("reverse search must stay visible in compact mode")
	}
	m = m.reflow()
	if h := lipgloss.Height(m.View()); h != 14 {
		t.Errorf("View height = %d, want 14", h)
	}
}

func TestPromptBarRedWhenAuto(t *testing.T) {
	forceColors(t)
	f := &fakeFacade{sid: "sess_tui_test", chatID: "chat123"}
	m := newWiringModel(f)
	m = step(m, tea.WindowSizeMsg{Width: 120, Height: 40})

	const red, bar = "\x1b[38;5;167m", "❯"
	off := m.renderInputRows()
	if strings.Contains(off, red) {
		t.Error("prompt bar is red with AUTO off")
	}
	f.consent.AutoApprove = true
	on := m.renderInputRows()
	rows := strings.Split(on, "\n")
	if len(rows) != inputRowsNormal {
		t.Fatalf("rows = %d, want %d", len(rows), inputRowsNormal)
	}
	for i, r := range rows {
		plainRow := ansi.Strip(r)
		if i == 0 {
			if !strings.Contains(r, red) || !strings.HasPrefix(plainRow, bar) {
				t.Errorf("row %d: want a red %q bar, got %q", i, bar, r)
			}
		} else {
			if strings.Contains(plainRow, bar) || !strings.HasPrefix(plainRow, "  ") {
				t.Errorf("row %d: want blank 2-space continuation without %q, got %q", i, bar, r)
			}
		}
	}
	// Also in compact mode.
	m = step(m, tea.WindowSizeMsg{Width: 50, Height: 14})
	if got := m.renderInputRows(); !strings.Contains(got, red) || strings.Contains(got, "\n") {
		t.Errorf("compact AUTO bar: want one red row, got %q", got)
	}
}

// TestHistoryFlattensMultiLine verifies the documented history behaviour:
// a multi-line prompt stored via appendHistory is recalled as its
// single-line rendering (TrimSpace per line would split entries; the
// flatten keeps history a plain line list and recall matches the
// glanceable first line).
func TestHistoryFlattensMultiLine(t *testing.T) {
	// The observable contract is at the call site: appendHistory writes
	// the flattened form; recall (loadHistory) returns it as one entry.
	// Test the flatten helper directly through its effect on the file.
	dir := t.TempDir()
	t.Setenv("WAKIL_HISTORY_FILE", dir+"/history")
	appendHistory("line one\nline two\n")
	got := loadHistory()
	if len(got) != 1 || got[0] != "line one line two" {
		t.Fatalf("multi-line history flatten: got %v, want [line one line two]", got)
	}
	// Single-line entries keep intentional double spaces and indentation:
	// replacing newlines/tabs must not collapse all whitespace runs
	// (strings.Fields would have collapsed "echo  a   b" to "echo a b").
	appendHistory("echo  a   b")
	got = loadHistory() // [0] is most recent
	if len(got) == 0 || got[0] != "echo  a   b" {
		t.Fatalf("single-line history corrupted by flatten: got %q", got[0])
	}
	// Leading-edge indentation lost on reload is a STORAGE-format loss:
	// loadHistory TrimSpaces every line (history.go:43), so a stored
	// "  echo" reloads as "echo". The flatten fix above preserves
	// interior double spaces; the edge trim is pre-existing and left
	// alone (a user who indents a prompt in the textarea sees the
	// indentation stripped on recall — documented here, not hidden).
	appendHistory("  indented")
	got = loadHistory()
	if len(got) == 0 || got[0] != "indented" {
		t.Fatalf("leading-edge loss is pre-existing (TrimSpace on load): got %q", got[0])
	}
}

// The input block is exactly m.width wide and inputOuterBoxH tall, and the
// full View fits the terminal.
func TestInputLayout(t *testing.T) {
	m := sizedModel(140, 40)
	in := m.renderInput()
	lines := strings.Split(in, "\n")
	if len(lines) != m.inputRows()+borderH {
		t.Fatalf("input block height = %d, want %d", len(lines), m.inputRows()+borderH)
	}
	for i, l := range lines {
		if w := ansi.StringWidth(l); w != m.width {
			t.Errorf("line %d width = %d, want %d", i, w, m.width)
		}
	}
	if !strings.Contains(ansi.Strip(lines[1]), "❯") {
		t.Error("prompt bar missing from input box")
	}
	if h := lipgloss.Height(m.View()); h > 40 {
		t.Errorf("View height %d exceeds 40", h)
	}
}

// Every size from tiny to large renders within bounds in both layouts.
func TestViewFitsAcrossSizes(t *testing.T) {
	forceTruecolor(t)
	for _, w := range []int{20, 40, 59, 60, 99, 100, 140, 220} {
		for _, h := range []int{6, 12, 17, 18, 30, 60} {
			m := sizedModel(w, h)
			v := m.View()
			if got := lipgloss.Height(v); got > h {
				t.Errorf("%dx%d: View height %d exceeds terminal", w, h, got)
			}
			for i, l := range strings.Split(v, "\n") {
				if lw := ansi.StringWidth(l); lw > w {
					t.Errorf("%dx%d: line %d width %d exceeds terminal", w, h, i, lw)
					break
				}
			}
		}
	}
}
