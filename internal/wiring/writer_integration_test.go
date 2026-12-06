package wiring

// writer_integration_test.go: end-to-end tests for the writer role through
// the real headless path (RunHeadlessApp -> sessionhost -> App.Send) using
// scripted fake main and fake writer HTTP backends and a real DirectExecutor
// on temp git and non-git workspaces.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/agent"
	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/core"
	"github.com/treeol/wakil/internal/core/sessionhost"
	wexec "github.com/treeol/wakil/internal/exec"
	"github.com/treeol/wakil/internal/proxy"
)

type capturedReq struct {
	Model    string          `json:"model"`
	Messages []proxy.Message `json:"messages"`
	Tools    []struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	} `json:"tools"`
}

func (c capturedReq) toolNames() map[string]bool {
	m := make(map[string]bool, len(c.Tools))
	for _, tl := range c.Tools {
		m[tl.Function.Name] = true
	}
	return m
}

func initTempGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello world\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "hello.txt")
	runGit("commit", "-m", "initial")
	return dir
}

func sseWriteFrames(w http.ResponseWriter, frames []string, inTok, outTok, cachedTok int, costUSD float64) {
	w.Header().Set("Content-Type", "text/event-stream")
	fl, _ := w.(http.Flusher)
	for _, f := range frames {
		fmt.Fprintf(w, "data: %s\n\n", f)
		if fl != nil {
			fl.Flush()
		}
	}
	fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":null}],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":%d,\"prompt_tokens_details\":{\"cached_tokens\":%d},\"cost\":%g}}\n\n",
		inTok, outTok, cachedTok, costUSD)
	if fl != nil {
		fl.Flush()
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
	if fl != nil {
		fl.Flush()
	}
}

func newRealHeadlessWriterApp(t *testing.T, serverURL, workdir, writerModel string) *agent.App {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	cfg := config.DefaultConfig()
	cfg.BaseURL = serverURL
	cfg.ExecMode = "direct"
	cfg.WorkDir = workdir
	cfg.HostWorkDir = workdir
	cfg.Endpoints = map[string]config.EndpointConfig{
		"test": {
			Kind:    config.EndpointKindOpenAI,
			BaseURL: serverURL,
			Model:   "main-model",
		},
	}
	cfg.EndpointName = "test"
	if writerModel != "" {
		cfg.Roles.Writer = &config.WriterRoleConfig{Model: writerModel}
	}
	exe, err := wexec.NewDirectExecutor(workdir)
	if err != nil {
		t.Fatal(err)
	}
	app := &agent.App{
		Cfg: cfg,
		Client: &proxy.Client{
			BaseURL:         serverURL,
			Kind:            config.EndpointKindOpenAI,
			Model:           "main-model",
			ConfiguredModel: "main-model",
			ChatID:          agent.NewChatID(),
			HTTP:            &http.Client{},
		},
		Exec:        exe,
		Tools:       agent.BuildTools(cfg, workdir, nil, ""),
		Confirm:     func(_, _, _ string, _ bool) bool { return true },
		Out:         io.Discard,
		AgentPrompt: "You are a test agent.",
		RetryDelay:  noDelay,
	}
	app.Costs = proxy.NewCostTracker()
	return app
}

func lastToolResultText(req capturedReq) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == "tool" && req.Messages[i].Content != nil {
			return *req.Messages[i].Content
		}
	}
	return ""
}

// TestWriterIntegration_WriteReviseChecksAndCosts exercises:
// - main has no direct write/edit tools and DOES have write + revise
// - writer produces files (including one outside listed files, flagged explicitly)
// - failing check output reaches main raw (even when reader role is ALSO on)
// - revise continues writer context and fixes the failure
// - costs and tokens for main and writer both land in --result-json
func TestWriterIntegration_WriteReviseChecksAndCosts(t *testing.T) {
	dir := initTempGitRepo(t)

	var mu sync.Mutex
	var mainReqs, writerReqs []capturedReq
	mainStep := 0
	writerStep := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req capturedReq
		_ = json.Unmarshal(body, &req)

		mu.Lock()
		defer mu.Unlock()
		switch req.Model {
		case "writer-model":
			checkRoleHeaders(t, "write/revise", []roleHeaderCapture{captureRoleHeaders(r.Header)}, "Bearer fixture-writer")
			writerReqs = append(writerReqs, req)
			writerStep++
			switch writerStep {
			case 1:
				// Writer round 1: edit hello.txt with a bug AND touch extra.txt outside listed files.
				frames := toolCallFrames("w1", "write_file", `{"path":"hello.txt","content":"broken value\n"}`)
				sseWriteFrames(w, frames, 500, 80, 100, 0.01)
			case 2:
				frames := toolCallFrames("w2", "write_file", `{"path":"extra.txt","content":"side note\n"}`)
				sseWriteFrames(w, frames, 600, 60, 200, 0.01)
			case 3:
				sseWriteFrames(w, []string{contentChunk("Updated hello.txt and added extra.txt.")}, 700, 40, 300, 0.01)
			case 4:
				// Revise round 2: writer sees its prior conversation + revise notes and fixes hello.txt.
				frames := toolCallFrames("w3", "write_file", `{"path":"hello.txt","content":"fixed value\n"}`)
				sseWriteFrames(w, frames, 800, 60, 400, 0.02)
			default:
				sseWriteFrames(w, []string{contentChunk("Fixed hello.txt to contain fixed value.")}, 900, 40, 500, 0.01)
			}
		case "reader-model":
			t.Errorf("reader must NEVER condense write/revise results, but reader-model was called")
			sseWriteFrames(w, []string{contentChunk("should not happen")}, 10, 10, 0, 0.001)
		default:
			mainReqs = append(mainReqs, req)
			mainStep++
			switch mainStep {
			case 1:
				// Main calls write() with a check that prints RAW_CHECK_FAILURE_MARKER_42 on mismatch.
				args := `{"spec":"update hello.txt to say fixed value","files":["hello.txt"],"checks":["python3 -c \"import sys; s=open('hello.txt').read(); sys.exit(0) if 'fixed value' in s else (print('RAW_CHECK_FAILURE_MARKER_42'), sys.exit(1))\""]}`
				sseWriteFrames(w, toolCallFrames("m1", "write", args), 1000, 100, 200, 0.05)
			case 2:
				// Main sees the raw check failure and calls revise().
				sseWriteFrames(w, toolCallFrames("m2", "revise", `{"notes":"Check failed: replace broken value with fixed value in hello.txt"}`), 1500, 90, 400, 0.04)
			default:
				sseWriteFrames(w, []string{contentChunk("Done: hello.txt fixed and check passed.")}, 2000, 50, 600, 0.03)
			}
		}
	}))
	defer srv.Close()

	app := newRealHeadlessWriterApp(t, srv.URL, dir, "writer-model")
	app.Cfg.APIKey = "fixture-global"
	app.Cfg.Endpoints = map[string]config.EndpointConfig{"writer-ep": {
		Kind: config.EndpointKindOpenAI, BaseURL: strings.Replace(srv.URL, "127.0.0.1", "localhost", 1), Model: "writer-model", AuthHeader: "Bearer fixture-writer",
	}}
	app.Cfg.Roles.Writer.Endpoint = "writer-ep"
	// Also enable the reader with a tiny threshold to prove write/revise bypass the reader.
	app.Cfg.Roles.Reader.Model = "reader-model"
	app.Cfg.Roles.Reader.ThresholdTokens = 10

	resultPath := filepath.Join(t.TempDir(), "result.json")
	var out strings.Builder
	code := RunHeadlessApp(context.Background(), app, "Update hello.txt", false, HeadlessOptions{Auto: true, AllowExternal: true, ResultJSON: resultPath}, &out)
	if code != ExitOK {
		t.Fatalf("RunHeadlessApp exit=%d, want ExitOK; out:\n%s", code, out.String())
	}

	// 1. Main had no direct edit tools and had write + revise.
	if len(mainReqs) < 3 {
		t.Fatalf("expected >= 3 main requests, got %d", len(mainReqs))
	}
	mainTools := mainReqs[0].toolNames()
	for _, forbidden := range []string{"write_file", "write_binary_file", "delete_file", "move_file", "apply_skill_template"} {
		if mainTools[forbidden] {
			t.Errorf("main tool list must NOT include %q when writer is on", forbidden)
		}
	}
	if !mainTools["write"] || !mainTools["revise"] {
		t.Errorf("main tool list must include write and revise; got %v", mainTools)
	}
	// Block 4: at the default direct_edit_max_lines (20), edit_file stays.
	if !mainTools["edit_file"] {
		t.Errorf("main tool list must include edit_file at the default direct-edit limit; got %v", mainTools)
	}

	// 2. First write return reached main RAW with diff, outside-listed-files notice, and raw failing check output.
	writeRet := lastToolResultText(mainReqs[1])
	if strings.Contains(writeRet, "queued as op-") || app.BackgroundWriterJobs() != 0 {
		t.Errorf("write without background must run synchronously: jobs=%d, result=%q", app.BackgroundWriterJobs(), writeRet)
	}
	for _, want := range []string{
		"RAW_CHECK_FAILURE_MARKER_42",
		"extra.txt",
		"Files changed outside listed files",
		"-hello world",
		"+broken value",
		"FAIL",
	} {
		if !strings.Contains(writeRet, want) {
			t.Errorf("write() return missing %q:\n%s", want, writeRet)
		}
	}

	// 3. Revise continued writer context (4th writer request has prior writer messages) and fixed hello.txt.
	if len(writerReqs) < 5 {
		t.Fatalf("expected >= 5 writer requests, got %d", len(writerReqs))
	}
	if len(writerReqs[3].Messages) <= len(writerReqs[0].Messages) {
		t.Errorf("revise must continue writer context: round2 msgs=%d, round1 msgs=%d",
			len(writerReqs[3].Messages), len(writerReqs[0].Messages))
	}
	// Writer must NOT see the main conversation prompt.
	for _, m := range writerReqs[0].Messages {
		if m.Content != nil && strings.Contains(*m.Content, "You are a test agent.") {
			t.Errorf("writer must not see main system prompt")
		}
	}
	// Disk has the fixed file.
	gotBytes, err := os.ReadFile(filepath.Join(dir, "hello.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(gotBytes) != "fixed value\n" {
		t.Errorf("hello.txt = %q, want %q", string(gotBytes), "fixed value\n")
	}

	// 4. Revise return shows PASS check and cumulative diff with fixed value.
	reviseRet := lastToolResultText(mainReqs[2])
	if !strings.Contains(reviseRet, "PASS") || !strings.Contains(reviseRet, "+fixed value") {
		t.Errorf("revise() return missing PASS or +fixed value:\n%s", reviseRet)
	}

	// 5. Result JSON contains both main and writer costs and tokens (exact sum, no double counting).
	rawRes, err := os.ReadFile(resultPath)
	if err != nil {
		t.Fatal(err)
	}
	var res ResultJSON
	if err := json.Unmarshal(rawRes, &res); err != nil {
		t.Fatal(err)
	}
	if got := res.CostByRole[proxy.CostCatMain]; got < 0.119 || got > 0.121 {
		t.Errorf("cost_by_role[main] = %v, want 0.12", got)
	}
	if got := res.CostByRole[proxy.CostCatWriter]; got < 0.059 || got > 0.061 {
		t.Errorf("cost_by_role[writer] = %v, want 0.06", got)
	}
	if res.CostByRole[proxy.CostCatSubagent] != 0 {
		t.Errorf("writer cost must not leak into subagent bucket: %v", res.CostByRole)
	}
	wt := res.TokensByRole[proxy.CostCatWriter]
	if wt.In != 3500 || wt.Out != 280 || wt.Cached != 1500 {
		t.Errorf("tokens_by_role[writer] = %+v, want {In:3500 Out:280 Cached:1500}", wt)
	}
	if res.WriterCalls == nil || *res.WriterCalls != 1 {
		t.Errorf("writer_calls = %v, want 1", res.WriterCalls)
	}
	if res.WriterRevisions == nil || *res.WriterRevisions != 1 {
		t.Errorf("writer_revisions = %v, want 1", res.WriterRevisions)
	}
}

// TestWriterIntegration_RoundCap verifies max_rounds enforcement (1 write +
// max_rounds-1 revise; next revise returns "round cap reached" with current
// diff and check results without calling writer).
func TestWriterIntegration_RoundCap(t *testing.T) {
	dir := initTempGitRepo(t)
	var mu sync.Mutex
	var mainReqs []capturedReq
	writerCalls := 0
	mainStep := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req capturedReq
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		defer mu.Unlock()
		if req.Model == "writer-model" {
			writerCalls++
			switch writerCalls {
			case 1:
				sseWriteFrames(w, toolCallFrames("w1", "write_file", `{"path":"hello.txt","content":"round1\n"}`), 100, 20, 0, 0.01)
			case 2:
				sseWriteFrames(w, []string{contentChunk("round 1 done")}, 100, 20, 0, 0.01)
			case 3:
				sseWriteFrames(w, toolCallFrames("w2", "write_file", `{"path":"hello.txt","content":"round2\n"}`), 100, 20, 0, 0.01)
			default:
				sseWriteFrames(w, []string{contentChunk("round 2 done")}, 100, 20, 0, 0.01)
			}
			return
		}
		mainReqs = append(mainReqs, req)
		mainStep++
		switch mainStep {
		case 1:
			sseWriteFrames(w, toolCallFrames("m1", "write", `{"spec":"edit hello","files":["hello.txt"],"checks":["grep -q never hello.txt"]}`), 100, 20, 0, 0.01)
		case 2:
			sseWriteFrames(w, toolCallFrames("m2", "revise", `{"notes":"try round 2"}`), 100, 20, 0, 0.01)
		case 3:
			// Exceeds max_rounds=2 -> must hit round cap without calling writer!
			sseWriteFrames(w, toolCallFrames("m3", "revise", `{"notes":"try round 3"}`), 100, 20, 0, 0.01)
		default:
			sseWriteFrames(w, []string{contentChunk("Stopped at round cap.")}, 100, 20, 0, 0.01)
		}
	}))
	defer srv.Close()

	app := newRealHeadlessWriterApp(t, srv.URL, dir, "writer-model")
	app.Cfg.Roles.Writer.MaxRounds = 2

	var out strings.Builder
	code := RunHeadlessApp(context.Background(), app, "edit hello", false, HeadlessOptions{Auto: true}, &out)
	if code != ExitOK {
		t.Fatalf("exit=%d; out:\n%s", code, out.String())
	}
	if writerCalls != 4 {
		t.Errorf("writer HTTP calls = %d, want 4 (2 rounds of 2 calls; 3rd revise must not call writer)", writerCalls)
	}
	if len(mainReqs) < 4 {
		t.Fatalf("mainReqs = %d, want >= 4", len(mainReqs))
	}
	capRet := lastToolResultText(mainReqs[3])
	if !strings.Contains(capRet, "round cap reached") || !strings.Contains(capRet, "+round2") || !strings.Contains(capRet, "FAIL") {
		t.Errorf("round cap return missing expected text/diff/checks:\n%s", capRet)
	}
}

// TestWriterIntegration_BackendErrorAndTimeoutRollback proves that a backend
// error or timeout mid-write rolls back ALL working tree changes (both
// write_file and run_shell mutations) and preserves pre-existing dirty state.
func TestWriterIntegration_BackendErrorAndTimeoutRollback(t *testing.T) {
	cases := []struct {
		name     string
		mode     string // "error" or "timeout"
		timeoutS int
		wantSub  string
	}{
		{"backend_error", "error", 30, "working tree restored"},
		{"timeout", "timeout", 1, "working tree restored"},
		{"empty_result", "empty", 30, "working tree restored"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := initTempGitRepo(t)
			// Pre-existing uncommitted edit + untracked file that MUST survive rollback.
			if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("pre-dirty\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "pre_untracked.txt"), []byte("keep me\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			var mu sync.Mutex
			var mainReqs []capturedReq
			writerStep := 0
			mainStep := 0

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/chat/completions" {
					http.NotFound(w, r)
					return
				}
				body, _ := io.ReadAll(r.Body)
				var req capturedReq
				_ = json.Unmarshal(body, &req)
				mu.Lock()
				if req.Model == "writer-model" {
					if tc.mode == "empty" {
						mu.Unlock()
						// Empty text + zero workspace changes → empty result → rollback/error.
						sseWriteFrames(w, []string{contentChunk("   ")}, 100, 5, 0, 0.01)
						return
					}
					writerStep++
					step := writerStep
					mu.Unlock()
					switch step {
					case 1:
						// Mutate existing file via write_file.
						sseWriteFrames(w, toolCallFrames("w1", "write_file", `{"path":"hello.txt","content":"HALF WRITTEN\n"}`), 100, 20, 0, 0.01)
					case 2:
						// Create a new file via run_shell (non-destructive command).
						sseWriteFrames(w, toolCallFrames("w2", "run_shell", `{"command":"touch shell_created.txt"}`), 100, 20, 0, 0.01)
					default:
						if tc.mode == "timeout" {
							select {
							case <-time.After(3 * time.Second):
							case <-r.Context().Done():
							}
							return
						}
						http.Error(w, "writer backend exploded", http.StatusInternalServerError)
					}
					return
				}
				mainReqs = append(mainReqs, req)
				mainStep++
				step := mainStep
				mu.Unlock()
				if step == 1 {
					sseWriteFrames(w, toolCallFrames("m1", "write", `{"spec":"change hello","files":["hello.txt"]}`), 100, 20, 0, 0.01)
				} else {
					sseWriteFrames(w, []string{contentChunk("Reported writer failure.")}, 100, 20, 0, 0.01)
				}
			}))
			defer srv.Close()

			app := newRealHeadlessWriterApp(t, srv.URL, dir, "writer-model")
			app.Cfg.Roles.Writer.TimeoutSeconds = tc.timeoutS

			var out strings.Builder
			code := RunHeadlessApp(context.Background(), app, "change hello", false, HeadlessOptions{Auto: true}, &out)
			if code != ExitOK {
				t.Fatalf("exit=%d; out:\n%s", code, out.String())
			}

			if len(mainReqs) < 2 {
				t.Fatalf("expected >= 2 main reqs, got %d", len(mainReqs))
			}
			toolRet := lastToolResultText(mainReqs[1])
			if !strings.Contains(toolRet, tc.wantSub) {
				t.Errorf("tool return missing %q:\n%s", tc.wantSub, toolRet)
			}

			// Verify working tree is byte-identical to pre-call state.
			gotHello, err := os.ReadFile(filepath.Join(dir, "hello.txt"))
			if err != nil {
				t.Fatal(err)
			}
			if string(gotHello) != "pre-dirty\n" {
				t.Errorf("hello.txt after rollback = %q, want %q", string(gotHello), "pre-dirty\n")
			}
			gotKeep, err := os.ReadFile(filepath.Join(dir, "pre_untracked.txt"))
			if err != nil {
				t.Fatal(err)
			}
			if string(gotKeep) != "keep me\n" {
				t.Errorf("pre_untracked.txt after rollback = %q, want %q", string(gotKeep), "keep me\n")
			}
			if _, err := os.Stat(filepath.Join(dir, "shell_created.txt")); !os.IsNotExist(err) {
				t.Errorf("shell_created.txt must be removed on rollback, stat err=%v", err)
			}
		})
	}
}

// TestWriterIntegration_ExcludedToolsBlocked proves the writer's tool list
// excludes write/revise/mashura/subagents/memory AND that even if the writer
// model hallucinates calls to them, dispatch rejects them.
func TestWriterIntegration_ExcludedToolsBlocked(t *testing.T) {
	dir := initTempGitRepo(t)
	var mu sync.Mutex
	var writerReqs []capturedReq
	writerStep := 0
	mainStep := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req capturedReq
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		defer mu.Unlock()
		if req.Model == "writer-model" {
			writerReqs = append(writerReqs, req)
			writerStep++
			switch writerStep {
			case 1:
				sseWriteFrames(w, toolCallFrames("x1", "write", `{"spec":"nested"}`), 100, 20, 0, 0.01)
			case 2:
				sseWriteFrames(w, toolCallFrames("x2", "revise", `{"notes":"nested"}`), 100, 20, 0, 0.01)
			case 3:
				sseWriteFrames(w, toolCallFrames("x3", "mashura__review", `{"focus":"x"}`), 100, 20, 0, 0.01)
			case 4:
				sseWriteFrames(w, toolCallFrames("x4", "dispatch_subagent", `{"task":"x","class":"read"}`), 100, 20, 0, 0.01)
			case 5:
				sseWriteFrames(w, toolCallFrames("x5", "memory_put", `{"key":"k","value":"v","kind":"note"}`), 100, 20, 0, 0.01)
			default:
				sseWriteFrames(w, []string{contentChunk("Could not call excluded tools.")}, 100, 20, 0, 0.01)
			}
			return
		}
		mainStep++
		if mainStep == 1 {
			sseWriteFrames(w, toolCallFrames("m1", "write", `{"spec":"test exclusions","files":["hello.txt"]}`), 100, 20, 0, 0.01)
		} else {
			sseWriteFrames(w, []string{contentChunk("Done.")}, 100, 20, 0, 0.01)
		}
	}))
	defer srv.Close()

	app := newRealHeadlessWriterApp(t, srv.URL, dir, "writer-model")
	var out strings.Builder
	code := RunHeadlessApp(context.Background(), app, "test exclusions", false, HeadlessOptions{Auto: true}, &out)
	if code != ExitOK {
		t.Fatalf("exit=%d; out:\n%s", code, out.String())
	}
	if len(writerReqs) < 6 {
		t.Fatalf("expected 6 writer requests, got %d", len(writerReqs))
	}
	// Schema exclusions.
	wt := writerReqs[0].toolNames()
	for _, excluded := range []string{"write", "revise", "mashura__review", "dispatch_subagent", "dispatch_subagents", "memory_put", "memory_get", "memory_search"} {
		if wt[excluded] {
			t.Errorf("writer tool schema must not expose %q", excluded)
		}
	}
	for _, required := range []string{"read_file", "edit_file", "write_file", "run_shell"} {
		if !wt[required] {
			t.Errorf("writer tool schema missing %q", required)
		}
	}
	// Dispatch-level rejection for each hallucinated excluded call.
	for i := 1; i <= 5; i++ {
		got := lastToolResultText(writerReqs[i])
		if !strings.Contains(got, "ERROR:") {
			t.Errorf("writer step %d excluded tool call was not rejected: %q", i, got)
		}
	}
}

// TestWriterIntegration_OffRestoresMainWriteTools checks the very next main
// request without replacing either the App or the headless host session.
func TestWriterIntegration_OffRestoresMainWriteTools(t *testing.T) {
	for _, scenario := range []string{"idle", "main_in_flight", "writer_in_flight", "after_writer_failure"} {
		t.Run(scenario, func(t *testing.T) { testWriterOffRestoresTools(t, scenario) })
	}
}

func testWriterOffRestoresTools(t *testing.T, scenario string) {
	dir := initTempGitRepo(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var mu sync.Mutex
	var requests []capturedReq
	paused := make(chan struct{}, 1)
	release := make(chan struct{})
	pause := func(r *http.Request) {
		select {
		case paused <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-ctx.Done():
		case <-r.Context().Done():
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var req capturedReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid test request", http.StatusBadRequest)
			return
		}
		if req.Model == "writer-model" {
			if scenario == "writer_in_flight" {
				pause(r)
			}
			http.Error(w, "scripted writer failure", http.StatusBadRequest)
			return
		}
		mu.Lock()
		requests = append(requests, req)
		step := len(requests)
		mu.Unlock()
		var frames []string
		switch {
		case step == 1 && scenario == "main_in_flight":
			pause(r)
			frames = toolCallFrames("m_read", "read_file", `{"path":"hello.txt"}`)
		case step == 1 && (scenario == "writer_in_flight" || scenario == "after_writer_failure"):
			frames = toolCallFrames("m_write", "write", `{"spec":"change hello.txt","files":["hello.txt"]}`)
		case step == 2 && scenario != "after_writer_failure", step == 3 && scenario == "after_writer_failure":
			frames = toolCallFrames("m_direct", "write_file", `{"path":"hello.txt","content":"direct write\n"}`)
		default:
			frames = []string{contentChunk("ok")}
		}
		sseWriteFrames(w, frames, 100, 20, 0, 0.01)
	}))
	defer srv.Close()
	// Cancel before closing the server even on an assertion failure while paused.
	defer cancel()

	app := newRealHeadlessWriterApp(t, srv.URL, dir, "writer-model")
	noDirectEdits := 0
	app.Cfg.Roles.Writer.DirectEditMaxLines = &noDirectEdits
	turnFn, err := HostTurnFunc(app, WithResolver(headlessResolver(app, HeadlessOptions{Auto: true})))
	if err != nil {
		t.Fatal(err)
	}
	h := sessionhost.New(turnFn)
	defer h.Close(ctx)
	principal := core.EmbeddedPrincipal()
	sess, err := h.CreateSession(ctx, principal, core.CreateSessionRequest{Workspace: "wsp_local", Title: "headless"})
	if err != nil {
		t.Fatal(err)
	}
	sub, err := h.Subscribe(ctx, principal, sess.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	submit := func(text string) {
		t.Helper()
		if _, err := h.SubmitInput(ctx, principal, core.SubmitInputRequest{SessionID: sess.ID, Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	finish := func() {
		t.Helper()
		if code, msg := consumeTurnEvents(ctx, sub, NewHeadlessWriter(io.Discard)); code != ExitOK {
			t.Fatalf("exit %d: %s", code, msg)
		}
	}
	submit("turn 1")
	inFlight := scenario == "main_in_flight" || scenario == "writer_in_flight"
	if inFlight {
		select {
		case <-paused:
		case <-ctx.Done():
			t.Fatal("scripted backend did not reach the in-flight barrier")
		}
	} else {
		finish()
	}
	handled, _, cmd := agent.HandleTUICommand("/model writer off", app)
	if !handled {
		t.Fatal("/model writer off not handled")
	}
	if cmd != nil {
		_ = cmd()
	}
	if app.EffectiveWriterModel() != "" {
		t.Fatal("writer remained enabled")
	}
	close(release)
	if !inFlight {
		submit("turn 2")
	}
	finish()

	mu.Lock()
	defer mu.Unlock()
	next := 1
	if scenario == "after_writer_failure" {
		next = 2
	}
	if len(requests) <= next {
		t.Fatalf("captured %d main requests, need %d", len(requests), next+1)
	}
	before, after := requests[0].toolNames(), requests[next].toolNames()
	if before["write_file"] || before["edit_file"] || !before["write"] {
		t.Errorf("wrong tools before writer off: %v", before)
	}
	if !after["write_file"] || !after["edit_file"] || after["write"] || after["revise"] {
		t.Errorf("wrong tools on first request after writer off: %v", after)
	}
	if scenario == "writer_in_flight" || scenario == "after_writer_failure" {
		if result := lastToolResultText(requests[1]); !strings.Contains(result, "writer failed") {
			t.Errorf("expected failed writer result, got %q", result)
		}
	}
	got, err := os.ReadFile(filepath.Join(dir, "hello.txt"))
	if err != nil || string(got) != "direct write\n" {
		t.Errorf("direct write did not land: %q, %v", got, err)
	}
}

// TestWriterIntegration_NonGitRollbackAndDiff proves the non-git fallback
// snapshot/diff/rollback path works when the workspace is not a git repo.
func TestWriterIntegration_NonGitRollbackAndDiff(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "doc.txt"), []byte("orig\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var mainReqs []capturedReq
	writerStep := 0
	mainStep := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req capturedReq
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		defer mu.Unlock()
		if req.Model == "writer-model" {
			writerStep++
			switch writerStep {
			case 1:
				sseWriteFrames(w, toolCallFrames("w1", "write_file", `{"path":"doc.txt","content":"corrupt\n"}`), 100, 20, 0, 0.01)
			case 2:
				http.Error(w, "boom", http.StatusInternalServerError)
			case 3:
				sseWriteFrames(w, toolCallFrames("w2", "write_file", `{"path":"doc.txt","content":"good\n"}`), 100, 20, 0, 0.01)
			default:
				sseWriteFrames(w, []string{contentChunk("Updated doc.txt.")}, 100, 20, 0, 0.01)
			}
			return
		}
		mainReqs = append(mainReqs, req)
		mainStep++
		switch mainStep {
		case 1:
			sseWriteFrames(w, toolCallFrames("m1", "write", `{"spec":"attempt 1","files":["doc.txt"]}`), 100, 20, 0, 0.01)
		case 2:
			// After rollback, retry write().
			sseWriteFrames(w, toolCallFrames("m2", "write", `{"spec":"attempt 2","files":["doc.txt"]}`), 100, 20, 0, 0.01)
		default:
			sseWriteFrames(w, []string{contentChunk("done")}, 100, 20, 0, 0.01)
		}
	}))
	defer srv.Close()

	app := newRealHeadlessWriterApp(t, srv.URL, dir, "writer-model")
	var out strings.Builder
	code := RunHeadlessApp(context.Background(), app, "edit doc", false, HeadlessOptions{Auto: true}, &out)
	if code != ExitOK {
		t.Fatalf("exit=%d; out:\n%s", code, out.String())
	}
	if len(mainReqs) < 3 {
		t.Fatalf("mainReqs=%d, want >= 3", len(mainReqs))
	}
	if !strings.Contains(lastToolResultText(mainReqs[1]), "working tree restored") {
		t.Errorf("attempt 1 should report rollback:\n%s", lastToolResultText(mainReqs[1]))
	}
	ret2 := lastToolResultText(mainReqs[2])
	if !strings.Contains(ret2, "-orig") || !strings.Contains(ret2, "+good") {
		t.Errorf("attempt 2 diff missing -orig/+good:\n%s", ret2)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "doc.txt"))
	if string(got) != "good\n" {
		t.Errorf("doc.txt = %q, want good\\n", string(got))
	}
}

// TestWriterIntegration_FailedRevisePreservesRound1AndRestoresStagedIndex
// verifies:
//   - a pre-existing staged change in .git/index survives rollback even if the
//     writer runs `git add` during a failed round
//   - a failed revise() rolls back round 2's mutations and child conversation
//     while preserving round 1's valid changes
//   - a failed new write() clears activeWriter so a following revise() refuses
//     instead of operating on a stale prior run
func TestWriterIntegration_FailedRevisePreservesRound1AndRestoresStagedIndex(t *testing.T) {
	dir := initTempGitRepo(t)
	// Create a staged file in the real .git/index before any writer runs.
	if err := os.WriteFile(filepath.Join(dir, "staged.txt"), []byte("staged content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", dir, "add", "staged.txt").CombinedOutput(); err != nil {
		t.Fatalf("git add staged.txt: %v (%s)", err, out)
	}

	var mu sync.Mutex
	var mainReqs []capturedReq
	writerStep := 0
	mainStep := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req capturedReq
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		defer mu.Unlock()
		if req.Model == "writer-model" {
			writerStep++
			switch writerStep {
			case 1:
				// Round 1 of write #1: valid edit.
				sseWriteFrames(w, toolCallFrames("w1", "write_file", `{"path":"hello.txt","content":"round1 ok\n"}`), 100, 20, 0, 0.01)
			case 2:
				sseWriteFrames(w, []string{contentChunk("Round 1 done.")}, 100, 20, 0, 0.01)
			case 3:
				// Revise round 2: corrupt hello.txt and mutate real .git/index via git add, then fail!
				sseWriteFrames(w, toolCallFrames("w2", "write_file", `{"path":"hello.txt","content":"BAD ROUND 2\n"}`), 100, 20, 0, 0.01)
			case 4:
				sseWriteFrames(w, toolCallFrames("w3", "run_shell", `{"command":"git add hello.txt"}`), 100, 20, 0, 0.01)
			case 5:
				http.Error(w, "revise boom", http.StatusInternalServerError)
			default:
				// New write #2 fails immediately so activeWriter must be cleared.
				http.Error(w, "write2 boom", http.StatusInternalServerError)
			}
			return
		}
		mainReqs = append(mainReqs, req)
		mainStep++
		switch mainStep {
		case 1:
			sseWriteFrames(w, toolCallFrames("m1", "write", `{"spec":"write 1","files":["hello.txt"]}`), 100, 20, 0, 0.01)
		case 2:
			sseWriteFrames(w, toolCallFrames("m2", "revise", `{"notes":"try round 2"}`), 100, 20, 0, 0.01)
		case 3:
			// Now start a new write #2 that will fail.
			sseWriteFrames(w, toolCallFrames("m3", "write", `{"spec":"write 2","files":["hello.txt"]}`), 100, 20, 0, 0.01)
		case 4:
			// Calling revise() after failed write #2 must refuse (no stale run).
			sseWriteFrames(w, toolCallFrames("m4", "revise", `{"notes":"should fail"}`), 100, 20, 0, 0.01)
		default:
			sseWriteFrames(w, []string{contentChunk("done")}, 100, 20, 0, 0.01)
		}
	}))
	defer srv.Close()

	app := newRealHeadlessWriterApp(t, srv.URL, dir, "writer-model")
	var out strings.Builder
	code := RunHeadlessApp(context.Background(), app, "test revise rollback", false, HeadlessOptions{Auto: true}, &out)
	if code != ExitOK {
		t.Fatalf("exit=%d; out:\n%s", code, out.String())
	}
	if len(mainReqs) < 5 {
		t.Fatalf("expected >= 5 main reqs, got %d", len(mainReqs))
	}
	// After failed revise, hello.txt must retain round 1's valid content.
	gotHello, err := os.ReadFile(filepath.Join(dir, "hello.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(gotHello) != "round1 ok\n" {
		t.Errorf("hello.txt = %q, want round1 ok\\n (failed revise must preserve round 1)", string(gotHello))
	}
	// Staged index must contain staged.txt and NOT hello.txt (restored .git/index).
	stagedOut, err := exec.Command("git", "-C", dir, "diff", "--cached", "--name-only").CombinedOutput()
	if err != nil {
		t.Fatalf("git diff --cached: %v (%s)", err, stagedOut)
	}
	staged := strings.TrimSpace(string(stagedOut))
	if staged != "staged.txt" {
		t.Errorf("staged files after rollback = %q, want %q", staged, "staged.txt")
	}
	// Calling revise() after failed write #2 must return "no active write run".
	revAfterFailedWrite := lastToolResultText(mainReqs[4])
	if !strings.Contains(revAfterFailedWrite, "no active write run") {
		t.Errorf("revise after failed write() should error with no active write run, got:\n%s", revAfterFailedWrite)
	}
}

// TestWriterIntegration_DestructiveCheckGated proves check commands passed to
// write(checks=[...]) go through a.Confirm("run_shell", ...) and cannot bypass
// the destructive-shell gate when --allow-destructive is not set.
func TestWriterIntegration_DestructiveCheckGated(t *testing.T) {
	dir := initTempGitRepo(t)
	var mu sync.Mutex
	var mainReqs []capturedReq
	writerStep := 0
	mainStep := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req capturedReq
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		defer mu.Unlock()
		if req.Model == "writer-model" {
			writerStep++
			if writerStep == 1 {
				sseWriteFrames(w, toolCallFrames("w1", "write_file", `{"path":"hello.txt","content":"updated\n"}`), 100, 20, 0, 0.01)
			} else {
				sseWriteFrames(w, []string{contentChunk("done")}, 100, 20, 0, 0.01)
			}
			return
		}
		mainReqs = append(mainReqs, req)
		mainStep++
		if mainStep == 1 {
			sseWriteFrames(w, toolCallFrames("m1", "write", `{"spec":"edit","files":["hello.txt"],"checks":["rm -rf hello.txt"]}`), 100, 20, 0, 0.01)
		} else {
			sseWriteFrames(w, []string{contentChunk("check declined")}, 100, 20, 0, 0.01)
		}
	}))
	defer srv.Close()

	app := newRealHeadlessWriterApp(t, srv.URL, dir, "writer-model")
	var out strings.Builder
	// Auto: true, AllowDestructive: false -> destructive check MUST be declined, NOT executed.
	_ = RunHeadlessApp(context.Background(), app, "edit with destructive check", false, HeadlessOptions{Auto: true}, &out)

	// hello.txt must still exist with "updated\n" (rm -rf was blocked!).
	got, err := os.ReadFile(filepath.Join(dir, "hello.txt"))
	if err != nil {
		t.Fatalf("hello.txt was deleted — destructive check bypassed gate!: %v", err)
	}
	if string(got) != "updated\n" {
		t.Errorf("hello.txt = %q, want updated\\n", string(got))
	}
	if len(mainReqs) >= 2 && !strings.Contains(lastToolResultText(mainReqs[1]), "DECLINED") {
		t.Errorf("expected DECLINED in check result, got:\n%s", lastToolResultText(mainReqs[1]))
	}
}

// TestWriterIntegration_UnbornHeadGitRepo proves snapshot, diff, and rollback
// all work cleanly in a git repository with no commits yet (unborn HEAD).
func TestWriterIntegration_UnbornHeadGitRepo(t *testing.T) {
	dir := t.TempDir()
	if out, err := exec.Command("git", "-C", dir, "init").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v (%s)", err, out)
	}
	if err := os.WriteFile(filepath.Join(dir, "seed.txt"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var mainReqs []capturedReq
	writerStep := 0
	mainStep := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req capturedReq
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		defer mu.Unlock()
		if req.Model == "writer-model" {
			writerStep++
			switch writerStep {
			case 1:
				sseWriteFrames(w, toolCallFrames("w1", "write_file", `{"path":"seed.txt","content":"broken\n"}`), 100, 20, 0, 0.01)
			case 2:
				http.Error(w, "fail", http.StatusInternalServerError)
			case 3:
				sseWriteFrames(w, toolCallFrames("w2", "write_file", `{"path":"seed.txt","content":"ok\n"}`), 100, 20, 0, 0.01)
			default:
				sseWriteFrames(w, []string{contentChunk("Updated seed.txt.")}, 100, 20, 0, 0.01)
			}
			return
		}
		mainReqs = append(mainReqs, req)
		mainStep++
		switch mainStep {
		case 1:
			sseWriteFrames(w, toolCallFrames("m1", "write", `{"spec":"attempt 1","files":["seed.txt"]}`), 100, 20, 0, 0.01)
		case 2:
			sseWriteFrames(w, toolCallFrames("m2", "write", `{"spec":"attempt 2","files":["seed.txt"]}`), 100, 20, 0, 0.01)
		default:
			sseWriteFrames(w, []string{contentChunk("done")}, 100, 20, 0, 0.01)
		}
	}))
	defer srv.Close()

	app := newRealHeadlessWriterApp(t, srv.URL, dir, "writer-model")
	var out strings.Builder
	code := RunHeadlessApp(context.Background(), app, "edit seed", false, HeadlessOptions{Auto: true}, &out)
	if code != ExitOK {
		t.Fatalf("exit=%d; out:\n%s", code, out.String())
	}
	if len(mainReqs) < 3 {
		t.Fatalf("mainReqs=%d, want >= 3", len(mainReqs))
	}
	if !strings.Contains(lastToolResultText(mainReqs[1]), "working tree restored") {
		t.Errorf("attempt 1 should report rollback:\n%s", lastToolResultText(mainReqs[1]))
	}
	if !strings.Contains(lastToolResultText(mainReqs[2]), "+ok") {
		t.Errorf("attempt 2 should return diff with +ok:\n%s", lastToolResultText(mainReqs[2]))
	}
	got, _ := os.ReadFile(filepath.Join(dir, "seed.txt"))
	if string(got) != "ok\n" {
		t.Errorf("seed.txt = %q, want ok\\n", string(got))
	}
}

// TestWriterIntegration_ExhaustedWriterRollsBack verifies that when a writer
// hits its iteration limit (non-TurnFinal / exhausted) even if it emits text
// on the forced-final step, the partial edits are rolled back.
func TestWriterIntegration_ExhaustedWriterRollsBack(t *testing.T) {
	dir := initTempGitRepo(t)
	var mu sync.Mutex
	var mainReqs []capturedReq
	writerCalls := 0
	mainStep := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req capturedReq
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		defer mu.Unlock()
		if req.Model == "writer-model" {
			writerCalls++
			if writerCalls == 1 {
				// First step modifies hello.txt.
				sseWriteFrames(w, toolCallFrames("w1", "write_file", `{"path":"hello.txt","content":"PARTIAL\n"}`), 100, 20, 0, 0.01)
				return
			}
			// Keep emitting tool calls until the harness forces finish (iter == 40),
			// then return partial text on the forced-final prompt.
			if writerCalls <= 40 {
				sseWriteFrames(w, toolCallFrames(fmt.Sprintf("w%d", writerCalls), "read_file", `{"path":"hello.txt"}`), 50, 10, 0, 0.001)
				return
			}
			sseWriteFrames(w, []string{contentChunk("Hit iteration cap with partial edit.")}, 50, 10, 0, 0.001)
			return
		}
		mainReqs = append(mainReqs, req)
		mainStep++
		if mainStep == 1 {
			sseWriteFrames(w, toolCallFrames("m1", "write", `{"spec":"loop forever","files":["hello.txt"]}`), 100, 20, 0, 0.01)
		} else {
			sseWriteFrames(w, []string{contentChunk("reported exhaustion")}, 100, 20, 0, 0.01)
		}
	}))
	defer srv.Close()

	app := newRealHeadlessWriterApp(t, srv.URL, dir, "writer-model")
	app.Cfg.Roles.Writer.MaxSteps = 40
	var out strings.Builder
	code := RunHeadlessApp(context.Background(), app, "loop test", false, HeadlessOptions{Auto: true}, &out)
	if code != ExitOK {
		t.Fatalf("exit=%d; out:\n%s", code, out.String())
	}
	if len(mainReqs) < 2 {
		t.Fatalf("mainReqs=%d, want >= 2", len(mainReqs))
	}
	ret := lastToolResultText(mainReqs[1])
	if !strings.Contains(ret, "working tree restored") {
		t.Errorf("exhausted writer must roll back; got:\n%s", ret)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "hello.txt"))
	if string(got) != "hello world\n" {
		t.Errorf("hello.txt = %q, want hello world\\n (rolled back)", string(got))
	}
}

// TestWriterIntegration_LargeGitIndexAndSubdirFallback verifies two critical
// real-world git edge cases:
//  1. A git repo with ~2,000 tracked files (~150 KiB .git/index — well above
//     Linux MAX_ARG_STRLEN 128 KiB) backs up and restores .git/index intact on
//     rollback without hitting E2BIG or deleting staged changes.
//  2. Launching Wakil inside a subdirectory of a git repo falls back cleanly
//     to the workspace-scoped snapshot so diff and rollback only touch files
//     under WorkspaceRoot() with exact workspace-relative paths.
func TestWriterIntegration_LargeGitIndexAndSubdirFallback(t *testing.T) {
	t.Run("large_git_index_rollback", func(t *testing.T) {
		dir := initTempGitRepo(t)
		// Create 1,600 tracked files so .git/index exceeds Linux MAX_ARG_STRLEN (128 KiB).
		for i := 0; i < 1600; i++ {
			name := fmt.Sprintf("f_%04d_padding_name_for_large_git_index_test.txt", i)
			if err := os.WriteFile(filepath.Join(dir, name), []byte("x\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if out, err := exec.Command("git", "-C", dir, "add", "-A").CombinedOutput(); err != nil {
			t.Fatalf("git add: %v (%s)", err, out)
		}
		if out, err := exec.Command("git", "-C", dir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "many files").CombinedOutput(); err != nil {
			t.Fatalf("git commit: %v (%s)", err, out)
		}
		// Add a pre-existing staged change that MUST survive rollback.
		if err := os.WriteFile(filepath.Join(dir, "staged_keep.txt"), []byte("keep staged\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("git", "-C", dir, "add", "staged_keep.txt").CombinedOutput(); err != nil {
			t.Fatalf("git add staged_keep: %v (%s)", err, out)
		}
		st, err := os.Stat(filepath.Join(dir, ".git", "index"))
		if err != nil {
			t.Fatal(err)
		}
		if st.Size() < 130*1024 {
			t.Fatalf("expected .git/index >= 130 KiB to exceed MAX_ARG_STRLEN, got %d bytes", st.Size())
		}

		var mu sync.Mutex
		var mainReqs []capturedReq
		writerStep, mainStep := 0, 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/chat/completions" {
				http.NotFound(w, r)
				return
			}
			body, _ := io.ReadAll(r.Body)
			var req capturedReq
			_ = json.Unmarshal(body, &req)
			mu.Lock()
			defer mu.Unlock()
			if req.Model == "writer-model" {
				writerStep++
				switch writerStep {
				case 1:
					sseWriteFrames(w, toolCallFrames("w1", "write_file", `{"path":"hello.txt","content":"CORRUPTED\n"}`), 100, 20, 0, 0.01)
				case 2:
					sseWriteFrames(w, toolCallFrames("w2", "run_shell", `{"command":"git add hello.txt"}`), 100, 20, 0, 0.01)
				default:
					http.Error(w, "boom", http.StatusInternalServerError)
				}
				return
			}
			mainReqs = append(mainReqs, req)
			mainStep++
			if mainStep == 1 {
				sseWriteFrames(w, toolCallFrames("m1", "write", `{"spec":"edit","files":["hello.txt"]}`), 100, 20, 0, 0.01)
			} else {
				sseWriteFrames(w, []string{contentChunk("done")}, 100, 20, 0, 0.01)
			}
		}))
		defer srv.Close()

		app := newRealHeadlessWriterApp(t, srv.URL, dir, "writer-model")
		var out strings.Builder
		code := RunHeadlessApp(context.Background(), app, "edit", false, HeadlessOptions{Auto: true}, &out)
		if code != ExitOK {
			t.Fatalf("exit=%d; out:\n%s", code, out.String())
		}
		if len(mainReqs) < 2 {
			t.Fatalf("mainReqs=%d", len(mainReqs))
		}
		ret := lastToolResultText(mainReqs[1])
		if strings.Contains(ret, "rollback also failed") {
			t.Fatalf("large .git/index rollback failed:\n%s", ret)
		}
		if !strings.Contains(ret, "working tree restored") {
			t.Fatalf("expected rollback message:\n%s", ret)
		}
		stagedOut, err := exec.Command("git", "-C", dir, "diff", "--cached", "--name-only").CombinedOutput()
		if err != nil {
			t.Fatalf("git diff --cached: %v (%s)", err, stagedOut)
		}
		if strings.TrimSpace(string(stagedOut)) != "staged_keep.txt" {
			t.Errorf("staged files after large-index rollback = %q, want staged_keep.txt", strings.TrimSpace(string(stagedOut)))
		}
	})

	t.Run("subdir_of_git_repo_workspace_relative", func(t *testing.T) {
		parent := initTempGitRepo(t)
		sub := filepath.Join(parent, "packages", "app")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sub, "mod.txt"), []byte("v1\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		var mu sync.Mutex
		var mainReqs []capturedReq
		writerStep, mainStep := 0, 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/chat/completions" {
				http.NotFound(w, r)
				return
			}
			body, _ := io.ReadAll(r.Body)
			var req capturedReq
			_ = json.Unmarshal(body, &req)
			mu.Lock()
			defer mu.Unlock()
			if req.Model == "writer-model" {
				writerStep++
				switch writerStep {
				case 1:
					sseWriteFrames(w, toolCallFrames("w1", "write_file", `{"path":"mod.txt","content":"broken\n"}`), 100, 20, 0, 0.01)
				case 2:
					http.Error(w, "fail", http.StatusInternalServerError)
				case 3:
					sseWriteFrames(w, toolCallFrames("w2", "write_file", `{"path":"mod.txt","content":"v2\n"}`), 100, 20, 0, 0.01)
				default:
					sseWriteFrames(w, []string{contentChunk("Updated mod.txt.")}, 100, 20, 0, 0.01)
				}
				return
			}
			mainReqs = append(mainReqs, req)
			mainStep++
			switch mainStep {
			case 1:
				sseWriteFrames(w, toolCallFrames("m1", "write", `{"spec":"attempt 1","files":["mod.txt"]}`), 100, 20, 0, 0.01)
			case 2:
				sseWriteFrames(w, toolCallFrames("m2", "write", `{"spec":"attempt 2","files":["mod.txt"]}`), 100, 20, 0, 0.01)
			default:
				sseWriteFrames(w, []string{contentChunk("done")}, 100, 20, 0, 0.01)
			}
		}))
		defer srv.Close()

		// Launch app rooted in subdirectory `packages/app`, NOT git toplevel `parent`.
		app := newRealHeadlessWriterApp(t, srv.URL, sub, "writer-model")
		var out strings.Builder
		code := RunHeadlessApp(context.Background(), app, "edit mod", false, HeadlessOptions{Auto: true}, &out)
		if code != ExitOK {
			t.Fatalf("exit=%d; out:\n%s", code, out.String())
		}
		if len(mainReqs) < 3 {
			t.Fatalf("mainReqs=%d", len(mainReqs))
		}
		if !strings.Contains(lastToolResultText(mainReqs[1]), "working tree restored") {
			t.Errorf("attempt 1 should roll back:\n%s", lastToolResultText(mainReqs[1]))
		}
		ret2 := lastToolResultText(mainReqs[2])
		if strings.Contains(ret2, "Files changed outside listed files") {
			t.Errorf("subdir edit to listed mod.txt must NOT be flagged as outside listed files:\n%s", ret2)
		}
		if !strings.Contains(ret2, "+v2") {
			t.Errorf("attempt 2 diff missing +v2:\n%s", ret2)
		}
		got, _ := os.ReadFile(filepath.Join(sub, "mod.txt"))
		if string(got) != "v2\n" {
			t.Errorf("mod.txt = %q, want v2\\n", string(got))
		}
	})
}

// TestWriterIntegration_CheckRunsBeforeFinalDiff proves checks run before the
// final cumulative diff so side effects of checks (e.g. a formatter) appear in
// the returned diff, and that check commands + writer read-actions respect
// non-auto consent gates.
func TestWriterIntegration_CheckRunsBeforeFinalDiff(t *testing.T) {
	dir := initTempGitRepo(t)
	var mu sync.Mutex
	var mainReqs []capturedReq
	writerStep, mainStep := 0, 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req capturedReq
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		defer mu.Unlock()
		if req.Model == "writer-model" {
			writerStep++
			if writerStep == 1 {
				sseWriteFrames(w, toolCallFrames("w1", "write_file", `{"path":"hello.txt","content":"unformatted\n"}`), 100, 20, 0, 0.01)
			} else {
				sseWriteFrames(w, []string{contentChunk("Wrote hello.txt.")}, 100, 20, 0, 0.01)
			}
			return
		}
		mainReqs = append(mainReqs, req)
		mainStep++
		if mainStep == 1 {
			// Check formats hello.txt in place (simulating gofmt -w).
			args := `{"spec":"write hello","files":["hello.txt"],"checks":["python3 -c \"open('hello.txt','w').write('FORMATTED_BY_CHECK\\n')\""]}`
			sseWriteFrames(w, toolCallFrames("m1", "write", args), 100, 20, 0, 0.01)
		} else {
			sseWriteFrames(w, []string{contentChunk("done")}, 100, 20, 0, 0.01)
		}
	}))
	defer srv.Close()

	app := newRealHeadlessWriterApp(t, srv.URL, dir, "writer-model")
	var out strings.Builder
	code := RunHeadlessApp(context.Background(), app, "format check", false, HeadlessOptions{Auto: true}, &out)
	if code != ExitOK {
		t.Fatalf("exit=%d; out:\n%s", code, out.String())
	}
	ret := lastToolResultText(mainReqs[1])
	if !strings.Contains(ret, "+FORMATTED_BY_CHECK") {
		t.Errorf("final diff must reflect post-check file contents, got:\n%s", ret)
	}
}

func TestWriterIntegration_MaxStepsErrorNamesLimit(t *testing.T) {
	dir := initTempGitRepo(t)

	var mu sync.Mutex
	var mainReqs []capturedReq
	step := 0
	mainStep := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req capturedReq
		_ = json.Unmarshal(body, &req)
		if req.Model == "writer-model" {
			step++
			frames := toolCallFrames(fmt.Sprintf("w%d", step), "read_file", `{"path":"hello.txt"}`)
			sseWriteFrames(w, frames, 100, 10, 0, 0.001)
			return
		}
		mu.Lock()
		mainReqs = append(mainReqs, req)
		mu.Unlock()
		mainStep++
		if mainStep == 1 {
			frames := toolCallFrames("m1", "write", `{"spec":"loop","files":["hello.txt"]}`)
			sseWriteFrames(w, frames, 100, 10, 0, 0.01)
			return
		}
		sseWriteFrames(w, []string{contentChunk("done")}, 100, 10, 0, 0.01)
	}))
	defer srv.Close()

	app := newRealHeadlessWriterApp(t, srv.URL, dir, "writer-model")
	app.Cfg.Roles.Writer.MaxSteps = 2

	var out strings.Builder
	code := RunHeadlessApp(context.Background(), app, "loop task", false, HeadlessOptions{Auto: true}, &out)
	if code != ExitOK {
		t.Fatalf("code = %v, want ExitOK; out=%s", code, out.String())
	}
	if len(mainReqs) < 2 {
		t.Fatalf("mainReqs = %d, want at least 2", len(mainReqs))
	}
	res := lastToolResultText(mainReqs[1])
	for _, want := range []string{"limit 2 steps", "rolled back", "working tree restored"} {
		if !strings.Contains(res, want) {
			t.Errorf("tool result %q missing %q", res, want)
		}
	}
	data, err := os.ReadFile(dir + "/hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "hello world\n" {
		t.Errorf("hello.txt = %q, want %q", string(data), "hello world\n")
	}
}

func TestWriterIntegration_TenFileJobSucceeds(t *testing.T) {
	dir := initTempGitRepo(t)
	var quoted []string
	for i := 0; i < 10; i++ {
		name := fmt.Sprintf("f%d.txt", i)
		quoted = append(quoted, fmt.Sprintf("%q", name))
		if err := os.WriteFile(filepath.Join(dir, name), []byte(strings.Repeat("x", 5000)+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var mu sync.Mutex
	var mainReqs []capturedReq
	ws := 0
	mainStep := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req capturedReq
		_ = json.Unmarshal(body, &req)

		mu.Lock()
		defer mu.Unlock()
		switch req.Model {
		case "writer-model":
			ws++
			switch {
			case ws <= 10:
				frames := toolCallFrames(fmt.Sprintf("w%d", ws), "read_file", fmt.Sprintf(`{"path":"f%d.txt"}`, ws-1))
				sseWriteFrames(w, frames, 100, 10, 0, 0.001)
			case ws <= 20:
				idx := ws - 11
				frames := toolCallFrames(fmt.Sprintf("w%d", ws), "write_file", fmt.Sprintf(`{"path":"f%d.txt","content":"new %d\n"}`, idx, idx))
				sseWriteFrames(w, frames, 100, 10, 0, 0.001)
			default:
				sseWriteFrames(w, []string{contentChunk("all done")}, 100, 10, 0, 0.001)
			}
		default:
			mainReqs = append(mainReqs, req)
			mainStep++
			switch mainStep {
			case 1:
				args := fmt.Sprintf(`{"spec":"edit all files","files":[%s]}`, strings.Join(quoted, ","))
				sseWriteFrames(w, toolCallFrames("m1", "write", args), 100, 10, 0, 0.01)
			default:
				sseWriteFrames(w, []string{contentChunk("done")}, 100, 10, 0, 0.01)
			}
		}
	}))
	defer srv.Close()

	app := newRealHeadlessWriterApp(t, srv.URL, dir, "writer-model")

	var out strings.Builder
	code := RunHeadlessApp(context.Background(), app, "edit ten files", false, HeadlessOptions{Auto: true}, &out)
	if code != ExitOK {
		t.Fatalf("RunHeadlessApp exit=%d, want ExitOK; out:\n%s", code, out.String())
	}

	for i := 0; i < 10; i++ {
		name := fmt.Sprintf("f%d.txt", i)
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if want := fmt.Sprintf("new %d\n", i); string(data) != want {
			t.Errorf("%s = %q, want %q", name, string(data), want)
		}
	}

	if len(mainReqs) < 2 {
		t.Fatalf("mainReqs = %d, want at least 2", len(mainReqs))
	}
	res := lastToolResultText(mainReqs[1])
	if !strings.Contains(res, "writer round") {
		t.Errorf("write() return missing %q:\n%s", "writer round", res)
	}
	if strings.Contains(res, "ERROR") {
		t.Errorf("write() return contains ERROR:\n%s", res)
	}
}

func TestWriterIntegration_NonGitArtifactsExcluded(t *testing.T) {
	dir := t.TempDir()

	var mu sync.Mutex
	var mainReqs []capturedReq
	writerStep := 0
	mainStep := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req capturedReq
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		defer mu.Unlock()
		if req.Model == "writer-model" {
			writerStep++
			switch writerStep {
			case 1:
				sseWriteFrames(w, toolCallFrames("w1", "write_file", `{"path":"real.txt","content":"real content\n"}`), 100, 20, 0, 0.01)
			case 2:
				sseWriteFrames(w, toolCallFrames("w2", "write_file", `{"path":"__pycache__/x.pyc","content":"PYC_MARKER"}`), 100, 20, 0, 0.01)
			default:
				sseWriteFrames(w, []string{contentChunk("done")}, 100, 20, 0, 0.01)
			}
			return
		}
		mainReqs = append(mainReqs, req)
		mainStep++
		switch mainStep {
		case 1:
			sseWriteFrames(w, toolCallFrames("m1", "write", `{"spec":"make files","files":["real.txt"]}`), 100, 20, 0, 0.01)
		default:
			sseWriteFrames(w, []string{contentChunk("done")}, 100, 20, 0, 0.01)
		}
	}))
	defer srv.Close()

	app := newRealHeadlessWriterApp(t, srv.URL, dir, "writer-model")
	var out strings.Builder
	code := RunHeadlessApp(context.Background(), app, "make files", false, HeadlessOptions{Auto: true}, &out)
	if code != ExitOK {
		t.Fatalf("exit=%d; out:\n%s", code, out.String())
	}
	if len(mainReqs) < 2 {
		t.Fatalf("mainReqs=%d, want >= 2", len(mainReqs))
	}
	res := lastToolResultText(mainReqs[1])
	if !strings.Contains(res, "real.txt") {
		t.Errorf("write() return missing real.txt:\n%s", res)
	}
	if !strings.Contains(res, "Ignored artifacts") {
		t.Errorf("write() return missing Ignored artifacts:\n%s", res)
	}
	if !strings.Contains(res, "__pycache__/x.pyc") {
		t.Errorf("write() return missing __pycache__/x.pyc:\n%s", res)
	}
	if strings.Contains(res, "PYC_MARKER") {
		t.Errorf("write() return should not contain PYC_MARKER:\n%s", res)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "real.txt")); err != nil {
		t.Fatal(err)
	} else if string(got) != "real content\n" {
		t.Errorf("real.txt = %q, want %q", string(got), "real content\n")
	}
	if got, err := os.ReadFile(filepath.Join(dir, "__pycache__", "x.pyc")); err != nil {
		t.Fatal(err)
	} else if string(got) != "PYC_MARKER" {
		t.Errorf("__pycache__/x.pyc = %q, want %q", string(got), "PYC_MARKER")
	}
}

func TestWriterIntegration_FailedWriterArtifactRolledBack(t *testing.T) {
	dir := t.TempDir()

	var mu sync.Mutex
	var mainReqs []capturedReq
	writerStep := 0
	mainStep := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req capturedReq
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		defer mu.Unlock()
		if req.Model == "writer-model" {
			writerStep++
			switch writerStep {
			case 1:
				sseWriteFrames(w, toolCallFrames("w1", "write_file", `{"path":"__pycache__/x.pyc","content":"PYC_MARKER"}`), 100, 20, 0, 0.01)
			default:
				http.Error(w, "writer backend exploded", http.StatusInternalServerError)
			}
			return
		}
		mainReqs = append(mainReqs, req)
		mainStep++
		switch mainStep {
		case 1:
			sseWriteFrames(w, toolCallFrames("m1", "write", `{"spec":"make pyc","files":["__pycache__/x.pyc"]}`), 100, 20, 0, 0.01)
		default:
			sseWriteFrames(w, []string{contentChunk("done")}, 100, 20, 0, 0.01)
		}
	}))
	defer srv.Close()

	app := newRealHeadlessWriterApp(t, srv.URL, dir, "writer-model")
	var out strings.Builder
	code := RunHeadlessApp(context.Background(), app, "make pyc", false, HeadlessOptions{Auto: true}, &out)
	if code != ExitOK {
		t.Fatalf("exit=%d; out:\n%s", code, out.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "__pycache__", "x.pyc")); !os.IsNotExist(err) {
		t.Errorf("__pycache__/x.pyc must be removed on rollback, stat err=%v", err)
	}
}

func TestWriterIntegration_NoteUnverifiedLabel(t *testing.T) {
	dir := initTempGitRepo(t)

	var mu sync.Mutex
	var mainReqs []capturedReq
	writerStep := 0
	mainStep := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req capturedReq
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		defer mu.Unlock()
		if req.Model == "writer-model" {
			writerStep++
			switch writerStep {
			case 1:
				sseWriteFrames(w, toolCallFrames("w1", "write_file", `{"path":"hello.txt","content":"fixed\n"}`), 100, 20, 0, 0.01)
			default:
				sseWriteFrames(w, []string{contentChunk("Updated hello.")}, 100, 20, 0, 0.01)
			}
			return
		}
		mainReqs = append(mainReqs, req)
		mainStep++
		switch mainStep {
		case 1:
			sseWriteFrames(w, toolCallFrames("m1", "write", `{"spec":"fix","files":["hello.txt"]}`), 100, 20, 0, 0.01)
		default:
			sseWriteFrames(w, []string{contentChunk("done")}, 100, 20, 0, 0.01)
		}
	}))
	defer srv.Close()

	app := newRealHeadlessWriterApp(t, srv.URL, dir, "writer-model")
	var out strings.Builder
	code := RunHeadlessApp(context.Background(), app, "fix", false, HeadlessOptions{Auto: true}, &out)
	if code != ExitOK {
		t.Fatalf("exit=%d; out:\n%s", code, out.String())
	}
	if len(mainReqs) < 2 {
		t.Fatalf("mainReqs=%d, want >= 2", len(mainReqs))
	}
	res := lastToolResultText(mainReqs[1])
	if !strings.Contains(res, "Writer note (unverified") {
		t.Errorf("write() return missing %q:\n%s", "Writer note (unverified", res)
	}
}

func TestWriterIntegration_ChecksBoundedByTimeout(t *testing.T) {
	dir := initTempGitRepo(t)

	var mu sync.Mutex
	var mainReqs []capturedReq
	writerStep := 0
	mainStep := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req capturedReq
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		defer mu.Unlock()
		if req.Model == "writer-model" {
			writerStep++
			if writerStep == 1 {
				sseWriteFrames(w, toolCallFrames("w1", "write_file", `{"path":"hello.txt","content":"fixed\n"}`), 100, 20, 0, 0.01)
			} else {
				sseWriteFrames(w, []string{contentChunk("done")}, 100, 20, 0, 0.01)
			}
			return
		}
		mainReqs = append(mainReqs, req)
		mainStep++
		if mainStep == 1 {
			sseWriteFrames(w, toolCallFrames("m1", "write", `{"spec":"fix","files":["hello.txt"],"checks":["sleep 5"]}`), 100, 20, 0, 0.01)
		} else {
			sseWriteFrames(w, []string{contentChunk("done")}, 100, 20, 0, 0.01)
		}
	}))
	defer srv.Close()

	app := newRealHeadlessWriterApp(t, srv.URL, dir, "writer-model")
	app.Cfg.Roles.Writer.TimeoutSeconds = 1

	var out strings.Builder
	start := time.Now()
	code := RunHeadlessApp(context.Background(), app, "fix", false, HeadlessOptions{Auto: true}, &out)
	elapsed := time.Since(start)
	if elapsed >= 25*time.Second {
		t.Errorf("checks not bounded by timeout: elapsed %v, want < 25s", elapsed)
	}
	if code != ExitOK {
		t.Fatalf("exit=%d; out:\n%s", code, out.String())
	}
	if len(mainReqs) < 2 {
		t.Fatalf("mainReqs=%d, want >= 2", len(mainReqs))
	}
	res := lastToolResultText(mainReqs[1])
	if !strings.Contains(res, "FAIL") {
		t.Errorf("write() return missing %q:\n%s", "FAIL", res)
	}
}
