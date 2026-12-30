package agent

// Live-tab tests for detached run_shell auto-backgrounding: pre-deadline
// output must seed the new tab, post-deadline output must stream into it
// with increasing revisions, and a tab must never be left running when
// the deadline races the process exit. Also covers the detached branch
// of checkBgShellLiveness used by the async heartbeat.

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/exec"
)

// detachedLiveComposite wraps the fake composite so a test can seed
// output on the minted exec at DetachedStart time, and so
// DetachedOutputWindow reports the true total stream length (the fake's
// non-rotated shape derives total from the returned window, which is
// wrong for negative tail offsets and limit-truncated probes).
type detachedLiveComposite struct {
	*composite
	preOutput string
}

var _ exec.DetachedExecer = (*detachedLiveComposite)(nil)

func (c *detachedLiveComposite) DetachedStart(ctx context.Context, argv []string) (string, string, error) {
	id, incarnation, err := c.composite.DetachedStart(ctx, argv)
	if err == nil && c.preOutput != "" {
		c.f.mutate(id, func(st *fakeExecState) {
			st.Output = c.preOutput
			st.WaitMode = "cont"
			st.Running = true
		})
	}
	return id, incarnation, err
}

func (c *detachedLiveComposite) DetachedOutputWindow(ctx context.Context, execID, incarnation string, offset, limit int64) (string, int64, int64, int64, bool, error) {
	data, next, base, total, rotated, err := c.composite.DetachedOutputWindow(ctx, execID, incarnation, offset, limit)
	if err != nil {
		return data, next, base, total, rotated, err
	}
	if st := c.f.state(execID); st != nil && !st.Rotated {
		total = int64(len(st.Output))
	}
	return data, next, base, total, rotated, err
}

// wrapDetachedLive replaces app's executor with a detachedLiveComposite.
func wrapDetachedLive(app *App, preOutput string) {
	comp, ok := app.Exec.(*composite)
	if !ok {
		return
	}
	app.Exec = &detachedLiveComposite{composite: comp, preOutput: preOutput}
}

// detachedLiveTabCollector records AsyncJob Start/Chunk/Done messages in
// arrival order. Safe for concurrent use by reaper goroutines.
type detachedLiveTabCollector struct {
	mu     sync.Mutex
	events []any
}

func (c *detachedLiveTabCollector) sink(msg any) {
	switch msg.(type) {
	case AsyncJobStartMsg, AsyncJobChunkMsg, AsyncJobDoneMsg:
	default:
		return
	}
	c.mu.Lock()
	c.events = append(c.events, msg)
	c.mu.Unlock()
}

func (c *detachedLiveTabCollector) snapshot() []any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]any(nil), c.events...)
}

// indexes returns the positions of the first Start, the first tail
// snapshot chunk with the given OpID containing want, and the first Done.
func (c *detachedLiveTabCollector) indexes(opID, want string) (startIdx, chunkIdx, doneIdx int, chunk AsyncJobChunkMsg) {
	startIdx, chunkIdx, doneIdx = -1, -1, -1
	for i, ev := range c.snapshot() {
		switch m := ev.(type) {
		case AsyncJobStartMsg:
			if m.OpID == opID && startIdx < 0 {
				startIdx = i
			}
		case AsyncJobChunkMsg:
			if m.OpID == opID && chunkIdx < 0 && strings.Contains(m.TailText, want) {
				chunkIdx = i
				chunk = m
			}
		case AsyncJobDoneMsg:
			if m.OpID == opID && doneIdx < 0 {
				doneIdx = i
			}
		}
	}
	return startIdx, chunkIdx, doneIdx, chunk
}

func (c *detachedLiveTabCollector) hasStartAndDone(opID string) (hasStart, hasDone bool) {
	for _, ev := range c.snapshot() {
		switch m := ev.(type) {
		case AsyncJobStartMsg:
			if m.OpID == opID {
				hasStart = true
			}
		case AsyncJobDoneMsg:
			if m.OpID == opID {
				hasDone = true
			}
		}
	}
	return hasStart, hasDone
}

func TestDetachedAutoBgLiveTabAndPreDeadlineOutput(t *testing.T) {
	app, f := newDetachedApp(t)
	t.Cleanup(func() { app.StopAllBackgroundProcs() })

	// shellDetachTimeout is the override field read by
	// App.shellDetachDuration in async_ops.go.
	app.shellDetachTimeout = 40 * time.Millisecond
	wrapDetachedLive(app, "pre-deadline line\n")

	col := &detachedLiveTabCollector{}
	app.EventSink = col.sink

	res := app.handleToolCall(context.Background(), detachedTC("run_shell", `{"command":"long-job"}`))
	if !strings.Contains(res.text, "id: bg1") {
		t.Fatalf("run_shell did not auto-background as bg1: %s", res.text)
	}

	deadline := time.Now().Add(2 * time.Second)
	var startIdx, chunkIdx int
	var firstChunk AsyncJobChunkMsg
	for time.Now().Before(deadline) {
		var doneIdx int
		startIdx, chunkIdx, doneIdx, firstChunk = col.indexes("job-bg1", "pre-deadline line")
		_ = doneIdx
		if startIdx >= 0 && chunkIdx >= 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if startIdx < 0 {
		t.Fatalf("no AsyncJobStartMsg for job-bg1; events=%v", col.snapshot())
	}
	if chunkIdx < 0 {
		t.Fatalf("no tail snapshot chunk with pre-deadline output; events=%v", col.snapshot())
	}
	if chunkIdx < startIdx {
		t.Errorf("pre-deadline chunk (index %d) arrived before Start (index %d)", chunkIdx, startIdx)
	}
	if !firstChunk.IsTailSnapshot {
		t.Errorf("first chunk IsTailSnapshot = false, want true: %+v", firstChunk)
	}

	// Post-deadline output streams into the tab with a higher revision.
	f.mutate("ex-1", func(st *fakeExecState) { st.Output += "post-deadline line\n" })
	app.bgMu.RLock()
	entry := app.bgProcs["bg1"]
	app.bgMu.RUnlock()
	if entry == nil {
		t.Fatal("no bg entry for bg1 after auto-background")
	}
	app.emitLiveJobTailSnapshot("bg1", entry)

	deadline = time.Now().Add(2 * time.Second)
	var laterChunk AsyncJobChunkMsg
	foundLater := false
	for time.Now().Before(deadline) {
		for _, ev := range col.snapshot() {
			m, ok := ev.(AsyncJobChunkMsg)
			if ok && m.OpID == "job-bg1" && m.Revision > firstChunk.Revision &&
				strings.Contains(m.TailText, "pre-deadline line") &&
				strings.Contains(m.TailText, "post-deadline line") {
				laterChunk = m
				foundLater = true
				break
			}
		}
		if foundLater {
			break
		}
		// The live-tail ticker may beat us to it; retry the snapshot.
		app.emitLiveJobTailSnapshot("bg1", entry)
		time.Sleep(10 * time.Millisecond)
	}
	if !foundLater {
		t.Fatalf("no post-deadline chunk with both lines at a higher revision; events=%v", col.snapshot())
	}
	if laterChunk.Revision <= firstChunk.Revision {
		t.Errorf("later chunk Revision = %d, want > %d", laterChunk.Revision, firstChunk.Revision)
	}

	// Finish the exec; the reaper must terminalize the tab.
	f.mutate("ex-1", func(st *fakeExecState) {
		st.Running = false
		st.WaitMode = "bind"
		st.ExitCode = 0
	})
	deadline = time.Now().Add(2 * time.Second)
	var doneIdx int
	for time.Now().Before(deadline) {
		_, _, doneIdx, _ = col.indexes("job-bg1", "")
		if doneIdx >= 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if doneIdx < 0 {
		t.Fatalf("no AsyncJobDoneMsg for job-bg1 after exit; events=%v", col.snapshot())
	}
}

func TestDetachedAutoBgDeadlineVsExitRace(t *testing.T) {
	for i := 0; i < 20; i++ {
		t.Run(fmt.Sprintf("iter-%02d", i), func(t *testing.T) {
			app, f := newDetachedApp(t)
			t.Cleanup(func() { app.StopAllBackgroundProcs() })
			app.shellDetachTimeout = 10 * time.Millisecond

			col := &detachedLiveTabCollector{}
			app.EventSink = col.sink

			// Complete ex-1 after 5-15ms, racing the 10ms deadline.
			delay := time.Duration(5+i%11) * time.Millisecond
			go func() {
				ctlDeadline := time.Now().Add(2 * time.Second)
				for f.state("ex-1") == nil && time.Now().Before(ctlDeadline) {
					time.Sleep(time.Millisecond)
				}
				time.Sleep(delay)
				f.mutate("ex-1", func(st *fakeExecState) {
					st.Running = false
					st.WaitMode = "bind"
					st.ExitCode = 0
				})
			}()

			_ = app.handleToolCall(context.Background(), detachedTC("run_shell", `{"command":"long-job"}`))

			// Whenever a Start was emitted, a Done must follow.
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				hasStart, hasDone := col.hasStartAndDone("job-bg1")
				if hasDone {
					break
				}
				if !hasStart && time.Since(deadline.Add(-2*time.Second)) > 400*time.Millisecond {
					break // finished inline; no tab was opened
				}
				time.Sleep(10 * time.Millisecond)
			}
			hasStart, hasDone := col.hasStartAndDone("job-bg1")
			if hasStart && !hasDone {
				t.Errorf("iter %d: AsyncJobStartMsg for job-bg1 emitted but no AsyncJobDoneMsg (stuck tab); events=%v", i, col.snapshot())
			}
		})
	}
}

func TestCheckBgShellLivenessDetached(t *testing.T) {
	app, f := newDetachedApp(t)
	wrapDetachedLive(app, "")

	f.mu.Lock()
	f.execs["ex-1"] = &fakeExecState{ID: "ex-1", Incarnation: "inc-1", Running: true, Output: ""}
	f.mu.Unlock()

	op := &asyncOp{id: "op-1", toolName: "run_shell"}
	entry := &bgEntry{
		id:           "bg1",
		logPath:      "",
		asyncOp:      op,
		detachedExec: &DetachedExecRecord{ID: "bg1", ExecID: "ex-1", Incarnation: "inc-1"},
	}
	app.bgMu.Lock()
	if app.bgProcs == nil {
		app.bgProcs = make(map[string]*bgEntry)
	}
	app.bgProcs["bg1"] = entry
	app.bgMu.Unlock()

	ctx := context.Background()

	// a) First call with 0 bytes.
	activity, stalled := app.checkBgShellLiveness(ctx, op)
	if activity != "0 B" || stalled {
		t.Errorf("a) got (%q, %v), want (%q, false)", activity, stalled, "0 B")
	}

	// b) Output grows to 2048 bytes.
	f.mutate("ex-1", func(st *fakeExecState) { st.Output += strings.Repeat("x", 2048) })
	activity, stalled = app.checkBgShellLiveness(ctx, op)
	if activity != "2.0 KB, growing" || stalled {
		t.Errorf("b) got (%q, %v), want (%q, false)", activity, stalled, "2.0 KB, growing")
	}

	// c) No new bytes: idle, not stalled.
	activity, stalled = app.checkBgShellLiveness(ctx, op)
	if !strings.Contains(activity, "2.0 KB, idle") || stalled {
		t.Errorf("c) got (%q, %v), want it to contain %q with stalled=false", activity, stalled, "2.0 KB, idle")
	}

	// d) Idle beyond the stall threshold while the process is alive.
	app.bgMu.Lock()
	entry.lastLogGrowth = time.Now().Add(-bgShellStallThreshold - 5*time.Second)
	app.bgMu.Unlock()
	activity, stalled = app.checkBgShellLiveness(ctx, op)
	if !strings.Contains(activity, "2.0 KB, idle") || !strings.Contains(activity, "process alive") || !stalled {
		t.Errorf("d) got (%q, %v), want it to contain %q and %q with stalled=true", activity, stalled, "2.0 KB, idle", "process alive")
	}

	// e) Process gone but op not terminal.
	f.mutate("ex-1", func(st *fakeExecState) { st.Running = false })
	activity, stalled = app.checkBgShellLiveness(ctx, op)
	if !strings.Contains(activity, "process gone, op stuck") || !stalled {
		t.Errorf("e) got (%q, %v), want it to contain %q with stalled=true", activity, stalled, "process gone, op stuck")
	}

	// f) Fallbacks: unmatched op, and an entry with neither log nor
	// detached exec, both report "no log".
	activity, stalled = app.checkBgShellLiveness(ctx, &asyncOp{id: "op-unmatched", toolName: "run_shell"})
	if activity != "no log" || stalled {
		t.Errorf("f) unmatched op: got (%q, %v), want (%q, false)", activity, stalled, "no log")
	}
	opBare := &asyncOp{id: "op-bare", toolName: "run_shell"}
	bare := &bgEntry{id: "bg2", logPath: "", asyncOp: opBare}
	app.bgMu.Lock()
	app.bgProcs["bg2"] = bare
	app.bgMu.Unlock()
	activity, stalled = app.checkBgShellLiveness(ctx, opBare)
	if activity != "no log" || stalled {
		t.Errorf("f) bare entry: got (%q, %v), want (%q, false)", activity, stalled, "no log")
	}
}
