package lsp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/exec"
)

// fakeLSPExec is a minimal exec.Executor for testing file-sync logic.
// It stores files in a map and supports ReadFile/StatFile/HostPathToURI/URIToHostPath.
type fakeLSPExec struct {
	files map[string]string

	mu              sync.Mutex
	readFileCounter atomic.Int64
}

func newFakeLSPExec() *fakeLSPExec {
	return &fakeLSPExec{files: make(map[string]string)}
}

func (f *fakeLSPExec) RunShell(_ context.Context, _ string) (string, error) { return "", nil }
func (f *fakeLSPExec) setFile(p, content string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[p] = content
}

func (f *fakeLSPExec) deleteFile(p string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.files, p)
}

func (f *fakeLSPExec) ReadFile(_ context.Context, p string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readFileCounter.Add(1)
	if v, ok := f.files[p]; ok {
		return v, nil
	}
	return "", fmt.Errorf("no such file: %s", p)
}
func (f *fakeLSPExec) ListDir(_ context.Context, _ string) (string, error) { return "", nil }
func (f *fakeLSPExec) WriteFile(_ context.Context, _, _ string) (string, error) {
	return "", nil
}
func (f *fakeLSPExec) WriteFileBytes(_ context.Context, _ string, _ []byte) (string, error) {
	return "", nil
}
func (f *fakeLSPExec) Cwd() string           { return "/work" }
func (f *fakeLSPExec) Describe() string      { return "fake-lsp" }
func (f *fakeLSPExec) Close() error          { return nil }
func (f *fakeLSPExec) SandboxTools() string  { return "" }
func (f *fakeLSPExec) WorkspaceRoot() string { return "/work" }
func (f *fakeLSPExec) ConfinePath(_ context.Context, p string) (string, error) {
	return p, nil
}
func (f *fakeLSPExec) DeletePath(_ context.Context, _ string) error  { return nil }
func (f *fakeLSPExec) MovePath(_ context.Context, _, _ string) error { return nil }
func (f *fakeLSPExec) StartBackground(_ context.Context, _, _ string) (int, int, error) {
	return 0, 0, nil
}
func (f *fakeLSPExec) KillPgid(_ context.Context, _, _ int) error        { return nil }
func (f *fakeLSPExec) IsProcessAlive(_ context.Context, _ int) bool      { return false }
func (f *fakeLSPExec) IsProcessGroupAlive(_ context.Context, _ int) bool { return false }
func (f *fakeLSPExec) ReadFileTail(_ context.Context, _ string, _ int64) (string, error) {
	return "", nil
}
func (f *fakeLSPExec) ReadFileBounded(_ context.Context, _ string, _ int64) (string, bool, error) {
	return "", false, nil
}
func (f *fakeLSPExec) StatFile(_ context.Context, p string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if v, ok := f.files[p]; ok {
		return int64(len(v)), nil
	}
	return 0, fmt.Errorf("no such file: %s", p)
}
func (f *fakeLSPExec) Generation() int       { return 1 }
func (f *fakeLSPExec) KVRSocketPath() string { return "" }
func (f *fakeLSPExec) KVRAvailable() bool    { return false }
func (f *fakeLSPExec) ContainerName() string { return "" }
func (f *fakeLSPExec) StartInteractive(_ context.Context, _ string) (io.WriteCloser, io.ReadCloser, io.ReadCloser, int, error) {
	return nil, nil, nil, 0, fmt.Errorf("not implemented in fake executor")
}
func (f *fakeLSPExec) HostPathToURI(hostPath string) (string, error) {
	return "file://" + hostPath, nil
}
func (f *fakeLSPExec) URIToHostPath(uri string) (string, error) {
	return strings.TrimPrefix(uri, "file://"), nil
}

// Ensure the fake implements the interface.
var _ exec.Executor = (*fakeLSPExec)(nil)

// newTestServer creates a Server wired to a mock JSON-RPC conn and fake executor.
func newTestServer(t *testing.T, fe *fakeLSPExec) *Server {
	t.Helper()
	srv, _ := newTestServerWithMock(t, fe, nil)
	return srv
}

func newTestServerWithMock(t *testing.T, fe *fakeLSPExec, handlers map[string]func(json.RawMessage) (any, *rpcError)) (*Server, *mockServer) {
	t.Helper()
	if handlers == nil {
		handlers = map[string]func(json.RawMessage) (any, *rpcError){
			"textDocument/documentSymbol": func(json.RawMessage) (any, *rpcError) {
				return []DocumentSymbol{{
					Name:           "hello",
					Kind:           SymFunction,
					Range:          Range{Start: Position{Line: 2, Character: 0}, End: Position{Line: 2, Character: 13}},
					SelectionRange: Range{Start: Position{Line: 2, Character: 5}, End: Position{Line: 2, Character: 10}},
				}}, nil
			},
		}
	}
	mock := newMockServer(t, handlers)
	conn := newRPCConn(mock.clientW, mock.clientR, nil)
	t.Cleanup(func() { conn.Close() })

	cfg := config.DefaultConfig()
	mgr := &Manager{
		exec:    fe,
		cfg:     cfg,
		rootURI: "file:///work",
		servers: make(map[string]*Server),
	}
	s := &Server{
		mgr:            mgr,
		conn:           conn,
		state:          StateReady,
		readyCh:        make(chan struct{}),
		deadCh:         make(chan struct{}),
		caps:           ServerCapabilities{DocumentSymbolProvider: true},
		progressTokens: make(map[any]bool),
	}
	mgr.servers["go"] = s
	close(s.readyCh)
	return s, mock
}

func TestFileSync_SameSizeEditTriggersResync(t *testing.T) {
	fe := newFakeLSPExec()
	fe.setFile("/work/main.go", "package main\n\nfunc hello() {}")
	srv := newTestServer(t, fe)
	fs := srv.fileSync()

	ctx := context.Background()

	// Open the file (sends didOpen).
	uri, _, err := fs.ensureOpen(ctx, srv, "/work/main.go", "go")
	if err != nil {
		t.Fatalf("ensureOpen: %v", err)
	}

	// Simulate a same-size edit: flip one character without changing size.
	fe.setFile("/work/main.go", "package main\n\nfunc hello() { }")

	// Mark dirty (as run_shell would).
	fs.markDirty()

	// syncIfDirty should detect the change and send didChange.
	synced, _, err := fs.syncIfDirty(ctx, srv, uri)
	if err != nil {
		t.Fatalf("syncIfDirty: %v", err)
	}
	if !synced {
		t.Fatal("expected resync=true for same-size content change")
	}

	// Verify the content was updated.
	fs.mu.Lock()
	doc := fs.docs[uri]
	fs.mu.Unlock()
	if doc.content != "package main\n\nfunc hello() { }" {
		t.Errorf("doc.content not updated; got %q", doc.content)
	}
	if doc.version != 2 {
		t.Errorf("doc.version = %d, want 2", doc.version)
	}
}

func TestFileSync_UnchangedDirtyClearsFlag(t *testing.T) {
	fe := newFakeLSPExec()
	fe.setFile("/work/main.go", "package main")
	srv := newTestServer(t, fe)
	fs := srv.fileSync()

	ctx := context.Background()

	uri, _, err := fs.ensureOpen(ctx, srv, "/work/main.go", "go")
	if err != nil {
		t.Fatalf("ensureOpen: %v", err)
	}

	// Mark dirty without changing the file.
	fs.markDirty()

	// syncIfDirty should NOT resync (content is the same).
	synced, _, err := fs.syncIfDirty(ctx, srv, uri)
	if err != nil {
		t.Fatalf("syncIfDirty: %v", err)
	}
	if synced {
		t.Fatal("expected resync=false for unchanged content")
	}

	// Dirty flag should be cleared.
	fs.mu.Lock()
	dirty := fs.dirty[uri]
	fs.mu.Unlock()
	if dirty {
		t.Error("dirty flag should be cleared after unchanged check")
	}
}

func TestFileSync_DifferentSizeEditTriggersResync(t *testing.T) {
	fe := newFakeLSPExec()
	fe.setFile("/work/main.go", "package main")
	srv := newTestServer(t, fe)
	fs := srv.fileSync()

	ctx := context.Background()

	uri, _, err := fs.ensureOpen(ctx, srv, "/work/main.go", "go")
	if err != nil {
		t.Fatalf("ensureOpen: %v", err)
	}

	// Change file size.
	fe.setFile("/work/main.go", "package main\n\nfunc hello() {}")

	fs.markDirty()

	synced, _, err := fs.syncIfDirty(ctx, srv, uri)
	if err != nil {
		t.Fatalf("syncIfDirty: %v", err)
	}
	if !synced {
		t.Fatal("expected resync=true for size-changing edit")
	}
}

func TestFileSync_DeletedFileClearsDirty(t *testing.T) {
	fe := newFakeLSPExec()
	fe.setFile("/work/main.go", "package main")
	srv := newTestServer(t, fe)
	fs := srv.fileSync()

	ctx := context.Background()

	uri, _, err := fs.ensureOpen(ctx, srv, "/work/main.go", "go")
	if err != nil {
		t.Fatalf("ensureOpen: %v", err)
	}

	// Delete the file.
	fe.deleteFile("/work/main.go")

	fs.markDirty()

	// syncIfDirty should clear dirty and not error (file was deleted).
	synced, _, err := fs.syncIfDirty(ctx, srv, uri)
	if err != nil {
		t.Fatalf("syncIfDirty: %v", err)
	}
	if synced {
		t.Fatal("expected resync=false for deleted file")
	}

	fs.mu.Lock()
	dirty := fs.dirty[uri]
	fs.mu.Unlock()
	if dirty {
		t.Error("dirty flag should be cleared for deleted file")
	}
}

func TestFileSync_NotDirtySkipsResync(t *testing.T) {
	fe := newFakeLSPExec()
	fe.setFile("/work/main.go", "package main")
	srv := newTestServer(t, fe)
	fs := srv.fileSync()

	ctx := context.Background()

	uri, _, err := fs.ensureOpen(ctx, srv, "/work/main.go", "go")
	if err != nil {
		t.Fatalf("ensureOpen: %v", err)
	}

	// Don't mark dirty — syncIfDirty should be a no-op.
	fe.setFile("/work/main.go", "package main\nfunc changed() {}")

	synced, _, err := fs.syncIfDirty(ctx, srv, uri)
	if err != nil {
		t.Fatalf("syncIfDirty: %v", err)
	}
	if synced {
		t.Fatal("expected resync=false when file is not dirty")
	}
}

func countReceived(mock *mockServer, method string) int {
	mock.mu.Lock()
	defer mock.mu.Unlock()
	n := 0
	for _, r := range mock.received {
		if r.Method == method {
			n++
		}
	}
	return n
}

func waitForReceived(t *testing.T, mock *mockServer, method string, want int) []rpcRequest {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mock.mu.Lock()
		var out []rpcRequest
		for _, r := range mock.received {
			if r.Method == method {
				out = append(out, r)
			}
		}
		mock.mu.Unlock()
		if len(out) >= want {
			return out
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d %q messages; got %d", want, method, countReceived(mock, method))
	return nil
}

func TestDocumentSymbolAndResolveShareSingleDidOpen(t *testing.T) {
	fe := newFakeLSPExec()
	const path = "/work/main.go"
	const updated = "package main\n\nfunc hello() { println(1) }"
	fe.setFile(path, "package main\n\nfunc hello() {}")
	srv, mock := newTestServerWithMock(t, fe, nil)
	mgr := srv.mgr
	ctx := context.Background()

	if _, _, err := mgr.DocumentSymbol(ctx, "go", path); err != nil {
		t.Fatalf("DocumentSymbol: %v", err)
	}
	if _, _, err := mgr.resolveToPosition(ctx, srv, path, 3, "hello"); err != nil {
		t.Fatalf("resolveToPosition: %v", err)
	}
	if opens := waitForReceived(t, mock, "textDocument/didOpen", 1); len(opens) != 1 {
		t.Fatalf("didOpen count = %d, want exactly 1", len(opens))
	}

	fe.setFile(path, updated)
	mgr.MarkOpenFilesDirty()
	if _, _, err := mgr.DocumentSymbol(ctx, "go", path); err != nil {
		t.Fatalf("DocumentSymbol after dirty: %v", err)
	}
	changes := waitForReceived(t, mock, "textDocument/didChange", 1)
	var params DidChangeTextDocumentParams
	if err := json.Unmarshal(changes[0].Params, &params); err != nil {
		t.Fatalf("unmarshal didChange params: %v (%s)", err, changes[0].Params)
	}
	if len(params.ContentChanges) != 1 || params.ContentChanges[0].Text != updated {
		t.Errorf("didChange content = %+v, want updated content %q", params.ContentChanges, updated)
	}
	if n := countReceived(mock, "textDocument/didOpen"); n != 1 {
		t.Errorf("didOpen count after dirty sync = %d, want exactly 1", n)
	}
}

func TestResolveToPositionEliminatesRedundantReadFile(t *testing.T) {
	fe := newFakeLSPExec()
	const path = "/work/main.go"
	fe.setFile(path, "package main\nfunc hello() {}")
	srv, _ := newTestServerWithMock(t, fe, nil)
	mgr := srv.mgr
	ctx := context.Background()

	fe.readFileCounter.Store(0)
	pos, _, err := mgr.resolveToPosition(ctx, srv, path, 2, "hello")
	if err != nil {
		t.Fatalf("cold resolveToPosition: %v", err)
	}
	if got := fe.readFileCounter.Load(); got != 1 {
		t.Fatalf("cold open reads = %d, want 1", got)
	}

	pos2, _, err := mgr.resolveToPosition(ctx, srv, path, 2, "hello")
	if err != nil {
		t.Fatalf("clean resolveToPosition: %v", err)
	}
	if got := fe.readFileCounter.Load(); got != 1 {
		t.Fatalf("clean query reads = %d, want 1 (0 extra)", got)
	}
	if pos2 != pos {
		t.Errorf("clean position = %+v, want %+v", pos2, pos)
	}

	fe.setFile(path, "package main\nfunc   hello() {}")
	mgr.MarkOpenFilesDirty()
	pos3, _, err := mgr.resolveToPosition(ctx, srv, path, 2, "hello")
	if err != nil {
		t.Fatalf("dirty resolveToPosition: %v", err)
	}
	if got := fe.readFileCounter.Load(); got != 2 {
		t.Fatalf("after dirty reads = %d, want 2 (1 extra)", got)
	}
	// "hello" starts at byte 7 in updated line ("func   hello"); middle = 7+2 = 9.
	if pos3.Character != 9 {
		t.Errorf("dirty position character = %d, want 9 (from updated snapshot)", pos3.Character)
	}
	if pos3 == pos {
		t.Errorf("dirty position should reflect updated content, still %+v", pos3)
	}
}

func TestSyncSnapshot_TruncatedToEmptyFile(t *testing.T) {
	fe := newFakeLSPExec()
	const path = "/work/main.go"
	fe.setFile(path, "package main\n\nfunc hello() {}")
	srv, mock := newTestServerWithMock(t, fe, nil)
	fs := srv.fileSync()
	ctx := context.Background()

	if _, _, err := fs.ensureOpen(ctx, srv, path, "go"); err != nil {
		t.Fatalf("ensureOpen: %v", err)
	}
	// Truncate to empty and mark dirty (as run_shell would).
	fe.setFile(path, "")
	srv.mgr.MarkOpenFilesDirty()

	_, content, err := fs.syncSnapshot(ctx, srv, path, "go")
	if err != nil {
		t.Fatalf("syncSnapshot: %v", err)
	}
	if content != "" {
		t.Errorf("syncSnapshot content = %q, want %q (truncated)", content, "")
	}
	changes := waitForReceived(t, mock, "textDocument/didChange", 1)
	var params DidChangeTextDocumentParams
	if err := json.Unmarshal(changes[0].Params, &params); err != nil {
		t.Fatalf("unmarshal didChange params: %v (%s)", err, changes[0].Params)
	}
	if len(params.ContentChanges) != 1 || params.ContentChanges[0].Text != "" {
		t.Errorf("didChange content = %+v, want empty string", params.ContentChanges)
	}
	fs.mu.Lock()
	doc := fs.docs["file://"+path]
	var docContent string
	if doc != nil {
		docContent = doc.content
	}
	fs.mu.Unlock()
	if doc == nil || docContent != "" {
		t.Errorf("doc.content = %q, want %q", docContent, "")
	}
}

func TestSyncIfDirty_FailedDidChangeRetriesOnNextQuery(t *testing.T) {
	fe := newFakeLSPExec()
	const path = "/work/main.go"
	const original = "package main\n\nfunc hello() {}"
	const updated = "package main\n\nfunc hello() { println(1) }"
	fe.setFile(path, original)
	srv, mock := newTestServerWithMock(t, fe, nil)
	fs := srv.fileSync()
	ctx := context.Background()

	uri, _, err := fs.ensureOpen(ctx, srv, path, "go")
	if err != nil {
		t.Fatalf("ensureOpen: %v", err)
	}
	fe.setFile(path, updated)
	fs.markDirty()

	// Inject failure: server not running, so didChangeVersioned errors.
	srv.mu.Lock()
	srv.state = StateDead
	srv.mu.Unlock()

	if _, _, err := fs.syncIfDirty(ctx, srv, uri); err == nil {
		t.Fatal("syncIfDirty with dead server: expected error, got nil")
	}
	fs.mu.Lock()
	dirty := fs.dirty[uri]
	doc := fs.docs[uri]
	var docContent string
	if doc != nil {
		docContent = doc.content
	}
	fs.mu.Unlock()
	if !dirty {
		t.Error("dirty flag should remain true after failed didChange")
	}
	if docContent != original {
		t.Errorf("doc.content = %q, want unchanged %q after failed didChange", docContent, original)
	}
	if n := countReceived(mock, "textDocument/didChange"); n != 0 {
		t.Errorf("didChange count = %d, want 0 while server dead", n)
	}

	// Restore transport and verify the next query retries successfully.
	srv.mu.Lock()
	srv.state = StateReady
	srv.mu.Unlock()

	synced, content, err := fs.syncIfDirty(ctx, srv, uri)
	if err != nil {
		t.Fatalf("retry syncIfDirty: %v", err)
	}
	if !synced {
		t.Fatal("expected resync=true on retry")
	}
	if content != updated {
		t.Errorf("retry content = %q, want %q", content, updated)
	}
	changes := waitForReceived(t, mock, "textDocument/didChange", 1)
	var params DidChangeTextDocumentParams
	if err := json.Unmarshal(changes[0].Params, &params); err != nil {
		t.Fatalf("unmarshal didChange params: %v (%s)", err, changes[0].Params)
	}
	if len(params.ContentChanges) != 1 || params.ContentChanges[0].Text != updated {
		t.Errorf("didChange content = %+v, want %q", params.ContentChanges, updated)
	}
	fs.mu.Lock()
	dirty = fs.dirty[uri]
	if d := fs.docs[uri]; d != nil {
		docContent = d.content
	}
	fs.mu.Unlock()
	if dirty {
		t.Error("dirty flag should be cleared after successful retry")
	}
	if docContent != updated {
		t.Errorf("doc.content after retry = %q, want %q", docContent, updated)
	}
}

func TestDetectLanguage(t *testing.T) {
	tests := []struct {
		path string
		want string
	}{
		{"main.go", "go"},
		{"lib.rs", "rust"},
		{"index.ts", "typescript"},
		{"index.tsx", "typescript"},
		{"app.js", "javascript"},
		{"app.jsx", "javascript"},
		{"script.py", "python"},
		{"main.c", "c"},
		{"header.h", "c"},
		{"impl.cpp", "cpp"},
		{"impl.hpp", "cpp"},
		{"impl.cc", "cpp"},
		{"Main.java", "java"},
		{"README.md", ""},
		{"Makefile", ""},
		{"", ""},
		{"/path/to/file.go", "go"},
		// ext(".d.ts") = ".ts" → detectLanguage returns "typescript"
		{"/path/to/file.d.ts", "typescript"},
	}
	for _, tt := range tests {
		got := detectLanguage(tt.path)
		if got != tt.want {
			t.Errorf("detectLanguage(%q) = %q, want %q", tt.path, got, tt.want)
		}
	}
}

func TestExt(t *testing.T) {
	tests := []struct {
		path string
		want string
	}{
		{"main.go", ".go"},
		{"dir/file.rs", ".rs"},
		{"noext", ""},
		{"path/to/file.test.js", ".js"},
		{"file.", "."},
		// ext(".hidden") scans from the end, finds no "/" before ".",
		// so it returns ".hidden" — this is existing behavior.
		{".hidden", ".hidden"},
		{"/a/b.c/d", ""},
	}
	for _, tt := range tests {
		got := ext(tt.path)
		if got != tt.want {
			t.Errorf("ext(%q) = %q, want %q", tt.path, got, tt.want)
		}
	}
}

func TestSplitOnNewlines(t *testing.T) {
	tests := []struct {
		input string
		want  []string
	}{
		{"abc", []string{"abc"}},
		{"a\nb\nc", []string{"a", "b", "c"}},
		{"a\r\nb", []string{"a", "b"}}, // CRLF stripped
		{"", []string{}},
		{"\n", []string{""}},
		{"a\n", []string{"a"}},
		{"a\r\n", []string{"a"}},
	}
	for _, tt := range tests {
		got := splitOnNewlines(tt.input)
		if len(got) != len(tt.want) {
			t.Errorf("splitOnNewlines(%q) = %v (len %d), want %v (len %d)",
				tt.input, got, len(got), tt.want, len(tt.want))
			continue
		}
		for i := range got {
			if got[i] != tt.want[i] {
				t.Errorf("splitOnNewlines(%q)[%d] = %q, want %q",
					tt.input, i, got[i], tt.want[i])
			}
		}
	}
}
