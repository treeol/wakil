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
- **User access**: `/dev/kfd` and the `renderD*` nodes are mode **0666**,
  so the user can open them even though `id` returns
  `uid=1000(valon) gid=1000(valon) Gruppen=1000(valon),10(wheel),984(libvirt),988(docker)`
  (no `render`/`video`). This answers the "is `/dev/kfd` accessible to this
  user" gate: YES. The sandbox may still refuse because the mount namespace
  does not expose the devices; that is the subject of the matrix, not a
  permission question.
- **No GPU is in use**: `fuser /dev/kfd` → empty, `FUSER_RC=1` (no process
  holds `/dev/kfd`). `rocm-smi --showuse` → `GPU use (%): 0` on both
  `GPU[0]` and `GPU[1]` (both GPUs print "low-power state" — idle). `amd-smi`
  is not installed; `/usr/bin/rocm-smi` is.
- Userspace: **NO ROCm userspace on the host**. `/opt/rocm` does not exist;
  `/usr/lib/x86_64-linux-gnu` holds no `hip*`/`rocm*` libs; `rocminfo`/`hip`
  binaries not in `/opt/rocm/bin`. The host has only the kernel driver +
  `rocm-smi`. Whether the sandbox image has ROCm userspace is a separate
  question (see §3 case d).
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
`session.cwd = "."` (the repo's own `profiles/deploy-smaragd.toml` shape;
a `name`-only profile like `base` requires `profiles/` next to the binary,
which does not exist for the copied binary — `profile explain base` returned
`E_PROFILE_NOTFOUND` — so every case uses a FILE profile).

| Case | Profile | Hisn command | In-session probe | Expected (PASS) | STOP condition |
|---|---|---|---|---|---|
| a) gpu default | `[gpu] enabled=true vendor="rocm"` (no `render_nodes`) | `hisn run --detach --name gpu-wa1-a --profile gpu.toml --cwd $HOME/wakil-gpu-test/case/proj` | `hisn exec --session <id> --no-tty -- ls -l /dev/kfd /dev/dri` + `sh -c 'exec 3<>/dev/kfd'` (open) | `ls` shows `/dev/kfd` + `/dev/dri/renderD128` + `/dev/dri/renderD129`, open rc 0. `ls --json` shows `"gpu"` non-null (vs `"gpu":null` in the no-gpu control already recorded on smaragd) | open fails, or `card*` visible, or session does not start |
| b) single node | `[gpu] enabled=true vendor="rocm" render_nodes=["renderD128"]` | same as a) with `--name gpu-wa1-b` | `ls -l /dev/kfd /dev/dri` | Only `renderD128` visible (no `renderD129`); `/dev/kfd` present | both nodes visible, or `kfd` missing |
| c) control | no `[gpu]` | `--name gpu-wa1-c` | `ls -l /dev/kfd /dev/dri` | `/dev/kfd` and `/dev/dri` ABSENT (already PROVEN on smaragd: exit 2, verbatim `ls: Zugriff auf '/dev/kfd' nicht möglich`) | devices visible |
| d) compute | same as a) | `--name gpu-wa1-d` | `rocminfo` (if present in image) + one bounded HIP job ≤60 s | **two outcomes**: (i) `rocminfo` lists the GPU and the job computes; OR (ii) no ROCm userspace in image → finding recorded, job NOT attempted, Mashūra C2 decides the recommendation (ROCm sandbox image vs read-only host `/opt/rocm` mount) | job runs >60 s or uses noticeable memory (kill + report) |
| e) limits + gpu | `[gpu]` (as a) + `[limits] memory="2G" pids=256` | `--name gpu-wa1-e` | `ls -l /dev/kfd`; `ls --json` reports `limits`/`usage`; bounded pid pressure test | GPU present AND `ls --json` shows `limits.memory_bytes: 2147483648`, `limits.pids: 256`; pid spawns stop at cap (never a fork bomb) | GPU missing, limits not reported, or env isolation mistaken for failure (see §5.1) |

Each case stops its session by exact id immediately after the probe
(`hisn stop --session <id>`). Never `ls --prune`.

### Step 2 — Wakil level (trust boundary), test project with `.wakil/sandbox.json` `gpu: rocm`

Test project: `$HOME/wakil-gpu-test/case/proj/` with
`.wakil/sandbox.json`:
```json
{ "hisn": { "gpu": { "vendor": "rocm" } } }
```
Isolated env: `HOME`, `XDG_CONFIG_HOME`, `XDG_STATE_HOME`, `XDG_DATA_HOME`,
`XDG_RUNTIME_DIR` all under `$HOME/wakil-gpu-test/` (hisn state, sessions,
and the GPU approval store `<XDG_DATA_HOME>/wakil/hisn/gpu-approvals.json`
live there). Wakil config: minimal user config (model + proxy pointing at a
fake/scripted endpoint, `sandbox.backend: "hisn"`, `sandbox.hisn.binary`
= `$HOME/wakil-gpu-test/bin/hisn-0.7.1`).

The fake-model channel: Wakil's headless pty/e2e harness is not a
documented stable surface for agent-turn driving. **Plan A (preferred)**:
drive `wakil run --auto` with a model endpoint that returns a scripted
tool-call sequence (first response: `run_shell: ls -l /dev/kfd /dev/dri`).
If a scripted endpoint is not available, **Plan B**: use the TUI e2e harness
in `internal/tui/` (`tui_e2e_test.go`-style) driving a scripted model.
Either way the acceptance is the same: the tool output captured in the
transcript/`--result-json` shows the device listing (or absence).

| Case | Setup | Action | Expected (PASS) |
|---|---|---|---|
| f) no approval | fresh isolated state dir, no `gpu-approvals.json` | `wakil run "ls -l /dev/kfd /dev/dri"` | Session starts WITHOUT GPU; device listing shows ABSENT; the one-time hint appears in `diag` output: `.wakil/sandbox.json requests GPU access (vendor "rocm") but it is not approved for this workspace — starting without GPU. Run \`wakil sandbox trust\` to approve it.` (verbatim `applyGPUApproval`, `internal/wiring/sandbox_project.go:64-77`) |
| g) approval | — | **STOP** — see below | Valon runs the approval command himself; nothing proceeds until his "approved" |
| h) approved | after g | fresh `wakil run` (new session generation) | Devices PRESENT in the session (tool call output lists `/dev/kfd`, `renderD128/129`) |
| i) config changed | edit `render_nodes` in `sandbox.json` (add `["renderD128"]`) | `wakil run` again | Approval no longer matches → session starts WITHOUT GPU, device listing ABSENT, hint re-appears |
| j) revoke | print exact revoke command for Valon (or run the non-interactive revoke if it doesn't need `/dev/tty`) | execute revoke | Next `wakil run` → no GPU, listing ABSENT |
| k) `/auto` | project unapproved, `wakil run --auto` | run | No GPU, listing ABSENT; `/auto` does not auto-approve (verifying WRITE-SIDE-only) |

**Case g — the approval command for Valon (not run by the agent):**
```bash
export HOME=/home/valon/wakil-gpu-test/isol
export XDG_CONFIG_HOME=$HOME/wakil-gpu-test/isol/config
export XDG_STATE_HOME=$HOME/wakil-gpu-test/isol/state
export XDG_DATA_HOME=$HOME/wakil-gpu-test/isol/data
export XDG_RUNTIME_DIR=$HOME/wakil-gpu-test/isol/runtime
/home/valon/wakil-gpu-test/bin/wakil sandbox trust /home/valon/wakil-gpu-test/case/proj
```
The exact answer strings at the prompts inside `sandboxTrustWith`
(`internal/wiring/sandbox_project.go:96`, see the file for the live prompt
text): file-approval question → `yes`; GPU question →
`The file also REQUESTS GPU access (vendor "rocm"). ... Type 'gpu-yes' to
approve the GPU, or 'no' to stay GPU-less:` → `gpu-yes`. This instruction
is given to Valon as-is; the agent NEVER writes the approval store, never
fakes `/dev/tty`, never approves itself.

## 3. Mashūra C2 — results (placeholder, to be filled after Step 2)

Open question: "Do these results prove GPU access works and the trust
boundary holds on real hardware, and what's missing?" Max 2 rounds,
BLOCKING only. On the ROCm-userspace finding (case d), get a recommendation
(e.g. a ROCm sandbox image vs a read-only host `/opt/rocm` mount) and record
it. Don't implement it.

Expected panel input: the full matrix (a–k) with verbatim outputs; the C2
recommendation on case (d).

## 4. Docs + cleanup (Step 3)

- Cleanup (smaragd): stop every session started by this test by exact id;
  verify `fuser /dev/kfd` is still empty (rc 1) and no process from this test
  holds `/dev/kfd`. Leave `$HOME/wakil-gpu-test/` in place for Valon.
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

1. **Isolation vs user-bus conflict (plan-level, NEW).** The task mandates
   isolated `XDG_RUNTIME_DIR` for every hisn run. The 0.8.20 plan §1.1
   proves limits sessions need the REAL user runtime dir. Mitigation in this
   plan: hisn-level cases (a–d) use the isolated runtime dir (no bus needed);
   case (e) uses the real runtime dir for the hisn CLIENT only (session
   state stays in the work dir). This is documented in every case e output so
   the env difference is auditable, not hidden. C1 should confirm this
   reading; if C1 wants strict isolation for (e) too, (e) then proves
   "limits + gpu profile accepted, session attempted" rather than enforcement,
   and enforcement is deferred to backlog.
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
