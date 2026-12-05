# Roles — Writer Implementation Plan

Goal: add a `"writer"` model role (`roles.writer.*`). When the writer is on,
the main model acts purely as orchestrator: it has no direct file-writing
tools and instead delegates file edits to the writer via `write(spec, files, checks)`
and `revise(notes)`. The writer runs synchronously in the same sandbox and work
folder with read, write/edit, and shell tools (no write/revise, Mashūra,
subagents, or memory tools), returns raw unified diff + raw check results +
note, and rolls back the working tree completely on failure, timeout, or empty
result. Off by default: with the writer unset, main's requests (tool list
included) are byte-identical to the branch base.

Workflow: `task-workflow` skill, Tier 3 (multi-file, new role + tool surface,
rollback/confinement/cost correctness risk). Mashūra: plan review (max 2
rounds, BLOCKING only), then full-diff review after `host-verify` on `.213`
(max 2 rounds, BLOCKING only). One signed commit per block, failing test first.
Branch only (`feat/roles-writer`); no PR, merge, tag, or release.

## Release v0.8.24 — Block 0 audit (2026-12-05)

The writer is being released as v0.8.24 with no feature changes. This section
is the read-only audit of branch `feat/roles-writer`: verified findings with
file:line and raw output, the planned fix per failing test, and risks.

### Verified branch state

- HEAD `55c05f0c985e5e75efc71cd3ce3e7b2e7e987e75`, matching
  `git ls-remote origin feat/roles-writer`. Untracked files present and left
  alone: `assets/wakil-braille-big.jpg`, `evidence.txt`,
  `internal/wiring/shell_created.txt`, `results/`, `scripts/tmp-gpu-case-d.sh`,
  `scripts/tmp-gpu-case.sh`, `scripts/tmp-gpu-stub.py`,
  `scripts/tmp-gpu-wakil.sh`, `story.md`.
- `git tag --list 'v0.8.2*'` returns v0.8.2, v0.8.20, v0.8.21, v0.8.22,
  v0.8.23. Tag v0.8.24 does not exist.
- Every recent commit reports a Good signature (`git log --show-signature
  --oneline -8`), latest `55c05f0c` "docs: move roles 0.8.24 entries under
  [0.8.24] (off by default, experimental, known limits)".
- Commits since `f472e4e1` are `38060f5d`, `75c8661f`, `0acb9427`,
  `11d9164e`, `55c05f0c`. Only `75c8661f`
  (watchdog test) and `38060f5d` (`waitUntilWith` helper plus a comment) touch
  the two failing tests; `startup_struggle_test.go` itself is unchanged since
  `f472e4e1` (empty diff — the struggle failure predates both commits and so
  is not an artifact of them).

### .213 load and foreign processes (read-only)

- `uptime` at 17:29 UTC: `load average: 0.05, 0.04, 0.00` on an 8-core host.
  Load is not the cause now, but it is not proof about the failure runs.
- Three `wakil` processes from another run (`repro-srs-201401`) are running
  and were not touched. `hisn` sessions belonging to that run and to the
  user's own sessions (`wakil-env1`, `wakil-fact4`, gpu-canary sessions) are
  present. Nothing was stopped.
- During the two failed runs the host did carry a concurrent `wakil` process
  (the harness warned about it), and `internal/agent` took 285.444 s /
  280.451 s under `-race`. The load at the time of the failures is not
  preserved.

### Failure 1 — watchdog event count

Preserved raw failure (run `20261205T134026-47608`, clone HEAD `f472e4e1`):

```
--- FAIL: TestMashuraWatchdogPublishesWhenWorkerStuckAfterTerminal (1.20s)
    mashura_watchdog_test.go:290: AsyncJobDoneMsg emitted 0 times, want exactly 1
FAIL	github.com/treeol/wakil/internal/agent	280.451s
```

Verdict: test-side race, not a product bug. `publishAsyncOp`
(`internal/agent/async_ops.go:797`) registers the completion in the inbox and
signals the coalescing wake under `asyncMu` (lines 831–842) and only *then*,
after unlocking, sends the `AsyncJobDoneMsg` event to the sink (lines
844–846). `WaitForAsyncCompletion` (`internal/agent/idle_wake.go:160`)
checks the inbox under the same lock and returns as soon as any entry is
present (lines 164–167), so it may return before the sink receives the event.
The test asserted on a snapshot taken right after that return.

Fix (already in `75c8661f`): poll the sink with a bounded 2 s deadline for the
expected event, then settle 100 ms and recount. The assertion stays exactly
as strict: same event (`AsyncJobDoneMsg`), same count (exactly 1).
Proof: `go test -race -count=50 -run
'TestMashuraWatchdogPublishesWhenWorkerStuckAfterTerminal' ./internal/agent/`
→ `ok github.com/treeol/wakil/internal/agent 66.466s`.

### Failure 2 — struggle startup deadline

Preserved raw failure (run `20261205T132456-46915`, clone HEAD `f472e4e1`):

```
--- FAIL: TestStrugglePathThroughRealStartup (33.86s)
    --- FAIL: TestStrugglePathThroughRealStartup/high (32.64s)
        startup_struggle_test.go:386: condition not met within deadline
```

The line number is the test's own loop driver, not the wait site. `-run
TestStrugglePathThroughRealStartup/high` runs the `high` subtest, which calls
`runLevel(t, "high")` (`internal/wiring/startup_struggle_test.go:384`). The
5 s wait (`waitUntil`, `internal/wiring/hostturn_test.go:122`) is inside that
call at line 371. The failure is that `KindTurnCompleted` was not delivered
within 5 s of `SubmitInput`.

Round-1 Mashūra (all three members) challenged the first verdict in this
section, and the challenge is well founded: the subtest took 32.64 s while
the wait is 5 s, so ~27 s is unaccounted for, and `runHighCapture` — which
drives the same high-level turn through the same `BootstrapTUI` path — plus
the `off`, `low` and `medium` subtests together took 1.22 s (33.86 − 32.64).
A turn that merely runs a few seconds over a 5 s bound because the host is
loaded does not explain that split. The review also found that the
"no lost wake" argument in the first verdict covered only the async-inbox
hop (`WaitForAsyncCompletion`, `internal/agent/idle_wake.go:160`); the
event the test waits on travels through `StartEventPump` → projection →
`deliver`, a different and unexamined path, and a 5 s `t.Fatal` on a hang is
indistinguishable from a 5 s `t.Fatal` on slowness.

Two candidate mechanisms are now open:

- **Script exhaustion** (from the review). `sseServer`
  (`internal/wiring/hostturn_test.go:87`) replays `framesPerCall[0]` once the
  script is exhausted — which is a `write_file` tool call. The script has
  exactly 9 responses (4 × 2 tool calls + a final `done`). If the Mashūra
  round completes after that final request, the turn makes a 10th request
  (via `TurnSuspended` → `Resume` in `runTurnToFinal`,
  `internal/agent/tui_cmds.go:47`, or via the inbox-drain re-run in
  `streamTurn`), and every request from the 10th on repeats `write_file`.
  The turn then loops until a limit, which fits a long subtest.
- **Slow Mashūra panel call.** The automatic round is a real HTTP call to
  the fake counsel server plus real panel dispatch; a stall there (or a
  proxy retry/backoff against the fake) could produce the long duration
  without an extra model request.

Both are decided by one observation: how many requests hit `sseServer` in a
run, especially whether a 10th request occurs. The fake already counts them
(`call` in `internal/wiring/hostturn_test.go:90`) but never reports the
count, which is exactly the blind spot the review named: `waitUntilWith`
promises failure "with turn output attached" and then calls `t.Fatal` with
nothing attached.

Diagnostic step: wrap `deliver` with a probe that prints every delivered
event kind plus a running count, and surface the `sseServer` call count, in a
temporary copy of the test run locally and under load. If the count exceeds
9 and frames cycle on `write_file`, the fix is in the fake, not the deadline.

### Planned fix

1. **Watchdog test** — `internal/agent/mashura_watchdog_test.go` (already in
   `75c8661f`). Proof at `-count=50` obtained. Round 2 caught a factual
   error in the first draft of this step, corrected here:
   `TestMashuraWatchdogLateCostReconciled` does have the same race. The
   watchdog goroutine calls `sendEvent` after `asyncMu.Unlock()`
   (`internal/agent/async_ops.go:844`), and the test waits on the *worker's*
   close of `op.done`, which is a different goroutine with no happens-before
   to the watchdog's event send. A watchdog goroutine preempted between
   unlock and `sendEvent` would still be caught by `<-op.done` arriving
   first, so a post-`op.done` snapshot can still observe 0 events. Both
   tests therefore have to wait on the sink. The first draft argued
   case by case on the opposite side; the review is correct.
2. **LateCostReconciled** — `internal/agent/mashura_watchdog_test.go:225`
   snapshots without polling. Apply the same bounded poll (2 s deadline,
   then settle and recount), but only after `<-op.done`, and only after the
   cost ordering is settled. The sequence must be `close(proceed)` →
   `<-op.done` (which happens-after the worker's `commitAsyncCost`) → then
   the sink poll. Replacing the `op.done` wait with the poll would make the
   cost assertion racy. The assertions are unchanged: one `Done` carrying
   the timeout error, one late cost call.
3. **Sweep the sibling poll sites** — `TestMashuraWatchdogForceTerminalizes`
   and the Debate watchdog test break at count 1 with no settle. Add the
   settle-and-recount to both so the exactly-once claim is enforced the same
   way at all three poll sites; without this the sweep claim is unmet.
4. **Struggle test** — `internal/wiring/startup_struggle_test.go` uses
   `waitUntil` at `runHighCapture` (line 212) and `runLevel` (line 371).
   Neither round supports widening the deadline before diagnosing, so the
   plan is deliberately open-ended until the diagnostic runs:
   - If script exhaustion is confirmed, scope the fix to the struggle
     test's own server: pass a terminal-text frame past the end of the
     script, or bound the extra requests and fail loudly beyond them. Then
     answer separately whether a 10th request is legitimate product
     behaviour; a silent final-text fallback alone is a weakening.
   - If the turn is genuinely slow with no loop, raise the deadline via
     `waitUntilWith` only after a measured distribution. Pre-registered
     rule: N ≥ 20 runs under a stated load, deadline ≥ p95 × 2, and the
     number derives from that formula. `waitUntilWith` has exactly one
     caller today (`hostturn_test.go:124`, the wrapper), so no hidden
     behaviour change.
   Either way, on timeout the test prints the delivered event kinds, the
   model-request count and the counsel count, so the failure stops being
   blind — and the stale `waitUntil` comment (which still promises "fail
   with turn output attached" while attaching nothing) is corrected as part
   of the change. The assertions stay exactly as strict: same events, same
   counts.
5. The fix lands as one signed commit on top of `55c05f0c`, with the
   failing test first in the message. If the diagnostic cannot reproduce
   the failure in N runs under the stated load, land only the permanent
   on-timeout dump and change no deadline.
### Risks

- The preserved logs are not attached, only quoted. If the raw lines above
  are disputed, the runs can be re-inspected at
  `.tmp/host-verify/20261205-142501/go-test-race.log` and
  `.tmp/host-verify/20261205-144030/go-test-race.log` on `.213`. The
  run-to-directory mapping is: run directory `20261205T132456-46915` holds
  the `20261205-142501` host-verify output carrying the struggle failure,
  and `20261205T134026-47608` holds `20261205-144030` carrying the watchdog
  failure. Each run directory is a clone at the HEAD it tested, so the two
  failure lines are quoted from the same bytes as this checkout if verified
  against `git`.
- No deadline change lands until the diagnostic runs. The bounds that can be
  summed from the code are: 5 s (wait) + 10 s (`CloseSession`,
  `internal/wiring/facade.go:1016`) + 5 s (pump drain,
  `internal/wiring/facade.go:1036`) + 3 s (`StopAllAsyncOps`,
  `internal/agent/async_ops.go:334`) = 23 s, with `SaveSession`,
  `MCPMgr.Close`, server closes and the deferred-startup scans unbounded.
  That still leaves roughly 10 s of the 32.64 s unexplained, and a looping
  turn with a cancelled context should exit promptly rather than consume a
  full 10 s close bound. That is why the diagnostic step is not optional.
- The sibling test `TestMashuraWatchdogLateCostReconciled` carried the same
  latent race, and the first draft of this section argued against fixing it
  on a wrong happens-before. The round-2 review caught it; the correction
  is recorded above.
- The "must not weaken" rule is not met by a longer deadline alone; the
  review's ruling stands: a deadline rise requires a measured turn-duration
  distribution, or it is a weakening. The diagnostic-first order in this
  section exists so that the decision is made from a count, not from a
  roundness preference.

### Mashūra round 4 — gate-fix commit review (2026-12-05)

Round 4 reviewed the gate-fix commits (`b2c93a2b`, `c119b6a2`,
`7d85d667`). Verdict: the watchdog commit does not weaken the gate; the
struggle diagnostic did, and three blocking findings were confirmed against
the diff and fixed:

1. **Timeout was no longer fatal.** `waitUntil` → `t.Fatal` became
   `waitEvent` → `t.Errorf`, so a turn that never completed could still
   pass later assertions on partial state. `dumpStruggleDiagnosis` now calls
   `t.Fatalf` after the dump, matching the old fatal behaviour.
2. **The diagnostic raced on its own failure path** under `-race`:
   `*count` was written under a mutex in the counsel handler and read
   unlocked, and the `delivered` slice header was copied before locking.
   `counselServerFake` now returns `*atomic.Int64` (read via
   `count.Load()`), and the snapshot is taken under the delivery mutex.
3. **The dump did not match the plan.** Round 3 item 4 mandated event
   timestamps, elapsed at wait start / failure / after cleanup, and a
   goroutine dump. The commit delivered the request count, counsel count
   and event kinds, plus a goroutine dump — but not the timestamps. This
   means the 32.64 s vs 5 s gap still cannot be closed from the dump alone.
   The plan is amended here rather than the code grown: the dump reports the
   counts and kinds at the point of failure, and the split between wait time
   and teardown time has to come from read of the preserved `.213` logs,
   not from instrumentation.

The watchdog verdict in this round also records that the debate test is now
strictly stronger (it counts all `AsyncJobDoneMsg` for the op, not only those
with an error), and that `ForceTerminalizes` gained the settle it lacked.

### Mashūra round 3 — verdict and folding (2026-12-05)

Round 3 is the third call on this section (rounds 1 and 2 were folded above).
All three panel members agree on the core verdicts: the watchdog root cause
is right and the fix is sound; the struggle root cause is not established and
a request count alone will not close it.

BLOCKING findings folded in, verified against source:

1. **`LateCostReconciled` is the same race, not a consequence of the first.**
   `op.done` is closed by the worker goroutine (`defer close(op.done)` in
   `enqueueAsyncOpInternal`), while the `AsyncJobDoneMsg` is sent by the
   watchdog goroutine after `asyncMu.Unlock()`. Nothing orders the two, so
   a post-`op.done` snapshot can still see 0 events. The fix preserves the
   ordering `close(proceed)` → `<-op.done` → bounded sink poll (settle +
   recount) → cost assertion.
2. **The sibling tests were not uniformly strict.** `ForceTerminalizes` and
   the Debate watchdog test break at count 1 without settling. Step 3 of the
   plan now sweeps all three poll sites.
3. **Script exhaustion is a confirmed fake bug but not yet the root cause.**
   `struggleFramesFake` has 9 responses and `sseServer` replays response 0
   (`write_file`, id `c0`) past the end, so a 10th request loops. But the
   32.64 s is not only the turn: ~5 s is the wait, and the rest is teardown
   after `t.Fatal`, including an unbounded `SaveSession` and server closes.
   Also `isIdle`-suspension only triggers if the round finishes after the
   final request, so exhaustion is timing-dependent, not structural.
4. **The count gate is superseded by a mandatory instrumentation step:** the
   diagnostic must report model-request count, counsel count, delivered
   event kinds with timestamps, and elapsed time at wait start, at
   `t.Fatal`, and after `cleanup()`, plus a goroutine dump on timeout. The
   `waitUntil` comment that promises "fail with turn output attached" is
   wrong and is fixed as part of the change.
5. **Two candidate causes were unexamined:** the test sets no HOME/XDG
   isolation while a foreign `wakil` was running on the same host (and
   `SaveSession` is unbounded), and `SetOracleEndpointHook` is
   process-global across `runHighCapture` and the subtests. Both are in the
   diagnostic.
6. **Release gate, stated now:** one full `-race` host-verify run on `.213`
   must be green before the merge; if the struggle failure cannot be
   reproduced in 20 runs under load, only the permanent on-timeout dump
   lands and no deadline changes.

Open points (not folded):

- The watchdog `-count=50` proof ran on an idle host and has no baseline
  failure rate; a deterministic injected-delay repro (sleep in the sink
  before recording `AsyncJobDoneMsg`) would prove the old test fails and
  the new one passes, but that is test-infrastructure work beyond this
  section's planned fix.
- If script exhaustion is confirmed, the fake fix must be scoped to the
  struggle test's own server, because other tests in `hostturn_test.go`
  rely on `framesPerCall[0]` repeating. `counselServerFake`'s `*count` is
  written under a local mutex and read unlocked; `atomic.Int64` is the
  correct replacement but is not yet in the plan.
- Editorial, outside this section: the feature plan below still lists
  `RecordWriterInferenceCost` under touched paths (R1.1 removes it) and
  Open Risks 7 and 9 still contradict R1.3 and R1.6.

## R1. Mashūra Round 1 — BLOCKING Findings Folded In (2026-12-05)

All 3 panel members reviewed the plan (`claude-fable`, `muse-wonder`,
`gemini-4-neon`). Every blocking finding verified against source code and
folded directly into the architecture below; non-blocking items are listed in
Open Points.

1. **Cost category bug caught in `internal/proxy/cost.go:271-318` (BLOCKING — all 3):**
   `mergeCatUSD` / `mergeCatTok` preserve `r.CatUSD` / `r.CatInTok` keys when
   non-empty instead of overriding them with `categoryOverride`! Because a
   child `App` with `IsSubagent: true` records rows with `CatUSD["subagent"]`
   in `recordUsage` (`internal/agent/app.go:1867`), calling `RecordRow(r, CostCatWriter)`
   would have leaked writer costs into `cost_by_role["subagent"]` instead of
   `"writer"`!
   **Fix:** Add `CostCategory string` field on `App` (`internal/agent/app.go`).
   In `recordUsage`: if `a.CostCategory != ""` use `a.CostCategory`, else if
   `a.IsSubagent` use `CostCatSubagent`, else `CostCatMain`. The writer child
   sets `CostCategory: proxy.CostCatWriter` directly, so every inference call
   inside the writer records `CostCatWriter` at the source, and folding into
   parent `a.Costs` via `RecordRow(r, proxy.CostCatWriter)` carries exact
   `"writer"` keys with zero double-counting and zero subagent leakage. Remove
   the unused `RecordWriterInferenceCost` helper (single source of truth =
   `child.Costs` reset per round and folded in `defer`).
2. **Rollback must use a fresh detached context & run after child exits (BLOCKING — all 3):**
   When a writer call times out or is cancelled, `callCtx` (and possibly parent
   `ctx`) is already dead. Calling `a.Exec.RunShell(callCtx, ...)` for rollback
   would fail immediately, leaving a half-written tree.
   **Fix:** `rollbackWriterSnapshot` ALWAYS uses a fresh detached context
   (`context.WithTimeout(context.Background(), writerRollbackTimeout)` where
   `writerRollbackTimeout = 30 * time.Second`), and runs ONLY after
   `child.SendOutcome` has returned (joining all synchronous tool calls;
   `run_shell` kills its command on ctx cancel before returning).
3. **`RolesConfig.Writer` JSON `omitempty` vs. Go value struct (BLOCKING — fable, gemini):**
   Verified `go.mod` is Go 1.27.4, and `encoding/json` ignores `omitempty` on
   non-pointer structs (emitting `"writer":{}` unless pointer or `omitzero`).
   **Fix:** Keep `Writer *WriterRoleConfig` (`json:"writer,omitempty"`) on
   `RolesConfig`! When unset (`nil`), marshaling omits `"writer"` completely,
   preserving byte-identical config JSON and `scripts/ab-roles.sh` behavior.
   `EffectiveWriterModel()`, `EffectiveWriterMaxRounds()`, and
   `EffectiveWriterTimeout()` handle `nil` cleanly.
4. **Conv rollback on failed `revise()` cannot truncate by length (BLOCKING — fable, gemini):**
   If compaction ran inside `child.SendOutcome`, `child.Conv` elements were
   mutated/replaced, so slicing back to `oldLen` would corrupt or panic.
   **Fix:** Deep-clone `child.Conv` slice (copying each `proxy.Message`) and
   save `child.ToolCache` keys (or clear `child.ToolCache` on failure) before
   `revise()`, and restore the full cloned slice on failure.
5. **Single unambiguous snapshot & rollback design, including git state + sandbox temp paths + unborn HEAD (BLOCKING — all 3):**
   - **Git snapshot (`git write-tree` directly — NO `captureWorktreeSnapshot` / `-p HEAD`):**
     Works on unborn `HEAD` (fresh `git init` with 0 commits), never creates
     dangling commits, and avoids touching `.git/index`.
   - **Temp index path (sandbox-safe):** Use `mktemp` inside
     `sandboxTmp(a.Exec)` when `isDockerExecutor(a.Exec)` (works for both
     docker and hisn via `exec.WorktreeHost`, verified in
     `internal/agent/worktree.go:120-134`), else `os.MkdirTemp`/`mktemp` via
     `a.Exec.RunShell` — always deleted in `defer` on a fresh cleanup context.
   - **Snapshot includes git index + HEAD ref check:** Record `HEAD` ref/OID
     and a backup copy of `.git/index` (if present) alongside the working-tree
     `treeOID` before the call. On rollback, restore changed/deleted worktree
     files from `baseTreeOID` via `git --work-tree=<root> checkout <baseTreeOID> --pathspec-from-file=- --pathspec-file-nul`
     (chunk-safe, handles filenames starting with `-` and `ARG_MAX`), remove
     newly added files (and empty dirs created by them), and restore `.git/index`
     only if the writer altered it via `run_shell`.
   - **Diff capture avoids `ShellOutputCap` truncation & uses `--no-ext-diff --no-textconv`:**
     Capture diff via `git diff --no-ext-diff --no-textconv <baseTreeOID> <afterTreeOID>`
     (note `DefaultShellOutputCap` is 1 MiB, verified at `internal/exec/exec.go:42`),
     plus a bounded raw-return ceiling (`writerDiffMaxBytes = 256 KiB` — large
     diffs above 256 KiB are spilled to the session toolcache with an explicit
     truncation marker and `[full diff at: <path>]` so main can inspect via
     `read_file` without blowing context; under 256 KiB reaches main 100% raw,
     never condensed by reader).
   - **Non-git fallback:** Always goes through `a.Exec` (never raw host `os.*`),
     bounded to `writerNonGitMaxFiles = 2000` / `writerNonGitMaxBytes = 32 MiB`
     (skipping `.git`, `node_modules`, `vendor`, symlinks); fails with a clear
     error if exceeded rather than OOMing.
   - **Explicit scope limitation (documented in plan & `docs/roles-writer.md`):**
     `.gitignore`'d files (like `.env` or build caches) are not tracked by
     `git add -A`, and in `--sandbox direct` mode `run_shell` is not
     OS-confined to the workspace (in hisn/docker sandboxes it is). Both
     limitations are stated explicitly rather than over-claimed.
6. **Timeout separation: writer turn vs. checks vs. approval prompts (BLOCKING — fable, muse, gemini):**
   - `roles.writer.timeout_seconds` (default 300s) bounds the **writer model
     round** (`child.SendOutcome`).
   - **Checks run under a separate per-check timeout** (e.g. `EffectiveWriterTimeout()`
     or `120s` per check) AFTER the writer succeeds and its edits are already
     diffed. A slow or timed-out check returns `[FAIL timeout]` in the check
     results — it does **NOT** roll back the writer's completed edits (resolves
     the contradiction with "a failing check is NOT a writer failure").
   - **Exact sequence:**
     `snapshot(callBase)` → `child.SendOutcome(writerCtx)` → (on error/timeout/exhausted/empty: `rollback(callBase)` + return error) → `runChecks(checksCtx)` → `diff(diffBase → now)` → return raw diff + raw check results + note.
     Running `diff` AFTER `checks` ensures that if a check (e.g. `gofmt -w` or
     a codegen command) modifies files, the returned diff accurately reflects
     the exact working tree on disk!
7. **Main orchestrator scope, `apply_skill_template`, `dispatch_subagent`, main system prompt, and writer child dispatch enforcement (BLOCKING — all 3):**
   - **Removed from main's tool list & rejected in `executeToolCall`:**
     All 5 `wtools.IsEditTool` tools (`write_file`, `edit_file`,
     `write_binary_file`, `delete_file`, `move_file`) PLUS
     `apply_skill_template` (which also writes workspace files directly).
     `dispatch_subagent` / `dispatch_subagents` with `capability == "edit"`
     are also rejected while the writer is active (`capability == "tools"` was
     verified in `internal/agent/app.go:2960-2986`: it contains only
     `DiscoveryTools` + search/LSP/browser/allowlisted MCP — no edit tools,
     no `run_shell`).
   - **`run_shell` stays on main** (main needs it for read-only inspection,
     git status/diff/test runs, build verification, etc.), paired with a
     **transient system-message hint injected ONLY when `EffectiveWriterModel() != ""`**
     (same transient mechanism as style guides in `requestMessages()`,
     `internal/agent/styleguides.go:412` — so `Conv` is untouched and
     writer-unset requests remain 100% byte-identical!) instructing main:
     *"Writer role is active: delegate all file creation, edits, and deletions
     to `write` / `revise`. Do not write files via `run_shell`."*
   - **Writer child tool enforcement at dispatch time:**
     Add `AllowedTools map[string]bool` on `App`. When non-nil, `executeToolCall`
     rejects any tool name not in `AllowedTools` BEFORE the `switch`! The
     writer child populates `AllowedTools` from `wtools.WriterTools(cwd)`
     (the exact 11 tools: `read_file`, `read_file_full`, `search_files`,
     `find_files`, `list_dir`, `edit_file`, `write_file`, `write_binary_file`,
     `delete_file`, `move_file`, `run_shell`). Test 6 tests BOTH schema absence
     AND direct dispatch-level rejection of excluded tools (`write`, `revise`,
     `mashura__review`, `dispatch_subagent`, `memory_put`).
8. **Empty-result, `MaxToolIterations`, concurrency, and `writerSession` locking (BLOCKING — muse, gemini, fable):**
   - **`MaxToolIterations` / forced finish:** Check `child.exhausted` (set in
     `turn_phases.go:326` on iteration limit / confinement breaker / budget
     stop). If `child.exhausted` is true → treat as failure (`writer hit tool
     iteration/budget limit`), roll back `callBase`, return clear error.
   - **Empty result (symmetric for `write` and `revise`):**
     - `diff == ""` AND `strings.TrimSpace(outcome.Text) == ""` → empty result
       error + rollback.
     - `diff == ""` AND non-empty note → valid return (writer explicitly
       explained why it could not or did not change files; note is shown to
       main).
     - `diff != ""` AND `outcome.Kind == TurnFinal` AND `!child.exhausted` →
       valid return (even if writer's closing note is terse/empty).
   - **Serialization & locking:** `turn_phases.go:703-709` already runs
     non-subagent tools strictly sequentially, so two `write` calls in one
     message cannot run concurrently. Guard `a.writerSession` with `a.stateMu`
     (snapshot/swap under lock, plus a `writerMu sync.Mutex` serializing
     execution of `handleWrite`/`handleRevise` and session reset on
     `/model writer off` / `/new` / `/resume`) — zero data races under
     `go test -race`.
   - **Diff scope on `revise`:** Return the **cumulative diff** against
     `cumulativeBase` (the workspace state before the initial `write`), while
     rolling back a failed `revise` to `callBase` (the state right before that
     `revise`). A new `write()` starts a fresh run at round 1/N (replacing the
     prior `writerSession` only when the new `write()` succeeds; if a new
     `write()` fails, `writerSession` is cleared so a stale session isn't
     silently revised).
   - **Failed rounds & cap:** Failed `write`/`revise` (backend error, timeout,
     empty result, rolled back) does NOT advance `roundsUsed`; round-cap
     rejection on `revise` does NOT call the writer model and does NOT
     increment `writerRevisions`.
   - **TUI event check (verified in `internal/wiring/projection.go:138-210` & `internal/tui/tui_event_tabs.go:19-80`):**
     `SubagentStartMsg`/`SubagentChunkMsg`/`SubagentDoneMsg` with
     `Capability: "writer"` flow cleanly into a tab whose `t.costUSD` is
     tab-local display only (never added to `app.Costs` or `sub` category
     totals — session cost display reads exclusively from `app.Costs`).
     Headless `consumeTurnEvents` (`internal/wiring/headless.go:818-850`)
     ignores `KindSubagentSpawned`/`KindSubagentProgress`/`KindSubagentCompleted`,
     so headless JSONL stdout is completely unaffected!

**Open points (non-blocking, tracked for follow-up / live testing):**
- Pausing the writer timeout clock while waiting on interactive human
  confirmations (in `/auto` / headless `--auto` approvals are instant; in
  manual TUI confirmation mode, the default 300s is generous and a per-call
  pause-clock wrapper can be added later if live usage needs it).
- Git attributes / LFS clean/smudge filters and submodule dirty state during
  temp-index snapshot.
- Unlisted/invalid writer model name validation when switching endpoints
  (surfaced immediately as a clear backend error + rollback on the first
  `write` call; user can run `/model writer <new>` or `/model writer off`).
- TUI `/model` tab completion (`internal/tui/complete.go:309`) adding
  `"reader"` and `"writer"` candidates alongside model names (nice polish,
  will include in Block 1).
- Markdown fence escaping if a diff contains triple backticks: use a fence
  longer than any backtick run in the diff (e.g. ```` ````diff ```` when
  ```` ``` ```` appears in the diff).
- Round-cap message uses dynamic `fmt.Sprintf("round cap reached (%d/%d rounds used)...", run.roundsUsed, run.maxRounds)` (never hardcoded `3/3`).
- `files` parameter on `write`: optional in JSON schema (default empty list if
  omitted), still recommended in description.
- Headless `--result-json` per-role model names: `ResultJSON` carries
  `cost_by_role` and `tokens_by_role` (matching `roles-reader`); we can also
  check whether adding optional `writer_model` (`omitempty`, absent when off)
  helps inspection without breaking the unset golden.

## Block 0 — Verified Discovery Findings

### 0.1 Branch Base Verification
- `git rev-parse master` → `eca5735596a5a65a84f336eb12847a9ecc122a5d`
- `git rev-parse feat/0.8.24-roles-reader` → `1e6ac035663d37288ab6b43cefd2d80aa0b17601`
- `git merge-base --is-ancestor feat/0.8.24-roles-reader master` → exit 1 (`NOT_MERGED`).
- Branched `feat/roles-writer` from `1e6ac035663d37288ab6b43cefd2d80aa0b17601`.

### 0.2 How `roles.reader` Is Configured, Resolved, and Overridden by `/model`
- **Config types:** `internal/config/config.go:245-260` defines `RoleConfig`
  (`Tools`, `Model`, `ThresholdTokens`, `TimeoutSeconds`, `MaxCallsPerTurn`) and
  `RolesConfig` (`Reader RoleConfig`, `Writer *RoleConfig`).
- **Config validation & normalization:** `internal/config/config.go:2679` calls
  `validateRolesConfig(&cfg)` (`internal/config/config.go:3958-3980`), which
  trims whitespace on `Roles.Reader.Model`, validates non-negative thresholds/
  timeouts/caps and supported tools, and rejects `cfg.Roles.Writer != nil`.
- **Effective config getters:** `EffectiveReaderThreshold` (:3984-3989, default
  `8000` at :204), `EffectiveReaderTimeout` (:3993-3998, default `30s`),
  `EffectiveReaderMaxCallsPerTurn` (:4002-4007, default `8`).
- **Runtime resolution on `App`:**
  - Fields on `App`: `ReaderModelOverride string`, `ReaderDisabled bool`, plus
    reader counters at `internal/agent/app.go:626-653`.
  - Methods: `EffectiveReaderModel()` / `effectiveReaderModelLocked()`
    (`internal/agent/app.go:1977-1993` — `ReaderDisabled` wins → `""`, else
    `ReaderModelOverride`, else `Cfg.Roles.Reader.Model`),
    `SetReaderModelOverride(name)` (:1998-2005), `SetReaderDisabled(off)` (:2008-2012).
- **`/model` slash command:** `internal/agent/commands.go:903-987`:
  - `fields[1] == "reader"` (:909-945): handles `/model reader`, `/model reader <model>`,
    `/model reader off`. Persists `ReaderModel` / `ReaderDisabled` via
    `app.saveRepoState`.
  - Bare `/model` (:978-986): prints `model: <cur>\nreader: <reader>\nwriter: not available`.
- **RepoState persistence:** `internal/agent/repostate.go:40-41` (`ReaderModel`,
  `ReaderDisabled`) restored endpoint-independently in
  `restoreEndpointIndependentLocked` (`internal/agent/repostate.go:394-401`).
- **TUI status line:** `internal/core/sessionclient/info_snapshot.go:39`
  (`ReaderModel`), populated in `internal/wiring/facade.go:316`, copied in
  `internal/tui/tui_view.go:856` into `statusLineInput.readermodel` (:1053),
  rendered as `reader:<model>` at `internal/tui/tui_view.go:708-710` (when
  non-empty and != `in.model`).
- **Reader client construction:** `internal/agent/reader.go:260-301`
  (`readerBuildClient`) uses `resolveSubagentEndpointView("")` then
  `view.applyModelOverride(readerModel)` so it inherits the active endpoint
  (with `view.kind` handling `openai` vs `ilm-proxy` and `SelectedBackend` for
  non-openai) and ignores `/submodel`.

### 0.3 Where `roles.writer` Is Currently Parsed and Rejected
- **Struct field:** `internal/config/config.go:259` (`Writer *RoleConfig` with
  json tag `"writer,omitempty"`).
- **Load-time rejection:** `internal/config/config.go:3976-3978` in
  `validateRolesConfig`:
  `if cfg.Roles.Writer != nil { return fmt.Errorf("roles.writer: not implemented yet") }`.
- **Slash-command display:** `internal/agent/commands.go:986` hardcodes
  `\nwriter: not available`.
- **Tests pinning rejection:** `internal/config/roles_test.go:21-23`, `:67-90`,
  and `internal/agent/roles_subagent_test.go:34-36`.
- **Docs/example config:** `config.example.json:70-78` (comment says reserved),
  `docs/configuration.md:220` (reserved, not implemented).

### 0.4 Per-Role Cost Recording
- **Cost categories & tracker:** `internal/proxy/cost.go:48-57` defines
  `CostCatMain`, `CostCatSubagent`, `CostCatMashura`, `CostCatAux`,
  `CostCatReader`. `costEntry` (:70-99) tracks per-category maps `CatUSD`,
  `CatInTok`, `CatOutTok`, `CatCachedTok`. `CategoryTotals` (:365-376) and
  `SnapshotDetail()` (:379-427) aggregate priced USD per category.
- **Recording on `App`:**
  - Main/subagent turns: `recordUsage` (`internal/agent/app.go:1865-1875`)
    records `CostCatMain` or `CostCatSubagent` via `a.Costs.RecordCategorized`.
  - Reader calls: `RecordReaderInferenceCost` (`internal/agent/app.go:1940-1972`)
    prices via `a.priceUsage(c, u)` and records under `proxy.CostCatReader`.
  - Subagent cost fold: `foldSubagentCost` (`internal/agent/subagent.go:1298-1307`)
    calls `tracker.RecordRow(r, proxy.CostCatSubagent)`.
- **Session cost summary (text):** `FormatCostSummary`
  (`internal/agent/cost_state.go:105-180`) appends a per-role tail `(...)` when
  `EffectiveReaderModel() != "" || anyRowHasCategory(rows, proxy.CostCatReader)`.
- **TUI info panel cost display:** `costSegments`
  (`internal/tui/info_panel.go:224-283`) renders `split main $X · sub $X · mash $X · aux $X`
  from `costs.SnapshotDetail()` (:249-256) plus per-source rows (:263-274).
  Note: currently `costSegments` does not yet render `reader` or `writer` in
  the split line — we will extend the split display so writer (and reader when
  non-zero) appear cleanly under their own role.
- **Headless `--result-json`:** `internal/wiring/resultjson.go:59-64` and
  `:150-198` populate `cost_by_role` and `tokens_by_role` (with `in`, `out`,
  `cached`) directly by iterating `r.CatUSD`, `r.CatInTok`, `r.CatOutTok`,
  `r.CatCachedTok` from `app.Costs.Snapshot()`. Any new category (`"writer"`)
  flows into `cost_by_role["writer"]` and `tokens_by_role["writer"]`
  automatically once recorded into `app.Costs`!

### 0.5 How Subagents Are Dispatched and How Their Tool Set Is Restricted
- **Tool handlers:** `handleDispatchSubagent` (`internal/agent/tool_handlers.go:1870-2000`)
  and `handleDispatchSubagents` (`internal/agent/tool_handlers.go`).
- **Execution engine:** `dispatchSubagent` (`internal/agent/subagent.go:1365-1960`):
  - Constructs a fresh child `config.Config` from `config.DefaultConfig()`
    (:1466) carrying over only `Costs`, `ExternalBackends`, `ToolResultCap`,
    `TurnToolBudget`, `MaxToolIterations` (so `Roles` is never inherited —
    pinned by `internal/agent/roles_subagent_test.go`).
  - Resolves endpoint via `resolveSubagentEndpointView` (:957-990) and
    `applyModelOverride` (:982-990); resolves `CtxLimit` via
    `resolveChildCtxLimit` (:1243-1288).
  - Selects child toolset, confirmer, and system prompt by capability (:1530-1542):
    - `discovery` → `wtools.DiscoveryTools(cwd)`, `readOnlyConfirmer()`, `subagentSystemPrompt`
    - `edit` → `wtools.EditTools(cwd)`, `editConfirmer()`, `subagentEditSystemPrompt`
    - `tools` → `a.buildSubagentTools()`, `toolsConfirmer()`, `subagentToolsSystemPrompt`
  - Builds isolated child `*App` (:1615-1641) with `IsSubagent: true`, fresh
    `CostTracker`, `ToolCache`, copied style-guide snapshot (:1647-1652), and
    `filesChangedRecorder` (:787-877, copy-on-first-write pre-edit snapshots
    with `restore()`).
  - For git workspaces, edit subagents optionally isolate via `worktree.go`
    (`captureWorktreeSnapshot` :257, `createWorktree` :195, `diffWorktree` :457,
    `applyPatch` :500).
  - Runs `sub.Send(childCtx, prompt)` and folds costs back at the join point via
    `foldSubagentCost` (:1298-1307).

### 0.6 Main Model's File-Writing Tools Today (Exact Names)
Verified across `internal/tools/tools.go:120-181`, `internal/tools/tools.go:497-506`
(`IsEditTool`), `internal/agent/modules.go:146-154` (`edit-extras` module), and
`internal/agent/app.go:3712-3721`:
1. `write_file` — `internal/tools/tools.go:140-147`
2. `edit_file` — `internal/tools/tools.go:120-132`
3. `write_binary_file` — `internal/tools/tools.go:148-159` (deferred into `edit-extras` module when `context_modules == "on"`)
4. `delete_file` — `internal/tools/tools.go:160-169`
5. `move_file` — `internal/tools/tools.go:170-181` (deferred into `edit-extras` module when `context_modules == "on"`)

Additional note on `apply_skill_template` (`internal/tools/skill_tools.go`,
`internal/agent/app.go:3815`): writes template files from skills and lives in
`skills-authoring` module (or built-in `SkillTools()`). It is a skill-template
installer, not one of `IsEditTool`; however, when the writer is on, the 5
`wtools.IsEditTool` tools (`write_file`, `edit_file`, `write_binary_file`,
`delete_file`, `move_file`) are the exact file-writing/editing tools to remove
from main's tool list AND refuse if called via `call_tool` (in case
`edit-extras` module was loaded before `/model writer <m>` or loaded while
writer is on). We must also note `dispatch_subagent(capability="edit")` —
when the writer is on, edit-capability subagent dispatch should be blocked with
a clear error directing main to use `write`/`revise` so main cannot bypass the
writer via an edit subagent.

### 0.7 How a Turn's Tool List Is Built
- **Construction:** `internal/wiring/bootstrap.go:256-257` calls
  `agent.BuildTools(cfg, exe.Cwd(), mcpMgr, "")` (`internal/agent/mcp_manager.go:1130-1174`)
  and `agent.ModuleRegistryForApp(cfg, exe.Cwd(), mcpMgr)` (`internal/agent/modules.go`).
  When `context_modules == "on"`, `BuildTools` delegates to
  `BuildToolsWithModules` (`internal/agent/modules.go`) which puts
  `write_binary_file` and `move_file` into the `edit-extras` module.
- **Per-iteration assembly in the turn loop:** `internal/agent/turn_phases.go:314`:
  `tools := a.toolsWithShellNote(a.toolsForTurn())`
  followed by optional prune property injection (:315-318).
- **`toolsForTurn()`:** `internal/agent/mcp_manager.go:968-977`:
  calls `a.toolsForTurnCore()` (:982-1021), which returns `a.Tools` (or replaces
  the live MCP slice when `context_modules == "off"`), and wraps with
  `withReaderTool(...)` when `a.readerSchemaAdvertised()`.
- This single choke point (`toolsForTurn()`) is where the writer role will
  filter out `wtools.IsEditTool` and append `write` + `revise` whenever
  `!a.IsSubagent && a.EffectiveWriterModel() != ""`. Turning `/model writer off`
  immediately stops the transform on the very next turn/iteration, restoring
  main's original `a.Tools` without mutating `a.Tools` in place.
- **Enforcement at dispatch time (`executeToolCall`):**
  `internal/agent/app.go:3659-3721` (after `callToolGate` unwraps `call_tool`).
  If `!a.IsSubagent && a.EffectiveWriterModel() != ""` and `wtools.IsEditTool(name)`,
  reject with a clear error pointing main to `write`/`revise`. This also closes
  the `context_modules` `edit-extras` (`move_file`/`write_binary_file` via
  `call_tool`) bypass.

### 0.8 Headless `wakil run`
- **CLI entry:** `cmd/wakil/run.go:73-246` parses flags and invokes
  `wiring.RunHeadless(cfg, task, opts)`.
- **Headless orchestration:** `internal/wiring/headless.go:253-558`:
  - `RunHeadless` builds the `App` via `BuildApp` (`internal/wiring/bootstrap.go`),
    then calls `RunHeadlessApp` (:403-423).
  - `RunHeadlessApp` calls `dispatchHeadlessMode` (:430-449) → `runSingleTask`
    (:455-558), which runs the task through `sessionhost.New` + `HostTurnFunc`
    (`internal/wiring/hostturn.go:307-554`) + `headlessResolver` (:185-248) +
    `consumeTurnEvents` (:811-878).
  - At exit, `RunHeadlessApp` calls `writeResultJSON`
    (`internal/wiring/resultjson.go:125-255`), writing `tokens_in`, `tokens_out`,
    `tokens_cached`, `cost_usd`, `cost_by_role`, `tokens_by_role`, etc.
- **Note on `headlessDecision` (`internal/wiring/headless.go:203-248`):**
  When `opts.Auto` is true, non-destructive tools auto-approve; `run_shell` checks
  `IsDestructiveShell` unless `opts.AllowDestructive`. Any tool calling
  `a.Confirm(...)` flows through `HostTurnFunc`'s approval bridge in both TUI
  and headless.

---

## Architecture & Data Model

### 1. Config & Role Surface (Block 1)

#### Data model (`internal/config/config.go`)
- Add constants:
  - `DefaultWriterMaxRounds = 3`
  - `DefaultWriterTimeoutSeconds = 300`
- Define `WriterRoleConfig` (dedicated struct rather than overloading
  `RoleConfig` with reader-only fields like `ThresholdTokens`/`Tools`):
  ```go
  type WriterRoleConfig struct {
      Model          string `json:"model,omitempty"`
      MaxRounds      int    `json:"max_rounds,omitempty"`
      TimeoutSeconds int    `json:"timeout_seconds,omitempty"`
  }
  ```
  Update `RolesConfig`:
  ```go
  type RolesConfig struct {
      Reader RoleConfig        `json:"reader,omitempty"`
      Writer *WriterRoleConfig `json:"writer,omitempty"`
  }
  ```
  *Why pointer struct:* `encoding/json` ignores `omitempty` on non-pointer
  structs, which would emit `"writer":{}` whenever config is marshaled. Keeping
  `*WriterRoleConfig` keeps unset configs byte-identical to the branch base
  and compatible with `scripts/ab-roles.sh`. An explicit `roles.writer: {}`
  with empty `model` parses cleanly and stays off (`EffectiveWriterModel() == ""`).
- Validation in `validateRolesConfig(cfg *Config)` (`internal/config/config.go:3958`):
  - If `cfg.Roles.Writer != nil`:
    - Trim `cfg.Roles.Writer.Model`.
    - Reject `MaxRounds < 0` (`roles.writer.max_rounds must be >= 0`).
    - Reject `TimeoutSeconds < 0` (`roles.writer.timeout_seconds must be >= 0`).
  - Remove the `"roles.writer: not implemented yet"` error.
- Effective getters on `Config`:
  - `(c Config) EffectiveWriterModel() string` → `""` when `Writer == nil`, else `Writer.Model`.
  - `(c Config) EffectiveWriterMaxRounds() int` → `DefaultWriterMaxRounds` (3) when `Writer == nil || Writer.MaxRounds <= 0`.
  - `(c Config) EffectiveWriterTimeout() time.Duration` → `300 * time.Second` when `Writer == nil || Writer.TimeoutSeconds <= 0`.
- Subagent non-inheritance: `dispatchSubagent` builds child config from
  `config.DefaultConfig()`, so `Roles.Writer == nil` automatically; update
  `internal/agent/roles_subagent_test.go` to assert `child.Roles.Writer == nil`.

#### Cost tracking (`internal/proxy/cost.go`, `internal/agent/cost_state.go`, `internal/tui/info_panel.go`, `internal/wiring/resultjson.go`)
- `internal/proxy/cost.go`:
  - Add `CostCatWriter = "writer"` alongside `CostCatReader`.
  - Add `Writer float64` field to `CategoryTotals`.
  - In `SnapshotDetail()`, add `case CostCatWriter: ct.Writer += v`.
- `internal/agent/app.go`:
  - Add `CostCategory string` field on `App`. In `recordUsage`, prefer
    `a.CostCategory` when non-empty (falling back to `CostCatSubagent` if
    `IsSubagent`, else `CostCatMain`). The writer child sets
    `CostCategory: proxy.CostCatWriter`, so every writer inference call records
    under `CostCatWriter` directly at the source.
  - Fold per-round `child.Costs` rows into parent `a.Costs` via
    `foldWriterCost(a.Costs, rows)` (`tracker.RecordRow(r, proxy.CostCatWriter)`),
    giving `child.Costs` a fresh `proxy.NewCostTracker()` before each round so
    `revise()` never double-counts round 1 (single source of truth).
- `internal/agent/cost_state.go`:
  - Extend `FormatCostSummary()` condition: show the per-role tail whenever
    `a.EffectiveReaderModel() != "" || a.EffectiveWriterModel() != "" || anyRowHasCategory(rows, proxy.CostCatReader) || anyRowHasCategory(rows, proxy.CostCatWriter)`.
  - Include `proxy.CostCatWriter: "writer"` in `order` and `labels`
    (order: `main`, `reader`, `writer`, `mashura`, `subagent`, `aux`).
  - Golden preserved: when neither reader nor writer is on or has spend,
    `FormatCostSummary()` output is byte-identical.
- `internal/tui/info_panel.go`:
  - In `costSegments()`, append `reader` and/or `writer` segments to the `split`
    line when `ct.Reader > 0` / `ct.Writer > 0` (or when `info.WriterModel != ""`),
    so writer spend is visible under its own role in the TUI cost panel while
    keeping the existing line unchanged when roles are unused.
- `internal/wiring/resultjson.go`:
  - `cost_by_role["writer"]` and `tokens_by_role["writer"]` (`in`, `out`, `cached`)
    populate automatically from `app.Costs.Snapshot()` once rows carry
    `CostCatWriter`.
  - Add optional writer counters to `ResultJSON` (`omitempty` so unset runs stay
    byte-identical): `WriterCalls *int` (`json:"writer_calls,omitempty"`),
    `WriterRevisions *int` (`json:"writer_revisions,omitempty"`).

#### Runtime state, `/model`, RepoState, Status bar (`internal/agent/app.go`, `commands.go`, `repostate.go`, `internal/core/sessionclient/info_snapshot.go`, `internal/wiring/facade.go`, `internal/tui/tui_view.go`, `internal/tui/complete.go`)
- `App` fields (`internal/agent/app.go`):
  - `WriterModelOverride string`
  - `WriterDisabled bool`
  - `writerCalls int`, `writerRevisions int` (guarded by `stateMu`)
  - `writerSession *writerRun` (active writer run for `revise`; turn-goroutine
    owned, cleared on `/model writer off`, `/model writer <new>`, `/new`, `/resume`).
- `App` methods (`internal/agent/app.go`):
  - `EffectiveWriterModel() string` / `effectiveWriterModelLocked() string`
    (`WriterDisabled` → `""`, else `WriterModelOverride`, else `Cfg.Roles.Writer.Model`).
  - `SetWriterModelOverride(name string)` (sets override, clears `WriterDisabled`, resets `writerSession`).
  - `SetWriterDisabled(off bool)` (sets `WriterDisabled`, resets `writerSession` if `off`).
  - `WriterCallCounts() (calls, revisions int)`.
- `/model` command (`internal/agent/commands.go:903-987`):
  - Add `fields[1] == "writer"` branch mirroring `reader`:
    - `/model writer` → shows `writer: <effective or off>`
    - `/model writer off` → `SetWriterModelOverride("")`, `SetWriterDisabled(true)`,
      persists `s.WriterModel = ""`, `s.WriterDisabled = true`, prints `writer: off`.
    - `/model writer <model>` → `SetWriterModelOverride(name)`, persists
      `s.WriterModel = name`, `s.WriterDisabled = false`, prints `writer: set to <name>`.
  - Plain `/model` prints:
    `model: <cur>\nreader: <reader>\nwriter: <writer>` (where `<writer>` is `"off"` when empty).
- `RepoState` (`internal/agent/repostate.go`):
  - Add `WriterModel string` (`json:"writer_model,omitempty"`),
    `WriterDisabled bool` (`json:"writer_disabled,omitempty"`).
  - Restore in `restoreEndpointIndependentLocked` alongside `ReaderModel`/`ReaderDisabled`.
- Status bar:
  - `sessionclient.InfoSnapshot.WriterModel string` (`internal/core/sessionclient/info_snapshot.go`)
  - Populated in `internal/wiring/facade.go:316` via `app.EffectiveWriterModel()`
  - Copied into `statusLineInput.writermodel` (`internal/tui/tui_view.go`)
  - Rendered in `statusSegments` (`internal/tui/tui_view.go`) as `writer:<model>`
    whenever `in.writermodel != ""` (note: unlike `reader:` which hides when
    equal to main, for the writer even using the same model name activates the
    orchestrator/writer split, so show `writer:<model>` whenever `in.writermodel != ""`).

---

### 2. Writer Tooling & Execution Engine (Block 2)

#### 2.1 Main Model Tool Swap & Guardrails
- **Main Model Tool Swap & Guardrails:**
  - Removed from main's tool list & rejected in `executeToolCall` when
    `!a.IsSubagent && a.EffectiveWriterModel() != ""`: all 5 `wtools.IsEditTool`
    tools (`write_file`, `edit_file`, `write_binary_file`, `delete_file`,
    `move_file`) plus `apply_skill_template`. Also reject
    `dispatch_subagent(s)` with `capability == "edit"`.
  - Transient system-message hint injected via `requestMessages()` ONLY when
    `!a.IsSubagent && a.EffectiveWriterModel() != ""` (off path untouched,
    byte-identical golden) telling main to delegate all file edits to
    `write`/`revise` and not write files via `run_shell`.
  - `write(spec, files, checks)` (`files` optional, defaults to empty slice;
    `checks` optional) and `revise(notes)` appended in `toolsForTurn()`.
  - `AllowedTools map[string]bool` on `App`: writer child sets this to the
    exact 11 `WriterTools` names, enforced inside `executeToolCall` BEFORE the
    `switch` (blocks hallucinated or `call_tool`-injected excluded tools at
    dispatch level).
  - Exempt `"write"` and `"revise"` from `readerEligibleCall` and
    `CapToolResult`; cap raw diff at `writerDiffMaxBytes = 256 KiB` (above
    that, spill full diff to session toolcache with explicit truncation marker
    and `[full diff at: <path>]`).

- **Snapshot, Checks, Rollback, & Concurrency (`internal/agent/writer_snapshot.go`, `writer.go`):**
  - Exact per-round sequence:
    1. Acquire `a.writerMu` (serializes `handleWrite`/`handleRevise` and
       session clears from `/model writer off` / `/new` / `/resume`).
    2. Snapshot `callBase` (on `write()`, this is also `cumulativeBase`):
       - **Git repo:** create temp index in `sandboxTmp(a.Exec)` (docker/hisn)
         or `mktemp` via `a.Exec.RunShell` (direct), copy `.git/index` if
         present, run `git add -A` + `git write-tree` (works on unborn `HEAD`,
         no dangling commits, never touches real `.git/index`), also capture
         backup bytes of `.git/index` if present and `HEAD` ref. Clean up temp
         index in `defer` on a fresh context.
       - **Non-git workspace:** enumerate and snapshot regular files strictly
         via `a.Exec` (skipping `.git`, `node_modules`, `vendor`, symlinks),
         bounded to `2000` files / `32 MiB` total.
    3. On `revise()`: deep-clone `child.Conv` slice before running so failed
       revisions restore exact conversation state even if compaction occurred.
    4. Reset `child.Costs = proxy.NewCostTracker()`; defer folding its rows
       into `a.Costs` under `proxy.CostCatWriter` (zero double-counting).
    5. Run `child.SendOutcome(writerCtx, prompt)` under `EffectiveWriterTimeout()`.
    6. Failure check: `sendErr != nil` OR `outcome.Kind != TurnFinal` OR
       `child.exhausted` OR (`diff == ""` AND `strings.TrimSpace(outcome.Text) == ""`).
       On failure:
       - Run `rollbackWriterSnapshot` on a **fresh detached context**
         (`context.WithTimeout(context.Background(), 30*time.Second)`) AFTER
         `child.SendOutcome` has returned: restore modified/deleted files from
         `callBase` via `--pathspec-from-file=- --pathspec-file-nul`, delete
         newly added files/empty dirs, restore `.git/index` if mutated.
       - On failed `write()`: clear `a.writerSession`. On failed `revise()`:
         restore cloned `child.Conv` and clear `child.ToolCache`; do NOT
         increment `roundsUsed`.
       - Return clear `ERROR: writer failed (<reason>); working tree restored to pre-call state`.
    7. Run `checks` (in order) under a **separate per-check timeout** (not
       sharing the writer turn's deadline; a timed-out or failing check
       reports `[FAIL ...]` and does NOT roll back the writer's completed
       edits). Each check passes through parent's `a.Confirm("run_shell", ...)`.
    8. Compute cumulative unified diff (`cumulativeBase → current tree`) with
       `git diff --no-ext-diff --no-textconv` (or pure-Go unified diff in
       non-git fallback), classify files changed outside `listedFiles`, format
       return with dynamic backtick fence and dynamic round counter
       (`fmt.Sprintf("round cap reached (%d/%d rounds used)...", ...)`).

#### 2.2 Writer Execution Model (`internal/agent/writer.go`)
- **State persisted across `write` → `revise` within one write task:**
  ```go
  type writerRun struct {
      id             string          // unique run ID (also TUI tab / activity id)
      model          string          // resolved writer model for this run
      spec           string
      listedFiles    []string        // normalized workspace-relative paths
      checks         []string        // check commands from write()
      roundsUsed     int             // 1 after write(), incremented on each revise()
      maxRounds      int             // Cfg.EffectiveWriterMaxRounds()
      child          *App            // persistent child App holding writer's Conv across revise()
      cumulativeBase *treeSnapshot   // workspace state before the initial write() (for cumulative diff)
  }
  ```
- **Writer child `App` construction (`newWriterChild`):**
  - Fresh `config.Config` from `config.DefaultConfig()`:
    - Copy `Costs`, `ExternalBackends`, `ToolResultCap`, `TurnToolBudget`,
      `ShellTimeoutSec`, `TrustedLocalHosts`, `StyleGuidesEnabled`, `StyleGuidePaths`.
    - `MaxToolIterations`: bounded (e.g. `a.Cfg.SubagentMaxToolIter`, defaulting
      to 40 if 0, so a looping writer cannot run forever within the timeout).
    - `Roles` stays zero (neither reader nor writer enabled inside the writer).
  - **Client:** built via `writerBuildClient(writerModel)` (same endpoint-view
    mechanism as `readerBuildClient`: inherits active endpoint, applies
    `writerModel` via `view.applyModelOverride`, uses `SelectedBackend` on
    `ilm-proxy`, sets `ChatID = a.chatID() + "-writer-" + runID`,
    `NoMemoryWrite = true`, `ZDR`/`Region` from parent).
    - Respects `CtxLimit` resolved via `resolveChildCtxLimit` so compaction/hardMax
      matches the writer model's context window.
  - **Same sandbox & work folder:** `Exec: a.Exec` (shares the parent's sandbox
    executor and working directory directly — no separate container, no git
    worktree fork so check commands see the real repo including `.gitignore`'d
    build artifacts, vendor/deps, and hisn/docker sandbox state).
  - **Writer tool set (`wtools.WriterTools(cwd)` in `internal/tools/tools.go`):**
    - Read tools: `read_file`, `read_file_full`, `search_files`, `find_files`, `list_dir`.
    - Write/edit tools: `edit_file`, `write_file`, `write_binary_file`, `delete_file`, `move_file`.
    - Shell tool: `run_shell`.
    - **Explicitly excluded:** `write`, `revise`, `mashura__*`, `dispatch_subagent`,
      `dispatch_subagents`, `memory_*`, `staging_*`, `*_skill*`, `open_url`,
      `run_background`, `kill_process`, `read_process_log`, `load_module`,
      `call_tool`, `check_pending`, `wait_for_completion`, `collapse_context`,
      `read_raw`, MCP, browser, searxng.
    - Defense-in-depth: writer child sets `Modules: nil`, `MCP: nil`,
      `MemoryStore: nil`, `SkillStore: nil`, `StagingClient: nil`, `IsSubagent: true`,
      and `writerToolAllowlist` check in child's `Confirmer` / dispatch so even
      if the writer model hallucinates an excluded tool name, it is rejected
      immediately and never executes.
  - **System prompt & repo rules:**
    - Dedicated `writerSystemPrompt`: instructs the writer to read listed files,
      implement the spec cleanly, stay inside the work folder, run any needed
      commands, and finish with a concise note of what it changed and anything
      it could not do.
    - Loads `AGENTS.md` via `loadAgentsMD` (`internal/agent/agentsmd.go`) and
      inherits the parent's style-guide catalog + active language selection
      (plus path-based auto-activation for the listed files via
      `observeStyleToolPath`), so the writer sees repo coding rules & style
      guides, **never** the main conversation.
  - **Approval / consent policy (CRITICAL — never loosen gates):**
    - Writer's `Confirm` delegates to the parent's `a.Confirm`!
      - In `/auto` or headless `--auto`: non-destructive file edits and
        non-destructive `run_shell` auto-approve via parent's normal `Confirm`
        (and `headlessDecision`), while destructive shell commands still prompt
        or get declined unless `/auto destructive` / `--allow-destructive`.
      - Without `/auto`: parent's `a.Confirm` prompts the user (in TUI) or
        declines (in headless), preserving every gate identically to main.
    - External-backend consent: if `writerBuildClient` resolves to an external
      backend on `ilm-proxy`, run `ensureSubagentConsent(backend)` before
      calling the writer (same privacy gate).
    - Protected path guard: `exec.IsProtectedPath` already runs inside the
      executor/handlers for `.wakil/sandbox.json` and `ConfinePath` enforces
      workspace confinement for all file tools.
    - Check commands (`checks` parameter): each check command also runs through
      the same shell approval check (destructive commands still gated) in
      `a.Exec`.

#### 2.3 Transactional Rollback & Diff Engine (Git + Non-Git)
See §R1 items 2, 5, 6 and §2.1 above for the finalized, single-path design:
- **Git repo:** raw tree OID via `git write-tree` on a sandbox-safe temp index
  (never touches `.git/index`, works on unborn `HEAD`, creates no dangling
  commits), plus `.git/index` backup bytes. Rollback runs on a fresh detached
  30s context AFTER `child.SendOutcome` returns, restoring changed/deleted
  files via `--pathspec-from-file=- --pathspec-file-nul`, removing newly added
  files/empty dirs, and restoring `.git/index` if the writer modified it via
  `run_shell`.
- **Non-git workspace:** executor-only file enumeration/snapshot bounded to
  2000 files / 32 MiB (skipping `.git`, `node_modules`, `vendor`, symlinks)
  with pure-Go unified diff and exact rollback.
- **Outside-listed-files reporting:** every path changed in the diff that is
  not in the normalized `files` list passed to `write()` is explicitly listed
  under `Files changed outside listed files:`.
- **Scope note:** `.gitignore`'d files are not tracked by `git add -A`, and in
  `--sandbox direct` mode `run_shell` is not OS-confined to the workspace (in
  hisn/docker sandboxes it is).

#### 2.4 Checks, Return Format, Round Cap, and Failure Semantics
- **Timeout separation:** `EffectiveWriterTimeout()` (default 300s) bounds the
  writer model round (`child.SendOutcome`). Checks run afterward under a
  separate per-check timeout (120s); a failing or timed-out check reports
  `[FAIL ...]` and does **NOT** roll back the writer's completed edits.
- **Exact per-round sequence:**
  `snapshot(callBase)` → `child.SendOutcome(writerCtx)` → (on error / timeout /
  non-`TurnFinal` / `child.exhausted` / empty result: `rollback(callBase)` on
  detached 30s ctx + restore cloned `Conv` on revise + return clear error) →
  `runChecks(checkCtx)` → `diff(cumulativeBase → current)` → format & return
  raw (diff capped at 256 KiB with explicit toolcache spill pointer above cap;
  never passes through reader or `CapToolResult`).
- **Empty result (symmetric for `write` and `revise`):**
  `diff == ""` AND `strings.TrimSpace(outcome.Text) == ""` → empty result error
  + rollback. Non-empty note with empty diff, or non-empty diff with clean
  `TurnFinal` and `!child.exhausted`, is a valid return.
- **Cost recording:** single source of truth — `child` sets
  `CostCategory: proxy.CostCatWriter` and starts each round with a fresh
  `child.Costs = proxy.NewCostTracker()`, folded into `a.Costs` in a `defer`
  via `foldWriterCost(a.Costs, rows)` so `revise()` never double-counts round 1
  and failed/timed-out rounds still record any published usage.
- **Round cap:** `write()` is round 1 (`roundsUsed = 1`); each successful
  `revise()` increments `roundsUsed` up to `maxRounds` (default 3). When
  `roundsUsed >= maxRounds`, `revise()` does NOT call the writer model and
  returns `round cap reached (<used>/<max> rounds used). Report to the user or start a new write() with a revised spec.`
  with the current cumulative diff and last check results.
- **Return format to main (raw, dynamic backtick fence, never condensed):**
  ```
  Writer round 1/3 complete (model: <model>).

  Files changed:
  - path/a.go
  - path/b.go

  Files changed outside listed files:    (only shown when non-empty)
  - path/other.go

  Unified diff:
  ````diff
  <raw unified diff>
  ````

  Checks:                                (only shown when checks non-empty)
  - [PASS exit 0] go test ./pkg
    <output tail>
  - [FAIL exit 1] go test ./other
    <raw output tail>

  Writer note:
  <writer's short note>
  ```

#### 2.5 Live TUI Activity Visibility
Requirement: *"In the TUI, show the writer's activity (files touched, check
results) as it happens, and its cost under its own role."*
- Reuse the existing session-scoped event pipeline (`app.EventSink` →
  `wiring/projection.go` → `event.Event` → `tui/tui_events.go`) — zero new
  parallel plumbing needed!
- Specifically, two clean integration points:
  1. **Live sub-activity tab / progress stream:** emit `SubagentStartMsg`
     (with `Capability: "writer"`, `Model: writerModel`, `Task: "write: ..."`)
     when `write`/`revise` starts, stream live `SubagentChunkMsg` lines as the
     writer touches files (`· edit_file foo.go → ok`, `· write_file bar.go → ok`)
     and as checks finish (`· check [PASS exit 0] go test ./...` /
     `· check [FAIL exit 1] ...`), and emit `SubagentDoneMsg` (with `FilesChanged`,
     `CostUSD`, `Err`) when the call ends.
     - In `internal/wiring/projection.go:138-200`, `SubagentStartMsg`,
       `SubagentChunkMsg`, `SubagentDoneMsg` already project cleanly to
       `KindSubagentSpawned`, `KindSubagentProgress`, `KindSubagentCompleted`.
     - In `internal/tui/tui_event_tabs.go` and `tui_view.go`, the tab header
       displays `writer` capability badge + live progress lines (files touched,
       check results) as they happen, and `completeSubTab` records `filesChanged`
       and `costUSD`.
     - Additionally, emit `SessionNote` (with `Notice: false` so headless JSONL
       output stays clean, or tool activity lines on the writer's `ToolResultMsg`)
       OR rely on the writer tab + main's `ToolCallStarted`/`ToolCallCompleted`
       (`write ... → N files, M/K checks passed`).
  2. **Cost under its own role:**
     - `app.Costs` records writer calls under `proxy.CostCatWriter` (`"writer"`).
     - TUI `info_panel.go` `costSegments` renders `writer $X` in the role split
       and per-source cost rows.
     - Status bar shows `writer:<model>` while writer is enabled.

---

## Touched Paths (Files & Functions)

### Block 1 — Role (Config, `/model`, Cost, Status Bar, Golden)
- `internal/config/config.go`:
  - `DefaultWriterMaxRounds`, `DefaultWriterTimeoutSeconds`
  - `WriterRoleConfig`, update `RolesConfig.Writer`
  - `validateRolesConfig`, `EffectiveWriterMaxRounds`, `EffectiveWriterTimeout`
- `internal/config/roles_test.go`:
  - Update rejection test → writer parsing/defaults/validation tests (`max_rounds`, `timeout_seconds`, negative rejection, empty stays off, whitespace trim).
- `internal/proxy/cost.go`:
  - `CostCatWriter`, `CategoryTotals.Writer`, `SnapshotDetail()` case.
- `internal/proxy/cost_roles_test.go`:
  - `TestCostCatWriter_Recorded`, `TestCostRow_WriterTokenMapsRoundTrip`.
- `internal/agent/app.go`:
  - `WriterModelOverride`, `WriterDisabled`, `writerCalls`, `writerRevisions`, `writerSession` fields
  - `EffectiveWriterModel`, `effectiveWriterModelLocked`, `SetWriterModelOverride`, `SetWriterDisabled`, `WriterCallCounts`, `RecordWriterInferenceCost`
- `internal/agent/cost_state.go`:
  - `FormatCostSummary()` include `CostCatWriter` in trigger check, `order`, and `labels`.
- `internal/agent/commands.go`:
  - `case "/model":` add `fields[1] == "writer"` (`<model>`, `off`, bare), update plain `/model` to print `writer: <effective or off>`.
- `internal/agent/repostate.go`:
  - `RepoState.WriterModel`, `RepoState.WriterDisabled`, restore in `restoreEndpointIndependentLocked`.
- `internal/agent/roles_model_test.go`, `internal/agent/roles_golden_test.go`, `internal/agent/roles_subagent_test.go`:
  - Tests for `/model writer <m>`, `/model writer off`, plain `/model`, RepoState round-trip, `FormatCostSummary` with writer, golden byte-identical request when writer unset, subagent non-inheritance.
- `internal/core/sessionclient/info_snapshot.go`:
  - `InfoSnapshot.WriterModel`.
- `internal/wiring/facade.go`:
  - Populate `info.WriterModel = app.EffectiveWriterModel()`.
- `internal/wiring/resultjson.go`:
  - Optional `WriterCalls`, `WriterRevisions` fields (omitted when 0).
- `internal/tui/tui_view.go`, `internal/tui/info_panel.go`, `internal/tui/roles_status_test.go`:
  - `statusLineInput.writermodel`, `statusSegments` renders `writer:<model>`, `costSegments` renders `writer` role split; status bar tests.

### Block 2 — Writer (Tools, Execution, Rollback, TUI Activity, Headless E2E Tests)
- `internal/tools/tools.go`:
  - `WriterTools(cwd string) []proxy.Tool` (read + write/edit + `run_shell`; no write/revise, mashura, subagents, memory, skills, staging, bg).
- `internal/agent/writer.go` (new):
  - `writeToolDef()`, `reviseToolDef()`, `withWriterTools(tools []proxy.Tool) []proxy.Tool`
  - `writerRun`, `newWriterChild`, `writerBuildClient`, `writerSystemPrompt`
  - `handleWrite(ctx, tc)`, `handleRevise(ctx, tc)`, `runWriterRound(...)`, `runWriterChecks(...)`, `formatWriterReturn(...)`, `foldWriterCost(...)`
- `internal/agent/writer_snapshot.go` (new):
  - `writerSnapshot`, `captureWriterSnapshot(ctx, a)`, `diffWriterSnapshot(ctx, a, base)`, `rollbackWriterSnapshot(ctx, a, base)` (git temp-index path + non-git directory walk fallback).
- `internal/agent/mcp_manager.go`:
  - `toolsForTurn()`: when `!a.IsSubagent && a.EffectiveWriterModel() != ""`, strip `wtools.IsEditTool` and append `write` + `revise`.
- `internal/agent/app.go`:
  - `executeToolCall`: add `case "write"`, `case "revise"`; block `wtools.IsEditTool` when `!a.IsSubagent && a.EffectiveWriterModel() != ""`.
  - `capToolCallResult`: exempt `"write"` and `"revise"` from truncation and reader condensation (diff and failing checks reach main raw).
  - `clearsToolCache`: include `"write"` and `"revise"`.
  - `toolPrimaryArg`: format `write`/`revise` args cleanly.
  - `NewConversation` / `InstallSession`: clear `a.writerSession`.
- `internal/agent/tool_handlers.go`:
  - `handleDispatchSubagent` / `handleDispatchSubagents`: refuse `capability == "edit"` while writer role is active.
- `internal/tui/tui_event_tabs.go` / `internal/tui/tui_view.go`:
  - Ensure `capability == "writer"` tab badge/header renders cleanly in the TUI tab bar.
- `internal/wiring/writer_integration_test.go` (new):
  - Real headless path (`RunHeadlessApp` / `RunHeadless`) with scripted fake HTTP main + writer backends and real `DirectExecutor` on temp git repos (and non-git repo):
    1. Main has no write/edit tools (`write_file`, `edit_file`, `write_binary_file`, `delete_file`, `move_file`) when writer is on, and has `write` + `revise`.
    2. `write(spec, files, checks)` produces files and returns raw unified diff + check results (including files changed outside `files` listed explicitly).
    3. Failing check comes back raw (even with reader role ALSO enabled!) and `revise(notes)` continues writer context and fixes it.
    4. Round cap (`max_rounds`): `write` + `max_rounds - 1` `revise` succeed; next `revise` returns `"round cap reached"` with current diff & check results without calling writer.
    5. Timeout and backend error (and empty result) return a clear error and leave the working tree byte-identical to pre-call state (including reverting shell-created/modified files and preserving pre-existing dirty files / staged index).
    6. Writer cannot reach excluded tools (`write`, `revise`, `mashura__*`, `dispatch_subagent`, `memory_*`).
    7. Costs for `main` and `writer` (model/tokens/cached/cost) both land in headless `--result-json` (`cost_by_role`, `tokens_by_role`).
    8. `/model writer off` restores main's direct write/edit tools immediately on the next turn.
    9. Golden: writer unset produces byte-identical request body and tool list to branch base.

### Block 3 — Docs
- `docs/roles-writer.md` (new): how to turn it on (`/model writer <model>`, config), how main and writer collaborate (`write` / `revise`), round cap, failure/rollback semantics, how to read costs.
- `docs/configuration.md`: update `roles.writer` row (model, `max_rounds`, `timeout_seconds`) so `scripts/check_config_docs.sh` passes.
- `config.example.json`: add `roles.writer` (`model: ""`, `max_rounds: 3`, `timeout_seconds: 300`) and update `_comment_roles`.
- `docs/tools.md`: verify whether `TestToolsMdParity` checks dynamic tools (read_raw is not in `DefaultTools`, so parity test stays green; check and update if needed).
- `CHANGELOG.md`: add entry under `## [Unreleased]` (not released).

---

## Open Risks & Edge Cases

1. **Snapshot rollback vs. user's staged index / untracked files / `.gitignore`:**
   - Using `git reset --hard` or `git clean -fd` would destroy staged changes or
     pre-existing untracked files. Using a temp `GIT_INDEX_FILE` snapshot +
     per-delta checkout/unlink preserves the user's real index, pre-existing
     untracked files, and untouched ignored files.
   - Risk: what if the writer creates a `.gitignore`'d file via `run_shell` (e.g.
     a stray build artifact) before timing out? `git add -A` does not track
     ignored files, so those wouldn't appear in git diff — acceptable for build
     caches, and tracked/non-ignored files are 100% rolled back.
   - Risk: what if the repo has zero commits yet (unborn `HEAD`, e.g. fresh
     `git init`)? `captureWorktreeSnapshot` passes `-p HEAD` which fails on an
     unborn branch! We must handle unborn `HEAD` (commit-tree without `-p HEAD`,
     or fall back to tree OID directly without creating a commit object — in
     fact `git write-tree` gives us a tree OID directly, which works even on an
     unborn branch AND avoids creating dangling commit objects!). Using raw tree
     OIDs (`git write-tree` on a temp index) is simpler, faster, and works on
     empty/unborn repos too.
2. **Diff size vs. `ShellOutputCap`:**
   - `a.Exec.RunShell` truncates output at `ShellOutputCap`. For large diffs,
     writing the diff to a temp file inside the sandbox/host and reading it (or
     checking for `"bytes of output omitted"`) avoids silent diff truncation.
3. **Context modules (`context_modules: "on"`):**
   - When `context_modules == "on"`, `move_file` and `write_binary_file` live in
     the `edit-extras` module. Stripping them from `toolsForTurn()` AND blocking
     `wtools.IsEditTool` in `executeToolCall` (after `callToolGate` unwraps
     `call_tool`) ensures main cannot call them through `call_tool` either.
4. **Writer + Reader enabled simultaneously:**
   - Main may have BOTH `roles.reader.model` and `roles.writer.model` set.
   - `write` and `revise` results MUST bypass `readerEligibleCall` and
     `CapToolResult` so diffs and failing check outputs always reach main raw.
   - Writer child itself has `Roles` unset (zero), so reader never runs inside
     the writer.
5. **Writer empty-result definition on `revise`:**
   - On `write()`, zero diff + empty note is clearly an empty result → error +
     rollback. What if on `revise()` the writer makes no diff AND outputs no
     text? Same: treat as empty result → error + rollback (restores to end of
     prior round). If the writer outputs an explicit explanation note ("cannot
     comply because X") with no diff, that's a valid note returned to main.
6. **Non-`/auto` approval in writer:**
   - Delegating writer's `Confirm` to parent's `a.Confirm` preserves all gates
     without loosening `--auto` or `/auto`. In headless without `--auto`,
     writer edits/checks will be declined just like main's edits/shell would be.
7. **`scripts/ab-roles.sh` compatibility:**
   - Do not modify `scripts/ab-roles.sh` beyond keeping it working (changing
     `RolesConfig.Writer` from `*RoleConfig` to `WriterRoleConfig` with
     `omitempty` keeps unset configs identical).
8. **Tool-layer backend agnosticism (`internal/agent/no_backend_import_test.go`):**
   - `writer_snapshot.go` must only use `exec.Executor` methods (`RunShell`,
     `ReadFileBytes`, `WriteFileBytes`, `DeletePath`, `ConfinePath`,
     `WorkspaceRoot`, etc.) — never import a concrete backend package or name a
     concrete executor type.
9. **Check command execution & quoting:**
   - Checks are user/main-supplied shell commands executed via
     `exec.UserCommand(ctx, a.Exec, cmd)`. If a check command exceeds the
     remaining writer timeout (`callCtx`), it fails with timeout — wait: if a
     check command times out AFTER the writer finished editing, should that roll
     back the tree or return a check failure?
     - If the *writer call's overall timeout* expires (`callCtx.Err() != nil`),
       the call timed out → per spec *"A failed or timed-out writer call leaves
       the working tree unchanged"*, roll back and return timeout error.
10. **Mid-session `/model writer <m>` / `/model writer off` cache & state:**
    - Switching writer on/off changes the tool array on the next turn (prompt
      cache invalidation, same as `/model reader` advertising `read_raw`).
    - `/model writer off` immediately restores main's own write tools and clears
      any active `writerSession`.
