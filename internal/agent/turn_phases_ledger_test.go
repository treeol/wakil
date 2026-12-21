package agent

import (
	"strings"
	"testing"

	"github.com/treeol/wakil/internal/proxy"
)

// TestLedger runs the per-tool line-ledger checks under one name so that
// `go test ./internal/agent -run TestLedger` exercises all of them. The
// individual TestCountLines/TestParseDiffStat/... tests below are the
// canonical entry points when run selectively.
func TestLedger(t *testing.T) {
	t.Run("CountLines", TestCountLines)
	t.Run("ParseDiffStat", TestParseDiffStat)
	t.Run("ToolLineDeltas", TestToolLineDeltas)
	t.Run("ToolErrorSnippet", TestToolErrorSnippet)
}

func TestCountLines(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want int
	}{
		{name: "empty string", in: "", want: 0},
		{name: "single line without newline", in: "a", want: 1},
		{name: "two lines", in: "a\nb", want: 2},
		// countLines is strings.Count(s, "\n") + 1 for non-empty input, so a
		// trailing newline counts the final empty line.
		{name: "trailing newline counts empty last line", in: "a\nb\n", want: 3},
		{name: "only a newline", in: "\n", want: 2},
		{name: "blank line in the middle", in: "a\n\nb", want: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := countLines(tt.in); got != tt.want {
				t.Errorf("countLines(%q) = %d, want %d", tt.in, got, tt.want)
			}
		})
	}
}

func TestParseDiffStat(t *testing.T) {
	tests := []struct {
		name        string
		diffText    string
		wantAdded   int
		wantRemoved int
	}{
		{name: "empty diff", diffText: "", wantAdded: 0, wantRemoved: 0},
		{
			name:        "unified diff with headers ignored",
			diffText:    "--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-old\n+new1\n+new2\n unchanged\n",
			wantAdded:   2,
			wantRemoved: 1,
		},
		{
			name:        "headers only are not counted",
			diffText:    "--- a/a.go\n+++ b/a.go\n",
			wantAdded:   0,
			wantRemoved: 0,
		},
		{
			name:        "standalone header markers are ignored",
			diffText:    "+++\n---\n+real\n",
			wantAdded:   1,
			wantRemoved: 0,
		},
		{name: "additions only", diffText: "+one\n+two\n", wantAdded: 2, wantRemoved: 0},
		{name: "removals only", diffText: "-one\n-two\n", wantAdded: 0, wantRemoved: 2},
		{
			name:        "context and hunk headers ignored, blank lines ignored",
			diffText:    "@@ -1 +1 @@\n context\n+added\n\n-removed\n",
			wantAdded:   1,
			wantRemoved: 1,
		},
		{
			name:        "indented markers are not diff markers",
			diffText:    " +not added\n\t-not removed\n",
			wantAdded:   0,
			wantRemoved: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			added, removed := parseDiffStat(tt.diffText)
			if added != tt.wantAdded || removed != tt.wantRemoved {
				t.Errorf("parseDiffStat(%q) = (%d, %d), want (%d, %d)",
					tt.diffText, added, removed, tt.wantAdded, tt.wantRemoved)
			}
		})
	}
}

func TestToolLineDeltas(t *testing.T) {
	sampleDiff := "--- a/a.go\n+++ b/a.go\n-old\n+new1\n+new2\n"

	tests := []struct {
		name        string
		tc          proxy.ToolCall
		result      toolResult
		wantAdded   int
		wantRemoved int
	}{
		{
			name:        "edit_file single line replacement",
			tc:          tcall("edit_file", `{"path":"a.go","old_string":"old","new_string":"new"}`),
			result:      okResult("edited a.go — 1 replacement(s)"),
			wantAdded:   1,
			wantRemoved: 1,
		},
		{
			name:        "edit_file multi-line old and new strings",
			tc:          tcall("edit_file", `{"path":"a.go","old_string":"old1\nold2","new_string":"new1\nnew2\nnew3"}`),
			result:      okResult("edited a.go — 1 replacement(s)"),
			wantAdded:   3,
			wantRemoved: 2,
		},
		{
			name:        "edit_file occurrences parsed from result multiply deltas",
			tc:          tcall("edit_file", `{"path":"a.go","old_string":"old","new_string":"new1\nnew2"}`),
			result:      okResult("edited a.go — 2 replacement(s)"),
			wantAdded:   4,
			wantRemoved: 2,
		},
		{
			name:        "edit_file occurrences parsed with trailing detail",
			tc:          tcall("edit_file", `{"path":"a.go","old_string":"a\nb","new_string":"c"}`),
			result:      okResult("edited a.go — 3 replacement(s)\nsoft line count unchanged"),
			wantAdded:   3,
			wantRemoved: 6,
		},
		{
			name:        "edit_file without occurrence count defaults to one",
			tc:          tcall("edit_file", `{"path":"a.go","old_string":"old","new_string":"new1\nnew2"}`),
			result:      okResult("edited a.go"),
			wantAdded:   2,
			wantRemoved: 1,
		},
		{
			name:        "edit_file unparsable occurrence count defaults to one",
			tc:          tcall("edit_file", `{"path":"a.go","old_string":"old","new_string":"new"}`),
			result:      okResult("edited a.go — several replacement(s)"),
			wantAdded:   1,
			wantRemoved: 1,
		},
		{
			name:        "edit_file failed result reports zero",
			tc:          tcall("edit_file", `{"path":"a.go","old_string":"old","new_string":"new"}`),
			result:      errResult("ERROR: old_string not found"),
			wantAdded:   0,
			wantRemoved: 0,
		},
		{
			name:        "edit_file malformed arguments report zero",
			tc:          tcall("edit_file", `{not json`),
			result:      okResult("edited a.go"),
			wantAdded:   0,
			wantRemoved: 0,
		},
		{
			name:        "write_file counts content lines",
			tc:          tcall("write_file", `{"path":"a.go","content":"one\ntwo\nthree"}`),
			result:      okResult("wrote a.go"),
			wantAdded:   3,
			wantRemoved: 0,
		},
		{
			// countLines("one\ntwo\n") is 3: the trailing newline counts
			// the final empty line.
			name:        "write_file trailing newline follows countLines",
			tc:          tcall("write_file", `{"path":"a.go","content":"one\ntwo\n"}`),
			result:      okResult("wrote a.go"),
			wantAdded:   3,
			wantRemoved: 0,
		},
		{
			name:        "write_file empty content",
			tc:          tcall("write_file", `{"path":"a.go","content":""}`),
			result:      okResult("wrote a.go"),
			wantAdded:   0,
			wantRemoved: 0,
		},
		{
			name:        "write_file malformed arguments report zero",
			tc:          tcall("write_file", `{`),
			result:      okResult("wrote a.go"),
			wantAdded:   0,
			wantRemoved: 0,
		},
		{
			name:        "write uses diffstat from result",
			tc:          tcall("write", `{"path":"a.go"}`),
			result:      okResult(sampleDiff),
			wantAdded:   2,
			wantRemoved: 1,
		},
		{
			name:        "revise uses diffstat from result",
			tc:          tcall("revise", `{"path":"a.go"}`),
			result:      okResult(sampleDiff),
			wantAdded:   2,
			wantRemoved: 1,
		},
		{
			name:        "write failed result reports zero even with diff-like text",
			tc:          tcall("write", `{"path":"a.go"}`),
			result:      errResult("ERROR: failed\n+added"),
			wantAdded:   0,
			wantRemoved: 0,
		},
		{
			name:        "unrelated tool reports zero",
			tc:          tcall("read_file", `{"path":"a.go"}`),
			result:      okResult("one\ntwo"),
			wantAdded:   0,
			wantRemoved: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			added, removed := toolLineDeltas(tt.tc, tt.result)
			if added != tt.wantAdded || removed != tt.wantRemoved {
				t.Errorf("toolLineDeltas(%q, %+v) = (%d, %d), want (%d, %d)",
					tt.tc.Function.Name, tt.result, added, removed, tt.wantAdded, tt.wantRemoved)
			}
		})
	}
}

func TestToolErrorSnippet(t *testing.T) {
	longRunes := strings.Repeat("é", 600) // 600 runes, 1200 bytes.

	// Both caps together: 7 lines drop to the last 6, the joined kept text
	// ("keep-one\nl4\nl5\nl6\n" + 510 z's) is 528 runes, so keeping the
	// last 512 runes starts at the final "6" of l6.
	combinedTail := strings.Repeat("z", 510)
	combinedResult := "ERROR: drop-one\ndrop-two\nkeep-one\nl4\nl5\nl6\n" + combinedTail
	combinedWant := "6\n" + combinedTail

	tests := []struct {
		name   string
		result toolResult
		want   string
	}{
		{
			name:   "ok result has no snippet",
			result: okResult("created a.go"),
			want:   "",
		},
		{
			name:   "ok result ignores ERROR-looking text",
			result: okResult("ERROR: not an error because ok"),
			want:   "",
		},
		{
			name:   "ERROR prefix stripped",
			result: errResult("ERROR: boom"),
			want:   "boom",
		},
		{
			name:   "ERROR prefix and surrounding whitespace trimmed",
			result: errResult("  ERROR:   boom  \n"),
			want:   "boom",
		},
		{
			name:   "no prefix is trimmed only",
			result: errResult("\n  boom\n\n"),
			want:   "boom",
		},
		{
			name:   "empty error text",
			result: errResult(""),
			want:   "",
		},
		{
			name:   "only the ERROR prefix",
			result: errResult("ERROR:"),
			want:   "",
		},
		{
			name:   "declined marker preserved",
			result: errResult("[declined by user]"),
			want:   "[declined by user]",
		},
		{
			name:   "exactly six lines unchanged",
			result: errResult("ERROR: l1\nl2\nl3\nl4\nl5\nl6"),
			want:   "l1\nl2\nl3\nl4\nl5\nl6",
		},
		{
			name:   "more than six lines keeps the last six",
			result: errResult("ERROR: l1\nl2\nl3\nl4\nl5\nl6\nl7\nl8"),
			want:   "l3\nl4\nl5\nl6\nl7\nl8",
		},
		{
			// The 512 cap is in runes, not bytes: 512 é's are 1024 bytes.
			name:   "capped to the last 512 runes",
			result: errResult("ERROR: " + longRunes),
			want:   strings.Repeat("é", 512),
		},
		{
			name:   "last-six-lines cap applies before the 512-rune cap",
			result: errResult(combinedResult),
			want:   combinedWant,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := toolErrorSnippet(tt.result); got != tt.want {
				t.Errorf("toolErrorSnippet(%+v) = %q, want %q", tt.result, got, tt.want)
			}
		})
	}
}
