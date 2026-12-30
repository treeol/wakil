package agent

// Detached-exec start paths (hisn backend, hisn_detached_exec on). The
// legacy StartBackground path runs when the executor does not offer
// exec.DetachedExecer (docker, hisn with the flag off, or hisn below the
// capability gate) — byte-for-byte the v0.8.13 behaviour.
//
// The `starting` record is persisted BEFORE the CLI call: a crash after
// the reply but before the id lands reports `lost` with the command and
// a "may have started" note, never a silent drop. There is no journal
// scan at start and no argv matching anywhere.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/treeol/wakil/internal/exec"
	"github.com/treeol/wakil/internal/safe"
	"github.com/treeol/wakil/internal/sandbox"
)

// ensureDetachedSession starts the sandbox session for the bound chat when
// the executor offers it, before the first detached call that needs a
// session (the journal cursor). After a Wakil restart the backend has no
// active session: without this the cursor read fails with "no active
// session" and nothing ever starts one, so every later shell command fails
// the same way (0.8.19, docs/plans/session-resume-sandbox.md RC1). The hook
// is optional: executors without it (docker, the legacy route, fakes) behave
// as before.
func ensureDetachedSession(ctx context.Context, de exec.DetachedExecer) error {
	es, ok := de.(exec.SessionEnsurer)
	if !ok {
		return nil
	}
	return es.EnsureSession(ctx)
}

// runDetachedShellWithDeadline is the detached counterpart of
// runShellWithDeadline: the sandbox session is ensured first, then the
// journal cursor (before the exec starts), a `starting` record persisted via
// the serialized SaveSession, then the detached start. The wait then follows
// the same shape as the legacy path (deadline, then detached at the
// deadline).
func (a *App) runDetachedShellWithDeadline(ctx context.Context, de exec.DetachedExecer, userCmd, rawCommand string, readAction bool, bgID string, n int) string {
	if err := ensureDetachedSession(ctx, de); err != nil {
		return "ERROR: sandbox session could not be started (" + err.Error() + ")"
	}
	// Cursor BEFORE the exec starts, so it is at or before the exec's
	// own journal records.
	cursor, err := de.DetachedJournalCursor(ctx)
	if err != nil {
		return "ERROR: detached start unavailable (" + err.Error() + ")"
	}
	// Persist the starting record (no exec id yet) before the CLI call.
	rec := &DetachedExecRecord{
		ID:         bgID,
		Generation: a.Exec.Generation(),
		Command:    rawCommand,
		Label:      "auto-bg",
		StartedAt:  time.Now(),
		Cursor:     cursor,
		State:      "starting",
		OriginChat: a.chatID(),
		SessionID:  detachedSessionID(de),
	}
	a.bgMu.Lock()
	a.upsertDetachedLocked(rec)
	a.bgMu.Unlock()
	a.SaveSession()

	argv := exec.DetachedArgv(userCmd)
	execID, incarnation, err := de.DetachedStart(ctx, argv)
	if err != nil {
		// Ambiguous start (hisn may have accepted): NEVER fall back to a
		// sync re-run — that would execute the command twice. Mark the
		// record lost with the command named.
		a.bgMu.Lock()
		rec.State = "lost"
		a.bgMu.Unlock()
		a.SaveSession()
		return "ERROR: detached start failed — the command may be running: " + err.Error()
	}
	// The reply's exec id + incarnation is the only identity.
	a.bgMu.Lock()
	rec.ExecID = execID
	rec.Incarnation = incarnation
	rec.State = "running"
	a.upsertDetachedLocked(rec)
	a.bgMu.Unlock()
	a.SaveSession()

	done := make(chan struct{})
	entry := &bgEntry{
		id:           bgID,
		label:        "auto-bg",
		startedAt:    time.Now(),
		generation:   a.Exec.Generation(),
		readOnly:     readAction,
		cmdDigest:    Truncate(rawCommand, 80),
		done:         done,
		toolName:     "run_shell",
		originChatID: a.chatID(),
		detachedExec: rec,
	}
	entry.detachedState = "running"
	entry.detachedCursor = cursor
	a.bgMu.Lock()
	entry.sessionGen = a.bgSessionGen
	a.bgProcs[bgID] = entry
	a.bgMu.Unlock()

	// Reaper: drive the journal wait to the bound exit.
	a.startDetachedReaper(de, entry, done, startedAt(entry))

	// Wait for completion or the deadline (same shape as the legacy path).
	// A non-positive deadline means always blocking: do not arm a zero/negative
	// timer that would immediately auto-background a synchronous shell call.
	deadline := a.shellDetachDuration()
	var timerCh <-chan time.Time
	if deadline > 0 {
		timer := time.NewTimer(deadline)
		defer timer.Stop()
		timerCh = timer.C
	}
	select {
	case <-done:
		// Finished inside the deadline: read the bounded tail inline.
		out, exitCode, runErr := a.readDetachedTail(entry)
		a.bgMu.Lock()
		delete(a.bgProcs, bgID)
		a.dropFinishedLocked(bgID)
		a.bgMu.Unlock()
		if runErr != nil {
			return formatResult(out, runErr)
		}
		if exitCode != 0 {
			return formatResult(out, fmt.Errorf("exit status %d", exitCode))
		}
		return formatResult(out, nil)
	case <-timerCh:
		// Deadline: leave it registered, arm the push notification
		// (the reaper publishes exactly once, same as the legacy path).
		regOp, _ := a.registerAsyncOp("run_shell", Truncate(rawCommand, 60))
		notifySelf := false
		var notifyEntry *bgEntry
		var detachEntry *bgEntry
		a.bgMu.Lock()
		e := a.bgProcs[bgID]
		if e == nil {
			e = a.finishedBgLocked(bgID)
		}
		if e != nil {
			e.detached = true
			e.notifyOnExit = true
			if regOp != nil {
				e.asyncOp = regOp
			}
			detachEntry = e
			select {
			case <-done:
				if !e.notified {
					e.notified = true
					notifySelf = true
					notifyEntry = e
				}
			default:
			}
		}
		a.bgMu.Unlock()
		if detachEntry == nil && regOp != nil {
			a.cancelBgAsyncOp(regOp, bgID, "entry gone before detach")
		}
		if regOp != nil && !notifySelf && detachEntry != nil {
			a.armShellWatchdog(regOp, a.bgShellTimeout())
		}
		if notifySelf {
			// The reaper already exited before we armed notifyOnExit:
			// announce Start, publish completion, and announce Done here so
			// no tab is left running forever.
			a.announceShellStart(bgID, notifyEntry)
			a.bgMu.RLock()
			detachedErr := notifyEntry.detachedErr
			exitCode := notifyEntry.detachedExitCode
			exitKnown := notifyEntry.detachedExitKnown
			a.bgMu.RUnlock()
			var statusLine, tail string
			if detachedErr != nil {
				statusLine = "detached exec lost (" + detachedErr.Error() + ")"
			} else {
				statusLine = exec.ExitStatusLine(exitCode, exitKnown)
				_, tail = a.readDetachedTailPreview(notifyEntry)
			}
			if regOp != nil {
				a.publishBgCompletion(regOp, bgID, notifyEntry, statusLine, tail)
				a.announceShellDone(bgID, notifyEntry, statusLine+"\n"+tail, "")
			} else {
				a.notifyDetachedShellExitDetached(bgID, notifyEntry)
				a.announceShellDone(bgID, notifyEntry, statusLine+"\n"+tail, "")
			}
			return fmt.Sprintf("command %s (\"%s\") %s — last output:\n%s\ncompletion notice queued", bgID, notifyEntry.cmdDigest, statusLine, tail)
		}
		if detachEntry == nil {
			return fmt.Sprintf("entry %s no longer tracked — process status and output availability are unknown", bgID)
		}
		a.announceShellStart(bgID, detachEntry)
		// Seed the newly created bgN tab with any output emitted during
		// the pre-deadline synchronous window.
		a.emitLiveJobTailSnapshot(bgID, detachEntry)
		return fmt.Sprintf("id: %s\nlabel: auto-bg\nstarted: detached exec (exec_id: %s)\nThe command is still running. You will be notified when it finishes; use read_process_log(%s) to poll.",
			bgID, execID, bgID)
	}
}

func startedAt(e *bgEntry) time.Time { return e.startedAt }

// detachedSessionID returns the ambient session id for a record, so a
// resumed or rotated session never acts on another session's exec
// (Mashūra F4). "" when the executor offers none (fake, tests).
func detachedSessionID(de exec.DetachedExecer) string {
	if s, ok := de.(interface{ DetachedSessionID() string }); ok {
		return s.DetachedSessionID()
	}
	return ""
}

// startDetachedBackground is the run_background detached path.
func (a *App) startDetachedBackground(ctx context.Context, de exec.DetachedExecer, command, label string, notifyOnExit bool, bgID string) string {
	if err := ensureDetachedSession(ctx, de); err != nil {
		return "ERROR: sandbox session could not be started (" + err.Error() + ")"
	}
	cursor, err := de.DetachedJournalCursor(ctx)
	if err != nil {
		return "ERROR: detached start unavailable (" + err.Error() + ")"
	}
	rec := &DetachedExecRecord{
		ID:         bgID,
		Generation: a.Exec.Generation(),
		Command:    command,
		Label:      label,
		Notify:     notifyOnExit,
		StartedAt:  time.Now(),
		Cursor:     cursor,
		State:      "starting",
		OriginChat: a.chatID(),
		SessionID:  detachedSessionID(de),
	}
	a.bgMu.Lock()
	a.upsertDetachedLocked(rec)
	a.bgMu.Unlock()
	a.SaveSession()

	userCmd := exec.UserCommand(ctx, a.Exec, command)
	execID, incarnation, err := de.DetachedStart(ctx, exec.DetachedArgv(userCmd))
	if err != nil {
		a.bgMu.Lock()
		rec.State = "lost"
		a.bgMu.Unlock()
		a.SaveSession()
		return "ERROR: detached start failed — the command may be running: " + err.Error()
	}
	a.bgMu.Lock()
	rec.ExecID = execID
	rec.Incarnation = incarnation
	rec.State = "running"
	a.upsertDetachedLocked(rec)
	a.bgMu.Unlock()
	a.SaveSession()

	done := make(chan struct{})
	entry := &bgEntry{
		id:           bgID,
		label:        label,
		startedAt:    time.Now(),
		generation:   a.Exec.Generation(),
		done:         done,
		toolName:     "run_background",
		cmdDigest:    Truncate(command, 80),
		originChatID: a.chatID(),
		notifyOnExit: notifyOnExit,
		detachedExec: rec,
	}
	entry.detachedState = "running"
	entry.detachedCursor = cursor

	// notify_on_exit registers an async op BEFORE the reaper starts
	// (same race guard as the legacy path).
	if notifyOnExit {
		op, reason := a.registerAsyncOp("run_background", Truncate(command, 60))
		if reason == "full" {
			entry.notifyOnExit = false
		} else if reason == "stopping" {
			return "ERROR: session is shutting down — cannot start background process"
		} else {
			entry.asyncOp = op
			a.armShellWatchdog(op, a.bgShellTimeout())
		}
	}
	a.bgMu.Lock()
	entry.sessionGen = a.bgSessionGen
	a.bgProcs[bgID] = entry
	a.bgMu.Unlock()
	a.announceShellStart(bgID, entry)

	a.startDetachedReaper(de, entry, done, entry.startedAt)

	if notifyOnExit && entry.notifyOnExit {
		return fmt.Sprintf("id: %s\nexec_id: %s\nlabel: %s\nnotify: enabled — you will be notified when it finishes; use read_process_log(%s) to poll, kill_process(%s) to stop", bgID, execID, label, bgID, bgID)
	}
	return fmt.Sprintf("id: %s\nexec_id: %s\nlabel: %s", bgID, execID, label)
}

// startDetachedReaper drives the journal wait to the bound exit, then
// publishes exactly through the same paths as the legacy reaper (async
// op / inbox notice / tab Done), and marks the record terminal.
// The wait context is a per-exec child of the executor's session epoch
// (when the executor offers one): session teardown (Close / Reset /
// BindChat) cancels it, and the reaper then marks the record `lost` in
// its final SaveSession — every exec reaches exactly one terminal
// state (finished | signalled | lost) and that state is persisted, so
// no exec is ever lost silently.
func (a *App) startDetachedReaper(de exec.DetachedExecer, entry *bgEntry, done chan struct{}, startedAt time.Time) {
	rec := entry.detachedExec
	bgID := entry.id
	safe.Go("detached-reaper", func() {
		bgCtx := context.Background()
		if ec, ok := de.(interface{ EpochContext() context.Context }); ok {
			if epoch := ec.EpochContext(); epoch != nil {
				var cancel context.CancelFunc
				bgCtx, cancel = context.WithCancel(epoch)
				defer cancel()
			}
		}
		reaperStart := startedAt
		if reaperStart.IsZero() {
			reaperStart = time.Now()
		}
		const reaperMaxPoll = 24 * time.Hour
		exitCode, signName, reqID, err := a.detachedWaitLoop(de, entry, bgCtx, reaperStart, reaperMaxPoll)
		a.bgMu.Lock()
		if err != nil {
			entry.detachedErr = err
		} else {
			entry.detachedExitCode = exitCode
			entry.detachedExitKnown = true
		}
		a.bgMu.Unlock()
		close(done)
		var statusLine, tail string
		if err != nil {
			statusLine = "detached exec lost (" + err.Error() + ")"
			tail = ""
		} else {
			statusLine = exec.ExitStatusLine(exitCode, true)
			_, tail = a.readDetachedTailPreview(entry)
		}
		if reqID != "" {
			a.bgMu.Lock()
			rec.ReqID = reqID
			a.bgMu.Unlock()
		}

		// Terminal record mark (exactly once) + durable save.
		state := "finished"
		if err != nil {
			state = "lost"
		} else if signName != "" {
			state = "signalled"
		}
		a.markTerminal(bgID, state)
		a.SaveSession()

		// Notify exactly once (same gates as the legacy reaper).
		a.bgMu.Lock()
		notify := entry.notifyOnExit && !entry.notified
		if notify {
			entry.notified = true
		}
		tabStarted := entry.tabStarted
		op := entry.asyncOp
		a.bgMu.Unlock()
		if notify {
			if op != nil {
				a.publishBgCompletion(op, bgID, entry, statusLine, tail)
				a.announceShellDone(bgID, entry, statusLine+"\n"+tail, "")
			} else {
				a.notifyDetachedShellExit(bgID, entry)
			}
		} else if tabStarted {
			a.announceShellDone(bgID, entry, statusLine+"\n"+tail, "")
		}
		a.bgMu.Lock()
		a.finishBgLocked(entry)
		a.bgMu.Unlock()
		a.trimBgFinished()
	})
}

// detachedWaitLoop runs the journal wait: exit 6 → probe exec-status and
// re-loop; exit 7 → session-ended (terminal); exit 4 → gap error naming
// the cursor; exit 3 (reset) → re-base unconditionally from journal
// --info and probe exec-status. Returns (exitCode, signName, reqID, nil)
// on the bound exit, or an error for lost. Every slice is a bounded 30s
// `--wait <secs>` — a dead session is detected within one slice plus
// one recheck probe, never by an unbounded wait.
func (a *App) detachedWaitLoop(de exec.DetachedExecer, entry *bgEntry, ctx context.Context, start time.Time, bound time.Duration) (int, string, string, error) {
	rec := entry.detachedExec
	cursor := entry.detachedCursor
	// resetStreak counts consecutive exit-3 resets with no probe outcome;
	// beyond a cap the loop stops rather than spin (B2 fix: the old code
	// re-issued the same --after-wseq as fast as it could fork).
	resetStreak := 0
	gapStreak := 0
	// backoff is the no-progress backoff (Block 4): a wait returning in
	// <1s with no matching record and no cursor advance doubles it, up
	// to 30s, reset on progress. The 250ms gate below throttles every
	// CLI re-spawn regardless of branch.
	backoff := time.Second
	lastIter := a.detachedNow()
	pollMode := false
	for {
		if a.detachedNow().Sub(start) >= bound {
			return 0, "", "", fmt.Errorf("reaper abandoned after 24h")
		}
		// Minimum-interval gate (Block 4): every iteration that re-spawns
		// the CLI passes here, so no branch can tight-loop. Poll mode
		// (degraded after a streak cap) skips the journal wait.
		if iterStart := a.detachedNow(); !iterStart.Before(lastIter.Add(250 * time.Millisecond)) {
			// eligible; fall through
		} else {
			if err := a.detachedSleep(ctx, lastIter.Add(250*time.Millisecond).Sub(iterStart)); err != nil {
				return 0, "", "", fmt.Errorf("wait cancelled")
			}
		}
		lastIter = a.detachedNow()
		if pollMode {
			code, running, serr := a.detachedProbeStatus(ctx, de, rec)
			if serr == nil && !running {
				return code, "", "", nil
			}
			if serr != nil && isTerminalProbeReason(serr) {
				return 0, "", "", serr
			}
			// Still running (or transient probe error): poll again
			// next iteration through the gate. Bounded by the 24h bound.
			if err := a.detachedSleep(ctx, backoff); err != nil {
				return 0, "", "", fmt.Errorf("wait cancelled")
			}
			if backoff < 30*time.Second {
				backoff *= 2
				if backoff > 30*time.Second {
					backoff = 30 * time.Second
				}
			}
			continue
		}
		// Mashūra B1: the advanced cursor comes back through the wait.
		exitCode, newCursor, err := de.DetachedWait(ctx, rec.ExecID, rec.Incarnation, cursor, 30)
		if err == nil {
			// Bound exit.
			a.bgMu.Lock()
			entry.detachedCursor = newCursor
			entry.detachedReqID = rec.ReqID // learned at bind time in hisn
			a.bgMu.Unlock()
			// A late exec-signal during drain is recorded in the journal
			// cause; the wait binds the exit regardless. The journal
			// wait reports signalled exits as 128+signal so a plain
			// exit code never fabricates success.
			sign := ""
			if entry.detachedSignalled {
				sign = "signalled"
			}
			return exitCode, sign, rec.ReqID, nil
		}
		if err != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return 0, "", "", fmt.Errorf("wait cancelled")
		}
		if isTerminalProbeReason(err) {
			// Terminal probe-class error (E_NOT_FOUND / incarnation):
			// lost once, never retried silently (Block 5).
			return 0, "", "", err
		}
		if isWaitTimeout(err) {
			// No record in this slice. Advance and probe exec-status
			// before waiting again (F8): a session that died without
			// writing a stop record, or a stop written before this wait
			// began, is invisible to the wait itself (6.2 blind spot) —
			// exec-status is the only signal. Exited → the real exit
			// code, at once (an exit written before the wait began would
			// otherwise be missed for 24h). Failed → classify first
			// (Block 5): terminal classes end once as lost; transient
			// classes continue the outer loop through the gate (never
			// an inner spin). Cursor advance is progress: reset backoff.
			progress := newCursor > cursor
			if progress {
				cursor = newCursor
				a.bgMu.Lock()
				entry.detachedCursor = cursor
				a.bgMu.Unlock()
				backoff = time.Second
			} else {
				// No progress (no matching record, no cursor advance):
				// back off 1s → 2→4→…→30s.
				if err := a.detachedSleep(ctx, backoff); err != nil {
					return 0, "", "", fmt.Errorf("wait cancelled")
				}
				if backoff < 30*time.Second {
					backoff *= 2
					if backoff > 30*time.Second {
						backoff = 30 * time.Second
					}
				}
			}
			if code, running, serr := a.detachedProbeStatus(ctx, de, rec); serr == nil {
				if !running {
					return code, "", "", nil
				}
				resetStreak = 0
				gapStreak = 0
				continue
			} else if isTerminalProbeReason(serr) {
				return 0, "", "", serr
			}
			// Transient probe error: continue the outer loop through
			// the gate (never lost, never an inner spin). The 24h
			// bound caps it.
			continue
		}
		if isSessionEnded(err) {
			return 0, "", "", fmt.Errorf("session ended while waiting")
		}
		if gapErr := asGapError(err); gapErr != nil {
			// Gap: re-base first (read the newest wseq), THEN probe
			// exec-status, so an exit recorded between the two is
			// caught by the probe instead of being skipped by the
			// new cursor.
			gapStreak++
			if gapStreak > 10 {
				// Never declare lost for an exec the probe just said
				// is running: degrade to gated status polling.
				pollMode = true
				continue
			}
			if nc, cerr := de.DetachedJournalCursor(ctx); cerr == nil {
				cursor = nc
				a.bgMu.Lock()
				entry.detachedCursor = cursor
				a.bgMu.Unlock()
			}
			running, code, serr := de.DetachedStatus(ctx, rec.ExecID, rec.Incarnation)
			if serr == nil {
				if !running {
					return code, "", "", nil
				}
				gapStreak = 0
				resetStreak = 0
				continue
			}
			if isTerminalProbeReason(serr) {
				return 0, "", "", serr
			}
			continue
		}
		// Unknown error (including journal reset): re-base + re-check.
		// Exit 3 means the cursor is AHEAD of the newest record, so the
		// re-base is unconditional (F2 fix: `nc > cursor` could never
		// hold); the exec-status probe that follows (F9) catches an
		// exit written before the reset, which the re-base skipped.
		// A delay keeps the loop from forking CLIs in a tight spin and
		// a streak cap ends it as lost (B2 fix).
		if strings.Contains(err.Error(), "journal reset") {
			resetStreak++
			if resetStreak > 10 {
				// Never orphan a running exec: degrade to gated
				// status polling instead of declaring lost.
				pollMode = true
				continue
			}
			if err := a.detachedSleep(ctx, 2*time.Second); err != nil {
				return 0, "", "", fmt.Errorf("wait cancelled")
			}
			if nc, cerr := de.DetachedJournalCursor(ctx); cerr == nil {
				cursor = nc
				a.bgMu.Lock()
				entry.detachedCursor = cursor
				a.bgMu.Unlock()
			}
			if code, running, serr := a.detachedProbeStatus(ctx, de, rec); serr == nil {
				if !running {
					return code, "", "", nil
				}
				resetStreak = 0
				gapStreak = 0
				continue
			} else if isTerminalProbeReason(serr) {
				return 0, "", "", serr
			}
			// Transient: outer loop through the gate.
			continue
		}
		return 0, "", "", err
	}
}

// detachedNow / detachedSleep are injectable for the Block 4 gate tests;
// nil (production) falls back to time.Now / a context-aware sleep.
func (a *App) detachedNow() time.Time {
	if a.detachedNowFn != nil {
		return a.detachedNowFn()
	}
	return time.Now()
}

func (a *App) detachedSleep(ctx context.Context, d time.Duration) error {
	if a.detachedSleepFn != nil {
		return a.detachedSleepFn(ctx, d)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// isTerminalProbeReason reports whether a probe error is terminal
// (E_NOT_FOUND / E_BAD_REQUEST-incarnation / session-unresolvable —
// lost once, never retried) as opposed to transient (E_BUSY /
// E_UNSUPPORTED / E_UNAUTHORIZED / non-hisn — retried through the gate).
func isTerminalProbeReason(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, sandbox.ErrDetachedLost) {
		return true
	}
	s := err.Error()
	for _, p := range []string{"E_NOT_FOUND", "E_BAD_REQUEST", "no such session", "no such exec", "not found", "session is gone", "is gone"} {
		if strings.Contains(s, p) {
			return true
		}
	}
	return false
}

// detachedProbeStatus probes exec-status for rec once (F8/F9 recheck
// surface). A mismatch between the record's SessionID and the ambient
// session means the exec belongs to another session: never probe or
// bind across sessions (F4) — report the mismatch as a lost error so
// the caller treats it terminally, exactly once.
func (a *App) detachedProbeStatus(ctx context.Context, de exec.DetachedExecer, rec *DetachedExecRecord) (exitCode int, running bool, err error) {
	if s, ok := de.(interface{ DetachedSessionID() string }); ok {
		if rec.SessionID != "" && s.DetachedSessionID() != "" && rec.SessionID != s.DetachedSessionID() {
			return 0, false, fmt.Errorf("%w: exec belongs to session %q, current session is %q", sandbox.ErrDetachedLost, rec.SessionID, s.DetachedSessionID())
		}
	}
	running, exitCode, err = de.DetachedStatus(ctx, rec.ExecID, rec.Incarnation)
	return exitCode, running, err
}

// readDetachedTail reads the full bounded output for a detached
// run_shell that finished inside its deadline (exec.DetachedShellOutputCap
// — the same 1 MB tail as the legacy inline path). The exit code comes
// from exec-status (the journal record carries it too; status is the
// re-check path). The 8 KB tail preview is a DISPLAY concern only
// (readDetachedTailPreview for the tab/inbox notice) — returning it
// here would starve the model (and the reader gate) of the real output.
func (a *App) readDetachedTail(e *bgEntry) (string, int, error) {
	_, out := a.readDetachedOutput(e)
	a.bgMu.RLock()
	detachedErr := e.detachedErr
	exitKnown := e.detachedExitKnown
	exitCode := e.detachedExitCode
	a.bgMu.RUnlock()
	if detachedErr != nil {
		return out, 0, detachedErr
	}
	if exitKnown {
		return out, exitCode, nil
	}
	if e.detachedExec != nil {
		if d, ok := a.Exec.(exec.DetachedExecer); ok {
			if _, c, err := d.DetachedStatus(context.Background(), e.detachedExec.ExecID, e.detachedExec.Incarnation); err != nil {
				return out, 0, err
			} else {
				return out, c, nil
			}
		}
	}
	return out, 0, nil
}

// readDetachedOutput returns the full output window (up to
// exec.DetachedShellOutputCap) for a detached entry, with the rotation
// loss note when the kept window dropped the head. Shared by the
// inline return (readDetachedTail) — the preview variant truncates
// further for display.
func (a *App) readDetachedOutput(e *bgEntry) (statusLine, out string) {
	statusLine = exec.ExitStatusLine(0, false)
	if e.detachedExec == nil {
		return statusLine, ""
	}
	rec := e.detachedExec
	if d, ok := a.Exec.(exec.DetachedExecer); ok {
		ctx := context.Background()
		data, next, base, total, rotatedAway, err := d.DetachedOutputWindow(ctx, rec.ExecID, rec.Incarnation, 0, 1<<62)
		if err != nil {
			// Fall through with unknown status; never fabricate.
			return statusLine, ""
		}
		if len(data) > exec.DetachedShellOutputCap {
			data = data[len(data)-exec.DetachedShellOutputCap:]
		}
		if rotatedAway && base > 0 {
			data = fmt.Sprintf("[detached output rotated: the earliest %d byte(s) were lost; showing bytes %d-%d of %d]\n%s", base, next-int64(len(data)), next, total, data)
		}
		// No exit marker on the detached path: the exit code comes from
		// exec-status / the bound journal record. The status line is
		// derived there; here we return the output tail only.
		return statusLine, strings.TrimRight(data, "\n")
	}
	return statusLine, ""
}

// readDetachedTailPreview returns the exit-status line plus a bounded
// output preview for a detached entry (shared by the tab-Done path and
// the model inbox notice). stdout+stderr are merged by hisn on the
// detached path (disclosed in the reply).
func (a *App) readDetachedTailPreview(e *bgEntry) (statusLine, tail string) {
	statusLine, data := a.readDetachedOutput(e)
	// The tail preview keeps the last 8 KB of the full window.
	if len(data) > shellPreviewReadTail {
		data = data[len(data)-shellPreviewReadTail:]
	}
	return statusLine, shellOutputPreview("", 0, strings.TrimRight(data, "\n"), "detached output (stdout+stderr merged)")
}

// notifyDetachedShellExitDetached is the deadline-arm notify path for a
// detached run_shell whose reaper already left (mirrors
// notifyDetachedShellExit but without the log file).
func (a *App) notifyDetachedShellExitDetached(bgID string, e *bgEntry) {
	a.notifyDetachedShellExit(bgID, e)
}

// ── typed error helpers (matched in the hisn package) ───────────────────────

func isWaitTimeout(err error) bool {
	return err != nil && strings.Contains(err.Error(), "journal wait timed out")
}

func isSessionEnded(err error) bool {
	// DetachedSessionEndedError renders `session "<id>" ended while
	// waiting` — match the distinguishing tail.
	return err != nil && strings.Contains(err.Error(), "ended while waiting")
}

func asGapError(err error) error {
	if err != nil && strings.Contains(err.Error(), "journal gap at cursor") {
		return err
	}
	return nil
}

var _ = sandbox.ErrDetachedLost
