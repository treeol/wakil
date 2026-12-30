package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/treeol/wakil/internal/buildinfo"
	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/core/event"
	"github.com/treeol/wakil/internal/core/format"
	"github.com/treeol/wakil/internal/core/sessionclient"
	"github.com/treeol/wakil/internal/diag"
	"github.com/treeol/wakil/internal/proxy"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/glamour"
	glamourstyles "github.com/charmbracelet/glamour/styles"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/treeol/wakil/internal/timeline"
)

// mdCache memoizes a glamour renderer per width. The TUI runs single-threaded
// (Bubble Tea's Update loop), so no locking is needed. The renderer is rebuilt
// only when the viewport width changes (resize).
var mdCache struct {
	w int
	r *glamour.TermRenderer
}

func markdownRenderer(w int) *glamour.TermRenderer {
	if mdCache.r != nil && mdCache.w == w {
		return mdCache.r
	}
	// Start from the dark theme but drop the document margin and the leading/
	// trailing blank lines so formatted text sits flush in the conversation pane.
	style := glamourstyles.DarkStyleConfig
	zero := uint(0)
	style.Document.Margin = &zero
	style.Document.BlockPrefix = ""
	style.Document.BlockSuffix = ""
	r, err := glamour.NewTermRenderer(
		glamour.WithStyles(style),
		glamour.WithWordWrap(w),
	)
	if err != nil {
		return nil
	}
	mdCache.w = w
	mdCache.r = r
	return r
}

// ensureUntaggedCodeBlocksText ensures fenced code blocks without a language tag
// specify "text" so that Chroma does not attempt heuristic language detection.
func ensureUntaggedCodeBlocksText(s string) string {
	// Fast path: if s contains neither fence marker, return unchanged.
	if !strings.Contains(s, "```") && !strings.Contains(s, "~~~") {
		return s
	}

	lines := strings.Split(s, "\n")
	inCodeBlock := false
	fenceChar := byte(0)
	fenceLen := 0

	for i, line := range lines {
		trimmed := strings.TrimLeft(line, " ")
		indentLen := len(line) - len(trimmed)

		if !inCodeBlock {
			// In CommonMark, a code fence can be indented at most 3 spaces.
			// 4+ spaces indicates an indented code block, not a fenced block.
			if indentLen > 3 {
				continue
			}
			if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
				ch := trimmed[0]
				n := 0
				for n < len(trimmed) && trimmed[n] == ch {
					n++
				}
				rest := strings.TrimSpace(trimmed[n:])
				// In CommonMark, backtick fences cannot contain backticks in the info string.
				// A line like ```foo``` is an inline code span, not a block fence opener.
				if ch == '`' && strings.Contains(rest, "`") {
					continue
				}
				inCodeBlock = true
				fenceChar = ch
				fenceLen = n
				if rest == "" {
					indent := line[:indentLen]
					lines[i] = indent + strings.Repeat(string(ch), n) + "text"
				}
			}
		} else {
			// In CommonMark, closing fences can have at most 3 leading spaces,
			// at least fenceLen matching fence characters, and NO info string (only trailing whitespace).
			if indentLen <= 3 && strings.HasPrefix(trimmed, strings.Repeat(string(fenceChar), fenceLen)) {
				rem := strings.TrimLeft(trimmed, string(fenceChar))
				if strings.TrimSpace(rem) == "" {
					inCodeBlock = false
					fenceChar = 0
					fenceLen = 0
				}
			}
		}
	}
	return strings.Join(lines, "\n")
}

// renderMarkdown formats s as markdown wrapped to w columns. On any failure it
// falls back to the plain ANSI-aware wrapper on the original text so output is never lost.
func renderMarkdown(s string, w int) string {
	r := markdownRenderer(w)
	if r == nil {
		return wrapAnsi(s, w)
	}
	normalized := ensureUntaggedCodeBlocksText(s)
	out, err := r.Render(normalized)
	if err != nil {
		return wrapAnsi(s, w)
	}
	return strings.Trim(out, "\n")
}

// --- styles ---

var (
	// Borders drop the top edge explicitly (false, true, true, true) so row 0
	// of the conversation pane hosts the persistent 1-row header bar (or a
	// blank row while the splash shows), and row 0 of the input dock hosts the
	// 1-row hairline rule. Left, right, and bottom edges stay 1 cell each so
	// borderW = 2, borderH = 2, vpH, inputOuterH, and mouseToContent's
	// contentY = msg.Y - 1 remain invariant.
	styleConvBorder = lipgloss.NewStyle().
			Border(lipgloss.HiddenBorder(), false, true, true, true)

	styleInputBorder = lipgloss.NewStyle().
				Border(lipgloss.HiddenBorder(), false, true, true, true)

	// turnBoxBorderW is the total horizontal border cost of a turn box:
	// 1 col left + 1 col right = 2 cols. lipgloss's Style.Width sets the
	// inner content width, so Width(vpW - turnBoxBorderW) produces a box
	// whose outer width equals vpW.
	turnBoxBorderW = 2
)

func sprint(f string, a ...interface{}) string { return fmt.Sprintf(f, a...) }

// brailleMeter renders a horizontal fill gauge out of braille cells with the
// used and total labels embedded centered inside each half. The bar is split
// into two equal zones (half cells each) separated by a thin divider, to
// reflect that the context window runs as two 256k halves of one budget.
//
// The gauge fills bottom-up (⣀→⣿) left-to-right proportional to used/total;
// the columns covered by a label show the label's character instead of a
// braille cell, so the numbers sit inside the gauge. leftLabel (the live usage)
// is rendered in `color` so it reflects pressure; rightLabel (the static
// ceiling) is dim. The unfilled track is dim.
func brailleMeter(used, total int, color lipgloss.Color, half int, leftLabel, rightLabel string) string {
	cells := half * 2
	if total <= 0 {
		total = 1
	}
	frac := float64(used) / float64(total)
	if frac < 0 {
		frac = 0
	}
	if frac > 1 {
		frac = 1
	}
	filled := frac * float64(cells)

	// Bottom-up vertical fill: empty → quarter → three-quarter → full.
	levels := []rune{'⣀', '⣤', '⣶', '⣿'}
	fill := lipgloss.NewStyle().Foreground(color)
	track := lipgloss.NewStyle().Foreground(lipgloss.Color("237"))
	div := lipgloss.NewStyle().Foreground(lipgloss.Color("240")).Render("┊")

	// Place each label centered within its half. Labels are the formatted
	// used/total strings (ASCII: digits, k, M, .), so one rune == one column.
	// Labels wider than the half are clamped so they never cross the divider.
	clamp := func(s string) string {
		if lipgloss.Width(s) > half {
			return ansi.Truncate(s, half, "")
		}
		return s
	}
	leftLabel = clamp(leftLabel)
	rightLabel = clamp(rightLabel)
	leftW := lipgloss.Width(leftLabel)
	rightW := lipgloss.Width(rightLabel)
	leftStart := (half - leftW) / 2
	rightStart := (half - rightW) / 2
	leftRunes := []rune(leftLabel)
	rightRunes := []rune(rightLabel)

	var b strings.Builder
	for i := 0; i < cells; i++ {
		switch {
		case i < half && i >= leftStart && i < leftStart+leftW:
			b.WriteString(fill.Render(string(leftRunes[i-leftStart])))
		case i >= half && i >= half+rightStart && i < half+rightStart+rightW:
			b.WriteString(dim2(string(rightRunes[i-half-rightStart])))
		default:
			cf := filled - float64(i) // this cell's fill amount, in [0,1] when partial
			switch {
			case cf >= 1:
				b.WriteString(fill.Render(string(levels[3])))
			case cf <= 0:
				b.WriteString(track.Render(string(levels[0])))
			default:
				lvl := int(cf*3) + 1 // any nonzero fill shows at least one step
				if lvl > 3 {
					lvl = 3
				}
				b.WriteString(fill.Render(string(levels[lvl])))
			}
		}
		if i == half-1 {
			b.WriteString(div)
		}
	}
	return b.String()
}

// View renders the full-screen TUI. Dimensions come from sizesWithStatusHeight
// (passed a pre-computed status row count) so this function and reflow() always
// agree on layout math: both derive the status height from statusLines() —
// reflow() via sizes() → effectiveStatusRows(), View() directly via len().
func (m tuiModel) View() string {
	if checkPerf() {
		start := time.Now()
		out := m.view()
		dur := time.Since(start)
		perfRecord(perfSample{typ: perfMsgType(nil), viewDur: dur, bytes: len(out)})
		diag.Printf("tuiperf view %d bytes=%d\n", dur.Nanoseconds(), len(out))
		return out
	}
	return m.view()
}

func (m tuiModel) view() string {
	defer timeline.Accum("tui view (render a frame)")()
	if !m.ready {
		return "initializing…\n"
	}

	// Compute status lines once per frame when visible. sizesWithStatusHeight
	// needs the row count for layout; View() needs the rendered lines for
	// display. Computing them once and passing the count avoids a redundant
	// statusLines() call (which triggers facade.Info() + Consent() + segment
	// rendering). When the status zone is hidden (splash screen), zero calls
	// are made — preserving the pre-existing zero-call behavior.
	visible := m.statusVisible()
	var statusZone []string
	if visible {
		statusZone = m.statusLines()
	}

	vpW, vpH, inputOuterH := m.sizesWithStatusHeight(len(statusZone))
	_ = inputOuterH // used implicitly via JoinVertical

	// --- conversation pane ---
	// Render cache (Part B4): the pane depends only on the
	// installed viewport content (vpContentVer), the scroll
	// offset, the pane size, and which tab/splash is showing.
	// A keypress changes none of those, so reuse the last border
	// render instead of paying vp.View + border (~0.7 MB of
	// allocations per frame at 2000 messages).
	var tabBuf *strings.Builder
	var tabBufLen int
	var tabRev uint64
	var tabScrollOff int
	if m.subCur >= 0 && m.subCur < len(m.subTabs) {
		t := m.subTabs[m.subCur]
		tabBuf = t.buf
		if tabBuf != nil {
			tabBufLen = tabBuf.Len()
		}
		tabRev = t.contentRev
		tabScrollOff = t.scrollOffset
	}
	nItems := -1
	if m.items != nil {
		nItems = len(*m.items)
	}
	splash := m.splashShowing()
	boot := ""
	if m.booting() {
		boot = m.bootStatus
	}
	key := convPaneKey{
		ver: m.vpContentVer, yOff: m.vp.YOffset, w: vpW, h: vpH,
		tabBuf: tabBuf, tabBufLen: tabBufLen, tabRev: tabRev, tabScrollOff: tabScrollOff,
		nItems: nItems, splash: splash, boot: boot,
	}
	var conv string
	if m.convCacheBox != nil && m.convCacheBox.key == key {
		conv = m.convCacheBox.rendered
	} else {
		var convContent string
		if m.subCur >= 0 && m.subCur < len(m.subTabs) {
			convContent = m.renderSubTabContent(m.subTabs[m.subCur], vpW, vpH)
		} else if splash {
			convContent = overlayBootStatus(renderSplash(vpW, vpH), m.bootStatus, vpW)
		} else {
			convContent = overlayBootStatus(bottomAlignViewport(m.vp.View(), vpH), m.bootStatus, vpW)
		}
		conv = styleConvBorder.
			Width(vpW).
			Height(vpH).
			Render(convContent)
		if m.convCacheBox != nil { // created in Update; nil only for direct View calls
			m.convCacheBox.key = key
			m.convCacheBox.rendered = conv
		}
	}

	// The resume picker is a modal over the conversation area: it replaces the
	// pane's content for as long as it is open and takes no layout rows, so
	// opening or closing it never reflows the screen. Not cached (it is a few
	// rows and changes on every keystroke).
	if m.resumePicker.active {
		conv = styleConvBorder.
			Width(vpW).
			Height(vpH).
			Render(lipgloss.Place(vpW, vpH, lipgloss.Center, lipgloss.Center, m.renderResumePicker()))
	}

	// The right sidebar was removed (WP-9.1): the conversation pane is the full
	// top row. Its former content now lives in the on-demand info panel below.
	// Row 0 is ALWAYS rendered outside convCacheBox (either the persistent
	// header bar or a blank row during the splash) so pill changes never serve
	// a stale cached frame and total height above m.vp stays exactly 1 row.
	top := m.renderHeaderBar() + "\n" + conv

	// Input spans the full terminal width.
	// styleInputBorder border = borderW cols; inner = m.width-borderW.
	// Textarea is the full inner width — the hist/ctx gauge and the status
	// line moved to the status zone directly above this box, so the input box
	// is just the textarea + border.
	// The "@"/"/" completion picker sits between the conversation and the
	// input; the resume picker is a modal over the conversation pane instead
	// (opening it closes the completion picker; see openResumePicker).
	// The status line (pre-computed above; its row count drives layout via
	// sizesWithStatusHeight) sits directly above the input; the tab bar (when
	// sub tabs exist) is below it. The former info panel is now extra segments
	// inside the status line (F2 / ctrl+o), not a separate region.
	var sections []string
	sections = append(sections, top)
	if m.comp.active {
		sections = append(sections, m.renderCompletion())
	}
	var input string
	if visible && len(statusZone) > 0 {
		// Split the permanent execution line (row 0) from the status bar line(s)
		// when search prompt is not active; embed the final status bar line into
		// the horizontal composer divider rule so we reclaim 1 row for the viewport.
		var execRows, barLines []string
		if m.searchPrompt() != "" {
			barLines = statusZone
		} else {
			execRows = statusZone[:1]
			barLines = statusZone[1:]
		}
		if len(execRows) > 0 {
			sections = append(sections, lipgloss.NewStyle().Width(m.width-borderW).Render(strings.Join(execRows, "\n")))
		}
		for i, ln := range barLines {
			if i == len(barLines)-1 {
				sections = append(sections, renderRuledStatusLine(ln, m.width))
			} else {
				sections = append(sections, lipgloss.NewStyle().Width(m.width).Render(ln))
			}
		}
		// 1-row vertical breathing spacer between the ruled status line and composer input.
		sections = append(sections, "")
		input = styleInputBorder.Width(m.width - borderW).Render(m.renderInputRows())
	} else {
		input = m.renderInput()
	}
	sections = append(sections, input)
	if len(m.subTabs) > 0 {
		sections = append(sections, m.renderMainTabBar())
	}
	out := lipgloss.JoinVertical(lipgloss.Left, sections...)
	// Prepend the pending OSC 52 escape once, then clear it: the frame
	// returned by this View() is the only frame that carries the escape.
	// The escape is zero-width (ansi.StringWidth correctly treats OSC
	// sequences as 0), so the renderer's line truncation won't mangle it.
	// Clearing here is safe with the standard renderer: Bubbletea writes
	// model.View() verbatim (renderer.write(model.View())); a later View()
	// is a NEW frame and must not carry it again (Part 3, L5). The old
	// "persists across View() until KeyMsg" rule re-sent the escape on
	// every frame while a copy was pending — late and duplicated on slow
	// frames and dropped-then-resent on fast ones. The clear lives in the
	// shared escapeBox (see tui.go): the model is a value type and View()
	// has a value receiver, so a plain []byte field clear would be lost
	// when the copy is discarded.
	if len(m.pendingEscapeBytes()) > 0 {
		out = string(m.pendingEscapeBytes()) + out
		m.clearPendingEscape()
	}
	return out
}

// renderSubTabHeader renders a styled 1-row metadata header at the top of a subtab.
func (m tuiModel) renderSubTabHeader(tab *subTab, vpW int) string {
	var parts []string
	headerStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("244"))
	dimSep := lipgloss.NewStyle().Foreground(lipgloss.Color("238")).Render(" · ")

	if tab.kind == subTabAsyncJob {
		tag := tab.jobID
		if tag == "" {
			tag = sprint("j%d", tab.n)
		}
		parts = append(parts, lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("33")).Render(tag))

		cmd := tab.command
		if cmd == "" {
			cmd = tab.task
		}
		// Single-line sanitized command preview (strip newlines, tabs, and carriage returns).
		cmd = strings.ReplaceAll(cmd, "\r", " ")
		cmd = strings.ReplaceAll(cmd, "\t", " ")
		cmd = strings.ReplaceAll(cmd, "\n", " ")
		cmd = strings.TrimSpace(cmd)
		if cmd != "" {
			parts = append(parts, headerStyle.Render(ansi.Truncate(cmd, 32, "…")))
		}

		if tab.pid > 0 {
			parts = append(parts, headerStyle.Render(sprint("pid %d", tab.pid)))
		}

		// Elapsed time.
		if !tab.startedAt.IsZero() {
			end := tab.finishedAt
			if end.IsZero() {
				end = time.Now()
			}
			dur := end.Sub(tab.startedAt).Round(time.Second)
			parts = append(parts, headerStyle.Render(dur.String()))
		}

		// Status badge.
		if tab.done || tab.finished {
			if (tab.exitKnown && tab.exitCode != 0) || tab.finErr != "" {
				codeStr := "ERR"
				if tab.exitKnown {
					codeStr = sprint("EXIT %d", tab.exitCode)
				}
				parts = append(parts, lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("1")).Render(codeStr))
			} else if tab.exitKnown && tab.exitCode == 0 {
				parts = append(parts, lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("2")).Render("EXIT 0"))
			} else {
				parts = append(parts, lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("2")).Render("DONE"))
			}
		} else {
			parts = append(parts, lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("214")).Render("RUNNING"))
		}

		if tab.tailTruncated {
			parts = append(parts, lipgloss.NewStyle().Foreground(lipgloss.Color("240")).Render("[last 64 KiB]"))
		}
	} else {
		// Subagent tab.
		tag := sprint("s%d", tab.n)
		parts = append(parts, lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("33")).Render(tag))
		if tab.task != "" {
			taskSanitized := strings.ReplaceAll(tab.task, "\r", " ")
			taskSanitized = strings.ReplaceAll(taskSanitized, "\t", " ")
			taskSanitized = strings.ReplaceAll(taskSanitized, "\n", " ")
			parts = append(parts, headerStyle.Render(ansi.Truncate(taskSanitized, 32, "…")))
		}
		if tab.model != "" {
			parts = append(parts, headerStyle.Render(tab.model))
		}
		if tab.done || tab.finished {
			if tab.finErr != "" {
				parts = append(parts, lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("1")).Render("ERR"))
			} else {
				parts = append(parts, lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("2")).Render("DONE"))
			}
		} else {
			parts = append(parts, lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("214")).Render("RUNNING"))
		}
	}

	if !tab.followBottom {
		parts = append(parts, lipgloss.NewStyle().Foreground(lipgloss.Color("220")).Render("[PAUSED ↑]"))
	}

	line := strings.Join(parts, dimSep)
	return ansi.Truncate(line, vpW, "")
}

// renderSubTabContent renders the subagent's tool-call output or live background-job tail
// into the conversation-pane area.
func (m tuiModel) renderSubTabContent(tab *subTab, vpW, vpH int) string {
	if vpH < 1 {
		return ""
	}
	header := m.renderSubTabHeader(tab, vpW)
	contentH := vpH - 1
	if contentH < 1 {
		return header
	}

	// Rebuild wrapped lines only when contentRev, vpW, or (for non-async-job tabs) buf.Len() changes.
	bufLen := 0
	if tab.buf != nil {
		bufLen = tab.buf.Len()
	}
	bufChanged := tab.kind != subTabAsyncJob && tab.cacheBufLen != bufLen
	if tab.cachedLines == nil || tab.cacheContentRev != tab.contentRev || bufChanged || tab.cacheVpW != vpW {
		var raw string
		if tab.hasLiveTail {
			raw = tab.tailText
		} else if tab.buf != nil {
			raw = tab.buf.String()
		}

		var lines []string
		for _, ln := range strings.Split(raw, "\n") {
			wrapped := wrapAnsi(ln, vpW)
			for _, sub := range strings.Split(wrapped, "\n") {
				// Reset ANSI at end of each physical row so unclosed styles never bleed into TUI chrome.
				if strings.Contains(sub, "\x1b[") {
					sub += "\x1b[0m"
				}
				lines = append(lines, sub)
			}
		}
		tab.cachedLines = lines
		tab.cacheContentRev = tab.contentRev
		tab.cacheBufLen = bufLen
		tab.cacheVpW = vpW
	}

	lines := tab.cachedLines
	totalLines := len(lines)

	var visible []string
	if totalLines <= contentH {
		// All lines fit. Pad from top so content sits flush against bottom.
		pad := contentH - totalLines
		if pad > 0 {
			visible = append(visible, make([]string, pad)...)
		}
		visible = append(visible, lines...)
	} else {
		// More lines than height. Apply scrollOffset.
		maxScroll := totalLines - contentH
		scroll := tab.scrollOffset
		if tab.followBottom || scroll < 0 {
			scroll = 0
		}
		if scroll > maxScroll {
			scroll = maxScroll
		}
		start := maxScroll - scroll
		end := start + contentH
		visible = lines[start:end]
	}

	return header + "\n" + strings.Join(visible, "\n")
}

// bottomAlignViewport takes the viewport's top-aligned View() output (which
// pads short content with blank lines at the bottom) and moves that padding to
// the top, so the last content line sits flush against the input box below.
// When content fills or exceeds vpH, the output is unchanged.
func bottomAlignViewport(view string, vpH int) string {
	lines := strings.Split(view, "\n")
	// Count trailing blank lines.
	trailing := 0
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) == "" {
			trailing++
		} else {
			break
		}
	}
	if trailing <= 0 {
		return view // content fills the viewport — nothing to move
	}
	// Move trailing blanks to the top.
	content := lines[:len(lines)-trailing]
	blank := make([]string, trailing)
	return strings.Join(append(blank, content...), "\n")
}

// statusRows computes how many rows the status line occupies. It uses the
// same flowSegments packing as the renderer, over the same segment list, so
// sizes() reserves exactly what View() renders.
func (m tuiModel) statusRows() int {
	return len(m.statusLines())
}

// booting reports whether this is the start-up model: no conversation yet
// (facade nil) and a status text naming what is still starting.
func (m tuiModel) booting() bool {
	return m.facade == nil && m.bootStatus != ""
}

// statusVisible reports whether the status line should be rendered. It's
// hidden on a fresh start before the user sends their first message (clean
// splash look); once a turn has been sent or is streaming, it stays visible.
func (m tuiModel) statusVisible() bool {
	if m.compact() {
		// Compact mode drops the status line, except for the two things that
		// live only there and would otherwise break: reverse search (ctrl+r)
		// and the rotation indicator (/new, /resume, /handoff block input).
		return m.searchActive || m.rotating
	}
	if m.splashShowing() {
		// Items that arrive while the splash is up stay hidden behind it, so
		// they cannot add a row and move the input box.
		return m.rotating
	}
	return m.hadTurn || m.state == stateStreaming || m.rotating || (m.items != nil && len(*m.items) > 0)
}

// splashShowing reports whether the conversation pane shows the splash: until
// the first keystroke, with no turn under way. The conversation items are not
// consulted, so a note that lands during start-up does not remove the logo.
func (m tuiModel) splashShowing() bool {
	return !m.splashGone && m.subCur < 0 && !m.hadTurn && m.state == stateIdle &&
		(m.reasoning == nil || m.reasoning.Len() == 0) &&
		!m.hasStreaming()
}

// overlayBootStatus draws the start-up status on the last row of the splash
// pane when that row is blank, so the status takes no layout row of its own
// and the splash and the input box stay where the real model puts them.
func overlayBootStatus(pane, status string, w int) string {
	if status == "" {
		return pane
	}
	lines := strings.Split(pane, "\n")
	last := len(lines) - 1
	if last < 0 || strings.TrimSpace(ansi.Strip(lines[last])) != "" {
		return pane
	}
	lines[last] = ansi.Truncate(renderBootStatus(status), w, "")
	return strings.Join(lines, "\n")
}

// Compact mode: on small or heavily zoomed-in windows (zooming shrinks the
// terminal's size in cells) the chrome collapses to a one-row prompt with no
// status line. Thresholds are in cells.
const (
	compactMinW = 60 // narrower than this → compact
	compactMinH = 18 // shorter than this → compact

	inputRowsNormal  = 3
	inputRowsCompact = 1
)

// compact reports whether the window is small enough for the one-row layout.
func (m tuiModel) compact() bool {
	return m.width < compactMinW || m.height < compactMinH
}

// inputRows is the textarea height for the current window size.
func (m tuiModel) inputRows() int {
	if m.compact() {
		return inputRowsCompact
	}
	return inputRowsNormal
}

// autoApprove reports whether /auto is active (pending grants don't count).
func (m tuiModel) autoApprove() bool {
	return m.facade != nil && m.facade.Consent().AutoApprove
}

// renderInputRows returns the textarea view with the left prompt bar ("❯ ")
// on row 0 and two blank spaces on continuation rows (never repeating ❯).
// Display width stays constant at promptBarW = 2 columns.
func (m tuiModel) renderInputRows() string {
	barStyle := styleSand
	if m.autoApprove() {
		barStyle = styleErrBase
	}
	bar := barStyle.Render("❯ ")
	rows := strings.Split(m.ta.View(), "\n")
	for i, r := range rows {
		if i == 0 {
			rows[i] = bar + r
		} else {
			rows[i] = "  " + r
		}
	}
	return strings.Join(rows, "\n")
}

// renderInput renders the input box, m.width wide, with a 1-row warm-stone
// hairline rule occupying the top border slot so inputOuterH is unchanged.
func (m tuiModel) renderInput() string {
	ruleW := m.width
	if ruleW < 1 {
		ruleW = 1
	}
	rule := styleHairline.Render(strings.Repeat("─", ruleW))
	body := styleInputBorder.
		Width(m.width - borderW).
		Render(m.renderInputRows())
	return rule + "\n" + body
}

// effectiveStatusRows returns 0 when the status line is hidden, otherwise
// statusRows(). Used by sizes() so the layout math matches View().
func (m tuiModel) effectiveStatusRows() int {
	if !m.statusVisible() {
		return 0
	}
	return m.statusRows()
}

// statusMaxRows is the status zone's row cap when the info expansion is
// toggled on (F2 / ctrl+o). Collapsed it's always ≤ 2; expanded it may grow
// to this many rows so the former banner fields (proxy/exec/cwd/chat/tools/
// costs/grounding/…) are preserved in-line rather than dropped.
const statusMaxRows = 4

// renderRuledStatusLine embeds a status bar line inside the horizontal composer
// divider rule symmetrically with the top header bar:
//
//	── <line> ──────
//
// It never exceeds width columns (ANSI-aware via lipgloss.Width / ansi.Truncate).
func renderRuledStatusLine(line string, width int) string {
	if width < 1 {
		return ""
	}
	body := " " + line + " "
	lead := styleHairline.Render("──")
	content := lead + body
	if w := lipgloss.Width(content); w > width {
		return ansi.Truncate(content, width, "")
	} else if rem := width - w; rem > 0 {
		content += styleHairline.Render(strings.Repeat("─", rem))
	}
	return content
}

// toolActivityRow returns a single line showing the execution status
// (running or last-completed tool), rendered permanently ABOVE the status bar.
//
// Display only active tool / command / settled last-tool / background job text,
// indented cleanly by 3 spaces to align with the header feather / prompt border.
// When idle or pure thinking with no tool label, returns "" (reserving 1 empty
// row without jitter, and without rendering braille or "thinking…").
func (m tuiModel) toolActivityRow() string {
	if tool := m.runningTool; tool != nil {
		text := tool.name
		if tool.command != "" {
			if text != "" {
				text += " "
			}
			text += formatTruncate(tool.command, 40)
		}
		if text != "" {
			return "   " + styleState.Render(text)
		}
	}

	// A still-running background (async) job outranks the settled last tool:
	// it is live work, whereas lastTool is already complete.
	for _, tab := range m.subTabs {
		if tab == nil || tab.kind != subTabAsyncJob || tab.done {
			continue
		}
		text := tab.task
		if text == "" {
			text = tab.opID
		}
		if text == "" {
			text = "background job"
		}
		return "   " + styleState.Render(formatTruncate(text, 40))
	}

	if tool := m.lastTool; tool != nil {
		text := tool.name
		if tool.command != "" {
			if text != "" {
				text += " "
			}
			text += formatTruncate(tool.command, 40)
		}
		if text != "" {
			return "   " + dim2(text)
		}
	}

	return ""
}

// statusLines renders the status zone above the input: permanent execution line
// on its own row, then the identity + gauge line(s). Reverse search owns the row
// exclusively (one line) while active.
func (m tuiModel) statusLines() []string {
	w := m.width - borderW
	if w < 1 {
		w = 1
	}
	if sp := m.searchPrompt(); sp != "" {
		l := renderStatusDot(m.state, m.dotPhase, m.rotating) + " " + sp
		if lipgloss.Width(l) > w {
			l = ansi.Truncate(l, w, "")
		}
		return []string{l}
	}
	var rows []string

	// Permanent 1-row execution line directly above the status bar
	tr := m.toolActivityRow()
	if lipgloss.Width(tr) > w {
		tr = ansi.Truncate(tr, w, "")
	}
	rows = append(rows, tr)

	// Fetch Info() and Consent() once for the whole status zone. Now all
	// three read from this single fetch.
	info := m.facade.Info()
	consent := m.facade.Consent()
	in := m.buildStatusInput(info, consent)
	segments := statusSegments(in)
	// Terminal-selection mode indicator: inserted EARLY (right after the
	// fixed head slots, before model/ctx/flash) so flowSegmentsN's
	// rightmost-suffix drop can't discard it before the flash on narrow
	// terminals — the mode is invisible otherwise and must stay discoverable.
	if m.nativeSel.active {
		indicator := lipgloss.NewStyle().Foreground(lipgloss.Color("39")).Render("select:terminal (alt+t restores mouse)")
		if len(segments) > 1 {
			segments = append(append(segments[:1:1], indicator), segments[1:]...)
		} else {
			segments = append(segments, indicator)
		}
	}
	if m.infoPanel.active && m.outputMode == config.OutputModeSimple {
		// Keep a single compact live status row above the drawer so the
		// AUTO/AUTO!, active state, flash, and select:terminal stay visible
		// while the Ctrl+O / F2 drawer is open.
		rows = append(rows, flowSegmentsN(segments, w, 1)...)
		rows = append(rows, m.infoDrawerLines(info, w)...)
		return rows
	}
	if m.outputMode == config.OutputModeSimple && !m.infoPanel.active {
		segments = append(segments, ctxSegmentSimple(info))
	} else {
		segments = append(segments, ctxSegmentFromInfo(info, w))
	}
	maxRows := 2
	if m.infoPanel.active {
		maxRows = statusMaxRows
		segments = append(segments, m.infoExtraSegments()...)
	} else if bs := billedSegmentFromInfo(info); bs != "" {
		// Collapsed: the billed subtotal joins the always-on fixed group so
		// the real billed spend is visible without opening the expansion.
		// When the expansion is on, costSegments() carries it instead (no dup).
		segments = append(segments, bs)
	}
	rows = append(rows, flowSegmentsN(segments, w, maxRows)...)
	return rows
}

// currentStatusWord derives the status word for the current model state.
func (m tuiModel) currentStatusWord() string {
	if m.rotating {
		return "rotating"
	}
	switch m.state {
	case stateStreaming:
		switch {
		case m.reasoning != nil && m.reasoning.Len() > 0 && !m.reasoningDone:
			return "reasoning"
		case m.runningTool != nil:
			return "executing"
		default:
			return "streaming"
		}
	case stateWaiting:
		return "waiting"
	case stateConfirm:
		return "confirming"
	case stateCompacting:
		return "compacting"
	case stateIdle:
		if m.hadTurn {
			return "awaiting input"
		}
		return "idle"
	default:
		return "idle"
	}
}

// statusSegments builds the ordered identity segment list: slot 1 is the
// fixed-width 17-cell centered Braille meter capsule, slot 2 (when
// enabled) is AUTO as its own segment, then the volatile stateDetail,
// then least → most volatile: model, sub, plan, raw, backend, t/s, flash.
func statusSegments(in statusLineInput) []string {
	var stateWord, stateDetail string
	if in.rotating {
		// Rotation label wins over any agentState label — a turn may still
		// be streaming underneath a rotation (failure-path reconciliation),
		// and the rotation is what the user must see. The distinguishing
		// label rides in its own detail segment after slot 1/AUTO so the
		// fixed-width word stays "rotating".
		stateWord = "rotating"
		stateDetail = rotationLabel(in.rotationKind) + fmt.Sprintf("… %ds", int(in.rotationElapsed.Seconds()))
	} else {
		switch in.state {
		case stateStreaming:
			switch {
			case in.reasoning:
				// extended thinking is actively streaming
				stateWord = "reasoning"
			case in.runningTool != "":
				// a tool is currently executing (e.g. "run_shell ls -la")
				stateWord = "executing"
			default:
				// generating the textual answer
				stateWord = "streaming"
			}
		case stateWaiting:
			// The turn is suspended on pending async work (Mashūra panel,
			// detached shell, discovery subagent). The model produced its
			// interim answer; the turn will resume when a completion arrives,
			// or the user can type Enter to cancel-and-send a new prompt.
			// If we have a live progress snapshot, show it as a detail
			// segment after the fixed slot, keeping the word "waiting".
			stateWord = "waiting"
			if len(in.asyncProgress) > 0 {
				op := in.asyncProgress[0] // oldest op (sorted by createdAt)
				label := op.Label
				if r := []rune(label); len(r) > 30 {
					label = string(r[:27]) + "…"
				}
				detail := op.Activity
				if op.Stalled {
					detail = "⚠ " + detail
				}
				stateDetail = fmt.Sprintf("%s %s (%s, %s)", op.Kind, label, op.Elapsed, detail)
			}
		case stateConfirm:
			stateWord = "confirming"
		case stateCompacting:
			stateWord = "compacting"
		case stateIdle:
			// Always show a state word at idle — "awaiting input" after the
			// first turn, "idle" before it — padded/truncated to the fixed
			// width so the slot never shrinks away.
			if in.hadTurn {
				stateWord = "awaiting input"
			} else {
				stateWord = "idle"
			}
		}
	}
	// Slot 1: the 17-cell centered Braille meter capsule. Its visible
	// width is exactly statusCapsuleWidth; the capsule truncates the
	// word and centers it between Braille wings, so nothing after it
	// shifts horizontally when the state (or word length) changes.
	segs := []string{renderBrailleCapsule(stateWord, in.state, in.rotating, in.brailleCapsule)}

	// Slot 2: AUTO / AUTO! as its own segment. The status word is not
	// repeated after it; slot 1 already carries it.
	if in.autoApprove {
		label := "AUTO"
		if in.allowDestructive {
			label = "AUTO!"
		}
		if in.pendingDestructiveGrant {
			label = "AUTO!*"
		} else if in.pendingAutoGrant {
			label = "AUTO*"
		}
		segs = append(segs, lipgloss.NewStyle().Foreground(lipgloss.Color("196")).Bold(true).Render(label))
	} else if in.pendingAutoGrant {
		// Auto is OFF but a grant is pending (deferred from mid-turn). Show a
		// dim indicator so the user knows the grant will apply at next idle.
		label := "AUTO*"
		if in.pendingDestructiveGrant {
			label = "AUTO!*"
		}
		segs = append(segs, dim2(label))
	}
	if stateDetail != "" {
		segs = append(segs, styleState.Render(stateDetail))
	}
	// The double-press arm notice goes first among the volatile segments so it's
	// never pushed off by flowSegmentsN's cap — it's the one thing the user must
	// see to know a destructive key is awaiting confirmation.
	if in.arm != "" {
		segs = append(segs, lipgloss.NewStyle().Foreground(lipgloss.Color("214")).Bold(true).Render(in.arm))
	}
	if in.queueLen > 0 {
		segs = append(segs, lipgloss.NewStyle().Foreground(lipgloss.Color("39")).Render(sprint("queue: %d", in.queueLen)))
	}
	// The last-tool text now lives on its own row ABOVE the status line
	// (toolActivityRow), not as a segment inside it.
	if in.model != "" {
		segs = append(segs, dim2(in.model))
	} else if in.modelPending {
		// The endpoint probe has not resolved a model yet (deferred startup):
		// show "…" so the field is visibly pending rather than absent.
		segs = append(segs, dim2("…"))
	}
	if in.compactRoles {
		roleCount := 0
		if in.submodel != "" && (in.submodel != in.model || in.subagentendpoint != "") {
			roleCount++
		}
		if in.readermodel != "" {
			roleCount++
		}
		if in.writermodel != "" {
			roleCount++
		}
		if roleCount > 0 {
			label := "roles"
			if roleCount == 1 {
				label = "role"
			}
			segs = append(segs, dim2(sprint("(+%d %s)", roleCount, label)))
		}
	} else {
		if in.submodel != "" && (in.submodel != in.model || in.subagentendpoint != "") {
			seg := "sub:" + in.submodel
			if in.subagentendpoint != "" {
				seg = "sub:" + in.subagentendpoint + ":" + in.submodel
			}
			segs = append(segs, dim2(seg))
		}
		if in.readermodel != "" {
			seg := "reader:" + in.readermodel
			if in.readerendpoint != "" {
				seg = "reader:" + in.readerendpoint + ":" + in.readermodel
			}
			segs = append(segs, dim2(seg))
		}
		if in.writermodel != "" {
			seg := "writer:" + in.writermodel
			if in.writerendpoint != "" {
				seg = "writer:" + in.writerendpoint + ":" + in.writermodel
			}
			segs = append(segs, dim2(seg))
		}
	}
	for _, label := range in.runningWriters {
		segs = append(segs, dim2("writer "+label))
	}
	if in.workflowLabel != "" {
		segs = append(segs, lipgloss.NewStyle().Foreground(lipgloss.Color("33")).Render("plan "+in.workflowLabel))
	}
	if in.rawTools {
		segs = append(segs, lipgloss.NewStyle().Foreground(lipgloss.Color("214")).Render("raw"))
	}
	if !in.compactStatus {
		switch in.contextMode {
		case "long-session":
			segs = append(segs, lipgloss.NewStyle().Foreground(lipgloss.Color("214")).Render("long"))
		case "standard":
			// long-session is the default, so an opted-out session is the
			// state worth surfacing.
			segs = append(segs, dim2("std"))
		}
		if in.promptMode == "core" {
			segs = append(segs, dim2("core"))
		}
	}
	if in.backendUsed != "" {
		isDefault := in.backendUsed == in.backendDefault
		isOverridden := in.backendRequested != "" && in.backendUsed != in.backendRequested
		if !isDefault || isOverridden {
			label := in.backendUsed
			if isOverridden {
				label += "!"
			}
			segs = append(segs, lipgloss.NewStyle().Foreground(lipgloss.Color("252")).Render(label))
		}
	}
	// t/s: always visible when we have a measurement. While streaming, show the
	// live rate; at idle, show the last measured rate from a previous turn.
	if in.state == stateStreaming && in.tps > 0 {
		segs = append(segs, dim2(sprint("%.0f t/s", in.tps)))
	} else if in.lastTps > 0 {
		segs = append(segs, dim2(sprint("%.0f t/s", in.lastTps)))
	}
	// Latency: time-to-first-byte from the most recent stream. Shown in debug
	// mode; omitted from the compact simple-mode bar.
	if !in.compactStatus && in.lastLatencyMs > 0 {
		segs = append(segs, dim2(sprint("%dms", in.lastLatencyMs)))
	}
	if in.flash != "" {
		segs = append(segs, lipgloss.NewStyle().Foreground(lipgloss.Color("2")).Render(in.flash))
	}
	return segs
}

// ctxSegmentFromInfo is the pure-function version that takes a pre-fetched
// InfoSnapshot so the caller can share one Info() call across the whole
// status zone. It renders the ctx/hist gauge as ONE status segment (it
// joins the same flow as the identity segments):
//
//	ctx ⣿⣀⣀⣀⣀⣀┊⣀⣀⣀⣀⣀⣀ 48k / 1.0M 24% · hist 13 22k
//
// Colors match the retired bottom-right block: green → amber (past the
// usable budget) → red (≥90% of n_ctx); the "ctx" key is amber when the
// ceiling came from the config fallback or the model was unresolved.
// Wiring path: all fields from Info() (limit + usage + transcript stats).
func ctxSegmentFromInfo(info sessionclient.InfoSnapshot, _ int) string {
	lim := info.ContextLimit
	used, exact := info.ContextUsed, info.ContextExact
	total := lim.NCtx
	pct := 0
	if total > 0 {
		pct = used * 100 / total
	}
	color := lipgloss.Color("2")
	if used >= total*90/100 {
		color = lipgloss.Color("1")
	} else if used >= lim.Usable() {
		color = lipgloss.Color("214")
	}
	ctxKey := lipgloss.NewStyle().Foreground(lipgloss.Color("240")).Render("ctx")
	if !lim.FromBackend() || lim.ModelUnresolved {
		ctxKey = lipgloss.NewStyle().Foreground(lipgloss.Color("214")).Render("ctx")
	}
	totalStr := fmt.Sprintf("%dk", total/1000)
	if total >= 1000000 {
		totalStr = fmt.Sprintf("%.1fM", float64(total)/1e6)
	}
	usedStr := fmt.Sprintf("%dk", used/1000)
	if used >= 1000000 {
		usedStr = fmt.Sprintf("%.1fM", float64(used)/1e6)
	}
	if !exact {
		// Provisional estimate (pre-send payload ratio or transcript-length
		// fallback) — mark it approximate so a later authoritative jump from
		// "~400k" to "700k" reads as an estimate being corrected, not a leak.
		usedStr = "~" + usedStr
	}
	return ctxKey + " " + brailleMeter(used, total, color, 6, usedStr, totalStr) + " " +
		lipgloss.NewStyle().Foreground(color).Render(sprint("%d%%", pct)) +
		dim2(sprint(" · hist %d %dk", info.ConvLen, info.TranscriptSize/1000))
}

// ctxSegmentSimple renders a compact, gauge-free context readout for
// OutputModeSimple: "ctx 2% · 28k" in dim stone, shifting to amber/clay only
// above warn/high thresholds.
func ctxSegmentSimple(info sessionclient.InfoSnapshot) string {
	lim := info.ContextLimit
	used, exact := info.ContextUsed, info.ContextExact
	total := lim.NCtx
	pct := 0
	if total > 0 {
		pct = used * 100 / total
	}
	usedStr := formatCompactTokens(used, exact)
	valStyle := styleDimBase
	if total > 0 && used >= total*90/100 {
		valStyle = styleErrBase
	} else if used >= lim.Usable() && lim.Usable() > 0 {
		valStyle = styleState
	}
	label := dim2("ctx ")
	if !lim.FromBackend() || lim.ModelUnresolved {
		label = styleState.Render("ctx ")
	}
	if total <= 0 {
		return label + valStyle.Render("? · "+usedStr)
	}
	return label + valStyle.Render(sprint("%d%% · %s", pct, usedStr))
}

// formatTruncate sanitizes multiline/control whitespace into a clean single line
// representation and caps rune length at n with an ellipsis.
func formatTruncate(s string, n int) string {
	if n <= 0 {
		return ""
	}
	// Fold line breaks so commands with newlines never wrap or break single-line
	// terminal row calculations, converting CRLF and LF consistently to " ↵ ".
	s = strings.ReplaceAll(s, "\r\n", " ↵ ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ↵ ")
	s = strings.ReplaceAll(s, "\t", " ")
	s = strings.Join(strings.Fields(s), " ")

	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// buildStatusInput assembles the statusLineInput for the status line from
// model state and the pre-fetched Info/Consent. Callers should fetch Info()
// and Consent() once per statusLines() call and pass them here.
func (m tuiModel) buildStatusInput(info sessionclient.InfoSnapshot, consent sessionclient.Consent) statusLineInput {
	runningTool := ""
	if m.runningTool != nil {
		runningTool = "tool: " + m.runningTool.name
		if m.runningTool.command != "" {
			runningTool += " " + formatTruncate(m.runningTool.command, 40)
		}
	}
	// lastToolText is populated for compatibility but no longer rendered by
	// statusSegments — toolActivityRow owns the tool detail row above the
	// status line and reads m.lastTool directly.
	lastToolText := ""
	if m.lastTool != nil {
		lastToolText = m.lastTool.name
		if m.lastTool.command != "" {
			lastToolText += " " + formatTruncate(m.lastTool.command, 40)
		}
	}
	in := statusLineInput{
		state:                   m.state,
		autoApprove:             consent.AutoApprove,
		allowDestructive:        consent.AllowDestructive,
		pendingAutoGrant:        m.pendingAutoGrant,
		pendingDestructiveGrant: m.pendingDestructiveGrant,
		rawTools:                info.RawTools,
		contextMode:             info.ContextMode,
		promptMode:              info.PromptMode,
		reasoning:               m.reasoning != nil && m.reasoning.Len() > 0 && !m.reasoningDone,
		tps:                     m.tps,
		workflowLabel:           info.WorkflowLabel,
		flash:                   m.flash,
		dotPhase:                m.dotPhase,
		hadTurn:                 m.hadTurn,
		backendUsed:             info.LastBackend,
		backendRequested:        info.SelectedBackend,
		backendDefault:          info.ConfigBackend,
		model:                   info.EffectiveModel,
		submodel:                info.SubagentModel,
		readermodel:             info.ReaderModel,
		writermodel:             info.WriterModel,
		readerendpoint:          info.ReaderEndpoint,
		writerendpoint:          info.WriterEndpoint,
		subagentendpoint:        info.SubagentEndpoint,
		runningWriters:          info.RunningWriters,
		modelPending:            m.deferredPending,
		arm:                     m.armNotice(),
		queueLen:                len(m.queuedPrompts),
		runningTool:             runningTool,
		lastToolText:            lastToolText,
		lastLatencyMs:           info.LastLatencyMs,
		lastTps:                 m.lastTps,
		asyncProgress:           m.asyncProgress,
		rotating:                m.rotating,
		rotationKind:            m.rotationKind,
		useNib:                  m.outputMode == config.OutputModeSimple,
		compactRoles:            m.outputMode == config.OutputModeSimple && !m.infoPanel.active,
		compactStatus:           m.outputMode == config.OutputModeSimple && !m.infoPanel.active,
		brailleGrid:             m.brailleGrid,
		brailleCapsule:          &m.brailleCapsule,
	}
	if m.rotating {
		in.rotationElapsed = time.Since(m.rotationStart)
	}
	return in
}

// flowSegmentsN packs segments left-to-right with " · " separators onto as
// few rows as needed, capped at maxRows (2 is the collapsed status zone's
// limit). A segment never
// splits across rows: when it doesn't fit the current row it moves wholesale
// to the next. Past the cap the rightmost suffix is dropped with a trailing
// ellipsis (still reachable when the info expansion is on). Returns at least
// one row.
func flowSegmentsN(segs []string, w, maxRows int) []string {
	const sep = " · "
	sepW := lipgloss.Width(sep)

	var rows []string
	cur := ""
	curW := 0
	dropped := false
	flush := func() {
		rows = append(rows, cur)
		cur, curW = "", 0
	}
	for _, seg := range segs {
		segW := lipgloss.Width(seg)
		addW := segW
		if curW > 0 {
			addW += sepW
		}
		if curW > 0 && curW+addW > w {
			if len(rows) == maxRows-1 {
				// Last row is full: drop this segment AND everything after it
				// (strict rightmost suffix — never omit a middle segment and
				// keep a later one, which would reorder semantic importance).
				dropped = true
				break
			}
			flush()
			addW = segW
		}
		if curW == 0 && segW > w {
			// Single segment wider than the row: truncate it in place.
			seg = ansi.Truncate(seg, w, "…")
			segW = lipgloss.Width(seg)
			addW = segW
		}
		if curW > 0 {
			cur += sep
		}
		cur += seg
		curW += addW
	}
	flush()
	if dropped {
		last := rows[len(rows)-1]
		// The ellipsis's display width is 1 cell; len("…") would be 3
		// BYTES, which would over-truncate by two cells (Mashūra 0.8.4
		// review, finding 4). Reserve the display-width 1.
		ellipsisW := lipgloss.Width("…")
		if lipgloss.Width(last)+ellipsisW > w {
			if w-ellipsisW < 0 {
				// Degenerate narrow row: cannot fit even the ellipsis.
				// Truncate to the row width and keep the original
				// marker (nothing fits after it).
				last = ansi.Truncate(last, w, "")
				rows[len(rows)-1] = last
				return rows
			}
			last = ansi.Truncate(last, w-ellipsisW, "")
		}
		rows[len(rows)-1] = last + dim2("…")
	}
	return rows
}

// ---- Rotation (m4b stage 3 scaffolding) ----

// rotateKind identifies which manager operation a rotation performs.
type rotateKind int

const (
	rotateNew rotateKind = iota
	rotateResume
	rotateHandoff
)

// rotationRequest describes one conversation rotation. Built by the command
// path (DispatchCommand results) and the resume picker; executed by
// beginRotation through the ConversationManager.
type rotationRequest struct {
	kind      rotateKind
	sessionID string // rotateResume: id or unique prefix
	proceed   bool   // rotateHandoff: auto-start the continuation turn
}

// rotationMsg is delivered when a rotation completes (or fails). The new
// facade is attached but its pump is NOT started — the model swaps refs and
// state first, then starts delivery (review finding: events processed before
// the swap would be dropped by the session guard).
type rotationMsg struct {
	facade sessionclient.Facade
	err    error
	note   string // display note (e.g. "resumed session …")
	failed bool
	kind   rotateKind
}

// rotationTimeout bounds a rotation command. HandoffConversation runs a
// summarizer pipeline — up to 120s — so the timeout matches that ceiling.
const rotationTimeout = 120 * time.Second

// beginRotation returns a tea.Cmd that performs the rotation off the event
// loop (HandoffConversation runs a summarizer pipeline — up to 120s). The
// model's rotating flag must already be set by the caller; the Cmd swaps
// nothing itself, it only delivers rotationMsg.
//
// The OLD facade is closed HERE (inside the Cmd, after the manager built the
// replacement) — closing before would make HandoffConversation unable to read
// the old conversation (review finding: build-new-first, then dispose old).
func (m tuiModel) beginRotation(req rotationRequest) tea.Cmd {
	return m.beginRotationWithTimeout(req, rotationTimeout)
}

// beginRotationWithTimeout is beginRotation with an explicit timeout, bound
// to the context inside the returned Cmd closure (never in the outer scope,
// so it is not canceled prematurely) and canceled when the Cmd returns.
func (m tuiModel) beginRotationWithTimeout(req rotationRequest, timeout time.Duration) tea.Cmd {
	mgr, principal, old := m.manager, m.principal, m.facade
	return func() tea.Msg {
		// No manager bound (unit tests constructing the model directly):
		// fail the rotation cleanly instead of panicking.
		if mgr == nil {
			return rotationMsg{err: errors.New("no conversation manager bound"), failed: true, kind: req.kind}
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		var (
			f   sessionclient.Facade
			err error
		)
		switch req.kind {
		case rotateNew:
			f, err = mgr.NewConversation(ctx, principal, old)
		case rotateResume:
			f, err = mgr.ResumeConversation(ctx, principal, req.sessionID)
		case rotateHandoff:
			f, err = mgr.HandoffConversation(ctx, principal, old, req.proceed)
		}
		if err != nil {
			return rotationMsg{err: err, failed: true, kind: req.kind}
		}
		// Old facade teardown AFTER the replacement exists (build-new-first).
		if old != nil {
			endOld := timeline.Begin("tear down old conversation")
			_ = old.Close()
			endOld()
		}
		timeline.Event("rotation done off the event loop; message sent to the tui")
		return rotationMsg{facade: f, kind: req.kind}
	}
}

// statusLineInput carries all the state needed by statusSegments. It is a
// plain struct so the builder is a pure function and can be unit-tested.
// (Reverse search is handled before this is built — statusLines() checks
// m.searchPrompt() first — so there is no search field here.)
type statusLineInput struct {
	state                   agentState
	autoApprove             bool
	allowDestructive        bool // /auto destructive grant active (renders AUTO!)
	pendingAutoGrant        bool // deferred /auto grant requested mid-turn (renders AUTO*)
	pendingDestructiveGrant bool // deferred destructive grant (renders AUTO!*)
	rawTools                bool
	contextMode             string  // "standard" or "long-session"; renders "long" / "std"
	promptMode              string  // "full" or "core"; renders "core" segment when core
	reasoning               bool    // extended-thinking in progress
	tps                     float64 // decode speed; 0 = not measured yet
	workflowLabel           string  // e.g. "implement 3/6" or "" when no workflow
	flash                   string  // transient copied/error message
	dotPhase                int     // 0-3, cycles while busy for the pulsing dot
	hadTurn                 bool    // at least one completed turn in this session
	// Backend display (P29). backendUsed is the X-Ilm-Backend-Used response
	// header from the most recent turn; backendRequested is what was requested
	// (App.SelectedBackend); backendDefault is the configured default (Cfg.Backend).
	backendUsed      string
	backendRequested string
	backendDefault   string
	// model and submodel are the effective main and subagent models (WP-9.1),
	// shown so the most-glanceable former-sidebar fields survive without opening
	// the info panel. Empty = omitted. modelPending means the deferred startup
	// (endpoint probe) has not finished, so an empty model shows "…".
	model    string
	submodel string
	// readermodel is the effective reader-role model (0.8.24). Empty = the
	// reader is off; nil renders no segment (same as submodel).
	readermodel string
	// readerendpoint / writerendpoint are the effective role endpoint
	// names ("" = main endpoint); segments render "<role>:<endpoint>:<model>".
	readerendpoint string
	writerendpoint string
	// subagentendpoint is the effective subagent endpoint name ("" = main
	// endpoint); renders "sub:<endpoint>:<model>" when set.
	subagentendpoint string
	// writermodel is the effective writer-role model. Empty = writer off.
	writermodel    string
	runningWriters []string
	modelPending   bool
	// arm is the rendered double-press confirmation notice (quit/cancel), "" when
	// no arm is active. Rendered from arm state (not m.flash, which clears on key).
	arm string
	// queueLen is the number of queued mid-turn prompts. Renders "queue: N" in
	// the status segment when > 0.
	queueLen int
	// runningTool is the formatted "tool: name cmd" string used to select the
	// "executing" state label while a tool is active. Empty when no tool is
	// running. (The tool DETAIL lives on its own row via toolActivityRow, not
	// as a status-line segment.)
	runningTool string
	// lastToolText is the formatted text of the most recent tool (persists
	// after the tool completes, until the turn ends). It is NOT rendered as a
	// status-line segment — toolActivityRow owns the tool detail row above the
	// status line. Kept for potential future use and test compatibility.
	lastToolText   string
	brailleGrid    uint16
	brailleCapsule *brailleCapsuleState

	// lastLatencyMs is the time-to-first-byte latency from the most recent
	// stream call. 0 = no measurement yet. Always shown when > 0.
	lastLatencyMs int64

	// lastTps is the last measured t/s from a previous turn. Shown at idle
	// when tps (live) is 0. 0 = no measurement yet.
	lastTps float64

	// asyncProgress is the latest progress snapshot for pending async ops
	// while the turn is suspended (stateWaiting). Renders a dynamic "waiting"
	// detail line showing what each pending op is doing.
	asyncProgress []event.AsyncProgressItem

	// Rotation in flight (phase 1 of the rotation activity proposal): the
	// rotating label overrides the agentState label, and pulse overrides the
	// dot's idle shade. rotationElapsed is computed by buildStatusInput from
	// rotationStart (wall clock — tests assert with regexes, not exact
	// seconds).
	rotating        bool
	rotationKind    rotateKind
	rotationElapsed time.Duration
	// useNib switches the status indicator to the 2-cell animated calligraphic
	// writing nib when busy (and 2-col "• " when idle/confirm). Enabled in
	// OutputModeSimple; false preserves the 1-col "•" contract in debug/tests.
	useNib bool
	// compactRoles folds configured sub/reader/writer models into a single
	// "(+N roles)" suffix right after the main model name. Enabled in
	// OutputModeSimple; false preserves full role strings for debug/tests.
	compactRoles bool
	// compactStatus trims idle filler ("awaiting input"/"idle"), internal mode
	// flags (core/long/std), and raw TTFB latency from the collapsed simple bar.
	compactStatus bool
}

// rotationLabel returns the present-participle verb for a rotation kind —
// the status-zone label during a rotation ("handing off… 12s").
func rotationLabel(k rotateKind) string {
	switch k {
	case rotateHandoff:
		return "handing off"
	case rotateResume:
		return "resuming session"
	default:
		return "starting new session"
	}
}

// dotPulseShades are the four color levels cycled by the pulsing activity dot.
var dotPulseShades = []lipgloss.Color{"235", "241", "247", "252"}

// renderStatusIndicator renders a constant 2-display-column braille nib
// status indicator for simple mode: animated calligraphic writing nib when
// busy, clay/amber static nib while confirming, and calm amber/sand nib when
// idle — so the status line never shifts horizontally on state transitions.
func renderStatusIndicator(state agentState, phase int, pulse bool) string {
	switch {
	case state == stateConfirm:
		return renderIdleNib(true)
	case pulse || state == stateStreaming || state == stateCompacting || state == stateWaiting:
		return renderNibProgress(phase)
	default: // idle
		return renderIdleNib(false)
	}
}

// renderStatusDot renders the always-present activity indicator •.
// Idle: dim static.  Confirm: solid bright (paused-busy).
// Streaming/compacting: pulses through dotPulseShades.
// pulse forces the pulsing shades regardless of state (rotation in flight —
// the dot must animate even at idle agent state).
func renderStatusDot(state agentState, phase int, pulse bool) string {
	const dot = "•"
	switch {
	case state == stateConfirm:
		return lipgloss.NewStyle().Foreground(lipgloss.Color("214")).Bold(true).Render(dot)
	case pulse || state == stateStreaming || state == stateCompacting || state == stateWaiting:
		shade := dotPulseShades[phase%len(dotPulseShades)]
		return lipgloss.NewStyle().Foreground(shade).Render(dot)
	default: // idle
		return lipgloss.NewStyle().Foreground(lipgloss.Color("240")).Render(dot)
	}
}

// searchPrompt builds the reverse-search prompt string for the status line.
// Returns "" when search is not active. On match:
//
//	(reverse-i-search)`<query>': <truncated match>
//
// On no match:
//
//	(failed reverse-i-search)`<query>': <last match or empty>
//
// The match preview is truncated so the total width fits within the terminal.
func (m tuiModel) searchPrompt() string {
	if !m.searchActive {
		return ""
	}
	tag := "reverse-i-search"
	if m.searchFailed {
		tag = "failed reverse-i-search"
	}
	prefix := "(" + tag + ")`" + m.searchQuery + "': "
	// Reserve room for the prefix + dot + glued space (2 chars: "• ").
	// Use lipgloss.Width (display columns) not byte length, so multibyte
	// queries (CJK, accented chars) reserve the correct width.
	maxPreview := m.width - lipgloss.Width(prefix) - 2
	if maxPreview < 0 {
		maxPreview = 0
	}
	preview := ""
	if m.searchIdx >= 0 && m.searchIdx < len(m.inputHistory) {
		preview = m.inputHistory[m.searchIdx]
	}
	preview = truncateForDisplay(preview, maxPreview)
	return prefix + preview
}

// truncateForDisplay trims s to maxRunes display columns (using lipgloss.Width
// for CJK/emoji correctness), appending "…" if truncated.
// Returns s unchanged if maxRunes <= 0 and s fits.
func truncateForDisplay(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if lipgloss.Width(s) <= maxRunes {
		return s
	}
	// Walk runes accumulating display width until we reach the budget.
	visual := 0
	for i, r := range s {
		w := lipgloss.Width(string(r))
		if visual+w > maxRunes-1 { // -1 for the ellipsis
			return s[:i] + "…"
		}
		visual += w
	}
	return s
}

// Tab bar visual widths (no ANSI — used for both rendering and hit testing).
const (
	tabMainW = 8  // " main   " visual chars
	tabSubW  = 18 // " ● sN task……… ×" visual chars
	tabGap   = 1  // space between adjacent tabs
	tabMoreW = 4  // "‹N " indicator shown when older tabs are scrolled off the left
)

// tabCapacity is how many full sub-tab slots fit beside the main tab.
func (m tuiModel) tabCapacity() int {
	avail := m.width - (tabMainW + tabGap)
	slot := tabSubW + tabGap
	if avail < slot {
		return 0
	}
	return avail / slot
}

// visibleSubTabs windows the sub tabs to those that fit the terminal width,
// keeping the focused subtab (m.subCur) inside the window when one is focused.
// When the main tab is focused (m.subCur out of range) it pins to the newest
// (rightmost) tabs. It returns the index of the first visible tab and the
// count shown. Render and hit-testing both call this so they always agree on
// which screen slot maps to which tab.
func (m tuiModel) visibleSubTabs() (start, count int) {
	n := len(m.subTabs)
	if n == 0 {
		return 0, 0
	}
	capacity := m.tabCapacity()
	if capacity <= 0 {
		if m.subCur >= 0 && m.subCur < n {
			return m.subCur, 1
		}
		return n - 1, 1 // no room for a full slot — show the newest, clipped by Width()
	}
	if n <= capacity {
		return 0, n
	}
	avail := m.width - (tabMainW + tabGap)
	// Reserve room for one overflow badge ("‹N" or "N›").
	singleBadgeCap := (avail - tabMoreW) / (tabSubW + tabGap)
	if singleBadgeCap < 1 {
		singleBadgeCap = 1
	}
	if singleBadgeCap > n {
		singleBadgeCap = n
	}
	if m.subCur < 0 || m.subCur >= n {
		// Main tab focused: pin to the rightmost newest tabs (left overflow only).
		return n - singleBadgeCap, singleBadgeCap
	}
	if m.subCur >= n-singleBadgeCap {
		// Focused tab is in the rightmost window (left overflow only).
		return n - singleBadgeCap, singleBadgeCap
	}
	if m.subCur < singleBadgeCap {
		// Focused tab is in the leftmost window (right overflow only).
		return 0, singleBadgeCap
	}
	// Both overflow badges are needed.
	bothBadgeCap := (avail - 2*tabMoreW) / (tabSubW + tabGap)
	if bothBadgeCap < 1 {
		bothBadgeCap = 1
	}
	if bothBadgeCap > n {
		bothBadgeCap = n
	}
	start = m.subCur - bothBadgeCap/2
	// Keep at least one hidden tab on each side (so both badges show) while
	// keeping the focused tab inside the window.
	if start < 1 {
		start = 1
	}
	if start+bothBadgeCap > n-1 {
		start = n - 1 - bothBadgeCap
	}
	if start < 1 {
		start = 1
	}
	if start > m.subCur {
		start = m.subCur
	}
	return start, bothBadgeCap
}

// subTabSlotStart returns the visual x-start of the slot-th visible sub tab
// (0-based among the visible window), measured from the left edge.
func (m tuiModel) subTabSlotStart(slot int) int {
	base := tabMainW + tabGap
	if start, _ := m.visibleSubTabs(); start > 0 {
		base += tabMoreW
	}
	return base + slot*(tabSubW+tabGap)
}

// subTabPulseShades are the yellow/orange levels cycled by an actively running
// subagent's tab dot. Queued (dispatched but waiting for a parallelism slot)
// tabs show a static dim dot instead — see renderSubTabDot.
var subTabPulseShades = []lipgloss.Color{"94", "172", "214", "220"}

// subTabDotSpec returns the glyph and color for a subagent tab's status dot:
//
//	done     → green ✓ (authoritative: SubagentDoneMsg received)
//	finished → dim green ✓ (display-only early done: SubagentFinishedMsg
//	           received, SubagentDoneMsg not yet — child landed while siblings
//	           still run; visually distinct from both running and all-done)
//	active   → yellow pulsing ● (worker holds a slot, request in flight)
//	queued   → gray static ● (dispatched, waiting for a slot under the cap)
//
// Split from rendering so the state→color mapping is testable in non-TTY
// environments where lipgloss strips escape codes.
func subTabDotSpec(tab *subTab, phase int) (glyph string, color lipgloss.Color) {
	switch {
	case tab.done:
		if (tab.exitKnown && tab.exitCode != 0) || tab.finErr != "" {
			return "✗", "1" // red: failed (non-zero exit code, timeout, panic, refusal)
		}
		return "✓", "2"
	case tab.finished:
		if (tab.exitKnown && tab.exitCode != 0) || tab.finErr != "" {
			return "✗", "1"
		}
		return "✓", "242" // dim green: landed but not yet authoritatively done
	case tab.active:
		return "●", subTabPulseShades[phase%len(subTabPulseShades)]
	default:
		return "●", "240"
	}
}

func renderSubTabDot(tab *subTab, phase int) string {
	glyph, color := subTabDotSpec(tab, phase)
	return lipgloss.NewStyle().Foreground(color).Render(glyph)
}

// subTabDisplayLabel formats the short pill label for a subtab (e.g. "bg1", "s10", "j2").
func subTabDisplayLabel(tab *subTab) string {
	if tab.kind == subTabAsyncJob {
		if tab.jobID != "" {
			return tab.jobID
		}
		return sprint("j%d", tab.n)
	}
	return sprint("s%d", tab.n)
}

// renderMainTabBar draws the full-width tab bar that appears below the
// input box when at least one subagent tab exists.
func (m tuiModel) renderMainTabBar() string {
	active := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("33"))
	inactive := lipgloss.NewStyle().Foreground(lipgloss.Color("240"))

	// Main tab: fixed tabMainW visual chars.
	mainLabel := " main   "
	var bar string
	if m.subCur == -1 {
		bar = active.Render(mainLabel)
	} else {
		bar = inactive.Render(mainLabel)
	}
	// Gap AFTER main tab so sub tab slot 0 starts at tabMainW+tabGap = 9,
	// matching subTabSlotStart(0) when no tabs are scrolled off.
	bar += strings.Repeat(" ", tabGap)

	// Window to the sub tabs that fit; show a "‹N" indicator for any older tabs
	// scrolled off the left so the newest (running) tab is always visible.
	start, count := m.visibleSubTabs()
	if start > 0 {
		more := ansi.Truncate(sprint("‹%d", start), tabMoreW-1, "")
		more += strings.Repeat(" ", tabMoreW-lipgloss.Width(more))
		bar += lipgloss.NewStyle().Foreground(lipgloss.Color("240")).Render(more)
	}

	// Sub tabs. Slot layout: " "(1) + dot(1) + " "(1) + label(L) + " "(1) + task(N) + " "(1) + "×"(1)
	// Fixed elements occupy: 1 + 1 + 1 + L + 1 + 1 + 1 = 6 + L cells.
	// For slot = tabSubW = 18: taskMax = tabSubW - (6 + L) = 12 - L.
	for slot := 0; slot < count; slot++ {
		i := start + slot
		tab := m.subTabs[i]
		dot := renderSubTabDot(tab, m.dotPhase)
		label := subTabDisplayLabel(tab)
		labelW := lipgloss.Width(label)
		taskMax := tabSubW - (6 + labelW)
		if taskMax < 1 {
			taskMax = 1
		}
		taskStr := ansi.Truncate(tab.task, taskMax, "…")
		// Pad task to taskMax so the × stays in a fixed column at slot width.
		taskStr = taskStr + strings.Repeat(" ", taskMax-lipgloss.Width(ansi.Strip(taskStr)))
		xStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("240"))

		var labelPart string
		if i == m.subCur {
			labelPart = active.Render(label)
		} else {
			labelPart = inactive.Render(label)
		}
		// Running tabs show a dim · instead of × — can't be closed mid-stream.
		// Finished and done tabs show × (the child has completed).
		var closeChar string
		if tab.done || tab.finished {
			closeChar = xStyle.Render("×")
		} else {
			closeChar = lipgloss.NewStyle().Foreground(lipgloss.Color("237")).Render("·")
		}
		cell := " " + dot + " " + labelPart + " " + taskStr + " " + closeChar
		// Ensure cell visual width is clamped/padded to tabSubW so alignment never drifts.
		cellW := lipgloss.Width(ansi.Strip(cell))
		if cellW < tabSubW {
			cell += strings.Repeat(" ", tabSubW-cellW)
		} else if cellW > tabSubW {
			cell = ansi.Truncate(cell, tabSubW, "")
		}
		bar += cell + strings.Repeat(" ", tabGap)
	}
	if rightHidden := len(m.subTabs) - (start + count); rightHidden > 0 {
		num := ansi.Truncate(sprint("%d", rightHidden), tabMoreW-2, "")
		more := num + "›"
		more += strings.Repeat(" ", tabMoreW-lipgloss.Width(more))
		bar += lipgloss.NewStyle().Foreground(lipgloss.Color("240")).Render(more)
	}
	bar = ansi.Truncate(bar, m.width, "")
	return lipgloss.NewStyle().Width(m.width).Render(bar)
}

// subTabModel returns the model display string for a subagent tab. The model
// is known at Start time (resolved from the endpoint view, including any
// /submodel override). Falls back to "…" when empty (edge case: Start
// didn't carry a model — e.g. constructed directly in a test).
func subTabModel(tab *subTab) string {
	if tab.model != "" {
		return tab.model
	}
	return "…"
}

// splashArt is the "wakil" wordmark in figlet 'standard' font (26 wide x 5 tall).
// Used by renderSplash.
var splashArt = []string{
	"               _    _ _ _ ",
	"__      ____ _| | _(_|_) |",
	"\\ \\ /\\ / / _` | |/ / | | |",
	" \\ V  V / (_| |   <| | | |",
	"  \\_/\\_/ \\__,_|_|\\_\\_|_|_|",
}

// startupHeaderPills holds structured facts extracted from routine startup
// notices so OutputModeSimple can display them as quiet row-0 header pills
// without losing the original iSys transcript line on Alt+V toggle.
type startupHeaderPills struct {
	agentsMD     bool
	memProposals int
	grantsCount  int
}

func (p *startupHeaderPills) merge(o startupHeaderPills) {
	if o.agentsMD {
		p.agentsMD = true
	}
	if o.memProposals > p.memProposals {
		p.memProposals = o.memProposals
	}
	if o.grantsCount > p.grantsCount {
		p.grantsCount = o.grantsCount
	}
}

// parseStartupNote extracts routine header pills from a startup notice.
// allRoutine is true only when every non-empty line matched a known routine
// notice, ensuring warnings/errors are never hidden in OutputModeSimple.
func parseStartupNote(note string) (pills startupHeaderPills, allRoutine bool) {
	lines := strings.Split(ansi.Strip(note), "\n")
	nonEmpty := 0
	routine := 0
	for _, raw := range lines {
		ln := strings.TrimSpace(raw)
		if ln == "" {
			continue
		}
		nonEmpty++
		lower := strings.ToLower(ln)
		if strings.Contains(lower, "warning") ||
			strings.Contains(lower, "error") ||
			strings.Contains(lower, "failed") ||
			strings.Contains(lower, "truncated") {
			continue
		}
		switch {
		case strings.Contains(lower, "agents.md loaded"):
			pills.agentsMD = true
			routine++
		case strings.Contains(lower, "memory:") && strings.Contains(lower, "proposal"):
			var n int
			if _, err := fmt.Sscanf(lower[strings.Index(lower, "memory:")+len("memory:"):], " %d", &n); err == nil && n >= 0 {
				pills.memProposals = n
				routine++
			}
		case strings.Contains(lower, "grants:") && strings.Contains(lower, "active"):
			var n int
			if _, err := fmt.Sscanf(lower[strings.Index(lower, "grants:")+len("grants:"):], " %d", &n); err == nil && n >= 0 {
				pills.grantsCount = n
				routine++
			}
		case strings.HasPrefix(lower, "destructive auto-approve:"):
			routine++
		}
	}
	return pills, nonEmpty > 0 && routine == nonEmpty
}

// renderHeaderBar renders the persistent 1-row top bar occupying row 0 of the
// conversation pane (replacing styleConvBorder's dropped top edge).
// While the splash is showing it returns a single blank row so row 0 height
// remains invariant at 1 and no duplicate wordmark appears.
// When the emoji feather (U+1FAB6) is rendered, a 1-column trailing safety
// margin is preserved so terminals that draw it 2 cells wide while runewidth
// reports 1 never soft-wrap row 0 onto a second line.
func (m tuiModel) renderHeaderBar() string {
	if m.splashShowing() {
		return ""
	}
	maxW := m.width
	if maxW < 1 {
		return ""
	}
	if m.emojiFeather && maxW > 1 {
		maxW--
	}

	mark := renderFeatherMark(m.emojiFeather)
	if !m.emojiFeather {
		mark = renderStatusIndicator(m.state, m.dotPhase, m.rotating || m.hasActiveJobTab())
	}
	ver := shortBuildVersion(buildinfo.ResolvedVersion())
	title := mark + " " + styleSand.Render("wakīl")
	if ver != "" {
		title += " " + dim2(ver)
	}

	parts := []string{title}
	if m.facade != nil {
		if cwd := shortCwdLabel(m.facade.Info().Cwd); cwd != "" {
			parts = append(parts, dim2(cwd))
		}
	}
	if m.startupPills.agentsMD {
		parts = append(parts, dim2("AGENTS.md"))
	}
	if m.startupPills.memProposals > 0 {
		parts = append(parts, dim2(sprint("%d mem", m.startupPills.memProposals)))
	}
	if m.startupPills.grantsCount > 0 {
		parts = append(parts, dim2(sprint("%d grants", m.startupPills.grantsCount)))
	}

	body := " " + strings.Join(parts, dim2(" · ")) + " "
	lead := styleHairline.Render("──")
	content := lead + body
	if w := lipgloss.Width(content); w > maxW {
		return ansi.Truncate(content, maxW, "")
	} else if rem := maxW - w; rem > 0 {
		content += styleHairline.Render(strings.Repeat("─", rem))
	}
	return content
}

// renderSplash produces the centered start-up splash for the conversation pane
// when no conversation has started yet: the embedded logo (see splash.go) at
// its fixed 44 x 20 size on truecolor terminals with room for it; narrower
// than that, the name "wakīl" as plain text; otherwise (no truecolor, or too
// short) the figlet "wakil" wordmark. There is no tagline.
func renderSplash(vpW, vpH int) string {
	art := pickSplashLogo(vpW, vpH, splashTruecolor())
	if art == "" && vpW < splashCols {
		// Too narrow for the logo: the name as plain text.
		art = styleSand.Render("wakīl")
	}
	if art == "" {
		accent := styleSand
		var artLines []string
		for _, row := range splashArt {
			var b strings.Builder
			for _, ch := range row {
				if ch != ' ' {
					b.WriteString(accent.Render(string(ch)))
				} else {
					b.WriteRune(' ')
				}
			}
			artLines = append(artLines, b.String())
		}
		art = strings.Join(artLines, "\n")
	}

	content := art

	// Center in the conversation pane.
	return lipgloss.Place(vpW, vpH,
		lipgloss.Center, lipgloss.Center,
		content,
	)
}

// convItemsFrom reconstructs the TUI conversation view from a stored transcript.
func convItemsFrom(conv []proxy.Message) []convItem {
	items := make([]convItem, 0, len(conv))
	for _, m := range conv {
		switch m.Role {
		case "user":
			items = append(items, convItem{kind: iUser, text: format.DerefStr(m.Content)})
		case "assistant":
			if strings.TrimSpace(format.DerefStr(m.Content)) != "" {
				items = append(items, convItem{kind: iAsst, text: format.DerefStr(m.Content)})
			}
		case "tool":
			items = append(items, convItem{kind: iSys, text: dim2("· " + m.Name + "\n" + format.Indent(format.Truncate(format.DerefStr(m.Content), 800)))})
		case "system":
			items = append(items, convItem{kind: iSys, text: dim2(format.DerefStr(m.Content))})
		}
	}
	return items
}
