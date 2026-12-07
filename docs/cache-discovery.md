# Prompt-Caching Discovery — Wakil v0.8.25 (`e33a78a8`)

Scope: main `z-ai/glm-5.2` via OpenRouter; ~19–22k uncached input tokens at session start across 22 back-to-back headless sessions sharing the same base context; ~87% cached inside a session.

## 1. Context & TL;DR
- **Verified prefix mutation (cold turn 1) — RESOLVED in v0.8.26 Block 3 (see §5):** `repo_map` spill path in `Conv[0]` embeds per-session `chatID` dir + `os.CreateTemp(cacheDir, safe+"-*.txt")` random suffix (`internal/tools/toolcap.go:378-402` via `SpillToCache`, `toolcap.go:409-417`; headless/TUI both run `injectRepoMap` via `InjectDate: true`, `internal/wiring/bootstrap.go:263`); `Conv[0]` mutates from repo-map line onward (earlier static lines stay identical, so a provider caching *up to* the first differing byte could still hit the preamble before it, whereas whole-message hashing or OpenRouter's default sticky hash of `messages[0]` diverges). First system message now byte-identical for two sessions started in the same directory.
- **Unmeasured routing/affinity hypotheses (not proven cache misses):** per-session `session_id` UUID (`proxy.Client.Stream`, `internal/proxy/client.go:1281-1284`; `a.chatID()`, `internal/agent/app.go:1057-1065`) and missing `provider.only`/`order` (`internal/proxy/client.go`, `internal/proxy/transport.go`, `internal/counsel/oracle.go`) — OpenRouter does not state whether distinct `session_id`s share a Z.AI cache, and whether `z-ai/glm-5.2` had >1 active provider during the A/B run was not verified.
- **Baseline is large and automatic-only for GLM:** no `cache_control` for `z-ai/glm-5.2` unless explicitly opted in (`anthropicCacheHeuristic`, `internal/proxy/client.go:352-359`); memory digest is a deterministic session-start snapshot (`buildPreambleForNetwork`, `internal/agent/app.go:2502-2558`) differing only when a session writes/expires entries (not verified for the 22 A/B runs), plus turn-1 retrieval (`internal/agent/app.go:1445-1447`).

## 2. Part 1 — Wakil v0.8.25 Code Findings
**Q1. `session_id` / `x-session-id` / `prompt_cache_key`.** No request sends `x-session-id` or `prompt_cache_key` (`internal/proxy/client.go`, `internal/proxy/transport.go`, `internal/counsel/oracle.go`).
Body `session_id` IS sent on OpenRouter hosts in `proxy.Client.Stream` (`internal/proxy/client.go:1281-1284`):
```go
if isOpenRouterHost(c.BaseURL) {
    if c.ChatID != "" {
        body.SessionID = c.ChatID
    }
}
```
- Main: `c.ChatID` = per-session UUID (`a.chatID()`, `internal/agent/app.go:1057-1065`).
- Subagents: `ChatID: subChatID` fresh per dispatch (`internal/agent/subagent.go:1455`; comment `internal/agent/app.go:1054-1055`).
- Reader: `ChatID: a.chatID() + "-reader"` (`internal/agent/reader.go:371`).
- Writer: `ChatID: a.chatID() + "-" + runID` (`internal/agent/writer.go:711`).
- Prune rater: `ChatID: a.chatID()` when named endpoint (`internal/agent/prune.go:2529`); reuses `a.Client` when `"main"` (`internal/agent/prune.go:2511-2513`).
- Mashūra counsel: `req.SessionID` in `callOpenRouter` (`internal/counsel/oracle.go:588-594`) ONLY when `ccfg.UseCache` (debate R1/R2), using `ccfg.SessionID` or `ccfg.OperationID + "/" + model`; omitted on non-debate reviews/checks.

**Q2. OpenRouter `provider` preferences.** Never set: `order`, `only`, `allow_fallbacks`, `sort`, `ignore` do not exist anywhere in request builders (`internal/proxy/client.go`, `internal/proxy/transport.go`, `internal/counsel/oracle.go`).
Only injected `provider` fields are `provider.zdr: true` and `provider.data_collection: "deny"` in `withZDRFields` (`internal/proxy/policy.go:133-156`), called by `ApplyPolicy` (`internal/proxy/policy.go:243-252`) only when `/zdr` is `on`/`auto` on an OpenRouter host; off by default.

**Q3. `cache_control` breakpoints.** Implemented ONLY on `proxy.Client.Stream` (`internal/proxy/client.go:1195-1202`) via `anthropicCacheHeuristic` (`internal/proxy/client.go:352-359`) and `computeCacheBreakpoints` (`internal/proxy/client.go:318-335`):
```go
func anthropicCacheHeuristic(flag *bool, model string) bool {
    if flag != nil {
        return *flag
    }
    lower := strings.ToLower(model)
    return strings.Contains(lower, "anthropic/claude") ||
        strings.HasPrefix(lower, "claude-")
}
```
Applies to any `proxy.Client` endpoint (`openai` and `ilm-proxy` kinds) when endpoint `cache_control: true`, OR when unset (`nil`) AND model matches `anthropic/claude*`/`claude-*`; off for `z-ai/glm-5.2`, `meta/muse-ember`, Gemini, Qwen unless opted in.
Placement (`computeCacheBreakpoints`, `internal/proxy/client.go:318-335`): at most 2 message-level breakpoints — `messages[0]` and last message with non-null content — serialized as `content: [{"type":"text","text":...,"cache_control":{"type":"ephemeral"}}]` (`marshalWireMessages`, `internal/proxy/client.go:249-311`); never marks `tools[]`, never sets `ttl: "1h"`, never uses top-level `cache_control`.
Mashūra counsel (`internal/counsel/oracle.go:577-587`, `orReq`/`orMsg`): plain string `Content` only — no breakpoints at all, even for Claude.

**Q4. First-request order & two sessions 1 minute apart (same dir).** Request JSON order (`wireBody`, `internal/proxy/client.go:1207-1223`): `messages` (`Conv[0]` system preamble, optional transient system messages, optional MCP preload pair, `user`), `tools`, `session_id`, `plugins` (`context-compression: false` on OpenRouter, `client.go:1281-1297`).
`Conv[0]` order (`buildPreambleForNetwork`, `internal/agent/app.go:2359-2563`): (1) prune section if enabled (`app.go:2377-2379`); (2) `AgentPrompt`/`AgentCorePrompt` (`app.go:2385-2392`); (3) modules index if `context_modules == "on"` (`app.go:2398-2400`); (4) `AGENTS.md` root+ancestors (`app.go:2412-2413`); (5) `Current date: <weekday, D Month YYYY>...` day granularity (`app.go:2360,2432`); (6) `Working directory: <cwd>.` (`app.go:2433-2439`); (7) sandbox inventory (`app.go:2442-2446`); (8) LSP (`app.go:2452-2465`) & browser (`app.go:2468-2483`) lines; (9) repo-map line (`injectRepoMap`, `internal/agent/repomap.go:244-269` via `app.go:2488-2495`); (10) memory digest (`app.go:2502-2558`: active durable/mid-tier/pending counts, up to 5 recent keys, namespace counts, deterministic sort); (11) network line (`app.go:2561`). After `Conv[0]`, `requestMessages` (`internal/agent/styleguides.go:447-479`) inserts transient `role: "system"` at index 1: active style guide(s), then `rolesActiveHint()` if reader/writer active; then `Conv[1:]`: optional MCP preload pair (`app.go:1479-1491`), optional split-prompt extension (`app.go:1499`), then `user` (FTS5 retrieval folded in, `internal/agent/retrieval.go:16-18,51`; `app.go:1445-1447`).
**What differs between two sessions 1 minute apart** (turn-1 prefix miss): (1) **verified prefix mutation** — repo-map spill path in `Conv[0]`: `SpillToCache` (`internal/tools/toolcap.go:409-417`) → `spillToDisk` (`toolcap.go:378-402`, `os.CreateTemp(cacheDir, safe+"-*.txt")`) embeds per-session `chatID` dir + random suffix (`.../toolcache/<chatID>/repo_map-<rand>.txt`); headless/TUI both run `injectRepoMap` via `InjectDate: true` (`internal/wiring/bootstrap.go:263`); `messages[0]` mutates from repo-map line onward, earlier static lines (`AgentPrompt`, `ModuleIndex`, `AGENTS.md`, date, cwd, `SandboxTools`, LSP/browser) remain identical, so prefix-to-first-diff caching could still hit everything before the repo-map line, whereas whole-message hashing or OpenRouter's default sticky hash of `messages[0]` diverges; (2) **unmeasured routing hypothesis** — `session_id` body (`internal/proxy/client.go:1282-1284`) fresh UUID; distinct `session_id`s sharing a Z.AI cache is **NOT STATED**; (3) memory digest snapshot (`app.go:2502-2558`) — deterministic at session start, differs only when a session writes/expires entries, not verified for the 22 A/B runs; (4) turn-1 user: `retrieveMemoryContext` FTS5 (`app.go:1445-1447`), optional `mcpPreloadPair` (`app.go:1479-1491`), `ModuleIndex` `(pre-loaded: ...)` (`internal/agent/modules.go:565-567`); (5) midnight rollover only if minute crosses 00:00 (`Current date:`, `app.go:2618`).

Repo-map excerpt (`injectRepoMap`, `internal/agent/repomap.go:244-269`):
```go
spillPath := wtools.SpillToCache(chatID, "repo_map", result.Outline)
...
line := fmt.Sprintf("Repo map: %d files in %d directories (depth ≤%d). "+
    "Full outline at: %s",
    result.FileCount, result.DirCount, repoMapMaxDepth, spillPath)
```

**Q5. Tool-list determinism.** Deterministic within a fixed config/connected set, with one late-MCP caveat:
- `BuildTools` (`internal/agent/mcp_manager.go:1141-1185`): fixed group order `DefaultTools` → `check_pending`/`wait_for_completion`/`collapse_context` → SearXNG → `mcp.OpenAITools()` sorted by `SortToolsByName` (`internal/agent/mcp_manager.go:487`; `internal/agent/cache_stable.go:25-35`) → Mashūra → LSP → Browser.
- `BuildToolsWithModules` (`internal/agent/modules.go:599-636`): sorts entire core array via `SortToolsByName` (`modules.go:633`).
- `toolsForTurn` (`internal/agent/mcp_manager.go:968-988`): appends `read_raw`, `read_with_reader`, applies `withWriterTools` (strips hidden write tools, appends `write`/`revise`).
- Caveat when `context_modules` is off: MCP connects asynchronously; `toolsForTurnCore` (`internal/agent/mcp_manager.go:993-1032`) replaces MCP slice live as servers finish, so turn-1 tool arrays differ if readiness timing differs. With `context_modules: "on"`, returns frozen `a.Tools` (`mcp_manager.go:998-1000`), though `ModuleRegistry.modules` order in `ModuleIndex()` reflects first-turn silent refresh (`app.go:1470-1474`).

**Q6. Mid-session early-context changes (divergence point).**
- `collapse_context`/auto collapse (`internal/agent/collapse.go:840-919`; `streamTurn`, `internal/agent/turn_phases.go:384`; turn entry `app.go:1502`): diverges from first message of collapsed turn.
- Round pruning `pruneCheck`/`pruneProjection` (`internal/agent/turn_phases.go:383`; `internal/agent/collapse.go:830-833`): from earliest pruned tool-result message.
- Compaction/hard-max `fitConvToWindow`/`Compact` (`internal/agent/app.go:1503`; `internal/agent/compact.go:657-663`): inserts `[Summary of earlier conversation]` after `pinnedPrefix`, diverges immediately after `Conv[0]` (index 1).
- Stale eviction `evictStaleToolResults` (`internal/agent/app.go:2850`): from oldest evicted tool message.
- Byte guard `trimToolResults` (`internal/proxy/client.go:1306-1333`): from earliest trimmed tool message.
- Transient guides/roles `requestMessages` (`internal/agent/styleguides.go:447-479`; `observeStyleToolPath`, `styleguides.go:338-358`): style guide from `messages[1]`; role switch changes `tools[]` — invalidates entire cache on Anthropic/Alibaba, or from wherever the provider places `tools` otherwise (wire has `messages` before `tools`, `internal/proxy/client.go:1207-1223`; provider assembly varies: Anthropic `tools → system → messages` ([Anthropic](https://platform.claude.com/docs/en/build-with-claude/prompt-caching)), Alibaba folds `tools` into system ([Alibaba Context Cache](https://www.alibabacloud.com/help/en/model-studio/context-cache)), Z.AI ordering **NOT STATED**).
- Preamble `ensurePreamble`/`invalidatePreambleLocked` (`internal/agent/app.go:2593-2694`): day/`/network`/`/prompt` change from index 0.
- Late MCP (`mcp_manager.go:993-1032`): modules off mutates `tools[]` mid-session → invalidates entire cache on Anthropic/Alibaba (or from provider's `tools` position otherwise, Z.AI **NOT STATED**); modules on, `load_module` appends at tail (`modules.go:275-278`) preserving prefix.

**Q7. Usage fields & cost.** `proxy.Client.Stream` & `proxy.Client.Exec` (`internal/proxy/client.go:413-437,1601-1616`; `internal/proxy/transport.go:291-309`): `usage.prompt_tokens_details.cached_tokens` → `UsageStat.CachedTok`; top-level `usage.cache_creation_input_tokens` → `UsageStat.CacheWriteTok`; **RESOLVED in v0.8.27:** `usage.prompt_tokens_details.cache_write_tokens` is now read when the top-level field is absent (nested shape flagged via `CacheWriteInPrompt`; the subset leaves the input bucket in cost arithmetic only — `InputTok` stays the provider's prompt count for context tracking); `usage.cost` → `UsageStat.ProviderCostUSD` (`HasProviderCost=true`). Gap excerpt (`streamChunk`, `internal/proxy/client.go:424-431`):
```go
PromptTokensDetails *struct {
    CachedTokens int64 `json:"cached_tokens"`
} `json:"prompt_tokens_details"`
CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
```
Mashūra counsel (`internal/counsel/oracle.go:852-860`): copies `InputTok`/`OutputTok`/`ReasoningTok`/`WebSearchRequests`/`ProviderCostUSD`; **RESOLVED in v0.8.26:** `OracleUsage` now records `CachedTok`/`CacheWriteTok` and is plumbed into the cost tracker via `RecordOracleCostFor`.
Cost: when `usage.cost` returned (OpenRouter), provider cost wins verbatim (`priceUsage`, `internal/agent/app.go:1916-1920`; `mashuraCostFor`, `app.go:2278-2280`) — provider-billed cache-write surcharge/read discount already inside `usage.cost`.
Fallback `ModelRateCost` (`internal/config/config.go:1150-1168`; `externalInferenceCost`, `app.go:2204-2240`): `(inTok-cached)` at `InputUSDPer1M`, `cached` at `CachedInputUSDPer1M`, `CacheWriteTok` at `CacheWriteUSDPer1M` additive; for OpenRouter reads `0` unless top-level emitted. Local/modeled (`app.go:1895-1901`): flat rate on `InputTok+OutputTok`, no cache split.

**Q8. First-request size by part.** Wakil has `proxy.ApproxTokens(chars) (chars+3)/4` (`internal/proxy/cost.go:631-636`), hardcoded module descriptions in `builtinModules` (`internal/agent/modules.go:133-189`: `skills-authoring ~2.3k tok`, `edit-extras ~0.4k tok`, `staging ~0.6k tok`, `search ~1.5k tok`, `browser ~1.2k tok`, `lsp ~0.6k tok`), plus `TranscriptSize` (`internal/agent/styleguides.go:481-483`), but **no existing command/breakdown** reporting per-part sizes (system vs core tools vs each MCP server vs skills vs `AGENTS.md` vs memory); exact counts require running Wakil or a measurement helper.

## 3. Part 2 — Provider & OpenRouter Capabilities
**Q1. OpenRouter sticky routing** ([OpenRouter Prompt Caching](https://openrouter.ai/docs/guides/best-practices/prompt-caching) · [Provider Routing](https://openrouter.ai/docs/guides/routing/provider-selection)): without `session_id`, activates only after a cache hit is detected (cache read price < regular input price); with `session_id`, on any successful request even before cache observed.
Key = account+model+conversation key; default = hash of first system/developer + first non-system message; `session_id` body/`x-session-id` header used directly (body wins; ≤256 chars), else `prompt_cache_key`. Lifetime 60 minutes inactivity, reset per successful request; errors do not update cache. `provider.order` disables sticky routing; unavailability falls back to next-best provider.

**Q2. `session_id` vs `x-session-id` vs `prompt_cache_key`** ([OpenRouter Prompt Caching](https://openrouter.ai/docs/guides/best-practices/prompt-caching)): `session_id` body (≤256) = explicit sticky key + Logs Sessions grouping + forwarded as part of Z.AI session affinity key; `x-session-id` header (≤256) = same role, lower precedence, works where body field not accepted; `prompt_cache_key` body = OpenAI-style fallback if neither set.
Fit for Wakil: `session_id` (already sent, Q1) gives turn-1 stickiness/Z.AI affinity inside a session, but fresh per-session UUID defeats cross-session affinity unless stable workspace/arm key (or shared-prefix group key) used; sharing merges Logs Sessions view.

**Q3. Provider pinning × sticky routing** ([Provider Routing](https://openrouter.ai/docs/guides/routing/provider-selection) · [Prompt Caching](https://openrouter.ai/docs/guides/best-practices/prompt-caching)): under `provider`: `order`/`only`/`ignore` (`string[]`), `allow_fallbacks` (bool, default `true`), `sort` (`"price"|"throughput"|"latency"` or `{by,partition}`), `zdr`, `data_collection` (`"allow"|"deny"`), `require_parameters`, `quantizations`, `max_price`; slugs `provider[/variant][/region][/tier]`.
`provider.order` switches off sticky routing; `only`/`ignore` narrow pool (≥2 left: default+sticky still pick); `only: ["<single-slug>"]` or `order`+`allow_fallbacks:false` forces one provider across all sessions.

**Q4. Provider matrix (models in use).**
| Model | Mode | Write / Read | TTL / Min |
|---|---|---|---|
| Z.AI `z-ai/glm-5.2` ([Prompt Caching](https://openrouter.ai/docs/guides/best-practices/prompt-caching)) | Automatic, no `cache_control` | Write no cost (limited-time free); read discounted ~0.2× | TTL & min on OpenRouter: **NOT STATED**; affinity key from account+`session_id` |
| Anthropic Claude ([Prompt Caching](https://openrouter.ai/docs/guides/best-practices/prompt-caching); [Anthropic](https://platform.claude.com/docs/en/build-with-claude/prompt-caching); [Sonnet 4.6](https://openrouter.ai/anthropic/claude-sonnet-4.6); [Opus 4.6](https://openrouter.ai/anthropic/claude-opus-4.6)) | Explicit `cache_control:{"type":"ephemeral"}` max 4, or top-level automatic moving breakpoint | 5m write 1.25×, 1h write 2×, read 0.1× (0.05×/0.025× on 5.5/5.1–5.2) | 5m refreshed on hit, optional 1h; min 1,024 (Sonnet 4.6/Opus 4.8/Sonnet 5), 4,096 (Opus 4.6/4.5, Haiku 4.5), 2,048 (Opus 4.7), 512 (5.x) |
| Google Gemini ([Prompt Caching](https://openrouter.ai/docs/guides/best-practices/prompt-caching); [Vertex](https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/context-cache/context-cache-overview?hl=en); [Gemini 3.1 Pro](https://openrouter.ai/google/gemini-3.1-pro-preview)) | Implicit automatic (2.5+/3.x) + explicit `cache_control` supported | Implicit: no write/storage fee, read 0.25× (OpenRouter 2.5) / 0.1× (Vertex 90% off; page $0.20/M vs $2.00/M); explicit: write=input+5m storage, read 0.25× | Implicit: avg 3–5m in-memory, up to 24h durable; min 1,024 Flash 2.5 / 4,096 Pro 2.5 & Gemini 3 / 6,144 for 3.1 Pro Preview (Vertex); explicit: 5m fixed non-refreshing, last breakpoint only |
| Meta Muse ([Meta](https://openrouter.ai/meta); [Muse Wonder](https://openrouter.ai/meta/muse-wonder)) | **NOT STATED** on OpenRouter prompt-caching page (no Meta section) | Model page: Vertex & Meta cache read $0.20/M vs $4.00/M (0.05×), ~89%–93% observed hits; write price **NOT STATED** | Mode, TTL, min for `meta/muse-ember`/`meta/muse-wonder`: **NOT STATED** |

**Q5. Cross-session sharing, identical prefix.** Anthropic ([Anthropic](https://platform.claude.com/docs/en/build-with-claude/prompt-caching)): isolated by organization (and workspace on Claude API/AWS/Foundry; org-only on Vertex/Bedrock) — **YES**, same org/workspace sessions share on exact prefix via `cache_control` if OpenRouter routes to same provider.
Z.AI via OpenRouter ([Prompt Caching](https://openrouter.ai/docs/guides/best-practices/prompt-caching)): affinity key = account+`session_id`; whether different `session_id`s hit same cache **NOT STATED**. Gemini ([Vertex](https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/context-cache/context-cache-overview?hl=en)): implicit caches scoped per Google Cloud project (best-effort); cross-session guarantee via OpenRouter shared account **NOT STATED**. Meta Muse: **NOT STATED**.

**Q6. Other Wakil endpoint kinds.** Direct OpenAI-compatible DashScope ([Alibaba Context Cache](https://www.alibabacloud.com/help/en/model-studio/context-cache)): implicit automatic (cannot disable; min 1,024 Alibaba / 512 Zhipu GLM; 100% write, typically 20% read, 20–25% GLM-5.2 by region; TTL indeterminate) and explicit (`cache_control:{"type":"ephemeral"}`, up to 4, 20-block lookback; min 1,024; 5m reset on hit, 1h Kimi K3; 125% write, 10% read; mutually exclusive); tools fold into system message, stable order/JSON required; cross-session isolation granularity **NOT STATED**.
Local llama.cpp ([llama.cpp README](https://github.com/ggml-org/llama.cpp/blob/master/tools/server/README.md)): automatic prefix KV reuse when `cache_prompt` true (default `true`; Wakil optional `EndpointConfig.CachePrompt`); warm slot via `--slot-prompt-similarity` (default `0.10`, `0.0` disables) or `id_slot` (`-1`=auto); idle slots saved via `--cache-ram` (default 8192 MiB)+`--cache-idle-slots` (default enabled)+`--kv-unified`; separate sessions sharing prefix reuse KV, no fee, bounded by `--cache-ram`/slot count.

## 4. Part 3 — Where Cache Is Lost, Possible Changes, What Must Be Measured
**Verified prefix mutations (from Part 1):** (1) cross-session repo-map spill path in `Conv[0]` (Q4.1); (2) memory-digest snapshot differs only when a session writes/expires entries (Q4.3, not verified for 22 A/B runs); (3) mid-session mutations: collapse, prune, stale eviction, style-guide injection, role switch, late MCP when modules off (Q6).
**Unmeasured routing/provider hypotheses (not proven misses):** (4) per-session `session_id` UUID (Q1/Q4.2) — distinct `session_id`s sharing a Z.AI cache **NOT STATED**; (5) no provider pinning → possible multi-provider dispersion on turn 1 (Q2) — whether `z-ai/glm-5.2` had >1 active provider not verified.
**Not cache-hit-rate issues (both RESOLVED in v0.8.26/v0.8.27):** (6) accounting gap — `prompt_tokens_details.cache_write_tokens` is now read via `CacheWriteInPrompt` (`internal/proxy/client.go:424-431`), affects local fallback cost/display only; (7) Mashūra `cache_control` — Anthropic cache markers are now sent on every Anthropic-class panel call (`internal/counsel/oracle.go:577-587`), with `OracleUsage` recording cached tokens.
| Change | Supporting Finding | Size | Expected Effect |
|---|---|---|---|
| Stable spill path for repo map across sessions in same dir, or move mutable path out of prefix — DONE: repo-map line carries a stable hashed path (workspace+outline hash, no chatID/random suffix), preamble byte-identical across sessions | Q4 `internal/agent/repomap.go:244-269`; `internal/tools/toolcap.go:378-417`; `internal/wiring/bootstrap.go:263` | Medium | Prefix stable across sessions, better cross-session hit chance |
| Stable workspace-scoped `session_id` (or shared-prefix group key) instead of fresh UUID | Q1 `internal/proxy/client.go:1281-1284`; `internal/agent/app.go:1057-1065` | Small–Medium | Consistent sticky routing and Z.AI affinity across back-to-back sessions |
| Optional `provider.only` pinning for OpenRouter endpoints — DONE: new optional endpoint setting `provider_only` (`provider.only`; `provider.order` never set) | Q2 `internal/proxy/policy.go:133-156` | Small | Single provider across sessions, avoids dispersion cold starts |
| Freeze/move memory digest, style guides, roles hint out of early prefix or make digest deterministic | Q4 `internal/agent/app.go:2502-2558`; Q6 `internal/agent/styleguides.go:447-479` | Medium | Fewer turn-1 and mid-session prefix breaks |
| Parse `prompt_tokens_details.cache_write_tokens` (accounting only); add `cache_control` to Mashūra Claude where supported — DONE: usage now reads `cache_write_tokens` too (v0.8.27, nested shape via `CacheWriteInPrompt`); Mashūra requests carry Anthropic cache markers for Anthropic-class models and `OracleUsage` records cached tokens | Q7 `internal/proxy/client.go:424-431`; Q3 `internal/counsel/oracle.go:577-587` | Small | Correct cache-write accounting; possible Mashūra Claude reuse within TTL |
| Keep `context_modules: "on"` / frozen `tools[]` for stable tool order | Q5 `internal/agent/mcp_manager.go:993-1032` | Small | Avoid late-MCP full-cache invalidation |
Note: §4 loss-list numbers are independent of table row order; table cites §2 Q-findings.

## 5. Block 3 close-out (v0.8.26)

- Repo map: the repo-map line carries a stable hashed path (workspace+outline hash), preamble byte-identical across sessions. The stable file is read via read_file/read_file_full (host intercept); read_raw stays chat-scoped (v0.8.25 confinement, unchanged).
- Usage: usage now reads `cache_write_tokens` too (nested shape flagged via `CacheWriteInPrompt`; the subset leaves the input bucket in cost arithmetic only — `InputTok` stays the provider's prompt count for context tracking).
- Mashūra: requests carry Anthropic cache markers for Anthropic-class models and `OracleUsage` records cached tokens (plumbed into the cost tracker via `RecordOracleCostFor`). Markers are sent on every Anthropic-class panel call (2 breakpoints: system + user); the cost effect on one-shot reviews is unmeasured — a cache write costs a write premium with no read when the prefix never repeats (see the measuring list below).
- New optional endpoint setting `provider_only` (`provider.only`; `provider.order` never set) (main-path clients only; Mashūra panel calls do not carry it — see docs/configuration.md).

**What can only be answered by measuring:** diff two turn-1 request bodies under `WAKIL_DEBUG_REQUESTS` (`internal/agent/turn_phases.go:398-401`, `dumpDebugRequest`) to confirm byte-level diffs (repo-map path, digest, retrieval) and check whether `z-ai/glm-5.2` routes across multiple providers; whether Z.AI via OpenRouter shares prefix cache across sessions when `Conv[0]` byte-identical + same provider/key; real per-part token split of the ~19–22k prefix (no breakdown today, Q8); whether `provider.only` vs shared `session_id` avoids cold starts on `z-ai/glm-5.2`; actual cache behaviour of `meta/muse-ember` (**NOT STATED** in docs); whether Mashūra debate/check benefits from `cache_control` within 5m TTL.
