# Plan: sandbox session survives Wakil restart + resume (v0.8.19)

Branch `fix/session-resume-sandbox` from `origin/master` `3a90849` (verified).
Reproduction: `scripts/repro/repro_session_resume.py` on the testbed, real
`hisn-0.6.7` (sha256 `d438caae…cb0e`), wakil built from `3a90849`, isolated
HOME/XDG under `/tmp/wakwa-<id>`, fake SSE model (no model call).

Observed on rubin 2026-12-02 (v0.8.18, twice): after a restart and resume every
shell command fails with `detached exec unavailable (sandbox: detached exec
lost: no active session)`; a fresh session start fails with `session failed to
start: name "wakil-<hash>-<chat id>" is already in use` / `supervisor exited:
exit status 125`; a second session also lost its sandbox (error unknown).

## 1. Reproduction (testbed, 2026-12-02)

Driver: `python3 scripts/repro/repro_session_resume.py <wakil> <hisn> <root> <a|b|c>`.
Each case runs the real binary over a pty. The source of truth is the
sessionhost event log (`tool_call_completed.ResultPreview`) and
`<XDG_DATA_HOME>/wakil/diag-<chat>.log`, never the screen text (the resumed
screen replays turn 1, whose text contains the same marker).

| Case | First process ends by | Resumed `run_shell` (event log) | Then a sandboxed tool (`write_file`) |
|---|---|---|---|
| a | `/exit` (code 0) | `ERROR: detached start unavailable (sandbox: detached exec lost: no active session)` | not run |
| b | `kill -9` during a detached exec | same error | not run |
| c | `kill -9` while idle | same error | `starting hisn sandbox session: hisn run --detach exited before the session was ready … (supervisor exit status 125 …)`; supervisor log: `hisn: session failed to start: name "wakil-<key>-<chat>" is already in use` |

In case c the stale session is `running` with its supervisor alive in `hisn
ls --json` — under the full env AND under Wakil's scrubbed env — until the
resumed process starts. After the resumed run the owner-record directory is
empty.

Leak after a crash (candidate for the field's "second crash"): the end state
of case c, a live or stopped hisn session of this chat with no owner record,
whose name stays registered. Not provable as the field's second crash.

## 2. Verified findings

### 2.1 hisn 0.6.7 facts (real binary, `/tmp/wakwa-hisnfacts*`, 2026-12-02)
- F1 `hisn inspect --session <id> --json` works on a running session and
  exposes the resolved policy (hostname line). On a stopped session it fails:
  exit 125, `Connection refused`. So a non-live session's instance token
  cannot be verified through the CLI.
- F2 `hisn stop` keeps the directory and does NOT release the name:
  `name "…" is already in use` on reuse (E_START_FAILED).
- F3 `hisn kill --session <id>` on a stopped session removes the directory
  ("was stale; removed") and the name stays registered; reuse fails again.
- F4 `hisn kill --session <id>` on a LIVE session kills it (`{"ok":true}`,
  supervisor gone).
- F5 Removing a live session's directory hides it from `hisn ls` while its
  supervisor lives and the name stays registered.
- F6 The only name release is `hisn ls --prune` (forbidden by the brief).
- F7 `hisn ls --json` reports `id,name,state,dir,cwd,supervisor_pid,clients,
  members,seats,lease`; no creator pid. `ls` is cwd-independent.

### 2.2 Wakil code paths
- Name: `sessionName` (internal/sandbox/hisn/session.go:148) =
  `wakil-<projectKey>-<chatID>`; only caller `startLocked` (:352); passed as
  `hisn run --detach … --name` (`sessionArgs` :504). All later calls use the
  session id (the chat id). `ready()` (:800) compares the listed name with the
  record's name, so a name only has to be consistent within one start.
- Owner record `<StateDir>/sessions/<chat id>.json` (`record`,
  internal/sandbox/hisn/state.go:18): creator pid + /proc start time, token
  (session hostname `wakil-<token[:16]>`), name, `Inst`. `StateDir` =
  `$XDG_DATA_HOME/wakil/hisn` (internal/wiring/hisn_executor.go:158).
- `startLocked` (session.go:328): dead owner -> `reconcileOneLocked`; live
  foreign owner -> `ErrSessionInUse` naming the pid. Then: a live or
  transitional holder of the name -> refuse (:357). An entry of this id that
  is present and ended -> `os.RemoveAll(e.Dir)` and name suffix
  `-<sha256(chatID)[:4]>` (:386-398); a leftover directory -> same (:394).
  Then `createRecord` (:405) and `runSession` (:412).
- `reconcileOneLocked` (session.go:1185): live + token verified ->
  `killSession` (`hisn stop`, then `kill`, token re-verified before each
  step; :293) and record removed. Not live -> record removed, directory left
  (:1204-1211). Unverifiable -> error, record kept.
- Failed start: `abortStartLocked` (session.go:1012) calls `killStaleDir`
  (`hisn kill --session <chat id>`, NO token check, :320) and `removeRecord`
  (:1029).
- Detached start: `runDetachedShellWithDeadline` / `startDetachedBackground`
  (internal/agent/detached_start.go:30, :157) call `DetachedJournalCursor`
  first -> `journalWorkspace` (internal/sandbox/hisn/detached.go:424) ->
  `detachedLost("no active session")` when `ActiveID() == ""`. The sync path
  goes through `BackendExecutor.admit` (internal/exec/backend_executor.go:189),
  which starts the session lazily; the detached path bypasses `admit`.
- Resume: `InstallSession` -> `setChatID` -> `BindChat` (lazy). The backend
  is built once per process (internal/wiring/hisn_executor.go:98).
- Watchdog (0.8.18): `watchLiveness` (internal/sandbox/hisn/exec.go:724)
  closes the connection when the session is gone; it starts or stops
  nothing.

## 3. Root cause

- **RC1** (the first error, on every later shell command): the detached
  start reads the journal cursor before any session is ensured. After a
  restart `ActiveID()` is empty, so the tool returns `detached start
  unavailable (… no active session)` and nothing calls `Start`. The session
  is never started, so each later detached shell command fails the same way.
  A fresh chat works because its first tool goes through the sync path.
- **RC2** (name in use): hisn never releases a name except through prune
  (F2, F3, F6), and Wakil reuses the chat's name for every generation. Once
  a session of this chat has existed, the plain name is registered for
  good. `startLocked` treats a `stopped` entry of this id as "name free"
  (session.go:363-377: the note says hisn replaces it; the suffix at :386
  is applied only when the entry is listed as ended) and spawns `hisn run`
  with a name the registry still holds -> exit 125. The fake hisn encodes
  the same wrong assumption (`fakeNameOwner`, fake_test.go:509, skips
  `stopped` sessions), which is why the unit suite is green against a
  binary that refuses. The supervisor log of case c confirms the resumed
  start passed the plain name: `--name wakil-94ab4fdbd78bb866-fff87516-…`,
  then `hisn: session failed to start: name "…" is already in use`.
- **RC3** (the dead end): the failed start removes the record and runs
  `hisn kill --session <chat id>` without a token check (F4: that kills a
  live session). The chat is then left with a registered name and nothing
  Wakil can reconcile.

## 4. Target behaviour

- A resumed chat always gets a working sandbox without manual action when
  the hisn session of this chat is Wakil's (owner record present, token
  verified or owner provably dead). A session with no owner record (another
  tool, a live Wakil in another StateDir, an orphan left by 0.8.18) is never
  stopped: the error names the exact `hisn stop --session <id>` command.
- A hisn session is stopped ONLY when it is provably ours AND its owner is
  provably dead. Owner alive elsewhere -> no stop, error names the process.
- Every session generation gets a name no earlier generation used, so a
  start can never collide with a registered name.
- Detached execs from the previous process are reported once as lost, with
  their ids, and never block later shell commands.
- Workspace files are never lost: `hisn stop` keeps the directory; Wakil
  never removes a directory it did not prove its own.

## 5. Blocks (each: failing test first, one signed commit)

### Block 1 — the detached start ensures the session (RC1)
- `internal/agent/detached_start.go`: before `DetachedJournalCursor`, call an
  optional executor hook `EnsureSession(ctx) error`. `exec.detachedExecutor`
  implements it through the wrapped `BackendExecutor`: the same `admit`
  path the sync `RunShell` uses (backend_executor.go:189), with a no-op body,
  so the lazy `Start` runs exactly once per call that needs it. Failure ->
  `ERROR: sandbox session could not be started (<err>)`, no record
  written, nothing else attempted.
- Tests (internal/agent, fake executor): cursor fails until `EnsureSession`
  ran; the tool result is the shell output and the hook ran once — for
  `run_shell` (deadline path) and `run_background`. Also: hook error -> the
  error text, and no `starting` record persisted.

### Block 2 — unique name per session generation (RC2)
- `startLocked`: the record's name is `sessionName(chatID)` plus a per-start
  suffix `-<6 hex>` derived from the new instance token, re-truncated to 64
  characters (the suffix replaces the tail, never appended past the cap).
  Two generations of one chat therefore never share a name, whatever the
  registry holds. `ready()` compares the listed name with the record's
  name, so nothing else changes.
- The by-name holder check (:357) stays and now only ever matches a foreign
  session (a live holder of a name Wakil just minted): still refused.
- `startLocked` no longer removes an ended entry's directory and no longer
  mints the `shortHash` suffix (:386-398): removal never frees a name (F3)
  and can hide a live session (F5). A stopped directory of this id is left
  for `hisn run --session-id` to replace, as the note already says.
- Fake hisn correction (fake_test.go:509 `fakeNameOwner`): a `stopped`
  session keeps its name reserved, as the real binary does (F2); a removed
  directory keeps it in a registry file the fake keeps per root. The fake
  becomes stricter, never looser.
- Tests (fake hisn): with the corrected fake, the old code fails "name
  already in use" on the second start of one chat (the failing test first);
  the new code starts generations 1..3 with distinct names; the
  64-character cap with a long chat id; a foreign live holder is still
  refused.

### Block 3 — reconcile and failed-start safety (RC3)
- `reconcileOneLocked`, dead owner: live + token verified -> `killSession`
  (as today; the stop is audited and keeps the workspace). Live + token
  mismatch -> **record kept**, nothing touched; the error gives
  `hisn stop --session <id>` (0.8.19, C2). Listed but not live -> record
  removed, nothing touched (F1: the token cannot be verified on a
  non-live session; nothing is killed). Unverifiable -> error, record
  kept. No branch calls `hisn kill` by id without a token proof.
- `abortStartLocked`: `killStaleDir` (`hisn kill --session <chat id>`,
  F4) only when this start provably created the directory: the instance
  token is read back from the directory's `policy.resolved.toml` (the
  file Wakil's own `run` wrote) and matches the record token. Otherwise the
  directory is left and the failure says so.
- `startLocked`: no `os.RemoveAll` of a pre-existing directory (moved out
  in Block 2). Only the directory this start created and provably owns is
  ever removed.
- `adoptLocked` (session.go:445) adopts by id after an `Inst` match with no
  token check: it gains `verifyInstance` first; a mismatch is an error, never
  an adoption.
- Tests: decision table (dead / live / unknown owner x live / stopped /
  absent) on the fake hisn; assert no `kill` call without a token proof; the
  user's exact error is no longer produced.

### Block 4 — real-hisn integration tests (testbed)
- `internal/sandbox/hisn/integration_test.go`, real hisn under the per-run
  XDG dirs:
  - three consecutive `Start`/`Stop` cycles of one chat id (fresh backend
    each time) -> every cycle starts; the workspace file written in cycle 1
    still exists after cycle 3;
  - dead-owner stale LIVE session (owner pid reaped) -> next `Start` stops
    it by exact id (token verified) and works;
  - stale with a LIVE owner (this test process, other instance) ->
    `ErrSessionInUse`, session untouched;
  - no owner record -> error carrying `hisn stop --session <id>`, session
    untouched;
  - two live backends, same chat -> the second errors, the first keeps
    executing.

### Block 5 — lost detached execs on resume (verification only)
- Test that `ResumeDetached` reports each previous-process record once with
  its id, and that a later detached shell command succeeds (ordering:
  report first, then `EnsureSession` on first use).

### Block 6 — end-to-end driver gate + docs
- `scripts/repro/repro_session_resume.py`: distinct marker per turn; gate =
  driver exit 0 for a, b and c AND a second resume cycle (restart again,
  resume, shell command) — all recorded in this plan. Runs on the testbed
  before the merge; it is manual (two OS processes).
- Case `up` (upgrade): the first process runs the PREVIOUS build
  (8-hex name, shortHash), exits cleanly, and the new build resumes the
  chat — the leftover marker must accept the old suffix shape.
- `docs/hisn-ctl.md` + README sandbox section: resume behaviour, the
  ownership rule, the manual command; CHANGELOG `[Unreleased]`.

## 6. Mashūra C1 (plan review, 1 round) — blocking findings folded in

- B1 RC2 mechanism asserted, not evidenced -> settled by experiment: the
  supervisor log of case c shows the plain name; F2/F3/F6 show stop/kill
  never release a name; the fake's `fakeNameOwner` encodes the wrong
  assumption. §3 RC2 rewritten.
- B2 `inspect` on a non-live session -> F1: fails (exit 125). Block 3 no
  longer verifies-then-stops a non-live session; it leaves it alone.
- B3 second resume collides (deterministic suffix) -> Block 2 mints a
  distinct name per generation; Block 4 runs three cycles.
- B4 unchecked `hisn kill` and directory removal -> F4/F5 confirm the
  danger; Block 2 removes `RemoveAll` from `startLocked`, Block 3 gates
  `killStaleDir` on a token read back from the directory.
- B5 the record deleted by reconcile is the old one -> correct; the fix is
  the unique name (the old record is not needed to start cleanly) plus
  Block 3's rule that the new record is adopted only with a verified token.
  `adoptLocked` gains a `verifyInstance` before adopting (same instance,
  live owner).
- B6 "not provably foreign => stale ours" -> dropped. No record -> no stop;
  error carries the manual command. Orphans left by 0.8.18 need one manual
  `hisn stop` (stated in §4 and the docs).
- B7 gate gaps -> Block 4 adds a non-live + dead-owner real-hisn case and
  three cycles; Block 6 makes a, b, c and a second resume cycle a pass
  criterion (driver exit 0); the driver uses a distinct marker per turn and
  gates on the event log, not the screen.
- B8 what starts the session on a fresh chat -> `RunShell` goes through
  `admit` (backend_executor.go:407); the detached path skips it. Block 1
  routes the detached start through the same `admit` (lazy start), so fresh
  and resumed chats share one mechanism. Still open: which first tool on a
  fresh chat pays the lazy start when it is detached — to be shown by the
  Block 1 test and the case-a driver run.

## 7. Ownership marker and the stop/reattach decision table (C2 artefact)

Ownership marker: the Wakil owner record (`<StateDir>/sessions/<chat>.json`):
creator pid + `/proc` start time, instance token, session name. Proof
that a hisn session belongs to the record: the token appears as the
session's hostname, read through `hisn inspect` (live) or from the
directory's `policy.resolved.toml` (live or stopped). hisn itself exposes
no creator pid (F7).

| Owner record | Owner process | Session under the chat id/name | Action |
|---|---|---|---|
| present | dead (pid gone or start time changed) | live, token verified | STOP by exact id (`hisn stop`, then `kill` only with the token re-read); record removed; fresh start under a new generation name |
| present | dead | live, token MISMATCH | nothing stopped; **record kept**; error names the session and gives `hisn stop --session <id>` (so no later start adopts it) |
| present | dead | listed but NOT live | nothing stopped (token unprovable, F1); record removed; fresh start (hisn replaces the stopped dir; new name avoids the registry) |
| present | dead | not listed, directory absent | fresh start |
| present | ALIVE, another instance | any | no stop, no adopt; `ErrSessionInUse` naming pid and instance |
| present | alive, SAME instance | live | adopt (existing 0.4.1 path; token verified first — test added) |
| absent | — | live or transitional session with the chat's id | no stop, no adopt; error names the session and gives `hisn stop --session <id>` |
| absent | — | ENDED session under the chat id | replaced only when provably a Wakil leftover of this chat (Wakil hostname + generation name); otherwise refused with `hisn kill --session <id>` (`stop` on an ended session is a no-op) |
| absent | — | live or transitional session under the chat id | no stop, no adopt; refused with `hisn stop --session <id>` |

Rule: STOP only on the first row. Everything else either starts fresh
without touching the old session or errors with the manual command.

## 8. Mashūra C2 (ownership/cleanup design, 1 round) — blocking findings folded in

Round 1 (claude-fable, muse-wonder, gemini-neon; all three agreed). The
answer to "can this stop a session not provably ours with a dead owner"
was YES through four paths; all closed in commit 02388a2:

- adoptLocked adopted by id with no token check -> verifyInstance first.
- Post-stop cleanup (stopLocked) and named-profile reconcile
  (reconcileNamedLocked) ran `hisn kill` by id unconditionally -> gated on
  the directory carrying this instance's token (dirCarriesToken).
- An ended directory without an owner record was replaced whoever made it
  -> replaced only when provably a Wakil leftover of this chat (Wakil
  hostname + generation name of this chat, incl. the truncated long-id
  shape), else refused with `hisn kill --session <id>` (`stop` on an ended
  session is a no-op).
- A live foreign session under a dead owner's id: record dropped silently
  -> record kept, ErrSessionInUse with the manual command. Transitional /
  unknown states keep the record.
- Verified on the testbed with the real hisn after the change: a, b, c all
  pass (resumed shell ok, write_file ok, third shell ok). One regression
  during the round (long chat ids: the generation suffix truncates the
  tail, so the marker missed Wakil's own leftovers) was caught by the
  testbed run and pinned by TestWakilLeftoverMarkerMatchesTruncatedGenerationName.
- Non-blocking, recorded as open points: the in-use error names the pid
  but not the instance; a persistently failing inspect on a live
  dead-owner session errors on each resume with the manual command; the
  check-then-act gap between a state probe and a kill remains (one
  round trip, acknowledged).

## 9. Open risks
- A live stale session of a chat whose owner record is lost can never be
  adopted or stopped by Wakil (by design): manual `hisn stop`, stated in the
  error.
- Names accumulate in hisn's registry per generation; only prune releases
  them. Low volume (one per session generation), disclosed in the docs.
- Named-profile sessions (`Mode == "named"`) keep their pid-based reconcile;
  they are out of scope here and unchanged (their names come from the
  profile, not `sessionName`).
- Stopping a dead-owner session kills its surviving detached execs (case b)
  rather than reattaching; reported as lost. Deliberate.
