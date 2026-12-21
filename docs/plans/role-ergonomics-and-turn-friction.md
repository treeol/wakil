# Plan: Fix Writer Reasoning Clobber, Soft-Enforce DirectEditMaxLines, Tighten Prompt Turn-Economy & Clean Up Paper-Cuts

## 1. Context & Baseline
- **Branch**: `fix/role-ergonomics-and-turn-friction` created from `origin/master` (`b102ae49`).
- **Baseline SHA**: `b102ae49bbbc72532d1d84c35ceb88c874ff087b`.
- **Mashūra Tier**: Tier 2 (1 pre-implementation plan review [COMPLETED] + 1 post-implementation diff review).
- **Workspace Invariant**: Untracked file `docs/plans/hisn-0.8.0-network-proxy-discovery.md` is preserved and completely untouched.
  Pre-check sha256: `sha256sum docs/plans/hisn-0.8.0-network-proxy-discovery.md` must match post-implementation.

---

## 2. Step-by-Step Implementation

### Step 1: Fix Writer Role Reasoning Clobber (`internal/agent/writer.go`)
- **Problem**:
  In `internal/agent/writer.go:718`, `buildWriterChildWithExecutor` sets `client.Reasoning = roleReasoning(a.writerReasoning())`.
  However, lines 764-765 set `ReasoningEffort: parentReasoningEffort` and `ReasoningMaxTokens: parentReasoningMaxTokens` on the child `App`.
  When `child.SendOutcome` executes during writer rounds, `child.prepareTurn()` (`internal/agent/turn_phases.go:169`) calls `child.applyReasoningToClientLocked()` (`internal/agent/app_state.go:313`).
  `applyReasoningToClientLocked()` derives `effort := a.ReasoningEffort` (defaulting to `"medium"` if unset and maxTok==0) and overwrites `a.Client.Reasoning`, clobbering the configured `roles.writer.reasoning` with the parent's `/thinking` effort or `"medium"`.
- **Precedence Contract**:
  | Writer config (`roles.writer.reasoning`) | Parent config (`/thinking`) | Effective child `Reasoning` |
  |---|---|---|
  | `nil` | `Effort: "high"`, `MaxTokens: 8192` | Inherited (`Effort: "high"`, `MaxTokens: 8192`) |
  | `nil` | Unset / Default | Default (`Effort: "medium"`, `MaxTokens: 0`) |
  | `Effort: "low"`, `MaxTokens: 2048` | `Effort: "high"`, `MaxTokens: 8192` | Writer role config (`Effort: "low"`, `MaxTokens: 2048`) |
  | `Effort: "none"` | `Effort: "high"` | Disabled (`nil`) |
  | `Effort: "off"` | `Effort: "high"` | Disabled (`nil`) |
  | `Effort: ""`, `MaxTokens: 2048` | `Effort: "high"` | Writer role config (`Effort: ""`, `MaxTokens: 2048`) |
- **Implementation**:
  In `internal/agent/writer.go` (`buildWriterChildWithExecutor`):
  Derive child reasoning from `a.writerReasoning()` first:
  ```go
  childEffort := parentReasoningEffort
  childMaxTok := parentReasoningMaxTokens
  if wr := a.writerReasoning(); wr != nil {
      childEffort = wr.Effort
      childMaxTok = wr.MaxTokens
  }
  ```
  Pass `childEffort` and `childMaxTok` to `child.ReasoningEffort` and `child.ReasoningMaxTokens`.
  `applyReasoningToClientLocked()` in `internal/agent/app_state.go` ALREADY handles `"none"`/`"off"`, `maxTok > 0` with `effort == ""`, and `effort == "" && maxTok == 0` without defaulting to `"medium"`. Leaving `applyReasoningToClientLocked()` unchanged ensures zero side-effects on the main agent session.
  Ensure `roles.reader.reasoning` remains independent of parent `/thinking` (it continues using `roleReasoning(a.Cfg.Roles.Reader.Reasoning)` directly in `internal/agent/reader.go:385`).
- **Unit Tests**:
  Add `TestWriterReasoningNotClobberedByParentSession` in `internal/agent/writer_reasoning_test.go`:
  - Case 1: `roles.writer.reasoning = {Effort: "low", MaxTokens: 2048}`, parent has `ReasoningEffort = "high"`. Calling `child.prepareTurn()` maintains `Effort: "low"` and `MaxTokens: 2048`.
  - Case 2: `roles.writer.reasoning = {Effort: "none"}`, parent has `ReasoningEffort = "high"`. Calling `child.prepareTurn()` maintains `Reasoning == nil`.
  - Case 3: `roles.writer.reasoning = nil`, parent has `ReasoningEffort = "high"`, `MaxTokens = 4096`. Child inherits `Effort: "high"`, `MaxTokens: 4096`.
  - Case 4: Reader reasoning independence: parent has `ReasoningEffort = "high"`, reader has `Effort: "low"`; verify reader client uses `Effort: "low"`.

---

### Step 2: Convert `DirectEditMaxLines` (> 0) from Hard Rejection to Soft Prompt Guidance (`internal/agent/app.go`, `internal/agent/writer.go`, `internal/agent/styleguides.go`, `docs/configuration.md`)
- **Behavior Matrix**:
  | Writer Active | Config Value | Exposed in Tools | Tool Dispatch | `handleEditFile` Execution | Tool Result Note |
  |---|---|---|---|---|---|
  | False | Any | `edit_file` present | Allowed | Allowed | Standard result |
  | True | `nil` (default 20) | `edit_file` present | Allowed | Allowed (even if >20 lines) | Soft note if lines > 20 |
  | True | `> 0` (e.g. 10) | `edit_file` present | Allowed | Allowed (even if >10 lines) | Soft note if lines > 10 |
  | True | `0` (strict) | `edit_file` hidden | Rejected (errResult) | Rejected (ERROR) | Not executed |
  | Any | `< 0` | Rejected at config load time (`validateRolesConfig` returns error) | N/A | N/A | N/A |

- **Implementation**:
  1. In `internal/agent/app.go` (`handleEditFile`):
     - If `writerActive && limit <= 0`:
       return `"ERROR: direct edits are disabled while the writer role is active (roles.writer.direct_edit_max_lines=0) — use write(spec, files, checks)"`
     - If `writerActive && limit > 0`:
       Compute `changed := editChangedLines(args.OldString, args.NewString)`. (If `args.ReplaceAll`, multiply by `count`).
       Do NOT return an error if `changed > limit`. Allow the edit to proceed!
       If `changed > limit`: after the edit succeeds, append a soft feedback note:
       `\n(note: edit changed %d lines, exceeding soft threshold of %d; consider write(...) for larger structural changes)`
       This keeps `editChangedLines` in active use (no deadcode!), gives useful feedback to the model, and eliminates the turn-wasting hard rejection.
  2. In `internal/agent/writer.go` and `internal/agent/styleguides.go`:
     Update hint generation in `rolesActiveHint`:
     - When `limit > 0`:
       `"Writer role is active: you are the orchestrator. Use edit_file directly for localized single-file edits (~%d lines); delegate larger, multi-hunk, or multi-file changes to write(spec, files, checks). Do not write or overwrite workspace files via run_shell."`
     - When `limit <= 0`:
       `"Writer role is active: you are the orchestrator and do not write or edit files directly (roles.writer.direct_edit_max_lines=0). Use write(spec, files, checks) to request file changes and revise(notes) to request follow-up fixes... Do not write or overwrite workspace files via run_shell."`
  3. In `docs/configuration.md` and `README.md`:
     Update documentation for `roles.writer.direct_edit_max_lines` (default 20): explain that positive values provide soft threshold guidance for localized edits vs `write`, and `0` strictly disables direct edits.
- **Unit Tests**:
  Update `internal/wiring/direct_edit_test.go`:
  - Retain diff-serving and small-edit assertions.
  - Update large-edit assertion: under default/positive `limit`, a 30-line edit succeeds with the soft note appended.
  - Add strict `limit = 0` test: `edit_file` is hidden from tools and hard-rejected with the strict error message.

---

### Step 3: System Prompt Turn-Economy & Role Delegation Polish (`prompts/`, `internal/agent/`)
- **Problem**:
  System prompt phrasing in Core loop step 4 and Subagents causes models to take extra sequential turns (e.g. performing 1 read, waiting, performing another read, or announcing single tool calls) instead of batching independent read queries.
- **Wording Tightening**:
  1. `prompts/core.txt` & `prompts/agent.txt` (Core loop, step 4):
     Replace:
     ```text
     4. Independent read-only calls (reading unrelated files, searching different
        terms, fetching separate URLs) may run in parallel. Treat a parallel batch
        as a single observation step — reassess after the batch. Never launch
        parallel calls whose value depends on each other's results.
     ```
     With:
     ```text
     4. Independent read-only calls (reading unrelated files, searching different
        terms, fetching separate URLs) should be emitted in parallel in a single turn
        whenever targets or queries are known — do not split known read-only queries
        across multiple sequential turns. Treat a parallel batch as a single
        observation step — reassess after the batch. Never launch parallel calls whose
        value depends on each other's results.
     ```
  2. Subagent & Role guidance in `prompts/extension.txt` & `prompts/agent.txt`:
     Keep role delegation clear: known targets are batched inline; broad unknown-layout gathering is delegated to discovery subagents in turn 1.
  3. Metric & Parity:
     - Compare byte length of prompt files before and after: total bytes must remain within +/- 50 bytes of baseline (token-neutral).
     - `# prompt-version: 1` and `PromptVersion = 1` remain untouched.
     - `TestEmbeddedSplitPromptsParity`, `TestEmbeddedAgentPrompt`, `TestEmbeddedSplitPrompts`, and `TestPromptVersionMatches` must all pass.

---

### Step 4: Lift Shared `config.SplitEndpointModel` Seam (`internal/config/`, `internal/agent/commands.go`)
- **Problem**:
  `splitRoleEndpointModel` in `internal/agent/commands.go:236` parses `<endpoint>:<model>` while correctly preserving colons in model names when the prefix is not a configured endpoint or provider alias. It should be exported in `internal/config` so role configuration and commands share the exact same logic.
- **Specification & Implementation**:
  1. In `internal/config/split.go`:
     Export `SplitEndpointModel(cfg Config, s string) (endpoint, model string)`.
     - First colon split: `i := strings.Index(s, ":")`. If `i <= 0`, return `("", s)`.
     - `prefix, rest := s[:i], s[i+1:]`.
     - If `_, ok := cfg.Endpoints[prefix]; ok`: return `(prefix, rest)`.
     - If `ep := resolveProviderAliasEndpoint(cfg, prefix); ep != ""`: return `(ep, rest)`.
     - Otherwise, return `("", s)`.
  2. Provider alias resolution:
     - `openrouter`: returns the first endpoint whose `Provider` or `Kind` is `"openrouter"` (or `"openrouter"` default).
     - `google` / `gemini`: returns the first endpoint whose `Provider` or `Kind` is `"google"` (or `"google"` default).
     - Deterministic selection: sort configured endpoint names before scanning.
  3. In `internal/agent/commands.go`:
     Replace private `splitRoleEndpointModel` with `config.SplitEndpointModel`.
  4. In `internal/config/config.go` (`validateRolesConfig`):
     For built-in roles (`Reader`, `Writer`, `Search`, `Maps`, `URLContext`), normalize `<endpoint>:<model>` in `Model` when `Endpoint == ""`:
     ```go
     if r.Endpoint == "" && strings.Contains(r.Model, ":") {
         ep, m := SplitEndpointModel(*cfg, r.Model)
         if ep != "" {
             r.Endpoint = ep
             r.Model = m
         }
     }
     ```
     This runs after `validateEndpoints(&cfg)` in `loadConfigBytesLocked`, so all endpoints are known. Idempotent: repeated validation sees `r.Endpoint != ""` and does not re-split.
- **Unit Tests**:
  Add `internal/config/split_test.go`:
  - Distinct endpoint name (`"custom-router:gpt-4o"` -> `"custom-router"`, `"gpt-4o"`).
  - Provider alias (`"openrouter:claude-3.5-sonnet"` -> `"openrouter"`, `"claude-3.5-sonnet"`).
  - Colon in model tag without matching endpoint (`"qwen2.5-coder:32b"` -> `""`, `"qwen2.5-coder:32b"`).
  - Multiple colons in model name (`"ollama:model:tag:latest"` -> `"ollama"`, `"model:tag:latest"`).
  - Role normalization test in `validateRolesConfig`.

---

### Step 5: Paper-Cuts & Hygiene Cleanup (`internal/sandbox/hisn/`, `scripts/check_config_docs.sh`, `docs/backlog.md`)
- **Implementation**:
  1. `internal/sandbox/hisn/`: Verify that no stray debug output remains from `853f6fed`/`2a8ee7cb` (confirmed already cleaned up in `f1c1489b`).
  2. `scripts/check_config_docs.sh`:
     Add ONLY `mashura_roles.*` to the allowlist case statement (`lines 80-95`).
     DO NOT add `roles.*`! Built-in role properties (`roles.writer.direct_edit_max_lines`, `roles.writer.reasoning`, etc.) must remain strictly enforced by CI doc checks.
  3. `docs/backlog.md`:
     Mark verified resolved items with explicit commit/version evidence:
     - Line 12: `host_verify` path length check resolved in v0.8.29 (`hv_path_length_check`).
     - Line 17: Detached negative-deadline robustness resolved in v0.8.29 (`runDetachedShellWithDeadline`).
     - Lines 40, 68, 79, 90: hisn 0.7.2 git signing (`--git-sign`), incarnation guards (`--incarnation`), and scoped prune (`hisn ls --prune`).

---

## 3. Verification & CI Gates
1. Check untracked workspace invariant:
   `sha256sum docs/plans/hisn-0.8.0-network-proxy-discovery.md` unchanged.
2. Formatting gate:
   `test -z "$(gofmt -l cmd internal prompts)"`
3. Static analysis & vet:
   `go vet ./...`
   `GOOS=darwin GOARCH=amd64 go vet ./... && GOOS=darwin GOARCH=arm64 go vet ./...`
4. Build:
   `go build ./cmd/wakil`
5. Test suite (full and race):
   `go test -count=1 -race ./...`
6. Scripts:
   `sh scripts/check_deadcode.sh`
   `sh scripts/check_config_docs.sh`
   `sh scripts/check_go_version_pins.sh`
7. Git audit & status:
   `git diff --check origin/master...HEAD`
   `git status`
   `git log --format='%h %G? %s' origin/master..HEAD`
8. Mashūra Tier 2 post-implementation diff review on `origin/master..HEAD`.
