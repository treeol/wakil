# Model roles: the reader

Wakil can condense large tool results on a cheaper model before they reach
the main model. The reader role spends its own cost; the main model never
sees the raw bytes it distilled. The writer role is documented separately
in [docs/roles-writer.md](roles-writer.md).

## Enabling

Off by default (reader model unset = byte-identical behavior to before).
Two ways to turn it on:

**Config** (`config.json`, per-repo `/model reader` wins over it):

```json
"roles": {
  "reader": { "model": "anthropic/claude-haiku-4-5-20251001", "threshold_tokens": 8000 }
}
```

**Session command** (interactive TUI):

```
/model reader <model>     set the session reader model
/model reader off         disable for the session
/model reader             show the reader line
/model                    lists main + reader + writer lines
```

The reader runs on the **active endpoint** with the same backend/provider
mechanism as main. The default is **8,000 estimated tokens** (about 32 KB
at four bytes per token), independent of the tool-result cap. Under-threshold
results, including narrow `read_file` windows, follow the existing cap rules.

## Token budgets (v0.8.26)

Two optional per-role settings control how much output the reader call may
produce and whether a reasoning/thinking budget is sent with it:

- `roles.reader.max_tokens` — the reader's output budget (type `*int`;
  unset = inherit). Precedence: `roles.reader.max_tokens` (when set) >
  endpoint `max_tokens` (when > 0) > built-in fallback **8192**. With no
  role override and no endpoint `max_tokens`, the reader gets 8192 tokens —
  headroom for the ~1000-token (4000-char) digest cap plus thinking on
  reasoning models.
- `roles.reader.reasoning` — the reasoning/thinking spec, same shape as
  `mashura_roles.<name>.reasoning` (e.g. `"reasoning": {"effort": "medium",
  "max_tokens": 4096}`). Unset (nil) = provider default: no reasoning
  field is sent, which is today's behaviour.

A role budget above the model context can 400 (some servers reject a
request whose `max_tokens` exceeds the context window) — lower it.

## Tool eligibility

`roles.reader.tools` defaults to `["run_shell", "read_file", "search_files"]`.
An explicit array replaces the defaults; `[]` disables condensation. Only the
seven tools marked eligible below can be selected. Unsupported names are a
configuration error. All other tools (including future tools and dynamic MCP
names) are never eligible. Common credential paths and recognizable secret
shapes bypass the reader. These checks are not exhaustive: enabling a reader
authorizes a second model to receive eligible raw results, including bytes
main might otherwise have received only as a preview. Choose a model you trust
with that data.

| Tools | Eligibility and reason |
|---|---|
| `run_shell` | Eligible by default for successful output only; recognized diff, command-error and test-failure output is preserved. |
| `read_file` | Eligible by default; large file views are summarized, but toolcache recovery is excluded. |
| `search_files` | Eligible by default for large match lists, except toolcache recovery. |
| `list_dir`, `find_files`, `git_log`, `git_status` | Optional eligibility; large inventories or history listings. |
| `git_diff`, `git_show`, `git_blame` | Never; preserve patches, object contents, and exact source attribution. |
| `edit_file`, `write_file`, `write_binary_file`, `move_file`, `delete_file` | Never; preserve mutation results. |
| `read_file_full`, `read_raw` | Never; exact readback. |
| `run_background`, `read_process_log`, `kill_process` | Never; preserve lifecycle status and logs that may contain failures. |
| `dispatch_subagent`, `dispatch_subagents`, `check_pending`, `wait_for_completion`, `collapse_context`, `load_module`, `mashura__*` | Never; task, review or context-management results are already structured or exempt. |
| `load_skill`, `list_skills`, `skill_search`, `skill_history`, `save_skill`, `update_skill`, `forget_skill`, `apply_skill_template`, `capture_skill_template`, `check_skill_template` | Never; preserve references and skill-operation results. |
| `memory_get`, `memory_list`, `memory_search`, `memory_put`, `memory_forget`, `memory_promote`, `memory_reject`, `memory_promote_from_staging`; `staging_get`, `staging_get_many`, `staging_list`, `staging_put`, `staging_delete` | Never; preserve stored data, provenance and operation status. |
| `lsp_*`, `browser_*`, `searxng_search`, `searxng_url_read`, MCP tools | Never; preserve typed or externally sourced results. |
| `math_eval`, `open_url`, `finalize_goal`, other unlisted tools | Never; exact result or operation status, not an eligible reader source. |

Errors and nonzero command exits always bypass the reader. For shell output
that reports success, the reader also checks for recognizable diff and failure
markers; arbitrary program output cannot always be classified from text alone.

## Digest + read_raw

When a result exceeds the threshold and is condensable:

1. The raw result is spilled to the toolcache spill (today's spill IS the
   ref — one spill, never two).
2. The reader produces a **digest**; every concrete claim must carry a
   pointer (`file:line` or `(lines N-M)`) — the harness requires the
   pointers in the prompt and `read_raw` makes them checkable.
3. The digest handoff is `digest + "\n[full content at: <spillPath>]"` —
   the trailing marker is the same shape `read_file` already knows, so
   dedup extraction and archive recovery keep working.

`read_raw(ref, start_line, end_line)` fetches exact passages of the spill
by line window — the primitive digest pointers resolve against:

- `ref` is the absolute spill path; `start_line` defaults to 1,
  `end_line` to `start_line + 399` — there is **no whole-file mode**.
- Bounds (server-side, not prompt-side): **400 lines max** and **32 KiB
  max** per call (line-safe cut, marker notes the cut). `end < start` and
  negative starts are rejected.
- Confinement is the same two-layer check `search_files` uses: the ref
  must lie **inside this session's own toolcache directory**
  (`OwnToolCachePath`) AND resolve under the toolcache root via `os.Root`
  (`ReadHostCacheFile`). A ref outside, or another session's spill, is a
  clean `ERROR`. A dangling ref (pruned/expired spill) is a clean
  `ERROR: spill no longer available` — never a panic.
- Results carry line numbers, so pointers in digests resolve exactly.
  `read_raw` results themselves are capped by `CapOrStub` as usual; a
  400-line window is already small. Repeated `read_raw` windows re-read
  the spill (the spill is never mutated).
- `read_raw` and toolcache recovery via `read_file` or `search_files` are
  never digested again. For an edit, fetch the exact lines with `read_raw`;
  copy `old_string` verbatim without line-number prefixes. `edit_file`
  checks the current file for an exact match before offering a diff.

The `read_raw` schema is **gated**: it is advertised in the outgoing tools
array only when the reader is enabled or has produced a spill this
session, so `/model reader off` mid-session doesn't strand refs and a
session with the reader off carries a byte-identical tools array.

## Reliability contract

The reader **never blocks or fails a turn**:

- One Stream call, 30s timeout derived from the turn context, no retry.
  A user interrupt cancels the reader and is **not** counted as a
  fallback.
- Any reader error, timeout, empty digest, length-cut, or no-benefit
  digest (digest as large as the capped raw) → **fall back to today's
  behavior** for that result and log `reader fallback: <reason>`. The
  fallback reuses the single spill.
- **Circuit breaker**: 3 consecutive fallbacks latch the reader off for
  the session (a bad model name costs ≤ 3 calls, not one per large
  result). `/model reader <model>` resets it.
- **Per-turn cap**: at most 8 reader calls per turn. The cap is shared
  between tool-result condensation and `read_with_reader` calls — each
  `read_with_reader` invocation counts as one reader call against the
  same per-turn counter. When the cap is reached, further condensation
  falls back to raw text and further `read_with_reader` calls return a
  cap-reached notice instead of executing.
- **Budget first**: if the session budget is exhausted the reader is not
  called at all (no wasted spend when the budget would stub anyway).
- **Input bound**: results over 128k chars skip the call (a guaranteed
  paid failure).

**Known limit:** Parent subagent summaries bypass the reader (they are
already structured digests). The reader runs inside subagent turns when
`roles.reader.subagents` is `true` (the default); set it to `false` to
keep subagent results raw. The reader block is copied into child config
at dispatch (writer stays cleared).

## Per-role costs

Every model call is recorded with its role (`main`, `reader`, `mashura`,
`subagent`, `aux`): model, tokens in/out, cost. The session cost display
splits by role:

```
session cost: $0.12 | tokens: 3k in, 1k out (main $0.10 · reader $0.02)
```

The tail lists every non-zero category in fixed order and sums to the
total. When the reader has never been on, the summary is the single-line
form (unchanged). Headless runs (`wakil run --result-json`) carry
`cost_by_role`, `tokens_by_role`, `reader_calls`, `reader_fallbacks`,
`read_raw_calls`, `reader_last_decision` (the eligibility gate's last
outcome — `fired` or the rejection reason, omitted when no check ran),
and `budget_usd`/`budget_exhausted` (omitempty, present when `--budget`
is set) — all omitempty.

## Writer role

The writer role is implemented and documented in
[docs/roles-writer.md](roles-writer.md). Configure it with
`roles.writer.*` in config or `/model writer <model>` in the TUI.

## Intended cost control

The A/B harness (`scripts/ab-roles.sh`) compares `main`, `reader`, `writer`,
and `reader+writer` over `bench/tasks/`. All four arms run by default;
`--arm` selects one for a non-smoke run. `--reader-model` and `--writer-model`
override the configured role models, and `--reader-endpoint` and
`--writer-endpoint` select named endpoints for those roles. Main uses the
configured default endpoint; `--main-model` can override its model.

A role endpoint that names a distinct endpoint (not the configured
default endpoint) requires egress consent in headless mode: Wakil's
`wakil run` declines that run without `--allow-external`. The harness
mirrors that gate at preflight, on the effective (per-arm, generated)
role endpoints. This includes configured readers/writers, the
`--reader-endpoint`/`--writer-endpoint` overrides, and `--smoke` runs.
A selected arm whose effective roles use such an endpoint fails
preflight before any model work unless the user explicitly opts in with
`--allow-external`. An empty role endpoint, or one equal to the default
endpoint, is the main target and needs no opt-in. The harness never
adds `--allow-external` on its own; with the opt-in it forwards the flag
verbatim to `wakil run` for every run, and without it the flag is never
passed.

A/B runs require `hisn` on `PATH`. Each run gets a fresh workspace and Wakil's
stock hisn profile, with signing off and without the user's sandbox overrides.
Each run also gets its own private HOME directory (sessions, repo-state, and
skills DB are isolated per run — before v0.8.27 runs shared a single HOME).
The harness never asks for or records sandbox approval. If hisn refuses an
unacknowledged risk, the harness stops and reports the refusal.

Both benchmark drivers use the same fixture setup, pinned Go environment, and
check runner. A setup failure stops the harness before model launch; a check
that cannot run is a harness error, not a failed model answer. `--self-test`
runs the real smoke fixture setup and check with a fake Wakil binary.

`--smoke` runs all four arms on `reader-smoke` (`run_shell`),
`reader-file-smoke` (`read_file`), and `writer-smoke` (a multi-file Go package).
Both reader tasks request `read_raw` after a digest. The writer smoke must
pass its check and record a writer call in each writer-enabled arm.
The harness sizes both fixtures against the configured threshold and fails
with `reader never fired` if either task has no recorded reader call. By
default it queries the selected Wakil binary's `config reader-threshold`;
`--reader-threshold` explicitly overrides that value.
`runs.jsonl` includes the per-run `roles` settings (not the endpoint config)
and a short `fail_reason` for unsuccessful runs. The judge's output is retained
in `logs/<task>-<arm>-<repeat>.check.log`. Rows include writer calls, revisions,
successful main `edit_file` calls made with the writer on (`direct_edits`), and
admitted background writer jobs. The summary shows writer and subagent costs
separately and displays USD costs to four decimal places.

The selected endpoints' `auth_header` values, if set, stay in the private
per-run config. Otherwise the harness passes their `api_key_env` variables
(or the legacy `WAKIL_API_KEY` / `ILM_API_KEY` pair for main if it has no named
variable). It looks first in
the exported environment, then in `.env` beside the source config, then in
`.env` in the directory where you invoked the harness. The harness reads only
literal assignments for those variables: it does not source the file or expand
shell syntax. Unrelated variables are not forwarded. When a global main
credential is present, the harness refuses to launch if a distinct role
endpoint would fall back to it.
