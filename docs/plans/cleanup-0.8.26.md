# Plan — Wakil v0.8.26 cleanup / fix / small-todo pass

Branch: `fix/0.8.26-cleanup`, from master (5ed30e96) with `docs/cache-discovery`
(12c300af) merged in (merge commit 2d7b276a). Master CI green at intake
(`gh run list --branch master`: PR #61 and PR #62 merges both `success`).
Baseline verified: `go build ./...` passes (go1.27.4); tracked tree clean apart
from the known untracked files (assets/wakil-braille-big.jpg, results/,
story.md, evidence.txt, scripts/tmp-gpu-*). One extra untracked file exists
(`internal/wiring/shell_created.txt`) — pre-existing, unrelated, left alone.

Rules: one signed commit per block, failing test first, no push or CI between
blocks, fast local package tests only between blocks, heavy gates once at the
end. If an item needs a design decision or more than about 150 changed lines
of non-test code, it goes to docs/backlog.md instead of being built.
Findings marked NOT REPRODUCED were looked for and not found — recorded with
what was tried, never guessed at. A finding whose fix turns out to be a
design decision is reported as MOVED TO BACKLOG, not NOT REPRODUCED.
An investigation item may end without a failing test only when it reproduces
the defect (then a failing test is written first) or when the stop rule for
that item is met (commands run, attempt budget, evidence recorded).

Revised after Mashūra round 1 on this plan (BLOCKING findings B1-B9 from the
first panel plus the second and third panelists). Every material correction
from that review is incorporated below; file names and line numbers were
re-checked in code during the revision.

## Block 1 — Reader runs out of output (highest priority)

Verified root cause (all confirmed in code at intake):

- The reader request really carries `max_tokens=1256` and NO reasoning
  parameter. `readerBuildClient` (`internal/agent/reader.go:358`) hardcodes
  `maxTok := readerMaxDigestChars/4 + 256` (4000/4+256 = 1256) and never
  reads `view.maxTokens`. `internal/agent/subagent.go:1125` does populate
  `maxTokens: ep.MaxTokens` into the view, so `endpoints.or.max_tokens=16384`
  is resolved and then thrown away by the reader builder.
- `readerBuildClient` sets no `Reasoning` on the `proxy.Client`. `proxy.Client`
  (internal/proxy/client.go:624) sends `Reasoning` only when non-nil
  (`body.Reasoning = c.Reasoning`, client.go:1262). So the provider default
  applies — on OpenRouter reasoning-capable models reasoning is ON by default,
  and reasoning tokens count against the 1256 budget. A reasoning model can
  spend the whole budget thinking and return `finish_reason=length` with zero
  content — exactly the live finding (`read_with_reader` fails with
  `finish_reason=length` and no digest, first on two files then on AGENTS.md;
  the new session changed nothing, consistent: the 1256 is rebuilt per call).
- Length with NO content: `Stream` returns fatal `ErrBackendFatal`
  (internal/proxy/client.go:1720-1723) — "increase max_tokens for this
  endpoint in config.json (endpoints.<name>.max_tokens)". That hint is wrong
  for the reader: `roles.reader.max_tokens` is the setting that applies.
  Length WITH partial content: `Stream` returns `ErrTokenLimitPartial`
  (client.go:1802-1804); `callReaderDigest` maps it to "digest hit the
  output limit" (internal/agent/read_with_reader.go:160-162).
- `tryReader` (reader.go:459-473): any error → `readerFallback` + caller runs
  CapOrStub (raw text fallback); empty digest → same.
- `handleReadWithReader` (read_with_reader.go:117-124): on `callReaderDigest`
  error it returns "ERROR: reader call failed (%v)" plus a "[full content
  at: ...]" spill ref. So the explicit path does NOT fall back to raw text —
  it fails with an ERROR line (raw text behind a read_raw hop). It is also a
  single call for all targets: read_with_reader.go:90-108 concatenates every
  target into one `raw` blob and makes one reader call.
- The A/B "reader returned empty output" finding (docs/backlog.md 0.8.25)
  has the same cause family: with a reasoning model at a 1256 budget, the
  plausible live outcomes are length-with-no-content (fatal inside Stream,
  surfaced as fallback) or reasoning-only empty content → tryReader's
  "empty digest" fallback. tryReader already falls back; what was missing is
  a budget the model can actually answer in.

Fix (this block):

- Config: add `roles.reader.max_tokens` and `roles.writer.max_tokens`, both
  `*int`: unset (nil) = inherit. There is NO config materialisation of a
  default — materialising 8192 would shadow the endpoint value and recreate
  the original bug. Precedence (one rule, tested on all three branches):
  roles override (when set) > endpoint `view.maxTokens` (when > 0) >
  built-in fallback 8192 (reader) / view value (writer). Add
  `roles.<role>.reasoning` with the `mashura_roles.<name>.reasoning` shape
  (`config.ReasoningSpec`, config.go:1188-1191; `MashuraRoleConfig.Reasoning`
  at config.go:1243-1245); nil reasoning = today's behaviour (no field sent).
- Reader reasoning default: nil (provider default), NOT `effort: "none"`.
  Sending `effort: "none"` to a backend that rejects unknown reasoning
  fields or mandatory-reasoning models risks an HTTP 400 on every reader
  call — a regression from today. The 8192 budget is the fix; reasoning
  stays optional via `roles.reader.reasoning` for users who want it. QA:
  the budget covers the 4000-char digest cap (~1000 tokens) with headroom
  for thinking.
- `readerBuildClient`: `maxTok = resolveRoleMaxTokens(view, 8192)` —
  roles reader override when set, else `view.maxTokens` when > 0, else 8192.
  `Reasoning` from the resolved reader reasoning spec (nil when unset).
  Wire-level test on the fake backend's received body asserting
  `max_tokens` and `reasoning` for: unset (endpoint 16384 → 16384), role
  override (→ override), endpoint 0/unset (→ 8192). This is the test that
  fails today (1256 hardcoded).
- `buildWriterChildWithExecutor` (internal/agent/writer.go:698-721): apply
  `roles.writer.max_tokens` when set (else `view.maxTokens` as today); set
  `Reasoning` from `roles.writer.reasoning` (nil = provider default). Same
  wire-level test for the writer child.
- `handleReadWithReader` / `callReaderDigest`: on `finish_reason=length`
  (ErrTokenLimitPartial) and on empty digest, fall back to the raw text
  through `CapOrStub` (the same cap path `tryReader` uses —
  `wtools.CapOrStub`), with a one-line notice to main:
  "reader failed (digest hit the output limit); raw result below" + spill
  ref. The single concatenated blob is NOT returned uncapped: the fallback
  caps it exactly like the tryReader path. The length-with-no-content case
  (`ErrBackendFatal` from Stream) is a typed `ErrBackendFatal` — it is NOT
  a fallback trigger (auth and 5xx stay as today's ERROR lines); add a
  typed sentinel `ErrTokenLimitEmpty` from Stream for the length-with-no-
  content case so the fallback trigger is unambiguous and does not swallow
  auth/5xx fatals; confirm the fatal does not abort the turn above
  `callReaderDigest` (it returns an error result today, no turn abort).
  Comment the trigger table in the handler: ErrTokenLimitPartial → fallback;
  ErrTokenLimitEmpty → fallback; ErrBackendFatal (other) → ERROR line as
  today; empty digest → fallback. Keep hard errors (sensitive path,
  unreadable target, oversize) as errors.
- Per-target semantics for several targets in one `read_with_reader` call:
  one reader call and one digest per file (each with its own spill ref). If
  a per-target call fails, that target falls back to capped raw (as above)
  and the remaining targets still run. If the per-turn reader cap
  (`readerMaxCallsPerTurn`) is hit at target k of N, targets k..N return the
  existing cap notice (not capped raw, not an error) — the tool result
  lists per-target sections so main sees which are digests, which are
  capped-raw fallbacks, and which are capped-out. A single command stays
  one call. Test: multi-target with the middle target failing, and with
  the per-turn cap set to 2 and 3 targets.
- Hint text: the Stream fatal hint (client.go:1721) names the endpoint
  setting. Add an optional `TokenLimitHint string` field to `proxy.Client`
  (empty = today's text, main unchanged); reader/writer clients set it to
  name `roles.reader.max_tokens` / `roles.writer.max_tokens`.
- `tryReader` benefits automatically (shared client builder + reasoning).
  No change to its fallback contract.

Failing tests first (scripted fake backends through the real headless path,
like internal/wiring/read_with_reader_test.go and reader_smoke_e2e_test.go):

1. Wire-level: reader request carries the resolved `max_tokens` and
   `reasoning` per the precedence table (today: 1256, no reasoning).
2. Fake reader backend returning `finish_reason=length` with no content →
   `read_with_reader` returns the capped raw text with a one-line notice
   (today: ERROR line, no raw text inline).
3. Fake backend that spends its budget on reasoning and returns empty
   content with `finish_reason=stop` (reasoning-only) → same fallback
   (today: "empty digest" error path).
4. Normal digest → unchanged digest + spill ref (golden).
5. Multi-target: one call per file, per-target fallback, per-turn-cap
   behaviour at target k of N.
6. Golden: with roles off, main's request is byte-identical to v0.8.25
   (existing golden tests must pass unmodified).

Touched paths: internal/config/config.go (+ validation, + config.example.json
+ docs/configuration.md per the config-docs check), internal/agent/reader.go,
internal/agent/read_with_reader.go, internal/agent/writer.go,
internal/proxy/client.go (TokenLimitHint field, ErrTokenLimitEmpty sentinel,
hint template only), docs/roles-reader.md, docs/roles-writer.md,
CHANGELOG.md entry in close-out.

## Block 2 — Roles leftovers

1. `/model writer off` / `/model reader off` in a live TUI session reportedly
   do not switch the role off.

   Verified at the command layer — the NOT-REPRODUCED candidate. The command
   handler (internal/agent/commands.go:946-964 reader, 1000-1012 writer)
   sets `SetReaderDisabled(true)`/`SetWriterDisabled(true)`, clears the
   model/endpoint overrides, persists to RepoState. `EffectiveReaderModel`
   (internal/agent/app.go:2051-2059) returns "" when `ReaderDisabled`;
   `readerEligible` (internal/agent/reader.go:197-200) refuses when disabled;
   `mcp_manager.go:979` only advertises `read_with_reader` when the reader
   model is non-empty; and internal/agent/roles_model_test.go:68 already
   pins "after off: EffectiveReaderModel = ... want empty". So the toggle
   works at the App layer. What remains unverified: the TUI layer. New
   investigation in this block: how the TUI routes a `/model` line (same
   command handler or TUI-local state), and whether the TUI's role
   status/tools view refreshes after the command (tui_view.go,
   internal/tui/roles_status_test.go). If the investigation reproduces the
   TUI not refreshing, fix that (small); if the command path is shared and
   state-driven, mark NOT REPRODUCED with the evidence above. Stop rule for
   this item: run the command through the TUI path (or the shared command
   handler if the TUI routes there) and inspect the TUI state refresh code;
   if the toggle works end to end, NOT REPRODUCED with the commands run.
   Failing test first only if the defect reproduces: a TUI-level scripted
   test asserting `EffectiveWriterModel()==""` after `/model writer off`.

2. Named subagents and prune raters on a named endpoint fall back to the
   global `api_key`.

   Verified in code: `resolveSubagentEndpointView` named path sets
   `authHeader: a.Cfg.AuthHeaderFor(ep)` (internal/agent/subagent.go:1122),
   and `raterClient` does the same (internal/agent/prune.go:2530).
   `AuthHeaderFor` (internal/config/config.go:2936-2949) falls back to
   `c.APIKey` — the main route's credential — for a named endpoint with no
   credential of its own. The v0.8.25 rule (roles already implement it):
   `resolveRoleEndpointView` (internal/agent/role_endpoint.go:30-32) replaces
   auth with `config.EndpointCredentialHeader(ep)` — the endpoint's own
   credential only (ownCredentialHeader, config.go:3009-3019) — unless the
   named endpoint IS the live main target (`isMainRoleEndpoint`,
   role_endpoint.go:39-48).
   Audit (done at plan revision): `AuthHeaderFor` callers are exactly
   (a) subagent.go:1122 and prune.go:2530 (the two named paths), (b)
   config.go:2927 `c.AuthHeaderFor(c.Endpoint)` — the live endpoint itself,
   correct by definition, and (c) config.go:3053 `AuthHeaderFor(active)` in
   `ResolveOpenRouterCredential` — the resolved active endpoint, not a named
   subagent path. Counsel does NOT call AuthHeaderFor (oracle.go:787 uses a
   caller-supplied `apiKey`); counsel ingress is untouched by this change.
   So the fix covers the entire leak class. Whether `isMainRoleEndpoint`
   is reusable from `raterClient`: it is a free function on `*App`
   (role_endpoint.go:39); `raterClient` is also an `*App` method
   (prune.go:2525) — reusable, same receiver.
   Fix: in `resolveSubagentEndpointView` (named path) and `raterClient`,
   use the endpoint's own credential unless the endpoint is the live main
   target, in which case keep `AuthHeaderFor`. One-line change each; mirror
   the roles rule exactly. SUPERSEDED by addendum decision 1 (verified in
   code): no hard error, no startup validation — own-or-empty header, never
   the global `api_key`; keyless local endpoints keep working. A config that
   relied on the substitution fails as a 401 with the CHANGELOG migration
   note (set the endpoint's own credential), not at startup.
   Failing test first: named subagent endpoint with no credential of its own
   must not send the global `api_key` anywhere — the test asserts the global
   credential VALUE appears in no request header (not just
   `Authorization`), for both the subagent and the prune rater paths.

3. `scripts/ab-roles.sh` summary formatting.

   Failing test first: run the summary formatter against recorded fixture
   results only (no live runs) and assert: round percentages and seconds to
   one decimal, aligned columns, failed runs shown with their reason, a
   subagent column per task, and the cost ratio against main for every arm
   (reader included, not only reader today). 1536-line script; the summary
   section is the only part touched. This is the backlog item
   (docs/backlog.md 0.8.25): round numbers consistently, do not flag
   "reader never fired" on writer-only tasks, show comparable cost ratios
   for all role arms. No external review exists for this script yet — the
   new fixture test is that review.

## Block 3 — Prompt caching (from docs/cache-discovery.md; verified in code)

All verified at intake:

1. Repo-map spill path in the first system message. `injectRepoMap`
   (internal/agent/repomap.go:244-269) puts
   `wtools.SpillToCache(chatID, "repo_map", outline)` into the "Repo map:"
   line of `Conv[0]`. `spillToDisk` (internal/tools/toolcap.go:378-402) uses
   `os.CreateTemp(cacheDir, safe+"-*.txt")` — a random suffix every call —
   and `toolCacheDir(chatID)` embeds the per-session chat id
   (toolcap.go:105-114: `filepath.Join(base, "toolcache", chatID)`). So the
   line differs per session and the prefix diverges exactly there.
   Fix: stable path per workspace + content hash. The file lives under the
   EXISTING workspace-stable base — `toolCacheBase()` (toolcap.go:91-102:
   WAKIL_SESSIONS_DIR dir, else XDG_DATA_HOME/wakil, else ~/.local/share/wakil)
   — which is outside all chatID subdirectories. The printed path becomes
   `<toolCacheBase>/toolcache/repo_map-<hash>.txt` where hash is the first
   16 hex of sha256(outline) (64 bits — 32-bit hash8 is not safe against
   collision without content verification; 16 hex is the fix). Same repo
   state → same content → same hash → same path, across sessions.
   - read_raw confinement: the read_file tool handler intercepts spill paths
     via `IsToolCacheHostPath` (toolcap.go:155-163: the TOOL CACHE ROOT =
     `<base>/toolcache`, chatID-agnostic) before sandbox confinement, so a
     file directly under the toolcache root is already accepted — verified
     in code. CORRECTION (final review round 2): read_raw is NOT a route to
     the stable file — its confinement is `OwnToolCachePath` (this session's
     chat dir only, read_raw.go), unchanged from v0.8.25, and the stable
     file lives outside every chat dir. read_file/read_file_full on the
     printed path is the supported route from either session; no read_raw
     allow-list change is made (widening it would weaken a gate).
   - Registration: none needed — the stable path is printed in the preamble
     and read_file's host intercept resolves it directly.
   - Write: `CreateTemp` in the same dir + `Rename` (atomic; concurrent
     sessions in the same workspace write the same bytes — the last rename
     wins with identical content). Session-end cleanup must not delete a
     file the stable path names (cleanup walks per-chatID dirs only;
     the stable file lives outside them).
   - Goldens: repomap_test.go and any golden containing the "Repo map:"
     line change ONLY in the path substring. The byte-identity list at the
     end of this plan names this as the single intended messages[0]
     difference; the golden tests that pin the line are updated in this
     commit with the rename visible in the diff (never a silent re-golden).
   Test: build two headless sessions in the same directory with a scripted
   fake backend (same repo state) and assert identical `messages[0]`; plus
   read-back of the stable path written by the first session (host-side
   `ReadHostCacheFile` — the same reader read_file's host intercept uses;
   read_raw is chat-scoped and not a route to the stable file).

2. `usage.prompt_tokens_details.cache_write_tokens` is not read.
   `streamChunk.Usage.PromptTokensDetails` (client.go:424-426) has only
   `CachedTokens`; the stream handler (client.go:1608-1611) sets
   `usage.CacheWriteTok` from the top-level `cache_creation_input_tokens`
   only. Fix: add `CacheWriteTokens int64 json:"cache_write_tokens"` and use
   it when non-zero, else the top-level field. `usage.cost` stays the
   billed-cost source (cache-discovery Q7) — no change there. Test:
   transport fixture (internal/proxy/transport_test.go:312) extended with
   `prompt_tokens_details.cache_write_tokens`.

3. Mashūra requests carry no cache markers. `orMsg`
   (internal/counsel/oracle.go:652-655) is `{Role, Content string}`;
   `callOpenRouter` (oracle.go:577-587) sends plain strings. Main decorates
   via `anthropicCacheHeuristic` + `computeCacheBreakpoints`
   (internal/proxy/client.go:352-359, 318-335). Scope is pinned as follows:
   the target is exactly the main client's Anthropic/Claude heuristic
   (the same `anthropicCacheHeuristic` function, applied to the counsel
   model string); breakpoint selection reuses `computeCacheBreakpoints` on
   the same message sequence (at most 4 breakpoints, stable-prefix rule —
   never one marker per message). `orMsg.Content` becomes `any` (string or
   []part); every call site is a string today, so only the builder changes.
   GLM/Muse models fail the heuristic and get no markers, exactly as today.
   Cost justification: the cacheable prefix is the static context Wakil
   already attaches (task + files) — panel members and round 2 of a review
   re-read the same prefix, which is the TTL window. If Mashūra traffic
   were always one-shot with no shared prefix, the win would be nil but the
   cost would be a write premium with no read — the markers only pay when
   the prefix repeats, which panel+multi-round calls make likely (NOT
   guaranteed — different panel models share no cache, and a one-shot
   review pays a write premium with no read; the cost effect is
   unmeasured, see docs/cache-discovery.md).
   Cached-token accounting: add `CachedTok`/`CacheWriteTok` to
   `OracleUsage`, copy from `res.Usage` (oracle.go:852-860 currently drops
   them), and plumb to the cost tracker the same way
   `RecordReaderInferenceCost` does (TokenDetail via `RecordOracleCostFor`,
   app.go:2272). If plumbing breaks a golden, scope down to OracleUsage
   fields + panel display and note the rest in backlog.
   Tests: fake OpenRouter backend asserting cache_control parts present for
   an anthropic model and absent for a glm model; breakpoint count ≤ 4 on
   a multi-message request; cached-token accounting fixture.

4. `provider_only` endpoint setting. OpenRouter today receives NO `provider`
   field from Wakil except via ZDR. Verified: `withZDRFields`
   (internal/proxy/policy.go:133-156) MERGES into the existing `provider`
   object (preserves any existing fields — "preserving any existing
   fields"), and `withoutZDRFields` strips only the two ZDR fields. So the
   merge point is `withZDRFields`: `provider_only` is applied there as an
   additional merge into the same object, so `only`, `zdr`, and
   `data_collection` coexist and enabling `provider_only` can never drop
   ZDR. The provider body is built in one place in the client (wireBody)
   and counsel's orReq is a separate builder — both get the same merge:
   provider_only is an endpoint-level setting, and a data-routing setting
   that Mashūra ignores would be the privacy gap flagged in review.
   Ship both, in one commit. SUPERSEDED at close-out (974e6b02): the
   counsel pin was REMOVED — the panel transport targets OpenRouter
   directly regardless of the configured endpoint, so an endpoint-scoped
   pin would mis-scope panel models. provider_only ships main-path only,
   documented in docs/configuration.md. Detection of "OpenRouter request": the existing
   host check (`IsOpenRouterHost` / `appAttributionHeaders` gate in the
   client, policy.go:120-124). Non-OpenRouter endpoints: `provider_only`
   is ignored (no field emitted). Dedicated test: ZDR on +
   provider_only set → assert `provider.only`, `provider.zdr`, and
   `provider.data_collection` all present; provider_only unset → byte-
   identical to today.

5. Style guides and the roles hint change the prefix mid-session (transient
   system message at index 1). NOT changed in this pass (explicit). Write
   the proposal to docs/backlog.md.

6. `session_id` handling: unchanged (explicit).

Byte-identity note: with all roles off and no new setting set, main's
requests must be byte-identical to v0.8.25 except: (a) the Repo map line
uses the stable hashed path under the toolcache root (the single intended
messages[0] difference; goldens updated in this commit with the rename
visible); (b) Mashūra requests to heuristic models carry breakpoint-bounded
cache_control parts; (c) provider_only unset = no provider field, exactly
as today. If a golden test fails on an unintended byte difference, stop and
investigate — do not edit the golden to pass.

## Block 4 — TUI

1. Notices drawn inside other text: "async results delivered" inside answer
   or reasoning text, and the "mashūra panel: $… total" line over expanded
   tool output. Each notice gets its own line. Existing anchor:
   internal/tui/async_notice_screen_0811_test.go and
   async_notice_screen_test.go already pin that notices appear; the live
   finding is the mid-text placement. Investigation: how the TUI's
   session-note items are rendered (tui_view.go / tui_events.go
   `KindSessionNote` handling, reference at async_notice_screen_test.go:22).
   Fix: give each notice its own line in the item flow.
   Failing test first: feed an answer stream in progress, then a session
   note, assert the notice occupies its own line (existing harness:
   screen_harness_test.go). Stop rule: if the screen harness cannot
   reproduce the mid-text placement (notices already on their own lines),
   mark NOT REPRODUCED with the harness output.

2. The same mid-turn collapse line reported several times in a row for one
   collapse. Investigation: the collapse notice emission path
   (internal/agent/collapse.go and the TUI event pump) — whether the same
   collapse event is emitted once per flush or once per item. Fix: emit
   once. Failing test first: one collapse → exactly one line.
   Stop rule as in 4.1.

3. Lost Enter key at startup. Investigation: key handling at startup
   (tui.go Update path, loading → main model swap in cmd/wakil/main.go:539-543
   and internal/tui/tui_wiring_loop.go:359). Possible cause: keys sent
   during the loading model are dropped on swap. Fix if small.
   Failing test first: send Enter before the swap completes → the key is
   delivered after. Stop rule as in 4.1.

4. `/auto` Mashūra prompt bug: find it from code and docs/backlog.md; if it
   cannot be identified, NOT REPRODUCED. Intake search: backlog.md contains
   no `/auto` + Mashūra entry (grep for "auto" returns nothing). The
   remaining suspect is the external-backend egress consent gate
   (`roleConsentOK` / `roleEndpointConsent` in
   internal/agent/role_endpoint.go and reader.go:291-334: "Without prior
   consent, subagents and callers without a Confirm prompt are denied
   without prompting" — in `/auto` with no Confirm, an unpromptable
   cancellation would be silent where the user expects a prompt). If the
   Block 4 investigation cannot pin a concrete "prompt appears when it
   should not / does not appear when it should" case in code, mark NOT
   REPRODUCED with what was tried (backlog grep, consent-gate read).

5. Copying text out of the TUI over SSH does not work. Cause found in code:
   production starts the program with `tea.WithMouseCellMotion()`
   (cmd/wakil/main.go:566) — mouse capture is ON, so the terminal no longer
   does native text selection with the mouse, and OSC 52 / alt-screen
   copy-out depends on terminal support. Not a code bug (by design), so the
   fix is documentation + a way to copy: document the cause (mouse capture
   from WithMouseCellMotion) and the way to copy (Shift+drag in most
   terminals, or copy from the session log / spill files) in docs/tui.md.
   A config toggle to disable mouse capture is a design decision → backlog
   proposal if wanted. "Fix if small" does not apply — the capture is
   load-bearing for selection/drag features (internal/tui/tui_select.go:244).
   Reported in the final report as DOCUMENTED + BACKLOG, not FIXED.

## Block 5 — Session behaviour

1. Main ends its turn although it has named the next step and nothing is
   wrong. Auto-continue path investigation (internal/agent/idle_wake.go):
   `isIdle` requires `noToolCalls && asyncActive > 0` — a model that ends
   with text and pending async work suspends; with NO async work pending,
   the turn is `TurnFinal` and nothing resumes it. "Named the next step" is
   not machine-readable, so a test that asserts "the turn continues on
   text that names a next step" would require keyword guessing (an unwanted
   continuation loop/cost risk) or a disguised supervisor — both excluded
   by this task. Pre-decided outcome: investigate the turn loop
   (internal/agent/turn_phases.go) for a concrete defect — a dropped tool
   call, a path condition that ends the turn early — and fix only that.
   If no such concrete defect is found by reading the turn loop and the
   finalize_goal/`--continue` path (internal/agent/continuous.go, wired
   only for `--continue` at continuous.go:37), this item is MOVED TO BACKLOG
   with a proposal (a bounded, machine-readable trigger for continuation),
   not shipped as keyword guessing. No "continue on text" test is written.

2. Shell tasks started without a timeout that run long while doing nothing:
   ALREADY COVERED by the existing detached-path watchdog (`bgShellTimeout()`
   in internal/agent/async_ops.go, 1h default). The prior attempt to add a
   new idle limit (600s default / `-1` opt-out) was reverted and v0.8.25
   semantics restored: unset → 10s (from `DefaultConfig`), explicit 0 →
   always blocking, positive → detach threshold. The watchdog is a separate,
   always-on mechanism that bounds the detached process itself; no new idle
   limit is shipped. Commit: `fix: restore v0.8.25 shell detach semantics`.

3. Mashūra plan review: when a plan file was reviewed before, send the new
   section or the diff, not the whole file. Investigation
   (internal/agent/mashura.go / internal/counsel/review.go): whether a
   prior-review state exists at all (it does not — no review-history
   tracking in code). This is new machinery and over the size /
   design-decision rule → MOVED TO BACKLOG with the diff-based proposal
   (Wakil already reads evidence from disk; a diff upload is a smaller
   change than re-sending the file, but detecting "new section" needs a
   notion of previously-reviewed content, e.g. an anchor line or hash stored
   alongside the review record). No mechanism is built in this pass.

## Block 6 — Sandbox and ROCm image

1. `/tmp` in the session is a ~1.8 GB tmpfs and Rust builds fill it. Find
   hardcoded TMPDIR and /tmp paths in Wakil; point TMPDIR (and
   CARGO_TARGET_DIR if unset) at a disk-backed path under the session home.
   Do not change hisn. SUPERSEDED IN PART by addendum decision 3 and D2:
   the shipped fix is Docker-only (`-e TMPDIR=/home/user/tmp`, gated on
   the tmp dir's creation — user/home/env args stay unconditional);
   hisn keeps its own tmpfs; CARGO_TARGET_DIR is NOT redirected; host
   (non-sandboxed) runs are NOT redirected. The hisn/host investigation
   below is kept as the record of what was verified, not as shipped scope. Investigation anchors: hisn profile/tmpfs handling
   (internal/sandbox/hisn/policy.go:16-17, backend.go:77 TmpSizeMB/ShmSizeMB),
   run_shell env sanitization (internal/agent/readonly.go:762 keeps TMPDIR;
   internal/agent/readonly_exec_test.go:125 sets TMPDIR=<tempdir>),
   exec sandbox env (internal/exec/exec.go:411).
   - Verified: a user-set TMPDIR or CARGO_TARGET_DIR always wins; the
     redirect only supplies a value when they are unset.
   - Verified: the hisn sandbox HOME with `home="persist"` is disk-backed
     under the hisn state dir (policy.go); only `home="tmpfs"` makes it a
     tmpfs. The session home for the redirect is the session's $HOME when
     persist (the default), and the hisn state-dir home tmp root when tmpfs
     is configured — either way under the session home tree, never /tmp.
     If HOME is read-only in the sandbox (readonly mode), the redirect
     target falls back to the writable session tmp root (created before
     exec, size-bounded by the existing TmpSizeMB config).
   - Host (non-sandboxed) runs: the redirect targets a dir under the Wakil
     data dir on disk (never the user's real $HOME), created before exec
     with a cleanup bound (growth capped by deleting files older than the
     session's last activity, or left under the toolcache root which
     already has retention semantics).
   Failing test first: run_shell env shows TMPDIR under the session home,
   not /tmp; a user-set TMPDIR wins.

2. ROCm image: add hipcc and hipconfig and put /opt/rocm/core-10.2/bin on
   PATH. CORRECTION from the plan revision: the ROCm image is NOT built from
   the main Dockerfile. A separate `Dockerfile.rocm` produces it
   (release.yml:250 `--file ./Dockerfile.rocm --build-arg
   BASE_IMAGE=${SANDBOX_REPO}@<digest>`; ci.yml:226). The runtime is copied
   from AMD's official `rocm/dev-ubuntu-22.04:10.2.0-full` (digest-pinned,
   Dockerfile.rocm:90); `/opt/rocm/core-10.2` IS the real install prefix in
   that image (verified: Dockerfile.rocm:94,99,126+). `hipcc` exists and is
   used in the build stage (Dockerfile.rocm:99) but is deliberately
   build-stage-only in the final image (Dockerfile.rocm:63,113-114), under
   Amendment B's measured-closure decision: the shipped tree is ONLY the
   ldd-measured runtime closure (~250 MB raw), and the full tree is 22.6 GB.
   Shipping hipcc in the final image requires the compiler toolchain
   (amdclang + libllvm internals + more), which Amendment B explicitly
   excludes. That is a design decision (Amendment B reversal), not a small
   fix. Outcome: MOVED TO BACKLOG with the finding, the closure cost for
   hipcc (measured by the ldd gate), and the proposal (shipping a measured
   hipcc-capable closure in the final image). The Path part is trivial
   once the files ship (ENV PATH in Dockerfile.rocm). The user's
   instruction to add hipcc is recorded as their decision to make with the
   cost evidence; this pass does not silently reverse an Amendment.
   Verification command, corrected: `docker run --rm wakil-sandbox-rocm:ci
   sh -c 'ls -l /opt/rocm/core-10.2/bin/hipcc /opt/rocm/core-10.2/bin/hipconfig;
   command -v hipcc hipconfig'` (absolute paths; `hipconfig --version`
   instead of a relative `ls` argument). Image-size bound: the tarball
   must stay ≤ 1.33 GB gzipped (today's size); the backlog proposal
   requires the hipcc-closure measurement before any size promise.

3. First GPU start after every release downloads the 1.33 GB image again.
   Cause found in code: `resolveROCmRootfs`
   (internal/wiring/gpu_image.go:104-138) derives the store name from the
   binary's pinned tarball digest (`wakil-rocm-<sha256[:12]>`,
   gpu_image.go:37-42) and reuses only if `hisn rootfs path <name>`
   succeeds. Every release rebuilds the sandbox image (`docker export |
   gzip`, release.yml:258-259), so the tarball bytes and digest change → a
   new store name → a fresh 1.33 GB download. The digest-binds-name design
   is the deliberate C2-B1 security fix (docs/plans/0.8.21-gpu.md:644-646)
   so a stale entry can never satisfy a different binary. Reuse across
   releases would reopen that. Fix only if small and safe: none proposed.
   Record as: cause found (by design), proposal to backlog (stable-name
   tier with explicit user/approval re-validation is a design decision, not
   a small fix). The GPU approval binding the image name only is unchanged
   (explicit).

4. Old `wakil-rocm-*` images pile up. Document how to remove them; add no
   automatic deletion (explicit). Fix: docs/gpu.md gets a short "cleanup"
   section: `hisn rootfs` inspection + removal of stale
   `wakil-rocm-<digest>` store entries (only ones the current binary does
   not resolve to). Docs-only change in this block's commit.

## Block 7 — Tests and PRs

1. `TestStrugglePathThroughRealStartup` and `TestIntegrationOpenNetwork`
   (browser step, handshake EOF): find the race from the code and fix it.
   No retry loop around the assertion, no skip, no known_flaky.txt entry.
   - `TestStrugglePathThroughRealStartup`:
     internal/wiring/startup_struggle_test.go. Investigation anchors: the
     struggle path through real startup (bootstrap), the fake chunk writer
     and the assertion's synchronization.
   - `TestIntegrationOpenNetwork`: browser integration test
     (internal/browser). "browser step, handshake EOF" — a handshake with
     the browser backend that ends EOF; suspect the test's readiness gate
     vs the browser launch (internal/browser/launch_local_test.go uses
     TMPDIR privateTmp helpers).
   Each gets its own reproduce-first treatment: run with -race and
   -count=20 locally to observe the failure; the race is "reproduced" when
   the failure appears with -race output or a consistent
   handshake-EOF log. Attempt budget: one investigation pass per test; if
   the failure cannot be reproduced in 20 runs, the item stops and is
   reported as NOT REPRODUCED with the commands run — no retry loop, no
   skip. If reproduced, name the data race or ordering bug from code, fix,
   and show the race gone with -race -count=20.

2. Open PRs on treeol/wakil, including #53 and Dependabot: for each, say
   what it is and whether it is safe; after the release, merge only green
   and safe ones, each through its own PR with green CI; comment the reason
   on the others. Post-release follow-up, NOT a release blocker for this
   branch: Block 7.2 merges happen after v0.8.26 is tagged; they are not
   commits on this branch and do not gate this branch.
   Intake state (gh pr list at plan time): #63 docs/cache-discovery (this
   branch already merges that content — the cleanup PR supersedes it;
   decide at close-out whether to close #63 as superseded or keep it for
   the docs commit, and say why), #53 docs/stdio-protocol (docs-only
   desktop GUI stdio plan — safe to merge mechanically once CI is green,
   no code). No Dependabot PRs were open at intake (gh pr list showed
   none).

## Close-out (after Block 7)

Literal gate checklist (every command named):

1. `gofmt -l .` (empty)
2. `go vet ./...` (clean)
3. `go build ./...` (clean)
4. `go test ./internal/config/ ./internal/proxy/ ./internal/agent/ ./internal/tui/ ./internal/wiring/ ./internal/counsel/ ./internal/sandbox/...` (pass)
5. `go test -race ./internal/agent/ ./internal/proxy/ ./internal/tui/` (pass)
6. `scripts/check_config_docs.sh` (pass — every new key documented)
7. `scripts/check_go_version_pins.sh` (pass)
8. `golangci-lint run` (pass)
9. `scripts/check_coverage.sh` (pass, per its floors)
10. Dockerfile build gate: `docker build -t wakil-sandbox:ci .` and
    `docker build -f Dockerfile.rocm -t wakil-sandbox-rocm:ci --build-arg
    BASE_IMAGE=wakil-sandbox:ci .` (build only; no GPU run) — tarball size
    ≤ 1.33 GB asserted if the image changed.
11. No version-string search needed: v0.8.26 is the release tag; version
    comes from `buildinfo` at tag time. CHANGELOG.md gets the v0.8.26 entry.
12. `git log --show-signature -1` on the branch head (signed commit).

Then: update CHANGELOG.md (including the Block 2.2 breaking entry),
docs/roles-reader.md, docs/roles-writer.md, docs/gpu.md,
docs/cache-discovery.md (mark what was fixed), docs/tui.md (Block 4.5),
docs/backlog.md (remove fixed items, add skipped ones with the reason).
Mashūra final review of the full diff against v0.8.25 with an open question;
BLOCKING only, max 2 rounds. Push the branch, open the PR. host_verify
gate: before running, record `git rev-parse HEAD` in BOTH
/home/valon/Coding/wakil and /home/valon/wakil/ (the latter must equal the
pushed head commit) — host_verify verifies the pushed head, not an
unrecorded checkout. Run host_verify on 192.168.1.213 in /home/valon/wakil/
on the pushed head commit. Wait for CI. All green: merge, wait for master
CI, tag v0.8.26 (signed, annotated), publish the release. Anything red:
STOP and report.

Final report: per item FIXED / NOT REPRODUCED / MOVED TO BACKLOG /
DOCUMENTED + BACKLOG, with commit ids pasted from git and raw test output.
Then the live checks for Valon (not run by the agent): the reader test on
one and two files, `/model writer off`, and two sessions started a minute
apart in the same directory with WAKIL_DEBUG_REQUESTS set, to see whether
the second one reads the base from cache.

## Intended request-byte differences vs v0.8.25 (byte-identity list)

With all roles off and no new setting set, main's requests are byte-identical
to v0.8.25 except:

- Block 1: no REQUEST-byte change for main (reader/writer clients only;
  roles settings nil = today's behavior). Error-TEXT differences (not
  request bytes): the length-with-no-content fatal now reads
  "output limit reached with no content: model hit token limit …"
  (ErrTokenLimitEmpty wraps ErrBackendFatal — errors.Is matches preserved),
  and a cut tool call adds "(dropped incomplete tool call(s): …)" to the
  partial-limit error and the write-specific recovery prompt (Block C).
  All other error text and prompts are unchanged.
- Block 3: (a) the Repo map line uses the stable hashed path under the
  toolcache root — the single intended messages[0] difference; goldens
  updated in this commit with the rename visible; (b) Mashūra requests to
  heuristic models carry breakpoint-bounded cache_control parts; (c)
  provider_only unset = no provider field, exactly as today.
- Everything else in this plan is TUI rendering, sandbox/env, tests, or
  docs — no wire changes.

## Continuation (2026-12-06, fresh session)

Verified against the code and git, not against the prior report. Base for all
ranges below: `origin/master` = e33a78a8 (the PR #62 merge). The local `master`
ref is stale at 5ed30e96 and must not be used as the range base; the
host_verify 13-commit range is `e33a78a8..97116794`. Branch diff stat vs
e33a78a8: 47 files changed, 2662 insertions(+), 110 deletions(-) (the
99-file stat in the prior handover was against the stale local master and
included v0.8.25 work).

### Inventory

| # | Scope item | Status | Commit / evidence | Test |
|---|-----------|--------|-------------------|------|
| 1a | `roles.<role>.max_tokens` (reader fallback 8192, writer inherits endpoint) | FIXED | 9b657da3 | `internal/agent/writer_block1_test.go`, `internal/wiring/read_with_reader_block1_test.go`, `internal/config/roles_test.go` |
| 1b | `roles.<role>.reasoning` | FIXED — D1 accepted by review round 1 (keep nil); Valon's final confirmation in the close-out report | 9b657da3; `reader.go:378` `roleReasoning(a.Cfg.Roles.Reader.Reasoning)` — nil when unset, NOT effort "none" | wire-level tests in `read_with_reader_block1_test.go` |
| 1c | raw fallback + one-line notice on length/empty; `ErrTokenLimitEmpty` sentinel; corrected hint (`TokenLimitHint`) | FIXED | 9b657da3; `client.go:50` sentinel wraps `ErrBackendFatal`; `read_with_reader.go:150-162` trigger table | `internal/proxy/block1_stream_test.go`, `read_with_reader_block1_test.go` |
| 1d | one digest per file in `read_with_reader`; per-target fallback; per-turn cap notice | FIXED | 9b657da3 (`read_with_reader.go` +235); mid-target error now per-target section, remaining targets still run (close-out) | multi-target cases in `read_with_reader_block1_test.go` |
| 1e | A/B "reader returned empty output" same cause | MITIGATED — budget + raw fallback ship; live A/B confirmation pending (Valon's run) | plan Block 1 root cause: 1256 budget + provider-default reasoning; fixed by 1a/1c; provider-default reasoning stays (D1), so a reasoning-heavy model can still exhaust 8192 — the 1c fallback covers that case | same tests; live A/B re-run is Valon's |
| 2a | `/model writer off` / `/model reader off` | NOT REPRODUCED (command path pinned) | 52dc745a added pin; toggle already worked in v0.8.25 (`commands.go`, `app.go` EffectiveReaderModel) | `internal/wiring/model_off_test.go` (model=="" + disabled flag); next-request tool-list pin in `internal/wiring/cut_write_recovery_test.go` `TestModelWriterOffRemovesWriterTools` (close-out) |
| 2b | named subagents / prune raters no global `api_key` fallback | FIXED | 52dc745a (`subagent.go` named path → own-or-empty header, mirrors roles; addendum decision 1: no hard error) | `internal/agent/credb2_test.go` (global credential VALUE absent from every header, both paths); raterClient cases added (close-out) |
| 2c | ab-roles.sh summary (rounding, alignment, failed-run reasons, subagent column, cost ratio all arms) | FIXED — O4 verified: --self-test passes and asserts summary content (cost ratio, per-role tokens, exact writer row, failed-run classes/reasons); formatter uses %.1f rounding and per-task subagent column | 52dc745a + 974e6b02 + 97116794 | `scripts/ab-roles.sh --self-test` (fixture path, no live calls); OPEN item O4 verifies it actually asserts the summary format |
| 3a | repo-map stable path, byte-identical messages[0] across sessions | FIXED | 7a7077e5 + b5f2308d (`repomap.go`, sha256[:16] stable path under toolcache root) | `internal/wiring/cache_stable_test.go`, `internal/agent/repomap_stable_path_test.go` |
| 3b | `cache_write_tokens` read | FIXED | 7a7077e5 + 974e6b02 (`transport.go` Exec path too); final review round 2 (6bc21cf7): InputTok stays the provider prompt count (context occupancy reads it), subset handling moved into ModelRateCost via CacheWriteInPrompt flag; additive v0.8.25 cost goldens unchanged | `internal/proxy` transport fixtures; nested-fixture tests; `config_test.go` TestModelRateCostCacheWriteInPrompt (10.3 in-prompt / 12.3 additive / 13.0 no-double-bill) |
| 3c | Mashūra cache markers + cached-token recording | FIXED | 7a7077e5 (`oracle.go` +90, ≤4 breakpoints, heuristic models only); close-out: TokenDetail plumbed into RecordOracleCostFor (cost-tracker accounting, not only OracleUsage fields) | `internal/counsel/cache_marker_test.go`; breakpoint-bound test added (close-out); `internal/agent/cost_cache_test.go` TestRecordOracleCostRecordsCachedTokens (failed before the plumbing fix) |
| 3d | `provider_only` (off by default, never `provider.order`, ZDR coexists) | FIXED (main-path builders; counsel pin REMOVED in 974e6b02 — panel transport hardcodes the OpenRouter URL, an endpoint pin would mis-scope panel models; documented) | 7a7077e5; 974e6b02 removed the counsel builder pin; merge independent of ZDR per addendum decision 7 | internal/proxy/provider_only_test.go (incl. ZDR coexistence matrix, close-out) |
| 3e | style-guide/roles-hint prefix position | MOVED TO BACKLOG | `docs/backlog.md` 0.8.26 section, line 20 | proposal only, per scope |
| 3f | `session_id` unchanged | FIXED (no change) | no diff touches SessionID plumbing | goldens |
| 4a | notices on own line | NOT REPRODUCED | pre-existing `emitNotice` path (0.8.11 audit); backlog line 12 | `TestScreenAsyncNoticeOnOwnLine`, `TestScreenCostLineWhileToolOutputExpanded` (both pre-existing, passing) |
| 4b | repeated collapse line | NOT REPRODUCED | `emitCollapseNotice` called once per collapse (3 sites); backlog line 13 | code-read note per addendum decision 12 |
| 4c | lost Enter at startup | NOT REPRODUCED | backlog line 14; no code evidence in textarea/focus path | — |
| 4d | `/auto` Mashūra prompt bug | NOT REPRODUCED | backlog line 15; `SuspendAuto` covers counsel calls by design | — |
| 4e | copy over SSH | DOCUMENTED (pre-existing, deviation D3) | `docs/tui.md` Alt+T / clipboardMode section already in v0.8.25 master; branch CHANGELOG misattributes it to 0.8.26 — OPEN item O3 | — |
| 5a | main ends turn after naming next step | MOVED TO BACKLOG | backlog line 21; `isIdle` (`idle_wake.go:119`) requires `asyncActive > 0`; no machine-readable trigger; no keyword guessing shipped | — |
| 5b | shell timeout v0.8.25 semantics | FIXED | c1f10b14 restored DefaultConfig 10 + removed breaking entries; final review round 2 (8f3351f6) restored the IN-MEMORY meaning too: `EffectiveShellTimeoutSec` <=0→blocking (no 0→10 mapping), LoadConfig probe deleted, all seven branch-made `0→-1` test edits reverted (files byte-identical to v0.8.25); `ShellTimeoutSec = 1` edits verified as v0.8.25 originals | `internal/config/shell_timeout_load_test.go` (0 stays 0), `shell_timeout_test.go` |
| 5c | Mashūra plan review sends section/diff not whole file | MOVED TO BACKLOG — entry added (this pass) | no prior-review content tracking exists (`mashuraPlanSections` `mashura.go:891` reads whole sections; `workflow.HashPlanSection` is stale-detection only); `mashura__review` already accepts `paths`/`path_ranges`/`commit_range` | — |
| 6a | TMPDIR disk-backed | PARTIAL — Docker only (D2); hisn keeps tmpfs by design; D2 accepted by review round 1 | c3033734 + b5f2308d: `-e TMPDIR=/home/user/tmp`; final review round 2 (82651c17): tmpReady gates ONLY the TMPDIR pair — user/home/env args unconditional as v0.8.25; persistence/cleanup is a documented known issue + backlog; CARGO_TARGET_DIR deliberately NOT redirected (addendum decision 3) | `internal/exec/tmpdir_test.go` incl. TestTmpdirFallbackKeepsHomeArgs |
| 6b | hipcc/hipconfig + PATH in ROCm image | MOVED TO BACKLOG | reverted b5f2308d (shipped unproven); backlog line 10; Amendment B measured-closure design decision, needs docker build + closure measurement | build gate at close-out (no GPU run) |
| 6c | 1.33 GB re-download per release | DOCUMENTED (cause by design) | `gpu_image.go` `rocmRootfsName` digest-binds-name (C2-B1 security fix); docs/gpu.md new explanation added by branch; cross-release reuse is a design decision, no code change | — |
| 6d | old `wakil-rocm-*` removal documented | FIXED | docs/gpu.md cleanup section extended by branch (`hisn rootfs remove`, `docker rmi`, never `ls --prune`, no auto-delete) | docs-only |
| 6e | tmpdir_test asserts the -e flag only, not container writability | OPEN (O5) | `internal/exec/tmpdir_test.go` checks args, not an actual container run | docker build gate at close-out covers existence; add O5 |
| 7a | `TestStrugglePathThroughRealStartup` race | NOT REPRODUCED — -race -count=20 ok 21.350s (local); code-read note in backlog | backlog line 22 cites the WRONG test (`TestStrugglePathEndToEndAtEveryLevel`); the named test (`internal/wiring/startup_struggle_test.go:229`) untouched by branch, never run -race -count=20 here | failing-test-first if reproduced; stop rule: 20 clean runs + code-read note → NOT REPRODUCED |
| 7b | `TestIntegrationOpenNetwork` handshake EOF | NOT REPRODUCED — -race -count=20 ok 83.315s on .213 (remote rc=0); cdpConnectAttempts mitigation pre-existing | `internal/sandbox/hisn/integration_test.go:2514`; skips without hisn locally; must run on .213 (Block B host) with -race -count=20; `cdpConnectAttempts` mitigation (`internal/browser/lifecycle.go:203`) already in v0.8.25 | same stop rule |
| 7c | open PRs (#53, #63, Dependabot) | OPEN (post-release) | per plan Block 7.2: assessed after v0.8.26 tag; #63 superseded by this branch's merge of the same content — close at close-out with reason; #53 docs-only | — |
| A | signing repair | FIXED — new branch fix/0.8.26-cleanup-signed; all 14 commits G; diff vs 97116794 empty before post-A work; SHA map below | 3 of 13 unsigned: e002c631, c3033734, b5f2308d | proof commands below |
| B | `TestCapturedShapes` | FIXED — .213 capture via remote_test.sh capture: 17 shapes, session-start exit 0; TestCapturedShapes PASS under WAKIL_HISN_REQUIRE=1 | local capture ran in the wrong place; evidence below | `WAKIL_HISN_REQUIRE=1 go test ./internal/sandbox/hisn/ -run TestCapturedShapes` |
| C | writer spec too large | FIXED — 0d38496b; TokenLimitPartialError + cut-write split prompt; 5 headless tests (naming test failed before fix) | main's output limit, not a tool cap; diagnosis below | real headless path, scripted fake backend; second-cut fatal test added (close-out) |

### Deviations from the continuation scope (explicit, for review)

- D1 — reader reasoning default: scope says effort "none"; the branch ships
  nil (provider default) per the plan's Mashūra round-1 revision (HTTP 400
  risk on mandatory-reasoning models). The 8192 budget is the actual fix.
  Decision requested in review round 1: keep nil (plan) or ship "none"
  (scope wording). Recommendation: keep nil; record the scope wording as
  superseded. Review round 1 (all three panelists): keep nil. The HTTP-400
  rationale is plausible but NOT confirmed by a provider capture — recorded
  as risk, not fact. Wire tests already pin the behavior:
  TestReaderReasoningOptIn (reasoning key absent when unset),
  TestReadWithReader_ReasoningOnlyEmptyFallsBack (reasoning-exhausted budget
  falls back to raw), TestReaderRequest400StaysErrorLine.
  roles.reader.reasoning is the documented opt-in for effort none. Scope
  wording superseded pending Valon's confirmation in the final report.
- D2 — CARGO_TARGET_DIR: scope item 6 asks to redirect it when unset;
  addendum decision 3 dropped the redirect (shared bind mount would mix
  artifacts across workspaces; cargo default ./target is already
  disk-backed in the workspace). TMPDIR redirect ships for Docker only;
  hisn keeps its own tmpfs (no hisn change allowed). Accepted by review
  round 1 as PARTIAL, not FIXED.
- D3 — copy-over-SSH docs: the Alt+T / clipboardMode documentation already
  exists in v0.8.25 master. The branch CHANGELOG lists it under 0.8.26.
  Fix the CHANGELOG attribution at close-out (O3); no new docs needed.

### OPEN items — verified findings, failing test first, risks

- O1 (7a/7b races): run the NAMED tests, not the ones the backlog cites.
  `go test -race -count=20 ./internal/wiring/ -run TestStrugglePathThroughRealStartup`
  locally; `TestIntegrationOpenNetwork` on .213 via the hisn integration
  path (it skips without hisn). If reproduced: name the race from the
  -race output, failing test first, fix, show 20 clean runs. If not:
  NOT REPRODUCED with commands + code-read note (addendum decision 12),
  and correct the backlog line 22 test name. Risk: 20×race runs are slow;
  bounded to these two tests only. Run on the NEW signed branch after
  Block A.
- O2 (5c backlog entry): the plan says MOVED TO BACKLOG but no entry
  exists. Add one entry to docs/backlog.md: proposal = store a hash/anchor
  of previously-reviewed plan content alongside the review record
  (`workflow.HashPlanSection` already exists for stale detection) and send
  only the new section or a diff via the existing `path_ranges` /
  `commit_range` briefing machinery. Design decision → not built.
- O3 (CHANGELOG attribution): move the copy-over-SSH line out of the
  0.8.26 entry (it documents v0.8.25 behavior). One-line docs fix at
  close-out.
- O4 (2c self-test coverage): verify `scripts/ab-roles.sh --self-test`
  actually exercises the summary formatter against fixtures and asserts
  rounding/alignment/failed-reason/subagent-column/cost-ratio. If it only
  runs the arms without asserting the summary, add the fixture assertions
  (script-only change, no live calls). Failing check first: run
  `--self-test`, inspect what it asserts.
- O5 (6a writability): tmpdir_test.go asserts the `-e TMPDIR=...` flag is
  present, not that /home/user/tmp exists and is writable inside the
  container. The close-out docker build gate plus one
  `docker run --rm wakil-sandbox:ci sh -c 'test -w /home/user/tmp'` check
  covers it (no GPU). If the dir is not created by the image, fix the
  image or the exec entrypoint (small).

### Block A — signing repair (first, no history rewrite)

Cause (two lines): the three unsigned commits (e002c631 18:35:44,
c3033734 18:35:50, b5f2308d 18:53:32) were created in a window where the
session's commit path did not sign — commits before 17:58 and after 20:16
in the same session carry the ED25519 signature; the exact session-config
state during that window is not recoverable from git.

Procedure (all on the new branch; old branch untouched):
1. `git checkout -b fix/0.8.26-cleanup-signed e33a78a8` (origin/master, exact SHA).
2. `git merge -S --no-ff 12c300af -m "docs: merge cache discovery into cleanup branch"` — merge by exact SHA (PR #63's branch ref may move) with --no-ff (a plain merge could fast-forward and skip the signed merge commit). 12c300af itself is already validly signed (verified %G? = G); -S signs the new merge commit only. Verified: 2d7b276a sat directly on the base with parents 5ed30e96 + 12c300af, and the range is linear above it — merge-first replay matches the original order.
3. Cherry-pick ONE AT A TIME, in order, each with -S, running `git log -1 --show-signature` after each and stopping if unsigned: ddc2eb74, 5f64cabb, 9b657da3, 52dc745a, 7a7077e5, e002c631, c3033734, b5f2308d, c1f10b14, 974e6b02, 97116794. (A single multi-commit cherry-pick cannot check signatures between commits — round-1 finding.)
4. Proof, pasted raw: (a) `git log --format='%h %G? %s' e33a78a8..HEAD` — every row G (visual --show-signature reading is not the gate; %G? is); (b) `git diff 97116794 HEAD` — empty (compare against the exact old head SHA, not the moving remote ref); (c) commit-set equivalence: `git log --format='%s' e33a78a8..HEAD` vs `git log --format='%s' e33a78a8..97116794` — same 13 subjects in the same order (empty tree diff alone does not prove no commit was dropped or duplicated).
5. Old→new SHA map: after the replay, record `git log --format='%h %s' e33a78a8..HEAD` next to the old ids in the handover; every later reference (host_verify range, inventory) uses the NEW ids. host_verify at close-out runs on the NEW pushed head; remote_test.sh syncs the new branch. The old branch and PR #64 stay untouched until close-out, then #64 is closed with a pointer to the new PR.
6. Final re-proof at close-out: re-run 4(a) and 4(b adjusted: diff vs 97116794 shows only the post-Block-A work) on the final HEAD before tagging — the Block A proof goes stale as B/C/O-items add commits.
Risk: cherry-pick conflicts are not expected (linear replay verified); if one occurs, stop and report. Signing config verified present this session (commit.gpgsign=true, ssh format, allowedSigners working — local --show-signature reports Good).

Result (2026-12-06): executed as specified. Old→new SHA map (base e33a78a8):
12c300af→12c300af (via merge), 2d7b276a→2a260e47, ddc2eb74→3c0d990b, 5f64cabb→d1d2a15e, 9b657da3→54c800c5, 52dc745a→8a20dca0, 7a7077e5→5e59d887, e002c631→e8a6a761, c3033734→6c57e2e3, b5f2308d→30db922e, c1f10b14→c033c7b0, 974e6b02→8aae0f19, 97116794→8bcc2eae. Proof: all %G? = G; `git diff 97116794 8bcc2eae` empty; 13/13 subjects identical. Plan commit 8c254193→308eb744; Block C commit 0d38496b on the new branch.

### Block B — TestCapturedShapes

Local failure explained from evidence, not guessed: `.tmp/hisn-shapes/`
here holds 8 files, all exit 125. `session-start.json` stderr:
`hisn: session failed to start: this host cannot run hisn sessions:`;
the rest are `E_NOT_FOUND` for session `wakil-capture-372390`. The
script's line 75 then parses `exec-start-2.json` stdout (empty) with
`json.loads` → JSONDecodeError. Conclusion so far: the local capture ran in the wrong place (this sandbox
cannot start hisn sessions). Whether the branch changed the output shape
is UNDETERMINED until the .213 capture runs — item stays OPEN.

Procedure: run the capture the way the release run does —
`bash scripts/remote_test.sh capture` (syncs the tree to the .213 run
checkout under /home/valon/wakil/, uses the sha-checked pinned hisn,
clears the local `.tmp/hisn-shapes` first, fetches the fixtures back).
Then `WAKIL_HISN_REQUIRE=1 go test ./internal/sandbox/hisn/ -run TestCapturedShapes`.
If the JSONDecodeError appears on .213 too: paste the raw text it failed
to parse and decide from evidence (shape change → fix code; wrong
place/order → fix procedure). Never fabricate the dir, never edit the test.
Round-1 non-blocking noted for backlog: the capture script should fail
fast on a session-start error instead of dying with JSONDecodeError at
line 75.

Result (2026-12-06): `bash scripts/remote_test.sh capture` on .213 → 17 shapes, session-start exit 0 (`wakil-capture-786641 - ready`). `WAKIL_HISN_REQUIRE=1 go test ./internal/sandbox/hisn/ -run TestCapturedShapes -count=1 -v` → PASS. No output-shape change by the branch; the local JSONDecodeError was the wrong-place run. No code fix needed.

### Block C — writer spec too large (diagnosis)

Verified from code: there is NO size cap on `spec` — `handleWrite`
(`internal/agent/writer.go:285-303`) only rejects an empty spec. The limit
hit is MAIN's own output budget: on `finish_reason=length` the proxy
drops every tool call whose accumulated arguments are not a valid JSON
object (`internal/proxy/client.go` ~1794-1806, `argsAreValidObject`) and
returns `ErrTokenLimitPartial`; the turn loop
(`internal/agent/turn_phases.go:412-446`) then either executes the
surviving complete calls or appends the generic `continuationPrompt`
("The token limit cut your previous answer short. Continue from exactly
where you stopped…"). A cut-off `write` call vanishes silently — main is
never told WHICH call was cut, so it improvises ("The spec was too big.
Let me split it"). The exact error main receives is the generic
continuation prompt, not a spec-size error; on a second cut it is
`TokenLimitError` naming `endpoints.<name>.max_tokens`.

Intended fix (per scope, main-output-limit branch): surface the cut call
names through a typed error detail wrapping `ErrTokenLimitPartial`
(preferred over a new Message field — round-1 finding: a new exported
field risks wire/session serialization; if a Message field is used it must
be `json:"-"` like Images, client.go:161, with a marshal test). Names ARE
recoverable: the stream accumulator sets Function.Name from the first
chunk independently of the argument fragments (client.go:1685-1689).
Recovery behavior, byte-identity scoped:

- no cut: untouched (existing goldens).
- length cut, text only, no dropped calls: today's exact continuationPrompt,
  byte-identical.
- length cut, dropped NON-write call(s): today's exact continuationPrompt,
  byte-identical (round-1: 'additive naming for all cuts' would break
  byte-identity; naming is scoped to write).
- length cut, dropped write call (writer registered): continuation prompt
  gains one sentence naming write and instructing main to split the spec
  into smaller write() calls. Keyed on the writer tool's registration
  (writerActive), not the literal string; absent when /model writer off.
- mixed turn (complete calls survive + write cut): surviving calls execute
  as today; the split sentence rides the continuation prompt that follows
  at the next iteration (pendingContinuation path) — no tool-result
  adjacency change.
- second cut: TokenLimitError as today.

Cut names are model output: validate against the registered tool set and
drop empty/truncated names before they reach a prompt.
ErrTokenLimitEmpty interaction: main's length-with-no-content path stays
fatal exactly as v0.8.25 (TestStreamLengthEmptyIsTokenLimitEmpty pins
it); the recovery change touches only the ErrTokenLimitPartial branch.
Mashūra diagnosis round BEFORE coding (procedure step 5) — this design is
the input to it.

Failing tests first (scripted fake backend, real headless path, like
internal/wiring/writer_integration_test.go): (1) cut write args mid-spec +
finish_reason=length → next request's continuation names write and
instructs splitting (today: generic prompt); (2) mixed turn: one complete
call + cut write → complete call executes AND split sentence present;
(3) text-only cut → continuation byte-identical to today; (4) non-write
cut → byte-identical; (5) writer off + cut call named write → no split
sentence; (6) second cut → TokenLimitError unchanged.

Risk: touching the shared recovery path affects every tool, not just
write — the change must be additive (name the cut calls; keep the
existing continue instruction for non-write cuts) and golden-pinned.

Result (2026-12-06): diagnosis round ran (3 panelists); BLOCKING gaps folded into the design before coding: !forceFinish guard, pendingCutWrite loop state consumed with pendingContinuation (re-checks forceFinish and writerActive at consumption), neutral not-executed wording (a cut write may have been starved by other output, not its own spec), one-smaller-call-per-response instruction (parallel split calls would hit the same limit), typed error instead of a Message field, exact-name validation. Verified: no `==` comparisons against ErrTokenLimitPartial anywhere; Stream has no intermediate re-wrap layer; the no-text all-cut case still reaches recovery (the integrity check only fires on lost names/invalid args of KEPT calls). Commit 0d38496b: proxy TokenLimitPartialError{CutToolCalls}, agent cutWriteSplitPrompt + cutWriteRecovery + pendingCutWrite. Tests: TestCutWriteRecoveryNamesWrite (failed before fix), MixedTurn, WriterOff, NonWriteByteIdentical, TextOnlyByteIdentical — all PASS; internal/proxy + internal/agent suites green (176s agent wall-clock pre-existing). Accepted limitation (round-2 finding): the one-shot recovery means a second cut still aborts with TokenLimitError; the split instruction minimizes but cannot eliminate that risk — recorded, not redesigned (size rule).

### Round-1 review disposition (2026-12-06)

BLOCKING findings folded in above: merge by SHA + --no-ff; per-commit
signature checks; %G? proof + commit-set equivalence + exact-SHA diff;
old→new SHA map and final re-proof; 2c/1e/5c/6a relabeled; Block B stays
OPEN until .213; Block C typed-error design, scoped byte-identity,
mixed-turn case, name validation, writer-off case, ErrTokenLimitEmpty
interaction. D1/D2 accepted as recorded. Non-blocking, recorded not built:
5b config save/reload round-trip check for the 0→-1 probe (add to O-list
if a defect shows); 2b empty-header silent 401 is the documented addendum
decision 1; b5f2308d mixes three concerns (historical, replayed as-is);
3a content-stability beyond path-stability (cache_stable_test asserts
messages[0] equality — covers it); capture-script fail-fast (backlog);
approximate line refs in Block C replaced with the verified 1685-1689
anchor. Round budget: 1/2 used on this section.

### Final review round 2 — dispositions and local gate results (2026-12-06)

Round 2 of 2 (cap reached; no third round). Panel: claude-fable-latest,
muse-wonder, gemini-4-neon. BLOCKING findings verified against code, then
fixed on the signed branch:

- B1 (shell timeout in-memory 0): CONFIRMED — EffectiveShellTimeoutSec
  mapped 0→10 and seven test helpers had been changed 0→-1 on this
  branch. Fixed in 8f3351f6: resolver <=0→0 (blocking), LoadConfig probe
  deleted (json.Unmarshal over DefaultConfig already distinguishes
  unset=10 from explicit 0), all seven test files reverted
  byte-identical to v0.8.25. Load-level test failed before the fix
  (ShellTimeoutSec = -1, want 0), passes after. No env/flag writers of
  ShellTimeoutSec exist (grep verified).
- B2 (InputTok subtraction): CONFIRMED — InputTok feeds ContextUsage
  (ctxlimit.go:417) and lastExactInputTok (client.go:983,999): context
  occupancy, compaction, calibration — not just billing. Fixed in
  6bc21cf7: InputTok stays the provider's prompt_tokens in all three
  parsers; shape carried via UsageStat.CacheWriteInPrompt /
  TokenDetail.CacheWriteInPrompt; subset leaves the input bucket inside
  ModelRateCost only. Flag false = additive v0.8.25 arithmetic —
  existing goldens (12.3, delta 2.0) unchanged; new goldens 10.3
  (in-prompt) and 13.0 (unconfigured no-double-bill).
- B3 (TMPDIR fallback drops home args): CONFIRMED — sandboxHomeArgs
  carries --user, the bind mount, HOME/GOPATH/CARGO_HOME/PATH; gating it
  all on tmp-dir creation diverged from v0.8.25. Fixed in 82651c17:
  tmpReady gates ONLY the -e TMPDIR pair; home args unconditional.
  TestTmpdirFallbackKeepsHomeArgs pins the fallback shape. Persistence/
  shared-dir growth: documented Known issue + backlog proposal
  (per-session subdir with cleanup is a design decision).
- Partly-fixed items closed in 65f0a6f1: model-off test gains a
  writer-on positive control (write/revise advertised before the off
  command); ab Per task table goes through align_table; Ratio prints
  undefined for every arm when no main arm ran. --self-test green.
- read_raw reachability (both panels): VERIFIED — read_raw confinement
  is OwnToolCachePath (chat-scoped, unchanged from v0.8.25); the stable
  repo-map file is reachable via read_file/read_file_full host intercept
  only. Plan block 3.1 corrected (febf6432); no gate widened. The
  cache_stable_test read-back uses ReadHostCacheFile — the same reader
  the read_file host intercept uses; a full second-session tool-call
  test was not added (the intercept path is pinned by existing
  read_file host-cache tests).
- Inexact claims corrected (febf6432): byte-identity list now names the
  error-TEXT differences (ErrTokenLimitEmpty wrap, dropped-call suffix);
  CHANGELOG recovery claim narrowed to prompts; plan bodies
  2.2/3.3/3.4/6.1 marked superseded inline; cap-notice comment fixed;
  OracleUsage.CacheWriteTokens doc names both shapes.
- Non-blocking, recorded not built: provider_only inherit-view scoping
  to role models (documented choice); reader budget 400 path
  (documented); read_with_reader aggregate cost (per-turn cap bounds
  it); silent 401 on missing named-endpoint credential (addendum
  decision 1, CHANGELOG migration note); stable repo-map file
  accumulation (backlog note added); detached negative-deadline guard
  (backlog, pre-existing).

Local gates on febf6432 (raw results):
- gofmt -l . → empty; go vet ./... → clean; go build ./... → clean.
- go test ./... -count=1 → all ok (SUITE-RC=0).
- go test -race (agent/proxy/tui/wiring/config/counsel/exec) → all ok:
  agent 286.7s, proxy 3.3s, tui 90.7s, wiring 25.7s, config 1.1s,
  counsel 21.4s, exec 10.1s (RACE-RC=0).
- scripts/check_config_docs.sh, check_go_version_pins.sh → pass.
- golangci-lint: LOCAL BLOCKER — the installed binary is 2.11.1 built
  with go1.26.1 and refuses go.mod's go 1.27.4 ("Go language version
  used to build golangci-lint is lower than the targeted Go version").
  Pre-existing environment limitation (go.mod unchanged by this branch;
  v0.8.25 has the same go 1.27.4). The pinned v2.15.0 runs on CI and via
  remote_test.sh ensure-lint on .213 — the lint gate is deferred to
  those, NOT waived.
- check_coverage.sh: agent 73.5 (floor 68.3) ok, tools 82.6 (59.3) ok,
  proxy 84.0 (79.2) ok, counsel 91.2 (90.0) ok; exec 51.5 (floor 53.6)
  BELOW — environment artifact: docker daemon down locally, so
  live_docker_test.go skips. Baseline proof: v0.8.25 (e33a78a8) in a
  clean worktree, same host → exec coverage 51.4% (also below floor).
  The branch did not lower coverage (51.4→51.5); the floor is met on CI
  where docker is up. Not waived — verified on CI/host_verify.
- Docker build gate: daemon down locally — deferred to CI (docker-build
  job) and the release workflow; O5 writability check rides the same
  gate. No GPU run.
- Signing: git log --format='%h %G?' e33a78a8..febf6432 → every row G.
