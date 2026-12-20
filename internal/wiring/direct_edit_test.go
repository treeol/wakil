package wiring

// Block 4: with the writer on and direct_edit_max_lines at the default (20),
// main keeps edit_file for small and larger direct edits (with soft threshold
// guidance), and an unranged re-read of a just-written file is served from
// the diff instead of a second full read. When direct_edit_max_lines is 0,
// direct edits are strictly disabled.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestDirectEdit_SmallEditDiffServeAndLargeSoftGuidance(t *testing.T) {
	dir := initTempGitRepo(t)

	var mu sync.Mutex
	var mainReqs []capturedReq
	mainStep, writerStep := 0, 0
	var lines []string
	for i := 0; i < 30; i++ {
		lines = append(lines, fmt.Sprintf("line %d", i))
	}
	expectedContent := strings.Join(lines, "\n") + "\n"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req capturedReq
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		defer mu.Unlock()
		if req.Model == "writer-model" {
			writerStep++
			if writerStep == 1 {
				sseWriteFrames(w, toolCallFrames("w1", "write_file", `{"path":"hello.txt","content":"fixed value\nsecond line\n"}`), 300, 20, 0, 0.02)
				return
			}
			sseWriteFrames(w, []string{contentChunk("edited hello")}, 300, 20, 0, 0.02)
			return
		}
		mainReqs = append(mainReqs, req)
		mainStep++
		switch mainStep {
		case 1:
			sseWriteFrames(w, toolCallFrames("m1", "write", `{"spec":"fix hello","files":["hello.txt"],"checks":["true"]}`), 100, 20, 0, 0.05)
		case 2:
			// Re-read the just-written file (unranged): diff-serve.
			sseWriteFrames(w, toolCallFrames("m2", "read_file", `{"path":"hello.txt"}`), 100, 20, 0, 0.05)
		case 3:
			// Small direct edit: 1 line -> 1 line = 2 changed lines <= 20.
			sseWriteFrames(w, toolCallFrames("m3", "edit_file", `{"path":"hello.txt","old_string":"second line","new_string":"SECOND LINE"}`), 100, 20, 0, 0.05)
		case 4:
			// Large direct edit: replace whole file with 30 lines (> 20 threshold).
			args := fmt.Sprintf(`{"path":"hello.txt","old_string":"fixed value\nSECOND LINE","new_string":%q}`, strings.Join(lines, "\n"))
			sseWriteFrames(w, toolCallFrames("m4", "edit_file", args), 100, 20, 0, 0.05)
		default:
			sseWriteFrames(w, []string{contentChunk("done")}, 100, 20, 0, 0.05)
		}
	}))
	defer srv.Close()

	app := newRealHeadlessWriterApp(t, srv.URL, dir, "writer-model")
	var out strings.Builder
	resultPath := filepath.Join(t.TempDir(), "result.json")
	code := RunHeadlessApp(context.Background(), app, "fix hello then tweak", false, HeadlessOptions{Auto: true, ResultJSON: resultPath}, &out)
	if code != ExitOK {
		t.Fatalf("exit=%d; out:\n%s", code, out.String())
	}
	raw, err := os.ReadFile(resultPath)
	if err != nil {
		t.Fatal(err)
	}
	var metrics struct {
		DirectEdits int `json:"direct_edits"`
	}
	if err := json.Unmarshal(raw, &metrics); err != nil {
		t.Fatal(err)
	}
	if metrics.DirectEdits != 2 {
		t.Errorf("direct_edits = %d, want 2 successful main edits (both small and large succeed with soft guidance)", metrics.DirectEdits)
	}
	if len(mainReqs) < 5 {
		t.Fatalf("mainReqs=%d, want >= 5", len(mainReqs))
	}
	// Main was offered edit_file (writer on, default limit > 0) and write.
	var names []string
	for _, tl := range mainReqs[0].Tools {
		names = append(names, tl.Function.Name)
	}
	joined := strings.Join(names, ",")
	if !strings.Contains(joined, "edit_file") || !strings.Contains(joined, "write") {
		t.Errorf("main tools must include edit_file and write, got %v", names)
	}
	if strings.Contains(joined, "write_file") {
		t.Errorf("write_file must stay hidden, got %v", names)
	}

	writeRes := lastToolResultText(mainReqs[1])
	if !strings.Contains(writeRes, "All checks passed. Review the diff above directly") {
		t.Errorf("write result missing review instruction:\n%s", writeRes)
	}
	// The re-read was served from the diff, not as a full file read.
	readRes := lastToolResultText(mainReqs[2])
	if !strings.Contains(readRes, "served from the writer diff") {
		t.Errorf("re-read must be diff-served, got:\n%s", readRes)
	}
	// Small edit applied cleanly.
	smallRes := lastToolResultText(mainReqs[3])
	if !strings.Contains(smallRes, "edited hello.txt") {
		t.Errorf("small direct edit must succeed, got:\n%s", smallRes)
	}
	// Large edit succeeds with soft threshold note.
	largeRes := lastToolResultText(mainReqs[4])
	if !strings.Contains(largeRes, "edited hello.txt") || !strings.Contains(largeRes, "exceeding soft threshold of 20") {
		t.Errorf("large direct edit must succeed with soft threshold note, got:\n%s", largeRes)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "hello.txt"))
	if string(got) != expectedContent {
		t.Errorf("hello.txt = %q, want %q", got, expectedContent)
	}
}

func TestDirectEdit_StrictZeroRejection(t *testing.T) {
	dir := initTempGitRepo(t)
	_ = os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("initial\n"), 0644)

	var mu sync.Mutex
	var mainReqs []capturedReq
	mainStep := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req capturedReq
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		defer mu.Unlock()
		mainReqs = append(mainReqs, req)
		mainStep++
		switch mainStep {
		case 1:
			// Main attempts to call edit_file when direct_edit_max_lines is 0.
			sseWriteFrames(w, toolCallFrames("m1", "edit_file", `{"path":"hello.txt","old_string":"initial","new_string":"mutated"}`), 100, 20, 0, 0.05)
		default:
			sseWriteFrames(w, []string{contentChunk("done")}, 100, 20, 0, 0.05)
		}
	}))
	defer srv.Close()

	app := newRealHeadlessWriterApp(t, srv.URL, dir, "writer-model")
	zero := 0
	app.Cfg.Roles.Writer.DirectEditMaxLines = &zero

	var out strings.Builder
	resultPath := filepath.Join(t.TempDir(), "result.json")
	code := RunHeadlessApp(context.Background(), app, "test strict direct edit zero", false, HeadlessOptions{Auto: true, ResultJSON: resultPath}, &out)
	if code != ExitOK {
		t.Fatalf("exit=%d; out:\n%s", code, out.String())
	}

	// Tool list offered to main should NOT include edit_file.
	var names []string
	for _, tl := range mainReqs[0].Tools {
		names = append(names, tl.Function.Name)
	}
	joined := strings.Join(names, ",")
	if strings.Contains(joined, "edit_file") {
		t.Errorf("edit_file must be hidden from main when direct_edit_max_lines=0, got %v", names)
	}

	// Call result must show strict direct edit rejection.
	res := lastToolResultText(mainReqs[1])
	if !strings.Contains(res, "roles.writer.direct_edit_max_lines=0") || !strings.Contains(res, "use write") {
		t.Errorf("edit_file call result = %q, want strict rejection naming direct_edit_max_lines=0", res)
	}

	got, _ := os.ReadFile(filepath.Join(dir, "hello.txt"))
	if string(got) != "initial\n" {
		t.Errorf("file mutated despite strict rejection: %q", got)
	}
}
