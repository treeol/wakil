# GPU (ROCm via hisn 0.7.1)

## How to use the GPU in Wakil

You need: amd64 Linux, hisn ≥ 0.7.1, a ROCm-capable GPU (e.g. RX 7900 XTX /
gfx1100), and a Wakil release binary (a dev build refuses
`image: "rocm"`: the pinned ROCm rootfs digest is compiled into release
binaries only).

1. In the project, write `.wakil/sandbox.json`:

```json
{
  "hisn": {
    "gpu": { "vendor": "rocm", "image": "rocm", "render_nodes": ["renderD128"] }
  }
}
```

   - `image: "rocm"` selects the ROCm sandbox-image variant **by NAME
     only**. A repo file can never name an image reference or digest —
     anything other than `""` and `"rocm"` is refused at parse. The name
     resolves on your host to the rootfs tarball whose sha256 is compiled
     into this binary (the store entry is named
     `wakil-rocm-<sha256[:12]>`, so an upgrade never reuses an old
     rootfs). On first GPU start after approval, Wakil downloads the
     pinned tarball from the release host, verifies the digest, and
     imports it (`hisn rootfs import --from-tar`). A dev build (no
     compiled-in digest) refuses the image, fail-closed.
   - `render_nodes` omitted means all `renderD*` present on the host.
   - Do NOT combine `gpu.image` with `hisn.rootfs` or `hisn.profile`
     (two rootfs sources); a named profile is used as is, without GPU.

2. Approve it — this is your decision, always interactive:

```
wakil sandbox trust
```

   Type `yes` for the file, then `gpu-yes` for the GPU. The GPU approval
   is a separate store outside the repo
   (`$XDG_DATA_HOME/wakil/hisn/gpu-approvals.json`, keyed by workspace +
   sha256 of the canonical GPU form `vendor|image|nodes…`). **No
   `risk_ack` is needed**: an effective GPU approval covers the
   `kernel-surface` risk of the GPU profile (hisn itself requires no ack
   for it). A change to the GPU config — nodes, vendor, or the `image`
   key — invalidates the approval (re-approve). A Wakil upgrade that
   changes only the pinned ROCm rootfs digest does **not** invalidate the
   approval (the image name `"rocm"` is unchanged; the rootfs is
   re-downloaded automatically). This name-only binding is by design:
   the binary only ever imports its own pinned, sha256-verified rootfs
   (the tarball digest is compiled into the binary and verified before
   import), so the name `"rocm"` always resolves to the same approved
   content for a given binary — the user approves the name, and the
   binary guarantees the content. Revoke with `wakil sandbox trust` (answer
   `revoke`). `/auto` never approves GPU.

3. Run. The first GPU session imports the pinned tarball (download
   ~200 MB, then local import); later sessions reuse the store entry.
   Inside the session: `rocminfo` lists the GPU agents, `gpu-probe`
   runs the shipped HIP compute check.

Arm64: ROCm is amd64-only; `image: "rocm"` is refused at validation.
Network: GPU sessions run with the documented `sandbox.hisn.network_mode`
values (`host`/`open`) — `"none"` is not a Wakil network mode at all
(see the Known limits below), so GPU is not special here.

## Real-hardware results — v0.8.20 matrix (device visibility)

Real-hardware results from smaragd (192.168.1.135, 2026-12-03): Wakil v0.8.20
(`e2a9c75d`, built on smaragd) + hisn 0.7.1 (official release binary,
sha256 `1818df79…e3a068ed568`, verified against the release SHA256SUMS),
isolated XDG dirs under `$HOME/wakil-gpu-test/`, scripted localhost model
(no real model calls). Full test plan: `docs/plans/gpu-smaragd-test.md`.
Host: kernel `7.2.13-200.fc44`, `/dev/kfd` + `renderD128`/`renderD129` mode
0666 (user not in render/video), `card*` 0660 (never exposed), `fuser /dev/kfd`
empty before/after.

## Exact working config (0.8.20 matrix)

`.wakil/sandbox.json` (project file):

```json
{ "hisn": { "gpu": { "vendor": "rocm" }, "risk_ack": "kernel-surface" } }
```

- `risk_ack: "kernel-surface"` is **required in 0.8.20** because of the
  double-gate finding (below): a GPU profile is labelled `kernel-surface`,
  and `checkAck` demands it. Fixed in 0.8.21 (see "How to use the GPU").
- GPU approval is a separate store outside the repo:
  `$XDG_DATA_HOME/wakil/hisn/gpu-approvals.json`, keyed by workspace +
  sha256 of the canonical GPU form (`vendor` + sorted `render_nodes`).
  Any change to the GPU config invalidates the approval; revoke with
  `wakil sandbox trust` (answer `revoke`).
- Wakil config: `sandbox.hisn.network_mode: "open"` for the GPU cases
  (see Known limits). Both isolated config copies were `open` during the
  matrix; the test runner reads `isol/.config/wakil/config.json` (via
  `WAKIL_CONFIG` explicitly set in `scripts/tmp-gpu-wakil.sh` line 16,
  because 0.8.20 `defaultConfigPath` ignores `XDG_CONFIG_HOME`). If trust is
  run without `WAKIL_CONFIG`, it reads the same file via the default
  `$HOME/.config/wakil/config.json` path.

Generated hisn profile shape (verified in the isolated state dir):

```toml
[gpu]
enabled = true
vendor = "rocm"
```

## Test matrix — results

Executed order (Step 2, Wakil level): **h → j → f → i → k** (after a:–e, f0, f1 at hisn level; g was Valon's trust run between f and h). With the GPU store empty after j, case i (config change with no record) also satisfies "GPU-less, ABSENT", but it does **not** isolate hash-mismatch from empty-store. The hash-mismatch mechanism is proven by the code (`GPUApproved` compares the canonical config hash; any config change makes it return false) and by the i outcome (GPU-less with a changed file), but the matrix did not distinguish the two signals.

| Case | Setup | Result | Key output |
|---|---|---|---|
| a) hisn `[gpu]` default | `enabled=true vendor="rocm"`, no nodes | PASS | `crw-rw-rw- 235, 0 /dev/kfd`, `/dev/dri: renderD128, renderD129`, no `card*`, open rc 0, `ls --json` `gpu` non-null |
| b) single node | `render_nodes=["renderD128"]` | PASS | only `renderD128` visible, `/dev/kfd` present |
| c) control (no `[gpu]`) | no gpu table | PASS | `/dev/kfd` and `/dev/dri` absent |
| d) compute | `rocminfo` in session | FINDING (ii) | `rocminfo` not found; `/opt/rocm` absent in session; sandbox image = `wakil-dev` (unpinned dev image) has no ROCm userspace — no job attempted |
| e) limits + gpu | `[limits] memory="2G" pids=256` + `[gpu]` | PASS | GPU present, `limits` reported, pid spawns stop at cap (enforced) |
| f0) fail-closed negative | `render_nodes=["renderD999"]` | PASS | exit 125 `E_GPU_UNAVAILABLE`, no session started |
| f1) file untrusted | fresh state, `gpu: rocm` | PASS | refused `project.ErrNotApproved` — GPU hint never fires |
| f) trusted, unapproved | Valon trusted file (`yes`/`no`) | PASS | session starts GPU-less, devices ABSENT, one-time hint printed |
| h) approved | Valon `gpu-yes`, fresh generation | PASS | devices PRESENT, `ls --json` `nodes:[renderD128,renderD129] vendor:rocm`, open rc0, `kernel-surface` risk |
| i) config changed | `render_nodes=["renderD128"]` edit, file re-trusted (Valon `yes`/`no`), GPU not approved (store already empty after j) | PASS (store-empty) | approval lookup returns false → GPU-less, ABSENT via `ls --json` `gpu: null`, hint re-appears; the hash-mismatch path is the same false branch (`GPUApproved` compares canonical hashes) — see note above |
| j) revoke | Valon `wakil sandbox trust` → `revoke` | PASS | store empty → GPU-less, ABSENT |
| k) `/auto` | unapproved, `--auto --allow-destructive` | PASS | GPU-less, ABSENT, approval store still empty — `/auto` never approves |

C2 (Mashūra, 2026-12-03): unanimous — results prove **device visibility and
the trust-boundary deny direction** on real hardware; they do **not** prove
GPU compute (no ROCm userspace — case d), and the **allow direction** needed
the undocumented workarounds below. Recommendation on the ROCm gap: **(A) a
separate opt-in ROCm sandbox image** (pinned by digest, named in
`.wakil/sandbox.json` and covered by the same GPU approval + hash) — **reject
(B)** read-only host `/opt/rocm` mount (host has no `/opt/rocm`; distro /
glibc mismatch). Optional (C) probe: a workspace venv with a PyTorch-ROCm
wheel (bundles its own ROCm libs) is worth one bounded probe, not a substitute
for (A). A shipped in 0.8.21.

## Known limits

- **No ROCm userspace in the sandbox image (fixed in 0.8.21).** Was
  `rocminfo`/HIP/host `/opt/rocm` absent in the session. The 0.8.21 ROCm
  image (Dockerfile.rocm) carries the minimal runtime (ROCm 10.2.0-2:
  `amdrocm-runtime10.2`, `amdrocm-base10.2`, `amdrocm-amdsmi10.2`,
  `amdrocm-llvm10.2` — no math stack, no SDK) plus the `gpu-probe` HIP
  binary compiled at build time.
- **kernel-surface double gate (0.8.20 bug, fixed in 0.8.21).** Was
  `checkAck` (`internal/sandbox/hisn/risk.go:44`) demanding
  `risk_ack: "kernel-surface"` while `applyGPUApproval`
  (`internal/wiring/sandbox_project.go:74`) never sets `Surface.RiskAck`.
  In 0.8.21 an effective GPU approval covers the `kernel-surface` risk of
  the GPU capability (`gpu:rocm`) only — any other kernel-surface
  capability (e.g. from `[limits]`) or `host-exec`/`root-equivalent`
  still demands its own exact ack, and a `gpu:rocm` capability without an
  effective approved GPU is a hard refusal that no `risk_ack` satisfies.
- **`network_mode "none"` with GPU is invalid.** Repro (2026-12-03):
  `sandbox.hisn.network_mode: "none"` + a GPU case → `executor error: hisn
  backend: sandbox.hisn.network_mode "none": want "host" or "open"` at
  `internal/sandbox/hisn/backend.go:373` (`New()`, before any session start).
  That is a Wakil-side config validator (valid values: `host`/`open`/`""`),
  not a hisn requirement. The earlier-quoted "session network_mode none is
  not allowed when the workspace requests a GPU" string does not exist in
  Wakil 0.8.20 or hisn 0.7.1 (binary `strings` searched); it was a
  misremembered paraphrase. No hisn rule ties network `"none"` to GPU
  (`grep` over hisn 0.7.1 `src/` for any gpu/network cross-reference is
  empty), and `"none"` was never a documented Wakil network mode, so this
  is documented as not-a-Wakil-mode rather than fixed as a bug (plan §F2).
- **`defaultConfigPath` ignores `XDG_CONFIG_HOME` (0.8.20; fixed in 0.8.21).**
  Was `internal/config/config.go:1904`: only `WAKIL_CONFIG` or
  `~/.config/wakil/config.json` read. In 0.8.21 the order is `WAKIL_CONFIG`
  → `$XDG_CONFIG_HOME/wakil/config.json` (absolute XDG_CONFIG_HOME only)
  → the legacy path, with a one-time notice (and the legacy file kept in
  use) when a config exists at the old path but XDG_CONFIG_HOME points
  elsewhere.
- **Runtime dir must be 0700.** `isol/runtime/hisn` mode `0755` → hisn
  `session failed to start: … must be mode 0700` (first h attempt). `chmod
  0700` fixed it.
- **Approval state must be checked by reading the store, never by running
  `wakil sandbox trust`** — even with `< /dev/null`, a trust invocation is
  close to the "never approve yourself" rule. Read
  `$XDG_DATA_HOME/wakil/hisn/gpu-approvals.json` directly.
- **Unpinned dev image warning.** The v0.8.20 dev build (no `SANDBOX_IMAGE`
  ldflags) warns `unpinned dev sandbox image (wakil-dev)` and used
  `wakil-dev` locally; results are for that image, not the pinned release
  image. The same applies to the ROCm image: dev builds refuse
  `image: "rocm"`.
- **Sandbox `/tmp` size (v0.8.21+).** The session `/tmp` is a tmpfs
  whose size is controlled by `sandbox.hisn.tmp_size_mb` (default 1024 MB).
  Rust/cargo builds can fill it — if builds fail with "no space left on
  device", raise it in the config:
  ```json
  {"sandbox": {"hisn": {"tmp_size_mb": 8192}}}
  ```
  The tmpfs counts against the session's memory limit (`limits.memory`),
  so keep it within the session budget. In Docker mode, `TMPDIR` now
  points at a disk-backed dir under the session home
  (`/home/user/tmp`) instead of the `/tmp` tmpfs (v0.8.26), so Rust builds
  no longer hit the 4g tmpfs cap there (`CARGO_TARGET_DIR` is deliberately
  not redirected — the bind mount is shared across workspaces); hisn
  sessions still use the hisn tmpfs (raise `tmp_size_mb`).
- **Unused `wakil-rocm-*` rootfs entries.** After an upgrade, old
  `wakil-rocm-<digest>` entries remain in the hisn rootfs store. They are
  never auto-deleted; to remove them, run `hisn rootfs remove <name>`
  manually for entries you no longer need (never run `hisn ls --prune` —
  it is not scoped by `XDG_RUNTIME_DIR`). Old `wakil-rocm-*` images
  also pile up under `docker images` after upgrades. Removal (no
  automatic deletion, by design): `docker rmi <image>` (or the repo with
  `docker rmi ghcr.io/treeol/wakil-rocm:<tag>` for pulled ones).
- **Why the first GPU start after every release downloads the ~1.33 GB
  image again:** the pinned sandbox image carries a per-release
  digest/ref; a new release changes it, so the unchanged image is NOT
  reused across releases. The GPU approval binds the image name only;
  that decision stays (no cross-release image reuse was implemented —
  it would widen the approval surface). The download happens once per
  release, not once per session.
- Device nodes are 0666 on this host (`others` can open) — host DAC, not
  Wakil policy. Trust boundary is the approval store + file hash, not group
  membership.
