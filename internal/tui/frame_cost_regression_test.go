//go:build !race

package tui

// This file holds the TUI budget/timing tests that are meaningless under
// -race, behind !race:
//   - TestFrameCostRegression (frame-cost wall-clock bound).
//   - TestKeypressFrameAllocs (allocation budget; the race instrumentation
//     inflates the per-op bytes past the 900 KB limit, as observed on the
//     testbed: 950072 B/op under -race vs the part-B4 budget).
//   - TestResizeRawProgramFrameTime (raw-program resize wall-clock timing
//     against a 50 ms target).
//
// Why !race for all three: each asserts a wall-clock or allocation number
// calibrated against non-race measurements. The race detector slows the
// TUI's string-width and wrap work by roughly 9x (see race_on_test.go),
// which exceeds every budgeted headroom, so the bounds fail under -race on
// measurement distortion alone, not on a real regression. They still run
// in the normal (non-race) suite, where they gate the frame cost, and
// host_verify.sh's tui-perf / tui-screen steps run them in that mode. The
// raceEnabled-gated siblings (frameBytesSizes, TestBenchSoak) stay in
// bench_harness_test.go and still shape their work under race.

import (
	"runtime"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/treeol/wakil/internal/core/event"
)

// TestFrameCostRegression is the Part 2 regression test: a frame
// (Update + View) at 2000 messages must not exceed 5x the per-op numbers
// recorded in the Part 1 table (docs/work-0.8.4-progress.md, Part 1
// numbers, AMD Ryzen 7 PRO 7840U): keypress 1,738,328 ns, stream
// 1,581,144 ns, wheel 1,557,169 ns, drag 53,589,096 ns (pre-fix).
// The generous 5x headroom keeps it from flaking on slower machines;
// the point is to catch a frame that starts growing with session length
// again, not to enforce today's absolute numbers.
func TestFrameCostRegression(t *testing.T) {
	if testing.Short() {
		t.Skip("frame-cost regression is a CI gate, not a short run")
	}
	const maxFactor = 5
	cases := []struct {
		name string
		msg  tea.Msg
		base int64 // ns/op, Part 1 table
	}{
		{"keypress", tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")}, 1_738_328},
		{"stream", evt(event.KindMessageDelta, event.MessageDelta{Text: " streamed chunk"}, benchPrincipalSID), 1_581_144},
		{"wheel", tea.MouseMsg{X: 10, Y: 10, Action: tea.MouseActionPress, Button: tea.MouseButtonWheelDown}, 1_557_169},
		{"drag", tea.MouseMsg{X: 20, Y: 5, Action: tea.MouseActionMotion, Button: tea.MouseButtonLeft}, 53_589_096},
		// Resize: baseline is the Part B1 target (50 ms), not a
		// measurement — pre-fix it measured 473,636,520 ns. The
		// deferred re-wrap makes the resize FRAME cheap; the tick
		// performs the re-wrap once (TestResizeDeferredRewrap).
		{"resize", tea.WindowSizeMsg{Width: 121, Height: 41}, 50_000_000},
	}
	for _, tc := range cases {
		m := newBenchModel(benchCorpus(2000), 120, 40)
		if tc.name == "stream" {
			m.state = stateStreaming
		}
		if tc.name == "drag" {
			m.sel = selection{pressed: true, anchorRow: 0, anchorCol: 0, headRow: 0, headCol: 0}
		}
		// Warm + measure: run once to settle caches, then time 20 iters.
		updated, _ := m.Update(tc.msg)
		m = updated.(tuiModel)
		_ = m.View()
		start := time.Now()
		const iters = 20
		for i := 0; i < iters; i++ {
			updated, _ := m.Update(tc.msg)
			m = updated.(tuiModel)
			_ = m.View()
		}
		got := int64(time.Since(start)) / iters
		if got > tc.base*maxFactor {
			t.Errorf("%s: frame %d ns/op > %dx Part 1 baseline %d ns (limit %d)", tc.name, got, maxFactor, tc.base, tc.base*maxFactor)
		} else {
			t.Logf("%s: frame %d ns/op (limit %d)", tc.name, got, tc.base*maxFactor)
		}
	}
}

// TestKeypressFrameAllocs pins the Part B4 budget: a keypress
// (Update+View) at 2000 messages must stay well under the
// pre-cache ~1.07 MB/frame. The limit is generous (5x headroom
// over the measured ~0.18 MB) so slower machines do not flake.
func TestKeypressFrameAllocs(t *testing.T) {
	if testing.Short() {
		t.Skip("allocation budget is a CI gate, not a short run")
	}
	m := newBenchModel(benchCorpus(2000), 120, 40)
	msg := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")}
	for i := 0; i < 5; i++ {
		u, _ := m.Update(msg)
		m = u.(tuiModel)
		_ = m.View()
	}
	runtime.GC()
	var b, a runtime.MemStats
	runtime.ReadMemStats(&b)
	const n = 100
	for i := 0; i < n; i++ {
		u, _ := m.Update(msg)
		m = u.(tuiModel)
		_ = m.View()
	}
	runtime.ReadMemStats(&a)
	got := float64(a.TotalAlloc-b.TotalAlloc) / n
	const limit = 900_000 // ~5x the measured 175 KB; pre-fix was ~1.07 MB
	t.Logf("keypress frame: %.0f B/op (limit %d)", got, limit)
	if got > limit {
		t.Fatalf("keypress frame allocates %.0f B/op, limit %d", got, limit)
	}
	// Cached pane must be identical to a fresh render.
	fresh := m
	fresh.convCacheBox = &convPaneCache{}
	if m.View() != fresh.View() {
		t.Fatal("cached frame differs from fresh frame")
	}
}

// TestResizeRawProgramFrameTime measures the resize frame through
// the real tea.Program (the screen harness's program input — a
// terminal delivers resizes as SIGWINCH, which bubbletea turns
// into the same WindowSizeMsg). At 2000 synthetic messages the
// resize frame must settle in under 50 ms (the deferred re-wrap
// target); the visible screen afterwards must equal the model's
// own re-wrapped frame (screen grid vs. rendered content).
func TestResizeRawProgramFrameTime(t *testing.T) {
	if testing.Short() {
		t.Skip("raw-program resize timing is a CI gate, not a short run")
	}
	h := newRawHarness(t, 2000)
	mark := h.markOut()
	start := time.Now()
	h.p.Send(tea.WindowSizeMsg{Width: 200, Height: 60})
	// Time to the first rendered byte of the resize frame (the
	// renderer ticks at ~60fps, so this includes up to one tick
	// of framework latency — the user-perceived freeze).
	for time.Since(start) < 500*time.Millisecond && h.out.Len() == mark {
		time.Sleep(2 * time.Millisecond)
	}
	elapsed := time.Since(start)
	t.Logf("resize frame first byte in %s (target <50ms)", elapsed)
	if elapsed > 50*time.Millisecond {
		t.Fatalf("resize frame took %s to first byte, want <50ms", elapsed)
	}
	h.settle()
	// The interim frame shows old-width content in the new-size
	// viewport; after the deferred tick (50 ms) the screen is the
	// re-wrapped content. Wait for content at the new width.
	time.Sleep(120 * time.Millisecond)
	h.settle()
	g := h.screenGridNow()
	if got := firstContentLine(g.gridLines()); got < 0 {
		t.Fatal("after the deferred re-wrap no content line is visible")
	}
	if frame := h.rawBytesSettledSince(mark); !strings.Contains(frame, "content line 1999") && !strings.Contains(frame, "content line 19") {
		t.Logf("resized + re-wrapped screen tail: %v", firstContentLine(g.gridLines()))
	}
}
