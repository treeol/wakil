package wiring

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/exec"
)

// maskedCopyTestHost advertises masks and verifies the populated checkout
// at the first writer edit, after the host-side snapshot has been copied.
type maskedCopyTestHost struct {
	privateWriterTestHost
	proposeMasked bool
}

type maskedCopyTestExecutor struct {
	exec.Executor
	proposeMasked bool
}

func (h maskedCopyTestHost) PlanPrivateWorkspace() (*exec.PrivateWorkspacePlan, error) {
	return exec.NewPrivateWorkspacePlan(h.WorkspaceRoot(), []string{".env", "masked-dir"}, h.openPrivateWorkspace)
}

func (h maskedCopyTestHost) openPrivateWorkspace(ctx context.Context, dir, id string) (exec.Executor, error) {
	e, err := openPrivateWriterTestWorkspace(ctx, dir, id)
	if err != nil {
		return nil, err
	}
	return maskedCopyTestExecutor{e, h.proposeMasked}, nil
}

func (e maskedCopyTestExecutor) WriteFile(ctx context.Context, path, content string) (string, error) {
	if e.proposeMasked {
		// This simulates a writer creating its own entry independently of
		// the listed edit. Its bytes are not taken from the live workspace.
		if err := os.WriteFile(filepath.Join(e.WorkspaceRoot(), ".env"), nil, 0600); err != nil {
			return "", err
		}
		return e.Executor.WriteFile(ctx, path, content)
	}
	for _, mask := range []string{".env", "masked-dir"} {
		if _, err := os.Lstat(filepath.Join(e.WorkspaceRoot(), mask)); !os.IsNotExist(err) {
			return "", errors.New("masked entry is not absent on first writer edit")
		}
	}
	return e.Executor.WriteFile(ctx, path, content)
}

func TestParallelWriterHeadlessMaskedCopy(t *testing.T) { testParallelWriterHeadlessMasks(t, false) }

func TestParallelWriterHeadlessMaskedProposal(t *testing.T) { testParallelWriterHeadlessMasks(t, true) }

func testParallelWriterHeadlessMasks(t *testing.T, proposeMasked bool) {
	t.Helper()
	var mainCalls atomic.Int32
	var sawMaskedError atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req capturedReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		var frames []string
		if req.Model == "writer-model" {
			last := req.Messages[len(req.Messages)-1]
			if last.Role == "tool" {
				frames = []string{contentChunk("done")}
			} else {
				path := "a.txt"
				if last.Content != nil && strings.Contains(*last.Content, "b.txt") {
					path = "b.txt"
				}
				frames = toolCallFrames("w1", "write_file", `{"path":"`+path+`","content":"masked-ok"}`)
			}
		} else {
			for _, m := range req.Messages {
				if m.Content != nil && strings.Contains(*m.Content, "background writer proposed a masked path") {
					sawMaskedError.Store(true)
				}
			}
			switch mainCalls.Add(1) {
			case 1:
				frames = toolCallFrames("m1", "write", `{"spec":"edit a.txt","files":["a.txt"],"background":true}`)
			case 2:
				frames = toolCallFrames("m2", "write", `{"spec":"edit b.txt","files":["b.txt"],"background":true}`)
			case 3:
				frames = toolCallFrames("wait1", "wait_for_completion", `{}`)
			case 4:
				frames = toolCallFrames("wait2", "wait_for_completion", `{}`)
			default:
				frames = []string{contentChunk("done")}
			}
		}
		sseWriteFrames(w, frames, 10, 20, 0, 0.01)
	}))
	defer srv.Close()
	dir := t.TempDir()
	if !proposeMasked {
		if err := os.WriteFile(filepath.Join(dir, ".env"), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	// An empty directory is not materialized by the legacy copier. Include
	// an empty entry so this case detects both copying and traversal.
	if err := os.Mkdir(filepath.Join(dir, "masked-dir"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "masked-dir", "empty"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	app := newRealHeadlessWriterApp(t, srv.URL, dir, "writer-model")
	app.Exec = maskedCopyTestHost{privateWriterTestHost{app.Exec}, proposeMasked}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var out strings.Builder
	if code := RunHeadlessApp(ctx, app, "test masked copy", false, HeadlessOptions{Auto: true}, &out); code != ExitOK {
		t.Fatalf("headless exit %d:\n%s", code, out.String())
	}
	if app.BackgroundWriterJobs() != 2 {
		t.Errorf("background_writer_jobs = %d, want 2", app.BackgroundWriterJobs())
	}
	if proposeMasked {
		if !sawMaskedError.Load() {
			t.Error("main did not receive the masked proposal rejection")
		}
		for _, path := range []string{".env", "a.txt", "b.txt"} {
			if _, err := os.Lstat(filepath.Join(dir, path)); !os.IsNotExist(err) {
				t.Errorf("rejected proposal changed live tree: %s", path)
			}
		}
		return
	}
	for _, path := range []string{"a.txt", "b.txt"} {
		if data, err := os.ReadFile(filepath.Join(dir, path)); err != nil || string(data) != "masked-ok" {
			t.Errorf("%s: %q, %v; want masked-ok", path, data, err)
		}
	}
}
