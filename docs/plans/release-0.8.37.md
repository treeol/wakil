# Release v0.8.37 — Agent Loop Breaker, Unified Model Switching & Egress Trust

Base: `v0.8.36` → `origin/master` (`e753122d`, 5 commits across `feat/core-hardening-and-model-ux`)
Branch: `release/0.8.37`
Diff: 28 files changed, 2604 insertions(+), 47 deletions(-) (`v0.8.36..HEAD`)

## Summary of Changes by File Group

### 1. **Agent Read/Search Duplicate-Call & Stagnation Circuit Breaker**

- Files: `internal/agent/loop_breaker.go`, `internal/agent/loop_breaker_test.go`, `internal/agent/turn_phases.go`, `internal/agent/turn_state.go`, `internal/agent/idle_wake.go`, `internal/agent/turn_outcome_test.go`.
- What changed: Added deterministic loop detection tracking identical read and search tool calls within a non-mutating epoch. Identical calls append an advisory notice on the 2nd invocation and trip a clean summary wrap-up prompt after 4 identical queries. Also introduced an exploration backstop capping parent read-only exploration at 60 consecutive iterations without edits, shell commands, or reports, with a warning emitted 15 steps prior, preventing runaway multi-hundred iteration token spirals.
- Tests: `internal/agent/loop_breaker_test.go`, `internal/agent/turn_outcome_test.go`.

### 2. **Context Collapse Search-Target Preservation**

- Files: `internal/agent/collapse.go`, `internal/agent/resume_index.go`, `internal/agent/resume_index_test.go`.
- What changed: Extracted and sanitized search and find patterns/paths (`searched: ...`) in mid-turn working-set collapse notes, bounded to note byte budgets with safe UTF-8 truncation, preserving query history so models remember what was already searched after working-set archival.
- Tests: `internal/agent/resume_index_test.go`.

### 3. **Unified `<endpoint>:<model>` Switching & Multi-Endpoint Catalog Across All Roles**

- Files: `internal/agent/catalog.go`, `internal/agent/catalog_test.go`, `internal/agent/commands.go`, `internal/agent/app.go`, `internal/agent/app_state.go`, `internal/agent/role_endpoint.go`, `internal/agent/roles_model_test.go`, `internal/agent/subagent.go`, `internal/config/split.go`, `internal/config/split_test.go`, `internal/tui/complete.go`, `internal/tui/complete_extra_test.go`, `internal/core/sessionclient/info_snapshot.go`, `internal/wiring/bootstrap.go`, `internal/wiring/facade.go`.
- What changed: Unified atomic `<endpoint>:<model>` switching across `/model`, `/model reader`, `/model writer`, `/submodel`, and startup `--model`. Supported canonical provider aliases (`or:`, `google:`, `gemini:`, `openai:`) resolved consistently into configured endpoints. Introduced `ModelCatalog` which is synchronously seeded from configured endpoints/aliases for instant TUI autocomplete and optionally enriched via non-blocking background `/v1/models` discovery.
- Tests: `internal/agent/catalog_test.go`, `internal/agent/roles_model_test.go`, `internal/config/split_test.go`, `internal/tui/complete_extra_test.go`.

### 4. **Seamless Egress Trust for Configured Endpoints Under `/auto`**

- Files: `internal/agent/commands.go`, `internal/agent/role_endpoint.go`, `internal/agent/mashura_google.go`, `internal/agent/egress_hardening_test.go`, `internal/proxy/transport_guard_test.go`.
- What changed: User-configured endpoints in `cfg.Endpoints` and configured Mashūra providers are trusted under `/auto` and `/auto destructive` without blocking for interactive egress consent, while unconfigured external hosts strictly retain fail-closed privacy gates and ZDR data retention invariants.
- Tests: `internal/agent/egress_hardening_test.go`, `internal/proxy/transport_guard_test.go`.

## Release Gates

- Local fast checks (`gofmt`, `go vet`, darwin cross-vet, `go build`, `-race` tests)
- `CHANGELOG.md` `## [0.8.37] - 2026-12-25` + `scripts/release_notes.sh 0.8.37`
- PR CI on GitHub Actions (all checks green)
- Merge PR → `master` CI green → signed annotated tag `v0.8.37` → single-tag push → `release.yml` green.
