package agent

import (
	"context"
	"encoding/json"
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
	fs := app.Exec.(*fakeExecutor)
	tc := proxy.ToolCall{Function: proxy.FunctionCall{Name: "read_with_reader", Arguments: `{"command":"echo test","question":"what?"}`}}
	out1 := app.handleReadWithReader(context.Background(), tc)
	if strings.Contains(out1, "reader per-turn call cap reached") {
		t.Fatalf("first call should succeed, got: %s", out1[:min(120, len(out1))])
	}
	if len(fs.shellCalls) != 1 {
		t.Errorf("after first call shellCalls = %d, want 1 (one call before cap): %v", len(fs.shellCalls), fs.shellCalls)
	}
	out2 := app.handleReadWithReader(context.Background(), tc)
	if !strings.Contains(out2, "reader per-turn call cap reached") {
		t.Errorf("second call should hit the cap, got: %s", out2[:min(120, len(out2))])
	}
	if *calls != 1 {
		t.Errorf("reader call count = %d, want 1 (cap blocks 2nd)", *calls)
	}
	// The capped call must not execute the shell command at all: still
	// exactly one shell call (the one before the cap, zero after).
	if len(fs.shellCalls) != 1 {
		t.Errorf("shellCalls = %d after capped call, want 1 (one call before cap, zero after): %v", len(fs.shellCalls), fs.shellCalls)
	}
}

// F17: the synthetic run_shell arguments must be built with json.Marshal
// so control chars and non-ASCII survive.
func TestReadWithReader_ShellArgsJSONMarshal(t *testing.T) {
	srv, _ := digestServer(t, "digest")
	app := readerTestApp(t, srv)
	fs := app.Exec.(*fakeExecutor)
	fs.shellResult = "command output"
	// Control characters \x00, \a and \v are not valid in a %q-quoted JSON
	// string (\x00 in particular is not a JSON escape), so building the
	// args with fmt.Sprintf("%q") would corrupt them. json.Marshal
	// escapes them as \u0000 / \u0007 / \u000b. \x00 is kept trailing:
	// IsReadOnlyShell's segment splitter uses \x00 as its internal
	// sentinel, and TrimSpace would strip a trailing \v, so a trailing
	// \x00 (non-space) shields the interior \v from both. \t is not
	// used: it is valid JSON whitespace and would not exercise escaping.
	cmd := "echo café\a\v\x00"
	argsBytes, err := json.Marshal(struct {
		Command  string `json:"command"`
		Question string `json:"question"`
	}{Command: cmd, Question: "what?"})
	if err != nil {
		t.Fatalf("json.Marshal read_with_reader args: %v", err)
	}
	tc := proxy.ToolCall{Function: proxy.FunctionCall{Name: "read_with_reader", Arguments: string(argsBytes)}}
	out := app.handleReadWithReader(context.Background(), tc)
	if strings.Contains(out, "could not parse") {
		t.Fatalf("JSON parse error for control-char command: %s", out)
	}
	// The command passed to the executor must match byte-for-byte.
	if len(fs.shellCalls) != 1 || fs.shellCalls[0] != cmd {
		t.Errorf("shellCalls = %q, want [%q] (byte-for-byte)", fs.shellCalls, cmd)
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
	// The notice may push the total past readerMaxDigestChars*2 (intended):
	// the cap applies to the reader text before the notice, not to the
	// notice itself, so the total length is not asserted against the cap.
	if !strings.Contains(digest, "truncated to") {
		t.Errorf("digest should contain %q truncation notice, tail: %q", "truncated to", digest[min(len(digest), 120):])
	}
	if !strings.Contains(digest, "runes]") {
		t.Errorf("digest should contain %q truncation notice, tail: %q", "runes]", digest[min(len(digest), 120):])
	}
	noticeIdx := strings.Index(digest, "\n[reader digest truncated to")
	if noticeIdx < 0 {
		t.Fatalf("digest missing truncation notice, tail: %q", digest[min(len(digest), 120):])
	}
	// Byte length of the reader text before the notice (the prefix) must
	// not exceed the cap.
	if noticeIdx > readerMaxDigestChars*2 {
		t.Errorf("reader text before truncation notice = %d bytes, want <= %d", noticeIdx, readerMaxDigestChars*2)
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
	_, _, cmd3 := HandleTUICommand("/model reader OFF", app)
	msgs3 := runCmd(cmd3)
	found = false
	for _, m := range msgs3 {
		if strings.Contains(fmt.Sprint(m), "reader: off") {
			found = true
		}
	}
	if !found {
		t.Errorf("/model reader OFF (uppercase OFF) should disable the reader, got: %v", msgs3)
	}
	if got := app.EffectiveReaderModel(); got != "" {
		t.Errorf("after /model reader OFF EffectiveReaderModel = %q, want empty (disabled)", got)
	}
	_, _, cmd4 := HandleTUICommand("/model writer OFF", app)
	msgs4 := runCmd(cmd4)
	found = false
	for _, m := range msgs4 {
		if strings.Contains(fmt.Sprint(m), "writer: off") {
			found = true
		}
	}
	if !found {
		t.Errorf("/model writer OFF (uppercase OFF) should disable the writer, got: %v", msgs4)
	}
	if got := app.EffectiveWriterModel(); got != "" {
		t.Errorf("after /model writer OFF EffectiveWriterModel = %q, want empty (disabled)", got)
	}
}

// F9: /model reader model extra-arg should reject extra arguments.
func TestModelCommand_ExtraArgsRejected(t *testing.T) {
	app := newTestApp("http://unused", newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
	before := app.SelectedModelLocked()
	checkRejected := func(line, forbidden string) {
		_, _, cmd := HandleTUICommand(line, app)
		msgs := runCmd(cmd)
		foundUsage := false
		for _, m := range msgs {
			s := fmt.Sprint(m)
			if forbidden != "" && strings.Contains(s, forbidden) {
				t.Errorf("%s: extra args should be rejected, got: %s", line, s)
			}
			if strings.Contains(s, "usage") || strings.Contains(s, "error") || strings.Contains(s, "expected") {
				foundUsage = true
			}
		}
		if !foundUsage {
			t.Errorf("%s: extra args should produce an error/usage message, got: %v", line, msgs)
		}
		if got := app.SelectedModelLocked(); got != before {
			t.Errorf("%s: model must not change on a rejected command, SelectedModelLocked() = %q, want %q (unchanged)", line, got, before)
		}
	}
	checkRejected("/model reader test-model extra-arg", "reader: set to test-model")
	checkRejected("/model writer test-model extra-arg", "writer: set to test-model")
	checkRejected("/model x y", "model: set to x")
}
