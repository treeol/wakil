package agent

import (
	"os"
	"path/filepath"
	"testing"
)

// TestRepoMapStablePath verifies that repoMapStablePath is stable for the
// same workspace and outline, yields the written outline at that path, and
// differs for a different outline.
func TestRepoMapStablePath(t *testing.T) {
	dir := t.TempDir()
	outline := "cmd/\n  main.go\nREADME.md\n"

	exe1 := newFakeExecutor()
	exe2 := newFakeExecutor()

	p1 := repoMapStablePath(dir, exe1, outline)
	p2 := repoMapStablePath(dir, exe2, outline)
	if p1 == "" {
		t.Fatal("expected non-empty stable path")
	}
	if p1 != p2 {
		t.Errorf("stable paths differ for same workspace+outline: %q vs %q", p1, p2)
	}

	if err := os.WriteFile(p1, []byte(outline), 0o600); err != nil {
		t.Fatalf("write stable path: %v", err)
	}
	got, err := os.ReadFile(p1)
	if err != nil {
		t.Fatalf("read stable path: %v", err)
	}
	if string(got) != outline {
		t.Errorf("content at stable path = %q, want %q", got, outline)
	}

	other := repoMapStablePath(dir, exe1, outline+"extra\n")
	if other == "" {
		t.Fatal("expected non-empty path for other outline")
	}
	if other == p1 {
		t.Errorf("different outlines must give different paths, both %q", p1)
	}
	if filepath.Base(p1) == "" || p1 != filepath.Join(dir, filepath.Base(p1)) {
		t.Errorf("stable path %q should be directly under toolcache dir %q", p1, dir)
	}
}
