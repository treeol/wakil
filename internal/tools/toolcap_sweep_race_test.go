package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestSweepToolCacheConcurrentWithActiveReadWrite(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("WAKIL_SESSIONS_DIR", "")

	root := ToolCacheRoot()
	if root == "" {
		t.Fatal("ToolCacheRoot() returned empty root")
	}

	now := time.Now()
	old := now.Add(-10 * 24 * time.Hour)
	mkStale := func(name string) (dir, file string) {
		dir = filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		file = filepath.Join(dir, "read_file-1.txt")
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(file, old, old); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(dir, old, old); err != nil {
			t.Fatal(err)
		}
		return dir, file
	}
	staleDir, _ := mkStale("chat-stale")
	resumedDir, resumedFile := mkStale("chat-resumed")
	const resumedContent = "x"

	keep := map[string]bool{"chat-resumed": true}
	errCh := make(chan error, 3)
	var wg sync.WaitGroup

	wg.Add(3)
	go func() {
		defer wg.Done()
		if _, err := SweepToolCache(root, 24*time.Hour, time.Now(), keep); err != nil {
			errCh <- fmt.Errorf("SweepToolCache: %w", err)
		}
	}()

	var activePath string
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			p := SpillToCache("chat-active", "read_file", "active payload")
			if p == "" {
				errCh <- fmt.Errorf("SpillToCache returned empty path on iteration %d", i)
				return
			}
			activePath = p
			got, _, err := ReadHostCacheFileBounded(p, 1<<20)
			if err != nil {
				errCh <- fmt.Errorf("ReadHostCacheFileBounded(active): %w", err)
				return
			}
			if got != "active payload" {
				errCh <- fmt.Errorf("active payload = %q, want %q", got, "active payload")
				return
			}
		}
	}()

	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			got, _, err := ReadHostCacheFileBounded(resumedFile, 1<<20)
			if err != nil {
				errCh <- fmt.Errorf("ReadHostCacheFileBounded(resumed): %w", err)
				return
			}
			if got != resumedContent {
				errCh <- fmt.Errorf("resumed payload = %q, want %q", got, resumedContent)
				return
			}
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}

	if _, err := os.Stat(staleDir); !os.IsNotExist(err) {
		t.Errorf("chat-stale should be removed, stat err = %v", err)
	}
	if _, err := os.Stat(resumedDir); err != nil {
		t.Errorf("chat-resumed should survive: %v", err)
	}
	got, _, err := ReadHostCacheFileBounded(resumedFile, 1<<20)
	if err != nil {
		t.Fatalf("read resumed file after sweep: %v", err)
	}
	if got != resumedContent {
		t.Errorf("resumed payload after sweep = %q, want %q", got, resumedContent)
	}

	if activePath == "" {
		t.Fatal("no active spill recorded")
	}
	activeDir := filepath.Join(root, "chat-active")
	if _, err := os.Stat(activeDir); err != nil {
		t.Errorf("chat-active should survive: %v", err)
	}
	got, _, err = ReadHostCacheFileBounded(activePath, 1<<20)
	if err != nil {
		t.Fatalf("read active file after sweep: %v", err)
	}
	if got != "active payload" {
		t.Errorf("active payload after sweep = %q, want %q", got, "active payload")
	}
}
