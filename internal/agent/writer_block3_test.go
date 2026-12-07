package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/treeol/wakil/internal/exec"
)

func TestFSWorkspaceSnapshotRestoresMode(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ex, err := exec.NewDirectExecutor(dir)
	if err != nil {
		t.Fatalf("NewDirectExecutor: %v", err)
	}
	app := newTestApp("http://unused", ex, func(_, _, _ string, _ bool) bool { return true })

	scriptPath := filepath.Join(dir, "script.sh")
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\necho hello\n"), 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := os.Chmod(scriptPath, 0o755); err != nil {
		t.Fatalf("Chmod: %v", err)
	}

	snap, err := captureFSWorkspaceSnapshot(ctx, app)
	if err != nil {
		t.Fatalf("captureFSWorkspaceSnapshot: %v", err)
	}
	if got := snap.modes["script.sh"].Perm(); got != 0o755 {
		t.Fatalf("snap.modes[script.sh] = %o, want 0755", got)
	}

	// Simulate the writer modifying the file. WriteFileBytes alone
	// truncates an existing file in place and preserves its mode on a
	// DirectExecutor, so first remove the file to model a writer that
	// recreates it (the mode-losing path the rollback must repair).
	if err := app.Exec.DeletePath(ctx, "script.sh"); err != nil {
		t.Fatalf("DeletePath: %v", err)
	}
	if _, err := app.Exec.WriteFileBytes(ctx, "script.sh", []byte("#!/bin/sh\necho modified\n")); err != nil {
		t.Fatalf("WriteFileBytes: %v", err)
	}
	info, err := os.Stat(scriptPath)
	if err != nil {
		t.Fatalf("Stat after writer modify: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o644 {
		t.Fatalf("mode after writer modify = %o, want 0644 (writer lost the executable bit)", got)
	}

	if err := restoreFSWorkspaceSnapshot(ctx, app, snap); err != nil {
		t.Fatalf("restoreFSWorkspaceSnapshot: %v", err)
	}

	data, err := os.ReadFile(scriptPath)
	if err != nil {
		t.Fatalf("ReadFile after restore: %v", err)
	}
	if string(data) != "#!/bin/sh\necho hello\n" {
		t.Errorf("content after restore = %q, want %q", string(data), "#!/bin/sh\necho hello\n")
	}
	info, err = os.Stat(scriptPath)
	if err != nil {
		t.Fatalf("Stat after restore: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o755 {
		t.Errorf("mode after restore = %o, want 0755", got)
	}
}

func TestFSWorkspaceSnapshotRestoresModeNonExecutable(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ex, err := exec.NewDirectExecutor(dir)
	if err != nil {
		t.Fatalf("NewDirectExecutor: %v", err)
	}
	app := newTestApp("http://unused", ex, func(_, _, _ string, _ bool) bool { return true })

	filePath := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(filePath, []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := os.Chmod(filePath, 0o644); err != nil {
		t.Fatalf("Chmod: %v", err)
	}

	snap, err := captureFSWorkspaceSnapshot(ctx, app)
	if err != nil {
		t.Fatalf("captureFSWorkspaceSnapshot: %v", err)
	}
	if got := snap.modes["notes.txt"].Perm(); got != 0o644 {
		t.Fatalf("snap.modes[notes.txt] = %o, want 0644", got)
	}

	if _, err := app.Exec.WriteFileBytes(ctx, "notes.txt", []byte("modified\n")); err != nil {
		t.Fatalf("WriteFileBytes: %v", err)
	}
	info, err := os.Stat(filePath)
	if err != nil {
		t.Fatalf("Stat after writer modify: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o644 {
		t.Fatalf("mode after writer modify = %o, want 0644", got)
	}

	if err := restoreFSWorkspaceSnapshot(ctx, app, snap); err != nil {
		t.Fatalf("restoreFSWorkspaceSnapshot: %v", err)
	}

	data, err := os.ReadFile(filePath)
	if err != nil {
		t.Fatalf("ReadFile after restore: %v", err)
	}
	if string(data) != "hello\n" {
		t.Errorf("content after restore = %q, want %q", string(data), "hello\n")
	}
	info, err = os.Stat(filePath)
	if err != nil {
		t.Fatalf("Stat after restore: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o644 {
		t.Errorf("mode after restore = %o, want 0644", got)
	}
}
