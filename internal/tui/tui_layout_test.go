package tui

import (
	"testing"

	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"
)

// layoutModel builds a tuiModel with just enough state for sizes() to run.
func layoutModel(w, h int) tuiModel {
	ta := textarea.New()
	ta.SetHeight(3)
	return tuiModel{facade: &fakeFacade{sid: "sess_tui_test", chatID: "chat123"}, ta: ta, width: w, height: h, hadTurn: true}
}

// heightInvariant checks that viewport + border(2) + completionHeight + inputOuter
// equals the terminal height exactly. It is the sum that Bubble Tea renders
// into an AltScreen, so any mismatch drifts the cursor tracker. inputOuterH
// already includes the status rows (sizes() adds statusRows()).
func heightInvariant(m tuiModel) (total, want int) {
	_, _, inputOuterH := m.sizes()
	tabH := 0
	if len(m.subTabs) > 0 {
		tabH = 1
	}
	total = m.vp.Height + 2 + m.completionHeight() + tabH + inputOuterH
	return total, m.height
}

// TestLayoutFillsHeightNoGap asserts the conversation pane and the input box
// stack to exactly the terminal height with no blank gap. The status line sits
// above the textarea; its rows are included in inputOuterH via statusRows().
func TestLayoutFillsHeightNoGap(t *testing.T) {
	const w, h = 120, 40

	idle := layoutModel(w, h)
	_, vpH, inputOuterH := idle.sizes()
	topOuterH := vpH + 2 // conv pane outer = inner + border
	if topOuterH+inputOuterH != h {
		t.Fatalf("idle layout leaves a gap: top=%d input=%d sum=%d want %d",
			topOuterH, inputOuterH, topOuterH+inputOuterH, h)
	}
	// Input = bottom border (1) + textarea (3) + status rows (embedded in top
	// divider rule when statusRows() > 0, reclaiming 1 row).
	wantInputH := idle.ta.Height() + 1 + idle.statusRows()
	if idle.statusRows() == 0 {
		wantInputH = idle.ta.Height() + 2
	}
	if inputOuterH != wantInputH {
		t.Fatalf("idle input height = %d, want %d (textarea+bottom-border+status)",
			inputOuterH, wantInputH)
	}

	streaming := layoutModel(w, h)
	streaming.state = stateStreaming
	_, vpH2, inputOuterH2 := streaming.sizes()
	if (vpH2+2)+inputOuterH2 != h {
		t.Fatalf("streaming layout leaves a gap: sum=%d want %d", (vpH2+2)+inputOuterH2, h)
	}
}

// TestLayoutCompletionPickerHeightInvariant checks that opening and closing the
// "@" completion picker keeps the rendered height equal to the terminal height.
// This is the invariant that was broken before the reflow fix: computeCompletion
// set m.comp.active without calling reflow(), leaving m.vp.Height stale and
// causing the viewport to overflow the AltScreen by completionHeight() rows.
func TestLayoutCompletionPickerHeightInvariant(t *testing.T) {
	const w, h = 120, 40
	base := compTree(t) // temp dir with a handful of files

	f := &fakeFacade{sid: "sess_tui_test", chatID: "chat123"}
	f.info.MentionBase = base
	m := newWiringModel(f)
	m = step(m, tea.WindowSizeMsg{Width: w, Height: h})

	vpHBefore := m.vp.Height
	if total, want := heightInvariant(m); total != want {
		t.Fatalf("pre-completion invariant broken: rendered=%d terminal=%d", total, want)
	}

	// Type "@" — computeCompletion should open the picker and reflow should fire.
	m = step(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'@'}})

	if !m.comp.active {
		t.Fatal("picker should be active after typing @")
	}
	compH := m.completionHeight()
	if compH == 0 {
		t.Fatal("completionHeight() must be > 0 with an active picker")
	}

	// Viewport must have shrunk by exactly completionHeight() rows.
	if got, want := m.vp.Height, vpHBefore-compH; got != want {
		t.Errorf("vp.Height with picker open = %d, want %d (shrunk by compH=%d)", got, want, compH)
	}

	// Total rendered height must still equal the terminal height.
	if total, want := heightInvariant(m); total != want {
		t.Errorf("picker-open invariant broken: rendered=%d terminal=%d (overflow=%d)", total, want, total-want)
	}

	// Dismiss with Esc — reflow should fire again and viewport should be restored.
	m = step(m, tea.KeyMsg{Type: tea.KeyEsc})

	if m.comp.active {
		t.Fatal("picker should be inactive after Esc")
	}
	if m.vp.Height != vpHBefore {
		t.Errorf("vp.Height after dismiss = %d, want %d (not restored)", m.vp.Height, vpHBefore)
	}
	if total, want := heightInvariant(m); total != want {
		t.Errorf("post-dismiss invariant broken: rendered=%d terminal=%d", total, want)
	}
}

func TestLayoutViewportHeightConstantAcrossActivity(t *testing.T) {
	const w, h = 100, 40
	f := &fakeFacade{sid: "sess_tui_test", chatID: "chat123"}
	m := newWiringModel(f)
	m = step(m, tea.WindowSizeMsg{Width: w, Height: h})
	m.hadTurn = true // status line active
	m = m.reflow()

	initialVpH := m.vp.Height

	// 1. Idle -> Thinking / Streaming
	m.state = stateStreaming
	m = m.reflow()
	if m.vp.Height != initialVpH {
		t.Fatalf("streaming vp.Height = %d, want constant %d (1-row jitter!)", m.vp.Height, initialVpH)
	}

	// 2. Running tool
	m.runningTool = &runningToolState{name: "run_shell", command: "sleep 10"}
	m = m.reflow()
	if m.vp.Height != initialVpH {
		t.Fatalf("tool running vp.Height = %d, want constant %d (1-row jitter!)", m.vp.Height, initialVpH)
	}

	// 3. Tool completed (settled lastTool)
	m.runningTool = nil
	m.lastTool = &runningToolState{name: "run_shell", command: "sleep 10"}
	m = m.reflow()
	if m.vp.Height != initialVpH {
		t.Fatalf("tool completed vp.Height = %d, want constant %d (1-row jitter!)", m.vp.Height, initialVpH)
	}

	// 4. Return to idle
	m.state = stateIdle
	m.lastTool = nil
	m = m.reflow()
	if m.vp.Height != initialVpH {
		t.Fatalf("back to idle vp.Height = %d, want constant %d (1-row jitter!)", m.vp.Height, initialVpH)
	}
}
