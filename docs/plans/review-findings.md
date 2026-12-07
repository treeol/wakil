# Review Findings Fix Pass — v0.8.27

## Baseline

- Branch: `fix/review-findings` from `origin/master` at `1bfd8ce3` (includes PR #65 merge of `fix/0.8.26-cleanup-signed` + PR #53 docs/stdio-protocol).
- Newest tag: `v0.8.26` (at `ffeb9c7e`). Next patch: `v0.8.27`.
- The review report (`results/review-recent-changes.md`) says "master at 5ed30e96". Commit `5ed30e96` is "Merge pull request #61 from treeol/feat/roles-writer" — an ancestor of v0.8.24. The report also covered `origin/fix/0.8.26-cleanup-signed` (now merged into master via PR #65). So the review covered 5ed30e96 + the cleanup branch, which is now v0.8.26 on master.
- `fix/0.8.26-cleanup-signed` IS merged into origin/master. `fix/0.8.26-cleanup` is NOT merged (separate branch, not relevant).

## Verification Summary (F1–F19)

Each finding was re-verified against the code on `origin/master` (1bfd8ce3):

| Finding | Status | Location | Failing test first |
|---------|--------|----------|-------------------|
| F1 | CONFIRMED | docs/roles-reader.md:6,170-175 | Doc-only, no test |
| F2 | CONFIRMED | internal/config/config.go:906-908,4025-4031 | Doc-only, no test |
| F3 | CONFIRMED | internal/proxy/cost.go:451-493,499-540 | TestReplaceRestoreRows_PreservesTokenMaps |
| F4 | CONFIRMED | scripts/ab-roles.sh:621 | Shell test (exit 137 = timeout) |
| F5 | CONFIRMED | scripts/ab-roles.sh:239,320,387-391 | Shell test (per-run HOME isolation) |
| F6 | CONFIRMED | docs/roles-reader.md:148-149 | Doc-only, no test |
| F7 | CONFIRMED | internal/agent/read_with_reader.go:229-231 | TestCallReaderDigest_RuneSafeTruncation |
| F8 | CONFIRMED | internal/counsel/oracle.go:683-686 | Doc-only, no test |
| F9 | CONFIRMED | internal/agent/commands.go:940,996 | TestModelCommand_CaseInsensitiveAndExtraArgs |
| F10 | NOT REPRODUCED (as cap exceedance) | internal/agent/read_with_reader.go:114-125,197-200 | Doc-only |
| F11 | CONFIRMED | internal/proxy/cost.go:87-95,163,192-194 | TestCostTracker_CatCacheWriteTok |
| F12 | CONFIRMED | internal/agent/writer.go:1937-1964,201-220 | TestRestoreFSWorkspaceSnapshot_PreservesMode |
| F13 | CONFIRMED | internal/proxy/cost.go:152-155 | No code change (first category stays) |
| F14 | CONFIRMED | internal/exec/exec.go:404-411,853-859 | Doc-only or backlog (size rule) |
| F15 | CONFIRMED | docs/cache-discovery.md:74-79,121 | Doc-only, no test |
| F16 | CONFIRMED | internal/agent/read_with_reader.go:75-88,138 | TestReadWithReader_CommandPathCapCheck |
| F17 | CONFIRMED | internal/agent/read_with_reader.go:83 | TestReadWithReader_JSONSafeShellArgs |
| F18 | CONFIRMED | internal/agent/read_with_reader.go:229-231 | (same test as F7) |
| F19 | CONFIRMED | internal/proxy/cost.go:519 | (same block as F3) |

### F10 detail
The subagent verified that the cap check at lines 114-123 is structurally per-target, but the counter is re-read each iteration and incremented synchronously at lines 197-200. Later targets block at the cap (max 8). The per-turn cap is shared with the condensation gate by design. F10 is doc-only: document how the shared cap works in docs/roles-reader.md.

### F12 detail
The subagent confirmed: `restoreFSWorkspaceSnapshot` (lines 1937-1964) uses `WriteFileBytes` which always writes with mode 0644 (direct) or container-default (Docker). The `workspaceSnapshot` struct (line 219) only stores `files map[string][]byte` — no mode info. The `captureFSWorkspaceSnapshot` (lines 1911-1933) calls `StatFile` but only uses the size, discarding mode. The `WriteFileBytes` interface (exec.go:83) has no perm parameter. A chmod-only change is invisible (bytes.Equal skip at L1956); a deleted executable recreated via WriteFileBytes gets 0644, losing +x.

### F13 detail
The subagent confirmed the code at cost.go:153-154 promotes from main to the first non-main category (one-way). The review report said "last-seen" but the code is first-non-main-wins. The finding says "keep the first category" — the code already does this for the Category field. No code change needed for F13.

## Implementation Blocks

### Block 1 — Cost tracking (internal/proxy/cost.go)
- **F3**: Add `mergeCatTok` calls in both `ReplaceRows` and `RestoreRows`, in BOTH branches: (a) populate `e` from `r` (not gated on `r.Priced` — tokens are tracked for unpriced records too), and (b) merge `e` into `existing` in the `existing != nil` branch (with zero fallback totals). Mirrors the `mergeCatUSD` pattern at lines 469/472 and 515/518.
- **F19**: Fix the inline comment at cost.go:519 from "Merge to avoid double-count on repeated restore" to "Add (double-counts on repeated restore, matching the doc comment above)."
- **F11**: Add `CatCacheWriteTok map[string]int64` to `costEntry` (after line 95) and `CostRow` (after line 266). Populate it in `RecordCategorized` (after line 194). Extend `mergeCatTok` with a `cacheWriteSrc map[string]int64` parameter AND a `cacheWriteTok int64` fallback scalar — handle `len(cacheWriteSrc) == 0` independently from the other maps so a legacy row with CatInTok present but no CatCacheWriteTok does not silently drop CacheWriteTok. Export it in `rowFromEntry`, import it in `RecordRow`, and pass it in `ReplaceRows`/`RestoreRows` (both branches). Add `cache_write` (omitempty) to `tokens_by_role` JSON output (additive, backward-compatible).
- **F13**: No code change to behavior. Fix the misleading comment at cost.go:152 ("keep first non-main?") to accurately describe the "promote main to first non-main" behavior. The per-category maps carry the real split; Category is only a fallback.
- **F3 test note**: ExportRows yields one row per source, so an export→replace round trip never hits the merge branch. Tests must hand-build duplicate-source rows and pre-populated trackers.
- **Failing test**: `TestReplaceRestoreRows_PreservesTokenMaps` — covers: (1) export→replace round-trip preserves CatInTok/CatOutTok/CatCachedTok; (2) duplicate-source rows in the input; (3) RestoreRows into a tracker that already has maps for the same source; (4) a legacy row with nil maps (fallback to category); (5) an unpriced row with tokens.
- **Failing test**: `TestCostTracker_CatCacheWriteTok` — record with CacheWriteTok, verify CatCacheWriteTok map is populated per category, verify it survives row round-trip, and verify a legacy row (CatInTok present, CatCacheWriteTok nil, CacheWriteTok > 0) attributes cache-write to the fallback category.

### Block 2 — read_with_reader and /model (internal/agent)
- **F16**: Add `readerCallsThisTurn >= maxCalls` cap check BEFORE `handleRunShell` at line 83 (the shell-command path), after the sensitive-path and read-only checks. Return a cap-reached notice string. The command must NOT execute when the cap is reached.
- **F17**: Replace `fmt.Sprintf(`{"command":%q}`, cmd)` at line 83 with `json.Marshal` of a struct `struct{ Command string `json:"command"` }{cmd}`. Extract an argument-building helper for unit testing; test with `\x00`, `\a`, `\v` (not `\t` which is valid JSON), and non-ASCII text.
- **F18+F7**: Replace `digest = digest[:readerMaxDigestChars*2]` at line 230 with rune-safe truncation: find the largest byte boundary at or before `readerMaxDigestChars*2` bytes using `utf8.RuneStart`, append a one-line notice `[reader digest truncated to N runes]` where N is the actual kept rune count. The notice may push the result past the byte budget — this is intended (cap applies to reader text before the notice). F7 and F18 are one fix with two finding IDs.
- **F10**: No code change. Document in docs/roles-reader.md.
- **F9**: In commands.go, replace `fields[1] == "reader"` with `strings.EqualFold(fields[1], "reader")`, `fields[1] == "writer"` with `strings.EqualFold(fields[1], "writer")`, and `name == "off"` with `strings.EqualFold(name, "off")` (both reader and writer). Add extra-args rejection BEFORE any state mutation: if `len(fields) > 3` for reader/writer, return a usage error; if `len(fields) > 2` for plain `/model`, return a usage error. Model values themselves are NOT case-folded — only `fields[1]` and `off`.
- **Failing test**: `TestReadWithReader_CommandPathCapCheck` — verify that when readerCallsThisTurn is at max, the command path returns a cap-reached notice AND the command did not execute.
- **Failing test**: `TestReadWithReader_JSONSafeShellArgs` — verify that a command with `\x00`, `\a`, `\v` produces arguments that round-trip through `json.Unmarshal` into `{command: cmd}` byte-for-byte.
- **Failing test**: `TestCallReaderDigest_RuneSafeTruncation` — verify that a digest with multi-byte UTF-8 at the truncation boundary is cut on a rune boundary, has a truncation notice with the actual rune count, and `utf8.ValidString(result)` is true.
- **Failing test**: `TestModelCommand_CaseInsensitiveAndExtraArgs` — verify `/model Reader x` matches reader, `/model Writer x` matches writer, `/model reader OFF` disables reader, `/model reader x y` gives an error, `/model x y` gives an error, and that state is NOT mutated after the error cases.

### Block 3 — Writer rollback (internal/agent/writer.go)
- **F12**: Scoped to non-git rollback only. The `workspaceSnapshot.files` stores only `map[string][]byte` — no mode. `StatFile` returns size only. `WriteFileBytes` has no perm arg. A chmod-only change is invisible (`bytes.Equal` skip at L1956); a deleted executable recreated via `WriteFileBytes` gets 0644, losing +x.
  - **Approach**: Use `RunShell` (stat/chmod) to capture and restore modes, not `os.Stat` — stays executor-backed and uniform across direct/docker/hisn. Capture modes via `stat -c '%a'` (Linux) in `captureFSWorkspaceSnapshot`. In `restoreFSWorkspaceSnapshot`: (a) compare mode before the `bytes.Equal` skip — if only mode differs, chmod and continue; (b) after `WriteFileBytes`, chmod to the original mode. This should stay under 150 lines.
  - **Git path**: git tracks only the exec bit (100644 vs 100755); `checkout-index` recreates it. State this explicitly in the code comment.
  - **Size concern**: If this exceeds 150 lines of non-test code, document the gap and move to backlog.
  - **Failing test**: `TestRestoreFSWorkspaceSnapshot_PreservesMode` — cases: (1) modify+fail on an executable file → rollback restores content AND mode 0755; (2) chmod-only change (content unchanged) → rollback restores the original mode.

### Block 4 — A/B script (scripts/ab-roles.sh)
- **F4**: Change line 621 from `if [ "$_run_rc" -eq 124 ]` to `if [ "$_run_rc" -eq 124 ] || [ "$_run_rc" -eq 137 ]`.
- **F5**: Give each run its own private HOME subdirectory under `AB_CFG_TMP`. In `run_one`, create `$AB_CFG_TMP/${_task}-${_arm}-${_repeat}` as the per-run HOME, and pass that as `home` to `launch_wakil` instead of `$AB_CFG_TMP`. Clean it up after the run.
- **Note for docs**: Add a note that summaries produced before this fix shared state between runs.
- **Tests**: Shell tests with recorded fixtures only (not live runs).

### Block 5 — Sandbox TMPDIR (F14)
- **F14**: Docker backend: give each session its own TMPDIR subdirectory and remove it when the session ends. If this exceeds the size rule (~150 lines of non-test code), document the shared directory and how to clean it instead, and move the code change to backlog.
- **CONFIRMED**: The TMPDIR is at a fixed host path `~/.wakil/sandbox-home/tmp`, shared across sessions and workspaces, never auto-cleaned (exec.go:853-859, 404-411).

### Block 6 — Mashūra cache markers (F8)
- **F8**: No behaviour change. Document in docs/configuration.md that Mashūra panel calls to Claude models always carry cache markers, independent of an endpoint's `cache_control` setting.
- **CONFIRMED**: `anthropicCacheOn` (oracle.go:683-686) checks only the model string, not the endpoint's `cache_control` flag.

### Block 7 — Docs and README
- **F1**: Remove the "writer is a later release" and "Writer role (reserved)" / "parsed but rejected" statements from docs/roles-reader.md.
- **F2**: Update comments in internal/config/config.go (lines 906-908, 4025-4031) to reflect that the writer is implemented and validated.
- **F6**: Update docs/roles-reader.md line 148-149 to reflect that the reader runs inside subagents by default when `roles.reader.subagents` is true.
- **F15**: Mark the GAP at docs/cache-discovery.md lines 74-79 as resolved in place.
- **F10**: Document in docs/roles-reader.md that the per-turn cap is shared between condensation and `read_with_reader`, and how it is counted.
- Go through every file under docs/ that describes features changed since v0.8.21 and verify every statement matches the code.
- docs/configuration.md: list every config key added since v0.8.21 with default and meaning; `scripts/check_config_docs.sh` must pass.
- README.md: bring the feature overview up to date (roles, GPU, cost tracking, sandbox). Short example for setting a reader and a writer on their own endpoint. No internal host names, IPs, private repo names.
- CHANGELOG.md entry for v0.8.27.

## Close-out
1. Mashūra final review of the full diff against origin/master. BLOCKING only, max 2 rounds.
2. Push the branch, open a PR. Run host_verify on the pushed head commit. Wait for CI.
3. All green: merge, wait for master CI, tag v0.8.27 signed, publish the release.
4. Final report: per finding FIXED / NOT REPRODUCED / DOCUMENTED / MOVED TO BACKLOG with commit ids and test output.
