package agent

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/proxy"
)

// blockingAliveExec blocks in IsProcessGroupAlive until unblock is called,
// allowing tests to assert that bgMu is not held during the probe (J1).
type blockingAliveExec struct {
	*fakeExecutor
	probing   chan struct{}
	unblock   chan struct{}
	probeDone chan struct{}
}

func (b *blockingAliveExec) IsProcessGroupAlive(_ context.Context, _ int) bool {
	select {
	case b.probing <- struct{}{}:
	default:
	}
	<-b.unblock
	select {
	case b.probeDone <- struct{}{}:
	default:
	}
	return true
}

func TestBgNoExecCallsUnderBgMu(t *testing.T) {
	fake := newFakeExecutor()
	exec := &blockingAliveExec{
		fakeExecutor: fake,
		probing:      make(chan struct{}, 1),
		unblock:      make(chan struct{}),
		probeDone:    make(chan struct{}, 1),
	}
	app := &App{
		Exec:    exec,
		Out:     io.Discard,
		Confirm: func(_, _, _ string, _ bool) bool { return true },
		Cfg:     config.DefaultConfig(),
		bgRegistry: bgRegistry{
			bgProcs: map[string]*bgEntry{
				"bg1": {id: "bg1", pid: 101, pgid: 101, generation: 1, logPath: "/tmp/fake.log"},
				"bg2": {id: "bg2", pid: 102, pgid: 102, generation: 1, logPath: "/tmp/fake.log"},
				"bg3": {id: "bg3", pid: 103, pgid: 103, generation: 1, logPath: "/tmp/fake.log"},
				"bg4": {id: "bg4", pid: 104, pgid: 104, generation: 1, logPath: "/tmp/fake.log"},
				"bg5": {id: "bg5", pid: 105, pgid: 105, generation: 1, logPath: "/tmp/fake.log"},
			},
			bgCounter: 5,
		},
	}

	// Launch acquireBgSlot in background (triggers probe of bg1)
	acquired := make(chan struct{})
	go func() {
		_, rel, _ := app.acquireBgSlot(context.Background())
		if rel != nil {
			rel()
		}
		close(acquired)
	}()

	// Wait until probe is in flight
	select {
	case <-exec.probing:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for liveness probe")
	}

	// While probe is blocked outside bgMu, read_process_log on a DIFFERENT entry (bgFinished) or another check must NOT be blocked!
	doneRead := make(chan struct{})
	go func() {
		// Read a missing or finished process log which only needs bgMu
		_ = app.handleToolCall(context.Background(), proxy.ToolCall{
			Function: proxy.FunctionCall{
				Name:      "read_process_log",
				Arguments: `{"id":"bg999"}`,
			},
		})
		close(doneRead)
	}()

	select {
	case <-doneRead:
		// Succeeded in acquiring bgMu while IsProcessGroupAlive is blocked!
	case <-time.After(500 * time.Millisecond):
		t.Fatal("read_process_log was blocked by probe holding bgMu (J1 regression)")
	}

	// Unblock probe
	close(exec.unblock)
	select {
	case <-acquired:
	case <-time.After(2 * time.Second):
		t.Fatal("acquireBgSlot did not finish after probe unblocked")
	}
}

func TestBgConcurrentLimitTOCTOU(t *testing.T) {
	fake := &aliveExecutorImpl{fakeExecutor: newFakeExecutor()}
	app := &App{
		Exec:    fake,
		Out:     io.Discard,
		Confirm: func(_, _, _ string, _ bool) bool { return true },
		Cfg:     config.DefaultConfig(),
	}

	const concurrentAttempts = 20
	var wg sync.WaitGroup
	var successCount int64
	var rejectedCount int64

	for i := 0; i < concurrentAttempts; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, rel, err := app.acquireBgSlot(context.Background())
			if err != nil {
				atomic.AddInt64(&rejectedCount, 1)
				return
			}
			// Simulate registering a live process
			app.bgMu.Lock()
			bgID := fmt.Sprintf("bg%d", idx+1)
			app.bgProcs[bgID] = &bgEntry{
				id:         bgID,
				pid:        1000 + idx,
				pgid:       1000 + idx,
				generation: 1,
			}
			app.bgMu.Unlock()
			rel() // release reservation now that it's in bgProcs
			atomic.AddInt64(&successCount, 1)
		}(i)
	}
	wg.Wait()

	if successCount > maxBgProcs {
		t.Fatalf("allowed %d processes, want at most %d (J7 TOCTOU failure)", successCount, maxBgProcs)
	}
	if successCount+rejectedCount != concurrentAttempts {
		t.Fatalf("total attempts %d != success %d + rejected %d", concurrentAttempts, successCount, rejectedCount)
	}
}

func TestBgShutdownRejectionNoOrphan(t *testing.T) {
	fake := newFakeExecutor()
	app := &App{
		Exec:    fake,
		Out:     io.Discard,
		Confirm: func(_, _, _ string, _ bool) bool { return true },
		Cfg:     config.DefaultConfig(),
	}
	// Simulate stopping
	app.asyncMu.Lock()
	app.asyncStopping = true
	app.asyncMu.Unlock()

	res := app.handleToolCall(context.Background(), proxy.ToolCall{
		Function: proxy.FunctionCall{
			Name:      "run_background",
			Arguments: `{"command":"sleep 10","notify_on_exit":true}`,
		},
	})
	if !strings.Contains(res.text, "session is shutting down") {
		t.Fatalf("expected shutting down error, got: %s", res.text)
	}

	// Verify no procs remain in registry or reserved slots
	app.bgMu.RLock()
	procsCount := len(app.bgProcs)
	reserved := app.bgReservedSlots
	app.bgMu.RUnlock()

	if procsCount != 0 {
		t.Errorf("expected 0 bgProcs, got %d", procsCount)
	}
	if reserved != 0 {
		t.Errorf("expected 0 reserved slots, got %d", reserved)
	}
}

func TestKillProcessCancelledGuaranteesAsyncOpCleanup(t *testing.T) {
	fake := newFakeExecutor()
	app := &App{
		Exec:    fake,
		Out:     io.Discard,
		Confirm: func(_, _, _ string, _ bool) bool { return true },
		Cfg:     config.DefaultConfig(),
	}
	op, _ := app.registerAsyncOp("run_background", "test")
	if op == nil {
		t.Fatal("failed to register async op")
	}

	entry := &bgEntry{
		id:           "bg1",
		pid:          101,
		pgid:         101,
		generation:   1,
		asyncOp:      op,
		notifyOnExit: true,
		tabStarted:   true,
	}
	app.bgMu.Lock()
	app.bgProcs = map[string]*bgEntry{"bg1": entry}
	app.bgMu.Unlock()

	// Cancelled context
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	res := app.handleToolCall(ctx, proxy.ToolCall{
		Function: proxy.FunctionCall{
			Name:      "kill_process",
			Arguments: `{"id":"bg1"}`,
		},
	})
	if !strings.Contains(res.text, "cancelled") {
		t.Fatalf("expected cancelled response, got: %s", res.text)
	}

	app.asyncMu.Lock()
	active := app.asyncActive
	app.asyncMu.Unlock()

	if active != 0 {
		t.Fatalf("asyncActive leaked: got %d, want 0 (J3 regression)", active)
	}
}

func TestSessionRotationStopsBackgroundProcs(t *testing.T) {
	fake := newFakeExecutor()
	app := &App{
		Exec:    fake,
		Out:     io.Discard,
		Confirm: func(_, _, _ string, _ bool) bool { return true },
		Cfg:     config.DefaultConfig(),
		Client:  newTestClient("http://unused.invalid"),
	}

	done := make(chan struct{})
	close(done)
	entry := &bgEntry{
		id:         "bg1",
		pid:        101,
		pgid:       101,
		generation: 0,
		done:       done,
		tabStarted: true,
	}
	app.bgMu.Lock()
	app.bgProcs = map[string]*bgEntry{"bg1": entry}
	oldGen := app.bgSessionGen
	app.bgMu.Unlock()

	app.NewConversationTransition("new-chat-1")

	app.bgMu.RLock()
	procs := len(app.bgProcs)
	newGen := app.bgSessionGen
	app.bgMu.RUnlock()

	if procs != 0 {
		t.Errorf("expected 0 bgProcs after NewConversationTransition, got %d (J8)", procs)
	}
	if newGen <= oldGen {
		t.Errorf("expected bgSessionGen to advance, old=%d new=%d (J8)", oldGen, newGen)
	}
}

func TestKillProcessEmitsAsyncJobDoneMsg(t *testing.T) {
	fake := &aliveExecutorImpl{fakeExecutor: newFakeExecutor()}
	col := &collectEvents{}
	app := &App{
		Exec:      fake,
		Out:       io.Discard,
		Confirm:   func(_, _, _ string, _ bool) bool { return true },
		Cfg:       config.DefaultConfig(),
		EventSink: col.sink,
	}

	entry := &bgEntry{
		id:           "bg1",
		pid:          101,
		pgid:         101,
		generation:   1,
		tabStarted:   true,
		toolName:     "run_background",
		label:        "test-tab",
		originChatID: "chat-1",
	}
	app.bgMu.Lock()
	app.bgProcs = map[string]*bgEntry{"bg1": entry}
	app.bgMu.Unlock()

	res := app.handleToolCall(context.Background(), proxy.ToolCall{
		Function: proxy.FunctionCall{
			Name:      "kill_process",
			Arguments: `{"id":"bg1"}`,
		},
	})
	if !strings.Contains(res.text, "SIGKILL") && !strings.Contains(res.text, "terminated") {
		t.Fatalf("unexpected kill result: %s", res.text)
	}

	var doneMsg *AsyncJobDoneMsg
	for _, ev := range col.snapshot() {
		if m, ok := ev.(AsyncJobDoneMsg); ok && m.OpID == "job-bg1" {
			doneMsg = &m
			break
		}
	}
	if doneMsg == nil {
		t.Fatal("AsyncJobDoneMsg was not emitted on kill_process (T7 regression)")
	}
	if doneMsg.Err == "" {
		t.Error("AsyncJobDoneMsg should carry non-empty Err on kill (T7 regression)")
	}
}

func TestReadProcessLogDetachedPgidZero(t *testing.T) {
	fake := newFakeExecutor()
	app := &App{
		Exec:    fake,
		Out:     io.Discard,
		Confirm: func(_, _, _ string, _ bool) bool { return true },
		Cfg:     config.DefaultConfig(),
	}

	rec := &DetachedExecRecord{
		ID:          "bg1",
		ExecID:      "e-123",
		Incarnation: "1",
		State:       "running",
	}
	entry := &bgEntry{
		id:           "bg1",
		pid:          0,
		pgid:         0,
		generation:   1,
		toolName:     "run_shell",
		label:        "detached-test",
		detachedExec: rec,
	}
	app.bgMu.Lock()
	app.bgProcs = map[string]*bgEntry{"bg1": entry}
	app.bgMu.Unlock()

	res := app.handleToolCall(context.Background(), proxy.ToolCall{
		Function: proxy.FunctionCall{
			Name:      "read_process_log",
			Arguments: `{"id":"bg1"}`,
		},
	})
	// With fakeExecutor not implementing DetachedExecer, it falls through without panicking or falsely probing pgid 0
	if strings.Contains(res.text, "process lost") {
		t.Fatalf("unexpected process lost: %s", res.text)
	}
}
