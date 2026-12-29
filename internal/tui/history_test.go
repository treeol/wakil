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

// TestLoadHistoryTailRetentionWhenFileExceedsCap verifies that when the
// history file exceeds the total cap, the newest entries are retained and
// oldest dropped, with no half-truncated mid-line fragment (U7).
func TestLoadHistoryTailRetentionWhenFileExceedsCap(t *testing.T) {
	// Each entry is 8 chars + "\n" = 9 bytes; 25 entries = 225 bytes > 200.
	var b strings.Builder
	entries := []string{}
	for i := 0; i < 25; i++ {
		e := string(rune('0'+i/10)) + string(rune('0'+i%10)) + strings.Repeat("z", 6)
		entries = append(entries, e)
		b.WriteString(e + "\n")
	}
	content := b.String() // 25 * 9 = 225 bytes > 200, cap 64
	if len(content) <= 64 {
		t.Fatalf("content len %d should exceed cap", len(content))
	}
	path := filepath.Join(t.TempDir(), "input_history")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	got := loadHistoryFromFile(f, 1024, 64)
	if len(got) == 0 {
		t.Fatal("expected newest entries retained, got none")
	}
	// Newest entry is first (most-recent-first).
	newest := entries[len(entries)-1]
	if got[0] != newest {
		t.Errorf("got[0]=%q want newest %q (full %q)", got[0], newest, got)
	}
	// Oldest entries dropped.
	for _, e := range got {
		if len(e) != 8 {
			t.Errorf("fragment %q len %d, want full 8-char entry (mid-line fragment leaked)", e, len(e))
		}
	}
	// Verify all returned are suffix entries and oldest dropped: first entry not present
	has := map[string]bool{}
	for _, g := range got {
		has[g] = true
	}
	if has[entries[0]] {
		t.Errorf("oldest entry %q should be dropped, got %q", entries[0], got)
	}
	// Verify tail: last 64 bytes. Compute expected complete lines in tail.
	tailStart := len(content) - 64
	tail := content[tailStart:]
	// Discard first partial line
	if idx := strings.Index(tail, "\n"); idx >= 0 {
		tail = tail[idx+1:]
	}
	var wantReversed []string
	for _, l := range strings.Split(strings.TrimSuffix(tail, "\n"), "\n") {
		if l != "" {
			wantReversed = append(wantReversed, l)
		}
	}
	// reverse
	for i, j := 0, len(wantReversed)-1; i < j; i, j = i+1, j-1 {
		wantReversed[i], wantReversed[j] = wantReversed[j], wantReversed[i]
	}
	if len(got) != len(wantReversed) {
		t.Fatalf("len got %d want %d got=%q want=%q", len(got), len(wantReversed), got, wantReversed)
	}
	for i := range wantReversed {
		if got[i] != wantReversed[i] {
			t.Errorf("got[%d]=%q want %q", i, got[i], wantReversed[i])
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
