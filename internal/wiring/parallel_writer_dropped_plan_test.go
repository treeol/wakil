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

// legacyFactoryHost has the legacy factory but no mask accessor or planner.
type legacyFactoryHost struct {
	exec.Executor
	newPrivate func(context.Context, string, string) (exec.Executor, error)
}

func (h legacyFactoryHost) NewPrivateWorkspace(ctx context.Context, dir, id string) (exec.Executor, error) {
	return h.newPrivate(ctx, dir, id)
}

func TestParallelWriterRefusesLegacyFactoryWithoutPlan(t *testing.T) {
	var mainCalls, legacyCalls atomic.Int32
	result := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req capturedReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		var frames []string
		if req.Model != "writer-model" {
			switch mainCalls.Add(1) {
			case 1:
				frames = toolCallFrames("m1", "write", `{"spec":"change owned.txt","files":["owned.txt"],"background":true}`)
			case 2:
				result <- lastToolResultText(req)
				frames = []string{contentChunk("done")}
			default:
				frames = []string{contentChunk("done")}
			}
		} else {
			frames = []string{contentChunk("done")}
		}
		sseWriteFrames(w, frames, 10, 20, 0, 0.01)
	}))
	defer srv.Close()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".env"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "owned.txt"), []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	app := newRealHeadlessWriterApp(t, srv.URL, dir, "writer-model")
	inner := maskedCopyTestHost{privateWriterTestHost{app.Exec}, false}
	app.Exec = legacyFactoryHost{Executor: inner,
		newPrivate: func(context.Context, string, string) (exec.Executor, error) {
			legacyCalls.Add(1)
			return nil, errors.New("legacy factory must not run")
		}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var out strings.Builder
	if code := RunHeadlessApp(ctx, app, "test dropped plan admission", false, HeadlessOptions{Auto: true}, &out); code != ExitOK {
		t.Fatalf("headless exit %d:\n%s", code, out.String())
	}
	select {
	case got := <-result:
		if !strings.Contains(got, "run the writer in the foreground") {
			t.Errorf("expected foreground remedy; main received: %s", got)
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
	if calls := legacyCalls.Load(); calls != 0 {
		t.Errorf("legacy factory called %d times, want 0", calls)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "owned.txt")); err != nil || string(got) != "original" {
		t.Errorf("live file after refusal: %q, %v", got, err)
	}
}
