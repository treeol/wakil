# Codebase Hygiene, Small Fixes, CLI Diagnostics Polish & Test De-Flaking

Branch: `chore/codebase-hygiene-and-deflaking` (branched from `origin/master` `9e77a8aa`)

## Scope & Zero-Regression Invariants

- Strictly local, signed commits by explicit path (`git add <explicit-paths>`, never `git add -A`).
- Leave untracked `docs/plans/hisn-0.8.0-network-proxy-discovery.md` untouched.
- Never add entries to `scripts/deadcode_allow.txt` or `scripts/known_flaky.txt` (only shrink `scripts/deadcode_allow.txt`).
- Never read or list `~/.gnupg`, `~/.ssh`, `~/.config/wakil/`, `~/.local/share/wakil/`, or private keys.
- All local CI-aligned gates must pass (`gofmt`, `go vet`, darwin cross-vet, `go build`, targeted `-race -count=10`, package `-race`, `check_deadcode.sh`, `check_config_docs.sh`, `check_go_version_pins.sh`).

## Step 1: Small Production Fixes (`internal/tui`, `internal/agent`)

1. `internal/tui/tui_view.go:1011`: In `beginRotation`, replace unbounded `ctx := context.Background()` **inside the async `tea.Cmd` closure** (never in the outer function scope, so it is not canceled prematurely) with `ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)` and `defer cancel()`. Prefer an injectable helper/duration parameter over mutable package globals.
   - Test: add unit test in `internal/tui/` verifying rotation command passes a context with a ~120s deadline, cancels it on completion/error, and respects cancellation.
2. `internal/agent/mashura_command.go:48-54,420`: Support `/mashura level <off|low|medium|high>` as an alias normalizing into the existing `/mashura <off|low|medium|high>` path (missing arg shows usage note; invalid or extra arg shows valid levels without mutating state), and update `mashuraHelpText` at `:420`.
   - Test: add table-driven unit tests in `internal/agent/` covering all 4 valid levels (`off`, `low`, `medium`, `high`), missing level arg, invalid level arg, and extra trailing arg.

## Step 2: Deterministic Test De-Flaking (`internal/agent/*_test.go`)

Add a small shared test helper `requireEventually(t *testing.T, timeout time.Duration, desc string, cond func() bool)` calling `t.Helper()`, evaluating `cond()` immediately at `t=0`, polling every `10ms` with `defer ticker.Stop()`, and failing with clear diagnostics on timeout. Ensure every predicate is race-safe and non-blocking:

1. `internal/agent/hooks_test.go:201,289,307,456,498`: confirmed positive `touch <marker>` assertions only; replace `time.Sleep(100ms)` with `requireEventually` waiting for `os.Stat(marker) == nil`.
2. `internal/agent/auto_bg_async_test.go:36`: replace `time.Sleep(500ms)` with `requireEventually` polling `app.bgProcs` **under `app.bgMu.RLock()`/`RUnlock()`** (no data race under `-race`).
3. `internal/agent/staging_tools_test.go:198`: confirm `Get` does not refresh TTL on read before polling; replace `time.Sleep(1200ms)` with `requireEventually` polling `handleStagingGet` across the 1s server sweep window until `"not found"` appears (3s bound).
4. `internal/agent/notify_on_exit_test.go:268`: confirm happens-before ordering between inbox enqueue and active-op decrement, then poll `app.countActiveAsyncOps() == 0` via `requireEventually` and assert `len(app.asyncInbox) == 0` under `app.asyncMu`.
5. `internal/agent/mashura_timeout_test.go:143,197`: inspect watchdog clock seam; make timing margins non-racy without weakening the three guarantees (idle expiry, sliding renewal, total-cap enforcement).
- Verification: confirm matched tests via `go test -list`, then run `go test -race -count=10 -run 'TestSessionHooks|TestHook|TestAutoBg|TestStaging|TestMashura.*Timeout|TestNotifyOnExit' ./internal/agent/...`.

## Step 3: CLI Diagnostics (`config show`, `doctor`, `--help`) & Doc/Backlog Alignment

1. `cmd/wakil/configshow.go:191-199`:
   - Add summary rows for configured `roles.search`, `roles.maps`, `roles.url_context`, and `mashura_roles` (deterministic order, accurate source attribution, no secret values).
   - Always display effective `sandbox.hisn.git_sign` (showing `"auto"` with `"default"` source when unset).
   - Test: extend `cmd/wakil/configshow_test.go`.
2. `cmd/wakil/doctor.go:51-62,91-123,115`:
   - Respect configured `sandbox.hisn.git_sign`, `ssh_key`, and `ssh_agent_socket` (matching `internal/sandbox/hisn/git_sign.go` rules — socket `os.Stat` and `<path>.pub` only; never reading/listing `~/.ssh` or private key files).
   - Include configured Google grounding roles (`roles.search`, `roles.maps`, `roles.url_context`) in diagnostics.
   - Fix the 7-space indent inconsistency at `:115`.
   - Test: add/update `cmd/wakil/doctor_test.go` / `doctor_oauth_test.go` with isolated `t.TempDir()`.
3. `internal/config/config.go:2481-2488`:
   - Add a concise `Subcommands:` listing matching the exact public subcommands dispatched in `cmd/wakil/main.go` without leaking config values (preserves `help-text` gate).
4. Stale `hisn` version strings & backlog pruning:
   - Update only verified-stale `0.6.0`/`0.6.1`/`0.6.7` floor references to `0.7.2` in `internal/config/config.go:1560`, `config.example.json:63`, and `docs/configuration.md:636,642`.
   - Mark/prune the verified-resolved items (plus `/mashura level` once landed) in `docs/backlog.md` and `docs/follow-ups.md`, leaving genuinely open items intact.

## Step 4: Deadcode Allowlist Shrinking & Code Hygiene

1. `scripts/deadcode_allow.txt:16,19,21-22`: remove stale entries `RunHeadlessApp`, `screenHarness.key`, `screenHarness.sendMsg`, and `availableMembers` (deletions only; verify against `scripts/check_deadcode.sh`).
2. `internal/agent/mashura_levels_test.go:240,284-287`: delete unused `availableMembers` helper and `_ = availableMembers` stub.
3. `internal/agent/helpers.go:13-18,45-51`: verify exact behavior match on `""`, `"a\n"`, `"a\n\nb"`, and `nil`, then delegate `DerefStr` and `Indent` to `internal/core/format` (no import cycle).
4. `internal/agent/google_endpoint.go:66` and `internal/initcmd/google.go:54`: verify `Close()` runs only after `err != nil` check and mark intentional ignore cleanly (`_ = resp.Body.Close()`).

## Verification Gates

- `test -z "$(gofmt -l cmd internal)"`
- `go vet ./...`
- `GOOS=darwin GOARCH=amd64 go vet ./... && GOOS=darwin GOARCH=arm64 go vet ./...`
- `tmpbin=$(mktemp -d) && go build -o "$tmpbin/wakil" ./cmd/wakil`
- Hermetic CLI smoke tests: `HOME="$tmpbin" XDG_CONFIG_HOME="$tmpbin/cfg" XDG_DATA_HOME="$tmpbin/data" "$tmpbin/wakil" --help` and `config show` (and `doctor`)
- `go test -race -count=10 -run 'TestSessionHooks|TestHook|TestAutoBg|TestStaging|TestMashura.*Timeout|TestNotifyOnExit' ./internal/agent/...`
- `go test -count=1 -race ./cmd/wakil/... ./internal/tui/... ./internal/agent/... ./internal/config/... ./internal/initcmd/... ./internal/wiring/... ./internal/sandbox/hisn/... ./internal/core/format/...`
- `sh scripts/check_deadcode.sh`
- `sh scripts/check_config_docs.sh`
- `sh scripts/check_go_version_pins.sh`
