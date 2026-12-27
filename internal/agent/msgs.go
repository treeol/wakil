package agent

import (
	"time"

	"github.com/treeol/wakil/internal/proxy"
)

// StreamChunkMsg is an SSE content delta posted to the TUI event loop.
type StreamChunkMsg struct{ Text string }

// StreamResetMsg signals that a partial uncommitted stream buffer should be
// cleared (M1) before starting an automatic retry attempt.
type StreamResetMsg struct{}

// ReasoningChunkMsg is an SSE reasoning_content delta.
type ReasoningChunkMsg struct{ Text string }

// ConfirmReqMsg pauses the agent goroutine and asks the user to approve/decline.
type ConfirmReqMsg struct {
	ToolName   string
	Headline   string
	Detail     string
	ReadAction bool
	RespCh     chan ConfirmChoice
}

// ToolStartMsg is emitted before a tool executes (after dedup, before dispatch).
// The TUI renders "tool: name cmd" in the status line so the user can see what
// the agent is doing — a prerequisite for asking about it without aborting.
type ToolStartMsg struct {
	ToolCallID string // matches the proxy.ToolCall.ID for result matching
	Name       string // tool name: "run_shell", "read_file", etc.
	Command    string // primary arg (command, path, query) — truncated for display
}

// ToolResultMsg clears the TUI's running-tool indicator (matched by ToolCallID)
// and carries the user-facing per-call summary. ToolLine is the prebuilt plain
// text digest (path/command + result digest, no ANSI — consumers apply their
// own styling); Status is ok|error|declined. The Result field is truncated at
// emission for event-loop efficiency.
type ToolResultMsg struct {
	ToolCallID   string // matches the ToolStartMsg for clearing the running indicator
	Name         string
	Result       string // truncated to 2 KiB at emission; full result goes to the transcript
	ToolLine     string // plain-text one-line summary; "" when unavailable (older callers)
	Status       string // "ok" | "error" | "declined"; "" treated as "ok" by consumers
	DurationMs   int64  // execution duration in ms
	Target       string // primary target path or command
	AddedLines   int    // added lines for edit tools
	RemovedLines int    // removed lines for edit tools
	ErrorSnippet string // bounded failure snippet (<= 6 lines) for error/declined calls
}

// AgentDoneMsg signals that the current turn finished.
type AgentDoneMsg struct {
	Err                  error
	LearnNudge           string
	Warn                 string
	WorkflowWillContinue bool // true if a WFStartTurnMsg will follow (queue flush should hold)
}

// LearnTurnMsg tells the Update loop to start a /learn turn.
type LearnTurnMsg struct{}

// RememberTurnMsg tells the Update loop to start a /remember turn: fold the
// recalled session-history envelope (UserText) into the model conversation and
// trigger a conversational response. Query is the user's original search term
// (shown as the visible user item); RecalledNote is a short, trusted, locally
// generated summary of which sessions matched (rendered dim, never the raw
// envelope). OriginChatID/OriginWorkspace are captured at search time so a
// delayed result arriving after /new, /resume, or /handoff can be rejected
// rather than folded into a switched session.
type RememberTurnMsg struct {
	Query           string
	RecalledNote    string
	UserText        string
	OriginChatID    string
	OriginWorkspace string
}

// RecallTurnMsg tells the Update loop to fold a /recall turn into the
// conversation: specific verbatim indexed turns from a user-named prior session,
// framed as an untrusted envelope (UserText). The user invoked it by session ID,
// so unlike /remember it is NOT display-only. OriginChatID/OriginWorkspace are
// captured at invocation time so a delayed result arriving after /new, /resume,
// or /handoff is rejected rather than folded into a switched session.
type RecallTurnMsg struct {
	ChatID          string // the full resolved chat_id of the recalled session
	RecalledNote    string // short, trusted local note (rendered dim)
	UserText        string // the folded untrusted envelope + query
	OriginChatID    string
	OriginWorkspace string
}

// TokRateMsg carries the live token/sec decode estimate.
type TokRateMsg struct{ Tps float64 }

// CompactedMsg tells the TUI that the transcript was compacted.
type CompactedMsg struct{}

// RewoundMsg tells the TUI that the conversation was rewound by /rewind.
// The TUI rebuilds the conversation viewport from the (truncated) Conv,
// clearing stale assistant output and tool results that were undone.
type RewoundMsg struct{}

// SubagentStartMsg opens a new subagent tab in the main pane.
type SubagentStartMsg struct {
	Task       string
	ChatID     string
	Backend    string   // resolved backend for this dispatch (empty = proxy default)
	Capability string   // "discovery" (default), "edit", or "tools" — drives the sidebar tool list
	Model      string   // child's resolved model (view.model), shown in the sidebar
	ToolNames  []string // tool names for the sidebar; nil for discovery/edit (hardcoded in TUI), populated for "tools"
}

// SubagentActiveMsg marks the moment a dispatched subagent actually starts
// running (its worker acquired a slot under max_parallel_subagents). Between
// SubagentStartMsg and this event the subagent is queued, not running — the
// TUI renders queued tabs with a dimmed dot and active ones with a pulsing dot.
type SubagentActiveMsg struct{ ChatID string }

// SubagentChunkMsg delivers a line of subagent output. ChatID identifies which
// subagent produced it, so the TUI can route concurrent streams to their tabs.
type SubagentChunkMsg struct {
	ChatID string
	Text   string
}

// SubagentFinishedMsg is the display-only early completion event. It is emitted
// from the worker goroutine the moment a child returns — before the result
// enters the results slice and before Phase C's cost fold — so the TUI can
// surface per-child completion at actual completion time rather than waiting
// for the slowest sibling to finish (the SubagentDoneMsg barrier).
//
// Display data only: CostUSD is the child's own total (known worker-side from
// the child's fresh CostTracker snapshot), FilesChanged is the mechanical
// record, SummaryPreview is a short rendering for the sidebar. No parent-state
// mutation happens on this event — the cost fold, grounding, ctx size, and all
// authoritative finalization stay in SubagentDoneMsg (Phase C). The TUI treats
// SubagentDoneMsg as idempotent finalization of a tab that may already be
// visually done via this earlier event.
//
// Delivery is goroutine-safe (Program.Send, same as SubagentChunkMsg and
// SubagentActiveMsg — see cmd/wakil/main.go's EventSink wiring).
type SubagentFinishedMsg struct {
	ChatID         string
	Status         string  // "ok" | "failed" | "incomplete" | "declined"
	CostUSD        float64 // child's own priced total; display-only — the authoritative fold is in SubagentDoneMsg
	FilesChanged   []string
	SummaryPreview string    // first line / short rendering of the summary
	FinishedAt     time.Time // when the child returned (for timestamped display)
}

// SubagentDoneMsg marks the subagent identified by ChatID as finished.
type SubagentDoneMsg struct {
	ChatID       string
	Grounding    []proxy.GroundingEntry
	CtxSize      int
	HardMaxBytes int
	UsedBackend  string // X-Ilm-Backend-Used from the subagent's last Stream call

	// CostUSD is the child's total priced cost (sum of its own CostTracker's
	// priced rows, at the child's own model/backend rate), already folded into
	// the parent's CostTracker by the time this message is sent — see
	// foldSubagentCost at the dispatch_subagent join point (app.go, and Phase C
	// of runParallelSubagentBlock for the parallel path). 0 when nothing was
	// priced or no usage was recorded.
	CostUSD float64

	// FilesChanged is the mechanically-recorded list of canonical workspace
	// paths touched by edit-category tool calls that succeeded. Populated only
	// for edit-tier children; nil for discovery-tier. move_file records both
	// src and dst. Failed tool calls are not recorded. This is ground truth —
	// the model's self-reported files_changed in SubagentSummary is a claim.
	FilesChanged []string

	// Err is non-empty when the subagent failed (timeout, panic, transport
	// error, registry refusal). The TUI renders a red ✗ instead of green ✓
	// so the user can distinguish failure from success. Empty on normal
	// completion.
	Err string
}

// AsyncJobStartMsg opens a generic async-job tab in the TUI for a non-subagent
// async operation. Currently: Mashūra counsel panels (OpID = async-registry
// identity "op-N") and detached shells (OpID = "job-<bgID>", ). OpID is
// an opaque display identity — the TUI routes purely on this string and never
// dereferences the async registry. OriginChatID mirrors the issuing session for
// post-rotation provenance; the TUI uses it to reject starts/completions from a
// prior session.
type AsyncJobStartMsg struct {
	OpID         string
	Label        string // human label (panel name / shell command or label)
	ToolName     string // originating tool (mashura__review, run_shell, run_background, ...)
	OriginChatID string
	JobID        string
	Command      string
	PID          int
	LogPath      string
	StartedAt    time.Time
}

// AsyncJobDoneMsg terminalizes an async-job tab. Result is a bounded, marker-
// neutralized preview (≤ asyncJobTabPreviewMaxBytes); it is shown whether or not
// Err is set — on failure providers/parents may return useful diagnostics in
// Result alongside the error. Display-only: the authoritative delivery to the
// model happens via drainAsyncInbox/check_pending (exactly-once, unchanged).
// OriginChatID mirrors AsyncJobStartMsg so the TUI can reject a completion from
// a prior session after rotation (post-rotation resurrection guard).
type AsyncJobDoneMsg struct {
	OpID         string
	Label        string
	ToolName     string
	Result       string
	Err          string
	OriginChatID string
	ExitCode     int
	ExitKnown    bool
}

// AsyncJobChunkMsg delivers a live progress/status line for an async-job tab
// (Mashūra panel member status: member started/completed/failed). OpID routes
// to the tab; OriginChatID matches Start/Done for the post-rotation guard.
// Display-only, single-line, control-sanitized, marker-neutralized, bounded
// (≤ asyncJobChunkMaxBytes). It is never written to the registry or delivered
// to the model — the authoritative result remains the AsyncJobDoneMsg + drain
// inbox. Ordering among parallel members is unspecified; each member's own
// start→terminal order is preserved, and every Chunk precedes the Done message.
type AsyncJobChunkMsg struct {
	OpID           string
	OriginChatID   string
	Text           string
	Revision       uint64
	TailText       string
	Truncated      bool
	IsTailSnapshot bool
}

// SysNoteMsg delivers a status line into the viewport. Notice marks the few
// status lines that also belong in a headless run's output (the collapse and
// async notices, set only by App.emitNotice); every other note (the auto and
// grant lines, workflow and handoff progress) stays display-only.
type SysNoteMsg struct {
	Text   string
	Notice bool
}

// NewConvMsg signals that the conversation was reset.
// RebuildConv=true tells the TUI to repopulate the viewport from app.Conv
// (used by /resume, which loads a saved transcript rather than starting fresh).
type NewConvMsg struct {
	Note        string
	RebuildConv bool
}

// OpenResumePickerMsg tells the TUI to open the interactive session picker.
// The TUI reads the list itself through the facade (resume index), so the
// message carries no sessions; Hidden is how many sessions the scope filtered
// out, for the picker's "N hidden — press a" hint.
type OpenResumePickerMsg struct {
	Sessions []Session // unused since the resume index; kept for message compatibility
	Scope    SessionScope
	Hidden   int
}

// SideQuestionChunkMsg delivers a chunk of the side-question stream to the TUI.
// ID identifies which side question produced it (for routing and cancellation).
type SideQuestionChunkMsg struct {
	ID   SideQuestionID
	Text string
}

// SideQuestionDoneMsg signals that the side-question stream completed (or erred).
// ID matches the SideQuestionChunkMsg that preceded it.
type SideQuestionDoneMsg struct {
	ID  SideQuestionID
	Err error
}

// MCPReconnectedMsg is sent after /mcp reconnect completes.
type MCPReconnectedMsg struct {
	Name  string
	Tools []proxy.Tool
}

// HandoffMsg signals that a session handoff summary was generated and stored.
// The TUI handler rotates the conversation to NewChatID, clears the viewport,
// and either starts a continuation turn (Proceed=true) or displays the summary
// and waits for input (Proceed=false, the default).
//
// If Err is non-nil, the handoff failed — the TUI shows the error and does
// NOT rotate the conversation. Note: the old session may still have been
// saved to disk before the failure, depending on which step failed.
type HandoffMsg struct {
	ContinuationPrompt string         // the prompt to seed the new session's first turn (proceed mode)
	Summary            string         // coarse handoff summary (displayed in stop mode)
	Payload            HandoffPayload // full recency-split payload (coarse + tail) for stop-mode context
	Proceed            bool           // true = auto-start continuation turn; false = stop and wait
	Note               string         // short human-readable status (old ID, warnings)
	OldChatID          string         // the previous session's chat_id (for /resume)
	NewChatID          string         // the new session's chat_id (preallocated)
	Err                error          // non-nil = handoff failed, do not rotate
}

// WFFinalReviewMsg triggers the closing oracle check.
type WFFinalReviewMsg struct{}

// WFStartTurnMsg tells the Update loop to begin a workflow-driven agent turn.
type WFStartTurnMsg struct {
	Note     string
	UserText string
}

// BackendCtxLimitMsg delivers a newly-resolved context limit to the TUI event
// loop after a /backend switch. The TUI applies it to app.CtxLimit from within
// Update() — not from the probe goroutine — so there is no race with a
// concurrently running agent turn.
type BackendCtxLimitMsg struct {
	Limit ContextLimit
	Note  string // formatted limits line for the viewport; empty on probe failure
}

// ModelListUpdatedMsg carries a freshly-fetched model list for the current
// endpoint. Delivered asynchronously from fetchModelListCmd so the HTTP call
// doesn't block the TUI event loop. Applied to app.ModelList in Update().
type ModelListUpdatedMsg struct {
	Models []string
}

// TurnSuspendedSignal is emitted when the turn suspends on pending async work
// (the model produced final text while a Mashūra panel, detached shell, or
// discovery subagent is still running). Projected to KindTurnSuspended
// (ephemeral) by the wiring EventSink so the TUI can show "waiting" instead
// of "streaming" and enable input-while-waiting.
type TurnSuspendedSignal struct{}

// TurnResumedSignal is emitted when a suspended turn resumes after an async
// completion arrived. Projected to KindTurnResumed (ephemeral) by the wiring
// EventSink so the TUI transitions back from "waiting" to "streaming".
type TurnResumedSignal struct{}

// AsyncProgressMsg carries a live snapshot of pending async ops while the turn
// is suspended. Emitted by the async heartbeat goroutine (started on
// TurnSuspended, stopped on TurnResumed). The TUI consumes it to render a
// dynamic "waiting" status line showing what each pending op is doing, how
// long it's been running, and whether it shows signs of life (log growth for
// shells, checkpoint progress for subagents, panel chunks for Mashūra).
type AsyncProgressMsg struct {
	Ops []AsyncProgressOp
}

// AsyncProgressOp is the per-op progress snapshot.
type AsyncProgressOp struct {
	OpID     string // "op-1", "bg1", etc.
	Kind     string // "run_shell", "run_background", "dispatch_subagent", "mashura"
	Label    string // truncated command or task description
	Elapsed  string // human-readable elapsed time ("2m30s")
	Activity string // "log growing", "last chunk 30s ago", "3/5 children done", etc.
	Stalled  bool   // no activity beyond the stall threshold for this op kind
}

// ProgWriter is an io.Writer that sends StreamChunkMsgs into the event sink.
type ProgWriter struct{ send func(StreamChunkMsg) }

func (w *ProgWriter) Write(p []byte) (int, error) {
	if len(p) > 0 {
		w.send(StreamChunkMsg{Text: string(p)})
	}
	return len(p), nil
}

// NewProgWriter creates a ProgWriter whose chunks are dispatched via send.
func NewProgWriter(send func(StreamChunkMsg)) *ProgWriter {
	return &ProgWriter{send: send}
}
