package tui

import (
	"regexp"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

func TestEnsureUntaggedCodeBlocksText(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "untagged triple backtick fence becomes text",
			in:   "```\nplain output\n```\n",
			want: "```text\nplain output\n```\n",
		},
		{
			name: "untagged triple backtick fence with trailing space becomes text",
			in:   "``` \nplain output\n```\n",
			want: "```text\nplain output\n```\n",
		},
		{
			name: "tagged triple backtick fence is unchanged",
			in:   "```go\npackage main\n```\n",
			want: "```go\npackage main\n```\n",
		},
		{
			name: "untagged tilde fence becomes text",
			in:   "~~~\nplain output\n~~~\n",
			want: "~~~text\nplain output\n~~~\n",
		},
		{
			name: "tagged tilde fence is unchanged",
			in:   "~~~go\npackage main\n~~~\n",
			want: "~~~go\npackage main\n~~~\n",
		},
		{
			name: "nested triple fence inside untagged quad fence is preserved",
			in:   "````\n```\ninner\n```\n````\n",
			want: "````text\n```\ninner\n```\n````\n",
		},
		{
			name: "nested triple fence inside tagged quad fence is preserved",
			in:   "````markdown\n```\ninner\n```\n````\n",
			want: "````markdown\n```\ninner\n```\n````\n",
		},
		{
			name: "indented fence preserves indentation",
			in:   "  ```\nindented code\n  ```\n",
			want: "  ```text\nindented code\n  ```\n",
		},
		{
			name: "4-space indented fence is an indented code block and not rewritten",
			in:   "    ```\n    code\n    ```\n",
			want: "    ```\n    code\n    ```\n",
		},
		{
			name: "inline code span at start of line is not treated as fence opener",
			in:   "```foo``` and some text\n",
			want: "```foo``` and some text\n",
		},
		{
			name: "prose around untagged fence is unchanged",
			in:   "before\n```\ncode\n```\nafter\n",
			want: "before\n```text\ncode\n```\nafter\n",
		},
		{
			name: "second untagged fence after closed block becomes text",
			in:   "```go\npackage main\n```\n~~~\nplain output\n~~~\n",
			want: "```go\npackage main\n```\n~~~text\nplain output\n~~~\n",
		},
		{
			name: "text without fences is unchanged",
			in:   "plain prose\nwithout fences\n",
			want: "plain prose\nwithout fences\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ensureUntaggedCodeBlocksText(tt.in)
			if got != tt.want {
				t.Errorf("ensureUntaggedCodeBlocksText(%q)\n got = %q\nwant = %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestRenderMarkdown_UntaggedFencesNoKeywordChromaGuessing(t *testing.T) {
	// hasIsolatedSegment reports whether word is rendered as its own
	// SGR-styled segment, which is how Chroma tokenizes keywords. Words
	// inside a plain text segment are part of a longer styled run and do
	// not match.
	hasIsolatedSegment := func(rendered, word string) bool {
		pattern := `\x1b\[[0-9;]*m` + regexp.QuoteMeta(word) + `\x1b\[0m`
		matched, err := regexp.MatchString(pattern, rendered)
		if err != nil {
			t.Fatalf("invalid segment pattern %q: %v", pattern, err)
		}
		return matched
	}

	// The words below are Python keywords, so a guessed Python lexer
	// would highlight them. The lines look like git log output, not code.
	untaggedLines := []string{
		"a1b2c3d fix for entries in the index and not yet staged",
		"9fceb02 assert the tree is not in the index for this commit",
	}
	untagged := "```\n" + strings.Join(untaggedLines, "\n") + "\n```\n"
	rendered := renderMarkdown(untagged, 80)
	plain := ansi.Strip(rendered)
	for _, line := range untaggedLines {
		if !strings.Contains(plain, line) {
			t.Errorf("rendered untagged fence missing line %q\nrendered plain:\n%s", line, plain)
		}
	}
	for _, word := range []string{"for", "in", "and", "not", "assert"} {
		if hasIsolatedSegment(rendered, word) {
			t.Errorf("untagged fence tokenized %q as a code keyword\nrendered plain:\n%s", word, plain)
		}
	}

	// A tagged fence must still get real code formatting, which also
	// proves the segment check above can detect highlighting when present.
	tagged := "```go\npackage main\n\nfunc main() {\n\tfor i := 0; i < 3; i++ {\n\t\tprintln(i)\n\t}\n}\n```\n"
	renderedTagged := renderMarkdown(tagged, 80)
	plainTagged := ansi.Strip(renderedTagged)
	for _, want := range []string{"package main", "func main()", "for i := 0", "println(i)"} {
		if !strings.Contains(plainTagged, want) {
			t.Errorf("rendered tagged fence missing %q\nrendered plain:\n%s", want, plainTagged)
		}
	}
	for _, word := range []string{"package", "func", "for"} {
		if !hasIsolatedSegment(renderedTagged, word) {
			t.Errorf("tagged go fence did not highlight keyword %q as its own segment\nrendered plain:\n%s", word, plainTagged)
		}
	}
}
