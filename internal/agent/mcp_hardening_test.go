package agent

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/treeol/wakil/internal/config"

	gosdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// ctxBlockingSession blocks until ctx is done.
type ctxBlockingSession struct {
	entered chan struct{}
	once    sync.Once
}

func (s *ctxBlockingSession) CallTool(ctx context.Context, _ *gosdkmcp.CallToolParams) (*gosdkmcp.CallToolResult, error) {
	s.once.Do(func() { close(s.entered) })
	<-ctx.Done()
	return nil, ctx.Err()
}
func (s *ctxBlockingSession) Close() error { return nil }

func hardeningServer(name string, sess mcpSession, timeout int) *MCPServer {
	srv := &MCPServer{
		Cfg:     config.MCPServerConfig{Name: name, Transport: "stdio", Command: "fake", TimeoutSeconds: timeout},
		Session: sess,
		Tools:   []*gosdkmcp.Tool{{Name: "search", Description: "s", InputSchema: map[string]any{"type": "object"}}},
		Status:  "connected",
	}
	srv.handle = newMCPSessionHandle(sess)
	return srv
}

func TestMCP_TimeoutSeconds(t *testing.T) {
	// TimeoutSeconds=1 bounds a slow call.
	sess := &ctxBlockingSession{entered: make(chan struct{})}
	m := newFakeMCPManager(hardeningServer("srv", sess, 1))
	start := time.Now()
	got := m.CallTool(context.Background(), "srv__search", `{}`, nil, true)
	elapsed := time.Since(start)
	if !strings.HasPrefix(got, "ERROR:") || !strings.Contains(got, "deadline") {
		t.Fatalf("timeout call = %q, want deadline error", got)
	}
	if elapsed < 900*time.Millisecond || elapsed > 5*time.Second {
		t.Fatalf("timeout elapsed %v, want ~1s", elapsed)
	}

	// TimeoutSeconds=0 honors caller cancellation.
	sess2 := &ctxBlockingSession{entered: make(chan struct{})}
	m2 := newFakeMCPManager(hardeningServer("srv", sess2, 0))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan string, 1)
	go func() { done <- m2.CallTool(ctx, "srv__search", `{}`, nil, true) }()
	<-sess2.entered
	cancel()
	select {
	case got := <-done:
		if !strings.HasPrefix(got, "ERROR:") {
			t.Fatalf("caller-cancel call = %q, want ERROR", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("caller cancellation did not unblock CallTool")
	}
}

func TestExtractMCPResult_RuneSafeCap(t *testing.T) {
	if got := extractMCPResultWithCap(nil, 10); got != "(no output)" {
		t.Fatalf("nil res = %q, want (no output)", got)
	}
	// 3-byte runes: cap 10 is not a rune boundary (9 is).
	text := strings.Repeat("世", 20) // 60 bytes
	res := &gosdkmcp.CallToolResult{Content: []gosdkmcp.Content{&gosdkmcp.TextContent{Text: text}}}
	got := extractMCPResultWithCap(res, 10)
	if !utf8.ValidString(got) {
		t.Fatalf("truncated result is not valid UTF-8: %q", got)
	}
	if !strings.Contains(got, "[... truncated ") || !strings.HasSuffix(got, "bytes ...]") {
		t.Fatalf("missing truncation suffix: %q", got)
	}
	prefix := strings.Split(got, "\n[... truncated ")[0]
	if !utf8.ValidString(prefix) {
		t.Fatalf("prefix invalid utf8: %q", prefix)
	}
	omitted := len(text) - len(prefix)
	wantSuffix := fmt.Sprintf("\n[... truncated %d bytes ...]", omitted)
	if !strings.HasSuffix(got, wantSuffix) {
		t.Fatalf("suffix = %q, want %q (got %q)", got[len(prefix):], wantSuffix, got)
	}
	if len(prefix) > 10 {
		t.Fatalf("prefix len %d exceeds cap 10", len(prefix))
	}
}

func TestExtractMCPResult_NonTextContent(t *testing.T) {
	cases := []struct {
		name string
		res  *gosdkmcp.CallToolResult
		want []string
	}{
		{"image", &gosdkmcp.CallToolResult{Content: []gosdkmcp.Content{&gosdkmcp.ImageContent{MIMEType: "image/png", Data: []byte("abc")}}},
			[]string{"[image: image/png, 3 bytes]"}},
		{"image no mime", &gosdkmcp.CallToolResult{Content: []gosdkmcp.Content{&gosdkmcp.ImageContent{Data: []byte("x")}}},
			[]string{"[image: unknown, 1 bytes]"}},
		{"audio", &gosdkmcp.CallToolResult{Content: []gosdkmcp.Content{&gosdkmcp.AudioContent{MIMEType: "audio/mpeg", Data: []byte("abcd")}}},
			[]string{"[audio: audio/mpeg, 4 bytes]"}},
		{"embedded text", &gosdkmcp.CallToolResult{Content: []gosdkmcp.Content{&gosdkmcp.EmbeddedResource{Resource: &gosdkmcp.ResourceContents{URI: "file:///a.txt", Text: "hello"}}}},
			[]string{"[resource: file:///a.txt]\nhello"}},
		{"embedded blob", &gosdkmcp.CallToolResult{Content: []gosdkmcp.Content{&gosdkmcp.EmbeddedResource{Resource: &gosdkmcp.ResourceContents{URI: "file:///b.bin", MIMEType: "application/octet-stream", Blob: []byte{1, 2, 3}}}}},
			[]string{"[resource: file:///b.bin (application/octet-stream, 3 bytes)]"}},
		{"resource link", &gosdkmcp.CallToolResult{Content: []gosdkmcp.Content{&gosdkmcp.ResourceLink{URI: "https://example.com/r", Name: "R"}}},
			[]string{"[resource link: https://example.com/r (R)]"}},
		{"resource link no name", &gosdkmcp.CallToolResult{Content: []gosdkmcp.Content{&gosdkmcp.ResourceLink{URI: "https://example.com/r"}}},
			[]string{"[resource link: https://example.com/r]"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ExtractMCPResult(tc.res)
			if got == "(no output)" {
				t.Fatalf("non-text content returned (no output)")
			}
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("got %q, want substring %q", got, w)
				}
			}
		})
	}
}

// wedgedSession blocks CallTool until Close is called.
type wedgedSession struct {
	entered   chan struct{}
	release   chan struct{}
	once      sync.Once
	closeOnce sync.Once
	closes    atomic.Int32
}

func newWedgedSession() *wedgedSession {
	return &wedgedSession{entered: make(chan struct{}), release: make(chan struct{})}
}
func (s *wedgedSession) CallTool(ctx context.Context, _ *gosdkmcp.CallToolParams) (*gosdkmcp.CallToolResult, error) {
	s.once.Do(func() { close(s.entered) })
	select {
	case <-s.release:
		return nil, fmt.Errorf("session closed")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
func (s *wedgedSession) Close() error {
	s.closes.Add(1)
	s.closeOnce.Do(func() { close(s.release) })
	return nil
}

func TestMCP_ReconnectUnblocksWedgedCallTool(t *testing.T) {
	old := newWedgedSession()
	m := newFakeMCPManager(hardeningServer("srv", old, 0))

	callDone := make(chan string, 1)
	go func() { callDone <- m.CallTool(context.Background(), "srv__search", `{}`, nil, true) }()
	<-old.entered

	reconnectDone := make(chan error, 1)
	go func() { reconnectDone <- m.Reconnect(context.Background(), "srv") }()
	select {
	case err := <-reconnectDone:
		if err != nil {
			t.Fatalf("Reconnect: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Reconnect wedged on in-flight CallTool")
	}
	if old.closes.Load() == 0 {
		// async close may lag slightly
		deadline := time.Now().Add(2 * time.Second)
		for old.closes.Load() == 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
	}
	if old.closes.Load() != 1 {
		t.Fatalf("old session closes = %d, want 1", old.closes.Load())
	}
	select {
	case got := <-callDone:
		if !strings.HasPrefix(got, "ERROR:") {
			t.Fatalf("wedged CallTool = %q, want ERROR after close", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("wedged CallTool not unblocked by Close")
	}
	got := m.CallTool(context.Background(), "srv__search", `{}`, nil, true)
	if got != "mcp-result" {
		t.Fatalf("post-reconnect CallTool = %q, want mcp-result", got)
	}
}

func TestListAllTools_PaginationAndLoopGuard(t *testing.T) {
	mkTool := func(n string) *gosdkmcp.Tool { return &gosdkmcp.Tool{Name: n} }

	t.Run("multi-page", func(t *testing.T) {
		fn := func(_ context.Context, p *gosdkmcp.ListToolsParams) (*gosdkmcp.ListToolsResult, error) {
			switch p.Cursor {
			case "":
				return &gosdkmcp.ListToolsResult{Tools: []*gosdkmcp.Tool{mkTool("a"), mkTool("b")}, NextCursor: "c1"}, nil
			case "c1":
				return &gosdkmcp.ListToolsResult{Tools: []*gosdkmcp.Tool{mkTool("c")}}, nil
			default:
				return nil, fmt.Errorf("unexpected cursor %q", p.Cursor)
			}
		}
		tools, err := listAllTools(context.Background(), fn)
		if err != nil {
			t.Fatal(err)
		}
		if len(tools) != 3 || tools[0].Name != "a" || tools[1].Name != "b" || tools[2].Name != "c" {
			t.Fatalf("tools = %v", tools)
		}
	})

	t.Run("duplicate cursor", func(t *testing.T) {
		calls := 0
		fn := func(_ context.Context, p *gosdkmcp.ListToolsParams) (*gosdkmcp.ListToolsResult, error) {
			calls++
			if calls > 5 {
				return nil, fmt.Errorf("loop guard failed")
			}
			return &gosdkmcp.ListToolsResult{Tools: []*gosdkmcp.Tool{mkTool(fmt.Sprintf("t%d", calls))}, NextCursor: "dup"}, nil
		}
		tools, err := listAllTools(context.Background(), fn)
		if err != nil {
			t.Fatal(err)
		}
		if len(tools) != 2 {
			t.Fatalf("duplicate cursor: got %d tools, want 2 (calls=%d)", len(tools), calls)
		}
	})

	t.Run("max pages", func(t *testing.T) {
		calls := 0
		fn := func(_ context.Context, _ *gosdkmcp.ListToolsParams) (*gosdkmcp.ListToolsResult, error) {
			calls++
			return &gosdkmcp.ListToolsResult{Tools: []*gosdkmcp.Tool{mkTool(fmt.Sprintf("x-%d", calls))}, NextCursor: fmt.Sprintf("cursor-%d", calls)}, nil
		}
		tools, err := listAllTools(context.Background(), fn)
		if err != nil {
			t.Fatal(err)
		}
		if calls != maxListToolsPages || len(tools) != maxListToolsPages {
			t.Fatalf("infinite cursors: calls=%d tools=%d want %d", calls, len(tools), maxListToolsPages)
		}
	})

	t.Run("duplicate tool names", func(t *testing.T) {
		fn := func(_ context.Context, p *gosdkmcp.ListToolsParams) (*gosdkmcp.ListToolsResult, error) {
			switch p.Cursor {
			case "":
				return &gosdkmcp.ListToolsResult{Tools: []*gosdkmcp.Tool{mkTool("a"), mkTool("b"), mkTool("a")}, NextCursor: "c1"}, nil
			case "c1":
				return &gosdkmcp.ListToolsResult{Tools: []*gosdkmcp.Tool{mkTool("b"), mkTool("c")}}, nil
			default:
				return nil, fmt.Errorf("unexpected cursor %q", p.Cursor)
			}
		}
		tools, err := listAllTools(context.Background(), fn)
		if err != nil {
			t.Fatal(err)
		}
		if len(tools) != 3 || tools[0].Name != "a" || tools[1].Name != "b" || tools[2].Name != "c" {
			t.Fatalf("duplicate tool names not deduplicated: %v", tools)
		}
	})
}

func TestMCP_ConcurrentCallReconnectCloseStress(t *testing.T) {
	m := newFakeMCPManager(hardeningServer("srv", &fakeMCPSession{}, 0))
	m.connectFn = func(_ context.Context, srv *MCPServer) error {
		srv.Session = &fakeMCPSession{}
		srv.handle = newMCPSessionHandle(srv.Session)
		srv.Tools = []*gosdkmcp.Tool{{Name: "search", Description: "s", InputSchema: map[string]any{"type": "object"}}}
		srv.Status = "connected"
		return nil
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				_ = m.CallTool(context.Background(), "srv__search", `{}`, nil, true)
			}
		}()
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				_ = m.Reconnect(context.Background(), "srv")
			}
		}()
	}
	wg.Wait()
	m.Close()
	// After Close, calls error promptly and a second Close is safe.
	_ = m.CallTool(context.Background(), "srv__search", `{}`, nil, true)
	m.Close()
}

func envToMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok {
			m[k] = v
		}
	}
	return m
}

func TestBuildStdioEnv(t *testing.T) {
	hostEnv := []string{
		"PATH=/usr/bin:/bin",
		"HOME=/home/test",
		"USER=testuser",
		"LANG=en_US.UTF-8",
		"WAKIL_SECRET_KEY=top-secret",
		"OPENAI_API_KEY=sk-1234",
		"FOO_TOKEN=host-token=with=equals",
		"CUSTOM_VAR=keep-me",
	}
	boolPtr := func(b bool) *bool { return &b }

	t.Run("default_inherit_nil", func(t *testing.T) {
		got := envToMap(buildStdioEnv(config.MCPServerConfig{
			Name:      "srv",
			Transport: "stdio",
			Command:   "echo",
			Env:       map[string]string{"EXTRA": "1"},
		}, hostEnv))
		for _, want := range []string{"PATH", "HOME", "WAKIL_SECRET_KEY", "OPENAI_API_KEY", "CUSTOM_VAR", "EXTRA"} {
			if _, ok := got[want]; !ok {
				t.Errorf("default inherit missing %q; got %v", want, got)
			}
		}
		if got["FOO_TOKEN"] != "host-token=with=equals" {
			t.Errorf("FOO_TOKEN = %q, want %q", got["FOO_TOKEN"], "host-token=with=equals")
		}
	})

	t.Run("inherit_false_minimal_base_plus_explicit_env", func(t *testing.T) {
		got := envToMap(buildStdioEnv(config.MCPServerConfig{
			Name:       "srv",
			Transport:  "stdio",
			Command:    "echo",
			InheritEnv: boolPtr(false),
			Env:        map[string]string{"SRV_TOKEN": "explicit"},
		}, hostEnv))
		for _, want := range []string{"PATH", "HOME", "USER", "LANG", "SRV_TOKEN"} {
			if _, ok := got[want]; !ok {
				t.Errorf("inherit_env=false missing %q; got %v", want, got)
			}
		}
		for _, forbid := range []string{"WAKIL_SECRET_KEY", "OPENAI_API_KEY", "FOO_TOKEN", "CUSTOM_VAR"} {
			if _, ok := got[forbid]; ok {
				t.Errorf("inherit_env=false leaked %q; got %v", forbid, got)
			}
		}
	})

	t.Run("env_denylist_glob_and_exact_explicit_env_wins", func(t *testing.T) {
		got := envToMap(buildStdioEnv(config.MCPServerConfig{
			Name:        "srv",
			Transport:   "stdio",
			Command:     "echo",
			EnvDenylist: []string{"*_API_KEY", "*_TOKEN", "WAKIL_*", "CUSTOM_VAR"},
			Env:         map[string]string{"FOO_TOKEN": "server-scoped-token"},
		}, hostEnv))
		for _, forbid := range []string{"WAKIL_SECRET_KEY", "OPENAI_API_KEY", "CUSTOM_VAR"} {
			if _, ok := got[forbid]; ok {
				t.Errorf("env_denylist failed to strip %q; got %v", forbid, got)
			}
		}
		if got["FOO_TOKEN"] != "server-scoped-token" {
			t.Errorf("explicit Env must override env_denylist: FOO_TOKEN = %q, want %q", got["FOO_TOKEN"], "server-scoped-token")
		}
		if got["PATH"] != "/usr/bin:/bin" {
			t.Errorf("PATH should remain inherited, got %q", got["PATH"])
		}
	})
}
