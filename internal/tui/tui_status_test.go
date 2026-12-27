package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/treeol/wakil/internal/core/event"
)

// plain strips ANSI codes so we can check segment content as plain text.

// statusSegTexts returns the plain-text identity segments (no ctx gauge —
// that needs an app), so tests can assert ordering without styling noise.
func statusSegTexts(in statusLineInput) []string {
	segs := statusSegments(in)
	out := make([]string, len(segs))
	for i, s := range segs {
		out[i] = plain(s)
	}
	return out
}

func TestStatusSegmentsIdleInitial(t *testing.T) {
	// Fresh idle (no turn yet): 17-cell centered Braille meter capsule in slot 1.
	segs := statusSegTexts(statusLineInput{state: stateIdle, hadTurn: false})
	if len(segs) != 1 || !strings.Contains(segs[0], " idle ") {
		t.Errorf("fresh idle should contain ' idle '; got: %v", segs)
	}
	if w := lipgloss.Width(segs[0]); w != statusCapsuleWidth {
		t.Errorf("slot 1 width = %d, want fixed %d visible columns", w, statusCapsuleWidth)
	}
}

func TestStatusSegmentsIdleAfterTurn(t *testing.T) {
	// "awaiting input" truncated to 11 chars ("awaiting in") centered in slot 1.
	segs := statusSegTexts(statusLineInput{state: stateIdle, hadTurn: true})
	if len(segs) != 1 || !strings.Contains(segs[0], " awaiting in ") {
		t.Errorf("braille capsule should contain ' awaiting in '; got: %v", segs)
	}
	if w := lipgloss.Width(segs[0]); w != statusCapsuleWidth {
		t.Errorf("slot 1 width = %d, want fixed %d visible columns", w, statusCapsuleWidth)
	}
}

func TestStatusSegmentsStreaming(t *testing.T) {
	segs := statusSegTexts(statusLineInput{state: stateStreaming, tps: 45})
	// Slot 1: 17-cell capsule with centered " streaming ".
	if !strings.Contains(segs[0], " streaming ") {
		t.Errorf("head = %q, want ' streaming ' centered in capsule", segs[0])
	}
	if w := lipgloss.Width(segs[0]); w != statusCapsuleWidth {
		t.Errorf("slot 1 width = %d, want %d", w, statusCapsuleWidth)
	}
	if len(segs) != 2 || segs[1] != "45 t/s" {
		t.Errorf("t/s must be its own segment; got: %v", segs)
	}
}

func TestStatusSegmentsReasoning(t *testing.T) {
	segs := statusSegTexts(statusLineInput{state: stateStreaming, reasoning: true})
	if !strings.Contains(segs[0], " reasoning ") {
		t.Errorf("reasoning head = %q, want ' reasoning ' centered in capsule", segs[0])
	}
	if w := lipgloss.Width(segs[0]); w != statusCapsuleWidth {
		t.Errorf("slot 1 width = %d, want %d", w, statusCapsuleWidth)
	}
}

func TestStatusSegmentsExecuting(t *testing.T) {
	// A tool is running → the state label should say "executing", not "streaming".
	// (The tool DETAIL now has its own dedicated row above the status line via
	// toolActivityRow, not a status-line segment.)
	segs := statusSegTexts(statusLineInput{state: stateStreaming, runningTool: "tool: run_shell ls -la"})
	if !strings.Contains(segs[0], " executing ") {
		t.Errorf("executing head = %q, want ' executing ' centered in capsule", segs[0])
	}
	if w := lipgloss.Width(segs[0]); w != statusCapsuleWidth {
		t.Errorf("slot 1 width = %d, want %d", w, statusCapsuleWidth)
	}
	// reasoning takes precedence over executing (thinking before any tool).
	segs = statusSegTexts(statusLineInput{state: stateStreaming, reasoning: true, runningTool: "tool: read_file x"})
	if !strings.Contains(segs[0], " reasoning ") {
		t.Errorf("reasoning should beat executing; got %q", segs[0])
	}
}

func TestStatusSegmentsLastTool(t *testing.T) {
	// The last tool's text is no longer a status-line segment — it lives on
	// its own row above the status line (toolActivityRow). So statusSegments
	// must NOT contain the tool text.
	segs := statusSegTexts(statusLineInput{state: stateStreaming, lastToolText: "run_shell ls -la"})
	for _, s := range segs {
		if strings.Contains(s, "run_shell") {
			t.Errorf("last tool text should NOT appear in status segments; got %v", segs)
		}
	}
	// At idle with lastToolText, the segment still does not appear.
	segs = statusSegTexts(statusLineInput{state: stateIdle, hadTurn: true, lastToolText: "read_file config.go"})
	for _, s := range segs {
		if strings.Contains(s, "read_file") {
			t.Errorf("last tool text should NOT appear in status segments at idle; got %v", segs)
		}
	}
}

func TestStatusSegmentsConfirm(t *testing.T) {
	segs := statusSegTexts(statusLineInput{state: stateConfirm})
	if !strings.Contains(segs[0], " confirming ") {
		t.Errorf("confirm head = %q, want ' confirming ' centered in capsule", segs[0])
	}
	if w := lipgloss.Width(segs[0]); w != statusCapsuleWidth {
		t.Errorf("slot 1 width = %d, want %d", w, statusCapsuleWidth)
	}
}

func TestStatusSegmentsWaitingMultiByteTruncation(t *testing.T) {
	// 32 multi-byte runes: ensure rune-safe truncation does not panic or split UTF-8 bytes.
	longMultiByte := "こんにちは世界日本東京京都大阪北海道沖縄東北関東中部近畿中国四国九州"
	segs := statusSegTexts(statusLineInput{
		state: stateWaiting,
		asyncProgress: []event.AsyncProgressItem{
			{
				Kind:     "mashura",
				Label:    longMultiByte,
				Activity: "running",
				Elapsed:  "3s",
			},
		},
	})
	if len(segs) < 2 {
		t.Fatalf("expected state detail segment for waiting state; got: %v", segs)
	}
	detail := segs[1]
	if !strings.Contains(detail, "…") {
		t.Errorf("expected truncated label with ellipsis, got: %q", detail)
	}
	if !strings.HasPrefix(detail, "mashura ") {
		t.Errorf("expected detail starting with 'mashura ', got: %q", detail)
	}
}

// --- toolActivityRow (line above the status line) ---

func TestToolActivityRowEmpty(t *testing.T) {
	m := layoutModel(100, 40)
	if got := plain(m.toolActivityRow()); got != "" {
		t.Errorf("toolActivityRow should be empty when no tool has run; got %q", got)
	}
}

func TestToolActivityRowRunningTool(t *testing.T) {
	m := layoutModel(100, 40)
	m.runningTool = &runningToolState{name: "run_shell", command: "ls -la"}
	// Running tool: 3-space indent only — no wave or braille on this row.
	if got := plain(m.toolActivityRow()); got != "   run_shell ls -la" {
		t.Errorf("running tool row = %q, want %q", got, "   run_shell ls -la")
	}
}

func TestToolActivityRowLastTool(t *testing.T) {
	m := layoutModel(100, 40)
	m.lastTool = &runningToolState{name: "read_file", command: "config.go"}
	// Completed tool: 3-space indent, dim text (aligned with the running row).
	if got := plain(m.toolActivityRow()); got != "   read_file config.go" {
		t.Errorf("last tool row = %q, want %q", got, "   read_file config.go")
	}
}

func TestToolActivityRowRunningBeatsLast(t *testing.T) {
	m := layoutModel(100, 40)
	m.runningTool = &runningToolState{name: "search_files", command: "pattern"}
	m.lastTool = &runningToolState{name: "read_file", command: "old.go"}
	row := plain(m.toolActivityRow())
	if !strings.Contains(row, "search_files") {
		t.Errorf("running tool should take precedence over lastTool; got %q", row)
	}
}

// TestToolActivityRowAlignmentConsistency verifies that running and
// completed tool rows share the same 3-space indent, so the tool text never
// shifts horizontally when transitioning between states.
func TestToolActivityRowAlignmentConsistency(t *testing.T) {
	m := layoutModel(100, 40)
	m.runningTool = &runningToolState{name: "run_shell", command: "ls -la"}
	runningRow := plain(m.toolActivityRow())
	m.runningTool = nil
	m.lastTool = &runningToolState{name: "run_shell", command: "ls -la"}
	completedRow := plain(m.toolActivityRow())
	for name, row := range map[string]string{"running": runningRow, "completed": completedRow} {
		if !strings.HasPrefix(row, "   ") {
			t.Errorf("%s row should start with 3 spaces; got %q", name, row)
		}
		if got := lipgloss.Width(row[:3]); got != 3 {
			t.Errorf("%s row 3-column prefix display width != 3; got %d (%q)", name, got, row)
		}
		if idx := strings.Index(row, "run_shell"); idx != 3 {
			t.Errorf("%s row tool text at byte %d, want column 3; got %q", name, idx, row)
		}
		if strings.Contains(row, "→") {
			t.Errorf("tool row should not contain arrow; got %q", row)
		}
	}
}

// TestToolActivityRowNarrowWidth verifies the execution row formatting survives
// ansi.Truncate at narrow widths.
func TestToolActivityRowNarrowWidth(t *testing.T) {
	// m.width must be >= borderW(2)+2 so the inner w >= 2.
	for _, width := range []int{4, 5, 6, 8, 10, 20} {
		m := layoutModel(width, 40)
		m.runningTool = &runningToolState{name: "run_shell", command: "ls -la"}
		lines := m.statusLines()
		if len(lines) < 1 {
			t.Errorf("w=%d: statusLines returned no rows", width)
			continue
		}
		innerW := width - borderW
		// The tool row is the first row.
		row := plain(lines[0])
		// The row must never exceed the available inner width.
		if lipgloss.Width(row) > innerW {
			t.Errorf("w=%d: row width %d exceeds available %d; got %q", width, lipgloss.Width(row), innerW, row)
		}
		// At inner width >= 12, row should start with the 3-space indent
		// followed by the tool name ("   run_shell").
		if innerW >= len("   run_shell") && !strings.HasPrefix(row, "   run_shell") {
			t.Errorf("w=%d: row should start with '   run_shell' prefix; got %q", width, row)
		}
		// No arrow at any width.
		if strings.Contains(row, "→") {
			t.Errorf("w=%d: row should not contain arrow; got %q", width, row)
		}
	}
}

// TestToolActivityRowMultilineCommandStaysSingleRow verifies that multiline command
// strings (embedded \n, \r\n, \t) are sanitized into a single-line summary with zero
// newline characters in statusLines(), keeping total View() height exactly bounded
// to m.height.
func TestToolActivityRowMultilineCommandStaysSingleRow(t *testing.T) {
	for _, cmd := range []string{
		"sh -c 'set -e\necho ok'",
		"python3 -c '\r\nimport sys\r\nprint(sys.version)'",
		"cat <<EOF > test.txt\nline1\nline2\nEOF",
	} {
		f := &fakeFacade{sid: "sess_tui_test", chatID: "chat123"}
		m := newWiringModel(f)
		m = step(m, tea.WindowSizeMsg{Width: 100, Height: 40})
		m.runningTool = &runningToolState{name: "run_shell", command: cmd}
		lines := m.statusLines()
		for i, line := range lines {
			if strings.Contains(line, "\n") || strings.Contains(line, "\r") {
				t.Errorf("statusLines[%d] contains newline for command %q: %q", i, cmd, line)
			}
		}
		row := m.toolActivityRow()
		if strings.Contains(row, "\n") || strings.Contains(row, "\r") {
			t.Errorf("toolActivityRow contains newline for command %q: %q", cmd, row)
		}
		// Total rendered View() must preserve m.height lines exactly.
		v := m.View()
		gotLines := len(strings.Split(v, "\n"))
		if gotLines != m.height {
			t.Errorf("View() height = %d, want %d for command %q", gotLines, m.height, cmd)
		}
	}
}

func TestStatusSegmentsAutoGlued(t *testing.T) {
	// Fixed slots: slot 1 is the 17-cell centered Braille meter capsule, slot 2 is AUTO as its
	// own segment (the status word is not repeated after it).
	segs := statusSegTexts(statusLineInput{state: stateIdle, autoApprove: true, hadTurn: true})
	if len(segs) < 2 || !strings.Contains(segs[0], " awaiting in ") || segs[1] != "AUTO" {
		t.Errorf("slot 1 = 'awaiting in' capsule, slot 2 = 'AUTO'; got: %v", segs)
	}
}

func TestStatusSegmentsAutoDestructive(t *testing.T) {
	segs := statusSegTexts(statusLineInput{state: stateIdle, autoApprove: true, allowDestructive: true, hadTurn: true})
	found := false
	for _, seg := range segs {
		if seg == "AUTO!" {
			found = true
		}
	}
	if !found {
		t.Errorf("AUTO! must appear as its own segment when allowDestructive; got: %v", segs)
	}
	segs = statusSegTexts(statusLineInput{state: stateIdle, allowDestructive: true, hadTurn: true})
	for _, seg := range segs {
		if strings.Contains(seg, "AUTO") {
			t.Errorf("no AUTO segment without autoApprove; got: %v", segs)
		}
	}
}

func TestStatusSegmentsWorkflowLabel(t *testing.T) {
	segs := statusSegTexts(statusLineInput{state: stateStreaming, workflowLabel: "implement 3/6"})
	if len(segs) != 2 || segs[1] != "plan implement 3/6" {
		t.Errorf("workflow label must be 'plan <label>' segment; got: %v", segs)
	}
}

func TestStatusSegmentsVolatileRight(t *testing.T) {
	// Volatile segments (t/s, flash) must sit rightmost so they never shift
	// the stable identity segments under the user's eyes.
	segs := statusSegTexts(statusLineInput{
		state: stateStreaming, model: "moonshotai/kimi-k3", tps: 45, flash: "copied 12",
	})
	mi, ti, fi := -1, -1, -1
	for i, seg := range segs {
		switch {
		case strings.Contains(seg, "kimi"):
			mi = i
		case strings.Contains(seg, "t/s"):
			ti = i
		case strings.Contains(seg, "copied"):
			fi = i
		}
	}
	if mi < 0 || ti < 0 || fi < 0 {
		t.Fatalf("missing segments; got: %v", segs)
	}
	if !(mi < ti && ti < fi) {
		t.Errorf("want model < t/s < flash (volatile right); got: %v", segs)
	}
}

func TestStatusSegmentsBrailleIndicatorAlwaysPresent(t *testing.T) {
	for _, state := range []agentState{stateIdle, stateStreaming, stateConfirm, stateCompacting} {
		segs := statusSegTexts(statusLineInput{state: state})
		runes := []rune(segs[0])
		if len(runes) < 2 {
			t.Fatalf("slot 1 too short in state %d: %v", state, segs)
		}
		if runes[0] < 0x2800 || runes[0] > 0x28FF {
			t.Errorf("braille indicator missing in state %d: slot 1 rune 0 = %U in %q", state, runes[0], segs[0])
		}
		if w := lipgloss.Width(segs[0]); w != statusCapsuleWidth {
			t.Errorf("slot 1 width = %d in state %d, want fixed %d visible columns", w, state, statusCapsuleWidth)
		}
	}
}

// --- Backend segment (P29) ---

func TestStatusSegmentsBackendOmittedWhenDefault(t *testing.T) {
	segs := statusSegTexts(statusLineInput{
		state: stateIdle, hadTurn: true, backendUsed: "local", backendDefault: "local",
	})
	for _, s := range segs {
		if strings.Contains(s, "local") {
			t.Errorf("default backend should be omitted; got %v", segs)
		}
	}
}

func TestStatusSegmentsBackendShownWhenNonDefault(t *testing.T) {
	segs := statusSegTexts(statusLineInput{
		state: stateIdle, hadTurn: true, backendUsed: "openrouter", backendDefault: "local",
	})
	found := false
	for _, s := range segs {
		if s == "openrouter" {
			found = true
		}
	}
	if !found {
		t.Errorf("non-default backend should appear; got %v", segs)
	}
}

func TestStatusSegmentsBackendOverrideMarker(t *testing.T) {
	segs := statusSegTexts(statusLineInput{
		state: stateIdle, hadTurn: true,
		backendUsed: "openrouter", backendRequested: "together", backendDefault: "",
	})
	found := false
	for _, s := range segs {
		if s == "openrouter!" {
			found = true
		}
	}
	if !found {
		t.Errorf("override marker expected; got %v", segs)
	}
}

// --- flowSegments (status line packing) ---

func TestFlowSegmentsOneLineWhenFits(t *testing.T) {
	rows := flowSegmentsN([]string{"• AUTO", "model", "ctx ⣿ 0k"}, 120, 2)
	if len(rows) != 1 {
		t.Fatalf("should fit on one row; got %d: %v", len(rows), rows)
	}
	if plain(rows[0]) != "• AUTO · model · ctx ⣿ 0k" {
		t.Errorf("joined with separators; got %q", plain(rows[0]))
	}
}

func TestFlowSegmentsWrapsToTwo(t *testing.T) {
	// Each segment ~10 wide; w=25 fits two per row → 2 rows for 3 segments.
	rows := flowSegmentsN([]string{"aaaaaaaaaa", "bbbbbbbbbb", "cccccccccc"}, 25, 2)
	if len(rows) != 2 {
		t.Fatalf("want 2 rows; got %d: %v", len(rows), rows)
	}
	if plain(rows[0]) != "aaaaaaaaaa · bbbbbbbbbb" {
		t.Errorf("row 1 packs until full; got %q", plain(rows[0]))
	}
	if plain(rows[1]) != "cccccccccc" {
		t.Errorf("overflow segment moves wholesale to row 2; got %q", plain(rows[1]))
	}
}

func TestFlowSegmentsNeverExceedsTwoRows(t *testing.T) {
	var segs []string
	for i := 0; i < 12; i++ {
		segs = append(segs, strings.Repeat(string(rune('a'+i)), 10))
	}
	rows := flowSegmentsN(segs, 30, 2)
	if len(rows) != 2 {
		t.Fatalf("status zone caps at 2 rows; got %d", len(rows))
	}
	// Dropped segments leave an ellipsis on the last row.
	if !strings.Contains(plain(rows[1]), "…") {
		t.Errorf("dropped segments should leave an ellipsis; got %q", plain(rows[1]))
	}
	for i, r := range rows {
		if w := lipgloss.Width(plain(r)); w > 30 {
			t.Errorf("row %d exceeds width: %d > 30 (%q)", i, w, plain(r))
		}
	}
}

func TestFlowSegmentsOversizedSingleSegment(t *testing.T) {
	rows := flowSegmentsN([]string{strings.Repeat("x", 50)}, 20, 2)
	if len(rows) != 1 {
		t.Fatalf("one row; got %d", len(rows))
	}
	if w := lipgloss.Width(plain(rows[0])); w > 20 {
		t.Errorf("oversized segment must be truncated in place: %d cols", w)
	}
}

func TestFlowSegmentsDropsRightmostSuffixNotMiddle(t *testing.T) {
	// Row 2 fits "small2" but NOT "wide…": the wide segment and everything
	// after it must be dropped — a later smaller segment must never leapfrog
	// a dropped middle one.
	segs := []string{"aaa", "bbb", "small2", "widewidewidewide", "ccc"}
	rows := flowSegmentsN(segs, 16, 2) // row1: "aaa · bbb · small2"=18>16 → row1 "aaa · bbb", row2 "small2" then wide drops
	if len(rows) != 2 {
		t.Fatalf("want 2 rows; got %d: %v", len(rows), rows)
	}
	r2 := plain(rows[1])
	if strings.Contains(r2, "ccc") {
		t.Errorf("later segment must not survive a dropped middle one; row2=%q", r2)
	}
	if strings.Contains(r2, "widewide") {
		t.Errorf("dropped wide segment should not appear; row2=%q", r2)
	}
	if !strings.Contains(r2, "small2") {
		t.Errorf("fitting segment keeps its place; row2=%q", r2)
	}
	if !strings.Contains(r2, "…") {
		t.Errorf("ellipsis marks the drop; row2=%q", r2)
	}
}

func TestFlowSegmentsAnsiStyledSegments(t *testing.T) {
	// Colored segments: packing must be ANSI-aware (lipgloss.Width) and never
	// leak a partial escape sequence into the visible width math.
	red := lipgloss.NewStyle().Foreground(lipgloss.Color("1")).Render("REDRED")
	dim := lipgloss.NewStyle().Foreground(lipgloss.Color("240")).Render("dimdim")
	rows := flowSegmentsN([]string{red, dim, "plain"}, 14, 2)
	for i, r := range rows {
		if w := lipgloss.Width(r); w > 14 {
			t.Errorf("row %d styled width %d > 14", i, w)
		}
	}
}

func TestFlowSegmentsPathologicalWidths(t *testing.T) {
	segs := []string{"• AUTO", "model", "ctx ⣿ 0k", "hist 1 2k"}
	for _, w := range []int{1, 2, 3, 5, 8} {
		rows := flowSegmentsN(segs, w, 2)
		if len(rows) == 0 || len(rows) > 2 {
			t.Errorf("w=%d: rows=%d, want 1..2", w, len(rows))
		}
		for i, r := range rows {
			if got := lipgloss.Width(r); got > w+1 { // +1 slack for the ellipsis cell
				t.Errorf("w=%d row %d = %d cols %q", w, i, got, plain(r))
			}
		}
	}
}

func TestFlowSegmentsSingleSegmentPerRowWhenForced(t *testing.T) {
	// Width fits exactly one segment per row: head on row 1, next on row 2,
	// the rest dropped with ellipsis.
	rows := flowSegmentsN([]string{"aaaa", "bbbb", "cccc"}, 4, 2)
	if len(rows) != 2 {
		t.Fatalf("want 2 rows; got %d: %v", len(rows), rows)
	}
	if plain(rows[0]) != "aaaa" {
		t.Errorf("row1 = %q, want head only", plain(rows[0]))
	}
	// Row 2: "bbbb" doesn't fit with the drop ellipsis, so it truncates to
	// "bbb…" — the ellipsis cell is reserved out of the width budget.
	if !strings.Contains(plain(rows[1]), "bbb") || !strings.Contains(plain(rows[1]), "…") {
		t.Errorf("row2 = truncated second segment + ellipsis; got %q", plain(rows[1]))
	}
	if w := lipgloss.Width(plain(rows[1])); w > 4 {
		t.Errorf("row2 width %d exceeds 4", w)
	}
}

// --- statusLines integration (model → rows) ---

func TestStatusLinesSearchOwnsRow(t *testing.T) {
	m := layoutModel(100, 40)
	m.searchActive = true
	m.searchQuery = "git"
	m.inputHistory = []string{"git commit"}
	m.searchIdx = 0
	lines := m.statusLines()
	if len(lines) != 1 {
		t.Fatalf("search = 1 row; got %d", len(lines))
	}
	if !strings.Contains(plain(lines[0]), "reverse-i-search") {
		t.Errorf("search prompt should own the status row; got %q", plain(lines[0]))
	}
	if m.statusRows() != 1 {
		t.Errorf("statusRows() = %d during search, want 1", m.statusRows())
	}
}

func TestStatusRowsAgreesWithStatusLines(t *testing.T) {
	// The layout path must reserve exactly what the renderer produces across
	// widths and content mixes.
	for _, w := range []int{24, 40, 60, 80, 120, 200} {
		m := layoutModel(w, 40)
		if got, want := m.statusRows(), len(m.statusLines()); got != want {
			t.Errorf("w=%d: statusRows()=%d, len(statusLines())=%d", w, got, want)
		}
	}
}

// TestLeadingAnsiCodes checks the helper used by wrapAnsiLine.
func TestLeadingAnsiCodes(t *testing.T) {
	cases := []struct{ input, want string }{
		{"\x1b[2mtext", "\x1b[2m"},                 // dim
		{"\x1b[2m\x1b[33mtext", "\x1b[2m\x1b[33m"}, // stacked
		{"\x1b[0mtext", ""},                        // reset: nothing to carry
		{"plain text", ""},                         // no ANSI
		{"", ""},
	}
	for _, c := range cases {
		if got := leadingAnsiCodes(c.input); got != c.want {
			t.Errorf("leadingAnsiCodes(%q) = %q, want %q", c.input, got, c.want)
		}
	}
}

// TestWrapAnsiLinePreservesStyle verifies that a dim-wrapped long line keeps
// the dim style on the continuation segment (P23 bug fix).
func TestWrapAnsiLinePreservesStyle(t *testing.T) {
	// Construct a dim line that will wrap at width 20.
	longText := "· run_shell → this is a very long tool result line"
	dimLine := "\x1b[2m" + longText + "\x1b[0m"

	wrapped := wrapAnsiLine(dimLine, 20)
	lines := strings.Split(wrapped, "\n")
	if len(lines) < 2 {
		t.Fatal("expected wrapping to produce ≥2 lines")
	}
	// Each continuation line must start with the dim code.
	for i, l := range lines[1:] {
		if !strings.HasPrefix(l, "\x1b[2m") {
			t.Errorf("continuation line %d lost dim style: %q", i+1, l)
		}
	}
	// First segment must end with a reset so it is self-contained.
	if !strings.HasSuffix(lines[0], "\x1b[0m") {
		t.Errorf("first segment should close the dim code: %q", lines[0])
	}
}

func TestStatusSegmentsContextAndPromptMode(t *testing.T) {
	has := func(segs []string, want string) bool {
		for _, s := range segs {
			if s == want {
				return true
			}
		}
		return false
	}
	segs := statusSegTexts(statusLineInput{state: stateIdle, contextMode: "long-session"})
	if !has(segs, "long") || has(segs, "std") {
		t.Errorf("long-session should render 'long' only; got %v", segs)
	}
	segs = statusSegTexts(statusLineInput{state: stateIdle, contextMode: "standard"})
	if !has(segs, "std") || has(segs, "long") {
		t.Errorf("standard should render 'std' only; got %v", segs)
	}
	segs = statusSegTexts(statusLineInput{state: stateIdle, promptMode: "core"})
	if !has(segs, "core") {
		t.Errorf("core prompt mode should render 'core'; got %v", segs)
	}
	segs = statusSegTexts(statusLineInput{state: stateIdle, promptMode: "full"})
	if has(segs, "core") {
		t.Errorf("full prompt mode should not render 'core'; got %v", segs)
	}
}

func TestExecModeLabel(t *testing.T) {
	if got := execModeLabel("direct[/repo]"); got != "direct" {
		t.Errorf("direct → %q", got)
	}
	if got := execModeLabel("hisn[/repo]"); got != "hisn" {
		t.Errorf("execModeLabel(hisn) = %q", got)
	}
	if got := execModeLabel("docker[img]"); got != "docker" {
		t.Errorf("docker → %q", got)
	}
}
