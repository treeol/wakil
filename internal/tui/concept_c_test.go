package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/core/event"
)

// TestHeaderBarEmojiMarginAndFallback verifies the single-row header bar:
// the emoji feather leaves a 1-column safety margin, and the braille nib
// fallback fills the full width without wrapping.
func TestHeaderBarEmojiMarginAndFallback(t *testing.T) {
	forceColors(t)

	m, f := modelWithOutputMode(config.OutputModeSimple)
	m = step(m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m.hadTurn = true
	m.startupPills = startupHeaderPills{agentsMD: true, memProposals: 3, grantsCount: 2}
	f.consent.AutoApprove = true
	f.consent.AllowDestructive = true

	m.emojiFeather = true
	h := m.renderHeaderBar()
	plainHeader := ansi.Strip(h)
	for _, want := range []string{"🪶", "wakīl", "AGENTS.md", "3 mem", "2 grants", "AUTO!"} {
		if !strings.Contains(plainHeader, want) {
			t.Errorf("emoji header = %q, want contains %q", plainHeader, want)
		}
	}
	if strings.Contains(h, "\n") {
		t.Errorf("emoji header wrapped onto multiple lines: %q", plainHeader)
	}
	if w := lipgloss.Width(h); w > 79 {
		t.Errorf("emoji header width = %d, want <= 79 (1-col safety margin): %q", w, plainHeader)
	}

	m.emojiFeather = false
	h = m.renderHeaderBar()
	plainHeader = ansi.Strip(h)
	for _, want := range []string{"⡠⣴", "wakīl"} {
		if !strings.Contains(plainHeader, want) {
			t.Errorf("fallback header = %q, want contains %q", plainHeader, want)
		}
	}
	if strings.Contains(h, "\n") {
		t.Errorf("fallback header wrapped onto multiple lines: %q", plainHeader)
	}
	if w := lipgloss.Width(h); w > 80 {
		t.Errorf("fallback header width = %d, want <= 80: %q", w, plainHeader)
	}
}

// TestParseStartupNotePreservesWarnings verifies that only fully routine
// startup notes are classified as header-pill material; any warning line
// keeps the note visible.
func TestParseStartupNotePreservesWarnings(t *testing.T) {
	routine := "AGENTS.md loaded into the system prompt\n" +
		"memory: 5 proposals pending\n" +
		"grants: 2 active\n" +
		"destructive auto-approve: ON"
	pills, allRoutine := parseStartupNote(routine)
	if !allRoutine {
		t.Errorf("routine note: allRoutine = false, want true")
	}
	if !pills.agentsMD {
		t.Errorf("routine note: agentsMD = false, want true")
	}
	if pills.memProposals != 5 {
		t.Errorf("routine note: memProposals = %d, want 5", pills.memProposals)
	}
	if pills.grantsCount != 2 {
		t.Errorf("routine note: grantsCount = %d, want 2", pills.grantsCount)
	}

	mixed := routine + "\nWARNING: custom hook failed"
	if _, allRoutine := parseStartupNote(mixed); allRoutine {
		t.Errorf("mixed note with WARNING: allRoutine = true, want false")
	}

	// Lines containing startup vocabulary alongside warning/error/failure
	// words must never be hidden as routine.
	for _, bad := range []string{
		"WARNING: memory: proposal database unavailable",
		"WARNING: grants: unable to determine active grants",
		"destructive auto-approve: configuration error",
		"AGENTS.md loaded, but truncated",
		"memory: failed to load proposals",
	} {
		if _, ok := parseStartupNote(bad); ok {
			t.Errorf("parseStartupNote(%q): allRoutine = true, want false", bad)
		}
	}
}

// TestHeaderBarMouseCoordinateInvariance verifies row 0 stays the header bar:
// screen row 0 never maps to content, and the View height is unchanged.
func TestHeaderBarMouseCoordinateInvariance(t *testing.T) {
	m, _ := modelWithOutputMode(config.OutputModeSimple)
	m = step(m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m.emojiFeather = true
	m.addItem(iUser, "first prompt")
	m.addItem(iAsst, "reply")
	m.refreshViewport()

	if _, _, in := m.mouseToContent(1, 0); in {
		t.Errorf("mouseToContent(1, 0): in = true, want false (row 0 is the header bar)")
	}
	view := m.View()
	if got := len(strings.Split(view, "\n")); got != 24 {
		t.Errorf("View() lines = %d, want 24; view:\n%s", got, plain(view))
	}
}

// TestSimpleNotebookBorderlessAndTreeConnectors verifies the Concept C
// borderless framing in simple mode: a left-barred user prompt, tree-connected
// approval and ledger activity lines, then assistant prose — with no turn
// box borders.
func TestSimpleNotebookBorderlessAndTreeConnectors(t *testing.T) {
	m, _ := modelWithOutputMode(config.OutputModeSimple)
	m = step(m, tea.WindowSizeMsg{Width: 80, Height: 24})

	m.addItem(iUser, "hello notebook")
	idx := m.addApprovalItem("apr_1", fmtConfirmBlock("run_shell ls", "ls -la", false, false))
	if !m.collapseApprovalItem("apr_1", idx, "run_shell ls", "approved") {
		t.Fatalf("collapseApprovalItem(apr_1, %d) = false, want true", idx)
	}
	m.addItemWithLedger(iDiag, "· 1 tool call", &turnLedger{
		entries: []completedToolLine{
			{name: "read_file", class: "explore", target: "a.go", ok: true, durationMs: 5},
		},
	})
	m.addItem(iAsst, "done.")
	m.refreshViewport()

	view := plain(m.View())
	for _, want := range []string{
		"▍ hello notebook",
		"├─",
		"└─",
		"⚡ run_shell ls [approved]",
		"explored 1 file",
		"done.",
	} {
		if !strings.Contains(view, want) {
			t.Errorf("simple notebook view missing %q; view:\n%s", want, view)
		}
	}
	for _, bad := range []string{"╭", "╰"} {
		if strings.Contains(view, bad) {
			t.Errorf("simple notebook view contains turn box border %q; view:\n%s", bad, view)
		}
	}
}

// TestCollapseApprovalItemIdentitySafety verifies collapseApprovalItem only
// mutates the item carrying the matching approvalID: a wrong ID is a no-op,
// a wrong hint index still finds the item by reverse scan, and a second
// collapse does not overwrite the recorded receipt.
func TestCollapseApprovalItemIdentitySafety(t *testing.T) {
	m, _ := modelWithOutputMode(config.OutputModeSimple)
	m = step(m, tea.WindowSizeMsg{Width: 80, Height: 24})

	idx1 := m.addApprovalItem("apr_1", fmtConfirmBlock("run_shell ls", "ls -la", false, false))
	m.addItem(iSys, "keep me")
	idx2 := len(*m.items) - 1

	assertKeepMeUnchanged := func() {
		t.Helper()
		got := (*m.items)[idx2]
		if got.text != "keep me" || got.approvalID != "" || got.approvalReceipt != "" || got.approvalStatus != "" {
			t.Errorf("unrelated item %d mutated: %+v, want untouched iSys %q", idx2, got, "keep me")
		}
	}

	if m.collapseApprovalItem("apr_WRONG", idx2, "bad", "approved") {
		t.Errorf("collapseApprovalItem(apr_WRONG, %d) = true, want false", idx2)
	}
	assertKeepMeUnchanged()

	if !m.collapseApprovalItem("apr_1", idx2, "good", "approved") {
		t.Fatalf("collapseApprovalItem(apr_1, wrong hint %d) = false, want true (reverse scan)", idx2)
	}
	if got := (*m.items)[idx1]; got.approvalReceipt != "good" || got.approvalStatus != "approved" {
		t.Errorf("collapsed item %d = receipt %q status %q, want %q/%q",
			idx1, got.approvalReceipt, got.approvalStatus, "good", "approved")
	}
	assertKeepMeUnchanged()

	if !m.collapseApprovalItem("apr_1", idx1, "overwritten", "declined") {
		t.Fatalf("second collapseApprovalItem(apr_1, %d) = false, want true (idempotent)", idx1)
	}
	if got := (*m.items)[idx1]; got.approvalReceipt != "good" || got.approvalStatus != "approved" {
		t.Errorf("second collapse overwrote item %d: receipt %q status %q, want %q/%q",
			idx1, got.approvalReceipt, got.approvalStatus, "good", "approved")
	}
	assertKeepMeUnchanged()
}

// TestApprovalKeyCollapseInSimpleMode verifies that answering an approval
// with y collapses the pending confirm block in place: no extra item is
// appended, and the receipt renders as a single activity line.
func TestApprovalKeyCollapseInSimpleMode(t *testing.T) {
	m, f := modelWithOutputMode(config.OutputModeSimple)
	m = step(m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m = step(m, evt(event.KindApprovalRequested, event.ApprovalRequested{
		ApprovalID: "apr_k",
		ToolName:   "run_shell",
		Headline:   "run_shell echo hi",
		Detail:     "echo hi",
	}, f.sid))

	nBefore := len(*m.items)
	if nBefore == 0 {
		t.Fatalf("approval request appended no item; nBefore = %d", nBefore)
	}

	m = step(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})

	if got := len(*m.items); got != nBefore {
		t.Errorf("after approving with y: items = %d, want %d (collapsed in place, no second item)", got, nBefore)
	}
	if got := (*m.items)[nBefore-1].approvalStatus; got != "approved" {
		t.Errorf("approval item status = %q, want %q", got, "approved")
	}
	if view := plain(m.View()); !strings.Contains(view, "⚡ run_shell echo hi [approved]") {
		t.Errorf("view after approving missing %q; view:\n%s", "⚡ run_shell echo hi [approved]", view)
	}

	// Outcome must survive Alt+V toggle to debug mode.
	m = step(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'v'}, Alt: true})
	if view := plain(m.View()); !strings.Contains(view, "[approved]") {
		t.Errorf("debug view after Alt+V lost approval outcome; view:\n%s", view)
	}
}

func TestExternalApprovalResolvedOutcomeAndReceiptWidth(t *testing.T) {
	if got := formatApprovalResolvedStatus("declined", "blocked by policy"); got != "declined: blocked by policy" {
		t.Errorf("formatApprovalResolvedStatus(declined) = %q, want %q", got, "declined: blocked by policy")
	}
	if got := formatApprovalResolvedStatus("allowed_reads", ""); got != "reads allowed" {
		t.Errorf("formatApprovalResolvedStatus(allowed_reads) = %q, want %q", got, "reads allowed")
	}
	if got := formatApprovalResolvedStatus("granted", ""); got != "granted" {
		t.Errorf("formatApprovalResolvedStatus(granted) = %q, want %q", got, "granted")
	}

	long := renderApprovalReceiptText("run_shell\n"+strings.Repeat("very-long-command-", 6), "approved", 40)
	if strings.Contains(long, "\n") {
		t.Errorf("long receipt wrapped onto multiple lines: %q", ansi.Strip(long))
	}
	if !strings.Contains(ansi.Strip(long), "[approved]") {
		t.Errorf("long receipt dropped badge: %q", ansi.Strip(long))
	}
	if w := lipgloss.Width(long); w > 40 {
		t.Errorf("long receipt width = %d, want <= 40", w)
	}
}

// TestCompactRolesStatusFoldingAndToggle verifies compact role folding in
// the status segments and that Alt+V toggles the output mode while a
// routineStartup item stays stored but only visible in debug mode.
func TestCompactRolesStatusFoldingAndToggle(t *testing.T) {
	compactInput := statusLineInput{
		state:        stateIdle,
		hadTurn:      true,
		model:        "main",
		submodel:     "sub-m",
		readermodel:  "read-m",
		writermodel:  "write-m",
		compactRoles: true,
	}
	joined := strings.Join(statusSegTexts(compactInput), " | ")
	if !strings.Contains(joined, "(+3 roles)") {
		t.Errorf("compact roles segments = %q, want contains %q", joined, "(+3 roles)")
	}
	for _, bad := range []string{"sub:", "reader:", "writer:"} {
		if strings.Contains(joined, bad) {
			t.Errorf("compact roles segments = %q, must not contain %q", joined, bad)
		}
	}

	fullInput := compactInput
	fullInput.compactRoles = false
	joined = strings.Join(statusSegTexts(fullInput), " | ")
	for _, want := range []string{"sub:sub-m", "reader:read-m", "writer:write-m"} {
		if !strings.Contains(joined, want) {
			t.Errorf("expanded roles segments = %q, want contains %q", joined, want)
		}
	}

	singleInput := statusLineInput{
		state:        stateIdle,
		hadTurn:      true,
		model:        "main",
		submodel:     "sub-m",
		compactRoles: true,
	}
	joined = strings.Join(statusSegTexts(singleInput), " | ")
	if !strings.Contains(joined, "(+1 role)") {
		t.Errorf("single-role segments = %q, want contains %q", joined, "(+1 role)")
	}

	m, _ := modelWithOutputMode(config.OutputModeSimple)
	m = step(m, tea.WindowSizeMsg{Width: 80, Height: 24})
	const routineText = "AGENTS.md loaded into the system prompt"
	m.addItem(iUser, "toggle prompt")
	m.addStartupItem(routineText, true)

	altV := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'v'}, Alt: true}

	if view := plain(m.View()); strings.Contains(view, routineText) {
		t.Errorf("simple mode view should hide routineStartup item; view:\n%s", view)
	}

	m = step(m, altV)
	if m.outputMode != config.OutputModeDebug {
		t.Errorf("after Alt+V: outputMode = %q, want %q", m.outputMode, config.OutputModeDebug)
	}
	if view := plain(m.View()); !strings.Contains(view, routineText) {
		t.Errorf("debug mode view should show routineStartup item %q; view:\n%s", routineText, view)
	}

	m = step(m, altV)
	if m.outputMode != config.OutputModeSimple {
		t.Errorf("after second Alt+V: outputMode = %q, want %q", m.outputMode, config.OutputModeSimple)
	}
	if view := plain(m.View()); strings.Contains(view, routineText) {
		t.Errorf("simple mode view should hide routineStartup item again; view:\n%s", view)
	}

	preserved := false
	for _, item := range *m.items {
		if item.routineStartup && item.text == routineText {
			preserved = true
			break
		}
	}
	if !preserved {
		t.Errorf("routineStartup item %q not preserved in stored items after toggles", routineText)
	}
}
