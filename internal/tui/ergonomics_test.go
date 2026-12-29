package tui

import (
	"encoding/base64"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/treeol/wakil/internal/config"
)

func ergAltW() tea.KeyMsg {
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'w'}, Alt: true}
}

func ergCancelBgCalls(f *fakeFacade) []string {
	f.cancelBgMu.Lock()
	defer f.cancelBgMu.Unlock()
	return append([]string(nil), f.cancelBgCalls...)
}

func ergBgTab(n int, jobID string) *subTab {
	buf := new(strings.Builder)
	return &subTab{
		kind:     subTabAsyncJob,
		n:        n,
		jobID:    jobID,
		opID:     "op_" + jobID,
		task:     "bg job " + jobID,
		active:   true,
		done:     false,
		finished: false,
		buf:      buf,
	}
}

func TestSubTabGuardStopBgJob(t *testing.T) {
	m, f := armKeyModel(t)
	m.subTabs = []*subTab{ergBgTab(1, "bg1"), ergBgTab(2, "bg2")}
	m.subCur = 0

	// First Alt+W arms only; it must not stop anything.
	m2, _, _ := m.handleKey(ergAltW())
	if m2.armKind != armStopBg {
		t.Fatalf("first alt+w: armKind=%v, want armStopBg", m2.armKind)
	}
	if m2.armTarget != "bg1" {
		t.Fatalf("first alt+w: armTarget=%q, want %q", m2.armTarget, "bg1")
	}
	if notice := m2.armNotice(); !strings.Contains(notice, "press alt+w again to stop bg job bg1") {
		t.Errorf("armNotice()=%q, want it to contain %q", notice, "press alt+w again to stop bg job bg1")
	}
	if calls := ergCancelBgCalls(f); len(calls) != 0 {
		t.Fatalf("first alt+w must not stop a job; cancelBgCalls=%v", calls)
	}

	// Switching tabs disarms. Alt+3 goes through Update, whose dismiss
	// logic clears any arm that the key cannot confirm.
	m3 := step(m2, bgLiveAltKey('3'))
	if m3.subCur != 1 {
		t.Fatalf("alt+3: subCur=%d, want 1 (bg2)", m3.subCur)
	}
	if m3.armKind != armNone {
		t.Fatalf("switching tabs must disarm; armKind=%v", m3.armKind)
	}

	// Re-arm on bg2, let the arm expire, then press again: it re-arms
	// instead of stopping.
	m4, _, _ := m3.handleKey(ergAltW())
	if m4.armKind != armStopBg || m4.armTarget != "bg2" {
		t.Fatalf("re-arm on bg2: armKind=%v armTarget=%q, want armStopBg/bg2", m4.armKind, m4.armTarget)
	}
	m4.armUntil = time.Now().Add(-time.Second)
	m5, _, _ := m4.handleKey(ergAltW())
	if m5.armKind != armStopBg || m5.armTarget != "bg2" {
		t.Fatalf("expired arm + alt+w must re-arm on bg2; armKind=%v armTarget=%q", m5.armKind, m5.armTarget)
	}
	if calls := ergCancelBgCalls(f); len(calls) != 0 {
		t.Fatalf("expired arm must not stop a job; cancelBgCalls=%v", calls)
	}

	// Second Alt+W within the window stops only bg2.
	m6, cmds, _ := m5.handleKey(ergAltW())
	if m6.armKind != armNone {
		t.Fatalf("confirming alt+w must clear the arm; armKind=%v", m6.armKind)
	}
	if !strings.Contains(m6.flash, "stopping bg2") {
		t.Fatalf("flash=%q, want it to contain %q", m6.flash, "stopping bg2")
	}
	if len(cmds) != 1 || cmds[0] == nil {
		t.Fatalf("confirming alt+w: got %d cmds, want 1 stop cmd", len(cmds))
	}
	msg, ok := cmds[0]().(bgJobStoppedMsg)
	if !ok {
		t.Fatalf("stop cmd returned %T, want bgJobStoppedMsg", cmds[0]())
	}
	if msg.jobID != "bg2" || msg.err != nil {
		t.Fatalf("bgJobStoppedMsg=%+v, want {jobID:bg2 err:nil}", msg)
	}
	if calls := ergCancelBgCalls(f); !reflect.DeepEqual(calls, []string{"bg2"}) {
		t.Fatalf("cancelBgCalls=%v, want [bg2] (only the targeted job)", calls)
	}

	// The stopped message surfaces as a flash via Update.
	m7 := step(m6, bgJobStoppedMsg{jobID: "bg2", err: nil})
	if !strings.Contains(m7.flash, "stopped bg2") {
		t.Errorf("flash after bgJobStoppedMsg=%q, want it to contain %q", m7.flash, "stopped bg2")
	}
}

func TestSubTabGuardStopBgJob_FinishesWhileArmed(t *testing.T) {
	m, _ := armKeyModel(t)
	m.subTabs = []*subTab{ergBgTab(1, "bg1")}
	m.subCur = 0

	m2, _, _ := m.handleKey(ergAltW())
	if m2.armKind != armStopBg || m2.armTarget != "bg1" {
		t.Fatalf("arm bg1: armKind=%v armTarget=%q, want armStopBg/bg1", m2.armKind, m2.armTarget)
	}
	m2.subTabs[0].done = true
	if notice := m2.armNotice(); notice != "" {
		t.Errorf("armNotice() after bg1 finished = %q, want %q (never a stale stop banner)", notice, "")
	}

	m3, _, _ := m2.handleKey(ergAltW())
	if len(m3.subTabs) != 1 {
		t.Fatalf("alt+w after finish: len(subTabs)=%d, want 1 (tab must not be closed)", len(m3.subTabs))
	}
	if m3.armKind != armNone {
		t.Errorf("alt+w after finish: armKind=%v, want armNone", m3.armKind)
	}
	if !strings.Contains(m3.flash, "bg1 already finished") {
		t.Errorf("flash=%q, want it to contain %q", m3.flash, "bg1 already finished")
	}
}

func TestQuitArmIncludesRunningBgCount(t *testing.T) {
	m, _ := armKeyModel(t)
	m.state = stateIdle
	bg3 := ergBgTab(3, "bg3")
	bg3.done = true
	m.subTabs = []*subTab{ergBgTab(1, "bg1"), ergBgTab(2, "bg2"), bg3}

	m2, _, _ := m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlC})
	if m2.armKind != armQuit {
		t.Fatalf("first ctrl+c: armKind=%v, want armQuit", m2.armKind)
	}
	if notice := m2.armNotice(); !strings.Contains(notice, "(2 bg running — will be stopped)") {
		t.Errorf("armNotice()=%q, want it to contain %q", notice, "(2 bg running — will be stopped)")
	}

	// Once nothing is running, a fresh quit arm drops the bg suffix.
	m2.subTabs[0].done = true
	m2.subTabs[1].done = true
	m2.clearArm()
	m3, _, _ := m2.handleKey(tea.KeyMsg{Type: tea.KeyCtrlC})
	if m3.armKind != armQuit {
		t.Fatalf("re-armed ctrl+c: armKind=%v, want armQuit", m3.armKind)
	}
	if notice := m3.armNotice(); notice == "" || strings.Contains(notice, "bg running") {
		t.Errorf("armNotice()=%q, want a quit notice without %q", notice, "bg running")
	}
}

func TestSubTabUpDownScrollEmptyInput(t *testing.T) {
	m, _ := armKeyModel(t)
	m.state = stateIdle

	var tail strings.Builder
	for i := 0; i < 50; i++ {
		fmt.Fprintf(&tail, "tail line %02d\n", i)
	}
	tab := ergBgTab(1, "bg1")
	tab.hasLiveTail = true
	tab.tailText = tail.String()
	tab.followBottom = true
	m.subTabs = []*subTab{tab}
	m.subCur = 0
	m.inputHistory = []string{"prev cmd"}
	m.ta.Reset()

	vpW, vpH, _ := m.sizes()
	_ = m.renderSubTabContent(tab, vpW, vpH)
	if len(tab.cachedLines) == 0 {
		t.Fatal("precondition: cachedLines empty after render")
	}

	// Empty input on a focused subtab: arrows scroll the subtab instead of
	// navigating input history.
	m2 := step(m, tea.KeyMsg{Type: tea.KeyUp})
	tab = m2.subTabs[0]
	if tab.scrollOffset != 1 {
		t.Errorf("up on subtab: scrollOffset=%d, want 1", tab.scrollOffset)
	}
	if tab.followBottom {
		t.Error("up on subtab: followBottom=true, want false")
	}
	if got := m2.ta.Value(); got != "" {
		t.Errorf("up on subtab must not navigate history; ta=%q, want empty", got)
	}

	m3 := step(m2, tea.KeyMsg{Type: tea.KeyDown})
	tab = m3.subTabs[0]
	if tab.scrollOffset != 0 {
		t.Errorf("down on subtab: scrollOffset=%d, want 0", tab.scrollOffset)
	}
	if !tab.followBottom {
		t.Error("down on subtab: followBottom=false, want true")
	}

	// Non-empty draft: Up keeps its normal meaning and does not scroll.
	m3.ta.SetValue("draft")
	m4 := step(m3, tea.KeyMsg{Type: tea.KeyUp})
	if got := m4.subTabs[0].scrollOffset; got != 0 {
		t.Errorf("up with draft: scrollOffset=%d, want 0 (no subtab scroll)", got)
	}

	// On main with an empty input, Up navigates history as before. Reset
	// histIdx so this leg is independent of the draft leg's navigation.
	m4.subCur = -1
	m4.histIdx = -1
	m4.ta.Reset()
	m5 := step(m4, tea.KeyMsg{Type: tea.KeyUp})
	if got := m5.ta.Value(); got != "prev cmd" {
		t.Errorf("up on main: ta=%q, want %q (history navigation preserved)", got, "prev cmd")
	}
}

func ergRunCtrlY(t *testing.T, m tuiModel) copiedMsg {
	t.Helper()
	_, cmds, _ := m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlY})
	if len(cmds) != 1 || cmds[0] == nil {
		t.Fatalf("ctrl+y: got %d cmds, want 1 copy cmd", len(cmds))
	}
	msg, ok := cmds[0]().(copiedMsg)
	if !ok {
		t.Fatalf("ctrl+y cmd returned %T, want copiedMsg", cmds[0]())
	}
	return msg
}

func TestCtrlYContextAwareCopy(t *testing.T) {
	m, _ := armKeyModel(t)
	m.clipboardMode = config.ClipboardModeOSC52

	// Case 1: a focused subtab copies its (ANSI-stripped) output.
	tab := ergBgTab(1, "bg1")
	tab.hasLiveTail = true
	tab.tailText = "\x1b[32mhello bg\x1b[0m\r\nline 2\r\n"
	m.subTabs = []*subTab{tab}
	m.subCur = 0

	msg := ergRunCtrlY(t, m)
	if msg.label != "bg1 output" {
		t.Errorf("subtab ctrl+y: label=%q, want %q", msg.label, "bg1 output")
	}
	// Decode the OSC 52 payload (\x1b]52;c;<b64>\x07) and assert the exact
	// copied text: ANSI stripped, \r\n normalized to \n, trailing CRLF trimmed.
	escStr := string(msg.escape)
	if !strings.HasPrefix(escStr, "\x1b]52;c;") || !strings.HasSuffix(escStr, "\x07") {
		t.Fatalf("subtab ctrl+y: escape=%q, want OSC 52 \\x1b]52;c;<b64>\\x07", escStr)
	}
	b64 := strings.TrimSuffix(strings.TrimPrefix(escStr, "\x1b]52;c;"), "\x07")
	decoded, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatalf("subtab ctrl+y: decode OSC 52 payload %q: %v", b64, err)
	}
	if got, want := string(decoded), "hello bg\nline 2"; got != want {
		t.Errorf("subtab ctrl+y: copied text=%q, want %q", got, want)
	}
	if strings.Contains(string(msg.escape), "\x1b[32m") {
		t.Errorf("subtab ctrl+y: escape contains raw ANSI color codes: %q", string(msg.escape))
	}
	m2 := step(m, msg)
	if !strings.Contains(m2.flash, "queued bg1 output") {
		t.Errorf("flash after OSC 52 copiedMsg=%q, want it to contain %q", m2.flash, "queued bg1 output")
	}
	if strings.Contains(m2.flash, "copied") {
		t.Errorf("flash after OSC 52 copiedMsg=%q, must not claim %q (unverified)", m2.flash, "copied")
	}

	// A verified native copy with the same label does claim "copied".
	m3 := step(m2, copiedMsg{n: 15, via: copyViaNative, outcome: copyOK, detail: "pbcopy", label: "bg1 output"})
	if !strings.Contains(m3.flash, "copied bg1 output") {
		t.Errorf("flash after copyOK copiedMsg=%q, want it to contain %q", m3.flash, "copied bg1 output")
	}

	// Case 2: streaming on main copies the in-flight stream.
	m2.subCur = -1
	m2.state = stateStreaming
	if m2.streaming == nil {
		m2.streaming = new(strings.Builder)
	}
	m2.streaming.Reset()
	m2.streaming.WriteString("streaming text")
	msg = ergRunCtrlY(t, m2)
	if msg.label != "streaming response" {
		t.Errorf("streaming ctrl+y: label=%q, want %q", msg.label, "streaming response")
	}

	// Case 3: idle on main copies the last committed assistant response.
	m2.state = stateIdle
	m2.addItem(iAsst, "committed answer")
	msg = ergRunCtrlY(t, m2)
	if msg.label != "last response" {
		t.Errorf("idle ctrl+y: label=%q, want %q", msg.label, "last response")
	}
}
