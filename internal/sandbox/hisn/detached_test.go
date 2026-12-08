package hisn

// Block 1 tests for the detached-exec verbs against the fake hisn (0.6.7
// shapes). State files live under <fake-state>/detached/; the helpers in
// detached_fake_test.go serve the verbs.

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/sandbox"
)

// startChatDetached starts a session (session id "test-session-1") against
// the fake and returns the backend.
func openDetachedChat(t *testing.T) (*Backend, *fakeEnv) {
	t.Helper()
	b, fe := openFake(t)
	if err := startChat(t, b, fe, "test-session-1"); err != nil {
		t.Fatal(err)
	}
	return b, fe
}

// readCalls returns the fake's calls.log (every detached verb call).
func readCalls(t *testing.T, fe *fakeEnv) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(detachedDir(fe.state), "calls.log"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestJournalCursorUsesWorkspaceIDAndNotSession pins the §9 fix: hisn 0.6.7
// rejects `journal --info` with `--session` (exit 2), and a --workspace <path>
// is hashed as a NAME (main.rs:998-1004), never canonicalised — it can never
// name the session's workspace. The cursor therefore reads the workspace id
// from the session's own session.json (supervisor.rs:3804-3811, read at
// main.rs:951-952) and passes `--workspace <16-hex-id>`, never a path and
// never `--session` (main.rs:1034-1038).
func TestJournalCursorUsesWorkspaceIDAndNotSession(t *testing.T) {
	b, fe := openDetachedChat(t)
	ctx := ctxT(t)
	last, err := b.journalInfo(ctx)
	if err != nil {
		t.Fatalf("journalInfo: %v", err)
	}
	if last != 100 {
		t.Errorf("cursor = %d, want 100", last)
	}
	calls := readCalls(t, fe)
	want := "journal --info --workspace 416c85513a7b6c88"
	if !strings.Contains(calls, want) {
		t.Errorf("calls lack %q:\n%s", want, calls)
	}
	for _, line := range strings.Split(calls, "\n") {
		if strings.HasPrefix(line, "journal --info") && strings.Contains(line, "--session") {
			t.Errorf("journal --info must not carry --session: %s", line)
		}
		if strings.HasPrefix(line, "journal --info") && strings.Contains(line, "proc-cwd") {
			t.Errorf("journal --info must not carry a path workspace (hashed as a name): %s", line)
		}
	}
}

// TestJournalWaitCarriesNoWorkspace pins §9 Block 3(a): the wait must rely on
// `--session` alone — journal_session_lookup reads the workspace id from the
// session's session.json (main.rs:951-952) or persistent markers
// (main.rs:965); an explicit `--workspace` wins and would skip that lookup
// and read the wrong journal (main.rs:1021-1022).
func TestJournalWaitCarriesNoWorkspace(t *testing.T) {
	b, fe := openDetachedChat(t)
	ctx := ctxT(t)
	if _, _, err := b.startDetached(ctx, []string{"sh", "-c", "echo hi"}); err != nil {
		t.Fatalf("startDetached: %v", err)
	}
	_, _ = b.journalWait(ctx, 100, "ex-1", 1)
	calls := readCalls(t, fe)
	for _, line := range strings.Split(calls, "\n") {
		if strings.HasPrefix(line, "journal --after-wseq") && strings.Contains(line, "--workspace") {
			t.Errorf("journal --wait must not carry --workspace (relies on --session alone): %s", line)
		}
	}
}

// TestJournalWaitCarriesKindFilter pins the root cause of the integration
// timeout: hisn's `journal --wait` exits 0 on the first RECORD that matches
// the filters — without --kind that is the exec's OWN exec/request (appended
// immediately after the start), so the caller never waits for the later
// exec/exit and the wait times out. Passing --kind exec/exit makes the
// wait block until the actual exit record (journal.rs:1484 r.kind == k).
func TestJournalWaitCarriesKindFilter(t *testing.T) {
	b, fe := openDetachedChat(t)
	ctx := ctxT(t)
	if _, _, err := b.startDetached(ctx, []string{"sh", "-c", "echo hi"}); err != nil {
		t.Fatalf("startDetached: %v", err)
	}
	id, _, err := b.startDetached(ctx, []string{"sh", "-c", "true"})
	if err != nil {
		t.Fatalf("startDetached: %v", err)
	}
	_, _ = b.journalWait(ctx, 100, id, 1)
	calls := readCalls(t, fe)
	want := "journal --wait --after-wseq 100 --wait 1 --session test-session-1 --kind exec/exit --json"
	if !strings.Contains(calls, want) {
		t.Errorf("wait call lacks %q:\n%s", want, calls)
	}
}

// TestJournalCursorNullIsError pins §9 Block 3(f): a null last_wseq (missing
// workspace, main.rs:1034-1038) decodes to Go 0 in int64 but must be an
// error, not a silent replay — the parser uses *int64 so null is explicit.
func TestJournalCursorNullIsError(t *testing.T) {
	b, fe := openDetachedChat(t)
	writeState(t, fe, "journal_empty", "1")
	_, err := b.journalInfo(ctxT(t))
	if err == nil {
		t.Fatal("null last_wseq must be an error, not cursor 0")
	}
	if !strings.Contains(err.Error(), "no journal cursor") {
		t.Fatalf("error should name the missing cursor, got %v", err)
	}
}

// TestStartDetachedRejectsForeignSession pins §9 Block 3(c): when the
// interface sessionID does not match the ambient ActiveID, startDetached
// fails with a definite "not started" error (no CLI call was made), never
// ErrDetachedAmbiguous, because hisn never accepted the command.
func TestStartDetachedRejectsForeignSession(t *testing.T) {
	b, _ := openDetachedChat(t)
	ctx := ctxT(t)
	_, _, err := b.StartDetached(ctx, "foreign-session-id", []string{"sh", "-c", "echo hi"})
	if err == nil {
		t.Fatal("foreign session id must be refused")
	}
	if !strings.Contains(err.Error(), "session mismatch") {
		t.Fatalf("want a definite not-started session mismatch, got %v", err)
	}
	var amb ErrDetachedAmbiguous
	if errors.As(err, &amb) {
		t.Fatal("mismatch is not ambiguous: no CLI call was made")
	}
}

// TestExecDetachCarriesNoJSON pins that `exec --detach` carries no
// --json: the real 0.6.7 parser rejects it (exit 2).
func TestExecDetachCarriesNoJSON(t *testing.T) {
	b, fe := openDetachedChat(t)
	ctx := ctxT(t)
	// The fake child echoes "hi" and exits 0 quickly; poll status until it
	// settles, then read output.
	if _, _, err := b.startDetached(ctx, []string{"sh", "-c", "echo hi"}); err != nil {
		t.Fatalf("startDetached: %v", err)
	}
	calls := readCalls(t, fe)
	for _, line := range strings.Split(calls, "\n") {
		if strings.HasPrefix(line, "exec --detach") && strings.Contains(line, "--json") {
			t.Errorf("exec --detach must not carry --json: %s", line)
		}
	}
	if !strings.Contains(calls, "exec --detach --session test-session-1 --detach --client wakil") {
		t.Errorf("calls lack the expected exec --detach shape:\n%s", calls)
	}
}

func TestStartDetachedSpecForwardsCwdAndSigningEnv(t *testing.T) {
	b, fe := openDetachedChat(t)
	b.opts.SigningKey = "test-key"
	ctx := ctxT(t)
	sub := filepath.Join(fe.cwd, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"GIT_CONFIG_COUNT":   "1",
		"GIT_CONFIG_KEY_0":   "user.signingkey",
		"GIT_CONFIG_VALUE_0": "key::test-key",
	}
	if _, _, err := b.StartDetachedSpec(ctx, "test-session-1", sandbox.ExecSpec{
		Argv: []string{"sh", "-c", "echo hi"},
		Cwd:  sub,
		Env:  env,
	}); err != nil {
		t.Fatalf("StartDetachedSpec: %v", err)
	}
	calls := readCalls(t, fe)
	for _, want := range []string{
		"--cwd " + sub,
		"--env GIT_CONFIG_COUNT=1",
		"--env GIT_CONFIG_KEY_0=user.signingkey",
		"--env GIT_CONFIG_VALUE_0=key::test-key",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("calls lack %q:\n%s", want, calls)
		}
	}
	// Sorted order: GIT_CONFIG_COUNT < GIT_CONFIG_KEY_0 < GIT_CONFIG_VALUE_0.
	iCount := strings.Index(calls, "--env GIT_CONFIG_COUNT=")
	iKey := strings.Index(calls, "--env GIT_CONFIG_KEY_0=")
	iVal := strings.Index(calls, "--env GIT_CONFIG_VALUE_0=")
	if !(iCount >= 0 && iKey > iCount && iVal > iKey) {
		t.Errorf("--env flags not in sorted order (count=%d key=%d value=%d):\n%s", iCount, iKey, iVal, calls)
	}
	// Disallowed env key fails without ErrDetachedAmbiguous.
	_, _, err := b.StartDetachedSpec(ctx, "test-session-1", sandbox.ExecSpec{
		Argv: []string{"sh", "-c", "echo hi"},
		Env:  map[string]string{"DISALLOWED_KEY": "x"},
	})
	if err == nil {
		t.Fatal("disallowed env key must fail")
	}
	var amb ErrDetachedAmbiguous
	if errors.As(err, &amb) {
		t.Fatalf("disallowed env must not be ErrDetachedAmbiguous: %v", err)
	}
}

func TestVerifyInstanceShortTokenNoPanic(t *testing.T) {
	b, _ := openDetachedChat(t)
	for _, token := range []string{"", "short"} {
		if got := hostnameFor(token); got != "" {
			t.Errorf("hostnameFor(%q) = %q, want \"\"", token, got)
		}
		if b.dirCarriesToken("test-session-1", token) {
			t.Errorf("dirCarriesToken(token %q) = true, want false", token)
		}
	}
	for _, token := range []string{"short", ""} {
		verified, err := b.verifyInstance(ctxT(t), "test-session-1", token)
		if verified {
			t.Errorf("verifyInstance(token %q): verified=true, want false", token)
		}
		if err == nil {
			t.Errorf("verifyInstance(token %q): err=nil, want non-nil", token)
		}
	}
}

func writeState(t *testing.T, fe *fakeEnv, name, val string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(detachedDir(fe.state), name), []byte(val), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDetachedStart_StoresExecIDAndIncarnation(t *testing.T) {
	b, fe := openDetachedChat(t)
	ctx := ctxT(t)
	id, inc, err := b.startDetached(ctx, []string{"sh", "-c", "echo hi"})
	if err != nil {
		t.Fatalf("startDetached: %v", err)
	}
	if id == "" {
		t.Fatal("empty exec id")
	}
	if inc == "" {
		t.Fatal("empty incarnation")
	}
	// The argv that reached hisn must carry --detach and the command.
	calls, err := os.ReadFile(filepath.Join(detachedDir(fe.state), "calls.log"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(calls), "exec --detach") {
		t.Errorf("calls: %s", calls)
	}
	if !strings.Contains(string(calls), "--session test-session-1") {
		t.Errorf("calls (session): %s", calls)
	}
}

func TestDetachedStatusAndOutputParse(t *testing.T) {
	b, _ := openDetachedChat(t)
	ctx := ctxT(t)
	id, inc, err := b.startDetached(ctx, []string{"sh", "-c", "echo hi"})
	if err != nil {
		t.Fatal(err)
	}
	// The fake child echoes "hi" and exits 0 quickly; poll status until it
	// settles, then read output.
	var st string
	var running bool
	for i := 0; i < 50; i++ {
		var exit int
		st, exit, running, err = b.execStatus(ctx, id, inc)
		if err != nil {
			t.Fatalf("execStatus: %v", err)
		}
		if !running {
			if exit != 0 {
				t.Errorf("exit = %d, want 0", exit)
			}
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if running || st != "exited" {
		t.Errorf("status = %q running=%v, want exited", st, running)
	}
	out, eof, rotated, err := b.execOutput(ctx, id, inc, 0, 4096)
	if err != nil {
		t.Fatalf("execOutput: %v", err)
	}
	if out != "hi\n" {
		t.Errorf("output = %q, want %q", out, "hi\n")
	}
	if !eof {
		t.Error("eof = false, want true after exit")
	}
	if rotated {
		t.Error("rotated = true, want false")
	}
}

func TestDetachedSignalReachesRightExec(t *testing.T) {
	b, fe := openDetachedChat(t)
	ctx := ctxT(t)
	id1, inc1, err := b.startDetached(ctx, []string{"sh", "-c", "sleep 30"})
	if err != nil {
		t.Fatal(err)
	}
	id2, _, err := b.startDetached(ctx, []string{"sh", "-c", "sleep 30"})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.execSignal(ctx, id1, inc1, "TERM"); err != nil {
		t.Fatalf("execSignal: %v", err)
	}
	n, _ := os.ReadFile(filepath.Join(detachedDir(fe.state), "signal_count-"+id1))
	if strings.TrimSpace(string(n)) != "1" {
		t.Errorf("signal count for %s = %s, want 1", id1, n)
	}
	n2, _ := os.ReadFile(filepath.Join(detachedDir(fe.state), "signal_count-"+id2))
	if len(strings.TrimSpace(string(n2))) != 0 {
		t.Errorf("signal reached wrong exec: %s got %s", id2, n2)
	}
}

func TestDetachedWait_BindsOnlyOwnExit(t *testing.T) {
	b, fe := openDetachedChat(t)
	ctx := ctxT(t)
	id, _, err := b.startDetached(ctx, []string{"sh", "-c", "echo done"})
	if err != nil {
		t.Fatal(err)
	}
	otherID, _, err := b.startDetached(ctx, []string{"sh", "-c", "echo other"})
	if err != nil {
		t.Fatal(err)
	}
	// Journal entries: other exec exits first, then ours.
	entries := jsonl(map[string]any{
		"kind":   "exec/exit",
		"data":   map[string]any{"exec_id": otherID, "exit_code": 7},
		"client": map[string]any{"req_id": "r-other"},
		"wseq":   101,
	}) + jsonl(map[string]any{
		"kind":   "exec/exit",
		"data":   map[string]any{"exec_id": id, "exit_code": 3},
		"client": map[string]any{"req_id": "r-mine"},
		"wseq":   102,
	})
	if err := os.WriteFile(filepath.Join(detachedDir(fe.state), "journal_entries.ndjson"), []byte(entries), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = fe
	got, err := b.journalWait(ctx, 100, id, 1)
	if err != nil {
		t.Fatalf("journalWait: %v", err)
	}
	if got.ExitCode != 3 {
		t.Errorf("exit = %d, want 3 (other exec's 7 must not bind)", got.ExitCode)
	}
	if got.ExecID != id {
		t.Errorf("exec id = %q, want %q", got.ExecID, id)
	}
	if got.ReqID != "r-mine" {
		t.Errorf("req id = %q, want r-mine", got.ReqID)
	}
}

func TestDetachedWait_Timeout(t *testing.T) {
	b, _ := openDetachedChat(t)
	_, err := b.journalWait(ctxT(t), 100, "ex-1", 1)
	var to DetachedTimeoutError
	if !errors.As(err, &to) {
		t.Fatalf("want DetachedTimeoutError, got %v", err)
	}
}

func TestDetachedWait_SessionEnded(t *testing.T) {
	b, fe := openDetachedChat(t)
	writeState(t, fe, "wait_mode", "closed")
	_, err := b.journalWait(ctxT(t), 100, "ex-1", 1)
	var se DetachedSessionEndedError
	if !errors.As(err, &se) {
		t.Fatalf("want DetachedSessionEndedError, got %v", err)
	}
}

func TestDetachedWait_GapNamesCursor(t *testing.T) {
	b, fe := openDetachedChat(t)
	writeState(t, fe, "wait_mode", "gap")
	_, err := b.journalWait(ctxT(t), 12345, "ex-1", 1)
	if err == nil || !strings.Contains(err.Error(), "12345") {
		t.Fatalf("want gap error naming cursor 12345, got %v", err)
	}
}

func TestDetachedCapabilities_OldVersionGatesOut(t *testing.T) {
	b, fe := openDetachedChat(t)
	writeState(t, fe, "cap_mode", "old")
	ok, err := b.detachedCapabilities(ctxT(t))
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Error("capabilities old must not offer detached exec")
	}
	writeState(t, fe, "cap_mode", "new")
	ok, err = b.detachedCapabilities(ctxT(t))
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Error("capabilities new must offer detached exec")
	}
}

func TestDetachedJournalInfoRebasesCursor(t *testing.T) {
	b, fe := openDetachedChat(t)
	writeState(t, fe, "journal_last", "42")
	cursor, err := b.journalInfo(ctxT(t))
	if err != nil {
		t.Fatal(err)
	}
	if cursor != 42 {
		t.Errorf("journalInfo = %d, want 42", cursor)
	}
	_ = fe
}

func TestDetachedExecStatus_SessionGoneIsLost(t *testing.T) {
	b, fe := openDetachedChat(t)
	writeState(t, fe, "session_mode", "gone")
	_, _, _, err := b.execStatus(ctxT(t), "ex-1", "1")
	if err == nil || !strings.Contains(err.Error(), "lost") {
		t.Fatalf("want lost error, got %v", err)
	}
}

func TestDetachedCommandConstruction_NoExitMarkerWrap(t *testing.T) {
	b, fe := openDetachedChat(t)
	ctx := ctxT(t)
	_, _, err := b.startDetached(ctx, []string{"sh", "-c", "echo hi"})
	if err != nil {
		t.Fatal(err)
	}
	calls, _ := os.ReadFile(filepath.Join(detachedDir(fe.state), "calls.log"))
	if strings.Contains(string(calls), "WAKIL_EXIT") || strings.Contains(string(calls), "exit_marker") {
		t.Errorf("detached argv must not carry the exit-marker wrapper: %s", calls)
	}
	// --no-tty is refused with --detach by the fake (matching 0.6.5+).
	_ = b // the wrapper never passes --no-tty; see startDetached's args
}

func TestDetachedRecordRoundTrip(t *testing.T) {
	rec := detachedRecordForTest()
	doc, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(doc), `"exec_id"`) {
		t.Errorf("marshalled record missing exec_id: %s", doc)
	}
}
