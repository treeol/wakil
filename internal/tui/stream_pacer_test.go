package tui

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func drainPacerWithSteps(t *testing.T, pacer *streamPacer) string {
	t.Helper()

	var drained strings.Builder
	for stepIndex := 0; stepIndex < 10000; stepIndex++ {
		chunk, hasMore := pacer.step()
		if chunk == "" {
			if hasMore {
				t.Fatalf("step returned an empty chunk with hasMore=true")
			}
			break
		}
		drained.WriteString(chunk)
		if !hasMore {
			break
		}
	}
	return drained.String()
}

func enqueueThroughValueCopy(pacer streamPacer, text string) {
	pacer.enqueue(text)
}

func TestStreamPacerProgressiveBurstDrain(t *testing.T) {
	pacer := newStreamPacer()
	text := strings.Repeat("abcdefghij", 4)
	pacer.enqueue(text)

	wantChunks := []string{
		"abcdef",
		"ghijab",
		"cdefgh",
		"ijabcd",
		"efghij",
		"abcdef",
		"ghij",
	}

	var joinedChunks strings.Builder
	for chunkIndex, wantChunk := range wantChunks {
		chunk, hasMore := pacer.step()
		if chunk != wantChunk {
			t.Fatalf("chunk %d = %q, want %q", chunkIndex, chunk, wantChunk)
		}
		wantHasMore := chunkIndex < len(wantChunks)-1
		if hasMore != wantHasMore {
			t.Fatalf("chunk %d hasMore = %v, want %v", chunkIndex, hasMore, wantHasMore)
		}
		joinedChunks.WriteString(chunk)
	}
	if joinedChunks.String() != text {
		t.Fatalf("joined chunks = %q, want %q", joinedChunks.String(), text)
	}
	if pacer.pendingLen() != 0 {
		t.Fatalf("pendingLen after drain = %d, want 0", pacer.pendingLen())
	}
	if chunk, hasMore := pacer.step(); chunk != "" || hasMore {
		t.Fatalf("step after drain = (%q, %v), want (%q, false)", chunk, hasMore, "")
	}
}

func TestStreamPacerArmAcceptTickCycle(t *testing.T) {
	pacer := newStreamPacer()
	if tickCmd := pacer.arm(); tickCmd != nil {
		t.Fatalf("arm on empty pacer = %v, want nil", tickCmd)
	}

	pacer.enqueue("abcdefghijkl")
	tickCmd := pacer.arm()
	if tickCmd == nil {
		t.Fatalf("arm with pending text = nil, want a tick command")
	}
	if !pacer.armed() {
		t.Fatalf("armed after arm = false, want true")
	}
	if secondTickCmd := pacer.arm(); secondTickCmd != nil {
		t.Fatalf("second arm while armed = %v, want nil", secondTickCmd)
	}

	firstTickSeq := pacer.s.seq
	chunk, nextTickCmd := pacer.acceptTick(firstTickSeq)
	if chunk != "abcdef" {
		t.Fatalf("first tick chunk = %q, want %q", chunk, "abcdef")
	}
	if nextTickCmd == nil {
		t.Fatalf("first tick next command = nil, want a re-arm command")
	}
	if !pacer.armed() {
		t.Fatalf("armed after re-arm = false, want true")
	}

	if staleChunk, staleNextTickCmd := pacer.acceptTick(firstTickSeq); staleChunk != "" || staleNextTickCmd != nil {
		t.Fatalf("replayed tick = (%q, %v), want (%q, nil)", staleChunk, staleNextTickCmd, "")
	}
	if !pacer.armed() {
		t.Fatalf("replayed tick cleared armed, want still armed")
	}
	if pacer.pendingLen() != len("ghijkl") {
		t.Fatalf("pendingLen after replayed tick = %d, want %d", pacer.pendingLen(), len("ghijkl"))
	}

	chunk, nextTickCmd = pacer.acceptTick(pacer.s.seq)
	if chunk != "ghijkl" {
		t.Fatalf("second tick chunk = %q, want %q", chunk, "ghijkl")
	}
	if nextTickCmd != nil {
		t.Fatalf("second tick next command = %v, want nil", nextTickCmd)
	}
	if pacer.armed() {
		t.Fatalf("armed after final tick = true, want false")
	}
	if tickCmd := pacer.arm(); tickCmd != nil {
		t.Fatalf("arm after drain = %v, want nil", tickCmd)
	}
}

func TestStreamPacerUTF8Safety(t *testing.T) {
	testCases := []struct {
		name string
		text string
	}{
		{name: "repeated wakīl", text: "wakīl wakīl wakīl wakīl"},
		{name: "repeated feather emoji", text: strings.Repeat("🪶", 9)},
		{name: "repeated braille", text: strings.Repeat("⡠⣴", 5)},
		{name: "repeated box drawing", text: strings.Repeat("├─", 8)},
		{name: "mixed multibyte text", text: "wakīl 🪶 ⡠⣴ ├─ wakīl 🪶"},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			pacer := newStreamPacer()
			pacer.enqueue(testCase.text)

			var joinedChunks strings.Builder
			for pacer.pendingLen() > 0 {
				chunk, hasMore := pacer.step()
				if chunk == "" {
					t.Fatalf("step for %q returned an empty chunk, hasMore=%v, pendingLen=%d", testCase.text, hasMore, pacer.pendingLen())
				}
				if !utf8.ValidString(chunk) {
					t.Fatalf("chunk %q for input %q is not valid UTF-8", chunk, testCase.text)
				}
				if chunkRunes := utf8.RuneCountInString(chunk); chunkRunes > streamPaceBaseRunes {
					t.Fatalf("chunk %q emits %d runes, want at most %d", chunk, chunkRunes, streamPaceBaseRunes)
				}
				joinedChunks.WriteString(chunk)
				if !hasMore {
					break
				}
			}
			if joinedChunks.String() != testCase.text {
				t.Fatalf("joined chunks = %q, want %q", joinedChunks.String(), testCase.text)
			}
		})
	}
}

func TestStreamPacerSplitUTF8Holding(t *testing.T) {
	testCases := []struct {
		name           string
		fullText       string
		splitByteIndex int
	}{
		{name: "two-byte ī", fullText: "ī", splitByteIndex: 1},
		{name: "four-byte feather emoji", fullText: "🪶", splitByteIndex: 2},
		{name: "three-byte braille", fullText: "⡠", splitByteIndex: 1},
		{name: "three-byte box drawing", fullText: "├", splitByteIndex: 2},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			pacer := newStreamPacer()
			pacer.enqueue(testCase.fullText[:testCase.splitByteIndex])
			if pacer.hasEmitReady() {
				t.Fatalf("hasEmitReady with incomplete rune %q = true, want false", testCase.fullText[:testCase.splitByteIndex])
			}
			if pacer.pendingLen() != testCase.splitByteIndex {
				t.Fatalf("pendingLen = %d, want %d", pacer.pendingLen(), testCase.splitByteIndex)
			}
			if chunk, hasMore := pacer.step(); chunk != "" || hasMore {
				t.Fatalf("step with incomplete rune = (%q, %v), want (%q, false)", chunk, hasMore, "")
			}
			if tickCmd := pacer.arm(); tickCmd != nil {
				t.Fatalf("arm with incomplete rune = %v, want nil", tickCmd)
			}
			if pacer.armed() {
				t.Fatalf("armed after arm with incomplete rune = true, want false")
			}

			pacer.enqueue(testCase.fullText[testCase.splitByteIndex:])
			if !pacer.hasEmitReady() {
				t.Fatalf("hasEmitReady after completing %q = false, want true", testCase.fullText)
			}
			chunk, hasMore := pacer.step()
			if chunk != testCase.fullText || hasMore {
				t.Fatalf("step after completing rune = (%q, %v), want (%q, false)", chunk, hasMore, testCase.fullText)
			}
			if pacer.pendingLen() != 0 {
				t.Fatalf("pendingLen after step = %d, want 0", pacer.pendingLen())
			}
		})
	}

	t.Run("complete prefix followed by incomplete tail", func(t *testing.T) {
		pacer := newStreamPacer()
		featherEmoji := "🪶"
		pacer.enqueue("ab" + featherEmoji[:2])
		if !pacer.hasEmitReady() {
			t.Fatalf("hasEmitReady with a complete prefix = false, want true")
		}

		chunk, hasMore := pacer.step()
		if chunk != "ab" {
			t.Fatalf("step chunk = %q, want %q", chunk, "ab")
		}
		if hasMore || pacer.hasEmitReady() {
			t.Fatalf("after prefix step: hasMore=%v, hasEmitReady=%v, want false/false", hasMore, pacer.hasEmitReady())
		}

		pacer.enqueue(featherEmoji[2:] + "c")
		chunk, hasMore = pacer.step()
		wantChunk := featherEmoji + "c"
		if chunk != wantChunk || hasMore {
			t.Fatalf("step after completing rune = (%q, %v), want (%q, false)", chunk, hasMore, wantChunk)
		}
	})
}

func TestStreamPacerCRLFSplitAcrossChunks(t *testing.T) {
	pacer := newStreamPacer()
	pacer.enqueue("hello\r")
	if !pacer.hasEmitReady() {
		t.Fatalf("hasEmitReady for %q = false, want true", "hello\r")
	}

	chunk, hasMore := pacer.step()
	if chunk != "hello" {
		t.Fatalf("step chunk = %q, want %q", chunk, "hello")
	}
	if hasMore {
		t.Fatalf("hasMore after holding a lone trailing CR = true, want false")
	}
	if pacer.hasEmitReady() {
		t.Fatalf("hasEmitReady with only a lone CR = true, want false")
	}
	if tickCmd := pacer.arm(); tickCmd != nil {
		t.Fatalf("arm with only a lone CR = %v, want nil", tickCmd)
	}
	if pacer.pendingLen() != 1 {
		t.Fatalf("pendingLen = %d, want 1 for the held CR", pacer.pendingLen())
	}

	pacer.enqueue("\nworld")
	if !pacer.hasEmitReady() {
		t.Fatalf("hasEmitReady after LF arrived = false, want true")
	}
	chunk, hasMore = pacer.step()
	if chunk != "\r\nworld" || hasMore {
		t.Fatalf("step after CRLF completed = (%q, %v), want (%q, false)", chunk, hasMore, "\r\nworld")
	}
	if pacer.pendingLen() != 0 {
		t.Fatalf("pendingLen after CRLF step = %d, want 0", pacer.pendingLen())
	}
}

func TestStreamPacerCRLFWithinBudget(t *testing.T) {
	pacer := newStreamPacer()
	pacer.enqueue("12345\r\n67")

	chunk, hasMore := pacer.step()
	if chunk != "12345\r\n" {
		t.Fatalf("first chunk = %q, want %q", chunk, "12345\r\n")
	}
	if !hasMore {
		t.Fatalf("hasMore = false, want true because 67 remains")
	}

	chunk, hasMore = pacer.step()
	if chunk != "67" || hasMore {
		t.Fatalf("second chunk = (%q, %v), want (%q, false)", chunk, hasMore, "67")
	}
}

func TestStreamPacerLoneCRDrain(t *testing.T) {
	t.Run("trailing CR after text", func(t *testing.T) {
		pacer := newStreamPacer()
		pacer.enqueue("hi\r")

		chunk, hasMore := pacer.step()
		if chunk != "hi" || hasMore {
			t.Fatalf("step = (%q, %v), want (%q, false)", chunk, hasMore, "hi")
		}
		if pacer.hasEmitReady() {
			t.Fatalf("hasEmitReady with a lone CR = true, want false")
		}
		if remaining := pacer.drainAll(); remaining != "\r" {
			t.Fatalf("drainAll = %q, want %q", remaining, "\r")
		}
		if pacer.pendingLen() != 0 {
			t.Fatalf("pendingLen after drainAll = %d, want 0", pacer.pendingLen())
		}
	})

	t.Run("lone CR only", func(t *testing.T) {
		pacer := newStreamPacer()
		pacer.enqueue("\r")
		if pacer.hasEmitReady() {
			t.Fatalf("hasEmitReady for a lone CR = true, want false")
		}
		if chunk, hasMore := pacer.step(); chunk != "" || hasMore {
			t.Fatalf("step = (%q, %v), want (%q, false)", chunk, hasMore, "")
		}
		if remaining := pacer.drainAll(); remaining != "\r" {
			t.Fatalf("drainAll = %q, want %q", remaining, "\r")
		}
	})

	t.Run("CR not followed by LF", func(t *testing.T) {
		pacer := newStreamPacer()
		pacer.enqueue("a\rb")
		if !pacer.hasEmitReady() {
			t.Fatalf("hasEmitReady = false, want true")
		}
		chunk, hasMore := pacer.step()
		if chunk != "a\rb" || hasMore {
			t.Fatalf("step = (%q, %v), want (%q, false)", chunk, hasMore, "a\rb")
		}
	})
}

func TestStreamPacerAdaptiveScaling(t *testing.T) {
	testCases := []struct {
		name           string
		text           string
		wantFirstChunk string
	}{
		{name: "six runes", text: strings.Repeat("a", 6), wantFirstChunk: strings.Repeat("a", 6)},
		{name: "sixty runes", text: strings.Repeat("a", 60), wantFirstChunk: strings.Repeat("a", 6)},
		{name: "sixty-one runes", text: strings.Repeat("a", 61), wantFirstChunk: strings.Repeat("a", 6)},
		{name: "seventy runes", text: strings.Repeat("a", 70), wantFirstChunk: strings.Repeat("a", 7)},
		{name: "one hundred runes", text: strings.Repeat("a", 100), wantFirstChunk: strings.Repeat("a", 10)},
		{name: "two hundred runes", text: strings.Repeat("a", 200), wantFirstChunk: strings.Repeat("a", 20)},
		{name: "two hundred multibyte runes", text: strings.Repeat("ī", 200), wantFirstChunk: strings.Repeat("ī", 20)},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			pacer := newStreamPacer()
			pacer.enqueue(testCase.text)

			firstChunk, _ := pacer.step()
			if firstChunk != testCase.wantFirstChunk {
				t.Fatalf("input runes=%d: first chunk=%q (%d runes), want %q (%d runes)",
					utf8.RuneCountInString(testCase.text),
					firstChunk, utf8.RuneCountInString(firstChunk),
					testCase.wantFirstChunk, utf8.RuneCountInString(testCase.wantFirstChunk))
			}
			if !utf8.ValidString(firstChunk) {
				t.Fatalf("first chunk %q is not valid UTF-8", firstChunk)
			}

			remaining := drainPacerWithSteps(t, &pacer)
			if firstChunk+remaining != testCase.text {
				t.Fatalf("drained runes=%d, want %d", utf8.RuneCountInString(firstChunk+remaining), utf8.RuneCountInString(testCase.text))
			}
			if pacer.pendingLen() != 0 {
				t.Fatalf("pendingLen after drain = %d, want 0", pacer.pendingLen())
			}
		})
	}

	t.Run("second chunk rescales after two hundred runes", func(t *testing.T) {
		pacer := newStreamPacer()
		pacer.enqueue(strings.Repeat("a", 200))

		firstChunk, _ := pacer.step()
		if len(firstChunk) != 20 {
			t.Fatalf("first chunk length = %d, want 20", len(firstChunk))
		}
		secondChunk, _ := pacer.step()
		if len(secondChunk) != 18 {
			t.Fatalf("second chunk length = %d, want 18 for 180 remaining runes", len(secondChunk))
		}
	})
}

func TestStreamPacerStaleTickRejectionAfterDrainAllAndRearm(t *testing.T) {
	pacer := newStreamPacer()
	pacer.enqueue("hello world, this is a burst")
	if tickCmd := pacer.arm(); tickCmd == nil {
		t.Fatalf("arm = nil, want a tick command")
	}
	staleTickSeq := pacer.s.seq

	if remaining := pacer.drainAll(); remaining != "hello world, this is a burst" {
		t.Fatalf("drainAll = %q, want the full burst", remaining)
	}
	if pacer.armed() {
		t.Fatalf("armed after drainAll = true, want false")
	}
	if chunk, nextTickCmd := pacer.acceptTick(staleTickSeq); chunk != "" || nextTickCmd != nil {
		t.Fatalf("stale tick after drainAll = (%q, %v), want (%q, nil)", chunk, nextTickCmd, "")
	}

	pacer.enqueue("fresh text arrives here")
	if tickCmd := pacer.arm(); tickCmd == nil {
		t.Fatalf("re-arm after drainAll = nil, want a tick command")
	}
	freshTickSeq := pacer.s.seq
	if freshTickSeq == staleTickSeq {
		t.Fatalf("tick sequence after re-arm = %d, want different from stale sequence %d", freshTickSeq, staleTickSeq)
	}
	pendingBeforeStaleTick := pacer.pendingLen()

	chunk, nextTickCmd := pacer.acceptTick(staleTickSeq)
	if chunk != "" || nextTickCmd != nil {
		t.Fatalf("stale tick after re-arm = (%q, %v), want (%q, nil)", chunk, nextTickCmd, "")
	}
	if !pacer.armed() {
		t.Fatalf("stale tick cleared the fresh arm, want still armed")
	}
	if pacer.pendingLen() != pendingBeforeStaleTick {
		t.Fatalf("pendingLen after stale tick = %d, want unchanged %d", pacer.pendingLen(), pendingBeforeStaleTick)
	}

	chunk, _ = pacer.acceptTick(freshTickSeq)
	if chunk != "fresh " {
		t.Fatalf("fresh tick chunk = %q, want %q", chunk, "fresh ")
	}
}

func TestStreamPacerStaleTickAfterReset(t *testing.T) {
	pacer := newStreamPacer()
	pacer.enqueue("some pending text here")
	if tickCmd := pacer.arm(); tickCmd == nil {
		t.Fatalf("arm = nil, want a tick command")
	}
	staleTickSeq := pacer.s.seq

	pacer.reset()
	if pacer.pendingLen() != 0 || pacer.armed() || pacer.hasEmitReady() {
		t.Fatalf("after reset: pendingLen=%d, armed=%v, hasEmitReady=%v, want 0/false/false", pacer.pendingLen(), pacer.armed(), pacer.hasEmitReady())
	}
	if chunk, nextTickCmd := pacer.acceptTick(staleTickSeq); chunk != "" || nextTickCmd != nil {
		t.Fatalf("stale tick after reset = (%q, %v), want (%q, nil)", chunk, nextTickCmd, "")
	}

	pacer.enqueue("again")
	if chunk, _ := pacer.step(); chunk != "again" {
		t.Fatalf("step after reset and enqueue = %q, want %q", chunk, "again")
	}
}

func TestStreamPacerSharedStateAcrossValueCopies(t *testing.T) {
	originalPacer := newStreamPacer()
	copyPacer := originalPacer

	copyPacer.enqueue("shared burst of text here")
	if originalPacer.pendingLen() == 0 {
		t.Fatalf("pendingLen through original after enqueue through copy = 0, want greater than 0")
	}
	if originalPacer.pendingLen() != copyPacer.pendingLen() {
		t.Fatalf("pendingLen original=%d, copy=%d, want equal", originalPacer.pendingLen(), copyPacer.pendingLen())
	}
	if !originalPacer.hasEmitReady() {
		t.Fatalf("hasEmitReady through original after enqueue through copy = false, want true")
	}

	enqueueThroughValueCopy(originalPacer, " plus more")
	wantPendingLen := len("shared burst of text here plus more")
	if copyPacer.pendingLen() != wantPendingLen {
		t.Fatalf("pendingLen through copy = %d, want %d", copyPacer.pendingLen(), wantPendingLen)
	}

	if tickCmd := copyPacer.arm(); tickCmd == nil {
		t.Fatalf("arm through copy = nil, want a tick command")
	}
	if !originalPacer.armed() {
		t.Fatalf("armed through original after arm through copy = false, want true")
	}

	firstChunk, _ := originalPacer.acceptTick(originalPacer.s.seq)
	if firstChunk == "" {
		t.Fatalf("acceptTick through original returned an empty chunk")
	}
	if originalPacer.pendingLen() != copyPacer.pendingLen() {
		t.Fatalf("pendingLen after tick: original=%d, copy=%d, want equal", originalPacer.pendingLen(), copyPacer.pendingLen())
	}

	remaining := originalPacer.drainAll()
	wantText := "shared burst of text here plus more"
	if firstChunk+remaining != wantText {
		t.Fatalf("joined text through copies = %q, want %q", firstChunk+remaining, wantText)
	}
	if copyPacer.pendingLen() != 0 {
		t.Fatalf("pendingLen through copy after drainAll = %d, want 0", copyPacer.pendingLen())
	}
	if copyPacer.armed() {
		t.Fatalf("armed through copy after drainAll = true, want false")
	}
}

func TestStreamPacerRepeatedDrainAllIdempotence(t *testing.T) {
	t.Run("fresh pacer", func(t *testing.T) {
		pacer := newStreamPacer()
		for drainIndex := 0; drainIndex < 3; drainIndex++ {
			if remaining := pacer.drainAll(); remaining != "" {
				t.Fatalf("drainAll %d on a fresh pacer = %q, want %q", drainIndex, remaining, "")
			}
			if pacer.pendingLen() != 0 || pacer.hasEmitReady() || pacer.armed() {
				t.Fatalf("after drainAll %d: pendingLen=%d, hasEmitReady=%v, armed=%v, want 0/false/false", drainIndex, pacer.pendingLen(), pacer.hasEmitReady(), pacer.armed())
			}
		}
	})

	t.Run("after enqueue and arm", func(t *testing.T) {
		pacer := newStreamPacer()
		pacer.enqueue("drain me completely please")
		if tickCmd := pacer.arm(); tickCmd == nil {
			t.Fatalf("arm = nil, want a tick command")
		}
		if remaining := pacer.drainAll(); remaining != "drain me completely please" {
			t.Fatalf("first drainAll = %q, want the full text", remaining)
		}
		for drainIndex := 0; drainIndex < 3; drainIndex++ {
			if remaining := pacer.drainAll(); remaining != "" {
				t.Fatalf("repeated drainAll %d = %q, want %q", drainIndex, remaining, "")
			}
			if chunk, hasMore := pacer.step(); chunk != "" || hasMore {
				t.Fatalf("step after repeated drainAll = (%q, %v), want (%q, false)", chunk, hasMore, "")
			}
		}

		pacer.enqueue("new")
		if chunk, _ := pacer.step(); chunk != "new" {
			t.Fatalf("step after reuse = %q, want %q", chunk, "new")
		}
		if remaining := pacer.drainAll(); remaining != "" {
			t.Fatalf("drainAll after reuse step = %q, want %q", remaining, "")
		}
	})
}

func TestStreamPacerEmptyAndZeroValue(t *testing.T) {
	pacer := newStreamPacer()
	pacer.enqueue("")
	if pacer.pendingLen() != 0 || pacer.hasEmitReady() || pacer.armed() {
		t.Fatalf("empty pacer: pendingLen=%d, hasEmitReady=%v, armed=%v, want 0/false/false", pacer.pendingLen(), pacer.hasEmitReady(), pacer.armed())
	}
	if chunk, hasMore := pacer.step(); chunk != "" || hasMore {
		t.Fatalf("step on empty pacer = (%q, %v), want (%q, false)", chunk, hasMore, "")
	}
	if chunk, nextTickCmd := pacer.acceptTick(42); chunk != "" || nextTickCmd != nil {
		t.Fatalf("acceptTick on empty pacer = (%q, %v), want (%q, nil)", chunk, nextTickCmd, "")
	}

	var zeroValuePacer streamPacer
	if zeroValuePacer.pendingLen() != 0 || zeroValuePacer.armed() || zeroValuePacer.hasEmitReady() {
		t.Fatalf("zero-value pacer: pendingLen=%d, armed=%v, hasEmitReady=%v, want 0/false/false", zeroValuePacer.pendingLen(), zeroValuePacer.armed(), zeroValuePacer.hasEmitReady())
	}
	if chunk, nextTickCmd := zeroValuePacer.acceptTick(1); chunk != "" || nextTickCmd != nil {
		t.Fatalf("acceptTick on zero-value pacer = (%q, %v), want (%q, nil)", chunk, nextTickCmd, "")
	}
	zeroValuePacer.enqueue("hi")
	if chunk, _ := zeroValuePacer.step(); chunk != "hi" {
		t.Fatalf("step on zero-value pacer after enqueue = %q, want %q", chunk, "hi")
	}
}
