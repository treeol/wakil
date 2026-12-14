# Release plan — Wakil v0.8.34 (hisn 0.7.2 integration)

Release `v0.8.34` · minor/patch · base `v0.8.33` / `e9b7ca11` · implementation commits on `feat/hisn-0.7.2`: `60a1a5c4`, `f52199b7`, `b050a389`, `8805b2bf`, `027f1da1`, `1a0e39bd`, `afb8d8b3`, `0b2df127`, `3551da55`, `a79e20ca`.

## Header & Summary of changes

This release integrates hisn 0.7.2 into Wakil, raising the minimum hisn version floor from 0.6.7 to 0.7.2 across the codebase and release infrastructure. In addition to bumping the floor, this release adopts five core features and safety improvements provided by hisn 0.7.2:
1. **Instance-bound stop and kill (`--incarnation`)**: Closes the TOCTOU window where a session ID could be reused by another process between instance verification and stop/kill. Stop and kill commands pass the session incarnation token when known; incarnation mismatch errors (`E_INCARNATION_MISMATCH`) and missing session errors are handled idempotently.
2. **Stable session names**: Adopts deterministic, bounded session names (`wakil-<clean(key)>-<hash>`) based on the chat/workspace identity rather than generating random per-launch names. Because hisn 0.7.2 releases session names immediately upon supervisor exit, stable names allow clean re-attachment and restarts without leaking orphaned sessions or hitting name collisions.
3. **Scoped runtime-root pruning (`--runtime-root` + `--name-prefix`)**: Prunes stopped and crashed sessions strictly within the workspace's primary runtime root directory with ownership and permission checks (`0700`, owner UID match, non-symlink), avoiding global session disruption.
4. **Strict masks enforcement (`mounts.strict_masks`)**: Emits `strict_masks = true` under `[mounts]` in hisn profiles to fail-close if a declared mask path cannot be bound, while filtering masks against `os.Lstat` existence to prevent hisn startup failures on absent targets.
5. **Self-activating zero-clobber SSH Git signing (`sandbox.hisn.git_sign`)**: Automatically detects host Git signing configuration (`user.signingkey`, `gpg.format = ssh`, `commit.gpgsign = true`, active SSH agent socket). When eligible, forwards the SSH agent socket into the sandbox and sets up container Git signing via ephemeral environment variables (`GIT_CONFIG_GLOBAL` / `GIT_AUTHOR_*` / `GIT_COMMITTER_*`), without modifying host `~/.gitconfig` or repository configuration.

Releases ship what is there — no new features or unrelated refactoring beyond what is on `feat/hisn-0.7.2`.

## What changed (by file group)

### Version floor bump and release pins

Files: `internal/sandbox/backend.go`, `internal/sandbox/hisn/backend.go`, `internal/sandbox/hisn/backend_test.go`, `Dockerfile`, `install.sh`, `.github/workflows/ci.yml`, `AGENTS.md`, `CONTRIBUTING.md`, `scripts/host_verify.sh`, `scripts/capture_hisn_detached_shapes.sh`.

`MinHisnVersion` is updated from `0.6.7` to `0.7.2` in `internal/sandbox/backend.go` and aliased in `internal/sandbox/hisn/backend.go`. The refusal reason string documents the requirements for hisn 0.7.2. Release pins and verification checksums are updated for official hisn 0.7.2 binaries:
- `hisn-x86_64-linux-gnu`: `d67000a643819a9b66b4a083f4d149685d0320d9ec4731bf166187124b6db28a`
- `hisn-aarch64-linux-gnu`: `f7ac2b98bd4a58ada3ff4973646a40ae9c88f0bea71ef4a47e7bbaaaf9b65ece`
- `hisn-x86_64-linux-musl`: `eb3f92338d84bc1f62d9d3da93647cfaeaf67be35397beff7dc3212a0f8f67c2`

`Dockerfile` embeds the amd64/arm64 GNU pins and verifies with `sha256sum -c`. `install.sh` points to `0.7.2`. CI workflow installer smoke grep checks for `hisn 0.7.2`. Host verify scripts and documentation comments reference 0.7.2.

### Incarnation tracking, stable session names, and scoped pruning

Files: `internal/sandbox/hisn/session.go`, `internal/sandbox/hisn/cmd.go`, `internal/sandbox/hisn/hisn_error.go`, `internal/sandbox/hisn/state.go`.

- `session.go`: Adds `stopArgs` helper appending `--incarnation <token>` to `hisn stop`. `stopLocked` handles `isIncarnationMismatch` as an idempotent success (session already recycled/dead). `newLive` and `sessionIncarnation` read and cache the incarnation token from session records. Deterministic `sessionName` replaces the previous `generationName` suffix mechanism since hisn 0.7.2 releases names immediately on exit. `pruneScopedRuntimeRoot` validates directory path properties (must be absolute, directory, not symlink, mode 0700, UID match) and invokes `hisn ls --prune --runtime-root <path> --name-prefix wakil-<prefix>`.
- `cmd.go`: Helper functions construct `--incarnation` and `--runtime-root` CLI arguments.
- `hisn_error.go`: Detects `E_INCARNATION_MISMATCH` exit conditions from hisn output and structured JSON errors.
- `state.go`: Persists `Incarnation` string in session `record` struct.

### Strict masks and existence filtering

Files: `internal/sandbox/hisn/profile.go`, `internal/sandbox/hisn/policy.go`.

- `profile.go`: Emits `strict_masks = true` in generated hisn TOML profile under `[mounts]`. Filters declared mask targets via `os.Lstat` so that non-existent paths (and non-directory elements) are omitted from the profile, preventing hisn 0.7.2 startup failure on missing files while strictly denying access to existing paths. Symlink and directory errors are handled safely.
- `policy.go`: Configures strict mask options in hisn profile generation pipeline.

### Native zero-clobber SSH Git signing

Files: `internal/sandbox/hisn/git_sign.go`, `internal/sandbox/hisn/git_sign_test.go`, `internal/config/config.go`, `internal/wiring/hisn_executor.go`, `cmd/wakil/configshow.go`, `cmd/wakil/doctor.go`.

- `git_sign.go`: Detects host Git signing configuration by checking `user.signingkey`, `gpg.format == "ssh"`, and `commit.gpgsign == "true"`. Inspects `SSH_AUTH_SOCK` and validates that the signing key is present in the active ssh-agent (using `ssh-add -L`). Passes `--git-sign` and SSH agent socket mounting into hisn, and injects `GIT_CONFIG_*` environment variables for author/committer identity and ephemeral gitconfig without writing or altering host configuration files.
- `config.go`: Adds `GitSign` (`"auto"`, `"off"`, `"on"`), `SSHKey`, and `SSHAgentSocket` options to `SandboxHisnConfig`.
- `hisn_executor.go`: Integrates git signing plan resolution into executor initialization.
- `configshow.go`: Displays hisn Git signing configuration in `wakil config show`.
- `doctor.go`: Non-destructively checks SSH agent socket accessibility for hisn git signing.

### Tests and documentation

Files: `internal/sandbox/hisn/integration_072_test.go`, `internal/sandbox/hisn/session_v2_test.go`, `internal/sandbox/hisn/fake_test.go`, `internal/sandbox/hisn/profile_test.go`, `docs/plans/hisn-0.7.2-integration.md`, `docs/sandbox-backends.md`, `docs/backlog.md`, `docs/follow-ups.md`.

- `integration_072_test.go`: Adds integration test coverage for stable session names, incarnation-guarded stop/kill, and scoped prune against real hisn 0.7.2.
- `session_v2_test.go`, `fake_test.go`, `profile_test.go`: Updated test suites and test doubles for hisn 0.7.2 version string, incarnation mismatch handling, and strict masks TOML output.
- `docs/sandbox-backends.md`: Documents hisn 0.7.2 features, configuration, and security guarantees.
- `docs/backlog.md` and `docs/follow-ups.md`: Updates status of resolved hisn items.

## Test coverage

- `internal/sandbox/hisn` test suite:
  - `git_sign_test.go`: Tests auto-detection, explicit on/off, missing agent fallback, non-SSH key format refusal, and zero-clobber env construction.
  - `session_v2_test.go`: Tests stable name deterministic generation, 64-char cap bounds, legacy generation name recognition, incarnation mismatch handling on stop, and scoped runtime root prune flags.
  - `profile_test.go`: Tests TOML output with `strict_masks = true`, existence filtering of mask paths, and handling of existing vs non-existent mask files.
  - `backend_test.go`, `fake_test.go`, `capabilities_test.go`: Tests version floor enforcement, refusal of older hisn binaries (< 0.7.2), and compatibility across probe/preflight.
  - `integration_072_test.go`: Real binary integration tests for incarnation checks, stable names, and scoped pruning.
- `cmd/wakil`:
  - `doctor.go` test cases covering hisn git signing diagnostics.
  - `configshow.go` test cases covering hisn configuration display.
- Package-level tests across `internal/config`, `internal/sandbox`, `internal/wiring`, and `cmd/wakil` passing with `-race`.

## What is untested (honest gaps)

- Local integration tests against `/usr/local/bin/hisn` in the current sandbox image skip because the baked sandbox rootfs contains an older hisn version; pointing `WAKIL_HISN_BIN=/tmp/hisn-0.7.2` (or running on testbed `192.168.1.213`) runs against the real 0.7.2 binary.
- Live SSH Git commit signing against a remote Git repository: verified via unit tests and dry-run flag generation; end-to-end commit signing inside a real sandbox requires an active user SSH agent with the corresponding private key loaded.
- Local `golangci-lint` binary mismatch (host Go toolchain 1.27.5 vs older linter binary); full lint gate runs under CI and on testbed `.213`.

## Open risks & non-blocking items

- Private workspace mask enforcement for writer subagents (`docs/backlog.md:10`): private hisn profile excludes live masked files from private copies and rejects changes to masked paths, but does not yet hide writer-created entries at those names.
- Mask alias audit across default host binds (`docs/backlog.md:11`): verified that main-session mounts apply masks at declared destinations; continuing backlog audit item for foreign bind alias edge cases.
- Host runtime directory mode: hisn requires mode `0700` on the runtime directory; `pruneScopedRuntimeRoot` verifies 0700 permissions and UID match before pruning.
