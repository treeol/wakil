# Plan: Core File/Search/Edit Tool Ergonomics, Inline Repo Outline & TUI Exploratory Miss Folding

Status: Approved — updated with Mashūra plan review improvements.

## Context & Baseline

- **Branch**: `feat/core-tools-ergonomics` (branched from `feat/tui-simple-phase-ledger`).
- **Baseline commit**: `b87a8cb7` (4 commits ahead of `origin/master`).
- **Workspace invariant**: `docs/plans/hisn-0.8.0-network-proxy-discovery.md` is untracked and must be left untouched.
- **Scope**:
  1. `internal/agent/repomap.go` & `internal/agent/repomap_test.go`
  2. `internal/agent/tool_handlers.go` & `internal/agent/tool_handlers_test.go` (`read_file`, `read_file_full`, `find_files`, `search_files`)
  3. `internal/agent/app.go` & `internal/agent/app_test.go` (`edit_file`)
  4. `internal/tui/ledger.go` & `internal/tui/ledger_test.go`
- **Zero Schema Change Constraint**: None of the JSON tool schemas in `internal/tools/` or prompt contracts in `prompts/*.txt` are modified. All improvements are pure runtime handler ergonomics, actionable diagnostics, and display improvements. Verified via `git diff --exit-code b87a8cb7 -- internal/tools/ prompts/`.

---

## Step 1: Compact Inline Repo Outline without Host-Path Leak

### Goal
Prevent models from making blind guesses on project file layouts (e.g., guessing `internal/agent/agent.go`) and eliminate broken prompts pointing models to unreadable host-side cache paths (`toolcache/<chatID>/repo-map-<hash>.txt`) under confined sandboxes (hisn/Docker).

### Problem Analysis
- In `internal/agent/repomap.go:293-324` (`injectRepoMap`), the agent writes a full tree to host toolcache and emits `Full outline at: <host-path>` into the preamble line.
- In hisn / Docker sandboxes, that host path is inaccessible or confusing to models, leading to blind guessing.
- Preamble currently provides zero inline filenames beyond directory and file count (`Repo map: 2155 files in 118 directories...`).

### Technical Specification
1. In `internal/agent/repomap.go`:
   - Replace the unreadable host path advertisement `Full outline at: ...` in `injectRepoMap`. (Note: retain `handleRepoMapCommand` for `/repomap` manual inspection).
   - Build a compact, deterministically sorted inline repo outline strictly capped to `<= 1200` bytes for the entire injected block.
   - Outline budget and generation policy:
     - Header: `Repo map: %d files in %d directories (depth ≤%d).`
     - Balanced breadth-first directory selection to prevent early alphabetical directories from starving important core packages:
       - Root-level key files (e.g. `AGENTS.md`, `Makefile`, `README.md`, `go.mod`, etc.).
       - Top-level directories (e.g. `cmd/`, `internal/`, `docs/`, `scripts/`) with up to 4 representative filenames per directory (`+K more` if more).
       - Depth-2 directories under primary code roots (e.g. `internal/agent/`, `internal/exec/`, `internal/tui/`) with representative files.
     - Skip noise directories (`.git`, `node_modules`, `vendor`, `.tmp`, `__pycache__`, `dist`, `build`, `target`, `tmp`, `coverage`) and noise file extensions.
     - Filename sanitization: sanitize control characters and newlines in filenames to prevent preamble corruption.
     - Hard byte cap `<= 1200` bytes enforced at whole-line, valid UTF-8 rune boundaries. Append `...` if truncated.
2. In `internal/agent/repomap_test.go`:
   - Verify byte cap `<= 1200` bytes across small, large, and wide test repositories.
   - Verify deterministic ordering of output.
   - Verify absence of host toolcache path string in the preamble output.
   - Verify balanced inclusion of top-level code directories.

---

## Step 2: `read_file` & `read_file_full` ENOENT Sibling Hint

### Goal
When a model targets a non-existent file path, provide immediate sibling hints in the parent directory so the model knows the exact existing filenames without wasting turns or guessing.

### Problem Analysis
- In `internal/agent/tool_handlers.go:948` and `1020`, `handleReadFile` and `handleReadFileFull` currently return bare `ERROR: file not found: <path>`.
- Models have no indication whether the filename was slightly misnamed (`agent.go` vs `app.go`), casing was wrong, or extension was different.

### Technical Specification
1. In `internal/agent/tool_handlers.go`:
   - When `a.Exec.ReadFileBounded` returns `err != nil` and `errors.Is(err, exec.ErrFileNotFound)`:
     - Determine directory to inspect: `parentDir := filepath.Dir(args.Path)`. If `parentDir == ""` or `parentDir == "."`, probe `.`.
     - **Host-path leak prevention**: Always format the directory in model-facing output as workspace-relative (e.g. `.` for root, `internal/agent`, etc.), NEVER the host absolute canonical path.
     - **Fail-closed confinement**:
       - Confinement check: `canonicalParent, err := a.Exec.ConfinePath(ctx, parentDir)`. If `err != nil`, fail-closed: return the original bare `ERROR: file not found: %s` without hints.
       - Probe directory: `listing, err := a.Exec.ListDir(ctx, canonicalParent)`.
       - If `err != nil` and `errors.Is(err, exec.ErrFileNotFound)` and `parentDir != "."` and `parentDir != "/"`:
         - Attempt at most 1 ancestor fallback (in case the immediate subdirectory itself was misnamed):
           - `grandparent := filepath.Dir(parentDir)`.
           - Confine grandparent: `canonicalGrandparent, gerr := a.Exec.ConfinePath(ctx, grandparent)`.
           - If `gerr == nil`: `listing, err = a.Exec.ListDir(ctx, canonicalGrandparent)`. If successful, update target display directory to `grandparent`.
       - If `listing` fails or is empty, fail-closed: return original bare `ERROR: file not found: %s`.
     - **Ranking & Selection**:
       - Target file name: `base := filepath.Base(args.Path)`. Ext: `ext := filepath.Ext(base)`. Stem: `stem := strings.TrimSuffix(base, ext)`.
       - Parse entries from `listing`:
         - Retain trailing `/` on directories to indicate directories vs files.
       - Rank entries:
         1. Exact case-insensitive stem match (e.g. `agent.go` vs `Agent.go`).
         2. Case-insensitive substring match in stem.
         3. Same non-empty file extension (e.g. `.go` matching `.go`).
         4. Other entries.
       - Within each rank tier, sort lexicographically.
       - Pick top entries up to 12 entries and total hint length <= 500 bytes. Append `+K more` if entries exceed the limit.
     - Response formatting:
       `ERROR: file not found: %s (entries in %s: %s)`
     - **Invariants**:
       - Retain `"ERROR: file not found:"` prefix at start so existing error parsers, tests, and TUI miss detection remain compatible.
       - Never leak paths outside workspace confinement (strict `ConfinePath`).
2. Tests in `internal/agent/tool_handlers_test.go`:
   - Test non-existent file in existing dir produces sibling hint with matching extensions/stem prioritized.
   - Test non-existent file in non-existent subdir walks up at most 1 level.
   - Test directory with >12 files appends `+K more`.
   - Test root-level missing file hints without walking outside root.
   - Test that confinement rejection or executor failure fails closed to bare error without leaking paths.

---

## Step 3: `edit_file` CRLF Resilience & Contextual Mismatch Diagnostics

### Goal
Cut down editing failure loops by making `edit_file` resilient to CRLF/LF line-ending differences, reporting exact line numbers for duplicate matches, and providing a compact numbered context window on mismatch.

### Problem Analysis
- In `internal/agent/app.go:4415-4425`, `handleEditFile` performs strict byte-for-byte `strings.Count(cur, args.OldString)`:
  - If a file on disk has CRLF endings (`\r\n`) but the model sends LF (`\n`), count is 0.
  - If `count > 1 && !args.ReplaceAll`, error message says `appears %d times` with zero line numbers, forcing the model to re-read the file.
  - If `count == 0`, error message is generic with no indication where the text was supposed to be or how whitespace drifted.

### Technical Specification
1. **Empty `old_string` guard**:
   - Ensure `args.OldString == ""` continues to be rejected before normalization or search.
2. **CRLF / LF resilience**:
   - Line ending detection on `cur`:
     - Uniform CRLF: `strings.Contains(cur, "\r\n") && !strings.Contains(strings.ReplaceAll(cur, "\r\n", ""), "\n")`.
     - Uniform LF: `strings.Contains(cur, "\n") && !strings.Contains(cur, "\r\n")`.
     - Mixed: both `\r\n` and bare `\n` present.
   - If exact `strings.Count(cur, args.OldString) == 0`:
     - If `cur` has uniform CRLF or uniform LF:
       - Normalize `normCur := strings.ReplaceAll(cur, "\r\n", "\n")`.
       - Normalize `normOld := strings.ReplaceAll(args.OldString, "\r\n", "\n")`.
       - Normalize `normNew := strings.ReplaceAll(args.NewString, "\r\n", "\n")`.
       - If `strings.Count(normCur, normOld) > 0`:
         - If uniform CRLF: convert `effectiveOld := strings.ReplaceAll(normOld, "\n", "\r\n")`, `effectiveNew := strings.ReplaceAll(normNew, "\n", "\r\n")`.
         - If uniform LF: `effectiveOld := normOld`, `effectiveNew := normNew`.
         - Re-verify `effectiveCount := strings.Count(cur, effectiveOld)`. If `effectiveCount > 0`, use `effectiveOld` and `effectiveNew` for the edit!
     - If `cur` has mixed endings: do not silently rewrite line endings; retain exact matching.
   - If exact match succeeded (`count > 0`) on a uniform CRLF file with single-line `args.OldString` and multiline `args.NewString`:
     - Idempotently ensure `args.NewString` uses CRLF (`strings.ReplaceAll(strings.ReplaceAll(args.NewString, "\r\n", "\n"), "\n", "\r\n")`) so mixed line endings are not inadvertently created.
3. **Duplicate match line numbers (`count > 1 && !args.ReplaceAll`)**:
   - Find exact 1-based start line numbers of each occurrence of `args.OldString` in `cur`.
   - Scan occurrences progressively:
     - `1 + strings.Count(cur[:offset], "\n")`.
   - Collect up to 8 line numbers:
     `ERROR: old_string appears %d times in %s (at lines %s) — add surrounding context to make it unique, or set replace_all=true.`
   - If > 8 occurrences, format as `lines %s, ... +K more`.
4. **Nearest-context hint on `count == 0`**:
   - If `count == 0`:
     - Find the best non-trivial anchor line in `args.OldString`:
       - Extract non-empty trimmed lines from `args.OldString` with length >= 6 characters.
       - Search for the first unique exact match of a trimmed line in `cur`.
       - Do not use unbounded or low-threshold token overlap to avoid false/hallucinated matches.
     - If candidate anchor line `L` (1-based) is found in `cur`:
       - Extract window `[max(1, L-3), min(totalLines, L+3)]`.
       - Format lines using `%6d\t%s` (matching `formatFileView`).
       - Cap per-line length at 120 runes, and total window at <= 600 bytes at valid UTF-8 rune boundaries.
       - Append to error message:
         `ERROR: old_string not found in %s — read the file and copy the exact text (including whitespace, without the line-number prefix). Nearest match around line %d:\n%s`
5. Tests in `internal/agent/app_test.go`:
   - Test editing CRLF file with LF `old_string` succeeds and preserves CRLF.
   - Test single-line exact match with multiline `new_string` on CRLF file preserves CRLF.
   - Test mixed line-ending file falls back safely without corruption.
   - Test duplicate matches report accurate 1-based start line numbers.
   - Test `count == 0` reports nearest context window around target anchor line.

---

## Step 4: `find_files` & `search_files` Standard Directory Pruning

### Goal
Eliminate massive search noise and ctx token waste from `.git`, `node_modules`, `vendor`, and `.tmp` directories, while ensuring `.github/`, `.wakil/`, and root dotfiles remain searchable, and explicit searches inside vendor/tmp remain functional.

### Problem Analysis
- In `internal/agent/tool_handlers.go:1098-1100`, `find_files` runs `find <canonical> -type f -name <pattern> | head -n 200`. In repos with `.git/objects/`, `node_modules/`, or vendor trees, search floods with irrelevant object files.
- In `internal/agent/tool_handlers.go:1151-1159`, `search_files` runs `grep -rn -I` without directory exclusions.

### Technical Specification
1. In `internal/agent/tool_handlers.go`:
   - `find_files`:
     - Directory-only pruning: use `-type d \( -name .git -o -name node_modules -o -name vendor -o -name .tmp \) -prune` so regular files named `vendor` or `.tmp` are not pruned.
     - **Explicit search path handling**: If the caller explicitly targets an excluded directory (e.g. `path: "vendor"` or `path: ".tmp"` or subdirectories within them), do NOT prune that target. Check if `findPath` is at or under one of the excluded directory names; if so, run without the prune clause for that specific target.
     - Pruning expression when starting from workspace root or non-excluded ancestor:
       `find <canonical> \( -type d \( -name .git -o -name node_modules -o -name vendor -o -name .tmp \) \) -prune -o -type f -name <pattern> -print 2>/dev/null | LC_ALL=C sort | head -n 200`
     - **Critical guard**: Do NOT exclude all dotfiles. `.github/`, `.wakil/`, `.goreleaser.yaml` must match normally.
   - `search_files`:
     - Add `--exclude-dir=.git --exclude-dir=node_modules --exclude-dir=vendor --exclude-dir=.tmp` to `grep` invocation only when searching from an ancestor directory. If the caller explicitly passes `searchPath` pointing inside `vendor` or `.tmp`, omit `--exclude-dir` for that target.
     - Safe across GNU grep (Linux / Docker / hisn) and BSD grep (macOS DirectExecutor).
2. Tests in `internal/agent/tool_handlers_test.go`:
   - Test `find_files` prunes `.git`, `node_modules`, `vendor`, `.tmp` but finds files in `.github` or `.wakil`.
   - Test `find_files` with explicit `path: "vendor"` still searches inside `vendor`.
   - Test `search_files` excludes matches inside `.git` or `node_modules`.
   - Test `search_files` with explicit `path: "vendor"` still searches inside `vendor`.

---

## Step 5: TUI Ledger Exploratory Miss Folding

### Goal
Distinguish routine exploratory `file not found` probes from real operational errors in the TUI simple-mode phase ledger. Group exploratory misses cleanly into the `explore` summary line instead of rendering prominent multi-line `✗` failure blocks.

### Problem Analysis
- In `internal/tui/ledger.go:121-127`, any tool with `!e.ok` is placed in `exploreFail`.
- When an agent checks whether a file exists (`read_file` or `read_file_full` returns `file not found`), it gets rendered as a hard failure (`✗ internal/agent/agent.go (2ms) \n ERROR: file not found...`), creating visual alarm and misleading users into thinking the run failed.

### Technical Specification
1. In `internal/tui/ledger.go`:
   - Distinguish exploratory misses from genuine failures in `explore` class:
     - A tool entry `e` is an exploratory miss if:
       - `e.class == "explore"` and `!e.ok`
       - Tool name is in `read_file`, `read_file_full`, `list_dir`
       - `e.errSnippet` matches established prefix:
         - Starts with `ERROR: file not found:` or `file not found:` or `ERROR: no such file or directory:` or `no such file or directory:`.
     - Otherwise, genuine failures (permission denied, confinement rejected, syntax error, etc.) remain in `exploreFail`.
   - Rendering logic in `renderLedger`:
     - If `len(exploreOk) > 0`:
       - If misses exist: `· explored %s (%d not found, %s)`
       - If no misses: `· explored %s (%s)`
       - Duration sums all explore calls (`exploreOk` + `exploreMiss`).
     - If `len(exploreOk) == 0 && len(exploreMiss) > 0`:
       - `· probed %d %s (none found, %s)`
     - Real errors in `exploreFail` continue to render with `✗` and error snippet.
     - In `OutputModeDebug`, output remains verbatim (ledger only renders in `OutputModeSimple`).
2. Tests in `internal/tui/ledger_test.go`:
   - Test folding of `file not found` when other explore tools succeed.
   - Test folding when all explore tools are misses (`· probed 2 paths (none found, 15ms)`).
   - Test real errors (e.g. permission denied) still render `✗`.
   - Test mixed successes, misses, and real errors.
   - Test debug mode remains unaffected.

---

## Confinement & Safety Invariants

1. **Path Confinement**: All path probes and directory listings in `tool_handlers.go` must pass through `a.Exec.ConfinePath(ctx, path)` before calling `ListDir` or `ReadFileBounded`. Sibling hints must never traverse above the workspace root or leak host filesystem paths.
2. **Command Injection**: All model-supplied parameters in `find_files` and `search_files` are safely escaped using `shellQuote`.
3. **No Schema Changes**: All JSON tool schemas in `internal/tools/` and `prompts/*.txt` remain strictly identical. Verified via `git diff --exit-code b87a8cb7 -- internal/tools/ prompts/`.
4. **Untracked File Invariant**: `docs/plans/hisn-0.8.0-network-proxy-discovery.md` is verified untouched via SHA256 digest check before and after.

---

## Verification Plan

### Test Gates
- `git diff --exit-code b87a8cb7 -- internal/tools/ prompts/`
- `go test -count=1 -race ./internal/agent/...`
- `go test -count=1 -race ./internal/tui/...`
- `go test -count=1 -race ./internal/tools/... ./internal/exec/... ./internal/wiring/... ./cmd/wakil/...`
- `test -z "$(gofmt -l cmd internal prompts)"`
- `go vet ./...`
- `GOOS=darwin GOARCH=amd64 go vet ./... && GOOS=darwin GOARCH=arm64 go vet ./...`
- `sh scripts/check_deadcode.sh`
- `sh scripts/check_config_docs.sh`
- `sh scripts/check_go_version_pins.sh`
- `git status && git log --format='%h %G? %s' origin/master..HEAD`

---

## Amendment: Ledger Ordering, Shell/Other Folding, search_files Exit-2 & Unfenced Code Highlighting

### Baseline & Scope
- **Commit Baseline**: `f5dd569d` on `feat/core-tools-ergonomics`.
- **Target Files**:
  - `internal/tui/ledger.go` & `internal/tui/output_mode_ledger_test.go`
  - `internal/tui/tui_events.go`
  - `internal/tui/tui_view.go` & `internal/tui/view_smoke_test.go`
  - `internal/agent/tool_handlers.go` & `internal/agent/search_files_test.go`

### 1. Fold `shell` and `other` Groups in `OutputModeSimple` (`internal/tui/ledger.go`)
- **Other / Plumbing Folding**:
  - Discard successful zero-op waiting tools (`wait_for_completion`, `check_pending`) from the simple ledger.
  - Speculative `memory_forget` errors containing `not found` are treated as non-fatal misses.
  - Summarize active `other` tools into at most 1 quiet summary line (e.g. `· ran mashura__review, 2 memory ops (1.2s)`).
  - Unresolved operational errors remain visible with `✗` and snippet.
- **Shell Folding & Superseded Failures**:
  - Collapse successful shell calls into 1 line:
    - 1 command: `✓ <target> (<dur>)`
    - Multiple commands: `✓ ran N shell commands (last: <target>, <dur>)`
  - If a command failed mid-turn but the group's final command succeeded, fold earlier failures as `(K retries recovered)` rather than expanding stale failure snippets at turn end.
  - If the group's last command failed, expand `✗ <target>` with error snippet.
- **Edit Superseded Failures**:
  - If an edit on a file failed mid-turn but a subsequent edit on the same file succeeded later in the turn, suppress the stale intermediate failure.

### 2. Place Turn Ledger *Above* Assistant Response in Simple Mode (`internal/tui/tui_events.go`)
- In `finishWiringTurn` and `KindSessionError`, when `m.outputMode == config.OutputModeSimple`:
  - Invoke `m.commitToolTrailSummary()` before `m.flushStreaming()`, so visual order is `User Prompt` → `Phase Ledger` → `Assistant Final Response`.
  - In `OutputModeDebug`, keep `m.flushStreaming()` first, preserving exact debug item order and existing test contracts.

### 3. Fix `search_files` Exit-Status-2 (Missing Path & Bad Regex) (`internal/agent/tool_handlers.go`)
- **Missing Path**: Check path existence before invoking `grep`. If missing, return `a.formatFileNotFound(ctx, searchPath)` (`ERROR: file not found: ...`), providing sibling hints and enabling clean TUI ledger miss folding.
- **Invalid Regex**: If `grep` exits status 2, retry once with `grep -F` fixed strings. If matches are found, return results with `(matched literally via -F)`. If exit 1 with empty output, return `(no matches)`. If failure persists, surface `invalid regular expression: ...`.

### 4. Disable False Syntax Highlighting on Untagged Code Fences (`internal/tui/tui_view.go`)
- In `renderMarkdown`, inspect code fences: any opening fence with no language tag (e.g. ` ``` ` or ` ~~~ `) is rewritten to ` ```text ` before passing to Glamour/Chroma.
- Prevents Chroma heuristic guessing from styling hex commit hashes, words like `for`, `in`, `assert`, etc. as Python keywords in CLI output, while preserving full syntax highlighting on tagged fences (` ```go `, ` ```sh `, ` ```json `).
