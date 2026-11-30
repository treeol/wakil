package agent

// session_truncated_test.go — Block 1: every session-file reader that may
// observe a file still being written (saved-trace analogue) must skip an
// incomplete trailing line without failing, and list/resume must keep the
// other sessions. The writer is atomic (temp + rename, persist.go), so a
// torn file is a crash artifact; these tests pin the skip-and-report shape.

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/diag"
	"github.com/treeol/wakil/internal/proxy"
)

func truncatedSessionBytes(t *testing.T, id, ws string) []byte {
	t.Helper()
	good, err := json.Marshal(&Session{
		ChatID: id, Workspace: ws, Created: userMsgTime(), Updated: userMsgTime(),
		Conv: []proxy.Message{userMsg("hello " + id)},
	})
	if err != nil {
		t.Fatal(err)
	}
	// A cut record appended after the good doc: the whole file is now one
	// unparsable tail — the shape of a resume onto a crashed save.
	return append(good, []byte("\n{\"chat_id\":\"torn")...)
}

func userMsgTime() (t time.Time) { return time.Now() }

// TestListSessionsSkipsTruncatedTail proves the full-scan reader skips the
// truncated file, still lists the good session, and reports the skip in
// debug output.
func TestListSessionsSkipsTruncatedTail(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WAKIL_SESSIONS_DIR", dir)
	ws := t.TempDir()
	good := &Session{ChatID: "good-0001", Workspace: ws, Created: userMsgTime(), Updated: userMsgTime(),
		Conv: []proxy.Message{userMsg("good one")}}
	if err := WriteSession(good); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "torn-0002.json"),
		truncatedSessionBytes(t, "torn-0002", ws), 0o600); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	prev := diag.Redirect(&buf)
	defer diag.Redirect(prev)

	got, err := ListSessions()
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(got) != 1 || got[0].ChatID != "good-0001" {
		t.Fatalf("got %+v, want only good-0001", got)
	}
	if !strings.Contains(buf.String(), "unmarshal torn-0002.json") {
		t.Fatalf("the skip was not reported in debug output: %q", buf.String())
	}
}

// TestLoadSessionByNameFallsThroughOnTruncatedFile proves the fast path
// defers to the scan on an unparsable file (it never returns a partial
// session or an error for a torn file).
func TestLoadSessionByNameFallsThroughOnTruncatedFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WAKIL_SESSIONS_DIR", dir)
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "torn-0003.json"),
		truncatedSessionBytes(t, "torn-0003", ws), 0o600); err != nil {
		t.Fatal(err)
	}
	s, ok, err := loadSessionByName("torn-0003")
	if err != nil || ok || s != nil {
		t.Fatalf("loadSessionByName(truncated) = (%+v, %v, %v), want (nil, false, nil)", s, ok, err)
	}
	if _, err := LoadSession("torn-0003"); err == nil {
		t.Fatal("LoadSession on only a truncated file must fail (no decodable session)")
	}
}

// TestReconcileResumeIndexSkipsTruncatedTail proves the resume-index reader
// skips a truncated file and keeps indexing the good session.
func TestReconcileResumeIndexSkipsTruncatedTail(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WAKIL_SESSIONS_DIR", dir)
	ws := t.TempDir()
	good := &Session{ChatID: "good-0004", Workspace: ws, Created: userMsgTime(), Updated: userMsgTime(),
		Conv: []proxy.Message{userMsg("good one")}}
	if err := WriteSession(good); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "torn-0005.json"),
		truncatedSessionBytes(t, "torn-0005", ws), 0o600); err != nil {
		t.Fatal(err)
	}
	idx, err := ReconcileResumeIndex()
	if err != nil {
		t.Fatalf("ReconcileResumeIndex: %v", err)
	}
	found := false
	for _, e := range idx {
		if e.ID == "good-0004" {
			found = true
		}
		if e.ID == "torn-0005" {
			t.Fatalf("the truncated file was indexed: %+v", e)
		}
	}
	if !found {
		t.Fatalf("good-0004 missing from %v", idx)
	}
}
