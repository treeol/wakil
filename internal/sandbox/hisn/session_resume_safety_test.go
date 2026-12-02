package hisn

// Block 3 (0.8.19, session resume): a failed start must never signal a
// session it did not create. abortStartLocked used to run `hisn kill
// --session <chat id>` unconditionally after a failed start; the real hisn
// kills a LIVE session that way (docs/plans/session-resume-sandbox.md F4),
// and after a failed start the id's directory belongs to the older session,
// not to anything this start made.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/treeol/wakil/internal/sandbox"
)

// A failed start (the fake's injected run failure) with a session of this
// id that is NOT ours (live socket, foreign policy, no owner record, and
// listed as stopped so startLocked reaches the spawn): no `hisn kill` is
// issued against the id and the foreign session survives.
func TestFailedStartNeverKillsAForeignSessionOfThisID(t *testing.T) {
	b, fe := openFake(t)
	fe.addForeignSession("chat-x")
	dir := filepath.Join(fe.rt(), "chat-x")
	fe.setMode("fail")
	// `ls` reports the id as stopped (the directory is there and its socket
	// is not Wakil's), so startLocked does not refuse before the spawn.
	raw, merr := json.Marshal(map[string]any{"schema": "hisn-ls/v2", "sessions": []map[string]any{
		{"id": "chat-x", "name": "wakil-other", "state": "stopped", "dir": dir, "cwd": ""},
	}})
	if merr != nil {
		t.Fatal(merr)
	}
	_ = os.WriteFile(filepath.Join(fe.state, "ls_raw"), raw, 0o600)
	err := b.Start(ctxT(t), sandbox.Session{ID: "chat-x", HostCwd: fe.cwd})
	if err == nil {
		t.Fatal("the injected run failure did not fail the start")
	}
	if strings.Contains(calls(t, fe), "kill --session chat-x") {
		t.Fatalf("a failed start sent `hisn kill` to a session it did not create:\n%s", calls(t, fe))
	}
	if _, statErr := os.Stat(dir); statErr != nil {
		t.Fatalf("the foreign session's directory was removed: %v", statErr)
	}
	if !contains(fe.sessionIDs(), "chat-x") {
		t.Error("the foreign session is no longer listed")
	}
	if _, rerr := b.readRecord("chat-x"); !errors.Is(rerr, os.ErrNotExist) {
		t.Errorf("owner record left behind by the failed start: %v", rerr)
	}
}

// adoptLocked adopts by id after an Inst match without a token check. A
// session under the chat's id that is NOT ours must never be adopted: the
// adoption verifies the instance token first.
func TestAdoptVerifiesTheInstanceToken(t *testing.T) {
	fe := newFakeEnv(t)
	b1, err := Open(ctxT(t), fe.options())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b1.Close(context.Background()) })
	if err := b1.Start(ctxT(t), sandbox.Session{ID: "adopt-me", HostCwd: fe.cwd}); err != nil {
		t.Fatal(err)
	}
	// Replace the live session under the id by a foreign one (same id, a
	// different policy hostname), keeping OUR owner record (pid alive, same
	// Inst) so the next Start takes the adopt branch.
	dir := filepath.Join(fe.rt(), "adopt-me")
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	fe.addForeignSession("adopt-me")
	b2, err := New(fe.options())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b2.Close(context.Background()) })
	if err := b2.Start(ctxT(t), sandbox.Session{ID: "adopt-me", HostCwd: fe.cwd}); !errors.Is(err, sandbox.ErrSessionInUse) {
		t.Fatalf("a foreign session under our chat id was adopted or started: %v", err)
	}
	if b2.ActiveID() != "" {
		t.Fatalf("the foreign session became the active session: %q", b2.ActiveID())
	}
}
