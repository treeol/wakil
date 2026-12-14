# docs/backlog.md — consolidated open points, 0.8.15–0.8.19 (GPU test results in docs/gpu.md)

One line per open point, with the plan file:line where it was recorded.
The source plan files are unchanged; this file only collects what they
leaves open. Lines are short on purpose — the full context lives in the
cited plan.

## Background writers

- hisn: enforce masks inside private workspaces. Wakil currently excludes live masked content from the private copy and rejects changes to masked paths; the private hisn profile does not hide writer-created entries at those names.
- hisn: masks bypassable when the workspace lies under a default host bind. Audit aliases in the main-session mount policy: hisn v0.6.7 applies masks after the workspace and toolchain mounts, at the declared destination, so a default bind does not itself defeat a same-path mask. Verify that a separate mount alias cannot expose the same bytes. Main-session policy is unchanged; no main-session bypass was demonstrated here.
- host_verify: check checkout and TMPDIR path length up front and fail with a clear message. **RESOLVED in v0.8.29** — `hv_path_length_check` in `scripts/host_verify_hisn.sh` runs as step `1b` (`path-length`) in `scripts/host_verify.sh` and fails early with a clear diagnostic naming the offending path and Linux's 107-byte `sockaddr_un` limit.

## 0.8.26 Block 4 verdicts

- **ROCm image hipcc/hipconfig + PATH — NOT PROVEN, REVERTED in Mashūra review (v0.8.26).** The Dockerfile.rocm hipcc COPY block shipped unproven (docker daemon down here) and was reverted to v0.8.25 state. Still needs one build on a host with the daemon up, then `docker run --rm <image> ls /opt/rocm/core-10.2/bin` to list hipcc/hipconfig. The ABI-scan must cover clang-20 too, and the closure needs a compile proof, not just `test -x`.
- Detached negative-deadline robustness (v0.8.26): **RESOLVED in v0.8.29** — `runDetachedShellWithDeadline` guards `deadline > 0` before arming `time.NewTimer` (leaving `timerCh` nil when non-positive), pinned by `TestRunDetachedShellWithDeadline_NonPositiveDeadlineBlocksUntilDone`.
- Docker TMPDIR persistence (v0.8.26): **RESOLVED in v0.8.27** — Docker sessions now get a per-session TMPDIR subdirectory under `~/.wakil/sandbox-home/tmp/<sessionID>`, removed when the session ends normally. The parent directory `~/.wakil/sandbox-home/tmp` still exists (it is the parent for per-session subdirs). A crashed/killed Wakil process may leave orphaned subdirectories; they are not auto-swept at startup. Stable repo-map files under the toolcache root accumulate one per outline state (small, bounded by repo changes; sweep policy is a separate decision).
- Notices in other text — NOT REPRODUCED (v0.8.26). The async-results notice and the Mashūra panel cost line both go through the session-note path on their own line; pinned by `TestScreenAsyncNoticeOnOwnLine` (`internal/tui/async_notice_screen_test.go`) and `TestScreenCostLineWhileToolOutputExpanded` (`internal/tui/async_notice_screen_0811_test.go`), both passing.
- Same mid-turn collapse line repeated — NOT REPRODUCED (v0.8.26). `emitCollapseNotice` (`internal/agent/collapse.go`) is called once per collapse (three emit sites, one per collapse); no emitter duplicates. The live duplication needs a live session to reproduce and was not seen in code.
- Lost Enter at startup — NOT REPRODUCED (v0.8.26). No code evidence found in the textarea/focus path.
- /auto Mashūra prompt bug — NOT REPRODUCED (v0.8.26). Documented behavior: Mashūra calls are NOT suspended under /auto (`SuspendAuto`, `internal/agent/commands.go`) — opting into /auto covers counsel calls the same way headless --auto does; the ⚡ auto note announces the panel before the call. No contradiction found.
- Copying text out over SSH — CAUSE FOUND (v0.8.26). Mouse cell-motion reporting is on (`cmd/wakil/main.go`: `tea.WithMouseCellMotion`), so the app captures the mouse and the terminal cannot select on its own. Fix: `alt+t` toggles terminal-selection mode (`nativeSel`, `tea.DisableMouse` in `tui_copy.go`) so the terminal's native click-drag selection works; OSC 52 also works (`clipboardMode` config: auto/native/osc52).
- Capture script fail-fast: **RESOLVED in v0.8.29** — `scripts/capture_hisn_detached_shapes.sh` checks `session-start`, `exec-start`, and `exec-start-2` exit codes/output and prints captured `hisn` stderr/stdout before exiting 1 instead of crashing with Python `JSONDecodeError`.

## 0.8.26

- Style guides and the roles hint prefix stability: **RESOLVED for style guides** — dynamic style guidance now attaches to the trailing user turn (or appends a transient trailing user message mid-tool-loop) so mid-session/mid-turn language activation never shifts or invalidates the cached prefix (`internal/agent/styleguides.go`, `TestStyleGuidePrefixStability`); session-stable `rolesActiveHint` stays at index 1.
- Mashūra plan review re-sends the whole plan file: proposal — store a hash/anchor of previously-reviewed plan content alongside the review record (`workflow.HashPlanSection` already exists for stale detection) and send only the new section or a diff via the existing `path_ranges`/`commit_range` briefing machinery. Design decision (prior-review state tracking), not built in v0.8.26. `docs/plans/cleanup-0.8.26.md` Block 5.3.
- Main ends its turn although it has named the next step: **confirmed no turn-loop defect** (`internal/agent/turn_phases.go:571-591`, `idle_wake.go`, `docs/plans/cleanup-0.8.26.md:420-436`) — remains a backlog proposal for a bounded, machine-readable continuation trigger (no keyword-guessing loop).
- Block 7 races — NOT REPRODUCED (v0.8.26 continuation, the NAMED tests). `TestStrugglePathThroughRealStartup` (`internal/wiring/startup_struggle_test.go`): `go test -race -count=20 ./internal/wiring/ -run TestStrugglePathThroughRealStartup` → ok 21.350s, zero races. Code-read note: the test drives BootstrapTUI with a mutex-guarded event sink and a fake transport; the earlier cited `TestStrugglePathEndToEndAtEveryLevel` was the wrong test. `TestIntegrationOpenNetwork` (`internal/sandbox/hisn/integration_test.go`): on the .213 testbed, `remote_test.sh go-test '-race -count=20 -run TestIntegrationOpenNetwork ./internal/sandbox/hisn/'` → ok 83.315s, remote rc=0, zero FAIL lines. Code-read note: the accept-then-EOF handshake is bounded by `cdpConnectAttempts = 3` (`internal/browser/lifecycle.go:203`, v0.8.25); each retry spawns a fresh tunnel forwarder. No retry loop, no skip, no known_flaky entry added.
- Agent test suite wall-clock: 4 slow watchdog/reaper tests in `internal/agent/auto_bg_async_test.go` (previously ~62s combined) now use per-`App` `shellDetachTimeout` / `watchdogGrace` overrides (~4.4s combined).

## 0.8.25

- Reader: empty output fell back to the raw result in 2 of 4 reported live smoke calls; investigate why those calls returned no output.
- Writer: a live `/model writer off` reportedly left main without direct write/edit tools; four scripted cases pass and the live issue has not been reproduced. `docs/plans/roles-followups-handover.md:71`.
- A/B summary: round numbers consistently, don't flag “reader never fired” on writer-only tasks, and show comparable cost ratios for all role arms. `scripts/ab-roles.sh` received no external review for v0.8.25.
- Deferred — Block 7: measure the fixed base context per request and identify potential reductions. `docs/plans/roles-followups.md:129`.
- Deferred — Block 8: commits made inside the sandbox show as Unverified on GitHub. **RESOLVED in hisn 0.7.2** — native `--git-sign` self-activation via `sandbox.hisn.git_sign` passes `--git-sign`, `--ssh-key`, and git identity via `GIT_CONFIG_*`.

- Security (present in released versions): **RESOLVED in v0.8.26** — named subagent endpoints and named context-prune raters now use `EndpointCredentialHeader(ep)` for non-main endpoints (keeping `AuthHeaderFor` only for the live main target, pinned by `internal/agent/credb2_test.go`).

## 0.8.30 follow-ups (non-blocking from release review)

- Google endpoint intermittent backend errors: 90s Google `ResponseHeaderTimeout` (`internal/wiring/bootstrap.go`) and secret-free `diag.Printf` phase/elapsed/chunks/bytes logging (`internal/proxy/google_stream.go`) landed in v0.8.31. Generalized across endpoints to reasoning-aware configurations (Google, o1/o3, R1, thinking models, or reasoning budget/effort settings receiving 90s, while standard non-reasoning endpoints retain 30s via `newHTTPClientForEndpoint` in `internal/wiring/bootstrap.go`).
- Fast confabulated "Done!" turns on Gemini (and other fast models): immediate mitigations landed in v0.8.31 (`GoogleFunctionResponse` sends `{"error": ...}` for `ERROR:` tool results, and `streamTurn` logs turn stats to `diag`). Added `edits=%d` tracking (checking `result.ok`) to turn diagnostic logging in `streamTurn`, and updated TUI `commitToolTrailSummary` to visibly flag all-failed tool call sequences (`— all failed`) so tool failures are not obscured.
- Google AI Studio tool schemas (`internal/proxy/google_wire.go`): add a deterministic tool-schema sanitizer if live MCP/built-in schemas trip Gemini validation (maxOutputTokens bump + `OutputTokenLimit` clamping, `json.RawMessage` `GoogleFunctionCall.Args`, `WAKIL_DEBUG_REQUESTS` panel capture, `orregistry` Gemini pricing fallback, `ThoughtSignature`/`SyntheticID` session round-trip test, and `wakil init` ZDR/region warning test all landed in v0.8.31).

## 0.8.29 follow-ups (non-blocking from release review)

- **RESOLVED**: reader digest spill-marker heuristic anchored to real marker shapes (`containsSpillMarker` in `internal/agent/reader.go` + `read_with_reader.go`), non-git writer rollback removes newly created empty dirs while preserving pre-existing empty dirs and checks unlink errors before `WriteFileBytes` (`internal/agent/writer.go`), failing-cleanup `applyWriterChanges` test added (`internal/agent/writer_rollback_test.go`), `hv_path_length_check` uses strict `LC_ALL=C` byte counting (`scripts/host_verify_hisn.sh`), and `capture_hisn_detached_shapes.sh` validates JSON stdout cleanly on `hisn exec --detach`.

## 0.8.24

- Cost: report the fixed base context per request in tokens (system prompt + tool definitions) in `runs.jsonl`/`summary.md`. Measured on the 2026-12-05 rubin smoke the per-request floor dominates: both arms spend ~$0.06 for ~95–117k input tokens because every request resends the base context (reader does not reduce it; it only replaces the tool-result payload). Per-role cached/uncached input tokens (a170689e) let the next check show what the reader really saves in money. Also worth measuring: base context is resent per request — caching policy per provider determines how much of the bill is avoidable.

- Reader: parent-facing subagent summaries bypass condensation (they are already structured digests). Subagent tool results are condensed when `roles.reader.subagents` is `true` (the default, v0.8.25+); set it to `false` to keep subagent results raw. Evaluate per-child budgets and raw-reference isolation separately; widening the main-agent allowlist does not change this.

- Reader: evaluate a per-turn aggregate trigger for many individually small tool results. The rubin `long-read` smoke had 60 fixture files and reported about 111k main input tokens per arm (cumulative across requests, not 111k bytes of raw results). The current trigger is per eligible result (`internal/agent/reader.go:98–141`); compare an aggregate trigger against pass rate, cost, and raw-evidence recovery before changing it.

## 0.8.22

- `TestHostProcessOwnershipNeedsMarker` (`internal/browser/session_test.go:258`) failed once on PR CI (run `47294711916`, `feat/0.8.21-gpu` branch) and passed on rerun. Not in `known_flaky.txt` (not added per release rules). The failure is a CI timing issue on shared runners, not a product regression. `docs/plans/0.8.21-gpu.md`.

## 0.8.20

- hisn 0.7.1 verified on the testbed: `hisn-0.7.1 capabilities --json` reports `gpu-rocm: available=true`, `session-limits: available=true`. **RESOLVED in hisn 0.7.2** — `--incarnation` on `stop`/`kill` guards against recycled session name matching, and stable session names are retained without generation suffixing.
- DONE (2026-12-03, smaragd): real GPU test on a GPU host — `docs/gpu.md`, `docs/plans/gpu-smaragd-test.md`. The testbed (no GPU) round verified only the clear `E_GPU_UNAVAILABLE` error; the smaragd round verified device visibility and the trust-boundary deny direction on real hardware, with follow-ups below. `docs/plans/hisn-0.7.1.md` §"Open risks".
- Finding (2026-12-03, smaragd test): **kernel-surface double gate** — **RESOLVED in v0.8.21 F1** (`checkAck` in `internal/sandbox/hisn/risk.go:50-59` exempts `gpu:rocm` from the ack mechanism when GPU is effectively approved and recomputes the acknowledged label over remaining capabilities).
- Finding (2026-12-03, smaragd test): **`network_mode "none"` with GPU** — repro: `sandbox.hisn.network_mode: "none"` + GPU case → `executor error: hisn backend: sandbox.hisn.network_mode "none": want "host" or "open"` at `internal/sandbox/hisn/backend.go:373` (Wakil config validator: `host`/`open`/`""` only). The earlier-quoted "session network_mode none is not allowed when the workspace requests a GPU" string does not exist in Wakil 0.8.20 or hisn 0.7.1 (binary `strings` searched) — misremembered paraphrase. Matrix ran with `network_mode: "open"`. `docs/plans/gpu-smaragd-test.md` §5 Finding 2, `docs/gpu.md`.
- Finding (2026-12-03, smaragd test): **`defaultConfigPath` ignores `XDG_CONFIG_HOME`** — **RESOLVED in v0.8.21 F3** (`defaultConfigPath` in `internal/config/config.go:2054` honors `XDG_CONFIG_HOME`; order is `WAKIL_CONFIG > XDG_CONFIG_HOME > ~/.config`).
- Finding (2026-12-03, smaragd test): **unpinned dev sandbox image** — dev build warns `unpinned dev sandbox image (wakil-dev)`; GPU cases ran in `wakil-dev` (no ROCm userspace), not the pinned release image. Results are for that image. `docs/gpu.md`.
- Finding (2026-12-03, smaragd test, C2 unanimous): GPU compute unproven — **recommend (A) a separate opt-in ROCm sandbox image**, pinned by digest, named in `.wakil/sandbox.json` and covered by the same GPU approval + hash; **reject (B)** read-only host `/opt/rocm` mount (no host `/opt/rocm`; distro/glibc mismatch). Optional (C): probe a PyTorch-ROCm venv (bundles its own libs) once, not a substitute for (A). Also enforcements: check sysfs topology (`/sys/class/kfd/kfd/topology` — not run in this test) + one real `rocminfo`/HIP job in the ROCm image before claiming compute works; VRAM pre-check should cover `renderD129` too (this test checked `renderD128` only); record preflight outputs (`getenforce`, `getfacl`, `rpm -qa | grep -iE 'rocm|hip'`, `ls /opt/rocm`); add a Wakil-level `renderD999` fail-closed case (hisn-level f0 exists); add a docker-fallback assertion (user is in `docker`, so assert no `--device` fallback); add an in-session tampering / approval-store-read test. `docs/gpu.md`, `docs/plans/gpu-smaragd-test.md` §3.
- Finding (2026-12-03, smaragd test): **hisn runtime dir mode 0700** — `isol/runtime/hisn` 0755 → `hisn: session failed to start: … must be mode 0700`. `chmod 0700` required before session start. `docs/gpu.md`.

## 0.8.19

- hisn 0.6.7 never frees a session name on `stop` or `kill`. **RESOLVED in hisn 0.7.2** — `--incarnation` on `stop`/`kill` (E_INCARNATION_MISMATCH rc=125) and scoped `--runtime-root` prune free names cleanly.

## 0.8.15

- The socket-dir shape depends on hisn 0.6.7 exposing a workspace subdir to services (the fake and integration tests verify it on the testbed; nothing is guessed). `docs/plans/0.8.15.md:502-506`.
- `XDG_RUNTIME_DIR` inside the sandbox is hisn-computed; if unset, the fallback `/tmp/wakil-$UID` is private (`backend.go:369`), so the runtime-dir half of Block 2 depends on hisn exposing the chosen dir. `docs/plans/0.8.15.md:507-512`.
- `allowed_signers` travels via `GIT_CONFIG_*` env (public, one line, verified); if `%G?` still SKIPs it is reported as SKIP with the reason, never pulling private material. `docs/plans/0.8.15.md:513-517`.
- Go 1.27.4 may flag new vet/lint findings (deadcode, govulncheck stdlib baseline, golangci-lint built with an older Go); they are fixed in Block 3, not waived; the Dockerfile digest must be the multi-arch index digest and the tag must exist. `docs/plans/0.8.15.md:518-524`.
- `do_capture` does not pass `remote_env`, so it sets no `GOMODCACHE`; go inside the capture script would land the toolchain in `~/go`, outside the allowed tree (checked before Block 5). `docs/plans/0.8.15.md:525-528`.
- `TestSelectionWheelMidDrag` may be a genuine flaky under `-race` load; a flaky entry requires the CI failure log line plus a reproduction. `docs/plans/0.8.15.md:529-531`.
- Gate cost: sequential gates are long; each is bounded by `-p 2` and a timeout, never overlapping; the first full `host_verify` runs only after Block 2 so the TMPDIR socket problem cannot produce spurious failures. `docs/plans/0.8.15.md:532-535`.
- hisn could offer a prune scoped to the caller's runtime root. **RESOLVED in hisn 0.7.2** — `hisn ls --prune --runtime-root <dir> --name-prefix <prefix>` runs on session startup/recovery and clean shutdown.

## 0.8.16

- The `internal/trace` writer's partial-write handling may have been masked by go1.26.11's signal handling; go1.27.4 makes it consistent. `docs/plans/0.8.16.md:110-111`.
- The release guard job uses the GitHub API with `GITHUB_TOKEN`; it needs the `actions: read` and `checks: read` permissions. `docs/plans/0.8.16.md:112-113`.

## 0.8.17

- Go toolchain: `Dockerfile`/`AGENTS.md` v2.11.1 lint pins are out of scope (noted as an open point). `docs/plans/0.8.17.md:129` (row 5).
- The harness must install the pinned golangci-lint user-local under `/home/valon/wakil/bin` (the item shipped in 0.8.17; re-confirm the pin version matches everywhere). `docs/plans/0.8.17.md:89`.
- Last-measurement review is an open point (A.10). `docs/plans/0.8.17.md:301`.
- A.10 open points (the section's list; per-item state is in the plan). `docs/plans/0.8.17.md:317`.
- `/mashura level` as a literal subcommand (e.g. `/mashura level <level>`) is not implemented and not requested by any spec; the shipped semantics are `/mashura <level>` (if the operator wants the alias, it is one `case "level":` in `mashura_command.go`). `docs/plans/0.8.17.md:418`, `:493-496`.
- The burned v3 bench key remains in git history at `b8295798` (deleted from HEAD at 0.8.17, seed rotated, so it no longer scores); history is not rewritten. If the threat model includes repo-clone readers, that is an operator call. `docs/plans/0.8.17.md:497`.
- The v2.15.0 docker build has still not run (`[inferred — confirm]` in §A.11); the release's sandbox-image job is the first build of that digest. `docs/plans/0.8.17.md:499`.
- Rotated-total reading feature (the runner-side `180d467` commit): staying OUT of 0.8.17 on the operator's call, and the 0.8.17 plan carries it as a future-block candidate with no decision. `docs/plans/0.8.17.md:463-464`, `:748`.
- The smoke-build of the distros, the deferred docker-posts-mount gate, and the v2.15.0 docker image build were all unrun at 0.8.17 (first-run-of-that-digest, watch item, not a release blocker). `docs/plans/0.8.17.md:159` (Smoke/A.11 rows), `:491` (B8 note).

## 0.8.18

- The liveness probe's `sessioninfo` URL liveness verdict depends on hisn 0.6.7's `supervisor.rs:2415` listing every `exec_table` entry including plain ctl execs; a hisn change to that list would silently move probes to the "unknown" path. `docs/plans/0.8.18.md` (Block 1 plan, liveness rule) and Session 2 C1 (`:271` open risks).
- A fleet of quiet live execs probes once per `waitIdle` interval each; the 10 s bound limits each probe, not the aggregate rate. `docs/plans/0.8.18.md:271` (open risks).
- `TestCtlWaitIdleWithoutExitReturnsLost` (wedge test): whether the "lost" verdict crosses the normal-exit window needs hisn-side confirmation on the testbed (the fake holds the conn; the race is documented, not proven here). `docs/plans/0.8.18.md` Session 2 test list.

## Generic OAuth 2.0 (docs/plans/oauth2-auth.md)

- Provider-side token revocation on `wakil auth logout` (e.g. Google `https://oauth2.googleapis.com/revoke`).
- 401 Unauthorized proactive refresh recovery hook (invalidating token cache on 401 mid-session).
- Google Vertex AI / Cloud project quota header (`x-goog-user-project`) support for enterprise/workspace GCP accounts.
- OAuth credential resolution for auxiliary, Mashūra counsel, and subagent endpoints when switched to oauth mode.
- OS-level advisory locking (POSIX `flock` / Windows `LockFileEx`) migration for `auth.json.lock` cross-process synchronization (also addresses Windows `syscall.Kill` portability if Windows release targets are added).
- Port re-binding reservation window in manual loopback flow.
- Mid-session `/model` switching between `api_key` and `oauth` endpoints (re-attaching or clearing `proxy.Client.AuthSource`).
- Sandbox environment isolation pin-test verifying `WAKIL_AUTH` and `ClientSecretEnv` values do not leak into container/direct sandbox subprocesses.
- `wakil config show` Invariant I1 refinement: omit `oauth_profiles.*` rows when active endpoint is `api_key` unless explicitly requested.

## hisn 0.7.2 follow-ups (non-blocking from release review)

- hisn: sessioninfo extended exec counters and age telemetry integration in `ctl/ctl.go`.
- hisn: verify sandbox socket mount against potential `/run/hisn/runtime` tmpfs collision in customized deployments.
- hisn: dedicated CLI flag passthrough for `--git-sign`, `--ssh-key`, and `--ssh-agent-socket` on the root `wakil` binary.
- hisn: private hisn workspace mask enforcement for writer subagents (hiding writer-created files at masked names).
- hisn: mask alias audit across default host binds for foreign bind alias edge cases.

