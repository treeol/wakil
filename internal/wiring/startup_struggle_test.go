package wiring

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/agent"
	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/core"
	"github.com/treeol/wakil/internal/core/event"
	"github.com/treeol/wakil/internal/core/sessionclient"
)

// counselServerFake returns a fake Mashūra transport that answers every
// panel call with a cited reply (never VOID) and counts how many times it
// was hit.
func counselServerFake(t *testing.T) (*atomic.Int64, func()) {
	t.Helper()
	count := new(atomic.Int64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		w.Header().Set("Content-Type", "application/json")
		// The panel dispatch reads the usage object for cost accounting;
		// the reply text must end with a LAST SECTION READ citation.
		text := "diagnosis: fix the loop exit condition\nLAST SECTION READ: Recent tool calls"
		writeCitedReplyFake(w, r, text, `{"input_tokens":100,"output_tokens":50}`)
	}))
	agent.SetOracleEndpointHook(srv.URL)
	return count, func() {
		agent.SetOracleEndpointHook("")
		srv.Close()
	}
}

// writeCitedReplyFake answers like a diligent reviewer: it ends its text
// with the mandatory citation. A fake that returns fixed text without it
// is (correctly) VOID.
func writeCitedReplyFake(w http.ResponseWriter, r *http.Request, text, usageJSON string) {
	raw, _ := io.ReadAll(r.Body)
	var body struct {
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(raw, &body)
	user := ""
	if len(body.Messages) > 0 {
		user = body.Messages[len(body.Messages)-1].Content
	}
	if i := strings.Index(user, "── Round 1 responses from other panel members ──"); i >= 0 {
		user = user[:i]
	}
	last, inFence := "", false
	for _, l := range strings.Split(user, "\n") {
		if strings.HasPrefix(l, "```") {
			inFence = !inFence
		}
		if inFence {
			continue
		}
		if strings.HasPrefix(l, "#") {
			last = strings.TrimSpace(strings.TrimLeft(l, "# "))
		} else if strings.HasPrefix(l, "── ") && strings.HasSuffix(l, " ──") {
			last = strings.TrimSuffix(strings.TrimPrefix(l, "── "), " ──")
		}
	}
	if last != "" {
		text += "\nLAST SECTION READ: " + last
	}
	var usage struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	}
	_ = json.Unmarshal([]byte(usageJSON), &usage)
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	fmt.Fprintf(w, "data: %s\n\n", mustJSONChunkFake(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": text}, "finish_reason": nil}}}))
	fmt.Fprintf(w, "data: %s\n\n", mustJSONChunkFake(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}}}))
	fmt.Fprintf(w, "data: %s\n\n", mustJSONChunkFake(map[string]any{"choices": []any{}, "usage": map[string]any{"prompt_tokens": usage.InputTokens, "completion_tokens": usage.OutputTokens}}))
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func mustJSONChunkFake(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func toolCallFramesFake(id, name string, argParts ...string) []string {
	frames := []string{
		fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":%q,"type":"function","function":{"name":%q,"arguments":""}}]},"finish_reason":null}]}`, id, name),
	}
	for _, p := range argParts {
		frames = append(frames, fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":%q}}]},"finish_reason":null}]}`, p))
	}
	return append(frames, `{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
}

var _ sessionclient.Facade

// struggleFramesFake builds the scripted model frames for the
// four-identical-writes sequence: write_file then failing run_shell,
// repeated four times, ending with a final text.
func struggleFramesFake() [][]string {
	var calls [][]string
	for i := 0; i < 4; i++ {
		id := fmt.Sprintf("c%d", i)
		args := fmt.Sprintf(`{"path":"answer.txt","content":%q}`, "same")
		calls = append(calls, toolCallFramesFake(id, "write_file", args))
		calls = append(calls, toolCallFramesFake(id+"s", "run_shell", `{"command":"./check.sh"}`))
	}
	calls = append(calls, []string{contentChunk("done")})
	return calls
}

// struggleCountingServer wraps sseServer's script with a thread-safe request
// counter in the SAME handler, so the struggle test can report how many model
// requests its turn made. sseServer itself must not change: 46 call sites
// across the package, many of which rely on its framesPerCall[0] repeat. The
// counter is a struct field here, not a closure local, so it can be read from
// the test body after the turn; count > script length means exhaustion — a
// 10th request replaying response 0.
type struggleCountingServer struct {
	srv    *httptest.Server
	mu     sync.Mutex
	attain int
}

// newStruggleCountingServer builds a scripted model server with the same
// framing as sseServer, plus a request counter.
func newStruggleCountingServer(t *testing.T, framesPerCall ...[]string) *struggleCountingServer {
	t.Helper()
	cs := &struggleCountingServer{}
	cs.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/v1/chat/completions") {
			http.NotFound(w, r)
			return
		}
		cs.mu.Lock()
		frames := framesPerCall[0]
		if cs.attain < len(framesPerCall) {
			frames = framesPerCall[cs.attain]
		}
		cs.attain++
		cs.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Errorf("ResponseWriter does not implement http.Flusher")
			return
		}
		flusher.Flush()
		for _, f := range frames {
			fmt.Fprintf(w, "data: %s\n\n", f)
			flusher.Flush()
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	return cs
}

// Count returns the number of model requests the server has received.
func (cs *struggleCountingServer) Count() int {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.attain
}

// Close stops the server.
func (cs *struggleCountingServer) Close() { cs.srv.Close() }

// URL returns the base URL of the counting server.
func (cs *struggleCountingServer) URL() string { return cs.srv.URL }

// dumpStruggleDiagnosis prints the durable failure evidence for a struggle
// test that timed out waiting for KindTurnCompleted: how many model requests
// the turn made (count > script length means script exhaustion, i.e. a 10th
// request replaying the first response), how many panel calls fired, and the
// delivered event kinds in order. It is a permanent on-timeout diagnostic,
// not a temporary local probe.
//
// It is FATAL: the timeout must stop the test here, exactly as waitUntil's
// t.Fatal did, so a turn that never completed cannot later pass the test's
// assertions on partial state. The snapshot is taken under the delivery
// mutex passed as a pointer — the call sites must not touch the slice or the
// Builder outside it, because the pump is still live at this point.
func dumpStruggleDiagnosis(t *testing.T, where string, srv *struggleCountingServer, count *atomic.Int64, delivered []event.Event, mu2 *sync.Mutex) {
	t.Helper()
	mu2.Lock()
	kinds := make([]string, 0, len(delivered))
	for _, ev := range delivered {
		kinds = append(kinds, ev.Kind.String())
	}
	countN := len(delivered)
	mu2.Unlock()
	counsel := count.Load()
	// One goroutine dump suffices to show where the turn is stuck.
	t.Fatalf("%s: KindTurnCompleted not delivered within deadline; model requests=%d, counsel calls=%d, delivered events (%d)=%v\nGoroutines:\n%s",
		where, srv.Count(), counsel, countN, kinds, debug.Stack())
}

// TestStrugglePathThroughRealStartup drives the real startup path
// (BootstrapTUI — the same bootstrap cmd/wakil calls) with an empty config
// and temp directories, sets the level with the same code /mashura <level>
// runs (DispatchCommand), then drives the four-identical-writes sequence
// with the fake transport.
//
// The earlier end-to-end test in internal/agent built an App by hand and
// passed while the real program left the cap at 0. This test closes that
// gap: the App, its cap and its counsel state come from bootstrap, not
// from a hand-set MaxCounsel.
//
// Group B additions: at level high the automatic round is delivered as a
// message from Wakil (no assistant mashura tool call in the outgoing
// payload), reaches the Mashūra tab as an async-job event marked started
// by Wakil, and one round per symptom per turn keeps the four-identical-
// writes sequence to the cap: four writes produce two rounds (rewrites +
// repeated failures) and no more.
func TestStrugglePathThroughRealStartup(t *testing.T) {
	t.Setenv("MASHURA_TEST_OR_KEY", "x")
	t.Setenv("MASHURA_TEST_KEY", "x")

	runHighCapture := func(t *testing.T) (string, int, []event.Event, []*agent.App) {
		t.Helper()
		count, cleanupCounsel := counselServerFake(t)
		t.Cleanup(cleanupCounsel)
		srv := newStruggleCountingServer(t, struggleFramesFake()...)
		t.Cleanup(srv.Close)
		exe := &struggleExec{shellErr: fmt.Errorf("check failed")}

		cfg := config.DefaultConfig()
		cfg.WorkDir = t.TempDir()
		cfg.ExecMode = "direct"
		cfg.Mashura = &config.MashuraConfig{
			Level:   "high",
			Members: []string{"openrouter:test-model-a", "openrouter:test-model-b"},
		}
		cfg.OpenRouterAPIKeyEnv = "MASHURA_TEST_OR_KEY"
		cfg.OracleAPIKeyEnv = "MASHURA_TEST_KEY"
		cfg.OracleModel = "test-model"
		cfg.Endpoint = config.EndpointConfig{Kind: config.EndpointKindOpenAI, BaseURL: srv.URL(), Model: "ilm"}
		cfg.BaseURL = srv.URL()

		var mu2 sync.Mutex
		var delivered []event.Event
		var out strings.Builder
		deliver := func(ev event.Event) {
			mu2.Lock()
			defer mu2.Unlock()
			delivered = append(delivered, ev)
			if ev.Kind == event.KindMessageDelta {
				if d, ok := ev.Payload.(event.MessageDelta); ok {
					out.WriteString(d.Text)
				}
			}
		}
		rt, cleanup, err := BootstrapTUI(cfg, exe, "", deliver, BootstrapTUIOpts{
			CounselMode: cfg.AutoCounsel,
			CounselMax:  cfg.CounselMaxPerSession,
		})
		if err != nil {
			t.Fatalf("BootstrapTUI: %v", err)
		}
		defer cleanup()

		f, ok := rt.Facade.(*wiringFacade)
		if !ok {
			t.Fatalf("Facade is %T, want *wiringFacade", rt.Facade)
		}
		app := f.app

		cr := f.DispatchCommand("/mashura high")
		if !cr.Handled {
			t.Fatalf("/mashura high: not handled")
		}
		f.SetAutoApprove(true)
		app.GrantBackendConsentForTest("openrouter")

		rt.StartEventPump(context.Background())
		snap := rt.Facade.Snapshot()
		if _, err := rt.Facade.SubmitInput(context.Background(), rt.Principal, core.SubmitInputRequest{
			SessionID: snap.SessionID,
			Text:      "write answer",
		}); err != nil {
			t.Fatalf("SubmitInput: %v", err)
		}
		if !waitEvent(t, 5*time.Second, func() bool {
			mu2.Lock()
			defer mu2.Unlock()
			for _, ev := range delivered {
				if ev.Kind == event.KindTurnCompleted {
					return true
				}
			}
			return false
		}) {
			dumpStruggleDiagnosis(t, "runHighCapture", srv, count, delivered, &mu2)
		}
		return out.String(), int(count.Load()), delivered, []*agent.App{app}
	}

	// Group B rule 4 through the real startup path: four identical writes
	// produce exactly one round (the rewrites symptom; the fourth write
	// is the same symptom and stays silent), at the default cap of 2 with
	// the repeated-failure trace absorbed by the rewrites rule.
	out, n, delivered, apps := runHighCapture(t)
	_ = out
	if n/2 != 1 {
		t.Fatalf("four identical writes: panel fired %d rounds, want 1", n/2)
	}
	// Group B rule 2: the automatic round reaches the Mashūra tab as an
	// async-job event, marked as started by Wakil.
	starts, dones := 0, 0
	for _, ev := range delivered {
		switch p := ev.Payload.(type) {
		case event.AsyncJobStarted:
			starts++
			if !strings.Contains(p.Label, "started by wakil") {
				t.Errorf("async-job start label %q must mark the round as started by Wakil", p.Label)
			}
		case event.AsyncJobCompleted:
			dones++
		}
	}
	if starts != 1 || dones != 1 {
		t.Fatalf("async-job events: starts=%d dones=%d, want 1/1 (one per automatic round)", starts, dones)
	}
	// Group B rule 3: the outgoing payload holds no assistant mashura tool
	// call for the automatic rounds, and the header is present once per
	// round.
	proj := apps[0].ConvSnapshot()
	hdr := 0
	for _, m := range proj {
		for _, tc := range m.ToolCalls {
			if strings.HasPrefix(tc.Function.Name, "mashura__") {
				t.Fatalf("outgoing payload holds an assistant mashura tool call (%q) the model did not make", tc.Function.Name)
			}
		}
		if m.Content != nil {
			hdr += strings.Count(*m.Content, "[automatic mashura round")
			if m.Role == "tool" && strings.Contains(*m.Content, "[automatic mashura round") {
				t.Fatal("automatic round delivered as a tool result; want a message from Wakil")
			}
		}
	}
	if hdr != 1 {
		t.Fatalf("automatic-round header present %d times in the projection, want 1 (once per round)", hdr)
	}

	runLevel := func(t *testing.T, level string) (string, int) {
		t.Helper()
		count, cleanupCounsel := counselServerFake(t)
		t.Cleanup(cleanupCounsel)
		srv := newStruggleCountingServer(t, struggleFramesFake()...)
		t.Cleanup(srv.Close)
		exe := &struggleExec{shellErr: fmt.Errorf("check failed")}

		// Empty config (DefaultConfig zero CounselMaxPerSession, no
		// AutoCounsel), temp workdir, direct executor — the same bootstrap
		// and wiring main.go uses.
		cfg := config.DefaultConfig()
		cfg.WorkDir = t.TempDir()
		cfg.ExecMode = "direct"
		cfg.Mashura = &config.MashuraConfig{
			Level:   level,
			Members: []string{"openrouter:test-model-a", "openrouter:test-model-b"},
		}
		cfg.OpenRouterAPIKeyEnv = "MASHURA_TEST_OR_KEY"
		cfg.OracleAPIKeyEnv = "MASHURA_TEST_KEY"
		cfg.OracleModel = "test-model"
		// Point the session client at the fake model server.
		cfg.Endpoint = config.EndpointConfig{Kind: config.EndpointKindOpenAI, BaseURL: srv.URL(), Model: "ilm"}
		cfg.BaseURL = srv.URL()

		// Deliver via BootstrapTUI's deliver callback. It must be created
		// before BootstrapTUI, so declare the delivery state here and pass
		// it into the bootstrap call below.
		var mu2 sync.Mutex
		var delivered []event.Event
		var out strings.Builder
		deliver := func(ev event.Event) {
			mu2.Lock()
			defer mu2.Unlock()
			delivered = append(delivered, ev)
			if ev.Kind == event.KindMessageDelta {
				if d, ok := ev.Payload.(event.MessageDelta); ok {
					out.WriteString(d.Text)
				}
			}
			// Status lines go through the notice path (SysNoteMsg →
			// KindSessionNote) since 0.8.11, not onto a.Out — collect them
			// here (the struggle assertions below check these notes).
			if ev.Kind == event.KindSessionNote {
				if n, ok := ev.Payload.(event.SessionNote); ok {
					out.WriteString(n.Text)
				}
			}
		}
		rt, cleanup, err := BootstrapTUI(cfg, exe, "", deliver, BootstrapTUIOpts{
			CounselMode: cfg.AutoCounsel,          // "" = not set, level decides
			CounselMax:  cfg.CounselMaxPerSession, // 0 = not set, default cap applies
		})
		if err != nil {
			t.Fatalf("BootstrapTUI: %v", err)
		}
		defer cleanup()

		f, ok := rt.Facade.(*wiringFacade)
		if !ok {
			t.Fatalf("Facade is %T, want *wiringFacade", rt.Facade)
		}
		app := f.app

		// The App built by bootstrap: counsel state must come from the
		// startup path, not from a hand-set cap.
		if app.MaxCounsel != 0 {
			t.Errorf("bootstrap left MaxCounsel=%d, want 0 (default cap applies at use time)", app.MaxCounsel)
		}
		if got := app.AutoCounselCap(); got != agent.DefaultMaxCounsel {
			t.Errorf("AutoCounselCap = %d, want default %d", got, agent.DefaultMaxCounsel)
		}
		if mode, _ := app.ResolveCounselMode(); mode != startupExpectedMode(level) {
			t.Errorf("level %s: resolved counsel mode = %q, want %q", level, mode, startupExpectedMode(level))
		}

		// Run /mashura <level> with the same code the user runs.
		cr := f.DispatchCommand("/mashura " + level)
		if !cr.Handled {
			t.Fatalf("/mashura %s: not handled", level)
		}
		// Auto-approve so the panel can run without a human confirmer,
		// as /auto does. The egress consent gate (Check A) still asks
		// through the same external_backend surface — grant it here.
		f.SetAutoApprove(true)
		app.GrantBackendConsentForTest("openrouter")

		// Drive the turn through the delivered event stream (TestBootstrapTUIFresh
		// pattern): StartEventPump streams through deliver; SubmitInput starts
		// the turn; wait for its completion.
		rt.StartEventPump(context.Background())
		snap := rt.Facade.Snapshot()
		if _, err := rt.Facade.SubmitInput(context.Background(), rt.Principal, core.SubmitInputRequest{
			SessionID: snap.SessionID,
			Text:      "write answer",
		}); err != nil {
			t.Fatalf("SubmitInput: %v", err)
		}
		if !waitEvent(t, 5*time.Second, func() bool {
			mu2.Lock()
			defer mu2.Unlock()
			for _, ev := range delivered {
				if ev.Kind == event.KindTurnCompleted {
					return true
				}
			}
			return false
		}) {
			dumpStruggleDiagnosis(t, "runLevel/"+level, srv, count, delivered, &mu2)
		}
		return out.String(), int(count.Load())
	}

	for _, level := range []string{"off", "low", "medium", "high"} {
		t.Run(level, func(t *testing.T) {
			out, n := runLevel(t, level)
			switch level {
			case "off":
				if strings.Contains(out, "struggle detected") || strings.Contains(out, "starting mashura debug") {
					t.Errorf("off: want no struggle output, got %q", out)
				}
				if n != 0 {
					t.Errorf("off: panel fired %d times, want 0", n)
				}
			case "low", "medium":
				if !strings.Contains(out, "· struggle detected — mashura__debug can diagnose; symptom:") {
					t.Errorf("%s: missing suggest note; out=%q", level, out)
				}
				if strings.Contains(out, "starting mashura debug") {
					t.Errorf("%s: suggest case must not announce a panel; out=%q", level, out)
				}
				if n != 0 {
					t.Errorf("%s: panel fired %d times, want 0", level, n)
				}
			case "high":
				if n == 0 {
					t.Errorf("high: panel never fired; out=%q", out)
				}
				if !strings.Contains(out, "⚡ struggle detected: starting mashura debug (level high, 2 members, single pass, round 1 of 2)") {
					t.Errorf("high: missing single-pass announce with default cap; out=%q", out)
				}
			}
		})
	}
}

func startupExpectedMode(level string) string {
	switch level {
	case "off":
		return "off"
	case "low", "medium":
		return "suggest"
	default:
		return "auto"
	}
}

// struggleExec is a fake executor whose run_shell fails (so the check after
// each write fails) and whose writes succeed.
type struggleExec struct {
	fakeExec
	shellErr error
}

func (e *struggleExec) RunShell(ctx context.Context, c string) (string, error) {
	return "check failed", e.shellErr
}
