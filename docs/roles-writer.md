# Model roles: the writer

When the writer role is enabled, the main model acts solely as the orchestrator:
it plans, inspects code, specifies changes, reviews raw diffs and check output,
and talks to the user — it does not write file content directly. All file
creation and edits are delegated to the writer model via two tools: `write` and
`revise`.

Off by default. When `roles.writer.model` is unset (and not enabled via
`/model writer <model>`), Wakil's requests, tool list, and behavior are
byte-identical to having no writer configured.

## Turning it on

Two ways to enable the writer role:

**Config** (`config.json`):

```json
"roles": {
  "writer": {
    "model": "anthropic/claude-sonnet-4-6",
    "max_rounds": 3,
    "timeout_seconds": 300
  }
}
```

- `roles.writer.model` (default `""`, off): model ID used for the writer on the
  active endpoint (same provider/backend mechanism as main).
- `roles.writer.max_rounds` (default `3`): total rounds per `write` run (1
  initial `write` plus up to `max_rounds - 1` `revise` calls). `0` uses the
  default; negative values fail config load.
- `roles.writer.timeout_seconds` (default `300`): per-round timeout in seconds.
  `0` uses the default; negative values fail config load.

**Session command** (interactive TUI, persisted per repo):

```
/model writer <model>     enable or switch the writer model for this session
/model writer off         disable the writer and restore main's direct edit tools immediately
/model writer             show the current writer model (or off)
/model                    list main, reader, and writer lines
```

When enabled, the TUI status bar displays `writer:<model>`.

## How main and the writer work together

1. **Tool swap on main.** While the writer is on, main's direct file-writing
   tools (`write_file`, `edit_file`, `write_binary_file`, `delete_file`,
   `move_file`, `apply_skill_template`) are removed from its tool list and
   blocked at dispatch (and edit-tier subagents are disabled). Two tools replace
   them:
   - `write(spec, files, checks)` — starts a fresh writer run. `spec` describes
     what to produce and all constraints; `files` lists the workspace paths the
     writer should read and may change or create; `checks` is an optional list
     of shell commands that must pass after the edit.
   - `revise(notes)` — sends follow-up instructions to the active writer run,
     continuing the writer's own conversation context so it does not have to
     re-read everything from scratch.
2. **Writer execution.** The writer runs synchronously (main waits) inside the
   same sandbox and workspace directory as main. Its tool set is restricted to
   file reading, file editing/writing, and `run_shell`. It cannot call `write`,
   `revise`, Mashūra counsel tools, subagents, memory/staging/skills, MCP, or
   LSP tools — both schemas and dispatch enforce this allowlist. The writer sees
   the spec, the listed files, repository `AGENTS.md`, and active language style
   guides — never main's conversation transcript.
3. **Raw return to main.** After the writer finishes, Wakil runs each command in
   `checks` (gated through the same `run_shell` confirmation and destructive-
   command rules as main) and computes the cumulative unified diff from before
   round 1. The return to main includes:
   - the writer's short note (what it changed and anything it could not do),
   - the list of files changed, plus any files changed outside the listed `files`
     (explicitly listed so main always sees out-of-list edits),
   - every check command with its exit code, pass/fail status, and raw output
     tail, and
   - the raw unified diff (inline up to 256 KiB; larger diffs spill to the
     toolcache with a full-diff pointer).

   Diffs and check output always reach main raw — `write` and `revise` results
   bypass the reader role and tool-result condensation.
4. **Live TUI visibility.** While the writer runs, the TUI opens a writer tab
   showing tool calls, files touched, and check results as they happen, and
   folds the run's cost under the `writer` role.

## Round cap

Each `write` call starts a fresh run with a cap of `roles.writer.max_rounds`
total rounds (default `3`: one `write` plus up to two `revise` calls).

If main calls `revise` once the cap is already reached, Wakil does not invoke
the writer model again; it returns `"round cap reached"` along with the current
cumulative diff, check results, and last writer note. Main can then report the
state to the user or start a fresh `write()` with a revised spec.

## Failure and rollback

Before every `write` or `revise` round, Wakil snapshots the workspace: in git
repos it writes a temporary-index tree object (leaving your real index and
`HEAD` untouched during capture) and backs up `.git/index` and `HEAD`; in
non-git directories it takes a bounded, executor-backed file snapshot (up to
2,000 files / 32 MiB, skipping `node_modules`, `vendor`, and symlinks).

If the writer backend returns an error, times out (`timeout_seconds`), stops
abnormally (e.g. iteration or budget exhaustion), or produces an empty result
(no file changes and no note):

- Wakil restores the workspace to the exact pre-round snapshot using a detached
  rollback context, removing any stray newly created files, reverting partial
  edits, and restoring `.git/index` and `HEAD` (while preserving pre-existing
  uncommitted and staged work from before the call).
- On a failed `revise`, the writer's conversation is restored from a deep clone
  taken before that round (and its tool cache cleared) so earlier successful
  rounds remain intact.
- On a failed new `write`, any earlier active writer run is cleared so a
  subsequent `revise` cannot act on a stale run.
- The tool returns a clear `ERROR: ... working tree restored to pre-call state`
  to main so it can retry or report the failure to the user.

Running `/model writer off` clears the active writer run and restores main's
direct file-writing tools immediately for the next turn.

## Reading costs

Every writer model call is recorded under role `"writer"` (model, input/output/
cached tokens, USD cost):

- **Session cost summary:** when the writer is active or has spend, the per-role
  tail includes `writer $X.XX` alongside `main` (and `reader`, `subagent`,
  `mashura`, `aux` when non-zero):

  ```
  session cost: $0.18 | tokens: 8k in, 2k out (main $0.12 · writer $0.06)
  ```

- **TUI info panel:** the cost split line shows `writer` when writer spend is
  non-zero.
- **Headless JSON (`wakil run --result-json`):** writer spend and token counts
  land in `cost_by_role["writer"]` and `tokens_by_role["writer"]` (`in`, `out`,
  `cached`), and call counts land in `writer_calls` and `writer_revisions`
  (omitted when zero).
