package hisn

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/treeol/wakil/internal/sandbox"
	"github.com/treeol/wakil/internal/sandbox/hisn/ctl"
	"github.com/treeol/wakil/internal/timeline"
)

func newToken() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// hostnameFor is the in-sandbox hostname that carries the instance token.
func hostnameFor(token string) string {
	if len(token) < 16 {
		return ""
	}
	return "wakil-" + token[:16]
}

// lsEntry is one row of `hisn ls --json`. Schema hisn-ls/v1 (hisn <= 0.3.3)
// reports state "live" | "stale"; hisn-ls/v2 (0.4.0) reports "creating" |
// "running" | "stopping" | "stopped" | "crashed" and keeps every v1 field.
type lsEntry struct {
	ID      string     `json:"id"`
	Name    string     `json:"name"`
	State   string     `json:"state"`
	Dir     string     `json:"dir"`
	Cwd     string     `json:"cwd"`
	Lease   *lsLease   `json:"lease"`
	Members []lsMember `json:"members"`
	// Clients is the connected-client list. hisn 0.4.0 does not emit it yet
	// (its changelog lists the gap); it is parsed so a later release works.
	Clients []lsClient `json:"clients"`
}

// lsMember is one append-only member of a session (a client seen at least once).
type lsMember struct {
	UID       int    `json:"uid"`
	Label     string `json:"label"`
	FirstSeen string `json:"first_seen"`
	LastSeen  string `json:"last_seen"`
}

// lsClient is one currently connected client.
type lsClient struct {
	UID   int    `json:"uid"`
	PID   int    `json:"pid"`
	Label string `json:"label"`
}

// lsLease is the idle lease of a session.
type lsLease struct {
	IdleTimeout string `json:"idle_timeout"`
	Remaining   string `json:"remaining"`
}

// Live reports whether something is serving the session: "running" (v2) or
// "live" (v1). Every other state — "stale" (v1), "stopped", "stopping",
// "crashed" and "creating" (v2) — is not live: a session that is still being
// created is not ready, one that is stopping or stopped will not take execs.
func (e lsEntry) Live() bool { return e.State == "live" || e.State == "running" }

// rawState is the state word hisn reported ("stale" when it reported none).
func (e lsEntry) rawState() string {
	if e.State == "" {
		return "stale"
	}
	return e.State
}

// clientsNote names the clients attached to a live session (hisn >= 0.4.1
// lists them; 0.4.0 does not, then the note is empty).
func clientsNote(e lsEntry) string {
	var labels []string
	for _, c := range e.Clients {
		if c.Label != "" {
			labels = append(labels, c.Label)
		}
	}
	if len(labels) == 0 {
		return ""
	}
	return " (clients: " + strings.Join(labels, ", ") + ")"
}

// Ended reports a session that is provably over: its directory is kept but
// nothing serves it — "stopped" (`hisn stop`), "crashed" (the supervisor died),
// or v1's "stale". "creating" and "stopping" are TRANSITIONAL, not ended: such a
// session may still come up or still hold its processes, and is never treated
// as dead. Unknown state words (a state Wakil does not recognise, e.g. a
// future hisn version's word) are warned about and treated as transitional:
// they are the same "not provably over" shape as creating/stopping, so the
// session gets the existing ready timeout instead of an instant failure.
func (e lsEntry) Ended() bool {
	if e.State == "stopped" || e.State == "crashed" || e.State == "stale" {
		return true
	}
	return false
}

// unknownState reports whether the state word is one Wakil does not
// recognise. Known states are live/running, stale, stopped, crashed,
// creating and stopping.
func (e lsEntry) unknownState() bool {
	switch e.State {
	case "live", "running", "stale", "stopped", "crashed", "creating", "stopping":
		return false
	}
	return true
}

// heldDesc names how a session that is not ours holds an id or a name: "LIVE"
// for a served one, else hisn's own state word (creating, stopping).
func (e lsEntry) heldDesc() string {
	if e.Live() {
		return "LIVE"
	}
	return e.rawState()
}

// transitional reports a session that is being created or stopped.
func (e lsEntry) transitional() bool { return e.State == "creating" || e.State == "stopping" }

// Stopped reports a session that was ended in order (`hisn stop`): its
// directory is kept until `hisn ls --prune` archives it.
func (e lsEntry) Stopped() bool { return e.State == "stopped" }

// maxSessionName is the longest name Wakil gives a session. hisn 0.4.0
// accepts 64 characters and refuses 80 (letters, digits, '.', '_', '-').
const maxSessionName = 64

// sessionName is "wakil-<project key>-<chat id>", the hisn name of the chat's
// session. Characters hisn refuses become '-'; a name that would exceed
// maxSessionName keeps its prefix and ends in a hash of the whole name, so it
// stays deterministic and unique.
func sessionName(projectKey, chatID string) string {
	clean := func(s string) string {
		return strings.Map(func(r rune) rune {
			switch {
			case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
				return r
			}
			return '-'
		}, s)
	}
	name := "wakil-" + clean(projectKey) + "-" + clean(chatID)
	if len(name) <= maxSessionName {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	return name[:maxSessionName-9] + "-" + hex.EncodeToString(sum[:4])
}

// sessionName is the hisn name of chat id's session under this backend.
func (b *Backend) sessionName(id string) string {
	key := b.opts.ProjectKey
	if key == "" {
		sum := sha256.Sum256([]byte(b.opts.HostCwd))
		key = hex.EncodeToString(sum[:8])
	}
	return sessionName(key, id)
}

// sessionPrefix is the prefix of every hisn session name for this workspace.
func (b *Backend) sessionPrefix() string {
	key := b.opts.ProjectKey
	if key == "" {
		sum := sha256.Sum256([]byte(b.opts.HostCwd))
		key = hex.EncodeToString(sum[:8])
	}
	clean := func(s string) string {
		return strings.Map(func(r rune) rune {
			switch {
			case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
				return r
			}
			return '-'
		}, s)
	}
	return "wakil-" + clean(key) + "-"
}

// clientLabel is how this Wakil appears in hisn's per-client audit.
func (b *Backend) clientLabel() string {
	if b.opts.ClientLabel != "" {
		return ctl.TruncateLabel(b.opts.ClientLabel)
	}
	h, err := os.Hostname()
	if err != nil || h == "" {
		h = "unknown"
	}
	return ctl.TruncateLabel("wakil@" + h)
}

// lsSchemas are the `hisn ls --json` schemas this Wakil can read. An unknown
// OR MISSING schema is an error, not a guess: a silent misparse of the state
// field made every start time out against hisn 0.4.0 before v2 was understood,
// and an empty document would otherwise read as "every session vanished".
var lsSchemas = map[string]bool{"hisn-ls/v1": true, "hisn-ls/v2": true}

// byName returns the sessions carrying name.
func byName(m map[string]lsEntry, name string) []lsEntry {
	var out []lsEntry
	for _, e := range m {
		if e.Name == name {
			out = append(out, e)
		}
	}
	return out
}

// listSessions parses `hisn ls --json` (schemas hisn-ls/v1 and hisn-ls/v2).
func (b *Backend) listSessions(ctx context.Context) (map[string]lsEntry, error) {
	out, err := b.output(ctx, false, "ls", "--json")
	if err != nil {
		if rendered, ok := ownHisnError(strings.TrimSpace(out)); ok {
			return nil, fmt.Errorf("hisn ls: %w: %s", err, rendered)
		}
		return nil, fmt.Errorf("hisn ls: %w: %s", err, strings.TrimSpace(out))
	}
	var rows struct {
		Schema   string    `json:"schema"`
		Sessions []lsEntry `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &rows); err != nil {
		return nil, fmt.Errorf("hisn ls: unexpected output %q: %w", strings.TrimSpace(out), err)
	}
	if !lsSchemas[rows.Schema] {
		return nil, fmt.Errorf("hisn ls: unsupported schema %q (this Wakil reads hisn-ls/v1 and hisn-ls/v2)", rows.Schema)
	}
	m := make(map[string]lsEntry, len(rows.Sessions))
	for _, r := range rows.Sessions {
		m[r.ID] = r
	}
	return m, nil
}

// verifyInstance reports whether the live session id is the instance carrying
// token. verified=false with a nil error means a DIFFERENT session owns the id.
func (b *Backend) verifyInstance(ctx context.Context, id, token string) (verified bool, err error) {
	host := hostnameFor(token)
	if host == "" {
		return false, fmt.Errorf("hisn inspect %s: invalid owner token length %d", id, len(token))
	}
	out, err := b.output(ctx, false, "inspect", "--session", id, "--json")
	if err != nil {
		if rendered, ok := ownHisnError(strings.TrimSpace(out)); ok {
			return false, fmt.Errorf("hisn inspect %s: %w: %s", id, err, rendered)
		}
		return false, fmt.Errorf("hisn inspect %s: %w: %s", id, err, strings.TrimSpace(out))
	}
	var r struct {
		OK     bool   `json:"ok"`
		Policy string `json:"policy"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &r); err != nil || !r.OK {
		return false, fmt.Errorf("hisn inspect %s: unexpected output", id)
	}
	// The token is 128 random bits, so a substring match cannot collide with a
	// foreign session and does not depend on hisn's TOML quoting.
	if strings.Contains(r.Policy, host) {
		return true, nil
	}
	// A different instance is only proven when the policy NAMES a hostname and
	// it is not ours. A policy without any hostname is "unknown" (an error), so
	// callers keep their record instead of discarding ownership of a session
	// that may well be ours.
	if !strings.Contains(r.Policy, "hostname") {
		return false, fmt.Errorf("hisn inspect %s: resolved policy carries no hostname; cannot verify instance", id)
	}
	return false, nil
}

// waitEnded polls `hisn ls` until id is provably over — gone (0.3) or
// stopped/crashed (0.4: the directory stays) — or the deadline passes. A
// session that is still "stopping" or "creating" is NOT over.
func (b *Backend) waitEnded(ctx context.Context, id string, d time.Duration) bool {
	deadline := time.Now().Add(d)
	ctx, cancel := context.WithDeadline(ctx, deadline.Add(2*time.Second)) // one ls may not outlive the budget
	defer cancel()
	for {
		m, err := b.listSessions(ctx)
		if err == nil {
			if e, ok := m[id]; !ok || e.Ended() {
				return true
			}
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// killSession ends session id: `hisn stop` (audited, directory kept), then a
// KILL signal if it is still served. The instance is re-verified immediately
// before EACH step, so an id that was reused by a foreign session between
// steps is never touched. hisn offers no instance-bound stop, so a residual
// window of a single CLI round trip remains: another session would have to take
// the same id inside it. The id is the chat id, which Wakil chooses, so the
// instance token (re-verified before each step) is the protection, not the size
// of the id space. It works on the ID, never the name: the id is what the owner
// record and the instance token were verified for.
func (b *Backend) killSession(ctx context.Context, id, token string) error {
	steps := [][]string{{"stop", "--session", id}, {"kill", "--session", id, "--signal", "KILL"}}
	inc := b.sessionIncarnation(id)
	for _, step := range steps {
		ok, err := b.verifyInstance(ctx, id, token)
		if err != nil {
			// inspect fails once the session is gone; that is success.
			if b.waitEnded(ctx, id, time.Second) {
				return nil
			}
			return err
		}
		if !ok {
			return fmt.Errorf("hisn session %s is no longer the instance Wakil created; not signalling it", id)
		}
		stepArgs := append([]string(nil), step...)
		if inc != "" {
			stepArgs = append(stepArgs, "--incarnation", inc)
		}
		out, err := b.output(ctx, false, stepArgs...)
		if isIncarnationMismatch(out, err) {
			return nil
		}
		if b.waitEnded(ctx, id, 5*time.Second) {
			return nil
		}
	}
	return fmt.Errorf("hisn session %s did not terminate", id)
}

// killStaleDir removes a dead session directory by id: `hisn kill --session
// id` on a stale dir (socket refused AND supervisor gone) removes it and exits
// 0 (hisn 0.2.1). This is NOT `hisn ls --prune`: it targets one exact id, not
// every dead dir on the user's account. Best effort and bounded: a failure
// leaves the dir for the next Start (which replaces it by id) or the user.
func (b *Backend) killStaleDir(ctx context.Context, id string) error {
	kctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	args := []string{"kill", "--session", id}
	if inc := b.sessionIncarnation(id); inc != "" {
		args = append(args, "--incarnation", inc)
	}
	out, err := b.output(kctx, false, args...)
	if isIncarnationMismatch(out, err) {
		return nil
	}
	return err
}

// startLocked creates the session. Caller holds the state lock.
func (b *Backend) startLocked(ctx context.Context, s sandbox.Session) (*live, error) {
	// A record left by a dead owner is reconciled first; a live owner (or an
	// unreconcilable record) means the chat is active elsewhere — unless the
	// record carries OUR instance token (0.4.1: the run process exited but the
	// supervisor lives on; a second Wakil with the same instance adopts it).
	if r, err := b.readRecord(s.ID); err == nil {
		if ownerAlive(r) {
			if r.Inst == b.inst {
				// Same instance, live owner: the session is ours and running.
				// This happens in 0.4.1 where the run process exited but the
				// supervisor lives on, and a new Wakil in the same instance
				// adopts the session. Build a live from the record.
				return b.adoptLocked(ctx, r)
			}
			return nil, fmt.Errorf("%w: chat %s is active in Wakil process %d", sandbox.ErrSessionInUse, s.ID, r.Pid)
		}
		if err := b.reconcileOneLocked(ctx, r); err != nil {
			return nil, fmt.Errorf("%w: stale session %s could not be cleaned: %w", sandbox.ErrSessionInUse, s.ID, err)
		}
	}
	sessions, err := b.listSessions(ctx)
	if err != nil {
		return nil, err
	}
	name := b.sessionName(s.ID)
	token := newToken()
	// A name is unique per user. A session that Wakil did not create (no owner
	// record, checked above) and that is live OR being created/stopped holds
	// the chat's name: refuse and say who is in it.
	for _, e := range byName(sessions, name) {
		if e.ID != s.ID && (e.Live() || e.transitional()) {
			return nil, fmt.Errorf("%w: hisn session name %q is held by the %s session %s%s", sandbox.ErrSessionInUse, name, e.heldDesc(), e.ID, clientsNote(e))
		}
	}
	var notes []string
	if ent, taken := sessions[s.ID]; taken {
		if ent.Live() || ent.transitional() {
			// Not ours (no owner record, checked above): never stopped or
			// adopted; the error gives the exact manual command (0.8.19).
			return nil, fmt.Errorf("%w: a %s hisn session %q already exists and was not created by this Wakil%s; to end it run: hisn stop --session %s", sandbox.ErrSessionInUse, ent.heldDesc(), s.ID, clientsNote(ent), s.ID)
		}
		if !ent.Ended() {
			// An unknown state word: not provably over. Nothing is replaced
			// on a guess; the user decides with the manual command.
			return nil, fmt.Errorf("%w: hisn session %q is in the unknown state %q and was not created by this Wakil; to end it run: hisn stop --session %s", sandbox.ErrSessionInUse, s.ID, ent.rawState(), s.ID)
		}
		// ENDED (stopped/crashed/stale) and no owner record (the restart
		// case: reconcile removed the dead owner's record). The directory is
		// replaced — by `hisn run --session-id` itself, nothing is killed —
		// only when it provably is a dead leftover of THIS chat made by
		// Wakil: its resolved policy carries a Wakil instance hostname and
		// its name is a Wakil generation name of this chat (0.8.19, C2). The
		// remedy for anything else is `hisn kill`: `hisn stop` on an ended
		// session is a no-op ("already stopped") and leaves the directory in
		// place (hisn 0.6.7, measured).
		if !b.dirIsWakilLeftoverOf(s.ID, name) {
			return nil, fmt.Errorf("%w: a %s hisn session %q already exists and was not created by this Wakil; to remove the stopped session directory run: hisn kill --session %s", sandbox.ErrSessionInUse, ent.rawState(), s.ID, s.ID)
		}
		note := fmt.Sprintf("replacing stale session directory for %s (hisn %s removes it: nothing answered on its control socket)", s.ID, b.opts.Binary)
		diagf("hisn: %s\n", note)
		notes = append(notes, note)
		// On hisn 0.7.2, an ended session (specifically crashed after SIGKILL) retains its
		// registered name until explicitly removed with `hisn kill --session <id>` or pruned.
		// Explicitly kill the stale directory before spawning so hisn 0.7.2 releases the name.
		if err := b.killStaleDir(ctx, s.ID); err != nil {
			diagf("hisn: killStaleDir on %s: %v\n", s.ID, err)
		}
	}
	// A CRASHED or STOPPED leftover keeps its name reserved in hisn's name
	// registry (hisn 0.6.7, measured: `hisn stop` and `hisn kill` both keep
	// it; only `ls --prune` releases it, and Wakil never prunes). So every
	// generation of a chat uses a name no earlier generation used: the plain
	// chat name plus a suffix from THIS start's instance token. Before
	// 0.8.19 the plain name was reused and hisn refused it with "name is
	// already in use" — the resumed-chat failure after a Wakil restart.
	//
	// A stopped or crashed directory of this id is NOT removed by Wakil:
	// removal frees nothing (the name stays registered) and can hide a live
	// session from `hisn ls`. `hisn run --session-id` replaces it itself, as
	// the note above says.

	startNet := "host"
	if b.opts.Surface.Network == "open" {
		startNet = "open"
	}
	rec := record{ID: s.ID, Pid: os.Getpid(), PidStart: procStart(os.Getpid()), Token: token, Name: name, Cwd: s.HostCwd, Inst: b.inst, Network: startNet}
	if err := b.createRecord(rec); err != nil {
		if errors.Is(err, errSessionInUse) {
			return nil, fmt.Errorf("%w: %w", sandbox.ErrSessionInUse, err)
		}
		return nil, err
	}

	sup, err := b.runSession(ctx, rec, notes)
	if err != nil {
		if sup != nil && !b.abortStartLocked(rec, sup) {
			// The supervisor could not be reaped: hand back an obligation so the
			// backend keeps retrying (Start/Stop/Close) instead of forgetting a
			// process that may still be running.
			return b.newLive(rec, sup), err
		}
		if sup == nil {
			b.removeRecord(rec.ID) // nothing was ever spawned
		}
		return nil, err
	}
	rec.Started = true
	rec.Incarnation = b.readSessionIncarnation(rec.ID)
	if b.opts.Surface.Profile != "" {
		rec.Mode, rec.SupPid = "named", sup.pid()
		rec.SupStart = procStart(rec.SupPid)
	}
	if err := b.rewriteRecord(rec); err != nil {
		if !b.abortStartLocked(rec, sup) {
			return b.newLive(rec, sup), fmt.Errorf("hisn: updating owner record: %w", err)
		}
		return nil, fmt.Errorf("hisn: updating owner record: %w", err)
	}
	l := b.newLive(rec, sup)
	b.awaitKVR(l)
	return l, nil
}

// adoptLocked adopts a live session whose owner record carries this Wakil's
// instance token. This is the 0.4.1 recovery path: the run process exited but
// the supervisor lives on; a second Wakil in the same instance finds the
// session via `hisn ls --json`, reads the supervisor pid, and tracks it.
func (b *Backend) adoptLocked(ctx context.Context, r record) (*live, error) {
	sessions, err := b.listSessions(ctx)
	if err != nil {
		return nil, err
	}
	ent, ok := sessions[r.ID]
	if !ok || !ent.Live() {
		// The session is gone; report it as in-use so startLocked's caller
		// can retry or report the error.
		return nil, fmt.Errorf("%w: adopt: session %s is not live", sandbox.ErrSessionInUse, r.ID)
	}
	// The id being live says nothing about WHOSE session it is: the token
	// must match before the session (and later a stop of it) is adopted
	// (0.8.19, C2). A mismatch is never an adoption.
	ok, err = b.verifyInstance(ctx, r.ID, r.Token)
	if err != nil {
		return nil, fmt.Errorf("%w: adopt: session %s token check failed: %w", sandbox.ErrSessionInUse, r.ID, err)
	}
	if !ok {
		return nil, fmt.Errorf("%w: adopt: session %s is not this Wakil's instance", sandbox.ErrSessionInUse, r.ID)
	}
	sup := &supervisorProc{
		stderr:    newRingBuffer(supervisorStderrCap),
		logPath:   b.supervisorLogPath(r.ID),
		exited:    make(chan struct{}),
		logged:    make(chan struct{}),
		supExited: make(chan struct{}),
	}
	close(sup.exited)
	close(sup.logged) // nothing to log — the run process is long gone
	if err := b.trackSupervisor(ctx, sup, r.ID); err != nil {
		return nil, err
	}
	if r.Incarnation == "" {
		r.Incarnation = b.readSessionIncarnation(r.ID)
		_ = b.rewriteRecord(r)
	}
	l := b.newLive(r, sup)
	return l, nil
}

func (b *Backend) newLive(rec record, sup *supervisorProc) *live {
	lctx, cancel := context.WithCancel(context.Background())
	netMode := rec.Network
	if netMode == "" {
		if b.opts.Surface.Network == "open" {
			netMode = "open"
		} else {
			netMode = "host"
		}
	}
	inc := rec.Incarnation
	if inc == "" {
		inc = b.readSessionIncarnation(rec.ID)
	}
	l := &live{id: rec.ID, token: rec.Token, incarnation: inc, runtimeRoot: b.primaryRuntimeRoot(), ctx: lctx, cancel: cancel, sup: sup,
		name: rec.Name, label: b.clientLabel(), inst: b.inst + "." + rec.Token[:6], network: netMode}
	// When the supervisor dies the session is over: end every in-flight hisn
	// client bound to it (they would otherwise be talking to a dead socket).
	go func() {
		if sup.detachExited {
			<-sup.supExited
		} else {
			<-sup.exited
		}
		cancel()
	}()
	return l
}

// sessionArgs is the single `hisn run --detach` command line builder. The
// network comes from the profile's [policy], not from a CLI override.
// `-v` is REQUIRED: hisn prints nothing to stderr without it, so a failed
// start would be undiagnosable. `--ready-fd 3` (0.2.1): hisn writes "ready\n"
// to fd 3 once the session is live — the write end of the readiness pipe,
// passed as the child's fd 3 via ExtraFiles. Nothing weaker than that line
// plus a `live` confirm passes.
func sessionArgs(id, name, profile, cwd string, ro, rw []string, extra ...string) []string {
	a := []string{"run", "--detach", "-v", "--session-id", id,
		"--profile", profile, "--cwd", cwd, "--ready-fd", "3", "--name", name}
	for _, p := range ro {
		a = append(a, "--grant", p+":ro")
	}
	for _, p := range rw {
		a = append(a, "--grant", p+":rw")
	}
	a = append(a, extra...)
	return a
}

// launch is everything needed to start one session: the supervisor command
// line, its working directory and how the instance is identified afterwards.
type launch struct {
	args []string
	dir  string // supervisor process cwd ("" = inherit)
	mode string // "policy" | "profile" | "named"
	// persist is the generated profile's [home] persist path ("" when none, or
	// for a named profile, which Wakil does not generate).
	persist string
}

// prepareLaunch renders and validates what hisn is started with. Two modes:
//
//   - profile: a generated hisn-profile/v1 file (`--profile`);
//   - named: a hisn profile chosen by the project (hisn.profile), used as is;
//     Wakil only adds initial grants.
//
// Wakil never writes a risk_ack: the profile carries whatever the user put in
// the project file, and hisn refuses a mismatch.
func (b *Backend) prepareLaunch(ctx context.Context, rec record) (launch, error) {
	s := b.opts.Surface
	if s.Profile != "" {
		// A named profile gets no session gitconfig. Signing or identity that
		// Wakil was asked for would be dropped silently, so refuse (review B2a).
		if b.opts.GitName != "" || b.opts.GitEmail != "" || b.opts.SigningKey != "" {
			return launch{}, fmt.Errorf("hisn named profile %q cannot carry git identity or ssh signing; drop sandbox.hisn.profile or unset ssh_signing and git_identity_*", s.Profile)
		}
		if err := os.MkdirAll(b.procCwd(), 0o700); err != nil {
			return launch{}, fmt.Errorf("hisn supervisor cwd: %w", err)
		}
		return launch{args: sessionArgs(rec.ID, rec.Name, s.Profile, rec.Cwd, s.MountsRO, s.MountsRW), dir: b.procCwd(), mode: "named"}, nil
	}
	s, err := b.withGitConfig(s)
	if err != nil {
		return launch{}, err
	}
	pp := policyParams{Cwd: rec.Cwd, Home: b.opts.HomeRoot, Hostname: hostnameFor(rec.Token),
		Network: b.opts.Surface.Network, GrantableRW: b.opts.GrantableRW, EnvPass: b.signingEnvPass(), ShmSize: b.opts.ShmSizeMB, TmpSize: b.opts.TmpSizeMB}
	vctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if b.kvrSocket != "" && b.opts.Surface.Profile == "" {
		// The socket directory must be a plain directory Wakil owns and no
		// stale socket may linger (hisn does not clean it).
		if err := PrepareKVRDir(rec.Cwd, b.kvrSocket); err != nil {
			if !errors.Is(err, ErrKVRInUse) {
				return launch{}, fmt.Errorf("staging (kvr): %w", err)
			}
			// A project-declared socket that another Wakil still serves: do
			// not unlink it and do not start a second server on it.
			b.dropKVRService()
			b.setKVRNote("off (" + err.Error() + ")")
		}
	}
	homeP, err := b.homePersist(s)
	if err != nil {
		return launch{}, err
	}
	prof, err := buildProfile(pp, s, homeP)
	if err != nil {
		return launch{}, err
	}
	if err := checkProfileTrust(b.profilePath(rec.ID), rec.Cwd, b.opts.HomeRoot, s.MountsRW); err != nil {
		return launch{}, err
	}
	if err := os.MkdirAll(b.procCwd(), 0o700); err != nil {
		return launch{}, fmt.Errorf("hisn supervisor cwd: %w", err)
	}
	if err := os.WriteFile(b.profilePath(rec.ID), prof, 0o600); err != nil {
		return launch{}, fmt.Errorf("writing hisn profile: %w", err)
	}
	endVal := timeline.Begin("hisn profile validate (+ rootfs lookup)")
	out, verr := b.output(vctx, false, "profile", "validate", b.profilePath(rec.ID))
	endVal()
	if verr != nil {
		return launch{}, rootfsError(validateError(verr, out), s.Rootfs)
	}
	signPlan, err := resolveGitSigning(ctx, b.opts, rec.Cwd)
	if err != nil {
		return launch{}, err
	}
	return launch{args: sessionArgs(rec.ID, rec.Name, b.profilePath(rec.ID), rec.Cwd, nil, nil, signPlan.Args...), dir: b.procCwd(), mode: "profile", persist: homeP}, nil
}

// validateError turns `hisn profile validate` output into an error; the risk
// codes get their own type so callers can name the project key.
func validateError(err error, out string) error {
	msg := strings.TrimSpace(out)
	if i := strings.Index(msg, "E_RISK_ACK_"); i >= 0 {
		return &RiskAckError{Detail: strings.TrimSpace(msg[i:]) + "; run `wakil sandbox trust` to review and acknowledge it"}
	}
	// Fail closed: when hisn refuses network = "open" (kernel too old,
	// Yama ptrace_scope too high, or missing DNS upstream), name the
	// reason and how to switch back. Never fall back to a wider mode.
	if strings.Contains(msg, "network") && strings.Contains(msg, "open") {
		return fmt.Errorf("hisn refused the open network mode: %s; switch back with /network host or sandbox.hisn.network_mode = \"host\" (Wakil never falls back to a wider mode)", msg)
	}
	// Fallback for everything else: a whole-output hisn-error/v1 object
	// (hisn 0.6.3+ --json commands) surfaces as code+message. Plain text
	// passes through byte-identical below.
	if rendered, ok := ownHisnError(msg); ok {
		return fmt.Errorf("hisn profile validate failed: %w: %s", err, rendered)
	}
	return fmt.Errorf("hisn profile validate failed: %w: %s", err, msg)
}

// rootfsError maps hisn's missing-rootfs failure to the actionable fix from
// the plan. Other errors pass through unchanged.
func rootfsError(err error, rootfs string) error {
	if rootfs == "" || err == nil {
		return err
	}
	if strings.Contains(err.Error(), "rootfs.path") && strings.Contains(err.Error(), "No such file") {
		if filepath.IsAbs(rootfs) {
			return fmt.Errorf("rootfs %q is not a directory: %w", rootfs, err)
		}
		return fmt.Errorf("rootfs %q is not in the hisn store; fix: hisn rootfs import %s --from-image %s: %w", rootfs, rootfs, rootfs, err)
	}
	return err
}

// RiskAckError means the profile needs a risk acknowledgement the project file
// does not carry (or carries wrongly). Wakil never supplies one itself.
type RiskAckError struct {
	Label  string // the computed label, when known
	Detail string // hisn's message
}

func (e *RiskAckError) Error() string {
	l := ""
	if e.Label != "" {
		l = " (label " + e.Label + ")"
	}
	return "sandbox: this workspace's sandbox risk is not acknowledged" + l +
		" — " + e.Detail + " (Wakil never acknowledges a risk on your behalf)"
}

// runSession prepares + validates the launch, spawns the supervisor (0.4.0: it
// IS the session and never returns while it lives; >= 0.4.1: it exits 0 once
// the detached supervisor is up, see waitReady), waits until the session is
// provably ready and verifies it is the instance we just created. The returned
// supervisor is non-nil whenever one was spawned, success or not, so the caller
// can reap it. On any error after the spawn the supervisor is already killed
// (best effort) and the error carries its exit status and captured stderr.
func (b *Backend) runSession(ctx context.Context, rec record, notes []string) (*supervisorProc, error) {
	if err := os.MkdirAll(b.opts.HomeRoot, 0o700); err != nil {
		return nil, fmt.Errorf("hisn home_root: %w", err)
	}
	l, err := b.prepareLaunch(ctx, rec)
	if err != nil {
		return nil, err
	}
	endSpawn := timeline.Begin("hisn run --detach (spawn supervisor)")
	sup, readyR, err := b.startSupervisor(b.supervisorLogPath(rec.ID), l.dir, notes, l.args...)
	endSpawn()
	if err != nil {
		return nil, fmt.Errorf("hisn run --detach: %w", err)
	}
	defer readyR.Close()
	if b.afterSpawn != nil {
		b.afterSpawn(sup)
	}
	endReady := timeline.Begin("hisn session ready (ready line + 2 probes)")
	rerr := b.waitReady(ctx, rec.ID, rec.Name, sup, readyR)
	endReady()
	if err := rerr; err != nil {
		b.reapSupervisor(sup)
		return sup, b.withSupervisorStderr(err, sup)
	}
	var err2 error
	if l.mode != "named" {
		// (A named profile brings its own hostname, so the token cannot prove
		// the instance there; the supervisor process handle (exact, unreaped)
		// and the --ready-fd line do. The owner record keeps pid+starttime for
		// Reconcile.)
		var ok bool
		endVer := timeline.Begin("hisn verify instance (inspect)")
		ok, err2 = b.verifyInstance(ctx, rec.ID, rec.Token)
		endVer()
		if err2 == nil && !ok {
			err2 = fmt.Errorf("hisn session %s is not the instance Wakil created", rec.ID)
		}
	}
	if err2 == nil && l.mode != "policy" {
		// The running session must not be riskier than what the user acknowledged.
		endRisk := timeline.Begin("hisn verify risk (inspect)")
		_, err2 = b.verifyRisk(ctx, rec.ID, l.persist)
		endRisk()
	}
	if err := err2; err != nil {
		b.reapSupervisor(sup)
		return sup, b.withSupervisorStderr(err, sup)
	}
	return sup, nil
}

// withSupervisorStderr appends the supervisor's exit state and captured stderr.
// When the session was started with network = "open" and hisn's own output
// names that mode (its refusal: kernel older than 6.7, Yama ptrace_scope,
// no DNS upstream, ...), hisn's line leads the error and the way back to
// "host" follows it; the full stderr stays in the tail. (The kernel floor
// is 6.7 since hisn 0.6.2, which enforces open mode via Landlock TCP rules.)
//
// Hisn 0.7.x: a supervisor stderr carrying E_GPU_UNAVAILABLE or
// E_LIMITS_UNAVAILABLE maps to the typed GPUError / LimitsError (never a
// bare "exit status 125"); every other 125 keeps the generic path.
func (b *Backend) withSupervisorStderr(err error, sup *supervisorProc) error {
	msg := sup.stderrText()
	if msg == "" {
		msg = "(no output)"
	}
	// Gate: exit 125, the feature in the effective surface, and the code on a
	// `hisn:` diagnostic line. Unanchored the token could be printed by a repo
	// service or appear in a path, relabelling an unrelated start failure
	// (Mashūra C3 blocking 2).
	if mapped := mapSupervisorError(msg, ""); mapped != nil {
		if sup.exitStatus() == "exit status 125" && b.surfaceRequests(mapped) {
			detail := supervisorDetail(msg)
			var ge *GPUError
			var le *LimitsError
			switch {
			case errors.As(mapped, &ge):
				return &GPUError{Detail: detail}
			case errors.As(mapped, &le):
				return &LimitsError{Detail: detail}
			}
		}
	}
	full := fmt.Errorf("%w (supervisor %s; log %s); stderr: %s", err, sup.exitStatus(), sup.logPath, msg)
	if b.opts.Surface.Network == "open" {
		if line := openRefusalLine(msg); line != "" {
			return fmt.Errorf("hisn refused the open network mode: %s; switch back with /network host or sandbox.hisn.network_mode = \"host\" (Wakil never falls back to a wider mode): %w", line, full)
		}
	}
	return full
}

// openRefusalLine returns the first line of hisn's output that names
// network = "open" (hisn's own refusal text), trimmed, or "".
func openRefusalLine(out string) string {
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); strings.Contains(l, `network = "open"`) {
			return l
		}
	}
	return ""
}

// runtimeRoots mirrors hisn's session-directory candidates, in preference order:
// $XDG_RUNTIME_DIR/hisn, then /tmp/hisn-$UID. XDG_RUNTIME_DIR is read from the
// environment hisn is actually given (see clientEnvAllow), not Wakil's own.
// Each root is included only if its parent directory exists, mirroring hisn
// v0.6.7's pick_root (src/session.rs:42-48): the first candidate whose
// parent exists wins. This prevents a mismatch where Wakil reads a root whose
// parent does not exist on disk while hisn picks a different one.
func (b *Backend) runtimeRoots() []string {
	var roots []string
	for _, kv := range b.baseEnv() {
		if v, ok := strings.CutPrefix(kv, "XDG_RUNTIME_DIR="); ok && strings.HasPrefix(v, "/") {
			root := filepath.Join(v, "hisn")
			if parent := filepath.Dir(root); parentExists(parent) {
				roots = append(roots, root)
			}
			break
		}
	}
	return append(roots, fmt.Sprintf("/tmp/hisn-%d", os.Getuid()))
}

// parentExists reports whether dir exists and is a directory.
func parentExists(dir string) bool {
	fi, err := os.Stat(dir)
	return err == nil && fi.IsDir()
}

// clientLabel is how this Wakil appears in hisn's per-client audit.

// primaryRuntimeRoot is where THIS instance's session directory lives (the
// first runtime root; hisn uses it for the run that just started).
func (b *Backend) primaryRuntimeRoot() string { return b.runtimeRoots()[0] }

func (b *Backend) readSessionIncarnation(id string) string {
	if id == "" {
		return ""
	}
	raw, err := os.ReadFile(b.sessionJSONPath(id))
	if err != nil {
		return ""
	}
	var meta struct {
		Incarnation string `json:"incarnation"`
	}
	if err := json.Unmarshal(raw, &meta); err == nil {
		return meta.Incarnation
	}
	return ""
}

func (b *Backend) sessionIncarnation(id string) string {
	if r, err := b.readRecord(id); err == nil && r.Incarnation != "" {
		return r.Incarnation
	}
	return b.readSessionIncarnation(id)
}

// pruneScopedRuntimeRoot runs `hisn ls --prune --runtime-root <dir> --name-prefix <prefix>`
// to clean stopped or crashed sessions belonging to this workspace without touching foreign sessions.
func (b *Backend) pruneScopedRuntimeRoot(ctx context.Context) error {
	rt := b.primaryRuntimeRoot()
	if !filepath.IsAbs(rt) {
		return nil
	}
	fi, err := os.Lstat(rt)
	if err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 || fi.Mode().Perm() != 0o700 {
		return nil
	}
	if stat, ok := fi.Sys().(*syscall.Stat_t); ok && int(stat.Uid) != os.Geteuid() {
		return nil
	}
	prefix := b.sessionPrefix()
	if prefix == "" {
		return nil
	}
	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err = b.output(pctx, false, "ls", "--prune", "--runtime-root", rt, "--name-prefix", prefix)
	return err
}

// sessionState classifies id as hisn itself does: "live" (something answers on
// the control socket), "missing" (no directory), or the not-live state hisn
// reports: "stopped" (ended with `hisn stop`, directory kept), "crashed",
// "creating", "stopping" (hisn-ls/v2) or "stale" (v1: the directory exists,
// nothing answers). `hisn ls --session ID` prints no state word (it lists
// grants), so the state comes from `hisn ls --json`.
func (b *Backend) sessionState(ctx context.Context, id string) (string, error) {
	m, err := b.listSessions(ctx)
	if err != nil {
		return "", err
	}
	ent, ok := m[id]
	switch {
	case !ok:
		return "missing", nil
	case ent.Live():
		return "live", nil
	}
	return ent.rawState(), nil
}

// ready is one readiness probe: the session must be reported `live` by `hisn ls`
// AND answer `hisn ls --session ID`. Anything else, including an error, is "not
// ready" with the reason.
func (b *Backend) ready(ctx context.Context, id, name string) (bool, string) {
	m, err := b.listSessions(ctx)
	if err != nil {
		return false, err.Error() // already prefixed "hisn ls: ..."
	}
	ent, ok := m[id]
	switch {
	case !ok:
		return false, "hisn ls reports the session missing"
	case ent.unknownState():
		// An unrecognised state word from a newer hisn： warn and treat the
		// session as transitional — the existing ready timeout applies, so a
		// future word can't turn this into an instant failure.
		return false, fmt.Sprintf("hisn ls reports an unknown session state %q — treating as transitional (not yet live)", ent.rawState())
	case !ent.Live():
		return false, fmt.Sprintf("hisn ls reports the session %s", ent.rawState())
	case name != "" && ent.Name != name:
		// The name is how the session is found by other clients (attach, a
		// second Wakil): it must point at THIS session.
		return false, fmt.Sprintf("hisn ls reports the session as %q, want %q", ent.Name, name)
	}
	if out, err := b.output(ctx, false, "ls", "--session", id); err != nil {
		if rendered, ok := ownHisnError(strings.TrimSpace(out)); ok {
			return false, fmt.Sprintf("hisn ls --session: %v: %s", err, rendered)
		}
		return false, fmt.Sprintf("hisn ls --session: %v: %s", err, strings.TrimSpace(out))
	}
	return true, ""
}

// waitReady blocks until the session is READY, for at most b.readyTimeout.
// Ready means, all at once: the supervisor process has not exited, hisn wrote
// the whole "ready\n" line to the readiness pipe (`--ready-fd`, hisn >= 0.2.1),
// `hisn ls` reports the session `live`, and the same holds again one poll
// interval later (confirm probe). There is no weaker path: a partial line
// without "\n", `stale`, missing, an error, an exited supervisor or a timeout
// is "not ready". The 0.2.0 polling loop is gone: the pipe read replaces it.
//
// In 0.4.1 the run process exits 0 right after printing the ready line. That
// exit is SUCCESS, not death: the supervisor lives on. The run-exit is detected
// by sup.hasExited() being true right after the ready line arrives — in that
// case the supervisor is found by `hisn ls --json` and its pid is read from
// <session-dir>/supervisor.pid; the session is tracked by that pid, not the
// run process. In 0.4.0 the run process stays alive (it IS the supervisor), so
// sup.hasExited() stays false and the behavior is unchanged.
func (b *Backend) waitReady(ctx context.Context, id, name string, sup *supervisorProc, readyR *os.File) error {
	deadline := time.Now().Add(b.readyTimeout)
	// readyLine reads the one "ready\n" line hisn writes to fd 3, with the
	// remaining budget. An EOF (all writers gone: supervisor exited or never
	// passed --ready-fd) is a definitive not-ready, not a poll timeout. It
	// returns eof=true so the caller still probes `hisn ls` once: the recorded
	// reason then says what hisn itself thinks of the session (e.g. `stale`).
	readReady := func() (ok bool, eof bool, why string) {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false, false, ""
		}
		if err := readyR.SetReadDeadline(time.Now().Add(remaining)); err != nil {
			return false, false, "setting readiness pipe deadline: " + err.Error()
		}
		line, err := bufio.NewReader(readyR).ReadString('\n')
		if err == nil && strings.TrimSpace(line) != "ready" {
			return false, false, fmt.Sprintf("unexpected readiness line %q", line)
		}
		if err == nil {
			return true, false, ""
		}
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return false, false, "readiness pipe: " + err.Error()
		}
		if sup.hasExited() {
			return false, false, "" // the exit check below reports it with stderr
		}
		// EOF: no "ready\n" will ever arrive. Probe `hisn ls` once for the
		// session's own verdict — usually "stale" — and record that.
		pctx, cancel := context.WithTimeout(ctx, min(time.Until(deadline), 2*time.Second))
		state, serr := b.sessionState(pctx, id)
		cancel()
		if serr == nil {
			return false, true, fmt.Sprintf("hisn ls reports the session %s (no readiness line)", state)
		}
		return false, true, "readiness pipe: " + err.Error()
	}
	probe := func() (bool, string) {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false, "" // out of time: no probe, and no reason to overwrite the last one
		}
		pctx, cancel := context.WithTimeout(ctx, min(remaining, 2*time.Second))
		defer cancel()
		ok, why := b.ready(pctx, id, name)
		if !ok && pctx.Err() != nil {
			// The probe was cut short by the deadline: its failure says nothing
			// about the session, so it must not replace the last real reason.
			return false, ""
		}
		return ok, why
	}
	var last string
	gotReady := false // latch: the "ready\n" line was received once; don't re-read the pipe
	// checkRunExit handles a non-blocking run-process exit when !sup.detachExited:
	// exit 0 is 0.4.1 detach (switch to tracking the real supervisor), non-zero is
	// a genuine start failure.
	checkRunExit := func(failErr error) error {
		if sup.detachExited || !sup.hasExited() {
			return nil
		}
		if sup.waitErr == nil {
			return b.trackSupervisor(ctx, sup, id)
		}
		return failErr
	}
	for {
		if !gotReady && sup.hasExited() && !sup.detachExited {
			return fmt.Errorf("hisn run --detach exited before the session was ready (last probe: %s)", orNone(last))
		}
		if !gotReady {
			ok, _, why := readReady()
			if !ok && why != "" {
				last = why
			}
			if ok {
				gotReady = true
				// 0.4.1: if the run process already exited 0 right after the
				// ready line, track the real supervisor now. Do not block here
				// waiting for an exit — a 0.4.0 supervisor stays alive, and
				// burning readiness budget before the first probe starves
				// diagnostics on short timeouts. Any later 0.4.1 exit is picked
				// up during probing and the readyPoll confirmation window.
				if err := checkRunExit(fmt.Errorf("hisn run --detach exited before the session was ready: %s", sup.exitStatus())); err != nil {
					return err
				}
			}
		}
		if gotReady {
			// Confirm: `live` now, and still live one interval later.
			ok, why := probe()
			if !ok {
				if why != "" {
					last = why
				}
				if err := checkRunExit(fmt.Errorf("hisn run --detach exited right after the readiness line")); err != nil {
					return err
				}
			} else {
				// In 0.4.0: wait for the supervisor to stay alive through one
				// poll interval. In 0.4.1: the run process already exited, so
				// the second probe IS the confirmation.
				if !sup.detachExited {
					select {
					case <-sup.exited:
						if err := checkRunExit(fmt.Errorf("hisn run --detach exited right after the session became ready")); err != nil {
							return err
						}
					case <-ctx.Done():
						return fmt.Errorf("waiting for hisn session %s: %w", id, ctx.Err())
					case <-time.After(readyPoll):
					}
				}
				ok2, why2 := probe()
				if err := checkRunExit(fmt.Errorf("hisn run --detach exited right after the session became ready")); err != nil {
					return err
				}
				if ok2 && !sup.hasExited() {
					return nil
				} else if sup.hasExited() && !sup.detachExited {
					return fmt.Errorf("hisn run --detach exited right after the session became ready")
				} else if sup.hasExited() && sup.detachExited {
					return fmt.Errorf("hisn supervisor for session %s exited after the session became ready", id)
				} else if why2 != "" {
					last = "second probe failed: " + why2
				}
			}
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("hisn session %s not ready after %s (%s)", id, b.readyTimeout, orNone(last))
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for hisn session %s: %w", id, ctx.Err())
		case <-sup.exited:
			if sup.detachExited {
				continue
			}
		case <-time.After(readyPoll):
		}
	}
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// reapSupervisor makes sure the supervisor is gone: SIGKILL, then Wait (bounded).
// The supervisor holds the namespaces; killing it makes its init die through its
// own PDEATHSIG. It reports whether the process was reaped.
func (b *Backend) reapSupervisor(sup *supervisorProc) bool {
	if sup.hasExited() {
		return true
	}
	sup.kill()
	return sup.waitExit(b.stopWait)
}

// abortStartLocked cleans up after a failed start. On hisn 0.4.0 the
// supervisor handle makes this exact: the process Wakil spawned is killed and
// reaped, never a session found by id. On hisn >= 0.4.1 the run process has
// already exited 0 and the session is ended through stopDetached (identity
// proven first). The runtime directory is hisn's to clean (0.2.1: `hisn kill`
// on a stale dir removes it, exit 0). It reports whether nothing of ours is
// left running (true) or a cleanup obligation remains (false; the record is
// kept).
func (b *Backend) abortStartLocked(rec record, sup *supervisorProc) bool {
	if sup.detachExited || sup.runExitedOK() {
		if err := b.stopDetached(context.Background(), rec.ID, rec.Token, sup); err != nil {
			diagf("hisn: failed start of %s: %v\n", rec.ID, err)
			return false
		}
	}
	if !b.reapSupervisor(sup) {
		return false
	}
	// After the reap the dir is dead by construction ONLY when this start
	// created it. `hisn kill --session` kills a LIVE session under that id
	// (hisn 0.6.7, measured), and after a failed start the id's directory
	// usually belongs to the OLDER session of this chat, not to anything
	// this start made (0.8.19, docs/plans/session-resume-sandbox.md F4). So
	// the directory is cleaned by exact id only when it provably carries
	// this start's instance token; otherwise it is left alone.
	if !b.dirCarriesToken(rec.ID, rec.Token) {
		diagf("hisn: failed start of %s: leaving the session directory in place (it is not the one this start created)\n", rec.ID)
	} else if err := b.killStaleDir(context.Background(), rec.ID); err != nil {
		diagf("hisn: failed start of %s: could not clean stale dir: %v\n", rec.ID, err)
	}
	b.removeRecord(rec.ID)
	return true
}

// dirCarriesToken reports whether the session directory of id carries
// token as its instance hostname, read from the resolved policy hisn
// writes at creation (policy.resolved.toml, kept by a stopped session
// too). A missing or unreadable file is "not ours": nothing is ever
// signalled or removed on a guess.
func (b *Backend) dirCarriesToken(id, token string) bool {
	host := hostnameFor(token)
	if host == "" {
		return false
	}
	raw, err := os.ReadFile(filepath.Join(b.primaryRuntimeRoot(), id, "policy.resolved.toml"))
	if err != nil {
		return false
	}
	return strings.Contains(string(raw), host)
}

// dirIsWakilLeftoverOf reports whether the session directory under id is
// provably a dead leftover of THIS chat made by Wakil: its resolved policy
// carries a Wakil instance hostname (wakil-<16 hex>) and its recorded name
// is a Wakil generation name of the chat's plain name (plain or
// plain-<6 hex>). Anything else — a foreign name, a foreign hostname, an
// unreadable file — is not ours. Only ended directories are ever judged
// this way; nothing is signalled on it.
func (b *Backend) dirIsWakilLeftoverOf(id, plainName string) bool {
	dir := filepath.Join(b.primaryRuntimeRoot(), id)
	pol, err := os.ReadFile(filepath.Join(dir, "policy.resolved.toml"))
	if err != nil {
		return false
	}
	if !strings.Contains(string(pol), `hostname = "wakil-`) {
		return false
	}
	n := ""
	if nb, err := os.ReadFile(filepath.Join(dir, "name")); err == nil {
		n = strings.TrimSpace(string(nb))
	} else if raw, err := os.ReadFile(filepath.Join(dir, "session.json")); err == nil {
		var s struct {
			Name *string `json:"name"`
		}
		if err := json.Unmarshal(raw, &s); err == nil && s.Name != nil {
			n = *s.Name
		}
	} else {
		return false
	}
	if n == plainName {
		return true
	}
	// A generation name is the plain name with a 6-hex suffix; when the
	// plain name alone would exceed the cap the suffix REPLACES the tail
	// (generationName). Judge both shapes against the plain name.
	base := plainName
	if len(base)+7 > maxSessionName {
		base = plainName[:maxSessionName-7]
	}
	suf, ok := strings.CutPrefix(n, base+"-")
	if !ok || (len(suf) != 6 && len(suf) != 8) {
		// 6 hex is this release's generation suffix; 8 hex is the suffix
		// 0.8.18 and earlier minted (shortHash): a genuine leftover of an
		// older Wakil must still be recognised after an upgrade.
		return false
	}
	for _, c := range suf {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// stopLocked ends the session described by l. Caller holds the state lock.
// In 0.4.0 the supervisor handle is exact and Wakil spawned it, so it is
// reaped UNCONDITIONALLY: `hisn stop` ends the session in order, then the
// handle proves it (wait capped, SIGKILL on the cap, wait again). In 0.4.1
// the run process already exited; the supervisor lives on, so `hisn stop`
// is sent and the session's liveness is checked via `hisn ls --json` (state
// running → stopped/crashed/gone).
// Only the bookkeeping is gated on the owner record: a record that belongs
// to another instance is left alone and reported. Idempotent: a session that
// is already gone (supervisor exited, or `hisn kill` reporting "no such
// session") is a finished stop.
func (b *Backend) stopArgs(id, inc string) []string {
	args := []string{"stop", "--session", id}
	if inc != "" {
		args = append(args, "--incarnation", inc)
	} else if recorded := b.sessionIncarnation(id); recorded != "" {
		args = append(args, "--incarnation", recorded)
	}
	return args
}

func (b *Backend) stopLocked(ctx context.Context, l *live) error {
	if l.sup != nil && !l.sup.detachExited && !l.sup.hasExited() {
		// 0.4.0: the run process IS the supervisor. Reap it.
		endStop := timeline.Begin("hisn stop (client round trip)")
		kctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), b.stopWait)
		args := b.stopArgs(l.id, l.incarnation)
		out, err := b.output(kctx, false, args...)
		cancel()
		endStop()
		if err != nil && isIncarnationMismatch(out, err) {
			return nil
		}
		endWait := timeline.Begin("supervisor exit wait")
		exited := l.sup.waitExit(b.stopWait)
		endWait()
		if !exited {
			defer timeline.Detail("supervisor KILL grace expired", "SIGKILL sent")()
			l.sup.kill()
			if !l.sup.waitExit(b.stopWait) {
				return fmt.Errorf("hisn stop: supervisor of session %s (pid %d) did not exit after SIGKILL", l.id, l.sup.pid())
			}
		}
	} else if l.sup != nil && (l.sup.detachExited || l.sup.runExitedOK()) {
		// hisn >= 0.4.1: the run process already exited 0; the detached
		// supervisor (tracked, or untracked after a failed tracking) lives on.
		if err := b.stopDetached(ctx, l.id, l.token, l.sup); err != nil {
			return err
		}
	}
	r, err := b.readRecord(l.id)
	switch {
	case err == nil:
		if r.Token != l.token || r.Pid != os.Getpid() {
			return fmt.Errorf("hisn stop: owner record for %s belongs to another instance; supervisor stopped, record left in place", l.id)
		}
	case errors.Is(err, os.ErrNotExist):
		// Already cleaned up (idempotent).
	default:
		return fmt.Errorf("hisn stop: owner record for %s unreadable: %w", l.id, err)
	}
	// After OUR supervisor is reaped, a `live` socket on the id is a
	// REPLACEMENT by a foreign session: leave it alone (the id is no longer
	// ours). A "stopped" directory is the intended end state of `hisn stop`:
	// it stays, audited. Wakil no longer prunes, so a stopped/crashed dir
	// is left for the user to prune or the next Start to replace by id.
	sctx, scancel := context.WithTimeout(context.WithoutCancel(ctx), b.stopWait)
	state, serr := b.sessionState(sctx, l.id)
	scancel()
	if serr == nil {
		switch state {
		case "live":
			diagf("hisn: session %s answers on its socket after our supervisor exited; a foreign session, not touched\n", l.id)
		case "crashed", "stale":
			// Our supervisor is gone and the dir is dead. Clean it up by
			// exact id — NOT `hisn ls --prune` (not scoped to the caller's
			// root) — and only when the directory provably carries our
			// instance token: `hisn kill --session` kills a LIVE session
			// (hisn 0.6.7), and the id may have been taken by a foreign one
			// (0.8.19, C2). Not ours: left alone.
			if !b.dirCarriesToken(l.id, l.token) {
				diagf("hisn: session %s: leaving the session directory in place (it is not this Wakil's instance)\n", l.id)
			} else if err := b.killStaleDir(ctx, l.id); err != nil {
				diagf("hisn: session %s: could not clean stale dir: %v\n", l.id, err)
			}
		}
	}
	b.removeRecord(l.id)
	return nil
}

// stopDetached ends a hisn >= 0.4.1 session whose run process already exited
// 0: `hisn stop --session id`, then a wait on the supervisor pid (SIGKILL on
// the cap) when it is tracked, else on `hisn ls` reporting the session over.
// Identity is proven before the stop, since hisn offers no instance-bound one:
// the tracked supervisor (pid AND start time) is alive, or — untracked or
// already gone — the instance token matches (verifyInstance). A session that
// is provably not ours, or whose identity cannot be checked, is never
// stopped: the first is a finished stop, the second an error (the caller
// keeps the obligation). A session that is already over is a finished stop.
func (b *Backend) stopDetached(ctx context.Context, id, token string, sup *supervisorProc) error {
	ctx = context.WithoutCancel(ctx)
	tracked := sup.detachExited && sup.supPid > 0 && sup.supStart != ""
	if !tracked || !procAlive(sup.supPid, sup.supStart) {
		vctx, cancel := context.WithTimeout(ctx, b.stopWait)
		ok, err := b.verifyInstance(vctx, id, token)
		cancel()
		if err != nil {
			// inspect fails once the session is gone; that is a finished stop.
			if b.waitEnded(ctx, id, time.Second) {
				return nil
			}
			return fmt.Errorf("hisn stop: cannot verify session %s before stopping it: %w", id, err)
		}
		if !ok {
			return nil // the id now belongs to another session: not ours to stop
		}
	}
	args := []string{"stop", "--session", id}
	if inc := b.sessionIncarnation(id); inc != "" {
		args = append(args, "--incarnation", inc)
	}
	endStop := timeline.Begin("hisn stop (client round trip)")
	kctx, cancel := context.WithTimeout(ctx, b.stopWait)
	out, err := b.output(kctx, false, args...)
	cancel()
	endStop()
	if err != nil && isIncarnationMismatch(out, err) {
		return nil
	}
	if !tracked {
		if !b.waitEnded(ctx, id, b.stopWait) {
			return fmt.Errorf("hisn stop: session %s (supervisor not tracked) still running after `hisn stop`", id)
		}
		return nil
	}
	endWait := timeline.Begin("supervisor exit wait")
	exited := sup.waitExit(b.stopWait)
	endWait()
	if !exited {
		defer timeline.Detail("supervisor KILL grace expired", "SIGKILL sent")()
		sup.kill()
		if !sup.waitExit(b.stopWait) {
			return fmt.Errorf("hisn stop: supervisor of session %s (pid %d) did not exit after SIGKILL", id, sup.pid())
		}
	}
	return nil
}

// Reconcile cleans up sessions left behind by dead Wakil processes. Only
// sessions with an owner record whose process is gone are touched; sessions
// without a record (other tools, other users of hisn) are never killed.
// Wakil no longer runs `hisn ls --prune` automatically: prune is not scoped
// to the caller's runtime root and would sweep every dead dir on the user's
// account. Dead dirs are left for the user to prune or the next Start to
// replace by id.
func (b *Backend) Reconcile(ctx context.Context) error {
	return b.withLock(func() error {
		var errs []error
		for _, id := range b.listRecordIDs() {
			r, err := b.readRecord(id)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if ownerAlive(r) {
				continue
			}
			if err := b.reconcileOneLocked(ctx, r); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	})
}

// reconcileOneLocked handles one record whose owner is dead. The record is
// re-read first so a session replaced by a new owner is left alone.
func (b *Backend) reconcileOneLocked(ctx context.Context, r record) error {
	cur, err := b.readRecord(r.ID)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if cur.Token != r.Token || ownerAlive(cur) {
		return nil // replaced or revived: not ours to clean
	}
	if cur.Mode == "named" {
		return b.reconcileNamedLocked(ctx, cur)
	}
	sessions, err := b.listSessions(ctx)
	if err != nil {
		return err
	}
	ent, present := sessions[r.ID]
	if present && !ent.Live() && !ent.Ended() {
		// transitional (creating, stopping) or an unknown state word: not
		// provably over, so the record — the only ownership proof — stays.
		// The next Start refuses the id as in use (0.8.19, C2).
		return fmt.Errorf("%w: hisn session %s is %s (not ended); owner record kept", sandbox.ErrSessionInUse, r.ID, ent.rawState())
	}
	if !present || !ent.Live() {
		// Deliberately NOT removing a non-live directory here: unlike Stop, no
		// supervisor of ours was reaped in this process, so it could belong to a
		// foreign session that is still starting (no socket yet). Wakil no
		// longer prunes; a stopped dir waits for the user or the next Start of
		// the id to replace it.
		b.removeRecord(r.ID)
		return nil
	}
	ok, err := b.verifyInstance(ctx, r.ID, r.Token)
	if err != nil {
		return err // unverifiable: keep the record
	}
	if !ok {
		// A LIVE session under the chat id that is not ours (the id was
		// reused). It is never stopped; the record stays so a later Start
		// cannot adopt it, and the error gives the manual command.
		return fmt.Errorf("%w: hisn session %s is live but not this Wakil's instance; to end it run: hisn stop --session %s", sandbox.ErrSessionInUse, r.ID, r.ID)
	}
	if err := b.killSession(ctx, r.ID, r.Token); err != nil {
		return err // keep the record
	}
	b.removeRecord(r.ID)
	return nil
}

// reconcileNamedLocked cleans up a session started from a named hisn profile.
// Its policy carries no instance token, so identity is the supervisor process
// Wakil spawned: pid AND /proc starttime. Only that exact process is signalled.
func (b *Backend) reconcileNamedLocked(ctx context.Context, r record) error {
	if r.SupPid > 0 && r.SupStart != "" && procStart(r.SupPid) == r.SupStart {
		_ = syscall.Kill(r.SupPid, syscall.SIGTERM)
		gone := func() bool { return procStart(r.SupPid) != r.SupStart }
		for i := 0; i < 50 && !gone(); i++ {
			time.Sleep(100 * time.Millisecond)
		}
		if !gone() {
			_ = syscall.Kill(r.SupPid, syscall.SIGKILL)
			for i := 0; i < 50 && !gone(); i++ {
				time.Sleep(100 * time.Millisecond)
			}
			if !gone() {
				return fmt.Errorf("hisn: supervisor %d of named-profile session %s did not exit", r.SupPid, r.ID)
			}
		}
	}
	// The supervisor is gone: its directory is dead. Clean it up by exact id
	// — NOT `hisn ls --prune` (not scoped to the caller's root) — and only
	// when the directory provably carries this session's instance token:
	// `hisn kill --session` kills a LIVE session (hisn 0.6.7), and the id may
	// have been taken by a foreign one since the named supervisor died
	// (0.8.19, C2). Not ours: left alone.
	if !b.dirCarriesToken(r.ID, r.Token) {
		diagf("hisn: session %s: leaving the session directory in place (it is not this Wakil's instance)\n", r.ID)
	} else if err := b.killStaleDir(ctx, r.ID); err != nil {
		diagf("hisn: session %s: could not clean stale dir: %v\n", r.ID, err)
	}
	b.removeRecord(r.ID)
	return nil
}

// homePersist returns the [home] persist path for this launch (see
// homePersistFor). The project override wins over sandbox.hisn.home.
func (b *Backend) homePersist(s Surface) (string, error) {
	mode := b.opts.Home
	if s.Home != "" {
		mode = s.Home
	}
	return homePersistFor(mode, b.opts.HomeRoot)
}
