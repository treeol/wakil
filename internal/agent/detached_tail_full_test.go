package agent

// detached_tail_full_test.go — regression test for the reader-smoke
// live-run bypass: a detached run_shell that finishes inside its
// deadline must return the FULL output (up to DetachedShellOutputCap,
// 1 MB — the same budget as the legacy inline path), not the 8 KB
// preview the tab/inbox display uses. The 8 KB cut made a 105 KB
// `cat` arrive at the reader gate as ~6.1 KB (17 lines), so the
// reader rightfully never fired (under threshold) and the smoke
// could never pass the reader arm.

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/exec"
)

// TestDetachedShellDonePath_ReturnsFullOutputAbovePreviewCap scripts
// a detached exec with 50 KB of output that completes inside the
// deadline and asserts the synchronous run_shell result carries the
// full output — not the last-8KB preview.
func TestDetachedShellDonePath_ReturnsFullOutputAbovePreviewCap(t *testing.T) {
	app, f := newDetachedApp(t)
	app.Cfg.ShellTimeoutSec = 10 // > 0: run_shell takes the deadline path

	const line = "record filler cedar quartz harbor meadow amber violet\n" // 54 B
	output := ""
	for i := 0; i < 2500; i++ { // ~132 KB
		output += line
	}

	// Script the exec the fake will mint (ex-1) as already finished
	// with the big output and a zero exit code. WaitMode "bind" makes
	// the reaper's journal wait complete immediately.
	f.mu.Lock()
	f.execs["ex-1"] = &fakeExecState{
		ID: "ex-1", Incarnation: "1", Running: false, ExitCode: 0,
		Output: output, WaitMode: "bind",
	}
	f.mu.Unlock()

	res := app.handleToolCall(context.Background(), detachedTC("run_shell", `{"command":"cat evidence.txt"}`))
	if strings.HasPrefix(res.text, "ERROR") {
		t.Fatalf("run_shell: %s", res.text)
	}
	want := strings.TrimRight(output, "\n") // formatResult trims the trailing newline
	if len(res.text) != len(want) {
		t.Errorf("detached run_shell result is %d bytes, want full output %d bytes (the last-8KB preview is a display concern, not the synchronous return)", len(res.text), len(want))
	}
	if !strings.HasPrefix(res.text, line) {
		t.Error("result starts mid-stream — the preview tail was returned instead of the full output")
	}
	// The unused variable guard: the interface only.
	_ = exec.DetachedShellOutputCap
}

func TestRunDetachedShellWithDeadline_NonPositiveDeadlineBlocksUntilDone(t *testing.T) {
	for _, timeoutSec := range []int{0, -5} {
		t.Run(fmt.Sprintf("timeout_%d", timeoutSec), func(t *testing.T) {
			app, f := newDetachedApp(t)
			app.bgProcs = make(map[string]*bgEntry)
			app.Cfg.ShellTimeoutSec = timeoutSec
			f.mu.Lock()
			f.execs["ex-1"] = &fakeExecState{ID: "ex-1", Incarnation: "1", Running: true, Output: "completed inline\n", WaitMode: "cont"}
			f.mu.Unlock()
			go func() {
				time.Sleep(25 * time.Millisecond)
				f.mutate("ex-1", func(st *fakeExecState) { st.Running = false; st.WaitMode = "bind" })
			}()
			if res := app.runDetachedShellWithDeadline(context.Background(), app.Exec.(exec.DetachedExecer), "echo ok", "echo ok", true, "bg1", 1); res != "completed inline" {
				t.Fatalf("timeout=%d: got %q, want %q", timeoutSec, res, "completed inline")
			}
		})
	}
}
