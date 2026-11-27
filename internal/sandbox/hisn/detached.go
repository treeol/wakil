package hisn

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/treeol/wakil/internal/sandbox"
)

// Detached-exec transport (hisn 0.6.7): background work runs as
// `hisn exec --detach` execs owned by the session; status/output/signal go
// through the exec-* verbs; the journal wait is the completion channel.
//
// Every verb carries the session id and the incarnation recorded at start;
// a mismatch is ErrDetachedLost, never a guess. The exit binds only on
// data.exec_id from the start reply, never by argv or timing.

// DetachedTimeoutError is the journal --wait exit 6 (E_WAIT_TIMEOUT):
// no record arrived within the wait slice. The caller re-loops.
type DetachedTimeoutError struct{ Cursor int64 }

func (e DetachedTimeoutError) Error() string {
	return fmt.Sprintf("hisn: journal wait timed out (cursor %d)", e.Cursor)
}

// DetachedSessionEndedError is the journal --wait exit 7
// (E_WAIT_SESSION_ENDED): the session stopped before the exec's exit
// arrived. Terminal.
type DetachedSessionEndedError struct{ SessionID string }

func (e DetachedSessionEndedError) Error() string {
	return fmt.Sprintf("hisn: session %q ended while waiting", e.SessionID)
}

// DetachedGapError is the journal --wait exit 4 (E_WAIT_GAP): the cursor
// is before the oldest available record. It names the cursor.
type DetachedGapError struct{ Cursor int64 }

func (e DetachedGapError) Error() string {
	return fmt.Sprintf("hisn: journal gap at cursor %d (cursor is before the oldest available record)", e.Cursor)
}

// detachedLost wraps a hisn-side "gone" verdict as sandbox.ErrDetachedLost.
func detachedLost(format string, args ...any) error {
	return fmt.Errorf("%w: %s", sandbox.ErrDetachedLost, fmt.Sprintf(format, args...))
}

// detachedWaitExit maps a journal --wait exit code + stderr to a typed error.
func detachedWaitExit(code int, stderr string, cursor int64, sessionID string) error {
	switch code {
	case 6:
		return DetachedTimeoutError{Cursor: cursor}
	case 7:
		return DetachedSessionEndedError{SessionID: sessionID}
	case 4:
		return DetachedGapError{Cursor: cursor}
	case 3:
		// Journal reset (cursor ahead of newest): caller re-bases from
		// journal --info and re-checks exec-status, never fabricates an exit.
		return fmt.Errorf("hisn: journal reset (cursor %d is ahead of the newest record)", cursor)
	}
	if strings.TrimSpace(stderr) != "" {
		return fmt.Errorf("hisn journal --wait: %s", strings.TrimSpace(stderr))
	}
	return fmt.Errorf("hisn journal --wait: exit %d", code)
}

// startDetached runs `hisn exec --session <id> --detach --client wakil
// --cwd <cwd> --env … -- <argv>` and parses the hisn-exec-start/v1 reply.
// The reply's exec id + incarnation is the ONLY start-time identity; there
// is no journal scan and no argv matching. An ambiguous start (CLI failed
// after hisn may have accepted) is ErrDetachedAmbiguous via ambiguousStart.
//
// 0.6.7 note: --json is NOT an `exec` flag (the real parser rejects it,
// exit 2; `exec --detach` prints the JSON object by itself). Verified
// against the 0.6.7 binary's `exec --help` and a dry invocation.
func (b *Backend) startDetached(ctx context.Context, argv []string) (string, string, error) {
	sessionID := b.ActiveID()
	if sessionID == "" {
		return "", "", sandbox.ErrNoSession
	}
	args := []string{"exec", "--session", sessionID, "--detach", "--client", "wakil"}
	if cwd := b.opts.HostCwd; cwd != "" {
		args = append(args, "--cwd", cwd)
	}
	args = append(args, "--")
	args = append(args, argv...)
	out, err := b.output(ctx, false, args...)
	if err != nil {
		return "", "", ambiguousStart(err, out)
	}
	var start struct {
		Schema      string `json:"schema"`
		ExecID      string `json:"exec_id"`
		Incarnation int    `json:"incarnation"`
		Started     bool   `json:"started"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &start); err != nil || start.ExecID == "" {
		return "", "", ambiguousStart(fmt.Errorf("unparseable exec --detach reply: %s", strings.TrimSpace(out)), "")
	}
	if start.Incarnation <= 0 {
		// The recorded 0.6.7 reply carries incarnation; treat its absence
		// as ambiguous rather than guessing "1".
		return "", "", ambiguousStart(fmt.Errorf("exec --detach reply has no incarnation: %s", strings.TrimSpace(out)), "")
	}
	return start.ExecID, strconv.Itoa(start.Incarnation), nil
}

// ErrDetachedAmbiguous marks a detached start whose outcome is unknown: the
// CLI call failed after hisn may have accepted the exec. The command may
// be running. Never fall back to a sync re-run of the same command.
type ErrDetachedAmbiguous struct{ Err error }

func (e ErrDetachedAmbiguous) Error() string {
	return "hisn: detached start outcome unknown — the command may be running: " + e.Err.Error()
}
func (e ErrDetachedAmbiguous) Unwrap() error { return e.Err }

func ambiguousStart(err error, _ string) error {
	return ErrDetachedAmbiguous{Err: err}
}

// ── sandbox.DetachedBackend ─────────────────────────────────────────────────

var _ sandbox.DetachedBackend = (*Backend)(nil)

// StartDetached implements sandbox.DetachedBackend.
func (b *Backend) StartDetached(ctx context.Context, sessionID string, argv []string) (string, string, error) {
	return b.startDetached(ctx, argv)
}

// DetachedStatus implements sandbox.DetachedBackend.
func (b *Backend) DetachedStatus(ctx context.Context, sessionID, execID, incarnation string) (bool, int, error) {
	_, code, running, err := b.execStatus(ctx, execID, incarnation)
	return running, code, err
}

// DetachedOutput implements sandbox.DetachedBackend.
func (b *Backend) DetachedOutput(ctx context.Context, sessionID, execID, incarnation string, offset, limit int64) (string, int64, error) {
	data, _, _, err := b.execOutput(ctx, execID, incarnation, offset, limit)
	return data, offset + int64(len(data)), err
}

// SignalDetached implements sandbox.DetachedBackend.
func (b *Backend) SignalDetached(ctx context.Context, sessionID, execID, incarnation, signal string) error {
	return b.execSignal(ctx, execID, incarnation, signal)
}

// WaitDetached implements sandbox.DetachedBackend. The cursor returned
// on error is the advanced one (the wait moved past other execs'
// records): dropping it would re-run the same --after-wseq in a tight
// fork loop (Mashūra B1 fix).
func (b *Backend) WaitDetached(ctx context.Context, sessionID, execID, incarnation string, cursor int64, waitSecs int) (int, int64, error) {
	res, err := b.journalWait(ctx, cursor, execID, waitSecs)
	if err != nil {
		return 0, res.Cursor, err
	}
	return res.ExitCode, res.Cursor, nil
}

// execStatus runs `hisn exec-status --session <id> --exec <eid>
// --incarnation <inc> --json` and returns the state word, the exit code
// (when exited) and whether the exec is still running.
func (b *Backend) execStatus(ctx context.Context, execID, incarnation string) (state string, exitCode int, running bool, err error) {
	sessionID := b.ActiveID()
	if sessionID == "" {
		return "", 0, false, detachedLost("no active session")
	}
	out, err := b.output(ctx, false, "exec-status", "--session", sessionID, "--exec", execID, "--incarnation", incarnation, "--json")
	if err != nil {
		return "", 0, false, detachedClassifyErr(err, out, execID)
	}
	var st struct {
		Schema      string `json:"schema"`
		ExecID      string `json:"exec_id"`
		State       string `json:"state"`
		ExitCode    *int   `json:"exit_code"`
		Incarnation int    `json:"incarnation"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &st); err != nil {
		return "", 0, false, fmt.Errorf("hisn exec-status: unparseable reply: %w", err)
	}
	switch st.State {
	case "running":
		return "running", 0, true, nil
	case "exited":
		code := 0
		if st.ExitCode != nil {
			code = *st.ExitCode
		}
		return "exited", code, false, nil
	default:
		return st.State, 0, false, fmt.Errorf("hisn exec-status: unknown state %q", st.State)
	}
}

// detachedClassifyErr maps a failed detached verb call to ErrDetachedLost
// when hisn says the session/exec is gone, else a plain error.
func detachedClassifyErr(err error, out, execID string) error {
	lower := strings.ToLower(out + " " + err.Error())
	if strings.Contains(lower, "no_session") || strings.Contains(lower, "no such session") ||
		strings.Contains(lower, "no_exec") || strings.Contains(lower, "no such exec") ||
		strings.Contains(lower, "bad_incarnation") || strings.Contains(lower, "incarnation mismatch") {
		return detachedLost("exec %q or its session is gone (%s)", execID, strings.TrimSpace(out))
	}
	if strings.TrimSpace(out) != "" {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(out))
	}
	return err
}

// execOutput reads execID's output from offset, at most limit bytes. The
// --json form reports the total size so the caller can window; the raw
// form returns the bytes. Both streams are merged by hisn on this path
// (documented for the user-facing text). Rotated offsets restart at the
// newest kept byte and say so; the caller surfaces that note.
//
// 0.6.7 note: in --json mode, `data` is base64-encoded output bytes
// (exec-output --help: "data as base64"). It is decoded here and the
// decode failure is an error, never a pass-through.
func (b *Backend) execOutput(ctx context.Context, execID, incarnation string, offset, limit int64) (data string, eof bool, rotated bool, err error) {
	sessionID := b.ActiveID()
	if sessionID == "" {
		return "", false, false, detachedLost("no active session")
	}
	args := []string{"exec-output", "--session", sessionID, "--exec", execID, "--incarnation", incarnation}
	if offset > 0 {
		args = append(args, "--offset", strconv.FormatInt(offset, 10))
	}
	args = append(args, "--json")
	out, err := b.output(ctx, false, args...)
	if err != nil {
		return "", false, false, detachedClassifyErr(err, out, execID)
	}
	var ow struct {
		Schema  string `json:"schema"`
		ExecID  string `json:"exec_id"`
		Offset  int64  `json:"offset"`
		Total   int64  `json:"total"`
		EOF     bool   `json:"eof"`
		Rotated bool   `json:"rotated"`
		Data    string `json:"data"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &ow); err != nil {
		return "", false, false, fmt.Errorf("hisn exec-output: unparseable reply: %w", err)
	}
	// 0.6.7: --json data is base64. Decode unconditionally (the help
	// guarantees it); never return the encoded form as if it were output.
	raw, derr := base64.StdEncoding.DecodeString(ow.Data)
	if derr != nil {
		return "", false, false, fmt.Errorf("hisn exec-output: data is not base64: %w", derr)
	}
	data = string(raw)
	if limit > 0 && int64(len(data)) > limit {
		data = data[:limit]
	}
	return data, ow.EOF, ow.Rotated, nil
}

// execSignal delivers signal ("TERM", "INT", "KILL", "HUP") to execID.
func (b *Backend) execSignal(ctx context.Context, execID, incarnation, signal string) error {
	sessionID := b.ActiveID()
	if sessionID == "" {
		return detachedLost("no active session")
	}
	out, err := b.output(ctx, false, "exec-signal", "--session", sessionID, "--exec", execID, "--incarnation", incarnation, "--signal", signal)
	if err != nil {
		return detachedClassifyErr(err, out, execID)
	}
	return nil
}

// capabilities probes `hisn capabilities --json` and reports whether the
// detached-exec + journal-wait + journal-cursor features are all available.
// Hisn below 0.6.7 never offers them; callers keep the legacy path.
func (b *Backend) detachedCapabilities(ctx context.Context) (bool, error) {
	out, err := b.output(ctx, false, "capabilities", "--json")
	if err != nil {
		return false, fmt.Errorf("hisn capabilities: %w: %s", err, strings.TrimSpace(out))
	}
	var doc struct {
		Schema   string `json:"schema"`
		Version  string `json:"version"`
		Features map[string]struct {
			Available bool   `json:"available"`
			Reason    string `json:"reason"`
		} `json:"features"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &doc); err != nil {
		return false, fmt.Errorf("hisn capabilities: unparseable reply: %w", err)
	}
	for _, want := range []string{"detached-exec", "journal-wait", "journal-cursor"} {
		f, ok := doc.Features[want]
		if !ok || !f.Available {
			return false, nil
		}
	}
	return true, nil
}

// journalWorkspace returns the workspace argument for every journal
// call: b.procCwd(), symlink-resolved when possible. It is the
// supervisory process's cwd — the path hisn itself used to derive the
// workspace — never Wakil's own cwd.
func (b *Backend) journalWorkspace() string {
	ws := b.procCwd()
	if resolved, err := filepath.EvalSymlinks(ws); err == nil {
		ws = resolved
	}
	return ws
}

// JournalCursor exposes journalInfo as the DetachedBackend cursor
// accessor (the executor's DetachedJournalCursor asserts it).
func (b *Backend) JournalCursor(ctx context.Context) (int64, error) {
	return b.journalInfo(ctx)
}

// journalInfo asks `hisn journal --info --workspace <procCwd>` for the
// newest wseq, which becomes the start cursor (read before the exec
// starts) and the re-base target on a journal reset.
//
// 0.6.7 note: --info cannot be combined with --session (the real parser
// rejects it, exit 2) — the host run that motivated this whole fix died
// here. The workspace is named instead: Wakil passes no --workspace at
// `run` time (sessionArgs), so hisn derives the workspace from the
// supervisor process's canonical cwd, which is b.procCwd() (cmd.Dir at
// startSupervisor, profile.go:491). Passing that path reconstructs
// hisn's own derivation; the CLI's own cwd (Wakil's cwd) is never used
// for this. An empty journal reports null wseqs, decoded as 0.
func (b *Backend) journalInfo(ctx context.Context) (int64, error) {
	ws := b.journalWorkspace()
	args := []string{"journal", "--info", "--workspace", ws}
	out, err := b.output(ctx, false, args...)
	if err != nil {
		return 0, fmt.Errorf("hisn journal --info: %w: %s", err, strings.TrimSpace(out))
	}
	var doc struct {
		Schema    string `json:"schema"`
		FirstWseq int64  `json:"first_wseq"`
		LastWseq  int64  `json:"last_wseq"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &doc); err != nil {
		return 0, fmt.Errorf("hisn journal --info: unparseable reply: %w", err)
	}
	return doc.LastWseq, nil
}

// journalWaitResult is one bound exec/exit record.
type journalWaitResult struct {
	ExecID   string
	ExitCode int
	ReqID    string
	Cursor   int64 // one past the bound record's wseq
}

// journalWait loops `journal --after-wseq <cursor> --wait <secs> --json
// --session <id>` and binds only an exec/exit whose data.exec_id equals
// the awaited exec id. Other execs' records advance the cursor and are
// otherwise ignored. Exit 6 → DetachedTimeoutError; exit 7 →
// DetachedSessionEndedError; exit 4 → DetachedGapError naming the cursor;
// exit 3 (reset) → a plain error (caller re-bases + re-checks exec-status).
func (b *Backend) journalWait(ctx context.Context, cursor int64, execID string, waitSecs int) (journalWaitResult, error) {
	sessionID := b.ActiveID()
	if sessionID == "" {
		return journalWaitResult{}, detachedLost("no active session")
	}
	// Both cursor (journalInfo) and wait name the workspace explicitly:
	// the cursor and the wait must read the SAME journal. Whether
	// --session alone resolves to the same journal is undetermined from
	// the docs, so name it on both (combined --workspace + --session
	// parses on 0.6.7; verified dry).
	args := []string{"journal", "--after-wseq", strconv.FormatInt(cursor, 10), "--wait", strconv.Itoa(waitSecs), "--workspace", b.journalWorkspace(), "--session", sessionID, "--json"}
	// Go-side bound so a wedged hisn CLI cannot hang the caller beyond
	// the hisn-side slice: hisn's own --wait SECS is the primary bound;
	// this is the backstop.
	if waitSecs > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(waitSecs+15)*time.Second)
		defer cancel()
	}
	out, waitErr := b.output(ctx, false, args...)
	// b.output returns stdout on success; on error it returns combined
	// stdout+stderr. A successful wait prints records; an exit 6/7/4/3
	// prints its error object on stderr and returns the code as err.
	if waitErr != nil {
		code := waitExitCode(waitErr)
		return journalWaitResult{}, detachedWaitExit(code, out, cursor, sessionID)
	}
	// Parse NDJSON records; advance the cursor over every record, bind
	// only an exec/exit for this exec id. A session/stop in the batch
	// (with no bound exit for ours) is terminal: if we advanced past it
	// the next wait is in hisn's pre-stop blind spot and death would be
	// undetectable (Mashūra B5 fix).
	var bound *journalWaitResult
	sawStop := false
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec struct {
			Kind   string `json:"kind"`
			Wseq   int64  `json:"wseq"`
			Client struct {
				ReqID string `json:"req_id"`
			} `json:"client"`
			Data struct {
				ExecID   string `json:"exec_id"`
				ExitCode int    `json:"exit_code"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue // tolerate a torn line rather than wedging the wait
		}
		if rec.Wseq > cursor {
			cursor = rec.Wseq
		}
		if rec.Kind == "exec/exit" && rec.Data.ExecID == execID {
			bound = &journalWaitResult{ExecID: rec.Data.ExecID, ExitCode: rec.Data.ExitCode, ReqID: rec.Client.ReqID, Cursor: cursor}
		}
		if rec.Kind == "session/stop" {
			sawStop = true
		}
	}
	if bound != nil {
		return *bound, nil
	}
	if sawStop {
		return journalWaitResult{Cursor: cursor}, DetachedSessionEndedError{SessionID: sessionID}
	}
	// Records arrived but none for this exec: the caller re-loops with the
	// advanced cursor (bounded by the 24h reaper bound + watchdog).
	return journalWaitResult{Cursor: cursor}, DetachedTimeoutError{Cursor: cursor}
}

// waitExitCode extracts the process exit code from an *exec.ExitError-style
// error returned by Backend.output. output() returns cmd.Run()'s error.
func waitExitCode(err error) int {
	var ee interface{ ExitCode() int }
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return 125
}

// DetachedCaps is the wire-compatibility gate (Block 3 re-attach needs the
// same check): false when Options.DetachedExec is off or the live hisn
// does not report the three capabilities.
func (b *Backend) DetachedCaps(ctx context.Context) bool {
	return b.detachedCaps(ctx)
}

// detachedCaps is the executor-facing gate: the backend offers the
// detached transport only when Options.DetachedExec is set AND the live
// hisn reports the three capabilities.
func (b *Backend) detachedCaps(ctx context.Context) bool {
	if !b.opts.DetachedExec {
		return false
	}
	ok, err := b.detachedCapabilities(ctx)
	return err == nil && ok
}

var _ = time.Now
