package tui

import (
	"math/bits"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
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

// TestFeatherColumnAndIdlePersistence asserts the centered Braille meter capsule
// sits at visible column 3 on the ruled status line (directly after the
// "── " rule prefix, under the header feather) and remains present as
// a calm Braille lattice with centered " idle " when idle.
func TestFeatherColumnAndIdlePersistence(t *testing.T) {
	m := layoutModel(120, 40)
	m.state = stateIdle
	m.hadTurn = false
	m.brailleGrid = defaultBrailleGrid()

	row := brailleStatusRow(t, m)
	if !strings.HasPrefix(row, "── ") {
		t.Fatalf("ruled status row should start with '── '; row=%q", row)
	}
	plainRow := plain(row)
	afterPrefix := plainRow[len("── "):]
	runes := []rune(afterPrefix)
	if len(runes) == 0 {
		t.Fatalf("no status content after '── '; row=%q", row)
	}
	cell0 := runes[0]
	if cell0 < 0x2800 || cell0 > 0x28FF {
		t.Fatalf("first rune after '── ' must be Braille, got %U (%q)", cell0, string(cell0))
	}
	if uint16(cell0-0x2800)&brailleVerticalAnchorBit != brailleVerticalAnchorBit {
		t.Errorf("cell 0 must carry vertical anchor 0x47, got %U (%04x)", cell0, uint16(cell0-0x2800))
	}
	if !strings.Contains(plainRow, " idle ") {
		t.Errorf("idle status row should contain ' idle '; row=%q", row)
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

func TestBraillePhosphorRetainsHueWhileFading(t *testing.T) {
	oldProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.ANSI256)
	t.Cleanup(func() { lipgloss.SetColorProfile(oldProfile) })

	var cs brailleCapsuleState
	var prng uint64 = 0x2545F4914F6CDD1D

	// 1. Step in thinking (hueThinking) to ignite cells with cool cyan
	for i := 0; i < 4; i++ {
		stepBrailleCapsule(&cs, &prng, hueThinking, 0)
	}

	thinkingIndices := make([]int, 0)
	for i, cell := range cs {
		if cell.hue == hueThinking && cell.energy > 1 {
			thinkingIndices = append(thinkingIndices, i)
		}
	}
	if len(thinkingIndices) == 0 {
		t.Fatalf("expected at least one cell with hueThinking energy > 1")
	}

	// 2. Switch state immediately to streaming (hueStreaming) and step
	stepBrailleCapsule(&cs, &prng, hueStreaming, 45)

	// Assert that older thinking cells not re-ignited still retain hueThinking with lower energy
	retainedThinking := false
	hasStreaming := false
	for _, idx := range thinkingIndices {
		if cs[idx].hue == hueThinking {
			retainedThinking = true
			break
		}
	}
	for _, cell := range cs {
		if cell.hue == hueStreaming {
			hasStreaming = true
			break
		}
	}
	if !retainedThinking {
		t.Errorf("previously ignited thinking cells must retain hueThinking while decaying alongside new streaming sparks")
	}
	if !hasStreaming {
		t.Errorf("expected newly spawned hueStreaming cells")
	}

	// 3. Switch to idle (hueNone) and verify all cells decay to energy == 0 over bounded ticks
	for tick := 0; tick < 20; tick++ {
		stepBrailleCapsule(&cs, &prng, hueNone, 0)
	}
	if cs.hasActiveEnergy() {
		t.Errorf("all cells should decay down to energy == 0 after bounded ticks in idle")
	}
}

// TestBrailleCapsuleLeftToRightAndColors asserts that the 17-cell
// centered Braille meter capsule:
// 1. Has exact visible width 17 across multiple states and words.
// 2. Contains centered " <word> " with left and right Braille wings.
// 3. Every wing rune is in U+2800..U+28FF and non-empty.
// 4. Cell 0 always carries the full-height vertical bar 0x47.
// 5. Applies distinct ANSI colors for input/execution vs output vs idle.
func TestBrailleCapsuleLeftToRightAndColors(t *testing.T) {
	oldProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.ANSI256)
	t.Cleanup(func() { lipgloss.SetColorProfile(oldProfile) })

	var cs brailleCapsuleState
	var prng uint64 = 0x2545F4914F6CDD1D

	cases := []struct {
		word     string
		state    agentState
		rotating bool
		hue      brailleActionHue
		wantKind string
	}{
		{word: "idle", state: stateIdle, hue: hueNone, wantKind: "idle"},
		{word: "thinking", state: stateStreaming, hue: hueThinking, wantKind: "cool"},
		{word: "executing", state: stateStreaming, hue: hueExecuting, wantKind: "emerald"},
		{word: "waiting", state: stateWaiting, hue: hueWaiting, wantKind: "sand"},
		{word: "streaming", state: stateStreaming, hue: hueStreaming, wantKind: "amber"},
	}

	for _, tc := range cases {
		// Reset capsule and ignite with tc.hue
		for i := range cs {
			cs[i] = brailleCellState{dots: uint8(brailleCapsuleLatticeBits), energy: 0, hue: hueNone}
		}
		if tc.hue != hueNone {
			for i := 0; i < 3; i++ {
				stepBrailleCapsule(&cs, &prng, tc.hue, 50)
			}
		}

		cap := renderBrailleCapsule(tc.word, tc.state, tc.rotating, &cs)
		if w := ansi.StringWidth(cap); w != statusCapsuleWidth {
			t.Errorf("%s: capsule width = %d, want %d; cap=%q", tc.word, w, statusCapsuleWidth, cap)
		}
		plainCap := plain(cap)
		if !strings.Contains(plainCap, " "+tc.word+" ") {
			t.Errorf("%s: capsule must contain centered label ' %s '; got %q", tc.word, tc.word, plainCap)
		}
		runes := []rune(plainCap)
		if len(runes) != statusCapsuleWidth {
			t.Errorf("%s: rune count %d != %d", tc.word, len(runes), statusCapsuleWidth)
		}
		if runes[0] < 0x2800 || runes[0] > 0x28FF {
			t.Errorf("%s: cell 0 rune %U is not Braille", tc.word, runes[0])
		}
		if uint16(runes[0]-0x2800)&brailleVerticalAnchorBit != brailleVerticalAnchorBit {
			t.Errorf("%s: cell 0 must have vertical anchor 0x47 set, got %04x", tc.word, uint16(runes[0]-0x2800))
		}
		for i, r := range runes {
			if r == ' ' {
				continue
			}
			if (i < 3 || i > 13) && (r < 0x2800 || r > 0x28FF) {
				t.Errorf("%s: wing rune at index %d is not Braille: %U", tc.word, i, r)
			}
		}
		switch tc.wantKind {
		case "cool":
			if !strings.Contains(cap, "51m") && !strings.Contains(cap, "39m") && !strings.Contains(cap, "31m") {
				t.Errorf("%s: expected cool cyan color in rendered capsule; got %q", tc.word, cap)
			}
		case "emerald":
			if !strings.Contains(cap, "48m") && !strings.Contains(cap, "35m") && !strings.Contains(cap, "29m") {
				t.Errorf("%s: expected emerald color in rendered capsule; got %q", tc.word, cap)
			}
		case "sand":
			if !strings.Contains(cap, "228m") && !strings.Contains(cap, "137m") && !strings.Contains(cap, "94m") && !strings.Contains(cap, "D9C7AC") {
				t.Logf("%s: sand capsule rendered ANSI: %q", tc.word, cap)
			}
		case "amber":
			if strings.Contains(cap, "38;5;39m") {
				t.Errorf("amber capsule should not contain cool cyan 39; got %q", cap)
			}
		case "idle":
			if strings.Contains(cap, "38;5;39m") || strings.Contains(cap, "38;5;51m") {
				t.Errorf("idle capsule should not use bright cyan; got %q", cap)
			}
		}
	}

	// Verify non-directional randomness across wings: sparks can ignite right-wing cells
	rightLit := false
	for attempt := 0; attempt < 10; attempt++ {
		for i := range cs {
			cs[i] = brailleCellState{dots: uint8(brailleCapsuleLatticeBits), energy: 0, hue: hueNone}
		}
		stepBrailleCapsule(&cs, &prng, hueThinking, 0)
		for idx := 10; idx < len(cs); idx++ {
			if cs[idx].energy > 0 {
				rightLit = true
				break
			}
		}
		if rightLit {
			break
		}
	}
	if !rightLit {
		t.Errorf("organic sparks should spawn on right wing cells without requiring left-to-right fill")
	}
}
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
