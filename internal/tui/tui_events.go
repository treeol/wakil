package tui

// tui_events.go: the wiring-path event switch (chunk 7b3 m4b).
//
// On the wiring path the TUI receives event.Event values from the facade's
// event pump (delivered via tea.Program.Send) instead of agent messages.
// This switch maps each event kind to the same TUI state mutations the old
// handleAgentMsg performed for the corresponding agent message, per the
// D2 mapping in the m4b design. The old switch stays live for the legacy
// (App-driven) path until m4c flips the bootstrap; the two never both run —
// a model is either facade-backed (events) or App-backed (agent msgs).
//
// Session guard: every event carries its SessionID; the model caches the
// current facade's session ID and DROPS events from any other session (a
// stale pump delivery racing a rotation). The cached ID is refreshed on
// rotationMsg, before the new pump starts (op-32 review: events processed
// before the swap must not mutate view state).

import (
	"strings"
	"time"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/core/event"
	"github.com/treeol/wakil/internal/core/sessionclient"

	"github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

// sessionclientRepoState aliases the neutral repo-state mutator type for the
// SaveRepoState callback below (the facade's own type name is a mouthful).
type sessionclientRepoState = sessionclient.RepoStateMutator

// handleEventMsg handles one domain event on the wiring path. Local wiring
// messages (commandResultMsg, rotationMsg, etc.) and domain events (event.Event)
// are processed here. Domain events that are consumed (handled, rotation guard,
// session guard) return early — Update does not forward them to the
// textarea/viewport. Unmatched messages fall through to Update's trailing
// forward, which is harmless (textarea/viewport ignore unknown types).
func (m tuiModel) handleEventMsg(msg tea.Msg, cmds []tea.Cmd) (tuiModel, []tea.Cmd, bool) {
	// Local wiring-path messages first (not event.Event values).
	switch lm := msg.(type) {
	case commandResultMsg:
		return m.applyCommandResult(lm.result, cmds)
	case rotationMsg:
		return m.applyRotation(lm, cmds)
	case resumePickerRefreshMsg:
		return m.applyResumeRefresh(lm), cmds, true
	case deferredStartupDoneMsg:
		// The post-prompt provider probes / hisn reconcile finished. Force a
		// repaint so the status line shows the resolved model/context info, and
		// record any startup note the deferred work composed (it could not go
		// through ConsumeStartupNote — the TUI consumed that at Init, before
		// this work ran). While the splash is still up, the note stays queued
		// behind it until the user's first keystroke.
		m.deferredPending = false
		if lm.note != "" {
			pills, allRoutine := parseStartupNote(lm.note)
			m.startupPills.merge(pills)
			m.addStartupItem(dim2(lm.note), allRoutine)
		}
		m = m.reflow()
		return m, cmds, true

	case startupNoteMsg:
		pills, allRoutine := parseStartupNote(lm.text)
		m.startupPills.merge(pills)
		// While the splash is showing (no conversation yet), suppress
		// the startup note item — the info is already available in the
		// status line / info panel. This keeps the splash visible until
		// the user types.
		if m.items != nil && len(*m.items) == 0 && !m.hadTurn {
			return m, cmds, true
		}
		m.addStartupItem(dim2(lm.text), allRoutine)
		return m, cmds, true
	case teaErrorMsg:
		m.addItem(iSys, styleErr("subscription error: "+lm.err.Error()))
		return m, cmds, true
	case streamPaceTickMsg:
		chunk, next := m.pacer.acceptTick(lm.seq)
		if chunk != "" {
			m.streaming.WriteString(chunk)
			m.refreshViewport()
		}
		if next != nil {
			cmds = append(cmds, next)
		}
		return m, cmds, true
	case dotTickMsg:
		// Discard stale ticks from a prior turn/generation so they cannot
		// clear dotArmed for a newly armed chain or spawn duplicate tick loops.
		// If the model had dotTickGen uninitialized (0), normalize it to 1.
		if m.dotTickGen == 0 {
			m.dotTickGen = 1
		}
		if lm.gen != m.dotTickGen {
			return m, cmds, true
		}
		// Clear dotArmed BEFORE deciding whether to re-arm. Previously
		// dotArmed stayed true across busy ticks, so the first tick after turn
		// start killed the chain permanently.
		m.dotArmed = false
		if m.shouldAnimateNib() {
			m.dotPhase = (m.dotPhase + 1) % dotPhaseModulus
			if m.brailleGrid == 0 {
				m.brailleGrid = defaultBrailleGrid()
			}
			if m.braillePRNG == 0 {
				m.braillePRNG = 0x2545F4914F6CDD1D
			}
			m.brailleGrid = stepBrailleGrid(m.brailleGrid, &m.braillePRNG)
			currentHue := actionHueFor(m.currentStatusWord(), m.state, m.rotating)
			stepBrailleCapsule(&m.brailleCapsule, &m.braillePRNG, currentHue, m.tps)
			var dotCmd tea.Cmd
			m, dotCmd = m.startDotTickIfUnarmed()
			if dotCmd != nil {
				cmds = append(cmds, dotCmd)
			}
			// The dot tick fires every 200ms while busy. Server-side state
			// (context usage, latency, backend) may have changed since the
			// last reflow, shifting segment widths and potentially flipping
			// the status zone between 1 and 2 rows. Check and reflow so the
			// viewport height stays in sync with the rendered status zone.
			before := m.effectiveStatusRows()
			m = m.reflowIfStatusHeightChanged(before)
		}
		return m, cmds, true
	case resizeReflowMsg:
		// Deferred width-change re-wrap (Part B1): performs the
		// full prefix re-render once, 50 ms after the last resize
		// in a burst. Stale ticks (superseded seq, or flag already
		// cleared) are no-ops, as is a tick whose prefix an early
		// refresh already rebuilt at the current width.
		if !m.resizePending || lm.seq != m.resizeSeq {
			return m, cmds, true
		}
		m.resizePending = false
		if m.prefixW != m.vp.Width {
			m.prefixDirty = true
			m.refreshViewport()
		}
		return m, cmds, true
	case refreshTickMsg:
		// Deferred viewport refresh (throttled streaming deltas). Reject
		// stale ticks from a prior turn (seq mismatch). If dirty, render
		// now; otherwise the tick is a no-op (a direct refreshViewport
		// already rendered). Clear refreshArmed so the next delta can arm
		// a fresh tick.
		if lm.seq != m.refreshSeq {
			return m, cmds, true // stale tick — discard without touching flags
		}
		m.refreshArmed = false
		if m.refreshDirty {
			m.refreshViewport()
		}
		m.flushDirtySubTabs()
		return m, cmds, true
	case armTickMsg:
		// Clear the arm only if this tick belongs to the current arm and the
		// deadline has actually passed.
		if lm.seq == m.armSeq && !m.armUntil.IsZero() && !time.Now().Before(m.armUntil) {
			before := m.effectiveStatusRows()
			m.clearArm()
			m = m.reflowIfStatusHeightChanged(before)
		}
		return m, cmds, true
	case pasteIdleTickMsg:
		// Catch-all binary-paste scanner: 400ms after the last keystroke,
		// check the FULL textarea content for mangled image data — whatever
		// path the paste arrived through. Re-arms itself while text remains.
		m.pasteIdleScanArmed = false
		if m.pasteReadInFlight || m.ta.Value() == "" {
			return m, cmds, true
		}
		if idx := binaryPasteStart(m.ta.Value()); idx >= 0 {
			all := []rune(m.ta.Value())
			keep := strings.TrimRight(string(all[:idx]), " ")
			m.pasteCutStash = string(all[idx:]) // restored if clipboard read fails
			m.ta.SetValue(keep)
			m.ta.CursorEnd()
			m.pasteReadInFlight = true
			m.pasteReadInFlightDeadline = time.Now().Add(pasteReadInFlightTimeout)
			m.pasteSuppressUntil = time.Now().Add(pasteSuppressWindow)
			m.comp = computeCompletion(m.ta, m.compSources(), m.fetchSessionShortIDs)
			m.addItem(iSys, dim2("· binary paste detected: reading image from clipboard…"))
			m.refreshViewport()
			m = m.reflow()
			return m, append(cmds, readClipboardCmd()), true
		}
		return m, cmds, true
	case pasteBurstTickMsg:
		// Collapse a fragmented paste burst into a placeholder, but only if
		// this tick belongs to the current burst, the burst has actually gone
		// quiet, and the accumulated text meets the collapse threshold.
		if lm.seq != m.pasteBurstSeq {
			return m, cmds, true
		}
		if !m.pasteBurstLast.IsZero() && time.Since(m.pasteBurstLast) < pasteBurstGap {
			// Still receiving events (stale tick fired early) — re-arm.
			cmds = append(cmds, tea.Tick(pasteBurstGap, func(time.Time) tea.Msg {
				return pasteBurstTickMsg{seq: m.pasteBurstSeq}
			}))
			return m, cmds, true
		}
		// Burst is over. Before finalizing/collapsing, run the binary-image
		// detector over the burst content — including anything already stashed
		// by the eager collapse. An image paste whose mangled bytes contain no
		// NULs and no recognizable chunk train slips past the per-key scan
		// (symbol ratio alone doesn't confirm) and would otherwise sit in the
		// stash until Enter re-ran the detector — the "must press Enter to get
		// the image chip" failure. Cutting here costs a false positive only a
		// visible note: the stash is restored if the clipboard has no image.
		{
			all := []rune(m.ta.Value())
			text := ""
			cutRune := 0
			if m.pasteBurstPh != "" {
				text = m.pasteStash[m.pasteBurstPh]
				cutRune = m.pasteBurstStart
			} else if m.pasteBurstStart >= 0 && m.pasteBurstStart <= len(all) {
				text = string(all[m.pasteBurstStart:])
				cutRune = m.pasteBurstStart
			}
			if text != "" {
				idx := binaryPasteStart(text)
				if idx < 0 {
					// Signature-less garbage: a burst that is long, dense in
					// symbols, and starved of spaces is mangled binary data
					// even without a recognizable format signature (e.g. a
					// JPEG whose "JFIF" remnant was stripped). Hand-typed
					// prose never reaches this density inside a burst.
					if tr := []rune(text); len(tr) >= binaryTailMinRunes &&
						symbolRatio(tr) >= binaryTailSymbolRatio &&
						spaceRatio(tr) <= binaryTailMaxSpaceRatio {
						idx = 0
					}
				}
				if idx >= 0 {
					keep := strings.TrimRight(string(all[:cutRune])+string([]rune(text)[:idx]), " ")
					m.pasteCutStash = string([]rune(text)[idx:])
					if m.pasteBurstPh != "" {
						delete(m.pasteStash, m.pasteBurstPh)
					}
					m.ta.SetValue(keep)
					m.ta.CursorEnd()
					m.pasteBurstRunes = 0
					m.pasteBurstPh = ""
					m.pasteBurstSeq++
					m.pasteSuppressUntil = time.Now().Add(pasteSuppressWindow)
					m.pasteReadInFlight = true
					m.pasteReadInFlightDeadline = time.Now().Add(pasteReadInFlightTimeout)
					m.comp = computeCompletion(m.ta, m.compSources(), m.fetchSessionShortIDs)
					m.addItem(iSys, dim2("· binary paste detected: reading image from clipboard…"))
					m.refreshViewport()
					return m, append(cmds, readClipboardCmd()), true
				}
			}
		}
		// Burst is over. If it was already collapsed eagerly, just finalize
		// (reset burst counters; the placeholder stays). Otherwise collapse
		// now if the threshold is met.
		if m.pasteBurstPh != "" {
			m.pasteBurstRunes = 0
			m.pasteBurstPh = ""
			m.comp = computeCompletion(m.ta, m.compSources(), m.fetchSessionShortIDs)
			m = m.reflow()
			return m, cmds, true
		}
		if m.pasteBurstRunes < pasteBurstMinRunes {
			m.pasteBurstRunes = 0
			return m, cmds, true
		}
		all := []rune(m.ta.Value())
		if m.pasteBurstStart < 0 || m.pasteBurstStart > len(all) {
			m.pasteBurstRunes = 0
			return m, cmds, true
		}
		burst := string(all[m.pasteBurstStart:])
		if !shouldCollapsePaste(burst) || containsBinary([]rune(burst)) {
			m.pasteBurstRunes = 0
			return m, cmds, true
		}
		if m.pasteStash == nil {
			m.pasteStash = make(map[string]string)
		}
		placeholder := makePastePlaceholder(burst)
		m.pasteStash[placeholder] = burst
		m.ta.SetValue(string(all[:m.pasteBurstStart]) + placeholder + " ")
		m.ta.CursorEnd()
		m.pasteBurstRunes = 0
		m.comp = computeCompletion(m.ta, m.compSources(), m.fetchSessionShortIDs)
		m = m.reflow()
		return m, cmds, true
	case subTabCloseMsg:
		focusN := 0
		if m.subCur >= 0 && m.subCur < len(m.subTabs) {
			focusN = m.subTabs[m.subCur].n
		}
		oldLen := len(m.subTabs)
		removed := false
		for i, t := range m.subTabs {
			match := (lm.ChatID != "" && t.kind == subTabSubagent && t.chatID == lm.ChatID) ||
				(lm.OpID != "" && t.kind == subTabAsyncJob && t.opID == lm.OpID)
			if match && t.done {
				if t.n == focusN {
					// Auto-close courtesy rule: if the user is actively viewing this
					// completed tab, do not yank it away. Re-arm the auto-close timer.
					cmds = append(cmds, tea.Tick(subTabAutoCloseDelay, func(time.Time) tea.Msg {
						return lm
					}))
					break
				}
				m.subTabs = append(m.subTabs[:i], m.subTabs[i+1:]...)
				removed = true
				break
			}
		}
		if removed {
			m.subCur = tabIndexByN(m.subTabs, focusN)
			if oldLen > 0 && len(m.subTabs) == 0 {
				m = m.reflow()
			}
		}
		return m, cmds, true
	case copiedMsg:
		before := m.effectiveStatusRows()
		// Drop stale results: an older, slower copy command finishing after a
		// newer one must not overwrite the newer copy's status. (It cannot
		// un-write an older native clipboard write — only its status.)
		if lm.id != 0 {
			if lm.id < m.lastCopyID {
				return m, cmds, true
			}
			m.lastCopyID = lm.id
		}
		switch lm.outcome {
		case copyFailed:
			m.flash = sprint("copy failed: %s", lm.detail)
			m.clearPendingEscape()
		case copySentUnverified:
			// Bytes queued for the renderer — NOT verified as delivered, and
			// the clipboard is NOT verified as changed. "queued", not "copied".
			if lm.detail != "" {
				if lm.label != "" {
					m.flash = sprint("queued %s (%d chars via OSC 52, %s) — unverified; if paste is empty, enable terminal/tmux clipboard", lm.label, lm.n, lm.detail)
				} else {
					m.flash = sprint("queued %d chars via OSC 52 (%s) — unverified; if paste is empty, enable terminal/tmux clipboard", lm.n, lm.detail)
				}
			} else if lm.label != "" {
				m.flash = sprint("queued %s (%d chars via OSC 52) — unverified; if paste is empty, enable terminal/tmux clipboard", lm.label, lm.n)
			} else {
				m.flash = sprint("queued %d chars via OSC 52 — unverified; if paste is empty, enable terminal/tmux clipboard", lm.n)
			}
			m.setPendingEscape(lm.escape)
		default: // copyOK
			if lm.label != "" {
				m.flash = sprint("copied %s (%d chars ✓ via %s)", lm.label, lm.n, lm.detail)
			} else {
				m.flash = sprint("copied %d chars ✓ via %s", lm.n, lm.detail)
			}
			// A native success supersedes any previously queued OSC 52
			// payload — clear it so a later redraw can't retransmit the old
			// clipboard contents (stale-retransmission guard).
			m.clearPendingEscape()
		}
		m = m.reflowIfStatusHeightChanged(before)
		return m, cmds, true
	case bgJobStoppedMsg:
		before := m.effectiveStatusRows()
		if lm.err != nil {
			m.flash = sprint("failed to stop %s: %v", lm.jobID, lm.err)
		} else {
			m.flash = sprint("stopped %s", lm.jobID)
		}
		for _, t := range m.subTabs {
			if t.kind == subTabAsyncJob && t.jobID == lm.jobID {
				flushSubTab(t)
				break
			}
		}
		m = m.reflowIfStatusHeightChanged(before)
		return m, cmds, true
	case clipboardImageMsg:
		// A clipboard read completed (paste-detection or /image clipboard).
		m.pasteReadInFlight = false
		m.pasteReadInFlightDeadline = time.Time{}
		if lm.Err != "" {
			if m.pasteCutStash != "" {
				// Drain the paste tail before restoring: fragments may still
				// be arriving (slow terminal, read failed fast). Restore
				// happens in restorePasteStashMsg after the tail settles;
				// the suppression window stays armed in the meantime.
				m.pasteRestoreArmed = true
				m.pasteSuppressUntil = time.Now().Add(pasteSuppressWindow)
				m.addItem(iSys, dim2("· no image on clipboard — restoring the pasted text…"))
				cmds = append(cmds, tea.Tick(pasteSuppressWindow*2, func(time.Time) tea.Msg {
					return restorePasteStashMsg{}
				}))
			} else {
				m.addItem(iSys, styleErr("clipboard: "+lm.Err))
			}
		} else {
			m.pasteCutStash = "" // real image confirmed; the cut garbage stays gone
			m.facade.AddPendingImage(lm.Img)
			chip := lm.Img.Placeholder()
			*m.imageChips = append(*m.imageChips, chip)
			// If garbage fragments leaked through the suppression window
			// while the clipboard read was in flight, they're sitting in
			// the textarea. Clear them before inserting the chip so the
			// user sees a clean placeholder, not hieroglyphs + chip.
			if idx := binaryPasteStart(m.ta.Value()); idx >= 0 {
				keep := strings.TrimRight(m.ta.Value()[:idx], " ")
				m.ta.SetValue(keep)
				m.ta.CursorEnd()
			}
			m.ta.InsertString(chip + " ")
		}
		m.refreshViewport()
		return m, cmds, true
	case restorePasteStashMsg:
		// Fires after the paste tail has drained (suppression window expired
		// without new fragments). If more fragments arrived since it was
		// armed, the window is still open — re-arm and wait for the tail.
		if !m.pasteRestoreArmed {
			return m, cmds, true
		}
		if time.Now().Before(m.pasteSuppressUntil) {
			cmds = append(cmds, tea.Tick(pasteSuppressWindow*2, func(time.Time) tea.Msg {
				return restorePasteStashMsg{}
			}))
			return m, cmds, true
		}
		m.pasteRestoreArmed = false
		if m.pasteCutStash != "" {
			m.ta.InsertString(m.pasteCutStash)
			m.pasteCutStash = ""
			m.addItem(iSys, dim2("· no image on clipboard — restored the pasted text"))
			m.refreshViewport()
		}
		return m, cmds, true
	}

	ev, ok := msg.(event.Event)
	if !ok {
		return m, cmds, false
	}
	// Session guard: drop events not belonging to the current conversation.
	// m.sessionID is cached at attach/rotation time (never re-fetched per
	// event — Snapshot() copies the whole conversation).
	//
	// Rotation guard: while a rotation Cmd is in flight (m.rotating == true),
	// the old facade is being closed and its pump may still deliver events
	// (TurnCompleted{cancelled}, SessionClosed) that pass the session guard
	// because m.sessionID hasn't been swapped yet. Drop ALL domain events
	// during rotation to prevent transient items from flashing before
	// applyRotation wipes the view. The rotationMsg (a local message, not an
	// event.Event) still gets through and performs the swap.
	if m.rotating {
		return m, cmds, true // consumed (rotation in flight), not forwarded
	}
	if m.sessionID != "" && ev.SessionID != "" && event.SessionID(ev.SessionID) != m.sessionID {
		return m, cmds, true // consumed (stale), not forwarded
	}

	switch ev.Kind {
	case event.KindTurnStarted:
		// The host accepted and started a turn (SubmitInput ack → running).
		// The TUI's display state was already set optimistically at send; this
		// is the authoritative transition (e.g. for workflow-continuation
		// turns the TUI did NOT initiate).
		before := m.effectiveStatusRows()
		if m.state == stateIdle || m.state == stateWaiting {
			m.state = stateStreaming
			m.turnStart = time.Now()
			m.tps = 0
			m.followBottom = true
			m.vp.GotoBottom()
			var dotCmd tea.Cmd
			m, dotCmd = m.ensureDotTick()
			if dotCmd != nil {
				cmds = append(cmds, dotCmd)
			}
		}
		m = m.reflowIfStatusHeightChanged(before)

	case event.KindTurnSuspended:
		// The turn paused on pending async work (Mashūra panel, detached
		// shell, discovery subagent). Transition to stateWaiting so the
		// status line shows "waiting" and Enter-while-waiting can
		// cancel-and-send.
		//
		// The interim final text is already finished (the model produced
		// it before the async work started), so it must be committed
		// here like at every other collapse boundary (ToolCallCompleted,
		// ApprovalRequested, TurnCompleted): otherwise it stays in
		// m.streaming and renders via renderStreaming as raw markdown
		// (literal "**", "## ") for the whole wait.
		before := m.effectiveStatusRows()
		if m.state == stateStreaming {
			m.state = stateWaiting
			m.asyncProgress = nil // clear any stale snapshot from a prior suspension
			m.flushStreaming()
			m = m.reflowIfStatusHeightChanged(before)
		}

	case event.KindTurnResumed:
		// A suspended turn resumed after an async completion arrived.
		// Transition back to stateStreaming — UNLESS the user already
		// initiated a cancel-and-send from stateWaiting (cancelling=true).
		// In that case the cancel is in flight; the TurnResumed event is a
		// race with the cancel and must NOT restore stateStreaming, or
		// subsequent prompts would take the streaming-queue path (no
		// flushOnCancel) and get stuck. The in-flight cancel will produce
		// a TurnCompleted{cancelled} which flushes the queued prompt.
		before := m.effectiveStatusRows()
		if m.state == stateWaiting && !m.cancelling {
			m.state = stateStreaming
			// Clear the progress snapshot — no longer waiting.
			m.asyncProgress = nil
			// Re-engage follow so resumed content (streaming text, tool
			// output) scrolls into view. During the wait the viewport may
			// have been reflowed (status height change) or the user may
			// have scrolled; without this the resumed content renders
			// below the visible area — producing but not showing.
			m.followBottom = true
			m.vp.GotoBottom()
			var dotCmd tea.Cmd
			m, dotCmd = m.ensureDotTick()
			if dotCmd != nil {
				cmds = append(cmds, dotCmd)
			}
			m.refreshViewport()
			m = m.reflowIfStatusHeightChanged(before)
		}

	case event.KindAsyncProgress:
		// Live progress snapshot for pending async ops while the turn is
		// suspended. Store it so the status line can render a dynamic
		// "waiting" detail instead of a static label.
		if m.state == stateWaiting {
			p := ev.Payload.(event.AsyncProgress)
			m.asyncProgress = p.Ops
			before := m.effectiveStatusRows()
			m = m.reflowIfStatusHeightChanged(before)
		}

	case event.KindStreamReset:
		// M1: Transient stream failure triggered an automatic retry attempt.
		// Discard partial uncommitted stream text from pacer, streaming buffer,
		// and reasoning builder so the retry response begins on a clean slate.
		m.pacer.reset()
		if m.streaming != nil {
			m.streaming.Reset()
		}
		if m.reasoning != nil {
			m.reasoning.Reset()
		}
		m.reasoningDone = false
		m.reasoningExpanded = false
		m.refreshViewport()

	case event.KindMessageDelta:
		p := ev.Payload.(event.MessageDelta)
		// First content after reasoning collapses the thinking block (same
		// rule as the StreamChunkMsg handler).
		if m.reasoning.Len() > 0 && !m.reasoningDone {
			toks := m.reasoning.Len() / 4
			m.reasoning.Reset()
			m.reasoningDone = true
			m.reasoningExpanded = false
			m.addItem(iDiag, dim2(sprint("· thought (~%d tokens)", toks)))
		}
		// Strip raw ANSI before the text enters the streaming buffer: the
		// buffer is later committed as an iAsst item rendered through glamour
		// (markdown), which treats ESC sequences as literal text and showed
		// them as "[2m…[0m" fragments. Agent-side Dim/Yellow writes to a.Out
		// (warnings, compaction notices, …) are the historical source of
		// these sequences; the TUI applies its own styling instead.
		if strings.ContainsRune(p.Text, '\x1b') {
			p.Text = ansi.Strip(p.Text)
		}
		// Intercept "· AGENTS.md loaded into the system prompt: ..." lines
		// written directly to a.Out during prompt assembly so they populate
		// the AGENTS.md header pill instead of gluing inline onto the first
		// assistant message.
		if !m.hasStreaming() && strings.HasPrefix(strings.TrimLeft(p.Text, " \t"), "· AGENTS.md loaded into the system prompt:") {
			kept := m.interceptAgentsMDNotice(p.Text)
			if kept == "" {
				break
			}
			p.Text = kept
		}
		m.pacer.enqueue(p.Text)
		if cmd := m.pacer.arm(); cmd != nil {
			cmds = append(cmds, cmd)
		}
		var dotCmd tea.Cmd
		m, dotCmd = m.ensureDotTick()
		if dotCmd != nil {
			cmds = append(cmds, dotCmd)
		}

	case event.KindReasoningDelta:
		p := ev.Payload.(event.ReasoningDelta)
		// A new reasoning block opens when the previous one was already
		// collapsed (reasoningDone latched) — reset the flag so the next
		// collapse boundary (MessageDelta or ToolCallCompleted) folds THIS
		// block into a "· thought" line too. Without this, only the first
		// block per turn would ever collapse.
		if m.reasoningDone {
			m.reasoningDone = false
			m.reasoningExpanded = false
		}
		m.reasoning.WriteString(p.Text)
		if cmd := m.refreshViewportThrottled(); cmd != nil {
			cmds = append(cmds, cmd)
		}
		var dotCmd tea.Cmd
		m, dotCmd = m.ensureDotTick()
		if dotCmd != nil {
			cmds = append(cmds, dotCmd)
		}

	case event.KindTokRate:
		p := ev.Payload.(event.TokRate)
		before := m.effectiveStatusRows()
		m.tps = p.Rate
		if p.Rate > 0 {
			m.lastTps = p.Rate
		}
		m = m.reflowIfStatusHeightChanged(before)

	case event.KindToolCallStarted:
		// ArgDigest carries the display command (projection convention).
		p := ev.Payload.(event.ToolCallStarted)
		before := m.effectiveStatusRows()
		tool := &runningToolState{
			toolCallID: string(p.ToolCallID),
			name:       p.Name,
			command:    p.ArgDigest,
		}
		m.runningTool = tool
		m.lastTool = tool
		var dotCmd tea.Cmd
		m, dotCmd = m.ensureDotTick()
		if dotCmd != nil {
			cmds = append(cmds, dotCmd)
		}
		m = m.reflowIfStatusHeightChanged(before)

	case event.KindToolCallCompleted:
		p := ev.Payload.(event.ToolCallCompleted)
		if m.runningTool != nil && m.runningTool.toolCallID == string(p.ToolCallID) {
			before := m.effectiveStatusRows()
			m.runningTool = nil
			m = m.reflowIfStatusHeightChanged(before)
		}
		// Completion is a collapse boundary for streamed text and reasoning:
		// flush before anything that follows (same ordering contract as
		// KindApprovalRequested) and fold an open reasoning block into a
		// "· thought" line.
		m.flushStreaming()
		if m.reasoning.Len() > 0 && !m.reasoningDone {
			toks := m.reasoning.Len() / 4
			m.reasoning.Reset()
			m.reasoningDone = true
			m.reasoningExpanded = false
			m.addItem(iDiag, dim2(sprint("· thought (~%d tokens)", toks)))
		}
		// Record the completed call for the compact in-place tool display:
		// the live tail renders the latest line (replacing the previous
		// one), and turn end commits a single collapsed summary. ToolLine is
		// prebuilt plain text from the event — no ANSI, no markdown.
		ok := p.Status == "" || p.Status == "ok"
		m.turnToolTrail = append(m.turnToolTrail, completedToolLine{
			name:         p.Name,
			line:         p.ToolLine,
			ok:           ok,
			class:        classifyTool(p.Name),
			target:       p.Target,
			addedLines:   p.AddedLines,
			removedLines: p.RemovedLines,
			durationMs:   p.DurationMs,
			errSnippet:   p.ErrorSnippet,
		})
		if !ok {
			m.pendingToolErrs++
		}
		// The trail renders in the live tail area — refresh it now so the
		// in-place line updates immediately even when nothing else follows
		// (flushStreaming/addItem above only refresh when there was
		// streamed text or reasoning to commit).
		if m.state == stateStreaming {
			m.refreshViewport()
		}

	case event.KindApprovalRequested:
		p := ev.Payload.(event.ApprovalRequested)
		before := m.effectiveStatusRows()
		if m.searchActive {
			m.searchExit(false)
		}
		m.state = stateConfirm
		m.flushStreaming()
		appIdx := m.addApprovalItem(string(p.ApprovalID), fmtConfirmBlock(p.Headline, p.Detail, p.ReadAction, p.GrantEligible))
		m.pendApproval = &pendingApprovalState{
			approvalID:    string(p.ApprovalID),
			toolName:      p.ToolName,
			headline:      p.Headline,
			detail:        p.Detail,
			readAction:    p.ReadAction,
			grantEligible: p.GrantEligible,
			itemIndex:     appIdx,
		}
		m = m.reflowIfStatusHeightChanged(before)

	case event.KindApprovalResolved:
		// The turn resumes server-side; the TUI's gate is answered. Only the
		// matching approval clears the pending state (a stale resolution for
		// an already-answered approval is ignored).
		p := ev.Payload.(event.ApprovalResolved)
		before := m.effectiveStatusRows()
		if m.pendApproval != nil && m.pendApproval.approvalID == string(p.ApprovalID) {
			pa := m.pendApproval
			m.pendApproval = nil
			m.state = stateStreaming
			status := formatApprovalResolvedStatus(p.Outcome, p.Reason)
			m.collapseApprovalItem(pa.approvalID, pa.itemIndex, approvalReceiptSummary(pa.toolName, pa.headline), status)
			// Re-engage follow so post-approval content scrolls into view
			// (same fix as KindTurnResumed).
			m.followBottom = true
			m.vp.GotoBottom()
			var dotCmd tea.Cmd
			m, dotCmd = m.ensureDotTick()
			if dotCmd != nil {
				cmds = append(cmds, dotCmd)
			}
			m.refreshViewport()
			m = m.reflowIfStatusHeightChanged(before)
		}

	case event.KindTurnCompleted:
		p := ev.Payload.(event.TurnCompleted)
		m, cmds = m.finishWiringTurn(p, cmds)

	case event.KindSessionError:
		p := ev.Payload.(event.SessionError)
		// Stream errors are always preceded by TurnCompleted{stream_error}
		// (which commits the tool summary), but a standalone session error
		// still ends the turn — flush and commit the trail so its line
		// cannot outlive the turn state clear below.
		if m.outputMode == config.OutputModeSimple {
			m.commitToolTrailSummary()
			m.flushStreaming()
		} else {
			m.flushStreaming()
			m.commitToolTrailSummary()
		}
		m.addItem(iSys, styleErr("error: "+p.Err))
		before := m.effectiveStatusRows()
		m = m.clearWiringTurnState()
		m = m.reflowIfStatusHeightChanged(before)

	case event.KindSubagentSpawned:
		p := ev.Payload.(event.SubagentSpawned)
		m, cmds = m.spawnSubTab(p, cmds)

	case event.KindSubagentProgress:
		p := ev.Payload.(event.SubagentProgress)
		if p.Finished {
			// Display-only early completion (the old SubagentFinishedMsg).
			for _, t := range m.subTabs {
				if t.chatID == string(p.SubagentID) {
					t.finished = true
					t.finStatus = p.FinishedStatus
					t.finCostUSD = p.FinishedCostUSD
					t.finFilesN = p.FinishedFilesN
					t.finPreview = p.Text
					break
				}
			}
			break
		}
		if p.Text == "[active]" {
			// Queued → running: the worker acquired a parallelism slot.
			for _, t := range m.subTabs {
				if t.chatID == string(p.SubagentID) {
					t.active = true
					break
				}
			}
			break
		}
		for _, t := range m.subTabs {
			if t.chatID == string(p.SubagentID) {
				t.buf.WriteString(p.Text)
				break
			}
		}

	case event.KindSubagentCompleted:
		p := ev.Payload.(event.SubagentCompleted)
		m, cmds = m.completeSubTab(p, cmds)

	case event.KindAsyncJobStarted:
		p := ev.Payload.(event.AsyncJobStarted)
		m, cmds = m.startJobTab(p, cmds)

	case event.KindAsyncJobProgress:
		p := ev.Payload.(event.AsyncJobProgress)
		for _, t := range m.subTabs {
			if t.kind == subTabAsyncJob && t.opID == string(p.OpID) {
				if !t.done {
					updated := false
					if p.IsTailSnapshot {
						if p.Revision >= t.lastTailRev {
							t.lastTailRev = p.Revision
							t.tailText = p.TailText
							t.tailTruncated = p.Truncated
							t.hasLiveTail = true
							updated = true
						}
					} else {
						appendAsyncJobStatus(t, p.Text)
						updated = true
					}
					if updated {
						t.contentDirty = true
						if tick := m.armRefreshTick(); tick != nil {
							cmds = append(cmds, tick)
						}
					}
				}
				break
			}
		}

	case event.KindAsyncJobCompleted:
		p := ev.Payload.(event.AsyncJobCompleted)
		m, cmds = m.completeJobTab(p, cmds)

	case event.KindSideQuestionProgress:
		p := ev.Payload.(event.SideQuestionProgress)
		if m.sideQuestion != nil && string(m.sideQuestion.opID) == string(p.OpID) {
			m.sideQuestion.buf.WriteString(p.Text)
		}

	case event.KindSideQuestionCompleted:
		p := ev.Payload.(event.SideQuestionCompleted)
		// Only handle if this completion matches the active side question's OpID.
		// A late completion from a cancelled question is ignored (stale) and
		// must never cancel or mutate a newer active side question.
		if m.sideQuestion != nil && string(m.sideQuestion.opID) == string(p.OpID) {
			switch p.Status {
			case "error":
				m.addItem(iSys, dim2("≫ side question error: "+p.AnswerPreview))
			default:
				if out := strings.TrimSpace(m.sideQuestion.buf.String()); out != "" {
					m.addItem(iSys, dim2("≫ "+out))
				} else if p.AnswerPreview != "" {
					m.addItem(iSys, dim2("≫ "+p.AnswerPreview))
				} else {
					m.addItem(iSys, dim2("≫ (side question returned no output)"))
				}
			}
			m.sideQuestion = nil
			if m.sideQuestionCancel != nil {
				m.sideQuestionCancel()
				m.sideQuestionCancel = nil
			}
		}

	case event.KindSessionNote:
		p := ev.Payload.(event.SessionNote)
		m.addItem(iSys, dim2(p.Text))

	case event.KindLearnNudge:
		p := ev.Payload.(event.LearnNudge)
		m.addItem(iSys, dim2(p.Text))

	case event.KindWorkflowTurnStarted:
		// Audit marker: the host already enqueued the continuation (the TUI
		// is passive on the wiring path — "host enqueues" decision). Render a
		// progress note so the workflow advance is visible.
		m.addItem(iSys, dim2("· workflow: next step submitted"))

	case event.KindWorkflowFinalReview:
		m.addItem(iSys, dim2("· running final oracle review"))

	case event.KindConversationCompacted:
		m.addItem(iDiag, dim2("· compacted earlier turns"))

	case event.KindUserMessageCommitted, event.KindMessageCommitted:
		// Replay truth: the live viewport renders user input locally at send
		// time and assistant text via MessageDelta; the committed blocks are
		// what a REPLAY would reconstruct from. No live handling.

	case event.KindSessionClosed:
		p := ev.Payload.(event.SessionClosed)
		m.addItem(iSys, dim2("· session closed: "+p.Reason))

	default:
		return m, cmds, false
	}
	return m, cmds, true
}

// finishWiringTurn is the TurnCompleted handler: the wiring-path equivalent
// of the AgentDoneMsg case. Outcome drives the display classification; the
// deferred-grant and queue-flush gates key off Outcome/WorkflowWillContinue.
func (m tuiModel) finishWiringTurn(p event.TurnCompleted, cmds []tea.Cmd) (tuiModel, []tea.Cmd) {
	before := m.effectiveStatusRows()
	if m.outputMode == config.OutputModeSimple {
		// In simple mode, place the compact phase ledger above the assistant's
		// final markdown response (User Prompt -> Phase Ledger -> Assistant Text).
		m.commitToolTrailSummary()
		m.flushStreaming()
	} else {
		// In debug mode, preserve existing item order (streaming text committed first).
		m.flushStreaming()
		m.commitToolTrailSummary()
	}
	// Edge case: turn ended during/after reasoning but before any content.
	if m.reasoning.Len() > 0 {
		toks := m.reasoning.Len() / 4
		m.addItem(iDiag, dim2(sprint("· thought (~%d tokens)", toks)))
		m.reasoning.Reset()
	}
	m.reasoningDone = false
	m.reasoningExpanded = false

	switch p.Outcome {
	case "cancelled":
		m.addItem(iSys, dim2("[turn cancelled]"))
	case "stream_error":
		// The host emits SessionError immediately AFTER this event; its Err
		// string carries the detail (including the tidy stream-warn text).
		// No duplicate render here.
	case "empty":
		m.addItem(iSys, dim2("· (empty response)"))
	}

	// Chime on a successful finish of a long-enough turn.
	if p.Outcome == "complete" && !m.turnStart.IsZero() && time.Since(m.turnStart) > 3*time.Second {
		cmds = append(cmds, playFinishSound())
	}

	// Deferred /auto grants + queue flush: only on a clean, terminal turn with
	// no queued follow-up (WorkflowWillContinue covers the workflow case; a
	// non-empty host queue means another turn starts immediately).
	clean := p.Outcome == "complete" && !p.WorkflowWillContinue
	// flushOnIdle: after any non-error turn completion that leaves the system
	// idle (no workflow continuation), flush a queued prompt. This covers
	// the case where the user queued a prompt mid-turn and then cancelled —
	// the prompt should auto-flush instead of staying stuck. Errors are
	// excluded (the system may be in a bad state); workflow continuations
	// are excluded (another turn starts immediately). "empty" is treated as
	// a terminal success — the model returned nothing but the system is idle
	// and the queue should drain.
	flushOnIdle := (p.Outcome == "cancelled" || p.Outcome == "complete" || p.Outcome == "empty") && !p.WorkflowWillContinue
	m = m.clearWiringTurnState()
	if clean {
		if m.pendingAutoGrant {
			m.facade.SetAutoApprove(true)
			m.facade.SaveRepoState(func(s *sessionclientRepoState) { s.AutoApprove = true })
			m.pendingAutoGrant = false
			m.addItem(iSys, dim2("· auto: granted (pending from mid-turn)"))
		}
		if m.pendingDestructiveGrant {
			if m.facade.Consent().AutoApprove {
				m.facade.SetAllowDestructive(true)
				m.addItem(iSys, dim2("· auto: destructive granted (pending from mid-turn)"))
			}
			m.pendingDestructiveGrant = false
		}
	}
	if flushOnIdle && len(m.queuedPrompts) > 0 {
		next := m.queuedPrompts[0]
		m.queuedPrompts = m.queuedPrompts[1:]
		var flushCmds []tea.Cmd
		m, flushCmds = m.flushQueuedPrompt(next.text)
		cmds = append(cmds, flushCmds...)
	}
	m = m.reflowIfStatusHeightChanged(before)
	return m, cmds
}

// commitToolTrailSummary folds the per-turn tool trail into ONE collapsed
// iDiag summary line (counts per tool name + failure flag) and clears the
// live trail state, so the in-place tail line cannot linger beside the
// committed summary. No-op for a turn with no completed calls. Callers: the
// turn-end and session-error handlers, before clearWiringTurnState.
func (m *tuiModel) commitToolTrailSummary() {
	trail := m.turnToolTrail
	errs := m.pendingToolErrs
	m.turnToolTrail = nil
	m.pendingToolErrs = 0
	if len(trail) == 0 {
		return
	}
	counts := map[string]int{}
	var order []string
	for _, c := range trail {
		if counts[c.name] == 0 {
			order = append(order, c.name)
		}
		counts[c.name]++
	}
	var parts []string
	for _, name := range order {
		if c := counts[name]; c > 1 {
			parts = append(parts, sprint("%s×%d", name, c))
		} else {
			parts = append(parts, name)
		}
	}
	summary := sprint("· %d tool call", len(trail))
	if len(trail) > 1 {
		summary += "s"
	}
	summary += ": " + strings.Join(parts, ", ")
	if errs == len(trail) {
		summary += " — all failed"
	} else if errs > 0 {
		summary += sprint(" — %d failed", errs)
	}
	ledger := &turnLedger{entries: trail}
	m.addItemWithLedger(iDiag, dim2(summary), ledger)
}

// clearWiringTurnState resets the per-turn display state at turn end.
func (m tuiModel) clearWiringTurnState() tuiModel {
	m.turnStart = time.Time{}
	m.tps = 0
	m.runningTool = nil
	m.lastTool = nil
	m.turnToolTrail = nil
	m.pendingToolErrs = 0
	m.state = stateIdle
	m.asyncProgress = nil // clear stale progress snapshot from the suspended turn
	m.dotPhase = 0
	if !m.rotating && !m.hasActiveJobTab() {
		m.dotArmed = false
		m.dotTickGen++
	}
	m.hadTurn = true
	m.cancel = nil
	m.cancelling = false
	m.flushOnCancel = false
	m.pendApproval = nil // safety: a lost ApprovalResolved must not wedge the gate
	m.clearArm()
	// Disarm any pending refresh tick — the final flushStreaming() above
	// already called refreshViewport() directly, clearing refreshDirty.
	// Increment refreshSeq so a stale tick armed during this turn is
	// rejected by the seq check in the refreshTickMsg handler.
	m.refreshArmed = false
	m.refreshDirty = false
	m.refreshSeq++
	m.flushDirtySubTabs()
	m.pacer.reset()
	// Cancel any running side question at turn end (same policy as the old
	// path); its Done event renders the output and cleans up.
	if m.sideQuestionCancel != nil {
		m.sideQuestionCancel()
		m.sideQuestionCancel = nil
	}
	return m
}

// interceptAgentsMDNotice splits out a leading routine "· AGENTS.md loaded
// into the system prompt: ..." line emitted to a.Out at turn start so it sets
// the AGENTS.md header pill and lands as a standalone routineStartup item
// (hidden in simple mode, visible on its own line in debug mode) instead of
// gluing onto the assistant's first message. Legitimate mid-reply mentions
// and non-routine lines (warnings/truncated) are preserved verbatim.
func (m *tuiModel) interceptAgentsMDNotice(text string) string {
	lines := strings.Split(text, "\n")
	consumed := 0
	for i, ln := range lines {
		trimmed := strings.TrimSpace(ln)
		if !strings.HasPrefix(trimmed, "· AGENTS.md loaded into the system prompt:") {
			break
		}
		pills, allRoutine := parseStartupNote(trimmed)
		if !allRoutine {
			break
		}
		m.startupPills.merge(pills)
		m.addStartupItem(dim2(trimmed), true)
		consumed = i + 1
	}
	if consumed == 0 {
		return text
	}
	return strings.Join(lines[consumed:], "\n")
}
