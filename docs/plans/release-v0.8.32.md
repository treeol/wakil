# Release plan — Wakil v0.8.32 (patch)

Release `v0.8.32` · patch · base `v0.8.31` / `e526d2b6` · implementation commit `f3d86ab7` ("fix: generalize reasoning header timeout and improve turn observability").

## Summary of changes

- Generalized reasoning transport header timeouts in `internal/wiring/bootstrap.go` (90s for Google, reasoning models like r1, o1, o3, o4, qwq, reasoner, thinking, claude-3-7-sonnet, and explicit reasoning configs; 30s for standard models).
- Turn edit tracking (turnEditCount gated on result.ok) and per-turn telemetry edits=%d in `internal/agent/turn_phases.go`.
- TUI tool trail failure indication (— all failed) in `internal/tui/tui_events.go` when all tool calls fail.
- DirectExecutor background execution root working directory isolation (cmd.Dir = e.root in `internal/exec/exec_ops.go`).
- Pre-commit checklist alignment in `AGENTS.md` including `./internal/counsel`.
- Backlog resolution notes for smaragd GPU findings in `docs/backlog.md`.

## What changed (by file group)

### Generalized reasoning transport header timeouts

Files: `internal/wiring/bootstrap.go`.

- `isReasoningModelOrEndpoint` now reports a reasoning endpoint for a Google endpoint (`kind: "google"`), an explicit reasoning configuration (`ReasoningBudgetTokens > 0`, a `ThinkEffort` other than empty/`off`/`none`, or `ThinkExplicit` from `--think` unless the effort explicitly turns reasoning off), or a model name containing one of `r1`, `o1`, `o3`, `o4`, `qwq`, `reasoner`, `thinking`, `claude-3-7-sonnet` (case-insensitive).
- `newHTTPClientForEndpoint` sets only `ResponseHeaderTimeout`: 90s for reasoning endpoints, 30s for standard models so non-reasoning endpoints still fail over quickly. `newHTTPClientForKind` delegates to it, preserving the kind-only behavior (90s for google, 30s otherwise).

### Turn edit tracking and per-turn telemetry

Files: `internal/agent/turn_phases.go`.

- `turnEditCount` is incremented in `finalizeToolResult` for successful mutating tool operations — `write`, `edit_file`, `write_file`, `write_binary_file`, `delete_file`, and `move_file` — gated on `result.ok` (and on the result not carrying an `ERROR:` prefix).
- The per-turn diagnostic line now includes `edits=%d`: `agent: turn done model=%s iters=%d tools=%d errors=%d edits=%d suspended=%v elapsed_ms=%d`. A turn that claims completion with `edits=0` (or with unresolved tool errors) is visible in the diag log instead of looking like real work.

### TUI tool trail failure indication

Files: `internal/tui/tui_events.go`.

- `commitToolTrailSummary` appends ` — all failed` when every executed tool call in the turn failed (`errs == len(trail)`); partial failures keep the existing ` — %d failed` suffix. Turns where all tool calls fail no longer hide behind a plain collapsed tool summary.

### DirectExecutor background execution root working directory isolation

Files: `internal/exec/exec_ops.go`.

- `DirectExecutor.StartBackground` sets `cmd.Dir = e.root` before starting the background command, so `pwd` and relative scratch outputs resolve under the executor root instead of inheriting the calling package's working directory. This keeps test execution from polluting package working directories with scratch artifacts.

### Pre-commit checklist alignment

Files: `AGENTS.md`.

- Coverage-floor step 6 now covers `./internal/counsel` alongside agent/tools/exec/proxy: `go test -cover ./internal/agent ./internal/tools ./internal/exec ./internal/proxy ./internal/counsel | sh scripts/check_coverage.sh`.

### Backlog resolution notes for smaragd GPU findings

Files: `docs/backlog.md`.

- Kernel-surface double gate: recorded as **RESOLVED in v0.8.21 F1** — `checkAck` exempts `gpu:rocm` from the ack mechanism when GPU is effectively approved and recomputes the acknowledged label over the remaining capabilities.
- `defaultConfigPath` ignoring `XDG_CONFIG_HOME`: recorded as **RESOLVED in v0.8.21 F3** — the order is `WAKIL_CONFIG` → `XDG_CONFIG_HOME` → `~/.config/wakil/config.json`.
- The 0.8.30 follow-up notes are updated in the same pass to record the generalized reasoning timeout and the `edits=%d` / `— all failed` mitigations for fast confabulated "Done!" turns.

## Test coverage & verification

- Unit tests in `internal/wiring/bootstrap_timeout_test.go`: `TestNewHTTPClientForEndpoint` pins 90s for Google, `r1`/`o3-mini`/`o4-mini`/`qwq`/`claude-3-7-sonnet:thinking` (including case-insensitive `DeepSeek-R1`), `ReasoningBudgetTokens`, `ThinkEffort`, and `--think` (`ThinkExplicit`) configurations, and 30s for standard OpenAI/ilm-proxy endpoints and explicit `off`/`none` effort; `TestNewHTTPClientForKind` pins 90s for google and 30s for openai/ilm-proxy/empty kinds.
- Unit tests in `internal/exec/exec_ops_test.go`: `TestDirectExecutor_StartBackgroundRunsInRoot` verifies a background `pwd` reports the executor root, pinning `cmd.Dir = e.root`.
- Mashūra review passed and remediated.
- host_verify.sh on .213 testbed passed with 28 PASS, 0 FAIL, 0 SKIP.
