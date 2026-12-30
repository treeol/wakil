package sessionhistory

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenEffectivePragmas(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	var journalMode string
	if err := s.db.QueryRow("PRAGMA journal_mode").Scan(&journalMode); err != nil {
		t.Fatalf("PRAGMA journal_mode: %v", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		t.Errorf("journal_mode = %q, want %q", journalMode, "wal")
	}

	for name, want := range map[string]int{
		"synchronous":  1, // NORMAL
		"busy_timeout": 5000,
	} {
		var got int
		if err := s.db.QueryRow("PRAGMA " + name).Scan(&got); err != nil {
			t.Fatalf("PRAGMA %s: %v", name, err)
		}
		if got != want {
			t.Errorf("%s = %d, want %d", name, got, want)
		}
	}
}

func TestListMetaLimitedQueryPlanUsesCompositeIndex(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	rows, err := s.db.Query(
		"EXPLAIN QUERY PLAN SELECT chat_id, workspace, created, updated, label, summary, summary_generated, tainted, source_hash, size_bytes FROM sessions WHERE workspace = ? ORDER BY updated DESC, chat_id ASC LIMIT ?",
		"/ws", 20)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	defer rows.Close()

	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("scan query plan row: %v", err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("query plan rows: %v", err)
	}

	plan := strings.Join(details, "\n")
	if !strings.Contains(plan, "idx_sessions_workspace_updated_chat") {
		t.Errorf("query plan does not use composite index:\n%s", plan)
	}
	if strings.Contains(plan, "USE TEMP B-TREE FOR ORDER BY") {
		t.Errorf("query plan uses temporary B-tree for ordering:\n%s", plan)
	}
}
