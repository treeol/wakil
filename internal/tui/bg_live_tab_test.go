package tui

// Tests for live background-job tabs: same-length tail-snapshot cache
// invalidation, per-tab scroll isolation, tab-bar labels/hit targets, and
// keyboard navigation with focused auto-close deferral.

import (
	"fmt"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/treeol/wakil/internal/core/event"
)

// bgLiveTail builds a 64-KiB tail snapshot (1024 lines of 63 chars + "\n")
// whose final line carries marker, zero-padded to the same length. Two
// snapshots built from different markers have identical byte length.
func bgLiveTail(marker string) string {
	const lineLen = 63
	const nLines = 1024 // 1024 * 64 = 64 KiB
	lines := make([]string, nLines)
	fill := strings.Repeat("x", lineLen)
	for i := range lines {
		lines[i] = fill
	}
	lines[nLines-1] = marker + strings.Repeat(" ", lineLen-len(marker))
	return strings.Join(lines, "\n") + "\n"
}

func bgLiveAltKey(r rune) tea.KeyMsg {
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}, Alt: true}
}

// TestSubTabLiveTailCacheInvalidationOnSameByteLength verifies that a new
// tail snapshot with the same byte length as the previous one but an
// incremented Revision is not served from the stale render cache: renderSubTabContent
// (keyed on contentRev, bumped per accepted snapshot) must show the new tail (T2).
func TestSubTabLiveTailCacheInvalidationOnSameByteLength(t *testing.T) {
	m, _ := newJobModel()
	m.width, m.height = 200, 50

	m = step(m, evt(event.KindAsyncJobStarted, event.AsyncJobStarted{
		OpID: event.OpID("op_bg1"), Label: "bg job", JobID: "bg1",
	}, tabSID))

	tail1 := bgLiveTail("T1TAILMARKER")
	tail2 := bgLiveTail("T2TAILMARKER")
	if len(tail1) != 64*1024 {
		t.Fatalf("precondition: tail1 len = %d, want %d", len(tail1), 64*1024)
	}
	if len(tail1) != len(tail2) {
		t.Fatalf("precondition: tail lengths differ: %d vs %d", len(tail1), len(tail2))
	}

	progress := func(rev uint64, tail string) event.Event {
		return evt(event.KindAsyncJobProgress, event.AsyncJobProgress{
			OpID:           event.OpID("op_bg1"),
			Revision:       rev,
			TailText:       tail,
			Truncated:      true,
			IsTailSnapshot: true,
		}, tabSID)
	}

	m = step(m, progress(1, tail1))
	m = step(m, refreshTickMsg{seq: m.refreshSeq})
	tab := findJobTab(m, "op_bg1")
	if tab == nil {
		t.Fatal("bg tab not created")
	}
	if !tab.hasLiveTail || tab.lastTailRev != 1 {
		t.Fatalf("precondition: hasLiveTail=%v lastTailRev=%d, want true/1", tab.hasLiveTail, tab.lastTailRev)
	}
	rev1 := tab.contentRev

	vpW, vpH, _ := m.sizes()
	out1 := plain(m.renderSubTabContent(tab, vpW, vpH))
	if !strings.Contains(out1, "T1TAILMARKER") {
		t.Fatalf("first render missing T1 marker:\n%s", out1[strings.LastIndex(out1, "\n"):])
	}
	if strings.Contains(out1, "T2TAILMARKER") {
		t.Fatal("first render unexpectedly contains T2 marker")
	}
	if tab.cacheContentRev != rev1 {
		t.Fatalf("cacheContentRev=%d, want %d after first render", tab.cacheContentRev, rev1)
	}

	// Second snapshot: identical length, incremented Revision, new content.
	// Flush via frame-pacer tick so the coalesced contentRev bump takes effect.
	m = step(m, progress(2, tail2))
	m = step(m, refreshTickMsg{seq: m.refreshSeq})
	tab = findJobTab(m, "op_bg1")
	if tab == nil {
		t.Fatal("bg tab missing after second snapshot")
	}
	if len(tab.tailText) != len(tail1) {
		t.Fatalf("precondition: stored tail len = %d, want unchanged %d", len(tab.tailText), len(tail1))
	}
	if tab.contentRev <= rev1 {
		t.Fatalf("contentRev did not increase: %d -> %d", rev1, tab.contentRev)
	}

	out2 := plain(m.renderSubTabContent(tab, vpW, vpH))
	if out1 == out2 {
		t.Fatal("rendered output unchanged after same-length snapshot with incremented Revision (stale cache)")
	}
	if !strings.Contains(out2, "T2TAILMARKER") {
		t.Fatal("second render missing T2 marker (stale cache served T1)")
	}
	if strings.Contains(out2, "T1TAILMARKER") {
		t.Fatal("second render still contains T1 marker (stale cache)")
	}
	if tab.cacheContentRev != tab.contentRev {
		t.Errorf("cacheContentRev=%d, want current contentRev=%d after re-render", tab.cacheContentRev, tab.contentRev)
	}
}

// TestSubTabScrollIsolationAndFollowBottom verifies scrolling a focused bg
// tab updates only that tab's scrollOffset/followBottom, leaving the main
// viewport (m.vp.YOffset, m.followBottom) untouched, and that scrolling back
// to the bottom (wheel-down to zero, or End) re-engages followBottom.
func TestSubTabScrollIsolationAndFollowBottom(t *testing.T) {
	m, _ := newJobModel()
	m.width, m.height = 200, 50
	m = m.reflow()

	m = step(m, evt(event.KindAsyncJobStarted, event.AsyncJobStarted{
		OpID: event.OpID("op_bg1"), Label: "bg job", JobID: "bg1",
	}, tabSID))
	// A tall tail so there is something to scroll.
	var tail strings.Builder
	for i := 0; i < 200; i++ {
		fmt.Fprintf(&tail, "line-%03d\n", i)
	}
	m = step(m, evt(event.KindAsyncJobProgress, event.AsyncJobProgress{
		OpID:           event.OpID("op_bg1"),
		Revision:       1,
		TailText:       tail.String(),
		IsTailSnapshot: true,
	}, tabSID))
	tab := findJobTab(m, "op_bg1")
	if tab == nil {
		t.Fatal("bg tab not created")
	}

	// Focus the bg tab and populate its line cache at the real geometry
	// (updateViewport's maxScroll is derived from cachedLines).
	m.subCur = 0
	tab.followBottom = true
	tab.scrollOffset = 0
	vpW, vpH, _ := m.sizes()
	_ = m.renderSubTabContent(tab, vpW, vpH)
	if len(tab.cachedLines) == 0 {
		t.Fatal("precondition: tab line cache empty")
	}

	mainYOffset := m.vp.YOffset
	mainFollow := m.followBottom

	wheelUp := tea.MouseMsg{X: 10, Y: 10, Action: tea.MouseActionPress, Button: tea.MouseButtonWheelUp}
	m = step(m, wheelUp)
	// step returns a copy, but subTab pointers are shared; re-fetch.
	tab = m.subTabs[0]
	if tab.followBottom {
		t.Error("wheel-up on bg tab: followBottom still true, want false (locked)")
	}
	if tab.scrollOffset <= 0 {
		t.Errorf("wheel-up on bg tab: scrollOffset=%d, want >0", tab.scrollOffset)
	}
	if m.vp.YOffset != mainYOffset {
		t.Errorf("main vp.YOffset changed by bg-tab scroll: %d -> %d", mainYOffset, m.vp.YOffset)
	}
	if m.followBottom != mainFollow {
		t.Errorf("main followBottom changed by bg-tab scroll: %v -> %v", mainFollow, m.followBottom)
	}

	// Scrolling back to the bottom with wheel-down re-engages follow.
	wheelDown := tea.MouseMsg{X: 10, Y: 10, Action: tea.MouseActionPress, Button: tea.MouseButtonWheelDown}
	for i := 0; i < 10 && m.subTabs[0].scrollOffset > 0; i++ {
		m = step(m, wheelDown)
	}
	tab = m.subTabs[0]
	if tab.scrollOffset != 0 || !tab.followBottom {
		t.Errorf("after wheel-down to bottom: scrollOffset=%d followBottom=%v, want 0/true", tab.scrollOffset, tab.followBottom)
	}
	if m.vp.YOffset != mainYOffset || m.followBottom != mainFollow {
		t.Error("main viewport state changed by bg-tab wheel-down")
	}

	// Scroll up again, then End re-engages followBottom.
	m = step(m, wheelUp)
	if m.subTabs[0].followBottom || m.subTabs[0].scrollOffset <= 0 {
		t.Fatalf("precondition after second wheel-up: follow=%v off=%d", m.subTabs[0].followBottom, m.subTabs[0].scrollOffset)
	}
	m = step(m, tea.KeyMsg{Type: tea.KeyEnd})
	tab = m.subTabs[0]
	if tab.scrollOffset != 0 || !tab.followBottom {
		t.Errorf("after End: scrollOffset=%d followBottom=%v, want 0/true", tab.scrollOffset, tab.followBottom)
	}
	if m.vp.YOffset != mainYOffset || m.followBottom != mainFollow {
		t.Error("main viewport state changed by bg-tab End")
	}
}

// TestTabBarLabelsAndMouseHitTargets verifies the tab bar renders the full
// labels "bg1", "bg12", "s1", "s10" (no 2-char truncation) and that mouse
// releases on each rendered slot land on exactly that tab.
func TestTabBarLabelsAndMouseHitTargets(t *testing.T) {
	mkBuf := func(s string) *strings.Builder {
		b := new(strings.Builder)
		b.WriteString(s)
		return b
	}
	m := newTabModel() // 200x50
	m.width, m.height = 200, 50
	m.subCur = -1
	m.subTabs = []*subTab{
		{kind: subTabAsyncJob, n: 2, jobID: "bg1", task: "first job", opID: "op_bg1", active: true, followBottom: true, buf: mkBuf("")},
		{kind: subTabAsyncJob, n: 12, jobID: "bg12", task: "twelfth job", opID: "op_bg12", active: true, followBottom: true, buf: mkBuf("")},
		{kind: subTabSubagent, n: 1, task: "first sub", chatID: "sub_chat-a", active: true, buf: mkBuf("")},
		{kind: subTabSubagent, n: 10, task: "tenth sub", chatID: "sub_chat-j", active: true, buf: mkBuf("")},
	}
	wantLabels := []string{"bg1", "bg12", "s1", "s10"}
	for i, want := range wantLabels {
		if got := subTabDisplayLabel(m.subTabs[i]); got != want {
			t.Fatalf("tab %d label = %q, want %q (2-char truncation?)", i, got, want)
		}
	}

	bar := plain(m.renderMainTabBar())
	prev := -1
	for _, want := range wantLabels {
		idx := strings.Index(bar, want)
		if idx < 0 {
			t.Errorf("tab bar missing full label %q: %q", want, bar)
		} else if idx <= prev {
			t.Errorf("tab bar label %q at %d, want after previous label at %d: %q", want, idx, prev, bar)
		}
		prev = idx
	}

	// Click each visible slot (just inside its label, away from the × zone)
	// and verify m.subCur lands on that tab.
	start, count := m.visibleSubTabs()
	if start != 0 || count != len(wantLabels) {
		t.Fatalf("visibleSubTabs=(%d,%d), want (0,%d)", start, count, len(wantLabels))
	}
	for slot := 0; slot < count; slot++ {
		m.subCur = -1
		x := m.subTabSlotStart(slot) + 3 // " " + dot + " " → first label cell
		m = step(m, tea.MouseMsg{
			X: x, Y: m.height - 1,
			Action: tea.MouseActionRelease, Button: tea.MouseButtonLeft,
		})
		wantIdx := start + slot
		if m.subCur != wantIdx {
			t.Errorf("click at x=%d (slot %d, label %q): subCur=%d, want %d", x, slot, wantLabels[slot], m.subCur, wantIdx)
		}
	}

	// Clicking the main tab returns to it.
	m = step(m, tea.MouseMsg{
		X: 0, Y: m.height - 1,
		Action: tea.MouseActionRelease, Button: tea.MouseButtonLeft,
	})
	if m.subCur != -1 {
		t.Errorf("click on main tab: subCur=%d, want -1", m.subCur)
	}
}

// TestSubTabKeyboardNavigationAndFocusedAutoCloseDeferral verifies
// Alt+1..Alt+9 direct tab selection, Alt+]/Alt+[ cycling, Alt+w closing an
// active completed subtab, and that a focused completed tab is not
// auto-closed when subTabCloseMsg arrives (the timer is re-armed instead).
func TestSubTabKeyboardNavigationAndFocusedAutoCloseDeferral(t *testing.T) {
	m := newTabModel()
	chatIDs := make([]string, 8)
	for i := 0; i < 8; i++ {
		chatIDs[i] = fmt.Sprintf("sub_chat-%c", 'a'+i)
		m = step(m, evt(event.KindSubagentSpawned, event.SubagentSpawned{
			SubagentID: event.SubagentID(chatIDs[i]), Task: fmt.Sprintf("task %d", i+1), Capability: "discovery",
		}, tabSID))
	}
	if len(m.subTabs) != 8 {
		t.Fatalf("precondition: %d tabs, want 8", len(m.subTabs))
	}
	if m.subCur != -1 {
		t.Fatalf("precondition: subCur=%d, want -1 (main)", m.subCur)
	}

	// Alt+2..Alt+9 switch to subtabs 0..7.
	for d := 2; d <= 9; d++ {
		m = step(m, bgLiveAltKey(rune('0'+d)))
		if want := d - 2; m.subCur != want {
			t.Errorf("alt+%d: subCur=%d, want %d", d, m.subCur, want)
		}
	}
	// Alt+9 with fewer subtabs would be a no-op; Alt+1 returns to main.
	m = step(m, bgLiveAltKey('1'))
	if m.subCur != -1 {
		t.Fatalf("alt+1: subCur=%d, want -1 (main)", m.subCur)
	}

	// Alt+] cycles main -> sub0 -> ... and wraps back to main.
	m = step(m, bgLiveAltKey(']'))
	if m.subCur != 0 {
		t.Errorf("alt+] from main: subCur=%d, want 0", m.subCur)
	}
	m.subCur = len(m.subTabs) - 1
	m = step(m, bgLiveAltKey(']'))
	if m.subCur != -1 {
		t.Errorf("alt+] from last tab: subCur=%d, want -1 (wrap to main)", m.subCur)
	}
	// Alt+[ cycles backwards, wrapping from main to the last tab.
	m = step(m, bgLiveAltKey('['))
	if m.subCur != len(m.subTabs)-1 {
		t.Errorf("alt+[ from main: subCur=%d, want %d (wrap to last)", m.subCur, len(m.subTabs)-1)
	}
	m = step(m, bgLiveAltKey('['))
	if m.subCur != len(m.subTabs)-2 {
		t.Errorf("alt+[ from last: subCur=%d, want %d", m.subCur, len(m.subTabs)-2)
	}

	// Alt+w must not close a still-running tab.
	m.subCur = 0
	before := len(m.subTabs)
	m = step(m, bgLiveAltKey('w'))
	if len(m.subTabs) != before {
		t.Fatalf("alt+w closed a running tab: %d -> %d tabs", before, len(m.subTabs))
	}

	// Alt+w closes the active completed subtab.
	m = step(m, evt(event.KindSubagentCompleted, event.SubagentCompleted{
		SubagentID: event.SubagentID(chatIDs[0]), Status: "ok",
	}, tabSID))
	m.subCur = 0
	m = step(m, bgLiveAltKey('w'))
	if len(m.subTabs) != before-1 {
		t.Fatalf("alt+w on completed tab: %d tabs, want %d", len(m.subTabs), before-1)
	}
	if findSubTab(m, chatIDs[0]) != nil {
		t.Error("alt+w did not remove the completed tab")
	}

	// Focused auto-close deferral: complete chat-b (now at index 0), focus
	// it, and fire subTabCloseMsg. The tab must survive and the returned
	// command must be non-nil (the auto-close timer is re-armed).
	m = step(m, evt(event.KindSubagentCompleted, event.SubagentCompleted{
		SubagentID: event.SubagentID(chatIDs[1]), Status: "ok",
	}, tabSID))
	m.subCur = tabIndexByN(m.subTabs, findSubTab(m, chatIDs[1]).n)
	if m.subCur < 0 {
		t.Fatal("could not focus completed tab for deferral check")
	}
	nBefore := len(m.subTabs)
	mu, cmd := m.Update(subTabCloseMsg{ChatID: chatIDs[1]})
	m = mu.(tuiModel)
	if cmd == nil {
		t.Error("focused subTabCloseMsg: expected non-nil command re-arming the auto-close timer")
	}
	if len(m.subTabs) != nBefore {
		t.Errorf("focused tab was auto-closed: %d -> %d tabs, want unchanged", nBefore, len(m.subTabs))
	}
	if findSubTab(m, chatIDs[1]) == nil {
		t.Fatal("focused completed tab missing after subTabCloseMsg")
	}
	if m.subCur < 0 || m.subTabs[m.subCur].chatID != chatIDs[1] {
		t.Errorf("focus moved after deferral: subCur=%d", m.subCur)
	}

	// Once unfocused (back on main), the same close message removes it.
	m = step(m, bgLiveAltKey('1'))
	m = step(m, subTabCloseMsg{ChatID: chatIDs[1]})
	if findSubTab(m, chatIDs[1]) != nil {
		t.Errorf("unfocused completed tab survived subTabCloseMsg: %d tabs remain", len(m.subTabs))
	}
}

// TestSubTabProgressCoalescesAndFlushesOnCompletion verifies that rapid
// AsyncJobProgress chunks within one frame-pacer window do not bust the
// renderSubTabContent cache on every chunk, while a pacer tick, tab switch,
// stop message, or completion flushes immediately so output is never stale.
func TestSubTabProgressCoalescesAndFlushesOnCompletion(t *testing.T) {
	m, _ := newJobModel()
	m.width, m.height = 120, 40
	m = step(m, evt(event.KindAsyncJobStarted, event.AsyncJobStarted{
		OpID: event.OpID("op_bg_coal"), Label: "noisy", JobID: "bg1",
	}, tabSID))
	m.subCur = 0
	vpW, vpH, _ := m.sizes()

	progress := func(rev uint64, text string) event.Event {
		return evt(event.KindAsyncJobProgress, event.AsyncJobProgress{
			OpID:           event.OpID("op_bg_coal"),
			Revision:       rev,
			TailText:       text,
			IsTailSnapshot: true,
		}, tabSID)
	}

	// Prime the cache with initial content + tick.
	m = step(m, progress(1, "line-1\n"))
	m = step(m, refreshTickMsg{seq: m.refreshSeq})
	tab := findJobTab(m, "op_bg_coal")
	out1 := plain(m.renderSubTabContent(tab, vpW, vpH))
	if !strings.Contains(out1, "line-1") {
		t.Fatalf("initial render missing line-1:\n%s", out1)
	}
	revBefore := tab.contentRev

	// Burst 10 rapid progress events without a tick: contentRev stays constant,
	// cache is reused, and refreshArmed is set.
	for i := uint64(2); i <= 11; i++ {
		m = step(m, progress(i, fmt.Sprintf("line-%d\n", i)))
		if tab.contentRev != revBefore {
			t.Fatalf("chunk %d bumped contentRev early: %d -> %d", i, revBefore, tab.contentRev)
		}
		if !tab.contentDirty {
			t.Fatalf("chunk %d did not mark contentDirty", i)
		}
		_ = m.renderSubTabContent(tab, vpW, vpH)
	}
	if !m.refreshArmed {
		t.Fatal("expected refreshArmed=true after burst")
	}

	// Single pacer tick flushes all 10 chunks with one contentRev bump.
	m = step(m, refreshTickMsg{seq: m.refreshSeq})
	if tab.contentRev != revBefore+1 {
		t.Fatalf("after tick: contentRev=%d, want %d", tab.contentRev, revBefore+1)
	}
	if tab.contentDirty {
		t.Fatal("contentDirty still true after tick")
	}
	out2 := plain(m.renderSubTabContent(tab, vpW, vpH))
	if !strings.Contains(out2, "line-11") {
		t.Fatalf("post-tick render missing line-11:\n%s", out2)
	}

	// Send another chunk and immediately complete the job WITHOUT a tick:
	// completion must flush immediately so final bytes are visible.
	m = step(m, progress(12, "final-line-12\n"))
	m = step(m, evt(event.KindAsyncJobCompleted, event.AsyncJobCompleted{
		OpID: event.OpID("op_bg_coal"), ExitCode: 0, ExitKnown: true,
	}, tabSID))
	if tab.contentDirty {
		t.Fatal("contentDirty still true after completion")
	}
	out3 := plain(m.renderSubTabContent(tab, vpW, vpH))
	if !strings.Contains(out3, "final-line-12") {
		t.Fatalf("post-completion render missing final-line-12:\n%s", out3)
	}
}

// BenchmarkSubTabNoisyProgress simulates 200 rapid AsyncJobProgress tail
// snapshots arriving within one frame-pacer window while viewing the bg tab,
// followed by a single frame-pacer flush.
func BenchmarkSubTabNoisyProgress(b *testing.B) {
	m, _ := newJobModel()
	m.width, m.height = 120, 40
	m = step(m, evt(event.KindAsyncJobStarted, event.AsyncJobStarted{
		OpID: event.OpID("op_bg_bench"), Label: "noisy job", JobID: "bg1",
	}, tabSID))
	m.subCur = 0
	vpW, vpH, _ := m.sizes()

	const burst = 200
	tails := make([]string, burst)
	for i := range tails {
		tails[i] = bgLiveTail(fmt.Sprintf("CHUNK%04d", i))
	}

	b.ReportAllocs()
	b.ResetTimer()
	var rev uint64
	for i := 0; i < b.N; i++ {
		for j := 0; j < burst; j++ {
			rev++
			m = step(m, evt(event.KindAsyncJobProgress, event.AsyncJobProgress{
				OpID:           event.OpID("op_bg_bench"),
				Revision:       rev,
				TailText:       tails[j],
				Truncated:      true,
				IsTailSnapshot: true,
			}, tabSID))
			tab := m.subTabs[0]
			_ = m.renderSubTabContent(tab, vpW, vpH)
		}
		m = step(m, refreshTickMsg{seq: m.refreshSeq})
		_ = m.renderSubTabContent(m.subTabs[0], vpW, vpH)
	}
}
