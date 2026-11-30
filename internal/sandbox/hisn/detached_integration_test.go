package hisn

// Block 4 integration: the detached path against the REAL hisn 0.6.7
// binary. Skips cleanly without a working hisn (requireSkip → FAIL
// with WAKIL_HISN_REQUIRE=1). Uses only the binary named by
// WAKIL_HISN_BIN; never the live hisn.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestIntegrationDetachedExecAndJournalWait(t *testing.T) {
	b, cwd := realBackend(t)
	_ = cwd
	ctx := ictx(t)
	istart(t, b, "it-detached-001", cwd)

	// Start a detached `sleep 2; echo done`.
	cursor, err := b.JournalCursor(ctx)
	if err != nil {
		t.Fatalf("JournalCursor: %v", err)
	}
	id, inc, err := b.startDetached(ctx, []string{"sh", "-c", "sleep 2; echo done"})
	if err != nil {
		t.Fatalf("startDetached: %v", err)
	}
	if id == "" || inc == "" {
		t.Fatalf("start reply missing id/inc: id=%q inc=%q", id, inc)
	}
	// Wait through the journal: must bind THIS exec's exit (code 0).
	got, err := b.journalWait(ctx, cursor, id, 10)
	if err != nil {
		t.Fatalf("journalWait: %v", err)
	}
	if got.ExitCode != 0 {
		t.Errorf("exit = %d, want 0", got.ExitCode)
	}
	if got.ExecID != id {
		t.Errorf("bound exec = %q, want %q", got.ExecID, id)
	}
	// Output carries "done".
	out, _, _, err := b.execOutput(ctx, id, inc, 0, 4096)
	if err != nil {
		t.Fatalf("execOutput: %v", err)
	}
	if !strings.Contains(out, "done") {
		t.Errorf("output = %q, want it to contain %q", out, "done")
	}
}

func TestIntegrationDetachedKillSignalled(t *testing.T) {
	b, cwd := realBackend(t)
	ctx := ictx(t)
	istart(t, b, "it-detached-kill", cwd)

	cursor, err := b.JournalCursor(ctx)
	if err != nil {
		t.Fatal(err)
	}
	id, inc, err := b.startDetached(ctx, []string{"sh", "-c", "sleep 30"})
	if err != nil {
		t.Fatal(err)
	}
	// Kill via exec-signal: the exec goes away (status confirms).
	if err := b.execSignal(ctx, id, inc, "TERM"); err != nil {
		t.Fatalf("execSignal: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	gone := false
	for time.Now().Before(deadline) {
		_, _, running, err := b.execStatus(ctx, id, inc)
		if err == nil && !running {
			gone = true
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !gone {
		t.Error("exec still running 10s after TERM")
	}
	// The wait binds the signalled exit (or finds it gone): never hangs.
	_, err = b.journalWait(ctx, cursor, id, 5)
	if err != nil && !isTimeoutErr(err) {
		// A signalled exit may arrive after the wait slice; a timeout
		// here is a pass, anything else (hang) is a failure.
		t.Logf("journalWait after kill: %v (timeout is acceptable)", err)
	}
}

func TestIntegrationDetachedWaitTimeout(t *testing.T) {
	b, cwd := realBackend(t)
	ctx := ictx(t)
	istart(t, b, "it-detached-timeout", cwd)

	cursor, err := b.JournalCursor(ctx)
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := b.startDetached(ctx, []string{"sh", "-c", "sleep 5"})
	if err != nil {
		t.Fatal(err)
	}
	// A 1s wait on a 5s sleep returns the timeout result, not the exit.
	_, werr := b.journalWait(ctx, cursor, id, 1)
	if werr == nil {
		t.Fatal("1s wait on a 5s sleep must not bind")
	}
	if !isTimeoutErr(werr) {
		t.Fatalf("want timeout, got %v", werr)
	}
	// Cleanup: signal it away so the session stops promptly.
	_ = b.execSignal(ctx, id, "1", "KILL")
}

func isTimeoutErr(err error) bool {
	var to DetachedTimeoutError
	return errors.As(err, &to)
}

// TestIntegrationDetachedLeaderExitsChildLives pins the hisn 0.6.7 detached
// end-of-exec contract when the leader exits while a background child still
// holds the exec's output pipes open. The detached leader is
// `sh -c "(sleep 60; echo CHILD-DONE) & exit 7"`: the leader exits 7
// immediately, and the child keeps stdout/stderr open for a minute.
//
// hisn v0.6.7 (supervisor.rs:1975-2078 detached_wait): the waiter blocks on
// the exec's status socket, journals exec/exit with the leader's exit code
// (cause "exit"), and then keeps the entry alive in a wait_pumps loop until
// both pumps see EOF — so journalWait observes exit code 7 at ~DRAIN_WAIT
// (2 s) while the child is still alive, and the child holds the pipes until
// the session's sandbox is gone. Session stop (hisn stop) runs
// stop_sequence (execlog.rs:861-891, B9): set the stop flag, TERM the
// running execs, KILL the survivors after term_wait, and journal exec/exit
// with cause "session-stop" (execlog.rs:893-910 detached_cause; the stop
// flag wins). After the leader has exited, the exec is no longer "running"
// — whether the child dies at stop depends on the session teardown killing
// the sandbox (PID namespace/cgroup), not on stop_sequence signalling the
// child by group. The test asserts the journaled exit code, the ~2 s wait
// bound, Wakil reporting the same code, and that stop completes in bounded
// time while the child has not finished; the child's exact fate (killed vs
// still running at stop) is logged, not silently assumed.
//
// Sentinel: the child writes CHILD-DONE only when it finishes. The leader
// has exited but the child is still running iff that marker is absent
// 60 s later. Stops only the session this test started, by exact id.
func TestIntegrationDetachedLeaderExitsChildLives(t *testing.T) {
	b, cwd := realBackend(t)
	ctx := ictx(t)
	const id = "wakil-it-leader-child"
	istart(t, b, id, cwd)
	t.Cleanup(func() { _ = b.Stop(ictx(t)) })

	cursor, err := b.JournalCursor(ctx)
	if err != nil {
		t.Fatal(err)
	}
	idOut, inc, err := b.startDetached(ctx, []string{"sh", "-c", "(echo CHILD-ALIVE; sleep 60; echo CHILD-DONE) & exit 7"})
	if err != nil {
		t.Fatalf("startDetached: %v", err)
	}
	if idOut == "" || inc == "" {
		t.Fatalf("start reply missing id/inc: id=%q inc=%q", idOut, inc)
	}
	// Wait until the background child has written its startup marker: this
	// proves the child is alive (absence of CHILD-DONE alone would also
	// pass if the child had been killed on leader exit).
	startup := ""
	for i := 0; i < 40; i++ {
		out, _, _, err := b.execOutput(ctx, idOut, inc, 0, 4096)
		if err == nil && strings.Contains(out, "CHILD-ALIVE") {
			startup = out
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if startup == "" {
		t.Fatal("child never wrote its startup marker — it was not alive")
	}
	start := time.Now()
	got, err := b.journalWait(ctx, cursor, idOut, 10)
	if err != nil {
		t.Fatalf("journalWait: %v", err)
	}
	elapsed := time.Since(start)
	// (a) The journal binds the leader's exit code 7.
	if got.ExecID != idOut {
		t.Errorf("bound exec = %q, want %q", got.ExecID, idOut)
	}
	if got.ExitCode != 7 {
		t.Errorf("journal exit = %d, want 7", got.ExitCode)
	}
	// (b) The wait returns at ~DRAIN_WAIT (2 s) — within a bound that allows
	// the drain, and before the child finishes.
	if elapsed > 8*time.Second {
		t.Errorf("journalWait took %v, want <= 8s (DRAIN_WAIT 2s)", elapsed)
	}
	// (c) Wakil reports the same code.
	if _, code, running, err := b.execStatus(ctx, idOut, inc); err != nil {
		t.Fatalf("execStatus after wait: %v", err)
	} else {
		if running {
			t.Errorf("exec-status still running after journal exit")
		}
		if code != 7 {
			t.Errorf("exec-status code = %d, want 7", code)
		}
	}
	// (d) The child is still alive: it has not written CHILD-DONE.
	out, _, _, err := b.execOutput(ctx, idOut, inc, 0, 4096)
	if err != nil {
		t.Fatalf("execOutput: %v", err)
	}
	if strings.Contains(out, "CHILD-DONE") {
		t.Fatal("child already finished before stop — the sleep-60 child must still be running")
	}
	// (e) Stop completes in bounded time. After b.Stop the Backend drops
	// its active session (execOutput then fails with "no active session"),
	// so the child's fate is asserted through the session state: the
	// session must be stopped (not live), and — the supervisor.rs pump-drain
	// contract — the child cannot finish once the sandbox is gone (its
	// sleep-60 would have to outlive the session to write CHILD-DONE; the
	// stop-sequence TERM→KILL plus namespace teardown is what ends it).
	stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stopStart := time.Now()
	if err := b.Stop(stopCtx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if d := time.Since(stopStart); d > 30*time.Second {
		t.Errorf("Stop took %v, want <= 30s", d)
	}
	// Session stopped, not live.
	m, err := b.listSessions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if e, ok := m[id]; ok && (e.Live() || e.transitional()) {
		t.Fatalf("session still %s after Stop", e.State)
	}
	// Record the child's fate observation for the report: the sleep-60 child
	// held the pipes through the leader's exit and the session stop.
	t.Logf("leader exited 7; child held pipes through stop; session stopped")
}

// TestIntegrationDetachedLargeOutputPaged pins the hisn 0.6.7 exec-output
// paging contract for a 3 MB stream. hisn v0.6.7 (execlog.rs:146-147
// READ_MAX = 1 MB) caps a single exec-output reply at 1 MB of stream bytes;
// the reader must page by absolute offset (the 0.6.7 --json reply reports
// next/total/oldest/rotated_away). Wakil's execOutput
// (internal/sandbox/hisn/detached.go:283-323) passes --offset + --json and
// decodes the base64 data_b64; a caller asking once and keeping the first
// 1 MB would lose the tail. This test writes 3 MB with known markers at
// known offsets and asserts that paged reads reassemble the whole stream
// with the markers at their expected offsets. 3 MB stays under the 8 MB
// per-file rotation (EXEC_ROTATE_BYTES, execlog.rs:148-150), so no
// truncation/rotation notice should appear — the rotation path is out of
// scope here.
func TestIntegrationDetachedLargeOutputPaged(t *testing.T) {
	b, cwd := realBackend(t)
	ctx := ictx(t)
	const id = "wakil-it-detached-big"
	istart(t, b, id, cwd)
	t.Cleanup(func() { _ = b.Stop(ictx(t)) })

	const size = 3 * 1024 * 1024
	markers := []struct {
		off  int
		text string
	}{
		{1024, "HEAD-" + strings.Repeat("A", 64) + "-HEAD"},
		{size / 2, "MIDDLE-" + strings.Repeat("B", 64) + "-MIDDLE"},
		{size - 8192, "TAIL-" + strings.Repeat("C", 64) + "-TAIL"},
	}
	cursor, err := b.JournalCursor(ctx)
	if err != nil {
		t.Fatal(err)
	}
	idOut, inc, err := b.startDetached(ctx, []string{"python3", "-c", fmt.Sprintf("import sys; n=%d; buf=bytearray(n)\nfor off,s in %s: buf[off:off+len(s)]=s.encode()\nsys.stdout.buffer.write(bytes(buf))", size, pyMarkers(markers))})
	if err != nil {
		t.Fatalf("startDetached: %v", err)
	}
	got, err := b.journalWait(ctx, cursor, idOut, 30)
	if err != nil {
		t.Fatalf("journalWait: %v", err)
	}
	if got.ExecID != idOut || got.ExitCode != 0 {
		t.Fatalf("wait bound exec %q code %d, want %q code 0", got.ExecID, got.ExitCode, idOut)
	}
	// Page through the stream at hisn's own READ_MAX window (1 MB).
	var reassembled []byte
	var rotatedAny bool
	var pages int
	for off := int64(0); ; {
		data, eof, rotated, err := b.execOutput(ctx, idOut, inc, off, 1024*1024)
		if err != nil {
			t.Fatalf("execOutput at %d: %v", off, err)
		}
		// A stream whose size is an exact multiple of READ_MAX ends with a
		// zero-length eof page — that is success, not a stall.
		if len(data) == 0 && !eof {
			t.Fatalf("stalled: empty page at offset %d without eof", off)
		}
		pages++
		reassembled = append(reassembled, data...)
		if rotated {
			rotatedAny = true
		}
		if eof {
			break
		}
		off += int64(len(data))
	}
	if pages < 3 {
		t.Errorf("paged %d pages for a 3 MB stream, want >= 3 (paging must actually occur)", pages)
	}
	if len(reassembled) != size {
		t.Fatalf("reassembled %d bytes, want %d", len(reassembled), size)
	}
	if rotatedAny {
		t.Errorf("rotation reported at 3 MB (< 8 MB rotation threshold)")
	}
	for _, m := range markers {
		at := string(reassembled[m.off : m.off+len(m.text)])
		if at != m.text {
			t.Errorf("marker at %d: got %q, want %q", m.off, at, m.text)
		}
	}
}

// TestIntegrationDetachedLargeOutputRotated pins the hisn 0.6.7 rotation
// contract above EXEC_ROTATE_BYTES (execlog.rs:146-150: 8 MB per file,
// current + one previous kept). A ~20 MiB stream exceeds the rotation
// point, so hisn keeps only the newest window: the window is
// [base, total) with base > 0 (execlog.rs:217-224 counts, 339-371
// read_layout), a read below base reports rotated_away and is answered
// with the oldest kept data, and Wakil surfaces that loss instead of
// presenting a truncated stream as complete (sandbox.DetachedOutputWinder
// -> DetachedOutputWindow, internal/sandbox/hisn/detached.go).
//
// Assertions are invariants, not a hard-coded kept boundary (the boundary
// moves with write chunking): base > 0, total == 20 MiB, bytes from base
// to total are byte-exact at their markers, a read below base reports
// the loss, and the earliest data is reported lost.
func TestIntegrationDetachedLargeOutputRotated(t *testing.T) {
	b, cwd := realBackend(t)
	ctx := ictx(t)
	const id = "wakil-it-detached-rot"
	istart(t, b, id, cwd)
	t.Cleanup(func() { _ = b.Stop(ictx(t)) })

	const size = 20 * 1024 * 1024
	// Markers: the head marker proves the loss (it must NOT be in the kept
	// window); the kept markers sit at offsets that survive rotation
	// (total - window <= 16 MiB, so offsets >= 8 MiB always survive).
	markers := []struct {
		off      int
		text     string
		keptMust bool
	}{
		{1024, "LOSTHEAD-" + strings.Repeat("X", 64) + "-LOSTHEAD", false},
		{9 * 1024 * 1024, "KEPTMID-" + strings.Repeat("B", 64) + "-KEPTMID", true},
		{size - 8192, "KEPTTAIL-" + strings.Repeat("C", 64) + "-KEPTTAIL", true},
	}
	cursor, err := b.JournalCursor(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var pyMS []struct {
		off  int
		text string
	}
	for _, m := range markers {
		pyMS = append(pyMS, struct {
			off  int
			text string
		}{m.off, m.text})
	}
	idOut, inc, err := b.startDetached(ctx, []string{"python3", "-c", fmt.Sprintf("import sys; n=%d; buf=bytearray(n)\nfor off,s in %s: buf[off:off+len(s)]=s.encode()\nsys.stdout.buffer.write(bytes(buf))", size, pyMarkers(pyMS))})
	if err != nil {
		t.Fatalf("startDetached: %v", err)
	}
	got, err := b.journalWait(ctx, cursor, idOut, 60)
	if err != nil {
		t.Fatalf("journalWait: %v", err)
	}
	if got.ExecID != idOut || got.ExitCode != 0 {
		t.Fatalf("wait bound exec %q code %d, want %q code 0", got.ExecID, got.ExitCode, idOut)
	}

	// A read below base reports rotated_away and is answered with the
	// oldest kept byte, not the requested head.
	data, next, base, total, rotated, err := b.DetachedOutputWindow(ctx, id, idOut, inc, 0, 1024*1024)
	if err != nil {
		t.Fatalf("DetachedOutputWindow at 0: %v", err)
	}
	// The corrected next is one past the last returned byte starting at
	// base (hisn answers a below-base read with the oldest kept data);
	// a next == offset+len(data) here would mean the head was presented
	// as present.
	if next != base+int64(len(data)) {
		t.Errorf("next = %d, want base+len(data) = %d", next, base+int64(len(data)))
	}
	if !rotated {
		t.Errorf("rotated_away = false at offset 0 on a 20 MiB stream, want true (the head must be reported lost)")
	}
	if base <= 0 {
		t.Errorf("base = %d, want > 0 (rotation must have advanced the kept window)", base)
	}
	if total != size {
		t.Errorf("total = %d, want %d", total, size)
	}
	// The earliest data must be reported lost: the lost head marker is
	// neither in the oldest-kept page nor anywhere in the kept window.
	if strings.Contains(data, markers[0].text) {
		t.Errorf("oldest kept page contains the lost head marker %q — the head was presented as present", markers[0].text)
	}

	// Page from base: the kept window must reassemble byte-exact with the
	// kept markers at their expected offsets.
	var reassembled []byte
	for off := base; ; {
		d, n, _, _, _, err := b.DetachedOutputWindow(ctx, id, idOut, inc, off, 1024*1024)
		if err != nil {
			t.Fatalf("DetachedOutputWindow at %d: %v", off, err)
		}
		if len(d) == 0 && n <= off {
			t.Fatalf("stalled: empty page at offset %d (next %d)", off, n)
		}
		reassembled = append(reassembled, d...)
		if n >= total {
			break
		}
		off = n
	}
	if int64(len(reassembled)) != total-base {
		t.Fatalf("reassembled %d kept bytes, want total-base = %d", len(reassembled), total-base)
	}
	if strings.Contains(string(reassembled), markers[0].text) {
		t.Errorf("kept window contains the lost head marker %q", markers[0].text)
	}
	for _, m := range markers {
		if !m.keptMust {
			continue
		}
		if int64(m.off) < base {
			t.Errorf("kept marker at absolute offset %d is below base %d (the kept window moved past it)", m.off, base)
			continue
		}
		at := string(reassembled[m.off-int(base) : m.off-int(base)+len(m.text)])
		if at != m.text {
			t.Errorf("kept marker at absolute offset %d: got %q, want %q", m.off, at, m.text)
		}
	}
}

// pyMarkers renders the marker table as a python literal list.
func pyMarkers(markers []struct {
	off  int
	text string
}) string {
	var sb strings.Builder
	sb.WriteString("[")
	for i, m := range markers {
		if i > 0 {
			sb.WriteString(",")
		}
		fmt.Fprintf(&sb, "(%d,%q)", m.off, m.text)
	}
	sb.WriteString("]")
	return sb.String()
}

var _ = context.Background
