package hisn

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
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

// DetachedCapError is the fake's bounded-record sentinel (Block 4): a
// test exceeding the fake record cap is a probable tight loop, never a
// hisn verdict to classify. Returned by per-call methods in tests; the
// wait loop surfaces it without retry.
var DetachedCapError = fmt.Errorf("hisn: fake record cap hit: probable tight loop")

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
	return b.startDetachedSpec(ctx, argv, b.opts.HostCwd, nil)
}

func (b *Backend) startDetachedSpec(ctx context.Context, argv []string, cwd string, env map[string]string) (string, string, error) {
	sessionID := b.ActiveID()
	if sessionID == "" {
		return "", "", sandbox.ErrNoSession
	}
	args := []string{"exec", "--session", sessionID, "--detach", "--client", "wakil"}
	if cwd != "" {
		args = append(args, "--cwd", cwd)
	}
	if len(env) > 0 {
		keys := make([]string, 0, len(env))
		for k := range env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			args = append(args, "--env", k+"="+env[k])
		}
	}
	args = append(args, "--")
	args = append(args, argv...)
	out, err := b.output(ctx, false, args...)
	if err != nil {
		return "", "", ambiguousStart(err, out)
	}
	// hisn-exec-start/v1 (table §8.2, execcli.rs:293-301): exec_id and
	// incarnation are strings, pid is an int. There is no `started`
	// field — the old parser declared one (always empty); deleted.
	var start struct {
		Schema      string `json:"schema"`
		ExecID      string `json:"exec_id"`
		Incarnation string `json:"incarnation"`
		Pid         int    `json:"pid"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &start); err != nil || start.ExecID == "" {
		return "", "", ambiguousStart(fmt.Errorf("unparseable exec --detach reply: %s", strings.TrimSpace(out)), "")
	}
	if start.Schema != "hisn-exec-start/v1" {
		return "", "", ambiguousStart(fmt.Errorf("exec --detach reply has wrong schema %q: %s", start.Schema, strings.TrimSpace(out)), "")
	}
	if start.Incarnation == "" {
		// The recorded 0.6.7 reply carries incarnation; treat its absence
		// as ambiguous rather than guessing "1".
		return "", "", ambiguousStart(fmt.Errorf("exec --detach reply has no incarnation: %s", strings.TrimSpace(out)), "")
	}
	// `pid` is required by the source but semantically ignored (§2.3).
	return start.ExecID, start.Incarnation, nil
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

var (
	_ sandbox.DetachedBackend      = (*Backend)(nil)
	_ sandbox.DetachedOutputWinder = (*Backend)(nil)
	_ sandbox.DetachedSpecBackend  = (*Backend)(nil)
)

// StartDetached implements sandbox.DetachedBackend.
func (b *Backend) StartDetached(ctx context.Context, sessionID string, argv []string) (string, string, error) {
	return b.StartDetachedSpec(ctx, sessionID, sandbox.ExecSpec{Argv: argv})
}

// StartDetachedSpec implements sandbox.DetachedSpecBackend.
func (b *Backend) StartDetachedSpec(ctx context.Context, sessionID string, spec sandbox.ExecSpec) (string, string, error) {
	// §9 Block 3(c): the interface's sessionID is authoritative. If it does
	// not match the ambient live session, no CLI call is made, so the error
	// must be a definite "not started" — never ErrDetachedAmbiguous (hisn
	// never accepted the command). A session rotation racing the agent's
	// DetachedSessionID check must not ride the new ambient session while
	// the record still names the old one.
	if active := b.ActiveID(); sessionID != "" && active != "" && sessionID != active {
		return "", "", fmt.Errorf("hisn: detached start refused: session mismatch (want %q, active %q) — nothing was started", sessionID, active)
	}
	if len(spec.Argv) == 0 {
		return "", "", fmt.Errorf("hisn exec --detach: empty argv")
	}
	cwd, err := b.resolveExecCwd(spec.Cwd)
	if err != nil {
		return "", "", err
	}
	if cwd == "" {
		cwd = b.opts.HostCwd
	}
	env, err := b.validateExecEnv(spec.Env)
	if err != nil {
		return "", "", err
	}
	return b.startDetachedSpec(ctx, spec.Argv, cwd, env)
}

// DetachedStatus implements sandbox.DetachedBackend.
func (b *Backend) DetachedStatus(ctx context.Context, sessionID, execID, incarnation string) (bool, int, error) {
	_, code, running, err := b.execStatus(ctx, execID, incarnation)
	return running, code, err
}

// DetachedOutput implements sandbox.DetachedBackend.
func (b *Backend) DetachedOutput(ctx context.Context, sessionID, execID, incarnation string, offset, limit int64) (string, int64, error) {
	data, next, _, _, _, err := b.execOutputWindow(ctx, execID, incarnation, offset, limit)
	// next is the corrected offset one past the last returned byte (for a
	// rotated read below base it is base+len, not offset+len); the
	// adapter is byte-count-only, so it shares DetachedOutputWindow's
	// next rather than recomputing offset+len.
	return data, next, err
}

// DetachedOutputWindow implements sandbox.DetachedOutputWinder.
func (b *Backend) DetachedOutputWindow(ctx context.Context, sessionID, execID, incarnation string, offset, limit int64) (string, int64, int64, int64, bool, error) {
	data, next, base, total, rotated, err := b.execOutputWindow(ctx, execID, incarnation, offset, limit)
	return data, next, base, total, rotated, err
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
	res, err := b.journalWaitInc(ctx, cursor, execID, incarnation, waitSecs)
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
	// hisn-exec-state/v1 (table §8.2): incarnation is a string, state ∈
	// {running,exited,signalled,lost}, exit_code/signal are *int.
	var st struct {
		Schema      string `json:"schema"`
		ExecID      string `json:"exec_id"`
		State       string `json:"state"`
		ExitCode    *int   `json:"exit_code"`
		Signal      *int   `json:"signal"`
		Incarnation string `json:"incarnation"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &st); err != nil {
		return "", 0, false, fmt.Errorf("hisn exec-status: unparseable reply: %w", err)
	}
	switch st.State {
	case "running":
		return "running", 0, true, nil
	case "exited":
		if st.ExitCode == nil {
			return st.State, 0, false, detachedLost("exec %q exited without exit_code (%s)", execID, strings.TrimSpace(out))
		}
		return "exited", *st.ExitCode, false, nil
	case "signalled":
		if st.Signal == nil {
			return st.State, 0, false, detachedLost("exec %q signalled without signal (%s)", execID, strings.TrimSpace(out))
		}
		return "signalled", 128 + *st.Signal, false, nil
	case "lost":
		return "lost", 0, false, detachedLost("exec %q lost (%s)", execID, strings.TrimSpace(out))
	default:
		return st.State, 0, false, fmt.Errorf("hisn exec-status: unknown state %q", st.State)
	}
}

// detachedClassifyErr maps a failed detached verb call to ErrDetachedLost
// when hisn says the session/exec is gone, else a plain error. Codes come
// from the table (§8.2): session unresolvable → E_NOT_FOUND via
// require_revision (execcli.rs:235-251); incarnation mismatch →
// E_BAD_REQUEST (supervisor.rs:2141, 2284-2291); unknown exec →
// E_NOT_FOUND (supervisor.rs:2165-2168, 2217). E_UNAUTHORIZED,
// E_BUSY, E_UNSUPPORTED are transient — never classified as lost here.
func detachedClassifyErr(err error, out, execID string) error {
	body := strings.TrimSpace(out)
	if body == "" {
		body = err.Error()
	}
	// hisn-error/v1 code on stderr.
	var eo struct {
		Code string `json:"code"`
	}
	if json.Unmarshal([]byte(body), &eo) == nil && eo.Code != "" {
		switch eo.Code {
		case "E_NOT_FOUND", "E_BAD_REQUEST":
			return detachedLost("exec %q or its session is gone (%s)", execID, body)
		case "E_UNAUTHORIZED", "E_BUSY", "E_UNSUPPORTED", "E_INTERNAL", "E_TOO_LARGE":
			return fmt.Errorf("%w: %s", err, body)
		}
	}
	lower := strings.ToLower(body)
	if strings.Contains(lower, "no_session") || strings.Contains(lower, "no such session") ||
		strings.Contains(lower, "session") && strings.Contains(lower, "not found") ||
		strings.Contains(lower, "no_exec") || strings.Contains(lower, "no such exec") ||
		strings.Contains(lower, "bad_incarnation") || strings.Contains(lower, "incarnation mismatch") ||
		strings.Contains(lower, "invalid incarnation") {
		return detachedLost("exec %q or its session is gone (%s)", execID, body)
	}
	if body != "" {
		return fmt.Errorf("%w: %s", err, body)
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
	out, next, _, total, rotated, err := b.execOutputWindow(ctx, execID, incarnation, offset, limit)
	eof = err == nil && next >= total
	return out, eof, rotated, err
}

// execOutputWindow reads execID's output from offset, at most limit bytes,
// and reports the kept window: base is the oldest offset still kept, total
// the full stream size, and rotated whether bytes before base were lost.
// It is execOutput plus the [base, total) range hisn keeps (execlog.rs:
// 217-224 counts, 339-371 read_layout); next is the offset one past the
// last byte returned. next is computed from the actual data returned,
// never from the request: when the read lands below base, hisn answers
// with the oldest kept data, so the data starts at base, not at offset.
func (b *Backend) execOutputWindow(ctx context.Context, execID, incarnation string, offset, limit int64) (data string, next int64, base int64, total int64, rotated bool, err error) {
	sessionID := b.ActiveID()
	if sessionID == "" {
		return "", 0, 0, 0, false, detachedLost("no active session")
	}
	args := []string{"exec-output", "--session", sessionID, "--exec", execID, "--incarnation", incarnation}
	if offset > 0 {
		args = append(args, "--offset", strconv.FormatInt(offset, 10))
	}
	args = append(args, "--json")
	out, err := b.output(ctx, false, args...)
	if err != nil {
		return "", 0, 0, 0, false, detachedClassifyErr(err, out, execID)
	}
	// Bare reply object, no `schema` field (supervisor.rs:2242-2251):
	// data_b64 + offset/next/total/oldest/rotated_away/state. eof is
	// derivable (next >= total) and is not returned separately here.
	var ow struct {
		DataB64 string `json:"data_b64"`
		Offset  int64  `json:"offset"`
		Next    int64  `json:"next"`
		Total   int64  `json:"total"`
		Oldest  int64  `json:"oldest"`
		Rotated bool   `json:"rotated_away"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &ow); err != nil {
		return "", 0, 0, 0, false, fmt.Errorf("hisn exec-output: unparseable reply: %w", err)
	}
	// 0.6.7: --json data is base64. Decode unconditionally (the help
	// guarantees it); never return the encoded form as if it were output.
	raw, derr := base64.StdEncoding.DecodeString(ow.DataB64)
	if derr != nil {
		return "", 0, 0, 0, false, fmt.Errorf("hisn exec-output: data is not base64: %w", derr)
	}
	data = string(raw)
	if limit > 0 && int64(len(data)) > limit {
		data = data[:limit]
	}
	// next is one past the last byte actually returned. hisn's own next
	// (ow.Next) is the same figure, but computing it here (ow.Offset +
	// len(data)) covers the limit-truncated case and the rotated case
	// (ow.Offset is the oldest kept byte, not the requested offset).
	return data, ow.Offset + int64(len(data)), ow.Oldest, ow.Total, ow.Rotated, nil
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
	// hisn-capabilities/v1 (check.rs:677-717): features is a list of
	// {name, available, reason?}.
	var doc struct {
		Schema   string `json:"schema"`
		Version  string `json:"version"`
		Features []struct {
			Name      string `json:"name"`
			Available bool   `json:"available"`
			Reason    string `json:"reason"`
		} `json:"features"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &doc); err != nil {
		return false, fmt.Errorf("hisn capabilities: unparseable reply: %w", err)
	}
	avail := map[string]bool{}
	for _, f := range doc.Features {
		avail[f.Name] = f.Available
	}
	for _, want := range []string{"detached-exec", "journal-wait", "journal-cursor"} {
		if !avail[want] {
			return false, nil
		}
	}
	return true, nil
}

// sessionJSONPath locates the session's session.json: it lives under the
// runtime roots hisn itself uses ($XDG_RUNTIME_DIR/hisn, then /tmp/hisn-UID),
// keyed by session id (the cursor source below reads its workspace.id).
// Wakil's runtimeRoots mirrors hisn's candidates (session.go:732-745);
// XDG_RUNTIME_DIR is read from the scrubbed env hisn is given (cmd.go:27-33),
// not from Wakil's own env.
func (b *Backend) sessionJSONPath(id string) string {
	if id == "" {
		id = b.ActiveID()
	}
	return filepath.Join(b.primaryRuntimeRoot(), id, "session.json")
}

// journalWorkspace returns the workspace id for the journal cursor: the
// `workspace.id` recorded in the session's own session.json — the same field
// hisn writes at creation (supervisor.rs:3804-3811) and reads for journal
// resolution (main.rs:951-952: `meta.workspace?.id`). It is NEVER a path:
// hisn treats a --workspace value that is not a valid 16-hex id (workspace.rs:
// 186-193 is_valid_workspace_id) as a name and hashes it (main.rs:998-1004),
// so a path can never name the session's workspace. Missing or unparseable
// session.json is a loud error: there is no cwd fallback and no recomputed
// hash guess.
func (b *Backend) journalWorkspace() (string, error) {
	id := b.ActiveID()
	if id == "" {
		return "", detachedLost("no active session")
	}
	path := b.sessionJSONPath(id)
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("hisn: reading workspace id from session.json %s: %w", path, err)
	}
	var meta struct {
		Workspace *struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"workspace"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		return "", fmt.Errorf("hisn: unparseable session.json %s: %w", path, err)
	}
	if meta.Workspace == nil || meta.Workspace.ID == "" {
		return "", fmt.Errorf("hisn: no workspace recorded in session.json %s", path)
	}
	if !isHexWorkspaceID(meta.Workspace.ID) {
		return "", fmt.Errorf("hisn: workspace id %q from session.json %s is not a valid workspace id (would be hashed as a name)", meta.Workspace.ID, path)
	}
	return meta.Workspace.ID, nil
}

// isHexWorkspaceID reports whether s is a hisn workspace id: exactly 16
// lowercase hex chars (workspace.rs:186-193 is_valid_workspace_id).
func isHexWorkspaceID(s string) bool {
	if len(s) != 16 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// JournalCursor exposes journalInfo as the DetachedBackend cursor
// accessor (the executor's DetachedJournalCursor asserts it).
func (b *Backend) JournalCursor(ctx context.Context) (int64, error) {
	return b.journalInfo(ctx)
}

// journalInfo asks `hisn journal --info --workspace <id>` for the newest
// wseq, which becomes the start cursor (read before the exec starts) and the
// re-base target on a journal reset.
//
// 0.6.7 note: --info cannot be combined with --session (the real parser
// rejects it, exit 2) — the host run that motivated this whole fix died
// here. The workspace id comes from the session's own session.json
// (journalWorkspace: supervisor.rs:3804-3811 writes it, main.rs:951-952 reads
// it). A --workspace path is never passed (hashed as a name, main.rs:998-1004,
// and therefore wrong); a lone --workspace with a valid 16-hex id is the
// only workspace form --info accepts that names the same journal the wait
// reads. An empty journal reports null wseqs; LastWseq is *int64 so null is
// an explicit error, never a silent 0 (main.rs:1034-1038).
func (b *Backend) journalInfo(ctx context.Context) (int64, error) {
	ws, err := b.journalWorkspace()
	if err != nil {
		return 0, err
	}
	args := []string{"journal", "--info", "--workspace", ws}
	out, err := b.output(ctx, false, args...)
	if err != nil {
		return 0, fmt.Errorf("hisn journal --info: %w: %s", err, strings.TrimSpace(out))
	}
	var doc struct {
		Schema    string `json:"schema"`
		FirstWseq *int64 `json:"first_wseq"`
		LastWseq  *int64 `json:"last_wseq"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &doc); err != nil {
		return 0, fmt.Errorf("hisn journal --info: unparseable reply: %w", err)
	}
	if doc.LastWseq == nil {
		// A missing/wrong workspace prints the empty info (null wseqs).
		// Decoding null as 0 would silently replay from 0 (or gap); a null
		// here after a session has started is a wrong-workspace error, and
		// every caller (start cursor and both re-base paths) treats it so.
		return 0, fmt.Errorf("hisn: no journal cursor for workspace %s (empty journal or wrong workspace: last_wseq is null)", ws)
	}
	return *doc.LastWseq, nil
}

// journalWaitResult is one bound exec/exit record. The journal is the
// primary exit carrier, so the *int rule applies here too (§8.2): a
// signalled exit has no exit_code and must never surface as exit 0.
type journalWaitResult struct {
	ExecID   string
	ExitCode int
	Signal   int // terminating signal number when signalled
	ReqID    string
	Cursor   int64 // one past the bound record's wseq
}

// journalWait loops `journal --after-wseq <cursor> --wait <secs> --json
// --session <id> --kind exec/exit` and binds only an exec/exit whose
// data.exec_id equals the awaited exec id. Other execs' records advance
// the cursor and are otherwise ignored. Exit 6 → DetachedTimeoutError;
// exit 7 → DetachedSessionEndedError; exit 4 → DetachedGapError naming
// the cursor; exit 3 (reset) → a plain error (caller re-bases +
// re-checks exec-status).
//
// The --kind exec/exit filter is load-bearing: without it, the wait exits
// 0 on the first record that matches, which is the exec's OWN exec/request
// (appended right after the start). Verified against the 0.6.7 binary on
// the testbed: with --session alone the wait returned records 3-4
// (exec/request x2) and exit 0 in 2 ms, missing the exit at wseq 6; with
// --kind exec/exit it blocked until the exit record.
func (b *Backend) journalWait(ctx context.Context, cursor int64, execID string, waitSecs int) (journalWaitResult, error) {
	return b.journalWaitInc(ctx, cursor, execID, "", waitSecs)
}

func (b *Backend) journalWaitInc(ctx context.Context, cursor int64, execID, incarnation string, waitSecs int) (journalWaitResult, error) {
	sessionID := b.ActiveID()
	if sessionID == "" {
		return journalWaitResult{}, detachedLost("no active session")
	}
	// The wait relies on --session ALONE: journal_session_lookup reads the
	// workspace id from the session's session.json (main.rs:951-952) or
	// persistent markers (main.rs:965), so a resolved --session pins the
	// same journal the supervisor writes to (supervisor.rs:4111). An
	// explicit --workspace (from any source, here the cursor's id) would
	// win and skip that lookup (main.rs:1021-1022) — and a --workspace PATH
	// is hashed as a name and can never name this journal (main.rs:998-1004).
	// So neither is passed here: the cursor is read from the SAME id via
	// journalInfo, and the wait resolves it through --session.
	args := []string{"journal", "--after-wseq", strconv.FormatInt(cursor, 10), "--wait", strconv.Itoa(waitSecs), "--session", sessionID, "--kind", "exec/exit", "--json"}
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
			Kind    string `json:"kind"`
			Session string `json:"session"`
			Wseq    int64  `json:"wseq"`
			Client  struct {
				ReqID string `json:"req_id"`
			} `json:"client"`
			Data struct {
				ExecID      string `json:"exec_id"`
				ExitCode    *int   `json:"exit_code"`
				Signal      *int   `json:"signal"`
				Lost        bool   `json:"lost"`
				Cancelled   bool   `json:"cancelled"`
				Incarnation string `json:"incarnation"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue // tolerate a torn line rather than wedging the wait
		}
		if rec.Wseq > cursor {
			cursor = rec.Wseq
		}
		// Bind: same exec_id, same envelope session (id — see §8.2), and
		// incarnation cross-check when the record carries one. A
		// mismatched incarnation is foreign, never ours.
		if rec.Kind == "exec/exit" && rec.Data.ExecID == execID {
			if rec.Session != "" && rec.Session != sessionID {
				continue
			}
			if incarnation != "" && rec.Data.Incarnation != "" && rec.Data.Incarnation != incarnation {
				continue
			}
			if rec.Data.Lost {
				return journalWaitResult{Cursor: cursor}, detachedLost("exec %s lost (journal exit record)", execID)
			}
			bound = &journalWaitResult{ExecID: rec.Data.ExecID, ReqID: rec.Client.ReqID, Cursor: cursor}
			if rec.Data.ExitCode != nil {
				bound.ExitCode = *rec.Data.ExitCode
			} else if rec.Data.Signal != nil {
				bound.Signal = *rec.Data.Signal
				bound.ExitCode = 128 + *rec.Data.Signal
			} else if rec.Data.Cancelled {
				// Cancelled with no signal named: cannot render a
				// code; refuse so the caller probes exec-status.
				bound = nil
				continue
			} else {
				// No exit_code, no signal, not lost: refuse, never 0.
				bound = nil
				continue
			}
		}
		if rec.Kind == "session/stop" {
			// A sibling session's stop in the same workspace is not ours.
			if rec.Session != "" && rec.Session != sessionID {
				continue
			}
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
