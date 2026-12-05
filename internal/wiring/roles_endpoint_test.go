package wiring

// Block 2 (roles follow-ups): per-role endpoints through the real headless
// path. Two fake backends on different base URLs with different auth
// headers: main and writer must each reach only their own, auth must never
// cross, and costs must attribute to the right role.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/treeol/wakil/internal/agent"
	"github.com/treeol/wakil/internal/config"
	wexec "github.com/treeol/wakil/internal/exec"
	"github.com/treeol/wakil/internal/proxy"
)

type roleBackendRec struct {
	mu     sync.Mutex
	auths  []string
	models []string
}

func (r *roleBackendRec) record(req capturedReq, auth string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.auths = append(r.auths, auth)
	r.models = append(r.models, req.Model)
}

func (r *roleBackendRec) snapshot() (auths, models []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.auths...), append([]string(nil), r.models...)
}

func roleEndpointApp(t *testing.T, mainURL, writerURL, workdir string, writerEndpoint bool) *agent.App {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	cfg := config.DefaultConfig()
	cfg.ExecMode = "direct"
	cfg.WorkDir = workdir
	cfg.HostWorkDir = workdir
	cfg.Endpoints = map[string]config.EndpointConfig{
		"main":      {Kind: config.EndpointKindOpenAI, BaseURL: mainURL, Model: "main-model", AuthHeader: "Bearer MAINKEY"},
		"writer-ep": {Kind: config.EndpointKindOpenAI, BaseURL: writerURL, Model: "writer-model", AuthHeader: "Bearer WRITERKEY"},
	}
	cfg.EndpointName = "main"
	cfg.Roles.Writer = &config.WriterRoleConfig{Model: "writer-model"}
	if writerEndpoint {
		cfg.Roles.Writer.Endpoint = "writer-ep"
	}
	exe, err := wexec.NewDirectExecutor(workdir)
	if err != nil {
		t.Fatal(err)
	}
	app := &agent.App{
		Cfg: cfg,
		Client: &proxy.Client{
			BaseURL: mainURL, Kind: config.EndpointKindOpenAI,
			Model: "main-model", ConfiguredModel: "main-model",
			AuthHeader: "Bearer MAINKEY",
			ChatID:     agent.NewChatID(), HTTP: &http.Client{},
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

func TestRolesEndpoint_WriterReachesOnlyItsOwnBackend(t *testing.T) {
	dir := initTempGitRepo(t)
	mainRec, writerRec := &roleBackendRec{}, &roleBackendRec{}
	mainStep, writerStep := 0, 0
	var mu sync.Mutex
	var mainReqs []capturedReq

	mainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req capturedReq
		_ = json.Unmarshal(body, &req)
		mainRec.record(req, r.Header.Get("Authorization"))
		mu.Lock()
		mainReqs = append(mainReqs, req)
		mainStep++
		step := mainStep
		mu.Unlock()
		if step == 1 {
			sseWriteFrames(w, toolCallFrames("m1", "write", `{"spec":"edit hello","files":["hello.txt"]}`), 100, 10, 0, 0.05)
			return
		}
		sseWriteFrames(w, []string{contentChunk("done")}, 100, 10, 0, 0.05)
	}))
	defer mainSrv.Close()

	writerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req capturedReq
		_ = json.Unmarshal(body, &req)
		writerRec.record(req, r.Header.Get("Authorization"))
		mu.Lock()
		writerStep++
		step := writerStep
		mu.Unlock()
		if step == 1 {
			sseWriteFrames(w, toolCallFrames("w1", "write_file", `{"path":"hello.txt","content":"from writer endpoint\n"}`), 500, 20, 0, 0.07)
			return
		}
		sseWriteFrames(w, []string{contentChunk("edited")}, 500, 20, 0, 0.07)
	}))
	defer writerSrv.Close()

	app := roleEndpointApp(t, mainSrv.URL, writerSrv.URL, dir, true)
	resultPath := filepath.Join(t.TempDir(), "result.json")
	var out strings.Builder
	code := RunHeadlessApp(context.Background(), app, "edit hello", false, HeadlessOptions{Auto: true, ResultJSON: resultPath}, &out)
	if code != ExitOK {
		t.Fatalf("exit=%d; out:\n%s", code, out.String())
	}

	mainAuths, mainModels := mainRec.snapshot()
	writerAuths, writerModels := writerRec.snapshot()
	if len(writerModels) == 0 {
		t.Fatal("writer backend saw no requests")
	}
	for _, m := range writerModels {
		if m != "writer-model" {
			t.Errorf("writer backend saw model %q, want writer-model", m)
		}
	}
	for _, a := range writerAuths {
		if a != "Bearer WRITERKEY" {
			t.Errorf("writer backend auth = %q, want Bearer WRITERKEY (auth must not cross)", a)
		}
	}
	for _, a := range mainAuths {
		if a != "Bearer MAINKEY" {
			t.Errorf("main backend auth = %q, want Bearer MAINKEY (auth must not cross)", a)
		}
	}
	for _, m := range mainModels {
		if m == "writer-model" {
			t.Errorf("main backend saw writer-model request")
		}
	}
	got, _ := os.ReadFile(filepath.Join(dir, "hello.txt"))
	if string(got) != "from writer endpoint\n" {
		t.Errorf("hello.txt = %q", got)
	}
	raw, err := os.ReadFile(resultPath)
	if err != nil {
		t.Fatal(err)
	}
	var res ResultJSON
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	if res.CostByRole[proxy.CostCatWriter] <= 0 {
		t.Errorf("writer cost not attributed: %v", res.CostByRole)
	}
	if res.CostByRole[proxy.CostCatMain] <= 0 {
		t.Errorf("main cost not attributed: %v", res.CostByRole)
	}
	if res.TokensByRole[proxy.CostCatWriter].In != 1000 {
		t.Errorf("writer tokens = %+v, want In=1000", res.TokensByRole[proxy.CostCatWriter])
	}
}

func TestRolesEndpoint_UnpricedWriterShowsTokensNoCost(t *testing.T) {
	dir := initTempGitRepo(t)
	writerStep, mainStep := 0, 0
	var mu sync.Mutex
	writerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req capturedReq
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		writerStep++
		step := writerStep
		mu.Unlock()
		// No provider cost in usage and no configured prices: unpriced.
		w.Header().Set("Content-Type", "text/event-stream")
		if step == 1 {
			for _, f := range toolCallFrames("w1", "write_file", `{"path":"hello.txt","content":"x\n"}`) {
				_, _ = io.WriteString(w, "data: "+f+"\n\n")
			}
		} else {
			_, _ = io.WriteString(w, "data: "+contentChunk("ok")+"\n\n")
		}
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":null}],\"usage\":{\"prompt_tokens\":300,\"completion_tokens\":20}}\n\ndata: [DONE]\n\n")
	}))
	defer writerSrv.Close()
	mainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req capturedReq
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		mainStep++
		step := mainStep
		mu.Unlock()
		if step == 1 {
			sseWriteFrames(w, toolCallFrames("m1", "write", `{"spec":"edit","files":["hello.txt"]}`), 100, 10, 0, 0.05)
			return
		}
		sseWriteFrames(w, []string{contentChunk("done")}, 100, 10, 0, 0.05)
	}))
	defer mainSrv.Close()

	app := roleEndpointApp(t, mainSrv.URL, writerSrv.URL, dir, true)
	resultPath := filepath.Join(t.TempDir(), "result.json")
	var out strings.Builder
	code := RunHeadlessApp(context.Background(), app, "edit", false, HeadlessOptions{Auto: true, ResultJSON: resultPath}, &out)
	if code != ExitOK {
		t.Fatalf("exit=%d; out:\n%s", code, out.String())
	}
	raw, err := os.ReadFile(resultPath)
	if err != nil {
		t.Fatal(err)
	}
	var res ResultJSON
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	if res.TokensByRole[proxy.CostCatWriter].In == 0 {
		t.Errorf("unpriced writer tokens must be recorded: %+v", res.TokensByRole)
	}
	if res.CostByRole[proxy.CostCatWriter] != 0 {
		t.Errorf("unpriced writer must show $0 cost, got %v", res.CostByRole[proxy.CostCatWriter])
	}
	found := false
	for _, c := range res.UnpricedByRole {
		if c == proxy.CostCatWriter {
			found = true
		}
	}
	if !found {
		t.Errorf("unpriced_by_role must contain writer, got %v (raw %s)", res.UnpricedByRole, raw)
	}
}

func TestRolesEndpoint_ReaderReachesOnlyItsOwnBackend(t *testing.T) {
	payload := rolesSmokePayload()
	mainRec, readerRec := &roleBackendRec{}, &roleBackendRec{}
	mainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req capturedReq
		_ = json.Unmarshal(body, &req)
		mainRec.record(req, r.Header.Get("Authorization"))
		// First main request: cat the payload; second: answer.
		_, models := mainRec.snapshot()
		if len(models) == 1 {
			sseWriteFrames(w, toolCallFrames("m1", "run_shell", `{"command":"cat evidence.txt"}`), 100, 10, 0, 0.05)
			return
		}
		sseWriteFrames(w, []string{contentChunk("meadow-4721")}, 100, 10, 0, 0.05)
	}))
	defer mainSrv.Close()
	readerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req capturedReq
		_ = json.Unmarshal(body, &req)
		readerRec.record(req, r.Header.Get("Authorization"))
		sseWriteFrames(w, []string{contentChunk("record 160 holds meadow-4721 (lines 160-160)")}, 400, 20, 0, 0.02)
	}))
	defer readerSrv.Close()

	t.Setenv("XDG_DATA_HOME", t.TempDir())
	cfg := config.DefaultConfig()
	cfg.ExecMode = "direct"
	cfg.ShellTimeoutSec = 0
	cfg.ToolResultCap = 8000
	cfg.Endpoints = map[string]config.EndpointConfig{
		"main":    {Kind: config.EndpointKindOpenAI, BaseURL: mainSrv.URL, Model: "main-model", AuthHeader: "Bearer MAINKEY"},
		"read-ep": {Kind: config.EndpointKindOpenAI, BaseURL: readerSrv.URL, Model: "reader-model", AuthHeader: "Bearer READERKEY"},
	}
	cfg.EndpointName = "main"
	cfg.Roles.Reader.Model = "reader-model"
	cfg.Roles.Reader.Endpoint = "read-ep"
	cfg.Roles.Reader.ThresholdTokens = 8000
	app := &agent.App{
		Cfg: cfg,
		Client: &proxy.Client{
			BaseURL: mainSrv.URL, Kind: config.EndpointKindOpenAI,
			Model: "main-model", ConfiguredModel: "main-model",
			AuthHeader: "Bearer MAINKEY", ChatID: agent.NewChatID(), HTTP: &http.Client{},
		},
		Exec:        &rolesFakeExec{shellResult: payload},
		Tools:       agent.BuildTools(cfg, t.TempDir(), nil, ""),
		Confirm:     func(_, _, _ string, _ bool) bool { return true },
		Out:         io.Discard,
		AgentPrompt: "You are a test agent.",
		RetryDelay:  noDelay,
	}
	app.Costs = proxy.NewCostTracker()
	resultPath := filepath.Join(t.TempDir(), "result.json")
	var out strings.Builder
	code := RunHeadlessApp(context.Background(), app, "cat evidence.txt and find the code", false, HeadlessOptions{Auto: true, ResultJSON: resultPath}, &out)
	if code != ExitOK {
		t.Fatalf("exit=%d; out:\n%s", code, out.String())
	}
	readerAuths, readerModels := readerRec.snapshot()
	if len(readerModels) == 0 {
		t.Fatalf("reader backend saw no requests; out:\n%s mainModels=%v", out.String(), func() []string { _, m := mainRec.snapshot(); return m }())
	}
	for _, a := range readerAuths {
		if a != "Bearer READERKEY" {
			t.Errorf("reader backend auth = %q, want Bearer READERKEY", a)
		}
	}
	mainAuths, _ := mainRec.snapshot()
	for _, a := range mainAuths {
		if a != "Bearer MAINKEY" {
			t.Errorf("main backend auth = %q, want Bearer MAINKEY", a)
		}
	}
	raw, err := os.ReadFile(resultPath)
	if err != nil {
		t.Fatal(err)
	}
	var res ResultJSON
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	if res.ReaderCalls == nil || *res.ReaderCalls != 1 {
		t.Errorf("reader_calls = %v, want 1", res.ReaderCalls)
	}
	if res.CostByRole[proxy.CostCatReader] <= 0 {
		t.Errorf("reader cost not attributed: %v", res.CostByRole)
	}
}
