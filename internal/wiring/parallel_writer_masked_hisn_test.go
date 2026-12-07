package wiring

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/agent"
	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/exec"
)

// TestParallelWriterHisnMaskedHeadless uses a real hisn executor and a
// loopback-only scripted completion server. Empty synthetic masks only;
// live masks are never read.
func TestParallelWriterHisnMaskedHeadless(t *testing.T) {
	bin := os.Getenv("WAKIL_HISN_BIN")
	if os.Getenv("WAKIL_PARALLEL_WRITER_TEST_RUNTIME") == "" || bin == "" {
		t.Skip("set WAKIL_HISN_BIN and WAKIL_PARALLEL_WRITER_TEST_RUNTIME to run the parallel writer isolation test")
	}
	workspace := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(workspace); err == nil {
		workspace = resolved
	}
	// The lab can supply a short, private runtime root to fit Unix sockets.
	if runtimeDir := os.Getenv("WAKIL_PARALLEL_WRITER_TEST_RUNTIME"); runtimeDir != "" {
		t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := os.WriteFile(filepath.Join(workspace, ".env"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(workspace, "masked-dir"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "masked-dir", "empty"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
	const marker = "masked-entries-absent"
	shellCmd := "test ! -e .env && test ! -e masked-dir && test ! -e " + quote(filepath.Join(workspace, ".env")) + " && test ! -e " + quote(filepath.Join(workspace, "masked-dir")) + " && printf '%s\\n' " + quote(marker)
	var mainCalls, writerFirst atomic.Int32
	var absenceMarkers [2]atomic.Int32
	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var req capturedReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		var frames []string
		if req.Model == "writer-model" {
			last := req.Messages[len(req.Messages)-1]
			if last.Role == "tool" && last.Name == "run_shell" {
				path, content, index := "a.txt", "a-result\n", 0
				for _, m := range req.Messages {
					if m.Role == "user" && m.Content != nil && strings.Contains(*m.Content, "b.txt") {
						path, content, index = "b.txt", "b-result\n", 1
					}
				}
				if last.Content != nil && strings.TrimSpace(*last.Content) == marker {
					absenceMarkers[index].Add(1)
				}
				frames = toolCallFrames("w2", "write_file", fmt.Sprintf(`{"path":%q,"content":%q}`, path, content))
			} else if last.Role == "tool" {
				frames = []string{contentChunk("done")}
			} else {
				if writerFirst.Add(1) == 2 {
					close(started)
				}
				select {
				case <-started:
				case <-r.Context().Done():
					return
				}
				frames = toolCallFrames("w1", "run_shell", fmt.Sprintf(`{"command":%q}`, shellCmd))
			}
		} else {
			switch mainCalls.Add(1) {
			case 1:
				frames = toolCallFrames("m1", "write", `{"spec":"edit a.txt","files":["a.txt"],"background":true}`)
			case 2:
				frames = toolCallFrames("m2", "write", `{"spec":"edit b.txt","files":["b.txt"],"background":true}`)
			case 3, 4:
				frames = toolCallFrames("wait", "wait_for_completion", `{}`)
			default:
				frames = []string{contentChunk("done")}
			}
		}
		sseWriteFrames(w, frames, 100, 20, 0, 0.01)
	}))
	defer srv.Close()
	app := newRealHeadlessWriterApp(t, srv.URL, workspace, "writer-model")
	app.Cfg.ExecMode = "docker"
	app.Cfg.SSHSigning = "off"
	app.Cfg.Sandbox.Hisn.Home = "tmpfs"
	app.Cfg.Endpoint = config.EndpointConfig{Kind: config.EndpointKindOpenAI, BaseURL: srv.URL, Model: "main-model"}
	app.Cfg.Sandbox.Hisn.Binary = bin
	opts, err := hisnOptions(app.Cfg)
	if err != nil {
		t.Fatal(err)
	}
	opts.Surface.Mask = []string{filepath.Join(workspace, ".env"), filepath.Join(workspace, "masked-dir")}
	executor, err := newHisnExecutorWithOptions(app.Cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := executor.Close(); err != nil {
			t.Errorf("close owned test sandbox: %v", err)
		}
	}()
	app.Exec = executor
	app.Tools = agent.BuildTools(app.Cfg, workspace, nil, "")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := executor.(exec.ChatBinder).BindChat(ctx, app.Client.ChatID); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if code := RunHeadlessApp(ctx, app, "test masked parallel writers", false, HeadlessOptions{Auto: true}, &out); code != ExitOK {
		t.Fatalf("headless exit %d:\n%s", code, out.String())
	}
	for i, label := range []string{"a.txt", "b.txt"} {
		if got := absenceMarkers[i].Load(); got != 1 {
			t.Errorf("writer for %s: absence markers = %d, want 1", label, got)
		} else {
			t.Logf("writer for %s: %s", label, marker)
		}
	}
	if writerFirst.Load() != 2 {
		t.Errorf("writer first requests = %d, want 2", writerFirst.Load())
	}
	for _, tc := range []struct{ path, want string }{{"a.txt", "a-result\n"}, {"b.txt", "b-result\n"}} {
		got, err := os.ReadFile(filepath.Join(workspace, tc.path))
		if err != nil || string(got) != tc.want {
			t.Errorf("%s: %q, %v; want %q", tc.path, got, err, tc.want)
		}
	}
}
