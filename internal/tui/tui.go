package tui

import (
	"context"
	"fmt"
	"github.com/treeol/wakil/internal/timeline"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/core"
	"github.com/treeol/wakil/internal/core/event"
	"github.com/treeol/wakil/internal/core/sessionclient"
	"github.com/treeol/wakil/internal/proxy"
	"github.com/treeol/wakil/internal/tools"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

type agentState int

const (
	stateIdle agentState = iota
	stateStreaming
	stateConfirm
	stateCompacting
	stateWaiting // turn suspended on async work — input-enabled
)

// queuedPrompt is a single mid-turn queued prompt. Text-only for now; the struct
// is future-proof (can add images field later).
type queuedPrompt struct {
	text       string
	enqueuedAt time.Time
}

// runningToolState tracks the currently-executing tool for the status line.
// Set by ToolStartMsg, cleared by ToolResultMsg (matched by ToolCallID).
type runningToolState struct {
	toolCallID string
	name       string
	command    string
}

// completedToolLine is one entry of the per-turn tool trail: the prebuilt
// plain-text summary (from the ToolCallCompleted event's ToolLine) plus its
// status and structured metrics, kept for the turn-end collapsed summary/ledger.
type completedToolLine struct {
	name         string
	line         string
	ok           bool
	class        string
	target       string
	addedLines   int
	removedLines int
	durationMs   int64
	errSnippet   string
}

type turnLedger struct {
	entries []completedToolLine
}

// pendingApprovalState is the wiring-path confirm gate: the approval the TUI
// is currently rendering, identified by its domain ApprovalID. Key answers
// go through facade.RespondToApproval (data-only — no response channel).
type pendingApprovalState struct {
	approvalID    string
	toolName      string
	headline      string
	detail        string
	readAction    bool
	grantEligible bool // agent-computed; the [g] choice renders from this
	// itemIndex is a hint into *m.items for the confirm block appended when
	// ApprovalRequested arrived; always verified against convItem.approvalID.
	// -1 when unset or not appended.
	itemIndex int
}

// sideQuestionState tracks a running side-question stream for the TUI.
type sideQuestionState struct {
	buf  *strings.Builder
	opID sessionclient.OpID // correlates progress/completion to the correct question
}

// Layout metrics shared by sizes() and View(). In Lip Gloss a border adds 2 to
// each dimension (1 per side), so a bordered box's outer size = inner + 2*border.
const (
	// borderW is the horizontal cost of a 1-cell border (2 cols: left+right).
	// Used for the input box (View) and the conversation viewport (sizes).
	borderW = 2
	// borderH is the vertical cost of a 1-cell border (2 rows: top+bottom),
	// applied to the input box and the conversation viewport.
	borderH = 2
)

// Chrome widths: horizontal pixels consumed by border + padding around content.
const (
	// promptBarW is the width of the left prompt bar ("┃ ") drawn by View in
	// front of every textarea row (the textarea's own Prompt is empty so the bar
	// colour can follow the AUTO state — see renderInputRows).
	promptBarW = 2
	// textareaChromeW is the horizontal chrome around the textarea: input border
	// (borderW) + the prompt bar (promptBarW). The textarea is
	// m.width - textareaChromeW - promptBarW wide (the same 2-col slack the old
	// built-in prompt layout left).
	textareaChromeW = borderW + promptBarW
)

// maxSubTabs bounds how many subagent tabs are retained; once exceeded, the
// oldest finished tabs (never the running or currently-viewed one) are pruned.
const maxSubTabs = 12

// subTabAutoCloseDelay is how long after a subagent tab becomes done before it
// is auto-closed (if the user is not currently viewing it). One-shot timer
// armed in the SubagentDoneMsg handler.
const subTabAutoCloseDelay = 30 * time.Second

// pasteSuppressWindow is how long key events are swallowed after a binary
// paste is detected mid-stream. Fragments of one paste arrive within
// microseconds of each other; 150ms is far beyond any inter-fragment gap
// while short enough that real typing resumes almost immediately. Each
// swallowed event extends the window, so a long paste tail stays covered.
const pasteSuppressWindow = 150 * time.Millisecond

// pasteIdleScanGap is the idle delay before the catch-all binary-paste
// scanner runs on the full textarea content. Short (100ms): the paste lands
// essentially instantly, so the garbage is visible for at most a blink
// before the scanner cuts it and the chip replaces it.
const pasteIdleScanGap = 100 * time.Millisecond

// pasteReadInFlightTimeout is the maximum time pasteReadInFlight can stay
// true. If the clipboardImageMsg doesn't arrive within this duration (e.g.
// the clipboard backend hangs), the flag is force-cleared in the key
// suppression branch so the keyboard unwedges. Set well above the worst-case
// clipboard read time (3 backends × (3s timeout + 1s WaitDelay) = 12s).
const pasteReadInFlightTimeout = 15 * time.Second

// pasteCollapseMinLines is the minimum line count for a pasted text block to
// be collapsed into a "[Pasted text +N lines]" placeholder. Short pastes
// (1–2 lines) flow into the textarea unchanged — they're typically typing
// corrections or short snippets the user wants to see inline. Multi-line
// blocks (3+) are collapsed to keep the input area readable.
const pasteCollapseMinLines = 5

// pasteBurstGap is the idle gap that marks the end of a fragmented (non-
// bracketed) paste burst. A burst starts when key events arrive faster than
// one per pasteBurstMinGap and ends when no further event arrives within
// pasteBurstGap — at which point the accumulated text is collapsed into a
// placeholder if it meets the line threshold. Fast human typing can reach
// ~10 chars/sec (100ms/char), so the start gate is tighter than the end gap.
const pasteBurstGap = 250 * time.Millisecond

// pasteBurstMinGap is the maximum inter-key interval for an event to count
// as part of a burst. Human typing rarely sustains below ~40ms/char.
const pasteBurstMinGap = 40 * time.Millisecond

// pasteBurstMinRunes is the minimum accumulated rune count before a burst is
// even considered for collapse — guards against fast two-key combos.
const pasteBurstMinRunes = 40

// armWindow is how long a quit/cancel confirmation arm stays live after the
// first press of a destructive key. A second confirming press within the window
// performs the armed action; any other key, or the window elapsing, dismisses
// it. Long enough to confirm deliberately, short enough to feel transient.
const armWindow = 2500 * time.Millisecond

// armKind identifies which destructive action is armed for confirmation.
type armKind int8

const (
	armNone   armKind = iota // no arm active
	armQuit                  // a quit (idle ctrl+c / ctrl+d) is awaiting a 2nd press
	armCancel                // a turn-cancel (esc / ctrl+c) is awaiting a 2nd press
	armStopBg                // a background-job stop (alt+w) is awaiting a 2nd press
)

// itemKind tags each committed conversation entry for visual rendering.
type itemKind int8

const (
	iUser itemKind = iota // user turn
	iAsst                 // assistant response (may include tool result lines)
	iSys                  // actionable system notes: errors, confirms, warnings, consent, workflow state
	iDiag                 // transient diagnostic notes: collapsed-thought lines, compaction telemetry
)

// convItem is one committed (non-streaming) conversation entry.
// text is pre-styled and may contain ANSI escape codes; it is word-wrapped
// at render time so it reflows correctly on terminal resize.
type convItem struct {
	kind itemKind
	text string

	// routineStartup marks a startup notice whose key pills are surfaced in the
	// row-0 header bar; hidden in OutputModeSimple at render time so Alt+V
	// toggles preserve the original transcript line verbatim.
	routineStartup bool

	// Approval collapse identity and structured receipt (untruncated).
	// approvalID tags the confirm item appended by KindApprovalRequested.
	// When resolved, approvalReceipt/approvalStatus are populated in place so
	// OutputModeSimple renders a 1-line tree-connected receipt while
	// OutputModeDebug can keep the original text or render the receipt.
	approvalID      string
	approvalReceipt string
	approvalStatus  string

	// Render cache: committed items are immutable, so the (formatted, wrapped)
	// output is reused across refreshViewport calls and recomputed only when the
	// width or outputMode changes. Matters because iAsst markdown rendering isn't cheap.
	cache     string
	cacheW    int
	cacheMode config.OutputMode

	ledger *turnLedger
}

// escapeBox is the heap-shared box for the pending OSC 52 escape. The
// model is a value type and View() is a value receiver, so a plain []byte
// field cannot be cleared by View() across copies (the clear would be
// lost when the copy is discarded, and the next View() on the caller's
// model would re-emit the same escape on every frame). The box survives
// copies the way items (*[]convItem) does.
type escapeBox struct {
	payload []byte
}

func newEscapeBox(payload []byte) *escapeBox { return &escapeBox{payload: payload} }

func (m *tuiModel) setPendingEscape(payload []byte) {
	if m.pendingEscape == nil {
		m.pendingEscape = newEscapeBox(payload)
		return
	}
	m.pendingEscape.payload = payload
}

func (m *tuiModel) clearPendingEscape() {
	if m.pendingEscape == nil {
		return
	}
	m.pendingEscape.payload = nil
}

// pendingEscapeBytes returns the current pending escape payload, or nil.
func (m tuiModel) pendingEscapeBytes() []byte {
	if m.pendingEscape == nil {
		return nil
	}
	return m.pendingEscape.payload
}

type tuiModel struct {
	cancel     context.CancelFunc
	cancelling bool // true after first Ctrl+C, until the turn completes
	// flushOnCancel is set when the user sends a prompt while stateWaiting:
	// the suspended turn is cancelled and this flag tells finishWiringTurn
	// to flush the queued prompt as a new turn when the cancellation completes.
	flushOnCancel bool

	// asyncProgress is the latest progress snapshot for pending async ops
	// while the turn is suspended (stateWaiting). Updated on
	// KindAsyncProgress events; rendered in the status line so the user
	// sees what each pending op is doing instead of a static "waiting" label.
	asyncProgress []event.AsyncProgressItem

	// facade/manager/principal (m4b): the agent-free conversation surfaces.
	// During the staged migration the facade is authoritative for reads that
	// have been migrated (Snapshot/Info); app remains for the un-migrated
	// send/turn paths until stage 3 removes it. facade is nil in tests that
	// construct the model directly with only an App (compat shim below).
	facade    sessionclient.Facade
	manager   sessionclient.ConversationManager
	principal core.Principal
	// bootStatus is the one-line "what is still starting" text overlaid on the
	// last row of the conversation pane while the real conversation is being
	// built. Only the start-up model (see loading.go, facade == nil) sets it.
	bootStatus string
	// splashGone is set by the first keystroke in the input (or at once for a
	// resumed conversation) and ends the splash. Nothing else dismisses it: not
	// the swap from the start-up model, not the session becoming ready, not a
	// start-up note, a status change or a resize.
	splashGone bool
	// sessionID is the CURRENT facade's session ID, cached at attach and
	// rotation time. It guards the event switch against stale pump deliveries
	// from a prior conversation (never re-fetched per event — a Snapshot call
	// copies the whole conversation).
	sessionID event.SessionID
	// rotating is true while a rotation Cmd is in flight: sends and commands
	// are hard-rejected until the rotationMsg swaps the facade (set in Update,
	// never from the Cmd goroutine — Bubble Tea models are not thread-safe).
	rotating bool
	// rotationStart/rotationKind back the status-zone rotation label
	// ("• handing off… 12s"). Set together with rotating by beginRotate,
	// cleared in applyRotation. rotationStart is zero when not rotating.
	rotationStart time.Time
	rotationKind  rotateKind
	// rotationNoteShown dedupes the "rotation in progress — please wait"
	// note printed on blocked plain sends (one note per rotation).
	rotationNoteShown bool

	// outputMode is snapshotted once at construction (startup-only). It is
	// immutable for the life of the model — see NewTUIModel. Kept immutable so
	// the prefix/convItem render caches need not be mode-keyed.
	outputMode config.OutputMode

	// clipboardMode is the configured copy transport (startup-only, from
	// ClientSnapshot.ClipboardMode). See tui_select.go for how it's applied.
	clipboardMode config.ClipboardMode

	// nativeSel tracks terminal-selection mode: when active, application
	// mouse reporting is disabled (tea.DisableMouse) so the terminal's native
	// click-drag selection works. Toggled with alt+t; see tui_copy.go.
	nativeSel nativeSelectionState

	// queuedPrompts is a FIFO of plain-text prompts submitted mid-turn. Flushes
	// as the next user turn(s) when the model is truly idle (no workflow
	// auto-continuation, no error/cancel). Pure TUI-side — no agent-goroutine
	// shared state.
	queuedPrompts []queuedPrompt

	// runningTool tracks the currently-executing tool for the status line.
	// Set by ToolStartMsg, cleared by ToolResultMsg (matched by ToolCallID) or
	// AgentDoneMsg. Pure TUI-side.
	runningTool *runningToolState
	// lastTool persists the most recent tool's info so the dedicated tool-activity
	// row stays visible with the last tool's text between tool calls (after a
	// result arrives but before the next tool starts). Cleared on AgentDoneMsg
	// (turn end). Set alongside runningTool on ToolStartMsg.
	lastTool *runningToolState

	// turnToolTrail records this turn's completed tool calls for the compact
	// in-place tool display: each completion replaces the previous line in
	// the tail (the count prefixes it), and turn end commits ONE collapsed
	// summary line instead of one line per call. Cleared in
	// clearWiringTurnState.
	turnToolTrail []completedToolLine

	// pendingToolErrs counts non-ok completions this turn (errors + declines)
	// so the turn-end collapsed summary can flag them.
	pendingToolErrs int

	// sideQuestion tracks a running side-question stream (/ask command).
	// nil when no side question is active. The cancel function aborts the
	// stream when the user hits Esc or the main turn ends.
	sideQuestion       *sideQuestionState
	sideQuestionCancel context.CancelFunc

	// pendingAutoGrant / pendingDestructiveGrant track a deferred /auto grant
	// requested mid-turn (OFF→ON). A mid-turn grant is NOT applied immediately
	// — it would auto-approve tools the user hasn't seen yet. Instead it is
	// deferred to the next true idle (AgentDoneMsg, no workflow continuation,
	// no error), where it is applied before flushing queued prompts. A second
	// /auto mid-turn cancels a pending grant (toggle parity). Pure TUI-side.
	pendingAutoGrant        bool
	pendingDestructiveGrant bool

	vp    lineViewport
	ta    textarea.Model
	state agentState

	// emojiFeather caches terminal capability for the U+1FAB6 brand glyph (🪶).
	// Initialized once in NewTUIModelWithFacade; tests may override directly.
	emojiFeather bool

	// startupPills stores structured startup-note facts surfaced as quiet pills
	// in the persistent row-0 header bar.
	startupPills startupHeaderPills

	// pendApproval is the confirm gate (m4b): the pending ApprovalRequested
	// event, answered through facade.RespondToApproval. Non-nil while
	// state == stateConfirm.
	pendApproval *pendingApprovalState

	// followBottom tracks whether the viewport should auto-follow new content
	// to the bottom. It is a persistent user-intent latch, NOT recomputed from
	// geometry each render (the old `AtBottom()`-before-SetContent check was
	// fragile: content growth changed maxYOffset between the check and the
	// render). Set true initially; disengaged when the user scrolls up; re-engaged
	// when they scroll back to the bottom or start a new turn. See
	// updateViewport (the scroll-latch helper) and refreshViewport.
	followBottom bool

	// When the in-flight turn started; used to chime only on turns long enough
	// to be worth notifying about. Zero between turns.
	turnStart time.Time

	// tps is the live token/sec decode estimate shown in the status line while
	// streaming. Set from agent.TokRateMsg, cleared when the turn ends.
	tps float64

	// lastTps persists the last measured t/s across turns so the status line
	// can show it at idle too (dimmed). Reset on session start/rotation.
	lastTps float64

	// Pointer to slice so Bubble Tea's value-copy model contract doesn't
	// cause diverging copies (same reason convBuf was *strings.Builder).
	items *[]convItem

	// In-flight SSE content; committed to items on turn end or confirm gate.
	streaming *strings.Builder
	// pacer smoothly drains incoming assistant deltas into streaming on a
	// steady Bubble Tea tick cadence; zero delay on flushStreaming boundaries.
	pacer streamPacer

	// reasoning accumulation state (reasoning, reasoningDone, reasoningExpanded).
	// Extracted to reasoning_model.go (WP-6.6); embedded so selector access is
	// unchanged. reasoning stays *strings.Builder — see file for the copy invariant.
	reasoningModel

	// Mouse text selection over the conversation pane (see tui_select.go).
	sel selection
	// settleOffset is the plainLines-space offset pinned on release
	// (see tui_select.go: the release handler). The windowed-drag
	// optimization leaves the viewport in page space during a drag;
	// the post-release full-content restore anchors here so the copy
	// notice's reflow does not re-anchor the window's first line.
	settleOffset    int
	settleOffsetOK  bool
	plainLines      []string // ANSI-stripped view content (with box borders), for mouse coordinate mapping
	plainLinesNoBox []string // ANSI-stripped content without box borders, for clean clipboard copy
	flash           string   // transient status shown in the input border (e.g. "copied ✓")

	// lastCopyID is the highest copiedMsg id accepted (stale-result guard).
	// copyToClipboard stamps each request with a monotonically increasing id.
	lastCopyID uint64

	// pendingEscape holds a raw terminal escape sequence prepended to the
	// NEXT View() frame only. Used for OSC 52 clipboard writes: the escape
	// must go through the renderer's synchronized output, not a direct
	// os.Stdout write from a Cmd goroutine (which races with the renderer
	// in alt-screen mode). It is cleared by View() after the first frame
	// that carries it — one copy action, one delivery, not one per frame
	// (Part 3, L5). Cleared by any KeyMsg alongside flash as well.
	//
	// It is a pointer into a shared box (see escapeBox below) because the
	// model is a value type and View() has a value receiver: mutating a
	// []byte field in View() would be lost when the copy is discarded,
	// and the NEXT View() on the original model would re-emit the same
	// escape forever. The box survives the copies the way items does
	// (items is *[]convItem, same reason).
	pendingEscape *escapeBox

	// Double-press gate for destructive keys (quit / turn-cancel). The first
	// press of ctrl+c/ctrl+d (idle) or esc/ctrl+c (streaming) arms the action
	// and shows a banner; a second confirming press within armWindow performs
	// it. armKey records which key armed it (quit = same-key confirm; cancel =
	// esc or ctrl+c confirms). armSeq is a generation counter so a stale
	// armTickMsg from a superseded arm can't clear a newer one. armUntil zero
	// means no arm is active.

	// Double-press gate for destructive keys (quit / turn-cancel). The first
	// press of ctrl+c/ctrl+d (idle) or esc/ctrl+c (streaming) arms the action
	// and shows a banner; a second confirming press within armWindow performs
	// it. armKey records which key armed it (quit = same-key confirm; cancel =
	// esc or ctrl+c confirms). armSeq is a generation counter so a stale
	// armTickMsg from a superseded arm can't clear a newer one. armUntil zero
	// means no arm is active.
	armKind   armKind
	armKey    string
	armTarget string
	armUntil  time.Time
	armSeq    int

	// imageChips tracks the placeholder strings (e.g. "[image: clipboard:png
	// · 1.8 MB]") inserted into the text input for clipboard-attached images.
	// At send time, chips still present in the input are stripped from the
	// outgoing text; chips the user deleted detach the corresponding pending
	// image. Cleared on send and on /new. Pointer to slice for the same
	// Bubble Tea value-copy reason as items.
	imageChips *[]string

	// pasteReadInFlight is true while a binary-paste clipboard read is pending.
	// Tail fragments of the same paste keep arriving while the read runs (the
	// terminal delivers a large paste over hundreds of ms, slower than the
	// fixed suppression window can cover) — while set, ALL key events are
	// swallowed exactly like the suppression window, and the window itself is
	// kept alive. Cleared by clipboardImageMsg (success or failure), or
	// automatically when pasteReadInFlightDeadline passes (defensive: if the
	// clipboard read hangs or the message is lost, the keyboard unwedges).
	pasteReadInFlight bool

	// pasteReadInFlightDeadline is the absolute time after which
	// pasteReadInFlight is force-cleared. Set when pasteReadInFlight is set
	// to true; checked in the key-suppression branch.
	pasteReadInFlightDeadline time.Time

	// pasteRestoreArmed gates restorePasteStashMsg: set when a failed
	// clipboard read defers the cut-text restore until the paste tail drains.
	pasteRestoreArmed bool

	// pasteSuppressUntil, when in the future, swallows ALL key events (except
	// ctrl+c) — set right after a binary paste is detected mid-stream. A
	// fragmented binary paste keeps delivering KeyMsg events after detection:
	// printable runs arrive as KeyRunes bursts and stray control bytes are
	// decoded as control keys (0x0D becomes "enter", which would SEND the
	// garbage). Each swallowed event extends the deadline, so the window
	// covers the whole tail of the paste regardless of its length.
	pasteSuppressUntil time.Time

	// pasteCutStash holds the text that was cut from the input when a binary
	// paste is detected. If the clipboard read then FAILS (false positive:
	// the "garbage" was real text, e.g. a pasted hexdump analysis), the cut
	// text is restored to the input instead of being lost. Cleared when the
	// clipboard read succeeds.
	pasteCutStash string

	// pasteBurst* track a fragmented (non-bracketed) paste burst: runes
	// accumulate while key events arrive faster than pasteBurstMinGap; when
	// the burst goes quiet for pasteBurstGap, pasteBurstTickMsg collapses the
	// accumulated text into a placeholder. start marks where in the textarea
	// the burst text begins (rune index), seq is the burst generation used to
	// invalidate stale ticks, and lastKey is the last event time.
	pasteBurstRunes int
	pasteBurstStart int
	pasteBurstSeq   int
	pasteBurstLast  time.Time
	// pasteBurstPh is the live placeholder of an eagerly-collapsed burst:
	// once a burst crosses the collapse threshold it is replaced by a
	// placeholder IMMEDIATELY (no quiet-gap wait), and later fragments of
	// the same burst are folded into the stash and the placeholder is
	// regenerated with the updated line count. Empty when no burst has
	// been collapsed yet.
	pasteBurstPh string

	// pasteIdleScanArmed guards the idle binary-paste scan (pasteIdleTickMsg):
	// only one tick is in flight at a time; re-armed after each firing.
	pasteIdleScanArmed bool

	// pasteStash maps collapsed-paste placeholders to their original full text.
	// When a large text paste arrives (bracketed paste, non-binary), the full
	// text is stashed here and a compact "[Pasted text +N lines]" placeholder
	// is inserted into the textarea instead — so the input area stays readable.
	// At send time the placeholder is expanded back to the full text before the
	// prompt is submitted. Cleared on send and on /new.
	pasteStash map[string]string

	// Prefix cache: the rendered + stripped committed items (everything except the
	// live streaming tail). Rebuilt only when items change or the viewport resizes,
	// not on every streaming chunk. prefixDirty marks that a full rebuild is needed.
	prefixStyled     string
	prefixLines      []string // pre-split lines of prefixStyled (rebuilt only with prefixStyled)
	vpLinesBuf       []string // reusable backing slice for prefixLines + tail lines
	plainLinesBuf    []string // reusable backing slice for prefixPlain + tailPlain
	plainLinesNoBoxB []string // reusable backing slice for prefixPlainNoBox + tailPlainNoBox
	prefixPlain      []string
	// prefixPlainNoBox is the plain text mirror without box borders — used
	// for clean clipboard copy. prefixPlain (with borders) is used for mouse
	// coordinate mapping and highlighting.
	prefixPlainNoBox []string
	prefixDirty      bool
	prefixW          int // width at which prefixStyled was built

	// "@" file-mention autocomplete picker (see complete.go).
	comp completionState

	// Interactive session browser opened by bare "/resume" (see resume_picker.go).
	resumePicker resumePickerState

	// Subagent tab state (subTabs, subCur, subSeq). Extracted to subagent_model.go
	// (WP-6.6); embedded so selector access is unchanged.
	subAgentModel

	width, height int
	ready         bool

	// dotPhase cycles 0-3 while the agent is busy, driving the pulsing dot.
	// Reset to 0 when idle; the tick self-terminates (no re-arm when idle).
	dotPhase int
	// brailleGrid holds the 16-bit 4x4 subpixel Braille dot matrix when active.
	brailleGrid uint16
	// braillePRNG holds the 64-bit splitmix PRNG state for organic Braille drift.
	braillePRNG uint64
	// brailleCapsule tracks the phosphor spark field across the 17 cells.
	brailleCapsule brailleCapsuleState
	// dotArmed guards the activity-dot tick against duplicate chains. Set true
	// whenever a tick is armed, cleared at the start of dotTickMsg handling
	// before deciding whether to re-arm, and cleared on turn end / rotation
	// when no rotation or active job tab remains. Prevents N concurrent tick
	// loops from overlapping turn/job starts.
	dotArmed bool
	// dotTickGen is a monotonic generation counter paired with dotTickMsg.gen
	// so stale in-flight ticks from a prior turn cannot clear dotArmed or
	// advance a newly armed turn's chain.
	dotTickGen uint64
	// hadTurn is set after the first agent.AgentDoneMsg so the status line can show
	// "awaiting input" instead of silent idle.
	hadTurn bool

	// deferredPending is true from the first prompt until the deferred startup
	// (endpoint probe + hisn reconcile) finishes. While it is true and the
	// effective model is empty, the status line shows "…" for the model field.
	deferredPending bool

	// refreshDirty marks that the streaming tail has grown since the last
	// refreshViewport() call. Delta handlers (KindMessageDelta,
	// KindReasoningDelta) set this and arm a refresh tick instead of calling
	// refreshViewport() synchronously — throttling the O(tail) per-chunk work
	// (wrapAnsi, ansi.Strip, lipgloss render, strings.Split) to ~30fps.
	// refreshViewport() clears it. All non-delta callers (addItem, reflow,
	// flushStreaming, approval, rotation, etc.) call refreshViewport() directly,
	// which both renders immediately and clears the dirty flag.
	refreshDirty bool
	// refreshArmed guards the refresh tick against duplicate chains, following
	// the same pattern as dotArmed. Set true when a tick is armed; cleared by
	// the tick handler. Direct refreshViewport() calls do NOT clear this — the
	// outstanding tick arrives, finds refreshDirty=false, and becomes a no-op
	// (clearing refreshArmed). This avoids the "disarming is not cancellation"
	// problem: a previously scheduled tea.Tick cannot be cancelled, but with
	// refreshDirty as the gate, a stale tick is harmless.
	refreshArmed bool
	// refreshSeq is a generation counter for stale-tick protection across turn
	// boundaries. Each armed tick captures the current seq; the tick handler
	// rejects mismatches. clearWiringTurnState increments it so a tick armed
	// during turn A cannot clear refreshArmed or render during turn B.
	refreshSeq int

	// resizePending: a width change arrived and the committed-prefix
	// re-wrap was deferred (resizeReflowMsg armed, seq-guarded).
	// The resize frame itself keeps the old-width rendering so it
	// costs ~0; the tick performs the full re-wrap once, coalescing
	// a resize burst. A refresh arriving while pending rebuilds
	// the prefix early (correct, just not deferred) — the pending
	// re-wrap is only an optimisation for resize bursts.
	resizePending bool
	resizeSeq     int // generation guard for resizeReflowMsg ticks

	// vpContentVer bumps at every vp.SetContent call site in this
	// package. Together with the viewport offset/size it keys the
	// conversation-pane render cache in view() (Part B4): a
	// keypress re-rendered the pane (vp.View + border) for ~0.7 MB
	// of allocations per frame although the pane only changes when
	// content is installed or the offset moves.
	vpContentVer int
	// convCacheBox is heap-shared (like escapeBox): View has a
	// value receiver, so the pane cache must live behind a pointer
	// to survive into the next frame's model copy.
	convCacheBox *convPaneCache

	// Input history for UP/DOWN navigation (most-recent entry first).
	// Extracted to history_model.go (WP-6.6); embedded so selector access is unchanged.
	historyModel

	// Reverse-incremental search (Ctrl+R) state. Extracted to search_model.go
	// (WP-6.6); embedded so selector access is unchanged.
	searchModel

	// On-demand info panel (replaces the removed right sidebar, WP-9.1). Named
	// field (not embedded) because its only field, active, is too generic to
	// promote safely alongside the other embedded models. See info_panel.go.
	infoPanel infoPanelModel
}

// subTabKind discriminates the two tab types sharing the subTabs slice.
// Identity is disjoint: subagent tabs route/close by chatID; async-job tabs by
// opID. A tab has exactly one kind and one identity key.
type subTabKind uint8

const (
	subTabSubagent subTabKind = iota
	subTabAsyncJob
)

// subTab holds the state of one dispatched subagent or async job, used to render
// its tab in the main pane and its info in the info panel.
type subTab struct {
	kind         subTabKind // subagent (default) or async job
	n            int
	task         string
	chatID       string           // identity for subagent tabs
	opID         string           // identity for async-job tabs (op-N)
	backend      string           // resolved backend (from SubagentStartMsg.Backend)
	usedBackend  string           // actual backend from last response (SubagentDoneMsg.UsedBackend)
	costUSD      float64          // child's priced cost, folded into the parent tracker (SubagentDoneMsg.CostUSD)
	buf          *strings.Builder // tool-call lines + final JSON output (subagent) or job result preview (async job)
	grounding    []proxy.GroundingEntry
	ctxSize      int
	hardMaxBytes int
	filesChanged []string  // mechanical record of canonical paths touched (edit-tier only)
	capability   string    // "discovery", "edit", or "tools" — drives the sidebar tool list (from Start)
	model        string    // child's resolved model (from Start)
	toolNames    []string  // tool names for the sidebar (tools-tier only; nil for discovery/edit — hardcoded)
	active       bool      // worker acquired a parallelism slot (queued → running); async jobs start active
	done         bool      // authoritative done (SubagentDoneMsg / AsyncJobDoneMsg received)
	finished     bool      // display-only early done (SubagentFinishedMsg received)
	finishedAt   time.Time // when SubagentFinishedMsg arrived (for timestamped display)
	finStatus    string    // status from SubagentFinishedMsg: "ok"/"incomplete"/"failed"/"declined"
	finCostUSD   float64   // child's own total from SubagentFinishedMsg (display-only)
	finFilesN    int       // count of files changed from SubagentFinishedMsg
	finPreview   string    // summary preview from SubagentFinishedMsg
	finErr       string    // non-empty if the subagent/job failed (timeout, panic, refusal) — from Done

	// statusLines counts live status lines appended to buf by AsyncJobChunkMsg
	// (async-job tabs only). Bounds the tab buffer independently of panel size.
	statusLines int

	// Live background-job metadata and 64 KiB tail snapshot state.
	jobID         string
	command       string
	pid           int
	startedAt     time.Time
	exitCode      int
	exitKnown     bool
	contentRev    uint64 // incremented when buffered tail/status updates are flushed or on completion
	contentDirty  bool   // buffered AsyncJobProgress waiting for next frame-pacer tick
	lastTailRev   uint64 // highest Revision seen from event.AsyncJobProgress
	hasLiveTail   bool
	tailText      string
	tailTruncated bool

	// Dedicated subtab scroll state.
	scrollOffset int  // lines scrolled up from bottom (0 = pinned to bottom)
	followBottom bool // auto-follow live tail

	// Render cache for renderSubTabContent. Invalidated when contentRev, buf length, scrollOffset, or vpW changes.
	cachedLines     []string
	cacheVpW        int
	cacheContentRev uint64
	cacheBufLen     int
}

// pruneSubTabs caps the retained subagent tabs at max, dropping the oldest
// finished tabs first. Running tabs (done == false) and the currently-viewed
// tab (focusN) are always kept, so a long-lived session can't accumulate tabs
// without bound nor lose a live stream or the one the user is watching. With
// parallel dispatch several tabs may be running at once — all are protected.
// A tab that is finished (display-only early event) but not yet done
// (authoritative SubagentDoneMsg pending) is protected in the FIRST pass (only
// done tabs are dropped). But if there aren't enough done tabs to reach the cap,
// a second pass may drop finished-but-not-done tabs as a last resort (still
// never running or focused tabs) — see the fallback loop below.
func pruneSubTabs(tabs []*subTab, focusN, max int) []*subTab {
	if len(tabs) <= max {
		return tabs
	}
	drop := len(tabs) - max
	kept := make([]*subTab, 0, len(tabs))
	for _, t := range tabs {
		if drop > 0 && t.done && t.n != focusN {
			drop--
			continue
		}
		kept = append(kept, t)
	}
	// If not enough done tabs were droppable, drop finished (but not done) tabs
	// as the next priority — still protecting running and focused tabs.
	// Iterate the survivors from pass 1 (kept), NOT the original tabs —
	// re-iterating tabs would re-encounter done tabs already dropped in pass 1,
	// wasting drop slots and re-adding them to the result (exceeding max).
	if drop > 0 {
		filtered := kept[:0]
		for _, t := range kept {
			if drop > 0 && t.finished && !t.done && t.n != focusN {
				drop--
				continue
			}
			filtered = append(filtered, t)
		}
		kept = filtered
	}
	return kept
}

// tabIndexByN maps a subtab sequence number to its slice index, or -1 (main
// tab) when n is 0 or no longer present.
func tabIndexByN(tabs []*subTab, n int) int {
	if n == 0 {
		return -1
	}
	for i, t := range tabs {
		if t.n == n {
			return i
		}
	}
	return -1
}

// hasActiveJobTab reports whether any async-job tab is still running (not done).
// Used to keep the pulse tick alive while a detached Mashūra job runs after the
// main agent has gone idle.
func (m tuiModel) hasActiveJobTab() bool {
	for _, t := range m.subTabs {
		if t.kind == subTabAsyncJob && !t.done {
			return true
		}
	}
	return false
}

// asyncJobStatusLinesMax caps live status lines appended to an async-job tab via
// AsyncJobChunkMsg, bounding the tab buffer independently of panel size/mode.
const asyncJobStatusLinesMax = 64

// appendAsyncJobStatus appends one status line to an async-job tab, enforcing the
// per-tab status-line cap (excess lines are dropped). The line must already be
// single-line, sanitized and bounded (agent renders it).
func appendAsyncJobStatus(t *subTab, text string) {
	if t.statusLines >= asyncJobStatusLinesMax || text == "" {
		return
	}
	if t.buf.Len() > 0 {
		t.buf.WriteByte('\n')
	}
	t.buf.WriteString(text)
	t.statusLines++
}

// newBaseModel builds the shell model (textarea, viewport, embedded state
// models). NewTUIModelWithFacade fills in the conversation surfaces and
// hydrates the view.
func newBaseModel() tuiModel {
	ta := textarea.New()
	ta.Placeholder = "type a task… (Enter=send, Shift+Enter=newline, /help)"
	ta.ShowLineNumbers = false
	ta.Prompt = "" // the "┃ " bar is drawn by renderInputRows
	ta.CharLimit = 0
	ta.SetWidth(80)
	ta.SetHeight(inputRowsNormal)
	// Color the input text and placeholder in Concept C warm tokens.
	ta.FocusedStyle.Placeholder = lipgloss.NewStyle().Foreground(tokenTextDim)
	ta.BlurredStyle.Placeholder = lipgloss.NewStyle().Foreground(tokenTextDim)
	ta.FocusedStyle.Text = lipgloss.NewStyle().Foreground(tokenPaper)
	ta.BlurredStyle.Text = lipgloss.NewStyle().Foreground(tokenPaper)
	ta.FocusedStyle.CursorLine = lipgloss.NewStyle().Foreground(tokenPaper)
	ta.BlurredStyle.CursorLine = lipgloss.NewStyle().Foreground(tokenPaper)
	ta.Focus()

	vp := newLineViewport(80, 20)
	// Restrict scroll keys to dedicated non-typing keys only. The default
	// keymap binds space, f, b, u, d, j, k, h, l and arrows — these all
	// conflict with normal textarea input when the user types while scrolled.
	vp.KeyMap = viewport.KeyMap{
		PageDown: key.NewBinding(key.WithKeys("pgdown")),
		PageUp:   key.NewBinding(key.WithKeys("pgup")),
		Up:       key.NewBinding(key.WithKeys("up")),
		Down:     key.NewBinding(key.WithKeys("down")),
	}
	items := make([]convItem, 0, 64)
	return tuiModel{
		outputMode:    config.OutputModeDebug,
		clipboardMode: config.ClipboardModeAuto,
		dotTickGen:    1,
		vp:            vp,
		ta:            ta,
		state:         stateIdle,
		followBottom:  true,
		items:         &items,
		streaming:     &strings.Builder{},
		imageChips:    &[]string{},
		subAgentModel: subAgentModel{
			subCur: -1,
		},
		reasoningModel: reasoningModel{
			reasoning: &strings.Builder{},
		},
		historyModel: historyModel{
			histIdx:      -1,
			inputHistory: loadHistory(),
		},
	}
}

// NewTUIModelWithFacade builds the model on the wiring path (m4b): the facade
// is the conversation surface, the manager owns rotation, and the App is
// reachable only through them. The initial view state hydrates from the
// facade's snapshot (resume path included).
func NewTUIModelWithFacade(f sessionclient.Facade, mgr sessionclient.ConversationManager, principal core.Principal) tuiModel {
	m := newBaseModel()
	m.facade = f
	m.manager = mgr
	m.principal = principal
	m.emojiFeather = supportsEmojiFeather(os.Getenv)

	snap := f.Snapshot()
	m.sessionID = snap.SessionID
	m.clipboardMode = snap.ClipboardMode
	if m.clipboardMode == "" {
		m.clipboardMode = config.ClipboardModeAuto
	}
	if config.OutputModeIsValid(snap.OutputMode) {
		m.outputMode = snap.OutputMode
	}
	if len(snap.Conv) > 0 {
		m.splashGone = true
		items := convItemsFrom(snap.Conv)
		resumeNote := sprint("· resumed session %s — %d messages", formatShortID(snap.ChatID), len(snap.Conv))
		if snap.Workflow != nil {
			resumeNote += " · workflow restored: " + snap.Workflow.Phase
		}
		items = append(items, convItem{kind: iSys, text: dim2(resumeNote)})
		m.items = &items
	}
	// Fresh start (no Conv): splash shows in the conversation pane; the
	// status line is hidden until the first message is sent.
	if f != nil {
		if info := f.Info(); info.InfoPanelOpen {
			m.infoPanel.active = true
		}
	}
	return m
}

// formatShortID mirrors agent.ShortID without the agent import.
func formatShortID(s string) string {
	if len(s) >= 8 {
		return s[:8]
	}
	return s
}

// snapshot returns the facade's ClientSnapshot on the wiring path. On the
// legacy path (facade nil — tests and the not-yet-migrated bootstrap) it
// returns a zero snapshot and ok=false; callers fall back to the old reads.
// ONE call site per read keeps the migration honest: no file reads App state
// on the wiring path after its stage lands.
func (m tuiModel) snapshot() (sessionclient.ClientSnapshot, bool) {
	if m.facade == nil {
		return sessionclient.ClientSnapshot{}, false
	}
	return m.facade.Snapshot(), true
}

func (m tuiModel) Init() tea.Cmd {
	if note := m.facade.ConsumeStartupNote(); note != "" {
		return tea.Batch(textarea.Blink, func() tea.Msg { return startupNoteMsg{text: note} })
	}
	return textarea.Blink
}

func (m tuiModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	// The pane render cache lives behind a pointer (View has a
	// value receiver); create the box here so it exists before the
	// first View and propagates via Update's return value.
	if m.convCacheBox == nil {
		m.convCacheBox = &convPaneCache{}
	}
	if checkPerf() {
		return m.updateTimed(msg)
	}
	return m.update(msg)
}

func (m tuiModel) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if timeline.Enabled() {
		defer timeline.Accum(fmt.Sprintf("tui update: %T", msg))()
	}
	var cmds []tea.Cmd

	switch msg := msg.(type) {

	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.sel = selection{} // re-wrap invalidates selection coordinates
		var resizeCmd tea.Cmd
		m, resizeCmd = m.reflowResize()
		if resizeCmd != nil {
			cmds = append(cmds, resizeCmd)
		}
		m.ready = true
		timelineOnce("first-frame", "prompt ready (first window size handled)")
		// The prompt is up: run the deferred startup work (provider probes,
		// hisn reconcile) in the background, then repaint when it lands.
		// Idempotent per facade. Guard against a nil facade (tests construct
		// the model without one).
		if m.facade != nil {
			if m.facade.RunDeferredStartup(func(note string) {
				if programSend != nil {
					programSend(deferredStartupDoneMsg{note: note})
				}
			}) {
				m.deferredPending = true
			}
		}

	case tea.MouseMsg:
		// Fast-path: cell-motion events with no active selection press are
		// irrelevant (hover is unused — only drag selection uses motion). Skip
		// handleMouse entirely and let the default forward handle wheel/other
		// mouse events. This avoids per-event function call overhead on
		// terminals that emit many motion events.
		if msg.Action == tea.MouseActionMotion && !m.sel.pressed {
			break
		}
		var handled bool
		var mCmd tea.Cmd
		m, handled, mCmd = m.handleMouse(msg)
		if mCmd != nil {
			cmds = append(cmds, mCmd)
		}
		if handled {
			// Consumed by text selection; don't also forward to the viewport
			// (which would scroll) or the textarea.
			return m, tea.Batch(cmds...)
		}

	case tea.KeyMsg:
		// Binary-paste suppression window: after a mid-stream binary paste is
		// detected (below), the remaining fragments of the same paste keep
		// arriving as key events — printable runs as KeyRunes bursts, stray
		// control bytes as control keys (a 0x0D decodes as "enter" and would
		// SEND the garbage). Swallow EVERYTHING while the window is open —
		// including ctrl+c, whose old passthrough let a paste tail carrying two
		// 0x03 bytes arm+confirm a quit inside the double-press window. The
		// double-press arm is the escape hatch now; the window is 150ms and
		// self-extending, so swallowing ctrl+c here is safe. Each swallowed
		// event extends the window, so it tracks the paste tail regardless of
		// length.
		//
		// pasteReadInFlight is bounded by pasteReadInFlightDeadline: if the
		// clipboard read hangs (unresponsive selection owner) or the message
		// is lost, the deadline force-clears the flag so the keyboard unwedges.
		if !m.pasteSuppressUntil.IsZero() {
			// Force-clear pasteReadInFlight if the deadline has passed.
			// Also clear the suppression window so the next key reaches the
			// textarea instead of being swallowed by the time-window branch.
			if m.pasteReadInFlight && !m.pasteReadInFlightDeadline.IsZero() && !time.Now().Before(m.pasteReadInFlightDeadline) {
				m.pasteReadInFlight = false
				m.pasteReadInFlightDeadline = time.Time{}
				m.pasteSuppressUntil = time.Time{}
			}
			if m.pasteReadInFlight || time.Now().Before(m.pasteSuppressUntil) {
				m.pasteSuppressUntil = time.Now().Add(pasteSuppressWindow)
				return m, tea.Batch(cmds...)
			}
			m.pasteSuppressUntil = time.Time{}
		}

		// Any keystroke dismisses an active selection and its highlight.
		before := m.effectiveStatusRows()
		if !m.splashGone {
			// The first keystroke removes the splash. Items that arrived while
			// it was up (a start-up note) become visible, which can add the
			// status row; the reflow below keeps the layout in step.
			m.splashGone = true
			m = m.reflowIfStatusHeightChanged(before)
			before = m.effectiveStatusRows()
		}
		m.flash = ""
		m.clearPendingEscape()
		if m.sel.active || m.sel.pressed {
			wasActive := m.sel.active
			m.sel = selection{}
			if wasActive {
				m.refreshViewport()
			}
		}

		// Double-press gate: any key that can't confirm the live arm dismisses
		// it. This runs BEFORE the picker branches below so picker-consumed keys
		// (arrows, tab, esc, …) also clear the arm — otherwise an arm could
		// survive intervening picker navigation and confirm later. Confirming
		// keys are left alone here and evaluated in handleKey.
		if m.armActive() && !m.armConfirms(msg.String()) {
			m.clearArm()
			m = m.reflowIfStatusHeightChanged(before)
		}

		// The resume picker owns input while open — checked before the "@"/"/"
		// completion picker since /resume closes that picker on open
		// (openResumePicker), so the two are never simultaneously active.
		// A handful of keys (ctrl+c/ctrl+d) are deliberately NOT consumed so
		// quitting the program still works with the picker open.
		if m.resumePicker.active {
			var rCmd tea.Cmd
			var rConsumed bool
			m, rCmd, rConsumed = m.handleResumePickerKey(msg)
			if rConsumed {
				// The picker is a modal over the conversation pane (no layout
				// rows), so opening, filtering and closing never reflow.
				if rCmd != nil {
					cmds = append(cmds, rCmd)
				}
				var taCmd tea.Cmd
				m.ta, taCmd = m.ta.Update(tea.Msg(nil))
				return m, tea.Batch(append(cmds, taCmd)...)
			}
			// Not consumed (e.g. ctrl+c/ctrl+d) — fall through to normal handling.
		}

		// The "@" picker swallows navigation/accept keys while it's open.
		prevActive := m.comp.active
		if newM, ok := m.handleCompletionKey(msg); ok {
			m = newM
			// Esc or accept-file closes the picker; reflow so the viewport reclaims
			// the rows the picker was occupying (same fix as the subagent tab bar).
			if m.comp.active != prevActive {
				m = m.reflow()
			}
			m = m.reflowIfStatusHeightChanged(before)
			var taCmd tea.Cmd
			m.ta, taCmd = m.ta.Update(tea.Msg(nil)) // keep blink; don't feed the key
			return m, tea.Batch(append(cmds, taCmd)...)
		}

		// Bracketed-paste interception: a bracketed paste arrives COMPLETE in
		// one KeyRunes event with Paste=true, so the whole-paste anchored
		// check applies. On match, stash the runes (restored if the clipboard
		// has no image) and read the real image.
		//
		// Deliberately Paste=true ONLY: non-bracketed pastes arrive as many
		// fragments, and intercepting a single matching fragment here would
		// swallow the signature-carrying piece while the rest of the garbage
		// flows into the textarea with nothing left for the accumulated scan
		// to recognize — the exact "garbage stays until Enter" failure mode.
		// Fragmented pastes are handled by the post-insert scan below.
		if msg.Paste && msg.Type == tea.KeyRunes && containsBinary(msg.Runes) {
			m.pasteCutStash = string(msg.Runes)
			m.pasteReadInFlight = true
			m.pasteReadInFlightDeadline = time.Now().Add(pasteReadInFlightTimeout)
			m.addItem(iSys, dim2("· binary paste detected: reading image from clipboard…"))
			m.refreshViewport()
			m = m.reflowIfStatusHeightChanged(before)
			return m, tea.Batch(append(cmds, readClipboardCmd())...)
		}
		// H8: bracketed paste that containsBinary missed — try the
		// position-independent binaryPasteStart on the paste content. This
		// catches pastes whose signatures were stripped by terminal
		// sanitization (containsBinary is position-anchored and misses them;
		// binaryPasteStart is position-independent).
		if msg.Paste && msg.Type == tea.KeyRunes && !containsBinary(msg.Runes) {
			if idx := binaryPasteStart(string(msg.Runes)); idx >= 0 {
				r := msg.Runes
				m.pasteCutStash = string(r[idx:])
				keep := strings.TrimRight(string(r[:idx]), " ")
				if keep != "" {
					m.ta.SetValue(keep)
					m.ta.CursorEnd()
				} else {
					m.ta.Reset()
				}
				m.pasteReadInFlight = true
				m.pasteReadInFlightDeadline = time.Now().Add(pasteReadInFlightTimeout)
				m.pasteSuppressUntil = time.Now().Add(pasteSuppressWindow)
				m.comp = computeCompletion(m.ta, m.compSources(), m.fetchSessionShortIDs)
				m.addItem(iSys, dim2("· binary paste detected: reading image from clipboard…"))
				m.refreshViewport()
				m = m.reflowIfStatusHeightChanged(before)
				return m, tea.Batch(append(cmds, readClipboardCmd())...)
			}
		}

		// Large-text-paste collapse: a bracketed paste (Paste=true) that is
		// NOT binary but IS multi-line (≥ pasteCollapseMinLines lines) is
		// collapsed into a compact "[Pasted text +N lines]" placeholder.
		// The full text is stashed in pasteStash and expanded back at send
		// time (Enter). This keeps the input area readable when pasting long
		// prompts, logs, or code blocks — the user sees a one-line summary
		// instead of the textarea exploding to 50+ lines. Short pastes (1–2
		// lines) flow into the textarea unchanged.
		//
		// Only bracketed pastes (Paste=true) are collapsed: non-bracketed
		// pastes arrive as fragmented KeyRunes bursts with Paste=false, and
		// collapsing individual fragments would lose their ordering. The
		// fragments accumulate in the textarea normally and the post-insert
		// scan below catches any binary content among them.
		if msg.Paste && msg.Type == tea.KeyRunes && !containsBinary(msg.Runes) {
			pasted := string(msg.Runes)
			if shouldCollapsePaste(pasted) {
				if m.pasteStash == nil {
					m.pasteStash = make(map[string]string)
				}
				placeholder := makePastePlaceholder(pasted)
				m.pasteStash[placeholder] = pasted
				// Insert the placeholder into the textarea instead of the
				// full text. A trailing space makes it natural to continue
				// typing after the placeholder.
				m.ta.InsertString(placeholder + " ")
				m.ta.CursorEnd()
				m.comp = computeCompletion(m.ta, m.compSources(), m.fetchSessionShortIDs)
				m = m.reflowIfStatusHeightChanged(before)
				return m, tea.Batch(cmds...)
			}
		}

		// Track before handleKey: Enter with the /command picker open falls
		// through here (not consumed by handleCompletionKey) and handleKey closes
		// the picker via m.comp = completionState{} — the reflow guard below
		// catches that transition.
		prevKeyComp := m.comp.active
		var keyCmds []tea.Cmd
		var consumed bool
		m, keyCmds, consumed = m.handleKey(msg)
		cmds = append(cmds, keyCmds...)
		if consumed {
			// Key was handled (confirm gate, send, or a control key); don't let it
			// leak into the textarea — e.g. a sent Enter must not insert a newline.
			var taCmd tea.Cmd
			m.ta, taCmd = m.ta.Update(tea.Msg(nil))
			cmds = append(cmds, taCmd)
			if m.comp.active != prevKeyComp {
				m = m.reflow()
			}
			// The flash segment was cleared at the top of this KeyMsg; if that
			// shrank the status zone, reflow now so no consumed-key path (confirm
			// gate, history nav, ctrl+e, …) leaks a stale viewport height.
			m = m.reflowIfStatusHeightChanged(before)
			// Don't forward UP/DOWN to the viewport when consumed for history
			// navigation — otherwise the conversation would scroll in sync.
			k := msg.String()
			if k != "up" && k != "down" {
				m, _ = m.updateViewport(msg)
			}
			return m, tea.Batch(cmds...)
		}

		// Normal typing flows to the textarea; recompute the picker against the
		// new input so it tracks what's being typed after "@" or "/".
		var taCmd, vpCmd tea.Cmd
		m.ta, taCmd = m.ta.Update(msg)

		// Reclaim orphaned paste-stash entries: if the user deleted a
		// placeholder from the textarea, drop its stash entry now.
		// The live burst placeholder is protected (pasteBurstPh).
		m = m.prunePasteStash()

		// Fragmented-paste burst tracking: a non-bracketed paste arrives as a
		// rapid stream of key events (KeyRunes bursts, KeySpace, enter, …).
		// Track text-growing events that arrive faster than pasteBurstMinGap;
		// when the stream goes quiet for pasteBurstGap, pasteBurstTickMsg
		// collapses the accumulated text. Human typing is excluded by the gap
		// threshold (nobody sustains <40ms/char over 40+ runes).
		if msg.Type == tea.KeyRunes || msg.Type == tea.KeySpace || msg.Type == tea.KeyEnter {
			now := time.Now()
			if m.pasteBurstRunes > 0 && now.Sub(m.pasteBurstLast) > pasteBurstMinGap {
				// Gap too long: previous burst died without reaching the
				// collapse threshold (or the tick already handled it). Reset.
				m.pasteBurstRunes = 0
				m.pasteBurstPh = ""
			}
			if m.pasteBurstRunes == 0 {
				m.pasteBurstStart = len([]rune(m.ta.Value())) - runeCountOfKey(msg)
				if m.pasteBurstStart < 0 {
					m.pasteBurstStart = 0
				}
				m.pasteBurstSeq++
				cmds = append(cmds, tea.Tick(pasteBurstGap, func(time.Time) tea.Msg {
					return pasteBurstTickMsg{seq: m.pasteBurstSeq}
				}))
			}
			m.pasteBurstRunes += runeCountOfKey(msg)
			m.pasteBurstLast = now

			// Eager collapse: as soon as the burst crosses the threshold,
			// replace the accumulated text with a placeholder NOW — no wait
			// for the quiet gap. Later fragments of the same burst fold into
			// the stash and regenerate the placeholder, so the full text is
			// never visible for more than the first ~40 runes.
			if m.pasteBurstRunes >= pasteBurstMinRunes {
				if all := []rune(m.ta.Value()); m.pasteBurstStart <= len(all) && !containsBinary(all[m.pasteBurstStart:]) {
					m = m.collapseLiveBurst()
				}
			}
		} else if m.pasteBurstRunes > 0 {
			// A non-text key (arrow, ctrl+x, …) breaks the burst.
			m.pasteBurstRunes = 0
			m.pasteBurstPh = ""
			m.pasteBurstSeq++
		}

		// Post-insert scan: catch binary pastes however they arrive — one
		// bracketed event, multi-rune bursts, or rapid single-rune events.
		// This runs after EVERY key event that reached the textarea, not
		// just KeyRunes: paste fragments also land as KeySpace and other
		// event types, and gating on event type is exactly what previously
		// left garbage sitting in the input until Enter re-ran the same
		// detector. Content-based confirmation (NUL, PNG chunk train, or a
		// ≥96-rune tail that is symbol-dense OR space-starved) keeps hand-
		// typed prose safe — typed text never satisfies those conditions.
		// On detection, collapse immediately: keep the user's text before
		// the garbage, stash the cut (restored if the clipboard read finds
		// no image), open the suppression window for the paste tail, and
		// read the real image — the chip lands via clipboardImageMsg.
		if idx := binaryPasteStart(m.ta.Value()); idx >= 0 {
			all := []rune(m.ta.Value())
			keep := strings.TrimRight(string(all[:idx]), " ")
			m.pasteCutStash = string(all[idx:]) // restored if clipboard read fails
			m.ta.SetValue(keep)
			m.ta.CursorEnd()
			m.pasteSuppressUntil = time.Now().Add(pasteSuppressWindow)
			m.pasteReadInFlight = true
			m.pasteReadInFlightDeadline = time.Now().Add(pasteReadInFlightTimeout)
			m.comp = computeCompletion(m.ta, m.compSources(), m.fetchSessionShortIDs)
			return m, tea.Batch(append(cmds, taCmd, readClipboardCmd())...)
		}

		prevComp := m.comp.active
		prevCompH := m.completionHeight()
		var compCmd tea.Cmd
		m.comp, compCmd = computeCompletionNonBlocking(m.ta, m.compSources(), m.fetchSessionShortIDs)
		if compCmd != nil {
			cmds = append(cmds, compCmd)
		}
		// Picker opened or closed, or its visible row count changed:
		// reflow so the viewport height tracks the change. Without this the
		// stale viewport overflows View() and Bubble Tea's cursor tracker
		// drifts (same issue as the subagent tab bar, fixed at line ~402).
		// (Part 4, item 1: the old code only reflowed on an active flip, so a
		// candidate-count change that grew the picker without opening or
		// closing it left the viewport one row too tall.)
		if m.comp.active != prevComp || m.completionHeight() != prevCompH {
			m = m.reflow()
		}
		m = m.reflowIfStatusHeightChanged(before)
		m, vpCmd = m.updateViewport(msg)
		cmds = append(cmds, taCmd, vpCmd)
		// H8 paste UX: arm the idle binary-paste scanner whenever the
		// textarea holds text — whatever path the paste arrived through,
		// 400ms after the last keystroke the scanner checks the FULL
		// content and cuts garbage + reads the clipboard if it matches.
		if m.ta.Value() != "" && !m.pasteReadInFlight && !m.pasteIdleScanArmed {
			m.pasteIdleScanArmed = true
			cmds = append(cmds, tea.Tick(pasteIdleScanGap, func(time.Time) tea.Msg {
				return pasteIdleTickMsg{}
			}))
		}
		return m, tea.Batch(cmds...)

	case fileIndexReadyMsg:
		if m.comp.active && m.comp.kind == compKindFile {
			prevH := m.completionHeight()
			var compCmd tea.Cmd
			m.comp, compCmd = computeCompletionNonBlocking(m.ta, m.compSources(), m.fetchSessionShortIDs)
			if compCmd != nil {
				cmds = append(cmds, compCmd)
			}
			if m.completionHeight() != prevH {
				m = m.reflow()
			}
		}
		return m, tea.Batch(cmds...)

	default:
		// Local TUI messages and domain events (wiring path) — both handled in
		// handleEventMsg. Unmatched messages fall through to the trailing
		// textarea/viewport forward below, which is what an unknown message
		// has always gotten.
		var handled bool
		m, cmds, handled = m.handleEventMsg(msg, cmds)
		if handled {
			// Events and control messages must not leak into the
			// textarea/viewport forward — they are not input events.
			return m, tea.Batch(cmds...)
		}
	}

	var taCmd, vpCmd tea.Cmd
	m.ta, taCmd = m.ta.Update(msg)
	m, vpCmd = m.updateViewport(msg)
	cmds = append(cmds, taCmd, vpCmd)
	return m, tea.Batch(cmds...)
}

// handleKey processes keys wakil acts on itself. The bool return reports
// whether the key was consumed; consumed keys must not also be forwarded to
// the textarea (otherwise a sent Enter would insert a newline after Reset).
func (m tuiModel) handleKey(msg tea.KeyMsg) (tuiModel, []tea.Cmd, bool) {
	// Wiring-path confirm gate (m4b): the pending approval is answered
	// through facade.RespondToApproval (data-only, no RespCh). Key answers
	// are non-blocking (the host's decision channel is buffered(1)).
	if m.state == stateConfirm && m.pendApproval != nil {
		pa := m.pendApproval
		readAction := pa.readAction
		var gateCmds []tea.Cmd
		answer := func(choice sessionclient.ApprovalChoice, note string) {
			outcome := core.ApprovalDeny
			switch choice {
			case sessionclient.ChoiceApprove:
				outcome = core.ApprovalAllowOnce
			case sessionclient.ChoiceAllowReads:
				outcome = core.ApprovalAllowReadsOnce
			case sessionclient.ChoiceGrantTool:
				outcome = core.ApprovalGrantTool
			}
			before := m.effectiveStatusRows()
			m.pendApproval = nil
			m.state = stateStreaming
			var dotCmd tea.Cmd
			m, dotCmd = m.ensureDotTick()
			if dotCmd != nil {
				gateCmds = append(gateCmds, dotCmd)
			}
			summary := approvalReceiptSummary(pa.toolName, pa.headline)
			status := "declined"
			switch choice {
			case sessionclient.ChoiceApprove:
				status = "approved"
			case sessionclient.ChoiceAllowReads:
				status = "reads allowed"
			case sessionclient.ChoiceGrantTool:
				status = "granted"
			default:
				if strings.Contains(note, "cancelled") {
					status = "declined + cancelled"
				}
			}
			collapsed := m.collapseApprovalItem(pa.approvalID, pa.itemIndex, summary, status)
			if !collapsed {
				m.addItem(iSys, note)
			}
			// RespondToApproval is non-blocking; an already-resolved approval
			// (ctx-cancel race — cancellation forced a decline first) is
			// tolerated silently: the turn is already unwinding.
			if err := m.facade.RespondToApproval(context.Background(), m.principal, core.ApprovalDecision{
				SessionID:  m.sessionID,
				ApprovalID: event.ApprovalID(pa.approvalID),
				Outcome:    outcome,
			}); err != nil {
				m.addItem(iSys, dim2("≫ approval delivery failed: "+err.Error()))
			}
			m = m.reflowIfStatusHeightChanged(before)
		}
		switch msg.String() {
		case "y", "Y":
			answer(sessionclient.ChoiceApprove, styleOK("  [approved]"))
		case "a", "A":
			if readAction {
				answer(sessionclient.ChoiceAllowReads, styleOK("  [reads allowed for this session]"))
			} else {
				// 'a' is meaningless for non-read actions — swallow it, but
				// say why so the key doesn't look broken.
				m.flash = "'a' only applies to read-only actions — y/n"
			}
		case "g", "G":
			if pa.grantEligible {
				answer(sessionclient.ChoiceGrantTool, styleOK("  ["+pa.toolName+" granted for this session]"))
			} else {
				m.flash = pa.toolName + " is not grantable for the session — y/n"
			}
		case "n", "N", "esc":
			answer(sessionclient.ChoiceDecline, dim2("  [declined]"))
		case "ctrl+c":
			answer(sessionclient.ChoiceDecline, dim2("  [declined + cancelled]"))
			// Mark cancelling so a follow-up ctrl+c force-quits a hung cancel in
			// 3 total presses instead of arming a fresh cancel (4 presses).
			m.cancelling = true
			m.cancelTurn()
		}
		// Every key is consumed by the confirm gate.
		return m, gateCmds, true
	}

	// While reverse-search is active, intercept abort keys before the main
	// switch so they don't trigger cancel-turn or quit.
	if m.searchActive {
		switch msg.String() {
		case "ctrl+r":
			// Repeat: find the next older match past the current one.
			if m.searchIdx >= 0 {
				m.searchRun(m.searchIdx + 1)
			} else {
				m.searchRun(0)
			}
			return m, nil, true
		case "ctrl+g", "esc", "ctrl+c":
			// Abort: restore the original draft, exit search mode.
			// (Ctrl+C does NOT quit — it only aborts the search.)
			m.searchExit(false)
			m = m.reflow()
			return m, nil, true
		}
		// All other keys fall through to the main switch / intercept below.
	}

	switch msg.String() {
	case "ctrl+c":
		if m.state == stateIdle {
			// Double-press gate: first press arms quit, second (same key,
			// within the window) quits. Any other key dismissed the arm earlier.
			if m.armConfirms("ctrl+c") {
				timeline.EnterOnce("exit")
				return m, []tea.Cmd{tea.Quit}, true
			}
			before := m.effectiveStatusRows()
			tick := m.setArm(armQuit, "ctrl+c")
			m = m.reflowIfStatusHeightChanged(before)
			return m, []tea.Cmd{tick}, true
		}
		// Cancel already sent but the goroutine hasn't acknowledged yet: force-quit
		// immediately. Checked BEFORE arming so a hung turn is always 3 presses
		// (arm → cancel → force-quit) and never re-arms.
		if m.cancelling {
			return m, []tea.Cmd{tea.Quit}, true
		}
		// First press arms the cancel; a second cancel key (esc or ctrl+c)
		// confirms. cancelConfirms lets a panicking user mix keys and still
		// confirm on press 2 (avoids the mixed-key 4-press trap).
		if m.armConfirms("ctrl+c") {
			m.clearArm()
			m.cancelling = true
			m.cancelTurn()
			return m, nil, true
		}
		before := m.effectiveStatusRows()
		tick := m.setArm(armCancel, "ctrl+c")
		m = m.reflowIfStatusHeightChanged(before)
		return m, []tea.Cmd{tick}, true

	case "esc":
		// Stop the in-flight turn — armed, like ctrl+c. When idle there's nothing
		// to stop, so let it fall through to the textarea / info panel. (In the
		// confirm gate above, esc declines.)
		if m.state != stateIdle {
			// A confirmed cancel (esc armed, or ctrl+c armed and esc confirms)
			// performs the cancel and sets cancelling so press-3 force-quit works.
			if m.armConfirms("esc") {
				m.clearArm()
				m.cancelling = true
				m.cancelTurn()
				return m, nil, true
			}
			before := m.effectiveStatusRows()
			tick := m.setArm(armCancel, "esc")
			m = m.reflowIfStatusHeightChanged(before)
			return m, []tea.Cmd{tick}, true
		}
		// Idle: close the info panel if it's open (it sits below pickers/search
		// in Esc precedence — those are consumed earlier). Otherwise fall through.
		if m.infoPanel.active {
			m = m.toggleInfoPanel()
			return m, nil, true
		}

	case "ctrl+o", "f2":
		// Toggle the on-demand info panel (WP-9.1). Works in idle/streaming — the
		// panel is display-only and doesn't own input. (Not in the confirm gate:
		// that consumes every key before this switch.) Reflow cedes/reclaims rows.
		m = m.toggleInfoPanel()
		return m, nil, true

	case "ctrl+d":
		if m.state == stateIdle {
			// Double-press gate, same as idle ctrl+c but with its own key.
			if m.armConfirms("ctrl+d") {
				timeline.EnterOnce("exit")
				return m, []tea.Cmd{tea.Quit}, true
			}
			before := m.effectiveStatusRows()
			tick := m.setArm(armQuit, "ctrl+d")
			m = m.reflowIfStatusHeightChanged(before)
			return m, []tea.Cmd{tick}, true
		}

	case "ctrl+r":
		// Enter reverse-incremental search. Only when idle — never during
		// streaming or confirm (the gate above already consumes in confirm).
		if m.state != stateIdle {
			return m, nil, true
		}
		// If somehow already active (shouldn't reach here — handled above),
		// treat as repeat.
		if m.searchActive {
			m.searchRun(m.searchIdx + 1)
			return m, nil, true
		}
		before := m.effectiveStatusRows()
		if len(m.inputHistory) == 0 {
			// No history: enter search anyway so the prompt shows, but there
			// will never be a match.
			m.searchActive = true
			m.searchQuery = ""
			m.searchIdx = -1
			m.searchSaved = m.ta.Value()
			m.searchFailed = true
			m.comp = completionState{} // close picker
			m.ta.Reset()
			m = m.reflowIfStatusHeightChanged(before)
			return m, nil, true
		}
		m.searchActive = true
		m.searchQuery = ""
		m.searchIdx = -1
		m.searchSaved = m.ta.Value()
		m.searchFailed = false
		m.comp = completionState{} // close picker
		m.ta.Reset()
		// Show the most recent entry immediately (empty query matches all).
		m.searchRun(0)
		m = m.reflowIfStatusHeightChanged(before)
		return m, nil, true

	case "ctrl+e":
		// Toggle expand/collapse of live reasoning text. Only meaningful while
		// reasoning is actively streaming (before reasoningDone collapses it).
		if m.reasoning != nil && m.reasoning.Len() > 0 && !m.reasoningDone {
			m.reasoningExpanded = !m.reasoningExpanded
			m.refreshViewport()
		}
		return m, nil, true

	case "alt+v", "alt+V", "f3":
		// Toggle output mode live between simple and debug.
		m, cmd := m.toggleOutputMode()
		if cmd != nil {
			return m, []tea.Cmd{cmd}, true
		}
		return m, nil, true

	case "ctrl+y":
		// Copy the last assistant response's SOURCE text (pre-glamour) to the
		// clipboard — a keyboard copy path that doesn't depend on drag
		// geometry or terminal mouse modes. Works idle/streaming; the copy is
		// transport-configurable (clipboard_mode).
		var copyCmd tea.Cmd
		m, copyCmd = m.copyLastResponseCmd()
		return m, []tea.Cmd{copyCmd}, true

	case "alt+t":
		// Toggle terminal-selection mode: hand the mouse back to the terminal
		// so its native click-drag selection works (the in-app drag selection
		// stays available when toggled off). The status line shows a
		// persistent "select:terminal" hint while active.
		var cmd tea.Cmd
		m, cmd = m.toggleNativeSelection()
		return m, []tea.Cmd{cmd}, true

	case "alt+1":
		// Focus main conversation tab.
		if m.subCur != -1 {
			m.subCur = -1
		}
		return m, nil, true

	case "alt+2", "alt+3", "alt+4", "alt+5", "alt+6", "alt+7", "alt+8", "alt+9":
		// Focus subtab 0..7 if present.
		idx := int(msg.String()[4] - '2')
		if idx < len(m.subTabs) {
			m.subCur = idx
			flushSubTab(m.subTabs[idx])
		}
		return m, nil, true

	case "alt+]", "ctrl+pgdown":
		// Cycle next tab (main -> sub0 -> sub1 ... -> main).
		if total := len(m.subTabs); total > 0 {
			if m.subCur < total-1 {
				m.subCur++
				flushSubTab(m.subTabs[m.subCur])
			} else {
				m.subCur = -1
			}
		}
		return m, nil, true

	case "alt+[", "ctrl+pgup":
		// Cycle previous tab.
		if total := len(m.subTabs); total > 0 {
			if m.subCur > 0 {
				m.subCur--
				flushSubTab(m.subTabs[m.subCur])
			} else if m.subCur == 0 {
				m.subCur = -1
			} else {
				m.subCur = total - 1
				flushSubTab(m.subTabs[m.subCur])
			}
		}
		return m, nil, true

	case "alt+w":
		// Close active completed subtab, or arm/confirms stopping a running bg job.
		if m.subCur >= 0 && m.subCur < len(m.subTabs) {
			tab := m.subTabs[m.subCur]
			if tab.done || tab.finished {
				if m.armActive() && m.armKind == armStopBg && m.armTarget == tab.jobID {
					m.clearArm()
					before := m.effectiveStatusRows()
					m.flash = sprint("%s already finished", tab.jobID)
					m = m.reflowIfStatusHeightChanged(before)
					return m, nil, true
				}
				if m.armKind == armStopBg {
					m.clearArm()
				}
				k := m.subCur
				m.subTabs = append(m.subTabs[:k], m.subTabs[k+1:]...)
				if m.subCur >= len(m.subTabs) {
					m.subCur = len(m.subTabs) - 1
				}
				if len(m.subTabs) == 0 {
					m.subCur = -1
					m = m.reflow()
				}
				return m, nil, true
			} else if tab.jobID != "" {
				if m.armConfirms("alt+w") && m.armKind == armStopBg && m.armTarget == tab.jobID {
					m.clearArm()
					before := m.effectiveStatusRows()
					m.flash = sprint("stopping %s…", tab.jobID)
					m = m.reflowIfStatusHeightChanged(before)
					jobID := tab.jobID
					facade := m.facade
					return m, []tea.Cmd{func() tea.Msg {
						if facade == nil {
							return bgJobStoppedMsg{jobID: jobID, err: fmt.Errorf("session not initialized")}
						}
						ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
						defer cancel()
						return bgJobStoppedMsg{jobID: jobID, err: facade.CancelBackgroundJob(ctx, jobID)}
					}}, true
				}
				before := m.effectiveStatusRows()
				tick := m.setArmTarget(armStopBg, "alt+w", tab.jobID)
				m = m.reflowIfStatusHeightChanged(before)
				return m, []tea.Cmd{tick}, true
			}
		}
		return m, nil, true

	case "pgup", "pgdown", "home", "end":
		if m.subCur >= 0 {
			m, _ = m.updateViewport(msg)
			return m, nil, true
		}

	case "up":
		if m.subCur >= 0 && m.subCur < len(m.subTabs) && m.ta.Value() == "" && !m.searchActive && !m.comp.active && !m.resumePicker.active && !m.infoPanel.active {
			m, _ = m.updateViewport(msg)
			return m, nil, true
		}
		if m.searchActive {
			// Exit search keeping the match, then navigate history normally.
			// Seed histSaved with the pre-search draft so DOWN-to-bottom
			// restores the user's original text, not a stale value.
			m.histSaved = m.searchSaved
			m.histIdx = m.searchIdx // reconcile: continue from the matched entry
			m.searchExit(true)
			m = m.reflow()
			// Fall through to the normal UP handler below.
		}
		if m.state == stateIdle && len(m.inputHistory) > 0 {
			if m.histIdx == -1 {
				m.histSaved = m.ta.Value()
			}
			if m.histIdx < len(m.inputHistory)-1 {
				m.histIdx++
				m.ta.SetValue(m.inputHistory[m.histIdx])
			}
			return m, nil, true
		}

	case "down":
		if m.subCur >= 0 && m.subCur < len(m.subTabs) && m.ta.Value() == "" && !m.searchActive && !m.comp.active && !m.resumePicker.active && !m.infoPanel.active {
			m, _ = m.updateViewport(msg)
			return m, nil, true
		}
		if m.searchActive {
			m.histSaved = m.searchSaved
			m.histIdx = m.searchIdx
			m.searchExit(true)
			m = m.reflow()
		}
		if m.state == stateIdle && m.histIdx >= 0 {
			if m.histIdx > 0 {
				m.histIdx--
				m.ta.SetValue(m.inputHistory[m.histIdx])
			} else {
				m.histIdx = -1
				m.ta.SetValue(m.histSaved)
			}
			return m, nil, true
		}

	case "enter":
		// Enter is ours (send); never let it reach the textarea as a newline.
		// Shift+Enter, handled by the textarea below, inserts newlines instead.
		if m.state == stateWaiting {
			// Input-while-waiting: the turn is suspended on async work.
			// Cancel the suspended turn and queue the prompt; it flushes
			// as a new turn when the cancellation completes (flushOnCancel
			// in finishWiringTurn). The async job survives — its result
			// is drained by the new turn's inbox.
			input := strings.TrimSpace(expandPastedText(m.ta.Value(), m.pasteStash))
			if input == "" {
				return m, nil, true
			}
			if strings.HasPrefix(input, "/") {
				// Slash commands while waiting: treat the same as mid-turn
				// streaming (the existing taxonomy below handles /auto,
				// /info, /queue, /ask; others are hard-rejected). Fall
				// through to the mid-turn branch.
			} else {
				// Plain text: cancel the wait + queue the prompt. If a
				// cancel is already in flight (from a prior waiting-input
				// cancel-and-send), don't call cancelTurn() again — the
				// in-flight cancel will produce the TurnCompleted that
				// flushes the queue.
				m.queuedPrompts = append(m.queuedPrompts, queuedPrompt{
					text:       input,
					enqueuedAt: time.Now(),
				})
				if !m.cancelling {
					m.cancelTurn()
					m.cancelling = true
				}
				m.flushOnCancel = true
				m.addItem(iSys, dim2("· wait cancelled — sending your prompt…"))
				m.ta.Reset()
				m.pasteStash = nil
				m.pasteBurstRunes = 0
				m.pasteBurstPh = ""
				m.pasteBurstSeq++
				m.comp = completionState{}
				m = m.reflow()
				return m, nil, true
			}
		}
		if m.state != stateIdle {
			// Mid-turn: apply the slash/text taxonomy.
			input := strings.TrimSpace(expandPastedText(m.ta.Value(), m.pasteStash))
			if input == "" {
				return m, nil, true
			}
			if strings.HasPrefix(input, "/") {
				fields := strings.Fields(input)
				switch fields[0] {
				case "/auto":
					// Phase B: mid-turn /auto toggle.
					//
					// ON→OFF (revoke): applied immediately. A revoke only affects
					// not-yet-approved decisions — it cannot undo a running tool or
					// alter an already-displayed confirm gate. Immediate revoke is the
					// high-value case: the user sees the agent drifting risky and can
					// stop unattended approvals right now, mid-turn. The atomic
					// consent snapshot (B.1) makes the store race-free.
					//
					// OFF→ON (grant): deferred. A mid-turn grant would auto-approve
					// tools the user has not seen — too risky to apply immediately.
					// Instead, set pendingAutoGrant and apply it at the next true idle
					// (AgentDoneMsg, no workflow continuation, no error), before
					// flushing queued prompts. A second /auto mid-turn cancels the
					// pending grant (toggle parity).
					//
					// /auto destructive mid-turn: same revoke-only logic. The
					// destructive grant can be revoked mid-turn (immediate); granting
					// it mid-turn is deferred alongside the auto grant.
					isDestructive := len(fields) > 1 && fields[1] == "destructive"
					// Reject unknown /auto subcommands mid-turn, matching the idle
					// handler's "usage: /auto | /auto destructive" behavior.
					if len(fields) > 1 && !isDestructive {
						m.addItem(iSys, dim2("· /auto mid-turn: usage is /auto or /auto destructive"))
						m.ta.Reset()
						m.comp = completionState{}
						return m, nil, true
					}
					consent := m.facade.Consent()
					if isDestructive {
						if !consent.AutoApprove {
							m.addItem(iSys, dim2("· /auto destructive mid-turn: auto is OFF — enable /auto first"))
							m.ta.Reset()
							m.comp = completionState{}
							return m, nil, true
						}
						// Coalesce: if a destructive grant is already pending, a
						// second /auto destructive cancels it (toggle parity).
						if m.pendingDestructiveGrant {
							m.pendingDestructiveGrant = false
							m.addItem(iSys, dim2("· auto: pending destructive grant cancelled"))
						} else if consent.AllowDestructive {
							// Revoke destructive immediately.
							m.facade.SetAllowDestructive(false)
							m.addItem(iSys, dim2("· auto: destructive revoked mid-turn"))
						} else {
							// Defer the destructive grant.
							m.pendingDestructiveGrant = true
							m.addItem(iSys, dim2("· auto: destructive pending grant next turn"))
						}
					} else {
						// Coalesce: if a grant is already pending, a second /auto
						// cancels it (toggle parity — the user undoing the deferred
						// grant before it applies). This check comes BEFORE the
						// AutoApprove check because the consent is still OFF while
						// a grant is pending.
						if m.pendingAutoGrant {
							m.pendingAutoGrant = false
							m.pendingDestructiveGrant = false
							m.addItem(iSys, dim2("· auto: pending grant cancelled"))
						} else if consent.AutoApprove {
							// ON→OFF: immediate revoke. Clear both AutoApprove and
							// AllowDestructive atomically (pair invariant — the
							// destructive grant never outlives the auto session).
							m.facade.RevokeAuto()
							m.pendingAutoGrant = false
							m.pendingDestructiveGrant = false
							m.addItem(iSys, dim2("· auto: revoked mid-turn"))
						} else {
							// OFF→ON: defer the grant.
							m.pendingAutoGrant = true
							m.addItem(iSys, dim2("· auto: pending grant next turn"))
						}
					}
					m.ta.Reset()
					m.comp = completionState{}
					return m, nil, true
				case "/info":
					// TUI-local safe — immediate.
					m = m.toggleInfoPanel()
					m.ta.Reset()
					m.comp = completionState{}
					return m, nil, true
				case "/queue":
					// TUI-local safe — manage the queue mid-turn.
					m, _, _ = m.handleQueueCommand(input)
					m.ta.Reset()
					m.comp = completionState{}
					return m, nil, true
				case "/ask":
					// Start a concurrent side-question stream. The question
					// runs on a cloned client — it doesn't block the main turn
					// and doesn't modify Conv. Only the text after /ask is used.
					question := strings.TrimSpace(strings.TrimPrefix(input, "/ask"))
					if question == "" {
						m.addItem(iSys, dim2("· /ask requires a question — try: /ask what files were changed?"))
					} else {
						m = m.startSideQuestion(question)
					}
					m.ta.Reset()
					m.comp = completionState{}
					return m, nil, true
				case "/output":
					m = m.handleOutputCommand(input)
					m.ta.Reset()
					m.comp = completionState{}
					return m, nil, true
				default:
					// Hard-reject: notice, no queue, no execution.
					m.addItem(iSys, dim2("· "+fields[0]+" not available mid-turn — wait for idle"))
					m.ta.Reset()
					m.comp = completionState{}
					return m, nil, true
				}
			}
			// Plain text → queue.
			m.queuedPrompts = append(m.queuedPrompts, queuedPrompt{
				text:       input,
				enqueuedAt: time.Now(),
			})
			n := len(m.queuedPrompts)
			// If a cancel is already pending (from a prior stateWaiting
			// cancel-and-send, or from a manual Esc/Ctrl+C cancel), ensure
			// subsequent prompts also flush when the cancel completes.
			// Without this, only the first prompt flushes (via the
			// flushOnCancel set in the stateWaiting path) and subsequent
			// ones stay stuck in the queue. This also covers the manual-
			// cancel case: if the user Esc-cancels a streaming turn and
			// then queues a prompt before the cancel completes, that
			// prompt should flush on cancel completion rather than stay
			// stuck (see ).
			if m.cancelling {
				m.flushOnCancel = true
			}
			if n == 1 {
				m.addItem(iSys, dim2(sprint("· queued (queue: %d) — Esc cancels turn, /queue to manage", n)))
			} else {
				m.addItem(iSys, dim2(sprint("· queued (queue: %d)", n)))
			}
			m.ta.Reset()
			m.pasteStash = nil
			m.pasteBurstRunes = 0
			m.pasteBurstPh = ""
			m.pasteBurstSeq++
			m.comp = completionState{}
			m = m.reflow()
			return m, nil, true
		}
		// If reverse-search is active, exit it keeping the matched entry, then
		// fall through to the normal send logic (which reads ta.Value()).
		if m.searchActive {
			m.searchExit(true)
			m = m.reflow()
		}
		input := strings.TrimSpace(expandPastedText(m.ta.Value(), m.pasteStash))
		if input == "" {
			return m, nil, true
		}
		// Send-time safety net: if mangled binary-image content still made it
		// into the textarea (a paste path the live interception didn't see),
		// refuse to send it to the model and read the clipboard instead. The
		// scan is position-independent, so "look at this: <garbage>" is
		// caught too — the typed prefix is kept, only the garbage goes.
		if idx := binaryPasteStart(input); idx >= 0 {
			all := []rune(input)
			keep := strings.TrimRight(string(all[:idx]), " ")
			m.pasteCutStash = string(all[idx:]) // restored if clipboard read fails
			m.ta.SetValue(keep)
			m.ta.CursorEnd()
			m.comp = completionState{}
			m.pasteReadInFlight = true
			m.pasteReadInFlightDeadline = time.Now().Add(pasteReadInFlightTimeout)
			m.addItem(iSys, dim2("· input contained a pasted image, not text — reading image from clipboard…"))
			return m, []tea.Cmd{readClipboardCmd()}, true
		}
		// Add to history (skip duplicate of most-recent entry).
		if len(m.inputHistory) == 0 || m.inputHistory[0] != input {
			m.inputHistory = append([]string{input}, m.inputHistory...)
			appendHistory(input) // persist to shared file
		}
		m.histIdx = -1
		m.histSaved = ""
		m.ta.Reset()
		m.pasteStash = nil // paste placeholders expanded and sent; clear stash
		m.pasteBurstRunes = 0
		m.pasteBurstPh = ""
		m.pasteBurstSeq++
		m.comp = completionState{} // input cleared; close the picker

		// /info is TUI-local: it toggles the info panel (a tuiModel field the
		// agent can't reach), so it must be handled before agent.HandleTUICommand
		// (WP-9.1). Consumed here; never reaches the agent.
		if strings.TrimSpace(input) == "/info" {
			m = m.toggleInfoPanel()
			return m, nil, true
		}

		// /queue is TUI-local: manages the mid-turn prompt queue. Handled before
		// agent.HandleTUICommand for the same reason as /info.
		if strings.HasPrefix(input, "/queue") {
			var qh bool
			var qCmds []tea.Cmd
			m, qCmds, qh = m.handleQueueCommand(input)
			if qh {
				return m, qCmds, true
			}
		}

		// /ask is TUI-local: starts a concurrent side-question stream.
		// Available both mid-turn and at idle — the side question runs on a
		// separate goroutine and doesn't interfere with the main turn.
		if strings.HasPrefix(input, "/ask ") || input == "/ask" {
			question := strings.TrimSpace(strings.TrimPrefix(input, "/ask"))
			if question == "" {
				m.addItem(iSys, dim2("· /ask requires a question — try: /ask what files were changed?"))
			} else {
				m = m.startSideQuestion(question)
			}
			return m, nil, true
		}

		outputFields := strings.Fields(input)
		if len(outputFields) > 0 && outputFields[0] == "/output" {
			m = m.handleOutputCommand(input)
			m.ta.Reset()
			m.comp = completionState{}
			return m, nil, true
		}

		// Dispatch slash commands through the facade (m4b): DispatchCommand
		// runs in a Cmd goroutine (slow commands — /handoff summarizes,
		// /remember searches 30s) and delivers a commandResultMsg the event
		// loop applies. The facade applies state side effects itself (D24);
		// the TUI reads through Snapshot()/Info() on demand. Slash-prefixed
		// input only — plain text flows to the send path below.
		if strings.HasPrefix(input, "/") {
			if m.rotating {
				m.addItem(iSys, dim2("· rotation in progress — command ignored"))
				return m, nil, true
			}
			facade, line := m.facade, input
			return m, []tea.Cmd{func() tea.Msg {
				return commandResultMsg{result: facade.DispatchCommand(line)}
			}}, true
		}

		// Chips reconcile against the snapshot's pending images; the turn is
		// submitted through the host (SubmitInput), and the display state
		// flips on the TurnStarted/TurnCompleted events.
		if m.rotating {
			// Blocked send: give visible feedback (deduped per rotation) —
			// a silent drop looks like a frozen TUI, the exact problem the
			// rotation indicator exists to fix.
			if !m.rotationNoteShown {
				m.addItem(iSys, dim2("· rotation in progress — please wait"))
				m.rotationNoteShown = true
			}
			return m, nil, true
		}
		snap := m.facade.Snapshot()
		var msgText string
		var pending []proxy.ImagePart
		msgText, pending = reconcileImageChips(input, *m.imageChips, snap.PendingImages)
		// A chip-only input yields empty text but a queued image — that is a
		// legitimate image-only message. Empty text AND no images = nothing.
		if msgText == "" && len(pending) == 0 && len(snap.PendingImages) == 0 {
			return m, nil, true
		}
		m.facade.ReplacePendingImages(pending)
		*m.imageChips = (*m.imageChips)[:0]

		// Resolve "@" mentions: the user sees their typed text plus chips; the
		// proxy receives the text with file/folder content injected.
		outgoing, refs := tools.ResolveMentions(msgText, m.mentionBase())
		m.addItem(iUser, input)
		if len(refs) > 0 {
			m.addItem(iSys, tools.ChipsLine(refs))
		}
		// Show image placeholders when images are attached to this turn.
		for _, img := range pending {
			m.addItem(iSys, img.Placeholder())
		}
		m.followBottom = true // re-pin: a sent turn always scrolls into view
		m.vp.GotoBottom()

		sendBefore := m.effectiveStatusRows()
		m.state = stateStreaming // optimistic; TurnStarted confirms
		m.turnStart = time.Now()
		m.tps = 0
		m = m.reflowIfStatusHeightChanged(sendBefore)
		var pair []tea.Cmd
		var dotCmd tea.Cmd
		m, dotCmd = m.startDotTickIfUnarmed()
		if dotCmd != nil {
			pair = append(pair, dotCmd)
		}
		if _, err := m.facade.SubmitInput(context.Background(), m.principal, core.SubmitInputRequest{
			SessionID: m.sessionID,
			Text:      outgoing,
		}); err != nil {
			// Rejected (busy/closed): revert to idle and surface the error.
			m.addItem(iSys, styleErr("submit failed: "+err.Error()))
			m.state = stateIdle
			m.turnStart = time.Time{}
		}
		return m, pair, true
	}

	// --- Reverse-search content intercept ---
	// When search is active, printable/space/backspace keys build the query.
	// All other keys exit search (keeping the match) and fall through to the
	// textarea (return consumed=false).
	if m.searchActive {
		switch msg.Type {
		case tea.KeyRunes:
			if msg.Alt {
				// Alt+rune: exit search, let the key go to the textarea.
				m.searchExit(true)
				m = m.reflow()
				return m, nil, false
			}
			m.searchQuery += string(msg.Runes)
			m.searchRun(0)
			return m, nil, true
		case tea.KeySpace:
			m.searchQuery += " "
			m.searchRun(0)
			return m, nil, true
		case tea.KeyBackspace, tea.KeyCtrlH:
			if len(m.searchQuery) > 0 {
				// Remove last rune (handles multi-byte correctly).
				r := []rune(m.searchQuery)
				m.searchQuery = string(r[:len(r)-1])
			}
			m.searchRun(0)
			return m, nil, true
		default:
			// Any other key (arrows, Ctrl+A, etc.): exit search keeping the
			// match, then let the key flow to the textarea naturally.
			m.searchExit(true)
			m = m.reflow()
			return m, nil, false
		}
	}

	return m, nil, false
}

// searchExit leaves reverse-search mode. When keepMatch is true the current
// textarea content (the matched entry) is kept; when false the original draft
// saved on entry (searchSaved) is restored. All search fields are reset.
func (m *tuiModel) searchExit(keepMatch bool) {
	if !keepMatch {
		m.ta.SetValue(m.searchSaved)
	}
	m.searchActive = false
	m.searchQuery = ""
	m.searchIdx = -1
	m.searchSaved = ""
	m.searchFailed = false
}

// searchRun scans inputHistory from startIdx for searchQuery and updates the
// textarea + search state. On match: shows the entry, clears searchFailed.
// On no match: sets searchFailed, keeps the previous match and index.
func (m *tuiModel) searchRun(startIdx int) {
	idx := searchHistory(m.inputHistory, m.searchQuery, startIdx)
	if idx >= 0 {
		m.searchIdx = idx
		m.searchFailed = false
		m.ta.SetValue(m.inputHistory[idx])
	} else {
		m.searchFailed = true
	}
}

func (m *tuiModel) cancelTurn() {
	// The host owns the turn: Interrupt cancels it (non-blocking — the
	// executor sees the cancellation and finalizes with
	// TurnCompleted{cancelled}).
	if err := m.facade.Interrupt(context.Background(), m.principal, m.sessionID); err != nil {
		m.addItem(iSys, dim2("≫ cancel failed: "+err.Error()))
	}
}

// --- Double-press arm (quit/cancel confirmation gate) ---

// armActive reports whether an arm is live right now, treating an elapsed
// armUntil as inactive even if the clearing tick hasn't arrived yet.
func (m tuiModel) armActive() bool {
	return m.armKind != armNone && !m.armUntil.IsZero() && time.Now().Before(m.armUntil)
}

// armConfirms reports whether key confirms the currently-armed action. Quit
// requires the same key that armed it; cancel accepts either cancel key (esc
// or ctrl+c) so a panicking user mixing the two still confirms on press 2.
func (m tuiModel) armConfirms(key string) bool {
	if !m.armActive() {
		return false
	}
	if m.armKind == armCancel {
		return key == "esc" || key == "ctrl+c"
	}
	return key == m.armKey
}

// setArm activates an arm for the given action/key and returns the tick command
// that clears it after armWindow. The caller appends the command and wraps the
// state change in reflowIfStatusHeightChanged so the banner row reflows cleanly.
func (m *tuiModel) setArm(kind armKind, key string) tea.Cmd {
	m.armTarget = ""
	m.armKind = kind
	m.armKey = key
	m.armUntil = time.Now().Add(armWindow)
	m.armSeq++
	seq := m.armSeq
	return tea.Tick(armWindow, func(time.Time) tea.Msg { return armTickMsg{seq: seq} })
}

func (m *tuiModel) setArmTarget(kind armKind, key, target string) tea.Cmd {
	cmd := m.setArm(kind, key)
	m.armTarget = target
	return cmd
}

func (m tuiModel) runningBgCount() int {
	n := 0
	for _, t := range m.subTabs {
		if t.jobID != "" && !t.done && !t.finished {
			n++
		}
	}
	return n
}

// clearArm deactivates any live arm (no command; the pending tick becomes stale).
func (m *tuiModel) clearArm() {
	m.armKind = armNone
	m.armKey = ""
	m.armTarget = ""
	m.armUntil = time.Time{}
}

// armNotice renders the transient banner segment for the live arm, "" when
// inactive. Shown in the status line (NOT m.flash, which is cleared on every
// keypress — including the confirming one).
func (m tuiModel) armNotice() string {
	if !m.armActive() {
		return ""
	}
	if m.armKind == armStopBg {
		if !(m.subCur >= 0 && m.subCur < len(m.subTabs) && m.subTabs[m.subCur].jobID == m.armTarget && !m.subTabs[m.subCur].done && !m.subTabs[m.subCur].finished) {
			return ""
		}
		return sprint("⚠ press %s again to stop bg job %s", m.armKey, m.armTarget)
	}
	if m.armKind == armCancel {
		return sprint("⚠ press %s again to cancel this turn", m.armKey)
	}
	if m.armKind == armQuit {
		if n := m.runningBgCount(); n > 0 {
			return sprint("⚠ press %s again to quit (%d bg running — will be stopped)", m.armKey, n)
		}
		return sprint("⚠ press %s again to quit", m.armKey)
	}
	return sprint("⚠ press %s again to quit", m.armKey)
}

// flushQueuedPrompt sends a queued prompt as a new user turn. It mirrors the
// idle Enter send path (history, image-chip reconciliation, mention
// resolution, submit) but reads from the queued string instead of the
// textarea — so the user's current draft is preserved untouched. Only plain
// text reaches here (slash commands are never queued; they're hard-rejected
// mid-turn).
func (m tuiModel) flushQueuedPrompt(input string) (tuiModel, []tea.Cmd) {
	// Add to history (skip duplicate of most-recent entry).
	if len(m.inputHistory) == 0 || m.inputHistory[0] != input {
		m.inputHistory = append([]string{input}, m.inputHistory...)
		appendHistory(input)
	}
	m.histIdx = -1
	m.histSaved = ""

	snap := m.facade.Snapshot()
	var msgText string
	var pending []proxy.ImagePart
	msgText, pending = reconcileImageChips(input, *m.imageChips, snap.PendingImages)
	if msgText == "" && len(pending) == 0 && len(snap.PendingImages) == 0 {
		return m, nil
	}
	m.facade.ReplacePendingImages(pending)
	*m.imageChips = (*m.imageChips)[:0]
	outgoing, refs := tools.ResolveMentions(msgText, m.mentionBase())
	m.addItem(iUser, input)
	if len(refs) > 0 {
		m.addItem(iSys, tools.ChipsLine(refs))
	}
	for _, img := range pending {
		m.addItem(iSys, img.Placeholder())
	}
	m.followBottom = true
	m.vp.GotoBottom()
	before := m.effectiveStatusRows()
	m.state = stateStreaming
	m.turnStart = time.Now()
	m.tps = 0
	m = m.reflowIfStatusHeightChanged(before)
	var pair []tea.Cmd
	var dotCmd tea.Cmd
	m, dotCmd = m.startDotTickIfUnarmed()
	if dotCmd != nil {
		pair = append(pair, dotCmd)
	}
	if _, err := m.facade.SubmitInput(context.Background(), m.principal, core.SubmitInputRequest{
		SessionID: m.sessionID,
		Text:      outgoing,
	}); err != nil {
		m.addItem(iSys, styleErr("submit failed: "+err.Error()))
		m.state = stateIdle
		m.turnStart = time.Time{}
	}
	return m, pair
}

// handleQueueCommand processes /queue subcommands: list, clear, drop N, flush.
// Returns (model, cmds, true) when the command was recognized and handled.
// flush is only allowed when stateIdle — it dequeues and submits the first
// queued prompt as a new turn.
func (m tuiModel) handleQueueCommand(input string) (tuiModel, []tea.Cmd, bool) {
	fields := strings.Fields(input)
	if len(fields) == 0 || fields[0] != "/queue" {
		return m, nil, false
	}
	switch {
	case len(fields) == 1:
		// /queue — list queued prompts.
		if len(m.queuedPrompts) == 0 {
			m.addItem(iSys, dim2("· queue: empty"))
		} else {
			var b strings.Builder
			fmt.Fprintf(&b, "· queue (%d):", len(m.queuedPrompts))
			for i, qp := range m.queuedPrompts {
				fmt.Fprintf(&b, "\n  %d. %s", i+1, formatTruncate(qp.text, 60))
			}
			m.addItem(iSys, dim2(b.String()))
		}
	case len(fields) >= 2 && fields[1] == "clear":
		n := len(m.queuedPrompts)
		m.queuedPrompts = nil
		if n > 0 {
			m.addItem(iSys, dim2(sprint("· queue cleared (%d prompts dropped)", n)))
		} else {
			m.addItem(iSys, dim2("· queue: empty — nothing to clear"))
		}
	case len(fields) >= 2 && fields[1] == "drop":
		if len(fields) < 3 {
			m.addItem(iSys, dim2("· /queue drop N — specify a 1-indexed position"))
			break
		}
		n, err := strconv.Atoi(fields[2])
		if err != nil || n < 1 || n > len(m.queuedPrompts) {
			m.addItem(iSys, dim2(sprint("· /queue drop: invalid position %q (valid: 1-%d)", fields[2], len(m.queuedPrompts))))
			break
		}
		dropped := m.queuedPrompts[n-1]
		m.queuedPrompts = append(m.queuedPrompts[:n-1], m.queuedPrompts[n:]...)
		m.addItem(iSys, dim2(sprint("· dropped: %s", formatTruncate(dropped.text, 60))))
	case len(fields) >= 2 && fields[1] == "flush":
		// /queue flush — manually flush the first queued prompt as a new
		// turn. Only allowed when idle (stateIdle); rejected when a turn
		// is active to avoid concurrent turn mutation.
		if m.state != stateIdle {
			m.addItem(iSys, dim2("· /queue flush: only available when idle — a turn is still active"))
			break
		}
		if len(m.queuedPrompts) == 0 {
			m.addItem(iSys, dim2("· queue: empty — nothing to flush"))
			break
		}
		next := m.queuedPrompts[0]
		m.queuedPrompts = m.queuedPrompts[1:]
		var flushCmds []tea.Cmd
		m, flushCmds = m.flushQueuedPrompt(next.text)
		return m, flushCmds, true
	default:
		m.addItem(iSys, dim2("· /queue: usage is /queue [list|clear|drop N|flush]"))
	}
	return m, nil, true
}

// startSideQuestion starts a concurrent side-question stream through the
// facade. Output is rendered as dimmed iSys items prefixed with "≫".
func (m tuiModel) startSideQuestion(question string) tuiModel {
	m.addItem(iUser, "/ask "+question)
	m.addItem(iSys, dim2("≫ side question streaming…"))
	if m.sideQuestionCancel != nil {
		m.sideQuestionCancel() // cancel any previous side question
	}
	buf := &strings.Builder{}
	opID, cancel := m.facade.StartSideQuestion(context.Background(), question)
	m.sideQuestion = &sideQuestionState{buf: buf, opID: opID}
	m.sideQuestionCancel = cancel
	return m
}

func (m tuiModel) handleOutputCommand(input string) tuiModel {
	fields := strings.Fields(strings.TrimSpace(input))
	switch {
	case len(fields) == 1 && fields[0] == "/output":
		m, _ = m.toggleOutputMode()
	case len(fields) == 2 && fields[0] == "/output" && (fields[1] == "simple" || fields[1] == "debug"):
		m, _ = m.setOutputMode(config.OutputMode(fields[1]))
	default:
		m.addItem(iSys, dim2("· /output: usage is /output [simple|debug]"))
	}
	return m
}

func (m tuiModel) toggleOutputMode() (tuiModel, tea.Cmd) {
	before := m.effectiveStatusRows()
	if m.outputMode == config.OutputModeSimple {
		m.outputMode = config.OutputModeDebug
	} else {
		m.outputMode = config.OutputModeSimple
	}
	m.prefixDirty = true
	m.flash = "output: " + string(m.outputMode)
	m.refreshViewport()
	m = m.reflowIfStatusHeightChanged(before)
	return m, nil
}

func (m tuiModel) setOutputMode(mode config.OutputMode) (tuiModel, tea.Cmd) {
	if !config.OutputModeIsValid(mode) {
		return m, nil
	}
	before := m.effectiveStatusRows()
	m.outputMode = mode
	m.prefixDirty = true
	m.flash = "output: " + string(m.outputMode)
	m.refreshViewport()
	m = m.reflowIfStatusHeightChanged(before)
	return m, nil
}

func (m *tuiModel) addItem(k itemKind, text string) {
	*m.items = append(*m.items, convItem{kind: k, text: text})
	m.prefixDirty = true
	m.refreshViewport()
}

func (m *tuiModel) addItemWithLedger(k itemKind, text string, ledger *turnLedger) {
	*m.items = append(*m.items, convItem{kind: k, text: text, ledger: ledger})
	m.prefixDirty = true
	m.refreshViewport()
}

func (m *tuiModel) addApprovalItem(approvalID, text string) int {
	*m.items = append(*m.items, convItem{kind: iSys, text: text, approvalID: approvalID})
	idx := len(*m.items) - 1
	m.prefixDirty = true
	m.refreshViewport()
	return idx
}

// collapseApprovalItem replaces a pending confirm block in place with a
// structured 1-line receipt. It verifies convItem.approvalID (using hintIdx
// as a fast path, falling back to a reverse scan) so stale indices after
// /clear or session switch never mutate unrelated items. Idempotent: once
// approvalReceipt is set it is not overwritten.
func (m *tuiModel) collapseApprovalItem(approvalID string, hintIdx int, summary, status string) bool {
	if m.items == nil || approvalID == "" {
		return false
	}
	idx := -1
	if hintIdx >= 0 && hintIdx < len(*m.items) && (*m.items)[hintIdx].approvalID == approvalID {
		idx = hintIdx
	} else {
		for i := len(*m.items) - 1; i >= 0; i-- {
			if (*m.items)[i].approvalID == approvalID {
				idx = i
				break
			}
		}
	}
	if idx < 0 {
		return false
	}
	it := &(*m.items)[idx]
	if it.approvalReceipt != "" {
		return true
	}
	it.approvalReceipt = summary
	it.approvalStatus = status
	it.cache = ""
	m.prefixDirty = true
	m.refreshViewport()
	return true
}

// stripLeadingApprovalGlyph removes leading whitespace and repeated ⚡/⟂
// markers so receipts and confirm blocks never render double glyphs like "⚡ ⚡".
func stripLeadingApprovalGlyph(s string) string {
	t := strings.TrimSpace(s)
	for {
		switch {
		case strings.HasPrefix(t, "⚡"):
			t = strings.TrimSpace(strings.TrimPrefix(t, "⚡"))
		case strings.HasPrefix(t, "⟂"):
			t = strings.TrimSpace(strings.TrimPrefix(t, "⟂"))
		default:
			return t
		}
	}
}

// egressHeadlineRe condenses the verbose privacy-gate approval prompt into a
// crisp 1-line receipt: "egress (<role>) → <ep> (<host>)".
var egressHeadlineRe = regexp.MustCompile(`(?i)auto suspended:\s*external backend egress\s*\([^)]*\)\s*[—–-]+\s*send\s+(\S+)\s+context\s+to\s+endpoint\s+(\S+)\s*\(([^)]+)\)\??`)

func approvalReceiptSummary(toolName, headline string) string {
	h := stripLeadingApprovalGlyph(headline)
	if m := egressHeadlineRe.FindStringSubmatch(h); m != nil {
		role, ep, rawURL := m[1], m[2], strings.TrimSpace(m[3])
		host := hostOnly(rawURL)
		if i := strings.IndexByte(host, '/'); i >= 0 {
			host = host[:i]
		}
		return fmt.Sprintf("egress (%s) → %s (%s)", role, ep, host)
	}
	if h != "" {
		return h
	}
	if toolName != "" {
		return toolName
	}
	return "action"
}

func (m *tuiModel) addStartupItem(text string, routine bool) {
	*m.items = append(*m.items, convItem{kind: iSys, text: text, routineStartup: routine})
	m.prefixDirty = true
	m.refreshViewport()
}

// drainPacer moves all pending pacer bytes into m.streaming synchronously
// without committing m.streaming to *m.items.
func (m *tuiModel) drainPacer() {
	if rem := m.pacer.drainAll(); rem != "" && m.streaming != nil {
		m.streaming.WriteString(rem)
	}
}

func (m tuiModel) hasStreaming() bool {
	return (m.streaming != nil && m.streaming.Len() > 0) || m.pacer.pendingLen() > 0
}

func (m *tuiModel) flushStreaming() {
	m.drainPacer()
	if m.streaming.Len() == 0 {
		return
	}
	text := m.streaming.String()
	m.streaming.Reset()
	m.addItem(iAsst, text)
}

// updateViewport forwards a message to the viewport and latches followBottom
// from scroll intent. It is the single funnel for every viewport.Update, so the
// latch sees exactly the messages that can scroll: viewport KeyMap keys
// (up/down/pgup/pgdown/half-page) and mouse-wheel events.
//
// Latch rules (event-driven, per the Mashūra plan review — NOT a geometry poll):
//   - Upward scroll that actually moved the offset → disengage follow.
//   - Downward scroll that lands at the bottom → re-engage follow.
//   - Downward input while already at bottom (no offset delta) → re-engage.
//   - Any other message (stream chunks, tool results, resize, unrelated keys)
//     does NOT change the latch — only explicit user scroll intent does.
func (m tuiModel) updateViewport(msg tea.Msg) (tuiModel, tea.Cmd) {
	if m.subCur >= 0 && m.subCur < len(m.subTabs) {
		tab := m.subTabs[m.subCur]
		_, vpH, _ := m.sizes()
		contentH := vpH - 1
		if contentH < 1 {
			contentH = 1
		}
		maxScroll := len(tab.cachedLines) - contentH
		if maxScroll < 0 {
			maxScroll = 0
		}

		delta := 3
		switch ev := msg.(type) {
		case tea.MouseMsg:
			if ev.Action == tea.MouseActionPress {
				switch ev.Button {
				case tea.MouseButtonWheelUp:
					tab.scrollOffset += delta
					if tab.scrollOffset > maxScroll {
						tab.scrollOffset = maxScroll
					}
					tab.followBottom = false
				case tea.MouseButtonWheelDown:
					tab.scrollOffset -= delta
					if tab.scrollOffset <= 0 {
						tab.scrollOffset = 0
						tab.followBottom = true
					}
				}
			}
		case tea.KeyMsg:
			switch ev.String() {
			case "pgup":
				page := contentH / 2
				if page < 1 {
					page = 1
				}
				tab.scrollOffset += page
				if tab.scrollOffset > maxScroll {
					tab.scrollOffset = maxScroll
				}
				tab.followBottom = false
			case "pgdown":
				page := contentH / 2
				if page < 1 {
					page = 1
				}
				tab.scrollOffset -= page
				if tab.scrollOffset <= 0 {
					tab.scrollOffset = 0
					tab.followBottom = true
				}
			case "home":
				tab.scrollOffset = maxScroll
				tab.followBottom = false
			case "end":
				tab.scrollOffset = 0
				tab.followBottom = true
			case "up":
				tab.scrollOffset++
				if tab.scrollOffset > maxScroll {
					tab.scrollOffset = maxScroll
				}
				if maxScroll > 0 {
					tab.followBottom = false
				}
			case "down":
				tab.scrollOffset--
				if tab.scrollOffset <= 0 {
					tab.scrollOffset = 0
					tab.followBottom = true
				}
			}
		}
		return m, nil
	}

	before := m.vp.YOffset
	var cmd tea.Cmd
	m.vp, cmd = m.vp.Update(msg)
	after := m.vp.YOffset

	if after < before {
		// Scrolled up — the user is reading history, stop auto-following.
		m.followBottom = false
		return m, cmd
	}
	if after > before && m.vp.AtBottom() {
		// Scrolled down and reached the bottom — resume following.
		m.followBottom = true
		return m, cmd
	}
	// Downward input while already at bottom produces no offset delta but is
	// still explicit user intent to follow.
	if isDownwardScroll(msg) && m.vp.AtBottom() {
		m.followBottom = true
	}
	return m, cmd
}

// isDownwardScroll reports whether msg is a viewport down-scroll input: a
// down/pgdown/half-page key, or a mouse wheel-down.
func isDownwardScroll(msg tea.Msg) bool {
	switch m := msg.(type) {
	case tea.KeyMsg:
		return key.Matches(m, viewport.DefaultKeyMap().Down) ||
			key.Matches(m, viewport.DefaultKeyMap().PageDown) ||
			key.Matches(m, viewport.DefaultKeyMap().HalfPageDown)
	case tea.MouseMsg:
		return m.Button == tea.MouseButtonWheelDown && m.Action == tea.MouseActionPress
	}
	return false
}

// refreshTickInterval is the throttle interval for streaming-delta viewport
// refreshes. Delta handlers (KindMessageDelta, KindReasoningDelta) defer the
// viewport render by this duration instead of calling refreshViewport()
// synchronously. At ~30fps this coalesces per-chunk tail renders (wrapAnsi,
// ansi.Strip, lipgloss render, strings.Split — each O(tail length)) into
// one render per 33ms, reducing the cumulative refresh cost on long responses.
const refreshTickInterval = 33 * time.Millisecond

// refreshTickMsg is the deferred viewport refresh message. It is armed by
// refreshViewportThrottled() and handled in handleEventMsg. The seq field
// matches the m.refreshSeq generation at arm time; a mismatch means the tick
// is stale (from a prior turn) and is discarded without touching flags.
type refreshTickMsg struct{ seq int }

// refreshViewportThrottled defers a viewport refresh by refreshTickInterval.
// Called by streaming delta handlers (KindMessageDelta, KindReasoningDelta)
// to coalesce expensive per-chunk tail renders. Sets refreshDirty and arms
// a single tick (re-uses an outstanding tick if one is pending). Returns a
// tea.Cmd to be appended to the event handler's cmd list.
//
// All other callers (addItem, reflow, flushStreaming, approval, rotation,
// turn completion, etc.) call refreshViewport() directly, which renders
// immediately and clears refreshDirty. A pending tick that arrives after a
// direct refresh finds refreshDirty=false and becomes a no-op.
func (m *tuiModel) refreshViewportThrottled() tea.Cmd {
	m.refreshDirty = true
	return m.armRefreshTick()
}

// armRefreshTick schedules a deferred refreshTickMsg if one is not already
// pending, without marking the main viewport dirty.
func (m *tuiModel) armRefreshTick() tea.Cmd {
	if m.refreshArmed {
		return nil // tick already pending — it will pick up any dirty flags
	}
	m.refreshArmed = true
	seq := m.refreshSeq
	return tea.Tick(refreshTickInterval, func(time.Time) tea.Msg {
		return refreshTickMsg{seq: seq}
	})
}

// flushSubTab immediately advances contentRev on a subtab with buffered
// AsyncJobProgress updates so renders/copies never see stale cached lines.
func flushSubTab(t *subTab) {
	if t != nil && t.contentDirty {
		t.contentRev++
		t.contentDirty = false
	}
}

// flushDirtySubTabs advances contentRev on all subtabs with buffered
// AsyncJobProgress updates.
func (m *tuiModel) flushDirtySubTabs() {
	for _, t := range m.subTabs {
		flushSubTab(t)
	}
}

// refreshViewport re-renders the viewport. It separates committed items from the
// live streaming tail so that per-chunk updates only re-render the tail —
// O(chunk) rather than O(full transcript). The committed prefix is rebuilt only
// when items change (addItem, reflow, agent.NewConvMsg) or the viewport width changes.
func (m *tuiModel) refreshViewport() {
	w := m.vp.Width
	if w <= 0 {
		// Clear dirty even on early return: a zero-width viewport can't render,
		// but leaving dirty set would cause the tick handler to re-arm
		// indefinitely (no progress possible until a resize). The resize
		// (WindowSizeMsg → reflow) will rebuild the viewport from the
		// streaming builder, so the content is not lost.
		m.refreshDirty = false
		return
	}

	// Clear the dirty flag: a pending refresh tick that arrives after this
	// refresh will find refreshDirty=false and become a no-op.
	m.refreshDirty = false

	// A status-height-flip reflow while sel.active (the copy
	// notice's flash flips effectiveStatusRows) rebuilds
	// plainLines — shifting row numbers relative to the live
	// selection (computed against the pre-rebuild plainLines).
	// Defer the rebuild while active: the rows the selection was
	// computed against stay fixed through the copy frame, so the
	// settled-offset restore below anchors the page the user
	// released on. The flip is deferred, not dropped — the next
	// non-active refresh runs the rebuild with correct
	// post-selection rows. (The deferred rebuild does NOT shift
	// the selection: sel.active goes false on KeyMsg/WindowSizeMsg
	// and the final refresh rebuilds plainLines from scratch
	// then.)
	deferRebuild := m.sel.active && (m.prefixDirty || m.prefixW != w)
	// While sel.active, plainLines MUST NOT be rebuilt: the
	// selection's row numbers are plainLines-relative, so a
	// rebuild shifts them and the settle restore pins a stale
	// row. Defer the ENTIRE committed-prefix block while active
	// (not just prefixDirty — the width-change path rebuilds too).
	// plainLines stays exactly the slice the selection was
	// computed against until the selection clears.

	// --- committed prefix ---
	if !deferRebuild && (m.prefixDirty || m.prefixW != w) {
		hideDiag := m.outputMode == config.OutputModeSimple
		// Inner width for items rendered inside a turn box: the box border
		// consumes turnBoxBorderW columns per side.
		innerW := w - turnBoxBorderW
		if innerW < 1 {
			innerW = 1
		}

		// Group items into turn-pairs by index ranges into *m.items (NOT
		// value copies — cache writes must persist in the original slice).
		// Each group starts at an iUser item and includes all following
		// non-iUser items until the next iUser. Items before the first iUser
		// (e.g. resume notes) form their own group.
		type itemRange struct{ start, end int } // end exclusive
		var groups []itemRange
		groupStart := -1
		for i := range *m.items {
			item := &(*m.items)[i]
			if item.kind == iDiag && item.ledger == nil && hideDiag {
				continue
			}
			if item.routineStartup && hideDiag {
				continue
			}
			if item.kind == iUser && groupStart >= 0 {
				groups = append(groups, itemRange{groupStart, i})
				groupStart = i
			} else if groupStart < 0 {
				groupStart = i
			}
		}
		if groupStart >= 0 {
			groups = append(groups, itemRange{groupStart, len(*m.items)})
		}

		var sb strings.Builder      // styled output (with boxes in debug, borderless in simple)
		var plainSB strings.Builder // plain mirror (no boxes, for copy)
		simpleNotebook := m.outputMode == config.OutputModeSimple
		for gi, gr := range groups {
			var content strings.Builder
			if simpleNotebook {
				// Concept C borderless notebook framing: ▍ user prompt,
				// dynamic 5-col ├─/└─ tree-connected activity lines
				// (collapsed approval receipts + ledger), blank line, then
				// assistant Markdown prose.
				var activityLines []string
				var afterActivity []int
				var hasUser bool
				var userBlock string
				var preItems []int

				for i := gr.start; i < gr.end; i++ {
					item := &(*m.items)[i]
					if hideDiag && item.kind == iDiag && item.ledger == nil {
						continue
					}
					if hideDiag && item.routineStartup {
						continue
					}
					switch {
					case item.kind == iUser && !hasUser:
						hasUser = true
						if item.cache == "" || item.cacheW != w || item.cacheMode != m.outputMode {
							item.cache = renderSimpleUserPrompt(item.text, w)
							item.cacheW = w
							item.cacheMode = m.outputMode
						}
						userBlock = item.cache
					case item.approvalReceipt != "":
						actW := w - treeGutterW
						if w <= 8 {
							actW = w
						}
						if actW < 1 {
							actW = 1
						}
						activityLines = append(activityLines, renderApprovalReceiptText(item.approvalReceipt, item.approvalStatus, actW))
					case item.kind == iDiag && item.ledger != nil:
						actW := w - treeGutterW
						if actW < 1 {
							actW = 1
						}
						if item.cache == "" || item.cacheW != actW || item.cacheMode != m.outputMode {
							item.cache = renderLedger(item.ledger, actW)
							item.cacheW = actW
							item.cacheMode = m.outputMode
						}
						for _, ln := range strings.Split(item.cache, "\n") {
							if strings.TrimSpace(ansi.Strip(ln)) != "" {
								activityLines = append(activityLines, ln)
							}
						}
					case !hasUser:
						preItems = append(preItems, i)
					default:
						afterActivity = append(afterActivity, i)
					}
				}

				first := true
				appendBlock := func(block string) {
					if block == "" {
						return
					}
					if !first {
						content.WriteString("\n\n")
					}
					first = false
					content.WriteString(block)
				}
				for _, i := range preItems {
					item := &(*m.items)[i]
					if item.cache == "" || item.cacheW != w || item.cacheMode != m.outputMode {
						item.cache = renderItem(*item, w, m.outputMode)
						item.cacheW = w
						item.cacheMode = m.outputMode
					}
					appendBlock(item.cache)
				}
				if hasUser {
					appendBlock(userBlock)
				}
				if len(activityLines) > 0 {
					treeBlock := renderTreeLines(activityLines, w)
					if !first {
						content.WriteByte('\n')
					}
					first = false
					content.WriteString(treeBlock)
				}
				for _, i := range afterActivity {
					item := &(*m.items)[i]
					if item.cache == "" || item.cacheW != w || item.cacheMode != m.outputMode {
						item.cache = renderItem(*item, w, m.outputMode)
						item.cacheW = w
						item.cacheMode = m.outputMode
					}
					appendBlock(item.cache)
				}
				if gi > 0 {
					sb.WriteString("\n\n")
					plainSB.WriteString("\n\n")
				}
				rendered := content.String()
				sb.WriteString(rendered)
				plainSB.WriteString(ansi.Strip(rendered))
				continue
			}

			first := true
			for i := gr.start; i < gr.end; i++ {
				item := &(*m.items)[i]
				if hideDiag && item.kind == iDiag && item.ledger == nil {
					continue
				}
				if hideDiag && item.routineStartup {
					continue
				}
				if !first {
					// Insert a dim separator line between the user prompt
					// and the assistant response, left-aligned with the text.
					if item.kind == iAsst || item.kind == iSys || item.kind == iDiag {
						sepW := innerW * 3 / 5 // 60% of inner width
						if sepW > 40 {
							sepW = 40
						}
						sep := styleHairline.Render(strings.Repeat("─", sepW))
						content.WriteByte('\n')
						content.WriteString(sep)
					}
					content.WriteByte('\n')
				}
				first = false
				if item.cache == "" || item.cacheW != innerW || (item.ledger != nil && item.cacheMode != m.outputMode) {
					item.cache = renderItem(*item, innerW, m.outputMode)
					item.cacheW = innerW
					item.cacheMode = m.outputMode
				}
				content.WriteString(item.cache)
			}
			boxed := styleTurnBox.Width(innerW).Render(content.String())
			if gi > 0 {
				sb.WriteByte('\n')
			}
			sb.WriteString(boxed)
			// Plain mirror: content without box borders (for clean copy).
			if gi > 0 {
				plainSB.WriteByte('\n')
			}
			plainSB.WriteString(ansi.Strip(content.String()))
		}
		m.prefixStyled = sb.String()
		m.prefixLines = strings.Split(strings.ReplaceAll(m.prefixStyled, "\r\n", "\n"), "\n")
		m.prefixPlain = strings.Split(ansi.Strip(m.prefixStyled), "\n")
		m.prefixPlainNoBox = strings.Split(plainSB.String(), "\n")
		m.prefixDirty = false
		m.prefixW = w
	}

	// --- streaming tail ---
	// During extended thinking: render live reasoning (dim/italic) above any
	// in-flight content. Once reasoningDone is set the reasoning has already been
	// committed as an iSys item; only content remains in m.streaming. In simple
	// mode the live reasoning BODY is suppressed (only the status line shows
	// "reasoning"); the committed collapsed "· thought" line is an iDiag item and
	// is hidden by the prefix filter. The answer streaming tail always shows.
	var tailStyled string
	var tailPlain []string
	var tailPlainNoBox []string
	showLiveReasoning := m.reasoning != nil && m.reasoning.Len() > 0 && !m.reasoningDone &&
		m.outputMode != config.OutputModeSimple
	// Compact in-place tool line: the latest completed call this turn, dim,
	// prefixed with the call count. Because it renders as part of the live
	// tail, each completion REPLACES the previous line instead of stacking
	// one line per call; the turn-end handler commits a single collapsed
	// summary. Only shown mid-turn while a tail box exists.
	toolTailLine := ""
	if len(m.turnToolTrail) > 0 && m.state == stateStreaming {
		innerW := w - turnBoxBorderW
		if innerW < 1 {
			innerW = 1
		}
		if m.outputMode == config.OutputModeSimple {
			toolTailLine = renderLiveLedgerTail(m.turnToolTrail, innerW)
		} else {
			last := m.turnToolTrail[len(m.turnToolTrail)-1]
			text := last.line
			if text == "" {
				// Legacy event without ToolLine — synthesize from name only.
				text = "· " + last.name
			}
			// toolLine already begins with "· " — replace it with the call count
			// so the in-place line reads "N· read_file foo.go → …" and each
			// completion replaces the previous line's content.
			body := strings.TrimPrefix(text, "· ")
			toolTailLine = dim2(sprint("%d· %s", len(m.turnToolTrail), body))
			toolTailLine = wrapAnsi(toolTailLine, innerW)
		}
	}

	if showLiveReasoning || m.streaming.Len() > 0 || toolTailLine != "" {
		if m.outputMode == config.OutputModeSimple {
			var sb strings.Builder
			if toolTailLine != "" {
				sb.WriteString(renderTreeLines([]string{toolTailLine}, w))
				if m.streaming.Len() > 0 {
					sb.WriteString("\n\n")
				}
			}
			if m.streaming.Len() > 0 {
				sb.WriteString(renderStreaming(m.streaming.String(), w))
			}
			tailStyled = sb.String()
			tailPlain = strings.Split(ansi.Strip(tailStyled), "\n")
			tailPlainNoBox = tailPlain
		} else {
			innerW := w - turnBoxBorderW
			if innerW < 1 {
				innerW = 1
			}
			var sb strings.Builder
			if toolTailLine != "" {
				sb.WriteString(toolTailLine + "\n")
			}
			if showLiveReasoning {
				sb.WriteString(renderReasoning(m.reasoning.String(), innerW, m.reasoningExpanded))
			}
			if m.streaming.Len() > 0 {
				sb.WriteString(renderStreaming(m.streaming.String(), innerW))
			}
			rawPlain := ansi.Strip(sb.String())
			// Wrap the streaming tail in a turn box so live content is visually
			// grouped with the same border as committed turns.
			tailStyled = styleTurnBox.Width(w - turnBoxBorderW).Render(sb.String())
			tailPlain = strings.Split(ansi.Strip(tailStyled), "\n")
			tailPlainNoBox = strings.Split(rawPlain, "\n")
		}
	}

	// Merge plain lines for selection hit-testing. Avoid a trailing empty line
	// from the prefix when there is also a tail (the prefix always ends in "\n").
	if len(tailPlain) > 0 {
		prefix := m.prefixPlain
		if len(prefix) > 0 && prefix[len(prefix)-1] == "" {
			prefix = prefix[:len(prefix)-1]
		}
		m.plainLinesBuf = append(append(m.plainLinesBuf[:0], prefix...), tailPlain...)
		m.plainLines = m.plainLinesBuf

		// No-box mirror for clean clipboard copy.
		prefixNB := m.prefixPlainNoBox
		if len(prefixNB) > 0 && prefixNB[len(prefixNB)-1] == "" {
			prefixNB = prefixNB[:len(prefixNB)-1]
		}
		m.plainLinesNoBoxB = append(append(m.plainLinesNoBoxB[:0], prefixNB...), tailPlainNoBox...)
		m.plainLinesNoBox = m.plainLinesNoBoxB
	} else {
		m.plainLines = m.prefixPlain
		m.plainLinesNoBox = m.prefixPlainNoBox
	}

	// Capture the pre-swap offset so a paused reader's position survives the
	// SetContent below (which may change maxYOffset via rewrap).
	oldOffset := m.vp.YOffset

	// highlightedContent() builds the whole content; SetContent on the
	// viewport then slices it on View. We pass only the visible window (plus
	// the selection span) so a drag across a long session does not
	// re-join the entire transcript on every motion step. The viewport's
	// TotalLineCount changes, but renderSelection pins YOffset and no
	// scroll happens mid-drag (follow is suppressed while active).
	//
	// The window path is a PER-MOTION-STEP optimization only: see the
	// release handler in tui_select.go — on release the full content
	// is restored (no window swap), so the window never survives a
	// release. The earlier FACT-1 jump came from this path firing on
	// the post-copy frame, when the window's anchor (m.vp.YOffset at
	// window time) disagreed with the rendered content's first line,
	// putting content-line-0000's page at the top. The invariant now:
	// while sel.active, highlightedWindow's `lo` is sel.windowLo —
	// the plainLines offset captured on the FIRST motion, before
	// renderSelection switched the viewport to page-space 0.
	// (Reading vp.YOffset inside highlightedWindow re-derived lo=0
	// on the second motion and rebuilt the window as
	// plainLines[0:vpH] mid-drag — the jump the user saw on
	// 62c5edc; see tui_select.go windowLo.) The post-window offset
	// restore below keeps the page-space offset self-consistent.
	// The release
	// handler never calls renderSelection(), so this path only runs
	// for the motion steps of an in-flight drag.
	// sel.active is still true here (the release handler keeps
	// it so the highlight persists past the copy). The window path
	// draws the window only while the drag is IN FLIGHT
	// (sel.dragging); the post-copy frame (release's full-content
	// restore must survive the copy notice's reflow) goes through
	// the else path below (full content, true offset, highlight
	// re-installed by the next refresh). See the release handler
	// in tui_select.go.
	//
	// offset seam for the full-content restore: the motion
	// step's window left the viewport's offset page-space
	// (0) while the full content's true offset is the
	// plainLines offset the release handler saved into
	// settleOffset (see tui_select.go's release handler).
	// Restore it here BEFORE the swap: the full-content else
	// path preserves oldOffset, so a page-space 0 would jump
	// to the top.
	// While sel.dragging the window keeps page space (the pin
	// below restores to 0, which is correct for the window);
	// while active-but-not-dragging (the post-release frames)
	// the full content takes the saved plainLines offset.
	//
	// The release handler's refreshViewport (this call on the
	// release frame ITSELF) must install the full content at
	// the settled plainLines offset — the else branch below
	// preserves oldOffset, which is the window's 0. So
	// active-but-not-dragging restores the SAVED offset here
	// regardless of oldOffset. The settle pin is the SAME
	// as the post-copy frame's.
	if m.sel.active && !m.sel.dragging && m.settleOffsetOK {
		oldOffset = m.settleOffset
	}
	if m.sel.active && m.sel.dragging {
		sr, sc, er, ec := m.sel.ordered()
		m.vp.SetContent(m.highlightedWindow(sr, sc, er, ec))
		m.vpContentVer++
	} else if len(tailStyled) == 0 {
		m.vp.SetContentLines(m.prefixLines)
		m.vpContentVer++
	} else if len(m.prefixStyled) == 0 {
		m.vp.SetContent(tailStyled)
		m.vpContentVer++
	} else {
		tailLines := strings.Split(strings.ReplaceAll(tailStyled, "\r\n", "\n"), "\n")
		m.vpLinesBuf = append(append(m.vpLinesBuf[:0], m.prefixLines...), tailLines...)
		m.vp.SetContentLines(m.vpLinesBuf)
		m.vpContentVer++
	}
	// While sel.active the swap above (else path) installed the
	// full content at plainLines space — but the viewport's line
	// slice was the WINDOW's line slice (renderSelection's
	// highlightedWindow); SetContent replaces it wholesale with
	// the full content's line slice, so the offset must be
	// recomputed (the SetContent below is what changed
	// TotalLineCount back to the full transcript).
	//
	// The else branch below (follow/preserve) does the recompute
	// via SetYOffset(oldOffset) — which, for the release's
	// active-but-not-dragging path, was overridden to the settle
	// offset above. That IS the restore. What remains broken is
	// described in the FACT-1 comment in tui_select.go's release
	// handler: with the seam correct, the RELEASE frame still
	// jumped — because the frame right after was the
	// copiedMsg→reflow frame, which rebuilds plainLines on the
	// NEW status height (deferRebuild defers it while active,
	// but reflow() sets prefixDirty AFTER refreshViewport reads
	// it — see reflow() below for the deferred-case ordering).
	// Follow or preserve position after the content swap. SetContent self-clamps
	// only on shrink (YOffset > len-1); on growth it leaves the offset where it
	// was, which is exactly the "follows a few lines then cut off" symptom. The
	// persistent followBottom latch decides, instead of a pre-SetContent
	// AtBottom() snapshot that maxYOffset growth invalidates.
	//
	// FACT 1 (jump to the top on release) came from the branch below
	// being taken on the post-copy frame: with the window swap,
	// SetYOffset(oldOffset) clamped to the window's max offset (0
	// for a one-page window) and the displayed page became the
	// window's top — plainLines row 0 — while the model's offset
	// still said ~41. The fix is what the release handler does: on
	// release this path is not taken at all (the full content is
	// installed with its true offset).
	//
	// While a selection is active, never auto-follow (suppress, don't clear the
	// latch): renderSelection pins the offset explicitly and a mid-drag
	// GotoBottom would yank the view out from under the mouse.
	//
	// The pointer case the report hinges on (FACT 1, middle):
	// the press handler also reflows — which lands HERE with
	// sel.active still true only if the previous selection was
	// still highlighted; a fresh press starts with sel.active
	// false (the clear above cleared it). So on a fresh press
	// in a scrolled-up middle view, GotoBottom fires only when
	// followBottom is still true — which wheel-up unsets. So the
	// graph is: followBottom=false → SetYOffset(oldOffset)
	// preserve → the press page is preserved. Decided: the
	// remaining FACT-1 cause is NOT the press reflow's GotoBottom
	// (followBottom cleared by the wheel).
	if m.followBottom && !m.sel.active && !m.sel.pressed {
		m.vp.GotoBottom()
	} else {
		// While sel.active, YOffset is page-space (set to 0 by
		// renderSelection; see highlightedWindow's anchoring) — the
		// window IS the page, so restoring oldOffset (plainLines
		// space) here would mismatch the content (the window's first
		// line is plainLines row `oldOffset`, already at offset 0).
		// In the non-selection path this is a plain preserve.
		//
		// ACTIVE-BUT-NOT-DRAGGING: SetContent above installed the
		// FULL content (else path), so the viewport's line slice is
		// the full transcript's — but the active-seam above set
		// oldOffset to the settle offset (plainLines space) while
		// sel.active. Restoring it here would jump the window's
		// content to page-space 0 in the FULL-content slice... but
		// the full content's Offset IS the settle row, and the
		// settle row is the press page. The else below restores
		// oldOffset ONLY when !sel.active; when active, the
		// viewport's YOffset stays at the page-space value from
		// renderSelection (0) — which, in the FULL-content slice,
		// is content line 0000. That mismatch is the release-frame
		// jump. It is preventable only by leaving YOffset at the
		// OFFSET's plainLines value (settle), not the window's 0.
		if !m.sel.active {
			m.vp.SetYOffset(oldOffset)
		} else if m.settleOffsetOK && !m.sel.dragging {
			m.vp.SetYOffset(oldOffset) // == settleOffset (plainLines space)
		}
	}
}

const (
	// treeGutterW is the uniform display-column width of simple-mode tree
	// connectors ("  ├─ ", "  └─ ") and continuation prefixes ("  │  ", "     ").
	treeGutterW = 5
	// userBarW is the display-column width of the simple-mode user bar ("▍ ").
	userBarW = 2
)

// formatApprovalResolvedStatus maps an event.ApprovalResolved payload to a
// concise, auditable receipt status preserving decline reasons when present.
func formatApprovalResolvedStatus(outcome, reason string) string {
	switch outcome {
	case "approved":
		return "approved"
	case "allowed_reads":
		return "reads allowed"
	case "granted":
		return "granted"
	case "declined":
		if r := strings.TrimSpace(reason); r != "" {
			return "declined: " + r
		}
		return "declined"
	default:
		return "resolved"
	}
}

// renderSimpleUserPrompt renders a borderless user prompt with a warm left bar.
// Omits the 2-column bar on degenerate widths <= 2 so content still fits.
func renderSimpleUserPrompt(text string, w int) string {
	if w <= userBarW {
		if w < 1 {
			w = 1
		}
		return styleUserText.Render(wrapAnsi(text, w))
	}
	bar := styleState.Render("▍ ")
	contentW := w - userBarW
	wrapped := wrapAnsi(text, contentW)
	lines := strings.Split(wrapped, "\n")
	for i, ln := range lines {
		lines[i] = bar + styleUserText.Render(ln)
	}
	return strings.Join(lines, "\n")
}

// renderApprovalReceiptText formats a collapsed 1-line approval receipt,
// normalizing embedded newlines and truncating only the summary so the
// decision badge always stays visible on the same line.
func renderApprovalReceiptText(summary, status string, w int) string {
	badge := dim2("[" + status + "]")
	if strings.Contains(status, "approved") || strings.Contains(status, "allowed") || strings.Contains(status, "granted") {
		badge = styleOK("[" + status + "]")
	}
	norm := stripLeadingApprovalGlyph(strings.Join(strings.Fields(summary), " "))
	prefix := styleState.Render("⚡") + " "
	full := prefix + norm + " " + badge
	if w <= 0 || lipgloss.Width(full) <= w {
		return full
	}
	budget := w - lipgloss.Width(prefix) - 1 - lipgloss.Width(badge)
	if budget < 1 {
		return ansi.Truncate(full, w, "")
	}
	return prefix + truncateForDisplay(norm, budget) + " " + badge
}

// renderTreeLines joins logical activity lines with uniform 5-column
// tree connectors ("  ├─ " / "  └─ " and continuations "  │  " / "     ").
// Degrades without connectors when width <= 8 while still wrapping to w.
func renderTreeLines(lines []string, w int) string {
	if len(lines) == 0 {
		return ""
	}
	if w <= 8 {
		if w < 1 {
			w = 1
		}
		out := make([]string, 0, len(lines))
		for _, ln := range lines {
			out = append(out, wrapAnsi(ln, w))
		}
		return strings.Join(out, "\n")
	}
	contentW := w - treeGutterW
	var out []string
	for i, ln := range lines {
		isLast := i == len(lines)-1
		firstPrefix := styleTextFaint.Render("  ├─ ")
		contPrefix := styleTextFaint.Render("  │  ")
		if isLast {
			firstPrefix = styleTextFaint.Render("  └─ ")
			contPrefix = "     "
		}
		wrapped := wrapAnsi(ln, contentW)
		parts := strings.Split(wrapped, "\n")
		for j, p := range parts {
			if j == 0 {
				out = append(out, firstPrefix+p)
			} else {
				out = append(out, contPrefix+p)
			}
		}
	}
	return strings.Join(out, "\n")
}

// renderItem renders one committed item, word-wrapped to width.
func renderItem(item convItem, w int, mode config.OutputMode) string {
	switch item.kind {
	case iUser:
		// User prompt: amber text, no arrow marker. Indented to align
		// with assistant content (no extra prefix).
		wrapped := wrapAnsi(item.text, w)
		return lipgloss.NewStyle().Foreground(lipgloss.Color("33")).Render(wrapped)

	case iAsst:
		// Assistant responses are markdown — format them (headings, bold, lists,
		// code blocks). glamour handles wrapping to w itself. The width w here
		// is already the turn-box inner width (set by refreshViewport).
		return renderMarkdown(item.text, w)

	case iDiag:
		if item.ledger != nil && mode == config.OutputModeSimple {
			return renderLedger(item.ledger, w)
		}
		return wrapAnsi(item.text, w)

	default: // iSys (actionable notes) and iDiag (diagnostic notes, pre-styled)
		base := wrapAnsi(item.text, w)
		if item.approvalReceipt != "" && mode != config.OutputModeSimple {
			badge := dim2("  [" + item.approvalStatus + "]")
			if strings.Contains(item.approvalStatus, "approved") ||
				strings.Contains(item.approvalStatus, "allowed") ||
				strings.Contains(item.approvalStatus, "granted") {
				badge = styleOK("  [" + item.approvalStatus + "]")
			}
			return base + "\n" + badge
		}
		return base
	}
}

// renderStreaming renders live in-flight SSE content.
func renderStreaming(text string, w int) string {
	wrapped := wrapAnsi(text, w)
	return lipgloss.NewStyle().Foreground(lipgloss.Color("252")).Render(wrapped)
}

// maxReasoningCollapsedLines bounds how many lines of live reasoning are shown
// when collapsed (the default). The last N lines are shown plus an indicator.
const maxReasoningCollapsedLines = 5

// renderReasoning renders live extended-thinking text: dim + italic so it is
// visually distinct from the final answer and clearly marked as transient.
// When collapsed and the text exceeds maxReasoningCollapsedLines, only the
// last N lines are shown with a dim "expand" indicator.
func renderReasoning(text string, w int, expanded bool) string {
	wrapped := wrapAnsi(text, w)
	lines := strings.Split(wrapped, "\n")

	if !expanded && len(lines) > maxReasoningCollapsedLines {
		hidden := len(lines) - maxReasoningCollapsedLines
		indicator := fmt.Sprintf("⋯ +%d lines (ctrl+e to expand)", hidden)
		shown := append([]string{indicator}, lines[len(lines)-maxReasoningCollapsedLines:]...)
		wrapped = strings.Join(shown, "\n")
	}

	return lipgloss.NewStyle().Foreground(lipgloss.Color("240")).Italic(true).Render(wrapped)
}

// sizes returns the layout dimensions using the current effective status row
// count. It is the backward-compatible wrapper around sizesWithStatusHeight,
// used by reflow(), event handlers, and tests. View() calls
// sizesWithStatusHeight directly with a pre-computed row count to avoid a
// redundant statusLines() call (see View's doc comment).
func (m tuiModel) sizes() (vpW, vpH, inputOuterH int) {
	return m.sizesWithStatusHeight(m.effectiveStatusRows())
}

// sizesWithStatusHeight computes layout dimensions given a pre-computed
// effective status row count (0 when the status zone is hidden). This allows
// View() to compute statusLines() once and pass len(lines) here for layout,
// then reuse the same lines for rendering — avoiding a duplicate facade.Info()
// + Consent() + segment-rendering pass per frame.
//
// The parameter is the effective rendered status-row count, NOT statusRows()
// — it is 0 when hidden, otherwise len(statusLines()). sizes() delegates here
// with effectiveStatusRows(), which applies the same visibility gate.
func (m tuiModel) sizesWithStatusHeight(statusH int) (vpW, vpH, inputOuterH int) {
	// Input box = border (borderH) + textarea + 1-row breathing spacer above
	// the composer input when the status zone is visible. When statusH > 0,
	// the final status line embeds into the horizontal divider rule, but we
	// preserve topBorderH = borderH (or borderH - 1 + 1 spacer row) so
	// descenders and lower Braille dots have breathing room from the input line.
	topBorderH := borderH
	inputOuterH = m.ta.Height() + topBorderH + statusH
	tabH := 0
	if len(m.subTabs) > 0 {
		tabH = 1
	}
	// The pane gets what the terminal leaves after the fixed chrome — clamped
	// to a one-row floor. There is deliberately NO readable-minimum floor
	// here: on terminals shorter than the chrome itself, a taller reservation
	// would overflow the AltScreen (sizes() and View() must always agree, and
	// lipgloss crops over-height renders rather than shrinking them).
	topOuterH := m.height - inputOuterH - m.completionHeight() - tabH
	if topOuterH < 1 {
		topOuterH = 1
	}
	vpH = topOuterH - borderH
	// The inner viewport can be negative when the outer pane is ≤ the border;
	// floor at one row — the pane style crops the surplus either way.
	if vpH < 1 {
		vpH = 1
	}
	// Full width: the right sidebar was removed (WP-9.1), so the conversation
	// pane spans the whole terminal. Clamp to ≥1 for degenerate narrow terminals.
	vpW = m.width - borderW
	if vpW < 1 {
		vpW = 1
	}
	return
}

func (m tuiModel) reflow() tuiModel {
	defer timeline.Accum("tui reflow (re-wrap + viewport refresh)")()
	vpW, vpH, _ := m.sizes()
	m.vp.Width = vpW
	m.vp.Height = vpH
	// Compact mode shrinks the input to one row; the textarea's width leaves
	// room for the prompt bar.
	m.ta.SetHeight(m.inputRows())
	m.ta.SetWidth(m.width - textareaChromeW - promptBarW)
	// Only a content-width change forces a committed-item re-wrap.
	// A status-height flip reaches here with the same width: the
	// prefix caches are keyed by width, so marking them dirty made
	// every status flip (copy flash, state change) pay a full
	// transcript re-render (Part B1: 474 ms at 2000 messages, even
	// for an unchanged size). The height change itself is handled
	// by the new vp.Height above + refreshViewport's content swap.
	if m.prefixW != vpW {
		m.prefixDirty = true
	}
	m.refreshViewport()
	return m
}

// convPaneKey identifies a conversation-pane render: installed
// content version, scroll offset, pane geometry, item count and
// the splash flag. The active sub-tab is identified by its
// buffer POINTER (tabBuf), not its index: closing the focused
// tab can put a different tab at the same index with an equal
// buffer length, and index+length would serve its output from
// the cache under the new tab (a stale pane aliasing). tabBufLen
// (the active tab buffer's byte length) and tabRev (content revision)
// are carried too: sub-tab output is appended or updated in place,
// and fixed 64KiB snapshots can have identical lengths with incremented
// revisions — tabRev ensures cache invalidation.
type convPaneKey struct {
	ver, yOff, w, h, nItems, tabBufLen int
	tabRev                             uint64
	tabScrollOff                       int
	tabBuf                             *strings.Builder
	splash                             bool
	boot                               string // start-up status drawn on the splash's last row
}

// convPaneCache is the heap-shared pane render cache (see view()).
type convPaneCache struct {
	key      convPaneKey
	rendered string
}

// resizeTickInterval is how long a width change waits before the
// deferred prefix re-wrap runs. Long enough to coalesce the burst
// of WindowSizeMsgs a drag-resize sends, short enough that the
// re-wrapped frame follows promptly. Each width change bumps
// resizeSeq and re-arms; only the newest tick rebuilds.
const resizeTickInterval = 50 * time.Millisecond

// resizeReflowMsg performs the deferred width-change re-wrap.
type resizeReflowMsg struct{ seq int }

// reflowResize handles a WindowSizeMsg. A height-only change
// reflows immediately (no re-wrap needed: the prefix caches are
// width-keyed). A content-width change updates the geometry ONLY
// and defers the expensive prefix re-wrap to a 50 ms tick, so the
// resize frame is fast (Part B1 target: <50 ms at 2000 messages;
// the re-wrap measured 474 ms). The frame meanwhile shows the
// old-width rendering in the new-size viewport — correctly shaped,
// re-wrapped 50 ms later. A burst of resizes coalesces: pending
// stays set and the already-armed tick rebuilds at the final
// width. While pending, any refreshViewport (streaming, addItem)
// rebuilds the prefix early at the new width — correct; the tick
// then finds prefixW == vp.Width and skips the duplicate rebuild.
func (m tuiModel) reflowResize() (tuiModel, tea.Cmd) {
	vpW, vpH, _ := m.sizes()
	widthChanged := m.prefixW != vpW
	// prefixW == 0 means the prefix was never built (first size on
	// a resumed session): nothing to defer — reflow immediately so
	// the first frame has content instead of waiting for a tick.
	if !widthChanged || m.prefixW == 0 {
		return m.reflow(), nil
	}
	// Geometry only: vp dims + textarea. No refreshViewport here —
	// the viewport keeps its installed content until the tick.
	m.vp.Width = vpW
	m.vp.Height = vpH
	m.ta.SetHeight(m.inputRows())
	m.ta.SetWidth(m.width - textareaChromeW - promptBarW)
	m.resizePending = true
	m.prefixDirty = true // the tick rebuilds; early refreshes rebuild too
	m.resizeSeq++
	seq := m.resizeSeq
	return m, tea.Tick(resizeTickInterval, func(time.Time) tea.Msg { return resizeReflowMsg{seq: seq} })
}

// reflowIfStatusHeightChanged reflows only when the status zone's row count
// flipped (1↔2). The status line height is content-dependent, so every
// mutation that can add/remove/widen a segment — state transitions, t/s
// updates, flash set/clear, model switches, search enter/exit — must be
// followed by this guard or the viewport reservation and the render drift
// apart by a row (the AltScreen overflow bug class).
func (m tuiModel) reflowIfStatusHeightChanged(before int) tuiModel {
	if m.effectiveStatusRows() != before {
		return m.reflow()
	}
	return m
}

// -- layout-height guard note (Part 4, item 1; Mashūra 0.8.4 review,
// finding 3): reflowIfStatusHeightChanged takes the EFFECTIVE rendered
// row count at every call site. Every caller used to take the UNGATED
// statusRows() (1 even when the status zone is hidden) and compare it
// against effectiveStatusRows() (0 when hidden: statusVisible()==false
// in compact mode or on the splash). A transition that crossed the
// visibility gate in either direction (a host-only TurnStarted is the
// canonical one) fired a spurious reflow for a row the user cannot see,
// or skipped one, and View() and sizes() disagreed by one row for one
// frame. The guard itself is unchanged; the parameter is now
// effectiveStatusRows() everywhere (30 call sites).

// startDotTick arms a single 200 ms tick for the pulsing activity dot.
// The tick self-terminates: the dotTickMsg handler only re-arms when busy.
func startDotTick(gen uint64) tea.Cmd {
	return tea.Tick(200*time.Millisecond, func(time.Time) tea.Msg { return dotTickMsg{gen: gen} })
}

// shouldAnimateNib reports whether the activity dot / writing-nib tick loop
// should run. Returns false when idle (or waiting at a confirm gate without a
// rotation or active job tab) so background ticks stop and idle CPU is zero.
func (m tuiModel) shouldAnimateNib() bool {
	if m.state == stateConfirm {
		return m.rotating || m.hasActiveJobTab()
	}
	return m.state != stateIdle || m.rotating || m.hasActiveJobTab() || m.runningTool != nil || m.pacer.pendingLen() > 0
}

// ensureDotTick idempotently arms the activity-dot / writing-nib tick when
// animation is needed and no chain is currently armed.
func (m tuiModel) ensureDotTick() (tuiModel, tea.Cmd) {
	if !m.shouldAnimateNib() {
		return m, nil
	}
	return m.startDotTickIfUnarmed()
}

// beginRotate starts a rotation display window: sets the rotating flag plus
// the label fields (rotationStart/rotationKind), arms the dot tick so the
// pulsing dot and elapsed timer animate during the rotation, and resets the
// blocked-send note dedupe. Returns the updated model and the rotation Cmd —
// callers must append the Cmd. Every rotation entry point (command results
// and the resume picker) must go through this helper so the indicator, the
// tick, and send-blocking stay in sync.
func (m tuiModel) beginRotate(kind rotateKind, req rotationRequest) (tuiModel, tea.Cmd) {
	m.rotating = true
	m.rotationStart = time.Now()
	m.rotationKind = kind
	m.rotationNoteShown = false
	m, tick := m.startDotTickIfUnarmed()
	cmd := m.beginRotation(req)
	if tick != nil {
		return m, tea.Batch(tick, cmd)
	}
	return m, cmd
}

// startDotTickIfUnarmed returns a startDotTick command only if no tick is
// currently armed (m.dotArmed == false), and sets dotArmed. This prevents
// duplicate recurring tick chains when multiple sources (turn start, detached
// async-job tabs) would otherwise each arm their own loop (review).
func (m tuiModel) startDotTickIfUnarmed() (tuiModel, tea.Cmd) {
	if m.dotArmed {
		return m, nil
	}
	m.dotTickGen++
	m.dotArmed = true
	return m, startDotTick(m.dotTickGen)
}

// wrapAnsi word-wraps s to at most width visible columns per line,
// preserving existing newlines and ANSI escape sequences.
func wrapAnsi(s string, width int) string {
	if width <= 0 {
		return s
	}
	var out []string
	for _, line := range strings.Split(s, "\n") {
		out = append(out, wrapAnsiLine(line, width))
	}
	return strings.Join(out, "\n")
}

func wrapAnsiLine(s string, width int) string {
	if width <= 0 {
		return s
	}
	// Fast path: pure printable ASCII + CSI SGR (\x1b[...m) sequences.
	// Handles the common case in a single O(n) pass with zero lipgloss.Width
	// calls and zero per-rune allocations.
	if out, ok := wrapAnsiLineASCII(s, width); ok {
		return out
	}
	if lipgloss.Width(s) <= width {
		return s
	}
	// Extract leading ANSI codes so they can be re-applied on continuation lines,
	// fixing the bug where dim/color styling is lost after a mid-line wrap.
	prefix := leadingAnsiCodes(s)
	var lines []string
	for lipgloss.Width(s) > width {
		cut := wrapPoint(s, width)
		seg := s[:cut]
		if prefix != "" {
			seg += "\x1b[0m" // self-contained: close any open codes at segment end
		}
		lines = append(lines, seg)
		continuation := strings.TrimLeft(s[cut:], " ")
		if prefix != "" && continuation != "" {
			continuation = prefix + continuation // re-open codes on continuation
		}
		s = continuation
	}
	if s != "" {
		lines = append(lines, s)
	}
	return strings.Join(lines, "\n")
}

// wrapAnsiLineASCII wraps s in a single O(n) pass when s contains only
// printable ASCII bytes (0x20..0x7E) and CSI SGR sequences (\x1b[...m with
// parameter bytes in '0'..'9', ';', ':'). Returns ("", false) if any other
// byte or escape sequence is present so the caller falls back to the full
// Unicode/ANSI path.
func wrapAnsiLineASCII(s string, width int) (string, bool) {
	if width <= 0 {
		return s, true
	}
	// Quick scan: verify s is pure printable ASCII + SGR and compute its
	// exact visible width. If it fits within width, return s unchanged.
	vis := 0
	for i := 0; i < len(s); {
		b := s[i]
		if b >= 0x20 && b <= 0x7E {
			vis++
			i++
			continue
		}
		if b == '\x1b' && i+2 < len(s) && s[i+1] == '[' {
			j := i + 2
			for j < len(s) && ((s[j] >= '0' && s[j] <= '9') || s[j] == ';' || s[j] == ':') {
				j++
			}
			if j < len(s) && s[j] == 'm' {
				i = j + 1
				continue
			}
		}
		return "", false
	}
	if vis <= width {
		return s, true
	}

	prefix := leadingAnsiCodes(s)
	var sb strings.Builder
	sb.Grow(len(s) + (vis/width+1)*(len(prefix)+5))

	first := true
	pos := 0
	remVis := vis
	hasPrefix := false // true on continuation segments where prefix is prepended

	for remVis > width {
		// Find break point in s[pos:] at visual column width.
		// On continuation segments, prefix is prepended before s[pos:], which
		// shifts byte indices by len(prefix) for the lastSpace > 0 check:
		// if prefix != "", any space at index 0 of s[pos:] would have index
		// len(prefix) > 0, but TrimLeft already stripped leading spaces from
		// s[pos:], so s[pos] != ' ' whenever hasPrefix is true.
		segVis := 0
		lastSpace := -1
		cut := len(s)
		cutVis := remVis
		spaceVis := 0

		for i := pos; i < len(s); {
			b := s[i]
			if b == '\x1b' {
				// Validated SGR sequence: skip to 'm'.
				j := i + 2
				for s[j] != 'm' {
					j++
				}
				i = j + 1
				continue
			}
			if b == ' ' {
				lastSpace = i
				spaceVis = segVis + 1
			}
			segVis++
			if segVis >= width {
				if lastSpace > pos || (hasPrefix && lastSpace >= pos) {
					cut = lastSpace + 1
					cutVis = spaceVis
				} else {
					cut = i + 1
					cutVis = segVis
				}
				break
			}
			i++
		}

		if !first {
			sb.WriteByte('\n')
		}
		first = false
		if hasPrefix {
			sb.WriteString(prefix)
		}
		sb.WriteString(s[pos:cut])
		if prefix != "" {
			sb.WriteString("\x1b[0m")
		}

		remVis -= cutVis
		pos = cut
		for pos < len(s) && s[pos] == ' ' {
			pos++
			remVis--
		}
		hasPrefix = prefix != "" && pos < len(s)
	}

	if pos < len(s) {
		if !first {
			sb.WriteByte('\n')
		}
		if hasPrefix {
			sb.WriteString(prefix)
		}
		sb.WriteString(s[pos:])
	}
	return sb.String(), true
}

// leadingAnsiCodes returns the leading ANSI SGR escape sequences of s (e.g.
// "\x1b[2m" for dim). A reset sequence (\x1b[0m) terminates the prefix with
// no codes to carry. Returns "" if s starts with non-ANSI text.
func leadingAnsiCodes(s string) string {
	i := 0
	for i+2 < len(s) {
		if s[i] != '\x1b' || s[i+1] != '[' {
			break
		}
		j := strings.IndexByte(s[i+2:], 'm')
		if j < 0 {
			break
		}
		code := s[i+2 : i+2+j]
		i += 3 + j
		if code == "0" || code == "" {
			return "" // reset: nothing to propagate
		}
	}
	return s[:i]
}

// wrapPoint returns the byte index at which to break s at visual column width,
// preferring a space boundary. Skips ANSI escape sequences when counting.
// Uses an ASCII fast path and slices s directly for non-ASCII runes to avoid
// per-rune heap allocations while preserving lipgloss.Width display semantics.
func wrapPoint(s string, width int) int {
	visual := 0
	inEsc := false
	lastSpace := -1
	for i := 0; i < len(s); {
		b := s[i]
		if b < 0x80 {
			if b == '\x1b' {
				inEsc = true
				i++
				continue
			}
			if inEsc {
				if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') {
					inEsc = false
				}
				i++
				continue
			}
			if b == ' ' {
				lastSpace = i
			}
			if b >= 0x20 && b <= 0x7E {
				visual++
			} else {
				visual += lipgloss.Width(s[i : i+1])
			}
			if visual >= width {
				if lastSpace > 0 {
					return lastSpace + 1
				}
				return i + 1
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if inEsc {
			i += size
			continue
		}
		if r == utf8.RuneError && size == 1 {
			visual += lipgloss.Width("\uFFFD")
		} else {
			visual += lipgloss.Width(s[i : i+size])
		}
		if visual >= width {
			if lastSpace > 0 {
				return lastSpace + 1
			}
			return i + size
		}
		i += size
	}
	return len(s)
}
