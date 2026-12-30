package tui

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/charmbracelet/lipgloss"
)

// wrapAnsiLineRef is a test-only reference copy of the original
// (pre-T7) wrapAnsiLine implementation, preserved verbatim (apart from
// the Ref suffixes) so parity tests can compare the optimized
// implementation against it. It uses lipgloss.Width and
// leadingAnsiCodes from the production code.
func wrapAnsiLineRef(s string, width int) string {
	if lipgloss.Width(s) <= width {
		return s
	}
	// Extract leading ANSI codes so they can be re-applied on continuation lines,
	// fixing the bug where dim/color styling is lost after a mid-line wrap.
	prefix := leadingAnsiCodes(s)
	var lines []string
	for lipgloss.Width(s) > width {
		cut := wrapPointRef(s, width)
		seg := s[:cut]
		if prefix != "" {
			seg += "\x1b[0m" // self-contained: close any open codes at segment end
		}
		lines = append(lines, seg)
		continuation := strings.TrimLeft(s[cut:], " ")
		if prefix != "" && continuation != "" {
			continuation = prefix + continuation // re-open codes on continuation
		}
		s = continuation
	}
	if s != "" {
		lines = append(lines, s)
	}
	return strings.Join(lines, "\n")
}

// wrapPointRef is a test-only reference copy of the original (pre-T7)
// wrapPoint implementation, preserved verbatim (apart from the Ref
// suffix). It ranges over runes with `for i, r := range s` and measures
// each rune with lipgloss.Width(string(r)).
func wrapPointRef(s string, width int) int {
	visual := 0
	inEsc := false
	lastSpace := -1
	for i, r := range s {
		if r == '\x1b' {
			inEsc = true
			continue
		}
		if inEsc {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
				inEsc = false
			}
			continue
		}
		if r == ' ' {
			lastSpace = i
		}
		visual += lipgloss.Width(string(r))
		if visual >= width {
			if lastSpace > 0 {
				return lastSpace + 1
			}
			return i + len(string(r))
		}
	}
	return len(s)
}

type wrapParityCase struct {
	name  string
	input string
}

var wrapParityCorpus = []wrapParityCase{
	{name: "empty", input: ""},
	{name: "short ASCII", input: "hello"},
	{name: "long ASCII with spaces", input: "the quick brown fox jumps over the lazy dog and then keeps on running through the forest"},
	{name: "long ASCII without spaces", input: strings.Repeat("a", 200)},
	{name: "leading spaces", input: "      indented text that keeps going and going and going well past any reasonable width"},
	{name: "nested ANSI SGR colors", input: "\x1b[1;32m\x1b[38;5;214m\x1b[2mdeeply nested styled text that must wrap across several continuation lines\x1b[0m"},
	{name: "leading SGR reset", input: "\x1b[0mtext after a leading reset that is long enough to wrap multiple times over"},
	{name: "dim SGR", input: "\x1b[2mdim text that continues for a while so the wrapper has to break it into pieces\x1b[0m"},
	{name: "256-color SGR", input: "\x1b[38;5;214morange colored text that continues for a while so the wrapper breaks it\x1b[0m"},
	{name: "bold green SGR", input: "\x1b[1;32mbright green bold text that continues for a while so wrapping happens here\x1b[0m"},
	{name: "OSC 8 hyperlink", input: "\x1b]8;;https://example.com\x1b\\link text here\x1b]8;;\x1b\\ and trailing text that goes on and on and onward past the wrap width"},
	{name: "tabs", input: "a\tb\tc"},
	{name: "carriage return", input: "hello\rworld"},
	{name: "CJK double-width", input: "日本語のテスト文字列を折り返すテスト"},
	{name: "combining accents", input: "e\u0301clair cafe\u0301 naive\u0308"},
	{name: "ZWJ emojis", input: "👨‍👩‍👧‍👦 family 👨‍👩‍👧‍👦 test 🚀✨"},
	{name: "mixed ANSI CJK ASCII emoji", input: "\x1b[1;32m日本語のテキスト and plain ASCII words plus 🚀✨ emoji mixed in \x1b[38;5;214m色付きテキストも続く\x1b[0m tail"},
}

func TestWrapAnsiLineNonPositiveWidth(t *testing.T) {
	inputs := []struct {
		name  string
		input string
	}{
		{name: "plain ASCII", input: "hello world this is a long plain ASCII line"},
		{name: "ANSI-styled ASCII", input: "\x1b[1;32mhello world this is a long styled ASCII line\x1b[0m"},
		{name: "Unicode", input: "日本語のテスト文字列を折り返す🚀✨ テスト"},
	}
	for _, tc := range inputs {
		for _, w := range []int{0, -1} {
			if got := wrapAnsiLine(tc.input, w); got != tc.input {
				t.Errorf("%s width %d: wrapAnsiLine(%q, %d) = %q, want input unchanged", tc.name, w, tc.input, w, got)
			}
			if got, ok := wrapAnsiLineASCII(tc.input, w); got != tc.input || !ok {
				t.Errorf("%s width %d: wrapAnsiLineASCII(%q, %d) = (%q, %v), want (%q, true)", tc.name, w, tc.input, w, got, ok, tc.input)
			}
		}
	}
}

func TestWrapAnsiLineParity(t *testing.T) {
	widths := []int{1, 5, 20, 80, 160}
	for _, tc := range wrapParityCorpus {
		t.Run(tc.name, func(t *testing.T) {
			for _, w := range widths {
				got := wrapAnsiLine(tc.input, w)
				want := wrapAnsiLineRef(tc.input, w)
				if got != want {
					t.Errorf("width %d: wrapAnsiLine(%q, %d) mismatch:\n got: %q\nwant: %q", w, tc.input, w, got, want)
				}
			}
		})
	}
}

func FuzzWrapAnsiLineParity(f *testing.F) {
	for _, tc := range wrapParityCorpus {
		for _, w := range []int{1, 5, 20, 80} {
			f.Add(tc.input, w)
		}
	}
	f.Fuzz(func(t *testing.T, s string, width int) {
		if width <= 0 {
			width = 1
		}
		if width > 200 {
			width = 200
		}
		// wrapAnsiLine is called per-line after strings.Split(s, "\n"),
		// and the reference implementation's rune-width measurements
		// only agree on valid UTF-8.
		if !utf8.ValidString(s) {
			return
		}
		if strings.ContainsRune(s, '\n') {
			return
		}
		got := wrapAnsiLine(s, width)
		want := wrapAnsiLineRef(s, width)
		if got != want {
			t.Fatalf("parity mismatch for input %q at width %d:\n got: %q\nwant: %q", s, width, got, want)
		}
	})
}

var wrapBenchSink string

func BenchmarkWrapAnsiLine_ASCII(b *testing.B) {
	// Long 300-char ANSI-styled ASCII line: 20 visible chars x 15.
	line := "\x1b[1;32m" + strings.Repeat("hello world foo bar ", 15) + "\x1b[0m"
	if got := lipgloss.Width(line); got != 300 {
		b.Fatalf("benchmark line visible width = %d, want 300", got)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		wrapBenchSink = wrapAnsiLine(line, 80)
	}
}

func BenchmarkWrapAnsiLine_Unicode(b *testing.B) {
	line := "\x1b[38;5;214m" + strings.Repeat("日本語テスト🚀✨ abc ", 10) + "\x1b[0m"
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		wrapBenchSink = wrapAnsiLine(line, 40)
	}
}
