# Background Writer Masked Paths — Tier 3 Pre-Code Plan

Branch: `fix/bg-writer-masked-paths` · Base: `e4430a7ca6ae9c908977bea757467c42157273a4` (v0.8.27)
Status: **PLANNED — NOT IMPLEMENTED. No code or test runs yet; branch already created.**

## 1. Goal and user requirements

- Enable background (parallel) writers when the project surface declares masks, with:
  no masked content ever, masks absent in writer listings, no write to live masked
  paths, and rejection of any delta at masked paths before diff/apply.
- Not guaranteed: if the user intentionally puts known masked paths/values in the
  spec, this plan does not claim those never appear in model inputs. No invented
  source-content scan/redaction requirement.
- Unchanged: signing, no-mask paths, synchronous writer. Named profiles are not
  claimed to preserve masks; opaque named profiles continue to fail closed.
  Scope adds no new JSON keys.

## 2. Verified trace (supplied evidence only; excerpts verbatim)

- `internal/agent/writer.go` `handleWrite`: `if args.Background {` /
  `return a.startParallelWriter(ctx, writerModel, args.Spec, args.Files, args.Checks, "")`.
  Background always enters `startParallelWriter`; synchronous path is separate.
- `internal/agent/writer_background.go` `startParallelWriter` l284–294:
  `owned, err := captureWriterOwned(root, job.files)` precedes l343–365:
  `op, why := a.registerAsyncOp(tool, "writer: "+strings.Join(job.files, ", "))` and
  `go a.runParallelWriter(jobCtx, host, rootPath, job, owned)`. Owned capture and
  host reads happen before async registration, so a gate only at/after registration leaks.
- Same file, `parallelWriterCandidate` → `newWriterCandidate` l404–423:
  `c.exe, err = host.NewPrivateWorkspace(ctx, workspace, id)` before l466:
  `base, err := readWriterTree(ctx, root)`. Private executor creation precedes the
  writer-candidate baseline read.
- `internal/exec/backend_executor.go` `NewPrivateWorkspace` l108–114:
  `return e.opts.PrivateWorkspace(ctx, dir, id)`; `detachedExecutor` forwards the
  method to the underlying executor. The agent holds the opaque
  `exec.PrivateWorkspaceHost` interface; construction happens in wiring.
- `internal/wiring/hisn_executor.go` `newHisnExecutor` l163:
  `PrivateWorkspace:   privateHisnWorkspaceForParent(opts, b.NetworkMode),`. The factory
  closure is **not** nil: `privateHisnWorkspaceForParent` l195–211 returns a closure
  that returns the error when invoked: `case len(opts.Surface.Mask) != 0:` /
  `return nil, fmt.Errorf("background writer sandbox cannot preserve masked paths")`.
  The factory refuses before creating a masked child. On allowed inputs the child
  surface carries only `Rootfs` and `Limits`; named-profile and signing guards
  are separate cases in the same function.
- `internal/wiring/sandbox_project.go` `loadProjectSurface`: l37 calls `project.Load`;
  `l.Path` is the project sandbox config itself, not `.env`. l51–54:
  `if l.Present && s.Profile == "" {` / `s.Mask = []string{l.Path}`. Only generated
  profiles have this assignment; named profiles are opaque.
- `internal/sandbox/project/project.go` `HisnSection`: no general mask list; `Parse`
  rejects unknown fields. No second hidden mask source in project config.
- `internal/sandbox/hisn/profile.go` `buildProfile` l505–507:
  `p.MountsRO, p.MountsRW, p.Mask = s.MountsRO, s.MountsRW, s.Mask`.
  `internal/sandbox/hisn/policy.go` l29, exact source:
  `Mask []string \`toml:"mask,omitempty"\``, a `mask` key under `[mounts]` in the
  generated profile, not its own section. `policyFor` l62 transfers the values.
- Named hisn profiles are used as-is for masks (not enumerated). No built-in extra
  Wakil workspace mask was found. `internal/sandbox/hisn/risk.go` `plan` generates
  a profile and calls `evaluateRisk`; do not bypass it for the private child.
- `realprofile_test.go` l114 is an existing test comment, not observed trusted
  runtime proof: `// The mask target must exist for hisn to apply it; hisn skips a missing one.`
  Pinned hisn 0.6.7 is a code/install floor, not proof of runtime behaviour.
- `internal/agent/writer_workspace.go` l65–120: host `os.Root` `fs.WalkDir` +
  `readWriterFile`; symlinks/special files omitted from the actual copy; protected
  `.wakil/sandbox.json` skipped. Existing protected-config logic does prune a
  matching directory if one appears, but that is not a generic mask mechanism.
- Temp workspace is mounted by hisn (no overlay, no re-use of parent); copy is a
  host byte copy. In `writer_apply.go`, `integrateWriterCandidate` takes
  `s.checks` at l31 (`if err := s.checks.lock(ctx); err != nil {`), reads
  `baseline, err = readWriterTree(ctx, root)` at l49, then creates a second private
  check candidate at l54. It recaptures `live` at l80 before applying at l92.
  Checks are sequential within a job and serialized across jobs.

## 3. Data sinks — all captures share one mask exclusion

| Sink | Location |
|---|---|
| Owned captures + prior compare | `writer_background.go:289` owned; `:293` prior compare |
| Writer-candidate snapshots | `writer_background.go:466/471/474/503` |
| Producer-facing diff (cached) | `writer_background.go:539–547` diff uses cached before/accepted |
| Apply pre-state | `writer_apply.go:38/49/54/58/80/88` (incl. l49 live baseline) |
| Check snapshots | `writer_apply.go:107/126` |
| Apply + journal | `applyWriterChanges:147/176–200` cached old/new + journal |
| Final recapture | `writer_apply.go:203` |
| Apply rename/remove | `writer_apply.go:210–212` |
| Rollback | `writer_apply.go:218–231` identity/content check, then rename/remove |
| RemoveAll | journal only (not whole-tree wipe) |

Masked mode requires kernel-backed no-follow/no-cross-mount fd-relative ops for
source, candidate, and apply/rollback — not pathname-only checks. Reject
hard-linked regular sources before reading bytes; do not follow symlinks anywhere;
pin validated dirs and run final ops against their fds. Cover moving/retargeting
ancestors. Document fail-closed assumption: same-principal external mutation that
breaks the guarantee requires a stronger primitive, or STOP (Section 7).

## 4. Proposed contract and security checklist

- **Exact proposed contract (optional capability):** `exec.PrivateWorkspacePlanner`
  with `PlanPrivateWorkspace(ctx)` returning immutable `exec.PrivateWorkspacePlan`:
  a read-only copy of canonical component masks plus bound `Open(ctx, privateDir, id)`
  on the same plan. Generated hisn with explicit masks uses it; named profiles use
  it only to refuse before capture. The detached wrapper forwards it; the no-mask
  legacy path stays unchanged. The private-workspace factory refuses masked calls
  without a validated plan. Each `Open` verifies and pins the fresh private root
  under its job-owned temp directory, with no symlink or mount-crossing ancestors,
  and rebases the same masks to that root. Inventory all callers of private-workspace
  creation, capture, reading and copying; any masked caller without the plan fails
  closed. Copy, sandbox and apply all use this contract.
- Main input is a host-absolute mask. Derive the private relative mask via verified
  containment under the workspace root first (clean, component-wise; fail closed
  if outside/unprovable). Do not reject absolute source paths outright.
- Supported where proved: workspace-contained existing regular-file/dir masks, plus
  absent paths only if the backend demonstrates an enforceable equivalent, nested
  and multiple masks (normalising duplicates). Refuse before capture: symlinked or
  ambiguous roots/ancestors, outside or workspace-root masks, unsupported case
  mode, mount crossings, opaque named profiles, and incompatible signing.
  Path rejection covers ancestors/descendants and runs before prompt or queue label.
- Retain signing enforcement and, where no masks and profile is known not opaque,
  unmasked precedence/behaviour; retain existing network, limits, and no parent
  grants/services. No named-profile or signed behaviour is weakened.
- Exclusions before any capture or host read: before owned capture, writer/check/live
  baselines, revision and stale checks. No traversal of masked directories; prune
  at directory entry. Safe root-anchored, component-aware traversal scoped to
  masked mode; fail closed for symlink/hardlink/case/substitution/nested-mount/
  TOCTOU aliasing when unprovable.
- Child must not expose the parent workspace or grants at all, including absolute
  host paths reachable through rootfs — live host-absolute visibility and
  private-relative behaviour are separate concerns. Path masks are defense-in-depth,
  not a substitute for no mount. Rootfs settings that cannot be demonstrated safe
  refuse. Host-side pruning provides initial private absence; never copy then hide.
- **Metadata-only candidate validation, pre-read:** retain ancestor identity
  (no-follow handle snapshots) in private writer/check candidates pre-run; inspect
  mask entries and ancestors by direct root-anchored queries without descending;
  reject newly present targets/unsafe ancestors before normal reads. Backend
  enforces whole-runtime masked absence; verify after each check. Violations are
  rejected, never silently filtered.
- Post-writer/post-check metadata-only protection **before** diff/apply: reject any
  delta at masked paths (create/modify/delete/rename-into/replace, out-of-reservation
  and ancestor replacement) without flagging innocent siblings (`a/bc` vs `a/b`).
  Revalidate before journal/apply; preserve rollback, raw non-secret outputs,
  serialized checks, and disjoint reservations.

## 5. Semantics probe (gating, before enabling support)

- After the signed plan commit and before any Block 2 code or test changes, run
  a one-off pinned hisn CLI probe, with no repository changes. Use a throwaway
  directory under the authorized test root, with only empty synthetic mask
  targets, never an actual project, sandbox config, or `.env`. Record the
  verified binary SHA and raw boolean outcomes in the task record and report.
  Only a passing probe for a candidate mechanism allows Block 2 to begin.
- Probe must show, with booleans only (no content output): private masked names do
  not become visible to the writer even after attempted writes — kernel-enforced
  path/parent write protection without visible placeholders and without preventing
  allowed writes; live host-absolute and private paths inaccessible in writer AND
  check sandboxes.
- A mechanism fails the probe if a writer can create and list a private masked
  entry, even transiently, or access the original through its live absolute path.
  Passing after deletion or rejecting the eventual delta is not sufficient. If no
  candidate mechanism meets the contract, STOP DO NOT ALTER (Section 7).

## 6. Tests (test-first; captured red before green)

Capture stable unmasked and sequential golden baselines first from v0.8.27.
Guarantees use empty fixtures only: empty masked `.env` and empty directory,
no sentinel bytes or masked fixture content. No synthetic sensitive bytes.

- **Headless behaviour tests:** real wiring `RunHeadlessApp` via
  `parallel_writer_behavior_test.go` helper `newRealHeadlessWriterApp`, scripted
  `httptest` model transport, scripted **fake sandbox backend**. These use the
  same admission contract but do **not** prove the real hisn factory. Cases:
  (a) two truly concurrent disjoint writers succeed with masks; (b) mask
  absence/read/list (file and dir); (c) rejection of masked proposals preserves
  the **whole tree** incl. safe changes; (d) check-originated masked changes
  rejected, checks serialized in-job and across jobs; (e) prequeue capability
  refusal — no async op, no writer request; (f) no-mask/synchronous golden.
- **I-1 real hisn integration:** scripted **fake model only, not a fake
  executable** — actual headless route and genuine hisn writer/check sandboxes
  with sha-checked pinned hisn, scoped to an authorized test root (no private
  host in this plan). Test seam: extract constructing/wrapping `BackendExecutor`
  from a verified `Options` input around production `newHisnExecutor` (not stubbing
  the private factory); populate `hisn.Options.Surface.Mask` with live absolute
  `.env` and directory paths and use that executor in `RunHeadlessApp`. Exact case: two truly
  concurrent disjoint writers, masked empty `.env` + masked directory.
- **Separate structural and sandbox assertions:** the host snapshot seam records
  zero opens or copies of masked paths; sandbox attempts to open the empty
  targets must fail, and listings omit them. Simulated deltas use empty entries.
  Inspect all scripted model requests, tool results, logs, queue labels, diffs,
  check output and errors for workspace-derived mask disclosures; mask errors
  and refusals contain reasons/remedies, not masked bytes or discovered names.
  A rejected job must create no journal and must not change the live tree.
- **Separate smoke:** normal project load supplies the config-file mask; test
  that path end to end using real hisn as well as the injected two-mask case.
- Targeted commands (implementation phase; not run, no output claimed):
  `go test ./internal/agent/ -run 'Test.*ParallelWriter|Test.*Masked' -count=1`
  and the hisn integration equivalent under the authorized test root.

## 7. Blocks, reviews, and DO NOT ALTER

- **Block 1 — inspection, no code.** **Block 2 — isolation/copy and rejection/apply
  together**, with headless tests and actual pinned hisn integration. Internal
  admission policy is wired in Block 2 to prevent the early unsafe read at l284;
  **Block 3** is only user-facing prequeue refusal and role hint (actionable
  reason/remedy, no async op, no writer request, no fallback, no suggestion to
  remove the mask). No Block 2 counsel review.
- Reviews at plan and final diff **only**, max two each, blocking findings only.
- Touched files (planned): `internal/exec/capabilities.go`,
  `internal/exec/backend_executor.go`, `internal/exec/detached_executor.go` as
  needed, `internal/wiring/hisn_executor.go`, hisn backend/profile only if
  required, `internal/agent/writer_background.go`, `writer_workspace.go`,
  `writer_apply.go`, `writer.go` as needed, targeted tests, and close-out docs:
  `docs/roles-writer.md` and `CHANGELOG.md` required; `README.md` conditional.
- **🚫 DO NOT ALTER / STOP:** if the pinned hisn cannot guarantee mask absence
  plus no write to live masked paths per Sections 4–5, STOP: do not remove or
  weaken the guard, do not copy-then-hide, do not infer support from version
  0.6.7, do not ship a refusal-only release, and do not suggest removing the mask.
  This applies equally if the probe (Section 5) disproves the ability and no safe
  design exists — stop before code.

Acceptance: Section 6 cases pass (red captured first), no-mask/synchronous goldens
unchanged, guard removed only with proven Block 2 propagation, close-out docs updated.
No code or test runs yet.
