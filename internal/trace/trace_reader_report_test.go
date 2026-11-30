package trace

// trace_reader_report_test.go — Block 1: a reader of a trace file that may
// still be being written must skip an incomplete trailing line without
// failing, and must report the skip in debug output. ReadFile previously only
// returned the skip count, writing nothing to diag.

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/treeol/wakil/internal/diag"
)

// TestReadFileTruncatedLastRecord writes a trace file whose last record was
// cut mid-write (no trailing newline) — the shape a reader sees from a
// still-being-written file — and asserts the two complete records are
// returned, skipped == 1, and exactly one diag line reports the skip.
func TestReadFileTruncatedLastRecord(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "live.jsonl")
	cut := `{"type":"store_header","session_id":"s","sft_eligible":false}` + "\n" +
		`{"type":"turn","session_id":"s","turn_index":0}` + "\n" +
		`{"type":"turn","session_id":"s","turn_index":1,"tool_ca` // cut mid-record, no newline
	if err := os.WriteFile(path, []byte(cut), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	var buf bytes.Buffer
	prev := diag.Redirect(&buf)
	defer diag.Redirect(prev)

	recs, skipped, err := ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if len(recs) != 2 {
		t.Fatalf("records = %d, want 2 (the truncated tail must be skipped, not returned)", len(recs))
	}
	if skipped != 1 {
		t.Fatalf("skipped = %d, want 1", skipped)
	}
	if recs[1].TurnIndex != 0 {
		t.Fatalf("record shape lost: %+v", recs[1])
	}
	out := buf.String()
	if !strings.Contains(out, "skipped 1 unparsable line(s) in "+path) {
		t.Fatalf("the skip was not reported in debug output: %q", out)
	}
	if n := strings.Count(out, "unparsable line(s)"); n != 1 {
		t.Fatalf("want exactly one report line, got %d: %q", n, out)
	}
}

// TestReadFileCleanFileReportsNothing proves a clean file does not emit a
// skip report (no false positives on a quiet read).
func TestReadFileCleanFileReportsNothing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "clean.jsonl")
	body := `{"type":"store_header","session_id":"s","sft_eligible":false}` + "\n" +
		`{"type":"turn","session_id":"s","turn_index":0}` + "\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	var buf bytes.Buffer
	prev := diag.Redirect(&buf)
	defer diag.Redirect(prev)

	recs, skipped, err := ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if len(recs) != 2 || skipped != 0 {
		t.Fatalf("records=%d skipped=%d, want 2 and 0", len(recs), skipped)
	}
	if buf.Len() != 0 {
		t.Fatalf("a clean file reported a skip: %q", buf.String())
	}
}
