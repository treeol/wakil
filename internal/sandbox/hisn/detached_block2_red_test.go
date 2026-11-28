package hisn

// Red tests for §8.4 Block 2: parsers and fakes follow the v0.6.7 table.
// Each test fails on the pre-Block-2 code and passes after the rewrite.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The real 0.6.7 exec-start line (host fixture, §8.3) must parse and the
// incarnation must be the string, verbatim.
func TestBlock2_RealExecStartLineParses(t *testing.T) {
	b, fe := openDetachedChat(t)
	if err := os.WriteFile(filepath.Join(detachedDir(fe.state), "start_reply"), []byte(`{"exec_id":"e-1","incarnation":"20261127T231343Z-b25d","pid":4,"schema":"hisn-exec-start/v1"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	id, inc, err := b.startDetached(ctxT(t), []string{"sh", "-c", "echo hi"})
	if err != nil {
		t.Fatalf("startDetached: %v", err)
	}
	if id != "e-1" {
		t.Errorf("exec id = %q, want e-1", id)
	}
	if inc != "20261127T231343Z-b25d" {
		t.Errorf("incarnation = %q, want the verbatim string", inc)
	}
}

// exec-signal success must print nothing on stdout (per source); a fake
// that prints {"ok":true} contradicts the reply shape.
func TestBlock2_SignalSilentOnSuccess(t *testing.T) {
	b, fe := openDetachedChat(t)
	_ = fe
	ctx := ctxT(t)
	id, inc, err := b.startDetached(ctx, []string{"sh", "-c", "sleep 30"})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.execSignal(ctx, id, inc, "TERM"); err != nil {
		t.Fatalf("execSignal: %v", err)
	}
}

// journalWait on a signalled exit record (no exit_code, signal present)
// must surface the signal exit, never exit 0.
func TestBlock2_JournalExitSignalled(t *testing.T) {
	b, fe := openDetachedChat(t)
	ctx := ctxT(t)
	id, inc, err := b.startDetached(ctx, []string{"sh", "-c", "sleep 30"})
	if err != nil {
		t.Fatal(err)
	}
	entries := jsonl(map[string]any{
		"kind": "exec/exit", "session": "test-session-1",
		"data": map[string]any{"exec_id": id, "incarnation": inc, "signal": 15, "signal_name": "TERM", "cancelled": true, "lost": false, "seq": 1},
		"wseq": 101,
	})
	if err := os.WriteFile(filepath.Join(detachedDir(fe.state), "journal_entries.ndjson"), []byte(entries), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := b.journalWait(ctx, 100, id, 1)
	if err != nil {
		t.Fatalf("journalWait: %v", err)
	}
	if got.ExitCode != 143 {
		t.Errorf("exit code = %d, want 143 (128+15)", got.ExitCode)
	}
}

// journalWait on a lost exit record must be an error, never exit 0.
func TestBlock2_JournalExitLost(t *testing.T) {
	b, fe := openDetachedChat(t)
	ctx := ctxT(t)
	id, inc, err := b.startDetached(ctx, []string{"sh", "-c", "echo x"})
	if err != nil {
		t.Fatal(err)
	}
	entries := jsonl(map[string]any{
		"kind": "exec/exit", "session": "test-session-1",
		"data": map[string]any{"exec_id": id, "incarnation": inc, "lost": true, "cancelled": false, "seq": 1},
		"wseq": 101,
	})
	if err := os.WriteFile(filepath.Join(detachedDir(fe.state), "journal_entries.ndjson"), []byte(entries), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = b.journalWait(ctx, 100, id, 1)
	if err == nil {
		t.Fatal("lost exit must be an error (lost), not a clean exit")
	}
	if !strings.Contains(err.Error(), "lost") {
		t.Fatalf("want lost error, got %v", err)
	}
}

// Envelope session bind: a foreign session's exit must not bind.
func TestBlock2_ForeignEnvelopeSessionNotBound(t *testing.T) {
	b, fe := openDetachedChat(t)
	ctx := ctxT(t)
	id, inc, err := b.startDetached(ctx, []string{"sh", "-c", "echo x"})
	if err != nil {
		t.Fatal(err)
	}
	entries := jsonl(map[string]any{
		"kind": "exec/exit", "session": "other-session",
		"data": map[string]any{"exec_id": id, "incarnation": inc, "exit_code": 7, "cancelled": false, "lost": false, "seq": 1},
		"wseq": 101,
	})
	if err := os.WriteFile(filepath.Join(detachedDir(fe.state), "journal_entries.ndjson"), []byte(entries), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = b.journalWait(ctx, 100, id, 1)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("foreign exit must not bind (want timeout), got %v", err)
	}
}

// Incarnation cross-check: a different data.incarnation must not bind.
func TestBlock2_ForeignIncarnationNotBound(t *testing.T) {
	b, fe := openDetachedChat(t)
	ctx := ctxT(t)
	id, _, err := b.startDetached(ctx, []string{"sh", "-c", "echo x"})
	if err != nil {
		t.Fatal(err)
	}
	entries := jsonl(map[string]any{
		"kind": "exec/exit", "session": "test-session-1",
		"data": map[string]any{"exec_id": id, "incarnation": "20990101T000000Z-0000", "exit_code": 7, "cancelled": false, "lost": false, "seq": 1},
		"wseq": 101,
	})
	if err := os.WriteFile(filepath.Join(detachedDir(fe.state), "journal_entries.ndjson"), []byte(entries), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = b.journalWaitInc(ctx, 100, id, "20261127T000000Z-0001", 1)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("foreign-incarnation exit must not bind (want timeout), got %v", err)
	}
}

// Wrong schema and missing incarnation on start reply → ambiguous.
func TestBlock2_MissingRequiredAndWrongSchema(t *testing.T) {
	b, fe := openDetachedChat(t)
	ctx := ctxT(t)
	if err := os.WriteFile(filepath.Join(detachedDir(fe.state), "start_reply"), []byte(`{"exec_id":"e-1","incarnation":"20261127T231343Z-b25d","pid":4,"schema":"hisn-exec-start/v9"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := b.startDetached(ctx, []string{"sh", "-c", "echo hi"})
	if err == nil || !strings.Contains(err.Error(), "may be running") {
		t.Fatalf("wrong schema must be ambiguous, got %v", err)
	}
	if err := os.WriteFile(filepath.Join(detachedDir(fe.state), "start_reply"), []byte(`{"exec_id":"e-1","pid":4,"schema":"hisn-exec-start/v1"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err = b.startDetached(ctx, []string{"sh", "-c", "echo hi"})
	if err == nil || !strings.Contains(err.Error(), "may be running") {
		t.Fatalf("missing incarnation must be ambiguous, got %v", err)
	}
}
