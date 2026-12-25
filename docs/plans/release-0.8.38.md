# Release v0.8.38 — Canonical `<provider>:<model>` UX, Permanent TUI Execution Line & Two-Stage Duplicate Guard

Base: `v0.8.37` → `origin/master` (`dc43cb08`, 11 commits across `feat/canonical-model-ux-and-model-hardening`: `1aaffb50..93897ac9`)
Branch: `release/0.8.38`
Diff: 20 files changed, 823 insertions(+), 210 deletions(-) (`v0.8.37..HEAD`)

## Summary of Changes by File Group

### 1. **Canonical `<provider>:<model>` UX & Multi-Endpoint Catalog Hydration**

- Files: `internal/agent/catalog.go`, `internal/agent/catalog_test.go`, `internal/agent/commands.go`, `internal/agent/endpoint_b_test.go`, `internal/agent/repostate.go`, `internal/agent/repostate_test.go`, `internal/config/config.go`, `internal/config/split.go`, `internal/proxy/client.go`, `internal/proxy/policy_test.go`, `internal/tui/complete.go`, `internal/tui/complete_test.go`, `internal/tui/complete_extra_test.go`, `internal/tui/complete_commands_test.go`.
- What changed: Enforced canonical `<provider>:<model>` completions as the primary catalog form. `CandidateModels` no longer emits bare colon stumps (`or:`, `google:`, `<endpoint>:`); an endpoint with a canonical alias (`or`, `google`, `openai`) emits only `<alias>:<model>` entries unless the user explicitly typed the raw `<endpoint>:` prefix. The `openai:` alias now resolves only to `api.openai.com` or an endpoint actually named `openai`, so arbitrary `kind=openai` servers (e.g. local Ollama/vLLM) are no longer mis-aliased as OpenAI.
- Catalog hydration across inactive endpoints: background `/v1/models` (and Google `/v1beta/models`) refresh now resolves provider-isolated ambient credentials for inactive endpoints — Google (`GEMINI_API_KEY`/`GOOGLE_API_KEY` via `EffectiveGoogleAPIKeyEnv`), OpenRouter (`OPENROUTER_API_KEY` env), and OpenAI (`OPENAI_API_KEY`) — falling back to only an endpoint's own `APIKeyEnv` otherwise, so credentials never leak across providers and autocomplete works for every configured endpoint, not just the active one. Google catalog auth distinguishes OAuth (`ya29.` bearer tokens sent as `Authorization`) from API keys (`AIza…` sent as `x-goog-api-key`).
- URL and model-ID normalization: `/v1` and `/v1beta` suffixes are stripped/re-appended idempotently during catalog fetches (no `/v1/v1/models`), Google base URLs default to `DefaultGoogleBaseURL` when empty, and `GoogleModelID` in `internal/proxy/client.go` iteratively trims leading `models/` and `google/` vendor prefixes from Google wire IDs.
- Unified splitting and `/backend` deprecation: `/submodel <provider>:<model>` now splits through the shared `splitRoleEndpointModel` → `config.SplitEndpointModel` (`internal/config/split.go`) path used by `/model` roles, `/model` also accepts a bare configured endpoint name or provider-alias shorthand (using the endpoint's default model, or an honest usage error when it has none), TUI help documents the `<provider>:<model>` forms, and `/backend` is deprecated in favor of `/model <provider>:<model>` — retained for backward compatibility with a `(deprecated: prefer /model <provider>:<model>)` notice and removed from completion candidates.
- Cross-endpoint `RepoState` restoration: startup restore can now re-apply a saved endpoint + model recorded under a different endpoint when neither endpoint nor model was explicitly forced this invocation (`EndpointExplicit`/`ModelExplicit`, covering `--endpoint`/`--backend`/`--base-url`/`--host`/`--port` flags and `WAKIL_*`/`ILM_*` env) and the saved endpoint is still configured — it swaps the endpoint/client/model/session, bumps `endpointGen`, and reports the restored endpoint via `RestoreRepoStateResult.Endpoint`.
- Completion ranking (`internal/tui/complete.go`): `listNameCandidates` ranks slug-aware — full-string prefix first, then prefix match on the model part after `:`, then on the basename after `/`, then substring — alphabetical within each tier.
- Tests: `internal/agent/catalog_test.go`, `internal/agent/repostate_test.go`, `internal/agent/endpoint_b_test.go`, `internal/proxy/policy_test.go`, `internal/tui/complete_test.go`, `internal/tui/complete_extra_test.go`, `internal/tui/complete_commands_test.go`.

### 2. **TUI Permanent Execution Line & Single-Braille Alignment**

- Files: `internal/tui/tui_view.go`, `internal/tui/tui_layout_test.go`, `internal/tui/tui_status_test.go`, `internal/tui/view_smoke_test.go`.
- What changed: Reserved a permanent 1-row execution line directly above the status bar (`statusLines` always appends the `toolActivityRow`, truncated to width) so the viewport never bounces when a tool starts or finishes. While a tool runs, the row shows a single spaced 2-cell Braille wave plus the tool name/command (`⣤⣀ <tool>`); while streaming/waiting/compacting without a running tool it shows the same wave with a `thinking…`/`waiting…`/`compacting…` label; after completion it shows 3 spaces (wave + gap) with dimmed text so the label stays aligned with the `AUTO` label below; when idle the row is intentionally empty but still reserved.
- Removed the duplicate Braille spinner from the status bar itself in simple (`useNib`) mode — the single wave now lives only on the execution line — while standard/debug mode retains the `•` status dot. Preserved the model segment when the `select:terminal` indicator is inserted into the status segments.
- Tests: `internal/tui/tui_layout_test.go`, `internal/tui/tui_status_test.go`, `internal/tui/view_smoke_test.go`.

### 3. **Two-Stage Self-Correcting Duplicate Read/Search Guard**

- Files: `internal/agent/loop_breaker.go`, `internal/agent/loop_breaker_test.go`, `internal/agent/turn_phases.go`.
- What changed: Split the duplicate read/search circuit breaker into two stages. Stage one is a local soft-intercept (`duplicateSoftInterceptThreshold = 3`): on the 3rd–5th identical read/search call within a non-mutating epoch, the call is not re-executed and not aborted — it returns a synthetic `[duplicate read/search suppressed: …]` result steering the model to use the earlier result, read a specific new line range, or proceed with its next edit/step, letting the turn self-correct in place. Suppressed calls still count toward the loop total (once per assistant iteration) without overwriting the original output stamp. Stage two is the hard breaker, raised from 4 to 6 identical calls (`duplicateLoopThreshold = 6`), which trips the existing `forceFinish` clean summary wrap-up. The single-call path in `turn_phases.go` now unwraps `call_tool` gating before the tracked-tool check so wrapped read/search calls are intercepted too.
- Tests: `internal/agent/loop_breaker_test.go` (6-count threshold and soft-intercept behavior).

## Release Gates

- Local fast checks (`gofmt`, `go vet`, darwin cross-vet, `go build`, `-race` tests)
- `CHANGELOG.md` `## [0.8.38] - 2026-12-25` + `scripts/release_notes.sh 0.8.38`
- PR CI on GitHub Actions (all checks green)
- Merge PR → `master` CI green → signed annotated tag `v0.8.38` → single-tag push → `release.yml` green.
