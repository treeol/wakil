package tui

import (
	"math/bits"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

// TestOrganicBrailleStepper steps the active 2-cell Braille generator across
// 64 ticks and asserts the emitted frames are always well-formed, always
// change, and do not fall into a short loop.
func TestOrganicBrailleStepper(t *testing.T) {
	grid := defaultBrailleGrid()
	state := uint64(0x2545F4914F6CDD1D)

	frames := make([]string, 0, 64)
	distinct := make(map[string]struct{})
	for tick := 0; tick < 64; tick++ {
		grid = stepBrailleGrid(grid, &state)
		left, right := gridToRunes(grid)
		frame := string([]rune{left, right})
		frames = append(frames, frame)
		distinct[frame] = struct{}{}

		runes := []rune(frame)
		if len(runes) != 2 {
			t.Fatalf("tick %d: frame %q has %d runes, want exactly 2", tick, frame, len(runes))
		}
		for i, r := range runes {
			if r < 0x2800 || r > 0x28FF {
				t.Errorf("tick %d: rune %d = %U, want U+2800..U+28FF", tick, i, r)
			}
		}
		if w := ansi.StringWidth(frame); w != 2 {
			t.Errorf("tick %d: frame %q width = %d, want 2", tick, frame, w)
		}
		dots := bits.OnesCount16(grid)
		if dots < 4 || dots > 9 {
			t.Errorf("tick %d: active dot density = %d, want within 4..9 (grid %#04x)", tick, dots, grid)
		}
		// The rendered dots must agree with the grid's active bits.
		rendered := bits.OnesCount(uint(uint(runes[0]&0xFF) | uint(runes[1]&0xFF)<<8))
		if rendered != dots {
			t.Errorf("tick %d: rendered dot count = %d, want %d (grid %#04x, frame %q)", tick, rendered, dots, grid, frame)
		}
	}
	for tick := 1; tick < len(frames); tick++ {
		if frames[tick] == frames[tick-1] {
			t.Errorf("tick %d: frame %q unchanged from previous tick", tick, frames[tick])
		}
	}
	if len(distinct) <= 16 {
		t.Errorf("only %d distinct patterns across 64 ticks, want > 16 (non-looping)", len(distinct))
	}
}

// visibleColumn returns the visible column offset of needle in the
// ANSI-stripped line s, or -1 when needle is absent.
func visibleColumn(s, needle string) int {
	idx := strings.Index(s, needle)
	if idx < 0 {
		return -1
	}
	return ansi.StringWidth(s[:idx])
}

// brailleStatusRow returns the plain-text ruled status line (the
// "── <segments> ───" row) from m's status zone.
func brailleStatusRow(t *testing.T, m tuiModel) string {
	t.Helper()
	for _, ln := range m.statusLines() {
		p := plain(ln)
		if strings.Contains(p, "⣀") || strings.Contains(p, "AUTO") {
			return plain(renderRuledStatusLine(ln, m.width))
		}
	}
	t.Fatal("no braille status row found")
	return ""
}

// TestFeatherColumnAndIdlePersistence asserts the 2-cell Braille indicator
// sits at visible column 3 on the ruled status line (directly after the
// "── " rule prefix, under the header feather) and remains present as
// "⣀⣀ idle" when idle.
func TestFeatherColumnAndIdlePersistence(t *testing.T) {
	m := layoutModel(120, 40)
	m.state = stateIdle
	m.hadTurn = false
	m.brailleGrid = defaultBrailleGrid()

	row := brailleStatusRow(t, m)
	if col := visibleColumn(row, "⣀⣀"); col != 3 {
		t.Errorf("braille indicator at visible column %d, want 3; row=%q", col, row)
	}
	if !strings.HasPrefix(row, "── ⣀⣀") {
		t.Errorf("ruled status row should start with the rule then the indicator; row=%q", row)
	}
	if !strings.Contains(row, "⣀⣀ idle") {
		t.Errorf("idle status row should contain '⣀⣀ idle'; row=%q", row)
	}
}

// TestStatusBarNoHorizontalShiftAcrossStates asserts the visible column
// offset of AUTO! and of the model name stays identical across idle,
// thinking (streaming with reasoning), streaming, and executing, because
// slot 1 (braille + fixed-width status word) never changes width.
func TestStatusBarNoHorizontalShiftAcrossStates(t *testing.T) {
	const modelName = "test-model"
	f := &fakeFacade{sid: "sess_tui_test", chatID: "chat123"}
	f.consent.AutoApprove = true
	f.consent.AllowDestructive = true
	f.info.EffectiveModel = modelName
	m := newWiringModel(f)
	m = step(m, tea.WindowSizeMsg{Width: 160, Height: 40})
	m.brailleGrid = defaultBrailleGrid()

	apply := func(m tuiModel, name string) tuiModel {
		m.runningTool = nil
		m.lastTool = nil
		m.reasoning = &strings.Builder{}
		m.reasoningDone = false
		switch name {
		case "idle":
			m.state = stateIdle
		case "thinking":
			m.state = stateStreaming
			m.reasoning.WriteString("thinking")
		case "streaming":
			m.state = stateStreaming
		case "executing":
			m.state = stateStreaming
			m.runningTool = &runningToolState{name: "run_shell", command: "ls -la"}
		}
		return m
	}

	cols := make(map[string][2]int)
	for _, name := range []string{"idle", "thinking", "streaming", "executing"} {
		variant := apply(m, name)
		row := brailleStatusRow(t, variant)
		autoCol := visibleColumn(row, "AUTO!")
		modelCol := visibleColumn(row, modelName)
		if autoCol < 0 {
			t.Fatalf("%s: AUTO! not found in status row %q", name, row)
		}
		if modelCol < 0 {
			t.Fatalf("%s: model %q not found in status row %q", name, modelName, row)
		}
		cols[name] = [2]int{autoCol, modelCol}
	}
	base := cols["idle"]
	for name, c := range cols {
		if c[0] != base[0] {
			t.Errorf("%s: AUTO! at column %d, want %d (same as idle)", name, c[0], base[0])
		}
		if c[1] != base[1] {
			t.Errorf("%s: model at column %d, want %d (same as idle)", name, c[1], base[1])
		}
	}
}

// TestConstantViewportHeightAcrossStates asserts viewport.Height (and the
// height derived from sizesWithStatusHeight) does not change across
// idle -> thinking -> executing -> lastTool -> idle.
func TestConstantViewportHeightAcrossStates(t *testing.T) {
	f := &fakeFacade{sid: "sess_tui_test", chatID: "chat123"}
	m := newWiringModel(f)
	m = step(m, tea.WindowSizeMsg{Width: 120, Height: 40})
	m.hadTurn = true // status line active in every state
	m.state = stateIdle
	m = m.reflow()

	wantVpH := m.vp.Height
	_, wantSizesH, _ := m.sizesWithStatusHeight(len(m.statusLines()))
	if wantVpH != wantSizesH {
		t.Fatalf("setup: vp.Height = %d, sizesWithStatusHeight = %d", wantVpH, wantSizesH)
	}

	check := func(name string, m tuiModel) tuiModel {
		m = m.reflow()
		if m.vp.Height != wantVpH {
			t.Errorf("%s: vp.Height = %d, want constant %d", name, m.vp.Height, wantVpH)
		}
		if _, vpH, _ := m.sizesWithStatusHeight(len(m.statusLines())); vpH != wantSizesH {
			t.Errorf("%s: sizesWithStatusHeight vpH = %d, want constant %d", name, vpH, wantSizesH)
		}
		return m
	}

	// idle (baseline already asserted via wantVpH)
	m = check("idle", m)

	// thinking: streaming with live reasoning content
	m.state = stateStreaming
	if m.reasoning == nil {
		m.reasoning = &strings.Builder{}
	}
	m.reasoning.WriteString("extended thinking")
	m.reasoningDone = false
	m = check("thinking", m)

	// executing: a tool is running
	m.runningTool = &runningToolState{name: "run_shell", command: "sleep 10"}
	m = check("executing", m)

	// lastTool: the tool finished, its row stays settled above the bar
	m.runningTool = nil
	m.lastTool = &runningToolState{name: "run_shell", command: "sleep 10"}
	m = check("lastTool", m)

	// back to idle
	m.state = stateIdle
	m.lastTool = nil
	m.reasoning.Reset()
	m = check("idle-again", m)
}
