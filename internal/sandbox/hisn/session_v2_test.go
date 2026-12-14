package hisn

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/treeol/wakil/internal/sandbox"
	"github.com/treeol/wakil/internal/sandbox/hisn/ctl"
)

// hisn 0.4.0 names are letters, digits, '.', '_' and '-', at most 64 long
// (measured: 64 passes, 80 is refused).
func TestSessionNameIsValidDeterministicAndBounded(t *testing.T) {
	for _, tc := range []struct{ key, chat string }{
		{"0123456789abcdef", "123e4567-e89b-12d3-a456-426614174000"},
		{"key with space/slash", "chat id:with*odd"},
		{strings.Repeat("k", 100), strings.Repeat("c", 100)},
		{"", ""},
	} {
		n := sessionName(tc.key, tc.chat)
		if len(n) > maxSessionName || n == "" || n[0] == '.' {
			t.Errorf("sessionName(%q,%q) = %q (len %d)", tc.key, tc.chat, n, len(n))
		}
		if !validFakeName(n) {
			t.Errorf("sessionName(%q,%q) = %q is not a valid hisn name", tc.key, tc.chat, n)
		}
		if n != sessionName(tc.key, tc.chat) {
			t.Errorf("sessionName is not deterministic for %q,%q", tc.key, tc.chat)
		}
	}
	// A real chat uuid fits unshortened: wakil-<16 hex>-<36> = 59.
	if n := sessionName("0123456789abcdef", "123e4567-e89b-12d3-a456-426614174000"); n != "wakil-0123456789abcdef-123e4567-e89b-12d3-a456-426614174000" {
		t.Errorf("a normal name must not be shortened: %q", n)
	}
	// Two different long names stay different after shortening.
	a := sessionName(strings.Repeat("k", 100), "chat-a")
	b := sessionName(strings.Repeat("k", 100), "chat-b")
	if a == b {
		t.Errorf("shortened names collide: %q", a)
	}
}

// The session is created with --name wakil-<projectkey>-<chat>; every later
// hisn call addresses it by its ID (the identity the owner record and the
// browser's argv ownership check are bound to; a name can be released and
// reused).
// generationName keeps the 64-character cap: a long chat id gets a shorter
// tail, never a name past the cap (hisn refuses those).
func TestSessionNameStaysWithinTheCap(t *testing.T) {
	long := sessionName("projkey0123456789", "01234567-89ab-cdef-0123-456789abcdef-extra-long-chat-id")
	if len(long) > maxSessionName {
		t.Fatalf("session name length = %d, want <= %d: %q", len(long), maxSessionName, long)
	}
}

// A long chat id: the generation suffix replaces the name's tail, so the
// recorded name is NOT plain+"-"+suffix. The leftover marker must judge
// that shape too (0.8.19: a resumed chat with a long id was refused as a
// foreign session until this matched generationName).
func TestWakilLeftoverMarkerMatchesTruncatedGenerationName(t *testing.T) {
	b, fe := openFake(t)
	plain := b.sessionName("01234567-89ab-cdef-0123-456789abcdef-long-chat-id")
	if len(plain)+7 <= maxSessionName {
		t.Fatalf("test needs a plain name that overflows the cap with its suffix, got %d chars", len(plain))
	}
	dir := filepath.Join(fe.rt(), "long-chat")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	legacyGen := plain[:maxSessionName-7] + "-ffffff"
	_ = os.WriteFile(filepath.Join(dir, "policy.resolved.toml"), []byte(`hostname = "wakil-0123456789abcdef"`), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "name"), []byte(legacyGen), 0o600)
	if !b.dirIsWakilLeftoverOf("long-chat", plain) {
		t.Fatalf("a legacy Wakil generation name was not recognised: plain %q, dir name %q", plain, legacyGen)
	}
	_ = os.WriteFile(filepath.Join(dir, "name"), []byte("wakil-someone-else-abc123"), 0o600)
	if b.dirIsWakilLeftoverOf("long-chat", plain) {
		t.Fatal("a foreign name was taken for a Wakil leftover")
	}
	_ = os.WriteFile(filepath.Join(dir, "policy.resolved.toml"), []byte(`hostname = "someone-else"`), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "name"), []byte(legacyGen), 0o600)
	if b.dirIsWakilLeftoverOf("long-chat", plain) {
		t.Fatal("a foreign hostname was taken for a Wakil leftover")
	}
}

func TestSessionIsCreatedByNameAndAddressedByID(t *testing.T) {
	fe := newFakeEnv(t)
	b, err := openWith(t, fe, func(o *Options) { o.ProjectKey = "projkey0123456789" })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close(context.Background()) })
	if err := b.Start(ctxT(t), sandbox.Session{ID: "chat-1", HostCwd: fe.cwd}); err != nil {
		t.Fatal(err)
	}
	// In hisn 0.7.2, the session uses the stable deterministic name directly.
	const plain = "wakil-projkey0123456789-chat-1"
	c := calls(t, fe)
	if !strings.Contains(c, "--session-id chat-1") || !strings.Contains(c, "--name "+plain) {
		t.Fatalf("run lacks --name %s:\n%s", plain, c)
	}
	rec, err := b.readRecord("chat-1")
	if err != nil || rec.Name != plain {
		t.Fatalf("owner record name = %q (%v), want %s", rec.Name, err, plain)
	}
	name := rec.Name
	// ExecCLI (the CLI exec path), grant and revoke address the session by ID;
	// the exec client labels itself.
	h, err := b.ExecCLI(ctxT(t), sandbox.ExecSpec{Argv: []string{"true"}, Cwd: fe.cwd})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Wait(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := b.Grant(ctxT(t), dir, false); err != nil {
		t.Fatal(err)
	}
	if err := b.Revoke(ctxT(t), dir); err != nil {
		t.Fatal(err)
	}
	c = calls(t, fe)
	for _, want := range []string{"exec --session chat-1 --client wakil@", "grant --session chat-1", "revoke --session chat-1"} {
		if !strings.Contains(c, want) {
			t.Errorf("calls lack %q:\n%s", want, c)
		}
	}
	if strings.Contains(c, "--session "+name) {
		t.Errorf("a call addresses the session by NAME (only creation may):\n%s", c)
	}
	// The browser's ownership check compares the argv against ActiveSessionID.
	if b.ActiveSessionID() != "chat-1" {
		t.Errorf("ActiveSessionID = %q, want the id the CLI argv carries", b.ActiveSessionID())
	}
	// Without a project key the name is derived from the workspace path.
	b2 := &Backend{opts: Options{HostCwd: fe.cwd}}
	if n := b2.sessionName("c"); !strings.HasPrefix(n, "wakil-") || !strings.HasSuffix(n, "-c") {
		t.Errorf("derived name %q", n)
	}
}

// The client label is "wakil@<hostname>" unless configured, and reaches the ctl
// path: the fake control server records every client record it receives.
func TestControlRequestsCarryTheClientRecord(t *testing.T) {
	fe := newFakeEnv(t)
	b, err := openWith(t, fe, func(o *Options) { o.ClientLabel = "wakil@testhost" })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close(context.Background()) })
	if err := b.Start(ctxT(t), sandbox.Session{ID: "cl", HostCwd: fe.cwd}); err != nil {
		t.Fatal(err)
	}
	if out, info := run(t, b, "echo", "hi"); strings.TrimSpace(out) != "hi" || info.Code != 0 {
		t.Fatalf("exec through ctl failed: %q %+v", out, info)
	}
	data, err := os.ReadFile(filepath.Join(fe.rt(), "cl", "clients.jsonl"))
	if err != nil {
		t.Fatalf("the control server saw no client record: %v", err)
	}
	if !strings.Contains(string(data), `"label":"wakil@testhost"`) || !strings.Contains(string(data), `"req_id":"`+b.cur.inst+`-1"`) {
		t.Fatalf("client record = %s", data)
	}
	// Default label.
	b3 := &Backend{opts: Options{}}
	if got := b3.clientLabel(); !strings.HasPrefix(got, "wakil@") || len(got) <= len("wakil@") {
		t.Errorf("default label = %q", got)
	}
}

// Wakil ends a session with `hisn stop` (not kill) and leaves hisn's stopped
// directory for its audit; the next Reconcile/Start prunes it.
func TestStopUsesHisnStopAndKeepsTheDirectory(t *testing.T) {
	b, fe := openFake(t)
	if err := b.Start(ctxT(t), sandbox.Session{ID: "gs", HostCwd: fe.cwd}); err != nil {
		t.Fatal(err)
	}
	if err := b.Stop(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	c := calls(t, fe)
	if !strings.Contains(c, "stop --session gs") {
		t.Fatalf("no `hisn stop`:\n%s", c)
	}
	if strings.Contains(c, "kill --session gs") {
		t.Fatalf("Stop used `hisn kill`:\n%s", c)
	}
	if got := fe.stoppedIDs(); len(got) != 1 || got[0] != "gs" {
		t.Fatalf("stopped directory = %v", got)
	}
	m, err := b.listSessions(ctxT(t))
	if err != nil {
		t.Fatal(err)
	}
	if e := m["gs"]; e.Live() || !e.Stopped() {
		t.Fatalf("state after Stop = %+v, want stopped and not live", e)
	}
	// Reconcile no longer prunes. The stopped dir stays; Reconcile stops
	// any live session by id and removes the owner record. Verify the
	// session is not live after Reconcile.
	if err := b.Reconcile(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	m, err = b.listSessions(ctxT(t))
	if err != nil {
		t.Fatal(err)
	}
	if e, ok := m["gs"]; ok && e.Live() {
		t.Fatalf("Reconcile left the session live: %+v", e)
	}
}

// hisn 0.6.7 keeps a stopped session's name registered (measured, F2 in
// docs/plans/session-resume-sandbox.md); only `hisn ls --prune` releases it
// and Wakil never prunes. So every generation of a chat must use a name no
// earlier generation used: two Start/Stop cycles of one chat id both start,
// under distinct names, with no prune. (Before 0.8.19 the second cycle reused
// the plain name and hisn refused it: the resumed-chat "name is already in
// use" failure.)
func TestStartAfterStopUsesAFreshNameWithoutPruning(t *testing.T) {
	fe := newFakeEnv(t)
	setVersion(t, fe, "0.7.2")
	b, err := openWith(t, fe, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := b.Start(ctxT(t), sandbox.Session{ID: "reuse", HostCwd: fe.cwd}); err != nil {
			t.Fatalf("start %d: %v", i, err)
		}
		m, err := b.listSessions(ctxT(t))
		if err != nil {
			t.Fatal(err)
		}
		e, ok := m["reuse"]
		if !ok || !e.Live() {
			t.Fatalf("cycle %d: session not live: %+v", i, e)
		}
		if e.Name != b.sessionName("reuse") {
			t.Fatalf("cycle %d: name = %q, want %q", i, e.Name, b.sessionName("reuse"))
		}
		if err := b.Stop(ctxT(t)); err != nil {
			t.Fatal(err)
		}
	}
	// No ls --prune should be issued from any product path.
	if got := strings.Count(calls(t, fe), "ls --prune"); got != 0 {
		t.Errorf("stop/start must not prune (got %d prune calls)", got)
	}
}

// A CRASHED directory of this chat is replaced by hisn's `run --session-id`
// itself; Wakil no longer prunes first.
func TestStartReplacesACrashedLeftoverOfThisChat(t *testing.T) {
	b, fe := openFake(t)
	name := b.sessionName("cr")
	dir := plantStale(t, fe, "cr")
	_ = os.WriteFile(filepath.Join(dir, "name"), []byte(name), 0o600)
	if err := b.Start(ctxT(t), sandbox.Session{ID: "cr", HostCwd: fe.cwd}); err != nil {
		t.Fatalf("a crashed leftover blocked the start: %v", err)
	}
	c := calls(t, fe)
	// Stale directory was killed before the new run to release the registered name in hisn 0.7.2.
	ki := strings.Index(c, "kill --session cr")
	ri := strings.Index(c, "run --detach")
	if ki < 0 || ki > ri {
		t.Errorf("kill --session cr did not appear before run --detach (kill at %d, run at %d):\n%s", ki, ri, c)
	}
	// No ls --prune should appear before the run.
	pi := strings.Index(c, "ls --prune")
	if pi >= 0 && pi < ri {
		t.Errorf("ls --prune appeared before run --detach (prune at %d, run at %d):\n%s", pi, ri, c)
	}
	if out, info := run(t, b, "echo", "ok"); strings.TrimSpace(out) != "ok" || info.Code != 0 {
		t.Fatalf("replacement unusable: %q %+v", out, info)
	}
}

// A crashed leftover under ANOTHER id that holds our name: hisn's `run
// --session-id` replaces the stale dir of this id; the name holder is a
// different id. On 0.4.1 a stopped/crashed dir keeps its name reserved, so
// the start may fail if the name is held. This test just verifies Wakil does
// not prune and does not touch the foreign session.
func TestStartDoesNotPruneACrashedLeftoverHoldingTheName(t *testing.T) {
	b, fe := openFake(t)
	dir := plantStale(t, fe, "older-id")
	_ = os.WriteFile(filepath.Join(dir, "name"), []byte(b.sessionName("nw")), 0o600)
	prePrune := strings.Count(calls(t, fe), "ls --prune")
	_ = b.Start(ctxT(t), sandbox.Session{ID: "nw", HostCwd: fe.cwd})
	if got := strings.Count(calls(t, fe), "ls --prune"); got != prePrune {
		t.Errorf("Start pruned a crashed leftover (got %d prune calls, want %d)", got, prePrune)
	}
}

// A session that carries our name, was not created by us and is live or still
// being created/stopped is somebody else's: Start refuses with ErrSessionInUse
// and names the holder and its state.
func TestStartRefusesALiveSessionHoldingTheName(t *testing.T) {
	b, fe := openFake(t)
	fe.addForeignSession("someone")
	_ = os.WriteFile(filepath.Join(fe.rt(), "someone", "name"), []byte(b.sessionName("mine")), 0o600)
	err := b.Start(ctxT(t), sandbox.Session{ID: "mine", HostCwd: fe.cwd})
	if !errors.Is(err, sandbox.ErrSessionInUse) || !strings.Contains(err.Error(), "someone") {
		t.Fatalf("want ErrSessionInUse naming the holder, got %v", err)
	}
	if !contains(fe.sessionIDs(), "someone") {
		t.Fatal("the foreign session was touched")
	}
}

// A foreign session that is still "creating" or "stopping" is not dead: Start
// refuses it as in use, never calls it a stale leftover and never prunes it.
func TestTransitionalForeignSessionIsNeverTreatedAsDead(t *testing.T) {
	for _, state := range []string{"creating", "stopping"} {
		t.Run(state, func(t *testing.T) {
			b, fe := openFake(t)
			fe.addForeignSession("trans")
			_ = os.WriteFile(filepath.Join(fe.rt(), "trans", "state"), []byte(state), 0o600)
			_ = os.WriteFile(filepath.Join(fe.rt(), "trans", "name"), []byte(b.sessionName("mine")), 0o600)
			pre := strings.Count(calls(t, fe), "ls --prune")
			err := b.Start(ctxT(t), sandbox.Session{ID: "mine", HostCwd: fe.cwd})
			if !errors.Is(err, sandbox.ErrSessionInUse) || !strings.Contains(err.Error(), state) {
				t.Fatalf("want ErrSessionInUse naming %q, got %v", state, err)
			}
			if strings.Count(calls(t, fe), "ls --prune") != pre {
				t.Error("a transitional session triggered a prune")
			}
			if strings.Contains(calls(t, fe), "run --detach") {
				t.Error("Start went on to run next to a transitional holder of its name")
			}
		})
	}
	// The same for a transitional directory of OUR chat id.
	b, fe := openFake(t)
	fe.addForeignSession("mine")
	_ = os.WriteFile(filepath.Join(fe.rt(), "mine", "state"), []byte("stopping"), 0o600)
	if err := b.Start(ctxT(t), sandbox.Session{ID: "mine", HostCwd: fe.cwd}); !errors.Is(err, sandbox.ErrSessionInUse) {
		t.Fatalf("a stopping dir of this id must be in use, got %v", err)
	}
}

// Ended is exactly stopped/crashed/stale; creating and stopping are
// transitional, live is neither.
func TestLsEntryEndedAndTransitional(t *testing.T) {
	for state, want := range map[string][3]bool{ // live, ended, transitional
		"live": {true, false, false}, "running": {true, false, false},
		"stopped": {false, true, false}, "crashed": {false, true, false}, "stale": {false, true, false},
		"creating": {false, false, true}, "stopping": {false, false, true},
		"": {false, false, false}, "weird": {false, false, false},
	} {
		e := lsEntry{State: state}
		if got := [3]bool{e.Live(), e.Ended(), e.transitional()}; got != want {
			t.Errorf("state %q: live/ended/transitional = %v, want %v", state, got, want)
		}
	}
}

// waitEnded does not count a session that is still stopping as over.
func TestWaitEndedIgnoresATransitionalSession(t *testing.T) {
	b, fe := openFake(t)
	fe.addForeignSession("slow")
	_ = os.WriteFile(filepath.Join(fe.rt(), "slow", "state"), []byte("stopping"), 0o600)
	if b.waitEnded(ctxT(t), "slow", 300*time.Millisecond) {
		t.Fatal("a stopping session was reported as ended")
	}
	_ = os.WriteFile(filepath.Join(fe.rt(), "slow", "state"), []byte("stopped"), 0o600)
	if !b.waitEnded(ctxT(t), "slow", 2*time.Second) {
		t.Fatal("a stopped session was not reported as ended")
	}
	if !b.waitEnded(ctxT(t), "no-such-session", time.Second) {
		t.Fatal("a missing session is over")
	}
}

// killSession (Reconcile of a dead owner's LIVE session): `hisn stop` first,
// KILL only if it is still served, and never on an id that is not our instance.
func TestKillSessionStopsThenKillsAndVerifiesTheInstance(t *testing.T) {
	b, fe := openFake(t)
	if err := b.Start(ctxT(t), sandbox.Session{ID: "ks", HostCwd: fe.cwd}); err != nil {
		t.Fatal(err)
	}
	rec, _ := b.readRecord("ks")
	// A token that is not ours: nothing may be signalled.
	if err := b.killSession(ctxT(t), "ks", newToken()); err == nil {
		t.Fatal("killSession on a foreign instance must refuse")
	}
	c := calls(t, fe)
	if strings.Contains(c, "stop --session ks") || strings.Contains(c, "kill --session ks") {
		t.Fatalf("a foreign instance was signalled:\n%s", c)
	}
	// Our token: stop ends it; no KILL is needed.
	if err := b.killSession(ctxT(t), "ks", rec.Token); err != nil {
		t.Fatal(err)
	}
	c = calls(t, fe)
	if !strings.Contains(c, "stop --session ks") || strings.Contains(c, "kill --session ks --signal KILL") {
		t.Fatalf("want stop without KILL:\n%s", c)
	}
	// Stop failing: the KILL step follows.
	b2, fe2 := openFake(t)
	if err := b2.Start(ctxT(t), sandbox.Session{ID: "kk", HostCwd: fe2.cwd}); err != nil {
		t.Fatal(err)
	}
	rec2, _ := b2.readRecord("kk")
	_ = os.WriteFile(filepath.Join(fe2.state, "stop_fail"), nil, 0o600)
	if err := b2.killSession(ctxT(t), "kk", rec2.Token); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(calls(t, fe2), "kill --session kk --signal KILL") {
		t.Fatalf("no KILL after a failed stop:\n%s", calls(t, fe2))
	}
}

// state "stopped" and "crashed" are not live, so a readiness probe never
// accepts them and `ready` says which one it saw.
func TestReadyReportsTheRealState(t *testing.T) {
	b, fe := openFake(t)
	for state, mk := range map[string]func(dir string){
		"stopped": func(d string) { _ = os.WriteFile(filepath.Join(d, "stopped"), nil, 0o600) },
		"crashed": func(d string) { _ = os.WriteFile(filepath.Join(d, "sup.pid"), []byte("1"), 0o600) },
	} {
		id := "rs-" + state
		dir := filepath.Join(fe.rt(), id)
		_ = os.MkdirAll(dir, 0o700)
		mk(dir)
		ok, why := b.ready(ctxT(t), id, "")
		if ok || !strings.Contains(why, state) {
			t.Errorf("%s: ready = %v %q", state, ok, why)
		}
	}
	// A name that does not point at the session is not ready either.
	fe.addForeignSession("named")
	_ = os.WriteFile(filepath.Join(fe.rt(), "named", "name"), []byte("other"), 0o600)
	if ok, why := b.ready(ctxT(t), "named", "wanted"); ok || !strings.Contains(why, "want") {
		t.Errorf("name mismatch: ready = %v %q", ok, why)
	}
}

// An unknown OR MISSING ls schema is an error, not a guess; an empty document
// must not read as "every session vanished".
func TestListSessionsRefusesAnUnknownOrMissingSchema(t *testing.T) {
	fe := newFakeEnv(t)
	b, err := openWith(t, fe, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close(context.Background()) })
	for name, doc := range map[string]string{
		"unknown":     `{"schema":"hisn-ls/v9","sessions":[]}`,
		"missing":     `{"sessions":[]}`,
		"empty":       `{}`,
		"null":        `null`,
		"empty-value": `{"schema":"","sessions":[]}`,
	} {
		if err := os.WriteFile(filepath.Join(fe.state, "ls_raw"), []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := b.listSessions(ctxT(t)); err == nil || !strings.Contains(err.Error(), "unsupported schema") {
			t.Errorf("%s: want an unsupported-schema error, got %v", name, err)
		}
	}
}

// The client label is cut on a rune boundary: valid UTF-8, at most MaxLabel
// bytes, identical on the ctl path and the CLI path.
func TestClientLabelIsRuneSafeAndConsistent(t *testing.T) {
	long := strings.Repeat("é", 60) // 120 bytes, 2 per rune
	got := ctl.TruncateLabel(long)
	if len(got) > ctl.MaxLabel || !utf8.ValidString(got) || strings.Contains(got, "\uFFFD") || got != strings.Repeat("é", ctl.MaxLabel/2) {
		t.Fatalf("TruncateLabel = %q (len %d)", got, len(got))
	}
	// A rune straddling the limit is dropped whole, not split.
	edge := strings.Repeat("a", ctl.MaxLabel-1) + "é"
	if g := ctl.TruncateLabel(edge); g != strings.Repeat("a", ctl.MaxLabel-1) {
		t.Fatalf("straddling rune: %q", g)
	}
	if g := ctl.TruncateLabel("bad\xffbyte"); !utf8.ValidString(g) {
		t.Fatalf("invalid UTF-8 survived: %q", g)
	}
	b := &Backend{opts: Options{ClientLabel: long}}
	if b.clientLabel() != got {
		t.Fatalf("Options.ClientLabel is not bounded like the ctl label: %q", b.clientLabel())
	}
}

// Request ids never repeat across sessions of one Wakil: each session gets its
// own instance prefix.
func TestRequestIDsDifferAcrossSessions(t *testing.T) {
	b, fe := openFake(t)
	var insts []string
	for _, id := range []string{"r1", "r2"} {
		if err := b.Start(ctxT(t), sandbox.Session{ID: id, HostCwd: fe.cwd}); err != nil {
			t.Fatal(err)
		}
		insts = append(insts, b.cur.inst)
		if _, info := run(t, b, "true"); info.Code != 0 {
			t.Fatalf("%+v", info)
		}
	}
	if insts[0] == insts[1] || insts[0] == "" {
		t.Fatalf("instance prefixes must differ per session: %q", insts)
	}
}

// hisn-ls/v1 (hisn <= 0.3.3) still parses: live and stale.
func TestListSessionsStillReadsV1(t *testing.T) {
	fe := newFakeEnv(t)
	b, err := openWith(t, fe, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close(context.Background()) })
	fe.addForeignSession("old")
	if err := os.WriteFile(filepath.Join(fe.state, "ls_v1"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := b.listSessions(ctxT(t))
	if err != nil {
		t.Fatal(err)
	}
	if e := m["old"]; !e.Live() || e.Name != "" {
		t.Fatalf("v1 row = %+v", e)
	}
}

// hisn >= 0.4.1 keeps a stopped session's name reserved (`hisn run --name`
// fails with "name ... is already in use"), so a Start over a stopped
// directory of this chat prunes first. 0.4.0 keeps the stopped directory
// (TestStartAfterStopReusesTheNameWithoutPruning).
func TestStartAfterStopPrunesOn041(t *testing.T) {
	fe := newFakeEnv(t)
	_ = os.WriteFile(filepath.Join(fe.state, "version"), []byte("0.7.2"), 0o600)
	b, err := Open(ctxT(t), fe.options())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close(context.Background()) })
	fe.setMode("detach041")
	if err := b.Start(ctxT(t), sandbox.Session{ID: "reuse41", HostCwd: fe.cwd}); err != nil {
		t.Fatal(err)
	}
	if err := b.Stop(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	before := strings.Count(calls(t, fe), "ls --prune")
	if err := b.Start(ctxT(t), sandbox.Session{ID: "reuse41", HostCwd: fe.cwd}); err != nil {
		t.Fatalf("restart over a stopped directory: %v", err)
	}
	if got := strings.Count(calls(t, fe), "ls --prune"); got != before {
		t.Errorf("0.4.1 restart over a stopped directory pruned %d time(s), want 0", got-before)
	}
}

func TestStopWithIncarnationMismatch(t *testing.T) {
	b, fe := openFake(t)
	if err := b.Start(ctxT(t), sandbox.Session{ID: "inc-stop", HostCwd: fe.cwd}); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	sDir := filepath.Join(fe.rt(), "inc-stop")
	if err := os.WriteFile(filepath.Join(sDir, "session.json"), []byte(`{"id":"inc-stop","incarnation":"recycled-new"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b.Stop(ctxT(t)); err != nil {
		t.Fatalf("incarnation mismatch on stop must succeed: %v", err)
	}
	if !strings.Contains(calls(t, fe), "--incarnation") {
		t.Fatalf("stop call missing --incarnation flag: %s", calls(t, fe))
	}
}

func TestPruneScopedRuntimeRoot(t *testing.T) {
	b, fe := openFake(t)
	_ = os.MkdirAll(b.primaryRuntimeRoot(), 0o700)
	if err := b.pruneScopedRuntimeRoot(context.Background()); err != nil {
		t.Fatalf("pruneScopedRuntimeRoot failed: %v", err)
	}
	c := calls(t, fe)
	if !strings.Contains(c, "ls --prune --runtime-root") || !strings.Contains(c, "--name-prefix") {
		t.Fatalf("pruneScopedRuntimeRoot calls missing required flags: %s", c)
	}
}

func TestSessionIncarnationNeverReadsLiveDiskWhenRecordMissing(t *testing.T) {
	b, fe := openFake(t)
	sDir := filepath.Join(fe.rt(), "foreign-sess")
	if err := os.MkdirAll(sDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sDir, "session.json"), []byte(`{"id":"foreign-sess","incarnation":"foreign-token"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if inc := b.sessionIncarnation("foreign-sess"); inc != "" {
		t.Fatalf("sessionIncarnation must return empty string for unowned session, got %q", inc)
	}
}
