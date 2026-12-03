package hisn

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/treeol/wakil/internal/sandbox"
	"github.com/treeol/wakil/internal/sandbox/hisn/ctl"
	"github.com/treeol/wakil/internal/timeline"
)

// MinVersion is the oldest supported hisn release: 0.6.7 (it gates signing
// by seat role — owner/member sign, observer refused SSH_AGENT_FAILURE —
// and keeps the protocol at revision 4 with no wire change; on top of 0.6.5,
// 0.6.2 closed the open-mode timing gap — the supervisor executes every listen
// and INET connect/bind itself — on top of 0.6.1's security release for the
// `network = "open"` mode that 0.6.0 introduced, on top of 0.5.x's additive
// ls --json and sessioninfo fields, and 0.4.2's `run --detach` contract that
// returns once the session is up, supervisor.pid as "<pid> <starttime>",
// `ls --prune --name-prefix`; on top of 0.4.0's named sessions, hisn-ls/v2
// states running/stopped/crashed, the client record on control requests,
// `hisn stop`, and 0.3.3's profiles, services, risk labels, [home]/[rootfs]/
// [ssh] and "src:dst" known_hosts mounts). Older hisn is refused at startup
// with a message naming this version; there is no fallback.
// It aliases sandbox.MinHisnVersion, the single definition this package and
// internal/config share.
const MinVersion = sandbox.MinHisnVersion

// computedEnv names hisn always sets itself inside the sandbox; an exec may
// not override them (hisn rejects the whole request if it tries).
var computedEnv = map[string]bool{
	"HOME": true, "CARGO_HOME": true, "GOMODCACHE": true, "GOCACHE": true,
	"npm_config_cache": true, "PIP_CACHE_DIR": true,
}

func isComputedEnv(name string) bool {
	return computedEnv[name] || strings.HasPrefix(name, "XDG_")
}

// Options configures a Backend.
type Options struct {
	Binary     string   // hisn executable; default "hisn"
	MinVersion string   // default MinVersion
	StateDir   string   // owner records, policies, lock (required)
	HomeRoot   string   // persistent sandbox $HOME on the host (required)
	Home       string   // sandbox.hisn.home: "persist" (default) | "tmpfs"
	Rootfs     string   // sandbox.hisn.rootfs (store name or abs path); "" = host toolchain
	SSHAgent   bool     // sandbox.hisn.ssh_agent: expose the host agent ([ssh], global only)
	SSHKeys    []string // sandbox.hisn.ssh_keys + ssh_signing key fingerprints (SHA256:…)
	// Git identity and SSH signing for the session gitconfig (P3). Identity
	// empty = no [user]; SigningKey is a PUBLIC key line, "" = signing off.
	GitName    string
	GitEmail   string
	SigningKey string
	// KnownHosts is the host known_hosts file, mounted read-only when the
	// agent (ssh transport) is on. "" = none.
	KnownHosts string
	HostCwd    string // absolute, symlink-free workspace (required)
	// ProjectKey is the project's store key (agent.StoreKey of the project
	// directory). It names sessions "wakil-<ProjectKey>-<chat id>". Empty =
	// derived from HostCwd.
	ProjectKey string
	// ClientLabel labels this Wakil in hisn's per-client audit. Empty =
	// "wakil@<hostname>".
	ClientLabel string
	GrantableRW []string // prefixes allowed for rw grants
	EnvPass     []string // names passed into the sandbox
	Env         []string // base environment for hisn clients; nil = os.Environ()
	// TmpSizeMB / ShmSizeMB size the session tmpfs mounts (MiB). Defaults
	// (1024 / 64) mirror hisn 0.2.1. Ranges are hisn's: tmp 16..65536,
	// shm 1..65536; validated here so a bad config fails before start.
	TmpSizeMB int64
	ShmSizeMB int64
	// ExecViaCLI runs tool-call execs through the `hisn exec` CLI (one client
	// process per call) instead of the control-socket client. Default false
	// (ctl path). The browser always uses the CLI transport (ExecCLI) for its
	// ownership marker, whatever this is set to.
	ExecViaCLI bool
	// DetachedExec enables the detached-exec transport for background work
	// (hisn 0.6.7+: exec --detach + journal --wait). Resolved from
	// sandbox.hisn.hisn_detached_exec (default true). When false the backend
	// never offers the detached transport and the executor keeps the legacy
	// setsid/nohup path.
	DetachedExec bool
	// Surface is the per-project request from .wakil/sandbox.json (services,
	// forwards, env, mounts, risk_ack, named profile). Zero = nothing extra.
	Surface Surface
	// KVR configures the in-sandbox staging store service (zero = off).
	KVR KVROptions
	// Network is the session network mode: "host" (default) or "open" (opt-in,
	// hisn 0.6.0). "open" narrows outbound to public TCP only. The project
	// file may narrow to "open" but never widen; the effective value is
	// resolved before any session starts.
	Network string
	// SkipReconcile defers Open's orphan reconcile to a later caller-invoked
	// b.Reconcile (off the start path). The caller is responsible for running
	// it. Preflight, plan and the risk check still run at Open.
	SkipReconcile bool
	// GPUApproved, when non-nil, re-tests the GPU approval store at every
	// non-idempotent Start so a revoke/approve written by a separate
	// `wakil sandbox trust` process takes effect on the next session
	// generation in this running process. It receives the requested GPU
	// config; the returned bool is the result. Nil = the Surface decision at
	// startup stands (tests). A running session is never changed in place.
	//
	// `json:"-"`: Options is marshalled into the parent-helper test fixture
	// (supervisor_test.go), and a func field cannot marshal.
	GPUApproved func(*GPURequest) bool `json:"-"`
}

// hintOnce prints the Start-time revoke hint once per process per key.
var hintOnceMu sync.Mutex
var hintOnceSeen = map[string]bool{}

func hintOnce(_ *Backend, key, msg string) {
	hintOnceMu.Lock()
	defer hintOnceMu.Unlock()
	if hintOnceSeen[key] {
		return
	}
	hintOnceSeen[key] = true
	diagf("%s", msg)
}

// live is one running session instance.
type live struct {
	id    string
	token string
	// runtimeRoot is hisn's runtime directory for this instance (the parent
	// of the session dir; ctl.SocketPath(root, id) is the control socket).
	runtimeRoot string
	ctx         context.Context // cancelled when the session is being replaced/stopped
	cancel      context.CancelFunc
	wg          sync.WaitGroup // in-flight hisn exec clients
	// sup is the `hisn run --detach` supervisor process: the session's lifetime
	// handle. nil only for a start that failed before the supervisor spawned.
	sup *supervisorProc
	// refused is set when a control request found the session's socket refusing
	// connections: whatever the process table says, the session is dead.
	refused atomic.Bool
	// kvr is the staging socket once the service answered; "" otherwise.
	kvr string
	// ctl is the session's control-socket client (lazily built).
	ctlOnce sync.Once
	ctlCli  *ctl.Client
	// name is the session's hisn name; label and inst identify this Wakil
	// instance on every control request (the "client" record, hisn 0.4.0).
	name  string
	label string
	inst  string
	// network is the network mode ("open" or "host") this live session was
	// actually started with. SetNetworkMode changes only future starts; a
	// running session keeps its original network mode until replaced.
	network string
}

// dead reports whether the session's supervisor has exited. A dead session
// can never come back: the supervisor holds the namespaces and the control
// socket. In 0.4.1 the run process exited 0 (detachExited); the supervisor
// is tracked by supPid, and dead() checks that pid via procAlive.
func (l *live) dead() bool {
	return l.refused.Load() || (l.sup != nil && l.sup.hasExited())
}

// deadErr describes a dead session, with the supervisor's captured stderr and
// the path of its log.
func (l *live) deadErr() error {
	if l.sup == nil {
		return fmt.Errorf("%w: hisn session %s has no supervisor", sandbox.ErrSessionDead, l.id)
	}
	msg := l.sup.stderrText()
	if msg == "" {
		msg = "(no output; hisn prints diagnostics only with -v)"
	}
	var state string
	if l.sup.detachExited {
		if l.sup.supPid > 0 {
			state = fmt.Sprintf("supervisor pid %d exited", l.sup.supPid)
		} else {
			state = "exited (" + l.sup.exitStatus() + ")"
		}
	} else if !l.sup.hasExited() {
		state = "is running but its control socket refuses connections; it will be replaced"
	} else {
		state = "exited (" + l.sup.exitStatus() + ")"
	}
	return fmt.Errorf("%w: hisn supervisor for session %s %s; log %s; stderr: %s",
		sandbox.ErrSessionDead, l.id, state, l.sup.logPath, msg)
}

// noteRefused marks the session dead when a hisn client's diagnostic says the
// control socket refused the connection (the supervisor behind it is gone or
// wedged). It reports whether it did.
func (l *live) noteRefused(out string) bool {
	if !isConnRefused(out) {
		return false
	}
	l.refused.Store(true)
	return true
}

// ctl returns the session's control-socket client, building it once: the
// socket of THIS instance's session directory under hisn's runtime root.
func (l *live) ctl() *ctl.Client {
	l.ctlOnce.Do(func() {
		l.ctlCli = ctl.New(ctl.SocketPath(l.runtimeRoot, l.id)).WithIdentity(l.label, l.inst)
	})
	return l.ctlCli
}

// Backend drives hisn. Lifecycle transitions (Start/Stop/Close) take mu for
// writing; Exec/Grant/Revoke take it for reading only to ADMIT and capture the
// current session, so a stale call can never reach a replacement session.
type Backend struct {
	opts Options
	pm   *sandbox.PathMap
	// projectNetwork is the per-project candidate ("open" or ""), kept
	// separate from the user override so SetNetworkMode("") resets to the
	// project setting instead of the built-in default.
	projectNetwork string
	// configNetwork is the configured candidate ("open" or ""), kept so a
	// reset with no project value returns to the user's
	// sandbox.hisn.network_mode instead of the built-in default.
	configNetwork string
	// ver is the hisn version seen by Preflight (zero until then).
	ver [3]int
	// planned is the plan-time risk evaluation (hisn profile explain).
	planned explainDoc
	// planPersist is the plan-time [home] persist path (the wakil default
	// home root for a generated profile, "" otherwise).
	planPersist string
	// kvrNote is the one-line state of the in-sandbox staging store.
	kvrNote string
	// kvrSocket is the host path of the staging socket ("" = staging off).
	kvrSocket string
	// inst identifies THIS Wakil process in per-process names (the default kvr
	// socket), so concurrent Wakil processes on one workspace never collide.
	inst string
	// gpuApproved is the store re-reader (Options.GPUApproved), used at every
	// Start to re-decide the effective GPU.
	gpuApproved func(*GPURequest) bool

	mu      sync.RWMutex
	cur     *live
	orphans []*live // sessions whose stop failed; retried, never forgotten
	closed  bool
	epoch   uint64

	lostMu sync.Mutex
	lost   []string // argv summaries of execs whose status was lost

	// Bounds (fields so tests can shorten them; never above the documented caps).
	readyTimeout time.Duration // session readiness: socket + `hisn ls --session`
	stopWait     time.Duration // per phase of Stop: after `hisn kill`, after SIGKILL
	waitIdle     time.Duration // liveness probe interval for ctl Wait (never a kill)

	// afterSpawn, when set (tests only), sees every supervisor right after it
	// was spawned and before readiness is awaited.
	afterSpawn func(*supervisorProc)
}

const (
	// readyCap is the longest a new session may take to become ready.
	readyCap = 10 * time.Second
	// readyPoll is the readiness polling interval.
	readyPoll = 100 * time.Millisecond
	// stopCap bounds each phase of stopping the supervisor.
	stopCap = 5 * time.Second
	// waitIdleCap is the liveness probe interval for a ctl exec Wait:
	// every waitIdle with no output and no exit line, Wait asks hisn
	// (sessioninfo on hisn 0.6.7 supervisor.rs:2415) whether the exec is
	// still registered as live. It is far longer than any silent pause a
	// tool call makes in practice (the tool-call layer's own timeout
	// governs), and far shorter than forever: a supervisor that accepted
	// an exec but never sends the exit line (the wedge the fake's
	// __noexit hook models) is abandoned once hisn no longer lists the
	// exec as live — outcome Lost, never a signal. While output flows,
	// the timer never fires, so a productive exec runs however long it
	// needs; a silent-but-live exec (an idle LSP server, a quiet build,
	// `sleep 150`) is probed, found alive, and kept waiting without
	// limit. A probe failure is "unknown", never death: the exec is
	// never signalled by the watchdog.
	waitIdleCap = 90 * time.Second
)

var _ sandbox.Backend = (*Backend)(nil)

// New builds a Backend without touching hisn. Use Open for the full startup
// (preflight + orphan reconcile).
func New(opts Options) (*Backend, error) {
	if opts.Binary == "" {
		opts.Binary = "hisn"
	}
	if opts.MinVersion == "" {
		opts.MinVersion = MinVersion
	}
	if opts.StateDir == "" || opts.HomeRoot == "" {
		return nil, errors.New("hisn backend: StateDir and HomeRoot are required")
	}
	if opts.TmpSizeMB == 0 {
		opts.TmpSizeMB = 1024
	}
	if opts.ShmSizeMB == 0 {
		opts.ShmSizeMB = 64
	}
	if opts.TmpSizeMB < 16 || opts.TmpSizeMB > 65536 {
		return nil, fmt.Errorf("hisn backend: tmp_size_mb %d out of range 16..65536", opts.TmpSizeMB)
	}
	if opts.ShmSizeMB < 1 || opts.ShmSizeMB > 65536 {
		return nil, fmt.Errorf("hisn backend: shm_size_mb %d out of range 1..65536", opts.ShmSizeMB)
	}
	if !filepath.IsAbs(opts.HostCwd) {
		return nil, fmt.Errorf("hisn backend: HostCwd %q must be absolute", opts.HostCwd)
	}
	opts.HostCwd = filepath.Clean(opts.HostCwd)
	surf, err := opts.Surface.Normalize(opts.HostCwd)
	if err != nil {
		return nil, fmt.Errorf("hisn backend: %w", err)
	}
	// The global sandbox.hisn.rootfs applies unless the project names one
	// (its name form was checked by the loader). Path form is global-only.
	if surf.Rootfs == "" {
		surf.Rootfs = opts.Rootfs
	}
	if err := ValidateRootfs(surf.Rootfs, true); err != nil {
		return nil, fmt.Errorf("hisn backend: %w", err)
	}
	// Global ssh settings (never from the project file): the agent and its
	// allowed fingerprints are the same switch for signing and transports.
	surf.SSHAgent = opts.SSHAgent
	surf.SSHKeys = append([]string(nil), opts.SSHKeys...)
	if surf.SSHAgent && len(surf.SSHKeys) == 0 {
		// [ssh] needs a non-empty allowlist (plan D7); an agent with no keys
		// would forward whatever the host agent holds. Under 0.5.1 the
		// signing key's fingerprint is appended to the session allowlist at
		// plan time (wiring), so a signing repo satisfies this on its own.
		return nil, fmt.Errorf("hisn backend: sandbox.hisn.ssh_agent = true needs sandbox.hisn.ssh_keys (SHA256:… fingerprints), or a repo that signs (commit.gpgsign=true resolves its key at plan time)")
	}
	if opts.SigningKey != "" && !opts.SSHAgent {
		return nil, fmt.Errorf("hisn backend: ssh signing needs sandbox.hisn.ssh_agent = true")
	}
	// A named profile is used as is and cannot carry Wakil's [home] fragment,
	// so an effective tmpfs home (the global mode when the project sets none)
	// cannot be honoured. Refuse, naming the key; never drop it silently.
	if surf.Profile != "" {
		effHome := opts.Home
		if surf.Home != "" {
			effHome = surf.Home
		}
		if effHome == HomeTmpfs {
			return nil, fmt.Errorf("hisn backend: sandbox.hisn.home = \"tmpfs\" cannot apply to hisn.profile %q (a named profile is used as is and cannot carry the [home] fragment): set sandbox.hisn.home to \"persist\" or drop hisn.profile", surf.Profile)
		}
	}
	// Resolve the effective network mode. The project file may narrow to
	// "open" but never widen: a project setting "host" is rejected (it would
	// override a user's narrower "open"). The global default "host" applies
	// when neither the project nor the user config says "open".
	if surf.Network == "host" {
		return nil, fmt.Errorf("hisn backend: .wakil/sandbox.json hisn.network = \"host\" is not allowed: a project may narrow to \"open\" but never widen; remove the key or set it to \"open\"")
	}
	if surf.Network != "" && surf.Network != "open" {
		return nil, fmt.Errorf("hisn backend: .wakil/sandbox.json hisn.network %q: want \"open\" (the only project value; it narrows)", surf.Network)
	}
	if opts.Network != "" && opts.Network != "host" && opts.Network != "open" {
		return nil, fmt.Errorf("hisn backend: sandbox.hisn.network_mode %q: want \"host\" or \"open\"", opts.Network)
	}
	// Effective: "open" if either the user config or the project says so.
	// Keep the separate candidates so a user's reset (SetNetworkMode("")) drops
	// only the user choice: the project value first, then the config value, so
	// an approved narrowing or a configured "open" is never lost.
	baseNetwork := surf.Network
	configNetwork := opts.Network
	if surf.Network == "open" || opts.Network == "open" {
		surf.Network = "open"
	} else {
		surf.Network = "" // "host" is the default; policyFor fills it in
	}
	opts.Surface = surf
	// The state directory is the user's trust root (approvals, profiles, owner
	// records): no writable surface may reach it, whatever put it there.
	for _, g := range opts.GrantableRW {
		if err := StateGuard(opts.StateDir, "sandbox.hisn.grantable_rw entry", g); err != nil {
			return nil, fmt.Errorf("hisn backend: %w", err)
		}
	}
	for _, m := range opts.Surface.MountsRW {
		if err := StateGuard(opts.StateDir, "hisn.mounts_rw entry", m); err != nil {
			return nil, fmt.Errorf("hisn backend: %w", err)
		}
	}
	if opts.HomeRoot != "" {
		if err := StateGuard(opts.StateDir, "sandbox.hisn.home_root", opts.HomeRoot); err != nil {
			return nil, fmt.Errorf("hisn backend: %w", err)
		}
	}
	return &Backend{
		inst:           newToken()[:8],
		opts:           opts,
		projectNetwork: baseNetwork,
		configNetwork:  configNetwork,
		readyTimeout:   readyCap,
		stopWait:       stopCap,
		waitIdle:       waitIdleCap,
		// hisn mounts cwd at the identical path and gives the sandbox a
		// private /tmp: host /tmp is NOT the sandbox /tmp.
		pm:          sandbox.NewPathMap(opts.HostCwd, opts.HostCwd, "/tmp"),
		gpuApproved: opts.GPUApproved,
	}, nil
}

// PlannedRisk is the plan-time label set of the generated profile for opts,
// computed exactly as Open computes it, but WITHOUT comparing it to the
// project's acknowledgement. `wakil sandbox trust` uses it to show the user
// what they are about to acknowledge. Ack is the label Wakil asks the project
// to carry (ackFor: "none" when the only surface is Wakil's own home mount).
// It never starts a session.
func PlannedRisk(ctx context.Context, opts Options) (Risk, error) {
	b, err := New(opts)
	if err != nil {
		return Risk{}, err
	}
	if err := b.Preflight(ctx); err != nil {
		return Risk{}, err
	}
	s := b.opts.Surface
	target := ""
	planPersist := ""
	if s.Profile == "" {
		if err := os.MkdirAll(b.opts.StateDir, 0o700); err != nil {
			return Risk{}, fmt.Errorf("hisn state dir: %w", err)
		}
		pp := policyParams{Cwd: b.opts.HostCwd, Home: b.opts.HomeRoot, Hostname: "wakil-plan",
			Network: b.opts.Surface.Network, GrantableRW: b.opts.GrantableRW, EnvPass: b.signingEnvPass(), ShmSize: b.opts.ShmSizeMB, TmpSize: b.opts.TmpSizeMB}
		homeP, err := b.homePersist(s)
		if err != nil {
			return Risk{}, err
		}
		planPersist = homeP
		prof, err := buildProfile(pp, s, homeP)
		if err != nil {
			return Risk{}, err
		}
		target = filepath.Join(b.opts.StateDir, "plan-trust.profile.toml")
		if err := os.WriteFile(target, prof, 0o600); err != nil {
			return Risk{}, fmt.Errorf("writing hisn profile: %w", err)
		}
		defer func() { _ = os.Remove(target) }()
	} else {
		target = s.Profile
	}
	out, err := b.output(ctx, false, "profile", "explain", target)
	if err != nil {
		return Risk{}, validateError(err, out)
	}
	d, err := parseExplain(out)
	if err != nil {
		return Risk{}, err
	}
	return Risk{Label: d.Risk, Ack: ackFor(d, planPersist, b.opts.HomeRoot, b.gpuCovered()), Capabilities: d.Capabilities}, nil
}

// Risk is the result of PlannedRisk.
type Risk struct {
	Label        string // the profile's highest label (hisn's risk)
	Ack          string // the label the project must acknowledge ("none" = nothing)
	Capabilities []sandbox.Capability
}

// Open is New plus the mandatory startup checks: preflight (version + host
// capability) and reconciliation of orphaned sessions. A failed preflight is
// an error; there is never a fallback.
//
// opts.SkipReconcile defers the orphan reconcile (the owner-record pass):
// the caller runs b.Reconcile later, after the first prompt, so the pass
// is off the start path. Failed preflight still aborts — that check is
// cheap and mandatory. Reconcile itself never blocks a working session,
// so deferring it is safe.
func Open(ctx context.Context, opts Options) (*Backend, error) {
	b, err := New(opts)
	if err != nil {
		return nil, err
	}
	endPre := timeline.Begin("hisn preflight (--version, check, ssh-agent)")
	err = b.Preflight(ctx)
	endPre()
	if err != nil {
		return nil, err
	}
	// Plan-time risk check: a label above `none` without the project's own
	// acknowledgement is a hard error HERE, before any session or UI exists.
	if err := b.planKVR(); err != nil {
		return nil, err
	}
	endPlan := timeline.Begin("hisn plan (profile build, validate, explain)")
	err = b.plan(ctx)
	endPlan()
	if err != nil {
		return nil, err
	}
	if opts.SkipReconcile {
		return b, nil
	}
	endRec := timeline.Begin("hisn reconcile (orphans)")
	err = b.Reconcile(ctx)
	endRec()
	if err != nil {
		// Reconcile problems are reported, never fatal: they must not block a
		// working session.
		diagf("hisn: orphan reconcile: %v\n", err)
	}
	return b, nil
}

// errWriter receives non-fatal diagnostics (replaced in tests). Every access
// goes through a mutex: the liveness watchdog writes diagnostics from its
// goroutine while SetDiagnostics may replace the writer concurrently.
var errWriter io.Writer = discard{}

var errWriterMu sync.Mutex

// diagf writes one diagnostic line to errWriter under the mutex.
func diagf(format string, args ...any) {
	errWriterMu.Lock()
	defer errWriterMu.Unlock()
	fmt.Fprintf(errWriter, format, args...)
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

// SetDiagnostics redirects non-fatal diagnostics (callers pass a diagWriter
// that forwards to the diag package, not os.Stderr directly).
func SetDiagnostics(w io.Writer) {
	errWriterMu.Lock()
	defer errWriterMu.Unlock()
	errWriter = w
}

// Grants returns the active grants of the current session: the backend's
// ledger, which is the single source of truth for what the sandbox can reach.
func (b *Backend) Grants() []sandbox.GrantEntry { return b.pm.Grants() }

// signingEnvPass returns the env_pass list extended with GIT_CONFIG_* names
// when signing is on (F9). GIT_CONFIG_COUNT, GIT_CONFIG_KEY_<n>, and
// GIT_CONFIG_VALUE_<n> are added so hisn's per-exec env validation accepts
// them. They are Wakil's own process environment that inject signing settings
// at COMMAND scope so a repo-local .git/config cannot shadow the enforced key.
// The F6 guard (which refuses GIT_CONFIG_* in command text) is unaffected:
// these are process env, never command text.
func (b *Backend) signingEnvPass() []string {
	pass := append([]string(nil), b.opts.EnvPass...)
	if b.opts.SigningKey == "" {
		return pass
	}
	pass = append(pass, "GIT_CONFIG_COUNT")
	for i := 0; i < 6; i++ {
		pass = append(pass,
			fmt.Sprintf("GIT_CONFIG_KEY_%d", i),
			fmt.Sprintf("GIT_CONFIG_VALUE_%d", i),
		)
	}
	return pass
}

var _ sandbox.GrantLister = (*Backend)(nil)

// Epoch advances on every session replacement.
func (b *Backend) Epoch() uint64 {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.epoch
}

// ActiveID returns the id of the running session ("" if none).
func (b *Backend) ActiveID() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.cur == nil {
		return ""
	}
	return b.cur.id
}

// LostExecs returns summaries of execs whose exit status was lost; the
// programs may still be running until the session stops.
func (b *Backend) LostExecs() []string {
	b.lostMu.Lock()
	defer b.lostMu.Unlock()
	return append([]string(nil), b.lost...)
}

// Start implements sandbox.Backend. It is idempotent for the running session
// and replaces it when asked for a different one.
func (b *Backend) Start(ctx context.Context, s sandbox.Session) error {
	if s.ID == "" {
		return errors.New("hisn backend: empty session id")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return errors.New("hisn backend: closed")
	}
	// A session whose supervisor died is NOT running: it is replaced (cleaned
	// up and started fresh) rather than treated as already started.
	if b.cur != nil && b.cur.id == s.ID && len(b.orphans) == 0 && !b.cur.dead() {
		return nil
	}
	// Snapshot active grants before the replacement so a stale-session
	// replacement does not silently drop access the user already granted
	// (stopAllLocked clears the ledger, so the snapshot must come first). Grants
	// belong to ONE chat's session: they are replayed only into a replacement of
	// the SAME id. Starting a different id never inherits them; a line says so.
	var grants []sandbox.GrantEntry
	if held := b.pm.Grants(); len(held) > 0 {
		if b.cur != nil && b.cur.id == s.ID {
			grants = held
		} else {
			diagf("hisn: not carrying %d grant(s) over to session %s (they belonged to another session)\n", len(held), s.ID)
		}
	}
	endPrev := timeline.Begin("stop previous hisn session")
	prevErr := b.stopAllLocked(ctx)
	endPrev()
	if err := prevErr; err != nil {
		// A tool call is never failed because the PREVIOUS session would not stop:
		// the new session is started regardless (a conflict on the SAME id is
		// still caught by startLocked) and the leftover stays tracked and is
		// retried by Stop/Close. One line says so.
		diagf("hisn: starting %s although the previous session was not fully stopped: %v\n", s.ID, err)
	}
	hostCwd := s.HostCwd
	if hostCwd == "" {
		hostCwd = b.opts.HostCwd
	}
	// GPU bind check (fail CLOSED): an approved GPU is a one-time, one-config
	// grant. Only an approved GPU may ever reach [gpu] — the request alone
	// never grants. The Surface from wiring carries the approved GPU in
	// b.opts.Surface.GPU and the request in b.opts.Surface.GPURequested; when
	// both are present their canonical forms must match. The one-time approve
	// hint fires in wiring.
	if b.opts.Surface.GPURequested != nil && b.opts.Surface.GPU != nil {
		if canonicalGPU(b.opts.Surface.GPURequested) != canonicalGPU(b.opts.Surface.GPU) {
			return fmt.Errorf("%w: the requested GPU config does not match the approved one; revoke with `wakil sandbox trust` and re-approve (the approved GPU is unchanged)", ErrCapability)
		}
	}
	// Re-decide the effective GPU before any profile renders (Mashūra C3
	// blocking 1). A running session is never upgraded or stripped in place:
	// an idempotent Start returns early above, so reaching here is a fresh
	// generation, where approval/revoke written by a separate
	// `wakil sandbox trust` process takes effect. A newly effective approved
	// GPU re-runs the capability check (0.6.7: "needs hisn >= 0.7.1 with
	// gpu-rocm") before it becomes effective; a revoke strips it and prints
	// the one-time hint. Caller holds b.mu for writing; the store read takes
	// the store flock only on the writer side (ApproveGPU/RevokeGPU) — a
	// lock-free read is safe because both writers publish by atomic
	// temp-file + rename, so a reader sees the whole old or the whole new
	// store, never a truncated one.
	//
	// Order matters: set Surface.GPU first, then let checkCapabilities see the
	// effective request (it keys on Surface.GPU). restore on refusal.
	if b.gpuApproved != nil && b.opts.Surface.GPURequested != nil {
		newE := (*GPURequest)(nil)
		if b.gpuApproved(b.opts.Surface.GPURequested) {
			newE = b.opts.Surface.GPURequested
		}
		if (newE == nil) != (b.opts.Surface.GPU == nil) {
			if newE == nil {
				b.opts.Surface.GPU = nil
				hintOnce(b, "gpu-revoke:"+s.ID, "hisn: GPU approval is no longer in force for this workspace — starting without GPU. Run `wakil sandbox trust` to approve it.\n")
			} else {
				b.opts.Surface.GPU = newE
				if err := b.checkCapabilities(ctx, b.opts.Binary); err != nil {
					b.opts.Surface.GPU = nil
					return err
				}
			}
		}
	}
	var l *live
	err := b.withLock(func() (err error) {
		l, err = b.startLocked(ctx, sandbox.Session{ID: s.ID, HostCwd: hostCwd})
		return err
	})
	if err != nil {
		if l != nil {
			// A failed start left a possibly-running session of ours behind:
			// keep the cleanup obligation so Stop/Close/Start retry it.
			b.orphans = append(b.orphans, l)
		}
		return err
	}
	b.cur = l
	b.epoch++
	b.pm.ResetGrants()
	// Replay grants on the replacement session. Both RO and RW grants are
	// re-issued through hisn so Landlock is updated; the policy (and thus
	// grantable_rw) does not change across replacements of the same session,
	// so this always succeeds for the same set.
	for _, g := range grants {
		args := []string{"grant", "--session", l.id}
		if g.RW {
			args = append(args, "--rw")
		}
		args = append(args, "--", g.Path)
		if _, err := b.output(ctx, false, args...); err != nil {
			// Best-effort: a failed replay is a missing grant, not a
			// start failure. The user re-grants if needed.
			diagf("hisn: grant replay for %s failed: %v\n", g.Path, err)
			continue
		}
		b.pm.AddGrant(g.Path, g.RW)
	}
	return nil
}

// stopAllLocked stops the current session and retries previously failed
// stops. Caller holds b.mu for writing.
func (b *Backend) stopAllLocked(ctx context.Context) error {
	var errs []error
	if b.cur != nil {
		b.orphans = append(b.orphans, b.cur)
		b.cur = nil
		b.epoch++
		b.pm.ResetGrants()
	}
	var still []*live
	for _, l := range b.orphans {
		l.cancel() // cancels every in-flight hisn exec client of this session
		waitTimeout(&l.wg, 10*time.Second)
		err := b.withLock(func() error { return b.stopLocked(ctx, l) })
		if err != nil {
			errs = append(errs, err)
			still = append(still, l)
		}
	}
	b.orphans = still
	return errors.Join(errs...)
}

func waitTimeout(wg *sync.WaitGroup, d time.Duration) {
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
	}
}

// Stop implements sandbox.Backend: kills the session and everything in it.
// On failure the session stays tracked for a later retry (Close, Start).
func (b *Backend) Stop(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.stopAllLocked(ctx)
}

// Close implements sandbox.Backend.
func (b *Backend) Close(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	return b.stopAllLocked(ctx)
}

// admit captures the current session for one operation. The caller must call
// the returned release when the operation finishes.
func (b *Backend) admit() (*live, func(), error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed || b.cur == nil {
		return nil, nil, sandbox.ErrNoSession
	}
	l := b.cur
	if l.dead() {
		// Never hand a dead session to a tool call. The caller learns it is
		// dead (typed error) and starts a fresh one; nothing is retried here.
		return nil, nil, l.deadErr()
	}
	l.wg.Add(1)
	return l, l.wg.Done, nil
}

// MapPath implements sandbox.Backend.
func (b *Backend) MapPath(agentPath string) (string, error)  { return b.pm.MapPath(agentPath) }
func (b *Backend) UnmapPath(hostPath string) (string, error) { return b.pm.UnmapPath(hostPath) }

// AgentRoot implements sandbox.Backend (identical to the host path).
func (b *Backend) AgentRoot() string { return b.opts.HostCwd }

// SandboxRootfs is the resolved sandbox.hisn.rootfs (store name or absolute
// path), or "" for the host toolchain. Used in tool-facing error messages.
func (b *Backend) SandboxRootfs() string { return b.opts.Surface.Rootfs }

// SetNetworkMode sets the session network mode for the next session start.
// "open" narrows outbound to public TCP only (hisn 0.6.0); "host" is the
// default. A running session keeps its mode; the value applies to the next
// Start. The caller validates; an unknown value is ignored.
func (b *Backend) SetNetworkMode(mode string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if mode != "open" && mode != "host" && mode != "" {
		return
	}
	// An explicit value (open or host) is the user's override and wins over
	// the approved per-project value; "" (reset) clears the user override
	// and restores the project's value, else the config value, else the
	// built-in default. An approved project "open" is never widened back to
	// "host" by a reset; the user may still explicitly ask for /network host.
	if mode == "" {
		mode = b.projectNetwork
		if mode == "" {
			mode = b.configNetwork
		}
	}
	if mode == "host" {
		mode = ""
	}
	b.opts.Network = mode
	b.opts.Surface.Network = mode
}

// LiveNetworkMode implements sandbox.NetworkGetter, returning the running
// session's live network mode and true when a session is alive, or ("", false)
// when no session is running.
func (b *Backend) LiveNetworkMode() (string, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.cur != nil && !b.cur.dead() {
		if b.cur.network == "open" {
			return "open", true
		}
		return "host", true
	}
	return "", false
}

// ProjectNetworkMode reports the approved per-project network candidate
// ("open" or ""). It lets the tool layer name the project as the source of the
// effective mode and the decision that may be overridden by /network host.
func (b *Backend) ProjectNetworkMode() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.projectNetwork == "open" {
		return "open"
	}
	return ""
}

// NetworkMode implements sandbox.NetworkGetter, returning the live session's
// network mode ("open" or "host") when a session is running, or the configured
// next-session mode (including project-file narrowing and SetNetworkMode) when
// no session is running yet.
func (b *Backend) NetworkMode() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.cur != nil && !b.cur.dead() {
		if b.cur.network == "open" {
			return "open"
		}
		return "host"
	}
	if b.opts.Surface.Network == "open" {
		return "open"
	}
	return "host"
}

// SandboxTempDir implements sandbox.Backend: the session-private /tmp.
func (b *Backend) SandboxTempDir() string { return "/tmp" }

// bindCtx ties ctx to the session instance: it is cancelled when the session is
// being replaced or stopped, so a control operation cannot outlive its session.
func bindCtx(ctx context.Context, l *live) (context.Context, context.CancelFunc) {
	cctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(l.ctx, cancel)
	if l.ctx.Err() != nil {
		cancel() // already replaced: do not wait for the async AfterFunc
	}
	return cctx, func() { stop(); cancel() }
}

// stillCurrent reports whether l is still the running session.
func (b *Backend) stillCurrent(l *live) bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.cur == l
}

// Grant implements sandbox.Backend.
func (b *Backend) Grant(ctx context.Context, path string, rw bool) error {
	l, release, err := b.admit()
	if err != nil {
		return err
	}
	defer release()
	ctx, done := bindCtx(ctx, l)
	defer done()
	if !filepath.IsAbs(path) {
		return fmt.Errorf("hisn grant: path %q is not absolute", path)
	}
	if rw {
		if err := b.guardStateNotWritable("rw grant", path); err != nil {
			return err
		}
	}
	args := []string{"grant", "--session", l.id}
	if rw {
		args = append(args, "--rw")
	}
	args = append(args, "--", path)
	out, err := b.output(ctx, false, args...)
	if err != nil {
		// `out` is hisn's own client output (no program is involved), so a
		// refused connection here is trustworthy evidence the session is dead.
		if l.noteRefused(out) || l.dead() { // or the supervisor died mid-request
			return l.deadErr()
		}
		return classifyControlError("grant", path, out, err)
	}
	// Only record the grant if the session it was made in is still the
	// current one; otherwise it would leak into the replacement's path map.
	if !b.stillCurrent(l) {
		return sandbox.ErrNoSession
	}
	b.pm.AddGrant(path, rw)
	return nil
}

// Revoke implements sandbox.Backend with a SOFT revoke: the path stops
// resolving but already-open descriptors may survive. See the design note.
func (b *Backend) Revoke(ctx context.Context, path string) error {
	l, release, err := b.admit()
	if err != nil {
		return err
	}
	defer release()
	ctx, done := bindCtx(ctx, l)
	defer done()
	out, err := b.output(ctx, false, "revoke", "--session", l.id, "--", path)
	if err != nil {
		// `out` is hisn's own client output (no program is involved), so a
		// refused connection here is trustworthy evidence the session is dead.
		if l.noteRefused(out) || l.dead() { // or the supervisor died mid-request
			return l.deadErr()
		}
		return classifyControlError("revoke", path, out, err)
	}
	if !b.stillCurrent(l) {
		return sandbox.ErrNoSession
	}
	b.pm.RemoveGrant(path)
	return nil
}

func classifyControlError(op, path, out string, err error) error {
	msg := strings.TrimSpace(out)
	switch {
	case strings.Contains(msg, "E_NOT_GRANTABLE"):
		return fmt.Errorf("%w: %s", sandbox.ErrNotGrantable, path)
	case strings.Contains(msg, "E_PATH_FORBIDDEN"):
		return fmt.Errorf("%w: %s (%s)", sandbox.ErrPathForbidden, path, msg)
	}
	// Fallback: a whole-output hisn-error/v1 object surfaces as code+message;
	// plain text passes through byte-identical.
	if rendered, ok := ownHisnError(msg); ok {
		return fmt.Errorf("hisn %s %s: %w: %s", op, path, err, rendered)
	}
	return fmt.Errorf("hisn %s %s: %w: %s", op, path, err, msg)
}
