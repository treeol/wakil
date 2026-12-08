# Release plan — Wakil v0.8.29 (patch)

Release `v0.8.29` · base `v0.8.28` / `d9d5ff1e` · branch `release/v0.8.29` · HEAD `4dc6c8bc` · 10 signed commits.

## What changed (by file group)

### Detached hisn execution & owner record hardening

Files: `internal/sandbox/backend.go`, `internal/sandbox/hisn/detached.go`, `internal/sandbox/hisn/session.go`, `internal/exec/detached_executor.go`, `internal/agent/detached_start.go`, `internal/agent/detached_resume.go`, `internal/agent/app.go`.

- Added additive `sandbox.DetachedSpecBackend` (`StartDetachedSpec`) and implemented it in `hisn.Backend` to validate and pass `--cwd` and sorted allowlisted `--env` flags (`GIT_CONFIG_*` signing env).
- `detachedExecutor.DetachedStart` now forwards `w.root` (including worktree roots) and `signingEnv()`, failing closed if signing env cannot be enforced.
- `detachedProbeStatus` wraps `sandbox.ErrDetachedLost` on session-ID mismatch so `detachedWaitLoop` terminates immediately instead of looping up to 24h.
- `bgEntry` records reaper outcome (`detachedExitCode`, `detachedExitKnown`, `detachedErr`) under `bgMu`; `readDetachedTail` returns `(string, int, error)` and uses the reaper outcome / surfaces `DetachedStatus` errors instead of reporting exit `0`; inline-finished paths always clean up `bgProcs`.
- `ResumeDetached` reattaches idempotently on transient `DetachedStatus` errors instead of marking live execs permanently `lost`.
- `runDetachedShellWithDeadline` guards `deadline > 0` before arming `time.NewTimer` so non-positive deadlines stay blocking instead of firing immediately.
- `hisn.hostnameFor`, `verifyInstance`, and `dirCarriesToken` guard against short/empty owner tokens (`len < 16`) to prevent slice panics and empty-substring false matches.

### Proxy SSE streaming & counsel usage/cleanup

Files: `internal/proxy/client.go`, `internal/proxy/transport.go`, `internal/counsel/oracle.go`.

- Added monotonic generation (`gen`) to `idleReader` so a stale `AfterFunc` timer callback cannot close a live SSE stream after `resetTimer()`.
- Preserved partial `Usage`, `Content`, `StatusCode`, and `SentBody` on error returns in `Client.exec` so `counsel/oracle.go` records billed partial-stream usage.
- Reset `usage.CacheWriteInPrompt = false` on each SSE usage chunk in `client.go` and `transport.go`.
- Removed a duplicated transport-endpoint block in `internal/counsel/oracle.go`.

### Writer rollback, background admission stop epoch & recovery

Files: `internal/agent/writer.go`, `internal/agent/writer_apply.go`, `internal/agent/writer_background.go`.

- `restoreGitTreeSnapshot` accumulates errors with `errors.Join` so a single failed `rm` no longer aborts remaining cleanup, `checkout-index`, or `.git/index`/`HEAD` restoration.
- `restoreFSWorkspaceSnapshot` enumerates paths without snapshot file/byte caps, unlinks symlinks replacing snapshotted regular files, removes newly created files/symlinks/empty dirs, and restores original file contents and modes with `errors.Join`.
- Added monotonic `epoch` to `parallelWriterState` so `startParallelWriter` rejects admissions that raced a completed `stopParallelWriters()`.
- Added host-FS-gated `clearStaleWriterRecovery` (CAS under `s.mu` after checking host root via `exec.PrivateWorkspaceHost`) so removing the staging journal unblocks new mutations, and surfaced `root.RemoveAll(journal)` cleanup failures in `applyWriterChanges` without discarding the applied diff.

### Turn loop, sliding Mashūra watchdog & concurrency

Files: `internal/agent/turn_phases.go`, `internal/agent/async_ops.go`, `internal/agent/mashura.go`, `internal/agent/reader.go`, `internal/agent/writer.go`, `internal/agent/subagent.go`, `internal/agent/side_question.go`, `internal/agent/skill_creation_pipeline.go`.

- On a second `ErrTokenLimitPartial` cut in `streamTurn`, strips `prev` ratings before clearing `msg.ToolCalls` and records billed cost via `RecordInferenceCost()`.
- Explicit-0 Mashūra watchdogs slide on incoming panel chunks (`touchMashuraWatchdog`) with generation guards, absolute 30m total deadline cap, and safe cancellation (`cancelWatchdog` zeroes `watchdogIdle`).
- Locked `op.mu` and added generation guards in `armSubagentWatchdog`.
- Replaced remaining unlocked `a.BackendList` reads with `a.BackendListLocked()`.

### Reader guards & role consent deduplication

Files: `internal/agent/read_with_reader.go`, `internal/agent/reader.go`, `internal/agent/role_endpoint.go`.

- Enforced `readerLatched` circuit breaker, `checkBudgetExhausted()`, and output-digest spill-marker/secret screening in `read_with_reader` / `callReaderDigest`.
- Deduplicated double consent prompts in `roleConsentOK` for named non-main endpoints with an explicit external backend, aligning consent keys on `role|name|url|backend`.

### Verification scripts & documentation

Files: `scripts/host_verify.sh`, `scripts/host_verify_hisn.sh`, `scripts/host_verify_hisn_test.sh`, `scripts/capture_hisn_detached_shapes.sh`, `CONTRIBUTING.md`, `README.md`, `AGENTS.md`, `docs/README.md`, `docs/releasing.md`, `docs/backlog.md`.

- Added up-front `path-length` check (`hv_path_length_check`) in `scripts/host_verify.sh` guarding Linux's 107-byte `sockaddr_un` limit on `TMPDIR`, checkout path, and `XDG_RUNTIME_DIR`.
- Made `scripts/capture_hisn_detached_shapes.sh` fail fast with captured `hisn` stderr/stdout on `session-start`, `exec-start`, or `exec-start-2` failures.
- Documented short checkout/`TMPDIR` requirement in `CONTRIBUTING.md`, added canonical release runbook `docs/releasing.md` (linked from `docs/README.md`, `AGENTS.md`, `README.md`), polished `README.md` to match current role/approval/Mashūra behavior, and updated resolved items in `docs/backlog.md`.

## Test coverage

New/updated regression tests:

- `internal/sandbox/hisn/detached_test.go` (StartDetachedSpec cwd/env forwarding, short/empty owner token guards)
- `internal/exec/detached_executor_test.go` (root cwd + signingEnv forwarding, fail-closed signing refusal)
- `internal/agent/detached_resume_test.go` (session mismatch terminal probe, transient resume error reattach, reaper exit code / status error handling)
- `internal/agent/detached_tail_full_test.go` (`TestRunDetachedShellWithDeadline_NonPositiveDeadlineBlocksUntilDone`)
- `internal/proxy/transport_test.go` (idleReader timer generation race, Client.exec partial usage preservation, SSE CacheWriteInPrompt reset)
- `internal/counsel/oracle_test.go` (partial stream error cost accounting)
- `internal/agent/writer_rollback_test.go` (git rollback error accumulation, non-git rollback over cap + symlink replacement + mode restore, background writer stop-epoch race, recovery journal auto-clear and happy-path apply journal cleanup)
- `internal/agent/token_limit_test.go` (second token-limit cut cost accounting + prev strip before tool-call clear)
- `internal/agent/mashura_timeout_test.go` (sliding explicit-0 watchdog + 30m total deadline assertion, total cap enforcement, cancel prevents late-chunk rearm)
- `internal/agent/reader_guard_test.go` (read_with_reader breaker/budget/digest screening, single role consent prompt + deny fail-closed)
- `scripts/host_verify_hisn_test.sh` (`hv_path_length_check` unit cases)

## What is untested locally (pending release gates)

- Full repository `go test -race ./...`, `golangci-lint run`, `scripts/check_deadcode.sh`, `scripts/check_config_docs.sh`, `scripts/check_go_version_pins.sh`, `shellcheck`.
- Real-hisn integration tests (`TestIntegration*`) and full `scripts/host_verify.sh v0.8.28` on the `192.168.1.213` testbed with SHA-verified `hisn-0.6.7` and freshly captured `.tmp/hisn-shapes`.
- GitHub Actions PR CI, `master` CI, and tag-triggered `release.yml` (sandbox images, GoReleaser, package smoke tests).

## Open risks

- `StartDetachedSpec` passes `--cwd` and `--env` flags to `hisn 0.6.7`: verified against unit/fake CLI args locally; live `hisn-0.6.7` acceptance will be proven by testbed `real-hisn` integration tests and `host_verify`.
- `host_verify.sh` new `path-length` check (max 36B `TMPDIR`, 70B checkout, 60B `XDG_RUNTIME_DIR`): verify it passes on `/home/valon/wakil/hv1` (21B) with `TMPDIR=/home/valon/wakil/hv1/t` (23B) and testbed `XDG_RUNTIME_DIR`.
- `CHANGELOG.md` currently lacks a `## [0.8.28]` heading (its entry sits under `## [Unreleased]`); step 6 must promote `0.8.28` and add `0.8.29` while keeping `## [Unreleased]` present for `host_verify`'s `changelog-heading` and `release-notes` checks.
- No new features, no config default changes (`DefaultConfig` unchanged).
