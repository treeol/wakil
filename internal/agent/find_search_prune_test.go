package agent

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/treeol/wakil/internal/proxy"
)

// findSearchPruneCmd invokes a find_files or search_files call against a
// fresh fakeExecutor and returns the single shell command it generated.
// The fake's ConfinePath returns the path as-is, so shellQuote(canonical)
// is simply the quoted model-supplied path.
func findSearchPruneCmd(t *testing.T, tool, pattern, path string) string {
	t.Helper()
	fakeExec := newFakeExecutor()
	if path != "." && path != "" {
		fakeExec.dirs[path] = true
	}
	app := &App{Exec: fakeExec, Out: io.Discard}
	args := fmt.Sprintf(`{"pattern":%q,"path":%q}`, pattern, path)
	res := app.handleToolCall(context.Background(), proxy.ToolCall{Function: proxy.FunctionCall{
		Name: tool, Arguments: args,
	}})
	if len(fakeExec.shellCalls) != 1 {
		t.Fatalf("%s pattern=%q path=%q: shellCalls = %v (len %d), want exactly 1 call; result: %q",
			tool, pattern, path, fakeExec.shellCalls, len(fakeExec.shellCalls), res.text)
	}
	return fakeExec.shellCalls[0]
}

// TestIsAtOrUnderPrunedDir pins which paths count as explicitly targeting a
// standard noise directory. Only an exact path component match prunes:
// lookalikes such as .github, .wakil, vendorx, and .gitignore must not.
func TestIsAtOrUnderPrunedDir(t *testing.T) {
	tests := []struct {
		name string
		path string
		want bool
	}{
		// Standard noise directories, at and under.
		{name: "git dir", path: ".git", want: true},
		{name: "under git dir", path: ".git/objects", want: true},
		{name: "node_modules dir", path: "node_modules", want: true},
		{name: "under node_modules", path: "node_modules/react/index.js", want: true},
		{name: "vendor dir", path: "vendor", want: true},
		{name: "under vendor", path: "vendor/example.com/pkg/foo.go", want: true},
		{name: "tmp dir", path: ".tmp", want: true},
		{name: "under tmp", path: ".tmp/cache/file.txt", want: true},
		{name: "nested vendor", path: "internal/vendor/foo.go", want: true},
		{name: "nested node_modules", path: "a/b/node_modules/c", want: true},
		{name: "dot slash git", path: "./.git/refs/heads/main", want: true},
		{name: "vendor trailing slash", path: "vendor/", want: true},
		{name: "tmp trailing slash", path: ".tmp/", want: true},

		// Legitimate directories must never be treated as pruned.
		{name: "root", path: ".", want: false},
		{name: "empty", path: "", want: false},
		{name: "github dir", path: ".github", want: false},
		{name: "under github", path: ".github/workflows/ci.yml", want: false},
		{name: "wakil dir", path: ".wakil", want: false},
		{name: "under wakil", path: ".wakil/plans/plan.md", want: false},
		{name: "internal dir", path: "internal", want: false},
		{name: "under internal", path: "internal/agent/tool_handlers.go", want: false},
		{name: "docs dir", path: "docs", want: false},
		{name: "under docs", path: "docs/guide.md", want: false},

		// Prefix lookalikes are not component matches.
		{name: "gitignore file", path: ".gitignore", want: false},
		{name: "vendor prefix lookalike", path: "vendorx/foo.go", want: false},
		{name: "vendor suffix lookalike", path: "my-vendor/foo.go", want: false},
		{name: "plain tmp", path: "tmp/foo", want: false},
		{name: "tmp prefix lookalike", path: ".tmpcache/foo", want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isAtOrUnderPrunedDir(tc.path); got != tc.want {
				t.Errorf("isAtOrUnderPrunedDir(%q) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}

// TestFindFiles_StandardDirectoryPruning verifies that a normal find_files
// search from the root prunes the standard noise directories and sorts
// deterministically under LC_ALL=C.
func TestFindFiles_StandardDirectoryPruning(t *testing.T) {
	cmd := findSearchPruneCmd(t, "find_files", "*.go", ".")
	want := `find '.' \( -type d \( -name .git -o -name node_modules -o -name vendor -o -name .tmp \) \) -prune -o -type f -name '*.go' -print 2>/dev/null | LC_ALL=C sort | head -n 200`
	if cmd != want {
		t.Fatalf("find_files command = %q, want %q", cmd, want)
	}
	for _, fragment := range []string{
		"-name .git",
		"-name node_modules",
		"-name vendor",
		"-name .tmp",
		"-prune",
		"LC_ALL=C sort",
	} {
		if !strings.Contains(cmd, fragment) {
			t.Errorf("find_files command missing %q: %q", fragment, cmd)
		}
	}
}

// TestFindFiles_ExplicitTargetNotPruned verifies that explicitly targeting
// a pruned directory searches it directly, without the prune clause.
func TestFindFiles_ExplicitTargetNotPruned(t *testing.T) {
	tests := []struct {
		name string
		path string
		want string
	}{
		{
			name: "vendor",
			path: "vendor",
			want: `find 'vendor' -type f -name '*.go' 2>/dev/null | LC_ALL=C sort | head -n 200`,
		},
		{
			name: ".tmp",
			path: ".tmp",
			want: `find '.tmp' -type f -name '*.go' 2>/dev/null | LC_ALL=C sort | head -n 200`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cmd := findSearchPruneCmd(t, "find_files", "*.go", tc.path)
			if cmd != tc.want {
				t.Fatalf("find_files path=%q command = %q, want %q", tc.path, cmd, tc.want)
			}
			if strings.Contains(cmd, "-prune") {
				t.Errorf("find_files path=%q command must not contain a prune clause: %q", tc.path, cmd)
			}
			if strings.Contains(cmd, `\(`) {
				t.Errorf("find_files path=%q command must not contain the prune expression: %q", tc.path, cmd)
			}
		})
	}
}

// TestSearchFiles_StandardDirectoryPruning verifies that a normal
// search_files search from the root excludes the standard noise
// directories via --exclude-dir flags.
func TestSearchFiles_StandardDirectoryPruning(t *testing.T) {
	cmd := findSearchPruneCmd(t, "search_files", "needle", ".")
	want := `grep -rn -I --exclude-dir=.git --exclude-dir=node_modules --exclude-dir=vendor --exclude-dir=.tmp -- 'needle' '.'`
	if cmd != want {
		t.Fatalf("search_files command = %q, want %q", cmd, want)
	}
	for _, fragment := range []string{
		"--exclude-dir=.git",
		"--exclude-dir=node_modules",
		"--exclude-dir=vendor",
		"--exclude-dir=.tmp",
	} {
		if !strings.Contains(cmd, fragment) {
			t.Errorf("search_files command missing %q: %q", fragment, cmd)
		}
	}
}

// TestSearchFiles_ExplicitTargetNotPruned verifies that explicitly
// targeting a pruned directory searches it directly, without any
// --exclude-dir flags that would empty the result.
func TestSearchFiles_ExplicitTargetNotPruned(t *testing.T) {
	tests := []struct {
		name string
		path string
		want string
	}{
		{
			name: "vendor",
			path: "vendor",
			want: `grep -rn -I -- 'needle' 'vendor'`,
		},
		{
			name: ".tmp",
			path: ".tmp",
			want: `grep -rn -I -- 'needle' '.tmp'`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cmd := findSearchPruneCmd(t, "search_files", "needle", tc.path)
			if cmd != tc.want {
				t.Fatalf("search_files path=%q command = %q, want %q", tc.path, cmd, tc.want)
			}
			if strings.Contains(cmd, "--exclude-dir") {
				t.Errorf("search_files path=%q command must not contain --exclude-dir flags: %q", tc.path, cmd)
			}
		})
	}
}
