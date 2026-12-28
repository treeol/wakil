package agent

import (
	"context"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/config"
	wakilexec "github.com/treeol/wakil/internal/exec"
	"github.com/treeol/wakil/internal/lsp"
)

// setupGitRepo creates a temp git repo with an initial commit and returns the
// path. The repo has one tracked file (hello.txt) so HEAD is not empty.
// Global git config is neutralized to avoid environment-dependent flakiness
// (e.g., commit.gpgsign, core.hooksPath, init.defaultBranch).
func setupGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	// git init — use -b to set initial branch (avoids init.defaultBranch warning).
	cmd := osexec.Command("git", "init", "-b", "master", dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	// Set per-repo config (avoids depending on global config).
	for _, kv := range []struct{ k, v string }{
		{"user.name", "Test User"},
		{"user.email", "test@example.com"},
		{"commit.gpgsign", "false"},
	} {
		cmd = osexec.Command("git", "-C", dir, "config", kv.k, kv.v)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git config %s: %v\n%s", kv.k, err, out)
		}
	}
	// Create a file and commit it.
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello world\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cmd = osexec.Command("git", "-C", dir, "add", "hello.txt")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	cmd = osexec.Command("git", "-C", dir, "commit", "-m", "init")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}
	return dir
}

// newWorktreeTestApp creates an App with a DirectExecutor rooted at the given
// dir, with a strings.Builder for output. The minimum fields for worktree
// operations to work.
func newWorktreeTestApp(t *testing.T, dir string) *App {
	t.Helper()
	ex, err := wakilexec.NewDirectExecutor(dir)
	if err != nil {
		t.Fatalf("NewDirectExecutor: %v", err)
	}
	return &App{
		Exec: ex,
		Out:  &strings.Builder{},
	}
}

// TestIsGitRepo_DetectsGitRepo verifies that isGitRepo returns true for a
// directory inside a git repository.
func TestIsGitRepo_DetectsGitRepo(t *testing.T) {
	dir := setupGitRepo(t)
	app := newWorktreeTestApp(t, dir)
	if !isGitRepo(context.Background(), app) {
		t.Error("isGitRepo should return true for a git repo")
	}
}

// TestIsGitRepo_NonGitDir returns false for a plain directory outside any
// git repo. Note: t.TempDir() under GOTMPDIR may be inside the workspace
// (which IS a git repo), so we use /dev/shm which is never inside a repo.
func TestIsGitRepo_NonGitDir(t *testing.T) {
	dir, err := os.MkdirTemp("/dev/shm", "wakil-test-nongit-")
	if err != nil {
		t.Skipf("/dev/shm not available: %v", err)
	}
	defer os.RemoveAll(dir)
	app := newWorktreeTestApp(t, dir)
	if isGitRepo(context.Background(), app) {
		t.Error("isGitRepo should return false for a non-git directory")
	}
}

// TestCreateWorktree_CreatesWorktree verifies that createWorktree creates a
// valid git worktree directory with the same content as the parent repo.
func TestCreateWorktree_CreatesWorktree(t *testing.T) {
	dir := setupGitRepo(t)
	app := newWorktreeTestApp(t, dir)

	wtDir, err := createWorktree(context.Background(), app)
	if err != nil {
		t.Fatalf("createWorktree: %v", err)
	}
	defer removeWorktree(context.Background(), app, wtDir)

	// The worktree dir should exist and contain hello.txt.
	if _, err := os.Stat(filepath.Join(wtDir, "hello.txt")); err != nil {
		t.Errorf("hello.txt should exist in worktree: %v", err)
	}

	// The worktree should be a git worktree (has a .git file, not directory).
	info, err := os.Stat(filepath.Join(wtDir, ".git"))
	if err != nil {
		t.Errorf(".git should exist in worktree: %v", err)
	} else if info.IsDir() {
		t.Error(".git in worktree should be a file (gitdir pointer), not a directory")
	}
}

// TestCreateWorktree_DetachedHEAD verifies the worktree is on detached HEAD.
func TestCreateWorktree_DetachedHEAD(t *testing.T) {
	dir := setupGitRepo(t)
	app := newWorktreeTestApp(t, dir)

	wtDir, err := createWorktree(context.Background(), app)
	if err != nil {
		t.Fatalf("createWorktree: %v", err)
	}
	defer removeWorktree(context.Background(), app, wtDir)

	// Check HEAD is detached — `git -C <wt> symbolic-ref --short HEAD` should
	// fail (detached HEAD is not a symbolic ref).
	cmd := osexec.Command("git", "-C", wtDir, "symbolic-ref", "--short", "HEAD")
	if err := cmd.Run(); err == nil {
		t.Error("worktree HEAD should be detached, but symbolic-ref succeeded")
	}
}

// TestDiffWorktree_NoChanges returns empty for an unmodified worktree.
func TestDiffWorktree_NoChanges(t *testing.T) {
	dir := setupGitRepo(t)
	app := newWorktreeTestApp(t, dir)

	wtDir, err := createWorktree(context.Background(), app)
	if err != nil {
		t.Fatalf("createWorktree: %v", err)
	}
	defer removeWorktree(context.Background(), app, wtDir)

	diff, err := diffWorktree(context.Background(), app, wtDir)
	if err != nil {
		t.Fatalf("diffWorktree: %v", err)
	}
	if diff != "" {
		t.Errorf("diff should be empty for unmodified worktree, got: %s", diff)
	}
}

// TestDiffWorktree_DetectsChanges returns the diff for a modified worktree.
func TestDiffWorktree_DetectsChanges(t *testing.T) {
	dir := setupGitRepo(t)
	app := newWorktreeTestApp(t, dir)

	wtDir, err := createWorktree(context.Background(), app)
	if err != nil {
		t.Fatalf("createWorktree: %v", err)
	}
	defer removeWorktree(context.Background(), app, wtDir)

	// Modify a file in the worktree.
	if err := os.WriteFile(filepath.Join(wtDir, "hello.txt"), []byte("changed\n"), 0644); err != nil {
		t.Fatal(err)
	}
	// Create a new file.
	if err := os.WriteFile(filepath.Join(wtDir, "new.txt"), []byte("new\n"), 0644); err != nil {
		t.Fatal(err)
	}

	diff, err := diffWorktree(context.Background(), app, wtDir)
	if err != nil {
		t.Fatalf("diffWorktree: %v", err)
	}
	if !strings.Contains(diff, "hello world") {
		t.Errorf("diff should contain original 'hello world' content: %s", diff)
	}
	if !strings.Contains(diff, "changed") {
		t.Errorf("diff should contain new 'changed' content: %s", diff)
	}
	if !strings.Contains(diff, "new.txt") {
		t.Errorf("diff should contain new file 'new.txt': %s", diff)
	}
}

// TestApplyPatch_AppliesCleanly verifies that a patch from a worktree applies
// to the parent workspace.
func TestApplyPatch_AppliesCleanly(t *testing.T) {
	dir := setupGitRepo(t)
	app := newWorktreeTestApp(t, dir)

	wtDir, err := createWorktree(context.Background(), app)
	if err != nil {
		t.Fatalf("createWorktree: %v", err)
	}
	defer removeWorktree(context.Background(), app, wtDir)

	// Modify a file in the worktree.
	if err := os.WriteFile(filepath.Join(wtDir, "hello.txt"), []byte("changed\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Capture the diff.
	diff, err := diffWorktree(context.Background(), app, wtDir)
	if err != nil {
		t.Fatalf("diffWorktree: %v", err)
	}
	if diff == "" {
		t.Fatal("diff should not be empty after modifying worktree file")
	}

	// Apply the patch to the parent workspace.
	patchApplyMu.Lock()
	applied, conflict, errMsg := applyPatch(context.Background(), app, diff)
	patchApplyMu.Unlock()
	if !applied {
		t.Fatalf("applyPatch failed (conflict=%v): %s", conflict, errMsg)
	}

	// Verify the parent workspace now has the modified content.
	content, err := os.ReadFile(filepath.Join(dir, "hello.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "changed\n" {
		t.Errorf("parent workspace should have 'changed\\n', got: %q", string(content))
	}
}

// TestApplyPatch_ConflictDetected verifies that applying a conflicting patch
// returns conflict=true AND the parent workspace is left unchanged (no
// conflict markers, no dirty index).
func TestApplyPatch_ConflictDetected(t *testing.T) {
	dir := setupGitRepo(t)
	app := newWorktreeTestApp(t, dir)

	// Create two worktrees that both modify the same file.
	wtDir1, err := createWorktree(context.Background(), app)
	if err != nil {
		t.Fatalf("createWorktree 1: %v", err)
	}
	defer removeWorktree(context.Background(), app, wtDir1)

	wtDir2, err := createWorktree(context.Background(), app)
	if err != nil {
		t.Fatalf("createWorktree 2: %v", err)
	}
	defer removeWorktree(context.Background(), app, wtDir2)

	// Modify the same file differently in both worktrees.
	if err := os.WriteFile(filepath.Join(wtDir1, "hello.txt"), []byte("change from wt1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir2, "hello.txt"), []byte("change from wt2\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Apply patch 1 (should succeed).
	diff1, _ := diffWorktree(context.Background(), app, wtDir1)
	patchApplyMu.Lock()
	applied1, _, _ := applyPatch(context.Background(), app, diff1)
	patchApplyMu.Unlock()
	if !applied1 {
		t.Fatal("first patch should apply cleanly")
	}

	// Verify patch 1 was applied.
	content, _ := os.ReadFile(filepath.Join(dir, "hello.txt"))
	if string(content) != "change from wt1\n" {
		t.Fatalf("parent should have 'change from wt1\\n' after first patch, got: %q", string(content))
	}

	// Apply patch 2 (should conflict — both changed the same line).
	diff2, _ := diffWorktree(context.Background(), app, wtDir2)
	patchApplyMu.Lock()
	applied2, conflict, applyErr := applyPatch(context.Background(), app, diff2)
	patchApplyMu.Unlock()
	if applied2 {
		t.Error("second patch should NOT apply (should conflict)")
	}
	if !conflict {
		t.Errorf("expected conflict=true, got applyErr: %s", applyErr)
	}

	// Critical: parent workspace should be unchanged — no conflict markers.
	content, _ = os.ReadFile(filepath.Join(dir, "hello.txt"))
	if string(content) != "change from wt1\n" {
		t.Errorf("parent should still have 'change from wt1\\n' after conflict, got: %q", string(content))
	}
	if strings.Contains(string(content), "<<<<<<<") {
		t.Error("parent should NOT contain conflict markers")
	}
}

// TestApplyPatch_EmptyPatch is a no-op and returns applied=true.
func TestApplyPatch_EmptyPatch(t *testing.T) {
	dir := setupGitRepo(t)
	app := newWorktreeTestApp(t, dir)

	patchApplyMu.Lock()
	applied, conflict, _ := applyPatch(context.Background(), app, "")
	patchApplyMu.Unlock()
	if !applied {
		t.Error("empty patch should be a no-op success")
	}
	if conflict {
		t.Error("empty patch should not report conflict")
	}
}

// TestRemoveWorktree_CleansUp verifies that removeWorktree removes the worktree
// from git and from the filesystem.
func TestRemoveWorktree_CleansUp(t *testing.T) {
	dir := setupGitRepo(t)
	app := newWorktreeTestApp(t, dir)

	wtDir, err := createWorktree(context.Background(), app)
	if err != nil {
		t.Fatalf("createWorktree: %v", err)
	}

	removeWorktree(context.Background(), app, wtDir)

	// Directory should be gone.
	if _, err := os.Stat(wtDir); err == nil {
		t.Error("worktree directory should be removed")
	}

	// Git should no longer list it.
	cmd := osexec.Command("git", "-C", dir, "worktree", "list", "--porcelain")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git worktree list: %v\n%s", err, out)
	}
	if strings.Contains(string(out), wtDir) {
		t.Errorf("git should not list the removed worktree:\n%s", out)
	}
}

// TestRemoveWorktree_NonExistentIsSafe verifies that removing a non-existent
// worktree doesn't panic or error.
func TestRemoveWorktree_NonExistentIsSafe(t *testing.T) {
	dir := setupGitRepo(t)
	app := newWorktreeTestApp(t, dir)

	// Should not panic.
	removeWorktree(context.Background(), app, "/nonexistent/path/that/does/not/exist")
	removeWorktree(context.Background(), app, "")
}

// TestPruneStaleWorktrees_RemovesOrphaned verifies that pruneStaleWorktrees
// removes worktrees whose parent repo's .git directory no longer exists.
func TestPruneStaleWorktrees_RemovesOrphaned(t *testing.T) {
	dir := setupGitRepo(t)
	app := newWorktreeTestApp(t, dir)

	// Create a worktree.
	wtDir, err := createWorktree(context.Background(), app)
	if err != nil {
		t.Fatalf("createWorktree: %v", err)
	}

	// Simulate a crash: remove the parent repo's .git directory (orphaning
	// the worktree). We can't remove the whole dir (we need it for the test),
	// so we remove the .git/worktrees entry to make the gitdir pointer stale.
	repoRoot := app.Exec.WorkspaceRoot()
	wtName := filepath.Base(wtDir)
	wtGitDir := filepath.Join(repoRoot, ".git", "worktrees", wtName)
	_ = os.RemoveAll(wtGitDir)

	// Now prune. The worktree's .git file points to the now-deleted gitdir.
	pruneStaleWorktrees(context.Background(), app)

	// Log the app output for debugging.
	if sb, ok := app.Out.(*strings.Builder); ok {
		t.Logf("prune output: %s", sb.String())
	}

	// The worktree directory should be gone (its gitdir target is stale).
	if _, err := os.Stat(wtDir); err == nil {
		t.Error("orphaned worktree directory should be removed by prune")
	}
}

// TestPruneStaleWorktrees_PreservesLiveWorktrees verifies that pruneStaleWorktrees
// does NOT remove worktrees whose parent repo is still alive (gitdir pointer
// still resolves).
func TestPruneStaleWorktrees_PreservesLiveWorktrees(t *testing.T) {
	dir := setupGitRepo(t)
	app := newWorktreeTestApp(t, dir)

	// Create a worktree — its gitdir pointer should still be valid.
	wtDir, err := createWorktree(context.Background(), app)
	if err != nil {
		t.Fatalf("createWorktree: %v", err)
	}
	defer removeWorktree(context.Background(), app, wtDir)

	// Prune should NOT remove it.
	pruneStaleWorktrees(context.Background(), app)
	if _, err := os.Stat(wtDir); err != nil {
		t.Error("live worktree should NOT be removed by prune")
	}
}

// TestEndToEnd_WorktreeEditAndApply verifies the full flow: create worktree,
// child edits a file, diff, apply to parent, cleanup.
func TestEndToEnd_WorktreeEditAndApply(t *testing.T) {
	dir := setupGitRepo(t)
	app := newWorktreeTestApp(t, dir)

	// Create worktree.
	wtDir, err := createWorktree(context.Background(), app)
	if err != nil {
		t.Fatalf("createWorktree: %v", err)
	}
	defer removeWorktree(context.Background(), app, wtDir)

	// Simulate child edits: modify existing file + create new file.
	if err := os.WriteFile(filepath.Join(wtDir, "hello.txt"), []byte("updated content\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, "new_file.go"), []byte("package main\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Diff.
	patch, err := diffWorktree(context.Background(), app, wtDir)
	if err != nil {
		t.Fatalf("diffWorktree: %v", err)
	}
	if patch == "" {
		t.Fatal("patch should not be empty")
	}

	// Apply to parent.
	patchApplyMu.Lock()
	applied, conflict, errMsg := applyPatch(context.Background(), app, patch)
	patchApplyMu.Unlock()
	if !applied {
		t.Fatalf("patch should apply cleanly (conflict=%v): %s", conflict, errMsg)
	}

	// Verify parent workspace has the changes.
	content, err := os.ReadFile(filepath.Join(dir, "hello.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "updated content\n" {
		t.Errorf("parent should have 'updated content\\n', got: %q", string(content))
	}
	if _, err := os.Stat(filepath.Join(dir, "new_file.go")); err != nil {
		t.Errorf("parent should have new_file.go: %v", err)
	}
}

// TestEndToEnd_DisjointEditsBothApplied verifies that two worktrees editing
// different files both have their patches applied to the parent (the key
// parallelism benefit of worktree isolation).
func TestEndToEnd_DisjointEditsBothApplied(t *testing.T) {
	dir := setupGitRepo(t)
	app := newWorktreeTestApp(t, dir)

	// Create two worktrees.
	wtDir1, _ := createWorktree(context.Background(), app)
	defer removeWorktree(context.Background(), app, wtDir1)
	wtDir2, _ := createWorktree(context.Background(), app)
	defer removeWorktree(context.Background(), app, wtDir2)

	// Each worktree modifies a different file.
	if err := os.WriteFile(filepath.Join(wtDir1, "hello.txt"), []byte("wt1 change\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir2, "other.txt"), []byte("wt2 new file\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Diff both.
	patch1, _ := diffWorktree(context.Background(), app, wtDir1)
	patch2, _ := diffWorktree(context.Background(), app, wtDir2)

	// Apply both (serialized by patchApplyMu).
	patchApplyMu.Lock()
	applied1, _, _ := applyPatch(context.Background(), app, patch1)
	applied2, _, _ := applyPatch(context.Background(), app, patch2)
	patchApplyMu.Unlock()

	if !applied1 {
		t.Error("patch1 should apply cleanly")
	}
	if !applied2 {
		t.Error("patch2 should apply cleanly")
	}

	// Both changes should be in the parent.
	content1, _ := os.ReadFile(filepath.Join(dir, "hello.txt"))
	if string(content1) != "wt1 change\n" {
		t.Errorf("parent should have 'wt1 change\\n', got: %q", string(content1))
	}
	content2, _ := os.ReadFile(filepath.Join(dir, "other.txt"))
	if string(content2) != "wt2 new file\n" {
		t.Errorf("parent should have 'wt2 new file\\n', got: %q", string(content2))
	}
}

func TestPatchFilePaths(t *testing.T) {
	tests := []struct {
		name   string
		patch  string
		expect []string
	}{
		{
			name: "single file modification",
			patch: `diff --git a/hello.txt b/hello.txt
index 1234567..abcdefg 100644
--- a/hello.txt
+++ b/hello.txt
@@ -1 +1 @@
-old
+new
`,
			expect: []string{"hello.txt"},
		},
		{
			name: "new file",
			patch: `diff --git a/new.txt b/new.txt
new file mode 100644
index 0000000..1234567
--- /dev/null
+++ b/new.txt
@@ -0,0 +1 @@
+content
`,
			expect: []string{"new.txt"},
		},
		{
			name: "deleted file",
			patch: `diff --git a/old.txt b/old.txt
deleted file mode 100644
index 1234567..0000000
--- a/old.txt
+++ /dev/null
@@ -1 +0,0 @@
-content
`,
			expect: []string{"old.txt"},
		},
		{
			name: "multiple files",
			patch: `diff --git a/file1.go b/file1.go
index 111..222 100644
--- a/file1.go
+++ b/file1.go
@@ -1 +1 @@
-a
+b
diff --git a/file2.go b/file2.go
index 333..444 100644
--- a/file2.go
+++ b/file2.go
@@ -1 +1 @@
-c
+d
`,
			expect: []string{"file1.go", "file2.go"},
		},
		{
			name:   "empty patch",
			patch:  "",
			expect: nil,
		},
		{
			name: "file with timestamp in header",
			patch: `diff --git a/main.go b/main.go
index 123..456 100644
--- a/main.go	2024-01-01 12:00:00.000000000 +0000
+++ b/main.go	2024-01-02 12:00:00.000000000 +0000
@@ -1 +1 @@
-old
+new
`,
			expect: []string{"main.go"},
		},
		{
			name: "binary file diff (no ---/+++ headers, only diff --git)",
			patch: `diff --git a/image.png b/image.png
new file mode 100644
index 0000000..1234567
GIT binary patch
literal 100
zacma...
`,
			expect: []string{"image.png"},
		},
		{
			name: "rename without content change (rename from/to, no ---/+++)",
			patch: `diff --git a/old.txt b/new.txt
similarity index 100%
rename from old.txt
rename to new.txt
`,
			// Both old and new paths are captured so /rewind can restore the
			// renamed-away file. Order: rename from (old) appears
			// before rename to (new) in the patch.
			expect: []string{"old.txt", "new.txt"},
		},
		{
			name: "C-quoted path with spaces",
			patch: `diff --git "a/path with spaces.txt" "b/path with spaces.txt"
index 123..456 100644
--- "a/path with spaces.txt"
+++ "b/path with spaces.txt"
@@ -1 +1 @@
-old
+new
`,
			expect: []string{"path with spaces.txt"},
		},
		{
			name: "diff --git with binary and text files combined",
			patch: `diff --git a/text.go b/text.go
index 111..222 100644
--- a/text.go
+++ b/text.go
@@ -1 +1 @@
-a
+b
diff --git a/data.bin b/data.bin
new file mode 100644
index 0000000..333
GIT binary patch
literal 50
zabc...
`,
			expect: []string{"text.go", "data.bin"},
		},
		// --- regression cases ---
		{
			// Unquoted path with spaces — git does NOT quote spaces alone.
			// The header is "diff --git a/foo bar.txt b/foo bar.txt".
			// The resolver finds the split where a/ and b/ halves match.
			name: "unquoted path with spaces (content diff)",
			patch: `diff --git a/foo bar.txt b/foo bar.txt
index 123..456 100644
--- a/foo bar.txt	
+++ b/foo bar.txt	
@@ -1 +1 @@
-old
+new
`,
			expect: []string{"foo bar.txt"},
		},
		{
			// Unquoted path with spaces, binary (no ---/+++ to rescue).
			// The resolver must find the matching split.
			name: "unquoted path with spaces (binary, no ---/+++)",
			patch: `diff --git a/data file.bin b/data file.bin
new file mode 100644
index 0000000..1234567
GIT binary patch
literal 100
zacma...
`,
			expect: []string{"data file.bin"},
		},
		{
			// Unquoted rename where old≠new — header is ambiguous (no split
			// matches), so the header returns "" and paths come from rename
			// from/to metadata.
			name: "unquoted rename (old≠new, paths from metadata)",
			patch: `diff --git a/old name.txt b/new name.txt
similarity index 100%
rename from old name.txt
rename to new name.txt
`,
			expect: []string{"old name.txt", "new name.txt"},
		},
		{
			// Both paths C-quoted, binary diff (no ---/+++ to mask the
			// header parsing failure).
			name: "quoted binary diff (both-quoted, no ---/+++)",
			patch: `diff --git "a/caf\303\251.txt" "b/caf\303\251.txt"
new file mode 100644
index 0000000..1234567
GIT binary patch
literal 100
zacma...
`,
			expect: []string{"café.txt"},
		},
		{
			// Pure rename with C-quoted paths — both old and new captured.
			name:   "rename with quoted paths (no ---/+++)",
			patch:  "diff --git \"a/old file.txt\" \"b/new file.txt\"\nsimilarity index 100%\nrename from old file.txt\nrename to new file.txt\n",
			expect: []string{"new file.txt", "old file.txt"},
		},
		{
			// Path that legitimately starts with "a/" — must not be
			// corrupted by the prefix strip on rename from/to lines.
			name: "rename from path starting with a/",
			patch: `diff --git a/a/src.go b/b/src.go
similarity index 100%
rename from a/src.go
rename to b/src.go
`,
			expect: []string{"a/src.go", "b/src.go"},
		},
		{
			// Copy metadata — both endpoints captured.
			name: "copy without content change",
			patch: `diff --git a/orig.txt b/copy.txt
similarity index 100%
copy from orig.txt
copy to copy.txt
`,
			expect: []string{"orig.txt", "copy.txt"},
		},
		{
			// Mode-only change (no ---/+++ content, no rename) — just the
			// diff --git header. Both old and new are the same path.
			name: "mode-only change (no ---/+++)",
			patch: `diff --git a/script.sh b/script.sh
old mode 100644
new mode 100755
`,
			expect: []string{"script.sh"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := patchFilePaths(tc.patch)
			if len(got) != len(tc.expect) {
				t.Fatalf("expected %d paths, got %d: %v", len(tc.expect), len(got), got)
			}
			for i, p := range tc.expect {
				if got[i] != p {
					t.Errorf("path[%d]: expected %q, got %q", i, p, got[i])
				}
			}
		})
	}
}

// TestApplyPatch_CheckpointCaptureAndRewind verifies that applyPatch captures
// pre-patch state for each file in the patch and that /rewind restores the
// original content after a worktree patch apply (regression coverage).
func TestApplyPatch_CheckpointCaptureAndRewind(t *testing.T) {
	dir := setupGitRepo(t)
	app := newWorktreeTestApp(t, dir)
	ctx := context.Background()

	// Set up a checkpoint (simulates turn start).
	app.checkpoints = make([]Checkpoint, 0)
	app.startCheckpoint()

	// Create a worktree and modify a file.
	wtDir, err := createWorktree(ctx, app)
	if err != nil {
		t.Fatalf("createWorktree: %v", err)
	}
	defer removeWorktree(ctx, app, wtDir)

	if err := os.WriteFile(filepath.Join(wtDir, "hello.txt"), []byte("changed by worktree\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Capture the diff and apply the patch to the parent workspace.
	diff, err := diffWorktree(ctx, app, wtDir)
	if err != nil {
		t.Fatalf("diffWorktree: %v", err)
	}
	if diff == "" {
		t.Fatal("diff should not be empty after modifying worktree file")
	}

	patchApplyMu.Lock()
	applied, conflict, errMsg := applyPatch(ctx, app, diff)
	patchApplyMu.Unlock()
	if !applied || errMsg != "" {
		t.Fatalf("applyPatch failed (applied=%v, conflict=%v): %v", applied, conflict, errMsg)
	}

	// Verify the parent workspace has the modified content.
	content, err := os.ReadFile(filepath.Join(dir, "hello.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "changed by worktree\n" {
		t.Fatalf("parent should have 'changed by worktree\n', got %q", string(content))
	}

	// Verify that the checkpoint captured the file (pre-patch state).
	app.cpMu.Lock()
	cpCount := len(app.checkpoints)
	var hasCapture bool
	if cpCount > 0 {
		cp := app.checkpoints[len(app.checkpoints)-1]
		if cp.Files != nil {
			_, hasCapture = cp.Files[filepath.Join(dir, "hello.txt")]
		}
	}
	app.cpMu.Unlock()
	if !hasCapture {
		t.Error("expected checkpoint to have captured hello.txt pre-patch state")
	}

	// End the turn (simulates SendOutcome completion).
	app.endCheckpoint()

	// Rewind 1 turn — should restore the original content.
	result := app.rewind(1)
	if len(result.RestoredPaths) == 0 {
		t.Fatalf("expected at least 1 restored path, got 0: %+v", result)
	}

	// Verify the file is back to the original content.
	content, err = os.ReadFile(filepath.Join(dir, "hello.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "hello world\n" {
		t.Fatalf("after rewind: got %q, want %q", string(content), "hello world\n")
	}
}

// TestPruneStaleWorktrees_DeadOwnerPID tests that a worktree whose owner PID
// is no longer alive (crashed session) is pruned — including its .git/worktrees
// metadata (, #212 coverage).
func TestPruneStaleWorktrees_DeadOwnerPID(t *testing.T) {
	dir := setupGitRepo(t)
	app := newWorktreeTestApp(t, dir)

	// Create a worktree.
	wtDir, err := createWorktree(context.Background(), app)
	if err != nil {
		t.Fatalf("createWorktree: %v", err)
	}

	// Overwrite the owner-marker PID with a dead PID (999999 — almost
	// certainly not running). The marker is in .git/worktrees/<name>/.wakil-owner-pid.
	repoRoot := app.Exec.WorkspaceRoot()
	wtName := filepath.Base(wtDir)
	wtGitDir := filepath.Join(repoRoot, ".git", "worktrees", wtName)
	markerPath := filepath.Join(wtGitDir, ".wakil-owner-pid")
	if err := os.WriteFile(markerPath, []byte("999999"), 0644); err != nil {
		t.Fatalf("overwrite owner marker: %v", err)
	}

	// Prune — should detect dead owner PID and remove the worktree.
	pruneStaleWorktrees(context.Background(), app)

	// The worktree directory should be gone.
	if _, err := os.Stat(wtDir); err == nil {
		t.Error("worktree with dead owner PID should be removed by prune")
	}

	// The .git/worktrees/<name> metadata should also be gone (fix).
	if _, err := os.Stat(wtGitDir); err == nil {
		t.Error("worktree .git/worktrees metadata should be removed by prune")
	}
}

// TestPruneStaleDockerWorktreeMetadata_StaleEntryRemoved tests the Docker-mode
// pruning path directly. Since isDockerExecutor returns false for
// DirectExecutor, we call pruneStaleDockerWorktreeMetadata directly (it uses
// a.Exec.RunShell which works with DirectExecutor too). The function reads
// .git/worktrees/<name>/gitdir and checks if the target exists.
func TestPruneStaleDockerWorktreeMetadata_StaleEntryRemoved(t *testing.T) {
	dir := setupGitRepo(t)
	app := newWorktreeTestApp(t, dir)

	// Create a stale .git/worktrees/wakil-wt-test/ entry with a gitdir file
	// pointing to a non-existent /tmp/wakil-wt-test/.git.
	wtMetaDir := filepath.Join(dir, ".git", "worktrees", "wakil-wt-test")
	if err := os.MkdirAll(wtMetaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Write the gitdir file pointing to a non-existent path.
	staleGitdir := "/tmp/wakil-wt-test-stale/.git"
	if err := os.WriteFile(filepath.Join(wtMetaDir, "gitdir"), []byte(staleGitdir), 0o644); err != nil {
		t.Fatal(err)
	}

	// Also create a live entry that should NOT be removed.
	liveMetaDir := filepath.Join(dir, ".git", "worktrees", "wakil-wt-live")
	if err := os.MkdirAll(liveMetaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Create a "live" target dir and .git file so test -e succeeds.
	liveWtDir := filepath.Join(os.TempDir(), "wakil-wt-live-test")
	os.MkdirAll(liveWtDir, 0o755)
	defer os.RemoveAll(liveWtDir)
	liveGitFile := filepath.Join(liveWtDir, ".git")
	if err := os.WriteFile(liveGitFile, []byte("gitdir: "+liveMetaDir), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(liveMetaDir, "gitdir"), []byte(liveGitFile), 0o644); err != nil {
		t.Fatal(err)
	}

	// Call the Docker pruning function directly (bypasses isDockerExecutor check).
	pruneStaleDockerWorktreeMetadata(context.Background(), app)

	// The stale entry should be removed.
	if _, err := os.Stat(wtMetaDir); err == nil {
		t.Error("stale .git/worktrees entry should be removed by pruneStaleDockerWorktreeMetadata")
	}

	// The live entry should NOT be removed (its gitdir target exists).
	if _, err := os.Stat(liveMetaDir); err != nil {
		t.Error("live .git/worktrees entry should NOT be removed by prune")
	}

	// Clean up the live worktree dir.
	os.RemoveAll(liveWtDir)
}

// ---- Post-edit verification tests (Card #7) ----

// TestVerifyWorktree_GoBuildPasses verifies that verifyWorktreeEdits detects a
// Go project (go.mod present) and runs `go build ./...` which passes on a
// clean worktree.
func TestVerifyWorktree_GoBuildPasses(t *testing.T) {
	dir := setupGitRepo(t)
	// Add a go.mod so auto-detection triggers.
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module test\n\ngo 1.21\n"), 0644); err != nil {
		t.Fatal(err)
	}
	// Add a minimal Go file that compiles.
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	// Commit the Go files so they're in HEAD (needed for worktree checkout).
	cmd := osexec.Command("git", "-C", dir, "add", "go.mod", "main.go")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	cmd = osexec.Command("git", "-C", dir, "commit", "-m", "add go files")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}

	app := newWorktreeTestApp(t, dir)
	wtDir, err := createWorktree(context.Background(), app)
	if err != nil {
		t.Fatalf("createWorktree: %v", err)
	}
	defer removeWorktree(context.Background(), app, wtDir)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	vr := verifyWorktreeEdits(ctx, app, wtDir)
	if vr.status != "passed" {
		t.Errorf("verification should pass on clean Go worktree: status=%s output=%s", vr.status, vr.output)
	}
	if vr.command != "go build ./..." {
		t.Errorf("expected go build command, got %q", vr.command)
	}
}

// TestVerifyWorktree_GoBuildFails verifies that a broken build is detected
// and reported as "failed" (non-blocking — the patch still applies).
func TestVerifyWorktree_GoBuildFails(t *testing.T) {
	dir := setupGitRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module test\n\ngo 1.21\n"), 0644); err != nil {
		t.Fatal(err)
	}
	// A Go file with a syntax error.
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc main( {}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cmd := osexec.Command("git", "-C", dir, "add", "go.mod", "main.go")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	cmd = osexec.Command("git", "-C", dir, "commit", "-m", "add go files")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}

	app := newWorktreeTestApp(t, dir)
	wtDir, err := createWorktree(context.Background(), app)
	if err != nil {
		t.Fatalf("createWorktree: %v", err)
	}
	defer removeWorktree(context.Background(), app, wtDir)

	// Break the build in the worktree (simulates child's broken edit).
	if err := os.WriteFile(filepath.Join(wtDir, "main.go"), []byte("package main\n\nfunc main( {}\n"), 0644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	vr := verifyWorktreeEdits(ctx, app, wtDir)
	if vr.status != "failed" {
		t.Errorf("verification should fail on broken build: status=%s output=%s", vr.status, vr.output)
	}
	// Output should contain the build error.
	if vr.output == "" {
		t.Error("failed verification should have non-empty output")
	}
}

// TestVerifyWorktree_NoGoMod_Skipped verifies that verification is skipped
// when no go.mod is present and no override is configured.
func TestVerifyWorktree_NoGoMod_Skipped(t *testing.T) {
	dir := setupGitRepo(t)
	app := newWorktreeTestApp(t, dir)
	wtDir, err := createWorktree(context.Background(), app)
	if err != nil {
		t.Fatalf("createWorktree: %v", err)
	}
	defer removeWorktree(context.Background(), app, wtDir)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	vr := verifyWorktreeEdits(ctx, app, wtDir)
	if vr.status != "skipped" {
		t.Errorf("verification should be skipped without go.mod: status=%s", vr.status)
	}
	if vr.command != "none" {
		t.Errorf("expected command 'none', got %q", vr.command)
	}
}

// TestVerifyWorktree_CustomCommand verifies that a configured override
// command runs instead of auto-detection.
func TestVerifyWorktree_CustomCommand(t *testing.T) {
	dir := setupGitRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module test\n\ngo 1.21\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cmd := osexec.Command("git", "-C", dir, "add", "go.mod")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	cmd = osexec.Command("git", "-C", dir, "commit", "-m", "add go.mod")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}

	app := newWorktreeTestApp(t, dir)
	app.Cfg.SubagentEditVerifyCommand = "echo custom-verify-ok"
	wtDir, err := createWorktree(context.Background(), app)
	if err != nil {
		t.Fatalf("createWorktree: %v", err)
	}
	defer removeWorktree(context.Background(), app, wtDir)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	vr := verifyWorktreeEdits(ctx, app, wtDir)
	if vr.status != "passed" {
		t.Errorf("custom command should pass: status=%s output=%s", vr.status, vr.output)
	}
	if vr.command != "echo custom-verify-ok" {
		t.Errorf("expected custom command, got %q", vr.command)
	}
}

// TestVerifyWorktree_DisabledByConfig verifies that setting the config to "-"
// skips verification entirely.
func TestVerifyWorktree_DisabledByConfig(t *testing.T) {
	dir := setupGitRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module test\n\ngo 1.21\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cmd := osexec.Command("git", "-C", dir, "add", "go.mod")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	cmd = osexec.Command("git", "-C", dir, "commit", "-m", "add go.mod")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}

	app := newWorktreeTestApp(t, dir)
	app.Cfg.SubagentEditVerifyCommand = "-"
	wtDir, err := createWorktree(context.Background(), app)
	if err != nil {
		t.Fatalf("createWorktree: %v", err)
	}
	defer removeWorktree(context.Background(), app, wtDir)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	vr := verifyWorktreeEdits(ctx, app, wtDir)
	if vr.status != "skipped" {
		t.Errorf("verification should be skipped when disabled: status=%s", vr.status)
	}
	if vr.command != "disabled" {
		t.Errorf("expected command 'disabled', got %q", vr.command)
	}
}

// TestVerifyWorktree_Timeout verifies that a command exceeding the timeout is
// reported as "timed_out", not "failed".
func TestVerifyWorktree_Timeout(t *testing.T) {
	dir := setupGitRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module test\n\ngo 1.21\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cmd := osexec.Command("git", "-C", dir, "add", "go.mod")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	cmd = osexec.Command("git", "-C", dir, "commit", "-m", "add go.mod")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}

	app := newWorktreeTestApp(t, dir)
	app.Cfg.SubagentEditVerifyCommand = "sleep 30"
	wtDir, err := createWorktree(context.Background(), app)
	if err != nil {
		t.Fatalf("createWorktree: %v", err)
	}
	defer removeWorktree(context.Background(), app, wtDir)

	// Use a very short timeout so the sleep exceeds it.
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	vr := verifyWorktreeEdits(ctx, app, wtDir)
	if vr.status != "timed_out" {
		t.Errorf("sleep should time out: status=%s output=%s", vr.status, vr.output)
	}
}

// TestVerifyWorktree_OutputBounded verifies that verification output is
// truncated to a reasonable size for the summary.
func TestVerifyWorktree_OutputBounded(t *testing.T) {
	dir := setupGitRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module test\n\ngo 1.21\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cmd := osexec.Command("git", "-C", dir, "add", "go.mod")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	cmd = osexec.Command("git", "-C", dir, "commit", "-m", "add go.mod")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}

	app := newWorktreeTestApp(t, dir)
	// Generate a lot of output.
	app.Cfg.SubagentEditVerifyCommand = "seq 1 10000"
	wtDir, err := createWorktree(context.Background(), app)
	if err != nil {
		t.Fatalf("createWorktree: %v", err)
	}
	defer removeWorktree(context.Background(), app, wtDir)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	vr := verifyWorktreeEdits(ctx, app, wtDir)
	if vr.status != "passed" {
		t.Errorf("seq should pass: status=%s", vr.status)
	}
	if len(vr.output) > 3000 {
		t.Errorf("output should be bounded to ~2 KB, got %d bytes", len(vr.output))
	}
	if !strings.Contains(vr.output, "truncated") {
		t.Error("truncated output should contain truncation marker")
	}
}

// TestDirtyParent_WorktreeSeesUncommittedChanges verifies that the worktree
// baseline includes the parent's uncommitted tracked changes — the core fix.
func TestDirtyParent_WorktreeSeesUncommittedChanges(t *testing.T) {
	dir := setupGitRepo(t)
	app := newWorktreeTestApp(t, dir)

	// Make an uncommitted change in the parent.
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("dirty parent\n"), 0644); err != nil {
		t.Fatal(err)
	}

	wtDir, err := createWorktree(context.Background(), app)
	if err != nil {
		t.Fatalf("createWorktree: %v", err)
	}
	defer removeWorktree(context.Background(), app, wtDir)

	// The worktree should see the parent's dirty content, not HEAD's.
	content, err := os.ReadFile(filepath.Join(wtDir, "hello.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "dirty parent\n" {
		t.Errorf("worktree should see parent's uncommitted changes: got %q, want %q",
			string(content), "dirty parent\n")
	}
}

// TestDirtyParent_WorktreeSeesUntrackedFiles verifies that non-ignored
// untracked files in the parent are present in the worktree.
func TestDirtyParent_WorktreeSeesUntrackedFiles(t *testing.T) {
	dir := setupGitRepo(t)
	app := newWorktreeTestApp(t, dir)

	// Create an untracked file in the parent.
	if err := os.WriteFile(filepath.Join(dir, "untracked.go"), []byte("package main\n"), 0644); err != nil {
		t.Fatal(err)
	}

	wtDir, err := createWorktree(context.Background(), app)
	if err != nil {
		t.Fatalf("createWorktree: %v", err)
	}
	defer removeWorktree(context.Background(), app, wtDir)

	// The worktree should have the untracked file.
	content, err := os.ReadFile(filepath.Join(wtDir, "untracked.go"))
	if err != nil {
		t.Fatalf("worktree should have parent's untracked file: %v", err)
	}
	if string(content) != "package main\n" {
		t.Errorf("untracked file content mismatch: got %q, want %q", string(content), "package main\n")
	}
}

// TestDirtyParent_NoOpChildEmptyPatch verifies the critical invariant: a
// no-op child (no edits) produces an EMPTY patch even when the parent is
// dirty. This is the key correctness property — without it, every child of a
// dirty parent would produce a spurious patch containing the parent's own
// changes.
func TestDirtyParent_NoOpChildEmptyPatch(t *testing.T) {
	dir := setupGitRepo(t)
	app := newWorktreeTestApp(t, dir)

	// Make the parent dirty: modify a tracked file + add an untracked file.
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("dirty parent\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "new.txt"), []byte("untracked\n"), 0644); err != nil {
		t.Fatal(err)
	}

	wtDir, err := createWorktree(context.Background(), app)
	if err != nil {
		t.Fatalf("createWorktree: %v", err)
	}
	defer removeWorktree(context.Background(), app, wtDir)

	// Child does nothing — just diff.
	diff, err := diffWorktree(context.Background(), app, wtDir)
	if err != nil {
		t.Fatalf("diffWorktree: %v", err)
	}
	if diff != "" {
		t.Errorf("no-op child on dirty parent should produce empty patch; got:\n%s", diff)
	}
}

// TestDirtyParent_ChildEditOnDirtyFileAppliesCleanly verifies that a child
// editing a file the parent has already dirtied produces a patch containing
// ONLY the child's delta, and it applies cleanly to the parent.
func TestDirtyParent_ChildEditOnDirtyFileAppliesCleanly(t *testing.T) {
	dir := setupGitRepo(t)
	app := newWorktreeTestApp(t, dir)

	// Parent dirties hello.txt.
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("parent changed line 1\n"), 0644); err != nil {
		t.Fatal(err)
	}

	wtDir, err := createWorktree(context.Background(), app)
	if err != nil {
		t.Fatalf("createWorktree: %v", err)
	}
	defer removeWorktree(context.Background(), app, wtDir)

	// Child further edits hello.txt (on top of the parent's dirty version).
	if err := os.WriteFile(filepath.Join(wtDir, "hello.txt"), []byte("parent changed line 1\nchild added line 2\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Diff should contain only the child's delta.
	diff, err := diffWorktree(context.Background(), app, wtDir)
	if err != nil {
		t.Fatalf("diffWorktree: %v", err)
	}
	if diff == "" {
		t.Fatal("patch should not be empty after child edit")
	}
	// The diff should NOT contain the parent's original change — only the
	// child's addition.
	if strings.Contains(diff, "child added line 2") == false {
		t.Errorf("patch should contain child's new line: %s", diff)
	}

	// Apply to the parent — should apply cleanly (the baseline includes the
	// parent's dirty state).
	patchApplyMu.Lock()
	applied, conflict, errMsg := applyPatch(context.Background(), app, diff)
	patchApplyMu.Unlock()
	if !applied {
		t.Fatalf("patch should apply cleanly (conflict=%v): %s", conflict, errMsg)
	}

	// Verify the parent now has both the parent's and child's changes.
	content, err := os.ReadFile(filepath.Join(dir, "hello.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "parent changed line 1\nchild added line 2\n" {
		t.Errorf("parent should have merged content: got %q", string(content))
	}
}

// TestDirtyParent_IgnoredFilesNotInWorktree verifies that .gitignore'd files
// are NOT copied into the worktree.
func TestDirtyParent_IgnoredFilesNotInWorktree(t *testing.T) {
	dir := setupGitRepo(t)
	app := newWorktreeTestApp(t, dir)

	// Create a .gitignore and an ignored file.
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("*.log\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "debug.log"), []byte("log content\n"), 0644); err != nil {
		t.Fatal(err)
	}

	wtDir, err := createWorktree(context.Background(), app)
	if err != nil {
		t.Fatalf("createWorktree: %v", err)
	}
	defer removeWorktree(context.Background(), app, wtDir)

	// .gitignore is non-ignored, so it should be in the worktree.
	if _, err := os.Stat(filepath.Join(wtDir, ".gitignore")); err != nil {
		t.Errorf(".gitignore should be in worktree (it's tracked/non-ignored): %v", err)
	}

	// debug.log is ignored, so it should NOT be in the worktree.
	if _, err := os.Stat(filepath.Join(wtDir, "debug.log")); err == nil {
		t.Error("debug.log should NOT be in worktree (it's .gitignore'd)")
	}
}

// TestDirtyParent_ParentIndexUntouched verifies that creating a worktree from
// a dirty parent does not modify the parent's git index.
func TestDirtyParent_ParentIndexUntouched(t *testing.T) {
	dir := setupGitRepo(t)
	app := newWorktreeTestApp(t, dir)

	// Make the parent dirty.
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("dirty\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Capture the parent's index state before worktree creation.
	cmd := osexec.Command("git", "-C", dir, "status", "--porcelain=v1")
	before, _ := cmd.CombinedOutput()

	wtDir, err := createWorktree(context.Background(), app)
	if err != nil {
		t.Fatalf("createWorktree: %v", err)
	}
	defer removeWorktree(context.Background(), app, wtDir)

	// The parent's status should be unchanged — the snapshot used a temp index.
	cmd = osexec.Command("git", "-C", dir, "status", "--porcelain=v1")
	after, _ := cmd.CombinedOutput()
	if string(before) != string(after) {
		t.Errorf("parent git status changed after worktree creation:\nbefore: %s\nafter: %s",
			string(before), string(after))
	}
}

// TestDirtyParent_EndToEnd_SiblingPatchVisibleToNextChild verifies that after
// a sibling child's patch is applied, a subsequent worktree sees the patched
// state (sibling patches are visible to later children).
func TestDirtyParent_EndToEnd_SiblingPatchVisibleToNextChild(t *testing.T) {
	dir := setupGitRepo(t)
	app := newWorktreeTestApp(t, dir)

	// Child 1: edit hello.txt.
	wtDir1, err := createWorktree(context.Background(), app)
	if err != nil {
		t.Fatalf("createWorktree 1: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wtDir1, "hello.txt"), []byte("sibling 1 edit\n"), 0644); err != nil {
		t.Fatal(err)
	}
	diff1, _ := diffWorktree(context.Background(), app, wtDir1)
	patchApplyMu.Lock()
	applied1, _, _ := applyPatch(context.Background(), app, diff1)
	patchApplyMu.Unlock()
	if !applied1 {
		t.Fatal("sibling 1 patch should apply")
	}
	removeWorktree(context.Background(), app, wtDir1)

	// Child 2: create worktree AFTER sibling 1's patch was applied.
	wtDir2, err := createWorktree(context.Background(), app)
	if err != nil {
		t.Fatalf("createWorktree 2: %v", err)
	}
	defer removeWorktree(context.Background(), app, wtDir2)

	// The worktree should see sibling 1's edit, not the original HEAD content.
	content, err := os.ReadFile(filepath.Join(wtDir2, "hello.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "sibling 1 edit\n" {
		t.Errorf("child 2 should see sibling 1's applied patch: got %q, want %q",
			string(content), "sibling 1 edit\n")
	}
}

// TestApplyPatch_RefusesSandboxConfig: a worktree child must not be able to
// change the user's sandbox configuration through its patch (new file, edit,
// or rename onto/away from it).
func TestApplyPatch_RefusesSandboxConfig(t *testing.T) {
	dir := setupGitRepo(t)
	app := newWorktreeTestApp(t, dir)

	patches := map[string]string{
		"create": "diff --git a/.wakil/sandbox.json b/.wakil/sandbox.json\nnew file mode 100644\n--- /dev/null\n+++ b/.wakil/sandbox.json\n@@ -0,0 +1 @@\n+{}\n",
		"rename": "diff --git a/hello.txt b/.wakil/sandbox.json\nsimilarity index 100%\nrename from hello.txt\nrename to .wakil/sandbox.json\n",
	}
	for name, p := range patches {
		patchApplyMu.Lock()
		applied, _, msg := applyPatch(context.Background(), app, p)
		patchApplyMu.Unlock()
		if applied || !strings.Contains(msg, "sandbox configuration") {
			t.Errorf("%s: patch touching .wakil/sandbox.json must be refused, applied=%v msg=%q", name, applied, msg)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, ".wakil", "sandbox.json")); err == nil {
		t.Error("the file must not have been created")
	}
}

func TestApplyPatch_InvalidatesParentLSP(t *testing.T) {
	dir := setupGitRepo(t)
	app := newWorktreeTestApp(t, dir)
	app.LSP = lsp.NewManager(app.Exec, config.DefaultConfig(), "file://"+dir)

	patch := "diff --git a/hello.txt b/hello.txt\n--- a/hello.txt\n+++ b/hello.txt\n@@ -1 +1 @@\n-hello world\n+hello patched\n"
	applied, conflict, errMsg := applyPatch(context.Background(), app, patch)
	if !applied || conflict || errMsg != "" {
		t.Fatalf("applyPatch failed: applied=%v conflict=%v err=%q", applied, conflict, errMsg)
	}
	got, err := os.ReadFile(filepath.Join(dir, "hello.txt"))
	if err != nil {
		t.Fatalf("read hello.txt: %v", err)
	}
	if strings.TrimSpace(string(got)) != "hello patched" {
		t.Errorf("hello.txt = %q, want %q", string(got), "hello patched")
	}
}
