package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLoadHistoryLongEntryPreservesSubsequent verifies that a history entry
// longer than bufio.Scanner's default 64 KiB token limit does not truncate
// loading or drop the entries that follow it (U7).
func TestLoadHistoryLongEntryPreservesSubsequent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "input_history")
	t.Setenv("WAKIL_HISTORY_FILE", path)

	oldest := strings.Repeat("x", 120*1024)
	content := oldest + "\n" + "second prompt\n" + "newest prompt"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	got := loadHistory()
	want := []string{"newest prompt", "second prompt", oldest}
	if len(got) != len(want) {
		t.Fatalf("loadHistory() len = %d, want %d: %q", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("loadHistory()[%d] len = %d, want len %d (order/content mismatch)", i, len(got[i]), len(want[i]))
		}
	}
}

// TestLoadHistorySkipsOversizedLine verifies that a line exceeding the
// per-line cap is skipped without dropping subsequent entries.
func TestLoadHistorySkipsOversizedLine(t *testing.T) {
	got := loadHistoryFromReader(strings.NewReader("first\n"+strings.Repeat("b", 128)+"\nlast\n"), 64, 1024)
	want := []string{"last", "first"}
	if len(got) != len(want) {
		t.Fatalf("loadHistoryFromReader() = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("loadHistoryFromReader()[%d] = %q, want %q (full result %q)", i, got[i], want[i], got)
		}
	}
}
