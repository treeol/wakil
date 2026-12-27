package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/counsel"
	"github.com/treeol/wakil/internal/diag"
	"github.com/treeol/wakil/internal/proxy"
	"github.com/treeol/wakil/internal/safe"
	"github.com/treeol/wakil/internal/workflow"
)

// oracleEndpointHook is the test-only hook that re-points the Mashūra
// transport at a test server. It is set by tests (never from config, env or
// flags) and read only by transportClient; requests through it still pass
// ApplyPolicy exactly like production requests.
var oracleEndpointHook string

// SetOracleEndpointHook registers the test-only Mashūra transport endpoint.
// It is package-scoped (not per-App) so tests in other packages can reach
// the same hook; production code never calls it.
func SetOracleEndpointHook(url string) {
	oracleEndpointHook = url
}

// transportClient returns the single transport for Mashūra calls. The
// session's proxy client carries the OpenRouter origin, so Mashūra calls
// always target OpenRouter regardless of the session's main endpoint.
// Tests that inject an endpoint via SetOracleEndpointHook get a client for
// that endpoint (the explicit test hook, never used in production).
func (a *App) transportClient() *proxy.Client {
	if a.Client != nil {
		if oracleEndpointHook != "" {
			c := a.Client.CloneForBaseURL(oracleEndpointHook)
			return c
		}
		c := a.Client.CloneForBaseURL("https://openrouter.ai/api/v1/chat/completions")
		return c
	}
	if oracleEndpointHook != "" {
		return &proxy.Client{BaseURL: oracleEndpointHook, ZDR: a.EffectiveZDR(), Region: a.EffectiveRegion(), TrustedLocalHosts: a.Cfg.TrustedLocalHosts}
	}
	return &proxy.Client{BaseURL: "https://openrouter.ai/api/v1/chat/completions", ZDR: a.EffectiveZDR(), Region: a.EffectiveRegion(), TrustedLocalHosts: a.Cfg.TrustedLocalHosts}
}

// Mashūra counsel tools. Each
// tool differs only in how Wakil deterministically assembles the briefing from
// authoritative, Wakil-known context. The model supplies intent; Wakil supplies
// the truth — counsel quality tracks briefing quality, not question phrasing.
//
// They are explicit-call only (the model chooses which), every one is gated
// through the normal confirm flow (auto-approved in /auto mode like other tool
// calls, with a visible ⚡ auto note carrying panel/question/briefing), all share
// the same timeout/cost config and the same shown-vs-recalled honesty
// (oracleSystemPrompt), and each validates fail-closed (missing required
// intent → ERROR, no call made).

const (
	// Source-reading limits. Wakil reads paths from disk; the model never pastes
	// content. Nothing read is ever clipped: a source is included whole, or the
	// call fails loudly (the reviewer dispatcher then sends whole / in labelled
	// parts / errors against the model's real context window).
	mashuraDirFileCap     = 20      // max source files expanded from one directory (more = error, never a silent subset)
	mashuraBriefingSanity = 8 << 20 // absolute sanity bound on one briefing (bytes); above it the call fails

	// mashuraDebugTraceK is how many recent tool calls a debug briefing includes.
	mashuraDebugTraceK = 8
	// mashuraCheckMaxTokens is the default cap for the lightweight check tool when
	// no per-tool override is configured — far less than a full review.
	mashuraCheckMaxTokens = 1024
)

// PathRange selects a line span of a file to include in a briefing.
// StartLine and EndLine are 1-indexed and inclusive; 0 means start/end of file.
type PathRange struct {
	Path      string `json:"path"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
}

// mashuraSourceMeta is the read receipt for one file sent to the oracle.
type mashuraSourceMeta struct {
	Path  string
	Bytes int
	Lines int // lines shown
	Total int // total lines in file
}

// binaryExts are file extensions Wakil skips during directory expansion.
var binaryExts = map[string]bool{
	".o": true, ".a": true, ".so": true, ".dylib": true, ".exe": true,
	".bin": true, ".pyc": true, ".class": true, ".jar": true, ".wasm": true,
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".ico": true,
	".mp4": true, ".mp3": true, ".wav": true, ".pdf": true,
	".zip": true, ".tar": true, ".gz": true, ".tgz": true, ".bz2": true,
}

// mashuraToolDefs returns the four counsel tool definitions, advertised together
// by buildTools when OracleEnabled and the API key is present. Intentionally
// absent from discoveryTools so subagents never receive them.
func mashuraToolDefs() []proxy.Tool {
	str := func(desc string) map[string]interface{} {
		return map[string]interface{}{"type": "string", "description": desc}
	}
	strArr := func(desc string) map[string]interface{} {
		return map[string]interface{}{
			"type":        "array",
			"items":       map[string]interface{}{"type": "string"},
			"description": desc,
		}
	}
	obj := func(props map[string]interface{}, required ...string) json.RawMessage {
		m := map[string]interface{}{"type": "object", "properties": props}
		if len(required) > 0 {
			m["required"] = required
		}
		b, _ := json.Marshal(m)
		return b
	}
	tool := func(name, desc string, params json.RawMessage) proxy.Tool {
		return proxy.Tool{Type: "function", Function: proxy.ToolFunction{Name: name, Description: desc, Parameters: params}}
	}
	const shared = " Counsel from a more capable external AI; use sparingly — the call is gated and costs money, and the answer is an OPINION to evaluate, not ground truth. Wakil attaches the authoritative context (task, phase, recent step log, named files) automatically — you supply only the intent, never paste what Wakil can read."

	panelParam := str("Optional: named panel to use for this call (overrides the default panel configured for this tool). Omit unless the user explicitly named a panel.")
	pathsParam := strArr("Optional: file or directory paths for Wakil to read from disk and attach as sources. Wakil reads current bytes — never paste content yourself.")
	commitRangeParam := str("Optional: a git revision range (e.g. \"a..b\", \"HEAD~3\", or a single ref) whose `git diff` Wakil attaches as one source block. Use this to review a COMMIT RANGE rather than the files' current (HEAD) contents.")
	pathRangesParam := map[string]interface{}{
		"type":        "array",
		"description": "Optional: line ranges to read. Each selects a span of one file — use when only part of a large file is relevant.",
		"items": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"path":       map[string]interface{}{"type": "string", "description": "File path"},
				"start_line": map[string]interface{}{"type": "integer", "description": "First line (1-indexed; omit for file start)"},
				"end_line":   map[string]interface{}{"type": "integer", "description": "Last line inclusive (1-indexed; omit for file end)"},
			},
			"required": []interface{}{"path"},
		},
	}
	return []proxy.Tool{
		tool("mashura__review",
			"Get counsel on the current plan and work against the task. Wakil reads the named paths from disk and attaches them alongside task, findings, plan, and step log."+shared,
			obj(map[string]interface{}{
				"focus":        str("Optional: what to focus the review on. Defaults to a full review against the task."),
				"paths":        pathsParam,
				"path_ranges":  pathRangesParam,
				"commit_range": commitRangeParam,
				"panel":        panelParam,
			})),
		tool("mashura__debug",
			"Diagnose the root cause of a failure. Wakil reads the named paths from disk and attaches them alongside the recent tool calls."+shared,
			obj(map[string]interface{}{
				"symptom":      str("What is going wrong — the error, the unexpected behavior, and what you expected instead."),
				"paths":        pathsParam,
				"path_ranges":  pathRangesParam,
				"commit_range": commitRangeParam,
				"panel":        panelParam,
			}, "symptom")),
		tool("mashura__decide",
			"Get counsel on a decision. Wakil attaches the task and findings as the constraints the decision lives under."+shared,
			obj(map[string]interface{}{
				"question":     str("The decision to make."),
				"options":      str("The options you are weighing, one per line or comma-separated."),
				"paths":        pathsParam,
				"path_ranges":  pathRangesParam,
				"commit_range": commitRangeParam,
				"panel":        panelParam,
			}, "question", "options")),
		tool("mashura__check",
			"Lightweight single-claim verification — cheaper and lower max_tokens than a full review. Wakil reads the evidence files from disk."+shared,
			obj(map[string]interface{}{
				"claim":             str("One sentence saying what must hold for the text under review."),
				"text_under_review": str("The exact text whose accuracy should be checked, copied verbatim: the summary, report section, table or statement itself. The reviewers see only this text, the claim and the sources; nothing else from the conversation reaches them. If the claim is itself the complete statement to check, repeat it here."),
				"paths":             pathsParam,
				"path_ranges":       pathRangesParam,
				"commit_range":      commitRangeParam,
				"panel":             panelParam,
			}, "claim", "text_under_review")),
	}
}

// handleMashura dispatches a mashura__* tool call: it parses the tool-specific
// args, resolves the target panel (from config + optional per-call override),
// gates the entire panel with a single confirm prompt, and returns a PLACEHOLDER
// immediately — the panel runs on a worker goroutine and its result
// is injected into the conversation before the next model request, or can be
// retrieved early via check_pending. Cost is committed at worker terminal
// completion; grounding is committed at delivery (drain/check_pending) — both
// exactly once.
//
// Fallbacks that keep the call synchronous (loudly): the async registry is full
// (asyncMaxActive reached) or stopping. Auto-counsel (maybeSuggestDebug) uses
// runMashuraCore directly with sync=true — its assistant+tool-pair injection
// and cap semantics are unchanged.
func (a *App) handleMashura(ctx context.Context, name string, tc proxy.ToolCall) string {
	// Subagents keep today's synchronous behavior — they have no turn loop to
	// deliver async completions into.
	return a.runMashuraCore(ctx, name, tc, a.IsSubagent)
}

// autoCounselResultHeader is the marker text every automatic-counsel
// result given to the model carries: it states that Wakil started the
// round automatically and the model did not call it. This keeps the
// provenance honest in transcripts — in manual tests the model reported
// "I called mashura__debug myself, which broke your rule". The bound
// header (autoCounselHeader) fills in the counts; detection sites match
// on this prefix so a bound header is always recognised.
const autoCounselResultHeader = "[automatic mashura round"

// autoCounselPrefix opens autoCounselHeader; the resume title rules skip user
// messages that start with it.
const autoCounselPrefix = "[automatic mashura round "

// autoCounselHeader builds the injected header for one automatic round,
// naming the round number, the panel size and the cap in plain words
// ("one automatic round, two panel members"). Both counts come from the
// same values that fill the console announce ("round %d of %d", "%d
// members"), so the model-facing and console lines cannot disagree.
func autoCounselHeader(round, members, cap int) string {
	memberNoun := "panel members"
	if members == 1 {
		memberNoun = "panel member"
	}
	return autoCounselPrefix + countPhrase(round) +
		" — Wakil started this round automatically; you did not call it · " +
		countPhrase(members) + " " + memberNoun + ", cap " + fmt.Sprintf("%d", cap) + " per turn]\n\n"
}

// countPhrase renders a small positive count as a word ("one", "two", …)
// or as a number for larger values, for use in plain-language headers.
func countPhrase(n int) string {
	switch n {
	case 1:
		return "one"
	case 2:
		return "two"
	case 3:
		return "three"
	case 4:
		return "four"
	case 5:
		return "five"
	default:
		return fmt.Sprintf("%d", n)
	}
}

// magicToolCallPrefix marks tool calls injected by Wakil itself rather
// than by the model (automatic Mashūra rounds). Any prefix the model
// cannot produce — tool-call ids are model-chosen only between rounds —
// is honest in the transcript: no assistant message on the wire carries
// these ids as model output. The collapse note attributes such rounds
// separately from the model's own tool calls.
const magicToolCallPrefix = "wakil-auto-"

// mashuraEgressHost is the consent key for the Mashūra host. Every Mashūra
// call targets OpenRouter (transportClient, mashura.go:40-53).
const mashuraEgressHost = "openrouter"

// mashuraEgressConsent asks the user for consent to send to the Mashūra
// host, through the same "external_backend" Confirm surface the main loop's
// egress gate uses. It records consent in the session set on approval and
// returns whether sending is allowed. The prompt always fires — even in
// /auto mode — so an un-consented send can never slip through silently.
func (a *App) mashuraEgressConsent() bool {
	return a.mashuraEgressConsentForHost(mashuraEgressHost)
}

// GrantBackendConsentForTest is a test bridge: grants session consent for a
// backend without going through the Confirm surface.
func (a *App) GrantBackendConsentForTest(backend string) {
	a.grantBackendConsent(backend)
}

// runMashuraCore is the shared mashūra execution path. sync=true runs the
// panel inline and returns the formatted result (auto-counsel, registry-full
// fallback, subagents); sync=false enqueues the panel on the async registry
// and returns a placeholder pointing at the op id.
func (a *App) runMashuraCore(ctx context.Context, name string, tc proxy.ToolCall, sync bool) string {
	// Consume the auto-counsel skip-gate flag BEFORE any code that can return
	// early with an error. Previously this was consumed after resolvePanel and
	// mashuraPanelKeys, which meant a panel/key error would skip the clearing
	// and leave the flag set for the next call — a leak that could bypass the
	// confirm gate on a subsequent unrelated call. Moving it to the very first
	// line guarantees the flag is always consumed exactly once per invocation,
	// regardless of which error path is taken.
	skipGate := a.autoCounselSkipGate
	a.autoCounselSkipGate = false
	// Automatic struggle rounds are single-pass at every level: no debate
	// round 2. Reasoning effort still follows the level (mashuraReasoningFor
	// is untouched). Requested rounds (handleMashura) are unaffected.
	forceSinglePass := a.autoCounselSinglePass
	a.autoCounselSinglePass = false

	// Resolve the panel config and preflight API keys BEFORE any tool-specific
	// work (briefing build reads sources from disk). An unavailable selection
	// must fail with zero source reads — previously the briefing was assembled
	// first, wasting evidence gathering on a call that could never run.
	panelOverride := mashuraPanelArg(tc)
	// Effective-level off (new block): refuse before any source reads.
	if a.Cfg.Mashura != nil {
		if level, _, _ := a.effectiveMashura(strings.TrimPrefix(name, "mashura__")); level == config.MashuraLevelOff {
			return "ERROR: Mashūra is off — set the mashura level to low, medium, or high in config, or run /mashura <level> in this repo"
		}
	}
	panelName, panel, panelOK := a.resolvePanel(name, panelOverride)
	if !panelOK {
		return "ERROR: panel " + panelName + " not found or has no models"
	}
	apiKeys, keyErr := a.mashuraPanelKeys(panel)
	if keyErr != nil {
		return "ERROR: " + a.mashuraKeyErrorMessage(name, panelName, keyErr)
	}

	// Egress consent: every external provider host targeted by the panel must be
	// consented in this session — even in /auto mode. A declined host blocks the
	// entire panel before any source reads so no evidence is gathered or sent.
	if declinedHost, ok := a.mashuraEgressConsentForPanel(panel); !ok {
		return "ERROR: " + mashuraEgressBlockedMessageFor(declinedHost)
	}

	var question, briefing string
	var receipts []mashuraSourceMeta
	var err error
	switch name {
	case "mashura__debug":
		question, briefing, receipts, err = a.mashuraDebug(ctx, tc)
	case "mashura__decide":
		question, briefing, receipts, err = a.mashuraDecide(ctx, tc)
	case "mashura__check":
		question, briefing, receipts, err = a.mashuraCheck(ctx, tc)
	default: // mashura__review
		question, briefing, receipts, err = a.mashuraReview(ctx, tc)
	}
	if err != nil {
		return "ERROR: " + err.Error()
	}
	if err := mashuraCheckSize(briefing); err != nil {
		return "ERROR: " + err.Error()
	}

	maxTokens := a.mashuraMaxTokensFor(name)
	detail := counsel.PanelDetail(panelName, panel.Models, panel.Mode, question, briefing, panel.ServerTools)
	// Fail-closed: a nil Confirm must never silently bypass the gate. Production
	// wiring (TUI, headless, host turn) always sets Confirm; nil here is a
	// wiring bug and an error is the correct outcome — a panic would also be
	// acceptable, but an ERROR string keeps the tool-result contract uniform.
	if !skipGate {
		if a.Confirm == nil {
			return "ERROR: no confirmer configured — refusing to send to external AI (wiring bug)"
		}
		if !a.Confirm(name, "Send to external AI?", detail, false) {
			return "[declined by user]"
		}
	}

	// Log read receipts now that the user approved (pre-panel, post-gate).
	a.mashuraLogReceipts(ctx, receipts)

	// Run panel.
	// Keys, briefing snapshot, and config are captured NOW (issue time) — the
	// worker sends exactly what was approved (TOCTOU bound by the pre-gate
	// briefing build).
	ccfg := counsel.PanelCallConfig{
		MaxTokens:          maxTokens,
		TimeoutSeconds:     a.Cfg.OracleTimeoutSeconds,
		GoogleBaseURL:      a.mashuraGoogleBaseURL(),
		ServerTools:        panel.ServerTools,
		WebSearchEngine:    panel.WebSearchEngine,
		ServerToolMaxCalls: panel.ServerToolMaxCalls,
		Transport:          a.transportClient(),
		// MinAnswerTokens 0 → dispatcher floor 4096 for every tool (incl.
		// check). Reasoning is the role default (check: low, no max_tokens);
		// its budget (2048) is stored as the reserve the dispatcher subtracts
		// from usable so the additive wire total fits the window.
		ModelLimits:           a.mashuraModelLimits(),
		MinAnswerTokens:       a.mashuraMinAnswerTokens(name),
		Reasoning:             a.mashuraReasoningFor(name),
		ReasoningBudgetTokens: config.ReasoningBudgetFor(a.mashuraReasoningFor(name)),
		ReviewBudgetUSD:       a.Cfg.MashuraReviewBudgetUSD,
		SessionBudgetUSD:      a.BudgetUSD,
		SessionCostFunc:       func() float64 { return a.SessionCostTotal() },
	}
	models, mode := panel.Models, panel.Mode
	// With the new block present, debate is chosen by the level (high only);
	// the panel's legacy mode is ignored there. An automatic struggle round
	// (forceSinglePass) never debates, at any level: pin mode to a single
	// pass so a legacy debate panel cannot debate while the announcement
	// says "single pass".
	if forceSinglePass {
		mode = "panel"
	} else if a.Cfg.Mashura != nil {
		if level, _, _ := a.effectiveMashura(strings.TrimPrefix(name, "mashura__")); config.LevelDebate(level) {
			mode = "debate"
		}
	}

	if sync {
		results := counsel.RunPanel(ctx, models, mode, question, briefing, ccfg, apiKeys)
		printMashuraPanelOutcome(a, results)
		a.recordMashuraResults(results)
		a.lastPanelVoid = counsel.AnyVoid(results)
		return counsel.FormatPanelResult(results)
	}

	op, reason := a.enqueueAsyncOpJob(name, panelName, a.mashuraCallTimeout(mode), func(opID, originChatID string) (string, []counselUsageRec, []string, error) {
		// Detached from the turn context on purpose: the paid call was approved
		// and should complete even if the turn is cancelled (D-4;
		// cancellation support is a follow-up). Layer the provider timeout using
		// the SAME authoritative value the watchdog uses (mashuraTimeout), so a
		// "0 = no timeout" config still yields the bounded default — a hung panel
		// can never run unbounded. Debate mode gets 2× up front so
		// runDebate's derived 2× wall-time deadline isn't clipped to 1×.
		callCtx, cancel := context.WithTimeout(context.Background(), a.mashuraCallTimeout(mode))
		defer cancel()

		// Live progress: a bounded, drop-on-full status channel + a SINGLE
		// forwarder goroutine drain it to sendEvent. This decouples the paid
		// panel call from a blocked/stalled Bubble Tea sink: a member goroutine
		// does a non-blocking channel push, so it can never block wg.Wait /
		// terminalization / slot release (mirrors the Phase 1 publishAsyncOp
		// "UI must not stall the async slot" invariant). The single forwarder
		// preserves per-op FIFO.
		//
		// After RunPanel returns we close the channel and WAIT for the forwarder
		// under a bound (asyncJobChunkDrainMax). In the normal case all Chunk
		// sends complete before terminalization (before publishAsyncOp's Done).
		// If the sink is wedged (Program.Send blocks past the bound), we abandon
		// the remaining drain and terminalize anyway — the TUI's t.done guard
		// already discards any Chunk that arrives after Done, so this satisfies
		// "UI can never stall terminalization" while preserving Chunk-before-Done
		// ordering for every Chunk the sink actually accepted.
		type statusMsg struct {
			round int
			model string
			kind  counsel.PanelMemberEventKind
		}
		const statusCap = 256
		chunks := make(chan statusMsg, statusCap)
		fwdClosed := make(chan struct{})
		safe.Go("mashura-chunk-fwd", func() {
			defer close(fwdClosed)
			for sm := range chunks {
				line := renderAsyncJobChunkText(counsel.PanelMemberEvent{Round: sm.round, Model: sm.model, Kind: sm.kind})
				if line == "" {
					continue // unknown/reserved kind — skip, no garbage status line
				}
				// Record the chunk time for the async heartbeat's liveness check.
				// Look up the op by ID (the forwarder runs concurrently with the
				// worker; the op is guaranteed to exist because the forwarder is
				// closed before the worker terminalizes).
				a.asyncMu.Lock()
				chunkOp := a.asyncOps[opID]
				a.asyncMu.Unlock()
				if chunkOp != nil {
					chunkOp.mu.Lock()
					chunkOp.lastChunkAt = time.Now()
					chunkOp.mu.Unlock()
					a.touchMashuraWatchdog(chunkOp)
				}
				a.sendEvent(AsyncJobChunkMsg{OpID: opID, OriginChatID: originChatID, Text: line})
			}
		})
		// Ensure cleanup on ANY path (including a panic in RunPanel/assembly):
		// close the channel, then wait for the forwarder ONLY under a bound.
		// If the sink is wedged (Program.Send blocks) we do NOT wait further —
		// abandoning here guarantees a stuck UI can never stall terminalization
		// or the async slot. The forwarder goroutine may remain blocked in the
		// sink (expendable UI telemetry); any Chunk it eventually delivers is
		// dropped by the TUI's done guard. There is deliberately NO
		// fwdDone.Wait() after the timeout — that would reintroduce the stall.
		defer func() {
			close(chunks)
			select {
			case <-fwdClosed:
				// Forwarder drained; every accepted Chunk was sent before Done.
			case <-time.After(asyncJobChunkDrainMax):
				// Sink wedged — abandon remaining chunks without waiting.
			}
		}()
		// Set the observer on a COPY of ccfg (never mutates the caller's ccfg,
		// so the synchronous fallback below reusing ccfg emits NO chunks).
		liveCfg := ccfg
		liveCfg.OnMemberEvent = func(ev counsel.PanelMemberEvent) {
			// Non-blocking push; drop on full (chunks are ephemeral telemetry).
			sm := statusMsg{round: ev.Round, model: ev.Model, kind: ev.Kind}
			select {
			case chunks <- sm:
			default:
			}
		}

		results := counsel.RunPanel(callCtx, models, mode, question, briefing, liveCfg, apiKeys)
		printMashuraPanelOutcome(a, results)
		// Deferred cleanup (close + bounded drain) runs here on the way out,
		// guaranteeing all accepted Chunk sends happen-before terminalization.

		recs := make([]counselUsageRec, 0, len(results))
		var okModels []string
		allErr := true
		for _, r := range results {
			recs = append(recs, counselUsageRec{Model: r.Model, Usage: r.Usage})
			if r.Err == nil {
				okModels = append(okModels, r.Model)
				allErr = false
			}
		}
		if allErr && len(results) > 0 {
			if counsel.AnyVoid(results) {
				return counsel.FormatPanelResult(results), recs, okModels, fmt.Errorf("round NOT COMPLETED: VOID reply (see result) — not a review round, not \"no findings\"")
			}
			return counsel.FormatPanelResult(results), recs, okModels, fmt.Errorf("all panel members failed (see check_pending result for details)")
		}
		return counsel.FormatPanelResult(results), recs, okModels, nil
	})
	if reason != "" {
		// Registry full or stopping — LOUD synchronous fallback (never
		// silent). Detached context: an approved paid call completes even if
		// the turn is cancelled, consistent with the async worker path.
		why := "async registry full"
		if reason == "stopping" {
			why = "session shutting down"
		}
		a.emitNotice(Dim("· " + why + " — running mashūra synchronously"))
		// Same bounded provider timeout as the async worker path (mashuraTimeout
		// never returns 0 — ), with the debate 2× up-front so runDebate's
		// derived 2× wall-time deadline isn't clipped to 1×.
		fbCtx, cancel := context.WithTimeout(context.Background(), a.mashuraCallTimeout(mode))
		defer cancel()
		results := counsel.RunPanel(fbCtx, models, mode, question, briefing, ccfg, apiKeys)
		printMashuraPanelOutcome(a, results)
		a.recordMashuraResults(results)
		a.lastPanelVoid = counsel.AnyVoid(results)
		return counsel.FormatPanelResult(results)
	}
	return fmt.Sprintf("queued as %s (%s, panel %s) — the panel is running now; once it completes, its result will be injected into context at the next model request while this turn continues. Keep working; call check_pending(%q) any time to retrieve it early.",
		op.id, name, panelName, op.id)
}

// printMashuraPanelOutcome prints one VOID line per VOID member, one
// NOT COMPLETED line per budget-stopped member (always, not debug-only),
// and the per-operation cost line, after every RunPanel call in
// runMashuraCore (sync branch, async worker, sync fallback branch).
//
// Every line goes through the notice path (emitNotice): the async worker
// calls this while the turn is still streaming, and a direct Fprintln on
// the shared output races the streamed answer (0.8.11 — the cost line was
// drawn on top of an expanded tool output).
func printMashuraPanelOutcome(a *App, results []counsel.PanelMemberResult) {
	if a == nil {
		return
	}
	for _, r := range results {
		if r.Void {
			a.emitNotice(counsel.VoidLine(r))
		}
		if r.BudgetStopped {
			a.emitNotice(fmt.Sprintf("NOT COMPLETED %s review budget reached — what was obtained is kept", r.PrefixedModel))
		}
	}
	a.emitNotice(counsel.PanelOpCostLine(results))
}

// recordMashuraResults commits cost + grounding for a synchronously-run panel
// (auto-counsel, registry-full fallback, subagents). Exactly mirrors the
// async drain path's commitAsyncEffects.
func (a *App) recordMashuraResults(results []counsel.PanelMemberResult) {
	// Record cost per model; add grounding entry per successful member.
	// Record usage even on error — providers bill for truncated/failed calls.
	for _, r := range results {
		a.RecordOracleCostFor(r.Model, r.Usage)
		if r.Err == nil {
			a.addExternalGrounding(proxy.GroundingEntry{Type: "oracle", Label: r.Model})
		}
	}
}

// mashuraModelLimits converts the mashura_models config to dispatcher limits.
// With the new config block present, per-model reasoning is ignored (the
// level owns reasoning); context_tokens/review_max_tokens stay live.
func (a *App) mashuraModelLimits() map[string]counsel.ModelLimits {
	if len(a.Cfg.MashuraModels) == 0 {
		return nil
	}
	out := make(map[string]counsel.ModelLimits, len(a.Cfg.MashuraModels))
	for k, v := range a.Cfg.MashuraModels {
		lim := counsel.ModelLimits{
			ContextTokens:   v.ContextTokens,
			ReviewMaxTokens: v.ReviewMaxTokens,
		}
		if a.Cfg.Mashura == nil {
			lim.Reasoning = v.Reasoning
		}
		out[k] = lim
	}
	return out
}

// mashuraMinAnswerTokens returns 0 for every tool, including check: the
// dispatcher's 4096 answer floor (defaultMinAnswerTokens) applies to all
// counsel tools, so check gets the same 4096 floor as a review. The check
// MaxTokens cap (mashuraCheckMaxTokens, 1024) still applies in
// mashuraMaxTokensFor; the floor only raises the dispatched answer budget
// (max(configuredMax, 4096)), so the wire max_tokens for check is at
// least 4096 plus any reasoning budget.
func (a *App) mashuraMinAnswerTokens(name string) int {
	return 0
}

// mashuraPanelArg extracts the optional "panel" field from a tool call's JSON
// arguments. Returns "" when absent or unparseable.
func mashuraPanelArg(tc proxy.ToolCall) string {
	var args struct {
		Panel string `json:"panel"`
	}
	_ = json.Unmarshal([]byte(tc.Function.Arguments), &args) // optional field
	return strings.TrimSpace(args.Panel)
}

// mashuraKeyErrorMessage enriches a panel key preflight failure with the panel
// name, credential-ready alternative panels, and an omission suggestion only
// when the no-override target would pass the same preflight. The goal is that
// a model (or human) can recover without guessing: the error names what failed
// and what would work. Only env var NAMES, panel names, and provider/model
// identifiers are disclosed — never key values. Alternatives are informational
// for the user; per the tool schema the model should not switch panels unless
// the user named one.
func (a *App) mashuraKeyErrorMessage(toolName, panelName string, keyErr error) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s (panel %q)", keyErr.Error(), panelName)

	// Collect panels whose required keys are all present (same preflight).
	ready := make([]string, 0, len(a.Cfg.MashuraPanels))
	for name, p := range a.Cfg.MashuraPanels {
		if len(p.Models) == 0 {
			continue
		}
		if _, err := a.mashuraPanelKeys(p); err == nil {
			ready = append(ready, name)
		}
	}
	sort.Strings(ready)
	if len(ready) > 0 {
		fmt.Fprintf(&sb, "; panels with keys available: %s (ask the user whether to switch)", strings.Join(ready, ", "))
	}

	// Suggest omitting the override only if the effective no-override target
	// passes preflight (and is not the failing panel itself — the tool mapping
	// may route to a panel other than the one the override named).
	if defName, defPanel, ok := a.resolvePanel(toolName, ""); ok && defName != panelName {
		if _, err := a.mashuraPanelKeys(defPanel); err == nil {
			fmt.Fprintf(&sb, "; if you did not intend to select this panel, retry without the panel override (would use %q)", defName)
		}
	}
	return sb.String()
}

// resolvePanel returns the panel name and config to use for a mashura tool call.
// Resolution order: explicit override → tool mapping in MashuraToolPanels → "default"
// panel → built-in single-model fallback using OracleModel/MashuraFallbackModel.
//
// An explicit override that names a nonexistent panel is an error (returns
// ok=false) — a typo in the panel argument should not silently fall back to a
// different panel. A missing tool-mapping target is also an error.
//
// The built-in fallback is provider-aware: it uses MashuraFallbackModel if set
// (must be explicitly prefixed, e.g. "openrouter:anthropic/claude-sonnet-4"),
// otherwise auto-detects based on which API key env var is set. This fixes the
// bug where OpenRouter-only users saw tools advertised but every call failed
// because the fallback hardcoded "anthropic:" + OracleModel.
func (a *App) resolvePanel(toolName, override string) (name string, panel config.MashuraPanelConfig, ok bool) {
	short := strings.TrimPrefix(toolName, "mashura__")
	// New config block: the effective members come from the level resolver
	// (lazy fallback — never frozen into a legacy "default" panel). The mode
	// is panel (debate added by runMashuraCore at high level). Legacy panels
	// are still honored for named overrides the model passes explicitly.
	if a.Cfg.Mashura != nil {
		if override != "" {
			if a.Cfg.MashuraPanels != nil {
				if p, exists := a.Cfg.MashuraPanels[override]; exists && len(p.Models) > 0 {
					// Legacy fusion mode was removed: a named fusion panel is
					// a normal panel (round-2 finding: must not fail with an
					// unknown-mode error from RunPanel).
					if p.Mode == "fusion" {
						p.Mode = "panel"
					}
					if p.Mode == "" {
						p.Mode = "panel"
					}
					return override, p, true
				}
			}
			// Explicit named panel that does not exist: fail closed.
			return override, config.MashuraPanelConfig{}, false
		}
		level, members, _ := a.effectiveMashura(short)
		if level == config.MashuraLevelOff {
			return "default", config.MashuraPanelConfig{}, false
		}
		if len(members) == 0 {
			return "default", config.MashuraPanelConfig{}, false
		}
		return "default", config.MashuraPanelConfig{Models: members, Mode: "panel"}, true
	}
	name = override
	if name == "" {
		if a.Cfg.MashuraToolPanels != nil {
			name = a.Cfg.MashuraToolPanels[short]
		}
	}
	// If an explicit name was provided (override or tool mapping), it must
	// resolve to a configured panel — UNLESS the name is "default", which
	// is eligible for the built-in fallback if no configured "default" panel
	// exists (so /mashura map review default works even without a configured
	// default panel). A typo like panel="resilient" still fails closed.
	if name != "" && name != "default" {
		if a.Cfg.MashuraPanels != nil {
			if p, exists := a.Cfg.MashuraPanels[name]; exists && len(p.Models) > 0 {
				if p.Mode == "" {
					p.Mode = "panel"
				}
				return name, p, true
			}
		}
		// Named panel not found or empty — fail-closed.
		return name, config.MashuraPanelConfig{}, false
	}
	// No override, no tool mapping, or name=="default" → try the "default" panel.
	if name == "" {
		name = "default"
	}
	if a.Cfg.MashuraPanels != nil {
		if p, exists := a.Cfg.MashuraPanels[name]; exists && len(p.Models) > 0 {
			if p.Mode == "" {
				p.Mode = "panel"
			}
			return name, p, true
		}
	}
	// Built-in fallback: provider-aware.
	model := a.fallbackModel()
	return name, config.MashuraPanelConfig{
		Models: []string{model},
		Mode:   "panel",
	}, true
}

// fallbackModel returns the prefixed model string for the built-in fallback
// panel when no "default" panel is configured. Resolution:
//  1. MashuraFallbackModel (config) if set — must be explicitly prefixed.
//  2. OracleModel if it already contains a provider prefix (anthropic: or
//     openrouter:).
//  3. If an OpenRouter credential resolves, use "openrouter:" + the
//     OpenRouter default model constant. Otherwise use "anthropic:" +
//     OracleModel (the credential check in mashuraPanelKeys will catch the
//     missing key and fail-closed).
func (a *App) fallbackModel() string {
	if fm := a.Cfg.MashuraFallbackModel; fm != "" {
		return fm
	}
	// If OracleModel already has a provider prefix (e.g. "openrouter:anthropic/..."),
	// use it as-is to avoid double-prefixing. We check for known prefixes rather
	// than any colon, because OpenRouter model IDs can contain colons in variant
	// suffixes (e.g. "anthropic/claude-sonnet-4:free").
	if strings.HasPrefix(a.Cfg.OracleModel, "anthropic:") || strings.HasPrefix(a.Cfg.OracleModel, "openrouter:") || strings.HasPrefix(a.Cfg.OracleModel, "google:") || strings.HasPrefix(a.Cfg.OracleModel, "gemini:") {
		return a.Cfg.OracleModel
	}
	if _, err := a.Cfg.ResolveOpenRouterCredential(); err == nil {
		return "openrouter:" + defaultOpenRouterModel
	}
	if _, err := a.Cfg.ResolveGoogleCredential(); err == nil {
		return "google:gemini-2.5-pro"
	}
	return "anthropic:" + a.Cfg.OracleModel
}

// defaultOpenRouterModel is the model used when auto-detecting an OpenRouter-only
// fallback and no explicit model is configured. It must be a valid OpenRouter
// model ID (vendor/model format).
const defaultOpenRouterModel = "anthropic/claude-sonnet-4"

// defaultPanel returns the "default" panel config, used by workflow-phase oracle
// calls that are not model-initiated mashura tool calls.
func (a *App) defaultPanel() (string, config.MashuraPanelConfig, bool) {
	return a.resolvePanel("", "")
}

// mashuraPanelKeys collects provider credentials for every provider targeted by
// the panel (openrouter and/or google), failing closed if any required key is missing.
func (a *App) mashuraPanelKeys(panel config.MashuraPanelConfig) (map[string]string, error) {
	return a.resolvePanelKeys(panel)
}

// mashuraCore returns the authoritative context shared by every mashura tool,
// persistence-ordered (most-static first): task and workflow position from
// WorkflowState (never model-edited text), the working directory, and the recent
// step log read by Wakil from plan.md. Empty sections are omitted; outside a
// workflow only the working directory is present.
func (a *App) mashuraCore(ctx context.Context) string {
	var sb strings.Builder
	if a.Workflow != nil {
		if t := strings.TrimSpace(a.Workflow.Task); t != "" {
			fmt.Fprintf(&sb, "## Task\n\n%s\n\n", t)
		}
		fmt.Fprintf(&sb, "## Workflow position\n\nphase: %s; step %d of %d\n\n",
			a.Workflow.PhaseName(), a.Workflow.StepIdx, a.Workflow.StepCount)
	}
	if a.Exec != nil {
		if cwd := a.Exec.Cwd(); cwd != "" {
			fmt.Fprintf(&sb, "## Working directory\n\n%s\n\n", cwd)
		}
	}
	if entries := a.mashuraRecentStepLog(ctx); len(entries) > 0 {
		sb.WriteString("## Step log (recent)\n\n")
		sb.WriteString(strings.Join(entries, "\n\n"))
		sb.WriteString("\n\n")
	}
	return sb.String()
}

// mashuraRecentStepLog reads the recent step-log entries from plan.md (Wakil's
// record), or nil when there is no workflow / executor / readable plan.
func (a *App) mashuraRecentStepLog(ctx context.Context) []string {
	if a.Workflow == nil || a.Exec == nil {
		return nil
	}
	content, err := a.Exec.ReadFile(ctx, a.Workflow.PlanPath)
	if err != nil {
		return nil
	}
	return workflow.RecentStepEntries(workflow.ExtractPlanSection(content, "## Step log"), workflow.WFStepLogK)
}

// mashuraPlanSections returns the ## Findings and ## Plan section bodies from
// plan.md (empty when unavailable).
func (a *App) mashuraPlanSections(ctx context.Context) (findings, plan string) {
	if a.Workflow == nil || a.Exec == nil {
		return "", ""
	}
	content, err := a.Exec.ReadFile(ctx, a.Workflow.PlanPath)
	if err != nil {
		return "", ""
	}
	return workflow.ExtractPlanSection(content, "## Findings"), workflow.ExtractPlanSection(content, "## Plan")
}

// mashuraCheckSize is the last line of defence before any panel member is
// contacted: an absurd briefing fails the call. Everything below the sanity
// bound is sized by the reviewer dispatcher against each model's context
// window; nothing is ever cut here.
func mashuraCheckSize(briefing string) error {
	if len(briefing) > mashuraBriefingSanity {
		return fmt.Errorf("briefing is %d bytes (~%d tokens), above the %d-byte sanity limit — nothing was sent; attach fewer or smaller sources",
			len(briefing), len(briefing)/3, mashuraBriefingSanity)
	}
	return nil
}

// mashuraReview builds the review briefing: core + findings + plan + model focus
// + Wakil-read sources. The model supplies a focus; Wakil fetches the evidence.
func (a *App) mashuraReview(ctx context.Context, tc proxy.ToolCall) (question, briefing string, receipts []mashuraSourceMeta, err error) {
	var args struct {
		Focus       string      `json:"focus"`
		Question    string      `json:"question"` // legacy oracle__ask alias
		Paths       []string    `json:"paths"`
		PathRanges  []PathRange `json:"path_ranges"`
		CommitRange string      `json:"commit_range"`
	}
	if e := json.Unmarshal([]byte(tc.Function.Arguments), &args); e != nil {
		return "", "", nil, fmt.Errorf("could not parse arguments: %w", e)
	}
	focus := strings.TrimSpace(args.Focus)
	if focus == "" {
		focus = strings.TrimSpace(args.Question)
	}
	findings, plan := a.mashuraPlanSections(ctx)
	if focus == "" && plan == "" && len(args.Paths) == 0 && len(args.PathRanges) == 0 && strings.TrimSpace(args.CommitRange) == "" {
		return "", "", nil, fmt.Errorf("nothing to review: provide a focus, paths, a commit_range, or run inside a workflow with a plan")
	}

	sourceSec, receipts, srcErr := a.mashuraReadSources(ctx, args.Paths, args.PathRanges, args.CommitRange)
	if srcErr != nil {
		return "", "", nil, srcErr
	}

	var sb strings.Builder
	sb.WriteString(a.mashuraCore(ctx))
	if findings != "" {
		fmt.Fprintf(&sb, "## Findings\n\n%s\n\n", findings)
	}
	if plan != "" {
		fmt.Fprintf(&sb, "## Plan\n\n%s\n\n", plan)
	}
	if focus != "" {
		fmt.Fprintf(&sb, "## Focus\n\n%s\n\n", focus)
	}
	if sourceSec != "" {
		sb.WriteString(sourceSec)
	}
	q := "Critically review the plan and work against the task. Identify missing steps, " +
		"incorrect assumptions, unclear acceptance criteria, risks, and contradictions. " +
		"Distinguish what the shown context demonstrates from what you recall."
	return q, sb.String(), receipts, nil
}

// mashuraDebug builds the debug briefing: core + symptom + recent tool calls +
// Wakil-read sources.
func (a *App) mashuraDebug(ctx context.Context, tc proxy.ToolCall) (question, briefing string, receipts []mashuraSourceMeta, err error) {
	var args struct {
		Symptom     string      `json:"symptom"`
		Paths       []string    `json:"paths"`
		PathRanges  []PathRange `json:"path_ranges"`
		CommitRange string      `json:"commit_range"`
	}
	if e := json.Unmarshal([]byte(tc.Function.Arguments), &args); e != nil {
		return "", "", nil, fmt.Errorf("could not parse arguments: %w", e)
	}
	symptom := strings.TrimSpace(args.Symptom)
	if symptom == "" {
		return "", "", nil, fmt.Errorf("symptom is required")
	}

	sourceSec, receipts, srcErr := a.mashuraReadSources(ctx, args.Paths, args.PathRanges, args.CommitRange)
	if srcErr != nil {
		return "", "", nil, srcErr
	}

	var sb strings.Builder
	sb.WriteString(a.mashuraCore(ctx))
	fmt.Fprintf(&sb, "## Symptom\n\n%s\n\n", symptom)
	if tr := a.mashuraDebugTraces(); tr != "" {
		fmt.Fprintf(&sb, "## Recent tool calls\n\n%s\n\n", tr)
	}
	if sourceSec != "" {
		sb.WriteString(sourceSec)
	}
	q := "Diagnose the root cause of the symptom. Distinguish what the shown evidence " +
		"demonstrates from what you recall. Propose the single cheapest next experiment to " +
		"confirm or refute the leading hypothesis."
	return q, sb.String(), receipts, nil
}

// mashuraDebugTraces formats the last mashuraDebugTraceK rolling traces. EXIT≠0
// entries get their generous error tail appended — this consumer overrides the
// step log's 4-line cap.
func (a *App) mashuraDebugTraces() string {
	traces := a.recentTraces
	if len(traces) > mashuraDebugTraceK {
		traces = traces[len(traces)-mashuraDebugTraceK:]
	}
	if len(traces) == 0 {
		return ""
	}
	var lines []string
	for _, e := range traces {
		lines = append(lines, FormatTraceEntry(e))
		if e.ExitErr && e.ErrorTail != "" {
			lines = append(lines, e.ErrorTail)
		}
	}
	return strings.Join(lines, "\n")
}

// mashuraReadSources reads paths (files or directories), path_ranges, and an
// optional commit range from the executor and assembles a ## Sources section.
// commitRange ("" = none) is a git revision range such as "a..b" or "HEAD~3";
// its `git diff` is included as one labelled block so the reviewer sees the
// CHANGES rather than a HEAD snapshot. Returns the section text, per-file
// receipts, and a pre-API error for bad (not found) paths or a bad range.
//
// Capping rules:
//   - Files are included WHOLE (or the requested line range, whole). Nothing is
//     clipped or omitted; an oversized total fails the call (mashuraCheckSize)
//     and the reviewer dispatcher decides whole / labelled parts / error.
//   - A commit range's diff is one block; a diff past the per-block sanity bound
//     fails the call rather than being cut (the reviewer must see every hunk).
func (a *App) mashuraReadSources(ctx context.Context, paths []string, ranges []PathRange, commitRange string) (section string, receipts []mashuraSourceMeta, err error) {
	if len(paths) == 0 && len(ranges) == 0 && strings.TrimSpace(commitRange) == "" {
		return "", nil, nil
	}
	if a.Exec == nil {
		return "", nil, fmt.Errorf("no executor — cannot read source files")
	}

	type entry struct {
		path  string
		start int // 0 = file start
		end   int // 0 = file end
	}
	var entries []entry
	var dirMarkers []string

	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		expanded, isDir, expErr := a.mashuraExpandPath(ctx, p)
		if expErr != nil {
			return "", nil, fmt.Errorf("path %q: %w", p, expErr)
		}
		if isDir {
			for _, fp := range expanded {
				// Skip the cap-omission marker — it's informational text
				// appended by mashuraExpandDir, not a real file path.
				// We'll include it in the briefing output later.
				if strings.HasPrefix(fp, "[+") {
					dirMarkers = append(dirMarkers, fp)
					continue
				}
				entries = append(entries, entry{path: fp})
			}
		} else {
			entries = append(entries, entry{path: p})
		}
	}
	for _, pr := range ranges {
		pr.Path = strings.TrimSpace(pr.Path)
		if pr.Path == "" {
			continue
		}
		entries = append(entries, entry{path: pr.Path, start: pr.StartLine, end: pr.EndLine})
	}

	var sb strings.Builder
	sb.WriteString("## Sources (read by Wakil)\n\n")
	// Include any directory-expansion omission markers so the oracle knows
	// that some files were not read.
	for _, m := range dirMarkers {
		fmt.Fprintf(&sb, "%s\n\n", m)
	}
	total := 0

	for _, e := range entries {
		if total > mashuraBriefingSanity {
			return "", nil, fmt.Errorf("sources exceed the %d-byte sanity limit after %q — nothing was sent; attach fewer or smaller sources", mashuraBriefingSanity, e.path)
		}
		body, readErr := a.Exec.ReadFile(ctx, e.path)
		if readErr != nil {
			return "", nil, fmt.Errorf("path %q: %w", e.path, readErr)
		}

		allLines := strings.Split(body, "\n")
		totalLines := len(allLines)

		// Apply line range if requested.
		start, end := 0, totalLines
		if e.start > 1 {
			start = e.start - 1
		}
		if e.end > 0 && e.end < totalLines {
			end = e.end
		}
		if start > totalLines {
			start = totalLines
		}
		if end < start {
			end = start
		}
		shownLines := allLines[start:end]
		shownBody := strings.Join(shownLines, "\n")

		total += len(shownBody)
		receipts = append(receipts, mashuraSourceMeta{
			Path:  e.path,
			Bytes: len(shownBody),
			Lines: len(shownLines),
			Total: totalLines,
		})

		label := e.path
		if e.start > 0 || e.end > 0 {
			label = fmt.Sprintf("%s (lines %d–%d)", e.path, e.start, e.end)
		}
		fmt.Fprintf(&sb, "── %s (%d lines) ──\n%s\n\n", label, len(shownLines), shownBody)
	}

	// Commit range: the diff of a..b as one labelled block. Reviewing a range
	// (not a HEAD snapshot) is what lets a reviewer see a change set as a whole.
	if cr := strings.TrimSpace(commitRange); cr != "" {
		diff, diffTrunc, diffErr := a.mashuraCommitDiff(ctx, cr)
		if diffErr != nil {
			return "", nil, fmt.Errorf("commit_range %q: %w", cr, diffErr)
		}
		if diffTrunc {
			// Never cut a diff: a partial diff reviewed silently is worse than
			// a loud failure. The sanity bound below covers the same ground for
			// the total; this specific error names the range.
			return "", nil, fmt.Errorf("commit_range %q diff exceeds the %d-byte limit — nothing was sent; narrow the range (e.g. a..b for a smaller span)",
				cr, mashuraBriefingSanity)
		}
		total += len(diff)
		if total > mashuraBriefingSanity {
			return "", nil, fmt.Errorf("commit_range %q diff plus sources exceed the %d-byte sanity limit — nothing was sent; narrow the range or attach fewer sources", cr, mashuraBriefingSanity)
		}
		lines := strings.Count(diff, "\n") + 1
		receipts = append(receipts, mashuraSourceMeta{
			Path:  "diff " + cr,
			Bytes: len(diff),
			Lines: lines,
			Total: lines,
		})
		fmt.Fprintf(&sb, "── diff %s (%d lines) ──\n%s\n\n", cr, lines, diff)
	}

	if len(receipts) == 0 {
		return "", nil, nil
	}
	return sb.String(), receipts, nil
}

// mashuraCommitDiff returns `git diff <range>` for a commit range. It reuses the
// same hardening as the interactive git_diff (no external diff, no textconv, no
// pager, no hooks). range must be validated by validateGitRef-style checks; this
// helper rejects whitespace/NUL and a leading '-', ':' or '^' so a range can
// never smuggle an option. truncated is true when the diff passed the sane bound.
func (a *App) mashuraCommitDiff(ctx context.Context, commitRange string) (diff string, truncated bool, err error) {
	if strings.ContainsAny(commitRange, " \t\n\r\x00") {
		return "", false, fmt.Errorf("range must not contain whitespace or NUL")
	}
	if strings.HasPrefix(commitRange, "-") || strings.HasPrefix(commitRange, ":") || strings.HasPrefix(commitRange, "^") {
		return "", false, fmt.Errorf("range must not start with '-', ':' or '^'")
	}
	// Validate through the same gate the git tools use (defence in depth).
	if err := validateGitRef(commitRange); err != nil {
		return "", false, err
	}
	cmd := gitBaseArgs() + " diff --no-ext-diff --no-textconv " + shellQuote(commitRange)
	full := gitBaseEnv() + fmt.Sprintf(
		`tmp=$(mktemp) && git %s > "$tmp" 2>&1; rc=$?; head -c %d "$tmp"; rm -f "$tmp"; exit $rc`,
		cmd, mashuraBriefingSanity+1)
	out, runErr := a.Exec.RunShell(ctx, full)
	if runErr != nil {
		return "", false, fmt.Errorf("%s", classifyGitError(out, runErr))
	}
	if len(out) > mashuraBriefingSanity {
		return "", true, nil
	}
	if strings.ContainsRune(out, 0) {
		return "", false, fmt.Errorf("binary content in diff — not reviewable")
	}
	return out, false, nil
}

// mashuraExpandPath returns the file paths for a given path:
//   - If it reads as a file: returns (nil, false, nil) — caller uses path directly.
//   - If it's a directory: returns the expanded source file list.
//   - If it's neither: returns a pre-API error.
func (a *App) mashuraExpandPath(ctx context.Context, path string) (files []string, isDir bool, err error) {
	_, readErr := a.Exec.ReadFile(ctx, path)
	if readErr == nil {
		return nil, false, nil // readable file
	}
	_, listErr := a.Exec.ListDir(ctx, path)
	if listErr != nil {
		return nil, false, fmt.Errorf("path %q not found (read: %w, list: %w)", path, readErr, listErr)
	}
	// It's a directory.
	expanded, expErr := a.mashuraExpandDir(ctx, path)
	if expErr != nil {
		return nil, true, expErr
	}
	return expanded, true, nil
}

// mashuraExpandDir lists source files inside dirPath, respecting .gitignore
// (via git ls-files). More than mashuraDirFileCap files is an error — a silent
// subset would make the review look complete when it is not.
func (a *App) mashuraExpandDir(ctx context.Context, dirPath string) ([]string, error) {
	q := "'" + strings.ReplaceAll(dirPath, "'", `'\''`) + "'"
	// git ls-files respects .gitignore; fall back to find ONLY if git fails
	// (not if it succeeds with empty output — empty means no tracked files,
	// which is a valid result, not a signal to bypass .gitignore with find).
	cmd := `git ls-files --cached --others --exclude-standard -- ` + q + ` 2>/dev/null | sort`
	out, err := a.Exec.RunShell(ctx, cmd)
	if err != nil {
		// git failed (not in a repo, git not installed) — fall back to find.
		cmd = `find ` + q + ` -type f ! -path '*/.git/*' ! -path '*/node_modules/*' | sort`
		out, err = a.Exec.RunShell(ctx, cmd)
		if err != nil {
			return nil, fmt.Errorf("directory expansion failed: %w", err)
		}
	}

	var files []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || binaryExts[strings.ToLower(filepath.Ext(line))] {
			continue
		}
		files = append(files, line)
	}
	if len(files) > mashuraDirFileCap {
		return nil, fmt.Errorf("directory %s has %d source files (limit %d per directory) — nothing was sent; name the files or a narrower directory explicitly",
			dirPath, len(files), mashuraDirFileCap)
	}
	return files, nil
}

// mashuraLogReceipts emits read receipts to the step log (if in a workflow) and
// to a.Out as a dim status line. Called after the user approves the gate.
// Notice path (0.8.11): the gate approve runs mid-turn.
func (a *App) mashuraLogReceipts(ctx context.Context, receipts []mashuraSourceMeta) {
	if len(receipts) == 0 {
		return
	}
	var parts []string
	for _, r := range receipts {
		parts = append(parts, fmt.Sprintf("%s (%d bytes)", r.Path, r.Bytes))
	}
	msg := "[mashura] sent: " + strings.Join(parts, ", ")
	a.emitNotice(Dim("· " + msg))
	if a.Workflow != nil && a.Exec != nil {
		if content, e := a.Exec.ReadFile(ctx, a.Workflow.PlanPath); e == nil {
			if _, err := a.Exec.WriteFile(ctx, a.Workflow.PlanPath, workflow.WFAppendToStepLog(content, msg)); err != nil {
				diag.Printf("warning: step log write failed: %v\n", err)
			}
		}
	}
}

// mashuraDecide builds the decide briefing: core + findings + decision question
// + options + Wakil-read sources.
func (a *App) mashuraDecide(ctx context.Context, tc proxy.ToolCall) (question, briefing string, receipts []mashuraSourceMeta, err error) {
	var args struct {
		Question    string      `json:"question"`
		Options     string      `json:"options"`
		Paths       []string    `json:"paths"`
		PathRanges  []PathRange `json:"path_ranges"`
		CommitRange string      `json:"commit_range"`
	}
	if e := json.Unmarshal([]byte(tc.Function.Arguments), &args); e != nil {
		return "", "", nil, fmt.Errorf("could not parse arguments: %w", e)
	}
	decision := strings.TrimSpace(args.Question)
	options := strings.TrimSpace(args.Options)
	if decision == "" {
		return "", "", nil, fmt.Errorf("question is required")
	}
	if options == "" {
		return "", "", nil, fmt.Errorf("options are required")
	}

	sourceSec, receipts, srcErr := a.mashuraReadSources(ctx, args.Paths, args.PathRanges, args.CommitRange)
	if srcErr != nil {
		return "", "", nil, srcErr
	}

	findings, _ := a.mashuraPlanSections(ctx)
	var sb strings.Builder
	sb.WriteString(a.mashuraCore(ctx))
	if findings != "" {
		fmt.Fprintf(&sb, "## Findings\n\n%s\n\n", findings)
	}
	fmt.Fprintf(&sb, "## Decision\n\n%s\n\n", decision)
	fmt.Fprintf(&sb, "## Options\n\n%s\n\n", options)
	if sourceSec != "" {
		sb.WriteString(sourceSec)
	}
	q := "Which option best fits the shown constraints (task and findings)? State what " +
		"evidence would change your answer. Flag any option that contradicts a stated finding."
	return q, sb.String(), receipts, nil
}

// mashuraCheck builds the lightweight check briefing: core + the single claim
// + the text under review + Wakil-read evidence sources.
func (a *App) mashuraCheck(ctx context.Context, tc proxy.ToolCall) (question, briefing string, receipts []mashuraSourceMeta, err error) {
	var args struct {
		Claim           string      `json:"claim"`
		TextUnderReview string      `json:"text_under_review"`
		Paths           []string    `json:"paths"`
		PathRanges      []PathRange `json:"path_ranges"`
		CommitRange     string      `json:"commit_range"`
	}
	if e := json.Unmarshal([]byte(tc.Function.Arguments), &args); e != nil {
		return "", "", nil, fmt.Errorf("could not parse arguments: %w", e)
	}
	claim := strings.TrimSpace(args.Claim)
	if claim == "" {
		return "", "", nil, fmt.Errorf("claim is required")
	}
	textUnderReview := strings.TrimSpace(args.TextUnderReview)
	if textUnderReview == "" {
		return "", "", nil, fmt.Errorf("text_under_review is required: pass the exact text whose accuracy should be checked, copied verbatim (the summary, report section or statement itself). The reviewers see only this text, the claim and the sources; nothing else from the conversation reaches them. If the claim is itself the complete statement to check, repeat it in text_under_review.")
	}

	sourceSec, receipts, srcErr := a.mashuraReadSources(ctx, args.Paths, args.PathRanges, args.CommitRange)
	if srcErr != nil {
		return "", "", nil, srcErr
	}

	var sb strings.Builder
	sb.WriteString(a.mashuraCore(ctx))
	fmt.Fprintf(&sb, "## Claim\n\n%s\n\n", claim)
	fmt.Fprintf(&sb, "## Text under review\n\n%s\n\n", textUnderReview)
	if sourceSec != "" {
		sb.WriteString(sourceSec)
	}
	q := "Verify the single claim against the shown evidence only. Answer SUPPORTED, " +
		"CONTRADICTED, or INSUFFICIENT EVIDENCE, then one sentence why. Do not rely on recall."
	return q, sb.String(), receipts, nil
}

// mashuraMaxTokensFor returns the max_tokens for a mashura tool: a per-tool config
// override if present, else a tool default (check is lighter than the rest), else
// the shared base (OracleMaxTokens).
func (a *App) mashuraMaxTokensFor(name string) int {
	short := strings.TrimPrefix(name, "mashura__")
	if v := a.Cfg.MashuraToolMaxTokens[short]; v > 0 {
		return v
	}
	base := a.Cfg.OracleMaxTokens
	if base <= 0 {
		base = 4096
	}
	if short == "check" && base > mashuraCheckMaxTokens {
		return mashuraCheckMaxTokens
	}
	return base
}

// mashuraReasoningFor resolves the role-level reasoning spec for a mashura
// tool call. Per-model reasoning is resolved per-member in counsel.runMember
// (via ModelLimits); this method provides the role-level default. The role is
// derived from the tool short name: "review"/"debug"/"decide" → "reviewer",
// "check" → "check". When no role-level reasoning is configured, built-in
// defaults apply: reviewer = medium (max_tokens 8192), check = low (no
// max_tokens; the budget is derived from the effort). A reviewer never gets
// more than 16k reasoning tokens.
func (a *App) mashuraReasoningFor(name string) *config.ReasoningSpec {
	short := strings.TrimPrefix(name, "mashura__")
	// New config block present: the level (with the check exception) owns
	// reasoning. Per-model/per-role reasoning is ignored in this mode.
	if a.Cfg.Mashura != nil {
		level, _, _ := a.effectiveMashura(short)
		return config.LevelReasoning(short, level)
	}
	role := "reviewer"
	if short == "check" {
		role = "check"
	}
	if rc, ok := a.Cfg.MashuraRoles[role]; ok && rc.Reasoning != nil && !rc.Reasoning.IsZero() {
		return rc.Reasoning
	}
	// Built-in defaults: reviewer = medium (max 8192), check = low (no
	// max_tokens, budget derived from effort).
	// These are behavior changes — documented in docs/configuration.md.
	switch role {
	case "reviewer":
		return &config.ReasoningSpec{Effort: "medium", MaxTokens: 8192}
	case "check":
		return &config.ReasoningSpec{Effort: "low"}
	}
	return nil
}

// displayAbbrev renders a trace entry's tool abbreviation for symptoms. An
// empty Abbrev means the tool-call name was lost in transit (stream chunk
// dropped before the name fragment arrived) — say so instead of printing a
// misleading `shell ""` / `subagent ""`.
func displayAbbrev(abbrev string) string {
	if abbrev == "" {
		return "tool (name lost — stream corruption?)"
	}
	return abbrev
}

// struggleKey returns the identity of a struggle symptom: the behaviour
// family plus its target. Rules "repeat" (for write/edit) and "rewrites"
// share one identity per path, so repeated writes to one file count as one
// symptom however many rules the trace fires.
func struggleKey(rule string, last ToolTraceEntry, path string) string {
	switch rule {
	case "rewrites":
		return "rewrite:" + path
	case "repeat":
		if last.Abbrev == "write" || last.Abbrev == "edit" {
			return "rewrite:" + last.Command
		}
	case "repeated failures":
		if last.Abbrev == "write" || last.Abbrev == "edit" {
			return "rewrite:" + last.Command
		}
	case "edit_thrashing":
		return "rewrite:" + path
	case "cycle":
		return "cycle:edit_fail"
	}
	return "command:" + last.Abbrev + ":" + last.Command
}

// isVerificationShellCommand reports whether a shell command is a genuine
// verification or build check (e.g. go test/build/vet, npm test, cargo test,
// make test, etc.) rather than a trivial command (ls, pwd, echo, cat, git status).
// It handles leading environment variable assignments (e.g. ENV=1 go test),
// compound `cd dir && ...` chains, and rejects exit-masking forms (`|| true`,
// `|| :`, `; echo ...`, or pipelines).
func isVerificationShellCommand(cmd string) bool {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return false
	}
	// Reject exit-masking or pipelined commands whose exit code may not reflect
	// the verification command's real exit status.
	if strings.Contains(cmd, "||") || strings.Contains(cmd, "|") || strings.Contains(cmd, ";") {
		return false
	}
	// Split on `&&` so `cd foo && go test ./...` or `echo hi && go test ./...`
	// inspects each chained segment.
	segments := strings.Split(cmd, "&&")
	for _, seg := range segments {
		if isSingleVerificationSegment(seg) {
			return true
		}
	}
	return false
}

// isSingleVerificationSegment checks one shell command segment (without &&, ||,
// |, or ;) after stripping leading VAR=VAL environment assignments and `env`.
func isSingleVerificationSegment(seg string) bool {
	fields := strings.Fields(seg)
	// Strip leading VAR=VAL assignments and optional `env` wrapper.
	for len(fields) > 0 {
		if fields[0] == "env" {
			fields = fields[1:]
			continue
		}
		if eq := strings.IndexByte(fields[0], '='); eq > 0 && !strings.HasPrefix(fields[0], "-") {
			fields = fields[1:]
			continue
		}
		break
	}
	if len(fields) == 0 {
		return false
	}
	normalized := strings.Join(fields, " ")
	// Trivial commands are never verification commands.
	trivial := []string{"ls", "pwd", "echo", "cat", "git status", "git diff", "git log", "grep", "head", "tail", "printf", "cd"}
	for _, t := range trivial {
		if normalized == t || strings.HasPrefix(normalized, t+" ") {
			return false
		}
	}
	// Recognized test/build/lint tools and scripts.
	checkPrefixes := []string{
		"go test", "go build", "go vet", "golangci-lint", "govulncheck",
		"cargo test", "cargo check", "cargo build", "cargo clippy",
		"pytest", "python -m pytest", "python3 -m pytest",
		"npm test", "npm run test", "npm run build", "npm run check", "npm run lint", "npm run typecheck",
		"pnpm test", "pnpm run test", "pnpm run build", "pnpm run check", "pnpm run lint", "pnpm run typecheck",
		"yarn test", "yarn run test", "yarn run build", "yarn run check", "yarn run lint", "yarn run typecheck",
		"bun test", "bun run test", "bun run build",
		"make test", "make check", "make build",
		"tsc", "eslint",
		"sh scripts/check_", "bash scripts/check_", "./scripts/check_",
	}
	for _, p := range checkPrefixes {
		if normalized == p || strings.HasPrefix(normalized, p+" ") || strings.HasPrefix(normalized, p) && strings.HasSuffix(p, "_") {
			return true
		}
	}
	return false
}

// spansOverlap reports whether two line spans [s1, e1] and [s2, e2] overlap
// within a margin of ±5 lines. Full-file writes (isFullWrite) overlap everything.
func spansOverlap(s1, e1, s2, e2 int, full1, full2 bool) bool {
	if full1 || full2 {
		return true
	}
	// If spans are uninitialized (e.g. hand-built test traces with 0,0), treat as overlap.
	if (s1 == 0 && e1 == 0) || (s2 == 0 && e2 == 0) {
		return true
	}
	const margin = 5
	minStart := s1 - margin
	if minStart < 1 {
		minStart = 1
	}
	maxEnd := e1 + margin
	return maxEnd >= s2 && minStart <= e2
}

// detectStruggleScan is the scanner behind the struggle gate and the
// /counsel evaluation dump. The bool is whether a rule fired; rule names the
// rule ("none" when nothing fired).
//
// The rules are evaluated in order and every rule's result is collected: a
// rule that already fired this turn (its symptom was already shown) must not
// hide a different rule that also fires — the first NOT-yet-shown rule wins.
// alreadyShown is a predicate on the symptom and its identity key; nil
// means nothing was shown, so the first matching rule wins as before.
// isReadOnlyExplorationTrace reports whether a trace entry represents a
// built-in read-only exploration call. Checks both the ReadOnly tag populated
// by MakeTraceEntry and known read-only abbreviations (for hand-built test
// traces).
func isReadOnlyExplorationTrace(e ToolTraceEntry) bool {
	if e.ReadOnly {
		return true
	}
	switch e.Abbrev {
	case "read", "rfull", "search", "find", "list",
		"git_stat", "git_diff", "git_log", "git_show", "git_blam",
		"lsp_defi", "lsp_refe", "lsp_hove", "lsp_symb", "tcheck":
		return true
	}
	return false
}

// isDedupRefusal reports whether a trace entry was produced by a ToolCache
// repeat-read refusal ("[already called ..."]). It reads the entry's field; the
// refusal text is never matched.
func isDedupRefusal(e ToolTraceEntry) bool {
	return e.ExitErr && e.DedupRefusal
}

func detectStruggleScan(traces []ToolTraceEntry, alreadyShown ...func(symptom, key string) bool) (symptom string, detected bool, rule string, key string) {
	if len(traces) < 2 {
		return "", false, "none", ""
	}
	n := len(traces)
	last := traces[n-1]
	prev := traces[n-2]

	var results []struct {
		symptom string
		rule    string
		key     string
	}
	// EXIT≠0 streak: the two most recent calls both failed. Pure read-only
	// exploration misses (e.g. probing a nonexistent file path, even right
	// after an earlier failure) are not a build/edit struggle and must not
	// start an automatic Mashūra round. Both last and prev must not be read-only (S3).
	if last.ExitErr && prev.ExitErr && !isReadOnlyExplorationTrace(last) && !isReadOnlyExplorationTrace(prev) {
		s := fmt.Sprintf("repeated failures: %s %q keeps exiting non-zero", displayAbbrev(last.Abbrev), last.Command)
		if last.FirstLine != "" {
			s += " — " + last.FirstLine
		}
		results = append(results, struct {
			symptom string
			rule    string
			key     string
		}{s, "repeated failures", struggleKey("repeated failures", last, "")})
	}
	// Same command twice in a row with no intervening progress. Plain read-only
	// exploration calls (reading files, paginated reads, searches, listings,
	// git/LSP inspection) do not indicate a struggle; only non-read-only calls
	// (or an explicit ToolCache dedup refusal) trigger the repeat rule.
	// S1: edit_file calls do not trigger the naive repeat rule unless both
	// consecutive edits failed (prev.ExitErr && last.ExitErr). A normal
	// successful edit followed by a single failed edit is handled by
	// edit_thrashing (>= 2 failures), not an immediate repeat.
	isNonThrashingEdit := last.Abbrev == "edit" && (!last.ExitErr || !prev.ExitErr)
	if last.Command != "" && last.Command == prev.Command && last.Abbrev == prev.Abbrev &&
		!isNonThrashingEdit &&
		(!isReadOnlyExplorationTrace(last) || isDedupRefusal(last)) {
		results = append(results, struct {
			symptom string
			rule    string
			key     string
		}{fmt.Sprintf("ran %s %q twice with no progress", displayAbbrev(last.Abbrev), last.Command), "repeat", struggleKey("repeat", last, "")})
	}

	// Find the index of the most recent passing verification shell command.
	// Any edit churn prior to this passing verification was resolved.
	lastVerificationIdx := -1
	for i := len(traces) - 1; i >= 0; i-- {
		e := traces[i]
		if e.Abbrev == "shell" && isVerificationShellCommand(e.Command) && !e.ExitErr {
			lastVerificationIdx = i
			break
		}
	}
	window := traces
	if lastVerificationIdx >= 0 {
		window = traces[lastVerificationIdx+1:]
	}

	// Repeated rewrites / edit thrashing on the same file since last green verification.
	// Evaluates per-file:
	// a) >= 2 failed edit/write attempts (ExitErr == true) on that file, OR
	// b) >= 3 edits whose line spans overlap (margin ±5 lines, or write_file full write)
	// without an intervening passing verification command (S2).
	type fileEditRecord struct {
		startLine int
		endLine   int
		fullWrite bool
		exitErr   bool
	}
	fileEdits := map[string][]fileEditRecord{}
	var paths []string
	for _, e := range window {
		if (e.Abbrev == "write" || e.Abbrev == "edit") && e.Command != "" {
			if _, ok := fileEdits[e.Command]; !ok {
				paths = append(paths, e.Command)
			}
			fileEdits[e.Command] = append(fileEdits[e.Command], fileEditRecord{
				startLine: e.StartLine,
				endLine:   e.EndLine,
				fullWrite: e.IsFullWrite,
				exitErr:   e.ExitErr,
			})
		}
	}

	for _, path := range paths {
		records := fileEdits[path]
		failedCount := 0
		for _, r := range records {
			if r.exitErr {
				failedCount++
			}
		}
		if failedCount >= 2 {
			results = append(results, struct {
				symptom string
				rule    string
				key     string
			}{fmt.Sprintf("repeated failed edits on %q (%d failures) — the edit may not be landing", path, failedCount), "edit_thrashing", struggleKey("edit_thrashing", last, path)})
			continue
		}

		// Check for overlapping edits. Find if any cluster of overlapping edits has count >= 3.
		if len(records) >= 3 {
			// Find max overlapping edits in records
			hasOverlapping3 := false
			for i := 0; i < len(records); i++ {
				overlapCount := 1
				for j := 0; j < len(records); j++ {
					if i == j {
						continue
					}
					if spansOverlap(records[i].startLine, records[i].endLine, records[j].startLine, records[j].endLine, records[i].fullWrite, records[j].fullWrite) {
						overlapCount++
					}
				}
				if overlapCount >= 3 {
					hasOverlapping3 = true
					break
				}
			}
			if hasOverlapping3 {
				results = append(results, struct {
					symptom string
					rule    string
					key     string
				}{fmt.Sprintf("rewrote %q at least 3 times — the fix may not be landing", path), "rewrites", struggleKey("rewrites", last, path)})
			}
		}
	}

	// S6: Cross-file edit -> test-failure thrashing cycle.
	// Detect multi-file edit/fail churn where no single file hits 3 overlapping rewrites:
	// if the trace window since the last passing verification command contains
	// >= 3 cycles of (one or more edits/writes) -> failing non-read-only shell command
	// across at least 2 distinct files.
	cycleCount := 0
	cycleFiles := map[string]bool{}
	pendingEditFiles := map[string]bool{}
	for _, e := range window {
		if (e.Abbrev == "write" || e.Abbrev == "edit") && e.Command != "" {
			pendingEditFiles[e.Command] = true
		} else if len(pendingEditFiles) > 0 && e.Abbrev == "shell" && e.ExitErr && !isReadOnlyExplorationTrace(e) {
			cycleCount++
			for f := range pendingEditFiles {
				cycleFiles[f] = true
			}
			clear(pendingEditFiles)
		}
	}
	if cycleCount >= 3 && len(cycleFiles) >= 2 {
		results = append(results, struct {
			symptom string
			rule    string
			key     string
		}{"repeated edit-and-fail cycle across multiple files with no passing verification", "cycle", struggleKey("cycle", last, "")})
	}

	// Select first result that has not already been shown (S4: do not break prematurely!)
	for _, r := range results {
		if len(alreadyShown) == 0 || !alreadyShown[0](r.symptom, r.key) {
			return r.symptom, true, r.rule, r.key
		}
	}
	return "", false, "none", ""
}

// detectStruggleScan scans recent tool traces for a deterministic struggle
// signal and, when found, returns a prefilled symptom string for
// mashura__debug. Signals: a streak of two consecutive failures; the same
// command run twice in a row; or the same file written/edited three or
// more times in the window. It only offers — the caller never auto-calls
// the tool, and the human gate always applies.

// resolveCounselMode resolves the effective auto-counsel mode and where it
// came from. Precedence, highest first:
//  1. effective level off (any source) → off, source "level off"
//  2. an explicit user choice: CounselMode (/counsel this session, or the
//     stored per-repo choice restored from RepoState), else the auto_counsel
//     config key, else the legacy AutoCounsel bool (headless benchmark path)
//  3. otherwise the level: low/medium → suggest, high → auto
//
// "Not set" is a real state: nothing outside this resolver turns it into a
// mode. The TUI must not write a default into CounselMode — an empty value
// means the level decides. The TUI path is read under stateMu.RLock; the
// turn-goroutine path (which holds no lock) reads the same fields —
// CounselMode is only mutated by SetCounselModeValue under stateMu, so a turn
// in flight snapshots it at prepareTurn and does not re-read it mid-turn;
// the re-read here is a diagnostic snapshot, not a control decision.
func (a *App) resolveCounselMode() (mode string, source string) {
	if a.Cfg.Mashura != nil {
		if level, _, _ := a.effectiveMashura("debug"); level == config.MashuraLevelOff {
			return "off", "level off"
		}
	}
	if m := a.CounselModeLocked(); m == "auto" || m == "suggest" || m == "off" {
		return m, "/counsel"
	}
	if m := a.Cfg.AutoCounsel; m == "auto" || m == "suggest" || m == "off" {
		return m, "config auto_counsel"
	}
	if a.AutoCounsel {
		return "auto", "AutoCounsel bool"
	}
	// No explicit choice anywhere: the level selects the mode.
	if a.Cfg.Mashura != nil {
		level, _, _ := a.effectiveMashura("debug")
		return config.LevelAutoCounsel(level), "level " + level
	}
	// No level block (legacy config): suggest, matching the old default.
	return "suggest", "default (no mashura level)"
}

// struggleEvaluationSnapshot captures the current struggle evaluation exactly
// as the detector sees it: the trace window, the rule that would fire, the
// resolved mode and its source, and the level. It does not mutate state.
func (a *App) struggleEvaluationSnapshot() struggleEvaluation {
	eval := struggleEvaluation{TraceWindow: formatTraceWindow(a.recentTraces)}
	symptom, detected, rule, key := detectStruggleScan(a.recentTraces, func(s, k string) bool {
		if a.struggleSuggested[s] {
			return true
		}
		if a.counselCooldownTraces > 0 && a.counselCooldownKey != "" && k == a.counselCooldownKey {
			return true
		}
		_, fired := a.autoCounselDone[k]
		return fired
	})
	if detected {
		eval.RuleMatched = rule
		eval.Symptom = symptom
		eval.SymptomKey = key
	} else {
		// Every firing rule was already shown this turn: report the first
		// rule so the diagnostics do not claim "none" matched.
		if s, ok, r, k := detectStruggleScan(a.recentTraces); ok {
			eval.RuleMatched = r
			eval.Symptom = s
			eval.SymptomKey = k
			eval.ActionTaken = "nothing shown: symptom already suggested this turn"
		} else {
			eval.RuleMatched = "none"
		}
	}
	eval.ResolvedMode, eval.ModeSource = a.resolveCounselMode()
	if a.Cfg.Mashura != nil {
		// Report the level for the tool that fires (debug), matching the
		// ceiling key.
		if level, _, _ := a.effectiveMashura("debug"); level != "" {
			eval.Level = level
		}
	}
	return eval
}

// lastStruggleEvalLocked returns the last recorded evaluation under
// stateMu.RLock, so the bare /counsel handler (event loop) does not race the
// turn goroutine that writes it.
func (a *App) lastStruggleEvalLocked() struggleEvaluation {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	return a.lastStruggleEval
}

// lastStruggleEval is written by maybeSuggestDebug on every entry (including
// silent exits). It is set under stateMu.Lock and read via
// lastStruggleEvalLocked, so the event-loop read path does not race the
// turn-goroutine write path.
func (a *App) setLastStruggleEval(ev struggleEvaluation) {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	a.lastStruggleEval = ev
}

// formatTraceWindow renders the trace window the detector saw, one line per
// entry: tool, target, ok/failed, and a repeat marker when the previous
// entry is identical.
func formatTraceWindow(traces []ToolTraceEntry) string {
	if len(traces) == 0 {
		return "(no recent tool calls)"
	}
	lines := make([]string, len(traces))
	for i, e := range traces {
		status := "ok"
		if e.ExitErr {
			status = "failed"
		}
		target := e.Command
		if target == "" {
			target = "(no target)"
		}
		line := fmt.Sprintf("%s %s %s", displayAbbrev(e.Abbrev), target, status)
		if i > 0 && traces[i-1].Command == e.Command && traces[i-1].Abbrev == e.Abbrev && e.Command != "" {
			line += " (repeat)"
		}
		lines[i] = line
	}
	return strings.Join(lines, "\n")
}

// DefaultMaxCounsel is the per-turn cap for automatic mashura rounds when
// the user has set no cap. A zero MaxCounsel means "no user-set cap" (the
// default applies); an explicit /counsel auto 0 sets MaxCounsel to 0 with
// CounselMaxSet so the default never overrides a deliberate zero.
const DefaultMaxCounsel = 2

// autoCounselCap returns the effective per-turn cap for automatic rounds:
// the user's cap when set (including a deliberate 0), otherwise the default.
// It never returns 0 for an auto-resolved mode unless the user set 0.
func (a *App) autoCounselCap() int {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	if a.CounselMaxSet {
		return a.MaxCounsel
	}
	if a.CounselMode == "auto" && a.MaxCounsel > 0 {
		return a.MaxCounsel
	}
	if a.Cfg.CounselMaxPerSession > 0 {
		return a.Cfg.CounselMaxPerSession
	}
	return DefaultMaxCounsel
}

// AutoCounselCap is the exported form of autoCounselCap for cross-package
// callers (wiring, cmd). It returns the effective per-turn cap for
// automatic rounds.
func (a *App) AutoCounselCap() int { return a.autoCounselCap() }

// CounselCapIsDefault is the exported form of counselCapIsDefault.
func (a *App) CounselCapIsDefault() bool { return a.counselCapIsDefault() }

// ResolveCounselMode is the exported form of resolveCounselMode for
// cross-package callers/tests.
func (a *App) ResolveCounselMode() (string, string) { return a.resolveCounselMode() }

// AutoCounselDoneFor reports the rule of the automatic round already fired
// for the identity key in this turn, if any (rule 4: one round per
// identity). Read-only, for the bare /counsel withheld-round explanation.
func (a *App) AutoCounselDoneFor(key string) (rule string, ok bool) {
	rule, ok = a.autoCounselDone[key]
	return rule, ok
}

// counselCapIsDefault reports whether the effective cap is the built-in
// default rather than a user-set value.
func (a *App) counselCapIsDefault() bool {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	if a.CounselMaxSet {
		return false
	}
	if a.MaxCounsel > 0 {
		return false
	}
	return a.Cfg.CounselMaxPerSession <= 0
}

// logMashuraNotOffered writes one diag line when Mashūra is configured (a
// mashura block, or oracle_enabled) but the tools are not offered this
// session, naming the reason. It is silent for configs that never asked for
// Mashūra, for subagents, and when the tools are offered. It runs on the
// session's first turn, after the TUI has redirected the diag sink.
func (a *App) logMashuraNotOffered() {
	if a.IsSubagent || (a.Cfg.Mashura == nil && !a.Cfg.OracleEnabled) {
		return
	}
	// The tool array is built with an empty repo level (BuildApp), so the
	// reason is computed for the same level.
	if reason := mashuraNotOfferedReason(a.Cfg, ""); reason != "" {
		diag.Printf("mashura tools not offered this session: %s\n", reason)
	}
}

// mashuraAvailable reports whether mashura counsel tools are available.
// It is the same predicate BuildTools uses to offer the tools in the tool
// list (mcp_manager.go: mashuraOffered): offered == available when called.
func (a *App) mashuraAvailable() bool {
	return mashuraOffered(a.Cfg, a.MashuraLevelOverride)
}

// effectiveMashura returns the effective (level, members, source) for a tool
// from the new config block and the per-repo level. With no block it returns
// the default level (medium) and the legacy fallback member. Fallback member
// counts: an empty block members list resolves lazily via fallbackModel, so
// oracle_enabled+key-only legacy configs keep their tools (round-2 finding #1).
func (a *App) effectiveMashura(tool string) (string, []string, string) {
	if a.Cfg.Mashura == nil {
		return config.MashuraLevelDefault, []string{a.fallbackModel()}, "default"
	}
	level, members, source := a.Cfg.ResolveEffective(tool, a.MashuraLevelOverride)
	if len(members) == 0 {
		members = []string{a.fallbackModel()}
	}
	return level, members, source
}

// maybeSuggestDebug offers mashura__debug when the rolling trace shows a
// struggle signal. Behavior is governed by the effective counsel mode
// (see resolveCounselMode):
//
//	"off"     — never consult, never print (level off, or the user's choice)
//	"suggest" — hint only; the human decides whether to call mashura__debug
//	"auto"    — fire the call directly up to the effective cap times per
//	            turn, then fall back to suggest; each fire announced before the call
//
// No-silent-skip rule: whenever an automatic action will not run (no
// members, no key, consent missing, budget reached, cap reached), the user
// sees the suggest note plus the reason. The single exception is mode off:
// a user-chosen off, or level off, stays silent.
// A symptom is marked as shown only after a line was printed for it, so a
// silent exit can never suppress it for the rest of the turn.
// Symptom masking (A3): detectStruggleScan skips symptoms already shown this
// turn, so a shown symptom cannot hide a different rule. When every firing
// rule was already shown the snapshot reports the first rule as matched with
// the action "already shown", so bare /counsel does not report "none".
func (a *App) maybeSuggestDebug(ctx context.Context) {
	// Record the evaluation as the detector sees it, even when this call stays
	// silent, so bare /counsel can explain a silent run afterwards. The
	// snapshot is overwritten on every entry; it is read-only elsewhere.
	eval := a.struggleEvaluationSnapshot()
	defer func() { a.setLastStruggleEval(eval) }()

	// Post-counsel grace cooldown (S5): ignore automatic struggle triggers
	// on the counseled target while in cooldown so the model has room to apply advice.
	if a.counselCooldownTraces > 0 && a.counselCooldownKey != "" && eval.SymptomKey == a.counselCooldownKey {
		eval.ActionTaken = "nothing shown: post-counsel grace cooldown active"
		return
	}

	// Reuse the snapshot's detection so symptom and rule never disagree —
	// the snapshot already ran detectStruggleScan synchronously on this
	// goroutine, so no re-scan is needed.
	symptom, ok := eval.Symptom, eval.RuleMatched != "none"
	if !ok {
		eval.ActionTaken = "nothing shown: no struggle rule matched"
		return
	}
	// Mode off by the user's own choice (or level off) is the one silent case.
	if eval.ResolvedMode == "off" {
		eval.ActionTaken = "nothing shown: mode off"
		return
	}
	// The snapshot's detection already skips symptoms shown this turn, so a
	// shown symptom here means every firing rule was already shown. Stay
	// silent with the recorded reason.
	if a.struggleSuggested == nil {
		a.struggleSuggested = map[string]bool{}
	}
	if a.struggleSuggested[symptom] {
		eval.ActionTaken = "nothing shown: symptom already suggested this turn"
		return
	}
	// One automatic round per identity per turn (rule 4): a round already
	// fired for this identity key withholds a second one even though the
	// trace keeps growing. A different identity is not withheld here.
	// A round without a key is recorded under its rule (see below).
	doneKey := eval.SymptomKey
	if doneKey == "" {
		doneKey = eval.RuleMatched
	}
	if a.autoCounselDone != nil {
		if _, ok := a.autoCounselDone[doneKey]; ok {
			eval.ActionTaken = "nothing shown: automatic round already fired for this symptom this turn"
			return
		}
	}

	// suggestNote prints the suggest hint, optionally with the reason an
	// automatic action did not run. It marks the symptom shown only after
	// the line is on screen.
	suggestNote := func(reason string) {
		line := "· struggle detected — mashura__debug can diagnose; symptom: " + symptom
		if reason != "" {
			line += " (auto not run: " + reason + ")"
		}
		a.emitNotice(Dim(line))
		a.struggleSuggested[symptom] = true
		if reason == "" {
			eval.ActionTaken = "suggest hint printed"
		} else {
			eval.ActionTaken = "suggest hint printed (auto not run: " + reason + ")"
		}
	}

	mode := eval.ResolvedMode
	if mode == "auto" {
		capMax := a.autoCounselCap()
		// S8: Budget/cap check MUST precede egress consent prompts so users are
		// never prompted for external egress consent when the cap is already reached.
		if a.counselCalls >= capMax {
			eval.ActionTaken = ""
			reason := fmt.Sprintf("cap %d/%d reached", a.counselCalls, capMax)
			if capMax <= 0 {
				reason = "cap set to 0 — automatic rounds disabled"
			}
			suggestNote(reason)
			return
		}
		// Blocked cases: no members/key (mashuraAvailable false while the
		// level is on), no consent to skip the gate, and the per-turn cap.
		if !a.mashuraAvailable() {
			// Level off resolves to mode off above, so unavailable here
			// means members or key — say so, never stay silent.
			eval.ActionTaken = ""
			suggestNote("no panel members or key")
			return
		}
		// Egress consent (Check A): every external host targeted by the debug panel
		// must be consented in this session, even in /auto mode.
		_, debugPanel, _ := a.resolvePanel("mashura__debug", "")
		if declinedHost, ok := a.mashuraEgressConsentForPanel(debugPanel); !ok {
			eval.ActionTaken = ""
			suggestNote("no consent in this session to send to external host " + declinedHost)
			return
		}
		skipGate := a.Consent().AutoApprove
		if !skipGate && a.Confirm == nil {
			eval.ActionTaken = ""
			suggestNote("no confirmer — refusing to send to external AI")
			return
		}
		a.counselCalls++
		level := eval.Level
		if level == "" {
			level = "default (no mashura level)"
		}
		eval.ActionTaken = fmt.Sprintf("auto-fired mashura__debug (%d/%d)", a.counselCalls, capMax)
		// Announce loudly with the level BEFORE the call so it's visible.
		// Members are the effective panel size; the round is single-pass
		// (A2) even at high — reasoning still follows the level.
		_, members, _ := a.effectiveMashura("debug")
		a.emitNotice(fmt.Sprintf("⚡ struggle detected: starting mashura debug (level %s, %d members, single pass, round %d of %d)",
			level, len(members), a.counselCalls, capMax))
		// Bypass the confirm gate when the session is also in /auto mode.
		a.autoCounselSkipGate = skipGate
		// Automatic rounds are single-pass at every level (A2).
		a.autoCounselSinglePass = true

		// S7: Use strict JSON marshaling rather than %q so control chars,
		// ANSI escapes (\x1b), or quotes serialize as strict RFC 8259 JSON.
		debugArgsBytes, _ := json.Marshal(struct {
			Symptom string `json:"symptom"`
		}{
			Symptom: "auto-counsel: " + symptom,
		})
		fakeTC := proxy.ToolCall{
			ID:   fmt.Sprintf("%s%d", magicToolCallPrefix, a.counselCalls),
			Type: "function",
			Function: proxy.FunctionCall{
				Name:      "mashura__debug",
				Arguments: string(debugArgsBytes),
			},
		}
		// auto-counsel stays SYNCHRONOUS — its diagnosis must be
		// injected immediately as the assistant+tool pair below (cap/dedup
		// semantics depend on the result being in hand right now).
		// VOID replies are not a counsel round: give the call back so the
		// per-turn cap counts only real reviews. captureVoid deltas the count
		// back only if this call incremented it, so it can never run twice.
		// A VOID round is still a paid panel call; it is not counted against
		// the round cap, and the cap is unchanged.
		void := false
		captureVoid := func() {
			if void {
				return
			}
			if a.lastPanelVoid {
				a.counselCalls--
				a.lastPanelVoid = false
				void = true
				a.emitNotice(Yellow("⚠ auto-counsel: VOID reply — round not counted (cap unchanged)"))
				eval.ActionTaken = fmt.Sprintf("auto-fired mashura__debug (VOID, round not counted; cap %d/%d)", a.counselCalls, capMax)
			}
		}
		a.lastPanelVoid = false
		result := a.runMashuraCore(ctx, "mashura__debug", fakeTC, true)
		a.autoCounselSkipGate = false // ensure cleared even on early return
		a.autoCounselSinglePass = false
		captureVoid()
		// A blocked panel (consent declined, key/budget error) is not a
		// diagnosis: do not inject the error and do not count the round; show the
		// suggest note with the reason instead. runMashuraCore's only refusal
		// prefixes are "ERROR:" (level off, panel, key, prepare, size) and the
		// confirm "[declined by user]" — a budget stop is NOT COMPLETED content
		// inside the result, not a prefix, and is a handled panel outcome that
		// stays injected (its cost line is shown by the panel outcome printer).
		if strings.HasPrefix(result, "ERROR:") || strings.HasPrefix(result, "[declined by user]") {
			if !void {
				a.counselCalls--
			}
			eval.ActionTaken = ""
			suggestNote("auto blocked: " + truncateReason(result))
			return
		}
		// Inject as a message from Wakil so the model sees the diagnosis,
		// attributed to the round's starter. The result begins with one
		// line stating that Wakil started this round automatically and the
		// model did not call it — in manual tests the model must never be
		// able to claim "I called mashura__debug myself". No assistant
		// message carries a mashura tool call the model did not make, so
		// the request stays valid without a fabricated tool-call pair.
		a.appendConv(
			proxy.Message{Role: "user", Content: StrPtr(autoCounselHeader(a.counselCalls, len(members), capMax) + result)},
		)
		// Surface the round in the Mashūra tab exactly like a requested
		// round: the synchronous path emits no AsyncJobStartMsg, so emit
		// Start+Done here around the (already-completed) panel, marked as
		// started by Wakil. Cost was already recorded once — runMashuraCore's
		// sync branch — and the tab events are display-only, so no second
		// cost recording happens here. The OpID is op-<turn>-<counselCalls>:
		// counselCalls resets every turn, so a bare counter would collide
		// with the previous turn's tab; the turn sequence is monotonic.
		// The panel is synchronous, so Start and Done both follow the
		// completed panel — the tab is terminal on arrival, never "live".
		// Declined and blocked rounds emit nothing (no round to show).
		opID := fmt.Sprintf("op-%d-%d", a.turnSeq, a.counselCalls)
		a.sendEvent(AsyncJobStartMsg{
			OpID:         opID,
			Label:        fmt.Sprintf("automatic mashura__debug (started by wakil): %s", symptom),
			ToolName:     "mashura__debug (automatic — started by wakil)",
			OriginChatID: a.chatID(),
		})
		a.sendEvent(AsyncJobDoneMsg{
			OpID:         opID,
			Label:        fmt.Sprintf("automatic mashura__debug (started by wakil): %s", symptom),
			ToolName:     "mashura__debug (automatic — started by wakil)",
			Result:       result,
			OriginChatID: a.chatID(),
		})
		a.emitNotice(Dim(fmt.Sprintf("· auto-counsel %d/%d: %s",
			a.counselCalls, capMax, Truncate(result, 120))))
		if a.counselCalls >= capMax {
			a.emitNotice(Dim(fmt.Sprintf(
				"· counsel cap reached (%d/%d) — reverting to suggest for this turn",
				a.counselCalls, capMax)))
		}
		// Mark shown only after the lines above were printed.
		a.struggleSuggested[symptom] = true
		// One automatic round per identity per turn (rule 4): record this
		// identity key against its rule so a later evaluation for the same
		// identity stays silent, while a different identity may still fire,
		// up to the per-turn cap.
		if a.autoCounselDone == nil {
			a.autoCounselDone = map[string]string{}
		}
		a.autoCounselDone[doneKey] = eval.RuleMatched
		if !void {
			eval.ActionTaken = fmt.Sprintf("auto-fired mashura__debug (%d/%d)", a.counselCalls, capMax)
			a.counselCooldownTraces = 4
			a.counselCooldownKey = doneKey
		}
		return
	}
	// suggest
	eval.ActionTaken = ""
	suggestNote("")
}

// truncateReason flattens a blocked-panel result into a short reason for the
// suggest note.
func truncateReason(result string) string {
	r := strings.TrimSpace(result)
	if i := strings.IndexByte(r, '\n'); i >= 0 {
		r = r[:i]
	}
	r = strings.TrimPrefix(r, "ERROR: ")
	return Truncate(r, 120)
}
