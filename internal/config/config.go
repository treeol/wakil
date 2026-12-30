package config

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/treeol/wakil/internal/buildinfo"
	"github.com/treeol/wakil/internal/sandbox"
)

// Endpoint kinds. "openai" is a plain OpenAI-compatible chat-completions
// server (llama.cpp server, OpenRouter, vLLM…); "ilm-proxy" is the ilm proxy
// with its memory/grounding extensions (X-Ilm-* headers, metadata routing,
// model aliasing); "google" is a direct Google AI Studio endpoint.
const (
	EndpointKindOpenAI   = "openai"
	EndpointKindIlmProxy = "ilm-proxy"
	EndpointKindGoogle   = "google"
)

// DefaultGoogleBaseURL is the Google AI Studio base URL used when a
// kind="google" endpoint omits base_url.
const DefaultGoogleBaseURL = "https://generativelanguage.googleapis.com"

// IsDirectKind reports whether kind talks to a provider directly (no
// ilm proxy in between): "openai" and "google". "ilm-proxy" is not direct.
func IsDirectKind(kind string) bool { return kind == EndpointKindOpenAI || kind == EndpointKindGoogle }

// EndpointConfig is one named endpoint in the "endpoints" block.
//
// Kind defaults to "openai" when omitted. Model is REQUIRED for kind "openai"
// (it is the literal model string sent in every request); for kind "ilm-proxy"
// it defaults to the proxy alias "ilm". The sampling fields are pointers so
// "unset" is distinguishable from zero: unset fields are omitted from the
// request body entirely and the server's own defaults stay authoritative —
// Wakil never invents sampling defaults.
type EndpointConfig struct {
	Kind       string `json:"kind,omitempty"`        // "openai" (default) | "ilm-proxy" | "google"
	BaseURL    string `json:"base_url"`              // full URL, e.g. "http://llama-host:11400"
	Model      string `json:"model,omitempty"`       // required for kind=openai; defaults to "ilm" for kind=ilm-proxy
	AuthHeader string `json:"auth_header,omitempty"` // verbatim Authorization value; empty = fall back to api_key_env, then api_key
	// APIKeyEnv names an environment variable holding the API key. When the
	// variable is set the request carries "Authorization: Bearer <value>".
	// An explicit auth_header wins over it. The key itself never has to be
	// written to the config file. Written by `wakil init --key-env`.
	APIKeyEnv string `json:"api_key_env,omitempty"`
	// AuthMode selects the endpoint credential: "" | "api_key" (default,
	// static API key flow) or "oauth" (dynamic Bearer token from the OAuth
	// token store). See EffectiveAuthMode and the AuthMode* constants in
	// oauth.go.
	AuthMode string `json:"auth_mode,omitempty"`
	// OAuthProfile names the oauth_profiles entry used when AuthMode is
	// "oauth". Empty = the endpoint's own name, falling back to "default".
	OAuthProfile string   `json:"oauth_profile,omitempty"`
	Temperature  *float64 `json:"temperature,omitempty"`
	TopP         *float64 `json:"top_p,omitempty"`
	// MaxTokens is unset by default; kind=openai then falls back to a
	// client-side default (see proxy.Client.Stream) sized for reasoning
	// models. Set explicitly for models that need more (extended-thinking
	// hosted models can exhaust a low budget on thinking alone and return
	// finish_reason="length" with no content) or less (a small-context
	// local server).
	MaxTokens *int `json:"max_tokens,omitempty"`

	// CachePrompt is llama.cpp's non-standard "cache_prompt" hint, sent
	// verbatim when set. Not gated on Kind — kind=openai also covers
	// OpenRouter/vLLM, which don't understand this field — so it is an
	// explicit per-endpoint opt-in, pointer-typed like the sampling fields
	// above: unset omits the field entirely, never sends a literal false.
	CachePrompt *bool `json:"cache_prompt,omitempty"`

	// ToolChoice is the OpenAI Chat Completions "tool_choice" field, sent
	// verbatim when set. Unset omits the field entirely (server default
	// stays authoritative). Some OpenAI-compatible endpoints default
	// tool_choice to "none" while wakil's requests always carry tools —
	// for those endpoints (e.g. IO Intelligence by io.net) set "auto"
	// explicitly so tool calls fire.
	ToolChoice *string `json:"tool_choice,omitempty"`

	// CacheControl enables Anthropic-style prompt caching via cache_control
	// breakpoints on message content parts. When set, Stream injects two
	// ephemeral breakpoints on the wire copy of the request: one on
	// messages[0] (the day-stable preamble) and one on the last non-null-
	// content message. The stored transcript is never modified — decoration
	// is transient and per-request. Independent of CachePrompt (different
	// mechanisms, different providers); both may be set on the same endpoint.
	CacheControl *bool `json:"cache_control,omitempty"`

	// AppTitle is an OpenRouter app attribution header (X-Title).
	// Pointer-typed: nil = apply default ("wakil") for openrouter.ai hosts,
	// non-nil = use verbatim (including empty string to opt out of the header
	// entirely). Only sent for kind=openai endpoints; ilm-proxy is untouched.
	//
	// app_referer (HTTP-Referer) and app_categories (X-OpenRouter-Categories)
	// are NOT user-configurable: they are always the hardcoded defaults for
	// OpenRouter hosts, so wakil identifies itself consistently. The JSON keys
	// are silently ignored if present in a config file (Go's default unmarshal
	// behavior for unknown fields).
	AppTitle *string `json:"app_title,omitempty"`
	// ProviderOnly restricts OpenRouter routing to the listed provider
	// slugs (sent as provider.only). Empty/unset = no provider field
	// (OpenRouter sticky routing stays on). provider.order is never set.
	ProviderOnly []string `json:"provider_only,omitempty"`
}

// OutputMode is the typed TUI verbosity mode. A named type (not a raw string)
// keeps validation, rendering signatures, and JSON parsing consistent and avoids
// scattered literals.
type OutputMode string

const (
	// OutputModeDebug shows every conversation item, including transient
	// diagnostic notes and the live reasoning body. Default.
	OutputModeDebug OutputMode = "debug"
	// OutputModeSimple hides transient diagnostic notes and the live reasoning
	// body so only the most important info is shown (user prompts, final
	// answers, errors, confirmations, and other actionable/system notes).
	OutputModeSimple OutputMode = "simple"
)

// OutputModeIsValid reports whether v is a known output mode.
func OutputModeIsValid(v OutputMode) bool {
	switch v {
	case OutputModeDebug, OutputModeSimple:
		return true
	}
	return false
}

// ClipboardMode selects how TUI copy operations reach the system clipboard.
type ClipboardMode string

const (
	// ClipboardModeAuto (default) tries native clipboard tools first
	// (wl-copy/xclip/xsel/pbcopy/clip.exe) and falls back to OSC 52 when none
	// works. Note: OSC 52 delivery is unverifiable from the app — many
	// terminals and tmux configurations block it by default.
	ClipboardModeAuto ClipboardMode = "auto"
	// ClipboardModeNative only uses native clipboard tools; no OSC 52 escape
	// is ever emitted. Use when the terminal would otherwise echo stray OSC 52
	// payloads or when a local clipboard tool is known to work.
	ClipboardModeNative ClipboardMode = "native"
	// ClipboardModeOSC52 only emits OSC 52 (useful over SSH where no local
	// clipboard tool exists but the terminal supports the sequence).
	ClipboardModeOSC52 ClipboardMode = "osc52"
)

// ClipboardModeIsValid reports whether v is a known clipboard mode.
func ClipboardModeIsValid(v ClipboardMode) bool {
	switch v {
	case ClipboardModeAuto, ClipboardModeNative, ClipboardModeOSC52:
		return true
	}
	return false
}

// Prompt mode constants.
const (
	PromptModeFull = "full" // default: full system prompt always loaded
	PromptModeCore = "core" // core-only preamble; extension lazy-loaded on activation
)

// NormalizePromptMode normalises a raw prompt-mode string to one of the
// canonical constants (PromptModeFull or PromptModeCore). An empty string
// defaults to PromptModeFull. Returns the normalised mode and whether the
// input was valid.
func NormalizePromptMode(s string) (string, bool) {
	switch s {
	case "", PromptModeFull:
		return PromptModeFull, true
	case PromptModeCore:
		return PromptModeCore, true
	default:
		return "", false
	}
}

// Context mode constants.
const (
	ContextModeStandard    = "standard"     // full conversation sent as today
	ContextModeLongSession = "long-session" // finished requests collapsed to Q + A + note

	// DefaultContextMode is the mode applied when config file, env, flag,
	// and repo state are all silent. Long-session is the default: collapse
	// keeps sessions usable indefinitely; the projections stay lossless by
	// archive + memory index. Set "standard" explicitly to opt out.
	DefaultContextMode = ContextModeLongSession
)

// NormalizeContextMode normalises a raw context-mode string to one of the
// canonical constants (ContextModeStandard or ContextModeLongSession).
// "long" is accepted as a shorthand alias for "long-session". An empty
// string defaults to DefaultContextMode. Returns the normalised mode and
// whether the input was valid.
func NormalizeContextMode(s string) (string, bool) {
	switch s {
	case "", ContextModeStandard:
		if s == "" {
			return DefaultContextMode, true
		}
		return ContextModeStandard, true
	case ContextModeLongSession, "long":
		return ContextModeLongSession, true
	default:
		return "", false
	}
}

// DefaultReaderThresholdTokens is the reader trigger default when
// roles.reader.threshold_tokens is unset (0).
const DefaultReaderThresholdTokens = 8000

// Writer role defaults when roles.writer.max_rounds or
// roles.writer.timeout_seconds are unset (0).
const (
	DefaultWriterMaxRounds      = 3
	DefaultWriterTimeoutSeconds = 300
	DefaultWriterMaxSteps       = 120
)

// ReaderToolSupported reports whether a tool can be selected for condensation.
func ReaderToolSupported(name string) bool {
	switch name {
	case "run_shell", "read_file", "search_files", "list_dir", "find_files", "git_log", "git_status":
		return true
	default:
		return false
	}
}

// ReaderToolEnabled reports whether the tool is both supported and selected.
func (r RoleConfig) ReaderToolEnabled(name string) bool {
	return slices.Contains(r.EffectiveReaderTools(), name)
}

// EffectiveReaderTools resolves the reader's condensation allowlist: when
// Tools is unset (nil) the default list (run_shell, read_file,
// search_files) applies; when set, it is filtered to supported tools
// (unknown names dropped, order kept). The A/B harness records this
// resolved list rather than the raw config value, so "tools": null never
// reads as "no tools".
func (r RoleConfig) EffectiveReaderTools() []string {
	if r.Tools == nil {
		return []string{"run_shell", "read_file", "search_files"}
	}
	out := make([]string, 0, len(r.Tools))
	for _, tool := range r.Tools {
		if ReaderToolSupported(tool) {
			out = append(out, tool)
		}
	}
	return out
}

// RoleConfig is one per-role model binding. Model empty = the role is
// off. ThresholdTokens is only meaningful for roles that condense input
// (the reader); 0 means "use the default". TimeoutSeconds and
// MaxCallsPerTurn bound the reader's per-call and per-turn spend and are
// exposed so the A/B harness can sweep them; 0 = defaults.
type RoleConfig struct {
	Tools           []string `json:"tools,omitzero"`
	Model           string   `json:"model,omitempty"`
	Endpoint        string   `json:"endpoint,omitempty"`
	Backend         string   `json:"backend,omitempty"`
	ThresholdTokens int      `json:"threshold_tokens,omitempty"`
	// TurnThresholdTokens: once a turn's eligible raw results exceed
	// this many estimated tokens in total, further eligible results
	// over 2000 tokens are condensed even when each is under
	// ThresholdTokens. 0 = default 24000.
	TurnThresholdTokens int `json:"turn_threshold_tokens,omitempty"`
	// Subagents enables the reader gate inside subagents (nil = true).
	Subagents       *bool `json:"subagents,omitempty"`
	TimeoutSeconds  int   `json:"timeout_seconds,omitempty"`
	MaxCallsPerTurn int   `json:"max_calls_per_turn,omitempty"`

	MaxTokens *int `json:"max_tokens,omitempty"`

	Reasoning *ReasoningSpec `json:"reasoning,omitempty"`
}

// WriterRoleConfig configures the writer role. Model empty = off.
// MaxRounds (default 3) bounds one write plus up to MaxRounds-1 revise calls.
// TimeoutSeconds (default 300) bounds one writer model round.
type WriterRoleConfig struct {
	Model     string `json:"model,omitempty"`
	Endpoint  string `json:"endpoint,omitempty"`
	Backend   string `json:"backend,omitempty"`
	MaxRounds int    `json:"max_rounds,omitempty"`
	// MaxSteps (default 120) caps writer agent steps per round.
	MaxSteps int `json:"max_steps,omitempty"`
	// MaxParallel (default 3) caps concurrent background writer jobs.
	MaxParallel int `json:"max_parallel,omitempty"`
	// DirectEditMaxLines bounds main's direct edit_file edits while the
	// writer is on: nil = default 20, 0 = no direct edits, >0 = per-call
	// changed-line limit. Larger edits and new files go through write.
	DirectEditMaxLines *int `json:"direct_edit_max_lines,omitempty"`
	TimeoutSeconds     int  `json:"timeout_seconds,omitempty"`
	// MaxTokens overrides the endpoint token budget for writer calls when
	// set; nil keeps the endpoint view value.
	MaxTokens *int `json:"max_tokens,omitempty"`
	// Reasoning is the writer's reasoning/thinking budget; nil = provider
	// default (no reasoning field sent).
	Reasoning *ReasoningSpec `json:"reasoning,omitempty"`
}

// RolesConfig holds the per-role bindings. Writer is pointer-typed so an
// unset writer is omitted from marshaled JSON (encoding/json ignores omitempty
// on value structs) and keeps unset configs byte-identical.
type RolesConfig struct {
	Reader     RoleConfig            `json:"reader,omitempty"`
	Writer     *WriterRoleConfig     `json:"writer,omitempty"`
	Search     *GoogleToolRoleConfig `json:"search,omitempty"`
	Maps       *GoogleToolRoleConfig `json:"maps,omitempty"`
	URLContext *GoogleToolRoleConfig `json:"url_context,omitempty"`
}

// Config is resolved with precedence: defaults < config file < env < flags.
// base_url takes precedence over host+port; if only host (and optionally port)
// are set, the URL is constructed as http://{host}:{port}.
type Config struct {
	// WorkDirFlag is true only when --workdir was passed on the command line.
	// It, and a WorkDir set on a Config that did not come from LoadConfig, are
	// the explicit project choice (0.5.0): file and env values never are.
	WorkDirFlag bool `json:"-"`
	// hostWorkDirFlag is true only when --host-workdir was passed on the
	// command line (the banner names the setting that chose the work folder).
	hostWorkDirFlag bool
	// workDirPositional marks that the positional workspace argument set
	// the work folder (the banner names it as the chosing setting).
	workDirPositional bool
	// workDirLoaded marks a Config produced by LoadConfig, so an unloaded
	// literal's WorkDir can be told apart from a file/env-derived one.
	workDirLoaded bool
	// ResolvedWorkspace is the one workspace LoadConfig resolved (0.8.11):
	// positional > --host-workdir > WAKIL_HOST_WORKDIR > cwd, canonicalised.
	// It is the value every workspace consumer reads (store keys, mount,
	// resume scope, banner) instead of re-deriving the split between
	// WorkDir (direct executor root) and HostWorkDir (docker). The
	// ignoredWorkDirKeys field (below, same block) names the settings that
	// no longer steer the workspace; see IgnoredWorkDirKeysLine.
	// NOTE the two direct-mode splits, both deliberate and pre-0.8.11:
	// --host-workdir steers the workspace keys AND the mount but not the
	// direct executor root (which follows positional/--workdir/cwd), and
	// --workdir steers the direct executor root and the store keys but
	// not the workspace resolution — so in direct mode WorkDir (executor)
	// and ResolvedWorkspace (keys) can name different folders.
	ResolvedWorkspace  string
	ignoredWorkDirKeys []string
	BaseURL            string `json:"base_url"` // full URL, e.g. "http://proxy-host:11400"
	Host               string `json:"host"`     // alternative to base_url: just the hostname/IP
	Port               int    `json:"port"`     // port for host (default 11400)

	// Endpoints is the named-endpoint block. When present it supersedes the
	// legacy top-level base_url/model fields: DefaultEndpoint selects the
	// active entry. When absent, a single "ilm-proxy" endpoint is synthesized
	// from the legacy fields so existing configs behave exactly as before.
	// ILM_MODEL / --model and ILM_BASE_URL / --base-url, when explicitly set,
	// override the selected endpoint's model / base_url.
	Endpoints       map[string]EndpointConfig `json:"endpoints,omitempty"`
	DefaultEndpoint string                    `json:"default_endpoint,omitempty"`

	// OAuthProfiles holds named OAuth client definitions for endpoints with
	// auth_mode "oauth", keyed by the endpoint's oauth_profile (default:
	// endpoint name, else "default"). See OAuthProfileConfig in oauth.go.
	OAuthProfiles map[string]OAuthProfileConfig `json:"oauth_profiles,omitempty"`

	// Endpoint is the resolved active endpoint (runtime-only, never serialized).
	// Populated by LoadConfig; hand-built Configs should go through
	// ActiveEndpoint(), which falls back to the legacy fields when this is empty.
	Endpoint     EndpointConfig `json:"-"`
	EndpointName string         `json:"-"`

	APIKey string `json:"api_key"` // sent as "Authorization: Bearer <key>"
	Model  string `json:"model"`
	// Approval is the standing tool-approval mode: "ask" (default, the user
	// confirms) or "auto" (same as --auto: tool calls are approved without
	// prompting; destructive and egress actions are still gated). Written by
	// `wakil init`. Applied by the interactive TUI start only
	// (ApplyConfigApproval); `wakil run` ignores it.
	Approval string `json:"approval,omitempty"`
	// ExecMode is DEPRECATED as an input (use sandbox.backend). After
	// LoadConfig it is derived from Sandbox.Backend: "direct" for backend
	// direct, "docker" otherwise.
	ExecMode string `json:"exec_mode,omitempty"`
	// OutputMode selects TUI verbosity: "debug" (default) shows all conversation
	// items including diagnostic notes; "simple" hides transient diagnostic notes
	// and the live reasoning body so only the most important info is shown.
	// Headless (`wakil run`) never consults this field.
	OutputMode OutputMode `json:"output_mode,omitempty"`
	// ClipboardMode selects the TUI copy transport: "auto" (default) tries
	// native clipboard tools then OSC 52; "native" never emits OSC 52;
	// "osc52" never runs a local clipboard tool. See the ClipboardMode consts.
	ClipboardMode ClipboardMode `json:"clipboard_mode,omitempty"`
	// Image is the resolved sandbox image. Resolution order (see
	// resolveSandboxImage): --sandbox-image/--image flag > env > config
	// "sandbox.image" > "image" (legacy key) > build-time pinned digest
	// (release binaries) > unpinned dev fallback.
	Image        string        `json:"image"`                   // container image for docker mode
	Sandbox      SandboxConfig `json:"sandbox,omitempty"`       // sandbox settings (image override)
	WorkDir      string        `json:"work_dir"`                // working dir inside the container
	HostWorkDir  string        `json:"host_work_dir,omitempty"` // host path mounted into container (files appear here)
	DockerSocket bool          `json:"docker_socket,omitempty"` // bind-mount the host docker socket into the sandbox (drive host docker from inside)
	// Docker hardening (defense-in-depth for the sandbox container).
	// DockerCaps re-adds specific capabilities after --cap-drop=ALL.
	// Empty = no caps re-added (strictest). Add "CHOWN" if go build fails.
	DockerCaps []string `json:"docker_caps,omitempty"`
	// DockerMemory limits container memory (e.g. "4g"). Empty = no limit.
	// Must be >= DockerTmpfsSize in practice — tmpfs pages count against the
	// container memory cgroup, so a tmpfs larger than the memory limit will
	// OOM before filling.
	DockerMemory string `json:"docker_memory,omitempty"`
	// DockerPidsLimit caps the number of processes. 0 = no limit.
	DockerPidsLimit int `json:"docker_pids_limit,omitempty"`
	// DockerTmpfsSize sets the /tmp tmpfs size (e.g. "4g"). Empty = use the
	// built-in default (currently "4g" — see defaultDockerTmpfsSize in
	// internal/exec). /tmp must stay writable under --read-only, so the flag
	// is always emitted — empty never means "omit".
	DockerTmpfsSize string `json:"docker_tmpfs_size,omitempty"`
	// DockerIOUring enables io_uring in the sandbox by applying a custom seccomp
	// profile (Docker's default + io_uring_setup/io_uring_enter/io_uring_register).
	// Default: false (Docker's default seccomp blocks io_uring). Security: io_uring
	// increases host-kernel attack surface and bypasses seccomp for ring ops.
	// Docker-only; ignored in direct mode. No CLI flag or env var (config-file only,
	// matching DockerCaps/DockerMemory/DockerPidsLimit/DockerTmpfsSize).
	DockerIOUring bool `json:"docker_io_uring,omitempty"`
	// DockerAllowUserns (legacy key; canonical "sandbox.docker.allow_userns")
	// makes unprivileged user namespaces work INSIDE the docker sandbox
	// container (needed to develop/run hisn inside Wakil's docker sandbox):
	// a variant of Wakil's seccomp profile that allows the namespace/mount
	// syscalls without CAP_SYS_ADMIN, plus apparmor=unconfined and
	// systempaths=unconfined; no-new-privileges and cap-drop=ALL stay.
	// Default false: it WEAKENS the container's isolation. When true, startup
	// prints one warning line. Docker-only, config-file only.
	DockerAllowUserns bool `json:"docker_allow_userns,omitempty"`
	// DockerStartTimeoutSec bounds the docker run command in the constructor
	// (container creation). Default 120s — generous because SELinux :z
	// relabeling of large mount points can take minutes on first run.
	// 0 = use default (120s). Negative values are treated as default.
	DockerStartTimeoutSec int `json:"docker_start_timeout_sec,omitempty"`
	// DockerStopTimeoutSec bounds each teardown command (docker stop, docker rm)
	// in Close. The docker stop -t grace (kvr snapshot window, currently 10s)
	// is separate from this host-side deadline; this value must exceed 10s to
	// avoid killing the CLI before the graceful window expires. Minimum 15s.
	// Default 30s per command. 0 = use default (30s).
	DockerStopTimeoutSec int    `json:"docker_stop_timeout_sec,omitempty"`
	SSHSigning           string `json:"ssh_signing,omitempty"` // SSH commit signing in the sandbox: "off" (default) | "auto" (detect from host git config) | path to a .pub key

	// ShellTimeoutSec is the detach threshold in seconds after which a
	// blocking run_shell command is auto-backgrounded. Under the threshold:
	// blocking, full output, exit code (same as today). Over: returns "still
	// running as bgN — poll read_process_log". Unset = 10s (DefaultConfig);
	// an explicit 0 in the file means never detach (always blocking),
	// exactly as v0.8.25 — no load-time normalization; negative = never
	// detach; positive = detach threshold in seconds.
	// Separate from BgShellTimeoutSeconds below, which is the always-on
	// watchdog on the detached path and independent of this detach threshold.
	ShellTimeoutSec int `json:"shell_timeout_sec,omitempty"`

	// kvr staging store (sandbox-local ephemeral KV).
	// KVRDisabled opts out of the staging store (default: false = enabled).
	// When disabled, no kvr-server is started and staging tools report
	// "staging unavailable". Also auto-disabled in direct mode.
	KVRDisabled             bool `json:"kvr_disabled,omitempty"`
	KVRMaxEntries           int  `json:"kvr_max_entries,omitempty"`            // default 100000
	KVRSweepIntervalSecs    int  `json:"kvr_sweep_interval_secs,omitempty"`    // default 30
	KVRSnapshotIntervalSecs int  `json:"kvr_snapshot_interval_secs,omitempty"` // default 300

	KeepBytes      int `json:"keep_bytes"`       // max bytes of verbatim turns kept after compaction; default 120000
	SummaryBytes   int `json:"summary_bytes"`    // cap on the running summary; re-summarize if exceeded; default 20000; 0=unlimited
	HardMaxBytes   int `json:"hard_max_bytes"`   // unconditional ctx ceiling; compact+drop oldest until under; 0=disabled; default 160000
	TurnToolBudget int `json:"turn_tool_budget"` // per-turn cumulative tool output budget; reduced slice once exceeded; default 40000
	MaxChars       int `json:"max_chars"`        // transcript-byte display ceiling for the hist line / compaction fallback
	CompactAt      int `json:"compact_at"`       // trigger compaction at this size; 0 → use max_chars

	// Relative context guards — computed as fractions of the live backend's
	// usable context window (ContextLimit.Usable() × 4 chars/token). When n_ctx
	// is known these override the absolute values above, automatically scaling
	// with the window. When n_ctx is unknown the absolute values are the fallback.
	// All three must satisfy: 0 < KeepBytesFrac < CompactAtFrac < HardMaxFrac ≤ 1.
	CompactAtFrac float64 `json:"compact_at_frac"` // fraction of usable context to trigger compaction; default 0.75
	KeepBytesFrac float64 `json:"keep_bytes_frac"` // fraction of usable context to keep verbatim after compaction; default 0.60
	HardMaxFrac   float64 `json:"hard_max_frac"`   // fraction of usable context as unconditional ceiling; default 0.95

	// ContextCapacityFrac is headroom below the literal context ceiling.
	// effective_ctx = usable_ctx × context_capacity_frac, then CompactAtFrac /
	// KeepBytesFrac / HardMaxFrac are applied on top of effective_ctx. This is
	// deliberate — it gives the model working room below the proxy-reported
	// usable_ctx, which already has reasoning+answer margins subtracted.
	// Default 0.80 (80% of the proxy's usable budget). Set to 1.0 to use the
	// full ceiling with no additional headroom.
	ContextCapacityFrac float64 `json:"context_capacity_frac,omitempty"`

	// Context mode: "long-session" (default) collapses finished requests to
	// question + answer + a note pointing to an archived working set, so context
	// grows only with the current request; "standard" sends the full conversation.
	// Per-repo setting (see RepoState); --context-mode and WAKIL_CONTEXT_MODE
	// override it. NormalizeContextMode normalises "long" to "long-session".
	ContextMode             string `json:"context_mode,omitempty"`
	ContextCollapseMinBytes int    `json:"context_collapse_min_bytes,omitempty"` // default 2000; turns under this are not collapsed

	// ContextCollapseCeilingTokens is the absolute ceiling (tokens) that
	// also triggers a mid-turn collapse of the current turn's completed
	// prefix, beside the percentage threshold (hard max of the effective
	// context). Default 200000; 0 disables the absolute ceiling (the
	// percentage alone decides). Either threshold crossing collapses the
	// completed prefix before the next model request, keeping the task
	// message and pinned content intact.
	ContextCollapseCeilingTokens int `json:"context_collapse_ceiling_tokens,omitempty"`

	// ContextTailTurns bounds the number of finished requests that stay in the
	// projection at full size (question + answer + note) in long-session mode.
	// Requests older than the tail degrade to a single pointer line each
	// (archive path + memory key) — the soft middle cut that keeps sent size
	// roughly constant as the session grows. 0 disables the degrade (v1
	// behavior: collapsed turns stay in the tail forever and sent size grows
	// linearly with request count).
	ContextTailTurns int `json:"context_tail_turns,omitempty"` // default 20; 0 = never degrade old turns

	// ContextTailAnswerBytes caps the FINAL ANSWER (A) retained for turns in
	// the tail — including the truncation marker; the collapse note below it
	// carries the archive recovery reference, so no path is duplicated. Long
	// answers dominate the tail's byte weight — capping them drops the
	// long-session answer component from ~20 × multi-KB to ~20 × 0.5KB while
	// keeping the answer's opening. The question (U) and the note are never
	// capped by this key; degraded pointer turns and /keep-exempt turns are
	// unaffected. Values below ~5 bytes (no room for content + marker) are
	// treated as disabled. 0 disables the cap (full A kept). This bounds the
	// answer component only — total context is bounded by the tail turn
	// count, degrade, and compaction thresholds together.
	ContextTailAnswerBytes int `json:"context_tail_answer_bytes,omitempty"` // default 0 = keep full answers

	// ContextPrune enables per-round value pruning (default off). When on, the
	// model rates the previous tool round with a [[keep]]/[[drop]]/[[stub: ...]]
	// tag in its next assistant message; tag-stripped content is stored. When
	// the projected request exceeds ContextPruneAt × the hard max, lowest-
	// value rounds (drop before stub, oldest first) are replaced in the
	// projection by a one-line stub pointing at the archived round.
	ContextPrune string `json:"context_prune,omitempty"` // "off" (default) | "on"

	// ContextPruneAt: fraction of the hard max that triggers pruning. Default
	// 0.70. ContextPruneTarget: fraction pruning aims to reach. Default 0.55.
	// Must satisfy 0 < target < at < 1. ContextPruneProtect: the most recent
	// rounds never pruned. Default 3, must be >= 1.
	ContextPruneAt      float64 `json:"context_prune_at,omitempty"`      // default 0.70
	ContextPruneTarget  float64 `json:"context_prune_target,omitempty"`  // default 0.55
	ContextPruneProtect int     `json:"context_prune_protect,omitempty"` // default 3
	// ContextPruneMarks: "immediate" (default) | "on-trigger". Immediate
	// prunes rounds marked drop/stub via context_mark regardless of the
	// trigger, at the first request build after the model's next real tool
	// call (a mark made right before the final answer prunes nothing while
	// that answer is written) — the model's explicit decision wins
	// over the last-N protection (never annotate that). On-trigger (the
	// earlier behaviour) waits until the projected size crosses the trigger.
	// Only context_mark marks are immediate; prev/tags/rater-pass ratings
	// keep trigger-based behaviour.
	ContextPruneMarks string `json:"context_prune_marks,omitempty"` // default "immediate"
	// ContextPruneAtTokens / ContextPruneTargetTokens are absolute TOKEN
	// thresholds (converted to chars with charsPerToken). Default 0 = not
	// set: only the fractions (context_prune_at / context_prune_target ×
	// hard max) apply. When set, effective trigger = min(at_tokens_chars,
	// context_prune_at × hard_max) and effective target = min(target_tokens_
	// chars, target × hard_max), so a 1M-token backend triggers at the
	// absolute tokens even though the fraction never fires there, and a 160k
	// backend uses min(). Both must be set together (target < at).
	ContextPruneAtTokens     int `json:"context_prune_at_tokens,omitempty"`     // default 0 (fractions only)
	ContextPruneTargetTokens int `json:"context_prune_target_tokens,omitempty"` // default 0 (fractions only)
	// ContextPruneRater: model for the one-shot rating pass that rates
	// unrated rounds when pruning is needed. "main" (default) uses the
	// session's current endpoint/model. Any other value is an endpoint name
	// from the endpoints block (e.g. a cheap fast model).
	ContextPruneRater string `json:"context_prune_rater,omitempty"` // default "off" ("main" or an endpoint name)
	// ContextPruneRaterMaxRounds caps how many unrated rounds a single
	// rating pass rates (oldest first). Default 40.
	ContextPruneRaterMaxRounds int `json:"context_prune_rater_max_rounds,omitempty"` // default 40
	// ContextPruneRaterTimeout bounds one rating pass in seconds.
	// Default 60.
	ContextPruneRaterTimeout int `json:"context_prune_rater_timeout,omitempty"` // default 60 (seconds)

	// Prompt mode: "full" (default) sends the complete system prompt as today;
	// "core" sends only the safety-critical core prompt, and lazy-loads the
	// extension (workflow guidance) as a second system message when the
	// classifier detects a task that needs it. Per-repo setting (see RepoState);
	// --prompt-mode and WAKIL_PROMPT_MODE override it. NormalizePromptMode
	// validates.
	PromptMode string `json:"prompt_mode,omitempty"`

	// ContextModules: "off" (default) | "on". When off, the tool array and
	// preamble are byte-identical to today (the golden "off is byte-identical"
	// test). When on, the tool array is core-only and deferred tools are
	// reached through load_module(name) + call_tool(name, arguments). Per-repo
	// setting; --context-modules and WAKIL_CONTEXT_MODULES override it.
	ContextModules string `json:"context_modules,omitempty"` // "off" (default) | "on"

	// MCPModuleKeywords: per-MCP-server keyword lists for turn-1 pre-loading.
	// When the task text matches a server's keyword, the server's module
	// (mcp:<server>) is pre-loaded on the first request. Nil = built-in
	// defaults (trello: board, card, trello, list; context7: library, docs,
	// documentation, API reference). Matching is word-boundary,
	// case-insensitive.
	MCPModuleKeywords map[string][]string `json:"mcp_module_keywords,omitempty"`

	// EffectiveCtxMaxChars is an absolute cap (in chars) on the effective context
	// used to compute compaction thresholds. When the backend reports a large
	// context window (e.g. 1M tokens → ~3.2M chars effective), models often
	// become unreliable past ~200k chars regardless of their theoretical limit.
	// This cap is applied as min(computed_effective_chars, cap) inside
	// activeThresholds(), before the fractions — so the keepBytes < compactAt <
	// hardMax hierarchy is preserved automatically. 0 = disabled (use full
	// backend-reported context). Can be overridden at runtime via /maxctx.
	EffectiveCtxMaxChars int `json:"effective_ctx_max_chars,omitempty"`

	// Backend-truth context sizing. The authoritative per-slot context window
	// (n_ctx, in tokens) is fetched from the backend at startup (see ctxlimit.go);
	// these are the headroom reservations and the fallback used only when that
	// fetch fails. All token-valued.
	ReasoningBudgetTokens int `json:"reasoning_budget_tokens,omitempty"` // tokens reserved for extended thinking; default 4096
	AnswerMarginTokens    int `json:"answer_margin_tokens,omitempty"`    // tokens reserved for the final answer; default 4096
	ContextTokensFallback int `json:"context_tokens_fallback,omitempty"` // n_ctx assumed when the backend fetch fails; default 128000
	ToolResultCap         int `json:"tool_result_cap"`                   // max chars kept in ctx per tool result; 0 = unlimited; default 8000
	ToolResultTTL         int `json:"tool_result_ttl"`                   // evict large tool results after N completed turns; -1 = never; default 3
	// ToolCacheRetentionDays prunes per-chat tool-cache dirs (spilled tool
	// results, collapse archives, subagent summaries) whose newest file is
	// older than N days, once at startup in the background. 0 = never prune.
	ToolCacheRetentionDays int `json:"tool_cache_retention_days"` // default 30
	MaxToolIterations      int `json:"max_tool_iterations"`       // hard cap on tool round-trips per turn; on the last iteration tools are dropped to force a wrap-up answer; 0 = unlimited (parent default)

	// SubagentMaxToolIter caps tool round-trips per subagent dispatch. 0 = use
	// the built-in default (40). Unlike the parent's MaxToolIterations (0 =
	// unlimited), subagents always get a finite cap — they're autonomous workers
	// with no human gate.
	SubagentMaxToolIter int `json:"subagent_max_tool_iterations,omitempty"`

	// SubagentTurnToolBudget overrides the per-turn cumulative tool output
	// budget for subagents. 0 = use the built-in default. Automatically clamped
	// to 35% of the active hardMax at dispatch time, so it's safe to set high
	// even on small-context backends.
	SubagentTurnToolBudget int `json:"subagent_turn_tool_budget,omitempty"`

	// SubagentToolResultCap overrides the per-result char cap for subagents.
	// 0 = use the built-in default (12,000).
	SubagentToolResultCap int `json:"subagent_tool_result_cap,omitempty"`

	// SubagentTimeoutSeconds bounds how long an async discovery subagent batch
	// may run before the agent-layer watchdog force-terminalizes it. This is the
	// safety net for hung children (network stall, rate-limit, non-cooperative
	// blocking). The timeout context requests cooperative cancellation first;
	// the watchdog guarantees the registry makes progress even if a goroutine
	// ignores cancellation. 0 = use the built-in default (360s). Negative is
	// rejected by validation.
	SubagentTimeoutSeconds int `json:"subagent_timeout_seconds,omitempty"`

	// SubagentSyncTimeoutSeconds bounds how long a synchronous (edit/tools-tier)
	// subagent may run. Unlike async discovery children (which use
	// SubagentTimeoutSeconds), sync-path children previously had no per-child
	// timeout (perChildTimeout=0) — they were bounded only by the turn context.
	// A lost edit child could run until the user cancelled. This gives them a
	// generous but finite deadline. 0 = use the built-in default (600s).
	// Negative is rejected by validation.
	SubagentSyncTimeoutSeconds int `json:"subagent_sync_timeout_seconds,omitempty"`

	// SubagentEditVerifyCommand overrides the post-edit verification command
	// run inside the worktree after an edit-tier subagent finishes. When empty
	// (the default), auto-detection is used: if a go.mod file exists at the
	// workspace root, `go build ./...` runs. Set to a custom command to override
	// (e.g. "make test" or "cargo check"). Set to "-" to disable verification
	// entirely. The command runs with the worktree as cwd, through the
	// executor, with a 120s timeout. Verification is advisory (non-blocking):
	// failures are reported as a high-weight finding + uncertainty but do not
	// prevent the patch from being applied.
	SubagentEditVerifyCommand string `json:"subagent_edit_verify_command,omitempty"`

	// Subagent budget percentages — each overrides the per-class budget
	// percentage of the subagent's context window. 0 = use the built-in
	// default (40, 25, 60, 40 respectively). Reserve is held back for the
	// final report and never spent on work. Budget = hardMax * (classPct -
	// reservePct) / 100; reserve = hardMax * reservePct / 100.
	SubagentBudgetRead    int `json:"subagents.budget.read,omitempty"`
	SubagentBudgetSearch  int `json:"subagents.budget.search,omitempty"`
	SubagentBudgetEdit    int `json:"subagents.budget.edit,omitempty"`
	SubagentBudgetVerify  int `json:"subagents.budget.verify,omitempty"`
	SubagentBudgetReserve int `json:"subagents.budget.reserve,omitempty"`

	ReadFileSizeLimit   int               `json:"read_file_size_limit,omitempty"`   // max bytes read_file accepts before refusing; default 1048576 (1 MB); 0 = use default
	MaxFullReadBytes    int               `json:"max_full_read_bytes,omitempty"`    // max bytes read_file_full accepts before refusing; default 262144 (256 KB); 0 = use default
	MaxBinaryWriteBytes int               `json:"max_binary_write_bytes,omitempty"` // max decoded bytes write_binary_file accepts; default 10485760 (10 MB); 0 = use default
	MaxRequestBytes     int               `json:"max_request_bytes,omitempty"`      // pre-send byte guard: trim largest tool results if request exceeds this; default 8388608 (8 MB); 0 = disabled
	SearXngURL          string            `json:"searxng_url,omitempty"`            // native searxng_search tool if set
	MentionBase         string            `json:"mention_base,omitempty"`           // base dir for "@" file mentions (default: launch cwd)
	MCPServers          []MCPServerConfig `json:"mcp_servers,omitempty"`

	// AttachImage is the path to an image file to attach to the first user
	// message at startup. Set via --attach-image flag. The image is loaded
	// and encoded as an OpenAI-compatible image_url content block. Multiple
	// paths can be comma-separated; empty = no image attached.
	AttachImage string `json:"-"`

	// CorrectionCapture was the correction-capture opt-in (detection of user
	// corrections + confirmation prompt). The feature was removed in 0.8.4;
	// the key is accepted at load and ignored with one notice, in the same
	// way the removed google keys are handled. The field stays so nothing
	// breaks; no code reads it.
	CorrectionCapture bool `json:"correction_capture,omitempty"`

	// Mashūra: counsel tool that calls an external AI API for a second opinion.
	// The API key is read from OracleAPIKeyEnv at call time — never stored here or
	// in session files. "mashura_*" is the canonical config spelling; the legacy
	// "oracle_*" keys remain accepted and, when both are present, the mashura_*
	// value wins (merged in LoadConfig). The Go field names keep the Oracle prefix
	// to avoid churn — only the JSON wire spelling and user-facing strings changed.
	OracleEnabled   bool   `json:"oracle_enabled"`     // gate: tool only declared when true AND key present
	OracleModel     string `json:"oracle_model"`       // Anthropic model ID sent in the request
	OracleMaxTokens int    `json:"oracle_max_tokens"`  // max_tokens for the mashūra response
	OracleAPIKeyEnv string `json:"oracle_api_key_env"` // env var that holds the API key
	// OracleTimeoutSeconds is the total cap in seconds for one Mashūra call.
	// 0 selects idle+total: no bytes for 120s (stream_idle_timeout_seconds)
	// = stalled; total cap 30 minutes. Explicit 0 is preserved via
	// OracleTimeoutExplicitZero (set in LoadConfig from the raw file probe).
	OracleTimeoutSeconds      int  `json:"oracle_timeout_seconds,omitempty"` // 0 = idle+total (120s idle, 30min total)
	OracleTimeoutExplicitZero bool `json:"-"`                                // set in LoadConfig when the file sets the key to 0
	// OpenRouterAPIKeyEnv is the env var name for the OpenRouter API key.
	// Defaults to "OPENROUTER_API_KEY". Used by mashura panel calls that route
	// through OpenRouter (provider prefix "openrouter:").
	OpenRouterAPIKeyEnv string `json:"openrouter_api_key_env,omitempty"` // env var that holds the OpenRouter API key
	GoogleAPIKeyEnv     string `json:"google_api_key_env,omitempty"`     // env var that holds the Google AI Studio API key

	// MashuraFallbackModel is an explicitly prefixed model string (e.g.
	// "openrouter:anthropic/claude-sonnet-4" or "anthropic:claude-sonnet-4-6")
	// used as the built-in fallback when no "default" panel is configured.
	// If empty, the fallback auto-detects based on which API key is set.
	// Unlike OracleModel, this field MUST include the provider prefix.
	MashuraFallbackModel string `json:"mashura_fallback_model,omitempty"` // explicitly prefixed fallback model

	// Canonical mashura_* aliases. Empty/zero means "unset, fall back to oracle_*".
	// Merged into the Oracle* fields in LoadConfig so the rest of the code reads
	// one set of fields.
	MashuraMaxTokens      int `json:"mashura_max_tokens,omitempty"`      // canonical alias of oracle_max_tokens
	MashuraTimeoutSeconds int `json:"mashura_timeout_seconds,omitempty"` // canonical alias of oracle_timeout_seconds
	// MashuraReviewBudgetUSD caps provider-reported spend for one panel
	// operation, in USD. 0 (default) = off — no review-budget guard. The
	// session budget (BudgetUSD) is respected in addition when set.
	MashuraReviewBudgetUSD float64 `json:"mashura_review_budget_usd,omitempty"`
	MashuraMode            string  `json:"mashura_mode,omitempty"` // canonical alias of wf_oracle_mode

	// MashuraToolMaxTokens overrides max_tokens per counsel tool, keyed by short
	// name ("review"|"debug"|"decide"|"check"). Unset tools fall back to a tool
	// default (check is lighter) then to the shared base above.
	MashuraToolMaxTokens map[string]int `json:"mashura_max_tokens_by_tool,omitempty"`

	// MashuraModels sets per-model limits for the whole-or-fail reviewer
	// dispatcher, keyed by the prefixed "provider:model" string or the bare
	// model id. context_tokens overrides the provider table / OpenRouter
	// registry context window; review_max_tokens overrides the answer budget
	// (still raised to at least 4096 for a review, and capped by what fits the
	// context window). reasoning sets the per-model reasoning/thinking budget
	// for reviewer calls to this model. Zero/absent = use the default.
	MashuraModels map[string]MashuraModelLimits `json:"mashura_models,omitempty"`

	// MashuraRoles holds per-role overrides for Mashūra counsel calls, keyed
	// by role name ("reviewer" or "check"). When a role's Reasoning is set, it
	// overrides the per-model reasoning for calls dispatched under that role.
	// Per-model reasoning takes precedence over role reasoning for the reviewer
	// role (the model-specific setting is more specific). For the check role,
	// the role-level setting is the only source (check has no per-model entry).
	// Built-in defaults when unset: reviewer = medium (max_tokens 8192),
	// check = low (no max_tokens, budget derived from effort).
	MashuraRoles map[string]MashuraRoleConfig `json:"mashura_roles,omitempty"`

	// AutoCounsel controls the TUI session counsel mode: "suggest" (hint-only),
	// "auto" (auto-fire mashura__debug up to CounselMaxPerSession calls per user
	// turn), or "off" (silent). Empty = follow the Mashūra level (low/medium
	// suggest, high auto-fires). An explicit /counsel choice overrides both.
	AutoCounsel string `json:"auto_counsel,omitempty"`

	// CounselMaxPerSession caps auto-counsel calls per user turn in "auto" mode.
	// Default 2 when auto_counsel is "auto" and this is unset.
	CounselMaxPerSession int `json:"counsel_max_per_session,omitempty"`

	// SkillCreation configures automatic skill creation (/skill-creation).
	SkillCreation SkillCreationConfig `json:"skill_creation,omitempty"`

	// MashuraPanels defines named model panels. Each panel is a named group of
	// prefixed model strings ("anthropic:model-id" or "openrouter:model-id") with
	// an execution mode ("panel" = query all, collect all; "fallback" = try in
	// order, stop on first success). The "default" panel is used when no panel
	// override is given. Example JSON:
	//   "mashura_panels": {
	//     "default":   {"models": ["anthropic:claude-opus-4-8"]},
	//     "review":    {"models": ["anthropic:claude-opus-4-8", "openrouter:google/gemini-2.5-pro"], "mode": "panel"},
	//     "resilient": {"models": ["anthropic:claude-opus-4-8", "openrouter:anthropic/claude-3.7-sonnet"], "mode": "fallback"}
	//   }
	MashuraPanels map[string]MashuraPanelConfig `json:"mashura_panels,omitempty"`

	// MashuraToolPanels maps each mashura tool short name ("review"|"debug"|
	// "decide"|"check") to a named panel. Unmapped tools use the "default" panel.
	// TODO(per-tool-briefing): per-member briefing customization (e.g. language
	// hint, persona) is a deliberate future feature — do not add it here.
	MashuraToolPanels map[string]string `json:"mashura_tool_panels,omitempty"`

	// MashuraLevels is the single user-facing Mashūra configuration block.
	// A pointer so absent-vs-present is distinguishable for legacy key
	// derivation. When set, it wins over every oracle_*/mashura_* key below.
	Mashura *MashuraConfig `json:"mashura,omitempty"`

	// Workflow settings.
	// WFOracleMode: "every-step" | "on-deviation"; "phases-only" is an accepted
	// alias of "on-deviation" (validated, then normalized by the workflow
	// layer — no separate code path).
	WFOracleMode       string `json:"wf_oracle_mode,omitempty"`
	WFFinalReview      bool   `json:"wf_final_review"`                 // run closing oracle check after the last step (default true)
	WFBriefingMaxBytes int    `json:"wf_briefing_max_bytes,omitempty"` // max bytes for final-review briefing; 0 = 16384

	// Verify holds explicit verification commands for the workflow verification
	// runner. When non-empty, these commands are used instead of auto-detection.
	// When empty (default), the runner detects commands from project manifests
	// (go.mod, package.json, Cargo.toml, pyproject.toml). Commands run after
	// all implementation steps complete, before the final oracle review; a
	// non-zero exit fails verification and keeps the workflow open (exit code
	// ExitGaps in headless mode). See internal/verify/ for detection details.
	Verify []string `json:"verify,omitempty"`

	// Proxy backend selection. Backend is the default backend name attached as
	// X-Ilm-Backend on every chat request. Empty = let the proxy choose its default
	// (no header sent). ExternalBackends lists backend names known to route to
	// external/cloud providers; used as a fallback for the egress consent gate when
	// the proxy doesn't expose /v1/ilm/backends.
	Backend          string   `json:"backend,omitempty"`
	ExternalBackends []string `json:"external_backends,omitempty"`

	// Data policy (Step 4): what Wakil may send to a model host.
	//
	// ZDR is the zero-data-retention switch for OpenRouter traffic:
	// "off" (default), "auto", or "on". With both switches off the bytes on
	// the wire are identical to the unguarded path. A per-repo override
	// (/zdr) wins over this user config.
	ZDR string `json:"zdr,omitempty"`

	// Region pins OpenRouter traffic to a regional host: "off" (default),
	// "eu" (eu.openrouter.ai), or "us" (us.openrouter.ai). Only applies when
	// the configured host is exactly openrouter.ai. A per-repo override
	// (/region) wins over this user config.
	Region string `json:"openrouter_region,omitempty"`

	// TrustedLocalHosts lists non-IP host names treated as local for the
	// data policy (in addition to loopback/RFC 1918/link-local/ULA
	// literals). No DNS lookup is made for classification.
	TrustedLocalHosts []string `json:"trusted_local_hosts,omitempty"`

	// AuxModel pins the X-Ilm-Aux-Model header sent on every chat request.
	// Empty (default) = send the main model so aux always follows main.
	// Set to a specific model ID (e.g. "anthropic/claude-haiku-4-5-20251001")
	// to use a cheaper model for the proxy's auxiliary (memory/compose) calls.
	AuxModel string `json:"aux_model,omitempty"`

	// SubagentBackend controls which backend dispatch_subagent uses.
	//   "inherit" (or ""): subagent uses the main session's current backend —
	//     least surprise; if you're on OR the subagent is too.
	//   "default": proxy default regardless of main (no X-Ilm-Backend header).
	//   "<name>": pinned backend — e.g. "llama" for the cheap-labor pattern:
	//     heavy reasoning on an external backend, sub-task data stays local.
	//     Note: subagent_backend="llama" while main is external *reduces* egress,
	//     which is intentional.
	// Default: "inherit".
	SubagentBackend string `json:"subagent_backend,omitempty"`

	// SubagentEndpoint controls which endpoint (from the "endpoints" block)
	// dispatch_subagent uses. Orthogonal to SubagentBackend: SubagentBackend
	// selects a *backend* within an ilm-proxy endpoint, while SubagentEndpoint
	// selects which endpoint the subagent talks to in the first place.
	// SubagentBackend only applies when the child's resolved endpoint is kind
	// "ilm-proxy" — a kind "openai" endpoint has no backend concept.
	//   "" or "inherit" (default): the child follows the parent's live
	//     endpoint (kind, base_url, model, auth, sampling) exactly — including
	//     mid-session /backend or /model switches. This is the pre-existing
	//     behavior and remains the default.
	//   "<name>": a key into Endpoints — the child always targets that named
	//     endpoint regardless of the parent's current selection.
	// Validated at config load: a value other than "", "inherit", or a key
	// present in Endpoints fails LoadConfig with an error naming the missing key.
	SubagentEndpoint string `json:"subagent_endpoint,omitempty"`

	// MaxParallelSubagents bounds how many dispatch_subagent workers may run
	// concurrently when the model emits several dispatches in one turn (or via
	// the dispatch_subagents batch tool). Values ≤ 1 mean sequential execution
	// (the pre-parallelism behavior); the default is 2. Raising this only helps
	// when the backend serves concurrent requests.
	MaxParallelSubagents int `json:"max_parallel_subagents,omitempty"`

	// SubagentMCPServers is the allowlist of MCP server names that the "tools"
	// capability tier may expose to subagents. An empty/absent list means no MCP
	// tools are available to subagents (default-deny). Only servers listed here
	// have their tools included in the tools-tier subagent's toolset; the model
	// cannot call an MCP tool from a server not in this list.
	//
	// This is the consent surface for subagent MCP access: the user explicitly
	// opts in each server by name. IsMCPReadTool (the read-keyword allowlist)
	// is NOT used as a security input for subagents — it stays for parent
	// UX only.
	SubagentMCPServers []string `json:"subagent_mcp_servers,omitempty"`

	// AgentPromptPath is the file loaded once at startup to supply the agent
	// operating instructions (system message). Default: agent.txt next to the
	// config file. If missing, the built-in fallback prompt is used.
	AgentPromptPath string `json:"agent_prompt_path,omitempty"`

	// StyleGuidesEnabled activates bounded language-specific coding guidance.
	// StyleGuidePaths replaces embedded guides or adds custom languages using
	// explicitly configured, host-side files loaded once at startup.
	StyleGuidesEnabled bool              `json:"style_guides_enabled,omitempty"`
	StyleGuidePaths    map[string]string `json:"style_guide_paths,omitempty"`

	// Costs holds per-source pricing for the cost-tracking sidebar. All rates
	// default to zero (unpriced): an unpriced source shows its call/token counts
	// but "—" for cost rather than a misleading "$0.00".
	Costs CostsConfig `json:"costs,omitempty"`

	// Roles holds per-role model bindings for cost optimization (0.8.24).
	// The reader role condenses large tool results on a cheaper model
	// before they reach the main model; the writer role delegates file
	// creation and edits to a writer model. Empty/absent = roles off,
	// byte-identical behavior to pre-0.8.24.
	Roles RolesConfig `json:"roles,omitempty"`

	// Hooks holds user-configurable shell commands triggered on lifecycle
	// events. Hooks run on the HOST (not the sandbox), with user privileges,
	// and sit under the permission ladder — they cannot bypass denials.
	// Pre-tool hooks with non-zero exit block the tool; post-tool hooks
	// inject output into context. Environment variables WAKIL_TOOL_NAME,
	// WAKIL_FILE_PATH, and WAKIL_CWD are set for each hook.
	Hooks HooksConfig `json:"hooks,omitempty"`

	// BackendMaxRetries is the maximum number of retry attempts for transient
	// backend failures (5xx, connection drops, timeouts) in unattended runs
	// (auto-approve or headless). Each retry is preceded by exponential backoff
	// (1s, 2s, 4s…). Default 3. 0 disables automatic retrying.
	BackendMaxRetries int `json:"backend_max_retries,omitempty"`

	// StreamIdleTimeoutSeconds bounds how long the SSE stream reader may wait
	// between bytes before declaring a stall. A silent upstream (idle beyond
	// this threshold) returns a retryable ErrBackendStream, feeding the existing
	// retry loop. This catches mid-stream stalls that ResponseHeaderTimeout
	// (which only covers the first response byte) cannot. 0 = use the built-in
	// default (120s). Negative is rejected by validation. Note: local backends
	// (llama.cpp) may emit no body bytes during long prompt evaluation; increase
	// this if you see spurious stream-idle errors on large prompts.
	StreamIdleTimeoutSeconds int `json:"stream_idle_timeout_seconds,omitempty"`

	// BgShellTimeoutSeconds bounds how long a notify_on_exit background shell
	// may run before the async-op watchdog force-terminalizes it. Without this,
	// detached-shell ops have no watchdog (unlike subagent/Mashūra ops) and rely
	// solely on the reaper's 24h abandonment bound — which leaked the async
	// slot. 0 = use the built-in default (3600s / 1h). Negative is rejected.
	BgShellTimeoutSeconds int `json:"bg_shell_timeout_seconds,omitempty"`

	// Trace capture. TraceSessions enables a rich JSONL trace store for every TUI
	// session; TraceDir is where trace files are written. Both are config-file
	// fields so "always trace" can be set once rather than on every invocation.
	// The trace store is separate from the normal session store and gates all
	// content with sft_eligible:false — capture ≠ consent-to-train.
	TraceSessions bool   `json:"trace_sessions"`      // trace every TUI session (default false)
	TraceDir      string `json:"trace_dir,omitempty"` // trace file directory; default ~/.local/share/wakil/traces

	// LSP: native language-server-backed code intelligence tools.
	LSPEnabled             bool                 `json:"lsp_enabled,omitempty"`
	LSPServers             map[string]LSPServer `json:"lsp_servers,omitempty"`
	LSPIdleTimeoutSeconds  int                  `json:"lsp_idle_timeout_seconds,omitempty"`  // default 1800 (30 min)
	LSPIndexTimeoutSeconds int                  `json:"lsp_index_timeout_seconds,omitempty"` // default 30

	// Browser: native headless-browser-backed tools (chromedp + Chromium) for
	// visual verification, DOM inspection, interaction testing. Off by default.
	// When enabled, chromium must be installed in the sandbox image.
	BrowserEnabled bool `json:"browser_enabled,omitempty"`
	// BrowserForcedOff is the reason browser_enabled was switched off at load
	// time; "" when it was not. Not a config key.
	BrowserForcedOff string `json:"-"`

	// BrowserPath overrides the Chromium/Chrome binary path. When empty,
	// chromedp searches PATH for google-chrome, chromium, etc. Set this to
	// point to a specific binary (e.g. "/usr/bin/chromium") when the browser
	// is installed at a non-standard location or not in PATH.
	BrowserPath string `json:"browser_path,omitempty"`
	// BrowserIdleTimeoutSeconds stops the browser after this many seconds
	// without a browser_* call (it starts again on the next call). 0 = default
	// 600; negative is rejected. The browser is also stopped on /new, chat end
	// and exit.
	BrowserIdleTimeoutSeconds int `json:"browser_idle_timeout_seconds,omitempty"`

	// Runtime-only flags (never read from / written to the JSON config file).
	Resume       bool   `json:"-"` // resume the most recent session
	ResumeID     string `json:"-"` // resume a session by chat_id or unique prefix
	ListSessions bool   `json:"-"` // list saved sessions and exit
	AllSessions  bool   `json:"-"` // --all: ignore workspace scoping for --resume/--list-sessions
	AutoApprove  bool   `json:"-"` // skip all confirmation prompts
	Trace        bool   `json:"-"` // tracing enabled for this run (TraceSessions || --trace flag)
	// TraceTimeline is set by the explicit --trace flag only (not by
	// trace_sessions): the millisecond phase timeline of start, /new, /resume
	// and exit (internal/timeline). WAKIL_TRACE=1 enables it too, read before
	// the config is loaded so config load itself is timed.
	TraceTimeline bool `json:"-"`

	// ModelExplicit and AutoExplicit record whether THIS run's invocation
	// explicitly set --model/ILM_MODEL or --auto, as opposed to picking up a
	// default. Used by the per-repo terminal-settings restore feature
	// (RestoreRepoStateApply/RestoreRepoStateResumeApply) to decide whether a remembered folder preference
	// may apply: an explicit flag or env var for this run always wins over a
	// restored value. Computed once in LoadConfig from the same flagsSet map
	// resolveEndpoint already uses for model/base-url override precedence.
	ModelExplicit          bool `json:"-"`
	EndpointExplicit       bool `json:"-"`
	AutoExplicit           bool `json:"-"`
	ContextModeExplicit    bool `json:"-"` // set when --context-mode was passed
	PromptModeExplicit     bool `json:"-"` // set when --prompt-mode was passed
	ContextModulesExplicit bool `json:"-"` // set when --context-modules was passed
	ThinkExplicit          bool `json:"-"` // set when --think was passed

	// ThinkEffort is the reasoning effort level set by the --think CLI flag.
	// Applied to the main model's session ReasoningEffort at startup. Empty = no
	// override (use config file / repo-state / /thinking session value).
	ThinkEffort string `json:"-"`
}

// CostsConfig is the [costs] pricing block consumed by the CostTracker. Rates
// are user-supplied estimates; see cost.go for how confidence tiers keep a
// modeled figure from being read as billed.
type CostsConfig struct {
	// Mashura (oracle) pricing keyed by oracle model ID — different models bill
	// at different rates (e.g. "claude-fable-5" vs "claude-opus-4-8"). Oracle
	// usage is exact (from the API response), so cost is exact given the rate.
	Mashura map[string]ModelRate `json:"mashura,omitempty"`

	// Inference is a single rate over local proxy tokens (main + aux). It models
	// a compute/electricity cost, NOT a billed amount; the default 0.0 leaves
	// inference unpriced — token counts still accrue, but cost shows "—".
	Inference InferenceRate `json:"inference,omitempty"`

	// InferenceBackends holds per-backend/model pricing for external inference
	// routed through the proxy (e.g. OpenRouter). Keys are "backend/model"
	// (e.g. "openrouter/openai/gpt-4o"); values are the real per-token rates
	// from the external provider. Used for ConfExact rows in the Costs sidebar.
	// Token counts come from the proxy (exact when the provider reports them).
	InferenceBackends map[string]ModelRate `json:"inference_backends,omitempty"`

	// Search is charged per query. Default 0.0 leaves search unpriced.
	Search SearchRate `json:"search,omitempty"`
}

// HooksConfig holds user-configurable lifecycle hooks. Each list is a set
// of commands that fire at the named lifecycle event. Hooks run on the HOST
// (not the sandbox executor), with user privileges. They sit under the
// permission ladder — a hook cannot bypass a tool denial.
//
// SECURITY: Hooks are loaded ONLY from the user-level config file
// (~/.config/wakil/config.json or $WAKIL_CONFIG). They are NEVER loaded from
// workspace-level files, .wakil/ directories, or any repo-local source. This
// prevents a cloned repository from executing arbitrary host commands on
// the user's machine. Do not add workspace-level hooks loading without
// explicit user opt-in and a trust boundary.
type HooksConfig struct {
	// PreTool hooks fire before a tool executes. A non-zero exit code blocks
	// the tool with a visible reason. Tool is an optional pipe-separated
	// pattern (e.g. "write_file|edit_file"); empty matches all tools.
	PreTool []HookConfig `json:"pre_tool,omitempty"`

	// PostTool hooks fire after a tool completes. Output is injected into
	// the tool result context. Cannot block.
	PostTool []HookConfig `json:"post_tool,omitempty"`

	// SessionStart hooks fire when a new session begins.
	SessionStart []HookConfig `json:"session_start,omitempty"`

	// SessionEnd hooks fire when a session ends (quit, /new, /handoff).
	SessionEnd []HookConfig `json:"session_end,omitempty"`

	// OnStop hooks fire when the agent stops (process exit).
	OnStop []HookConfig `json:"on_stop,omitempty"`
}

// HookConfig defines a single lifecycle hook.
type HookConfig struct {
	// Tool is an optional pipe-separated tool name pattern
	// (e.g. "write_file|edit_file"). Empty matches all tools.
	// Only meaningful for pre_tool and post_tool hooks.
	Tool string `json:"tool,omitempty"`

	// Command is the shell command to execute. Runs via `sh -c` on the host.
	// Environment: WAKIL_TOOL_NAME, WAKIL_FILE_PATH, WAKIL_CWD.
	Command string `json:"command"`
}

// ModelRate is per-million-token input/output pricing for one oracle model.
type ModelRate struct {
	InputUSDPer1M  float64 `json:"input_usd_per_1m"`
	OutputUSDPer1M float64 `json:"output_usd_per_1m"`

	// CachedInputUSDPer1M is the discounted rate for cache-hit prompt tokens
	// (prompt_tokens_details.cached_tokens). Optional: 0 (the zero value, and
	// the default for every config that predates this field) means "no
	// discount configured" — cached tokens are billed at InputUSDPer1M like
	// any other input token, so cost arithmetic is byte-identical to before
	// this field existed. See CostsConfig.ExternalInferenceCost.
	CachedInputUSDPer1M float64 `json:"cached_input_usd_per_1m,omitempty"`

	// CacheWriteUSDPer1M is the rate for cache-write prompt tokens
	// (cache_creation_input_tokens). Optional: 0 (the zero value) means
	// "no separate write rate configured" — write tokens are billed at
	// InputUSDPer1M, so cost arithmetic is byte-identical to before this
	// field existed. Anthropic charges a 25% premium over base input for
	// cache writes; users who want that precision set this field explicitly.
	// No default multiplier is applied when unset.
	CacheWriteUSDPer1M float64 `json:"cache_write_usd_per_1m,omitempty"`
}

// InferenceRate is the single proxy-compute rate applied to main+aux tokens.
type InferenceRate struct {
	USDPer1MTokens float64 `json:"usd_per_1m_tokens"`
}

// SearchRate is the per-query search rate.
type SearchRate struct {
	USDPerQuery float64 `json:"usd_per_query"`
}

// mashuraCost returns the exact cost of one oracle call given the model's
// configured rate. priced is false when the model has no rate (or a zero rate),
// so the source renders "—" instead of "$0.00".
func (c CostsConfig) MashuraCost(model string, inTok, outTok int64) (usd float64, priced bool) {
	r, ok := c.Mashura[model]
	if !ok || (r.InputUSDPer1M == 0 && r.OutputUSDPer1M == 0) {
		return 0, false
	}
	usd = float64(inTok)/1e6*r.InputUSDPer1M + float64(outTok)/1e6*r.OutputUSDPer1M
	return usd, true
}

// inferenceCost returns the modeled cost for totalTok proxy tokens (input +
// output). priced is false when no inference rate is configured.
func (c CostsConfig) InferenceCost(totalTok int64) (usd float64, priced bool) {
	if c.Inference.USDPer1MTokens == 0 {
		return 0, false
	}
	return float64(totalTok) / 1e6 * c.Inference.USDPer1MTokens, true
}

// TokenDetail carries the per-call token breakdown that cost arithmetic
// consumes. It replaces the variadic cachedTok ...int64 parameter on
// ExternalInferenceCost and CostTracker.Record with a single typed struct,
// so new fields (e.g. CacheWriteTok) can be added without signature churn.
type TokenDetail struct {
	CachedTok          int64 // subset of InputTok served from the backend's prompt cache (cache reads)
	CacheWriteTok      int64 // tokens written to the cache this turn (additive cache_creation_input_tokens, or nested prompt_tokens_details.cache_write_tokens when CacheWriteInPrompt)
	CacheWriteInPrompt bool  // true when CacheWriteTok is a subset of InputTok (nested prompt_tokens_details.cache_write_tokens); false = additive (top-level cache_creation_input_tokens)
}

// ExternalInferenceCost returns the exact cost of one external inference call
// given the "backend/model" key's configured rate. priced is false when the
// key has no rate (or a zero rate), so the source renders "—".
//
// detail carries cache-read and cache-write token counts. When a rate field
// is unset (0), the corresponding tokens are billed at InputUSDPer1M — so the
// returned usd is byte-identical to the pre-cache-accounting formula when no
// cache rates are configured, regardless of whether the caller passes real
// token counts. This is the golden "unconfigured stays unchanged" guarantee.
//
// Cache-write tokens are treated as additive (NOT inside prompt_tokens) —
// they are priced independently and added to the total. When CacheWriteUSDPer1M
// is unset, write tokens bill at InputUSDPer1M.
func (c CostsConfig) ExternalInferenceCost(backendModel string, inTok, outTok int64, detail TokenDetail) (usd float64, priced bool) {
	r, ok := c.InferenceBackends[backendModel]
	if !ok || (r.InputUSDPer1M == 0 && r.OutputUSDPer1M == 0) {
		return 0, false
	}
	return ModelRateCost(r, inTok, outTok, detail), true
}

// ModelRateCost is the pure cost arithmetic for a ModelRate with explicit
// token counts, with NO priced sentinel — it returns the computed usd
// regardless of whether the rate is zero (a genuinely free model returns
// 0.0). This is the fetched-pricing path: OpenRouter's "0" rate means "free",
// which must render $0.00, not "—". The config-lookup path (ExternalInferenceCost)
// keeps its zero-rate-means-unpriced convention so a user's unset rate still
// shows "—". Cache/write tokens bill at the base input rate when their
// discounted rate is unset (0).
func ModelRateCost(r ModelRate, inTok, outTok int64, detail TokenDetail) float64 {
	cachedRate := r.CachedInputUSDPer1M
	if cachedRate == 0 {
		cachedRate = r.InputUSDPer1M
	}
	writeRate := r.CacheWriteUSDPer1M
	if writeRate == 0 {
		writeRate = r.InputUSDPer1M
	}
	// Cache writes come in two shapes: additive (top-level
	// cache_creation_input_tokens, outside prompt_tokens) or nested in
	// prompt_tokens_details — the latter are already inside inTok, so the
	// write tokens must come out of the input bucket to avoid double-billing
	// them at both the input and write rates.
	base := inTok
	if detail.CacheWriteInPrompt {
		base -= detail.CacheWriteTok
		if base < 0 {
			base = 0
		}
	}
	cached := detail.CachedTok
	uncached := base - cached
	if uncached < 0 {
		uncached = 0
	}
	return float64(uncached)/1e6*r.InputUSDPer1M +
		float64(cached)/1e6*cachedRate +
		float64(detail.CacheWriteTok)/1e6*writeRate +
		float64(outTok)/1e6*r.OutputUSDPer1M
}

// searchCost returns the modeled cost of one search query. priced is false when
// no per-query rate is configured.
func (c CostsConfig) SearchCost() (usd float64, priced bool) {
	if c.Search.USDPerQuery == 0 {
		return 0, false
	}
	return c.Search.USDPerQuery, true
}

// ReasoningSpec captures the user's intent for model reasoning/thinking budget.
// Either or both of Effort and MaxTokens may be set. Effort is a qualitative
// level ("low"|"medium"|"high"|"none"); MaxTokens is a specific token budget.
// The provider-specific wire mapping is applied by the layer that sends the
// request (counsel for Mashūra, proxy for the main client).
//
// When Effort is "none" (or empty and MaxTokens is 0), reasoning is omitted
// entirely — the model's default behavior applies. When only Effort is set, the
// counsel layer maps it to a provider-specific budget (see EffortToBudget).
type ReasoningSpec struct {
	Effort    string `json:"effort,omitempty"`     // "low"|"medium"|"high"|"none" ("" = unset)
	MaxTokens int    `json:"max_tokens,omitempty"` // reasoning token budget (0 = derive from effort)
}

// IsZero reports whether the spec is completely unset (no effort, no budget).
func (r *ReasoningSpec) IsZero() bool {
	return r == nil || (r.Effort == "" && r.MaxTokens == 0)
}

// EffortToBudget maps a reasoning effort level to an approximate token budget
// for providers that require a numeric budget (e.g. Anthropic thinking).
// "none" and empty map to 0 (omit reasoning). The mapping is conservative so
// reasoning never dominates the answer budget.
var EffortToBudget = map[string]int{
	"minimal": 1024,
	"low":     2048,
	"medium":  4096,
	"high":    8192,
	"xhigh":   12288,
	"max":     16384,
}

// ReasoningBudgetFor resolves the effective reasoning token budget from a
// ReasoningSpec. When MaxTokens is set, it wins; otherwise Effort is mapped via
// EffortToBudget. Returns 0 when the spec is unset or effort is "none"/empty.
func ReasoningBudgetFor(spec *ReasoningSpec) int {
	if spec == nil {
		return 0
	}
	if spec.MaxTokens > 0 {
		return spec.MaxTokens
	}
	if spec.Effort == "" || spec.Effort == "none" {
		return 0
	}
	return EffortToBudget[spec.Effort]
}

// MashuraModelLimits are the per-model reviewer limits (see Config.MashuraModels).
type MashuraModelLimits struct {
	ContextTokens   int `json:"context_tokens,omitempty"`    // model context window in tokens; 0 = provider table
	ReviewMaxTokens int `json:"review_max_tokens,omitempty"` // answer budget for a review; 0 = mashura_max_tokens
	// Reasoning is the per-model reasoning/thinking budget for Mashūra reviewer
	// calls to this model. When set, the counsel layer maps it to the provider's
	// native reasoning parameter (Anthropic thinking, OpenRouter reasoning) and
	// makes the max_tokens budget additive: max_tokens = reasoning budget +
	// answer budget. The answer budget (review_max_tokens) is never reduced to
	// make room for reasoning.
	Reasoning *ReasoningSpec `json:"reasoning,omitempty"`
}

// MashuraRoleConfig holds per-role overrides for Mashūra counsel calls.
// Currently only Reasoning is supported. The role key is one of "reviewer" or
// "check" (see Config.MashuraRoles).
type MashuraRoleConfig struct {
	Reasoning *ReasoningSpec `json:"reasoning,omitempty"`
}

// Mashūra levels. The level is a preset for reasoning effort, debate
// availability, and auto-counsel behavior; members are the same at every
// level. Constants keep the wire spelling in one place.
const (
	MashuraLevelOff    = "off"
	MashuraLevelLow    = "low"
	MashuraLevelMedium = "medium"
	MashuraLevelHigh   = "high"

	// MashuraLevelDefault is the level applied when neither the new block
	// nor any old key is present. It matches today's gate: tools are
	// offered once an OpenRouter key exists, so the default is medium with
	// the level/key predicate (BootTools + mashuraAvailable).
	MashuraLevelDefault = MashuraLevelMedium
)

// MashuraToolNames lists the model-callable counsel tool short names
// (overrides keys and validation).
var MashuraToolNames = []string{"review", "debug", "decide", "check"}

// IsMashuraTool reports whether short is one of the override-eligible tools
// (short name, e.g. "review"). Use MashuraToolFullName to map a short name
// to its full tool name ("mashura__review").
func IsMashuraTool(short string) bool {
	for _, t := range MashuraToolNames {
		if t == short {
			return true
		}
	}
	return false
}

// IsMashuraLevel reports whether level is one of off|low|medium|high.
func IsMashuraLevel(level string) bool {
	switch level {
	case MashuraLevelOff, MashuraLevelLow, MashuraLevelMedium, MashuraLevelHigh:
		return true
	}
	return false
}

// MashuraConfig is the single user-facing Mashūra block:
//
//	"mashura": {
//	  "level": "medium",
//	  "members": ["openrouter:anthropic/claude-sonnet-4"],
//	  "overrides": {"check": {"level": "low"}}
//	}
//
// Overrides is optional; each override field is optional. Unknown tool names
// and levels are rejected at load.
type MashuraConfig struct {
	Level     string                     `json:"level"`
	Members   []string                   `json:"members,omitempty"`
	Overrides map[string]MashuraOverride `json:"overrides,omitempty"`
}

// MashuraOverride sets per-tool members and/or level. Each field is
// optional: unset means inherit from the block level.
type MashuraOverride struct {
	Members []string `json:"members,omitempty"`
	Level   string   `json:"level,omitempty"`
}

// EffectiveMembers resolves the block members, falling back to the legacy
// effective default members (the same member resolvePanel would use today:
// MashuraFallbackModel, else OracleModel, resolved lazily by the caller).
func (m *MashuraConfig) EffectiveMembers(fallback []string) []string {
	if m == nil || len(m.Members) == 0 {
		return fallback
	}
	return m.Members
}

// ResolveEffective returns the effective (level, members) for one tool.
// repoLevel is the per-repo level set with /mashura ("" = none).
// Precedence, highest first: level off (from any source) → per-tool
// override → per-repo level → config level.
// legacyPresent distinguishes "no block and no old keys" (Group B handles
// derivation; here it is just a flag for the caller) — the resolver itself
// only needs the block + repo level.
func (c *Config) ResolveEffective(tool, repoLevel string) (level string, members []string, source string) {
	if c == nil || c.Mashura == nil {
		return MashuraLevelDefault, nil, "default"
	}
	m := c.Mashura
	level = m.Level
	if level == "" {
		level = MashuraLevelDefault
	}
	source = "config level"
	members = append([]string(nil), m.Members...)
	if repoLevel != "" {
		level = repoLevel
		source = "per-repo level (/mashura)"
	}
	if ov, ok := m.Overrides[tool]; ok {
		if ov.Level != "" {
			level = ov.Level
			source = "override " + tool
		}
		if len(ov.Members) > 0 {
			members = append([]string(nil), ov.Members...)
			source += " (members override-" + tool + ")"
		}
	}
	// Off from any source beats everything, including an explicit per-tool
	// override: the config-level or per-repo off closes the gate for every
	// tool. A per-tool override of "off" also wins (it is the off source).
	// Detect: block level off, repo level off, or any override level off
	// for this tool.
	blockOff := m.Level == MashuraLevelOff
	repoOff := repoLevel == MashuraLevelOff
	ovOff := false
	if ov, ok := m.Overrides[tool]; ok && ov.Level == MashuraLevelOff {
		ovOff = true
	}
	if blockOff || repoOff {
		// Off from any source wins over everything.
		return MashuraLevelOff, members, "off"
	}
	if ovOff {
		return MashuraLevelOff, members, "override " + tool
	}
	return level, members, source
}

// LevelReasoning maps a level to its reasoning spec. Debates aside, this is
// the whole reasoning story for the new block. Effort maps through
// EffortToBudget at the counsel layer; high uses the table top (max =
// 16384), exactly as today's clamp path handles it.
// check is deliberately calmer: it stays at low under low and medium and
// follows the level only at high.
func LevelReasoning(tool, level string) *ReasoningSpec {
	if tool == "check" && level != MashuraLevelHigh {
		if level == MashuraLevelMedium || level == MashuraLevelLow {
			return &ReasoningSpec{Effort: "low"}
		}
		return &ReasoningSpec{Effort: "none"}
	}
	switch level {
	case MashuraLevelLow:
		return &ReasoningSpec{Effort: "none"}
	case MashuraLevelMedium:
		return &ReasoningSpec{Effort: "medium"}
	case MashuraLevelHigh:
		return &ReasoningSpec{Effort: "max"}
	}
	return &ReasoningSpec{Effort: "none"}
}

// LevelDebate reports whether debate is available at a level (high only).
func LevelDebate(level string) bool {
	return level == MashuraLevelHigh
}

// LevelAutoCounsel is the auto-counsel mode a level selects when the user
// has not chosen one: off = silent, low = hint only, medium = hint only,
// high = auto-fire. An explicit /counsel or auto_counsel choice overrides
// this in either direction (see App.resolveCounselMode).
func LevelAutoCounsel(level string) string {
	switch level {
	case MashuraLevelOff:
		return "off"
	case MashuraLevelLow, MashuraLevelMedium:
		return "suggest"
	default:
		return "auto"
	}
}

// NormalizedModels maps every member of the panel to the model id actually
// sent over the wire. Direct Anthropic access is removed: an "anthropic:<id>"
// member is served through OpenRouter with the slug "anthropic/<id>", a bare
// name is treated as a bare id, and an "openrouter:<id>" member passes
// through unchanged. The mapping is purely mechanical: the id after the
// prefix is never reformatted, so a configured "anthropic:claude-opus-4-8"
// and an OpenRouter "anthropic/claude-opus-4-8" converge on the same slug.
func OpenRouterSlug(prefixedModel string) (slug string, ok bool) {
	i := strings.IndexByte(prefixedModel, ':')
	if i < 0 {
		return prefixedModel, true
	}
	prov, model := prefixedModel[:i], prefixedModel[i+1:]
	switch prov {
	case "openrouter":
		return model, true
	case "anthropic":
		if model == "" {
			return "", false
		}
		if strings.HasPrefix(model, "anthropic/") {
			return model, true
		}
		return "anthropic/" + model, true
	}
	return "", false
}

// MashuraPanelConfig is one named counsel panel (legacy representation).
// Fusion mode was removed: a legacy panel with mode "fusion" is treated as a
// normal panel, and a 1-member panel is a single call (callMember sends
// everything through OpenRouter).
type MashuraPanelConfig struct {
	Models             []string `json:"models"`                          // prefixed model strings
	Mode               string   `json:"mode,omitempty"`                  // "panel" (default) | "fallback"
	ServerTools        []string `json:"server_tools,omitempty"`          // OpenRouter server tool types (e.g. "openrouter:web_search")
	WebSearchEngine    string   `json:"web_search_engine,omitempty"`     // engine for web_search: auto|native|exa|firecrawl|parallel|perplexity
	ServerToolMaxCalls int      `json:"server_tool_max_calls,omitempty"` // max server-tool steps per request; 0 = OpenRouter default (30)
}

// SandboxConfig groups sandbox-related config-file settings.
type SandboxConfig struct {
	// Backend selects the sandbox implementation: "docker", "hisn", or "direct".
	// Unset means hisn when usable, else docker (see ApplyDefaultBackend) (no sandbox). An unknown value is a config error, never a
	// fallback. The deprecated top-level exec_mode is mapped onto it.
	Backend string `json:"backend,omitempty"`
	// Hisn configures the hisn backend (ignored for docker).
	Hisn HisnConfig `json:"hisn,omitempty"`
	// BackendDefaulted is true when NOTHING chose the backend (no
	// sandbox.backend in the file, env or flag, and no exec_mode): the docker
	// value is then only the fallback of ApplyDefaultBackend, which may switch
	// to hisn when it is usable. Never read from the config file.
	BackendDefaulted bool `json:"-"`
	// WorkDirExplicit is true when --workdir / WAKIL_WORKDIR / workdir set the
	// in-sandbox path (docker-only): the default never flips such a setup.
	WorkDirExplicit bool `json:"-"`
	// DefaultNote is the one-line reason of the default-backend decision, for
	// the startup banner ("" when the backend was explicit).
	DefaultNote string `json:"-"`
	// Docker configures the docker backend (config key "sandbox.docker").
	Docker DockerSandboxConfig `json:"docker,omitempty"`
	// Image overrides the sandbox image (config key "sandbox.image"). Takes
	// precedence over the legacy top-level "image" key and the image pinned
	// into release binaries; env vars and --sandbox-image override it.
	Image string `json:"image,omitempty"`
}

// DockerSandboxConfig groups docker-backend settings under "sandbox.docker".
type DockerSandboxConfig struct {
	// AllowUserns ("sandbox.docker.allow_userns") lets unprivileged user
	// namespaces work INSIDE the docker sandbox container (hisn development).
	// The legacy top-level "docker_allow_userns" is an alias; either one set
	// enables it. LoadConfig folds both into Config.DockerAllowUserns.
	AllowUserns bool `json:"allow_userns,omitempty"`
}

// Sandbox backend names.
const (
	SandboxBackendDocker = "docker"
	SandboxBackendHisn   = "hisn"
	// SandboxBackendDirect runs commands on the host, unsandboxed (explicit
	// opt-out; formerly exec_mode "direct").
	SandboxBackendDirect = "direct"
)

// MinHisnVersion is the oldest hisn release the backend supports: 0.7.2
// (native --git-sign, --incarnation on stop/kill, and scoped --runtime-root
// prune, building on 0.6.x's `network = "open"` mode, 0.5.x's additive
// ls --json and sessioninfo fields, 0.4.2's `run --detach` contract,
// supervisor.pid, `ls --prune --name-prefix`, named sessions, hisn-ls/v2
// states, the client record on control requests, `hisn stop`, and 0.3.3's
// profiles, risk labels, [home]/[rootfs]/[ssh] and "src:dst" read-only
// mounts). It aliases sandbox.MinHisnVersion, the single definition both this
// package and the hisn backend share.
const MinHisnVersion = sandbox.MinHisnVersion

// DefaultHisnEnvPass is the set of variable names allowed through into hisn
// execs by default: toolchain knobs Wakil's tools need, none that carry
// secrets and none that alter host process startup.
var DefaultHisnEnvPass = []string{
	"GOFLAGS", "GOCACHE", "GOMODCACHE", "CARGO_HOME", "RUSTFLAGS",
	"npm_config_cache", "PIP_CACHE_DIR", "CI",
}

// HisnConfig groups the hisn backend settings (config key "sandbox.hisn").
type HisnConfig struct {
	// Binary is the hisn executable (name on PATH or absolute path).
	Binary string `json:"binary,omitempty"`
	// HomeRoot is the persistent host directory used as the sandbox $HOME.
	// Empty = <wakil state dir>/hisn-home/<workspace-hash>.
	HomeRoot string `json:"home_root,omitempty"`
	// Home selects the sandbox $HOME: "persist" (default; the host dir
	// HomeRoot, bind-mounted rw, survives across chats) or "tmpfs" (a fresh
	// tmpfs $HOME per session; needs hisn >= 0.3.3). Project override:
	// .wakil/sandbox.json "hisn": {"home": "tmpfs"}.
	Home string `json:"home,omitempty"`
	// Rootfs selects the session root filesystem (hisn >= 0.3.3): a rootfs
	// store name (e.g. "wakil-dev", imported with `hisn rootfs import`) or an
	// absolute directory. Empty = the host toolchain. Project override:
	// .wakil/sandbox.json "hisn": {"rootfs": "<name>"} (name only).
	Rootfs string `json:"rootfs,omitempty"`
	// GitIdentity overrides the commit identity written into the session
	// gitconfig. Empty fields default to the host's repo-scoped user.name /
	// user.email (read at session start). Global only.
	GitIdentityName  string `json:"git_identity_name,omitempty"`
	GitIdentityEmail string `json:"git_identity_email,omitempty"`
	// SSHAgent exposes the host ssh-agent socket inside the session (hisn
	// [ssh], hisn >= 0.3.3). Global only: the project file cannot switch it on.
	// Needed for ssh_signing and for ssh git transports. Default false.
	SSHAgent bool `json:"ssh_agent,omitempty"`
	// SSHKeys are extra public-key fingerprints (SHA256:…) the agent may use
	// inside the session — the agent-forwarding allowlist ONLY. Since 0.5.1
	// they do not gate signing: the signing key is resolved per repo on the
	// host at plan time and its fingerprint is appended to the session
	// allowlist. Global only.
	SSHKeys []string `json:"ssh_keys,omitempty"`
	// GrantableRW lists absolute host prefixes under which read-write grants
	// outside the workspace are allowed (Landlock cannot widen later).
	GrantableRW []string `json:"grantable_rw,omitempty"`
	// EnvPass lists the variable names hisn copies from Wakil's environment
	// into the sandbox (and the only keys an exec may set). Never the host env.
	EnvPass []string `json:"env_pass,omitempty"`
	// TmpSizeMB sizes the session-private /tmp tmpfs (MiB, 16..65536;
	// default 1024; hisn 0.2.1 `session.tmp_size`).
	TmpSizeMB int64 `json:"tmp_size_mb,omitempty"`
	// ShmSizeMB sizes /dev/shm (MiB, 1..65536; default 64; hisn 0.2.1
	// `session.shm_size` — Wakil always sets `session.shm = true`).
	ShmSizeMB int64 `json:"shm_size_mb,omitempty"`
	// KVRBinary is the kvr-server executable run INSIDE the sandbox as the
	// staging service (hisn >= MinHisnVersion). Empty = look up "kvr-server" in PATH.
	// It must live under a directory the sandbox exposes (/usr, /opt, /nix, a
	// project mounts_ro). Without one, staging stays off (never a host-side
	// kvr).
	KVRBinary string `json:"kvr_binary,omitempty"`
	// ExecViaCLI runs the per-tool-call `hisn exec` CLI path instead of the
	// control-socket client. Default false. The browser always uses the CLI
	// transport for its ownership marker, whatever this is set to (0.5.0 P4).
	ExecViaCLI bool `json:"exec_via_cli,omitempty"`
	// NetworkMode is the default session network mode: "host" (default, the
	// historical behaviour) or "open" (opt-in, hisn 0.6.0: outbound TCP to
	// public addresses only). A per-repo override (/network) and the project
	// file (.wakil/sandbox.json hisn.network) may narrow to "open"; neither
	// may widen. A change applies from the next session start.
	NetworkMode string `json:"network_mode,omitempty"`
	// DetachedExec enables the detached-exec transport for background work
	// (hisn 0.6.7+: exec --detach + journal --wait). Pointer-typed so unset
	// (default true) and explicit false are distinguishable. False restores
	// the 0.8.13 background path (setsid/nohup) for one release as a
	// fallback. The resolved bool is passed to hisn.Options.DetachedExec.
	DetachedExec *bool `json:"hisn_detached_exec,omitempty"`
	// GitSign controls hisn 0.7.2 zero-clobber SSH Git commit signing:
	// "auto" (default: probe agent socket + host repo git config),
	// "true" (fail closed if agent socket or signing key is missing),
	// or "false" (disabled).
	GitSign string `json:"git_sign,omitempty"`
	// SSHKey is an explicit allowlisted SSH signing key specification:
	// "SHA256:...", inline OpenSSH public key ("ssh-ed25519 ...", "ssh-rsa ...",
	// "ecdsa-..."), or an absolute path to a host .pub file. Private key paths
	// are strictly forbidden and rejected at config validation.
	SSHKey string `json:"ssh_key,omitempty"`
	// SSHAgentSocket overrides the host SSH_AUTH_SOCK forwarded into hisn.
	// When set, it must be an absolute path to a unix domain socket.
	SSHAgentSocket string `json:"ssh_agent_socket,omitempty"`
}

// HisnDetachedExec reports the resolved detached-exec switch: nil → true.
func (h HisnConfig) HisnDetachedExec() bool {
	if h.DetachedExec == nil {
		return true
	}
	return *h.DetachedExec
}

// MCPServerConfig declares one MCP server. Transport is "stdio" or "http".
type MCPServerConfig struct {
	Name      string            `json:"name"`
	Transport string            `json:"transport"`         // "stdio" | "http"
	Command   string            `json:"command,omitempty"` // stdio: executable
	Args      []string          `json:"args,omitempty"`    // stdio: arguments
	Env       map[string]string `json:"env,omitempty"`     // stdio: extra env vars
	// InheritEnv controls whether a stdio MCP server inherits the host process
	// environment. Default nil (true) preserves full inheritance; false starts
	// from a minimal safe base environment before applying Env.
	InheritEnv *bool `json:"inherit_env,omitempty"`
	// EnvDenylist strips matching inherited host env keys (exact names or
	// filepath.Match globs) before applying explicit Env overrides.
	EnvDenylist []string          `json:"env_denylist,omitempty"`
	URL         string            `json:"url,omitempty"`     // http: endpoint URL
	Headers     map[string]string `json:"headers,omitempty"` // http: extra request headers (e.g. "Authorization": "Bearer <token>")
	// TimeoutSeconds is an optional per-call timeout in seconds; 0 = inherit caller/turn context.
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
}

// LSPServer declares one language server for the native LSP tools.
type LSPServer struct {
	Command     string                 `json:"command"`
	Args        []string               `json:"args,omitempty"`
	Env         map[string]string      `json:"env,omitempty"`
	InitOptions map[string]interface{} `json:"init_options,omitempty"`
}

// hideOverlaidDefaults resets the printed "(default ...)" of every flag on
// fs to the sentinel DefaultConfig() would register for the sentinel field,
// so --help shows only built-in defaults. Flags bind directly to the
// overlaid cfg, whose values would otherwise be shown as if built in —
// including a user's API key. The sentinel table name→sentinel echoes
// DefaultConfig(); "" (and false/0) prints no default at all. A flag missing
// from the table is reset to its zero value text, so a future flag cannot
// leak a user's value by accident.
func hideOverlaidDefaults(fs *flag.FlagSet) {
	builtin := map[string]string{
		"base-url":      "",
		"searxng-url":   "",
		"mention-base":  "",
		"host":          "",
		"port":          "0",
		"api-key":       "",
		"model":         DefaultConfig().Model,
		"exec":          "",
		"sandbox":       "",
		"output-mode":   string(DefaultConfig().OutputMode),
		"sandbox-image": "",
		"image":         "",
		"attach-image":  "",
		"workdir":       "",
		"host-workdir":  "",
		"docker-sock":   "false",
		"ssh-signing":   "",
		"config":        "",
		"resume":        "false",
		"resume-id":     "",
		"list-sessions": "false",
		"all":           "false",
		"auto":          "false",
		"trace":         "false",
		"trace-dir":     "",
		"context-mode":  DefaultContextMode,
		"prompt-mode":   PromptModeFull,
		"think":         "",
	}
	fs.VisitAll(func(f *flag.Flag) {
		f.DefValue = builtin[f.Name]
	})
}

func DefaultConfig() Config {
	return Config{
		Model:    "ilm",
		ExecMode: "docker",
		Sandbox: SandboxConfig{
			Backend: SandboxBackendDocker,
			Hisn: HisnConfig{
				Binary:  "hisn",
				EnvPass: append([]string(nil), DefaultHisnEnvPass...),
			},
		},
		OutputMode:              OutputModeDebug,
		ClipboardMode:           ClipboardModeAuto,
		Image:                   DefaultSandboxImage(), // LoadConfig re-resolves via resolveSandboxImage
		DockerSocket:            false,
		DockerMemory:            "4g",
		DockerPidsLimit:         512,
		DockerStartTimeoutSec:   120,
		DockerStopTimeoutSec:    30,
		ShellTimeoutSec:         10, // v0.8.25 shipped default: blocking shell tasks auto-background after 10s; detached path watchdog is separate (BgShellTimeoutSeconds, default 1h)
		KVRMaxEntries:           100000,
		KVRSweepIntervalSecs:    30,
		KVRSnapshotIntervalSecs: 300,
		KeepBytes:               120000, // keep ~120k of recent verbatim turns after compaction
		SummaryBytes:            20000,  // cap the running summary; re-condense if it grows past this
		HardMaxBytes:            160000, // unconditional ceiling; compact then drop until under
		TurnToolBudget:          40000,  // per-turn tool output budget; reduced slice once exceeded
		MaxChars:                512000, // transcript-byte ceiling (hist line + compaction fallback)
		CompactAt:               145000, // fire before reaching hard max (post-compact target ~140k)
		CompactAtFrac:           0.75,   // compact at 75% of effective context
		KeepBytesFrac:           0.60,   // keep 60% of effective context verbatim after compaction
		HardMaxFrac:             0.95,   // hard ceiling at 95% of effective context
		ContextCapacityFrac:     0.80,   // use 80% of proxy's usable_ctx as the working budget

		ContextMode:                  DefaultContextMode, // long-session default; "standard" opts out
		ContextCollapseMinBytes:      2000,               // turns under 2k are not worth collapsing
		ContextCollapseCeilingTokens: 200000,             // absolute mid-turn collapse ceiling (tokens); 0 disables
		ContextTailTurns:             20,                 // keep last 20 requests at full size before pointer degrade
		ContextTailAnswerBytes:       0,                  // prior assistant reports are kept whole (>0 caps them + archive pointer)
		ContextPrune:                 "off",              // per-round value pruning; "on" enables model-rated round stubs
		ContextPruneAt:               0.70,               // fraction of hard max that triggers pruning
		ContextPruneTarget:           0.55,               // fraction of hard max pruning aims to reach
		ContextPruneProtect:          3,                  // most recent rounds never pruned
		ContextPruneMarks:            "immediate",        // immediate | on-trigger
		ContextPruneAtTokens:         0,                  // 0 = not set (fractions only); absolute trigger in tokens otherwise
		ContextPruneTargetTokens:     0,                  // 0 = not set; absolute target in tokens otherwise
		ContextPruneRater:            "off",              // "off" (no pass) | "main" (session model) | endpoint name
		ContextPruneRaterMaxRounds:   40,                 // max unrated rounds rated per pass
		ContextPruneRaterTimeout:     60,                 // rating pass timeout in seconds

		PromptMode: PromptModeFull, // full = complete system prompt always loaded

		ContextModules: "off", // off = byte-identical to today (default)

		ReasoningBudgetTokens:      4096,   // headroom for extended thinking
		AnswerMarginTokens:         4096,   // headroom for the final answer
		ContextTokensFallback:      128000, // assumed n_ctx when the backend is unreachable (unified with counsel fallback 128000 in 0.8.3)
		ToolResultCap:              8000,   // keep first 8k chars in ctx; spill the rest to disk
		ToolResultTTL:              3,      // evict after 3 completed turns (longer window before re-reads are needed)
		ToolCacheRetentionDays:     30,
		ReadFileSizeLimit:          1 << 20,   // 1 MB: refuse larger reads at the tool layer
		MaxFullReadBytes:           256 << 10, // 256 KB: full-read ceiling (higher than ToolResultCap 8K, under MaxRequestBytes 8MB)
		MaxRequestBytes:            8 << 20,   // 8 MB: trim tool results before sending if over
		BackendMaxRetries:          3,
		StreamIdleTimeoutSeconds:   120,  // SSE read-idle: 2 min between bytes before declaring a stall
		BgShellTimeoutSeconds:      3600, // 1h watchdog for notify_on_exit background shells (was unbounded → 24h reaper only)
		MaxParallelSubagents:       2,
		SubagentTimeoutSeconds:     360, // must match agent.defaultSubagentTimeoutSeconds (raised from 180s: 40 iterations × ~6s + wrap-up + retry margin)
		SubagentSyncTimeoutSeconds: 600, // generous for edit tasks; bounds edit/tools children that previously had no per-child timeout
		SubagentBudgetRead:         40,
		SubagentBudgetSearch:       25,
		SubagentBudgetEdit:         60,
		SubagentBudgetVerify:       40,
		SubagentBudgetReserve:      8,
		OracleModel:                "claude-sonnet-4-6",
		OracleMaxTokens:            4096,
		OracleAPIKeyEnv:            "ANTHROPIC_API_KEY",
		OpenRouterAPIKeyEnv:        "OPENROUTER_API_KEY",
		// 0 = unset: the idle+total semantics (120s idle, 30min total)
		// apply, per the documented default — set an explicit 0 in the file
		// to preserve a truly zero cap, per OracleTimeoutExplicitZero.
		OracleTimeoutSeconds: 0,
		WFFinalReview:        true,
		ZDR:                  "off",
		Region:               "off",
	}
}

var warnDevImageOnce sync.Once

// oracleEndpointNoticeOnce guarantees the legacy oracle_endpoint notice fires
// at most once per process (one session), when a config file still carries it.
var oracleEndpointNoticeOnce sync.Once

// mashuraDerivedNoticeOnce guarantees the legacy mashura derivation/ignore
// notice fires at most once per process (one session).
var mashuraDerivedNoticeOnce sync.Once

// googleRemovedNoticeOnce guarantees the removed-google-keys notice fires at
// most once per process (one session), when a config file still carries the
// removed keys.
var googleRemovedNoticeOnce sync.Once

// correctionCaptureRemovedNoticeOnce guarantees the removed-correction-capture
// notice fires at most once per process (one session), when a config file
// still carries the key.
var correctionCaptureRemovedNoticeOnce sync.Once

// legacyMashuraKeysPresent lists the legacy mashura/oracle keys whose value
// differs from DefaultConfig. A bool cannot distinguish absent from false,
// so presence is detected by deviation from defaults — absent (zero) always
// equals the default the field received from DefaultConfig, so absence is
// indistinguishable and is correctly treated as "not present".
func legacyMashuraKeysPresent(c Config) []string {
	def := DefaultConfig()
	var names []string
	add := func(name string, differs bool) {
		if differs {
			names = append(names, name)
		}
	}
	add("oracle_enabled", c.OracleEnabled != def.OracleEnabled)
	add("oracle_model", c.OracleModel != def.OracleModel)
	add("oracle_max_tokens", c.OracleMaxTokens != def.OracleMaxTokens)
	add("oracle_api_key_env", c.OracleAPIKeyEnv != def.OracleAPIKeyEnv)
	add("oracle_timeout_seconds", c.OracleTimeoutSeconds != def.OracleTimeoutSeconds)
	add("mashura_fallback_model", c.MashuraFallbackModel != def.MashuraFallbackModel)
	add("mashura_max_tokens", c.MashuraMaxTokens != def.MashuraMaxTokens)
	add("mashura_timeout_seconds", c.MashuraTimeoutSeconds != def.MashuraTimeoutSeconds)
	add("mashura_review_budget_usd", c.MashuraReviewBudgetUSD != def.MashuraReviewBudgetUSD)
	add("mashura_mode", c.MashuraMode != def.MashuraMode)
	add("mashura_max_tokens_by_tool", len(c.MashuraToolMaxTokens) > 0)
	add("mashura_models", len(c.MashuraModels) > 0)
	add("mashura_roles", len(c.MashuraRoles) > 0)
	add("auto_counsel", c.AutoCounsel != def.AutoCounsel)
	add("counsel_max_per_session", c.CounselMaxPerSession != def.CounselMaxPerSession)
	add("mashura_panels", len(c.MashuraPanels) > 0)
	add("mashura_tool_panels", len(c.MashuraToolPanels) > 0)
	add("wf_oracle_mode", c.WFOracleMode != def.WFOracleMode)
	add("wf_final_review", c.WFFinalReview != def.WFFinalReview)
	add("wf_briefing_max_bytes", c.WFBriefingMaxBytes != def.WFBriefingMaxBytes)
	return names
}

// legacyMashuraKeysSuperseded returns only the legacy keys that have NO
// effect when the new mashura block is present (their behaviour is owned by
// the block). These are the only keys the load notice may call ignored —
// every other legacy key (max tokens, timeout, review budget, fallback
// model, counsel caps, workflow keys) is still a valid setting with no block
// equivalent and keeps working with the block present.
func legacyMashuraKeysSuperseded(c Config) []string {
	def := DefaultConfig()
	var names []string
	add := func(name string, differs bool) {
		if differs {
			names = append(names, name)
		}
	}
	add("oracle_enabled", c.OracleEnabled != def.OracleEnabled)
	add("oracle_api_key_env", c.OracleAPIKeyEnv != def.OracleAPIKeyEnv)
	add("mashura_roles", len(c.MashuraRoles) > 0)
	add("mashura_panels", len(c.MashuraPanels) > 0)
	add("mashura_tool_panels", len(c.MashuraToolPanels) > 0)
	return names
}

// legacyMashuraDerivedNoticeText is the notice printed when the mashura
// block was derived from legacy keys (B1). It must tell the user that
// reviewer reasoning budgets now follow the level (service default: medium
// effort over a derived token budget), which replaces the old minutes-era
// default of a fixed 8192-token medium-effort reasoning budget.
func legacyMashuraDerivedNoticeText() string {
	return "mashura settings were derived from old keys; run /mashura to see the new config block. " +
		"reviewer reasoning budgets follow the mashura level now (level default medium, derived budget 4096 tokens) " +
		"instead of the old fixed default (medium effort with 8192 tokens)."
}

// deriveMashuraFromLegacy builds the new block from old keys (B1):
//   - members: the panel the review tool points to; if there is no tool
//     mapping, the default panel.
//   - a tool that points to a different panel gets an override with that
//     panel's members. Tools with no mapping inherit the default panel
//     (round-2 finding #5: debug/decide/check must not inherit review's
//     members when review is the only mapped tool).
//   - a role with an explicit reasoning effort becomes an override level for
//     the matching tools: none → low, low → low (check's old default), medium
//     → medium, high and above → high. A role with only a token number and no
//     effort creates no override. Reviewer low previously sent reasoning;
//     under the level it means no reasoning — B1's stated mapping, kept.
//   - check's old default is explicit in the derived block ({low}) so the
//     cost profile survives. The built-in medium default for reviewer is
//     unchanged by derivation.
//   - oracle_enabled: false → level off. Otherwise level medium.
//   - a legacy panel in fusion mode is treated as a normal panel. Its mode,
//     server_tools, web_search_engine, server_tool_max_calls, and ~ prefixed
//     members are NOT carried into the block (the block runs members as a
//     plain panel); ParseModelPrefix rejects "~" members, so a legacy panel
//     named in a tool mapping whose members cannot be served is skipped
//     rather than copied.
func deriveMashuraFromLegacy(c Config) *MashuraConfig {
	m := &MashuraConfig{Level: MashuraLevelMedium}
	if !c.OracleEnabled {
		m.Level = MashuraLevelOff
	}
	servable := func(members []string) bool {
		for _, mm := range members {
			if strings.HasPrefix(mm, "~") {
				return false
			}
		}
		return true
	}
	// Members: panel the review tool points to, else the default panel.
	panelMembers := func(name string) []string {
		if p, ok := c.MashuraPanels[name]; ok && len(p.Models) > 0 && servable(p.Models) {
			return append([]string(nil), p.Models...)
		}
		return nil
	}
	// Unmapped tools must resolve to the default panel, exactly as before.
	defaultMembers := panelMembers("default")
	if name, ok := c.MashuraToolPanels["review"]; ok {
		if members := panelMembers(name); len(members) > 0 {
			m.Members = members
		}
	}
	if len(m.Members) == 0 {
		m.Members = defaultMembers
	}
	// Per-tool member overrides: a tool pointing to a different panel.
	m.Overrides = map[string]MashuraOverride{}
	for _, tool := range MashuraToolNames {
		panelName, mapped := c.MashuraToolPanels[tool]
		var members []string
		if mapped {
			members = panelMembers(panelName)
		} else {
			members = defaultMembers
		}
		if len(members) == 0 {
			continue
		}
		// Skip when it matches the block members (no override needed).
		if len(members) == len(m.Members) {
			same := true
			for i := range members {
				if members[i] != m.Members[i] {
					same = false
					break
				}
			}
			if same {
				continue
			}
		}
		if ov, ok := m.Overrides[tool]; ok {
			ov.Members = members
			m.Overrides[tool] = ov
		} else {
			m.Overrides[tool] = MashuraOverride{Members: members}
		}
	}
	// Role reasoning → override levels.
	toolsForRole := map[string][]string{
		"reviewer": {"review", "debug", "decide"},
		"check":    {"check"},
	}
	for role, tools := range toolsForRole {
		if role == "check" {
			if _, configured := c.MashuraRoles["check"]; !configured {
				// Preserve check's old default explicitly so the derived
				// block's check stays at low (amendment: check's cost profile).
				for _, tool := range tools {
					if ov, ok := m.Overrides[tool]; ok {
						ov.Level = MashuraLevelLow
						m.Overrides[tool] = ov
					} else {
						m.Overrides[tool] = MashuraOverride{Level: MashuraLevelLow}
					}
				}
				continue
			}
		}
		rc, ok := c.MashuraRoles[role]
		if !ok || rc.Reasoning == nil || rc.Reasoning.Effort == "" {
			continue // only effort creates an override
		}
		level := ""
		switch rc.Reasoning.Effort {
		case "none":
			level = MashuraLevelLow
		case "low", "minimal", "off":
			level = MashuraLevelLow
		case "medium":
			level = MashuraLevelMedium
		case "high", "xhigh", "max":
			level = MashuraLevelHigh
		}
		if level == "" {
			continue
		}
		for _, tool := range tools {
			if ov, ok := m.Overrides[tool]; ok {
				ov.Level = level
				m.Overrides[tool] = ov
			} else {
				m.Overrides[tool] = MashuraOverride{Level: level}
			}
		}
	}
	if len(m.Overrides) == 0 {
		m.Overrides = nil
	}
	return m
}

// resolveSandboxImage returns configured when non-empty (flag/env/file already
// applied by the caller), else the image pinned into this binary at release
// time, else — dev builds only — the unpinned DevSandboxImage plus a one-line
// warning on stderr.
func resolveSandboxImage(configured string) string {
	if configured != "" {
		return configured
	}
	if buildinfo.SandboxImage != "" {
		return buildinfo.SandboxImage
	}
	warnDevImageOnce.Do(func() {
		fmt.Fprintln(os.Stderr, "warning: unpinned dev sandbox image ("+buildinfo.DevSandboxImage+")")
	})
	return buildinfo.DevSandboxImage
}

// DefaultSandboxImage reports the image used when nothing is configured: the
// pinned release digest, or the unpinned dev image for non-release builds.
// Unlike resolveSandboxImage it never prints a warning.
func DefaultSandboxImage() string {
	if buildinfo.SandboxImage != "" {
		return buildinfo.SandboxImage
	}
	return buildinfo.DevSandboxImage
}

// DefaultConfigPath returns the config file path used when --config is not
// given (WAKIL_CONFIG, else $XDG_CONFIG_HOME/wakil/config.json, else
// ~/.config/wakil/config.json). Since v0.8.21 the XDG_CONFIG_HOME is honored:
// the resolution order is WAKIL_CONFIG > XDG_CONFIG_HOME > ~/.config.
func DefaultConfigPath() string { return defaultConfigPath() }

func defaultConfigPath() string {
	if x := os.Getenv("WAKIL_CONFIG"); x != "" {
		return x
	}
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" && filepath.IsAbs(x) {
		return filepath.Join(x, "wakil", "config.json")
	}
	return legacyConfigPath()
}

// legacyConfigPath is the pre-v0.8.21 default config file location. It is
// the fallback when XDG_CONFIG_HOME is not set, and the location checked by
// the one-time notice (and the no-silent-switch fallback) when it is.
func legacyConfigPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "wakil", "config.json")
}

// xdgConfigMovedNoticeOnce guarantees the XDG transition notice fires at most
// once per process (one session), like the other removed-key notices.
var xdgConfigMovedNoticeOnce sync.Once

// resolveXDGConfigPath applies the XDG transition rule (v0.8.21 F3) to a
// default-resolved cfgPath (no --config, no WAKIL_CONFIG). When
// XDG_CONFIG_HOME redirects the default config location and the user still
// has a config file at the legacy ~/.config/wakil path, Wakil never
// silently switches away from it: if the XDG path has no file yet, the
// legacy file stays in use until the user moves it themselves, and a
// one-time notice says so (Wakil never moves, copies or deletes user
// config files). When the XDG path has a file, that file wins (the
// resolution order) and the notice still warns that the legacy file is
// now ignored. Pure decision logic (no output), so tests assert the
// resolved path and the notice text directly.
func resolveXDGConfigPath(cfgPath string) (string, string) {
	xdg := os.Getenv("XDG_CONFIG_HOME")
	if xdg == "" || !filepath.IsAbs(xdg) || cfgPath == "" {
		return cfgPath, ""
	}
	legacy := legacyConfigPath()
	if legacy == "" || legacy == cfgPath {
		return cfgPath, ""
	}
	if _, err := os.Stat(legacy); err != nil {
		return cfgPath, ""
	}
	notice := fmt.Sprintf("note: config found at %s; Wakil now uses %s (per XDG_CONFIG_HOME) — move it yourself if you want; Wakil never moved it", legacy, cfgPath)
	if _, err := os.Stat(cfgPath); os.IsNotExist(err) {
		return legacy, notice
	}
	return cfgPath, notice
}

// NoConfigError reports that there is no usable configuration: the default
// config file is missing (FileExists false), or it exists but defines no
// endpoint (FileExists true, e.g. the endpoint-less stub that 0.6.2 and older
// wrote on first start). The caller decides what to offer; LoadConfig never
// writes a file.
type NoConfigError struct {
	Path       string
	FileExists bool
}

func (e *NoConfigError) Error() string {
	if e.FileExists {
		return fmt.Sprintf("no endpoint configured in %s: run `wakil init --force` (the file is backed up first), or add an \"endpoints\" block (README Quickstart)", e.Path)
	}
	return "no config: run `wakil init` (or see README Quickstart)"
}

// ApplyConfigApproval applies the standing "approval": "auto" config setting
// to a Config produced by LoadConfig. Only the interactive TUI start calls it:
// `wakil run` (headless, scripts) must never widen its approvals from a file
// written for interactive use. An explicit --auto already set AutoApprove.
// The setting counts as explicit for this run, so a remembered per-folder
// preference does not switch it off.
func ApplyConfigApproval(cfg *Config) {
	if cfg.Approval == "auto" && !cfg.AutoApprove {
		cfg.AutoApprove = true
		cfg.AutoExplicit = true
	}
}

// ConfigPathFromArgs returns the config file path LoadConfig would read for
// argv (the --config flag, else WAKIL_CONFIG, else $XDG_CONFIG_HOME/wakil/
// config.json, else ~/.config/wakil/config.json) and whether it was given
// explicitly with --config.
func ConfigPathFromArgs(argv []string) (path string, explicit bool) {
	path = defaultConfigPath()
	for i := 0; i < len(argv); i++ {
		switch {
		case (argv[i] == "--config" || argv[i] == "-config") && i+1 < len(argv):
			path, explicit = argv[i+1], true
		case strings.HasPrefix(argv[i], "--config="):
			path, explicit = argv[i][len("--config="):], true
		case strings.HasPrefix(argv[i], "-config="):
			path, explicit = argv[i][len("-config="):], true
		}
	}
	return path, explicit
}

// LoadConfig resolves configuration from all sources.
func LoadConfig(argv []string) (Config, error) {
	cfg := DefaultConfig()
	// Blank the image so "unset" is distinguishable from an explicit value;
	// resolveSandboxImage fills it in after flag/env/file are applied.
	cfg.Image = ""
	// Same for the deprecated exec_mode and sandbox.backend: resolveBackend
	// needs to know which one the user actually set (file, env or flag).
	cfg.ExecMode = ""
	cfg.Sandbox.Backend = ""

	// 1) config file (explicit --config handled by pre-scan; else default path)
	cfgPath, cfgPathExplicit := ConfigPathFromArgs(argv)
	cfgFileExists := false
	// XDG transition (v0.8.21 F3): never silently switch away from a config
	// the user still has at the legacy path (see resolveXDGConfigPath).
	if cfgPath != "" && !cfgPathExplicit && os.Getenv("WAKIL_CONFIG") == "" {
		resolved, notice := resolveXDGConfigPath(cfgPath)
		cfgPath = resolved
		if notice != "" {
			xdgConfigMovedNoticeOnce.Do(func() {
				fmt.Fprintln(os.Stderr, notice)
			})
		}
	}
	if cfgPath != "" {
		b, err := os.ReadFile(cfgPath)
		if err != nil {
			if !os.IsNotExist(err) {
				return cfg, fmt.Errorf("reading %s: %w", cfgPath, err)
			}
			// No file: nothing is written. Built-in defaults, env and flags
			// still apply; if they name no endpoint either, resolveEndpoint
			// fails and the error becomes a NoConfigError below.
		} else if err := json.Unmarshal(b, &cfg); err != nil {
			return cfg, fmt.Errorf("parsing %s: %w", cfgPath, err)
		} else {
			cfgFileExists = true
			// A legacy oracle_endpoint key is no longer a user config key:
			// the file still loads, but the value is ignored (tests reach
			// the transport endpoint through a test-only hook instead).
			var probe struct {
				OracleEndpoint       string `json:"oracle_endpoint"`
				OracleTimeoutSeconds *int   `json:"oracle_timeout_seconds"`
				GoogleAPIKey         string `json:"google_api_key"`
				GoogleCX             string `json:"google_cx"`
				CorrectionCapture    *bool  `json:"correction_capture"`
			}
			if err := json.Unmarshal(b, &probe); err == nil {
				if probe.OracleEndpoint != "" {
					oracleEndpointNoticeOnce.Do(func() {
						fmt.Fprintln(os.Stderr, "oracle_endpoint is ignored — Mashūra uses the OpenRouter transport")
					})
				}
				// google_api_key / google_cx were removed in 0.8.3: a config
				// that still carries them loads with one notice.
				if probe.GoogleAPIKey != "" || probe.GoogleCX != "" {
					googleRemovedNoticeOnce.Do(func() {
						fmt.Fprintln(os.Stderr, "google_api_key / google_cx were removed in 0.8.3 — the google_search and google_fetch_url tools no longer exist; searxng serves the same role")
					})
				}
				// correction_capture's feature was removed in 0.8.4: a config
				// that still carries the key loads with one notice, whatever
				// value it carries. The probe is a *bool so presence is told
				// from absent — the same shape as OracleTimeoutSeconds above.
				if probe.CorrectionCapture != nil {
					correctionCaptureRemovedNoticeOnce.Do(func() {
						fmt.Fprintln(os.Stderr, "correction_capture was removed in 0.8.4 — the key is accepted and ignored")
					})
				}
				// Explicit 0 in the file selects idle+total semantics; without
				// this probe the merged value 0 is indistinguishable from
				// DefaultConfig's 300. A MashūraTimeoutSeconds: 0 in the file
				// means the same via the canonical alias merge below.
				if probe.OracleTimeoutSeconds != nil && *probe.OracleTimeoutSeconds == 0 {
					cfg.OracleTimeoutExplicitZero = true
				}
			}
		}
	}

	// sandbox.docker.allow_userns is the documented key; the top-level
	// docker_allow_userns is its legacy alias. Before this fold the documented
	// key was silently ignored (the flag then had no effect).
	if cfg.Sandbox.Docker.AllowUserns {
		cfg.DockerAllowUserns = true
	}
	cfg.Sandbox.Docker.AllowUserns = cfg.DockerAllowUserns

	// sandbox.image (config file) wins over the legacy top-level "image" key.
	if cfg.Sandbox.Image != "" {
		cfg.Image = cfg.Sandbox.Image
	}

	// Canonical mashura_* keys win over the legacy oracle_* spelling when both are
	// set. After this merge the rest of the code reads only the Oracle* fields.
	if cfg.MashuraMaxTokens != 0 {
		cfg.OracleMaxTokens = cfg.MashuraMaxTokens
	}
	if cfg.MashuraTimeoutSeconds != 0 {
		cfg.OracleTimeoutSeconds = cfg.MashuraTimeoutSeconds
	}
	if cfg.MashuraMode != "" {
		cfg.WFOracleMode = cfg.MashuraMode
	}
	if cfg.MashuraReviewBudgetUSD < 0 {
		return cfg, fmt.Errorf("mashura_review_budget_usd must be >= 0 (got %g; 0 = off)", cfg.MashuraReviewBudgetUSD)
	}

	// Legacy mashura_* timeout alias feeds OracleTimeoutSeconds via the
	// merge above; sibling aliases are folded here too. An explicit merged 0
	// (from either spelling) still resolves through OracleTimeoutExplicitZero
	// (set from the file probe below).

	// The new mashura block (Group A) vs legacy keys (Group B). Old keys are
	// interpreted at load time only; the file on disk is never rewritten.
	// When the block is absent and legacy keys are present, derive the block
	// from them (B1). When both are present, the block wins and one notice
	// lists the ignored old keys (B2).
	if cfg.Mashura != nil {
		if names := legacyMashuraKeysSuperseded(cfg); len(names) > 0 {
			mashuraDerivedNoticeOnce.Do(func() {
				fmt.Fprintln(os.Stderr, "mashura block present; ignoring old keys: "+strings.Join(names, ", "))
			})
		}
	} else if names := legacyMashuraKeysPresent(cfg); len(names) > 0 {
		cfg.Mashura = deriveMashuraFromLegacy(cfg)
		mashuraDerivedNoticeOnce.Do(func() {
			fmt.Fprintln(os.Stderr, legacyMashuraDerivedNoticeText())
		})
	}

	switch cfg.Approval {
	case "", "ask", "auto":
	default:
		return cfg, fmt.Errorf("approval must be \"ask\" or \"auto\" (got %q)", cfg.Approval)
	}

	// Validate MashuraFallbackModel: if set, it must have a supported provider
	// prefix. This catches misconfiguration at load time rather than at call
	// time (where the error is a confusing "unknown provider").
	if cfg.MashuraFallbackModel != "" {
		if !strings.HasPrefix(cfg.MashuraFallbackModel, "anthropic:") &&
			!strings.HasPrefix(cfg.MashuraFallbackModel, "openrouter:") {
			return cfg, fmt.Errorf(
				"mashura_fallback_model %q must include a provider prefix "+
					"(e.g. \"openrouter:anthropic/claude-sonnet-4\" or \"anthropic:claude-sonnet-4-6\")",
				cfg.MashuraFallbackModel)
		}
	}

	// Validate server tool types in named panels. Each must be a known
	// OpenRouter server tool type.
	validServerTools := map[string]bool{
		"openrouter:web_search": true,
		"openrouter:web_fetch":  true,
		"openrouter:datetime":   true,
		"google:search":         true,
		"google:maps":           true,
		"google:url_context":    true,
	}
	validEngines := map[string]bool{
		"":           true, // default = "auto"
		"auto":       true,
		"native":     true,
		"exa":        true,
		"firecrawl":  true,
		"parallel":   true,
		"perplexity": true,
	}
	for pname, p := range cfg.MashuraPanels {
		for _, st := range p.ServerTools {
			if !validServerTools[st] {
				return cfg, fmt.Errorf(
					"mashura_panels.%s.server_tools: unknown tool type %q "+
						"(supported: openrouter:web_search, openrouter:web_fetch, openrouter:datetime, google:search, google:maps, google:url_context)",
					pname, st)
			}
		}
		// Engine without web_search is silently dropped — warn at load time.
		if p.WebSearchEngine != "" && len(p.ServerTools) > 0 {
			hasWebSearch := false
			for _, st := range p.ServerTools {
				if st == "openrouter:web_search" {
					hasWebSearch = true
					break
				}
			}
			if !hasWebSearch {
				return cfg, fmt.Errorf(
					"mashura_panels.%s.web_search_engine: set but openrouter:web_search is not in server_tools",
					pname)
			}
			if !validEngines[p.WebSearchEngine] {
				return cfg, fmt.Errorf(
					"mashura_panels.%s.web_search_engine: invalid engine %q "+
						"(supported: auto, native, exa, firecrawl, parallel, perplexity)",
					pname, p.WebSearchEngine)
			}
		}
		if p.ServerToolMaxCalls < 0 {
			return cfg, fmt.Errorf(
				"mashura_panels.%s.server_tool_max_calls: must be >= 0 (0 = default)",
				pname)
		}
		// max_calls without tools is silently dropped — warn at load time.
		if p.ServerToolMaxCalls > 0 && len(p.ServerTools) == 0 {
			return cfg, fmt.Errorf(
				"mashura_panels.%s.server_tool_max_calls: set but server_tools is empty",
				pname)
		}
	}

	// 2) environment
	envStr(&cfg.SearXngURL, "SEARXNG_URL")
	envStr(&cfg.MentionBase, "WAKIL_MENTION_BASE")
	// ILM_* env vars are legacy aliases. WAKIL_* is the preferred namespace.
	// WAKIL_* takes precedence (checked last — last non-empty write wins).
	envStr(&cfg.BaseURL, "ILM_BASE_URL")
	envStr(&cfg.BaseURL, "WAKIL_BASE_URL")
	envStr(&cfg.Host, "ILM_HOST")
	envStr(&cfg.Host, "WAKIL_HOST")
	envInt(&cfg.Port, "ILM_PORT")
	envInt(&cfg.Port, "WAKIL_PORT")
	envStr(&cfg.APIKey, "ILM_API_KEY")
	envStr(&cfg.APIKey, "WAKIL_API_KEY")
	envStr(&cfg.Model, "ILM_MODEL")
	envStr(&cfg.Model, "WAKIL_MODEL")
	envStr(&cfg.ExecMode, "ILM_EXEC_MODE")
	envStr(&cfg.ExecMode, "WAKIL_EXEC_MODE")
	envStr(&cfg.Sandbox.Backend, "WAKIL_SANDBOX_BACKEND")
	envStr((*string)(&cfg.OutputMode), "WAKIL_OUTPUT_MODE")
	envStr((*string)(&cfg.ClipboardMode), "WAKIL_CLIPBOARD_MODE")
	envStr(&cfg.Image, "ILM_CONTAINER_IMAGE")
	envStr(&cfg.Image, "WAKIL_IMAGE")
	envStr(&cfg.WorkDir, "ILM_WORKDIR")
	envStr(&cfg.WorkDir, "WAKIL_WORKDIR")
	envStr(&cfg.HostWorkDir, "ILM_HOST_WORKDIR")
	envStr(&cfg.HostWorkDir, "WAKIL_HOST_WORKDIR")
	envBool(&cfg.DockerSocket, "ILM_DOCKER_SOCKET")
	envBool(&cfg.DockerSocket, "WAKIL_DOCKER_SOCKET")
	envStr(&cfg.SSHSigning, "ILM_SSH_SIGNING")
	envStr(&cfg.SSHSigning, "WAKIL_SSH_SIGNING")
	envBool(&cfg.KVRDisabled, "WAKIL_KVR_DISABLED")
	envInt(&cfg.KVRMaxEntries, "WAKIL_KVR_MAX_ENTRIES")
	envInt(&cfg.KVRSweepIntervalSecs, "WAKIL_KVR_SWEEP_INTERVAL_SECS")
	envInt(&cfg.KVRSnapshotIntervalSecs, "WAKIL_KVR_SNAPSHOT_INTERVAL_SECS")
	envBool(&cfg.TraceSessions, "WAKIL_TRACE_SESSIONS")
	envStr(&cfg.TraceDir, "WAKIL_TRACE_DIR")
	envStr(&cfg.ContextMode, "WAKIL_CONTEXT_MODE")
	envStr(&cfg.PromptMode, "WAKIL_PROMPT_MODE")
	envStr(&cfg.ContextModules, "WAKIL_CONTEXT_MODULES")

	// 3) flags (highest precedence)
	//
	// Flags bind directly to cfg (which already carries file+env values), so
	// Parse layers them without temp-variable copy-back. The help printer
	// would then show a user's own config/env values as "(default ...)", so
	// after registration the endpoint flags' printed defaults are reset to
	// the true built-in defaults below. Runtime precedence is untouched.
	fs := flag.NewFlagSet("wakil", flag.ContinueOnError)
	fs.StringVar(&cfg.BaseURL, "base-url", cfg.BaseURL, "endpoint base URL (overrides host and port)")
	fs.StringVar(&cfg.SearXngURL, "searxng-url", cfg.SearXngURL, "SearXNG base URL (enables native searxng_search tool)")
	fs.StringVar(&cfg.MentionBase, "mention-base", cfg.MentionBase, "base directory for @ file mentions (default: current directory)")
	fs.StringVar(&cfg.Host, "host", cfg.Host, "endpoint host (alternative to base-url)")
	fs.IntVar(&cfg.Port, "port", cfg.Port, "endpoint port (used with --host, default 11400)")
	fs.StringVar(&cfg.APIKey, "api-key", cfg.APIKey, "API key (sent as Bearer token)")
	fs.StringVar(&cfg.Model, "model", cfg.Model, "model name")
	fs.StringVar(&cfg.ExecMode, "exec", cfg.ExecMode, "DEPRECATED alias of --sandbox: docker|direct")
	fs.StringVar(&cfg.Sandbox.Backend, "sandbox", cfg.Sandbox.Backend, "sandbox backend: hisn when usable, else docker|hisn|direct (direct = no sandbox)")
	fs.StringVar((*string)(&cfg.OutputMode), "output-mode", string(cfg.OutputMode), "TUI output mode: debug|simple")
	fs.StringVar(&cfg.Image, "sandbox-image", cfg.Image, "sandbox container image (docker mode); overrides config sandbox.image and the image pinned into release builds")
	fs.StringVar(&cfg.Image, "image", cfg.Image, "alias of --sandbox-image")
	fs.StringVar(&cfg.AttachImage, "attach-image", cfg.AttachImage, "path to an image file to attach to the first message (png, jpeg, gif, webp; comma-separate for multiple)")
	fs.StringVar(&cfg.WorkDir, "workdir", cfg.WorkDir, "working directory inside the container")
	fs.StringVar(&cfg.HostWorkDir, "host-workdir", cfg.HostWorkDir, "host path bind-mounted into container (files appear here locally)")
	fs.BoolVar(&cfg.DockerSocket, "docker-sock", cfg.DockerSocket, "pass host docker socket into the sandbox so the agent can start host containers (default: off; use --docker-sock=true to enable)")
	fs.StringVar(&cfg.SSHSigning, "ssh-signing", cfg.SSHSigning, "SSH commit signing in the sandbox: off|auto|<path to .pub> (auto reads the host git config; agent socket is passed through, the private key never enters the sandbox)")
	fs.String("config", cfgPath, "path to config file")
	fs.BoolVar(&cfg.Resume, "resume", false, "resume the most recent session in this workspace")
	fs.StringVar(&cfg.ResumeID, "resume-id", "", "resume a session by chat_id (or unique prefix) — searches all workspaces")
	fs.BoolVar(&cfg.ListSessions, "list-sessions", false, "list saved sessions for this workspace and exit")
	fs.BoolVar(&cfg.AllSessions, "all", false, "with --resume/--list-sessions: ignore workspace scoping, use every folder")
	fs.BoolVar(&cfg.AutoApprove, "auto", false, "auto-approve all tool calls without prompting")
	var traceFlag bool
	fs.BoolVar(&traceFlag, "trace", false, "enable rich JSONL trace capture for this session (overrides trace_sessions config); also writes the phase timeline (see WAKIL_TRACE)")
	fs.StringVar(&cfg.TraceDir, "trace-dir", cfg.TraceDir, "directory for trace files (default ~/.local/share/wakil/traces)")
	fs.StringVar(&cfg.ContextMode, "context-mode", cfg.ContextMode, "context mode: long-session (default, finished requests collapsed to Q+A with archive pointers) | standard (full history sent)")
	fs.StringVar(&cfg.PromptMode, "prompt-mode", cfg.PromptMode, "prompt mode: full (default, complete system prompt) | core (core-only preamble, extension lazy-loaded on task detection)")
	fs.StringVar(&cfg.ContextModules, "context-modules", cfg.ContextModules, "context modules: off (default, full tool array) | on (core tools in the array, deferred tools reached through load_module/call_tool)")
	fs.StringVar(&cfg.ThinkEffort, "think", "", "set the reasoning/thinking effort level for the main model: off|none|minimal|low|medium|high|xhigh|max (session-scoped; overrides config and /think)")
	// Help must show only built-in defaults, never the user's own file/env
	// values that cfg currently carries. Reset every printed default to the
	// sentinel that DefaultConfig() would register so --help looks the same
	// with or without a config. The bound values are unchanged; Parse only
	// writes when the flag is given.
	hideOverlaidDefaults(fs)
	fs.Usage = func() {
		out := fs.Output()
		fmt.Fprintln(out, "Usage: wakil [flags] [workspace-path]")
		fmt.Fprintln(out, "\n  workspace-path  directory to mount into the sandbox (docker mode)")
		fmt.Fprintln(out, "                  or work in (direct mode); defaults to the current directory.")
		fmt.Fprintln(out, "\nSubcommands:")
		fmt.Fprintln(out, "  init             Create or update configuration")
		fmt.Fprintln(out, "  auth             Manage OAuth authentication")
		fmt.Fprintln(out, "  config show      Show effective configuration with sources")
		fmt.Fprintln(out, "  doctor           Check sandbox runtime and configuration health")
		fmt.Fprintln(out, "  run              Run a task headlessly")
		fmt.Fprintln(out, "  plan gc          List or remove stale plan memory entries")
		fmt.Fprintln(out, "  state            Manage project state migrations")
		fmt.Fprintln(out, "  sandbox trust    Approve a project's .wakil/sandbox.json")
		fmt.Fprintln(out, "  version          Print version information")
		fmt.Fprintln(out, "\nFlags:")
		fs.PrintDefaults()
	}
	if err := fs.Parse(argv); err != nil {
		return cfg, err
	}
	// --workdir on the command line is the explicit project (0.5.0); a value
	// from the file or WAKIL_WORKDIR is not (see ProjectDir).
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "workdir" {
			cfg.WorkDirFlag = true
		}
		if f.Name == "host-workdir" {
			cfg.hostWorkDirFlag = true
		}
	})

	// Record which flags were explicitly passed — needed to distinguish
	// "user set --model/--base-url" (overrides the selected endpoint) from
	// "flag default carried the config value through".
	flagsSet := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { flagsSet[f.Name] = true })

	// Anything still unset falls back to the build-time pinned digest, or the
	// unpinned dev image (with a one-line warning) for non-release builds.
	cfg.Image = resolveSandboxImage(cfg.Image)

	// Record explicit-this-run overrides for the per-repo settings restore
	// feature (RestoreRepoStateApply/RestoreRepoStateResumeApply): a --model/ILM_MODEL or --auto set for THIS
	// invocation always wins over a remembered folder preference.
	cfg.ModelExplicit = flagsSet["model"] || os.Getenv("ILM_MODEL") != "" || os.Getenv("WAKIL_MODEL") != ""
	cfg.EndpointExplicit = flagsSet["base-url"] || flagsSet["host"] || flagsSet["port"] ||
		os.Getenv("WAKIL_ENDPOINT") != "" || os.Getenv("ILM_ENDPOINT") != "" ||
		os.Getenv("WAKIL_BASE_URL") != "" || os.Getenv("ILM_BASE_URL") != ""
	cfg.AutoExplicit = flagsSet["auto"]
	cfg.ContextModeExplicit = flagsSet["context-mode"]
	cfg.PromptModeExplicit = flagsSet["prompt-mode"]
	cfg.ContextModulesExplicit = flagsSet["context-modules"]
	cfg.ThinkExplicit = flagsSet["think"]

	// Validate --think effort level at load time so a typo fails immediately
	// rather than silently sending an invalid effort string to the provider.
	if cfg.ThinkExplicit && cfg.ThinkEffort != "" {
		if err := validateReasoningSpec("think", ReasoningSpec{Effort: cfg.ThinkEffort}); err != nil {
			return cfg, fmt.Errorf("--think: %w", err)
		}
	}

	// Resolve trace: --trace flag enables for this run; config trace_sessions makes
	// it the standing default. Either way cfg.Trace is the single bit callers check.
	cfg.Trace = cfg.TraceSessions || traceFlag
	cfg.TraceTimeline = traceFlag

	// Derive a default trace directory when tracing is enabled but none was set.
	// Follows the same XDG convention as the session store.
	if cfg.Trace && cfg.TraceDir == "" {
		if x := os.Getenv("XDG_DATA_HOME"); x != "" {
			cfg.TraceDir = filepath.Join(x, "wakil", "traces")
		} else if home, err := os.UserHomeDir(); err == nil {
			cfg.TraceDir = filepath.Join(home, ".local", "share", "wakil", "traces")
		}
	}

	// Expand a leading ~ in trace_dir from any source (config file, env, flag).
	// Go does not expand tildes; a literal "~/.local/…" in config.json would
	// create a directory named "~" under the data home. The auto-default above
	// uses os.UserHomeDir() correctly, but explicitly set values do not.
	cfg.TraceDir = expandTilde(cfg.TraceDir)

	// Construct base_url from host+port if not set directly.
	if cfg.BaseURL == "" && cfg.Host != "" {
		port := cfg.Port
		if port == 0 {
			port = 11400
		}
		cfg.BaseURL = fmt.Sprintf("http://%s:%d", cfg.Host, port)
	}

	// Resolve the active endpoint. With an endpoints block, the selected entry
	// governs; without one, a single ilm-proxy endpoint is synthesized from the
	// legacy fields (exact pre-endpoints behavior). Env/flag overrides for
	// model and base_url apply on top of the selected endpoint.
	if err := resolveEndpoint(&cfg, flagsSet); err != nil {
		if errors.Is(err, errNoEndpoint) && !cfgPathExplicit && cfgPath != "" {
			return cfg, &NoConfigError{Path: cfgPath, FileExists: cfgFileExists}
		}
		return cfg, err
	}
	if err := validateSubagentEndpoint(cfg); err != nil {
		return cfg, err
	}
	warning, err := resolveBackend(&cfg)
	if err != nil {
		return cfg, err
	}
	if warning != "" {
		fmt.Fprintln(os.Stderr, warning)
	}

	if err := validateSandboxConfig(&cfg); err != nil {
		return cfg, err
	}

	// Resolve kvr effective state. KVRDisabled is the single opt-out
	// (default: false = enabled). Auto-disabled in direct mode (no sandbox to
	// run it in). Under hisn the store runs INSIDE the sandbox as a service;
	// whether it can (hisn version, a kvr-server binary the sandbox can run) is
	// decided when the backend is planned, with the reason in the banner.
	if cfg.KVRDisabled {
		// explicit opt-out
	} else if cfg.ExecMode != "docker" || cfg.Sandbox.Backend == SandboxBackendDirect {
		cfg.KVRDisabled = true // no sandbox, no staging store
	}
	// Normalize context_mode: "long" → "long-session", "" → "standard".
	// Done here (not inside validateContextLimits) because validateContextLimits
	// takes cfg by value — the write wouldn't reach the caller.
	if m, ok := NormalizeContextMode(cfg.ContextMode); ok {
		cfg.ContextMode = m
	}
	// Normalize prompt_mode: "" → "full".
	if m, ok := NormalizePromptMode(cfg.PromptMode); ok {
		cfg.PromptMode = m
	}
	if err := validateContextLimits(cfg); err != nil {
		return cfg, err
	}

	// Positional arg: the workspace directory. In docker mode it is bind-mounted
	// into the container; in direct mode it is the working directory. Precedence:
	// positional arg > configured/flagged path > current working directory.
	workspace := ""
	if rest := fs.Args(); len(rest) > 0 {
		workspace = rest[0]
	}
	if workspace != "" {
		abs, err := filepath.Abs(workspace)
		if err != nil {
			return cfg, fmt.Errorf("resolving workspace path %q: %w", workspace, err)
		}
		if info, statErr := os.Stat(abs); statErr != nil || !info.IsDir() {
			return cfg, fmt.Errorf("workspace path %q is not a directory", workspace)
		}
		workspace = abs
		cfg.workDirPositional = true
	}

	// WorkDirExplicit tracks the docker in-container path only: the --workdir
	// flag or a non-empty config-file work_dir. An ignored-as-workspace
	// work_dir still sets the in-container directory in docker mode, so it
	// still counts here (it only stopped steering the workspace).
	cfg.Sandbox.WorkDirExplicit = cfg.WorkDirFlag || cfg.WorkDir != ""

	// Resolve the workspace in one order (0.8.11): positional path,
	// --host-workdir, WAKIL_HOST_WORKDIR, then the current folder. The
	// config file keys host_work_dir / work_dir (and, in direct mode,
	// WAKIL_WORKDIR / ILM_WORKDIR) no longer steer it — a bare `wakil`
	// must behave exactly like `wakil .`. ignoredKeys records the ignored
	// settings that were set, so one startup line can name them.
	// Which layers set the work folder: cfg.HostWorkDir/cfg.WorkDir here
	// hold the overlaid value (file < env < flag). --host-workdir binds to
	// cfg.HostWorkDir, so a value with neither the flag nor the env set can
	// only have come from the config file; the same holds for cfg.WorkDir
	// without --workdir. The workspace below is then resolved from
	// positional / --host-workdir / WAKIL_HOST_WORKDIR / cwd only; every
	// other setting is recorded as ignored.
	hostWorkDirSet := cfg.HostWorkDir != ""
	workDirSet := cfg.WorkDir != ""
	fileHostWorkDir := hostWorkDirSet && !cfg.hostWorkDirFlag && os.Getenv("WAKIL_HOST_WORKDIR") == "" && os.Getenv("ILM_HOST_WORKDIR") == ""
	fileWorkDir := workDirSet && !cfg.WorkDirFlag && os.Getenv("WAKIL_WORKDIR") == "" && os.Getenv("ILM_WORKDIR") == ""
	var ignoredKeys []string
	if fileWorkDir {
		ignoredKeys = append(ignoredKeys, "work_dir in the config file")
	}
	if fileHostWorkDir {
		ignoredKeys = append(ignoredKeys, "host_work_dir in the config file")
	}
	// In direct mode the WAKIL_WORKDIR / ILM_WORKDIR values fold into
	// cfg.WorkDir through env, so "no flag and no positional arg" is what
	// makes them ignored rather than steering.
	if cfg.ExecMode == "direct" && !cfg.WorkDirFlag && workspace == "" {
		if os.Getenv("WAKIL_WORKDIR") != "" {
			ignoredKeys = append(ignoredKeys, "WAKIL_WORKDIR")
		}
		if os.Getenv("ILM_WORKDIR") != "" {
			ignoredKeys = append(ignoredKeys, "ILM_WORKDIR")
		}
	}
	cfg.ignoredWorkDirKeys = ignoredKeys

	// The one resolved workspace (0.8.11): positional > --host-workdir >
	// WAKIL_HOST_WORKDIR > cwd. Canonicalised the same way everywhere
	// (Abs + EvalSymlinks) so the resolved cwd gets the same normalization
	// the positional path always got.
	resolved := workspace
	if resolved == "" && (cfg.hostWorkDirFlag || os.Getenv("WAKIL_HOST_WORKDIR") != "" || os.Getenv("ILM_HOST_WORKDIR") != "") {
		resolved = cfg.HostWorkDir
	}
	if resolved == "" {
		if wd, err := os.Getwd(); err == nil {
			resolved = wd // default: the current directory
		}
	}
	if abs, err := filepath.Abs(resolved); err == nil {
		resolved = abs
	}
	if real, err := filepath.EvalSymlinks(resolved); err == nil {
		resolved = real
	}
	cfg.ResolvedWorkspace = resolved

	switch cfg.ExecMode {
	case "docker":
		// The mount is the one resolved workspace, in every source case.
		cfg.HostWorkDir = resolved
		if cfg.Sandbox.Backend == SandboxBackendHisn {
			// hisn mounts the workspace at the IDENTICAL host path, so the
			// agent root is the (symlink-resolved) host directory itself.
			wd, err := resolveHisnWorkspace(cfg.HostWorkDir)
			if err != nil {
				return cfg, err
			}
			if cfg.WorkDir != "" && filepath.Clean(cfg.WorkDir) != wd {
				return cfg, fmt.Errorf("--workdir %q conflicts with sandbox backend hisn, which mounts the workspace at its host path %q (omit --workdir)", cfg.WorkDir, wd)
			}
			cfg.HostWorkDir, cfg.WorkDir = wd, wd
			break
		}
		// Derive the in-container path from the host directory name so the agent
		// always sees the project at a predictable, descriptive location.
		if cfg.WorkDir == "" && cfg.HostWorkDir != "" {
			cfg.WorkDir = sandbox.DockerAgentRoot(cfg.HostWorkDir)
		}
		if cfg.WorkDir == "" {
			cfg.WorkDir = sandbox.DockerAgentRoot("")
		}
	case "direct":
		if workspace != "" {
			cfg.WorkDir = workspace
		}
		// The flag/env layers no longer steer the direct-mode folder
		// (0.8.11): only the positional arg and --workdir do. A non-flag
		// cfg.WorkDir (file, WAKIL_WORKDIR, ILM_WORKDIR) is the resolved
		// cwd instead; an empty WorkDir falls back to the cwd inside
		// NewDirectExecutor as before.
		if !cfg.WorkDirFlag && workspace == "" {
			cfg.WorkDir = ""
		}
		// An empty WorkDir falls back to the cwd inside NewDirectExecutor.
	}

	// "@" mention base: default to the launch cwd; always resolve to absolute.
	if cfg.MentionBase == "" {
		if wd, err := os.Getwd(); err == nil {
			cfg.MentionBase = wd
		}
	}
	if cfg.MentionBase != "" {
		if abs, err := filepath.Abs(cfg.MentionBase); err == nil {
			cfg.MentionBase = abs
		}
	}

	// Derive the default agent prompt path: agent.txt next to the config file.
	// Only set the default when cfgPath is non-empty and no explicit value was
	// supplied via the config file, env, or flags.
	if cfg.AgentPromptPath == "" && cfgPath != "" {
		cfg.AgentPromptPath = filepath.Join(filepath.Dir(cfgPath), "agent.txt")
	}

	// Style guide paths are host-side user files. Relative paths follow the
	// selected config file, not the project workspace or launch directory.
	if cfg.StyleGuidesEnabled && len(cfg.StyleGuidePaths) > 0 {
		baseDir := filepath.Dir(cfgPath)
		if cfgPath == "" {
			baseDir = "."
		}
		absBase, err := filepath.Abs(baseDir)
		if err != nil {
			return cfg, fmt.Errorf("resolving style guide config directory: %w", err)
		}
		for id, path := range cfg.StyleGuidePaths {
			path = expandTilde(path)
			if !filepath.IsAbs(path) {
				path = filepath.Join(absBase, path)
			}
			cfg.StyleGuidePaths[id] = filepath.Clean(path)
		}
	}

	// Normalize an explicitly-empty output_mode to the debug default (e.g. a
	// config file writing ""). Guarded by OutputModeIsValid in validateEnums.
	if cfg.OutputMode == "" {
		cfg.OutputMode = OutputModeDebug
	}

	// Normalize an explicitly-empty clipboard_mode to the auto default.
	// Guarded by ClipboardModeIsValid in validateEnums.
	if cfg.ClipboardMode == "" {
		cfg.ClipboardMode = ClipboardModeAuto
	}

	if err := validateEnums(cfg); err != nil {
		return cfg, err
	}
	if err := validateRolesConfig(&cfg); err != nil {
		return cfg, err
	}
	if err := validateTimeouts(cfg); err != nil {
		return cfg, err
	}
	if err := validateDockerConfig(cfg); err != nil {
		return cfg, err
	}
	if err := validateURLs(cfg); err != nil {
		return cfg, err
	}
	if err := validateExternalCommands(cfg); err != nil {
		return cfg, err
	}
	if err := validateOAuth(cfg); err != nil {
		return cfg, err
	}

	cfg.workDirLoaded = true
	return cfg, nil
}

// IgnoredWorkDirKeysLine is the one startup line for work-folder settings
// that no longer steer the workspace (0.8.11): the config file keys
// host_work_dir / work_dir (and WAKIL_WORKDIR / ILM_WORKDIR). Empty when
// none of them is set, so a default config never sees it.
func (c Config) IgnoredWorkDirKeysLine() string {
	if len(c.ignoredWorkDirKeys) == 0 {
		return ""
	}
	return "workspace: " + strings.Join(c.ignoredWorkDirKeys, ", ") + " ignored since 0.8.11 — start folder follows the current directory; to work in a folder, cd into it or run \"wakil <path>\""
}

// expandTilde replaces a leading "~/" (or bare "~") with the user's home
// directory. Any other path is returned unchanged. Used for trace_dir so a
// config value of "~/.local/share/wakil/traces" expands correctly.
func expandTilde(p string) string {
	if p == "" {
		return p
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return p
		}
		return filepath.Join(home, p[1:])
	}
	return p
}

func envStr(dst *string, key string) {
	if v := os.Getenv(key); v != "" {
		*dst = v
	}
}

func envBool(dst *bool, key string) {
	v := os.Getenv(key)
	switch strings.ToLower(v) {
	case "1", "true", "yes", "on":
		*dst = true
	case "0", "false", "no", "off":
		*dst = false
	case "":
		// unset — keep default
	default:
		log.Printf("config: invalid %s=%q (expected true/false/1/0/yes/no/on/off — ignored)", key, v)
	}
}

func envInt(dst *int, key string) {
	if v := os.Getenv(key); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			log.Printf("config: invalid %s=%q: %v (ignored)", key, v, err)
			return
		}
		*dst = n
	}
}

// resolveEndpoint populates cfg.Endpoint/EndpointName from the endpoints block,
// or synthesizes a legacy ilm-proxy endpoint when no block exists. It then
// applies explicit env/flag overrides (ILM_MODEL/WAKIL_MODEL/--model,
// ILM_BASE_URL/WAKIL_BASE_URL/--base-url) and mirrors the result into the
// legacy cfg.BaseURL/cfg.Model fields so existing call sites keep reading
// one source of truth.
// errNoEndpoint is the legacy "no endpoint at all" failure; its text is the
// pre-0.6.3 message and stays the one shown for an explicit --config file.
var errNoEndpoint = errors.New("proxy address required — set base_url (or host+port) in config, ILM_BASE_URL, or --base-url")

func resolveEndpoint(cfg *Config, flagsSet map[string]bool) error {
	modelOverridden := flagsSet["model"] || os.Getenv("ILM_MODEL") != "" || os.Getenv("WAKIL_MODEL") != ""
	baseURLOverridden := flagsSet["base-url"] || os.Getenv("ILM_BASE_URL") != "" || os.Getenv("WAKIL_BASE_URL") != ""

	if len(cfg.Endpoints) == 0 {
		// Legacy config: synthesize a single ilm-proxy endpoint from the
		// top-level fields. Behavior must be byte-identical to pre-endpoints
		// Wakil, including the original missing-URL error.
		if cfg.BaseURL == "" {
			return errNoEndpoint
		}
		cfg.Endpoint = EndpointConfig{
			Kind:    EndpointKindIlmProxy,
			BaseURL: cfg.BaseURL,
			Model:   cfg.Model, // default "ilm", possibly overridden by file/env/flag
		}
		cfg.EndpointName = "ilm"
		return nil
	}

	// Endpoints block present: select and validate.
	name := cfg.DefaultEndpoint
	if modelOverridden && len(cfg.Endpoints) > 0 {
		if epName, mName := SplitEndpointModel(*cfg, cfg.Model); epName != "" {
			name = epName
			cfg.Model = mName
		}
	}
	if name == "" {
		if len(cfg.Endpoints) == 1 {
			for n := range cfg.Endpoints {
				name = n
			}
		} else {
			return fmt.Errorf("endpoints block has %d entries — set default_endpoint to choose one", len(cfg.Endpoints))
		}
	}
	ep, ok := cfg.Endpoints[name]
	if !ok {
		return fmt.Errorf("default_endpoint %q not found in endpoints block", name)
	}
	if ep.Kind == "" {
		ep.Kind = EndpointKindOpenAI
	}
	switch ep.Kind {
	case EndpointKindOpenAI:
		if ep.Model == "" {
			return fmt.Errorf("endpoint %q: model is required for kind %q — set the literal model string the server expects (e.g. \"qwen3.6-35b\")", name, EndpointKindOpenAI)
		}
	case EndpointKindIlmProxy:
		if ep.Model == "" {
			ep.Model = "ilm" // proxy alias routing, current behavior
		}
	case EndpointKindGoogle:
		if ep.Model == "" {
			return fmt.Errorf("endpoint %q: model is required for kind %q — set the literal model string the server expects (e.g. \"gemini-2.5-pro\")", name, EndpointKindGoogle)
		}
		if ep.BaseURL == "" {
			ep.BaseURL = DefaultGoogleBaseURL
		}
	default:
		return fmt.Errorf("endpoint %q: unknown kind %q (want %q, %q, or %q)", name, ep.Kind, EndpointKindOpenAI, EndpointKindGoogle, EndpointKindIlmProxy)
	}
	if ep.BaseURL == "" {
		return fmt.Errorf("endpoint %q: base_url is required", name)
	}

	// Explicit env/flag overrides win over the endpoint entry.
	if modelOverridden {
		ep.Model = cfg.Model
	}
	if baseURLOverridden {
		ep.BaseURL = cfg.BaseURL
	}

	cfg.Endpoint = ep
	cfg.EndpointName = name
	// Mirror into the legacy fields — the rest of the code reads one set.
	cfg.BaseURL = ep.BaseURL
	cfg.Model = ep.Model
	return nil
}

// validateSubagentEndpoint checks that subagent_endpoint, when set to
// something other than "" or "inherit", names a key present in Endpoints.
// Called after resolveEndpoint so Endpoints is fully populated by the time
// this runs (env/flag overrides don't touch Endpoints, so ordering relative
// to those doesn't matter).
func validateSubagentEndpoint(cfg Config) error {
	switch cfg.SubagentEndpoint {
	case "", "inherit":
		return nil
	default:
		if _, ok := cfg.Endpoints[cfg.SubagentEndpoint]; !ok {
			return fmt.Errorf("subagent_endpoint %q not found in endpoints block", cfg.SubagentEndpoint)
		}
		return nil
	}
}

// WorkspacePath returns the effective workspace path for this config: the
// host mount in docker mode, or the working directory in direct mode. This
// is the raw path (not a hash) — callers that need a storage key pass it to
// agent.SessionHostDBPath / agent.MemoryDBPath / etc., which hash it via
// workspaceKey. An explicit WAKIL_WORKSPACE_PATH env var overrides both
// WorkDir and HostWorkDir so containers can pin the workspace identity
// regardless of cwd or mount path.
// WorkDirLoaded reports whether c came from LoadConfig. A false value with a
// non-empty WorkDir means a programmatic or literal config set it explicitly.
func (c Config) WorkDirLoaded() bool { return c.workDirLoaded }

func (c Config) WorkspacePath() string {
	if env := os.Getenv("WAKIL_WORKSPACE_PATH"); env != "" {
		return env
	}
	if c.ExecMode == "direct" {
		return c.WorkDir
	}
	return c.HostWorkDir
}

// ActiveEndpoint returns the resolved endpoint. For Configs built by hand
// (tests, subagents) that never went through LoadConfig, it synthesizes the
// legacy ilm-proxy shape from the top-level fields — preserving pre-endpoints
// behavior for every existing construction path.
func (c Config) ActiveEndpoint() EndpointConfig {
	if c.Endpoint.Kind != "" {
		return c.Endpoint
	}
	return EndpointConfig{
		Kind:    EndpointKindIlmProxy,
		BaseURL: c.BaseURL,
		Model:   c.Model,
	}
}

func (c Config) AuthHeader() string {
	return c.AuthHeaderFor(c.Endpoint)
}

// AuthHeaderFor returns the Authorization header value for an arbitrary
// endpoint entry: the endpoint's own auth_header (verbatim Authorization
// value) wins over the legacy api_key ("Bearer <key>") fallback. Mirrors
// AuthHeader() but works for any EndpointConfig, not just the currently
// active one — used to resolve a named endpoint that may differ from
// c.Endpoint (e.g. a subagent_endpoint override).
func (c Config) AuthHeaderFor(ep EndpointConfig) string {
	if EffectiveAuthMode(ep) == AuthModeOAuth {
		return ""
	}
	if ep.AuthHeader != "" {
		return ep.AuthHeader
	}
	if ep.APIKeyEnv != "" {
		if v := strings.TrimSpace(os.Getenv(ep.APIKeyEnv)); v != "" {
			return "Bearer " + v
		}
	}
	if c.APIKey == "" {
		return ""
	}
	return "Bearer " + c.APIKey
}

// IsOpenRouterHost reports whether rawURL targets OpenRouter's API. The rule is
// the exact three-host list shared across attribution headers, context limits,
// cost pricing, credential resolution, and the data policy: openrouter.ai,
// eu.openrouter.ai, us.openrouter.ai — and nothing else.
func IsOpenRouterHost(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		switch strings.ToLower(strings.TrimSpace(rawURL)) {
		case "openrouter.ai", "eu.openrouter.ai", "us.openrouter.ai":
			return true
		}
		return false
	}
	switch strings.ToLower(u.Hostname()) {
	case "openrouter.ai", "eu.openrouter.ai", "us.openrouter.ai":
		return true
	}
	return false
}

// OpenRouterCredentialSource classifies where ResolveOpenRouterCredential
// obtained (or looked for) its credential.
type OpenRouterCredentialSource string

const (
	OpenRouterSourceBackendConfig OpenRouterCredentialSource = "backend config"
	OpenRouterSourceEnvironment   OpenRouterCredentialSource = "environment"
)

// OpenRouterCredential describes the resolved OpenRouter Authorization header
// and where it came from, without ever formatting the secret in SourceDetail.
type OpenRouterCredential struct {
	AuthHeader   string
	Source       OpenRouterCredentialSource
	EndpointName string // non-empty when Source == OpenRouterSourceBackendConfig
	EnvVar       string // non-empty when Source == OpenRouterSourceEnvironment
}

// SourceLabel formats the credential source for /mashura display, never
// exposing any secret value.
func (r OpenRouterCredential) SourceLabel() string {
	if r.Source == OpenRouterSourceBackendConfig {
		if r.EndpointName != "" {
			return fmt.Sprintf("%s (%s)", r.Source, r.EndpointName)
		}
		return string(r.Source)
	}
	if r.EnvVar != "" {
		return fmt.Sprintf("%s (%s)", r.Source, r.EnvVar)
	}
	return string(r.Source)
}

// ownCredentialHeader returns the Authorization value an endpoint carries on
// its own: its auth_header, else Bearer + the value of its api_key_env
// variable. Unlike AuthHeaderFor it never falls back to the legacy global
// api_key, which belongs to the main route and must not be sent to a
// different OpenRouter endpoint.
func ownCredentialHeader(ep EndpointConfig) string {
	if ep.AuthHeader != "" {
		return ep.AuthHeader
	}
	if ep.APIKeyEnv != "" {
		if v := strings.TrimSpace(os.Getenv(ep.APIKeyEnv)); v != "" {
			return "Bearer " + v
		}
	}
	return ""
}

// EndpointCredentialHeader is the exported form of ownCredentialHeader: the
// Authorization value an endpoint carries on its own, never falling back to
// the legacy global api_key. Callers resolving a non-main endpoint use it so
// the main route's credential does not leak to a different target.
func EndpointCredentialHeader(ep EndpointConfig) string {
	return ownCredentialHeader(ep)
}

// ResolveOpenRouterCredential is the single credential resolver for OpenRouter
// requests made by Mashūra (and its availability/fallback checks). Order:
//  1. Active endpoint, if its base_url is an OpenRouter host. Uses AuthHeaderFor
//     directly (same function a main request uses). If that endpoint has no
//     credential, fails closed without falling back to any other endpoint or
//     the environment variable.
//  2. Otherwise the first configured OpenRouter endpoint, sorted by name, that
//     has a credential of its own (auth_header or api_key_env; never the
//     global api_key). OpenRouter endpoints without a credential are skipped.
//     When OpenRouter endpoints exist and none has a credential, fails closed
//     naming all of them, without falling back to the environment variable.
//  3. Environment variable named by OpenRouterAPIKeyEnv only when no
//     OpenRouter endpoint exists.
//
// An ilm-proxy endpoint with backend "openrouter" is not an OpenRouter host
// endpoint (the proxy holds the OpenRouter key server-side), so it falls through
// to (2) and (3).
func (c Config) ResolveOpenRouterCredential() (OpenRouterCredential, error) {
	active := c.ActiveEndpoint()
	if IsOpenRouterHost(active.BaseURL) {
		name := c.EndpointName
		if name == "" {
			name = "active"
		}
		hdr := c.AuthHeaderFor(active)
		res := OpenRouterCredential{
			AuthHeader:   hdr,
			Source:       OpenRouterSourceBackendConfig,
			EndpointName: name,
		}
		if hdr == "" {
			return res, fmt.Errorf("no credential on endpoint %s", name)
		}
		return res, nil
	}

	var noCred []string
	if len(c.Endpoints) > 0 {
		names := make([]string, 0, len(c.Endpoints))
		for name := range c.Endpoints {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			ep := c.Endpoints[name]
			if !IsOpenRouterHost(ep.BaseURL) {
				continue
			}
			hdr := ownCredentialHeader(ep)
			if hdr == "" {
				noCred = append(noCred, name)
				continue
			}
			return OpenRouterCredential{
				AuthHeader:   hdr,
				Source:       OpenRouterSourceBackendConfig,
				EndpointName: name,
			}, nil
		}
	}
	if len(noCred) > 0 {
		return OpenRouterCredential{
			Source:       OpenRouterSourceBackendConfig,
			EndpointName: noCred[0],
		}, fmt.Errorf("no credential on endpoint %s", strings.Join(noCred, ", "))
	}

	envName := c.OpenRouterAPIKeyEnv
	res := OpenRouterCredential{
		Source: OpenRouterSourceEnvironment,
		EnvVar: envName,
	}
	if envName != "" {
		if v := strings.TrimSpace(os.Getenv(envName)); v != "" {
			res.AuthHeader = "Bearer " + v
			return res, nil
		}
	}
	return res, fmt.Errorf("mashūra API key not set (%s)", envName)
}

// GoogleCredential describes the resolved Google AI Studio Authorization
// header and where it came from, without ever formatting the secret in
// SourceLabel.
type GoogleCredential struct {
	AuthHeader   string
	BaseURL      string
	Source       OpenRouterCredentialSource
	EndpointName string // non-empty when Source == OpenRouterSourceBackendConfig
	EnvVar       string // non-empty when Source == OpenRouterSourceEnvironment
}

// SourceLabel formats the credential source for display, never exposing any
// secret value. Matches OpenRouterCredential.SourceLabel.
func (c GoogleCredential) SourceLabel() string {
	if c.Source == OpenRouterSourceBackendConfig {
		if c.EndpointName != "" {
			return fmt.Sprintf("%s (%s)", c.Source, c.EndpointName)
		}
		return string(c.Source)
	}
	if c.EnvVar != "" {
		return fmt.Sprintf("%s (%s)", c.Source, c.EnvVar)
	}
	return string(c.Source)
}

// EffectiveGoogleAPIKeyEnv returns the env var name used for Google AI Studio
// credentials, defaulting to "GEMINI_API_KEY" when unset (keeps DefaultConfig
// unchanged).
func (c Config) EffectiveGoogleAPIKeyEnv() string {
	if s := strings.TrimSpace(c.GoogleAPIKeyEnv); s != "" {
		return s
	}
	return "GEMINI_API_KEY"
}

// ResolveGoogleCredential is the single credential resolver for Google AI
// Studio requests. Order:
//  1. Active endpoint, if its kind is "google". Uses AuthHeaderFor directly
//     (same function a main request uses). If that endpoint has no
//     credential, fails closed without falling back to any other endpoint
//     or the environment variable.
//  2. Otherwise the first configured Google endpoint, sorted by name, that
//     has a credential of its own (auth_header or api_key_env; never the
//     global api_key). Google endpoints without a credential are skipped.
//     When Google endpoints exist and none has a credential, fails closed
//     naming all of them, without falling back to the environment variable.
//  3. Environment variable named by GoogleAPIKeyEnv only when no Google
//     endpoint exists.
func (c Config) ResolveGoogleCredential() (GoogleCredential, error) {
	active := c.ActiveEndpoint()
	if active.Kind == EndpointKindGoogle {
		name := c.EndpointName
		if name == "" {
			name = "active"
		}
		hdr := c.AuthHeaderFor(active)
		baseURL := active.BaseURL
		if baseURL == "" {
			baseURL = DefaultGoogleBaseURL
		}
		res := GoogleCredential{
			AuthHeader:   hdr,
			BaseURL:      baseURL,
			Source:       OpenRouterSourceBackendConfig,
			EndpointName: name,
		}
		if hdr == "" {
			return res, fmt.Errorf("no credential on endpoint %s", name)
		}
		return res, nil
	}

	var noCred []string
	if len(c.Endpoints) > 0 {
		names := make([]string, 0, len(c.Endpoints))
		for name := range c.Endpoints {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			ep := c.Endpoints[name]
			if ep.Kind != EndpointKindGoogle {
				continue
			}
			hdr := ownCredentialHeader(ep)
			if hdr == "" {
				noCred = append(noCred, name)
				continue
			}
			baseURL := ep.BaseURL
			if baseURL == "" {
				baseURL = DefaultGoogleBaseURL
			}
			return GoogleCredential{
				AuthHeader:   hdr,
				BaseURL:      baseURL,
				Source:       OpenRouterSourceBackendConfig,
				EndpointName: name,
			}, nil
		}
	}
	if len(noCred) > 0 {
		return GoogleCredential{
			Source:       OpenRouterSourceBackendConfig,
			EndpointName: noCred[0],
		}, fmt.Errorf("no credential on endpoint %s", strings.Join(noCred, ", "))
	}

	envName := c.EffectiveGoogleAPIKeyEnv()
	res := GoogleCredential{
		BaseURL: DefaultGoogleBaseURL,
		Source:  OpenRouterSourceEnvironment,
		EnvVar:  envName,
	}
	if envName != "" {
		if v := strings.TrimSpace(os.Getenv(envName)); v != "" {
			res.AuthHeader = "Bearer " + v
			return res, nil
		}
		if envName == "GEMINI_API_KEY" {
			if v := strings.TrimSpace(os.Getenv("GOOGLE_API_KEY")); v != "" {
				res.EnvVar = "GOOGLE_API_KEY"
				res.AuthHeader = "Bearer " + v
				return res, nil
			}
		}
	}
	return res, fmt.Errorf("google API key not set (%s)", envName)
}

// NormalizeEndpoint resolves and validates a named entry from the Endpoints
// block, applying the same defaulting rules used when an endpoint becomes
// active (resolveEndpoint at config load, handleEndpointSwitch on /backend):
// Kind defaults to "openai" when empty; kind=ilm-proxy defaults Model to
// "ilm" when empty; kind=openai requires Model; base_url is always required.
// Unlike ActiveEndpoint(), this works for any key in Endpoints, not just the
// currently active one — used to resolve a subagent_endpoint override that
// may name a different entry than the session's current endpoint.
func (c Config) NormalizeEndpoint(name string) (EndpointConfig, error) {
	ep, ok := c.Endpoints[name]
	if !ok {
		return EndpointConfig{}, fmt.Errorf("endpoint %q not found in endpoints block", name)
	}
	if ep.Kind == "" {
		ep.Kind = EndpointKindOpenAI
	}
	switch ep.Kind {
	case EndpointKindOpenAI:
		if ep.Model == "" {
			return EndpointConfig{}, fmt.Errorf("endpoint %q: model is required for kind %q", name, EndpointKindOpenAI)
		}
	case EndpointKindIlmProxy:
		if ep.Model == "" {
			ep.Model = "ilm"
		}
	case EndpointKindGoogle:
		if ep.Model == "" {
			return EndpointConfig{}, fmt.Errorf("endpoint %q: model is required for kind %q", name, EndpointKindGoogle)
		}
		if ep.BaseURL == "" {
			ep.BaseURL = DefaultGoogleBaseURL
		}
	default:
		return EndpointConfig{}, fmt.Errorf("endpoint %q: unknown kind %q (want %q, %q, or %q)", name, ep.Kind, EndpointKindOpenAI, EndpointKindGoogle, EndpointKindIlmProxy)
	}
	if ep.BaseURL == "" {
		return EndpointConfig{}, fmt.Errorf("endpoint %q: base_url is required", name)
	}
	return ep, nil
}

// validateContextLimits checks the four context-management sizing fields for
// internal consistency. Called at the end of LoadConfig so any source
// (file/env/flag) is covered.
func validateContextLimits(cfg Config) error {
	if cfg.ToolCacheRetentionDays < 0 {
		return fmt.Errorf("tool_cache_retention_days must be >= 0 (got %d; 0 = never prune)", cfg.ToolCacheRetentionDays)
	}
	if cfg.CompactAt <= 0 {
		return fmt.Errorf("compact_at must be > 0 (got %d)", cfg.CompactAt)
	}
	if cfg.HardMaxBytes <= 0 {
		return fmt.Errorf("hard_max_bytes must be > 0 (got %d)", cfg.HardMaxBytes)
	}
	if cfg.KeepBytes <= 0 {
		return fmt.Errorf("keep_bytes must be > 0 (got %d)", cfg.KeepBytes)
	}
	if cfg.SummaryBytes <= 0 {
		return fmt.Errorf("summary_bytes must be > 0 (got %d)", cfg.SummaryBytes)
	}
	if cfg.KeepBytes+cfg.SummaryBytes >= cfg.CompactAt {
		return fmt.Errorf(
			"keep_bytes (%d) + summary_bytes (%d) = %d must be < compact_at (%d) — "+
				"otherwise compaction cannot reduce the transcript below its own trigger",
			cfg.KeepBytes, cfg.SummaryBytes, cfg.KeepBytes+cfg.SummaryBytes, cfg.CompactAt)
	}
	if cfg.CompactAt >= cfg.HardMaxBytes {
		return fmt.Errorf("compact_at (%d) must be < hard_max_bytes (%d)", cfg.CompactAt, cfg.HardMaxBytes)
	}
	// Backend-truth context sizing: the fallback ceiling must leave a positive
	// prompt budget after the reasoning + answer reservations are removed.
	if cfg.ContextTokensFallback <= 0 {
		return fmt.Errorf("context_tokens_fallback must be > 0 (got %d)", cfg.ContextTokensFallback)
	}
	if cfg.ReasoningBudgetTokens < 0 {
		return fmt.Errorf("reasoning_budget_tokens must be >= 0 (got %d)", cfg.ReasoningBudgetTokens)
	}
	if cfg.AnswerMarginTokens < 0 {
		return fmt.Errorf("answer_margin_tokens must be >= 0 (got %d)", cfg.AnswerMarginTokens)
	}
	if cfg.ReasoningBudgetTokens+cfg.AnswerMarginTokens >= cfg.ContextTokensFallback {
		return fmt.Errorf(
			"reasoning_budget_tokens (%d) + answer_margin_tokens (%d) must be < context_tokens_fallback (%d) — "+
				"otherwise no prompt budget remains under the fallback ceiling",
			cfg.ReasoningBudgetTokens, cfg.AnswerMarginTokens, cfg.ContextTokensFallback)
	}
	// Relative context guard fractions — only validated when at least one is set.
	if cfg.CompactAtFrac != 0 || cfg.KeepBytesFrac != 0 || cfg.HardMaxFrac != 0 {
		if cfg.CompactAtFrac <= 0 || cfg.CompactAtFrac >= 1.0 {
			return fmt.Errorf("compact_at_frac must be in (0,1), got %g", cfg.CompactAtFrac)
		}
		if cfg.KeepBytesFrac <= 0 || cfg.KeepBytesFrac >= cfg.CompactAtFrac {
			return fmt.Errorf("keep_bytes_frac (%g) must be > 0 and < compact_at_frac (%g)",
				cfg.KeepBytesFrac, cfg.CompactAtFrac)
		}
		if cfg.HardMaxFrac <= cfg.CompactAtFrac || cfg.HardMaxFrac > 1.0 {
			return fmt.Errorf("hard_max_frac (%g) must be in (compact_at_frac=%g, 1.0]",
				cfg.HardMaxFrac, cfg.CompactAtFrac)
		}
	}
	// context_capacity_frac: headroom fraction below the proxy's usable_ctx.
	// Valid range is [0, 1.0]; 0 = use default (DefaultConfig supplies 0.80).
	if cfg.ContextCapacityFrac < 0 || cfg.ContextCapacityFrac > 1.0 {
		return fmt.Errorf("context_capacity_frac must be in [0, 1.0], got %g (0 = use default)", cfg.ContextCapacityFrac)
	}
	// effective_ctx_max_chars: absolute cap on effective context. Negative is
	// invalid; 0 = disabled (use full backend-reported context).
	if cfg.EffectiveCtxMaxChars < 0 {
		return fmt.Errorf("effective_ctx_max_chars must be >= 0 (got %d; 0 = disabled)", cfg.EffectiveCtxMaxChars)
	}
	// Subagent budget overrides — reject negative values. Zero means "use default".
	if cfg.SubagentMaxToolIter < 0 {
		return fmt.Errorf("subagent_max_tool_iterations must be >= 0 (got %d; 0 = use default)", cfg.SubagentMaxToolIter)
	}
	if cfg.SubagentTurnToolBudget < 0 {
		return fmt.Errorf("subagent_turn_tool_budget must be >= 0 (got %d; 0 = use default)", cfg.SubagentTurnToolBudget)
	}
	if cfg.SubagentToolResultCap < 0 {
		return fmt.Errorf("subagent_tool_result_cap must be >= 0 (got %d; 0 = use default)", cfg.SubagentToolResultCap)
	}
	if cfg.SubagentTimeoutSeconds < 0 {
		return fmt.Errorf("subagent_timeout_seconds must be >= 0 (got %d; 0 = use default 360s)", cfg.SubagentTimeoutSeconds)
	}
	if cfg.SubagentSyncTimeoutSeconds < 0 {
		return fmt.Errorf("subagent_sync_timeout_seconds must be >= 0 (got %d; 0 = use default 600s)", cfg.SubagentSyncTimeoutSeconds)
	}
	// Subagent budget percentages: reject negative and > 100. Zero means
	// "use built-in default" (which is set in DefaultConfig).
	for _, b := range []struct {
		name string
		val  int
	}{
		{"subagents.budget.read", cfg.SubagentBudgetRead},
		{"subagents.budget.search", cfg.SubagentBudgetSearch},
		{"subagents.budget.edit", cfg.SubagentBudgetEdit},
		{"subagents.budget.verify", cfg.SubagentBudgetVerify},
		{"subagents.budget.reserve", cfg.SubagentBudgetReserve},
	} {
		if b.val < 0 {
			return fmt.Errorf("%s must be >= 0 (got %d; 0 = use default)", b.name, b.val)
		}
		if b.val > 100 {
			return fmt.Errorf("%s must be <= 100 (got %d)", b.name, b.val)
		}
	}
	// The reserve is carved out of each class budget; a class percentage that
	// does not exceed it would leave no work budget (the dispatch would fall
	// back to the floor, silently ignoring the configured number). Compare the
	// EFFECTIVE values (0 = built-in default 40/25/60/40, reserve 8).
	effReserve := cfg.SubagentBudgetReserve
	if effReserve == 0 {
		effReserve = 8
	}
	for _, c := range []struct {
		name string
		val  int
		def  int
	}{
		{"subagents.budget.read", cfg.SubagentBudgetRead, 40},
		{"subagents.budget.search", cfg.SubagentBudgetSearch, 25},
		{"subagents.budget.edit", cfg.SubagentBudgetEdit, 60},
		{"subagents.budget.verify", cfg.SubagentBudgetVerify, 40},
	} {
		eff := c.val
		if eff == 0 {
			eff = c.def
		}
		if eff <= effReserve {
			return fmt.Errorf("%s (%d) must be greater than subagents.budget.reserve (%d): the reserve is carved out of every class budget", c.name, eff, effReserve)
		}
	}
	if cfg.StreamIdleTimeoutSeconds < 0 {
		return fmt.Errorf("stream_idle_timeout_seconds must be >= 0 (got %d; 0 = use default 120s)", cfg.StreamIdleTimeoutSeconds)
	}
	if cfg.BgShellTimeoutSeconds < 0 {
		return fmt.Errorf("bg_shell_timeout_seconds must be >= 0 (got %d; 0 = use default 3600s)", cfg.BgShellTimeoutSeconds)
	}
	// Context mode: reject unknown values. Normalization ("long" → "long-session",
	// "" → "standard") is done in LoadConfig before this call; here we only
	// validate the (already-normalized) value.
	if cfg.ContextMode != "" {
		if _, ok := NormalizeContextMode(cfg.ContextMode); !ok {
			return fmt.Errorf("context_mode must be one of: standard, long-session (got %q)", cfg.ContextMode)
		}
	}
	// Prompt mode: reject unknown values. Normalization ("" → "full") is done
	// in LoadConfig before this call; here we only validate the (already-
	// normalized) value.
	if cfg.PromptMode != "" {
		if _, ok := NormalizePromptMode(cfg.PromptMode); !ok {
			return fmt.Errorf("prompt_mode must be one of: full, core (got %q)", cfg.PromptMode)
		}
	}
	if cfg.ContextCollapseMinBytes < 0 {
		return fmt.Errorf("context_collapse_min_bytes must be >= 0 (got %d)", cfg.ContextCollapseMinBytes)
	}
	if cfg.ContextCollapseCeilingTokens < 0 {
		return fmt.Errorf("context_collapse_ceiling_tokens must be >= 0 (got %d; 0 disables the absolute ceiling)", cfg.ContextCollapseCeilingTokens)
	}
	if cfg.ContextTailTurns < 0 {
		return fmt.Errorf("context_tail_turns must be >= 0 (got %d)", cfg.ContextTailTurns)
	}
	if cfg.ContextTailAnswerBytes < 0 {
		return fmt.Errorf("context_tail_answer_bytes must be >= 0 (got %d)", cfg.ContextTailAnswerBytes)
	}
	// Context prune: off|on; fractions must satisfy 0 < target < at < 1.
	switch cfg.ContextPrune {
	case "", "off", "on":
	default:
		return fmt.Errorf("context_prune must be one of: off, on (got %q)", cfg.ContextPrune)
	}
	if cfg.ContextPruneAt <= 0 || cfg.ContextPruneAt >= 1 {
		return fmt.Errorf("context_prune_at must be in (0, 1), got %g", cfg.ContextPruneAt)
	}
	if cfg.ContextPruneTarget <= 0 || cfg.ContextPruneTarget >= cfg.ContextPruneAt {
		return fmt.Errorf("context_prune_target (%g) must be in (0, context_prune_at=%g)", cfg.ContextPruneTarget, cfg.ContextPruneAt)
	}
	if cfg.ContextPruneProtect < 1 {
		return fmt.Errorf("context_prune_protect must be >= 1 (got %d)", cfg.ContextPruneProtect)
	}
	switch cfg.ContextPruneMarks {
	case "", "immediate", "on-trigger":
	default:
		return fmt.Errorf("context_prune_marks must be one of: immediate, on-trigger (got %q)", cfg.ContextPruneMarks)
	}
	// Token thresholds: 0 means "not set" — only the fractions apply. When
	// set, the existing min() rule applies. Both must be set together
	// (target < at) when either is set.
	if (cfg.ContextPruneAtTokens == 0) != (cfg.ContextPruneTargetTokens == 0) {
		return fmt.Errorf("context_prune_at_tokens and context_prune_target_tokens must both be set or both be 0 (got %d / %d)", cfg.ContextPruneAtTokens, cfg.ContextPruneTargetTokens)
	}
	if cfg.ContextPruneAtTokens > 0 && cfg.ContextPruneTargetTokens >= cfg.ContextPruneAtTokens {
		return fmt.Errorf("context_prune_target_tokens (%d) must be in (0, context_prune_at_tokens=%d)", cfg.ContextPruneTargetTokens, cfg.ContextPruneAtTokens)
	}
	if cfg.ContextPruneRater == "" || cfg.ContextPruneRater == "off" || cfg.ContextPruneRater == "main" {
		// Default and named rater values are accepted as-is; the "off"
		// default itself is supplied by DefaultConfig.
	} else {
		if _, err := cfg.NormalizeEndpoint(cfg.ContextPruneRater); err != nil {
			return err
		}
	}
	if cfg.ContextPruneRaterMaxRounds <= 0 {
		return fmt.Errorf("context_prune_rater_max_rounds must be > 0 (got %d)", cfg.ContextPruneRaterMaxRounds)
	}
	if cfg.ContextPruneRaterTimeout <= 0 {
		return fmt.Errorf("context_prune_rater_timeout must be > 0 (got %d)", cfg.ContextPruneRaterTimeout)
	}
	if cfg.BrowserIdleTimeoutSeconds < 0 {
		return fmt.Errorf("browser_idle_timeout_seconds must be >= 0 (got %d)", cfg.BrowserIdleTimeoutSeconds)
	}
	for name, lim := range cfg.MashuraModels {
		if lim.ContextTokens < 0 || lim.ReviewMaxTokens < 0 {
			return fmt.Errorf("mashura_models[%q]: context_tokens and review_max_tokens must be >= 0", name)
		}
		if lim.Reasoning != nil {
			if err := validateReasoningSpec(name, *lim.Reasoning); err != nil {
				return fmt.Errorf("mashura_models[%q]: %w", name, err)
			}
		}
	}
	for role, rc := range cfg.MashuraRoles {
		if rc.Reasoning != nil {
			if err := validateReasoningSpec("role "+role, *rc.Reasoning); err != nil {
				return fmt.Errorf("mashura_roles[%q]: %w", role, err)
			}
		}
	}
	return nil
}

// validateReasoningSpec checks a ReasoningSpec for valid effort levels and
// non-negative max_tokens.
func validateReasoningSpec(label string, spec ReasoningSpec) error {
	validEffort := map[string]bool{
		"":        true,
		"none":    true,
		"minimal": true,
		"low":     true,
		"medium":  true,
		"high":    true,
		"xhigh":   true,
		"max":     true,
		"off":     true,
	}
	if !validEffort[spec.Effort] {
		return fmt.Errorf("reasoning.effort %q is invalid (valid: none, minimal, low, medium, high, xhigh, max, off)", spec.Effort)
	}
	if spec.MaxTokens < 0 {
		return fmt.Errorf("reasoning.max_tokens must be >= 0 (got %d)", spec.MaxTokens)
	}
	return nil
}

// validateEnums checks that string-enum config fields have valid values.
// Unknown values are startup errors, not silent degradation.
func validateEnums(cfg Config) error {
	switch cfg.AutoCounsel {
	case "", "suggest", "auto", "off":
	default:
		return fmt.Errorf("auto_counsel must be one of: suggest, auto, off (got %q)", cfg.AutoCounsel)
	}
	if !ValidSkillCreationMode(cfg.SkillCreation.Mode) {
		return fmt.Errorf("skill_creation.mode must be one of: off, on, auto, auto-mashura (got %q)", cfg.SkillCreation.Mode)
	}
	if err := cfg.SkillCreation.Validate(); err != nil {
		return err
	}
	switch cfg.WFOracleMode {
	case "", "every-step", "on-deviation", "phases-only": // phases-only = on-deviation alias
	default:
		return fmt.Errorf("wf_oracle_mode must be one of: every-step, on-deviation, phases-only (=on-deviation) (got %q)", cfg.WFOracleMode)
	}
	if !OutputModeIsValid(cfg.OutputMode) {
		return fmt.Errorf("output_mode must be one of: debug, simple (got %q)", cfg.OutputMode)
	}
	if !ClipboardModeIsValid(cfg.ClipboardMode) {
		return fmt.Errorf("clipboard_mode must be one of: auto, native, osc52 (got %q)", cfg.ClipboardMode)
	}
	switch cfg.SubagentBackend {
	case "", "inherit", "default":
	default:
		// Any other value is treated as a pinned backend name — valid if it
		// matches a known endpoint, but we don't verify that here (endpoints
		// are resolved later). Just reject obviously invalid patterns.
		if strings.ContainsAny(cfg.SubagentBackend, " \t\n") {
			return fmt.Errorf("subagent_backend must not contain whitespace (got %q)", cfg.SubagentBackend)
		}
	}
	// Context modules: off|on; default off means byte-identical to today.
	switch cfg.ContextModules {
	case "", "off", "on":
	default:
		return fmt.Errorf("context_modules must be one of: off, on (got %q)", cfg.ContextModules)
	}
	// The mashura block: unknown tool names and levels are rejected at
	// load with a clear message.
	if cfg.Mashura != nil {
		if cfg.Mashura.Level != "" && !IsMashuraLevel(cfg.Mashura.Level) {
			return fmt.Errorf("mashura.level must be one of: off, low, medium, high (got %q)", cfg.Mashura.Level)
		}
		for tool, ov := range cfg.Mashura.Overrides {
			if !IsMashuraTool(tool) {
				return fmt.Errorf("mashura.overrides: unknown tool %q (expected review, debug, decide, or check)", tool)
			}
			if ov.Level != "" && !IsMashuraLevel(ov.Level) {
				return fmt.Errorf("mashura.overrides.%s.level must be one of: off, low, medium, high (got %q)", tool, ov.Level)
			}
		}
	}
	// Data policy switches are load-time validated here (and again at policy
	// time in internal/proxy, so programmatically built clients cannot
	// smuggle an invalid mode past the gate).
	if err := ValidateDataPolicy(cfg.ZDR, cfg.Region); err != nil {
		return err
	}
	return nil
}

// ValidateDataPolicy checks the data-policy switch spellings. It is shared
// with internal/proxy at policy time; config keeps the load-time copy so a
// typo fails the config load with a clear field name.
func ValidateDataPolicy(zdr, region string) error {
	switch zdr {
	case "", "off", "auto", "on":
	default:
		return fmt.Errorf("zdr must be one of: off, auto, on (got %q)", zdr)
	}
	switch region {
	case "", "off", "eu", "us":
	default:
		return fmt.Errorf("openrouter_region must be one of: off, eu, us (got %q)", region)
	}
	return nil
}

// envPassName is the shape hisn accepts for env.pass names.
var envPassName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// hostStartupEnv lists variables that alter how a HOST process starts or
// resolves libraries/locales. They must never be handed to the hisn client via
// env_pass: sandbox env permissions do not authorize host-client injection.
func hostStartupEnv(name string) bool {
	switch name {
	case "PATH", "HOME", "IFS", "ENV", "BASH_ENV", "CDPATH", "SHELLOPTS", "BASHOPTS",
		"GCONV_PATH", "LOCPATH", "NLSPATH", "HOSTALIASES", "RES_OPTIONS",
		"GODEBUG", "GOROOT", "GOTOOLCHAIN", "TMPDIR", "XDG_RUNTIME_DIR":
		return true
	}
	return strings.HasPrefix(name, "LD_") || strings.HasPrefix(name, "DYLD_") ||
		strings.HasPrefix(name, "XDG_")
}

// StartupBanner is the one-line startup statement of where tool calls run and
// whether browser tools are available, e.g.
//
//	sandbox: backend=hisn · browser tools: on (inside hisn session)
//
// Under hisn the browser runs inside the session through the backend's CLI
// transport (P4); the session starts lazily on the first browser tool call.
// The browser state is the configured one; a browser manager that fails to
// start later prints its own error.
func (c Config) StartupBanner() string {
	backend := c.Sandbox.Backend
	if backend == "" {
		backend = SandboxBackendDocker
	}
	browser := "off"
	switch {
	case c.BrowserForcedOff != "":
		browser = "off (" + c.BrowserForcedOff + ")"
	case c.BrowserEnabled && backend == SandboxBackendHisn:
		browser = "on (inside hisn session)"
	case c.BrowserEnabled:
		browser = "on"
	}
	b := "sandbox: backend=" + backend + " · browser tools: " + browser
	if c.Sandbox.DefaultNote != "" {
		b += " · " + c.Sandbox.DefaultNote
	}
	// Name the work folder when it is not the current directory (FACTS c:
	// `wakil` in a new folder worked in the config's folder with no visible
	// reason, while `wakil .` worked in the current folder). The line names
	// the possible sources so the user can remove the one that applied.
	if line := c.nonCwdWorkDirLine(); line != "" {
		b += "\n" + line
	}
	return b
}

// nonCwdWorkDirLine names the work folder when it is not the current
// directory, and names the ONE setting that chose it. Empty when the
// work folder IS the current directory (the common case: no line).
// Since 0.8.11 the work folder is the one ResolvedWorkspace (host folder
// in every mode; WorkDir/HostWorkDir fall back for hand-built configs);
// both paths are made absolute AND symlink-resolved for the comparison, so
// the same directory under different path spellings (e.g. ~/coding vs
// ~/Coding where one is a symlink to the other) still counts as the cwd.
// The banner reports the HOST folder (where the user launched wakil), not
// the in-container agent root.
func (c Config) nonCwdWorkDirLine() string {
	work := c.ResolvedWorkspace
	if work == "" {
		work = c.HostWorkDir
		if c.ExecMode == "direct" {
			work = c.WorkDir
		}
	}
	if work == "" {
		return ""
	}
	absWork, err := resolveWorkDirForBanner(work)
	if err != nil {
		return ""
	}
	cwd, err := resolveWorkDirForBanner(".")
	if err != nil {
		return ""
	}
	if absWork == cwd {
		return ""
	}
	return "work folder: " + absWork + " (not the current directory; set by " + c.workDirSource() + ")"
}

// resolveWorkDirForBanner makes a path absolute and resolves
// symlinks when it exists (a work folder that does not exist yet
// falls back to the cleaned absolute spelling).
func resolveWorkDirForBanner(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved, nil
	}
	return filepath.Clean(abs), nil
}

// workDirSource names the setting that chose the displayed work
// folder, in LoadConfig precedence order (0.8.11: positional workspace >
// --host-workdir > WAKIL_HOST_WORKDIR > cwd). Exactly one name per line —
// not the list of all possible settings. --workdir names the in-container
// override in direct mode.
func (c Config) workDirSource() string {
	switch {
	case c.workDirPositional:
		return "the workspace argument"
	case c.hostWorkDirFlag:
		return "--host-workdir"
	case os.Getenv("WAKIL_HOST_WORKDIR") != "" || os.Getenv("ILM_HOST_WORKDIR") != "":
		if os.Getenv("WAKIL_HOST_WORKDIR") != "" {
			return "WAKIL_HOST_WORKDIR"
		}
		return "ILM_HOST_WORKDIR"
	case c.WorkDirFlag:
		return "--workdir"
	}
	return "the current directory"
}

// HisnAvailability is what a probe of the hisn binary found. Reason is empty
// exactly when hisn is usable as the default backend.
type HisnAvailability struct {
	// Version is the parsed `hisn --version` (e.g. "0.7.2") when known.
	Version string
	// Reason says why hisn cannot be the default ("hisn not found in PATH",
	// "hisn 0.6.7 is older than 0.7.2", "hisn check failed: ..."), or "".
	Reason string
}

// MinHisnDefaultVersion is the first hisn release that may become the default
// backend. It equals MinHisnVersion so a host can never be auto-selected and
// then refused at startup.
const MinHisnDefaultVersion = MinHisnVersion

// ApplyDefaultBackend decides the backend when NOTHING chose one. The default
// becomes hisn only when ALL hold: the backend was not set explicitly (file,
// env, flag, exec_mode), `hisn check` passes and hisn >= MinHisnDefaultVersion is in PATH
// (avail.Reason == ""), and the setup does not depend on docker-only features
// (an explicit --workdir). Otherwise it stays docker and DefaultNote says why,
// so a host without hisn sees no silent behaviour change. extra is kept for
// callers that compute a further stay-on-docker reason; resolveSandbox passes
// "" (project-file errors are startup errors there, not stay-docker reasons).
func ApplyDefaultBackend(cfg Config, avail HisnAvailability, extra string) Config {
	if !cfg.Sandbox.BackendDefaulted || cfg.ExecMode == "direct" {
		return cfg
	}
	stay := func(why string) Config {
		// The docker backend has no open network mode: a user who opted in to
		// sandbox.hisn.network_mode = "open" must be told it is NOT applied,
		// not left to read a version message as if nothing had changed.
		if cfg.Sandbox.Hisn.NetworkMode == "open" {
			why += `; sandbox.hisn.network_mode = "open" is NOT applied on docker, which has full network access`
		}
		cfg.Sandbox.DefaultNote = "default: docker (" + why + ")"
		return cfg
	}
	switch {
	case avail.Reason != "":
		return stay(avail.Reason)
	case cfg.Sandbox.WorkDirExplicit:
		return stay("--workdir is docker-only")
	case extra != "":
		return stay(extra)
	}
	flipped := cfg
	flipped.Sandbox.Backend = SandboxBackendHisn
	wd, err := resolveHisnWorkspace(flipped.HostWorkDir)
	if err != nil {
		return stay("workspace not usable by hisn: " + err.Error())
	}
	flipped.HostWorkDir, flipped.WorkDir = wd, wd
	if err := validateSandboxConfig(&flipped); err != nil {
		return stay("sandbox.hisn config: " + err.Error())
	}
	flipped.Sandbox.DefaultNote = "default: hisn " + avail.Version + " (hisn check ok)"
	return flipped
}

// resolveBackend makes sandbox.backend the single source of truth and maps the
// deprecated exec_mode (config key, ILM_/WAKIL_EXEC_MODE, --exec) onto it.
// It returns a one-line deprecation warning when exec_mode was used. Afterwards
// cfg.ExecMode is DERIVED ("direct" for backend direct, else "docker") so the
// code that still reads it keeps working unchanged. A contradiction between an
// explicit exec_mode and an explicit sandbox.backend is an error, never a
// silent pick.
func resolveBackend(cfg *Config) (warning string, err error) {
	mode, backend := cfg.ExecMode, cfg.Sandbox.Backend
	cfg.Sandbox.BackendDefaulted = mode == "" && backend == ""
	switch mode {
	case "", "docker", "direct":
	default:
		return "", fmt.Errorf("invalid exec mode %q (want docker|direct; exec_mode is deprecated — use sandbox.backend)", mode)
	}
	switch backend {
	case "", SandboxBackendDocker, SandboxBackendHisn, SandboxBackendDirect:
	default:
		return "", fmt.Errorf("invalid sandbox backend %q (want docker|hisn|direct)", backend)
	}
	if mode != "" {
		switch {
		case mode == "direct" && backend != "" && backend != SandboxBackendDirect:
			return "", fmt.Errorf("sandbox backend %s conflicts with exec mode %q: direct mode runs unsandboxed and is never combined with a sandbox backend", backend, mode)
		case mode == "docker" && backend == SandboxBackendDirect:
			return "", fmt.Errorf("sandbox backend direct conflicts with exec mode %q", mode)
		}
		if backend == "" {
			backend = mode // docker→docker, direct→direct
		}
		warning = fmt.Sprintf("warning: exec_mode is deprecated — use sandbox.backend (exec_mode %q → sandbox.backend %q)", mode, backend)
	}
	if backend == "" {
		backend = SandboxBackendDocker
	}
	cfg.Sandbox.Backend = backend
	cfg.ExecMode = "docker"
	if backend == SandboxBackendDirect {
		cfg.ExecMode = "direct"
	}
	return warning, nil
}

// validateSandboxConfig validates sandbox.backend and sandbox.hisn.*. An
// unknown backend is an error: there is no implicit fallback to docker.
// validateHisnRootfs checks sandbox.hisn.rootfs: "" | a store name | an
// absolute path (global config accepts both forms).
func validateHisnRootfs(r string) error {
	switch {
	case r == "", filepath.IsAbs(r):
		return nil
	case rootfsStoreName.MatchString(r):
		return nil
	default:
		return fmt.Errorf("sandbox.hisn.rootfs %q: want a store name ([A-Za-z0-9._-]{1,64}) or an absolute path", r)
	}
}

// rootfsStoreName is the hisn rootfs store-name form.
var rootfsStoreName = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

func validateSandboxConfig(cfg *Config) error {
	sb := &cfg.Sandbox
	if sb.Backend == "" {
		sb.Backend = SandboxBackendDocker
	}
	switch sb.Backend {
	case SandboxBackendDocker, SandboxBackendDirect:
		return nil
	case SandboxBackendHisn:
		// Browser support under hisn (P4): the browser runs inside the hisn
		// session through the backend's CLI transport. BrowserEnabled stays
		// true; the startup banner reports "on (inside hisn session)". The
		// session starts lazily on the first browser tool call.
	default:
		return fmt.Errorf("invalid sandbox backend %q (want docker|hisn|direct)", sb.Backend)
	}
	h := &sb.Hisn
	if strings.TrimSpace(h.Binary) == "" {
		h.Binary = "hisn"
	}
	if h.Home != "" && h.Home != "persist" && h.Home != "tmpfs" {
		return fmt.Errorf("sandbox.hisn.home %q: want \"persist\" or \"tmpfs\"", h.Home)
	}
	if h.HomeRoot != "" && !filepath.IsAbs(h.HomeRoot) {
		return fmt.Errorf("sandbox.hisn.home_root %q must be an absolute path", h.HomeRoot)
	}
	if err := validateHisnRootfs(h.Rootfs); err != nil {
		return err
	}
	for i, k := range h.SSHKeys {
		if !strings.HasPrefix(k, "SHA256:") || len(k) < len("SHA256:")+10 {
			return fmt.Errorf("sandbox.hisn.ssh_keys[%d] %q: want a SHA256:… fingerprint", i, k)
		}
	}
	// Signing needs the agent socket inside the session; a signing key with no
	// agent would make git sign-on with nothing to sign with. Refuse at load.
	if cfg.SSHSigning != "" && cfg.SSHSigning != "off" && !h.SSHAgent {
		return fmt.Errorf("ssh_signing needs the agent under sandbox backend hisn: set sandbox.hisn.ssh_agent = true or ssh_signing = off")
	}
	for i, g := range h.GrantableRW {
		if !filepath.IsAbs(g) || filepath.Clean(g) == "/" {
			return fmt.Errorf("sandbox.hisn.grantable_rw[%d]: %q must be an absolute path other than /", i, g)
		}
		h.GrantableRW[i] = filepath.Clean(g)
	}
	if h.EnvPass == nil {
		h.EnvPass = append([]string(nil), DefaultHisnEnvPass...)
	}
	if h.TmpSizeMB == 0 {
		h.TmpSizeMB = 1024
	}
	if h.TmpSizeMB < 16 || h.TmpSizeMB > 65536 {
		return fmt.Errorf("sandbox.hisn.tmp_size_mb %d out of range 16..65536 (MiB)", h.TmpSizeMB)
	}
	if h.ShmSizeMB == 0 {
		h.ShmSizeMB = 64
	}
	if h.ShmSizeMB < 1 || h.ShmSizeMB > 65536 {
		return fmt.Errorf("sandbox.hisn.shm_size_mb %d out of range 1..65536 (MiB)", h.ShmSizeMB)
	}
	seen := map[string]bool{}
	for i, n := range h.EnvPass {
		switch {
		case !envPassName.MatchString(n):
			return fmt.Errorf("sandbox.hisn.env_pass[%d]: invalid name %q", i, n)
		case hostStartupEnv(n):
			return fmt.Errorf("sandbox.hisn.env_pass[%d]: %q is not allowed (it changes how host processes start)", i, n)
		case n == "SSH_AUTH_SOCK":
			return fmt.Errorf("sandbox.hisn.env_pass[%d]: %q is reserved (sandbox.hisn.ssh_agent forwards the host agent; adding it to env_pass would leak the host socket path into the sandbox)", i, n)
		case seen[n]:
			return fmt.Errorf("sandbox.hisn.env_pass[%d]: duplicate name %q", i, n)
		}
		seen[n] = true
	}
	switch h.GitSign {
	case "", "auto", "true", "false":
	default:
		return fmt.Errorf("sandbox.hisn.git_sign %q: want \"auto\", \"true\", or \"false\"", h.GitSign)
	}
	if h.SSHAgentSocket != "" && !filepath.IsAbs(h.SSHAgentSocket) {
		return fmt.Errorf("sandbox.hisn.ssh_agent_socket %q must be an absolute path", h.SSHAgentSocket)
	}
	if k := h.SSHKey; k != "" {
		if strings.Contains(k, "PRIVATE KEY") {
			return fmt.Errorf("sandbox.hisn.ssh_key %q: private keys are forbidden", k)
		}
		if !strings.HasPrefix(k, "ssh-") && !strings.HasPrefix(k, "sk-ssh-") && !strings.HasPrefix(k, "ecdsa-") && !strings.HasPrefix(k, "key::") && !strings.HasPrefix(k, "SHA256:") {
			if !strings.HasSuffix(k, ".pub") {
				return fmt.Errorf("sandbox.hisn.ssh_key %q: file path must have .pub extension (private keys are forbidden)", k)
			}
		}
	}
	return nil
}

// resolveHisnWorkspace returns the absolute, symlink-free workspace directory
// hisn will mount (hisn canonicalises cwd itself, so the agent must use the
// canonical path from the start).
func resolveHisnWorkspace(dir string) (string, error) {
	if dir == "" {
		return "", fmt.Errorf("sandbox backend hisn: cannot determine the workspace directory")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("resolving workspace %q: %w", dir, err)
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("resolving workspace %q: %w", dir, err)
	}
	return real, nil
}

// validateDockerConfig checks Docker-related fields for syntactic validity.
// Only validates non-empty fields — empty means "use default" or "no limit".
func validateDockerConfig(cfg Config) error {
	// DockerCaps: normalize to uppercase, strip optional CAP_ prefix.
	// Syntactic check only — we don't maintain an allowlist because
	// kernel/Docker versions add new capabilities over time.
	for i, cap := range cfg.DockerCaps {
		cap = strings.TrimSpace(cap)
		if cap == "" {
			return fmt.Errorf("docker_caps[%d]: empty capability name", i)
		}
		cap = strings.ToUpper(cap)
		cap = strings.TrimPrefix(cap, "CAP_")
		if !regexp.MustCompile(`^[A-Z_]+$`).MatchString(cap) {
			return fmt.Errorf("docker_caps[%d]: invalid capability name %q (must be alphanumeric + underscore)", i, cfg.DockerCaps[i])
		}
		cfg.DockerCaps[i] = cap
	}

	// Docker memory size: digits with optional decimal and unit (b/k/m/g).
	// Case-insensitive — Docker accepts both "4g" and "4G".
	dockerSizeRe := regexp.MustCompile(`^[0-9]+(\.[0-9]+)?[bBkKmMgG]?$`)
	if cfg.DockerMemory != "" {
		mem := strings.TrimSpace(cfg.DockerMemory)
		if !dockerSizeRe.MatchString(mem) {
			return fmt.Errorf("docker_memory: invalid size %q (expected e.g. \"4g\", \"512m\", \"1024\")", cfg.DockerMemory)
		}
	}
	if cfg.DockerTmpfsSize != "" {
		tmpfs := strings.TrimSpace(cfg.DockerTmpfsSize)
		if !dockerSizeRe.MatchString(tmpfs) {
			return fmt.Errorf("docker_tmpfs_size: invalid size %q (expected e.g. \"4g\", \"512m\", \"1024\")", cfg.DockerTmpfsSize)
		}
	}
	return nil
}

// validateURLs checks that non-empty URL fields are absolute HTTP(S) URLs
// with a non-empty host. Only validates the active resolved endpoint,
// not inactive entries in the endpoints block.
func validateURLs(cfg Config) error {
	// Active endpoint BaseURL.
	if cfg.Endpoint.BaseURL != "" {
		if err := validateHTTPURL(cfg.Endpoint.BaseURL, "base_url"); err != nil {
			return err
		}
	}

	// SearXngURL.
	if cfg.SearXngURL != "" {
		if err := validateHTTPURL(cfg.SearXngURL, "searxng_url"); err != nil {
			return err
		}
	}

	// MCP HTTP server URLs.
	for _, srv := range cfg.MCPServers {
		if srv.Transport == "http" && srv.URL != "" {
			field := fmt.Sprintf("mcp_servers[%s].url", srv.Name)
			if err := validateHTTPURL(srv.URL, field); err != nil {
				return err
			}
		}
	}

	return nil
}

// validateHTTPURL checks that a URL is an absolute HTTP(S) URL with a host.
func validateHTTPURL(raw, fieldName string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("%s: invalid URL %q: %w", fieldName, raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%s: must be http or https URL (got %q)", fieldName, raw)
	}
	if u.Host == "" {
		return fmt.Errorf("%s: URL must have a host (got %q)", fieldName, raw)
	}
	return nil
}

// validateExternalCommands checks that MCP and LSP server configs have
// the required fields for their transport type. Only validates when servers
// are configured.
func validateExternalCommands(cfg Config) error {
	// MCP servers: stdio requires Command, http requires URL.
	for _, srv := range cfg.MCPServers {
		srvName := srv.Name
		if srvName == "" {
			srvName = "(unnamed)"
		}
		if srv.TimeoutSeconds < 0 {
			return fmt.Errorf("mcp_servers[%s]: timeout_seconds must be >= 0 (got %d)", srvName, srv.TimeoutSeconds)
		}
		transport := srv.Transport
		if transport == "" {
			transport = "stdio" // default
		}
		switch transport {
		case "stdio":
			if strings.TrimSpace(srv.Command) == "" {
				return fmt.Errorf("mcp_servers[%s]: command is required for stdio transport", srvName)
			}
		case "http":
			if strings.TrimSpace(srv.URL) == "" {
				return fmt.Errorf("mcp_servers[%s]: url is required for http transport", srvName)
			}
		default:
			return fmt.Errorf("mcp_servers[%s]: unknown transport %q (want stdio or http)", srvName, transport)
		}
		for _, pat := range srv.EnvDenylist {
			if err := validateEnvGlobPattern(pat); err != nil {
				return fmt.Errorf("mcp_servers[%s].env_denylist: %w", srvName, err)
			}
		}
		// headers: fail fast (config is user-owned, so this is a
		// UX guard, not a security boundary). Duplicate
		// case-insensitive keys would otherwise apply in random
		// map-iteration order; an empty/CRLF name errors obscurely
		// at connect time instead.
		seen := make(map[string]string, len(srv.Headers))
		for name, value := range srv.Headers {
			if !validHTTPHeaderName(name) {
				return fmt.Errorf("mcp_servers[%s].headers: invalid header name %q", srvName, name)
			}
			if strings.ContainsAny(value, "\r\n") {
				return fmt.Errorf("mcp_servers[%s].headers: header %q value contains CR or LF", srvName, name)
			}
			canon := http.CanonicalHeaderKey(name)
			if prev, dup := seen[canon]; dup {
				return fmt.Errorf("mcp_servers[%s].headers: duplicate header %q (conflicts with %q — header names are case-insensitive)", srvName, name, prev)
			}
			seen[canon] = name
		}
	}

	// LSP servers: validate only when LSP is enabled.
	if cfg.LSPEnabled {
		for name, srv := range cfg.LSPServers {
			if strings.TrimSpace(srv.Command) == "" {
				return fmt.Errorf("lsp_servers[%s]: command is required when lsp_enabled is true", name)
			}
		}
	}

	return nil
}

// validateEnvGlobPattern validates one env_denylist entry. filepath.Match(pat, "")
// stops scanning as soon as a literal prefix fails to match "", so we also scan
// bracket/escape syntax across the full pattern to catch malformed suffixes
// such as "FOO_[unclosed".
func validateEnvGlobPattern(pat string) error {
	if strings.TrimSpace(pat) == "" {
		return fmt.Errorf("empty pattern is not allowed")
	}
	if pat != strings.TrimSpace(pat) {
		return fmt.Errorf("pattern %q must not have leading or trailing whitespace", pat)
	}
	if strings.ContainsRune(pat, '=') {
		return fmt.Errorf("pattern %q must match env var names only (must not contain '=')", pat)
	}
	inClass := false
	for i := 0; i < len(pat); i++ {
		switch pat[i] {
		case '\\':
			if i+1 >= len(pat) {
				return fmt.Errorf("invalid glob pattern %q: trailing escape", pat)
			}
			i++
		case '[':
			if !inClass {
				inClass = true
				if i+1 < len(pat) && (pat[i+1] == '^' || pat[i+1] == '!') {
					i++
				}
				if i+1 < len(pat) && pat[i+1] == ']' {
					i++
				}
			}
		case ']':
			if inClass {
				inClass = false
			}
		}
	}
	if inClass {
		return fmt.Errorf("invalid glob pattern %q: unclosed character class", pat)
	}
	if _, err := filepath.Match(pat, ""); err != nil {
		return fmt.Errorf("invalid glob pattern %q: %w", pat, err)
	}
	return nil
}

// validHTTPHeaderName reports whether name is a valid HTTP header
// field name (RFC 9110 token): non-empty, no separators or spaces.
func validHTTPHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for _, r := range name {
		if r <= ' ' || r >= 0x7f {
			return false
		}
		switch r {
		case '(', ')', '<', '>', '@', ',', ';', ':', '\\', '"', '/', '[', ']', '?', '=', '{', '}':
			return false
		}
	}
	return true
}

// validateTimeouts rejects negative timeout values that would cause
// immediate failures or undefined behavior.
func validateTimeouts(cfg Config) error {
	if cfg.OracleTimeoutSeconds < 0 {
		return fmt.Errorf("oracle_timeout_seconds must be >= 0 (got %d; 0 = idle+total: 120s idle, 30min total)", cfg.OracleTimeoutSeconds)
	}
	if cfg.LSPIdleTimeoutSeconds < 0 {
		return fmt.Errorf("lsp_idle_timeout_seconds must be >= 0 (got %d)", cfg.LSPIdleTimeoutSeconds)
	}
	if cfg.LSPIndexTimeoutSeconds < 0 {
		return fmt.Errorf("lsp_index_timeout_seconds must be >= 0 (got %d)", cfg.LSPIndexTimeoutSeconds)
	}
	return nil
}

// validateRolesConfig validates the roles block and normalizes it in
// place: the reader model is whitespace-trimmed. The writer block is
// validated (model, rounds, timeout, max_tokens, reasoning) and stored.
// A threshold without a model stays off (no error) so partial hand-written
// config is forgiven. The reader block is copied into subagent children
// at dispatch when roles.reader.subagents is true (default); the writer
// block stays cleared on subagent children.
func validateRolesConfig(cfg *Config) error {
	r := cfg.Roles.Reader
	r.Model = strings.TrimSpace(r.Model)
	r.Endpoint = strings.TrimSpace(r.Endpoint)
	if r.Endpoint == "" && strings.Contains(r.Model, ":") {
		if ep, m := SplitEndpointModel(*cfg, r.Model); ep != "" {
			r.Endpoint = ep
			r.Model = strings.TrimSpace(m)
		}
	}
	if r.ThresholdTokens < 0 {
		return fmt.Errorf("roles.reader.threshold_tokens must be >= 0 (got %d)", r.ThresholdTokens)
	}
	if r.TurnThresholdTokens < 0 {
		return fmt.Errorf("roles.reader.turn_threshold_tokens must be >= 0 (got %d)", r.TurnThresholdTokens)
	}
	if r.TimeoutSeconds < 0 {
		return fmt.Errorf("roles.reader.timeout_seconds must be >= 0 (got %d)", r.TimeoutSeconds)
	}
	if r.MaxCallsPerTurn < 0 {
		return fmt.Errorf("roles.reader.max_calls_per_turn must be >= 0 (got %d)", r.MaxCallsPerTurn)
	}
	if r.MaxTokens != nil && *r.MaxTokens <= 0 {
		return fmt.Errorf("roles.reader.max_tokens must be > 0 (got %d)", *r.MaxTokens)
	}
	if r.Reasoning != nil {
		if err := validateReasoningSpec("roles.reader.reasoning", *r.Reasoning); err != nil {
			return err
		}
	}
	for _, tool := range r.Tools {
		if !ReaderToolSupported(tool) {
			return fmt.Errorf("roles.reader.tools: unsupported tool %q", tool)
		}
	}
	cfg.Roles.Reader = r
	if cfg.Roles.Writer != nil {
		w := *cfg.Roles.Writer
		w.Model = strings.TrimSpace(w.Model)
		w.Endpoint = strings.TrimSpace(w.Endpoint)
		if w.Endpoint == "" && strings.Contains(w.Model, ":") {
			if ep, m := SplitEndpointModel(*cfg, w.Model); ep != "" {
				w.Endpoint = ep
				w.Model = strings.TrimSpace(m)
			}
		}
		if w.MaxRounds < 0 {
			return fmt.Errorf("roles.writer.max_rounds must be >= 0 (got %d)", w.MaxRounds)
		}
		if w.MaxSteps < 0 {
			return fmt.Errorf("roles.writer.max_steps must be >= 0 (got %d)", w.MaxSteps)
		}
		if w.MaxParallel < 0 {
			return fmt.Errorf("roles.writer.max_parallel must be >= 0 (got %d)", w.MaxParallel)
		}
		if w.DirectEditMaxLines != nil && *w.DirectEditMaxLines < 0 {
			return fmt.Errorf("roles.writer.direct_edit_max_lines must be >= 0 (got %d)", *w.DirectEditMaxLines)
		}
		if w.TimeoutSeconds < 0 {
			return fmt.Errorf("roles.writer.timeout_seconds must be >= 0 (got %d)", w.TimeoutSeconds)
		}
		if w.MaxTokens != nil && *w.MaxTokens <= 0 {
			return fmt.Errorf("roles.writer.max_tokens must be > 0 (got %d)", *w.MaxTokens)
		}
		if w.Reasoning != nil {
			if err := validateReasoningSpec("roles.writer.reasoning", *w.Reasoning); err != nil {
				return err
			}
		}
		*cfg.Roles.Writer = w
	}
	if r.Endpoint != "" && r.Endpoint != "inherit" {
		if _, ok := cfg.Endpoints[r.Endpoint]; !ok {
			return fmt.Errorf("roles.reader.endpoint %q not found in endpoints block", r.Endpoint)
		}
	}
	if cfg.Roles.Writer != nil && cfg.Roles.Writer.Endpoint != "" && cfg.Roles.Writer.Endpoint != "inherit" {
		if _, ok := cfg.Endpoints[cfg.Roles.Writer.Endpoint]; !ok {
			return fmt.Errorf("roles.writer.endpoint %q not found in endpoints block", cfg.Roles.Writer.Endpoint)
		}
	}
	return validateGoogleToolRoles(cfg)
}

// EffectiveShellTimeoutSec resolves the detach threshold in seconds: a
// positive value is itself; 0 or negative means always blocking (v0.8.25
// in-memory semantics — the shipped default 10 comes from DefaultConfig,
// not from this resolver). This threshold is independent of the
// always-on watchdog on the detached path (BgShellTimeoutSeconds /
// bgShellTimeout in internal/agent/async_ops.go:671, 1h default, never
// returns 0), which bounds the detached process itself once detached.
func (c Config) EffectiveShellTimeoutSec() int {
	switch {
	case c.ShellTimeoutSec <= 0:
		return 0
	default:
		return c.ShellTimeoutSec
	}
}

// EffectiveWriterModel returns the configured writer model, or "" when off.
func (c Config) EffectiveWriterModel() string {
	if c.Roles.Writer == nil {
		return ""
	}
	return c.Roles.Writer.Model
}

// EffectiveWriterMaxRounds returns the writer's round cap (one write plus up
// to max_rounds-1 revisions), applying the default (3) when unset (0).
func (c Config) EffectiveWriterMaxRounds() int {
	if c.Roles.Writer == nil || c.Roles.Writer.MaxRounds <= 0 {
		return DefaultWriterMaxRounds
	}
	return c.Roles.Writer.MaxRounds
}

// EffectiveWriterMaxParallel returns the background job cap (3 when unset).
func (c Config) EffectiveWriterMaxParallel() int {
	if c.Roles.Writer == nil || c.Roles.Writer.MaxParallel <= 0 {
		return 3
	}
	return c.Roles.Writer.MaxParallel
}

// EffectiveWriterMaxSteps returns the writer's step cap, applying the
// default (120) when unset (0).
func (c Config) EffectiveWriterMaxSteps() int {
	if c.Roles.Writer == nil || c.Roles.Writer.MaxSteps <= 0 {
		return DefaultWriterMaxSteps
	}
	return c.Roles.Writer.MaxSteps
}

// EffectiveReaderEndpoint returns the reader's named endpoint, or "" if unset.
func (c Config) EffectiveReaderEndpoint() string { return c.Roles.Reader.Endpoint }

// EffectiveReaderBackend returns the reader's backend, or "" if unset.
func (c Config) EffectiveReaderBackend() string { return c.Roles.Reader.Backend }

// EffectiveWriterEndpoint returns the writer's named endpoint, or "" if unset/nil writer.
func (c Config) EffectiveWriterEndpoint() string {
	if c.Roles.Writer == nil {
		return ""
	}
	return c.Roles.Writer.Endpoint
}

// EffectiveWriterBackend returns the writer's backend, or "" if unset/nil writer.
func (c Config) EffectiveWriterBackend() string {
	if c.Roles.Writer == nil {
		return ""
	}
	return c.Roles.Writer.Backend
}

// EffectiveWriterDirectEditMaxLines returns main's direct-edit line
// limit while the writer is on: 20 when unset (nil), else the value.
func (c Config) EffectiveWriterDirectEditMaxLines() int {
	if c.Roles.Writer == nil || c.Roles.Writer.DirectEditMaxLines == nil {
		return 20
	}
	return *c.Roles.Writer.DirectEditMaxLines
}

// EffectiveWriterTimeout returns the writer's per-round timeout, applying the
// default (300s) when unset (0).
func (c Config) EffectiveWriterTimeout() time.Duration {
	if c.Roles.Writer == nil || c.Roles.Writer.TimeoutSeconds <= 0 {
		return DefaultWriterTimeoutSeconds * time.Second
	}
	return time.Duration(c.Roles.Writer.TimeoutSeconds) * time.Second
}

// EffectiveReaderThreshold returns the reader trigger threshold in tokens,
// applying the default when unset (0).
func (c Config) EffectiveReaderThreshold() int {
	if c.Roles.Reader.ThresholdTokens <= 0 {
		return DefaultReaderThresholdTokens
	}
	return c.Roles.Reader.ThresholdTokens
}

// EffectiveReaderTurnThreshold returns the per-turn accumulation
// threshold in tokens, applying the 24000 default when unset (0).
func (c Config) EffectiveReaderTurnThreshold() int {
	if c.Roles.Reader.TurnThresholdTokens <= 0 {
		return 24000
	}
	return c.Roles.Reader.TurnThresholdTokens
}

// EffectiveReaderSubagents reports whether the reader gate applies
// inside subagents (default true).
func (c Config) EffectiveReaderSubagents() bool {
	if c.Roles.Reader.Subagents == nil {
		return true
	}
	return *c.Roles.Reader.Subagents
}

// EffectiveReaderTimeout returns the reader's per-call timeout, applying
// the 30s default when unset (0).
func (c Config) EffectiveReaderTimeout() time.Duration {
	if c.Roles.Reader.TimeoutSeconds <= 0 {
		return 30 * time.Second
	}
	return time.Duration(c.Roles.Reader.TimeoutSeconds) * time.Second
}

// EffectiveReaderMaxCallsPerTurn returns the reader's per-turn call cap,
// applying the 8 default when unset (0).
func (c Config) EffectiveReaderMaxCallsPerTurn() int {
	if c.Roles.Reader.MaxCallsPerTurn <= 0 {
		return 8
	}
	return c.Roles.Reader.MaxCallsPerTurn
}
