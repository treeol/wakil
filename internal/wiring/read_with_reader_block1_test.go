package wiring

// read_with_reader block 1: reader wire precedence (max_tokens), reasoning
// opt-in, length/empty fallback, per-target fan-out and the per-turn cap,
// plus the pinned 400-stays-ERROR behavior — through the real headless path.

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
	"sync"
	"testing"

	"github.com/treeol/wakil/internal/agent"
	"github.com/treeol/wakil/internal/config"
	wexec "github.com/treeol/wakil/internal/exec"
	"github.com/treeol/wakil/internal/proxy"
)

// block1Req captures a reader request body, including the max_tokens field
// capturedReq does not carry.
type block1Req struct {
	Model     string          `json:"model"`
	MaxTokens *int            `json:"max_tokens"`
	Messages  []proxy.Message `json:"messages"`
	Tools     []struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	} `json:"tools"`
}

func block1Dir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		content := "token-please-verify " + name + "\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func newBlock1App(t *testing.T, srvURL, dir string) *agent.App {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	cfg := config.DefaultConfig()
	cfg.ExecMode = "direct"
	cfg.WorkDir = dir
	cfg.HostWorkDir = dir
	cfg.Endpoints = map[string]config.EndpointConfig{
		"test": {Kind: config.EndpointKindOpenAI, BaseURL: srvURL, Model: "main-model"},
	}
	cfg.EndpointName = "test"
	cfg.Roles.Reader.Model = "reader-model"
	exe, err := wexec.NewDirectExecutor(dir)
	if err != nil {
		t.Fatal(err)
	}
	app := &agent.App{
		Cfg: cfg,
		Client: &proxy.Client{
			BaseURL: srvURL, Kind: config.EndpointKindOpenAI,
			Model: "main-model", ConfiguredModel: "main-model",
			ChatID: agent.NewChatID(), HTTP: &http.Client{},
		},
		Exec:        exe,
		Tools:       agent.BuildTools(cfg, dir, nil, ""),
		Confirm:     func(_, _, _ string, _ bool) bool { return true },
		Out:         io.Discard,
		AgentPrompt: "You are a test agent.",
		RetryDelay:  noDelay,
	}
	app.Costs = proxy.NewCostTracker()
	return app
}

// block1Outcome is what one scripted headless run produced.
type block1Outcome struct {
	toolResult   string // main's read_with_reader tool result
	code         int
	readerCalls  int
	readerBodies [][]byte
}

// block1Server scripts main (step 1: read_with_reader over targets,
// step 2: "done") and delegates every reader-model request to readerFn.
type block1Server struct {
	srv      *httptest.Server
	mu       sync.Mutex
	mainReqs []capturedReq
	mainStep int
	targets  []string
	readerFn func(s *block1Server, w http.ResponseWriter, body []byte)
	oc       block1Outcome
}

func newBlock1Server(t *testing.T, targets []string, readerFn func(s *block1Server, w http.ResponseWriter, body []byte)) *block1Server {
	t.Helper()
	s := &block1Server{targets: targets, readerFn: readerFn}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req capturedReq
		_ = json.Unmarshal(body, &req)
		s.mu.Lock()
		defer s.mu.Unlock()
		if req.Model == "reader-model" {
			s.oc.readerCalls++
			s.oc.readerBodies = append(s.oc.readerBodies, append([]byte(nil), body...))
			s.readerFn(s, w, body)
			return
		}
		s.mainReqs = append(s.mainReqs, req)
		s.mainStep++
		if s.mainStep == 1 {
			var quoted []string
			for _, tg := range s.targets {
				quoted = append(quoted, fmt.Sprintf("%q", tg))
			}
			args := fmt.Sprintf(`{"targets":[%s],"question":"what token?"}`, strings.Join(quoted, ","))
			sseWriteFrames(w, toolCallFrames("m1", "read_with_reader", args), 100, 20, 0, 0.05)
			return
		}
		sseWriteFrames(w, []string{contentChunk("done")}, 100, 10, 0, 0.05)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *block1Server) run(t *testing.T, dir string, mutate func(app *agent.App)) block1Outcome {
	t.Helper()
	app := newBlock1App(t, s.srv.URL, dir)
	if mutate != nil {
		mutate(app)
	}
	var out strings.Builder
	code := RunHeadlessApp(context.Background(), app, "read these files with the reader, without a subagent: what token?", false, HeadlessOptions{Auto: true}, &out)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.oc.code = code
	if len(s.mainReqs) < 2 {
		t.Fatalf("mainReqs=%d, want >= 2; out:\n%s", len(s.mainReqs), out.String())
	}
	s.oc.toolResult = lastToolResultText(s.mainReqs[1])
	return s.oc
}

func block1Digest(w http.ResponseWriter) {
	sseWriteFrames(w, []string{contentChunk("digest (lines 1-2)")}, 100, 20, 0, 0.01)
}

func TestReaderWirePrecedence(t *testing.T) {
	ptr := func(v int) *int { return &v }
	cases := []struct {
		name        string
		endpointMax *int
		readerMax   *int
		want        int
	}{
		{"endpoint", ptr(16384), nil, 16384},
		{"override", ptr(16384), ptr(4096), 4096},
		{"default", ptr(0), nil, 8192},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := block1Dir(t)
			s := newBlock1Server(t, []string{"a.txt"}, func(s *block1Server, w http.ResponseWriter, body []byte) {
				block1Digest(w)
			})
			oc := s.run(t, dir, func(app *agent.App) {
				ep := app.Cfg.Endpoints["test"]
				ep.MaxTokens = tc.endpointMax
				app.Cfg.Endpoints["test"] = ep
				app.Client.MaxTokens = tc.endpointMax
				app.Cfg.Roles.Reader.MaxTokens = tc.readerMax
			})
			if oc.code != ExitOK {
				t.Fatalf("exit=%d, want ExitOK", oc.code)
			}
			if len(oc.readerBodies) == 0 {
				t.Fatal("reader saw no requests")
			}
			var req block1Req
			if err := json.Unmarshal(oc.readerBodies[0], &req); err != nil {
				t.Fatal(err)
			}
			if req.MaxTokens == nil {
				t.Fatalf("reader max_tokens unset, want %d", tc.want)
			}
			if *req.MaxTokens != tc.want {
				t.Errorf("reader max_tokens = %d, want %d", *req.MaxTokens, tc.want)
			}
		})
	}
}

func TestReaderReasoningOptIn(t *testing.T) {
	cases := []struct {
		name      string
		reasoning *config.ReasoningSpec
		want      bool
	}{
		{"none", &config.ReasoningSpec{Effort: "none"}, true},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := block1Dir(t)
			s := newBlock1Server(t, []string{"a.txt"}, func(s *block1Server, w http.ResponseWriter, body []byte) {
				block1Digest(w)
			})
			oc := s.run(t, dir, func(app *agent.App) {
				app.Cfg.Roles.Reader.Reasoning = tc.reasoning
			})
			if oc.code != ExitOK {
				t.Fatalf("exit=%d, want ExitOK", oc.code)
			}
			if len(oc.readerBodies) == 0 {
				t.Fatal("reader saw no requests")
			}
			got := strings.Contains(string(oc.readerBodies[0]), `"reasoning"`)
			if got != tc.want {
				t.Errorf("reader body contains \"reasoning\" = %v, want %v\nbody: %s", got, tc.want, oc.readerBodies[0])
			}
		})
	}
}

func TestReadWithReader_LengthNoContentFallsBack(t *testing.T) {
	dir := block1Dir(t)
	s := newBlock1Server(t, []string{"a.txt"}, func(s *block1Server, w http.ResponseWriter, body []byte) {
		sseWriteFrames(w, []string{`{"choices":[{"delta":{},"finish_reason":"length"}]}`}, 100, 20, 0, 0.01)
	})
	oc := s.run(t, dir, nil)
	if oc.code != ExitOK {
		t.Fatalf("exit=%d, want ExitOK", oc.code)
	}
	res := oc.toolResult
	for _, want := range []string{"token-please-verify", "reader failed", "[full content at:"} {
		if !strings.Contains(res, want) {
			t.Errorf("tool result missing %q:\n%s", want, res)
		}
	}
	if strings.Contains(res, "ERROR: reader call failed") {
		t.Errorf("tool result must not carry the ERROR line:\n%s", res)
	}
}

func TestReadWithReader_ReasoningOnlyEmptyFallsBack(t *testing.T) {
	dir := block1Dir(t)
	s := newBlock1Server(t, []string{"a.txt"}, func(s *block1Server, w http.ResponseWriter, body []byte) {
		sseWriteFrames(w, []string{
			`{"choices":[{"delta":{"reasoning":"thinking..."},"finish_reason":null}]}`,
			`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
		}, 100, 20, 0, 0.01)
	})
	oc := s.run(t, dir, nil)
	if oc.code != ExitOK {
		t.Fatalf("exit=%d, want ExitOK", oc.code)
	}
	res := oc.toolResult
	for _, want := range []string{"token-please-verify", "reader failed"} {
		if !strings.Contains(res, want) {
			t.Errorf("tool result missing %q:\n%s", want, res)
		}
	}
}

func TestReadWithReader_TwoFilesOneDigestPerFile(t *testing.T) {
	dir := block1Dir(t)
	s := newBlock1Server(t, []string{"a.txt", "b.txt"}, func(s *block1Server, w http.ResponseWriter, body []byte) {
		block1Digest(w)
	})
	oc := s.run(t, dir, nil)
	if oc.code != ExitOK {
		t.Fatalf("exit=%d, want ExitOK", oc.code)
	}
	if oc.readerCalls != 2 {
		t.Errorf("reader calls = %d, want 2", oc.readerCalls)
	}
	res := oc.toolResult
	for _, want := range []string{"## a.txt", "## b.txt"} {
		if !strings.Contains(res, want) {
			t.Errorf("tool result missing %q:\n%s", want, res)
		}
	}
	if got := strings.Count(res, "[full content at:"); got != 2 {
		t.Errorf("spill refs = %d, want exactly 2:\n%s", got, res)
	}
}

func TestReadWithReader_MultiTargetCapNotice(t *testing.T) {
	dir := block1Dir(t)
	s := newBlock1Server(t, []string{"a.txt", "b.txt", "c.txt"}, func(s *block1Server, w http.ResponseWriter, body []byte) {
		block1Digest(w)
	})
	oc := s.run(t, dir, func(app *agent.App) {
		app.Cfg.Roles.Reader.MaxCallsPerTurn = 2
	})
	if oc.code != ExitOK {
		t.Fatalf("exit=%d, want ExitOK", oc.code)
	}
	if oc.readerCalls != 2 {
		t.Errorf("reader calls = %d, want 2", oc.readerCalls)
	}
	res := oc.toolResult
	if !strings.Contains(res, "## c.txt") {
		t.Errorf("tool result missing capped target section:\n%s", res)
	}
	if !strings.Contains(res, "cap") {
		t.Errorf("tool result missing cap notice:\n%s", res)
	}
}

func TestReaderRequest400StaysErrorLine(t *testing.T) {
	dir := block1Dir(t)
	s := newBlock1Server(t, []string{"a.txt"}, func(s *block1Server, w http.ResponseWriter, body []byte) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"context overflow","type":"invalid_request_error","code":"invalid_request"}}`))
	})
	oc := s.run(t, dir, nil)
	if oc.code != ExitOK {
		t.Fatalf("exit=%d, want ExitOK", oc.code)
	}
	res := oc.toolResult
	if !strings.Contains(res, "ERROR: reader call failed") {
		t.Errorf("tool result missing ERROR line:\n%s", res)
	}
	if strings.Contains(res, "token-please-verify") {
		t.Errorf("tool result must not inline the raw fallback:\n%s", res)
	}
}

func TestReadWithReaderMidTargetErrorKeepsOthers(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a.txt", "c.txt"} {
		content := "token-please-verify " + name + "\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	calls := 0
	s := newBlock1Server(t, []string{"a.txt", "b.txt", "c.txt"}, func(s *block1Server, w http.ResponseWriter, body []byte) {
		calls++
		sseWriteFrames(w, []string{contentChunk(fmt.Sprintf("digest-call-%d (lines 1-2)", calls))}, 100, 20, 0, 0.01)
	})
	oc := s.run(t, dir, nil)
	if oc.code != ExitOK {
		t.Fatalf("exit=%d, want ExitOK", oc.code)
	}
	if oc.readerCalls != 2 {
		t.Errorf("reader calls = %d, want 2", oc.readerCalls)
	}
	res := oc.toolResult
	for _, want := range []string{"## a.txt", "digest-call-1 (lines 1-2)", "## c.txt", "digest-call-2 (lines 1-2)", "## b.txt", `ERROR: could not read target "b.txt"`} {
		if !strings.Contains(res, want) {
			t.Errorf("tool result missing %q:\n%s", want, res)
		}
	}
}
