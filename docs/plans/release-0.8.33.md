# Release plan — Wakil v0.8.33 (patch)

Release `v0.8.33` · patch · base `v0.8.32` / `96be42aa` · implementation commits on `feat/oauth2-pkce`: `5d65b521` ("docs: add generic oauth2 pkce implementation plan"), `2cc1f9bb` ("feat: add generic oauth2 pkce authentication integration"), and `b85dd355` ("fix(auth): address mashura diff review findings on oauth2 pkce").

## Header & Summary of changes

This patch adds generic OAuth 2.0 + PKCE authentication for Wakil endpoints. The new host-side auth package lives in `internal/auth`, with supporting configuration in `internal/config`, per-request dynamic credentials in `internal/proxy`, session setup in `internal/wiring`, and command-line entry points in `cmd/wakil`. Users manage login state with the new `wakil auth login|status|logout` subcommands. `wakil doctor` gains a non-destructive OAuth health check, `wakil config show` shows OAuth settings with secrets masked, and the user-facing documentation and example configuration are updated to describe the new options. There are no new features or unrelated refactoring beyond what is on `feat/oauth2-pkce`: existing `api_key` configurations keep their previous behaviour, and OAuth is opt-in per endpoint.

## What changed (by file group)

### Dependency

File: `go.mod`.

`golang.org/x/oauth2 v0.35.0` is promoted from an indirect to a direct dependency, because the new auth code imports it directly. No keyring, CGo, D-Bus, or external CLI framework dependencies are added.

### Generic OAuth 2.0 + PKCE package

Files: `internal/auth/pkce.go`, `internal/auth/store.go`, `internal/auth/oauth.go`, `internal/auth/browser.go`, `internal/auth/flow.go`, `internal/auth/source.go`.

This new package implements the whole OAuth flow. In `pkce.go`, PKCE uses the RFC 7636 S256 method: a verifier is generated from `crypto/rand`, the challenge is its SHA-256 hash, and the CSRF `state` value is likewise generated from `crypto/rand`. In `store.go`, tokens are kept in a profile-keyed host-side JSON `TokenStore` at `$XDG_CONFIG_HOME/wakil/auth.json`, or at the path given by `WAKIL_AUTH`, or at `~/.config/wakil/auth.json` when neither applies. Writes are atomic (temp file + fsync + rename + dir sync) — a temporary file is written, synced to disk with fsync, renamed over `auth.json`, and the directory is synced — so a crash cannot leave a half-written token file. The store directory is created with mode `0700` and the token file with mode `0600`; symlinks are rejected when the store is loaded. Cross-process coordination uses an `auth.json.lock` lockfile, including stale/0-byte crash lock recovery for lockfiles left behind by a crash, and redacted string formatting ensures token values cannot leak through logs or error messages.

In `oauth.go` and `flow.go`, a generic `OAuthConfig` describes an OAuth client, with a built-in `google` preset for Google endpoints. Authorization and token URLs must use HTTPS, or a loopback address for local testing. Login uses a single-shot loopback callback server at `127.0.0.1:<port>/callback`: the callback is handled once, the returned `state` passes a constant-time CSRF check against the value sent to the provider, and the server then shuts down with a bounded 2s shutdown timeout. The `--no-browser` flag provides a manual fallback for headless or remote machines, where the user pastes the redirect URL back instead of relying on the loopback listener. `browser.go` opens the authorization URL with the platform browser launcher, with child reaping when the launcher exits.

In `source.go`, `PersistingTokenSource` supplies tokens to the proxy at request time. The in-memory fast path returns a still-valid token immediately, without touching the disk or the network. Otherwise, with caller context propagated into lock acquisition, the store gets a cross-process disk recheck under the lock (so another Wakil process that already refreshed the token is noticed), and any refresh call to the token endpoint uses a bounded 15s HTTP client. A refreshed token gets atomic persistence before it is handed back to the caller.

### Configuration

Files: `internal/config/config.go`, `internal/config/oauth.go`.

`EndpointConfig` gains two optional fields, `AuthMode` (`auth_mode`: `"api_key"` by default, or `"oauth"`) and `OAuthProfile` (`oauth_profile`), and the top-level configuration gains an `oauth_profiles` map (`OAuthProfiles map[string]OAuthProfileConfig`) holding named OAuth client definitions. Setting `auth_mode` to `"oauth"` switches that endpoint to dynamic Bearer tokens. `DefaultAuthPath()` mirrors `DefaultConfigPath()` when resolving the token-store path: `WAKIL_AUTH` first, then `$XDG_CONFIG_HOME/wakil/auth.json`, then `~/.config/wakil/auth.json`. `AuthHeaderFor` returns `""` when `AuthMode == "oauth"`, so an OAuth endpoint never silently falls back to ambient API keys from the environment. A `validateOAuth` check validates `auth_mode`, requires the redirect port to be in the range `0-65535`, and requires HTTPS or loopback URL schemes at config-load time. Full backward compatibility is preserved for `api_key_env`, `auth_header`, and `ResolveGoogleCredential()`: configurations that do not opt in to OAuth behave exactly as before.

### Dynamic proxy auth and wiring

Files: `internal/proxy/client.go`, `internal/proxy/google_stream.go`, `internal/proxy/transport_guard_test.go`, `internal/wiring/bootstrap.go`.

`proxy.Client` gains an `AuthSource` hook, a function of the form `AuthSource func(ctx context.Context) (headerName, headerValue string, err error)`, which the proxy consults per request instead of using a fixed static header. The hook is propagated when the client is cloned, both in `CloneForBaseURL` and in `CloneForAux`, so cloned clients keep dynamic auth. In `google_stream.go`, when an `AuthSource` is active the Google transport injects `Authorization: Bearer <token>` and suppresses the `x-goog-api-key` header; an empty token or an auth error fails closed, wrapped with `ErrBackendFatal`, rather than falling back to a static key. In `client.go`, `resolveAuth` resolves the header for OpenAI-compatible and `ilm-proxy` endpoints and for the ZDR retry, again wrapping auth errors with `ErrBackendFatal` and falling back to the static `AuthHeader` only when no `AuthSource` is set. In `bootstrap.go`, wiring connects a `PersistingTokenSource` into `proxy.Client` for endpoints whose `auth_mode` is `"oauth"`. Finally, `transport_guard_test.go` allowlists `internal/auth/source.go` for its bounded 15s token-endpoint refresh HTTP client, keeping the single-transport rule intact for model traffic.

### CLI subcommands, doctor, and config show

Files: `cmd/wakil/main.go`, `cmd/wakil/auth.go`, `cmd/wakil/doctor.go`, `cmd/wakil/configshow.go`, `cmd/wakil/configshow_oauth.go`.

`wakil auth login|status|logout` is dispatched from `main.go` and implemented in `auth.go` using the stdlib `flag.NewFlagSet` only; none of the subcommands ever prints token values. `wakil doctor` gains a non-destructive OAuth health check: it verifies the presence of `auth.json` with `os.Lstat`, checks the `0600` file mode, confirms the configured profile is present in the store, and reports expiry status, showing `"never"` for a zero expiry. The check only reads; it never refreshes, writes, or changes permissions. `wakil config show` displays `endpoint.auth_mode` only when it is `oauth`, preserving Invariant I1 (no new output for non-OAuth configurations), and masks OAuth secrets — for example, the client secret is referenced only by the name of its environment variable, never by value, and `auth.json` is never opened.

### Documentation and scripts

Files: `README.md`, `config.example.json`, `docs/configuration.md`, `docs/plans/oauth2-auth.md`, `docs/backlog.md`, `scripts/check_config_docs.sh`.

The README, the example configuration, and `docs/configuration.md` document `wakil auth`, `oauth_profiles`, `auth_mode`, and `oauth_profile`. `scripts/check_config_docs.sh` is updated to exempt `oauth_profiles.*` subkeys (matching `endpoints.*`) while continuing to verify top-level `oauth_profiles`. `docs/plans/oauth2-auth.md` records the original generic OAuth 2.0 + PKCE implementation plan, and `docs/backlog.md` records the non-blocking follow-ups listed at the end of this plan.

## Test coverage

- `internal/auth` tests (`pkce_test.go`, `store_test.go`, `store_stale_lock_test.go`, `oauth_test.go`, `source_fastpath_test.go`, `testmain_test.go`) cover the RFC 7636 Appendix B S256 test vector, rejection of a mismatched CSRF `state`, the loopback token exchange against a fake token endpoint, automatic refresh with atomic persistence, `0600` file permissions, symlink rejection, stale/0-byte crash lock recovery, the in-memory fast path for valid tokens, context cancellation, and concurrent refresh safety under `-race`. `testmain_test.go` uses `testutil.Main` to isolate the host config directory for the package's tests.
- `internal/config` tests (`oauth_test.go`, `oauth_insecure_url_test.go`) cover parsing of the new keys, defaults, validation, rejection of insecure HTTP URLs, `DefaultAuthPath()` resolution, and API-key precedence and backward compatibility for existing configurations.
- `internal/proxy` tests (`authsource_test.go`) cover API-key versus OAuth2 Bearer headers for Google and OpenAI-compatible endpoints, refresh-before-request behaviour, and wrapping of auth failures as fatal backend errors.
- `cmd/wakil` tests (`auth_test.go`, `doctor_oauth_test.go`, `configshow_oauth_test.go`) are in-process CLI tests covering `login`/`status`/`logout`, the doctor OAuth checks, secret redaction, and the `config show` OAuth output.

## What is untested (honest gaps)

- There is no end-to-end interactive browser OAuth login against live Google or other IdP (identity-provider) servers. Unit tests use `httptest.NewServer` as the token endpoint, and a manual live check is deferred to post-release user verification.
- Multi-process OS-level advisory locking (`flock`/`LockFileEx`) is not implemented yet. Current cross-process coordination relies on lockfile creation plus stale-lock recovery, and migration to advisory locks is tracked in `docs/backlog.md`.
- A local `golangci-lint` run on this host is blocked by a Go 1.26 vs Go 1.27.4 binary mismatch: the installed linter binary was built with Go 1.26, while this host runs Go 1.27.4. CI runs the pinned `golangci-lint` v2.15.0.

## Open risks & non-blocking follow-ups

The following items are tracked as non-blocking follow-ups in `docs/backlog.md` and do not block this release:

- Server-side token revocation on `wakil auth logout`. Logout currently deletes the local profile only; it does not tell the provider to revoke the refresh token.
- An automatic 401 mid-session token refresh/retry hook, for the case where an access token is revoked upstream before its expiry.
- An optional `x-goog-user-project` GCP quota project header for Google OAuth endpoints.
- Migrating `auth.json.lock` to OS-level advisory locks (`flock`/`LockFileEx`).
- The port re-binding reservation window in the manual loopback flow.
