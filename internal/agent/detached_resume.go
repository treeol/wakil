package agent

// Block 3: restart and resume. After a Wakil restart or /resume, every
// stored detached exec is re-checked with exec-status:
//
//   - still running → reattach (status, output, wait work again via a
//     fresh bgEntry in the registry — the record itself is unchanged);
//   - finished → report the exit code and output ONCE (into the
//     persisted transcript AND marked terminal in the same SaveSession,
//     so a report that fires before the user quits is never lost and
//     never repeated);
//   - session gone → report the command as lost, once, then terminal.
//
// A record whose state is already terminal is never re-reported.

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/treeol/wakil/internal/exec"
	"github.com/treeol/wakil/internal/proxy"
)

// ResumeDetached re-checks every non-terminal detached record against
// the live hisn session and reports/reattaches each exactly once. It is
// called after InstallSession (Block 3). A nil DetachedExecer (flag off
// / docker / old hisn) means every record is reported lost with its
// command: the executor that could reattach them no longer offers the
// capability.
func (a *App) ResumeDetached() {
	a.bgMu.RLock()
	recs := make([]*DetachedExecRecord, 0, len(a.detachedRecs))
	for _, rec := range a.detachedRecs {
		if rec != nil && !isDetachedTerminal(rec.State) {
			recs = append(recs, rec)
		}
	}
	a.bgMu.RUnlock()
	if len(recs) == 0 {
		return
	}
	de, ok := a.Exec.(exec.DetachedExecer)
	for _, rec := range recs {
		if !ok || de == nil {
			a.reportDetachedLost(rec, "the executor no longer offers detached exec")
			continue
		}
		// Mashūra F4: never probe a session that replaced the exec's own.
		// A SessionID on the record that disagrees with the ambient
		// session means this executor cannot see this exec at all.
		if sessionID := detachedSessionID(de); rec.SessionID != "" && sessionID != "" && rec.SessionID != sessionID {
			a.reportDetachedLost(rec, "exec belongs to session "+rec.SessionID+" (current session is "+sessionID+")")
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		running, exitCode, err := de.DetachedStatus(ctx, rec.ExecID, rec.Incarnation)
		cancel()
		if err != nil {
			if isTerminalProbeReason(err) {
				a.reportDetachedLost(rec, err.Error())
			} else {
				a.reattachDetached(de, rec)
			}
			continue
		}
		if running {
			a.reattachDetached(de, rec)
			continue
		}
		// Finished while away: report exit code + output once.
		a.reportDetachedFinished(rec, exitCode)
	}
}

// reattachDetached puts a still-running exec back in the live registry
// so status, output and wait work again. The durable record is
// unchanged (its identity is what re-attach works from).
func (a *App) reattachDetached(de exec.DetachedExecer, rec *DetachedExecRecord) {
	a.bgMu.Lock()
	if a.bgProcs[rec.ID] != nil {
		a.bgMu.Unlock()
		return
	}
	done := make(chan struct{})
	entry := &bgEntry{
		id:           rec.ID,
		label:        rec.Label,
		startedAt:    rec.StartedAt,
		generation:   rec.Generation,
		cmdDigest:    Truncate(rec.Command, 80),
		done:         done,
		toolName:     "run_background",
		originChatID: rec.OriginChat,
		notifyOnExit: rec.Notify,
		detachedExec: rec,
	}
	entry.detachedState = rec.State
	entry.detachedCursor = rec.Cursor
	if a.bgProcs == nil {
		a.bgProcs = make(map[string]*bgEntry)
	}
	a.bgProcs[rec.ID] = entry
	a.bgMu.Unlock()

	a.startDetachedReaper(de, entry, done, rec.StartedAt)
}

// reportDetachedFinished reports an exec that finished while away: exit
// code + output, appended to the persisted transcript AND marked
// terminal in the same SaveSession.
func (a *App) reportDetachedFinished(rec *DetachedExecRecord, exitCode int) {
	// Fetch the output (bounded) for the report.
	var tail string
	if de, ok := a.Exec.(exec.DetachedExecer); ok {
		if data, next, base, total, rotatedAway, err := de.DetachedOutputWindow(context.Background(), rec.ExecID, rec.Incarnation, 0, shellPreviewReadTail); err == nil {
			trimmed := strings.TrimRight(data, "\n")
			if rotatedAway && base > 0 {
				tail = fmt.Sprintf("[detached output rotated: the earliest %d byte(s) were lost; showing bytes %d-%d of %d]\n%s", base, next-int64(len(trimmed)), next, total, trimmed)
			} else {
				tail = trimmed
			}
		}
	}
	a.appendDetachedReport(rec, fmt.Sprintf("detached exec %s (\"%s\") finished while away: %s\n%s", rec.ID, Truncate(rec.Command, 80), exec.ExitStatusLine(exitCode, true), tail))
	a.markTerminal(rec.ID, "finished")
	a.SaveSession()
}

// reportDetachedLost reports an exec whose session is gone: the command,
// once, then terminal.
func (a *App) reportDetachedLost(rec *DetachedExecRecord, why string) {
	a.appendDetachedReport(rec, fmt.Sprintf("detached exec %s (\"%s\") is lost: %s", rec.ID, Truncate(rec.Command, 80), why))
	a.markTerminal(rec.ID, "lost")
	a.SaveSession()
}

// appendDetachedReport appends a line to the persisted transcript so
// the report survives even if the user never resumes into a turn (the
// record is in the saved session).
func (a *App) appendDetachedReport(rec *DetachedExecRecord, text string) {
	a.convMu.Lock()
	a.Conv = append(a.Conv, proxy.Message{Role: "tool", Content: &text})
	a.convMu.Unlock()
}
