# Release v0.8.35 — Role Ergonomics, Codebase Hygiene & Test De-Flaking

Base: `v0.8.34` → `origin/master` (`cd27eee1`, 16 commits across PR #82 and PR #83)
Branch: `release/0.8.35`
Diff: 41 files changed, 1672 insertions(+), 213 deletions(-) (`v0.8.34..HEAD`)

## Summary of Changes by File Group

### 1. **Writer Role Reasoning & Prompt Ergonomics (PR #82)**

- Files: `internal/agent/writer.go`, `internal/agent/app.go`, `internal/agent/styleguides.go`, `prompts/agent.txt`, `prompts/core.txt`, `docs/roles-writer.md`, `docs/configuration.md`, `README.md`, `docs/plans/role-ergonomics-and-turn-friction.md`.
- What changed: Prevents parent reasoning settings from clobbering writer role reasoning, converts `roles.writer.direct_edit_max_lines` into soft guidance (while preserving `0` as strict delegation), tightens prompt turn-economy and parallel batching instructions, deduplicates role hints, and aligns reasoning docs.
- Tests: `internal/agent/writer_reasoning_test.go`, `internal/wiring/direct_edit_test.go`.

### 2. **Shared Endpoint/Model Split Normalization (PR #82)**

- Files: `internal/config/split.go`, `internal/config/config.go`, `internal/config/roles_google.go`, `internal/agent/commands.go`, `scripts/check_config_docs.sh`.
- What changed: Extracted shared `config.SplitEndpointModel` helper to normalize `<endpoint>:<model>` role endpoint strings consistently, and allowlisted dynamic `mashura_roles` in `check_config_docs.sh`.
- Tests: `internal/config/split_test.go`.

### 3. **Small Production Fixes (PR #83)**

- Files: `internal/tui/tui_view.go`, `internal/agent/mashura_command.go`.
- What changed: Bounded TUI conversation rotation context (`beginRotation` / `beginRotationWithTimeout`, `120s` timeout + `defer cancel()` inside the returned `tea.Cmd` closure); added `/mashura level <off|low|medium|high>` alias with strict arity and value validation.
- Tests: `internal/tui/rotation_timeout_test.go`, `internal/agent/mashura_command_test.go`, `internal/wiring/rotation_ctx_test.go` (proving concrete `ConversationManager` implementations do not retain `ctx` past return).

### 4. **Deterministic Agent Test De-Flaking (PR #83)**

- Files: `internal/agent/eventually_test.go`, `internal/agent/hooks_test.go`, `internal/agent/auto_bg_async_test.go`, `internal/agent/staging_tools_test.go`, `internal/agent/notify_on_exit_test.go`, `internal/agent/mashura_timeout_test.go`.
- What changed: Added `requireEventually` polling helper and replaced brittle fixed sleeps with bounded condition polling (mutex-guarded for `bgProcs`). Widened non-racy watchdog margins and proved total-cap expiry independently of idle timeout (`watchdogIdle = 2s`).
- Tests: verified under `go test -race -count=10`.

### 5. **CLI Diagnostics, `--help`, Docs & Hygiene (PR #83)**

- Files: `cmd/wakil/configshow.go`, `cmd/wakil/doctor.go`, `internal/config/config.go`, `config.example.json`, `docs/configuration.md`, `docs/backlog.md`, `docs/follow-ups.md`, `scripts/deadcode_allow.txt`, `internal/agent/mashura_levels_test.go`, `internal/agent/helpers.go`, `internal/agent/google_endpoint.go`, `internal/initcmd/google.go`, `docs/plans/codebase-hygiene-and-deflaking.md`.
- What changed: `wakil config show` always emits `sandbox.hisn.git_sign` (default `"auto"`), adds deterministic `roles.search`/`maps`/`url_context` and sorted `mashura_roles.*` summaries; `wakil doctor` aligns `git_sign` parity (`~/` expansion, key prefixes, `PRIVATE KEY` rejection, `.pub`-only `os.Stat`, `auto` vs `true`, gated on active `hisn`), adds Google grounding role diagnostics, and fixes indent; `wakil --help` lists exact public subcommands; stale `hisn` floor docs updated to `0.7.2`; 4 entries removed from `scripts/deadcode_allow.txt`; `DerefStr`/`Indent` delegated to `internal/core/format`; ignored `resp.Body.Close()` marked explicitly.
- Tests: `cmd/wakil/configshow_test.go`, `cmd/wakil/doctor_oauth_test.go`.

## Untested / Open Risks

- Live end-to-end model calls verifying soft `direct_edit_max_lines` model compliance and prompt turn-economy gains across providers are not run in CI.
- Live `hisn 0.7.2` host verification on `192.168.1.213` (`scripts/host_verify.sh v0.8.34`) runs during Step 3 of this release.
- No release code changes are planned unless the pre-release Mashūra review identifies a BLOCKING defect.

## Release Gates

- Local fast checks (`gofmt`, `go vet`, darwin cross-vet, `go build`, `check_deadcode.sh`, `check_config_docs.sh`, `check_go_version_pins.sh`, `-race` tests)
- `CHANGELOG.md` `## [0.8.35] - 2026-12-21` + `scripts/release_notes.sh 0.8.35`
- Pre-release Mashūra review on `v0.8.34..HEAD`
- PR CI (13/13 checks) + testbed `host_verify` (`WAKIL_HISN_REQUIRE=1 sh scripts/host_verify.sh v0.8.34`, 0 FAIL)
- Merge PR → `master` CI + `govulncheck` green → signed annotated tag `v0.8.35` → single-tag push → `release.yml` green.
