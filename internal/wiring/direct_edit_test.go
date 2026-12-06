package wiring

// Block 4: with the writer on and direct_edit_max_lines at the default,
// main keeps edit_file for small edits, large edits are rejected toward
// write, and an unranged re-read of a just-written file is served from
// the diff instead of a second full read.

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

func TestDirectEdit_SmallEditDiffServeAndLargeRejection(t *testing.T) {
	dir := initTempGitRepo(t)

	var mu sync.Mutex
	var mainReqs []capturedReq
	mainStep, writerStep := 0, 0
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
			// Large direct edit: replace whole file with 30 lines.
			var lines []string
			for i := 0; i < 30; i++ {
				lines = append(lines, fmt.Sprintf("line %d", i))
			}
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
	if metrics.DirectEdits != 1 {
		t.Errorf("direct_edits = %d, want 1 successful main edit (rejected edit excluded)", metrics.DirectEdits)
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
	// Small edit applied.
	smallRes := lastToolResultText(mainReqs[3])
	if !strings.Contains(smallRes, "edited hello.txt") {
		t.Errorf("small direct edit must succeed, got:\n%s", smallRes)
	}
	// Large edit rejected toward write.
	largeRes := lastToolResultText(mainReqs[4])
	if !strings.Contains(largeRes, "direct-edit limit") || !strings.Contains(largeRes, "use write") {
		t.Errorf("large direct edit must be rejected toward write, got:\n%s", largeRes)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "hello.txt"))
	if string(got) != "fixed value\nSECOND LINE\n" {
		t.Errorf("hello.txt = %q, want small edit applied and large rejected", got)
	}
}
