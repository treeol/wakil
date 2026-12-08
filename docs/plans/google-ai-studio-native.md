# Architecture & implementation plan — native Google AI Studio (Gemini) support (Option B)

Status: **REVIEWED (Mashūra Round 1 folded — ready for Phase 0 live-API spike & implementation after v0.8.29)**
`meta/muse-wonder` and `google/gemini-4-neon` reviewed this plan and their findings are folded below.
This is a standalone future plan. It is grounded in the Wakil codebase as of
writing (post-v0.8.28, pre-v0.8.29 tag); line numbers are given so every claim
can be checked, and will drift — re-verify them at implementation time.
Package/symbol names are exact. No code in this document is written yet.
Nothing in Phases 1–4 may be committed until the Phase 0 live-API spike
(Section 6) has been run against a real Google AI Studio key and its
results recorded.

The short version: add a third endpoint kind, `kind: "google"`, that speaks the
Gemini Generative Language API natively (`generateContent` /
`streamGenerateContent`) instead of the OpenAI Chat Completions shape, in a new
`internal/proxy/google.go` that is dispatched from `Client.Stream` /
`Client.Exec` exactly where the OpenAI shape is built today. Everything above
the proxy (`proxy.Message`, `proxy.ToolCall`, `Client.Stream`'s callers) is
unchanged. Mashūra counsel gains a `google:<model>` member transport on the
same wire code. Existing `openai` and `ilm-proxy` configs must send
**byte-identical** wire requests after this change (Section 1.3).

---

## 1. Goal & scope

### 1.1 Goal

Add a first-class native Google AI Studio endpoint kind:

- `kind: "google"` alongside `"openai"` and `"ilm-proxy"`, targeting the Gemini
  Generative Language API: `https://generativelanguage.googleapis.com` by
  default, configurable `base_url` for mocks/proxies.
- Native wire protocol only. Routing Gemini through OpenRouter
  (`kind: "openai"`, `base_url: https://openrouter.ai/api`,
  `model: "google/gemini-2.5-pro"`) already works today and is out of scope;
  this plan adds the direct AI Studio path with its own auth, thinking
  controls, usage accounting, and model metadata.

### 1.2 Scope — works uniformly across

- **Main conversation loop**: streaming, tool calling, vision/image inputs,
  thinking/reasoning, token limits, retries, debug request dumps
  (`WAKIL_DEBUG_REQUESTS`).
- **Model roles**: `roles.reader`, `roles.writer`; **subagents**
  (`subagent_endpoint`); **context-prune rater** (`context_prune_rater`);
  **side-questions** (`internal/agent/side_question.go`).
- **Switching and discovery**: `/backend` switching, `/model`
  listing/switching, context-window resolution (`internal/agent/ctxlimit.go`),
  and `wakil init --provider google`.
- **Mashūra counsel**: `google:<model>` (alias `gemini:<model>`) panel members
  using the Google AI Studio API key directly, alongside existing
  `openrouter:` / `anthropic:` members.

### 1.3 Non-negotiable invariant — golden no-op

Existing `openai` and `ilm-proxy` configs send byte-identical wire requests
and behave identically after this change. The codebase already states this
guarantee for `marshalWireMessages` (`internal/proxy/client.go:231-232`,
`internal/proxy/client.go:1210`) and the endpoint-shape tests
(`internal/proxy/endpoint_shape_test.go`) pin it. Every phase of Section 6
must keep those tests green unmodified, and Phase 2 adds an explicit golden
test for the new `ToolCall.ThoughtSignature` / `Message.ThoughtSignature`
fields (Sections 3.4, 3.7). Any new field on `proxy.Message` or
`proxy.ToolCall` must be stripped from OpenAI/ilm-proxy wire bodies via
dedicated wire structs (Section 3.4), and every `json.Marshal` site of
`Message`/`ToolCall` across `internal/` must be audited in Phase 2
(Section 6).

### 1.4 Non-goals (v1)

- Vertex AI (OAuth2 service-account auth, different host and billing).
- Explicit context caching (`cachedContents` API). Gemini 2.5+/3.x implicit
  caching is **opportunistic, not guaranteed**: Wakil's prefix is
  **append-mostly** (day-stable pinned preamble at `Conv[0]`, but tool
  results and per-turn mutations grow the transcript), so cache hits are
  opportunistic rather than reliable. To give implicit caching the best
  chance, tool declaration ordering and schema sanitization **must be
  deterministic** — no Go map-iteration jitter (sorted keys, stable tool
  order) — otherwise the prefix varies between requests and cache hits drop
  to zero. Explicit cached contents are a follow-up.
- Gemini server-side grounding/code-execution tools (`googleSearch`,
  `codeExecution`) as request tools; see the server-tools note in Section 5.3.
- Gemini image/audio generation. Vision *input* is in scope (Section 3.4).

---

## 2. Config & credentials

Files: `internal/config/config.go`, `cmd/wakil/configshow.go`,
`internal/initcmd/`, `internal/proxy/policy.go`.

### 2.1 New kind constants

- `config.EndpointKindGoogle = "google"` next to
  `EndpointKindOpenAI`/`EndpointKindIlmProxy`
  (`internal/config/config.go:29-32`).
- `proxy.KindGoogle = "google"` next to `KindOpenAI`/`KindIlmProxy`
  (`internal/proxy/client.go:503-506`). The comment there says the constants
  are duplicated rather than importing config to avoid inverting the package
  dependency; `client.go` in fact already imports `internal/config` (for
  `IsOpenRouterHost`), so that comment is stale — update it while adding the
  constant, and keep the duplication pattern for consistency.

### 2.2 `base_url` default — design choice (recommendation: default)

Today `base_url` is required for every kind
(`internal/config/config.go:2884-2886` in `resolveEndpoint`). For
`kind == "google"` with `base_url == ""` there are two defensible rules:

- **(a) Require it** (consistent with `openai`): one rule for all direct
  kinds, explicit config, no hidden host.
- **(b) Default to `https://generativelanguage.googleapis.com`** (recommended):
  ergonomic — `{"kind": "google", "model": "gemini-2.5-pro"}` is a complete
  endpoint; custom `base_url` remains available for mocks/proxies (and is how
  tests will point at `httptest` servers).

Recommendation: **(b)**. It must be applied *before* the required-`base_url`
check in all three validators (Section 2.4) so load, `/backend` switch, and
subagent normalization cannot disagree. The default applies only when the key
is absent/empty; an explicit `base_url` always wins. Document it in
`docs/configuration.md` and `config.example.json` (CI enforces consistency via
`scripts/check_config_docs.sh`).

URL construction rule: `base_url` is an origin (scheme + host + optional path
prefix); the transport appends `/v1beta/models/...` (Section 3.2). Trailing
slashes are trimmed (`strings.TrimRight(base, "/")`, the existing idiom in
`internal/agent/backends.go:37`). `internal/initcmd`'s `normalizeBaseURL`
(`internal/initcmd/init.go:314-323`) strips a `/v1` suffix because it assumes
an OpenAI base; the Google init path must not run that normalization
(Section 2.7).

### 2.3 `model` required; `models/` prefix stripped at wire time

- `model` is required for `kind == "google"`, exactly like `openai`
  (`internal/config/config.go:2873-2876`). The value is the literal Gemini
  model ID: `gemini-2.5-pro`, `gemini-2.5-flash`, `gemini-3-flash-preview`,
  etc.
- Both `gemini-2.5-pro` and `models/gemini-2.5-pro` must work. Do **not**
  normalize in config validation (keep the literal the user wrote);
  strip a leading `models/` in the wire helpers (`google.go` URL builder,
  `fetchContextLimitGoogle`, `fetchGoogleModelList`) so display, limits, and
  requests agree. One helper, e.g. `googleModelID(model string) string`, in
  `internal/proxy` (or `internal/config` if the agent needs it too — the
  agent already imports both; put it in `proxy` and export, matching
  `proxy.IsOpenRouterHost`).

### 2.4 Validation touchpoints — all three switches

Three places switch on `EndpointKind*` and must learn the `google` case with
identical defaulting (Section 2.2):

| Site | Location (verified) | Current shape |
|---|---|---|
| `resolveEndpoint` | `internal/config/config.go:2834` | `switch ep.Kind` at :2872; `openai` requires model, `ilm-proxy` defaults model to `"ilm"`, default rejects unknown kind; `base_url` required at :2884 |
| `NormalizeEndpoint` | `internal/config/config.go:3149` | Same switch at :3157; used for any named endpoint (subagents, roles, rater) |
| `handleEndpointSwitch` | `internal/agent/commands.go:87` | Same switch at :98; `/backend` switch path |

`google` case in each: require `model`; default `base_url` per Section 2.2.
Error strings must name the kind and the missing field, mirroring the existing
messages. Note `resolveEndpoint` also handles env/flag overrides
(`ILM_MODEL`/`WAKIL_MODEL`, `ILM_BASE_URL`/`WAKIL_BASE_URL`) after the switch
— the default must be applied so an override still wins over the default.

### 2.5 `IsDirectKind` — the helper that prevents the classic miss

Add `config.IsDirectKind(kind string) bool` =
`kind == EndpointKindOpenAI || kind == EndpointKindGoogle`. The codebase has
~15 sites that test `kind == EndpointKindOpenAI` (or its negation) to mean
"direct, non-proxy endpoint" — no `X-Ilm-*` headers, `ConfiguredModel` wins,
no `/v1/ilm/*` probes, no backend routing. Every one of them must treat
`google` as direct. Verified inventory (production code; tests excluded):

- `internal/agent/backends.go:88` (`FetchBackendListWithFallback` — skip
  `/v1/ilm/backends`), `:197` (`FetchModelListForEndpoint`).
- `internal/agent/ctxlimit.go:214` (`fetchContextLimitForKind`).
- `internal/agent/commands.go:99` (`handleEndpointSwitch` switch), `:190`
  (`ApplyModelOverride`), `:253` (`rolePriceNote`), `:857` (`/backend`
  branch), `:1061` (`/model`), `:1488` (`/learn`).
- `internal/agent/reader.go:275` (`roleBackendForView`).
- `internal/agent/subagent.go:991` (`applyModelOverride`), `:1175`
  (`resolveSubagentBackendForEndpoint`), `:1445` (child client build).
- `internal/agent/writer.go:518` (revise-round `ConfiguredModel`), `:648`
  (`writerEndpointSnapshot`), `:696` (`buildWriterChildWithExecutor`).
- `internal/agent/mashura_command.go:240`, `internal/agent/repostate.go:300`
  (restore-backend gate), `internal/agent/writer.go:333` and
  `internal/agent/writer_background.go:368` (writer background gate).

Review each site's *meaning* before mechanically replacing, because two are
not literally "is direct":

- `/learn` (`commands.go:1488`) hard-fails for `openai` because `/learn` is an
  ilm-proxy-only feature. `IsDirectKind` preserves the failure for `google`,
  which is correct — but the error text must be updated to name the current
  kind generically instead of saying "kind openai".
- `repostate.go:300` restores a saved backend only for `ilm-proxy`; a direct
  kind must not restore. `IsDirectKind` negation gives the right answer.

`Client.Stream`'s `proxyShape := c.Kind == "" || c.Kind == KindIlmProxy`
(`internal/proxy/client.go:1197`) already classifies `google` as non-proxy
without change; `calibrationKeyFor` (`internal/proxy/client.go:1992`) checks
`Kind == KindOpenAI` for the `ConfiguredModel` identity and **must** be
extended to `google` (Section 4). The proxy-local rule stays one line in
`config.IsDirectKind`; the agent uses it everywhere above.

### 2.6 Credentials — `x-goog-api-key`, never `?key=`

Gemini REST authenticates with the `x-goog-api-key: <key>` header.

**Hard rule: never put the key in the URL query string (`?key=...`).** Query
strings leak into HTTP access logs, error messages, and proxies. The transport
must only ever set the header. There is no legitimate exception in v1 (the
`alt=sse` query parameter is the only query string on the wire).

Existing schema reuse, unchanged:

- `api_key_env` (e.g. `"GEMINI_API_KEY"` or `"GOOGLE_API_KEY"`) and
  `auth_header` on `EndpointConfig` (`internal/config/config.go:42-51`), plus
  the legacy global `api_key`.

Extraction rule (the subtle part). `AuthHeaderFor`
(`internal/config/config.go:2967`) and `ownCredentialHeader` (:3040) prepend
`"Bearer "` to `api_key_env` / global `api_key` values
(`"Bearer " + v`). That shape is correct for OpenAI-compatible servers and
wrong for Google. Therefore:

- `AuthHeaderFor` / `EndpointCredentialHeader` **do not change** (changing
  them would alter OpenAI behavior — golden no-op).
- The Google transport extracts the raw key from `Client.AuthHeader` at
  request-build time via a new helper, e.g.
  `proxy.GoogleAPIKey(authHeader string) string`: strip one leading
  `"Bearer "` (case-sensitive, exactly one) and return the remainder; empty
  in → empty out. `x-goog-api-key` is set from that; `Authorization` is **never** sent to
  a `kind: "google"` endpoint.
- **Fail closed on non-Bearer `auth_header` on `kind: "google"` endpoints.**
  The helper returns an error (or empty-with-error) when the value, after
  stripping one leading `"Bearer "`, still contains whitespace or a scheme
  prefix such as `Basic ...` or `ApiKey ...`. The transport must fail closed
  (request-build error, zero bytes sent) instead of silently passing the
  value through as `x-goog-api-key`. Rationale: a misconfigured `auth_header`
  (wrong scheme, pasted `ApiKey ...` string, embedded spaces) would otherwise
  silently become a "Google key" and surface as an opaque 401/403 from
  Google while leaking a non-key credential to the wire. The legitimate
  "pasted key stored as `auth_header`" init flow (Section 2.8) always writes
  the `"Bearer "` form, so fail-closed does not break it: `GoogleAPIKey`
  accepts `"Bearer <key>"` (stripping the prefix) and a bare key with no
  whitespace/scheme; it rejects anything else.
- Helpers that issue GETs outside the transport (`fetchContextLimitGoogle`,
  `fetchGoogleModelList`, init model listing) set `x-goog-api-key` from the
  same helper instead of `Authorization` (Section 4). The current GET helpers
  set `Authorization` unconditionally (`internal/agent/ctxlimit.go:309`,
  `internal/agent/backends.go:50,144`) — they need the header-name awareness,
  which the extraction helper provides centrally.
- **Global `api_key` leakage**: the existing rule — `AuthHeaderFor` falls back
  to global `api_key` for the *active* endpoint, while
  `EndpointCredentialHeader` (own credential only) is used for non-main
  endpoints (`internal/agent/subagent.go:1118-1121`,
  `internal/agent/prune.go:2525`) — applies unchanged to `google` endpoints.
  The extraction helper changes the *header*, never the *source selection*.

### 2.7 `google_api_key_env` + `ResolveGoogleCredential()`

Mirror the OpenRouter resolver exactly
(`internal/config/config.go:712` `OpenRouterAPIKeyEnv`;
`ResolveOpenRouterCredential` at :3077):

- New `Config.GoogleAPIKeyEnv string \`json:"google_api_key_env,omitempty"\``
  next to `OpenRouterAPIKeyEnv`, default `"GEMINI_API_KEY"` (set in
  `DefaultConfig`, same place the OpenRouter default is set).
- New `ResolveGoogleCredential()` mirroring `ResolveOpenRouterCredential`'s
  order, but keyed on **kind**, not host (a Google endpoint may point at a
  mock/proxy `base_url`, so host-based detection would miss it):
  1. Active endpoint, if `kind == "google"`: use `AuthHeaderFor(active)`.
     No credential → fail closed, no fallback to other endpoints or env.
  2. Otherwise the first `kind == "google"` endpoint, sorted by name, with
     its *own* credential (`auth_header` or `api_key_env` via
     `ownCredentialHeader`; never the global `api_key`). Google endpoints
     exist and none has a credential → fail closed naming them, no env
     fallback.
  3. Otherwise the env var named by `GoogleAPIKeyEnv`, only when no Google
     endpoint exists.
- Return a `GoogleCredential` struct mirroring `OpenRouterCredential`
  (`AuthHeader`, `Source`, `EndpointName`, `EnvVar`, `SourceLabel()`), with
  the same "never format the secret" rule. **Additionally return the resolved
  endpoint's `BaseURL`** (empty → default
  `https://generativelanguage.googleapis.com`, same default as Section 2.2).
  Counsel's `callGoogle` (Section 5.3) must send the key to *that* endpoint's
  origin and **never** send a custom proxy's credential to
  `generativelanguage.googleapis.com` (or vice versa). This pairing is the
  custom-`base_url` origin rule: credential and base URL travel together.
  Tests must pin: a Google endpoint with `base_url: https://proxy.example`
  resolves a credential whose `BaseURL` is `https://proxy.example`, and
  `callGoogle` builds its URL from that `BaseURL`, never the hardcoded
  Google host.
- Counsel strips `"Bearer "` via `GoogleAPIKey` when building the header
  (Section 5), and stores the resolved `AuthHeader` under `apiKeys["google"]`
  (Section 5.2) — not a pre-stripped key.
- `SourceLabel()` must name the chosen endpoint in tests: assert the label
  contains the endpoint name (and, for the env fallback, the env var name)
  so a future refactor cannot silently change which endpoint a credential
  is attributed to.
- Name-collision warning: `google_api_key` (without `_env`) is a *removed*
  legacy key (removed in 0.8.3; load-time notice at
  `internal/config/config.go:2189-2203`, `googleRemovedNoticeOnce`). The new
  key is `google_api_key_env` — a distinct JSON name, so no collision — but
  the reviewer must verify the removed-key probe does not swallow or
  mis-notice configs using the new key, and docs must distinguish them
  ("the old `google_api_key` was removed; `google_api_key_env` names an env
  var").

### 2.8 `wakil init --provider google` (`internal/initcmd/`)

- `ProviderGoogle = "google"` next to `ProviderOpenRouter` /
  `ProviderOpenAI` (`internal/initcmd/init.go:29-32`); `--provider` help text,
  interactive provider menu (`init.go:222-228`), and the unknown-provider
  error (`init.go:252`) gain the third option.
- Default base URL `https://generativelanguage.googleapis.com`; default key
  env `GEMINI_API_KEY`. `credentials()` (`init.go:327`) presets the env-name
  default by provider the way it presets `OPENROUTER_API_KEY` at :359-361.
- **Setup-time ZDR/region warning:** `wakil init --provider google` warns at
  setup time if `zdr: on` or `region != off` is active in the config being
  written/read, naming the refusal that Google AI Studio endpoints will hit
  under the data-policy rule (Section 2.10). The warning is a setup-time UX
  guard only; the runtime policy refusal remains authoritative.
- Model listing via `GET /v1beta/models?pageSize=1000` with `x-goog-api-key`,
  following `nextPageToken` with a small page cap (AI Studio lists >50
  models, so the default page size truncates; Section 4.1). The
  `orregistry.ListModels` call at `init.go:410` is OpenRouter-specific and
  must be branched, not reused. Strip `models/`, keep only models whose
  `supportedGenerationMethods` includes `generateContent`.
- Trivial tool-call test via the native Gemini transport: `testCall`
  (`internal/initcmd/testcall.go:55`) currently POSTs an OpenAI body to
  `baseURL + "/v1/chat/completions"` through `proxy.Exec` with an
  `Authorization` header. The Google branch builds a Gemini body
  (`contents` + `tools` + `generationConfig`), calls `Exec` with the Gemini
  URL, `x-goog-api-key`, and the Google wire kind (Section 3.9), and asserts
  a `functionCall` came back. `mapTestFailure` (`testcall.go:16`) is
  OpenRouter-flavored (privacy-policy text, "free models" hint) — the Google
  branch needs its own failure mapping (401/403 key rejected, 404 model not
  found, 429 rate limited) without reusing OpenRouter wording.
- `plan` (`internal/initcmd/write.go:40`) and `fileEndpoint` (`write.go:14`)
  gain the endpoint kind: `renderConfig` hard-codes `Kind: "openai"`
  (`write.go:53`) and must write `"google"` for this provider. Pasted-key
  flow writes `AuthHeader: "Bearer " + key` (`init.go:390`); for Google that
  round-trips through the Section 2.6 stripping helper, and the fail-closed
  rule (Section 2.6) accepts exactly this form (bare key or `"Bearer <key>"`
  with no whitespace/scheme after stripping). For Google, the `env` mode is
  the preset default; pasted keys still write the Bearer form (documented),
  so the file format needs no Google-specific branch. This is consistent
  with Section 2.6: only non-Bearer values containing whitespace/scheme are
  rejected.

### 2.9 `wakil config show` (`cmd/wakil/configshow.go`)

`buildShowRows` (`cmd/wakil/configshow.go:52`) redacts secrets via
`redactSecret` (:24): `endpoint.auth_header` and `api_key` print only
"set (N chars)"; `endpoint.api_key_env` prints the *name* plus set/not-set.
Google adds **no new secret field** (it reuses `api_key_env`/`auth_header`/
`api_key`), so nothing new can leak — but add a
`google_api_key_env` row following the `endpoint.api_key_env` pattern (var
name + set/not-set, never the value) and a test pinning that no row ever
contains key material. Verify against the existing test suite for
`config show`.

### 2.10 Data policy (`internal/proxy/policy.go`) — fail closed, no code change

`classifyHost` (`internal/proxy/policy.go:79`) buckets hosts as
`hostOpenRouter` (exact three OpenRouter hosts), `hostLocal`
(loopback/RFC1918/link-local/ULA literals + `trusted_local_hosts`), else
`hostOther`. `generativelanguage.googleapis.com` is `hostOther`, and
`ApplyPolicy` (:198) already implements the contract:

- `zdr: on` on `hostOther` → `PolicyError` (refuses send, zero bytes sent).
- `region: eu|us` on `hostOther` → `PolicyError`.
- `zdr: off` + `region: off` → pass through unchanged (byte-identical body).
- `zdr: auto` → pass through with decision `"not enforced (<host>)"`.

So Google inherits Wakil's strict OpenRouter-only ZDR/region contract with
**zero policy-code change** — there is no silent ZDR bypass. Required work:
(a) a test pinning `generativelanguage.googleapis.com` → `hostOther` +
the four behaviors above; (b) an explicit statement in
`docs/configuration.md` ("`zdr: on` / `region: eu|us` are refused on Google AI
Studio endpoints; Google AI Studio offers no Wakil-enforceable ZDR endpoint");
(c) the Google transport must run the policy *before* dispatch (Section 3.9)
so the refusal cannot be bypassed by the new code path. The OpenRouter
regional-host rewrite (`withHost`, `policy.go:283`) must never rewrite a
Google `base_url` — it only fires on `hostOpenRouter`, which Google is not.
For `Exec`/`sendOnce`, `transport.go` must extract the host from
`req.BaseURL` for the data-policy decision (Section 3.9), not from `c.BaseURL`
alone, because counsel's bare client may carry an empty `BaseURL`.

---

## 3. Native Gemini wire protocol & transport

Files: `internal/proxy/google.go` (new), `internal/proxy/client.go`,
`internal/proxy/transport.go`.

### 3.1 File layout and dispatch

- New dedicated `internal/proxy/google.go`, cleanly separated from OpenAI wire
  code. It owns: Gemini request/response types, `[]proxy.Message` →
  `contents` translation, tool-declaration translation, `thinkingConfig` /
  `generationConfig` mapping, SSE parsing, usage mapping, and the Google
  branch of `sendOnce` (Section 3.9).
- Dispatch: `Client.Stream` (`internal/proxy/client.go:1188`) returns early to
  `c.streamGoogle(ctx, messages, tools, sink, reasoningSink)` when
  `c.Kind == KindGoogle`, after the existing `c.SetUsage(UsageStat{})` reset.
  `streamGoogle` reuses the existing helpers rather than reimplementing them:
  `estimatePromptTokens`/`hasImages` (provisional usage), `trimToolResults`
  (byte guard), `applyStreamPolicy` (data policy), `setUsageForRequest`,
  `learnCalibration`, `newIdleReader`, `IsRetryableStatus`/`ParseRetryAfter`
  (retry classification), and the `ErrPreStreamStatus` /
  `ErrTokenLimitPartial` / `ErrTokenLimitEmpty` / `ErrBackendFatal` /
  `ErrBackendStream` taxonomy (`client.go:25-50,114`). Some pre/post step
  duplication with `Stream` is expected; extract a shared helper only if it
  does not touch the OpenAI path's bytes. The golden tests (Section 6, Phase 2)
  guard this.
- `Client.Exec` / `sendOnce` (`internal/proxy/transport.go:115,208`) are the
  counsel/init seam and need a Google branch (Section 3.9). `sendOnce` is a
  method on `*Client`, so `c.Kind` is available — but counsel's production
  client is a bare `&proxy.Client{}` with `Kind == ""`
  (`internal/counsel/oracle.go:26`), so kind dispatch on `c.Kind` alone is
  insufficient. The wire kind must travel with the request (Section 3.9).

### 3.2 Endpoint URLs

With `base = strings.TrimRight(c.BaseURL, "/")` and
`model = googleModelID(effectiveModel)` (Section 2.3), `url.PathEscape` the
stripped model ID before interpolating it into the URL (model IDs must never
break path structure or inject segments; apply the same escaping in
`fetchContextLimitGoogle`, `fetchGoogleModelList`, and the `sendOnce` Google
branch where the caller supplies the model in the URL):

- Streaming: `POST {base}/v1beta/models/{model}:streamGenerateContent?alt=sse`
- Non-streaming (only if ever needed; v1 uses streaming everywhere):
  `POST {base}/v1beta/models/{model}:generateContent`
- Model list: `GET {base}/v1beta/models?pageSize=1000` (follow
  `nextPageToken` with a small page cap; Section 4.1) →
  `{"models":[{"name":"models/gemini-2.5-pro","supportedGenerationMethods":["generateContent",...],...}]}`
- Model metadata: `GET {base}/v1beta/models/{model}` →
  `inputTokenLimit`, `outputTokenLimit`, `supportedGenerationMethods`. This
  gives exact context windows without the OpenRouter registry or `/props`
  (Section 4).

`alt=sse` is the only query parameter ever sent on the generate path. Auth is
header-only (Section 2.6).

### 3.3 Request body shape

```jsonc
{
  "systemInstruction": {"parts": [{"text": "..."}]},        // §3.4
  "contents": [ {"role": "user"|"model", "parts": [ ... ]} ],
  "tools": [{"functionDeclarations": [ ... ]}],             // §3.5
  "toolConfig": {"functionCallingConfig": {"mode": "AUTO"|"NONE"|"ANY"}},
  "generationConfig": {
    "temperature": ..., "topP": ..., "maxOutputTokens": ...,
    "thinkingConfig": {"thinkingBudget": int, "thinkingLevel": "...", "includeThoughts": true}
  }
}
```

`thinkingConfig` lives **inside** `generationConfig`
(`generationConfig.thinkingConfig`) — it is **not** a top-level sibling.
A top-level `thinkingConfig` field is ignored/rejected by the API; this
nesting is verified in Phase 0 (Section 6) and must not regress.

Fields that are unset are omitted (`omitempty`), never sent as zero values —
mirroring the existing "unset omits the field entirely" rule for sampling
fields (`internal/config/config.go:38-41`). No `cwd`, `chat_id`, `metadata`,
`session_id`, `plugins`, or `provider` fields are sent (those are OpenAI/proxy
shapes; Google rejects unknown fields more strictly than OpenRouter).

### 3.4 Message translation (`[]proxy.Message` → Gemini)

`proxy.Message` (`internal/proxy/client.go:160`): `Role`, `Content *string`,
`ToolCalls []ToolCall`, `ToolCallID`, `Name`, `Images []ImagePart`
(`json:"-"`), `Pinned` (`json:"-"`), `Turn`, plus the new
`ThoughtSignature string \`json:"thought_signature,omitempty"\`` for
text/thought-only turns (below).

**System messages → `systemInstruction`.** Collect every `role == "system"`
message, in order, into `systemInstruction.parts` (one text part per message,
or one concatenated part — either; multiple parts preserve order and avoid
re-joining cost). Verified placement in current Wakil: system messages are
*only* ever a leading pinned prefix — `Conv[0]` preamble via
`ensurePreamble` (`internal/agent/app.go:2624`, `buildPreamble` :2354), an
optional second system message inserted at index 1 by
`maybeActivateExtension` (`internal/agent/classifier.go:155`, Turn 0, Pinned)
for `/prompt core`, and the `"[Summary of earlier conversation]"` system
message inserted after the pinned prefix by compaction
(`internal/agent/compact.go:661`). There are **no mid-conversation system
messages** in current code. Rule: hoist *all* system messages into
`systemInstruction` in order regardless of position (defensive), which both
matches the verified placement and is stable for Gemini implicit caching
(stable prefix). The rejected alternative — folding a mid-conversation system
message into a `user` part — would corrupt role alternation and the cache
prefix; do not do it.

**User messages → `role: "user"`.** Text part from `Content` (nil/empty →
omit text part). `Images []ImagePart` (`internal/proxy/image.go:19`:
`DataURL` = `"data:<mime>;base64,..."`, `MIME`, `Path`, `Size`) → one
`inlineData: {"mimeType": img.MIME, "data": <base64 without the data: prefix>}`
part per image. Split `DataURL` at the first comma (or re-encode from the
stored bytes if available — `DataURL` is the only copy on the struct, so
splitting is the mechanism). Text part first, then image parts, matching
`marshalWireMessages` ordering. Malformed `DataURL` (no comma) → request-build
error, not a silent drop.

**Assistant messages → `role: "model"`.** One text part if `Content` is
non-empty, plus one part per `ToolCall`:

```jsonc
{"functionCall": {"id": "<id>", "name": "<name>", "args": { ... }},
 "thoughtSignature": "<opaque string>"}
```

`Function.Arguments` is a JSON string (`client.go:207-210`); Gemini wants
`args` as a JSON **object** — embed it as `json.RawMessage` after validating
it is an object (`argsAreValidObject`, `client.go:1867`). Invalid arguments
in history → request-build error (never send malformed `args`). Normalize
empty `Function.Arguments` (`""`) to `"{}"` before validation so empty-arg
calls replay as an empty object, not a missing/null `args`.

**`thought_signature` preservation (critical for Gemini 2.5/3.x thinking +
function calling).** When a model turn was produced with thinking, Gemini
requires the `thoughtSignature` issued with the `functionCall` to be echoed
back verbatim on replay, or it rejects the request (400).

- Add `ThoughtSignature string \`json:"thought_signature,omitempty"\`` to
  `proxy.ToolCall` (`client.go:201-205`) **and** an opaque
  `ThoughtSignature string \`json:"thought_signature,omitempty"\`` to
  `proxy.Message` for text/thought-only turns (where `ToolCalls` is empty
  but Gemini still issued a signature on the text/thought part). Both fields
  are stripped from OpenAI/ilm-proxy wire bodies via dedicated wire structs
  (below). Session JSON may carry both, so `/resume` preserves signatures
  while OpenAI wire JSON stays byte-identical.
- **Golden no-op invariant:** `marshalWireMessages` for OpenAI/ilm-proxy must
  strip/not serialize `ThoughtSignature` (on both `Message` and `ToolCall`)
  on `openai`/`ilm-proxy` wire bodies. `wireMessage` (`client.go:233-239`)
  reuses `[]ToolCall`, so today it would serialize the new field. Build wire
  tool-calls *without* it (copy and clear, or dedicated wire structs)
  there and in `debugWireMessage`
  (`internal/agent/debug_request.go:35`, which also carries `[]ToolCall` —
  confirm whether the debug dump should show the signature; it contains no
  key material either way, but byte-fidelity matters for the golden tests).
  Audit **all** `json.Marshal` sites of `Message`/`ToolCall` across
  `internal/` in Phase 2 (Section 6) and add a test per site or a shared
  wire-struct helper so no site can accidentally leak the field onto the
  OpenAI wire.
- On Gemini requests, attach `thoughtSignature` verbatim as a sibling field
  of `functionCall` inside the Gemini `Part` object:
  `{"functionCall": {...}, "thoughtSignature": "..."}`. Do not add it to the
  `functionCall` object itself. For text/thought-only turns, emit it on the
  corresponding text/thought `Part` from `Message.ThoughtSignature`.
- On parse (Section 3.7), store the signature on the resulting
  `proxy.ToolCall` (or on `proxy.Message` when the part is text/thought-only
  with no function call). For parallel calls keep the per-call signature; do
  not collapse them onto the first call.
- **Legacy/resumed transcripts and cross-provider `/backend` switches**
  (switching mid-session from OpenAI/Claude to Google where earlier
  `tool_calls` have empty `ThoughtSignature`): decide between (i) omitting
  `thoughtSignature` when empty, or (ii) sending Google's documented
  `skip_thought_signature_validator` sentinel. Omitting is cleaner and is the
  v1 recommendation, but if Gemini 400s on a missing signature for
  thinking-produced calls, the sentinel is the documented escape hatch.
  **Verified in Phase 0 (Section 6, probe b):** test both against a real key
  (single + parallel calls) before finalizing the translator.

**Tool results (`role == "tool"`) → `role: "user"` + `functionResponse`.**
Gemini expects:

```jsonc
{"functionResponse": {"id": toolCallID, "name": funcName, "response": {"output": content}}}
```

- `response` must be a JSON object/Struct, not a bare string:
  `{"output": content}`. Empty/nil content → `{"output": ""}`.
- `name` must match the corresponding `functionCall.name`. Resolution order:
  `msg.Name`, else match `msg.ToolCallID` against prior assistant
  `ToolCalls` and take that call's `Function.Name`. Verified: production
  tool results always set both (`internal/agent/turn_phases.go:738,788`:
  `ToolCallID: tc.ID, Name: tc.Function.Name`), but collapsed/legacy
  transcripts and tests construct `role: "tool"` messages with empty `Name`
  (e.g. `budget_042_test.go:406`), so the lookup is required for robustness.
  Still unresolved after lookup → request-build error, never send a
  nameless `functionResponse`.
- **Adjacent tool-result merging:** Wakil stores one
  `Message{Role: "tool"}` per tool call in a parallel batch, whereas Gemini
  requires alternating `user`/`model` turns. Multiple `functionResponse`
  parts from one parallel batch must merge into a *single* `role: "user"`
  turn, matching the preceding `model` turn's `functionCall` count and order.
- **Tool call IDs:** Gemini `functionCall.id` may be omitted on older
  models. On parse, synthesize deterministic IDs (`call_<turn>_<idx>`) so
  Wakil's `ToolCallID` plumbing (tool dispatch, `finalizeToolResult` in
  `turn_phases.go`) works identically; only echo `id` back on request when
  present or supported. **Never echo a locally synthesized ID back to
  Gemini as if the server issued it:** track whether a `ToolCall.ID` was
  server-issued vs locally synthesized (e.g. a `call_`-style prefix or a
  `SyntheticID` flag) and omit `id` on replay if synthesized. The flag/prefix
  must survive session serialization so `/resume` cannot launder a
  synthesized ID into a "server" ID.

**Empty `parts` guard:** never emit a `contents` entry with an empty
`parts: []` array (Gemini rejects it). After translation and merging, drop
any entry whose `parts` is empty (e.g. an empty user message with no text or
images, or a `model` turn that produced no text and no function calls).

**Consecutive same-role messages:** merge adjacent `user` turns into one
`contents` entry with combined `parts` (Gemini rejects consecutive same-role
turns in some cases — e.g. user prompt + auto-counsel-injected `user`
message, or the `mcpPreloadPair` synthetic `assistant`/`tool` pair at
`internal/agent/modules.go:860` sitting before the first user message).
Applying the same merge to adjacent `model` turns is harmless; apply it
uniformly after translation. Never merge across a `user`/`model` boundary.
The `mcpPreloadPair` leading `model` turn (an assistant turn before any user
turn) must be checked against the live API in Phase 0 (Section 6, probe f):
if Gemini rejects a leading `model` turn, the translator must drop or
reorder it before Phase 2 freezes.

### 3.5 Tool declarations

Map `[]proxy.Tool` (`client.go:213-222`: `Type`, `Function{Name, Description,
Parameters json.RawMessage}`) → `tools: [{functionDeclarations: [...]}]`,
one declaration per tool: `{"name":..., "description":..., "parameters":
<schema>}`.

- **JSON Schema sanitization (key Gemini quirk).** Gemini's OpenAPI-subset
  `parameters` schema historically rejects or behaves strictly on certain
  keywords: `$schema`, `additionalProperties`, `default`, `const`,
  `anyOf`/`oneOf` nuances, `format` values outside its enum, `$ref`/`$defs`
  indirection, etc. The newer `parametersJsonSchema` field accepts full JSON
  Schema. Wakil's built-in tools (`internal/tools`, via
  `wtools.DefaultTools`) and MCP tool schemas are raw JSON Schema, so this
  decides whether every existing tool works or 400s. Plan: (1) audit every
  keyword used by the built-in + MCP schemas; (2) decide `parameters`
  (sanitized copy — strip/convert rejected keywords) vs
  `parametersJsonSchema` (pass verbatim) against the live v1beta API;
  (3) implement a pure, table-tested sanitizer in `google.go` regardless,
  because a custom `base_url` proxy may only accept the subset.
  **Verified in Phase 0 (Section 6, probe c).**
- **Deterministic ordering:** tool declarations and schema sanitization must
  be deterministic (stable tool order as declared, sorted map keys) — no Go
  map-iteration jitter — so the request prefix is byte-stable for implicit
  caching (Sections 1.4, 7).
- `toolConfig.functionCallingConfig.mode`: `ToolChoice` (`*string`,
  `client.go:662`, only sent alongside tools) maps `"auto"` → `AUTO`,
  `"none"` → `NONE`, `"required"` → `ANY`. Unknown values: omit `toolConfig`
  (server default) rather than failing. `toolConfig` omitted entirely when
  no tools are declared.

### 3.6 Generation config & thinking/reasoning mapping

`generationConfig`: `temperature` (`Client.Temperature`), `topP`
(`Client.TopP`), `maxOutputTokens` from `Client.MaxTokens`, defaulting to
32768 when unset — the same direct-kind default as `KindOpenAI`
(`client.go:1267-1271`).

**`maxOutputTokens` includes thinking tokens.** The budget must satisfy
`candidatesTokenCount + thoughtsTokenCount <= maxOutputTokens`. Therefore:

- In `callGoogle` (Section 5.3), when using a numeric thinking budget, apply
  the same `budget + maxTokens` adjustment as `callOpenRouter` (i.e. raise
  `maxOutputTokens` to at least `budget + maxTokens` so thinking cannot
  starve the visible answer). `streamGoogle` must apply the same adjustment
  for the main loop when a numeric budget is in effect.
- Clamp the **default** `maxOutputTokens` (32768) against the model's
  `outputTokenLimit` when known from `GET /v1beta/models/{model}` (Section
  4.1): `maxOutputTokens = min(default, outputTokenLimit)`. **Never clamp an
  explicit user-configured `max_tokens`** — if the user configures an
  over-limit value, Gemini's error is honest; silently changing an explicit
  value would hide a config bug.

`generationConfig.thinkingConfig` maps Wakil's reasoning state. The input
is `Client.Reasoning *ReasoningConfig` (`client.go:402-407`: `Effort`,
`MaxTokens`, `Enabled`, `Exclude`), set from `/thinking` via
`applyReasoningToClientLocked` (`internal/agent/app_state.go:313`, default
effort `medium`, `none`/`off` → nil) and per-role via `roleReasoning`
(`internal/agent/reader.go:409`).

- When reasoning is enabled, set `includeThoughts: true` so thinking chunks
  stream to the `reasoningSink` (TUI) exactly like OpenRouter/Anthropic.
  `Exclude: true` → `includeThoughts: false`.
- **Model-family switch (inside `generationConfig.thinkingConfig`, verified
  in Phase 0).** One small explicit function keyed on the model family —
  not a "start budget-only" proposal:
  - Gemini 2.5 (`gemini-2.5-*`): `thinkingBudget` (numeric, from
    `ReasoningBudgetFor` / `EffortToBudget` at
    `internal/config/config.go:1233,1245`). Notes: `0` disables thinking on
    Flash but may 400 on 2.5 Pro; `-1` means dynamic thinking. Map disabled
    reasoning to omitting `thinkingConfig` (or the Phase-0-verified
    disable form per family) rather than blindly sending `0`.
  - Gemini 3.x / Neon (`gemini-3*` and non-2.5 newer models):
    `thinkingLevel` (`MINIMAL`/`LOW`/`MEDIUM`/`HIGH`) from effort, or
    `thinkingBudget` **only** when explicit `MaxTokens > 0`. **Never send
    both `thinkingBudget` and `thinkingLevel`.** When effort is
    `xhigh`/`max` and clamps to `HIGH`, log the clamp (diag) so users see the
    downgrade.
  - Effort-only with `MaxTokens == 0`: 2.5 → `thinkingBudget` via
    `EffortToBudget`; 3.x/Neon → `thinkingLevel` upper-cased.
  - `MaxTokens > 0`: send `thinkingBudget: MaxTokens` on either family
    (never `thinkingLevel` alongside it).
  The family test is a model-name prefix check (`gemini-2.5-` vs `gemini-3*` /
  non-2.5 newer); Phase 0 (Section 6, probe a) verifies both forms against
  `gemini-2.5-flash`, `gemini-2.5-pro`, and `gemini-3-*`/neon models, and
  the switch stays behind one function so it can be corrected without
  touching the transport.
- `nil` reasoning → omit `thinkingConfig` entirely (model default applies),
  matching the OpenAI "unset omits the field" rule.

### 3.7 SSE stream parsing (`streamGenerateContent?alt=sse`)

Reuse the existing machinery from `Stream` (`client.go:1555-1863`):
`newIdleReader` (with its timer-generation fix), bounded scanner
(`maxSSELineSize`), retry classification (`IsRetryableStatus`,
`ParseRetryAfter` → `c.retryAfter`), and the error taxonomy
(`ErrPreStreamStatus`, `ErrTokenLimitPartial`, `ErrTokenLimitEmpty`,
`ErrBackendFatal`, `ErrBackendStream`). Gemini does **not** emit
`data: [DONE]`: the stream simply ends. **Do NOT treat clean EOF after ≥1
chunk as completion:** require a `finishReason` on completion. Clean EOF
after chunks with no `finishReason` MUST return a retryable
`ErrBackendStream` (truncation) — this is the truncation signal, and the
OpenAI `[DONE]` check at `client.go:1753` must not be copied as an
EOF-acceptance rule. Each SSE `data: {...}` object carries
`candidates[0].content.parts[]`, `candidates[0].finishReason`,
`usageMetadata`, and optional top-level `error` /
`promptFeedback.blockReason`.

- **Non-200 HTTP error bodies:** on `:streamGenerateContent`, a non-200
  response may return a JSON **object** `{"error": ...}` or a JSON **array**
  `[{"error": ...}]`. Parse non-200 bodies *before* entering the SSE scanner
  in both `streamGoogle` and `sendOnce` (Section 3.9): read the body, try
  the object form, fall back to the array form, and classify via
  `IsRetryableStatus` / `ErrBackendFatal` / `ErrPreStreamStatus` exactly as
  the OpenAI pre-stream path does. Never feed a non-200 JSON error body into
  the SSE scanner expecting `data:` lines.
- **Safety-block guard:** explicitly guard `len(candidates) == 0` before
  indexing `candidates[0]`. Safety-blocked prompts return `promptFeedback`
  (with `promptFeedback.blockReason`) and **no** `candidates`; indexing
  `candidates[0]` would panic. Empty `candidates` + non-empty
  `promptFeedback.blockReason` → fatal block error (Section 3.7 finish
  reasons). Empty `candidates` with no block reason and no `finishReason`
  → treat as truncation/malformed (retryable) unless a `finishReason`
  arrived on the turn.

Parts parsing (accumulate in stream order; `ToolCall` assembly is *not*
index-based like OpenAI deltas — each `functionCall` part is complete):

- `part.thought == true` + `part.text != ""` → `reasoningSink(text)`; never
  appended to assistant `Content`. Also record `reasoningChars` for the
  usage fallback, as the OpenAI path does (`client.go:1668-1683`).
- `part.thought == false` (or absent) + `part.text != ""` → `sink(text)` and
  append to `Content`.
- `part.functionCall != nil` → build `ToolCall{ID: fc.ID or synthesized,
  SyntheticID: <true if synthesized>, Type: "function", Function: {Name:
  fc.Name, Arguments: json.Marshal(fc.Args)}, ThoughtSignature:
  part.ThoughtSignature}`; validate `fc.Args` is an object
  (`argsAreValidObject`); `fc.Args` nil → `"{}"`. Empty/missing args
  normalize to `"{}"` (Section 3.4).
- Preserve `part.thoughtSignature` attached to a thought/text part when no
  function call is on that part (store it on the `Message.ThoughtSignature`
  for the turn, or attach to the next function call in the same turn —
  Gemini puts the signature on the first `functionCall` part in parallel
  calls; handle both).

Finish reasons:

- `STOP` → normal completion (this — not EOF — is the completion signal).
- `MAX_TOKENS` → mirror the `finish_reason == "length"` logic
  (`client.go:1765-1772,1816-1861`): empty → `ErrTokenLimitEmpty` (wraps
  `ErrBackendFatal`); partial text/complete tool calls →
  `TokenLimitPartialError` with dropped-call names, integrating with the
  existing token-limit recovery.
- `SAFETY` / `RECITATION` / `MALFORMED_FUNCTION_CALL` /
  `PROHIBITED_CONTENT` / `BLOCKLIST` (and any other non-STOP/non-MAX_TOKENS
  reason) → descriptive error naming the reason (and
  `promptFeedback.blockReason` when present), never a silent empty reply.
  These are request rejections, so `ErrBackendFatal` (non-retryable), not
  retryable stream errors.
- Top-level `error: {code, message, status}` → fatal for 4xx, retryable for
  429/5xx via `IsRetryableStatus`, mirroring `client.go:1524-1543`.
  Malformed JSON chunk → retryable `wrapStreamErr` + `malformedChunks`
  counter, as today (`client.go:1616-1628`).

Integrity check: reuse the final tool-call validation
(name non-empty, object-shaped arguments, `client.go:1842-1850`).

### 3.8 Usage metadata (`usageMetadata`)

Map onto `UsageStat` (`client.go:471-489`) and publish via
`setUsageForRequest` + `learnCalibration` exactly as the OpenAI path does:

- `promptTokenCount` → `InputTok`
- `candidatesTokenCount` → `OutputTok` (text + function-call tokens)
- `thoughtsTokenCount` → `ReasoningTok`. Verified identity:
  `totalTokenCount = promptTokenCount + candidatesTokenCount +
  thoughtsTokenCount`, i.e. `candidatesTokenCount` **excludes** thinking
  tokens. Cost arithmetic (`config.ModelRateCost`,
  `internal/config/config.go:1169`) bills `OutputTok` at the output rate and
  has no separate thinking bucket, so set
  `OutputTok = candidatesTokenCount + thoughtsTokenCount` for billing while
  keeping `ReasoningTok = thoughtsTokenCount` for display. **Verify no
  downstream reader sums `OutputTok + ReasoningTok`** (that would
  double-count thinking tokens now that `OutputTok` already includes them);
  add a test pinning the totals (Section 4.3).
- `cachedContentTokenCount` → `CachedTok` (implicit/explicit cache hits;
  subset of `promptTokenCount`, matching `ModelRateCost`'s cached handling).
  Absent → 0, never negative. Phase 0 (Section 6, probe d) captures the full
  `usageMetadata` golden JSON so these identities are pinned, not assumed.
- `Exact = true` when `usageMetadata` was seen; otherwise the existing
  `ApproxTokens` fallback (request bytes + output chars + reasoning chars).
- No `ProviderCostUSD`: Google AI Studio returns no `usage.cost` (unlike
  OpenRouter). Pricing is Section 4.3.

### 3.9 Debug dumps, policy, and the `Exec`/`sendOnce` branch

- **Debug dumps:** `dumpDebugRequest` (`internal/agent/debug_request.go:51`)
  marshals `[]proxy.Message`/`[]proxy.Tool` — it never sees the wire body or
  headers, so `x-goog-api-key` cannot leak through it. The dump therefore
  documents the *semantic* request, not the Gemini JSON. Acceptable, but
  note the limitation in `docs/configuration.md`; a wire-faithful Gemini
  dump is a follow-up. Panel capture (`internal/counsel/panel_debug.go`,
  same `WAKIL_DEBUG_REQUESTS`) records `SentBody` — for Google that *is* the
  Gemini body (no headers/keys), which is safe.
- **Data policy:** `streamGoogle` runs `applyStreamPolicy` on the Gemini
  body before dispatch (`client.go:899`), so Section 2.10's fail-closed
  behavior applies. The OpenRouter-only body rewrites (ZDR provider fields,
  regional host) never fire for `hostOther` except refusal.
- **`Exec`/`sendOnce` (counsel + init):** `sendOnce`
  (`internal/proxy/transport.go:208`) currently parses OpenAI `streamChunk`s
  and requires `[DONE]`. Add a Google branch selected by a new request field,
  `ChatRequest.WireKind string`, with the explicit contract:
  - `""` → `"openai"` (historical default; existing callers unchanged).
  - `"google"` → Google Gemini parsing.
  - **Any other value → fail-closed error** (request-build error, zero bytes
    sent). Never guess a wire kind from an unrecognized string.
  Set by counsel's `callGoogle` and init's `testCall` (Section 2.8):
  - URL is `req.BaseURL` verbatim (caller supplies the full
    `:streamGenerateContent?alt=sse` URL); headers come from `req.Headers`
    (caller sets `x-goog-api-key`, never `Authorization`).
  - Parse with the same Gemini SSE parser as Section 3.7 into
    `ChatResult{Content, FinishReason, Usage, ToolCalls}` (`transport.go:66`),
    mapping finish reasons (`STOP`→`"stop"`, `MAX_TOKENS`→`"length"`,
    safety reasons → error) so counsel's existing truncation/VOID handling
    (`internal/counsel/oracle.go:908-913`) works unchanged. The Section 3.7
    rules apply here too: require a `finishReason`, guard
    `len(candidates) == 0`, treat clean EOF without `finishReason` as
    retryable truncation, and parse non-200 bodies (object or array form)
    before entering the SSE scanner.
  - No `[DONE]` requirement; non-SSE `application/json` fallback parses the
    single Gemini response object with the same mapping.
  - Policy still runs in `exec` (`transport.go:124`) before `sendOnce`.
    `transport.go` must extract the host from **`req.BaseURL`** for the
    data-policy decision (not only `c.BaseURL`), because counsel's bare
    client may carry an empty `BaseURL` while the request targets a specific
    host (including a custom Google `base_url` proxy; Section 2.7).
  - Test seam: counsel tests inject `ccfg.Transport` pointing at
    `httptest` (`oracle.go:799-801`); the Google branch must keep working
    when the transport's `BaseURL` is the test server (host classifies
    local, policy passes through).

---

## 4. Agent & roles integration

Files: `internal/agent/`.

### 4.1 `isDirectEndpointKind` + per-file audit

`internal/agent` gains `func isDirectEndpointKind(kind string) bool` wrapping
`config.IsDirectKind` (Section 2.5) and the Section 2.5 inventory is converted
site by site. Per-file notes:

- `internal/agent/backends.go` — `FetchBackendListWithFallback` (:88): skip
  `/v1/ilm/backends` for `google` (no such route; config-list fallback
  applies, same as `openai`). `FetchModelListForEndpoint` (:197): add
  `fetchGoogleModelList` — `GET /v1beta/models?pageSize=1000`, follow
  `nextPageToken` with a small page cap, strip `models/`, keep only
  models listing `generateContent` in `supportedGenerationMethods`;
  best-effort `(nil, false)` on any failure, the existing tolerance contract.
  Auth header is `x-goog-api-key` via `proxy.GoogleAPIKey(cfg.AuthHeader())`
  (fail-closed on non-Bearer values; Section 2.6).
- `internal/agent/ctxlimit.go` — `fetchContextLimitForKind` (:212): add
  `fetchContextLimitGoogle` — `GET /v1beta/models/{model}` →
  `limitsResult{nCtx: inputTokenLimit, contextSource: "model_meta",
  path: "google-models"}`. Also capture `outputTokenLimit` for the
  default-`maxOutputTokens` clamp (Section 3.6). On any failure
  (unreachable, 404, zero limit) the
  existing `resolveContextLimit` fallback to `context_tokens_fallback`
  (`ctxlimit.go:119-134`) applies unchanged. `getJSONWithBackend` (:290) sets
  `Authorization` unconditionally (:309) — the Google branch needs its own
  GET helper that sets `x-goog-api-key` (or a header-name parameter).
- `internal/agent/commands.go` — `/backend` (:857: endpoint-switch branch for
  direct kinds), `/model` (:1061), `/mode status` (:328 — cost/policy lines
  are kind-agnostic; verify no OpenAI-only assumption), `/thinking`
  (:1233: currently documents "only sent for kind=openai" — the setting
  itself is kind-agnostic; the wire map in Section 3.6 is what changes),
  `handleEndpointSwitch` (:87), `ApplyModelOverride` (:190),
  `rolePriceNote` (:253).
- `internal/agent/subagent.go` — `subagentEndpointView` (`:1080`)
  already carries `kind`/`baseURL`/`model`/`configuredModel`/`authHeader`
  and copies them from the live client (inherit) or `NormalizeEndpoint`
  (named). For `google`, child clients get `Kind: view.kind` and
  `ConfiguredModel: view.model` — propagation is structural, no new fields.
  `applyModelOverride` (:991) and `resolveSubagentBackendForEndpoint` (:1175)
  use `IsDirectKind` so a Google subagent never gets an `X-Ilm-Backend`.
- `internal/agent/reader.go` / `internal/agent/writer.go` — role views via
  `resolveRoleEndpointView` (`internal/agent/role_endpoint.go:17`);
  `roleBackendForView` (`reader.go:268`), `writerEndpointSnapshot`
  (`writer.go:648`), `buildWriterChildWithExecutor` (:696), and the
  revise-round update (:518) all key off `view.kind`. Convert to
  `IsDirectKind`; child clients already pass `Kind: view.kind`
  (`reader.go:379`, `writer.go:704`). Role `Reasoning` flows through
  `roleReasoning` → `Client.Reasoning` → Section 3.6, unchanged.
- `internal/agent/prune.go` — `raterClient` (:2506) builds a fresh
  `proxy.Client` from `NormalizeEndpoint`, already passing `Kind: ep.Kind`
  (:2531) and using `EndpointCredentialHeader`/`AuthHeaderFor` per the
  main-target rule. No structural change; the transport dispatch does the
  rest. Verify the rater's one-shot call shape (no tools) translates.
- `internal/agent/side_question.go` — `cloneClientForSideQuestion` (:76)
  copies `Kind`/`ConfiguredModel`/`AuthHeader`/sampling from the live client
  verbatim. No change needed beyond dispatch; streaming text-only turns map
  trivially.
- `internal/agent/repostate.go:300` and `internal/agent/mashura_command.go:240`
  — covered by the Section 2.5 audit.

### 4.2 Client construction

Wherever `proxy.Client` is built, `Kind` and `ConfiguredModel` already flow
from the endpoint (`commands.go:126-133` `handleEndpointSwitch`, wiring
package). The only new requirement: `Kind: "google"` must reach every
construction site (main, subagent, reader, writer, rater, side-question,
counsel, init test call). The golden no-op protects sites that pass `""`
(they keep the historical ilm-proxy shape, `client.go:1197`).

### 4.3 Cost & pricing

- `internal/proxy/cost.go` (`CostTracker`) needs no change: it records
  whatever `UsageStat` the transport publishes (Section 3.8).
- Pricing lookup lives in `internal/agent/app.go`:
  `externalInferenceCost` (:2212) resolves config
  `costs.inference_backends["<backend>/<model>"]` → OpenRouter registry
  (`orregistry.LookupPricing`) → unpriced `"—"`. For direct Google endpoints
  there is no OpenRouter registry entry to hit (`isOpenRouterRoute`,
  :2263, is false) and Google returns no `usage.cost`, so without new work
  every Google call renders `"—"` (unpriced, counted in tokens/calls — the
  safe default, never a fake `$0.00`). Plan:
  1. **Built-in Gemini price table** (USD per 1M input/output, cached-input
     rate) for the `gemini-*` models Wakil ships as defaults, keyed by bare
     model ID, consulted in `externalInferenceCost` and `mashuraCostFor`
     (:2292) when the endpoint kind is `google` or the panel member provider
     is `google`. **Confidence: mark table-priced direct-Google rows as
     modeled (`ConfModeled`), NOT `ConfExact`.** List prices drift, and Pro
     models have tiered >200k input pricing that a flat table cannot
     represent exactly, so claiming `ConfExact` ("real provider usage × real
     provider pricing", `cost.go:42`) would overstate precision. Document the
     table as a best-effort modeled estimate.
  2. **OpenRouter `google/<model>` fallback**: `orregistry.LookupPricing("google/" + model)`
     as a secondary source (same registry the OpenRouter path uses), so
     newly released models price without a code change.
  3. **User overrides** in `cfg.Costs` (`inference_backends` for inference,
     `mashura` for counsel) always win, per the existing precedence.
  4. `ReasoningTok` is folded into `OutputTok` at the transport
     (Section 3.8), so billing cannot double-count or drop thinking tokens;
     `CachedTok` flows as `TokenDetail.CachedTok` into `ModelRateCost`
     (`config.go:1169`), which already handles the subset correctly.
     **Verify no downstream reader sums `OutputTok + ReasoningTok`**
     (double-counting risk now that `OutputTok` includes thinking tokens) and
     pin it with a test.
     `mashuraCostFor` currently drops cache detail when building the
     registry rate (`config.go` call at `app.go:2324` passes empty
     `TokenDetail{}`) — fix that while adding the Google path so cached
     counsel tokens price correctly for every provider. **Scope this fix
     explicitly:** it ships with its own test (cache-detail flows into the
     rate) or as a separate follow-up commit, so the Google pricing change
     cannot silently bundle an unrelated behavior change for existing
     providers.

### 4.4 Session persistence

`ToolCall.ThoughtSignature` and `Message.ThoughtSignature` serialize with
`omitempty` in session JSON (`Session.Conv`, `internal/agent/session.go:30`),
so `/resume` preserves signatures seamlessly and old session files (no field)
load unchanged. The `SyntheticID` marker (Section 3.4) likewise serializes so
synthesized IDs are not laundered on resume. `Images` remains `json:"-"`
(vision turns do not survive `/resume` today — unchanged, out of scope).
Test: save/load round-trip with signatures and synthetic-ID markers set,
plus a legacy-file load test.

### 4.5 `CloneForBaseURL`

`Client.CloneForBaseURL` (`client.go:921`) copies endpoint fields for
re-targeting (used by the transport test seam). It already copies `Kind`;
verify it copies everything `streamGoogle` reads (sampling, reasoning,
`MaxRequestBytes`, `StreamIdleTimeout`) — it does today; add a Google
client to the clone test.

---

## 5. Mashūra counsel integration

Files: `internal/counsel/`, `internal/agent/mashura.go`,
`internal/agent/mcp_manager.go`, `internal/agent/mashura_command.go`.

### 5.1 Member syntax

Support `google:<model>` in `mashura.members` / `mashura_panels` alongside
`openrouter:<model>` and `anthropic:<model>`. `counsel.ParseModelPrefix`
(`internal/counsel/oracle.go:229`) splits `provider:model` and defaults bare
names to `"openrouter"`. Change: normalize provider `"gemini"` → `"google"`
(accepted alias; `google` is canonical in docs/config). `OpenRouterSlug`
(`internal/config/config.go:1456`) is untouched — the `google` case is
handled *before* slug mapping, in `callMember` (Section 5.3), so a
`google:<model>` member can never be routed to OpenRouter by accident.

### 5.2 Credential gating — `mashuraPanelKeys`

Today `mashuraPanelKeys` (`internal/agent/mashura.go:842`) ignores its panel
argument and unconditionally resolves the OpenRouter credential, returning
`{"openrouter": cred.AuthHeader}`. New behavior, inspecting
`panel.Models` via `ParseModelPrefix`:

- Panel has OpenRouter/Anthropic members (or bare members, which default to
  OpenRouter) → require `ResolveOpenRouterCredential()` as today.
- Panel has Google members → additionally require
  `ResolveGoogleCredential()` (Section 2.7); store the resolved `AuthHeader`
  (matching `"openrouter"` — i.e. the `"Bearer ..."` / raw auth-header form,
  **not** a pre-stripped key) under `"google"` in the returned map:
  `apiKeys["google"] = googleCred.AuthHeader`. `callGoogle` strips it via
  `GoogleAPIKey` when building `x-goog-api-key` (Section 5.3).
- A Google-only panel must work with **only** a Google key (no OpenRouter
  key) — this is the point of the change. Conversely an OpenRouter-only
  panel must not suddenly require a Google credential.
- `case "google":` in `callMember` reads `apiKeys["google"]` **directly**
  and **never** falls back to `apiKeys["openrouter"]`. A missing Google key
  is a fail-closed error naming the missing Google credential, not a silent
  reuse of the OpenRouter key against Google's API.
- **Mixed panels fail before any send:** a panel requiring two providers
  (e.g. one `openrouter:` and one `google:` member) only runs if *both*
  required keys resolve. If only 1 of 2 required keys exists, fail before
  any member is sent (no partial panel, no egress to one host while the
  other is uncredentialed).
- `mashuraOffered` / `keyPresentForMashura`
  (`internal/agent/mcp_manager.go:1089,1130`) and
  `mashuraNotOfferedReason` (:1109) gate tool advertisement on a single
  credential check. They must become provider-aware: offered iff (level ≠ off)
  and every provider the *effective members* need has its credential. The
  lazy fallback (`fallbackModel`, `mashura.go:806`: `MashuraFallbackModel` →
  `OracleModel` → OpenRouter default) must also learn a Google signal: if
  only a Google credential resolves, the fallback member is
  `google:<default Gemini model>` instead of failing closed with an
  `anthropic:` member. **Surface the Google fallback member in `/mashura`
  status** so users can see which provider/model the fallback will use.
  **Section 7, Q6.**

### 5.3 `callMember` → `callGoogle`

`callMember` (`internal/counsel/oracle.go:535`) currently maps
`anthropic`/`openrouter` through `OpenRouterSlug` and fails closed on
anything else. Add `case "google":` dispatching to
`callGoogle(ctx, model, key, question, briefing, appendix, ccfg)` where `key`
is `apiKeys["google"]` read directly (Section 5.2 — never
`apiKeys["openrouter"]`):

- Build Gemini messages from the counsel skeleton: `oracleSystemPrompt` →
  `systemInstruction`, `buildUserMessage(briefing+appendix, question)` →
  single `user` turn (same text as `callOpenRouter`, `oracle.go:562-567`,
  so panel prompts stay byte-comparable across providers).
- Reasoning: same `ReasoningSpec` resolution as `callOpenRouter`
  (:569-590), mapped through the Section 3.6 `thinkingConfig` logic
  (shared helper in `google.go`, not a copy). **Apply the same
  `budget + maxTokens` adjustment as `callOpenRouter` when using a numeric
  budget** (Section 3.6): raise `maxOutputTokens` to at least
  `budget + maxTokens` so thinking tokens (which count against
  `maxOutputTokens`) cannot starve the visible answer.
- Send via `proxy.Client.Exec` with the Section 3.9 Google branch:
  `BaseURL = <origin>/v1beta/models/<model>:streamGenerateContent?alt=sse`
  where `<origin>` is the resolved Google credential's `BaseURL`
  (Section 2.7 — empty → `https://generativelanguage.googleapis.com`, custom
  proxy origin when configured), `url.PathEscape` the model ID
  (Section 3.2), headers `{"x-goog-api-key": key}` (key stripped by
  `GoogleAPIKey`; fail closed on non-Bearer values per Section 2.6),
  `WireKind: "google"`, idle/total timeouts from `ccfg` as today.
- Reuse everything downstream of the transport: panel debug capture
  (`newPanelCapture`, `oracle.go:816`), per-part splitting, VOID detection,
  debate mode (round 2 appends critique material — plain text, transport-
  agnostic), budget guard, and `ProviderHTTPError` mapping. Server-side
  tools (`ccfg.ServerTools`, OpenRouter `openrouter:web_search` etc.) are
  OpenRouter-only: for Google members, either ignore them or map
  `web_search` → Gemini `googleSearch` tool config. v1: ignore them — and
  **note in the panel result header (not only `diag.Printf`) that server
  tools were skipped for Google members**, so users reviewing panel results
  see the skip even with debug logging off. Never silently claim search ran.
  **Resolved in Mashūra Round 1; see Section 7.**
- `transportClient` (`oracle.go:26`) is a bare `&proxy.Client{}` — the
  `WireKind` request field (Section 3.9) is what selects Google parsing, so
  no client mutation is needed. The `ccfg.Transport` test seam
  (`oracle.go:799-801`) keeps working.

### 5.4 Context limits & cost recording

- `ModelLimits` (`internal/counsel/review.go:54`, threaded via
  `mashuraModelLimits`, `mashura.go:630` from `mashura_models` overrides):
  for Google members, default `ContextTokens` from the same source as
  `fetchContextLimitGoogle` (`inputTokenLimit`), then OpenRouter registry
  `google/<model>`, then `mashura_models` overrides (which always win).
  Review-part splitting (`review.go:560`, keyed by prefixed then bare model)
  is provider-agnostic once the limit resolves.
- `recordMashuraResults` (`mashura.go:616`) already records
  `r.Usage` (including `CachedTokens`/`ReasoningTokens`) via
  `RecordOracleCostFor` for every member regardless of provider — no change
  beyond the pricing precedence in Section 4.3 (`mashuraCostFor` must learn
  the Google table/override paths).

### 5.5 Per-host egress consent (security boundary)

`mashuraEgressHost = "openrouter"` (`mashura.go:266`) is the single consent
key: `mashuraEgressAllowed` (:278), `mashuraEgressConsent` (:290), and
`mashuraEgressBlockedMessage` (:317) all hard-code it, as does the workflow
engine's copy (`internal/agent/workflow_engine.go:237`). Consent is granted
per host via `grantBackendConsent`/`hasBackendConsent`.

Required change: consent is checked **per actual target host of the panel**.
Compute the panel's egress hosts from its members
(`openrouter`/`anthropic` → `"openrouter"`; `google` → `"google"`), and:

- `mashuraEgressConsent` prompts (and records) for each unconsented host the
  panel will actually contact. A panel mixing OpenRouter and Google members
  needs both consents; consenting to OpenRouter must never silently
  authorize egress to Google AI Studio, or vice versa.
- `mashuraEgressBlockedMessage` names the specific unconsented host(s).
- **Mixed panels abort cleanly:** if consent is granted for host A and
  declined for host B, abort the whole panel cleanly (no partial run, no
  egress to the consented host as a consolation). If only 1 of 2 required
  keys exists, fail before any send (Section 5.2).
- **Subagent exemption is per host, not blanket.** Parent consent for
  `"openrouter"` does **NOT** authorize a subagent to send to `"google"`.
  Do not keep the unconditional `if a.IsSubagent { return true }` for
  foreign hosts. Instead, subagents check the **per-host consent inherited
  from the parent's `consentedBackends` snapshot** for the specific target
  host: a subagent may send to host H only if H is in the inherited
  consented set (or the subagent itself holds consent for H). A subagent
  panel touching a host the parent never consented to must go through the
  normal consent prompt/block path for that host.
- The main loop's external-backend consent is separate and unchanged;
  Google *endpoint* traffic (non-counsel) follows the existing main-loop
  egress gate, not this one.

Tests must pin: OpenRouter consent does not unblock a Google member; a
Google-only panel prompts for `"google"` only; a subagent with parent
OpenRouter-only consent is blocked from a Google member; a mixed panel with
one host declined aborts entirely.

---

## 6. Phased implementation plan

Each phase is independently shippable, keeps `go build ./...`,
`go test ./...`, `go vet ./...`, `gofmt -l .`, `golangci-lint run`, and the
coverage floors (`scripts/check_coverage.sh`) green, and preserves the
golden no-op.

### Phase 0 — Live-API verification spike (pre-code gate)

A small, non-committed `curl`/probe checklist run against real Google AI
Studio models with a real key (`gemini-2.5-flash`, `gemini-2.5-pro`,
`gemini-3-*` / neon). Results (request/response pair per probe) are recorded
in the PR description; probes are **not** committed as tests. No Phase 1+
code is written until every probe that gates a design decision below is
answered:

- **(a) `thinkingConfig` nesting + family mapping:** confirm
  `generationConfig.thinkingConfig` nesting is required (top-level sibling
  is ignored/rejected); confirm 2.5 `thinkingBudget` vs 3.x `thinkingLevel`
  behavior, including `thinkingBudget: 0` on Flash vs 2.5 Pro, `-1` dynamic,
  `thinkingLevel` clamping of `xhigh`/`max`, and that both fields together
  are rejected on 3.x. Record which disable form each family accepts.
- **(b) `ThoughtSignature` replay:** omit-vs-`skip_thought_signature_validator`
  on foreign history replay (history produced without signatures, e.g. by a
  non-Google provider), for both single and parallel `functionCall`s. Record
  whether omission 400s and whether the sentinel is required or forbidden.
- **(c) Tool schemas:** `parametersJsonSchema` vs sanitized `parameters`
  with Wakil's `wtools.DefaultTools` plus an MCP schema fixture — send the
  real built-in + MCP schemas verbatim and sanitized, record which keywords
  (`$schema`, `additionalProperties`, `default`, `const`, `anyOf`/`oneOf`,
  `$ref`/`$defs`, `format`) each form accepts.
- **(d) `usageMetadata` golden JSON:** capture the full `usageMetadata`
  object for a thinking + tool-call turn; pin `candidatesTokenCount`,
  `thoughtsTokenCount`, and `cachedContentTokenCount` identities
  (`candidates` excludes thinking; `cached` is a subset of `prompt`).
- **(e) Model list & limits:** `GET /v1beta/models?pageSize=1000` (confirm
  >50 models and whether `nextPageToken` is needed) and
  `GET /v1beta/models/{model}` for `outputTokenLimit` (for the default
  `maxOutputTokens` clamp, Section 3.6).
- **(f) Leading `model` turn:** confirm acceptance of a leading `model`
  turn as produced by `mcpPreloadPair` (synthetic assistant/tool pair before
  the first user message).

### Phase 1 — Config, credential resolution, `isDirectKind`, policy boundaries

**Fail-closed gate:** Phase 1 lands `kind: "google"` in config/validation
only and **gates `kind: "google"` in `Client.Stream`** with a clear
`"google endpoint transport not yet implemented"` error, so Phase 1 can never
accidentally send an OpenAI body to Google. Every commit stays independently
safe; the gate is removed in Phase 2 when `streamGoogle` lands. (Alternative
considered: combine Phases 1 & 2 into one PR. The gating approach is
recommended so every commit remains independently safe.)

Files: `internal/config/config.go` (`EndpointKindGoogle`,
`IsDirectKind`, `google_api_key_env` + `ResolveGoogleCredential` returning
`BaseURL`, three validation switches), `internal/agent/commands.go`,
`internal/agent/backends.go`, `internal/agent/ctxlimit.go`,
`internal/proxy/policy.go` (tests only), `internal/proxy/client.go`
(`Client.Stream` Google gate), `cmd/wakil/configshow.go`
(`google_api_key_env` row).

- `EndpointKindGoogle` / `proxy.KindGoogle`; `base_url` defaulting
  (Section 2.2) identical in `resolveEndpoint`, `NormalizeEndpoint`,
  `handleEndpointSwitch`.
- `IsDirectKind` + the Section 2.5 site conversions (mechanical, reviewed
  per-site).
- `GoogleAPIKey` extraction helper with fail-closed non-Bearer rejection
  (Section 2.6) — lands here so Phases 2–4 share it.
- **Acceptance check:** re-run `grep -rn "EndpointKindOpenAI\|KindOpenAI" internal/`
  and confirm every remaining hit is either converted to `IsDirectKind` or
  explicitly justified (e.g. a site that genuinely means OpenAI-only).
- Tests: table-driven validation tests for all three switches
  (google without model → error; google without base_url → default;
  explicit base_url preserved; `models/` model accepted); credential
  resolver tests mirroring `openrouter_cred_test.go` (active google endpoint
  fail-closed, sorted fallback, no global `api_key` leak, env fallback only
  when no google endpoint, custom `base_url` origin pairing, `SourceLabel()`
  names the chosen endpoint); policy tests pinning Section 2.10; `Client.Stream`
  gate test (Google kind → the "not yet implemented" error, zero bytes sent).

### Phase 2 — Native Gemini proxy transport & `ThoughtSignature` round-tripping

Files: `internal/proxy/google.go` (new), `internal/proxy/client.go`
(dispatch, `ToolCall.ThoughtSignature` + `Message.ThoughtSignature` fields +
`SyntheticID` marker, `wireMessage` stripping via dedicated wire structs),
`internal/proxy/transport.go` (`WireKind` + Google `sendOnce` branch),
`internal/agent/session.go` (round-trip test), `internal/agent/debug_request.go`
(verify stripping).

- Translation (Section 3.4 — including the empty-`parts` guard,
  `"{}"` empty-args normalization, and synthesized-ID non-echo rule),
  generation/thinking config (3.6 — family switch, `budget + maxTokens`
  adjustment, default `maxOutputTokens` clamp), SSE parsing (3.7 —
  `finishReason`-required completion, `len(candidates) == 0` guard,
  non-200 object/array error parsing in both `streamGoogle` and `sendOnce`),
  usage (3.8), `Exec` branch (3.9 — `WireKind` contract, host extraction from
  `req.BaseURL`).
- **Audit all `json.Marshal` sites of `Message`/`ToolCall` across
  `internal/`** and confirm each one either uses a wire struct that strips
  `ThoughtSignature` (and the synthetic-ID marker) or is provably not an
  OpenAI wire body (session JSON, debug dumps). Add a test per site or a
  shared helper.
- **Golden OpenAI no-op test**: a `ThoughtSignature`-carrying transcript
  marshaled through `marshalWireMessages` must be byte-identical to the
  pre-change encoding; all existing `endpoint_shape_test.go` golden tests
  pass unmodified.
- Full `httptest` suite: SSE text streaming, thought→reasoning routing,
  single + parallel function calls with signatures, tool-result merging +
  name lookup, consecutive-role merging, image `inlineData`, finish reasons
  (`STOP`, `MAX_TOKENS` partial/empty, safety reasons, EOF-without-finishReason
  truncation), usage mapping
  (incl. the `candidates+thoughts` billing identity and no double-counting),
  error taxonomy
  (fatal vs retryable, incl. non-200 object/array bodies), `models/`
  stripping, `url.PathEscape` on the model ID, `x-goog-api-key` present /
  `Authorization` absent / no `?key=` in the asserted URL.

### Phase 3 — Agent roles/subagents/init wiring & pricing

Files: `internal/agent/backends.go` (`fetchGoogleModelList` with
`?pageSize=1000` + `nextPageToken` cap), `internal/agent/ctxlimit.go`
(`fetchContextLimitGoogle` + `outputTokenLimit` capture),
`internal/agent/reader.go`, `writer.go`, `subagent.go`, `prune.go`,
`side_question.go` (wiring verification), `internal/initcmd/init.go`
(ZDR/region setup warning, `?pageSize=1000` listing), `testcall.go`, `write.go`,
`internal/agent/app.go` (pricing precedence, `ConfModeled` rows, scoped
`mashuraCostFor` `CachedTok` fix + its own test),
Gemini price table.

- Wiring tests: role/subagent/rater/side-question clients against an
  `httptest` Gemini server (kind/model/auth propagation); context-limit and
  model-list fetches (pagination, `outputTokenLimit` clamp of the default
  only); `wakil init --provider google` non-interactive run
  writing `kind: "google"` config + successful test call + ZDR/region warning
  path.
- Pricing tests: table price as `ConfModeled`, registry fallback, user
  override wins, unpriced fallback still `"—"`, cached/reasoning token math,
  no `OutputTok + ReasoningTok` double-count in any reader, and the scoped
  `mashuraCostFor` `CachedTok` test (or the separate follow-up).

### Phase 4 — Mashūra `google:` provider + per-host egress consent + docs

Files: `internal/counsel/oracle.go` (`callGoogle`, `ParseModelPrefix`
alias), `internal/agent/mashura.go` (panel keys with `apiKeys["google"]` as
resolved `AuthHeader`, egress hosts, `fallbackModel` + `/mashura` status
surfacing), `internal/agent/mcp_manager.go` (offered predicate),
`internal/agent/workflow_engine.go` (egress message),
`docs/configuration.md`, `config.example.json`, `README.md`.

- Counsel tests: `google:` member end-to-end against `httptest` (usage,
  VOID path, debate round 2), Google-only panel with only a Google key,
  mixed panel requiring both keys (fail before any send on 1-of-2 keys),
  `gemini:` alias normalization, `case "google":` never falling back to
  `apiKeys["openrouter"]`, server-tools-skip note in the panel result header,
  custom-`base_url` origin rule (key sent to the credential's `BaseURL`
  origin, never the hardcoded Google host), `budget + maxTokens` adjustment in
  `callGoogle`.
- Consent tests: per-host isolation (Section 5.5) — OpenRouter consent does
  not unblock Google, mixed-panel decline aborts the whole panel, subagent
  per-host inheritance (parent OpenRouter consent does not authorize a
  subagent's Google send), Google-only panel prompts for `"google"` only.
- Docs: endpoint kind table + Google example config, `google_api_key_env`,
  ZDR/region refusal statement (Section 2.10), Mashūra member syntax,
  `wakil init --provider google` (incl. ZDR/region setup warning),
  debug-dump limitation (Section 3.9).
  `scripts/check_config_docs.sh` must pass (every `config.example.json` key
  documented).

---

## 7. Resolved review verdicts & remaining live-probe items (Mashūra Round 1)

This section is the decision record. The verdicts below are **resolved** by
Mashūra Round 1 (`meta/muse-wonder` + `google/gemini-4-neon`) and folded into
Sections 1–6; the only items left open are the live-API probes in Phase 0,
which no amount of review can answer without a real key.

### Resolved verdicts

1. **`ToolCall.ThoughtSignature` storage & cross-provider `/backend`
   switching.** Storage settled as the dual-field design in Section 3.4:
   `ThoughtSignature string \`json:"thought_signature,omitempty"\`` on
   `proxy.ToolCall` **and** the same field on `proxy.Message` for
   text/thought-only turns; both stripped from OpenAI/ilm-proxy wire bodies
   via dedicated wire structs (golden no-op). The omit-vs-
   `skip_thought_signature_validator` choice is **not** a review decision —
   it is Phase 0 probe (b) (single + parallel, foreign history replay).
2. **`thinkingConfig` across Gemini 2.5 (`thinkingBudget`) vs 3.x/Neon
   (`thinkingLevel`).** Resolved: small explicit model-family switch inside
   `generationConfig.thinkingConfig` (Section 3.6) — 2.5 → `thinkingBudget`
   (`0` disables on Flash / may 400 on 2.5 Pro, `-1` dynamic); 3.x/Neon →
   `thinkingLevel` (`MINIMAL`/`LOW`/`MEDIUM`/`HIGH`, `xhigh`/`max` clamp to
   `HIGH` with a log line), or `thinkingBudget` only when explicit
   `MaxTokens > 0` (never both). The "start budget-only" proposal is
   rejected. Family behavior is verified in Phase 0 probe (a).
3. **Tool `parameters` vs `parametersJsonSchema`.** Audit-first decision
   (Sections 3.5, Phase 0 probe (c)) with a deterministic, table-tested
   sanitizer regardless; the live probe decides which form ships.
4. **Billing math.** Resolved: `candidatesTokenCount` excludes
   `thoughtsTokenCount` (Section 3.8) — fold thinking into `OutputTok`
   (`OutputTok = candidatesTokenCount + thoughtsTokenCount`,
   `ReasoningTok = thoughtsTokenCount` for display), `cachedContentTokenCount`
   is a subset of `promptTokenCount`, and no downstream reader may sum
   `OutputTok + ReasoningTok`. Price-table rows are `ConfModeled`, not
   `ConfExact` (list-price drift, tiered >200k Pro pricing). Phase 0 probe
   (d) pins the identities with a golden `usageMetadata` JSON.
5. **Credential extraction & custom `base_url` safety.** Resolved
   **fail-closed** (Sections 2.6–2.8): `GoogleAPIKey` strips one leading
   `"Bearer "` and rejects anything still containing whitespace/scheme
   (`Basic ...`, `ApiKey ...`) instead of passing it through as
   `x-goog-api-key`. `ResolveGoogleCredential()` returns the resolved
   endpoint's `BaseURL` (empty → the Google default) so `callGoogle` sends
   the key to that origin and never leaks a custom proxy's credential to
   `generativelanguage.googleapis.com`. `SourceLabel()` names the chosen
   endpoint (pinned in tests). `google_api_key_env` is distinct from the
   removed legacy `google_api_key`.
6. **Mashūra availability gating with only a Google key.** Resolved as the
   provider-aware design in Sections 5.2/5.5: `mashuraPanelKeys` stores the
   resolved `AuthHeader` under `apiKeys["google"]`, `case "google":` reads
   it directly and never falls back to `apiKeys["openrouter"]`, mixed panels
   fail before any send on 1-of-2 keys, the Google fallback member is
   surfaced in `/mashura` status, and per-host egress consent ships in the
   same phase — with per-host subagent inheritance (parent OpenRouter
   consent does **not** authorize a subagent's Google send) and whole-panel
   abort on a single-host decline.
7. **Context caching.** Downgraded (Sections 1.4, 3.5): the prefix is
   append-mostly and cache hits are opportunistic. Deterministic tool
   declaration ordering + deterministic schema sanitization (no Go
   map-iteration jitter) are required. Whether `cachedContentTokenCount`
   actually appears for typical Wakil traffic is a Phase 0 observation
   (probe (d)); if implicit caching never fires, the cached-rate pricing is
   moot but harmless.
8. **SSE completion & safety blocks (added in review).** Clean EOF is **not**
   completion: require a `finishReason`; EOF without one is retryable
   `ErrBackendStream` truncation. Guard `len(candidates) == 0` before
   indexing; empty candidates + `promptFeedback.blockReason` is a fatal
   block error. Non-200 bodies (object or array `{"error": ...}` form) are
   parsed before the SSE scanner in both `streamGoogle` and `sendOnce`
   (Section 3.7).
9. **Server tools on Google counsel members (added in review).** Skipped
   server tools are noted in the **panel result header**, not only in
   `diag.Printf` (Section 5.3).

### Remaining live-probe items (Phase 0 — the only open questions)

Every item below is a Phase 0 probe (Section 6). A probe's answer may change
a constant or a sanitizer rule; it may not reopen a resolved verdict above
without a new review round.

- (a) `generationConfig.thinkingConfig` nesting; 2.5 `thinkingBudget`
  (incl. `0`/`-1` semantics per model) vs 3.x `thinkingLevel`; both-fields
  rejection.
- (b) `ThoughtSignature` omission vs `skip_thought_signature_validator` on
  foreign history replay (single + parallel).
- (c) `parametersJsonSchema` vs sanitized `parameters` with
  `wtools.DefaultTools` + MCP schema fixture.
- (d) Full `usageMetadata` golden JSON (`candidatesTokenCount` +
  `thoughtsTokenCount` + `cachedContentTokenCount`).
- (e) `GET /v1beta/models?pageSize=1000` pagination (`nextPageToken`) and
  `outputTokenLimit` for the default clamp.
- (f) Leading `model` turn (`mcpPreloadPair`) acceptance.

### Residual risks (no decision needed, but owned)

- **Gemini strictness on unknown fields**: any stray OpenAI-shaped field
  (`cwd`, `metadata`, `chat_id`) in the Google body is a 400. The body
  struct is built fresh in `google.go` for exactly this reason; tests assert
  the exact key set.
- **Role alternation edge cases**: compaction summaries, collapse
  projections, and handoffs all operate on `[]proxy.Message` above the
  transport, so translation sees the same shapes as the OpenAI path; the
  consecutive-role merge (Section 3.4) is the only new normalization.
- **Model-name drift**: Gemini model IDs (`gemini-3-flash-preview`, …) and
  limits change without notice. `inputTokenLimit` from the models API
  (Section 4.1) tracks this automatically; the price table (Section 4.3)
  does not — the registry fallback and user overrides are the mitigation.
- **No `[DONE]` sentinel**: truncation detection relies on required
  `finishReason` + scanner errors. A mid-stream connection reset still
  surfaces as a scanner error (retryable), as today.
