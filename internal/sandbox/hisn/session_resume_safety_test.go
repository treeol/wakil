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

// A failed start (the fake's injected run failure) where the session of this
// id that already exists PASSES the leftover marker (a Wakil hostname, this
// chat's generation name) but carries a DIFFERENT instance token: the spawn
// runs, the abort gate runs, and no `hisn kill` is sent. This is the
// RC3 path: the directory the id holds belongs to another Wakil generation,
// not to this start. (A pre-existing session that fails the leftover marker
// is refused before the spawn, covered by
// TestStartRefusesAnEndedForeignSessionWithoutRecord.)
func TestFailedStartNeverKillsAForeignSessionOfThisID(t *testing.T) {
	b, fe := openFake(t)
	plain := b.sessionName("chat-x")
	dir := filepath.Join(fe.rt(), "chat-x")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "name"), []byte(plain+"-abcdef"), 0o600)
	// A Wakil hostname, but not THIS start's token.
	_ = os.WriteFile(filepath.Join(dir, "policy.resolved.toml"), []byte(`hostname = "wakil-0123456789abcdef"`), 0o600)
	// Listed as stopped, so startLocked lets hisn replace the dir.
	raw, merr := json.Marshal(map[string]any{"schema": "hisn-ls/v2", "sessions": []map[string]any{
		{"id": "chat-x", "name": plain + "-abcdef", "state": "stopped", "dir": dir, "cwd": ""},
	}})
	if merr != nil {
		t.Fatal(merr)
	}
	_ = os.WriteFile(filepath.Join(fe.state, "ls_raw"), raw, 0o600)
	fe.setMode("fail")
	err := b.Start(ctxT(t), sandbox.Session{ID: "chat-x", HostCwd: fe.cwd})
	if err == nil {
		t.Fatal("the injected run failure did not fail the start")
	}
	c := calls(t, fe)
	if !strings.Contains(c, "run --detach") {
		t.Fatalf("the spawn never ran, so the abort path was not exercised:\n%s", c)
	}
	if strings.Contains(c, "kill --session chat-x") {
		t.Fatalf("a failed start sent `hisn kill` to a session it did not create:\n%s", c)
	}
	if _, statErr := os.Stat(dir); statErr != nil {
		t.Fatalf("the other generation's directory was removed: %v", statErr)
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
	// Same instance token, so Start takes the adopt branch (a different
	// instance is refused earlier as a live-owner session).
	b2.inst = b1.inst
	t.Cleanup(func() { _ = b2.Close(context.Background()) })
	if err := b2.Start(ctxT(t), sandbox.Session{ID: "adopt-me", HostCwd: fe.cwd}); err == nil || !strings.Contains(err.Error(), "adopt:") {
		t.Fatalf("a foreign session under our chat id was adopted or refused the wrong way: %v", err)
	}
	if b2.ActiveID() != "" {
		t.Fatalf("the foreign session became the active session: %q", b2.ActiveID())
	}
}
