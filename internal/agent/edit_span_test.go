package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/treeol/wakil/internal/exec"
	"github.com/treeol/wakil/internal/proxy"
)

func editSpanContent() string {
	var b strings.Builder
	for i := 1; i <= 300; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	return b.String()
}

func newEditSpanApp(t *testing.T, content string) (*App, string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "big.go"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	exe, err := exec.NewDirectExecutor(dir)
	if err != nil {
		t.Fatalf("NewDirectExecutor: %v", err)
	}
	t.Cleanup(func() { _ = exe.Close() })
	app := &App{
		Exec:    exe,
		Out:     io.Discard,
		Confirm: func(_, _, _ string, _ bool) bool { return true },
	}
	return app, dir
}

func editSpanToolCall(oldString, newString string, replaceAll bool) proxy.ToolCall {
	args := map[string]any{
		"path":       "big.go",
		"old_string": oldString,
		"new_string": newString,
	}
	if replaceAll {
		args["replace_all"] = true
	}
	raw, _ := json.Marshal(args)
	return proxy.ToolCall{Function: proxy.FunctionCall{Name: "edit_file", Arguments: string(raw)}}
}

func linesRange(start, end int) string {
	var b strings.Builder
	for i := start; i <= end; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	return b.String()
}

func editedRange(prefix string, start, end int) string {
	var b strings.Builder
	for i := start; i <= end; i++ {
		fmt.Fprintf(&b, "%s %d\n", prefix, i)
	}
	return b.String()
}

func executeEditSpan(t *testing.T, app *App, tc proxy.ToolCall) toolResult {
	t.Helper()
	res := app.ExecuteToolCall(context.Background(), tc)
	if !res.ok {
		t.Fatalf("edit_file failed: %s", res.text)
	}
	app.recentTraces = append(app.recentTraces, MakeTraceEntry(tc, res))
	return res
}

func TestOldStringEditFileRecordsRealLineSpansAndTriggersS2(t *testing.T) {
	app, _ := newEditSpanApp(t, editSpanContent())

	executeEditSpan(t, app, editSpanToolCall(linesRange(120, 125), editedRange("edited-a", 120, 125), false))
	// Overlaps edit 1: lines 123-125 now read "edited-a …", 126-128 are untouched.
	executeEditSpan(t, app, editSpanToolCall(editedRange("edited-a", 123, 125)+linesRange(126, 128), editedRange("edited-b", 123, 128), false))
	// Overlaps edit 2: lines 124-128 now read "edited-b …".
	executeEditSpan(t, app, editSpanToolCall(editedRange("edited-b", 124, 128), editedRange("edited-c", 124, 128), false))

	wantSpans := [][2]int{{120, 125}, {123, 128}, {124, 128}}
	if len(app.recentTraces) != len(wantSpans) {
		t.Fatalf("recentTraces = %d, want %d", len(app.recentTraces), len(wantSpans))
	}
	for i, e := range app.recentTraces {
		if e.StartLine != wantSpans[i][0] || e.EndLine != wantSpans[i][1] {
			t.Errorf("trace %d span = [%d,%d], want %v", i, e.StartLine, e.EndLine, wantSpans[i])
		}
	}
	symptom, detected, rule, _ := detectStruggleScan(app.recentTraces)
	if !detected || symptom == "" {
		t.Fatalf("detectStruggleScan = symptom %q detected=%v rule=%q, want non-empty edit_thrash/rewrites symptom", symptom, detected, rule)
	}
	if rule != "edit_thrashing" && rule != "rewrites" {
		t.Fatalf("rule = %q, want edit_thrashing or rewrites (symptom %q)", rule, symptom)
	}
}

func TestOldStringDisjointEditsDoNotTriggerS2(t *testing.T) {
	app, _ := newEditSpanApp(t, editSpanContent())

	for _, line := range []int{20, 120, 260} {
		executeEditSpan(t, app, editSpanToolCall(fmt.Sprintf("line %d\n", line), fmt.Sprintf("edited line %d\n", line), false))
	}

	want := [][2]int{{20, 20}, {120, 120}, {260, 260}}
	if len(app.recentTraces) != len(want) {
		t.Fatalf("recentTraces = %d, want %d traces=%+v", len(app.recentTraces), len(want), app.recentTraces)
	}
	for i, e := range app.recentTraces {
		if e.StartLine != want[i][0] || e.EndLine != want[i][1] {
			t.Errorf("trace %d span = [%d,%d], want %v", i, e.StartLine, e.EndLine, want[i])
		}
	}
	symptom, detected, _, _ := detectStruggleScan(app.recentTraces)
	if detected || symptom != "" {
		t.Fatalf("detectStruggleScan = symptom %q detected=%v, want \"\"/false", symptom, detected)
	}
}

func TestOldStringReplaceAllMultiMatchLeavesZeroSpan(t *testing.T) {
	content := editSpanContent()
	content = strings.Replace(content, "line 5\n", "TARGET\n", 1)
	content = strings.Replace(content, "line 250\n", "TARGET\n", 1)
	app, _ := newEditSpanApp(t, content)

	tc := editSpanToolCall("TARGET", "REPLACED", true)
	res := app.ExecuteToolCall(context.Background(), tc)
	if !res.ok {
		t.Fatalf("replace_all edit failed: %s", res.text)
	}
	entry := MakeTraceEntry(tc, res)
	if entry.StartLine != 0 || entry.EndLine != 0 {
		t.Fatalf("span = [%d,%d], want [0,0]", entry.StartLine, entry.EndLine)
	}
}
