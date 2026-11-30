package agent

// Fake detached executor for the Block 1/2/3 agent tests: embeds the
// shared *fakeExecutor (full Executor surface) and adds the
// exec.DetachedExecer methods with scripted 0.6.7 shapes. Every call is
// recorded so a test can assert what would reach hisn.

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/treeol/wakil/internal/exec"
)

// fakeDetachedExecer is the scripted DetachedExecer state. One per test.
// fakeRecordCap is the hard cap on recorded fake calls (Block 4): a
// tight loop would otherwise grow the slice without bound — the §7.1
// runaway shape. Exceeding it fails the test immediately.
const fakeRecordCap = 10000

type fakeDetachedExecer struct {
	mu        sync.Mutex
	cursor    int64
	nextID    int
	execs     map[string]*fakeExecState
	calls     []string
	capHit    bool
	sessionID string
}

type fakeExecState struct {
	ID          string
	Incarnation string
	Command     string
	Running     bool
	ExitCode    int
	Output      string
	Signals     []string
	StartErr    error
	StatusErr   error
	WaitMode    string // "bind" (immediate bound exit), "cont" (timeout slices)
	WaitErr     error
	SessionGone bool
	// RotatedBase/Total/Rotated script the kept-window reply: when
	// Rotated is set the output is the kept window [Base, Total) of a
	// larger stream, and a read below Base is answered with the window.
	RotatedBase  int64
	RotatedTotal int64
	Rotated      bool
}

func newFakeDetachedExecer() *fakeDetachedExecer {
	return &fakeDetachedExecer{cursor: 100, execs: map[string]*fakeExecState{}}
}

func (f *fakeDetachedExecer) record(call string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) >= fakeRecordCap {
		f.capHit = true
		panic("fake record cap hit: probable tight loop")
	}
	f.calls = append(f.calls, call)
}

func (f *fakeDetachedExecer) GetCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// state returns a snapshot COPY of the exec state so callers never race
// with the reaper goroutines that read/write the live state.
func (f *fakeDetachedExecer) state(id string) *fakeExecState {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := f.execs[id]
	if st == nil {
		return nil
	}
	cp := *st
	cp.Signals = append([]string(nil), st.Signals...)
	return &cp
}

// mutate runs fn on the live state under the mutex (the only way tests
// should change a state once a reaper may be reading it).
func (f *fakeDetachedExecer) mutate(id string, fn func(*fakeExecState)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if st := f.execs[id]; st != nil {
		fn(st)
	}
}

// signals returns the recorded signals for exec id.
func (f *fakeDetachedExecer) signals(id string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.execs[id].Signals...)
}

// composite wraps a *fakeExecutor and the scripted state into an Executor
// that also satisfies exec.DetachedExecer. The agent type-asserts for the
// capability, so embedding the base gives both.
type composite struct {
	*fakeExecutor
	f *fakeDetachedExecer
}

var _ exec.DetachedExecer = (*composite)(nil)
var _ exec.Executor = (*composite)(nil)

func wrapComposite(f *fakeDetachedExecer, base *fakeExecutor) *composite {
	return &composite{fakeExecutor: base, f: f}
}

func (c *composite) DetachedJournalCursor(ctx context.Context) (int64, error) {
	c.f.record("journal-cursor")
	return c.f.cursor, nil
}

func (c *composite) DetachedStart(ctx context.Context, argv []string) (string, string, error) {
	c.f.record("start " + strings.Join(argv, " "))
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	if c.f.nextID == 0 {
		c.f.nextID = 1
	}
	// A pre-registered script for the id we are about to mint wins
	// (tests script the wait before the handler starts the exec).
	if pre, ok := c.f.execs[fmt.Sprintf("ex-%d", c.f.nextID)]; ok {
		id := pre.ID
		c.f.nextID++
		return id, pre.Incarnation, pre.StartErr
	}
	id := fmt.Sprintf("ex-%d", c.f.nextID)
	c.f.nextID++
	st := &fakeExecState{ID: id, Incarnation: "1", Command: strings.Join(argv, " "), Running: true}
	c.f.execs[id] = st
	return id, "1", st.StartErr
}

func (c *composite) DetachedStatus(ctx context.Context, execID, incarnation string) (bool, int, error) {
	c.f.record("status " + execID)
	st := c.f.state(execID)
	if st == nil {
		return false, 0, fmt.Errorf("no such exec")
	}
	if st.StatusErr != nil {
		return false, 0, st.StatusErr
	}
	if st.SessionGone {
		return false, 0, fmt.Errorf("hisn: exec %q or its session is gone", execID)
	}
	return st.Running, st.ExitCode, nil
}

func (c *composite) DetachedOutput(ctx context.Context, execID, incarnation string, offset, limit int64) (string, int64, error) {
	c.f.record("output " + execID)
	st := c.f.state(execID)
	if st == nil {
		return "", 0, fmt.Errorf("no such exec")
	}
	out := st.Output
	if offset > 0 && int(offset) < len(out) {
		out = out[offset:]
	}
	if limit > 0 && int64(len(out)) > limit {
		out = out[:limit]
	}
	return out, offset + int64(len(out)), nil
}

func (c *composite) DetachedOutputWindow(ctx context.Context, execID, incarnation string, offset, limit int64) (string, int64, int64, int64, bool, error) {
	c.f.record("output " + execID)
	st := c.f.state(execID)
	if st == nil {
		return "", 0, 0, 0, false, fmt.Errorf("no such exec")
	}
	if st.Rotated {
		// Kept-window shape: out holds the window [Base, Total); a read
		// below Base is answered with the window start, rotatedAway set.
		base, total := st.RotatedBase, st.RotatedTotal
		if total == 0 {
			total = base + int64(len(st.Output))
		}
		start := offset
		rotated := false
		if start < base {
			start = base
			rotated = true
		}
		rel := start - base
		out := ""
		if rel < int64(len(st.Output)) {
			out = st.Output[rel:]
		}
		if limit > 0 && int64(len(out)) > limit {
			out = out[:limit]
		}
		return out, start + int64(len(out)), base, total, rotated, nil
	}
	data, next, err := c.DetachedOutput(ctx, execID, incarnation, offset, limit)
	return data, next, 0, next, false, err
}

func (c *composite) DetachedSignal(ctx context.Context, execID, incarnation, signal string) error {
	c.f.record("signal " + execID + " " + signal)
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	if st := c.f.execs[execID]; st != nil {
		st.Signals = append(st.Signals, signal)
		st.Running = false
		st.ExitCode = 143
	}
	return nil
}

func (c *composite) DetachedWait(ctx context.Context, execID, incarnation string, cursor int64, waitSecs int) (int, int64, error) {
	c.f.record("wait " + execID)
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	st := c.f.execs[execID]
	if st != nil && st.WaitMode == "bind" {
		st.Running = false
		return st.ExitCode, cursor + 1, nil
	}
	if st != nil && st.WaitErr != nil {
		return 0, cursor, st.WaitErr
	}
	return 0, cursor + 1, fmt.Errorf("hisn: journal wait timed out (cursor %d)", cursor)
}

func (c *composite) DetachedSessionID() string {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	return c.f.sessionID
}

func (c *composite) BindChat(ctx context.Context, chatID string) error { return nil }

func (c *composite) ResetSandbox(ctx context.Context) error { return nil }
