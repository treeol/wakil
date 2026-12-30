package agent

import (
	"fmt"
	"io"
	"math/rand"
	"sort"
	"strings"
	"testing"

	"github.com/treeol/wakil/internal/proxy"
)

// BenchmarkPruneLongSession exercises pruneCheck on a realistic long coding
// session: 150 turns, each with a user message, one tool round (3 KiB
// result) and a short final answer. The oldest 20 turns are collapsed (so
// collapseProjection runs too) and 80 older rounds are rated drop/stub, so
// a single pruneCheck pass has ~80 candidates to archive and stub.
func BenchmarkPruneLongSession(b *testing.B) {
	// Keep archive spills produced by pruning inside a temp toolcache.
	b.Setenv("XDG_DATA_HOME", b.TempDir())

	configure := func(app *App) {
		app.Out = io.Discard
		app.Cfg.ContextPrune = "on"
		app.Cfg.ContextPruneRater = "off"
		app.Cfg.ContextPruneProtect = 3
		// The spec's ContextMaxChars is EffectiveCtxMaxChars in this
		// codebase; pinning HardMaxBytes too makes the absolute fallback
		// in activeThresholds (test apps have no probed NCtx) use the
		// same 200k hard max, so at=70% and target=40% of 200k apply.
		app.Cfg.EffectiveCtxMaxChars = 200000
		app.Cfg.HardMaxBytes = 200000
		app.Cfg.ContextPruneAt = 0.70
		app.Cfg.ContextPruneTarget = 0.40
	}

	app := pruneTestApp()
	configure(app)

	tools := []struct{ name, args string }{
		{"read_file", `{"path":"internal/file%03d.go"}`},
		{"search_files", `{"pattern":"BenchSymbol%d","path":"internal"}`},
		{"run_shell", `{"command":"go test ./internal/pkg%d/..."}`},
	}
	const (
		turns          = 150
		resultBytes    = 3 * 1024
		collapsedTurns = 20
		ratedRounds    = 80
	)
	for turn := 1; turn <= turns; turn++ {
		app.curTurn = turn
		app.appendConv(proxy.Message{
			Role:    "user",
			Content: StrPtr(fmt.Sprintf("Turn %d: investigate and fix the issue in this area.", turn)),
			Turn:    turn,
		})
		tool := tools[(turn-1)%len(tools)]
		callID := fmt.Sprintf("bench-c%d", turn)
		app.appendConv(tcMsg(callID, tool.name, fmt.Sprintf(tool.args, turn)))
		raw := strings.Repeat(fmt.Sprintf("turn %d output line\n", turn), 200)
		app.appendConv(trMsg(callID, tool.name, raw[:resultBytes]))
		app.appendConv(proxy.Message{
			Role:    "assistant",
			Content: StrPtr(fmt.Sprintf("Turn %d done.", turn)),
			Turn:    turn,
		})
	}

	// Mark some older turns collapsed so collapseProjection is exercised,
	// and rate 80 later rounds drop/stub as prune candidates. Round ids
	// match turn numbers (one round per turn).
	app.stateMu.Lock()
	if app.collapsed == nil {
		app.collapsed = map[int]CollapseRecord{}
	}
	for turn := 1; turn <= collapsedTurns; turn++ {
		app.collapsed[turn] = CollapseRecord{
			Turn:    turn,
			Archive: "/bench/turn-archive",
			WBytes:  resultBytes,
			Note:    "[bench:collapsed turn]",
		}
	}
	for id := collapsedTurns + 1; id <= collapsedTurns+ratedRounds; id++ {
		rec := app.pruneRounds[id]
		if id%2 == 0 {
			rec.Rating = RatingDrop
			rec.DropReason = "bench: no longer needed"
		} else {
			rec.Rating = RatingStub
			rec.StubText = fmt.Sprintf("bench: key finding from round %d", id)
		}
		app.pruneRounds[id] = rec
	}
	app.stateMu.Unlock()

	// Snapshot the initial state once; every iteration restores a fresh
	// App from it so pruneCheck always starts from the unpruned session.
	snapConv := append([]proxy.Message(nil), app.Conv...)
	snapRounds := make(map[int]RoundRecord, len(app.pruneRounds))
	for id, rec := range app.pruneRounds {
		rec.CallIDs = append([]string(nil), rec.CallIDs...)
		rec.ReadPaths = append([]string(nil), rec.ReadPaths...)
		rec.WritePaths = append([]string(nil), rec.WritePaths...)
		snapRounds[id] = rec
	}
	snapPruned := make(map[int]bool, len(app.prunedRounds))
	for id, pruned := range app.prunedRounds {
		snapPruned[id] = pruned
	}
	snapCollapsed := make(map[int]CollapseRecord, len(app.collapsed))
	for turn, rec := range app.collapsed {
		snapCollapsed[turn] = rec
	}
	snapRoundSeq := app.roundSeq

	freshApp := func() *App {
		fresh := pruneTestApp()
		configure(fresh)
		fresh.Conv = append([]proxy.Message(nil), snapConv...)
		fresh.pruneRounds = make(map[int]RoundRecord, len(snapRounds))
		for id, rec := range snapRounds {
			rec.CallIDs = append([]string(nil), rec.CallIDs...)
			rec.ReadPaths = append([]string(nil), rec.ReadPaths...)
			rec.WritePaths = append([]string(nil), rec.WritePaths...)
			fresh.pruneRounds[id] = rec
		}
		fresh.prunedRounds = make(map[int]bool, len(snapPruned))
		for id, pruned := range snapPruned {
			fresh.prunedRounds[id] = pruned
		}
		fresh.collapsed = make(map[int]CollapseRecord, len(snapCollapsed))
		for turn, rec := range snapCollapsed {
			fresh.collapsed[turn] = rec
		}
		fresh.roundSeq = snapRoundSeq
		fresh.curTurn = turns
		return fresh
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		benchApp := freshApp()
		b.StartTimer()

		benchApp.pruneCheck()

		if i == 0 {
			pruned := 0
			for _, rec := range benchApp.pruneRounds {
				if rec.Pruned {
					pruned++
				}
			}
			if pruned < 10 {
				b.Fatalf("pruneCheck pruned %d rounds, want at least 10 (benchmark must exercise the prune loop)", pruned)
			}
		}
	}
}

// --- Incremental prune-size tracker parity ---
//
// TestPruneIncrementalParity proves the pass-local pruneSizeTracker yields
// exactly the same decisions as the old full-recomputation loops. For each
// scenario the exact App state is cloned three ways: A runs pruneCheck
// (tracker), B runs a reference replica of pruneCheck with a nil tracker
// (every size check falls back to sentSize(contextProjection())), and C
// runs the same replica stepwise with an explicit tracker, asserting
// tracker.size == sentSize(contextProjection()) after every single prune.
// Archive paths from SpillToCache carry a random temp suffix, so projection
// contents are compared after replacing each round's archive path with a
// fixed placeholder (both apps share chatID "test" and XDG_DATA_HOME).

func parityCloneApp(src *App) *App {
	dst := pruneTestApp()
	dst.Cfg = src.Cfg
	if src.Client != nil {
		dst.Client = newTestClient(src.Client.BaseURL)
		dst.Client.ChatID = src.Client.ChatID
		dst.Client.Model = src.Client.Model
	}
	dst.Conv = make([]proxy.Message, len(src.Conv))
	for i, m := range src.Conv {
		c := m
		if m.Content != nil {
			s := *m.Content
			c.Content = &s
		}
		if m.ToolCalls != nil {
			c.ToolCalls = append([]proxy.ToolCall(nil), m.ToolCalls...)
		}
		dst.Conv[i] = c
	}
	dst.pruneRounds = make(map[int]RoundRecord, len(src.pruneRounds))
	for id, rec := range src.pruneRounds {
		rec.CallIDs = append([]string(nil), rec.CallIDs...)
		rec.ReadPaths = append([]string(nil), rec.ReadPaths...)
		rec.WritePaths = append([]string(nil), rec.WritePaths...)
		dst.pruneRounds[id] = rec
	}
	dst.prunedRounds = make(map[int]bool, len(src.prunedRounds))
	for id, v := range src.prunedRounds {
		dst.prunedRounds[id] = v
	}
	dst.collapsed = make(map[int]CollapseRecord, len(src.collapsed))
	for turn, rec := range src.collapsed {
		dst.collapsed[turn] = rec
	}
	dst.keep = make(map[int]bool, len(src.keep))
	for turn, v := range src.keep {
		dst.keep[turn] = v
	}
	dst.pruneLocked = make(map[string]RereadLock, len(src.pruneLocked))
	for k, v := range src.pruneLocked {
		dst.pruneLocked[k] = v
	}
	dst.roundSeq = src.roundSeq
	dst.curTurn = src.curTurn
	dst.pruneBytesSaved = src.pruneBytesSaved
	return dst
}

func parityNormalize(app *App, proj []proxy.Message) []proxy.Message {
	var archives []string
	for _, rec := range app.pruneRounds {
		if rec.Archive != "" {
			archives = append(archives, rec.Archive)
		}
	}
	sort.Strings(archives)
	out := make([]proxy.Message, len(proj))
	for i, m := range proj {
		c := m
		if m.Content != nil {
			s := *m.Content
			for _, arch := range archives {
				s = strings.ReplaceAll(s, arch, "<ARCHIVE>")
			}
			c.Content = &s
		}
		out[i] = c
	}
	return out
}

// parityReplicaPruneCheck replicates pruneCheck with the rater off (the
// rating pass then errors without rating anything, exactly as in
// pruneCheck's fall-through). useTracker=false exercises the nil-tracker
// full-recomputation fallback; true drives an explicit tracker stepwise
// and asserts its size after every pruned round.
func parityReplicaPruneCheck(t *testing.T, app *App, useTracker bool) {
	t.Helper()
	if app.pruneMarksImmediate() {
		app.pruneImmediateMarks()
	}
	_, _, hardMax := app.activeThresholds()
	at, target := app.pruneThresholds()
	_ = hardMax
	if at <= 0 || target <= 0 {
		return
	}
	proj := app.contextProjection()
	initSize := app.sentSize(proj)
	if initSize <= at {
		return
	}
	app.convMu.RLock()
	convSnap := append([]proxy.Message(nil), app.Conv...)
	app.convMu.RUnlock()
	app.stateMu.RLock()
	if len(app.pruneRounds) == 0 {
		app.stateMu.RUnlock()
		return
	}
	lastRound := maxRoundIDLocked(app.pruneRounds)
	rounds := make(map[int]RoundRecord, len(app.pruneRounds))
	for id, rec := range app.pruneRounds {
		rounds[id] = rec
	}
	collapsedTurns := map[int]bool{}
	for turn := range app.collapsed {
		collapsedTurns[turn] = true
	}
	keepTurns := map[int]bool{}
	for turn := range app.keep {
		keepTurns[turn] = true
	}
	app.stateMu.RUnlock()
	var tracker *pruneSizeTracker
	if useTracker {
		tracker = newPruneSizeTracker(proj, initSize, rounds)
		if tracker.size != initSize {
			t.Fatalf("tracker init size %d != sentSize %d", tracker.size, initSize)
		}
	}
	checkTracker := func(where string) {
		if tracker != nil {
			if got := app.sentSize(app.contextProjection()); tracker.size != got {
				t.Fatalf("%s: tracker.size=%d != sentSize(contextProjection())=%d", where, tracker.size, got)
			}
		}
	}
	runCandidates := func(cands []int) {
		if tracker == nil {
			app.pruneCandidatesLoop(cands, rounds, convSnap, target, nil)
			return
		}
		for _, id := range cands {
			app.pruneCandidatesLoop([]int{id}, rounds, convSnap, target, tracker)
			checkTracker(fmt.Sprintf("after candidate r%d", id))
		}
	}
	order, turnOfRound := roundOrderFromConv(convSnap, rounds)
	pinnedRounds := make(map[int]bool, len(rounds))
	for id, rec := range rounds {
		if roundHasPinned(convSnap, rec) {
			pinnedRounds[id] = true
		}
	}
	if app.pruneMarksImmediate() {
		for id, rec := range rounds {
			if markPending(rec, lastRound) {
				pinnedRounds[id] = true
			}
		}
	}
	preCandidates := pruneCandidates(rounds, order, collapsedTurns, keepTurns, turnOfRound, app.Cfg.ContextPruneProtect, pinnedRounds)
	if len(preCandidates) > 0 {
		total := 0
		for _, id := range preCandidates {
			total += rounds[id].BytesLost
		}
		curSize := initSize
		if tracker != nil {
			curSize = tracker.size
		}
		if curSize-total <= target {
			runCandidates(preCandidates)
			return
		}
	}
	// Rater is off in every parity scenario: the pass rates nothing.
	candidates := pruneCandidates(rounds, order, collapsedTurns, keepTurns, turnOfRound, app.Cfg.ContextPruneProtect, pinnedRounds)
	runCandidates(candidates)
	app.releasePendingMarksForEmergency(target, tracker)
	checkTracker("after releasePendingMarksForEmergency")
	_, _, hardMax2 := app.activeThresholds()
	curSize := app.sentSize(app.contextProjection())
	if tracker != nil {
		curSize = tracker.size
	}
	if curSize >= int(float64(hardMax2)*emergencyFrac) && curSize > target {
		app.pruneEmergency(convSnap, rounds, order, turnOfRound, collapsedTurns, keepTurns, pinnedRounds, target, tracker)
		checkTracker("after pruneEmergency")
	}
}

func parityAssertEqual(t *testing.T, label string, a, b *App) {
	t.Helper()
	pa := parityNormalize(a, a.contextProjection())
	pb := parityNormalize(b, b.contextProjection())
	sa, sb := a.sentSize(pa), b.sentSize(pb)
	if sa != sb {
		t.Errorf("%s: normalized sentSize A=%d B=%d", label, sa, sb)
	}
	if len(pa) != len(pb) {
		t.Fatalf("%s: projection len A=%d B=%d", label, len(pa), len(pb))
	}
	for i := range pa {
		if pa[i].Role != pb[i].Role || pa[i].ToolCallID != pb[i].ToolCallID || pa[i].Name != pb[i].Name || DerefStr(pa[i].Content) != DerefStr(pb[i].Content) {
			t.Errorf("%s: projection[%d] differs:\n A role=%q call=%q name=%q content=%.200q\n B role=%q call=%q name=%q content=%.200q",
				label, i, pa[i].Role, pa[i].ToolCallID, pa[i].Name, DerefStr(pa[i].Content), pb[i].Role, pb[i].ToolCallID, pb[i].Name, DerefStr(pb[i].Content))
			if t.Failed() {
				break
			}
		}
	}
	a.stateMu.RLock()
	paR, pbR := a.prunedRounds, b.prunedRounds
	savedA, savedB := a.pruneBytesSaved, b.pruneBytesSaved
	a.stateMu.RUnlock()
	if savedA != savedB {
		t.Errorf("%s: pruneBytesSaved A=%d B=%d", label, savedA, savedB)
	}
	keys := map[int]bool{}
	for id := range paR {
		keys[id] = true
	}
	for id := range pbR {
		keys[id] = true
	}
	for id := range keys {
		if paR[id] != pbR[id] {
			t.Errorf("%s: prunedRounds[%d] A=%v B=%v", label, id, paR[id], pbR[id])
		}
	}
	if len(keys) == 0 {
		t.Errorf("%s: no rounds pruned — scenario does not exercise the prune loops", label)
	}
}

func parityConfigure(app *App, hardMax int, marks string) {
	app.Cfg.ContextPruneRater = "off"
	app.Cfg.ContextPruneProtect = 2
	app.Cfg.ContextPruneMarks = marks
	app.Cfg.HardMaxBytes = hardMax
	app.Cfg.CompactAt = hardMax * 70 / 100
	app.Cfg.KeepBytes = hardMax * 50 / 100
	app.Cfg.MaxChars = 0
	app.Cfg.CompactAtFrac = 0
	app.Cfg.KeepBytesFrac = 0
	app.Cfg.HardMaxFrac = 0
	app.Cfg.EffectiveCtxMaxChars = 0
	app.EffectiveCtxMaxCharsOverride = 0
}

func paritySetRating(app *App, id int, rating RoundRating, stub string) {
	app.stateMu.Lock()
	rec := app.pruneRounds[id]
	rec.Rating = rating
	rec.StubText = stub
	app.pruneRounds[id] = rec
	app.stateMu.Unlock()
}

func TestPruneIncrementalParity(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	big := strings.Repeat("x", 3000)
	utf8Content := strings.Repeat("你好世界这是一个测试。emoji🚀🔥 ", 120)

	buildPlain := func() *App {
		app := pruneTestApp()
		parityConfigure(app, 20000, "on-trigger")
		for turn := 1; turn <= 8; turn++ {
			app.curTurn = turn
			app.appendConv(proxy.Message{Role: "user", Content: StrPtr(fmt.Sprintf("task %d", turn)), Turn: turn})
			appendRound(app, turn, fmt.Sprintf("c%d", turn), "read_file", fmt.Sprintf(`{"path":"f%d.go"}`, turn), big)
		}
		paritySetRating(app, 1, RatingDrop, "")
		paritySetRating(app, 2, RatingStub, "key finding two")
		paritySetRating(app, 3, RatingDrop, "")
		paritySetRating(app, 4, RatingKeep, "")
		paritySetRating(app, 5, RatingStub, "finding five with file.go:42")
		// r6 unrated superseded: r7 rereads (appended below already? r6 path f6, r8 reads f6 instead)
		return app
	}
	// Superseded variant: last round rereads f6.go.
	makeSuperseded := func(app *App) {
		// r8 already reads f8.go; add reread of f6 in r7 content path is fixed at
		// record time, so instead rate r7 drop and leave r6 superseded by r8
		// only if same path — rebuild path by editing record ReadPaths of r8.
		app.stateMu.Lock()
		rec := app.pruneRounds[8]
		rec.ReadPaths = []string{"f6.go"}
		app.pruneRounds[8] = rec
		app.stateMu.Unlock()
		paritySetRating(app, 7, RatingDrop, "")
	}

	buildCollapsedKeepPinned := func() *App {
		app := buildPlain()
		makeSuperseded(app)
		app.stateMu.Lock()
		if app.collapsed == nil {
			app.collapsed = map[int]CollapseRecord{}
		}
		app.collapsed[1] = CollapseRecord{Turn: 1, Archive: "/parity/turn-1-archive", WBytes: 3000, Note: "[parity collapsed turn 1]"}
		if app.keep == nil {
			app.keep = map[int]bool{}
		}
		app.keep[3] = true
		app.stateMu.Unlock()
		// Pin r2's result: protected from pruning despite stub rating.
		for i := range app.Conv {
			if app.Conv[i].ToolCallID == "c2" {
				app.Conv[i].Pinned = true
			}
		}
		parityConfigure(app, 20000, "on-trigger")
		return app
	}

	buildMultiCallUTF8 := func() *App {
		app := pruneTestApp()
		parityConfigure(app, 30000, "on-trigger")
		for turn := 1; turn <= 6; turn++ {
			app.curTurn = turn
			app.appendConv(proxy.Message{Role: "user", Content: StrPtr(fmt.Sprintf("task %d", turn)), Turn: turn})
			n := 2 + turn%2 // 2-3 calls per round
			var calls []proxy.ToolCall
			for k := 0; k < n; k++ {
				calls = append(calls, proxy.ToolCall{ID: fmt.Sprintf("m%d-%d", turn, k), Type: "function", Function: proxy.FunctionCall{Name: "read_file", Arguments: fmt.Sprintf(`{"path":"u%d-%d.go"}`, turn, k)}})
			}
			app.appendConv(proxy.Message{Role: "assistant", ToolCalls: calls})
			for k := 0; k < n; k++ {
				content := utf8Content
				if k == 0 {
					content = big
				}
				app.appendConv(trMsg(fmt.Sprintf("m%d-%d", turn, k), "read_file", content))
			}
		}
		paritySetRating(app, 1, RatingDrop, "")
		paritySetRating(app, 2, RatingStub, "要点：函数在 file.go:7 🚀")
		paritySetRating(app, 3, RatingStub, "third finding")
		paritySetRating(app, 4, RatingDrop, "")
		return app
	}

	buildEmergencyPending := func() *App {
		app := pruneTestApp()
		parityConfigure(app, 20000, "immediate")
		for turn := 1; turn <= 9; turn++ {
			app.curTurn = turn
			app.appendConv(proxy.Message{Role: "user", Content: StrPtr(fmt.Sprintf("task %d", turn)), Turn: turn})
			appendRound(app, turn, fmt.Sprintf("e%d", turn), "read_file", fmt.Sprintf(`{"path":"e%d.go"}`, turn), big)
		}
		paritySetRating(app, 1, RatingDrop, "")
		// Pending context_mark marks: MarkSeq at last round => still pending.
		app.stateMu.Lock()
		last := maxRoundIDLocked(app.pruneRounds)
		for id, rating := range map[int]RoundRating{2: RatingDrop, 3: RatingStub} {
			rec := app.pruneRounds[id]
			rec.Rating = rating
			rec.MarkedBy = "context_mark"
			rec.MarkSeq = last
			if rating == RatingStub {
				rec.StubText = "pending stub note"
			}
			app.pruneRounds[id] = rec
		}
		app.stateMu.Unlock()
		return app
	}

	cases := []struct {
		name  string
		build func() *App
	}{
		{"plain drop stub superseded", func() *App { a := buildPlain(); makeSuperseded(a); return a }},
		{"collapsed keep pinned protected", buildCollapsedKeepPinned},
		{"multi-call utf8", buildMultiCallUTF8},
		{"emergency pending marks immediate", buildEmergencyPending},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := tc.build()
			a := parityCloneApp(base)
			b := parityCloneApp(base)
			c := parityCloneApp(base)
			a.pruneCheck()
			parityReplicaPruneCheck(t, b, false)
			parityReplicaPruneCheck(t, c, true)
			parityAssertEqual(t, "B vs A", a, b)
			parityAssertEqual(t, "C vs A", a, c)
		})
	}

	// Randomized multi-turn sessions.
	for seed := uint64(0); seed < 10; seed++ {
		t.Run(fmt.Sprintf("random seed %d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(int64(seed)))
			app := pruneTestApp()
			marks := "on-trigger"
			if seed%3 == 0 {
				marks = "immediate"
			}
			parityConfigure(app, 24000, marks)
			turns := 10 + rng.Intn(6)
			paths := []string{"a.go", "b.go", "c.go", "d.go"}
			ratingByID := map[int]RoundRating{}
			for turn := 1; turn <= turns; turn++ {
				app.curTurn = turn
				app.appendConv(proxy.Message{Role: "user", Content: StrPtr(fmt.Sprintf("seed %d task %d", seed, turn)), Turn: turn})
				size := 2500 + rng.Intn(2500)
				content := strings.Repeat("y", size)
				if rng.Intn(4) == 0 {
					content = strings.Repeat("中文🚀", size/8)
				}
				tool := "read_file"
				args := fmt.Sprintf(`{"path":"%s"}`, paths[rng.Intn(len(paths))])
				if rng.Intn(5) == 0 {
					tool = "search_files"
					args = `{"pattern":"Sym","path":"internal"}`
				}
				if rng.Intn(4) == 0 {
					n := 2 + rng.Intn(2)
					var calls []proxy.ToolCall
					for k := 0; k < n; k++ {
						calls = append(calls, proxy.ToolCall{ID: fmt.Sprintf("s%d-%d-%d", seed, turn, k), Type: "function", Function: proxy.FunctionCall{Name: tool, Arguments: args}})
					}
					app.appendConv(proxy.Message{Role: "assistant", ToolCalls: calls})
					for k := 0; k < n; k++ {
						app.appendConv(trMsg(fmt.Sprintf("s%d-%d-%d", seed, turn, k), tool, content))
					}
				} else {
					appendRound(app, turn, fmt.Sprintf("s%d-%d", seed, turn), tool, args, content)
				}
				switch rng.Intn(5) {
				case 0:
					ratingByID[turn] = RatingDrop
				case 1:
					ratingByID[turn] = RatingStub
				case 2:
					ratingByID[turn] = RatingKeep
				default:
					ratingByID[turn] = RatingNone
				}
			}
			for id, rating := range ratingByID {
				stub := ""
				if rating == RatingStub {
					stub = fmt.Sprintf("seed %d finding %d", seed, id)
				}
				paritySetRating(app, id, rating, stub)
			}
			if seed%4 == 1 {
				app.stateMu.Lock()
				if app.collapsed == nil {
					app.collapsed = map[int]CollapseRecord{}
				}
				app.collapsed[1] = CollapseRecord{Turn: 1, Archive: "/parity/turn-1-archive", WBytes: 3000, Note: "[parity collapsed]"}
				if app.keep == nil {
					app.keep = map[int]bool{}
				}
				app.keep[2] = true
				app.stateMu.Unlock()
			}
			a := parityCloneApp(app)
			b := parityCloneApp(app)
			c := parityCloneApp(app)
			a.pruneCheck()
			parityReplicaPruneCheck(t, b, false)
			parityReplicaPruneCheck(t, c, true)
			parityAssertEqual(t, fmt.Sprintf("seed %d B vs A", seed), a, b)
			parityAssertEqual(t, fmt.Sprintf("seed %d C vs A", seed), a, c)
		})
	}
}
