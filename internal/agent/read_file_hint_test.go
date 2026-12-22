package agent

// Tests for the ENOENT sibling hint produced by formatFileNotFound and
// surfaced through the read_file and read_file_full handlers.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/treeol/wakil/internal/proxy"
)

func newReadFileHintApp(fe *fakeExecutor) *App {
	return newTestApp("http://unused", fe, func(_, _, _ string, _ bool) bool { return true })
}

func readFileHintToolCall(name, path string) proxy.ToolCall {
	return proxy.ToolCall{
		Function: proxy.FunctionCall{
			Name:      name,
			Arguments: fmt.Sprintf(`{"path":%q}`, path),
		},
	}
}

func seedReadFileHintFiles(fe *fakeExecutor, paths ...string) {
	for _, path := range paths {
		fe.files[path] = "content"
	}
}

// readFileHintSegment returns the raw hint text after "(entries in <dir>: ".
func readFileHintSegment(t *testing.T, got string) string {
	t.Helper()
	const marker = "(entries in "
	start := strings.Index(got, marker)
	if start < 0 {
		t.Fatalf("got %q, want hint segment %q", got, marker)
	}
	rest := got[start+len(marker):]
	colon := strings.Index(rest, ": ")
	if colon < 0 {
		t.Fatalf("got %q, want %q after entries directory", got, ": ")
	}
	return strings.TrimSuffix(rest[colon+2:], ")")
}

// readFileHintEntries returns the hint entries in order, without the
// trailing omitted-count suffix.
func readFileHintEntries(t *testing.T, got string) []string {
	t.Helper()
	hint := readFileHintSegment(t, got)
	if idx := strings.Index(hint, ", … +"); idx >= 0 {
		hint = hint[:idx]
	}
	if hint == "" {
		return nil
	}
	return strings.Split(hint, ", ")
}

func assertReadFileHint(t *testing.T, got, path, wantDir string, wantEntries []string) {
	t.Helper()
	wantPrefix := "ERROR: file not found: " + path
	if !strings.HasPrefix(got, wantPrefix) {
		t.Errorf("got %q, want prefix %q", got, wantPrefix)
	}
	wantSegment := "(entries in " + wantDir + ": "
	if !strings.Contains(got, wantSegment) {
		t.Errorf("got %q, want segment %q", got, wantSegment)
	}
	if entries := readFileHintEntries(t, got); !slices.Equal(entries, wantEntries) {
		t.Errorf("got %q, want hint entries %q in order", got, wantEntries)
	}
}

func assertNoHostPathLeak(t *testing.T, got string, forbidden ...string) {
	t.Helper()
	for _, leak := range forbidden {
		if strings.Contains(got, leak) {
			t.Errorf("got %q, must not leak %q", got, leak)
		}
	}
}

func TestReadFile_FileNotFoundSiblingHint(t *testing.T) {
	fe := newFakeExecutor()
	fe.dirs["internal/agent"] = true
	seedReadFileHintFiles(fe,
		"internal/agent/app.go",
		"internal/agent/tool_handlers.go",
		"internal/agent/README.md",
	)
	app := newReadFileHintApp(fe)

	const path = "internal/agent/missing.go"
	got := app.handleReadFile(context.Background(), readFileHintToolCall("read_file", path))
	assertReadFileHint(t, got, path, "internal/agent",
		[]string{"app.go", "tool_handlers.go", "README.md"})

	if direct := app.formatFileNotFound(context.Background(), path); direct != got {
		t.Errorf("formatFileNotFound = %q, handleReadFile = %q, want identical hint", direct, got)
	}
}

func TestReadFile_StemAndExtensionRanking(t *testing.T) {
	fe := newFakeExecutor()
	fe.dirs["internal/agent"] = true
	seedReadFileHintFiles(fe,
		"internal/agent/zebra.py",
		"internal/agent/helper.go",
		"internal/agent/notes.md",
		"internal/agent/agent_utils.go",
		"internal/agent/Agent.txt",
	)
	app := newReadFileHintApp(fe)

	// Exact stem match (Agent.txt) ranks before substring stem match
	// (agent_utils.go), then extension match (helper.go), then the rest.
	const path = "internal/agent/agent.go"
	got := app.handleReadFile(context.Background(), readFileHintToolCall("read_file", path))
	assertReadFileHint(t, got, path, "internal/agent",
		[]string{"Agent.txt", "agent_utils.go", "helper.go", "notes.md", "zebra.py"})
}

func TestReadFile_WalkUpOneLevel(t *testing.T) {
	fe := newFakeExecutor()
	fe.dirs["internal"] = true
	fe.dirs["internal/agent"] = true
	seedReadFileHintFiles(fe, "internal/app.go", "internal/notes.md")
	app := newReadFileHintApp(fe)

	// The immediate subdirectory "agnet" does not exist, so the hint
	// falls back to listing its parent directory, one level up, and
	// prioritizes "agent/" matching the misspelled directory name.
	const path = "internal/agnet/missing.go"
	got := app.handleReadFile(context.Background(), readFileHintToolCall("read_file", path))
	assertReadFileHint(t, got, path, "internal", []string{"agent/", "app.go", "notes.md"})

	// A directory missing two levels deep must not walk up to the
	// grandparent: only the single parent level is probed.
	const deepPath = "internal/nope/deep/missing.go"
	deepGot := app.handleReadFile(context.Background(), readFileHintToolCall("read_file", deepPath))
	if want := "ERROR: file not found: " + deepPath; deepGot != want {
		t.Errorf("got %q, want bare %q without grandparent walk-up", deepGot, want)
	}
}

func TestReadFile_DotfileEmptyStemNotTierTwo(t *testing.T) {
	fe := newFakeExecutor()
	fe.dirs["internal/agent"] = true
	seedReadFileHintFiles(fe,
		"internal/agent/.gitignore",
		"internal/agent/helper.go",
		"internal/agent/notes.txt",
	)
	app := newReadFileHintApp(fe)

	const path = "internal/agent/agent.go"
	got := app.handleReadFile(context.Background(), readFileHintToolCall("read_file", path))
	// helper.go has matching .go extension (tier 3).
	// .gitignore has empty stem, so it must not qualify as tier 2 substring match;
	// it should rank in tier 4 after helper.go.
	assertReadFileHint(t, got, path, "internal/agent",
		[]string{"helper.go", ".gitignore", "notes.txt"})
}

func TestReadFile_RootLevelMissingFile(t *testing.T) {
	fe := newFakeExecutor()
	fe.dirs["internal"] = true
	seedReadFileHintFiles(fe,
		"README.md",
		"main.go",
		"go.mod",
		"internal/app.go",
	)
	app := newReadFileHintApp(fe)

	const path = "missing.go"
	got := app.handleReadFile(context.Background(), readFileHintToolCall("read_file", path))
	assertReadFileHint(t, got, path, ".",
		[]string{"main.go", "README.md", "go.mod", "internal/"})
}

func TestReadFile_ManyEntriesCap(t *testing.T) {
	fe := newFakeExecutor()
	fe.dirs["many"] = true
	for i := 0; i < 20; i++ {
		fe.files[fmt.Sprintf("many/file%02d.txt", i)] = "content"
	}
	app := newReadFileHintApp(fe)

	const path = "many/missing.txt"
	got := app.handleReadFile(context.Background(), readFileHintToolCall("read_file", path))

	wantEntries := make([]string, 0, 12)
	for i := 0; i < 12; i++ {
		wantEntries = append(wantEntries, fmt.Sprintf("file%02d.txt", i))
	}
	assertReadFileHint(t, got, path, "many", wantEntries)

	if !strings.Contains(got, "+8 more") {
		t.Errorf("got %q, want %q omitted-count suffix", got, "+8 more")
	}
	if strings.Contains(got, "file12.txt") {
		t.Errorf("got %q, must not show the 13th entry file12.txt", got)
	}

	const maxHintBytes = 500
	if segment := readFileHintSegment(t, got); len(segment) > maxHintBytes {
		t.Errorf("hint segment = %d bytes (%q), want <= %d bytes", len(segment), segment, maxHintBytes)
	}
}

func TestReadFileFull_FileNotFoundParity(t *testing.T) {
	fe := newFakeExecutor()
	fe.dirs["internal/agent"] = true
	seedReadFileHintFiles(fe,
		"internal/agent/app.go",
		"internal/agent/tool_handlers.go",
	)
	app := newReadFileHintApp(fe)

	const path = "internal/agent/missing.go"
	ctx := context.Background()

	fullGot := app.handleReadFileFull(ctx, readFileHintToolCall("read_file_full", path))
	assertReadFileHint(t, fullGot, path, "internal/agent",
		[]string{"app.go", "tool_handlers.go"})

	readGot := app.handleReadFile(ctx, readFileHintToolCall("read_file", path))
	if fullGot != readGot {
		t.Errorf("read_file_full = %q, read_file = %q, want parity", fullGot, readGot)
	}
}

func TestReadFile_FailClosedOnEscape(t *testing.T) {
	t.Run("directory confinement error", func(t *testing.T) {
		fe := newFakeExecutor()
		fe.dirs["internal/agent"] = true
		seedReadFileHintFiles(fe, "internal/agent/app.go")
		// Allow the file path itself so the read reaches
		// formatFileNotFound, but reject its directory there.
		fe.confineErrFn = func(path string) error {
			if path == "internal/agent" {
				return fmt.Errorf("outside workspace: /host/secret/work")
			}
			return nil
		}
		app := newReadFileHintApp(fe)

		const path = "internal/agent/missing.go"
		got := app.handleReadFile(context.Background(), readFileHintToolCall("read_file", path))
		if want := "ERROR: file not found: " + path; got != want {
			t.Errorf("got %q, want bare %q", got, want)
		}
		assertNoHostPathLeak(t, got, "/host/secret", "outside workspace", "app.go", "(entries in", "/work")
	})

	t.Run("formatFileNotFound confinement error", func(t *testing.T) {
		fe := newFakeExecutor()
		fe.dirs["internal/agent"] = true
		seedReadFileHintFiles(fe, "internal/agent/app.go")
		fe.confineErrFn = func(string) error {
			return fmt.Errorf("outside workspace: /host/secret/work")
		}
		app := newReadFileHintApp(fe)

		const path = "internal/agent/missing.go"
		got := app.formatFileNotFound(context.Background(), path)
		if want := "ERROR: file not found: " + path; got != want {
			t.Errorf("got %q, want bare %q", got, want)
		}
		assertNoHostPathLeak(t, got, "/host/secret", "outside workspace", "app.go", "(entries in", "/work")
	})

	t.Run("deep missing ancestor", func(t *testing.T) {
		fe := newFakeExecutor()
		fe.dirs["internal"] = true
		seedReadFileHintFiles(fe, "internal/app.go")
		app := newReadFileHintApp(fe)

		const path = "internal/nope/deep/missing.go"
		got := app.handleReadFile(context.Background(), readFileHintToolCall("read_file", path))
		if want := "ERROR: file not found: " + path; got != want {
			t.Errorf("got %q, want bare %q", got, want)
		}
		assertNoHostPathLeak(t, got, "/host/secret", "app.go", "(entries in", "/work")
	})
}
