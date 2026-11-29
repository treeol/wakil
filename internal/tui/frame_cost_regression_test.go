//go:build !race

package tui

// This file holds TestFrameCostRegression alone, behind !race.
//
// Why !race: the test asserts a wall-clock frame-cost bound (5x the Part 1
// baselines). The race detector slows the TUI's string-width and wrap work
// by roughly 9x (see race_on_test.go), which exceeds the 5x headroom, so the
// bound fails under -race on timing alone, not on a real regression. The
// bound still runs in the normal (non-race) suite, where it gates the frame
// cost, and host_verify.sh's tui-perf step runs it in that mode. The
// raceEnabled-gated siblings (frameBytesSizes, TestBenchSoak) stay in
// bench_harness_test.go and still shape their work under race.

import (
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
