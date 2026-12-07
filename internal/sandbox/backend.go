// Package sandbox defines the backend-neutral contract between Wakil's tool
// layer and a concrete sandbox implementation (hisn, docker, ...). It is a
// leaf package: it imports nothing from Wakil so every layer can depend on it.
package sandbox

import (
	"context"
	"errors"
	"io"
)

// MinHisnVersion is the oldest hisn release the hisn backend (and the
// launcher's default-backend decision) supports. 0.6.7 is the first release
// whose ssh-agent proxy gates signing by seat role (owner/member sign, an
// observer is refused SSH_AGENT_FAILURE): before it, signing was
// allowlist-only, so a non-owner exec could sign. The 0.6.5 floor it
// replaces was the first sound open-mode release (0.6.1 fixed a policy bypass
// where network = "open" did not fully enforce the policy for a socket
// handed to a program before a connect that then failed, and 0.6.2 closed
// the remaining open-mode timing gap — the supervisor executes every listen
// and INET connect/bind itself; hisn 0.6.2+ also requires Landlock ABI v4,
// i.e. kernel 6.7, for network = "open", enforced at Preflight). The
// constant lives here, in the leaf backend-neutral package both
// internal/config and internal/sandbox/hisn already import, so the minimum
// cannot drift between the two constants that used to guard selection and
// refusal separately.
const MinHisnVersion = "0.6.7"

// MinHisnReason is why MinHisnVersion is the minimum, in a form that follows
// "need >= <version>" in a user-facing message. It names both floors the
// upgrade enforces: the seat-role signing gate (the 0.6.7 change) and the
// open-mode kernel floor (the 0.6.2+ change, enforced by the dedicated
// kernel-floor error once the version check passes).
const MinHisnReason = "signing is gated by seat role (owner/member sign, observer is refused); open network mode needs hisn 0.6.2+ (Landlock ABI v4 / kernel 6.7)"

// Sentinel errors shared by all backends.
var (
	// ErrNotSupported is returned by operations a backend cannot perform
	// (e.g. dynamic grants on docker, whose mounts are fixed at start).
	ErrNotSupported = errors.New("sandbox: operation not supported by this backend")
	// ErrNoSession is returned when an operation needs a started session.
	ErrNoSession = errors.New("sandbox: no active session")
	// ErrSessionDead is returned when the session existed but its supervisor
	// has exited (crash, OOM, external kill). The session is gone for good: the
	// caller must start a fresh one before the next tool call.
	ErrSessionDead = errors.New("sandbox: session is dead")
	// ErrDetachedLost is returned by detached-exec verbs when the exec or its
	// session is gone (incarnation mismatch, E_NO_EXEC, E_NO_SESSION): the
	// command may have run but Wakil can no longer bind an exit to it.
	// Callers must report it as lost, never fabricate an exit.
	ErrDetachedLost = errors.New("sandbox: detached exec lost")
	// ErrNoHostPath is returned by MapPath for a path that is visible inside
	// the sandbox but has no host representation (e.g. the private /tmp).
	ErrNoHostPath = errors.New("sandbox: path has no host representation")
	// ErrNotVisible is returned for a path the sandbox cannot see at all.
	ErrNotVisible = errors.New("sandbox: path is not visible inside the sandbox")
	// ErrNotGrantable is returned when a read-write grant is requested outside
	// every configured grantable prefix. Callers must surface it to the user;
	// they must not retry with a different path or widen the policy.
	ErrNotGrantable = errors.New("sandbox: path is not grantable read-write (outside sandbox.hisn.grantable_rw)")
	// ErrPathForbidden is returned when the backend refuses a path outright.
	ErrPathForbidden = errors.New("sandbox: path forbidden by the sandbox")
	// ErrSessionInUse is returned when the session id is already taken by a
	// session Wakil did not create, or by another live Wakil process.
	ErrSessionInUse = errors.New("sandbox: session id already in use")
)

// Session identifies the sandbox session a Backend manages. One session
// belongs to one Wakil chat; ID is the chat ID.
type Session struct {
	ID      string // chat ID
	HostCwd string // absolute, symlink-free host workspace directory
}

// ExecSpec describes one command to run inside the session. Stdio is always
// piped, never a tty.
type ExecSpec struct {
	Argv []string
	// Cwd is an AGENT-side path. It may be host-representable (workspace,
	// grants) or sandbox-private (/tmp); the backend decides which.
	Cwd string
	// Env carries per-exec variables. Only names the backend's allowlist
	// accepts are permitted; anything else rejects the whole call.
	Env   map[string]string
	Stdin io.Reader
	// Stdout receives the program's stdout. A nil Stderr merges stderr into
	// Stdout over a single pipe, preserving interleaving.
	Stdout io.Writer
	Stderr io.Writer
}

// ExitInfo is the outcome of one exec.
type ExitInfo struct {
	// Code is the program's exit status (128+sig if signalled). Meaningful
	// only when neither Lost nor BackendError is set.
	Code int
	// Lost means the supervisor lost track of the program: it MAY STILL BE
	// RUNNING inside the session. Callers must not treat it as an exit.
	Lost bool
	// BackendError means the sandbox tooling itself failed (policy, session
	// or confinement problem), not the program.
	BackendError bool
}

// ExecHandle is a started exec.
type ExecHandle interface {
	// Wait blocks until the exec finishes.
	Wait() (ExitInfo, error)
	// Kill asks the program to stop (TERM, then KILL after a grace period).
	Kill() error
	// Pid is the pid of the HOST-side client process driving the exec. It is
	// not a pid inside the sandbox.
	Pid() int
}

// Backend is one sandbox implementation. A Backend manages at most one
// session at a time and is restartable: Start may be called again after Stop
// (with the same or another session). Implementations must be safe for
// concurrent Exec calls.
type Backend interface {
	// Start brings up the session. It must not adopt or disturb a session it
	// did not create.
	Start(ctx context.Context, s Session) error
	// Exec starts a command in the running session.
	Exec(ctx context.Context, spec ExecSpec) (ExecHandle, error)
	// Grant makes a host path visible inside the session (read-only unless rw).
	Grant(ctx context.Context, path string, rw bool) error
	// Revoke withdraws a grant (soft: the path stops resolving; already-open
	// descriptors may survive).
	Revoke(ctx context.Context, path string) error
	// Stop ends the session and everything inside it. Failure must leave the
	// recovery information needed to stop it later.
	Stop(ctx context.Context) error
	// MapPath translates an AGENT path to a HOST path. Returns ErrNoHostPath
	// for sandbox-private paths and ErrNotVisible for invisible ones.
	MapPath(agentPath string) (hostPath string, err error)
	// UnmapPath is the inverse of MapPath.
	UnmapPath(hostPath string) (agentPath string, err error)
	// AgentRoot is the workspace root as the agent sees it.
	AgentRoot() string
	// SandboxTempDir is the sandbox-private temp directory (never a host path).
	SandboxTempDir() string
	// Close releases the backend for good (retrying any failed stop).
	Close(ctx context.Context) error
}

// Reconciler is an optional Backend capability: a startup reconcile that can be
// deferred off the start path (called after the first prompt). A backend that
// supports it implements this interface; callers type-assert. hisn uses it for
// its `ls --prune` sweep plus the owner-record orphan pass.
type Reconciler interface {
	// Reconcile sweeps provably-stale session directories and dead owner
	// records. It must not disturb a live session. Failure is reported, never
	// fatal to a working session.
	Reconcile(ctx context.Context) error
}

// NetworkBackend is an optional Backend capability: the backend can change
// its session network mode before a session starts. "open" narrows outbound
// to public TCP only (hisn 0.6.0); "host" is the default. The value applies
// to the NEXT session start; a running session keeps its mode.
type NetworkBackend interface {
	SetNetworkMode(mode string)
}

// NetworkGetter is an optional Backend capability: reports the session network
// mode ("host" or "open") without shelling out. LiveNetworkMode returns the
// running session's live mode and ok=true when a session is running, or
// ("", false) when no session is running yet.
type NetworkGetter interface {
	NetworkMode() string
	LiveNetworkMode() (mode string, running bool)
}

// ProjectNetworkGetter is an optional Backend capability: reports the approved
// per-project network candidate ("open" or ""). The tool layer uses it to name
// the project as the source and to print the override line for an explicit
// choice that wins over it.
type ProjectNetworkGetter interface {
	ProjectNetworkMode() string
}

// DetachedBackend is an optional Backend capability: the backend can run
// commands as detached execs owned by the session (hisn 0.6.7's
// `exec --detach`), with liveness/output/signal through the exec-* verbs
// and completion through the journal wait. It is the only detached surface
// the tool layer knows; the executor layer implements it on top of the
// `Backend` it wraps. Every method carries the session id and the
// incarnation recorded at start; a mismatch is ErrDetachedLost, never a
// guess. DetachedOutputWinder (below) is the additive kept-window
// capability some DetachedBackends also offer; it is not part of this
// interface, so backends that never rotate keep working unchanged.
type DetachedBackend interface {
	// StartDetached starts argv as a detached exec in the session and
	// returns its exec id and incarnation. The reply's exec id is the only
	// start-time identity.
	StartDetached(ctx context.Context, sessionID string, argv []string) (execID, incarnation string, err error)
	// DetachedStatus reports whether execID (at incarnation) is still
	// running, and its exit code when it has exited.
	DetachedStatus(ctx context.Context, sessionID, execID, incarnation string) (running bool, exitCode int, err error)
	// DetachedOutput reads up to limit bytes of execID's output from
	// offset, returning the bytes and the offset one past the last byte read.
	// Kept-window info (whether the stream rotated and its earliest bytes
	// were lost) is available from DetachedOutputWinder; DetachedOutput is
	// unchanged for callers that only need the bytes.
	DetachedOutput(ctx context.Context, sessionID, execID, incarnation string, offset, limit int64) (data string, nextOffset int64, err error)
	// SignalDetached delivers signal ("TERM", "INT", "KILL", "HUP") to execID.
	SignalDetached(ctx context.Context, sessionID, execID, incarnation, signal string) error
	// WaitDetached blocks until the exec's exec/exit record arrives on the
	// journal (cursor is the wseq to read after), returns the exit code and
	// the advanced cursor, and binds only to this exec's record. Timeout is
	// DetachedTimeoutError; session end is DetachedSessionEndedError; a
	// journal gap is DetachedGapError naming the cursor.
	WaitDetached(ctx context.Context, sessionID, execID, incarnation string, cursor int64, waitSecs int) (exitCode int, newCursor int64, err error)
}

// DetachedOutputWinder is the additive kept-window capability a rotating
// backend may also provide. DetachedBackend stays unchanged (backends that
// never rotate need no extra method); a caller that needs the loss signal
// type-asserts for this interface.
type DetachedOutputWinder interface {
	// DetachedOutputWindow is DetachedOutput with the kept-window info.
	// The window is the [base, total) range hisn still keeps: base is the
	// oldest offset still kept, total is the full stream size. rotatedAway
	// reports whether bytes before base were lost (a read below base is
	// answered with the oldest kept data, not the requested bytes). The
	// zero-value window (base 0, total == the stream size, rotatedAway
	// false) is the no-rotation answer. nextOffset is one past the last
	// returned byte; the returned data starts at base, not at offset, for
	// a rotated read below base.
	DetachedOutputWindow(ctx context.Context, sessionID, execID, incarnation string, offset, limit int64) (data string, nextOffset int64, base int64, total int64, rotatedAway bool, err error)
}

// DetachedSpecBackend is an additive optional interface for DetachedBackends
// that accept ExecSpec (Cwd + allowlisted Env) on detached starts. Callers
// type-assert for it so existing DetachedBackend test doubles keep working.
type DetachedSpecBackend interface {
	StartDetachedSpec(ctx context.Context, sessionID string, spec ExecSpec) (execID, incarnation string, err error)
}
