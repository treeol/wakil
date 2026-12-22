package agent

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/exec"
	"github.com/treeol/wakil/internal/proxy"
	wtools "github.com/treeol/wakil/internal/tools"
)

func newTestClient(url string) *proxy.Client {
	return &proxy.Client{BaseURL: url, Model: "ilm", ChatID: "test", HTTP: http.DefaultClient}
}

type fakeExecutor struct {
	shellCalls  []string
	shellResult string // when non-empty, returned by RunShell instead of "ran: " + cmd
	shellErr    error  // when non-nil, returned by RunShell as the error
	writeCalls  map[string]string
	files       map[string]string
	dirs        map[string]bool

	// mu guards all mutable fakeExecutor state (call counters and maps) —
	// parallel-subagent tests execute tools concurrently on the same fake,
	// so unsynchronized access is a data race (caught by -race in
	// TestParallelBlockExhaustionSurfaced).
	mu sync.Mutex

	// sandboxTools, when non-empty, is returned by SandboxTools() instead of "".
	sandboxTools string

	// confineErrFn, when set, lets tests simulate ConfinePath rejections (e.g.
	// the real "outside workspace" error DockerExecutor/DirectExecutor return)
	// without needing a real sandboxed executor. Return "" error to allow.
	confineErrFn func(path string) error

	// readCalls counts ReadFile invocations — used by mashura tests to assert
	// that unavailable panel selections perform zero source reads.
	readCalls int
}

func newFakeExecutor() *fakeExecutor {
	return &fakeExecutor{writeCalls: map[string]string{}, files: map[string]string{}, dirs: map[string]bool{}}
}
func (f *fakeExecutor) RunShell(_ context.Context, c string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.shellCalls = append(f.shellCalls, c)
	if f.shellResult != "" {
		return f.shellResult, f.shellErr
	}
	return "ran: " + c, f.shellErr
}
func (f *fakeExecutor) StatFile(_ context.Context, p string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if v, ok := f.files[p]; ok {
		return int64(len(v)), nil
	}
	return 0, fmt.Errorf("no such file: %s", p)
}

func (f *fakeExecutor) ReadFile(_ context.Context, p string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readCalls++
	if f.dirs[p] {
		return "", fmt.Errorf("read %s: is a directory", p)
	}
	if v, ok := f.files[p]; ok {
		return v, nil
	}
	return "", fmt.Errorf("%w: %s", exec.ErrFileNotFound, p)
}
func (f *fakeExecutor) ListDir(_ context.Context, p string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// Only succeed for "." (list all) or explicitly registered dirs.
	if p != "." && !f.dirs[p] {
		return "", fmt.Errorf("%w: %s", exec.ErrFileNotFound, p)
	}
	var names []string
	// When listing ".", also include registered directories (with trailing /).
	if p == "." {
		for k := range f.dirs {
			if k != "." && !strings.Contains(k, "/") {
				names = append(names, k+"/")
			}
		}
	}
	// Include registered subdirectories of the requested path.
	if p != "." {
		prefix := p + "/"
		for k := range f.dirs {
			if strings.HasPrefix(k, prefix) {
				rest := strings.TrimPrefix(k, prefix)
				if !strings.Contains(rest, "/") {
					names = append(names, rest+"/")
				}
			}
		}
	}
	// Include files directly in the requested directory (not in subdirs).
	for k := range f.files {
		if p == "." {
			if !strings.Contains(k, "/") {
				names = append(names, k)
			}
		} else {
			prefix := p + "/"
			if strings.HasPrefix(k, prefix) {
				rest := strings.TrimPrefix(k, prefix)
				if !strings.Contains(rest, "/") {
					names = append(names, rest)
				}
			}
		}
	}
	sort.Strings(names)
	return strings.Join(names, "\n"), nil
}
func (f *fakeExecutor) WriteFile(_ context.Context, p, c string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writeCalls[p] = c
	f.files[p] = c
	return fmt.Sprintf("wrote %d bytes to %s", len(c), p), nil
}
func (f *fakeExecutor) WriteFileBytes(_ context.Context, p string, c []byte) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writeCalls[p] = string(c)
	f.files[p] = string(c)
	return fmt.Sprintf("wrote %d bytes to %s", len(c), p), nil
}
func (f *fakeExecutor) Cwd() string           { return "/work" }
func (f *fakeExecutor) WorkspaceRoot() string { return "/work" }
func (f *fakeExecutor) Describe() string      { return "fake" }
func (f *fakeExecutor) Close() error          { return nil }
func (f *fakeExecutor) SandboxTools() string  { return f.sandboxTools }
func (f *fakeExecutor) Generation() int       { return 1 }
func (f *fakeExecutor) KVRSocketPath() string { return "" }
func (f *fakeExecutor) KVRAvailable() bool    { return false }
func (f *fakeExecutor) ContainerName() string { return "" }
func (f *fakeExecutor) ConfinePath(_ context.Context, path string) (string, error) {
	f.mu.Lock()
	confineErrFn := f.confineErrFn
	f.mu.Unlock()
	if confineErrFn != nil {
		if err := confineErrFn(path); err != nil {
			return "", err
		}
	}
	return path, nil
}
func (f *fakeExecutor) DeletePath(_ context.Context, path string) error   { return nil }
func (f *fakeExecutor) MovePath(_ context.Context, src, dst string) error { return nil }
func (f *fakeExecutor) StartBackground(_ context.Context, command, logPath string) (int, int, error) {
	return 1234, 1234, nil
}
func (f *fakeExecutor) KillPgid(_ context.Context, pgid, sig int) error      { return nil }
func (f *fakeExecutor) IsProcessAlive(_ context.Context, pid int) bool       { return false }
func (f *fakeExecutor) IsProcessGroupAlive(_ context.Context, pgid int) bool { return false }
func (f *fakeExecutor) ReadFileTail(_ context.Context, path string, maxBytes int64) (string, error) {
	// Serve the same content as ReadFile (H4: the done-path reads logs via
	// ReadFileTail), tail-clamped like the real executors.
	full, err := f.ReadFile(context.Background(), path)
	if err != nil {
		return "", err
	}
	if int64(len(full)) > maxBytes {
		full = full[int64(len(full))-maxBytes:]
	}
	return full, nil
}
func (f *fakeExecutor) ReadFileBounded(_ context.Context, p string, maxBytes int64) (string, bool, error) {
	// Same semantics as ReadFile but bounded to maxBytes bytes, mirroring the
	// real executors (H4).
	full, err := f.ReadFile(context.Background(), p)
	if err != nil {
		return "", false, err
	}
	if int64(len(full)) <= maxBytes {
		return full, false, nil
	}
	return full[:maxBytes], true, nil
}
func (f *fakeExecutor) StartInteractive(_ context.Context, command string) (io.WriteCloser, io.ReadCloser, io.ReadCloser, int, error) {
	return nil, nil, nil, 0, fmt.Errorf("not implemented in fake executor")
}
func (f *fakeExecutor) HostPathToURI(hostPath string) (string, error) {
	return "file://" + hostPath, nil
}
func (f *fakeExecutor) URIToHostPath(uri string) (string, error) {
	return strings.TrimPrefix(uri, "file://"), nil
}

func newTestApp(url string, executor exec.Executor, confirm Confirmer) *App {
	cfg := config.DefaultConfig()
	cfg.ShellTimeoutSec = 0 // tests expect blocking RunShell (no auto-background)
	return &App{
		Cfg:     cfg,
		Client:  newTestClient(url),
		Exec:    executor,
		Tools:   wtools.DefaultTools("/work"),
		Out:     io.Discard,
		Confirm: confirm,
	}
}

func sseServer(t *testing.T, framesPerCall ...[]string) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	call := 0
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/v1/chat/completions") {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		frames := framesPerCall[0]
		if call < len(framesPerCall) {
			frames = framesPerCall[call]
		}
		call++
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Errorf("sseServer: ResponseWriter does not implement http.Flusher — cannot deliver frames incrementally")
			return
		}
		// Flush after every frame so the client parses the stream
		// incrementally, as it would against a real backend. Without this the
		// response body is buffered and arrives as a single chunk, silently
		// defeating split-frame/incremental-delivery test scenarios.
		flusher.Flush() // deliver headers before the first frame
		for _, f := range frames {
			fmt.Fprintf(w, "data: %s\n\n", f)
			flusher.Flush()
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
}

func contentChunk(s string) string {
	return fmt.Sprintf(`{"choices":[{"delta":{"content":%q},"finish_reason":null}]}`, s)
}

func toolCallFrames(id, name string, argParts ...string) []string {
	frames := []string{
		fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":%q,"type":"function","function":{"name":%q,"arguments":""}}]},"finish_reason":null}]}`, id, name),
	}
	for _, p := range argParts {
		frames = append(frames, fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":%q}}]},"finish_reason":null}]}`, p))
	}
	return append(frames, `{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
}

// TestPruneMidRequest: a single long request with many large tool rounds
// crosses context_prune_at mid-request; pruning happens before the next
// model call (inside the tool loop), not only at finalizeTurn. The in-loop
// pruneCheck — exactly the call streamTurn makes before each
// requestMessages() — prunes the oldest droppables, and the following request
// body (requestMessages) carries the stubs. (A full SSE Send path cannot
// deliver content+tool_calls in one response through sseServer, so the
// rated rounds are constructed through the same appendConv path the live
// loop uses.)
func TestPruneMidRequest(t *testing.T) {
	tmp := t.TempDir()
	os.Setenv("XDG_DATA_HOME", tmp)
	t.Cleanup(func() { os.Unsetenv("XDG_DATA_HOME") })

	big := strings.Repeat("y", 4000)
	app := newTestApp("http://unused", newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
	_ = app.SetContextMode("standard")
	app.Cfg.ContextPrune = "on"
	app.Cfg.ContextPruneAt = 0.70
	app.Cfg.ContextPruneTarget = 0.55
	app.Cfg.ContextPruneProtect = 3
	app.Cfg.HardMaxBytes = 10000
	app.Cfg.CompactAt = 7000
	app.Cfg.KeepBytes = 5000
	app.Cfg.MaxChars = 0
	app.Cfg.CompactAtFrac = 0
	app.Cfg.KeepBytesFrac = 0
	app.Cfg.HardMaxFrac = 0
	app.curTurn = 1
	// Six droppable rounds, each rated by an assistant text append — the
	// same appendConv path the live tool loop uses.
	for i := 1; i <= 6; i++ {
		id := fmt.Sprint(i)
		app.appendConv(tcMsg("c"+id, "read_file", `{"path":"x"}`))
		app.appendConv(trMsg("c"+id, "read_file", big))
		app.appendConv(proxy.Message{Role: "assistant", Content: StrPtr("[[drop]]")})
	}
	if got := ratingOf(app, 1); got != RatingDrop {
		t.Fatalf("ratingOf(r1) = %q, want drop", got)
	}
	// Mirror the in-loop trigger: pruneCheck runs before each
	// requestMessages() in streamTurn.
	app.pruneCheck()
	proj := app.contextProjection()
	pruned := 0
	for _, m := range proj {
		if strings.Contains(DerefStr(m.Content), "pruned") {
			pruned++
		}
	}
	if pruned == 0 {
		t.Fatal("seeded drop rounds were not pruned in-loop")
	}
	// The following request body carries the stubs (pairing intact).
	req := app.requestMessages()
	assertPairing(t, req)
	assertNoOrphanedToolCalls(t, req)
	// Protected recent rounds (last 3) must never be pruned.
	for _, m := range app.contextProjection() {
		if m.ToolCallID == "c4" || m.ToolCallID == "c5" || m.ToolCallID == "c6" {
			if strings.Contains(DerefStr(m.Content), "pruned") {
				t.Errorf("protected round %s was pruned", m.ToolCallID)
			}
		}
	}
}
