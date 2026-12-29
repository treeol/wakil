package agent

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/treeol/wakil/internal/config"
)

func TestCancelBackgroundJob_NotFoundAndAlreadyExited(t *testing.T) {
	app := &App{
		Exec:    newFakeExecutor(),
		Out:     io.Discard,
		Confirm: func(_, _, _ string, _ bool) bool { return true },
		Cfg:     config.DefaultConfig(),
		bgRegistry: bgRegistry{
			bgProcs:    map[string]*bgEntry{},
			bgFinished: []*bgEntry{{id: "bg1"}},
		},
	}

	err := app.CancelBackgroundJob(context.Background(), "bg99")
	if err == nil {
		t.Fatal("CancelBackgroundJob(bg99) = nil, want a not-found error")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Errorf("CancelBackgroundJob(bg99) error = %q, want it to contain %q", err.Error(), "not found")
	}

	if err := app.CancelBackgroundJob(context.Background(), "bg1"); err != nil {
		t.Errorf("CancelBackgroundJob(bg1) for an already-exited job = %v, want nil (idempotent)", err)
	}
}

func TestCancelBackgroundJob_ConcurrentSafe(t *testing.T) {
	// fakeExecutor reports no process alive, so CancelBackgroundJob takes its
	// already-exited path: retire under bgMu, then trim. Two goroutines racing
	// on the same entry exercise that locking under -race; retireBgLocked is
	// idempotent, so the entry must end up retained exactly once.
	app := &App{
		Exec:    newFakeExecutor(),
		Out:     io.Discard,
		Confirm: func(_, _, _ string, _ bool) bool { return true },
		Cfg:     config.DefaultConfig(),
		bgRegistry: bgRegistry{
			bgProcs: map[string]*bgEntry{
				"bg1": {id: "bg1", pid: 4242, pgid: 4242, generation: 1},
			},
		},
	}

	const callers = 2
	var wg sync.WaitGroup
	errs := make([]error, callers)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = app.CancelBackgroundJob(context.Background(), "bg1")
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("caller %d: CancelBackgroundJob = %v, want nil", i, err)
		}
	}

	app.bgMu.RLock()
	_, stillRunning := app.bgProcs["bg1"]
	finished := 0
	for _, e := range app.bgFinished {
		if e.id == "bg1" {
			finished++
		}
	}
	app.bgMu.RUnlock()

	if stillRunning {
		t.Error("bg1 still present in bgProcs after concurrent cancel, want it retired")
	}
	if finished != 1 {
		t.Errorf("bg1 appears %d times in bgFinished, want exactly 1 (clean retirement, no double-retire)", finished)
	}

	// A late repeat cancel is a no-op success via the finished path.
	if err := app.CancelBackgroundJob(context.Background(), "bg1"); err != nil {
		t.Errorf("repeat CancelBackgroundJob(bg1) = %v, want nil", err)
	}
}
