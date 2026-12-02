package hisn

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/treeol/wakil/internal/sandbox"
	"github.com/treeol/wakil/internal/sandbox/hisn/ctl"
)

// Exec implements sandbox.Backend. Two paths share one validation:
//   - ctl (default): the control-socket client (internal/sandbox/hisn/ctl);
//     exec_id-signalled, one connection per exec, stdio over SCM_RIGHTS.
//   - CLI (sandbox.hisn.exec_via_cli = true): `hisn exec --session ID …`,
//     one client process per call. It is also the ownership transport for
//     the browser (ExecCLI), so it stays until a control-socket ownership
//     protocol replaces it (0.5.x).
func (b *Backend) Exec(ctx context.Context, spec sandbox.ExecSpec) (sandbox.ExecHandle, error) {
	if len(spec.Argv) == 0 {
		return nil, fmt.Errorf("hisn exec: empty argv")
	}
	cwd, err := b.resolveExecCwd(spec.Cwd)
	if err != nil {
		return nil, err
	}
	// Per-exec env is allowlisted: only env_pass names, never computed ones.
	env, err := b.validateExecEnv(spec.Env)
	if err != nil {
		return nil, err
	}

	l, release, err := b.admit()
	if err != nil {
		return nil, err
	}
	if l.ctx.Err() != nil { // died or replaced between admission and here
		release()
		if l.dead() {
			return nil, l.deadErr()
		}
		return nil, sandbox.ErrNoSession
	}

	if b.opts.ExecViaCLI {
		return b.execCLI(ctx, l, release, spec, cwd, env)
	}
	return b.execCtl(ctx, l, release, spec, cwd, env)
}

// validateExecEnv builds the per-exec env map: every key must be in
// sandbox.hisn.env_pass and not computed by hisn, else the WHOLE call fails.
//
// F9: GIT_CONFIG_COUNT, GIT_CONFIG_KEY_*, and GIT_CONFIG_VALUE_* are allowed
// when the session carries signing (opts.SigningKey != ""). They are
// Wakil's own process environment that inject signing settings at COMMAND
// scope so a repo-local .git/config cannot shadow the enforced key. They are
// not command text, so the F6 guard (which refuses GIT_CONFIG_* in the command
// line) is unaffected.
func (b *Backend) validateExecEnv(e map[string]string) (map[string]string, error) {
	allowed := map[string]bool{}
	for _, n := range b.opts.EnvPass {
		allowed[n] = true
	}
	keys := make([]string, 0, len(e))
	for k := range e {
		if isComputedEnv(k) {
			return nil, fmt.Errorf("hisn exec: env %q is computed by hisn", k)
		}
		if !allowed[k] && !isSigningConfigEnv(k, b.opts.SigningKey != "") {
			return nil, fmt.Errorf("hisn exec: env %q is not allowed (not in sandbox.hisn.env_pass or computed by hisn)", k)
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := map[string]string{}
	for _, k := range keys {
		out[k] = e[k]
	}
	return out, nil
}

// isSigningConfigEnv reports whether k is a GIT_CONFIG_* env var that Wakil
// injects for signing (F9). GIT_CONFIG_COUNT, GIT_CONFIG_KEY_<n>, and
// GIT_CONFIG_VALUE_<n> are allowed only when signing is on; they are
// Wakil's own process environment, never command text.
func isSigningConfigEnv(k string, signing bool) bool {
	if !signing {
		return false
	}
	if k == "GIT_CONFIG_COUNT" {
		return true
	}
	if strings.HasPrefix(k, "GIT_CONFIG_KEY_") || strings.HasPrefix(k, "GIT_CONFIG_VALUE_") {
		return true
	}
	return false
}

// resolveExecCwd maps the AGENT-side Cwd to the execution path.
func (b *Backend) resolveExecCwd(cwd string) (string, error) {
	if cwd == "" {
		return "", nil
	}
	return b.pm.ResolveExecCwd(cwd)
}

// ExecCLI implements sandbox.CLIExecer: it runs spec through the `hisn exec
// --session <id>` client, so the host process carries the session id in its
// argv (the ownership marker for long-lived processes such as the browser).
// The CLI path is NOT a fallback for this use: it is the ownership transport
// until a control-socket ownership protocol replaces it (open item in
// docs/adr/0010-open-items-carried-forward.md). Tool calls keep the control socket.
func (b *Backend) ExecCLI(ctx context.Context, spec sandbox.ExecSpec) (sandbox.ExecHandle, error) {
	if len(spec.Argv) == 0 {
		return nil, fmt.Errorf("hisn exec: empty argv")
	}
	cwd, err := b.resolveExecCwd(spec.Cwd)
	if err != nil {
		return nil, err
	}
	env, err := b.validateExecEnv(spec.Env)
	if err != nil {
		return nil, err
	}
	l, release, err := b.admit()
	if err != nil {
		return nil, err
	}
	if l.ctx.Err() != nil {
		release()
		if l.dead() {
			return nil, l.deadErr()
		}
		return nil, sandbox.ErrNoSession
	}
	return b.execCLI(ctx, l, release, spec, cwd, env)
}

// ActiveSessionID implements sandbox.CLIExecer.
func (b *Backend) ActiveSessionID() string { return b.ActiveID() }

// execCLI runs one `hisn exec --session <id>` client process for spec. The
// session is addressed by its ID — the identity the owner record and the
// browser's argv ownership check are bound to; a name can be released and
// reused, an id cannot — and the client labels itself, so hisn's audit shows
// which Wakil ran the command. (grant, revoke and ls take no --client flag in
// 0.4.0; hisn derives their label.)
func (b *Backend) execCLI(ctx context.Context, l *live, release func(), spec sandbox.ExecSpec, cwd string, env map[string]string) (sandbox.ExecHandle, error) {
	args := []string{"exec", "--session", l.id, "--client", l.label}
	if cwd != "" {
		args = append(args, "--cwd", cwd)
	}
	for k, v := range env {
		args = append(args, "--env", k+"="+v)
	}
	args = append(args, "--")
	args = append(args, spec.Argv...)

	// The exec client dies with the caller's ctx AND with the session epoch.
	cctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(l.ctx, cancel)

	// Capture the client's stderr so an exit-125 E_TOO_LARGE (hisn 0.6.5: a
	// request over the supervisor's line limit is now an explicit error
	// object, not a dropped connection) can be surfaced as a clear,
	// program-never-started tool error in Wait, instead of the generic
	// "hisn error" the diagWriter path reports today.
	var tooLarge atomic.Bool
	var tooLargeMsg atomic.Value // string: the rendered error object

	var out io.Writer = io.Discard
	if spec.Stdout != nil {
		out = spec.Stdout
	}
	// One gate for both streams: Stdout and Stderr are routinely the same writer.
	var gate copyGate
	dw := &diagWriter{w: gate.wrap(out)}
	capTooLarge := func(w io.Writer) io.Writer {
		return &tooLargeWriter{w: w, seen: &tooLarge, msg: &tooLargeMsg}
	}
	cmd := b.command(cctx, false, args...)
	cmd.Stdin = spec.Stdin
	cmd.Stdout = gate.wrap(out)
	cmd.Stderr = dw
	if spec.Stderr != nil {
		dw = &diagWriter{w: gate.wrap(spec.Stderr)}
		cmd.Stderr = dw
	}
	// Wrap the stderr sink so a whole-output E_TOO_LARGE object is caught.
	// capTooLarge must see the same bytes diagWriter sees.
	prevStderr := cmd.Stderr
	cmd.Stderr = capTooLarge(prevStderr)
	h, err := sandbox.StartCmd(cmd)
	if err != nil {
		stop()
		cancel()
		release()
		return nil, err
	}
	return &execHandle{b: b, l: l, h: h, dw: dw, argv: spec.Argv, tooLarge: &tooLarge, tooLargeMsg: &tooLargeMsg, cleanup: func() { stop(); cancel(); release() }}, nil
}

// tooLargeWriter detects a whole-output E_TOO_LARGE error object on an exec
// client's stderr (hisn 0.6.5+, 0.6.5 E_TOO_LARGE: an oversized request is
// refused pre-send with exit 125 and the object on stderr, so the program
// provably never started). Bytes pass through unchanged; detection is a
// side-channel only, never a stdout/stderr mutation.
type tooLargeWriter struct {
	w    io.Writer
	buf  []byte
	seen *atomic.Bool
	msg  *atomic.Value
}

func (t *tooLargeWriter) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if e, ok := parseHisnError(string(t.buf)); ok && e.IsTooLarge() {
		t.seen.Store(true)
		t.msg.Store(e.Error())
	}
	return t.w.Write(p)
}

// execHandle post-processes the hisn client's exit into a sandbox.ExitInfo.
type execHandle struct {
	b           *Backend
	l           *live
	h           *sandbox.CmdHandle
	dw          *diagWriter
	argv        []string
	tooLarge    *atomic.Bool  // E_TOO_LARGE seen on the client's stderr (0.6.5)
	tooLargeMsg *atomic.Value // string: the rendered E_TOO_LARGE error
	cleanup     func()

	once sync.Once
	info sandbox.ExitInfo
	err  error
}

func (e *execHandle) Pid() int    { return e.h.Pid() }
func (e *execHandle) Kill() error { return e.h.Kill() }

func (e *execHandle) Wait() (sandbox.ExitInfo, error) {
	e.once.Do(func() {
		e.info, e.err = e.h.Wait()
		e.cleanup()
		// A supervisor that died while the exec was in flight ended the whole
		// sandbox, program included: nothing "may still be running" and the
		// failure is the session's, not the program's. Only a failed run is
		// reinterpreted; a program that already finished keeps its status.
		// The exec client's stderr also carries the PROGRAM's stderr, so a text
		// match alone proves nothing: a program may print "hisn: connection
		// refused" and exit 125. Only Wakil's own probe of the session decides.
		if e.info.Code == exitHisnError && e.dw.Refused() && !e.l.dead() && e.b.sessionUnreachable(e.l) {
			e.l.refused.Store(true)
		}
		if e.l.dead() && (e.err != nil || e.info.Code == exitHisnError || e.info.Code >= 128) {
			e.info.Lost, e.info.BackendError = false, true
			e.err = e.l.deadErr()
			return
		}
		// hisn exit 125 is hisn's own error. v0.2.0 prints a "hisn: ..."
		// diagnostic for real errors but nothing for a lost exec, so 125
		// without one means the program MAY STILL BE RUNNING.
		if e.err == nil && e.info.Code == exitHisnError {
			switch {
			case e.tooLarge != nil && e.tooLarge.Load():
				// hisn 0.6.5+ E_TOO_LARGE on the CLI path: the request
				// exceeded the supervisor's line limit and was refused
				// pre-send, so the program provably never started. This is
				// a backend error with hisn's own code+message, never a
				// "may still be running" Lost.
				msg, _ := e.tooLargeMsg.Load().(string)
				if msg == "" {
					msg = "hisn: E_TOO_LARGE: exec request too large"
				}
				e.info.BackendError = true
				e.err = errors.New(msg)
			case e.dw.Seen():
				e.info.BackendError = true
			default:
				e.info.Lost = true
				e.b.recordLost(e.argv)
			}
		}
	})
	return e.info, e.err
}

// sessionUnreachable reports whether l's session is provably over. It is
// used ONLY on the Lost branch of translate (where the exit line is
// already gone): a refused connection, or `hisn ls` reporting the
// session `missing`/`stopped`/`crashed` (never transitional states such
// as `creating`/`stopping`, never unknown future words, never an
// inconclusive probe error) is death. Anything else is "not proven
// over" — the outcome stays Lost.
func (b *Backend) sessionUnreachable(l *live) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := b.output(ctx, false, "ls", "--session", l.id)
	if err == nil {
		return false
	}
	if b.proveUnreachable(ctx, l.id, out) {
		return true
	}
	return false
}

// proveUnreachable is the shared death verdict for a failed
// `ls --session` probe: the connection was refused, or `hisn ls`
// reports a provably-over state. Transitional and unknown states and
// probe errors are not death.
func (b *Backend) proveUnreachable(ctx context.Context, id, out string) bool {
	if isConnRefused(out) {
		return true
	}
	state, serr := b.sessionState(ctx, id)
	return serr == nil && isProvablyOver(state)
}

// isProvablyOver reports the session states that prove the session is
// over. Transitional states (`creating`, `stopping`) and unknown future
// state words are never "over".
func isProvablyOver(state string) bool {
	switch state {
	case "missing", "stopped", "crashed":
		return true
	}
	return false
}

// exitHisnError is hisn's reserved exit status for its own failures.
const exitHisnError = 125

func (b *Backend) recordLost(argv []string) {
	s := strings.Join(argv, " ")
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	b.lostMu.Lock()
	b.lost = append(b.lost, s)
	b.lostMu.Unlock()
}

// ---- ctl path ----

// ctlLostHandle is a failed ctl launch (ambiguous or refused): Exec succeeds
// so the failure surfaces in Wait exactly like the CLI path's, never as a
// lost start. Wait probes the session: unreachable means the program did
// not run at all (typed session death); reachable means it may still be
// running (Lost, recorded).
type ctlLostHandle struct {
	b          *Backend
	l          *live
	argv       []string
	info       sandbox.ExitInfo
	backendErr error // E_TOO_LARGE (0.6.5): the explicit ctl.Error to report
	dead       bool
	once       sync.Once
}

func (h *ctlLostHandle) Pid() int    { return 0 }
func (h *ctlLostHandle) Kill() error { return nil }

func (h *ctlLostHandle) Wait() (sandbox.ExitInfo, error) {
	h.once.Do(func() {
		switch {
		case h.backendErr != nil:
			// E_TOO_LARGE: the program never started; the backend error
			// carries hisn's code+message (e.g. "hisn exec failed:
			// E_TOO_LARGE: ...").
		case h.info.BackendError:
			// Already decided (no session): a backend error for this exec.
		case h.dead, h.b.sessionUnreachable(h.l):
			h.l.refused.Store(true)
			h.dead = true
			h.info = sandbox.ExitInfo{}
		default:
			h.b.recordLost(h.argv)
		}
	})
	if h.backendErr != nil {
		return h.info, h.backendErr
	}
	if h.dead {
		return h.info, h.l.deadErr()
	}
	return h.info, nil
}

// execCtl runs one exec through the control-socket client.
func (b *Backend) execCtl(ctx context.Context, l *live, release func(), spec sandbox.ExecSpec, cwd string, env map[string]string) (sandbox.ExecHandle, error) {
	stdio, err := ctl.NewStdio()
	if err != nil {
		release()
		return nil, fmt.Errorf("hisn exec: stdio pipes: %w", err)
	}
	// The exec connection dies with the caller's ctx AND with the session
	// epoch (bindCtx): a session replacement tears it down; hisn then TERMs
	// (then KILLs after 5 s) whatever remains of the program.
	callerCtx := ctx
	ctx, done := bindCtx(ctx, l)
	ec, res, err := l.ctl().StartExec(ctx, spec.Argv, cwd, env, stdio)
	if err != nil {
		done()
		release()
		if errors.Is(err, ctl.ErrAmbiguousLaunch) {
			// The conn dropped before acceptance: the program may have
			// started. A HANDLE, not an error — Wait probes the session
			// (an unreachable session is DEAD, not lost: the program did
			// not survive the sandbox) and otherwise reports Lost,
			// mirroring the CLI path. Never retried.
			return &ctlLostHandle{b: b, l: l, argv: spec.Argv, info: sandbox.ExitInfo{Code: exitHisnError, Lost: true}}, nil
		}
		if errors.Is(err, ctl.ErrSessionDead) {
			// The socket refused: the program did NOT run. A HANDLE — Wait
			// reports the typed session death, mirroring the CLI path
			// (diagWriter + probe), so the failing call and the recorded
			// death behave identically.
			l.refused.Store(true)
			return &ctlLostHandle{b: b, l: l, dead: true}, nil
		}
		if errors.Is(err, ctl.ErrNoSession) {
			// No session at all: hisn's own diagnostic is "no such session".
			// A backend error for this exec (the program did not run), not a
			// session-death claim — the session may never have been ours.
			return &ctlLostHandle{b: b, l: l, info: sandbox.ExitInfo{Code: exitHisnError, BackendError: true}}, nil
		}
		var cerr *ctl.Error
		if errors.As(err, &cerr) && cerr.IsTooLarge() {
			// hisn 0.6.5+ E_TOO_LARGE on the ctl path: the exec request
			// exceeded the supervisor's line limit and was refused pre-send
			// as an explicit error reply (before 0.6.5 the connection simply
			// dropped, surfacing as an ambiguous launch). The program
			// provably never started: a backend-error HANDLE, mirroring the
			// CLI path's BackendError, carrying hisn's code+message.
			return &ctlLostHandle{b: b, l: l, info: sandbox.ExitInfo{Code: exitHisnError, BackendError: true}, backendErr: cerr}, nil
		}
		return nil, fmt.Errorf("hisn exec: %w", err)
	}
	_ = res
	eh := &ctlExecHandle{b: b, l: l, ec: ec, argv: spec.Argv, done: done, release: release, callerCtx: callerCtx}
	eh.startCopiers(spec)
	eh.watchCancel(ctx)
	return eh, nil
}

// ctlExecHandle post-processes the ctl exec into a sandbox.ExitInfo.
type ctlExecHandle struct {
	b       *Backend
	l       *live
	ec      *ctl.ExecConn
	argv    []string
	done    func()
	release func()

	once sync.Once
	info sandbox.ExitInfo
	err  error
	wg   sync.WaitGroup
	out  copyGate // serialises the stdout/stderr copiers; tracks their progress

	// callerCtx is the CALLER's context (not the session-bound one, which
	// finish cancels): the drain after the exit never outlives it.
	callerCtx context.Context

	cancelOnce sync.Once
	cancelErr  error
}

// watchCancel ties the accepted exec to ctx (the caller's context AND the
// session instance, see bindCtx): when ctx ends before the program does, the
// exec is stopped through the SAME TERM → grace → KILL sequence Kill uses, so
// a cancelled tool call never leaves the program running or Wait hanging. If
// the sequence cannot obtain the exit line, the exec connection is closed (hisn
// then cancels on its own) and the status latches as lost. The watcher ends
// with the exec.
func (e *ctlExecHandle) watchCancel(ctx context.Context) {
	go func() {
		select {
		case <-e.ec.ExitDone():
			return
		case <-ctx.Done():
		}
		select {
		case <-e.ec.ExitDone(): // finished first; ctx ended only because Wait cleaned up
			return
		default:
		}
		if err := e.cancel(); err != nil {
			e.ec.Close() // last resort: lets Wait return (lost) instead of hanging
		}
	}()
}

// startCopiers wires spec.Stdin → InW and OutR/ErrR → spec.Stdout/Stderr.
func (e *ctlExecHandle) startCopiers(spec sandbox.ExecSpec) {
	s := e.ec.Stdio()
	if spec.Stdin != nil {
		e.wg.Add(1)
		go func() {
			defer e.wg.Done()
			_, _ = io.Copy(s.InW, spec.Stdin)
			_ = s.InW.Close() // program's stdin EOF
		}()
	} else {
		_ = s.InW.Close()
	}
	var out io.Writer = io.Discard
	if spec.Stdout != nil {
		out = spec.Stdout
	}
	// A nil Stderr discards stderr: the ctl mode passes two distinct fds and
	// cannot merge them itself (BackendExecutor passes the SAME writer for both).
	var errw io.Writer = io.Discard
	if spec.Stderr != nil {
		errw = spec.Stderr
	}
	// Both copiers write through ONE gate: the caller's writer is routinely the
	// same buffer for both streams, and an unsynchronised bytes.Buffer corrupts
	// itself (an idle stderr copier's ReadFrom rewinds the length over what the
	// stdout copier appended — output, and the exit marker at its end, vanish).
	ow, ew := e.out.wrap(out), e.out.wrap(errw)
	e.wg.Add(2)
	go func() { defer e.wg.Done(); _, _ = io.Copy(ow, s.OutR) }()
	go func() { defer e.wg.Done(); _, _ = io.Copy(ew, s.ErrR) }()
}

// Bounds of the drain after the program exited. The exit status is reported
// only once both pipes reached EOF, so no output the program wrote is lost to
// a copier that is still catching up. The wait ends early only when a stray
// child that inherited the pipes holds them open: no progress for drainIdle,
// drainMax in total, or the caller's own context (the tool call's timeout or
// cancellation) — whichever comes first.
const (
	drainIdle = 2 * time.Second
	drainMax  = 30 * time.Second
)

// copyGate serialises writes of several copiers to caller-supplied writers and
// records the last time any of them made progress. Progress is wall-clock
// time (drives the drain loop only): the liveness watchdog uses monotonic
// elapsed time instead, so an NTP/VM-resume jump can never fire a probe.
// The liveness watchdog reads the same `last` value (converted to elapsed
// time) to skip probing while output flows.
type copyGate struct {
	mu   sync.Mutex
	last atomic.Int64 // unix nanos of the last write start/end
}

func (g *copyGate) wrap(w io.Writer) io.Writer { return &gatedWriter{g: g, w: w} }

type gatedWriter struct {
	g *copyGate
	w io.Writer
}

func (gw *gatedWriter) Write(p []byte) (int, error) {
	gw.g.last.Store(time.Now().UnixNano())
	gw.g.mu.Lock()
	n, err := gw.w.Write(p)
	gw.g.mu.Unlock()
	gw.g.last.Store(time.Now().UnixNano())
	return n, err
}

// drain waits until every copier has reached EOF, bounded as described at
// drainIdle. A large or slowly consumed output is never cut while it makes
// progress (up to drainMax).
func (g *copyGate) drain(wg *sync.WaitGroup, ctx context.Context) {
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	start := time.Now()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}
	for {
		select {
		case <-done:
			return
		case <-ctxDone:
			return
		case <-tick.C:
			if time.Since(start) > drainMax {
				return
			}
			since := start
			if l := time.Unix(0, g.last.Load()); l.After(since) {
				since = l
			}
			if time.Since(since) > drainIdle {
				return
			}
		}
	}
}

func (e *ctlExecHandle) Pid() int    { return e.ec.Pid() }
func (e *ctlExecHandle) Kill() error { return e.cancel() }

// cancel TERMs then KILLs the exec via exec_id, each on its own fresh signal
// connection (hisn does not read the exec connection after the request
// line). The exec connection stays open until the exit line arrives or the
// bounded post-KILL wait (10 s) expires — closing it earlier LOSES the exit
// status. Closing the exec connection is the LAST RESORT (close = hisn
// TERMs then KILLs after 5 s on its own), not part of the normal sequence.
// A signal error is never swallowed: it propagates, carrying hisn's answer.
func (e *ctlExecHandle) cancel() error {
	// Kill and the ctx watcher may both ask: run the sequence once, share the
	// outcome.
	e.cancelOnce.Do(func() { e.cancelErr = e.cancelSeq() })
	return e.cancelErr
}

func (e *ctlExecHandle) cancelSeq() error {
	// Cleanup budget per step: independent of the cancelled caller's deadline.
	sctx, scancel := context.WithTimeout(context.Background(), e.b.stopWait)
	terr := e.ec.Signal(sctx, "TERM")
	scancel()
	if terr == nil {
		wctx, wcancel := context.WithTimeout(context.Background(), 5*time.Second)
		ep, _ := e.ec.WaitExit(wctx)
		wcancel()
		if ep != nil {
			return nil // TERMed in time: the exit line arrived
		}
	}
	// TERM failed or was ignored (trap): KILL on a fresh conn. A failed TERM
	// does not preclude a KILL — different connection, same exec_id.
	kctx, kcancel := context.WithTimeout(context.Background(), e.b.stopWait)
	kerr := e.ec.Signal(kctx, "KILL")
	kcancel()
	if kerr != nil {
		// Last resort: close the exec conn — hisn TERMs then KILLs after 5 s
		// on its own — and keep waiting for the exit line.
		e.ec.Close()
		wctx, wcancel := context.WithTimeout(context.Background(), 10*time.Second)
		ep, _ := e.ec.WaitExit(wctx)
		wcancel()
		if ep != nil {
			return nil
		}
		return fmt.Errorf("hisn exec kill: %s did not exit after KILL (TERM: %w; KILL: %w)",
			strings.Join(e.argv, " "), terr, kerr)
	}
	// KILL accepted: the exit line must follow within the bounded wait.
	wctx, wcancel := context.WithTimeout(context.Background(), 10*time.Second)
	ep, _ := e.ec.WaitExit(wctx)
	wcancel()
	if ep != nil {
		return nil
	}
	return fmt.Errorf("hisn exec kill: %s did not exit after KILL (hisn accepted TERM=%v, KILL=%v, but no exit line arrived)",
		strings.Join(e.argv, " "), terr == nil, kerr == nil)
}

func (e *ctlExecHandle) Wait() (sandbox.ExitInfo, error) {
	e.once.Do(func() {
		stop := e.watchLiveness()
		ep, werr := e.ec.WaitExit(context.Background())
		stop()
		e.info, e.err = e.translate(ep, werr)
		e.finish()
	})
	return e.info, e.err
}

// watchLiveness is the liveness probe for Wait. It returns a stop func
// that ends the watchdog when the exit latch arrives; Wait joins the
// watchdog goroutine (stop waits for it to exit) before finish() runs, so
// no probe, signal or close can race the drain.
//
// WaitExit itself must stay on context.Background(): the exec's life is
// governed by the program (ctl.StartExec clears the socket deadline
// after acceptance for exactly this reason), and a caller cancellation
// must produce the REAL TERM/KILL status through watchCancel's bounded
// sequence — if Wait returned early on callerCtx, finish() would close
// the connection before the exit line arrived and the status would be
// lost.
//
// The watchdog never signals and never inspects stdin, the pid, or output
// activity: silence is not a wedge signal (an idle LSP server, a quiet
// build, `sleep 150`, `go test` on one package all run silent). After one
// no-output/no-exit interval the only verdict acted on is hisn's own
// live view: a fresh-conn `sessioninfo` probe (hisn 0.6.7
// supervisor.rs:2415, `session_info`, which lists every exec of
// `exec_table` — plain and detached, via `exec_info_json`
// supervisor.rs:459, keyed by `exec_id`) on `ctl.Client.LiveExecs`.
// `execstatus` is detached-only (supervisor.rs:2151 checks
// `self.detached` then the state file) and always answers E_NOT_FOUND
// for a ctl exec, so it is never used here. Probe verdicts:
//
//   - exec_id listed: the exec is alive; keep waiting, no limit.
//   - exec_id absent AND ExitDone still open after a bounded re-check:
//     hisn no longer registers the exec as live — give up the wait by
//     closing only the exec connection (CloseConn, never Close: the
//     kept stdio ends stay open for the drain). Hisn cancels a still
//     running program on conn close (TERM, then KILL after 5 s), but at
//     this point hisn's own table says the exec is not live, so no live
//     process can be signalled this way. The outcome is the Lost latch
//     from translate, probed against the session as before.
//   - dial fails with a session-dead/no-session error (ErrSessionDead /
//     ErrNoSession): the session is gone; close the same way.
//   - any other error or timeout: unknown, never death. Log (mutex-held
//     diag) and retry on the next interval. Persistent unknowns are a
//     documented residual risk, not an escalation: they are no worse
//     than today's forever-wait, and they can never kill a live exec.
//
// A probe that hangs is bounded with a 10 s deadline (liveProbeCap,
// per-probe, not a cumulative one). The probe runs under a watchdog
// context that stop() cancels, so a slow probe never stalls Wait past
// the in-flight probe.
func (e *ctlExecHandle) watchLiveness() func() {
	done := make(chan struct{})
	joined := make(chan struct{})
	wctx, wcancel := context.WithCancel(context.Background())
	// The no-output interval; a zero or negative budget (a Backend built by
	// struct literal, a test that never set it) must never trip the probe
	// on the first tick.
	idle := e.b.waitIdle
	if idle <= 0 {
		idle = waitIdleCap
	}
	go func() {
		start := time.Now()
		nextProbe := start.Add(idle)
		tick := time.NewTicker(25 * time.Millisecond)
		defer tick.Stop()
		defer close(joined)
		for {
			select {
			case <-e.ec.ExitDone(): // latched: the watchdog is done
				return
			case <-done:
				return
			case <-tick.C:
				if time.Now().Before(nextProbe) {
					continue
				}
				// The probe waits for one output-free, exit-free idle
				// interval. A productive exec (output in the last
				// interval) restarts the interval without probing:
				// proactive probing of a live productive exec would
				// (a) hammer the supervisor for no reason and (b) spam
				// the diag log one line per interval per exec.
				if gate := &e.out; time.Since(time.Unix(0, gate.last.Load())) < idle {
					nextProbe = time.Now().Add(idle)
					continue
				}
				// One probe per idle interval, never every tick: a probe
				// storm would hammer the supervisor and allocate a reply
				// buffer per tick.
				nextProbe = time.Now().Add(idle)
				alive, unknown, reason := e.livenessProbe(wctx)
				if alive {
					// Positive probe evidence for real-hisn proof tests
					// (TestIntegrationSilentExecLiveness): the probe
					// found the exec live. diagf serializes the write;
					// the name is stable so the test can count it.
					diagf("hisn: exec %s idle probe alive; keeping the wait\n",
						strings.Join(e.argv, " "))
					continue
				}
				if unknown {
					diagf("hisn: exec %s idle probe unknown (%s); keeping the wait\n",
						strings.Join(e.argv, " "), reason)
					continue
				}
				// Liveness failure: the exec is gone from hisn's live
				// view (or the session is gone). Re-check the latch
				// first: the exit may have arrived during the probe,
				// and racing it would close the connection under
				// buffered output and turn a real status into Lost.
				select {
				case <-e.ec.ExitDone():
					return
				default:
				}
				if !e.lostInProbe() {
					continue // the latch arrived during the re-check
				}
				diagf("hisn: exec %s is no longer registered as live (lost); giving up the wait (%s)\n",
					strings.Join(e.argv, " "), reason)
				e.ec.CloseConn()
				return
			}
		}
	}()
	return func() {
		close(done)
		wcancel()
		<-joined
	}
}

// liveProbeCap bounds one liveness probe; a probe that fails or times out
// counts as unknown, never death (retry on the next interval).
const liveProbeCap = 10 * time.Second

// exitGrace is the bounded wait after a liveness failure: do_exec_common
// in hisn removes the exec from exec_table, then writes the exit line, so
// an exec can be absent from sessioninfo while its exit line is still in
// flight. Give that line a moment before giving up the wait.
const exitGrace = 2 * time.Second

// livenessProbe asks hisn whether the exec is alive. (alive, unknown):
// (true, *) is alive (identify its source in the reason: listed, exit
// already latched, or exit arrived in the grace — all three keep the
// wait rather than close the connection); (false, true) is a probe
// failure/timeout (never death); (false, false) is proof the exec is
// not live — absent from the live view after a bounded re-check of
// ExitDone, or the session is gone.
// reason names the verdict for the diagnostic.
func (e *ctlExecHandle) livenessProbe(ctx context.Context) (bool, bool, string) {
	probeCtx, cancel := context.WithTimeout(ctx, liveProbeCap)
	defer cancel()
	ids, err := e.l.ctl().LiveExecs(probeCtx)
	if err != nil {
		if errors.Is(err, ctl.ErrSessionDead) || errors.Is(err, ctl.ErrNoSession) {
			// A refused/missing control socket is the session's death
			// — but only when the exec connection itself is not open:
			// an open exec connection proves a supervisor still holds
			// it (deadErr names this case: "is running but its control
			// socket refuses connections"). With an open conn the
			// refusal is unknown, never death.
			select {
			case <-e.ec.ExitDone():
			default:
				return false, true, "control socket refused with exec conn open: " + err.Error()
			}
			return false, false, "session gone: " + err.Error()
		}
		// Dial/transport errors and *ctl.Error (E_INTERNAL,
		// E_UNSUPPORTED, ...) are not proof of death.
		return false, true, "probe failure: " + err.Error()
	}
	for _, id := range ids {
		if id == e.ec.ExecID() {
			return true, false, ""
		}
	}
	// Absent from the live view. Re-check ExitDone with the exit grace:
	// during a normal exit the table entry is removed just before the
	// exit line, so this avoids reporting a real status as Lost.
	//
	// Exit-arrived-in-grace is NOT an alive verdict: it means the exit
	// had already been written for the probe's own session, so the
	// watchdog still holds the connection while the exec is gone from
	// the live view. The caller waits for the latch (the dispatcher
	// finish path) and never calls CloseConn from this branch.
	select {
	case <-e.ec.ExitDone():
		diagf("hisn: exec %s idle probe absent but exit already latched; keeping the wait for the latch\n",
			strings.Join(e.argv, " "))
		return true, false, "exit already latched"
	default:
	}
	gctx, gcancel := context.WithTimeout(ctx, exitGrace)
	defer gcancel()
	ep, _ := e.ec.WaitExit(gctx)
	if ep != nil {
		diagf("hisn: exec %s idle probe absent but exit arrived in grace; keeping the wait\n",
			strings.Join(e.argv, " "))
		return true, false, "exit arrived in grace"
	}
	return false, false, "exec_id not in sessioninfo execs"
}

// lostInProbe reports whether the exec is still without an exit line after
// a liveness failure (the exit may have arrived during the probe).
func (e *ctlExecHandle) lostInProbe() bool {
	select {
	case <-e.ec.ExitDone():
		return false
	default:
		return true
	}
}

func (e *ctlExecHandle) finish() {
	// Close only the connection: closing a kept read end would DISCARD output
	// still buffered in its pipe (the exit line routinely arrives before the
	// copiers have read the last of it).
	e.ec.CloseConn()
	e.done()
	e.release()
	e.out.drain(&e.wg, e.callerCtx)
	e.ec.Close()
}

// translate maps the exit payload into the ExitInfo contract.
func (e *ctlExecHandle) translate(ep *ctl.ExitPayload, werr error) (sandbox.ExitInfo, error) {
	if werr != nil { // WaitExit never errors with Background ctx; defensive
		e.info = sandbox.ExitInfo{Code: exitHisnError, BackendError: true}
		return e.info, nil
	}
	if ep == nil || ep.Lost {
		// The status is unknown: the conn dropped without an exit line. The
		// program MAY still be running — but first check whether the whole
		// session died (supervisor exit races the EOF by microseconds): a
		// program of a dead sandbox is over, not "lost". Only Wakil's own
		// probe decides, never the EOF alone.
		if e.l.dead() || e.b.sessionUnreachable(e.l) {
			e.l.refused.Store(true)
			e.info = sandbox.ExitInfo{}
			return e.info, e.l.deadErr()
		}
		e.info = sandbox.ExitInfo{Code: exitHisnError, Lost: true}
		e.b.recordLost(e.argv)
		return e.info, nil
	}
	if ep.Code != nil {
		return sandbox.ExitInfo{Code: *ep.Code}, nil
	}
	if ep.Signal != nil {
		if n := signalNumber(*ep.Signal); n > 0 {
			return sandbox.ExitInfo{Code: 128 + n}, nil
		}
	}
	e.info = sandbox.ExitInfo{Code: exitHisnError, Lost: true}
	e.b.recordLost(e.argv)
	return e.info, nil
}

func signalNumber(name string) int {
	switch strings.ToUpper(name) {
	case "TERM":
		return 15
	case "KILL":
		return 9
	case "INT":
		return 2
	case "HUP":
		return 1
	}
	return 0
}
