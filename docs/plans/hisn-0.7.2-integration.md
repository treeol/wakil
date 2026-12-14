# Plan: hisn 0.7.2 integration

Status: Planned for branch `feat/hisn-0.7.2` based on `origin/master`
(`e9b7ca11`). No implementation code exists yet; this plan is step 3 of
the procedure and fixes scope, touch points, decisions, and verification
before any block starts. One signed commit per block, failing test first
(the convention of `docs/plans/hisn-0.6.7.md` and
`docs/plans/hisn-0.7.1.md`).

Base state this plan was written against: `MinHisnVersion = "0.6.7"`
(`internal/sandbox/backend.go:27`), features from 0.7.0/0.7.1
(`[limits]`, `[gpu]`) already landed behind lazy capability gates, halt at
0.6.7 for everything else. The 0.7.2 bump raises the floor to 0.7.2 and
adopts five behaviour changes (instance-bound stop/kill, stable names,
scoped prune, `strict_masks`, self-activating signing) plus in-sandbox
runtime and sessioninfo telemetry. A project without the new surface must
behave exactly as on 0.8.x with 0.7.1, except that hisn < 0.7.2 is now
refused everywhere.

## 0. Release pins (exact, official)

From the `treeol/hisn` release `v0.7.2` assets (the release `SHA256SUMS`
is the check source; it never verifies itself):

| Asset | SHA-256 |
|---|---|
| `hisn-x86_64-linux-gnu` | `d67000a643819a9b66b4a083f4d149685d0320d9ec4731bf166187124b6db28a` |
| `hisn-aarch64-linux-gnu` | `f7ac2b98bd4a58ada3ff4973646a40ae9c88f0bea71ef4a47e7bbaaaf9b65ece` |
| `hisn-x86_64-linux-musl` | `eb3f92338d84bc1f62d9d3da93647cfaeaf67be35397beff7dc3212a0f8f67c2` |

Where each pin is consumed:

- `Dockerfile` embeds the two gnu hashes (amd64/arm64 `case` on
  `TARGETARCH`) and verifies with `sha256sum -c -` before install.
- `install.sh` downloads the per-libc asset (gnu, or musl when no
  glibc >= 2.35 is found, `install.sh:384-390`) and verifies it against
  the release `SHA256SUMS` (`get_verified`, `install.sh:621-622`); the
  musl hash above is what that verification must find. The plan does not
  hard-code a second copy of the musl hash in the installer; the capture
  step (§10, block 0) proves the downloaded `SHA256SUMS` contains
  exactly the three strings above.
- Testbed capture (§10) downloads all three assets plus `SHA256SUMS`
  and runs `sha256sum -c` on every listed binary (a listed-but-missing
  file fails `-c`, so all three are required).

## 1. Version floor bump and pin updates

Single source of truth stays `sandbox.MinHisnVersion`
(`internal/sandbox/backend.go:27`); every other site aliases or is
test-enforced against it. Changes, file by file:

| File | Current | Change |
|---|---|---|
| `internal/sandbox/backend.go:12-34` | `MinHisnVersion = "0.6.7"`, long rationale comment, `MinHisnReason` naming the seat-role gate + open-mode/kernel floor | `MinHisnVersion = "0.7.2"`. Rewrite the rationale comment: 0.7.2 is the first release with instance-bound stop/kill, immediate name release, scoped prune, `mounts.strict_masks`, self-activating signing, and sessioninfo telemetry — every section below depends on one of those, which is why the floor moves rather than feature-gating each. Keep the seat-role and kernel-floor reasons in `MinHisnReason` (they remain true and are still the reasons a 0.6.x user is refused), and append the 0.7.2 reason in the same parenthesised form the refusal text already uses (`minReasonSuffix`, `version.go:130`). |
| `internal/sandbox/hisn/backend.go:20-35` | `MinVersion = sandbox.MinHisnVersion` with a comment narrating 0.6.7 | No code change (the alias carries the new floor). Rewrite the comment's head: oldest supported release is 0.7.2, for the reasons above; keep the older-release history as history (0.6.7 seat gate, 0.6.2 open-mode timing, 0.4.x named sessions/`ls --prune --name-prefix`, 0.3.3 profiles). The `DetachedExec` comment (`:88`) stays: detached exec arrived in 0.6.7 and 0.7.2 keeps that wire shape. |
| `internal/sandbox/hisn/version.go` | No version literal; `Preflight` compares against `opts.MinVersion`, capability gate comment says `0.7.0/0.7.1` and "a 0.6.7 binary is refused" (`:76-79`) | No behavioural change needed for the floor itself (the comparison flows from the constant). Update comments: the lazy capability gate now runs on a binary that is at least 0.7.2, so its wording changes from "needs hisn >= 0.7.1 with …" (still correct for limits/gpu) — keep the per-feature version names, they are feature introductions, not floors. `preflightSSHAgent` is generalised in §7. Test literals that pin refusal text move with the constant (see below). |
| `Dockerfile:175-216` | `HISN_VERSION=0.6.7`, amd64 `d438caaa…`, arm64 `e28b2342…`, rationale comment `pinned to v0.6.7` | `HISN_VERSION=0.7.2`; amd64 SHA-256 `d67000a6…b28a`, arm64 `f7ac2b98…ece` (full strings in §0 — never truncated, never transcribed from memory; taken from the captured `SHA256SUMS`). Rewrite the rationale comment head to 0.7.2 with the new reasons, keeping the 0.6.7/0.6.5 history below it. `TestDockerfileHisnVersionMatchesMinVersion` already enforces version equality (not checksums); the block adds a checksum-presence assertion for both arch strings so a version-only bump cannot pass. |
| `install.sh:32-34` | `HISN_VERSION="0.6.7"`, comment "keep equal to `MinHisnVersion` (enforced by `TestInstallScriptHisnVersionMatchesMinVersion`)" | `HISN_VERSION="0.7.2"`. No logic change: asset selection and `SHA256SUMS` verification already cover gnu/musl. Upgrade note belongs in the CHANGELOG (§9): a < 0.7.2 hisn earlier on PATH no longer counts as "already installed", the installer drops 0.7.2 into the prefix, and an older binary on PATH can still shadow it — `hisn --version` must report 0.7.2 after upgrading. |
| `.github/workflows/ci.yml:362` | installer smoke greps `hisn 0.6.7` | Grep `hisn 0.7.2`. The job also proves the right variant (`hisn: $WANT_HISN`) was chosen; the musl leg keeps proving the musl asset runs. |
| `scripts/host_verify.sh:40,496` | comments name `hisn-0.6.7` / `(hisn 0.6.7)`; floor is read from `MinHisnVersion` source (`:317,549`) | Comments → 0.7.2. No logic change: `hisn-floor` already reads the constant, so the floor check moves with §1 automatically. The `real-hisn` step label updates for the same reason. |
| `scripts/capture_hisn_detached_shapes.sh:2,5,12` | captures detached shapes from a 0.6.7 binary; hard-requires `WAKIL_HISN_BIN` | Re-run against the captured 0.7.2 gnu binary; update usage text and the `:12` error string to 0.7.2, and the example path `bin/hisn-0.7.2`. The captured shapes are the fixtures for §2/§8 parser work — capture first, parse second. |
| `CONTRIBUTING.md:10,38` | "hisn 0.6.7 or newer" / "must report 0.6.7 or newer" | → 0.7.2 in both places. |

Test literals that move with the floor (found by the same sweep the 0.6.7
plan used; keep found+required naming in every refusal assertion):

- Fake `--version` defaults and version files: `fake_test.go` (default
  `v = []byte("0.6.5")` lineage), `backend_test.go`, `profile_test.go`,
  `kvr_test.go`, `session_v2_test.go`, `regress_test.go` literals
  `0.6.5`/`0.6.7` → `0.7.2` where they mean "a supported hisn"; the
  refuses-an-older example becomes `0.7.1` (a real release that the new
  floor refuses), never `0.6.6` (never released).
- `VersionAtLeast(v, [3]int{0,6,5})`-style feature gates in integration
  tests: a gate moves only if it meant "meets the floor"; genuine
  feature-introduction gates (`0,7,0` limits, `0,7,1` gpu, `0,6,7`
  detached/journal) stay, because they name when the feature appeared.
- `knownhosts_mount_test.go`, `probe_test.go`, `selfack_test.go`, config
  default-backend tests: `need >= 0.6.7` substrings and the
  parenthesised reason → `need >= 0.7.2` with the new reason suffix.
- Completeness sweep before the block closes:
  `grep -rn 'VersionAtLeast\|0\.6\.7\|0\.7\.1' internal/ cmd/ scripts/`
  reviewed hit by hit; a hit is either a pin (moves), a feature gate
  (stays), history (stays), or an IP literal like `10.6.5.4` (stays).

Not pin sites (verified, no change): `CHANGELOG.md` released history
(0.6.7/0.7.0/0.7.1 entries stay as history; §9 adds a new entry),
`bench/results/*.log` (do-not-alter run logs), `.tmp/**` worktrees.

Red-first shape for this block: a refusal test naming found `0.7.1` +
required `0.7.2` at both layers (`Preflight` in `version.go`, `Probe` in
`probe.go`), the reason-string test, and the Dockerfile checksum
assertion — all failing against the 0.6.7 pin, then the pin commit
turns them green.

## 2. Instance-bound stop/kill (`--incarnation`)

Why: today there is no instance-bound stop. `killSession`
(`session.go:317`) re-verifies the instance token via
`verifyInstance` (hostname substring on `inspect --json` policy) before
each of `hisn stop --session <id>` and `hisn kill --session <id>
--signal KILL`, and `stopDetached` (`session.go:1248`) does the same
before `hisn stop`. Between the verify and the signal there is one CLI
round trip in which the id could be reused by a foreign session; the
token check narrows but cannot close that window. hisn 0.7.2 closes it
server-side: `stop`/`kill` accept `--incarnation <value>` and refuse an
instance that is no longer the one named.

Design:

1. **Capture the incarnation value first (block 0).** The capture must
   pin, from the real 0.7.2 binary: which command(s) expose the session
   incarnation (`run --detach` reply, `ls --json`, `inspect --json`, or
   the control-socket `sessioninfo` reply — §8), its exact JSON key and
   type (string, as with detached exec incarnations), and the exact
   refusal when it does not match (error code `E_INCARNATION_MISMATCH`,
   exit 125, stderr wording). No parser code is written against an
   assumed shape; the 0.6.7 plan's lesson (recorded shapes or nothing)
   applies unchanged.
2. **Record it at start.** Add an `Incarnation` field to the owner
   `record` (`state.go`), written by `startLocked` from the same source
   the capture pinned, and carried into `live` (`newLive`) beside
   `token`. Persisting it matters for recovery: `Reconcile` after a
   Wakil crash holds no `live`, so the record is the only place the
   incarnation survives. Adopted sessions (`adoptLocked`) read it back
   from the record; a record written by an older Wakil has it empty —
   see fallback below.
3. **Pass it on every stop/kill path.** `stopLocked`'s 0.4.0 branch,
   `stopDetached`, `killSession` (both steps), and `killStaleDir` gain
   `--incarnation <value>` when the value is non-empty. The argument is
   built in one helper so no path can forget it:
   `stopArgs(verb, id, incarnation, extra...)` returning the argv slice;
   `b.output` call sites switch to it. Order of flags follows the
   captured `stop --help` shape.
4. **`E_INCARNATION_MISMATCH` (exit 125) means already-dead/superseded.**
   Match via `ParseHisnError(stderr)` (`err.Code == "E_INCARNATION_MISMATCH"`).
   On mismatch the target instance has ended or was recycled:
   - Treat stop/kill as finished (idempotent success).
   - In `killSession`: if `stop` returns mismatch, skip `kill --signal KILL`.
   - Never escalate: do NOT send `SIGKILL` to tracked PID; bounded wait only.
   - Log one diag line naming session ID and that it was superseded.
   - Proceed with bookkeeping only when record matches start token.
   Any other error code retains the termination obligation.
5. **Fallback when no incarnation is known.** Named-profile sessions
   (`reconcileNamedLocked`, supervisor pid + starttime identity) and
   pre-0.7.2 records adopted after upgrade may have no incarnation.
   Those keep the current proof-before-stop flow (`verifyInstance` /
   tracked-pid check) and call `stop`/`kill` without the flag. The flag
   is additive: omitting it is the old behaviour, never an error path
   Wakil invents.
6. Supervisor reaping is unchanged: the pid/starttime wait in
   `stopLocked`/`stopDetached` still proves our own supervisor exited;
   `--incarnation` binds the CLI stop, the reap binds the process.

Tests: fake hisn learns `--incarnation` on `stop`/`kill` (assert it is
present and equal to the recorded value on every stop path, including
`Reconcile` of a dead owner); a fake mode that answers
`E_INCARNATION_MISMATCH` exit 125 on `stop` must produce: `Stop` returns
nil, no SIGKILL issued, no orphan retained, diag line present. Negative
test: a plain 125 (`E_INTERNAL`) on `stop` is still an error with the
obligation retained — the two 125 classes must never be conflated.
Fields with mismatched incarnation must not bind, mirroring the
detached-exec cross-check (`detached.go:642-649`).

## 3. Stable session names

Why: hisn ≤ 0.7.1 never released a session name on `stop` or `kill`
(measured on 0.7.1, `docs/plans/hisn-0.7.1.md` §1.5), so since 0.8.19
every generation of a chat mints `generationName(plain, token)` — the
`<name>-<gen>` suffixing (plain name plus `-` + 6 hex) that §3 removes,
together with any `.gen` state files (none exist; see §3.2)
(`session.go:186` — plain name plus `-` + 6 hex from the start token's
hash). hisn 0.7.2 releases the name immediately on clean `stop` and on
stale `kill`, so the suffix machinery is no longer needed.

Design:

1. **New starts use the plain name.** `startLocked` drops
   `name = generationName(plainName, token)` and starts with
   `sessionName(s.ID)` directly. `generationName` is deleted; the
   per-start token remains (it is the instance hostname/record token,
   unrelated to naming) but no longer feeds the name.
2. **No `.gen` state.** There is no `.gen` file in the current tree
   (verified by sweep); the generation lived only in `generationName`
   and in `record.Name`. The block removes both: `record.Name` stores
   the plain name, and no generation counter file is introduced or
   left behind. The sweep is re-run in the block to prove no `.gen`
   reference remains in `internal/sandbox/hisn/`.
3. **Name-in-use handling stays, shrinks to the concurrent case.** With
   immediate release, the only legitimate holder of the plain name at
   start is a live (or transitional) foreign session, or our own
   ended-but-not-yet-released directory in the same instant as a stop.
   Keep the existing checks: refuse with `ErrSessionInUse` naming the
   holder when a different live/transitional session holds the name
   (`startLocked`, the `plainName` half of the current two-name loop);
   when the holder is our own ended leftover (same id, ended state),
   `hisn run --session-id` replaces it as today. The
   "name is already in use" 125 from hisn maps to the same refusal —
   never to a retry with a new suffix, because there are no suffixes.
4. **Backward compatibility with pre-upgrade leftovers.** Directories
   on disk may still carry generation-suffixed names from ≤ 0.8.x.
   `dirIsWakilLeftoverOf` (`session.go:1142`) keeps recognising both
   suffix shapes (6 hex current, 8 hex ≤ 0.8.18) so an upgrade can
   still replace those leftovers by id; it stops being a naming rule
   and becomes a recognition rule only. The scoped prune (§4) with the
   plain-name prefix also matches suffixed leftovers (prefix match),
   which is the cleanup path §4 wires into recovery.
5. **Adoption** (`adoptLocked`) is name-independent (id + token) and
   unchanged, except `record.Name` now holds the plain name.

Gate for removing the suffix (block 0, testbed): prove on the real
0.7.2 binary that (a) `stop` releases the name — a second
`run --name <same>` succeeds immediately; (b) stale `kill` releases it
after a supervisor kill; (c) a live session still refuses the name.
If (a) or (b) fails, the block does not land and the finding goes to
`docs/backlog.md` instead — the suffix removal depends on measured
behaviour, not the changelog line. (Probe sessions run under an
isolated `0700` runtime root in `.tmp/`, per §10; never the live one,
and never an unscoped prune to force release.)

Tests: `session_v2_test.go` generation tests invert — two sequential
generations of one chat now share the plain name (assert equal), a
concurrent live foreign holder still refuses, and a suffixed leftover
from an older Wakil is still recognised by `dirIsWakilLeftoverOf`.
Fake hisn `ls` fixtures drop the suffix expectation.

## 4. Scoped runtime-root prune

Why: `ls --prune` is the only way dead session directories (and, on
≤ 0.7.1, names) were ever reclaimed, but unscoped it sweeps every dead
dir on the user's account — which is why Wakil never runs it
(`Reconcile`, `session.go:1290`; AGENTS.md discipline rule). hisn 0.7.2
scopes it: `hisn ls --prune --runtime-root <dir> --name-prefix
<prefix>` prunes only dead dirs under one runtime root whose names
carry one prefix. That makes a guarded automatic prune possible for
the first time.

Design — one helper, hard guards, three call sites:

1. **`pruneStaleLocked(ctx, runtimeRoot, prefix)`** (in `session.go`,
   beside `killStaleDir`) runs
   `hisn ls --prune --runtime-root <dir> --name-prefix <prefix>` via
   `b.output`. It refuses to run — returning a recorded diag line, not
   an error — unless **both** guards hold:
   - *Runtime root is valid, owned by current UID, and `0700`.*
     `os.Lstat(runtimeRoot)` must succeed, be a directory, non-symlink,
     `perm&0o777 == 0o700`, and UID == `os.Geteuid()`. Root must be absolute.
   - *Prefix is non-empty.* Callers pass either the project prefix
     `wakil-<projectKey>-` (startup/recovery; projectKey is sanitized hex)
     or chat-scoped prefix `<sessionName>-` (clean stop) so sibling chats
     are never matched. Empty prefix or bare `"wakil-"` is rejected fail-closed.
2. **Startup/recovery:** at the end of a successful `Reconcile`
   (owner-record pass unchanged first), prune with the project prefix.
   `Reconcile` is already deferred off the start path
   (`SkipReconcile`/`SetDeferredReconcile` in wiring), so the prune
   round trip stays off the first-prompt path. Best-effort: failure is
   a diag line, never a failed reconcile.
3. **Clean stop/Close:** after `stopLocked` finishes a stop in which
   our supervisor was reaped and the session state is ended (the same
   point where `killStaleDir` runs today), prune with the chat's plain
   name as prefix. This also reclaims suffixed leftovers of the same
   chat (§3.4). A failed stop prunes nothing — the obligation is
   retained and a later successful stop prunes then. `Close` goes
   through `stopAllLocked`, so it inherits the same site.
4. **What stays forbidden:** unscoped `hisn ls --prune` (no
   `--runtime-root`/`--name-prefix`) is never issued by product code,
   tests, or probes. The fake-hisn guard tests that today assert "no
   `ls --prune` anywhere" (`session_v2_test.go:266`, `fake_test.go:946`
   family) are rewritten to assert the scoped form only: every prune
   call in the log carries both flags, with the expected root and a
   non-empty prefix; any unscoped call fails the test.
5. AGENTS.md's discipline line is updated in §9: the absolute "never
   `ls --prune`" becomes "never *unscoped* `ls --prune`; the scoped
   form runs only through `pruneStaleLocked`'s guards".

Tests: guard table (root missing / symlink / mode `0755` / mode `0700`
ok; prefix empty → skip, non-empty → runs) against the fake, asserting
exact argv; `Reconcile` prunes dead prefixed dirs and leaves a live
session and a foreign-prefix dir untouched; clean `Stop` prunes, failed
`Stop` does not; prune failure is diag-only in both sites.

## 5. In-sandbox `XDG_RUNTIME_DIR` vs the KVR socket boundary

hisn 0.7.2 provides an in-sandbox `XDG_RUNTIME_DIR` at
`/run/hisn/runtime` backed by a 64MiB (64 MiB) tmpfs. That directory is
sandbox-private scratch: it exists inside the session's mount
namespace, so a socket created there is **not** dialable from the host
even though the path string looks identical on both sides. The host
staging client (`kvr.go`, `GuardKVRSocket`, `PingKVR`) dials from Wakil
on the host; its socket must stay on a bind both sides share — the
workspace.

Fixed design:

1. **The KVR socket stays at `<cwd>/.wakil/kvr.sock`** (keep kvr.sock at `<cwd>/.wakil/kvr.sock` for host access) — the
   project-declared-mode location (`kvrSocketDeclared`,
   `kvr.go:44`) becomes the default-mode location too. `planKVR`
   builds the default socket as `filepath.Join(cwd, ".wakil",
   "kvr.sock")` instead of `<runtime>/wakil-kvr/kvr-<hash>.sock`;
   `KVR_SOCKET_PATH` in the service exec args carries that same path
   (host path == sandbox path because hisn binds the workspace at the
   identical path). The per-instance runtime socket and
   `kvrInstanceFile` hashing are retired.
2. **Concurrency:** two Wakil processes on one workspace now contend
   for the one path. `PrepareKVRDir` already handles this: it removes
   a stale (unserved) socket file, and a live one yields
   `ErrKVRInUse` → staging off with the reason, never unlinking a
   serving socket (`prepareLaunch`, `session.go:601`). That is the
   accepted semantics (same as today's project-declared mode); the
   per-process isolation the runtime socket gave is traded for the
   host/sandbox shared-path guarantee 0.7.2's private runtime dir
   cannot offer.
3. **Path-length guard stays:** `<cwd>/.wakil/kvr.sock` must fit
   `sockaddr_un` (108-byte cap already enforced in `planKVR`). A deep
   workspace turns staging off with the exact byte length — it must
   **not** fall back to `/run/hisn/runtime`, which the host cannot
   dial. No fallback to a host-side kvr either (existing rule,
   `planKVR` doc comment).
4. **Nothing else moves into the sandbox runtime dir from Wakil.**
   In-sandbox consumers that want a runtime dir (browser, LSP) may use
   the hisn-provided `/run/hisn/runtime`; Wakil must not export the
   host `XDG_RUNTIME_DIR` into the session to fake it, and must not
   override the sandbox value in `EnvSet`/per-exec env (`XDG_*` is
   already computed-env territory, `isComputedEnv`,
   `backend.go:44`). Whether Wakil sizes the tmpfs (a profile key) or
   hisn's 64 MiB default stands is a block-0 capture question
   (`profile validate`/`explain` on 0.7.2); no TOML key is invented
   before the capture pins one. `kvrRuntimeDir()`'s host-side use
   (picking a host runtime root) is unaffected — that is host scratch,
   not the in-sandbox dir.

Tests: `planKVR` golden for the default socket path
(`<cwd>/.wakil/kvr.sock`); `GuardKVRSocket` accepts the default-mode
path in `.wakil`; two-process contention still yields `ErrKVRInUse`
not a hijack; over-length workspace → staging off, and the service
args never contain `/run/hisn/runtime` as `KVR_SOCKET_PATH` (assertion
over the fake's captured profile/args). Integration: staging ping
round-trips through the real 0.7.2 session on the testbed.

## 6. `mounts.strict_masks = true`

Why: hisn 0.7.2 adds `mounts.strict_masks`. With it set, a mask naming
a path that does not exist at session start fails the start
(`E_MASK_ABSENT`) instead of silently masking nothing — fail-closed
for a typo'd security mask. Wakil's mask lists, however, legitimately
contain paths that may not exist yet (optional files masked
defensively, writer-checkout paths). Emitting them verbatim under
`strict_masks` would break sessions that work today. So Wakil filters
absent masks host-side with `os.Lstat` before rendering, and lets
strict mode police everything that remains.

Design:

1. **Schema:** add `StrictMasks bool` with toml tag
   `strict_masks,omitempty` to `policyMounts` (`policy.go:29` family)
   and to `policyParams`; `policyFor` sets it `true` whenever the
   rendered mask list is non-empty. Field placement follows the
   existing omitempty pattern so a maskless profile renders
   byte-identical to today (golden-tested).
2. **Filter in both profile builders** (the two places masks enter a
   profile):
   - *Primary:* `buildProfile` (`profile.go:504`) — before
     `p.Mask = s.Mask`, pass the list through the shared filter
     `existingMasks(root, masks)`: keep a path iff `os.Lstat` succeeds;
     drop it iff error matches `os.ErrNotExist` or `syscall.ENOTDIR`
     (logging a diag line naming the omitted mask). Any other `Lstat`
     error fails closed. Resolves relative masks against workspace root.
   - *Writer:* `privateHisnWorkspaceMasks`
     (`internal/wiring/hisn_writer_masks.go`) — it already `Lstat`s
     every ancestor (`validateMaskPathMetadata`, nonexistent → allowed)
     and returns workspace-relative masks for
     `exec.NewPrivateWorkspacePlan`. Apply the same `existingMasks`
     filter to its return value so the plan carries only paths that
     exist at plan time; the child session's profile (built by the
     opener through `buildProfile`) then renders the filtered list
     under `strict_masks`. The planner's `len(masks)==0` signing-refusal
     branch (`hisn_executor.go:217`) keys on the filtered list —
     unchanged semantics.
3. Filtering is render-time only: the project's declared `Surface.Mask`
   is not mutated, and `Surface.Empty`/trust hashing still see the
   declared list (a mask added to `.wakil/sandbox.json` still changes
   the file hash and needs re-trust, filter or not).
4. Residual TOCTOU is accepted and documented: a path deleted between
   filter and hisn start still trips `E_MASK_ABSENT` under strict
   mode; that surfaces as a start failure naming the mask, which is
   the right side to fail on. A path that appears later is simply not
   masked this session (today's behaviour for absent masks, preserved
   deliberately — see risks, §10).

Tests: goldens — mask list with one existing + one absent path renders
only the existing one plus `strict_masks = true`; all-absent renders
no `mask` key at all (and no `strict_masks`); `Lstat` permission error
fails the build. Writer-builder test mirrors the primary one.
Fake-hisn regression: a profile with an absent mask under
`strict_masks` is never generated.

## 7. Self-activating SSH Git signing

Why: signing setup today needs three coordinated switches
(`sandbox.hisn.ssh_agent = true`, `ssh_keys` allowlist, top-level
`ssh_signing`, plus `commit.gpgsign` in the repo), resolved per-repo in
`hisnGitSetup` (`internal/wiring/hisn_executor.go:314`). hisn 0.7.2
self-activates: given the agent socket and the intended key at session
start, the supervisor enables signing itself. Wakil's job shrinks to
resolving the key and socket on the host — without ever reading
private key material — and handing hisn the activation inputs.

### 7.1 Config fields

New keys on the `sandbox.hisn` block (`config.HisnConfig` — the
spec's SandboxHisnConfig; global only, a project file can never set
them, same rule as `ssh_agent` today):

| Key | JSON | Meaning |
|---|---|---|
| `git_sign` | `git_sign,omitempty` | `git_sign="auto"` (value `"auto"`) enables self-activating signing: the session signs when the repo requires it (§7.3). `""`/`"off"` = off (today's default). |
| `ssh_key` | `ssh_key,omitempty` | Explicit signing key: a path to a `.pub` file, or a `key::` literal line. Empty = resolve from the repo's git config. |
| `ssh_agent_socket` | `ssh_agent_socket,omitempty` | Host agent socket path. Empty = `$SSH_AUTH_SOCK`. Passed to hisn supervisor-side only, never into the session env. |

Existing keys keep their meaning and defaults for one release:
`ssh_signing` (`off|auto|<path>`) still works and maps onto the same
resolution; `ssh_agent`/`ssh_keys` still gate plain agent forwarding.
`git_sign = "auto"` (or a set `ssh_key`) satisfies the
signing-requires-agent rule by itself — the config validator
(`config.go:3971`, `hisnGitSetup`) accepts either the old
`ssh_agent = true` or the new self-activation inputs, so a user needs
one coherent setup, not both. Precedence when several are set:
explicit `ssh_key` > repo `user.signingkey` > `ssh_signing` path >
off. Documented in `docs/configuration.md` with `config.example.json`
(CI config-doc check enforces it).

### 7.2 Validation (all host-side, all before any session)

In `HisnConfig` validation (`internal/config`) plus
`hisnGitSetup`:

- `git_sign` must be `""`, `"off"`, or `"auto"`; anything else is a
  config error naming the key.
- `ssh_key` as a path must end in `.pub` and the file must contain a
  single OpenSSH public-key line matching the existing `pubKeyRe`
  (`gitconfig.go:24`). **Private keys are rejected, never read past
  the check:** content (or a `key::` literal) matching private-key
  material (`BEGIN … PRIVATE KEY`, `openssh-key-v1` magic) or failing
  `pubKeyRe` is refused with "ssh_key must be a .pub public key".
  A path without the `.pub` suffix is refused even if it exists —
  the resolver never opens a private-key-shaped path to look for a
  sibling, except the one established case below.
- Repo-resolution case: when the repo's `user.signingkey` names a
  private path, resolution requires its `.pub` sibling (existing
  `ResolveRepoSigning` behaviour) and reads only the sibling. The
  private file's bytes are never read by Wakil; loading it into the
  agent stays the user's `ssh-add` (see §7.3).
- `ssh_agent_socket`, when set, must be an absolute path to an
  existing socket (`os.Stat` + `ModeSocket`, the `preflightSSHAgent`
  shape, generalised). `SSH_AUTH_SOCK` remains reserved in
  `env_pass` (`config.go:4003`) and the new socket path is likewise
  never copied into `EnvSet` or per-exec env — it reaches hisn only
  as the supervisor-side `--ssh-agent-socket` argument
  (`cmd.go` spawn env gains the explicit socket when configured,
  instead of relying solely on inherited `SSH_AUTH_SOCK`).

### 7.3 Host resolution and activation

`hisnGitSetup` gains a self-activation branch:

1. Read identity/key intent on the host with the repo as cwd
   (existing machinery): `exec.HostIdentity` for
   `user.name`/`user.email` (overridable by the new CLI flags, §7.4),
   `exec.ResolveRepoSigning` for `commit.gpgsign`/`user.signingkey`.
   Repo-local config wins over global, exactly as a host commit —
   unchanged rule.
2. `git_sign = "auto"`: signing is required iff the repo's effective
   `commit.gpgsign` is true. Not required → no signing injected, no
   error (the session is simply unsigned, as today). Required →
   resolve the public key (explicit `ssh_key`, else repo key + `.pub`
   sibling), fingerprint it (`PublicKeyLineFingerprint`), and require
   the host agent (configured socket or `SSH_AUTH_SOCK`) to hold it
   (`AgentHoldsFingerprint` against that socket). If the agent does
   not hold it, fail the plan naming the exact `ssh-add` command —
   **Wakil does not load the private key itself in the new path**:
   self-activation means hisn activates signing in-session once the
   agent can sign; it never means Wakil handles private material.
   (Today's `AgentAddKey` fallback for `ssh_signing` stays behind the
   old key for one release, then is removed with it — noted in §9.)
3. Activation inputs to hisn: passed via native CLI flags to `hisn run`:
   `--git-sign`, `--ssh-key <spec>`, `--ssh-agent-socket <path>`,
   `--git-user-name`, and `--git-user-email`. Zero clobbering of `.git/config`
   or host keys; the supervisor proxies the socket and enforces the key.
   Named profiles refuse identity/signing (`prepareLaunch`) as today.
4. Seat-role gate (0.6.7) is untouched: seat-less sessions sign,
   observer seats refuse — the integration assertion from the 0.6.7
   plan carries over verbatim against 0.7.2.

### 7.4 CLI flags

Registered beside `--ssh-signing` in `internal/config` flag setup
(`config.go:2448` family), bound to the `sandbox.hisn` fields:

| Flag | Binds to | Values |
|---|---|---|
| `--git-sign` | `sandbox.hisn.git_sign` | `off` \| `auto` |
| `--ssh-key` | `sandbox.hisn.ssh_key` | path to a `.pub` file, or `key::…` literal |
| `--ssh-agent-socket` | `sandbox.hisn.ssh_agent_socket` | absolute socket path |
| `--git-user-name` | `sandbox.hisn.git_identity_name` | free text (validated by `ValidateGitIdentity`) |
| `--git-user-email` | `sandbox.hisn.git_identity_email` | free text (same validation) |

`--git-user-name`/`--git-user-email` are new flag spellings for the
existing identity fields (the `init` flow already collects them);
`--help` text states the private key never enters the sandbox, mirroring
`--ssh-signing`'s current wording. The sentinel-default hiding table
(`config.go:1700`) gains the new flag names so secrets are never echoed
as defaults.

Tests: config-validation table (bad `git_sign`; `ssh_key` private path,
`.pub`-missing sibling, private-key content, `key::` private literal —
each refused, and a recording read-wrapper proves the private file's
bytes were never read); resolution table (repo requires signing +
agent holds key → activated; agent lacks key → plan fails naming
`ssh-add`, no `AgentAddKey` call in the new path); fake captures
`--ssh-agent-socket` on the supervisor command when configured and
asserts the path appears in no session env/profile env-pass;
integration signing test (`TestIntegrationSSHAgentForwarded` lineage)
re-run green against real 0.7.2 with `git_sign = "auto"`.

## 8. Sessioninfo liveness telemetry

Why: the ctl watchdog (`exec.go:696`, `waitIdleCap` 90 s) probes
`sessioninfo` to decide live vs lost, and today the reply gives it
only the live exec_id list (`ctl.Client.LiveExecs`,
`ctl/ctl.go:276`). hisn 0.7.2 enriches `sessioninfo` with liveness
telemetry: `active_exec_count`, `oldest_exec_age_s`,
`supervisor_uptime_s`, and per-detached-exec `age_s`. That turns the
watchdog's binary verdict into an explainable one ("lost: 0 active
execs, supervisor up 41 s") and gives detached bookkeeping a real age
instead of Wakil's own clock arithmetic.

Design:

1. **Capture the shape first (block 0).** Record a real 0.7.2
   `sessioninfo` reply (live session, one plain exec, one detached
   exec) and pin exact keys/types for the four fields. Parsers are
   additive and tolerant: unknown fields ignored, the four telemetry
   fields optional (an older-shaped reply still parses — telemetry
   never gates the verdict).
2. **API:** add `ctl.SessionInfo` returning a struct
   `{ExecIDs []string, ActiveExecCount *int, OldestExecAgeS *float64,
   SupervisorUptimeS *float64, Detached []DetachedExecInfo{ExecID,
   AgeS}}`; `LiveExecs` becomes a thin wrapper (existing callers
   unchanged). The 16 MiB line cap and observer-op semantics stay.
3. **Watchdog use is diagnostic only.** The lost verdict still keys on
   exec_id membership (absent from the list → lost), never on the
   counters: a reply with `active_exec_count > 0` that omits our id is
   still lost, and a probe error is still "unknown", never death. What
   changes is the diag line: when the watchdog gives up, it logs the
   telemetry snapshot (counts/ages/uptime) beside the Lost outcome;
   `LostExecs()` summaries gain the same suffix. No new signal is ever
   sent because of telemetry.
4. **Detached age:** detached status surfaces (§2 of the detached
   design) may prefer hisn's `age_s` over locally computed duration
   when present; local start times remain the fallback and the durable
   record is unchanged. No wire change to the detached verbs.
5. **`TestCtlWaitIdleWithoutExitReturnsLost` verification:** the test
   (`ctl_wait_idle_test.go:31`) must pass unchanged in verdicts
   (wedged exec Lost, healthy execs code 3) with the fake now emitting
   telemetry fields (`active_exec_count` etc. in its `sessioninfo`
   replies, `fake_control_test.go:155`). Add assertions: fake reports
   count 0 + our id absent → still Lost with telemetry in the diag
   capture; fake reports count 3 + oldest age → silent-live sibling
   tests (`TestCtlWaitIdleSilentLiveExecNotStopped` family) still pass
   and no kill is issued. The real-hisn silent-live integration test
   (`integration_silent_live_test.go`) runs against 0.7.2 as the
   on-testbed proof, per §10. This closes (or, if the race the backlog
   names shows up, explicitly re-records) the 0.8.18 open item: whether
   the "lost" verdict crosses the normal-exit window, settled against
   the real supervisor rather than the fake.

## 9. Backlog and docs cleanup matrix

| Source | Item | Disposition in 0.7.2 |
|---|---|---|
| `docs/backlog.md` §0.8.20 | hisn 0.7.1 does not free names on stop/kill; generation scheme stays | **Resolved by §3** (0.7.2 immediate release, measured in block 0). Mark resolved with plan citation; generation naming recorded as history. |
| `docs/backlog.md` §0.8.19 | 0.7.1 update session must check name freeing and decide cleanup | **Resolved by §3 + §4.** This plan is that session. |
| `docs/backlog.md` §0.8.15 | "hisn could offer a prune scoped to the caller's runtime root" | **Resolved by §4** (scoped prune behind 0700/prefix guards). |
| `docs/backlog.md` §0.8.18 | sessioninfo liveness verdict depends on 0.6.7 `supervisor.rs` listing; `TestCtlWaitIdleWithoutExitReturnsLost` needs hisn-side confirmation | **Updated by §8:** verdict rule unchanged, telemetry added; testbed confirmation either closes it or re-records the residual race as a named risk — never silently dropped. |
| `docs/backlog.md` Background writers | Masks inside private workspaces; mask alias bypass audit (hisn applies masks after workspace/toolchain mounts) | **Not resolved by this bump.** §6 (`strict_masks` + Lstat filter) removes the absent-mask failure, not the alias question. Both entries stay open, with a pointer that strict mode now alarms on absent masks; the writer-filter interaction is noted on the first entry. |
| `docs/follow-ups.md` hisn 0.3.1 N1/N4/N7 etc. | mask rename vs mask; network-mode confirmation; kvr peer-credential check | Stay open as written. N7 gains a note: §5 moves the default socket into the workspace, so the peer-cred/symlink-swap window is now the primary-mode window — `GuardKVRSocket` remains the mitigation until SO_PEERCRED lands. |
| `docs/follow-ups.md` Sandbox (hisn) A.9 | `buildPolicy` configurability | Unchanged, except `strict_masks` itself is not user-configurable (it follows the mask list, §6) — one line added. |
| `docs/sandbox-backends.md` | Floor mentions (`>= 0.6.7` at `:7,20,25-26,222,252,1027-1030`); "Wakil never prunes" passages; generation-name explanation; signing setup section; limits/gpu feature gates (`:711-712,742+`) | Floor → `>= 0.7.2` where it states the current minimum (example outputs at `:25-26` re-rendered); `0.7.0`/`0.7.1` feature-introduction wording for limits/gpu stays (history, not floor). New subsections: incarnation-bound stop (§2), stable names (§3), scoped prune replacing every "never prunes" claim (§4), sandbox runtime vs KVR socket (§5), `strict_masks` (§6), self-activating signing fields/flags (§7), sessioninfo telemetry (§8). |
| `docs/configuration.md` + `config.example.json` | `sandbox.hisn.*` table; CLI flag table | New rows for `git_sign`, `ssh_key`, `ssh_agent_socket` and flags `--git-sign`, `--ssh-key`, `--ssh-agent-socket`, `--git-user-name`, `--git-user-email` (§7.4); `ssh_agent` row's "caller-socket flag is not used" sentence is rewritten (0.7.2 adopts it supervisor-side). Enforced by `scripts/check_config_docs.sh`. |
| `AGENTS.md:16,41,108` | floor reference; installer/hour `HISN_VERSION` must equal `MinVersion`; "never run `hisn ls --prune`" discipline | Floor → 0.7.2; §4's scoped-only rewrite of the prune rule (unscoped remains forbidden absolutely). |
| `CHANGELOG.md` | — | New `[Unreleased]` entry: floor 0.7.2 + why (the five behaviours), the `install.sh` PATH-shadow upgrade note (§1), no wire/protocol break claimed beyond what block 0 captures. Released history untouched. |
| `README.md`, `docs/README.md` | hisn floor mentions (0.6.7 plan listed `:36` / `docs/README.md:25`) | → 0.7.2 where they state the current minimum. |

## 10. Test matrix and risks

### Blocks (one signed commit per block, failing test first)

0. **Capture/pre-probe (no product code).** Download the three 0.7.2
   assets + `SHA256SUMS` to `.tmp/hisn-0.7.2/`, `sha256sum -c` all
   three; record `--version`, `capabilities --json`,
   `stop`/`kill --help` + incarnation source and
   `E_INCARNATION_MISMATCH` bytes, name-release probes (§3 gate),
   scoped-prune flags, a live `sessioninfo` reply (§8), `strict_masks`
   validation, `[ssh]` self-activation schema, and the
   `/run/hisn/runtime` tmpfs facts — all under an isolated `0700`
   `XDG_RUNTIME_DIR` in `.tmp/`, never the live runtime dir, never an
   unscoped prune. Every later block's fixtures come from this capture.
1. **Floor bump (§1):** red refusal tests → pin + Dockerfile/installer/
   CI/host_verify/capture-script/CONTRIBUTING sweeps → green.
2. **Incarnation stop/kill + stable names (§2, §3):** fake support,
   helper, mismatch-as-superseded, generation removal, leftover
   recognition.
3. **Scoped prune + KVR boundary (§4, §5):** guarded helper, Reconcile
   and stop wiring, `planKVR` default path move.
4. **Strict masks (§6):** schema field, `existingMasks` in both
   builders, goldens.
5. **Self-activating signing (§7):** config fields/flags, validation,
   resolution branch, supervisor socket plumbing.
6. **Sessioninfo telemetry (§8):** parser, watchdog diag, fake fields,
   `TestCtlWaitIdleWithoutExitReturnsLost` re-verification.
7. **Docs/backlog/CHANGELOG (§9)** plus AGENTS.md rule rewrite.
   `docs/configuration.md`/`config.example.json` rows land with block 5
   (the keys' own block), not deferred to here.

### Local gates — local unit/mock tests (every block; full set before push)

- `gofmt -l` clean on `cmd internal`; `go vet ./...`;
  `golangci-lint run` (pinned v2.15.0); `deadcode -test ./...`.
- `go test ./...` and `go test -race ./internal/sandbox/...`;
  hisn package with `-race -count=2` on the touched areas.
- Config-doc consistency when §7 keys land:
  `sh scripts/check_config_docs.sh`.
- Coverage floors when agent/tools/exec/proxy areas are touched
  (`scripts/check_coverage.sh`) — expected: untouched.
- Shell changes linted where available (`shellcheck -s sh install.sh`
  is a CI gate; `host_verify.sh` edits follow its existing style).
- **Darwin vet (Darwin cross-compile):** `GOOS=darwin GOARCH=amd64 go vet ./...`
  and `GOOS=darwin GOARCH=arm64 go vet ./...`. New code must stay
  portable: the prune guard uses `os.Lstat`/`Mode()` only (no `/proc`
  assumptions), incarnation plumbing is argv-only, and no Linux-only
  syscalls are added outside existing platform files.

### Testbed verification (192.168.1.213)

Via `scripts/remote_test.sh` / `scripts/host_verify.sh` (the
`hisn-floor` + `real-hisn` legs pick up 0.7.2 from the constant after
block 1):

- `sha256sum -c` of all three captured assets on the testbed before
  any run; `WAKIL_HISN_BIN` points at the captured gnu binary,
  `WAKIL_HISN_REQUIRE=1` so a preflight failure is a failure, not a
  skip.
- Real-hisn integration suite green against 0.7.2, including the
  inverted generation-name test (§3), scoped-prune recovery (§4),
  staging round-trip (§5), masked-session start (§6), signing (§7),
  and silent-live sessioninfo probe (§8) — per-test PASS/SKIP/FAIL
  reported with the exact command. Session tests that skip on the
  `hisn check` gate are reported as unverified, never covered-implied.
- aarch64/musl: hash-verified in capture and exercised by CI's
  multi-arch installer legs; not executed on the testbed (x86_64 gnu)
  — stated, not assumed.

### Risks

1. **Floor bump strands 0.7.1 users.** Preflight refuses < 0.7.2 with
   found+required+reason; the installer drops 0.7.2 into the prefix
   but an older PATH hisn shadows it. Mitigation is the CHANGELOG
   upgrade note (§1) and the refusal wording — no fallback backend, by
   the standing rule.
2. **Immediate name release is a measured behaviour, not a promise.**
   Block 0's probe gates §3; a stop that releases the name while its
   directory is still transitional would race the next start's
   name check into `ErrSessionInUse` (safe-side failure, retryable by
   the user) — the probe covers stop→immediate-restart explicitly.
3. **Incarnation source/shape surprises.** If 0.7.2 exposes the
   incarnation only where Wakil cannot reach it at `Reconcile` time
   (record persistence, §2.2), the fallback keeps today's
   verify-before-stop flow — degraded to current safety, never below.
   `E_INCARNATION_MISMATCH` matching keys on the code token; a wording
   change in prose does not break it, a code rename fails the captured
   fixture loudly.
4. **Scoped prune guard bypass.** Symlinked runtime root or mode creep
   (`0755`) must skip, not prune: `Lstat` + exact `0700` + diag line.
   Prefix discipline is the second wall — an empty prefix is refused
   by the helper itself even if a future caller passes one.
5. **`strict_masks` filtering drops typo'd masks silently.** An absent
   path is indistinguishable from a typo at render time; that is the
   accepted trade (§6.4) for optional masks. Non-`NotExist` `Lstat`
   errors fail closed, and the declared list still drives trust
   hashing, so a typo'd mask still forces re-trust when fixed.
6. **KVR socket move costs two things:** per-process isolation on one
   workspace (now `ErrKVRInUse` → staging off for the second process)
   and the 108-byte path ceiling on deep workspaces (staging off with
   the length — never a fallback into the sandbox-private runtime dir
   the host cannot dial).
7. **Self-activation expands the signing surface.** The socket path
   and key fingerprint are host metadata; both stay supervisor-side /
   allowlist-only, the private key is never read (§7.2 test proves
   it), and `git_sign = "auto"` still requires the repo itself to
   demand signing. Old `ssh_signing` + `AgentAddKey` path is removed
   after one release only if §7 usage proves out — removal is its own
   future block, not silent.
8. **Telemetry temptation.** Counters must never become verdicts
   (§8.3): the membership rule that `TestCtlWaitIdleWithoutExitReturnsLost`
   pins is the safety property; telemetry only explains it.
9. **TOCTOU residuals** (accepted, named): mask deleted between filter
   and start (§6.4); id reuse inside one CLI round trip on the
   no-incarnation fallback (§2.5) — narrowed to named/pre-upgrade
   sessions only.
10. **Testbed is one arch.** aarch64/musl pins are checksum-proven and
    CI-exercised, not run here; any arch-specific 0.7.2 surprise would
    surface as an installer-leg failure, which is the designed tripwire.
