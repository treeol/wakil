# Implementation plan — Generic OAuth 2.0 + PKCE authentication

Status: **REVIEWED (Mashūra Round 1 folded — ready for implementation)**
`meta/muse-wonder` and `google/gemini-4-carbon` reviewed this plan and their findings are folded below.
Codebase grounded as of writing (post-v0.8.32); line numbers are given so every
claim can be checked and will drift — re-verify them at implementation time.
Package and symbol names are exact.

The short version: add an opt-in `auth_mode: "oauth"` per endpoint, next to
today's default API-key auth. A new host-side package `internal/auth` owns the
OAuth 2.0 authorization-code + PKCE flow (RFC 7636), a strict-permission JSON
token store, and a persisting token source that refreshes and saves tokens.
`internal/proxy.Client` grows a per-request `AuthSource` hook so the OpenAI /
ilm-proxy and Google transports can send `Authorization: Bearer <token>`
instead of a static API key — with a **golden no-op** for every existing
`api_key` / `auth_header` config: same wire bytes, same code paths.

---

## 1. Executive summary

### 1.1 Problem

Today every endpoint authenticates with a long-lived static credential:
`auth_header` (verbatim), `api_key_env`, or the legacy global `api_key`
(`Config.AuthHeaderFor`, `internal/config/config.go:2990`). For Google AI
Studio the native transport converts that into `x-goog-api-key`
(`internal/proxy/google_stream.go:87-92`). There is no way to use a
short-lived OAuth 2.0 access token — e.g. a user-owned Google OAuth client
authorizing the `generative-language` scope — and no credential-refresh
machinery at all.

### 1.2 Solution

1. **Config** (`internal/config`): two new optional endpoint fields
   (`auth_mode`, `oauth_profile`) and a top-level `oauth_profiles` map
   describing named OAuth clients (provider, client ID, endpoints, scopes).
   Unset `auth_mode` means `"api_key"` — byte-for-byte today's behaviour.
2. **Auth package** (`internal/auth`, new): PKCE + CSRF generation, the
   loopback authorization-code flow with a manual (headless) fallback, and a
   profile-keyed token store at `auth.json` (strict `0700`/`0600`, atomic
   writes). `PersistingTokenSource` wraps `oauth2.TokenSource`, saves every
   refreshed token before returning it, and is safe under `-race`.
3. **Proxy** (`internal/proxy`): a per-request
   `AuthSource func(ctx) (headerName, headerValue string, err error)` on
   `Client`. When nil, the static `AuthHeader` is used exactly as today.
   When set and it returns `Authorization: Bearer …`, the Google transport
   sends that header and **not** `x-goog-api-key`, and skips its
   missing-API-key guard.
4. **CLI** (`cmd/wakil/auth.go`): `wakil auth login|status|logout`, wired in
   `main.go` beside `doctor`/`init`/`config show` (before any config load of
   the main session). `wakil doctor` gains a non-destructive OAuth check;
   `wakil config show` gains masked OAuth rows.

### 1.3 Goals

- Generic OAuth 2.0 (authorization code + PKCE, S256) for any provider that
  offers loopback-compatible desktop clients; a built-in `google` preset.
- Automatic, persisted refresh: a refreshed token is written to `auth.json`
  before the request it was minted for is dispatched.
- Interactive login that works with a browser **and** headless/remote
  (`--no-browser` paste-a-code fallback).
- Zero behavioural change for existing configs (Section 1.4, invariant I1).

### 1.4 Non-negotiable invariants

| # | Invariant |
|---|---|
| I1 | **Golden no-op.** When `auth_mode` is unset or `"api_key"`, requests are byte-identical to today and `AuthHeaderFor` / `ResolveGoogleCredential` behave exactly as before (they are not modified — see §2.2.5). No new output from `doctor` or `config show` for non-OAuth configs. |
| I2 | **Host-side only.** `auth.json`, tokens, and client secrets exist only in the host process. They are never mounted into docker/hisn sandboxes and never passed to sandbox runners via environment variables (§3). |
| I3 | **Zero secrets in output.** Tokens and client secrets never appear in CLI output, logs, errors, traces, or `config show`. Enforced by construction (redacted `String()`, masked rows) plus `internal/scrub` as backstop (§3.4). |
| I4 | **No silent fallback.** An endpoint with `auth_mode: "oauth"` that cannot resolve a token fails closed with a "run `wakil auth login`" error. It never falls back to `api_key`/`auth_header` — sending the wrong credential type to a provider is worse than failing. |
| I5 | **Strict file permissions.** Token-store directory `0700`, file `0600`, verified on load and enforced on every write (§2.1.3). |
| I6 | **Dependency budget.** Stdlib plus `golang.org/x/oauth2` only. No cgo, no OS keyring, no browser-open library. `x/oauth2` v0.35.0 is already an (indirect) dependency via the MCP SDK (`go.mod:58`); this feature promotes it to a direct dependency — no new module enters the graph. |
| I7 | **Single transport.** Model traffic keeps flowing through `internal/proxy` only (`transport_guard_test.go`). The token-endpoint and loopback traffic in `internal/auth` is the sole, documented exception (§6.3). |
| I8 | **Fail closed on PKCE/CSRF downgrade.** S256 only; a callback whose `state` does not match (constant-time compare) aborts before any code exchange. |

### 1.5 Out of scope (v1)

- Named non-main endpoints (roles, subagents, context-prune rater, Mashūra
  counsel) resolving OAuth credentials — only the **active** endpoint wired
  in `internal/wiring/bootstrap.go` gets an `AuthSource` in v1 (§7).
- Provider-side token revocation on `auth logout` (local delete only; §7).
- Device-code flow, client-credentials flow, OIDC ID-token validation.
- Encrypted-at-rest token storage (keyring) — explicitly excluded by I6;
  `0600` plain JSON is the accepted v1 posture (§3.2).

---

## 2. Architecture & components

Dependency direction (no cycles):

```
internal/config   (structs, path resolution)          <- no imports of auth/proxy
internal/proxy    (AuthSource func type on Client)    <- imports neither
internal/auth     imports internal/config + golang.org/x/oauth2
internal/wiring   imports config + auth + proxy   (constructs the AuthSource)
cmd/wakil         imports config + auth + proxy   (CLI, doctor, config show)
```

`internal/auth` may import `internal/config` (for `OAuthProfileConfig`,
`DefaultAuthPath`); `internal/config` must never import `internal/auth`.
`internal/proxy` defines only the `AuthSource` func type — it does not import
`internal/auth`, so there is no proxy→auth cycle and hand-built test clients
need no OAuth machinery.

### 2.1 Package `internal/auth`

Three files: `store.go`, `pkce.go`, `oauth.go` (plus `*_test.go` each).

#### 2.1.1 `store.go` — `TokenStore`

Profile-keyed JSON store persisted at `config.DefaultAuthPath()`.

```go
// Token is one profile's persisted OAuth token. Field tags are the
// auth.json schema (Section 4.2); the Go field order is the file order.
type Token struct {
    AccessToken  string    `json:"access_token"`
    TokenType    string    `json:"token_type,omitempty"`   // "Bearer"
    RefreshToken string    `json:"refresh_token,omitempty"`
    Expiry       time.Time `json:"expiry"`                 // RFC 3339 on disk
    Provider     string    `json:"provider,omitempty"`     // metadata
    Scopes       []string  `json:"scopes,omitempty"`       // metadata (as granted/configured)
    ClientID     string    `json:"client_id,omitempty"`    // for flags-only refresh
    ClientSecretEnv string `json:"client_secret_env,omitempty"`
    AuthURL      string    `json:"auth_url,omitempty"`
    TokenURL     string    `json:"token_url,omitempty"`
    UpdatedAt    time.Time `json:"updated_at"`             // metadata: last save
}
```

`String()`/`GoString()` return a redacted form (e.g. `auth.Token{provider:"google", expires:…}`) so a stray `%v` can never leak the access or refresh token (I3).

API (signatures are the contract for tests):

```go
type TokenStore struct {
    mu   sync.RWMutex
    path string
    // settable seams for tests
    now      func() time.Time
    lockWait time.Duration // cross-process lock-file acquisition budget
}

func NewTokenStore(path string) *TokenStore
func (s *TokenStore) Load() (map[string]Token, error)          // strict perms, §2.1.3
func (s *TokenStore) Get(profile string) (Token, bool, error)
func (s *TokenStore) Profiles() ([]string, error)              // sorted names
func (s *TokenStore) Save(profile string, tok Token) error     // reload+merge+atomic write, §5
func (s *TokenStore) Delete(profile string) (bool, error)      // removes file when map empties
```

Conversion helpers bridge to the library type, preserving the refresh token
when a refresh response omits a replacement:

```go
func (t Token) OAuth2Token() *oauth2.Token
func tokenFromOAuth2(ot *oauth2.Token, prev Token, provider string, scopes []string, now time.Time) Token
```

#### 2.1.2 `pkce.go` — PKCE and CSRF generation

```go
// NewCodeVerifier returns a 43–128 char RFC 7636 verifier: 64 random bytes
// from crypto/rand, base64url-encoded without padding (86 chars).
func NewCodeVerifier() (string, error)

// CodeChallengeS256 returns base64url(SHA256(verifier)), unpadded.
func CodeChallengeS256(verifier string) string

// NewState returns a CSRF state value: 32 crypto/rand bytes,
// base64url-encoded without padding (43 chars).
func NewState() (string, error)
```

Rules: S256 only (no `plain`); verifier charset is the RFC 7636 unreserved
set via `base64.RawURLEncoding`; randomness failure is a hard error, never a
fallback to a weaker source. Pinned by the RFC 7636 Appendix B test vector
(§6.1).

#### 2.1.3 Filesystem discipline (store writes and loads)

- **Directory** (`filepath.Dir(path)`): created with `MkdirAll(dir, 0o700)`.
  Tightening (`0700`) is restricted to default config dirs; custom `WAKIL_AUTH`
  dirs with `perm&0o077 != 0` error on load instead of auto-chmodding.
- **File**: created via a temp file in the **same directory**
  (`auth.json.tmp-*`, `O_CREATE|O_EXCL`, `0o600`), JSON written, `Sync()`
  (fsync), `Close()`, `Rename` over `auth.json`, then the **directory is
  fsynced** so the rename itself is durable. Temp file removed on any error
  path. A crash therefore leaves either the old or the new complete file —
  never a torn one.
- **Load verification**: `os.Lstat` rejects symlinks; verifies file `0600`
  and dir `0700` (`perm&0o077 == 0`). `Save` uses unverified raw read for
  merge so writes self-heal file mode. Insecure paths return `ErrInsecurePermissions`.
- **Missing file** is not an error: `Get` reports "not found", `Profiles`
  returns empty. Corrupt JSON is an error quoting the path and the JSON
  error only — never the bytes.

#### 2.1.4 `oauth.go` — config, presets, flow, token source

```go
// OAuthConfig is the resolved, runtime form of one OAuth client. It mirrors
// config.OAuthProfileConfig plus the resolved ClientSecret. It is never
// serialized and its secret field is unexported-adjacent by convention:
// no String(), no JSON marshaling of this type.
type OAuthConfig struct {
    Provider     string
    ClientID     string
    ClientSecret string   // resolved from ClientSecretEnv at login/refresh time
    AuthURL      string
    TokenURL     string
    Scopes       []string
    RedirectPort int      // 0 = ephemeral loopback port
}

// Preset returns the built-in provider preset ("google") or ok=false.
func Preset(name string) (OAuthConfig, bool)

// Resolve builds an OAuthConfig for endpoint ep from cfg: profile name =
// ep.OAuthProfile || endpointName || "default"; base = cfg.OAuthProfiles[name];
// empty fields fall back to the provider preset; ClientSecret is read from
// the env var named by ClientSecretEnv (host process only, §3).
func Resolve(cfg config.Config, epName string, ep config.EndpointConfig) (OAuthConfig, string, error)

// LoopbackFlow / ManualFlow run the authorization-code exchange and return
// the granted token. Shared state (verifier, state) lives only in memory
// for the duration of one `auth login` invocation.
func (c OAuthConfig) AuthCodeURL(verifierChallenge, state, redirectURI string) string
func (c OAuthConfig) Exchange(ctx context.Context, code, verifier, redirectURI string) (*oauth2.Token, error)
```

**Built-in `google` preset:**

| Field | Value |
|---|---|
| AuthURL | `https://accounts.google.com/o/oauth2/v2/auth` |
| TokenURL | `https://oauth2.googleapis.com/token` |
| Scopes (default) | `https://www.googleapis.com/auth/generative-language` |
| Extras on authorize URL | `access_type=offline`, `prompt=consent` (required so re-login reliably yields a refresh token) |
| Client type required | Google **Desktop app** OAuth client (loopback redirect with any port) — §7 |

**Loopback callback server.** `net.Listen("tcp", "127.0.0.1:<RedirectPort>")`
— port `0` asks the kernel for a free port, and the actual port is read back
from `Listener.Addr()` and used to build the `redirect_uri`
(`http://127.0.0.1:<port>/callback`, per RFC 8252 §7.3). A single handler is
registered for exactly that path:

- single-shot: handles 1 request, validates `Host` is `127.0.0.1` or `localhost`,
  validates `state` with `subtle.ConstantTimeCompare` (mismatch → HTTP 400, no exchange — I8);
- surfaces provider `error` parameter verbatim and aborts;
- on success, exchanges code for tokens, persists via `TokenStore.Save`,
  and replies with static HTML; server shuts down immediately.
- bounded by context timeout (default 2 minutes) and cancellation.

**Browser opening (stdlib only, I6).** Executed directly via `exec.Command`
(no shell); tries `$BROWSER`, `xdg-open` (Linux), `open` (macOS). `AuthURL` and
`TokenURL` must be `https://` or `http://127.0.0.1` (no argument injection).
Failure to open is non-fatal: authorization URL is printed to stderr.

**Manual fallback (`--no-browser`).** Prints authorization URL, prompts
on stdin. User authorizes; browser redirects to `http://127.0.0.1:<port>/callback?...`
(address bar retains full URL even if remote connection is refused). User pastes
full redirect URL into stdin; wakil validates `state` in constant time (no bare
code allowed, enforcing Invariant I8) and exchanges `code` with verifier.

**`PersistingTokenSource`.** Wraps an `oauth2.TokenSource` (built via
`oauth2.Config.TokenSource(ctx, storedToken)`, which already refreshes when
the stored token is expired):

```go
type PersistingTokenSource struct {
    mu       sync.Mutex
    source   oauth2.TokenSource
    store    *TokenStore
    profile  string
    provider string
    scopes   []string
    last     Token // last token known persisted; change detection baseline
}

func NewPersistingTokenSource(store *TokenStore, profile, provider string,
    scopes []string, src oauth2.TokenSource, initial Token) *PersistingTokenSource

func (s *PersistingTokenSource) Token() (*oauth2.Token, error)
```

`Token()` holds `mu` for the whole call: fetch from the wrapped source
(refresh happens inside, if needed); if access token / expiry / refresh
token changed versus `last`, convert (preserving the previous refresh token
when the provider omitted a replacement), `store.Save(profile, …)`, update
`last`; only then return. **The refreshed token is on disk before the caller
dispatches the request** (§5). A save failure is returned as an error rather
than silently using an unpersisted token (a refresh token rotation would
otherwise be lost). Concurrent callers serialize on `mu` — exactly one
refresh per expiry generation.

**AuthSource adapter.** The proxy-facing closure is built here so `wiring`
stays thin:

```go
// Header returns ("Authorization", "Bearer <access>", nil), refreshing via
// the wrapped source when needed. An expired token with no refresh token is
// a hard error (I4) telling the user to run `wakil auth login`.
func (s *PersistingTokenSource) Header(ctx context.Context) (string, string, error)
```

`NewTokenSourceForEndpoint(cfg, epName, ep)` (in `oauth.go`) composes
`Resolve` + `TokenStore` load + `PersistingTokenSource` and is the single
constructor used by `internal/wiring`.

### 2.2 Package `internal/config`

#### 2.2.1 Endpoint fields (in `EndpointConfig`, `config.go:51`)

```go
// AuthMode selects the endpoint credential: "" | "api_key" (default, today)
// or "oauth" (dynamic Bearer token from the OAuth token store).
AuthMode string `json:"auth_mode,omitempty"`
// OAuthProfile names the oauth_profiles entry used when AuthMode == "oauth".
// Empty = the endpoint's own name, falling back to "default".
OAuthProfile string `json:"oauth_profile,omitempty"`
```

Constants `AuthModeAPIKey = "api_key"` / `AuthModeOAuth = "oauth"` and a
helper `EffectiveAuthMode(ep)` (empty → `"api_key"`) live with the other
endpoint-kind constants near `config.go:29`. Validation follows the existing
endpoint-validation pattern: unknown `auth_mode` values are a load error;
`redirect_port` outside `0–65535` is a load error. Validation of the
*referenced profile's existence* happens at OAuth resolution time (§2.1.4),
not at config load — login must be able to run against a config whose
profile entry is created by the login flow itself (§2.4.1).

#### 2.2.2 Top-level profile block (in `Config`, `config.go:326`)

```go
// OAuthProfiles holds named OAuth client definitions for endpoints with
// auth_mode: "oauth". Keyed by the endpoint's oauth_profile (default:
// endpoint name, else "default").
OAuthProfiles map[string]OAuthProfileConfig `json:"oauth_profiles,omitempty"`
```

```go
// OAuthProfileConfig describes one OAuth client. It contains no secret
// values — the client secret, when the provider requires one, is named via
// ClientSecretEnv and read from the host environment only.
type OAuthProfileConfig struct {
    Provider        string   `json:"provider,omitempty"`          // preset name, e.g. "google"
    ClientID        string   `json:"client_id,omitempty"`
    ClientSecretEnv string   `json:"client_secret_env,omitempty"` // env var NAME, never the value
    AuthURL         string   `json:"auth_url,omitempty"`          // empty = preset
    TokenURL        string   `json:"token_url,omitempty"`         // empty = preset
    Scopes          []string `json:"scopes,omitempty"`            // empty = preset defaults
    RedirectPort    int      `json:"redirect_port,omitempty"`     // 0 = ephemeral loopback port
}
```

New fields carry `omitempty` inside existing structs, so a config without
OAuth keys marshals byte-identically to today (I1); existing test fixtures
and `config.example.json` round-trips are unaffected until the example is
extended (§2.5).

#### 2.2.3 `DefaultAuthPath()`

Mirrors `defaultConfigPath()` (`config.go:2054`) exactly, with `WAKIL_AUTH`
in the `WAKIL_CONFIG` slot and `auth.json` in the `config.json` slot:

```
WAKIL_AUTH  >  $XDG_CONFIG_HOME/wakil/auth.json (absolute XDG only)
            >  ~/.config/wakil/auth.json
```

Implemented as `defaultAuthPath()` + exported `DefaultAuthPath()` beside
their config counterparts. The config-file XDG transition rule
(`resolveXDGConfigPath`, keep-using-legacy notice) does **not** apply: there
is no pre-existing `auth.json` population to protect. Tests mirror
`xdg_config_test.go` order-for-order (§6.1).

#### 2.2.4 What does not change

Nothing in this subsection is edited for v1:

- `AuthHeaderFor` (`config.go:2990`): if `EffectiveAuthMode(ep) == "oauth"`,
  returns `""` immediately — this prevents ambient `*_API_KEY` env vars from
  acting as a silent fallback (preserving Invariant I4). For `"api_key"` mode
  it behaves 100% identically (Invariant I1).
- `ResolveGoogleCredential` (`config.go:3213`), `ResolveOpenRouterCredential`,
  `ownCredentialHeader`/`EndpointCredentialHeader` — untouched. Consequence
  (accepted, §7): a Google endpoint switched to `auth_mode: "oauth"` reports
  "no credential" to Mashūra availability checks until a follow-up teaches
  those resolvers about OAuth. The main loop is unaffected.

### 2.3 Package `internal/proxy`

#### 2.3.1 `AuthSource` on `Client` (`client.go:639`)

```go
// AuthSource, when non-nil, resolves the authorization header per request.
// It returns the header name and full value, e.g. ("Authorization",
// "Bearer <token>"). Refresh (and its persistence) happens inside the
// source before it returns. Nil = static AuthHeader, exactly as today.
type AuthSource func(ctx context.Context) (headerName, headerValue string, err error)
```

One new exported field on `Client`, next to `AuthHeader` (`client.go:643`).
Header resolution is funneled through one helper used by every request-build
site:

```go
func (c *Client) resolveAuth(ctx context.Context) (name, value string, err error) {
    if c.AuthSource != nil {
        return c.AuthSource(ctx)
    }
    return "Authorization", c.AuthHeader, nil
}
```

With `AuthSource == nil` this returns the same pair the code sets today, so
every existing test and wire shape is unchanged (I1). An `AuthSource` error
aborts the request **before dispatch** as a fatal (non-retryable) error
wrapping the source error — retrying with the same broken credential cannot
succeed, and the message must name the remedy (`wakil auth login`). The
error is passed through `internal/scrub` first (§3.4).

#### 2.3.2 OpenAI / ilm-proxy completions (`client.go`)

Two header-setting sites exist today — the main request (`client.go:1533`)
and the ZDR-auto 404 retry (`client.go:1611`). Both are replaced by the
helper: resolve **once** before the first request is built, then
`req.Header.Set(name, value)` when `value != ""` at both sites (the retry
reuses the same resolved pair; it fires milliseconds later on the same
token). This also removes the existing duplication.

#### 2.3.3 Google native transport (`google_stream.go`)

Today: `apiKey, err := GoogleAPIKey(c.AuthHeader)` (`google_stream.go:35`),
a missing-key guard (`:87`), then `x-goog-api-key` (`:90-92`). New flow at
the top of `streamGoogle`:

1. If `c.AuthSource != nil`: call it. On `headerName == "Authorization"`,
   remember the Bearer value, set `Authorization` on the request, **do not
   set `x-goog-api-key`** (even if a static `AuthHeader` is also present —
   the dynamic source wins), and **skip the missing-API-key validation**
   (`:87` guard is bypassed because the credential is the Bearer token).
2. If the source returns any other header name, set that header verbatim
   and likewise skip `x-goog-api-key` (generic-provider case).
3. If `c.AuthSource == nil`: the existing `GoogleAPIKey(c.AuthHeader)` path
   runs byte-identically, including its error and missing-key guard.

A source error aborts before dispatch, same classification as §2.3.1.

#### 2.3.4 Client cloning

`CloneForBaseURL` (`client.go:973` sets `AuthHeader`) and `CloneForAux`
(`client.go:1040`) must also copy `AuthSource` — trivially the same func
value, sharing the one `PersistingTokenSource` (and its mutex) across
clones, which is precisely what makes concurrent main+aux refresh safe
(§5). A clone that drops the source would silently revert to a static (here:
empty) header, so propagation is pinned by test (§6.2).

Automatic refresh needs no proxy-side code: it happens inside
`AuthSource` → `PersistingTokenSource.Token()` → `oauth2` refresh, under
mutex, persisted before return (§2.1.4).

### 2.4 CLI — `cmd/wakil/auth.go` and wiring

#### 2.4.1 `runAuth` and dispatch

```go
// cmd/wakil/auth.go
func runAuth(w, errw io.Writer, argv []string, getenv func(string) string) int
```

Dispatched in `main.go` in the early-subcommand block beside `doctor`
(`main.go:45-53`), before any `LoadConfig` of the main session — login must
work on a machine with no usable endpoint config yet:

```go
if len(os.Args) >= 2 && os.Args[1] == "auth" {
    os.Exit(runAuth(os.Stdout, os.Stderr, os.Args[2:], os.Getenv))
}
```

Exit codes follow existing subcommands: `0` success, `1` runtime failure
(not logged in, profile not found, exchange failed), `2` usage/flag errors.
No arguments or an unknown subcommand prints usage to `errw`, exit `2`.

Subcommands (each a `flag.FlagSet` with `ContinueOnError`, output to `errw`):

- **`auth login --profile <name> [--provider google] [--client-id …]
  [--client-secret-env …] [--scopes a,b] [--redirect-port N] [--no-browser]`**
  Resolution order: explicit flags > `oauth_profiles[<name>]` from the config
  file (if any) > provider preset (§2.1.4). `--profile` defaults to
  `"default"`. Runs the loopback flow (or manual paste with `--no-browser`),
  exchanges the code, persists the token, prints only profile/provider/
  expiry — never the token. There is deliberately **no `--client-secret`
  flag** (would land in shell history and `ps` output); the secret comes
  from the env var named by `--client-secret-env` / profile config.
  Login works with no config file at all when `--provider` + `--client-id`
  are given (flags-only mode), so first-run setup is order-independent.
- **`auth status [--profile <name>]`** — lists profiles (all, or the one
  named; empty profile name = the active endpoint's `oauth_profile` if the
  config loads, else every stored profile). Output per profile: name,
  provider, expiry (absolute + relative, flagged `expired`/`valid`),
  refresh-token present yes/no, scopes, and the `auth.json` path once at the
  top. **Never outputs access or refresh tokens** (I3), and never requires a
  loadable endpoint config — it reads `auth.json` plus, best-effort, the
  config file for the active profile name.
- **`auth logout --profile <name>`** — `--profile` is required (no default:
  deleting the wrong credential must be an explicit act). Removes the
  profile from `auth.json` (via `TokenStore.Delete`); removes the file when
  it becomes empty. Unknown profile → stderr + exit 1. Local delete only —
  no provider revocation call in v1 (§7).

Two test seams, consistent with existing `cmd/wakil` patterns: token/browser
side effects go through package-level variables (`authStdin io.Reader`
defaulting to `os.Stdin` for the manual paste; a browser-opener func), and
the store path comes from `config.DefaultAuthPath()` honouring `WAKIL_AUTH`,
so tests point everything at a temp dir via env.

#### 2.4.2 `wakil doctor` (`cmd/wakil/doctor.go`)

`runDoctor` gains one non-destructive block after the config-load section
(step 2), only when the loaded config's active endpoint has
`auth_mode: "oauth"` — for every other config, doctor output is unchanged
(I1). Checks, in order, each one `[ ok ]`/`[warn]`/`[FAIL]` line in the
existing format:

1. `auth.json` exists at `DefaultAuthPath()` — else `[FAIL]` with the
   `wakil auth login --profile <name>` remedy.
2. Permissions are `0600` (`perm & 0o077 == 0`) — else `[FAIL]` naming
   `chmod 600 <path>`.
3. The endpoint's resolved profile exists in the store — else `[FAIL]`.
4. Expiry state: valid → `[ ok ]`; expired **with** refresh token →
   `[info] … will refresh on next request`; expired without → `[FAIL] …
   run wakil auth login`.

Doctor never refreshes, writes, or chmods (read-only, like its container
probes), never prints token material (it loads via `TokenStore` only to
read names/expiry), and a `[FAIL]` OAuth line makes doctor exit `1` —
consistent with its existing "required thing missing" semantics. The check
is factored as a small helper taking the config + auth path so it is
table-testable without a container runtime (§6.2).

#### 2.4.3 `wakil config show` (`cmd/wakil/configshow.go`)

`buildShowRows` gains rows only when present in the effective config:

- `endpoint.auth_mode`, `endpoint.oauth_profile` (source `file`/`default`
  like the neighbouring endpoint rows);
- per profile present in `oauth_profiles`: `oauth_profiles.<name>.provider`,
  `.client_id` (public identifier — shown verbatim), `.client_secret_env`
  (name + set/not-set in this environment, via the existing
  `redactSecret`-style treatment used for `api_key_env` at
  `configshow.go:125-131`), `.auth_url`, `.token_url`, `.scopes`,
  `.redirect_port`.

There is no secret *value* anywhere in `OAuthProfileConfig` to mask (I3 by
construction); the only sensitive-adjacent datum is the env var name, shown
with its set-ness only. `config show` never opens `auth.json`.

#### 2.4.4 Session wiring (`internal/wiring/bootstrap.go`)

The single construction site is `BuildApp`'s client literal
(`bootstrap.go:122`, `AuthHeader: cfg.AuthHeader()` at `:137`). After the
literal, when `config.EffectiveAuthMode(ep) == "oauth"`:

```go
src, err := auth.NewTokenSourceForEndpoint(cfg, cfg.EndpointName, ep)
if err != nil { /* fatal: cannot build app — I4, no api_key fallback */ }
client.AuthSource = src
client.AuthHeader = ""   // static header must not compete with the source (§2.3.3)
return …error wrapping err with the login remedy…
```

For `"api_key"` endpoints this block never runs and `AuthSource` stays nil
(I1). `NewTokenSourceForEndpoint` failures (profile not configured, not
logged in, insecure perms, expired-without-refresh) are startup errors with
actionable messages, printed once at startup — not per-request surprises.

### 2.5 Documentation and example config (same phase)

- `config.example.json` + `docs/configuration.md`: the `oauth_profiles`
  block and the two endpoint fields. AGENTS.md requires the pair to stay in
  sync (`scripts/check_config_docs.sh` is a CI gate) — ship them together,
  with a commented Google example using only a placeholder client ID and an
  env-var *name*.
- `CHANGELOG.md` `[Unreleased]` → `### Added` entry.
- README: one short paragraph + the three `wakil auth` commands.

---

## 3. Security & sandbox isolation invariants

### 3.1 Host-side only (I2)

- `auth.json` lives under the host config dir (`DefaultAuthPath`). Sandbox
  executors (docker/hisn) mount only the workspace (`HostWorkDir`); the
  config directory is never a mount source, and no code path copies
  `auth.json` into a workspace.
- No OAuth material is passed to sandbox runners via environment: the client
  secret is read in the host process from `ClientSecretEnv` at
  `auth.Resolve` time and never written into executor env construction;
  `auth.json` path/token values are never added to container env. Phase-0
  task (§6.3): audit `internal/exec` and `internal/sandbox/hisn` env-building
  code and pin the audit with a test asserting the secret env var name/value
  and `WAKIL_AUTH` do not appear in a launched sandbox's environment.
- The only place a token leaves the host is the `Authorization` header to
  the configured endpoint host — the same egress the static API key uses
  today, through the same single transport (I7).

### 3.2 At-rest posture (I5)

Plain JSON, no encryption (keyring excluded by I6). Protection is
filesystem permissions (`0700` dir / `0600` file, §2.1.3) plus doctor
verification. This matches the project's existing config-file posture
(config backups are written `0600`). Users who need more can point
`WAKIL_AUTH` at a tmpfs/encrypted mount — supported by the env override.

### 3.3 Loopback & flow security

- Loopback listener binds `127.0.0.1` only, exact path `/callback`, `state`
  checked constant-time before exchange, PKCE S256 mandatory (I8), 2-minute
  overall timeout. The authorization URL never carries the verifier.
- Manual fallback validates pasted-URL `state` identically; a bare pasted
  code is only accepted because the verifier binding (not the state) is what
  authorizes the exchange in that branch.
- Token endpoint calls go through `golang.org/x/oauth2` over HTTPS
  (config validation requires https URLs, except loopback hosts used by
  tests/dev).

### 3.4 No secrets in output (I3)

- `auth.Token.String()` redacted (§2.1.1); `OAuthConfig` has no
  formatting/serialization path for the secret; errors from the store, the
  flow, and the token endpoint never embed token/secret values (x/oauth2
  `RetrieveError` bodies are scrubbed before printing at the CLI boundary).
- `internal/scrub` is the backstop, not the mechanism: its standard level
  already redacts `Bearer …` and JWTs (`scrub.go:80`, `:89`), which covers
  anything that reaches session/trace stores. Auth code must not rely on it
  for stdout/stderr — scrub errors defensively, but design so there is
  nothing to scrub.
- `auth status`, `doctor`, and `config show` outputs are token-free by
  construction (§2.4) and pinned by sentinel-string tests (§6.2).

---

## 4. Schemas

### 4.1 Config (`config.json` addition)

```json
{
  "endpoints": {
    "gemini-oauth": {
      "kind": "google",
      "base_url": "https://generativelanguage.googleapis.com",
      "model": "gemini-2.5-pro",
      "auth_mode": "oauth",
      "oauth_profile": "google"
    }
  },
  "default_endpoint": "gemini-oauth",
  "oauth_profiles": {
    "google": {
      "provider": "google",
      "client_id": "…apps.googleusercontent.com",
      "client_secret_env": "WAKIL_GOOGLE_OAUTH_SECRET",
      "scopes": ["https://www.googleapis.com/auth/generative-language"]
    }
  }
}
```

`oauth_profile` omitted ⇒ endpoint name (`gemini-oauth` above would then be
the profile name); a single-profile setup may name it `"default"`. The
`google` preset fills `auth_url`/`token_url`/`scopes` when omitted.
`auth_mode` omitted/`"api_key"` ⇒ today's behaviour, and an `oauth_profiles`
block without any `auth_mode: "oauth"` endpoint is inert (I1).

### 4.2 Token store (`auth.json`)

Profile-keyed map; one entry per profile:

```json
{
  "google": {
    "access_token": "ya29.…",
    "token_type": "Bearer",
    "refresh_token": "1//…",
    "expiry": "2026-12-10T14:03:22Z",
    "provider": "google",
    "scopes": ["https://www.googleapis.com/auth/generative-language"],
    "updated_at": "2026-12-10T13:03:22Z"
  }
}
```

File mode `0600`, directory `0700` (§2.1.3). Unknown future fields are
tolerated on load (forward-compatible); missing `refresh_token` is legal
(short-lived login) and handled by I4 paths.

### 4.3 Wire behaviour delta (only when `auth_mode: "oauth"`)

| Transport | api_key mode (today) | oauth mode (new) |
|---|---|---|
| openai / ilm-proxy | `Authorization: <AuthHeader>` if set | `Authorization: Bearer <access token>` from `AuthSource`; static header cleared |
| google | `x-goog-api-key: <key>`; missing key = fatal | `Authorization: Bearer <access token>`; **no** `x-goog-api-key`; missing-key guard skipped |

---

## 5. Concurrency & refresh race prevention

Two independent locks, always acquired in this order
(`PersistingTokenSource.mu` → `TokenStore` lock) to avoid inversion:

1. **In-process (per profile):** `PersistingTokenSource.mu` serializes
   `Token()` — concurrent requests (main loop, aux clones §2.3.4, counsel
   side-calls sharing the source) queue behind one refresh; when the
   refreshed token is persisted, every waiter then reads the same fresh
   token from the wrapped `reuseTokenSource` without re-hitting the
   provider. Correct under `go test -race` (§6.1).
2. **Cross-process (whole file):** Lockfile `auth.json.lock` (`0600`) holds PID + nonce.
   Acquired **before** HTTP refresh: lock → reload `auth.json` → if disk token
   has `Expiry`/`UpdatedAt` newer than `last` and is valid, adopt disk token and skip
   HTTP refresh! Otherwise refresh with bounded timeout (15s via `oauth2.HTTPClient`),
   save atomically, update `last`, and release lock (verifying nonce).
   Stale lock breaking verifies PID liveness (`kill(pid, 0)`).
3. **Reload + merge before every write:** under the file lock, `Save`
   re-reads `auth.json` from disk, replaces **only its own profile**
   entry, and atomically rewrites (§2.1.3). Two `wakil` processes refreshing
   *different* profiles therefore cannot clobber each other; same-profile
   writers are last-writer-wins but serialized by the lock, and because a
   refresh persists before any request uses the token, the window where a
   rotated-away refresh token matters requires two processes refreshing the
   *same* profile simultaneously — the lock + reload makes the second one
   observe the first's saved token and skip its own refresh. Residual risk
   is documented in §7.

`Delete` (logout) follows the same lock → reload → mutate → atomic-write
(if the map empties, unlink the file and fsync the directory; the lockfile
is removed last, on its own).

Expiry margin: `oauth2`'s reuse source refreshes ~10 s early by default;
doctor's "expired" is evaluated against the stored `expiry` verbatim.

---

## 6. Testing strategy & verification

Toolchain gates (`AGENTS.md`): `gofmt`, `go vet`, `golangci-lint run`,
`deadcode -test ./...`, `go test -race ./...`, darwin cross-compile vet.
New packages must call `testutil.Main` from `TestMain` (HOME/XDG isolation)
like their neighbours.

### 6.1 `internal/auth` unit tests

| Area | Cases |
|---|---|
| PKCE (`pkce_test.go`) | RFC 7636 App. B vector (verifier `dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk` → challenge `E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM`); 100 generated verifiers: length 43–128, URL-safe charset, all distinct; challenge ≠ verifier, deterministic |
| CSRF state | 43 chars, distinct across calls, URL-safe |
| Store (`store_test.go`) | round-trip Save/Get; file `0600`, dir `0700` (stat assertions); no `.tmp-*` leftovers after success and after induced write error; `Load` rejects `0644` file with `ErrInsecurePermissions` and the error contains no token substring; corrupt JSON error names path only; two stores on one path saving *different* profiles both survive (merge); `Delete` removes profile, then file when empty; concurrent `Save`/`Get` hammering is race-clean |
| Flow (`oauth_test.go`, `httptest.NewServer` token endpoint) | authorize URL carries `client_id`, `response_type=code`, S256 challenge, state, scopes, `access_type=offline` (google preset); loopback end-to-end: handler receives code → exchange hits fake token endpoint with `code_verifier` → token persisted; wrong `state` → error callback, **token endpoint hit count stays 0**; `?error=access_denied` path; timeout path (injected 50 ms budget, no callback) returns context error and shuts the listener down; manual fallback: full pasted URL and bare code both exchange; pasted URL with wrong state rejected |
| Refresh (`oauth_test.go`) | fake `TokenSource` returning rotated access+refresh → `PersistingTokenSource.Token()` saves exactly once; unchanged token → no write (temp-dir mtime/write counter); refresh response without `refresh_token` preserves the stored one; 20 goroutines calling `Token()` against a slow (100 ms) fake token endpoint under `-race` → exactly 1 refresh HTTP call, all callers get the new token, store holds it once |
| Presets & resolve | `google` preset URLs/scopes exact; profile config overriding preset fields; missing client ID / non-https non-loopback token URL → error; secret resolved from env, and no error/output string contains the secret sentinel |

### 6.2 Config, proxy, CLI tests

| Package | Cases |
|---|---|
| `internal/config` | `DefaultAuthPath` order table mirroring `xdg_config_test.go`: `WAKIL_AUTH` wins, absolute `XDG_CONFIG_HOME`, relative XDG ignored, `~/.config` fallback; JSON round-trip: `auth_mode`/`oauth_profile`/`oauth_profiles` present, and **absent keys marshal byte-identically** (golden fixture); invalid `auth_mode` / out-of-range `redirect_port` rejected; existing `AuthHeaderFor`/`ResolveGoogleCredential` suites pass unmodified |
| `internal/proxy` (`authsource_test.go`) | nil `AuthSource`: bit-identical headers to today (existing suites are the proof); fake source: openai + ilm-proxy requests carry `Authorization: Bearer T` from the source, overriding a static header; google: source returning `Authorization` ⇒ header set, `x-goog-api-key` **absent**, empty static key does not trip the missing-key guard; google with nil source still sends `x-goog-api-key` (existing `google_test.go:141`); source error ⇒ request never dispatched (fake server hit count 0) and error is fatal-class; `CloneForAux`/`CloneForBaseURL` propagate the source |
| `cmd/wakil` (`auth_test.go`) | `status` on a seeded store prints profile/provider/expiry/scopes/path and **does not contain** the seeded token sentinels; `logout` removes only the named profile, removes the file when last, exit 1 on unknown profile; `login --no-browser` against an `httptest` token endpoint via profile config + injected stdin seam persists a token and prints no token material; doctor helper table: oauth missing file / bad perms / missing profile / expired-no-refresh → FAIL lines + exit 1; expired-with-refresh → info line; non-oauth config → zero oauth lines (output unchanged); `config show` rows include `auth_mode`/`oauth_profile`/masked `client_secret_env`, and the secret sentinel never appears |
| `internal/wiring` | `BuildApp` with `auth_mode: "oauth"` + seeded store → client `AuthSource != nil`, `AuthHeader == ""`; with `"api_key"` → `AuthSource == nil`, static header as today; oauth + missing login → startup error naming `wakil auth login` |

### 6.3 Phase-0 audits (before writing feature code)

1. Re-grep every `AuthHeader` read in `internal/proxy` (today: `client.go:1533`,
   `:1611`, `google_stream.go:35`, clones `:973`/`:1040`) and confirm the list
   in §2.3 is complete; the diff must touch exactly the sites listed.
2. Run `TestSingleTransportGuard`: `internal/auth`'s loopback server and
   x/oauth2 token calls may trip the AST allowlist — if so, add one entry
   with the reason "OAuth loopback callback + token endpoint via
   golang.org/x/oauth2; loopback/no model traffic" (§3.1, I7). No other
   transport-guard changes permitted.
3. `go mod tidy` dry-run: confirm `golang.org/x/oauth2` moves from indirect
   to direct with **no other module changes** (`go.sum` diff limited to the
   `// indirect` comment). `govulncheck ./...` clean.
4. Sandbox env audit (§3.1): locate env construction in `internal/exec` /
   `internal/sandbox/hisn`; confirm the pattern for the pin-test.

### 6.4 Verification sequence for the implementing PR

```
gofmt -l cmd internal                      # empty
go build ./... && go vet ./...
go test ./internal/auth ./internal/config ./internal/proxy ./internal/wiring ./cmd/wakil
go test -race ./internal/auth ./internal/proxy ./cmd/wakil
sh scripts/check_config_docs.sh            # example ↔ docs sync
golangci-lint run && deadcode -test ./...
GOOS=darwin GOARCH=arm64 go vet ./...      # browser-open + lockfile portability
# manual smoke: real Google desktop client, loopback login → chat turn →
# token expiry → automatic refresh on next turn (auth.json updated_at moves)
```

---

## 7. Open risks & mitigations

| Risk | Impact | Mitigation / decision |
|---|---|---|
| Google requires a **Desktop app** OAuth client for dynamic loopback ports; a Web-app client rejects the redirect URI. | Login fails at the provider with `redirect_uri_mismatch`. | Document the client type in `docs/configuration.md` + login error hints; manual fallback uses the identical `redirect_uri`, so the remedy is the client type, not the flow. Fixed `redirect_port` in profile config supports users who pre-register a port. |
| Re-login without `prompt=consent` may return no new refresh token. | Silent expiry-death weeks later. | Preset forces `access_type=offline` + `prompt=consent` (§2.1.4); `PersistingTokenSource` preserves an existing refresh token when a response omits one; doctor flags expired-no-refresh. |
| Two processes refresh the *same* profile concurrently; provider rotates/invalidate the presented refresh token. | One process's refresh fails or newer token is overwritten. | File lock + reload-merge (§5) makes the second writer observe the first's token; residual window accepted for v1 — failure message tells the user to re-run `wakil auth login`. |
| `auth logout` does not revoke at the provider. | A copied refresh token stays valid after local logout. | Documented: logout is local deletion. Provider-native revoke (Google `https://oauth2.googleapis.com/revoke`) is a small follow-up behind the same command. |
| OAuth only wired for the active endpoint. | Roles/subagents/counsel/probe GETs against an oauth endpoint see no credential and fail (or are skipped). | Accepted v1 scope (§1.5): startup wiring logs nothing extra; follow-up adds a `ResolveOAuthCredential` mirroring `ResolveGoogleCredential` for those paths. Never falls back to a static key (I4). |
| Plain-JSON token at rest. | Anyone with the user account reads `auth.json`. | `0600`/`0700` + doctor check (I5); `WAKIL_AUTH` can point at tmpfs/encrypted storage. Keyring is a non-goal (I6). |
| Headless environments with no paste path (rare). | Login impossible. | `--no-browser` paste (§2.1.4) covers SSH/remote; loopback listener and manual prompt are the same code path with different transports. |
| Browser-open helper platform variance. | URL not auto-opened on unusual setups. | Failure is non-fatal by design; URL always printed. Linux/macOS helpers only, matching supported platforms. |
| x/oauth2 promotion interacts with govulncheck/deadcode gates. | CI noise. | Phase-0 tidy audit (§6.3); all exported auth symbols used by wiring/CLI/tests. |
| Clock skew makes doctor report expiry wrongly (±minutes). | Cosmetic misreport; refresh still works. | Doctor wording is advisory (`will refresh on next request`); runtime correctness relies on the provider's own expiry checks + oauth2's early-refresh margin. |

---

## 8. Implementation plan (phases)

1. **Config surface only** — `internal/config/oauth.go` (profile struct,
   constants, `EffectiveAuthMode`, validation), endpoint/config fields,
   `DefaultAuthPath()` + tests. No behaviour change; golden fixtures prove I1.
2. **Store + PKCE** — `internal/auth/store.go`, `pkce.go` + tests
   (perms, atomicity, merge, RFC vector).
3. **Flow + persisting source** — `internal/auth/oauth.go` (presets,
   resolve, loopback, manual, `PersistingTokenSource`, header adapter) +
   `httptest` suite including `-race` concurrent refresh.
4. **Proxy hook** — `AuthSource` field/helper, both `client.go` sites,
   `google_stream.go` precedence + guard skip, clone propagation + tests.
5. **Wiring** — `internal/wiring/bootstrap.go` activation block + tests.
6. **CLI** — `cmd/wakil/auth.go` + `main.go` dispatch; doctor block;
   `config show` rows + tests.
7. **Docs & example** — `config.example.json`, `docs/configuration.md`,
   README blurb, `CHANGELOG.md`; transport-guard allowlist entry if §6.3
   requires it.
8. **Gates** — §6.4 sequence, full `-race ./...`, then manual Google smoke
   (loopback login → turn → forced expiry → transparent refresh).

Each phase is independently landable and keeps the tree green; phases 1–2
alone change no runtime behaviour.
