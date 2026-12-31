package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/treeol/wakil/internal/browser"
	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/core/format"
	"github.com/treeol/wakil/internal/counsel"
	"github.com/treeol/wakil/internal/exec"
	"github.com/treeol/wakil/internal/lsp"
	"github.com/treeol/wakil/internal/memory"
	"github.com/treeol/wakil/internal/orregistry"
	"github.com/treeol/wakil/internal/proxy"
	"github.com/treeol/wakil/internal/scrub"
	"github.com/treeol/wakil/internal/sessionhistory"
	"github.com/treeol/wakil/internal/staging"
	wtools "github.com/treeol/wakil/internal/tools"
	"github.com/treeol/wakil/internal/trace"
	"github.com/treeol/wakil/internal/workflow"
)

// Confirmer is the safety gate: it is shown the exact action and returns whether
// to proceed. readAction reports that the action is a read-only one, so the
// implementation may offer an "allow all reads" choice. The default returns no.
type Confirmer func(toolName, headline, detail string, readAction bool) bool

// ConfirmChoice is what the user picked at a confirm prompt.
type ConfirmChoice int

const (
	ChoiceDecline    ConfirmChoice = iota // do not run
	ChoiceApprove                         // run this one
	ChoiceAllowReads                      // run this one and auto-approve future reads
	ChoiceGrantTool                       // run this one and auto-approve future [tool] calls this session
)

// App owns the single continuous conversation, the executor, and the agent loop.
type App struct {
	Cfg    config.Config
	Client *proxy.Client
	Exec   exec.Executor
	MCP    *MCPManager // nil if no MCP servers configured
	Tools  []proxy.Tool
	// Modules is the module registry when context_modules is "on". Nil when
	// the switch is off (BuildTools is byte-identical to today). Set at
	// BuildTools time via BuildToolsWithModules. Not immutable: MCP modules
	// are added and removed as servers connect and disconnect
	// (RegisterMCPModules / refreshMCPModules); the tool array is what
	// stays frozen.
	Modules *ModuleRegistry
	// mcpEventBuf queues MCP lifecycle events (connect/disconnect/reconnect)
	// recorded on background goroutines. flushPendingModuleEvents, run on
	// the agent goroutine at turn start, folds them into the registry and
	// queues announcements for new modules as appended tool-result parts.
	// Guarded by stateMu.
	mcpEventBuf []mcpLifecycleEvent
	// pendingModuleAnnouncements holds module announcements waiting to be
	// appended to the next tool result. Guarded by stateMu. Never delivered
	// as a user-role message.
	pendingModuleAnnouncements []string
	// resumedModules holds the loaded-module names restored from a saved
	// session at /resume time. mcpPreloadPair serves them on the first turn
	// exactly like a session-start pre-load; names that no longer exist or
	// are disconnected are named in one notice instead. Nil for fresh
	// sessions and for v0.8.10 sessions (no saved field). Guarded by
	// stateMu.
	resumedModules []string
	Conv           []proxy.Message
	// convMu guards Conv for concurrent reads from side-question goroutines.
	// The main goroutine writes Conv inside Send/streamTurn; side-question
	// goroutines take a read-lock snapshot. All Conv access must go through
	// ConvSnapshot (read) or the lock directly (write).
	convMu sync.RWMutex
	// callbackMu guards the callback fields EventSink and OnTokRate from
	// concurrent write/read. These are installed by the turn goroutine in
	// hostTurn.run and cleared by ResetSessionBinding (an RPC goroutine in
	// daemon mode). The turn goroutine reads them via sendEvent/streamSink;
	// the RPC goroutine writes nil on session transition. Without this
	// mutex, the nil-write races the read. Lock ordering: callbackMu is
	// always standalone — never held while acquiring stateMu or convMu.
	callbackMu sync.Mutex

	// stateMu protects RPC-driven session settings from concurrent access
	// by the turn goroutine (prepareTurn writes), RPC handlers (SetModel,
	// SetBackend, etc.), and GetSessionState reads. Lock ordering:
	// stateMu is acquired BEFORE convMu. Never hold stateMu across I/O,
	// network calls, or callbacks. Exported methods on App own this lock;
	// cross-package callers never lock App internals directly.
	stateMu sync.RWMutex

	// saveMu serializes SaveSession: acquired before stateMu/convMu so an
	// older snapshot can never overwrite a newer one. Lock ordering:
	// saveMu → stateMu → convMu. Only acquired in SaveSession (no deadlock).
	saveMu  sync.Mutex
	Confirm Confirmer
	// ConfirmBackgroundWriter is a noninteractive decision function supplied
	// by the session adapter. It must not prompt or consult Confirm.
	ConfirmBackgroundWriter Confirmer
	Out                     io.Writer // assistant text + status sink

	// saveFailedWarned deduplicates SaveSession's failure warning: persistence
	// is best-effort (a write failure must never interrupt a turn), but a
	// permanently failing store (bad permissions, read-only mount) previously
	// failed in total silence — sessions appeared to save while nothing was
	// ever written. Warn once per App, then stay quiet. Atomic because
	// SaveSession runs both from Send's defer and from RPC handlers.
	saveFailedWarned atomic.Bool

	// CtxLimit is the authoritative per-slot context window, resolved from the
	// backend at startup (see resolveContextLimit). The zero value means "not yet
	// resolved" — contextLimit() then synthesizes a fallback from Cfg so the
	// sidebar and pressure checks always have a positive ceiling (tests, subagents).
	CtxLimit ContextLimit

	// endpointGen increments on every endpoint/model switch (handleEndpointSwitch,
	// /model, repo-state restore that changes the endpoint). The deferred startup
	// probes capture it before probing and only publish their results if it is
	// unchanged — a probe in flight when the user switches endpoints must not
	// overwrite the newer endpoint's resolved context/model info with stale data.
	// Atomic: bumped by the TUI/RPC goroutine, read by the probe goroutine.
	endpointGen atomic.Uint64

	// Consent state (AutoApprove, AllowDestructive, AllowReads) is stored
	// atomically as a single ConsentSnapshot via a.consent (see consent.go).
	// Read with Consent(); mutate with SetAutoApprove/SetAllowDestructive/
	// SetAllowReads/SetConsent. One atomic load yields a consistent view of
	// all three — no tearing and no data race across goroutines (the TUI
	// goroutine toggles /auto while the agent goroutine reads them at each
	// approval gate; AllowReads is written by tuiConfirmer from the agent
	// goroutine). Formerly three independent plain bools — replaced for the
	// mid-turn /auto feature (Phase B).
	consent atomic.Value // stores ConsentSnapshot

	// policy stores an optional *policy.Policy for declarative consent
	// profiles (--policy/--profile flags, /profile TUI command). Same
	// atomic.Value pattern as consent: /profile writes on the TUI goroutine
	// while the agent goroutine reads it at every confirmation gate.
	// nil (zero value) means no policy is active — the confirmer falls
	// through to the legacy AutoApprove/SuspendAuto path.
	policy atomic.Value // stores *policy.Policy

	// grants stores session-scoped tool approval grants (read-only tools only).
	// See grants.go. Atomic for concurrent access from TUI and agent goroutines.
	grants atomic.Value // stores grantsSnapshot

	// InfoPanelOpen mirrors the TUI info panel's visibility (WP-9.1). The TUI is
	// the source of truth during a session; it is restored from and persisted to
	// repo-state so the open/closed state is remembered per session, like
	// AutoApprove (also a TUI-only repo-state field).
	InfoPanelOpen bool

	// PendingImages holds images that will be attached to the next user
	// message sent via Send. Populated by --attach-image at startup or by
	// the /image TUI command. Consumed (cleared) by Send when it appends the
	// user message to Conv. Each ImagePart carries a data URI ready for the
	// wire; the TUI displays a placeholder instead of dumping base64.
	PendingImages []proxy.ImagePart

	// detachedNowFn / detachedSleepFn are injectable for the Block 4
	// gate tests (nil in production: time.Now / context-aware sleep).
	detachedNowFn   func() time.Time
	detachedSleepFn func(context.Context, time.Duration) error

	// IsHeadless marks wakil-run sessions where no human is present to re-send a
	// failed turn. Backend stream errors are retried automatically regardless of
	// workflow phase. Set by RunHeadless before the first Send call.
	IsHeadless bool

	// noMemory strips memory_* tools from the tool list (set via
	// WithNoMemory for --no-memory runs). ReconcileToolsAndModules honors
	// it so a tool rebuild never resurrects memory tools.
	noMemory bool

	// IsSubagent marks dispatch_subagent child Apps. Distinct from ToolCache,
	// which exists for deduplication and is not a reliable presence signal.
	IsSubagent bool

	// toolIterations counts completed tool-loop iterations in the current
	// streamTurn run (writer steps used). Set at each loop top as iter+1.
	toolIterations int

	// AgentPrefix is the staging key prefix for this agent ("main" or "sub-<id>").
	// The staging tool layer unconditionally prepends this to the agent-supplied
	// key on staging_put and staging_delete. Set by the main agent ("main") and
	// by dispatchSubagent ("sub-" + first 8 chars of the child's ChatID).
	AgentPrefix string

	// StagingClient is the kvr wire protocol client, or nil if kvr is
	// unavailable (disabled, direct mode, or failed readiness). When nil,
	// all staging_* tools return "staging unavailable". Set by the host
	// startup code after the executor is ready.
	StagingClient *staging.Client

	// MemoryStore is the durable host-side memory store, or nil if
	// unavailable (init failed, no workspace). When nil, all memory_*
	// tools return "memory unavailable". Shared between parent and
	// subagents (thread-safe via internal mutex). Set by the host startup
	// code after the workspace is resolved.
	MemoryStore *memory.Store
	// LegacyMemory is the read-only pre-0.5.0 shared store (0.5.0, C2), or nil.
	// memory_get/memory_search fall through to it after the project store.
	LegacyMemory *memory.Store

	// SkillStore is the durable host-side skills profile, or nil if
	// unavailable (init failed). When nil, all *_skill(s) tools return
	// "skills unavailable". Unlike MemoryStore it is GLOBAL (not
	// workspace-keyed): the same skills.db is shared across every session
	// and every project. Shared between parent and subagents (thread-safe
	// via internal mutex). Set by the host startup code.
	//
	// It is a *skillsProfile — NOT a raw *memory.Store — so the skills
	// policy (durable-only, no anchors, 256 KiB cap) is enforced by the
	// type, not by caller convention. The underlying store is opened with
	// workspaceRoot="" (no stable workspace root to anchor against).
	SkillStore *skillsProfile

	// SessionHistory is the workspace-scoped index of prior session
	// transcripts, or nil if unavailable (init failed, no workspace). It is
	// a DERIVED, disposable index over the on-disk session JSON files — not
	// a journal of record. Set by the host startup code after the workspace
	// is resolved. Thread-safe via its internal mutex.
	SessionHistory *sessionhistory.Store

	// touchedExternal is a sticky per-App flag set when the agent's
	// grounding records web/oracle content. Used for the session-cumulative
	// taint signal (A1): once the agent touches untrusted external content,
	// all subsequent memory writes are tainted=true. Never reset.
	// Atomic: parallel subagent workers latch it from their goroutines.
	touchedExternal atomic.Bool

	// taintReasons records the distinct external-content exposures that
	// latched touchedExternal, for the /taint command (A.6). Diagnostic
	// only — not used by computeTainted. Mutex-protected; the sticky bool
	// stays atomic. Dedup key is (Source, Label); bounded at
	// maxTaintReasons to prevent unbounded growth from many distinct URLs.
	taintMu      sync.Mutex
	taintReasons []taintReason

	// Hooks is the lifecycle hook engine. nil when no hooks are configured
	// (the hot path skips all hook checks). Set once at construction via
	// the wiring layer.
	Hooks *HookEngine

	// sessionStarted tracks whether session_start hooks have fired.
	// Hooks fire once per session (first Send), not per turn.
	sessionStarted bool

	// compactFailed is a sticky per-App flag for once-per-session warning
	// on compaction failure. Set when the first compaction error occurs;
	// prevents spamming the operator on every turn.
	compactFailed bool

	// planWriteFailed is a sticky per-App flag for once-per-session warning
	// on plan.md write failures. Prevents repeated warnings on every step.
	planWriteFailed bool

	// RetryDelay overrides the exponential backoff schedule for backend retries.
	// Nil uses the standard 1s/2s/4s schedule. Set in tests for speed.
	RetryDelay func(attempt int) time.Duration

	// RawTools disables the ToolResultCap for the rest of the session when true.
	// Toggled by the /rawtools command.
	RawTools bool

	// contextMode is the active context mode: "standard" (default) or
	// "long-session". In long-session mode, finished requests are collapsed to
	// question + answer + a note pointing to an archived working set, so context
	// grows only with the current request. Guarded by stateMu. Restored from
	// RepoState (guarded by Cfg.ContextModeExplicit) or set by /mode.
	contextMode string

	// promptMode is the active prompt mode: "full" (default) or "core". In core
	// mode, the preamble uses only AgentCorePrompt (safety + identity), and the
	// extension (AgentExtensionPrompt) is lazy-loaded as a second system message
	// when the classifier detects a task. Guarded by stateMu. Restored from
	// RepoState (guarded by Cfg.PromptModeExplicit) or set by /prompt.
	promptMode string

	// extensionActivated tracks whether the extension prompt has been appended
	// to a.Conv as a second system message this session. Once true, it stays
	// true for the session (sticky activation). Turn-goroutine only — set by
	// maybeActivateExtension in Send, read by contextProjection (under convMu
	// since it reads a.Conv).
	extensionActivated bool

	// Style-guide catalog is immutable. Mutable activation bookkeeping is
	// stateMu-protected; one atomic snapshot serves RPC readers and detached
	// child construction. Guides never enter Conv or Session.
	styleState   styleGuideState
	styleActive  atomic.Value // styleSnapshot
	styleOmitted map[string]bool

	// Turn tracking (long-session mode bookkeeping). Turn goroutine only —
	// no lock needed for writes; reads under convMu.RLock when from another
	// goroutine. turnSeq is the monotonic counter; curTurn is the current
	// request's number. lastOutcomeSuspended records whether the most recent
	// outcome was suspended (for collapse rule 6).
	turnSeq int
	curTurn int
	// declinedCalls counts tool calls whose result was declined by the user
	// or by policy (the "[declined by user]" marker). Incremented in
	// finalizeToolResult under stateMu. Read by DeclinedCallCount for the
	// --result-json summary.
	declinedCalls int
	// lastPanelVoid is set by a synchronous mashūra panel when any reply was
	// VOID (truncated / empty / wrong last-section citation). Turn goroutine
	// only. Auto-counsel reads it to refund the round counter.
	lastPanelVoid bool
	// lastCompactNote describes what the last Compact pass folded into its
	// summary (message count, bytes/tokens, request range, tool-result ids and
	// the archive path); compactSeq numbers the archives. Turn goroutine only.
	lastCompactNote      string
	compactSeq           int
	lastOutcomeSuspended bool

	// Long-session collapse state. Turn goroutine writes; projection reads
	// under stateMu.RLock. collapsed maps turn numbers to their archive
	// records; keep is the set of turns exempted from collapse by /keep.
	// midTurnCollapses counts every mid-turn collapse event (automatic
	// maybeAutoMidTurnCollapse and model-called collapse_context) even if
	// the turn later upgrades to a full turn-end collapse.
	collapsed             map[int]CollapseRecord
	midTurnCollapses      int
	keep                  map[int]bool
	collapseArchiveFailed bool
	collapseMemoryFailed  bool
	// collapseSkipped: turn -> original byte size at which a collapse was
	// skipped because it would not have shrunk the turn (T5). stateMu.
	collapseSkipped map[int]int
	// indexReconciled: reconcileArchiveIndexes has run once this session
	// (bounded cleanup trigger — never repeated in-process).
	indexReconciled bool

	// Round-pruning state (prune.go). Turn goroutine writes; projection reads
	// under stateMu.RLock. pruneRounds maps round id r<N> → its record (rating,
	// stub text, archive path, write flag, byte count); prunedRounds is the set
	// of rounds projected with stubs. roundSeq is the per-chat id counter.
	// pruneOverride is the /prune per-chat override from SaveSession/load path.
	// consult pruneEnabled() (Cfg.ContextPrune == "on"): when off, nothing
	// populates these maps and the projection is byte-identical to master.
	// pruneOverride is the /prune runtime toggle for the current chat (no
	// config write, persisted with Session): "" = inherit Cfg.ContextPrune,
	// "on" = enabled, "off" = disabled for this chat only. Takes precedence
	// over Cfg when non-empty; takes effect from the next request after the
	// toggle command is issued. Stored as an atomic int32 (0=unset, 1=on, 2=off)
	// because it is read on the turn goroutine while /prune toggles it from the
	// command goroutine; under stateMu (save/load) it is accessed via pruneOverrideStr.
	pruneOverride atomic.Int32
	// tagBuf holds a rating tag split across SSE deltas; the stream sink
	// fills it and drainTagBuffer flushes its unclosed tail.
	tagBuf       tagBuffer
	pruneRounds  map[int]RoundRecord
	prunedRounds map[int]bool
	roundSeq     int
	// pruneBytesSaved accumulates original tool-result bytes removed by
	// pruning; pruneArchiveFailed makes the archive-failure warning once per
	// session.
	pruneBytesSaved    int
	pruneArchiveFailed bool
	// indexAppendWarned makes the archive-index append-failure warning
	// once per session (the tools package counts failures; the first
	// one surfaces here, at collapse-note build time).
	indexAppendWarned bool
	pruneAutoCount    int
	// pruneMissingPrev counts assistant replies with tool calls (round>1,
	// not only context_mark) that omitted the optional prev property.
	pruneMissingPrev int
	// pruneReread counts reads of a path already read in a pruned round.
	pruneReread int
	// pruneLocked maps a cleaned, cwd-resolved path to the {markedRound,
	// rereadRound} pair that locked it (see prune.go's lockRereadLocked).
	// Locked rounds carry a line on their last result and are refused by
	// later drop/stub marks through every channel.
	pruneLocked map[string]RereadLock
	// pruneMarkCount counts context_mark tool calls this chat.
	pruneMarkCount int
	// Rater-pass counters: pruneRaterPasses = number of successful passes;
	// pruneRaterFailures = number of failed passes (invalid JSON/timeout/
	// error); raterPassUsed gates at most one pass per model request.
	pruneRaterPasses   int
	pruneRaterFailures int
	raterPassUsed      bool
	raterPassDone      bool
	// pruneRaterNow is unused; elapsed uses time.Since directly (kept for
	// future test injection points but has no reader yet).

	// EffectiveCtxMaxCharsOverride is the /maxctx session override for
	// EffectiveCtxMaxChars. -1 = not set (use config value); 0 = explicitly
	// disabled (no cap); >0 = cap at this many chars. Applied live in
	// activeThresholds(), so it survives /backend and /model switches.
	EffectiveCtxMaxCharsOverride int

	// VerifyEnabled gates the workflow verification runner. When true, the
	// final review runs deterministic verification commands (from config.Verify
	// or auto-detected from project manifests) before the oracle review. Set
	// by the headless --verify flag; in TUI, /verify runs verification on
	// demand. When false AND config.Verify is empty, verification is skipped.
	VerifyEnabled bool

	// ToolCache, when non-nil, deduplicates calls to the explicit read-only
	// local-file allowlist in dedupReadTools. A repeated (name, args) pair
	// for one of those tools returns a short notice instead of re-executing.
	// Subagent Apps initialize a map; the parent does not, so dedup is off
	// globally there. Each entry stores the spill path (for content recovery
	// after compaction/eviction) and the normalized path arg (for edit invalidation
	// — when a file is edited, all cache entries for that path are invalidated so
	// the child re-reads the updated content). State-changing tools clear the
	// whole cache after execution.
	// Turn-goroutine only: all access (handleToolCall, finalizeToolResult,
	// recordFileChanged) runs on the turn goroutine. No lock needed — no
	// async/RPC path touches this map.
	ToolCache map[string]*toolDedupEntry

	// OnTokRate, when set, receives a live token/sec estimate of the assistant's
	// decode speed during streaming (output chars ÷ 4 ÷ elapsed). Set only for the
	// parent's TUI turn; nil for subagents, CLI, and tests.
	OnTokRate func(tps float64)

	// OnReasoning, when set, receives extended-thinking (reasoning_content) deltas
	// as they arrive. Reasoning is visual-only: it is never written to Conv history,
	// the session transcript, compaction input, or any tool payload.
	OnReasoning func(string)

	// AgentPrompt is the agent operating instructions loaded once at startup from
	// AgentPromptPath. It is prepended to every request as the first part of the
	// system message. Empty string = no agent system prompt (proxy-side injections
	// are unaffected).
	AgentPrompt string

	// AgentCorePrompt is the core-only system prompt (identity + safety gates +
	// basic protocol). Used as the preamble when /prompt core is active instead
	// of AgentPrompt. Empty when /prompt full is active or a custom prompt path
	// is configured (the full AgentPrompt is used instead).
	AgentCorePrompt string

	// AgentExtensionPrompt is the workflow extension (search, memory, subagents,
	// async, output formatting). Lazy-loaded as a second system message when
	// /prompt core is active and the classifier detects a task. Empty when
	// /prompt full is active or a custom prompt path is configured.
	AgentExtensionPrompt string

	// PromptOverrideVersion is the parsed version from the user's
	// agent_prompt_path file (0 when no version line or using the embedded
	// prompt). Compared against prompts.PromptVersion to warn the user when
	// their override is stale. Displayed in /prompt status.
	PromptOverrideVersion int

	// PromptUsingEmbedded is true when AgentPrompt came from the embedded
	// prompt (no path configured, or the file was missing/empty). Used by
	// AgentPromptNote to show "built-in" instead of the stale path.
	PromptUsingEmbedded bool

	// InjectDate keeps a day-stable system message (agent prompt + date + cwd
	// + tool inventory) as Conv[0], so the model doesn't fall back to its
	// training-era guess about "now". Enabled for the parent; off for
	// subagents and tests. See ensurePreamble.
	InjectDate bool

	// preambleDay is the calendar day (format "Monday, 2 January 2006") that
	// Conv[0]'s content currently reflects. Empty means "no preamble stored
	// yet" (fresh App, or Conv was just reset by NewConversation). Read/written
	// only by ensurePreamble, called once per turn at Send entry — never per
	// tool-loop iteration — so the request's leading bytes are byte-identical
	// across every Stream call within one calendar day, the single largest
	// lever on prompt-cache prefix stability (see internal/proxy/client.go
	// Stream: this is messages[0], the earliest possible byte position).
	preambleDay string
	preambleGen uint64 // incremented on explicit preamble invalidation; guarded by stateMu
	preambleNet string // live network mode baked into Conv[0]; guarded by stateMu

	// Session is the on-disk record persisted after each turn. nil disables
	// persistence (e.g. in tests).
	Session *Session

	// Summarize is injectable for tests; nil falls back to the proxy.
	Summarize summarizer

	// B3: background process registry. Extracted to bg_registry.go (WP-6.3);
	// embedded here so selector access (a.bgProcs, a.bgMu, ...) is unchanged.
	bgRegistry

	// async operation registry (non-blocking mashūra/shell).
	// Embedded like bgRegistry; see async_ops.go for the invariants.
	asyncRegistry

	// costState, turnState, and subagentState are extracted App state groups
	// (WP-6.3). Embedded so promoted-field access (a.Costs, a.WorkflowStepTrace,
	// a.exhausted, ...) is unchanged — see cost_state.go, turn_state.go,
	// subagent_state.go.
	costState
	turnState
	subagentState

	// FinalizeGoal is nil unless the experimental continuous headless
	// coordinator installs it. It captures structured finalization proposals
	// through the dispatch callback rather than transcript scraping.
	finalizeGoal FinalizeGoalCallback

	// Workflow is set while a /plan workflow is active. Nil when no workflow is
	// running. Cleared when the workflow reaches WFDone or the user aborts it.
	Workflow *workflow.WorkflowState

	// checkpointState holds the in-memory checkpoint stack for /rewind.
	// Checkpoints are created at the start of each turn and capture pre-mutation
	// file state. Not persisted — cleared on compaction, session rotation, and
	// resume. See checkpoint.go.
	checkpointState

	// parentCaptureCallback is set on subagent Apps to relay pre-mutation file
	// captures back to the PARENT's active checkpoint. When nil (the parent
	// itself, or a discovery subagent with no file writes), captureForCheckpoint
	// uses the local checkpoint stack. When non-nil (edit-tier subagents),
	// the callback calls the parent's captureForCheckpoint so subagent file
	// mutations are captured in the parent's /rewind history.
	parentCaptureCallback func(ctx context.Context, canonical string)

	// (Correction capture was removed in 0.8.4.)

	// EventSink, when set, receives events the agent goroutine posts to the TUI
	// (stream chunks, done signals, confirm requests, etc.). Set by main to
	// the TUI program's Send; nil in tests that don't need TUI events.
	EventSink func(interface{})

	// OnAutoToggled, when set, is called by the /auto handler after the
	// toggle is applied. The wiring facade sets this to
	// ConversationManager.SetAutoUserOverridden so subsequent rotations
	// restore AutoApprove from RepoState instead of re-seeding from the
	// --auto CLI flag. nil in tests and the headless path (no rotation).
	OnAutoToggled func()

	// OnModelToggled, when set, is called by the /model and /backend
	// handlers after the override is applied. Same purpose as OnAutoToggled
	// but for ModelExplicit. nil in tests and the headless path.
	OnModelToggled func()

	// AutoCounsel, when true, fires mashura__debug automatically whenever the
	// struggle detector triggers, instead of just printing a hint the user would
	// need to act on. Designed for headless benchmark runs where no human is
	// present to read the hint. Gated by MaxCounsel.
	// Note: requires --auto (headless mashura approval) to actually run the call;
	// without it the call is declined and the slot is still consumed.
	AutoCounsel bool

	// MaxCounsel caps the total number of auto-counsel calls per turn.
	// Prevents a stuck task from generating unbounded paid consultations.
	// Zero with CounselMaxSet false means "no user-set cap" — the default
	// (DefaultMaxCounsel) applies when the resolved mode is auto. Zero with
	// CounselMaxSet true is a deliberate user-set 0.
	MaxCounsel int

	// CounselMaxSet is true when the user explicitly set the cap
	// (/counsel auto N, including 0, or a restored per-repo cap). It keeps a
	// deliberate 0 from being overridden by the default.
	CounselMaxSet bool

	// CounselMode is the TUI session counsel mode: "suggest" | "auto" | "off".
	// When empty, the effective mode is derived from AutoCounsel (headless path).
	// Set by /counsel command; initialized from cfg.AutoCounsel at startup.
	CounselMode string

	// ZDROverride / RegionOverride are the per-repo data-policy overrides
	// (/zdr, /region): "" = use the user config; otherwise the repo value
	// wins. They mirror RepoState.ZDR / RepoState.Region, which persist
	// them on the user's side (a cloned repo must never control them).
	ZDROverride    string
	RegionOverride string

	// MashuraLevelOverride is the per-repo Mashūra level override
	// (/mashura off|low|medium|high; "" = use the config level). Mirrors
	// RepoState.MashuraLevel, persisted on the user's side like ZDR, never
	// in the repository.
	MashuraLevelOverride string

	// NetworkOverride is the per-repo hisn network mode override
	// (/network open|host; "" = use the user config). Mirrors
	// RepoState.Network, persisted on the user's side like ZDR, never
	// in the repository.
	NetworkOverride string

	// Unexported auto-counsel bookkeeping (counselCalls, autoCounselSkipGate).
	// Extracted to counsel_state.go (WP-6.3); embedded here so selector access
	// is unchanged. The exported counsel fields above stay flat because they are
	// set by cross-package composite literals.
	counselState

	// StartupNote, when non-empty, is a message the TUI's Init() should emit
	// as a SysNoteMsg on the very first update — used by
	// RestoreRepoStateApply/RestoreRepoStateResumeApply (repostate.go, via
	// wiring's restoreRepoState) to surface "restored from last session in this folder"
	// through the normal message pipeline instead of stderr, which would be
	// invisible once the TUI's alt-screen engages. Consumed (cleared) by
	// tuiModel.Init() so it never re-fires. Unused headless.
	StartupNote string

	// SelectedBackend is the current session's requested backend name, sent as
	// X-Ilm-Backend on every chat request. Empty = use the proxy's default (no
	// header sent). Set by /backend; initialized from Cfg.Backend at startup.
	// Read at request build time — never snapshot into a closure.
	SelectedBackend string

	// SelectedModel overrides the model field sent in the request body.
	// When set, it is used instead of Client.Model; the original model is
	// preserved in defaultModel for restoration when cleared.
	// Format: "<backend>/<model-path>" e.g. "openrouter/anthropic/claude-opus-4-8".
	// Set by /backend <backend>/<model>; cleared by /backend <name> (no model).
	SelectedModel string

	// SubagentEndpointOverride is the session-scoped override for which
	// endpoint dispatch_subagent targets, set by /subagent <name> (cleared by
	// /subagent inherit). Takes precedence over Cfg.SubagentEndpoint when
	// non-empty. Empty (the default) falls through to the config value, then
	// to inheriting the parent's live endpoint — see resolveSubagentEndpoint.
	SubagentEndpointOverride string

	// SubagentModelOverride is the session-scoped model override for
	// dispatch_subagent, set by /submodel <name> (cleared by /submodel inherit).
	// Mirrors /model's semantics but scoped to subagents: overrides only the
	// model string the child sends, leaving kind/base_url/auth unchanged.
	// Applied AFTER endpoint resolution (inherit or named override), so it
	// composes with /subagent: /subagent picks the endpoint, /submodel picks
	// the model within it. Empty = use the resolved endpoint's model.
	SubagentModelOverride string

	// ReaderModelOverride is the session-scoped reader-model override, set
	// by /model reader <model> (cleared by /model reader inherit). When
	// non-empty it wins over Cfg.Roles.Reader.Model. Empty = config value.
	ReaderModelOverride string

	// ReaderEndpointOverride / ReaderBackendOverride are the session-scoped
	// reader endpoint/backend overrides (Block 2 wiring). When non-empty
	// each wins over the corresponding roles.reader config value.
	ReaderEndpointOverride string
	ReaderBackendOverride  string

	// WriterEndpointOverride / WriterBackendOverride mirror the reader
	// overrides for the writer role.
	WriterEndpointOverride string
	WriterBackendOverride  string

	// readerConsentDeclined latches a declined external-backend consent
	// prompt for the reader so it is not re-prompted every call. Guarded
	// by stateMu; cleared by SetReaderEndpointOverride.
	readerConsentDeclined bool

	// ReaderDisabled is the session-scoped reader kill switch set by
	// /model reader off. It wins over both the override and the config
	// until /model reader <model> re-enables. Persisted in RepoState.
	ReaderDisabled bool

	// WriterModelOverride is the session-scoped writer-role override set by
	// /model writer <model>. When non-empty it wins over Cfg.Roles.Writer.Model.
	WriterModelOverride string

	// WriterDisabled is the session-scoped writer kill switch set by
	// /model writer off. Wins over both override and config until re-enabled.
	WriterDisabled bool

	// CostCategory overrides the category recorded by recordUsage when non-empty
	// (e.g. proxy.CostCatWriter on writer child Apps). Empty preserves the
	// default main/subagent classification.
	CostCategory string

	// AllowedTools, when non-nil, enforces a hard dispatch-time allowlist
	// (used by the writer child so hallucinated calls to excluded tools like
	// write, revise, mashura__*, dispatch_subagent, memory_* are rejected).
	AllowedTools map[string]bool

	// Writer role counters (guarded by stateMu) and active write-run state.
	// writerMu serializes write/revise execution; writerStateMu guards the
	// activeWriter pointer + writerEpoch counter so UI commands (/model writer
	// off, /new, /resume) never block waiting for a long round and an in-flight
	// round cannot resurrect a cleared session.
	backgroundWriterJobs int
	writerCalls          int
	writerRevisions      int
	directEdits          int
	writerMu             sync.Mutex
	writerStateMu        sync.Mutex
	writerEpoch          uint64
	activeWriter         *writerRun
	writerTabSetter      func(string)
	parallelWriters      parallelWriterState

	// Reader role counters (Block 2 surfaces). All guarded by stateMu and
	// surfaced in headless ResultJSON. readerFallbackStreak drives the
	// circuit breaker (3 consecutive fallbacks latch the reader off for
	// the session); readerLatched is the breaker state, reset by
	// /model reader <model>.
	readerCalls          int
	readerFallbacks      int
	readerFallbackStreak int
	readerLatched        bool
	readerRawBytes       int64
	readerDigestBytes    int64
	readRawCalls         int
	readerCallsThisTurn  int
	// readerTurnRawTokens accumulates estimated tokens of eligible raw
	// tool results this turn (Block 5 turn threshold).
	readerTurnRawTokens int64
	// readerDecision records the gate outcome of the last eligibility
	// check ("fired" or the rejection reason: "subagent", "disabled",
	// "no_model", "per_turn_cap", "budget", "tool_not_enabled",
	// "not_ok", "failure_shape", "oversize", "under_threshold",
	// "args_empty", "args_scrubbed", "args_sensitive"). Empty = no check
	// ran this session. Observability only (0.8.24 continuation): the A/B
	// harness surfaces it so a silent reader_calls:0 names its gate.
	readerDecision string

	// ReasoningEffort is the session-scoped OpenRouter reasoning effort level,
	// set by /thinking <effort>. Empty = not set (the model's default behavior
	// applies). Valid values: "max", "xhigh", "high", "medium", "low",
	// "minimal", "none". Applied to Client.Reasoning at prepareTurn time.
	ReasoningEffort string

	// ReasoningMaxTokens is the session-scoped reasoning token budget, set by
	// /thinking <effort> <max_tokens> or /thinking <max_tokens>. Zero = not set.
	// Applied to Client.Reasoning at prepareTurn time alongside ReasoningEffort.
	ReasoningMaxTokens int

	// defaultModel is Client.Model at construction time, used to restore the
	// model when SelectedModel is cleared.
	defaultModel string

	// consentedBackends is the per-session set of external backends the user has
	// already consented to. nil until the first consented external request.
	// Guarded by consentMu: written on the turn goroutine, read by detached
	// async subagent workers that may outlive the turn that started them.
	// Access through hasBackendConsent / grantBackendConsent /
	// snapshotBackendConsent / resetBackendConsent.
	consentMu         sync.Mutex
	consentedBackends map[string]bool

	// BackendList is the list of available backends fetched from /v1/ilm/backends
	// at startup. nil if the endpoint is absent; callers fall back to
	// Cfg.ExternalBackends via IsExternalBackend.
	BackendList []BackendInfo

	// ModelList is the list of model names fetched from /v1/ilm/models at startup.
	// Used for /model <name> completion; empty when the endpoint is unavailable.
	ModelList []string

	// Catalog is the multi-endpoint model completion catalog.
	Catalog *ModelCatalog

	// Trace, when non-nil, receives a rich JSONL record for every turn.
	// Opened at startup when cfg.Trace is true; nil disables trace capture.
	Trace *trace.Store

	// LSP is the language server manager for code-intelligence tools.
	// nil when LSPEnabled is false.
	LSP *lsp.Manager

	// Browser is the headless browser manager for visual verification tools.
	// nil when BrowserEnabled is false.
	Browser *browser.Manager
}

// ToolTraceEntry is one tool call's compact evidence record for the step log.
type ToolTraceEntry struct {
	Abbrev   string // short name: "shell", "read", "write", "edit", etc.
	Command  string // run_shell command or key arg (path, pattern)
	ExitErr  bool   // true when the tool returned an error
	ReadOnly bool   // true for built-in read-only exploration tools (read_file, search_files, list_dir, git_*, lsp_*, ...)
	// DedupRefusal is true when the entry records a ToolCache repeat-read
	// refusal ("[already called ...]"), not a real execution.
	DedupRefusal bool
	OutputLen    int    // raw output length in bytes
	FirstLine    string // first non-empty output line, truncated to 80 chars
	LastLine     string // last non-empty output line if different, truncated
	// errorTail holds a generous tail (last ~15 non-empty lines) of the output,
	// populated only when exitErr is true. The step log ignores it; mashura__debug
	// uses it to give the diagnosis a fuller view of failing output than the normal
	// 4-line cap allows.
	ErrorTail string

	// Edit region metadata (populated for edit_file / write_file).
	StartLine   int  // 1-based start line of edit span
	EndLine     int  // 1-based end line of edit span
	IsFullWrite bool // true for full-file writes (write_file)
}

// bgEntry tracks a single background process started with run_background.
type bgEntry struct {
	id         string
	pid        int
	pgid       int
	label      string
	logPath    string
	exitNonce  string // per-call nonce for exit-marker spoof resistance
	startedAt  time.Time
	generation int // executor generation at time of creation

	// notifyOnExit is set ONLY when run_shell auto-backgrounds a command at its
	// deadline (the detached case) OR when run_background is called with
	// notify_on_exit=true (finite jobs that should wake the agent). In both cases
	// the reaper pushes a completion notice into the async inbox exactly once
	// (notifyOnExit && !notified, guarded by bgMu). kill_process and shutdown
	// clear notifyOnExit so intentional terminations stay silent.
	//
	// When notify_on_exit=true is set on a run_background job, OR when
	// run_shell auto-backgrounds a command at its deadline, asyncOp is
	// non-nil: the job was registered via registerAsyncOp, incrementing
	// asyncActive so isIdle returns true and the turn suspends until
	// completion. The reaper publishes through publishAsyncOp (proper slot
	// accounting) and the asyncInbox delivery wakes the suspended turn.
	// For default (false) run_background jobs, asyncOp is nil — the
	// notification path (notifyDetachedShellExit) manually appends to
	// asyncInbox without slot accounting, as before.
	notifyOnExit bool
	notified     bool
	asyncOp      *asyncOp // non-nil when notify_on_exit=true; published on completion
	cmdDigest    string   // short command label for the completion notice
	readOnly     bool     // whether the command was classified read-only

	// detached-shell TUI tabs. tabStarted/tabDoneSent are display
	// exactly-once guards (independent of the inbox-level `notified`), all under
	// bgMu. originChatID is captured ONCE at creation (the reaper/exit paths run
	// async, so they must never read the current ChatID) and carried in both the
	// Start and Done tab events for the post-rotation guard. toolName reflects
	// the originating tool (run_shell for auto-bg, run_background for explicit).
	tabStarted    bool
	tabDoneSent   bool
	liveTailReady bool
	originChatID  string
	toolName      string

	// done is closed by a reaper goroutine when the process exits. Used by
	// StopAllBackgroundProcs to wait for clean shutdown without a fixed sleep.
	// nil when the entry was constructed by test code (not via run_background).
	done chan struct{}

	// lastLogSize and lastLogGrowth track log file growth for the async
	// heartbeat's liveness check. Updated by checkBgShellLiveness on each
	// heartbeat tick. Per-entry (not a global map) to avoid cross-session
	// collisions and leaks.
	lastLogSize   int64
	lastLogGrowth time.Time

	// Retention (T2), all guarded by bgMu. retired: moved to bgFinished.
	// readers: in-flight read_process_log calls, which block eviction of the log.
	retired      bool
	detached     bool // run_shell auto-backgrounded at its deadline
	readers      int
	logSize      int64
	logSizeKnown bool

	// detachedExec is non-nil only when the executor offered
	// exec.DetachedExecer (hisn + flag on + capabilities). Detached
	// entries have no pid/pgid/logPath — every use site branches on
	// this. Guarded by bgMu for state transitions; the record pointer
	// is stable after creation.
	detachedExec *DetachedExecRecord
	// detachedState mirrors detachedExec.State under bgMu for the
	// live-count and liveness branches (which cannot touch hisn while
	// holding bgMu).
	detachedState string
	// detachedCursor / detachedReqID are the in-memory wait state; the
	// durable record carries the same fields.
	detachedCursor int64
	detachedReqID  string
	// detachedSignalled is set by kill_process so the reaper reports
	// `signalled`, never `finished`.
	detachedSignalled bool
	// detachedExitCode/detachedExitKnown/detachedErr capture the reaper's
	// outcome under bgMu, so readDetachedTail can trust the bound wait
	// instead of re-probing exec-status (which may then fail transiently).
	detachedExitCode  int
	detachedExitKnown bool
	detachedErr       error

	// sessionGen records the bgSessionGen at the time this entry was spawned
	// so reapers and callbacks can drop actions if the session was rotated (J8).
	sessionGen int

	// Live tailing state (T6).
	tailRevision  uint64
	lastTailText  string
	lastTailSize  int64
	lastTailMod   time.Time
	lastTailTrunc bool
}

// CounselCallsCount returns how many auto-counsel calls have fired this session.
// Exported so benchmark tests in cmd/wakil can assert the cap is enforced.
func (a *App) CounselCallsCount() int { return a.counselCalls }

// SetInfoPanelOpen sets InfoPanelOpen and persists it to repo-state. Called by
// the TUI when the user toggles the info panel. Now acquires stateMu for the
// field write so it is safe for cross-goroutine callers (the RPC handler and
// the TUI goroutine). The saveRepoState call is outside the lock.
func (a *App) SetInfoPanelOpen(open bool) {
	a.stateMu.Lock()
	a.InfoPanelOpen = open
	a.stateMu.Unlock()
	a.saveRepoState(func(s *RepoState) { s.InfoPanelOpen = open })
}

// EffectiveSubagentModel returns the model dispatch_subagent will use:
// SubagentModelOverride if set, otherwise the resolved endpoint's model.
// Exported for the TUI status line (WP-9.1). Reads SubagentEndpointOverride
// under stateMu.RLock to avoid racing with /subagent RPC writes. The
// resolveSubagentEndpointView chain still reads SubagentModelOverride
// directly — that race is fixed in Phase 3 (subagent dispatch locking).
func (a *App) EffectiveSubagentModel() string {
	// Snapshot the endpoint override under the lock so the epName
	// resolution doesn't race with a concurrent /subagent RPC write.
	// The model override read inside resolveSubagentEndpointView is a
	// pre-existing unsynchronized read addressed in Phase 3.
	a.stateMu.RLock()
	epName := a.SubagentEndpointOverride
	a.stateMu.RUnlock()
	if epName == "" {
		epName = a.Cfg.SubagentEndpoint
	}
	if epName == "inherit" {
		epName = ""
	}
	view, _ := a.resolveSubagentEndpointView(epName)
	return view.model
}

// EffectiveModel returns the model that will be sent in the next request.
// Delegates to EffectiveModelLocked so all callers share one canonical view.
func (a *App) EffectiveModel() string {
	return a.EffectiveModelLocked()
}

// SetEventSink installs the EventSink callback under callbackMu so a
// concurrent ResetSessionBinding nil-clear cannot race the write.
func (a *App) SetEventSink(fn func(interface{})) {
	a.callbackMu.Lock()
	a.EventSink = fn
	a.callbackMu.Unlock()
}

// SetOnTokRate installs the OnTokRate callback under callbackMu.
func (a *App) SetOnTokRate(fn func(float64)) {
	a.callbackMu.Lock()
	a.OnTokRate = fn
	a.callbackMu.Unlock()
}

// ClearCallbacks nils EventSink and OnTokRate under callbackMu. Used by
// ResetSessionBinding to detach callbacks atomically.
func (a *App) ClearCallbacks() {
	a.callbackMu.Lock()
	a.EventSink = nil
	a.OnTokRate = nil
	a.callbackMu.Unlock()
}

// SendEvent delivers msg to the EventSink if one is set (nil-safe).
// Thread-safe: acquires callbackMu so a concurrent ResetSessionBinding
// nil-clear cannot race the read. Exported so cross-package callers
// (wiring/hostturn) can dispatch events without directly accessing the
// EventSink field.
func (a *App) SendEvent(msg interface{}) {
	a.callbackMu.Lock()
	sink := a.EventSink
	a.callbackMu.Unlock()
	if sink != nil {
		sink(msg)
	}
}

// sendEvent is the unexported alias for in-package callers.
func (a *App) sendEvent(msg interface{}) {
	a.SendEvent(msg)
}

// ConvSnapshot returns a copy of the current Conv sanitized to the last complete
// protocol boundary. This is safe for concurrent access (holds convMu read lock).
// A "complete boundary" means the Conv does not end with an assistant message
// containing tool calls without matching tool results — the wire format requires
// tool_calls to be immediately followed by tool results.
func (a *App) ConvSnapshot() []proxy.Message {
	a.convMu.RLock()
	defer a.convMu.RUnlock()
	return sanitizeConvForSideQuestion(a.Conv)
}

// sessionHasSent reports whether the session has already sent a request
// (the conversation has a user message). Changing the tool list mid-session
// then resets the prompt cache.
func (a *App) sessionHasSent() bool {
	n, _ := a.ConvStats()
	return n > 0
}

// ConvStats returns the conversation length and transcript size of what is
// SENT to the model (the projection in long-session mode; a.Conv in standard).
// Uses convMu.RLock for the conv read. In long-session mode with collapse
// records, this reflects the projected (collapsed) size, not the full history.
func (a *App) ConvStats() (length int, transcriptSize int) {
	proj := a.contextProjection()
	return len(proj), format.TranscriptSize(proj) + a.styleSelection().Bytes()
}

// ConvStatsFull returns the conversation length and transcript size of the
// FULL conversation (a.Conv), regardless of mode. Used by /history and
// /mode status to show the full vs sent sizes.
func (a *App) ConvStatsFull() (length int, transcriptSize int) {
	a.convMu.RLock()
	defer a.convMu.RUnlock()
	return len(a.Conv), format.TranscriptSize(a.Conv)
}

// sanitizeConvForSideQuestion trims the conversation to the last complete
// protocol boundary. If the last message is an assistant message with tool calls
// (and not all tool results are present), the trailing tool-call block is
// removed. This ensures the side-question stream sends a valid message sequence.
func sanitizeConvForSideQuestion(conv []proxy.Message) []proxy.Message {
	if len(conv) == 0 {
		return nil
	}
	// Walk backwards: if the last message is an assistant message with tool
	// calls, or a tool result (partial — results not all present yet), trim
	// back to the last complete boundary.
	last := conv[len(conv)-1]
	if (last.Role == "assistant" && len(last.ToolCalls) > 0) || last.Role == "tool" {
		return findLastCompleteBoundary(conv)
	}
	// Shallow copy is safe for reading — proxy.Message fields are not mutated
	// after creation (except preamble, which is on the main goroutine only).
	result := make([]proxy.Message, len(conv))
	copy(result, conv)
	return result
}

// findLastCompleteBoundary walks backwards from the end of conv to find the
// last position where the message sequence is complete (no dangling tool calls).
// Returns a copy of conv up to (but not including) the incomplete block.
func findLastCompleteBoundary(conv []proxy.Message) []proxy.Message {
	// Walk backwards past any trailing tool results, then past the assistant
	// message that issued them, to the message before that assistant message.
	i := len(conv) - 1
	// Skip trailing tool results (they belong to the incomplete block).
	for i >= 0 && conv[i].Role == "tool" {
		i--
	}
	// Skip the assistant message that issued the tool calls.
	if i >= 0 && conv[i].Role == "assistant" && len(conv[i].ToolCalls) > 0 {
		i--
	}
	if i < 0 {
		return nil
	}
	result := make([]proxy.Message, i+1)
	copy(result, conv[:i+1])
	return result
}

// SessionWorkspace is the project directory this session belongs to: the
// symlink-resolved launch directory (ProjectDir, 0.5.0). Every per-project
// store (memory, session history, sessionhost, repo state, staging, hisn home)
// keys by it, so it does not depend on WAKIL_WORKSPACE_PATH or host_workdir.
func (a *App) SessionWorkspace() string {
	return ProjectDir(a.Cfg)
}

// chatID returns the current session's chat ID. When Session is nil (e.g.
// subagents, which have no on-disk persistence), it falls back to the Client's
// ChatID so that spill-to-disk (StubToolResult, CapToolResult, SpillFullResult)
// produces real recoverable paths inside a subagent instead of silently
// no-op'ing with an empty directory. The subagent's Client.ChatID is minted
// per-dispatch-unique (a fresh UUID v4 via NewChatID at the dispatch call site),
// so two concurrent subagents never collide in the toolcache directory.
func (a *App) chatID() string {
	if a.Session != nil && a.Session.ChatID != "" {
		return a.Session.ChatID
	}
	if a.Client != nil {
		return a.Client.ChatID
	}
	return ""
}

// saveSession persists the current transcript. Best-effort: persistence failures
// must never interrupt a turn, so the turn continues — but the first failure is
// surfaced on Out (once per App) so a permanently broken store (bad permissions,
// read-only mount) is not silently swallowed. Subsequent failures stay quiet.
//
// The save is fully serialized: saveMu is acquired BEFORE snapshotting so that
// an older snapshot can never overwrite a newer one (if two saves overlap, the
// second blocks on saveMu until the first completes, then snapshots the latest
// state). The snapshot uses nested locks (stateMu → convMu) to get a coherent
// view of Session + Conv. Lock ordering: saveMu → stateMu → convMu. saveMu is
// only ever acquired here, so no deadlock is possible. No caller of SaveSession
// holds stateMu or convMu.
//
// WriteSession marshals a detached snapshot (not the live Conv slice, which
// could be appended to mid-marshal). proxy.Message fields are immutable after
// creation (Content is a *string, ToolCalls are not mutated in place), so a
// shallow slice copy is safe.
func (a *App) SaveSession() {
	// Serialize the entire save: acquire saveMu before snapshotting.
	a.saveMu.Lock()
	defer a.saveMu.Unlock()

	// Nested snapshot: stateMu → convMu (consistent lock ordering).
	a.stateMu.RLock()
	a.convMu.RLock()

	if a.Session == nil {
		a.convMu.RUnlock()
		a.stateMu.RUnlock()
		return
	}

	// Copy the Session struct value (scalars + slice header are copied).
	snap := *a.Session
	// Deep-copy the Conv slice so the snapshot is detached from the live Conv
	// (which may be appended to after we release convMu).
	snap.Conv = append([]proxy.Message(nil), a.Conv...)
	// Value copy: the live workflow is mutated by the turn goroutine after
	// we release stateMu, and WriteSession marshals this snapshot unlocked.
	snap.SavedWorkflow = copyWorkflow(a.Workflow)
	snap.Updated = time.Now()
	if snap.Workspace == "" {
		snap.Workspace = a.SessionWorkspace()
	}
	// Derive the effective model from locked fields (NOT EffectiveModel,
	// which would re-acquire stateMu.RLock — Go's RWMutex is NOT reentrant,
	// so calling it here would deadlock). SelectedModel takes precedence
	// over Client.Model (same logic as EffectiveModel, just inlined).
	if a.SelectedModel != "" {
		snap.Model = a.SelectedModel
	} else if a.Client != nil {
		snap.Model = a.Client.Model
	}
	// Keep EndpointName current so resume can verify the saved model is
	// meaningful for the active endpoint.
	snap.EndpointName = a.Cfg.EndpointName

	// Persist long-session collapse state (under stateMu, same as the
	// fields it guards).
	if len(a.collapsed) > 0 {
		snap.Collapsed = make([]CollapseRecord, 0, len(a.collapsed))
		for _, rec := range a.collapsed {
			snap.Collapsed = append(snap.Collapsed, rec)
		}
	}
	if len(a.keep) > 0 {
		snap.Keep = make([]int, 0, len(a.keep))
		for t := range a.keep {
			snap.Keep = append(snap.Keep, t)
		}
	}
	// Persist round-pruning state (under stateMu, same lock as the fields
	// it guards). Empty when pruning was never enabled.
	if len(a.pruneRounds) > 0 {
		snap.PruneRecords = make([]RoundRecord, 0, len(a.pruneRounds))
		for _, rec := range a.pruneRounds {
			snap.PruneRecords = append(snap.PruneRecords, rec)
		}
		snap.PruneBytesSaved = a.pruneBytesSaved
		snap.PruneMissingPrev = a.pruneMissingPrev
		snap.PruneReread = a.pruneReread
		snap.PruneArchiveFailed = a.pruneArchiveFailed
	}
	snap.PruneMarkCount = a.pruneMarkCount
	if len(a.pruneLocked) > 0 {
		snap.PruneLocked = make([]RereadLock, 0, len(a.pruneLocked))
		for _, lock := range a.pruneLocked {
			snap.PruneLocked = append(snap.PruneLocked, lock)
		}
	}
	if s := a.pruneOverrideStr(); s != "" {
		snap.PruneOverride = s
	}
	// Persist cost rows (outside the locks — the tracker is independently
	// mutex-guarded and thread-safe; snapshot here so the row copy reflects
	// the session up to this save).
	if rows := a.Costs.ExportRows(); len(rows) > 0 {
		snap.CostRows = rows
	}
	// Persist the loaded context-module names (registry is mutex-guarded;
	// nil when the switch is off or no modules were loaded).
	if a.Modules != nil {
		if names := a.Modules.LoadedNames(); len(names) > 0 {
			snap.LoadedModules = names
		}
	}
	// Persist detached-exec records (guarded by bgMu; copied under the
	// same lock so a terminal transition can never be overwritten by a
	// stale snapshot — saveMu serializes the writes).
	if recs := a.detachedSnapshotLocked(); len(recs) > 0 {
		snap.DetachedExecs = recs
	}

	a.convMu.RUnlock()
	a.stateMu.RUnlock()

	if len(snap.Conv) == 0 {
		return
	}

	if err := WriteSession(&snap); err != nil {
		if !a.saveFailedWarned.Swap(true) && a.Out != nil {
			fmt.Fprintf(a.Out, "warning: failed to save session %s: %v (further save failures will be silent)\n",
				ShortID(snap.ChatID), err)
		}
	}
}

// SummarizeFn returns the active summarizer for the session: the injected
// Summarize if non-nil, otherwise the proxy summarizer. Exported so the
// daemon's SessionStateHandler can call Compact with the correct summarizer
// (P6a) without duplicating the fallback logic.
func (a *App) SummarizeFn() summarizer {
	if a.Summarize != nil {
		return a.Summarize
	}
	return a.proxySummarizer
}

func (a *App) summarizeFn() summarizer {
	return a.SummarizeFn()
}

// OnStop fires on_stop lifecycle hooks. Called at process exit, before
// the executor is closed. Safe to call when no hooks are configured (no-op).
func (a *App) OnStop() {
	if a.Hooks != nil {
		a.Hooks.RunSessionHooks(context.Background(), hookOnStop)
	}
}

// NewConversation resets the running transcript and rotates the chat_id, starting
// a fresh persisted session. It acquires stateMu so the writes are synchronized
// with concurrent readers (SnapshotSessionState, GetSessionState).
func (a *App) NewConversation(chatID string) {
	a.NewConversationTransition(chatID)
}

// InstallSession atomically installs a loaded session into the App under
// stateMu.Lock. It replaces Conv, Session, Workflow, Client.ChatID, and
// resets per-session state (checkpoints, consentedBackends, preambleDay).
// Approvals that are active in the running Wakil carry over into the
// resumed session: auto mode, read access and tool grants stay active; only
// the destructive grant (/auto destructive) does not carry over, so it is
// cleared (it must never outlive the session it was granted for —
// EnableDestructiveIfAuto then drops it when auto is off).
// The caller (LoadSession handler) must run this inside a coordinator
// transition so it doesn't race with an in-flight turn.
//
// Lock ordering: stateMu → convMu (nested, consistent with the rest of the
// codebase). Workflow is set under convMu (not via SetWorkflow, which takes
// stateMu — avoiding re-entrant locking).
func (a *App) InstallSession(s *Session) {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()

	a.clearCheckpoints()
	// Approvals carry over into the resumed session except the destructive
	// grant, which never travels across sessions.
	a.SetAllowDestructive(false)

	// Clean up background jobs from prior session and advance generation (J8).
	a.StopAllBackgroundProcs()

	a.setChatID(s.ChatID)

	a.convMu.Lock()
	a.Conv = repairDanglingToolCalls(s.Conv)
	// Context modules: Pinned is not persisted, so a resumed session's
	// load_module results come back unpinned. Re-pin the latest schema per
	// module so eviction and collapse treat it as in the live session.
	// Switch off (Modules == nil): nothing is touched.
	if a.Modules != nil {
		repinLatestModuleSchemas(a.Conv)
	}
	a.Workflow = s.SavedWorkflow
	a.convMu.Unlock()

	// Restore long-session collapse state (turn numbers, collapse records,
	// keep set) so the projection survives /resume.
	a.restoreTurnStateLocked(s)

	a.Session = s
	// Detached execs: re-check every stored record against the live
	// session (reattach running, report finished/lost once). Done
	// synchronously in InstallSession so the reports are part of the
	// installed transcript before the first turn.
	a.ResumeDetached()
	// Restore persisted cost totals as the resumed session's own rows,
	// REPLACED (not merged, not carried over from the session before it).
	// The tracker is independently mutex-guarded; ReplaceRows is nil-safe
	// and safe outside any tracker lock.
	if a.Costs != nil {
		a.Costs.ReplaceRows(s.CostRows)
	}
	// Stage the loaded-module names for first-turn re-delivery (only
	// meaningful with the switch on; the registry checks are nil-safe).
	a.resumedModules = nil
	if a.Modules != nil && len(s.LoadedModules) > 0 {
		a.resumedModules = append([]string(nil), s.LoadedModules...)
	}
	// Detached execs: restore the durable records and bgCounter so
	// resumed bgN ids cannot collide (Block 3 re-attach works from here).
	a.installDetachedFromSession(s)
	a.resetStyleGuides()
	a.resetWriterRun()
	a.resetBackendConsent()
	a.budgetExhausted.Store(false)
	a.preambleDay = ""
	a.preambleNet = ""
}

// SetChatID changes the main conversation's chat ID. It is the ONE place the
// ID changes after construction: the sandbox session belongs to the chat, so a
// executor that implements exec.ChatBinder ends the previous chat's session
// here (a new one starts lazily on the next tool call). Subagents never call
// it; they share the parent's session.
func (a *App) SetChatID(chatID string) { a.setChatID(chatID) }

func (a *App) setChatID(chatID string) {
	if a.Client != nil {
		a.Client.ChatID = chatID
	}
	if a.IsSubagent || a.Exec == nil || chatID == "" {
		return
	}
	if b, ok := a.Exec.(exec.ChatBinder); ok {
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		if err := b.BindChat(ctx, chatID); err != nil && a.Out != nil {
			a.emitNotice(Yellow("⚠ sandbox: " + err.Error()))
		}
	}
}

// NewConversationTransition atomically starts a fresh session under
// stateMu.Lock. It is the locked version of NewConversation, called by the
// InitNewSession handler inside a coordinator transition. Both NewConversation
// and NewConversationTransition acquire stateMu so the writes are synchronized
// with concurrent readers (SnapshotSessionState, GetSessionState).
//
// Session-end hooks are fired BEFORE acquiring stateMu to avoid holding the
// lock across subprocess execution (RunSessionHooks runs shell commands).
func (a *App) NewConversationTransition(chatID string) {
	// Fire session_end hooks for the ending session BEFORE acquiring stateMu
	// — hooks run shell subprocesses and must not hold the lock.
	if a.Hooks != nil {
		a.Hooks.RunSessionHooks(context.Background(), hookSessionEnd)
	}

	a.stateMu.Lock()
	defer a.stateMu.Unlock()

	a.clearCheckpoints()
	a.convMu.Lock()
	a.Conv = nil
	a.convMu.Unlock()

	// Reset turn tracking for long-session mode.
	a.turnSeq = 0
	a.curTurn = 0
	a.lastOutcomeSuspended = false

	// Clean up background jobs from prior session and advance generation (J8).
	a.StopAllBackgroundProcs()

	// Reset split-prompt activation so a new session re-classifies.
	a.extensionActivated = false
	a.resetStyleGuides()
	a.resetWriterRun()
	a.budgetExhausted.Store(false)

	a.preambleDay = ""
	a.preambleNet = ""
	// Reset session-started flag so session_start hooks fire for the new session.
	a.sessionStarted = false
	a.setChatID(chatID)
	a.Session = &Session{
		ChatID:       chatID,
		Model:        a.Client.Model,
		EndpointName: a.Cfg.EndpointName,
		Created:      time.Now(),
		Workspace:    a.SessionWorkspace(),
	}
	// Approvals that are active in the running Wakil carry over into the
	// new session: auto mode, read access and tool grants stay active; only
	// the destructive grant (/auto destructive) does not carry over.
	a.SetAllowDestructive(false)
	a.resetBackendConsent()
}

// Send runs one user turn through the agent loop: stream a response, and while
// the proxy returns tool_calls, gate+execute each and feed results back until a
// final text answer. Plain-text responses (memory/learn/meta acks, answers) are
// just streamed and returned — no special-casing needed.
//
// The named return retErr lets the deferred trace flush read the error without
// an extra variable; it does not change the calling convention.
//
// Send orchestrates four phases (WP-6.2): prepareTurn (reset + model/backend
// selection), checkEgressConsent (external backend gate), streamTurn (stream +
// tool loop), finalizeTurn (compaction + hard-max + pressure warning).
func (a *App) Send(ctx context.Context, userText string) (_ string, retErr error) {
	// Phase 2: Send is the backward-compatible wrapper — it returns
	// the turn's text and does not distinguish Final from Suspended. Callers
	// that need to detect suspension (TUI, headless idle/wake) use SendOutcome.
	out, err := a.SendOutcome(ctx, userText)
	if err != nil {
		return "", err
	}
	return out.Text, nil
}

// SendOutcome is like Send but returns a TurnOutcome so the caller can detect a
// SUSPENDED turn (Phase 2: the model produced final text while async
// work is pending and it has no further independent tool work). A suspended
// caller retains the continuation, awaits a completion via
// WaitForAsyncCompletion, then resumes. Send(ctx, text) is equivalent to
// out := SendOutcome(ctx, text); out.Text and never distinguishes suspension.
func (a *App) SendOutcome(ctx context.Context, userText string) (outcome TurnOutcome, retErr error) {
	// atomically admit the turn under cpMu. If a rewind is in
	// progress, refuse before any side effects. The cpTurnAdmitted flag blocks
	// rewind for the full turn lifetime (unlike cpActive, which
	// clearCheckpoints can clear mid-turn during compaction).
	if !a.admitTurn() {
		return TurnOutcome{Kind: TurnAborted, Cause: StopCauseTurnAdmissionRefused}, fmt.Errorf("cannot start turn during rewind — try again when rewind completes")
	}
	defer a.releaseTurn()

	// Long-session mode: number this request. turnSeq is monotonic across
	// the session; curTurn is read by appendConv to stamp every message
	// appended during this request. Turn goroutine only — no lock.
	a.turnSeq++
	a.curTurn = a.turnSeq

	// Fire session_start hooks once per session (first Send call).
	if a.Hooks != nil && !a.sessionStarted {
		a.sessionStarted = true
		a.Hooks.RunSessionHooks(ctx, hookSessionStart)
	}

	a.prepareTurn()
	a.prepareStyleGuides(userText)

	if !a.checkEgressConsent() {
		return TurnOutcome{Kind: TurnDeclined, Cause: StopCauseConsentDeclined}, nil
	}

	// (Correction capture was removed in 0.8.4: no detection runs here.)

	defer a.SaveSession()
	// Skill-creation hook: only a clean FINAL outcome counts. A suspended turn
	// fires it from Resume once the turn really ends; aborted/declined outcomes
	// never fire (their signal is cleared by the next prepareTurn).
	defer func() {
		if retErr == nil && outcome.Kind == TurnFinal {
			a.onTurnEndSkillCreation()
		}
	}()

	stored := userText
	if a.Workflow != nil {
		if d := a.Workflow.Directive(); d != "" {
			stored = d + "\n\n" + userText
		}
	}
	if memCtx := a.retrieveMemoryContext(ctx, stripRetrievalBlock(userText)); memCtx != "" {
		stored = memCtx + "\n" + stored
	}
	// Context modules MCP pre-load: on the first request of a session
	// (preambleDay is empty), the silent refresh below folds any server
	// that connected before this turn into the registry (its index line
	// is framed by ensurePreamble, so no announcement runs on turn 1).
	// After that refresh — before ensurePreamble — the syntactic pair is
	// built from the final registry state, so a late-but-present server
	// is both marked loaded and given its schema pair in one call, never
	// one without the other. The pair is appended after ensurePreamble:
	// an assistant tool call and its pinned role:"tool" result,
	// byte-identical in form to what handleLoadModule returns. Never a
	// user-role message: the schemas are MCP-server-controlled text and
	// must not reach the model with user authority. Turn 2+ matches go
	// through load_module (one round trip).
	if a.Modules != nil && !a.IsSubagent {
		a.stateMu.RLock()
		firstTurn := a.preambleDay == ""
		a.stateMu.RUnlock()
		// Flush any MCP lifecycle events (connect/disconnect/reconnect)
		// that arrived on background goroutines. On turn 1 the flush runs
		// SILENTLY: ensurePreamble (below) frames the frozen module
		// index, so an appended announcement would duplicate it and land
		// before messages[0].
		if firstTurn {
			a.Modules.refreshMCPModulesSilently(a.MCP, false)
			a.stateMu.Lock()
			a.mcpEventBuf = nil
			a.stateMu.Unlock()
		} else {
			a.flushPendingModuleEvents()
		}
	}
	preloadPair := a.mcpPreloadPair(userText)
	a.ensurePreamble()
	if len(preloadPair) > 0 {
		// Appended AFTER the preamble so messages[0] stays frozen; the
		// tool array is not touched. Never a user-role message. Stamped
		// Turn 0 so turn-span computation skips it: it must never
		// become the "U" of turn 1's span or elide the real user
		// message at collapse.
		for i := range preloadPair {
			preloadPair[i].Turn = 0
		}
		a.appendConv(preloadPair...)
	}
	// Split-prompt activation: in core mode, classify the user message and
	// append the extension prompt as a second system message (Turn==0, Pinned)
	// when a task is detected. Once activated, it stays for the session — no
	// re-classification needed. The extension is inserted after Conv[0] (the
	// core preamble) and before the user message, never between a tool-call
	// and its result. Must have Turn==0 so collapse projection passes it
	// through unchanged.
	a.maybeActivateExtension(userText)
	// Long-session mode: collapse finished turns before fitting the window.
	// Picks up turns that rule 6 skipped earlier (async work has since finished).
	a.collapseFinishedTurns()
	a.fitConvToWindow(ctx)

	userMsg := proxy.Message{Role: "user", Content: StrPtr(stored), Pinned: a.pinUserMessage}
	// H8: consume PendingImages under stateMu — the TUI /image handler and
	// clipboardImageMsg write via App.AddPendingImage (stateMu-guarded).
	// Swap (not read-then-nil) so no concurrent append is lost.
	a.stateMu.Lock()
	if len(a.PendingImages) > 0 {
		userMsg.Images = a.PendingImages
		a.PendingImages = nil
	}
	a.stateMu.Unlock()
	a.appendConv(userMsg)

	// Start a checkpoint for this turn. Captures pre-mutation file state as
	// tools run during the turn, enabling /rewind to undo file changes.
	// The pre-admission gate at the top of SendOutcome ensures
	// cpRewinding is false by this point; startCheckpoint's own check is a
	// defense-in-depth second gate.
	a.startCheckpoint()
	defer a.endCheckpoint()

	var (
		traceReasoningChars int
		traceToolCalls      []trace.ToolTrace
		traceTurnIndex      int
	)
	if a.Trace != nil {
		for _, m := range a.Conv {
			if m.Role == "user" {
				traceTurnIndex++
			}
		}
		defer func() {
			a.flushTraceTurn(traceTurnIndex, traceReasoningChars, traceToolCalls, retErr)
		}()
	}

	rsink := a.traceReasoningSink(&traceReasoningChars)
	final, suspended, err := a.streamTurn(ctx, userText, rsink, &traceToolCalls)
	if err != nil {
		a.lastOutcomeSuspended = false
		return abortedTurnOutcome(ctx, err), err
	}
	a.lastOutcomeSuspended = suspended
	a.finalizeTurn(ctx)
	return turnOutcome(final, suspended, currentTurnStopCause(a)), nil
}

// turnOutcome builds the typed contract after finalization. Causes that mean
// the invocation ended abnormally are normalized to TurnAborted; only a clean
// stop may remain TurnFinal.
//
// M9: If forceFinish completed successfully (text is non-empty and no execution error)
// after a loopBreaker trip (such as read_only_stagnation or duplicate_read_loop),
// the model successfully synthesized a complete final answer as requested by the breaker
// prompt. In that case, normalize to TurnFinal so the user receives a clean completion
// without a red "error: turn aborted: read_only_stagnation" banner.
func turnOutcome(text string, suspended bool, cause TurnStopCause) TurnOutcome {
	if suspended {
		return TurnOutcome{Kind: TurnSuspended, Text: text, Cause: cause}
	}
	if cause != StopCauseNone {
		if (cause == StopCauseReadOnlyStagnation || cause == StopCauseDuplicateReadLoop) && strings.TrimSpace(text) != "" {
			return TurnOutcome{Kind: TurnFinal, Text: text, Cause: cause}
		}
		return TurnOutcome{Kind: TurnAborted, Text: text, Cause: cause}
	}
	return TurnOutcome{Kind: TurnFinal, Text: text}
}

func currentTurnStopCause(a *App) TurnStopCause {
	cause := stopCauseFromLegacy(a.stopReason)
	if cause == StopCauseNone && a.BudgetExhausted() {
		cause = StopCauseSessionBudgetExhausted
	}
	return cause
}

// abortedTurnOutcome classifies an error without losing the original error. A
// caller must still return the Go error; this metadata prevents callers that
// inspect Kind first from mistaking the zero-value TurnFinal for an ordinary
// final response.
func abortedTurnOutcome(ctx context.Context, err error) TurnOutcome {
	kind := TurnAborted
	cause := StopCauseProvider
	if errors.Is(err, context.DeadlineExceeded) {
		kind = TurnCancelled
		cause = StopCauseDeadline
	} else if errors.Is(err, context.Canceled) {
		kind = TurnCancelled
		cause = StopCauseCancelled
	} else if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		kind = TurnCancelled
		cause = StopCauseDeadline
	} else if errors.Is(ctx.Err(), context.Canceled) {
		kind = TurnCancelled
		cause = StopCauseCancelled
	}
	return TurnOutcome{Kind: kind, Cause: cause}
}

// traceReasoningSink returns a Sink that accumulates reasoning_content chars
// into *chars for the turn's trace record AND forwards to a.OnReasoning when
// set. When tracing is off (a.Trace == nil), falls back to a.reasoningSink()
// so the TUI reasoning display is unaffected.
func (a *App) traceReasoningSink(chars *int) proxy.Sink {
	if a.Trace == nil {
		return a.reasoningSink()
	}
	onR := a.OnReasoning
	return func(s string) {
		*chars += len(s)
		if onR != nil {
			onR(s)
		}
	}
}

// flushTraceTurn writes the per-turn JSONL record to a.Trace. Called via defer
// from Send so it always fires, even on error. sendErr is the value of retErr
// captured at the defer site.
func (a *App) flushTraceTurn(turnIdx, reasoningChars int, toolCalls []trace.ToolTrace, sendErr error) {
	u := a.Client.LastUsage()
	turnType := "final"
	if len(toolCalls) > 0 {
		turnType = "tool_loop"
	}
	outcome := "complete"
	if sendErr != nil {
		outcome = "stream_error"
	} else if IsEmptyTurn(a.Conv) {
		outcome = "empty"
	}
	var grounding []string
	for _, g := range a.Client.Grounding() {
		grounding = append(grounding, g.Type+":"+g.Label)
	}
	a.Trace.Write(trace.Record{
		Type:            "turn",
		SessionID:       a.Client.ChatID,
		TurnIndex:       turnIdx,
		TurnType:        turnType,
		ReasoningChars:  reasoningChars,
		ToolCalls:       toolCalls,
		Backend:         a.Client.LastUsedBackend(),
		InputTokens:     u.InputTok,
		OutputTokens:    u.OutputTok,
		ReasoningTokens: u.ReasoningTok,
		Outcome:         outcome,
		Grounding:       grounding,
	})
}

// warnContextPressure emits a one-line notice when the real prompt occupancy
// (the backend's last prompt_tokens) crosses the usable budget — n_ctx minus the
// reasoning and answer headroom. This catches pressure the byte-based compaction
// can't see: the system prompt, tool schemas, and injected retrieval all consume
// the window without growing the stored transcript. It keys off the usable number
// (never raw n_ctx) and fires at most once per crossing, re-arming when occupancy
// falls back under the budget. No-op when occupancy is only an estimate (the
// proxy reported no usage), so it never cries wolf on a length guess.
func (a *App) WarnContextPressure() {
	lim := a.ContextLimit()
	usable := lim.Usable()
	used := a.ContextTokensUsed()
	if usable <= 0 || used < usable {
		a.stateMu.Lock()
		a.CtxPressureWarned = false
		a.stateMu.Unlock()
		return
	}
	// Only warn on a measured occupancy, not the ~4-chars/token fallback estimate.
	// Exact is the authoritative marker: the provisional pre-send usage (published
	// so the ctx meter moves mid-turn) and the length-based fallback both carry
	// Exact=false and must never trip this warning.
	if a.Client == nil || !a.Client.LastUsage().Exact || a.Client.LastUsage().InputTok == 0 {
		return
	}
	// CtxPressureWarned is guarded by stateMu (SetCtxLimit, a background writer
	// since the deferred probes, also touches it).
	a.stateMu.Lock()
	if a.CtxPressureWarned {
		a.stateMu.Unlock()
		return
	}
	a.CtxPressureWarned = true
	a.stateMu.Unlock()
	a.emitNotice(Yellow(fmt.Sprintf(
		"⚠ context pressure: ~%dk of %dk usable tokens in use (n_ctx %dk) — consider /compact or a fresh chat",
		used/1000, usable/1000, lim.NCtx/1000)))
}

// ForcedFinalPrompt is injected on the forced final request (iteration limit).
// Tools stay in the request so the prompt-cache prefix is preserved; the model
// is asked to answer in text. Any tool calls it still emits are discarded and
// one tools-off fallback ends the turn.
const ForcedFinalPrompt = "[Wakil] The step limit for this request is reached. Do not call any tools. Write your final answer now from what you already have."

// ToolLimitPrompt is injected on the final allowed iteration when MaxToolIterations
// is reached; tools are dropped for that turn so the model must answer with this.
const ToolLimitPrompt = "You have reached the tool-call limit for this turn. Stop calling tools and produce your final response now, using only the information you already have."

// BudgetExhaustedPrompt is injected when the per-turn tool-output budget is
// exhausted and the grace window has expired. It tells the subagent to stop
// calling tools and produce its JSON summary with whatever evidence it has.
// This is distinct from ToolLimitPrompt (iteration cap) so the child knows
// WHY it is being stopped (content was stubbed, not iteration limit reached).
const BudgetExhaustedPrompt = "The per-turn tool-output budget is exhausted — further tool calls will return only spill pointers. Stop calling tools and produce your JSON summary now, using only the information you already have. List any files you could not fully examine in skipped[] with reason: budget-exhausted."

// stopOnStubGrace is the number of additional tool-enabled iterations a
// subagent gets after turnBudgetStubbed first fires before the loop
// force-finishes. 2 means: the model sees stubbed results for iter s, gets
// tool-enabled streams at s+1 and s+2 (to read spill paths or rephrase),
// then a tools-stripped wrap-up at s+3. This prevents the child from
// burning the remaining 25+ iterations receiving stubs and re-requesting
// the same content. Subagent-only (gated on IsSubagent).
const stopOnStubGrace = 2

// confinementBreakerThreshold is how many times the SAME path may fail path
// confinement (ConfinePath: outside workspace / unresolvable) within one turn
// before the circuit breaker trips and force-finishes the turn early.
//
// Rationale: unlike most tool failures, a ConfinePath rejection is a
// deterministic error class — given the same resolved path, the outcome can
// never change on retry (the path is either inside the workspace root or it
// isn't; that doesn't flip mid-turn). A model that keeps retrying variants of
// an unreachable path (different quoting, relative vs absolute, a different
// read tool) is not making progress and, left alone, burns its entire
// MaxToolIterations budget on a foregone conclusion — the exact
// "ran out of budget" failure mode this breaker exists to short-circuit.
// 2 strikes (not 1) tolerates one legitimate retry with a corrected path.
const confinementBreakerThreshold = 2

// confinementErrorMarkers are substrings unique to Executor.ConfinePath's
// error text (see internal/exec/exec_ops.go: DockerExecutor/DirectExecutor
// ConfinePath). Any tool result containing one of these is a deterministic,
// non-retryable path-confinement rejection, never a transient failure —
// matching on these lets the breaker fire on the ERROR CLASS rather than on
// byte-identical retries, which real model retries rarely are (they vary
// quoting, tool choice, and path form call to call).
var confinementErrorMarkers = []string{
	"outside workspace",      // both executors: "... is outside workspace %q — traversal not allowed"
	"resolving path",         // Docker: readlink -f failed
	"could not resolve path", // Docker: readlink -f produced empty output
}

// isConfinementError reports whether a tool result is a path-confinement
// rejection from Executor.ConfinePath, as opposed to any other tool error.
func isConfinementError(result toolResult) bool {
	if result.ok {
		return false
	}
	for _, m := range confinementErrorMarkers {
		if strings.Contains(result.text, m) {
			return true
		}
	}
	return false
}

// confinementPathQuoted extracts the first double-quoted path segment from a
// ConfinePath error (all its error strings quote the offending path with %q).
// Used both as the breaker's per-path counter key and for the honest final
// message. Falls back to the full result string if no quoted segment is found
// so distinct-but-unparseable errors don't collapse into one counter bucket.
func confinementPathQuoted(result string) string {
	start := strings.IndexByte(result, '"')
	if start < 0 {
		return result
	}
	end := strings.IndexByte(result[start+1:], '"')
	if end < 0 {
		return result
	}
	return result[start+1 : start+1+end]
}

// confinementBreakerPrompt builds the honest, specific final-answer directive
// shown to the model when the breaker trips — named paths, named reason —
// instead of the generic ToolLimitPrompt, which never explains why the model
// is being cut off. paths is the de-duplicated list of unreachable paths hit.
// confinementPromptPrefix opens confinementBreakerPrompt; the resume title
// rules skip user messages that start with it.
const confinementPromptPrefix = "The following path(s) are outside the accessible workspace"

func confinementBreakerPrompt(paths []string) string {
	var b strings.Builder
	b.WriteString(confinementPromptPrefix + " and cannot be read, listed, or searched no matter how they are re-specified (this will not change on retry):\n")
	for _, p := range paths {
		fmt.Fprintf(&b, "  - %s\n", p)
	}
	b.WriteString("Stop retrying them. Produce your final response now: state plainly that these paths are unreachable from this sandbox, and answer using only what you have already gathered.")
	return b.String()
}

// RecordInferenceCost records the most recent Stream call's token usage. When
// the proxy reports which backend handled the request (X-Ilm-Backend-Used),
// the source key is split per-backend: external backends use ConfExact (real
// provider tokens) and per-backend/model pricing; local backends use ConfModeled
// with the configured compute rate. When no backend is known the legacy
// "inference" aggregate key is used for backward compatibility.
// nil tracker / client → no-op.
func (a *App) RecordInferenceCost() {
	if a.Costs == nil || a.Client == nil {
		return
	}
	u := a.Client.LastUsage()
	if u.InputTok == 0 && u.OutputTok == 0 {
		return // nothing measured (e.g. injected/test client)
	}
	a.recordUsage(u)
}

// RecordFailedStreamCost records one cost row for a Stream call that failed
// while a stream was open, using the usage the client published for that
// call. before is the usage stamp captured before the call started; when
// the stamp is unchanged afterwards, the client never published usage for
// this request (a policy refusal or a pre-send build error can return
// before the provisional estimate is published, leaving stale usage from an
// earlier request in the slot) and nothing is recorded. User cancels, HTTP
// error statuses that arrived before any stream data (including the first
// 404 of the zdr auto retry — the client tags those with ErrPreStreamStatus),
// and requests refused before sending are excluded: refused, not billed. A
// stream that was still open when it failed — including Wakil's own idle
// timeout after stream data arrived — is recorded from the provisional
// input estimate (Exact=false → approx) unless the client already holds
// exact usage for this request; without a known price it counts as unpriced.
// err must be the Stream call's error: a nil err simply means the caller is
// wrong and would double-record a successful call. The caller passes its
// own captured stamp, so this is safe only on the turn paths that capture
// one; other Stream callers (aux paths) have their own recording.
func (a *App) RecordFailedStreamCost(before uint64, err error) {
	if err == nil {
		return // no failure — nothing to attribute (and no double-count)
	}
	if err != nil && errors.Is(err, context.Canceled) {
		return // user cancel — never billed, never retried
	}
	if err != nil && proxy.IsPreStreamStatus(err) {
		return // HTTP error status before stream data — refused, not billed
	}
	if a.Costs == nil || a.Client == nil {
		return
	}
	if a.Client.UsageStamp() == before {
		return // no usage published for this request — nothing to attribute
	}
	u := a.Client.LastUsage()
	if u.InputTok == 0 && u.OutputTok == 0 {
		return
	}
	a.recordUsage(u)
}

// priceUsage resolves the priced amount and confidence for one usage value
// through the shared backend-aware path. client is the client that serviced
// the call (its last-used backend, model and endpoint host determine the
// rate). It returns (usd, priced, confidence, source) where source is the
// cost-series key the caller should record under (the split per-backend key,
// or the legacy aggregate when no backend is known). Callers apply their own
// category and, for aux calls, their own sourceKey override.
func (a *App) priceUsage(client *proxy.Client, u proxy.UsageStat) (usd float64, priced bool, confidence string, source string) {
	usedBackend := client.LastUsedBackend()
	// BackendList is replaced under stateMu by the deferred startup probes; read
	// it under the lock. This function runs on the turn goroutine (and the RPC
	// path), so the unlocked read races the probe goroutine.
	backendList := a.BackendListLocked()
	isExternal := usedBackend != "" && IsExternalBackend(backendList, a.Cfg, usedBackend)

	// Direct OpenRouter endpoints (kind=openai, base_url on openrouter.ai) have
	// no proxy X-Ilm-Backend-Used header, so usedBackend is empty and the call
	// would otherwise fall to the legacy local-compute aggregate. Detect the
	// endpoint host and treat it as the external "openrouter" backend so it
	// prices as external inference (real provider tokens × real provider rate).
	directOR := usedBackend == "" && isOpenRouterHost(client.BaseURL)
	directGoogle := usedBackend == "" && client.Kind == config.EndpointKindGoogle
	if directOR {
		usedBackend = "openrouter"
		isExternal = true
	} else if directGoogle {
		usedBackend = "google"
		isExternal = true
	}

	// When the model field already carries the backend prefix (e.g.
	// "openrouter/anthropic/claude-opus-4-8"), strip it so the cost key is
	// "openrouter/anthropic/claude-opus-4-8" rather than the doubled
	// "openrouter/openrouter/anthropic/claude-opus-4-8".
	modelForCost := client.Model
	if isExternal && strings.HasPrefix(modelForCost, usedBackend+"/") {
		modelForCost = strings.TrimPrefix(modelForCost, usedBackend+"/")
	}

	source = proxy.CostSourceInference // no backend routing; legacy aggregate
	switch {
	case usedBackend != "" && isExternal:
		source = proxy.CostSourceInfPrefix + usedBackend + "/" + modelForCost
	case usedBackend != "":
		source = proxy.CostSourceInfPrefix + usedBackend
	}

	if isExternal {
		usd, priced = a.externalInferenceCost(usedBackend, modelForCost, u)
	} else {
		// Local/modeled tier has one flat combined rate (no separate input
		// rate to split a cache discount against) — cached tokens stay folded
		// into InputTok exactly as before; only the exact/external tier above
		// gets split-rate cache pricing.
		usd, priced = a.Cfg.Costs.InferenceCost(u.InputTok + u.OutputTok)
	}

	conf := proxy.ConfModeled
	if isExternal {
		if !u.Exact {
			conf = proxy.ConfApprox
		} else if !directGoogle {
			conf = proxy.ConfExact
		}
	} else if !u.Exact {
		conf = proxy.ConfApprox
	}

	// Provider-reported cost wins (B3): when the backend reports usage.cost,
	// that is the billed amount — exact, priced, regardless of local table.
	if u.HasProviderCost {
		usd = u.ProviderCostUSD
		priced = true
		conf = proxy.ConfExact
	}
	return usd, priced, conf, source
}

// recordUsage records one main-loop usage value through priceUsage with the
// main (or subagent) category. Used by the success and failed-stream
// recorders.
func (a *App) recordUsage(u proxy.UsageStat) {
	cat := a.CostCategory
	if cat == "" {
		if a.IsSubagent {
			cat = proxy.CostCatSubagent
		} else {
			cat = proxy.CostCatMain
		}
	}
	usd, priced, conf, source := a.priceUsage(a.Client, u)
	a.Costs.RecordCategorized(source, cat, u.InputTok, u.OutputTok, usd, priced, conf, config.TokenDetail{
		CachedTok:          u.CachedTok,
		CacheWriteTok:      u.CacheWriteTok,
		CacheWriteInPrompt: u.CacheWriteInPrompt,
	})
}

// RecordAuxInferenceCost records one auxiliary (non-main-turn) Stream call's
// usage under the aux category, with the same provider-cost-wins rule as
// RecordInferenceCost. client is the client that serviced the call (may be a
// different instance from a.Client for named-endpoint rater / cloned aux
// clients). A nil client records nothing: there is no fallback to a.Client, so
// main-turn usage can never be re-counted as aux. sourceKey is the caller's source;
// empty means the standard inference source. nil tracker/client → no-op.
//
// When err is the failed Stream call's error, the same rule the main loop
// uses for failed streams applies (RecordFailedStreamCost): no cost row is
// recorded for an HTTP status that arrived before any stream data, for a
// user cancellation, or when the client published no usage for the request.
func (a *App) RecordAuxInferenceCost(client *proxy.Client, sourceKey string, err ...error) {
	if a.Costs == nil {
		return
	}
	// No fallback to a.Client: a nil client means the caller did not pass the
	// client that serviced the call, and reading the main client's last usage
	// would re-count main-turn tokens under the aux category.
	if client == nil {
		return
	}
	// Failed side-call rule, shared with the main loop: a pre-stream HTTP
	// status or a user cancellation is refused, not billed; a request that
	// published no usage (policy refusal, build failure) has nothing to
	// attribute.
	for _, e := range err {
		if e == nil {
			continue
		}
		if errors.Is(e, context.Canceled) || proxy.IsPreStreamStatus(e) {
			return
		}
	}
	c := client
	u := c.LastUsage()
	if u.InputTok == 0 && u.OutputTok == 0 {
		return
	}
	source := sourceKey
	if source == "" {
		source = proxy.CostSourceInference
	}
	// Resolve pricing like RecordInferenceCost, but from the servicing
	// client's last-used backend / model / endpoint host.
	usd, priced, conf, resolved := a.priceUsage(c, u)
	// Keep the caller's source key unless it is the bare aggregate and we
	// resolved a more specific per-backend key (mirrors RecordInferenceCost).
	if source == proxy.CostSourceInference {
		source = resolved
	}
	a.Costs.RecordCategorized(source, proxy.CostCatAux, u.InputTok, u.OutputTok, usd, priced, conf, config.TokenDetail{
		CachedTok:          u.CachedTok,
		CacheWriteTok:      u.CacheWriteTok,
		CacheWriteInPrompt: u.CacheWriteInPrompt,
	})
}

// RecordReaderInferenceCost records one reader-role Stream call's usage
// under the reader category (0.8.24). It mirrors RecordAuxInferenceCost —
// same provider-cost-wins pricing from the servicing reader client, same
// failed-side rules — but with category reader and the per-backend/model
// source, so reader spend splits out from main and aux. A nil client
// records nothing (never falls back to a.Client).
func (a *App) RecordReaderInferenceCost(client *proxy.Client, err ...error) {
	if a.Costs == nil {
		return
	}
	if client == nil {
		return
	}
	for _, e := range err {
		if e == nil {
			continue
		}
		if errors.Is(e, context.Canceled) || proxy.IsPreStreamStatus(e) {
			return
		}
	}
	c := client
	u := c.LastUsage()
	// Zero usage means the client published nothing for this request
	// (policy refusal, build error, or a pre-stream failure) — nothing
	// to attribute, the same no-row rule RecordFailedStreamCost uses.
	// A timeout MID-stream publishes a provisional input estimate
	// (Exact=false), so it lands in the nonzero branch below via
	// priceUsage and is recorded as approx — never as a fake $0 billed
	// row. Cancellation and pre-stream statuses returned above.
	if u.InputTok == 0 && u.OutputTok == 0 {
		return
	}
	usd, priced, conf, source := a.priceUsage(c, u)
	a.Costs.RecordCategorized(source, proxy.CostCatReader, u.InputTok, u.OutputTok, usd, priced, conf, config.TokenDetail{
		CachedTok:          u.CachedTok,
		CacheWriteTok:      u.CacheWriteTok,
		CacheWriteInPrompt: u.CacheWriteInPrompt,
	})
}

// EffectiveReaderModel returns the model the reader role runs on: the
// session override if set, else roles.reader.model from config, else ""
// (off). ReaderDisabled wins over both.
func (a *App) EffectiveReaderModel() string {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	return a.effectiveReaderModelLocked()
}

// effectiveReaderModelLocked is EffectiveReaderModel without the lock.
// Caller MUST hold stateMu (read or write).
func (a *App) effectiveReaderModelLocked() string {
	if a.ReaderDisabled {
		return ""
	}
	if a.ReaderModelOverride != "" {
		return a.ReaderModelOverride
	}
	return a.Cfg.Roles.Reader.Model
}

// SetReaderModelOverride sets the session reader-model override and clears
// the disabled flag + the breaker latch (a fresh model resets the
// failure streak). Mirrors SetSubagentModelOverride's lock discipline.
func (a *App) SetReaderModelOverride(name string) {
	a.stateMu.Lock()
	a.ReaderModelOverride = name
	a.ReaderDisabled = false
	a.readerLatched = false
	a.readerFallbackStreak = 0
	a.stateMu.Unlock()
}

// SetReaderDisabled sets the session reader kill switch (/model reader off).
func (a *App) SetReaderDisabled(off bool) {
	a.stateMu.Lock()
	a.ReaderDisabled = off
	a.stateMu.Unlock()
}

// EffectiveWriterModel returns the model the writer role runs on: the session
// override if set, else roles.writer.model from config, else "" (off).
// WriterDisabled wins over both.
func (a *App) EffectiveWriterModel() string {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	return a.effectiveWriterModelLocked()
}

func (a *App) effectiveWriterModelLocked() string {
	if a.WriterDisabled {
		return ""
	}
	if a.WriterModelOverride != "" {
		return a.WriterModelOverride
	}
	return a.Cfg.EffectiveWriterModel()
}

// SetWriterModelOverride sets the session writer-model override and clears
// the disabled flag.
func (a *App) SetWriterModelOverride(name string) {
	a.stateMu.Lock()
	a.WriterModelOverride = name
	a.WriterDisabled = false
	a.stateMu.Unlock()
}

// SetWriterDisabled sets the session writer kill switch (/model writer off).
func (a *App) SetWriterDisabled(off bool) {
	a.stateMu.Lock()
	a.WriterDisabled = off
	a.stateMu.Unlock()
}

// EffectiveReaderEndpoint returns the reader's endpoint: the session
// override if set, else roles.reader.endpoint from config, else "" (inherit).
func (a *App) EffectiveReaderEndpoint() string {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	if a.ReaderEndpointOverride != "" {
		return a.ReaderEndpointOverride
	}
	return a.Cfg.EffectiveReaderEndpoint()
}

// EffectiveReaderBackend returns the reader's backend: the session override
// if set, else roles.reader.backend from config, else "".
func (a *App) EffectiveReaderBackend() string {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	if a.ReaderBackendOverride != "" {
		return a.ReaderBackendOverride
	}
	return a.Cfg.EffectiveReaderBackend()
}

// EffectiveWriterEndpoint returns the writer's endpoint: the session
// override if set, else roles.writer.endpoint from config, else "" (inherit).
func (a *App) EffectiveWriterEndpoint() string {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	if a.WriterEndpointOverride != "" {
		return a.WriterEndpointOverride
	}
	return a.Cfg.EffectiveWriterEndpoint()
}

// EffectiveSubagentEndpoint returns the subagent endpoint: the session
// override if set, else the config value, else "" (inherit).
func (a *App) EffectiveSubagentEndpoint() string {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	if a.SubagentEndpointOverride != "" {
		return a.SubagentEndpointOverride
	}
	return a.Cfg.SubagentEndpoint
}

// EffectiveWriterBackend returns the writer's backend: the session override
// if set, else roles.writer.backend from config, else "".
func (a *App) EffectiveWriterBackend() string {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	if a.WriterBackendOverride != "" {
		return a.WriterBackendOverride
	}
	return a.Cfg.EffectiveWriterBackend()
}

// SetReaderEndpointOverride sets the session reader endpoint/backend
// overrides and resets the breaker latch, failure streak, and any latched
// consent decline (a fresh endpoint starts clean). It does not clear
// ReaderDisabled.
func (a *App) SetReaderEndpointOverride(endpoint, backend string) {
	a.stateMu.Lock()
	a.ReaderEndpointOverride = endpoint
	a.ReaderBackendOverride = backend
	a.readerLatched = false
	a.readerFallbackStreak = 0
	a.readerConsentDeclined = false
	a.stateMu.Unlock()
}

// SetWriterEndpointOverride sets the session writer endpoint/backend
// overrides and clears the writer disabled flag.
func (a *App) SetWriterEndpointOverride(endpoint, backend string) {
	a.stateMu.Lock()
	a.WriterEndpointOverride = endpoint
	a.WriterBackendOverride = backend
	a.WriterDisabled = false
	a.stateMu.Unlock()
}

// WriterCallCounts returns the session's cumulative write and revise call
// counts (both 0 when the writer never fired).
func (a *App) WriterCallCounts() (calls, revisions int) {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	return a.writerCalls, a.writerRevisions
}

// DirectEditCount returns main's successful edit_file calls made with the writer active.
func (a *App) DirectEditCount() int {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	return a.directEdits
}

// externalInferenceCost resolves the cost of one external-inference call with
// precedence: configured [costs].inference_backends override → OpenRouter
// registry pricing (when the call was routed through OpenRouter) → unpriced
// "—". The registry path uses ModelRateCost (no zero-rate sentinel) so a
// genuinely free OpenRouter model renders $0.00; the config path keeps
// ExternalInferenceCost's zero-rate-means-unpriced golden behavior.
func (a *App) externalInferenceCost(usedBackend, modelForCost string, u proxy.UsageStat) (float64, bool) {
	detail := config.TokenDetail{CachedTok: u.CachedTok, CacheWriteTok: u.CacheWriteTok, CacheWriteInPrompt: u.CacheWriteInPrompt}
	configKey := usedBackend + "/" + modelForCost

	// Config override always wins — the user's hand-typed rate is authoritative.
	if usd, priced := a.Cfg.Costs.ExternalInferenceCost(configKey, u.InputTok, u.OutputTok, detail); priced {
		return usd, true
	}

	// Fetched OpenRouter pricing, only when the call actually went through
	// OpenRouter: a direct openrouter.ai endpoint (no backend name, but the
	// active endpoint's host is OpenRouter) or a proxy backend literally
	// named "openrouter".
	isOR := a.isOpenRouterRoute(usedBackend)
	isGoogle := a.isGoogleRoute(usedBackend)
	if !isOR && !isGoogle {
		return 0, false
	}
	// Best-effort warm so the first OpenRouter turn of a proxy-routed session
	// (whose context limits never touched the registry) still gets pricing.
	// Warm is synchronous but skips when fresh, and fails silently — a cold or
	// unreachable registry just yields "—" this turn. Bounded to a short
	// deadline so a slow OpenRouter never stalls cost recording.
	warmCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	orregistry.Warm(warmCtx)
	cancel()
	modelID := strings.TrimPrefix(modelForCost, "openrouter/")
	if isGoogle {
		clean := strings.TrimPrefix(proxy.GoogleModelID(modelForCost), "google/")
		modelID = "google/" + clean
	}
	p, ok := orregistry.LookupPricing(modelID)
	if !ok {
		return 0, false
	}
	rate := config.ModelRate{
		InputUSDPer1M:       p.Prompt,
		OutputUSDPer1M:      p.Completion,
		CachedInputUSDPer1M: p.CachedInput,
		CacheWriteUSDPer1M:  p.CacheWrite,
	}
	return config.ModelRateCost(rate, u.InputTok, u.OutputTok, detail), true
}

// isOpenRouterRoute reports whether this call was routed through OpenRouter:
// either the used backend is literally "openrouter", or (direct endpoint) the
// active endpoint's base URL is an openrouter.ai host. The latter covers
// kind=openai endpoints pointed straight at OpenRouter, where the proxy's
// X-Ilm-Backend-Used header is absent and usedBackend is empty.
func (a *App) isOpenRouterRoute(usedBackend string) bool {
	if usedBackend == "openrouter" {
		return true
	}
	return isOpenRouterHost(a.Cfg.ActiveEndpoint().BaseURL)
}

// isGoogleRoute reports whether this call was routed directly to Google AI Studio.
func (a *App) isGoogleRoute(usedBackend string) bool {
	if usedBackend == "google" {
		return true
	}
	return a.Cfg.ActiveEndpoint().Kind == config.EndpointKindGoogle
}

// RecordOracleCostFor records one panel member's usage under the per-model
// source key "mashura·<model>". The model key is the served model when the
// provider reports one (openrouter/auto resolves to the model it actually ran),
// else the requested model. Cost precedence: the provider-reported usage.cost
// (exact), else the configured Mashūra price table for the served or requested
// id, else the OpenRouter registry for an OpenRouter route, else the call is
// recorded as unpriced: it counts in tokens and calls and in the "unpriced N"
// figure, never as a silent $0. Every call is recorded, including zero-token
// calls, so a failed or empty reply still shows up. Cached and cache-write
// token counts are recorded for display alongside the call. nil tracker → no-op.
func (a *App) RecordOracleCostFor(model string, u counsel.OracleUsage) {
	key := model
	if u.ServedModel != "" {
		key = u.ServedModel
	}
	usd, priced := a.mashuraCostFor(key, model, u)
	source := proxy.CostSourceMashuraPrefix + key
	// Confidence stays exact for every Mashūra call, as before: the token
	// counts are exact, and "billed" keeps counting these rows.
	a.Costs.RecordCategorized(source, proxy.CostCatMashura, u.InputTokens, u.OutputTokens, usd, priced, proxy.ConfExact, config.TokenDetail{CachedTok: u.CachedTokens, CacheWriteTok: u.CacheWriteTokens})
}

// mashuraCostFor prices one panel call. It returns priced=false when neither a
// provider cost, a configured rate, nor a registry rate is known.
func (a *App) mashuraCostFor(served, requested string, u counsel.OracleUsage) (float64, bool) {
	if u.HasProviderCost {
		return u.ProviderCostUSD, true
	}
	for _, id := range []string{served, requested} {
		if id == "" {
			continue
		}
		if usd, ok := a.Cfg.Costs.MashuraCost(id, u.InputTokens, u.OutputTokens); ok {
			return usd, true
		}
		if usd, ok := a.Cfg.Costs.ExternalInferenceCost("google/"+id, u.InputTokens, u.OutputTokens, config.TokenDetail{CachedTok: u.CachedTokens}); ok {
			return usd, true
		}
	}
	// OpenRouter registry: an openrouter/* request, or any served model when
	// the call went through OpenRouter (the panel path always does).
	isGoogleReq := strings.HasPrefix(requested, "google:")
	if !strings.HasPrefix(requested, "openrouter/") && !isGoogleReq && !isOpenRouterHost(a.Cfg.ActiveEndpoint().BaseURL) {
		return 0, false
	}
	warmCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	orregistry.Warm(warmCtx)
	cancel()
	candidates := []string{served, strings.TrimPrefix(requested, "openrouter/")}
	if isGoogleReq {
		cleanReq := strings.TrimPrefix(proxy.GoogleModelID(strings.TrimPrefix(requested, "google:")), "google/")
		cleanServed := strings.TrimPrefix(proxy.GoogleModelID(served), "google/")
		candidates = []string{"google/" + cleanServed, "google/" + cleanReq}
	}
	for _, id := range candidates {
		if id == "" || id == "auto" || id == "google/" {
			continue
		}
		p, ok := orregistry.LookupPricing(id)
		if !ok {
			continue
		}
		rate := config.ModelRate{
			InputUSDPer1M:       p.Prompt,
			OutputUSDPer1M:      p.Completion,
			CachedInputUSDPer1M: p.CachedInput,
			CacheWriteUSDPer1M:  p.CacheWrite,
		}
		return config.ModelRateCost(rate, u.InputTokens, u.OutputTokens, config.TokenDetail{CachedTok: u.CachedTokens, CacheWriteTok: u.CacheWriteTokens}), true
	}
	return 0, false
}

// RecordSearchCost records one search query against the "search" source, priced
// per-query. Confidence is modeled. nil tracker → no-op.
func (a *App) RecordSearchCost() {
	usd, priced := a.Cfg.Costs.SearchCost()
	a.Costs.RecordCategorized(proxy.CostSourceSearch, proxy.CostCatAux, 0, 0, usd, priced, proxy.ConfModeled)
}

// costStatusLine renders the /mode status cost breakdown (B6): billed total,
// provider-reported vs estimated, cache-read share, and the per-source split.
// Empty (nil tracker / no priced rows) → "$0.0000 provider $0.0000 / est $0.0000 ·
// ... zeroed shape so the status line is stable.
func (a *App) costStatusLine() string {
	if a.Costs == nil {
		return "$0.0000 provider $0.0000 / est $0.0000 · main $0.0000 / sub $0.0000 / mash $0.0000 / aux $0.0000 · cache 0.0%"
	}
	ct, _ := a.Costs.SnapshotDetail()
	if ct.Total == 0 && ct.InputTok == 0 {
		return "$0.0000 provider $0.0000 / est $0.0000 · main $0.0000 / sub $0.0000 / mash $0.0000 / aux $0.0000 · cache 0.0%"
	}
	line := fmt.Sprintf("%s provider %s / est %s · main %s / sub %s / mash %s / aux %s · cache %.1f%%",
		proxy.FmtUSDSplit(ct.Billed), proxy.FmtUSDSplit(ct.Provider), proxy.FmtUSDSplit(ct.Estimated),
		proxy.FmtUSDSplit(ct.Main), proxy.FmtUSDSplit(ct.Subagent), proxy.FmtUSDSplit(ct.Mashura),
		proxy.FmtUSDSplit(ct.Aux), ct.CacheShare*100)
	if ct.Unpriced > 0 {
		// Unpriced calls are counted, never shown as $0.0000.
		line += fmt.Sprintf(" · unpriced %d", ct.Unpriced)
	}
	return line
}

// buildPreamble builds the day-stable system message stored at Conv[0] (see
// ensurePreamble). It leads with the static agent operating instructions
// (loaded once from AgentPromptPath at startup), then appends the per-day
// context: current date, working directory, and available sandbox tools.
//
// today is deliberately day-granularity (the caller formats it without a
// time-of-day component) — this string becomes the request's leading system
// message, the earliest possible byte position in the serialized body, so
// any change here invalidates the whole prompt-cache prefix from position
// zero. Time-of-day is not worth paying that cost on every request; a
// same-day timestamp accuracy is enough for the "treat this as now" framing.
func (a *App) buildPreamble(today string) string {
	return a.buildPreambleForNetwork(today, a.sessionNetworkMode())
}

func (a *App) buildPreambleForNetwork(today, netMode string) string {
	date := "Current date: " + today +
		". Treat this as the present moment for any reasoning about dates, recency, or current events."

	cwd := ""
	if a.Exec != nil {
		cwd = a.Exec.Cwd()
	} else if a.Cfg.WorkDir != "" {
		cwd = a.Cfg.WorkDir
	}

	var parts []string
	// Context pruning: the FIRST section of the system prompt, before the
	// agent operating instructions, in full and core mode alike — it is the
	// only text that tells the model its tool results are re-sent until
	// marked, so it must not sit behind the operating instructions
	// (prompts/agent.txt, tens of KB). Only when enabled — with the feature
	// off the preamble is byte-identical to master. See pruneSystemSection.
	if a.pruneEnabled() {
		parts = append(parts, a.pruneSystemSection())
	}
	// In core prompt mode, use the leaner AgentCorePrompt (safety + identity +
	// protocol). The extension (AgentExtensionPrompt) is lazy-loaded as a
	// second system message by maybeActivateExtension. In full mode (default),
	// or when a custom prompt path is configured (AgentCorePrompt is empty),
	// use the full AgentPrompt as before.
	corePrompt := a.AgentCorePrompt
	if corePrompt == "" || !a.IsPromptCore() {
		if a.AgentPrompt != "" {
			parts = append(parts, a.AgentPrompt)
		}
	} else {
		parts = append(parts, corePrompt)
	}
	// Context modules index: when the switch is on, append the module index
	// after the core prompt and before AGENTS.md. It is frozen at session
	// start (construction-time state only), so loading a module mid-session
	// never invalidates the cache prefix. With the switch off this is absent
	// and the preamble is byte-identical to today.
	if ContextModulesEnabled(a.Cfg) && a.Modules != nil {
		parts = append(parts, a.Modules.ModuleIndex())
	}
	// AGENTS.md (advisory project instructions) — loaded from the workspace
	// root and ancestor directories (bounded by the workspace root, never
	// walking above it). Inserted AFTER Wakil's own instructions and BEFORE
	// the date line so the precedence rule is visually obvious:
	// Wakil's instructions → AGENTS.md (advisory) → runtime context (date,
	// cwd, tools, memory). Content is untrusted repo content; sets the
	// sticky touchedExternal flag for taint tracking.
	var wsRoot string
	if a.Exec != nil {
		wsRoot = a.Exec.WorkspaceRoot()
	}
	if agentsMD := loadAgentsMD(cwd, wsRoot); agentsMD != "" {
		parts = append(parts, agentsMD)
		a.touchedExternal.Store(true)
		a.recordTaintReason("agentsmd", "AGENTS.md")
		// One line at session start naming each AGENTS.md file the system
		// prompt just loaded, and whether it was truncated (agentsmd.go
		// marks the header "(truncated)" per section; collect those same
		// labels here for the console receipt).
		var loaded []string
		for _, line := range strings.Split(agentsMD, "\n") {
			if strings.HasPrefix(line, "### AGENTS.md") {
				loaded = append(loaded, line)
			}
		}
		if len(loaded) > 0 && a.Out != nil {
			loadedText := strings.Join(loaded, "; ")
			loadedText = strings.ReplaceAll(loadedText, "### ", "")
			fmt.Fprintf(a.Out, "· AGENTS.md loaded into the system prompt: %s\n", loadedText)
		}
	}
	parts = append(parts, date)
	if cwd != "" {
		loc := "Working directory: " + cwd
		if a.Cfg.ExecMode == "docker" && a.Cfg.HostWorkDir != "" && a.Cfg.HostWorkDir != cwd {
			loc += " (mounted from host: " + a.Cfg.HostWorkDir + ")"
		}
		parts = append(parts, loc+".")
	}
	// A2: sandbox tool inventory — lazy-probed once, cached on the executor.
	// SandboxTools() degrades to "" on failure; never panics.
	if a.Exec != nil {
		if tools := a.Exec.SandboxTools(); tools != "" {
			parts = append(parts, tools+".")
		}
	}
	// LSP code intelligence inventory.
	// With context modules on, the LSP tools are in the "lsp" module (not in
	// the core tool array). The inventory line is frozen at session start:
	// if the module is pre-loaded it stays as today; if not, it names the
	// module to load. With the switch off the line is byte-identical to today.
	if a.LSP != nil {
		if ContextModulesEnabled(a.Cfg) && a.Modules != nil {
			parts = append(parts, moduleCapabilityLine("lsp", a.Modules,
				"LSP code intelligence available: lsp_definition, lsp_references, "+
					"lsp_hover, lsp_symbols. Pass a file path + 1-based line number (as shown by read_file) "+
					"+ symbol name — the client resolves the position. Prefer these over search_files for "+
					"symbol-level navigation (definition lookup, finding callers)."))
		} else {
			parts = append(parts, "LSP code intelligence available: lsp_definition, lsp_references, "+
				"lsp_hover, lsp_symbols. Pass a file path + 1-based line number (as shown by read_file) "+
				"+ symbol name — the client resolves the position. Prefer these over search_files for "+
				"symbol-level navigation (definition lookup, finding callers).")
		}
	}
	// Browser tools inventory.
	// Same module-aware pattern as LSP.
	if a.Browser != nil {
		if ContextModulesEnabled(a.Cfg) && a.Modules != nil {
			parts = append(parts, moduleCapabilityLine("browser", a.Modules,
				"Headless browser available: browser_navigate, browser_screenshot, "+
					"browser_viewport, browser_click, browser_eval, browser_text, browser_html, "+
					"browser_reduced_motion. Use for visual verification, DOM inspection, responsive "+
					"layout checks (set viewport to 375x812 for mobile), interaction testing, and "+
					"prefers-reduced-motion emulation."))
		} else {
			parts = append(parts, "Headless browser available: browser_navigate, browser_screenshot, "+
				"browser_viewport, browser_click, browser_eval, browser_text, browser_html, "+
				"browser_reduced_motion. Use for visual verification, DOM inspection, responsive "+
				"layout checks (set viewport to 375x812 for mobile), interaction testing, and "+
				"prefers-reduced-motion emulation.")
		}
	}
	// Repo map: lightweight file-tree outline. Day-stable —
	// rebuilt only on session start or day rollover. The full outline is
	// spilled to cache so the agent can read_file it; only a one-line
	// summary enters the preamble to avoid bloating the cache prefix.
	if a.Exec != nil && a.InjectDate {
		repoCtx, repoCancel := context.WithTimeout(context.Background(), 5*time.Second)
		repoLine := injectRepoMap(repoCtx, a.Exec, a.chatID())
		repoCancel()
		if repoLine != "" {
			parts = append(parts, repoLine)
		}
	}

	// Memory digest: compact session-start snapshot. NOT live — entries
	// written mid-session won't appear until the next day rollover or
	// session start. The agent uses memory_search for live data. This is
	// a heads-up, not a source of truth. Invalidating the preamble on
	// every memory mutation would destroy prompt-cache prefix stability.
	if a.MemoryStore != nil {
		statsCtx, statsCancel := context.WithTimeout(context.Background(), 3*time.Second)
		stats, err := a.MemoryStore.Stats(statsCtx, 5)
		statsCancel()
		if err == nil && (stats.ActiveDurable > 0 || stats.ActiveMid > 0 || stats.PendingProposed > 0) {
			var memParts []string
			memParts = append(memParts, fmt.Sprintf("Memory: %d active durable entries", stats.ActiveDurable))
			if stats.ActiveMid > 0 {
				memParts = append(memParts, fmt.Sprintf("%d mid-tier", stats.ActiveMid))
			}
			if stats.PendingProposed > 0 {
				memParts = append(memParts, fmt.Sprintf("%d pending proposals", stats.PendingProposed))
			}
			memLine := strings.Join(memParts, ", ") + "."
			if len(stats.RecentKeys) > 0 {
				memLine += " Recent: " + strings.Join(stats.RecentKeys, ", ") + "."
			}
			// Prefix inventory: retrieval handles so the model knows which
			// namespaces exist without guessing search terms. Bounded to
			// prefixCap prefixes; counts only, no content. The rendered line
			// has its own display budget so adversarially long key prefixes
			// cannot bloat the preamble.
			if len(stats.PrefixCounts) > 0 {
				type pc struct {
					prefix string
					n      int
				}
				var inv []pc
				for p, n := range stats.PrefixCounts {
					inv = append(inv, pc{p, n})
				}
				// Deterministic render: count DESC then prefix ASC (the
				// Stats query ties on prefix ASC; mirror it here).
				sort.Slice(inv, func(i, j int) bool {
					if inv[i].n != inv[j].n {
						return inv[i].n > inv[j].n
					}
					return inv[i].prefix < inv[j].prefix
				})
				var invParts []string
				budget := 400 // display bytes for the whole inventory line
				for _, e := range inv {
					part := fmt.Sprintf("%s ×%d", e.prefix, e.n)
					if budget-len(part) < 0 {
						break
					}
					budget -= len(part)
					invParts = append(invParts, part)
				}
				if len(invParts) > 0 {
					memLine += " Namespaces: " + strings.Join(invParts, ", ") + "."
				}
			}
			memLine += " Use memory_search or memory_get to retrieve entries."
			parts = append(parts, memLine)
		}
	}
	// Network mode: last line of the per-session suffix so a change in the live
	// sandbox network mode only alters the tail of the system prompt.
	parts = append(parts, networkModeLine(netMode))
	return strings.Join(parts, "\n")
}

// sessionNetworkMode returns the active session's real network mode ("open" or
// "host"). When the executor reports a live mode via exec.NetworkGetter (e.g.
// hisn, which includes .wakil/sandbox.json narrowing and SetNetworkMode
// updates), that value is authoritative; otherwise fall back to
// EffectiveNetwork (per-repo /network override, then config, then "host").
func (a *App) sessionNetworkMode() string {
	if ng, ok := a.Exec.(exec.NetworkGetter); ok {
		if m := ng.NetworkMode(); m == "open" || m == "host" {
			return m
		}
	}
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	return a.EffectiveNetwork()
}

// networkModeLine formats the single-line network-mode notice placed at the
// end of the system prompt's per-session suffix.
func networkModeLine(mode string) string {
	if mode == "open" {
		return "Network mode: open (public internet over TCP only; LAN and private addresses are refused with a permission error, do not retry them; open is meant for code you trust and needs kernel 6.7+ (Landlock ABI v4))."
	}
	return "Network mode: host (LAN and internet reachable)."
}

// invalidatePreambleLocked marks an already-built preamble stale so the next
// ensurePreamble refreshes Conv[0] in place (preserving prompt caching until a
// session setting actually changes). Caller holds stateMu.Lock.
func (a *App) invalidatePreambleLocked() {
	a.preambleGen++
	if a.preambleDay != "" {
		a.preambleDay = preambleRefreshSentinel
	}
}

// ensurePreamble keeps Conv[0] as a day-stable pinned system message carrying
// the agent prompt, date, cwd, and tool inventory — the request's leading
// bytes, and therefore the dominant lever on prompt-cache prefix stability.
// Called once per turn at Send entry, never per tool-loop iteration, so every
// Stream call within one calendar day sends a byte-identical messages[0].
//
// A day rollover mutates Conv[0].Content in place — one deliberate prefix
// invalidation per day, no worse than a compaction event, and never more
// than once per day even if a turn happens to straddle midnight (the check
// runs once, at turn start; mid-turn iterations keep whatever day was
// current when the turn began).
//
// No-op when InjectDate is off (subagents, tests) — those paths are
// unaffected and continue to get no preamble at all.
func (a *App) ensurePreamble() {
	if !a.InjectDate {
		return
	}
	today := time.Now().Format("Monday, 2 January 2006")
	liveNet := a.sessionNetworkMode()
	a.stateMu.RLock()
	prevDay := a.preambleDay
	prevNet := a.preambleNet
	startGen := a.preambleGen
	a.stateMu.RUnlock()
	if prevDay == today && prevNet == liveNet {
		return
	}

	// Prune stale worktrees from previous (possibly crashed) sessions.
	// Runs on the first turn of a new session (when preambleDay is empty) and
	// after every NewConversation reset (which clears preambleDay).
	// Bounded timeout: prune is best-effort cleanup on the turn's critical path.
	// context.Background() with no timeout could hang the first turn if git or
	// the filesystem is slow. The 10s ceiling bounds the wall-clock time in
	// docker mode (RunShell honors ctx); in direct mode it bounds the number of
	// entries processed (individual syscalls can't be interrupted). Derived
	// from Background() rather than the turn ctx so pruning is independent of
	// turn cancellation — best-effort cleanup should complete even if the user
	// aborts the turn.
	if prevDay == "" {
		a.logMashuraNotOffered()
		pruneCtx, pruneCancel := context.WithTimeout(context.Background(), pruneWorktreesTimeout)
		pruneStaleWorktrees(pruneCtx, a)
		pruneCancel()
	}

	text := a.buildPreambleForNetwork(today, liveNet)
	a.convMu.Lock()
	// A pinned first system message that this process has not yet adopted as
	// its preamble (preambleDay == "") is a foreign seed — the stop-mode
	// handoff context seeded by HandoffConversation on a fresh App.
	// Overwriting it in place would drop the verbatim task text it carries;
	// prepend the preamble instead, preserving the seed at index 1. The same
	// guard applies when the first message is a handoff envelope, so a
	// day-rollover refresh can never replace it either. Resumed sessions
	// (preambleDay == "", unpinned Conv[0]) refresh in place as before, and
	// day-rollover refreshes our owned preamble slot in place.
	firstSystem := len(a.Conv) > 0 && a.Conv[0].Role == "system"
	firstPinned := firstSystem && a.Conv[0].Pinned
	firstContent := ""
	if firstSystem {
		firstContent = DerefStr(a.Conv[0].Content)
	}
	// Foreign pinned seed: a handoff envelope, or any pinned first system
	// message this process has not adopted as its preamble (buildPreamble's
	// output always carries the date line; the owned preamble does not get
	// prepended again on /prompt switches that reset preambleDay).
	isHandoffSeed := strings.HasPrefix(firstContent, handoffBlockHeader)
	isOwnedPreamble := strings.Contains(firstContent, "Current date:")
	if firstPinned && (isHandoffSeed || (prevDay == "" && !isOwnedPreamble)) {
		// Pinned handoff seed — insert the preamble ahead of it.
		a.Conv = append([]proxy.Message{{Role: "system", Content: StrPtr(text), Pinned: true}}, a.Conv...)
	} else if firstSystem {
		// Same session, day rolled over, or resumed session: Conv[0] is the
		// stored preamble. Refresh it in place under the new text (e.g. a
		// session saved before the pruning section moved first must not keep
		// sending the old text beneath the new one as a second system message).
		a.Conv[0].Content = StrPtr(text)
	} else {
		// First turn this session, or Conv was just reset (NewConversation) —
		// insert fresh. Pinned so compaction/hard-max never dissolve or drop
		// it (see compact.go's leading-system-message handling in
		// oldestTurnRange (enforceHardMax), which already special-cases Conv[0]
		// being a system message).
		a.Conv = append([]proxy.Message{{Role: "system", Content: StrPtr(text), Pinned: true}}, a.Conv...)
	}
	a.convMu.Unlock()
	a.stateMu.Lock()
	if a.preambleGen == startGen {
		a.preambleDay = today
		a.preambleNet = liveNet
	}
	a.stateMu.Unlock()
}

// streamSink returns the per-call SSE content sink. Beyond forwarding deltas to
// a.Out it estimates decode throughput (chars ÷ 4 ≈ tokens, over elapsed wall
// time) and reports it via a.OnTokRate, throttled to ~5 Hz. A fresh sink per
// loop iteration means the rate reflects the current assistant message, not a
// turn-wide average dragged down by tool-execution gaps.
func (a *App) streamSink() proxy.Sink {
	var chars int
	var start, lastEmit time.Time
	// Layer 3: buffer text from "[[" until the matching "]]" (or 200
	// chars, then flush verbatim) so a rating tag split across SSE
	// deltas never flickers to the user. drainTagBuffer flushes the tail.
	a.tagBuf.reset()
	buf := &a.tagBuf
	return func(s string) {
		// Rating-tag buffering only when prune is on; otherwise verbatim.
		out := s
		if a.pruneEnabled() {
			out = buf.push(s)
		}
		// When prune is on the buffer strips complete tags; otherwise
		// out == s.
		fmt.Fprint(a.Out, out)
		// Recompute the delta for throughput accounting: only bytes
		// actually shown count.
		s = out
		a.callbackMu.Lock()
		onTokRate := a.OnTokRate
		a.callbackMu.Unlock()
		if onTokRate == nil {
			return
		}
		now := time.Now()
		if start.IsZero() {
			start = now
		}
		chars += len(s)
		if el := now.Sub(start).Seconds(); el >= 0.1 && now.Sub(lastEmit) >= 200*time.Millisecond {
			onTokRate(float64(chars) / 4.0 / el)
			lastEmit = now
		}
	}
}

// agentPromptNote returns a one-line TUI status message describing where the
// agent system prompt was loaded from. Shown once at startup in the viewport.
func (a *App) AgentPromptNote() string {
	path := a.Cfg.AgentPromptPath
	if path == "" || a.AgentPrompt == "" {
		return "· agent prompt: built-in fallback (no path configured)"
	}
	if a.PromptUsingEmbedded {
		return fmt.Sprintf("· agent prompt: built-in (could not load %s — using embedded prompt)", path)
	}
	return fmt.Sprintf("· agent prompt: %s (%d bytes)", path, len(a.AgentPrompt))
}

// reasoningSink returns a Sink that forwards reasoning deltas to OnReasoning.
// Returns nil when OnReasoning is not set (reasoning is silently discarded).
func (a *App) reasoningSink() proxy.Sink {
	if a.OnReasoning == nil {
		return nil
	}
	return func(s string) { a.OnReasoning(s) }
}

// CapOrStub applies the per-turn budget gate to a single tool result.
// While the turn budget is not yet exhausted, the normal ToolResultCap applies.
// Once the budget is exhausted the result is fully spilled to disk and only a
// ~50-char pointer stub enters ctx — zero raw bytes, deterministic bound.
//
// PART-2 HOOK: budget exhaustion here is the natural dispatch_subagent trigger.
// Replace (or augment) stubToolResult with dispatch_subagent(result, toolName)
// so the subagent processes overflow content independently, keeping the parent
// ctx lean. The stub pointer becomes the handoff token.
func (a *App) CapOrStub(result, toolName string, turnToolBytesSoFar int) string {
	return a.CapOrStubTyped(toolResult{ok: true, text: result, capToolName: toolName}, turnToolBytesSoFar)
}

// CapOrStubTyped is the typed-result variant: ok carries the handler's
// authoritative success flag (handleToolCall's toolResult.ok), so a
// failed command never reaches the reader even when its text is large
// and failure-shaped-free. The untyped CapOrStub passes ok=true (its
// callers — simulation, subagents, tests — only see text).
func (a *App) CapOrStubTyped(res toolResult, turnToolBytesSoFar int) string {
	return a.capToolCallResult(context.Background(), proxy.ToolCall{Function: proxy.FunctionCall{Name: res.capToolName}}, res, turnToolBytesSoFar)
}

func (a *App) capToolCallResult(ctx context.Context, tc proxy.ToolCall, res toolResult, turnToolBytesSoFar int) string {
	result, toolName := res.text, tc.Function.Name
	// Mashūra responses are precision-crafted answers; truncating them mid-sentence
	// produces a worse outcome than no counsel call at all — always keep in full.
	//
	// dispatch_subagent results are already a ≤4k structured JSON digest of dozens
	// of internal tool iterations — re-truncating or stubbing a digest discards
	// the work. Same exemption rationale.
	//
	// check_pending serves async results — most often full mashūra
	// answers — so it shares the mashūra exemption; capping it would defeat the
	// "retrieve the full result on demand" contract.
	if wtools.IsMashuraTool(toolName) || wtools.IsSubagentResult(toolName) || isWriterResultTool(toolName) || toolName == "read_with_reader" || toolName == "check_pending" || toolName == "wait_for_completion" || toolName == "collapse_context" || toolName == "load_module" {
		return result
	}
	if a.Cfg.TurnToolBudget > 0 && turnToolBytesSoFar >= a.Cfg.TurnToolBudget {
		a.turnBudgetStubbed = true
		return wtools.StubToolResult(result, toolName, a.chatID())
	}
	// read_file_full: return full content (size already checked at the tool layer
	// against max_full_read_bytes). Spill to disk and embed the path so eviction
	// and pre-send trim leave a recoverable pointer. Exempt from ToolResultCap
	// (the 8K windowing that causes re-read churn) but NOT from TurnToolBudget —
	// when the per-turn budget is exhausted, the result is stubbed to prevent
	// context overflow. MaxRequestBytes remains the final backstop.
	//
	// load_skill gets the same treatment: a skill is a reference doc the agent
	// needs intact — capping it to 8K defeats the purpose. Size is already
	// checked at the tool layer against the 256 KiB skill cap.
	if toolName == "read_file_full" || toolName == "load_skill" {
		return wtools.SpillFullResult(result, toolName, a.chatID())
	}
	// Reader role (0.8.24): when the reader is enabled and this result is
	// condensable, the reader step replaces today's CapToolResult call in
	// the remaining non-exempt branch (the exemption gauntlet above has
	// already run). The gate is a pure function of (toolName, result) +
	// session state; when it returns false we fall through to the exact
	// CapToolResult call below — byte-identical to pre-0.8.24. The reader
	// never blocks the turn beyond its timeout and never fails it.
	// The result that crosses the turn threshold counts toward it but does
	// not trigger it. Only subsequent eligible results use the lower limit.
	eligible := a.readerEligibleCall(tc, res)
	if a.EffectiveReaderModel() != "" && res.ok && a.Cfg.Roles.Reader.ReaderToolEnabled(toolName) &&
		len(result) <= readerMaxInputChars && !readerFailureShape(result) &&
		!readerSensitiveContent.MatchString(result) && traceScrubber.Scrub(result) == result {
		a.stateMu.Lock()
		a.readerTurnRawTokens += proxy.ApproxTokens(len(result))
		a.stateMu.Unlock()
	}
	if eligible {
		if text, ok := a.tryReader(ctx, tc, res); ok {
			return text
		}
		// tryReader counts its own fallback and returns false; fall
		// through to CapToolResult below (single spill, reused).
	}
	return wtools.CapToolResult(result, toolName, a.chatID(), a.Cfg.ToolResultCap)
}

// CapOrStubTyped is the typed-result entry point for the cap/stub gate:
// it threads the tool result's ok flag (from handleToolCall's typed
// result) into the reader eligibility so a `run_shell` failure that
// surfaced as ok=false is never condensed. It delegates to CapOrStub
// when the reader is off/never-eligible (byte-identical). The untyped
// CapOrStub keeps its contract for every other caller (simulation,
// subagents, tests) and always passes ok=true there.

// evictStaleToolResults replaces the content of tool-result messages that are
// older than ToolResultTTL turns with a compact stub. The model already
// extracted what it needed during the turn; keeping verbatim bytes in ctx
// beyond that wastes context budget.
//
// Eviction rules:
//   - Pinned messages are NEVER evicted (pinned content must survive verbatim).
//   - When the content already has a spill path (from CapToolResult/SpillFullResult),
//     MakeEvictionStub extracts and preserves it — the model can re-read via read_file.
//   - When the content has NO spill path but exceeds a minimum threshold
//     (minEvictBytes), it is spilled to disk first so the stub can carry a
//     recovery path. Content below minEvictBytes is not worth evicting.
//   - Eviction is skipped when ToolResultTTL < 0 or ToolResultCap <= 0 (unlimited mode).
func (a *App) evictStaleToolResults() {
	ttl := a.Cfg.ToolResultTTL
	cap := a.Cfg.ToolResultCap
	if ttl < 0 || cap <= 0 {
		return
	}
	// Minimum bytes to bother evicting — below this, the stub overhead
	// approaches the content size and the recovery path isn't worth it.
	const minEvictBytes = 50
	a.convMu.Lock()
	defer a.convMu.Unlock()
	// Keep the most recent (ttl+1) user turns verbatim; evict tool results
	// in anything older. boundary==0 means not enough turns yet.
	boundary := turnBoundary(a.Conv, ttl+1)
	// Never evict current-turn tool results (role-based turnBoundary can land
	// inside the current turn on injected user messages).
	boundary = min(boundary, a.protectedStart(a.Conv))
	if boundary <= 0 {
		return
	}
	for i := range a.Conv[:boundary] {
		m := &a.Conv[i]
		if m.Role != "tool" || m.Pinned {
			continue
		}
		content := DerefStr(m.Content)
		// Skip small results — not worth the stub overhead.
		if len(content) <= minEvictBytes {
			continue
		}
		// If the content already has a spill path (from CapToolResult or
		// SpillFullResult), MakeEvictionStub extracts and preserves it.
		// If not, spill the content to disk first so the stub carries a
		// recovery path — the model can read_file it if needed.
		// If the spill fails (no chatID, disk full, etc.), do NOT evict —
		// replacing unrecoverable content with a stub would lose it forever.
		if wtools.ExtractSpillPath(content) == "" {
			if a.chatID() == "" {
				continue // can't spill without a chatID — preserve content
			}
			spillPath := wtools.SpillToCache(a.chatID(), m.Name, content)
			if spillPath == "" {
				continue // spill failed — preserve content rather than lose it
			}
			// Inject a spill path marker so MakeEvictionStub can find it.
			content = content + "\n[full content at: " + spillPath + "]"
			m.Content = &content
		}
		stub := wtools.MakeEvictionStub(m.Name, DerefStr(m.Content))
		m.Content = &stub
	}
}

// toolDedupEntry records metadata about a successfully cached tool call.
// spillPath is the on-disk spill path (extracted from CapOrStub output) the
// child can read_file to recover the original content after compaction or
// eviction has removed the tool-result message from its conversation. Empty
// when the result was small enough to pass through uncapped (no spill
// created), or when RawTools bypassed capping, or when the spill failed.
// path is the normalized path argument (from toolDedupKey) used for
// edit invalidation: when an edit tool succeeds, all entries whose path
// matches the edited canonical are removed so the child re-reads updated
// content. Empty for tools with no path argument.
type toolDedupEntry struct {
	spillPath string
	path      string
}

// dedupReadTools is the explicit allowlist of tools that may be served a
// repeat refusal from ToolCache. Every entry is a read-only local file
// operation whose arguments identify the file state it reads, so a repeat
// after an intervening cache clear is freshly executed query for the same
// thing. Everything not in this map — run_shell, run_background, file
// mutations, MCP tools, browser tools, web tools, Mashūra tools, subagent
// dispatch, memory and staging tools, and unknown tools — is never
// deduplicated: it always executes, and state-changing tools clear the
// cache afterwards.
var dedupReadTools = map[string]struct{}{
	"read_file":      {},
	"read_file_full": {},
	"list_dir":       {},
	"search_files":   {},
	"find_files":     {},
	"git_status":     {},
	"git_diff":       {},
	"git_log":        {},
	"git_show":       {},
	"git_blame":      {},
}

func dedupToolAllowed(name string) bool {
	_, ok := dedupReadTools[name]
	return ok
}

// clearsToolCache reports whether an executed tool can change local or
// external state whose read results a ToolCache entry may describe. A
// state-changing call clears the whole cache when handleToolCall finishes,
// whether it succeeded or failed: a failed shell command may still have
// changed files, and a failed write may have partially changed or created
// one. This conservative clear is what prevents a cached read from serving
// stale file state after the filesystem changed.
//
// The name describes the cache effect, not the data classification: the
// policy has no state-change concept beyond this list.
func clearsToolCache(name string) bool {
	switch name {
	case "write_file", "write_binary_file", "edit_file", "delete_file", "move_file",
		"run_shell", "run_background", "write", "revise":
		return true
	}
	if strings.HasPrefix(name, "mashura__") {
		return false
	}
	// MCP tools are dispatched through handleMCPTool after the built-in
	// switch in executeToolCall; a namespaced tool name is an MCP call.
	if strings.Contains(name, mcpNS) {
		return true
	}
	return false
}

// clearToolCache drops every cached read result. Turn-goroutine only, like
// the rest of ToolCache access.
func (a *App) clearToolCache() {
	if a.ToolCache == nil {
		return
	}
	for key := range a.ToolCache {
		delete(a.ToolCache, key)
	}
}

// toolDedupKey builds a normalized cache key for (tool, args). Path arguments
// are resolved to an absolute, cleaned form so ".", "./", "/work" and trailing
// slashes all collapse to one entry; marshaling the parsed map also makes the
// key insensitive to argument key ordering and whitespace.
func (a *App) toolDedupKey(name, argsJSON string) string {
	var m map[string]interface{}
	if json.Unmarshal([]byte(argsJSON), &m) != nil {
		return name + "|" + strings.TrimSpace(argsJSON)
	}
	if p, ok := m["path"].(string); ok && p != "" {
		m["path"] = a.normPath(p)
	}
	b, err := json.Marshal(m)
	if err != nil {
		return name + "|" + strings.TrimSpace(argsJSON)
	}
	return name + "|" + string(b)
}

// normPath resolves p against the workspace root (when relative) and cleans it.
// After the stateless-cwd change, the workspace root is always the project root.
func (a *App) normPath(p string) string {
	p = strings.TrimSpace(p)
	if a.Exec != nil && !filepath.IsAbs(p) {
		p = filepath.Join(a.Exec.WorkspaceRoot(), p)
	}
	return filepath.Clean(p)
}

// extractPathArg extracts and normalizes the "path" argument from a tool call's
// JSON arguments, returning the same normalized form used in toolDedupKey.
// Returns "" when the tool has no path argument or the argument is empty.
// Used to populate toolDedupEntry.path for edit invalidation — the normalized
// path allows invalidation by matching against canonical edit paths without
// parsing cache keys.
func (a *App) extractPathArg(name, argsJSON string) string {
	var m map[string]interface{}
	if json.Unmarshal([]byte(argsJSON), &m) != nil {
		return ""
	}
	p, ok := m["path"].(string)
	if !ok || p == "" {
		return ""
	}
	return a.normPath(p)
}

// invalidateCachedPath removes all ToolCache entries whose normalized path
// matches the given canonical path, OR whose normalized path is an ancestor
// directory of the canonical path. Called after a successful edit-category
// tool call so the child re-reads updated content instead of getting a
// stale "already called" dedup hit. Invalidates ALL cached tools for the
// path — not just read_file — because search_files, list_dir, find_files,
// etc. are equally stale after a file mutation. The ancestor check catches
// directory-scoped tools (search_files{path:"."}, list_dir{path:"."}) whose
// entry.path is the workspace root, not the edited file. No-op when
// ToolCache is nil (parent, or subagent without dedup). Turn-goroutine only.
func (a *App) invalidateCachedPath(canonical string) {
	if a.ToolCache == nil || canonical == "" {
		return
	}
	normalized := a.normPath(canonical)
	for key, entry := range a.ToolCache {
		if entry == nil {
			continue
		}
		// Exact match: the entry's path is the edited file.
		if entry.path == normalized {
			delete(a.ToolCache, key)
			continue
		}
		// Ancestor match: the entry's path is a parent directory of the
		// edited file (e.g. search_files{path:"."} has entry.path="/work",
		// editing "/work/a.go" should invalidate it).
		if entry.path != "" && isPathAncestor(entry.path, normalized) {
			delete(a.ToolCache, key)
		}
	}
}

// isPathAncestor reports whether ancestor is a directory ancestor of path
// (e.g. "/work" is an ancestor of "/work/a.go"). Both must be cleaned paths.
func isPathAncestor(ancestor, path string) bool {
	if ancestor == "" || path == "" {
		return false
	}
	// Ensure ancestor doesn't have trailing slash (normPath already cleans,
	// but belt-and-suspenders).
	ancestor = strings.TrimSuffix(ancestor, "/")
	return strings.HasPrefix(path, ancestor+"/")
}

// recordFileChanged appends a canonical path to the filesChanged recorder when
// the App has one (edit-tier subagents). No-op for the parent and discovery-tier
// children (filesChanged is nil). Called after a successful edit-category tool call.
// Also invalidates all ToolCache entries for the edited path so the child
// re-reads updated content instead of getting a stale "already called" hit.
func (a *App) recordFileChanged(canonical string) {
	a.invalidateCachedPath(canonical)
	a.noteSkillFileWritten(canonical)
	if a.filesChanged != nil {
		a.filesChanged.record(canonical)
	}
}

// recordFileRead appends a path to the fileReads recorder for the subagent's
// per-file read ledger. Called from ExecuteToolCall for read_file,
// read_file_full, and search_files (with a path). No-op for the parent
// (fileReads is nil). The caller passes the CANONICAL path (see
// canonicalReadPath); the ledger canonicalizes the listed set the same way.
func (a *App) recordFileRead(path string) {
	if a.fileReads != nil {
		a.fileReads.record(path)
	}
}

// captureFileOriginal snapshots the pre-edit state of a file for restore.
// Called by edit tool handlers BEFORE the mutation — copy-on-first-write:
// only the first capture for a path is stored. No-op for the parent and
// discovery-tier children (filesChanged is nil).
func (a *App) captureFileOriginal(ctx context.Context, canonical string) {
	// Checkpoint capture (parent agent only). Copies the pre-mutation file
	// state into the current turn's checkpoint for /rewind. This runs BEFORE
	// the subagent check below so the parent's checkpoint is populated even
	// when filesChanged is nil (parent doesn't track file changes, but
	// checkpoints do).
	a.captureForCheckpoint(ctx, canonical)

	if a.filesChanged == nil {
		return
	}
	// Try to read the current (pre-edit) content.
	content, err := a.Exec.ReadFile(ctx, canonical)
	if err != nil {
		// File doesn't exist or can't be read — record as non-existent.
		a.filesChanged.captureOriginal(canonical, false, "")
		return
	}
	a.filesChanged.captureOriginal(canonical, true, content)
}

// recordExternalAction appends one MCP tool call to the externalActions recorder
// when the App has one (tools-tier subagents). No-op for the parent and
// discovery/edit-tier children (externalActions is nil). Called after an MCP
// tool call completes, whether success or error.
func (a *App) recordExternalAction(server, tool, status string) {
	if a.externalActions != nil {
		a.externalActions.record(server, tool, status)
	}
}

// buildSubagentTools assembles the toolset for a tools-tier subagent: discovery
// tools (the shared prefix for cache stability) + web search + LSP + filtered
// MCP tools (only servers in the SubagentMCPServers allowlist). Never includes
// run_shell, dispatch_subagent, run_background, kill_process, open_url, or
// mashura__* — those stay parent-only. Called only when capability == "tools".
// Group order is preserved (discovery → search → LSP → browser → MCP); MCP
// tools are sorted by name within the MCP group.
func (a *App) buildSubagentTools() []proxy.Tool {
	cwd := a.Exec.Cwd()
	t := wtools.DiscoveryTools(cwd)
	// Web search — only if the parent has it configured.
	if a.Cfg.SearXngURL != "" {
		t = append(t, wtools.SearxngTools()...)
	}

	// LSP — only if the parent has it enabled.
	if a.Cfg.LSPEnabled {
		t = append(t, lsp.LSPTools(cwd)...)
	}
	// Browser — only if the parent has it enabled.
	if a.Cfg.BrowserEnabled {
		t = append(t, browser.BrowserTools()...)
	}
	// MCP — only servers in the allowlist. OpenAIToolsForServers already
	// sorts by name within the MCP group.
	if a.MCP != nil && len(a.Cfg.SubagentMCPServers) > 0 {
		allowed := make(map[string]bool, len(a.Cfg.SubagentMCPServers))
		for _, s := range a.Cfg.SubagentMCPServers {
			allowed[s] = true
		}
		t = append(t, a.MCP.OpenAIToolsForServers(allowed)...)
	}
	return t
}

// subagentToolNames returns the tool name list for the sidebar display.
// Returns nil for discovery and edit tiers (the TUI hardcodes those lists);
// returns the actual tool names for the "tools" tier (which is dynamic —
// depends on MCP server config, LSP, search).
func (a *App) subagentToolNames(capability string) []string {
	if capability != wtools.CapabilityTools {
		return nil
	}
	tools := a.buildSubagentTools()
	names := make([]string, 0, len(tools))
	for _, t := range tools {
		names = append(names, t.Function.Name)
	}
	return names
}

func (a *App) handleToolCall(ctx context.Context, tc proxy.ToolCall) toolResult {
	name := tc.Function.Name
	// Context pruning defense: "prev" must never reach tool execution.
	// It was stripped after Stream when the assistant message was
	// appended, but a defensive strip here guarantees it never reaches
	// hooks, validation, or execution even for calls that bypass that
	// path (e.g. tests, parallel subagent blocks).
	if prev := stripPrevFromToolCall(&tc); prev != "" {
		_ = prev // rating already bound via the pre-append strip
	}

	// Context modules: unwrap call_tool at the top of handleToolCall so
	// every gate (dedup, hooks, ToolStartMsg, trace, cache invalidation,
	// CapOrStub, result-json) sees the inner tool name, not "call_tool".
	// The wire pairing (tool_call_id, tool_calls) uses the original tc.ID,
	// so the provider sees "call_tool" on the wire — but every internal
	// gate, trace, and accounting record uses the inner name. The
	// loaded-module gate itself lives in callToolGate (executeToolCall),
	// so this unwrap and the direct ExecuteToolCall path agree; the
	// captureToolTrace/recordRecentTrace calls below run for the unwrap
	// errors so the trace sees the same failures the old code produced.
	// A "call_tool" passed directly to ExecuteToolCall is unwrapped by
	// callToolGate too, so a nested call_tool can never recurse.
	if name == "call_tool" && a.Modules != nil {
		tc2, gateErr := a.callToolGate(tc)
		if gateErr != nil {
			a.captureToolTrace(tc, *gateErr)
			a.recordRecentTrace(tc, *gateErr)
			return *gateErr
		}
		tc = tc2
		name = tc.Function.Name
	}

	// Dedup (follow-up): ToolCache serves a repeat refusal only for an explicit
	// allowlist of state-free local-file reads. Non-allowlisted tools never
	// enter this branch, even if an old cache entry happens to match (an
	// entry should not exist for them after this change).
	// The key is recorded AFTER execution so declined or transiently-failed reads
	// can be retried — recording before would permanently poison them.
	var cacheKey string
	if a.ToolCache != nil && dedupToolAllowed(name) {
		cacheKey = a.toolDedupKey(name, tc.Function.Arguments)
		if entry, hit := a.ToolCache[cacheKey]; hit {
			// Build a recovery-aware dedup message. If the original result
			// spilled to disk, point the child at the spill path so it can
			// read_file the content instead of re-executing the tool.
			// Fall back to the generic message when no spill path is
			// available (small uncapped results, RawTools, spill failure).
			msg := fmt.Sprintf("[already called %s with equivalent arguments — do not repeat it: use what you have, try a different path/pattern, or produce your final answer.]", name)
			if entry != nil && entry.spillPath != "" {
				msg = fmt.Sprintf("[already called %s with equivalent arguments — do not repeat it. The original result was spilled to: %s — use read_file to recover it if needed, otherwise use what you have.]", name, entry.spillPath)
			}
			result := errResult(msg)
			result.dedupRefusal = true
			// Record a trace entry for the repeat so the struggle detector
			// can see the identical read run twice with no progress.
			a.captureToolTrace(tc, result)
			a.recordRecentTrace(tc, result)
			return result
		}
	}

	// Emit a tool-start event so the TUI can show what's running. Fires after the
	// dedup check (skipped dedup calls don't start anything) and before dispatch.
	// Parallel subagent blocks bypass handleToolCall — they emit SubagentStartMsg
	// directly, so this covers the sequential non-subagent path only.
	a.sendEvent(ToolStartMsg{
		ToolCallID: tc.ID,
		Name:       name,
		Command:    toolPrimaryArg(tc),
	})

	// Pre-tool hooks: if any hook returns non-zero, block the tool.
	// Hooks sit under the permission ladder — they fire after the ToolStart
	// event but before ExecuteToolCall. A blocked tool returns the hook's
	// block message as its result, so the model can read and react.
	if a.Hooks != nil {
		cwd := ""
		if a.Exec != nil {
			cwd = a.Exec.Cwd()
		}
		hr := a.Hooks.RunPreToolHooks(ctx, name, tc.Function.Arguments, cwd)
		if hr.blocked {
			result := errResult("[blocked by hook: " + hr.blockMsg + "]")
			a.captureToolTrace(tc, result)
			a.recordRecentTrace(tc, result)
			return result
		}
	}

	result := a.ExecuteToolCall(ctx, tc)

	// Post-tool hooks: run after execution, output injected into result.
	// Cannot block. Runs only on successful execution (not on declined
	// or errored tools) — a formatter hook should only format files that
	// were actually written.
	if a.Hooks != nil && result.ok {
		cwd := ""
		if a.Exec != nil {
			cwd = a.Exec.Cwd()
		}
		hr := a.Hooks.RunPostToolHooks(ctx, name, tc.Function.Arguments, cwd)
		if hr.output != "" {
			// Append hook output to the tool result so the model sees it.
			result.text += "\n[hook output: " + hr.output + "]"
		}
	}

	// Capture tool-call evidence for the IMPLEMENT step trace and the rolling
	// cross-turn buffer. Called with the pre-cap result so evidence reflects
	// actual output size.
	a.captureToolTrace(tc, result)
	a.recordRecentTrace(tc, result)

	if cacheKey != "" && result.ok {
		// Extract the normalized path from the cache key for edit invalidation.
		// toolDedupKey stores path as a normalized absolute path in the JSON;
		// extractPathArg pulls it back out. Empty for tools with no path arg.
		a.ToolCache[cacheKey] = &toolDedupEntry{
			path: a.extractPathArg(name, tc.Function.Arguments),
		}
	}
	// State-change invalidation. State-changing tools clear the whole cache
	// after execution, whether the call succeeded or failed. A successful
	// mutation is not supposed to clear before a later read anyway: the
	// executing call must not have been dedup-blocked (it is not allowlisted),
	// and a later read of the same path must execute to see the new state.
	if clearsToolCache(name) {
		a.clearToolCache()
	}
	return result
}

// captureToolTrace appends a trace entry to WorkflowStepTrace when an IMPLEMENT
// step is in progress. No-op outside IMPLEMENT turns.
func (a *App) captureToolTrace(tc proxy.ToolCall, result toolResult) {
	if a.Workflow == nil || a.Workflow.Phase != workflow.WFImplement {
		return
	}
	a.WorkflowStepTrace = append(a.WorkflowStepTrace, MakeTraceEntry(tc, result))
}

// traceScrubber redacts known secret patterns from tool trace entries before
// they are distilled into FirstLine/LastLine/ErrorTail. This prevents
// recognized secrets (API keys, PEM blocks, JWTs, bearer tokens, connection
// strings) in tool output from reaching external counsel providers via
// mashuraDebugTraces.
//
// The scrubber is stateless after construction (patterns are compiled once)
// and safe for concurrent use. LevelStandard covers high-confidence secret
// patterns without false-positiving on legitimate code/diagnostics. The
// scrubber intentionally prefers false negatives over false positives — it
// will not catch arbitrary secrets (e.g. generic env var values like
// MY_SERVICE_KEY=abc123), only recognized prefix-based patterns. See
// internal/scrub/scrub.go for the full pattern list and limitations (e.g.
// truncated PEM bodies may remain if the header was cut by upstream output
// truncation).
var traceScrubber = scrub.New(scrub.LevelStandard)

// isReadOnlyExplorationTool reports whether a built-in tool name is a pure
// read-only exploration/inspection tool. Used to tag ToolTraceEntry.ReadOnly
// so read-only exploration alone never trips the struggle detector or starts
// an automatic Mashūra round.
func isReadOnlyExplorationTool(name string) bool {
	switch name {
	case "read_file", "read_file_full", "list_dir", "search_files", "find_files",
		"git_status", "git_diff", "git_log", "git_show", "git_blame",
		"lsp_definition", "lsp_references", "lsp_hover", "lsp_symbols",
		"list_skills", "load_skill", "skill_search", "skill_history", "check_skill_template",
		"memory_get", "memory_search", "memory_list",
		"staging_get", "staging_list", "staging_get_many",
		"check_pending", "read_process_log", "math_eval":
		return true
	}
	return false
}

func MakeTraceEntry(tc proxy.ToolCall, result toolResult) ToolTraceEntry {
	e := ToolTraceEntry{
		Abbrev:    toolAbbrev(tc.Function.Name),
		OutputLen: len(result.text),
		ExitErr:   !result.ok,
		ReadOnly:  isReadOnlyExplorationTool(tc.Function.Name),

		DedupRefusal: result.dedupRefusal,
	}
	// Extract the primary identifier (command or path).
	switch tc.Function.Name {
	case "run_shell":
		var a struct {
			Command string `json:"command"`
		}
		if json.Unmarshal([]byte(tc.Function.Arguments), &a) == nil {
			e.Command = a.Command
		}
	case "read_file":
		// Include offset/limit when present so paginated reads of two
		// different slices of the same file do not collapse to identical
		// trace identities.
		var a struct {
			Path   string `json:"path"`
			Offset int    `json:"offset"`
			Limit  int    `json:"limit"`
		}
		if json.Unmarshal([]byte(tc.Function.Arguments), &a) == nil {
			e.Command = a.Path
			switch {
			case a.Path != "" && a.Offset > 0 && a.Limit > 0:
				e.Command = fmt.Sprintf("%s:%d+%d", a.Path, a.Offset, a.Limit)
			case a.Path != "" && a.Offset > 0:
				e.Command = fmt.Sprintf("%s:%d", a.Path, a.Offset)
			case a.Path != "" && a.Limit > 0:
				e.Command = fmt.Sprintf("%s+%d", a.Path, a.Limit)
			}
		}
	case "lsp_definition", "lsp_references", "lsp_hover":
		var a struct {
			Path   string `json:"path"`
			Line   int    `json:"line"`
			Symbol string `json:"symbol"`
		}
		if json.Unmarshal([]byte(tc.Function.Arguments), &a) == nil {
			e.Command = a.Path
			if a.Path != "" && a.Line > 0 {
				e.Command = fmt.Sprintf("%s:%d", a.Path, a.Line)
			}
			if a.Symbol != "" {
				if e.Command != "" {
					e.Command += " " + a.Symbol
				} else {
					e.Command = a.Symbol
				}
			}
		}
	case "git_diff", "git_log", "git_show", "git_blame":
		var a struct {
			Path string `json:"path"`
			Rev  string `json:"rev"`
		}
		if json.Unmarshal([]byte(tc.Function.Arguments), &a) == nil {
			switch {
			case a.Rev != "" && a.Path != "":
				e.Command = a.Rev + " " + a.Path
			case a.Rev != "":
				e.Command = a.Rev
			default:
				e.Command = a.Path
			}
		}
	case "move_file":
		var a struct {
			Src string `json:"src"`
			Dst string `json:"dst"`
		}
		if json.Unmarshal([]byte(tc.Function.Arguments), &a) == nil {
			switch {
			case a.Src != "" && a.Dst != "":
				e.Command = a.Src + " → " + a.Dst
			case a.Src != "":
				e.Command = a.Src
			case a.Dst != "":
				e.Command = a.Dst
			}
		}
	case "search_files", "find_files":
		// Identity must be (pattern, path), not path alone: two searches of the
		// same directory with different patterns are distinct work, but the
		// struggle detector keys on Command equality and would otherwise read
		// them as a no-progress re-run.
		var a struct {
			Path    string `json:"path"`
			Pattern string `json:"pattern"`
		}
		if json.Unmarshal([]byte(tc.Function.Arguments), &a) == nil {
			switch {
			case a.Pattern != "" && a.Path != "":
				e.Command = a.Pattern + " @ " + a.Path
			case a.Pattern != "":
				e.Command = a.Pattern
			default:
				e.Command = a.Path
			}
		}
	default:
		var a struct {
			Path    string `json:"path"`
			Pattern string `json:"pattern"`
		}
		if json.Unmarshal([]byte(tc.Function.Arguments), &a) == nil {
			e.Command = a.Path
			if e.Command == "" {
				e.Command = a.Pattern
			}
		}
	}
	// Populate edit region metadata for edit_file and write_file.
	switch tc.Function.Name {
	case "write_file", "write_binary_file":
		e.IsFullWrite = true
	case "edit_file":
		var ea struct {
			Path      string `json:"path"`
			OldString string `json:"old_string"`
			NewString string `json:"new_string"`
			StartLine int    `json:"start_line"`
			EndLine   int    `json:"end_line"`
		}
		if json.Unmarshal([]byte(tc.Function.Arguments), &ea) == nil && ea.Path != "" {
			e.Command = ea.Path
			if ea.StartLine > 0 {
				e.StartLine = ea.StartLine
				e.EndLine = ea.EndLine
				if e.EndLine < e.StartLine {
					e.EndLine = e.StartLine
				}
			} else if result.editStartLine > 0 {
				e.StartLine = result.editStartLine
				e.EndLine = result.editEndLine
				if e.EndLine < e.StartLine {
					e.EndLine = e.StartLine
				}
			}
		}
	}
	// Scrub known secret patterns from the Command (e.g. a shell command may
	// contain an embedded API key or bearer token) and from the tool output
	// before line selection/truncation. Scrubbing before truncation is critical:
	// truncating a PEM header while retaining the body would defeat the pattern.
	// OutputLen is already set from the raw (pre-scrub) result.text above.
	e.Command = traceScrubber.Scrub(e.Command)
	scrubbedText := traceScrubber.Scrub(result.text)
	// Extract first output line and a tail of output lines.
	lines := strings.Split(strings.TrimSpace(scrubbedText), "\n")
	for _, l := range lines {
		if l = strings.TrimSpace(l); l != "" {
			e.FirstLine = Truncate(l, 80)
			break
		}
	}
	// run_shell: capture last 4 non-empty distinct lines so benchmark ns/op rows,
	// test summary lines, and error tails all appear in the evidence.
	// Other tools: one last line is sufficient.
	if tc.Function.Name == "run_shell" {
		var tail []string
		for i := len(lines) - 1; i >= 0; i-- {
			l := strings.TrimSpace(lines[i])
			if l == "" || l == e.FirstLine {
				continue
			}
			tail = append(tail, Truncate(l, 80))
			if len(tail) == 4 {
				break
			}
		}
		// tail is newest-first; reverse to chronological order.
		for i, j := 0, len(tail)-1; i < j; i, j = i+1, j-1 {
			tail[i], tail[j] = tail[j], tail[i]
		}
		e.LastLine = strings.Join(tail, "\n")
	} else {
		for i := len(lines) - 1; i >= 0; i-- {
			if l := strings.TrimSpace(lines[i]); l != "" && l != e.FirstLine {
				e.LastLine = Truncate(l, 80)
				break
			}
		}
	}
	// On failure, keep a generous tail for mashura__debug — the last ~15 non-empty
	// lines, each truncated, so a diagnosis sees more than the 4-line step-log cap.
	if e.ExitErr {
		var tail []string
		for i := len(lines) - 1; i >= 0 && len(tail) < 15; i-- {
			if l := strings.TrimSpace(lines[i]); l != "" {
				tail = append(tail, Truncate(l, 120))
			}
		}
		for i, j := 0, len(tail)-1; i < j; i, j = i+1, j-1 {
			tail[i], tail[j] = tail[j], tail[i]
		}
		e.ErrorTail = strings.Join(tail, "\n")
	}
	return e
}

// mashuraRecentTraceCap bounds the rolling tool-trace buffer used by
// mashura__debug and the struggle detector.
const mashuraRecentTraceCap = 24

// recordRecentTrace appends a trace entry to the rolling buffer (all tools, all
// phases), trimming to the most recent mashuraRecentTraceCap entries.
func (a *App) recordRecentTrace(tc proxy.ToolCall, result toolResult) {
	// Don't record mashura calls themselves — they are not part of the work the
	// model is debugging, and counting them would pollute the struggle signal.
	if wtools.IsMashuraTool(tc.Function.Name) {
		return
	}
	if a.counselCooldownTraces > 0 {
		a.counselCooldownTraces--
	}
	a.recentTraces = append(a.recentTraces, MakeTraceEntry(tc, result))
	if n := len(a.recentTraces); n > mashuraRecentTraceCap {
		a.recentTraces = a.recentTraces[n-mashuraRecentTraceCap:]
	}
}

func toolAbbrev(name string) string {
	switch name {
	case "run_shell":
		return "shell"
	case "read_file":
		return "read"
	case "read_file_full":
		return "rfull"
	case "write_file":
		return "write"
	case "write_binary_file":
		return "wbin"
	case "edit_file":
		return "edit"
	case "find_files":
		return "find"
	case "search_files":
		return "search"
	case "list_dir":
		return "list"
	case "delete_file":
		return "delete"
	case "move_file":
		return "move"
	case "dispatch_subagent":
		return "subagent"
	case "dispatch_subagents":
		return "subagents"
	case "apply_skill_template":
		return "tapply"
	case "capture_skill_template":
		return "tcapture"
	case "check_skill_template":
		return "tcheck"
	default:
		if len([]rune(name)) > 8 {
			return string([]rune(name)[:8])
		}
		return name
	}
}

func FormatTraceEntry(e ToolTraceEntry) string {
	status := "ok"
	if e.ExitErr {
		status = "EXIT≠0" // EXIT≠0
	}
	cmd := e.Command
	if len([]rune(cmd)) > 60 {
		cmd = string([]rune(cmd)[:57]) + "…"
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "[ev] %s %s %s", e.Abbrev, status, compactBytes(e.OutputLen))
	if cmd != "" {
		fmt.Fprintf(&sb, " %q", cmd)
	}
	// Show output digest only when it adds information (not for path-echoing tools).
	if e.FirstLine != "" && e.FirstLine != cmd && e.FirstLine != e.Command {
		fmt.Fprintf(&sb, " → %q", e.FirstLine)
	}
	if e.LastLine != "" {
		fmt.Fprintf(&sb, " … %q", e.LastLine)
	}
	return sb.String()
}

func compactBytes(n int) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%dB", n)
	case n < 1024*1024:
		return fmt.Sprintf("%dKB", n/1024)
	default:
		return fmt.Sprintf("%dMB", n/(1024*1024))
	}
}

// formatStepEvidence formats the per-step tool trace into a block of [ev] lines
// capped at ~1 KB. When there are too many entries the middle is summarised so
// the most important entries — the first (context) and last (most recent result) —
// are preserved.
func FormatStepEvidence(trace []ToolTraceEntry) string {
	if len(trace) == 0 {
		return ""
	}
	const maxBytes = 1000

	lines := make([]string, len(trace))
	for i, e := range trace {
		lines[i] = FormatTraceEntry(e)
	}

	// Fast path: everything fits.
	full := strings.Join(lines, "\n")
	if len(full) <= maxBytes {
		return full
	}

	// Over budget: keep first 2 + last 4 entries, summarise the gap.
	const keepFront = 2
	const keepBack = 4
	if len(lines) > keepFront+keepBack {
		dropped := len(lines) - keepFront - keepBack
		kept := make([]string, 0, keepFront+1+keepBack)
		kept = append(kept, lines[:keepFront]...)
		kept = append(kept, fmt.Sprintf("[ev] … %d entries omitted …", dropped))
		kept = append(kept, lines[len(lines)-keepBack:]...)
		return strings.Join(kept, "\n")
	}

	// Very verbose individual lines: hard-cap with a trailing note.
	var sb strings.Builder
	for i, l := range lines {
		if sb.Len()+len(l)+1 > maxBytes {
			fmt.Fprintf(&sb, "\n[ev] … %d entries omitted", len(lines)-i)
			break
		}
		if i > 0 {
			sb.WriteByte('\n')
		}
		sb.WriteString(l)
	}
	return sb.String()
}

// wfPhaseBlock returns a tool-error string when the current workflow phase
// prohibits the requested tool call, or "" if the call is allowed.
//
// Enforcement rules (in evaluation order):
//  1. ALL phases: write_file to plan.md is always rejected — the scaffold is
//     written once by Wakil; only targeted edit_file changes are permitted.
//  2. GATHER/PLAN/REVIEW/PRESENT: write_file and edit_file to paths outside
//     .wakil/ are rejected; run_background is rejected unconditionally.
func (a *App) wfPhaseBlock(toolName, argsJSON string) string {
	wf := a.Workflow
	if wf == nil {
		return ""
	}

	// Rule 1: write_file to plan.md is rejected in every workflow phase.
	// The scaffold is created once by Wakil; the model must use edit_file for
	// any subsequent modifications so the section structure is preserved.
	if toolName == "write_file" && wf.PlanPath != "" {
		var args struct {
			Path string `json:"path"`
		}
		if json.Unmarshal([]byte(argsJSON), &args) == nil && workflow.IsPlanFilePath(args.Path, wf.PlanPath) {
			return "workflow: write_file on plan.md is not permitted — " +
				"use edit_file for targeted changes to preserve the workflow structure"
		}
	}

	// Rule 2: pre-IMPLEMENT writes and background processes.
	const writeRejected = ": implementation writes are not permitted before plan approval; finish this phase and emit %%PHASE_DONE%%"
	if workflow.IsPreImplementPhase(wf.Phase) {
		switch toolName {
		case "write_file", "write_binary_file", "edit_file":
			var args struct {
				Path string `json:"path"`
			}
			if json.Unmarshal([]byte(argsJSON), &args) == nil && args.Path != "" && !workflow.IsWakilPath(args.Path) {
				return "workflow phase " + wf.PhaseName() + writeRejected
			}
		case "run_background", "apply_skill_template", "write", "revise":
			return "workflow phase " + wf.PhaseName() + writeRejected
		}
	}

	return ""
}

// ExecuteToolCall dispatches a tool call to the appropriate handler method.
// Each tool case is implemented as a separate *App method in tool_handlers.go
// (or the original file for pre-existing handlers like handleEditFile,
// handleMashura, handleStaging*, handleMemory*). This function runs the shared
// pre-dispatch gate (workflow phase enforcement), then routes to the handler.
//
// Returns toolResult (WP-6.8): the typed boundary replaces the former string
// protocol. Handlers still return string and are wrapped via stringToToolResult
// at this dispatch boundary. Callers classify success/failure via result.ok,
// never by prefix-sniffing "ERROR:".
func (a *App) ExecuteToolCall(ctx context.Context, tc proxy.ToolCall) toolResult {
	res := a.executeToolCall(ctx, tc)
	// Per-file read ledger (children only; the recorder is nil for the parent):
	// record a read only when the tool call SUCCEEDED, under the canonical path
	// the executor resolves it to — so a denied/not-found read does not count
	// and `./a.go` / `a.go` / `/abs/a.go` are one file.
	if a.fileReads != nil && res.ok {
		switch tc.Function.Name {
		case "read_file", "read_file_full", "search_files":
			var args struct {
				Path string `json:"path"`
			}
			if json.Unmarshal([]byte(tc.Function.Arguments), &args) == nil && args.Path != "" {
				a.recordFileRead(a.canonicalReadPath(ctx, args.Path))
			}
		}
	}
	return res
}

// canonicalReadPath resolves p to the executor's canonical absolute path
// (ConfinePath), falling back to filepath.Clean when it cannot be resolved.
func (a *App) canonicalReadPath(ctx context.Context, p string) string {
	if a.Exec != nil {
		if c, err := a.Exec.ConfinePath(ctx, p); err == nil && c != "" {
			return filepath.Clean(c)
		}
	}
	return filepath.Clean(p)
}

// callToolGate validates a call_tool (or bare module-tool) call against the
// registry. It returns ("", nil) when the call may proceed, or the toolResult
// error to return instead. It is the ONE loaded-module gate: it lives here so
// every caller of ExecuteToolCall — the live model loop through
// handleToolCall, subagents, tests, embedders — is checked identically, and
// a module tool can never be dispatched without its module being loaded.
// When Modules is nil (switch off, subagents), it is a no-op.
func (a *App) callToolGate(tc proxy.ToolCall) (proxy.ToolCall, *toolResult) {
	if a.Modules == nil {
		return tc, nil
	}
	if tc.Function.Name != "call_tool" {
		// A bare module tool name (not through call_tool): if it belongs to
		// a module, the module must be loaded — otherwise the model is
		// guessing at a schema it was never handed.
		if modName := a.Modules.ToolModule(tc.Function.Name); modName != "" {
			if a.Modules.IsDisconnected(modName) {
				r := errResult(fmt.Sprintf("ERROR: tool %q belongs to module %q, whose MCP server is not connected", tc.Function.Name, modName))
				return tc, &r
			}
			if !a.Modules.IsLoaded(modName) {
				r := errResult(fmt.Sprintf("ERROR: tool %q belongs to module %q, which is not loaded. Call load_module(%q) first.", tc.Function.Name, modName, modName))
				return tc, &r
			}
		}
		return tc, nil
	}
	var ctArgs struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &ctArgs); err != nil {
		r := errResult(fmt.Sprintf("ERROR: could not parse call_tool arguments: %v", err))
		return tc, &r
	}
	// Guard 1: no nesting.
	if ctArgs.Name == "call_tool" || ctArgs.Name == "load_module" {
		r := errResult(fmt.Sprintf("ERROR: call_tool must not wrap %q — call it directly", ctArgs.Name))
		return tc, &r
	}
	// Guard 2: core tools are already in the array.
	if a.isCoreTool(ctArgs.Name) {
		r := errResult(fmt.Sprintf("ERROR: tool %q is a core tool already in the tool array — call it directly, not through call_tool", ctArgs.Name))
		return tc, &r
	}
	// Guard 3: the tool must belong to a loaded module.
	modName := a.Modules.ToolModule(ctArgs.Name)
	if modName == "" {
		r := errResult(fmt.Sprintf("ERROR: tool %q is not in any module. Available modules: %s", ctArgs.Name, strings.Join(a.Modules.ModuleNames(), ", ")))
		return tc, &r
	}
	if a.Modules.IsDisconnected(modName) {
		r := errResult(fmt.Sprintf("ERROR: tool %q belongs to module %q, whose MCP server is not connected", ctArgs.Name, modName))
		return tc, &r
	}
	if !a.Modules.IsLoaded(modName) {
		r := errResult(fmt.Sprintf("ERROR: tool %q belongs to module %q, which is not loaded. Call load_module(%q) first.", ctArgs.Name, modName, modName))
		return tc, &r
	}
	// Rewrite tc with the inner tool name and arguments. The ID stays the
	// same for provider wire pairing.
	return proxy.ToolCall{
		ID:       tc.ID,
		Type:     tc.Type,
		Function: proxy.FunctionCall{Name: ctArgs.Name, Arguments: ctArgs.Arguments},
	}, nil
}

// executeToolCall is the dispatch switch behind ExecuteToolCall.
func (a *App) executeToolCall(ctx context.Context, tc proxy.ToolCall) toolResult {
	// Context modules: the loaded-module gate + call_tool unwrap live HERE,
	// the single dispatch. handleToolCall (the live model path) also unwraps
	// at the top so dedup/hooks/trace see the inner name — but the gate is
	// enforced here, so a direct ExecuteToolCall on an unloaded module tool
	// is rejected identically.
	tc2, gateErr := a.callToolGate(tc)
	if gateErr != nil {
		return *gateErr
	}
	tc = tc2
	name := tc.Function.Name

	if paths, mutation := writerManagedMutation(name, tc.Function.Arguments); mutation {
		s := &a.parallelWriters
		s.mutation.Lock()
		defer s.mutation.Unlock()
		if msg := a.writerMutationConflict(ctx, paths); msg != "" {
			return errResult(msg)
		}
	}

	// Hard dispatch allowlist (e.g. writer child): reject any tool not
	// explicitly allowed even if the model hallucinates its name.
	if a.AllowedTools != nil && !a.AllowedTools[name] {
		return errResult(fmt.Sprintf("ERROR: tool %q is not available to this role", name))
	}

	// Writer role active on main: block direct file-writing tools (including
	// via call_tool / edit-extras / apply_skill_template) and direct main to
	// write/revise instead.
	if a.writerActive() && mainHiddenWhenWriterOn[name] &&
		!(name == "edit_file" && a.Cfg.EffectiveWriterDirectEditMaxLines() > 0) {
		if name == "edit_file" {
			return errResult("ERROR: direct edits are disabled while the writer role is active (roles.writer.direct_edit_max_lines=0) — use write(spec, files, checks) or revise(notes)")
		}
		return errResult(fmt.Sprintf("ERROR: %s is disabled while the writer role is active — use write(spec, files, checks) or revise(notes)", name))
	}

	// Phase enforcement: reject tool calls that violate the workflow write-containment
	// invariant. The error is a regular tool result so the model reads it and can
	// self-correct within the same turn.
	if a.Workflow != nil {
		if msg := a.wfPhaseBlock(name, tc.Function.Arguments); msg != "" {
			return errResult(msg)
		}
	}

	switch name {
	case "finalize_goal":
		return a.handleFinalizeGoal(tc)
	case "run_shell":
		// run_shell carries the command text so the classifier can catch
		// a compound command ending in an echo of $? whose last line
		// prints a non-zero value (masked exit code) — see maskedExitEcho.
		cmd := ""
		var shellArgs struct {
			Command string `json:"command"`
		}
		if err := json.Unmarshal([]byte(tc.Function.Arguments), &shellArgs); err == nil {
			cmd = shellArgs.Command
		}
		return stringToToolResultFor("run_shell", cmd, a.handleRunShell(ctx, tc))
	case "open_url":
		return stringToToolResult(a.handleOpenURL(ctx, tc))
	case "read_file":
		return stringToToolResult(a.handleReadFile(ctx, tc))
	case "read_raw":
		return stringToToolResult(a.handleReadRaw(tc))
	case "read_with_reader":
		return stringToToolResult(a.handleReadWithReader(ctx, tc))
	case "google_search", "google_maps", "google_url_context":
		return stringToToolResult(a.handleGoogleToolRole(ctx, tc))
	case "write":
		return stringToToolResult(a.handleWrite(ctx, tc))
	case "revise":
		return stringToToolResult(a.handleRevise(ctx, tc))
	case "read_file_full":
		return stringToToolResult(a.handleReadFileFull(ctx, tc))
	case "list_dir":
		return stringToToolResult(a.handleListDir(ctx, tc))
	case "math_eval":
		return stringToToolResult(a.handleMathEval(ctx, tc))
	case "find_files":
		return stringToToolResult(a.handleFindFiles(ctx, tc))
	case "search_files":
		return stringToToolResult(a.handleSearchFiles(ctx, tc))
	case "write_file":
		return stringToToolResult(a.handleWriteFile(ctx, tc))
	case "write_binary_file":
		return stringToToolResult(a.handleWriteBinaryFile(ctx, tc))
	case "edit_file":
		return a.handleEditFileResult(ctx, tc)
	case "delete_file":
		return stringToToolResult(a.handleDeleteFile(ctx, tc))
	case "move_file":
		return stringToToolResult(a.handleMoveFile(ctx, tc))
	case "searxng_search":
		return stringToToolResult(a.handleSearxngSearch(ctx, tc))
	case "searxng_url_read":
		return stringToToolResult(a.handleSearxngURLRead(ctx, tc))
	case "google_fetch_url":
		return stringToToolResult("ERROR: the Google search tools were removed in 0.8.3")
	case "run_background":
		return stringToToolResult(a.handleRunBackground(ctx, tc))
	case "check_pending":
		return stringToToolResult(a.handleCheckPending(tc))
	case "wait_for_completion":
		return stringToToolResult(a.handleWaitForCompletion())
	case "collapse_context":
		return stringToToolResult(a.handleCollapseContext(tc))
	case "context_mark":
		return stringToToolResult(a.handleContextMark(ctx, tc))
	case "kill_process":
		return stringToToolResult(a.handleKillProcess(ctx, tc))
	case "read_process_log":
		return stringToToolResult(a.handleReadProcessLog(ctx, tc))
	case "git_status":
		return stringToToolResult(a.handleGitStatus(ctx, tc))
	case "git_diff":
		return stringToToolResult(a.handleGitDiff(ctx, tc))
	case "git_log":
		return stringToToolResult(a.handleGitLog(ctx, tc))
	case "git_show":
		return stringToToolResult(a.handleGitShow(ctx, tc))
	case "git_blame":
		return stringToToolResult(a.handleGitBlame(ctx, tc))
	case "dispatch_subagent":
		return stringToToolResult(a.handleDispatchSubagent(ctx, tc))
	case "dispatch_subagents":
		return stringToToolResult(a.handleDispatchSubagents(ctx, tc))
	// The mashura__* counsel family routes through one handler: the model
	// supplies intent, Wakil deterministically assembles the briefing. Each
	// is gated through the normal confirm flow (auto-approved in /auto mode
	// with a visible ⚡ auto note).
	case "mashura__review", "mashura__debug", "mashura__decide", "mashura__check":
		return stringToToolResult(a.handleMashura(ctx, name, tc))
	// LSP code-intelligence tools (read-only, no confirmation needed).
	case "lsp_definition", "lsp_references", "lsp_hover", "lsp_symbols":
		return stringToToolResult(a.handleLSPReadOnly(ctx, tc))
	// Browser tools (read-only/interactive, no confirmation needed — run
	// inside the sandbox browser, cannot write to filesystem or exec).
	case "browser_navigate", "browser_screenshot", "browser_viewport",
		"browser_click", "browser_eval", "browser_text", "browser_html",
		"browser_reduced_motion":
		return stringToToolResult(a.handleBrowserTool(ctx, tc))
	// Staging tools (ungated by design — the gate lives at promotion).
	case "staging_put":
		return stringToToolResult(a.handleStagingPut(ctx, tc))
	case "staging_get":
		return stringToToolResult(a.handleStagingGet(ctx, tc))
	case "staging_delete":
		return stringToToolResult(a.handleStagingDelete(ctx, tc))
	case "staging_list":
		return stringToToolResult(a.handleStagingList(ctx, tc))
	case "staging_get_many":
		return stringToToolResult(a.handleStagingGetMany(ctx, tc))
	// Memory tools (tier-gating at dispatch time via a.IsSubagent).
	case "memory_put":
		return stringToToolResult(a.handleMemoryPut(ctx, tc))
	case "memory_promote":
		return stringToToolResult(a.handleMemoryPromote(ctx, tc))
	case "memory_reject":
		return stringToToolResult(a.handleMemoryReject(ctx, tc))
	case "memory_get":
		return stringToToolResult(a.handleMemoryGet(ctx, tc))
	case "memory_search":
		return stringToToolResult(a.handleMemorySearch(ctx, tc))
	case "memory_list":
		return stringToToolResult(a.handleMemoryList(ctx, tc))
	case "memory_forget":
		return stringToToolResult(a.handleMemoryForget(ctx, tc))
	case "memory_promote_from_staging":
		return stringToToolResult(a.handleMemoryPromoteFromStaging(ctx, tc))
		// Skill tools (global store). Read tools ungated; write tools are
	// main-agent-only (a.IsSubagent checked inside the handler, before Confirm).
	case "list_skills":
		return stringToToolResult(a.handleListSkills(ctx, tc))
	case "load_skill":
		return stringToToolResult(a.handleLoadSkill(ctx, tc))
	case "skill_search":
		return stringToToolResult(a.handleSkillSearch(ctx, tc))
	case "skill_history":
		return stringToToolResult(a.handleSkillHistory(ctx, tc))
	case "save_skill":
		return stringToToolResult(a.handleSaveSkill(ctx, tc))
	case "update_skill":
		return stringToToolResult(a.handleUpdateSkill(ctx, tc))
	case "forget_skill":
		return stringToToolResult(a.handleForgetSkill(ctx, tc))
	case "apply_skill_template":
		return stringToToolResult(a.handleApplySkillTemplate(ctx, tc))
	case "capture_skill_template":
		return stringToToolResult(a.handleCaptureSkillTemplate(ctx, tc))
	case "check_skill_template":
		return stringToToolResult(a.handleCheckSkillTemplate(ctx, tc))
	case "load_module":
		return stringToToolResult(a.handleLoadModule(ctx, tc))
	default:
		return stringToToolResult(a.handleMCPTool(ctx, tc))
	}
}

// stopAllBackgroundProcs sends SIGTERM to all live background process groups and
// waits for them to exit, with a 2-second grace period ceiling before returning.
// Called on shutdown. In docker mode the container removal (Close) will kill
// everything anyway; this is primarily meaningful for direct mode.
func (a *App) StopAllBackgroundProcs() {
	a.bgMu.RLock()
	empty := len(a.bgProcs) == 0
	a.bgMu.RUnlock()
	if empty {
		a.removeFinishedBgLogs()
		return
	}
	// Copy entries under lock, then operate outside lock to avoid
	// holding the lock during KillPgid/IsProcessAlive/wait.
	a.bgMu.Lock()
	entries := make([]*bgEntry, 0, len(a.bgProcs))
	for _, entry := range a.bgProcs {
		// shutdown kills are intentional — disarm detached-job
		// notifications so reapers don't enqueue pings during teardown.
		entry.notifyOnExit = false
		entries = append(entries, entry)
	}
	a.bgMu.Unlock()

	bg := context.Background()
	type liveProc struct {
		entry *bgEntry
		done  chan struct{}
	}
	var live []liveProc
	var detachedLive []*bgEntry
	for _, entry := range entries {
		if entry.generation != a.Exec.Generation() {
			continue
		}
		if entry.detachedExec != nil {
			// Detached: signal via exec-signal, never a pgid probe.
			// Newline teardown semantics are unchanged (the session is
			// stopped by the backend lifecycle after this).
			if de, ok := a.Exec.(exec.DetachedExecer); ok {
				running, _, err := de.DetachedStatus(bg, entry.detachedExec.ExecID, entry.detachedExec.Incarnation)
				if err == nil && running {
					_ = de.DetachedSignal(bg, entry.detachedExec.ExecID, entry.detachedExec.Incarnation, "TERM")
					live = append(live, liveProc{entry: entry, done: entry.done})
				}
			} else {
				detachedLive = append(detachedLive, entry)
			}
			continue
		}
		if a.Exec.IsProcessGroupAlive(bg, entry.pgid) {
			_ = a.Exec.KillPgid(bg, entry.pgid, 15) // SIGTERM
			live = append(live, liveProc{entry: entry, done: entry.done})
		}
	}
	_ = detachedLive
	if len(live) > 0 {
		// Wait for all processes to exit, with a 2s ceiling. If the timeout
		// expires, SIGKILL the remaining processes.
		deadline := time.After(2 * time.Second)
		timedOut := false
		for _, p := range live {
			if p.done == nil {
				continue // no reaper (test-constructed entry) — skip wait
			}
			select {
			case <-p.done:
				// process exited cleanly
			case <-deadline:
				timedOut = true
			}
			if timedOut {
				break // stop waiting once the deadline has passed
			}
		}
		if timedOut {
			// Force-kill any processes that are still alive.
			for _, p := range live {
				if p.entry.detachedExec != nil {
					if de, ok := a.Exec.(exec.DetachedExecer); ok {
						running, _, err := de.DetachedStatus(bg, p.entry.detachedExec.ExecID, p.entry.detachedExec.Incarnation)
						if err == nil && running {
							_ = de.DetachedSignal(bg, p.entry.detachedExec.ExecID, p.entry.detachedExec.Incarnation, "KILL")
						}
					}
					continue
				}
				if a.Exec.IsProcessGroupAlive(bg, p.entry.pgid) {
					_ = a.Exec.KillPgid(bg, p.entry.pgid, 9) // SIGKILL
				}
			}
		}
	}
	// Clean up the per-session bg log directory.
	if a.bgLogDir != "" {
		os.RemoveAll(a.bgLogDir)
		a.bgLogDir = ""
	}
	// Release async slots for any notify_on_exit=true jobs. The reaper won't
	// publish (notifyOnExit was cleared above), so we must release the slots
	// explicitly to avoid a permanent asyncActive leak.
	for _, entry := range entries {
		if entry.asyncOp != nil {
			a.cancelBgAsyncOp(entry.asyncOp, entry.id, "stopped (shutdown)")
		}
		// T7: guarantee matching AsyncJobDoneMsg for every job that started a tab
		a.bgMu.Lock()
		tabStarted := entry.tabStarted
		tabDoneSent := entry.tabDoneSent
		a.bgMu.Unlock()
		if tabStarted && !tabDoneSent {
			a.announceShellDone(entry.id, entry, "stopped (shutdown)", "stopped (shutdown)")
		}
	}
	// Advance background session generation and reset active procs (J8).
	a.bgMu.Lock()
	a.stopLiveTailSupervisionLocked()
	a.bgSessionGen++
	a.bgProcs = make(map[string]*bgEntry)
	a.bgReservedSlots = 0
	a.bgMu.Unlock()

	// Retained logs of finished jobs are removed with the session.
	a.removeFinishedBgLogs()
}

// renderFilesChanged appends the mechanical files_changed list (ground truth) to
// the subagent result string. When the model's self-reported list disagrees with
// the mechanical record, both are rendered with the discrepancy noted — the
// mechanical list is ground truth, the model's list is a claim.
func renderFilesChanged(modelClaim, mechanical []string) string {
	var b strings.Builder
	b.WriteString("\n[files_changed (mechanical)]")
	for _, p := range mechanical {
		b.WriteString("\n  " + p)
	}
	// Check for discrepancy: model claims a file not in the mechanical record,
	// or the mechanical record has files the model didn't claim.
	mechSet := make(map[string]bool, len(mechanical))
	for _, p := range mechanical {
		mechSet[p] = true
	}
	claimSet := make(map[string]bool, len(modelClaim))
	for _, p := range modelClaim {
		claimSet[p] = true
	}
	var extra []string // model claimed but not mechanically recorded
	for _, p := range modelClaim {
		if !mechSet[p] {
			extra = append(extra, p)
		}
	}
	var missing []string // mechanically recorded but model didn't claim
	for _, p := range mechanical {
		if !claimSet[p] {
			missing = append(missing, p)
		}
	}
	if len(extra) > 0 || len(missing) > 0 {
		b.WriteString("\n[discrepancy: model self-report differs from mechanical record]")
		if len(extra) > 0 {
			b.WriteString("\n  model claimed (not mechanically confirmed):")
			for _, p := range extra {
				b.WriteString("\n  + " + p)
			}
		}
		if len(missing) > 0 {
			b.WriteString("\n  mechanical record (model did not report):")
			for _, p := range missing {
				b.WriteString("\n  - " + p)
			}
		}
	}
	return b.String()
}

func formatResult(out string, err error) string {
	out = strings.TrimRight(out, "\n")
	if err != nil {
		if out == "" {
			return "ERROR: " + err.Error()
		}
		// Put ERROR: at the start so stringToToolResult's HasPrefix check
		// catches it without misclassifying legitimate output containing
		// ERROR: lines.
		return "ERROR: " + err.Error() + "\n" + out
	}
	if out == "" {
		return "(no output)"
	}
	return out
}

// hostCacheReadResult reads a wakil toolcache spill file directly from the
// host filesystem (see wtools.IsToolCacheHostPath / ReadHostCacheFileBounded) and
// applies the same size-guard and binary-sniff checks the executor-backed
// read_file/read_file_full paths apply, so a spilled artifact is held to the
// same guarantees as a normal workspace file. Returns (content, "") on
// success, or ("", errorResult) when the read should be refused/failed —
// callers pass errorResult straight back as the tool result.
//
// sizeLimit > 0: pre-read size guard refuses files over the limit (with
// adviceSuffix guidance) before loading. sizeLimit <= 0: the guard is skipped
// (caller requested a window) but the load itself is still HARD-CAPPED at
// hardCap bytes (H4: bounded host-side allocation regardless of file size).
// Truncation is NOT signalled in the content — callers that need to surface
// it should compare loaded length to the cap they passed. adviceSuffix is
// appended to the size-guard error message so read_file and read_file_full
// keep their existing distinct wording.
func hostCacheReadResult(path string, sizeLimit, hardCap int64, kind, adviceSuffix string) (content, errorResult string) {
	if sizeLimit > 0 {
		if fileSize, serr := wtools.StatHostCacheFile(path); serr == nil && fileSize > sizeLimit {
			return "", fmt.Sprintf(
				"ERROR: file is %.2f MB, exceeds %s limit of %.2f MB — %s",
				float64(fileSize)/(1<<20), kind, float64(sizeLimit)/(1<<20), adviceSuffix)
		}
	}
	cap := hardCap
	if cap <= 0 {
		cap = sizeLimit
	}
	if cap <= 0 {
		cap = 1 << 20
	}
	out, truncated, err := wtools.ReadHostCacheFileBounded(path, cap)
	if err != nil {
		// A classified toolcache path whose file is absent under the
		// root surfaces Go's (*os.Root).Stat PathError verbatim
		// ("statat <rel>: no such file or directory") — an internal
		// op name the model cannot act on. Render an actionable "no
		// file at this exact path" sentence instead, and gate it on
		// ENOENT only so escape, permission and I/O failures keep
		// their precise text. (The sentence keeps the "ERROR:"
		// prefix formatResult/stringToToolResult rely on.)
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Sprintf("ERROR: no file at this exact path in the tool cache — %s. Check the path was copied verbatim from the tool result marker or collapse note; if it was, read_file the archive index at %s to find the file's current path (one line per archived result: kind, path, label).", path, requestedChatIndexPath(path))
		}
		return "", formatResult(out, err)
	}
	if strings.ContainsRune(out, 0) {
		return "", fmt.Sprintf("ERROR: binary file, %.2f MB — not readable as text.", float64(len(out))/(1<<20))
	}
	// H4: the truncation note is appended by the CALLER after formatting
	// (windowing could otherwise slice it off or number it as content), so
	// truncated content is returned with the flag, not an embedded note.
	_ = truncated
	return out, ""
}

// requestedChatIndexPath returns the archive-index path for the chat the
// REQUESTED path lives in (its first segment under the toolcache root),
// so a missing child-dir path points at the child's index. Falls back to
// "" when the path is not a toolcache path (hostCacheReadResult is only
// reached for classified paths, so this is defence in depth).
func requestedChatIndexPath(path string) string {
	root := wtools.ToolCacheRoot()
	if root == "" {
		return ""
	}
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return ""
	}
	chatSeg := strings.SplitN(filepath.ToSlash(rel), "/", 3)[0]
	if chatSeg == "" {
		return ""
	}
	return filepath.Join(root, chatSeg, wtools.ArchiveIndexName)
}

// formatFileView renders file content with cat -n style line numbers, optionally
// restricted to a line range. offset is 1-based; limit caps the line count from
// offset. When a range is applied a "[lines a-b of N]" header is prepended so the
// model knows it is seeing a partial view.
func formatFileView(content string, offset, limit int) string {
	lines := strings.Split(content, "\n")
	// A trailing newline yields a final empty element; drop it so the line count
	// matches what an editor would show.
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	total := len(lines)
	if total == 0 {
		return "(empty file)"
	}
	start := 0
	if offset > 0 {
		start = offset - 1
	}
	if start >= total {
		return fmt.Sprintf("(offset %d is past end of file — file has %d lines)", offset, total)
	}
	end := total
	if limit > 0 && start+limit < end {
		end = start + limit
	}
	var b strings.Builder
	if start > 0 || end < total {
		fmt.Fprintf(&b, "[lines %d-%d of %d]\n", start+1, end, total)
	}
	for i := start; i < end; i++ {
		fmt.Fprintf(&b, "%6d\t%s\n", i+1, lines[i])
	}
	return strings.TrimRight(b.String(), "\n")
}

// handleEditFile applies an exact-substring replacement to a file, gated behind a
// confirmation that shows a -/+ diff preview. old_string must be present (and
// unique unless replace_all) or a corrective error is returned for the model.
func (a *App) handleEditFile(ctx context.Context, tc proxy.ToolCall) string {
	return a.handleEditFileResult(ctx, tc).text
}

// lineSpanExtra returns the number of additional lines beyond the start line
// covered by s, ignoring a trailing newline so an edit ending in '\n' does not
// spuriously claim the following untouched line.
func lineSpanExtra(s string) int {
	if s == "" {
		return 0
	}
	if strings.HasSuffix(s, "\n") {
		return strings.Count(s[:len(s)-1], "\n")
	}
	return strings.Count(s, "\n")
}

func (a *App) handleEditFileResult(ctx context.Context, tc proxy.ToolCall) toolResult {
	var args struct {
		Path       string `json:"path"`
		OldString  string `json:"old_string"`
		NewString  string `json:"new_string"`
		ReplaceAll bool   `json:"replace_all"`
	}
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		return stringToToolResult(fmt.Sprintf("ERROR: could not parse arguments: %v", err))
	}
	if args.Path == "" || args.OldString == "" {
		return stringToToolResult("ERROR: path and old_string are required")
	}
	if args.OldString == args.NewString {
		return stringToToolResult("ERROR: old_string and new_string are identical — nothing to change")
	}
	// Confine the path to the workspace (P0-3: path confinement).
	canonical, err := a.Exec.ConfinePath(ctx, args.Path)
	if err != nil {
		return stringToToolResult("ERROR: " + err.Error())
	}
	cur, err := a.Exec.ReadFile(ctx, canonical)
	if err != nil {
		return stringToToolResult("ERROR: could not read " + args.Path + ": " + err.Error())
	}
	// In uniform CRLF or uniform LF files, normalize both oldString and newString
	// to the file's line-ending convention before counting and replacing.
	if isUniformCRLF(cur) {
		args.OldString = toCRLF(args.OldString)
		args.NewString = toCRLF(args.NewString)
	} else if isUniformLF(cur) {
		args.OldString = toLF(args.OldString)
		args.NewString = toLF(args.NewString)
	}
	count := strings.Count(cur, args.OldString)

	if count == 0 {
		hint := ""
		if a.readerSchemaAdvertised() {
			hint = " If you used a reader digest, use read_raw with its reference to fetch exact text before retrying."
		}
		lineNum, contextSnippet := findNearestContextHint(cur, args.OldString)
		if contextSnippet != "" {
			return stringToToolResult(fmt.Sprintf("ERROR: old_string not found in %s — read the file and copy the exact text (including whitespace, without the line-number prefix).%s Nearest match around line %d:\n%s", args.Path, hint, lineNum, contextSnippet))
		}
		return stringToToolResult(fmt.Sprintf("ERROR: old_string not found in %s — read the file and copy the exact text (including whitespace, without the line-number prefix).%s", args.Path, hint))
	}
	if count > 1 && !args.ReplaceAll {
		locs := findOccurrenceStartLines(cur, args.OldString)
		locStr := formatOccurrenceLines(locs, count)
		if locStr != "" {
			locStr = " (" + locStr + ")"
		}
		return stringToToolResult(fmt.Sprintf("ERROR: old_string appears %d times in %s%s — add surrounding context to make it unique, or set replace_all=true.", count, args.Path, locStr))
	}
	// Direct-edit gate (Block 4): while the writer role is on, main may
	// edit directly using edit_file. When direct_edit_max_lines == 0, direct
	// edits are strictly disabled. When > 0 (default 20), direct edits
	// succeed with soft threshold guidance.
	writerActive := a.writerActive()
	var softNote string
	if writerActive {
		limit := a.Cfg.EffectiveWriterDirectEditMaxLines()
		if limit <= 0 {
			return stringToToolResult("ERROR: direct edits are disabled while the writer role is active (roles.writer.direct_edit_max_lines=0) — use write(spec, files, checks)")
		}
		changed := editChangedLines(args.OldString, args.NewString)
		if args.ReplaceAll {
			changed *= count
		}
		if changed > limit {
			softNote = fmt.Sprintf(" (note: edit changed %d lines, exceeding soft threshold of %d; consider write(...) for larger structural changes)", changed, limit)
		}
	}

	// Compute the conservative 1-based affected line span (covering the larger of
	// the old and new extents) for single-match edits. Multi-match replace_all
	// edits are left at 0 rather than fabricating a bounding box across distant
	// occurrences.
	var editStart, editEnd int
	if count == 1 {
		if idx := strings.Index(cur, args.OldString); idx >= 0 {
			editStart = 1 + strings.Count(cur[:idx], "\n")
			extra := lineSpanExtra(args.OldString)
			if newExtra := lineSpanExtra(args.NewString); newExtra > extra {
				extra = newExtra
			}
			editEnd = editStart + extra
		}
	}

	var updated string
	if args.ReplaceAll {
		updated = strings.ReplaceAll(cur, args.OldString, args.NewString)
	} else {
		updated = strings.Replace(cur, args.OldString, args.NewString, 1)
	}

	if !a.Confirm("edit_file", "Apply edit?", editDiffPreview(args.Path, args.OldString, args.NewString, count, args.ReplaceAll, a.Exec.Describe()), false) {
		return stringToToolResult("[declined by user]")
	}
	// Snapshot pre-edit state for restore (copy-on-first-write, edit-tier only).
	// The file content hasn't been mutated yet (WriteFile is below), so this
	// captures the pre-edit state correctly.
	a.captureFileOriginal(ctx, canonical)
	out, err := a.Exec.WriteFile(ctx, canonical, updated)
	if err != nil {
		return stringToToolResult(formatResult(out, err))
	}
	// LSP file-sync: notify gopls of the change (didChange).
	if a.LSP != nil {
		a.LSP.NotifyChange(ctx, canonical)
	}
	a.recordFileChanged(canonical)
	if writerActive {
		a.stateMu.Lock()
		a.directEdits++
		a.stateMu.Unlock()
	}
	n := 1
	if args.ReplaceAll {
		n = count
	}
	res := stringToToolResult(fmt.Sprintf("edited %s — %d replacement(s)%s", args.Path, n, softNote))
	res.editStartLine = editStart
	res.editEndLine = editEnd
	return res
}

// toCRLF converts newlines in s to \r\n idempotently.
func toCRLF(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\n", "\r\n")
}

// toLF converts newlines in s to \n.
func toLF(s string) string {
	return strings.ReplaceAll(s, "\r\n", "\n")
}

// isUniformCRLF returns true if the content contains \r\n and no bare \n.
func isUniformCRLF(s string) bool {
	return strings.Contains(s, "\r\n") && !strings.Contains(strings.ReplaceAll(s, "\r\n", ""), "\n")
}

// isUniformLF returns true if the content contains \n and no \r\n.
func isUniformLF(s string) bool {
	return strings.Contains(s, "\n") && !strings.Contains(s, "\r\n")
}

// findOccurrenceStartLines returns the 1-based start line numbers of up to the first 8 occurrences of sub in s.
func findOccurrenceStartLines(s, sub string) []int {
	if sub == "" {
		return nil
	}
	const maxMatches = 8
	var lines []int
	offset := 0
	lastMatch := 0
	lineNum := 1
	for len(lines) < maxMatches {
		idx := strings.Index(s[offset:], sub)
		if idx < 0 {
			break
		}
		matchPos := offset + idx
		lineNum += strings.Count(s[lastMatch:matchPos], "\n")
		lines = append(lines, lineNum)
		lastMatch = matchPos
		offset = matchPos + len(sub)
	}
	return lines
}

// formatOccurrenceLines formats up to 8 line numbers into "at lines 42, 108" or "at lines 42, 108, … +K more".
func formatOccurrenceLines(lines []int, totalCount int) string {
	if len(lines) == 0 {
		return ""
	}
	var parts []string
	for _, l := range lines {
		parts = append(parts, strconv.Itoa(l))
	}
	res := "at lines " + strings.Join(parts, ", ")
	if totalCount > len(lines) {
		res += fmt.Sprintf(", … +%d more", totalCount-len(lines))
	}
	return res
}

// findNearestContextHint finds the best non-trivial anchor line in oldString and
// returns a compact numbered context window (±3 lines, capped to <= 600 bytes) around that locus in cur.
func findNearestContextHint(cur, oldString string) (int, string) {
	if cur == "" || oldString == "" {
		return 0, ""
	}
	var candidates []string
	for _, line := range strings.Split(oldString, "\n") {
		trimmed := strings.TrimSpace(line)
		if len([]rune(trimmed)) >= 6 {
			candidates = append(candidates, trimmed)
		}
	}
	if len(candidates) == 0 {
		return 0, ""
	}

	curLines := strings.Split(cur, "\n")
	totalLines := len(curLines)

	// Single pass over curLines to index line counts and positions
	counts := make(map[string]int)
	lastLine := make(map[string]int)
	for i, cl := range curLines {
		t := strings.TrimSpace(cl)
		if len([]rune(t)) >= 6 {
			counts[t]++
			lastLine[t] = i + 1 // 1-based
		}
	}

	bestLine := 0
	for _, cand := range candidates {
		if counts[cand] == 1 {
			bestLine = lastLine[cand]
			break
		}
	}
	if bestLine == 0 {
		return 0, ""
	}

	const maxWindowBytes = 600
	const truncNotice = "   ...\t[window truncated]\n"

	// Guarantee the anchor line itself fits
	anchorText := strings.TrimRight(curLines[bestLine-1], "\r")
	anchorRunes := []rune(anchorText)
	if len(anchorRunes) > 120 {
		anchorText = string(anchorRunes[:119]) + "…"
	}

	start := bestLine
	end := bestLine
	for i := 0; i < 3; i++ {
		if start > 1 {
			start--
		}
		if end < totalLines {
			end++
		}
	}

	var sb strings.Builder
	for i := start; i <= end; i++ {
		lineText := strings.TrimRight(curLines[i-1], "\r")
		runes := []rune(lineText)
		if len(runes) > 120 {
			lineText = string(runes[:119]) + "…"
		}
		formatted := fmt.Sprintf("%6d\t%s\n", i, lineText)
		if sb.Len()+len(formatted)+len(truncNotice) > maxWindowBytes {
			if i <= bestLine {
				sb.Reset()
				avail := maxWindowBytes - len(fmt.Sprintf("%6d\t", bestLine)) - len(truncNotice) - 2
				if avail > 0 && len(anchorRunes) > avail {
					anchorText = string(anchorRunes[:avail]) + "…"
				}
				sb.WriteString(fmt.Sprintf("%6d\t%s\n", bestLine, anchorText))
			}
			sb.WriteString(truncNotice)
			break
		}
		sb.WriteString(formatted)
	}

	return bestLine, strings.TrimRight(sb.String(), "\n")
}

// editDiffPreview renders the confirm-gate detail for edit_file as a compact
// -/+ hunk (each side truncated so a huge replacement can't flood the prompt).
func editDiffPreview(path, oldS, newS string, count int, all bool, execDesc string) string {
	trunc := func(s string) string {
		if len(s) > 400 {
			return s[:400] + "…"
		}
		return s
	}
	scope := "1 occurrence"
	if all {
		scope = fmt.Sprintf("all %d occurrences", count)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "edit_file %s (%s) in %s\n", path, scope, execDesc)
	for _, ln := range strings.Split(trunc(oldS), "\n") {
		b.WriteString("- " + ln + "\n")
	}
	for _, ln := range strings.Split(trunc(newS), "\n") {
		b.WriteString("+ " + ln + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// toolLine renders a single-line summary of a tool call and its result, e.g.
//
//	· read_file main.go → 412 lines · 9.8KB
//	· run_shell tail -n200 app.log → 200 lines · 14.1KB
//	· run_shell pwd → /root
//
// The full result is still recorded in the transcript for the model; this only
// governs what the user sees, so large outputs (file reads, log tails, command
// output) collapse to one line instead of flooding the conversation.
func toolLine(tc proxy.ToolCall, result toolResult) string {
	head := tc.Function.Name
	if arg := toolPrimaryArg(tc); arg != "" {
		head += " " + arg
	}
	return "· " + head + " → " + resultSummary(result)
}

// toolPrimaryArg pulls the most meaningful argument from a tool call (the file
// path, shell command, search query, …) for the summary line, flattened to a
// single line and truncated.
func toolPrimaryArg(tc proxy.ToolCall) string {
	var m map[string]interface{}
	if json.Unmarshal([]byte(tc.Function.Arguments), &m) != nil {
		return ""
	}
	for _, k := range []string{"path", "command", "query", "url", "pattern", "file", "src", "spec", "notes", "summary"} {
		if v, ok := m[k].(string); ok && v != "" {
			return Truncate(strings.Join(strings.Fields(v), " "), 50)
		}
	}
	return ""
}

// resultSummary digests a tool result for the one-line view: a short single-line
// result is shown verbatim; anything larger collapses to a line/size count.
// Declines and errors are flagged rather than dumped.
func resultSummary(result toolResult) string {
	r := strings.TrimRight(result.text, "\n")
	switch {
	case r == "[declined by user]":
		return "declined"
	case r == "" || r == "(no output)":
		return "ok"
	case !result.ok && !strings.Contains(r, "\n"):
		// Single-line error: strip the "ERROR:" prefix and show the message.
		// A !ok single-line result is always "ERROR: …" (stringToToolResult
		// guarantees it), so the prefix is always present.
		return "✗ " + Truncate(firstLine(strings.TrimSpace(r[len("ERROR:"):])), 60)
	}
	lines := strings.Count(r, "\n") + 1
	if lines == 1 && len([]rune(r)) <= 60 {
		return r // short scalar result — the value is more useful than a count
	}
	unit := "lines"
	if lines == 1 {
		unit = "line"
	}
	summary := fmt.Sprintf("%d %s · %s", lines, unit, humanBytes(len(result.text)))
	if !result.ok {
		summary += " ✗"
	}
	return summary
}

// toolResultStatus classifies a tool result for event consumers: the TUI
// colors failures in the tool-activity display; the projection stamps it on
// the durable ToolCallCompleted event. Declines carry ok=false with the
// "[declined by user]" marker text (stringToToolResult's convention), so the
// distinction from errors needs the text check here — the one sanctioned
// prefix inspection outside stringToToolResult, kept next to its sibling
// classifiers.
func toolResultStatus(result toolResult) string {
	switch {
	case !result.ok && strings.HasPrefix(strings.TrimSpace(result.text), "[declined by user]"):
		return "declined"
	case !result.ok:
		return "error"
	default:
		return "ok"
	}
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return s
}

func humanBytes(n int) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%dB", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1fKB", float64(n)/1024)
	default:
		return fmt.Sprintf("%.1fMB", float64(n)/(1024*1024))
	}
}

func toolLineDeltas(tc proxy.ToolCall, result toolResult) (int, int) {
	if !result.ok {
		return 0, 0
	}
	switch tc.Function.Name {
	case "edit_file":
		var args struct {
			OldString string `json:"old_string"`
			NewString string `json:"new_string"`
		}
		if json.Unmarshal([]byte(tc.Function.Arguments), &args) != nil {
			return 0, 0
		}
		occurrences := 1
		if idx := strings.Index(result.text, " — "); idx >= 0 {
			rem := result.text[idx+len(" — "):]
			if end := strings.Index(rem, " replacement(s)"); end >= 0 {
				if n, err := strconv.Atoi(rem[:end]); err == nil && n > 0 {
					occurrences = n
				}
			}
		}
		added := countLines(args.NewString) * occurrences
		removed := countLines(args.OldString) * occurrences
		return added, removed

	case "write_file":
		var args struct {
			Content string `json:"content"`
		}
		if json.Unmarshal([]byte(tc.Function.Arguments), &args) != nil {
			return 0, 0
		}
		return countLines(args.Content), 0

	case "write", "revise":
		return parseDiffStat(result.text)
	}
	return 0, 0
}

func countLines(s string) int {
	if s == "" {
		return 0
	}
	return strings.Count(s, "\n") + 1
}

func parseDiffStat(diffText string) (int, int) {
	var added, removed int
	lines := strings.Split(diffText, "\n")
	for _, l := range lines {
		if strings.HasPrefix(l, "+++") || strings.HasPrefix(l, "---") {
			continue
		}
		if strings.HasPrefix(l, "+") {
			added++
		} else if strings.HasPrefix(l, "-") {
			removed++
		}
	}
	return added, removed
}

func toolErrorSnippet(result toolResult) string {
	if result.ok {
		return ""
	}
	raw := strings.TrimSpace(result.text)
	raw = strings.TrimPrefix(raw, "ERROR:")
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[declined by user]" {
		return raw
	}
	lines := strings.Split(raw, "\n")
	if len(lines) > 6 {
		lines = lines[len(lines)-6:]
	}
	snip := strings.Join(lines, "\n")
	runes := []rune(snip)
	if len(runes) > 512 {
		snip = string(runes[len(runes)-512:])
	}
	return snip
}
