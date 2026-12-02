package hisn

// C2 (0.8.19): no path stops, kills or removes a session that is not
// provably ours. These tests pin the ownership gates the cleanup paths
// must have: adoption verifies the token, a post-stop cleanup never
// `hisn kill` a directory that does not carry our token, an ended session
// without an owner record is refused with the manual command, and a
// dead owner's live session with a foreign token is never stopped.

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

// A live session under our chat id with a foreign policy is never adopted,
// stopped or killed, even when the owner record says "our instance, live
// owner" (adoptLocked must verify the token first).
func TestAdoptRequiresMatchingToken(t *testing.T) {
	fe := newFakeEnv(t)
	b1, err := Open(ctxT(t), fe.options())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b1.Close(context.Background()) })
	if err := b1.Start(ctxT(t), sandbox.Session{ID: "adopt-t", HostCwd: fe.cwd}); err != nil {
		t.Fatal(err)
	}
	// The directory under the id now belongs to someone else: the resolved
	// policy carries a foreign hostname. Our record (same Inst, live owner)
	// stays, so a Start takes the adopt branch.
	pol := filepath.Join(fe.rt(), "adopt-t", "policy.resolved.toml")
	if err := os.WriteFile(pol, []byte(`hostname = "someone-else"`), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(fe.rt(), "adopt-t", "policy"), []byte(`hostname = "someone-else"`), 0o600)
	_ = os.Remove(filepath.Join(fe.rt(), "adopt-t", "supervisor.pid"))
	b2, err := New(fe.options())
	if err != nil {
		t.Fatal(err)
	}
	// The adopt branch needs the SAME instance token (a second Wakil in the
	// same process); without it startLocked refuses as a live-owner session
	// before adoptLocked ever runs.
	b2.inst = b1.inst
	t.Cleanup(func() { _ = b2.Close(context.Background()) })
	err = b2.Start(ctxT(t), sandbox.Session{ID: "adopt-t", HostCwd: fe.cwd})
	if err == nil || !strings.Contains(err.Error(), "adopt:") || !strings.Contains(err.Error(), "not this Wakil's instance") {
		t.Fatalf("a foreign session under our chat id was adopted or refused the wrong way: %v", err)
	}
	if b2.ActiveID() != "" {
		t.Fatalf("the foreign session became the active session: %q", b2.ActiveID())
	}
	if c := calls(t, fe); strings.Contains(c, "stop --session adopt-t") || strings.Contains(c, "kill --session adopt-t") {
		t.Fatalf("the foreign session was stopped or killed:\n%s", c)
	}
}

// A post-stop cleanup never `hisn kill`s a directory that is not ours. The
// session is made to read as crashed with a foreign token BEFORE the stop,
// so `stopLocked`'s cleanup branch sees it: our supervisor is reaped by
// `hisn stop`, the directory is replaced in the meantime by a foreign one
// (a crashed state word, a foreign hostname), and the kill must not fire.
// (The `state` file is the fake's hook for the ls state word.)
func TestStopDoesNotKillAReplacedDirectory(t *testing.T) {
	b, fe := openFake(t)
	if err := b.Start(ctxT(t), sandbox.Session{ID: "stop-r", HostCwd: fe.cwd}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fe.rt(), "stop-r", "policy.resolved.toml"), []byte(`hostname = "someone-else"`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fe.rt(), "stop-r", "state"), []byte("crashed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b.Stop(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(calls(t, fe), "kill --session stop-r") {
		t.Fatalf("stop killed a directory that does not carry our token:\n%s", calls(t, fe))
	}
}

// A session of this chat id that is listed as ended and has NO owner record
// is not replaced on our behalf: Wakil refuses and gives the manual command.
func TestStartRefusesAnEndedForeignSessionWithoutRecord(t *testing.T) {
	b, fe := openFake(t)
	fe.addForeignSession("nor-rec")
	raw, err := json.Marshal(map[string]any{"schema": "hisn-ls/v2", "sessions": []map[string]any{
		{"id": "nor-rec", "name": "other", "state": "stopped", "dir": filepath.Join(fe.rt(), "nor-rec"), "cwd": ""},
	}})
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(fe.state, "ls_raw"), raw, 0o600)
	err = b.Start(ctxT(t), sandbox.Session{ID: "nor-rec", HostCwd: fe.cwd})
	if !errors.Is(err, sandbox.ErrSessionInUse) {
		t.Fatalf("an ended foreign session without record was not refused: %v", err)
	}
	if !strings.Contains(err.Error(), "hisn kill --session nor-rec") {
		t.Fatalf("the error lacks the manual command: %v", err)
	}
	if !contains(fe.sessionIDs(), "nor-rec") {
		t.Error("the foreign session was removed")
	}
}
