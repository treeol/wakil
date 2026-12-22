package tui

// tui_wiring_loop.go: wiring-path local messages — the command-result and
// rotation appliers (m4b stage 3). Both run ONLY in Update (the event loop):
// their Cmds merely deliver results; all model mutation happens here, which
// keeps the Bubble Tea single-threaded model contract (op-32 review:
// rotating/rotating-flag writes must never happen on a Cmd goroutine).

import (
	"context"
	"time"

	"github.com/treeol/wakil/internal/core"
	"github.com/treeol/wakil/internal/core/event"
	"github.com/treeol/wakil/internal/core/sessionclient"
	"github.com/treeol/wakil/internal/safe"
	"github.com/treeol/wakil/internal/timeline"

	tea "github.com/charmbracelet/bubbletea"
)

// commandResultMsg carries a DispatchCommand result back to the event loop
// (the dispatch itself ran in a Cmd goroutine — slow commands must not block
// Update).
type commandResultMsg struct {
	result sessionclient.CommandResult
}

// startupNoteMsg renders the bootstrap startup note (replaces the old
// agent.SysNoteMsg Init dance on the wiring path).
type startupNoteMsg struct {
	text string
}

// deferredStartupDoneMsg is sent after RunDeferredStartup (the post-prompt
// provider probes and hisn reconcile) finishes, so the model repaints with the
// freshly-resolved model/backend/context info. note carries any startup note
// the deferred work composed (empty for none).
type deferredStartupDoneMsg struct {
	note string
}

// applyCommandResult interprets a CommandResult on the event loop: notices,
// submits, rotations, the resume picker, clipboard requests, compaction
// markers. After EVERY handled result the snapshot is conceptually dirty —
// commands mutate authoritative state facade-side with no event (D24) — but
// the TUI reads through Snapshot()/Info() on demand (no cached copy to
// refresh), so nothing needs an explicit re-fetch here.
func (m tuiModel) applyCommandResult(cr sessionclient.CommandResult, cmds []tea.Cmd) (tuiModel, []tea.Cmd, bool) {
	if !cr.Handled {
		return m, cmds, false
	}
	if cr.Quit {
		timeline.EnterOnce("exit")
		return m, append(cmds, tea.Quit), true
	}
	if cr.Notice != "" {
		m.addItem(iSys, dim2(cr.Notice))
	}
	if cr.Compacted {
		m.addItem(iDiag, dim2("· compacted earlier turns"))
	}
	if cr.Rewound {
		// Rebuild the conversation viewport from the truncated Conv.
		// The TUI reads Snapshot() on demand, but the items list is a cached
		// rendering — without this rebuild, stale assistant output and tool
		// results from the rewound turn(s) would remain visible.
		snap := m.facade.Snapshot()
		*m.items = (*m.items)[:0]
		if len(snap.Conv) > 0 {
			*m.items = convItemsFrom(snap.Conv)
		}
		m.prefixDirty = true
		m.followBottom = true
		m.vp.GotoBottom()
		cmds = append(cmds, tea.ClearScreen)
	}
	if cr.ClipboardImage {
		cmds = append(cmds, readClipboardCmd())
	}
	if cr.SideQuestion != "" {
		m = m.startSideQuestion(cr.SideQuestion)
	}
	if cr.ResumePicker {
		// Bare /resume: open the picker with the workspace-scoped list.
		scope := sessionclient.SessionScope{Workspace: ""}
		if snap, ok := m.snapshot(); ok {
			scope.Workspace = snap.Workspace
		}
		// Read the resume index (instant) and open the modal; a background
		// reconcile then brings the list up to date without blocking input.
		sessions, hidden, err := m.facade.ListSessions(scope, false)
		if err != nil {
			m.addItem(iSys, dim2("resume: "+err.Error()))
			return m, cmds, true
		}
		m = m.openResumePicker(sessions, scope, hidden)
		m.resumePicker.loading = true
		if rc := m.resumeReconcileCmd(m.resumePicker.gen, scope); rc != nil {
			cmds = append(cmds, rc)
		}
	}
	if cr.Submit != "" {
		// Command-initiated turn (e.g. /learn, /plan approve, /remember):
		// route through the same submit path as a user send. No image chips.
		m.followBottom = true
		m.vp.GotoBottom()
		before := m.effectiveStatusRows()
		m.state = stateStreaming
		m.turnStart = time.Now()
		var dotCmd tea.Cmd
		m, dotCmd = m.ensureDotTick()
		if dotCmd != nil {
			cmds = append(cmds, dotCmd)
		}
		m = m.reflowIfStatusHeightChanged(before)
		if _, err := m.facade.SubmitInput(context.Background(), m.principal, core.SubmitInputRequest{
			SessionID: m.sessionID,
			Text:      cr.Submit,
		}); err != nil {
			m.addItem(iSys, styleErr("submit failed: "+err.Error()))
			m.state = stateIdle
			m.turnStart = time.Time{}
		}
	}
	if cr.Rotate != nil {
		before := m.effectiveStatusRows()
		var rotateCmd tea.Cmd
		switch cr.Rotate.Type {
		case "new":
			m, rotateCmd = m.beginRotate(rotateNew, rotationRequest{kind: rotateNew})
		case "resume":
			// The id/prefix travels via Rotate.Session when the manager
			// resolved it; /resume <id> dispatch left it nil — the manager
			// re-resolves from Rotate.Session.ChatID only when present, so
			// carry what we have.
			id := ""
			if cr.Rotate.Session != nil {
				id = cr.Rotate.Session.ChatID
			}
			m, rotateCmd = m.beginRotate(rotateResume, rotationRequest{kind: rotateResume, sessionID: id})
		case "handoff":
			m, rotateCmd = m.beginRotate(rotateHandoff, rotationRequest{kind: rotateHandoff, proceed: cr.Rotate.Proceed})
		}
		if rotateCmd != nil {
			cmds = append(cmds, rotateCmd)
		}
		// The rotating status label may flip the status zone 0↔N rows
		// (fresh state); reflow synchronously — the 200ms tick is not
		// guaranteed to fire before the first frame.
		m = m.reflowIfStatusHeightChanged(before)
	}
	return m, cmds, true
}

// applyRotation swaps the conversation after a rotation Cmd completed:
//  1. swap facade/sessionID refs (the manager/principal are stable),
//  2. rebuild view state (items, tabs, queue, chips — everything belonging
//     to the old conversation),
//  3. THEN subscribe the new facade at its durable head and start the pump —
//     after the swap, so the session guard accepts the new session's events
//     (op-32 review: events delivered before the swap would be dropped).
func (m tuiModel) applyRotation(rm rotationMsg, cmds []tea.Cmd) (tuiModel, []tea.Cmd, bool) {
	timeline.Event("tui received the rotation message")
	defer timeline.Event("rotation applied in tui (view rebuilt, ready for input)")
	// The target facade/principal for the subscription goroutine is
	// captured explicitly below (targetFacade etc.) — it must be
	// captured AFTER the rm.failed / rm.facade == nil guards, which
	// return early without launching any goroutine (and must not call
	// Snapshot() on a nil facade — see below).
	//
	// Snapshot BEFORE clearing rotating: the rotation label may currently
	// force the status zone visible; the snapshot must reflect the
	// pre-apply (rotating) effective height or the shrink to a hidden zone
	// would go undetected by reflowIfStatusHeightChanged.
	before := m.effectiveStatusRows()
	m.rotating = false
	m.rotationStart = time.Time{}
	m.rotationNoteShown = false
	if rm.failed {
		// Rotation failed: the old facade is still alive (beginRotation closes
		// it only on success). However, domain events were suppressed while
		// m.rotating was true — if the old turn completed during the rotation
		// attempt, its TurnCompleted was dropped and the TUI missed the state
		// transition. Reset the per-turn display state to idle as a safety
		// measure: if the turn is still running, a subsequent TurnCompleted will
		// reconcile; if it completed, we're no longer stuck in streaming.
		m = m.clearWiringTurnState()
		m = m.reflowIfStatusHeightChanged(before)
		m.addItem(iSys, dim2("⚠ rotation failed: "+rm.err.Error()))
		if rm.note != "" {
			m.addItem(iSys, dim2(rm.note))
		}
		return m, cmds, true
	}
	if rm.facade == nil {
		m = m.clearWiringTurnState()
		m = m.reflowIfStatusHeightChanged(before)
		m.addItem(iSys, dim2("⚠ rotation returned no conversation"))
		return m, cmds, true
	}

	m.facade = rm.facade
	snap := rm.facade.Snapshot()
	m.sessionID = snap.SessionID

	// Rebuild view state (same reset as the old NewConvMsg handler).
	m.state = stateIdle
	m.cancelling = false
	m.flushOnCancel = false
	m.turnStart = time.Time{}
	m.tps = 0
	m.lastTps = 0
	m.dotPhase = 0
	if !m.hasActiveJobTab() {
		m.dotArmed = false
		m.dotTickGen++
	}
	if m.sideQuestionCancel != nil {
		m.sideQuestionCancel()
		m.sideQuestionCancel = nil
	}
	m.sideQuestion = nil
	m.clearArm()
	*m.items = (*m.items)[:0]
	m.startupPills = startupHeaderPills{}
	m.pacer.reset()
	m.streaming.Reset()
	m.reasoning.Reset()
	m.reasoningDone = false
	m.reasoningExpanded = false
	m.followBottom = true
	if len(m.queuedPrompts) > 0 {
		m.addItem(iSys, dim2(sprint("· queue cleared (%d prompts dropped)", len(m.queuedPrompts))))
	}
	m.queuedPrompts = nil
	m.runningTool = nil
	m.lastTool = nil
	m.pendingAutoGrant = false
	m.pendingDestructiveGrant = false
	*m.imageChips = (*m.imageChips)[:0]
	m.pendApproval = nil
	if len(m.subTabs) > 0 {
		m.subTabs = nil
		m.subCur = -1
		m = m.reflow()
	}
	// Resume path: rebuild the conversation view from the new snapshot.
	if len(snap.Conv) > 0 {
		endItems := timeline.Begin("rebuild transcript view items")
		*m.items = convItemsFrom(snap.Conv)
		endItems()
	}
	m.prefixDirty = true
	// Reset the textarea and reapply its dimensions. Without this the
	// textarea's internal width/view is stale after rotation — the Bubbles
	// textarea renders with the old width, causing ghost text to appear in
	// the input box until a WindowSizeMsg (resize) triggers reflow().
	m.ta.Reset()
	m = m.reflow()

	// For /new: reset hadTurn so the wakīl splash reappears in the empty
	// conversation pane, and skip adding the "new conversation: …" system
	// item (it would make items non-empty and hide the splash).
	if rm.kind == rotateNew {
		m.hadTurn = false
		m.splashGone = false
	} else {
		m.splashGone = true
		m.addItem(iSys, dim2("· new conversation: "+formatShortID(snap.ChatID)))
		if rm.note != "" {
			m.addItem(iSys, dim2(rm.note))
		}
	}
	m.followBottom = true
	m.vp.GotoBottom()
	// hadTurn/notes may have flipped the status zone's visibility or row
	// count AFTER the reflow above — reconcile unconditionally so the
	// installed geometry always matches the final state (the earlier
	// conditional check compared against the pre-apply snapshot, which
	// silently drifts when intermediate reflows install a different layout).
	m = m.reflow()

	// Restore info panel visibility from the new facade (WP-9.1: the TUI
	// cached infoPanel.active locally and never re-read it on rotation, so
	// the panel's open/closed state was lost on /new and /handoff).
	wasOpen := m.infoPanel.active
	m.infoPanel.active = rm.facade.Info().InfoPanelOpen
	if m.infoPanel.active != wasOpen {
		m = m.reflow()
	}

	// Subscribe live-only (at the durable head) and start delivery AFTER the
	// swap — the session guard now accepts the new session's events. The
	// deliver callback is the tea.Program's Send, installed at bootstrap via
	// SetProgramSend (the TUI package's replacement for main.go's globalProg).
	if programSend != nil {
		ctx := context.Background()
		// Capture the target facade/session/principal explicitly: the
		// original `go func(f, sid, principal)` passed rm.facade as an
		// argument. Reading m.facade off the captured model risks
		// attaching to the wrong (pre-swap) facade if m.facade is
		// reassigned before this goroutine runs (Mashūra 0.8.4 review).
		// Snapshot() is called here, after the rm.facade==nil guard
		// above, so rm.facade is non-nil.
		targetFacade := rm.facade
		targetSID := snap.SessionID
		targetPrincipal := m.principal
		// A panic in this goroutine must be recovered: it is NOT the main
		// loop, so Bubbletea's deferred recover does not cover it — an
		// unrecovered panic here crashes the process with the terminal left
		// raw (Part 4, item 6). safe.Go funnels the panic to diag and the
		// process continues with the terminal usable.
		safe.Go("tui-subscribe", func() {
			f := targetFacade
			sid := targetSID
			principal := targetPrincipal
			head := event.Seq(0)
			if ss, err := f.SessionSnapshot(ctx, principal, sid); err == nil {
				head = ss.LastSeq
			}
			if _, err := f.Subscribe(ctx, principal, sid, head, func(ev event.Event) {
				programSend(ev)
			}); err != nil {
				programSend(teaErrorMsg{err})
				return
			}
			f.StartEventPump(ctx)
			// /handoff proceed: submit the continuation prompt AFTER the
			// subscription and pump are live, so TurnStarted arrives through
			// the event stream (eliminates the race where the host emits it
			// before the TUI is subscribed).
			if prompt := f.ConsumePendingContinuation(); prompt != "" {
				if _, err := f.SubmitInput(ctx, principal, core.SubmitInputRequest{
					SessionID: sid,
					Text:      prompt,
				}); err != nil {
					// SubmitInput failed (queue full or closing). The
					// handoff itself succeeded — the new session exists and
					// carries the context as a pinned message. Surface the
					// miss so the user can send the prompt themselves.
					programSend(startupNoteMsg{text: "· handoff complete — continuation could not auto-start (" + err.Error() + "); the context is pinned, send your next message"})
				}
			}
		})
	}
	// (Final layout reconciliation is the unconditional reflow() above —
	// the pre-apply snapshot is stale by this point, so the conditional
	// compare was removed.)
	// Force a full screen clear+repaint. The standard renderer diffs frames
	// line-by-line; after rotation the conversation is wiped and the layout
	// shifts, but lines that happen to match the previous frame (blank lines,
	// placeholder text in the input box) are skipped, leaving stale content
	// visible. ClearScreen makes the renderer erase everything and repaint
	// from scratch — the same effect as a resize, but without needing one.
	cmds = append(cmds, tea.ClearScreen)
	return m, cmds, true
}

// teaErrorMsg surfaces an asynchronous error (subscribe failure) through the
// event loop as a display note.
type teaErrorMsg struct{ err error }

// programSend is the tea.Program's Send, installed by the bootstrap once the
// program is constructed (TUI-package-local replacement for main.go's
// globalProg — it never leaves this package).
var programSend func(tea.Msg)

// SetProgramSend installs the program's Send function. Called from the TUI
// bootstrap (main.go) right after tea.NewProgram.
func SetProgramSend(send func(tea.Msg)) { programSend = send }
