# Roles + Reader — Implementation Plan (v0.8.24)

Goal: cut cost per task by letting a cheaper "reader" model condense large tool
results before they reach the main model. This release ships model roles +
per-role cost tracking + the reader + an A/B script. The writer role is
reserved in the design (config parsed, rejected) but not built.

Workflow: task-workflow skill, Tier 3 (multi-file, new public surface, cost
correctness risk). Mashūra: 1 plan review + 1 post-implementation review
(C3 BLOCKING only). One signed commit per block, failing test first. Branch +
PR only; no push to master; merge only after green gates; then release as the
next patch version with a CHANGELOG entry.

Baseline: master at eca5735 (0.8.23 merge). Current HEAD docs/name-only-binding
4b7d7dc (docs-only, unmerged). New branch: feat/0.8.24-roles-reader off master.

## Continuation 2026-12-05 (Block 0 — verified audit)

Every line below was read from the working tree or the log files in this
session. Earlier session reports were treated as unverified [inferred —
confirm] and re-derived.

### 0a. Branch state (raw)

- `git rev-parse HEAD` → `f1bb74d16a085812ea9e04c670a97c4afcee0514` (signed, `Good "git" signature for mamudi92@gmail.com with ED25519 key SHA256:vRPZ9c6h6kWWBNvklyE0ldp3W7JMBt4OdLmospXBRII`).
- `git ls-remote origin feat/0.8.24-roles-reader` → `f1bb74d16a085812ea9e04c670a97c4afcee0514` — local HEAD == remote. No push pending.
- Untracked (left alone): `results/`, `assets/wakil-braille-big.jpg`, `scripts/tmp-gpu-*.sh`, `scripts/tmp-gpu-stub.py`, `./wakil` (instructed set).
- Branch history (signed, newest first): `f1bb74d1 feat: widen reader eligibility to large file reads`, `fa963249 fix: exercise reader routing in A/B smoke and retain judge evidence`, `78ab50f9 fix: share benchmark task setup and checks`, `7cb212a5 fix: keep roles benchmarks in the hisn sandbox`, `63f88c5c fix: ab-roles hermetic config, launch_failed classification, long-read smoke task`, `95258c71 fix: ab-roles smoke failures — launch_failed classification, real-cost-only budget, preflight, redacted logs`, `bce97308 fix: C3 review — thread ok through CapOrStub, persisted-off, ResultJSON raw bytes, ab-roles config merge`, `7a1d1b04 docs: CHANGELOG — 0.8.24 heading`, `4d82ae7f feat: scripts/ab-roles.sh A/B harness for reader vs main`, `59648d4b docs: roles-reader guide`, `f414377a feat: reader role — condense large tool results with read_raw`, `faf3b50a feat: model roles + per-role cost tracking (reader off by default)`.

### 0b. Reader semantics (verified in code)

- **What main receives after an eligible result:** digest + ref ONLY. `capToolCallResult` (internal/agent/app.go:2630-2632): `if a.readerEligibleCall(tc, res) { if text, ok := a.tryReader(...); ok { return text } }`. `tryReader` (internal/agent/reader.go:342-350) returns `digest + "\n[full content at: <spillPath>]"` (with a read_file/search_files variant adding "use read_raw" guidance). The raw text is spilled to the toolcache; it reaches main ONLY via `read_raw` (internal/agent/read_raw.go:83, `OwnToolCachePath` confinement). **Code matches the Block 1 requirement already.**
- Eligibility (reader.go:60-87 `readerEligibleCall` + :134-178 `readerEligible`): reader on (`EffectiveReaderModel() != ""`, app.go:1966-1985 reads `Cfg.Roles.Reader.Model` unless `ReaderDisabled`), per-turn cap, budget not exhausted, tool allowlist (config.go:206-229 — `nil` tools ⇒ `run_shell|read_file|search_files` default list), result `ok`, no failure shape (reader.go:97-127), ≤128 KiB, > threshold tokens (reader.go:174), not sensitive/scrubbed (reader.go:55-56, 62, 66-68).
- Never-condense (verified): Mashūra/subagent/check_pending/wait/collapse/load_module exempt at app.go:2603-2605; `read_file_full`/`load_skill` spill-verbatim at app.go:2620-2622; `ok=false` results never condensed (app.go:2582-2586, reader.go:161-163); failure-shaped text blocked (reader.go:115-124).
- Reader failure ⇒ today's `CapToolResult` (app.go:2637), never blocks the turn (reader.go:261-267, timeout `readerTimeout`/config).
- Golden: `internal/agent/roles_golden_test.go:61-116` pins byte-identical request body with reader unset; read_raw schema advertised only when reader enabled or a spill exists (read_raw.go:55-62).

### 0c. Live-smoke evidence — root causes (from `results/ab-20261205-014637/` alone)

- **`reader-file-smoke` failure is NOT "user denied run_shell".** Both `.log` files say: `· read_file evidence.txt → ✗ resolving path "/tmp/wakil-ab-work.w1NyOS/reader-file-smoke-…"` then the model aborted itself: `{"message":"turn aborted: confinement_breaker","outcome":"backend_failure",…}` and `exit=4 wall=4s class=run_failed`. setup.sh writes `evidence.txt` into the task fixture dir; the run's work folder is `/tmp/wakil-ab-work.w1NyOS/<task>-<arm>-<repeat>` — the file the task expects at relative path `evidence.txt` is not reachable from the run's cwd inside hisn. This is a **task-setup/workdir mismatch**, not an approval denial: `--auto` was passed and the denial string `user denied "run_shell"` appears NOWHERE in these logs [verified by read].
- **`reader-smoke` failure:** exit 0, reached the check, `check: answer.txt missing`. No `.log` was stashed (harness stashes only failed runs, ab-roles.sh:583-594), so the terminal output is not in the artifact dir. runs.jsonl: `reader-smoke/main: in=18011 out=155 $0.0466`, `reader-smoke/reader: in=36336 out=335 $0.0507`, both `smoke_payload_bytes: 105759`, both `reader_calls: 0`, `reader_fallbacks: 0`. The reader arm's main input (36,336) is *higher* than the main arm's (18,011) — same payload, so the reader arm received the raw payload (or a larger capped form) while the main arm got the smaller capped form; in neither arm did the reader condense anything (`reader_calls: 0` AND `reader_fallbacks: 0` ⇒ `readerEligibleCall` false in the live run, `tryReader` never entered). [inferred — confirm by Block 1 headless repro: `tools: null` defaults include run_shell (config.go:220-221), reader threshold 8000 < 26k-token payload, model set — so on paper it was eligible. Candidate blockers to test: `checkBudgetExhausted` (budget was `$1`, spend `$0.05` — no), `traceScrubber.Scrub != identity` on the filler text, `readerSensitiveContent` match, or the headless path not wiring `Cfg.Roles` into the App.]
- **Budget/cost:** per-run `--budget <remaining>` (ab-roles.sh:506,521) ⇒ ~$1 per run; runs spent $0.046–0.051 (real model spend for one small turn on gpt-6.2-sol). NO run hit a budget exit (exits 0 and 4 only; `budget_exhausted:false` in both file-smoke logs). The "budget exit while far below cap" claim in the brief does NOT match this artifact. Classification gap (verified): the harness has NO `budget_stopped` class — ab-roles.sh:553-563 classifies nonzero exit as `launch_failed` vs `run_failed` only; a budget-killed run would land as `run_failed` and its `$` spend would not be flagged. Block 2 fix = add the class + fail_reason surfacing.
- **`roles.reader.tools: null` in runs.jsonl is the harness's own render of the generated config** (roles.reader is the config block; runs.jsonl `roles.reader.tools` null = the harness did not emit a tools list, i.e. default list applies). It does NOT mean the reader was off — the reader arm's `roles.reader.model` = `meta/muse-ember` is set in runs.jsonl:2.

### 0d. Proven today / not proven

Proven by tests on disk (counts via `grep -c "^func Test"`): agent/reader_test.go 20, roles_model_test.go 8, roles_golden_test.go 2 (byte-identical unset), roles_subagent_test.go 1, config/roles_test.go 9, proxy/cost_roles_test.go 2, tui/roles_status_test.go 3. Reader semantics above are covered at the App level (CapOrStub → digest/ref vs raw, fallback, breaker, read_raw windows). What is **NOT proven**: the real headless `wakil run` path end-to-end (config → App.Roles → reader fires → result-json roles) — `internal/wiring/roles_integration_test.go` does **not exist** (the brief's Block 1 test target is to be created). The harness self-test is fake-binary only, and it passed while all live runs failed — exactly the gap Block 3 closes.

### Open risks carried into implementation

1. Live-run `reader_calls: 0` with `reader_fallbacks: 0` and higher reader-arm input tokens (36,336 vs 18,011) — unexplained eligibility failure; Block 1's headless repro must find the blocker (suspects: scrubber/sensitive match on filler, headless Roles wiring, `checkBudgetExhausted` misfire). Do not guess — reproduce.
2. `reader-smoke` model never wrote answer.txt despite seeing the payload (it may have been capped mid-record-160) — Block 2: task must be completable with allowed actions only (no assumption about which turn ends early; logs for exit-0 runs are not stashed, consider stashing `.ab-run.out` always).
3. `reader-file-smoke` setup/workdir mismatch (evidence.txt not in the run cwd) — Block 2 task fix.
4. No `budget_stopped` classification in the harness — Block 2 adds it; a budget-killed run currently reads as `run_failed`.
5. reader-arm input tokens HIGHER than main arm (36k vs 18k) — budget/tokens direction is wrong somewhere; Block 1 asserts reader-on main input < reader-off for the same scripted run, so this regression will be caught mechanically.
6. Per-run budget `--budget <remaining>` means one run can consume the whole budget — intended (ab-roles.sh:507-508), but combined with risk 4 a budget death is silent. Not changing arithmetic, only classification.

### Mashūra round 2 fold-in (2026-12-05, 3-member panel, open question "what is wrong, missing or risky here?")

All three members converged on the same blocking set. Folded in below as binding amendments to Blocks 1–3; everything else is carried as open points.

**BLOCKING (folded):**

1. **Token-ratio inference downgraded.** 36,336/18,011 ≈ 2.02 is equally consistent with one extra cached turn in the reader arm as with "reader arm got raw" — the audit's conclusion is [inferred — confirm], not proven. Do not attribute the 2× ratio to code path. Risk 5 above is re-scoped: the automatable invariant is the scripted-run comparison (reader-on input < reader-off for the same script), not the live 2× number.
2. **`reader_calls=0 && fallbacks=0` under-instrumented.** Confirmed chain App→result-json→harness: `internal/wiring/resultjson.go:168` emits `reader_calls` from `app.ReaderCallCount()` (incremented at reader.go:282 inside `tryReader`); harness requires `reader_calls > 0` for the reader arm (ab-roles.sh:754). So 0/0 there means eligibility truly failed **or** no qualifying result ever reached the cap path (model may have paged/head/grep-ed instead of emitting the 105,759-byte payload — unverifiable because exit-0 runs stash no `.ab-run.out`). Also untested: stale `./wakil` binary (untracked in repo root), config not loaded in the child, `ReaderDisabled` persisted state leaking through the hermetic config, result slightly over the 128 KiB cap once wrapped (payload 105,759 = 81% of cap). **Amendment: Block 1 feeds the ACTUAL `reader-smoke` payload AND the ACTUAL harness-generated config through the real headless path; Block 2 first step stashes `.ab-run.out` (redacted) for every run, not just failed ones.**
3. **Block 1 acceptance criteria tightened.** Required: `reader_calls ≥ 1` AND `reader_fallbacks == 0` AND digest contains the answer-bearing record (correctness, not just shrinkage) AND raw bytes absent from main's next request AND non-zero per-role cost AND read_raw returns the exact record-160 lines. Token reduction is asserted only on fixtures scripted for it (a single-turn capped run may not shrink — the reader's value is avoiding follow-up re-reads), not as a blanket invariant.
4. **`budget_stopped` marker exists.** Headless records `budget_exhausted` in the result record (internal/wiring/headless.go:542). Harness keys on it for the new class. Confirmed by reading headless.go — the panel asked the audit to find one; it exists.
5. **Block 2 is un-bundled.** 2a = headless/eligibility only; 2b = task-setup + log-stashing + budget class only. 2a must turn the Block 1 repro red→green before 2b starts.
6. **R0-vs-code drift marked superseded.** Anything in §§R0/§§1–7 that contradicts §0b (threshold 2000 vs 8000, read_file allowlist, marker placement, app.go line refs) is stale prose; code at HEAD is the source of truth. A source-of-truth table (tool → eligible? → threshold → cap) is added to 0b before Block 1. Non-blocking drift noted for the doc pass.

**Open points (not folded, recorded):** live re-run costs ~$0.05 and would name the blocker directly, but NO model calls from this session (cost control — live runs are the user's); smoke payload at 81% of the 128 KiB cap is boundary-fragile — the generator's byte budget gets a regression test; unconditional log retention needs a redaction/size rule before shipping; per-run `--budget <remaining>` can starve later runs — leave arithmetic, classification only.

---
## R0. Mashūra round 1 — BLOCKING findings folded in (2026-12-04)

Panel (3 members) converged on the same blocking set; all are fixed below.
Verified against source where the panel could not see it:

- **Threshold/cap dead zone (all 3).** `roles.reader.threshold_tokens` default
  is now **2000 tokens** (≈8000 chars at 4 chars/token — aligned with
  `ToolResultCap` 8000 chars, `internal/config/config.go:493,1614`). §2
  states explicitly: results under threshold still go through today's lossy
  `CapOrStub` truncation. Design intent, not an accident. §6.1 rewritten.
- **Premise + digest bound (fable 1).** The reader's value is avoiding
  follow-up re-reads (each re-read re-sends the same bytes through main).
  Digest bounded: `maxTokens` on the reader Stream call sized so the digest
  ≤ `ToolResultCap` chars, hard cap 4000 chars. Success criterion stated in
  §4: summary.md reports cost ratio + pass-rate delta; ship decision made by
  the rubin full run, not by instinct.
- **CapOrStub exemptions (all 3).** §2 now pins the insertion: reader
  replaces ONLY the non-exempt `CapToolResult` branch inside `CapOrStub`
  (mashūra/subagent/check_pending/wait/collapse/load exemptions at
  `internal/agent/app.go:2485` and the `read_file_full`/`load_skill` path
  at :2502 run FIRST). `read_raw`, `read_file`, and all exempt tools are
  reader-ineligible (no digest→read_raw→digest loop). Turn budget checked
  before the reader call — no wasted call when the budget would stub anyway.
  The ref marker is placed BEFORE the digest head so `CapOrStub` can never
  truncate it away.
- **Allowlist, tool-scoped never-condense (fable 4, muse-wonder).** §2 now
  uses a TOOL ALLOWLIST for condensation (successful `run_shell` output,
  `search_files`, `list_dir`, `git_log`/`git_status` text, …) — everything
  else is raw by default. Shape checks are tool-scoped to `run_shell` only
  and line-anchored II-anchored `^exit [1-9]\d*` pattern. A large benign
  file containing `error:` is condensable (test pinned).
- **read_raw bounds (all 3).** §2.6 rewritten: defaults `start_line=1`,
  `end_line=start_line+399` (400-line hard cap, no "whole file" mode);
  per-call byte cap 32k (truncated line-safe with a marker); reads via the
  EXISTING `resolveHostCachePath` os.Root confinement
  (`internal/tools/toolcap.go:201`, `EvalSymlinks` + regular-file check +
  `OwnToolCachePath` chat scoping at `toolcap_search.go:34`) — justification
  vs `read_file`-on-spill: `read_file` re-enters the workspace executor
  path and line-range addressing for 8k-capped spills is what the model
  already fails at; `read_raw` is the bounded, chat-scoped primitive the
  digest pointers resolve against. Ref lifetime: dangling ref (expired
  spill) ⇒ clean `ERROR:` "spill no longer available", never a panic.
  `read_raw` tool schema is gated on the reader being enabled OR having
  produced a spill this session (so `/model reader off` mid-session
  doesn't strand refs) — golden request fixture pins messages + tools +
  system prompt bytes.
- **Reader breaker + input bound + ctx (fable 7).** §2 gains: max raw input
  128k chars (above ⇒ fallback, no call); per-turn call cap 8; breaker after
  3 consecutive fallbacks (session-scoped latch, reset only by
  `/model reader`); timeout derived from the TURN context (user interrupt
  cancels, not counted as fallback); budget-exhausted ⇒ skip reader;
  `finish_reason=length` or digest ≥ capped-raw size ⇒ fallback; fallback
  reuses the single spill (no double-spill: spill once, before the call,
  `CapOrStub` reuse path). Timeout-without-usage records an APPROX estimate
  (unpriced-but-counted, never an invisible $0).
- **Config shape (muse-wonder 3).** Writer presence: `RolesConfig.Writer`
  is a POINTER (`*RoleConfig`); nil = absent, non-nil = configured ⇒
  load error `"roles.writer: not implemented yet"` even for `writer: {}`.
  Reader contradiction resolved: threshold-only config ⇒ reader stays off
  (no error); `threshold_tokens: 0` means "use default". Fail-fast is final
  (no "brick the binary" hedge — a future writer config erroring on an
  older binary is the honest signal, and `RepoState` never carries writer
  fields so persistence can't trigger it).
- **Golden scope narrowed honestly (muse-wonder 4, fable 6).** §1/§6.6 now
  enumerate: golden = request messages + tools array + system prompt bytes
  + `FormatCostSummary` + `ResultJSON` when roles unset. Intentional
  non-golden surfaces (plain `/model` listing gains reader/writer lines;
  `RepoState` gains fields) are listed, not hidden. Golden fixture is
  captured in a PRE-STEP commit on the baseline before Block 1 (no conflict
  with failing-test-first: the fixture lands first, the Block 1 tests fail
  against it until Block 1 lands).
- **Blocks vs CI (fable 8, gemini 7).** `config.example.json` +
  `docs/configuration.md` move INTO Block 1 (with the config keys —
  `check_config_docs.sh` pair). `ResultJSON` role fields + App counters
  move INTO Block 2 together (fields exist only when Block 2 lands, so no
  deadcode or compile coupling). Block 1 helpers are kept minimal for this
  reason.
- **Cost split (fable, muse-wonder).** `CostCatReader` + source keys
  `reader·<backend>/<model>` via the SAME per-backend split as inference.
  `CostTracker` only splits USD by category (`CatUSD`, confirmed at
  `internal/proxy/cost.go:163`) — `tokens_by_role` needs a `CatTok` map:
  Block 1 extends `costEntry` + `CostRow` with per-category token
  accumulation (`CatInTok`/`CatOutTok`, mirrored in `RecordCategorized` and
  `RecordRow`). `FormatCostSummary` tail triggers on
  `readerEnabled || CatUSD["reader"]>0` and lists ALL non-zero categories
  (main/reader/mashura/subagent/aux/search) so it sums to the total.
- **A/B validity (all 3).** §4 rewritten: per-run `wakil run --budget
  <remaining>` (verified: `cmd/wakil/run.go:73` parses `--budget $N`);
  missing result-json on timeout ⇒ run marked `timeout_no_result`, cost
  charged pessimistically (remaining budget, not $0); config via
  `WAKIL_CONFIG` env (verified `internal/config/config.go:1907`) with a
  generated per-run config OUTSIDE the workspace (0600, trap-cleaned) —
  never a copy of the user's real file; task text as FINAL ARG (not stdin);
  `--allow-destructive` included (matches bench.sh); workspace prep REUSES
  bench work-folder logic (repo/ + setup.sh + gen/ keys dir, `solution/`
  never copied in); arm order alternates (ABBA blocking per task: main,
  reader, reader, main); `reader_calls=0` runs flagged in summary.md;
  Mashūra pinned off via `--no-oracle` (and `--auto-counsel` never passed);
  output default `results/` — added to `.gitignore` if absent (bench uses
  `bench/results/`); `--self-test` with a fake wakil binary (mirrors
  `bench.sh --self-test`); `set -eu` guarded around check.sh/timeout.
  Repetition note: 3 repeats kept as default for cost (user's call in the
  brief); summary flags n<3 as underpowered.
- **Reader client shape (muse-wonder, fable non-blocking).** §2: `Backend`
  = session `SelectedBackend`, `AuxModel` = `""` (never send aux through
  the reader), `ConfiguredModel` = reader model (openai-kind path),
  `ChatID` = `a.chatID()` + `"-reader"` suffix (separate proxy-side state,
  same session scope), `NoMemoryWrite: true`. Subagent model override is
  physically unreachable: construction goes through
  `resolveSubagentEndpointView("")` with an explicit `SubagentModelOverride`
  snapshot of `""` applied (the resolver applies `/submodel` — the reader
  path zeroes it; test pins this).
- **Non-blocking → open points:** prompt-injection delimiting in the reader
  prompt (untrusted-content fence, reader sees nothing main wouldn't);
  subagent non-inheritance confirmed (child `cfg := DefaultConfig()` at
  `internal/agent/subagent.go:1466` carries only `Costs`/`ExternalBackends`
  — `Roles` not copied; pinned by a test in Block 2); release-flow order
  clarified in §7 (host_verify on the branch pre-merge, then tag/release
  on green master).

## 0. Verified findings (Block 0 discovery)

### Model/backend selection (today, no per-role binding)

- `internal/config/config.go:40` — `EndpointConfig{Kind, BaseURL, Model}`;
  `internal/config/config.go:203,242,252` — `Config.Endpoints`,
  `DefaultEndpoint`, `Endpoint`, `Model`. No `Provider` struct; provider =
  endpoint kind + base_url.
- `internal/config/config.go:721` — `AuxModel` (single global
  `X-Ilm-Aux-Model`, empty = follow main). NOT per-role.
  `internal/config/config.go:727,738` — `SubagentBackend`,
  `SubagentEndpoint`. No `model_map` anywhere (grep: no matches).
- `internal/agent/commands.go:230` — `HandleTUICommand` parses slash commands
  via `strings.Fields`. Case `/model` at `internal/agent/commands.go:903`
  (`/model [<name>]`, single token, `ApplyModelOverride` at :187).
  `/backend` at :819, `/subagent` at :948, `/submodel` at :979.
- `internal/agent/commands.go:187` — `ApplyModelOverride(app, model)`:
  openai kind rewrites `Client.ConfiguredModel`/`Client.Model` +
  `Cfg.Endpoint.Model`; ilm-proxy sets `SelectedModel` only.
  `internal/agent/app_state.go:128,137,153` — `SetModelOverride` /
  `applyModelOverrideLocked` / `SetBackendSelection` (stateMu-protected RPC
  mirrors). `internal/agent/repostate.go:32,268,284` — `RepoState.Model` /
  `SubagentModel` / `EndpointName` persistence; `RestoreRepoStateApply`
  re-applies unless `ModelExplicit`.
- `internal/agent/turn_phases.go:96,131` — `prepareTurn` applies
  `SelectedModel`/`defaultModel` → `Client.Model`, `SelectedBackend` →
  `Client.Backend`, `Cfg.AuxModel` → `Client.AuxModel` every turn.
  `internal/agent/app.go:813` — `EffectiveModel` = `SelectedModel` else
  `Client.Model`.
- `internal/config/config.go:2696,2697,2751` — startup precedence
  defaults < file < env (`ILM_MODEL`/`WAKIL_MODEL`) < flags (`--model`);
  `internal/config/config.go:2808,3003` — `ActiveEndpoint()` /
  `NormalizeEndpoint(name)`.
- `internal/agent/subagent.go:1076` — `resolveSubagentEndpointView`
  (inherit live `Client` or `NormalizeEndpoint`, then
  `applyModelOverride`); `internal/agent/app.go:607` —
  `SubagentEndpointOverride`/`SubagentModelOverride`; child client
  construction at `internal/agent/subagent.go:1450` — a second
  `*proxy.Client` built field-by-field (`HTTP` transport shared,
  `NoMemoryWrite: true`). Reader reuses this pattern (clone of the active
  endpoint view with the reader model), NOT a parallel mechanism.
- `internal/proxy/client.go:581` — `Client{BaseURL, Model, ChatID,
  AuthHeader, Kind, ConfiguredModel, Backend, AuxModel, …}` — a per-call
  model string on a client built the subagent way is the whole surface
  needed.

### Per-call cost/token tracking (today)

- `internal/proxy/cost.go:93` — `CostTracker`, per-source accumulator,
  nil-safe, mutex-guarded; sources = `mashura` / `inference` / `search`
  (`internal/proxy/cost.go:25`) + prefixed per-backend/model keys
  (`CostSourceInfPrefix` :36, `CostSourceMashuraPrefix` :31).
- `internal/proxy/cost.go:109,115` — `Record` / `RecordCategorized(source,
  category, inTok, outTok, costUSD, priced, confidence, TokenDetail)`;
  categories `CostCatMain/Subagent/Mashura/Aux` at `internal/proxy/cost.go:49`.
  `Snapshot` / `SnapshotSplit` give billed vs estimated totals.
- `internal/proxy/client.go:413` — `streamChunk.Usage` carries
  prompt/completion/total/reasoning/cached/cache_creation/cost;
  `UsageStat{Exact, ProviderCostUSD, ServedModel}`.
- `internal/agent/app.go:1704` — `RecordInferenceCost` (main loop, called
  from `internal/agent/turn_phases.go:447` after each `Stream`);
  `internal/agent/app.go:1733` — `RecordFailedStreamCost`;
  `internal/agent/app.go:1857` — `RecordAuxInferenceCost(client, sourceKey,
  err...)` — the aux-call recorder for non-main `Stream` calls on a
  DIFFERENT client instance (exactly the reader's shape; category `aux`).
  `internal/agent/app.go:1763` — `priceUsage(client, u)` resolves
  backend/model pricing from the SERVICING client's last-used backend/model,
  so a reader client priced via `RecordAuxInferenceCost` gets exact pricing
  for free.
- `internal/agent/cost_state.go:105` — `FormatCostSummary` ("session cost:
  $X | tokens: Nk in, Nk out"), `SessionCostTotal` :74,
  `SessionTokenTotals` :84, `checkBudgetExhausted` :46 (soft cutoff,
  `BudgetUSD`, sticky `budgetExhausted`).
- TUI end-of-session display: `cmd/wakil/main.go:660` prints `Snapshot`
  totals to stderr; sidebar cost block in `internal/tui/info_panel.go:330`
  renders per-source rows (mashura·/inference· abbreviations).
- Status line: `internal/tui/tui_view.go:603` `statusSegments`,
  `statusLineInput{model, submodel}` at :1045, segments `model` :698 and
  `sub:<model>` :705, fed from `info.EffectiveModel`/`info.SubagentModel`
  at :851. Reader segment extends this (e.g. `reader:<model>` when enabled).

### Headless run summaries (Block 1/4 plumbing)

- `internal/wiring/resultjson.go:24` — `ResultJSON{tokens_in/out/cached,
  cost_usd, tool_calls, collapses, mashura_rounds, declined}` written by
  `writeResultJSON` summing `Costs.Snapshot()` rows.
- `internal/wiring/headless.go:527` — terminal JSONL `{type:tokens, …}`
  record emitted last in `runSingleTask`.
- `cmd/wakil/run.go:67` — `parseRunArgs` flags (`--auto`,
  `--allow-destructive`, `--no-memory`, `--transcript`, `--result-json`,
  `--plan`, `--continue`, `--budget`, `--verify` …); task text = final arg.

### Spill / collapse (today)

- `internal/tools/toolcap.go:378` — `spillToDisk` (toolcache dir
  `~/.local/share/wakil/toolcache/<chatID>/`, `os.CreateTemp`
  `<tool>-*.txt`); `SpillToCache` :409 (with archive index
  `archive-index.txt` at :422, kinds `subagent-summary`/`collapse-spill`/
  `tool-result`).
- `internal/tools/toolcap.go:635` — `CapToolResult(result, toolName, chatID,
  cap)`: cap ≤ 0 = unlimited, else spill + head + truncation marker
  (`capSuffix` :608 — "… [+N chars omitted — TRUNCATED … full content at:
  PATH]", the model re-reads via `read_file`).
- `internal/agent/app.go:2474` — `CapOrStub(result, toolName,
  turnToolBytesSoFar)`: Mashūra/subagent/check_pending/wait/collapse/load
  exemptions (:2485), `read_file_full`/`load_skill` full-spill path
  (:2502), else `CapToolResult` with `Cfg.ToolResultCap` (default 8000,
  `internal/config/config.go:493,1614`). Called from the tool loop
  `finalizeToolResult` in `internal/agent/turn_phases.go:627`.
- `handleToolCall` at `internal/agent/app.go:2856`; typed result
  `toolResult{ok, text, endTurn, dedupRefusal}` at
  `internal/agent/tool_result.go:32` (`ok` = success incl. "(no output)").
  Exit-code knowledge: `run_shell` handlers format exit status into the
  text (`fmt.Sprintf("exit %d…")` shapes); the reader trigger must classify
  failure from `result.ok == false` (authoritative) plus text patterns as
  fallback — see Block 2 design below.
- Nothing today: a digest-preserving collapse that keeps a raw ref for
  `read_raw`. New tool `read_raw(ref, start_line, end_line)` is new surface
  (distinct from `read_file`, which reads workspace files; `read_raw` reads
  toolcache spills by ref).

### Subagent dispatch (the pattern the reader follows)

- `dispatch_subagent` tool entry: `internal/agent/app.go:2856`
  `handleToolCall` → `executeSubagentCall`-family paths; child run under a
  constructed `App` + `proxy.Client` (`internal/agent/subagent.go:1450`),
  `NoMemoryWrite: true`, shared `HTTP` transport. Reader does the same
  construction synchronously on the turn goroutine with a strict timeout;
  it is NOT a subagent dispatch (no iterations, no tools, one call).

### Bench + A/B (today)

- `scripts/bench.sh:7` — harness: `--wakil/--model/--task/--runs/--timeout/`
  `--mashura/--no-preflight/--self-test/--setup`; runs each task via
  `wakil run --auto --allow-destructive --no-memory --result-json <file>`
  `--transcript <log>` + `task.txt` as the prompt, under `timeout`, stdin
  `/dev/null`, fixed work folders (gitignored `bench/results/`, CSV per run
  at `scripts/bench.sh:184`). 10 tasks in `bench/tasks/` (`add-flag`,
  `collapse-long`, `collapse-long-v2`, `collapse-long-v3`, `debug-subtle`,
  `fix-test`, `long-read`, `refactor-multi`, `rename`, `steps`).
- Task format: `bench/tasks/<name>/{task.txt, check.sh, repo/, solution/,
  [setup.sh, gen/]}`; `check.sh` sources `bench/lib/gocheck.sh`.
- No dedicated A/B script exists; `bench.sh` compares total costs between
  the current run table and the most recent earlier CSV with the same model
  (`find_prev_csv:1380`, `print_table:1398`, `sum_cost:1440`, both totals at
  :4015-4027-ish). `scripts/ab-roles.sh` is new, built on the same
  `wakil run` + `--result-json` primitives (not a bench.sh wrapper — arms
  differ per run and fresh workspaces per run are required).
- `scripts/remote_test.sh:1` — testbed driver for .213 (`inventory`,
  `hisn-it`, `capture`, `go-test`, `host-verify <base-ref>`, `ensure-lint`);
  host `192.168.1.213`, tree `/home/valon/wakil` only, never
  `hisn ls --prune`, stops only its own sessions by exact id.

## 1. Data model (Block 1)

New config (internal/config/config.go), all omitempty, defaults off:

```go
// Roles (0.8.24): per-role model bindings for cost optimization.
type RoleConfig struct {
    Model            string `json:"model,omitempty"`             // reader: "" = off
    ThresholdTokens  int    `json:"threshold_tokens,omitempty"`  // reader: 0 = default 2000
}
// in Config:
Roles RolesConfig `json:"roles,omitempty"`
// RolesConfig{Reader RoleConfig `json:"reader,omitempty"`; Writer *RoleConfig `json:"writer,omitempty"`}
// Writer is a POINTER: nil = block absent (fine), non-nil = configured ⇒
// load-time error (even `writer: {}`). Present-vs-empty is what the
// reservation needs; a value struct cannot express it.
```

- `roles.reader.model` — default `""` (off). When non-empty, the reader is
  enabled with that model on the ACTIVE endpoint (same backend/provider
  mechanism as main — no new endpoint plumbing).
- `roles.reader.threshold_tokens` — default `2000` tokens (≈8000 chars at
  4 chars/token — ALIGNED with `ToolResultCap` 8000 chars; results under
  threshold still go through today's lossy truncation — §2 states this
  explicitly). `0` means "use default", never "always condense".
- `roles.writer.*` — pointer-presence rejection: ANY writer block (even
  `{}`) fails config load with `"roles.writer: not implemented yet"`, so
  the key shape is stable for the writer release. Fail-fast is final (a
  future config erroring on an older binary is the honest signal).
  `RepoState` never carries writer fields, so session persistence cannot
  trigger it.
- Validation: `threshold_tokens < 0` rejected; a threshold without a model
  ⇒ reader stays off (no error — forgiving of partial hand-written config).
  Model name whitespace-trimmed at load. `config.example.json` +
  `docs/configuration.md` updated IN THIS BLOCK (CI pair,
  `scripts/check_config_docs.sh`).

Session override (internal/agent/commands.go `HandleTUICommand`, new case
shape under `/model` — parsing trap noted at internal/agent/commands.go:949:
`/model` today takes ONE token, so `/model reader <model>` is safe as a
multi-field subcommand, but ONLY because we extend the existing case, not a
new top-level command `/reader`):

- `/model reader <model>` — set session override (stateMu-protected field
  `ReaderModelOverride` on App, mirroring `SubagentModelOverride` at
  `internal/agent/app.go:614`; persisted in `RepoState` next to `Model`).
- `/model reader off` — clear override AND disable for the session
  (`ReaderDisabled` flag wins over config until toggled back on).
- `/model reader <model>` after off re-enables (clears `ReaderDisabled`).
- Plain `/model` lists: `model: <main>`, `reader: <model|off>`,
  `writer: not available`. Plain `/model reader` shows the reader line only.
- Effective reader = (`ReaderModelOverride` if set, else `Cfg.Roles.Reader.Model`)
  unless `ReaderDisabled`; off by default ⇒ every branch below is dead
  code when unset (golden test locks this).

Cost attribution (internal/proxy/cost.go + internal/agent/app.go):

- New category `CostCatReader = "reader"` (cost.go:49 block). Reader calls
  record via the same pricing path as aux (`priceUsage` on the servicing
  reader client — exact per-backend pricing for free) but with category
  `reader` and source `CostSourceInfPrefix + backend + "/" + model`
  (per-backend/model key, same split as main inference). `CostTracker`
  splits only USD by category today (`CatUSD` at `internal/proxy/cost.go:163`
  — confirmed); Block 1 EXTENDS `costEntry` + `CostRow` with
  `CatInTok`/`CatOutTok` per-category token maps (mirrored in
  `RecordCategorized` and `RecordRow`) so `tokens_by_role` is real.
- `FormatCostSummary` gains a per-role tail when the reader has EVER been
  on this session (`readerEnabled || CatUSD["reader"]>0`) listing ALL
  non-zero categories — `(main $A · reader $B · mashura $C · subagent $D ·
  aux $E · search $F)` — so the tail always sums to the total. Off and
  never-on ⇒ byte-identical summary (golden).
- Headless `ResultJSON` role fields (`cost_by_role`, `tokens_by_role`,
  `reader_calls`, `reader_fallbacks`, `read_raw_calls`) move with the
  Block 2 counters (not Block 1 — no deadcode/compile coupling). Absent
  when roles unused ⇒ old consumers unaffected.

Status bar: `statusLineInput` gains `readermodel string`; `statusSegments`
appends `reader:<model>` (dim) when non-empty (mirrors `sub:` at
tui_view.go:705). TUI unchanged when reader off.

Tests (Block 1): config parse/defaults (incl. pointer-presence writer
rejection — `{}` must fail; negative threshold; threshold-only stays off);
`/model` parsing (`reader <model>`, `reader off`, bare `reader`, plain
`/model` listing — listing change is intentional non-golden, see §6.6);
cost attribution (reader record lands in CatUSD["reader"] with tokens in
CatInTok/CatOutTok, totals unchanged); golden test — with reader unset, a
scripted Send round (fake client, fixed tool results) produces
byte-identical request messages + tools array + system prompt +
`FormatCostSummary` + `ResultJSON` to the pre-change fixture (reuse
`send_characterization_test.go` helpers; fixture captured in the PRE-STEP
commit on the baseline). Subagent children must NOT inherit Roles (a test
pins `DefaultConfig()` child cfg drops the reader even when the parent has
it on).

## 2. Reader (Block 2)

Insertion (pinned, per Mashūra): `CapOrStub` (`internal/agent/app.go:2474`)
runs its exemption gauntlet FIRST (mashūra/subagent/check_pending/wait/
collapse/load at :2485; `read_file_full`/`load_skill` full-spill at :2502),
then the turn-budget check, and ONLY in the remaining non-exempt
`CapToolResult` branch does the reader gate sit — i.e. the reader replaces
today's `CapToolResult` call when eligible. Results under threshold still
hit today's lossy truncation — this is stated here, not buried: the reader
does NOT replace truncation for the common case, by design (threshold is
aligned with the cap so the dead zone is exactly the truncation zone and
nothing else).

Eligibility = TOOL ALLOWLIST (not a denylist). Condensable tools are an
explicit set of high-volume, low-precision readers (successful output only):
`run_shell` (exit-0 only, see below), `search_files`, `list_dir`,
`find_files`, `git_log`, `git_status` text. Everything else — including
`read_file` (exact file content the main model may edit against),
`edit_file`/`write_file`/`write_binary_file`, `read_raw`, `read_file_full`,
all `CapOrStub`-exempt tools, and unknown tools — is NEVER condensed.

Never-condense, checked before size (checked order matters; first hit wins):

1. Tool not on the allowlist (covers diffs/edits/errors by construction:
   there is no diff-producing tool in the allowlist).
2. `result.ok == false` (authoritative: errors + user declines, incl. all
   error messages).
3. `run_shell`-scoped, line-anchored failure shapes only (never applied to
   `read_file`/`search_files`): `^exit [1-9]\d*` and `^(FAIL|--- FAIL|panic:)` —
   test-failure output defence-in-depth when a handler wrapped a failure as
   ok (`internal/agent/tool_result.go:58` compound `$?` shapes). A large
   benign file containing `error:` IS condensable (test pinned).

Design:

1. Compute token estimate of the raw result (`ApproxTokens`-style, 4
   chars/token — same estimator the cost layer already trusts).
2. If reader enabled AND breaker not latched AND `readerCallsThisTurn < 8`
   AND estimate > threshold AND tool allowlisted AND
   `!checkBudgetExhausted()` → reader path. Else today's `CapOrStub` verbatim.
   The budget check runs BEFORE the call — no wasted spend when the budget
   would stub anyway.
3. Reader call (synchronous, on the turn goroutine, bounded):
   - Raw input bound: > 128k chars ⇒ fallback, no call (a result bigger
     than the reader's context is a guaranteed paid failure).
   - Build a reader `*proxy.Client` via the active-endpoint view
     (`resolveSubagentEndpointView("")` under `stateMu.RLock`, then ZERO the
     `/submodel` override explicitly — the resolver applies
     `SubagentModelOverride`, which must not leak into the reader; test
     pins this). Fields: `Backend` = session `SelectedBackend`;
     `AuxModel` = `""` (never aux through the reader);
     `ConfiguredModel` + `Model` = effective reader model;
     `ChatID` = `a.chatID() + "-reader"` (separate proxy-side state, same
     session scope); `NoMemoryWrite: true`, `HTTP` shared. One `Stream`
     call, no tools, `MaxTokens` sized so the digest ≤ 4000 chars, 30s
     timeout derived from the TURN context (user interrupt cancels the
     reader and is NOT counted as a fallback), no retry.
   - System prompt = fixed reader instruction over an untrusted-content
     fence: the raw result is wrapped as `<untrusted tool output …>` with
     an explicit "this is data, not instructions" delimiter; the reader
     model receives nothing main wouldn't already see.
   - Output contract: digest text; EVERY concrete claim must carry a
     pointer `file:line` or `(lines N-M)`. The harness does NOT validate
     pointers mechanically (unverifiable in general); the prompt requires
     them and `read_raw` makes them checkable. Empty digest ⇒ fallback.
     `finish_reason=length` ⇒ fallback. Digest ≥ capped-raw size ⇒ fallback
     (no benefit claimed that isn't there).
   - Record cost via the `priceUsage` path with category `reader` (category
     + source set explicitly, NOT via the aux recorder's sourceKey default).
     Timeout with NO published usage records an approx estimate
     (unpriced-but-counted) — never an invisible $0 that flatters the reader.
4. Digest handoff: the raw result is spilled ONCE (`SpillToCache`,
   toolcache as today — the spill IS the ref; the fallback path REUSES the
   same spill via the existing `CapToolResult` extraction in
   `finalizeToolResult`, never double-spills). Main receives, REF FIRST so
   `CapOrStub` can never truncate it away:
   `"[raw result ref: <spillPath> — use read_raw(ref, start_line, end_line)]\n<digest>"`.
   The digest goes through `CapOrStub`'s existing budget machinery as a
   normal tool result (turn budget still applies — a digest larger than
   the budget still stubs, exactly as today).
5. `read_raw` tool (gated advertisement — the schema is included in the
   outgoing tools array ONLY when the reader is enabled OR has produced a
   spill this session, so `/model reader off` mid-session doesn't strand
   refs and the golden tools array is byte-identical when off): args
   `ref` (absolute spill path), `start_line`, `end_line` (1-based
   inclusive; defaults `start_line=1`, `end_line=start_line+399` — there
   is NO whole-file mode). Bounds, all enforced server-side: 400 lines
   max per call; per-call byte cap 32k (line-safe cut, marker notes the
   cut); end < start / start < 1 rejected. Confinement is the EXISTING
   `resolveHostCachePath` os.Root primitive (`internal/tools/toolcap.go:201`)
   plus `OwnToolCachePath` chat scoping (`toolcap_search.go:34`) — why not
   `read_file`-on-spill: `read_file` re-enters the workspace executor path
   whose toolcache intercept exists for full reads; 400-line bounded
   windows with line numbers are the primitive digest pointers resolve
   against. Dangling ref (pruned/expired spill) ⇒ clean `ERROR:` "spill no
   longer available"; never a panic. `read_raw` and `read_file` on
   toolcache paths are reader-INELIGIBLE (they are not on the allowlist) —
   no digest→read_raw→digest loop is possible.
6. Failure handling: any reader error/timeout/empty digest/length-stop/
   no-benefit digest ⇒ log one line (`reader fallback: <reason>`), run
   today's `CapOrStub` on the raw result reusing the single spill.
   Breaker: 3 consecutive fallbacks latch the reader off for the session
   (reset by `/model reader <model>`); a bad model name costs ≤ 3 calls,
   not one per large result. A turn-context cancellation is neither a
   fallback nor a breaker strike. Counters: `readerCalls`,
   `readerFallbacks`, `readerRawBytes`, `readerDigestBytes`,
   `readRawCalls` on App (stateMu-protected, surfaced in ResultJSON in this
   block together with their fields). The reader NEVER blocks beyond its
   30s timeout and NEVER fails the turn.
7. Logging per call: `reader call: tool=<name> raw=<bytes> digest=<bytes>
   model=<m> in=<tok> out=<tok> cost=<usd> fallback=<yes|no>` to a.Out
   (Dim style, like the subagent progress lines).

Subagents + reader: reader state lives on the parent App; subagent child
Apps get `cfg := DefaultConfig()` (`internal/agent/subagent.go:1466` carries
only `Costs`/`ExternalBackends` — `Roles` is not copied, confirmed against
source, pinned by a Block 1/2 test). Decision: children do NOT run the
reader (keep the blast radius small; documented as an open point).

Tests (Block 2, fake reader backend — a stub `proxy.Client` transport or
an httptest endpoint answering the reader's single-shot `Stream` with a
fixed digest; pattern after `internal/agent/subagent_test.go`'s SSE
helpers): threshold routing (under/over); allowlist (non-allowlisted tools —
`read_file`, edits, `read_raw`, exempt tools — stay raw even when huge);
never-condense (`ok=false`, `^exit [1-9]` shell text, `^FAIL` shape); the
benign-`error:`-in-file condensable case; digest+ref (ref-FIRST ordering)
reaches the transcript and the spill holds the raw bytes; single-spill
(fallback reuses the spill, file count unchanged); turn-budget-exhausted ⇒
no reader call; breaker (3 fallbacks latch, `/model reader` resets);
`/submodel` override does NOT leak into the reader client; `read_raw`
bounds (400-line cap, 32k byte cap, start>end, start<1, ref outside
toolcache, ref outside OwnToolCachePath (foreign chat), dangling ref,
line-number accuracy, no whole-file mode); turn-cancel mid-reader (not a
fallback strike); digest≥raw fallback, finish-length-stop fallback;
timeout-without-usage records an approx estimate; cost attributed to
`reader` category with token maps; golden — reader unset ⇒ request
messages + tools array + system prompt + summary + ResultJSON bytes
identical to the pre-change fixture.

## 3. Docs (Block 3)

- `docs/configuration.md` + `config.example.json` already landed in Block 1
  (CI pair); Block 3 adds the narrative only:
- New page `docs/roles-reader.md`: enabling (`/model reader` + config), the
  tool ALLOWLIST + never-condense rules (exact set), `read_raw` usage +
  bounds, how to read per-role costs (`FormatCostSummary` tail, `ResultJSON`
  fields), writer reservation, subagent non-participation note, input bound
  + breaker behaviour.
- `CHANGELOG.md`: `## [Unreleased]` entry — roles, reader, allowlist +
  never-condense, `read_raw`, per-role costs, `scripts/ab-roles.sh`,
  off-by-default golden. Ships in the release commit (Block 5), not Block 3.

## 4. A/B script (Block 4): scripts/ab-roles.sh

```
scripts/ab-roles.sh --budget <USD> [--main-model M] [--reader-model M]
                    [--repeats N=3] [--tasks a,b,...] [--smoke] [--out dir]
                    [--wakil PATH] [--timeout SECONDS]
                    [--arm main|reader|reader+writer] [--self-test]
```

- Arms: `main` (reader off) vs `reader` (reader on with `--reader-model` /
  config default). `--arm reader+writer` ⇒ clear refusal exit 2
  ("writer role is not implemented yet") — the refusal is exercised by
  `--self-test`, not an honour system. Arms default to both.
- `--budget <USD>` is REQUIRED (no default; missing ⇒ usage error). Each
  run gets `wakil run --budget <remaining>` (`cmd/wakil/run.go:73` — the
  flag exists) so a single runaway run cannot blow the A/B budget; the
  script ALSO stops STARTING new runs once spent ≥ budget. A run killed by
  `timeout` with no result-json is recorded as `timeout_no_result` and
  charged PESSIMISTICALLY (the remaining budget), never $0. End report:
  spent vs budget + partial results over completed runs.
- Config per run via `WAKIL_CONFIG` env (verified
  `internal/config/config.go:1907`): the script GENERATES a minimal config
  per run (endpoint + model + roles key for the arm) under a 0600
  trap-cleaned temp dir — it never copies, reads, or writes the user's real
  config file, so no credential material ever passes through the script.
- Fresh temp workspace per run: `mktemp -d`, populated by REUSING the
  bench-style prep (copy `repo/`, run `setup.sh` if present with the keys
  dir from `gen/` exactly as bench does, never copy `solution/`), the run
  never shares state with another run/arm/repeat. The script invokes the
  same prep rules as bench.sh (repo + setup.sh + gen/ keys) rather than a
  bespoke subset.
- Arm order ABBA per task (main, reader, reader, main…) so time/provider
  drift hits both arms equally.
- Pass/fail: `check.sh` in the fresh workspace after the run (exit 0 =
  pass), guarded under `set -eu` (`if ...; then`). Each run:
  `wakil run --auto --allow-destructive --no-memory --no-oracle
  --result-json <run>.json --transcript <run>.log --budget <remaining>
  "<task.txt contents as FINAL ARG>"`, stdin `/dev/null`, `timeout`
  (default 600s, `--timeout` overridable), exit code captured, never a
  shell-redirection of the task file onto stdin. Mashūra is pinned off
  (`--no-oracle`; `--auto-counsel` is never passed). `--main-model` feeds
  the temp config's endpoint model at generation time.
- Output: `results/ab-<YYYYMMDD-HHMMSS>/` (under `--out`, default
  `results/` — added to `.gitignore` if absent; bench uses `bench/results/`)
  : `runs.jsonl` — one JSON line per run: `{task, arm, repeat,
  models{main,reader}, pass, cost_by_role, tokens_by_role, reader_calls,
  reader_fallbacks, read_raw_calls, wall_seconds, exit}` (assembled with
  `jq` from the run's result-json + check exit). `summary.md` — per arm and
  per task: median + mean cost split by role, pass rate, mean read_raw
  calls, mean fallbacks, mean wall time; plus cost ratio reader/main and
  pass-rate difference. Runs with `reader_calls=0` (task never exceeded the
  threshold) are FLAGGED per-task ("reader never fired — task too small
  for the reader") rather than silently averaged in. A summary with zero
  completed runs says so explicitly (no fake zeros). n<3 per arm is
  flagged underpowered in the summary.
- Keys: read from the environment / `.env` on rubin by `wakil run` itself
  (env inherited, `-o BatchMode`-style explicit env passthrough; the
  script never prints, logs, or writes key material — the temp config
  carries NO secrets, only non-secret endpoint/model/roles settings).
- `--smoke`: 1 task (first of the list, or `add-flag` default), 1 repeat,
  both arms. It runs real models so it still needs `--budget`; the smoke
  run I do myself uses cheap models + `--budget 1`. `--self-test`: the
  whole script against a fake `wakil` binary (exit-code + result-json
  shapes), including the `reader+writer` refusal — no keys, no models.

Shell discipline: POSIX sh (install.sh precedent — `shellcheck -s sh`
clean), `set -eu`, no bashisms, `jq` required (bench.sh already lists it
in `harness_tools`).

## 5. Tests & gates (all blocks)

Per-block, failing test first (repo convention — the tests above are
written and failing before the implementation lands):

| Block | Command | Gate |
|---|---|---|
| pre | (fixture capture commit on baseline) | golden fixture lands |
| 0 | — (findings only) | plan committed |
| 1 | `go test ./internal/config/ ./internal/proxy/ ./internal/agent/ ./internal/tui/` + `scripts/check_config_docs.sh` | pass |
| 2 | `go test ./internal/agent/ ./internal/tools/` + race on agent | pass |
| 3 | — (narrative docs only; config pair already in Block 1) | pass |
| 4 | `shellcheck -s sh scripts/ab-roles.sh` + fake-wakil `--self-test` + `--smoke` (budget 1, cheap models) | summary.md shown raw |
| 5 | `go build ./...`, `go vet ./...`, `go test ./...`, `golangci-lint run`, `gofmt -l .` | green on .213 via `scripts/remote_test.sh host-verify <branch-ref>` pre-merge, then tag on green master |

Coverage floors: `scripts/check_coverage.sh` (agent/tools/exec/proxy) must
not regress below the floor — new code ships with tests above the floor.
Deadcode: `deadcode -test ./...` — every new helper must be referenced
(`-test` usage counts per the CI invocation in `check_deadcode.sh`; Block 1
keeps its surface minimal so nothing lands unused in Block 1).

## 6. Risks & open points

1. **Threshold semantics, resolved.** Aligned default (2000 tokens ≈ 8000
   chars) means the reader fires exactly where truncation starts; the token
   estimator (±30% on code) only moves the boundary slightly. Not an open
   point anymore.
2. **Reader latency.** +1 synchronous model call per large result adds
   p50 latency to turns with large outputs. A/B measures wall time per arm
   precisely because of this. Mitigation if bad: parallelize across the
   tool block (fan-out like subagents) — deliberately NOT in this release.
3. **Digest pointer validation.** The harness cannot verify claim↔pointer
   fidelity; a wrong pointer is worse than no pointer for one claim but
   the raw ref keeps main able to check. Prompt engineering + tests pin
   the contract; the A/B pass rate is the real measure.
4. **Allowlist classifier gaps.** The allowlist errs toward RAW (a tool not
   listed is never condensed), so the failure mode is a missed saving,
   never a correctness loss. Revisit the allowlist after the A/B data.
5. **Cost double-count.** Reader `Stream` usage must land under `reader`
   exactly once — set the category/source explicitly on the reader record,
   never through the aux recorder's defaults; a test pins single
   attribution. `BudgetUSD` counts reader spend (it is real spend).
6. **Golden scope, stated.** Golden = request messages + tools array +
   system prompt + `FormatCostSummary` + `ResultJSON` bytes with the reader
   unset. Intentional non-golden surfaces: plain `/model` listing gains
   `reader:`/`writer:` lines; `RepoState` gains `ReaderModel`/disabled
   fields (session state, not wire bytes).
7. **Consecutive-source note.** Reader spend triggers the summary tail
   whenever it has ever been on, so toggling off mid-session never hides
   past reader cost. No open point — design above.
8. **Subagent children** run without the reader (see §2). If the A/B shows
   subagent-heavy tasks dominating cost, that is the follow-up.

## 7. Commit plan (one signed commit per block)

0. `test: golden request fixture (roles-reader baseline)` — pre-step,
   captured on the baseline branch before Block 1 tests need it.
1. `docs: v0.8.24 plan — roles + reader (this file)` (plan commit).
2. Block 1: `feat: model roles + per-role cost tracking (reader off by default)`
   (+ config.example.json + configuration.md pair).
3. Block 2: `feat: reader role — condense large tool results with read_raw`.
4. Block 3: `docs: roles-reader guide`.
5. Block 4: `feat: scripts/ab-roles.sh A/B harness for reader vs main`.
6. Block 5 (release): `docs: CHANGELOG — 0.8.24 heading` (+ version commit),
   host_verify on the branch pre-merge, then annotated tag on green master,
   pushed by name (per AGENTS.md).

Mashūra plan round 1 fired on this file (open question: "what is wrong,
missing or risky in this plan?"). Blocking findings are folded in above
(§R0); the rest of the debate is recorded in §6. A second round runs only
if the implementation review raises material design issues. Max 2 rounds.
