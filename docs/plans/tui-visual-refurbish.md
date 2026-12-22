# TUI Visual Refurbish — Concept C: "Warm Obsidian & Sand Notebook"

Status: implemented (through Amendment B). Branch: `feat/tui-visual-refurbish`, baselined at
commit `35d4eed8`. Scope: a visual-only refurbish of the Bubble Tea TUI in
`internal/tui/` — theme tokens, a persistent 1-row logo header, borderless
prompts with tree-connected activity in simple mode, in-place approval
collapse, a compact status line, and a hairline composer — plus the unit and
screen-harness tests that pin every layout invariant it touches. No new
config keys, flags, env vars, proto/event fields, or dependencies.

## Objective and Motivation

Make the TUI read as a clean, non-boxed, warm terminal notebook — "Warm
Obsidian & Sand Notebook" (Concept C) — with an elegant hierarchy instead of
chrome fighting for attention:

- **Identity stays present but quiet.** Today the logo is a splash that is
  dismissed by the first keystroke (`splashGone`, `splashShowing()` in
  `tui_view.go`) and never seen again. A persistent 1-row header keeps the
  feather wordmark on screen at notebook-page cost: one row.
- **Turns stop being boxes.** Every turn-pair is currently wrapped in a
  rounded lipgloss border (`styleTurnBox`, `turnBoxBorderW = 2` in
  `tui_view.go`/`tui.go`), and the conversation/input panes pay for hidden
  borders. In simple mode the box becomes a borderless `▍` user bar and
  subordinate, tree-connected activity lines — structure from indentation
  and glyphs, not rectangles.
- **Approvals stop accumulating transcript debris.** A pending approval
  currently appends a multi-line confirm block *and* a separate
  `[approved]`/`[declined]` line. Collapsing the block in place to one line
  on answer keeps the record without the clutter.
- **The status line stops reflowing itself off-screen.** Explicit
  `reader:`/`writer:`/`sub:` segments crowd out the ctx gauge and flip the
  status zone between 1 and 2 rows (`flowSegmentsN`). A compact `+N roles`
  segment preserves the count at a glance; the info expansion keeps detail.
- **The composer becomes a hairline, not a slab.** The thick `┃` prompt bar
  is replaced by a sand `❯` prompt at the same 2-column budget.

Warmth comes from the palette (obsidian surfaces, sand/amber accents, clay
for danger, sage for success) applied through semantic tokens, so future
restyles touch one file. Elegant hierarchy means: assistant text is the
bright primary, user prompts and activity are sand/dim secondaries, chrome
(header, status, composer) is the quietest layer.

Non-goals: no behaviour, protocol, persistence, or keybinding changes; debug
output mode keeps its current boxed layout (only shared token colours move);
no light-terminal theme (tokens must merely stay legible on both dark and
light terminal backgrounds — the TUI paints no full-screen background, the
splash sprite is transparent).

## Baseline State & Verified Invariants

Verified at commit `35d4eed8` on branch `feat/tui-visual-refurbish` by
reading the code; line numbers are anchors to re-grep, not to trust blindly.

| Invariant | Where | Contract |
|---|---|---|
| Branch / commit | `git branch --show-current`, `git rev-parse --short HEAD` | `feat/tui-visual-refurbish` @ `35d4eed8` |
| `borderW = 2`, `borderH = 2` | `tui.go` layout constants (~L91–96) | A 1-cell border costs 2 cols / 2 rows; hidden borders (`styleConvBorder`, `styleInputBorder` in `tui_view.go`) occupy the same cells blank, so every layout calculation stays correct |
| `promptBarW = 2`, `textareaChromeW = borderW + promptBarW` | `tui.go` (~L101–109) | Textarea width is `m.width - textareaChromeW - promptBarW` in `reflow()`/`reflowResize()`; the prompt bar is drawn by `renderInputRows()`, textarea's own `Prompt` is empty |
| `sizesWithStatusHeight(statusH int)` | `tui.go` (~L2768) | `inputOuterH = ta.Height() + borderH + statusH`; `topOuterH = height − inputOuterH − completionHeight() − tabH` (floored at 1); `vpH = topOuterH − borderH` (floored at 1); `vpW = width − borderW` (floored at 1). `sizes()` wraps it with `effectiveStatusRows()`; `View()` calls it directly with `len(statusZone)` |
| Mouse coordinate math `msg.Y - 1` | `tui_select.go` `mouseToContent`/`clampToContent` (~L440–482) | Conversation pane is the topmost section: screen rows `1..vpH` are content (row 0 is the top border), so `row = (y - 1) − bottomPad(vpH) + contentYOffset()`, cols `1..vpW` → `col = x - 1`. Any row inserted above the pane must move this offset in lockstep (see Risks) |
| Tab-bar hit test | `tui_select.go` `handleMouse` (~L105) | Bottom-anchored: `msg.Y == m.height - 1`; unaffected by a top header because sections always sum to exactly `m.height` |
| Selection spaces | `tui_select.go` | `contentYOffset()`/`windowLo` keep selection in plainLines space during a drag; `plainLines` vs `plainLinesNoBox` mirrors feed `rowToNoBoxPair` and `selectedText` (with/without box borders → column adjustment) |
| Turn boxes | `tui.go` `refreshViewport` (~L2374–2455), `tui_view.go` `styleTurnBox` | Items grouped into turn-pairs at each `iUser`; each group rendered at `innerW = w − turnBoxBorderW` inside a rounded border; dim `─` separator (60% of `innerW`, cap 40) between prompt and response; live tail boxed the same way |
| Simple mode already wired | `tui.go` (~L2375, 2480, 2712), `ledger.go` | `hideDiag` hides non-ledger `iDiag`; `renderLedger`/`renderLiveLedgerTail` render grouped activity; item cache keys on `cacheW` + `cacheMode`. This plan restyles that path; it does not rewire output modes (see `docs/plans/tui-simple-phase-ledger.md`) |
| Splash logo | `splash.go`, `tui_view.go` `renderSplash` | Embedded `splash/logo.png` rendered as braille truecolor at fixed `splashCols = 44` × `splashRows = 20`; `pickSplashLogo` requires truecolor + fit, else wordmark/figlet fallback. Sprite cache keyed `{cols, cellRows}` |
| Status segments (test contract) | `tui_view.go` `statusSegments`/`statusLineInput`; `tui_status_test.go` `statusSegTexts`; `roles_status_test.go` | Pure-function segments: `reader:<model>`, `reader:<endpoint>:<model>`, `writer:…` shown/hidden rules (reader hidden when equal to main model or off; writer shown whenever set). Tests assert these strings directly — compaction must not break them by default |
| Approval flow | `tui_events.go` (~L587–621), `tui.go` `handleKey` confirm gate (~L1282), `tui_msgs.go` `fmtConfirmBlock` | `KindApprovalRequested` parks `stateConfirm` + `pendApproval`, appends the confirm block as an `iSys` item; key answers append a second `iSys` note; `KindApprovalResolved` clears matching `pendApproval` only |
| Startup notes | `tui.go` `Init` (~L863), `tui_events.go` (~L50–73) | `ConsumeStartupNote()` → `startupNoteMsg`, suppressed while the splash shows with no items and no turn; deferred-startup note becomes a dim `iSys` item |
| AltScreen accounting | `tui_view.go` `view()` (~L263–400), `reflowIfStatusHeightChanged` (~30 call sites) | `View()` sections (conversation, completion, status, input, tab bar) always sum to `m.height`; status-height flips must reflow or the AltScreen overflows by a row |

## Step-by-Step Implementation Specifications

### 1. Semantic Theme Tokens & Warm Feather Logo

Files: `internal/tui/theme.go` (new), `internal/tui/splash.go`,
`scripts/gen_splash_logo.py`. Supporting: `internal/tui/tui_view.go` (existing
literal colours migrate to tokens only on surfaces touched by later steps).

**Theme tokens (`theme.go`).** One semantic token table, no behaviour:

| Token | Value (hex) | Replaces / use |
|---|---|---|
| `tokenHairline` | `#3E362E` | Box borders/separators in debug mode (`"238"`/`"237"` today) |
| `tokenSand` | `#D9C7AC` | Wordmark, `❯` prompt, user-bar accent |
| `tokenAmber` | `#E8A33D` | Busy/state (`styleState`, `"214"` today), running tool |
| `tokenPaper` | `#EDE6DA` | Assistant streaming text (`"252"` today) |
| `tokenTextDim` | `#8A7D6B` | `dim2()` (`"240"` today), inactive tabs, ledger lines |
| `tokenTextFaint` | `#5C5348` | Retired chrome, divider `┊` |
| `tokenSuccess` | `#9DBE8C` | `styleOK` (`"2"` today), flash |
| `tokenClay` | `#E06A4F` | `styleErr` (`"1"`), `AUTO` (`"196"`), composer AUTO state |
| `tokenUser` | `#E0B36A` | User prompt text/bar (today plain `"33"`) |

Rules: tokens are `lipgloss.Color` values (hex strings degrade to the nearest
256/ANSI colour under `termenv` profile detection — never emit raw SGR like
the selection highlight does); expose prebuilt `lipgloss.Style` vars where a
surface needs one (`styleState`, `styleOK`/`styleErr` bodies) so per-frame
code does not allocate styles repeatedly (frame-cost regression budgets in
`frame_cost_regression_test.go` apply). Target dark terminals primarily while
ensuring distinguishable ANSI-16 degradation. Every token has an active production
consumer; no speculative unused tokens are defined (`tokenInk` removed). No runtime
theme switch, no config key.

**Warm Feather Logo (`splash.go`, `gen_splash_logo.py`).** Keep the asset
pipeline: `assets/wakil-logo.png` → (crop to alpha bbox, downscale to 384 px
wide, LANCZOS — script already does this) → `internal/tui/splash/logo.png`,
embedded via the existing `//go:embed` in `splash.go`. Extend the generator
job to remap the feather artwork onto the sand→amber gradient
(luminance-driven, alpha preserved exactly; transparent background lets the
terminal show through, as today). Pixel detail matters at braille scale:
`renderBrailleSprite` averages opaque pixels per dot with
`brailleOnCoverage = 0.4`, so thin barbs must stay above ~40% coverage after
downscale — verify with `splash_dump_test.go` output, not by eye on the PNG.
Keep `splashCols`/`splashRows` (44×20) unless the aspect ratio changes; if
it does, update both constants and `splash_test.go` in the same commit, and
keep the fallback ladder in `renderSplash`: sprite → plain `wakīl` wordmark
(too narrow) → figlet art (no truecolor/too short).

### 2. Persistent 1-Row Top Logo Header & Startup Notice Condensation

Files: `tui_view.go`, `tui_events.go`, `tui.go`. Companion (coordinate
safety, see Risks): `tui_select.go` mapping functions and their tests.

**Header.** Add one `headerRows()` helper in `tui_view.go` (1 when not
`compact()` and `!m.splashShowing()`, else 0) as the single source of truth.
When `splashShowing() == true`, row 0 does NOT show the header, avoiding
duplicate braille feather / wordmark displays on fresh boot. When active,
`view()` prepends a 1-row header section: a clean glyph `⟡` in `tokenAmber`
followed by the `wakīl` wordmark in `tokenSand`, left-aligned, truncated with
`ansi.Truncate` to `m.width` (falling back to plain text without truecolor).
No busy status pills are duplicated here.

Layout: `sizesWithStatusHeight` in `tui.go` subtracts `headerRows()` from
`topOuterH` so sections still sum to exactly `m.height`. To prevent AltScreen
overflow at tiny terminal heights, `headerRows()` returns 0 whenever
`m.height < compactMinH` (flooring at compact mode).

**Coordinate lockstep.** Because the pane is no longer the first section when
the header is active, `mouseToContent`/`clampToContent` in `tui_select.go` change
their screen→content offset from baseline `msg.Y - 1` to `msg.Y - 1 - headerRows()`
and their bounds from `y ∈ [1, vpH]` to `y ∈ [1 + headerRows(), vpH + headerRows()]`.
`bottomPad`, `contentYOffset()`, and the tab-bar test (`msg.Y == m.height - 1`,
bottom-anchored) are untouched. A press on the header row itself returns
`in = false` (no selection starts).

**Startup notice condensation.** In `tui_events.go`, startup notes are stored
unmodified in `convItem.text`. Condensation into a single line (` · ` separated,
truncated with `…` via `ansi.Truncate`) occurs strictly at **render time** in
`renderItem` using the actual current inner width. This guarantees widening the
terminal restores the full text, avoids pre-sizing truncation bugs, and preserves
underlying notice fidelity.

### 3. Borderless ▍ User Prompts & Tree-Connected Turn Activity in OutputModeSimple

Files: `tui.go` (`refreshViewport`, `renderItem`), `ledger.go`
(`renderLedger`, `renderLiveLedgerTail`).

Scope gate: `m.outputMode == config.OutputModeSimple` only. Debug mode is
byte-identical (rounded `styleTurnBox`, `─` separator, existing colours
except token substitutions from Step 1).

**User prompt.** In simple mode the `iUser` case of `renderItem` prefixes the
wrapped prompt with `▍ ` in `tokenUser`; continuation lines produced by
`wrapAnsi` are aligned under the text column (`▍ ` on line 1, two spaces on
lines 2+), so the bar reads as a notebook margin rule. Account for the
2-column prefix in the wrap width (`w − 2` for content) so wrapped lines
never exceed `w` — the item cache already keys on `innerW` + `cacheMode`,
and simple mode now renders at full `w` instead of `w − turnBoxBorderW`
(update the `innerW` computation in `refreshViewport`'s simple branch;
toggling mode already sets `prefixDirty`).

**Borderless groups.** In simple mode `refreshViewport` skips
`styleTurnBox` for both committed groups and the streaming tail: content is
written straight into `sb` at full width, groups separated by one blank
line. The dim `─` separator between prompt and response is dropped (the
`▍` bar plus indentation carries the hierarchy).

**Tree-connected activity.** In `OutputModeSimple`, `ledger.go` decorates
logical activity entries (not flat post-wrap lines) into a unified tree:
- Single logical entry (1 line): prefix with `  └─ `
- Multi-entry list: first entry first line `  ├─ `, intermediate entries `  ├─ `,
  last entry first line `  └─ `
- Continuation lines of an entry (if wrapped): indent under the entry's branch:
  `  │  ` for intermediate entries, `     ` for the last entry.
- Error snippets: indent with 2 extra spaces under the corresponding branch
  (`  │    <snippet>` under intermediate, `       <snippet>` under last).
- Narrow-width clamping: wrap at `max(1, w - 5)` for content, and omit branch
  decorations gracefully when `w < 6` without panic or overflow.
- Seam between committed ledger and live tail: when a live tail is running below
  a committed ledger, the committed ledger leaves its last entry open with `  ├─ `
  so the live tail attaches as the final `  └─ ` line of that turn.

**Copy/selection mirrors & column mapping.**
Crucial correctness fix (P0): `plainLines` (displayed with `▍ ` or tree prefixes)
and `plainLinesNoBox` (clean content for copy) must NOT rely on heuristic string-prefix
stripping post-assembly (which eats real code/tree blocks starting with `│`, `├─`, `▍`).
Instead:
- The renderer constructs both mirrors simultaneously: `plainSB` receives the
  undecorated text while `sb` receives the decorated text.
- To prevent 2-3 column offset drift when copying partial selections, `tuiModel`
  records the per-row gutter display width (or in `OutputModeSimple`, `selectedText`
  translates selection start/end columns using the known per-row prefix width of
  that row: 2 cols for `iUser`, 3-5 cols for ledger lines, 0 for assistant prose/code).
- Both mirrors have identical row counts in simple mode (`len(plainLines) == len(plainLinesNoBox)`),
  and column slicing clamps to `[0, len(runes)]` after subtracting the row's gutter width.
- Debug mode's boxed border detection (`len(plainLines) != len(plainLinesNoBox)`)
  remains 100% intact and unchanged.

### 4. In-Place 1-Line Approval Collapse

Files: `tui.go` (confirm gate in `handleKey`, `pendingApprovalState`),
`tui_events.go` (`KindApprovalRequested`/`KindApprovalResolved`),
`tui_msgs.go` (`fmtConfirmBlock`, new `fmtConfirmCollapsed`).

Today: confirm block (5 lines, `fmtConfirmBlock`) is appended as an `iSys`
item, then the answer appends a second `iSys` note-item (`[approved]`,
`[reads allowed for this session]`, `[<tool> granted for this session]`,
`[declined]`, `[declined + cancelled]`). While pending, the block stays
full-detail so the user sees exactly what is requested.

Collapse mechanics (P0):
- `pendingApprovalState` stores `approvalID string` and `targetHeadline string`.
- On resolution (via local key `y`/`n`/`a`/`g`/`esc`/`ctrl+c` or external
  `KindApprovalResolved`), search backwards from the end of `*m.items` for the
  matching `iSys` item that represents this pending approval (matching item
  content or explicit `approvalID` tag).
- If the target item is found: replace its text in place with
  `fmtConfirmCollapsed(headline, outcomeLabel, innerW)`.
  Outcome labels:
  - Local `y` / External success: `[approved]`
  - Local `a`: `[reads allowed for this session]`
  - Local `g`: `[granted for this session]`
  - Local `n` / `esc` / External decline: `[declined]` (includes brief reason if present)
  - Local `ctrl+c`: `[declined + cancelled]`
- Width & Auditability: `fmtConfirmCollapsed` truncates headline and reason at
  render time to fit `innerW` on exactly one line, using `ansi.Truncate` (e.g.
  `  ├─ ⚡ <headline> [approved]`), while preserving the full tool name and
  untruncated headline in `convItem.text` for audit recovery and resize reflows.
- Stale resolution guards: if `approvalID` does not match, or if the item is
  missing (e.g. after `/clear`), no mutation occurs.
- Render cache invalidation: clears `item.cache`, sets `m.prefixDirty = true`,
  and refreshes the viewport cleanly without stale row artifacts.

### 5. Compact (+N roles) Status Line & Hairline ❯ Composer

Files: `tui_view.go` (`statusSegments`, `toolActivityRow`, `renderInputRows`),
`tui.go` (`statusLineInput`/`buildStatusInput`, layout constants).

**Compact roles.** Add `rolesCompact bool` to `statusLineInput` (zero value
`false`). `buildStatusInput` sets it when the number of role segments that
would render is ≥ 2, counting exactly the segments `statusSegments` would
emit today: submodel (non-empty and ≠ main), reader (non-empty and ≠ main,
endpoint-qualified), writer (non-empty — preserving today's asymmetry that
writer is not hidden when equal to main). `runningWriters` stay explicit
(live, actionable) and are not counted. When `rolesCompact` is set,
`statusSegments` emits one dim segment `+N roles` at the position of the
first role segment and omits the individual `sub:`/`reader:`/`writer:`
segments. When the info expansion is active (`infoPanel.active`, 4-row
budget), never compact — full role segments appear there.

Compatibility is the design constraint: `roles_status_test.go` and
`tui_status_test.go` construct `statusLineInput` directly via
`statusSegTexts`, so the zero-value default keeps every existing assertion
(`reader:cheap-reader`, `writer:cloud:wmodel`, hidden-when-off/same) passing
**unmodified**. Only the production `buildStatusInput` path compacts.

**Hairline composer.** `renderInputRows` replaces the thick bar
(`lipgloss.ThickBorder().Left` = `┃`) with `❯ ` — first textarea row in
`tokenSand`, continuation rows aligned with two spaces so the text column
never shifts. AUTO state recolours the glyph to `tokenClay` (today `196` red
vs grey `"7"`). Width budget is unchanged: `promptBarW = 2` (`❯` is one
display column + one space), so `textareaChromeW`, textarea width math, and
`compact_test.go`'s `inputRows() + borderH` accounting are untouched. No
hairline rule row is added above the composer — a rule would cost a layout
row; the hidden input border (`borderH`) already budgets the space.

### 6. Comprehensive Unit & Screen Harness Tests

Files: `internal/tui/` (new `theme_test.go`, `visual_refurbish_test.go`;
extend `splash_test.go`, `tui_select_test.go`, `startup_screen_test.go`,
`output_mode_ledger_test.go`, `tui_status_test.go`/`roles_status_test.go` as
noted). Drive behaviour through the existing seams: `newTestTUI`/`step`/
`evt`/`fakeFacade` model tests and the real-program `screenHarness`
(`newScreenHarness`, `screenLines()`, `screenGridNow()`) for pixel-level
assertions — raw `MouseMsg`-to-`Update` tests are known-broken (see
`select_raw_test.go`); mouse cases go through the harness `Send` path.

- **Theme/logo:** every token non-empty and pairwise distinct where
  semantic distance matters; `pickSplashLogo` still gates on fit/truecolor;
  dumped sprite dimensions match `splashCols`×`splashRows`; header feather
  render is non-empty at chosen size and falls back to the wordmark without
  truecolor.
- **Header & AltScreen (screen harness):** at 80×24, 120×40, 60×18
  (compact boundary), and degenerate sizes (e.g. 20×5, width ≤ `borderW`),
  rendered frame height == `m.height` (modulo the pre-existing ≥1 floors),
  row 0 contains `wakīl` when not compact and does not when compact,
  splash still shows on fresh start and dismisses on first keystroke.
- **Mouse hit-test (pixel-perfect):** press just inside the pane's first
  content row maps to content row 0 with and without the header; press on
  the header row starts no selection; drag-copy via the harness returns the
  visually selected lines; tab-bar click at `m.height − 1` still switches/
  closes tabs with the header present.
- **Startup condensation:** multi-line note → exactly one `iSys` item, one
  physical line at test width, `…`-truncated; suppression behind the splash
  preserved (`startup_screen_test.go`, `async_notice_screen_test.go` green).
- **Borderless simple mode:** `▍` prefix present, no `╭╮╰╯` box glyphs in
  simple mode, still boxed in debug; ledger tree connectors correct for
  1-line, multi-line, and error-snippet cases at narrow widths (0–5 cols
  must not panic); output toggle re-renders via `cacheMode` without stale
  boxes; copy text (no-box mirror) contains neither `▍` nor tree gutters
  and matches styled line count.
- **Approval collapse:** answer via `y`/`n`/`a`/`g`/`esc`/`ctrl+c` rewrites
  the confirm item in place (item count unchanged, collapsed to exactly one
  line, outcome label correct); invalid `a`/`g` flash without collapsing;
  external `KindApprovalResolved` collapses with mapped outcome and bounded
  reason; stale-id resolution is a no-op; existing `tui_bridge_test.go`
  `fmtConfirmBlock` assertions untouched.
- **Status/composer:** `roles_status_test.go` passes unmodified;
  `rolesCompact: true` with two roles yields `+2 roles` and no
  `reader:`/`writer:`/`sub:` segments, with `runningWriters` still explicit;
  info expansion shows full roles; composer first row starts `❯ `,
  continuation rows align at column 2, plain-text width of the bar is 2 in
  both AUTO and normal states.
- **Regression suites (unmodified unless listed above):**
  `tui_select_test.go`, `screen_harness_test.go`, `tui_twozone_test.go`
  (`vpW = width − borderW`), `tui_layout_test.go`, `compact_test.go`,
  `resume_picker_test.go` (`sizesWithStatusHeight`), `output_mode_test.go`,
  `splash_test.go`/`splash_dump_test.go`, `view_smoke_test.go`.

## Risks, Coordinate Safety & Layout Invariants

- **Pixel-perfect hitTest (highest risk).** The header shifts every screen→
  content Y mapping: baseline `msg.Y - 1` becomes
  `msg.Y - 1 - headerRows()`. `mouseToContent` and `clampToContent` are the
  only two mapping sites, but both, their bounds checks, and
  `bottomPad` interplay must change together, driven by the single
  `headerRows()` helper also used by `sizesWithStatusHeight` and `view()`.
  Off-by-one here does not fail loudly — it silently selects/copies the
  wrong line. The harness drag-copy tests above are the gate; do not land
  Step 2 without them. Selection state itself stays in plainLines space
  (`contentYOffset`/`windowLo`), so an active drag across a resize that
  toggles compact/header must keep deferring rebuilds (`deferRebuild` path)
  exactly as today.
- **AltScreen row counts.** Every added/removed row must flow through
  `sizesWithStatusHeight` — never a hardcoded `−1` in `view()`. Sections
  must sum to `m.height` at all sizes, including the floors (`vpH`,
  `vpW`, `topOuterH` ≥ 1) where lipgloss crops rather than shrinks.
  Status-height flips already reflow via `reflowIfStatusHeightChanged`;
  header visibility flips only on resize, which routes through
  `reflow()`/`reflowResize()` — verify no path mutates `compact()` inputs
  (`m.width`/`m.height`) without a reflow.
- **roles_status_test compatibility.** Compaction is opt-in via
  `rolesCompact`, default off, set only by `buildStatusInput`. Any change
  to the counting rules (e.g. hiding writer-when-equal-to-main) is a
  semantics change, not a visual one, and must update `roles_status_test.go`
  deliberately with rationale — not as a side effect.
- **Mirror drift.** Borderless simple mode changes the
  `plainLines`/`plainLinesNoBox` relationship that `rowToNoBoxPair`,
  `selectedText`, and `isBoxBorderLine` depend on. Line counts must remain
  equal in both modes; a mismatch silently falls back to bordered-space
  mapping and copies wrong text. Test copy after a borderless turn with
  multi-line prompts, code fences, and ledger snippets.
- **Cache invalidation.** New render shapes must respect existing keys:
  item `cacheW`/`cacheMode`, `prefixW`/`prefixDirty`, `mdCache` width,
  sprite `{cols, cellRows}` cache, conv-pane key (`h` covers header
  toggles). The approval-collapse rewrite must clear the item cache or the
  old 5-line block re-renders forever.
- **Approval safety.** Collapsing must never hide information *before* the
  decision, and the collapsed record must keep headline + outcome (and
  decline reason when present) auditable in the transcript. Index-based
  rewrite assumes append-only items; guard every failure mode with the
  append fallback.
- **Colour/profile reality.** Tests run under the Ascii lipgloss profile,
  so assertions go through `plain()`/stripped text, never raw escapes —
  except splash braille, forced via the `splashTruecolor` test var. On real
  16-colour terminals hex tokens degrade; keep the sand/amber/clay hues
  distinguishable after degradation (no token pair that collapses to the
  same ANSI colour *and* carries meaning by colour alone — pairing with
  glyphs (`▍`, `❯`, `✗`) is already the design).
- **Performance.** Header and token styles render per frame; keep them as
  package-level prebuilt styles/strings, no `facade.Info()` calls added to
  the header. `frame_cost_regression_test.go` budgets (wheel/drag) and the
  2000-message bench harness are the tripwires.
- **Dead code.** New helpers (`condenseNote`, `treeConnect`,
  `fmtConfirmCollapsed`, `headerRows`) must each have a production caller
  in the same step they land; `scripts/check_deadcode.sh` otherwise fails.

## Verification Gates

Per `AGENTS.md` pre-push checklist and `.github/workflows/ci.yml`, in order:

```sh
# Format + vet (host and darwin — CI runs both)
test -z "$(gofmt -l cmd internal)"
go vet ./...

# Cross-compile (darwin gate: amd64 + arm64 builds, amd64 vet)
GOOS=darwin GOARCH=amd64 go build ./...
GOOS=darwin GOARCH=arm64 go build ./...
GOOS=darwin GOARCH=amd64 go vet ./...

# Tests: TUI package first, then the full race suite
go test ./internal/tui/
go test -race -count=1 ./...

# Repo scripts (deadcode with test roots; config-docs even though no key added)
sh scripts/check_deadcode.sh
sh scripts/check_config_docs.sh
golangci-lint run   # pinned version per scripts/golangci_pin.txt / ci.yml

# Logo regeneration must be reproducible: only splash/logo.png may change
python3 scripts/gen_splash_logo.py
git status --short internal/tui/splash/logo.png
```

Manual smoke (screen harness covers most, but eyeball one real run):
80×24 and 120×40 normal layout, 59-col compact boundary, fresh-start splash
→ first keystroke dismisses → approval asked and answered → turn with
explore/edit/shell activity in `/output simple` → drag-select copies clean
text. Resize across the compact threshold mid-session and confirm the
header appears/disappears with no AltScreen overflow or selection jump.

Acceptance: all six steps landed in order (1 → 6, tests alongside each
step), every existing test in `internal/tui/` green — `roles_status_test.go`
and the `fmtConfirmBlock` assertions in `tui_bridge_test.go` explicitly
unmodified — and the gates above clean.

## Amendment — Brand Feather Mark, Animated Writing-Nib, Zero-Shift Header & Smooth Token Pacer

Baseline: `5d15e8dd` (Step 1 theme tokens + warm feather splash already landed
on `feat/tui-visual-refurbish`, above `feat/core-tools-ergonomics` `35d4eed8`).

### A1. Brand Feather Mark (`🪶` with `⡠⣴` Braille Fallback) & Animated Writing-Nib
- `internal/tui/theme.go`:
  - `supportsEmojiFeather(getenv func(string) string) bool`: pure, injectable
    helper returning `true` when UTF-8 locale is active (not `"C"`/`"POSIX"`)
    AND terminal indicates modern rich glyphs (`COLORTERM` is
    `truecolor`/`24bit`, or `WEZTERM_EXECUTABLE`, `KITTY_WINDOW_ID`,
    `GHOSTTY_RESOURCES_DIR` is non-empty, or `TERM_PROGRAM` is one of
    `ghostty`, `WezTerm`, `iTerm.app`, `Apple_Terminal`, `vscode`), and `TERM`
    is not `dumb`/`linux`.
  - Static nib fallback: `⡠⣴` (`⡠` in `tokenAmber`, `⣴` in `tokenSand` / `#F4E4C8`).
  - `nibFrames`: `[6][2]rune{{'⡠', '⣴'}, {'⠤', '⣴'}, {'⠢', '⣤'}, {'⢀', '⣴'}, {'⡠', '⣦'}, {'⠤', '⣦'}}`.
  - `renderNibProgress(frame int) string`: left ink-stroke cell in `tokenAmber`,
    right feather-vane cell in `tokenSand`.
  - `renderStatusDot` / `toolActivityRow` in `internal/tui/tui_view.go`:
    use `renderNibProgress(phase)` while busy (`stateStreaming`,
    `stateCompacting`, `stateWaiting`, or `rotating`), solid amber `•` on
    `stateConfirm`, and calm dim `•` when `stateIdle` (no background ticks).

### A2. Zero-Shift Persistent Row-0 Header & Startup Notice Condensation
- Change `styleConvBorder` from `lipgloss.HiddenBorder()` to
  `lipgloss.NewStyle().Border(lipgloss.HiddenBorder()).BorderTop(false)`.
- Always render **exactly 1 row** above `styleConvBorder` (row 0 of the
  conversation section):
  - When `m.splashShowing()`: a single blank row (no duplicate wordmark).
  - When `!m.splashShowing()`: the persistent header bar:
    `── 🪶 wakīl <version> · AGENTS.md · <N> mem · <N> grants · AUTO! ───────`
    (or `⡠⣴` on fallback terminals), truncated safely with a **1-column
    trailing safety margin** whenever `🪶` is rendered so terminals treating
    `U+1FAB6` as 2 cells wide never soft-wrap row 0 onto line 2.
- Total height above `m.vp` stays **exactly 1 row**. Therefore
  `sizesWithStatusHeight`, `vpH`, and `tui_select.go`'s `contentY = msg.Y - 1`
  remain 100% invariant with zero mouse coordinate drift.
- In `OutputModeSimple`, parse routine startup notes (`AGENTS.md`,
  `memory: N proposals pending`, `destructive auto-approve: ON`,
  `grants: N active`) into header pill fields on `tuiModel` instead of
  appending multi-line `iSys` transcript items (non-routine warnings/errors
  and `OutputModeDebug` `iSys` items stay visible).

### A3. Borderless `▍ ` User Prompts, `├─`/`└─` Tree Activity & In-Place Approval Collapse
- In `OutputModeSimple` (`internal/tui/tui.go`, `internal/tui/ledger.go`):
  - Replace `styleTurnBox` (`╭─╮` / `│` / `╰─╯`) and the 60% `─` separator with:
    - `iUser`: each wrapped line prefixed with `▍ ` (`▍` in `tokenAmber`, text
      in `tokenUser` / sand), 1 blank row separating turns.
    - Activity items belonging to the turn (collapsed approval receipts +
      `turnLedger` lines + in-flight simple tail): indented 2 spaces with
      `tokenTextFaint` tree connectors (`  ├─ ` / `  └─ `, continuation lines
      `  │    ` under `├─` or `       ` under `└─`).
    - 1 blank row between activity block and assistant Markdown response.
  - Keep `m.plainLines` and `m.plainLinesNoBox` strictly in sync with rendered
    viewport rows; keep `OutputModeDebug` boxed framing untouched.
- In-place 1-line approval collapse (`internal/tui/tui.go`, `tui_events.go`,
  `tui_msgs.go`):
  - Add `itemIndex int` to `pendingApprovalState`. Set it when
    `KindApprovalRequested` appends `fmtConfirmBlock` (`-1` if not appended).
  - Keep `[y]`, `[a]`, `[g]`, `[n]` strings unchanged while `stateConfirm`.
  - On user answer (`y`, `a`, `g`, `n`, `esc`, `ctrl+c`), in `OutputModeSimple`,
    if `pa.itemIndex` is in bounds and points to the confirm item, replace
    `(*m.items)[pa.itemIndex]` in place with a 1-line receipt item
    (`⚡ <summary> [approved]` / `[declined]`, marked `approvalReceipt: true`
    so the turn renderer attaches tree connectors) instead of appending a
    second `iSys` item.

### A4. Compact `(+N roles)` Status Line & Hairline `❯ ` Composer
- Add `compactRoles bool` to `statusLineInput` (default `false` so
  `roles_status_test.go` passes verbatim). Set `true` in `buildStatusInput`
  when `m.outputMode == config.OutputModeSimple`. When true, fold active
  `sub`/`reader`/`writer` segments into `(+N roles)` right after the model.
- Change `styleInputBorder` to `Border(lipgloss.HiddenBorder()).BorderTop(false)`
  and render a 1-row `tokenHairline` (`─`) rule above it so `inputOuterH` and
  `sizesWithStatusHeight` are unchanged.
- Change `renderInputRows()` prompt bar from `┃ ` to `❯ ` in `tokenSand`
  (`tokenClay` in `AUTO`). Keep `promptBarW = 2`.

### A5. Presentation-Only Smooth Token Pacer (`internal/tui/stream_pacer.go`)
- Strictly TUI-local (zero changes to `internal/proxy/`, `internal/agent/`, or
  `internal/wiring/`).
- `streamPacer` holds a pending buffer (`*strings.Builder` pointer so Bubble Tea
  value copies share state), `armed bool`, `seq uint64`.
- Constants: `streamPaceInterval = 30 * time.Millisecond`,
  `streamPaceBaseRunes = 6`, `streamPaceScaleThreshold = 200`,
  `streamPaceScaleDiv = 10`.
- Adaptive step: when buffered rune count `> 200`, step =
  `max(baseRunes, bufferedRunes/10)`. Always slice on valid UTF-8 rune
  boundaries; never split `\r\n` pairs across ticks.
- At most 1 `streamPaceTickMsg` timer active at once (guarded by `armed` +
  `seq`). Stop scheduling ticks immediately when buffer empties so idle CPU is
  zero and `screenHarness.settle()` converges.
- `flushStreaming()` MUST drain 100% of the pacer buffer into `m.streaming`
  before committing to `*m.items`, disarming the pacer (`armed = false`,
  `seq++`). Called on `KindToolCallStarted`, `KindApprovalRequested`,
  `KindTurnSuspended`, `KindTurnCompleted`, `KindSessionError`, cancel,
  `/clear`/`/new`/rotation, and copy.
- When `pacer` drains on `streamPaceTickMsg`, also advance `dotPhase` so the
  writing-nib animates smoothly with text arrival.

### A6. Mashūra Plan-Review Resolutions (Authoritative Overrides)
The following resolutions supersede any conflicting wording in Steps 2–5 or A1–A5:
1. **Explicit border edges:** Both `styleConvBorder` and `styleInputBorder` use `lipgloss.NewStyle().Border(lipgloss.HiddenBorder(), false, true, true, true)` so the top border is explicitly disabled while left/right/bottom stay 1 cell. Row 0 header is rendered **outside** `convCacheBox` so header pills always reflect live state (`splash`, `AGENTS.md`, `mem`, `grants`, `AUTO!`). Total height above `m.vp` stays **1 row** (`contentY = msg.Y - 1` invariant).
2. **Startup notes (`Alt+V` safe):** Always record both header pill fields AND append the `iSys` item tagged `routineStartup: true` (never drop warning lines). Hide `routineStartup` items at render time when `m.outputMode == config.OutputModeSimple`.
3. **Strict emoji detection:** `supportsEmojiFeather(getenv)` checks `LC_ALL` > `LC_CTYPE` > `LANG` for case-insensitive UTF-8 (`utf-8`/`utf8`, including `C.UTF-8`), rejects `TERM=dumb`, `TERM=linux`, and `TMUX != ""`, and requires a known modern terminal env (`WEZTERM_EXECUTABLE`, `KITTY_WINDOW_ID`, `GHOSTTY_RESOURCES_DIR`, or `TERM_PROGRAM` in `ghostty`/`WezTerm`/`iTerm.app`/`Apple_Terminal`/`vscode`). Reserve a 1-col trailing safety margin on row 0 when `🪶` is rendered.
4. **Constant 2-col indicator width & single tick owner:** Status indicator occupies exactly 2 display columns in every state (`• ` dim idle, `• ` amber bold confirm, 2-cell `renderNibProgress(phase)` while busy). `dotPhase` advances exclusively from `dotTickMsg` (~200ms) — never from `streamPaceTickMsg` (30ms).
5. **Approval collapse identity:** `pendingApprovalState.itemIndex` defaults to `-1` and is treated as a hint verified against `convItem.approvalID`. Both valid local answers and external `KindApprovalResolved` call one idempotent `collapseApprovalItem(...)`, invalidating `item.cache` and setting `m.prefixDirty = true`. Invalid `a`/`g` presses never collapse. Store untruncated receipt metadata (`approvalReceipt`, `approvalStatus`) and branch on `m.outputMode` + `innerW` at render time.
6. **Uniform 5-col tree continuations & dynamic connectors:** Use 5-column prefixes for both first line (`  ├─ ` / `  └─ `) and wrapped continuation (`  │  ` / `     `), wrapping content at `w - 5` (degrading gutter when `w <= 8`). Compute `├─` vs `└─` during group assembly in `refreshViewport` (never baked into stale `item.cache`).
7. **Pacer state & copy boundary:** Heap-allocate `*streamPacerState` (`buf []byte`, `rpos int`, `armed bool`, `seq uint64`) so Bubble Tea model copies share one coherent state object. Separate `drainPacer()` (moves pending bytes to `m.streaming`, disarms) from `flushStreaming()` (calls `drainPacer()` then commits). Drag-copy does NOT call `flushStreaming()`. Use $C^0$-continuous `streamPaceScaleThreshold = 60` (`step = max(6, pendingRunes/10)`). Stop rescheduling when no emit-ready prefix exists (e.g. lone trailing `\r` or incomplete UTF-8 suffix); terminal `drainPacer()` emits remaining bytes verbatim.

### A7. Test Coverage
- Brand feather header: `supportsEmojiFeather` env matrix, `🪶` vs `⡠⣴`
  fallback, strict 1-row width cap (`<= m.width`, 1-col margin for `🪶`),
  `mouseToContent`/`hitTest` invariance.
- Writing-nib animation: `renderNibProgress` advances across frames while busy,
  calm idle dot when `stateIdle`.
- Simple mode notebook layout: borderless `▍ ` user prompt (no `╭`/`╰`),
  `├─`/`└─` tree connectors across collapsed approval receipts + ledger,
  in-place approval collapse (`y`/`n`), `(+N roles)` folding vs debug mode,
  live `Alt+V` toggle.
- `stream_pacer_test.go`: progressive multi-tick draining, UTF-8 multi-byte
  safety (`wakīl`, `🪶`, `⡠⣴`, `├─`), CRLF pair preservation, adaptive backlog
  scaling, idle tick stop, zero-loss immediate flush on boundaries.

## Amendment B — GNOME Terminal `🪶`, Always-Nib Indicator, Top/Bottom Split, Aligned `Ctrl+O` Drawer & Glitch Fixes

Baseline: `839c33bb` on `feat/tui-visual-refurbish`.

1. **`supportsEmojiFeather` (`internal/tui/theme.go`):** Allow UTF-8 modern terminals including GNOME Terminal/VTE (`VTE_VERSION`, `GNOME_TERMINAL_SCREEN`), Windows Terminal (`WT_SESSION`), `COLORTERM=truecolor`/`24bit`, and desktop `tmux` sessions (no blanket `TMUX` ban). Add `WAKIL_ASCII_LOGO` opt-out (`1`/`true`/`yes`) to force `⡠⣴`. Keep the 1-col trailing safety margin for `🪶`.
2. **Always-Nib Indicator (`internal/tui/theme.go`, `tui_view.go`):** In `OutputModeSimple`, replace the legacy `•` status dot with the 2-cell two-tone braille nib (`⡠⣴` idle, `tokenClay`/`tokenAmber` on `stateConfirm`, animated `renderNibProgress(m.dotPhase)` while busy). Also animate the row-0 fallback nib when busy (zero idle tick timers).
3. **Top/Bottom Bar Split & Refurbished `Ctrl+O` Drawer (`internal/tui/tui_view.go`, `info_panel.go`):**
   - Row-0 header = quiet workspace identity (`shortBuildVersion`, `shortCwdLabel`, `AGENTS.md`, `<N> mem`, `<N> grants`; no `AUTO` duplication).
   - Simple collapsed bottom bar = `<nib> [AUTO|AUTO!] [active-state] · <model> (+N roles) · <backend> · ctx <pct>% · <used> [· <tok/s> t/s]`, omitting idle filler, `core`/`long`/`std`, raw latency, and `hist` gauge.
   - Simple expanded `Ctrl+O`/`F2` drawer = aligned warm-styled key-value rows (`models`, `runtime`, `context`, `tools`/`costs`) with `~/` home shortening, strictly clamped to `w` and counted directly by `statusLines()`.
4. **Live Screenshot Glitch Fixes (`internal/tui/tui_msgs.go`, `tui_events.go`, `tui.go`, `tui_view.go`):**
   - Strip leading `⚡`/`⟂` before prefixing receipts/confirm blocks; condense verbose egress headlines to `egress (<role>) → <ep> (<host>)`.
   - Intercept `· AGENTS.md loaded into the system prompt:` lines in `KindMessageDelta` so they never concatenate onto the assistant's first reply; absorb into `startupPills.agentsMD` + `routineStartup` item.
   - Replace legacy blue ANSI `39` textarea placeholder/text with Concept C warm tokens (`tokenTextDim` placeholder, `tokenPaper` text, clear `CursorLine`), and render `❯ ` only on row 0 of `renderInputRows()` with `"  "` continuation rows.
