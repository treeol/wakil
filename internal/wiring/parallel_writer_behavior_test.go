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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/exec"
)

func TestParallelWriterHeadlessCapacityFailureAndRevision(t *testing.T) {
	for _, failFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("fail_first=%t", failFirst), func(t *testing.T) {
			var calls atomic.Int32
			release := make(chan struct{})
			results := make(chan string, 12)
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
						first := false
						for _, m := range req.Messages {
							if m.Role == "user" && m.Content != nil && strings.Contains(*m.Content, "first job") && !strings.Contains(*m.Content, "revision marker") {
								first = true
							}
						}
						if first && failFirst {
							http.Error(w, "scripted failure sentinel", http.StatusBadRequest)
							return
						}
						frames = []string{contentChunk("done")}
					} else {
						text := ""
						if last.Content != nil {
							text = *last.Content
						}
						path, candidate := "b.txt", "second"
						if strings.Contains(text, "revision marker") {
							path, candidate = "a.txt", "revised"
						} else if strings.Contains(text, "first job") {
							path, candidate = "a.txt", "first"
							select {
							case <-release:
							case <-r.Context().Done():
								return
							}
						}
						frames = toolCallFrames("w1", "write_file", fmt.Sprintf(`{"path":%q,"content":%q}`, path, candidate))
					}
				} else {
					if result := lastToolResultText(req); result != "" {
						results <- result
					}
					switch calls.Add(1) {
					case 1:
						frames = toolCallFrames("m1", "write", `{"spec":"first job","files":["a.txt"],"background":true}`)
					case 2:
						frames = toolCallFrames("m2", "write", `{"spec":"over capacity","files":["b.txt"],"background":true}`)
					case 3:
						close(release)
						frames = toolCallFrames("wait1", "wait_for_completion", `{}`)
					case 4:
						if failFirst {
							frames = toolCallFrames("m4", "write", `{"spec":"second job","files":["b.txt"],"background":true}`)
						} else {
							frames = toolCallFrames("m4", "revise", `{"job_id":"op-1","notes":"revision marker"}`)
						}
					case 5:
						frames = toolCallFrames("wait2", "wait_for_completion", `{}`)
					default:
						frames = []string{contentChunk("done")}
					}
				}
				sseWriteFrames(w, frames, 10, 20, 0, 0.01)
			}))
			defer srv.Close()
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("original"), 0600); err != nil {
				t.Fatal(err)
			}
			app := newRealHeadlessWriterApp(t, srv.URL, dir, "writer-model")
			app.Cfg.Roles.Writer.MaxParallel = 1
			app.Exec = privateWriterTestHost{app.Exec}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var out strings.Builder
			if code := RunHeadlessApp(ctx, app, "test capacity and job lifecycle", false, HeadlessOptions{Auto: true}, &out); code != ExitOK {
				t.Fatalf("headless exit %d:\n%s", code, out.String())
			}
			close(results)
			var received []string
			for result := range results {
				received = append(received, result)
			}
			for _, marker := range []string{"queued as op-1", "roles.writer.max_parallel", "queued as op-2"} {
				if !strings.Contains(strings.Join(received, "\n"), marker) {
					t.Errorf("missing %q in %q", marker, received)
				}
			}
			want := map[string]string{"a.txt": "revised"}
			if failFirst {
				want = map[string]string{"a.txt": "original", "b.txt": "second"}
			}
			for path, content := range want {
				if data, err := os.ReadFile(filepath.Join(dir, path)); err != nil || string(data) != content {
					t.Errorf("%s: %q, %v; want %q", path, data, err, content)
				}
			}
			wc, wr := app.WriterCallCounts()
			if app.BackgroundWriterJobs() != 2 || wc+wr != 2 || (failFirst && wr != 0) || (!failFirst && wr != 1) {
				t.Errorf("accounting: jobs=%d write=%d revise=%d", app.BackgroundWriterJobs(), wc, wr)
			}
		})
	}
}

func TestParallelWriterHeadlessConcurrentFailure(t *testing.T) {
	var mainCalls atomic.Int32
	winnerWrote := make(chan struct{})
	releaseLoser := make(chan struct{})
	releaseWinner := make(chan struct{})
	var releaseLoserOnce sync.Once
	var releaseWinnerOnce sync.Once
	dir := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req capturedReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		var frames []string
		if req.Model == "writer-model" {
			var loser bool
			for _, m := range req.Messages {
				if m.Role == "user" && m.Content != nil && strings.Contains(*m.Content, "failed.txt") {
					loser = true
				}
			}
			if req.Messages[len(req.Messages)-1].Role != "tool" {
				path := "accepted.txt"
				if loser {
					path = "failed.txt"
				}
				frames = toolCallFrames("w1", "write_file", fmt.Sprintf(`{"path":%q,"content":"candidate"}`, path))
			} else if loser {
				select {
				case <-winnerWrote:
				case <-r.Context().Done():
					return
				}
				select {
				case <-releaseLoser:
				case <-r.Context().Done():
					return
				}
				http.Error(w, "scripted concurrent writer failure", http.StatusBadRequest)
				return
			} else {
				close(winnerWrote)
				select {
				case <-releaseWinner:
				case <-r.Context().Done():
					return
				}
				frames = []string{contentChunk("done")}
			}
		} else {
			switch mainCalls.Add(1) {
			case 1:
				frames = toolCallFrames("m1", "write", `{"spec":"edit failed.txt","files":["failed.txt"],"background":true}`)
			case 2:
				frames = toolCallFrames("m2", "write", `{"spec":"edit accepted.txt","files":["accepted.txt"],"background":true}`)
			case 3:
				releaseLoserOnce.Do(func() { close(releaseLoser) })
				frames = toolCallFrames("wait1", "wait_for_completion", `{}`)
			case 4:
				// A parked wait retains the placeholder as its tool result and
				// injects the actual outcome elsewhere in the resumed request.
				var gotFailure bool
				for _, m := range req.Messages {
					if m.Content != nil && strings.Contains(*m.Content, "scripted concurrent writer failure") {
						gotFailure = true
					}
				}
				if !gotFailure {
					t.Error("main did not receive the failing writer's error")
				}
				if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
					t.Errorf("main tree changed before winner release: %v, %v", entries, err)
				}
				releaseWinnerOnce.Do(func() { close(releaseWinner) })
				frames = toolCallFrames("wait2", "wait_for_completion", `{}`)
			default:
				frames = []string{contentChunk("done")}
			}
		}
		sseWriteFrames(w, frames, 10, 20, 0, 0.01)
	}))
	defer srv.Close()
	app := newRealHeadlessWriterApp(t, srv.URL, dir, "writer-model")
	app.Exec = privateWriterTestHost{app.Exec}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var out strings.Builder
	resultPath := filepath.Join(t.TempDir(), "result.json")
	if code := RunHeadlessApp(ctx, app, "test concurrent write failure", false, HeadlessOptions{Auto: true, ResultJSON: resultPath}, &out); code != ExitOK {
		t.Fatalf("headless exit %d:\n%s", code, out.String())
	}
	raw, err := os.ReadFile(resultPath)
	if err != nil {
		t.Fatal(err)
	}
	var result ResultJSON
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	if result.BackgroundWriterJobs == nil || *result.BackgroundWriterJobs != 2 {
		t.Errorf("background_writer_jobs missing or != 2 in %s", raw)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 || entries[0].Name() != "accepted.txt" {
		t.Fatalf("main tree after both writers: %v, %v; want only accepted.txt", entries, err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "accepted.txt")); err != nil || string(data) != "candidate" {
		t.Errorf("accepted.txt: %q, %v; want candidate", data, err)
	}
}

type checkTrackingWriterHost struct {
	exec.Executor
	active, total *atomic.Int32
}

func (h checkTrackingWriterHost) PlanPrivateWorkspace() (*exec.PrivateWorkspacePlan, error) {
	return exec.NewPrivateWorkspacePlan(h.WorkspaceRoot(), nil, h.openPrivateWorkspace)
}

func (h checkTrackingWriterHost) openPrivateWorkspace(_ context.Context, dir, id string) (exec.Executor, error) {
	e, err := exec.NewDirectExecutor(dir)
	if err != nil || !strings.HasSuffix(id, "-checks") {
		return e, err
	}
	return checkTrackingWriterExecutor{e, h.active, h.total}, nil
}

type checkTrackingWriterExecutor struct {
	exec.Executor
	active, total *atomic.Int32
}

func (e checkTrackingWriterExecutor) RunShell(ctx context.Context, command string) (string, error) {
	if n := e.active.Add(1); n != 1 {
		e.active.Add(-1)
		return "", fmt.Errorf("checks overlapped: %d", n)
	}
	defer e.active.Add(-1)
	if e.total.Add(1) == 1 {
		// Keep the first check open long enough to expose an unconstrained
		// second check after both writers leave their shared model barrier.
		select {
		case <-time.After(100 * time.Millisecond):
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return e.Executor.RunShell(ctx, command)
}
