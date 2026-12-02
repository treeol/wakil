# master red after PR #48 — diagnosis and fix plan

Date: 2026-12-02. Branch: `fix/master-red-pr48` (from `origin/master` @ `1f3e02ab`).
Local `master` (72248bb) untouched. No release/tag in this session.

## 1. Verified findings

### 1.1 Preflight
- `git fetch`; `origin/master` = `1f3e02ab03f7bf4294d5cb81a340768dc21450eb`,
  parents `98c8a9c8` + `2bbb23dd` — the merge of PR #48
  ("deps: bump the go-minor-patch group with 3 updates").
- Failing CI run: **46903753702** (workflow CI, master @ 1f3e02ab) — job
  `test` failed; all other jobs green. Companion govulncheck run
  **46903753482** = success.
- Failing log excerpt (run 46903753702):
  ```
  test  test (with coverage)  2026-12-02T14:35:04.2330829Z --- FAIL: TestTUIPerfSummaryRealProgram (15.94s)
  test  test (with coverage)  2026-12-02T14:35:04.2331374Z     perf_e2e_test.go:37: TUI did not exit on /exit
  test  test (with coverage)  2026-12-02T14:35:04.2373176Z FAIL github.com/treeol/wakil/cmd/wakil 53.408s
  ```
- Last green master run before #48: **46893489826** (master @ `98c8a9c`,
  merge of PR #49). Its `test` job passed; `cmd/wakil` ran in all three
  invocations (`ok ... 34.527s` with coverage, `ok ... 32.759s` LC_ALL=C,
  `ok ... 60.402s` race). `TestTUIPerfSummaryRealProgram` is `!race`, so it
  ran in the two non-race passes.
- `git diff 1f3e02ab^1 1f3e02ab -- go.mod` (only go.mod/go.sum changed,
  18 insertions/18 deletions):
  | module | old | new |
  |---|---|---|
  | github.com/charmbracelet/x/ansi | v0.11.9 | v0.12.0 |
  | github.com/modelcontextprotocol/go-sdk | v1.8.0 | v1.9.0 |
  | golang.org/x/crypto | v0.58.0 | v0.59.0 |
  | golang.org/x/net | v0.60.0 | v0.62.0 |
  | golang.org/x/sync | v0.24.0 | v0.25.0 |
  | golang.org/x/text | v0.43.0 | v0.44.0 |
  bubbletea v1.3.10, lipgloss, x/term v0.48.0, x/sys v0.50.0: **unchanged**.
  The only TUI-adjacent bump is `x/ansi`; its 0.11.9→0.12.0 diff is
  parser parameter-limit handling (`parser_decode.go`: `paramsLen < len(p.params)`
  guards) plus tests — no exit/shutdown/input-path change.

### 1.2 Reproduction on testbed 192.168.1.213 (`scripts/remote_test.sh`, sequential, bounded)
- Isolated test, non-race, `-count=10`, same conditions:
  - `98c8a9c` (pre-#48): `ok github.com/treeol/wakil/cmd/wakil 4.896s` (rc 0)
  - `1f3e02ab` (post-#48): `ok github.com/treeol/wakil/cmd/wakil 4.907s` (rc 0)
  Both pass in isolation — the failure needs CI-runner load.
- Full non-race suite `./...` on the testbed:
  - `1f3e02ab`: `remote_test: go-test: remote rc=0`
  - `98c8a9c`: `remote_test: go-test: remote rc=0`
- Real binary in a pty on the testbed (built at `1f3e02ab`, fake OpenAI
  endpoint, `WAKIL_TUI_PERF=1`, send `/exit` after the placeholder appears):
  - 8/8 runs exited rc 0; `prompt_ready=111–129ms`; `/exit`→exit ≈ 14 ms;
    `tuiperf summary ...` present. This covers the normal fast-bootstrap
    path only. Per the documented design in `internal/tui/loading.go`, a
    user who types and presses Enter during a genuinely slow bootstrap
    (e.g. slow container start) has Enter dropped too — that is intended
    behaviour ("Enter is ignored … typed text is kept and moved into the
    real input at the swap"), not a regression from #48.

### 1.3 Root cause (proven, pre-existing)
- `internal/tui/loading.go:80-90`: the start-up `loadingModel` renders the
  normal view (including the `type a task…` placeholder) from the **first
  frame**, but for `tea.KeyMsg` it only handles ctrl+c/ctrl+d and forwards
  text to its own textarea — **Enter is ignored**. Input only becomes live
  when the async bootstrap completes and `swapFn` installs the real model
  (`cmd/wakil/main.go:337-414`, `440-545`).
- `cmd/wakil/perf_e2e_test.go:34` waits only for `waitScreen("type a task")`,
  which is already true on the loading model's first frame. Under CI load
  the bootstrap takes seconds, so `e.submit("/exit")` (type, 350 ms, Enter)
  lands while the loading model is still active: the text is kept, Enter is
  swallowed, and `waitExit(10s)` fails. The measured CI failure duration
  (15.94 s) is the harness's fixed timeout chain, not a bootstrap-time
  measurement: ~0.1 s to first frame + 0.35 s submit + 10 s waitExit, then
  cleanup `quit()`: 0.35 s `/quit` (appended to the unsubmitted `/exit`,
  so it cannot match) + 5 s waitExit, then the ctrl+c fallback (~0.1 s).
  The bootDelay repro fails at the same 15.94 s regardless of the 3 s
  delay, confirming the duration is the timeout chain. This is consistent
  with the mechanism; the CI screen tail (`┃ /exit` unsubmitted) is the
  direct attribution evidence.
- Deterministic proof with a temporary test using the harness's existing
  `bootDelay` hook (`e2eOpts.bootDelay`, 3 s) — same test body as
  `TestTUIPerfSummaryRealProgram`:
  - at `1f3e02ab`: `--- FAIL: TestZZRaceRepro (15.94s)`
  - at `98c8a9c`:  `--- FAIL: TestZZRaceRepro (15.94s)`
  Identical at both commits ⇒ the dependency bump did **not** cause this;
  the race predates #48 and is exposed by CI timing. Temporary tests were
  reverted (`git revert`), branch carries no debug code.
- Conclusion: Step 2 branch "both pass/fail equally" → timing/environment.
  Fix class **C (test synchronisation)**, not a dependency pin or revert.
  The bump is not the mechanism (identical deterministic failure at both
  commits); #48 only changed CI timing enough to expose a pre-existing
  race. The x/ansi 0.11.9→0.12.0 diff is parser parameter-limit handling
  only.

### 1.4 Why not the existing `waitProbes` signal
`e2e.waitProbes` waits for the fake server's GET /props counter, which is
incremented by `RunDeferredStartup` — and that is called from the **real**
model's first `WindowSizeMsg` handler (`internal/tui/tui.go:889`). The
loading model only forwards `WindowSizeMsg` to the real model inside
`swap` (`internal/tui/loading.go:116-118`), so /props is indeed a
post-swap signal. It is rejected for this test because it couples the
perf test to the context-limit probe path (endpoint kind `openai`,
`internal/agent/ctxlimit.go`), which is unrelated to what the test
measures and can change independently (e.g. a different probe, a cached
limit, or a non-openai endpoint). A direct `onSwap` hook is the exact
signal: "the real model is installed and the next key belongs to it".

## 2. Touched paths

- `cmd/wakil/main.go` — `tuiHooks`: add an `onSwap func()` test hook, called
  in `swapFn` immediately before the real model is returned (after
  `SubscribeLive`/`StartEventPump`, before `return model, model.Init()`).
  Production leaves it nil; no behaviour change.
- `cmd/wakil/e2e_harness_test.go` — `e2e`: add a `ready chan struct{}`
  (closed exactly once via `sync.Once`) set from the `onSwap` hook; add
  `waitReady(timeout)` selecting on `ready`, `e.exited` (fail fast with the
  screen tail if bootstrap errored before the swap), and the timeout.
  `submit` after `waitReady` is ordered after the model swap: `swapFn` runs
  on the Bubble Tea event-loop goroutine inside `loadingModel.Update`, and
  Bubble Tea does not dispatch the next input message until that Update
  returns the real model. The hook fires before `return model,
  model.Init()`, which is the desired order (the real model's Init/first
  WindowSizeMsg runs before the test's key).
- `cmd/wakil/perf_e2e_test.go` — replace the placeholder-only wait with
  `waitScreen("type a task", …)` + `waitReady(…)`. No assertion weakened;
  timeouts unchanged.
- Regression test (new, `cmd/wakil/perf_e2e_test.go`): a slow-bootstrap
  variant using `e2eOpts{bootDelay: 3s}` that (a) asserts `ready` is NOT
  yet closed when `waitScreen("type a task")` returns — proving the test
  exercises the loading window, not a vacuous pass — then (b) waits for
  ready, sends `/exit`, and requires exit. Fails with the old
  synchronisation, passes with the new one. 3 s comfortably exceeds the
  ~0.45 s (100 ms WindowSizeMsg + 350 ms submit) needed for determinism.

## 3. Blocks (each with tests, one signed commit per block)

- **Block 1 — regression test + harness sync.** Add the slow-boot
  regression test with the *current* (placeholder-only) synchronisation
  and show it fails on the testbed (expected 15.94 s failure). Then add
  the `onSwap` hook + `waitReady` and switch the test to it; show the same
  test passes. The committed state is green; the red evidence is the
  recorded testbed run in the commit message (a committed state never
  shows red, which is the point of a regression test).
- **Block 2 — perf test synchronisation.** Switch
  `TestTUIPerfSummaryRealProgram` to `waitReady`; keep all assertions.
  Verify on testbed: `-run '^TestTUIPerfSummaryRealProgram$' -count=10`
  green, plus the new regression test `-count=10` green.
- **Block 3 — gates on testbed (sequential):** full non-race `./...` once;
  then G3b (`internal/tui internal/store internal/memory
  internal/sessionhistory`, `-race -count=5`, 30m/2100s). Then local
  `gofmt -l`, `go vet ./...`, `go build ./...`.

## 4. Open risks
- The 20 s `waitScreen` and 10 s `waitExit` timeouts stay; `waitReady`
  uses the same 20 s budget (worst case 20 s + 20 s only if both waits
  time out, which fails the test anyway). A bootstrap slower than the
  budget still fails — a genuine hang/very-slow-start signal, not hidden.
- Other e2e tests share the same latent pattern: `e2eReady` (defined in
  `e2e_grant_more_test.go`) waits `waitScreen("type a task")` then
  `waitKind(SessionCreated)`, but the session is created inside
  `BootstrapTUI` *before* `swapFn`, so `waitKind` does not prove the real
  model is installed — those tests are racy with a longer fuse, not safe.
  Follow-up (out of scope here, no observed failure): migrate `e2eReady`
  to `waitReady`. Tests that deliberately type during loading
  (`e2e_startup_screen_test.go`) must keep the old behaviour.
- `onSwap` is a test hook in the existing `tuiHooks` struct; production
  path is unchanged (nil hook). Contract: nil-guarded, non-blocking
  (channel close via `sync.Once`), never calls `t.Fatal`, runs on the
  Bubble Tea event-loop goroutine. The error path in `swapFn` returns
  before the hook; `waitReady` covers that via `e.exited`.
- CI-runner timing cannot be reproduced on the testbed; the deterministic
  `bootDelay` regression test is the guard that the race stays fixed.
  Acceptance is the regression test plus several green master CI runs
  after merge, not `-count=10` on the testbed alone (that machine never
  reproduced the CI failure).
