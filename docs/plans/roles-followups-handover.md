# Roles follow-ups handover

Stopped after Block 5b under the two-context-collapse rule. Branch: `feat/roles-followups`. No push, PR, merge, tag, release, or final gates. Unrelated untracked files were left alone.

## Done

| Commit | Work |
| --- | --- |
| `e2ae73c3399cecdd2c54198020fe09b43667455a` | Block A: protective commit for the existing private executor work |
| `b3dc9b4f829a09b4f8e077ae1b6567e1e3fb9475` | Block A: Continuation audit in `roles-followups.md` |
| `384337a1658bc5ec25632a677ec131448f4ace2c` | Pricing fixture mirrors the production client URL |
| `dbd3244f38ecab3d3ea5a8273ab6a03ead105033` | Block 5b: isolated background writer jobs, ownership, serial checks, checked publication, revision by job ID, and status/cost reporting; config and writer docs updated |

The pricing fixture was unrealistic: both main constructors (`internal/wiring/headless.go:295`, `internal/wiring/conversation_manager.go:250`) use `internal/wiring/bootstrap.go:121–126`, which copies `Config.ActiveEndpoint()` into `client.BaseURL`. Without named endpoints, `internal/config/config.go:2805–2818,2913–2922` resolves the legacy endpoint; runtime switching updates both (`internal/agent/commands.go:114–133`). Subagents resolve named or inherited endpoints (`internal/agent/subagent.go:1079–1132,1442–1467`); reader and writer constructors copy the resolved view URL (`internal/agent/reader.go:320–357`, `internal/agent/writer.go:633–700`, line ranges at the pricing investigation). No production pricing code changed.

## Proven (raw excerpts)

Pricing, before the fixture fix:

```text
=== RUN   TestRecordInferenceCost_DirectOpenRouterEndpoint
    fetched_pricing_test.go:138: direct OR endpoint: Priced=false CostUSD=0, want Priced=true 3.0
--- FAIL: TestRecordInferenceCost_DirectOpenRouterEndpoint (0.00s)
FAIL
FAIL	github.com/treeol/wakil/internal/agent	0.023s
FAIL
```

Pricing, after the fixture fix (targeted test, then full agent package):

```text
=== RUN   TestRecordInferenceCost_DirectOpenRouterEndpoint
--- PASS: TestRecordInferenceCost_DirectOpenRouterEndpoint (0.00s)
PASS
ok  	github.com/treeol/wakil/internal/agent	0.024s
ok  	github.com/treeol/wakil/internal/agent	178.446s
```

On `.213`, the failing-first rollback baseline exposed both in-flight changes to the main tree:

```text
live owned.txt changed before writer abort: "candidate\n", <nil>
live unowned.txt changed before writer abort: "must not reach main\n", <nil>
--- FAIL: TestParallelWriterHisnRollback (0.37s)
--- PASS: TestParallelWriterHisnPrivateWorkspace (0.16s)
FAIL	github.com/treeol/wakil/internal/wiring	0.557s
```

On `.213`, the isolated implementation candidate (not the exact final commit), with the adjusted cleanup test and SHA-checked pinned hisn:

```text
Block 5b exact worktree candidate base 384337a1658bc5ec25632a677ec131448f4ace2c in /home/valon/wakil/pw-RxIrxs
/home/valon/wakil/bin/hisn-0.6.7: OK
=== RUN   TestParallelWriterHisnRollback
--- PASS: TestParallelWriterHisnRollback (0.16s)
=== RUN   TestParallelWriterHisnPolicy
=== RUN   TestParallelWriterHisnPolicy/named_profile
=== RUN   TestParallelWriterHisnPolicy/mask
--- PASS: TestParallelWriterHisnPolicy (0.00s)
    --- PASS: TestParallelWriterHisnPolicy/named_profile (0.00s)
    --- PASS: TestParallelWriterHisnPolicy/mask (0.00s)
=== RUN   TestParallelWriterHisnPrivateWorkspace
--- PASS: TestParallelWriterHisnPrivateWorkspace (0.15s)
PASS
ok  	github.com/treeol/wakil/internal/wiring	0.329s
```

## Not proven / process deviations

- The `.213` candidate run preceded minor final test and TUI edits. It is not exact-head evidence. The failure and success paths ran sequentially after a capacity rejection; simultaneous failure alongside success was not proven. Cancellation, approval revocation, stale files, and rollback recovery need dedicated failure-injection evidence.
- The live `/model writer off` issue remains open. Scripted tests passed for idle, main in flight, writer in flight, and after writer failure; only an affected live session can establish whether main gets direct `write_file` and `edit_file` back.
- Carry forward these rule breaks: the writer model was used before the model-call rule was clarified; some previous changes landed before their regression tests were shown failing. In this continuation, the disjoint-writer regression was shown failing first, but the added capacity/revision and serialized-check assertions were not individually shown failing first.
- Blocks 6–8, the exact rubin smoke/full commands, final local suites, host verification, final Mashūra review, push, and GitHub signature verification are pending.

## Next

Read the committed plan and revalidate branch/worktree state. Close the missing Block 5b acceptance evidence with scripted real-headless tests and only the permitted pinned-hisn checks on `.213`. Then start Block 6 with a failing real-headless JSON test for direct-edit metrics and a writer-arm script self-test. Continue with Blocks 7 and 8 and the final sequence in `roles-followups.md` and the original task. No live model runs; no push or final gates between blocks.

## Continuation 2

- **Committed at intake:** `feat/roles-followups` was at `3055d6a7c71f4f01faebfa8b3a7a5bf4f508c954`, with no configured upstream. `git log --show-signature --oneline -20` reported a good local signature for the plan, Blocks 1–5, the writer-off tests, the 5b amendment and WIP, the continuation audit, the pricing fixture, the 5b implementation and the handover. `git status --short` showed only unrelated untracked files; no WIP commit was needed. Local signature verification does not establish GitHub verification.
- **Re-proven at intake HEAD:** `go test ./internal/agent ./internal/wiring -run '^(TestRolesGolden(Request|ResultJSON)Unset|TestWriterIntegration_OffRestoresMainWriteTools|TestRecordInferenceCost_DirectOpenRouterEndpoint)$' -count=1 -v` passed. Both roles-off goldens, the pricing fixture, and all four scripted writer-off cases passed. The reported live `/model writer off` bug remains open.
- **Left:** exact-HEAD pinned-hisn evidence on `.213`, concurrent failure/success isolation, failing-first evidence for capacity/revision/serialized checks, and synchronous-path confirmation in Block 5b; then Blocks 6–8 and final gates. The earlier candidate `.213` run is not exact-commit proof. The carried model-call and failing-first deviations above still apply.

## Stop after Block 6 (second context collapse)

The Block 5b acceptance gaps listed in Continuation 2 are now closed. On `.213`, the three pinned-hisn tests passed on a Git archive of exact commit `b86c6cd183f402477b0c130b7c75599bff50a989` (the audit-only commit above the 5b implementation):

```text
Exact source commit: b86c6cd183f402477b0c130b7c75599bff50a989
/home/valon/wakil/bin/hisn-0.6.7: OK
go version go1.27.4 linux/amd64
=== RUN   TestParallelWriterHisnRollback
--- PASS: TestParallelWriterHisnRollback (0.17s)
=== RUN   TestParallelWriterHisnPolicy
=== RUN   TestParallelWriterHisnPolicy/named_profile
=== RUN   TestParallelWriterHisnPolicy/mask
--- PASS: TestParallelWriterHisnPolicy (0.00s)
    --- PASS: TestParallelWriterHisnPolicy/named_profile (0.00s)
    --- PASS: TestParallelWriterHisnPolicy/mask (0.00s)
=== RUN   TestParallelWriterHisnPrivateWorkspace
--- PASS: TestParallelWriterHisnPrivateWorkspace (0.15s)
PASS
ok  	github.com/treeol/wakil/internal/wiring	0.347s
```

- **Block 5b gap tests** (`32819544cc4940883040a96844418fa86fef64ae`): real headless with scripted models proved concurrent failure isolation and the synchronous path with `background` absent. Deliberately publishing the failed writer's changes leaked `failed.txt`; the restored code left only `accepted.txt`. Independently breaking capacity, job-ID revision, check serialization, and mode selection made each relevant test fail. All mutations were restored and the targeted tests, roles-off goldens, and full `internal/wiring` package passed.
- **Block 6** (`e21c8dee21dc827ccff6fe16a156cee7dde2fd30`): four A/B arms, named role endpoints, a checked multi-file writer fixture, writer/revision/direct-edit/background-job metrics and subagent cost. A missing direct-edit metric failed the scripted real-headless test; missing four-arm projection failed the script self-test. Both passed after implementation, as did the full `internal/agent` and `internal/wiring` packages, config-doc consistency and shell syntax. `docs/roles-reader.md` documents the harness. No live benchmark or model call was made.

On rubin, run from this checkout. Set `WAKIL_BIN` to the branch-built executable, `AB_BUDGET_USD` to the intended budget, and the model/endpoint variables to your choices (endpoint names from your config):

```sh
scripts/ab-roles.sh --wakil "$WAKIL_BIN" --budget "$AB_BUDGET_USD" --reader-model "$READER_MODEL" --writer-model "$WRITER_MODEL" --reader-endpoint "$READER_ENDPOINT" --writer-endpoint "$WRITER_ENDPOINT" --smoke
scripts/ab-roles.sh --wakil "$WAKIL_BIN" --budget "$AB_BUDGET_USD" --reader-model "$READER_MODEL" --writer-model "$WRITER_MODEL" --reader-endpoint "$READER_ENDPOINT" --writer-endpoint "$WRITER_ENDPOINT"
```

Resume with **Block 7**, then **Block 8**, then the final gates in the original task. No final vet/format/full suites, host verification, full-diff Mashūra, push, or GitHub signature check has run. The live `/model writer off` bug is still open despite four passing scripted cases; the earlier model-call and failing-first deviations are still part of the final report.
