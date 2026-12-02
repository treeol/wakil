//go:build !race

package main

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/tui"
)

// TestTUIPerfSummaryRealProgram drives runTUI end to end (real
// config, bootstrap, real tuiModel through a real tea.Program)
// with WAKIL_TUI_PERF=1, sends a couple of keys, quits with
// /exit, and asserts:
//   - the three-line summary reached stderr (after the terminal is
//     restored) and names the diagnostic log file;
//   - that log file contains the per-frame tuiperf lines.
//
// Why not a subprocess + pty: the e2e harness runs the same main()
// path (LoadConfig → bootstrap → runTUI → postRunCleanup) with
// real stdio pipes, which preserves every property the user
// reported missing (no summary on stdout/stderr, no log lines)
// without a 40MB test binary. RefreshPerfFromEnv (called by
// runTUI) reads the switch per run, so the env var set here before
// startE2E is honored.
func TestTUIPerfSummaryRealProgram(t *testing.T) {
	t.Setenv("WAKIL_TUI_PERF", "1")
	t.Cleanup(tui.RefreshPerfFromEnv) // restore switch after this test process

	e := startE2E(t, e2eOpts{})
	e.waitScreen("type a task", 20*time.Second)
	// The placeholder is rendered by the start-up (loading) model from
	// the first frame, and that model ignores Enter until the async
	// bootstrap swaps in the real model. Wait for the swap so /exit is
	// dispatched as a command instead of being swallowed.
	e.waitReady(20 * time.Second)
	e.submit("/exit")
	if !e.waitExit(10 * time.Second) {
		t.Fatalf("TUI did not exit on /exit\n%s", e.tail(1000))
	}
	// The summary is written to stderr just before exit, and the harness
	// drains stderr asynchronously: wait for it instead of reading once.
	stderr := e.waitStderr("tuiperf view median=", 10*time.Second)
	for _, want := range []string{
		"tuiperf summary count=",
		"slowest=",
		"maxframe=",
		"log=",
		"tuiperf update median=",
		"tuiperf view median=",
	} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("stderr missing %q after quit:\n--- stderr ---\n%s\n--- tail ---\n%s", want, stderr, e.tail(500))
		}
	}
	// The log path named in the summary must exist and carry the
	// per-frame lines.
	logPath := ""
	if i := strings.Index(stderr, "log="); i >= 0 {
		rest := stderr[i+len("log="):]
		if j := strings.IndexByte(rest, '\n'); j >= 0 {
			logPath = strings.TrimSpace(rest[:j])
		}
	}
	if logPath == "" {
		t.Fatalf("no log= path in stderr:\n%s", stderr)
	}
	body, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("named log path %s unreadable: %v\nstderr:\n%s", logPath, err, stderr)
	}
	if !strings.Contains(string(body), "tuiperf WindowSizeMsg") && !strings.Contains(string(body), "tuiperf KeyMsg") && !strings.Contains(string(body), "tuiperf view") {
		t.Fatalf("log %s lacks per-frame tuiperf lines:\n%.500s", logPath, string(body))
	}
}

// TestTUISlowBootExitWaitsForRealModel is the regression test for the
// loading-model Enter race: the start-up view renders the input
// placeholder from the first frame, but the loading model ignores Enter
// until the async bootstrap swaps in the real model
// (internal/tui/loading.go). A command submitted in that window is
// silently swallowed. bootDelay widens the window deterministically.
func TestTUISlowBootExitWaitsForRealModel(t *testing.T) {
	e := startE2E(t, e2eOpts{bootDelay: 3 * time.Second})
	e.waitScreen("type a task", 20*time.Second)
	// The placeholder is on screen, but the real model must not be
	// installed yet — otherwise this test would not exercise the race.
	select {
	case <-e.ready:
		t.Fatal("real model already installed while boot was delayed; test does not exercise the loading window")
	default:
	}
	e.waitReady(20 * time.Second)
	e.submit("/exit")
	if !e.waitExit(10 * time.Second) {
		t.Fatalf("TUI did not exit on /exit after the real model was ready\n%s", e.tail(1000))
	}
}
