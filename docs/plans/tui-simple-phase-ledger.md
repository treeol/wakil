# TUI simple-mode grouped phase ledger + live output-mode toggle

Status: proposal, not implemented. Scope: wire existing `config.OutputMode` (`debug`|`simple`, default `debug`, `internal/config/config.go`) through the TUI, make it switchable live, enrich tool-completion events, and render a 1–3 line grouped phase ledger per turn in simple mode. No new config key, flag, or env var.

## 1. Architecture & goals

Today the mode is dead on the wiring path: `ClientSnapshot.OutputMode` exists (`internal/core/sessionclient/facade.go`, populated from `app.Cfg.OutputMode` in `internal/wiring/facade.go`) but `NewTUIModelWithFacade` (`internal/tui/tui.go`) never reads it — only `ClipboardMode` — and `newBaseModel` hardcodes `OutputModeDebug`. `tuiModel.outputMode` is documented "startup-only, immutable".

Goals:

1. **Wire it:** `NewTUIModelWithFacade` sets `m.outputMode` from `snap.OutputMode` (empty/invalid → `OutputModeDebug` via `config.OutputModeIsValid`), beside the `clipboardMode` hydration. Direct construction keeps the `newBaseModel` default.
2. **Live toggle:** `Alt+V` and `F3` flip `debug`↔`simple` mid-session (idle, streaming, waiting), plus `/output` (§4). The field becomes TUI-local mutable state on the Bubble Tea update goroutine: no goroutines/channels/locks, no write-back to config or snapshot, so a restart restores the configured mode. Update the stale "immutable" comments on `ClientSnapshot.OutputMode`/`tuiModel.outputMode`.
3. **Ledger, not deletion:** simple mode currently hides every `iDiag` (thought lines, compaction), so a turn collapses to prompt+answer. Instead it shows one committed `turnLedger` per turn (§3); debug rendering stays byte-identical.

Non-goals: persistence across restart/`/resume`, proto schema changes (JSON codec only, same precedent as `ToolLine`), headless `wakil run` output (ignores new fields).

**Resumed items:** `convItemsFrom(snap.Conv)` (`internal/tui/session_view.go`) builds only `iUser`/`iAsst`/`iSys` items — tools are in the message history folded into those items, not separate `iDiag` items — so a resumed item never reconstructs a ledger. If a resumed item has `iDiag` with `ledger == nil`, it stays hidden in simple mode (same as existing `hideDiag` behavior), while in debug mode it renders its `text` verbatim.

## 2. Event and agent enhancements

Add optional, backward-compatible fields (zero = "unknown") to both payloads: in `internal/core/event/payloads.go` `ToolCallCompleted` gains `Target string` (primary arg digest, via `toolPrimaryArg`), `AddedLines, RemovedLines int` (edit tools only), `ErrorSnippet string` (bounded failure text, error/declined only); `internal/agent/msgs.go` `ToolResultMsg` gains the same four plus `DurationMs int64` (the event type has one; the agent message does not). Old JSON rows decode new fields as zero; `ToolCallCompleted.Validate()` gains negative added/removed checks mirroring `DurationMs`; copy-through in `internal/wiring/projection.go` (`agent.ToolResultMsg` → `event.ToolCallCompleted`, the single emission site).

Derivation in `internal/agent/turn_phases.go`, in/around `finalizeToolResult` (the only production `ToolResultMsg` emitter). One helper counts lines everywhere: `countLines(s)` returns 0 if `s == ""`, else `strings.Count(s, "\n") + 1`.

- **Duration:** record `start := time.Now()` per `ToolCallID` before dispatch (sequential `handleToolCall` path and before `runParallelSubagentBlock`); `DurationMs` at finalize is elapsed ms, clamped ≥ 0. Parallel-block entries carry block elapsed time (documented approximation; per-call timing later).
- **Target:** reuse `toolPrimaryArg(tc)` (`internal/agent/app.go`).
- **Added/RemovedLines** (edit tools only, only on `result.ok`, else 0; best-effort — ledger shows `+N −M` only when > 0, never invents a diffstat):
  - `edit_file`: `AddedLines = countLines(new_string) × occurrences`, `RemovedLines = countLines(old_string) × occurrences`. Parse `occurrences` from the result string `"edited ... — N replacement(s)"` (`handleEditFile` success format, `app.go`); if unparseable, default to 1 on success.
  - `write_file`: `AddedLines = countLines(content)`, removed 0.
  - `write` / `revise` (writer tools, not `tools.IsEditTool`): parse `+added`/`−removed` from the unified diff in `result.text` — count diff lines starting with `+` (excluding `+++` headers) as added, lines starting with `-` (excluding `---`) as removed.
  - `write_binary_file`, `delete_file`, `move_file`: leave 0 (unknown).
- **ErrorSnippet:** on `error`/`declined` only, the producer captures up to the last 6 lines of `result.text` (strip `ERROR:` prefix, trim trailing blank lines), truncated to ≤ 512 runes, suffix-preserving (cut from the head on a rune boundary so the tail survives).

## 3. Structured turnLedger & dual-mode rendering (`internal/tui`)

Extend the trail entry (populated in the `KindToolCallCompleted` handler in `tui_events.go`):

```go
type completedToolLine struct {
	name         string
	class        string // explore|edit|shell|other, from classifyTool
	target       string
	addedLines   int
	removedLines int
	durationMs   int64
	ok           bool
	errSnippet   string
	line         string // existing ToolLine, verbatim (debug path)
}

type turnLedger struct {
	entries []completedToolLine // snapshot at commit
}
```

- **Classification:** one centralized map in `internal/tui/ledger.go` is the only classifier (TUI must not import `internal/agent`); grouping/rendering consume `classifyTool(name)` only — `var toolClassByName = map[string]string{...}` filled from explicit lists, unlisted names default to `other`:
  - `explore`: `read_file, read_file_full, read_raw, search_files, find_files, list_dir, git_status, git_log, git_diff, git_blame, git_show, lsp_definition, lsp_references, lsp_hover, lsp_symbols, browser_navigate, browser_screenshot, browser_viewport, browser_click, browser_eval, browser_text, browser_html, browser_reduced_motion, open_url, google_search, google_maps, google_url_context, searxng_search`
  - `edit`: `write_file, write_binary_file, edit_file, delete_file, move_file, write, revise` — writer tools `write`/`revise` explicitly in edit (incl. legacy `write`)
  - `shell`: `run_shell, run_background, kill_process, read_process_log`
  - `other`: default for everything unlisted — `dispatch_subagent(s)`, `mashura__*`, MCP tools, memory/skills, `math_eval`, unknown names. LSP tools are read-only code intelligence and all `browser_*` tools are page inspection/action (not workspace mutation or shell), so both are `explore`.
- `convItem` gains `ledger *turnLedger` and `cacheMode config.OutputMode` beside `cache/cacheW` (cache must key on mode now that mode is mutable).
- **Commit:** `commitToolTrailSummary` (`tui_events.go`) keeps building today's summary string into `convItem.text` **verbatim** and additionally snapshots `m.turnToolTrail` into a `turnLedger` on the same item (both call sites: `finishWiringTurn`, `KindSessionError`). Safe because the trail is nilled at commit and in `clearWiringTurnState` exactly as today — entries are never mutated post-commit. A no-tool turn commits nothing.

Rendering (`renderItem` gains the mode — its only call site is the `refreshViewport` prefix build — and `hideDiag` becomes `hideDiag && kind == iDiag && ledger == nil`, which is also what keeps resumed `iDiag` items with `ledger == nil` hidden in simple mode, §1):

| Surface | `OutputModeDebug` | `OutputModeSimple` |
|---|---|---|
| Committed ledger item | `text` verbatim (all `TestToolTrail*` green unmodified) | grouped ledger below |
| Generic `iDiag` (thoughts, compaction/ctx-limit diagnostics) | shown | hidden (existing filter) |
| Live reasoning body | shown (`ctrl+e`) | hidden (existing gate) |
| Live tail | latest `N· ToolLine` line | compact 1-line-per-group summary (§3 live tail) |

Simple-mode committed rendering — one line per non-empty class group, fixed explore → edit → shell/other order, failures always visible with the snippet indented directly beneath the `✗` entry:

```
▸ explore 3 · read_file README.md, search_files q, list_dir
▸ edit 2 · edit_file main.go (+12 −3 · 40ms), write_file x.go (+30 · 5ms)
▸ shell/other 2 · run_shell make test ✗ 1.2s, dispatch_subagent ✓
    ui: FAIL TestX
    make: *** [test] Error 1
```

Entry mini-labels: `name + target` (fallback: name, then `ToolLine` body when `Target` empty — legacy events), `+A −R` only when non-zero, duration (`40ms`/`1.2s`, omitted at 0), `✗` on failure. Error tail: the TUI renders the producer-bounded `errSnippet` (≤ 6 lines, ≤ 512 runes, §2) as-is — ANSI-stripped, CRLF-normalized, up to 6 lines indented directly beneath the `✗` line, without complex omitted-line reconstruction (no head/tail selection, no `⋯ +N lines omitted` marker: the producer already suffix-truncated). Legacy fallback is `ResultPreview` only when `errSnippet` is empty, rendered the same way; if that is also empty the failed entry renders `(no detail)` — never silently dropped. Grouping/format helpers are pure functions (table-tested); wrapping stays `wrapAnsi`'s job, and the `prefixPlain` mirror covers copy/selection for free.

**Live tail:** mid-turn, the existing `toolTailLine` slot in `refreshViewport` renders a compact 1-line summary per active phase/group over the in-flight `turnToolTrail` (e.g. `▸ edit 1 · edit_file main.go (+12 −3) …`, refreshed per completion), keeping live-tail height small (≤ 3 lines, one per group) and postponing the multi-line error tail to the turn-end commit, where the committed ledger renders it under the `✗` entry. A mid-turn failure shows only its `✗` marker live. Debug mode keeps the current single replacing line untouched.

## 4. Keybinding & slash command

Keys (`handleKey` main switch in `tui.go`, beside `ctrl+o`/`f2` and `ctrl+e`; consumed, never forwarded to the textarea): `case "alt+v", "alt+V", "f3":` → `toggleOutputMode()` (flips field, `prefixDirty`, `refreshViewport`, flash), returning handled. (Confirm the exact `msg.String()` spelling `alt+v` yields in Bubble Tea with a key-simulation test, as for existing `alt+t`.) Precedence is inherited and load-bearing: the `stateConfirm` gate runs first and consumes every key, so `Alt+V`/`F3` during a pending approval neither toggle nor answer it; reverse-search and paste-suppression intercepts likewise run earlier. Works idle, streaming, and `stateWaiting`. Toggling sets `prefixDirty` (cache re-renders via `cacheMode`; an active selection defers rebuild through the existing `deferRebuild` path) and flashes `output: simple`/`output: debug`.

Slash command `/output` — TUI-local like `/info`, `/queue`, `/ask` (handled before facade `DispatchCommand`, never reaches the agent; add to both the idle pre-dispatch checks and the mid-turn switch in `handleKey`, so the `stateWaiting` slash fall-through covers waiting). Parse robustly with `strings.Fields(strings.TrimSpace(input))` — so bare `/output`, `/output` with trailing spaces, and `/output simple | debug` all parse identically:

```go
fields := strings.Fields(strings.TrimSpace(input))
switch {
case len(fields) == 1 && fields[0] == "/output":
	toggle()
case len(fields) == 2 && fields[0] == "/output" &&
	(fields[1] == "simple" || fields[1] == "debug"):
	setMode(fields[1]) // idempotent
default:
	flash("· /output: usage is /output [simple|debug]") // no change
}
```

Registration (all three, or existing tests fail): (1) `internal/tui/complete.go`: `{name: "/output", hasArgs: true}` in `allTUICommands`; `"/output"` case in `computeSlashCompletion` offering `simple`, `debug`. (2) `internal/tui/complete_commands_test.go`: add `"/output"` to `tuiLocalCommands` (keeps `TestAllTUICommandsMatchDispatcher` honest). (3) `internal/agent/commands.go`: `/output` line in `helpTextTUI` (help only, no dispatcher case; required by `TestHelpTextMentionsAllCommands`).

## 5. Verification & test plan

Tests assert on `plain(m.View())`/state via the existing harness (`newTestTUI`/`step`/`evt`/`fakeFacade`):

- `internal/tui/output_mode_test.go`: snapshot wiring (`snap.OutputMode=simple` → model simple; empty/invalid → debug); `Alt+V`/`F3` toggle flips rendering live (compaction `iDiag`, live reasoning body) and is ignored in `stateConfirm`; `/output`, `/output ` (trailing spaces), `/output simple` (idempotent), `/output debug`, `/output bogus` (usage, no change), mid-turn and waiting forms via the real Enter path.
- `internal/tui/tooltrail_test.go`: existing `TestToolTrail*` pass **unmodified** (debug verbatim); plus entry-field assertions (class/target/delta/duration/errSnippet from payload) and legacy zero-field events still count.
- Dedicated ledger tests (new `internal/tui/ledger_test.go`): `classifyTool` table over the centralized map (`write`/`revise` → edit, `lsp_*`/`browser_*` → explore, shell set, unlisted/MCP → other); grouping table (fixed group order, empty groups omitted, shell/other merged, counts derived); render contains targets, `+A −R`, durations, `✗`; error tail renders the producer snippet verbatim indented under `✗` (≤ 6 lines, last line survives, ANSI-free, no omitted marker, empty → `(no detail)`); simple hides generic `iDiag` but shows ledger, resumed `iDiag` with `ledger == nil` hidden in simple and shown as text in debug, debug shows summary text with no ledger lines; cache invalidation on toggle (`cacheMode` flips, non-ledger caches untouched); simple live tail is one compact line per group with no error tail mid-turn (tail appears only after commit) vs debug latest-line; narrow widths (0–5 cols) don't panic.
- `internal/core/event` codec test: round-trip with new fields set; `Validate` rejects negative line counts. `internal/wiring` projection test: fields copied `ToolResultMsg` → `ToolCallCompleted`. Agent tests (fake-executor pattern from `app_seam_test.go`): `countLines` table (`""`→0, `"a"`→1, `"a\nb"`→2); `edit_file` success carries `AddedLines/RemovedLines > 0` with occurrences parsed from `"edited ... — N replacement(s)"` (incl. `replace_all` N>1 and unparseable → 1), `DurationMs ≥ 0`; `write`/`revise` added/removed counted from diff `+`/`-` lines excluding `+++`/`---` headers; failed `run_shell` carries an `ErrorSnippet` of ≤ 6 lines / ≤ 512 runes ending in the last error line.

Gates (per `AGENTS.md` pre-push checklist):

```sh
go test ./internal/tui/ ./internal/core/event/ ./internal/wiring/ ./internal/agent/
go test -race ./...
golangci-lint run
deadcode -test ./...
test -z "$(gofmt -l cmd internal)" && go vet ./...
sh scripts/check_config_docs.sh   # no new key; run anyway if docs move
```

## 6. Implementation order

1. Event/agent fields + derivation + projection (§2), with codec/projection/agent tests.
2. `completedToolLine` fields + centralized `classifyTool` map + `turnLedger` commit (§3 data path); `TestToolTrail*` still green, debug verbatim.
3. Rendering: `hideDiag` exception, `cacheMode`, grouped render + verbatim error tail, compact simple live tail; ledger tests.
4. Snapshot wiring + `Alt+V`/`F3` + `/output` + the three registration sites (§§1, 4).
5. Full gates (§5).
