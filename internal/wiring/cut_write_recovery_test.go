package wiring

// Block C (v0.8.26): a cut write() call must be named in the recovery continuation prompt. TestCutWriteRecoveryNamesWrite fails before the fix.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/treeol/wakil/internal/agent"
	"github.com/treeol/wakil/internal/config"
	wexec "github.com/treeol/wakil/internal/exec"
	"github.com/treeol/wakil/internal/proxy"
)

const cutWriteSplitSentence = "Your write tool call was cut off by the output token limit and was NOT executed. Re-issue it as ONE smaller write call in your next response; if the spec is large, split it across sequential write calls (one per response)."

const cutWriteGenericPrompt = "The token limit cut your previous answer short. Continue from exactly where you stopped, without repeating what you already wrote."

func newCutWriteApp(t *testing.T, srvURL, dir string, writerOn bool) *agent.App {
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
	if writerOn {
		cfg.Roles.Writer = &config.WriterRoleConfig{Model: "writer-model"}
	}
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

type cutWriteServer struct {
	srv          *httptest.Server
	mu           sync.Mutex
	mainBodies   [][]byte
	writerCalls  int
	mainStep     int
	firstFrames  []string
	secondFrames []string
	preRun       func(*agent.App)
	writerOn     bool
}

func newCutWriteServer(t *testing.T, firstFrames []string) *cutWriteServer {
	t.Helper()
	s := &cutWriteServer{firstFrames: firstFrames, writerOn: true}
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
		if req.Model == "writer-model" {
			s.writerCalls++
			sseWriteFrames(w, []string{contentChunk("writer should not run")}, 100, 10, 0, 0.01)
			return
		}
		s.mainBodies = append(s.mainBodies, append([]byte(nil), body...))
		s.mainStep++
		if s.mainStep == 1 {
			sseWriteFrames(w, s.firstFrames, 100, 20, 0, 0.01)
			return
		}
		if s.mainStep == 2 && s.secondFrames != nil {
			sseWriteFrames(w, s.secondFrames, 100, 20, 0, 0.01)
			return
		}
		sseWriteFrames(w, []string{contentChunk("ok"), `{"choices":[{"delta":{},"finish_reason":"stop"}]}`}, 100, 10, 0, 0.01)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *cutWriteServer) runOut(t *testing.T) (int, [][]byte, int, string) {
	t.Helper()
	dir := t.TempDir()
	app := newCutWriteApp(t, s.srv.URL, dir, s.writerOn)
	if s.preRun != nil {
		s.preRun(app)
	}
	var out strings.Builder
	code := RunHeadlessApp(context.Background(), app, "write a thing", false, HeadlessOptions{Auto: true}, &out)
	s.mu.Lock()
	defer s.mu.Unlock()
	return code, s.mainBodies, s.writerCalls, out.String()
}

func (s *cutWriteServer) run(t *testing.T) (int, [][]byte, int) {
	t.Helper()
	code, bodies, writerCalls, _ := s.runOut(t)
	return code, bodies, writerCalls
}

func cutToolCallFrames(id, name string, argParts ...string) []string {
	frames := []string{
		fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":%q,"type":"function","function":{"name":%q,"arguments":""}}]},"finish_reason":null}]}`, id, name),
	}
	for _, p := range argParts {
		frames = append(frames, fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":%q}}]},"finish_reason":null}]}`, p))
	}
	return append(frames, `{"choices":[{"delta":{},"finish_reason":"length"}]}`)
}

// TestCutWriteRecoveryMixedTurn: a complete list_dir call (index 0) and a
// cut write call (index 1) arrive together. The complete call must run and
// its tool result must land in request 2 BEFORE the cut-write split sentence.
func TestCutWriteRecoveryMixedTurn(t *testing.T) {
	frames := []string{
		fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":%q,"type":"function","function":{"name":%q,"arguments":""}}]},"finish_reason":null}]}`, "call_0", "list_dir"),
		fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":%q}}]},"finish_reason":null}]}`, `{"path":"."}`),
		fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":%q,"type":"function","function":{"name":%q,"arguments":""}}]},"finish_reason":null}]}`, "call_1", "write"),
		fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":%q}}]},"finish_reason":null}]}`, `{"spec":"a very long`),
		fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":%q}}]},"finish_reason":null}]}`, ` specification that never closes`),
		`{"choices":[{"delta":{},"finish_reason":"length"}]}`,
	}
	s := newCutWriteServer(t, frames)
	code, bodies, _ := s.run(t)
	if code != ExitOK {
		t.Fatalf("exit=%d, want ExitOK", code)
	}
	if len(bodies) < 2 {
		t.Fatalf("main requests=%d, want >= 2", len(bodies))
	}
	req2 := string(bodies[1])
	if !strings.Contains(req2, `"tool_call_id":"call_0"`) {
		t.Errorf("request 2 missing tool result for call_0:\n%s", req2)
	}
	if got := strings.Count(req2, cutWriteSplitSentence); got != 1 {
		t.Errorf("request 2 has %d cut-write split sentences, want 1:\n%s", got, req2)
	}
	if strings.Index(req2, cutWriteSplitSentence) <= strings.Index(req2, `"tool_call_id":"call_0"`) {
		t.Errorf("cut-write split sentence must appear after the call_0 tool result:\n%s", req2)
	}
}

func TestCutWriteRecoveryNamesWrite(t *testing.T) {
	frames := cutToolCallFrames("call_1", "write",
		`{"spec":"a very long`, ` specification that never closes`)
	s := newCutWriteServer(t, frames)
	code, bodies, writerCalls := s.run(t)
	if code != ExitOK {
		t.Fatalf("exit=%d, want ExitOK", code)
	}
	if writerCalls != 0 {
		t.Fatalf("writer child ran %d times, want 0 (write call was cut)", writerCalls)
	}
	if len(bodies) < 2 {
		t.Fatalf("main requests=%d, want >= 2", len(bodies))
	}
	req2 := string(bodies[1])
	if !strings.Contains(req2, cutWriteSplitSentence) {
		t.Errorf("request 2 missing cut-write split sentence:\n%s", req2)
	}
}

func TestCutNonWriteRecoveryByteIdentical(t *testing.T) {
	frames := append([]string{contentChunk("partial answer")},
		cutToolCallFrames("call_1", "read_file", `{"path":"some/long`)...)
	s := newCutWriteServer(t, frames)
	code, bodies, _ := s.run(t)
	if code != ExitOK {
		t.Fatalf("exit=%d, want ExitOK", code)
	}
	if len(bodies) < 2 {
		t.Fatalf("main requests=%d, want >= 2", len(bodies))
	}
	req2 := string(bodies[1])
	if !strings.Contains(req2, cutWriteGenericPrompt) {
		t.Errorf("request 2 missing generic continuation prompt:\n%s", req2)
	}
	if strings.Contains(req2, cutWriteSplitSentence) {
		t.Errorf("request 2 must not contain cut-write split sentence:\n%s", req2)
	}
}

// TestCutWriteRecoveryWriterOff: with the writer role off, a cut write call
// falls back to the generic continuation prompt instead of the split sentence.
func TestCutWriteRecoveryWriterOff(t *testing.T) {
	frames := cutToolCallFrames("call_1", "write",
		`{"spec":"a very long`, ` specification that never closes`)
	s := newCutWriteServer(t, frames)
	s.writerOn = false
	code, bodies, _ := s.run(t)
	if code != ExitOK {
		t.Fatalf("exit=%d, want ExitOK", code)
	}
	if len(bodies) < 2 {
		t.Fatalf("main requests=%d, want >= 2", len(bodies))
	}
	req2 := string(bodies[1])
	if !strings.Contains(req2, cutWriteGenericPrompt) {
		t.Errorf("request 2 missing generic continuation prompt:\n%s", req2)
	}
	if strings.Contains(req2, cutWriteSplitSentence) {
		t.Errorf("request 2 must not contain cut-write split sentence when writer is off:\n%s", req2)
	}
}

// TestCutWriteSecondCutFatal: the recovery is one-shot — when the
// continuation is cut a second time, the turn aborts with TokenLimitError
// (exit ExitIncomplete, "token limit again" in the output) instead of
// recovering again.
func TestCutWriteSecondCutFatal(t *testing.T) {
	frames := cutToolCallFrames("call_1", "write",
		`{"spec":"a very long`, ` specification that never closes`)
	s := newCutWriteServer(t, frames)
	s.secondFrames = frames
	code, _, _, out := s.runOut(t)
	if code == ExitOK {
		t.Fatalf("exit=ExitOK, want non-OK; out:\n%s", out)
	}
	if !strings.Contains(out, "token limit again") {
		t.Errorf("output missing %q:\n%s", "token limit again", out)
	}
}

// TestModelWriterOffRemovesWriterTools: /model writer off via preRun must
// strip the writer tools (write, revise) from the captured request and leave
// the direct edit tool (edit_file) advertised.
func TestModelWriterOffRemovesWriterTools(t *testing.T) {
	frames := []string{contentChunk("ok"), `{"choices":[{"delta":{},"finish_reason":"stop"}]}`}
	// Positive control: with the writer on and no command, the request
	// must advertise write and revise — the off assertions below are
	// otherwise vacuous.
	ctrl := newCutWriteServer(t, frames)
	ctrlCode, ctrlBodies, _ := ctrl.run(t)
	if ctrlCode != ExitOK || len(ctrlBodies) < 1 {
		t.Fatalf("control: exit=%d requests=%d, want ExitOK and >= 1", ctrlCode, len(ctrlBodies))
	}
	ctrlReq := string(ctrlBodies[0])
	if !strings.Contains(ctrlReq, `"name":"write"`) || !strings.Contains(ctrlReq, `"name":"revise"`) {
		t.Fatalf("control: writer-on request must advertise write and revise:\n%s", ctrlReq)
	}
	s := newCutWriteServer(t, frames)
	s.preRun = func(app *agent.App) {
		handled, _, _ := agent.HandleTUICommand("/model writer off", app)
		if !handled {
			t.Error("/model writer off: handled = false, want true")
		}
	}
	code, bodies, _ := s.run(t)
	if code != ExitOK {
		t.Fatalf("exit=%d, want ExitOK", code)
	}
	if len(bodies) < 1 {
		t.Fatalf("main requests=%d, want >= 1", len(bodies))
	}
	req := string(bodies[0])
	if strings.Contains(req, `"name":"write"`) {
		t.Errorf("request must not contain write tool:\n%s", req)
	}
	if strings.Contains(req, `"name":"revise"`) {
		t.Errorf("request must not contain revise tool:\n%s", req)
	}
	if !strings.Contains(req, `"name":"edit_file"`) {
		t.Errorf("request missing edit_file tool:\n%s", req)
	}
}

// TestCutTextOnlyRecoveryByteIdentical: a text-only cut (no tool calls) must
// recover with the generic continuation prompt, unchanged.
func TestCutTextOnlyRecoveryByteIdentical(t *testing.T) {
	frames := []string{
		contentChunk("partial answer"),
		`{"choices":[{"delta":{},"finish_reason":"length"}]}`,
	}
	s := newCutWriteServer(t, frames)
	code, bodies, _ := s.run(t)
	if code != ExitOK {
		t.Fatalf("exit=%d, want ExitOK", code)
	}
	if len(bodies) < 2 {
		t.Fatalf("main requests=%d, want >= 2", len(bodies))
	}
	req2 := string(bodies[1])
	if !strings.Contains(req2, cutWriteGenericPrompt) {
		t.Errorf("request 2 missing generic continuation prompt:\n%s", req2)
	}
	if strings.Contains(req2, cutWriteSplitSentence) {
		t.Errorf("request 2 must not contain cut-write split sentence:\n%s", req2)
	}
}
