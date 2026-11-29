# Wakil 0.8.14 — background processes via hisn exec --detach and journal --wait

Branch: `work/0.8.14` from v0.8.13 tag (`1b4b296c0421c5fb4effafb004c4db401b77a1e5`).
Live hisn on host is 0.6.1; integration target is the 0.6.7 binary in
`.tmp/hisn-0.6.7/` (already present; never installed, never run as the
live binary). Local only; signed commits, one per block, staging by
explicit path.

Intent class: implement. Tier: 3 (multi-file, cross-cutting process
lifecycle, data-loss/orphan risk). Mashūra: 1 plan review + 1
post-implementation review, max 2 rounds per gate.

## 1. Verified findings — how it works today

### 1.1 Tool surface (unchanged in this work)

| Tool | Schema | Handler |
|---|---|---|
| `run_shell` | `{command}` | `internal/agent/tool_handlers.go:39` `handleRunShell` |
| `run_background` | `{command, label, notify_on_exit}` | `internal/agent/tool_handlers.go:1432` `handleRunBackground` |
| `kill_process` | `{id}` | `internal/agent/tool_handlers.go:1605` `handleKillProcess` |
| `read_process_log` | `{id}` | `internal/agent/tool_handlers.go:1705` `handleReadProcessLog` |

Dispatch: `internal/agent/app.go:3541-3554` `ExecuteToolCall` switch.
Tool descriptions live in `internal/tools/tools.go:56-66,182-212`
(`run_shell` documents the shell_timeout_sec auto-background behaviour).

### 1.2 Long-running commands today (both backends)

`handleRunShell` (tool_handlers.go:39-101): if `ShellTimeoutSec > 0`
(configured default 10s; `internal/config/config.go:331`, key
`shell_timeout_sec`), the command goes through
`runShellWithDeadline` (tool_handlers.go:117-536); otherwise it runs
synchronously via `a.Exec.RunShell`.

`runShellWithDeadline`:
- Enforces the shared 5-live limit (bgMu; counts entries of the
  current `Exec.Generation()` that are still group-alive), then
  `StartBackground(ctx, wrapped, logPath)` with an exit-marker wrapper
  (`exec.WrapExitMarker`) so the exit code lands in the log.
- Registers a `bgEntry` (`internal/agent/app.go:684-746`) and starts a
  reaper goroutine polling `IsProcessGroupAlive` every 200ms (24h
  bound). Within the deadline it returns the tail inline; past the
  deadline it flips to detached mode: `registerAsyncOp`,
  `notifyOnExit=true`, `detached=true`, and the turn suspends (async
  inbox delivery) until the reaper publishes completion.

`handleRunBackground` (tool_handlers.go:1432-1602): same registry,
same 5-live limit, `notify_on_exit=true` registers an async op so
the turn suspends until completion; default `false` jobs only append
to the async inbox on completion.

`handleKillProcess` (tool_handlers.go:1605-1687): generation check,
`KillPgid` SIGTERM, 5s poll, SIGKILL escalation, entry retired
silently (notify disarmed). `handleReadProcessLog` (1705-1762):
pins the entry, 8KB hard cap on the tail, exit marker parses to
`exited(code N)`.

### 1.3 Executor layer

`Executor.StartBackground(ctx, command, logPath) (pid, pgid, err)`
(`internal/exec/exec.go:133`) plus `KillPgid`, `IsProcessAlive`,
`IsProcessGroupAlive` (exec.go:134-146, sandbox-namespace pids).

- **Docker backend** (`internal/exec/exec_ops.go:390-405`, adapter
  `internal/exec/docker_backend.go:33`): `setsid nohup sh -c … >log
  2>&1 & echo $!` inside the container; pgid = child pid; kill/check
  via `kill -sig -pgid` and `/proc` scans. The Docker `Backend`
  adapter has no background or detach concept — backgrounding is
  purely an executor-level shell trick.
- **Hisn backend** (`internal/exec/backend_executor.go:628-644`):
  the SAME `setsid nohup …` script, run through the sandbox's
  control-socket `Backend.Exec` (`internal/sandbox/hisn/exec.go:51`
  `execCtl`; CLI path `execCLI` when `sandbox.hisn.exec_via_cli`).
  No `exec --detach` is used anywhere today. Kill/liveness are
  `kill -sig -pgid` / `ps` probes inside the sandbox
  (backend_executor.go:647-666).

All hisn invocations go through `Backend.command()`
(`internal/sandbox/hisn/cmd.go:67-77`, sole `exec.Command` factory,
scrubbed env) / `Backend.output()` (cmd.go:92-109). A test enforces
that no other code in the package calls `exec.Command`.

### 1.4 Session-state and lifecycle today

- `bgEntry` (app.go:684-746): `id, pid, pgid, label, logPath,
  exitNonce, startedAt, generation, notifyOnExit/notified, asyncOp,
  cmdDigest, readOnly, tabStarted/DoneSent, originChatID, toolName,
  done, detached, readers, retired, logSize…`. The registry
  (`internal/agent/bg_registry.go:22-225`) keeps `bgProcs`,
  `bgFinished` (retired, 32 entries / 64MiB cap), monotonic
  `bgCounter`; logs are flat `/tmp/wakil-bg-<pid>-<hex>-<n>.log`
  files inside the sandbox.
- **Nothing about bg processes is persisted.** `Session`
  (`internal/agent/session.go:22-60`): `chat_id, model, conv,
  collapsed, keep, prune_*, cost_rows, loaded_modules` — all
  `omitempty` for back-compat. `/resume` therefore cannot see
  processes started before a restart: on Wakil restart the
  in-memory registry is empty, the reapers are gone, the
  `setsid nohup` processes keep running inside the hisn session
  orphaned, and their completion notices never arrive. That is the
  gap this work closes for the hisn backend.
- `/new` (`NewConversationTransition`, app.go:1196-1226): fires
  session-end hooks, resets transcript/turn state, rotates chat_id
  via `setChatID` → `Exec.(exec.ChatBinder).BindChat` (app.go:1172),
  which ends the previous chat's hisn session (sandbox session
  belongs to the chat) and starts a fresh one lazily. It does NOT
  touch `bgProcs` — entries die with the App-side registry while
  their sandbox processes die with the old session. Current
  user-visible semantics: a bg job started in chat A is killed
  (indirectly) when the user runs `/new`; no report is produced.
- Session end (Wakil exit): `StopAllBackgroundProcs` waits on the
  reaper `done` channels; hisn sessions are per-chat and are stopped
  by the backend lifecycle. Again, no report.

### 1.5 What hisn 0.6.7 offers (checked against the binary's `--help`)

- `exec --session <S> --detach -- <CMD>…` (0.6.4, protocol rev 4):
  starts with no client stdio, keeps running after the client exits,
  prints the exec id + incarnation as one JSON object. Conflicts
  with `--stdin-limit`/`--tty`; `--no-tty` refused with `--detach`
  (0.6.5). Output rotation keeps stderr/stdout tails; log pruning
  never deletes a file whose output pump is still running.
- `exec-status --session <S> --exec <ID> [--incarnation] --json`
  prints the `hisn-exec-state/v1` object (running/exited + exit).
- `exec-output --session <S> --exec <ID> [--stream stdout|stderr]
  [--offset N] [--json]` (base64 data in JSON form) reads output
  from a byte offset; an offset older than the kept tail restarts at
  the newest kept byte and says so. (Round-2 check: `--help` for
  all three verbs shows `--incarnation` on each, so incarnation is
  passed on every call; if a future hisn drops it, the plan falls
  back to status-verified incarnation.)
- `exec-signal --session <S> --exec <ID> --signal TERM|INT|KILL|HUP`
  (same `--incarnation` note as above).
- `journal --session <S> --json [--after-wseq N] [--wait [SECS]]`:
  one JSON record per line. `--after-wseq N` prints records with
  wseq > N (exit 3 when N is ahead of the newest — journal reset;
  exit 4 on a gap). `--wait [SECS]` (0.6.7) blocks until a matching
  record arrives (exit 0), gives up after SECS (exit 6
  `E_WAIT_TIMEOUT`), and with `--session` a `session/stop` ends the
  wait (exit 0 if records arrived, else exit 7
  `E_WAIT_SESSION_ENDED`). A stop record written before the wait
  began is NOT detected — the wait then ends only by timeout.
  inotify with bounded poll fallback; no session lock; survives
  rotation. Capabilities confirm `detached-exec`, `journal-cursor`,
  `journal-wait` are available. `journal --info` prints
  `{"schema":"hisn-journal-info/v1","first_wseq","last_wseq",
  "files","bytes"}` (help text), which is how the start cursor and
  the reset re-base are obtained.
- Record shapes (recorded fixtures,
  `internal/sandbox/hisn/integration_test.go:1687-1691`):
  `exec/request` carries `client.req_id` + `data.argv` (the argv is
  never on the exit record); `exec/exit` carries
  `client.req_id` + `data.exec_id` + `data.exit_code`. Correlation
  is `client.req_id` (equivalently `data.seq`) — never argv
  matching. 0.6.7: a late `exec-signal` arriving during a detached
  exec's drain is recorded in the journal `cause`, so a signalled
  exec's exit record says so.

## 2. Design

### 2.1 Principle

On the hisn backend (flag on), background/long-running work becomes a
**detached exec** owned by the hisn session, and the **journal** is
the completion channel. Wakil stores a small durable record per
exec in the session file; everything else (status, output, exit) is
queried live from hisn. Docker backend: untouched. Flag off: today's
path, byte-for-byte behaviour (same `StartBackground` script, same
kill/liveness probes, same exit-marker log).

### 2.2 Data model — what Wakil stores per detached exec, and where

New `Session.DetachedExecs []DetachedExecRecord` (`omitempty`, so
v0.8.13 session files are unaffected). The full struct is defined
after the bullets below (with `SessionID`/`Generation`); the two
must not drift.

- Stored in the session JSON via the existing `SaveSession` path
  (app.go:969-1069): saves are fully serialized (`saveMu` acquired
  before snapshotting; snapshot under `stateMu`+`convMu`; snapshot
  deep-copies `Conv`), so a reaper calling `SaveSession` on a
  terminal transition can never overwrite newer `Conv` with a stale
  snapshot, and a turn save can never resurrect a terminal state —
  both go through the same serialized save (Gemini #7: there is no
  separate `WriteSession` call from waiter goroutines; `app.go`
  `SaveSession` is the single writer). Survives save/load, collapse
  (collapse only projects `Conv`), and `/resume`.
- `SessionID` (hisn session id) and `Generation` are stored with
  the record (reviewers' B3): after a resume, lazy session start
  can create a fresh session where `e-N` is reused, so exec-id
  alone is not an identity. Every status/output/signal/wait call
  carries session id + incarnation; a mismatch is `lost`, never a
  guess.
- `Cursor` (journal wseq at start) binds the wait **by
  `data.exec_id` only** (the round-1 fix): the waiter advances the
  cursor over other execs' records and binds only the `exec/exit`
  whose `data.exec_id` equals `ExecID`. `ReqID` is stored when the
  bound exit record reveals it (cross-check only). How the cursor
  is obtained at start: `journal --info` (`last_wseq`) is read
  BEFORE the exec starts, and its exit-3 semantics give the live
  re-base path — a cursor ahead of the newest re-bases from
  `journal --info` and re-checks exec-status, never fabricates an
  exit.

```go
type DetachedExecRecord struct {
    ID          string    `json:"id"`          // Wakil-side bgN id (stable across resume)
    ExecID      string    `json:"exec_id"`     // hisn exec id (e-N); "" while starting
    SessionID   string    `json:"session_id"`  // hisn session id (B3 identity)
    Incarnation string    `json:"incarnation"` // hisn incarnation at start
    ReqID       string    `json:"req_id"`      // learned from the bound exit (cross-check only)
    Generation  int       `json:"generation"`  // executor generation at start
    ChildRoot   string    `json:"child_root,omitempty"` // worktree child root ("" = parent session)
    Command     string    `json:"command"`     // user command (display + lost-report)
    Label       string    `json:"label"`
    Notify      bool      `json:"notify,omitempty"` // notify_on_exit / auto-bg-detached
    OriginChat  string    `json:"origin_chat,omitempty"` // chat that owned the start
    StartedAt   time.Time `json:"started_at"`
    Cursor      int64     `json:"cursor"`      // journal wseq cursor at start
    State       string    `json:"state"`       // starting|running|finished|signalled|lost
}
```

The struct is defined once, here; the bullets above must not
drift from it (round-2 item: worktree `ChildRoot`, `Notify` and
`OriginChat` are fields, not prose).
- `State` starts `starting`, becomes `running` once the exec id
  lands, and transitions exactly once to a terminal reported
  state (`finished`, `signalled`, `lost`). A terminal record is
  what guarantees "never lost silently": resume re-checks every
  non-terminal record and reports it once, then marks it
  terminal. Terminal records are kept with an explicit bound
  (32, matching `bgFinished` app.go retention) so a re-check
  after restart can't double-report and the session JSON cannot
  grow unboundedly. All `DetachedExecs` mutations happen under
  `stateMu` (round-2 item 5: the save is serialized but the
  mutation site is pinned too).
- Crash window (B4) — DECIDED (round-2 item 1): a pre-start
  `starting` record is adopted. At start, the agent persists a
  record with `State = "starting"` (no exec id yet) via the
  serialized `SaveSession`; the CLI reply then fills `ExecID`/
  `Incarnation` and the state becomes `running` in the same save
  cadence. On resume, a `starting` record (crash before the id
  landed) is reported as `lost` with its command and a
  "may have started" note, then marked terminal — never silently
  dropped. This removes the contradiction between §2.2, §2.6 and
  §3: there is no enumeration claim anywhere (hisn exposes no
  per-session exec listing), and no window in which a started
  exec is unrecorded. (`bgCounter` is restored to max+1 in
  `InstallSession` so resumed `bgN` ids cannot collide — B4.)
- Resume reports are written into the persisted transcript AND
  marked terminal in the same `SaveSession` (Fable non-blocking):
  a report in the in-memory-only async inbox that fires before the
  user quits would otherwise be lost and never repeated.

### 2.3 Hisn-backend changes

New file `internal/sandbox/hisn/detached.go` (package hisn):

- `startDetached(ctx, spec) (execID, incarnation string, err error)`
  — `hisn exec --session <id> --detach --client wakil --cwd …
  --env … -- <argv>`, parses the one-JSON-object reply. The reply's
  exec id (+ incarnation) is the ONLY start-time identity. There is
  NO journal scan at start and NO argv matching anywhere: the
  Mashūra round-1 review (all three reviewers) showed the planned
  req_id scan creates a cross-bind where two identical concurrent
  commands each reject their own exit. `ReqID` survives in the data
  model only as an optional cross-check learned later from the
  bound exit record, never as a precondition.
- Ambiguous start: if the CLI call fails after hisn may have
  accepted (client killed, ctx cancelled mid-call, unparseable
  reply), start returns `ErrDetachedAmbiguous` whose text says the
  command "may be running" (round-2 item: the model must not
  assume it did not start and retry blindly). The agent NEVER
  falls back to sync `RunShell` for a detached start failure (that
  would run the command twice — the legacy `StartBackground`
  fallback in `runShellWithDeadline` is legacy-path-only). The
  `starting` record (persisted before the CLI call) is marked
  `lost` with the command named. If the exec id IS known (reply
  parsed) but a later step fails, the caller signals it
  (`exec-signal KILL`) or keeps tracking it; it is never dropped
  silently.
- `execStatus`, `execOutput` (both streams, `--offset` windows,
  capped by the existing tool-result caps: 1MB inline tail for
  run_shell, 8KB for read_process_log), `execSignal` — thin
  wrappers over `Backend.output` with the same scrubbed-env factory.
  Every call passes `--session <sessionID> --exec <execID>
  --incarnation <inc>` (he reviewers' B3: incarnation is checked
  on every call, mismatch → `lost`).
- `journalWait(ctx, cursor, execID, timeoutSecs)` — loops
  `journal --after-wseq <cursor> --wait <secs> --json --session
  <id>`, advancing the cursor over every record seen; binds only an
  `exec/exit` whose `data.exec_id` equals the awaited exec id, and
  cross-checks `client.req_id` when present. Exit 6 →
  `ErrWaitTimeout` (re-loop with a fresh SECS slice, bounded by the
  existing 24h reaper bound + `BgShellTimeoutSeconds` watchdog,
  never forever); exit 7 → `ErrWaitSessionEnded` (terminal: record
  marked, async op released via `cancelBgAsyncOp`); exit 0 with a
  `session/stop` among the records → same terminal handling;
  exit 4 → gap error naming the cursor AND an exec-status re-check
  (exited → deliver the real result; running → re-base from
  `journal --info` and resume); exit 3 (journal reset) → same
  exec-status re-check + re-base, never fabricate an exit.
- Cancellation: each journal waiter runs under a context derived
  from a **per-exec child** of a session-epoch context (round-2
  item: `kill_process` cancels only its own exec's waiter, never
  the epoch — cancelling the epoch would kill every waiter). The
  epoch context is cancelled on `BindChat`, `ResetSandbox` and
  `Close`; per-exec contexts on `kill_process`. Either way the
  `journal` CLI child dies with its context. One journal waiter
  per session fanning out by exec id is the design (each
  `journal --wait` is a hisn CLI child process; up to five of
  them per session is the Block 2 implementation, unified in
  Block 3 if the fan-out proves simple).
- Command construction (pinned): argv is exactly what today's path
  runs — `exec.UserCommand` output (NOT re-wrapped with the
  exit-marker shell wrapper: the journal exit record is the
  exit-code carrier on the detached path; wrapping would change
  the recorded exit semantics), `sh -c` semantics preserved (a
  pipeline behaves identically flag on/off; test required). `--cwd`
  is `e.root` (worktree child root included), `--env` carries
  `e.signingEnv()` (F9 GIT_CONFIG_* injection,
  backend_executor.go:424-431) so a background `git commit`
  cannot bypass enforced signing. `--detach` forcing /dev/null
  stdin (0.6.4) is accepted and documented: detached execs never
  read stdin today (`setsid nohup … &` already detaches stdin on
  the legacy path).
- Capability gate (B5): `BackendExecutor` offers `DetachedExecer`
  ONLY when the hisn capabilities probe reports `detached-exec`
  AND `journal-wait` AND `journal-cursor`. Hisn below 0.6.7 (live
  host binary is 0.6.1; `MinHisnVersion` is 0.6.1) never gets the
  interface, so those users stay on the legacy path with no
  warning and no per-command failure. A fake-0.6.1 test pins this.
- Config: `HisnConfig.DetachedExec *bool
  \`json:"hisn_detached_exec,omitempty"\`` (pointer, like
  `CachePrompt`/`CacheControl` config.go:65,82 — a plain bool
  cannot distinguish unset from explicit false after unmarshal).
  Resolved in `validateSandboxConfig`: nil → true; explicit false
  → legacy path. Key name `hisn_detached_exec` (per the 0.8.14
  brief; not renamed).

`BackendExecutor` gets the detached path behind an interface check
(the agent/exec layer must not import the concrete backend —
`internal/agent/no_backend_import_test.go`): a new optional
capability interface in `internal/exec/capabilities.go` (the file
that already holds optional capability interfaces), e.g.
`DetachedExecer`. Go cannot make one concrete type satisfy an
interface conditionally, so the gate is a **wrapper**: the wiring
layer returns a `detachedExecutor` wrapper around the
`BackendExecutor` ONLY when flag-on AND capabilities-present (one
merged gate: config resolved true AND probe reports the three
capabilities); otherwise it returns the plain `BackendExecutor`,
which does not implement `DetachedExecer`, and everything falls
through to today's `StartBackground` — zero behavioural change.
`hisn.Options` receives the **resolved** bool (nil→true applied in
`validateSandboxConfig`), never the raw pointer (round-2 item:
wiring cannot see through `*bool`).

Config plumbing: the three hops follow `ExecViaCLI`: config field
→ `hisn.Options` (backend.go:82-86) → `wiring/hisn_executor.go:48-95`
`hisnOptionsWith` → use site.
`config.example.json` + `docs/configuration.md` rows so
`scripts/check_config_docs.sh` stays green; the key is documented
as "default true; set false to keep the 0.8.13 background path for
one release".

Agent layer: `bgEntry` gains `detachedExec *DetachedExecRecord`
(or the executor's equivalent handle). `handleRunBackground` and
`runShellWithDeadline` branch: when the executor offers
`DetachedExecer`, start through it, persist the record into
`Session.DetachedExecs` via the serialized `SaveSession` (at start
and on each terminal transition), and drive status/output/kill/
wait through the new methods. The exit-marker/log-file machinery
stays for the legacy path only. Tool-result caps unchanged.

Zero-pgid branch (B8): detached entries have no pgid. Every
`e.pgid` use site is branched — both 5-live count loops
(tool_handlers.go:126-131, 1462-1466), `handleKillProcess`,
`handleReadProcessLog`, both reapers, `StopAllBackgroundProcs` —
and a test asserts no `KillPgid(ctx, 0, …)` / `kill -15 -0` call
is ever made for a detached entry. The 5-live count for detached
entries uses the entry's terminal state, not a subprocess probe
held under `bgMu`.

Kill semantics (pinned): `kill_process` on a detached entry means
`exec-signal TERM`, a 5s poll of exec-status, then `exec-signal
KILL` — mirroring today's SIGTERM→poll→SIGKILL escalation.
Whether exec-signal reaches descendants is verified by a real-0.6.7
test (B7): `sh -c 'sleep 300 & exit 0'` (leader exits, child
survives) and a TERM-trapping child. If hisn reports the exec
exited while a child survives, the record is NOT marked finished
until exec-status confirms the exec is gone, and the surviving
child is counted as still live — if hisn cannot express that, the
flag defaults to legacy until it can. The `signalled` state derives
from the journal `cause` (0.6.7 records a late exec-signal during
drain) cross-checked with exec-status; `kill_process` stays silent
(intendional kills produce no inbox notice), but the record's
`signalled` state prevents a resume re-report.

User-visible output (pinned, so flag on/off cannot silently
diverge): `run_background` returns `exec_id:` instead of `pid:`/
`log:` for detached entries — never a fake `/tmp` log path (the
model would `read_file` it and loop). `read_process_log` prints
`exec=<id>` instead of `pid=` and merges the two streams as
stdout-then-stderr with a header (today's `>log 2>&1` interleave
is lost — disclosed in the docs, and `--stream` offsets are kept
per stream in memory only). `run_shell` inline tail stays 1MB;
hisn retention of at least 1MB is a Block 4 integration
assertion, and a rotated tail surfaces the "output rotated" note
from the exec-output reply.

/new and session end: SAME semantics as today, stated explicitly —
the hisn session belongs to the chat; `BindChat` ends it
(`BackendExecutor` BindChat: stop previous session, `gen++`),
so detached execs die with the old session exactly as today's
`setsid nohup` processes do. The difference: on `/new` the order
is pinned (round-2 item 5): cancel waiters → mark every
non-terminal record `signalled` (the session stop is what ends
them; `lost` is reserved for resume-time unknowns) → `SaveSession`
into the OLD chat's file → `BindChat`. Marking into the old file
before rotation prevents the new chat's save from resurrecting
`running` states, and a late waiter can no longer save into the
new chat (its epoch is cancelled). The "reported once" is the
terminal state + a notice line appended to the old session's
persisted transcript in that same save. On clean exit the same
order runs before `BackendExecutor.Close()` stops the session
(`Close`: `s.closed = true`, `gen++`, `s.b.Close`,
backend_executor.go:281-298): cancel → mark `signalled` →
save → close. Block 3's "running → reattach" is therefore
crash-recovery only: a hard kill leaves the hisn session alive,
but `Reconcile`'s owner-record pass kills sessions whose owner
process is provably gone (session.go:1123-1150), so resume after
a crash reports `lost` with the command named. **Reattach
reachability is stated plainly (round-2 item 4)**: reattach is
reachable only when the previous Wakil process is still alive —
i.e. `/resume` inside the same process after a coordinator
rotation, or a second Wakil adopting the session via the
instance token (session.go:334-339). After a full process exit,
reattach does not happen and the feature delivers `lost` reports;
the plan does not claim otherwise. Block 3's reattach test is
therefore a same-process rotation test, not a restart test. No
new kill behaviour is introduced.

Lifecycle paths covered explicitly (B3): `/new` (`BindChat` →
stop), `/rewind` (`ResetSandbox`, backend_executor.go:264-279 →
stop), supervisor death (session replacement → new epoch), and
`BindChat` during `/resume`. All bump the generation and cancel
epoch-scoped waiters; records bound to the old session can only
resolve to terminal reports, never to a fresh session's execs.

Worktree/subagent ownership (Fable): worktree child executors
share the session (`BackendExecutor` with `child=true`, same
`shared`); detached records started by a child are stored in the
parent session's `DetachedExecs` with the child root recorded, so
resume re-binds them against the shared session. A child-owned
record is never enumerated or re-bound by a foreign session.

Block 3 (restart/resume): `InstallSession` (app.go:1118) re-checks
every non-terminal `DetachedExecs` record via exec-status, after
restoring `bgCounter` to max+1: running → reattach (status,
output, wait work; reapers resume under a fresh epoch context);
finished → report exit code + output once in the persisted
transcript, mark terminal in the same save; session gone or
incarnation mismatch → report `lost` with the command once, mark
terminal. Persisted-transcript reports only (never a model call
on resume).

### 2.4 Blocks and tests

| Block | Change | Tests (fake hisn outputs, recorded 0.6.7 shapes) |
|---|---|---|
| 1 | Start/track/stop: `detached.go` start/status/output/signal; capability interface + wrapper gate; config `*bool` flag + docs; agent branch (all pgid/pid/logPath sites); Session field + persistence via `SaveSession`; leader-exits-child pre-check vs real 0.6.7 (gates the default) | start → exec_id stored; two identical concurrent commands each bind their own exit (round-1 B1/B2 regression); ambiguous start never re-runs the command and says "may be running"; status/output parse (both streams, offset windows); signal reaches the right exec (argv asserted); no pgid/pid call for detached entries; save/load round-trip; `bgCounter` restored to max+1; flag false or capabilities absent (fake 0.6.1) → legacy path, no warning; pipeline behaves identically flag on/off |
| 2 | Wait through journal: `journalWait` loop; exit 6/7/4/3 mapping; epoch-bound cancellation; off-TUI | right exit binds; other exec's exit ignored (cursor advances); timeout re-loops then reports; session ended terminalises record + releases async op; gap names cursor + status re-check; cursor advance across rotation (exit 3 re-base); concurrent turn save + waiter save cannot lose a terminal transition |
| 3 | Restart/resume: `InstallSession` re-check; terminal-state reporting; /new old-file marking; /rewind + supervisor-death paths | running → reattach (same-process rotation only — reachable condition stated in §2.3); finished-while-away → exit+output once in persisted transcript; session gone → lost with command once; incarnation mismatch (same e-N, new session) → lost; /new then /resume of old chat → no second report; second resume → no double report |
| 4 | Integration vs real 0.6.7 + docs + CHANGELOG | `sleep 2; echo done` → exit 0 + "done"; second exec killed via signal and reported signalled; 1s timeout wait on 5s sleep returns timeout; leader-exits-child-survives + TERM-trapping child (B7); journal reset (exit 3) + stopped-before-wait blind spot against the real binary; 1MB tail retention. Skips without hisn; fails with `WAKIL_HISN_REQUIRE=1` |

### 2.5 Modules-off identity

No tool description, name, or schema changes are planned; the
`context_modules`-off tool array and system prompt must stay
byte-identical to v0.8.13. If a description must change, the exact
bytes and reason go in the final report and the identity tests
(`TestContextModulesOff_ByteIdentical`,
`TestContextModulesOff_PreambleByteIdentical`) are the gate.

### 2.6 Open risks

1. **Start-time binding (round-1 fix)**: no journal scan at start;
   the CLI reply's exec id + incarnation is the only identity, and
   the exit binds on `data.exec_id`. The `starting` record is
   persisted before the CLI call, so the reply-to-save window is
   closed by design (a crash there reports `lost` with the
   command and a "may have started" note). There is no per-session
   exec enumeration anywhere — hisn exposes none; the plan does
   not depend on one. Two identical concurrent commands are safe
   by construction (distinct exec ids) and are pinned by a test.
2. **Journal reset/rotation (exit 3)**: cursor ahead of newest.
   Handled as an error naming the cursor + re-base from
   `journal --info` + exec-status re-check. Never fabricate an exit.
3. **Session stopped before the wait began (exit 7 blind spot)**:
   hisn documents it; the wait then ends only by timeout. Our
   timeout mapping covers it; on timeout we re-check exec-status
   before declaring anything.
4. **Output truncation**: exec-output keeps only a tail; offsets
   older than the kept tail restart at the newest kept byte. We
   surface the "output rotated" note from the reply instead of
   pretending the read is complete.
5. **48h+ waits**: journal `--wait` without SECS waits forever —
   always pass SECS, loop, respect epoch cancellation (the user
   cancel path is the existing context cancellation; the epoch
   context additionally cancels on /new, /rewind and Close).
6. **Losing the session while Wakil is down**: covered by
   Block 3's `lost` report; the record persists in the session
   file, so the report survives even if the user never resumes
   (it is in the saved record).

## 3. Mashūra round 1 (plan review) — folded in

Prompt: "What breaks if Wakil runs background work as detached hisn
execs and waits through the journal: lost processes, wrong results,
hangs, leaks, or behaviour changes users would notice?" Blocking =
process lost/orphaned, wait hang or wrong-exec result, Docker
change, modules-off byte change without reason. Verdict from all
three reviewers: not ready as first written. Folded in (each item
maps to an edit above):

- **B1/B2 (all three)**: the req_id scan creates double-execution
  (StartBackground fallback re-runs the command) and a cross-bind
  where neither waiter matches its own exit. Removed: bind on
  `data.exec_id` from the start reply; no scan, no argv matching;
  ambiguous start never falls back to sync.
- **B3/B5 session+incarnation identity**: records now carry
  `SessionID` + `Generation`; incarnation passed on every call;
  mismatch → `lost`.
- **B5 capability gate**: `DetachedExecer` is offered only when the
  capabilities probe reports `detached-exec` + `journal-wait` +
  `journal-cursor`, so hisn < 0.6.7 (live 0.6.1) never attempts a
  detached start. Fake-0.6.1 test.
- **B6 exit/resume contradiction**: stated — clean exit stops the
  session and persists terminal marks; "running → reattach" is
  crash-recovery only; `Reconcile` kills provably-ownerless
  sessions, so post-crash resume reports `lost` with the command.
- **B4 crash window + `WriteSession` race**: single serialized
  `SaveSession` writer (app.go:969); `bgCounter` restored to
  max+1 in `InstallSession`; resume reports go to the persisted
  transcript.
- **B7 process-group semantics**: pinned kill escalation plus
  real-binary tests for leader-exits-child-survives and
  TERM-trapping child. The gate is now explicit (round-2 item 2):
  a Block 1 pre-check runs the leader-exits-child test against the
  real 0.6.7 binary BEFORE the flag can default to true; if hisn
  reports the exec exited while a child survives, the default
  stays legacy until the liveness story is expressible — the
  remaining `detached-exec`/`journal-wait`/`journal-cursor`
  capability gate does not cover descendants (round-2 item 3).
- **B8 zero-pgid sites**: every `e.pgid` use site listed and
  branched; a test asserts no `KillPgid(ctx, 0, …)` call.
  Zero-`pid`/`logPath` sites (`logSize`, the 64MiB retention cap,
  `readers`) are branched on the same `detachedExec != nil`
  condition (round-2 caveat).
- **Config `*bool`**: pointer-typed `hisn_detached_exec` so
  unset (true) and explicit false are distinguishable; the
  resolved bool (never the pointer) is plumbed onward.
- **Command construction pinned**: `exec.UserCommand` argv, `e.root`
  cwd, `e.signingEnv()` F9 env, `/dev/null` stdin documented.
- **User-visible output pinned**: `exec_id:`/`exec=` instead of
  fake pid/log paths; stdout+stderr merge disclosed; silent-kill
  contract preserved with a `signalled` record state.

Not adopted: renaming `hisn_detached_exec` (the brief names the
key); removing the cursor from the record (`ReqID` cross-check
kept, cursor kept for the wait loop's own advancement).

## 4. Mashūra round 2 (re-review) — folded in, then STOP

Round-2 verdicts: Gemini PASS WITH MINOR FIXES; the other two
reviewers still blocked, on items fixed in text above (crash
window decided as a pre-start `starting` record; `--incarnation`
confirmed on all three verbs from `--help`; interface gating as a
wrapper; per-exec cancellation contexts; worktree/notify/origin
fields added to the struct; leader-exits-child pre-check moved
before Block 1; reattach reachability stated; zero-pid/logPath
sites branched; wait bound = 24h reaper bound + the existing
`BgShellTimeoutSeconds` watchdog, SECS slice = 30s, re-base
before status re-check on exit 3/4 so an exit cannot fall between
the two). The user's cap is 2 rounds per gate, so no round 3 is
run. Implementation proceeds block by block; any residual
disagreement is recorded in the final report, not chased.

## 5. Implementation state (blocks 1–4)

- **Block 1** (`b25cdbe`): start/track/stop detached execs on the hisn
  backend. `sandbox.DetachedBackend` + `exec.DetachedExecer`,
  `hisn_detached_exec` (pointer-typed, resolved in wiring), durable
  `Session.DetachedExecs`, every pgid/pid/logPath site branched, kill
  via exec-signal TERM→poll→KILL. Fake-hisn + agent tests.
- **Block 2** (`444f1d0`): journal wait binding pinned (fake journal
  streams: own exit binds, other's ignored, timeout, session ended,
  gap naming the cursor, cursor advance). Agent-side cross-bind test.
- **Block 3** (`0fd544e`): restart and resume — reattach running,
  report finished once, report lost once (incl. `starting` crash
  records). `InstallSession` → `ResumeDetached`.
- **Block 4**: integration tests against the real 0.6.7 binary
  (skip cleanly without hisn / on a host that cannot run sessions;
  FAIL with `WAKIL_HISN_REQUIRE=1`), docs (`docs/sandbox-backends.md`,
  `docs/configuration.md`, `config.example.json`) and the CHANGELOG
  entry above.

Host command for the integration test:

    WAKIL_HISN_BIN=$PWD/.tmp/hisn-0.6.7/hisn-x86_64-linux-gnu go test -count=1 -v -timeout 10m -run TestIntegrationDetached ./internal/sandbox/hisn/

(`.tmp/hisn-0.6.7/` is already present; download and checksum the
`hisn-x86_64-linux-gnu` 0.6.7 asset into it if missing.)

## 6. Host result and CLI fix

### 6.1 Host finding (user ran it on rubin, 2026-11-27, HEAD `00e6d5e`)

`WAKIL_HISN_REQUIRE=1 WAKIL_HISN_BIN=$PWD/.tmp/hisn-0.6.7/hisn-x86_64-linux-gnu
go test -count=1 -v -timeout 10m -run TestIntegrationDetached ./internal/sandbox/hisn/`
→ all three tests failed at the first step:

```
JournalCursor: hisn journal --info: exit status 2: error: the argument '--info' cannot be used with '--session <SESSION>'
```

The unit tests passed because the fake hisn accepted this combination.

### 6.2 hisn 0.6.7 CLI facts (`hisn journal --help`, re-read from the 0.6.7
binary; the binary wins)

- `--workspace <WORKSPACE>`: a workspace name or id; without it, the
  workspace is derived from the current directory's canonical path.
- `--session <SESSION>`: session id or name.
- `--info`: prints `{"schema":"hisn-journal-info/v1","first_wseq",`
  `"last_wseq","files","bytes"}` **for the workspace** and exits; always
  JSON. It can't be combined with `--session`.
- `--after-wseq <N>`: records with wseq > N, checked to be contiguous.
  Exit 3 when N is ahead of the newest record (journal reset), exit 4 on
  a hole, exit 5 unused.
- `--wait [SECS]`: requires `--after-wseq`; works with `--json` and
  `--session`. Exit 6 E_WAIT_TIMEOUT after SECS. With `--session`, a
  `session/stop` for that session ends the wait (exit 0 if records
  arrived, else exit 7 E_WAIT_SESSION_ENDED). **A stop record written
  before the wait began, or a session that died without writing one, is
  not detected; the wait then ends only by timeout.**

Also verified against the 0.6.7 binary (dry invocations that fail before
touching any session):
- `exec --json --session x --detach -- true` → `error: unexpected
  argument '--json' found` (exit 2): `exec --detach` prints the JSON
  object by itself; `--json` is NOT an `exec` flag.
- `journal --wait` (no `--after-wseq`) → `error: the following required
  arguments were not provided: --after-wseq <N>` (exit 2).
- `journal --after-wseq 0 --wait 0 --session x --json` → the parser
  accepts, then `{"code":"E_WAIT_TIMEOUT",...}` (exit 6): a `--wait 0`
  slice is a cheap, safe dry invocation.
- `journal --info --json --workspace /tmp` → accepted; `--info` is always
  JSON, `--json` is harmless with it.
- `journal --info` on an empty journal prints `"first_wseq":null,`
  `"last_wseq":null` (void JSON nulls, not 0) — Go int64 fields decode
  nulls to 0.
- `journal --workspace /nonexistent` → `hisn: no journal for workspace
  <hex> (dir $XDG_STATE_HOME/hisn/workspaces/<hex>)`: the workspace id is
  a hash of the canonical path; a path is an accepted `--workspace`
  value and is canonicalized.
- `exec-output --help`: `--json` prints the reply object with **`data` as
  base64** (raw bytes are the non-JSON form). Our parser must decode.

### 6.3 The workspace value source

Wakil passes no `--workspace` at `run` time (`sessionArgs`,
internal/sandbox/hisn/session.go:495-497: `--session-id --profile --cwd
--ready-fd --name`, no `--workspace`), so hisn derives the workspace
from the supervisor process's canonical cwd. The supervisor is started
with `cmd.Dir = dir` (internal/sandbox/hisn/cmd.go:279) where
`dir = b.procCwd()` in both modes (session.go:537 "named", :583
"profile"), and `procCwd()` is `filepath.Join(b.opts.StateDir,
"proc-cwd")` (internal/sandbox/hisn/profile.go:491). The workspace is
therefore a function of `<StateDir>/proc-cwd` — Wakil's own state dir,
**not** Wakil's process cwd (the CLI calls in `output()` inherit the
Wakil cwd, cmd.go:92-94, which the brief forbids as a source).

`journal --info --workspace <procCwd>` therefore reconstructs exactly
the derivation hisn itself used, using the same path the supervisor ran
from. No read surface maps a session to its workspace name/id:
`ls --json` rows carry `id/name/state/dir/cwd` only (session.go:35-46)
— no workspace field. `--session` + `--info` is rejected by the parser,
so there is no other way to name the journal.

Source: `b.procCwd()` (profile.go:491). No guessing: hisn's own
hash-of-canonical-path rule (verified above: passing a path yields a
hex workspace id and reads that workspace's journal) makes the path
itself the identifier.

### 6.4 The detached-path CLI-call table

Every `hisn` CLI call in the detached path, checked against the 0.6.7
binary's `--help` for that subcommand:

| call site | argv | allowed per 0.6.7 help |
|---|---|---|
| `startDetached` (detached.go:83) | `exec --session S --detach --client wakil [--cwd C] --json -- <argv>` | **NO** — `--json` is not an `exec` flag (`error: unexpected argument '--json' found`, exit 2). Drop it; `--detach` prints the JSON by itself. |
| `execStatus` (detached.go:167) | `exec-status --session S --exec I --incarnation N --json` | yes — all four flags in 0.6.7 help; `--json` prints `hisn-exec-state/v1`. |
| `execOutput` (detached.go:220) | `exec-output --session S --exec I --incarnation N [--offset N] --json` | yes, but **`data` is base64** in JSON mode (help: "data as base64"). The parser must decode; the fake must serve base64. |
| `execSignal` (detached.go:254) | `exec-signal --session S --exec I --incarnation N --signal X` | yes — all flags in help. |
| `journalWait` (detached.go:338) | `journal --after-wseq N --wait SECS --session S --json` | yes — "--wait … Requires --after-wseq. Works with --json and --session". SECS always a bounded slice (30 today). |
| `journalInfo` (detached.go:298) | `journal --info --workspace <procCwd>` | **fixed** — `--info` cannot be used with `--session` (exit 2, the host failure). The wait names the same workspace (round-2 fix) so cursor and wait read the same journal. `journal_cursor_empty` state serves null wseqs in the fake. |
| `detachedCapabilities` (detached.go:265) | `capabilities --json` | yes. |

No other `journal`/`exec --detach` call sites exist in `internal/`
(grep-verified); the sync `exec` path (exec.go:156) is separate and
unchanged.

### 6.5 Blocks

- **Block 1 — the cursor call.** `journalInfo` queries
  `hisn journal --info --workspace <procCwd>` (source: `b.procCwd()`,
  profile.go:491), never with `--session`. Drop `--json` from
  `exec --detach`. Base64-decode `exec-output --json` `data` (with a
  round-trip check so a non-base64 reply in some other build stays
  usable, failing loudly on ambiguity). Tests: the cursor call passes
  `--workspace` and not `--session` (asserted on the fake's calls.log
  and on the recorded procCwd value); `exec --detach` carries no
  `--json`; base64 data decodes to the real bytes.
- **Block 2 — bounded waits and session death.** The slice stays 30s
  (`DetachedWait(..., 30)`, detached_start.go:316): bounded so every
  wait ends within 30s, short enough that a dead session is detected
  within one slice plus one recheck, and comfortably under the
  `BgShellTimeoutSeconds` watchdog. After each exit-6 timeout slice,
  probe `exec-status` before waiting again; a failed probe is the only
  signal for the two undetectable cases (stop before the wait, or a
  session that died without writing `session/stop`), so a failed
  probe is rechecked once after a short delay and then ends the exec
  as `lost` (exactly once). Exit 3 (reset): re-base via
  `--info --workspace` **and** probe `exec-status` (the existing
  detached_start.go:305-306 comment already promises both; the code
  only re-bases — an exit written before the reset would be missed
  forever without the probe). Exit 4: error naming the cursor.
  Exit 7: "session ended while waiting". Tests (fake): a session
  dying with no stop record ends via the timeout + exec-status
  recheck; a stop before the wait started; exit 3 re-base (+ status
  probe); exit 4.
- **Block 3 — faithful fake.** The fake rejects every flag combination
  real 0.6.7 rejects in the calls Wakil makes — at least `--info` with
  `--session`, `--wait` without `--after-wseq`, and `--json` on `exec`
  — with real hisn's exit status 2 and the `error: the argument ...`
  stderr shape. It also returns exit 0 at once when records exist past
  the cursor (including the exec's own `exec/request`), exit 3 when the
  cursor is ahead, `null` wseqs on an empty journal, and serves base64
  for `exec-output --json`. A test, active when
  `.tmp/hisn-0.6.7/hisn-x86_64-linux-gnu` exists, runs each produced
  flag combination (the detached-path argv table) against the real
  binary's argument parser via cheap dry invocations (empty-workspace
  `--info`, `--wait 0` slices, session refs that don't exist) and
  fails if the real binary would reject with a clap error; it skips
  cleanly without the binary.

### 6.5.1 Mashūra round 1 (BLOCKING findings, folded)

All 9 blocking findings were verified against the code cited; the
ones that are plain code facts are fixed in the blocks below.

- **F1 (busy-loop):** `WaitDetached` discarded `res.Cursor` on error
  (`return 0, cursor, err`) — the waiter's `newCursor > cursor` was
  always false, so any other exec's record re-spawned the CLI in a
  tight fork loop for 24h. Fix: return `res.Cursor` through
  `WaitDetached`; the fake's "exit 0 at once when records exist"
  (Block 3) now exercises it.
- **F2 (exit-3 spin):** the reset branch only re-based `if nc > cursor`,
  but reset means `cursor > nc` — the cursor never moved and the loop
  spun. Fix: re-base unconditionally (`cursor = nc` after reading it),
  then probe.
- **F3 (workspace derivation unproven):** `--workspace <path>` is an
  accepted form (no-journal error prints a hex id), but whether hisn
  uses the supervisor's cwd (our construction) vs `--cwd` (the project
  dir) is not confirmable from the no-userns box. The rejected
  alternative (relying on CLI cwd derivation) left the *same* ambiguity
  and added Wakil's own cwd — forbidden by the brief. Note the failure
  mode of picking the wrong path is loud, not silent: `--info` returns
  "no journal for workspace" (every start fails as `lost` at
  `JournalCursor`, never a wrong bind), and a too-high cursor lands on
  the reset path (F2 fix now probes before continuing). The named gate
  for a real host is in 6.6, unchanged in status.
- **F4 (session identity not carried):** every `DetachedBackend`
  method took `sessionID` and ignored it, using `b.ActiveID()`;
  `DetachedExecRecord.SessionID` was never set; a replaced session
  (same chat id, new session) could receive an old exec's verbs and
  `e-N` reuse could bind an exit to the wrong exec. Fix: populate
  `SessionID` at start in the agent start path; the wrapper exposes
  its ambient session id via a new `DetachedSessionID()` accessor;
  `ResumeDetached` and the wait loop compare the record's SessionID
  against the ambient one and report `lost` (never probe or reattach)
  on mismatch. The hisn verbs keep using the wrapper's (ambient)
  session — which is what `sessionID` already receives — and the
  `journalWait` bind stays exec_id-based (incarnation is not in the
  bound journal record; every exec-* verb is incarnation-guarded, so
  a rotation ends the exec as `lost` rather than binding wrongly).
  Backwards-compat: records with an empty SessionID (pre-fix) are
  accepted as before.
- **F5 (session/stop dropped):** a `session/stop` in an exit-0 batch
  was silently skipped (blocking the next wait via hisn's pre-stop
  blind spot). Fix: `journalWait` returns `DetachedSessionEndedError`
  if any parsed record in the batch is `session/stop` and no bound
  exit for this exec was already found.
- **F6 (no Go-side bound):** `journalWait` relied on hisn honouring
  `--wait`; tool-path tail reads used `context.Background()`. Fix:
  the wait CLI call carries a `context.WithTimeout(ctx, waitSecs+15s)`
  and the tool-path tail read path keeps `WithTimeout` (the `Background`
  uses in `detached_start.go` are on the other, already bounded,
  paths — no `Background` remains on the detached tool-result path:
  `readDetachedTail*` take the caller's ctx, which is deadline-bound
  by the tool timeout).
- **F7 (fake incomplete):** `exec --json` rejection + behaviour
  (exit-0-at-once with records, exit 3 ahead, null wseqs) added to
  Block 3 per above. Errors are emitted on stderr through `detLog`,
  matching the real flag-error stream.
- **F8 (timeout probe incomplete):** on exit-6 the loop now probes
  `exec-status` and if the exec is exited returns its exit code at
  once (an exit written before the wait began is otherwise missed —
  the 24h hang). A failed probe rechecks once after a short delay
  then `lost`.
- **F9 (exit-3 probe missing):** same-class as F8 but for reset; the
  existing comment promised the probe; it is now implemented.

Non-blocking findings adopted: base64 decoded unconditionally (fail on
invalid base64; the round-trip heuristic removed); `DetachedOutput`
returns the decoded length as the next offset; the stale
`req_id` comment corrected (ReqID is now learned from the bind
and stored); the `sessionId` field now populated at start (F4). Not
adopted: `isSessionEnded` "session ended while waiting" mismatch —
the typed errors are matched with `errors.As`, the substring check is
dead-fallback only (a wait-exit-7 today classifies via `errors.As`
successfully; left as is).

### 6.6 Open risks

- The real 0.6.7 `exec --detach` reply schema is `hisn-exec-start/v1`
  per the fake; the real shape was never seen on the host (the run
  failed at the cursor first). The parser only needs `exec_id` +
  `incarnation` and refuses to guess `incarnation == 1` — if the real
  reply names the field differently, the start fails loudly (never
  silently), and the host run will show it.
- The round-trip heuristic (removed per 6.5.1) left no trace in §6.6
  beyond this note; base64 is unconditional now.
- `exec-output --json` `data` base64 decoding: unconditional, and
  invalid base64 is an error rather than a pass-through. The fake
  serves real-hisn-shaped base64 so the decoded path is tested.
- One residual from Act 1: the host integration test cannot run
  sessions on this box (no userns) — but the CLI table above now
  covers every parser rejection class the test could hit before
  session-touching code, and dry `--wait 0` / empty-journal `--info`
  invocations exercise the same flags against the real parser.
- Round 2 (implementation review, BLOCKING only work): all three
  panels found no parser rejections in the new code. They found,
  now fixed: the wait also names `--workspace` (cursor and wait read
  the same journal, guaranteed); the reset branch has a 2s backoff
  plus a 10-cycle streak cap ending lost; a failed status probe after
  a reset rechecks once then lost; a test data race was fixed. Left
  open (environment-limited, named gate for rubin): real-session
  acceptance of the exec reply shape, the workspace derivation, and
  the incident where a session's own journal is read through the
  combined `--workspace`+`--session` wait (parity-verified as a
  parser shape only).

## 7. Wrap-up after interrupted session

Session D (2026-11-28) resumed from `4f659dd` after a desktop memory
event killed an application (culprit unknown — Wakil, `go test`, or a
hisn process; `58eda14` fixed a tight fork loop that respawned
`journal --after-wseq` before the fix landed). Baseline `4f659dd` on
`work/0.8.14`, plus one uncommitted test fix committed as `de4dad8`
(this section is pending that fix's docs update; the section is being
written now, so the docs tree is dirty until it lands).

### 7.1 Leftover from the interrupted session

`internal/agent/detached_test.go` was modified in the working tree
(unstaged) at session start; `git stash push` that one file, then:

- Committed version (`4f659dd`): `go test -count=1 -run
  TestDetachedStatusOutputAndSignal ./internal/agent/` FAILS. The fake
  composite's `DetachedWait` in "cont" mode returns an immediate
  timeout error with no sleep, so the reaper goroutine (`detachedWaitLoop`,
  `detached_start.go:336`) spins at native speed, filling the fake's
  unbounded `calls` slice (`detached_fake_exec_test.go:46-49 record`)
  until `record` runs out of memory (fatal error at slice growth,
  `0x10cc060` elements) — the exact runaway shape behind the desktop
  memory event, reproduced here in the unit test.
- Stashed version: passes (`ok ... 0.233s`). The reorder kills the
  still-running exec first (exercising signal isolation), then scripts
  the finished state.

Why the reorder is correct: once `f.mutate` scripts `Running=false`,
the reaper's probe-on-timeout path ends the record terminal almost
immediately, and `read_process_log` then reads the terminal record;
killing first keeps the exec running while the kill runs, so the
reaper cannot end it inside the kill window, and the later scripted
finish is seen only after the kill completes. Mashūra round-1 on the
fix (decide, 3 panels): 2× "reorder logically correct", 1× "incomplete —
masks kill-on-finished hang." Verified against
`tool_handlers.go:1677-1705`: detached `kill_process` sends TERM, then
polls exec-status with a **5s deadline** (`200ms` ticks) and always
returns ("terminated (SIGTERM)" or "killed (SIGKILL after 5s
timeout)") — no unbounded hang exists; the "forever" observation was a
test-fake accounting artefact (no new failing-test-first case is
warranted for that shape, and no code change was made to the kill
path). The reorder commit message records the reason.

### 7.2 Block 1 verification (against §6.5 Blocks 1–3 + §6.5.1 F1–F9)

| Planned item | Status | Evidence |
|---|---|---|
| `journalInfo` uses `--workspace <procCwd>`, never `--session` | done | `internal/sandbox/hisn/detached.go:340` `args := []string{"journal", "--info", "--workspace", ws}` (no `--session` anywhere on that call) |
| `exec --detach` drops `--json` | done | `detached.go:85` (from `bf19da1` diff) args no `--json` |
| base64-decode `exec-output --json` data, fail on invalid | done | `detached.go` `execOutput` (from `bf19da1`) |
| Every `journal --wait` bounded SECS + Go-side timeout | done | `detached_start.go:336` `DetachedWait(..., 30)`; `detached.go:384-388` `context.WithTimeout(ctx, waitSecs+15s)` |
| Cursor advances through `WaitDetached` (F1) | done | `detached.go` `WaitDetached` returns `res.Cursor` on error |
| Session/stop in batch = terminal (F5) | done | `detached.go:402-415` (`session/stop` → `DetachedSessionEndedError`) |
| Exit 3 re-base unconditional + probe (F2/F9) | done | `detached_start.go:421-458` |
| Exit 4 re-base before probe | done | `detached_start.go:393-413` (re-base at 398, probe at 404) |
| Exit 6 timeout → probe exec-status, recheck once, then lost (F8) | done | `detached_start.go:354-389` |
| Exit 7 = session ended (F5) | done | `detached_start.go:390-392` |
| Session identity carried (F4) | done | `detached_start.go:47` `SessionID: detachedSessionID(de)`; `detachedProbeStatus` mismatch guard; `detached_resume.go:50` |
| Faithful fake + real-binary parser parity (Block 3) | done | `detached_fake_test.go` exit-2 rejections (`--info`+`--session`, `exec --json`, `--wait` w/o `--after-wseq`); `detached_cli_parity_test.go` (skips cleanly without the binary) |
| Wait names `--workspace` too (round-2) | done | `detached.go:380` `--workspace b.journalWorkspace()` alongside `--session` |
| Reset branch backoff + streak cap (round-2 B2) | done | `detached_start.go:421-458` 2s backoff, `resetStreak > 10` cap, failed-probe recheck |
| Test data race fixed (round-2) | done | `detached_block2_test.go` `waitRecordTerminal` replaces racy lookup |
| gofmt / errorlint on new test files | done | `e2fa94f`, `4f659dd` |

### 7.3 Bounded-wait checklist (quoted)

```
internal/agent/detached_start.go:336: exitCode, newCursor, err := de.DetachedWait(ctx, rec.ExecID, rec.Incarnation, cursor, 30)
internal/sandbox/hisn/detached.go:380: args := []string{"journal", "--after-wseq", strconv.FormatInt(cursor, 10), "--wait", strconv.Itoa(waitSecs), "--workspace", b.journalWorkspace(), "--session", sessionID, "--json"}
internal/sandbox/hisn/detached.go:386: ctx, cancel = context.WithTimeout(ctx, time.Duration(waitSecs+15)*time.Second)
internal/sandbox/hisn/detached.go:340: args := []string{"journal", "--info", "--workspace", ws}  // cursor call, never --session
```

- Bounded SECS: `30` at the wait-loop call site; hisn-side primary bound
  plus the Go-side `waitSecs+15s` backstop (30+15=45s) per CLI call.
- No tight respawn: exit-3 branch has a 2s backoff and a 10-cycle streak
  cap; exit-6/4 branches always advance or terminate (timeout branch
  advances the cursor, or returns on failed-probe ×2); exit-7 returns;
  other errors return immediately. No branch loops back without
  progress or a backoff.
- Cursor call: `journal --info --workspace <procCwd>` — `--workspace`
  present, `--session` absent.

### 7.4 Memory-safe test runs (this box, sandbox)

`systemd-run --user --scope` is unusable here (`Failed to connect to
bus: No medium found`), so `ulimit -v` was tried first: **rejected** —
Go's memory allocator reserves far more address space than its heap,
so `ulimit -v 2097152` (2 GiB) kills every Go test binary with a
spurious runtime OOM (58 MB in use at the time). All runs below used
`timeout` (outer wall-clock kill) plus `-p 1/-p 2`, no address-space cap.

- **Detached tests, alone:** `timeout 300 go test -count=1 -timeout
  5m -run 'Detached|JournalWait|CLIParity'
  ./internal/sandbox/hisn/ ./internal/agent/ ./internal/exec/` →
  `ok hisn 14.25s`, `ok agent 0.44s`, `ok exec [no tests to run]`
  (the committed `4f659dd` fake test crashed OOM here before the
  `de4dad8` fix — see §7.1; after the fix the block is clean).
- **Gates:** `git ls-files '*.go' | xargs gofmt -l` empty (exit 0);
  `go vet ./...` exit 0; `golangci-lint run` 0 issues;
  `scripts/check_config_docs.sh` exit 0; `scripts/bench.sh --self-test`
  exit 0.
- **Full suite:** `timeout 1800 go test -p 2 -count=1 -timeout 30m
  ./...` — all 44 packages ok, no flakes, EXIT:0 (agent 174s,
  hisn 147s, tui 100s).
- **Race:** `timeout 900 go test -p 1 -race -count=1 -timeout 15m
  ./internal/agent/ ./internal/exec/ ./internal/sandbox/hisn/` →
  all three ok (agent 326s, hisn 145s, exec 10s), EXIT:0.
- **Modules-off identity:** `go test -count=1 -v -run
  TestContextModules ./internal/agent/` — all five tests PASS
  (byte-identical tool array + preamble, default is off).

### 7.5 Leftover processes / sessions (read-only, approved)

- `pgrep -af 'hisn.test|go-build|wakil-it|detached'` → only the probe
  shell itself (no hisn.test/go-build/wakil-it/detached matches). Nothing
  killed.
- `./.tmp/hisn-0.6.7/hisn-x86_64-linux-gnu ls --json` →
  `{"schema":"hisn-ls/v2","sessions":[]}` (no sessions at all). Nothing
  stopped.

### 7.6 Residuals

- The fake's unbounded `calls` recording (`record`) is what turned the
  committed `4f659dd` test into a memory bomb; the test now avoids
  that shape, but the fake itself is still unbounded — future tests
  that drive the reaper through long timeout loops should avoid
  scripting a finished state mid-test, or cap the recording.
- Host gate from §6.6 remains open: real-session acceptance of the
  exec reply shape + workspace derivation still needs a rubin run:
  `WAKIL_HISN_BIN=$PWD/.tmp/hisn-0.6.7/hisn-x86_64-linux-gnu go test
  -count=1 -v -timeout 10m -run TestIntegrationDetached
  ./internal/sandbox/hisn/`

## 8. Real reply shapes (host finding, 2026-11-28)

### 8.1 Host finding

User ran on rubin, 2026-11-28, HEAD `183cf56`:
`WAKIL_HISN_REQUIRE=1 WAKIL_HISN_BIN=$PWD/.tmp/hisn-0.6.7/hisn-x86_64-linux-gnu
go test -count=1 -v -timeout 10m -run TestIntegrationDetached
./internal/sandbox/hisn/` → all three tests failed at start with:

```
hisn: detached start outcome unknown — the command may be running: unparseable exec --detach reply: {"exec_id":"e-1","incarnation":"20261127T231343Z-b25d","pid":4,"schema":"hisn-exec-start/v1"}
```

That line is the real 0.6.7 reply to `exec --detach`. The fail-safe
behaved correctly; the parser's allowlist and the fake were built from
a guessed shape. Root cause: the parser (`startDetached`,
`internal/sandbox/hisn/detached.go:99-113`) declared `Incarnation int`,
so `json.Unmarshal` — correctly, per Go — failed on the real string
value and the `<= 0` guard flagged it "no incarnation". Incarnation is
a **string** (`<compact-RFC3339>-<4hex>`, e.g.
`"20261122T101500Z-9f3a"`, `execlog.rs:35-39`). This is the third
guessed-shape mismatch (1: `--info` with `--session`, 2: `--json` on
`exec --detach`, 3: this reply). No shape is guessed from now on:
every shape below is taken from the hisn repo at tag **v0.6.7**
(`.tmp/hisn-src/`, shallow clone, read-only) — exact sources per row.

### 8.2 Authoritative shape table

`Incarnation` is **always** `incarnation: string`. Its format is
`<compact-RFC3339>-<4hex>` (`incarnation_from`, `src/execlog.rs:35-39`).

| Call | Schema | Required fields (types) | Optional / conditional | Source (hisn tag v0.6.7) |
|---|---|---|---|---|
| `exec --detach` | `hisn-exec-start/v1` | `exec_id: string`, `incarnation: string`, `pid: int`. All three required, all top-level. **No `started` field** — Wakil's parser declared one (always empty); delete it. `pid` is required by the source but semantically ignored (§2.3 keeps pid/pgid out of detached), asserted as ignored by test. | none | `src/execcli.rs:293-301` (`json!` print); `docs/EXTERNAL-CALLERS.md:131` example shows the same line |
| `exec-status --json` | `hisn-exec-state/v1` | `schema: string`, `incarnation: string`, `exec_id: string`, `state: string` ∈ {`running`,`exited`,`signalled`,`lost`}, `argv0: string`, `started: string` (RFC3339), `pid: int` (**absent when `state != running`**), `stdout: {total:int, base:int}`, `stderr: {total:int, base:int}` | `seat: string\|null`, `ended?: string`, `exit_code?: int`, `signal?: int`, `signal_name?: string`, `cause?: string` ∈ {`exit`,`signal`,`exec-signal`,`session-stop`}, `output_open: bool` (always present; true while a pump has not seen EOF, `src/execlog.rs:111`), `supervisor_pid?: int`, `supervisor_start?: int` (stripped by `status_json`, `src/execlog.rs:566-574` — **not present on the CLI path, carried only in state files**) | `src/execlog.rs:90-122` (`ExecState`, `skip_serializing_if` on `Option`s); `src/execlog.rs:566-574` (`status_json` drops supervisor fields + `pid` when not running); CLI prints the supervisor reply unchanged (`src/execcli.rs:386-392` `without_ok`+`println!("{st}")`); `docs/CONTROL-PROTOCOL.md:247-252`; state set at `src/execlog.rs:99` |
| `exec-output --json` | **none** — bare reply object, **no `schema` field** | `data_b64: string` (base64 of output bytes), `offset: int`, `next: int`, `total: int`, `oldest: int`, `rotated_away: bool`, `eof: bool`, `state: string` | none | supervisor `do_execoutput`, `src/supervisor.rs:2242-2251` (`ok(json!{…})`); CLI prints the reply unchanged after `without_ok` (`src/execcli.rs:455-458`): no renaming, no `schema` added |
| `exec-signal` | **no stdout** on success | exit 0, no reply. Error → `hisn-error/v1` on **stderr** (via `exec_query`, `eprintln!`, `src/execcli.rs:350-354,497`), exit **125** (`EXIT_INTERNAL`), **regardless of `--json`** — `exec_query` prints JSON unconditionally | — | `run_exec_signal`, `src/execcli.rs:481-500`; supervisor reply `ok({exec_id, incarnation})` at `src/supervisor.rs:2332` (`do_execsignal`); CLI discards the reply body on `Ok(_)` and prints nothing. **The fake's `{"ok":true}` is therefore WRONG** — must print nothing on success. |
| `journal --info --workspace` | `hisn-journal-info/v1` | `schema: string`, `first_wseq: int\|null`, `last_wseq: int\|null` (null on empty journal), `files: int`, `bytes: int`, `unreadable: int` | none | `journal_info_json`, `src/main.rs:1477-1486`; `JournalInfo` struct `src/journal.rs:1276-1287` (`Option<u64>` = null) |
| `journal --after-wseq --wait … --json` | NDJSON journal records; errors as `hisn-error/v1` | see journal-record rows | — | `src/main.rs:1488-1502` (`cursor_failure`/`error_object`); exit codes 3/4/6/7: `src/main.rs:1112-1135` + `src/journal/wait.rs:50-53` |
| journal record, envelope | n/a (NDJSON line) | `v: int` (record version), `ts: string`, `wseq: int`, `session: string`, `kind: string`, `data: JSON object` | `client?: {uid:int, label:string, label_source:string, req_id?:string, seat?:string, role?:string}` | `JournalRecord`, `src/journal.rs:122-131`; `JournalClient` `src/journal.rs:140-157` |
| journal record `exec/request` | n/a | (envelope, above) | `data.op: string`, `data.stage: "request"`, `data.argv: [...]`, `data.seq: int`, `data.authz: {allow:bool}`, `data.detach: true` (detached), `data.cwd?: string` | `journal_exec_request_record`, `src/supervisor.rs:154-181` |
| journal record `exec/exit` (detached) | n/a | envelope (above) + `data.op: string`, `data.seq: int`, `data.exec_id: string` (`"e-N"`), `data.duration_ms: int`, `data.cancelled: bool`, `data.lost: bool` | `data.stage?: string`, `data.pid: int`, `data.attach: bool`, `data.incarnation?: string`, `data.seat?: string\|null`, `data.cause?: string` ∈ {`exit`,`signal`,`exec-signal`,`session-stop`}, `data.exit_code?: int` (`*int` — **absent when signalled**, never 0; see journal-exit rule below), `data.signal?: int`, `data.signal_name?: string`, `data.authz: {allow:bool}` (always present per `exit_record_data`) | `journal_exec_exit_record` + `exit_record_data`, `src/supervisor.rs:131-152` + `198-219`; detached fields conditional on `DetachedIdent` (`src/supervisor.rs:141-148`: `data.incarnation`/`seat`/`cause` only when `detached` is `Some`), absent on plain execs (`detach: false` record keeps v0.6.3 shape, `supervisor.rs:173-175`). `data.stage` is `"exit"` — present, not absent. |
| journal record `session/stop` | n/a | `data.workspace: string` (from `workspace.id`, not a session name), `data.cause: string`, `data.duration_ms: int` | `data.detached_execs_ended?: [string]` (only when non-empty), `data.exit_code?`, `data.signal?`, `data.signal_name?`, `data.oom_kill_delta?` | `src/supervisor.rs:1135-1149` + `4348-4385` (verified: stop_data built without workspace; `journal_session_with` adds `workspace: self.workspace.id`) |
| journal record `session/stop` | n/a | (envelope, above) | `data.workspace: string` (from `workspace.id`), `data.cause: string`, `data.duration_ms: int`, `data.detached_execs_ended?: [string]` (exec ids, present only when non-empty), `data.exit_code?`, `data.signal?`, `data.signal_name?`, `data.oom_kill_delta?` | `journal_session_with`, `src/supervisor.rs:1135-1149`; stop construction `src/supervisor.rs:4348-4385` |
| `capabilities --json` | `hisn-capabilities/v1` | `schema: string`, `version: string`, `protocol_revision: int`, `declared_protocol_version: int`, `features: [{name:string, available:bool, reason?:string}]` | — | `capabilities()`, `src/check.rs:677-717`; docs `EXTERNAL-CALLERS.md:173-178` |
| error (`hisn-error/v1` object) | `hisn-error/v1` | `schema: string`, `code: string`, `message: string` | — | **Narrowed:** `hisn-error/v1` on **stderr** — exit 125 for revision-4 exec verbs; exit 3/4/6/7 for journal waits; **independently of `--json`** (`exec_query` prints JSON unconditionally, `src/execcli.rs:340-354`; journal `cursor_failure(json)` honors `--json`, `src/main.rs:1488-1502`). Codes: `E_CURSOR_RESET` (exit 3), `E_CURSOR_GAP` (exit 4), `E_WAIT_TIMEOUT` (exit 6), `E_WAIT_SESSION_ENDED` (exit 7) — `src/main.rs:1112-1182,1194-1216`, `src/journal/wait.rs:50-53`; exec verbs: session unresolvable → `E_NOT_FOUND` (`require_revision` `src/execcli.rs:235-251`, exit 125 — **this is the dead-session probe signature, not a substring guess**); incarnation mismatch → `E_BAD_REQUEST` ("invalid incarnation", `src/supervisor.rs:2141`; wrong-incarnation signal target → `E_BAD_REQUEST` at `src/supervisor.rs:2284-2291`); `E_NOT_FOUND` unknown exec (`src/supervisor.rs:2165-2168`, `2217`), signal-not-running → `E_NOT_FOUND` (`src/supervisor.rs:2293,2330`); `E_UNSUPPORTED` older session (`docs/CONTROL-PROTOCOL.md:95`); `E_UNAUTHORIZED` member-signaling-others (`src/supervisor.rs:2303-2310`); `E_BUSY` (32 execs); `E_INTERNAL`/`E_TOO_LARGE`. **Without `--json`, journal errors are plain text** (`src/main.rs:1488-1502`); exec-verb errors are always JSON (above). **Classification:** an unparseable reply (refused terminal state, malformed JSON) and a terminal-state reply with the wrong shape both end the exec once as `lost` with the reason — never retried silently (Block 5). `E_NOT_FOUND` / `E_BAD_REQUEST`-incarnation / session-unresolvable → **lost** (terminal); `E_BUSY` / `E_UNSUPPORTED` / `E_UNAUTHORIZED` / non-hisn errors → retry with backoff under the 24h bound (Block 5). |

Wakil-side strictness (existing, kept): `startDetached` requires
non-empty `exec_id` and non-empty `incarnation` and refuses to guess
`"1"` (fail-safe stays "outcome unknown"). Exec-status `state` handling
must cover all four states + `cause`/`signal`/supervisor fields per the
table; `signalled` binds via the reaper (current code maps `exited`
→ code, `running` → running, other → verbose error — must accept
`signalled` and `lost` without calling it "unknown" while still never
fabricating a code. `exec-output` must read `data_b64` (current code
reads a `data` field — **wrong field name**, confirmed against
`src/supervisor.rs:2242`), `offset`/`next`/`total`/`oldest`/
`rotated_away`/`eof`/`state`, plus `--stream` default `stdout`
(clamp `next` at EOF per the EXTERNAL-CALLERS text "an offset beyond
total returns empty data with offset = next = total").

Unknown-field policy, from the docs (no guess required): the supervisor
dispatch is **strict** on requests (`deny_unknown_fields` —
`docs/CONTROL-PROTOCOL.md:67-72`); replies are built with `serde_json`
`json!` and the Go side reads by name, so extra fields are ignored
(Go `json.Unmarshal` default). Wakil performs this permissively — it
ignores unknown extra fields and refuses only wrong types / wrong
schema values.

**Journal bind must check the envelope `session`.** The journal is
workspace-wide (one journal per workspace directory). A `--session`
filter scopes the *query*, not the *bind*: record `session` fields
(`src/journal.rs:121-131` envelope) name the session that wrote them,
and Wakil's bind keys on `data.exec_id` **plus** the envelope
`session` (or at minimum skips a `session/stop` for a different
session). Otherwise a sibling session's `e-1` exit or `session/stop`
in the same workspace binds to this exec. Block 2 must branch on
`rec.Session == sessionID` before any terminal interpretation.

**`data.incarnation` on `exec/exit`.** The detached-exit record
carries `data.incarnation?: string` (see `exec/exit` row,
`src/supervisor.rs:145-148`). §6.5.1 F4 previously assumed it was
absent — it is not. The bind only matches on `exec_id` (wrong
incarnation would be a re-used `e-N` from a sibling session), and
`data.incarnation` is cross-checked only when present in the record
(see 8.4 Block 2). If `data.incarnation` is non-empty and differs
from the awaited incarnation, the record is **not** bound and is
recorded as a foreign exit (never as our exit).

**Exec-status `state` × `exit_code` coherence.**
`exec-status` maps `signalled`/`lost` to correct exit semantics:
`exited` → `*exit_code` (required when `state == "exited"` — refuse
`exited` with nil `exit_code` rather than rendering 0);
`signalled` → `*signal` (required when `state == "signalled"` —
refuse `signalled` with nil `signal` rather than computing
`128 + 0 = 128`); `lost` → no code, `*int == nil`; `running` → no
code. Wakil's old zero-code default is removed (§8.4 Block 2). Go
`int` zero values must not render a signalled or lost exec as
"exit 0". Parser fields use `*int` for `exit_code`/`signal`; absence
is never a code. Tests pin `signalled`/`lost` replies with absent
`exit_code`.

**Envelope `session` bind domain.** `rec.Session` is the session
**id** (not name): `Journal::new(dir, session_id)` at
`src/supervisor.rs:4111` stamps `session_id` on every record
(`Journal::new` docs, `src/journal.rs:431-433`), and Wakil's
`ActiveID()` is that same `--session-id` (`sessionArgs`,
`internal/sandbox/hisn/session.go:496`). So `rec.Session ==
sessionID` compares id to id — no name confusion. Verified against
source at tag v0.6.7 (`git describe` = `v0.6.7` in `.tmp/hisn-src/`).

**Journal exit × `data.lost`/`data.cancelled`/`data.signal`.**
The journal `exec/exit` record carries `data.exit_code?: int`
(absent when signalled), `data.signal?: int`, `data.lost: bool`,
`data.cancelled: bool`. The journal is the primary exit carrier, so
the `*int` rule applies here too: `data.exit_code` is `*int`;
`data.lost == true` → terminal `lost`; `data.cancelled == true` →
terminal `signalled` (the record's `data.signal` names it); a bound
exit with no `exit_code` and no `signal` is refused and falls back to
an `exec-status` probe, never rendered as exit 0.

**Gap contiguity under `--session` filter.** `cursor_select` checks
contiguity on the **unfiltered** record set before any filter
(`src/journal.rs:1388-1395`, comment: "checked BEFORE any other
filter is applied"). So `--session` does **not** trigger exit 4 on
sibling traffic: gaps come from retention/rotation racing the
reader, and exit 4 is genuinely a cursor problem, re-based by
`journal --info` + probed (Block 4). The §6.2 open point is closed
by source.

**Capabilities feature names.** The gate checks `available: true`
on the literal names `detached-exec`, `journal-cursor`,
`journal-wait` — quoted from `src/check.rs:689,690,707`. Wakil's
`detachedCapabilities` calls `capabilities --json` and matches those
literals; the fake's feature map must use the same literals in its
round-trip test (Block 2).

### 8.3 Real exec-start line (host fixture)

Verbatim from §8.1 (real 0.6.7):

```json
{"exec_id":"e-1","incarnation":"20261127T231343Z-b25d","pid":4,"schema":"hisn-exec-start/v1"}
```

### 8.4 Changes, tests, open risks (this session)

- **Block 2 (parsers + fakes):** `startDetached` takes `incarnation:string`
  from `hisn-exec-start/v1` (required non-empty) and drops the
  `started` field; `execStatus` parses `hisn-exec-state/v1` and handles
  `signalled`/`lost` with `*int` exit codes (never fabricated `0`);
  `execOutput` reads `data_b64` + `next` + `oldest` + `state` (not
  `data`), `next` is the returned next-offset, `rotated_away` maps to
  the "output rotated" log line, default stream `stdout` is documented
  (`docs/CONTROL-PROTOCOL.md:259`); `execSignal` expects no stdout on
  success (the fake's `{"ok":true}` reply is removed — it contradicts
  the source and would let a parity test certify a wrong shape);
  `journalWait` returns a structured outcome (code `*int`, signal,
  `lost`, `cancelled`) per the journal-exit rule in §8.2 — `data.lost`
  → `lost`, `data.cancelled` → `signalled`, a bound exit with no
  `exit_code` and no `signal` → refused, falls back to a probe;
  journal-record parsing per the table (exit 3/4/6/7 with
  `E_CURSOR_RESET`/`E_CURSOR_GAP`/`E_WAIT_TIMEOUT`/`E_WAIT_SESSION_ENDED`
  typed as before); the journal bind also checks the envelope
  `session` — session **id**, compared against `ActiveID()` — and
  `data.incarnation` (cross-check only when present); fakes emit
  exactly the table shapes (agent fake keeps the internal
  `"1"` incarnation placeholder — it is not a hisn reply shape, so it
  is not an authority-shape claim); the real exec-start line is a
  fixture. Failing tests first: real start line, each table entry,
  missing-required/wrong-schema refusals, `signalled`/`lost` with
  absent `exit_code`, envelope-session bind, `incarnation`
  cross-check, journal-exit `lost`/`cancelled`/`signal` cases,
  fake→parser round-trip. `pid` from the exec-start reply is
  parse-then-ignore (asserted in the test).
- **Block 3 (host capture):** `scripts/capture_hisn_detached_shapes.sh`
  — throwaway session in a temp workspace via `$WAKIL_HISN_BIN`, runs
  each detached-path call once, saves raw stdout/stderr/exit to
  `.tmp/hisn-shapes/<call>.json` (capturing **stderr**, where
  `hisn-error/v1` lives), stops the session. Calls covered in
  addition to the wait: `exec-start` (the §8.3 fixture capture),
  `exec-status` while running, after exit, after signal, with a bogus
  exec id, and with a wrong incarnation (the three cheap Blocker
  captures), `exec-output` plain and `--json`, `exec-signal` against a
  second `sleep 30`, `journal --info --workspace`, one
  `journal --after-wseq --wait 5 --workspace --session --json`, and a
  final journal read after the stop to capture the `session/stop`
  record. A Go test, when `.tmp/hisn-shapes/` exists, checks every
  captured reply against Wakil's parsers (skips cleanly without the
  directory). Under `WAKIL_HISN_REQUIRE=1` the capture test **fails**
  if the directory is absent. Cleanup is via `trap` so a failed run
  never leaves a session. Host command in §8.5. Open points remain:
  lost-state status, rotated output, and (if it does not occur
  naturally) the `E_WAIT_SESSION_ENDED` error object.
- **Block 4 (backoff + bounded fake):** reaper/wait loop:
  a wait that returns in <1s without progress (no matching record **and**
  no cursor advance) backs off 1s → 2→4→…→30s, reset on progress. In
  addition, every loop iteration that re-spawns the CLI — including
  exit 0 with foreign records and exit 6 with a successful running
  probe — passes a minimum delay gate (250ms, injectable clock) at the
  loop top, so no iteration can re-spawn faster than the gate
  regardless of branch; a tight loop is impossible even when unrelated
  journal records keep advancing the cursor. 250ms.
  **Streak caps:** exit-3 → 10-streak cap (§7.2); exit-4 → 10-streak cap
  (new). Exit-4 re-base also passes the 250ms gate. Exit-3/4 caps are
  subject to the probe-and-degrade rule below: a cap never declares
  `lost` for an exec the probe just said is `running` — at the cap the
  loop degrades to gated `exec-status` polling (250ms gate, no journal
  wait) for the rest of the 24h bound, so a live exec is never
  orphaned. `calls`-log on disk in the hisn fake is capped at 10,000
  lines (line count checked on each `detLog`; exiting non-zero past
  the cap without appending — the fake is a separate process and
  **cannot** `t.Error`/`panic` in the parent, so it returns a distinct
  non-retryable error the loop surfaces); the agent-fake `calls`
  slice is capped at the same 10,000 (exceeding panics the test with a
  clear message). Tests use an injectable clock (no real sleeps in
  unit tests). The exit-6 "recheck once" delay is 2s (existing
  `detached_start.go:377-381`, now pinned by test). The exit-3/4 caps
  are subject to the probe-and-degrade rule below: a cap never
  declares `lost` for an exec the probe just said is `running` — at
  the cap the loop degrades to gated `exec-status` polling (250ms
  gate, no journal wait) for the rest of the 24h bound, so a live exec
  is never orphaned. `calls.log` (hisn fake) is capped at 10,000
  lines; the cap-overflow signal is a distinct non-retryable error
  returned by the fake (see above) — the loop surfaces it, the test
  asserts it. Agent-fake `calls` slice likewise capped at 10,000 with
  a failing-test panic on overflow. Tests use an injectable clock
  (step-driven — the gate blocks until the test advances it; no real
  sleeps in unit tests). The exit-6 "recheck once" delay is 2s
  (existing `detached_start.go:377-381`, now pinned by test).
- **Block 5 (error classification):** probe failures → lost only on
  `E_NOT_FOUND`, `E_BAD_REQUEST`-incarnation, and the session-unresolvable
  `E_NOT_FOUND` (per `require_revision`). `E_UNAUTHORIZED` is retryable
  (transient-ish authorization refused at `src/supervisor.rs:2303-2310`),
  not terminal. `E_BUSY`/`E_UNSUPPORTED`/`E_UNAUTHORIZED` and non-hisn
  errors → retry with the same 250ms gate + backoff (never lost).
  Any failed probe twice → lost only when the error class stayed in the
  terminal set; transient classes keep retrying under the 24h bound.
  Probe retries live on the **outer** `detachedWaitLoop` (passing the
  250ms gate); an inner retry loop without its own gate is forbidden.
  A refused terminal-state reply ends the exec once as `lost` (Block 2
  refusal rule).
- **Open risks:**
  - The `lost` state's `exit_code` absence is inferred from the
    `Option` shape (`src/execlog.rs:100-102`), not observed on a host.
  - `detached_execs_ended` on `session/stop` is observed from docs, not
    from a captured record; Block 3's capture does not target it and the
    table entry remains documented-only.
  - Workspace derivation (`procCwd`) is still the 6.5.1 F3 question —
    loud failure mode, not a silent bind; Block 3 does not resolve it.
  - The journal `--after-wseq` contiguous-read invariant under a
    `--session` filter remains the §6.2 open point; Block 3 does not
    exercise cross-session record traffic.
  - `output_open` is parsed but its semantic effect on "truncated final
    tail" reporting is not specified further than the table entry.
  - `pid` is required by the table, parsed then ignored (§2.3 keeps
    pid/pgid semantics out of detached), and asserted as ignored by
    test.
  - Envelope `session` bind semantics are source-verified (session id,
    `src/supervisor.rs:4111`); the Block 3 capture asserts the real line
    equals `ActiveID()` anyway, cheap.
  - `output_open` semantic effect is open (table entry only).
  - `exec-output` next-offset pagination is guarded by `next > offset`
    and a bound; the "offset beyond total → offset = next = total"
    clamp is sourced to EXTERNAL-CALLERS (documented behavior).
  - No other guessed shape remains in the detached path after Block 2,
    but the host capture (Block 3) is the last gate for the shapes it
    covers; `session/stop`, signalled/lost statuses, error objects,
    and rotated output are **not** covered by the Block 3 script and
    remain open table entries.

### 8.5 Host commands (for the user to run on rubin)

Capture first (one real run of each call, raw replies saved):

```sh
WAKIL_HISN_BIN=$PWD/.tmp/hisn-0.6.7/hisn-x86_64-linux-gnu bash scripts/capture_hisn_detached_shapes.sh
```

Then run the integration test (parses every captured reply):

```sh
WAKIL_HISN_REQUIRE=1 WAKIL_HISN_BIN=$PWD/.tmp/hisn-0.6.7/hisn-x86_64-linux-gnu go test -count=1 -v -timeout 10m -run 'TestIntegrationDetached|TestCapturedShapes' ./internal/sandbox/hisn/
```

## 9. Testbed and journal workspace (§9)

Intent class: implement. Tier: 3 (cross-cutting: testbed access, capture script,
journal workspace fix, integration harness). This section is the §9 plan for
the follow-up work mandated by the session brief (testbed 192.168.1.213,
branch `work/0.8.14`, continue from 4c087e4).

### 9.1 Verified findings (file:line)

**9.1.1 Host results (user ran on rubin, 2026-11-28, HEAD 4c087e4).**
`scripts/capture_hisn_detached_shapes.sh` produced 17 files in
`.tmp/hisn-shapes/`. `TestCapturedShapes` failed:
`journal-after-stop lacks session/stop: stdout "" stderr "hisn: no journal
for workspace 2dd3d55aea825902 (dir
/home/valon/.local/state/hisn/workspaces/2dd3d55aea825902)\n"`.
`TestIntegrationDetachedKillSignalled` and `TestIntegrationDetachedWaitTimeout`
passed. `TestIntegrationDetachedExecAndJournalWait` failed:
`journalWait: hisn: journal wait timed out (cursor 0)`.

**9.1.2 Capture-script defect (verified).**
`scripts/capture_hisn_detached_shapes.sh:92` runs
`journal --after-wseq 0 --workspace "$WS" --json` where `$WS` is a randomly
named temp dir (`mktemp -d`, line 19,
`/tmp/wakil-capture-ws.XXXXXX`). `journal --workspace` takes a workspace
**name or id**, never a path (see 9.1.4): `journal_cmd` maps any value that
is not a valid workspace id (`workspace.rs:186-193` — exactly 16 lowercase hex
chars) through `workspace::workspace_id_for_name`
(`main.rs:998-1004`) — it is hashed as a *name*, not canonicalised as a path.
Script and production share the defect: both hash a path as a name (the
script passes the temp dir, `detached.go` passes `procCwd()`), and the
resulting id can never equal the session's workspace id, which is derived from
the canonical **session `--cwd`** at `run` time (`supervisor.rs:3804-3811`,
`policy.rs:518`). Hence "no journal for workspace 2dd3d55a…" — a workspace
that does not exist. This alone explains the `journal-after-stop` capture
failure, and it means §8.5 Block 3's "read `session/stop`" capture was
structurally impossible as written.

**9.1.3 Current Wakil journal calls (verified in tree).**
`internal/sandbox/hisn/detached.go:392-397` (`journalInfo`): `journal --info
--workspace <procCwd>`; `detached.go:441` (`journalWaitInc`):
`journal --after-wseq <cursor> --wait <secs> --workspace <procCwd> --session
<session id> --json`. `procCwd()` is `<StateDir>/proc-cwd`
(`profile.go:491`), and the supervisor is started with `cmd.Dir =
b.procCwd()` in both launch modes (`session.go:537` named, `:583` profile;
`cmd.go:279` `cmd.Dir = dir`). `sessionArgs` (`session.go:496`) passes
`--cwd rec.Cwd` and no `--workspace`.

> **Supersedes §6.3/§6.5.** The workspace value derived from the
> supervisor's `procCwd` paragraph in §6.3 (and the "a path is an accepted
> `--workspace` value and is canonicalised" claim in §6.2) is disproven by
> §9.1.4 below: a path is hashed as a *name*, never canonicalised as a path.
> Blocks below supersede §6.4's "fixed — …workspace `<procCwd>`… (round-2
> fix)" row and §7.2/§7.3's `journal --info --workspace <procCwd>` rows; the
> `data`/`data_b64` column in §6.4's `--json` note is corrected by §8.2
> (`data_b64`) and is not repeated here.
>
> **Mashūra rounds 1–2 on this section (blocked items folded in).** Round 1:
> (1) the cursor workspace-id source was an undecided OR — pinned in Block
> 3(b) to `session.json` at `primaryRuntimeRoot()+"/"+id+"/session.json"`;
> (2) a wrong-workspace cursor fails *silently* (null `last_wseq` → 0), so
> Block 3(f) parses `*int64` and a null is an error before any replay;
> (3) the `--session`-only wait has a cwd fallback in the session-death case —
> the same-workspace invariant is proven by
> `TestIntegrationJournalWorkspaceSame`, and the capture script asserts the
> fallback note is absent; (4) testbed safety: private `XDG_STATE_HOME` +
> `XDG_RUNTIME_DIR` under `/tmp/wakil-test/`, tar/scp with excludes, sha256
> compared on re-runs, Go preflight with a distinct "no toolchain" message.
> Round 2 found the cursor source still an OR and the source path
> `<runtimeRoot>` undefined against Wakil code; both are now pinned (Block
> 3(b); `runtimeRoots()` `session.go:732-745`). The mandate caps the review at
> 2 rounds, so no round 3 is run: the remaining disagreement (recompute vs
> `session.json`) is recorded here rather than chased. `session.json` was
> chosen because recomputing would re-implement hisn's SHA-256 preimage
> (`workspace.rs:114-124`) and `Policy::resolve` canonicalisation
> (`policy.rs:518`) in Go — the same class of guess that produced the §6.3
> bug — while `session.json` is the field hisn itself writes and reads for
> the very same resolution (`main.rs:951-952`).

**9.1.4 hisn 0.6.7 source facts (checked against `.tmp/hisn-src/` tag v0.6.7).**

- Workspace id = 16 hex of SHA-256 over the **canonical --cwd path**
  (`workspace.rs:114-124` `workspace_id_for_path`; supervisor records it in
  `session.json` at `supervisor.rs:3804-3811`, using `policy.cwd` which
  `Policy::resolve` canonicalises at `policy.rs:518`).
- The supervisor's workspace is that recorded id (re-read at
  `supervisor.rs:4098-4111`); the journal is written there
  (`Journal::new(workspace_dir.clone(), session_id…)`, `supervisor.rs:4111`),
  not in the supervisor's own cwd.
- `journal --session` alone resolves the workspace FROM the session's
  `session.json` / persistent markers (`main.rs:992-1008`,
  `journal_session_lookup` at `main.rs:941-966`; fallback to cwd-derived
  workspace at `main.rs:1027-1029` with a visible fallback note at
  `main.rs:1259-1268`). Explicit `--workspace` wins and skips resolution
  (`main.rs:1021-1022`).
- `--info` cannot combine with `--si sesión`/others (clap
  `conflicts_with_all`, `cli.rs:636-639`); a lone `--workspace` is accepted.
- `--workspace` on `run` is a strict **name** charset, never a path
  (`cli.rs:214-223`; `workspace.rs:172-184`).
- "no journal for workspace…" prints only when the workspace dir does not
  exist (`main.rs:1269-1274`).

**9.1.5 `startDetached` lost session binding (verified in tree).**
`internal/sandbox/hisn/detached.go:90-95`: `startDetached(ctx, argv)` derives
`sessionID := b.ActiveID()` from the ambient live session. The interface
method `StartDetached(ctx, sessionID, argv)` (`detached.go:148-150`) takes a
`sessionID` argument and discards it — on a session rotation racing between
the agent's `DetachedSessionID()` check and the verb, a verb rides the *new*
ambient session while the `DetachedExecRecord` still names the old one, so a
reused `e-N` id in the new session can cross-bind. The agent-side record
does pin `SessionID` at start (§2/F4), but `startDetached` itself never
asserts it, and the other `DetachedBackend` verbs (`ExecStatus`,
`ExecOutput`, `ExecSignal`, `WaitDetached`) share the ambient pattern. This
is a hardening item §8.2's envelope `session` + incarnation bind already
mitigates at the journal layer; the mismatch error for `startDetached` must
be a definite "not started" (no CLI call was made), never
`ErrDetachedAmbiguous`, because hisn never accepted the command.

### 9.2 Testbed design (Block 1)

Host 192.168.1.213 via plain
`ssh -o BatchMode=yes -o ConnectTimeout=10 192.168.1.213`, read-only
inventory first, then the harness over ssh. Verified 2026-11-28:

| Item | Value | Verified by |
|---|---|---|
| OS/kernel | Fedora 45 Server, kernel 7.3.3-300.fc45.x86_64 | `uname -a` |
| CPUs/RAM | 8 / 15973 MiB (14.3 GiB avail) | `nproc`, `free -m` |
| `unshare -U true` | works (exit 0) | direct probe |
| Disk | `/` 15 GiB, 1.3 GiB free (92%); `/tmp` tmpfs 7.2 GiB free | `df -h` |
| hisn | 0.6.7 at `~/hisn-ci/target/release/hisn` — NOT on PATH, NOT installed, do not change | `--version` |
| hisn state | `~/.local/state/hisn/workspaces/` holds 9378 workspace dirs (CI litter; `journal.jsonl` + `sessions/` per dir); no `~/.local/share/wakil`, no `~/.local/state/wakil/hisn` | `ls` |
| podman | `/usr/bin/podman` present | `which` |
| Missing | `go`, `git`, `golangci-lint`, any chromium/firefox | `which`/`go version`/`git --version` |

**Missing-tooling note for the user (install nothing system-wide, no sudo).**
The testbed user runs as `valon` (home `/home/valon`, PATH
`…/bin:/usr/local/bin:/usr/bin`). Whichever of these the user installs goes in
user space, e.g. `~/.local/bin` or `~/go`:

- Go: the integration tests need a Go toolchain (go.mod wants 1.26.11;
  `GOTOOLCHAIN=auto` fetches it). Suggested: install a user-local Go under
  `~/.local/go` and put `~/.local/go/bin` on PATH, or provide the exact path
  once installed.
- `git` and `golangci-lint` are only needed for the full gate, not for the
  hisn integration step.
- No browser: the browser tests must skip (no chromium) — recorded as an
  environment limitation, not a fabricate-and-pass.

**Safety of the testbed (reproducibility).**

- The `hisn` binary is user-owned, not installed, and must not be changed:
  all runs use `~/hisn-ci/target/release/hisn` exactly as-is. Its sha256 is
  recorded to a named file before the first run and compared on every re-run;
  a mismatch refuses to run (a CI rebuild mid-run is detected, not silent).
- The harness runs **under a private `XDG_STATE_HOME` and a private
  `XDG_RUNTIME_DIR`** (both under `/tmp/wakil-test/`), so every hisn workspace,
  session dir and journal it touches lives under `/tmp/wakil-test/…` — never
  in the 9378 CI-litter dirs under the user's `~/.local/state/hisn/`, and
  never in a foreign session's runtime root. `XDG_RUNTIME_DIR` is one of the
  variables the backend passes to hisn (`cmd.go:27-33` `clientEnvAllow`);
  `XDG_STATE_HOME` is NOT in that allowlist, so it is confirmed by an
  assertion that, after a run, the private `…/hisn/workspaces/` is non-empty
  and the user's `~/.local/state/hisn/workspaces/` count is unchanged.
- The throwaway sessions use unique ids (`wakil-it-<pid>` /
  `wakil-capture-$$`) and each run stops its own sessions; cleanup is a
  remote-side trap (a local trap does not fire when ssh drops), and `hisn-it`
  ends with a `hisn ls --json` empty check.
- No secrets in any command, output, or captured fixture; the repo transfer
  uses `tar` with an explicit exclude list (`.git/`, `.tmp/`, build outputs,
  `config*.json`, anything credential-shaped) — nothing credential-shaped is
  ever shipped to the testbed.
- Every remote command is bounded: `timeout` outside, `go test -timeout`
  inside; the journal wait slices are 30s with a Go-side backstop (existing
  bound, `detached.go:386-388`). `/tmp` is checked for `noexec` before the
  first run (`findmnt /tmp`); `/tmp/wakil-test/` is created `0700`.
- Go: `hisn-it` does not assume a toolchain on the testbed. The helper
  checks for a user-local Go (`~/.local/go/bin/go` or `$PATH`) and exits with
  a distinct "no toolchain" message if absent; `capture`/`inventory` do not
  need Go, so they still run without it.

### 9.3 Host findings consumed by this plan (user-verified, 9.1.1)

The three host results are mutually consistent with 9.1.2 + 9.1.5: the
capture reads a nonexistent workspace (script hashes a path as a name), the
wait reads nothing on the same wrong workspace (timeout at cursor 0), and
`KillSignalled`/`WaitTimeout` pass because they never read the journal —
kill/timeout classification comes from `exec-status`, not from a journal
record.

### 9.4 Touched paths

- `scripts/capture_hisn_detached_shapes.sh` (fix the workspace value; see
  Block 3b).
- `internal/sandbox/hisn/detached.go` (journal workspace value + session
  binding).
- `scripts/remote_test.sh` (new harness; Block 2).
- `docs/plans/detached-exec.md` (this section).
- Fake + parity tests in `internal/sandbox/hisn/` (workspace/session pinned).

### 9.5 Blocks with their tests

| Block | What | Failing test first | Fix | Remote re-run |
|---|---|---|---|---|
| 1 — inventory (done, this section) | Read-only testbed walk, written above. | — (evidence, not code) | — | — |
| 2 — `remote_test.sh` | Steps `hisn-it [regex]`, `capture`, `inventory`. Remote worktree: `tar`/`scp` of the repo (no `git` on the testbed) under `/tmp/wakil-test/` on the testbed (never touching rubin's live binaries or data, never installing anything, never sudo), `GOCACHE`/`GOMODCACHE`/`XDG_STATE_HOME` also under `/tmp/wakil-test/` (the 7.2 GiB free tmpfs; `/` has only 1.3 GiB free), `WAKIL_HISN_BIN=~/hisn-ci/target/release/hisn` (record its sha256 before running, do not change it), `WAKIL_HISN_REQUIRE=1`, `go test -run` with `-buildvcs=false` (no `.git` present remotely). A private `XDG_STATE_HOME` under `/tmp/wakil-test/` keeps every test run out of the 9378 CI-litter workspace dirs, so the harness's own sessions are isolated from any foreign workspace. Runs are bounded (`timeout` + `go test -timeout`); the script refuses to run if the binary is missing or the session prefix is not its own, and cleans up its own sessions on interrupt (`trap`). Local: `scp` captures back to `.tmp/hisn-shapes/`. | Script syntax (`shellcheck` + `sh -n`); the `hisn-it` invocation with `TestIntegrationDetachedExecAndJournalWait` fails on the unfixed tree with the specific message `journal wait timed out (cursor 0)` (assert that string — a missing-toolchain failure does not count as proof of a live env) | New script | `remote_test.sh hisn-it TestIntegrationDetachedExecAndJournalWait` (expected FAIL pre-fix with that message) |
| 3 — journal workspace fix | (a) `journalWait` drops `--workspace` and relies on `--session` **alone**: `journal_session_lookup` reads the workspace id from the session's `session.json` (`main.rs:951-952`) or persistent markers (`main.rs:965`), so a resolved `--session` already pins the same journal the supervisor writes to (`supervisor.rs:4111`) — no `--workspace` needed, and no workspace value is guessed. (b) **Cursor invariant pinned by test — THE ONE SOURCE, FIXED**: the workspace id is read from the session's `session.json` at `b.primaryRuntimeRoot()+"/"+id+"/session.json"` (Wakil's `runtimeRoots()` `session.go:732-745`: `$XDG_RUNTIME_DIR/hisn` read from the scrubbed env `cmd.go:67-77`, then `/tmp/hisn-$UID`; the same root hisn itself uses), parsed as the `workspace.id` field (`supervisor.rs:3804-3811` writes `{id, name}`; `main.rs:951-952` reads `meta.workspace?.id`). The recomputed `workspace_id_for_path` alternative is REJECTED (would re-implement hisn's hash + canonicalisation in Go and silently drift); `ls --json` cannot supply it (`session.go:35-46` carries `id/name/state/dir/cwd`, no workspace field — §6.3's "no workspace field" is about that ls surface, not session.json). If `session.json` is missing/unparseable the cursor call fails loudly (never a cwd fallback, never a recomputed guess). `journalInfo` parses `last_wseq` as `*int64` (see (f)); it must read the SAME workspace the wait reads (same-workspace invariant, tested). (c) `startDetached` asserts the interface `sessionID` against `ActiveID()` and returns a definite "not started" error on mismatch — never `ErrDetachedAmbiguous`, because no CLI call was made. (d) `StartDetached` preserves the passed session id into the record at the agent layer. (e) Capture script: read `session/stop` via `--session` (no `--workspace`) — `journal_session_lookup` resolves a stopped session too (markers, `main.rs:965`), and the script asserts stderr does NOT contain the cwd-fallback note (`main.rs:1259-1268`) — and `journal --info` from the session's cwd (`cd "$WS" && hisn journal --info` — the capture already starts the session with `--cwd "$WS"`, so CLI canonicalisation derives the same workspace, `main.rs:1027-1029`). (f) Fail-loud on the wrong workspace: `journalInfo` parses `last_wseq` as `*int64`; a null `last_wseq` is returned as an error whose text says the workspace has no cursor (the caller, not `journalInfo`, decides whether a live session's null means wrong-workspace; the guard lives in the caller, which knows whether the session is started). Guard covers both re-base paths (exit 3 and exit 4 also call `journalInfo`, `detached_start.go:393-458`): a null there never sets the cursor to 0 and replays. The start-side half is proven by the harness run: `session/start` is journaled at supervisor prepare (`journal.session_start_with_marker` `supervisor.rs:4113`), and the `--ready-fd`/`ready` line is written in `report_ready` `supervisor.rs:5116/5131` — both precede Wakil's first cursor read, which happens only after `Start` returns ready, so by the time the agent reads the cursor a session/start record exists on a non-empty fresh workspace (the integration test asserts it on the fresh private `XDG_STATE_HOME`, where every workspace is new). (g) `TestIntegrationJournalWorkspaceSame` (round-2 blocking, named here): the production `journalInfo` + `journalWait` calls against a real session on the harness (not merely the script's argv), with a non-empty journal, sibling-session traffic, and a `session/stop` for another session not binding (per §8); asserts cursor > 0 / non-null. (h) Probe-resolved vs journal-bound counting (round-1 non-blocking): the wait loop records a counter/log line when it resolves an exec via the 30s `exec-status` probe rather than a journal bind, so a dead journal is visible; the acceptance gate requires the journal bind itself (`TestIntegrationDetachedExecAndJournalWait`'s bind assertion), not a probe-resolved completion. | Fake-hisn parity: existing `detached_fake_test.go` asserts `--workspace <procCwd>` on the wait (must flip: wait must NOT pass `--workspace`); new capture-fixture test asserts `--session`-only journal read sees `session/stop`; null-cursor fake state (`journal_cursor_empty`) asserts the error path. Integration: `TestIntegrationDetachedExecAndJournalWait` (journal bind), `TestCapturedShapes` (session/stop fixture), `TestIntegrationJournalWorkspaceSame` (same-workspace, non-empty journal, sibling traffic) | Fix the three production call sites + the fake | Same `hisn-it` (expected PASS) + `remote_test.sh capture` then `hisn-it TestCapturedShapes` |
| 4 — records | Docs (this section), integration evidence from the remote runs, residual risks. | — | — | Final `hisn-it` green |

## 10. Testbed close-out

Intent class: implement. Tier: 3 (testbed ops, correctness-risk fixes).
This section closes the detached path against real hisn 0.6.7 so the branch
is release-ready. No tag, no release in this session.

### 10.1 Verified findings (file:line)

**10.1.1 What is green.** The detached path was verified against real hisn
0.6.7 on 192.168.1.213: `capture`, `hisn-it 'TestIntegrationDetached|
TestCapturedShapes'`, `hisn-it` (all), and `host-verify v0.8.13` all pass on
the testbed. `TestIntegrationDetachedExecAndJournalWait` now binds through
the journal — the `session.json` vs recomputed-hash dispute (§9.6 risk 6) is
settled by evidence, not by opinion.

**10.1.2 `--kind exec/exit` fix (root cause, host-verified).** hisn's
`journal --wait` exits 0 on the first *matching* record (`journal.rs:1484`
`r.kind == k`). Without `--kind exec/exit`, Wakil's wait returned on the
exec's own `exec/request` and timed out. Verified on the testbed binary:
`--session` alone returned records 3-4 (exec/request ×2) in 2 ms; with
`--kind exec/exit` it blocked until the exit at wseq 6. Fix committed as
`8608450`; tests: `TestJournalWaitCarriesKindFilter` (fake, asserts the
exact argv) and the integration `TestIntegrationDetachedExecAndJournalWait`.

**10.1.3 TMPDIR / sun_path (host-verified).** `t.TempDir()` sockets in the
`kvr` tests bind under `<TMPDIR>/<test>/<sub>/wd/.wakil/kvr-*.sock`. The
harness's long run-dir base made that 114 chars, exceeding
`sockaddr_un.sun_path` (108 incl. NUL; `src/session.rs:401`), and the bind
failed with "invalid argument". Fixed by a short `TMPDIR` (commit
`236ee5e`, `/home/valon/wakil/.tmp`). 4 of 6 kvr tests then passed on the
testbed.

**10.1.4 `TestTwoBackendsOnOneWorkspaceKeepSeparateStores` (testbed-only
failure) — ROOT CAUSE PROVEN (2026-11-28).** Evidence from the testbed
run `20261128T173338-125703` (HEAD `c7c08ba`, per-run `TMPDIR`
`/home/valon/wakil/t/202611`, `-run TestTwoBackends -v`):

- `kvr_test.go:412: KVRSocket path lengths: s1 0 bytes ""; s2 0 bytes ""`,
  then `kvr_test.go:415: each process needs its own live socket: "" vs ""`.
  Both backends report empty sockets — `planKVR`'s `>= 108` check turned
  staging **off**, so no bind was even attempted (no bind/listen error is
  printed by design; the check pre-empts it).
- The real socket paths would be 112-116 bytes (the harness probe
  measured 116 for the 8-char-instance name, 112 for the 4-char
  truncation): the per-run prefix is 26 bytes, the test-name/subdir
  middle is ~57 bytes, the `/.wakil/kvr-<inst>.sock` tail is 29 bytes
  with the full instance. Even the 4-char `shortInst` truncation
  (16 bytes of tail) left the path at 112 — still `>= 108`, so the check
  fired correctly and both backends got `""`.
- It is **not a race**: the failure is deterministic under a long
  `TMPDIR`, identical on every run. `-p 1`/`-parallel 1` would not
  change the path length; `-count=5` fails identically. The original
  "parallel sweep" theory from the `t.Logf` hint was wrong.
- Fix (committed after this evidence): `planKVR` keeps the full 8-char
  instance id (per-process uniqueness is the point of the per-instance
  socket; truncating it weakened uniqueness for no benefit — the
  workspace prefix dominates the length) and reports the exact byte
  length when the path is `>= 108`. The local reproduction test
  `TestKVRSocketPathTooLongForSunPath` (`internal/sandbox/hisn/
  kvr_test.go`) pins the behaviour: a deliberately long `cwd` must plan
  no service and the note must name `sockaddr_un` and the 108 limit.
- Harness side (corrected 2026-11-28 after the `-count=5` evidence run):
  the per-run `/home/valon/wakil/t/<6-char>` prefix (26 bytes) is too
  long (112-116 >= 108), the shared `/home/valon/wakil/.tmp` base (22
  bytes) is *also* too long (112 — measured in the harness run, so the
  earlier committed claim was wrong), and `/tmp/wakil-t-<6-char>` (17
  bytes) leaves it at 109. The measured-evidence base is plain `/tmp`
  (5 bytes): under `TMPDIR=/tmp` the test logs 93–94-byte sockets and
  PASSES, `-count=5` all green on the testbed (run
  `20261128T174124-133663`). The harness now falls back to `/tmp` when
  its probe exceeds 108 and logs the fallback pair (`TMPDIR
  /home/valon/wakil/t/202611 too long (>= 108); using measured base
  /tmp`, `kvr socket path (longest): /tmp/… (94/107 chars)`,
  `TMPDIR: /tmp (longest socket 94/107 chars)`). `/tmp` is used for
  this one disposable dir only (Go `t.TempDir` subdirs, no hisn state)
  and is removed with the run; everything else stays under
  `/home/valon/wakil/`.

**10.1.5 Harness (committed).** `scripts/remote_test.sh` runs everything
under `/home/valon/wakil/`: `wakil.git`, `bin/hisn-0.6.7` (sha256-verified
both sides, also on re-runs), `cache/{gomod,gobuild}` shared, `runs/<id>/`
per run (checkout + `hisn-runtime` + state). Session runtime root is
relocatable: `src/session.rs:32-39` `runtime_roots()` = `$XDG_RUNTIME_DIR/
hisn` first (absolute-only), else `/tmp/hisn-$UID`; `pick_root()` 42-48.
Workspace journal: `src/workspace.rs:49-70` → `$XDG_STATE_HOME/hisn`
(absolute-only). The per-user name registry is FIXED at
`/tmp/hisn-$UID/names.json` (`src/registry.rs:31-35`); tests use
`--session-id` so it is never written. Socket paths are asserted < 108
before any test runs. Sync is a tracked-only tar manifest (`git ls-files`),
so only tracked files reach the testbed; the SFTP server rejects overwriting
an existing 755 file, so the binary is uploaded to `<bin>.tmp.$$` and
`mv -f` into place.

### 10.2 Blocks

| Block | What | Failing test first | Fix | Testbed gate |
|---|---|---|---|---|
| 1 — harness + run isolation | Per-run short `TMPDIR` `/home/valon/wakil/t/<6-char run id>` (created at run start, removed with the run, `chmod -R u+w` first); keep-last-5 cleanup also removes stale `/home/valon/wakil/t/*` whose run dir is gone; print the longest socket path a test can produce under that `TMPDIR` for both the hisn `control.sock` and the kvr sockets; stop if either is >= 108. The currently-committed harness (`95e8ad5`) is committed first as its own commit. | `sh -n scripts/remote_test.sh`; a run with a too-long `TMPDIR` must stop with the length printed | `scripts/remote_test.sh` | `inventory` |
| 2 — TwoBackends | On the testbed: run alone with `-count=5 -v`, capture both backends' exact bind/listen errors, socket paths with byte lengths, and `-p 1` / `-parallel 1` results; write the root cause with that evidence in §10.1.4. Fix at the source (short socket names / short socket dir with a clear fallback error, or a `PrepareKVRDir` race fix); add a local reproducing test (e.g. deliberately long TMPDIR) and make it green locally and on the testbed with `-count=5` | the test itself, with host evidence captured first | `internal/sandbox/hisn/kvr.go` (if the race is real) and/or the test | `hisn-it TestTwoBackendsOnOneWorkspaceKeepSeparateStores` ×5 (count=5) |
| 3 — `--kind` review | Mashūra round on the `8608450` diff; fake tests + real-binary integration tests where the binary allows for: two-or-more concurrent detached execs (one exit wakes the reaper; the reaper matches exits by `exec_id`/`req_id`, not by order); wait exit codes 3 (reset), 4 (gap), 6 (timeout), 7 (session ended) under the kind filter; an exit already in the journal before the wait starts (cursor handling, no lost exit) | the missing cases as failing fake tests | `internal/sandbox/hisn/detached.go` / fakes as needed | `hisn-it TestIntegrationDetached` |
| 4 — full gates | Separate, never concurrent, bounded runs on the testbed: `capture` → `hisn-it` (all) → `go-test ./...` (-p 2) → `go-test -race` on `internal/sandbox/hisn` + `internal/agent` → the real `scripts/host_verify.sh v0.8.13` (whole script). Full `./...` once locally on rubin. Iterate until green; the only exception is the known-flaky list, at most one rerun each, each rerun reported. | — (verification block) | — | all four testbed gates + local `./...` |

### 10.3 Touched paths

- `scripts/remote_test.sh` (Block 1)
- `internal/sandbox/hisn/kvr.go`, `internal/sandbox/hisn/kvr_test.go`
  (Block 2)
- `internal/sandbox/hisn/detached.go`, `internal/sandbox/hisn/
  detached_test.go`, `internal/sandbox/hisn/detached_fake_test.go`,
  `internal/sandbox/hisn/detached_integration_test.go` (Block 3)
- `docs/plans/detached-exec.md` (this section)

### 10.4 Open risks

1. The `TwoBackends` failure may be a genuine product race in
   `PrepareKVRDir` rather than a path-length issue; Block 2 decides with
   host evidence, not presumption (10.1.4).
2. Wait exit codes under `--kind exec/exit`: hisn's server-side
   `session_stopped` check runs on the *unfiltered* run (`src/journal/wait.rs`
   — the exit-7 case is generated server-side), so session-end still works
   with the kind filter; Block 3 covers it with a fake + (if possible) a
   real-binary case.
3. Chromium is still missing on the testbed; browser-dependent tests SKIP
   (documented limitation, not a failure).
4. The `known-flaky` list: `TestIntegrationToolPath`, `TestIntegrationPeek`/
   approval tests, and kvr `TestTwoBackends…` (until Block 2 fixes it) —
   each gets at most one rerun and each rerun is reported.

### 10.5 Mashūra round 1 on 8608450 (BLOCKING findings, folded)

All three panels judged the one-line fix in isolation and found it
under-proven rather than wrong. The unshown paths were verified
against the code and the real binary before judging each item:

- **Binding key (verified, not a defect).** The bind is
  `data.exec_id` only (detached.go:579); `req_id` is returned as a
  cross-check, never matched (per §2.2 round-1 fix — matching on
  `req_id` created the original cross-bind). Two concurrent execs are
  safe by construction (distinct `e-N`), and `TestJournalWait_
  BindsOnlyOwnExit` pins the out-of-order case (B exits before A’s
  wait binds → cursor advances, timeout slice, then A binds).
- **Exit-code dispatch (verified).** `detachedWaitExit`
  (detached.go:62-80): 6→`DetachedTimeoutError`, 7→
  `DetachedSessionEndedError`, 4→`DetachedGapError`, 3→re-base plain
  error. Fake tests exist for each mode (`gap`, `rotate`, `timeout`,
  `closed`).
- **BLOCKING, fixed: the fake ignored `--after-wseq`.** The `cont`
  branch parsed the cursor but never filtered `wseq > cursor`, so a
  test could not catch a caller that never advances the cursor.
  Fixed: the fake now filters `rec.Wseq <= curWseq` (real hisn
  serves only records past the cursor, `main.rs:1027-1029`).
  Pinned by `TestJournalWait_WseqFilterHonoured`.
- **BLOCKING, fixed: no `exec/request`-only regression test for the
  root cause.** `TestJournalWaitCarriesKindFilter` asserted only the
  argv string. Added `TestJournalWait_ExecRequestOnlyTimesOut`:
  a journal with only the exec’s own `exec/request` returns
  `DetachedTimeoutError` (cursor unchanged), never a bind.
- **BLOCKING, fixed: exit already in journal before the wait.** No
  test seeded the awaited exit ahead of the wait. Added
  `TestJournalWait_ExitAlreadyInJournalBeforeWait` (exit at wseq 21,
  cursor 20 → binds at once, no timeout slice). This is the
  fast-command case the cursor-read-before-start ordering makes
  safe; now pinned.
- **Non-blocking, listed (not adopted this round):** more live
  multi-exec record output on the real binary; the fake’s `sawStop`
  precedence when an exit and a stop coexist; the `remote_test.sh`
  fixture-shipping brittleness (gitignored fixtures silently
  skipped when absent). None changes a result or leaks test data;
  they are carried as open points in §10.6.
- **`remote_test.sh` fixture shipping stays in the diff scope**
  (the panels’ `split-out` suggestion): the harness is the only
  consumer and the requirement is only testbed support — documented
  here, not split.

### 9.7 Status after Blocks 2–3 (2026-11-28)

- **Block 2 done, runnable.** `scripts/remote_test.sh` (inventory /
  `hisn-it [regex]` / `capture`) landed in 9c31f98. It syncs the repo via
  `tar` with credential excludes, runs under a private `XDG_STATE_HOME` +
  `XDG_RUNTIME_DIR` under `/tmp/wakil-test-wd-<pid>/`, refuses if the hisn
  binary is missing, and gives a distinct "no toolchain" error if Go is
  absent. Pre-fix, `hisn-it TestIntegrationDetachedExecAndJournalWait` is
  expected to fail with `journal wait timed out (cursor 0)` (assert that
  string — a missing-Go failure does not count).
- **Block 3 done, locally green.** `internal/sandbox/hisn/detached.go`:
  `journalWorkspace()` now reads `workspace.id` from the session's own
  `session.json` (the one source, validated as 16 lowercase hex; missing /
  unparseable is a loud error — no fallback, no recomputed hash);
  `journalInfo` parses `*int64` so a null `last_wseq` (a missing/wrong
  workspace, `main.rs:1034-1038`) is an explicit error in every caller,
  including both re-base paths; the wait drops `--workspace` and relies on
  `--session` alone (session.json/marker resolution, `main.rs:941-1008`);
  `StartDetached` asserts the interface `sessionID` against the ambient
  session and returns a definite "not started" error on mismatch. The fake
  now writes a real `session.json` at `run` time (`fake_test.go`, including a
  `workspace_id` state hook). New tests:
  `TestJournalCursorUsesWorkspaceIDAndNotSession`,
  `TestJournalWaitCarriesNoWorkspace`,
  `TestJournalCursorNullIsError`,
  `TestStartDetachedRejectsForeignSession`.
- **Verified:** `go vet ./internal/sandbox/hisn/` clean and the full
  package suite green except `TestCapturedShapes`, which still reads the
  defective pre-fix capture (`journal-after-stop` has no `session/stop`) —
  the fixture `remote_test.sh capture` regenerates.
- **Blocked (the two remotes).** To prove the fix against the real hisn 0.6.7
  the harness needs (a) the ssh host key trusted on the sandbox (you
  decide): `ssh -o StrictHostKeyChecking=accept-new 192.168.1.213 true`,
  and (b) a user-local Go on the testbed (no sudo, nothing system-wide):
  `mkdir -p ~/.local/go && tar -C ~/.local/go -xzf go.tgz` (or
  equivalent), then put `~/.local/go/bin` on PATH. With those done:
  `sh scripts/remote_test.sh hisn-it TestIntegrationDetachedExecAndJournalWait`
  and `sh scripts/remote_test.sh capture` (which re-captures into
  `.tmp/hisn-shapes/` and makes `TestCapturedShapes` go green).

### 9.6 Open risks

1. **Silent wrong-workspace (Mashūra round 1 — the previous F3/V3 claim was
   wrong).** `--info` on a **missing** workspace prints the empty info
   (`main.rs:1034-1038`) and null wseqs decode to 0, so a wrong workspace
   cursor is *silent*, not loud. The blocked-likely case is cursor 0 *behind*
   a long journal (full replay or exit-4 gap), not only cursor ahead → exit 3.
   A hashed-name workspace that coincidentally exists in the 9378 CI-litter
   dirs reads empty/wrong rather than erroring. Guard: a null `last_wseq`
   after the session has started is an error (the session has written
   records by then); running the harness under a private `XDG_STATE_HOME`
   removes the litter. The integration test is the gate: it starts the session
   with `--cwd` a known dir, so a wrong resolution is caught by the cursor
   guard and the exit-3/4 probe, never a silent wrong bind.
2. **`--info` cursor shape.** `journal --info` also cannot take `--session`,
   so the cursor must be read from the workspace the wait will read. If the
   cursor call and the wait resolve to different workspaces (cursor via cwd,
   wait via session), the wait's cursor is ahead of its journal → exit 3
   (reset, now probed per F9) **or** behind it → replay/gap; both are caught
   by the guard in risk 1. The test pins the same-workspace invariant by
   running both from the session cwd on the harness, and the same-workspace
   production test below.
3. **Session-binding on start.** `startDetached` asserting the interface
   session id makes a mismatch a loud error; the agent path populates
   `Record.SessionID` at start (F4). If some caller passes a non-ambient id,
   the start now fails instead of binding cross-session — intended, and
   separating the "not started" error from `ErrDetachedAmbiguous` (no CLI
   call was made). Covered by the new unit test.
4. **Testbed litter.** `~/.local/state/hisn/workspaces/` already holds 9378
   dirs (CI junk); every test run adds one workspace. Pruning is hisn's
   `ls --prune` (the backend already calls it in `Reconcile`); no ad-hoc
   deletion is planned. Mitigated by the private `XDG_STATE_HOME` on the
   harness (Block 2), so the harness never writes there.
5. **No browser / no Go on the testbed at plan time.** Browser tests skip
   there; Go must be provided by the user (see 9.2) before Block 2's remote
   re-run is meaningful.
6. **Cursor workspace-id source (round-2 blocking — pinned, exactly one).**
   `ls --json` rows carry `id/name/state/dir/cwd` only (`session.go:35-46`),
   so the cursor cannot read a workspace field there; the sources are the
   session's `session.json` at `b.primaryRuntimeRoot()+"/"+id+"/session.json"`
   (the `workspace.id` field, `supervisor.rs:3804-3811`) — one source, fixed
   in Block 3(b). The recomputed `workspace_id_for_path` alternative is
   rejected (it would re-implement hisn's hash + canonicalisation in Go and
   would be the path equivalent of the bug). The workspace id is validated as
   16 lowercase hex (`workspace.rs:186-193`) before it is passed as a
   `--workspace` value (otherwise hisn would silently hash it as a name).
   Proven equal to the supervisor's records by
   `TestIntegrationJournalWorkspaceSame` (same-workspace, non-empty journal,
   sibling-session traffic, another session's `session/stop` not binding, per
   §8). If `session.json` is missing or unparseable the cursor call fails
   loudly; there is no cwd fallback and no recomputed guess.
7. **No production-vs-capture proof (round-1 blocking).** The capture script's
   `cd "$WS" && hisn journal --info` proves CLI derivation, not production's
   `journalInfo` argument list. Acceptance therefore requires
   `TestIntegrationJournalWorkspaceSame`: the production `journalInfo` +
   `journalWait` calls against a real session on the harness (not merely the
   script's argv), for the same-workspace invariant in risk 6.
8. **Timeout-masking risk (round-1 non-blocking).** On a dead journal every
   exec still completes via the 30s `exec-status` probe, so the feature can
   look green while the journal path is broken (as happened here behind green
   unit tests). The acceptance gate therefore requires a journal bind (the
   `TestIntegrationDetachedExecAndJournalWait` bind assertion), not merely a
   probe-resolved completion; probe-resolved exits are counted for the log
   line added in Block 3.
9. **Leader-exits-child pre-check (B7) and 1 MB tail retention.** No host
   result is recorded anywhere; the three integration tests exercise neither.
   Either the B7 + tail tests run on the testbed before `hisn_detached_exec`
   defaults to true, or that default stays off and the waiver is recorded
   here — no silent assumption either way. Status: still to check (open). Note
   that waiting on the testbed's Go still blocks any run.
10. **Driver workspace vs. the "live" hisn on rubin.** The live hisn on rubin
    is 0.6.1; the capability gate keeps it on the legacy path (never attempts
    a detached start), so Blocks 2–3 here change no live-binary behaviour.

## 11. Release close-out (§11)

Intent class: implement + external (testbed SSH, push). Tier: 3 (multi-file,
cross-cutting: harness, browser, kvr). Mashūra: 1 plan review + 1
post-implementation review, max 2 rounds per gate. No tag in this session.

### 11.1 Verified findings (file:line, re-checked 2026-11-28)

Baseline: `work/0.8.14` at `70731862eca114b5ced2be369538aba9232c611d`,
clean except untracked `assets/wakil-braille-big.jpg` (user asset, stays
untracked). Commits since `95e8ad5`, oldest first: `8924575`
per-run TMPDIR and dual socket-path check; `00464d5` §10 plan;
`c7c08ba` kvr socket short name and length check; `9022789` per-run
TMPDIR socket-length math; `5262bf2` kvr socket path report and harness
TMPDIR fallback; `111391f` TMPDIR under /tmp; `1c52d10` drop stale
fallback; `72af4a4` TMPDIR fallback to measured /tmp base; `3f826b6`
§10.5 Mashūra findings, fake honours --after-wseq, three Block 3
cases; `d234d1e` CGO_ENABLED=1 for -race; `7073186` distinct error when
the testbed lacks a C toolchain.

hisn (local side, re-checked): `.tmp/hisn-src` is `v0.6.7` at
`84e70391119852e301fc1ede2f4f74e6c4bfcb71`; binary
`.tmp/hisn-0.6.7/hisn-x86_64-linux-gnu` sha256
`d438caaedbd5b56d0b7e7cc34614fa36d5ff1eecf6b3cabd644a67b7be17cb0e`
(matches `SHA256SUMS`). No other hisn tree exists; none may be fetched.
hisn refs used below: `src/session.rs:401` (socket path >= 108
refused), `src/journal.rs:1484` (`journal --wait` returns on the
first matching record — the `--kind exec/exit` filter is required),
`src/session.rs:32-39`/`42-48` (runtime roots), `src/workspace.rs:49-70`
(state home), `src/registry.rs:31-35` (fixed `/tmp/hisn-$UID/names.json`).

Feature (unchanged in tree): background processes through hisn
`exec --detach` plus `journal --after-wseq N --kind exec/exit --wait`
(`internal/sandbox/hisn/detached.go:526` journalWait argv; `:460`
journalInfo `--info --workspace`; `:372-417` workspace id from the
session's own `session.json` at
`b.primaryRuntimeRoot()+"/"+id+"/session.json"`, validated as 16
lowercase hex, loud error when missing/unparseable — no cwd fallback,
no recomputed hash). The journal workspace id from the session's own
`session.json` is proven against real hisn (§9/§10 evidence pattern).

Testbed (from task context, to be re-proven by run): 192.168.1.213
(Fedora 45, 8 CPU, 16 GB, root 98G with about 80G free, /tmp tmpfs
with a per-user quota). Wakil's area is
`/home/valon/wakil/{wakil.git,bin/hisn-0.6.7,cache/{gomod,gobuild},runs/<id>,t/}`.
Harness `scripts/remote_test.sh` steps: `inventory`, `capture`,
`hisn-it`, `go-test`, `host-verify`. Go 1.26.11
(`~/.local/go/bin`), git, gcc, golangci-lint present. Chromium is not
installed. `~/hisn-ci` is the user's hisn dev tree, off limits.
Already green (Claim, prior session): the race gate at `7073186`
(`internal/sandbox/hisn` ok 182.5s, `internal/agent` ok 282.0s);
`host_verify.sh v0.8.13` PASS 23 / FAIL 0 / SKIP 1 at an unrecorded
HEAD. `capture`, `hisn-it` (all), `go-test ./...` predate `c7c08ba`,
`5262bf2`, `3f826b6` and do not count — all gates below re-run at the
final HEAD.

#### Browser binary (Block 1)

`internal/browser/launch_local.go:36-41` `newLocalLauncher`: PATH
search, in order, `google-chrome`, `chromium`, `chromium-browser`,
`chrome`, `google-chrome-stable`, `headless-shell`; if the match is a
distro wrapper script, `resolveBrowser` (`launch_local.go:83-106`)
replaces it with the first non-script real binary from
`realBinaryCandidates` (`launch_local.go:57-64`):
`/usr/lib/chromium/chromium`, `/usr/lib64/chromium-browser/chromium-browser`,
`/usr/lib/chromium-browser/chromium-browser`,
`/usr/lib64/chromium/chromium`, `/opt/google/chrome/chrome`,
`/usr/lib/chromium/chrome`. Flags (`launch_local.go:212-232`
`buildLocalAllocOpts`): `headless=new`, `remote-debugging-pipe`
(private pipe, no TCP port), `no-first-run`,
`no-default-browser-check`, `no-sandbox`, `disable-gpu`,
`disable-dev-shm-usage`, `disable-crash-reporter`,
`disable-breakpad`; `UserDataDir` is a fresh `os.MkdirTemp("", 
"wakil-chrome-profile-")` per attempt (`launch_local.go:190`) and
`HOME=<userDataDir>` (`:227`). `ExecPath` is set from
`resolveBrowser` (`:229-231`), empty result lets chromedp search PATH.
The only env var is `WAKIL_BROWSER_LIVE` (`launch_local.go:48`,
`liveEnv`): in a test binary `launch` is refused
(`errLaunchInTest`, `:51`, `:172-174`) unless `WAKIL_BROWSER_LIVE=1`.
There is no `WAKIL_CHROMIUM_PATH` env var in the tree: the binary
comes from PATH (first of the list above) or from the `browserPath`
config argument (`manager.go` `NewManager(exe, browserPath)`). The
`//go:build browser` integration tests
(`manager_integration_test.go:1,13-18`,
`newTestManager` `:22-30`) skip when `NewManager` errors, i.e. when
no binary is on PATH. `TestTunnel_AbruptForwarderDeathReapsEverything`
(`tunnel_disconnect_test.go:62`) and friends are build-tag-free.
`live_docker_test.go:54-59` `TestLive_BrowserLifecycleInHardenedContainer`
needs `WAKIL_BROWSER_LIVE_IMAGE` and skips otherwise; on the testbed
(plain SSH, no docker daemon assumed) the harness sets only
`WAKIL_BROWSER_LIVE=1` — `live_docker_test.go` still skips for lack
of the image env var, and the `browser`-tag tests run only under
`-tags=browser` (never in the default `go-test ./...` or
`host_verify.sh`: no `host_verify.sh` step passes `-tags=browser`,
verified by reading `scripts/host_verify.sh:156-202`).

Conclusion for Block 1: `chromium` on PATH satisfies the code; Fedora
provides it as package `chromium` (and `chromium-headless` as the
headless shell). The `headless=new` flag needs the full browser
binary, so the package to install is `chromium` (runtime deps to
confirm by `rpm -q` and a launch probe), not the headless shell
alone. The harness will set `WAKIL_BROWSER_LIVE=1` in `remote_env`
for the `go-test` step so the integration tests actually launch.

#### TwoBackends (Block 2)

`internal/sandbox/hisn/kvr.go:69` `planKVR`: default socket
`<cwd>/.wakil/kvr-<inst>.sock` (`:110-111`, full 8-char instance id,
never truncated); `:113-115` refuses `len(sock) >= 108` with the
exact byte length in the note ("sockaddr_un limit"). No bind is
attempted when the check fires, so no bind/listen error is printed by
design. `kvr_test.go:396`
`TestTwoBackendsOnOneWorkspaceKeepSeparateStores`: two fake
backends, second shares the first's `HostCwd`; `:412-413` logs both
paths with byte lengths; `:414-417` fails if either is `""` or both
are equal. `kvr_test.go:426`
`TestKVRSocketPathTooLongForSunPath` pins the too-long behaviour
locally (a deliberately long cwd must plan no service and the note
must name `sockaddr_un` and 108). §10.1.4 evidence: under a long
TMPDIR both backends reported empty sockets (deterministic, not a
`PrepareKVRDir` race — `kvr.go:173` `PrepareKVRDir` is only reached
with a planned socket); under `TMPDIR=/tmp` the test logged 93–94
byte sockets and PASSED with `-count=5` (run
`20261128T174124-133663`). Block 2 re-runs it at the final HEAD.

#### TMPDIR and space hygiene (Block 3)

Harness today (`scripts/remote_test.sh`, re-checked line by line):

- Per-run TMPDIR: `RUN_TMPDIR="/tmp/wakil-t-$TID"` (`:98`, `TID` =
  `run-id` with dashes stripped, first 6 chars), the default used in
  `remote_env` (`:185` `TMPDIR=$RUN_TMPDIR`). A second per-run dir
  `RUN_TMPDIR_PER_RUN="$WAKIL_HOME/t/$TID"` (`:99`) and a fallback
  `RUN_TMPDIR_FALLBACK="/tmp"` (`:101`) exist for bookkeeping.
- Socket math (measured locally this session with `printf|wc -c`
  against the probe strings in `check_socket_path` `:219-261`):
  longest kvr socket under `/tmp` = **94 bytes** (< 108, passes);
  under `/tmp/wakil-t-ABCDEF` = **109 bytes** (>= 108 — the fallback
  fires); under `/home/valon/wakil/t/ABCDEF` = **116 bytes**.
  `control.sock` under the run's `XDG_RUNTIME_DIR` =
  `/home/valon/wakil/runs/X/hisn-runtime/hisn/wakil-it-000000000000000000/control.sock`
  = **83 bytes** (probed with id `wakil-it-000000000000000000`).
  Current behaviour: `check_socket_path` probes both, falls back to
  `/tmp` with a log line when the kvr probe is >= 108, and dies if
  it is still >= 108. `check_socket_path` runs before `remote_env`
  in every `do_*`, so the used base is already `/tmp` (§11.5
  rejected the earlier "printed vs used can differ" claim). What
  remains real is the misleading fallback log line (`:251` names
  `$RUN_TMPDIR_PER_RUN`, the variable that was *not* probed) and the
  cleanup defects below. (The brief's claim "/tmp/wakil-t-<6> leaves it
  at 109 — still >= 108" is confirmed.)
- Cleanup guarantee: `cleanup_run_tmp` (`:134-138`) removes
  `RUN_TMPDIR` (`chmod -R u+w` first), but **nothing calls it** —
  `grep` shows no `trap` and no invocation in any `do_*` function.
  `TID` is the `YYYYMM` prefix of the run id (`:97`,
  `cut -c1-6`), so the "per-run" dir is monthly. The per-run dir is
  removed only by the keep-last-5 prune (`prune_runs` `:157-168` +
  `prune_stale_t` `:140-145`) on a later run, and
  `prune_stale_t`'s live-run check compares `t/<YYYYMM>` against
  `runs/<full-run-id>`, which never matches, so it deletes every
  `t/*`. Block 3 closes this: a unique `TID`, a pattern-guarded
  `cleanup_run_tmp` that refuses `/tmp`, a local-side trap (a
  remote-side trap is disclosed as absent before), and a fixed
  stale check.
- Space gates: `quota_gate` (`:147-155`) checks **one** path,
  `/home/valon/wakil`, stopping below 3 GiB (3221225472 bytes). It
  does **not** check the `/tmp` quota (the per-user tmpfs quota the
  brief names). But every `do_*` function runs `quota_gate` at its
  start (`:272`, `:303`, `:323`, `:347`), so the gate does run
  before each testbed step. The `/tmp` half is missing.
- The harness has no self-test: no script checks the fallback path,
  the cleanup trap, or the socket probes. Block 3 adds one, following
  the repo's shell-test pattern (`scripts/host_verify_summary_test.sh`,
  `host_verify_hisn_test.sh`, `context_usage_test.sh`).

### 11.2 Touched paths

- `docs/plans/detached-exec.md` (this section, §11).
- `scripts/remote_test.sh` (Block 3: exit-code propagation —
  `{ cmd; echo status }` pattern instead of `| tail`, keeping the
  tail for output only where it cannot mask; unique per-run `TID`
  plus a pattern-guarded `cleanup_run_tmp` that refuses `/tmp` and
  anything not matching `/tmp/wakwa-t-<unique>`; local trap + a
  remote-side trap disclosed as absent before; corrected fallback
  log line; dual space gate over `/home/valon/wakil` and `/tmp`).
- `scripts/remote_test_selftest.sh` (new: no-SSH self-test — the
  probe math, the fallback, the trap guard, the dual gate, and the
  exit-code propagation).
- `internal/browser/` (only if a gate failure forces a fix — none
  expected; the block is install + verify).
- `internal/sandbox/hisn/kvr.go`, `kvr_test.go` (only if Block 2
  goes red — expected green given §10.1.4).

### 11.3 Blocks with their tests

Harness contract (pinned; fixes §11.5 findings 1, 4, 5, 6):
`go-test` takes the **whole test line as one quoted argument**
(only `$1` reaches the remote command — `remote_test.sh:269` — so
unquoted multi-word invocations silently drop flags). `hisn-it`
takes an explicit regex, never the `TestIntegrationDetached`
default, for "all". The remote command's exit status is propagated
(local status-preserving pattern, never a bare `| tail`). A gate is
green only when: the remote status is 0, the `ok` count matches the
expected package count, there is zero `FAIL`, and no timeout line
appears. `WAKIL_BROWSER_LIVE=1` is set only on the browser
invocation (never in `remote_env`, which feeds `hisn-it` and
`host-verify` too). The `-tags=browser` gate requires `-v`, zero
SKIP among the tagged tests, and the resolved binary path recorded.

| Block | What | Failing test first | Fix | Remote re-run |
|---|---|---|---|---|
| 1 — Chromium | `sudo dnf install -y chromium` on 192.168.1.213 only (the one sudo allowed). Record `rpm -q chromium`, `rpm -ql chromium` (binary names on PATH), `command -v` for each PATH candidate, the resolved path, and the version from that path. Inventory reports the browser as present. | — (system install, not code) | — (no harness change) | `go-test '-v -count=1 -tags=browser ./internal/browser/'` with `WAKIL_BROWSER_LIVE=1` on that invocation only; `-v` + zero SKIP + the resolved binary path recorded |
| 2 — TwoBackends | `go-test '-count=5 -v -run TestTwoBackendsOnOneWorkspaceKeepSeparateStores ./internal/sandbox/hisn/'` at the final HEAD. If green: record root cause (path length, §10.1.4) with evidence — the earlier empty-socket errors at 112–116 bytes, and the 93–94 byte sockets under the effective TMPDIR. If red: capture both bind/listen paths with byte lengths, decide path-length vs `PrepareKVRDir` (`kvr.go:173`) race with `-p 1` / `-parallel 1`, fix at the source, add a local reproducing test. | the test itself, with host evidence captured first | `internal/sandbox/hisn/kvr.go` and/or the test, only if red | `-count=5 -v` green on testbed AND locally |
| 3 — TMPDIR hygiene | (a) Unique per-run `TID` (not the `YYYYMM` prefix). (b) `cleanup_run_tmp` refuses anything not matching `/tmp/wakwa-t-<unique>` (pattern guard; `/tmp` explicitly refused); local `trap ... EXIT`, remote-side trap disclosed as absent. (c) `quota_gate` checks both `/home/valon/wakil` and `/tmp` (stop below 3 GiB on either; the gate measures filesystem availability, not the per-user quota — disclosed). (d) Corrected fallback log line (names the probed variable). (e) `scripts/remote_test_selftest.sh`: shellcheck + `sh -n` + a no-SSH dry run asserting the probe math (94 < 108, 109 >= 108), the fallback, the trap guard, the dual gate, and the exit-code propagation. | `scripts/remote_test_selftest.sh` fails before the fix (trap guard absent, monthly `TID`, one gate) | `scripts/remote_test.sh` (+ selftest) | selftest green + `inventory` green |
| 4 — Full gates | At the final HEAD, in sequence, never concurrent, each with a timeout: `capture`; `hisn-it 'TestIntegration'` (all integration tests in `./internal/sandbox/hisn/`); `go-test '-count=1 -p 2 ./...'`; `go-test '-count=1 -race ./internal/sandbox/hisn/ ./internal/agent/'`; `go-test '-v -count=1 -tags=browser ./internal/browser/'` with `WAKIL_BROWSER_LIVE=1` on that invocation only; `scripts/host_verify.sh v0.8.13` (whole script, run on rubin from the pushed HEAD; a testbed run needs a git clone on the testbed and is an open point until the push exists — before it, Block 4's host_verify gate is the rubin run); and `go test ./... -p 2` locally on rubin. Known-flaky (one rerun each, reported): `internal/browser TestTunnel_AbruptForwarderDeathReapsEverything` and browser tests under load, `internal/tui TestSelectionRawMiddle` under `-race` (covered by CI's race job, not the testbed race gate), `internal/trace TestTrace_FlushedPrefixEndsOnLineBoundary`. Any other failure is real: fix with the failing test first, one signed commit per fix, rerun all gates at the new HEAD. Any commit after a gate run invalidates that gate (docs-only commits excepted, recorded). | — (verification block) | — | all gates green at one HEAD, each with its status-propagation check green |
| 5 — Release readiness | Push `work/0.8.14` to origin (plain push, no force). Wait for CI on the pushed HEAD; record each job's result (gofmt, go vet, race detector, coverage floors, config-doc consistency, deadcode, Dockerfile Go version pins, darwin cross-compile, docker build, goreleaser snapshot, sandbox image multi-arch, installer). No tag. | — (release block) | — | CI green on the pushed HEAD |

### 11.5 Mashūra round 1 on §11 (BLOCKING findings, folded)

All three panels reviewed the same four files. Unanimous BLOCKING
findings, each verified against `scripts/remote_test.sh` as written
before being accepted (read in full this session):

- **BLOCKING, fixed in plan: exit-code masking (unanimous, found
  independently by all three).** `do_go_test` (`:293`),
  `do_hisn_it` (`:340`), `do_capture` (`:353`), `do_host_verify`
  (`:314`) pipe the remote test through `| tail -n N` under
  `#!/bin/sh` + `set -eu`, no `pipefail`: the pipeline status is
  `tail`'s, so a red test, a `timeout` kill, or a build failure
  exits 0. §11.3 is rewritten to pin the acceptance definition
  (remote status propagated; count of `ok` lines; zero `FAIL`; no
  timeout) and §11.4-risk-1 is retracted (the mask was the tail,
  not a green baseline).
- **BLOCKING, fixed in plan: `host-verify` is not `host_verify.sh`.**
  `do_host_verify` (`:298-317`) runs a silenced `git log` (no `.git`
  in a tar checkout, so it cannot work) and one narrow `go test
  -run`; it never invokes `scripts/host_verify.sh`, and the §11
  gate claiming "the whole script" had no harness path. The plan now
  states this plainly and Block 4's host_verify gate is defined as
  the real script run in a git checkout (locally on rubin from the
  pushed HEAD; on the testbed from a clone of `wakil.git` once it
  is pushed — before the push the testbed `host-verify` step is a
  named open point, not a gate). The earlier "PASS 23 / FAIL 0 /
  SKIP 1" is unreproducible as stated and is not claimed.
- **BLOCKING, fixed in plan: the trap would remove `/tmp`.**
  `cleanup_run_tmp` (`:134-138`) unconditionally `rm -rf $RUN_TMPDIR`,
  and `check_socket_path` reassigns `RUN_TMPDIR="/tmp"` before any
  test runs, so a naive `trap` removes `/tmp` itself; the per-run
  dir is anyway monthly (`TID` is `YYYYMM`, `:97`), so the trap
  would delete a shared dir and `prune_stale_t` (`:140-145`) can
  never match a real run id and deletes every `t/*`. Block 3 now
  starts with a unique `TID`, a pattern guard that refuses anything
  not matching `/tmp/wakwa-t-<unique>` (and refuses `/tmp`), a
  local-side trap, and a remote-side trap whose absence is
  disclosed. The loose-in-`/tmp` leftover problem after a `timeout`
  kill is disclosed as an open point (a short-but-private base is a
  possible fix, kept as a follow-up, not assumed).
- **BLOCKING, fixed in plan: `do_go_test` drops arguments after
  `$1`.** `pkgs="${1:-./...}"` (`:269`) means `go-test ./... -p 2`,
  `go-test -race <pkgs>`, and `go-test -tags=browser
  ./internal/browser/` each silently lose flags/packages; `hisn-it`
  defaults to `TestIntegrationDetached`, not "all", and hardcodes
  `-count=1`, so Block 2's `-count=5` cannot go through it. The
  gates below now pass the whole test line as **one quoted
  argument**, and `hisn-it` is pinned to an explicit `TestIntegration`
  regex for "all" and an explicit `-count=5` line for Block 2.
- **BLOCKING, fixed in plan: browser coverage can be silently zero.**
  With no `-v`, skips are invisible; the `-tags=browser` tests skip
  when `NewManager` errors (`manager_integration_test.go:22-30`).
  Acceptance now requires `-v`, an assertion of zero SKIP and at
  least N PASS for the tagged tests, and the resolved binary path
  recorded — not package presence alone (also answers the Block 1
  finding that `chromium --version` by name may not exist on
  Fedora: record `rpm -ql chromium`, `command -v`, and the resolved
  path instead).
- **BLOCKING, fixed in plan: `WAKIL_BROWSER_LIVE=1` unscoped.**
  `remote_env` feeds `go-test`, `hisn-it`, and `host-verify`, so
  setting it there would start a real Chromium for any package
  reaching `localLauncher.launch` (not just `internal/browser`)
  and add load to the race gate. It is now set only on the browser
  invocation (Block 4 names it explicitly).
- **Disagreed and rejected (recorded): the "printed vs used TMPDIR
  can differ" claim.** The panels are right that `check_socket_path`
  runs before `remote_env` in every `do_*`, so the ordering claim in
  §11.1 is dropped. What remains real is the misleading fallback
  log line (`:251` names `$RUN_TMPDIR_PER_RUN`, the variable that
  was *not* probed) and the destructive-cleanup problems above.
- **Open points carried (not blocking, recorded in the final
  report):** `prune_stale_t` always prunes; the `/tmp` space gate
  measures filesystem availability, not the per-user quota (the
  quota mechanism is unverified — the gate is checkable only as
  `df` evidence); the `report_sessions` live-session check is
  dead code (the `python3 -c` quoting and the `ls --json` shape
  grep never match); the trap is local-side only (ssh drop leaves
  the remote on its own); the race gate omits `internal/exec` and
  CI's race job is the cover for the `internal/tui` flaky case
  (`select_raw_test.go:147`); the one outer `timeout 900` covers
  the whole suite; `do_capture` bypasses `remote_env`; the
  `scripts/remote_test_selftest.sh` dry-run mode does not exist and
  must be designed (pinned in §11.3 as a no-SSH self-test);
  `git log $base..HEAD` in `do_host_verify` cannot work (no `.git`
  in a tar checkout) and the "clone of the pushed HEAD" comment is
  false; the `hisn_detached_exec` default question (B7 +
  1 MB tail, §9.6 risk 9) is **contradicted by the tree** —
  `internal/config/config.go:1486-1491` `HisnDetachedExec()` returns
  `true` when nil, so the default is already on and §9.6 risk 9's
  "either the tests run or the waiver is recorded" is resolved by
  evidence (the default is on *and* the tests are what Blocks 2–4
  run; the waiver is not needed, but the fact is recorded here and
  in the final report as an open point).

## 12. v0.8.14 release (§12)

Intent class: implement + external (testbed SSH, PR, merge, signed tag,
release). Tier: 3 (multi-file, cross-cutting: harness, test cleanup,
changelog, version). Mashūra: 1 plan review + 1 post-implementation
review, max 2 rounds per gate. The section holds verified findings with
file:line, touched paths, blocks with their tests, and open risks.

### 12.1 Verified findings (file:line, re-checked before writing)

**HEAD / branch.** `work/0.8.14` at `9a9d7babf69eb7561a403ef068a1941739dbeaec`
(verified: `git log -1 --format='%H %G? %s'` → `G fix: forward
WAKIL_BROWSER_LIVE`), pushed to origin
(`git rev-parse origin/work/0.8.14` = `9a9d7ba`, 2026-11-28 22:40 UTC).
Tree is clean except untracked `assets/wakil-braille-big.jpg` (user
asset, stays untracked; tracked files are clean, verified by
`git diff --stat`). `git log 7073186..HEAD` = the 6 session commits
from §11 (76eadec, 7b1570b, d2b59e7, 34a4a95, 78b99ee, 9a9d7ba).

**0.8.13 flow (the procedure to follow, verified).**
`v0.8.13` (tag object `1b4b296c0421c5fb4effafb004c4db401b77a1e5`) points
at commit `bccb12f` (annotated: `object bccb12f`, `tag v0.8.13`,
`tagger Valon Mamudi`, message "Wakil v0.8.13", SSH-signed). `v0.8.13`
is an ancestor of `work/0.8.13` (the release line), and `work/0.8.13` is
an ancestor of `master` (`git merge-base --is-ancestor`) — so merging the
release branch into master was a **fast-forward** (no merge commit). Local
`master` today is `72248bb`, one commit past `bccb12f` — the 0.8.13 Block
3-4 results doc `docs: 0.8.13 Block 3-4 results — CI green, tag verified,
release published` — which exists **only on local master**:
`git rev-parse origin/master` = `bccb12f` (fresh fetch confirms), `git
branch -r --contains 72248bb` is empty, and `72248bb` is not an ancestor
of `work/0.8.14`. Pushing `work/0.8.14` straight to `master` would
therefore orphan `72248bb`. The ancestry of the branch vs `origin/master`
holds (`origin/master` IS an ancestor of `work/0.8.14` — 58 work-only
commits, 0 master-only commits by `git rev-list --left-right --count
origin/master...work/0.8.14`); the divergence is between local `master`
(`72248bb`) and `work/0.8.14`. Tags for 0.8.4…0.8.13 exist and point at
the last release-line commit before the tag point; `bccb12f` is exactly
`work/0.8.13`'s HEAD at tag time, and the master tip moves one further
commit after it (the Block 3-4 results doc). The release workflow
(`.github/workflows/release.yml`) triggers only on `push: tags: ["v*"]`:
`on.push.tags: ["v*"]` (line 7), `permissions: {}`, concurrency
`group: release, cancel-in-progress: false` (lines 10-13) — never from
branch pushes. `tag.gpgsign = true` is set in `git config`, so
`git tag -a` produces a signed tag; still verify with `git tag -v v0.8.14`
before pushing. Signed tag via `git tag -a v0.8.14 -m "Wakil
v0.8.14" <sha>` (matching the 0.8.13 message "Wakil v0.8.13" — the
plan's earlier draft read "wakil 0.8.14" and was corrected).

**The §11 report mismatch (correction recorded here).**
The §11 final report listed `host_verify.sh v0.8.13` as
"PASS 21 / FAIL 1 / SKIP 2" with the FAIL blamed on `hisn-floor`
(local hisn 0.6.1). The user's own run at the same HEAD reports
"PASS 22 / FAIL 2 / SKIP 0" — both FAILs are `golangci-lint` and
`check_deadcode` on `fmtSscan`; `hisn-floor`, `real-hisn` and
`bench-shellcheck` now PASS (the user has hisn 0.6.7 at
`/usr/local/bin/hisn` and shellcheck installed). The §11 summary block
was paraphrased, not pasted, and the floor FAIL recorded then is not
what the run actually said. Recording here so the mismatch is not
repeated: from now on the final report pastes the host_verify summary
block verbatim with the HEAD it ran at.

**fmtSscan (Block 1, verified).**
`internal/sandbox/hisn/integration_test.go:2124`
`func fmtSscan(s string, n *int) (int, error)` is the only
definition and the only caller in the tree (grep over the repo for
the bare name returns exactly this one hit; the other `Sscan` hits are
the stdlib `fmt.Sscan` from `internal/exec/`). The `78b99ee`
unique-token fix removed its last caller (the global `SIGKILL` loop in
`TestIntegrationStopKillsSleeper` called `fmtSscan` on pgrep pid
strings), leaving a now-dead helper. The user verified this at
`9a9d7ba`. `scripts/check_deadcode.sh` runs
`go run golang.org/x/tools/cmd/deadcode@v0.52.0 -test ./...` and
`scripts/deadcode_allow.txt` is the allow-list; the user FAILs are the
`unused` (golangci-lint) and `check_deadcode` findings on this helper.
Fix: delete the function (11 lines, `:2124-2134`); nothing else is
deleted — no caller, no import, no test body. `errors` stays used
elsewhere in the file (`errors.Is` and friends), so no import change.
Do not allow-list it.

**report_sessions (Block 2, verified).**
`scripts/remote_test.sh:307-318` `list_sessions_now()` runs
`hisn ls --json | grep -o '"id": "[^"]*"'` — the space after the colon
assumes pretty-printed JSON; `hisn ls --json` emits compact JSON
(`{"schema":"hisn-ls/v2","sessions":[]}`, §7.5 shape), so the grep
never matches a real session row. `report_sessions` (`:471-489`) runs
`python3 -c '…s[\"id\"]…'` — `\"` inside single quotes is literal, so
Python raises `SyntaxError` on every run, `2>/dev/null || true`
swallows it, and `live_left` is always empty. Net: every run reports
"no live sessions left by this run" without ever checking.
Worse than the plan first stated: if the parser ever worked, it would
stop **every** live session the `ls --json` read would list —
including pre-existing ones and any session in the shared fallback root
`/tmp/hisn-$UID` (§layout: hisn reads both `$XDG_RUNTIME_DIR/hisn` and
the fallback root to discover sessions, documented at the top of
`remote_test.sh`) — with no link to `added` at all.
Mashūra round 1 found three more blocking gaps, all verified in the
file:

- (B2) The before/after diff alone is not proof of ownership. The
  rewrite snapshots `before_live` (ids whose state is live/running per
  `internal/sandbox/hisn/session.go:35-39` `lsEntry` and `:73`
  `Live()`), computes `new_live = after_live − before_live`, and
  stops an id only if it is in `new_live` **and** its `dir` is under
  `$RUN_HISN_RUNTIME`. A session in the fallback root that appears
  during the run (e.g. from the user's own work) is reported as
  pre-existing, never stopped.
- (B3) `report_sessions` is called only after a green run: `do_go_test`
  (`:349-357`), `do_hisn_it` (`:418-427`) and `do_capture` (`:448-457`)
  `die` on a non-zero rc *before* the call. Leaked sessions are most
  likely exactly on the failure path. The rewrite moves the call onto
  the `trap ... EXIT` path alongside `cleanup_run_tmp`, preserving
  the non-zero exit if either the test or the session check failed.
  The listing/parse error swallow (`2>/dev/null || true`) is removed:
  a failed listing, a failed parse, or a missing `python3` is a hard
  failure, not "no live sessions". "Still live" is polled with a
  bounded grace period; anything not ended (`session.go:106`
  `Ended()`, `:134` `transitional()`) counts as live.
- (B4) The self-test covers all three branches via a stub design:
  a pre-existing live session is reported and left alone, a
  run-started live session is reported and stopped by exact id, and a
  session that survives a stop fails the run. The stub half runs
  locally against a fake `hisn` (no SSH); the real-session half runs
  once on the testbed.

Block 2 rewrites `list_sessions_now` (JSON parse, not grep-space) and
`report_sessions` (before/after snapshots under the run env, stop each
new live id by exact id only, re-list with a bounded poll, FAIL the run
only when a still-live id is in `new_live`). `hisn stop --session <id>`
syntax is confirmed by the 0.6.7 binary (`hisn stop --help` → `stop
[OPTIONS] --session <SESSION>`).

**Testbed leftovers (Block 3, verified by observation).**
`/tmp/wakwa-*` on the testbed has 8 dirs, all empty (0 bytes total) and
owned by valon (`/tmp/wakwa-1715099`, `/tmp/wakwa-204473`,
`/tmp/wakwa-2563509`, `/tmp/wakwa-3511122`, `/tmp/wakwa-4221719`,
`/tmp/wakwa-4314205`, `/tmp/wakwa-4511419`, `/tmp/wakwa-5313056`),
plus 17 loose `/tmp/Test*` dirs (Go `t.TempDir` subdirs from pre-guard
runs whose TMPDIR was bare `/tmp`, e.g.
`/tmp/TestBlock2_JournalExitSignalled1006853510`). The guard in
`cleanup_run_tmp` now `rm -rf`s only `/tmp/wakwa-<6-alnum>` and refuses
`/tmp` and anything else, so these pre-date the guard — they are
pre-fix leftovers, not new ones. **Attribution caveat (Mashūra):** most
of the listed `/tmp/wakwa-*` names carry 7-character suffixes
(`1715099`, `204473` is 6, `2563509`, `3511122`, `4221719`, `4314205`,
`4511419`, `5313056` are 7); the current script generates 6 (`-6
alnum`) and its guard matches exactly 6. A 7-char id pushes the longest
socket path by one byte (107 → 108), which trips the `/tmp` fallback
and orphans the `wakwa` dir — a second way these could have been
orphaned. Block 3 therefore first establishes which script revision
produced them (their names and mtimes) and whether the fallback can
still fire from them, before deleting. Protocol: list with owner,
mtime and top-level contents; delete only entries owned by valon that
are empty `/tmp/wakwa-*` dirs or Go `t.TempDir` dirs (recognisable by
the `Test*` prefix — matched against the repo's actual test names via
`go test -list`, not the prefix alone — and contents) that can be
attributed to a Wakil test run. Anything unattributable stays and is
reported with its reason. `chmod -R u+w` before `rm -rf`.

**Release notes + CHANGELOG (Block 4, verified).**
Current CHANGELOG has `## [Unreleased]` (line 8) above `## [0.8.13] -
2026-11-27` (line 29). `scripts/release_notes.sh` (the host_verify
check `release-notes`, `host_verify.sh:277-293`) prints
`grep -E "^## \[" CHANGELOG.md | head -1` and fails when the second
heading has no section. The 0.8.12 pattern (CHANGELOG at `v0.8.12`):
`## [Unreleased]` stayed empty above the dated previous section, and
the version heading was added at release time after the Unreleased
heading, above the prior release. The 0.8.13 shape
(`git show dc4a830 --stat`): the release commit touched `CHANGELOG.md`
(+17) and `docs/configuration.md` (1 line, the config description of
the hisn floor) — the version bump and doc update were one release
commit, not a sweep.
`internal/buildinfo/buildinfo.go:15` has `Version = "dev"`; the version
is injected via `-X github.com/treeol/wakil/internal/buildinfo.Version=...`
at build time (`:10`). There is no tracked version-string site to bump
(grep for `"0.8.` and `0.8.13` over the tree returns only two comments:
`detached_start.go:6`, `config.go:1481`). The "version bump" is
therefore a no-op in this repo: the release commit adds the
`## [0.8.14] - <today>` heading and its entry, and the built binary
carries the version via ldflags. `config.example.json` carries no
version string and `internal/config/config.go:1481` documents the
0.8.13 background path as the fallback knob text. The 0.8.14
CHANGELOG entry must cover: background processes through hisn
`exec --detach` and `journal --wait --kind exec/exit` (config
`sandbox.hisn.hisn_detached_exec`, default on — verified at
`internal/config/config.go:1486-1491`
`HisnDetachedExec()` returns `true` when nil); the fixes (wait
matching the exec/exit record via `data.exec_id` bind; journal
workspace from session.json — verified at
`internal/sandbox/hisn/detached.go:386-417`, no cwd fallback; kvr
socket short names and the length check; `XDG_STATE_HOME` through the
scrubbed env — verified at `internal/sandbox/hisn/cmd.go:28-32`
allow-listed env); and the hisn minimum. **The minimum wording needs
care (Mashūra):** `MinHisnVersion` is `0.6.7` (`internal/sandbox/backend.go:27`,
aliased at `internal/config/config.go:1408`), bumping it in 0.8.13 —
so "unchanged, 0.6.7" is right for the minimum. Wait: an older
section of this document (§2.3-era) still says `MinHisnVersion` is
`0.6.1` — that is stale pre-0.8.13 text. The entry says the detached
path needs hisn ≥ 0.6.7 capabilities, the overall minimum stays 0.6.7,
and an older hisn takes the legacy `setsid/nohup` path because the
capability gate refuses it (or returns to the legacy path under the
fallback knob) — it does **not** say the build requires 0.6.7 in any
other sense. The `changelog-heading` check (`host_verify.sh:295-303`)
requires `grep -q "\[Unreleased\]"` to stay present, and the
`release-notes` check requires `scripts/release_notes.sh <newest>` to
print a `#` heading — both must pass.

### 12.2 Touched paths

- `docs/plans/detached-exec.md` (this section, §12).
- `internal/sandbox/hisn/integration_test.go` (Block 1: delete `fmtSscan`).
- `scripts/remote_test.sh` + `scripts/remote_test_selftest.sh` (Block 2:
  real `report_sessions`, failure-path coverage, and a 3-branch
  self-test).
- `CHANGELOG.md` (Block 4: version heading + entry; the version-string
  bump is a no-op — the version is ldflags-injected per
  `internal/buildinfo/buildinfo.go:10`).
- No other code: the feature, hisn floor (0.6.7),
  `HisnDetachedExec()` default (on), and config are unchanged in this
  section.

### 12.3 Blocks with their tests

| Block | What | Failing test first | Fix | Remote re-run |
|---|---|---|---|---|
| 1 — fmtSscan | Delete `fmtSscan` (`integration_test.go:2124-2134`) — just the function, nothing else. | `golangci-lint run` and `scripts/check_deadcode.sh` (both FAIL before, on `unused` / unreachable `fmtSscan`) | Delete the function; do not allow-list | both clean locally |
| 2 — report_sessions | Rewrite `list_sessions_now` (JSON parse, not grep-space) and `report_sessions`: snapshot `before_live`/`after_live` (live/running ids + their `dir` per `session.go:35-39`), stop only ids in `new_live` whose `dir` is under `$RUN_HISN_RUNTIME`, re-list with a bounded poll, FAIL the run only when a still-live id is in `new_live`. Move the call onto the EXIT trap so it runs on the failure path too; drop `2>/dev/null \|\| true` so a failed listing/parse is a hard failure. Add the 3-branch check to `remote_test_selftest.sh` (pre-existing left alone; run-started stopped by exact id; survivor fails the run) — stub half local against a fake `hisn`, real half once on the testbed. | stub-hisn self-test (the 3 branches) + one testbed real-session run | `scripts/remote_test.sh` (+ selftest) | self-test green (all 3 branches) + the testbed run reports/stops correctly |
| 3 — Testbed leftovers | First attribute: list `/tmp/wakwa-*` (6- vs 7-char suffixes, mtime, contents — which script revision made them) and `/tmp/Test*` (names matched against `go test -list`, not the prefix alone). Then delete only valon-owned empty `/tmp/wakwa-*` or Go `t.TempDir` dirs attributable to a Wakil run (`chmod -R u+w` first). Anything unattributable stays and is reported with its reason. | — (disk hygiene, not code) | — | `ls` after: deleted list + kept list with reasons |
| 4 — Release notes | CHANGELOG entry for 0.8.14 in the existing format (the five topics in §12.1): add `## [0.8.14] - <today>` above `## [0.8.13]` and its entry; the version-string bump is a no-op (ldflags). | `scripts/release_notes.sh 0.8.14` and the `changelog-heading` check must pass | `CHANGELOG.md` | both checks pass |
| 5 — Gates at the final HEAD | In sequence, never concurrent: testbed `capture`, `hisn-it 'TestIntegration'` (all), `go-test '-p 2 ./...'` (quoted — `do_go_test` passes only `$1`, so unquoted flags are silently dropped), `-race` on `internal/sandbox/hisn`/`internal/agent`, the tagged browser run (`-v`, zero SKIP required, binary path recorded); rubin `scripts/host_verify.sh v0.8.13` (whole script, summary pasted verbatim) and `go test ./... -p 2`. Any commit invalidates the earlier gates. Known-flaky: at most one rerun each, reported. | — (verification block) | — | all gates green at one HEAD |
| 6 — CI and release | Push `work/0.8.14`. Open a draft PR to master (`gh pr create --draft --base master --head work/0.8.14`) with the release notes as the body. Wait for CI on the PR head — every job green (known-flaky jobs: at most one rerun). If green: mark ready, then **do not** merge via the PR button (no GitHub method reproduces the 0.8.13 FF of the same signed SHAs); fast-forward push the branch to master (`git push origin <gated-sha>:refs/heads/master`, no force — the server rejects a non-FF), verify the PR shows as merged/closed and `origin/master == <gated-sha>`, wait for push-to-master CI green, then create a signed annotated tag `v0.8.14` (message "Wakil v0.8.14") on that master commit, verify with `git tag -v v0.8.14`, and push the tag. Assert gated HEAD == PR head == `origin/master` before tagging. Watch the release workflow (only fires on `v*` tags) until artifacts and checksums publish. If any step fails → stop at that step, no tag, no partial release; if the release workflow fails after the tag is pushed, rerun it — never move the tag. | — (release block) | — | CI green on PR head and on master; tag pushed and verified; release published |

### 12.4 Open risks

1. **Local master divergence (verified, structural).** Local `master`
   carries one commit (`72248bb`, the 0.8.13 Block 3-4 results doc)
   that `work/0.8.14` does not have, and it exists only locally —
   `origin/master` is `bccb12f` (freshly fetched; `git branch -r
   --contains 72248bb` is empty). A FF push of `work/0.8.14` to
   `origin/master` is therefore possible (0 master-only commits by
   `git rev-list --left-right --count origin/master...work/0.8.14`),
   but it would orphan local `72248bb` unless that commit is brought
   into the branch first. The decision is gating and must be taken
   **before** Block 5 (bringing `72248bb` into `work/0.8.14` creates a
   new HEAD, which invalidates every gate): either the results commit
   is merged into the branch before the gates (new HEAD, re-run all
   gates), or it is left behind and master FF-pushes without it
   (the commit stays on local `master` only, recorded as such).
2. **CI triggers.** `.github/workflows/ci.yml` triggers only on push to
   `master`, pull_request to `master`, and weekly schedule — the PR
   head is the only place CI can run for this branch, and the master
   push run is a second full set. `release.yml` fires only on `v*`
   tags, so nothing releases before the tag. `master` has no branch
   protection (`gh api .../branches/master/protection` → 404 "Branch
   not protected"), so a direct FF push is allowed.
3. **fmtSscan has no remaining caller.** Deleting it is safe; if a
   caller is found (it should not be), the fix is a real caller, not the
   allow-list.
4. **report_sessions stops sessions by exact id only.** It never runs
   `hisn ls --prune` (forbidden) and never stops a session the run did
   not start; a pre-existing live session stays and is reported as
   pre-existing, not stopped.
5. **The kvr 1-byte margin.** The longest kvr socket is 107/107 bytes —
   a single byte of headroom under the 108 limit. A longer generated
   path in 0.8.15 breaks this; the plan discloses it as an open point
   and does not widen the margin in this section.

