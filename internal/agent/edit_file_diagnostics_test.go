package agent

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/treeol/wakil/internal/proxy"
)

// newEditFileDiagnosticsApp builds a minimal App backed by exe with auto-approval.
func newEditFileDiagnosticsApp(exe *fakeExecutor) *App {
	return &App{
		Exec:    exe,
		Out:     io.Discard,
		Confirm: func(_, _, _ string, _ bool) bool { return true },
	}
}

// editFileDiagnosticsCall builds an edit_file tool call with properly escaped arguments.
func editFileDiagnosticsCall(t *testing.T, path, oldString, newString string) proxy.ToolCall {
	t.Helper()
	args, err := json.Marshal(struct {
		Path      string `json:"path"`
		OldString string `json:"old_string"`
		NewString string `json:"new_string"`
	}{Path: path, OldString: oldString, NewString: newString})
	if err != nil {
		t.Fatalf("marshal edit_file arguments: %v", err)
	}
	return proxy.ToolCall{Function: proxy.FunctionCall{Name: "edit_file", Arguments: string(args)}}
}

// assertNoBareLineFeed fails if content contains a bare LF outside a CRLF pair.
func assertNoBareLineFeed(t *testing.T, content string) {
	t.Helper()
	if strings.Contains(strings.ReplaceAll(content, "\r\n", ""), "\n") {
		t.Errorf("content contains bare LF line endings: %q", content)
	}
}

// TestEditFile_CRLFResilience_LFSearchText verifies that a CRLF file can be edited
// with LF old_string and new_string and that CRLF endings are preserved.
func TestEditFile_CRLFResilience_LFSearchText(t *testing.T) {
	exe := newFakeExecutor()
	exe.files["diag.go"] = "line one\r\nline two\r\nline three\r\n"
	app := newEditFileDiagnosticsApp(exe)

	got := app.handleEditFile(context.Background(), editFileDiagnosticsCall(t, "diag.go",
		"line one\nline two",
		"line one changed\nline two changed",
	))
	if !strings.Contains(got, "edited diag.go") || !strings.Contains(got, "1 replacement") {
		t.Fatalf("expected successful edit, got: %s", got)
	}
	want := "line one changed\r\nline two changed\r\nline three\r\n"
	if written := exe.writeCalls["diag.go"]; written != want {
		t.Errorf("written content = %q, want %q", written, want)
	}
	assertNoBareLineFeed(t, exe.writeCalls["diag.go"])
}

// TestEditFile_CRLFResilience_LeadingLFReplacement verifies that an old_string with
// leading LF on a CRLF file does not split CRLF boundaries or create double carriage returns.
func TestEditFile_CRLFResilience_LeadingLFReplacement(t *testing.T) {
	exe := newFakeExecutor()
	exe.files["diag.go"] = "header\r\ntarget line\r\nfooter\r\n"
	app := newEditFileDiagnosticsApp(exe)

	got := app.handleEditFile(context.Background(), editFileDiagnosticsCall(t, "diag.go",
		"\ntarget line",
		"\nreplacement line",
	))
	if !strings.Contains(got, "edited diag.go") || !strings.Contains(got, "1 replacement") {
		t.Fatalf("expected successful edit, got: %s", got)
	}
	want := "header\r\nreplacement line\r\nfooter\r\n"
	if written := exe.writeCalls["diag.go"]; written != want {
		t.Errorf("written content = %q, want %q", written, want)
	}
	assertNoBareLineFeed(t, exe.writeCalls["diag.go"])
	if strings.Contains(exe.writeCalls["diag.go"], "\r\r\n") {
		t.Errorf("content contains double carriage return: %q", exe.writeCalls["diag.go"])
	}
}

// TestEditFile_LFFile_CRLFReplacement verifies that editing a uniform LF file with
// a replacement containing CRLF normalizes the inserted lines to uniform LF.
func TestEditFile_LFFile_CRLFReplacement(t *testing.T) {
	exe := newFakeExecutor()
	exe.files["diag.go"] = "line one\nline two\nline three\n"
	app := newEditFileDiagnosticsApp(exe)

	got := app.handleEditFile(context.Background(), editFileDiagnosticsCall(t, "diag.go",
		"line two",
		"line two changed\r\nextra line",
	))
	if !strings.Contains(got, "edited diag.go") || !strings.Contains(got, "1 replacement") {
		t.Fatalf("expected successful edit, got: %s", got)
	}
	want := "line one\nline two changed\nextra line\nline three\n"
	if written := exe.writeCalls["diag.go"]; written != want {
		t.Errorf("written content = %q, want %q", written, want)
	}
	if strings.Contains(exe.writeCalls["diag.go"], "\r") {
		t.Errorf("LF file must not contain carriage returns after replacement: %q", exe.writeCalls["diag.go"])
	}
}

// TestEditFile_CRLFResilience_SingleLineExactMatchMultilineReplacement verifies that
// a single-line exact match on a CRLF file with a multiline LF replacement applies
// CRLF endings to the inserted lines.
func TestEditFile_CRLFResilience_SingleLineExactMatchMultilineReplacement(t *testing.T) {
	exe := newFakeExecutor()
	exe.files["diag.go"] = "alpha\r\ntarget line\r\nomega\r\n"
	app := newEditFileDiagnosticsApp(exe)

	got := app.handleEditFile(context.Background(), editFileDiagnosticsCall(t, "diag.go",
		"target line",
		"replacement one\nreplacement two\nreplacement three",
	))
	if !strings.Contains(got, "edited diag.go") || !strings.Contains(got, "1 replacement") {
		t.Fatalf("expected successful edit, got: %s", got)
	}
	want := "alpha\r\nreplacement one\r\nreplacement two\r\nreplacement three\r\nomega\r\n"
	if written := exe.writeCalls["diag.go"]; written != want {
		t.Errorf("written content = %q, want %q", written, want)
	}
	assertNoBareLineFeed(t, exe.writeCalls["diag.go"])
}

// TestEditFile_MixedLineEndings_NoSilentConversion verifies that a file with mixed
// CRLF and bare LF endings is not silently normalized.
func TestEditFile_MixedLineEndings_NoSilentConversion(t *testing.T) {
	exe := newFakeExecutor()
	initial := "first line\r\nsecond line\nthird line\r\n"
	exe.files["diag.go"] = initial
	app := newEditFileDiagnosticsApp(exe)

	// An LF-only search spanning the mixed boundary must not match via
	// normalization, because the file endings are not uniform.
	got := app.handleEditFile(context.Background(), editFileDiagnosticsCall(t, "diag.go",
		"first line\nsecond line\nthird line",
		"changed one\nchanged two\nchanged three",
	))
	if !strings.Contains(got, "old_string not found") {
		t.Fatalf("expected not-found error for mixed-ending file, got: %s", got)
	}
	if _, written := exe.writeCalls["diag.go"]; written {
		t.Fatalf("mixed-ending file must not be written on a failed match: %q", exe.writeCalls["diag.go"])
	}
	if exe.files["diag.go"] != initial {
		t.Errorf("file changed after failed match: got %q, want %q", exe.files["diag.go"], initial)
	}

	// An exact single-line edit still succeeds and preserves the original
	// mixed endings outside the replacement.
	got = app.handleEditFile(context.Background(), editFileDiagnosticsCall(t, "diag.go",
		"second line",
		"second line updated",
	))
	if !strings.Contains(got, "edited diag.go") || !strings.Contains(got, "1 replacement") {
		t.Fatalf("expected successful edit, got: %s", got)
	}
	want := "first line\r\nsecond line updated\nthird line\r\n"
	if written := exe.writeCalls["diag.go"]; written != want {
		t.Errorf("written content = %q, want %q", written, want)
	}
}

// TestEditFile_DuplicateOccurrences_ReportsLineNumbers verifies that duplicate
// matches report the exact 1-based start line numbers.
func TestEditFile_DuplicateOccurrences_ReportsLineNumbers(t *testing.T) {
	exe := newFakeExecutor()
	exe.files["diag.go"] = "header line\ntarget marker\nfiller one\nfiller two\ntarget marker\nfooter line\n"
	app := newEditFileDiagnosticsApp(exe)

	got := app.handleEditFile(context.Background(), editFileDiagnosticsCall(t, "diag.go",
		"target marker",
		"replacement",
	))
	if !strings.Contains(got, "appears 2 times") {
		t.Errorf("expected duplicate count in error, got: %s", got)
	}
	if !strings.Contains(got, "at lines 2, 5") {
		t.Errorf("expected exact line numbers in error, got: %s", got)
	}
	if !strings.Contains(got, "replace_all") {
		t.Errorf("expected replace_all hint in error, got: %s", got)
	}
	if _, written := exe.writeCalls["diag.go"]; written {
		t.Errorf("file must not be written on duplicate match: %q", exe.writeCalls["diag.go"])
	}
}

// TestEditFile_DuplicateOccurrences_CapLineNumbers verifies that more than eight
// occurrences are capped at eight line numbers with a "+K more" suffix.
func TestEditFile_DuplicateOccurrences_CapLineNumbers(t *testing.T) {
	exe := newFakeExecutor()
	var content strings.Builder
	for range 11 {
		content.WriteString("repeat me\n")
	}
	exe.files["diag.go"] = content.String()
	app := newEditFileDiagnosticsApp(exe)

	got := app.handleEditFile(context.Background(), editFileDiagnosticsCall(t, "diag.go",
		"repeat me",
		"replacement",
	))
	if !strings.Contains(got, "appears 11 times") {
		t.Errorf("expected duplicate count in error, got: %s", got)
	}
	wantLines := "at lines 1, 2, 3, 4, 5, 6, 7, 8, … +3 more"
	if !strings.Contains(got, wantLines) {
		t.Errorf("expected capped line numbers %q in error, got: %s", wantLines, got)
	}
	if _, written := exe.writeCalls["diag.go"]; written {
		t.Errorf("file must not be written on duplicate match: %q", exe.writeCalls["diag.go"])
	}
}

// TestEditFile_Mismatch_ReportsNearestContextWindow verifies that a missing
// old_string reports a numbered window around the candidate anchor line.
func TestEditFile_Mismatch_ReportsNearestContextWindow(t *testing.T) {
	exe := newFakeExecutor()
	exe.files["diag.go"] = "line one filler\n" +
		"line two filler\n" +
		"line three filler\n" +
		"line four filler\n" +
		"line five filler\n" +
		"anchor unique line\n" +
		"line seven filler\n" +
		"line eight filler\n" +
		"line nine filler\n" +
		"line ten filler\n"
	app := newEditFileDiagnosticsApp(exe)

	got := app.handleEditFile(context.Background(), editFileDiagnosticsCall(t, "diag.go",
		"anchor unique line\nthis following line is absent",
		"replacement",
	))
	if !strings.Contains(got, "old_string not found") {
		t.Fatalf("expected not-found error, got: %s", got)
	}
	if !strings.Contains(got, "Nearest match around line 6:") {
		t.Errorf("expected nearest-match header for line 6, got: %s", got)
	}
	for _, want := range []string{
		"     3\tline three filler",
		"     6\tanchor unique line",
		"     9\tline nine filler",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("expected context window to contain %q, got: %s", want, got)
		}
	}
	for _, unwanted := range []string{"line two filler", "line ten filler"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("context window must be bounded to ±3 lines around the anchor, got: %s", got)
		}
	}
	if _, written := exe.writeCalls["diag.go"]; written {
		t.Errorf("file must not be written on a mismatch: %q", exe.writeCalls["diag.go"])
	}
}

// TestEditFile_Mismatch_NoAnchorLine verifies that a missing old_string without a
// matching anchor line falls back to the standard error without panicking.
func TestEditFile_Mismatch_NoAnchorLine(t *testing.T) {
	exe := newFakeExecutor()
	exe.files["diag.go"] = "alpha line\nbeta line\ngamma line\n"
	app := newEditFileDiagnosticsApp(exe)

	got := app.handleEditFile(context.Background(), editFileDiagnosticsCall(t, "diag.go",
		"completely absent anchor text",
		"replacement",
	))
	if !strings.Contains(got, "ERROR: old_string not found in diag.go") {
		t.Errorf("expected standard not-found error, got: %s", got)
	}
	if strings.Contains(got, "Nearest match") {
		t.Errorf("expected no nearest-match hint without an anchor line, got: %s", got)
	}
	if _, written := exe.writeCalls["diag.go"]; written {
		t.Errorf("file must not be written on a mismatch: %q", exe.writeCalls["diag.go"])
	}
}
