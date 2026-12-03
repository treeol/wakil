# GPU (ROCm via hisn 0.7.1)

Real-hardware results from smaragd (192.168.1.135, 2026-12-03): Wakil v0.8.20
(`e2a9c75d`, built on smaragd) + hisn 0.7.1 (official release binary,
sha256 `1818df79…e3a068ed568`, verified against the release SHA256SUMS),
isolated XDG dirs under `$HOME/wakil-gpu-test/`, scripted localhost model
(no real model calls). Full test plan: `docs/plans/gpu-smaragd-test.md`.
Host: kernel `7.2.13-200.fc44`, `/dev/kfd` + `renderD128`/`renderD129` mode
0666 (user not in render/video), `card*` 0660 (never exposed), `fuser /dev/kfd`
empty before/after.

## Exact working config

`.wakil/sandbox.json` (project file):

```json
{ "hisn": { "gpu": { "vendor": "rocm" }, "risk_ack": "kernel-surface" } }
```

- `risk_ack: "kernel-surface"` is **required in 0.8.20** because of the
  double-gate finding (below): a GPU profile is labelled `kernel-surface`,
  and `checkAck` demands it. This will be removed when the double gate is
  fixed — until then, approve with `wakil sandbox trust` (file `yes`,
  GPU `gpu-yes`).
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
for (A).

## Known limits

- **No ROCm userspace in the sandbox image.** `rocminfo`/HIP/host `/opt/rocm`
  are absent; a compute job was not attempted. First fix: ship (A).
- **kernel-surface double gate (0.8.20 bug).** `checkAck`
  (`internal/sandbox/hisn/risk.go:44`) demands `risk_ack: "kernel-surface"`;
  `applyGPUApproval` (`internal/wiring/sandbox_project.go:74`) sets
  `Surface.GPU` but never `Surface.RiskAck`. Workaround today: add
  `risk_ack` manually (as above). Fix plan: let the GPU approval cover
  `kernel-surface` (do not blindly ack other kernel-surface features — verify
  no other such feature is present). Add a test through `Open()`/`plan()`,
  not just `New()`.
- **`network_mode "none"` with GPU is invalid.** Repro (2026-12-03):
  `sandbox.hisn.network_mode: "none"` + a GPU case → `executor error: hisn
  backend: sandbox.hisn.network_mode "none": want "host" or "open"` at
  `internal/sandbox/hisn/backend.go:373` (`New()`, before any session start).
  That is a Wakil-side config validator (valid values: `host`/`open`/`""`),
  not a hisn requirement. The earlier-quoted "session network_mode none is
  not allowed when the workspace requests a GPU" string does not exist in
  Wakil 0.8.20 or hisn 0.7.1 (binary `strings` searched); it was a
  misremembered paraphrase.
- **`defaultConfigPath` ignores `XDG_CONFIG_HOME`** (`internal/config/config.go:1904`).
  Only `WAKIL_CONFIG` or `~/.config/wakil/config.json` is read. Two isolated
  config paths diverge; set `network_mode`/`binary` in both.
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
  image.
- Device nodes are 0666 on this host (`others` can open) — host DAC, not
  Wakil policy. Trust boundary is the approval store + file hash, not group
  membership.
