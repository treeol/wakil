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
// workspace snapshot (git temp-index tree + real .git/index + HEAD backup when
// inside a git repo, or a bounded executor-backed file snapshot in non-git
// workspaces). On backend error, timeout, exhaustion, or empty result, the
// harness restores the exact pre-round snapshot using a detached background
// context so cancellation never leaves half-written files.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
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
	"github.com/treeol/wakil/internal/exec"
	"github.com/treeol/wakil/internal/proxy"
	wtools "github.com/treeol/wakil/internal/tools"
)

const (
	// writerCheckTimeout bounds each individual check command.
	writerCheckTimeout = 120 * time.Second
	// writerCheckTailBytes caps each check command's output tail returned raw
	// to main (keeps failing stack traces intact without blowing context).
	writerCheckTailBytes = 8 * 1024
	// writerRollbackTimeout bounds detached snapshot restore on failure.
	writerRollbackTimeout = 30 * time.Second
	// writerMaxDiffBytes caps the inline raw unified diff returned to main;
	// diffs exceeding this are spilled to the toolcache with a full-content
	// pointer so main never loses diff bytes silently.
	writerMaxDiffBytes = 256 * 1024
	// Non-git snapshot bounds (executor-backed): prevent OOM or walking huge
	// trees when no git repo exists.
	writerFSMaxFiles = 2000
	writerFSMaxBytes = 32 * 1024 * 1024
)

// writerBackgroundHintSuffix is the common suffix for writer role guidance
// describing revision and background jobs.
const writerBackgroundHintSuffix = "Use revise(notes) to request follow-up fixes on the active writer run. " +
	"Use background:true only on an independent sandbox that supports the current workspace's masks; list disjoint, unmasked paths, collect via wait_for_completion/check_pending, and revise a completed job by job_id. If admission refuses, use the foreground explicitly. " +
	"Do not write or overwrite workspace files via run_shell."

// writerActiveHint is appended as a transient system message ONLY when the
// writer role is on and direct edits are disabled. Unset writer → never added.
const writerActiveHint = "Writer role is active: you are the orchestrator and do not write or edit files directly (roles.writer.direct_edit_max_lines=0). " +
	"Use write(spec, files, checks) to request file changes. " +
	writerBackgroundHintSuffix

const writerSystemPrompt = `You are the writer role for Wakil.
Your job is to implement the requested file changes accurately in the current workspace according to the spec, listed files, and repository conventions/style guides.

Rules:
- Read the listed files first so you understand existing code and conventions.
- Make only the edits required by the spec. You may edit or create files under the workspace directory; prefer staying within the listed files, and mention clearly if you had to change any file outside them.
- The harness runs the listed checks after you finish — do not re-run them yourself; run a quick local command only when it helps you implement.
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
				"and returns the raw unified diff, check results, and writer note. With background:true, returns a job ID only if the executor supports independent sandboxes and can safely exclude the current workspace's masks. Unsupported jobs are refused, not run in the foreground automatically.",
			Parameters: wtools.SchemaObj(map[string]interface{}{
				"spec":       wtools.StrProp("Detailed specification of what to produce/change and all constraints."),
				"background": map[string]interface{}{"type": "boolean", "description": "Queue an isolated job and reserve the listed files until it completes."},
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
			}, "spec"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name: "revise",
			Description: "Ask the active writer run for changes, continuing the writer's conversation context. " +
				"Subject to the configured max_rounds cap (1 write + max_rounds-1 revisions). " +
				"Returns the updated cumulative diff, check results, and writer note.",
			Parameters: wtools.SchemaObj(map[string]interface{}{
				"notes":  wtools.StrProp("Specific changes, fixes, or failing check details for the writer to address."),
				"job_id": wtools.StrProp("Optional ID of one successful background writer job to revise."),
			}, "notes"),
		}},
	}
}

// withWriterTools swaps out main's direct file-writing tools and appends write
// and revise. Never mutates the input slice. edit_file stays available
// when direct_edit_max_lines > 0 (small direct edits, gated in
// handleEditFile).
func (a *App) withWriterTools(tools []proxy.Tool) []proxy.Tool {
	keepEdit := a.Cfg.EffectiveWriterDirectEditMaxLines() > 0
	out := make([]proxy.Tool, 0, len(tools)+2)
	for _, t := range tools {
		if mainHiddenWhenWriterOn[t.Function.Name] {
			if keepEdit && t.Function.Name == "edit_file" {
				out = append(out, t)
			}
			continue
		}
		out = append(out, t)
	}
	return append(out, writerToolDefs()...)
}

// writerRun holds the live multi-round state for one write() + revise() chain.
type writerRun struct {
	id          string
	model       string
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
	lastIgnored []string
	lastNote    string
	// lastFileHashes records sha256 of each changed file as of the
	// completed round (after checks), for diff-serve staleness checks.
	lastFileHashes map[string]string
	// diffServed marks files already answered from the diff once.
	diffServed map[string]bool
}

type writerCheckResult struct {
	Command  string
	ExitCode int
	Passed   bool
	TimedOut bool
	Declined bool
	Tail     string
}

// workspaceSnapshot captures workspace state before a writer round so we can:
//  1. compute exact cumulative unified diffs + changed-file lists, and
//  2. roll back completely on backend error, timeout, exhaustion, or empty result.
type workspaceSnapshot struct {
	isGit    bool
	repoRoot string // git toplevel (equals workRoot when git path is used)
	gitDir   string
	treeOID  string // git write-tree OID from a temp index (never touches real index/HEAD)
	// Exact backup of .git/index, HEAD, symbolic branch ref, and packed-refs as
	// sandbox-local temp files (copied via `cp -p` so arbitrarily large indexes
	// never traverse RunShell stdout or argv).
	hadIndex        bool
	indexBackupPath string
	headBackupPath  string
	headSymRef      string // e.g. "refs/heads/main" if HEAD is symbolic
	headRefHad      bool
	headRefBackup   string
	packedHad       bool
	packedBackup    string
	// Non-git fallback: bounded executor-backed file and directory maps.
	rootDir string
	files   map[string][]byte
	modes   map[string]os.FileMode
	dirs    map[string]bool
}

// cleanupSnapshot removes any sandbox temp backup files attached to snap.
func cleanupSnapshot(a *App, snap *workspaceSnapshot) {
	if snap == nil || a == nil || a.Exec == nil {
		return
	}
	var toRemove []string
	for _, p := range []string{snap.indexBackupPath, snap.headBackupPath, snap.headRefBackup, snap.packedBackup} {
		if p != "" {
			toRemove = append(toRemove, shellQuote(p))
		}
	}
	if len(toRemove) == 0 {
		return
	}
	cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = a.Exec.RunShell(cctx, "rm -f "+strings.Join(toRemove, " "))
}

// resetWriterRun clears any active writer run and advances writerEpoch so an
// in-flight handleWrite/handleRevise cannot resurrect a cleared session when
// it finishes. Non-blocking with respect to writerMu (safe from UI commands).
func (a *App) resetWriterRun() {
	a.stopParallelWriters()
	a.writerStateMu.Lock()
	old := a.activeWriter
	a.activeWriter = nil
	a.writerEpoch++
	a.writerStateMu.Unlock()
	if old != nil {
		cleanupSnapshot(a, old.baseSnap)
	}
}

func (a *App) currentWriterEpoch() uint64 {
	a.writerStateMu.Lock()
	defer a.writerStateMu.Unlock()
	return a.writerEpoch
}

func (a *App) getActiveWriter() (*writerRun, uint64) {
	a.writerStateMu.Lock()
	defer a.writerStateMu.Unlock()
	return a.activeWriter, a.writerEpoch
}

func (a *App) installActiveWriter(run *writerRun, expectedEpoch uint64) bool {
	a.writerStateMu.Lock()
	defer a.writerStateMu.Unlock()
	if a.writerEpoch != expectedEpoch {
		return false
	}
	a.activeWriter = run
	return true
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
		Spec       string   `json:"spec"`
		Files      []string `json:"files"`
		Checks     []string `json:"checks"`
		Background bool     `json:"background"`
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

	if args.Background {
		return a.startParallelWriter(ctx, writerModel, args.Spec, args.Files, args.Checks, "")
	}

	// Clean and deduplicate listed files.
	listed := normalizeRelPaths(args.Files)

	a.writerMu.Lock()
	defer a.writerMu.Unlock()
	if a.hasParallelWriters() {
		return "ERROR: a background writer holds workspace files; wait for its completion before starting a synchronous writer"
	}

	// Clear any prior active run immediately so a failed new write() never
	// leaves an earlier run silently revisable; capture epoch after reset so
	// a concurrent /model writer off or /new prevents resurrecting this run.
	a.resetWriterRun()
	startEpoch := a.currentWriterEpoch()

	// External-backend egress consent check (same gate as subagents).
	// Inherited endpoint: gate on the session backend. Named writer
	// endpoint: gate on its explicit backend (below); a named endpoint
	// without a backend is the proxy default and needs no consent.
	if a.Client != nil && a.Client.Kind == config.EndpointKindIlmProxy && a.EffectiveWriterEndpoint() == "" {
		a.stateMu.RLock()
		selectedBackend := a.SelectedBackend
		a.stateMu.RUnlock()
		if !a.ensureSubagentConsent(selectedBackend) {
			return "ERROR: writer call declined (external backend consent not granted)"
		}
	}
	if !a.roleConsentOK("writer") {
		return "ERROR: writer call declined (external backend consent not granted)"
	}

	maxRounds := a.Cfg.EffectiveWriterMaxRounds()
	timeout := a.Cfg.EffectiveWriterTimeout()

	// Capture baseline snapshot before round 1.
	baseSnap, err := captureWorkspaceSnapshot(ctx, a)
	if err != nil {
		return fmt.Sprintf("ERROR: failed to snapshot workspace before write: %v", err)
	}

	runID := "writer-" + shortRandomHex(4)
	view, backend, ok := a.writerEndpointSnapshot()
	if !ok {
		return "ERROR: writer call declined (external backend consent not granted)"
	}
	child := a.buildWriterChild(ctx, writerModel, listed, runID, view, backend)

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
		enriched := writerAbortError(a, child, baseSnap, roundErr, timeout, "ERROR: ")
		restoreErr := restoreWorkspaceSnapshotDetached(a, baseSnap)
		cleanupSnapshot(a, baseSnap)
		a.emitWriterDone(runID, writerCost, nil, roundErr.Error())
		if restoreErr != nil {
			return strings.TrimSuffix(enriched, "; working tree restored to pre-call state") + fmt.Sprintf("; WARNING: workspace rollback also failed (%v)", restoreErr)
		}
		return enriched
	}

	// Verify writer produced either file edits or a note before running checks,
	// failing closed if diffing itself errors.
	preCheckDiff, _, _, preDiffErr := diffWorkspaceFromSnapshot(ctx, a, baseSnap)
	if preDiffErr != nil {
		restoreErr := restoreWorkspaceSnapshotDetached(a, baseSnap)
		cleanupSnapshot(a, baseSnap)
		a.emitWriterDone(runID, writerCost, nil, preDiffErr.Error())
		if restoreErr != nil {
			return fmt.Sprintf("ERROR: writer diff failed (%v); WARNING: workspace rollback also failed (%v)", preDiffErr, restoreErr)
		}
		return fmt.Sprintf("ERROR: writer diff failed (%v); working tree restored to pre-call state", preDiffErr)
	}
	if strings.TrimSpace(preCheckDiff) == "" && strings.TrimSpace(note) == "" {
		restoreErr := restoreWorkspaceSnapshotDetached(a, baseSnap)
		cleanupSnapshot(a, baseSnap)
		errMsg := "writer returned an empty result"
		a.emitWriterDone(runID, writerCost, nil, errMsg)
		if restoreErr != nil {
			return fmt.Sprintf("ERROR: writer failed (%s); WARNING: workspace rollback also failed (%v)", errMsg, restoreErr)
		}
		return fmt.Sprintf("ERROR: writer failed (%s); working tree restored to pre-call state", errMsg)
	}

	// Run requested checks against the updated workspace (gated through a.Confirm),
	// THEN compute the final cumulative diff so any formatting/codegen check
	// changes are reflected in the returned diff and changed-file list.
	checks := a.runWriterChecks(ctx, args.Checks, runID)
	diff, changed, ignored, diffErr := diffWorkspaceFromSnapshot(ctx, a, baseSnap)
	if diffErr != nil {
		restoreErr := restoreWorkspaceSnapshotDetached(a, baseSnap)
		cleanupSnapshot(a, baseSnap)
		a.emitWriterDone(runID, writerCost, nil, diffErr.Error())
		if restoreErr != nil {
			return fmt.Sprintf("ERROR: writer post-check diff failed (%v); WARNING: workspace rollback also failed (%v)", diffErr, restoreErr)
		}
		return fmt.Sprintf("ERROR: writer post-check diff failed (%v); working tree restored to pre-call state", diffErr)
	}
	outside := filesOutsideListed(changed, listed)

	// Record counters.
	a.stateMu.Lock()
	a.writerCalls++
	a.stateMu.Unlock()

	run := &writerRun{
		id:          runID,
		model:       writerModel,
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
		lastIgnored: ignored,
		lastNote:    note,
	}
	a.snapshotWriterFileHashes(ctx, run)
	if !a.installActiveWriter(run, startEpoch) {
		cleanupSnapshot(a, baseSnap)
	}

	a.emitWriterActivitySummary(runID, changed, checks)
	a.emitWriterDone(runID, writerCost, changed, "")

	return a.formatWriterReturn(run, false)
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
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		return fmt.Sprintf("ERROR: could not parse revise arguments: %v", err)
	}
	if strings.TrimSpace(args.Notes) == "" {
		return "ERROR: notes is required"
	}
	if args.JobID != "" {
		return a.startParallelWriter(ctx, writerModel, args.Notes, nil, nil, args.JobID)
	}

	a.writerMu.Lock()
	defer a.writerMu.Unlock()
	if a.hasParallelWriters() {
		return "ERROR: a background writer holds workspace files; wait for its completion before starting a synchronous writer"
	}

	run, _ := a.getActiveWriter()
	if run == nil || run.child == nil {
		return "ERROR: no active write run to revise — call write(spec, files, checks) first"
	}

	// Round cap check: 1 write + max_rounds-1 revisions.
	if run.round >= run.maxRounds {
		return a.formatWriterReturn(run, true)
	}

	// Pre-round snapshot so a failed/timed-out revise restores the state from
	// before this revise call (preserving earlier completed rounds).
	preRoundSnap, err := captureWorkspaceSnapshot(ctx, a)
	if err != nil {
		return fmt.Sprintf("ERROR: failed to snapshot workspace before revise: %v", err)
	}
	defer cleanupSnapshot(a, preRoundSnap)

	// Re-sync consent from parent before every revise round so tightened
	// permissions take effect immediately.
	run.child.SetConsent(a.Consent())

	// Deep-clone child conversation before the revise round so compaction
	// cannot defeat rollback; on failure we restore the cloned slice and clear
	// ToolCache.
	run.child.convMu.RLock()
	prevConv := cloneConvMessages(run.child.Conv)
	run.child.convMu.RUnlock()

	// Fresh cost tracker on child for this round so we fold only the delta (no double counting).
	run.child.Costs = proxy.NewCostTracker()
	// Update model if /model writer changed between rounds.
	run.child.Client.Model = writerModel
	if run.child.Client.Kind == config.EndpointKindOpenAI || run.child.Client.Kind == config.EndpointKindGoogle {
		run.child.Client.ConfiguredModel = writerModel
	}
	run.model = writerModel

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
		enriched := writerAbortError(a, run.child, preRoundSnap, roundErr, timeout, "ERROR: ")
		rollbackChildConv(run.child, prevConv)
		restoreErr := restoreWorkspaceSnapshotDetached(a, preRoundSnap)
		a.emitWriterDone(revTabID, writerCost, nil, roundErr.Error())
		if restoreErr != nil {
			return strings.TrimSuffix(enriched, "; working tree restored to pre-call state") + fmt.Sprintf("; WARNING: workspace rollback also failed (%v)", restoreErr)
		}
		return enriched
	}

	// Check empty result relative to preRoundSnap (fail closed on diff error).
	roundDiff, _, _, roundDiffErr := diffWorkspaceFromSnapshot(ctx, a, preRoundSnap)
	if roundDiffErr != nil {
		rollbackChildConv(run.child, prevConv)
		restoreErr := restoreWorkspaceSnapshotDetached(a, preRoundSnap)
		a.emitWriterDone(revTabID, writerCost, nil, roundDiffErr.Error())
		if restoreErr != nil {
			return fmt.Sprintf("ERROR: writer revise diff failed (%v); WARNING: workspace rollback also failed (%v)", roundDiffErr, restoreErr)
		}
		return fmt.Sprintf("ERROR: writer revise diff failed (%v); working tree restored to pre-call state", roundDiffErr)
	}
	if strings.TrimSpace(roundDiff) == "" && strings.TrimSpace(note) == "" {
		rollbackChildConv(run.child, prevConv)
		restoreErr := restoreWorkspaceSnapshotDetached(a, preRoundSnap)
		errMsg := "writer returned an empty result"
		a.emitWriterDone(revTabID, writerCost, nil, errMsg)
		if restoreErr != nil {
			return fmt.Sprintf("ERROR: writer revise failed (%s); WARNING: workspace rollback also failed (%v)", errMsg, restoreErr)
		}
		return fmt.Sprintf("ERROR: writer revise failed (%s); working tree restored to pre-call state", errMsg)
	}

	// Run checks FIRST, then compute cumulative diff so check side effects
	// (e.g. gofmt -w) appear in the returned diff and changed-file list.
	checks := a.runWriterChecks(ctx, run.checks, revTabID)
	diff, changed, ignored, diffErr := diffWorkspaceFromSnapshot(ctx, a, run.baseSnap)
	if diffErr != nil {
		rollbackChildConv(run.child, prevConv)
		restoreErr := restoreWorkspaceSnapshotDetached(a, preRoundSnap)
		a.emitWriterDone(revTabID, writerCost, nil, diffErr.Error())
		if restoreErr != nil {
			return fmt.Sprintf("ERROR: writer revise post-check diff failed (%v); WARNING: workspace rollback also failed (%v)", diffErr, restoreErr)
		}
		return fmt.Sprintf("ERROR: writer revise post-check diff failed (%v); working tree restored to pre-call state", diffErr)
	}
	outside := filesOutsideListed(changed, run.listedFiles)

	run.round++
	run.lastDiff = diff
	run.lastChecks = checks
	run.lastOutside = outside
	run.lastChanged = changed
	run.lastIgnored = ignored
	run.lastNote = note
	a.snapshotWriterFileHashes(ctx, run)

	a.stateMu.Lock()
	a.writerRevisions++
	a.stateMu.Unlock()

	a.emitWriterActivitySummary(revTabID, changed, checks)
	a.emitWriterDone(revTabID, writerCost, changed, "")

	return a.formatWriterReturn(run, false)
}

func cloneConvMessages(src []proxy.Message) []proxy.Message {
	if len(src) == 0 {
		return nil
	}
	dst := make([]proxy.Message, len(src))
	for i, m := range src {
		cp := m
		if m.Content != nil {
			s := *m.Content
			cp.Content = &s
		}
		if len(m.ToolCalls) > 0 {
			cp.ToolCalls = append([]proxy.ToolCall(nil), m.ToolCalls...)
		}
		if len(m.Images) > 0 {
			cp.Images = append([]proxy.ImagePart(nil), m.Images...)
		}
		dst[i] = cp
	}
	return dst
}

func rollbackChildConv(child *App, prevConv []proxy.Message) {
	child.convMu.Lock()
	child.Conv = prevConv
	child.convMu.Unlock()
	child.ToolCache = map[string]*toolDedupEntry{}
}

// writerEndpointSnapshot freezes the writer endpoint view and backend for a
// writer call, checking named consent/auth without prompting. The view is
// resolved from the effective writer endpoint name and the backend is derived
// exactly as the writer builder derived it (explicit backend wins; a named
// endpoint without a backend uses the proxy default; inherit keeps the session
// backend for non-openai kinds). The frozen view is then checked with
// roleEndpointConsent using the explicit configured backend and prompt=false,
// and an explicit external backend must already have cached consent. Any
// failure (unresolvable endpoint, missing named consent, missing external
// backend consent) fails closed.
func (a *App) writerEndpointSnapshot() (subagentEndpointView, string, bool) {
	name := a.EffectiveWriterEndpoint()
	configuredBackend := a.EffectiveWriterBackend()
	view, ok := a.resolveRoleEndpointView(name)
	if !ok {
		return subagentEndpointView{}, "", false
	}
	backend := configuredBackend
	if backend == "" && name == "" && view.kind != config.EndpointKindOpenAI && view.kind != config.EndpointKindGoogle {
		backend = a.SelectedBackendLocked()
	}
	isNamedNonMain := name != "" && !a.isMainRoleEndpoint(name, config.EndpointConfig{BaseURL: view.baseURL, Kind: view.kind})
	if !a.roleEndpointConsent("writer", name, configuredBackend, view, false) {
		return subagentEndpointView{}, "", false
	}
	if !isNamedNonMain && configuredBackend != "" && IsExternalBackend(a.BackendListLocked(), a.Cfg, configuredBackend) && !a.hasBackendConsent(configuredBackend) {
		return subagentEndpointView{}, "", false
	}
	return view, backend, true
}

// buildWriterChild constructs a fresh bounded App for a writer run sharing the
// parent's sandbox/executor and active endpoint, with the writer model, writer
// cost category, strict AllowedTools, resolved writer context limit, and repo
// AGENTS.md + style guides. Callers pass an already approved endpoint view.
func (a *App) buildWriterChild(ctx context.Context, writerModel string, listedFiles []string, runID string, view subagentEndpointView, backend string) *App {
	return a.buildWriterChildWithExecutor(ctx, writerModel, listedFiles, runID, a.Exec, a.writerConfirmer(), view, backend)
}

func (a *App) buildWriterChildWithExecutor(ctx context.Context, writerModel string, listedFiles []string, runID string, executor exec.Executor, confirm Confirmer, view subagentEndpointView, backend string) *App {
	cfg := config.DefaultConfig()
	cfg.Costs = a.Cfg.Costs
	cfg.ExternalBackends = a.Cfg.ExternalBackends
	cfg.MaxToolIterations = a.Cfg.EffectiveWriterMaxSteps()
	// 0 disables the turn tool-output stub-abort for the writer (capToolCallResult only stubs when >0); the writer is bounded by MaxToolIterations, the round timeout, and the per-result ToolResultCap.
	cfg.TurnToolBudget = 0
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

	// Apply writerModel as a local override on the frozen view.
	view.applyModelOverride(writerModel)

	a.stateMu.RLock()
	parentReasoningEffort := a.ReasoningEffort
	parentReasoningMaxTokens := a.ReasoningMaxTokens
	a.stateMu.RUnlock()

	childReasoningEffort := parentReasoningEffort
	childReasoningMaxTokens := parentReasoningMaxTokens
	if wr := a.writerReasoning(); wr != nil {
		childReasoningEffort = wr.Effort
		childReasoningMaxTokens = wr.MaxTokens
	}

	configuredModel := ""
	if view.kind == config.EndpointKindOpenAI || view.kind == config.EndpointKindGoogle {
		configuredModel = view.model
	}

	client := &proxy.Client{
		BaseURL:         view.baseURL,
		Model:           view.model,
		Cwd:             a.Client.Cwd,
		Kind:            view.kind,
		ConfiguredModel: configuredModel,
		Temperature:     view.temperature,
		TopP:            view.topP,
		MaxTokens: func() *int {
			if a.Cfg.Roles.Writer != nil && a.Cfg.Roles.Writer.MaxTokens != nil {
				return a.Cfg.Roles.Writer.MaxTokens
			}
			return view.maxTokens
		}(),
		// roles.writer.max_tokens (v0.8.26): when set, overrides the
		// endpoint value; nil = today's view value.
		TokenLimitHint:    "roles.writer.max_tokens",
		Reasoning:         roleReasoning(a.writerReasoning()),
		CachePrompt:       view.cachePrompt,
		ToolChoice:        view.toolChoice,
		CacheControl:      view.cacheControl,
		AppTitle:          view.appTitle,
		ProviderOnly:      view.providerOnly,
		ChatID:            a.chatID() + "-" + runID,
		AuthHeader:        view.authHeader,
		AuthSource:        view.authSource,
		NoMemoryWrite:     true,
		HTTP:              a.Client.HTTP,
		Backend:           backend,
		MaxRequestBytes:   a.Client.MaxRequestBytes,
		StreamIdleTimeout: a.Client.StreamIdleTimeout,
		ZDR:               a.EffectiveZDR(),
		Region:            a.EffectiveRegion(),
		TrustedLocalHosts: a.Cfg.TrustedLocalHosts,
	}

	// Resolve the writer model's own context limit when it differs from main's
	// model (cached via subagentLimitsCache so repeated rounds don't re-probe).
	var writerCtxLimit ContextLimit
	if executor != nil {
		a.ensureSubagentLimitsCache()
		sameModel := view.model == a.EffectiveModel()
		writerCtxLimit = a.resolveChildCtxLimit(ctx, view, backend, sameModel)
	} else if view.model == a.EffectiveModel() {
		writerCtxLimit = a.ContextLimit()
	}

	child := &App{
		Cfg:                cfg,
		Client:             client,
		Exec:               nil,
		AllowedTools:       writerAllowedToolNames,
		Confirm:            confirm,
		Out:                subagentProgressOut(a, runID),
		Session:            nil,
		ToolCache:          map[string]*toolDedupEntry{},
		IsSubagent:         true,
		CostCategory:       proxy.CostCatWriter,
		AgentPrefix:        runID,
		AgentPrompt:        writerSystemPrompt,
		RetryDelay:         a.RetryDelay,
		BackendList:        a.BackendListLocked(),
		consentedBackends:  a.snapshotBackendConsent(),
		CtxLimit:           writerCtxLimit,
		ReasoningEffort:    childReasoningEffort,
		ReasoningMaxTokens: childReasoningMaxTokens,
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
	if executor != nil {
		attachWriterExecutor(child, executor)
	}
	return child
}

// writerReasoning returns the roles.writer.reasoning spec (nil when unset).
func (a *App) writerReasoning() *config.ReasoningSpec {
	if a.Cfg.Roles.Writer == nil {
		return nil
	}
	return a.Cfg.Roles.Writer.Reasoning
}

func attachWriterExecutor(child *App, executor exec.Executor) {
	child.Exec = executor
	child.Tools = wtools.WriterTools(executor.Cwd())
	if agentsMD := loadAgentsMD(executor.WorkspaceRoot(), executor.WorkspaceRoot()); agentsMD != "" {
		child.AgentPrompt += "\n\n" + agentsMD
	}
}

// writerConfirmer delegates EVERY confirmation to the parent's confirmer
// without any readAction shortcut so session approval rules (/auto, --auto,
// AllowReads, destructive shell prompts) are never loosened.
func (a *App) writerConfirmer() Confirmer {
	return func(toolName, summary, reason string, readAction bool) bool {
		if a.Confirm != nil {
			return a.Confirm(toolName, summary, reason, readAction)
		}
		return false
	}
}

// runWriterRound drives one writer turn under timeout and validates that the
// writer completed cleanly (TurnFinal, not exhausted, no error/timeout).
// Note: empty-result detection is evaluated by the caller AFTER diffing, so a
// writer that made valid edits with an empty closing note succeeds while an
// empty note + empty diff rolls back.
func (a *App) runWriterRound(ctx context.Context, child *App, prompt string, timeout time.Duration, runID string) (string, error) {
	roundCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Point child.Out and child's EventSink tab ID at the current round's tab.
	child.Out = subagentProgressOut(a, runID)
	if child.writerTabSetter != nil {
		child.writerTabSetter(runID)
	}

	// Clear exhaustion markers from any prior round before starting.
	child.exhausted = false
	child.stopReason = ""

	out, err := child.SendOutcome(roundCtx, prompt)
	if err != nil {
		if errors.Is(roundCtx.Err(), context.DeadlineExceeded) {
			return "", fmt.Errorf("writer timed out after %s", timeout)
		}
		return "", err
	}
	if errors.Is(roundCtx.Err(), context.DeadlineExceeded) {
		return "", fmt.Errorf("writer timed out after %s", timeout)
	}
	if child.exhausted || out.Kind != TurnFinal {
		cause := string(out.Cause)
		if cause == "" && child.stopReason != "" {
			cause = child.stopReason
		}
		if cause == "" {
			cause = out.Kind.String()
		}
		return "", fmt.Errorf("writer stopped abnormally (%s)", cause)
	}
	return strings.TrimSpace(out.Text), nil
}

// writerRolledBackFiles lists files changed vs snap using a detached context, for abort error messages (must be called before restore).
func writerRolledBackFiles(a *App, snap *workspaceSnapshot) []string {
	ctx, cancel := context.WithTimeout(context.Background(), writerRollbackTimeout)
	defer cancel()
	_, changed, _, err := diffWorkspaceFromSnapshot(ctx, a, snap)
	if err != nil {
		return nil
	}
	return changed
}

func joinOrNone(files []string) string {
	if len(files) == 0 {
		return "none"
	}
	return strings.Join(files, ", ")
}

func writerAbortError(a *App, child *App, snap *workspaceSnapshot, roundErr error, timeout time.Duration, prefix string) string {
	files := writerRolledBackFiles(a, snap)
	maxSteps := a.Cfg.EffectiveWriterMaxSteps()
	steps := child.toolIterations
	if strings.Contains(roundErr.Error(), "timed out") {
		return fmt.Sprintf("%swriter failed (writer timed out after %s: limit %d steps (roles.writer.max_steps), used %d steps, files rolled back: %s); working tree restored to pre-call state", prefix, timeout, maxSteps, steps, joinOrNone(files))
	}
	cause := child.stopReason
	if cause == "" {
		cause = roundErr.Error()
	}
	return fmt.Sprintf("%swriter failed (writer stopped abnormally (%s): limit %d steps (roles.writer.max_steps), used %d steps, files written before abort were rolled back: %s); working tree restored to pre-call state", prefix, cause, maxSteps, steps, joinOrNone(files))
}

// snapshotWriterFileHashes records the post-round content hash of every
// changed file so a later main read can be answered from the diff when
// (and only when) the file is untouched since the write.
func (a *App) snapshotWriterFileHashes(ctx context.Context, run *writerRun) {
	run.lastFileHashes = map[string]string{}
	run.diffServed = map[string]bool{}
	for _, rel := range run.lastChanged {
		content, err := a.Exec.ReadFile(ctx, rel)
		if err != nil {
			continue
		}
		sum := sha256.Sum256([]byte(content))
		run.lastFileHashes[filepath.ToSlash(rel)] = hex.EncodeToString(sum[:])
	}
}

// diffServedRead answers an unranged read of a writer-changed file from
// the diff returned to main, once per file per write, when the file's
// current hash still matches the post-write hash. Returns "" to fall
// through to a real read.
func (a *App) diffServedRead(ctx context.Context, canonical string) string {
	run, _ := a.getActiveWriter()
	if run == nil || run.lastDiff == "" || len(run.lastFileHashes) == 0 {
		return ""
	}
	slashCanon := filepath.ToSlash(canonical)
	var rel string
	for k := range run.lastFileHashes {
		if slashCanon == k || strings.HasSuffix(slashCanon, "/"+k) {
			rel = k
			break
		}
	}
	if rel == "" || run.diffServed[rel] {
		return ""
	}
	content, err := a.Exec.ReadFile(ctx, canonical)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256([]byte(content))
	if hex.EncodeToString(sum[:]) != run.lastFileHashes[rel] {
		return ""
	}
	hunk := diffHunkFor(run.lastDiff, rel)
	if hunk == "" {
		return ""
	}
	run.diffServed[rel] = true
	return fmt.Sprintf("[served from the writer diff for %s — file unchanged since the write; use read_file_full or a ranged read for the full current file]\n%s", rel, hunk)
}

// diffHunkFor returns the per-file section of a unified diff for rel, or
// "" when the file has no unambiguous section.
func diffHunkFor(diff, rel string) string {
	lines := strings.Split(diff, "\n")
	var cur strings.Builder
	flush := func() string {
		sec := cur.String()
		cur.Reset()
		if strings.Contains(sec, "+++ b/"+rel) || strings.Contains(sec, "+++ "+rel) {
			return sec
		}
		return ""
	}
	for _, ln := range lines {
		if strings.HasPrefix(ln, "diff --git ") || strings.HasPrefix(ln, "--- ") {
			if out := flush(); out != "" {
				return out
			}
		}
		cur.WriteString(ln + "\n")
	}
	return flush()
}

// editChangedLines counts changed lines between old and new edit strings:
// common prefix/suffix lines are stripped, the rest counts added+deleted
// (replacing one line with one line counts 2).
func editChangedLines(oldS, newS string) int {
	oldLines := strings.Split(oldS, "\n")
	newLines := strings.Split(newS, "\n")
	prefix := 0
	for prefix < len(oldLines) && prefix < len(newLines) && oldLines[prefix] == newLines[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < len(oldLines)-prefix && suffix < len(newLines)-prefix &&
		oldLines[len(oldLines)-1-suffix] == newLines[len(newLines)-1-suffix] {
		suffix++
	}
	return (len(oldLines) - prefix - suffix) + (len(newLines) - prefix - suffix)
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
		if c.Declined {
			status = "DECLINED"
		} else if c.TimedOut {
			status = "TIMEOUT"
		} else if !c.Passed {
			status = fmt.Sprintf("FAIL (exit %d)", c.ExitCode)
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
// parent's executor after gating EVERY command through a.Confirm("run_shell", ...)
// (respecting /auto, --auto, AllowReads, destructive-shell prompts, and
// signing-enforcement guards — never bypassing approval).
func (a *App) runWriterChecks(ctx context.Context, checks []string, runID string) []writerCheckResult {
	if len(checks) == 0 {
		return nil
	}
	checksCtx, cancel := context.WithTimeout(ctx, a.Cfg.EffectiveWriterTimeout())
	defer cancel()
	results := make([]writerCheckResult, 0, len(checks))
	for _, cmd := range checks {
		cmd = strings.TrimSpace(cmd)
		if cmd == "" {
			continue
		}
		// Signing-enforcement guard (same as handleRunShell).
		if msg := a.signingBypassMsg(cmd); msg != "" {
			res := writerCheckResult{
				Command:  cmd,
				ExitCode: 1,
				Passed:   false,
				Declined: true,
				Tail:     "ERROR: " + msg,
			}
			results = append(results, res)
			a.SendEvent(SubagentChunkMsg{ChatID: runID, Text: fmt.Sprintf("· check DECLINED (signing): %s\n", cmd)})
			continue
		}
		// Approval / destructive-shell gate (same contract as handleRunShell).
		readAction := IsReadOnlyShell(cmd)
		detail := fmt.Sprintf("$ %s\n  (%s — writer check)", cmd, a.Exec.Describe())
		if !(readAction && a.Consent().AllowReads) {
			if a.Confirm == nil || !a.Confirm("run_shell", "Run writer check?", detail, readAction) {
				res := writerCheckResult{
					Command:  cmd,
					ExitCode: 126,
					Passed:   false,
					Declined: true,
					Tail:     "[declined by user]",
				}
				results = append(results, res)
				a.SendEvent(SubagentChunkMsg{ChatID: runID, Text: fmt.Sprintf("· check DECLINED: %s\n", cmd)})
				continue
			}
		}

		res := executeWriterCheck(checksCtx, a.Exec, cmd, true)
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

func executeWriterCheck(ctx context.Context, executor exec.Executor, cmd string, capTail bool) writerCheckResult {
	cctx, cancel := context.WithTimeout(ctx, writerCheckTimeout)
	// Wrap the command so we always recover the real exit code cleanly
	// across direct, docker, and hisn executors. Write the sentinel at the
	// very end of output (RunShell keeps the tail when capping, so the
	// trailing sentinel is preserved; if it is ever missing, we fail closed
	// instead of reporting PASS).
	sentinel := "__WAKIL_WRITER_EXIT_" + shortRandomHex(4) + "__"
	userCmd := exec.UserCommand(cctx, executor, cmd)
	wrapped := fmt.Sprintf("(%s) 2>&1; printf '\\n%s%%d\\n' $?", userCmd, sentinel)
	out, err := executor.RunShell(cctx, wrapped)
	timedOut := errors.Is(cctx.Err(), context.DeadlineExceeded)
	cancel()

	exitCode, cleanOut := parseCheckExitCode(out, sentinel, err)
	if timedOut {
		exitCode = 124
	}
	if capTail {
		cleanOut = writerTailBytes(cleanOut, writerCheckTailBytes)
	}
	return writerCheckResult{
		Command:  cmd,
		ExitCode: exitCode,
		Passed:   !timedOut && exitCode == 0,
		TimedOut: timedOut,
		Tail:     cleanOut,
	}
}

// parseCheckExitCode extracts the exit status from the trailing sentinel.
// FAIL CLOSED: if the sentinel is absent or unparseable, return non-zero (1)
// even when runErr == nil so a truncated or displaced sentinel can never be
// reported as a false PASS.
func parseCheckExitCode(out, sentinel string, runErr error) (int, string) {
	idx := strings.LastIndex(out, sentinel)
	if idx < 0 {
		if out == "" && runErr != nil {
			return 1, runErr.Error()
		}
		msg := out
		if msg != "" && !strings.HasSuffix(msg, "\n") {
			msg += "\n"
		}
		msg += "[exit code unknown: completion sentinel missing]"
		return 1, msg
	}
	body := strings.TrimRight(out[:idx], "\r\n")
	codeStr := strings.TrimSpace(out[idx+len(sentinel):])
	code := 0
	if _, err := fmt.Sscanf(codeStr, "%d", &code); err != nil {
		return 1, body + "\n[exit code unparseable]"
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

// markdownFenceFor returns a backtick fence strictly longer than any run of
// backticks in s (at least 3 backticks) so adversarial or markdown diffs never
// break out of their code block.
func markdownFenceFor(s string) string {
	maxRun := 0
	cur := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '`' {
			cur++
			if cur > maxRun {
				maxRun = cur
			}
		} else {
			cur = 0
		}
	}
	n := 3
	if maxRun >= n {
		n = maxRun + 1
	}
	return strings.Repeat("`", n)
}

func (a *App) formatWriterReturn(run *writerRun, capReached bool) string {
	var b strings.Builder
	if capReached {
		fmt.Fprintf(&b, "round cap reached (%d/%d rounds used, model: %s). Report the current state to the user or start a new write() with a better spec.\n\n", run.round, run.maxRounds, run.model)
	} else {
		fmt.Fprintf(&b, "writer round %d/%d complete (model: %s)\n\n", run.round, run.maxRounds, run.model)
	}

	b.WriteString("## Writer note (unverified — writer's own summary; files, checks and diff below are harness-measured)\n")
	if strings.TrimSpace(run.lastNote) != "" {
		b.WriteString(strings.TrimSpace(run.lastNote))
		b.WriteString("\n\n")
	} else {
		b.WriteString("(none)\n\n")
	}

	b.WriteString("## Files changed\n")
	if len(run.lastChanged) == 0 {
		b.WriteString("(none)\n\n")
	} else {
		for _, f := range run.lastChanged {
			fmt.Fprintf(&b, "- %s\n", f)
		}
		b.WriteString("\n")
	}

	if len(run.lastIgnored) > 0 {
		b.WriteString("## Ignored artifacts (excluded from diff)\n")
		for _, f := range run.lastIgnored {
			fmt.Fprintf(&b, "- %s\n", f)
		}
		b.WriteString("\n")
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
			if c.Declined {
				status = "DECLINED"
			} else if c.TimedOut {
				status = "FAIL (timed out)"
			} else if !c.Passed {
				status = "FAIL"
			}
			fmt.Fprintf(&b, "### %s (exit %d — %s)\n", c.Command, c.ExitCode, status)
			if strings.TrimSpace(c.Tail) != "" {
				fence := markdownFenceFor(c.Tail)
				b.WriteString(fence + "\n")
				b.WriteString(c.Tail)
				if !strings.HasSuffix(c.Tail, "\n") {
					b.WriteString("\n")
				}
				b.WriteString(fence + "\n")
			}
		}
		b.WriteString("\n")
	}

	b.WriteString("## Unified diff\n")
	if strings.TrimSpace(run.lastDiff) == "" {
		b.WriteString("(no changes)\n")
	} else {
		diff := run.lastDiff
		spillNote := ""
		if len(diff) > writerMaxDiffBytes {
			spillPath := wtools.SpillToCache(a.chatID(), "writer-diff", diff)
			diff = diff[:writerMaxDiffBytes]
			if spillPath != "" {
				spillNote = fmt.Sprintf("\n[diff truncated at %d KiB — full diff at: %s]\n", writerMaxDiffBytes/1024, spillPath)
			} else {
				spillNote = fmt.Sprintf("\n[diff truncated at %d KiB]\n", writerMaxDiffBytes/1024)
			}
		}
		fence := markdownFenceFor(diff)
		b.WriteString(fence + "diff\n")
		b.WriteString(diff)
		if !strings.HasSuffix(diff, "\n") {
			b.WriteString("\n")
		}
		b.WriteString(fence + "\n")
		if spillNote != "" {
			b.WriteString(spillNote)
		}
	}
	if len(run.lastChecks) > 0 {
		allPassed := true
		for _, c := range run.lastChecks {
			if !c.Passed {
				allPassed = false
			}
		}
		if allPassed {
			b.WriteString("\nAll checks passed. Review the diff above directly \u2014 do not re-read the changed files, do not re-run the checks, and do not start a subagent for the review; use revise only for a concrete defect.\n")
		}
	}
	return b.String()
}

// --- Workspace snapshot, diff, and rollback (git + non-git) ---

// isWorkspaceGitToplevel reports whether a.Exec.WorkspaceRoot() is the toplevel
// directory of a git repository. When Wakil is launched inside a subdirectory
// of a larger git repo (e.g. a monorepo package), git paths are relative to the
// ancestor toplevel rather than WorkspaceRoot(), so we fall back cleanly to the
// bounded non-git workspace snapshot instead of misjoining paths or touching
// files outside the workspace.
func isWorkspaceGitToplevel(ctx context.Context, a *App) bool {
	if a.Exec == nil {
		return false
	}
	ws := a.Exec.WorkspaceRoot()
	out, err := a.Exec.RunShell(ctx, fmt.Sprintf("%sgit -C %s %s rev-parse --show-toplevel 2>/dev/null",
		gitBaseEnv(), shellQuote(ws), gitBaseArgs()))
	if err != nil {
		return false
	}
	top := filepath.Clean(strings.TrimSpace(out))
	if top == "" {
		return false
	}
	// Resolve symlinks inside the sandbox to compare canonical paths (e.g. /tmp vs /private/tmp).
	cmpCmd := fmt.Sprintf("p1=$(cd %s 2>/dev/null && pwd -P); p2=$(cd %s 2>/dev/null && pwd -P); [ -n \"$p1\" ] && [ \"$p1\" = \"$p2\" ]",
		shellQuote(top), shellQuote(ws))
	_, cmpErr := a.Exec.RunShell(ctx, cmpCmd)
	return cmpErr == nil
}

func captureWorkspaceSnapshot(ctx context.Context, a *App) (*workspaceSnapshot, error) {
	if isWorkspaceGitToplevel(ctx, a) {
		return captureGitTreeSnapshot(ctx, a)
	}
	return captureFSWorkspaceSnapshot(ctx, a)
}

// sandboxTempDir returns a temp dir accessible inside a.Exec (sandbox /tmp for
// docker/hisn, host os.TempDir() for direct).
func writerSandboxTempDir(a *App) string {
	if isDockerExecutor(a.Exec) {
		return sandboxTmp(a.Exec)
	}
	return os.TempDir()
}

// backupSandboxFile copies src to a new sandbox-local temp file via `cp -p` so
// arbitrarily large files (such as a multi-MiB .git/index) never traverse
// RunShell stdout or argv. Returns (backupPath, existed, err). Errors are never
// swallowed — a failed copy returns a non-nil error so rollback never mistakes
// a capture failure for a missing file.
func backupSandboxFile(ctx context.Context, a *App, src, label string) (string, bool, error) {
	dst := filepath.Join(writerSandboxTempDir(a), fmt.Sprintf("wakil-writer-%s-%s", label, shortRandomHex(6)))
	// Distinguish "absent" cleanly from "exists but copy failed".
	cmd := fmt.Sprintf("if [ -f %s ]; then cp -p %s %s && printf '__COPIED__'; else printf '__MISSING__'; fi",
		shellQuote(src), shellQuote(src), shellQuote(dst))
	out, err := a.Exec.RunShell(ctx, cmd)
	if err != nil {
		_, _ = a.Exec.RunShell(context.Background(), "rm -f "+shellQuote(dst))
		return "", false, fmt.Errorf("backup %s: %w (%s)", label, err, strings.TrimSpace(out))
	}
	switch strings.TrimSpace(out) {
	case "__COPIED__":
		return dst, true, nil
	case "__MISSING__":
		return "", false, nil
	default:
		_, _ = a.Exec.RunShell(context.Background(), "rm -f "+shellQuote(dst))
		return "", false, fmt.Errorf("backup %s: unexpected status %q", label, strings.TrimSpace(out))
	}
}

// restoreSandboxFileFromBackup restores dst from backupPath only if dst is
// missing or differs from backupPath (using cmp if installed, else unconditional
// cp -p), avoiding unnecessary writes while remaining portable on minimal images.
func restoreSandboxFileFromBackup(ctx context.Context, a *App, dst, backupPath string) error {
	dir := filepath.Dir(dst)
	cmd := fmt.Sprintf("if [ ! -f %s ] || ! (command -v cmp >/dev/null 2>&1 && cmp -s %s %s); then mkdir -p %s && cp -p %s %s; fi",
		shellQuote(dst), shellQuote(backupPath), shellQuote(dst),
		shellQuote(dir), shellQuote(backupPath), shellQuote(dst))
	out, err := a.Exec.RunShell(ctx, cmd)
	if err != nil {
		return fmt.Errorf("restore %s: %w (%s)", dst, err, strings.TrimSpace(out))
	}
	return nil
}

// captureGitTreeSnapshot stages the current working tree (tracked + untracked
// non-ignored files) into a temporary git index file and writes a tree OID,
// AND backs up the real .git/index, HEAD, symbolic branch ref, and packed-refs
// via sandbox-local `cp -p` files so rollback undoes both working-tree and
// git-index/HEAD mutations regardless of index size.
func captureGitTreeSnapshot(ctx context.Context, a *App) (*workspaceSnapshot, error) {
	repoRoot := a.Exec.WorkspaceRoot()
	gitDirOut, err := a.Exec.RunShell(ctx, fmt.Sprintf("%sgit -C %s %s rev-parse --absolute-git-dir",
		gitBaseEnv(), shellQuote(repoRoot), gitBaseArgs()))
	if err != nil {
		return nil, fmt.Errorf("git rev-parse --absolute-git-dir: %w (%s)", err, strings.TrimSpace(gitDirOut))
	}
	gitDir := strings.TrimSpace(gitDirOut)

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
		return nil, fmt.Errorf("git snapshot failed: %w (%s)", err, strings.TrimSpace(out))
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	treeOID := strings.TrimSpace(lines[len(lines)-1])
	if len(treeOID) < 7 {
		return nil, fmt.Errorf("git write-tree returned invalid OID %q", out)
	}

	snap := &workspaceSnapshot{
		isGit:    true,
		repoRoot: repoRoot,
		gitDir:   gitDir,
		treeOID:  treeOID,
	}

	// Backup real .git/index, HEAD, symbolic branch ref, and packed-refs via
	// sandbox-local `cp -p`. Any backup error is fatal (fail closed — never
	// proceed with hadIndex=false on a failed backup).
	idxBackup, hadIdx, err := backupSandboxFile(ctx, a, filepath.Join(gitDir, "index"), "idx")
	if err != nil {
		cleanupSnapshot(a, snap)
		return nil, err
	}
	snap.hadIndex = hadIdx
	snap.indexBackupPath = idxBackup

	headBackup, hadHead, err := backupSandboxFile(ctx, a, filepath.Join(gitDir, "HEAD"), "head")
	if err != nil {
		cleanupSnapshot(a, snap)
		return nil, err
	}
	if hadHead {
		snap.headBackupPath = headBackup
		headBytes, _, rerr := readSandboxFileChunked(ctx, a, headBackup, 4096)
		if rerr != nil {
			cleanupSnapshot(a, snap)
			return nil, fmt.Errorf("read HEAD backup: %w", rerr)
		}
		headStr := strings.TrimSpace(string(headBytes))
		if strings.HasPrefix(headStr, "ref: ") {
			refName := strings.TrimSpace(strings.TrimPrefix(headStr, "ref: "))
			if refName != "" && !strings.Contains(refName, "..") {
				snap.headSymRef = refName
				refBackup, hadRef, err := backupSandboxFile(ctx, a, filepath.Join(gitDir, filepath.FromSlash(refName)), "ref")
				if err != nil {
					cleanupSnapshot(a, snap)
					return nil, err
				}
				snap.headRefHad = hadRef
				snap.headRefBackup = refBackup
			}
		}
	}

	packedBackup, hadPacked, err := backupSandboxFile(ctx, a, filepath.Join(gitDir, "packed-refs"), "packed")
	if err != nil {
		cleanupSnapshot(a, snap)
		return nil, err
	}
	snap.packedHad = hadPacked
	snap.packedBackup = packedBackup

	return snap, nil
}

// diffWorkspaceFromSnapshot returns (unifiedDiff, changedRelPaths, err) between
// snap and the current working tree.
func diffWorkspaceFromSnapshot(ctx context.Context, a *App, snap *workspaceSnapshot) (string, []string, []string, error) {
	if snap == nil {
		return "", nil, nil, errors.New("nil snapshot")
	}
	if snap.isGit {
		return diffGitFromTree(ctx, a, snap)
	}
	return diffFSFromSnapshot(ctx, a, snap)
}

func diffGitFromTree(ctx context.Context, a *App, snap *workspaceSnapshot) (string, []string, []string, error) {
	tmpIdx, cleanup, err := makeTempIndexPath(ctx, a)
	if err != nil {
		return "", nil, nil, err
	}
	defer cleanup()

	// Stage current working tree into temp index, then compare against snap.treeOID.
	stageCmd := fmt.Sprintf("rm -f %s && %sGIT_INDEX_FILE=%s git -C %s %s add -A",
		shellQuote(tmpIdx),
		gitBaseEnv(), shellQuote(tmpIdx), shellQuote(snap.repoRoot), gitBaseArgs(),
	)
	if out, err := a.Exec.RunShell(ctx, stageCmd); err != nil {
		return "", nil, nil, fmt.Errorf("git add -A (diff): %w (%s)", err, strings.TrimSpace(out))
	}

	// Changed file names using -z written to a temp file and read in chunks so
	// large file lists never hit ShellOutputCap.
	changed, err := gitDiffNamesZ(ctx, a, tmpIdx, snap.repoRoot, snap.treeOID, "")
	if err != nil {
		return "", nil, nil, fmt.Errorf("git diff --name-only -z: %w", err)
	}
	sort.Strings(changed)

	// Unified diff with --no-ext-diff --no-textconv --no-renames written to a
	// temp file inside the sandbox and read back in chunks strictly below
	// DefaultShellOutputCap so large diffs up to 4 MiB never get truncated by
	// RunShell before spilling to toolcache.
	diffTmp := tmpIdx + ".diff"
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = a.Exec.RunShell(cctx, "rm -f "+shellQuote(diffTmp))
	}()
	diffCmd := fmt.Sprintf("%sGIT_INDEX_FILE=%s git -C %s %s diff --cached --no-ext-diff --no-textconv --no-renames %s > %s",
		gitBaseEnv(), shellQuote(tmpIdx), shellQuote(snap.repoRoot), gitBaseArgs(), shellQuote(snap.treeOID), shellQuote(diffTmp),
	)
	if out, err := a.Exec.RunShell(ctx, diffCmd); err != nil {
		return "", changed, nil, fmt.Errorf("git diff: %w (%s)", err, strings.TrimSpace(out))
	}
	const maxReadDiff = 4 * 1024 * 1024
	diffBytes, ok, rerr := readSandboxFileChunked(ctx, a, diffTmp, maxReadDiff)
	if rerr != nil {
		return "", changed, nil, fmt.Errorf("read diff file: %w", rerr)
	}
	if !ok {
		return "", changed, nil, errors.New("read diff file: missing temp diff file")
	}
	return string(diffBytes), changed, nil, nil
}

// gitDiffNamesZ runs `git diff --cached --no-renames --name-only -z` (with an
// optional --diff-filter) into a temp file and reads it via chunked transfer so
// arbitrarily many filenames with spaces, quotes, newlines, or non-ASCII bytes
// are handled losslessly without hitting ShellOutputCap.
func gitDiffNamesZ(ctx context.Context, a *App, tmpIdx, repoRoot, treeOID, diffFilter string) ([]string, error) {
	filterArg := ""
	if diffFilter != "" {
		filterArg = " --diff-filter=" + diffFilter
	}
	namesTmp := tmpIdx + ".names"
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = a.Exec.RunShell(cctx, "rm -f "+shellQuote(namesTmp))
	}()
	cmd := fmt.Sprintf("%sGIT_INDEX_FILE=%s git -C %s %s -c core.quotePath=false diff --cached --no-renames%s --name-only -z %s > %s",
		gitBaseEnv(), shellQuote(tmpIdx), shellQuote(repoRoot), gitBaseArgs(), filterArg, shellQuote(treeOID), shellQuote(namesTmp),
	)
	if out, err := a.Exec.RunShell(ctx, cmd); err != nil {
		return nil, fmt.Errorf("%w (%s)", err, strings.TrimSpace(out))
	}
	raw, ok, err := readSandboxFileChunked(ctx, a, namesTmp, 4*1024*1024)
	if err != nil {
		return nil, fmt.Errorf("read name-only -z: %w", err)
	}
	if !ok || len(raw) == 0 {
		return nil, nil
	}
	var paths []string
	for _, entry := range bytes.Split(raw, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		paths = append(paths, filepath.ToSlash(filepath.Clean(string(entry))))
	}
	return paths, nil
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
	return restoreFSWorkspaceSnapshot(ctx, a, snap)
}

// restoreGitTreeSnapshot restores ONLY files that differ between snap.treeOID
// and the current working tree, removes newly created files and empty parent
// directories, and restores the backed-up .git/index, HEAD, symbolic ref, and
// packed-refs (only if altered) so real staged state is preserved even if the
// writer ran git add/commit/reset.
func restoreGitTreeSnapshot(ctx context.Context, a *App, snap *workspaceSnapshot) error {
	tmpIdx, cleanup, err := makeTempIndexPath(ctx, a)
	if err != nil {
		return err
	}
	defer cleanup()

	// 1. Stage current working tree into temp index to compute exact delta vs snap.
	stageCmd := fmt.Sprintf("rm -f %s && %sGIT_INDEX_FILE=%s git -C %s %s add -A",
		shellQuote(tmpIdx),
		gitBaseEnv(), shellQuote(tmpIdx), shellQuote(snap.repoRoot), gitBaseArgs(),
	)
	if out, err := a.Exec.RunShell(ctx, stageCmd); err != nil {
		return fmt.Errorf("rollback stage: %w (%s)", err, strings.TrimSpace(out))
	}

	// 2. Find newly added files (--no-renames --diff-filter=A -z) and remove them,
	// pruning any newly created empty directories left behind.
	var errs []error
	added, err := gitDiffNamesZ(ctx, a, tmpIdx, snap.repoRoot, snap.treeOID, "A")
	if err != nil {
		errs = append(errs, fmt.Errorf("rollback list added: %w", err))
	}
	parentDirs := map[string]bool{}
	for _, rel := range added {
		full := filepath.Join(snap.repoRoot, filepath.FromSlash(rel))
		rmCmd := fmt.Sprintf("rm -rf %s", shellQuote(full))
		if out, err := a.Exec.RunShell(ctx, rmCmd); err != nil {
			errs = append(errs, fmt.Errorf("rollback remove %s: %w (%s)", rel, err, strings.TrimSpace(out)))
			continue
		}
		for d := filepath.Dir(rel); d != "." && d != "/" && d != ""; d = filepath.Dir(d) {
			parentDirs[d] = true
		}
	}
	// Try rmdir deepest-first on parents of removed files (no-op if non-empty).
	if len(parentDirs) > 0 {
		dirs := make([]string, 0, len(parentDirs))
		for d := range parentDirs {
			dirs = append(dirs, d)
		}
		sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
		var rmdirParts []string
		for _, d := range dirs {
			rmdirParts = append(rmdirParts, fmt.Sprintf("rmdir %s 2>/dev/null || true", shellQuote(filepath.Join(snap.repoRoot, filepath.FromSlash(d)))))
		}
		_, _ = a.Exec.RunShell(ctx, strings.Join(rmdirParts, "; "))
	}

	// 3. Find modified/deleted/type-changed paths (--no-renames --diff-filter=MDT -z)
	// and checkout ONLY those paths from snap.treeOID via the temp index,
	// chunked well below Linux MAX_ARG_STRLEN (128 KiB) so large deltas never
	// hit E2BIG.
	restorePaths, err := gitDiffNamesZ(ctx, a, tmpIdx, snap.repoRoot, snap.treeOID, "MDT")
	if err != nil {
		errs = append(errs, fmt.Errorf("rollback list modified/deleted: %w", err))
	}
	if len(restorePaths) > 0 {
		readTreeCmd := fmt.Sprintf("%sGIT_INDEX_FILE=%s git -C %s %s read-tree %s",
			gitBaseEnv(), shellQuote(tmpIdx), shellQuote(snap.repoRoot), gitBaseArgs(), shellQuote(snap.treeOID),
		)
		if out, err := a.Exec.RunShell(ctx, readTreeCmd); err != nil {
			errs = append(errs, fmt.Errorf("rollback read-tree: %w (%s)", err, strings.TrimSpace(out)))
		} else {
			// Remove any directory that replaced a tracked file (type change) before checkout-index.
			for _, rel := range restorePaths {
				full := filepath.Join(snap.repoRoot, filepath.FromSlash(rel))
				_, _ = a.Exec.RunShell(ctx, fmt.Sprintf("if [ -d %s ] && [ ! -L %s ]; then rm -rf %s; fi",
					shellQuote(full), shellQuote(full), shellQuote(full)))
			}
			// Chunk NUL-delimited path batches so base64 payload stays <= 32 KiB per argv.
			const maxChunkRaw = 24 * 1024
			var batch bytes.Buffer
			flushBatch := func() error {
				if batch.Len() == 0 {
					return nil
				}
				b64 := base64.StdEncoding.EncodeToString(batch.Bytes())
				batch.Reset()
				coCmd := fmt.Sprintf("printf '%%s' %s | base64 -d | %sGIT_INDEX_FILE=%s git -C %s %s checkout-index -f -z --stdin",
					shellQuote(b64), gitBaseEnv(), shellQuote(tmpIdx), shellQuote(snap.repoRoot), gitBaseArgs(),
				)
				if out, err := a.Exec.RunShell(ctx, coCmd); err != nil {
					return fmt.Errorf("rollback checkout-index: %w (%s)", err, strings.TrimSpace(out))
				}
				return nil
			}
			for _, rel := range restorePaths {
				if batch.Len() > 0 && batch.Len()+len(rel)+1 > maxChunkRaw {
					if err := flushBatch(); err != nil {
						errs = append(errs, err)
					}
				}
				batch.WriteString(rel)
				batch.WriteByte(0)
			}
			if err := flushBatch(); err != nil {
				errs = append(errs, err)
			}
		}
	}

	// 4. Restore real .git/index, HEAD, symbolic branch ref, and packed-refs
	// from sandbox-local backup files (only when changed, via `cp -p` — never
	// passing index bytes through argv or RunShell stdout).
	if snap.gitDir != "" {
		idxPath := filepath.Join(snap.gitDir, "index")
		if snap.hadIndex && snap.indexBackupPath != "" {
			if err := restoreSandboxFileFromBackup(ctx, a, idxPath, snap.indexBackupPath); err != nil {
				errs = append(errs, fmt.Errorf("rollback restore .git/index: %w", err))
			}
		} else if !snap.hadIndex {
			_, _ = a.Exec.RunShell(ctx, "rm -f "+shellQuote(idxPath))
		}
		if snap.headBackupPath != "" {
			if err := restoreSandboxFileFromBackup(ctx, a, filepath.Join(snap.gitDir, "HEAD"), snap.headBackupPath); err != nil {
				errs = append(errs, fmt.Errorf("rollback restore HEAD: %w", err))
			}
		}
		if snap.headSymRef != "" {
			refPath := filepath.Join(snap.gitDir, filepath.FromSlash(snap.headSymRef))
			if snap.headRefHad && snap.headRefBackup != "" {
				if err := restoreSandboxFileFromBackup(ctx, a, refPath, snap.headRefBackup); err != nil {
					errs = append(errs, fmt.Errorf("rollback restore %s: %w", snap.headSymRef, err))
				}
			} else if !snap.headRefHad {
				_, _ = a.Exec.RunShell(ctx, "rm -f "+shellQuote(refPath))
			}
		}
		packedPath := filepath.Join(snap.gitDir, "packed-refs")
		if snap.packedHad && snap.packedBackup != "" {
			if err := restoreSandboxFileFromBackup(ctx, a, packedPath, snap.packedBackup); err != nil {
				errs = append(errs, fmt.Errorf("rollback restore packed-refs: %w", err))
			}
		} else if !snap.packedHad {
			_, _ = a.Exec.RunShell(ctx, "rm -f "+shellQuote(packedPath))
		}
	}
	return errors.Join(errs...)
}

func makeTempIndexPath(ctx context.Context, a *App) (string, func(), error) {
	name := "wakil-writer-idx-" + shortRandomHex(6)
	p := filepath.Join(writerSandboxTempDir(a), name)
	return p, func() {
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = a.Exec.RunShell(cctx, "rm -f "+shellQuote(p))
	}, nil
}

// readSandboxFileChunked reads up to maxBytes of path inside the executor's
// filesystem in 256 KiB raw chunks (~342 KiB base64 each, strictly below the
// 1 MiB DefaultShellOutputCap) so large diffs and non-git files never trigger
// RunShell output truncation. maxBytes <= 0 means unbounded (caller enforces
// its own cap).
func readSandboxFileChunked(ctx context.Context, a *App, path string, maxBytes int64) ([]byte, bool, error) {
	// Check existence and byte size first.
	statCmd := fmt.Sprintf("if [ -f %s ]; then wc -c < %s; else printf '__MISSING__'; fi",
		shellQuote(path), shellQuote(path))
	statOut, err := a.Exec.RunShell(ctx, statCmd)
	if err != nil {
		return nil, false, err
	}
	trimmed := strings.TrimSpace(statOut)
	if trimmed == "__MISSING__" {
		return nil, false, nil
	}
	var size int64
	if _, err := fmt.Sscanf(trimmed, "%d", &size); err != nil {
		return nil, false, fmt.Errorf("parse file size %q: %w", trimmed, err)
	}
	if size == 0 {
		return []byte{}, true, nil
	}
	toRead := size
	if maxBytes > 0 && toRead > maxBytes {
		toRead = maxBytes
	}

	const chunkBytes int64 = 256 * 1024 // 256 KiB raw -> ~342 KiB base64 (well under 1 MiB ShellOutputCap)
	var out bytes.Buffer
	out.Grow(int(toRead))
	for offset := int64(0); offset < toRead; offset += chunkBytes {
		n := chunkBytes
		if offset+n > toRead {
			n = toRead - offset
		}
		// dd with bs=65536 or tail -c +<1-based> | head -c <n> (POSIX).
		chunkCmd := fmt.Sprintf("tail -c +%d %s | head -c %d | base64 | tr -d '\\r\\n'",
			offset+1, shellQuote(path), n)
		b64, err := a.Exec.RunShell(ctx, chunkCmd)
		if err != nil {
			return nil, false, err
		}
		b64 = strings.TrimSpace(b64)
		if b64 == "" {
			break
		}
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return nil, false, err
		}
		out.Write(raw)
		if int64(len(raw)) < n {
			break
		}
	}
	return out.Bytes(), true, nil
}

// --- Non-git filesystem snapshot fallback (executor-backed & bounded) ---

func listFSWorkspacePaths(ctx context.Context, a *App, root string, includeSymlinks bool) ([]string, error) {
	typeFilter := "-type f"
	if includeSymlinks {
		typeFilter = "\\( -type f -o -type l \\)"
	}
	return listFSWorkspaceEntries(ctx, a, root, typeFilter)
}

func listFSWorkspaceDirs(ctx context.Context, a *App, root string) ([]string, error) {
	return listFSWorkspaceEntries(ctx, a, root, "-type d")
}

func listFSWorkspaceEntries(ctx context.Context, a *App, root, typeFilter string) ([]string, error) {
	// Enumerate files inside the workspace via find -print0 (pruning
	// .git, node_modules, vendor), base64-encoded so NUL separators
	// survive RunShell intact.
	findCmd := fmt.Sprintf(
		"cd %s && find . \\( -name .git -o -name node_modules -o -name vendor \\) -prune -o %s -print0 | base64 | tr -d '\\r\\n'",
		shellQuote(root),
		typeFilter,
	)
	b64Out, err := a.Exec.RunShell(ctx, findCmd)
	if err != nil {
		return nil, fmt.Errorf("non-git snapshot find: %w (%s)", err, strings.TrimSpace(b64Out))
	}
	var relPaths []string
	if trimmed := strings.TrimSpace(b64Out); trimmed != "" {
		raw, err := base64.StdEncoding.DecodeString(trimmed)
		if err != nil {
			return nil, fmt.Errorf("non-git snapshot decode find: %w", err)
		}
		for _, entry := range bytes.Split(raw, []byte{0}) {
			if len(entry) == 0 {
				continue
			}
			rel := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(string(entry))), "./")
			if rel == "" || rel == "." {
				continue
			}
			relPaths = append(relPaths, rel)
		}
	}
	sort.Strings(relPaths)
	return relPaths, nil
}

// captureFSWorkspaceSnapshot enumerates regular files inside the executor's
// workspace (skipping .git, node_modules, vendor, and symlinks) and snapshots
// them through a.Exec, bounded to writerFSMaxFiles files / writerFSMaxBytes
// total bytes. Works uniformly in direct, docker, and hisn sandboxes without
// touching the host filesystem directly.
func captureFSWorkspaceSnapshot(ctx context.Context, a *App) (*workspaceSnapshot, error) {
	root := a.Exec.WorkspaceRoot()
	relPaths, err := listFSWorkspacePaths(ctx, a, root, false)
	if err != nil {
		return nil, err
	}
	if len(relPaths) > writerFSMaxFiles {
		return nil, fmt.Errorf("non-git workspace exceeds snapshot file limit (%d > %d files); initialize git for writer snapshot/rollback", len(relPaths), writerFSMaxFiles)
	}

	files := make(map[string][]byte, len(relPaths))
	modes := make(map[string]os.FileMode, len(relPaths))
	var totalBytes int64
	for _, rel := range relPaths {
		full := filepath.Join(root, filepath.FromSlash(rel))
		sz, err := a.Exec.StatFile(ctx, rel)
		if err == nil {
			if totalBytes+sz > writerFSMaxBytes {
				return nil, fmt.Errorf("non-git workspace exceeds snapshot byte limit (> %d MiB); initialize git for writer snapshot/rollback", writerFSMaxBytes/(1024*1024))
			}
		}
		data, ok, err := readSandboxFileChunked(ctx, a, full, writerFSMaxBytes-totalBytes+1)
		if err != nil {
			return nil, fmt.Errorf("non-git snapshot read %s: %w", rel, err)
		}
		if !ok {
			continue
		}
		totalBytes += int64(len(data))
		if totalBytes > writerFSMaxBytes {
			return nil, fmt.Errorf("non-git workspace exceeds snapshot byte limit (> %d MiB); initialize git for writer snapshot/rollback", writerFSMaxBytes/(1024*1024))
		}
		files[rel] = data
		if fm, ok := a.Exec.(exec.FileModer); ok {
			if mode, err := fm.FileMode(ctx, full); err == nil {
				modes[rel] = mode.Perm()
			}
		}
	}
	dirList, err := listFSWorkspaceDirs(ctx, a, root)
	if err != nil {
		return nil, err
	}
	dirs := make(map[string]bool, len(dirList))
	for _, d := range dirList {
		dirs[d] = true
	}
	return &workspaceSnapshot{isGit: false, rootDir: root, files: files, modes: modes, dirs: dirs}, nil
}

func restoreFSWorkspaceSnapshot(ctx context.Context, a *App, snap *workspaceSnapshot) error {
	var errs []error
	parentDirs := map[string]bool{}
	curPaths, err := listFSWorkspacePaths(ctx, a, snap.rootDir, true)
	if err != nil {
		errs = append(errs, err)
	} else {
		for _, rel := range curPaths {
			if _, existed := snap.files[rel]; !existed {
				if err := a.Exec.DeletePath(ctx, rel); err != nil {
					errs = append(errs, fmt.Errorf("rollback remove %s: %w", rel, err))
				} else {
					for dir := filepath.Dir(filepath.FromSlash(rel)); dir != "." && dir != "/" && dir != ""; dir = filepath.Dir(dir) {
						parentDirs[dir] = true
					}
				}
			}
		}
	}
	// Clean up directories created during the writer run, preserving snap.dirs.
	keepDirs := map[string]bool{}
	for d := range snap.dirs {
		keepDirs[d] = true
	}
	for rel := range snap.files {
		for dir := filepath.Dir(filepath.FromSlash(rel)); dir != "." && dir != ""; dir = filepath.Dir(dir) {
			keepDirs[dir] = true
		}
	}
	if curDirs, derr := listFSWorkspaceDirs(ctx, a, snap.rootDir); derr != nil {
		errs = append(errs, derr)
	} else {
		for _, d := range curDirs {
			parentDirs[filepath.FromSlash(d)] = true
		}
	}
	var dirs []string
	for dir := range parentDirs {
		if !keepDirs[filepath.ToSlash(dir)] {
			dirs = append(dirs, dir)
		}
	}
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
	for _, dir := range dirs {
		full := filepath.Join(snap.rootDir, dir)
		_, _ = a.Exec.RunShell(ctx, fmt.Sprintf("rmdir %s 2>/dev/null || true", shellQuote(full)))
	}
	// Restore modified or deleted files (via executor).
	unlinkFailed := map[string]bool{}
	for rel, orig := range snap.files {
		full := filepath.Join(snap.rootDir, filepath.FromSlash(rel))
		if out, uerr := a.Exec.RunShell(ctx, fmt.Sprintf("if [ -L %s ]; then rm -f %s; elif [ -d %s ]; then rm -rf %s; fi", shellQuote(full), shellQuote(full), shellQuote(full), shellQuote(full))); uerr != nil {
			errs = append(errs, fmt.Errorf("rollback unlink %s: %w (%s)", rel, uerr, strings.TrimSpace(out)))
			unlinkFailed[rel] = true
			continue
		}
		if sz, serr := a.Exec.StatFile(ctx, rel); serr == nil && sz == int64(len(orig)) {
			curData, ok, err := readSandboxFileChunked(ctx, a, full, int64(len(orig))+1)
			if err == nil && ok && bytes.Equal(curData, orig) {
				continue
			}
		}
		if _, err := a.Exec.WriteFileBytes(ctx, rel, orig); err != nil {
			errs = append(errs, fmt.Errorf("rollback restore %s: %w", rel, err))
		}
	}
	// Restore original file modes for files that had a mode recorded.
	if fm, ok := a.Exec.(exec.FileModer); ok {
		for rel, mode := range snap.modes {
			if unlinkFailed[rel] {
				continue
			}
			full := filepath.Join(snap.rootDir, filepath.FromSlash(rel))
			if err := fm.Chmod(ctx, full, mode); err != nil {
				errs = append(errs, fmt.Errorf("rollback restore mode %s: %w", rel, err))
			}
		}
	}
	return errors.Join(errs...)
}

// isBuildArtifact reports whether rel is a build artifact excluded from diffs.
func isBuildArtifact(rel string) bool {
	for _, seg := range strings.Split(rel, "/") {
		if seg == "__pycache__" {
			return true
		}
	}
	base := rel
	if i := strings.LastIndex(rel, "/"); i >= 0 {
		base = rel[i+1:]
	}
	return strings.HasSuffix(base, ".pyc") || strings.HasSuffix(base, ".pyo") || strings.HasSuffix(base, ".pyd")
}

func diffFSFromSnapshot(ctx context.Context, a *App, snap *workspaceSnapshot) (string, []string, []string, error) {
	cur, err := captureFSWorkspaceSnapshot(ctx, a)
	if err != nil {
		return "", nil, nil, err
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
	var ignored []string
	var diffBuf strings.Builder
	for _, rel := range keys {
		oldB, hadOld := snap.files[rel]
		newB, hadNew := cur.files[rel]
		if hadOld && hadNew && bytes.Equal(oldB, newB) {
			continue
		}
		if isBuildArtifact(rel) {
			ignored = append(ignored, rel)
			continue
		}
		changed = append(changed, rel)
		diffBuf.WriteString(unifiedDiffBytes(rel, oldB, hadOld, newB, hadNew))
	}
	sort.Strings(ignored)
	return diffBuf.String(), changed, ignored, nil
}

// unifiedDiffBytes produces a standard unified diff (with @@ hunk headers) for
// two byte slices in non-git workspaces.
func unifiedDiffBytes(rel string, oldB []byte, hadOld bool, newB []byte, hadNew bool) string {
	var b strings.Builder
	oldHeader := "/dev/null"
	newHeader := "/dev/null"
	if hadOld {
		oldHeader = "a/" + rel
	}
	if hadNew {
		newHeader = "b/" + rel
	}
	fmt.Fprintf(&b, "--- %s\n+++ %s\n", oldHeader, newHeader)
	oldLines := splitDiffLines(oldB, hadOld)
	newLines := splitDiffLines(newB, hadNew)
	// Strip common prefix and suffix to emit a minimal unified hunk.
	prefix := 0
	for prefix < len(oldLines) && prefix < len(newLines) && oldLines[prefix] == newLines[prefix] {
		prefix++
	}
	oldEnd := len(oldLines)
	newEnd := len(newLines)
	for oldEnd > prefix && newEnd > prefix && oldLines[oldEnd-1] == newLines[newEnd-1] {
		oldEnd--
		newEnd--
	}
	const ctxLines = 3
	hunkOldStart := prefix - ctxLines
	if hunkOldStart < 0 {
		hunkOldStart = 0
	}
	hunkNewStart := prefix - ctxLines
	if hunkNewStart < 0 {
		hunkNewStart = 0
	}
	hunkOldEnd := oldEnd + ctxLines
	if hunkOldEnd > len(oldLines) {
		hunkOldEnd = len(oldLines)
	}
	hunkNewEnd := newEnd + ctxLines
	if hunkNewEnd > len(newLines) {
		hunkNewEnd = len(newLines)
	}
	oldCount := hunkOldEnd - hunkOldStart
	newCount := hunkNewEnd - hunkNewStart
	oldStart1 := hunkOldStart + 1
	if oldCount == 0 {
		oldStart1 = hunkOldStart
	}
	newStart1 := hunkNewStart + 1
	if newCount == 0 {
		newStart1 = hunkNewStart
	}
	fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", oldStart1, oldCount, newStart1, newCount)
	for i := hunkOldStart; i < prefix; i++ {
		fmt.Fprintf(&b, " %s\n", oldLines[i])
	}
	for i := prefix; i < oldEnd; i++ {
		fmt.Fprintf(&b, "-%s\n", oldLines[i])
	}
	for i := prefix; i < newEnd; i++ {
		fmt.Fprintf(&b, "+%s\n", newLines[i])
	}
	for i := oldEnd; i < hunkOldEnd; i++ {
		fmt.Fprintf(&b, " %s\n", oldLines[i])
	}
	return b.String()
}

func splitDiffLines(data []byte, present bool) []string {
	if !present || len(data) == 0 {
		return nil
	}
	s := strings.TrimSuffix(string(data), "\n")
	return strings.Split(s, "\n")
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
