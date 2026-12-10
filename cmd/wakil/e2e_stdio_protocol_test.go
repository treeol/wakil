package main

// End-to-end tests for "wakil stdio". They run serveStdio, the function the
// subcommand calls, over two pipes: the real config load, sandbox resolution,
// executor, conversation manager and session host, with the fake SSE backend
// of the TUI harness as the model.

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const stdioE2ETimeout = 30 * time.Second

// stdioE2E plays the client of one running serveStdio.
type stdioE2E struct {
	t       *testing.T
	workdir string
	in      *io.PipeWriter
	lines   chan map[string]any
	exit    chan int
	nextID  int
	// notes holds the notifications read so far that no test has taken yet.
	notes []map[string]any
	// durable holds the seq of every durable event, in arrival order.
	durable []float64
}

// startStdioE2E starts serveStdio in a fresh workdir and data root. With
// withConfig false no config file exists anywhere the process looks.
func startStdioE2E(t *testing.T, script [][]string, withConfig bool) *stdioE2E {
	t.Helper()
	root := t.TempDir()
	workdir := filepath.Join(root, "work")
	if err := os.MkdirAll(workdir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(workdir)
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg"))
	t.Setenv("WAKIL_SESSIONS_DIR", filepath.Join(root, "sessions"))
	for _, k := range e2eAmbientEnv {
		t.Setenv(k, "")
	}

	args := []string{"--sandbox", "direct", "--workdir", workdir}
	if withConfig {
		srv := newE2EFakeServer(t, script, nil)
		raw, err := json.Marshal(map[string]any{
			"endpoints": map[string]any{
				"test": map[string]any{"kind": "openai", "base_url": srv.srv.URL, "model": "ilm"},
			},
			"default_endpoint": "test",
		})
		if err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(root, "config.json")
		if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		args = append([]string{"--config", cfgPath}, args...)
	} else {
		// The default config path, pointed at a file that does not exist.
		t.Setenv("WAKIL_CONFIG", filepath.Join(root, "missing", "config.json"))
	}

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	c := &stdioE2E{
		t:       t,
		workdir: workdir,
		in:      inW,
		lines:   make(chan map[string]any, 256),
		exit:    make(chan int, 1),
	}
	go func() {
		code := serveStdio(inR, outW, io.Discard, args)
		_ = outW.Close()
		c.exit <- code
	}()
	go func() {
		defer close(c.lines)
		sc := bufio.NewScanner(outR)
		sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
		for sc.Scan() {
			var m map[string]any
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
				t.Errorf("stdout carries a line that is not one JSON object: %q", sc.Text())
				continue
			}
			c.lines <- m
		}
	}()
	// End of input shuts the server down if the test did not.
	t.Cleanup(func() {
		_ = inW.Close()
		select {
		case <-c.exit:
		case <-time.After(stdioE2ETimeout):
			t.Error("serveStdio did not return after end of input")
		}
	})
	return c
}

// read returns the next line. Every durable event is recorded on the way.
func (c *stdioE2E) read() (map[string]any, bool) {
	c.t.Helper()
	select {
	case m, ok := <-c.lines:
		if ok && m["method"] == "event" {
			if p, _ := m["params"].(map[string]any); p["class"] == "durable" {
				seq, _ := p["seq"].(float64)
				c.durable = append(c.durable, seq)
			}
		}
		return m, ok
	case <-time.After(stdioE2ETimeout):
		c.t.Fatal("timed out waiting for a line on stdout")
		return nil, false
	}
}

func (c *stdioE2E) send(method string, params any) int {
	c.t.Helper()
	c.nextID++
	req := map[string]any{"jsonrpc": "2.0", "id": c.nextID, "method": method}
	if params != nil {
		req["params"] = params
	}
	b, err := json.Marshal(req)
	if err != nil {
		c.t.Fatal(err)
	}
	if _, err := c.in.Write(append(b, '\n')); err != nil {
		c.t.Fatalf("write request: %v", err)
	}
	return c.nextID
}

// await reads until the response with the given id and keeps the
// notifications that arrive before it.
func (c *stdioE2E) await(id int) map[string]any {
	c.t.Helper()
	for {
		m, ok := c.read()
		if !ok {
			c.t.Fatalf("stdout closed while waiting for response %d", id)
		}
		if _, isResponse := m["id"]; !isResponse {
			c.notes = append(c.notes, m)
			continue
		}
		if got, _ := m["id"].(float64); int(got) != id {
			c.t.Fatalf("response for id %v while waiting for %d: %v", m["id"], id, m)
		}
		return m
	}
}

func (c *stdioE2E) call(method string, params any) map[string]any {
	c.t.Helper()
	m := c.await(c.send(method, params))
	if m["error"] != nil {
		c.t.Fatalf("%s failed: %v", method, m["error"])
	}
	result, ok := m["result"].(map[string]any)
	if !ok {
		c.t.Fatalf("%s: result is not an object: %v", method, m)
	}
	return result
}

// callErr sends a request that must fail and returns data.code and data.reason.
func (c *stdioE2E) callErr(method string, params any) (string, string) {
	c.t.Helper()
	m := c.await(c.send(method, params))
	e, ok := m["error"].(map[string]any)
	if !ok {
		c.t.Fatalf("%s: expected an error, got %v", method, m)
	}
	data, _ := e["data"].(map[string]any)
	code, _ := data["code"].(string)
	reason, _ := data["reason"].(string)
	return code, reason
}

// take returns the params of the next notification that match accepts, from
// the kept ones or from the stream.
func (c *stdioE2E) take(what string, match func(method string, params map[string]any) bool) map[string]any {
	c.t.Helper()
	checked := 0
	for {
		for i := checked; i < len(c.notes); i++ {
			method, _ := c.notes[i]["method"].(string)
			params, _ := c.notes[i]["params"].(map[string]any)
			if match(method, params) {
				c.notes = append(c.notes[:i], c.notes[i+1:]...)
				return params
			}
		}
		checked = len(c.notes)
		m, ok := c.read()
		if !ok {
			c.t.Fatalf("stdout closed while waiting for %s", what)
		}
		if _, isResponse := m["id"]; isResponse {
			c.t.Fatalf("response while waiting for %s: %v", what, m)
		}
		c.notes = append(c.notes, m)
	}
}

// event waits for the next event of the given kind and returns its payload.
func (c *stdioE2E) event(kind string) map[string]any {
	c.t.Helper()
	params := c.take("event "+kind, func(method string, params map[string]any) bool {
		return method == "event" && params["kind"] == kind
	})
	payload, _ := params["payload"].(map[string]any)
	return payload
}

func (c *stdioE2E) info() map[string]any {
	c.t.Helper()
	return c.take("info", func(method string, _ map[string]any) bool { return method == "info" })
}

// stdioE2ESpoken counts the transcript's messages without the system ones:
// Wakil puts its own instructions in front when the first turn starts.
func stdioE2ESpoken(state map[string]any) int {
	transcript, _ := state["transcript"].([]any)
	n := 0
	for _, raw := range transcript {
		if m, _ := raw.(map[string]any); m["role"] != "system" {
			n++
		}
	}
	return n
}

// TestE2EStdioTurnWithApproval drives one turn with a write_file call from
// initialize to shutdown: the approval arrives as an event, an answer it does
// not offer is refused, the allowed write lands in the workdir, the durable
// events are numbered without a gap from the state's last_seq, and the
// shutdown answer is the last line before the process function returns 0.
func TestE2EStdioTurnWithApproval(t *testing.T) {
	c := startStdioE2E(t, [][]string{
		e2eToolCallFrames("call_1", "write_file", `{"path":"answer.txt","content":"hello"}`),
		{e2eContentChunk("done")},
	}, true)

	if code, _ := c.callErr("session/state", nil); code != "not_initialized" {
		t.Fatalf("before initialize: data.code = %q, want not_initialized", code)
	}

	result := c.call("initialize", map[string]any{
		"protocol_version": 1,
		"client":           map[string]any{"name": "e2e", "version": "0"},
	})
	if server, _ := result["server"].(map[string]any); server["name"] != "wakil" {
		t.Fatalf("server = %v", result["server"])
	}
	state, _ := result["state"].(map[string]any)
	sessionID, _ := state["session_id"].(string)
	if sessionID == "" {
		t.Fatalf("state has no session_id: %v", state)
	}
	if _, ok := state["transcript"].([]any); !ok {
		t.Fatalf("a fresh session's transcript = %v, want a list", state["transcript"])
	}
	if n := stdioE2ESpoken(state); n != 0 {
		t.Fatalf("a fresh session's transcript has %d messages, want none", n)
	}
	head, _ := state["last_seq"].(float64)
	// The deferred startup (model and context probes) reports with info.
	c.info()

	turn := c.call("turn/submit", map[string]any{"text": "write the answer"})
	turnID, _ := turn["turn_id"].(string)
	if turnID == "" {
		t.Fatalf("turn/submit result = %v", turn)
	}
	if code, _ := c.callErr("turn/submit", map[string]any{"text": "and more"}); code != "turn_in_progress" {
		t.Fatalf("submit during the turn: data.code = %q, want turn_in_progress", code)
	}

	if user := c.event("user_message_committed"); user["Text"] != "write the answer" || user["TurnID"] != turnID {
		t.Fatalf("user_message_committed = %v", user)
	}
	request := c.event("approval_requested")
	approvalID, _ := request["ApprovalID"].(string)
	if request["ToolName"] != "write_file" || approvalID == "" {
		t.Fatalf("approval_requested = %v", request)
	}
	if request["ReadAction"] == false {
		code, _ := c.callErr("approval/respond", map[string]any{"approval_id": approvalID, "outcome": "allow_reads_once"})
		if code != "approval_outcome_not_offered" {
			t.Fatalf("allow_reads_once on a write: data.code = %q, want approval_outcome_not_offered", code)
		}
	}
	c.call("approval/respond", map[string]any{"approval_id": approvalID, "outcome": "allow_once"})
	if resolved := c.event("approval_resolved"); resolved["Outcome"] != "approved" {
		t.Fatalf("approval_resolved = %v", resolved)
	}
	if done := c.event("turn_completed"); done["Outcome"] != "complete" || done["TurnID"] != turnID {
		t.Fatalf("turn_completed = %v", done)
	}
	c.info()

	data, err := os.ReadFile(filepath.Join(c.workdir, "answer.txt"))
	if err != nil {
		t.Fatalf("answer.txt not written: %v", err)
	}
	if string(data) != "hello" {
		t.Fatalf("answer.txt = %q, want %q", data, "hello")
	}

	// Durable events continue the numbering the state reported, without a gap.
	if len(c.durable) == 0 {
		t.Fatal("no durable event was sent")
	}
	for i, seq := range c.durable {
		if want := head + float64(i+1); seq != want {
			t.Fatalf("durable event %d has seq %v, want %v (all: %v)", i, seq, want, c.durable)
		}
	}

	after := c.call("session/state", nil)
	if after["session_id"] != sessionID {
		t.Fatalf("session_id changed: %v", after["session_id"])
	}
	if n := stdioE2ESpoken(after); n < 4 {
		t.Fatalf("transcript after the turn has %d messages, want user, tool call, tool result and answer", n)
	}
	// The state is never behind an event the client has already received.
	if last, _ := after["last_seq"].(float64); last < c.durable[len(c.durable)-1] {
		t.Fatalf("last_seq = %v, behind the last durable event %v", last, c.durable[len(c.durable)-1])
	}

	if m := c.await(c.send("shutdown", nil)); m["error"] != nil {
		t.Fatalf("shutdown failed: %v", m["error"])
	}
	select {
	case code := <-c.exit:
		c.exit <- code // for the cleanup
		if code != ExitOK {
			t.Fatalf("exit code = %d, want %d", code, ExitOK)
		}
	case <-time.After(stdioE2ETimeout):
		t.Fatal("serveStdio did not return after shutdown")
	}
	if extra, ok := c.read(); ok {
		t.Fatalf("line after the shutdown answer: %v", extra)
	}
}

// TestE2EStdioNoConfig checks that a missing config is an answer to
// initialize the client can show, not a dead process.
func TestE2EStdioNoConfig(t *testing.T) {
	c := startStdioE2E(t, nil, false)
	code, reason := c.callErr("initialize", map[string]any{"protocol_version": 1})
	if code != "startup_failed" || reason != "no_config" {
		t.Fatalf("data.code = %q, data.reason = %q, want startup_failed / no_config", code, reason)
	}
	// The process is still there and says so.
	if code, _ := c.callErr("session/state", nil); code != "not_initialized" {
		t.Fatalf("after the failure: data.code = %q, want not_initialized", code)
	}
}
