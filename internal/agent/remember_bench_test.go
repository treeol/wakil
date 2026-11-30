package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/treeol/wakil/internal/sessionhistory"
)

// The /remember benchmarks run on the same 500-session fixture as the resume
// benchmarks (genResumeFixture). They measure the two shapes the operator
// sees: cold (resume index + SQLite index deleted, so reconcile decodes and
// re-indexes every session) and warm (indexes present, reconcile takes the
// stat-only path). Run by hand:
//
//	go test -run '^$' -bench 'Remember' -benchtime 3x ./internal/agent/

// seedRememberStore builds the 500-session fixture and opens a throwaway
// session-history store for it.
func seedRememberStore(tb testing.TB) (*App, resumeFixture, string) {
	tb.Helper()
	fx := genResumeFixture(tb, 500, 1)
	app := testHandoffApp()
	app.Session = &Session{ChatID: "current", Workspace: fx.Workspace}
	app.Client.ChatID = "current"
	app.Cfg.ExecMode = "direct"
	app.Cfg.WorkDir = fx.Workspace
	dbPath := filepath.Join(tb.TempDir(), "sessionhistory", "test.db")
	st, err := sessionhistory.Open(dbPath)
	if err != nil {
		tb.Fatal(err)
	}
	// Close whichever store is current at the end of the test (the cold
	// benchmark swaps it per iteration).
	tb.Cleanup(func() { app.SessionHistory.Close() })
	app.SessionHistory = st
	return app, fx, dbPath
}

func BenchmarkRememberCold(b *testing.B) {
	app, fx, dbPath := seedRememberStore(b)
	ctx := context.Background()
	if _, err := app.rememberSearchRaw(ctx, "session 1 question", fx.Workspace, "current"); err != nil {
		b.Fatal(err)
	}
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		// Cold: drop the resume index and the SQLite db (including WAL
		// sidecars, so the file content cannot be resurrected), reopen
		// empty.
		_ = os.Remove(filepath.Join(fx.Dir, resumeIndexFile))
		_ = app.SessionHistory.Close()
		for _, suf := range []string{"", "-wal", "-shm"} {
			_ = os.Remove(dbPath + suf)
		}
		st, err := sessionhistory.Open(dbPath)
		if err != nil {
			b.Fatal(err)
		}
		app.SessionHistory = st
		b.StartTimer()
		res, err := app.rememberSearchRaw(ctx, "session 1 question", fx.Workspace, "current")
		if err != nil {
			b.Fatal(err)
		}
		if len(res) == 0 {
			b.Fatal("cold search returned no results")
		}
	}
}

func BenchmarkRememberWarm(b *testing.B) {
	app, fx, _ := seedRememberStore(b)
	ctx := context.Background()
	if _, err := app.rememberSearchRaw(ctx, "session 1 question", fx.Workspace, "current"); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := app.rememberSearchRaw(ctx, "session 1 question", fx.Workspace, "current")
		if err != nil {
			b.Fatal(err)
		}
		if len(res) == 0 {
			b.Fatal("warm search returned no results")
		}
	}
}

// BenchmarkRememberWarmOneChange measures the warm case the size-thresholded
// FTS path protects against regressing: one changed session out of 500.
// The batch is 1, below indexManyTriggerFloor, so the per-turn FTS triggers
// (O(batch)) fire — not a full-index rebuild (O(whole index)).
func BenchmarkRememberWarmOneChange(b *testing.B) {
	app, fx, _ := seedRememberStore(b)
	ctx := context.Background()
	if _, err := app.rememberSearchRaw(ctx, "session 1 question", fx.Workspace, "current"); err != nil {
		b.Fatal(err)
	}
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		// Touch one session file: change its content bytes (append a
		// newline — the top-level JSON value still decodes, and the
		// file's hash changes) so the next reconcile batches exactly 1.
		// An mtime-only touch would leave SourceHash unchanged and the
		// batch would be 0, measuring nothing.
		ents, _ := os.ReadDir(fx.Dir)
		for _, e := range ents {
			if len(e.Name()) > 5 && e.Name()[0] == 'c' { // chat-*.json
				if data, err := os.ReadFile(filepath.Join(fx.Dir, e.Name())); err == nil {
					_ = os.WriteFile(filepath.Join(fx.Dir, e.Name()), append(data, '\n'), 0o644)
				}
				break
			}
		}
		b.StartTimer()
		res, err := app.rememberSearchRaw(ctx, "session 1 question", fx.Workspace, "current")
		if err != nil {
			b.Fatal(err)
		}
		if len(res) == 0 {
			b.Fatal("search returned no results")
		}
	}
}

// TestRememberResultsUnchanged pins results-equality across a reconcile:
// a cold search (index built from scratch) and a warm search (index
// present) must return the same ranked chat-id set. Deterministic, not a
// wall-clock assertion.
func TestRememberResultsUnchanged(t *testing.T) {
	app, fx, _ := seedRememberStore(t)
	ctx := context.Background()
	cold, err := app.rememberSearchRaw(ctx, "session 1 question", fx.Workspace, "current")
	if err != nil {
		t.Fatal(err)
	}
	if len(cold) == 0 {
		t.Fatal("cold search returned no results")
	}
	// Count-based safety net: after the cold reconcile, every fixture
	// session is indexed (before == after in count, not in time).
	meta, err := app.SessionHistory.ListMeta(ctx, fx.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	if len(meta) != fx.Count {
		t.Fatalf("cold indexed %d sessions, want %d", len(meta), fx.Count)
	}
	warm, err := app.rememberSearchRaw(ctx, "session 1 question", fx.Workspace, "current")
	if err != nil {
		t.Fatal(err)
	}
	meta2, err := app.SessionHistory.ListMeta(ctx, fx.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	if len(meta2) != fx.Count {
		t.Fatalf("warm indexed %d sessions, want %d (warm reconcile must not re-index unchanged)", len(meta2), fx.Count)
	}
	if len(cold) != len(warm) {
		t.Fatalf("cold %d results, warm %d", len(cold), len(warm))
	}
	for i := range cold {
		if cold[i].ChatID != warm[i].ChatID {
			t.Fatalf("rank %d: cold %s != warm %s", i, cold[i].ChatID, warm[i].ChatID)
		}
	}
}
