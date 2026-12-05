package agent

// writer.go — Writer role (spec §Block 2): when roles.writer.model (or
// /model writer <model>) is set, the main model acts as orchestrator only.
// Its direct file-writing tools are removed from its tool list and replaced
// by write(spec, files, checks) and revise(notes).
//
// Each write() runs a synchronous bounded writer child in the same sandbox
// and workspace with restricted tools (read/write/edit/shell only — no
// write/revise, Mashura, subagents, memory, staging, skills, MCP, or LSP).
// Before every round (write or revise), the harness captures a pre-round
// workspace snapshot (git temp-index tree when inside a git repo, or a
// non-git file backup). On backend error, timeout, or empty result, the
// harness restores the exact pre-round snapshot using a detached background
// context so cancellation never leaves half-written files.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/proxy"
	wtools "github.com/treeol/wakil/internal/tools"
)

const (
	// writerMaxToolIter caps tool-loop iterations within one writer round
	// (write or revise) so a looping writer model cannot run forever.
	writerMaxToolIter = 40
	// writerCheckTimeout bounds each individual check command.
	writerCheckTimeout = 120 * time.Second
	// writerCheckTailBytes caps each check command's output tail returned raw
	// to main (keeps failing stack traces intact without blowing context).
	writerCheckTailBytes = 8 * 1024
	// writerRollbackTimeout bounds detached snapshot restore on failure.
	writerRollbackTimeout = 30 * time.Second
	// writerMaxDiffBytes caps the raw unified diff returned to main.
	writerMaxDiffBytes = 128 * 1024
)

// writerActiveHint is appended as a transient system message ONLY when the
// writer role is on. Unset writer → never added (golden byte-identical).
const writerActiveHint = "Writer role is active: you are the orchestrator and do not write or edit files directly. " +
	"Use write(spec, files, checks) to request file changes and revise(notes) to request follow-up fixes on the active writer run. " +
	"Do not write or overwrite workspace files via run_shell."

const writerSystemPrompt = `You are the writer role for Wakil.
Your job is to implement the requested file changes accurately in the current workspace according to the spec, listed files, and repository conventions/style guides.

Rules:
- Read the listed files first so you understand existing code and conventions.
- Make only the edits required by the spec. You may edit or create files under the workspace directory; prefer staying within the listed files, and mention clearly if you had to change any file outside them.
- You may run build/test/format commands via run_shell if helpful while implementing, though the harness will run the formal checks after you finish.
- Never escape the workspace directory. Never print or commit secrets.
- When finished, respond concisely with: what you changed, and anything you could not complete or had to adjust.`

// writerAllowedToolNames is the single authoritative allowlist enforced at
// BOTH schema construction (WriterTools) and dispatch (AllowedTools).
var writerAllowedToolNames = map[string]bool{
	"read_file":         true,
	"read_file_full":    true,
	"search_files":      true,
	"find_files":        true,
	"list_dir":          true,
	"write_file":        true,
	"write_binary_file": true,
	"edit_file":         true,
	"delete_file":       true,
	"move_file":         true,
	"run_shell":         true,
}

// mainHiddenWhenWriterOn lists the direct file-writing tools stripped from
// main's tool list and blocked at dispatch whenever the writer role is active.
var mainHiddenWhenWriterOn = map[string]bool{
	"write_file":           true,
	"write_binary_file":    true,
	"edit_file":            true,
	"delete_file":          true,
	"move_file":            true,
	"apply_skill_template": true,
}

// isWriterResultTool reports whether name is write or revise. Their returns
// carry raw unified diffs and failing check output and must never pass through
// the reader or CapToolResult condensation.
func isWriterResultTool(name string) bool {
	return name == "write" || name == "revise"
}

// writerToolDefs returns the OpenAI schemas for write and revise.
func writerToolDefs() []proxy.Tool {
	return []proxy.Tool{
		{Type: "function", Function: proxy.ToolFunction{
			Name: "write",
			Description: "Delegate file creation and edits to the writer model. " +
				"Starts a fresh writer run in the same sandbox and workspace, runs any checks, " +
				"and returns the raw unified diff, check exit codes + output tails, files changed outside the listed set, and the writer's note.",
			Parameters: wtools.SchemaObj(map[string]interface{}{
				"spec": wtools.StrProp("Detailed specification of what to produce/change and all constraints."),
				"files": map[string]interface{}{
					"type":        "array",
					"items":       map[string]interface{}{"type": "string"},
					"description": "Workspace-relative file paths the writer should read and may change or create.",
				},
				"checks": map[string]interface{}{
					"type":        "array",
					"items":       map[string]interface{}{"type": "string"},
					"description": "Optional shell commands that must pass after the writer finishes.",
				},
			}, "spec", "files"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name: "revise",
			Description: "Ask the active writer run for changes, continuing the writer's conversation context. " +
				"Subject to the configured max_rounds cap (1 write + max_rounds-1 revisions). " +
				"Returns the updated cumulative diff, check results, and writer note.",
			Parameters: wtools.SchemaObj(map[string]interface{}{
				"notes": wtools.StrProp("Specific changes, fixes, or failing check details for the writer to address."),
			}, "notes"),
		}},
	}
}

// withWriterTools swaps out main's direct file-writing tools and appends write
// and revise. Never mutates the input slice.
func withWriterTools(tools []proxy.Tool) []proxy.Tool {
	out := make([]proxy.Tool, 0, len(tools)+2)
	for _, t := range tools {
		if mainHiddenWhenWriterOn[t.Function.Name] {
			continue
		}
		out = append(out, t)
	}
	return append(out, writerToolDefs()...)
}

// writerRun holds the live multi-round state for one write() + revise() chain.
type writerRun struct {
	id          string
	child       *App
	spec        string
	listedFiles []string
	checks      []string
	round       int
	maxRounds   int
	baseSnap    *workspaceSnapshot // captured before round 1 (cumulative diff baseline)
	lastDiff    string
	lastChecks  []writerCheckResult
	lastOutside []string
	lastChanged []string
	lastNote    string
}

type writerCheckResult struct {
	Command  string
	ExitCode int
	Passed   bool
	TimedOut bool
	Tail     string
}

// workspaceSnapshot captures workspace state before a writer round so we can:
//  1. compute exact cumulative unified diffs + changed-file lists, and
//  2. roll back completely on backend error, timeout, or empty result.
type workspaceSnapshot struct {
	isGit    bool
	repoRoot string
	treeOID  string // git write-tree OID from a temp index (never touches real index/HEAD)
	// Non-git fallback: full byte map of files under workspace root (excluding .git).
	rootDir string
	files   map[string][]byte
	modes   map[string]os.FileMode
}

// writerSessionReset clears any active writer run (called on /new, /resume, /model writer off).
func (a *App) resetWriterRun() {
	a.writerMu.Lock()
	a.activeWriter = nil
	a.writerMu.Unlock()
}

// writerActive reports whether the writer role is currently enabled on this
// (non-subagent) App.
func (a *App) writerActive() bool {
	return !a.IsSubagent && a.EffectiveWriterModel() != ""
}

// handleWrite starts a fresh writer run (round 1 of max_rounds).
func (a *App) handleWrite(ctx context.Context, tc proxy.ToolCall) string {
	if a.IsSubagent {
		return "ERROR: write is not available to subagents or the writer role"
	}
	writerModel := a.EffectiveWriterModel()
	if writerModel == "" {
		return "ERROR: writer role is off — use direct edit tools or enable it with /model writer <model>"
	}
	var args struct {
		Spec   string   `json:"spec"`
		Files  []string `json:"files"`
		Checks []string `json:"checks"`
	}
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		return fmt.Sprintf("ERROR: could not parse write arguments: %v", err)
	}
	if strings.TrimSpace(args.Spec) == "" {
		return "ERROR: spec is required"
	}
	if a.Exec == nil {
		return "ERROR: no workspace executor available"
	}

	// Clean and deduplicate listed files.
	listed := normalizeRelPaths(args.Files)

	a.writerMu.Lock()
	defer a.writerMu.Unlock()

	maxRounds := a.Cfg.EffectiveWriterMaxRounds()
	timeout := a.Cfg.EffectiveWriterTimeout()

	// Capture baseline snapshot before round 1.
	baseSnap, err := captureWorkspaceSnapshot(ctx, a)
	if err != nil {
		return fmt.Sprintf("ERROR: failed to snapshot workspace before write: %v", err)
	}

	runID := "writer-" + shortRandomHex(4)
	child := a.buildWriterChild(writerModel, listed, runID)

	// Announce writer activity to TUI (uses the existing subagent tab pipeline).
	a.emitWriterStart(runID, "write: "+Truncate(strings.TrimSpace(args.Spec), 60), writerModel, child.Tools)

	prompt := buildWriterInitialPrompt(args.Spec, listed, args.Checks)
	note, roundErr := a.runWriterRound(ctx, child, prompt, timeout, runID)
	// Always fold cost from the writer child (even on failure/timeout if tokens were billed).
	writerCost := foldWriterCost(a.Costs, child.Costs)
	if child.touchedExternal.Load() {
		a.touchedExternal.Store(true)
	}

	if roundErr != nil {
		restoreErr := restoreWorkspaceSnapshotDetached(a, baseSnap)
		a.emitWriterDone(runID, writerCost, nil, roundErr.Error())
		if restoreErr != nil {
			return fmt.Sprintf("ERROR: writer failed (%v); WARNING: workspace rollback also failed (%v)", roundErr, restoreErr)
		}
		return fmt.Sprintf("ERROR: writer failed (%v); working tree restored to pre-call state", roundErr)
	}

	// Run requested checks against the updated workspace.
	checks := a.runWriterChecks(ctx, args.Checks, runID)
	diff, changed, diffErr := diffWorkspaceFromSnapshot(ctx, a, baseSnap)
	if diffErr != nil {
		diff = fmt.Sprintf("(diff unavailable: %v)", diffErr)
	}
	outside := filesOutsideListed(changed, listed)

	// Record counters.
	a.stateMu.Lock()
	a.writerCalls++
	a.stateMu.Unlock()

	run := &writerRun{
		id:          runID,
		child:       child,
		spec:        args.Spec,
		listedFiles: listed,
		checks:      append([]string(nil), args.Checks...),
		round:       1,
		maxRounds:   maxRounds,
		baseSnap:    baseSnap,
		lastDiff:    diff,
		lastChecks:  checks,
		lastOutside: outside,
		lastChanged: changed,
		lastNote:    note,
	}
	a.activeWriter = run

	a.emitWriterActivitySummary(runID, changed, checks)
	a.emitWriterDone(runID, writerCost, changed, "")

	return formatWriterReturn(run, false)
}

// handleRevise sends revision notes to the active writer run, continuing its
// conversation context, up to max_rounds total rounds.
func (a *App) handleRevise(ctx context.Context, tc proxy.ToolCall) string {
	if a.IsSubagent {
		return "ERROR: revise is not available to subagents or the writer role"
	}
	writerModel := a.EffectiveWriterModel()
	if writerModel == "" {
		return "ERROR: writer role is off — use direct edit tools or enable it with /model writer <model>"
	}
	var args struct {
		Notes string `json:"notes"`
	}
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		return fmt.Sprintf("ERROR: could not parse revise arguments: %v", err)
	}
	if strings.TrimSpace(args.Notes) == "" {
		return "ERROR: notes is required"
	}

	a.writerMu.Lock()
	defer a.writerMu.Unlock()

	run := a.activeWriter
	if run == nil || run.child == nil {
		return "ERROR: no active write run to revise — call write(spec, files, checks) first"
	}

	// Round cap check: 1 write + max_rounds-1 revisions.
	if run.round >= run.maxRounds {
		return formatWriterReturn(run, true)
	}

	// Pre-round snapshot so a failed/timed-out revise restores the state from
	// before this revise call (preserving earlier completed rounds).
	preRoundSnap, err := captureWorkspaceSnapshot(ctx, a)
	if err != nil {
		return fmt.Sprintf("ERROR: failed to snapshot workspace before revise: %v", err)
	}

	// Snapshot child conversation length so a failed revise also rewinds child context.
	run.child.convMu.RLock()
	prevConvLen := len(run.child.Conv)
	run.child.convMu.RUnlock()

	// Fresh cost tracker on child for this round so we fold only the delta (no double counting).
	run.child.Costs = proxy.NewCostTracker()
	// Update model if /model writer changed between rounds.
	run.child.Client.Model = writerModel
	if run.child.Client.Kind == config.EndpointKindOpenAI {
		run.child.Client.ConfiguredModel = writerModel
	}

	revTabID := fmt.Sprintf("%s-r%d", run.id, run.round+1)
	a.emitWriterStart(revTabID, fmt.Sprintf("revise (%d/%d): %s", run.round+1, run.maxRounds, Truncate(strings.TrimSpace(args.Notes), 50)), writerModel, run.child.Tools)

	timeout := a.Cfg.EffectiveWriterTimeout()
	prompt := fmt.Sprintf("Revision requested (round %d/%d):\n%s\n\nApply the requested fixes in the workspace, then summarize what you changed.", run.round+1, run.maxRounds, args.Notes)
	note, roundErr := a.runWriterRound(ctx, run.child, prompt, timeout, revTabID)
	writerCost := foldWriterCost(a.Costs, run.child.Costs)
	if run.child.touchedExternal.Load() {
		a.touchedExternal.Store(true)
	}

	if roundErr != nil {
		// Rewind child conversation to pre-round length.
		run.child.convMu.Lock()
		if len(run.child.Conv) > prevConvLen {
			run.child.Conv = run.child.Conv[:prevConvLen]
		}
		run.child.convMu.Unlock()
		restoreErr := restoreWorkspaceSnapshotDetached(a, preRoundSnap)
		a.emitWriterDone(revTabID, writerCost, nil, roundErr.Error())
		if restoreErr != nil {
			return fmt.Sprintf("ERROR: writer revise failed (%v); WARNING: workspace rollback also failed (%v)", roundErr, restoreErr)
		}
		return fmt.Sprintf("ERROR: writer revise failed (%v); working tree restored to pre-call state", roundErr)
	}

	checks := a.runWriterChecks(ctx, run.checks, revTabID)
	diff, changed, diffErr := diffWorkspaceFromSnapshot(ctx, a, run.baseSnap)
	if diffErr != nil {
		diff = fmt.Sprintf("(diff unavailable: %v)", diffErr)
	}
	outside := filesOutsideListed(changed, run.listedFiles)

	run.round++
	run.lastDiff = diff
	run.lastChecks = checks
	run.lastOutside = outside
	run.lastChanged = changed
	run.lastNote = note

	a.stateMu.Lock()
	a.writerRevisions++
	a.stateMu.Unlock()

	a.emitWriterActivitySummary(revTabID, changed, checks)
	a.emitWriterDone(revTabID, writerCost, changed, "")

	return formatWriterReturn(run, false)
}

// buildWriterChild constructs a fresh bounded App for a writer run sharing the
// parent's sandbox/executor and active endpoint, with the writer model, writer
// cost category, strict AllowedTools, and repo AGENTS.md + style guides.
func (a *App) buildWriterChild(writerModel string, listedFiles []string, runID string) *App {
	cfg := config.DefaultConfig()
	cfg.Costs = a.Cfg.Costs
	cfg.ExternalBackends = a.Cfg.ExternalBackends
	cfg.MaxToolIterations = writerMaxToolIter
	cfg.ToolResultCap = a.Cfg.ToolResultCap
	cfg.ExecMode = a.Cfg.ExecMode
	cfg.WorkDir = a.Cfg.WorkDir
	cfg.HostWorkDir = a.Cfg.HostWorkDir
	cfg.Endpoint = a.Cfg.Endpoint
	cfg.EndpointName = a.Cfg.EndpointName
	cfg.Endpoints = a.Cfg.Endpoints
	cfg.TrustedLocalHosts = a.Cfg.TrustedLocalHosts
	// Writer never inherits reader or writer roles.
	cfg.Roles = config.RolesConfig{}

	client := a.writerBuildClient(writerModel, runID)
	cwd := a.Exec.Cwd()
	childTools := wtools.WriterTools(cwd)

	// Build writer prompt: writer instructions + repo AGENTS.md (if any).
	sysPrompt := writerSystemPrompt
	if agentsMD := loadAgentsMD(a.Exec.WorkspaceRoot(), a.Exec.WorkspaceRoot()); agentsMD != "" {
		sysPrompt += "\n\n" + agentsMD
	}

	// Confirmer: inherit parent's confirmation semantics for file writes and
	// shell commands. When AutoApprove is on (--auto or /auto), edits and
	// non-destructive shell auto-approve via parent confirmer; destructive
	// shell still passes through a.Confirm (never loosening any gate).
	writerConfirmer := a.writerConfirmer()

	a.stateMu.RLock()
	parentReasoningEffort := a.ReasoningEffort
	parentReasoningMaxTokens := a.ReasoningMaxTokens
	a.stateMu.RUnlock()

	child := &App{
		Cfg:                cfg,
		Client:             client,
		Exec:               a.Exec,
		Tools:              childTools,
		AllowedTools:       writerAllowedToolNames,
		Confirm:            writerConfirmer,
		Out:                subagentProgressOut(a, runID),
		Session:            nil,
		ToolCache:          map[string]*toolDedupEntry{},
		IsSubagent:         true,
		CostCategory:       proxy.CostCatWriter,
		AgentPrefix:        runID,
		AgentPrompt:        sysPrompt,
		RetryDelay:         a.RetryDelay,
		BackendList:        a.BackendList,
		consentedBackends:  a.snapshotBackendConsent(),
		CtxLimit:           a.ContextLimit(),
		ReasoningEffort:    parentReasoningEffort,
		ReasoningMaxTokens: parentReasoningMaxTokens,
		costState: costState{
			Costs: proxy.NewCostTracker(),
		},
	}
	// Copy parent's consent state so AutoApprove / AllowDestructive / Grants apply identically.
	child.SetConsent(a.Consent())

	// Copy parent's style guide catalog + activate languages for listed files so
	// the writer receives the repo's language style guides even without seeing
	// the main conversation.
	snap := a.styleSnapshot()
	child.styleState.catalog = snap.catalog
	child.styleState.explicit = append([]string(nil), snap.explicit...)
	child.styleState.disabled = make(map[string]bool, len(snap.disabled))
	for k, v := range snap.disabled {
		child.styleState.disabled[k] = v
	}
	if child.styleState.catalog != nil && !child.styleState.disabled["*"] {
		for _, f := range listedFiles {
			if id := child.styleState.catalog.LanguageForPath(filepath.Base(f)); id != "" &&
				!child.styleState.disabled[id] &&
				!containsString(child.styleState.explicit, id) &&
				!containsString(child.styleState.path, id) {
				child.styleState.path = append(child.styleState.path, id)
			}
		}
	}
	child.publishStyleSelection()

	// Forward live tool activity from the writer child to the TUI tab.
	// Note: child.eventChatID is updated before each round so revise rounds
	// stream to their own tab ID.
	var activeTabMu sync.Mutex
	activeTabID := runID
	child.EventSink = func(msg any) {
		activeTabMu.Lock()
		tabID := activeTabID
		activeTabMu.Unlock()
		switch m := msg.(type) {
		case ToolStartMsg:
			line := fmt.Sprintf("· %s %s\n", m.Name, m.Command)
			a.SendEvent(SubagentChunkMsg{ChatID: tabID, Text: line})
		case ToolResultMsg:
			if m.ToolLine != "" {
				a.SendEvent(SubagentChunkMsg{ChatID: tabID, Text: m.ToolLine + "\n"})
			}
		}
	}
	child.writerTabSetter = func(id string) {
		activeTabMu.Lock()
		activeTabID = id
		activeTabMu.Unlock()
	}

	return child
}

// writerBuildClient builds a fresh proxy.Client targeting the parent's active
// endpoint using writerModel (independent of /submodel and /subagent).
func (a *App) writerBuildClient(writerModel, runID string) *proxy.Client {
	a.stateMu.RLock()
	baseURL := a.Client.BaseURL
	kind := a.Client.Kind
	temp := a.Client.Temperature
	topP := a.Client.TopP
	maxTok := a.Client.MaxTokens
	cachePrompt := a.Client.CachePrompt
	toolChoice := a.Client.ToolChoice
	cacheControl := a.Client.CacheControl
	appTitle := a.Client.AppTitle
	authHeader := a.Client.AuthHeader
	httpClient := a.Client.HTTP
	maxReqBytes := a.Client.MaxRequestBytes
	idleTimeout := a.Client.StreamIdleTimeout
	selectedBackend := a.SelectedBackend
	a.stateMu.RUnlock()

	configuredModel := ""
	backend := ""
	if kind == config.EndpointKindOpenAI {
		configuredModel = writerModel
	} else {
		backend = selectedBackend
	}
	return &proxy.Client{
		BaseURL:           baseURL,
		Model:             writerModel,
		Kind:              kind,
		ConfiguredModel:   configuredModel,
		Temperature:       temp,
		TopP:              topP,
		MaxTokens:         maxTok,
		CachePrompt:       cachePrompt,
		ToolChoice:        toolChoice,
		CacheControl:      cacheControl,
		AppTitle:          appTitle,
		ChatID:            a.chatID() + "-" + runID,
		AuthHeader:        authHeader,
		NoMemoryWrite:     true,
		HTTP:              httpClient,
		Backend:           backend,
		MaxRequestBytes:   maxReqBytes,
		StreamIdleTimeout: idleTimeout,
		ZDR:               a.EffectiveZDR(),
		Region:            a.EffectiveRegion(),
		TrustedLocalHosts: a.Cfg.TrustedLocalHosts,
	}
}

// writerConfirmer delegates confirmation to the parent's confirmer so session
// approval rules (/auto, --auto, destructive shell prompts) are never loosened.
func (a *App) writerConfirmer() Confirmer {
	return func(toolName, summary, reason string, readAction bool) bool {
		if readAction {
			return true
		}
		if a.Confirm != nil {
			return a.Confirm(toolName, summary, reason, readAction)
		}
		return false
	}
}

// runWriterRound drives one writer turn under timeout and validates that the
// writer produced a non-empty response or observable file edits without error.
func (a *App) runWriterRound(ctx context.Context, child *App, prompt string, timeout time.Duration, runID string) (string, error) {
	roundCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Also point child.Out and child's EventSink tab ID at the current round's tab.
	child.Out = subagentProgressOut(a, runID)
	if child.writerTabSetter != nil {
		child.writerTabSetter(runID)
	}

	out, err := child.SendOutcome(roundCtx, prompt)
	if err != nil {
		if errors.Is(roundCtx.Err(), context.DeadlineExceeded) {
			return "", fmt.Errorf("writer timed out after %s", timeout)
		}
		return "", err
	}
	note := strings.TrimSpace(out.Text)
	if note == "" {
		return "", errors.New("writer returned an empty result")
	}
	return note, nil
}

// foldWriterCost merges the child's CostTracker rows into the parent tracker
// under CostCatWriter so all writer tokens/costs appear under role "writer".
func foldWriterCost(parent, child *proxy.CostTracker) float64 {
	if parent == nil || child == nil {
		return 0
	}
	rows := child.ExportRows()
	var total float64
	for _, r := range rows {
		parent.RecordRow(r, proxy.CostCatWriter)
		if r.Priced {
			total += r.CostUSD
		}
	}
	return total
}

func (a *App) emitWriterStart(chatID, task, model string, tools []proxy.Tool) {
	names := make([]string, 0, len(tools))
	for _, t := range tools {
		names = append(names, t.Function.Name)
	}
	a.sendEvent(SubagentStartMsg{
		Task:       task,
		ChatID:     chatID,
		Capability: "writer",
		Model:      model,
		ToolNames:  names,
	})
	a.sendEvent(SubagentActiveMsg{ChatID: chatID})
}

func (a *App) emitWriterActivitySummary(chatID string, changed []string, checks []writerCheckResult) {
	var b strings.Builder
	if len(changed) > 0 {
		fmt.Fprintf(&b, "· files touched (%d): %s\n", len(changed), strings.Join(changed, ", "))
	} else {
		b.WriteString("· files touched: none\n")
	}
	for _, c := range checks {
		status := "PASS"
		if !c.Passed {
			status = fmt.Sprintf("FAIL (exit %d)", c.ExitCode)
			if c.TimedOut {
				status = "TIMEOUT"
			}
		}
		fmt.Fprintf(&b, "· check [%s]: %s\n", status, c.Command)
	}
	a.SendEvent(SubagentChunkMsg{ChatID: chatID, Text: b.String()})
}

func (a *App) emitWriterDone(chatID string, costUSD float64, filesChanged []string, errText string) {
	a.sendEvent(SubagentDoneMsg{
		ChatID:       chatID,
		CostUSD:      costUSD,
		FilesChanged: filesChanged,
		Err:          errText,
	})
}

func buildWriterInitialPrompt(spec string, files, checks []string) string {
	var b strings.Builder
	b.WriteString("Specification:\n")
	b.WriteString(strings.TrimSpace(spec))
	b.WriteString("\n\nListed files (read and update/create as needed):\n")
	if len(files) == 0 {
		b.WriteString("- (none specified)\n")
	} else {
		for _, f := range files {
			fmt.Fprintf(&b, "- %s\n", f)
		}
	}
	if len(checks) > 0 {
		b.WriteString("\nChecks that will be verified after your edit:\n")
		for _, c := range checks {
			fmt.Fprintf(&b, "- %s\n", c)
		}
	}
	return b.String()
}

// runWriterChecks runs each requested check command in the workspace via the
// parent's executor (so sandbox confinement and environment match) and returns
// exact exit codes + raw output tails.
func (a *App) runWriterChecks(ctx context.Context, checks []string, runID string) []writerCheckResult {
	if len(checks) == 0 {
		return nil
	}
	results := make([]writerCheckResult, 0, len(checks))
	for _, cmd := range checks {
		cmd = strings.TrimSpace(cmd)
		if cmd == "" {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, writerCheckTimeout)
		// Wrap the command so we always recover the real exit code cleanly
		// across direct, docker, and hisn executors.
		sentinel := "__WAKIL_WRITER_EXIT_" + shortRandomHex(4) + "__"
		wrapped := fmt.Sprintf("(%s) 2>&1; printf '\\n%s%%d\\n' $?", cmd, sentinel)
		out, err := a.Exec.RunShell(cctx, wrapped)
		timedOut := errors.Is(cctx.Err(), context.DeadlineExceeded)
		cancel()

		exitCode, cleanOut := parseCheckExitCode(out, sentinel, err)
		if timedOut {
			exitCode = 124
		}
		tail := writerTailBytes(cleanOut, writerCheckTailBytes)
		res := writerCheckResult{
			Command:  cmd,
			ExitCode: exitCode,
			Passed:   !timedOut && exitCode == 0,
			TimedOut: timedOut,
			Tail:     tail,
		}
		results = append(results, res)

		status := "PASS"
		if !res.Passed {
			status = fmt.Sprintf("FAIL exit=%d", res.ExitCode)
		}
		a.SendEvent(SubagentChunkMsg{
			ChatID: runID,
			Text:   fmt.Sprintf("· check %s: %s\n", status, cmd),
		})
	}
	return results
}

func parseCheckExitCode(out, sentinel string, runErr error) (int, string) {
	idx := strings.LastIndex(out, sentinel)
	if idx < 0 {
		if runErr != nil {
			if out == "" {
				return 1, runErr.Error()
			}
			return 1, out
		}
		return 0, out
	}
	body := strings.TrimRight(out[:idx], "\r\n")
	codeStr := strings.TrimSpace(out[idx+len(sentinel):])
	code := 0
	if _, err := fmt.Sscanf(codeStr, "%d", &code); err != nil {
		if runErr != nil {
			code = 1
		}
	}
	return code, body
}

func writerTailBytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := len(s) - maxBytes
	// Align to a newline boundary if one is near the start of the tail.
	if nl := strings.IndexByte(s[cut:], '\n'); nl >= 0 && nl < 256 {
		cut += nl + 1
	}
	return "[...truncated head...]\n" + s[cut:]
}

func formatWriterReturn(run *writerRun, capReached bool) string {
	var b strings.Builder
	if capReached {
		fmt.Fprintf(&b, "round cap reached (%d/%d rounds used). Report the current state to the user or start a new write() with a better spec.\n\n", run.round, run.maxRounds)
	} else {
		fmt.Fprintf(&b, "writer round %d/%d complete\n\n", run.round, run.maxRounds)
	}

	b.WriteString("## Writer note\n")
	if strings.TrimSpace(run.lastNote) != "" {
		b.WriteString(strings.TrimSpace(run.lastNote))
		b.WriteString("\n\n")
	} else {
		b.WriteString("(none)\n\n")
	}

	if len(run.lastOutside) > 0 {
		b.WriteString("## Files changed outside listed files\n")
		for _, f := range run.lastOutside {
			fmt.Fprintf(&b, "- %s\n", f)
		}
		b.WriteString("\n")
	}

	b.WriteString("## Checks\n")
	if len(run.lastChecks) == 0 {
		b.WriteString("(none)\n\n")
	} else {
		for _, c := range run.lastChecks {
			status := "PASS"
			if c.TimedOut {
				status = "FAIL (timed out)"
			} else if !c.Passed {
				status = "FAIL"
			}
			fmt.Fprintf(&b, "### %s (exit %d — %s)\n", c.Command, c.ExitCode, status)
			if strings.TrimSpace(c.Tail) != "" {
				b.WriteString("```\n")
				b.WriteString(c.Tail)
				if !strings.HasSuffix(c.Tail, "\n") {
					b.WriteString("\n")
				}
				b.WriteString("```\n")
			}
		}
		b.WriteString("\n")
	}

	b.WriteString("## Unified diff\n")
	if strings.TrimSpace(run.lastDiff) == "" {
		b.WriteString("(no changes)\n")
	} else {
		diff := run.lastDiff
		if len(diff) > writerMaxDiffBytes {
			diff = diff[:writerMaxDiffBytes] + "\n... (diff truncated at 128 KiB)\n"
		}
		b.WriteString("```diff\n")
		b.WriteString(diff)
		if !strings.HasSuffix(diff, "\n") {
			b.WriteString("\n")
		}
		b.WriteString("```\n")
	}
	return b.String()
}

// --- Workspace snapshot, diff, and rollback (git + non-git) ---

func isWorkspaceGitRepo(ctx context.Context, a *App) bool {
	if a.Exec == nil {
		return false
	}
	out, err := a.Exec.RunShell(ctx, gitBaseEnv()+"git "+gitBaseArgs()+" rev-parse --is-inside-work-tree 2>/dev/null")
	return err == nil && strings.TrimSpace(out) == "true"
}

func captureWorkspaceSnapshot(ctx context.Context, a *App) (*workspaceSnapshot, error) {
	if isWorkspaceGitRepo(ctx, a) {
		return captureGitTreeSnapshot(ctx, a)
	}
	return captureFSWorkspaceSnapshot(a.Exec.WorkspaceRoot())
}

// captureGitTreeSnapshot stages the current working tree (tracked + untracked
// non-ignored files) into a temporary git index file and writes a tree OID.
// Never mutates the repo's real index, working tree, or HEAD.
func captureGitTreeSnapshot(ctx context.Context, a *App) (*workspaceSnapshot, error) {
	repoRoot := a.Exec.WorkspaceRoot()
	tmpIdx, cleanup, err := makeTempIndexPath(ctx, a)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	// Seed temp index empty (remove so git creates fresh) then stage all files.
	cmd := fmt.Sprintf("rm -f %s && %sGIT_INDEX_FILE=%s git -C %s %s add -A && %sGIT_INDEX_FILE=%s git -C %s %s write-tree",
		shellQuote(tmpIdx),
		gitBaseEnv(), shellQuote(tmpIdx), shellQuote(repoRoot), gitBaseArgs(),
		gitBaseEnv(), shellQuote(tmpIdx), shellQuote(repoRoot), gitBaseArgs(),
	)
	out, err := a.Exec.RunShell(ctx, cmd)
	if err != nil {
		return nil, fmt.Errorf("git snapshot failed: %v (%s)", err, strings.TrimSpace(out))
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	treeOID := strings.TrimSpace(lines[len(lines)-1])
	if len(treeOID) < 7 {
		return nil, fmt.Errorf("git write-tree returned invalid OID %q", out)
	}
	return &workspaceSnapshot{
		isGit:    true,
		repoRoot: repoRoot,
		treeOID:  treeOID,
	}, nil
}

// diffWorkspaceFromSnapshot returns (unifiedDiff, changedRelPaths, err) between
// snap and the current working tree.
func diffWorkspaceFromSnapshot(ctx context.Context, a *App, snap *workspaceSnapshot) (string, []string, error) {
	if snap == nil {
		return "", nil, errors.New("nil snapshot")
	}
	if snap.isGit {
		return diffGitFromTree(ctx, a, snap)
	}
	return diffFSFromSnapshot(snap)
}

func diffGitFromTree(ctx context.Context, a *App, snap *workspaceSnapshot) (string, []string, error) {
	tmpIdx, cleanup, err := makeTempIndexPath(ctx, a)
	if err != nil {
		return "", nil, err
	}
	defer cleanup()

	// Stage current working tree into temp index, then compare against snap.treeOID.
	stageCmd := fmt.Sprintf("rm -f %s && %sGIT_INDEX_FILE=%s git -C %s %s add -A",
		shellQuote(tmpIdx),
		gitBaseEnv(), shellQuote(tmpIdx), shellQuote(snap.repoRoot), gitBaseArgs(),
	)
	if out, err := a.Exec.RunShell(ctx, stageCmd); err != nil {
		return "", nil, fmt.Errorf("git add -A (diff): %v (%s)", err, strings.TrimSpace(out))
	}

	// Changed file names.
	namesCmd := fmt.Sprintf("%sGIT_INDEX_FILE=%s git -C %s %s diff --cached --name-only %s",
		gitBaseEnv(), shellQuote(tmpIdx), shellQuote(snap.repoRoot), gitBaseArgs(), shellQuote(snap.treeOID),
	)
	namesOut, err := a.Exec.RunShell(ctx, namesCmd)
	if err != nil {
		return "", nil, fmt.Errorf("git diff --name-only: %v (%s)", err, strings.TrimSpace(namesOut))
	}
	var changed []string
	for _, line := range strings.Split(strings.TrimSpace(namesOut), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			changed = append(changed, filepath.ToSlash(filepath.Clean(line)))
		}
	}
	sort.Strings(changed)

	// Unified diff.
	diffCmd := fmt.Sprintf("%sGIT_INDEX_FILE=%s git -C %s %s diff --cached %s",
		gitBaseEnv(), shellQuote(tmpIdx), shellQuote(snap.repoRoot), gitBaseArgs(), shellQuote(snap.treeOID),
	)
	diffOut, err := a.Exec.RunShell(ctx, diffCmd)
	if err != nil {
		return "", changed, fmt.Errorf("git diff: %v (%s)", err, strings.TrimSpace(diffOut))
	}
	return diffOut, changed, nil
}

// restoreWorkspaceSnapshotDetached restores the working tree to snap using a
// detached background context so a timed-out or cancelled writer context cannot
// abort the rollback.
func restoreWorkspaceSnapshotDetached(a *App, snap *workspaceSnapshot) error {
	if snap == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), writerRollbackTimeout)
	defer cancel()
	if snap.isGit {
		return restoreGitTreeSnapshot(ctx, a, snap)
	}
	return restoreFSWorkspaceSnapshot(snap)
}

// restoreGitTreeSnapshot restores ONLY files that differ between snap.treeOID
// and the current working tree, without disturbing the user's real git index,
// HEAD, or .gitignore'd files.
func restoreGitTreeSnapshot(ctx context.Context, a *App, snap *workspaceSnapshot) error {
	tmpIdx, cleanup, err := makeTempIndexPath(ctx, a)
	if err != nil {
		return err
	}
	defer cleanup()

	// 1. Stage current working tree into temp index to find added/modified/deleted files vs snap.
	stageCmd := fmt.Sprintf("rm -f %s && %sGIT_INDEX_FILE=%s git -C %s %s add -A",
		shellQuote(tmpIdx),
		gitBaseEnv(), shellQuote(tmpIdx), shellQuote(snap.repoRoot), gitBaseArgs(),
	)
	if out, err := a.Exec.RunShell(ctx, stageCmd); err != nil {
		return fmt.Errorf("rollback stage: %v (%s)", err, strings.TrimSpace(out))
	}

	// 2. Find newly added files (status A: present now, absent in snap.treeOID) and remove them.
	addedCmd := fmt.Sprintf("%sGIT_INDEX_FILE=%s git -C %s %s diff --cached --diff-filter=A --name-only %s",
		gitBaseEnv(), shellQuote(tmpIdx), shellQuote(snap.repoRoot), gitBaseArgs(), shellQuote(snap.treeOID),
	)
	addedOut, err := a.Exec.RunShell(ctx, addedCmd)
	if err != nil {
		return fmt.Errorf("rollback list added: %v (%s)", err, strings.TrimSpace(addedOut))
	}
	for _, rel := range strings.Split(strings.TrimSpace(addedOut), "\n") {
		rel = strings.TrimSpace(rel)
		if rel == "" {
			continue
		}
		rmCmd := fmt.Sprintf("rm -rf %s", shellQuote(filepath.Join(snap.repoRoot, rel)))
		if out, err := a.Exec.RunShell(ctx, rmCmd); err != nil {
			return fmt.Errorf("rollback remove %s: %v (%s)", rel, err, strings.TrimSpace(out))
		}
	}

	// 3. Read snap.treeOID into the temp index and checkout all files from it
	// into the working tree (leaves the real .git/index untouched!).
	restoreCmd := fmt.Sprintf("%sGIT_INDEX_FILE=%s git -C %s %s read-tree %s && %sGIT_INDEX_FILE=%s git -C %s %s checkout-index -a -f",
		gitBaseEnv(), shellQuote(tmpIdx), shellQuote(snap.repoRoot), gitBaseArgs(), shellQuote(snap.treeOID),
		gitBaseEnv(), shellQuote(tmpIdx), shellQuote(snap.repoRoot), gitBaseArgs(),
	)
	if out, err := a.Exec.RunShell(ctx, restoreCmd); err != nil {
		return fmt.Errorf("rollback checkout-index: %v (%s)", err, strings.TrimSpace(out))
	}
	return nil
}

func makeTempIndexPath(ctx context.Context, a *App) (string, func(), error) {
	name := "wakil-writer-idx-" + shortRandomHex(6)
	if isDockerExecutor(a.Exec) {
		p := filepath.Join(sandboxTmp(a.Exec), name)
		return p, func() {
			cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, _ = a.Exec.RunShell(cctx, "rm -f "+shellQuote(p))
		}, nil
	}
	p := filepath.Join(os.TempDir(), name)
	return p, func() { _ = os.Remove(p) }, nil
}

// --- Non-git filesystem snapshot fallback ---

func captureFSWorkspaceSnapshot(root string) (*workspaceSnapshot, error) {
	files := map[string][]byte{}
	modes := map[string]os.FileMode{}
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		files[rel] = data
		modes[rel] = info.Mode().Perm()
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &workspaceSnapshot{isGit: false, rootDir: root, files: files, modes: modes}, nil
}

func restoreFSWorkspaceSnapshot(snap *workspaceSnapshot) error {
	// Remove files created since snapshot.
	cur, err := captureFSWorkspaceSnapshot(snap.rootDir)
	if err != nil {
		return err
	}
	for rel := range cur.files {
		if _, existed := snap.files[rel]; !existed {
			_ = os.Remove(filepath.Join(snap.rootDir, filepath.FromSlash(rel)))
		}
	}
	// Restore modified or deleted files.
	for rel, orig := range snap.files {
		full := filepath.Join(snap.rootDir, filepath.FromSlash(rel))
		if bytes.Equal(cur.files[rel], orig) {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return err
		}
		mode := snap.modes[rel]
		if mode == 0 {
			mode = 0o644
		}
		if err := os.WriteFile(full, orig, mode); err != nil {
			return err
		}
	}
	return nil
}

func diffFSFromSnapshot(snap *workspaceSnapshot) (string, []string, error) {
	cur, err := captureFSWorkspaceSnapshot(snap.rootDir)
	if err != nil {
		return "", nil, err
	}
	all := map[string]bool{}
	for k := range snap.files {
		all[k] = true
	}
	for k := range cur.files {
		all[k] = true
	}
	keys := make([]string, 0, len(all))
	for k := range all {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var changed []string
	var diffBuf strings.Builder
	for _, rel := range keys {
		oldB, hadOld := snap.files[rel]
		newB, hadNew := cur.files[rel]
		if hadOld && hadNew && bytes.Equal(oldB, newB) {
			continue
		}
		changed = append(changed, rel)
		fmt.Fprintf(&diffBuf, "--- a/%s\n+++ b/%s\n", rel, rel)
		if hadOld {
			for _, line := range strings.Split(strings.TrimSuffix(string(oldB), "\n"), "\n") {
				if len(oldB) > 0 {
					fmt.Fprintf(&diffBuf, "-%s\n", line)
				}
			}
		}
		if hadNew {
			for _, line := range strings.Split(strings.TrimSuffix(string(newB), "\n"), "\n") {
				if len(newB) > 0 {
					fmt.Fprintf(&diffBuf, "+%s\n", line)
				}
			}
		}
	}
	return diffBuf.String(), changed, nil
}

// --- Path helpers ---

func normalizeRelPaths(paths []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		p = strings.TrimPrefix(filepath.ToSlash(filepath.Clean(p)), "./")
		if p == "." || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

func filesOutsideListed(changed, listed []string) []string {
	set := make(map[string]bool, len(listed))
	for _, f := range listed {
		set[f] = true
	}
	var out []string
	for _, c := range changed {
		norm := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(c)), "./")
		if !set[norm] {
			out = append(out, norm)
		}
	}
	sort.Strings(out)
	return out
}

func shortRandomHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}
