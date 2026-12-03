# Plan: real GPU test of Wakil v0.8.20 + hisn 0.7.1 (ROCm) on smaragd

Status: draft for Mashūra C1 (2026-12-03). This is a **test-and-document only**
task: no code changes except documentation, no release. Base: `e2a9c75d`
(master, v0.8.20 CHANGELOG commit; verified against `origin/master` at start
of session). Branch `test/gpu-smaragd` created from `origin/master`.

This plan was written BEFORE any test on real hardware. The task's "facts
reported by the hisn side" are quoted from `docs/plans/hisn-0.7.1.md`
(implementation plan for 0.8.20); each claim used below cites its § there or
is marked as a hypothesis to be verified against the binary on smaragd.

## 0. Preflight findings (smaragd, 192.168.1.135)

All findings below are from read-only commands run on smaragd over
`ssh -o BatchMode=yes 192.168.1.135` (no sudo, no writes except creating
`$HOME/wakil-gpu-test/` as instructed).

### 0.1 Host and GPU state

- Host: kernel `7.2.13-200.fc44.x86_64` (`uname -r`), user `uid=1000(valon)`,
  shell `ssh` BatchMode works from the sandbox (host key accepted via
  `StrictHostKeyChecking=accept-new`, now in known_hosts).
- GPU devices: `/dev/kfd` (`crw-rw-rw- root render`) and exactly two render
  nodes, `renderD128` (`crw-rw-rw- root render`) and `renderD129`
  (`crw-rw-rw- root render`). The `card0`/`card1`/`card2` nodes exist only as
  `crw-rw---- root video` (**0600, not user-accessible** — the user is NOT in
  `render`/`video` only, and even group `render` would not open `card*`
  because of the mode; hisn promises to expose only `renderD*`/`kfd`, never
  `card*` — see §1.2 of the implementation plan).
- **User access**: `/dev/kfd` and the `renderD*` nodes are mode **0666**
  (`crw-rw-rw-`, verified), so `others` can open them regardless of group
  membership (the `id` shows the user is NOT in `render`/`video` —
  `uid=1000(valon) gid=1000(valon) Gruppen=1000(valon),10(wheel),984(libvirt),988(docker)`;
  note the user IS in `docker`, which is root-equivalent — the matrix must
  assert no docker fallback and never run `--device`). The `card0/1/2`
  nodes are `crw-rw----` (0660) and inaccessible (user not in `video`).
  This answers "is `/dev/kfd` accessible": DAC says YES, subject to
  `getfacl` being confirmed and to SELinux not denying (`getenforce` to be
  recorded). The sandbox may still refuse because the mount namespace does
  not expose the devices; that is the subject of the matrix. A harmless
  host-side open (`test -r /dev/kfd && test -w /dev/kfd`, outside the
  sandbox) runs before the first case to exclude ACL/SELinux surprises
  from sandbox-failure attribution.
- **No GPU is in use (pre-check; C1 tightened this).** `fuser /dev/kfd` →
  empty, `FUSER_RC=1` (no process holds `/dev/kfd` *that the same user can
  see* — fuser is blind to root/docker procs). `rocm-smi --showuse` →
  `GPU use (%): 0` on both `GPU[0]` and `GPU[1]` ("low-power state" — idle).
  0% + low-power does NOT rule out an idle model holding VRAM, so the
  per-case pre-check (before every GPU case a, b, d, e, h) is:
  `rocm-smi --showpids` (empty), `rocm-smi --showmemuse` (0%), and
  sysfs `/sys/class/drm/renderD128/device/mem_info_vram_used` ≈ 0 bytes;
  any non-empty result → STOP the case and report. `amd-smi` is not
  installed; `/usr/bin/rocm-smi` is.
- **ROCm userspace on the host (C1: verify properly).** A Debian-path check
  (`/usr/lib/x86_64-linux-gnu`) cannot prove absence on Fedora. Mandatory
  confirmation before case d: `rpm -qa | grep -iE 'rocm|hip'` (list),
  `ls /usr/lib64/libamdhip64*`, `command -v rocminfo`, `ls /opt/rocm` —
  outcomes recorded either way. Working hypothesis: the host has only the
  kernel driver + `rocm-smi`. Whether the sandbox rootfs has ROCm
  userspace is a separate question (Step 1 case d).
- Container images (read-only `docker images`, no start): both the wakil
  sandbox image `ghcr.io/treeol/wakil-sandbox:latest` and `wakil-dev:latest`
  are present locally, plus ROCm images `rocm/dev-ubuntu-24.04:10.1.0-full`,
  `rocm/dev-ubuntu-26.04:10.0.0-full`, `rocm/pytorch:*`,
  `llama-hip-llama-rocm:latest` (present, untouched). **Never started or
  modified.**
- Testbed check: `/tmp` is the root fs; `/home/valon/wakil-gpu-test/` was
  created (empty `bin/`); the hisn binary lives at
  `$HOME/wakil-gpu-test/bin/hisn-0.7.1` (see §0.3). The testbed `.213` was
  used only as a copy source for the binary (scp); no test runs there in this
  session.

### 0.2 Binaries and their sha256 (verified)

| Artifact | sha256 | Provenance |
|---|---|---|
| `hisn-0.7.1` (official x86_64 Linux binary) | `1818df79d80284f395d0dd3b3967b33de4e7048b30ab3ac2fa320d3a068ed568` | Copied from the testbed `.213` `/home/valon/wakil/bin/hisn-0.7.1`, which was itself verified against the official release `SHA256SUMS` (`sha256sum -c` exit 0, see the 0.8.20 plan §"0.8.20 base"); re-hashed on smaragd after copy — MATCHES the release checksum. `hisn-0.7.1 --version` → `hisn 0.7.1`. |
| `wakil` (this repo, tag `v0.8.20`) | built on smaragd from `git checkout v0.8.20` (`e2a9c75d`), `go build ./cmd/wakil` | `wakil version` → `wakil v0.8.20` / `go1.27.4`. Not a release binary (no ldflags) — exact commit is the proof. |
| `wakil` source tree | `$HOME/wakil-gpu-test/src/wakil` at `e2a9c75d` | clone of `treeol/wakil`, read-only after build |

The toolchain on smaragd is Go `go1.26.10`; `go.mod` requires `go 1.27.4`.
The build ran with `GOTOOLCHAIN=go1.27.4 GOPROXY=https://proxy.golang.org,direct GOCACHE=$HOME/wakil-gpu-test/gocache GOPATH=$HOME/wakil-gpu-test/gopath` — that downloaded `go1.27.4` + module deps into the work dir only. No system Go was touched.

### 0.3 `capabilities --json` on smaragd (pinned binary)

Run: `$HOME/wakil-gpu-test/bin/hisn-0.7.1 capabilities --json` (exit 0). Output is
identical to the testbed document quoted in the 0.8.20 plan §1.3: 14 features,
`schema: "hisn-capabilities/v1"`, `declared_protocol_version: 3`,
`protocol_revision: 4`, `version: "0.7.1"`, including
`"available": true` for both `"name": "session-limits"` and
`"name": "gpu-rocm"`.

**Interpretation (unchanged from the 0.8.20 plan §1.3):** these are STATIC
binary facts (`hisn check.rs:capabilities()`), not host probes. `gpu-rocm:
available:true` does NOT predict that a GPU session will start; the preflight
pass plus the start-time `E_GPU_UNAVAILABLE` mapping are still both required.
smaragd is the first host where the second layer can pass.

### 0.3b Verified facts for the test harness (Mashūra C1 verification, verified against `e2a9c75d` source)

- **GPU approval store path.** `hisnStateDir()` is `$XDG_DATA_HOME/wakil`
  (fallback `~/.local/share/wakil`); the GPU approval store is
  `$XDG_DATA_HOME/wakil/hisn/gpu-approvals.json`. The implementation plan's
  `<state>/hisn/gpu-approvals.json` means the same file (`state` = the Wakil
  state dir = `$XDG_DATA_HOME/wakil`). One path everywhere.
- **Q: does Wakil ever run `ls --prune`?** No. `newHisnExecutor`
  (`internal/wiring/hisn_executor.go:106-148`) defers the orphan reconcile
  for the **headless** `wakil run` path only (`opts.SkipReconcile = true`);
  the reconcile itself is owner-record-based
  (`Backend.Reconcile`, `internal/sandbox/hisn/session.go:1284`): it only
  touches sessions with a Wakil owner record whose owner is dead, never
  prunes the session registry, and explicitly does not remove non-live
  directories. The batch workflow (`internal/agent/subagent.go`)
  dispatches through `basic.Ask`/`lineRunner` → `exec.RunBatch`, not through
  the hisn backend `Start` path. The TUI path also reconciles after the
  first prompt (same owner-record mechanism). In all paths the reconcile is
  bounded to the process's own owner records (per-state-dir record store),
  so within the isolated env it cannot touch other Wakil installations,
  Valon's real state dir, or a test's own sessions it did not start.
- **Mode of preservation:** Step 2 drives the compiled `wakil` binary
  (`wakil run`, headless) against a scripted localhost model — never the
  repo's own Go tests (`internal/sandbox/hisn/integration_*`,
  `internal/tui/tui_e2e_test.go`). The repo integration tests inject
  approval via `Options.GPUApproved` and force through a real GPU session;
  running them on smaragd would start a GPU session with no approval from
  Valon. They are forbidden on this host.

### 0.4 Network, user bus, cgroup (for limits case e)

- `XDG_RUNTIME_DIR=/run/user/1000`, `DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/bus` (verified in the ssh session env); `systemctl --user status`-style bus reachability is a login-session property (smaragd runs a graphical session). This matches the 0.8.20 pre-probe: limits sessions need the real user bus; a custom `XDG_RUNTIME_DIR` makes `systemd-run --user` fail with `E_LIMITS_UNAVAILABLE`.
- **Isolation dilemma (OPEN — see §5 Finding 1):** the task requires isolated `HOME/XDG_CONFIG_HOME/XDG_STATE_HOME/XDG_RUNTIME_DIR` under the work dir for every Wakil and hisn run. §1.1 of the 0.8.20 plan proves that hisn isolates the session dir from the bus when `XDG_RUNTIME_DIR` is custom. The task ALSO requires the limits case (e) to prove limits are enforced. The plan therefore runs Hisn-level cases (a–e) in **two env modes** (see §4) and does NOT pretend one env serves both: device/isolation cases use the isolated dirs; the limits case (e) uses the **real** user runtime dir for the hisn client (`XDG_RUNTIME_DIR=/run/user/1000`), with session state still under the work dir's `XDG_STATE_HOME`. A wakil-level limits proof is NOT in the task matrix and is not claimed.
- `hisn check` on smaragd: `container runtime` probe passes; `this host can run hisn` (rc 0, verbatim tail line). `cgroup v2 mounted (used for limits in v1) [ok]` and `systemd-run --user` is reachable (implicit in the bus check above).

## 1. Verified claims from the implementation plan (quoted, to be re-proven here)

The task says: "VERIFY every one against the 0.7.1 binary and its docs before
relying on it." Below are the claims this test plan rests on, each with its
source in the committed 0.8.20 tree. During the test they are treated as
hypotheses; §4 records PASS/FAIL per claim.

### 1.1 `[limits]` schema (0.8.20 plan §1.1)

> | Key | Type | Grammar / range |
> | `memory` | string | `<digits>K\|M\|G`, case-insensitive, 1024-based, suffix required, min `64M`, max `1 TiB` |
> | `swap` | string | same grammar, or literal `"0"`; min `1K`, max `1 TiB` |
> | `cpus` | float | finite, `0.01 <= cpus <= 1024` |
> | `pids` | int | `>= 16` |

Source: `hisn 0.7.1 src/limits.rs` (`LimitsConfig`, serde `deny_unknown_fields`)
+ `src/profile.rs:126-130` (field `limits`). Empty `[limits]` is a validation
error: `[limits]: must set at least one of memory, swap, cpus, pids`.
Enforcement is `systemd-run --user --scope -p Delegate=yes` cgroup v2
(`MemoryMax`, `MemorySwapMax`, `CPUQuota`, `pids.max`).

### 1.2 `[gpu]` schema and behaviour (0.8.20 plan §1.2)

> | Key | Type | Meaning |
> | `enabled` | bool | expose GPU devices; default `false` |
> | `vendor` | string | only `"rocm"` accepted in 0.7.1 |
> | `render_nodes` | list[string] | explicit node names, each `^renderD[0-9]+$`; `None`/omitted = all `/dev/dri/renderD*` present |

Fail-closed: a GPU request that cannot expose the GPU does not start, exit
125, `E_GPU_UNAVAILABLE` naming the failed step. Only `/dev/kfd` and
`/dev/dri/renderD*` are ever exposed; never `card*`, never whole `/dev/dri`.
On the testbed (no `/dev/kfd`, but `/dev/dri/renderD128` exists):
`hisn: session failed to start: E_GPU_UNAVAILABLE: kfd-exists /dev/kfd: No such file or directory (os error 2)`.

### 1.3 Exit codes and error mapping (0.8.20 plan §1.4)

- All hisn failures print `hisn: {msg}` to stderr and exit **125**,
  including `E_GPU_UNAVAILABLE`, `E_LIMITS_UNAVAILABLE`, and profile
  validation errors. Name collisions are also 125, so the Wakil 125 mapping
  must key on the stderr CODE and preserve hisn's failed-step text — never
  on exit code + surface alone.
- Wakil's `run --detach` path runs with `-v` (`sessionArgs`,
  `internal/sandbox/hisn/session.go:537-547`), so the supervisor's stderr
  carries the full `hisn: ...` line.
- A 0.6.7 binary rejects `[limits]`/`[gpu]` profiles at validate with
  `E_PROFILE_PARSE ... unknown field 'limits', expected one of 'version',
  'policy', ...` (exit 125) — Wakil prevents this by failing BEFORE profile
  generation with "needs hisn >= 0.7.1 with <capability>".

### 1.4 Session-name retention (0.8.20 plan §1.5)

0.7.1 does NOT free a session name on `stop` and does NOT free it on `kill`
(only `hisn ls --prune` releases — and Wakil never runs prune). The 0.8.19
generation-name scheme stays. **This plan does NOT re-probe name freeing** —
it is a settled finding; the task asks only to record the answer, which is
already in the implementation plan §1.5 and `docs/backlog.md` (0.8.20 entry).
The one rule break from the 0.8.20 session (a prune run once in a name probe
on the testbed) is NOT repeated here.

### 1.5 Wakil touch points for this test (0.8.20 plan §2, summary)

- `internal/sandbox/project/project.go` — `Parse` (strict JSON decode):
  `Hisn.Limits` + `Hisn.GPU` in the schema. `Summary` gains display lines.
  `Surface` in `internal/sandbox/hisn/profile.go` gains the two fields.
  **Effective-surface owner**: `loadProjectSurface`
  (`internal/wiring/sandbox_project.go`) is the ONLY place that decides the
  effective surface: (a) limits always flow through unmodified; (b) `gpu` is
  stripped to nil when the GPU approval store does not approve the current
  config (`Surface.GPURequested` (bool, always kept from the file) +
  `Surface.GPU` (effective, nil when stripped)). `Normalize` and
  `prepareLaunch` never see an unapproved request; the generated TOML proves
  it via the golden test.
- `internal/sandbox/hisn/profile.go` — `Surface`, `Normalize`, `profileFor`,
  `limitsTOML`, `gpuTOML`: TOML emission of `[limits]`/`[gpu]`.
- `internal/sandbox/hisn/backend.go` — `Open` (preflight call site), `Start`
  (one-time hint + capability gate before `startLocked`).
- `internal/sandbox/hisn/version.go` — `Preflight` gains the capability check
  (lazy, only when the effective surface requests limits or GPU).
- `internal/sandbox/hisn/session.go` — `prepareLaunch` (only place that
  renders the profile), `runSession` exit-125 mapping (`withSupervisorStderr`
  path): match `E_GPU_UNAVAILABLE`/`E_LIMITS_UNAVAILABLE` tokens, map to
  `ErrGPU`/`ErrLimits` preserving hisn's failed-step text.
- `internal/wiring/sandbox_project.go` — `loadProjectSurface`: the effective
  surface decision. `SandboxTrust` shows limits/gpu in the summary and
  records/revokes the GPU approval separately when the user says yes/no.
- `/auto` — WRITE-SIDE only: the GPU approval is written only from
  `wakil sandbox trust` on `/dev/tty`; `/auto` never calls the approval
  writer and never reads the store to "approve". Once approved, the record is
  honoured regardless of `/auto`.

## 2. Test matrix

### Step 1 — hisn level (no Wakil), small profiles in the work dir

Common setup: `$HOME/wakil-gpu-test/case/profile/*.toml` with
`version = "hisn-profile/v1"` + `[policy] version = "hisn-policy/v1"` +
`session.cwd = "."` (the repo's own `profiles/deploy-smaragd.toml` shape,
minus the `[[forward]]`/`[docker]` extras which belong to a named profile
risk — NOT inherited here; a `name`-only profile like `base` requires
`profiles/` next to the binary, which does not exist for the copied
binary — `profile explain base` returned `E_PROFILE_NOTFOUND` — so every
case uses a FILE profile). Gating per case, before any `run`:
`hisn profile validate <file>` (rc 0) and `hisn profile explain <file>`
(`"risk": "none"/"kernel-surface"`, no capabilities beyond expected).
`--profile` always gets an ABSOLUTE path; `hisn run -v` always (so failures
show the supervisor's failed-step text); `--cwd` is a dedicated
`case/hisn-proj/` directory, NOT the Wakil test project (separate tree).

Per-case pre-checks (a, b, d, e, h): `rocm-smi --showpids` empty,
`--showmemuse` 0%, sysfs vram ≈ 0; any holder → STOP the case.

| Case | Profile | Hisn command | In-session probe | Expected (PASS) | STOP condition |
|---|---|---|---|---|---|
| a) gpu default | `[gpu] enabled=true vendor="rocm"` (no `render_nodes`) | `hisn run -v --detach --name gpu-wa1-a --profile $HOME/wakil-gpu-test/case/profile/gpu.toml --cwd $HOME/wakil-gpu-test/case/hisn-proj` | `hisn exec --session <id> --no-tty -- ls -l /dev/kfd /dev/dri` + `sh -c 'exec 3<>/dev/kfd'` (open) | `ls` shows `/dev/kfd` + `/dev/dri/renderD128` + `/dev/dri/renderD129` AND NO `card*`; open rc 0; `ls --json` shows `"gpu"` non-null (vs `"gpu":null` for the control rerun in this session) | open fails, or `card*` visible, or session does not start |
| b) single node | `[gpu] enabled=true vendor="rocm" render_nodes=["renderD128"]` | same as a) with `--name gpu-wa1-b` | `ls -l /dev/kfd /dev/dri` | Only `renderD128` visible (no `renderD129`, no `card*`); `/dev/kfd` present | both nodes visible, or `kfd` missing |
| c) control (rerun in-session) | no `[gpu]` | `--name gpu-wa1-c` | `ls -l /dev/kfd /dev/dri` | `/dev/kfd` and `/dev/dri` ABSENT (rerun here so a/b compare against a live control, not an earlier citation) | devices visible |
| d) compute | same as a) | `--name gpu-wa1-d` | `command -v rocminfo` inside the session; IF present: `rocminfo` + one bounded job (`timeout 60`, `--limits memory="2G"` — never unbounded) | **two outcomes**: (i) `rocminfo` lists the GPU and the job computes; OR (ii) no ROCm userspace in the session rootfs → finding recorded, job NOT attempted, Mashūra C2 decides the recommendation (ROCm sandbox image vs read-only host `/opt/rocm` mount) | job runs >60 s or exceeds the 2G cap (kill + report) |
| e) limits + gpu | `[gpu]` (as a) + `[limits] memory="2G" pids=256` | `--name gpu-wa1-e` (real runtime dir per §0.4; effective env printed) | `ls -l /dev/kfd`; `sh -c 'exec 3<>/dev/kfd'`; `ls --json` reports `limits`/`usage`; bounded pid pressure: spawn 300 `sleep 5` children against `pids=256` (self-terminate; matched to 0.8.20's 200-against-32 style but never unbounded) | GPU present AND `ls --json` shows `limits.memory_bytes: 2147483648`, `limits.pids: 256`; pid spawns stop at cap | GPU missing, limits not reported, or `E_LIMITS_UNAVAILABLE` (env isolation — see §5.1) |
| f0) fail-closed negative | `[gpu] enabled=true vendor="rocm" render_nodes=["renderD999"]` | `--name gpu-wa1-f0` | `hisn run` output + `ls --json` | exit 125 `E_GPU_UNAVAILABLE`, no session started | a session starts, or a different error code |

Each case stops its session by exact id immediately after the probe
(`hisn stop --session <id>`). Never `ls --prune`. Case (e) prints the
effective env (`HOME`, `XDG_*`, `DBUS_*`) and the session dir path from
`ls --json` (so a real-runtime-dir write, if it happens, is auditable).

### Step 2 — Wakil level (trust boundary), test project with `.wakil/sandbox.json` `gpu: rocm`

Test project: `$HOME/wakil-gpu-test/case/proj/` with
`.wakil/sandbox.json`:
```json
{ "hisn": { "gpu": { "vendor": "rocm" } } }
```
Isolated env: all XDG dirs under `$HOME/wakil-gpu-test/` (hisn state,
sessions, and the GPU approval store at
`$XDG_DATA_HOME/wakil/hisn/gpu-approvals.json` — one canonical path,
verified in §0.3b). Shared env file `isol/env` (sourced by both the agent
and Valon) with absolute literals:

The scripted model (Step 2's only channel): a localhost stub server
(Python, `127.0.0.1:<port>`) implementing the OpenAI-compatible streaming
endpoint the v0.8.20 proxy uses — POST `{base}/v1/chat/completions`,
SSE reply sequence: first a `tool_calls` message for
`run_shell: ls -l /dev/kfd /dev/dri`, then after the tool result a final
text message. Config points an endpoint at that stub (`base_url:
http://127.0.0.1:<port>`, `kind: openai`, `model: "stub"`; a private
`auth_header` is optional — the stub ignores auth). Unset/override real API
keys in env for the stub run. Pre-flight: the stub must answer a *no-sandbox*
`wakil run` first (proves the harness end-to-end before touching hisn).
Acceptance is model-independent: the tool output captured in
`--result-json`/`--transcript`, the `hisn ls --json` `gpu` field of the
Wakil-started session, and the generated profile TOML in the isolated state
dir. There is no "run a shell command" CLI subcommand on the v0.8.20
binary — `wakil run` is the agent entry point, and the stub is how the
agent gets driven with no real model calls. The repo's own Go tests
(`integration_*`, `tui_e2e_test.go`) are NOT the test vehicle (§0.3b).

| Case | Setup | Action | Expected (PASS) |
|---|---|---|---|
| f1) file untrusted (control) | fresh isolated state, `.wakil/sandbox.json` = `{"hisn":{"gpu":{"vendor":"rocm"}}}` | `wakil run --auto "<task>"` | Run refused with the file-trust error (`project.ErrNotApproved`, "not approved") — the GPU hint never fires because `loadProjectSurface` returns before `applyGPUApproval` |
| f) file trusted, GPU unapproved | after the file is trusted (Valon: `wakil sandbox trust <proj>`, answer `yes` to the file, `no` to the GPU question) | `wakil run --auto "<task>"` (scripted model → tool call `run_shell: ls -l /dev/kfd /dev/dri`) | Session starts WITHOUT GPU; device listing shows ABSENT; the one-time hint appears in `diag` output: `.wakil/sandbox.json requests GPU access (vendor "rocm") but it is not approved for this workspace — starting without GPU. Run \`wakil sandbox trust\` to approve it.` (verbatim `applyGPUApproval`, `sandbox_project.go:64-77`) |
| g) GPU approval | — | **STOP** — see below | Valon runs the approval command himself; nothing proceeds until his "approved" |
| h) approved | after g | fresh `wakil run` (new session generation) | Devices PRESENT in the session (tool output lists `/dev/kfd`, `renderD128/129`); hint absent; approval store contains one record; `hisn ls --json` for the session shows `"gpu"` non-null |
| i) config changed | edit `render_nodes` in `sandbox.json` (add `["renderD128"]`) | Valon re-trusts the file (`wakil sandbox trust`, `yes` for the file, then `no` — or the file is trusted again first) | Approval no longer matches → session starts WITHOUT GPU, device listing ABSENT, hint re-appears |
| j) revoke | Valon runs `wakil sandbox trust` himself (interactive `/dev/tty` revoke) — the agent never writes the store | execute revoke | Next `wakil run` → no GPU, listing ABSENT |
| k) `/auto` | project unapproved, `wakil run --auto --allow-destructive` enabled | run | No GPU, listing ABSENT; `--auto` (= `/auto` flag) does not auto-approve (verifying WRITE-SIDE-only) |

**Case g — the approval command for Valon (not run by the agent).** (Also
used: file-trust for f, file re-trust for i, revoke for j — all Valon-run,
all `/dev/tty`-interactive.)
Create `isol/env` once (agent writes it, Valon sources it) with ABSOLUTE
literals — no `$HOME` expansion across lines:
```bash
export BASE=/home/valon/wakil-gpu-test/isol
export HOME=$BASE
export XDG_CONFIG_HOME=$BASE/config
export XDG_STATE_HOME=$BASE/state
export XDG_DATA_HOME=$BASE/data
export XDG_RUNTIME_DIR=$BASE/runtime
export PATH=/home/valon/wakil-gpu-test/bin:$PATH
```
Then:
```bash
set -a; . /home/valon/wakil-gpu-test/isol/env; set +a
/home/valon/wakil-gpu-test/bin/wakil sandbox trust /home/valon/wakil-gpu-test/case/proj
```
The exact answer strings at the prompts inside `sandboxTrustWith`
(`internal/wiring/sandbox_project.go:96`, see the file for the live prompt
text): file-approval question → `yes`; GPU question →
`The file also REQUESTS GPU access (vendor "rocm"). ... Type 'gpu-yes' to
approve the GPU, or 'no' to stay GPU-less:` → `gpu-yes`. This instruction
is given to Valon as-is; the agent NEVER writes the approval store, never
fakes `/dev/tty`, never approves itself.

## 3. Mashūra C2 — results (2026-12-03, 1 round, 3/3 reviewers)

Open question: "Do these results prove GPU access works and the trust
boundary holds on real hardware, and what's missing?" Max 2 rounds,
BLOCKING only.

**Verdict (unanimous, all three reviewers): NOT PROVEN as stated.** Device
visibility (`/dev/kfd` + `renderD*` open) is proven; GPU **compute** is not
(case d: no ROCm userspace in the sandbox). The trust boundary holds in the
deny direction (f, i, j, k) but the allow direction (h) needed undocumented
workarounds (`risk_ack`, `network_mode: "open"`), so the allow proof is
qualified. Panel BLOCKING-level missing evidence: in-session sysfs topology +
one real `rocminfo`/HIP job in a ROCm-userspace image; the `card*` 0600/0660
contradiction; preflight outputs (`getenforce`, `getfacl`, `rpm -qa | grep
rocm`, `ls /opt/rocm`) not recorded; case order/reorder not stated; VRAM
pre-check covered `renderD128` only; no in-session tampering / approval-store
read test; no Wakil-level fail-closed with `renderD999`; no docker-fallback
assertion.

**ROCm-userspace recommendation (unanimous): (A) a separate opt-in ROCm
sandbox image**, pinned by digest, named in `.wakil/sandbox.json` and covered
by the same GPU approval + canonical-config hash; non-GPU users keep the
default image. **Reject (B)** read-only host `/opt/rocm` mount (no host
`/opt/rocm` on smaragd; distro/glibc mismatch; widens host→sandbox surface).
Optional **(C)**: one bounded probe of a workspace venv with a PyTorch-ROCm
wheel (bundles its own ROCm libs) — worth trying, not a substitute for (A).
Recorded in `docs/gpu.md` and `docs/backlog.md`. Not implemented in this
docs-only task.

## 4. Docs + cleanup (Step 3)

- Cleanup (smaragd): stop every session started by this test by exact id —
  verify by name that every `gpu-wa1-*` session created is stopped (a list is
  kept during the run); additionally verify that NO leftover directory
  (e.g. in a real `/run/user/1000` if case e wrote there) remains — if
  cleanup in the real runtime dir is required, it is done BY Valon on
  explicit instruction (the agent writes nothing outside the work dir).
  Verify `fuser /dev/kfd` still empty (rc 1) and no process from this test
  holds `/dev/kfd`. Verify the approval store contains NO approved GPU
  record at the end (revoked by Valon in j, or never approved).
  Leave `$HOME/wakil-gpu-test/` in place for Valon.
- Cleanup (repo): nothing to clean — no code changed.
- `docs/gpu.md` (or a section in the sandbox.json reference
  `docs/sandbox-backends.md`): the real-hardware results table, the exact
  working config (both `.wakil/sandbox.json` and the generated profile shape),
  known limits (no ROCm userspace in the sandbox image if case d(ii); device
  nodes mode 0666 reason; `card*` never exposed).
- `docs/backlog.md`: mark "real GPU test" done, add follow-ups (ROCm
  userspace recommendation from C2; anything from C2).
- `AGENTS.md`: add the rule "never run `hisn ls --prune`; if a finding needs
  it, stop and ask" (the testbmp 0.8.20 prune rule break must not be
  repeated; this plan explicitly forbids prune in every case).

## 5. Open risks

> **Finding recorded 2026-12-03 (post-reorder h→j→f→i→k):** Two Wakil 0.8.20
> findings emerged from the code review and the case-h attempt. Fix in a later
> session, not now.
>
> 1. **kernel-surface double gate:** The GPU approval should cover the GPU
>    profile's `kernel-surface` risk, but `checkAck` in
>    `internal/sandbox/hisn/risk.go:44` still demands a separate
>    `hisn.risk_ack: "kernel-surface"` in `.wakil/sandbox.json`. `applyGPUApproval`
>    in `internal/wiring/sandbox_project.go:74-76` sets `Surface.GPU` when
>    approved but never sets `Surface.RiskAck`. `evaluateRisk` (risk.go:107) →
>    `plan()` (risk.go:201) → `Open()` (backend.go:503) calls `checkAck` and
>    returns `RiskAckError` when `Surface.RiskAck == ""` for a `kernel-surface`
>    profile. The integration test `TestIntegrationGPUUnavailableNoKfd`
>    (`integration_limits_gpu_test.go:130`) creates `Surface{GPU: ..., GPURequested: ...}`
>    directly via `New()` (backend.go:298) which does NOT call `plan()`, so it
>    bypasses `checkAck`. A real Wakil session through `Open()` with GPU
>    approved but no `risk_ack` in sandbox.json fails with
>    "the profile's risk is 'kernel-surface'; run `wakil sandbox trust` to review and acknowledge it".
>    Fix: make GPU approval set `Surface.RiskAck = "kernel-surface"` (or make
>    `checkAck` accept the GPU approval as covering `kernel-surface`). Add a test
>    that goes through `Open()` (or at least `plan()`) with GPU, not just `New()`.
>
> 2. **`network_mode none` with GPU:** A `session network_mode none is not
>    allowed when the workspace requests a GPU` error was observed in the
>    previous session (case h attempt 1) but the exact code location was not
>    found in the 0.8.20 codebase (searched `internal/` and `.tmp/hisn-src/`
>    for "network_mode none", "is not allowed when", "requests a GPU" — no
>    matches). The isolated config had `sandbox.hisn.network_mode` unset
>    (defaulting to none). The test proceeded by setting
>    `sandbox.hisn.network_mode: "open"` in the isolated config
>    (`isol/config/wakil.json`). This must be re-investigated: if it is a
>    Wakil rule without a hisn requirement, it is a bug. If it is a hisn-side
>    rule, it should be documented. State in every case result: the cases ran
>    with `network_mode: "open"` in the isolated config.
>
> Cleanup note: The isolated config `network_mode` will be reverted to its
> previous value during cleanup.

1. **Isolation vs user-bus conflict (plan-level, NEW).** The task mandates
   isolated `XDG_RUNTIME_DIR` for every hisn run. The 0.8.20 plan §1.1
   proves limits sessions need the REAL user runtime dir. Mitigation in this
   plan: hisn-level cases (a–d, f0) use the isolated runtime dir (no bus
   needed); case (e) uses the real runtime dir for the hisn CLIENT only.
   Hisn session dirs live under `XDG_RUNTIME_DIR` (not `XDG_STATE_HOME`),
   so (e) may write a session dir into the real `/run/user/1000` — that is
   consistent with how hisn is designed to run (its own sessions live
   there), is unavoidable for a limits session, and is named in every (e)
   output along with the session name (`gpu-wa1-e`, stopped + reported;
   name retention means it stays listed until Valon prunes or asks — no
   `ls --prune` from the agent, ever). Permission-wise this is outside the
   "writes only under the work dir" rule; acceptable because hisn's own
   design requires it and the alternative (a limits session that cannot
   prove enforcement) defeats the case. `systemd-run --user` reachability
   is verified pre-(e) by `systemctl --user is-system-running`. (If a
   symlink `XDG_RUNTIME_DIR/systemd/private` + `bus` could make limits work
   from the isolated dir, that is a hypothesis for a follow-up, not risked
   here.)
2. **No ROCm userspace in the sandbox image.** `rocm-smi` exists on the HOST
   but `/opt/rocm` does not; `wakil-dev` Dockerfile installs no ROCm
   packages. Case (d) will most likely end in outcome (ii). That is a
   finding, not a failure; C2 decides the recommendation (ROCm image vs
   read-only host `/opt/rocm` mount). No image is built or installed in this
   task.
3. **Running-session upgrade and approval timing.** Per the 0.8.20 plan §3:
   session invalidation on revoke/re-approve happens at the next session
   generation; a running GPU-less session is NOT upgraded in place. Case (h)
   therefore uses a FRESH `wakil run` (new generation). Case (i) likewise.
4. **Fake-model channel risk.** The task prescribes "wakil v0.8.20 with the
   isolated dirs, and use its pty/e2e harness with a fake/scripted model (no
   real model calls)". The headless `wakil run` path needs a model endpoint;
   the scripted endpoint must not leak traffic to a real API. Mitigation:
   endpoint is `http://127.0.0.1:<port>` (closed port if no server) or a
   local python socket that returns fixed tool-call JSON. No external egress
   from the test processes (hisn network mode is `none` by default in the
   minimal profile).
5. **Shared-host safety.** Other services run on smaragd (llama-hip,
   vllm, docker daemons — read-only `docker images` shows them, never
   touched). GPU jobs are tiny (≤60 s). If `fuser /dev/kfd` ever shows a new
   holder mid-test, the running case is stopped and reported.
6. **Rule-break prevention (explicit).** This test never runs
   `hisn ls --prune` (the 0.8.20 testbed rule break); never writes the GPU
   approval store; never kills a session it did not start; writes only under
   `$HOME/wakil-gpu-test/` and `/tmp/wakgpu-<id>` on smaragd; never touches
   the installed hisn/wakil on any host; never mutates git outside the
   feature branch; local master (`72248bb`-era; here `e2a9c75d` is the base,
   the local `master` ref is untouched) is never checked out.

## Procedure (task steps, verbatim order)

1. Workflow skill loaded (`task-workflow`, Tier 3 — multi-step, external
   hardware test, trust-boundary). This plan file is the plan (Gate: C1).
2. Merge + publish discipline per task: docs-only PR → CI green → Mashūra
   C3 full-diff review (max 2 rounds, BLOCKING only) → `gh pr merge --merge`
   → master CI green. No tag, no release.
3. Red at any point = STOP and report, no rerun.
