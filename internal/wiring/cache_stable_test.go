package wiring

// cache_stable_test.go — v0.8.26 Block 3: two headless sessions started in
// the same directory with the same repo state must produce a
// byte-identical first system message. The repo-map line carries only a
// stable hashed outline path (injectRepoMap derives it from workspace +
// outline content — no per-session chatID or random suffix), so
// messages[0] is session-independent for the same repo state.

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
	wtools "github.com/treeol/wakil/internal/tools"
)

// cacheStableReq captures the messages of a request body.
type cacheStableReq struct {
	Messages []proxy.Message `json:"messages"`
}

// cacheStableServer is a scripted fake backend answering contentChunk("hi")
// once per main request and capturing the first main request body per run.
type cacheStableServer struct {
	srv         *httptest.Server
	mu          sync.Mutex
	firstBodies [][]byte
}

func newCacheStableServer(t *testing.T) *cacheStableServer {
	t.Helper()
	s := &cacheStableServer{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		// Roles are off, so every request is a main request; the test reads
		// the first body of each run from firstBodies.
		s.firstBodies = append(s.firstBodies, append([]byte(nil), body...))
		s.mu.Unlock()
		sseWriteFrames(w, []string{contentChunk("hi")}, 100, 10, 0, 0.01)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

// runCacheStableSession builds one headless app against the fake backend in
// dir and runs one user turn ("say hi"), returning the exit code and output.
// Roles.Reader.Model is left un-set (roles off) so nothing role-related
// leaks into the preamble.
func runCacheStableSession(t *testing.T, srvURL, dir string) (int, strings.Builder) {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.ExecMode = "direct"
	cfg.WorkDir = dir
	cfg.HostWorkDir = dir
	cfg.Endpoints = map[string]config.EndpointConfig{
		"test": {Kind: config.EndpointKindOpenAI, BaseURL: srvURL, Model: "main-model"},
	}
	cfg.EndpointName = "test"
	// Roles.Reader.Model intentionally un-set.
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
		InjectDate:  true,
	}
	app.Costs = proxy.NewCostTracker()

	var out strings.Builder
	code := RunHeadlessApp(context.Background(), app, "say hi", false, HeadlessOptions{Auto: true}, &out)
	return code, out
}

func TestMessagesZeroByteIdenticalAcrossSessions(t *testing.T) {
	// Both runs share one data home, so the stable repo-map path is
	// identical across them and differs only in chat ID.
	shared := t.TempDir()
	t.Setenv("WAKIL_SESSIONS_DIR", "")
	t.Setenv("XDG_DATA_HOME", shared)
	// Same workdir, same repo state for both runs.
	dir := t.TempDir()
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		content := "token-please-verify " + name + "\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	s := newCacheStableServer(t)

	// Run 1.
	code1, out1 := runCacheStableSession(t, s.srv.URL, dir)
	if code1 != ExitOK {
		t.Fatalf("run1 exit=%d, want ExitOK; out:\n%s", code1, out1.String())
	}
	s.mu.Lock()
	if len(s.firstBodies) < 1 {
		s.mu.Unlock()
		t.Fatalf("run1: no requests captured; out:\n%s", out1.String())
	}
	body1 := s.firstBodies[0]
	s.mu.Unlock()

	// Run 2 — same dir, same repo state, fresh app. The two runs share one
	// data home and differ only in chat ID.
	code2, out2 := runCacheStableSession(t, s.srv.URL, dir)
	if code2 != ExitOK {
		t.Fatalf("run2 exit=%d, want ExitOK; out:\n%s", code2, out2.String())
	}
	s.mu.Lock()
	if len(s.firstBodies) < 2 {
		s.mu.Unlock()
		t.Fatalf("run2: expected >=2 captured requests, got %d; out:\n%s", len(s.firstBodies), out2.String())
	}
	body2 := s.firstBodies[1]
	s.mu.Unlock()

	var req1, req2 cacheStableReq
	if err := json.Unmarshal(body1, &req1); err != nil {
		t.Fatalf("run1 decode: %v", err)
	}
	if err := json.Unmarshal(body2, &req2); err != nil {
		t.Fatalf("run2 decode: %v", err)
	}
	if len(req1.Messages) == 0 || len(req2.Messages) == 0 {
		t.Fatalf("no messages in captured requests: run1=%d run2=%d", len(req1.Messages), len(req2.Messages))
	}
	if req1.Messages[0].Content == nil || req2.Messages[0].Content == nil {
		t.Fatal("messages[0].Content is nil")
	}
	msg0Run1 := *req1.Messages[0].Content
	msg0Run2 := *req2.Messages[0].Content

	// The repo-map line must be present — otherwise the equality below
	// would be vacuous (it would pass even if the preamble stopped
	// including the repo map at all).
	for i, msg := range []string{msg0Run1, msg0Run2} {
		if !strings.Contains(msg, "Repo map:") {
			t.Errorf("run%d messages[0] missing %q — the repo-map premise is vacuous", i+1, "Repo map:")
		}
	}

	// The repo-map outline path in the preamble must be the STABLE path
	// (workspace+content hash), never a per-session random-suffix spill
	// path: byte-identity across sessions is what the prompt-cache
	// prefix depends on. A per-session path would contain this
	// session's chatID under toolcache/<id>/, and the equality check
	// below would catch it — but a direct rejection is clearer and
	// fails even for a single run.
	for i, msg := range []string{msg0Run1, msg0Run2} {
		if strings.Contains(msg, "toolcache/") && !strings.Contains(msg, "repo-map-") {
			t.Errorf("run%d messages[0] contains a non-stable toolcache path (spill path in preamble must be the stable repo-map path)", i+1)
		}
		if !strings.Contains(msg, "Full outline at: ") {
			t.Errorf("run%d messages[0] missing the stable: %q — the repo-map reachability premise is vacuous", i+1, "Full outline at: ")
		}
	}

	if msg0Run1 != msg0Run2 {
		// Show the diff: which line differs.
		lines1 := strings.Split(msg0Run1, "\n")
		lines2 := strings.Split(msg0Run2, "\n")
		var sb strings.Builder
		fmt.Fprintf(&sb, "messages[0] differs between sessions (run1 %d lines, run2 %d lines)\n", len(lines1), len(lines2))
		n := len(lines1)
		if len(lines2) > n {
			n = len(lines2)
		}
		for i := 0; i < n; i++ {
			var l1, l2 string
			if i < len(lines1) {
				l1 = lines1[i]
			} else {
				l1 = "<missing>"
			}
			if i < len(lines2) {
				l2 = lines2[i]
			} else {
				l2 = "<missing>"
			}
			if l1 != l2 {
				fmt.Fprintf(&sb, "line %d differs:\n  run1: %q\n  run2: %q\n", i+1, l1, l2)
			}
		}
		t.Errorf("%s", sb.String())
		return
	}

	// Read back the stable path from the second message to prove the first
	// session's outline is reachable from the second session.
	stablePath := ""
	for _, line := range strings.Split(msg0Run2, "\n") {
		if idx := strings.Index(line, "Full outline at: "); idx >= 0 {
			stablePath = strings.TrimSpace(line[idx+len("Full outline at: "):])
			break
		}
	}
	if stablePath == "" {
		t.Fatal("run2 messages[0] has no stable outline path line to read back")
	}
	readBack, err := wtools.ReadHostCacheFile(stablePath)
	if err != nil {
		t.Fatalf("ReadHostCacheFile(%q): %v", stablePath, err)
	}
	if readBack == "" {
		t.Fatalf("ReadHostCacheFile(%q) returned empty content", stablePath)
	}
}
