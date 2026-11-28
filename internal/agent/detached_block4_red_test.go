package agent

// Red tests for §8.4 Block 4/5: minimum loop interval with backoff, gap
// streak cap, bounded fake calls.

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeClock is a step-driven clock: the gate blocks until the test
// advances it. No real sleeps; no auto-advance.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	deadline := c.Now().Add(d)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if !c.Now().Before(deadline) {
			return nil
		}
		time.Sleep(time.Millisecond)
	}
}

// A wait that returns instantly 1,000 times must not spawn 1,000 CLI
// calls: the 250ms gate throttles every re-spawn.
func TestBlock4_GateThrottlesInstantTimeouts(t *testing.T) {
	app, f := newDetachedApp(t)
	clk := &fakeClock{now: time.Now()}
	app.detachedNowFn = clk.Now
	app.detachedSleepFn = clk.Sleep
	// Script the fake to return an instant timeout forever.
	f.mu.Lock()
	f.execs["ex-1"] = &fakeExecState{ID: "ex-1", WaitMode: "cont"}
	f.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		_, _, _, err := app.detachedWaitLoop(wrapComposite(f, newFakeExecutor()), &bgEntry{id: "bg1", detachedExec: &DetachedExecRecord{ID: "bg1", ExecID: "ex-1", Incarnation: "1", Cursor: 100}}, context.Background(), time.Now(), 2*time.Second)
		done <- err
	}()
	// Advance the fake clock in a loop until the reaper exits. The
	// wait loop's `start` is real time (time.Now in the test), so it
	// runs until the real 2s bound elapses; the fake clock only throttles
	// the gate. Budget: 2s of test time, hundreds of gate ticks.
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		clk.Advance(260 * time.Millisecond)
		select {
		case <-done:
			calls := 0
			for _, c := range f.GetCalls() {
				if strings.HasPrefix(c, "wait ") {
					calls++
				}
			}
			if calls > 12 {
				t.Fatalf("wait calls = %d, want ≤12 (250ms gate)", calls)
			}
			return
		default:
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("wait loop did not exit within 6s")
}

// The fake record cap: 10,000 calls must trigger the cap, not grow
// without bound.
func TestBlock4_FakeRecordCapTriggers(t *testing.T) {
	f := newFakeDetachedExecer()
	func() {
		defer func() {
			r := recover()
			if r == nil {
				t.Fatal("cap did not trigger")
			}
		}()
		for i := 0; i <= fakeRecordCap; i++ {
			f.record(fmt.Sprintf("call-%d", i))
		}
	}()
	calls := f.GetCalls()
	if len(calls) != 10000 {
		t.Fatalf("calls = %d, want 10000 (cap)", len(calls))
	}
	if !f.capHit {
		t.Fatal("capHit not set")
	}
}
