package stdio

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/core"
	"github.com/treeol/wakil/internal/core/event"
	"github.com/treeol/wakil/internal/core/sessionclient"
	"github.com/treeol/wakil/internal/proxy"
)

const testTimeout = 5 * time.Second

// fakeFacade stands in for the wiring facade. Only the methods the server
// calls are implemented; any other call panics through the nil embedded
// interface, which is what a test should see.
type fakeFacade struct {
	sessionclient.Facade

	mu           sync.Mutex
	deliver      func(event.Event)
	pumpStarted  bool
	submitted    []core.SubmitInputRequest
	submitErr    error
	decisions    []core.ApprovalDecision
	respondErr   error
	interrupts   int
	interruptErr error
	conv         []proxy.Message
	lastSeq      event.Seq
	startupNote  string
	deferred     string
	subscribeAt  event.Seq
}

const fakeSession = event.SessionID("ses_test")

func (f *fakeFacade) Snapshot() sessionclient.ClientSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return sessionclient.ClientSnapshot{
		SessionID: fakeSession,
		ChatID:    "chat-1",
		Workspace: "/home/u/proj",
		Backend:   "openrouter",
		Model:     "test-model",
		Conv:      append([]proxy.Message(nil), f.conv...),
	}
}

func (f *fakeFacade) Info() sessionclient.InfoSnapshot {
	return sessionclient.InfoSnapshot{
		ChatID:         "chat-1",
		Cwd:            "/home/u/proj",
		ExecMode:       "direct",
		EffectiveModel: "test-model",
		ContextLimit:   sessionclient.ContextLimit{NCtx: 200000, Source: "backend"},
		ContextUsed:    31000,
		MCPServers:     []sessionclient.MCPServerInfo{{Name: "docs", Status: "up", ToolN: 3}},
	}
}

func (f *fakeFacade) Consent() sessionclient.Consent {
	return sessionclient.Consent{AllowReads: true}
}

func (f *fakeFacade) SessionSnapshot(context.Context, core.Principal, event.SessionID) (core.SessionSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return core.SessionSnapshot{LastSeq: f.lastSeq}, nil
}

func (f *fakeFacade) Subscribe(_ context.Context, _ core.Principal, _ event.SessionID, after event.Seq, deliver func(event.Event)) (core.EventSubscription, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deliver = deliver
	f.subscribeAt = after
	return nil, nil
}

func (f *fakeFacade) StartEventPump(context.Context) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pumpStarted = true
}

func (f *fakeFacade) RunDeferredStartup(done func(note string)) bool {
	done(f.deferred)
	return true
}

func (f *fakeFacade) ConsumeStartupNote() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	note := f.startupNote
	f.startupNote = ""
	return note
}

func (f *fakeFacade) SubmitInput(_ context.Context, _ core.Principal, req core.SubmitInputRequest) (core.TurnAck, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.submitErr != nil {
		return core.TurnAck{}, f.submitErr
	}
	f.submitted = append(f.submitted, req)
	return core.TurnAck{SessionID: req.SessionID, TurnID: "trn_01"}, nil
}

func (f *fakeFacade) RespondToApproval(_ context.Context, _ core.Principal, d core.ApprovalDecision) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.respondErr != nil {
		return f.respondErr
	}
	f.decisions = append(f.decisions, d)
	return nil
}

func (f *fakeFacade) Interrupt(context.Context, core.Principal, event.SessionID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.interrupts++
	return f.interruptErr
}

// emit sends one event the way the pump would.
func (f *fakeFacade) emit(t *testing.T, seq event.Seq, kind event.Kind, payload any) {
	t.Helper()
	f.mu.Lock()
	deliver, started := f.deliver, f.pumpStarted
	f.mu.Unlock()
	if deliver == nil || !started {
		t.Fatalf("emit %s: subscribed=%v pump started=%v", kind, deliver != nil, started)
	}
	deliver(event.Event{
		SessionID: fakeSession,
		Seq:       seq,
		Ts:        time.Date(2026, 12, 3, 10, 15, 4, 211000000, time.UTC),
		Kind:      kind,
		Payload:   payload,
	})
}

// harness runs Serve over two pipes and plays the client.
type harness struct {
	t      *testing.T
	in     *io.PipeWriter
	lines  chan map[string]any
	served chan error
	notes  []map[string]any
	nextID int

	facade *fakeFacade

	mu     sync.Mutex
	closed int
	// onClose, when set, runs inside Runtime.Close.
	onClose func()
}

func newHarness(t *testing.T, bootstrap BootstrapFunc) *harness {
	t.Helper()
	return newHarnessWaits(t, bootstrap, bootstrapWait, flushWait)
}

// newHarnessWaits is newHarness with the server's two shutdown waits set.
func newHarnessWaits(t *testing.T, bootstrap BootstrapFunc, bootWait, outWait time.Duration) *harness {
	t.Helper()
	h := &harness{
		t:      t,
		lines:  make(chan map[string]any, 64),
		served: make(chan error, 1),
		facade: &fakeFacade{lastSeq: 41},
	}
	if bootstrap == nil {
		bootstrap = func(_ string, progress func(string)) (*Runtime, error) {
			progress("starting executor…")
			return h.runtime(), nil
		}
	}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	h.in = inW
	go func() {
		err := serve(inR, outW, Options{ServerName: "wakil", ServerVersion: "test", Bootstrap: bootstrap, Log: io.Discard}, bootWait, outWait)
		_ = outW.Close()
		h.served <- err
	}()
	go func() {
		defer close(h.lines)
		sc := bufio.NewScanner(outR)
		sc.Buffer(make([]byte, 0, 64<<10), 8<<20)
		for sc.Scan() {
			var m map[string]any
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
				t.Errorf("server wrote a line that is not one JSON object: %q", sc.Text())
				continue
			}
			h.lines <- m
		}
	}()
	t.Cleanup(func() { _ = inW.Close() })
	return h
}

func (h *harness) runtime() *Runtime {
	return &Runtime{
		Facade:    h.facade,
		Principal: core.EmbeddedPrincipal(),
		Close: func() {
			h.mu.Lock()
			h.closed++
			fn := h.onClose
			h.mu.Unlock()
			if fn != nil {
				fn()
			}
		},
	}
}

func (h *harness) closeCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closed
}

func (h *harness) write(line string) {
	h.t.Helper()
	if _, err := io.WriteString(h.in, line+"\n"); err != nil {
		h.t.Fatalf("write request: %v", err)
	}
}

func (h *harness) read() (map[string]any, bool) {
	h.t.Helper()
	select {
	case m, ok := <-h.lines:
		return m, ok
	case <-time.After(testTimeout):
		h.t.Fatal("timed out waiting for a line from the server")
		return nil, false
	}
}

// send writes a request and returns its id.
func (h *harness) send(method string, params any) int {
	h.t.Helper()
	h.nextID++
	req := map[string]any{"jsonrpc": "2.0", "id": h.nextID, "method": method}
	if params != nil {
		req["params"] = params
	}
	b, err := json.Marshal(req)
	if err != nil {
		h.t.Fatal(err)
	}
	h.write(string(b))
	return h.nextID
}

// await reads until the response with the given id; notifications that arrive
// first are kept for note.
func (h *harness) await(id int) map[string]any {
	h.t.Helper()
	for {
		m, ok := h.read()
		if !ok {
			h.t.Fatalf("output closed while waiting for response %d", id)
		}
		if _, isResponse := m["id"]; !isResponse {
			h.notes = append(h.notes, m)
			continue
		}
		if got, _ := m["id"].(float64); int(got) != id {
			h.t.Fatalf("response for id %v while waiting for %d: %v", m["id"], id, m)
		}
		return m
	}
}

// call sends a request and returns its result; an error response fails the test.
func (h *harness) call(method string, params any) map[string]any {
	h.t.Helper()
	m := h.await(h.send(method, params))
	if m["error"] != nil {
		h.t.Fatalf("%s failed: %v", method, m["error"])
	}
	result, ok := m["result"].(map[string]any)
	if !ok {
		h.t.Fatalf("%s: result is not an object: %v", method, m)
	}
	return result
}

// callErr sends a request that must fail and returns (code, data.code, data.reason).
func (h *harness) callErr(method string, params any) (int, string, string) {
	h.t.Helper()
	return errorOf(h.t, h.await(h.send(method, params)))
}

func errorOf(t *testing.T, m map[string]any) (int, string, string) {
	t.Helper()
	e, ok := m["error"].(map[string]any)
	if !ok {
		t.Fatalf("expected an error response, got %v", m)
	}
	code, _ := e["code"].(float64)
	data, _ := e["data"].(map[string]any)
	dataCode, _ := data["code"].(string)
	reason, _ := data["reason"].(string)
	return int(code), dataCode, reason
}

// note returns the next notification with the given method, from the ones kept
// by await or from the stream.
func (h *harness) note(method string) map[string]any {
	h.t.Helper()
	for {
		for i, n := range h.notes {
			if n["method"] == method {
				h.notes = append(h.notes[:i], h.notes[i+1:]...)
				params, _ := n["params"].(map[string]any)
				return params
			}
		}
		m, ok := h.read()
		if !ok {
			h.t.Fatalf("output closed while waiting for notification %q", method)
		}
		if _, isResponse := m["id"]; isResponse {
			h.t.Fatalf("response while waiting for notification %q: %v", method, m)
		}
		h.notes = append(h.notes, m)
	}
}

func (h *harness) initialize() map[string]any {
	h.t.Helper()
	result := h.call("initialize", map[string]any{
		"protocol_version": ProtocolVersion,
		"client":           map[string]any{"name": "test", "version": "0"},
	})
	h.note("info") // deferred startup has finished
	return result
}

func (h *harness) waitServed() error {
	h.t.Helper()
	select {
	case err := <-h.served:
		return err
	case <-time.After(testTimeout):
		h.t.Fatal("Serve did not return")
		return nil
	}
}

func str(s string) *string { return &s }

func TestInitializeReturnsStateThenInfo(t *testing.T) {
	h := newHarness(t, nil)
	h.facade.startupNote = "resumed chat-1"
	h.facade.deferred = "memory: 2 proposals pending"
	h.facade.conv = []proxy.Message{
		{Role: "user", Content: str("look at this"), Images: []proxy.ImagePart{
			{Path: "shot.png", DataURL: "data:image/png;base64,AAAA", MIME: "image/png", Size: 3},
		}},
		{Role: "assistant", ToolCalls: []proxy.ToolCall{
			{ID: "call_1", Type: "function", ThoughtSignature: "sig",
				Function: proxy.FunctionCall{Name: "run_shell", Arguments: `{"cmd":"ls"}`}},
		}},
		{Role: "tool", ToolCallID: "call_1", Name: "run_shell", Content: str("a.go")},
	}

	if _, dataCode, _ := h.callErr("turn/submit", map[string]any{"text": "hi"}); dataCode != errNotInitialized {
		t.Fatalf("before initialize: data.code = %q, want %q", dataCode, errNotInitialized)
	}

	id := h.send("initialize", map[string]any{"protocol_version": 1, "client": map[string]any{"name": "test"}})
	resp := h.await(id)
	if resp["error"] != nil {
		t.Fatalf("initialize failed: %v", resp["error"])
	}
	if p := h.note("startup/progress"); p["text"] != "starting executor…" {
		t.Fatalf("startup/progress before the result: %v", p)
	}
	result := resp["result"].(map[string]any)
	if result["protocol_version"] != float64(1) {
		t.Fatalf("protocol_version = %v", result["protocol_version"])
	}
	if server := result["server"].(map[string]any); server["name"] != "wakil" || server["version"] != "test" {
		t.Fatalf("server = %v", server)
	}

	state := result["state"].(map[string]any)
	for key, want := range map[string]any{
		"session_id":   "ses_test",
		"chat_id":      "chat-1",
		"workspace":    "/home/u/proj",
		"backend":      "openrouter",
		"model":        "test-model",
		"last_seq":     float64(41),
		"startup_note": "resumed chat-1",
	} {
		if state[key] != want {
			t.Errorf("state.%s = %v, want %v", key, state[key], want)
		}
	}
	if q, ok := state["queued"].([]any); !ok || len(q) != 0 {
		t.Errorf("state.queued = %v, want []", state["queued"])
	}
	if state["workflow"] != nil {
		t.Errorf("state.workflow = %v, want null", state["workflow"])
	}
	consent := state["consent"].(map[string]any)
	if consent["allow_reads"] != true || consent["auto_approve"] != false {
		t.Errorf("state.consent = %v", consent)
	}
	info := state["info"].(map[string]any)
	if ctx := info["context"].(map[string]any); ctx["limit"] != float64(200000) || ctx["used"] != float64(31000) {
		t.Errorf("state.info.context = %v", ctx)
	}
	if servers := info["mcp_servers"].([]any); len(servers) != 1 || servers[0].(map[string]any)["tools"] != float64(3) {
		t.Errorf("state.info.mcp_servers = %v", info["mcp_servers"])
	}
	if rows, ok := info["costs"].(map[string]any)["rows"].([]any); !ok || len(rows) != 0 {
		t.Errorf("state.info.costs.rows = %v, want []", info["costs"])
	}

	transcript := state["transcript"].([]any)
	if len(transcript) != 3 {
		t.Fatalf("transcript has %d messages, want 3", len(transcript))
	}
	user := transcript[0].(map[string]any)
	images := user["images"].([]any)
	if img := images[0].(map[string]any); img["path"] != "shot.png" || img["mime"] != "image/png" || img["size"] != float64(3) {
		t.Errorf("image = %v", img)
	}
	if raw, _ := json.Marshal(result); strings.Contains(string(raw), "base64") || strings.Contains(string(raw), "sig") {
		t.Errorf("state carries image data or a thought signature: %s", raw)
	}
	assistant := transcript[1].(map[string]any)
	if _, has := assistant["content"]; !has || assistant["content"] != nil {
		t.Errorf("assistant content = %v, want null", assistant["content"])
	}
	call := assistant["tool_calls"].([]any)[0].(map[string]any)
	if fn := call["function"].(map[string]any); call["id"] != "call_1" || fn["name"] != "run_shell" {
		t.Errorf("tool call = %v", call)
	}
	if tool := transcript[2].(map[string]any); tool["tool_call_id"] != "call_1" || tool["content"] != "a.go" {
		t.Errorf("tool message = %v", tool)
	}

	// The subscription starts at the head the state reports, not at zero.
	h.facade.mu.Lock()
	at := h.facade.subscribeAt
	h.facade.mu.Unlock()
	if at != 41 {
		t.Errorf("subscribed after seq %d, want 41", at)
	}

	if note := h.note("info"); note["note"] != "memory: 2 proposals pending" {
		t.Fatalf("info after deferred startup: note = %v", note["note"])
	}

	// The startup note is handed out once.
	if again := h.call("session/state", nil); again["startup_note"] != "" {
		t.Errorf("second startup_note = %v, want empty", again["startup_note"])
	}
}

func TestInitializeRules(t *testing.T) {
	h := newHarness(t, nil)
	if code, _, _ := h.callErr("initialize", map[string]any{"protocol_version": 2}); code != codeInvalidParams {
		t.Fatalf("protocol_version 2: code = %d, want %d", code, codeInvalidParams)
	}
	h.initialize()
	if _, dataCode, _ := h.callErr("initialize", map[string]any{"protocol_version": 1}); dataCode != errAlreadyInitialized {
		t.Fatalf("second initialize: data.code = %q, want %q", dataCode, errAlreadyInitialized)
	}
}

func TestInitializeFailureNamesReasonAndCanBeRetried(t *testing.T) {
	var h *harness
	attempts := 0
	h = newHarness(t, func(resumeID string, _ func(string)) (*Runtime, error) {
		attempts++
		if attempts == 1 {
			return nil, &StartupError{Reason: ReasonSandboxUnacknowledged, Err: errors.New("sandbox: risk is not acknowledged")}
		}
		if resumeID != "abc" {
			t.Errorf("resume_id = %q, want %q", resumeID, "abc")
		}
		return h.runtime(), nil
	})
	params := map[string]any{"protocol_version": 1, "resume_id": "abc"}

	code, dataCode, reason := h.callErr("initialize", params)
	if code != codeApplication || dataCode != errStartupFailed || reason != ReasonSandboxUnacknowledged {
		t.Fatalf("got code %d, data.code %q, reason %q", code, dataCode, reason)
	}
	if _, dataCode, _ := h.callErr("session/state", nil); dataCode != errNotInitialized {
		t.Fatalf("after failed initialize: data.code = %q, want %q", dataCode, errNotInitialized)
	}
	h.call("initialize", params)
}

func TestStartupErrorWithoutReason(t *testing.T) {
	e := startupError(errors.New("boom"))
	if e.Data.Code != errStartupFailed || e.Data.Reason != ReasonSession {
		t.Fatalf("data = %+v", e.Data)
	}
}

func TestTurnSubmitAndEvents(t *testing.T) {
	h := newHarness(t, nil)
	h.initialize()

	result := h.call("turn/submit", map[string]any{"text": "run the tests", "read_action": true, "request_id": "r1"})
	if result["turn_id"] != "trn_01" {
		t.Fatalf("turn_id = %v", result["turn_id"])
	}
	h.facade.mu.Lock()
	got := h.facade.submitted[0]
	h.facade.mu.Unlock()
	want := core.SubmitInputRequest{SessionID: fakeSession, Text: "run the tests", ReadAction: true, RequestID: "r1"}
	if got != want {
		t.Fatalf("submitted %+v, want %+v", got, want)
	}

	// While the turn runs a second prompt is refused, not queued by the host.
	if _, dataCode, _ := h.callErr("turn/submit", map[string]any{"text": "and lint"}); dataCode != errTurnInProgress {
		t.Fatalf("mid-turn submit: data.code = %q, want %q", dataCode, errTurnInProgress)
	}

	h.facade.emit(t, 42, event.KindTurnStarted, event.TurnStarted{TurnID: "trn_01", TurnIndex: 1})
	h.facade.emit(t, 0, event.KindMessageDelta, event.MessageDelta{})
	h.facade.emit(t, 43, event.KindTurnCompleted, event.TurnCompleted{TurnID: "trn_01", Outcome: "complete"})

	started := h.note("event")
	if started["session_id"] != "ses_test" || started["seq"] != float64(42) || started["kind"] != "turn_started" ||
		started["class"] != "durable" || started["ts"] != "2026-12-03T10:15:04.211Z" {
		t.Fatalf("turn_started envelope = %v", started)
	}
	// Payload fields keep the names the event log stores.
	if payload := started["payload"].(map[string]any); payload["TurnID"] != "trn_01" || payload["TurnIndex"] != float64(1) {
		t.Fatalf("turn_started payload = %v", payload)
	}
	if delta := h.note("event"); delta["class"] != "ephemeral" || delta["seq"] != float64(0) {
		t.Fatalf("message_delta envelope = %v", delta)
	}
	if done := h.note("event"); done["kind"] != "turn_completed" {
		t.Fatalf("third event = %v", done)
	}
	// info follows the end of a turn.
	if info := h.note("info"); info["info"] == nil || info["consent"] == nil {
		t.Fatalf("info after turn_completed = %v", info)
	}

	h.call("turn/submit", map[string]any{"text": "and lint"})
}

func TestTurnStaysActiveWhileWorkflowContinues(t *testing.T) {
	h := newHarness(t, nil)
	h.initialize()
	h.facade.emit(t, 42, event.KindTurnStarted, event.TurnStarted{TurnID: "trn_01", TurnIndex: 1})
	h.facade.emit(t, 43, event.KindTurnCompleted, event.TurnCompleted{TurnID: "trn_01", Outcome: "complete", WorkflowWillContinue: true})
	h.note("info")
	if _, dataCode, _ := h.callErr("turn/submit", map[string]any{"text": "hi"}); dataCode != errTurnInProgress {
		t.Fatalf("between workflow steps: data.code = %q, want %q", dataCode, errTurnInProgress)
	}
}

func TestSubmitErrorIsMappedAndFreesTheTurn(t *testing.T) {
	h := newHarness(t, nil)
	h.initialize()

	h.facade.mu.Lock()
	h.facade.submitErr = core.ErrInvalidInput
	h.facade.mu.Unlock()
	if _, dataCode, _ := h.callErr("turn/submit", map[string]any{"text": ""}); dataCode != errInvalidInput {
		t.Fatalf("data.code = %q, want %q", dataCode, errInvalidInput)
	}

	h.facade.mu.Lock()
	h.facade.submitErr = errors.New("disk on fire")
	h.facade.mu.Unlock()
	if code, dataCode, _ := h.callErr("turn/submit", map[string]any{"text": "x"}); code != codeInternalError || dataCode != "" {
		t.Fatalf("unnamed error: code %d, data.code %q", code, dataCode)
	}

	h.facade.mu.Lock()
	h.facade.submitErr = nil
	h.facade.mu.Unlock()
	h.call("turn/submit", map[string]any{"text": "x"})
}

func TestInterrupt(t *testing.T) {
	h := newHarness(t, nil)
	h.initialize()
	h.call("turn/interrupt", nil)
	h.facade.mu.Lock()
	defer h.facade.mu.Unlock()
	if h.facade.interrupts != 1 {
		t.Fatalf("interrupts = %d, want 1", h.facade.interrupts)
	}
}

func TestApprovalOnlyAcceptsWhatWasOffered(t *testing.T) {
	h := newHarness(t, nil)
	h.initialize()
	respond := func(id, outcome string) map[string]any {
		return h.await(h.send("approval/respond", map[string]any{"approval_id": id, "outcome": outcome, "reason": "because"}))
	}
	dataCode := func(m map[string]any) string {
		_, c, _ := errorOf(t, m)
		return c
	}

	if got := dataCode(respond("apr_unknown", "allow_once")); got != errApprovalNotFound {
		t.Fatalf("unknown approval: %q, want %q", got, errApprovalNotFound)
	}

	h.facade.emit(t, 42, event.KindApprovalRequested, event.ApprovalRequested{
		ApprovalID: "apr_01", ToolName: "edit_file", Headline: "Apply edit?",
	})
	h.note("event")

	if code, _, _ := errorOf(t, respond("apr_01", "always")); code != codeInvalidParams {
		t.Fatalf("unknown outcome: code %d, want %d", code, codeInvalidParams)
	}
	for _, outcome := range []string{"allow_reads_once", "grant_tool"} {
		if got := dataCode(respond("apr_01", outcome)); got != errApprovalNotOffered {
			t.Fatalf("%s on a plain approval: %q, want %q", outcome, got, errApprovalNotOffered)
		}
	}
	h.facade.mu.Lock()
	reached := len(h.facade.decisions)
	h.facade.mu.Unlock()
	if reached != 0 {
		t.Fatalf("%d refused answers reached the session host", reached)
	}

	if m := respond("apr_01", "allow_once"); m["error"] != nil {
		t.Fatalf("allow_once failed: %v", m["error"])
	}
	h.facade.mu.Lock()
	decision := h.facade.decisions[0]
	h.facade.mu.Unlock()
	wantDecision := core.ApprovalDecision{SessionID: fakeSession, ApprovalID: "apr_01", Outcome: core.ApprovalAllowOnce, Reason: "because"}
	if decision != wantDecision {
		t.Fatalf("decision = %+v, want %+v", decision, wantDecision)
	}

	// The same answer again is fine and is not sent twice; another one is not.
	if m := respond("apr_01", "allow_once"); m["error"] != nil {
		t.Fatalf("repeated allow_once failed: %v", m["error"])
	}
	if got := dataCode(respond("apr_01", "deny")); got != errApprovalResolved {
		t.Fatalf("deny after allow_once: %q, want %q", got, errApprovalResolved)
	}
	h.facade.mu.Lock()
	reached = len(h.facade.decisions)
	h.facade.mu.Unlock()
	if reached != 1 {
		t.Fatalf("%d decisions reached the session host, want 1", reached)
	}
}

func TestApprovalOfferedOutcomesPass(t *testing.T) {
	h := newHarness(t, nil)
	h.initialize()
	h.facade.emit(t, 42, event.KindApprovalRequested, event.ApprovalRequested{ApprovalID: "apr_read", ReadAction: true})
	h.facade.emit(t, 43, event.KindApprovalRequested, event.ApprovalRequested{ApprovalID: "apr_grant", GrantEligible: true})
	h.call("approval/respond", map[string]any{"approval_id": "apr_read", "outcome": "allow_reads_once"})
	h.call("approval/respond", map[string]any{"approval_id": "apr_grant", "outcome": "grant_tool"})
}

func TestApprovalResolvedElsewhere(t *testing.T) {
	h := newHarness(t, nil)
	h.initialize()
	h.facade.emit(t, 42, event.KindApprovalRequested, event.ApprovalRequested{ApprovalID: "apr_01"})
	// An interrupt declines a parked approval on the host's side.
	h.facade.emit(t, 43, event.KindApprovalResolved, event.ApprovalResolved{ApprovalID: "apr_01", Outcome: "declined"})

	h.call("approval/respond", map[string]any{"approval_id": "apr_01", "outcome": "deny"})
	if _, dataCode, _ := h.callErr("approval/respond", map[string]any{"approval_id": "apr_01", "outcome": "allow_once"}); dataCode != errApprovalResolved {
		t.Fatalf("data.code = %q, want %q", dataCode, errApprovalResolved)
	}

	// Once the turn has ended the approval is forgotten.
	h.facade.emit(t, 44, event.KindTurnCompleted, event.TurnCompleted{TurnID: "trn_01", Outcome: "cancelled"})
	h.note("info")
	if _, dataCode, _ := h.callErr("approval/respond", map[string]any{"approval_id": "apr_01", "outcome": "deny"}); dataCode != errApprovalNotFound {
		t.Fatalf("after the turn: data.code = %q, want %q", dataCode, errApprovalNotFound)
	}
}

// An interrupt declines a waiting approval inside the session. An answer that
// crosses with it reaches a session that no longer knows the approval, before
// the approval_resolved event has passed through the server.
func TestApprovalAnswerCrossesWithInterrupt(t *testing.T) {
	for _, hostErr := range []error{core.ErrApprovalNotFound, core.ErrApprovalAlreadyResolved} {
		h := newHarness(t, nil)
		h.initialize()
		h.facade.emit(t, 42, event.KindApprovalRequested, event.ApprovalRequested{ApprovalID: "apr_01"})
		h.facade.mu.Lock()
		h.facade.respondErr = hostErr
		h.facade.mu.Unlock()

		if _, dataCode, _ := h.callErr("approval/respond", map[string]any{"approval_id": "apr_01", "outcome": "allow_once"}); dataCode != errApprovalResolved {
			t.Fatalf("%v: allow_once: data.code = %q, want %q", hostErr, dataCode, errApprovalResolved)
		}
		h.call("approval/respond", map[string]any{"approval_id": "apr_01", "outcome": "deny"})
	}
}

// The session accepts an answer that crosses with an interrupt and declines
// all the same. The event decides what the approval was resolved as.
func TestApprovalEventOverridesAcceptedAnswer(t *testing.T) {
	h := newHarness(t, nil)
	h.initialize()
	h.facade.emit(t, 42, event.KindApprovalRequested, event.ApprovalRequested{ApprovalID: "apr_01"})
	h.call("approval/respond", map[string]any{"approval_id": "apr_01", "outcome": "allow_once"})
	h.facade.emit(t, 43, event.KindApprovalResolved, event.ApprovalResolved{ApprovalID: "apr_01", Outcome: "declined"})

	if _, dataCode, _ := h.callErr("approval/respond", map[string]any{"approval_id": "apr_01", "outcome": "allow_once"}); dataCode != errApprovalResolved {
		t.Fatalf("allow_once after a declined event: data.code = %q, want %q", dataCode, errApprovalResolved)
	}
	h.call("approval/respond", map[string]any{"approval_id": "apr_01", "outcome": "deny"})
}

func TestInterruptWithNothingRunningSucceeds(t *testing.T) {
	h := newHarness(t, nil)
	h.initialize()
	h.facade.mu.Lock()
	h.facade.interruptErr = core.ErrInvalidStateTransition
	h.facade.mu.Unlock()
	h.call("turn/interrupt", nil)

	h.facade.mu.Lock()
	h.facade.interruptErr = core.ErrSessionClosed
	h.facade.mu.Unlock()
	if _, dataCode, _ := h.callErr("turn/interrupt", nil); dataCode != errSessionClosed {
		t.Fatalf("data.code = %q, want %q", dataCode, errSessionClosed)
	}
}

// A failed turn ends with turn_completed and then session_error. The second
// event must not free the turn the client has submitted in between.
func TestSessionErrorDoesNotFreeTheNextTurn(t *testing.T) {
	h := newHarness(t, nil)
	h.initialize()
	h.call("turn/submit", map[string]any{"text": "one"})
	h.facade.emit(t, 42, event.KindTurnStarted, event.TurnStarted{TurnID: "trn_01", TurnIndex: 1})
	h.facade.emit(t, 43, event.KindTurnCompleted, event.TurnCompleted{TurnID: "trn_01", Outcome: "stream_error"})
	h.note("info")
	h.call("turn/submit", map[string]any{"text": "two"})
	h.facade.emit(t, 44, event.KindSessionError, event.SessionError{Reason: "backend_failure", Err: "boom"})

	if _, dataCode, _ := h.callErr("turn/submit", map[string]any{"text": "three"}); dataCode != errTurnInProgress {
		t.Fatalf("data.code = %q, want %q", dataCode, errTurnInProgress)
	}
}

func TestSessionStateWithoutTranscript(t *testing.T) {
	h := newHarness(t, nil)
	h.facade.conv = []proxy.Message{{Role: "user", Content: str("hi")}}
	h.initialize()

	if with := h.call("session/state", nil); len(with["transcript"].([]any)) != 1 {
		t.Fatalf("default: transcript = %v", with["transcript"])
	}
	without := h.call("session/state", map[string]any{"transcript": false})
	if _, has := without["transcript"]; has {
		t.Fatalf("transcript: false still returned %v", without["transcript"])
	}
	if without["session_id"] != "ses_test" {
		t.Fatalf("session_id = %v", without["session_id"])
	}
}

func TestEmptyTranscriptIsAList(t *testing.T) {
	h := newHarness(t, nil)
	state := h.initialize()["state"].(map[string]any)
	if got, ok := state["transcript"].([]any); !ok || len(got) != 0 {
		t.Fatalf("transcript = %v, want []", state["transcript"])
	}
}

func TestProtocolErrors(t *testing.T) {
	h := newHarness(t, nil)

	h.write(`{"jsonrpc":"2.0","id":1,`)
	if m, _ := h.read(); m["id"] != nil || m["error"].(map[string]any)["code"] != float64(codeParseError) {
		t.Fatalf("broken JSON: %v", m)
	}
	h.write(`[{"jsonrpc":"2.0","id":1,"method":"session/state"}]`)
	if m, _ := h.read(); m["id"] != nil || m["error"].(map[string]any)["code"] != float64(codeInvalidRequest) {
		t.Fatalf("batch: %v", m)
	}
	h.write(`{"id":7,"method":"session/state"}`)
	if m, _ := h.read(); m["id"] != float64(7) || m["error"].(map[string]any)["code"] != float64(codeInvalidRequest) {
		t.Fatalf("missing jsonrpc: %v", m)
	}
	h.write(`{"jsonrpc":"2.0","id":"a","method":"no/such"}`)
	if m, _ := h.read(); m["id"] != "a" || m["error"].(map[string]any)["code"] != float64(codeMethodNotFound) {
		t.Fatalf("unknown method: %v", m)
	}
	h.write(`{"jsonrpc":"2.0","id":8,"method":"initialize","params":"nope"}`)
	if m, _ := h.read(); m["id"] != float64(8) || m["error"].(map[string]any)["code"] != float64(codeInvalidParams) {
		t.Fatalf("params of the wrong type: %v", m)
	}

	// A notification is never answered, not even with an error; blank lines
	// are skipped. The next answer on the stream belongs to the next request.
	h.write(`{"jsonrpc":"2.0","method":"no/such"}`)
	h.write(``)
	h.nextID = 100
	if _, dataCode, _ := h.callErr("session/state", nil); dataCode != errNotInitialized {
		t.Fatalf("data.code = %q, want %q", dataCode, errNotInitialized)
	}
}

func TestShutdownAnswerIsTheLastLine(t *testing.T) {
	h := newHarness(t, nil)
	h.initialize()
	h.notes = nil // startup notifications are not what this test is about
	// A late event while the conversation closes must not follow the answer.
	h.onClose = func() {
		h.facade.emit(t, 50, event.KindSessionClosed, event.SessionClosed{Reason: "shutdown"})
	}

	id := h.send("shutdown", nil)
	m := h.await(id)
	if m["error"] != nil || m["result"] == nil {
		t.Fatalf("shutdown answer = %v", m)
	}
	if err := h.waitServed(); err != nil {
		t.Fatalf("Serve returned %v", err)
	}
	if extra, ok := h.read(); ok {
		t.Fatalf("line after the shutdown answer: %v", extra)
	}
	if len(h.notes) != 0 {
		t.Fatalf("notifications between shutdown and its answer: %v", h.notes)
	}
	if got := h.closeCount(); got != 1 {
		t.Fatalf("runtime closed %d times, want 1", got)
	}
}

func TestEndOfInputClosesTheConversation(t *testing.T) {
	h := newHarness(t, nil)
	h.initialize()
	_ = h.in.Close()
	if err := h.waitServed(); err != nil {
		t.Fatalf("Serve returned %v", err)
	}
	if got := h.closeCount(); got != 1 {
		t.Fatalf("runtime closed %d times, want 1", got)
	}
}

func TestRequestDuringStartupIsRefused(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{})
	var h *harness
	h = newHarness(t, func(string, func(string)) (*Runtime, error) {
		close(entered)
		<-release
		return h.runtime(), nil
	})
	initID := h.send("initialize", map[string]any{"protocol_version": 1})
	<-entered
	if _, dataCode, _ := h.callErr("session/state", nil); dataCode != errNotInitialized {
		t.Fatalf("data.code = %q, want %q", dataCode, errNotInitialized)
	}
	close(release)
	if m := h.await(initID); m["error"] != nil {
		t.Fatalf("initialize failed: %v", m["error"])
	}
}

// A startup that outlives the wait: shutdown answers and the process can end.
// What the startup builds afterwards is closed and nothing more is written.
func TestShutdownGivesUpOnSlowStartup(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{})
	var h *harness
	h = newHarnessWaits(t, func(string, func(string)) (*Runtime, error) {
		close(entered)
		<-release
		return h.runtime(), nil
	}, 20*time.Millisecond, flushWait)

	h.send("initialize", map[string]any{"protocol_version": 1})
	<-entered
	if m := h.await(h.send("shutdown", nil)); m["error"] != nil {
		t.Fatalf("shutdown failed: %v", m["error"])
	}
	if err := h.waitServed(); err != nil {
		t.Fatalf("Serve returned %v", err)
	}
	if extra, ok := h.read(); ok {
		t.Fatalf("line after the shutdown answer: %v", extra)
	}

	close(release)
	deadline := time.Now().Add(testTimeout)
	for h.closeCount() != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("the late runtime was closed %d times, want 1", h.closeCount())
		}
		time.Sleep(time.Millisecond)
	}
	h.facade.mu.Lock()
	started := h.facade.pumpStarted
	h.facade.mu.Unlock()
	if started {
		t.Fatal("the event pump was started after shutdown")
	}
}

// blockedWriter is a client that never reads.
type blockedWriter struct{ release chan struct{} }

func (w blockedWriter) Write(p []byte) (int, error) {
	<-w.release
	return len(p), nil
}

// A client that closes its end of stdin and waits for the process without
// reading stdout: the conversation still closes and Serve still returns.
func TestShutdownWhenTheClientStopsReading(t *testing.T) {
	facade := &fakeFacade{}
	closed := make(chan struct{})
	out := blockedWriter{release: make(chan struct{})}
	defer close(out.release)
	inR, inW := io.Pipe()
	served := make(chan error, 1)
	go func() {
		served <- serve(inR, out, Options{Bootstrap: func(string, func(string)) (*Runtime, error) {
			return &Runtime{Facade: facade, Principal: core.EmbeddedPrincipal(), Close: func() { close(closed) }}, nil
		}}, bootstrapWait, 50*time.Millisecond)
	}()
	if _, err := io.WriteString(inW, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocol_version":1}}`+"\n"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(testTimeout)
	for {
		facade.mu.Lock()
		started := facade.pumpStarted
		facade.mu.Unlock()
		if started {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the event pump was not started")
		}
		time.Sleep(time.Millisecond)
	}

	// Fill the writer until the pump itself waits for room, as it would in
	// the middle of a streaming turn.
	sent := make(chan int, 1)
	go func() {
		n := 0
		for ; n < 2000; n++ {
			facade.emit(t, 0, event.KindMessageDelta, event.MessageDelta{})
			select {
			case <-sent:
			default:
			}
			sent <- n + 1
		}
	}()
	for n := 0; n < 250; {
		select {
		case n = <-sent:
		case <-time.After(testTimeout):
			t.Fatal("the pump did not deliver")
		}
	}

	_ = inW.Close()
	select {
	case <-closed:
	case <-time.After(testTimeout):
		t.Fatal("the conversation was not closed")
	}
	select {
	case err := <-served:
		if !errors.Is(err, errOutputStuck) {
			t.Fatalf("Serve returned %v, want %v", err, errOutputStuck)
		}
	case <-time.After(testTimeout):
		t.Fatal("Serve did not return")
	}
}

func TestShutdownDuringStartupClosesWhatStarted(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{})
	var h *harness
	h = newHarness(t, func(string, func(string)) (*Runtime, error) {
		close(entered)
		<-release
		return h.runtime(), nil
	})

	initID := h.send("initialize", map[string]any{"protocol_version": 1})
	<-entered
	shutdownID := h.send("shutdown", nil)
	close(release)

	if m := h.await(initID); m["error"] != nil {
		t.Fatalf("initialize failed: %v", m["error"])
	}
	if m := h.await(shutdownID); m["error"] != nil {
		t.Fatalf("shutdown failed: %v", m["error"])
	}
	if err := h.waitServed(); err != nil {
		t.Fatalf("Serve returned %v", err)
	}
	if got := h.closeCount(); got != 1 {
		t.Fatalf("runtime closed %d times, want 1", got)
	}
}

func TestServeWithoutBootstrap(t *testing.T) {
	if err := Serve(strings.NewReader(""), io.Discard, Options{}); err == nil {
		t.Fatal("Serve accepted options without a bootstrap function")
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestWriteErrorIsReturned(t *testing.T) {
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"session/state"}` + "\n")
	err := Serve(in, failingWriter{}, Options{Bootstrap: func(string, func(string)) (*Runtime, error) {
		return nil, errors.New("unused")
	}})
	if !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("Serve returned %v, want %v", err, io.ErrClosedPipe)
	}
}

func TestReadLine(t *testing.T) {
	// A reader buffer smaller than the lines, so a line spans several reads.
	r := bufio.NewReaderSize(strings.NewReader("short\n"+strings.Repeat("x", 100)+"\nlast"), 16)

	line, tooLong, err := readLine(r, 40)
	if string(line) != "short\n" || tooLong || err != nil {
		t.Fatalf("first line: %q tooLong=%v err=%v", line, tooLong, err)
	}
	line, tooLong, err = readLine(r, 40)
	if len(line) != 0 || !tooLong || err != nil {
		t.Fatalf("long line: %q tooLong=%v err=%v", line, tooLong, err)
	}
	// The long line was skipped to its end; the next one is read whole.
	line, tooLong, err = readLine(r, 40)
	if string(line) != "last" || tooLong || !errors.Is(err, io.EOF) {
		t.Fatalf("last line: %q tooLong=%v err=%v", line, tooLong, err)
	}
}

func TestEventPayloadIsTheEventLogEncoding(t *testing.T) {
	payload := event.ToolCallCompleted{}
	stored, err := event.MarshalPayload(event.KindToolCallCompleted, payload)
	if err != nil {
		t.Fatal(err)
	}
	got, err := buildEvent(event.Event{SessionID: fakeSession, Seq: 7, Kind: event.KindToolCallCompleted, Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	if string(got.Payload) != string(stored) {
		t.Fatalf("payload = %s, want the stored encoding %s", got.Payload, stored)
	}
	// An event without a time (raised by the pump itself) still gets one.
	if _, err := time.Parse(time.RFC3339Nano, got.Ts); err != nil || strings.HasPrefix(got.Ts, "0001") {
		t.Fatalf("ts = %q (%v)", got.Ts, err)
	}

	if _, err := buildEvent(event.Event{Kind: event.KindTurnStarted, Payload: event.TurnCompleted{}}); err == nil {
		t.Fatal("a payload of the wrong type was encoded")
	}
}
