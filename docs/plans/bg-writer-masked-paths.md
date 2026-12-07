# Background Writer Masked Paths — Tier 3 Plan

Branch: `fix/bg-writer-masked-paths` · Base: `e4430a7ca6ae9c908977bea757467c42157273a4` (v0.8.27)
Status: **Final implementation summarized in Sections 1 and 4–7. Section 2 is the retained historical raw verified trace, labelled v0.8.27 (pre-code).**

## 1. Goal

- Enable background writers with declared masks: copy omits original masked paths, live masked paths are not writable, and a proposal touching a masked path is rejected entirely before diff/apply.
- Writer-created names are allowed privately (Section 4); they are not the original masked path.
- Refuse before queue when the workspace plan is unavailable (Section 4).
- Not guaranteed: known masked paths/values intentionally put in the spec may appear in model inputs; no source-content scan/redaction is claimed. Signing, no-mask paths, synchronous writer, and named-profile fail-closed behaviour are unchanged; no new JSON keys.

## 2. Historical raw verified trace (v0.8.27)

Retained verbatim as the pre-code trace at v0.8.27. Sections 1 and 4–7 summarize the final implementation and the approved clarification that superseded the pre-code private-name prohibitions.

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

## 3. Data sinks (historical line refs)

Line refs below are historical (v0.8.27).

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

Masked mode requires kernel-backed no-follow/no-cross-mount fd-relative ops for source, candidate, and apply/rollback; reject hard-linked regular sources before reading bytes, do not follow symlinks, and cover moving/retargeting ancestors. Copy and apply use the plan's validated workspace-relative masks (Section 4).

## 4. Final contract

- `exec.PrivateWorkspaceHost.PlanPrivateWorkspace()` returns a workspace-bound `*exec.PrivateWorkspacePlan`. The detached wrapper forwards it; the no-mask legacy path is unchanged; the private-workspace factory refuses masked calls without a validated plan; named profiles use it only to refuse before capture.
- The caller creates a fresh private dir for each sandbox and passes it to the plan's `NewPrivateWorkspace(ctx, privateDir, id)`; the same plan opens both the writer and check sandboxes. The plan validates the actual source at admission and in the worker. Copy and apply use the plan's validated workspace-relative masks.
- Host-absolute masks are converted to workspace-relative masks by verified containment under the workspace root (clean, component-wise; fail closed if outside/unprovable). Supported: workspace-contained file/dir masks and nested/multiple masks. Refuse before capture: symlinked/ambiguous roots/ancestors, outside or workspace-root masks, opaque named profiles, incompatible signing. Rejection covers ancestors/descendants and runs before prompt or queue label.
- If `PlanPrivateWorkspace()` is unavailable, refuse before queue/async registration and before any writer request, with no fallback.
- Exclusions run before owned capture and before writer/check/live baselines, revision, and stale checks. Traversal prunes masked directories at entry and fails closed for symlink/hardlink/case/substitution/nested-mount/TOCTOU aliasing when unprovable. Masked-mode file reads and apply use fd-relative checks on Linux. Signing, network, limits, and no-parent-grants/services behaviour are retained.
- The child is independently isolated with no forwarded mask: it gets no parent workspace or grants, including absolute host paths reachable through rootfs. Copy omits original masked paths; there is no copy-then-hide step.
- Writer-created names are allowed privately: a private entry at a masked relative position is not the original masked path and is not treated as an escape or silently filtered; it is handled by proposal rejection below.
- Pre-read metadata validation retains ancestor identity via metadata and checks mask entries/ancestors by root-anchored queries without descending; unsafe ancestors fail closed. Checks reject candidate state touching a masked path.
- Before diff/apply, revalidate and reject the entire proposal if it touches a masked path (create/modify/delete/rename-into/replace, out-of-reservation, ancestor replacement), without flagging innocent siblings (`a/bc` vs `a/b`). A rejected proposal leaves the whole live tree unchanged, including safe changes in the same proposal.

## 5. Probe result, approved clarification, and test scope

The pre-code probe (pinned hisn 0.6.7 CLI, throwaway directory under the authorized test root, empty synthetic targets only) is a historical result, distinct from the approved clarification and from Section 6 test scope; under that clarification writer-created names are allowed privately, so the two `private_masked_*_creatable_and_listed=true` results are expected, not failures, and the final guarantees are those in Section 4.

```text
private_masks_initially_absent=true
live_absolute_paths_absent=true
unmasked_sibling_writable=true
private_masked_file_creatable_and_listed=true
private_masked_dir_creatable_and_listed=true
synthetic_live_targets_unchanged=true
```

Interpretation: private and live absolute masked paths were initially absent, an unmasked sibling was writable, private masked file and directory entries could be created and listed privately, and synthetic live targets were unchanged.

## 6. Tests

Scope uses empty fixtures only (empty masked `.env` and empty directory; no sentinel or masked content bytes).

Headless behaviour scope: real wiring `RunHeadlessApp` via `parallel_writer_behavior_test.go` `newRealHeadlessWriterApp`, scripted `httptest` model transport, scripted fake sandbox backend (does not prove the real hisn factory): (a) two truly concurrent disjoint writers succeed with masks; (b) original masked paths initially absent from the copy, with no original masked content read/listed; (c) masked-proposal rejection preserves the whole tree including safe changes; (d) prequeue refusal when the plan is unavailable (no async op, no writer request); (e) no-mask/synchronous golden.

I-1 real hisn integration scope: fake model only, sha-checked pinned hisn 0.6.7 under an authorized test root. It runs two concurrent writer sandboxes, invoking `newHisnExecutorWithOptions` with an injected test mask (`hisn.Options.Surface.Mask` populated with live absolute `.env` and directory paths, not the private factory stubbed). For each of the two writer sandboxes it requires a positive marker for both private-relative and live-absolute absence, and verifies unmasked edits land. No rerun outcome is claimed.

Command: `go test ./internal/wiring -run '^(TestParallelWriter|TestWriterV0827Goldens)' -count=1`.

Outstanding coverage (explicitly not claimed as run): structural seam recording zero opens/copies of masked paths; check-originated masked-change rejection. Normal config smoke via normal project load is not covered — the injected mask in I-1 is not config smoke.

## 7. Blocks, DO NOT ALTER, and follow-up

Block 1: inspection. Block 2: isolation/copy and rejection/apply together, with headless and pinned hisn 0.6.7 integration; admission policy wired to prevent the early unsafe read at historical l284. Block 3: user-facing prequeue refusal and role hint (actionable reason/remedy, no async op, no writer request, no fallback, no suggestion to remove the mask). Reviews at plan and final diff only, max two each, blocking findings only. Touched files: `internal/exec/capabilities.go`, `internal/exec/backend_executor.go`, `internal/exec/detached_executor.go` as needed, `internal/wiring/hisn_executor.go`, hisn backend/profile only if required, `internal/agent/writer_background.go`, `writer_workspace.go`, `writer_apply.go`, `writer.go` as needed, targeted tests, `docs/roles-writer.md` and `CHANGELOG.md` required, `README.md` conditional.

DO NOT ALTER / STOP: if copy would include an original masked path, the child would not be independently isolated with no forwarded mask, a live masked path would be writable, the plan would not open both sandbox types, a job would not refuse before queue when the plan is unavailable, or a masked-touching proposal would not be rejected entirely before diff/apply, stop — do not remove/weaken the guard, copy-then-hide, infer support from 0.6.7 alone, ship a refusal-only release, or suggest removing the mask. Private creation/listing of a masked relative name is not by itself a stop condition.

Follow-up: `docs/backlog.md`. Acceptance: Section 6 scope, no-mask/synchronous goldens unchanged, guard removed only with proven Block 2 propagation to Section 4, close-out docs updated.
