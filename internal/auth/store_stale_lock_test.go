package auth

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStore_StaleEmptyLockFileBreaks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")
	store := NewTokenStore(path)

	// An empty lock file simulates a writer that crashed between
	// creating the lock file and writing its payload to it.
	lockPath := path + ".lock"
	if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
		t.Fatalf("WriteFile(%q): %v", lockPath, err)
	}
	stale := time.Now().Add(-35 * time.Second)
	if err := os.Chtimes(lockPath, stale, stale); err != nil {
		t.Fatalf("Chtimes(%q): %v", lockPath, err)
	}

	store.lockWait = 1 * time.Second

	start := time.Now()
	unlock, err := store.lockFile(context.Background())
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("lockFile() with stale empty lock: %v", err)
	}
	if unlock == nil {
		t.Fatalf("lockFile() with stale empty lock: unlock = nil, want non-nil")
	}
	defer unlock()

	if elapsed > 5*time.Second {
		t.Errorf("lockFile() with stale empty lock: took %v, want it to break the stale lock promptly", elapsed)
	}
}
