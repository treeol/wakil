package hisn

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/sandbox"
)

// TestIntegrationSilentExecLiveness: a silent-but-live ctl exec keeps
// being probed against real hisn and is NEVER signalled by the
// watchdog. The exec sleeps silently while several shortened idle
// intervals elapse; only the caller cancel (TERM) ends it, with the
// real status. This is the runtime proof of the Block 1 liveness rule
// against real hisn 0.6.7: `sessioninfo` (supervisor.rs:2415) lists
// the exec by `exec_id` while it runs, so the probe keeps the wait.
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
	// Let several idle intervals elapse: the watchdog probes via
	// sessioninfo and must find the exec live every time.
	pid := h.Pid()
	time.Sleep(1500 * time.Millisecond)
	done := make(chan sandbox.ExitInfo, 1)
	go func() { i, _ := h.Wait(); done <- i }()
	select {
	case info := <-done:
		t.Fatalf("silent live exec finished early: %+v", info)
	default:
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
	// The process is reaped by the supervisor: poll hisn until the
	// session reports no live execs (the exit line has arrived and the
	// exec was removed from exec_table, supervisor.rs:1800). Host-side
	// `syscall.Kill(pid, 0)` cannot tell: the pid lives in hisn's pid
	// namespace, so a host-side check sees a different pid (or the
	// supervisor's unreaped child).
	deadline := time.Now().Add(10 * time.Second)
	for {
		ids, err := b.ctl().LiveExecs(context.Background())
		if err != nil {
			t.Fatalf("LiveExecs after cancel: %v", err)
		}
		if len(ids) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("exec still reported live after cancel: %v", ids)
		}
		time.Sleep(100 * time.Millisecond)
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
