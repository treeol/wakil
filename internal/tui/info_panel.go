package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/treeol/wakil/internal/core/sessionclient"
	"github.com/treeol/wakil/internal/proxy"
	"github.com/treeol/wakil/internal/tools"
)

// infoPanelModel holds the info EXPANSION's toggle state. There is no longer
// a separate panel region — the state only controls whether statusLines()
// appends the former-banner segments (proxy/exec/cwd/chat/mashūra/tools/
// costs/grounding/…) into the status zone above the input. It is a NAMED
// field on tuiModel (m.infoPanel), NOT embedded — its only field, active, is
// too generic to promote safely alongside the other embedded models
// (subTab.active, resumePicker.active, comp.active).
//
// active is mirrored to App.InfoPanelOpen (and persisted to repo-state) by the
// toggle path; the TUI is the source of truth during a session.
type infoPanelModel struct {
	active bool
}

// toggleInfoPanel flips the info expansion and reflows (the extra segments
// change statusRows(), so the conversation pane cedes/reclaims those rows).
// It mirrors the new state through the facade (wiring path) or the App
// control seam (legacy path), and persists it to repo-state so the
// expanded/collapsed state is remembered per session.
func (m tuiModel) toggleInfoPanel() tuiModel {
	m.infoPanel.active = !m.infoPanel.active
	m.facade.SetInfoPanelOpen(m.infoPanel.active)
	return m.reflow()
}

// infoExtraSegments renders the former banner / info-panel content as status
// segments, appended to the status flow only while the expansion is on. Each
// entry is one " · "-joinable segment (key dim, value bright — same palette
// as the old panel). Fields that duplicate the always-on status line (model,
// sub) are omitted; everything else is preserved here.
func (m tuiModel) infoExtraSegments() []string {
	if m.subCur >= 0 && m.subCur < len(m.subTabs) {
		return m.infoSubSegments(m.subTabs[m.subCur])
	}
	return m.infoMainSegments()
}

// singleLine collapses embedded line breaks so drawer rows stay strictly 1
// physical row tall regardless of raw cwd, workflow, or server labels.
func singleLine(s string) string {
	if !strings.ContainsAny(s, "\r\n") {
		return s
	}
	return strings.Join(strings.Fields(s), " ")
}

// infoDrawerLines renders the expanded Ctrl+O / F2 drawer in OutputModeSimple
// as aligned, warm-styled key-value rows strictly clamped to w columns.
// Rows: models, runtime, context, tools, and pricing (when present).
func (m tuiModel) infoDrawerLines(info sessionclient.InfoSnapshot, w int) []string {
	const labelW = 9 // fits "runtime  " / "context  " / "pricing  "
	labelStyle := styleUserText
	valStyle := lipgloss.NewStyle().Foreground(tokenPaper)
	sep := styleTextFaint.Render(" · ")
	row := func(label string, parts []string) string {
		if len(parts) == 0 {
			return ""
		}
		pad := labelW - len(label)
		if pad < 1 {
			pad = 1
		}
		line := labelStyle.Render(label) + strings.Repeat(" ", pad) + strings.Join(parts, sep)
		if w > 0 && lipgloss.Width(line) > w {
			return ansi.Truncate(line, w, "…")
		}
		return line
	}

	var (
		costRows       []proxy.CostRow
		billedTotal    float64
		estimatedTotal float64
		anyBilled      bool
		anyEstimated   bool
		costDetail     proxy.CategoryTotals
	)
	if info.Costs != nil {
		billedTotal, estimatedTotal, anyBilled, anyEstimated, costRows = info.Costs.SnapshotSplit()
		costDetail, _ = info.Costs.SnapshotDetail()
	}

	var rows []string

	// Row 1: models
	var models []string
	if info.EffectiveModel != "" {
		models = append(models, valStyle.Render(singleLine(info.EffectiveModel)))
	}
	if info.SubagentModel != "" && info.SubagentModel != info.EffectiveModel {
		models = append(models, dim2("sub ")+valStyle.Render(singleLine(info.SubagentModel)))
	}
	if info.ReaderModel != "" && (info.ReaderModel != info.EffectiveModel || info.ReaderEndpoint != "") {
		rm := singleLine(info.ReaderModel)
		if info.ReaderEndpoint != "" {
			rm = singleLine(info.ReaderEndpoint) + ":" + rm
		}
		models = append(models, dim2("reader ")+valStyle.Render(rm))
	}
	if info.WriterModel != "" {
		wm := singleLine(info.WriterModel)
		if info.WriterEndpoint != "" {
			wm = singleLine(info.WriterEndpoint) + ":" + wm
		}
		models = append(models, dim2("writer ")+valStyle.Render(wm))
	}
	if r := row("models", models); r != "" {
		rows = append(rows, r)
	}

	// Row 2: runtime
	var rt []string
	if h := hostOnly(info.BaseURL); h != "" {
		rt = append(rt, valStyle.Render(singleLine(h)))
	}
	if mode := execModeLabel(info.ExecMode); mode != "" {
		rt = append(rt, valStyle.Render(mode))
	}
	if cwd := shortenHomePath(singleLine(info.Cwd)); cwd != "" {
		rt = append(rt, dim2(cwd))
	}
	if id := formatShortID(info.ChatID); id != "" {
		rt = append(rt, dim2("chat ")+valStyle.Render(id))
	}
	if info.WorkflowLabel != "" {
		rt = append(rt, dim2("wf ")+styleState.Render(singleLine(info.WorkflowLabel)))
	}
	if info.OracleOn && info.OracleLabel != "" {
		rt = append(rt, dim2("mashūra ")+valStyle.Render(singleLine(info.OracleLabel)))
	}
	if r := row("runtime", rt); r != "" {
		rows = append(rows, r)
	}

	// Row 3: context
	lim := info.ContextLimit
	used, total := info.ContextUsed, lim.NCtx
	ctxText := fmt.Sprintf("%s / ?", formatCompactTokens(used, info.ContextExact))
	if total > 0 {
		pct := used * 100 / total
		ctxText = fmt.Sprintf("%d%% (%s/%s)", pct, formatCompactTokens(used, info.ContextExact), formatCompactTokens(total, true))
	}
	ctxParts := []string{
		valStyle.Render(ctxText),
		dim2(fmt.Sprintf("hist %d (%dk)", info.ConvLen, info.TranscriptSize/1000)),
	}
	if info.CtxMaxChars > 0 {
		ctxParts = append(ctxParts, dim2("maxctx ")+valStyle.Render(formatCompactChars(info.CtxMaxChars)))
	}
	if len(costRows) > 0 {
		if cacheLine := formatCacheStats(costRows); cacheLine != "" {
			ctxParts = append(ctxParts, dim2("cache ")+valStyle.Render(cacheLine))
		}
	}
	if r := row("context", ctxParts); r != "" {
		rows = append(rows, r)
	}

	// Row 4: tools (MCP and search tools)
	var tc []string
	for _, srv := range info.MCPServers {
		glyph := styleOK("✓")
		label := sprint("%d", srv.ToolN)
		if srv.Status == "failed" {
			glyph, label = styleErr("✗"), "failed"
		} else if srv.Status == "connecting" {
			glyph, label = styleState.Render("…"), "…"
		}
		tc = append(tc, glyph+" "+valStyle.Render(singleLine(srv.Name))+" "+dim2(label))
	}
	if info.SearXngURL != "" {
		tc = append(tc, styleOK("✓")+" "+valStyle.Render("searxng")+" "+dim2(sprint("%d", len(info.SearxngTools))))
	}
	if r := row("tools", tc); r != "" {
		rows = append(rows, r)
	}

	// Row 5: pricing (billed, est, unpriced, breakdown per endpoint/source, grounding)
	var pc []string
	if anyBilled {
		cell := dim2("—")
		if billedTotal > 0 {
			cell = styleOK(proxy.FmtUSDSplit(billedTotal))
		}
		pc = append(pc, dim2("billed ")+cell)
	}
	if anyEstimated && estimatedTotal > 0 {
		pc = append(pc, dim2("est ")+styleState.Render(proxy.FmtUSDCompact(estimatedTotal)))
	}
	if costDetail.Unpriced > 0 {
		pc = append(pc, dim2("unpriced ")+styleState.Render(fmt.Sprintf("%d", costDetail.Unpriced)))
	}
	for _, r := range costRows {
		glyph := dim2("○")
		if r.Confidence == proxy.ConfExact {
			glyph = styleOK("●")
		} else if r.Confidence == proxy.ConfModeled {
			glyph = styleState.Render("○")
		}
		displayName := shortSourceName(singleLine(r.Source))
		name := valStyle.Render(displayName)
		costSeg := dim2("—")
		if r.Priced {
			costSeg = valStyle.Render(proxy.CostCell(r))
		}
		pc = append(pc, glyph+" "+name+" "+costSeg+dim2(fmt.Sprintf("·%d", r.Calls)))
	}
	if len(pc) > 0 && len(info.Grounding) > 0 {
		pc = append(pc, dim2("grounded ")+valStyle.Render(fmt.Sprintf("%d", len(info.Grounding))))
	}
	if r := row("pricing", pc); r != "" {
		rows = append(rows, r)
	}

	return rows
}

func formatCompactTokens(n int, exact bool) string {
	var s string
	switch {
	case n >= 1000000:
		s = fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1000:
		s = fmt.Sprintf("%dk", n/1000)
	default:
		s = fmt.Sprintf("%d", n)
	}
	if !exact {
		s = "~" + s
	}
	return s
}

func formatCompactChars(n int) string {
	switch {
	case n >= 1000000:
		return fmt.Sprintf("%.1fM chars", float64(n)/1e6)
	case n >= 1000:
		return fmt.Sprintf("%dk chars", n/1000)
	default:
		return fmt.Sprintf("%d chars", n)
	}
}

// kv is one label:value pair; kvg renders it as a dim-key/bright-value segment.
type kv struct{ k, v string }

// execModeLabel reduces an Executor.Describe() string to "direct" or "docker".
func execModeLabel(describe string) string {
	if strings.HasPrefix(describe, "direct") {
		return "direct"
	}
	if strings.HasPrefix(describe, "hisn") {
		return "hisn"
	}
	return "docker"
}

func kvg(p kv) string {
	return lipgloss.NewStyle().Foreground(lipgloss.Color("240")).Render(p.k) + " " +
		lipgloss.NewStyle().Foreground(lipgloss.Color("252")).Render(p.v)
}

// infoMainSegments gathers the main-session expansion segments from the
// facade's InfoSnapshot (m4b — no App reads).
func (m tuiModel) infoMainSegments() []string {
	info := m.facade.Info()
	mode := execModeLabel(info.ExecMode)
	imgVal := info.Image
	if i := strings.LastIndex(imgVal, "/"); i >= 0 {
		imgVal = imgVal[i+1:]
	}

	var segs []string
	segs = append(segs, kvg(kv{"proxy", hostOnly(info.BaseURL)}), kvg(kv{"exec", mode}))
	if mode == "docker" {
		segs = append(segs, kvg(kv{"img", imgVal}))
	}
	// The prompt source used to be a startup banner line; only shown when a
	// file path was configured — the built-in fallback note is noise.
	if note := info.PromptNote; !strings.Contains(note, "built-in fallback") {
		if i := strings.Index(note, ": "); i >= 0 {
			segs = append(segs, kvg(kv{"prompt", note[i+2:]}))
		}
	}
	segs = append(segs, kvg(kv{"cwd", info.Cwd}), kvg(kv{"chat", formatShortID(info.ChatID)}))
	if info.WorkflowLabel != "" {
		segs = append(segs, kvg(kv{"wf", info.WorkflowLabel}))
	}
	if info.CtxMaxChars > 0 {
		segs = append(segs, kvg(kv{"maxctx", formatCompactChars(info.CtxMaxChars)}))
	}
	if info.OracleOn {
		segs = append(segs, kvg(kv{"mashūra", info.OracleLabel}))
	}
	segs = append(segs, m.infoToolsSegments()...)
	segs = append(segs, m.costSegments()...)
	segs = append(segs, m.infoGroundingSegments()...)
	return segs
}

// infoSubSegments gathers the active subagent's expansion segments. The
// subagent tab's own fields (status/model/cost/files/backend) are TUI-local
// (populated from events); proxy/cwd come from Info().
func (m tuiModel) infoSubSegments(tab *subTab) []string {
	statusStr := "running…"
	if tab.done {
		statusStr = "done ✓"
	} else if tab.finished {
		ts := ""
		if !tab.finishedAt.IsZero() {
			ts = " " + tab.finishedAt.Format("15:04:05")
		}
		statusStr = "✓ finished" + ts
		if label := finishedStatusLabel(tab.finStatus); label != "" {
			statusStr = label + ts
		}
	}

	info := m.facade.Info()
	segs := []string{
		kvg(kv{"status", statusStr}),
		kvg(kv{"proxy", hostOnly(info.BaseURL)}),
		kvg(kv{"model", subTabModel(tab)}),
		// Subagents use the parent's executor kind (worktree children wrap
		// the same Docker/direct backend), so mirror the main tab's mode.
		kvg(kv{"exec", execModeLabel(info.ExecMode)}),
		kvg(kv{"cwd", info.Cwd}),
		kvg(kv{"chat", formatShortID(tab.chatID)}),
	}
	subBackend := tab.usedBackend
	if subBackend == "" {
		subBackend = tab.backend
	}
	if subBackend != "" {
		isDefault := subBackend == info.ConfigBackend
		isOverridden := tab.backend != "" && tab.usedBackend != "" && tab.backend != tab.usedBackend
		if !isDefault || isOverridden {
			label := subBackend
			if isOverridden {
				label += "!"
			}
			segs = append(segs, kvg(kv{"backend", label}))
		}
	}
	if tab.done && tab.costUSD > 0 {
		segs = append(segs, kvg(kv{"cost", proxy.FmtUSDCompact(tab.costUSD)}))
	} else if tab.finished && !tab.done && tab.finCostUSD > 0 {
		segs = append(segs, kvg(kv{"cost", proxy.FmtUSDCompact(tab.finCostUSD)}))
	}
	if tab.done && len(tab.filesChanged) > 0 {
		segs = append(segs, kvg(kv{"files", sprint("%d changed", len(tab.filesChanged))}))
	} else if tab.finished && !tab.done && tab.finFilesN > 0 {
		segs = append(segs, kvg(kv{"files", sprint("%d changed", tab.finFilesN)}))
	}
	segs = append(segs, m.infoToolsSegments()...)
	segs = append(segs, subToolListSegment(tab))
	segs = append(segs, m.infoGroundingSegments()...)
	return segs
}

// subToolListSegment renders the subagent's tool list (by capability tier) as
// one segment. Discovery/edit tiers use a hardcoded list (byte-identical
// across dispatches); the tools tier uses the dynamic list passed via
// SubagentStartMsg.ToolNames.
func subToolListSegment(tab *subTab) string {
	var names []string
	if len(tab.toolNames) > 0 {
		names = append(names, tab.toolNames...)
	} else {
		names = []string{"read_file", "read_file_full", "search_files", "find_files", "list_dir"}
		if tab.capability == tools.CapabilityEdit {
			names = append(names, "write_file", "edit_file", "delete_file", "move_file")
		}
	}
	return kvg(kv{"tools", strings.Join(names, " ")})
}

// infoToolsSegments renders the MCP/searxng tool status as one segment,
// from InfoSnapshot (MCPServers + SearxngTools).
func (m tuiModel) infoToolsSegments() []string {
	info := m.facade.Info()
	var parts []string
	for _, srv := range info.MCPServers {
		icon := "✓"
		label := sprint("%d", srv.ToolN)
		if srv.Status == "failed" {
			icon, label = "✗", "failed"
		} else if srv.Status == "connecting" {
			icon, label = "…", "…"
		}
		parts = append(parts, icon+" "+srv.Name+" "+label)
	}
	if info.SearXngURL != "" {
		parts = append(parts, "✓ searxng "+sprint("%d", len(info.SearxngTools)))
	}
	if len(parts) == 0 {
		return nil
	}
	return []string{kvg(kv{"tools", strings.Join(parts, "  ")})}
}

// infoGroundingSegments renders the grounding list as one segment (was the
// "grounded on" block), from InfoSnapshot.Grounding.
func (m tuiModel) infoGroundingSegments() []string {
	dim := lipgloss.NewStyle().Foreground(lipgloss.Color("240"))
	grounding := m.facade.Info().Grounding
	if len(grounding) == 0 {
		return []string{dim.Render("grounded on —")}
	}
	var entries []string
	for _, e := range grounding {
		entries = append(entries, groundingTypeTag(e.Type)+" "+e.Label)
	}
	return []string{dim.Render("grounded on ") + strings.Join(entries, dim.Render("  ·  "))}
}

// costSegments renders the costs block as segments: a "costs" label, the
// billed/est subtotals, and one segment per source. Returns nil when no costs
// have been recorded. The tracker pointer comes from Info()/Snapshot() (the
// same synchronized object the App held).
func (m tuiModel) costSegments() []string {
	costs := m.facade.Info().Costs
	if costs == nil {
		return nil
	}
	billedTotal, estimatedTotal, anyBilled, anyEstimated, rows := costs.SnapshotSplit()
	if len(rows) == 0 {
		return nil
	}
	dimStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("240"))
	segs := []string{dimStyle.Render("costs")}
	if anyBilled {
		segs = append(segs, billedCell(billedTotal))
	}
	if anyEstimated {
		cell, color := "—", "240"
		if estimatedTotal > 0 {
			cell = proxy.FmtUSDCompact(estimatedTotal)
			color = "214"
		}
		segs = append(segs, dimStyle.Render("est")+" "+lipgloss.NewStyle().Foreground(lipgloss.Color(color)).Render(cell))
	}
	// B6: per-category split (main / subagents / mashura / aux) from
	// SnapshotDetail, rendered as one combined segment when any category
	// has priced spend.
	ct, _ := costs.SnapshotDetail()
	if ct.Total > 0 {
		valStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("252"))
		split := dimStyle.Render("split") + " " +
			dimStyle.Render("main") + " " + valStyle.Render(proxy.FmtUSDSplit(ct.Main))
		if ct.Reader > 0 {
			split += " · " + dimStyle.Render("reader") + " " + valStyle.Render(proxy.FmtUSDSplit(ct.Reader))
		}
		if ct.Writer > 0 {
			split += " · " + dimStyle.Render("writer") + " " + valStyle.Render(proxy.FmtUSDSplit(ct.Writer))
		}
		split += " · " +
			dimStyle.Render("sub") + " " + valStyle.Render(proxy.FmtUSDSplit(ct.Subagent)) + " · " +
			dimStyle.Render("mash") + " " + valStyle.Render(proxy.FmtUSDSplit(ct.Mashura)) + " · " +
			dimStyle.Render("aux") + " " + valStyle.Render(proxy.FmtUSDSplit(ct.Aux))
		segs = append(segs, split)
	}
	// Unpriced calls are shown as a count, never folded into a dollar figure:
	// a call with no cost and no price entry must not read as free.
	if ct.Unpriced > 0 {
		segs = append(segs, dimStyle.Render("unpriced")+" "+
			lipgloss.NewStyle().Foreground(lipgloss.Color("214")).Render(fmt.Sprintf("%d", ct.Unpriced)))
	}
	for _, r := range rows {
		glyph, color := proxy.CostGlyphStyle(r.Confidence)
		g := lipgloss.NewStyle().Foreground(lipgloss.Color(color)).Render(glyph)
		displayName := shortSourceName(r.Source)
		name := lipgloss.NewStyle().Foreground(lipgloss.Color("252")).Render(displayName)
		costColor := "252"
		if !r.Priced {
			costColor = "240"
		}
		costSeg := lipgloss.NewStyle().Foreground(lipgloss.Color(costColor)).Render(proxy.CostCell(r))
		segs = append(segs, g+" "+name+" "+costSeg+dimStyle.Render(sprint("·%d", r.Calls)))
	}
	// Cache-hit ratio: when the backend reports cached tokens,
	// show the session-wide ratio so users can see whether the prompt-cache
	// prefix is actually hitting.
	cacheLine := formatCacheStats(rows)
	if cacheLine != "" {
		segs = append(segs, dimStyle.Render("cache")+" "+cacheLine)
	}
	return segs
}

// billedCell renders the "billed" subtotal segment: a dim key and a value that
// is green when a real billed total exists, dim "—" when billed sources are
// present but contribute no priced total.
func billedCell(billedTotal float64) string {
	cell, color := "—", "240"
	if billedTotal > 0 {
		cell = proxy.FmtUSDSplit(billedTotal)
		color = "2"
	}
	dimStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("240"))
	return dimStyle.Render("billed") + " " + lipgloss.NewStyle().Foreground(lipgloss.Color(color)).Render(cell)
}

// billedSegmentFromInfo returns the always-on "billed $X" status segment — the
// real billed spend — from the pre-fetched InfoSnapshot, or "" when no billed
// source has been recorded. It is rendered in the COLLAPSED status line (the
// fixed group that never scrolls away), so the actual billed cost is visible
// without opening the info expansion. When the expansion is on, the full cost
// block (costSegments) carries it instead, so the segment is not duplicated.
func billedSegmentFromInfo(info sessionclient.InfoSnapshot) string {
	costs := info.Costs
	if costs == nil {
		return ""
	}
	ct, _ := costs.SnapshotDetail()
	if ct.Billed <= 0 && ct.Total <= 0 && ct.Provider <= 0 {
		_, _, anyBilled, _, _ := costs.SnapshotSplit()
		if !anyBilled {
			return ""
		}
		return billedCell(0)
	}
	if ct.Billed > 0 {
		return billedCell(ct.Billed)
	}
	// No exact/confidence-billed rows but priced provider/estimated spend:
	// fall back to the total so the paid figure is still visible.
	_, _, anyBilled, _, _ := costs.SnapshotSplit()
	if !anyBilled {
		return ""
	}
	return billedCell(ct.Total)
}

// shortSourceName derives a compact ≤9 visual-char display label for a source
// key. Per-backend inference keys ("inference·<backend>") and per-model mashura
// keys ("mashura·<model>") are abbreviated so they fit the narrow column.
func shortSourceName(s string) string {
	if strings.HasPrefix(s, proxy.CostSourceInfPrefix) {
		tail := s[len(proxy.CostSourceInfPrefix):]
		if i := strings.IndexByte(tail, '/'); i >= 0 {
			tail = tail[:i]
		}
		return ansiTruncate("inf·"+tail, 9)
	}
	if strings.HasPrefix(s, proxy.CostSourceMashuraPrefix) {
		model := s[len(proxy.CostSourceMashuraPrefix):]
		if i := strings.IndexByte(model, ':'); i >= 0 {
			model = model[i+1:]
		}
		if i := strings.LastIndexByte(model, '/'); i >= 0 {
			model = model[i+1:]
		}
		model = strings.TrimPrefix(model, "claude-")
		return ansiTruncate("m·"+model, 9)
	}
	return ansiTruncate(s, 9)
}

// ansiTruncate trims s to n display columns with an ellipsis tail.
func ansiTruncate(s string, n int) string {
	if lipgloss.Width(s) <= n {
		return s
	}
	return truncateForDisplay(s, n)
}

// groundingTypeTag returns the short bracketed tag shown before a grounding
// entry label. Unknown types fall back to the raw type string.
func groundingTypeTag(t string) string {
	switch t {
	case "corpus":
		return "[ilm]"
	case "zdb":
		return "[zdb]"
	case "learned":
		return "[lrn]"
	case "memory":
		return "[mem]"
	case "web":
		return "[web]"
	case "oracle":
		return "[orc]"
	default:
		return "[" + t + "]"
	}
}

func hostOnly(url string) string {
	s := strings.TrimPrefix(url, "http://")
	s = strings.TrimPrefix(s, "https://")
	return s
}

// formatCacheStats computes the session-wide cache-hit ratio from cost rows.
// Returns "" when no backend has reported cached tokens (CachedTok == 0 for
// all rows), so the cache line is omitted entirely for backends that don't
// report cache stats.
//
// The denominator is ALL session InputTok (not just rows with CachedTok > 0),
// so cache misses (first turn, post-invalidation) correctly lower the ratio.
// This is a session-wide metric across all sources — see .
func formatCacheStats(rows []proxy.CostRow) string {
	var totalCached, totalInput int64
	for _, r := range rows {
		totalCached += r.CachedTok
		totalInput += r.InputTok
	}
	// No cached tokens reported at all → omit the line.
	if totalCached == 0 {
		return ""
	}
	// No input tokens at all → can't compute ratio.
	if totalInput <= 0 {
		return ""
	}
	ratio := float64(totalCached) / float64(totalInput)
	return sprint("%.1f%%", ratio*100)
}

// finishedStatusLabel renders the live child-completion status. The agent
// encodes it as "<word>[ files <read>/<listed>]" in the finished-status field
// (see agent.subagentFinishedStatus): <word> is ok/incomplete/failed/declined
// or the harness words partial / rejected / refused. "" means "no extra
// information" — the caller keeps the plain "✓ finished" label.
func finishedStatusLabel(status string) string {
	word, files, _ := strings.Cut(status, " files ")
	var label string
	switch word {
	case "partial":
		label = "◐ partial"
	case "rejected":
		label = "✗ rejected"
	case "refused":
		label = "✗ refused"
	case "", "ok":
		if files == "" {
			return ""
		}
		label = "✓ finished"
	default:
		if files == "" {
			return ""
		}
		label = word
	}
	if files != "" {
		label += " · files " + files
	}
	return label
}
