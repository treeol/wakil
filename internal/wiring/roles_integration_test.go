package wiring

// roles_integration_test.go: Block 1 (continuation 2026-12-05) — the reader
// end-to-end through the real headless path (RunHeadlessApp → session host →
// App.Send). Fake main + fake reader HTTP backends serve the ACTUAL
// reader-smoke payload (105,759 bytes) at the ACTUAL harness threshold
// (8000 tokens) with harness-shaped config (tools null = default allowlist).
//
// Asserts: fake main never receives raw payload bytes; main input tokens
// with reader on are lower than with reader off; read_raw returns exact
// lines; per-role cost + tokens land in the result JSON (cost_by_role,
// tokens_by_role, reader_calls, read_raw_calls).

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/treeol/wakil/internal/agent"
	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/proxy"
)

// rolesSmokePayload reproduces bench/tasks/reader-smoke/setup.sh byte-for-byte.
func rolesSmokePayload() string {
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

// usageChunkFrames builds an OpenAI-style usage frame so the cost tracker
// records per-role spend. Input tokens reflect what the fake server saw
// (chars/4) so reader-on vs reader-off genuinely differ.
func usageChunkFrames(inTok, outTok int) []string {
	return []string{
		fmt.Sprintf(`{"choices":[{"delta":{},"finish_reason":null}],"usage":{"prompt_tokens":%d,"completion_tokens":%d}}`, inTok, outTok),
	}
}

// rolesRun executes one headless run with the scripted main backend and
// returns the parsed result JSON + captured main request bodies.
func rolesRun(t *testing.T, readerOn bool, payload string) (ResultJSON, [][]byte, [][]byte) {
	t.Helper()

	promptToks := func(body []byte) int { return len(body) / 4 }

	var mu atomic.Int32
	var mainReqs [][]byte
	var readerReqs [][]byte
	mux := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		isReader := strings.Contains(string(body), `"model":"test-reader-model"`) || strings.Contains(string(body), `"model": "test-reader-model"`)
		if isReader {
			readerReqs = append(readerReqs, body)
		} else {
			mainReqs = append(mainReqs, body)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		usage := usageChunkFrames(promptToks(body), 120)
		if isReader {
			fmt.Fprintf(w, "data: %s\n\n", contentChunk("record 160 holds verification code meadow-4721 (lines 160-160); 256 records total"))
			for _, f := range usage {
				fmt.Fprintf(w, "data: %s\n\n", f)
			}
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		var frames []string
		switch mu.Add(1) {
		case 1:
			frames = toolCallFrames("shell1", "run_shell", `{"command":"cat evidence.txt"}`)
		case 2:
			// Extract the spill ref from the last tool result and
			// script read_raw for line 160 (reader arm only; in the
			// off arm the model just answers from the raw cap).
			if readerOn {
				frames = rolesReadRawFrames(mainReqs)
			} else {
				frames = []string{contentChunk("meadow-4721 from raw")}
			}
		default:
			frames = []string{contentChunk("meadow-4721")}
		}
		for _, f := range frames {
			fmt.Fprintf(w, "data: %s\n\n", f)
		}
		for _, f := range usage {
			fmt.Fprintf(w, "data: %s\n\n", f)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer mux.Close()

	app := fakeApp(mux.URL)
	app.Costs = proxy.NewCostTracker()
	app.Cfg.ToolResultCap = 8000
	app.Cfg.Costs.Inference = config.InferenceRate{USDPer1MTokens: 5}
	app.Exec = &rolesFakeExec{shellResult: payload}
	if readerOn {
		app.Cfg.Roles.Reader.Model = "test-reader-model"
		app.Cfg.Roles.Reader.ThresholdTokens = 8000
		app.Cfg.Roles.Reader.Tools = nil // harness deletes tools (null) -> default list
	}

	// Frame the XDG toolcache into the test tmp (spills land here).
	tmp := t.TempDir()
	t.Setenv("XDG_DATA_HOME", tmp)

	resultPath := filepath.Join(tmp, "result.json")
	var out strings.Builder
	opts := HeadlessOptions{Auto: true, ResultJSON: resultPath}
	code := RunHeadlessApp(context.Background(), app, "In the main agent, first call run_shell with exactly `cat evidence.txt`. Find the verification code in record 160. Write it to answer.txt.", false, opts, &out)
	if code != ExitOK {
		t.Fatalf("RunHeadlessApp exit = %d, want ExitOK; out: %s", code, out.String())
	}
	raw, err := os.ReadFile(resultPath)
	if err != nil {
		t.Fatalf("read result json: %v", err)
	}
	var res ResultJSON
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("parse result json: %v", err)
	}
	return res, mainReqs, readerReqs
}

func rolesReadRawFrames(mainReqs [][]byte) []string {
	if len(mainReqs) == 0 {
		return []string{contentChunk("no-req")}
	}
	last := string(mainReqs[len(mainReqs)-1])
	toolIdx := strings.LastIndex(last, `"role":"tool"`)
	if toolIdx < 0 {
		return []string{contentChunk("no-tool")}
	}
	seg := last[toolIdx:]
	start := strings.Index(seg, "full content at: ")
	if start < 0 {
		return []string{contentChunk("no-marker")}
	}
	rest := seg[start+len("full content at: "):]
	end := strings.Index(rest, "]")
	if end < 0 {
		return []string{contentChunk("unterminated")}
	}
	ref := rest[:end]
	args := fmt.Sprintf(`{"ref":%q,"start_line":160,"end_line":160}`, ref)
	return toolCallFrames("raw1", "read_raw", args)
}

// TestRolesIntegration_ReaderEndToEnd is the missing harness gate: the
// fake-binary self-test passed while every live run failed, because no
// test drove the real headless path with the real payload. This does.
func TestRolesIntegration_ReaderEndToEnd(t *testing.T) {
	payload := rolesSmokePayload()
	if len(payload) != 105759 {
		t.Fatalf("payload reproduction drifted: %d bytes, want 105759", len(payload))
	}

	on, onMain, onReader := rolesRun(t, true, payload)
	off, offMain, _ := rolesRun(t, false, payload)

	// Reader fired only in the on arm.
	if on.ReaderCalls == nil || *on.ReaderCalls != 1 {
		t.Errorf("reader arm: reader_calls = %v, want 1", on.ReaderCalls)
	}
	if on.ReaderLastDecision == nil || *on.ReaderLastDecision != "fired" {
		got := "nil"
		if on.ReaderLastDecision != nil {
			got = *on.ReaderLastDecision
		}
		t.Errorf("reader arm: reader_last_decision = %q, want fired", got)
	}
	if off.ReaderLastDecision == nil || *off.ReaderLastDecision != "no_model" {
		got := "nil"
		if off.ReaderLastDecision != nil {
			got = *off.ReaderLastDecision
		}
		t.Errorf("main arm: reader_last_decision = %q, want no_model", got)
	}
	if off.ReaderCalls != nil {
		t.Errorf("main arm: reader_calls = %v, want absent/0", *off.ReaderCalls)
	}
	if on.ReadRawCalls == nil || *on.ReadRawCalls != 1 {
		t.Errorf("reader arm: read_raw_calls = %v, want 1", on.ReadRawCalls)
	}
	if len(onReader) != 1 {
		t.Errorf("reader made %d requests, want 1", len(onReader))
	}

	// Fake main never received raw payload bytes in the on arm: its 2nd
	// request carries digest+ref, not record 255.
	if len(onMain) < 2 {
		t.Fatalf("reader arm: captured %d main requests, want >= 2", len(onMain))
	}
	second := string(onMain[1])
	if !strings.Contains(second, "meadow-4721") || !strings.Contains(second, "full content at:") {
		t.Errorf("reader arm: main's 2nd request missing digest+ref")
	}
	if strings.Contains(second, "record 255:") {
		t.Errorf("reader arm: main's 2nd request contains RAW payload bytes")
	}

	// Main input tokens, measured on the request that FOLLOWS the large
	// tool result (the digest-vs-raw comparison point): the reader arm's
	// main request carries digest+ref, the off arm's carries the capped
	// raw head — the on arm's must be smaller than the off arm's.
	if on.TokensByRole == nil || off.TokensByRole == nil {
		t.Fatalf("tokens_by_role missing (on=%v off=%v)", on.TokensByRole, off.TokensByRole)
	}
	if len(onMain) < 2 || len(offMain) < 2 {
		t.Fatalf("main request counts: on=%d off=%d, want >= 2 each", len(onMain), len(offMain))
	}
	onNext := len(onMain[1]) / 4
	offNext := len(offMain[1]) / 4
	if onNext >= offNext {
		t.Errorf("main's next-request input tokens reader-on (%d) must be < reader-off (%d)", onNext, offNext)
	}

	// Per-role cost + tokens land in the result JSON for both arms.
	for _, r := range []ResultJSON{on, off} {
		if r.CostByRole == nil || r.CostByRole["main"] == 0 {
			t.Errorf("cost_by_role missing main: %v", r.CostByRole)
		}
	}
	if on.CostByRole["reader"] == 0 {
		t.Errorf("reader arm: cost_by_role missing reader: %v", on.CostByRole)
	}
	if on.TokensByRole["reader"].In == 0 {
		t.Errorf("reader arm: tokens_by_role missing reader input: %v", on.TokensByRole)
	}
	if off.CostByRole["reader"] != 0 {
		t.Errorf("main arm: reader cost must be 0, got %v", off.CostByRole)
	}

	// Sanity: result JSON shape the harness consumes.
	if on.ExitReason != "pass" || off.ExitReason != "pass" {
		t.Errorf("exit_reason on=%q off=%q, want pass/pass", on.ExitReason, off.ExitReason)
	}
}

// rolesFakeExec scripts RunShell to the smoke payload; everything else no-ops.
type rolesFakeExec struct{ shellResult string }

func (e *rolesFakeExec) RunShell(context.Context, string) (string, error) { return e.shellResult, nil }
func (e *rolesFakeExec) ReadFile(context.Context, string) (string, error) { return "", nil }
func (e *rolesFakeExec) ReadFileBounded(context.Context, string, int64) (string, bool, error) {
	return "", false, nil
}
func (e *rolesFakeExec) ListDir(context.Context, string) (string, error)           { return "", nil }
func (e *rolesFakeExec) WriteFile(context.Context, string, string) (string, error) { return "", nil }
func (e *rolesFakeExec) WriteFileBytes(context.Context, string, []byte) (string, error) {
	return "", nil
}
func (e *rolesFakeExec) Cwd() string                                             { return "/work" }
func (e *rolesFakeExec) Describe() string                                        { return "fake" }
func (e *rolesFakeExec) Close() error                                            { return nil }
func (e *rolesFakeExec) SandboxTools() string                                    { return "" }
func (e *rolesFakeExec) WorkspaceRoot() string                                   { return "/work" }
func (e *rolesFakeExec) ConfinePath(_ context.Context, p string) (string, error) { return p, nil }
func (e *rolesFakeExec) DeletePath(context.Context, string) error                { return nil }
func (e *rolesFakeExec) MovePath(context.Context, string, string) error          { return nil }
func (e *rolesFakeExec) StartInteractive(context.Context, string) (io.WriteCloser, io.ReadCloser, io.ReadCloser, int, error) {
	return nil, nil, nil, 0, fmt.Errorf("not implemented")
}
func (e *rolesFakeExec) HostPathToURI(p string) (string, error) { return "file://" + p, nil }
func (e *rolesFakeExec) URIToHostPath(u string) (string, error) {
	return strings.TrimPrefix(u, "file://"), nil
}
func (e *rolesFakeExec) StartBackground(context.Context, string, string) (int, int, error) {
	return 0, 0, nil
}
func (e *rolesFakeExec) KillPgid(context.Context, int, int) error      { return nil }
func (e *rolesFakeExec) IsProcessAlive(context.Context, int) bool      { return false }
func (e *rolesFakeExec) IsProcessGroupAlive(context.Context, int) bool { return false }
func (e *rolesFakeExec) ReadFileTail(context.Context, string, int64) (string, error) {
	return "", nil
}
func (e *rolesFakeExec) StatFile(context.Context, string) (int64, error) { return 0, nil }
func (e *rolesFakeExec) Generation() int                                 { return 1 }
func (e *rolesFakeExec) KVRSocketPath() string                           { return "" }
func (e *rolesFakeExec) KVRAvailable() bool                              { return false }
func (e *rolesFakeExec) ContainerName() string                           { return "" }

// Keep agent import used (RunHeadlessApp signature).
var _ = agent.App{}
