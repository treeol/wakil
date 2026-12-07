package exec

import (
	"context"
	"fmt"
	"sync"

	"github.com/treeol/wakil/internal/sandbox"
)

// DetachedExecer is the executor capability for background work run as
// detached execs owned by the sandbox session (hisn 0.6.7's
// `exec --detach` + journal --wait). Only the hisn backend offers it,
// behind one merged gate (config resolved true AND the hisn capability
// probe reports the three features); every other executor falls through
// to the legacy StartBackground path. See capabilities.go.
type DetachedExecer interface {
	// DetachedJournalCursor returns the journal wseq at which a wait
	// started just now should begin (the start cursor). Call it BEFORE
	// DetachedStart, so the cursor is at or before the exec's own records.
	DetachedJournalCursor(ctx context.Context) (int64, error)
	// DetachedStart starts argv as a detached exec in the ambient session
	// and returns its exec id and incarnation. The reply's exec id is the
	// only start-time identity.
	DetachedStart(ctx context.Context, argv []string) (execID, incarnation string, err error)
	// DetachedStatus reports whether execID (at incarnation) is still
	// running, and its exit code when exited.
	DetachedStatus(ctx context.Context, execID, incarnation string) (running bool, exitCode int, err error)
	// DetachedOutput reads up to limit bytes of execID's output from
	// offset, returning the bytes and the offset one past the last byte read.
	DetachedOutput(ctx context.Context, execID, incarnation string, offset, limit int64) (data string, nextOffset int64, err error)
	// DetachedOutputWindow is DetachedOutput with the kept-window info
	// (see sandbox.DetachedOutputWinder): base, total, rotatedAway. The
	// backend provides it only when it can rotate (hisn does); the
	// wrapper type-asserts and reports a no-rotation window otherwise.
	DetachedOutputWindow(ctx context.Context, execID, incarnation string, offset, limit int64) (data string, nextOffset int64, base int64, total int64, rotatedAway bool, err error)
	// DetachedSignal delivers signal ("TERM", "INT", "KILL", "HUP") to execID.
	DetachedSignal(ctx context.Context, execID, incarnation, signal string) error
	// DetachedWait blocks until execID's exec/exit record arrives on the
	// journal (cursor is the wseq to read after) and returns the exit code
	// plus the advanced cursor. Binds only to this exec's record.
	DetachedWait(ctx context.Context, execID, incarnation string, cursor int64, waitSecs int) (exitCode int, newCursor int64, err error)
}

// detachedExecutor wraps a BackendExecutor plus a DetachedBackend to offer
// DetachedExecer. It forwards every other Executor call unchanged. The
// wrapper never panics on a nil backend: the wiring gate only builds it
// when the backend is present.
type detachedExecutor struct {
	Executor
	backend sandbox.DetachedBackend
	// root mirrors the BackendExecutor this wraps: argv cwd is the
	// executor's root (worktree child root included). The F9
	// GIT_CONFIG_* env from BackendExecutor.signingEnv() is carried
	// into each detached start (via the backend's env allowlist) so a
	// background `git commit` cannot bypass enforced signing.
	root string
	mu   sync.Mutex
	// epochCtx is cancelled on BindChat/ResetSandbox/Close so journal
	// waiters bound to the old session die with it. Each journal waiter
	// (agent reaper) derives a per-exec child of the epoch context, so
	// kill_process cancels only its own waiter, never the epoch.
	epochCtx    context.Context
	epochCancel context.CancelFunc
}

var _ DetachedExecer = (*detachedExecutor)(nil)
var _ Executor = (*detachedExecutor)(nil)
var _ PrivateWorkspaceHost = (*detachedExecutor)(nil)

// WrapDetachedExecer builds the DetachedExecer wrapper around be using db
// (the hisn backend). The returned executor still satisfies Executor and,
// crucially, DetachedExecer.
func WrapDetachedExecer(be Executor, db sandbox.DetachedBackend) Executor {
	root := ""
	if be != nil {
		root = be.WorkspaceRoot()
	}
	return &detachedExecutor{Executor: be, backend: db, root: root}
}

// PlanPrivateWorkspace forwards independent sandbox planning without reusing
// the detached session or its grants.
func (w *detachedExecutor) PlanPrivateWorkspace() (*PrivateWorkspacePlan, error) {
	host, ok := w.Executor.(PrivateWorkspaceHost)
	if !ok {
		return nil, fmt.Errorf("executor does not support independent writer sandboxes")
	}
	return host.PlanPrivateWorkspace()
}

// cursor is the journal-cursor accessor the leaf DetachedBackend surface
// does not carry; the hisn backend's JournalCursor method satisfies it.
type journalCursorer interface {
	// JournalCursor returns the newest journal wseq (the start cursor).
	// The executor reaches it via this assertion so the leaf interface
	// stays hisn-free.
	JournalCursor(ctx context.Context) (int64, error)
}

// DetachedJournalCursor implements DetachedExecer: the cursor is read
// BEFORE DetachedStart, so it is at or before the exec's own records.
func (w *detachedExecutor) DetachedJournalCursor(ctx context.Context) (int64, error) {
	if w.backend == nil {
		return 0, fmt.Errorf("detached exec unavailable (no backend)")
	}
	j, ok := w.backend.(journalCursorer)
	if !ok {
		// Without a journal cursor the wait cannot be bounded; the
		// caller must re-base from journal --info.
		return 0, fmt.Errorf("detached exec backend does not expose a journal cursor")
	}
	return j.JournalCursor(ctx)
}

// EnsureSession implements the agent's optional session hook: it starts
// the bound chat's sandbox session through the wrapped executor's own
// admission (the lazy start every sandboxed call uses). A wrapped executor
// without the method (a test double, a worktree child) is a no-op, so the
// detached start behaves as before.
func (w *detachedExecutor) EnsureSession(ctx context.Context) error {
	es, ok := w.Executor.(interface {
		EnsureSession(ctx context.Context) error
	})
	if !ok {
		return nil
	}
	return es.EnsureSession(ctx)
}

// DetachedStart implements DetachedExecer. Argv is exactly the command the
// legacy path runs (sh -c semantics preserved); the exit-marker wrapper is
// NOT applied — the journal exit record is the exit-code carrier.
func (w *detachedExecutor) DetachedStart(ctx context.Context, argv []string) (string, string, error) {
	if w.backend == nil {
		return "", "", fmt.Errorf("detached exec unavailable (no backend)")
	}
	var env map[string]string
	if se, ok := w.Executor.(interface{ signingEnv() map[string]string }); ok {
		env = se.signingEnv()
	}
	if sb, ok := w.backend.(sandbox.DetachedSpecBackend); ok {
		return sb.StartDetachedSpec(ctx, w.sessionID(), sandbox.ExecSpec{Argv: argv, Cwd: w.root, Env: env})
	}
	if len(env) > 0 {
		return "", "", fmt.Errorf("detached exec backend does not support signing environment enforcement")
	}
	return w.backend.StartDetached(ctx, w.sessionID(), argv)
}

func (w *detachedExecutor) DetachedStatus(ctx context.Context, execID, incarnation string) (bool, int, error) {
	if w.backend == nil {
		return false, 0, fmt.Errorf("detached exec unavailable (no backend)")
	}
	return w.backend.DetachedStatus(ctx, w.sessionID(), execID, incarnation)
}

func (w *detachedExecutor) DetachedOutput(ctx context.Context, execID, incarnation string, offset, limit int64) (string, int64, error) {
	if w.backend == nil {
		return "", 0, fmt.Errorf("detached exec unavailable (no backend)")
	}
	return w.backend.DetachedOutput(ctx, w.sessionID(), execID, incarnation, offset, limit)
}

func (w *detachedExecutor) DetachedOutputWindow(ctx context.Context, execID, incarnation string, offset, limit int64) (string, int64, int64, int64, bool, error) {
	if w.backend == nil {
		return "", 0, 0, 0, false, fmt.Errorf("detached exec unavailable (no backend)")
	}
	if win, ok := w.backend.(sandbox.DetachedOutputWinder); ok {
		return win.DetachedOutputWindow(ctx, w.sessionID(), execID, incarnation, offset, limit)
	}
	data, next, err := w.backend.DetachedOutput(ctx, w.sessionID(), execID, incarnation, offset, limit)
	return data, next, 0, next, false, err
}

func (w *detachedExecutor) DetachedSignal(ctx context.Context, execID, incarnation, signal string) error {
	if w.backend == nil {
		return fmt.Errorf("detached exec unavailable (no backend)")
	}
	return w.backend.SignalDetached(ctx, w.sessionID(), execID, incarnation, signal)
}

func (w *detachedExecutor) DetachedWait(ctx context.Context, execID, incarnation string, cursor int64, waitSecs int) (int, int64, error) {
	if w.backend == nil {
		return 0, 0, fmt.Errorf("detached exec unavailable (no backend)")
	}
	return w.backend.WaitDetached(ctx, w.sessionID(), execID, incarnation, cursor, waitSecs)
}

// sessionID returns the ambient hisn session id for the bound chat. It
// comes from the backend's ActiveID when the backend exposes it.
func (w *detachedExecutor) sessionID() string {
	if s, ok := w.backend.(interface{ ActiveID() string }); ok {
		return s.ActiveID()
	}
	return ""
}

// DetachedSessionID exposes the ambient session id so a caller can
// compare a stored DetachedExecRecord's SessionID against the session
// it is about to act on: acting across sessions (probing exec-status
// against a session that replaced the exec's own) is a wrong-exec
// binding (Mashūra F4 fix).
func (w *detachedExecutor) DetachedSessionID() string {
	return w.sessionID()
}

// BindChat implements exec.ChatBinder by forwarding and cancelling the
// epoch context so journal waiters bound to the old session die.
func (w *detachedExecutor) BindChat(ctx context.Context, chatID string) error {
	w.mu.Lock()
	if w.epochCancel != nil {
		w.epochCancel()
	}
	w.epochCtx, w.epochCancel = context.WithCancel(context.Background())
	w.mu.Unlock()
	if b, ok := w.Executor.(ChatBinder); ok {
		return b.BindChat(ctx, chatID)
	}
	return nil
}

// EpochContext returns the current epoch context (cancelled on BindChat,
// ResetSandbox and Close). The agent reaper derives a per-exec child of
// it for each journal waiter.
func (w *detachedExecutor) EpochContext() context.Context {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.epochCtx == nil {
		w.epochCtx, w.epochCancel = context.WithCancel(context.Background())
	}
	return w.epochCtx
}

// ResetSandbox implements exec.SandboxResetter: cancels the epoch so
// journal waiters bound to the old session die, then forwards.
func (w *detachedExecutor) ResetSandbox(ctx context.Context) error {
	w.mu.Lock()
	if w.epochCancel != nil {
		w.epochCancel()
	}
	w.epochCtx, w.epochCancel = context.WithCancel(context.Background())
	w.mu.Unlock()
	if r, ok := w.Executor.(SandboxResetter); ok {
		return r.ResetSandbox(ctx)
	}
	return nil
}

// Close implements Executor: cancels the epoch so journal waiters die,
// then closes the inner executor (which stops the session).
func (w *detachedExecutor) Close() error {
	w.mu.Lock()
	if w.epochCancel != nil {
		w.epochCancel()
	}
	w.mu.Unlock()
	if w.Executor != nil {
		return w.Executor.Close()
	}
	return nil
}

// ── helpers shared with the agent layer ─────────────────────────────────────

// DetachedArgv builds the exact argv a detached start runs: sh -c
// semantics, no exit-marker wrapper. userCmd is already UserCommand-processed
// by the caller.
func DetachedArgv(userCmd string) []string {
	return []string{"sh", "-c", userCmd}
}

// DetachedShellOutputCap is the inline cap for a detached run_shell that
// finishes inside its deadline (the same 1 MB tail as the legacy path).
const DetachedShellOutputCap = 1 << 20 // 1 MB
