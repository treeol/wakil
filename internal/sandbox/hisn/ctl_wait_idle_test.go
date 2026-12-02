package hisn

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/sandbox"
)

// The Step 2 wedge shape: the supervisor accepts an exec but never sends
// the exit line (fake "__noexit"), while neither the caller context nor
// the session context ever fires. Before the no-progress watchdog, Wait
// blocked forever here (the 7-minute goroutine dump); after step 3(b)
// Wait must stop the exec through TERM → KILL and report Lost.
// Three execs run concurrently — two healthy ones and one wedged — like
// the dump's shape; the healthy ones must be unaffected.
func TestCtlWaitIdleWithoutExitReturnsLost(t *testing.T) {
	b, fe := openFake(t)
	b.waitIdle = 200 * time.Millisecond
	if err := b.Start(ctxT(t), sandbox.Session{ID: "wi", HostCwd: fe.cwd}); err != nil {
		t.Fatal(err)
	}
	// No deadline on purpose: the dump's callers never had a ctx that
	// fired, which is exactly the hole this fixes.
	var wg sync.WaitGroup
	results := make([]sandbox.ExitInfo, 3)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			argv := []string{"sh", "-c", "echo quick; exit 3"}
			if i == 1 {
				argv = []string{"__noexit", "sleep", "60"}
			}
			h, err := b.Exec(context.Background(), sandbox.ExecSpec{Argv: argv})
			if err != nil {
				t.Errorf("exec %v: %v", argv, err)
				return
			}
			info, err := h.Wait()
			if err != nil {
				t.Errorf("wait %v: %v", argv, err)
				return
			}
			results[i] = info
		}(i)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("Wait blocked for 15s on an exec whose supervisor never sends the exit line (wedge)")
	}
	for i, info := range results {
		if i == 1 {
			if !info.Lost {
				t.Fatalf("wedged exec = %+v, want Lost", info)
			}
		} else if info.Lost || info.Code != 3 {
			t.Fatalf("healthy exec %d = %+v, want code 3", i, info)
		}
	}
}

// The watchdog must never kill a legitimate exec that is still making
// progress: output flows the whole time, so the idle timer never fires
// and the final exit status is preserved exactly. Gaps are kept at
// 1/10th of the budget so CI scheduling under -race cannot flake it.
func TestCtlWaitIdleProductiveExecNotKilled(t *testing.T) {
	b, fe := openFake(t)
	b.waitIdle = 500 * time.Millisecond
	if err := b.Start(ctxT(t), sandbox.Session{ID: "wp", HostCwd: fe.cwd}); err != nil {
		t.Fatal(err)
	}
	h, err := b.Exec(context.Background(), sandbox.ExecSpec{
		Argv: []string{"sh", "-c", `for i in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15; do echo tick-$i; sleep 0.05; done; exit 42`},
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan sandbox.ExitInfo, 1)
	go func() { i, _ := h.Wait(); done <- i }()
	select {
	case info := <-done:
		if info.Lost || info.Code != 42 {
			t.Fatalf("productive exec = %+v, want code 42 (not killed, not lost)", info)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("productive exec did not finish")
	}
}

// The chosen policy, stated as a test: a silent exec that outlives the
// idle budget IS stopped by the watchdog (the brief's deliberate bound —
// silence indistinguishable from the wedge). The outcome is the real
// TERM status from the supervisor (or Lost if it never delivers one),
// and the stop is diagnosed. A caller that needs a silent long exec
// passes its own context deadline and lets watchCancel own the stop.
func TestCtlWaitIdleSilentExecStoppedAfterBudget(t *testing.T) {
	b, fe := openFake(t)
	b.waitIdle = 200 * time.Millisecond
	if err := b.Start(ctxT(t), sandbox.Session{ID: "ws", HostCwd: fe.cwd}); err != nil {
		t.Fatal(err)
	}
	h, err := b.Exec(context.Background(), sandbox.ExecSpec{
		Argv: []string{"sleep", "60"}, // silent, far beyond the budget
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan sandbox.ExitInfo, 1)
	go func() { i, _ := h.Wait(); done <- i }()
	select {
	case info := <-done:
		if !info.Lost && info.Code != 128+15 && info.Code != 128+9 {
			t.Fatalf("silent exec = %+v, want the watchdog stop (TERM 143/KILL 137 or Lost)", info)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("silent exec was not stopped after the idle budget")
	}
}
