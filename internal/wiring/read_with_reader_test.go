package wiring

// Block 3: read_with_reader through the real headless path. Scripted main
// is asked to read ten files "with the reader, one digest per file up to the per-turn cap":
// it must make exactly one read_with_reader call, no subagent dispatch, and
// the digest's spill must resolve via read_raw.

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

	"github.com/treeol/wakil/internal/agent"
	"github.com/treeol/wakil/internal/config"
	wexec "github.com/treeol/wakil/internal/exec"
	"github.com/treeol/wakil/internal/proxy"
)

func TestReadWithReader_TenFilesNoSubagent(t *testing.T) {
	dir := t.TempDir()
	var targets []string
	for i := 0; i < 10; i++ {
		name := fmt.Sprintf("f%d.txt", i)
		targets = append(targets, name)
		content := fmt.Sprintf("file %d line one\nfile %d answer is token-%d\n", i, i, i)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var mu sync.Mutex
	var mainReqs []capturedReq
	mainStep := 0
	readerCalls := 0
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
		switch req.Model {
		case "reader-model":
			readerCalls++
			if strings.Contains(string(body), "f3.txt") {
				sseWriteFrames(w, []string{contentChunk("f3.txt answer is token-3 (lines 12-13)")}, 800, 40, 0, 0.02)
			} else {
				sseWriteFrames(w, []string{contentChunk("digest (lines 1-2)")}, 800, 40, 0, 0.02)
			}
		default:
			mainReqs = append(mainReqs, req)
			mainStep++
			switch mainStep {
			case 1:
				args := fmt.Sprintf(`{"targets":[%s],"question":"what token does f3.txt hold?"}`,
					func() string {
						var q []string
						for _, tg := range targets {
							q = append(q, fmt.Sprintf("%q", tg))
						}
						return strings.Join(q, ",")
					}())
				sseWriteFrames(w, toolCallFrames("m1", "read_with_reader", args), 100, 20, 0, 0.05)
			case 2:
				// Resolve the spill via read_raw, like a careful main would.
				res := lastToolResultText(req)
				start := strings.Index(res, "[full content at: ")
				if start < 0 {
					t.Errorf("read_with_reader result missing spill ref:\n%s", res)
					sseWriteFrames(w, []string{contentChunk("no ref")}, 100, 10, 0, 0.01)
					return
				}
				rest := res[start+len("[full content at: "):]
				ref := rest[:strings.Index(rest, "]")]
				sseWriteFrames(w, toolCallFrames("m2", "read_raw", fmt.Sprintf(`{"ref":%q,"start_line":2,"end_line":3}`, ref)), 100, 20, 0, 0.05)
			default:
				sseWriteFrames(w, []string{contentChunk("f3 holds token-3")}, 100, 10, 0, 0.05)
			}
		}
	}))
	defer srv.Close()

	t.Setenv("XDG_DATA_HOME", t.TempDir())
	cfg := config.DefaultConfig()
	cfg.ExecMode = "direct"
	cfg.WorkDir = dir
	cfg.HostWorkDir = dir
	cfg.Endpoints = map[string]config.EndpointConfig{
		"test": {Kind: config.EndpointKindOpenAI, BaseURL: srv.URL, Model: "main-model"},
	}
	cfg.EndpointName = "test"
	cfg.Roles.Reader.Model = "reader-model"
	exe, err := wexec.NewDirectExecutor(dir)
	if err != nil {
		t.Fatal(err)
	}
	app := &agent.App{
		Cfg: cfg,
		Client: &proxy.Client{
			BaseURL: srv.URL, Kind: config.EndpointKindOpenAI,
			Model: "main-model", ConfiguredModel: "main-model",
			ChatID: agent.NewChatID(), HTTP: &http.Client{},
		},
		Exec:        exe,
		Tools:       agent.BuildTools(cfg, dir, nil, ""),
		Confirm:     func(_, _, _ string, _ bool) bool { return true },
		Out:         io.Discard,
		AgentPrompt: "You are a test agent.",
		RetryDelay:  noDelay,
	}
	app.Costs = proxy.NewCostTracker()

	resultPath := filepath.Join(t.TempDir(), "result.json")
	var out strings.Builder
	code := RunHeadlessApp(context.Background(), app, "read these ten files with the reader, without a subagent: what token does f3.txt hold?", false, HeadlessOptions{Auto: true, ResultJSON: resultPath}, &out)
	if code != ExitOK {
		t.Fatalf("exit=%d; out:\n%s", code, out.String())
	}
	if readerCalls != 8 {
		t.Errorf("reader calls = %d, want exactly 8 (per-target, capped)", readerCalls)
	}
	if len(mainReqs) < 3 {
		t.Fatalf("mainReqs=%d, want >= 3", len(mainReqs))
	}
	// Exactly one read_with_reader call and no subagent anywhere.
	// Count actual tool calls (assistant tool_calls), not tool offers.
	callNames := map[string]int{}
	seenIDs := map[string]bool{}
	for _, rq := range mainReqs {
		for _, m := range rq.Messages {
			for _, tc := range m.ToolCalls {
				if tc.ID != "" && seenIDs[tc.ID] {
					continue // history echo in later requests
				}
				seenIDs[tc.ID] = true
				callNames[tc.Function.Name]++
			}
		}
	}
	if callNames["dispatch_subagent"] > 0 || callNames["dispatch_subagents"] > 0 {
		t.Errorf("main must not dispatch a subagent, calls: %v", callNames)
	}
	if callNames["read_with_reader"] != 1 {
		t.Errorf("read_with_reader calls = %d, want exactly 1 (all calls: %v)", callNames["read_with_reader"], callNames)
	}
	// Tools offered to main include read_with_reader (role on).
	var names []string
	for _, tl := range mainReqs[0].Tools {
		names = append(names, tl.Function.Name)
	}
	if !strings.Contains(strings.Join(names, ","), "read_with_reader") {
		t.Errorf("main tools missing read_with_reader: %v", names)
	}
	// Main's second request carries the digest (reader output reached main).
	res := lastToolResultText(mainReqs[1])
	if !strings.Contains(res, "token-3") || !strings.Contains(res, "full content at:") {
		t.Errorf("main did not receive reader digest + spill:\n%s", res)
	}
	// Roles hint reached main's system messages.
	sys := ""
	for _, m := range mainReqs[0].Messages {
		if m.Role == "system" && m.Content != nil {
			sys += *m.Content + "\n"
		}
	}
	if !strings.Contains(sys, "Roles active") || !strings.Contains(sys, "reader (reader-model)") {
		t.Errorf("main system missing roles hint:\n%s", sys)
	}
	rawRes, err := os.ReadFile(resultPath)
	if err != nil {
		t.Fatal(err)
	}
	var res2 ResultJSON
	if err := json.Unmarshal(rawRes, &res2); err != nil {
		t.Fatal(err)
	}
	if res2.ReaderCalls == nil || *res2.ReaderCalls != 8 {
		t.Errorf("reader_calls=%v want 8", res2.ReaderCalls)
	}
	if res2.CostByRole[proxy.CostCatReader] <= 0 {
		t.Errorf("reader cost not attributed: %v", res2.CostByRole)
	}
	if res2.ReadRawCalls == nil || *res2.ReadRawCalls != 1 {
		t.Errorf("read_raw_calls=%v want 1", res2.ReadRawCalls)
	}
}
