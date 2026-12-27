package agent

// turn_phases.go contains the phase methods extracted from Send (WP-6.2).
// Send orchestrates: prepareTurn → checkEgressConsent → streamTurn → finalizeTurn.
//
// The defers (SaveSession, flushTraceTurn) remain in Send because they are
// function-scoped and need to see retErr and the trace accumulators.
//
// Round-pruning integration: the prune check is invoked inside the tool
// loop — after tool results are appended and BEFORE every subsequent model
// request is built (see the call site right before `msgs := a.requestMessages()`)
// — and once per request via finalizeTurn (alongside collapseFinishedTurns).
// Pruning only at finalizeTurn/SendOutcome boundaries would never touch the
// current request, which is where the request bytes accumulate mid-request.
// Collapse's hooks are untouched.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/treeol/wakil/internal/diag"
	"github.com/treeol/wakil/internal/proxy"
	wtools "github.com/treeol/wakil/internal/tools"
	"github.com/treeol/wakil/internal/trace"
)

// Prefixes of the subagent budget line (subagentBudgetMessage); the resume
// title rules skip user messages that start with them.
const (
	subagentBudgetPrefix    = "[budget: "
	subagentBudgetLowPrefix = "⚠ Budget low — produce the JSON summary now"
)

// subagentBudgetMessage is the per-iteration budget line injected for
// subagents: tool rounds left and tool-output bytes left, with a wrap-up
// warning at <=5 rounds or <15% of the output budget remaining.
func subagentBudgetMessage(itersRemaining, budgetLeft, totalBudget int) string {
	msg := fmt.Sprintf(subagentBudgetPrefix+"%d tool rounds left · tool output %dk/%dk left]",
		itersRemaining, budgetLeft/1000, totalBudget/1000)
	if itersRemaining <= 5 || budgetLeft < totalBudget*15/100 {
		msg = subagentBudgetLowPrefix + " with what you have.\n" + msg
	}
	return msg
}

// continuationPrompt asks the model to continue from where it stopped after a
// token-limit cut. It is appended as a user message and the turn continues
// with the kept text already in Conv.
const continuationPrompt = "The token limit cut your previous answer short. Continue from exactly where you stopped, without repeating what you already wrote."

// cutWriteSplitPrompt replaces the generic continuation when the length
// filter dropped a write() call: the truncated call was discarded, so main
// must re-issue smaller calls instead of continuing the JSON stream.
const cutWriteSplitPrompt = "Your write tool call was cut off by the output token limit and was NOT executed. Re-issue it as ONE smaller write call in your next response; if the spec is large, split it across sequential write calls (one per response)."

// TokenLimitError is returned when the continuation also ends at the token
// limit. It names the endpoint, the model, the current max_tokens value and
// how to raise it — one line, so the user knows what to change.
type TokenLimitError struct {
	Endpoint  string
	Model     string
	MaxTokens int
}

func (e *TokenLimitError) Error() string {
	mt := "unset"
	if e.MaxTokens > 0 {
		mt = fmt.Sprintf("%d", e.MaxTokens)
	}
	return fmt.Sprintf("model hit token limit again (endpoint %q, model %q, max_tokens %s) — raise max_tokens for this endpoint in config.json (endpoints.%s.max_tokens)",
		e.Endpoint, e.Model, mt, e.Endpoint)
}

func (e *TokenLimitError) Unwrap() error { return proxy.ErrTokenLimitPartial }

// tokenLimitError builds the second-cut error from the live config and
// client, so the line always names the values the next request would use.
func (a *App) tokenLimitError() *TokenLimitError {
	tle := &TokenLimitError{
		Endpoint: a.Cfg.EndpointName,
	}
	if a.Client != nil {
		tle.Model = a.Client.Model
		if a.Client.MaxTokens != nil {
			tle.MaxTokens = *a.Client.MaxTokens
		}
	}
	return tle
}

// cutWriteRecovery reports whether the token-limit error dropped a write()
// call while the writer role is registered. Names are model output; only an
// exact "write" match with the writer active counts.
func (a *App) cutWriteRecovery(err error) bool {
	var tle *proxy.TokenLimitPartialError
	if !errors.As(err, &tle) || !a.writerActive() {
		return false
	}
	for _, n := range tle.CutToolCalls {
		if n == "write" {
			return true
		}
	}
	return false
}

// prepareTurn resets per-turn state and applies model/backend selection at
// request build time. Called at the top of Send before any request is made.
//
// Holds stateMu.Lock for the field assignments only — no I/O, no callbacks.
// This is a write lock because the turn goroutine writes Client.Model/Backend
// (turn-stable writes). GetSessionState takes stateMu.RLock and sees a
// consistent state. Per-turn reset fields (exhausted, stopReason, etc.) are
// turn-scoped — only the turn goroutine reads them — but are reset here under
// the lock for consistency.
func (a *App) prepareTurn() {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()

	// Reset per-turn exhaustion flag. Set by forceFinish or enforceHardMax
	// during this turn. dispatchSubagent captures the first-Send value before
	// the retry, then ORs it with the retry's value, so resetting here
	// doesn't mask first-Send exhaustion.
	a.exhausted = false
	a.stopReason = ""
	a.turnBudgetStubbed = false
	a.turnBudgetStubbedIter = -1
	// Per-turn reader call cap (0.8.24): readerCallsThisTurn scopes the
	// 8-calls-per-turn cap to one turn. readerCalls/readerFallbacks/etc.
	// are session-scoped and are NOT reset here.
	a.readerCallsThisTurn = 0
	a.readerTurnRawTokens = 0
	// NOTE: budgetExhausted is NOT reset here — it's session-scoped. Once
	// the budget is breached, all subsequent turns are force-finished
	// immediately to prevent further spending.
	// Reset per-turn confinement-breaker flags, same rationale as exhausted
	// above: dispatchSubagent captures the first-Send value before the retry.
	a.confinementTripped = false
	a.confinementPathsHit = nil

	// Skill suggestion tracker (Part B1+B2): commit the PREVIOUS turn's
	// sequence into history (for B2 matching) and open a fresh one. hintsUsed
	// persists — it is session-scoped, not per-turn.
	if a.skillSuggest != nil {
		a.skillSuggest.commitSkillTurn()
	}
	// A detector signal left by an earlier turn that did not finish cleanly
	// must not trigger on this turn's end.
	a.setSkillSignal("")

	// Lazy-initialize defaultModel so it can be restored when SelectedModel is cleared.
	if a.defaultModel == "" {
		a.defaultModel = a.Client.Model
	}
	// Apply model override (or restore default) at request build time.
	if a.SelectedModel != "" {
		a.Client.Model = a.SelectedModel
	} else {
		a.Client.Model = a.defaultModel
	}

	// Apply the current backend selection at request build time (never snapshot).
	a.Client.Backend = a.SelectedBackend

	// Apply reasoning configuration from the session-scoped /thinking fields.
	a.applyReasoningToClientLocked()

	// Set the aux model header only when explicitly configured. When absent the
	// proxy resolves aux on its own (ILM_OR_AUX_MODEL env or follows main).
	a.Client.AuxModel = a.Cfg.AuxModel

	// Per-turn reset: counsel cap and per-symptom dedup reset on each user
	// message so the cap is effectively per-turn. This runs every turn,
	// independent of the counsel mode — the level can select auto without
	// any explicit /counsel choice.
	a.counselCalls = 0
	a.struggleSuggested = nil
	a.autoCounselDone = nil
}

// checkEgressConsent prompts the user before the first request to an external
// backend. Returns false if the user declines (SelectedBackend is reverted to
// the proxy default and a notice is printed); the caller should return ("", nil)
// immediately. Returns true when no consent is needed or consent is granted.
//
// Gated even in /auto mode — the SuspendAuto hook in tuiConfirmer ensures the
// prompt always fires.
//
// TOCTOU fix: the backend is snapshotted under stateMu.RLock before the
// (blocking) Confirm call. If the user declines, the revert is a conditional
// write under stateMu.Lock — it only reverts if the backend hasn't changed
// during the prompt. This prevents a /backend RPC that lands mid-prompt from
// being silently reverted.
func (a *App) checkEgressConsent() bool {
	a.stateMu.RLock()
	backend := a.SelectedBackend
	a.stateMu.RUnlock()

	if backend == "" || !IsExternalBackend(a.BackendListLocked(), a.Cfg, backend) {
		return true
	}
	if a.hasBackendConsent(backend) {
		return true
	}
	detail := fmt.Sprintf(
		"This session's context (memory, grounding, learned notes) will be sent to "+
			"external backend %q. Proceed?\n\n"+
			"(The proxy also enforces ILM_ALLOW_EXTERNAL; this gate makes the decision "+
			"visible at the moment it happens.)", backend)
	if !a.Confirm("external_backend",
		"⚠ Send session context to external backend "+backend+"?",
		detail, false) {
		// Decline: conditional write — only revert if backend hasn't changed
		// during the prompt. If a /backend RPC changed it mid-prompt, the
		// new selection stands.
		reverted := false
		a.stateMu.Lock()
		if a.SelectedBackend == backend {
			a.SelectedBackend = ""
			a.Client.Backend = ""
			reverted = true
		}
		a.stateMu.Unlock()
		if reverted {
			fmt.Fprintf(a.Out, "\n· backend %q declined — selection reverted to proxy default\n", backend)
		} else {
			fmt.Fprintf(a.Out, "\n· backend %q declined — selection changed during prompt\n", backend)
		}
		return false
	}
	// Record consent for the target backend (locked: detached async subagent
	// workers from an earlier turn may be snapshotting the map concurrently).
	a.grantBackendConsent(backend)
	return true
}

// streamTurn runs the stream-and-tool-call loop: stream a response, execute
// tool calls, feed results back, repeat until a final text answer or
// force-finish. Returns the final assistant text and any stream error.
// traceToolCalls is appended to for the deferred trace flush in the caller.
func (a *App) streamTurn(ctx context.Context, userText string, rsink proxy.Sink, traceToolCalls *[]trace.ToolTrace) (string, bool, error) {
	var final string
	var suspended bool    // Phase 2: true when the turn idled with async work pending
	var wantsSuspend bool // wait_for_completion requested a suspension this round
	var turnToolBytes int
	// Subagents report their spend as Budget.Used; accumulate across Sends
	// (first answer + retry) in the same dispatch.
	defer func() {
		if a.IsSubagent {
			a.turnToolBytesUsed += turnToolBytes
		}
	}()
	var msg proxy.Message
	var err error
	turnStart := time.Now()
	turnToolCount := 0
	turnErrorCount := 0
	turnEditCount := 0
	firstStream := true
	// forcedFallbackOnce bounds B2's single no-tools fallback: after it fires,
	// the forced turn ends unconditionally — never loops.
	forcedFallbackOnce := false
	// tokenLimitRecovered bounds the token-limit recovery to exactly one
	// continuation per turn: after it fires, a second cut stops the turn
	// with TokenLimitError and is never retried.
	tokenLimitRecovered := false
	// pendingContinuation is set when the first cut kept complete tool calls:
	// they run through the normal tool path first, and the continuation prompt
	// is appended at the top of the next iteration, after their results.
	pendingContinuation := false
	// pendingCutWrite is set when the cut that kept complete calls also
	// dropped a write() call; consumed together with pendingContinuation.
	pendingCutWrite := false
	// Path-confinement circuit breaker state (see confinementBreakerThreshold):
	// confinementFailures counts ConfinePath rejections per distinct path across
	// the whole turn; confinementPaths preserves first-seen order for the honest
	// final message; confinementTrip is set once any path crosses the threshold
	// and forces an early, precise wrap-up on the NEXT iteration — well before
	// MaxToolIterations would otherwise exhaust the budget on a foregone
	// conclusion (the same unreachable path can never resolve differently).
	confinementFailures := map[string]int{}
	var confinementPaths []string
	confinementTrip := false
	// Read/search duplicate-call & unbounded stagnation circuit breaker state:
	// readCallCounts tracks identical (toolName + "\x00" + canonicalArgs) calls
	// within the current non-mutating epoch; readCallOutputs stores the previous
	// raw output per key so polling tools whose output changed don't false-trip.
	// readCallInterveningDistinct tracks distinct read targets observed since each
	// key was last queried, allowing legitimate re-reads much later in a long turn.
	// Any mutating or state-advancing tool execution (or async inbox delivery)
	// resets the epoch. consecutiveReadOnlyIters guards MaxToolIterations == 0
	// turns against multi-hundred-iteration read-only spirals.
	readCallCounts := map[string]int{}
	readCallOutputs := map[string]readLoopOutputStamp{}
	readCallInterveningDistinct := map[string]map[string]bool{}
	consecutiveReadOnlyIters := 0
	readOnlyDistinctTargetsSeen := map[string]bool{}
	stagnationWarnedInEpoch := false
	loopBreakerTrip := false
	loopBreakerReason := ""
	loopBreakerCallSummary := ""
	loopBreakerCallCount := 0
	resetReadLoopEpoch := func() {
		clear(readCallCounts)
		clear(readCallOutputs)
		clear(readCallInterveningDistinct)
		consecutiveReadOnlyIters = 0
		clear(readOnlyDistinctTargetsSeen)
		stagnationWarnedInEpoch = false
		loopBreakerTrip = false
		loopBreakerReason = ""
		loopBreakerCallSummary = ""
		loopBreakerCallCount = 0
	}
	for iter := 0; ; iter++ {
		a.toolIterations = iter + 1
		wantsSuspend = false // one wait_for_completion per round
		// Budget already exhausted from a prior turn: skip inference entirely,
		// produce a budget-exceeded notice, and end the turn. This prevents
		// further spending once the session budget has been breached.
		if a.budgetExhausted.Load() {
			fmt.Fprintln(a.Out, Yellow("⚠ session budget exhausted — turn skipped (use /new or increase --budget to continue)"))
			return "⚠ Session budget exhausted. Increase the budget or start a new session to continue.", false, nil
		}
		// drain completed async operations (mashūra panels, detached
		// shell jobs) into the conversation BEFORE the model request, so the
		// model sees them as a ping. Turn goroutine only; Conv mutated under
		// convMu. Empty inbox → no message, no cost.
		if envelope := a.drainAsyncInbox(); envelope != "" {
			a.appendConv(proxy.Message{Role: "user", Content: StrPtr(envelope)})
			a.emitNotice("· async results delivered")
			resetReadLoopEpoch()
		}
		// Subagent budget visibility: inject a per-iteration budget snapshot
		// as a user message at the loop top, so the child LLM can steer itself.
		// Only for subagents (the parent has human-level steering). Only when
		// TurnToolBudget > 0 and MaxToolIterations > 0 (both must be set for
		// the footer to be meaningful). Skipped on iter 0 (no budget consumed
		// yet, no point cluttering the first request). The message is NOT
		// appended to tool-result content — it's a standalone user message,
		// following the existing ToolLimitPrompt/confinementBreaker pattern.
		// RawTools bypasses CapOrStub, so budget state may be misleading —
		// skip the footer when RawTools is on. Read RawTools under stateMu.RLock
		// for consistency with the result-finalization path.
		a.stateMu.RLock()
		rawToolsForBudget := a.RawTools
		a.stateMu.RUnlock()
		if a.IsSubagent && iter > 0 && a.Cfg.MaxToolIterations > 0 && a.Cfg.TurnToolBudget > 0 && !rawToolsForBudget {
			if a.Cfg.TurnToolBudget > 0 {
				budgetLeft := a.Cfg.TurnToolBudget - turnToolBytes
				if budgetLeft < 0 {
					budgetLeft = 0
				}
				itersRemaining := a.Cfg.MaxToolIterations - iter
				if itersRemaining < 0 {
					itersRemaining = 0
				}
				budgetMsg := subagentBudgetMessage(itersRemaining, budgetLeft, a.Cfg.TurnToolBudget)
				a.appendConv(proxy.Message{Role: "user", Content: StrPtr(budgetMsg)})
			}
		}
		// Hard backstop against runaway tool loops: on the final allowed iteration
		// drop the tools and force the model to answer from what it already has.
		// 0 = unlimited (the parent's default; a human gates each tool there).
		// Stop-on-stub: once the turn tool budget is exhausted (turnBudgetStubbed),
		// allow at most stopOnStubGrace additional tool-enabled iterations, then
		// force-finish. Subagent-only (gated on IsSubagent) — the parent has
		// human-level steering and MaxToolIterations==0 by default.
		stopOnStub := a.IsSubagent && a.turnBudgetStubbed && a.turnBudgetStubbedIter >= 0 &&
			iter >= a.turnBudgetStubbedIter+stopOnStubGrace+1
		// Budget-triggered force-finish (BudgetUSD breached) is evaluated here,
		// before the request is built, so it takes exactly the same forced-final
		// path as the step limit: ForcedFinalPrompt, tools kept, tool-call answer
		// discarded, one tools-off fallback. Sticky, so later turns stop here too.
		budgetStop := a.checkBudgetExhausted()
		forceFinish := (a.Cfg.MaxToolIterations > 0 && iter >= a.Cfg.MaxToolIterations) || confinementTrip || stopOnStub || budgetStop || loopBreakerTrip
		tools := a.toolsWithShellNote(a.toolsForTurn())
		if a.pruneEnabled() && !a.IsSubagent {
			tools = withPrevProperty(tools)
			tools = append(tools, contextMarkTool(a.pruneMarksImmediate()))
		}
		if forceFinish {
			// B2: keep tools + tool_choice on the forced request so the prompt
			// cache prefix survives. The injected user message tells the model
			// to answer in text. If it still emits tool calls, they are
			// discarded below and exactly one fallback (no tools) ends the
			// turn — enforced by forcedFallbackOnce.
			// tools stays as built above (not nil) on the forced request.
			a.exhausted = true // signal to dispatchSubagent: turn ended forcibly
			if confinementTrip {
				// Precise, honest wrap-up: name the unreachable path(s) instead of
				// the generic ToolLimitPrompt, and record the reason so
				// dispatchSubagent can report Skipped{Reason:"inaccessible"}
				// rather than a bare "budget-exhausted".
				a.confinementTripped = true
				a.confinementPathsHit = confinementPaths
				a.stopReason = "confinement_breaker"
				a.appendConv(proxy.Message{Role: "user", Content: StrPtr(confinementBreakerPrompt(confinementPaths))})
			} else if stopOnStub {
				// Stop-on-stub: the per-turn tool-output budget was exhausted and
				// the grace window expired. Dedicated stop reason so the parent
				// knows this was budget exhaustion, not iteration limit.
				a.stopReason = "turn_budget_exhausted"
				a.appendConv(proxy.Message{Role: "user", Content: StrPtr(BudgetExhaustedPrompt)})
			} else if budgetStop {
				// Session cost budget breached: same forced-final contract as the
				// step limit, under its own stop reason.
				a.stopReason = "cost_budget_exhausted"
				a.appendConv(proxy.Message{Role: "user", Content: StrPtr(ForcedFinalPrompt)})
			} else if loopBreakerTrip {
				if loopBreakerReason == "read_stagnation" {
					a.stopReason = "read_only_stagnation"
					a.appendConv(proxy.Message{Role: "user", Content: StrPtr(readStagnationBreakerPrompt(a.effectiveReadStagnationLimit()))})
				} else {
					a.stopReason = "duplicate_read_loop"
					a.appendConv(proxy.Message{Role: "user", Content: StrPtr(duplicateLoopBreakerPrompt(loopBreakerCallSummary, loopBreakerCallCount))})
				}
			} else {
				a.stopReason = "iteration_limit"
				a.appendConv(proxy.Message{Role: "user", Content: StrPtr(ForcedFinalPrompt)})
			}
		}

		// Conv[0] already carries the day-stable preamble (ensurePreamble, run
		// once at Send entry) when InjectDate is on — no per-iteration rebuild.
		// In long-session mode, contextProjection returns the collapsed view
		// (U + A + note per finished turn). In standard mode it returns a.Conv.
		//
		// Round pruning: inside the tool loop, after tool results are appended
		// and before every subsequent model request is built, prune lowest-
		// value rounds when the projected size exceeds context_prune_at ×
		// hard max. This is the user-required placement — pruning only at
		// finalizeTurn/SendOutcome boundaries never touches the current
		// request, which is where the bytes accumulate mid-request.
		// Mid-turn collapse: the completed prefix of the current turn
		// collapses under the same in-loop placement — after the tool
		// round that built it, before the next request is built — so a
		// long turn never needs to wait for a new user message to shrink.
		// Rating pass: once per model request (reset before each request build).
		if pendingContinuation {
			pendingContinuation = false
			cutWrite := pendingCutWrite
			pendingCutWrite = false
			// The kept calls have run and their results are in Conv; now ask
			// the model to continue. A forced finish already carries its own
			// final-answer prompt, so no continuation is added then.
			if !forceFinish {
				prompt := continuationPrompt
				if cutWrite && a.writerActive() {
					prompt = cutWriteSplitPrompt
				}
				a.appendConv(proxy.Message{Role: "user", Content: StrPtr(prompt)})
			}
		}
		a.raterPassResetForRequest(len(a.Conv))
		pruneCountBefore := len(a.prunedRounds)
		a.stateMu.RLock()
		midCollapsesBefore := a.midTurnCollapses
		a.stateMu.RUnlock()
		a.pruneCheck()
		a.collapseMidTurnPrefix()
		a.stateMu.RLock()
		midCollapsesAfter := a.midTurnCollapses
		a.stateMu.RUnlock()
		if len(a.prunedRounds) > pruneCountBefore || midCollapsesAfter > midCollapsesBefore {
			// Automatic pruning or mid-turn collapse evicted earlier results from the
			// active projection; re-reading an evicted range is legitimate recovery,
			// not a duplicate loop. Keep consecutiveReadOnlyIters intact.
			clear(readCallCounts)
			clear(readCallOutputs)
		}
		msgs := a.requestMessages()
		if !a.IsSubagent {
			var gerr error
			if msgs, gerr = a.guardCurrentTurn(ctx, msgs); gerr != nil {
				return "", false, gerr
			}
		}
		if _, _, hardMax := a.activeThresholds(); hardMax > 0 && requestHasStyleGuide(msgs) && TranscriptSize(msgs) > hardMax {
			return "", false, fmt.Errorf("context including style guides is %d bytes; protected content exceeds the %d-byte request limit", TranscriptSize(msgs), hardMax)
		}

		sink := a.streamSink()

		// Debug dump (WAKIL_DEBUG_REQUESTS): writes the exact request body
		// right before the client call. Unset means no dump and no cost;
		// a write failure logs once and never fails the request.
		a.dumpDebugRequest(msgs, tools)

		before := a.Client.UsageStamp()
		msg, err = a.Client.Stream(ctx, msgs, tools, sink, rsink)
		if err != nil {
			// Token-limit recovery: the stream ended at finish_reason=length
			// with usable output. Keep the text (and the complete tool calls),
			// drop nothing else, and ask the model once to continue from
			// where it stopped. A cut tool call never reaches here — the
			// proxy dropped it. The kept text is stored below through the
			// normal appendConv path, so the saved session holds it.
			if errors.Is(err, proxy.ErrTokenLimitPartial) && !tokenLimitRecovered {
				tokenLimitRecovered = true
				cutWrite := !forceFinish && a.cutWriteRecovery(err)
				if len(msg.ToolCalls) > 0 && !forceFinish {
					// Complete calls survived the cut. Treat the partial
					// message as a normal tool-calling answer: the code below
					// stores it, runs every kept call through handleToolCall
					// (gates, statistics, sandbox) and appends their results;
					// the continuation prompt follows at the next iteration.
					// Without this the next request would carry tool_calls
					// with no results, which real backends reject.
					pendingContinuation = true
					pendingCutWrite = cutWrite
					err = nil
				} else {
					a.RecordInferenceCost() // main inference for this iteration
					// A forced finish never executes calls: drop them so the
					// stored message has no dangling tool_calls.
					msg.ToolCalls = nil
					// Store the partial turn first so the continuation
					// continues the same turn. An all-cut message with no text
					// has nothing to keep: no empty assistant message.
					if DerefStr(msg.Content) != "" {
						a.stripPrevFromMessage(&msg)
						a.appendConv(msg)
					}
					prompt := continuationPrompt
					if cutWrite {
						prompt = cutWriteSplitPrompt
					}
					a.appendConv(proxy.Message{Role: "user", Content: StrPtr(prompt)})
					continue
				}
			} else if errors.Is(err, proxy.ErrTokenLimitPartial) && tokenLimitRecovered {
				// The continuation also hit the limit: record its billed cost,
				// best-effort keep the second partial text (with prev stripped),
				// then stop with the one clear line. Kept calls are NOT
				// executed on the second cut and are stripped so the stored
				// message has no dangling tool_calls.
				a.RecordInferenceCost()
				a.stripPrevFromMessage(&msg)
				msg.ToolCalls = nil
				if DerefStr(msg.Content) != "" {
					a.appendConv(msg)
				}
				return "", false, a.tokenLimitError()
			}
			if err != nil {
				a.RecordFailedStreamCost(before, err)
				return "", false, err
			}
		}
		a.RecordInferenceCost() // main inference for this iteration
		// B2: forced turn answered with tool calls despite the injected
		// instruction — discard them (no execution, no dangling tool_calls)
		// and send exactly one fallback request the old way (no tools) so
		// the turn always ends. forcedFallbackOnce guarantees ≤1 fallback.
		// The fallback flows through the normal store below (appendConv +
		// forceFinish break) — its text becomes the final answer and its
		// tool calls are discarded by the forceFinish discard at line ~340.
		if forceFinish && len(msg.ToolCalls) > 0 && !forcedFallbackOnce {
			forcedFallbackOnce = true
			msg.ToolCalls = nil
			// This msg is intentionally NOT stored: dropping the forced
			// answer that contained tool calls keeps the transcript clean
			// (no dangling tool_calls without responses). The fallback's
			// text becomes the final answer via the normal store below.
			msgs2 := a.requestMessages()
			before2 := a.Client.UsageStamp()
			msg, err = a.Client.Stream(ctx, msgs2, nil, sink, rsink)
			if err != nil {
				a.RecordFailedStreamCost(before2, err)
				return "", false, err
			}
			a.RecordInferenceCost()
			msg.ToolCalls = nil
			// Fall through to the normal append/final/break path.
		}
		// Budget breach by THIS call: the cost is recorded above. The current
		// answer's text is kept, and any tool calls it carries are NOT executed:
		// the turn ends here so no further spend follows the breach. This does
		// not issue another request, so the overshoot is bounded by this call.
		budgetBreachedNow := !budgetStop && a.checkBudgetExhausted()
		if budgetBreachedNow {
			msg.ToolCalls = nil
			forceFinish = true
			a.stopReason = "cost_budget_exhausted"
		}
		if firstStream {
			// Retrieval telemetry for the user's query is set by this first call;
			// log a learn candidate if retrieval ran but coverage was low.
			attempted, maxScore, _ := a.Client.GroundingState()
			if a.maybeLogLearnCandidate(userText, attempted, maxScore) {
				// Store the normalised query so runTurn can decide whether to nudge.
				a.learnNudgePending = strings.Join(strings.Fields(wtools.UserQueryText(userText)), " ")
			}
			firstStream = false
		}
		if DerefStr(msg.Content) != "" {
			fmt.Fprintln(a.Out)
		}
		if forceFinish && !forcedFallbackOnce {
			// B2: tools are KEPT on the forced request (cache preservation).
			// A text answer ends the turn directly; a tool-call answer is
			// handled by the single fallback above. Discarding here is only
			// for the text path (no execution anyway since forceFinish
			// breaks below) — clear to avoid dangling tool_calls if the
			// answer was text-only it is already nil.
			msg.ToolCalls = nil
		}
		// Context pruning: the "prev" property was advertised in every
		// tool schema; strip it from the raw tool-call arguments BEFORE it
		// is stored (never reaches Conv or the wire) and bind the rating
		// to the previous round. Final-answer text rides the secondary
		// [[...]] channel and is stripped inside appendConv; the
		// returned final is stripped here for display parity.
		a.stripPrevFromMessage(&msg)
		// prev is OPTIONAL: the rating pass supersedes it as the primary
		// rating channel. stripPrevFromMessage binds prev when present and
		// counts replies without it (diagnostics only; no hint is added to
		// any tool result).
		a.appendConv(msg)
		final = a.stripFinalTags(DerefStr(msg.Content))

		// Layer 3 drain: flush any partial tag bytes buffered by the
		// stream sink so a tag split at the end of the stream is not
		// lost and accumulated leak bytes cannot build up.
		a.drainTagBuffer()

		if len(msg.ToolCalls) == 0 || forceFinish {
			// Phase 2: a genuine idle point is when the model produced
			// final text with NO tool calls AND async work is still actively running.
			// NOT a suspension when forceFinish stripped tools (limit/breaker backstop —
			// that is a definitive stop, not an idle). Return suspended so the
			// caller can wake on the next completion instead of ending the turn.
			suspended = !forceFinish && a.isIdle(len(msg.ToolCalls) == 0)
			if suspended {
				break
			}
			// Completed-but-undelivered async work (e.g. a Mashūra panel or
			// discovery subagent that finished during the model's stream) is
			// NOT a suspension condition — the work is done, it just needs
			// draining. Continue the loop so the inbox is drained at the top
			// of the next iteration and the model re-runs with the results.
			// This avoids a spurious "waiting" flash when the work completes
			// before the model finishes its answer.
			if !forceFinish && a.hasInboxContent() {
				continue
			}
			break
		}
		// Circuit breaker (checked pre-cap, on the raw tool result): a
		// ConfinePath rejection is deterministic per resolved path — it cannot
		// succeed on retry, so repeated hits on the SAME path (not the same
		// call; the model retries with varied quoting/tool/relative-vs-absolute
		// form) signal a doomed loop rather than progress, not a transient
		// failure worth spending the rest of MaxToolIterations on. Trips after
		// confinementBreakerThreshold distinct hits on one path.
		trackConfinement := func(result toolResult) {
			if !isConfinementError(result) {
				return
			}
			p := confinementPathQuoted(result.text)
			// A refusal on this session's OWN archive or spill directory is
			// not an unreachable path: the files exist and read_file and
			// search_files serve them. It must never end the turn as "stop
			// retrying" — the model is told which tool to use instead.
			if wtools.OwnToolCachePath(a.chatID(), p) {
				return
			}
			if confinementFailures[p] == 0 {
				confinementPaths = append(confinementPaths, p)
			}
			confinementFailures[p]++
			if confinementFailures[p] >= confinementBreakerThreshold {
				confinementTrip = true
			}
		}

		batchAllPureRead := len(msg.ToolCalls) > 0
		batchSawPureRead := false
		batchKeysCounted := map[string]bool{}
		batchKeySummary := map[string]string{}

		// finalizeToolResult runs the shared per-result bookkeeping on the main
		// goroutine: progress line, breaker check, cap/stub, trace, budget, Conv
		// append.
		// hint for the first result of this message when prev was missing
		finalizeToolResult := func(tc proxy.ToolCall, result toolResult, durMs int64) {
			effectiveTC := tc
			if effectiveTC.Function.Name == "call_tool" && a.Modules != nil {
				if unwrapped, gateErr := a.callToolGate(effectiveTC); gateErr == nil {
					effectiveTC = unwrapped
				}
			}
			effectiveName := effectiveTC.Function.Name

			if !isPureReadStagnationTool(effectiveName) {
				batchAllPureRead = false
			} else if toolResultStatus(result) != "declined" {
				batchSawPureRead = true
			}
			appendDupAdvisory := false
			if isEpochResetTool(effectiveName, result) {
				resetReadLoopEpoch()
				clear(batchKeysCounted)
				clear(batchKeySummary)
				batchAllPureRead = false
			} else if isTrackedReadLoopTool(effectiveName) && toolResultStatus(result) != "declined" {
				key := a.canonicalReadLoopKey(effectiveName, effectiveTC.Function.Arguments)
				batchKeySummary[key] = formatReadLoopCallSummary(effectiveName, effectiveTC.Function.Arguments)
				isSuppressed := strings.HasPrefix(result.text, "[duplicate read/search suppressed:")
				stamp := makeReadLoopOutputStamp(result.text)
				prevStamp, seenBefore := readCallOutputs[key]
				sameErrorClass := prevStamp.isError && stamp.isError

				// Intervening distinct target tracking: if enough distinct other targets
				// were queried since this key was last seen, reset its counter so legitimate
				// re-reads much later in a long turn after broad exploration are permitted,
				// while 2-file ping-pong loops (A->B->A->B) continue accumulating repeats.
				if seenBefore && len(readCallInterveningDistinct[key]) >= duplicateReadInterveningDistinctResetThreshold {
					readCallCounts[key] = 0
					delete(readCallInterveningDistinct, key)
				}

				// Update intervening distinct sets for all other keys seen in this epoch.
				for otherKey := range readCallOutputs {
					if otherKey != key {
						if readCallInterveningDistinct[otherKey] == nil {
							readCallInterveningDistinct[otherKey] = make(map[string]bool)
						}
						readCallInterveningDistinct[otherKey][key] = true
					}
				}
				readOnlyDistinctTargetsSeen[key] = true

				if isSuppressed || !seenBefore || prevStamp.hash == stamp.hash || sameErrorClass || result.dedupRefusal {
					// Count each key at most once per assistant iteration so an assistant
					// batch emitting parallel calls sees the first result + advisory note
					// before tripping on a subsequent iteration.
					if !batchKeysCounted[key] {
						batchKeysCounted[key] = true
						readCallCounts[key]++
						if readCallCounts[key] == 2 && !result.dedupRefusal {
							appendDupAdvisory = true
						}
					}
				} else {
					readCallCounts[key] = 1
					batchKeysCounted[key] = true
				}
				if !result.dedupRefusal && !isSuppressed {
					readCallOutputs[key] = stamp
				}
			}

			turnToolCount++
			if strings.HasPrefix(result.text, "ERROR:") {
				turnErrorCount++
			}
			switch tc.Function.Name {
			case "write", "edit_file", "write_file", "write_binary_file", "delete_file", "move_file":
				if result.ok && !strings.HasPrefix(result.text, "ERROR:") {
					turnEditCount++
				}
			}
			// One-line summary (path/command + result digest). Delivery differs
			// by consumer: the TUI path renders it from the ToolResultMsg event
			// below (routing the raw line through a.Out → MessageDelta fed it
			// into the markdown renderer, which mangled the ANSI styling codes
			// into literal "[2m…[0m" fragments). Subagent children have no
			// EventSink — their tab streams a.Out verbatim (ANSI-safe via
			// wrapAnsi) — so they keep the direct write.
			if a.IsSubagent {
				fmt.Fprintln(a.Out, Dim(toolLine(tc, result)))
			}

			// Emit the tool-result event: clears the TUI's running-tool
			// indicator and carries the user-facing summary + status.
			// Truncate the result at emission — the full result goes into the
			// transcript for the model; the event only needs enough text for
			// the indicator-clear match, not the full payload.
			addedLines, removedLines := toolLineDeltas(tc, result)
			a.sendEvent(ToolResultMsg{
				ToolCallID:   tc.ID,
				Name:         tc.Function.Name,
				Result:       Truncate(result.text, 2000),
				ToolLine:     toolLine(tc, result),
				Status:       toolResultStatus(result),
				DurationMs:   durMs,
				Target:       toolPrimaryArg(tc),
				AddedLines:   addedLines,
				RemovedLines: removedLines,
				ErrorSnippet: toolErrorSnippet(result),
			})

			// Count declined calls for the --result-json summary. A decline
			// is a result whose status is "declined" (the "[declined by
			// user]" marker), distinct from errors and successes. Guarded
			// by stateMu to match DeclinedCallCount's locking convention.
			if toolResultStatus(result) == "declined" {
				a.stateMu.Lock()
				a.declinedCalls++
				a.stateMu.Unlock()
			}

			// Check the RAW result (before CapOrStub can touch it) against the
			// path-confinement breaker — ConfinePath error text is short and
			// never capped, so this ordering is only for clarity/robustness.
			trackConfinement(result)
			a.observeStyleToolPath(tc.Function.Name, tc.Function.Arguments, result.ok)

			// Capture pre-cap size before CapOrStub so the trace reflects actual
			// tool output, not the truncated version the model sees.
			text := result.text
			preCapBytes := len(text)
			// The typed result (with the tool name carried for the cap
			// path and the authoritative ok flag for the reader gate) is
			// what the cap/stub gate consumes.
			cappedResult := result
			cappedResult.capToolName = tc.Function.Name
			// RawTools is LIVE — re-read under stateMu.RLock per tool result.
			a.stateMu.RLock()
			rawTools := a.RawTools
			a.stateMu.RUnlock()
			if !rawTools {
				text = a.capToolCallResult(ctx, tc, cappedResult, turnToolBytes)
				// After capping, if the result was spilled to disk, update the
				// dedup entry with the spill path so future dedup hits can
				// point the child at the recoverable content. Only updates an
				// existing entry — never creates one — so the parallel-block
				// path (which bypasses handleToolCall) doesn't populate the
				// cache. The extraction is inside !rawTools because RawTools
				// bypasses CapOrStub entirely — running it outside would
				// extract spill markers from arbitrary tool output text.
				if a.ToolCache != nil {
					key := a.toolDedupKey(tc.Function.Name, tc.Function.Arguments)
					if entry, ok := a.ToolCache[key]; ok && entry != nil {
						if sp := wtools.ExtractSpillPath(text); sp != "" {
							entry.spillPath = sp
						}
					}
				}
			}
			// Track the first iteration where turnBudgetStubbed fires, for the
			// stop-on-stub grace window. First stub wins (sentinel -1 = not yet).
			// Only meaningful for subagents; the parent has MaxToolIterations==0.
			if a.turnBudgetStubbed && a.turnBudgetStubbedIter < 0 {
				a.turnBudgetStubbedIter = iter
			}
			if a.Trace != nil {
				*traceToolCalls = append(*traceToolCalls, trace.ToolTrace{
					Name:         tc.Function.Name,
					PreCapBytes:  preCapBytes,
					PostCapBytes: len(text),
					Capped:       len(text) != preCapBytes,
				})
			}

			if appendDupAdvisory {
				text += duplicateReadAdvisoryNote
			}

			turnToolBytes += len(text)
			// dispatch_subagent(s) results carry durable on-disk summary paths.
			// Pin the tool message so the parent's compaction never dissolves
			// the breadcrumb — the model must always be able to read_file the
			// full structured findings from the path marker in the content.
			pinned := wtools.IsSubagentResult(tc.Function.Name)
			// load_module results carry tool schemas the model needs to
			// call deferred tools — pin them so eviction never removes
			// the schemas while the module is still loaded.
			if tc.Function.Name == "load_module" {
				pinned = true
			}
			// Skill suggestion (Part B1+B2): feed the tracker. Since 0.4.4 (D2)
			// the returned text is always the unchanged tool result; the
			// suggestion is a status notice at turn end, never in-band.
			text = a.appendSkillHint(tc.Function.Name, result.ok, text)
			// A queued module announcement rides on the next tool result
			// as a clearly marked part, never as its own user-role
			// message (Block 4, Stage 1 fixes round 2): the text is
			// server-derived and must not carry user authority. If a
			// turn has no tool result it waits for the next one.
			if ann := a.takeModuleAnnouncement(); ann != "" {
				text += "\n\n[module announcement]\n" + ann
			}
			a.appendConv(proxy.Message{
				Role:       "tool",
				ToolCallID: tc.ID,
				Name:       tc.Function.Name,
				Content:    StrPtr(text),
				Pinned:     pinned,
			})
		}

		// Walk tool calls in order. A maximal contiguous run of ≥2
		// dispatch_subagent calls executes concurrently (bounded — see
		// runParallelSubagentBlock); everything else, including single
		// dispatches, runs sequentially exactly as before. Non-subagent tools
		// act as ordering barriers: [dispatch, shell, dispatch] never runs the
		// second dispatch before the shell. Results are finalized in original
		// call order either way, so every tool_call_id is answered in sequence.
		var endTurn bool
		for ti := 0; ti < len(msg.ToolCalls); {
			tc := msg.ToolCalls[ti]
			tj := ti
			for tj < len(msg.ToolCalls) && msg.ToolCalls[tj].Function.Name == "dispatch_subagent" {
				tj++
			}
			if tj-ti >= 2 {
				block := msg.ToolCalls[ti:tj]
				startBlock := time.Now()
				// Phase 1: runParallelSubagentBlock routes pure-discovery
				// blocks through the async funnel and runs mixed/non-discovery blocks
				// synchronously. Returns one result per call in block order.
				blockResults := a.runParallelSubagentBlock(ctx, block)
				durBlock := time.Since(startBlock).Milliseconds()
				if durBlock < 0 {
					durBlock = 0
				}
				for bi, btc := range block {
					br := stringToToolResult(blockResults[bi])
					a.captureToolTrace(btc, br)
					a.recordRecentTrace(btc, br)
					finalizeToolResult(btc, br, durBlock)
				}
				ti = tj
				continue
			}
			startSingle := time.Now()
			var result toolResult
			singleEffTC := tc
			if singleEffTC.Function.Name == "call_tool" && a.Modules != nil {
				if unwrapped, gateErr := a.callToolGate(tc); gateErr == nil {
					singleEffTC = unwrapped
				}
			}
			singleEffName := singleEffTC.Function.Name
			if isTrackedReadLoopTool(singleEffName) {
				singleKey := a.canonicalReadLoopKey(singleEffName, singleEffTC.Function.Arguments)
				if readCallCounts[singleKey] >= duplicateSoftInterceptThreshold && readCallCounts[singleKey] < duplicateLoopThreshold {
					result = toolResult{
						ok:   true,
						text: duplicateReadSuppressedMessage(singleEffName),
					}
				}
			}
			if result.text == "" {
				result = a.handleToolCall(ctx, tc)
			}
			durSingle := time.Since(startSingle).Milliseconds()
			if durSingle < 0 {
				durSingle = 0
			}
			if result.text == waitForCompletionToken {
				wantsSuspend = true
			}
			endTurn = endTurn || result.endTurn
			finalizeToolResult(tc, result, durSingle)
			ti++
			if endTurn {
				if ti < len(msg.ToolCalls) {
					skipped := make([]proxy.Message, 0, len(msg.ToolCalls)-ti)
					for _, pending := range msg.ToolCalls[ti:] {
						skipText := "ERROR: tool call skipped after finalize_goal ended the invocation"
						skipped = append(skipped, proxy.Message{
							Role:       "tool",
							ToolCallID: pending.ID,
							Name:       pending.Function.Name,
							Content:    StrPtr(skipText),
						})
						if a.Trace != nil {
							*traceToolCalls = append(*traceToolCalls, trace.ToolTrace{
								Name:         pending.Function.Name,
								PreCapBytes:  len(skipText),
								PostCapBytes: len(skipText),
								Capped:       false,
							})
						}
					}
					a.appendConv(skipped...)
				}
				break
			}
		}
		if endTurn {
			break
		}
		var trippedKey string
		var trippedCount int
		if a.Cfg.MaxToolIterations == 0 || a.Cfg.MaxToolIterations > duplicateLoopThreshold+1 {
			for k := range batchKeysCounted {
				if cnt := readCallCounts[k]; cnt >= duplicateLoopThreshold && cnt > trippedCount {
					trippedKey = k
					trippedCount = cnt
				}
			}
		}
		if trippedKey != "" {
			loopBreakerTrip = true
			loopBreakerReason = "duplicate_call"
			loopBreakerCallSummary = batchKeySummary[trippedKey]
			loopBreakerCallCount = trippedCount
		} else if batchAllPureRead && batchSawPureRead && !wantsSuspend {
			consecutiveReadOnlyIters++
			if a.Cfg.MaxToolIterations == 0 {
				limit := a.effectiveReadStagnationLimit()
				if limit > 0 {
					effectiveLimit := limit
					// If running at the default parent limit (60) or higher, award
					// bonus headroom for discovering distinct targets up to the hard ceiling.
					// If the caller explicitly configured a small test override (limit < 60),
					// respect that exact limit so unit test fixtures behave deterministically.
					if limit >= parentReadStagnationLimit {
						distinctCount := len(readOnlyDistinctTargetsSeen)
						if distinctCount > limit/2 {
							bonus := distinctCount - (limit / 2)
							effectiveLimit += bonus
							if effectiveLimit > parentReadStagnationHardCeiling {
								effectiveLimit = parentReadStagnationHardCeiling
							}
						}
					}

					if consecutiveReadOnlyIters >= effectiveLimit {
						loopBreakerTrip = true
						loopBreakerReason = "read_stagnation"
					} else if warnAt := readStagnationWarnThreshold(effectiveLimit); warnAt > 0 && consecutiveReadOnlyIters == warnAt && !stagnationWarnedInEpoch {
						stagnationWarnedInEpoch = true
						a.convMu.Lock()
						for idx := len(a.Conv) - 1; idx >= 0; idx-- {
							if a.Conv[idx].Role == "tool" && a.Conv[idx].Content != nil {
								updated := *a.Conv[idx].Content + readStagnationWarningNote(consecutiveReadOnlyIters, effectiveLimit-consecutiveReadOnlyIters)
								a.Conv[idx].Content = &updated
								break
							}
						}
						a.convMu.Unlock()
					}
				}
			}
		}
		// Phase 2: wait_for_completion hands control back. If the model
		// explicitly requested a wait and async work is pending, suspend so the
		// caller awaits a completion and resumes (instead of ending or spinning).
		if wantsSuspend && a.countActiveAsyncOps() > 0 {
			suspended = true
			break
		}
		// After a round of tool calls, offer mashura__debug if the rolling trace
		// shows a struggle signal. In auto-counsel mode this fires the call
		// directly (up to MaxCounsel times); otherwise it only prints a hint.
		a.maybeSuggestDebug(ctx)
		// Mid-turn collapse runs once per request, at the top of the loop
		// (see the in-loop placement above). Running it here as well made
		// every pass evaluate the same boundary twice.
	}
	modelName := ""
	if a.Client != nil {
		modelName = a.Client.Model
	}
	diag.Printf("agent: turn done model=%s iters=%d tools=%d errors=%d edits=%d suspended=%v elapsed_ms=%d\n", modelName, a.toolIterations, turnToolCount, turnErrorCount, turnEditCount, suspended, time.Since(turnStart).Milliseconds())
	return final, suspended, nil
}

// finalizeTurn runs post-loop cleanup: compaction, hard-max enforcement, and
// context pressure warning. Called after the stream loop completes successfully.
func (a *App) finalizeTurn(ctx context.Context) {
	// Long-session mode: collapse finished turns BEFORE eviction and Compact.
	// This must run first so the just-finished working set doesn't count
	// toward compactAt and trigger compaction before it can be collapsed.
	a.collapseFinishedTurns()

	// Round pruning: once per request, alongside collapse — prune lowest-
	// value rounds when the projected size exceeds context_prune_at × hard
	// max. The in-loop check (streamTurn) is the primary trigger; this is
	// the request-boundary backstop.
	a.pruneCheck()

	// Proactively evict stale tool results before compaction. This prevents
	// verbose old tool output from consuming context budget between turns
	// even when the transcript hasn't reached CompactAt. Compact() also
	// evicts, but doing it here first means the size check might pass and
	// avoid a summarizer call entirely.
	a.evictStaleToolResults()
	ok, err := a.Compact(ctx, a.summarizeFn(), false)
	if err != nil {
		// Warn once per session on compaction failure — the hot path falls
		// to lossy enforceHardMax, but the operator should know.
		if !a.compactFailed {
			a.compactFailed = true
			fmt.Fprintln(a.Out, Yellow("⚠ compaction failed: "+err.Error()+" — falling to hard-max enforcement"))
		}
	} else if ok {
		fmt.Fprintln(a.Out, Dim("· compacted earlier turns into a summary"+a.lastCompactNote))
	}
	_, _, hm := a.activeThresholds()
	a.enforceHardMax(ctx, hm)
	a.WarnContextPressure()
}
