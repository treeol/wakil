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

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/exec"
)

// privateWriterTestHost simulates the separate executor contract while the
// test drives the real headless turn loop and scripted HTTP backends.
type privateWriterTestHost struct{ exec.Executor }

func (h privateWriterTestHost) PlanPrivateWorkspace() (*exec.PrivateWorkspacePlan, error) {
	return exec.NewPrivateWorkspacePlan(h.WorkspaceRoot(), nil, openPrivateWriterTestWorkspace)
}

func openPrivateWriterTestWorkspace(_ context.Context, dir, _ string) (exec.Executor, error) {
	return exec.NewDirectExecutor(dir)
}

func TestParallelWriterHeadlessDisjointJobs(t *testing.T) {
	var calls atomic.Int32
	results := make(chan string, 8)
	started := make(chan struct{})
	var jobs atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req capturedReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		var frames []string
		if req.Model == "writer-model" {
			checkRoleHeaders(t, "background writer", []roleHeaderCapture{captureRoleHeaders(r.Header)}, "")
			last := req.Messages[len(req.Messages)-1]
			if last.Role == "tool" {
				frames = []string{contentChunk("done")}
			} else {
				if jobs.Add(1) == 2 {
					close(started)
				}
				select {
				case <-started:
				case <-r.Context().Done():
					return
				}
				path := "a.txt"
				if last.Content != nil && strings.Contains(*last.Content, "b.txt") {
					path = "b.txt"
				}
				frames = toolCallFrames("w1", "write_file", `{"path":"`+path+`","content":"accepted"}`)
			}
		} else {
			if result := lastToolResultText(req); result != "" {
				results <- result
			}
			switch calls.Add(1) {
			case 1:
				frames = toolCallFrames("m1", "write", `{"spec":"edit a.txt","files":["a.txt"],"checks":["test -f a.txt"],"background":true}`)
			case 2:
				frames = toolCallFrames("m2", "write", `{"spec":"edit a.txt again","files":["a.txt"],"background":true}`)
			case 3:
				frames = toolCallFrames("m3", "edit_file", `{"path":"a.txt","old_string":"original","new_string":"must not apply"}`)
			case 4:
				frames = toolCallFrames("m4", "write", `{"spec":"edit b.txt","files":["b.txt"],"checks":["test -f b.txt"],"background":true}`)
			case 5, 6:
				frames = toolCallFrames("wait", "wait_for_completion", `{}`)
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
	app.Cfg.APIKey = "fixture-global"
	app.Cfg.Endpoints = map[string]config.EndpointConfig{"writer-ep": {
		Kind: config.EndpointKindOpenAI, BaseURL: strings.Replace(srv.URL, "127.0.0.1", "localhost", 1), Model: "writer-model",
	}}
	app.Cfg.Roles.Writer.Endpoint = "writer-ep"
	var activeChecks, totalChecks atomic.Int32
	app.Exec = checkTrackingWriterHost{app.Exec, &activeChecks, &totalChecks}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var out strings.Builder
	if code := RunHeadlessApp(ctx, app, "test disjoint jobs", false, HeadlessOptions{Auto: true, AllowExternal: true}, &out); code != ExitOK {
		t.Fatalf("headless exit %d:\n%s", code, out.String())
	}
	close(results)
	var queued, conflicts int
	for result := range results {
		if strings.Contains(result, "queued as op-") {
			queued++
		}
		if strings.Contains(result, "conflict") && strings.Contains(result, "a.txt") {
			conflicts++
		}
	}
	if totalChecks.Load() != 2 {
		t.Errorf("executed %d isolated checks, want 2", totalChecks.Load())
	}
	if queued != 2 || conflicts != 2 || jobs.Load() != 2 {
		t.Errorf("queued=%d conflicts=%d writer jobs=%d; want 2, 2, 2", queued, conflicts, jobs.Load())
	}
	for _, path := range []string{"a.txt", "b.txt"} {
		if data, err := os.ReadFile(filepath.Join(dir, path)); err != nil || string(data) != "accepted" {
			t.Errorf("%s: %q, %v; want accepted", path, data, err)
		}
	}
}

func TestParallelWriterRefusesDirectExecutor(t *testing.T) {
	var mainCalls, writerCalls atomic.Int32
	result := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req capturedReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		var frames []string
		if req.Model == "writer-model" {
			if writerCalls.Add(1) == 1 {
				frames = toolCallFrames("w1", "write_file", `{"path":"owned.txt","content":"candidate"}`)
			} else {
				frames = []string{contentChunk("changed")}
			}
		} else {
			switch mainCalls.Add(1) {
			case 1:
				frames = toolCallFrames("m1", "write", `{"spec":"change owned.txt","files":["owned.txt"],"background":true}`)
			default:
				result <- lastToolResultText(req)
				frames = []string{contentChunk("done")}
			}
		}
		sseWriteFrames(w, frames, 10, 20, 0, 0.01)
	}))
	defer srv.Close()
	dir := t.TempDir()
	path := filepath.Join(dir, "owned.txt")
	if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	app := newRealHeadlessWriterApp(t, srv.URL, dir, "writer-model")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var out strings.Builder
	if code := RunHeadlessApp(ctx, app, "test background admission", false, HeadlessOptions{Auto: true}, &out); code != ExitOK {
		t.Fatalf("headless exit %d:\n%s", code, out.String())
	}
	select {
	case got := <-result:
		if !strings.Contains(got, "independent writer sandbox") {
			t.Errorf("expected isolation refusal; main received: %s", got)
		}
	default:
		t.Error("main did not receive admission result")
	}
	if calls := writerCalls.Load(); calls != 0 {
		t.Errorf("unsupported executor contacted the writer %d times", calls)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "original" {
		t.Errorf("live file after refusal: %q, %v", got, err)
	}
}

// maskedRootfsTestHost simulates a masked workspace configuration that cannot
// be honoured in a private workspace, while still advertising the private-
// workspace capability through the embedded test host.
type maskedRootfsTestHost struct {
	privateWriterTestHost
}

func (maskedRootfsTestHost) PlanPrivateWorkspace() (*exec.PrivateWorkspacePlan, error) {
	return nil, errors.New("masked workspace cannot use a custom rootfs")
}

func TestParallelWriterMaskedRootfsRefusesBeforeQueue(t *testing.T) {
	var mainCalls, writerCalls atomic.Int32
	result := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req capturedReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		var frames []string
		if req.Model == "writer-model" {
			if writerCalls.Add(1) == 1 {
				frames = toolCallFrames("w1", "write_file", `{"path":"owned.txt","content":"candidate"}`)
			} else {
				frames = []string{contentChunk("changed")}
			}
		} else {
			switch mainCalls.Add(1) {
			case 1:
				frames = toolCallFrames("m1", "write", `{"spec":"change owned.txt","files":["owned.txt"],"background":true}`)
			default:
				result <- lastToolResultText(req)
				frames = []string{contentChunk("done")}
			}
		}
		sseWriteFrames(w, frames, 10, 20, 0, 0.01)
	}))
	defer srv.Close()
	dir := t.TempDir()
	path := filepath.Join(dir, "owned.txt")
	if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	app := newRealHeadlessWriterApp(t, srv.URL, dir, "writer-model")
	app.Exec = maskedRootfsTestHost{privateWriterTestHost{app.Exec}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var out strings.Builder
	if code := RunHeadlessApp(ctx, app, "test masked rootfs admission", false, HeadlessOptions{Auto: true}, &out); code != ExitOK {
		t.Fatalf("headless exit %d:\n%s", code, out.String())
	}
	select {
	case got := <-result:
		if !strings.Contains(got, "masked workspace cannot use a custom rootfs") {
			t.Errorf("expected masked rootfs reason; main received: %s", got)
		}
		if !strings.Contains(got, "run the writer in the foreground") {
			t.Errorf("expected foreground remediation; main received: %s", got)
		}
		if strings.Contains(got, "queued as op-") {
			t.Errorf("refusal must not queue a job; main received: %s", got)
		}
	default:
		t.Error("main did not receive admission result")
	}
	if jobs := app.BackgroundWriterJobs(); jobs != 0 {
		t.Errorf("queued jobs = %d, want 0", jobs)
	}
	if calls := writerCalls.Load(); calls != 0 {
		t.Errorf("refused writer contacted the writer %d times", calls)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "original" {
		t.Errorf("live file after refusal: %q, %v", got, err)
	}
}
