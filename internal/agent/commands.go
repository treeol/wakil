package agent

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/memory"
	"github.com/treeol/wakil/internal/proxy"
	"github.com/treeol/wakil/internal/tools"
	"github.com/treeol/wakil/internal/workflow"
	"github.com/treeol/wakil/prompts"
)

// suspendAuto returns a human-readable reason string when auto mode must be
// suspended for this tool call and the interactive gate must fire instead.
// Returns "" when auto mode may proceed without gating.
//
// Every carve-out routes through here so no fall-through can occur without
// a reason, making all auto-suspensions visible and auditable.
//
// Mashūra calls are NOT suspended: opting into /auto covers counsel calls the
// same way headless --auto does (see headlessConfirmer). The ⚡ auto note still
// announces the panel, question, and briefing before the call fires, so cost
// stays visible — it just no longer blocks.
func SuspendAuto(toolName string, app *App, detail string) string {
	switch toolName {
	case "external_backend":
		// Egress consent gate: session context would be sent to an external backend.
		// If the target is a user-configured endpoint in Cfg.Endpoints or a configured
		// Mashura provider, allow egress under /auto or /auto destructive without blocking.
		// Unconfigured external hosts always require explicit approval.
		if app.isConfiguredEgressDetail(detail) {
			if app.Consent().AllowDestructive || app.Consent().AutoApprove {
				return ""
			}
		}
		return "external backend egress (privacy gate)"
	// (Correction capture was removed in 0.8.4 — the "correction_capture"
	// SuspendAuto case is gone.)
	case "save_skill", "update_skill", "forget_skill":
		// Skill writes are immediately active, global, durable, and
		// auto-retrieved into every matching turn. Always require explicit
		// approval — never auto-approved, even in /auto or under a policy
		// "allow" rule. A blind auto-approve would persist untrusted content
		// (potentially from MCP/external sources) into a global store that
		// spreads across workspaces.
		return "skill write (global store consent gate)"
	case "capture_skill_template":
		// Same consent gate as save_skill/update_skill: writes the global store.
		return "skill write (global store consent gate)"
	case "apply_skill_template":
		// Writes global (possibly tainted) skill content — including
		// executable files — into the workspace in one approval. Never
		// auto-approved: the user reviews the file list every time.
		return "skill template apply (multi-file workspace write)"
	case "run_shell", "run_background":
		// run_background detail lines are "$ <cmd> (background)" — the trailing
		// marker is harmless: the destructive check matches on segment-leading
		// tokens. Gating both mirrors headlessConfirmer's carve-out.
		cmd := ShellCmdFromDetail(detail)
		// AllowDestructive (/auto destructive) is the TUI counterpart of the
		// headless --allow-destructive flag: an explicit second opt-in that
		// covers destructive shell commands. Never covers the egress gate.
		if IsDestructiveShell(cmd) && !app.Consent().AllowDestructive {
			return "destructive command"
		}
		// Pre-implementation phases gate only commands that could write: the
		// write-containment invariant is enforced separately by wfPhaseBlock
		// (write_file/edit_file/run_background are rejected outright), so
		// read-only investigative commands (ls, grep, git status) may proceed
		// in auto mode without a prompt.
		if toolName == "run_shell" &&
			app.Workflow != nil && workflow.IsPreImplementPhase(app.Workflow.Phase) && !IsReadOnlyShell(cmd) {
			return "pre-implementation phase (" + app.Workflow.PhaseName() + ")"
		}
	}
	return ""
}

// handleEndpointSwitch switches the session to the named endpoint from
// cfg.Endpoints: reconfigures the client in place (kind, base_url, model,
// auth, sampling) and re-resolves context limits. Subagent clients are built
// from the live parent Client fields at dispatch time, so they inherit the
// new endpoint automatically — nothing is snapshotted at startup.
//
// All Client.* and Cfg.Endpoint writes are under stateMu.Lock to synchronize
// with the turn goroutine's prepareTurn reads.
func handleEndpointSwitch(app *App, name string, note func(string) Cmd) (handled, quit bool, cmd Cmd) {
	handled, quit, cmd, _ = handleEndpointAndModelSwitch(app, name, "", note)
	return handled, quit, cmd
}

// handleEndpointAndModelSwitch switches the session to the named endpoint and optionally
// applies a target model atomically under stateMu.Lock.
func handleEndpointAndModelSwitch(app *App, name, targetModel string, note func(string) Cmd) (handled, quit bool, cmd Cmd, ok bool) {
	ep, found := app.Cfg.Endpoints[name]
	if !found {
		return true, false, note(fmt.Sprintf("endpoint %q not found — %s", name, listEndpoints(app))), false
	}
	if ep.Kind == "" {
		ep.Kind = config.EndpointKindOpenAI
	}
	effectiveModel := ep.Model
	if targetModel != "" {
		effectiveModel = targetModel
	}
	switch ep.Kind {
	case config.EndpointKindOpenAI, config.EndpointKindGoogle:
		if effectiveModel == "" {
			return true, false, note(fmt.Sprintf("endpoint %q: model is required for kind %q — not switching", name, ep.Kind)), false
		}
		if ep.Kind == config.EndpointKindGoogle && ep.BaseURL == "" {
			ep.BaseURL = config.DefaultGoogleBaseURL
		}
	case config.EndpointKindIlmProxy:
		if effectiveModel == "" {
			effectiveModel = "ilm"
		}
	default:
		return true, false, note(fmt.Sprintf("endpoint %q: unknown kind %q — not switching", name, ep.Kind)), false
	}
	if ep.BaseURL == "" {
		return true, false, note(fmt.Sprintf("endpoint %q: base_url is required — not switching", name)), false
	}

	app.stateMu.Lock()
	app.Cfg.Endpoint = ep
	app.Cfg.Endpoint.Model = effectiveModel
	app.Cfg.EndpointName = name
	app.Cfg.BaseURL = ep.BaseURL
	app.Cfg.Model = effectiveModel
	app.endpointGen.Add(1)

	app.Client.BaseURL = strings.TrimRight(ep.BaseURL, "/")
	app.Client.Kind = ep.Kind
	app.Client.Model = effectiveModel
	app.Client.ConfiguredModel = effectiveModel
	app.Client.AuthHeader = app.Cfg.AuthHeader()
	app.Client.Temperature = ep.Temperature
	app.Client.TopP = ep.TopP
	app.Client.MaxTokens = ep.MaxTokens

	if isDirectEndpointKind(ep.Kind) {
		app.SelectedModel = ""
		app.defaultModel = effectiveModel
	} else {
		app.SelectedModel = effectiveModel
		app.defaultModel = effectiveModel
	}
	app.SelectedBackend = ""
	if app.Session != nil {
		app.Session.Model = effectiveModel
	}
	app.stateMu.Unlock()

	msg := fmt.Sprintf("endpoint: switched to %q (kind %s, %s, model %s)", name, ep.Kind, ep.BaseURL, effectiveModel)
	return true, false, Batch(note(msg), resolveBackendCtxCmd(app, "", effectiveModel), fetchModelListCmd(app)), true
}

// listEndpoints renders the configured endpoints with the active one marked.
func listEndpoints(app *App) string {
	if len(app.Cfg.Endpoints) == 0 {
		return "no endpoints configured — add an \"endpoints\" block to config; /backend <endpoint-name> switches between them"
	}
	names := make([]string, 0, len(app.Cfg.Endpoints))
	for n := range app.Cfg.Endpoints {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	b.WriteString("endpoints:")
	for _, n := range names {
		ep := app.Cfg.Endpoints[n]
		kind := ep.Kind
		if kind == "" {
			kind = config.EndpointKindOpenAI
		}
		marker := "  "
		if n == app.Cfg.EndpointName {
			marker = "* "
		}
		fmt.Fprintf(&b, "\n%s%s  (%s, %s, model %s)", marker, n, kind, ep.BaseURL, ep.Model)
	}
	return b.String()
}

// ApplyModelOverride sets the effective model for the session, branching on
// endpoint kind exactly as the live /model command does. Shared by the
// /model command handler and RestoreRepoState (repostate.go) so both paths
// stay in sync — a behavior-preserving extraction of what was previously
// inlined in the /model case.
//
// kind=openai: ConfiguredModel is forced into every request, which would
// make a plain SelectedModel override a silent no-op (apparent success,
// zero effect). Instead this updates the endpoint's effective model for the
// session — the literal string the client sends. No server-side
// validation: a bad name surfaces as a request error, which is honest.
//
// Acquires stateMu.Lock so Client.Model/ConfiguredModel, Cfg.Endpoint.Model,
// SelectedModel, and defaultModel writes are synchronized with the turn
// goroutine's prepareTurn reads.
func ApplyModelOverride(app *App, model string) {
	app.stateMu.Lock()
	defer app.stateMu.Unlock()
	if isDirectEndpointKind(app.Cfg.ActiveEndpoint().Kind) {
		app.Client.ConfiguredModel = model
		app.Client.Model = model
		app.Cfg.Endpoint.Model = model
		app.SelectedModel = "" // direct mode: ConfiguredModel is the single source
		app.defaultModel = model
		if app.Session != nil {
			app.Session.Model = model
		}
		return
	}
	app.SelectedModel = model
	if app.Session != nil {
		app.Session.Model = model
	}
}

// shellCmdFromDetail extracts the raw shell command from the detail string that
// app.go passes to Confirmer for run_shell calls. The format is:
//
//	"$ <command>\n  (<exec>, cwd=<path>)"
//
// In pre-IMPLEMENT workflow phases a "⚠ workflow phase: …" line precedes the
// "$ <command>" line, so scan for the first line with the "$ " marker rather
// than assuming it is line one. Falls back to the first line for robustness.
func ShellCmdFromDetail(detail string) string {
	for _, line := range strings.Split(detail, "\n") {
		if cmd, ok := strings.CutPrefix(strings.TrimSpace(line), "$ "); ok {
			return cmd
		}
	}
	line, _, _ := strings.Cut(detail, "\n")
	return strings.TrimSpace(line)
}

// handleTUICommand processes slash commands locally without touching the agent.
// Returns (handled, quit, cmd) where cmd is a Cmd that produces the
// response message. All messages are returned as Cmds — never via EventSink —
// because this function is called from within Update, and calling Send from
// inside the event loop risks a deadlock.
// splitRoleEndpointModel delegates to config.SplitEndpointModel.
func splitRoleEndpointModel(cfg config.Config, s string) (string, string) {
	return config.SplitEndpointModel(cfg, s)
}

// rolePriceNote returns " (unpriced)" when the role's endpoint is a local
// openai-kind endpoint with no configured inference price.
func rolePriceNote(a *App, endpoint string) string {
	kind := ""
	if endpoint != "" {
		if ep, err := a.Cfg.NormalizeEndpoint(endpoint); err == nil {
			kind = ep.Kind
		}
	} else {
		kind = a.Cfg.ActiveEndpoint().Kind
	}
	if kind == config.EndpointKindOpenAI || kind == config.EndpointKindGoogle {
		if _, priced := a.Cfg.Costs.InferenceCost(1000); !priced {
			return " (unpriced)"
		}
	}
	return ""
}

func HandleTUICommand(line string, app *App) (handled, quit bool, cmd Cmd) {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "/") {
		return false, false, nil
	}
	fields := strings.Fields(line)

	note := func(text string) Cmd {
		return NoteCmd(text)
	}

	switch fields[0] {
	case "/new", "/reset":
		// Snapshot the old session BEFORE rotation so finalization (index ingest
		// + end-of-session summary) can run on it in the Cmd closure. The old
		// transcript was already persisted by the previous turn's deferred
		// SaveSession; we ingest from the in-memory session for immediacy. The
		// closure runs off the event loop (same pattern as /compact and
		// /handoff), so the summarizer's blocking network call is safe.
		var oldSession Session
		hasOld := false
		if app.Session != nil {
			oldSession = *app.Session
			hasOld = oldSession.ChatID != ""
		}
		app.NewConversation(NewChatID())
		chatID := ShortID(app.Client.ChatID)
		isSub := app.IsSubagent
		return true, false, func() Msg {
			if !isSub && app.SessionHistory != nil && hasOld {
				finalizeCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				defer cancel()
				app.finalizeSessionHistory(finalizeCtx, oldSession)
			}
			return NewConvMsg{Note: "fresh conversation: " + chatID}
		}

	case "/cwd":
		return true, false, note("cwd: " + app.Exec.Cwd())

	case "/prune":
		// /prune on|off|stat us — per-chat runtime toggle for per-round
		// value pruning. No config write; persisted with the session.
		if len(fields) > 1 {
			switch fields[1] {
			case "on":
				app.stateMu.Lock()
				app.setPruneOverride("on")
				app.invalidatePreambleForPruneLocked()
				app.stateMu.Unlock()
				app.SaveSession()
				return true, false, note("prune: on (schema property + prompt from next request; older rounds unrated — auto-stub only)")
			case "off":
				app.stateMu.Lock()
				app.setPruneOverride("off")
				app.invalidatePreambleForPruneLocked()
				app.stateMu.Unlock()
				app.SaveSession()
				return true, false, note("prune: off (no new pruning; existing stubs stay)")
			case "status":
				return true, false, note(app.pruneToggleStatus() + " · " + app.pruneStatusLine())
			default:
				return true, false, note("usage: /prune [on|off|status]")
			}
		}
		return true, false, note(app.pruneToggleStatus())

	case "/mode":
		if len(fields) > 1 {
			arg := fields[1]
			switch arg {
			case "standard", "long-session", "long":
				mode := arg
				if mode == "long" {
					mode = "long-session"
				}
				if err := app.SetContextMode(mode); err != nil {
					return true, false, note(err.Error())
				}
				app.saveRepoState(func(s *RepoState) { s.ContextMode = mode })
				if mode == "standard" {
					return true, false, note("context mode: standard (full history sent)")
				}
				return true, false, note("context mode: long-session — finished requests are collapsed to question + answer")
			case "status":
				collapsedCount := 0
				if a, ok := app.CollapsedCount(); ok {
					collapsedCount = a
				}
				_, sentSize := app.ConvStats()
				_, fullSize := app.ConvStatsFull()
				msg := fmt.Sprintf("context mode: %s · %d collapsed · sent ~%dk · full ~%dk",
					app.ContextMode(), collapsedCount, sentSize/1024, fullSize/1024)
				if app.Cfg.Mashura != nil {
					lv, members, _ := app.effectiveMashura("review")
					msg += fmt.Sprintf("\n mashūra: level %s · %d member(s)", lv, len(members))
				}
				if app.pruneEnabled() {
					msg += " · " + app.pruneStatusLine()
				}
				msg += " · billed " + app.costStatusLine()
				msg += "\n" + app.dataPolicyStatusLines()
				return true, false, note(msg)
			default:
				return true, false, note("usage: /mode [standard|long-session|status]")
			}
		}
		// Bare /mode: show both exec backend and context mode.
		return true, false, note("exec: " + app.Exec.Describe() + " · context: " + app.ContextMode() + "\n" + app.dataPolicyStatusLines())

	case "/styles":
		return true, false, note(app.HandleStyleCommand(fields))

	case "/prompt":
		if len(fields) > 1 {
			arg := fields[1]
			switch arg {
			case "full", "core":
				if err := app.SetPromptMode(arg); err != nil {
					return true, false, note(err.Error())
				}
				app.saveRepoState(func(s *RepoState) { s.PromptMode = arg })
				if arg == "full" {
					return true, false, note("prompt mode: full (complete system prompt always loaded)")
				}
				if app.AgentCorePrompt == "" {
					return true, false, note("prompt mode: core — custom prompt file used (no embedded split)")
				}
				return true, false, note("prompt mode: core — lean preamble, extension lazy-loaded on task detection")
			case "status":
				coreLen := len(app.AgentCorePrompt)
				extLen := len(app.AgentExtensionPrompt)
				fullLen := len(app.AgentPrompt)
				status := fmt.Sprintf("prompt mode: %s · core=%d ext=%d full=%d", app.PromptMode(), coreLen, extLen, fullLen)
				if !app.PromptUsingEmbedded && app.PromptOverrideVersion < prompts.PromptVersion {
					if app.PromptOverrideVersion == 0 {
						status += fmt.Sprintf(" · override has no version (built-in v%d)", prompts.PromptVersion)
					} else {
						status += fmt.Sprintf(" · override v%d (built-in v%d)", app.PromptOverrideVersion, prompts.PromptVersion)
					}
				}
				return true, false, note(status)
			default:
				return true, false, note("usage: /prompt [full|core|status]")
			}
		}
		return true, false, note("prompt: " + app.PromptMode())

	case "/history":
		sentLen, sentSize := app.ConvStats()
		_, fullSize := app.ConvStatsFull()
		return true, false, note(fmt.Sprintf("%d messages · sent ~%d chars · full ~%d chars (max %d)",
			sentLen, sentSize, fullSize, app.Cfg.MaxChars))

	case "/keep":
		if len(fields) < 2 {
			return true, false, note("usage: /keep <n> — exempt request n from collapse; /keep off <n> removes the exemption")
		}
		if fields[1] == "off" {
			if len(fields) < 3 {
				return true, false, note("usage: /keep off <n>")
			}
			n, err := strconv.Atoi(fields[2])
			if err != nil || n <= 0 {
				return true, false, note("usage: /keep off <n> — n must be a positive request number")
			}
			app.RemoveKeep(n)
			return true, false, note(fmt.Sprintf("request %d will be collapsed again at the next request", n))
		}
		n, err := strconv.Atoi(fields[1])
		if err != nil || n <= 0 {
			return true, false, note("usage: /keep <n> — n must be a positive request number")
		}
		if err := app.AddKeep(n); err != nil {
			return true, false, note(err.Error())
		}
		return true, false, note(fmt.Sprintf("request %d kept in full context (exempt from collapse)", n))

	case "/grants":
		if len(fields) > 1 && fields[1] == "clear" {
			app.ClearGrants()
			return true, false, note("session grants cleared")
		}
		grants := app.Grants()
		if len(grants) == 0 {
			return true, false, note("no active session grants")
		}
		names := make([]string, 0, len(grants))
		for _, g := range grants {
			names = append(names, g.Tool)
		}
		return true, false, note("session grants: " + strings.Join(names, ", ") + " (/grants clear to remove)")

	case "/auto":
		// /auto destructive — separate explicit opt-in for destructive shell
		// commands (TUI counterpart of headless --allow-destructive). Requires
		// auto mode to already be ON so the grant is always a deliberate second
		// step, never part of the first toggle.
		if len(fields) > 1 {
			if fields[1] != "destructive" {
				return true, false, note("usage: /auto | /auto destructive")
			}
			if !app.Consent().AutoApprove {
				return true, false, note("auto mode is OFF — enable /auto first, then /auto destructive")
			}
			cur := app.Consent().AllowDestructive
			app.SetAllowDestructive(!cur)
			if !cur {
				return true, false, note("⚠ destructive auto-approve: ON — rm, mv, git reset, … run without prompting\n" +
					"  still confirmed: external-backend egress; /auto destructive again to revoke")
			}
			return true, false, note("destructive auto-approve: OFF — destructive commands require confirmation again")
		}
		newAuto := !app.Consent().AutoApprove
		// Persist the toggle (TUI-only: HandleTUICommand is never invoked from
		// the headless "wakil run" path — see repostate.go's RestoreRepoState
		// doc comment for why AutoApprove restore must stay TUI-only).
		// Deliberately NOT reached from the /auto destructive branch above,
		// and RepoState has no field for AllowDestructive regardless — that
		// grant can never be written to disk from here.
		app.saveRepoState(func(s *RepoState) { s.AutoApprove = newAuto })
		if newAuto {
			app.SetAutoApprove(true)
			// Notify the wiring manager AFTER the consent change is applied,
			// so subsequent rotations restore AutoApprove from RepoState
			// instead of re-seeding from the --auto CLI flag (Phase 2:
			// clears the AutoExplicit guard process-locally). No-op when
			// the callback is nil (headless, tests).
			if app.OnAutoToggled != nil {
				app.OnAutoToggled()
			}
			return true, false, note("auto mode: ON — tool calls approved without prompting\n" +
				"  still confirmed: destructive shell commands (opt in with /auto destructive), external-backend egress")
		}
		// OFF: clear both AutoApprove and AllowDestructive atomically (pair
		// invariant — the destructive grant never outlives the auto session).
		app.RevokeAuto()
		if app.OnAutoToggled != nil {
			app.OnAutoToggled()
		}
		return true, false, note("auto mode: OFF — tool calls require confirmation")

	case "/rawtools":
		newRaw := !app.RawTools
		app.SetRawToolsValue(newRaw)
		app.saveRepoState(func(s *RepoState) { s.RawTools = newRaw })
		if newRaw {
			return true, false, note("raw tool results: ON — full output kept in context (cap disabled)")
		}
		cap := app.Cfg.ToolResultCap
		if cap <= 0 {
			return true, false, note("raw tool results: OFF — cap is set to unlimited in config")
		}
		return true, false, note(fmt.Sprintf("raw tool results: OFF — results capped at %d chars", cap))

	case "/compact":
		// Long-session gate (plan 2.1a): a forced /compact in long mode
		// MATERIALIZES all collapsed turns back into Conv and destroys the
		// collapse records and archive pointers — the whole point of the
		// mode. It is destructive to long-mode session state and therefore
		// requires the explicit "/compact force" syntax.
		if app.IsLongSession() && !(len(fields) > 1 && fields[1] == "force") {
			return true, false, note("compact: refused in long-session mode — a forced compact materializes collapsed requests and destroys their archive pointers. If you really want that, run /compact force. Prefer collapse_context instead (it frees context without destroying records).")
		}
		return true, false, func() Msg {
			ok, err := app.Compact(context.Background(), app.summarizeFn(), true)
			if err != nil {
				// A failed /compact (e.g. history summary failure) will be
				// retried at the next /compact — name it.
				return SysNoteMsg{Text: "compact: " + err.Error() + "\nnext: try again with /compact in the next turn"}
			}
			if !ok {
				return SysNoteMsg{Text: "nothing to compact (transcript fits within keep_bytes window)"}
			}
			app.SaveSession()
			return CompactedMsg{}
		}

	case "/handoff":
		// /handoff summarizes the current session, stores the summary in
		// durable memory, saves the old session, and starts a new session.
		// The summarization runs in the Cmd closure (off the event loop, same
		// as /compact); the conversation rotation happens in the TUI's
		// HandoffMsg handler on the event loop to avoid races.
		//
		// Args: "proceed" = auto-start continuation turn (original behavior);
		// "stop" or no arg = display summary and wait for input (default).
		proceed := false
		if len(fields) > 2 {
			return true, false, note("usage: /handoff [proceed|stop]")
		}
		if len(fields) == 2 {
			switch fields[1] {
			case "proceed":
				proceed = true
			case "stop":
				proceed = false
			default:
				return true, false, note("usage: /handoff [proceed|stop]")
			}
		}
		return true, false, func() Msg {
			msg := performHandoff(context.Background(), app, proceed)
			// Stamp Proceed on error returns too — performHandoff returns early
			// HandoffMsg{Err:...} without setting Proceed (zero-value=false).
			if hm, ok := msg.(HandoffMsg); ok {
				hm.Proceed = proceed
				return hm
			}
			return msg
		}

	case "/verify":
		// /verify runs deterministic verification commands (tests, lint, build)
		// via the consent gate. Commands come from config.Verify or auto-detection
		// from project manifests. Results are appended to the step log when a
		// workflow is active, and always shown in the transcript.
		return true, false, func() Msg {
			cmds := ResolveVerifyCommands(app)
			if len(cmds) == 0 {
				return SysNoteMsg{Text: "verify: no commands configured or detected\n" +
					"  add \"verify\": [\"go test ./...\"] to config, or ensure a manifest (go.mod, package.json, …) exists"}
			}
			outcome := RunVerification(context.Background(), app, cmds)
			return SysNoteMsg{Text: outcome.Summarize()}
		}

	case "/sessions":
		// "/sessions all" shows every session regardless of workspace; bare
		// "/sessions" is scoped to the current workspace (with a hidden-count
		// hint when other-workspace sessions exist).
		all := len(fields) > 1 && fields[1] == "all"
		// The listing reconciles the resume index (a cold index decodes every
		// session once), so it is computed in the Cmd goroutine, never on the
		// UI goroutine.
		chatID := app.Client.ChatID
		scope := SessionScope{Workspace: app.SessionWorkspace(), All: all, IncludeLegacy: true}
		return true, false, func() Msg {
			return SysNoteMsg{Text: SessionListText(chatID, scope)}
		}

	case "/remember":
		// /remember <query> searches prior session transcripts in the current
		// workspace (current session excluded). On a match it folds the recalled
		// context into the model conversation and starts a turn (RememberTurnMsg),
		// so wakil can respond conversationally — "gathered context… sure, we did
		// this and that." With no match it returns a display-only note. It runs in
		// a Cmd closure because the first call lazily backfills the search index
		// (I/O).
		query := strings.Join(fields[1:], " ")
		// Snapshot session identity at INVOCATION time (on the event loop), NOT
		// inside the async Cmd: if the user runs /new, /resume, or /handoff while
		// the (up to 30s) search runs, Client.ChatID/SessionWorkspace mutate. The
		// TUI guard must compare against these invocation-time values to reject a
		// stale result that would otherwise fold into a switched session.
		originChatID := app.Client.ChatID
		originWorkspace := app.SessionWorkspace()
		// Snapshot workflow-active state too: under an active workflow app.Send
		// interleaves the directive between envelopes, defeating the strip; and
		// reading app.Workflow from the async goroutine would race the event loop.
		workflowActive := app.Workflow != nil
		return true, false, func() Msg {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if strings.TrimSpace(query) == "" {
				return SysNoteMsg{Text: "usage: /remember <query>"}
			}
			// Under an active workflow, app.Send interleaves the workflow directive
			// between the memory envelope and the folded session envelope
			// ([memory][directive][session][query]), which would defeat the
			// contiguous feedback-loop strip and leave recalled content indexable.
			// Degrade to the display-only path in that case (recall stays available
			// without the risky fold). Uses the raw search so no live mutable App
			// state (Client.ChatID / SessionWorkspace) is read from this goroutine.
			if workflowActive {
				results, err := app.rememberSearchRaw(ctx, query, originWorkspace, originChatID)
				if err != nil {
					return SysNoteMsg{Text: "remember: " + err.Error() + "\nnext: try again with /remember in the next turn"}
				}
				if len(results) == 0 {
					return SysNoteMsg{Text: fmt.Sprintf("no prior sessions matched %q (indexed sessions are searchable once their transcript is saved)", query)}
				}
				return SysNoteMsg{Text: formatRememberResults(results)}
			}
			results, err := app.rememberSearchRaw(ctx, query, originWorkspace, originChatID)
			if err != nil {
				return SysNoteMsg{Text: "remember: " + err.Error() + "\nnext: try again with /remember in the next turn"}
			}
			if len(results) == 0 {
				return SysNoteMsg{Text: fmt.Sprintf("no prior sessions matched %q (indexed sessions are searchable once their transcript is saved)", query)}
			}
			return RememberTurnMsg{
				Query:           query,
				RecalledNote:    formatRememberNote(results),
				UserText:        buildRememberUserText(query, results),
				OriginChatID:    originChatID,
				OriginWorkspace: originWorkspace,
			}
		}

	case "/recall":
		// /recall <chatID> [ordinal|start-end] fetches specific verbatim indexed
		// turns from a user-named prior session and folds them into the
		// conversation as an untrusted envelope (user-gated retrieval). Unlike
		// /remember, it is invoked BY session ID (full or unique ShortID prefix),
		// and the current session MAY be recalled (explicit target). Range is
		// optional: bare ordinal, "start-end" (inclusive), or omitted for the whole
		// session. It runs in a Cmd closure (lazy backfill + GetTurns I/O).
		if len(fields) < 2 {
			return true, false, note("usage: /recall <session-id> [ordinal|start-end]")
		}
		if len(fields) > 3 {
			return true, false, note("usage: /recall <session-id> [ordinal|start-end]")
		}
		idArg := fields[1]
		rangeArg := ""
		if len(fields) >= 3 {
			rangeArg = fields[2]
		}
		// Parse the range up front (cheap, deterministic) so malformed ranges fail
		// immediately rather than after I/O.
		from, to, err := parseRecallRange(rangeArg)
		if err != nil {
			return true, false, note("recall: " + err.Error())
		}
		// Invocation-time snapshot (event-loop safe) — do not read mutable App
		// state from the async goroutine.
		originChatID := app.Client.ChatID
		originWorkspace := app.SessionWorkspace()
		workflowActive := app.Workflow != nil
		return true, false, func() Msg {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			// Under an active workflow the fold is unsafe (Send interleaves the
			// directive between envelopes, defeating the strip) — degrade to a
			// display note.
			if workflowActive {
				chatID, err := app.recallResolveChatID(ctx, originWorkspace, idArg)
				if err != nil {
					return SysNoteMsg{Text: "recall: " + err.Error()}
				}
				turns, err := app.recallFetchTurns(ctx, chatID, originWorkspace, from, to)
				if err != nil {
					return SysNoteMsg{Text: "recall: " + err.Error()}
				}
				if len(turns) == 0 {
					return SysNoteMsg{Text: "recall: no indexed turns for session " + ShortID(chatID) + " in that range"}
				}
				return SysNoteMsg{Text: formatRecallNote(chatID, turns, true) + "\n" + formatRecallTurns(turns)}
			}
			chatID, err := app.recallResolveChatID(ctx, originWorkspace, idArg)
			if err != nil {
				return SysNoteMsg{Text: "recall: " + err.Error()}
			}
			turns, err := app.recallFetchTurns(ctx, chatID, originWorkspace, from, to)
			if err != nil {
				return SysNoteMsg{Text: "recall: " + err.Error()}
			}
			if len(turns) == 0 {
				return SysNoteMsg{Text: "recall: no indexed turns for session " + ShortID(chatID) + " in that range"}
			}
			return RecallTurnMsg{
				ChatID:          chatID,
				RecalledNote:    formatRecallNote(chatID, turns, true),
				UserText:        buildRecallUserText(chatID, idArg, rangeArg, turns),
				OriginChatID:    originChatID,
				OriginWorkspace: originWorkspace,
			}
		}

	case "/resume":
		arg := ""
		if len(fields) > 1 {
			arg = fields[1]
		}
		scope := SessionScope{Workspace: app.SessionWorkspace(), IncludeLegacy: true}
		if arg == "all" {
			scope.All = true
			arg = ""
		}
		// Bare "/resume" (no id/prefix, no "all") opens the interactive picker
		// instead of silently loading the most recent session — the deliberate
		// UX change: browsing/selecting is now the default, not a fallback.
		// An explicit id/prefix still resumes directly without the picker.
		if arg == "" {
			return true, false, func() Msg {
				// Index only: the TUI reconciles in the background, so this Cmd never
				// waits for a cold index.
				_, _, hidden, err := ListResumeEntries(scope, false)
				if err != nil {
					return SysNoteMsg{Text: "resume: " + err.Error() + "\nnext: run /resume again"}
				}
				return OpenResumePickerMsg{Scope: scope, Hidden: hidden}
			}
		}
		return true, false, func() Msg {
			s, err := LoadSession(arg)
			if err != nil {
				return SysNoteMsg{Text: "resume: " + err.Error() + "\nnext: run /resume again"}
			}
			return ResumeSessionMsg(app, s)
		}

	case "/session":
		if len(fields) >= 3 && fields[1] == "name" {
			label := strings.Join(fields[2:], " ")
			label = strings.Trim(label, `"'`)
			if app.Session == nil {
				return true, false, note("no active session")
			}
			app.SetSessionLabelValue(label)
			return true, false, note("session labeled: " + label)
		}
		return true, false, note(`usage: /session name "<label>"`)

	case "/image":
		if len(fields) < 2 {
			app.stateMu.RLock()
			images := app.PendingImages
			app.stateMu.RUnlock()
			if len(images) > 0 {
				labels := make([]string, len(images))
				for i, img := range images {
					labels[i] = img.Placeholder()
				}
				return true, false, note(fmt.Sprintf("%d image(s) queued:\n  %s", len(images), strings.Join(labels, "\n  ")))
			}
			return true, false, note("usage: /image <path> [path2 ...] | /image clipboard — attach image(s) to your next message")
		}
		// /image clipboard — delegate to the TUI's clipboard reader (the agent
		// package has no clipboard access; it returns a sentinel Cmd that the
		// TUI recognizes and replaces with its own clipboard-reading command).
		if fields[1] == "clipboard" {
			return true, false, clipboardImageCmd()
		}
		// Load all requested paths; collect errors so one bad path doesn't
		// leave earlier valid images queued while later ones are skipped.
		var errs []string
		attached := 0
		for _, p := range fields[1:] {
			img, err := proxy.LoadImage(p)
			if err != nil {
				errs = append(errs, err.Error())
				continue
			}
			app.AddPendingImage(img) // H8: route through locked App method
			attached++
		}
		msg := fmt.Sprintf("attached %d image(s) — will be sent with your next message", attached)
		if len(errs) > 0 {
			msg += "\n  errors: " + strings.Join(errs, "; ")
		}
		return true, false, note(msg)

	case "/mcp":
		args := fields[1:]
		// /mcp reconnect NAME — blocking network call; run in the Cmd goroutine.
		if len(args) >= 2 && args[0] == "reconnect" {
			name := strings.Join(args[1:], " ")
			return true, false, func() Msg {
				if app.MCP == nil {
					return SysNoteMsg{Text: "no MCP servers configured"}
				}
				if err := app.MCP.Reconnect(context.Background(), name); err != nil {
					return SysNoteMsg{Text: fmt.Sprintf("reconnect %q: %v", name, err)}
				}
				// The reconnect rebuilds with the per-repo level live (round-2
				// finding #8: the gate must honor the restored override, not "").
				toolList := BuildTools(app.Cfg, app.Exec.Cwd(), app.MCP, app.MashuraLevelOverride)
				// Context modules: BuildTools above discarded its fresh
				// registry. Refresh the STORED registry instead so the
				// reconnected server's tools stay consistent (a reconnect
				// that returns a different tool set updates the module and
				// re-announces it; a reconnect that fails marks it
				// disconnected). The tool array itself stays the frozen
				// one when the switch is on (BuildTools returns the
				// core-only array in that case). The returned names are
				// consumed by the next flushPendingModuleEvents, which
				// observes the same registry state; this closure runs on
				// the Cmd goroutine, so it never appends to Conv itself.
				if app.Modules != nil && app.MCP != nil {
					app.Modules.refreshMCPModulesSilently(app.MCP, true)
				}
				return MCPReconnectedMsg{Name: name, Tools: toolList}
			}
		}
		// /mcp list — fast, compute in-line but still return as Cmd.
		return true, false, note(mcpStatus(args, app))

	case "/backend":
		// /backend is deprecated — prefer /model <provider>:<model> or /model <endpoint>.
		// Kept for backward compatibility.
		const backendDeprecationNotice = " (deprecated: prefer /model <provider>:<model>)"
		if isDirectEndpointKind(app.Cfg.ActiveEndpoint().Kind) {
			if len(fields) >= 2 {
				spec := fields[1]
				epName, targetModel := splitRoleEndpointModel(app.Cfg, spec)
				if epName != "" {
					handled, quit, cmd, _ := handleEndpointAndModelSwitch(app, epName, targetModel, func(s string) Cmd { return note(s + backendDeprecationNotice) })
					return handled, quit, cmd
				}
				return handleEndpointSwitch(app, spec, func(s string) Cmd { return note(s + backendDeprecationNotice) })
			}
			return true, false, note(listEndpoints(app) + "\n" + backendDeprecationNotice)
		}
		// /backend [<name>[/<model-path>]] — set or show the current backend selection.
		// When <name> contains a slash (e.g. "openrouter/anthropic/claude-opus-4-8"),
		// the part before the first slash is the backend name and the full string is
		// sent as the model field so the proxy can route by model prefix.
		if len(fields) >= 2 {
			arg := fields[1]
			app.SetBackendSelection(arg)
			selected := app.SelectedBackendLocked()
			selectedModel := app.SelectedModelLocked()
			msg := "backend: set to " + selected
			if selectedModel != "" {
				msg += " · model: " + selectedModel
			}
			msg += backendDeprecationNotice
			// Persist (ilm-proxy kind only — this branch is unreachable for
			// kind=openai, which is repurposed above as the endpoint switcher).
			app.saveRepoState(func(s *RepoState) {
				s.Backend = selected
				if selectedModel != "" {
					s.Model = selectedModel
				}
				s.EndpointName = app.Cfg.EndpointName
			})
			// /backend with a model is a model override too — notify the
			// wiring manager so ModelExplicit is cleared for future rotations.
			if app.OnModelToggled != nil {
				app.OnModelToggled()
			}
			// Re-probe context limits for the new backend so dynamic thresholds
			// (compact_at_frac etc.) scale to the new window. The result arrives
			// as BackendCtxLimitMsg and is applied safely in the TUI event loop.
			return true, false, Batch(note(msg), resolveBackendCtxCmd(app, selected, selectedModel))
		}
		// No arg: report current selection and last-used.
		cur := app.SelectedBackendLocked()
		if cur == "" {
			cur = "(proxy default)"
		}
		used := ""
		if app.Client != nil {
			used = app.Client.LastUsedBackend()
		}
		if used == "" {
			used = "(none yet)"
		}
		msg := "backend: selected=" + cur + " · last-used=" + used
		selModel := app.SelectedModelLocked()
		if selModel != "" {
			msg += " · model=" + selModel
		}
		msg += backendDeprecationNotice
		return true, false, note(msg)

	case "/sandbox":
		// /sandbox — what the sandbox is: backend, profile, risk label,
		// services, forwards, grants (read-only; it changes nothing).
		if len(fields) > 1 {
			return true, false, note("usage: /sandbox")
		}
		return true, false, note(app.renderSandboxState())

	case "/taint":
		// /taint — show the session's taint state and the distinct
		// external-content exposures that latched the taint signal (A.6).
		// No arguments; any argument is rejected with usage. The non-tainted
		// state is "no known external exposure" (computeTainted returns
		// TaintUnknown, not TaintFalse — the command must not assert a state
		// the system doesn't track).
		if len(fields) > 1 {
			return true, false, note("usage: /taint")
		}
		return true, false, note(app.renderTaintState())

	case "/model":
		// /model [<name>] — set or show the model override for this session.
		// /model reader <model|off> — set the session reader-role override
		// (0.8.24). The reader scope is parsed here (not as a top-level
		// command) because /model already owns the model surface; plain
		// /model lists main + reader + writer lines.
		if len(fields) >= 2 && strings.EqualFold(fields[1], "reader") {
			// /model reader [<model>|off] — set, show, or disable the
			// session reader-role model. The reader runs on the active
			// endpoint; the override is session-scoped and persisted in
			// RepoState like /model. No server-side validation: a bad name
			// surfaces as a reader fallback at runtime, honestly.
			if len(fields) >= 3 {
				if len(fields) > 3 {
					return true, false, note("usage: /model reader <model|off>")
				}
				name := fields[2]
				if strings.EqualFold(name, "off") {
					// "off" clears the session override AND disables the
					// reader for the session. The disabled flag wins over
					// both the override and the config until the next
					// /model reader <model> re-enables (which clears it
					// via SetReaderModelOverride). The RepoState save
					// carries the cleared override so off survives a
					// restart (RepoState restore applies ReaderDisabled).
					app.SetReaderModelOverride("")
					app.SetReaderEndpointOverride("", "")
					app.SetReaderDisabled(true)
					app.saveRepoState(func(s *RepoState) {
						s.ReaderModel = ""
						s.ReaderEndpoint = ""
						s.ReaderDisabled = true
					})
					return true, false, note("reader: off")
				}
				ep, model := splitRoleEndpointModel(app.Cfg, name)
				if model == "" {
					return true, false, note("reader: model required")
				}
				if ep != "" {
					if _, err := app.Cfg.NormalizeEndpoint(ep); err != nil {
						return true, false, note(fmt.Sprintf("reader endpoint %q: %v \u2014 not set", ep, err))
					}
					app.SetReaderEndpointOverride(ep, app.EffectiveReaderBackend())
				}
				app.SetReaderModelOverride(model)
				app.saveRepoState(func(s *RepoState) {
					s.ReaderModel = model
					if ep != "" {
						s.ReaderEndpoint = ep
					}
					s.ReaderDisabled = false
				})
				disp := model
				if ep != "" {
					disp = ep + ":" + model
				}
				return true, false, note("reader: set to " + disp)
			}
			cur := app.EffectiveReaderModel()
			if cur == "" {
				cur = "off"
			}
			return true, false, note("reader: " + cur)
		}
		if len(fields) >= 2 && strings.EqualFold(fields[1], "writer") {
			// /model writer [<model>|off] — set, show, or disable the
			// session writer-role model. Runs on the active endpoint;
			// persisted in RepoState like /model reader.
			if len(fields) >= 3 {
				if len(fields) > 3 {
					return true, false, note("usage: /model writer <model|off>")
				}
				name := fields[2]
				if strings.EqualFold(name, "off") {
					app.SetWriterModelOverride("")
					app.SetWriterEndpointOverride("", "")
					app.SetWriterDisabled(true)
					app.resetWriterRun()
					app.saveRepoState(func(s *RepoState) {
						s.WriterModel = ""
						s.WriterEndpoint = ""
						s.WriterDisabled = true
					})
					return true, false, note("writer: off")
				}
				ep, model := splitRoleEndpointModel(app.Cfg, name)
				if model == "" {
					return true, false, note("writer: model required")
				}
				if ep != "" {
					if _, err := app.Cfg.NormalizeEndpoint(ep); err != nil {
						return true, false, note(fmt.Sprintf("writer endpoint %q: %v \u2014 not set", ep, err))
					}
					app.SetWriterEndpointOverride(ep, app.EffectiveWriterBackend())
				}
				app.SetWriterModelOverride(model)
				app.resetWriterRun()
				app.saveRepoState(func(s *RepoState) {
					s.WriterModel = model
					if ep != "" {
						s.WriterEndpoint = ep
					}
					s.WriterDisabled = false
				})
				disp := model
				if ep != "" {
					disp = ep + ":" + model
				}
				return true, false, note("writer: set to " + disp)
			}
			cur := app.EffectiveWriterModel()
			if cur == "" {
				cur = "off"
			}
			return true, false, note("writer: " + cur)
		}
		// kind=openai: pass A forces ConfiguredModel into every request, which
		// would make /model a silent no-op (apparent success, zero effect).
		// Instead, update the endpoint's effective model for the session —
		// the literal string the client sends. No server-side validation: a
		// bad name surfaces as a request error, which is honest.
		if len(fields) >= 2 {
			if len(fields) > 2 {
				return true, false, note("usage: /model <model> | /model <endpoint>:<model> | /model <endpoint> | /model reader <model|off> | /model writer <model|off>")
			}
			spec := fields[1]
			epName, targetModel := splitRoleEndpointModel(app.Cfg, spec)
			if epName != "" {
				if targetModel == "" {
					return true, false, note("model: model required after endpoint prefix " + epName + ":")
				}
				handled, quit, cmd, ok := handleEndpointAndModelSwitch(app, epName, targetModel, note)
				if ok {
					app.saveRepoState(func(s *RepoState) {
						s.Model = targetModel
						s.EndpointName = app.Cfg.EndpointName
					})
					if app.OnModelToggled != nil {
						app.OnModelToggled()
					}
				}
				return handled, quit, cmd
			}

			// Check if spec without colon matches a configured endpoint or provider alias shorthand.
			resolvedEP := ""
			if _, exists := app.Cfg.Endpoints[spec]; exists {
				resolvedEP = spec
			} else if aliasEP := config.ResolveProviderAliasEndpoint(app.Cfg, spec); aliasEP != "" {
				resolvedEP = aliasEP
			}
			if resolvedEP != "" {
				ep := app.Cfg.Endpoints[resolvedEP]
				if ep.Model != "" || ep.Kind == config.EndpointKindIlmProxy {
					handled, quit, cmd, ok := handleEndpointAndModelSwitch(app, resolvedEP, ep.Model, note)
					if ok {
						app.saveRepoState(func(s *RepoState) {
							s.Model = ep.Model
							s.Backend = ""
							s.EndpointName = app.Cfg.EndpointName
						})
						if app.OnModelToggled != nil {
							app.OnModelToggled()
						}
					}
					return handled, quit, cmd
				}
				return true, false, note(fmt.Sprintf("endpoint %q has no default model — usage: /model %s:<model>", resolvedEP, spec))
			}
			model := spec
			isOpenAI := isDirectEndpointKind(app.Cfg.ActiveEndpoint().Kind)
			ApplyModelOverride(app, model)
			// Persist: repo-state stores the literal model string regardless
			// of endpoint kind, since ApplyModelOverride clears SelectedModel
			// for openai kind — reading SelectedModel back here would lose
			// the value. See repo-state-plan.md fix #2.
			app.saveRepoState(func(s *RepoState) {
				s.Model = model
				s.EndpointName = app.Cfg.EndpointName
			})
			// Notify the wiring manager that the user has set /model, so
			// subsequent rotations restore Model from RepoState instead of
			// re-seeding from the --model CLI flag (Phase 2: clears the
			// ModelExplicit guard process-locally). No-op when nil.
			if app.OnModelToggled != nil {
				app.OnModelToggled()
			}
			if isOpenAI {
				msg := "model: set to " + model + " (endpoint " + app.Cfg.EndpointName + ")"
				return true, false, Batch(note(msg), resolveBackendCtxCmd(app, "", model))
			}
			msg := "model: set to " + model
			// Re-resolve limits for the selected backend + new model.
			return true, false, Batch(note(msg), resolveBackendCtxCmd(app, app.SelectedBackend, model))
		}
		cur := app.SelectedModelLocked()
		if cur == "" {
			cur = app.EffectiveModelLocked()
		}
		reader := app.EffectiveReaderModel()
		if reader == "" {
			reader = "off"
		} else {
			if ep := app.EffectiveReaderEndpoint(); ep != "" {
				reader = ep + ":" + reader
			}
			reader += rolePriceNote(app, app.EffectiveReaderEndpoint())
		}
		writer := app.EffectiveWriterModel()
		if writer == "" {
			writer = "off"
		} else {
			if ep := app.EffectiveWriterEndpoint(); ep != "" {
				writer = ep + ":" + writer
			}
			writer += rolePriceNote(app, app.EffectiveWriterEndpoint())
		}
		return true, false, note("model: " + cur + "\nreader: " + reader + "\nwriter: " + writer)

	case "/subagent":
		// /subagent [<endpoint-name>|inherit] — set, show, or reset which
		// endpoint dispatch_subagent targets for this session. Deliberately a
		// distinct command, not an overload of /model or /backend: both of
		// those parse only fields[1] and silently drop any further token, so
		// a scope-modifier form like "/model subagent <name>" would set the
		// model to the literal string "subagent" and silently discard the
		// intended endpoint name — see the discovery scan's parsing-trap note.
		// Session-scoped, like /model; the config file's subagent_endpoint is
		// the persistent default this overrides.
		if len(fields) >= 2 {
			name := fields[1]
			if name == "inherit" {
				app.SetSubagentEndpointOverride("")
				app.subagentLimitsCachePtr = nil
				app.saveRepoState(func(s *RepoState) { s.SubagentEndpoint = "" })
				return true, false, note("subagent endpoint: inherit (parent endpoint)")
			}
			if _, err := app.Cfg.NormalizeEndpoint(name); err != nil {
				return true, false, note(fmt.Sprintf("subagent endpoint %q: %v — not set", name, err))
			}
			app.SetSubagentEndpointOverride(name)
			app.subagentLimitsCachePtr = nil
			app.saveRepoState(func(s *RepoState) { s.SubagentEndpoint = name })
			return true, false, note("subagent endpoint: set to " + name)
		}
		epName := resolveSubagentEndpointName(app)
		if epName == "" {
			return true, false, note("subagent endpoint: inherit (parent endpoint)")
		}
		view, _ := app.resolveSubagentEndpointView(epName)
		return true, false, note(fmt.Sprintf("subagent endpoint: %s (kind %s, model %s)", epName, view.kind, view.model))

	case "/submodel":
		// /submodel [<name>|inherit] — set, show, or reset the model override
		// for dispatch_subagent, mirroring /model's semantics but scoped to
		// subagents. Overrides only the model string; kind/base_url/auth are
		// left to /subagent (or inherit). Composes with /subagent: set the
		// endpoint with /subagent, then the model with /submodel. No
		// server-side validation — a bad name surfaces as a request error.
		// Session-scoped, like /model.
		if len(fields) >= 2 {
			name := fields[1]
			if name == "inherit" {
				app.SetSubagentModelOverride("")
				// Clear the limits cache so the next dispatch re-probes with
				// the endpoint's original model, not the stale override.
				app.subagentLimitsCachePtr = nil
				app.saveRepoState(func(s *RepoState) { s.SubagentModel = "" })
				return true, false, note("subagent model: inherit (endpoint model)")
			}
			ep, model := splitRoleEndpointModel(app.Cfg, name)
			if model == "" {
				return true, false, note("subagent model: model required")
			}
			if ep != "" {
				if _, err := app.Cfg.NormalizeEndpoint(ep); err != nil {
					return true, false, note(fmt.Sprintf("subagent endpoint %q: %v — not set", ep, err))
				}
				app.SetSubagentEndpointOverride(ep)
			}
			app.SetSubagentModelOverride(model)
			app.subagentLimitsCachePtr = nil
			app.saveRepoState(func(s *RepoState) {
				s.SubagentModel = model
				if ep != "" {
					s.SubagentEndpoint = ep
				}
			})
			return true, false, note("subagent model: set to " + name)
		}
		cur := app.SubagentModelOverrideLocked()
		if cur == "" {
			// Show what the child will actually use: the override if set,
			// else the resolved endpoint's model.
			epName := resolveSubagentEndpointName(app)
			view, _ := app.resolveSubagentEndpointView(epName)
			cur = view.model
		}
		return true, false, note("subagent model: " + cur)

	case "/maxpar":
		// /maxpar [<N>] — set or show the max concurrent dispatch_subagent
		// workers. Values ≤ 1 mean sequential; default is 2. Capped at 64 to
		// prevent huge semaphore allocation. Session-scoped, persisted to
		// repo-state like /model and /submodel.
		if len(fields) >= 2 {
			n, err := strconv.Atoi(fields[1])
			if err != nil || n < 1 {
				return true, false, note("maxpar: must be a positive integer (1 = sequential)")
			}
			const maxParCap = 64
			if n > maxParCap {
				n = maxParCap
			}
			app.SetMaxParallel(n)
			app.saveRepoState(func(s *RepoState) { s.MaxParallelSubagents = n })
			if n == maxParCap {
				return true, false, note(fmt.Sprintf("max parallel subagents: set to %d (capped at %d)", n, maxParCap))
			}
			return true, false, note(fmt.Sprintf("max parallel subagents: set to %d", n))
		}
		cur := app.MaxParallelLocked()
		if cur < 1 {
			cur = 1
		}
		return true, false, note(fmt.Sprintf("max parallel subagents: %d", cur))

	case "/maxctx":
		// /maxctx [<chars>] — cap the effective context window for models
		// with large claimed contexts (e.g. 1M tokens) that become unreliable
		// past ~200k chars. Applied as min(computed_effective, cap) before
		// compaction fractions. 0 = disabled (use full model context).
		// Session-scoped, persisted to repo-state.
		if len(fields) >= 2 {
			n, err := strconv.Atoi(fields[1])
			if err != nil || n < 0 {
				return true, false, note("maxctx: must be a non-negative integer (0 = disabled)")
			}
			app.SetMaxCtxOverride(n)
			app.saveRepoState(func(s *RepoState) { s.EffectiveCtxMaxChars = &n })
			if n == 0 {
				return true, false, note("effective context cap: disabled (using full model context)")
			}
			// Show the resulting thresholds so the user knows what they get.
			compactAt, _, hardMax := app.activeThresholds()
			return true, false, note(fmt.Sprintf("effective context cap: %d chars (compact at ~%dk, hard max ~%dk)",
				n, compactAt/1000, hardMax/1000))
		}
		cap := app.EffectiveCtxCap()
		if cap <= 0 {
			return true, false, note("effective context cap: disabled (using full model context)")
		}
		compactAt, _, hardMax := app.activeThresholds()
		return true, false, note(fmt.Sprintf("effective context cap: %d chars (compact at ~%dk, hard max ~%dk)",
			cap, compactAt/1000, hardMax/1000))

	case "/thinking", "/think":
		// /thinking — set or show the OpenRouter reasoning parameter for
		// extended-thinking models. Controls whether the model uses reasoning
		// tokens and at what intensity/budget.
		//
		//   /thinking                     — show current setting
		//   /thinking medium              — set effort level
		//   /thinking medium 8000         — set effort + max_tokens budget
		//   /thinking off                 — disable reasoning
		//   /thinking 8000                — set only max_tokens (no effort)
		//
		// Valid effort levels: max, xhigh, high, medium, low, minimal, none, off.
		// "off" is a convenience alias for clearing all reasoning settings (nil
		// reasoning parameter — the model's default behavior applies).
		//
		// Session-scoped, persisted to repo-state. Only sent for kind=openai
		// endpoints (OpenRouter, reasoning-capable local servers); ilm-proxy
		// endpoints ignore it.
		if len(fields) < 2 {
			effort := app.ReasoningEffortLocked()
			maxTok := app.ReasoningMaxTokensLocked()
			if effort == "" && maxTok == 0 {
				return true, false, note("thinking: not set (default: " + DefaultReasoningEffort + ")")
			}
			msg := "thinking:"
			if effort != "" {
				msg += " effort=" + effort
			}
			if maxTok > 0 {
				msg += fmt.Sprintf(" max_tokens=%d", maxTok)
			}
			return true, false, note(msg)
		}
		// Parse arguments. The first arg may be an effort level, "off", or a
		// number (max_tokens only). The optional second arg is always max_tokens.
		validEffort := map[string]bool{
			"max": true, "xhigh": true, "high": true,
			"medium": true, "low": true, "minimal": true, "none": true,
		}
		arg := fields[1]
		if arg == "off" || arg == "none" {
			// Explicitly disable reasoning — "off"/"none" sets effort to "none"
			// so applyReasoningToClientLocked sets Client.Reasoning = nil,
			// overriding the built-in default.
			app.stateMu.Lock()
			app.ReasoningEffort = "none"
			app.ReasoningMaxTokens = 0
			app.applyReasoningToClientLocked()
			app.stateMu.Unlock()
			app.saveRepoState(func(s *RepoState) {
				s.ReasoningEffort = "none"
				s.ReasoningMaxTokens = 0
			})
			return true, false, note("thinking: off (reasoning disabled)")
		}
		effort := ""
		maxTok := 0
		if validEffort[strings.ToLower(arg)] {
			effort = strings.ToLower(arg)
			// Optional second arg: max_tokens.
			if len(fields) >= 3 {
				n, err := strconv.Atoi(fields[2])
				if err != nil || n < 0 {
					return true, false, note("thinking: max_tokens must be a non-negative integer")
				}
				maxTok = n
			}
		} else {
			// First arg is a number → max_tokens only (no effort).
			n, err := strconv.Atoi(arg)
			if err != nil || n < 0 {
				return true, false, note("thinking: usage: /thinking [off|<effort> [max_tokens]|<max_tokens>]\n  effort: max, xhigh, high, medium, low, minimal, none")
			}
			maxTok = n
		}
		app.stateMu.Lock()
		app.ReasoningEffort = effort
		app.ReasoningMaxTokens = maxTok
		app.applyReasoningToClientLocked()
		app.stateMu.Unlock()
		app.saveRepoState(func(s *RepoState) {
			s.ReasoningEffort = effort
			s.ReasoningMaxTokens = maxTok
		})
		msg := "thinking:"
		if effort != "" {
			msg += " effort=" + effort
		}
		if maxTok > 0 {
			msg += fmt.Sprintf(" max_tokens=%d", maxTok)
		}
		if effort == "" && maxTok == 0 {
			msg += " (model default)"
		}
		return true, false, note(msg)

	case "/counsel":
		// /counsel [auto [N]|suggest|off|reset] — set or show the auto-counsel mode.
		// Bare /counsel always shows the evaluation diagnostics, including
		// when the level is off (the canonical silent exit this exists to
		// explain). Setting the mode is still refused at level off: the
		// "is off" note below is the last line before the switch.
		if len(fields) >= 2 && app.Cfg.Mashura != nil {
			// The refusal keys on debug — the tool that fires — matching
			// resolveCounselMode. A review: off override never gates counsel.
			if lv, _, _ := app.effectiveMashura("debug"); lv == config.MashuraLevelOff {
				return true, false, note("Mashūra is off. Turn it on: /mashura low|medium|high (per-repo) or set \"mashura\": {\"level\": \"medium\", ...} in config.")
			}
		}
		if len(fields) < 2 {
			// Bare /counsel shows the mode plus the last struggle evaluation
			// as the detector saw it, so a silent run is explainable: the
			// trace window, the rule that matched (or none), the resolved
			// mode with its source, and the action taken or the reason
			// nothing was shown.
			mode, source := app.resolveCounselMode()
			msg := "counsel mode: " + mode + " (source: " + source + ")"
			if mode == "auto" {
				cap := app.autoCounselCap()
				if app.counselCapIsDefault() {
					msg += fmt.Sprintf(" (cap: %d/turn, default)", cap)
				} else {
					msg += fmt.Sprintf(" (cap: %d/turn)", cap)
				}
			}
			eval := app.lastStruggleEvalLocked()
			if eval.TraceWindow == "" {
				// No evaluation recorded yet this session: evaluate the
				// current state read-only (does not mutate suggestion state).
				eval = app.struggleEvaluationSnapshot()
				switch {
				case eval.RuleMatched == "none":
					eval.ActionTaken = "nothing shown: no struggle rule matched"
				case eval.ResolvedMode == "off":
					eval.ActionTaken = "nothing shown: mode off"
				case eval.ResolvedMode == "auto":
					// The "would show" preview takes the cap and
					// availability into account: announce what would
					// actually happen, not just the mode name.
					if !app.mashuraAvailable() {
						eval.ActionTaken = "would show: suggest hint (auto not run: no panel members or key)"
					} else if cap := app.autoCounselCap(); app.CounselCallsCount() >= cap {
						eval.ActionTaken = fmt.Sprintf("would show: suggest hint (auto not run: cap %d/%d reached)", app.CounselCallsCount(), cap)
					} else {
						_, members, _ := app.effectiveMashura("debug")
						eval.ActionTaken = fmt.Sprintf("would show: auto-counsel fires mashura__debug (level %s, %d members, single pass, round %d of %d)", eval.Level, len(members), app.CounselCallsCount()+1, cap)
					}
				default:
					eval.ActionTaken = "would show: " + eval.ResolvedMode
				}
			}
			msg += "\nlast evaluation:\n"
			msg += "  trace window (tool target ok/failed, repeat):\n"
			for _, line := range strings.Split(eval.TraceWindow, "\n") {
				msg += "    " + line + "\n"
			}
			msg += "  rule matched: " + eval.RuleMatched + "\n"
			if eval.Symptom != "" {
				msg += "  symptom: " + eval.Symptom + "\n"
			}
			if eval.RuleMatched != "none" {
				// Rule 4: a round already fired for this symptom identity withholds a second one. Name the rule that fired so the user sees why nothing new was started.
				if fired, ok := app.AutoCounselDoneFor(eval.SymptomKey); ok {
					msg += "  automatic round withheld: already fired for this symptom this turn (" + fired + ")\n"
				}
			}
			msg += "  resolved mode: " + eval.ResolvedMode + " (source: " + eval.ModeSource + ")"
			if eval.Level != "" {
				msg += " · level: " + eval.Level
			}
			msg += "\n  action: " + eval.ActionTaken
			return true, false, note(msg)
		}
		switch fields[1] {
		case "auto":
			// /counsel auto [N]: bare auto keeps the current cap or the
			// default; an explicit N (including 0) is the user's cap.
			if len(fields) >= 3 {
				n, err := strconv.Atoi(fields[2])
				if err != nil || n < 0 {
					return true, false, note("usage: /counsel auto [N] (N ≥ 0)")
				}
				app.stateMu.Lock()
				app.CounselMode = "auto"
				app.MaxCounsel = n
				app.CounselMaxSet = true
				app.stateMu.Unlock()
				app.saveRepoState(func(s *RepoState) {
					s.CounselMode = "auto"
					s.MaxCounsel = n
					s.MaxCounselCapSet = true
				})
				return true, false, note(fmt.Sprintf("counsel mode: auto (cap: %d/turn)", n))
			}
			cap := app.autoCounselCap()
			app.SetCounselModeValue("auto", cap)
			app.saveRepoState(func(s *RepoState) {
				s.CounselMode = "auto"
				// A bare /counsel auto keeps the cap's existing source:
				// the default stays the default (not user-set), so the
				// default remains visible in /counsel and /mashura.
			})
			return true, false, note(fmt.Sprintf("counsel mode: auto (cap: %d/turn)", cap))
		case "suggest":
			app.SetCounselModeValue("suggest", 0)
			app.saveRepoState(func(s *RepoState) { s.CounselMode = "suggest" })
			return true, false, note("counsel mode: suggest (hint only, no auto-fire)")
		case "off":
			app.SetCounselModeValue("off", 0)
			app.saveRepoState(func(s *RepoState) { s.CounselMode = "off" })
			return true, false, note("counsel mode: off (silent)")
		case "reset":
			// Clear the session and per-repo choice so the level decides again.
			app.stateMu.Lock()
			app.CounselMode = ""
			app.MaxCounsel = 0
			app.CounselMaxSet = false
			app.stateMu.Unlock()
			app.saveRepoState(func(s *RepoState) {
				s.CounselMode = ""
				s.MaxCounsel = 0
				s.MaxCounselCapSet = false
			})
			mode, source := app.resolveCounselMode()
			return true, false, note(fmt.Sprintf("counsel mode reset — the level now decides (mode: %s, source: %s)", mode, source))
		default:
			return true, false, note("usage: /counsel auto [N]|suggest|off|reset")
		}

	case "/mashura":
		return handleMashuraCommand(fields, app)

	case "/zdr":
		return handleDataSwitchCommand(fields, app, "zdr")

	case "/region":
		return handleDataSwitchCommand(fields, app, "region")

	case "/network":
		return handleNetworkCommand(fields, app)

	case "/plan":
		return HandlePlanCommand(fields, app)

	case "/learn":
		// /learn asks the PROXY to synthesize and persist a fact — a plain
		// OpenAI endpoint has no such machinery and a bare model would
		// improvise "understood, I'll remember that": a fabricated success.
		// Hard-fail client-side; the request must never reach the model.
		//
		// Note: the host-side memory tools (memory_put, memory_search) work
		// on ALL endpoints and are the alternative for OpenAI-kind sessions.
		// /learn and memory_put are intentionally separate: /learn uses the
		// proxy's conversation-scoped, auto-synthesized memory; memory_put
		// uses the host-side, workspace-scoped, manually-curated store.
		if kind := app.Cfg.ActiveEndpoint().Kind; isDirectEndpointKind(kind) {
			epName := app.Cfg.EndpointName
			if epName == "" {
				epName = "(unnamed)"
			}
			return true, false, note(fmt.Sprintf(
				"/learn requires an ilm-proxy endpoint — current endpoint %q is kind %q.\n"+
					"  The proxy memory (conversation-scoped, auto-synthesized) is not available.\n"+
					"  Use the memory_put tool instead (workspace-scoped, works on all endpoints).",
				epName, kind))
		}
		return true, false, func() Msg { return LearnTurnMsg{} }

	case "/repostate":
		// /repostate [clear] — show or clear the per-folder terminal settings
		// remembered for this workspace (model/backend/subagent/rawtools/auto,
		// plus the per-repo /zdr and /region overrides).
		if len(fields) >= 2 && fields[1] == "clear" {
			if err := ClearRepoState(app); err != nil {
				return true, false, note("repostate: clear failed: " + err.Error())
			}
			// In-memory overrides track the deleted file: a clear that left
			// them set would silently re-persist on the next /zdr write.
			app.stateMu.Lock()
			app.ZDROverride = ""
			app.RegionOverride = ""
			app.applyDataPolicyToClientLocked()
			app.stateMu.Unlock()
			return true, false, note("repostate: cleared for " + app.SessionWorkspace() +
				" (this session's current values are unchanged)")
		}
		return true, false, note(DescribeRepoState(app))

	case "/init":
		return true, false, func() Msg {
			summary, err := handleInitCommand(app)
			if err != nil {
				return SysNoteMsg{Text: "/init: " + err.Error()}
			}
			return SysNoteMsg{Text: summary}
		}

	case "/review":
		// /review [ref] runs a read-only code review over the current diff
		// (unstaged changes by default, or against a git ref like HEAD~1).
		// Dispatches a discovery-tier subagent with a fixed rubric
		// (correctness, tests, security, style). The reviewer is strictly
		// read-only — zero file mutations.
		ref := strings.Join(fields[1:], " ")
		return true, false, func() Msg {
			report, err := handleReviewCommand(context.Background(), app, ref)
			if err != nil {
				return SysNoteMsg{Text: "/review: " + err.Error()}
			}
			return SysNoteMsg{Text: report}
		}

	case "/repomap":
		// /repomap rebuilds the repo map (lightweight file-tree outline)
		// and shows a preview. Use /repomap --symbols for a symbol-level map.
		wantSymbols := len(fields) > 1 && fields[1] == "--symbols"
		return true, false, func() Msg {
			if wantSymbols {
				summary, err := handleSymbolMapCommand(context.Background(), app)
				if err != nil {
					return SysNoteMsg{Text: "/repomap --symbols: " + err.Error()}
				}
				return SysNoteMsg{Text: summary}
			}
			summary, err := handleRepoMapCommand(context.Background(), app)
			if err != nil {
				return SysNoteMsg{Text: "/repomap: " + err.Error()}
			}
			return SysNoteMsg{Text: summary}
		}

	case "/skill-creation":
		return true, false, handleSkillCreationCommand(app, fields)

	case "/skills":
		return true, false, func() Msg {
			return SysNoteMsg{Text: handleSkillsCommand(context.Background(), app, fields)}
		}

	case "/skill-create":
		// /skill-create <topic> — research a topic via a tools-tier subagent
		// and save the draft as a skill after explicit user confirmation.
		// See skill_create.go for the safety model.
		topic := strings.Join(fields[1:], " ")
		return true, false, func() Msg {
			report, err := handleSkillCreateCommand(context.Background(), app, topic)
			if err != nil {
				return SysNoteMsg{Text: "/skill-create: " + err.Error()}
			}
			return SysNoteMsg{Text: report}
		}

	case "/help":
		return true, false, note(helpTextTUI)

	case "/rewind":
		// /rewind — show checkpoint list or rewind N checkpoints.
		// N=1 = undo last turn, N=2 = undo last 2 turns, etc.
		if len(fields) < 2 {
			return true, false, note(app.checkpointStatus())
		}
		n, err := strconv.Atoi(fields[1])
		if err != nil || n < 1 {
			return true, false, note("usage: /rewind <N> — N is checkpoints to rewind (1 = last turn)")
		}
		// Refuse rewind during an active workflow — rewinding without
		// resetting the workflow state would leave it inconsistent.
		if app.Workflow != nil {
			return true, false, note("⚠ cannot rewind during an active workflow — /plan abort first")
		}
		return true, false, func() Msg {
			result := app.rewind(n)
			app.SaveSession()
			// Return both a RewoundMsg (for TUI viewport resync) and a
			// SysNoteMsg (for the user-visible summary). Batch lets the
			// TUI process both.
			return BatchMsg{Cmds: []Cmd{
				func() Msg { return RewoundMsg{} },
				func() Msg { return SysNoteMsg{Text: result.Summary()} },
			}}
		}

	case "/quit", "/exit":
		return true, true, nil

	default:
		return true, false, note("unknown command — /help for the list")
	}
}

// handlePlanCommand processes all /plan subcommands. Called from handleTUICommand.
func HandlePlanCommand(fields []string, app *App) (handled, quit bool, cmd Cmd) {
	note := func(text string) Cmd {
		return NoteCmd(text)
	}

	if len(fields) < 2 {
		return true, false, note("usage: /plan <task> | /plan status | /plan abort | /plan approve")
	}

	switch fields[1] {
	case "status":
		if app.Workflow == nil {
			return true, false, note("no active workflow")
		}
		statusNote := "workflow:\n" + app.Workflow.StatusString()
		// Plan quarantine: in a tainted session, the plan can't be handed off
		// (writes to plan/current are redirected to plan/tainted/<chatID>/).
		if app.computeTainted() == memory.TaintTrue {
			statusNote += "\ntainted — not handed off"
		}
		return true, false, note(statusNote)

	case "abort":
		app.SetWorkflow(nil)
		return true, false, note("workflow aborted")

	case "verify":
		if app.Workflow == nil ||
			app.Workflow.Phase != workflow.WFImplement ||
			app.Workflow.StepIdx <= app.Workflow.StepCount {
			return true, false, note("no active workflow in verify state (/plan verify is for after all steps complete)")
		}
		return true, false, func() Msg { return WFFinalReviewMsg{} }

	case "review":
		// Phase acknowledgments (/plan approve, /plan review) are ONLY ever
		// user-typed commands — handlePlanCommand is only called from handleKey
		// which requires a physical tea.KeyMsg (from the TUI layer). Auto mode never invokes these
		// commands; its only workflow shortcut is in HandleReviewOracle, which
		// auto-advances PAST a review only when that review ran successfully
		// (a failed/unavailable review always parks and waits for the user).
		if app.Workflow == nil ||
			(app.Workflow.Phase != workflow.WFReview && app.Workflow.Phase != workflow.WFPresent) {
			return true, false, note("no active workflow in review state (/plan review works from WFReview or WFPresent)")
		}
		// Transition to WFReview so the WFReview auto-retry path in
		// handleWorkflowTransition picks up and calls handleReviewOracle when
		// the turn completes. For WFReview this is a no-op; for WFPresent it
		// enables the voluntary re-review that refreshes ReviewPlanHash.
		app.UpdateWorkflow(func(w *workflow.WorkflowState) { w.Phase = workflow.WFReview })
		return true, false, func() Msg {
			return WFStartTurnMsg{Note: "running oracle plan review", UserText: "continue"}
		}

	case "approve":
		// Phase acknowledgments are only ever user-typed — see /plan review above.
		if app.Workflow == nil {
			return true, false, note("no active workflow (use /plan <task> to start one)")
		}
		switch app.Workflow.Phase {
		case workflow.WFReview:
			// User force-skips the oracle review. Log the reason so the plan file
			// is an honest record: "REVIEW skipped with reason: <why oracle failed>".
			reason := app.Workflow.ReviewSkipReason
			if reason == "" {
				reason = "oracle review was unavailable"
			}
			WFWriteReviewSkipForce(context.Background(), app, reason)
			app.UpdateWorkflow(func(w *workflow.WorkflowState) {
				w.ReviewSkipReason = ""
				w.Phase = workflow.WFPresent
			})
			stepLabel := strconv.Itoa(app.Workflow.StepCount)
			return true, false, note(fmt.Sprintf(
				"· oracle review skipped (logged) — plan ready (%s steps)\n"+
					"  type /plan approve again to begin step-by-step implementation", stepLabel))

		case workflow.WFPresent:
			// Stale-review detection: if ## Plan changed since the oracle reviewed it,
			// warn and require a second approve. Phase acknowledgments are user-only
			// (see /plan review comment above) so this gate cannot be auto-bypassed.
			stepLabel := strconv.Itoa(app.Workflow.StepCount)
			// Capture identity NOW (command time), not when the closure runs:
			// the closure executes later in its own goroutine, and the
			// approval must apply to the workflow the user was looking at.
			live := app.Workflow
			return true, false, func() Msg {
				wf := app.WorkflowCopy()
				if wf == nil {
					return SysNoteMsg{Text: "no active workflow"}
				}
				stale := func() Msg {
					return SysNoteMsg{Text: "· workflow changed while /plan approve was running — nothing approved (use /plan status)"}
				}
				// Check for plan modification since last review.
				if wf.ReviewPlanHash != "" && app.Exec != nil {
					if content, err := app.Exec.ReadFile(context.Background(), wf.PlanPath); err == nil {
						if workflow.HashPlanSection(content) != wf.ReviewPlanHash && !wf.ReviewStaleWarned {
							if !app.UpdateWorkflowIf(live, func(w *workflow.WorkflowState) { w.ReviewStaleWarned = true }) {
								return stale()
							}
							return SysNoteMsg{Text: "⚠ plan modified since last review — " +
								"/plan review recommended (approve again to proceed anyway)"}
						}
					}
				}
				// Second approve (warned) or no hash stored — proceed, but only if
				// the same workflow is still active and still awaiting approval.
				advanced := false
				app.UpdateWorkflowIf(live, func(w *workflow.WorkflowState) {
					if w.Phase != workflow.WFPresent {
						return
					}
					w.ReviewStaleWarned = false
					w.Phase = workflow.WFImplement
					w.StepIdx = 1
					advanced = true
				})
				if !advanced {
					return stale()
				}
				return WFStartTurnMsg{
					Note:     "approved — starting implementation: step 1/" + stepLabel,
					UserText: "continue",
				}
			}

		case workflow.WFImplement:
			wf := app.Workflow
			if wf.StepIdx > wf.StepCount {
				// Force-close from verify state. Log that flags were not resolved
				// so the step log is an honest record of the workflow outcome.
				wfWriteFinalLog(context.Background(), app, "FINAL REVIEW: workflow force-closed with unresolved flags.")
				app.SetWorkflow(nil)
				return true, false, note("· workflow force-closed (unresolved flags logged to step log)")
			}
			// Paused by every-step oracle critique — advance to next step.
			app.UpdateWorkflow(func(w *workflow.WorkflowState) { w.StepIdx++ })
			if wf.StepIdx > wf.StepCount {
				// The paused step was the last — run the final review now.
				if app.Cfg.WFFinalReview {
					return true, false, func() Msg { return WFFinalReviewMsg{} }
				}
				app.SetWorkflow(nil)
				return true, false, note("· workflow complete — all steps done")
			}
			stepLabel := strconv.Itoa(wf.StepCount)
			return true, false, func() Msg {
				return WFStartTurnMsg{
					Note:     fmt.Sprintf("oracle critique acknowledged — step %d/%s", wf.StepIdx, stepLabel),
					UserText: "continue",
				}
			}

		default:
			return true, false, note("no workflow awaiting approval (use /plan status)")
		}

	default:
		// /plan [--oracle=MODE] <task text>
		// Parse optional --oracle=VALUE flag; remaining tokens form the task.
		var oracleMode string
		var taskParts []string
		for _, f := range fields[1:] {
			if strings.HasPrefix(f, "--oracle=") {
				oracleMode = strings.TrimPrefix(f, "--oracle=")
			} else {
				taskParts = append(taskParts, f)
			}
		}
		if oracleMode != "" {
			switch oracleMode {
			case "every-step", "on-deviation", "phases-only":
				// phases-only is an alias of on-deviation (normalized by
				// WorkflowState.EffectiveOracleMode).
			default:
				return true, false, note("unknown oracle mode " + strconv.Quote(oracleMode) +
					" — use every-step or on-deviation (phases-only is an alias of on-deviation)")
			}
		}
		if len(taskParts) == 0 {
			return true, false, note("usage: /plan [--oracle=MODE] <task>")
		}
		task := strings.Join(taskParts, " ")
		capturedOracleMode := oracleMode
		return true, false, func() Msg {
			content := workflow.WFInitPlanContent(task)
			// Resolve the plan path to absolute once, using the executor's cwd at
			// workflow start. All subsequent readers use this absolute path so that
			// later cwd changes inside the executor cannot misroute a read or write.
			planPath := ".wakil/plan.md"
			if app.Exec != nil {
				planPath = filepath.Join(app.Exec.Cwd(), ".wakil", "plan.md")
				if _, err := app.Exec.RunShell(context.Background(), "mkdir -p .wakil"); err != nil {
					return SysNoteMsg{Text: "workflow: could not create .wakil dir: " + err.Error()}
				}
				if _, err := app.Exec.WriteFile(context.Background(), planPath, content); err != nil {
					return SysNoteMsg{Text: "workflow: could not write plan.md: " + err.Error()}
				}
			}
			app.SetWorkflow(&workflow.WorkflowState{
				Task:       task,
				Phase:      workflow.WFGather,
				PlanPath:   planPath,
				OracleMode: capturedOracleMode,
			})
			note := "workflow started: gather — " + Truncate(task, 60)
			if capturedOracleMode != "" {
				note += " (oracle: " + capturedOracleMode + ")"
			}
			return WFStartTurnMsg{Note: note, UserText: "continue"}
		}
	}
}

// mcpStatus builds the /mcp listing string.
func mcpStatus(args []string, app *App) string {
	hasSomething := (app.MCP != nil && len(app.MCP.Servers()) > 0) || app.Cfg.SearXngURL != ""
	if !hasSomething {
		return "no tool servers configured (add mcp_servers or searxng_url to config)"
	}

	var sb strings.Builder
	if app.MCP != nil {
		for _, srv := range app.MCP.SnapshotServers() {
			icon := "✓"
			if srv.Status == "failed" {
				icon = "✗"
			} else if srv.Status == "connecting" {
				icon = "…"
			}
			sb.WriteString(fmt.Sprintf("%s %s [%s] (mcp)", icon, srv.Name, srv.Status))
			if srv.Err != nil {
				sb.WriteString(": " + srv.Err.Error())
			}
			sb.WriteByte('\n')
			for _, t := range srv.Tools {
				sb.WriteString(fmt.Sprintf("    • %s%s%s: %s\n", srv.Name, mcpNS, t.Name, t.Description))
			}
		}
	}
	if app.Cfg.SearXngURL != "" {
		sb.WriteString("✓ searxng [connected] (native)\n")
		for _, t := range tools.SearxngTools() {
			sb.WriteString(fmt.Sprintf("    • %s: %s\n", t.Function.Name, Truncate(t.Function.Description, 70)))
		}
	}
	return strings.TrimRight(sb.String(), "\n")
}

const helpTextTUI = `/new, /reset         fresh conversation (new chat_id, clears viewport)
/model <name>        set the model for this session (e.g. or:meta/muse-ember-1.1, google:gemini-2.5-pro)
/model               show current model and role models
/model reader <name|off>  set reader model (e.g. or:meta/muse-ember-1.1, off)
/model writer <name|off>  set writer model (e.g. or:meta/muse-ember-1.1, off)
/submodel <name>     set model for dispatch_subagent (e.g. or:meta/muse-ember-1.1, inherit)
/submodel inherit    reset subagent model to the endpoint's configured model
/submodel            show current subagent model
/subagent <name>     set which endpoint dispatch_subagent targets this session
/subagent inherit    reset dispatch_subagent to follow the parent's endpoint
/subagent            show current subagent endpoint selection
/backend <name>      (deprecated: prefer /model) set the backend/endpoint for this session
/sandbox             show the sandbox: backend, profile, risk label, services, grants
/taint               show session taint state and external-content exposures
/maxpar <N>          set max concurrent dispatch_subagent workers (1 = sequential, max 64)
/maxpar              show current max parallel subagents
/maxctx <chars>      cap effective context for large models (e.g. 200000 = ~200k chars; 0 = disabled)
/maxctx              show current effective context cap and resulting thresholds
/plan <task>         start a gather→plan→review→implement workflow for <task>
/plan --oracle=MODE  set per-run oracle schedule (every-step|on-deviation; phases-only is an alias of on-deviation)
/plan status         show current workflow phase and step
/plan approve        approve the plan; force-skip review (logged); advance past pauses
/plan review         retry the oracle plan review (when review is pending/unavailable)
/plan verify         re-run the final oracle review (in verify state after gaps flagged)
/plan abort          cancel the active workflow
/verify              run the configured/detected verification commands (tests, lint, build)
/skill-create <topic> research a topic and save it as a skill (asks for confirmation)
/skill-creation [off|on|auto|auto-mashura|default] [session]  show/set automatic skill creation
                     (per repo; "session" = this session only). /skill-creation now [key] [paths…] builds one now
/skills [review|show <id> [full]|approve <id> [replace]|reject <id>|recent|undo <key>|confirm <key>]  manage skill drafts and auto-created skills
/compact             summarize older turns now (frees context, improves performance)
/compact force       required in long-session mode (materializes collapsed requests)
/handoff [proceed|stop] summarize session → store in memory → start fresh session
                     default (or stop): display summary and wait for input
                     proceed: auto-start continuation turn (original behavior)
/learn               send "learn this for next time" — proxy synthesises a fact to save (ilm-proxy only; use memory_put on OpenAI endpoints)
/counsel auto|suggest|off  auto-counsel mode: auto=fire mashura__debug on struggle, suggest=hint, off=silent
/counsel                   show current counsel mode and per-turn cap
/zdr [on|off|auto|reset]   show/set the per-repo zero-data-retention switch (enforced on OpenRouter)
/region [eu|us|off|reset]  show/set the per-repo OpenRouter region pin (eu.openrouter.ai / us.openrouter.ai)
/network [host|open|reset] show/set the hisn session network mode (host = default; open = public TCP only, meant for code you trust, needs kernel 6.7+ with Landlock ABI v4; next session start)
/mashura                   show mashura panel/model/limit status
/mashura panel add <name> <models> [--mode panel|fallback|debate]  create a panel
/mashura panel rm <name>   remove a panel
/mashura panel <name> [--mode <mode>]  show or set panel mode
/mashura map <tool> <panel>  map a counsel tool (review|debug|decide|check) to a panel
/mashura model <model-id>  set the default mashura model
/mashura maxtokens <N>     set max tokens for mashura responses
/mashura timeout <seconds> set timeout for mashura calls
/thinking [effort] [max_tokens]  show/set reasoning (off|max|xhigh|high|medium|low|minimal|none)
/think                alias for /thinking
/auto                toggle: auto-approve tool calls without prompting (shown as AUTO in status)
                     still confirmed: destructive shell commands, external-backend egress
                     in /plan: a successful review auto-approves the plan and starts implementation
/auto destructive    toggle: also auto-approve destructive shell commands (rm, mv, git reset, …)
                     requires /auto ON; cleared when /auto goes OFF; shown as AUTO! in status
/grants              list session-scoped tool grants; /grants clear removes them
/rawtools            toggle: include full tool output in context (default: capped at tool_result_cap)
/repostate           show terminal settings remembered for this folder (model/backend/auto/…)
/repostate clear     delete the remembered settings for this folder
/cwd                 show executor working directory
/mode [standard|long-session|long|status]  show exec backend / set context mode
/output [simple|debug] toggle or set output mode (simple = compact ledger, debug = verbose)
                     also toggled by alt+v or F3
/prompt [full|core|status]  show/set prompt mode (core = lean preamble, extension lazy-loaded)
/styles              show loaded style guides and actual session state
/styles enable|disable <language|all>  control this session (no config changes)
/prune [on|off|status]  toggle per-round value pruning for this chat (schema + prompt from next request; persisted with session)
/keep <n>            keep request n in full context (exempt from long-session collapse)
/keep off <n>        remove the keep exemption for request n
/history             transcript size
/sessions            list saved sessions for this folder (★ = current); /sessions all = every folder
/resume [<id>|all]   resume a saved session by id prefix; omit for a picker (all = every folder)
/remember <query>    search prior sessions in this folder and fold matching context in
/recall <id> [n|a-b] fetch verbatim turns from a named prior session into context
/session name "..."  label the current session (shown in /sessions listing)
/mcp                 list tool servers and tools
/mcp reconnect NAME  reconnect a named MCP server
/info                toggle the info panel (proxy/model/exec/cwd/costs/grounding)
                     also toggled by ctrl+o or F2; open state remembered per folder
/ask <question>      side question on a cloned client (runs concurrently, not added to history)
/queue               list prompts queued during a turn; /queue clear | /queue drop <N>
/image <path…>       attach image(s) to your next message; /image clipboard; bare /image lists queued
/init                detect project conventions and create AGENTS.md if absent
/review [ref]        review current diff (or diff vs ref) for correctness, tests, security, style
/repomap             rebuild and show the repo map (lightweight file-tree outline)
/repomap --symbols   rebuild and show a symbol-level map via LSP (Go-only, requires lsp_enabled)
/help                this help
/rewind              list checkpoints (turn-level file snapshots)
/rewind <N>          rewind N checkpoints (1 = last turn; restores files, truncates history)
/quit, /exit         leave (ctrl+c in idle also quits)

sessions are saved automatically; resume with: wakil --resume  (or --resume-id <id>)
or switch sessions mid-run with /resume inside the TUI

@path                attach a file/folder for context (picker pops up after "@")
                     reads host files for context; editing them needs --sandbox direct
                     paste an image directly into the terminal to attach it
                     /image clipboard reads the system clipboard image

scroll the conversation with the mouse wheel or PgUp/PgDn
drag with the mouse to select text — it's copied to the clipboard on release
tabs: Alt+1 (main), Alt+2..9 (subtabs), Alt+]/Alt+[ (cycle tabs), Alt+w (close finished subtab)
ctrl+y copies the last assistant response; alt+t hands the mouse to the terminal's own selection (hold Shift while dragging on most terminals);
ctrl+r searches history (ctrl+g/esc aborts); ctrl+e expands collapsed reasoning; ctrl+d/ctrl+c quit from idle (double press).`
