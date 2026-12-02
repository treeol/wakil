package hisn

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/sandbox"
)

// The never-exit-line shape: the supervisor accepts an exec but never sends
// the exit line (fake "__noexit") and drops it from the live set — as if it
// had lost track of the exec. Neither the caller context nor the session
// context ever fires. Before the liveness watchdog, Wait blocked forever
// here (the 7-minute goroutine dump's shape); after Block 1 Wait must
// return Lost without ever signalling a live process: the watchdog's
// sessioninfo probe sees the absence, re-checks the latch, and gives up
// the wait by closing only the exec connection.
// Three execs run concurrently — two healthy ones and one wedged — like the
// dump's shape; the healthy ones must be unaffected.
//
// Limitation (R1 #6): the fake models the protocol, not hisn's
// close-cancels semantics; no real-hisn test is added in Block 1.
// A supervisor stuck in hisn's drive loop keeps its exec_table entry and
// would still report the exec as live; that shape is the named residual
// risk and is not exercised here.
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

// Liveness, stated as tests: a silent-but-live exec is NOT stopped across
// several idle intervals. The watchdog probes hisn (sessioninfo) and finds
// the exec registered as live, so it keeps waiting — without limit, and
// without ever signalling. The exec then exits with its real status.
func TestCtlWaitIdleSilentLiveExecNotStopped(t *testing.T) {
	b, fe := openFake(t)
	b.waitIdle = 200 * time.Millisecond
	if err := b.Start(ctxT(t), sandbox.Session{ID: "ws", HostCwd: fe.cwd}); err != nil {
		t.Fatal(err)
	}
	h, err := b.Exec(context.Background(), sandbox.ExecSpec{
		Argv: []string{"sh", "-c", "sleep 1; exit 7"}, // silent, several idle intervals
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan sandbox.ExitInfo, 1)
	go func() { i, _ := h.Wait(); done <- i }()
	select {
	case info := <-done:
		if info.Lost || info.Code != 7 {
			t.Fatalf("silent live exec = %+v, want its real exit 7 (never a watchdog kill)", info)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("silent live exec did not finish")
	}
}

// An interactive exec (stdin pipe open, no output) stays alive across
// several idle intervals: no signal is sent by the watchdog (the fake would
// deliver it; the exec ignores nothing — it is reaped only by the caller's
// own cancel, with the real TERM status).
func TestCtlWaitIdleInteractiveLiveExecStays(t *testing.T) {
	b, fe := openFake(t)
	b.waitIdle = 200 * time.Millisecond
	if err := b.Start(ctxT(t), sandbox.Session{ID: "wint", HostCwd: fe.cwd}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h, err := b.Exec(ctx, sandbox.ExecSpec{Argv: []string{"sleep", "60"}, Stdin: neverReader{held: make(chan struct{})}})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan sandbox.ExitInfo, 1)
	go func() { i, _ := h.Wait(); done <- i }()
	// Let several idle intervals pass with the pipe open and no output.
	time.Sleep(700 * time.Millisecond)
	select {
	case info := <-done:
		t.Fatalf("interactive exec finished early = %+v, want it to stay alive", info)
	default:
	}
	cancel()
	select {
	case info := <-done:
		if info.Lost || info.Code != 128+15 {
			t.Fatalf("interactive exec = %+v, want its real TERM status 143", info)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("interactive exec did not reap after cancel")
	}
}

// A probe failure (a hisn error reply E_INTERNAL) is "unknown", never
// death: the exec runs to its real exit, un-signalled. The fake fails
// every sessioninfo request after the session starts.
func TestCtlWaitIdleUnknownProbeNeverKills(t *testing.T) {
	b, fe := openFake(t)
	fe.setMode("sessioninfo-E_INTERNAL")
	b.waitIdle = 200 * time.Millisecond
	if err := b.Start(ctxT(t), sandbox.Session{ID: "wu", HostCwd: fe.cwd}); err != nil {
		t.Fatal(err)
	}
	h, err := b.Exec(context.Background(), sandbox.ExecSpec{
		Argv: []string{"sh", "-c", "sleep 1; exit 9"},
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan sandbox.ExitInfo, 1)
	go func() { i, _ := h.Wait(); done <- i }()
	select {
	case info := <-done:
		if info.Lost || info.Code != 9 {
			t.Fatalf("exec with failing probe = %+v, want its real exit 9 (unknown is not death)", info)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("exec with failing probe did not finish")
	}
	// The probe really ran and failed: a fresh sessioninfo request must
	// have landed in the fake's client record.
	data, err := os.ReadFile(filepath.Join(fe.rt(), "wu", "clients.jsonl"))
	if err != nil {
		t.Fatalf("no client record: %v", err)
	}
	if !strings.Contains(string(data), `"sessioninfo"`) {
		t.Fatalf("no sessioninfo probe reached the fake — the unknown path was never exercised:\n%s", data)
	}
}

// isProvablyOver: transitional and unknown session states and probe errors
// are never death.
func TestProveUnreachableTransitionalNotDeath(t *testing.T) {
	for _, st := range []string{"live", "creating", "stopping", "unknown-future-word", ""} {
		if isProvablyOver(st) {
			t.Errorf("isProvablyOver(%q) = true, want false", st)
		}
	}
	for _, st := range []string{"missing", "stopped", "crashed"} {
		if !isProvablyOver(st) {
			t.Errorf("isProvablyOver(%q) = false, want true", st)
		}
	}
}

// neverReader blocks instead of returning (0, nil) — a spin would be an
// io.Copy busy loop. It returns EOF only when the test closes held.
type neverReader struct {
	held chan struct{}
}

func (r neverReader) Read(p []byte) (int, error) {
	<-r.held
	return 0, nil
}
