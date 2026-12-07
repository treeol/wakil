package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/treeol/wakil/internal/proxy"
)

// F16: the shell-command path in handleReadWithReader must check the
// per-turn reader call cap, like the file path does.
func TestReadWithReader_ShellCommandCapCheck(t *testing.T) {
	srv, calls := digestServer(t, "digest (lines 1-2)")
	app := readerTestApp(t, srv)
	app.Cfg.Roles.Reader.MaxCallsPerTurn = 1
	tc := proxy.ToolCall{Function: proxy.FunctionCall{Name: "read_with_reader", Arguments: `{"command":"echo test","question":"what?"}`}}
	out1 := app.handleReadWithReader(context.Background(), tc)
	if strings.Contains(out1, "reader per-turn call cap reached") {
		t.Fatalf("first call should succeed, got: %s", out1[:min(120, len(out1))])
	}
	out2 := app.handleReadWithReader(context.Background(), tc)
	if !strings.Contains(out2, "reader per-turn call cap reached") {
		t.Errorf("second call should hit the cap, got: %s", out2[:min(120, len(out2))])
	}
	if *calls != 1 {
		t.Errorf("reader call count = %d, want 1 (cap blocks 2nd)", *calls)
	}
}

// F17: the synthetic run_shell arguments must be built with json.Marshal
// so control chars and non-ASCII survive.
func TestReadWithReader_ShellArgsJSONMarshal(t *testing.T) {
	srv, _ := digestServer(t, "digest")
	app := readerTestApp(t, srv)
	fs := app.Exec.(*fakeExecutor)
	fs.shellResult = "command output"
	cmd := "echo café"
	args := fmt.Sprintf(`{"command":%q,"question":"what?"}`, cmd)
	tc := proxy.ToolCall{Function: proxy.FunctionCall{Name: "read_with_reader", Arguments: args}}
	out := app.handleReadWithReader(context.Background(), tc)
	if strings.Contains(out, "could not parse") {
		t.Fatalf("JSON parse error for non-ASCII command: %s", out)
	}
	if len(fs.shellCalls) == 0 || fs.shellCalls[0] != cmd {
		t.Errorf("shellCalls = %v, want [%s]", fs.shellCalls, cmd)
	}
}

// F18/F7: callReaderDigest must truncate on a rune boundary.
func TestCallReaderDigest_RuneSafeTruncation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		flusher.Flush()
		fmt.Fprintf(w, "data: %s\n\n", contentChunk(strings.Repeat("世界", 5000)))
		flusher.Flush()
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	t.Cleanup(srv.Close)
	app := readerTestApp(t, srv)
	digest, err := app.callReaderDigest(context.Background(), "test-reader-model", "raw text", "question")
	if err != nil {
		t.Fatalf("callReaderDigest failed: %v", err)
	}
	if !utf8.ValidString(digest) {
		t.Errorf("digest is not valid UTF-8 after truncation (len=%d)", len(digest))
	}
	if len(digest) > readerMaxDigestChars*2 {
		t.Errorf("digest len=%d exceeds cap %d", len(digest), readerMaxDigestChars*2)
	}
}

// F9: /model Reader (capital R) should work case-insensitively.
func TestModelCommand_CaseInsensitive(t *testing.T) {
	app := newTestApp("http://unused", newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
	_, _, cmd := HandleTUICommand("/model Reader test-reader-model", app)
	msgs := runCmd(cmd)
	found := false
	for _, m := range msgs {
		if strings.Contains(fmt.Sprint(m), "reader: set to test-reader-model") {
			found = true
		}
	}
	if !found {
		t.Errorf("/model Reader (capital R) should work, got: %v", msgs)
	}
	_, _, cmd2 := HandleTUICommand("/model WRITER test-writer-model", app)
	msgs2 := runCmd(cmd2)
	found = false
	for _, m := range msgs2 {
		if strings.Contains(fmt.Sprint(m), "writer: set to test-writer-model") {
			found = true
		}
	}
	if !found {
		t.Errorf("/model WRITER (uppercase) should work, got: %v", msgs2)
	}
}

// F9: /model reader model extra-arg should reject extra arguments.
func TestModelCommand_ExtraArgsRejected(t *testing.T) {
	app := newTestApp("http://unused", newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
	_, _, cmd := HandleTUICommand("/model reader test-model extra-arg", app)
	msgs := runCmd(cmd)
	for _, m := range msgs {
		s := fmt.Sprint(m)
		if strings.Contains(s, "reader: set to test-model") {
			t.Errorf("extra args should be rejected, got: %s", s)
		}
		if strings.Contains(s, "usage") || strings.Contains(s, "error") || strings.Contains(s, "expected") {
			return
		}
	}
	t.Errorf("extra args should produce an error/usage message, got: %v", msgs)
}
