package wiring

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/proxy"
)

func readerFixture(t *testing.T, dir, name string, lines int) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(strings.Repeat(strings.Repeat("a", 59)+"\n", lines)), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readFollowupRequest(t *testing.T, w http.ResponseWriter, r *http.Request) (capturedReq, bool) {
	t.Helper()
	var req capturedReq
	if r.URL.Path != "/v1/chat/completions" {
		http.NotFound(w, r)
		return req, false
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		t.Error(err)
		w.WriteHeader(http.StatusBadRequest)
		return req, false
	}
	return req, true
}

func TestReaderFollowup_UsesPriorTurnVolume(t *testing.T) {
	dir := t.TempDir()
	for i := range 5 {
		readerFixture(t, dir, fmt.Sprintf("f%d.txt", i), 320)
	}
	var step, readerCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, ok := readFollowupRequest(t, w, r)
		if !ok {
			return
		}
		if req.Model == "reader-model" {
			readerCalls.Add(1)
			sseWriteFrames(w, []string{contentChunk("medium digest (lines 1-2)")}, 5000, 30, 0, 0.02)
			return
		}
		i := int(step.Add(1))
		if i > 1 {
			got := strings.Contains(lastToolResultText(req), "medium digest")
			// The first three reads cross 15k together; the fourth and fifth follow it.
			if want := i >= 5; got != want {
				t.Errorf("read %d condensed = %t, want %t", i-1, got, want)
			}
		}
		if i <= 5 {
			sseWriteFrames(w, toolCallFrames(fmt.Sprintf("m%d", i), "read_file", fmt.Sprintf(`{"path":"f%d.txt"}`, i-1)), 100, 20, 0, 0.01)
			return
		}
		sseWriteFrames(w, []string{contentChunk("done")}, 100, 20, 0, 0.01)
	}))
	defer srv.Close()
	app := roleEndpointApp(t, srv.URL, srv.URL, dir, false)
	app.Cfg.Roles.Writer = nil
	app.Cfg.Roles.Reader.Model = "reader-model"
	app.Cfg.Roles.Reader.TurnThresholdTokens = 15000
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var out strings.Builder
	if code := RunHeadlessApp(ctx, app, "read five files", false, HeadlessOptions{Auto: true}, &out); code != ExitOK {
		t.Fatalf("headless exit %d: %s", code, &out)
	}
	if got := readerCalls.Load(); got != 2 {
		t.Errorf("reader requests = %d, want 2", got)
	}
}

func TestReaderFollowup_SubagentUsesNamedReaderEndpoint(t *testing.T) {
	t.Run("allowed", func(t *testing.T) { testSubagentNamedReader(t, true) })
	t.Run("denied", func(t *testing.T) { testSubagentNamedReader(t, false) })
}

func testSubagentNamedReader(t *testing.T, allow bool) {
	t.Helper()
	dir := t.TempDir()
	readerFixture(t, dir, "big.txt", 650)
	var readerCalls, wrongRoute, mainStep, subStep atomic.Int32
	reader := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, ok := readFollowupRequest(t, w, r)
		if !ok {
			return
		}
		readerCalls.Add(1)
		if req.Model != "reader-model" {
			t.Errorf("reader endpoint got model %q", req.Model)
		}
		sseWriteFrames(w, []string{contentChunk("named reader digest (lines 1-2)")}, 10000, 20, 0, 0.02)
	}))
	defer reader.Close()
	serveSub := func(w http.ResponseWriter, req capturedReq) {
		if req.Model != "sub-model" {
			wrongRoute.Add(1)
			sseWriteFrames(w, []string{contentChunk("wrong endpoint")}, 100, 20, 0, 0.02)
			return
		}
		if subStep.Add(1) == 1 {
			sseWriteFrames(w, toolCallFrames("s1", "read_file", `{"path":"big.txt"}`), 100, 20, 0, 0.03)
			return
		}
		want := "named reader digest"
		if !allow {
			want = strings.Repeat("a", 59)
		}
		if !strings.Contains(lastToolResultText(req), want) {
			t.Error("subagent did not receive expected digest or raw fallback")
		}
		sseWriteFrames(w, []string{contentChunk(`{"objective":"inspect big.txt","findings":[{"summary":"inspected","location":"big.txt:1","kind":"fact","weight":"high"}]}`)}, 100, 20, 0, 0.03)
	}
	main := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, ok := readFollowupRequest(t, w, r)
		if !ok {
			return
		}
		if req.Model == "sub-model" {
			serveSub(w, req)
			return
		}
		if req.Model != "main-model" {
			wrongRoute.Add(1)
		}
		switch mainStep.Add(1) {
		case 1:
			sseWriteFrames(w, toolCallFrames("m1", "dispatch_subagent", `{"task":"inspect big.txt","class":"read","files":["big.txt"]}`), 100, 20, 0, 0.01)
		case 2:
			if strings.Contains(lastToolResultText(req), "queued") {
				sseWriteFrames(w, toolCallFrames("m2", "wait_for_completion", `{}`), 100, 20, 0, 0.01)
				return
			}
			fallthrough
		default:
			sseWriteFrames(w, []string{contentChunk("done")}, 100, 20, 0, 0.01)
		}
	}))
	defer main.Close()
	app := roleEndpointApp(t, main.URL, main.URL, dir, false)
	app.Cfg.Roles.Writer = nil
	app.SubagentModelOverride = "sub-model"
	app.Cfg.Endpoints["reader"] = config.EndpointConfig{Kind: config.EndpointKindOpenAI, BaseURL: reader.URL, Model: "reader-model"}
	app.Cfg.Roles.Reader.Model = "reader-model"
	app.Cfg.Roles.Reader.Endpoint = "reader"
	resultPath := filepath.Join(t.TempDir(), "result.json")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var out strings.Builder
	code := RunHeadlessApp(ctx, app, "delegate inspection", false, HeadlessOptions{Auto: true, AllowExternal: allow, ResultJSON: resultPath}, &out)
	if !allow {
		if code != ExitDeclined || readerCalls.Load() != 0 || subStep.Load() < 2 || wrongRoute.Load() != 0 {
			t.Fatalf("denied reader: exit=%d reader requests=%d subagent requests=%d wrong route=%d: %s", code, readerCalls.Load(), subStep.Load(), wrongRoute.Load(), &out)
		}
		return
	}
	if code != ExitOK {
		t.Fatalf("headless exit %d: %s", code, &out)
	}
	if got := readerCalls.Load(); got != 1 {
		t.Errorf("named reader endpoint requests = %d, want 1", got)
	}
	if got := wrongRoute.Load(); got != 0 {
		t.Errorf("misrouted requests = %d, want 0", got)
	}
	data, err := os.ReadFile(resultPath)
	if err != nil {
		t.Fatal(err)
	}
	var res ResultJSON
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatal(err)
	}
	if got := res.CostByRole[proxy.CostCatReader]; got != 0.02 {
		t.Errorf("reader cost = %g, want 0.02", got)
	}
	if res.ReaderCalls == nil || *res.ReaderCalls != 1 {
		t.Errorf("reader calls = %v, want 1", res.ReaderCalls)
	}
}
