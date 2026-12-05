package agent

// Block 1 (continuation 2026-12-05): end-to-end reader proof through the
// real Send loop with the ACTUAL reader-smoke payload (105,759 bytes, the
// setup.sh awk) at the ACTUAL harness threshold (8000 tokens, runs.jsonl)
// and harness-shaped config (tools null = default allowlist, reader model
// set). The fake main backend scripts the reader-smoke task: run_shell
// "cat evidence.txt" -> read_raw on the spill ref -> final answer. The
// fake reader backend answers with a digest that names record 160.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/proxy"
	wtools "github.com/treeol/wakil/internal/tools"
)

func readAllBody(r *http.Request) ([]byte, error) {
	return io.ReadAll(r.Body)
}

// smokePayloadBytes reproduces bench/tasks/reader-smoke/setup.sh byte-for-byte.
func smokePayloadBytes() string {
	var b strings.Builder
	for i := 1; i <= 256; i++ {
		fmt.Fprintf(&b, "record %03d: ", i)
		for j := 0; j < 10; j++ {
			b.WriteString("cedar quartz harbor meadow amber violet ")
		}
		if i == 160 {
			b.WriteString(" verification code: meadow-4721")
		}
		b.WriteString("\n")
	}
	return b.String()
}

// TestReader_RealSmokePayloadEndToEnd drives the full Send loop: the main
// model's first request must NOT contain the raw payload after the digest
// handoff, read_raw must return the exact record-160 lines, and per-role
// cost must land under both "main" and "reader".
func TestReader_RealSmokePayloadEndToEnd(t *testing.T) {
	payload := smokePayloadBytes()
	if len(payload) != 105759 {
		t.Fatalf("smoke payload reproduction drifted: %d bytes, want 105759", len(payload))
	}

	// Single mux server: the reader inherits the App's endpoint (same
	// BaseURL) with its own model name in the request body. Demux on it
	// into SEPARATE main/reader slices (the reader's own request carries
	// the raw payload by design and must not pollute main assertions).
	var mu atomic.Int32
	var mainReqs [][]byte
	var readerReqs [][]byte
	mux := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := readAllBody(r)
		isReader := strings.Contains(string(body), `"model":"test-reader-model"`) || strings.Contains(string(body), `"model": "test-reader-model"`)
		if isReader {
			readerReqs = append(readerReqs, body)
		} else {
			mainReqs = append(mainReqs, body)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if isReader {
			fmt.Fprintf(w, "data: %s\n\n", contentChunk("record 160 holds verification code meadow-4721 (lines 160-160); 256 records total"))
			fmt.Fprintf(w, "data: %s\n\n", usageChunk(500, 200, 0))
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		var frames []string
		switch mu.Add(1) {
		case 1:
			frames = toolCallFrames("shell1", "run_shell", `{"command":"cat evidence.txt"}`)
		case 2:
			frames = scriptReadRawFrames(t, mainReqs)
		default:
			frames = []string{contentChunk("meadow-4721")}
		}
		for _, f := range frames {
			fmt.Fprintf(w, "data: %s\n\n", f)
		}
		fmt.Fprintf(w, "data: %s\n\n", usageChunk(1200, 300, 0))
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer mux.Close()

	app := readerTestApp(t, mux)
	app.Cfg.Roles.Reader.ThresholdTokens = 8000 // harness value from runs.jsonl
	app.Cfg.Roles.Reader.Tools = nil            // harness deletes tools (null) -> default list
	app.Cfg.ToolResultCap = 8000
	app.Cfg.Costs.Inference = config.InferenceRate{USDPer1MTokens: 5} // priced -> CatUSD rows land
	app.Exec.(*fakeExecutor).shellResult = payload

	if got := app.EffectiveReaderModel(); got != "test-reader-model" {
		t.Fatalf("EffectiveReaderModel = %q, want test-reader-model", got)
	}

	if _, err := app.Send(context.Background(), "In the main agent, first call run_shell with exactly `cat evidence.txt`. Find the verification code in record 160. Write it to answer.txt."); err != nil {
		t.Fatal(err)
	}

	if got := app.ReaderCallCount(); got != 1 {
		t.Errorf("ReaderCallCount = %d, want 1", got)
	}
	if got := app.ReaderFallbackCount(); got != 0 {
		t.Errorf("ReaderFallbackCount = %d, want 0", got)
	}
	if got := app.ReadRawCallCount(); got != 1 {
		t.Errorf("ReadRawCallCount = %d, want 1", got)
	}

	// Main's second request (after the tool result) must contain the
	// digest + ref and must NOT contain the raw payload bytes.
	if len(mainReqs) < 2 {
		t.Fatalf("captured %d main requests, want >= 2", len(mainReqs))
	}
	second := string(mainReqs[1])
	if len(readerReqs) != 1 {
		t.Errorf("reader made %d requests, want 1", len(readerReqs))
	}
	if !strings.Contains(string(readerReqs[0]), "record 255:") {
		t.Errorf("reader's own request should carry the raw payload (record 255)")
	}
	if !strings.Contains(second, "meadow-4721") {
		t.Errorf("main's next request missing digest text naming record 160")
	}
	if !strings.Contains(second, "full content at:") {
		t.Errorf("main's next request missing spill ref")
	}
	// Raw payload bytes: record 255 filler tail must be absent from
	// main's request (digest names record 160 only; raw carries all 256).
	if strings.Contains(second, "record 255:") {
		t.Errorf("main's next request contains RAW payload bytes (record 255 present) — reader did not condense")
	}

	// read_raw returned the exact record-160 lines: find the read_raw
	// tool result in Conv and check line 160 content.
	var readRawResult string
	for _, m := range app.Conv {
		if m.Role == "tool" && m.Name == "read_raw" {
			readRawResult = DerefStr(m.Content)
		}
	}
	if !strings.Contains(readRawResult, "meadow-4721") {
		t.Errorf("read_raw result missing record-160 code, got %q", truncateForTest(readRawResult, 200))
	}

	// Per-role cost: main and reader both recorded.
	_, rows := app.Costs.Snapshot()
	var mainUSD, readerUSD float64
	for _, row := range rows {
		mainUSD += row.CatUSD[proxy.CostCatMain]
		readerUSD += row.CatUSD[proxy.CostCatReader]
	}
	if mainUSD == 0 {
		t.Errorf("main role has no recorded cost")
	}
	if readerUSD == 0 {
		t.Errorf("reader role has no recorded cost")
	}
}

// scriptReadRawFrames extracts the spill ref from the last tool result in
// the main request body and scripts a read_raw call for lines 160-160.
func scriptReadRawFrames(t *testing.T, reqBodies [][]byte) []string {
	t.Helper()
	if len(reqBodies) == 0 {
		t.Fatal("scriptReadRawFrames: no request body")
	}
	last := string(reqBodies[len(reqBodies)-1])
	// Find the tool-result content: it sits after the last `"role":"tool"`.
	toolIdx := strings.LastIndex(last, `"role":"tool"`)
	if toolIdx < 0 {
		t.Fatalf("scriptReadRawFrames: no tool message in main request: %q", truncateForTest(last, 400))
	}
	seg := last[toolIdx:]
	ref := wtools.ExtractSpillPath(seg)
	if ref == "" {
		// Fallback: the marker may be followed by JSON tail; search the
		// segment for the marker's path token directly.
		start := strings.Index(seg, "full content at: ")
		if start < 0 {
			t.Fatalf("scriptReadRawFrames: no spill marker in tool result: %q", truncateForTest(seg, 400))
		}
		rest := seg[start+len("full content at: "):]
		end := strings.Index(rest, "]")
		if end < 0 {
			t.Fatalf("scriptReadRawFrames: unterminated spill marker: %q", truncateForTest(seg, 400))
		}
		ref = rest[:end]
	}
	args := fmt.Sprintf(`{"ref":%q,"start_line":160,"end_line":160}`, ref)
	return toolCallFrames("raw1", "read_raw", args)
}

func truncateForTest(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// usageChunk builds an OpenAI-style usage SSE frame so the cost tracker
// records per-role spend (without it rows stay empty).
func usageChunk(inTok, outTok, cachedTok int) string {
	return fmt.Sprintf(`{"choices":[{"delta":{},"finish_reason":null}],"usage":{"prompt_tokens":%d,"completion_tokens":%d,"prompt_tokens_details":{"cached_tokens":%d}}}`, inTok, outTok, cachedTok)
}
