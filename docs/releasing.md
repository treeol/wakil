# Releasing Wakil

Canonical release runbook. Follow the steps in order. Anything red: STOP and report. Do not improvise around a gate.

## Scope & prerequisites

- Releases ship what is there — no new features or unrelated refactoring.
- Work on a release branch (`release/<next-version>`) when changes are uncommitted or on `master` locally; never discard, reformat, or rewrite existing work beyond what a blocking fix requires.
- All commits and tags must be signed; stage by explicit path (never `git add -A`) and leave unrelated untracked scratch files untouched.
- When running an agent-driven release, follow the workflow skill and do not stop to ask whether to continue — stop only for a hard-rule conflict, a red gate, or a finished release.

## Procedure

### 1. Take stock

Capture the raw git state before making changes:

```sh
git status
git stash list
git branch --show-current
git fetch --tags
git describe --tags origin/master
git log --oneline <latest-tag>..HEAD
git log --oneline <latest-tag>..origin/master
git diff --stat <latest-tag>
git diff --stat
git diff --cached --stat
```

### 2. Write the release plan

Create `docs/plans/release-<next-version>.md`: summarize what changed per file group from the diff in plain words, which tests cover it, what is untested, and open risks.

### 3. Pre-release diff review (Mashūra / review)

Review the full diff against the latest tag: "what is broken, risky, or missing before release?". Address BLOCKING findings only (max 2 rounds) with a minimal fix and a failing test first; record non-blocking follow-ups in `docs/backlog.md`. Commit the plan.

### 4. Prepare commits on the release branch

If changes are uncommitted or on local `master`, branch `release/<next-version>` from the current state and commit grouped by topic as signed commits with honest messages.

### 5. Fast local checks

```sh
gofmt -l .
go vet ./...
golangci-lint run
go build ./...
scripts/check_deadcode.sh
scripts/check_config_docs.sh
scripts/check_go_version_pins.sh
```

Also run tests (including `-race`) for the touched packages. Fix only real failures with code proving the cause.

### 6. Changelog and docs

Add the `## [X.Y.Z] - YYYY-MM-DD` section to `CHANGELOG.md` (format required by `scripts/release_notes.sh` and `.github/workflows/release.yml`) and update any affected docs (`docs/`, `README.md`, `config.example.json` / `docs/configuration.md`). Commit signed.

### 7. Push, open PR, and run testbed `host_verify`

- Push the release branch and open a PR against `master`.
- Run `host_verify` once on the testbed (`192.168.1.213`) against the exact pushed head, following `CONTRIBUTING.md` ("Release host verification"):
  - Use a fresh checkout at a short path under `/home/valon/wakil/` (e.g. `/home/valon/wakil/hv1`, removing only your own previous checkout there first) with a short `TMPDIR` under it (e.g. `/home/valon/wakil/hv1/t`) so Unix socket paths stay under Linux's 107-byte limit.
  - Verify the SHA-256 of the pinned `hisn` binary (`/home/valon/wakil/bin/hisn-0.6.7`), point `WAKIL_HISN_BIN` and `PATH` at it, and isolate `HOME`, `TMPDIR`, `XDG_RUNTIME_DIR`, and `XDG_STATE_HOME` under that root.
  - Run `sh scripts/capture_hisn_detached_shapes.sh` in that checkout (with `HISN_SHAPES_DIR` unset) and confirm `.tmp/hisn-shapes` is populated. Never fabricate or commit `.tmp/hisn-shapes`.
  - Run `WAKIL_HISN_REQUIRE=1 sh scripts/host_verify.sh <previous-release-tag>`. Built-binary smoke checks (`--version`, `--help`) are allowed; do not run `wakil` against a real model backend.
  - Testbed hygiene: write only under `/home/valon/wakil/`, never run `hisn ls --prune`, stop only your own sessions by exact id, no `sudo`, no installs, never touch unrelated host services or containers.

### 8. Wait for PR CI, merge, tag, and verify publication

- Wait for PR CI and `host_verify` to both be green. Anything red → STOP and report.
- Merge to `master` preserving signed commits.
- Wait for `master` CI (`.github/workflows/ci.yml`) to pass (`.github/workflows/release.yml` enforces this in its `guard` job). If `master` CI is red after merge, STOP and report — never rerun unless the failure is listed in `scripts/known_flaky.txt`.
- Create a signed annotated tag on the merge commit:

  ```sh
  git tag -a vX.Y.Z -m "wakil X.Y.Z" <merge-sha>
  ```

  Verify with `git tag -v vX.Y.Z`.
- Push the single tag by name:

  ```sh
  git push origin vX.Y.Z
  ```

  Never `git push --tags` — GitHub drops push events when >3 tags are pushed at once.
- Watch `.github/workflows/release.yml` (guard → sandbox image / ROCm image → GoReleaser → package smoke tests) to green.

### 9. Final report

Concise summary (≤10 lines) containing version, plain-language summary of contents, commit IDs, merge commit, tag (pasted directly from git output), gate/CI/release workflow results, and a short live check if useful.

## Hard rules (DO NOT ALTER)

- **Git safety:** never force-push, `--force-with-lease`, `reset --hard`, amend, rebase pushed commits, or delete/move branches or tags (undo with `git revert`); never drop/overwrite uncommitted work.
- **Gate integrity:** never weaken a gate; never add a test to `scripts/known_flaky.txt` or `scripts/deadcode_allow.txt`; never raise a test or gate timeout; never rerun a failed `host_verify` or CI job on the same commit; never change a test to make it pass without code proving the test was wrong; never fabricate `.tmp/hisn-shapes`.
- **Release gating:** no merge, no push to `master`, no tag before green gates; red `master` after merge = STOP.
- **Signing & staging:** all commits and tags signed; stage by explicit path, never `git add -A`; leave unrelated untracked scratch files alone (e.g. `assets/wakil-braille-big.jpg`, `results/`, `story.md`, `evidence.txt`, `scripts/tmp-gpu-*`).
- **Secrets & credentials:** never read or list `~/.gnupg`, `~/.ssh`, `~/.config/wakil/`, `~/.local/share/wakil`, or private key files; never print keys, tokens, or `Authorization` headers.
- **Model calls:** do not run `wakil` against a real model backend during release verification (gate binary smoke checks and Mashūra review are allowed).
- **Testbed boundaries:** write only under `/home/valon/wakil/`, use only the SHA-verified pinned `hisn` binary, never run `hisn ls --prune`, stop only your own sessions by exact id, never touch foreign sessions, no `sudo`, no installs, never touch unrelated host services or Docker containers.
- **Evidence rule:** no raw output = not proven; paste outputs and commit/tag IDs directly from git rather than retyping; report any rule break first.
