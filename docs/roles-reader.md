# Model roles: the reader

Wakil can condense large tool results on a cheaper model before they reach
the main model. The reader role spends its own cost; the main model never
sees the raw bytes it distilled. This release is roles + per-role cost
tracking + the reader; the writer role is a later release (reserve the
config shape, don't build it yet).

## Enabling

Off by default (reader model unset = byte-identical behavior to before).
Two ways to turn it on:

**Config** (`config.json`, per-repo `/model reader` wins over it):

```json
"roles": {
  "reader": { "model": "anthropic/claude-haiku-4-5-20251001", "threshold_tokens": 2000 }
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
mechanism as main — no new endpoint plumbing. Threshold is in tokens
(~4 chars/token, aligned with the 8000-char tool-result cap, so the reader
fires exactly where truncation would start).

## What is never condensed

Only an explicit **allowlist** of high-volume, low-precision tools is
condensable — everything else is never condensed, even when huge:

| Condensable (allowlist) | Never condensed |
|---|---|
| `run_shell` (exit-0 only) | `read_file`, `edit_file`, `write_file` |
| `search_files` | `read_file_full`, `load_skill` |
| `list_dir`, `find_files` | `read_raw` itself |
| `git_log`, `git_status` | Mashūra / subagent / exempt tools |
|  | Error messages (`ok=false`) |
|  | Failed-command output: `^exit [1-9]`, `^FAIL`, `--- FAIL`, `panic:` (line-anchored, run_shell-scoped) |
|  | Diffs and edit results (not on the allowlist by construction) |

A large benign file containing `error:` IS condensable — the classifier
only blocks the line-anchored failure shapes above, so one keyword in a
megabyte of log output doesn't disable the optimization.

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
- `read_raw` and `read_file` on toolcache paths are reader-INELIGIBLE
  (not on the allowlist) — no digest→read_raw→digest loop is possible.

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
- **Per-turn cap**: at most 8 reader calls per turn.
- **Budget first**: if the session budget is exhausted the reader is not
  called at all (no wasted spend when the budget would stub anyway).
- **Input bound**: results over 128k chars skip the call (a guaranteed
  paid failure).

Subagent children do NOT run the reader (their config comes from
`DefaultConfig()` — `Roles` is not copied).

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
and `read_raw_calls` (omitempty).

## Writer role (reserved)

`roles.writer.*` is **parsed but rejected** at config load with
`"roles.writer: not implemented yet"` — even an empty `{}` — so the key
shape is stable for the writer release. Plain `/model` lists
`writer: not available`.

## Intended cost control

The A/B harness (`scripts/ab-roles.sh`, this release) measures the reader
against main over `bench/tasks/` — that data is the real verdict on
whether the reader saves money. The intended production reader model is
the cheapest one that keeps pass rates flat; the writer role is the
follow-up that cuts the other direction (write via a cheap model, review
via the strong one).

A/B runs require `hisn` on `PATH`. Each run gets a fresh workspace and Wakil's
stock hisn profile, with signing off and without the user's sandbox overrides.
The harness never asks for or records sandbox approval. If hisn refuses an
unacknowledged risk, the harness stops and reports the refusal.

Both benchmark drivers use the same fixture setup, pinned Go environment, and
check runner. A setup failure stops the harness before model launch; a check
that cannot run is a harness error, not a failed model answer. `--self-test`
runs the real smoke fixture setup and check with a fake Wakil binary.

`--smoke` uses `reader-smoke`: the main agent is asked to return one roughly
103 KiB fixture through `run_shell`, then use `read_raw` if a digest is returned.
The harness checks the payload size against the generated threshold before
launch and fails with `reader never fired` if no reader arm recorded a call.
`runs.jsonl` includes the per-run `roles` settings (not the endpoint config)
and a short `fail_reason` for unsuccessful runs. The judge's output is retained
in `logs/<task>-<arm>-<repeat>.check.log`. The summary shows subagent cost
separately and displays USD costs to four decimal places.

The active endpoint's `auth_header`, if set, stays in the private per-run
config. Otherwise the harness passes its `api_key_env` variable (or the legacy
`WAKIL_API_KEY` / `ILM_API_KEY` pair if no variable is named). It looks first in
the exported environment, then in `.env` beside the source config, then in
`.env` in the directory where you invoked the harness. The harness reads only
literal assignments for those variables: it does not source the file or expand
shell syntax. Unrelated variables are not forwarded.
