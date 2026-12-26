package tui

import (
	"strings"
	"testing"

	"github.com/treeol/wakil/internal/core/event"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// TestViewSmokeStatusPlacement renders the full View at a realistic geometry
// and asserts: conversation on top, status line directly above the textarea,
// everything on ONE status row at 120 cols, two rows when narrow.
func TestViewSmokeStatusPlacement(t *testing.T) {
	m := newTabModel() // 100x30 ready model with app
	m = step(m, tea.WindowSizeMsg{Width: 120, Height: 40})

	v := m.View()
	lines := strings.Split(v, "\n")

	// Total height must equal the terminal.
	if lipgloss.Height(v) > 40 {
		t.Fatalf("View height %d exceeds 40", lipgloss.Height(v))
	}

	// Status line = the row containing the braille indicator and a status
	// word ("idle" before the first turn, "awaiting in" after it); it must
	// sit directly above the textarea (bottom region), NOT at the top.
	statusRow := -1
	for i, ln := range lines {
		p := plain(ln)
		if strings.Contains(p, "idle") || strings.Contains(p, "awaiting in") || strings.Contains(p, "⣀⣀") {
			statusRow = i
		}
	}
	if statusRow < 0 {
		t.Fatal("no status braille indicator found in View")
	}
	if statusRow < 30 {
		t.Errorf("status line should be near the bottom (row ≥30), found at row %d", statusRow)
	}

	// At 120 cols everything fits on ONE status row embedded in the horizontal
	// composer divider rule: ── ⣀⣀ idle ... ───, with no duplicate standalone
	// rule line.
	row := plain(lines[statusRow])
	if !strings.Contains(row, "⣀⣀") || !(strings.Contains(row, "idle") || strings.Contains(row, "awaiting in")) {
		t.Errorf("status row should contain the braille indicator and a status word; row=%q", row)
	}
	if !strings.HasPrefix(row, "── ") || !strings.HasSuffix(row, "─") {
		t.Errorf("status row should be embedded in horizontal rule ('── ... ─'); row=%q", row)
	}
	for _, want := range []string{"ctx", "hist"} {
		if !strings.Contains(row, want) {
			t.Errorf("status row should contain %q at 120 cols; row=%q", want, row)
		}
	}
	if statusRow+1 < len(lines) {
		// Row statusRow+1 is the 1-row vertical breathing spacer between the ruled
		// status bar and the composer input.
		spacer := plain(lines[statusRow+1])
		if strings.TrimSpace(spacer) != "" {
			t.Errorf("expected clean blank spacer row below ruled status bar, got: %q", spacer)
		}
	}
}

// TestViewSmokeNarrowWrapsToTwo: with extra segments at a narrow width the
// status zone must wrap to two rows, still directly above the textarea, and
// sizes()/View() stay in agreement.
func TestViewSmokeNarrowWrapsToTwo(t *testing.T) {
	f := &fakeFacade{sid: "sess_tui_test", chatID: "chat123"}
	m := newWiringModel(f)
	m = step(m, tea.WindowSizeMsg{Width: 60, Height: 40})
	// Drive the state change through the message path (a turn start flips the
	// status to "streaming"), then simulate the t/s + flash segments via the
	// copiedMsg handler — both go through the reflow guard.
	m.state = stateStreaming // startTurn equivalent; reflow happens below
	m = m.reflow()
	m = step(m, evt(event.KindTokRate, event.TokRate{Rate: 87}, f.sid))
	m = step(m, copiedMsg{n: 42})
	if got, want := m.statusRows(), len(m.statusLines()); got != want {
		t.Fatalf("statusRows()=%d disagrees with statusLines()=%d", got, want)
	}
	// Status zone consists of the permanent 1-row execution line + 2 wrapped status bar rows = 3 rows.
	if got := m.statusRows(); got != 3 {
		t.Errorf("statusRows() with streaming+plan+flash at 60 cols = %d, want 3", got)
	}
	if lipgloss.Height(m.View()) > 40 {
		t.Errorf("View overflows with 3-row status")
	}
	// The wrapped status zone must still sit directly above the textarea.
	v := m.View()
	lines := strings.Split(v, "\n")
	statusRow := -1
	for i, ln := range lines {
		if strings.Contains(plain(ln), "streaming") {
			statusRow = i
		}
	}
	if statusRow < 0 || statusRow < 29 {
		t.Errorf("2-row status should be near the bottom, status at row %d", statusRow)
	}
}
