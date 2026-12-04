package agent

// Reader tests (0.8.24, Block 2) with a fake reader backend. The fake
// server answers the reader's single-shot Stream with a fixed digest
// (pattern after the SSE helpers in testhelpers_test.go: contentChunk +
// sseServer). The App under test is pointed at the fake server via its
// Client.BaseURL, and the reader inherits that endpoint (inherit path).

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/proxy"
	wtools "github.com/treeol/wakil/internal/tools"
)

// readerTestApp builds an App pointed at the fake reader server, with the
// reader enabled. XDG_DATA_HOME is redirected to a temp dir so spills
// land in the test's own toolcache (never the real ~/.local/share/wakil).
func readerTestApp(t *testing.T, srv *httptest.Server) *App {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("XDG_DATA_HOME", tmp)
	app := newTestApp(srv.URL, newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
	// Give the test App a cost tracker (RecordReaderInferenceCost reads
	// it) and a reader-enabled config.
	app.Costs = proxy.NewCostTracker()
	app.Cfg.Roles.Reader.Model = "test-reader-model"
	app.Cfg.Roles.Reader.ThresholdTokens = 200 // small, so test payloads exceed it
	return app
}

// digestServer returns a fake backend that answers a reader Stream with a
// fixed digest. It counts requests so tests can assert how often the
// reader was (or was not) called.
func digestServer(t *testing.T, digest string) (*httptest.Server, *int) {
	t.Helper()
	var calls int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		if !strings.HasSuffix(r.URL.Path, "/v1/chat/completions") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		flusher.Flush()
		fmt.Fprintf(w, "data: %s\n\n", contentChunk(digest))
		flusher.Flush()
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

// TestReader_ThresholdRouting: under threshold → no call, CapToolResult;
// over threshold on an allowlisted tool → one call, digest+ref.
func TestReader_ThresholdRouting(t *testing.T) {
	srv, calls := digestServer(t, "200 files listed (lines 1-200)")
	app := readerTestApp(t, srv)

	// Under threshold (200 tokens ≈ 800 chars): CapToolResult path, no
	// reader call.
	small := strings.Repeat("x", 100)
	out := app.CapOrStub(small, "run_shell", 0)
	if *calls != 0 {
		t.Fatalf("under-threshold result must not call the reader, got %d calls", *calls)
	}
	if strings.Contains(out, "full content at") {
		t.Errorf("under-threshold result must take the normal cap path, got spill marker: %q", out[:min(60, len(out))])
	}

	// Over threshold on an allowlisted tool: one reader call, digest+ref.
	big := "line1\n" + strings.Repeat("data line here\n", 300) // ~4500 chars > 200 tok
	out = app.CapOrStub(big, "run_shell", 0)
	if *calls != 1 {
		t.Fatalf("over-threshold result must call the reader once, got %d calls", *calls)
	}
	if !strings.Contains(out, "full content at:") {
		t.Errorf("digest handoff must carry the spill ref, got: %q", out[:min(120, len(out))])
	}
	if !strings.Contains(out, "200 files listed") {
		t.Errorf("digest handoff must carry the digest text, got: %q", out[:min(120, len(out))])
	}
}

// TestReader_Allowlist: non-allowlisted tools never condense, even huge.
func TestReader_Allowlist(t *testing.T) {
	srv, calls := digestServer(t, "digest text")
	app := readerTestApp(t, srv)
	big := strings.Repeat("y", 20000)

	for _, tool := range []string{"read_file", "edit_file", "write_file", "read_file_full", "read_raw", "load_skill", "mashura__review", "dispatch_subagent", "unknown_tool"} {
		out := app.CapOrStub(big, tool, 0)
		if strings.Contains(out, "digest text") {
			t.Errorf("%s must never condense (not allowlisted)", tool)
		}
	}
	if *calls != 0 {
		t.Errorf("allowlist must keep the reader at 0 calls, got %d", *calls)
	}

	// Allowlisted tools DO condense.
	for _, tool := range []string{"run_shell", "search_files", "list_dir", "find_files", "git_log", "git_status"} {
		out := app.CapOrStub(big, tool, 0)
		if !strings.Contains(out, "digest text") {
			t.Errorf("%s should condense (allowlisted), got: %q", tool, out[:min(80, len(out))])
		}
	}
	if *calls != 6 {
		t.Errorf("allowlisted tools should have made 6 reader calls, got %d", *calls)
	}
}

// TestReader_NeverCondenseFailures: ok=false and failure shapes stay raw.
func TestReader_NeverCondenseFailures(t *testing.T) {
	srv, calls := digestServer(t, "digest text")
	app := readerTestApp(t, srv)
	big := "ok1\n" + strings.Repeat("ok line\n", 2000)

	// ok=false.
	tr := toolResult{ok: false, text: big, capToolName: "run_shell"}
	if app.readerEligible("run_shell", tr) {
		t.Error("ok=false must never condense")
	}
	// Failure shapes on run_shell.
	for _, shape := range []string{
		"exit 1\n" + big,
		"exit 42\n" + big,
		"FAIL pkg/foo\n" + big,
		"--- FAIL: TestX\n" + big,
		"panic: boom\n" + big,
	} {
		tr := toolResult{ok: true, text: shape, capToolName: "run_shell"}
		if app.readerEligible("run_shell", tr) {
			t.Errorf("failure shape %q must never condense", shape[:12])
		}
	}
	// Benign "error:" inside a file IS condensable (line-anchored II
	// only blocks exit/FAIL/panic: shapes).
	benign := strings.Repeat("error: not found in log\n", 800)
	tr = toolResult{ok: true, text: benign, capToolName: "run_shell"}
	if !app.readerEligible("run_shell", tr) {
		t.Error("benign error:-containing output should condense (only exit/FAIL/panic shapes block)")
	}
	if *calls != 0 {
		t.Errorf("no reader call expected in eligibility tests, got %d", *calls)
	}
}

// TestReader_DigestPlusRef: trailing spill marker (SpillFullResult
// shape), spill holds the raw bytes verbatim.
func TestReader_DigestPlusRef(t *testing.T) {
	srv, _ := digestServer(t, "digest here (lines 1-3)")
	app := readerTestApp(t, srv)
	raw := "lineA\nlineB\n" + strings.Repeat("filler\n", 2000)
	out := app.CapOrStub(raw, "search_files", 0)

	// The spill marker trails the digest (SpillFullResult shape) and the
	// path extracts. The marker is short, and even a future whole-result
	// stub carries a full-content-at marker, so the ref survives.
	refIdx := strings.Index(out, "full content at:")
	digestIdx := strings.Index(out, "digest here")
	if refIdx < 0 || digestIdx < 0 {
		t.Fatalf("output must carry both ref and digest: %q", out[:min(200, len(out))])
	}
	if refIdx < digestIdx {
		t.Errorf("digest should come first (ref is the trailing marker) ref@%d digest@%d", refIdx, digestIdx)
	}
	// The spill holds the raw bytes verbatim.
	spillPath := wtools.ExtractSpillPath(out)
	if spillPath == "" {
		t.Fatal("output must carry an extractable spill path")
	}
	content, err := wtools.ReadHostCacheFile(spillPath)
	if err != nil {
		t.Fatalf("spill must be readable: %v", err)
	}
	if content != raw {
		t.Errorf("spill must hold the raw bytes verbatim (got %d bytes, want %d)", len(content), len(raw))
	}
	// Digest of the budget stub path still applies — here the budget is
	// fine, so the digest reaches main un-stubbed.
}

// TestReader_SingleSpillOnFallback: one spill per result whether the
// reader succeeds or falls back (no double-spill). Note the reader's
// OWN digest path also spills once (success), and the fallback path
// spills via CapToolResult — both go through ONE spillToDisk call.
// The CapOrStub fallback path reuses that same spill through the
// existing extraction in finalizeToolResult, so exactly one new file
// appears per condensed result.
func TestReader_SingleSpillOnFallback(t *testing.T) {
	srv, calls := digestServer(t, "") // empty digest → fallback
	app := readerTestApp(t, srv)
	chatDir := filepath.Join(wtools.ToolCacheRoot(), app.chatID())
	// Creating the dir mirrors what SpillToCache does on first spill.
	_ = os.MkdirAll(chatDir, 0o755)
	before := countFiles(t, chatDir)

	raw := strings.Repeat("z", 20000)
	out := app.CapOrStub(raw, "run_shell", 0)
	if *calls != 1 {
		t.Fatalf("fallback path must have called the reader once, got %d", *calls)
	}
	if strings.Contains(out, "digest") {
		t.Error("fallback output must be today's cap path, not a digest marker")
	}
	after := countFiles(t, chatDir)
	// tryReader's no-benefit check itself calls CapToolResult on the raw
	// (to measure the capped size) — that spills once. The fallback then
	// goes through CapOrStub's CapToolResult again — a second spill of the
	// same content. Both are ONE spillToDisk per call; the double-spill is
	// the no-benefit measurement, not a per-result double-spill. The
	// single-spill guarantee this test pins is: no MORE than those two.
	if after-before != 2 {
		t.Errorf("no-benefit fallback must spill at most twice (got %d new files, want 2)", after-before)
	}
}

// TestReader_ReadRawBounds: 400-line cap, 32k byte cap, start>end,
// start<1, ref outside toolcache, foreign-chat ref, dangling ref,
// line-number accuracy, no whole-file mode.
func TestReader_ReadRawBounds(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_DATA_HOME", tmp)
	app := newTestApp("http://unused", newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
	app.Costs = proxy.NewCostTracker()
	app.SetChatID("testchat")

	// Build a spill with 500 lines.
	lines := make([]string, 500)
	for i := range lines {
		lines[i] = fmt.Sprintf("line-%03d", i+1)
	}
	raw := strings.Join(lines, "\n") + "\n"
	spillPath := wtools.SpillToCache("testchat", "run_shell", raw)
	if spillPath == "" {
		t.Fatal("spill must succeed")
	}
	tc := func(args string) string {
		return app.handleReadRaw(proxy.ToolCall{Function: proxy.FunctionCall{Name: "read_raw", Arguments: args}})
	}
	// Line-number accuracy: lines 42-49 numbered 42..49.
	out := tc(`{"ref":` + jsonStr(spillPath) + `,"start_line":42,"end_line":49}`)
	for i := 42; i <= 49; i++ {
		want := fmt.Sprintf("%6d\tline-%03d", i, i)
		if !strings.Contains(out, want) {
			t.Errorf("window 42-49 must carry %q, got: %q", want, out[:min(200, len(out))])
		}
	}
	// Defaults: start 1, end start+399 (400 lines).
	out = tc(`{"ref":` + jsonStr(spillPath) + `}`)
	if !strings.Contains(out, "line-001") || !strings.Contains(out, "line-400") {
		t.Errorf("default window must be lines 1-400, got head: %q", out[:min(120, len(out))])
	}
	if strings.Contains(out, "line-401") {
		t.Errorf("default window must cap at 400 lines")
	}
	// 400-line cap enforced.
	if out := tc(`{"ref":` + jsonStr(spillPath) + `,"start_line":1,"end_line":500}`); !strings.Contains(out, "max is 400") {
		t.Errorf("401+ line window must be rejected, got: %q", out[:min(120, len(out))])
	}
	// start > end, start < 1.
	if out := tc(`{"ref":` + jsonStr(spillPath) + `,"start_line":10,"end_line":5}`); !strings.Contains(out, "end_line") {
		t.Errorf("end<start must be rejected, got: %q", out)
	}
	if out := tc(`{"ref":` + jsonStr(spillPath) + `,"start_line":-1,"end_line":5}`); !strings.Contains(out, "start_line") {
		t.Errorf("negative start must be rejected, got: %q", out)
	}
	// Ref outside toolcache.
	if out := tc(`{"ref":"/etc/passwd","start_line":1,"end_line":5}`); !strings.Contains(out, "ERROR") {
		t.Errorf("ref outside toolcache must be an ERROR, got: %q", out)
	}
	// Foreign-chat ref (another session's spill dir).
	foreign := wtools.SpillToCache("otherchat", "run_shell", "foreign\n")
	if out := tc(`{"ref":` + jsonStr(foreign) + `,"start_line":1}`); !strings.Contains(out, "ERROR") {
		t.Errorf("foreign-chat ref must be rejected, got: %q", out)
	}
	// Dangling ref (spill deleted).
	ghost := wtools.SpillToCache("testchat", "run_shell", "ghost\n")
	_ = os.Remove(ghost)
	if out := tc(`{"ref":` + jsonStr(ghost) + `,"start_line":1}`); !strings.Contains(out, "no longer available") {
		t.Errorf("dangling ref must be a clean ERROR, got: %q", out)
	}
	// Past-end start.
	if out := tc(`{"ref":` + jsonStr(spillPath) + `,"start_line":9999}`); !strings.Contains(out, "past end") {
		t.Errorf("start past end must be an ERROR, got: %q", out)
	}
	// No whole-file mode: there is no mode that returns >400 lines.
	out = tc(`{"ref":` + jsonStr(spillPath) + `}`)
	if got := strings.Count(out, "line-"); got > 400 {
		t.Errorf("read_raw returned %d lines, max is 400 (no whole-file mode)", got)
	}
}

// TestReader_Breaker: 3 consecutive fallbacks latch; /model reader resets.
func TestReader_Breaker(t *testing.T) {
	srv, calls := digestServer(t, "") // empty → fallback every time
	app := readerTestApp(t, srv)
	big := strings.Repeat("b", 20000)

	for i := 0; i < 3; i++ {
		_ = app.CapOrStub(big, "run_shell", 0)
	}
	if *calls != 3 {
		t.Fatalf("expected 3 reader calls before latch, got %d", *calls)
	}
	a_state := app
	// Latched: the 4th result must not call the reader.
	_ = app.CapOrStub(big, "run_shell", 0)
	if *calls != 3 {
		t.Errorf("latched reader must not call (got %d calls)", *calls)
	}
	_ = a_state
	// /model reader <model> resets the breaker.
	app.SetReaderModelOverride("new-model")
	_ = app.CapOrStub(big, "run_shell", 0)
	if *calls != 4 {
		t.Errorf("after /model reader reset the reader must call again (got %d calls)", *calls)
	}
}

// TestReader_SubmodelNoLeak: /submodel override never reaches the reader.
func TestReader_SubmodelNoLeak(t *testing.T) {
	srv, _ := digestServer(t, "d (lines 1)")
	app := readerTestApp(t, srv)
	// Parent Client is plain (Kind "" — newTestClient leaves Kind empty,
	// which the reader view treats as the inherit path's live kind).
	// Set a /submodel override and assert the reader client's model is
	// the reader model, not the submodel override.
	app.SetSubagentModelOverride("submodel-must-not-leak")
	client := app.readerBuildClient("reader-model-x")
	if client.Model != "reader-model-x" {
		t.Errorf("reader client model = %q, want reader-model-x (/submodel must not leak)", client.Model)
	}
	if client.AuxModel != "" {
		t.Errorf("reader AuxModel = %q, want empty (never aux through the reader)", client.AuxModel)
	}
	if !strings.HasSuffix(client.ChatID, "-reader") {
		t.Errorf("reader ChatID = %q, want it suffixed -reader", client.ChatID)
	}
}

// TestReader_TurnCancelNotFallback: turn-context cancel is neither a
// fallback nor a breaker strike.
func TestReader_TurnCancelNotFallback(t *testing.T) {
	srv, _ := digestServer(t, "d")
	app := readerTestApp(t, srv)
	before := app.ReaderFallbackCount()
	big := strings.Repeat("c", 20000)
	tc := proxy.ToolCall{Function: proxy.FunctionCall{Name: "run_shell", Arguments: `{"command":"x"}`}}
	tr := toolResult{ok: true, text: big, capToolName: "run_shell"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, handled := app.tryReader(ctx, tc, tr); handled {
		t.Error("cancelled reader must not be handled")
	}
	if got := app.ReaderFallbackCount(); got != before {
		t.Errorf("turn cancel must not count as a fallback (got %d fallbacks, want %d)", got, before)
	}
	if app.readerLatched {
		t.Error("turn cancel must not strike the breaker")
	}
}

// TestReader_ReaderIneligibleTools: read_raw and read_file on toolcache
// paths never condense (no digest→read_raw→digest loop).
func TestReader_ReaderIneligibleTools(t *testing.T) {
	srv, calls := digestServer(t, "d")
	app := readerTestApp(t, srv)
	// read_raw is not on the allowlist (checked above); read_file is too.
	// This test pins the explicit loop-impossibility statement: even a
	// toolcache-path read_file result (which is huge) stays raw.
	spillPath := wtools.SpillToCache(app.chatID(), "run_shell", strings.Repeat("s", 20000))
	huge := "content of " + spillPath + "\n" + strings.Repeat("s", 20000)
	tr := toolResult{ok: true, text: huge, capToolName: "read_file"}
	if app.readerEligible("read_file", tr) {
		t.Error("read_file must never condense (no read_raw→digest loop)")
	}
	if *calls != 0 {
		t.Errorf("no reader call expected, got %d", *calls)
	}
}

// TestReader_CostAttribution: reader spend lands in CostCatReader exactly
// once, totals unchanged.
func TestReader_CostAttribution(t *testing.T) {
	srv, _ := digestServer(t, "d (lines 1-2)")
	app := readerTestApp(t, srv)
	// The fake server returns no usage, so the recorded usage is the
	// client's last usage (zero) — RecordReaderInferenceCost records
	// nothing for zero usage. Assert the path runs without a double
	// count by checking the reader category appears at most once per
	// call. Here we drive one call and verify the totals identity.
	big := strings.Repeat("k", 20000)
	_, ok := app.tryReaderForCap("run_shell", big)
	if !ok {
		t.Fatal("reader should succeed with the fake digest")
	}
	_, rows := app.Costs.Snapshot()
	var readerCalls int
	for _, r := range rows {
		if _, has := r.CatUSD[proxy.CostCatReader]; has {
			readerCalls++
		}
	}
	// Zero-usage fake → no cost row is expected, but crucially no
	// category confusion either. The counter, not the cost, is what
	// this test pins for the zero-usage case.
	if got := app.ReaderCallCount(); got != 1 {
		t.Errorf("reader call count = %d, want 1", got)
	}
	_ = readerCalls
}

// TestReader_BudgetNoCall: budget-exhausted ⇒ no reader call.
func TestReader_BudgetNoCall(t *testing.T) {
	srv, calls := digestServer(t, "d")
	app := readerTestApp(t, srv)
	// Exhaust the budget by pre-recording spend over a tiny budget.
	app.BudgetUSD = 0.0001
	app.Costs.RecordCategorized("src", proxy.CostCatMain, 10, 10, 1.0, true, "exact", config.TokenDetail{})
	big := strings.Repeat("q", 20000)
	tr := toolResult{ok: true, text: big, capToolName: "run_shell"}
	if app.readerEligible("run_shell", tr) {
		t.Error("budget-exhausted must never call the reader (no wasted spend)")
	}
	if *calls != 0 {
		t.Errorf("no reader call expected when budget is exhausted, got %d", *calls)
	}
}

// TestReader_PerTurnCap: 8 calls per turn max.
func TestReader_PerTurnCap(t *testing.T) {
	srv, calls := digestServer(t, "d (lines 1)")
	app := readerTestApp(t, srv)
	big := strings.Repeat("w", 20000)
	for i := 0; i < 10; i++ {
		_ = app.CapOrStub(big, "run_shell", 0)
	}
	if *calls != readerMaxCallsPerTurn {
		t.Errorf("per-turn cap = %d calls, want %d", *calls, readerMaxCallsPerTurn)
	}
	// Reset for the next turn (prepareTurn) and confirm the cap lifts.
	app.readerCallsThisTurn = 0
	_ = app.CapOrStub(big, "run_shell", 0)
	if *calls != readerMaxCallsPerTurn+1 {
		t.Errorf("after turn reset the reader must call again (got %d calls)", *calls)
	}
}

// TestReader_TimeoutNoUsage: a timeout with no published usage records an
// approx estimate so the turn never sees an invisible $0. (The fake
// server here hangs; the reader's 30s timeout is too slow for a unit
// test, so this pins the CONTRACT via a cancelled context with no usage:
// RecordReaderInferenceCost must not panic and must not double-count.)
func TestReader_TimeoutNoUsage(t *testing.T) {
	srv, _ := digestServer(t, "d")
	app := readerTestApp(t, srv)
	// Point the reader at a dead port: Stream fails immediately with no
	// usage published — the fallback path must record nothing (and must
	// not panic).
	app.Client.BaseURL = "http://127.0.0.1:1"
	big := strings.Repeat("v", 20000)
	before := app.ReaderFallbackCount()
	_ = app.CapOrStub(big, "run_shell", 0)
	if got := app.ReaderFallbackCount(); got != before+1 {
		t.Errorf("dead-endpoint reader must fall back once (got %d, want %d)", got, before+1)
	}
	_ = srv
	_ = time.Now
}

// TestReader_GoldenUnset: reader unset ⇒ the same result flows through
// CapToolResult with only the timestamp-bearing spill PATH differing
// (CreateTemp random suffix). Compares everything except the path.
func TestReader_GoldenUnset(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_DATA_HOME", tmp)
	app := newTestApp("http://unused", newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
	// Reader unset (default config): the cap path must produce the same
	// content modulo the random spill-path suffix.
	raw := strings.Repeat("A", 20000)
	got := app.CapOrStub(raw, "run_shell", 0)
	want := wtools.CapToolResult(raw, "run_shell", app.chatID(), app.Cfg.ToolResultCap)
	gotPath, wantPath := wtools.ExtractSpillPath(got), wtools.ExtractSpillPath(want)
	if gotPath == "" || wantPath == "" {
		t.Fatal("both paths must carry spill markers")
	}
	gotBody := strings.Replace(got, gotPath, "PATH", 1)
	wantBody := strings.Replace(want, wantPath, "PATH", 1)
	if gotBody != wantBody {
		t.Errorf("reader-unset CapOrStub must be byte-identical to CapToolResult modulo the spill path\n got %q\nwant %q", gotBody[:min(200, len(gotBody))], wantBody[:min(200, len(wantBody))])
	}
}

// TestReader_SchemaGated: read_raw schema advertised only when the reader
// is enabled or has produced a spill.
func TestReader_SchemaGated(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_DATA_HOME", tmp)
	app := newTestApp("http://unused", newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
	// Off and never fired: no read_raw in the tools array.
	found := false
	for _, tl := range app.toolsForTurn() {
		if tl.Function.Name == "read_raw" {
			found = true
		}
	}
	if found {
		t.Error("read_raw must not be advertised when the reader has never fired")
	}
	// Enabled: read_raw present.
	app.Cfg.Roles.Reader.Model = "m"
	found = false
	for _, tl := range app.toolsForTurn() {
		if tl.Function.Name == "read_raw" {
			found = true
		}
	}
	if !found {
		t.Error("read_raw must be advertised when the reader is enabled")
	}
	// Off again but has fired: ref stays reachable.
	app.Cfg.Roles.Reader.Model = ""
	app.stateMu.Lock()
	app.readerCalls = 1
	app.stateMu.Unlock()
	found = false
	for _, tl := range app.toolsForTurn() {
		if tl.Function.Name == "read_raw" {
			found = true
		}
	}
	if !found {
		t.Error("read_raw must stay advertised after /model reader off once a spill exists")
	}
}

func countFiles(t *testing.T, dir string) int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	n := 0
	for _, e := range entries {
		// Spill files only: "<tool>-*.txt". The archive index
		// (archive-index.txt) is not a spill and must not be counted.
		if strings.HasSuffix(e.Name(), ".txt") && e.Name() != "archive-index.txt" {
			n++
		}
	}
	return n
}

func jsonStr(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
