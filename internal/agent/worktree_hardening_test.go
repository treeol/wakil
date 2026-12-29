package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	wakilexec "github.com/treeol/wakil/internal/exec"
)

// failWorktreeRemoveExecutor delegates to DirectExecutor except
// `git worktree remove`, which fails.
type failWorktreeRemoveExecutor struct {
	*wakilexec.DirectExecutor
}

func (e *failWorktreeRemoveExecutor) RunShell(ctx context.Context, cmd string) (string, error) {
	if strings.Contains(cmd, "worktree remove") {
		return "simulated remove failure", errors.New("simulated remove failure")
	}
	return e.DirectExecutor.RunShell(ctx, cmd)
}

func TestRemoveWorktreeFallbackCleansOrphanedMetadata(t *testing.T) {
	dir := setupGitRepo(t)
	app := newWorktreeTestApp(t, dir)

	wtDir, err := createWorktree(context.Background(), app)
	if err != nil {
		t.Fatalf("createWorktree: %v", err)
	}
	wtMetaDir := filepath.Join(dir, ".git", "worktrees", filepath.Base(wtDir))
	if _, err := os.Stat(wtMetaDir); err != nil {
		t.Fatalf("metadata dir should exist before removal: %v", err)
	}

	de, ok := app.Exec.(*wakilexec.DirectExecutor)
	if !ok {
		t.Fatalf("expected DirectExecutor, got %T", app.Exec)
	}
	app.Exec = &failWorktreeRemoveExecutor{DirectExecutor: de}

	removeWorktree(context.Background(), app, wtDir)

	if _, err := os.Stat(wtDir); err == nil {
		t.Error("worktree dir should be removed by fallback")
	} else if !os.IsNotExist(err) {
		t.Errorf("stat worktree dir: %v", err)
	}
	if _, err := os.Stat(wtMetaDir); err == nil {
		t.Error("orphaned .git/worktrees metadata dir should be removed by fallback")
	} else if !os.IsNotExist(err) {
		t.Errorf("stat metadata dir: %v", err)
	}
}

func TestRemoveWorktreeRejectsTamperedGitDirOutsideRepo(t *testing.T) {
	dir := setupGitRepo(t)
	app := newWorktreeTestApp(t, dir)

	wtDir, err := createWorktree(context.Background(), app)
	if err != nil {
		t.Fatalf("createWorktree: %v", err)
	}

	victimDir := "/tmp/other-repo/.git/worktrees/wakil-wt-victim"
	if _, err := os.Stat("/tmp/other-repo"); err == nil {
		t.Skip("/tmp/other-repo already exists; skipping tampered-gitdir test")
	}
	if err := os.MkdirAll(victimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll("/tmp/other-repo") })
	if err := os.WriteFile(filepath.Join(victimDir, "keep.txt"), []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Tamper: point .git at a real dir outside this repo's worktrees dir.
	if err := os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: "+victimDir+"\n"), 0644); err != nil {
		t.Fatal(err)
	}

	de, ok := app.Exec.(*wakilexec.DirectExecutor)
	if !ok {
		t.Fatalf("expected DirectExecutor, got %T", app.Exec)
	}
	app.Exec = &failWorktreeRemoveExecutor{DirectExecutor: de}

	removeWorktree(context.Background(), app, wtDir)

	if _, err := os.Stat(victimDir); err != nil {
		t.Errorf("victimDir was deleted (tampered .git must not redirect deletion): %v", err)
	}
	if _, err := os.Stat(filepath.Join(victimDir, "keep.txt")); err != nil {
		t.Errorf("victimDir/keep.txt was deleted: %v", err)
	}
}

// sandboxFakeExecutor simulates a WorktreeSandboxTmp host.
type sandboxFakeExecutor struct {
	*fakeExecutor
	tempDir string
	handler func(ctx context.Context, cmd string) (string, error, bool)
	// recorded removals / cleanup observations
	removed      []string
	rmCmds       []string
	rmCtxErr     []error
	shellCtxErrs []error
}

func (e *sandboxFakeExecutor) WorktreeKind() wakilexec.WorktreeKind {
	return wakilexec.WorktreeSandboxTmp
}
func (e *sandboxFakeExecutor) IsWorktreeChild() bool { return false }
func (e *sandboxFakeExecutor) SandboxTempDir() string {
	if e.tempDir != "" {
		return e.tempDir
	}
	return "/tmp"
}
func (e *sandboxFakeExecutor) NewWorktreeExecutor(dir string) (wakilexec.Executor, error) {
	return e, nil
}
func (e *sandboxFakeExecutor) RunShell(ctx context.Context, cmd string) (string, error) {
	e.shellCtxErrs = append(e.shellCtxErrs, ctx.Err())
	if e.handler != nil {
		if out, err, handled := e.handler(ctx, cmd); handled {
			if strings.Contains(cmd, "rm -rf") {
				e.removed = append(e.removed, cmd)
			}
			if strings.Contains(cmd, "rm -f") {
				e.rmCmds = append(e.rmCmds, cmd)
				e.rmCtxErr = append(e.rmCtxErr, ctx.Err())
			}
			return out, err
		}
	}
	if strings.Contains(cmd, "rm -rf") {
		e.removed = append(e.removed, cmd)
	}
	if strings.Contains(cmd, "rm -f") {
		e.rmCmds = append(e.rmCmds, cmd)
		e.rmCtxErr = append(e.rmCtxErr, ctx.Err())
	}
	return e.fakeExecutor.RunShell(ctx, cmd)
}

func TestPruneStaleDockerWorktreeMetadataRespectsSandboxTmpAndOwnerPID(t *testing.T) {
	livePID := os.Getpid()
	ex := &sandboxFakeExecutor{
		fakeExecutor: newFakeExecutor(),
		tempDir:      "/custom-tmp",
		handler: func(ctx context.Context, cmd string) (string, error, bool) {
			switch {
			case strings.Contains(cmd, "rev-parse --git-common-dir"):
				return "/work/.git", nil, true
			case strings.Contains(cmd, "ls -d") && strings.Contains(cmd, "worktrees"):
				// Verify commonDir resolution used.
				if !strings.Contains(cmd, "/work/.git") || !strings.Contains(cmd, "/worktrees/wakil-wt-") {
					t.Errorf("list cmd should use commonDir, got: %s", cmd)
				}
				return "/work/.git/worktrees/wakil-wt-live\n/work/.git/worktrees/wakil-wt-dead", nil, true
			case strings.Contains(cmd, "cat") && strings.Contains(cmd, "wakil-wt-live/gitdir"):
				return "/custom-tmp/wakil-wt-live/.git", nil, true
			case strings.Contains(cmd, "cat") && strings.Contains(cmd, "wakil-wt-dead/gitdir"):
				return "/custom-tmp/wakil-wt-dead/.git", nil, true
			case strings.Contains(cmd, "test -e"):
				return "no", nil, true
			case strings.Contains(cmd, ".wakil-owner-pid") && strings.Contains(cmd, "wakil-wt-live"):
				return fmt.Sprintf("%d", livePID), nil, true
			case strings.Contains(cmd, ".wakil-owner-pid") && strings.Contains(cmd, "wakil-wt-dead"):
				return "99999999", nil, true
			case strings.Contains(cmd, "rm -rf"):
				return "", nil, true
			}
			return "", nil, false
		},
	}
	app := &App{Exec: ex, Out: &strings.Builder{}}

	pruneStaleDockerWorktreeMetadata(context.Background(), app)

	for _, r := range ex.removed {
		if strings.Contains(r, "wakil-wt-live") {
			t.Errorf("live owner's metadata must NOT be removed, got removal: %s", r)
		}
	}
	foundDead := false
	for _, r := range ex.removed {
		if strings.Contains(r, "wakil-wt-dead") {
			foundDead = true
		}
	}
	if !foundDead {
		t.Errorf("dead owner's metadata SHOULD be removed; removals=%v", ex.removed)
	}
}

func TestCaptureWorktreeSnapshotCleansTempIndexOnCancelledCtx(t *testing.T) {
	ex := &sandboxFakeExecutor{
		fakeExecutor: newFakeExecutor(),
		tempDir:      "/tmp",
		handler: func(ctx context.Context, cmd string) (string, error, bool) {
			switch {
			case strings.HasPrefix(cmd, "mktemp"):
				return "/tmp/wakil-snap-idx-test", nil, true
			case strings.HasPrefix(cmd, "cp "):
				// Fails because caller ctx is already cancelled.
				if ctx.Err() != nil {
					return "", ctx.Err(), true
				}
				return "", nil, true
			case strings.Contains(cmd, "rm -f"):
				return "", nil, true
			}
			return "", nil, false
		},
	}
	app := &App{Exec: ex, Out: &strings.Builder{}}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := captureWorktreeSnapshot(ctx, app)
	if err == nil {
		t.Fatal("expected snapshot error due to cancelled ctx on cp")
	}

	found := false
	for i, c := range ex.rmCmds {
		if strings.Contains(c, "/tmp/wakil-snap-idx-test") {
			found = true
			if ex.rmCtxErr[i] != nil {
				t.Errorf("cleanup rm invoked with cancelled ctx: %v (cmd=%s)", ex.rmCtxErr[i], c)
			}
		}
	}
	if !found {
		t.Errorf("expected rm -f '/tmp/wakil-snap-idx-test' invoked with non-cancelled ctx; rmCmds=%v ctxErrs=%v", ex.rmCmds, ex.rmCtxErr)
	}
}
