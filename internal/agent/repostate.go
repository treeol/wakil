package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/treeol/wakil/internal/auth"
	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/exec"
	"github.com/treeol/wakil/internal/proxy"
	wtools "github.com/treeol/wakil/internal/tools"
)

// RepoState is the persisted record of the last terminal settings used in a
// given workspace (repo/folder). It lives in a centralized per-user store
// (not the repo itself) so it never risks being committed, and so it works
// identically whether the workspace is trusted or untrusted.
//
// Deliberately absent: AllowDestructive (the /auto destructive grant) and
// any external-backend consent state. Neither has a field here, so no code
// path can accidentally serialize or restore them — the exclusion is
// structural, not just call-site discipline.
type RepoState struct {
	SchemaVersion int       `json:"schema_version"`
	Workspace     string    `json:"workspace"`
	EndpointName  string    `json:"endpoint_name,omitempty"`
	UpdatedAt     time.Time `json:"updated_at"`

	Model            string `json:"model,omitempty"`
	Backend          string `json:"backend,omitempty"`
	SubagentEndpoint string `json:"subagent_endpoint,omitempty"`
	SubagentModel    string `json:"subagent_model,omitempty"`
	// ReaderModel / ReaderDisabled persist the /model reader session
	// override (0.8.24). Endpoint-independent: the reader runs on the
	// active endpoint whatever it is, so these restore outside the
	// endpointMatches guard like submodel.
	ReaderModel    string `json:"reader_model,omitempty"`
	ReaderEndpoint string `json:"reader_endpoint,omitempty"`
	ReaderDisabled bool   `json:"reader_disabled,omitempty"`
	// WriterModel / WriterDisabled persist the /model writer session override.
	WriterModel    string `json:"writer_model,omitempty"`
	WriterEndpoint string `json:"writer_endpoint,omitempty"`
	WriterDisabled bool   `json:"writer_disabled,omitempty"`
	RawTools       bool   `json:"raw_tools,omitempty"`
	ContextMode    string `json:"context_mode,omitempty"`
	PromptMode     string `json:"prompt_mode,omitempty"`

	// MaxParallelSubagents persists the /maxpar session override (0 = not set;
	// the config default is used). Restored outside the endpointMatches guard
	// because maxpar is endpoint-independent.
	MaxParallelSubagents int `json:"max_parallel_subagents,omitempty"`

	// AutoApprove is restored in the TUI only. cmd/wakil/run.go never reads
	// or writes this field — see RestoreRepoState's doc comment.
	AutoApprove bool `json:"auto_approve,omitempty"`

	// InfoPanelOpen persists the TUI info panel's open/closed state (WP-9.1).
	// TUI-only, like AutoApprove — headless run.go never reads it.
	InfoPanelOpen bool `json:"info_panel_open,omitempty"`

	// MashuraPanels persists the /mashura panel configuration (TUI-only, not
	// restored in headless). Each entry mirrors config.MashuraPanelConfig.
	MashuraPanels map[string]config.MashuraPanelConfig `json:"mashura_panels,omitempty"`

	// MashuraToolPanels persists the tool→panel mappings.
	MashuraToolPanels map[string]string `json:"mashura_tool_panels,omitempty"`

	// MashuraDefaultModel persists the /mashura model setting.
	MashuraDefaultModel string `json:"mashura_default_model,omitempty"`

	// MashuraMaxTokens persists the /mashura maxtokens setting.
	MashuraMaxTokens int `json:"mashura_max_tokens,omitempty"`

	// MashuraTimeoutSeconds persists the /mashura timeout setting.
	MashuraTimeoutSeconds int `json:"mashura_timeout_seconds,omitempty"`

	// CounselMode persists the /counsel mode (auto|suggest|off).
	CounselMode string `json:"counsel_mode,omitempty"`

	// MaxCounsel persists the /counsel auto-mode cap (max calls per turn).
	// Zero means no user-set cap (the default applies). A deliberate 0 is
	// persisted as MaxCounselCapSet=true with MaxCounsel == 0.
	MaxCounsel       int  `json:"max_counsel,omitempty"`
	MaxCounselCapSet bool `json:"max_counsel_set,omitempty"`

	// SkillCreation persists the /skill-creation mode for this repo
	// (off|on|auto|auto-mashura; "" = use the config default).
	SkillCreation string `json:"skill_creation,omitempty"`

	// ReasoningEffort persists the /thinking effort level ("" = not set).
	// See app.go's ReasoningEffort field for valid values.
	ReasoningEffort string `json:"reasoning_effort,omitempty"`

	// ReasoningMaxTokens persists the /thinking max_tokens budget (0 = not set).
	ReasoningMaxTokens int `json:"reasoning_max_tokens,omitempty"`

	// EffectiveCtxMaxChars persists the /maxctx session override. nil = not set
	// (use config default); pointer to 0 = explicitly disabled (no cap); >0 =
	// cap at this many chars. Pointer is needed because 0 is a valid value
	// (disabled) and must be distinguishable from "not set". Restored outside
	// the endpointMatches guard — it's endpoint-independent.
	EffectiveCtxMaxChars *int `json:"effective_ctx_max_chars,omitempty"`

	// ZDR is the per-repo zero-data-retention override (/zdr on|off|auto;
	// "" = use the user config). The data policy's committed-project-config
	// analogue — a cloned repo must never be able to set this — lives only
	// here, on the user's side, keyed by the workspace.
	ZDR string `json:"zdr,omitempty"`

	// Region is the per-repo OpenRouter region override (/region eu|us|off;
	// "" = use the user config).
	Region string `json:"openrouter_region,omitempty"`

	// MashuraLevel is the per-repo Mashūra level override
	// (/mashura off|low|medium|high; "" = use the config level). Stored
	// only here, never in the repository — a cloned repo must never be able
	// to set it.
	MashuraLevel string `json:"mashura_level,omitempty"`

	// Network is the per-repo hisn network mode override (/network open|host;
	// "" = use the user config). Stored only here, never in the repository
	// — a cloned repo must never be able to widen the network. "open"
	// narrows; "host" removes the override (back to the config default).
	Network string `json:"network,omitempty"`
}

const repoStateSchemaVersion = 1

// NewHTTPClientForEndpoint returns an HTTP client suitable for SSE streaming.
// It sets only ResponseHeaderTimeout so stalls before the first response byte
// are caught, while allowing live streams to run as long as needed. Reasoning
// endpoints can pause longer before sending response headers, so they get 90s
// while others stay at 30s for fast failover.
func NewHTTPClientForEndpoint(ep config.EndpointConfig, cfg config.Config) *http.Client {
	var tr *http.Transport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
		tr = dt.Clone()
	} else {
		tr = &http.Transport{}
	}
	if isReasoningModelOrEndpoint(ep, cfg) {
		tr.ResponseHeaderTimeout = 90 * time.Second
	} else {
		tr.ResponseHeaderTimeout = 30 * time.Second
	}
	return &http.Client{Transport: tr}
}

func isReasoningModelOrEndpoint(ep config.EndpointConfig, cfg config.Config) bool {
	if ep.Kind == config.EndpointKindGoogle {
		return true
	}
	if cfg.ReasoningBudgetTokens > 0 {
		return true
	}
	effort := strings.ToLower(strings.TrimSpace(cfg.ThinkEffort))
	if effort != "" && effort != "off" && effort != "none" {
		return true
	}
	if cfg.ThinkExplicit && effort != "off" && effort != "none" {
		return true
	}
	model := strings.ToLower(ep.Model)
	for _, marker := range []string{
		"r1", "o1", "o3", "o4", "qwq", "reasoner", "thinking", "claude-3-7-sonnet",
	} {
		if strings.Contains(model, marker) {
			return true
		}
	}
	return false
}

// rebindClientForEndpoint updates every endpoint-derived field on client.
// OAuth is validated BEFORE any mutation so a failure leaves client intact.
func rebindClientForEndpoint(client *proxy.Client, cfg config.Config, epName string, ep config.EndpointConfig, effectiveModel string) error {
	var src *auth.PersistingTokenSource
	isOAuth := config.EffectiveAuthMode(ep) == config.AuthModeOAuth
	if isOAuth {
		var err error
		src, err = auth.NewTokenSourceForEndpoint(cfg, epName, ep)
		if err != nil {
			return err
		}
	}
	if client == nil {
		return nil
	}
	client.BaseURL = strings.TrimRight(ep.BaseURL, "/")
	client.Kind = ep.Kind
	client.Model = effectiveModel
	client.ConfiguredModel = effectiveModel
	client.Temperature = ep.Temperature
	client.TopP = ep.TopP
	client.MaxTokens = ep.MaxTokens
	client.CachePrompt = ep.CachePrompt
	client.ToolChoice = ep.ToolChoice
	client.CacheControl = ep.CacheControl
	client.AppTitle = ep.AppTitle
	client.ProviderOnly = ep.ProviderOnly
	epForTimeout := ep
	if effectiveModel != "" {
		epForTimeout.Model = effectiveModel
	}
	client.HTTP = NewHTTPClientForEndpoint(epForTimeout, cfg)
	if isOAuth {
		client.AuthSource = src.Header
		client.AuthHeader = ""
	} else {
		client.AuthSource = nil
		client.AuthHeader = cfg.AuthHeader()
	}
	return nil
}

// SnapshotProbeConfig captures current cfg, HTTP client and endpoint gen.
func (a *App) SnapshotProbeConfig() (config.Config, *http.Client, uint64) {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	cfg := a.Cfg
	var hc *http.Client
	if a.Client != nil {
		hc = a.Client.HTTP
	}
	return cfg, hc, a.endpointGen.Load()
}

func filterNoMemoryTools(tools []proxy.Tool, noMemory bool) []proxy.Tool {
	if !noMemory {
		return tools
	}
	memNames := make(map[string]bool)
	for _, t := range wtools.MemoryTools() {
		memNames[t.Function.Name] = true
	}
	filtered := make([]proxy.Tool, 0, len(tools))
	for _, t := range tools {
		if !memNames[t.Function.Name] {
			filtered = append(filtered, t)
		}
	}
	return filtered
}

// reconcileToolsAndModulesLocked rebuilds Tools/Modules under stateMu.
func (a *App) reconcileToolsAndModulesLocked() {
	cwd := ""
	if a.Exec != nil {
		cwd = a.Exec.Cwd()
	}
	if ContextModulesEnabled(a.Cfg) {
		tools, reg := BuildToolsWithModules(a.Cfg, cwd, a.MCP, a.MashuraLevelOverride)
		a.Tools = filterNoMemoryTools(tools, a.noMemory)
		a.Modules = reg
	} else {
		tools := BuildTools(a.Cfg, cwd, a.MCP, a.MashuraLevelOverride)
		a.Tools = filterNoMemoryTools(tools, a.noMemory)
		a.Modules = nil
	}
}

// ReconcileToolsAndModules rebuilds tools/modules and re-registers MCP modules.
func (a *App) ReconcileToolsAndModules() {
	a.stateMu.Lock()
	a.reconcileToolsAndModulesLocked()
	mcp := a.MCP
	hasModules := a.Modules != nil
	a.stateMu.Unlock()
	if hasModules && mcp != nil {
		a.RegisterMCPModules(mcp)
	}
}

// repoStateDir is where per-workspace terminal settings live:
// $WAKIL_REPO_STATE_DIR, else $XDG_DATA_HOME/wakil/repo-state, else
// ~/.local/share/wakil/repo-state. Mirrors sessionsDir()'s resolution order.
func repoStateDir() string {
	return resolveDataDir("WAKIL_REPO_STATE_DIR", "repo-state")
}

// repoStateKey resolves ws to a stable, absolute, symlink-evaluated form and
// returns its SHA-256 hex digest for use as a filename. Falls back to Abs
// alone when EvalSymlinks fails (e.g. the directory doesn't exist yet) so a
// missing/racy path never breaks keying — both LoadRepoState and
// updateRepoState route through this single function so they always agree.
// Returns "" for an empty ws (callers treat that as "persistence disabled").
//
// Delegates to workspaceKey (workspace.go), the same canonicalization used
// for session workspace-scoping, so repo-state and session filtering always
// agree on what folder a path belongs to.
func repoStateKey(ws string) string {
	return workspaceKey(ws)
}

func repoStatePath(ws string) string {
	key := repoStateKey(ws)
	if key == "" {
		return ""
	}
	dir := repoStateDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, key+".json")
}

// LoadRepoState returns the stored settings for workspace ws, or (nil, nil)
// if there is nothing to restore: no ws, no file, or a file that fails a
// sanity check (wrong/missing schema version, workspace mismatch after
// re-resolution, or malformed JSON). None of those are treated as hard
// errors — a corrupted or stale repo-state file must never block startup.
func LoadRepoState(ws string) (*RepoState, error) {
	path := repoStatePath(ws)
	if path == "" {
		return nil, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, nil //nolint:nilerr // unreadable file is treated as absent, not fatal
	}
	var st RepoState
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, nil //nolint:nilerr // corrupt file is treated as absent, not fatal
	}
	if st.SchemaVersion != repoStateSchemaVersion {
		return nil, nil
	}
	// Workspace mismatch check: the stored Workspace field should match the
	// requested workspace after canonicalization. An old record with an empty
	// Workspace (pre-dating workspace recording) is allowed through for
	// backward compatibility — updateRepoState will backfill it on the next
	// write. This prevents a stale file from one workspace silently applying
	// to another (e.g. after a path rename or a copied state directory).
	if st.Workspace != "" && workspaceKey(st.Workspace) != workspaceKey(ws) {
		return nil, nil //nolint:nilerr // mismatched workspace is treated as absent
	}
	return &st, nil
}

// repoStateUpdateMu serializes updateRepoState calls so concurrent RPC
// handlers don't lose updates by loading the same old file, mutating
// different fields, and overwriting each other. Atomic rename prevents
// corruption but not lost updates; this mutex closes that gap.
var repoStateUpdateMu sync.Mutex

// updateRepoState loads the existing repo-state for ws (or starts a fresh
// one), applies mutate to change only the field(s) the caller just set, and
// writes the result back using a crash-durable atomic write (temp file + fsync
// + rename, same pattern as WriteSession). mutate must set fields from values
// already in the caller's scope — never by reading them back from other App
// state — so an unrelated setting is never accidentally re-snapshotted (see
// repo-state-plan.md fix #1). No-ops silently when ws is empty. Best-effort:
// errors are returned for callers that want to know, but callers in the TUI
// command path ignore them (a failed save must never interrupt the session).
func updateRepoState(ws string, mutate func(*RepoState)) error {
	if ws == "" {
		return nil
	}
	repoStateUpdateMu.Lock()
	defer repoStateUpdateMu.Unlock()
	st, err := LoadRepoState(ws)
	if err != nil {
		return err
	}
	if st == nil {
		st = &RepoState{SchemaVersion: repoStateSchemaVersion, Workspace: ws}
	}
	mutate(st)
	st.SchemaVersion = repoStateSchemaVersion
	st.Workspace = ws
	st.UpdatedAt = time.Now()

	dir := repoStateDir()
	if dir == "" {
		return errors.New("cannot determine repo-state directory")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return atomicWriteJSON(repoStatePath(ws), st)
}

// RestoreRepoStateResult carries the literal values RestoreRepoState applied
// this run, so the caller can re-resolve context limits using the exact
// strings ApplyModelOverride/SelectedBackend received — never by reading
// back through App state afterward. That distinction matters because
// ApplyModelOverride clears App.SelectedModel to "" for openai-kind
// endpoints; reading it back post-restore would silently probe context
// limits with an empty model string.
type RestoreRepoStateResult struct {
	Note     string // human-readable summary of what was restored, or "" if nothing applied
	Endpoint string // literal endpoint name restored, or "" if none
	Model    string // literal model string applied, or "" if none
	Backend  string // literal backend name applied, or "" if none
}

// RestoreRepoStateRead loads repo-state from disk. Pure I/O — no App
// mutation, no lock. Used by the bootstrap path to separate the I/O step
// from the locked apply step (Phase 7 split).
func RestoreRepoStateRead(app *App) (*RepoState, error) {
	return LoadRepoState(app.SessionWorkspace())
}

// RestoreRepoStateApply applies repo-state to App under stateMu.Lock.
// Returns RestoreRepoStateResult with literal model/backend strings so
// the caller can resolve context limits using the exact strings that
// were actually applied (not raw RepoState values that may have been
// skipped by eligibility guards).
//
// Model/backend writes use applyModelOverrideLocked (assumes stateMu held)
// and a direct SelectedBackend write (under the held lock). AutoApprove
// uses the atomic SetAutoApprove (safe under stateMu — it doesn't
// re-acquire stateMu). All endpoint-independent writes are direct field
// writes under the held lock (same as restoreEndpointIndependentLocked).
//
// The caller is responsible for resolving and installing context limits
// AFTER Apply, using result.Model and result.Backend — only those values
// were actually applied. Use app.SetCtxLimit(cl) for the locked write.
func RestoreRepoStateApply(app *App, st *RepoState) RestoreRepoStateResult {
	if st == nil {
		// No saved state for this workspace: the --think CLI flag still applies.
		return app.applyThinkFlagOnly()
	}
	var applied []string
	var result RestoreRepoStateResult
	var reconciledMashura bool
	var mcpToRegister *MCPManager

	app.stateMu.Lock()
	defer func() {
		app.stateMu.Unlock()
		if reconciledMashura && mcpToRegister != nil {
			app.RegisterMCPModules(mcpToRegister)
		}
	}()

	// A model/backend string recorded under one endpoint is meaningless sent
	// to another (different auth, different model namespace) — skip both
	// when the active endpoint has changed since the state was written,
	// UNLESS neither endpoint nor model was explicitly forced for this invocation
	// and the saved endpoint is configured in app.Cfg.Endpoints.
	endpointMatches := st.EndpointName == "" || st.EndpointName == app.Cfg.EndpointName
	if !endpointMatches && !app.Cfg.EndpointExplicit && !app.Cfg.ModelExplicit && st.EndpointName != "" {
		if ep, found := app.Cfg.Endpoints[st.EndpointName]; found {
			effectiveModel := ep.Model
			if st.Model != "" {
				effectiveModel = st.Model
			}
			if ep.Kind == "" {
				ep.Kind = config.EndpointKindOpenAI
			}
			if ep.Kind == config.EndpointKindGoogle && ep.BaseURL == "" {
				ep.BaseURL = config.DefaultGoogleBaseURL
			}
			if ep.BaseURL != "" && (ep.Kind == config.EndpointKindIlmProxy || effectiveModel != "") {
				nextCfg := app.Cfg
				nextCfg.Endpoint = ep
				nextCfg.Endpoint.Model = effectiveModel
				nextCfg.EndpointName = st.EndpointName
				nextCfg.BaseURL = ep.BaseURL
				nextCfg.Model = effectiveModel
				if err := rebindClientForEndpoint(app.Client, nextCfg, st.EndpointName, ep, effectiveModel); err != nil && app.Client != nil {
					applied = append(applied, fmt.Sprintf("endpoint=%s skipped (%v)", st.EndpointName, err))
				} else {
					app.Cfg = nextCfg
					app.endpointGen.Add(1)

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
					endpointMatches = true
					result.Endpoint = st.EndpointName
					applied = append(applied, "endpoint="+st.EndpointName)

					if effectiveModel != "" {
						result.Model = effectiveModel
						applied = append(applied, "model="+effectiveModel)
					}
				}
			}
		}
	}

	if endpointMatches && result.Model == "" {
		if !app.Cfg.ModelExplicit && st.Model != "" {
			app.applyModelOverrideLocked(st.Model)
			result.Model = st.Model
			applied = append(applied, "model="+st.Model)
		}
		if st.Backend != "" && app.Cfg.ActiveEndpoint().Kind == config.EndpointKindIlmProxy {
			app.SelectedBackend = st.Backend
			result.Backend = st.Backend
			applied = append(applied, "backend="+st.Backend)
		}
	}

	applied = append(applied, app.restoreEndpointIndependentLocked(st)...)
	if st.MashuraLevel != "" && config.IsMashuraLevel(st.MashuraLevel) {
		reconciledMashura = app.Modules != nil && app.MCP != nil
		mcpToRegister = app.MCP
	}

	if len(applied) > 0 {
		result.Note = "repo-state: restored " + strings.Join(applied, ", ") +
			" (folder: " + app.SessionWorkspace() + ") — /repostate to inspect or clear"
	}
	return result
}

// RestoreRepoStateResumeApply applies endpoint-independent settings from
// repo-state under stateMu.Lock. Unlike RestoreRepoStateApply, it skips
// model/backend changes to avoid silently changing the model mid-transcript
// of a resumed session.
func RestoreRepoStateResumeApply(app *App, st *RepoState) RestoreRepoStateResult {
	if st == nil {
		// No saved state for this workspace: the --think CLI flag still applies
		// (it does on /new; /resume must honour it too).
		return app.applyThinkFlagOnly()
	}
	var reconciledMashura bool
	var mcpToRegister *MCPManager

	app.stateMu.Lock()
	defer func() {
		app.stateMu.Unlock()
		if reconciledMashura && mcpToRegister != nil {
			app.RegisterMCPModules(mcpToRegister)
		}
	}()

	var applied []string
	var result RestoreRepoStateResult

	applied = append(applied, app.restoreEndpointIndependentLocked(st)...)
	if st.MashuraLevel != "" && config.IsMashuraLevel(st.MashuraLevel) {
		reconciledMashura = app.Modules != nil && app.MCP != nil
		mcpToRegister = app.MCP
	}

	if len(applied) > 0 {
		result.Note = "repo-state (resume): restored " + strings.Join(applied, ", ") +
			" (folder: " + app.SessionWorkspace() + ")"
	}
	return result
}

// RestoreRepoState applies the stored settings for app's workspace, subject
// to this-run precedence: an explicit --model/ILM_MODEL always beats a
// restored model (app.Cfg.ModelExplicit), and an explicit --auto always
// beats a restored auto-approve state (app.Cfg.AutoExplicit). Must be called
// strictly after app is fully constructed (it reads app.Cfg.EndpointName,
// app.SessionWorkspace(), etc.) and only on a fresh conversation — callers
// resuming a saved session (--resume/--resume-id) must skip this entirely,
// so a remembered folder preference never silently changes the model or
// backend mid-transcript of a session that predates it.
//
// AutoApprove restore is meaningful only in the interactive TUI: headless
// wakil run never routes tool confirmation through App.AutoApprove (it
// checks RunFlags.Auto directly in headlessConfirmer — see cmd/wakil/run.go),
// so cmd/wakil/run.go must never call this function. Restoring AutoApprove
// there would silently create a new unattended-approval path that bypasses
// --auto. This function does not itself distinguish TUI from headless
// callers; the constraint is enforced by never wiring this call into
// cmd/wakil/run.go, not by a runtime check here.
//
// AllowDestructive is never touched — RepoState has no field for it.
//
// Backward-compatible wrapper: Read + Apply (no ctxLimit). Callers that
// need the network probe (bootstrap_tui) should use
// RestoreRepoStateRead + ResolveContextLimitForBackendModel +
// RestoreRepoStateApply directly.
func RestoreRepoState(app *App) RestoreRepoStateResult {
	st, err := RestoreRepoStateRead(app)
	if err != nil || st == nil {
		// Even with no saved state, apply the --think CLI flag so it works
		// on a fresh workspace.
		return app.applyThinkFlagOnly()
	}
	return RestoreRepoStateApply(app, st)
}

// restoreEndpointIndependentLocked applies endpoint-independent settings
// from the repo-state to the App. Caller MUST hold stateMu.Lock.
// These are settings that don't depend on which endpoint is active and are
// safe to restore on both fresh conversations and resume.
// Returns the list of applied settings for the restore summary.
//
// SetAutoApprove is atomic (consent atomic.Value), not stateMu — safe to
// call under stateMu since it doesn't re-acquire stateMu.
func (a *App) restoreEndpointIndependentLocked(st *RepoState) []string {
	var applied []string

	// Atomic (endpoint, model) pairs: an invalid endpoint discards its model too.
	if st.SubagentEndpoint != "" {
		if _, err := a.Cfg.NormalizeEndpoint(st.SubagentEndpoint); err == nil {
			a.SubagentEndpointOverride = st.SubagentEndpoint
			applied = append(applied, "subagent="+st.SubagentEndpoint)
			if st.SubagentModel != "" {
				a.SubagentModelOverride = st.SubagentModel
				applied = append(applied, "submodel="+st.SubagentModel)
			}
		} else {
			applied = append(applied, fmt.Sprintf("subagent=%s skipped (unknown endpoint)", st.SubagentEndpoint))
		}
	} else if st.SubagentModel != "" {
		a.SubagentModelOverride = st.SubagentModel
		applied = append(applied, "submodel="+st.SubagentModel)
	}
	if st.ReaderDisabled {
		a.ReaderDisabled = true
		applied = append(applied, "reader=off")
	} else if st.ReaderEndpoint != "" {
		if _, err := a.Cfg.NormalizeEndpoint(st.ReaderEndpoint); err == nil {
			a.ReaderEndpointOverride = st.ReaderEndpoint
			applied = append(applied, "reader-endpoint="+st.ReaderEndpoint)
			if st.ReaderModel != "" {
				a.ReaderModelOverride = st.ReaderModel
				applied = append(applied, "reader-model="+st.ReaderModel)
			}
		} else {
			applied = append(applied, fmt.Sprintf("reader=%s skipped (unknown endpoint)", st.ReaderEndpoint))
		}
	} else if st.ReaderModel != "" {
		a.ReaderModelOverride = st.ReaderModel
		applied = append(applied, "reader-model="+st.ReaderModel)
	}
	if st.WriterDisabled {
		a.WriterDisabled = true
		applied = append(applied, "writer=off")
	} else if st.WriterEndpoint != "" {
		if _, err := a.Cfg.NormalizeEndpoint(st.WriterEndpoint); err == nil {
			a.WriterEndpointOverride = st.WriterEndpoint
			applied = append(applied, "writer-endpoint="+st.WriterEndpoint)
			if st.WriterModel != "" {
				a.WriterModelOverride = st.WriterModel
				applied = append(applied, "writer-model="+st.WriterModel)
			}
		} else {
			applied = append(applied, fmt.Sprintf("writer=%s skipped (unknown endpoint)", st.WriterEndpoint))
		}
	} else if st.WriterModel != "" {
		a.WriterModelOverride = st.WriterModel
		applied = append(applied, "writer-model="+st.WriterModel)
	}

	// MaxParallelSubagents: 0 = not persisted → keep the config default.
	if st.MaxParallelSubagents > 0 {
		a.Cfg.MaxParallelSubagents = st.MaxParallelSubagents
		applied = append(applied, fmt.Sprintf("maxpar=%d", st.MaxParallelSubagents))
	}

	a.RawTools = st.RawTools // always applies; false is a valid restored value

	// Context mode: restored from repo state unless --context-mode was
	// explicitly passed this run (same guard as AutoExplicit for /auto).
	// Normalise "long" → "long-session" so the shorthand is accepted.
	if !a.Cfg.ContextModeExplicit && st.ContextMode != "" {
		if m, ok := config.NormalizeContextMode(st.ContextMode); ok {
			a.contextMode = m
			applied = append(applied, "context="+m)
		}
	}

	// Prompt mode: restored from repo state unless --prompt-mode was
	// explicitly passed this run. Normalises via NormalizePromptMode.
	if !a.Cfg.PromptModeExplicit && st.PromptMode != "" {
		if m, ok := config.NormalizePromptMode(st.PromptMode); ok {
			a.promptMode = m
			applied = append(applied, "prompt="+m)
		}
	}

	if !a.Cfg.AutoExplicit {
		if st.AutoApprove {
			a.SetAutoApprove(true)
			applied = append(applied, "auto=on")
		} else {
			a.SetAutoApprove(false)
		}
	}

	// Info panel visibility is TUI-only state; restore unconditionally (it's
	// endpoint-independent). No note — it's a quiet UI preference.
	a.InfoPanelOpen = st.InfoPanelOpen

	// /maxctx override: nil = not persisted → keep the config default.
	if st.EffectiveCtxMaxChars != nil {
		a.EffectiveCtxMaxCharsOverride = *st.EffectiveCtxMaxChars
		applied = append(applied, fmt.Sprintf("maxctx=%d", *st.EffectiveCtxMaxChars))
	}

	// Mashūra settings (TUI-only, endpoint-independent).
	// When the new config block is present it wins — EXCEPT the RepoState
	// fields themselves are restored into the legacy Cfg fields first (the
	// legacy fields are the internal representation when no block exists),
	// and derivation in LoadConfig already read config, never RepoState.
	// Skipping here would drop parameters the derivation left behind; so the
	// skip applies RepoState→Cfg only when the block is present, exactly as
	// before. (A derived block from config is indistinguishable from an
	// authored one at this point — both win over RepoState.)
	if a.Cfg.Mashura != nil {
		if len(st.MashuraPanels) > 0 || len(st.MashuraToolPanels) > 0 || st.MashuraDefaultModel != "" || st.MashuraMaxTokens > 0 || st.MashuraTimeoutSeconds > 0 {
			applied = append(applied, "mashura-legacy-repo ignored (config block present)")
		}
	} else {
		if len(st.MashuraPanels) > 0 {
			if a.Cfg.MashuraPanels == nil {
				a.Cfg.MashuraPanels = make(map[string]config.MashuraPanelConfig)
			}
			for name, panel := range st.MashuraPanels {
				a.Cfg.MashuraPanels[name] = panel
			}
			applied = append(applied, fmt.Sprintf("mashura-panels=%d", len(st.MashuraPanels)))
		}
		if len(st.MashuraToolPanels) > 0 {
			if a.Cfg.MashuraToolPanels == nil {
				a.Cfg.MashuraToolPanels = make(map[string]string)
			}
			for tool, panel := range st.MashuraToolPanels {
				a.Cfg.MashuraToolPanels[tool] = panel
			}
			applied = append(applied, "mashura-mappings")
		}
		if st.MashuraDefaultModel != "" {
			a.Cfg.OracleModel = st.MashuraDefaultModel
			applied = append(applied, "mashura-model="+st.MashuraDefaultModel)
		}
		if st.MashuraMaxTokens > 0 {
			a.Cfg.OracleMaxTokens = st.MashuraMaxTokens
			applied = append(applied, fmt.Sprintf("mashura-maxtokens=%d", st.MashuraMaxTokens))
		}
		if st.MashuraTimeoutSeconds > 0 {
			a.Cfg.OracleTimeoutSeconds = st.MashuraTimeoutSeconds
			applied = append(applied, fmt.Sprintf("mashura-timeout=%d", st.MashuraTimeoutSeconds))
		}
	}

	// Counsel mode (endpoint-independent).
	if st.CounselMode != "" {
		a.CounselMode = st.CounselMode
		applied = append(applied, "counsel="+st.CounselMode)
	}
	if st.MaxCounsel > 0 {
		a.MaxCounsel = st.MaxCounsel
		a.CounselMaxSet = true
		applied = append(applied, fmt.Sprintf("counsel-cap=%d", st.MaxCounsel))
	} else if st.MaxCounselCapSet {
		a.MaxCounsel = 0
		a.CounselMaxSet = true
		applied = append(applied, "counsel-cap=0")
	}
	if st.SkillCreation != "" && config.ValidSkillCreationMode(st.SkillCreation) {
		a.skillCreate.repoMode = st.SkillCreation
		applied = append(applied, "skill-creation="+st.SkillCreation)
	}

	// /thinking reasoning settings (endpoint-independent — the reasoning
	// parameter is sent to whatever endpoint is active, though only
	// kind=openai endpoints targeting OpenRouter or a reasoning-capable server
	// will act on it).
	if st.ReasoningEffort != "" || st.ReasoningMaxTokens > 0 {
		a.ReasoningEffort = st.ReasoningEffort
		a.ReasoningMaxTokens = st.ReasoningMaxTokens
		if a.Client != nil {
			a.applyReasoningToClientLocked()
		}
		if st.ReasoningEffort != "" {
			note := "thinking=" + st.ReasoningEffort
			if st.ReasoningMaxTokens > 0 {
				note += fmt.Sprintf("(%d)", st.ReasoningMaxTokens)
			}
			applied = append(applied, note)
		} else {
			applied = append(applied, fmt.Sprintf("thinking=max_tokens:%d", st.ReasoningMaxTokens))
		}
	}

	// --think CLI flag overrides the restored repo-state value when explicitly
	// passed this run. "off" clears all reasoning settings; any other valid
	// effort level sets it. The flag is applied AFTER the repo-state restore so
	// it always wins over a saved preference.
	applied = append(applied, a.applyThinkFlagLocked()...)

	// Data policy per-repo overrides (endpoint-independent): the effective
	// switches are written into the session proxy client at the end of
	// restore, so every call path (main loop, subagents, Mashūra) enforces
	// the same policy from the first request.
	if st.ZDR != "" {
		if config.ValidateDataPolicy(st.ZDR, "off") == nil {
			a.ZDROverride = st.ZDR
			applied = append(applied, "zdr="+st.ZDR)
		}
	}
	if st.Region != "" {
		if config.ValidateDataPolicy("off", st.Region) == nil {
			a.RegionOverride = st.Region
			applied = append(applied, "region="+st.Region)
		}
	}
	if st.ZDR != "" || st.Region != "" {
		a.applyDataPolicyToClientLocked()
	}

	// Per-repo Mashūra level override (endpoint-independent, like zdr/region).
	if st.MashuraLevel != "" {
		if config.IsMashuraLevel(st.MashuraLevel) {
			a.MashuraLevelOverride = st.MashuraLevel
			a.reconcileToolsAndModulesLocked()
			applied = append(applied, "mashura-level="+st.MashuraLevel)
		}
	}

	// Per-repo hisn network mode override (endpoint-independent, like
	// zdr/region): "open" or "host", stored by /network. Any other value in an
	// old or hand-edited state file is ignored (no override), never applied.
	if st.Network == "open" || st.Network == "host" {
		a.NetworkOverride = st.Network
		a.invalidatePreambleLocked()
		if ns, ok := a.Exec.(exec.NetworkSetter); ok {
			ns.SetNetworkMode(st.Network)
		}
		applied = append(applied, "network="+st.Network)
	}

	return applied
}

// applyThinkFlagOnly applies just the --think CLI flag (taking stateMu) and
// returns the result with a note naming it; the zero result when --think was
// not passed. It is the whole restore when a workspace has no saved repo-state,
// for /new and /resume alike. It also applies the
// data policy (config defaults + any per-repo override already in memory).
func (a *App) applyThinkFlagOnly() RestoreRepoStateResult {
	a.stateMu.Lock()
	applied := a.applyThinkFlagLocked()
	a.applyDataPolicyToClientLocked()
	a.stateMu.Unlock()
	if len(applied) == 0 {
		return RestoreRepoStateResult{}
	}
	return RestoreRepoStateResult{Note: strings.Join(applied, ", ")}
}

// applyDataPolicyToClientLocked writes the effective data-policy switches
// (per-repo override if set, else user config) into the session proxy
// client, so every call path (main loop, subagents, Mashūra, aux) enforces
// the same policy from the next request. Caller MUST hold stateMu.Lock.
// It is a no-op when the session client is nil (headless construction).
func (a *App) applyDataPolicyToClientLocked() {
	if a.Client == nil {
		return
	}
	a.Client.SetDataPolicy(a.EffectiveZDR(), a.EffectiveRegion(), a.Cfg.TrustedLocalHosts)
}

// EffectiveZDR returns the per-repo override if set, else the user config.
func (a *App) EffectiveZDR() string {
	if a.ZDROverride != "" {
		return a.ZDROverride
	}
	if a.Cfg.ZDR != "" {
		return a.Cfg.ZDR
	}
	return "off"
}

// EffectiveRegion returns the per-repo override if set, else the user config.
func (a *App) EffectiveRegion() string {
	if a.RegionOverride != "" {
		return a.RegionOverride
	}
	if a.Cfg.Region != "" {
		return a.Cfg.Region
	}
	return "off"
}

// EffectiveNetwork returns the per-repo network override if set, else the user
// config. "host" is the default. A repo override of "host" is the user's
// explicit choice to switch back from an "open" config — it is stored on the
// user's side (RepoState), not in the repository, so it may widen.
func (a *App) EffectiveNetwork() string {
	if a.NetworkOverride != "" {
		return a.NetworkOverride
	}
	// Once the user has not set an override, an approved project "open" (which
	// narrows) is the effective mode until the next process start; an explicit
	// /network host (the override) wins over it.
	if a.projectNetworkOpen() {
		return "open"
	}
	if a.Cfg.Sandbox.Hisn.NetworkMode == "open" {
		return "open"
	}
	return "host"
}

// applyThinkFlagLocked applies the --think CLI flag to the session's reasoning
func (a *App) applyThinkFlagLocked() []string {
	if !a.Cfg.ThinkExplicit || a.Cfg.ThinkEffort == "" {
		return nil
	}
	if a.Cfg.ThinkEffort == "off" || a.Cfg.ThinkEffort == "none" {
		a.ReasoningEffort = "none"
		a.ReasoningMaxTokens = 0
		return []string{"thinking=off (--think)"}
	}
	a.ReasoningEffort = strings.ToLower(a.Cfg.ThinkEffort)
	a.ReasoningMaxTokens = 0
	return []string{"thinking=" + a.ReasoningEffort + " (--think)"}
}

// SaveRepoState is a thin convenience wrapper for command handlers that only
// need to patch one or two fields. Prefer calling updateRepoState directly
// when a command needs to set multiple related fields atomically (e.g.
// /backend setting both Backend and Model in one write).
//
// Exported so the TUI can persist the deferred /auto grant at apply time
// (Phase B: mid-turn /auto). The mutate callback receives the RepoState and
// patches the relevant fields; the write is best-effort (errors swallowed).
func (a *App) SaveRepoState(mutate func(*RepoState)) {
	_ = updateRepoState(a.SessionWorkspace(), mutate)
}

// saveRepoState is the unexported alias for in-package callers.
func (a *App) saveRepoState(mutate func(*RepoState)) {
	a.SaveRepoState(mutate)
}

// ClearRepoState deletes the stored settings for app's workspace, if any.
// Used by /repostate clear. Never errors on a missing file. Takes the
// repoStateUpdateMu so it can't race with a concurrent updateRepoState.
func ClearRepoState(app *App) error {
	path := repoStatePath(app.SessionWorkspace())
	if path == "" {
		return nil
	}
	repoStateUpdateMu.Lock()
	defer repoStateUpdateMu.Unlock()
	err := os.Remove(path)
	if err != nil && os.IsNotExist(err) {
		return nil
	}
	return err
}

// DescribeRepoState renders the /repostate (no-arg) output: the resolved
// workspace, where its state file would live, and its stored contents (or a
// note that none exist yet).
func DescribeRepoState(app *App) string {
	ws := app.SessionWorkspace()
	if ws == "" {
		return "repo-state: no workspace resolved for this session (nothing to persist)"
	}
	path := repoStatePath(ws)
	st, err := LoadRepoState(ws)
	if err != nil || st == nil {
		return "repo-state: none yet for " + ws + "\n  (would be written to " + path + ")"
	}
	var b strings.Builder
	b.WriteString("repo-state for " + ws + ":\n")
	b.WriteString("  file: " + path + "\n")
	b.WriteString("  updated: " + st.UpdatedAt.Format("2006-01-02 15:04:05") + "\n")
	if st.EndpointName != "" {
		b.WriteString("  endpoint: " + st.EndpointName + "\n")
	}
	if st.Model != "" {
		b.WriteString("  model: " + st.Model + "\n")
	}
	if st.Backend != "" {
		b.WriteString("  backend: " + st.Backend + "\n")
	}
	if st.SubagentEndpoint != "" {
		b.WriteString("  subagent endpoint: " + st.SubagentEndpoint + "\n")
	}
	if st.SubagentModel != "" {
		b.WriteString("  subagent model: " + st.SubagentModel + "\n")
	}
	if st.MaxParallelSubagents > 0 {
		b.WriteString(fmt.Sprintf("  max parallel subagents: %d\n", st.MaxParallelSubagents))
	}
	if st.ReasoningEffort != "" || st.ReasoningMaxTokens > 0 {
		line := "  thinking:"
		if st.ReasoningEffort != "" {
			line += " effort=" + st.ReasoningEffort
		}
		if st.ReasoningMaxTokens > 0 {
			line += fmt.Sprintf(" max_tokens=%d", st.ReasoningMaxTokens)
		}
		b.WriteString(line + "\n")
	}
	if st.SkillCreation != "" {
		b.WriteString("  skill creation: " + st.SkillCreation + "\n")
	}
	if st.RawTools {
		b.WriteString("  raw tools: on\n")
	}
	if st.ContextMode != "" {
		b.WriteString("  context mode: " + st.ContextMode + "\n")
	}
	if st.PromptMode != "" {
		b.WriteString("  prompt mode: " + st.PromptMode + "\n")
	}
	if st.AutoApprove {
		b.WriteString("  auto: on\n")
	}
	if st.ZDR != "" {
		b.WriteString("  zdr: " + st.ZDR + "\n")
	}
	if st.Region != "" {
		b.WriteString("  region: " + st.Region + "\n")
	}
	if st.InfoPanelOpen {
		b.WriteString("  info panel: open\n")
	}
	if st.ReaderDisabled {
		b.WriteString("  reader: off\n")
	} else {
		if st.ReaderEndpoint != "" {
			b.WriteString("  reader endpoint: " + st.ReaderEndpoint + "\n")
		}
		if st.ReaderModel != "" {
			b.WriteString("  reader model: " + st.ReaderModel + "\n")
		}
	}
	if st.WriterDisabled {
		b.WriteString("  writer: off\n")
	} else {
		if st.WriterEndpoint != "" {
			b.WriteString("  writer endpoint: " + st.WriterEndpoint + "\n")
		}
		if st.WriterModel != "" {
			b.WriteString("  writer model: " + st.WriterModel + "\n")
		}
	}
	if st.EffectiveCtxMaxChars != nil {
		if *st.EffectiveCtxMaxChars == 0 {
			b.WriteString("  maxctx: 0 (disabled)\n")
		} else {
			b.WriteString(fmt.Sprintf("  maxctx: %d\n", *st.EffectiveCtxMaxChars))
		}
	}
	if st.MashuraLevel != "" {
		b.WriteString("  mashura level: " + st.MashuraLevel + "\n")
	}
	if len(st.MashuraPanels) > 0 {
		b.WriteString(fmt.Sprintf("  mashura panels: %d\n", len(st.MashuraPanels)))
	}
	if len(st.MashuraToolPanels) > 0 {
		b.WriteString(fmt.Sprintf("  mashura tool panels: %d\n", len(st.MashuraToolPanels)))
	}
	if st.MashuraDefaultModel != "" {
		b.WriteString("  mashura model: " + st.MashuraDefaultModel + "\n")
	}
	if st.MashuraMaxTokens > 0 {
		b.WriteString(fmt.Sprintf("  mashura max tokens: %d\n", st.MashuraMaxTokens))
	}
	if st.MashuraTimeoutSeconds > 0 {
		b.WriteString(fmt.Sprintf("  mashura timeout: %ds\n", st.MashuraTimeoutSeconds))
	}
	if st.CounselMode != "" {
		b.WriteString("  counsel: " + st.CounselMode + "\n")
	}
	if st.MaxCounsel > 0 || st.MaxCounselCapSet {
		b.WriteString(fmt.Sprintf("  counsel cap: %d\n", st.MaxCounsel))
	}
	if st.Network != "" {
		b.WriteString("  network: " + st.Network + "\n")
	}
	b.WriteString("(/repostate clear to delete this file)")
	return b.String()
}
