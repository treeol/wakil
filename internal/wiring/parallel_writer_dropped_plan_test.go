package wiring

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/exec"
	"github.com/treeol/wakil/internal/sandbox/hisn"
)

// legacyFactoryHost has the legacy factory but no mask accessor or planner.
type legacyFactoryHost struct {
	exec.Executor
	newPrivate func(context.Context, string, string) (exec.Executor, error)
}

func (h legacyFactoryHost) NewPrivateWorkspace(ctx context.Context, dir, id string) (exec.Executor, error) {
	return h.newPrivate(ctx, dir, id)
}

type maskedBindTestHost struct {
	legacyFactoryHost
	mask string
}

func (h maskedBindTestHost) PlanPrivateWorkspace() (*exec.PrivateWorkspacePlan, error) {
	root := h.WorkspaceRoot()
	masks, err := privateHisnWorkspaceMasks(hisn.Options{HostCwd: root, Surface: hisn.Surface{Mask: []string{h.mask}}})
	if err != nil {
		return nil, err
	}
	return exec.NewPrivateWorkspacePlan(root, masks, h.NewPrivateWorkspace)
}

func TestParallelWriterRefusesLegacyFactoryWithoutPlan(t *testing.T) {
	testRefusesWriterAdmission(t, false)
}

func TestParallelWriterRefusesMaskedHostBind(t *testing.T) { testRefusesWriterAdmission(t, true) }

func testRefusesWriterAdmission(t *testing.T, bind bool) {
	t.Helper()
	var mainCalls, legacyCalls atomic.Int32
	dir, owned, mask := t.TempDir(), "owned.txt", ".env"
	if bind {
		suffix := filepath.Base(filepath.Dir(dir)) + "-" + filepath.Base(dir)
		dir, owned, mask = "/usr", "wakil-owned-"+suffix, "wakil-masked-"+suffix
		if runtime.GOOS != "linux" {
			t.Skip("hisn requires Linux")
		}
		for _, name := range []string{owned, mask} {
			if _, err := os.Lstat(filepath.Join(dir, name)); !os.IsNotExist(err) {
				t.Fatalf("synthetic path must not exist: %v", err)
			}
		}
	}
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
				args, _ := json.Marshal(map[string]any{"spec": "change owned file", "files": []string{owned}, "background": true})
				frames = toolCallFrames("m1", "write", string(args))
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
	if !bind {
		if err := os.WriteFile(filepath.Join(dir, mask), nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, owned), []byte("original"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	app := newRealHeadlessWriterApp(t, srv.URL, dir, "writer-model")
	inner := maskedCopyTestHost{privateWriterTestHost{app.Exec}, false}
	host := legacyFactoryHost{Executor: inner,
		newPrivate: func(context.Context, string, string) (exec.Executor, error) {
			legacyCalls.Add(1)
			return nil, errors.New("legacy factory must not run")
		}}
	app.Exec = host
	if bind {
		app.Exec = maskedBindTestHost{host, filepath.Join(dir, mask)}
	}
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
		if bind && !strings.Contains(got, "host bind /usr") {
			t.Errorf("expected host bind /usr reason; main received: %s", got)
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
	if !bind {
		if got, err := os.ReadFile(filepath.Join(dir, owned)); err != nil || string(got) != "original" {
			t.Errorf("live file after refusal: %q, %v", got, err)
		}
	}
}
