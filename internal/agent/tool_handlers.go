package agent

// tool_handlers.go contains the per-tool handler methods extracted from
// ExecuteToolCall (WP-6.1). Each handler has the signature:
//
//	func (a *App) handleXxx(ctx context.Context, tc proxy.ToolCall) string
//
// ExecuteToolCall (app.go) is now a thin dispatch: it runs the shared
// pre-dispatch gate (workflow phase enforcement), then routes to the
// appropriate handler via a switch. Handlers that were already extracted
// before WP-6.1 (handleEditFile, handleMashura, handleStaging*,
// handleMemory*) remain in their original files.
//
// IMPORTANT: These handlers return string (not toolResult). WP-6.8 will
// change the return type to toolResult and update the handler signature.

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	stderrors "errors"
	"fmt"
	osexec "os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/treeol/wakil/internal/exec"
	"github.com/treeol/wakil/internal/proxy"
	"github.com/treeol/wakil/internal/safe"
	wtools "github.com/treeol/wakil/internal/tools"
	"github.com/treeol/wakil/internal/workflow"
)

// handleRunShell executes a shell command after confirmation.
func (a *App) handleRunShell(ctx context.Context, tc proxy.ToolCall) string {
	var args struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		return fmt.Sprintf("ERROR: could not parse arguments: %v", err)
	}
	if args.Command == "" {
		return "ERROR: command is required"
	}
	// F6: signing enforcement guard. In a signing-enforced session, refuse a
	// command that would disable or bypass signing — a signing failure is
	// reported to the user, not worked around.
	if msg := a.signingBypassMsg(args.Command); msg != "" {
		return "ERROR: " + msg
	}
	// Read-only commands are auto-approved once the user has allowed reads;
	// otherwise prompt, offering the "allow all reads" choice for reads.
	readAction := IsReadOnlyShell(args.Command)

	// In pre-IMPLEMENT workflow phases, route through the confirm gate —
	// the AllowReads shortcut is suppressed so the user sees the phase
	// warning. In /auto mode, read-only commands are auto-approved by
	// SuspendAuto (the phase warning still shows in the ⚡ auto note);
	// non-read-only commands suspend auto and prompt.
	preImpl := a.Workflow != nil && workflow.IsPreImplementPhase(a.Workflow.Phase)
	detail := fmt.Sprintf("$ %s\n  (%s)", args.Command, a.Exec.Describe())
	if preImpl {
		detail = fmt.Sprintf("⚠ workflow phase: %s (read-only expected — is this command investigative?)\n%s",
			a.Workflow.PhaseName(), detail)
	}
	if preImpl || !(readAction && a.Consent().AllowReads) {
		if !a.Confirm("run_shell", "Run shell command?", detail, readAction) {
			return "[declined by user]"
		}
	}

	// Auto-background path: if the effective shell timeout is positive, run
	// with a soft deadline. Under the deadline: blocking, full output (same
	// as today). Over: auto-background and return a pointer for
	// read_process_log polling.
	if a.shellDetachDuration() > 0 {
		// Mark checkpoint for non-read-only commands — shell side effects
		// cannot be captured by the file snapshot system.
		if !readAction {
			a.markCheckpointShell()
		}
		return a.runShellWithDeadline(ctx, args.Command, readAction)
	}

	// Mark checkpoint for non-read-only commands.
	if !readAction {
		a.markCheckpointShell()
	}
	out, err := a.Exec.RunShell(ctx, exec.UserCommand(ctx, a.Exec, args.Command))
	// LSP file-sync: after a non-read-only run_shell, mark open files dirty
	// for lazy resync (R3). The next LSP query touching a dirty file will
	// stat it and didChange if mtime+size changed.
	if err == nil && a.LSP != nil && !readAction {
		a.LSP.MarkOpenFilesDirty()
		a.LSP.BatchNotifyWatchedFiles(ctx)
	}
	return formatResult(out, err)
}

// runShellWithDeadline runs a shell command with a soft deadline. If the
// command finishes before the deadline, it returns the full output (same as
// blocking RunShell). If the deadline is reached, the command is left running
// as a background process and a pointer is returned for read_process_log
// polling. This unblocks the agent goroutine so the tool loop can continue.
//
// Exit-code capture: the command is wrapped so its exit code lands in the log
// as a parseable marker (wrapExitMarker). Without it, a backgrounded command
// that finished within the deadline — or one announced by the completion
// notice — could fail with a non-zero exit code completely invisibly.
// shellDeadlineHook runs when a shell's deadline timer fires, before the
// registry is consulted. Nil in production; tests set it (see bg_deadline_test.go).
var shellDeadlineHook func(bgID string)

func (a *App) runShellWithDeadline(ctx context.Context, command string, readAction bool) string {
	deadline := a.shellDetachDuration()

	// Reuse the existing bg machinery: log dir, registry, 5-proc limit.
	n, relSlot, err := a.acquireBgSlot(ctx)
	if err != nil {
		return "ERROR: background process limit reached (5 live) — free a slot with kill_process(bgN) or wait for a running process to finish; auto-backgrounding is unavailable until then"
	}
	defer relSlot()

	// Use a flat path in /tmp (no subdirectory) for the log file. In Docker
	// mode the container's /tmp is a writable tmpfs, and the shell redirect
	// creates the file directly — no directory creation needed. In Direct
	// mode /tmp is also writable. A host-side os.MkdirTemp would create a
	// directory that doesn't exist inside the container, causing the
	// redirect to fail.
	logPath := a.bgLogPath(n)
	bgID := fmt.Sprintf("bg%d", n)

	userCmd := exec.UserCommand(ctx, a.Exec, command)
	// Detached path (hisn + flag on + capabilities): a detached exec, not
	// the setsid/nohup script. Never fall back to sync on a detached start
	// failure (that would run the command twice — the ambiguous-start
	// error says so). The `starting` record is persisted BEFORE the CLI
	// call so the reply-to-save window is closed by design.
	if de, ok := a.Exec.(exec.DetachedExecer); ok {
		return a.runDetachedShellWithDeadline(ctx, de, userCmd, command, readAction, bgID, n)
	}
	wrapped, nonce := exec.WrapExitMarker(userCmd, logPath)
	pid, pgid, err := a.Exec.StartBackground(ctx, wrapped, logPath)
	if err != nil {
		// NOTE: the counter slot is deliberately NOT rolled back — IDs stay
		// monotonic so a failed start can never cause a future bgN collision
		// (pre-existing rollback bug, review).
		// StartBackground failure is usually environmental (executor
		// or container quirk); erroring here would make EVERY shell command
		// unrunnable. Loud blocking fallback instead — never silent.
		fmt.Fprintln(a.Out, Yellow("⚠ auto-background unavailable ("+err.Error()+") — running synchronously"))
		out, runErr := a.Exec.RunShell(ctx, userCmd)
		if runErr == nil && a.LSP != nil && !readAction {
			a.LSP.MarkOpenFilesDirty()
			a.LSP.BatchNotifyWatchedFiles(ctx)
		}
		return formatResult(out, runErr)
	}

	done := make(chan struct{})
	entry := &bgEntry{
		id:           bgID,
		pid:          pid,
		pgid:         pgid,
		label:        "auto-bg",
		logPath:      logPath,
		exitNonce:    nonce,
		startedAt:    time.Now(),
		generation:   a.Exec.Generation(),
		readOnly:     readAction,
		cmdDigest:    Truncate(command, 80),
		done:         done,
		toolName:     "run_shell",
		originChatID: a.chatID(),
	}
	a.bgMu.Lock()
	entry.sessionGen = a.bgSessionGen
	a.bgProcs[bgID] = entry
	a.bgMu.Unlock()

	// Reaper goroutine: polls GROUP liveness, closes done when the whole group
	// is gone. Uses a background context — the process may outlive the turn.
	// Group check (not the leader pid): since the leader is the
	// exit-marker wrapper shell; a signal-ignoring child could outlive it and
	// must still count as running. when the command was DETACHED
	// (deadline hit), the reaper also pushes a one-line completion notice into
	// the async inbox — the "ping". Exactly once: notifyOnExit && !notified
	// under bgMu; the sync waiter sets notifyOnExit=false when it returns
	// output itself, so a fast command never yields both a synchronous result
	// AND a notification.
	safe.Go("auto-bg-reaper", func() {
		bgCtx := context.Background()
		reaperStart := time.Now()
		const reaperMaxPoll = 24 * time.Hour
		for {
			// H7: Bound the reaper — check the 24h deadline BEFORE the
			// liveness probe so a blocked IsProcessGroupAlive (hung NFS,
			// zombie process group) can't defeat the bound.
			if time.Since(reaperStart) >= reaperMaxPoll {
				close(done)
				// Release the async slot so a suspended turn doesn't wait
				// forever on a phantom active op. The watchdog (armed at
				// registration) should have already terminalized this op
				// long before 24h, but if it was somehow disabled or the
				// timer was stopped, this is the last-resort cleanup.
				a.bgMu.Lock()
				op := entry.asyncOp
				tabStarted := entry.tabStarted
				a.finishBgLocked(entry)
				a.bgMu.Unlock()
				a.trimBgFinished()
				if op != nil {
					a.cancelBgAsyncOp(op, bgID, "reaper abandoned after 24h")
				}
				// Close the TUI tab so it doesn't strand yellow & unclosable.
				if tabStarted {
					a.announceShellDone(bgID, entry, "abandoned after 24h (process group still alive)", "")
				}
				return
			}
			if !a.probeProcessGroupAlive(bgCtx, pgid) {
				close(done)
				// decouple the TUI tab lifecycle from the model-notify
				// flag. The reaper captures the bgEntry pointer (not a fresh map
				// lookup), so kill_process / read_process_log / generation loss
				// that delete the entry can no longer strand an opened tab. The
				// tab Done is emitted whenever a tab was started (tabStarted),
				// independent of notifyOnExit. notifyOnExit gates ONLY the model
				// inbox completion notice ("the ping"). Flags are read under bgMu;
				// the emit happens after the unlock (announce* take bgMu).
				a.bgMu.Lock()
				staleSession := entry.sessionGen != a.bgSessionGen
				notify := !staleSession && entry.notifyOnExit && !entry.notified
				if notify {
					entry.notified = true
				}
				tabStarted := entry.tabStarted
				op := entry.asyncOp
				a.bgMu.Unlock()
				if notify {
					if op != nil {
						// Registered as async op: publish through the proper
						// async registry path (decrements asyncActive, appends
						// to asyncInbox, signals wake). This lets wait_for_completion
						// suspend the turn and resume on completion.
						// also emit announceShellDone so the TUI tab
						// is properly closed (publishBgCompletion does NOT call
						// announceShellDone, unlike notifyDetachedShellExit).
						// publishBgCompletion BEFORE announceShellDone —
						// the slot release must not be blocked by UI delivery.
						statusLine, tail := a.shellTailPreview(entry)
						a.publishBgCompletion(op, bgID, entry, statusLine, tail)
						a.announceShellDone(bgID, entry, statusLine+"\n"+tail, "")
					} else {
						// No async op registered (registry full, stopping, or
						// old path): fall back to the manual inbox append.
						a.notifyDetachedShellExit(bgID, entry)
					}
				} else if tabStarted {
					// Detached shell tab was opened but model notification was
					// suppressed (kill/shutdown). Still terminalize the tab so it
					// doesn't strand yellow & unclosable.
					statusLine, tail := a.shellTailPreview(entry)
					a.announceShellDone(bgID, entry, statusLine+"\n"+tail, "")
				}
				// H7: Remove the entry from the registry on natural exit.
				// IDs are monotonic (bgCounter never rolls back), so deleting
				// by bgID is safe — the entry can never be a re-used slot.
				a.bgMu.Lock()
				a.finishBgLocked(entry)
				a.bgMu.Unlock()
				a.trimBgFinished()
				return
			}
			time.Sleep(200 * time.Millisecond)
		}
	})

	// Wait for completion or deadline.
	timer := time.NewTimer(deadline)
	defer timer.Stop()
	select {
	case <-done:
		// Process finished within the deadline — read the TAIL of the log,
		// bounded (H4): a chatty command can no longer pull gigabytes into
		// agent memory. Tail semantics preserve the exit marker (end-anchored)
		// and the most diagnostic output. ParseExitMarker runs on the RAW
		// tail BEFORE any truncation note is appended (end-anchored regex).
		const logTailCap = 1 << 20 // 1 MB
		out, readErr := a.Exec.ReadFileTail(ctx, logPath, logTailCap)
		if readErr != nil {
			out = "(output unreadable: " + readErr.Error() + ")"
		}
		// H4: capture the RAW length BEFORE ParseExitMarker strips the marker
		// line — a capped tail shrinks below the cap after stripping, so the
		// omission check must run on the raw read.
		rawLen := int64(len(out))
		// Exit-code recovery (follow-up): the wrapper wrote a
		// sentinel marker; parse it and surface non-zero exits as ERROR so a
		// failing backgrounded command can never masquerade as "(no output)".
		// The "exit status N" wording deliberately mirrors exec.ExitError so
		// string-matching callers see identical text on both shell paths.
		// FAIL CLOSED: a completed process with no parseable marker (killed
		// before the write, shell syntax error, unreadable log) must never
		// look like success.
		var runErr error
		if readErr != nil {
			runErr = fmt.Errorf("exit code unknown (log unreadable)")
		} else if cleaned, code, ok := exec.ParseExitMarker(out, entry.exitNonce); ok {
			out = cleaned
			if code != 0 {
				runErr = fmt.Errorf("exit status %d", code)
			}
		} else {
			runErr = fmt.Errorf("exit code unknown (completion marker missing — killed, shell syntax error, or marker displaced)")
		}
		// H4: if the raw tail hit the cap, earlier output was discarded — say
		// so AFTER marker parsing (the note must not break end-anchoring).
		// The full log remains on disk at logPath for shell-level access.
		if readErr == nil && rawLen >= logTailCap {
			out = "[... earlier output omitted (log tail cap " +
				fmt.Sprintf("%d", logTailCap) + " bytes; full log: " + logPath + " ...) ]\n" + out
		}
		// LSP file-sync for non-read-only commands that modify files. Marking
		// happens regardless of exit code: a command that ran but exited
		// non-zero may still have partially modified files (unlike the
		// blocking path's launch-failure case).
		if a.LSP != nil && !readAction {
			a.LSP.MarkOpenFilesDirty()
			a.LSP.BatchNotifyWatchedFiles(ctx)
		}
		// Clean up the bg entry — the process is done and its output was
		// returned inline, so nothing is retained for read_process_log. The log
		// is removed too: the output has been read and nothing else refers to
		// it (before 0.4.4 every run_shell that finished inside its deadline
		// left a /tmp/wakil-bg-*.log behind).
		a.bgMu.Lock()
		delete(a.bgProcs, bgID)
		a.dropFinishedLocked(bgID)
		a.bgMu.Unlock()
		a.removeBgLog(logPath)
		return formatResult(out, runErr)
	case <-timer.C:
		// Test seam (nil in production): lets a test complete the job exactly
		// as the deadline fires, to cover the window between the timer and the
		// bgMu section below.
		if shellDeadlineHook != nil {
			shellDeadlineHook(bgID)
		}
		// Deadline reached — the process is still running. Leave it
		// registered for read_process_log polling, and arm the push
		// notification: the reaper will announce the exit.
		// Register as a pending async op so wait_for_completion sees it
		// and the turn suspends properly instead of polling read_process_log.
		//
		// Race guard: the process may have exited between the reaper's
		// notify check and this arm (select picked timer.C while done was
		// also ready) — then the reaper already left without notifying, so
		// we notify here ourselves. The notified flag dedupes both paths.
		//
		// register the async op BEFORE taking bgMu and attach it
		// under bgMu, so the reaper either sees the entry with asyncOp already
		// set, or doesn't see the entry at all. This mirrors the run_background
		// pattern and eliminates the slot-leak race where the reaper reads
		// asyncOp==nil, publishes via notifyDetachedShellExit, and the handler
		// then registers an op that nobody ever publishes.
		notifySelf := false
		var notifyEntry *bgEntry
		var detachEntry *bgEntry
		var regOp *asyncOp
		var regReason string
		regOp, regReason = a.registerAsyncOp("run_shell", Truncate(command, 60))
		if regOp != nil {
			a.armShellWatchdog(regOp, a.bgShellTimeout())
		}
		a.bgMu.Lock()
		e := a.bgProcs[bgID]
		if e == nil {
			// The reaper may have finished the job and retired it between the
			// timer firing and this lock. A job that completed AT the deadline
			// is still a job: take it from the retained list, not "no longer
			// tracked" (review T2 astra-4).
			e = a.finishedBgLocked(bgID)
		}
		if e != nil {
			e.notifyOnExit = true
			e.detached = true
			if regOp != nil {
				e.asyncOp = regOp
			}
			detachEntry = e
			select {
			case <-done: // already exited — reaper saw notifyOnExit==false
				if !e.notified {
					e.notified = true
					notifySelf = true
					notifyEntry = e
				}
			default:
			}
		}
		a.bgMu.Unlock()
		// If the entry is gone (killed/generation-lost during the deadline
		// wait), release the registered op to avoid a slot leak.
		if detachEntry == nil && regOp != nil {
			a.cancelBgAsyncOp(regOp, bgID, "entry gone before deadline")
		}
		// notifySelf: process already exited and the reaper didn't notify
		// (it saw notifyOnExit==false before we set it). We must publish the
		// completion ourselves. Emit Start before Done so the TUI tab
		// lifecycle is Start -> Done (ordering). If the session is
		// stopping, the inbox notice is suppressed but we can still return
		// the status inline so the model sees the output.
		if notifySelf {
			a.announceShellStart(bgID, notifyEntry)
			statusLine, tail := a.shellTailPreview(notifyEntry)
			// publishBgCompletion BEFORE announceShellDone —
			// the slot release must not be blocked by UI delivery.
			if regOp != nil {
				a.publishBgCompletion(regOp, bgID, notifyEntry, statusLine, tail)
				a.announceShellDone(bgID, notifyEntry, statusLine+"\n"+tail, "")
			} else {
				a.notifyDetachedShellExit(bgID, notifyEntry)
			}
			// The output is returned in this result (and in the queued notice).
			// Retain the completed entry in bgFinished so read_process_log("bgN")
			// works as advertised and no log file leaks on disk (J4).
			a.bgMu.Lock()
			a.retireBgLocked(bgID)
			a.bgMu.Unlock()
			a.trimBgFinished()
			// If stopping, the inbox notice was suppressed — return the
			// output inline so it is not lost.
			if regReason == "stopping" {
				return fmt.Sprintf("%s (\"%s\") %s — last output:\n%s\n(session is shutting down; notification was not delivered)", bgID, notifyEntry.cmdDigest, statusLine, tail)
			}
			// Process already exited and the completion was published.
			// Do NOT say "still running" — the process is done.
			return fmt.Sprintf("command %s (\"%s\") %s — last output:\n%s\ncompletion notice queued", bgID, notifyEntry.cmdDigest, statusLine, tail)
		}
		// Entry gone (killed/generation-lost during the deadline wait).
		if detachEntry == nil {
			return fmt.Sprintf("entry %s no longer tracked — process status and output availability are unknown", bgID)
		}
		// a detached shell surfaces as a TUI tab. Emit Start (after the
		// lock; sendEvent may block) so the user can track it until Done.
		if !notifySelf {
			a.announceShellStart(bgID, detachEntry)
		}
		// Tailor the return message based on the registration outcome.
		// "full": notifyDetachedShellExit still appends to asyncInbox and
		// signals wake, so a completion notice MAY still arrive — but
		// wait_for_completion won't suspend (no asyncActive slot).
		// "stopping": asyncStopping suppresses inbox publication entirely.
		if regReason == "full" {
			return fmt.Sprintf("command still running as %s — async registry is full; wait_for_completion won't wait for this job, but a completion notice may still arrive; use read_process_log(%s) to poll for output, kill_process(%s) to stop", bgID, bgID, bgID)
		}
		if regReason == "stopping" {
			return fmt.Sprintf("command still running as %s — session is shutting down; completion notification will not arrive; use read_process_log(%s) to check output", bgID, bgID)
		}
		return fmt.Sprintf("command still running as %s — you will be notified when it finishes; use read_process_log(%s) to poll for output, kill_process(%s) to stop", bgID, bgID, bgID)
	case <-ctx.Done():
		// Turn cancelled — leave the process running for the user to inspect;
		// arm the notification the same way (the exit still matters). Same
		// race guard and registration pattern as the timer branch.
		notifySelf := false
		var notifyEntry *bgEntry
		var detachEntry *bgEntry
		var regOp *asyncOp
		var regReason string
		regOp, regReason = a.registerAsyncOp("run_shell", Truncate(command, 60))
		if regOp != nil {
			a.armShellWatchdog(regOp, a.bgShellTimeout())
		}
		a.bgMu.Lock()
		e := a.bgProcs[bgID]
		if e == nil {
			e = a.finishedBgLocked(bgID)
		}
		if e != nil {
			e.notifyOnExit = true
			e.detached = true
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
			a.cancelBgAsyncOp(regOp, bgID, "entry gone before cancellation")
		}
		if notifySelf {
			a.announceShellStart(bgID, notifyEntry)
			statusLine, tail := a.shellTailPreview(notifyEntry)
			// publishBgCompletion BEFORE announceShellDone.
			if regOp != nil {
				a.publishBgCompletion(regOp, bgID, notifyEntry, statusLine, tail)
				a.announceShellDone(bgID, notifyEntry, statusLine+"\n"+tail, "")
			} else {
				a.notifyDetachedShellExit(bgID, notifyEntry)
			}
			if regReason == "stopping" {
				return fmt.Sprintf("%s (\"%s\") %s — last output:\n%s\n(session is shutting down; notification was not delivered)", bgID, notifyEntry.cmdDigest, statusLine, tail)
			}
			// Process already exited and the completion was published.
			// Do NOT say "still running" — the process is done.
			return fmt.Sprintf("command %s (\"%s\") %s — last output:\n%s\ncompletion notice queued; use read_process_log(%s) for the full output", bgID, notifyEntry.cmdDigest, statusLine, tail, bgID)
		}
		if detachEntry == nil {
			return fmt.Sprintf("entry %s no longer tracked — process status and output availability are unknown", bgID)
		}
		if !notifySelf {
			a.announceShellStart(bgID, detachEntry)
		}
		if regReason == "full" {
			return fmt.Sprintf("command still running as %s (turn cancelled) — async registry is full; wait_for_completion won't wait for this job, but a completion notice may still arrive; use read_process_log(%s) to poll for output", bgID, bgID)
		}
		if regReason == "stopping" {
			return fmt.Sprintf("command still running as %s (turn cancelled) — session is shutting down; completion notification will not arrive; use read_process_log(%s) to check output", bgID, bgID)
		}
		return fmt.Sprintf("command still running as %s (turn cancelled) — you will be notified when it finishes; use read_process_log(%s) to poll for output", bgID, bgID)
	}
}

// announceShellStart emits the AsyncJobStartMsg for a detached-shell TUI tab
// exactly once (guarded by e.tabStarted under bgMu). Callers must NOT hold bgMu
// when invoking it (sendEvent may block on the event sink). The originChatID
// was captured at entry creation, so both Start and Done carry the same origin.
//
// also no-ops if the tab was already finalized (tabDoneSent). The
// reaper always finalizes a started tab on group exit, which can race a late
// Start emission here (the reaper observes tabStarted=true and emits Done while
// this goroutine is between the unlock and sendEvent). Suppressing a Done-after
// Start keeps Start-before-Done ordering; a Done-before-Start is handled by the
// TUI's orphan-Done fallback (terminal tab) and no late Start resurrects it.
func (a *App) announceShellStart(bgID string, e *bgEntry) {
	a.bgMu.Lock()
	if e.tabStarted || e.tabDoneSent {
		a.bgMu.Unlock()
		return
	}
	e.tabStarted = true
	origin := e.originChatID
	tool := e.toolName
	label := e.label
	if label == "" {
		label = e.cmdDigest
	}
	cmd := e.cmdDigest
	pid := e.pid
	logPath := e.logPath
	startedAt := e.startedAt
	a.bgMu.Unlock()
	a.sendEvent(AsyncJobStartMsg{
		OpID:         "job-" + bgID,
		Label:        label,
		ToolName:     tool,
		OriginChatID: origin,
		JobID:        bgID,
		Command:      cmd,
		PID:          pid,
		LogPath:      logPath,
		StartedAt:    startedAt,
	})
	a.bgMu.Lock()
	if !e.tabDoneSent && !e.retired && e.sessionGen == a.bgSessionGen {
		e.liveTailReady = true
		a.ensureLiveTailSupervisionLocked()
	}
	a.bgMu.Unlock()
}

// announceShellDone emits the AsyncJobDoneMsg for a detached-shell TUI tab
// exactly once (guarded by e.tabDoneSent under bgMu). Display-only: the
// authoritative model delivery (drainAsyncInbox / check_pending) is unchanged.
// result/errStr are already bounded; this applies marker-neutralization.
func (a *App) announceShellDone(bgID string, e *bgEntry, result, errStr string) {
	a.flushLiveJobTailFinal(bgID, e)

	a.bgMu.Lock()
	if e.tabDoneSent {
		a.bgMu.Unlock()
		return
	}
	e.tabDoneSent = true
	origin := e.originChatID
	tool := e.toolName
	label := e.label
	if label == "" {
		label = e.cmdDigest
	}
	exitCode := e.detachedExitCode
	exitKnown := e.detachedExitKnown
	a.bgMu.Unlock()

	result = neutralizeAsyncMarker(result)
	if len(result) > asyncJobTabPreviewMaxBytes {
		result = truncateUTF8(result, asyncJobTabPreviewMaxBytes)
	}
	if !exitKnown {
		if strings.Contains(result, "exited OK") {
			exitCode = 0
			exitKnown = true
		} else if strings.Contains(result, "exited with code ") {
			parts := strings.Split(result, "exited with code ")
			if len(parts) > 1 {
				var code int
				if n, _ := fmt.Sscanf(parts[1], "%d", &code); n == 1 {
					exitCode = code
					exitKnown = true
				}
			}
		}
	}
	if exitKnown && exitCode != 0 && errStr == "" {
		errStr = fmt.Sprintf("exit status %d", exitCode)
	}

	a.sendEvent(AsyncJobDoneMsg{
		OpID:         "job-" + bgID,
		Label:        label,
		ToolName:     tool,
		Result:       result,
		Err:          errStr,
		OriginChatID: origin,
		ExitCode:     exitCode,
		ExitKnown:    exitKnown,
	})
}

// notifyDetachedShellExit builds the completion notice for a detached
// (auto-backgrounded at deadline) shell command and enqueues it into the async
// inbox as a shell-typed asyncOp record. The record carries the log tail so the
// model can act without an extra poll; full output stays in read_process_log.
// Called from the reaper goroutine — never touches Conv (funnel drains it).
// shellTailPreview reads a bounded view of a detached shell's log (multi-GB
// safe — never loads the whole file) and returns the exit-status line plus the
// output preview. Shared by the tab-Done path and the model inbox notice so both
// report the same exit status. The wrapper's exit marker is parsed and stripped
// (follow-up); a self-backgrounded child writing after the marker can
// push it out of the window or break end-anchoring → known=false → honest
// "code unknown". context.Background: the reaper/notice runs async and must not
// be cancelled by a turn ending.
//
// The preview carries the output itself, not a hint: the whole output when it
// is at most asyncShellWholeMax bytes, otherwise its first asyncShellHeadBytes
// and last asyncShellTailBytes joined by an explicit "N bytes omitted, full
// log: <path>" marker (see shellOutputPreview).
func (a *App) shellTailPreview(e *bgEntry) (statusLine, tail string) {
	statusLine = exec.ExitStatusLine(0, false)
	ctx := context.Background()
	raw, err := a.Exec.ReadFileTail(ctx, e.logPath, shellPreviewReadTail)
	if err != nil {
		return statusLine, ""
	}
	cleaned, code, known := exec.ParseExitMarker(raw, e.exitNonce)
	statusLine = exec.ExitStatusLine(code, known)
	// Size of everything before the bytes already read (0 when the whole log
	// fit in the tail read, or when the size is unavailable).
	var before int64
	if size, serr := a.Exec.StatFile(ctx, e.logPath); serr == nil && size > int64(len(raw)) {
		before = size - int64(len(raw))
	}
	var head string
	if before > 0 {
		if h, _, herr := a.Exec.ReadFileBounded(ctx, e.logPath, asyncShellHeadBytes); herr == nil {
			head = h
		}
	}
	return statusLine, shellOutputPreview(head, before, cleaned, e.logPath)
}

// Preview budgets for a finished detached shell. The whole rendered completion
// message (header, digest, status, preview, hint) must stay below
// asyncEnvelopeOpCap and asyncJobTabPreviewMaxBytes (8000); head+tail+marker is
// at most ~6.3 KB, leaving room for the surrounding text.
const (
	shellPreviewReadTail = 8 * 1024
	asyncShellWholeMax   = 6 * 1024
	asyncShellHeadBytes  = 2 * 1024
	asyncShellTailBytes  = 4 * 1024
)

// shellOutputPreview builds the bounded output preview. head is the first bytes
// of the log (only needed when before > 0), before the number of log bytes that
// precede cleaned (the marker-stripped tail read), cleaned the tail read with
// the exit marker removed. Cuts are UTF-8 safe.
func shellOutputPreview(head string, before int64, cleaned, logPath string) string {
	cleaned = strings.TrimRight(cleaned, "\n")
	if before == 0 && len(cleaned) <= asyncShellWholeMax {
		return cleaned
	}
	tailPart := cleaned
	if len(tailPart) > asyncShellTailBytes {
		tailPart = tailPart[len(tailPart)-asyncShellTailBytes:]
		for len(tailPart) > 0 && !utf8.RuneStart(tailPart[0]) {
			tailPart = tailPart[1:]
		}
	}
	if before == 0 {
		// Whole log was read: the head is its own first bytes.
		head = truncateUTF8(cleaned, asyncShellHeadBytes)
	} else {
		head = truncateUTF8(head, asyncShellHeadBytes)
	}
	omitted := before + int64(len(cleaned)) - int64(len(head)) - int64(len(tailPart))
	if omitted <= 0 {
		return cleaned
	}
	return fmt.Sprintf("%s\n[… %d bytes omitted, full log: %s …]\n%s", head, omitted, logPath, tailPart)
}

func (a *App) notifyDetachedShellExit(bgID string, e *bgEntry) {
	// Capture the observed exit time BEFORE log reads — slow log retrieval
	// must not inflate the reported runtime.
	observedExit := time.Now()
	statusLine, tail := a.shellTailPreview(e)
	msg := fmt.Sprintf("%s (\"%s\") %s — last output:\n%s\nuse read_process_log(%q) for the full output", bgID, e.cmdDigest, statusLine, tail, bgID)

	op := &asyncOp{
		id:           "job-" + bgID,
		toolName:     e.toolName,
		label:        e.cmdDigest,
		createdAt:    e.startedAt,
		startedAt:    e.startedAt,
		done:         make(chan struct{}),
		originChatID: e.originChatID,
	}
	op.mu.Lock()
	op.terminal = true
	op.finishedAt = observedExit
	op.result = msg
	op.shellLSPDirty = !e.readOnly
	op.mu.Unlock()
	close(op.done)

	// emit the TUI tab Done (display-only; the model delivery below
	// via asyncInbox is unchanged and exactly-once). shows status + tail preview.
	a.announceShellDone(bgID, e, statusLine+"\n"+tail, "")

	a.asyncMu.Lock()
	defer a.asyncMu.Unlock()
	if a.asyncStopping {
		return
	}
	if a.asyncOps == nil {
		a.asyncOps = make(map[string]*asyncOp)
	}
	a.asyncOps[op.id] = op
	// Append BEFORE eviction so the freshly-completed op is never the eviction
	// victim (it is inbox-pending/undelivered and should be kept longest).
	a.asyncInbox = append(a.asyncInbox, op)
	a.evictOldestTerminalLocked()
	// Phase 2: a detached-shell completion must wake any pending
	// wait_for_completion waiter (idle). Coalescing, buffered-1, under asyncMu.
	a.ensureWake()
	a.signalWake()
}

// publishBgCompletion finalizes a notify_on_exit=true background job's async
// op: sets the result text, publishes through publishAsyncOp (which decrements
// asyncActive, appends to asyncInbox, and signals wake). Called from the reaper
// goroutine. Exactly-once: guarded by the reaper's notifyOnExit && !notified
// check under bgMu, plus publishAsyncOp's published flag.
//
// Outcome ownership: if the watchdog already set terminal=true with a timeout
// outcome, the reaper does NOT overwrite it — the first terminalizer owns the
// outcome (same pattern as the mashura worker's if !op.terminal guard).
// Publication (publishAsyncOp + close(op.done)) still proceeds regardless, so
// the slot is released and the waiter resumes even when the watchdog won the
// outcome.
//
// closeOpDone is the shared close protocol (guarded by doneClosed under op.mu),
// extracted so both publishBgCompletion and armShellWatchdog use the same path.
func (a *App) publishBgCompletion(op *asyncOp, bgID string, e *bgEntry, statusLine, tail string) {
	msg := fmt.Sprintf("%s (\"%s\") %s — last output:\n%s\nuse read_process_log(%q) for the full output", bgID, e.cmdDigest, statusLine, tail, bgID)

	op.mu.Lock()
	if op.published {
		// Already published (watchdog or cancelBgAsyncOp won the race) —
		// nothing to do; the winner owns the outcome and the done channel.
		op.mu.Unlock()
		return
	}
	// First terminalizer owns the outcome. If the watchdog already set
	// terminal=true with a timeout result, don't overwrite it — only
	// proceed with publication (below) to release the slot.
	if !op.terminal {
		op.terminal = true
		op.finishedAt = time.Now()
		if op.startedAt.IsZero() {
			op.startedAt = e.startedAt
		}
		op.result = msg
		op.shellLSPDirty = !e.readOnly
	}
	op.mu.Unlock()

	// Cancel the shell watchdog — the process exited normally before the
	// timeout fired. Without this, the timer holds op+app for up to 1h+grace.
	a.cancelWatchdog(op)

	// publishAsyncOp handles: asyncActive--, asyncInbox append, evict, signalWake.
	// It also sets op.published under op.mu, which prevents cancelBgAsyncOp
	// from double-closing op.done.
	a.publishAsyncOp(op)
	// Close done exactly once via the shared helper.
	a.closeOpDone(op)
}

// cancelBgAsyncOp releases the async slot for a notify_on_exit=true background
// job that was intentionally killed or lost (generation mismatch). It does NOT
// append a completion to asyncInbox (kill = silent), but it DOES signalWake so
// a suspended turn (blocked in WaitForAsyncCompletion) resumes — it will see
// asyncActive == 0 and end the turn as Final. Called from kill/shutdown paths —
// NOT the reaper (the reaper's notifyOnExit check prevents double-publish). Safe
// to call when asyncOp is nil (no-op).
func (a *App) cancelBgAsyncOp(op *asyncOp, bgID, reason string) {
	if op == nil {
		return
	}
	// Cancel the shell watchdog — the op is being explicitly cancelled
	// (kill/shutdown/reaper abandonment), not timing out. Without this,
	// the timer holds op+app for up to 1h+grace after cancellation.
	a.cancelWatchdog(op)
	op.mu.Lock()
	if op.published {
		op.mu.Unlock()
		return // already published (reaper/watchdog won the race)
	}
	// Cancellation deliberately overrides an already-terminal-but-unpublished
	// outcome: kill = silent, so the timeout notification is suppressed and
	// the timing is updated. This is the intended exception to "first
	// terminalizer owns the outcome" — documented here.
	op.published = true
	op.terminal = true
	op.finishedAt = time.Now()
	op.mu.Unlock()
	a.closeOpDone(op)

	// Release the slot silently: decrement asyncActive without appending to
	// asyncInbox. Signal wake so any suspended turn resumes (it will see
	// asyncActive == 0 and return Final, not hang forever).
	// Also remove the op from asyncOps so repeated register/cancel cycles
	// don't grow the map unboundedly. The op is terminal and
	// will never be retrieved — no inbox entry to evict.
	a.asyncMu.Lock()
	a.asyncActive--
	if a.asyncActive < 0 {
		a.asyncActive = 0 // guard against underflow
	}
	delete(a.asyncOps, op.id)
	a.ensureWake()
	a.signalWake()
	a.asyncMu.Unlock()
}

// handleOpenURL opens a URL on the host desktop after confirmation.
func (a *App) handleOpenURL(ctx context.Context, tc proxy.ToolCall) string {
	var args struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		return fmt.Sprintf("ERROR: could not parse arguments: %v", err)
	}
	if args.URL == "" {
		return "ERROR: url is required"
	}
	// Always runs on the host (not via a.Exec), so it reaches the user's
	// desktop even when shell commands are sandboxed.
	detail := fmt.Sprintf("xdg-open %s\n  (on the host desktop)", args.URL)
	if !a.Confirm("open_url", "Open in browser?", detail, false) {
		return "[declined by user]"
	}
	out, err := wtools.OpenOnHost(args.URL)
	result := formatResult(out, err)
	if !strings.HasPrefix(result, "ERROR:") {
		label := args.URL
		label = Truncate(label, 79)
		a.addExternalGrounding(proxy.GroundingEntry{Type: "web", Label: label})
	}
	return result
}

// formatFileNotFound returns an actionable error message when a requested file
// does not exist. It inspects the workspace-relative parent directory (or walks up
// at most 1 level if the directory itself is missing) and suggests up to 12 existing
// sibling entries, prioritizing stem and extension matches.
func (a *App) formatFileNotFound(ctx context.Context, requestedPath string) string {
	baseErr := fmt.Sprintf("ERROR: file not found: %s", requestedPath)
	if a == nil || a.Exec == nil {
		return baseErr
	}

	dir := filepath.Dir(requestedPath)
	if dir == "" || dir == "." {
		dir = "."
	}
	displayDir := filepath.Clean(dir)
	if filepath.IsAbs(displayDir) {
		if rel, err := filepath.Rel(a.Exec.WorkspaceRoot(), displayDir); err == nil && !strings.HasPrefix(rel, "..") {
			displayDir = rel
		}
	}

	confinedDir, err := a.Exec.ConfinePath(ctx, dir)
	if err != nil {
		return baseErr
	}

	listing, err := a.Exec.ListDir(ctx, confinedDir)
	targetName := filepath.Base(requestedPath)
	if err != nil {
		if stderrors.Is(err, exec.ErrFileNotFound) && dir != "." && dir != "/" {
			// Fallback at most 1 ancestor level if the directory itself was misnamed.
			parent := filepath.Dir(dir)
			if parent == "" {
				parent = "."
			}
			if parent != dir {
				if confinedParent, perr := a.Exec.ConfinePath(ctx, parent); perr == nil {
					if plist, plerr := a.Exec.ListDir(ctx, confinedParent); plerr == nil {
						listing = plist
						displayDir = parent
						targetName = filepath.Base(dir) // rank against the missing directory name!
						err = nil                       // cleared only on successful fallback
					}
				}
			}
		}
	}
	if err != nil || strings.TrimSpace(listing) == "" {
		return baseErr
	}

	var rawEntries []string
	for _, l := range strings.Split(listing, "\n") {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		name := strings.TrimSuffix(l, "/")
		if repoMapNoiseDirs[name] || name == ".git" {
			continue
		}
		rawEntries = append(rawEntries, l)
	}
	if len(rawEntries) == 0 {
		return baseErr
	}

	targetExt := filepath.Ext(targetName)
	targetStem := strings.TrimSuffix(targetName, targetExt)
	targetStemLower := strings.ToLower(targetStem)
	targetExtLower := strings.ToLower(targetExt)

	type rankedEntry struct {
		entry string
		tier  int
	}

	var ranked []rankedEntry
	for _, e := range rawEntries {
		name := strings.TrimSuffix(e, "/")
		ext := filepath.Ext(name)
		stem := strings.TrimSuffix(name, ext)
		stemLower := strings.ToLower(stem)
		extLower := strings.ToLower(ext)

		tier := 4
		if targetStemLower != "" && stemLower == targetStemLower {
			tier = 1 // exact case-insensitive stem match
		} else if len(targetStemLower) >= 3 && len(stemLower) >= 3 && (strings.Contains(stemLower, targetStemLower) || strings.Contains(targetStemLower, stemLower)) {
			tier = 2 // substring stem match (both stems >= 3 chars)
		} else if targetExtLower != "" && extLower == targetExtLower {
			tier = 3 // matching extension
		}
		ranked = append(ranked, rankedEntry{entry: e, tier: tier})
	}

	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].tier != ranked[j].tier {
			return ranked[i].tier < ranked[j].tier
		}
		return ranked[i].entry < ranked[j].entry
	})

	maxShow := 12
	shown := ranked
	if len(shown) > maxShow {
		shown = shown[:maxShow]
	}

	const maxHintBytes = 500
	var formatted []string
	totalBytes := 0
	omitted := len(ranked) - len(shown)

	for i, r := range shown {
		entryStr := r.entry
		// Reserve 25 bytes for potential ", … +%d more" suffix
		reservedSuffix := 25
		if totalBytes+len(entryStr)+2+reservedSuffix > maxHintBytes && i > 0 {
			omitted = len(ranked) - i
			break
		}
		formatted = append(formatted, entryStr)
		totalBytes += len(entryStr) + 2
	}

	hint := strings.Join(formatted, ", ")
	if omitted > 0 {
		hint += fmt.Sprintf(", … +%d more", omitted)
	}

	return fmt.Sprintf("ERROR: file not found: %s (entries in %s: %s)", requestedPath, displayDir, hint)
}

// handleReadFile reads a file with optional line-range, size guard, and
// toolcache spill-path interception.
func (a *App) handleReadFile(ctx context.Context, tc proxy.ToolCall) string {
	var args struct {
		Path   string `json:"path"`
		Offset int    `json:"offset"`
		Limit  int    `json:"limit"`
	}
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		return fmt.Sprintf("ERROR: could not parse arguments: %v", err)
	}
	// Toolcache spill-path interception (root-cause fix for the
	// "subagent retries its own capped tool result forever" failure
	// mode): a path returned inside an earlier "[... at: PATH]" marker
	// (CapToolResult/StubToolResult/SpillFullResult, or a dispatch_subagent
	// summary spill) is a HOST-side wakil artifact — it was never part of
	// the sandboxed workspace, so Executor.ConfinePath rejects it
	// deterministically, every single time (Docker: the toolcache dir is
	// never bind-mounted; Direct: it's outside the workspace root either
	// way). Recognise it here and serve it directly from the host
	// filesystem, bypassing the executor entirely, instead of handing the
	// model a guaranteed dead end to retry until it exhausts its budget.
	if wtools.IsToolCacheHostPath(args.Path) {
		sizeLimit := int64(a.Cfg.ReadFileSizeLimit)
		if sizeLimit <= 0 {
			sizeLimit = 1 << 20
		}
		// H4: the cap applies even when a limit window is requested — a
		// range read of a huge spill file loads at most sizeLimit bytes.
		if args.Limit != 0 {
			sizeLimit = 0 // caller explicitly bounded the window; skip the pre-read refusal…
		}
		out, errResult := hostCacheReadResult(args.Path, sizeLimit, 0, "read", "specify a line/byte range or use search_files.")
		if errResult != "" {
			return errResult
		}
		return formatFileView(out, args.Offset, args.Limit)
	}
	// Confine the path to the workspace (P0-3: path confinement). Reads (only
	// reads) may also reach the sandbox's own /tmp — see confineReadPath.
	canonical, err := a.confineReadPath(ctx, args.Path)
	if err != nil {
		return "ERROR: " + err.Error()
	}
	// Diff-serve (Block 4): an unranged re-read of a file the writer just
	// changed is answered from the returned diff (once per file per
	// write) when the file is untouched since the write. Ranged reads
	// and read_file_full always read the real file.
	if args.Offset == 0 && args.Limit == 0 {
		if served := a.diffServedRead(ctx, canonical); served != "" {
			return served
		}
	}
	// Guard 1a: stat before reading — refuse oversized unbounded reads without
	// loading the file. When the caller explicitly bounded the read with a
	// positive Limit the refusal would be a dead end ("specify a range" —
	// already done), so the guard is skipped — but the load is still CAPPED:
	// ReadFileBounded limits host-side allocation to sizeLimit bytes even for
	// a window into a 4 GB file (H4). Negative limits never skip the guard.
	sizeLimit := int64(a.Cfg.ReadFileSizeLimit)
	if sizeLimit <= 0 {
		sizeLimit = 1 << 20 // 1 MB safety net when config is zero
	}
	if args.Limit == 0 {
		if fileSize, serr := a.Exec.StatFile(ctx, canonical); serr == nil && fileSize > sizeLimit {
			return fmt.Sprintf(
				"ERROR: file is %.2f MB, exceeds read limit of %.2f MB — specify a line/byte range or use search_files.",
				float64(fileSize)/(1<<20), float64(sizeLimit)/(1<<20))
		}
	}
	out, truncated, err := a.Exec.ReadFileBounded(ctx, canonical, sizeLimit)
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "is a directory") {
		return fmt.Sprintf("ERROR: %q is a directory, not a file — use list_dir to see its contents or search_files to search within it.", args.Path)
	}
	if err != nil {
		if stderrors.Is(err, exec.ErrFileNotFound) {
			return a.formatFileNotFound(ctx, args.Path)
		}
		return formatResult(out, err)
	}
	if strings.ContainsRune(out, 0) {
		return fmt.Sprintf(
			"ERROR: binary file, %.2f MB — not readable as text.",
			float64(len(out))/(1<<20))
	}
	// Guard 1c: warn + preview for likely-noisy files when the caller did
	// not explicitly bound the read with a limit. The heuristic checks
	// avg/max line length and known VCS/dependency path components. It
	// never refuses — the model can override with limit or read_file_full.
	if args.Limit == 0 && isLikelyNoisy(canonical, out) {
		out = filePreview(out)
	} else {
		out = formatFileView(out, args.Offset, args.Limit)
	}
	// H4: append the truncation note AFTER formatting — appending before
	// would let the limit window slice it off or number it as file content.
	if truncated {
		out += fmt.Sprintf("\n[... file truncated at %d bytes for this view — later content not loaded; a larger offset may be beyond the loaded region — use run_shell (e.g. sed -n) for precise ranges ...]", sizeLimit)
	}
	return out
}

// handleReadFileFull reads a full file with a higher size ceiling, spill-path
// interception, and post-read backstop.
func (a *App) handleReadFileFull(ctx context.Context, tc proxy.ToolCall) string {
	var args struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		return fmt.Sprintf("ERROR: could not parse arguments: %v", err)
	}
	// Toolcache spill-path interception — see the matching comment in the
	// read_file handler above for the full rationale. read_file_full is, if
	// anything, the MORE common trigger in practice: it's the tool guided
	// to recover a "[full content at: PATH]" spill marker.
	if wtools.IsToolCacheHostPath(args.Path) {
		fullLimit := int64(a.Cfg.MaxFullReadBytes)
		if fullLimit <= 0 {
			fullLimit = 256 << 10
		}
		out, errResult := hostCacheReadResult(args.Path, fullLimit, fullLimit, "full-read", "use read_file with an offset/limit range instead.")
		if errResult != "" {
			return errResult
		}
		return formatFileView(out, 0, 0)
	}
	// Confine the path to the workspace (P0-3: path confinement). Reads (only
	// reads) may also reach the sandbox's own /tmp — see confineReadPath.
	canonical, err := a.confineReadPath(ctx, args.Path)
	if err != nil {
		return "ERROR: " + err.Error()
	}
	// Guard 1a: stat before reading — refuse oversized full reads without
	// loading the file. The ceiling is max_full_read_bytes (default 256 KB),
	// higher than read_file's windowed cap but well under MaxRequestBytes.
	fullLimit := int64(a.Cfg.MaxFullReadBytes)
	if fullLimit <= 0 {
		fullLimit = 256 << 10 // 256 KB safety net when config is zero
	}
	if fileSize, serr := a.Exec.StatFile(ctx, canonical); serr == nil && fileSize > fullLimit {
		return fmt.Sprintf(
			"ERROR: file is %.2f MB, exceeds full-read limit of %.2f MB — use read_file with an offset/limit range instead.",
			float64(fileSize)/(1<<20), float64(fullLimit)/(1<<20))
	}
	out, truncated, err := a.Exec.ReadFileBounded(ctx, canonical, fullLimit)
	// Redirect a directory read to the right tool (same as read_file).
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "is a directory") {
		return fmt.Sprintf("ERROR: %q is a directory, not a file — use list_dir to see its contents or search_files to search within it.", args.Path)
	}
	if err != nil {
		if stderrors.Is(err, exec.ErrFileNotFound) {
			return a.formatFileNotFound(ctx, args.Path)
		}
		return formatResult(out, err)
	}
	// Guard 1b: refuse binary content detected via null-byte sniff.
	if strings.ContainsRune(out, 0) {
		return fmt.Sprintf(
			"ERROR: binary file, %.2f MB — not readable as text.",
			float64(len(out))/(1<<20))
	}
	// Guard 1c: post-read size backstop — if StatFile errored (so the
	// pre-read guard was skipped), refuse if the loaded content exceeds
	// the ceiling. This prevents an un-stattable file from bypassing the
	// size guard entirely.
	if int64(len(out)) > fullLimit {
		return fmt.Sprintf(
			"ERROR: file is %.2f MB, exceeds full-read limit of %.2f MB — use read_file with an offset/limit range instead.",
			float64(len(out))/(1<<20), float64(fullLimit)/(1<<20))
	}
	view := formatFileView(out, 0, 0)
	// H4: truncation note appended AFTER formatting so it can't be windowed
	// away or numbered as file content.
	if truncated {
		view += fmt.Sprintf("\n[... truncated at %d bytes (full-read limit) — later content not loaded ...]", fullLimit)
	}
	return view
}

// handleListDir lists directory contents after path confinement.
func (a *App) handleListDir(ctx context.Context, tc proxy.ToolCall) string {
	var args struct {
		Path         string `json:"path"`
		IncludeStats bool   `json:"include_stats"`
	}
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		return fmt.Sprintf("ERROR: could not parse arguments: %v", err)
	}
	if msg := a.ownArchiveListRefusal("list_dir", args.Path); msg != "" {
		return msg
	}
	canonical, err := a.Exec.ConfinePath(ctx, args.Path)
	if err != nil {
		return "ERROR: " + err.Error()
	}
	if args.IncludeStats {
		return a.handleListDirWithStats(ctx, canonical)
	}
	out, err := a.Exec.ListDir(ctx, canonical)
	return formatResult(out, err)
}

// isAtOrUnderPrunedDir reports whether relPath points at or under one of the
// standard noise directories (.git, node_modules, vendor, .tmp).
func isAtOrUnderPrunedDir(relPath string) bool {
	clean := filepath.Clean(relPath)
	parts := strings.Split(clean, string(filepath.Separator))
	for _, p := range parts {
		switch p {
		case ".git", "node_modules", "vendor", ".tmp":
			return true
		}
	}
	return false
}

// handleFindFiles finds files by name pattern under a confined path.
func (a *App) handleFindFiles(ctx context.Context, tc proxy.ToolCall) string {
	var args struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
	}
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		return fmt.Sprintf("ERROR: could not parse arguments: %v", err)
	}
	if args.Pattern == "" {
		return "ERROR: pattern is required"
	}
	findPath := args.Path
	if findPath == "" {
		findPath = "."
	}
	if msg := a.ownArchiveListRefusal("find_files", findPath); msg != "" {
		return msg
	}
	// Confine the path to the workspace (P0-3: path confinement).
	canonical, err := a.Exec.ConfinePath(ctx, findPath)
	if err != nil {
		return "ERROR: " + err.Error()
	}
	// Constrained find: model-supplied values are single-quoted so no shell
	// metacharacters leak. Errors (permission denied) are dropped, standard
	// noise directories are pruned unless explicitly targeted, and the list
	// is deterministically sorted and capped so a huge tree can't flood ctx.
	const findCap = 200
	var cmd string
	if isAtOrUnderPrunedDir(findPath) {
		cmd = "find " + shellQuote(canonical) + " -type f -name " + shellQuote(args.Pattern) +
			fmt.Sprintf(" 2>/dev/null | LC_ALL=C sort | head -n %d", findCap)
	} else {
		cmd = "find " + shellQuote(canonical) +
			" \\( -type d \\( -name .git -o -name node_modules -o -name vendor -o -name .tmp \\) \\) -prune -o -type f -name " +
			shellQuote(args.Pattern) + fmt.Sprintf(" -print 2>/dev/null | LC_ALL=C sort | head -n %d", findCap)
	}
	out, err := a.Exec.RunShell(ctx, cmd)
	if err == nil && strings.TrimSpace(out) == "" {
		return "(no files found)"
	}
	if n := strings.Count(strings.TrimRight(out, "\n"), "\n") + 1; n >= findCap {
		out = strings.TrimRight(out, "\n") + fmt.Sprintf("\n… [capped at %d files — narrow the pattern or path]", findCap)
	}
	return formatResult(out, err)
}

// pathExists reports whether a path exists in the workspace. It returns false
// only when the path is positively confirmed not to exist (exec.ErrFileNotFound).
// Any other error (e.g. permission denied or timeout) returns true so the
// subsequent grep run can surface the genuine operational error.
func (a *App) pathExists(ctx context.Context, canonical string) bool {
	_, statErr := a.Exec.StatFile(ctx, canonical)
	if statErr == nil {
		return true
	}
	_, listErr := a.Exec.ListDir(ctx, canonical)
	if listErr == nil {
		return true
	}
	if stderrors.Is(statErr, exec.ErrFileNotFound) || stderrors.Is(listErr, exec.ErrFileNotFound) {
		if !stderrors.Is(statErr, context.Canceled) && !stderrors.Is(statErr, context.DeadlineExceeded) &&
			!stderrors.Is(listErr, context.Canceled) && !stderrors.Is(listErr, context.DeadlineExceeded) {
			return false
		}
	}
	return true
}

// handleSearchFiles searches file contents with a controlled grep command.
func (a *App) handleSearchFiles(ctx context.Context, tc proxy.ToolCall) string {
	var args struct {
		Pattern         string `json:"pattern"`
		Path            string `json:"path"`
		FilePattern     string `json:"file_pattern"`
		CaseInsensitive bool   `json:"case_insensitive"`
	}
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		return fmt.Sprintf("ERROR: could not parse arguments: %v", err)
	}
	if args.Pattern == "" {
		return "ERROR: pattern is required"
	}
	searchPath := args.Path
	if searchPath == "" {
		searchPath = "."
	}
	// This session's own spill and archive files live HOST-SIDE, where the
	// sandbox (and so grep) cannot see them: search them on the host. Only the
	// session's own toolcache/<chat>/ directory; any other path, including
	// another session's archive, goes through ConfinePath below as before.
	if cid := a.chatID(); wtools.OwnToolCachePath(cid, searchPath) {
		out, err := wtools.SearchHostCache(cid, searchPath, args.Pattern, args.FilePattern, args.CaseInsensitive)
		if err != nil {
			return formatResult("", err)
		}
		if out == "" {
			return "(no matches)"
		}
		return formatResult(out, nil)
	}
	// Confine the path to the workspace (P0-3: path confinement).
	canonical, err := a.Exec.ConfinePath(ctx, searchPath)
	if err != nil {
		return "ERROR: " + err.Error()
	}
	if searchPath != "." && searchPath != "" && !a.pathExists(ctx, canonical) {
		return a.formatFileNotFound(ctx, searchPath)
	}
	// Build a controlled grep command. All model-supplied values are
	// single-quoted so the model cannot inject shell metacharacters.
	// -I skips binary files so build artifacts and images do not flood
	// the result with unreadable matches.
	cmd := "grep -rn -I"
	if !isAtOrUnderPrunedDir(searchPath) {
		cmd += " --exclude-dir=.git --exclude-dir=node_modules --exclude-dir=vendor --exclude-dir=.tmp"
	}
	if args.CaseInsensitive {
		cmd += " -i"
	}
	if args.FilePattern != "" {
		cmd += " --include=" + shellQuote(args.FilePattern)
	}
	cmd += " -- " + shellQuote(args.Pattern) + " " + shellQuote(canonical)
	out, err := a.Exec.RunShell(ctx, cmd)
	// Interpret the exit code exactly rather than substring-matching the
	// error text: "exit status 1" is also a prefix of "exit status 127",
	// which would misreport a missing/failing grep as "(no matches)".
	if err == nil {
		return formatResult(out, nil)
	}
	// grep exits 1 with empty output only when it searched successfully and
	// found nothing. Anything else is a failed search: output collected
	// before the failure is kept, but flagged so it is not read as a
	// complete result. This fails closed — a status of 0 on a non-nil error
	// (only reachable through the textual fallback, since a real
	// *exec.ExitError never carries 0) must not be trusted as success.
	if code := shellExitCode(err); code == 1 && strings.TrimSpace(out) == "" {
		return "(no matches)"
	}
	// If grep exited with code 2, check whether the pattern itself is an invalid
	// regular expression (testing pattern against /dev/null). If it is, retry once
	// with fixed-string matching (grep -F). If the regex is valid, the exit status 2
	// is an operational error (permission, broken symlink, etc.) and is kept as incomplete.
	if code := shellExitCode(err); code == 2 {
		checkCmd := "grep -q -e " + shellQuote(args.Pattern) + " /dev/null"
		_, checkErr := a.Exec.RunShell(ctx, checkCmd)
		if shellExitCode(checkErr) == 2 {
			cmdF := strings.Replace(cmd, "grep -rn -I", "grep -rn -I -F", 1)
			outF, errF := a.Exec.RunShell(ctx, cmdF)
			if errF == nil && strings.TrimSpace(outF) != "" {
				return "(matched literally via -F)\n" + formatResult(outF, nil)
			}
			if shellExitCode(errF) == 1 && strings.TrimSpace(outF) == "" {
				return "(no matches; original regex was invalid, searched literally via -F)"
			}
			if errF != nil && strings.TrimSpace(outF) == "" {
				return formatResult(out, fmt.Errorf("invalid regular expression: %w", err))
			}
		}
	}
	return incompleteSearchResult(out, err)
}

// incompleteSearchResult renders a failed search that still produced output.
// The warning is placed immediately after the ERROR: prefix, ahead of the
// error text: CapToolResult keeps only the leading characters of an oversized
// result, so a marker placed anywhere later could be truncated away.
func incompleteSearchResult(out string, err error) string {
	const marker = "[search incomplete — matches may be missing]"
	if strings.TrimSpace(out) == "" {
		return formatResult(out, err)
	}
	// formatResult renders "ERROR: <err>\n<out>". Build the result directly
	// so ERROR: stays at position 0 (consumers detect it with HasPrefix) and
	// the marker is guaranteed to precede any variable-length error text.
	var b strings.Builder
	b.WriteString("ERROR: ")
	b.WriteString(marker)
	if err != nil {
		b.WriteString(" — ")
		b.WriteString(err.Error())
	}
	b.WriteString("\n")
	b.WriteString(strings.TrimRight(out, "\n"))
	return b.String()
}

// shellExitCode returns the process exit status carried by err, or -1 when
// err is not an exec.ExitError (or is nil).
func shellExitCode(err error) int {
	if err == nil {
		return -1
	}
	var ee *osexec.ExitError
	if stderrors.As(err, &ee) {
		return ee.ExitCode()
	}
	// Fall back to the textual form for executors that flatten the error.
	msg := err.Error()
	const prefix = "exit status "
	i := strings.LastIndex(msg, prefix)
	if i < 0 {
		return -1
	}
	n, perr := strconv.Atoi(strings.TrimSpace(msg[i+len(prefix):]))
	if perr != nil {
		return -1
	}
	return n
}

// handleWriteFile writes content to a file after confirmation and path confinement.
func (a *App) handleWriteFile(ctx context.Context, tc proxy.ToolCall) string {
	var args struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		return fmt.Sprintf("ERROR: could not parse arguments: %v", err)
	}
	if args.Path == "" {
		return "ERROR: path is required"
	}
	// Confine the path to the workspace (P0-3: path confinement).
	canonical, err := a.Exec.ConfinePath(ctx, args.Path)
	if err != nil {
		return "ERROR: " + err.Error()
	}
	preview := args.Content
	if len(preview) > 280 {
		preview = preview[:280] + "…"
	}
	detail := fmt.Sprintf("write_file %s (%d bytes) in %s\n--- content ---\n%s",
		args.Path, len(args.Content), a.Exec.Describe(), preview)
	if !a.Confirm("write_file", "Write file?", detail, false) {
		return "[declined by user]"
	}
	// Snapshot pre-edit state for restore (copy-on-first-write, edit-tier only).
	a.captureFileOriginal(ctx, canonical)
	out, err := a.Exec.WriteFile(ctx, canonical, args.Content)
	if err == nil && a.LSP != nil {
		a.LSP.NotifyChange(ctx, canonical)
	}
	if err == nil {
		a.recordFileChanged(canonical)
	}
	return formatResult(out, err)
}

// handleWriteBinaryFile decodes a base64-encoded string to raw bytes and writes
// them to a file. Used for binary data (images, PDFs, xlsx, executables) that
// cannot be represented as a JSON string for write_file.
//
// Sequence: parse → validate → ConfinePath → size pre-check → decode → size
// backstop → Confirm → snapshot → WriteFileBytes → LSP notify → record.
// Decoding happens BEFORE confirm so invalid base64 fails fast without a prompt
// and the confirm detail shows the true decoded byte count.
func (a *App) handleWriteBinaryFile(ctx context.Context, tc proxy.ToolCall) string {
	var args struct {
		Path          string `json:"path"`
		ContentBase64 string `json:"content_base64"`
	}
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		return fmt.Sprintf("ERROR: could not parse arguments: %v", err)
	}
	if args.Path == "" {
		return "ERROR: path is required"
	}
	if args.ContentBase64 == "" {
		return "ERROR: content_base64 is required"
	}
	// Confine the path to the workspace (P0-3: path confinement).
	canonical, err := a.Exec.ConfinePath(ctx, args.Path)
	if err != nil {
		return "ERROR: " + err.Error()
	}
	// Size limit: pre-check encoded length before allocating decoded buffer.
	// base64 expands by ~4/3, so encoded_len * 3/4 is the upper bound on decoded size.
	limit := int64(a.Cfg.MaxBinaryWriteBytes)
	if limit <= 0 {
		limit = 10 << 20 // 10 MB default safety net
	}
	// Strip whitespace/newlines that models often insert, then validate.
	cleaned := strings.Join(strings.Fields(args.ContentBase64), "")
	if cleaned == "" {
		return "ERROR: content_base64 is empty after stripping whitespace"
	}
	encodedLen := int64(len(cleaned))
	// Pre-check: encoded length * 3/4 must not exceed limit (upper bound on decoded).
	if encodedLen*3/4 > limit {
		return fmt.Sprintf(
			"ERROR: decoded content would exceed binary write limit of %.2f MB — content_base64 is %d chars (~%.2f MB decoded).",
			float64(limit)/(1<<20), encodedLen, float64(encodedLen*3/4)/(1<<20))
	}
	// Decode base64 (standard padded encoding).
	data, err := base64.StdEncoding.DecodeString(cleaned)
	if err != nil {
		return "ERROR: invalid base64 content_base64: " + err.Error()
	}
	// Backstop: verify exact decoded length against limit.
	if int64(len(data)) > limit {
		return fmt.Sprintf(
			"ERROR: decoded content (%d bytes) exceeds binary write limit of %.2f MB.",
			len(data), float64(limit)/(1<<20))
	}
	// Confirm with decoded size + sha256 (raw bytes are not useful to display).
	sum := sha256.Sum256(data)
	detail := fmt.Sprintf("write_binary_file %s (%d decoded bytes, sha256:%x) in %s",
		args.Path, len(data), sum, a.Exec.Describe())
	if !a.Confirm("write_binary_file", "Write binary file?", detail, false) {
		return "[declined by user]"
	}
	// Snapshot pre-edit state for restore (copy-on-first-write, edit-tier only).
	a.captureFileOriginal(ctx, canonical)
	out, err := a.Exec.WriteFileBytes(ctx, canonical, data)
	if err == nil && a.LSP != nil {
		// Only notify LSP for valid UTF-8 content. Binary files (non-UTF-8)
		// are not text documents and would corrupt LSP state if sent as
		// didChange text content. detectLanguage also filters non-code
		// extensions, but this is an extra guard for code-extension paths
		// that happen to contain binary data.
		if utf8.Valid(data) {
			a.LSP.NotifyChange(ctx, canonical)
		}
	}
	if err == nil {
		a.recordFileChanged(canonical)
	}
	return formatResult(out, err)
}

// handleSearxngSearch performs a SearXNG search and records grounding/cost.
func (a *App) handleSearxngSearch(ctx context.Context, tc proxy.ToolCall) string {
	var args struct {
		Query      string `json:"query"`
		Categories string `json:"categories"`
		TimeRange  string `json:"time_range"`
		Engines    string `json:"engines"`
	}
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		return fmt.Sprintf("ERROR: could not parse arguments: %v", err)
	}
	if args.Query == "" {
		return "ERROR: query is required"
	}
	result, urls := wtools.CallSearxng(a.Cfg.SearXngURL, args.Query, args.Categories, args.TimeRange, args.Engines)
	a.RecordSearchCost()
	for i, u := range urls {
		if i >= 5 {
			break
		}
		label := u
		label = Truncate(label, 79)
		a.addExternalGrounding(proxy.GroundingEntry{Type: "web", Label: label})
	}
	return result
}

// handleSearxngURLRead fetches a URL's content via SearXNG and records grounding.
func (a *App) handleSearxngURLRead(ctx context.Context, tc proxy.ToolCall) string {
	var args struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		return fmt.Sprintf("ERROR: could not parse arguments: %v", err)
	}
	result := wtools.FetchURL(args.URL)
	if !strings.HasPrefix(result, "ERROR:") {
		label := args.URL
		label = Truncate(label, 79)
		a.addExternalGrounding(proxy.GroundingEntry{Type: "web", Label: label})
	}
	return result
}

// handleDeleteFile deletes a file after confirmation and path confinement.
func (a *App) handleDeleteFile(ctx context.Context, tc proxy.ToolCall) string {
	var args struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		return fmt.Sprintf("ERROR: could not parse arguments: %v", err)
	}
	if args.Path == "" {
		return "ERROR: path is required"
	}
	canonical, err := a.Exec.ConfinePath(ctx, args.Path)
	if err != nil {
		return "ERROR: " + err.Error()
	}
	rel, _ := filepath.Rel(a.Exec.WorkspaceRoot(), canonical)
	detail := fmt.Sprintf("Delete file: %s\n  (%s)", rel, a.Exec.Describe())
	if !a.Confirm("delete_file", "Delete file?", detail, false) {
		return "[declined by user]"
	}
	// Snapshot pre-edit state for restore (copy-on-first-write, edit-tier only).
	a.captureFileOriginal(ctx, canonical)
	if err := a.Exec.DeletePath(ctx, canonical); err != nil {
		return "ERROR: " + err.Error()
	}
	a.recordFileChanged(canonical)
	return "deleted: " + rel
}

// handleMoveFile moves/renames a file after confirmation and dual path confinement.
func (a *App) handleMoveFile(ctx context.Context, tc proxy.ToolCall) string {
	var args struct {
		Src string `json:"src"`
		Dst string `json:"dst"`
	}
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		return fmt.Sprintf("ERROR: could not parse arguments: %v", err)
	}
	if args.Src == "" || args.Dst == "" {
		return "ERROR: src and dst are required"
	}
	canonSrc, err := a.Exec.ConfinePath(ctx, args.Src)
	if err != nil {
		return "ERROR: src — " + err.Error()
	}
	canonDst, err := a.Exec.ConfinePath(ctx, args.Dst)
	if err != nil {
		return "ERROR: dst — " + err.Error()
	}
	root := a.Exec.WorkspaceRoot()
	relSrc, _ := filepath.Rel(root, canonSrc)
	relDst, _ := filepath.Rel(root, canonDst)
	detail := fmt.Sprintf("Move: %s → %s\n  (%s)", relSrc, relDst, a.Exec.Describe())
	if !a.Confirm("move_file", "Move file?", detail, false) {
		return "[declined by user]"
	}
	// Snapshot pre-edit state for restore (both source and destination).
	a.captureFileOriginal(ctx, canonSrc)
	a.captureFileOriginal(ctx, canonDst)
	if err := a.Exec.MovePath(ctx, canonSrc, canonDst); err != nil {
		return "ERROR: " + err.Error()
	}
	a.recordFileChanged(canonSrc)
	a.recordFileChanged(canonDst)
	return fmt.Sprintf("moved: %s → %s", relSrc, relDst)
}

// handleRunBackground starts a background process with logging and a reaper goroutine.
func (a *App) handleRunBackground(ctx context.Context, tc proxy.ToolCall) string {
	var args struct {
		Command      string `json:"command"`
		Label        string `json:"label"`
		NotifyOnExit bool   `json:"notify_on_exit"`
	}
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		return fmt.Sprintf("ERROR: could not parse arguments: %v", err)
	}
	if args.Command == "" {
		return "ERROR: command is required"
	}
	// F6: signing enforcement guard (same as handleRunShell — a command
	// rejected there must not reach execution through run_background).
	if msg := a.signingBypassMsg(args.Command); msg != "" {
		return "ERROR: " + msg
	}
	if args.Label == "" {
		args.Label = "bg"
	}
	// Mark checkpoint — background processes may modify files outside the
	// file snapshot system's capture.
	a.markCheckpointShell()

	// Atomically reserve a background slot (J1, J6, J7).
	n, relSlot, err := a.acquireBgSlot(ctx)
	if err != nil {
		return "ERROR: maximum of 5 concurrent background processes reached — kill one first"
	}
	defer relSlot()

	// Use a flat path in /tmp (no subdirectory) for the log file. In Docker
	// mode the container's /tmp is a writable tmpfs, and the shell redirect
	// creates the file directly — no directory creation needed. A host-side
	// os.MkdirTemp would create a directory that doesn't exist inside the
	// container, causing the redirect to fail silently.
	logPath := a.bgLogPath(n)
	bgID := fmt.Sprintf("bg%d", n)
	detail := fmt.Sprintf("$ %s (background)\n  label=%s, log=%s\n  (%s)",
		args.Command, args.Label, logPath, a.Exec.Describe())
	if !a.Confirm("run_background", "Start background process?", detail, false) {
		// No counter rollback: IDs stay monotonic (no future bgN collision).
		return "[declined by user]"
	}
	// Detached path (hisn + flag on + capabilities): start a detached
	// exec instead of the setsid/nohup script. The `starting` record is
	// persisted BEFORE the CLI call (crash window closed by design).
	if de, ok := a.Exec.(exec.DetachedExecer); ok {
		return a.startDetachedBackground(ctx, de, args.Command, args.Label, args.NotifyOnExit, bgID)
	}
	wrapped, nonce := exec.WrapExitMarker(exec.UserCommand(ctx, a.Exec, args.Command), logPath)
	pid, pgid, err := a.Exec.StartBackground(ctx, wrapped, logPath)
	if err != nil {
		// No counter rollback: IDs stay monotonic (no future bgN collision).
		return "ERROR: " + err.Error()
	}
	done := make(chan struct{})
	entry := &bgEntry{
		id:           bgID,
		pid:          pid,
		pgid:         pgid,
		label:        args.Label,
		logPath:      logPath,
		exitNonce:    nonce,
		startedAt:    time.Now(),
		generation:   a.Exec.Generation(),
		done:         done,
		toolName:     "run_background",
		cmdDigest:    Truncate(args.Command, 80),
		originChatID: a.chatID(),
		notifyOnExit: args.NotifyOnExit,
	}
	// When notify_on_exit=true, register as pending async work so isIdle
	// returns true and the turn suspends until the job completes. The slot
	// is released by publishAsyncOp in the reaper. Must happen BEFORE the
	// reaper starts (race: a fast process could exit before registration).
	var bgAsyncOp *asyncOp
	if args.NotifyOnExit {
		op, reason := a.registerAsyncOp("run_background", Truncate(args.Command, 60))
		if reason == "full" {
			// No async slot available — degrade gracefully: start the job
			// but don't register it as pending async work. The agent will
			// need to poll read_process_log manually (same as default).
			entry.notifyOnExit = false
		} else if reason == "stopping" {
			// J2: Prevent orphaned background processes when registerAsyncOp rejects
			// during shutdown. Kill the newly spawned process group immediately.
			_ = a.Exec.KillPgid(ctx, pgid, 15)
			time.Sleep(50 * time.Millisecond)
			if a.probeProcessGroupAlive(ctx, pgid) {
				_ = a.Exec.KillPgid(ctx, pgid, 9)
			}
			a.removeBgLog(logPath)
			return "ERROR: session is shutting down — cannot start background process"
		} else {
			entry.asyncOp = op
			bgAsyncOp = op
			a.armShellWatchdog(op, a.bgShellTimeout())
		}
	}
	a.bgMu.Lock()
	entry.sessionGen = a.bgSessionGen
	a.bgProcs[bgID] = entry
	a.bgMu.Unlock()
	// a run_background job surfaces as a TUI tab (display-only).
	a.announceShellStart(bgID, entry)
	// Reaper goroutine: poll GROUP liveness and close done when the group
	// exits. This lets StopAllBackgroundProcs wait for clean shutdown without
	// a fixed sleep. Uses a background context — the process may outlive the
	// turn context that started it. On exit, emit the tab Done (display-only).
	// When notify_on_exit=true, also publish a completion notice to the async
	// inbox so a suspended turn resumes — zero polling, zero wasted tokens.
	safe.Go("bg-reaper", func() {
		bgCtx := context.Background()
		reaperStart := time.Now()
		const reaperMaxPoll = 24 * time.Hour
		for {
			// H7: Bound the reaper — check the 24h deadline BEFORE the
			// liveness probe so a blocked IsProcessGroupAlive can't
			// defeat the bound.
			if time.Since(reaperStart) >= reaperMaxPoll {
				close(done)
				// Release the async slot so a suspended turn doesn't wait
				// forever on a phantom active op. The watchdog (armed at
				// registration) should have already terminalized this op
				// long before 24h, but if it was somehow disabled or the
				// timer was stopped, this is the last-resort cleanup.
				a.bgMu.Lock()
				op := entry.asyncOp
				tabStarted := entry.tabStarted
				a.finishBgLocked(entry)
				a.bgMu.Unlock()
				a.trimBgFinished()
				if op != nil {
					a.cancelBgAsyncOp(op, bgID, "reaper abandoned after 24h")
				}
				// Close the TUI tab so it doesn't strand yellow & unclosable.
				if tabStarted {
					a.announceShellDone(bgID, entry, "abandoned after 24h (process group still alive)", "")
				}
				return
			}
			if !a.probeProcessGroupAlive(bgCtx, pgid) {
				close(done)
				// Read only the TAIL of the log (multi-GB safe); emit tab Done.
				statusLine, tail := a.shellTailPreview(entry)
				// Model notification: publish exactly once.
				// publishBgCompletion BEFORE announceShellDone —
				// the slot release must not be blocked by UI delivery.
				a.bgMu.Lock()
				staleSession := entry.sessionGen != a.bgSessionGen
				notify := !staleSession && entry.notifyOnExit && !entry.notified
				if notify {
					entry.notified = true
				}
				op := entry.asyncOp
				a.bgMu.Unlock()
				if notify && op != nil {
					a.publishBgCompletion(op, bgID, entry, statusLine, tail)
				}
				a.announceShellDone(bgID, entry, statusLine+"\n"+tail, "")
				// H7: Remove the entry from the registry on natural exit.
				a.bgMu.Lock()
				a.finishBgLocked(entry)
				a.bgMu.Unlock()
				a.trimBgFinished()
				return
			}
			time.Sleep(200 * time.Millisecond)
		}
	})
	_ = bgAsyncOp // used via entry.asyncOp in the reaper
	if args.NotifyOnExit && entry.notifyOnExit {
		return fmt.Sprintf("id: %s\npid: %d\nlog: %s\nlabel: %s\nnotify: enabled — you will be notified when it finishes; use read_process_log(%s) to poll, kill_process(%s) to stop", bgID, pid, logPath, args.Label, bgID, bgID)
	}
	return fmt.Sprintf("id: %s\npid: %d\nlog: %s\nlabel: %s", bgID, pid, logPath, args.Label)
}

// handleKillProcess kills a background process by ID with SIGTERM→SIGKILL escalation.
func (a *App) handleKillProcess(ctx context.Context, tc proxy.ToolCall) string {
	var args struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		return fmt.Sprintf("ERROR: could not parse arguments: %v", err)
	}
	a.bgMu.RLock()
	entry, ok := a.bgProcs[args.ID]
	a.bgMu.RUnlock()
	if !ok {
		if a.finishedBg(args.ID) != nil {
			return fmt.Sprintf("[%s] already exited", args.ID)
		}
		return a.missingBgMessage(args.ID)
	}
	if entry.generation != a.Exec.Generation() {
		a.bgMu.Lock()
		delete(a.bgProcs, args.ID) // logs died with the old executor: nothing to retain
		asyncOp := entry.asyncOp
		a.bgMu.Unlock()
		if asyncOp != nil {
			a.cancelBgAsyncOp(asyncOp, args.ID, "process lost (container restarted)")
		}
		return fmt.Sprintf("[%s] process lost (container restarted)", args.ID)
	}
	detail := fmt.Sprintf("kill_process %s (%s) pgid=%d\n  (%s)", args.ID, entry.label, entry.pgid, a.Exec.Describe())
	if entry.detachedExec != nil {
		rec := entry.detachedExec
		detail = fmt.Sprintf("kill_process %s (%s) exec_id=%s\n  (%s)", args.ID, entry.label, rec.ExecID, a.Exec.Describe())
	}
	if !a.Confirm("kill_process", "Kill background process?", detail, false) {
		return "[declined by user]"
	}
	if ctx.Err() != nil {
		a.bgMu.Lock()
		asyncOp := entry.asyncOp
		tabStarted := entry.tabStarted
		a.bgMu.Unlock()
		if asyncOp != nil {
			a.cancelBgAsyncOp(asyncOp, args.ID, "kill_process cancelled: "+ctx.Err().Error())
		}
		if tabStarted {
			a.announceShellDone(args.ID, entry, "kill_process cancelled: "+ctx.Err().Error(), "kill_process cancelled: "+ctx.Err().Error())
		}
		return "ERROR: kill_process cancelled: " + ctx.Err().Error()
	}
	if entry.detachedExec != nil {
		// Detached kill: exec-signal TERM, 5s poll of exec-status, then
		// exec-signal KILL — the same escalation as SIGTERM→SIGKILL.
		a.bgMu.Lock()
		entry.notifyOnExit = false
		entry.detachedSignalled = true
		asyncOp := entry.asyncOp
		tabStarted := entry.tabStarted
		a.bgMu.Unlock()
		de, _ := a.Exec.(exec.DetachedExecer)
		rec := entry.detachedExec
		_ = de.DetachedSignal(ctx, rec.ExecID, rec.Incarnation, "TERM")
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				// J3: Guaranteed asyncOp cleanup on cancellation so asyncActive doesn't leak.
				if asyncOp != nil {
					a.cancelBgAsyncOp(asyncOp, args.ID, "kill_process cancelled: "+ctx.Err().Error())
				}
				if tabStarted {
					a.announceShellDone(args.ID, entry, "kill_process cancelled: "+ctx.Err().Error(), "kill_process cancelled: "+ctx.Err().Error())
				}
				return "ERROR: kill_process cancelled: " + ctx.Err().Error()
			case <-time.After(200 * time.Millisecond):
			}
			running, _, err := de.DetachedStatus(ctx, rec.ExecID, rec.Incarnation)
			if err == nil && !running {
				a.bgMu.Lock()
				a.retireBgLocked(args.ID)
				a.bgMu.Unlock()
				a.trimBgFinished()
				if asyncOp != nil {
					a.cancelBgAsyncOp(asyncOp, args.ID, "killed (SIGTERM)")
				}
				if tabStarted {
					a.announceShellDone(args.ID, entry, "terminated (SIGTERM)", "terminated (SIGTERM)")
				}
				return fmt.Sprintf("[%s] terminated (SIGTERM)", args.ID)
			}
		}
		_ = de.DetachedSignal(ctx, rec.ExecID, rec.Incarnation, "KILL")
		// J9: verify actual termination rather than unconditionally reporting killed
		killDeadline := time.Now().Add(2 * time.Second)
		termVerified := false
		for time.Now().Before(killDeadline) {
			running, _, err := de.DetachedStatus(ctx, rec.ExecID, rec.Incarnation)
			if err == nil && !running {
				termVerified = true
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		a.bgMu.Lock()
		a.retireBgLocked(args.ID)
		a.bgMu.Unlock()
		a.trimBgFinished()
		if asyncOp != nil {
			a.cancelBgAsyncOp(asyncOp, args.ID, "killed (SIGKILL after 5s timeout)")
		}
		if tabStarted {
			a.announceShellDone(args.ID, entry, "killed (SIGKILL after 5s timeout)", "killed (SIGKILL after 5s timeout)")
		}
		if !termVerified {
			return fmt.Sprintf("[%s] kill signal sent (SIGKILL after 5s timeout), process status unverified", args.ID)
		}
		return fmt.Sprintf("[%s] killed (SIGKILL after 5s timeout)", args.ID)
	}
	if !a.probeProcessGroupAlive(ctx, entry.pgid) {
		a.bgMu.Lock()
		a.retireBgLocked(args.ID)
		// Capture and clear the async op so the reaper won't double-publish.
		asyncOp := entry.asyncOp
		entry.notifyOnExit = false
		tabStarted := entry.tabStarted
		a.bgMu.Unlock()
		a.trimBgFinished()
		if asyncOp != nil {
			a.cancelBgAsyncOp(asyncOp, args.ID, "already exited")
		}
		if tabStarted {
			a.announceShellDone(args.ID, entry, "already exited", "")
		}
		return fmt.Sprintf("[%s] already exited", args.ID)
	}
	// an intentional kill must not produce a completion notice —
	// disarm before signalling so the reaper (which races this path) stays
	// silent even if it observes the exit first.
	a.bgMu.Lock()
	entry.notifyOnExit = false
	asyncOp := entry.asyncOp
	tabStarted := entry.tabStarted
	a.bgMu.Unlock()
	_ = a.Exec.KillPgid(ctx, entry.pgid, 15) // SIGTERM
	// Wait up to 5s for the GROUP to exit, then SIGKILL. Group check (not the
	// leader pid): since the leader is the exit-marker wrapper shell,
	// which can die to SIGTERM while a signal-ignoring child survives.
	// The lock is NOT held during this wait — see bgMu comment.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			// J3: Guaranteed asyncOp cleanup on cancellation so asyncActive doesn't leak.
			if asyncOp != nil {
				a.cancelBgAsyncOp(asyncOp, args.ID, "kill_process cancelled: "+ctx.Err().Error())
			}
			if tabStarted {
				a.announceShellDone(args.ID, entry, "kill_process cancelled: "+ctx.Err().Error(), "kill_process cancelled: "+ctx.Err().Error())
			}
			return "ERROR: kill_process cancelled: " + ctx.Err().Error()
		case <-time.After(200 * time.Millisecond):
		}
		if !a.probeProcessGroupAlive(ctx, entry.pgid) {
			a.bgMu.Lock()
			a.retireBgLocked(args.ID)
			a.bgMu.Unlock()
			a.trimBgFinished()
			if asyncOp != nil {
				a.cancelBgAsyncOp(asyncOp, args.ID, "killed (SIGTERM)")
			}
			if tabStarted {
				a.announceShellDone(args.ID, entry, "terminated (SIGTERM)", "terminated (SIGTERM)")
			}
			return fmt.Sprintf("[%s] terminated (SIGTERM)", args.ID)
		}
	}
	_ = a.Exec.KillPgid(ctx, entry.pgid, 9) // SIGKILL
	// J9: verify actual termination rather than unconditionally reporting killed
	killDeadline := time.Now().Add(2 * time.Second)
	termVerified := false
	for time.Now().Before(killDeadline) {
		if !a.probeProcessGroupAlive(ctx, entry.pgid) {
			termVerified = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	a.bgMu.Lock()
	a.retireBgLocked(args.ID)
	a.bgMu.Unlock()
	a.trimBgFinished()
	if asyncOp != nil {
		a.cancelBgAsyncOp(asyncOp, args.ID, "killed (SIGKILL after 5s timeout)")
	}
	if tabStarted {
		a.announceShellDone(args.ID, entry, "killed (SIGKILL after 5s timeout)", "killed (SIGKILL after 5s timeout)")
	}
	if !termVerified {
		return fmt.Sprintf("[%s] kill signal sent (SIGKILL after 5s timeout), process group still alive", args.ID)
	}
	return fmt.Sprintf("[%s] killed (SIGKILL after 5s timeout)", args.ID)
}

// missingBgMessage is the error for an id that is in neither bgProcs nor
// bgFinished: "evicted" for a retained job whose log was dropped, otherwise the
// id was never started (declined and failed launches also consume ids).
func (a *App) missingBgMessage(id string) string {
	a.bgMu.RLock()
	_, evicted := a.bgEvicted[id]
	a.bgMu.RUnlock()
	if evicted {
		return fmt.Sprintf("ERROR: background job %s was evicted — finished-job logs are kept for the rest of the chat, bounded to the last %d jobs / %d MiB (oldest first)", id, bgFinishedMaxJobs, bgFinishedMaxBytes>>20)
	}
	return fmt.Sprintf("ERROR: no background process with id %q", id)
}

// handleReadProcessLog reads the tail of a background process's log file. It
// also serves finished jobs retained in bgFinished (T2): their status is
// "exited (code N)" from the exit marker.
func (a *App) handleReadProcessLog(ctx context.Context, tc proxy.ToolCall) string {
	var args struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		return fmt.Sprintf("ERROR: could not parse arguments: %v", err)
	}
	// Look the entry up (running or retained) and take a read reference in the
	// same critical section: eviction cannot delete the log under this read,
	// whichever state the job is in.
	a.bgMu.Lock()
	entry := a.pinBgLocked(args.ID)
	finished := entry != nil && a.bgProcs[args.ID] != entry
	a.bgMu.Unlock()
	if entry == nil {
		return a.missingBgMessage(args.ID)
	}
	defer a.unpinBg(entry)
	if entry.generation != a.Exec.Generation() {
		a.bgMu.Lock()
		delete(a.bgProcs, args.ID) // logs died with the old executor: nothing to retain
		asyncOp := entry.asyncOp
		a.bgMu.Unlock()
		if asyncOp != nil {
			a.cancelBgAsyncOp(asyncOp, args.ID, "process lost (container restarted)")
		}
		return fmt.Sprintf("[%s] process lost (container restarted)", args.ID)
	}
	alive := false
	status := "running"
	const maxLogBytes = 8 * 1024
	if entry.detachedExec != nil {
		// Detached entries have no log file or pgid: status via exec-status,
		// output via exec-output (both capped by the 8KB read cap below).
		rec := entry.detachedExec
		if d, ok := a.Exec.(exec.DetachedExecer); ok {
			running, code, err := d.DetachedStatus(ctx, rec.ExecID, rec.Incarnation)
			if err != nil {
				status = "exited (code unknown)"
			} else if running {
				status = "running"
			} else {
				status = fmt.Sprintf("exited (code %d)", code)
			}
			body, next, base, total, rotatedAway, err := d.DetachedOutputWindow(ctx, rec.ExecID, rec.Incarnation, 0, maxLogBytes)
			if err != nil {
				body = "(output not yet available)"
			} else if rotatedAway && base > 0 {
				body = fmt.Sprintf("[detached output rotated: the earliest %d byte(s) were lost; showing bytes %d-%d of %d]\n%s", base, next-int64(len(body)), next, total, body)
			}
			header := fmt.Sprintf("[%s %s] %s exec_id=%s\n", args.ID, entry.label, status, rec.ExecID)
			result := header + body
			if len(result) > maxLogBytes+256 {
				result = result[:maxLogBytes+256]
			}
			return result
		}
	} else {
		alive = !finished && a.probeProcessGroupAlive(ctx, entry.pgid)
		if !alive {
			status = "exited"
		}
	}
	tail, err := a.Exec.ReadFileTail(ctx, entry.logPath, maxLogBytes)
	if err != nil {
		header := fmt.Sprintf("[%s %s] %s pid=%d\n", args.ID, entry.label, status, entry.pid)
		return header + "(log not yet available)"
	}
	// Exit-code recovery (follow-up): exited processes carry the
	// wrapper's marker at the end of the log — parse it, strip it from the
	// shown tail, and surface the code in the status line.
	if !alive {
		if cleaned, code, known := exec.ParseExitMarker(tail, entry.exitNonce); known {
			tail = cleaned
			status = fmt.Sprintf("exited (code %d)", code)
		} else {
			status = "exited (code unknown)"
		}
	}
	header := fmt.Sprintf("[%s %s] %s pid=%d\n", args.ID, entry.label, status, entry.pid)
	// Enforce hard cap: header + tail must not exceed 8KB + small overhead.
	result := header + tail
	if len(result) > maxLogBytes+256 {
		result = result[:maxLogBytes+256]
	}
	return result
}

// handleDispatchSubagent dispatches a single subagent sequentially.
func (a *App) handleDispatchSubagent(ctx context.Context, tc proxy.ToolCall) string {
	var args struct {
		Task       string   `json:"task"`
		Capability string   `json:"capability"`
		Model      string   `json:"model"`
		Class      string   `json:"class"`
		Files      []string `json:"files"`
	}
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		return fmt.Sprintf("ERROR: could not parse arguments: %v", err)
	}
	if strings.TrimSpace(args.Task) == "" {
		return "ERROR: task is required"
	}
	if args.Class == "" {
		return "ERROR: class is required (read|search|edit|verify)"
	}
	if !wtools.ValidSubagentClass(args.Class) {
		return fmt.Sprintf("ERROR: unknown class %q — valid values: %q, %q, %q, %q",
			args.Class, wtools.SubagentClassRead, wtools.SubagentClassSearch, wtools.SubagentClassEdit, wtools.SubagentClassVerify)
	}
	// Normalize capability: empty = discovery (the default, golden no-op).
	capability := args.Capability
	if capability == "" {
		capability = wtools.CapabilityDiscovery
	}
	if !wtools.ValidCapability(capability) {
		return fmt.Sprintf("ERROR: unknown capability %q — valid values: %q (default), %q, %q",
			args.Capability, wtools.CapabilityDiscovery, wtools.CapabilityEdit, wtools.CapabilityTools)
	}
	// Resolve the model alias against the available model list. This lets the
	// caller use short names like "fable" instead of "anthropic/claude-fable-5".
	// Returns the exact model name if matched, or an error with available models.
	// Passthrough when no model list is available (endpoint without /v1/ilm/models).
	resolvedModel := args.Model
	if args.Model != "" && args.Model != "inherit" {
		modelList := a.ModelListLocked()
		resolved, err := resolveModelAlias(args.Model, modelList)
		if err != nil {
			return fmt.Sprintf("ERROR: %v", err)
		}
		resolvedModel = resolved
	}
	// Consent gate: edit capability requires the session to have write consent.
	// This deliberately mirrors the parent's own write predicate: in /auto
	// mode (AutoApprove=true), write_file/edit_file/delete_file/move_file
	// auto-approve via SuspendAuto (they are not classified as "destructive"
	// by IsDestructiveShell, which only covers run_shell/run_background).
	// AllowDestructive and AllowReads are NOT consulted for these tools —
	// the parent's write gate is AutoApprove alone (see tuiConfirmer in
	// commands.go, headlessConfirmer at run.go, and SuspendAuto in commands.go
	// which returns "" for all four
	// edit-category tools). Without AutoApprove the parent's confirmer
	// would prompt for each write; a child cannot prompt, so edit dispatch
	// is rejected. Do not silently downgrade to discovery — a silent
	// downgrade produces a child that "completes" without doing the work,
	// which is a fabricated success.
	// INVARIANT: child may write iff parent may write. If the parent's write
	// predicate ever changes (e.g. a new consent bool is added), this gate
	// MUST be updated to match — the two must move together.
	if capability == wtools.CapabilityEdit && a.writerActive() {
		return "ERROR: edit subagents are disabled while the writer role is active — use write(spec, files, checks) or revise(notes) instead."
	}
	if capability == wtools.CapabilityEdit && !a.Consent().AutoApprove {
		return "ERROR: edit capability requires /auto or --auto (session write consent). " +
			"Re-dispatch with capability \"discovery\" (the default) for read-only research."
	}
	// Consent gate: tools capability also requires /auto or --auto. The tools
	// tier exposes MCP/LSP/web search to unattended children with no per-call
	// confirm gate. The user's config (SubagentMCPServers allowlist) is the
	// consent surface for which servers are exposed; /auto is the session-level
	// trust that the agent may call them without prompting. This mirrors the
	// edit tier pattern: consent at dispatch, not per-call.
	if capability == wtools.CapabilityTools && !a.Consent().AutoApprove {
		return "ERROR: tools capability requires /auto or --auto (session consent for external tool access). " +
			"Re-dispatch with capability \"discovery\" (the default) for read-only research."
	}
	fmt.Fprintln(a.Out, Dim("· subagent: "+Truncate(args.Task, 60)))
	subChatID := NewChatID()
	// Backend resolution only applies when the child's resolved endpoint is
	// kind ilm-proxy; for kind openai there is no backend-routing concept to
	// resolve, so skip it entirely rather than compute an inert value.
	subBackend := a.resolveSubagentBackendForEndpoint(a.resolvedSubagentEndpointKind())
	a.ensureSubagentLimitsCache()
	// Consent gate BEFORE the start event: a declined dispatch never opens
	// a TUI tab. This is the sequential path; the parallel block path runs
	// ensureSubagentConsent once for the whole block in its prepare phase.
	if !a.ensureSubagentConsent(subBackend) {
		return declinedSubagentSummary(args.Task, subBackend).Render()
	}
	a.prepareSubagentReaderConsent()
	// Resolve the effective display model for the SubagentStartMsg: per-call
	// model if set, otherwise the session-global resolved model.
	displayModel := a.resolvedSubagentDisplayModel()
	if resolvedModel != "" && resolvedModel != "inherit" {
		displayModel = resolvedModel
	}
	a.sendEvent(SubagentStartMsg{
		Task:       args.Task,
		ChatID:     subChatID,
		Backend:    subBackend,
		Capability: capability,
		Model:      displayModel,
		ToolNames:  a.subagentToolNames(capability),
	})
	if capability == wtools.CapabilityDiscovery {
		// Phase 1: a single DISCOVERY dispatch goes async. Reserve the
		// slot on the turn goroutine; the child runs on a detached worker; the
		// summary is injected into context at the next drain. This keeps the
		// sequential read-only path non-blocking like the batch path.
		block := []proxy.ToolCall{tc}
		jobs := []subagentJob{{Index: 0, Task: args.Task, ChatID: subChatID, Capability: capability, Model: resolvedModel, Class: args.Class, Files: args.Files}}
		results, ok := a.queueAsyncDiscoveryBlock(block, jobs, subBackend)
		if ok {
			return results[0]
		}
		// Refused — explicit rejection, never silent sync fallback.
		return results[0]
	}
	// Sequential path: the dispatch begins immediately, no queue wait.
	a.sendEvent(SubagentActiveMsg{ChatID: subChatID})
	summary, grounding, ctxSize, usedBackend, costRows, filesChanged := a.dispatchTracked(ctx, args.Task, subagentProgressOut(a, subChatID), subBackend, capability, resolvedModel, args.Class, args.Files, subChatID)
	// Early display-only completion event: emitted at child return, before
	// the cost fold, keeping the parallel and sequential paths symmetric.
	// SubagentDoneMsg below remains the authoritative event carrying the
	// folded state; the TUI treats it as idempotent finalization of a tab
	// that may already be visually done via this earlier event.
	a.sendSubagentFinished(subChatID, subagentJobResult{
		Summary:      summary,
		CostRows:     costRows,
		FilesChanged: filesChanged,
	})
	// Cost fold happens HERE — the caller's side of the goroutine boundary,
	// where parent-state mutation is already safe — never inside
	// dispatchSubagent. The child's fresh CostTracker never touches a.Costs
	// directly; this is the only place its rows are merged in.
	subagentCostUSD := foldSubagentCost(a.Costs, costRows)
	a.addReaderCalls(summary.ReaderCalls)
	doneErr := subagentDoneErr(summary)
	a.sendEvent(SubagentDoneMsg{
		ChatID:       subChatID,
		Grounding:    grounding,
		CtxSize:      ctxSize,
		HardMaxBytes: subagentHardMaxBytes,
		UsedBackend:  usedBackend,
		CostUSD:      subagentCostUSD,
		FilesChanged: filesChanged,
		Err:          doneErr,
	})

	// Part C: durable summary persistence. Write the full structured summary
	// to disk under the PARENT's chatID (which is valid, unlike the subagent's
	// ephemeral chatID). The in-context result carries a breadcrumb path so
	// the parent's compaction can dissolve the body without losing the
	// findings — the main agent can read_file the path to recover detail.
	fullJSON := summary.Render()
	result := fullJSON
	var spillPath string
	if p := wtools.SpillToCache(a.chatID(), "dispatch_subagent", fullJSON); p != "" {
		spillPath = p
	}
	// Append the mechanical files_changed list (ground truth) for edit-tier
	// children. When the model's self-reported files_changed disagrees with
	// the mechanical record, render both with the discrepancy noted.
	if len(filesChanged) > 0 {
		result += renderFilesChanged(summary.FilesChanged, filesChanged)
	}
	// The summary-spill marker goes LAST (trailing-marker recovery must
	// find it — see renderSubagentResult).
	if spillPath != "" {
		result += fmt.Sprintf("\n[subagent summary at: %s]", spillPath)
	}

	// Loud warning on exhaustion — not a dim tool-line. The main agent must
	// know the subagent ran out of budget so it can re-dispatch narrower or
	// follow up on a strictly smaller scope, rather than trusting potentially-incomplete findings.
	if summary.Notice != "" {
		a.printSubagentNotice(summary.Notice)
	} else if summary.Status == "incomplete" {
		fmt.Fprintln(a.Out, Yellow("⚠ subagent ran out of budget on task: "+Truncate(args.Task, 80)))
		fmt.Fprintln(a.Out, Yellow("  partial findings returned — a follow-up must cover a strictly smaller scope; the harness refuses identical re-dispatch"))
	}
	return result
}

// handleDispatchSubagents dispatches multiple subagents concurrently via the
// parallel block runner.
func (a *App) handleDispatchSubagents(ctx context.Context, tc proxy.ToolCall) string {
	// Batch front-end onto the same fan-out core as the per-turn contiguous
	// block path: explicit, observable parallelism under one tool_call_id.
	var args struct {
		Tasks      []string `json:"tasks"`
		Capability string   `json:"capability"`
		Model      string   `json:"model"`
		Class      string   `json:"class"`
		Files      []string `json:"files"`
	}
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		return fmt.Sprintf("ERROR: could not parse arguments: %v", err)
	}
	if len(args.Tasks) == 0 {
		return "ERROR: tasks is required (1–8 discovery objectives)"
	}
	if args.Class == "" {
		return "ERROR: class is required (read|search|edit|verify)"
	}
	if !wtools.ValidSubagentClass(args.Class) {
		return fmt.Sprintf("ERROR: unknown class %q — valid values: %q, %q, %q, %q",
			args.Class, wtools.SubagentClassRead, wtools.SubagentClassSearch, wtools.SubagentClassEdit, wtools.SubagentClassVerify)
	}
	const maxBatchTasks = 8
	if len(args.Tasks) > maxBatchTasks {
		return fmt.Sprintf("ERROR: too many tasks (%d) — maximum is %d per batch", len(args.Tasks), maxBatchTasks)
	}
	for i, task := range args.Tasks {
		if strings.TrimSpace(task) == "" {
			return fmt.Sprintf("ERROR: task %d is empty", i+1)
		}
	}
	// Normalize capability: empty = discovery (the default, golden no-op).
	capability := args.Capability
	if capability == "" {
		capability = wtools.CapabilityDiscovery
	}
	if !wtools.ValidCapability(capability) {
		return fmt.Sprintf("ERROR: unknown capability %q — valid values: %q (default), %q, %q",
			args.Capability, wtools.CapabilityDiscovery, wtools.CapabilityEdit, wtools.CapabilityTools)
	}
	// Resolve the model alias against the available model list (same as the
	// sequential handler). Lets the caller use short names like "fable".
	resolvedModel := args.Model
	if args.Model != "" && args.Model != "inherit" {
		modelList := a.ModelListLocked()
		resolved, err := resolveModelAlias(args.Model, modelList)
		if err != nil {
			return fmt.Sprintf("ERROR: %v", err)
		}
		resolvedModel = resolved
	}
	// Consent gate (same as sequential path).
	if capability == wtools.CapabilityEdit && a.writerActive() {
		return "ERROR: edit subagents are disabled while the writer role is active — use write(spec, files, checks) or revise(notes) instead."
	}
	if capability == wtools.CapabilityEdit && !a.Consent().AutoApprove {
		return "ERROR: edit capability requires /auto or --auto (session write consent). " +
			"Re-dispatch with capability \"discovery\" (the default) for read-only research."
	}
	// Consent gate: tools capability also requires /auto (same as edit).
	if capability == wtools.CapabilityTools && !a.Consent().AutoApprove {
		return "ERROR: tools capability requires /auto or --auto (session consent for external tool access). " +
			"Re-dispatch with capability \"discovery\" (the default) for read-only research."
	}
	// Reuse the block runner: build synthetic single-task calls so Phase
	// A→B→C runs identically; then aggregate into one JSON array result.
	block := make([]proxy.ToolCall, len(args.Tasks))
	for i, task := range args.Tasks {
		taskJSON, _ := json.Marshal(struct {
			Task       string   `json:"task"`
			Capability string   `json:"capability"`
			Model      string   `json:"model"`
			Class      string   `json:"class"`
			Files      []string `json:"files"`
		}{task, capability, resolvedModel, args.Class, args.Files})
		block[i] = proxy.ToolCall{
			ID:       fmt.Sprintf("%s-b%d", tc.ID, i),
			Function: proxy.FunctionCall{Name: "dispatch_subagent", Arguments: string(taskJSON)},
		}
	}
	results := a.runParallelSubagentBlock(ctx, block)
	agg, err := json.Marshal(results)
	if err != nil {
		return fmt.Sprintf("ERROR: could not aggregate results: %v", err)
	}
	return string(agg)
}

// handleLSPReadOnly dispatches read-only LSP code-intelligence tools.
func (a *App) handleLSPReadOnly(ctx context.Context, tc proxy.ToolCall) string {
	if a.LSP == nil {
		return "[lsp: LSP is not enabled. Configure lsp_enabled in config.]"
	}
	return a.LSP.HandleLSPReadOnly(ctx, tc.Function.Name, tc.Function.Arguments)
}

// handleBrowserTool dispatches headless browser tools (navigate, screenshot,
// viewport, click, eval, text, html, reduced_motion). Read-only/interactive —
// no confirmation needed (the browser runs as a child of the wakil process).
func (a *App) handleBrowserTool(ctx context.Context, tc proxy.ToolCall) string {
	if a.Browser == nil {
		return "[browser: browser tools are not enabled. Configure browser_enabled in config.]"
	}
	return a.Browser.HandleToolCall(ctx, tc.Function.Name, tc.Function.Arguments)
}

// handleMCPTool routes an MCP namespaced tool call through the MCP manager.
func (a *App) handleMCPTool(ctx context.Context, tc proxy.ToolCall) string {
	name := tc.Function.Name
	// MCP tool — namespaced as "{server}__{tool}".
	// URL extraction from arbitrary MCP result payloads would require a fragile
	// scraper; emit one opaque provenance entry per successful call instead.
	if a.MCP != nil && strings.Contains(name, mcpNS) {
		serverName, toolName, _ := strings.Cut(name, mcpNS)
		// Serialize mutating MCP calls across parallel children: acquire
		// subagentMCPMu when the tool looks mutating (not classified as read
		// by IsMCPReadTool). This is defense-in-depth against parallel races
		// on external APIs (e.g. two children creating duplicate cards).
		// IsMCPReadTool is a hint here, not a security boundary — the
		// allowlist (SubagentMCPServers) is the security boundary.
		if !IsMCPReadTool(toolName) {
			subagentMCPMu.Lock()
			defer subagentMCPMu.Unlock()
		}
		result := a.MCP.CallTool(ctx, name, tc.Function.Arguments, a.Confirm, a.Consent().AllowReads)
		// Record the external action for audit (tools-tier children only;
		// nil-safe for the parent and other tiers).
		status := "ok"
		if strings.HasPrefix(result, "ERROR:") || result == "[declined by user]" {
			status = "error"
		}
		a.recordExternalAction(serverName, toolName, status)
		if !strings.HasPrefix(result, "ERROR:") && result != "[declined by user]" {
			label := Truncate(name+" result", 79)
			a.addExternalGrounding(proxy.GroundingEntry{Type: "web", Label: label})
		}
		return result
	}
	return fmt.Sprintf("ERROR: unknown tool %q", name)
}

// ownArchiveListRefusal is the answer of list_dir and find_files for a path in
// this session's own toolcache directory (spill and collapse-archive files).
// Those files are host-side and the sandbox cannot list them, so the call is
// refused — but with a message that names the tools that DO work, not the
// path-confinement error, which would read as "unreachable, stop" and feed the
// confinement breaker. Returns "" for any other path.
func (a *App) ownArchiveListRefusal(tool, path string) string {
	if !wtools.OwnToolCachePath(a.chatID(), path) {
		return ""
	}
	return "ERROR: " + tool + " cannot list this session's archive directory (host-side files the sandbox cannot see). " +
		"Use read_file on the exact archive path from the note (with offset/limit), or search_files with a pattern on it."
}
