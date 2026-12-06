package wiring

import (
	"context"
	"encoding/json"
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
	"github.com/treeol/wakil/internal/sandbox/hisn"
)

// TestParallelWriterHisnRollback uses a real executor and a loopback-only
// scripted completion server; it does not invoke bootstrap reconciliation.
func TestParallelWriterHisnRollback(t *testing.T) {
	bin := os.Getenv("WAKIL_HISN_BIN")
	if os.Getenv("WAKIL_PARALLEL_WRITER_TEST_RUNTIME") == "" || bin == "" {
		t.Skip("set WAKIL_HISN_BIN and WAKIL_PARALLEL_WRITER_TEST_RUNTIME to run the parallel writer isolation test")
	}
	workspace := t.TempDir()
	// The lab can supply a short, private runtime root to fit Unix sockets.
	if runtimeDir := os.Getenv("WAKIL_PARALLEL_WRITER_TEST_RUNTIME"); runtimeDir != "" {
		t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, name := range []string{"owned.txt", "unowned.txt"} {
		if err := os.WriteFile(filepath.Join(workspace, name), []byte("original\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var mainCalls, writerCalls atomic.Int32
	result := make(chan string, 1)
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
			switch writerCalls.Add(1) {
			case 1:
				frames = toolCallFrames("w1", "write_file", `{"path":"owned.txt","content":"candidate\n"}`)
			case 2:
				frames = toolCallFrames("w2", "write_file", `{"path":"unowned.txt","content":"must not reach main\n"}`)
			default:
				// Observe the live workspace before the writer can roll back.
				// Waiting until headless exit would let a shared snapshot hide leaks.
				if writerCalls.Load() == 3 {
					for _, name := range []string{"owned.txt", "unowned.txt"} {
						got, err := os.ReadFile(filepath.Join(workspace, name))
						if err != nil || string(got) != "original\n" {
							t.Errorf("live %s changed before writer abort: %q, %v", name, got, err)
						}
					}
				}
				http.Error(w, "scripted writer abort", http.StatusBadRequest)
				return
			}
		} else {
			switch mainCalls.Add(1) {
			case 1:
				frames = toolCallFrames("m1", "write", `{"spec":"edit owned.txt","files":["owned.txt"],"background":true}`)
			case 2:
				result <- lastToolResultText(req)
				frames = toolCallFrames("m2", "wait_for_completion", `{}`)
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
	executor, err := newHisnExecutor(app.Cfg)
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
	if code := RunHeadlessApp(ctx, app, "test isolated writer rollback", false, HeadlessOptions{Auto: true}, &out); code != ExitOK {
		t.Fatalf("headless exit %d:\n%s", code, out.String())
	}
	select {
	case initial := <-result:
		if !strings.Contains(initial, "queued as op-") {
			t.Errorf("background write did not return a job ID: %s", initial)
		}
	default:
		t.Error("main did not receive the write result")
	}
	if writerCalls.Load() < 3 {
		t.Errorf("writer did not reach scripted abort: %d requests", writerCalls.Load())
	}
	for _, name := range []string{"owned.txt", "unowned.txt"} {
		got, err := os.ReadFile(filepath.Join(workspace, name))
		if err != nil || string(got) != "original\n" {
			t.Errorf("%s after failure: %q, %v", name, got, err)
		}
	}
}

func TestParallelWriterHisnPolicy(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "must-not-execute")
	for _, tc := range []struct {
		name    string
		surface hisn.Surface
		want    string
	}{
		{name: "named profile", surface: hisn.Surface{Profile: "test-profile"}, want: "named profile"},
		{name: "mask", surface: hisn.Surface{Mask: []string{"/srv/masked"}}, want: "masked paths"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := hisn.Options{Binary: bin, Surface: tc.surface}
			open := privateHisnWorkspaceForParent(opts, func() string { return "open" })
			if _, err := open(context.Background(), t.TempDir(), agent.NewChatID()); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want fail-closed %s refusal, got %v", tc.want, err)
			}
		})
	}
}

// TestParallelWriterHisnPrivateWorkspace proves that each executor starts
// a separate hisn session and that shell writes cannot cross the mount boundary.
func TestParallelWriterHisnPrivateWorkspace(t *testing.T) {
	bin, runtimeDir := os.Getenv("WAKIL_HISN_BIN"), os.Getenv("WAKIL_PARALLEL_WRITER_TEST_RUNTIME")
	if bin == "" || runtimeDir == "" {
		t.Skip("set WAKIL_HISN_BIN and WAKIL_PARALLEL_WRITER_TEST_RUNTIME to run the parallel writer isolation test")
	}
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	parent, sibling := t.TempDir(), t.TempDir()
	for i := 0; i < 2; i++ {
		workspace := filepath.Join(t.TempDir(), "workspace")
		if err := os.Mkdir(workspace, 0700); err != nil {
			t.Fatal(err)
		}
		e, err := privateHisnWorkspaceForParent(hisn.Options{Binary: bin}, func() string { return "host" })(ctx, workspace, agent.NewChatID())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := e.Close(); err != nil {
				t.Errorf("close owned test sandbox: %v", err)
			}
		})
		if out, err := e.RunShell(ctx, "printf private > isolated.txt"); err != nil {
			t.Fatalf("write to private workspace: %v: %s", err, out)
		}
		if got, err := os.ReadFile(filepath.Join(workspace, "isolated.txt")); err != nil || string(got) != "private" {
			t.Fatalf("private file: %q, %v", got, err)
		}
		for _, dir := range []string{parent, sibling} {
			path := filepath.Join(dir, "isolated.txt")
			before, beforeErr := os.ReadFile(path)
			// Test-created temp paths contain no shell metacharacters.
			if _, err := e.RunShell(ctx, "printf escaped > "+path); err == nil {
				t.Errorf("private executor could write a different workspace: %s", path)
			}
			after, afterErr := os.ReadFile(path)
			if string(before) != string(after) || (beforeErr == nil) != (afterErr == nil) {
				t.Errorf("another workspace changed: before %q (%v), after %q (%v)", before, beforeErr, after, afterErr)
			}
		}
		sibling = workspace
	}
}
