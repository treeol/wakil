package agent

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/treeol/wakil/internal/config"
	wexec "github.com/treeol/wakil/internal/exec"
)

func mustDirectExec(t *testing.T, dir string) wexec.Executor {
	t.Helper()
	ex, err := wexec.NewDirectExecutor(dir)
	if err != nil {
		t.Fatal(err)
	}
	return ex
}

type failRemoveExec struct {
	wexec.Executor
}

func (f *failRemoveExec) RunShell(ctx context.Context, cmd string) (string, error) {
	if strings.Contains(cmd, "rm -rf") && strings.Contains(cmd, "added.txt") {
		return "", errors.New("simulated rm failure")
	}
	return f.Executor.RunShell(ctx, cmd)
}

type fakePrivateHostExec struct {
	wexec.Executor
	root string
}

func (f *fakePrivateHostExec) PlanPrivateWorkspace() (*wexec.PrivateWorkspacePlan, error) {
	return wexec.NewPrivateWorkspacePlan(f.root, nil, func(_ context.Context, dir, _ string) (wexec.Executor, error) {
		return wexec.NewDirectExecutor(dir)
	})
}

func TestRestoreGitTreeSnapshotContinuesAfterRemoveFailure(t *testing.T) {
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init")
	runGit("config", "user.email", "t@t")
	runGit("config", "user.name", "t")
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("orig\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "tracked.txt")
	cmd := exec.Command("git", "-c", "commit.gpgsign=false", "commit", "-m", "init")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}

	base := mustDirectExec(t, dir)
	app := newTestApp("http://unused.invalid", base, func(_, _, _ string, _ bool) bool { return true })
	snap, err := captureWorkspaceSnapshot(context.Background(), app)
	if err != nil {
		t.Fatalf("captureWorkspaceSnapshot: %v", err)
	}
	defer cleanupSnapshot(app, snap)

	if err := os.WriteFile(filepath.Join(dir, "added.txt"), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("modified\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	app.Exec = &failRemoveExec{Executor: base}
	err = restoreGitTreeSnapshot(context.Background(), app, snap)
	if err == nil {
		t.Fatal("expected restoreGitTreeSnapshot to return an error")
	}
	if !strings.Contains(err.Error(), "added.txt") {
		t.Fatalf("error should mention added.txt, got %v", err)
	}

	data, err := os.ReadFile(filepath.Join(dir, "tracked.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "orig\n" {
		t.Fatalf("tracked.txt = %q, want %q", data, "orig\n")
	}
}

func TestRestoreFSWorkspaceSnapshotExceedsLimits(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "keep.txt"), []byte("orig\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	app := newTestApp("http://unused.invalid", mustDirectExec(t, dir), func(_, _, _ string, _ bool) bool { return true })
	snap, err := captureFSWorkspaceSnapshot(context.Background(), app)
	if err != nil {
		t.Fatalf("captureFSWorkspaceSnapshot: %v", err)
	}

	// Overwrite keep.txt with a symlink to another file and create an oversized file.
	if err := os.WriteFile(filepath.Join(dir, "other.txt"), []byte("orig\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "keep.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("other.txt", filepath.Join(dir, "keep.txt")); err != nil {
		t.Fatal(err)
	}
	hugePath := filepath.Join(dir, "sub", "deep", "huge.bin")
	if err := os.MkdirAll(filepath.Dir(hugePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hugePath, make([]byte, writerFSMaxBytes+1024), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := restoreFSWorkspaceSnapshot(context.Background(), app, snap); err != nil {
		t.Fatalf("restoreFSWorkspaceSnapshot: %v", err)
	}

	if _, err := os.Stat(hugePath); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("huge.bin stat err = %v, want fs.ErrNotExist", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "sub")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("sub stat err = %v, want fs.ErrNotExist", err)
	}

	fi, err := os.Lstat(filepath.Join(dir, "keep.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("keep.txt is still a symlink after rollback, want regular file")
	}
	data, err := os.ReadFile(filepath.Join(dir, "keep.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "orig\n" {
		t.Fatalf("keep.txt = %q, want %q", data, "orig\n")
	}
}

func TestWriterRecoveryAutoClearsWhenJournalRemoved(t *testing.T) {
	dir := t.TempDir()
	ex := &fakePrivateHostExec{Executor: mustDirectExec(t, dir), root: dir}
	app := newTestApp("http://unused.invalid", ex, func(_, _, _ string, _ bool) bool { return true })
	journal := filepath.Join(dir, ".wakil-writer-stage-deadbeef")
	if err := os.Mkdir(journal, 0o755); err != nil {
		t.Fatal(err)
	}
	app.parallelWriters.recovery = ".wakil-writer-stage-deadbeef"

	if got := app.writerMutationConflict(context.Background(), []string{"a.txt"}); !strings.Contains(got, "recovery") {
		t.Fatalf("writerMutationConflict = %q, want it to contain %q", got, "recovery")
	}

	if err := os.RemoveAll(journal); err != nil {
		t.Fatal(err)
	}
	if got := app.writerMutationConflict(context.Background(), []string{"a.txt"}); got != "" {
		t.Fatalf("writerMutationConflict = %q, want %q", got, "")
	}
	if app.parallelWriters.recovery != "" {
		t.Fatalf("parallelWriters.recovery = %q, want %q", app.parallelWriters.recovery, "")
	}
}

func TestParallelWriterStopEpochRejectsInFlightAdmission(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ex := &fakePrivateHostExec{Executor: mustDirectExec(t, dir), root: dir}
	var app *App
	confirmFn := func(tool, _, _ string, _ bool) bool {
		if tool == "run_shell" {
			app.stopParallelWriters()
		}
		return true
	}
	app = newTestApp("http://unused.invalid", ex, confirmFn)
	app.Cfg.Roles.Writer = &config.WriterRoleConfig{Model: "writer-m"}
	app.ConfirmBackgroundWriter = func(_, _, _ string, _ bool) bool { return true }

	got := app.startParallelWriter(context.Background(), "writer-m", "edit a", []string{"a.txt"}, []string{"echo check"}, "")
	if got != "ERROR: parallel writer was reset during admission" {
		t.Fatalf("startParallelWriter = %q, want %q", got, "ERROR: parallel writer was reset during admission")
	}
	if len(app.parallelWriters.active) != 0 {
		t.Fatalf("len(parallelWriters.active) = %d, want 0", len(app.parallelWriters.active))
	}
}

func TestApplyWriterChangesJournalCleanup(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	before, err := captureWriterOwned(root, []string{"a.txt"})
	if err != nil {
		t.Fatalf("captureWriterOwned: %v", err)
	}
	next := before["a.txt"]
	next.data = []byte("v2\n")
	changes := writerTree{"a.txt": next}

	accepted, recovery, err := applyWriterChanges(root, []string{"a.txt"}, before, changes)
	if err != nil {
		t.Fatalf("applyWriterChanges: %v", err)
	}
	if recovery != "" {
		t.Fatalf("recovery = %q, want %q", recovery, "")
	}
	if string(accepted["a.txt"].data) != "v2\n" {
		t.Fatalf("accepted[a.txt].data = %q, want %q", accepted["a.txt"].data, "v2\n")
	}

	if got, err := findWriterRecovery(dir); err != nil || got != "" {
		t.Fatalf("findWriterRecovery = %q, %v; want %q, nil", got, err, "")
	}
}

type failUnlinkExec struct {
	wexec.Executor
	wroteATxt bool
}

func (f *failUnlinkExec) RunShell(ctx context.Context, cmd string) (string, error) {
	if strings.Contains(cmd, "if [ -L") && strings.Contains(cmd, "a.txt") {
		return "", errors.New("simulated unlink failure")
	}
	return f.Executor.RunShell(ctx, cmd)
}

func (f *failUnlinkExec) WriteFileBytes(ctx context.Context, path string, content []byte) (string, error) {
	if path == "a.txt" {
		f.wroteATxt = true
	}
	return f.Executor.WriteFileBytes(ctx, path, content)
}

func TestRestoreFSWorkspaceSnapshotEmptyDirs(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "keep.txt"), []byte("orig\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "preexisting_empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	app := &App{Exec: mustDirectExec(t, dir)}
	snap, err := captureFSWorkspaceSnapshot(ctx, app)
	if err != nil {
		t.Fatalf("captureFSWorkspaceSnapshot: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "newempty", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := restoreFSWorkspaceSnapshot(ctx, app, snap); err != nil {
		t.Fatalf("restoreFSWorkspaceSnapshot: %v", err)
	}
	fi, err := os.Stat(filepath.Join(dir, "preexisting_empty"))
	if err != nil {
		t.Fatalf("preexisting_empty stat: %v", err)
	}
	if !fi.IsDir() {
		t.Fatalf("preexisting_empty is not a dir")
	}
	if _, err := os.Stat(filepath.Join(dir, "newempty")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("newempty stat err = %v, want fs.ErrNotExist", err)
	}
}

func TestRestoreFSWorkspaceSnapshotUnlinkErrorSkipsWrite(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("orig"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ex := &failUnlinkExec{Executor: mustDirectExec(t, dir)}
	app := &App{Exec: ex}
	snap, err := captureFSWorkspaceSnapshot(ctx, app)
	if err != nil {
		t.Fatalf("captureFSWorkspaceSnapshot: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	err = restoreFSWorkspaceSnapshot(ctx, app, snap)
	if err == nil || !strings.Contains(err.Error(), "rollback unlink a.txt") {
		t.Fatalf("restoreFSWorkspaceSnapshot err = %v, want error containing %q", err, "rollback unlink a.txt")
	}
	if ex.wroteATxt {
		t.Fatal("WriteFileBytes was called for a.txt, want it to be skipped after unlink failure")
	}
}

func TestApplyWriterChangesJournalCleanupError(t *testing.T) {
	origRemoveWriterJournal := removeWriterJournal
	t.Cleanup(func() { removeWriterJournal = origRemoveWriterJournal })
	removeWriterJournal = func(*os.Root, string) error {
		return errors.New("simulated journal rm failure")
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	before, err := captureWriterOwned(root, []string{"a.txt"})
	if err != nil {
		t.Fatalf("captureWriterOwned: %v", err)
	}
	next := before["a.txt"]
	next.data = []byte("v2\n")
	changes := writerTree{"a.txt": next}

	accepted, recovery, err := applyWriterChanges(root, []string{"a.txt"}, before, changes)
	if err == nil || !strings.Contains(err.Error(), "failed to remove staging journal") {
		t.Fatalf("applyWriterChanges err = %v, want error containing %q", err, "failed to remove staging journal")
	}
	if recovery == "" {
		t.Fatal("recovery = \"\", want non-empty journal name")
	}
	if _, ok := accepted["a.txt"]; !ok {
		t.Fatal("accepted[a.txt] missing, want present")
	}
	data, err := os.ReadFile(filepath.Join(dir, "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "v2\n" {
		t.Fatalf("a.txt = %q, want %q", data, "v2\n")
	}
}
