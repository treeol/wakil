package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/core/event"
	"github.com/treeol/wakil/internal/core/sessionclient"
	"github.com/treeol/wakil/internal/proxy"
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
	for _, want := range []string{"🪶", "wakīl", "AGENTS.md", "3 mem", "2 grants"} {
		if !strings.Contains(plainHeader, want) {
			t.Errorf("emoji header = %q, want contains %q", plainHeader, want)
		}
	}
	if strings.Contains(plainHeader, "AUTO") {
		t.Errorf("emoji header = %q, must not duplicate AUTO pill", plainHeader)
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

// TestShortBuildVersionAndCwdLabel checks compact top-header formatting.
func TestShortBuildVersionAndCwdLabel(t *testing.T) {
	vCases := []struct {
		in, want string
	}{
		{"v0.8.36-0.20261222101850-839c33bbc454+dirty", "v0.8.36-839c33b*"},
		{"v0.8.36-0.20261222101850-839c33bbc454", "v0.8.36-839c33b"},
		{"v0.8.35", "v0.8.35"},
		{"dev", "dev"},
	}
	for _, tc := range vCases {
		if got := shortBuildVersion(tc.in); got != tc.want {
			t.Errorf("shortBuildVersion(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if got := shortCwdLabel("/home/valon/Coding/wakil"); got != "Coding/wakil" {
		t.Errorf("shortCwdLabel = %q, want %q", got, "Coding/wakil")
	}
	if got := shortCwdLabel("/wakil"); got != "wakil" {
		t.Errorf("shortCwdLabel(/wakil) = %q, want %q", got, "wakil")
	}
}

// TestApprovalReceiptBoltDedupAndEgressCondense ensures leading ⚡/⟂ glyphs
// never double up and verbose egress headlines collapse cleanly.
func TestApprovalReceiptBoltDedupAndEgressCondense(t *testing.T) {
	egress := "⚡ auto suspended: external backend egress (privacy gate) — Send main context to endpoint openrouter (https://openrouter.ai/api/v1)?"
	summary := approvalReceiptSummary("egress", egress)
	want := "egress (main) → openrouter (openrouter.ai)"
	if summary != want {
		t.Errorf("approvalReceiptSummary = %q, want %q", summary, want)
	}
	receipt := ansi.Strip(renderApprovalReceiptText("⚡ "+summary, "approved", 80))
	if strings.Contains(receipt, "⚡ ⚡") {
		t.Errorf("renderApprovalReceiptText produced double bolt: %q", receipt)
	}
	if !strings.Contains(receipt, "⚡ "+want+" [approved]") {
		t.Errorf("renderApprovalReceiptText = %q, want %q", receipt, "⚡ "+want+" [approved]")
	}
	block := fmtConfirmBlock("⚡ "+summary, "details", false, false)
	if strings.Contains(block, "⟂ ⚡") {
		t.Errorf("fmtConfirmBlock produced double glyph: %q", block)
	}
}

// TestInterceptAgentsMDNoticeInDelta verifies AGENTS.md startup lines written
// to a.Out never glue onto the first assistant message and instead set the
// header pill + standalone routineStartup item.
func TestInterceptAgentsMDNoticeInDelta(t *testing.T) {
	m, f := modelWithOutputMode(config.OutputModeSimple)
	m = step(m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m.hadTurn = true
	m.state = stateStreaming

	m = step(m, evt(event.KindMessageDelta, event.MessageDelta{
		Text: "· AGENTS.md loaded into the system prompt: AGENTS.md — (cwd)\nHi! How can I help?",
	}, f.sid))
	m.flushStreaming()

	if !m.startupPills.agentsMD {
		t.Errorf("startupPills.agentsMD = false, want true")
	}
	if got := plain(m.View()); strings.Contains(got, "AGENTS.md loaded into the system prompt") {
		t.Errorf("simple mode view leaked AGENTS.md notice inline:\n%s", got)
	}
	foundAsst := false
	for _, it := range *m.items {
		if it.kind == iAsst {
			foundAsst = true
			if strings.Contains(it.text, "AGENTS.md loaded") {
				t.Errorf("assistant message absorbed AGENTS.md line: %q", it.text)
			}
			if !strings.Contains(it.text, "Hi! How can I help?") {
				t.Errorf("assistant message lost greeting: %q", it.text)
			}
		}
	}
	if !foundAsst {
		t.Fatalf("expected committed iAsst item")
	}
}

// TestSimpleNibAlwaysAndInfoDrawer verifies the idle braille nib replaces "•"
// in simple mode and the Ctrl+O drawer renders aligned key-value rows.
func TestSimpleNibAlwaysAndInfoDrawer(t *testing.T) {
	if got := ansi.Strip(renderStatusIndicator(stateIdle, 0, false)); got != "⡠⣴" {
		t.Errorf("idle simple indicator = %q, want %q", got, "⡠⣴")
	}
	if got := ansi.Strip(renderStatusIndicator(stateConfirm, 0, false)); got != "⡠⣴" {
		t.Errorf("confirm simple indicator = %q, want %q", got, "⡠⣴")
	}
	if got := ansi.Strip(renderStatusIndicator(stateStreaming, 1, false)); got != "⠤⣴" {
		t.Errorf("streaming frame 1 indicator = %q, want %q", got, "⠤⣴")
	}

	m, f := modelWithOutputMode(config.OutputModeSimple)
	m = step(m, tea.WindowSizeMsg{Width: 100, Height: 30})
	f.info.EffectiveModel = "claude-sonnet"
	f.info.SubagentModel = "haiku"
	f.info.Cwd = "/tmp/test-project"
	m.infoPanel.active = true
	m.hadTurn = true

	lines := m.statusLines()
	joined := ansi.Strip(strings.Join(lines, "\n"))
	for _, want := range []string{"models", "runtime", "context"} {
		if !strings.Contains(joined, want) {
			t.Errorf("simple info drawer missing %q:\n%s", want, joined)
		}
	}
	if got := m.statusRows(); got != len(lines) {
		t.Errorf("statusRows() = %d, len(statusLines()) = %d", got, len(lines))
	}
	// Each drawer row must be strictly single-line and <= w.
	for i, ln := range lines {
		if strings.Contains(ln, "\n") {
			t.Errorf("drawer row %d contains newline: %q", i, ansi.Strip(ln))
		}
		if lipgloss.Width(ln) > 98 {
			t.Errorf("drawer row %d width %d > 98: %q", i, lipgloss.Width(ln), ansi.Strip(ln))
		}
	}
	// AUTO! must remain visible in the live status row above the drawer.
	f.consent.AutoApprove = true
	f.consent.AllowDestructive = true
	autoJoined := ansi.Strip(strings.Join(m.statusLines(), "\n"))
	if !strings.Contains(autoJoined, "AUTO!") {
		t.Errorf("drawer hid AUTO! live status row:\n%s", autoJoined)
	}
	// Mid-reply quoted AGENTS.md phrase must NOT be stripped from assistant text.
	m.hadTurn = true
	m.state = stateStreaming
	quoted := "The message \"AGENTS.md loaded into the system prompt:\" indicates success."
	m = step(m, evt(event.KindMessageDelta, event.MessageDelta{Text: quoted}, f.sid))
	m.flushStreaming()
	foundQuoted := false
	for _, it := range *m.items {
		if it.kind == iAsst && strings.Contains(it.text, "AGENTS.md loaded into the system prompt:") {
			foundQuoted = true
			break
		}
	}
	if !foundQuoted {
		t.Errorf("mid-reply quoted AGENTS.md phrase was wrongly deleted")
	}
	// Format < 1000 tokens without rounding to 0k.
	if got := formatCompactTokens(420, true); got != "420" {
		t.Errorf("formatCompactTokens(420, true) = %q, want %q", got, "420")
	}
	// Fallback header nib during stateConfirm must match static confirm nib.
	m.emojiFeather = false
	m.state = stateConfirm
	hdr := m.renderHeaderBar()
	if !strings.Contains(ansi.Strip(hdr), "⡠⣴") {
		t.Errorf("confirm fallback header nib = %q, want static ⡠⣴", ansi.Strip(hdr))
	}
}

func TestDotTick_MultiTurnLifecycle(t *testing.T) {
	m, _ := modelWithOutputMode(config.OutputModeSimple)
	m = step(m, tea.WindowSizeMsg{Width: 100, Height: 30})

	// Turn 1: KindTurnStarted arms the tick; consecutive ticks advance phase
	// and re-arm every time (regression: dotArmed stayed true so chain died on tick 1).
	var cmd tea.Cmd
	next, cmd := m.Update(event.Event{Kind: event.KindTurnStarted})
	m = next.(tuiModel)
	if !m.dotArmed || cmd == nil {
		t.Fatalf("turn 1 start: dotArmed=%v cmd=%v, want true and non-nil", m.dotArmed, cmd)
	}
	turn1Gen := m.dotTickGen
	var frames []string
	for i := 1; i <= 4; i++ {
		next, cmd = m.Update(dotTickMsg{gen: m.dotTickGen})
		m = next.(tuiModel)
		if !m.dotArmed || cmd == nil {
			t.Fatalf("turn 1 tick %d: dotArmed=%v cmd=%v, want true and non-nil", i, m.dotArmed, cmd)
		}
		if m.dotPhase != i {
			t.Fatalf("turn 1 tick %d: dotPhase=%d, want %d", i, m.dotPhase, i)
		}
		frames = append(frames, ansi.Strip(renderNibProgress(m.dotPhase)))
	}
	if frames[0] == frames[1] {
		t.Fatalf("turn 1: nib frame did not change across ticks: %q", frames)
	}

	// Turn 1 ends -> idle stops ticks and stale Turn 1 tick is ignored.
	next, _ = m.Update(event.Event{
		Kind:    event.KindTurnCompleted,
		Payload: event.TurnCompleted{Outcome: "ok"},
	})
	m = next.(tuiModel)
	if m.dotArmed || m.dotPhase != 0 {
		t.Fatalf("after turn 1: dotArmed=%v dotPhase=%d, want false and 0", m.dotArmed, m.dotPhase)
	}
	next, cmd = m.Update(dotTickMsg{gen: turn1Gen})
	m = next.(tuiModel)
	if cmd != nil || m.dotArmed || m.dotPhase != 0 {
		t.Fatalf("stale turn 1 tick must be ignored: cmd=%v dotArmed=%v dotPhase=%d", cmd, m.dotArmed, m.dotPhase)
	}
	next, cmd = m.Update(dotTickMsg{gen: m.dotTickGen})
	m = next.(tuiModel)
	if cmd != nil || m.dotArmed {
		t.Fatalf("idle dotTickMsg must not re-arm: cmd=%v dotArmed=%v", cmd, m.dotArmed)
	}

	// Turn 2: re-arms cleanly, pauses at confirm gate without ticking, then
	// resumes animating on ApprovalResolved.
	next, cmd = m.Update(event.Event{Kind: event.KindTurnStarted})
	m = next.(tuiModel)
	if !m.dotArmed || cmd == nil {
		t.Fatalf("turn 2 start: dotArmed=%v cmd=%v, want true and non-nil", m.dotArmed, cmd)
	}
	next, cmd = m.Update(dotTickMsg{gen: m.dotTickGen})
	m = next.(tuiModel)
	if m.dotPhase != 1 || cmd == nil {
		t.Fatalf("turn 2 tick 1: dotPhase=%d cmd=%v, want 1 and non-nil", m.dotPhase, cmd)
	}
	turn2ActiveGen := m.dotTickGen
	next, _ = m.Update(event.Event{
		Kind: event.KindApprovalRequested,
		Payload: event.ApprovalRequested{
			ApprovalID: "ap-2",
			ToolName:   "run_shell",
			Headline:   "run test",
		},
	})
	m = next.(tuiModel)
	// Confirm gate should not re-arm ticking.
	next, cmd = m.Update(dotTickMsg{gen: turn2ActiveGen})
	m = next.(tuiModel)
	if cmd != nil || m.dotArmed {
		t.Fatalf("during confirm gate: dotTick must pause: cmd=%v dotArmed=%v", cmd, m.dotArmed)
	}
	// ApprovalResolved must re-arm ticking.
	next, cmd = m.Update(event.Event{
		Kind: event.KindApprovalResolved,
		Payload: event.ApprovalResolved{
			ApprovalID: "ap-2",
			Outcome:    "allow_once",
		},
	})
	m = next.(tuiModel)
	if !m.dotArmed || cmd == nil {
		t.Fatalf("after approval resolved: dotArmed=%v cmd=%v, want true and non-nil", m.dotArmed, cmd)
	}
	next, cmd = m.Update(dotTickMsg{gen: m.dotTickGen})
	m = next.(tuiModel)
	if m.dotPhase != 2 || cmd == nil {
		t.Fatalf("turn 2 post-approval tick: dotPhase=%d cmd=%v, want 2 and non-nil", m.dotPhase, cmd)
	}
	next, _ = m.Update(event.Event{
		Kind:    event.KindTurnCompleted,
		Payload: event.TurnCompleted{Outcome: "ok"},
	})
	m = next.(tuiModel)

	// Turn 3: delta-only entry without TurnStarted still arms and advances.
	next, cmd = m.Update(event.Event{
		Kind:    event.KindMessageDelta,
		Payload: event.MessageDelta{Text: "hello world"},
	})
	m = next.(tuiModel)
	if !m.dotArmed || cmd == nil {
		t.Fatalf("turn 3 delta start: dotArmed=%v cmd=%v, want true and non-nil", m.dotArmed, cmd)
	}
	for i := 1; i <= 3; i++ {
		next, cmd = m.Update(dotTickMsg{gen: m.dotTickGen})
		m = next.(tuiModel)
		if !m.dotArmed || cmd == nil {
			t.Fatalf("turn 3 tick %d: dotArmed=%v cmd=%v, want true and non-nil", i, m.dotArmed, cmd)
		}
		if m.dotPhase != i {
			t.Fatalf("turn 3 tick %d: dotPhase=%d, want %d", i, m.dotPhase, i)
		}
	}
}

// TestStaleDotTickDoesNotSpawnSecondLoop verifies that an in-flight tick from
// Turn 1 (with an older generation) arriving after Turn 2 has already started
// (and bumped dotTickGen) is ignored and does NOT clear dotArmed or arm a second loop.
func TestStaleDotTickDoesNotSpawnSecondLoop(t *testing.T) {
	m, _ := modelWithOutputMode(config.OutputModeSimple)
	m = step(m, tea.WindowSizeMsg{Width: 100, Height: 30})
	m.hadTurn = true

	// Turn 1 starts: arms dot tick at gen 1 (or current gen).
	next, cmd := m.Update(event.Event{Kind: event.KindTurnStarted})
	m = next.(tuiModel)
	if !m.dotArmed || cmd == nil {
		t.Fatalf("turn 1 start: dotArmed=%v, cmd=%v", m.dotArmed, cmd)
	}
	turn1Gen := m.dotTickGen

	// Turn 1 finishes: clears wiring turn state and bumps dotTickGen.
	next, _ = m.Update(event.Event{
		Kind:    event.KindTurnCompleted,
		Payload: event.TurnCompleted{Outcome: "ok"},
	})
	m = next.(tuiModel)
	if m.dotArmed {
		t.Fatalf("after turn 1 completion: dotArmed=%v, want false", m.dotArmed)
	}

	// Turn 2 starts immediately and arms dot tick at turn2Gen.
	next, cmd = m.Update(event.Event{Kind: event.KindTurnStarted})
	m = next.(tuiModel)
	if !m.dotArmed || cmd == nil {
		t.Fatalf("turn 2 start: dotArmed=%v, cmd=%v", m.dotArmed, cmd)
	}
	turn2Gen := m.dotTickGen
	if turn2Gen <= turn1Gen {
		t.Fatalf("turn 2 gen %d must be greater than turn 1 gen %d", turn2Gen, turn1Gen)
	}

	// In-flight tick from turn 1 arrives during turn 2.
	next, cmd = m.Update(dotTickMsg{gen: turn1Gen})
	m = next.(tuiModel)

	// It must be rejected: no new command returned, dotArmed remains true for turn 2.
	if cmd != nil {
		t.Fatalf("stale turn 1 tick produced a command: %v", cmd)
	}
	if !m.dotArmed {
		t.Fatal("stale turn 1 tick cleared dotArmed of active turn 2")
	}
	if m.dotTickGen != turn2Gen {
		t.Fatalf("dotTickGen corrupted: got %d, want %d", m.dotTickGen, turn2Gen)
	}
}

// TestInfoDrawerPricingAndToolsSplit verifies that the expanded Ctrl+O / F2
// drawer in simple mode separates tools and pricing into distinct rows,
// places pricing directly after tools, strips billing from tools, and orders
// pricing telemetry as: billed < est < unpriced < endpoints < grounded.
func TestInfoDrawerPricingAndToolsSplit(t *testing.T) {
	m, f := modelWithOutputMode(config.OutputModeSimple)
	m = step(m, tea.WindowSizeMsg{Width: 160, Height: 30})
	m.infoPanel.active = true
	m.hadTurn = true

	// Populate tools / MCP.
	f.info.MCPServers = []sessionclient.MCPServerInfo{
		{Name: "context7", Status: "up", ToolN: 2},
		{Name: "invoicely", Status: "failed", ToolN: 11},
	}
	f.info.SearXngURL = "http://searxng.local"
	f.info.SearxngTools = []string{"search", "query"}

	// Populate cost tracker.
	costs := proxy.NewCostTracker()
	costs.Record("inference·openrouter/gpt-4o", 500, 200, 0.40, true, proxy.ConfExact)
	costs.Record("inference·local", 200, 100, 0.05, true, proxy.ConfModeled)
	costs.Record("search", 0, 0, 0, false, proxy.ConfModeled) // unpriced
	f.info.Costs = costs

	// Populate grounding.
	f.info.Grounding = []sessionclient.GroundingEntry{
		{Type: "web", Label: "example.com"},
	}

	lines := m.statusLines()
	if got := m.statusRows(); got != len(lines) {
		t.Fatalf("statusRows() = %d, want len(statusLines()) = %d", got, len(lines))
	}

	toolsIdx, pricingIdx := -1, -1
	var toolsLine, pricingLine string
	for i, ln := range lines {
		stripped := ansi.Strip(ln)
		if strings.HasPrefix(stripped, "tools") {
			toolsIdx = i
			toolsLine = stripped
		}
		if strings.HasPrefix(stripped, "pricing") {
			pricingIdx = i
			pricingLine = stripped
		}
	}

	if toolsIdx == -1 {
		t.Fatalf("tools row not found in status lines:\n%s", strings.Join(lines, "\n"))
	}
	if pricingIdx == -1 {
		t.Fatalf("pricing row not found in status lines:\n%s", strings.Join(lines, "\n"))
	}
	if pricingIdx != toolsIdx+1 {
		t.Errorf("pricing row index = %d, want tools row index (%d) + 1", pricingIdx, toolsIdx)
	}

	// Verify tools row contains tools and no pricing fields.
	for _, want := range []string{"context7 2", "invoicely failed", "searxng 2"} {
		if !strings.Contains(toolsLine, want) {
			t.Errorf("tools line missing %q; got: %q", want, toolsLine)
		}
	}
	for _, bad := range []string{"billed", "est", "unpriced", "$0.40", "$0.05"} {
		if strings.Contains(toolsLine, bad) {
			t.Errorf("tools line contains pricing data %q; got: %q", bad, toolsLine)
		}
	}

	// Verify pricing row contains all telemetry items in order.
	for _, want := range []string{"billed $0.40", "est $0.05", "unpriced 1", "inf·open…", "inf·local", "search", "grounded 1"} {
		if !strings.Contains(pricingLine, want) {
			t.Errorf("pricing line missing %q; got: %q", want, pricingLine)
		}
	}

	// Telemetry order: billed < est < unpriced < endpoints < grounded.
	billedPos := strings.Index(pricingLine, "billed")
	estPos := strings.Index(pricingLine, "est")
	unpricedPos := strings.Index(pricingLine, "unpriced")
	endpointORPos := strings.Index(pricingLine, "inf·open…")
	endpointLocalPos := strings.Index(pricingLine, "inf·local")
	searchPos := strings.Index(pricingLine, "search")
	groundedPos := strings.Index(pricingLine, "grounded")

	if !(billedPos < estPos && estPos < unpricedPos &&
		unpricedPos < endpointORPos && unpricedPos < endpointLocalPos && unpricedPos < searchPos &&
		endpointORPos < groundedPos && endpointLocalPos < groundedPos && searchPos < groundedPos) {
		t.Errorf("pricing telemetry ordering violation: billed=%d, est=%d, unpriced=%d, OR=%d, local=%d, search=%d, grounded=%d; line: %q",
			billedPos, estPos, unpricedPos, endpointORPos, endpointLocalPos, searchPos, groundedPos, pricingLine)
	}
}

// TestInfoDrawerIndependentOmission verifies that tools and pricing rows are
// independently omitted when their respective backing data is empty.
func TestInfoDrawerIndependentOmission(t *testing.T) {
	m, f := modelWithOutputMode(config.OutputModeSimple)
	m = step(m, tea.WindowSizeMsg{Width: 100, Height: 30})
	m.infoPanel.active = true
	m.hadTurn = true

	findRow := func(prefix string) (string, bool) {
		for _, ln := range m.statusLines() {
			s := ansi.Strip(ln)
			if strings.HasPrefix(s, prefix) {
				return s, true
			}
		}
		return "", false
	}

	// Scenario A: Costs only -> pricing present, tools absent.
	costs := proxy.NewCostTracker()
	costs.Record("inference·local", 100, 50, 0.05, true, proxy.ConfModeled)
	f.info.Costs = costs
	f.info.MCPServers = nil
	f.info.SearXngURL = ""
	f.info.Grounding = nil

	if _, ok := findRow("tools"); ok {
		t.Errorf("costs-only: expected tools row omitted; lines:\n%s", strings.Join(m.statusLines(), "\n"))
	}
	if _, ok := findRow("pricing"); !ok {
		t.Errorf("costs-only: expected pricing row present; lines:\n%s", strings.Join(m.statusLines(), "\n"))
	}

	// Scenario B: Tools only -> tools present, pricing absent.
	f.info.Costs = nil
	f.info.MCPServers = []sessionclient.MCPServerInfo{{Name: "context7", Status: "up", ToolN: 1}}
	if _, ok := findRow("tools"); !ok {
		t.Errorf("tools-only: expected tools row present; lines:\n%s", strings.Join(m.statusLines(), "\n"))
	}
	if _, ok := findRow("pricing"); !ok {
		// pricing should be absent
	} else {
		t.Errorf("tools-only: expected pricing row omitted; lines:\n%s", strings.Join(m.statusLines(), "\n"))
	}

	// Scenario C: Neither -> both omitted.
	f.info.MCPServers = nil
	if _, ok := findRow("tools"); ok {
		t.Errorf("neither: expected tools row omitted; lines:\n%s", strings.Join(m.statusLines(), "\n"))
	}
	if _, ok := findRow("pricing"); ok {
		t.Errorf("neither: expected pricing row omitted; lines:\n%s", strings.Join(m.statusLines(), "\n"))
	}

	// Scenario D: Grounding only (no costs) -> pricing omitted (grounding alone does not create pricing row).
	f.info.Grounding = []sessionclient.GroundingEntry{{Type: "web", Label: "example.com"}}
	if _, ok := findRow("pricing"); ok {
		t.Errorf("grounding-only without costs: expected pricing row omitted; lines:\n%s", strings.Join(m.statusLines(), "\n"))
	}

	// Scenario E: Zero billed total with exact source -> renders "billed —".
	f.info.Costs = proxy.NewCostTracker()
	f.info.Costs.Record("inference·openrouter", 100, 50, 0, false, proxy.ConfExact)
	if row, ok := findRow("pricing"); !ok {
		t.Errorf("zero-billed exact: expected pricing row present")
	} else if !strings.Contains(row, "billed —") {
		t.Errorf("zero-billed exact: expected 'billed —', got: %q", row)
	}
}

// TestInfoDrawerPricingWidthClampingAndSingleLine verifies that the pricing row
// never exceeds width w, contains no newlines even when source names or labels
// contain CR/LF, and preserves viewport height invariants.
func TestInfoDrawerPricingWidthClampingAndSingleLine(t *testing.T) {
	m, f := modelWithOutputMode(config.OutputModeSimple)
	f.info.EffectiveModel = "claude-sonnet-4-turbo"
	f.info.SubagentModel = "claude-haiku-3-fast"

	costs := proxy.NewCostTracker()
	costs.Record("inference·openrouter/very-long-model-name-here", 100, 50, 1.25, true, proxy.ConfExact)
	costs.Record("inference·local\r\nembedded", 200, 100, 0.05, true, proxy.ConfModeled)
	costs.Record("mashura·claude-opus\nnewline", 50, 20, 0.80, true, proxy.ConfExact)
	costs.Record("search", 0, 0, 0, false, proxy.ConfModeled)
	f.info.Costs = costs
	f.info.Grounding = []sessionclient.GroundingEntry{
		{Type: "web", Label: "https://example.com/very/long/path/with\r\nnewlines"},
	}
	f.info.MCPServers = []sessionclient.MCPServerInfo{
		{Name: "srv1", Status: "up", ToolN: 5},
	}

	for _, w := range []int{40, 60, 80, 100, 120} {
		m = step(m, tea.WindowSizeMsg{Width: w, Height: 30})
		m.infoPanel.active = true
		m.hadTurn = true
		m = m.reflow()

		lines := m.statusLines()
		foundPricing := false
		for i, ln := range lines {
			if strings.ContainsAny(ln, "\r\n") {
				t.Errorf("width %d: status line %d contains embedded newline: %q", w, i, ln)
			}
			if gotW := lipgloss.Width(ln); gotW > w {
				t.Errorf("width %d: status line %d width %d exceeds max %d: %q", w, i, gotW, w, ansi.Strip(ln))
			}
			if strings.HasPrefix(ansi.Strip(ln), "pricing") {
				foundPricing = true
			}
		}

		if !foundPricing {
			t.Errorf("width %d: pricing row missing from status lines", w)
		}

		vpW, vpH, _ := m.sizesWithStatusHeight(len(lines))
		if vpW <= 0 || vpH <= 0 {
			t.Errorf("width %d: sizesWithStatusHeight(%d) returned non-positive dimensions: vpW=%d, vpH=%d",
				w, len(lines), vpW, vpH)
		}

		// Exact terminal height (30 rows) must be preserved.
		view := m.View()
		if gotLines := len(strings.Split(view, "\n")); gotLines != 30 {
			t.Errorf("width %d: View() row count = %d, want 30", w, gotLines)
		}
	}
}
