// Package sessionhost is the P0 in-memory session host (, plan §2
// deliverable 3). It implements the three service interfaces from
// internal/core — SessionService, EventReader, SessionReader — over an
// in-memory EventAppender/EventLog.
//
// The core design decisions, all taken from docs/archive/design/wakil-foundation.md and
// the Mashura-gated plan:
//
//   - One executor goroutine per session with a bounded input queue (§5.1). All
//     inputs are serialized through it — there is no locking inside a turn.
//   - SubmitInput is genuinely non-blocking (§3.4, plan D1): it enqueues and
//     returns a TurnAck immediately. Everything after that — TurnStarted,
//     TurnCompleted, SessionError, SessionClosed — is delivered as events, never
//     as this method's return value.
//   - The executor goroutine is the single commit→notify AND state-transition
//     point. requestClose/Interrupt only set flags and cancel; every durable
//     event (including SessionClosed) is emitted by the executor. This keeps the
//     single-producer invariant for the in-memory log true by construction.
//   - Interrupt/CloseSession cancel the turn through an internal context and
//     emit TurnCompleted{cancelled} / SessionClosed — never a silent abort
//     (§5.5).
//   - Turn finalization is one lock-protected linearization point (finishTurn):
//     the decision "natural completion vs interrupt vs close vs backend error"
//     is resolved atomically under session.mu, so a close or interrupt racing a
//     turn's return can never be lost (§5.5, §5.6).
//   - Crash recovery is a stub (§5.7): RecoverRunning re-creates caller-supplied
//     sessions (that a prior incarnation left in `running`) in `error` state and
//     appends a SessionError{daemon_restart} event. There is no durable store in
//     P0, so the list of "was running" sessions comes from the caller; P1 reads
//     it from SQLite.

// Known P0 seams (documented, not hidden):
//
//   - An acked-but-never-run input is ALWAYS observable: it is either executed
//     (TurnStarted → TurnCompleted) or explicitly abandoned with a durable
//     TurnCompleted{outcome:"cancelled"} carrying its turn_id (on session error
//     or close). TurnAck guarantees acceptance, not execution (see core.TurnAck);
//     abandonment is never silent.
//   - A slow subscriber is disconnected with ErrSubscriptionGap once it falls
//     behind on durable events — the executor is never blocked, and durable
//     events are never silently lost (exit gate #6). Ephemeral events may be
//     dropped silently (D2). Replay (the segment before live delivery) is NOT
//     bounded: it is staged in sequence order and drained by Next, so a history
//     larger than the live buffer is never lost.
//   - Commit→notify is synchronous on the executor goroutine (each committed
//     event is delivered before the next is produced). Offloading to a per-
//     session fan-out goroutine to shrink turn latency is a P1 refinement.
//   - Session state and the durable event log are not transactionally atomic
//     with each other in P0 (separate locks). Residual windows (e.g. observing
//     state=closed before the SessionClosed event is observable via ListEvents)
//     are a P1 concern — the plan's D3 makes append+last_seq one SQLite
//     transaction there. SessionSnapshot already derives LastSeq from the events
//     it returns, so its own bundle is internally consistent.
//   - ReadAction is accepted and carried into TurnInput, but its semantics
//     (relaxed approval gates) are not enforced: read-only turn handling lands
//     with the agent integration.
package sessionhost

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/treeol/wakil/internal/core"
	"github.com/treeol/wakil/internal/core/event"
	"github.com/treeol/wakil/internal/core/id"
)

// Compile-time proof that Host satisfies every service interface.
var (
	_ core.SessionService = (*Host)(nil)
	_ core.EventReader    = (*Host)(nil)
	_ core.SessionReader  = (*Host)(nil)
)

// Sentinel errors specific to the host (not part of the core contract surface).
var (
	// ErrHostClosed is returned by CreateSession/RecoverRunning after Close.
	ErrHostClosed = errors.New("sessionhost: host closed")
	// ErrSubscriptionGap is returned by EventSubscription.Next when a live
	// subscription fell behind on durable events and was disconnected. The
	// caller must resubscribe from its last durable cursor (LastSeq of a
	// SessionSnapshot, or ListEvents).
	ErrSubscriptionGap = errors.New("sessionhost: subscription lagged; resubscribe from saved cursor")
	// ErrEmitterClosed is returned by Emitter.Emit once the turn's emitter has
	// been fenced at finalization. A durable event that would otherwise land
	// after its turn's TurnCompleted is rejected instead (terminal ordering).
	ErrEmitterClosed = errors.New("sessionhost: emitter closed")
	// ErrInternal classifies a turn error as an INTERNAL (adapter/host
	// infrastructure) failure rather than a backend failure. finishTurn tests
	// errors.Is(turnErr, ErrInternal) to mark the SessionError reason
	// "internal_error" vs "backend_failure". Adapters wrap this sentinel for
	// faults that are not the model/backend's doing (emit/store failures,
	// wiring misuse). ErrEmitFailed wraps it.
	ErrInternal = errors.New("sessionhost: internal error")
	// ErrEmitFailed wraps any failure to durably append a turn-emitted event.
	// It distinguishes an infrastructure/adapter failure from a backend failure
	// in finishTurn: a turn returning it parks the session in `error` with
	// SessionError{reason:"internal_error"}, not {reason:"backend_failure"}. It
	// also wraps ErrInternal, so callers test with errors.Is(err, ErrEmitFailed)
	// (specific) or errors.Is(err, ErrInternal) (general) — never ==.
	ErrEmitFailed = fmt.Errorf("%w: durable emit failed", ErrInternal)
	// ErrBackendFatal classifies a turn error as a fatal, non-retryable request
	// error (e.g. a 4xx) rather than a transient backend failure. The wiring
	// adapter wraps proxy-level fatal errors with this sentinel so the host can
	// distinguish "retryable backend failure" (SessionError{reason:
	// "backend_failure"}) from "request rejected" (SessionError{reason:
	// "request_error"}) WITHOUT importing the proxy package (D12 — sessionhost
	// stays agent/proxy-free). A driver then maps request_error to an exit-3
	// ("error") outcome and backend_failure to the retryable exit-4 outcome.
	ErrBackendFatal = errors.New("sessionhost: fatal backend request error")
	// ErrTokenLimit classifies a turn error as a turn that ran out of the
	// model's token budget even after the agent layer's one continuation. The
	// wiring adapter wraps the agent's TokenLimitError with this sentinel so
	// the host emits SessionError{reason:"token_limit"} (never
	// "backend_failure"): a headless driver maps it to its own exit code and
	// outcome instead of treating it as a retryable backend failure.
	ErrTokenLimit = errors.New("sessionhost: token limit")
)

// TurnFunc executes one turn for a session and returns the produced message
// text. It is the seam where, in later chunks, the real agent loop is plugged
// in: chunks 5–7 replace this flat callback with the Executor that emits tool-
// call/approval/subagent events and the message projection.
//
// The ctx is cancelled by Interrupt and CloseSession; a TurnFunc must return
// promptly once ctx is done. Returning a non-nil error while ctx is NOT
// cancelled signals a backend failure and moves the session to `error`
// (SessionError{backend_failure}); returning an error while ctx IS cancelled
// is treated as cancellation; returning an error that wraps ErrEmitFailed moves
// the session to `error` with SessionError{internal_error} (an emit/store
// failure is not a backend failure).
type TurnFunc func(ctx context.Context, input TurnInput) (string, error)

// TurnInput is what the executor hands to a TurnFunc for one turn.
type TurnInput struct {
	SessionID  event.SessionID
	TurnID     event.TurnID
	TurnIndex  uint64
	Text       string
	ReadAction bool
	// UserID is the submitter principal of the turn (identity from day one,
	// D4). It is the correct resolver/requester for turn-emitted audit fields
	// (e.g. ApprovalResolved.Resolver) rather than a hardcoded embedded
	// principal. It is the caller's user even for a re-driven errored session.
	UserID event.UserID
	// Emit is the turn-scoped event publisher. It is non-nil for turns run by
	// an executor; nil only in plain lifecycle tests that never call it. See
	// Emitter.
	Emit Emitter
	// SessionEmit is the session-scoped event publisher (7b2 D24). Unlike the
	// turn-scoped Emit, it remains legal after the turn completes and is
	// fenced only at session close. Detached work (async jobs, side questions)
	// and post-turn signals (tok_rate, learn_nudge, workflow transitions) use
	// this surface. The adapter wires app.EventSink/app.OnTokRate to it.
	// Nil only in lifecycle-only tests.
	SessionEmit SessionEmitter
	// ParkApproval is the async-approval hook (7b2 D25). The adapter's
	// confirmer calls it to park the session in awaiting_approval and block
	// the turn goroutine until a decision arrives (or ctx is cancelled). Nil
	// for lifecycle-only tests and the headless sync path (which uses the
	// inline resolver, not async parking).
	ParkApproval ApprovalParkFunc
	// RegisterApproval pre-registers an approval ID before ApprovalRequested is emitted (G3.2).
	// This prevents the race where an immediate subscriber approval arrives before ParkApproval.
	RegisterApproval func(approvalID event.ApprovalID) error
	// UnregisterApproval cleans up pre-registered approval state if emission fails.
	UnregisterApproval func(approvalID event.ApprovalID)
	// EnqueueInput is the workflow-continuation hook (7b3 m4, plan decision
	// "host enqueues"). The adapter calls it AFTER a successful turn when the
	// workflow engine wants a follow-up turn (HandleWorkflowTransition returned
	// a continuation). It routes through the same acceptance/queueing semantics
	// as SubmitInput — appending to the session queue under s.mu and signaling
	// kick — so the executor serializes the continuation like any other input
	// and the session never goes idle between workflow steps.
	//
	// The enqueue is rejected (ErrSessionClosed or ErrSessionBusy) when the
	// session is closing or the queue is full; the adapter treats that as
	// "workflow continuation dropped" and returns normally — the turn's own
	// outcome stands.
	//
	// Nil only in lifecycle-only tests; adapters that never drive workflows
	// may ignore it.
	EnqueueInput func(text string) error
}

// ApprovalParkFunc parks an async approval and blocks until a decision is
// made or ctx is cancelled (7b2 D25). The adapter's confirmer calls it after
// emitting ApprovalRequested. The decision is received via RespondToApproval;
// a ctx cancellation yields a forced decline. Returns the outcome
// ("approved"/"declined"/"allowed_reads"/"granted"), a reason (non-empty on
// decline), and the resolver's UserID (who actually answered, D4 — may differ
// from the turn submitter when a different authorized user responds).
type ApprovalParkFunc func(ctx context.Context, approvalID event.ApprovalID) (outcome string, reason string, resolver event.UserID)

// hostReservedKinds are the kinds the HOST owns (finalization and lifecycle):
// emitDraft/finishTurn emit them, and a turn must never be able to mutate them
// through Emitter.Emit — doing so would corrupt the durable projection (e.g. a
// duplicate MessageCommitted or TurnCompleted). Emitter.Emit rejects them.
var hostReservedKinds = map[event.Kind]bool{
	event.KindSessionCreated:       true,
	event.KindTurnStarted:          true,
	event.KindMessageCommitted:     true,
	event.KindUserMessageCommitted: true, // 7b2: host-emitted replay truth
	event.KindTurnCompleted:        true,
	event.KindSessionError:         true,
	event.KindSessionClosed:        true,
}

// turnScopedKinds are durable kinds that belong to the turn-scoped Emitter, not
// the session-scoped SessionEmitter (7b2 D24). The session emitter rejects
// them to preserve terminal turn ordering: an approval or tool-call event
// must not be appended after its turn's TurnCompleted. The session emitter
// is for detached work (async jobs, side questions, subagents outliving a turn)
// and post-turn signals (tok_rate, learn_nudge, workflow transitions).
// Subagents may legally complete after their parent turn concludes; their
// lifecycle events are permitted through SessionEmitter (M5).
var turnScopedKinds = map[event.Kind]bool{
	event.KindApprovalRequested: true,
	event.KindApprovalResolved:  true,
	event.KindToolCallStarted:   true,
	event.KindToolCallCompleted: true,
}

// Emitter lets a turn publish events while it runs. It is safe for concurrent
// use (subagent/async worker goroutines may call it) and is turn-scoped: the
// host fences it at finalization, after which Emit returns ErrEmitterClosed and
// Notify silently drops.
//
// Durable events published through Emit are appended with a store-assigned
// sequence and delivered to subscribers under the session's emission lock, so
// concurrent producers are observed in exact increasing Seq order — never
// reordered (the host's append→notify serialization guarantee). Ephemeral
// notifications are best-effort: they may be dropped under backpressure, are
// never persisted, and carry no sequence.
type Emitter interface {
	// Emit durably appends one event. The kind must be durable (not ClassEphemeral)
	// and not host-reserved (see hostReservedKinds); otherwise a non-nil error is
	// returned and nothing is appended. An append/store failure returns an error
	// wrapping ErrEmitFailed (callers test with errors.Is, not ==).
	Emit(kind event.Kind, payload any) error
	// Notify streams one ephemeral notification live to subscribers. The kind
	// must be ephemeral; other kinds are dropped. Best-effort by contract — it
	// does not consult the turn's ctx (see the ctx-notification note in host.go).
	Notify(kind event.Kind, payload any)
}

// SessionEmitter is the session-scoped event publisher (7b2 D24). It has the
// same shape as the turn-scoped Emitter but is fenced at session close, not
// turn completion. This is the legal emit path for detached work (async jobs,
// side questions) and post-turn signals (tok_rate, learn_nudge, workflow
// transitions) that outlive the turn-scoped Emitter.
//
// The adapter wires app.EventSink and app.OnTokRate to this surface so that
// signals produced by detached goroutines after the turn completes still
// reach subscribers. The turn-scoped Emit remains the path for turn-scoped
// durable events (approval, tool calls, subagent events).
type SessionEmitter interface {
	// Emit durably appends one event. Same contract as Emitter.Emit: durable
	// kinds only, no host-reserved kinds. Returns ErrEmitterClosed after
	// session close.
	Emit(kind event.Kind, payload any) error
	// Notify streams one ephemeral notification. Same contract as
	// Emitter.Notify. Drops silently after session close.
	Notify(kind event.Kind, payload any)
}

// Options configure the host. Use the functional Option values below; the zero
// value is not meaningful on its own (see defaultOptions).
type Options struct {
	AgentName  string
	QueueDepth int
	SubBuffer  int
	Now        func() time.Time
	IDs        *id.Generator
	Store      Store
}

func defaultOptions() Options {
	return Options{
		AgentName:  "wakil",
		QueueDepth: 64,
		SubBuffer:  256,
		Now:        time.Now,
		IDs:        id.New(),
		Store:      NewMemLog(),
	}
}

// Option mutates Options.
type Option func(*Options)

// WithAgentName sets the agent identity recorded in SessionCreated events.
func WithAgentName(name string) Option { return func(o *Options) { o.AgentName = name } }

// WithQueueDepth sets the maximum number of accepted-but-unfinished inputs per
// session (the running turn plus any queued). SubmitInput returns ErrSessionBusy
// once that many inputs are outstanding.
func WithQueueDepth(n int) Option { return func(o *Options) { o.QueueDepth = n } }

// WithSubBuffer sets the per-subscription live-delivery buffer, in events. It
// does NOT bound replay: replayed history is staged separately.
func WithSubBuffer(n int) Option { return func(o *Options) { o.SubBuffer = n } }

// WithStore injects the backing store (tests).
func WithStore(s Store) Option { return func(o *Options) { o.Store = s } }

// Host is the in-memory session host. It implements all three core service
// interfaces. A Host owns one in-process executor goroutine per live session;
// Close terminates them.
type Host struct {
	mu       sync.Mutex
	sessions map[event.SessionID]*session
	closed   atomic.Bool

	store      Store
	ids        *id.Generator
	now        func() time.Time
	turn       TurnFunc
	agentName  string
	queueDepth int
	subBuffer  int
}

// New returns a Host that runs turn as each session's executor. turn may be nil
// for a host that only records lifecycle (tests that exercise lifecycle only);
// a nil turn panics at use, so always pass one in production wiring.
func New(turn TurnFunc, opts ...Option) *Host {
	o := defaultOptions()
	for _, apply := range opts {
		apply(&o)
	}
	if o.QueueDepth <= 0 {
		o.QueueDepth = 64
	}
	if o.SubBuffer <= 0 {
		o.SubBuffer = 256
	}
	if o.Store == nil {
		o.Store = NewMemLog()
	}
	if o.IDs == nil {
		o.IDs = id.New()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Host{
		sessions:   make(map[event.SessionID]*session),
		store:      o.Store,
		ids:        o.IDs,
		now:        o.Now,
		turn:       turn,
		agentName:  o.AgentName,
		queueDepth: o.QueueDepth,
		subBuffer:  o.SubBuffer,
	}
}

// ---- SessionService ----

func (h *Host) CreateSession(ctx context.Context, principal core.Principal, req core.CreateSessionRequest) (core.Session, error) {
	if err := ctx.Err(); err != nil {
		return core.Session{}, err
	}
	if h.closed.Load() {
		return core.Session{}, ErrHostClosed
	}
	if err := principal.Validate(); err != nil {
		return core.Session{}, err
	}
	if !writerAllowed(principal.Role) {
		return core.Session{}, core.ErrNotAuthorized
	}
	if err := req.Workspace.Validate(); err != nil {
		return core.Session{}, core.ErrInvalidInput
	}
	sid, err := h.ids.SessionID()
	if err != nil {
		return core.Session{}, err
	}
	s := h.newSession(sid, principal.TenantID, req.Workspace, req.Title, principal.UserID, h.now())
	// Append the creation event BEFORE registration so a session is never
	// visible with an empty log, and the executor never runs before its own
	// creation marker exists (single-producer invariant).
	_ = h.emitDraft(s, event.KindSessionCreated, event.SessionCreated{
		WorkspaceID: req.Workspace,
		AgentName:   h.agentName,
		CreatedBy:   principal.UserID,
	})
	h.register(s)
	return h.snapshot(s), nil
}

func (h *Host) SubmitInput(ctx context.Context, principal core.Principal, req core.SubmitInputRequest) (core.TurnAck, error) {
	if err := ctx.Err(); err != nil {
		return core.TurnAck{}, err
	}
	if err := principal.Validate(); err != nil {
		return core.TurnAck{}, err
	}
	if err := req.SessionID.Validate(); err != nil {
		return core.TurnAck{}, core.ErrInvalidInput
	}
	if req.Text == "" {
		return core.TurnAck{}, core.ErrInvalidInput
	}
	s, err := h.lookup(principal, req.SessionID)
	if err != nil {
		return core.TurnAck{}, err
	}
	if !writerAllowed(principal.Role) {
		return core.TurnAck{}, core.ErrNotAuthorized
	}
	turnID, err := h.ids.TurnID()
	if err != nil {
		return core.TurnAck{}, err
	}

	s.mu.Lock()
	switch {
	case s.state == core.SessionClosed || s.closing != "":
		s.mu.Unlock()
		return core.TurnAck{}, core.ErrSessionClosed
	case s.pending >= h.queueDepth:
		s.mu.Unlock()
		return core.TurnAck{}, core.ErrSessionBusy
	case s.state == core.SessionIdle || s.state == core.SessionError:
		// idle → running (first input) or error → running (re-drive).
		s.setStateLocked(core.SessionRunning)
	}
	s.pending++
	s.queue = append(s.queue, inputEnvelope{turnID: turnID, text: req.Text, readAction: req.ReadAction, userID: principal.UserID})
	s.mu.Unlock()

	s.signalKick()
	return core.TurnAck{SessionID: req.SessionID, TurnID: turnID}, nil
}

func (h *Host) RespondToApproval(ctx context.Context, principal core.Principal, d core.ApprovalDecision) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := principal.Validate(); err != nil {
		return err
	}
	if err := d.Validate(); err != nil {
		return core.ErrInvalidInput
	}
	s, err := h.lookup(principal, d.SessionID)
	if err != nil {
		return err
	}
	if !writerAllowed(principal.Role) {
		return core.ErrNotAuthorized
	}

	// Map the wire ApprovalOutcome to the internal decision.
	var outcome string
	switch d.Outcome {
	case core.ApprovalAllowOnce:
		outcome = "approved"
	case core.ApprovalAllowReadsOnce:
		outcome = "allowed_reads"
	case core.ApprovalGrantTool:
		outcome = "granted"
	case core.ApprovalDeny:
		outcome = "declined"
	}

	s.mu.Lock()
	pa := s.pendingApproval
	if pa == nil {
		s.mu.Unlock()
		return core.ErrApprovalNotFound
	}
	if pa.approvalID != d.ApprovalID {
		s.mu.Unlock()
		return core.ErrApprovalNotFound
	}
	if pa.resolved {
		// Idempotent: same outcome → no error; different → already resolved.
		if pa.outcome == outcome {
			s.mu.Unlock()
			return nil
		}
		s.mu.Unlock()
		return core.ErrApprovalAlreadyResolved
	}
	pa.resolved = true
	pa.outcome = outcome
	s.mu.Unlock()

	// Send the decision to the blocked turn goroutine. Non-blocking: the
	// channel is buffered(1) and the turn goroutine is waiting on it.
	select {
	case pa.decisionCh <- approvalDecision{outcome: outcome, reason: d.Reason, resolver: principal.UserID}:
	default:
		// The turn goroutine is no longer waiting (ctx cancelled or it
		// already received a forced decline). The decision is lost — that's
		// fine, the turn is already resolving via cancellation.
	}
	return nil
}

func (h *Host) Interrupt(ctx context.Context, principal core.Principal, sessionID event.SessionID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := principal.Validate(); err != nil {
		return err
	}
	if err := sessionID.Validate(); err != nil {
		return core.ErrInvalidInput
	}
	s, err := h.lookup(principal, sessionID)
	if err != nil {
		return err
	}
	if !writerAllowed(principal.Role) {
		return core.ErrNotAuthorized
	}

	// Set interrupted under mu, and cancel the in-flight turn's context, all
	// gated on the session still having work in flight. finishTurn's
	// linearization point can then never miss an interrupt that races a turn's
	// return, and an interrupt on a session with nothing in flight is a clear
	// invalid-state result rather than a flag that leaks into the next turn.
	s.mu.Lock()
	switch s.state {
	case core.SessionClosed:
		s.mu.Unlock()
		return core.ErrSessionClosed
	case core.SessionRunning, core.SessionAwaitingApproval:
		s.interrupted = true
		cur := s.current
		s.mu.Unlock()
		if cur != nil {
			cur.cancel()
		}
		return nil
	default: // idle or error: nothing in flight to cancel
		s.mu.Unlock()
		return core.ErrInvalidStateTransition
	}
}

func (h *Host) CloseSession(ctx context.Context, principal core.Principal, sessionID event.SessionID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := principal.Validate(); err != nil {
		return err
	}
	if err := sessionID.Validate(); err != nil {
		return core.ErrInvalidInput
	}
	s, err := h.lookup(principal, sessionID)
	if err != nil {
		return err
	}
	if !writerAllowed(principal.Role) {
		return core.ErrNotAuthorized
	}
	h.requestClose(s, "closed")
	return nil
}

// ---- DeleteSession (P2) ----

func (h *Host) DeleteSession(ctx context.Context, principal core.Principal, sessionID event.SessionID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := principal.Validate(); err != nil {
		return err
	}
	if err := sessionID.Validate(); err != nil {
		return core.ErrInvalidInput
	}
	s, err := h.lookup(principal, sessionID)
	if err != nil {
		return err
	}
	if !writerAllowed(principal.Role) {
		return core.ErrNotAuthorized
	}

	// Close the session if it's still active (initiates cancellation, drains
	// the turn). If already closed, requestClose is a no-op.
	h.requestClose(s, "deleted")

	// Wait for the run loop to finish if it's still running, then mark as
	// deleted. We don't block here — the soft-delete takes effect immediately
	// for query visibility; the drain happens asynchronously.
	s.mu.Lock()
	s.deleted = true
	s.mu.Unlock()

	// Reap the in-memory entry once the executor has finished draining, so a
	// long-running daemon does not accumulate deleted sessions forever.
	// Visibility is unchanged: lookup already reports a deleted session as
	// not found, exactly as for an absent one. The identity check guards
	// against removing a different session registered under the same ID.
	go func() {
		<-s.doneCh
		h.mu.Lock()
		if h.sessions[s.sid] == s {
			delete(h.sessions, s.sid)
		}
		h.mu.Unlock()
	}()

	return nil
}

// ---- SessionReader ----

func (h *Host) GetSession(ctx context.Context, principal core.Principal, sessionID event.SessionID) (core.Session, error) {
	if err := ctx.Err(); err != nil {
		return core.Session{}, err
	}
	if err := principal.Validate(); err != nil {
		return core.Session{}, err
	}
	if err := sessionID.Validate(); err != nil {
		return core.Session{}, core.ErrInvalidInput
	}
	s, err := h.lookup(principal, sessionID)
	if err != nil {
		return core.Session{}, err
	}
	return h.snapshot(s), nil
}

func (h *Host) ListSessions(ctx context.Context, principal core.Principal) ([]core.Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := principal.Validate(); err != nil {
		return nil, err
	}
	h.mu.Lock()
	sessions := make([]*session, 0, len(h.sessions))
	for _, s := range h.sessions {
		if s.tenant == principal.TenantID {
			sessions = append(sessions, s)
		}
	}
	h.mu.Unlock()

	out := make([]core.Session, 0, len(sessions))
	for _, s := range sessions {
		s.mu.Lock()
		if s.deleted {
			s.mu.Unlock()
			continue
		}
		s.mu.Unlock()
		out = append(out, h.snapshot(s))
	}
	return out, nil
}

func (h *Host) SessionSnapshot(ctx context.Context, principal core.Principal, sessionID event.SessionID) (core.SessionSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return core.SessionSnapshot{}, err
	}
	if err := principal.Validate(); err != nil {
		return core.SessionSnapshot{}, err
	}
	if err := sessionID.Validate(); err != nil {
		return core.SessionSnapshot{}, core.ErrInvalidInput
	}
	s, err := h.lookup(principal, sessionID)
	if err != nil {
		return core.SessionSnapshot{}, err
	}
	events, err := h.store.Read(ctx, sessionID, 0, 0)
	if err != nil {
		return core.SessionSnapshot{}, err
	}
	// Derive LastSeq from the events we actually return, so the bundle is
	// internally consistent (Events ⇔ LastSeq) even under concurrent appends.
	lastSeq := event.Seq(0)
	if len(events) > 0 {
		lastSeq = events[len(events)-1].Seq
	}
	snap := h.snapshot(s)
	snap.LastSeq = lastSeq
	return core.SessionSnapshot{
		Session: snap,
		Events:  events,
		LastSeq: lastSeq,
	}, nil
}

// ---- EventReader ----

func (h *Host) ListEvents(ctx context.Context, principal core.Principal, sessionID event.SessionID, after event.Seq, limit int) ([]event.Event, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := principal.Validate(); err != nil {
		return nil, err
	}
	if err := sessionID.Validate(); err != nil {
		return nil, core.ErrInvalidInput
	}
	if _, err := h.lookup(principal, sessionID); err != nil {
		return nil, err
	}
	return h.store.Read(ctx, sessionID, after, limit)
}

func (h *Host) Subscribe(ctx context.Context, principal core.Principal, sessionID event.SessionID, after event.Seq) (core.EventSubscription, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := principal.Validate(); err != nil {
		return nil, err
	}
	if err := sessionID.Validate(); err != nil {
		return nil, core.ErrInvalidInput
	}
	s, err := h.lookup(principal, sessionID)
	if err != nil {
		return nil, err
	}

	sub := newSubscription(h.subBuffer, after)

	// Attach a detach hook, then register BEFORE replay so no durable event with
	// seq > after is ever missed. Events committed during the replay window are
	// held by push (phase == replaying) and merged in sequence order by
	// completeReplay; the replayed history itself is staged in an unbounded
	// pending queue drained by Next, so it can never overflow the live buffer.
	sub.detach = func() { s.detach(sub) }
	s.subsMu.Lock()
	s.subs[sub] = struct{}{}
	s.subsMu.Unlock()

	replayed, err := h.store.Read(ctx, sessionID, after, 0)
	if err != nil {
		s.detach(sub)
		sub.Close()
		return nil, err
	}
	sub.completeReplay(replayed)
	return sub, nil
}

// ---- Crash recovery (§5.7) ----

// SessionMetadata is the caller-supplied durable description of a session that a
// prior incarnation left in `running` at crash time. In P1 it is read from the
// sessions table; in P0 it is supplied directly (the stub).
type SessionMetadata struct {
	ID        event.SessionID
	TenantID  event.TenantID
	Workspace event.WorkspaceID
	CreatedBy event.UserID
	Title     string
	CreatedAt time.Time
}

// RecoverRunning re-creates each metadata session in `error` state and appends
// a SessionError{daemon_restart} event so a client replaying from the start sees
// that the session did not silently survive the restart. It is an internal
// bootstrap hook (called at daemon start), not a client command.
//
// Because P0 has no durable store, the pre-crash durable history and the
// sessions.last_seq are NOT reconstructed here: each recovered session starts a
// fresh empty log with the daemon_restart marker as seq 1. Reconstructing the
// full log from the store is P1's job (the stub surfaces the state-machine
// contract, not the data).
func (h *Host) RecoverRunning(ctx context.Context, principal core.Principal, metas []SessionMetadata) ([]core.Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if h.closed.Load() {
		return nil, ErrHostClosed
	}
	if err := principal.Validate(); err != nil {
		return nil, err
	}
	out := make([]core.Session, 0, len(metas))
	for _, m := range metas {
		if m.TenantID != principal.TenantID {
			continue // only the caller's tenant; silent skip (no existence leak)
		}
		if err := m.ID.Validate(); err != nil {
			return nil, err
		}
		if err := m.Workspace.Validate(); err != nil {
			return nil, err
		}
		if err := m.CreatedBy.Validate(); err != nil {
			return nil, err
		}
		h.mu.Lock()
		_, dup := h.sessions[m.ID]
		h.mu.Unlock()
		if dup {
			return nil, fmt.Errorf("sessionhost: duplicate session id %q in recovery", m.ID)
		}
		s := h.newSession(m.ID, m.TenantID, m.Workspace, m.Title, m.CreatedBy, m.CreatedAt)
		s.state = core.SessionError // recovered into error state; initialization, not a transition
		// Append the marker BEFORE registration so the executor never runs
		// before its restart marker exists (single-producer invariant).
		_ = h.emitDraft(s, event.KindSessionError, event.SessionError{
			Reason: "daemon_restart",
			Err:    "session was running at daemon shutdown; recovered in error state",
		})
		h.register(s)
		out = append(out, h.snapshot(s))
	}
	return out, nil
}

// Close gracefully shuts down every session: sessions with no in-flight turn
// close synchronously, sessions with a running turn are cancelled and allowed to
// finalize (TurnCompleted{cancelled} + SessionClosed) before Close returns. It
// is idempotent and rejects new sessions once begun.
func (h *Host) Close(ctx context.Context) error {
	h.closed.Store(true)

	h.mu.Lock()
	sessions := make([]*session, 0, len(h.sessions))
	for _, s := range h.sessions {
		sessions = append(sessions, s)
	}
	h.mu.Unlock()

	for _, s := range sessions {
		h.requestClose(s, "shutdown")
	}
	for _, s := range sessions {
		select {
		case <-s.doneCh:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// ---- internals ----

func writerAllowed(r core.Role) bool {
	return r == core.RoleOwner || r == core.RoleAdmin || r == core.RoleMember
}

type session struct {
	mu sync.Mutex

	// Identity is immutable after construction; safe to read without mu.
	sid       event.SessionID
	tenant    event.TenantID
	workspace event.WorkspaceID
	title     string
	createdBy event.UserID
	createdAt time.Time

	// Lifecycle (guarded by mu).
	state     core.SessionState
	turnIndex uint64
	pending   int // accepted-but-not-yet-resolved inputs (running + queued)
	queue     []inputEnvelope
	current   *turnHandle // non-nil while a turn is active
	// interrupted is set by Interrupt under mu and consumed by the next turn's
	// start/finalization, so an interrupt racing a turn's return is never missed.
	interrupted bool
	closing     string // non-empty once close is requested; the SessionClosed reason
	closedAt    time.Time
	deleted     bool // soft-delete: excluded from GetSession/ListSessions; events remain

	// pendingApproval tracks an async approval parked in awaiting_approval
	// (7b2 D25). Non-nil only while a turn goroutine is blocked on a decision
	// channel. Set by parkApproval under s.mu; resolved by RespondToApproval
	// under s.mu. At most one pending approval at a time (the agent's single
	// turn loop has at most one gate; if a second arises it queues FIFO).
	pendingApproval *pendingApproval

	// Run-loop coordination.
	kick   chan struct{} // buffered(1); signaled when an input is enqueued or close is requested
	doneCh chan struct{} // closed when the run loop exits

	// Subscribers (guarded by subsMu, separate from mu so notify/replay never
	// contend with turn state).
	subsMu sync.Mutex
	subs   map[*subscription]struct{}

	// emitMu serializes durable append→notify across ALL producers of this
	// session (the executor's own emitDraft AND turn-emitted events from worker
	// goroutines). Held across store.Append AND subscriber notify so concurrent
	// producers can never deliver a higher seq before a lower one (subscribers
	// observe the durable stream in exact increasing Seq order). Ephemeral
	// notifications do NOT take it (unordered/droppable by contract).
	emitMu sync.Mutex

	// sessionEmit is the session-scoped emitter (7b2 D24). Fenced at session
	// close, not turn close. Passed into every TurnInput.SessionEmit.
	sessionEmit *sessionEmitter
}

type inputEnvelope struct {
	turnID     event.TurnID
	text       string
	readAction bool
	userID     event.UserID
}

type turnHandle struct {
	cancel context.CancelFunc
}

// pendingApproval tracks one async approval parked in awaiting_approval (7b2 D25).
// The turn goroutine blocks on the decision channel; RespondToApproval resolves it.
type pendingApproval struct {
	approvalID event.ApprovalID
	// decisionCh is a one-shot channel: the turn goroutine blocks on it,
	// RespondToApproval sends one value, then closes it.
	decisionCh chan approvalDecision
	// resolved is set under s.mu so a duplicate RespondToApproval can detect
	// "already resolved" vs "unknown".
	resolved bool
	// outcome records the first resolution (for idempotent duplicate check).
	outcome string
}

// approvalDecision is the internal representation of a client's answer.
type approvalDecision struct {
	outcome  string // "approved" | "declined" | "allowed_reads" | "granted"
	reason   string
	resolver event.UserID // who actually answered (D4 identity)
}

func (h *Host) newSession(sid event.SessionID, tenant event.TenantID, workspace event.WorkspaceID, title string, createdBy event.UserID, createdAt time.Time) *session {
	if createdAt.IsZero() {
		createdAt = h.now()
	}
	s := &session{
		sid:       sid,
		tenant:    tenant,
		workspace: workspace,
		title:     title,
		createdBy: createdBy,
		createdAt: createdAt,
		state:     core.SessionIdle,
		kick:      make(chan struct{}, 1),
		doneCh:    make(chan struct{}),
		subs:      make(map[*subscription]struct{}),
	}
	s.sessionEmit = newSessionEmitter(h, s)
	return s
}

// setStateLocked transitions the session state, asserting the transition table.
// Caller must hold s.mu. Panics on an illegal transition (fail loud — these are
// invariants, and a violated transition indicates a real bug).
func (s *session) setStateLocked(next core.SessionState) {
	if s.state == next {
		return
	}
	if !s.state.CanTransitionTo(next) {
		panic(fmt.Sprintf("sessionhost: illegal state transition %s -> %s", s.state, next))
	}
	s.state = next
}

// register starts the session's executor goroutine and records it in h.sessions.
// Must be called only after the session's first durable event has been appended,
// so the executor never outruns its own marker.
func (h *Host) register(s *session) {
	h.mu.Lock()
	h.sessions[s.sid] = s
	h.mu.Unlock()
	go h.runLoop(s)
}

func (h *Host) lookup(principal core.Principal, sid event.SessionID) (*session, error) {
	h.mu.Lock()
	s := h.sessions[sid]
	h.mu.Unlock()
	if s == nil || s.tenant != principal.TenantID {
		return nil, core.ErrSessionNotFound
	}
	s.mu.Lock()
	deleted := s.deleted
	s.mu.Unlock()
	if deleted {
		return nil, core.ErrSessionNotFound
	}
	return s, nil
}

func (s *session) signalKick() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// enqueueTurn appends one input envelope to the session queue and signals kick
// (7b3 m4: the workflow-continuation enqueue hook). The caller must hold s.mu.
// It mirrors SubmitInput's queue bookkeeping (s.pending, s.queue) but skips the
// public path's state transitions — the session is running while a turn
// executes, and the executor picks the queued input up after the current turn
// finalizes. Returns ErrSessionClosed or ErrSessionBusy under the same
// conditions as SubmitInput.
func (h *Host) enqueueTurn(s *session, text string, userID event.UserID) (event.TurnID, error) {
	turnID, err := h.ids.TurnID()
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	switch {
	case s.state == core.SessionClosed || s.closing != "":
		s.mu.Unlock()
		return "", core.ErrSessionClosed
	case s.pending >= h.queueDepth:
		s.mu.Unlock()
		return "", core.ErrSessionBusy
	}
	s.pending++
	s.queue = append(s.queue, inputEnvelope{turnID: turnID, text: text, userID: userID})
	s.mu.Unlock()

	s.signalKick()
	return turnID, nil
}

func (s *session) detach(sub *subscription) {
	s.subsMu.Lock()
	delete(s.subs, sub)
	s.subsMu.Unlock()
}

// snapshot builds a query-side Session view. Store reads (LastSeq) happen under
// the store lock, not session.mu.
func (h *Host) snapshot(s *session) core.Session {
	s.mu.Lock()
	state := s.state
	closedAt := s.closedAt
	s.mu.Unlock()
	lastSeq, _ := h.store.LastSeq(context.Background(), s.sid)
	return core.Session{
		ID:        s.sid,
		TenantID:  s.tenant,
		Workspace: s.workspace,
		State:     state,
		LastSeq:   lastSeq,
		CreatedBy: s.createdBy,
		Title:     s.title,
		CreatedAt: s.createdAt,
		ClosedAt:  closedAt,
	}
}

// runLoop is the single executor goroutine for one session. It dequeues inputs
// in FIFO order and hands each to handleInput; it exits once the session is
// closed.
func (h *Host) runLoop(s *session) {
	defer close(s.doneCh)
	for {
		s.mu.Lock()
		for len(s.queue) == 0 && s.closing == "" {
			s.mu.Unlock()
			<-s.kick
			s.mu.Lock()
		}
		if s.closing != "" {
			// Close requested and no turn is running (the loop only reaches here
			// between turns): finalize and exit. Queued inputs are abandoned below.
			s.mu.Unlock()
			h.finalizeClose(s)
			return
		}
		env := s.queue[0]
		s.queue = s.queue[1:]
		s.mu.Unlock()

		if h.handleInput(s, env) {
			// handleInput resolved the running turn and close was requested during
			// it; finalize (emit abandonment + SessionClosed) and exit.
			h.finalizeClose(s)
			return
		}
	}
}

// handleInput runs one dequeued input as a turn. It returns true if the session
// must now close (the turn was interrupted-or-completed while a close was
// pending); the caller (runLoop) then finalizes the close.
func (h *Host) handleInput(s *session, input inputEnvelope) bool {
	s.mu.Lock()
	// A close may have been requested in the gap between the run loop's check
	// and this dequeue. If so, do not start a new turn: abandon this input
	// explicitly (it is already out of the queue, so finalizeClose will not
	// see it) and let the caller finalize the close for the rest.
	if s.closing != "" {
		s.pending--
		s.mu.Unlock()
		_ = h.emitDraft(s, event.KindTurnCompleted, event.TurnCompleted{TurnID: input.turnID, Outcome: "cancelled"})
		return true
	}
	s.turnIndex++
	turnIdx := s.turnIndex
	interrupted := s.interrupted
	s.interrupted = false
	turnCtx, cancel := context.WithCancel(context.Background())
	s.current = &turnHandle{cancel: cancel}
	s.mu.Unlock()

	if interrupted {
		// Interrupt arrived while this turn was queued; start it pre-cancelled.
		cancel()
	}

	// Durable: the user message (replay truth, 7b2 D24) then the turn start.
	// Emitted from the executor goroutine (not SubmitInput) so the ordering
	// invariant holds: UserMessageCommitted(turn X) < TurnStarted(turn X),
	// and concurrent submissions append in FIFO queue order.
	//
	// G3.1: If either append fails (e.g. disk full / store failure), do not execute
	// the turn detached from durable history. Transition the session to error.
	if err := h.emitDraft(s, event.KindUserMessageCommitted, event.UserMessageCommitted{
		TurnID: input.turnID,
		Text:   input.text,
	}); err != nil {
		em := newEmitter(h, s)
		return h.finishTurn(s, input.turnID, turnCtx, em, "", fmt.Errorf("%w: user message append failed: %w", ErrEmitFailed, err))
	}
	if err := h.emitDraft(s, event.KindTurnStarted, event.TurnStarted{TurnID: input.turnID, TurnIndex: turnIdx}); err != nil {
		em := newEmitter(h, s)
		return h.finishTurn(s, input.turnID, turnCtx, em, "", fmt.Errorf("%w: turn started append failed: %w", ErrEmitFailed, err))
	}

	// The turn-scoped emitter: built per turn and fenced at finalization so no
	// turn-emitted durable event can outlive its TurnCompleted (terminal ordering).
	em := newEmitter(h, s)

	// The async-approval park function: closures over the session, allowing
	// the adapter's confirmer to park the session in awaiting_approval and
	// block until RespondToApproval or ctx cancellation (7b2 D25).
	park := func(ctx context.Context, approvalID event.ApprovalID) (string, string, event.UserID) {
		return h.parkApproval(s, ctx, approvalID)
	}
	register := func(approvalID event.ApprovalID) error {
		return h.registerApproval(s, approvalID)
	}
	unregister := func(approvalID event.ApprovalID) {
		h.unregisterApproval(s, approvalID)
	}

	// The workflow-continuation enqueue hook (7b3 m4): the adapter calls it
	// after a successful turn when the workflow engine produced a follow-up
	// input. Routed through enqueueTurn so acceptance semantics match
	// SubmitInput (closed/busy rejection). The enqueued input carries the
	// submitting user's identity — the continuation is system-initiated on
	// behalf of the user whose turn triggered it (D4).
	enqueue := func(text string) error {
		_, err := h.enqueueTurn(s, text, input.userID)
		return err
	}

	text, err := h.turn(turnCtx, TurnInput{
		SessionID:          s.sid,
		TurnID:             input.turnID,
		TurnIndex:          turnIdx,
		Text:               input.text,
		ReadAction:         input.readAction,
		UserID:             input.userID,
		Emit:               em,
		SessionEmit:        s.sessionEmit,
		ParkApproval:       park,
		RegisterApproval:   register,
		UnregisterApproval: unregister,
		EnqueueInput:       enqueue,
	})

	return h.finishTurn(s, input.turnID, turnCtx, em, text, err)
}

// finishTurn is the single linearization point for a completed turn. It resolves
// — atomically under session.mu — whether the turn completed, was cancelled
// (interrupt/close), or failed (backend error), emits the corresponding durable
// events, and transitions the session state. It returns true if the session must
// now close.
func (h *Host) finishTurn(s *session, turnID event.TurnID, turnCtx context.Context, em *hostEmitter, text string, turnErr error) bool {
	// Fence the turn's emitter BEFORE taking s.mu and emitting the terminal
	// events, so no turn-emitted durable event can be appended after this point
	// (terminal ordering: nothing after its TurnCompleted). Late Emit calls get
	// ErrEmitterClosed; late Notify calls drop.
	em.close()

	s.mu.Lock()
	closing := s.closing != ""
	cancelled := turnCtx.Err() != nil || s.interrupted
	s.interrupted = false
	s.current = nil
	s.pending--
	s.pendingApproval = nil // Clear any unresolved or failed pre-registered approval on turn boundary

	var outcome string
	switch {
	case cancelled:
		outcome = "cancelled"
	case turnErr != nil:
		outcome = "stream_error"
	case text == "":
		outcome = "empty"
	default:
		outcome = "complete"
	}

	// internal_error classification: an emit/store failure (adapter or host
	// infrastructure) is not a backend failure. Same turn outcome
	// (stream_error) and same error-state parking; only the SessionError
	// reason differs, so the audit log does not lie about the cause.
	internalErr := turnErr != nil && errors.Is(turnErr, ErrInternal)
	// Fatal-request classification: a fatal 4xx (proxy.ErrBackendFatal, wrapped
	// by the adapter as ErrBackendFatal) is a rejected request, not a retryable
	// backend outage. Same stream_error outcome; SessionError reason
	// "request_error" vs "backend_failure" lets the driver pick the exit code.
	fatalReq := turnErr != nil && errors.Is(turnErr, ErrBackendFatal)
	// Token-limit classification: a turn that exhausted the model budget even
	// after the agent layer's one continuation. Its SessionError reason is
	// "token_limit" so a driver can name it instead of calling it a backend
	// failure.
	tokenLimit := turnErr != nil && errors.Is(turnErr, ErrTokenLimit)

	terminal := closing
	var abandoned []inputEnvelope
	if !closing {
		switch {
		case outcome == "stream_error":
			// Turn failure: park in error and abandon queued inputs (with an
			// explicit cancellation event for each acked turn).
			s.setStateLocked(core.SessionError)
			if len(s.queue) > 0 {
				abandoned = s.queue
				s.queue = nil
				s.pending -= len(abandoned)
			}
		case len(s.queue) == 0:
			// P0 seam: SessionIdle is set before s.mu is released
			// and before TurnCompleted is emitted at ~line 1227. An external
			// caller polling GetSession in this window sees Idle before the
			// completion event is observable. This is an instance of the
			// documented P0 non-atomicity between session state and the event
			// log (see package-level "Known P0 seams" above). The TUI flush
			// path is unaffected — flushQueuedPrompt runs in the TurnCompleted
			// event handler (after delivery) and does not gate on state.
			s.setStateLocked(core.SessionIdle)
		}
		// else: queue non-empty and no error — stay running for the next turn.
	}
	// WorkflowWillContinue (D28): a completed (non-error, non-cancelled) turn
	// with queued work following it — typically a workflow continuation the
	// adapter enqueued via TurnInput.EnqueueInput, but any queued input counts
	// (the flag is informational: "another turn starts immediately"). The TUI's
	// queue-flush/deferred-grant gate keys off it, so it must be computed from
	// the queue state at this linearization point.
	wfWillContinue := outcome == "complete" && len(s.queue) > 0
	// If closing, state stays running until finalizeClose; the queued inputs are
	// abandoned there.
	s.mu.Unlock()

	// Emit (never while holding s.mu — emitDraft takes store.mu and subsMu).
	if outcome == "complete" {
		_ = h.emitDraft(s, event.KindMessageCommitted, event.MessageCommitted{TurnID: turnID, Text: text})
	}
	_ = h.emitDraft(s, event.KindTurnCompleted, event.TurnCompleted{TurnID: turnID, Outcome: outcome, WorkflowWillContinue: wfWillContinue})
	if outcome == "stream_error" {
		reason := "backend_failure"
		if internalErr {
			reason = "internal_error"
		} else if fatalReq {
			reason = "request_error"
		} else if tokenLimit {
			reason = "token_limit"
		}
		_ = h.emitDraft(s, event.KindSessionError, event.SessionError{Reason: reason, Err: turnErr.Error()})
		for _, q := range abandoned {
			_ = h.emitDraft(s, event.KindTurnCompleted, event.TurnCompleted{TurnID: q.turnID, Outcome: "cancelled"})
		}
	}
	return terminal
}

// finalizeClose abandons queued inputs (emitting TurnCompleted{cancelled} for
// each acked turn), emits SessionClosed, and sets the terminal state. It is the
// only place SessionClosed is produced. Called from the executor goroutine only.
//
// M8: SessionClosed emission and s.sessionEmit.close() are performed atomically
// under s.emitMu so concurrent background goroutines calling sessionEmit.Emit
// cannot interleave an event after KindSessionClosed in the durable log.
func (h *Host) finalizeClose(s *session) {
	s.mu.Lock()
	reason := s.closing
	queued := s.queue
	s.queue = nil
	s.pending -= len(queued)
	s.setStateLocked(core.SessionClosed)
	s.closedAt = h.now()
	s.mu.Unlock()

	for _, q := range queued {
		_ = h.emitDraft(s, event.KindTurnCompleted, event.TurnCompleted{TurnID: q.turnID, Outcome: "cancelled"})
	}

	// Fence sessionEmit and append KindSessionClosed within a single critical section
	// under emitMu, guaranteeing KindSessionClosed is strictly terminal.
	s.emitMu.Lock()
	s.sessionEmit.close()
	closedDraft := event.Event{
		TenantID:  s.tenant,
		SessionID: s.sid,
		Ts:        h.now(),
		Kind:      event.KindSessionClosed,
		Payload:   event.SessionClosed{Reason: reason},
	}
	committed, err := h.store.Append(context.Background(), closedDraft)
	if err == nil {
		h.notify(s, committed)
	}
	s.emitMu.Unlock()
}

// requestClose initiates session closure. It only sets a flag, cancels the
// in-flight turn (if any), and wakes the executor — the executor emits
// SessionClosed and performs the terminal transition. Idempotent.
func (h *Host) requestClose(s *session, reason string) {
	s.mu.Lock()
	if s.state == core.SessionClosed || s.closing != "" {
		s.mu.Unlock()
		return
	}
	s.closing = reason
	cur := s.current
	s.mu.Unlock()
	if cur != nil {
		cur.cancel()
	}
	s.signalKick()
}

// RegisterApproval pre-registers an approval ID before ApprovalRequested is emitted (G3.2).
// This prevents the race where an immediate subscriber approval arrives before ParkApproval blocks.
func (h *Host) registerApproval(s *session, approvalID event.ApprovalID) error {
	pa := &pendingApproval{
		approvalID: approvalID,
		decisionCh: make(chan approvalDecision, 1),
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing != "" {
		return core.ErrSessionClosed
	}
	s.setStateLocked(core.SessionAwaitingApproval)
	s.pendingApproval = pa
	return nil
}

// unregisterApproval cleans up a pre-registered approval if emitting ApprovalRequested fails (G3.2).
func (h *Host) unregisterApproval(s *session, approvalID event.ApprovalID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pendingApproval != nil && s.pendingApproval.approvalID == approvalID {
		s.pendingApproval = nil
		if s.state == core.SessionAwaitingApproval {
			s.setStateLocked(core.SessionRunning)
		}
	}
}

// parkApproval transitions the session to awaiting_approval (if not already pre-registered
// via registerApproval), registers the pending approval, and blocks the turn goroutine
// until a decision arrives via RespondToApproval or ctx is cancelled (7b2 D25).
//
// Called from the adapter's async confirmer (via TurnInput.ParkApproval) after
// ApprovalRequested is emitted. The turn goroutine blocks here; the Bubble
// Tea loop and RespondToApproval do NOT block.
//
// On ctx cancellation (Interrupt/CloseSession), a forced decline is returned
// so the turn goroutine can emit ApprovalResolved{declined, "cancelled"}
// before the emitter is fenced.
func (h *Host) parkApproval(s *session, ctx context.Context, approvalID event.ApprovalID) (string, string, event.UserID) {
	s.mu.Lock()
	// If the session is closing or already cancelled, don't park — return a forced decline immediately.
	if s.closing != "" || ctx.Err() != nil {
		s.pendingApproval = nil
		s.mu.Unlock()
		return "declined", "cancelled", ""
	}
	pa := s.pendingApproval
	if pa == nil || pa.approvalID != approvalID {
		pa = &pendingApproval{
			approvalID: approvalID,
			decisionCh: make(chan approvalDecision, 1),
		}
		s.pendingApproval = pa
	}
	s.setStateLocked(core.SessionAwaitingApproval)
	s.mu.Unlock()

	// Block the turn goroutine until a decision arrives or ctx is cancelled.
	select {
	case dec := <-pa.decisionCh:
		// Transition back to running.
		s.mu.Lock()
		s.pendingApproval = nil
		if s.state == core.SessionAwaitingApproval {
			s.setStateLocked(core.SessionRunning)
		}
		s.mu.Unlock()
		return dec.outcome, dec.reason, dec.resolver
	case <-ctx.Done():
		// Forced decline: Interrupt/CloseSession cancelled the turn ctx.
		s.mu.Lock()
		s.pendingApproval = nil
		if s.state == core.SessionAwaitingApproval {
			// Stay in awaiting_approval only if not closing; finishTurn
			// will handle the state transition. If closing, let it go
			// to closed via finalizeClose.
			if s.closing == "" {
				s.setStateLocked(core.SessionRunning)
			}
		}
		s.mu.Unlock()
		return "declined", "cancelled", ""
	}
}
