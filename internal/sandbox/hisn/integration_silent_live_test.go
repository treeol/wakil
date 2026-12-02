package hisn

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/sandbox"
)

// TestIntegrationSilentExecLiveness: a silent-but-live ctl exec keeps
// being probed against real hisn and is NEVER signalled by the
// watchdog. `Wait()` starts FIRST (the watchdog runs inside `Wait`,
// exec.go:666-668) and stays running while several shortened idle
// intervals elapse; only the caller cancel (TERM) ends the run, with
// the real status. This is the runtime proof of the Block 1 liveness
// rule against real hisn 0.6.7: `sessioninfo` (supervisor.rs:2415)
// lists the exec by `exec_id` while it runs, so the probe keeps the
// wait. A diag line on the `idle probe unknown` path would prove the
// probe failed (E_UNSUPPORTED, schema mismatch, ...) — the test fails
// if any such line appears.
func TestIntegrationSilentExecLiveness(t *testing.T) {
	if testing.Short() {
		t.Skip("waits out several shortened idle intervals")
	}
	b, cwd := realBackend(t)
	istart(t, b, "wakil-it-silent-live", cwd)
	b.waitIdle = 200 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h, err := b.Exec(ctx, sandbox.ExecSpec{
		Argv: []string{"sleep", "200"},
		Cwd:  cwd,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Watchdog diagnostics: any "unknown" probe line fails the test
	// below. A probe that never fires its unknown branch either found
	// the exec live (the expected shape) or never ran at all — the
	// multi-interval wait below is what proves it ran (the probe is
	// rate-bounded to one per idle interval, exec.go:749-753, so
	// several intervals with no unknown line is exactly the live-probe
	// shape). diagf writes under errWriterMu, so the test's read after
	// Wait returns needs no extra lock.
	var diagBuf strings.Builder
	old := errWriter
	SetDiagnostics(&diagBuf)
	t.Cleanup(func() { SetDiagnostics(old) })
	done := make(chan sandbox.ExitInfo, 1)
	go func() { i, _ := h.Wait(); done <- i }()
	// Several idle intervals elapse inside Wait (the probe fires once
	// per 200 ms interval); nothing should finish.
	select {
	case info := <-done:
		t.Fatalf("silent live exec finished early: %+v", info)
	case <-time.After(1500 * time.Millisecond):
	}
	// The caller cancels: TERM ends the run with the real status.
	cancel()
	select {
	case info := <-done:
		if info.Lost || info.Code != 128+15 {
			t.Fatalf("exit = %+v, want the real SIGTERM status (143)", info)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Wait did not finish after the caller cancel")
	}
	// The exit line proves the supervisor removed the exec from
	// exec_table (supervisor.rs:1800) and reaped the child: there is
	// nothing left to signal. Host-side `syscall.Kill(pid, 0)` cannot
	// tell: the pid lives in hisn's pid namespace, so a host-side
	// check sees a different pid (or the supervisor's unreaped child).
	// The alive-diagnostic count is the positive proof the watchdog
	// probed and found the exec live (the watchdog fires one probe
	// per idle interval while Wait runs); the unknown count must be 0.
	// A genuinely live run crosses the whole sleep (7+ intervals);
	// assert >=5 so a probe that never ran, or that only ever took the
	// exit-grace path (one line, then the cancel lands inside grace),
	// cannot pass. C3 round 5: the grace path now has its own diag text.
	if n := strings.Count(diagBuf.String(), "idle probe unknown"); n != 0 {
		t.Fatalf("%d unknown-probe diagnostic line(s) against real hisn: the sessioninfo probe did not find the exec live\n%s",
			n, diagBuf.String())
	}
	if n := strings.Count(diagBuf.String(), "idle probe alive"); n < 5 {
		t.Fatalf("only %d alive-probe diagnostic(s) against real hisn (want >=5): the watchdog did not probe the live exec\n%s",
			n, diagBuf.String())
	}
	// The exit-grace path must never have fired: the exec was listed by
	// sessioninfo for the whole silent window.
	if n := strings.Count(diagBuf.String(), "idle probe absent but exit"); n != 0 {
		t.Fatalf("%d exit-grace probe diagnostic(s) against real hisn: the exec was absent from sessioninfo while silent\n%s",
			n, diagBuf.String())
	}
	// Same session, second exec in the ambient caller context: it must
	// also survive the shortened intervals.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, info := irun(t, b, cwd, "sleep", "2")
		if info.Lost || info.Code != 0 {
			t.Errorf("short silent exec: %+v, want code 0", info)
		}
	}()
	wg.Wait()
}
