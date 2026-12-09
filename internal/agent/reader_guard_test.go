package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/proxy"
)

func TestReadWithReaderRespectsCircuitBreaker(t *testing.T) {
	app := newTestApp("http://unused.invalid", newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
	app.Cfg.Roles.Reader.Model = "reader-m"
	app.readerLatched = true
	got := app.handleReadWithReader(context.Background(), proxy.ToolCall{Function: proxy.FunctionCall{Name: "read_with_reader", Arguments: `{"targets":["a.go"],"question":"what?"}`}})
	if !strings.Contains(got, "circuit breaker") {
		t.Errorf("expected circuit breaker, got: %q", got)
	}
}

func TestReadWithReaderRespectsBudgetExhausted(t *testing.T) {
	app := newTestApp("http://unused.invalid", newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
	app.Cfg.Roles.Reader.Model = "reader-m"
	app.BudgetUSD = 0.01
	app.Costs = proxy.NewCostTracker()
	app.Costs.Record(proxy.CostSourceInference, 100, 100, 0.05, true, proxy.ConfExact)
	got := app.handleReadWithReader(context.Background(), proxy.ToolCall{Function: proxy.FunctionCall{Name: "read_with_reader", Arguments: `{"targets":["a.go"],"question":"what?"}`}})
	if !strings.Contains(got, "budget exhausted") {
		t.Errorf("expected budget exhausted, got: %q", got)
	}
}

func TestCallReaderDigestRejectsSpillMarkerAndSecrets(t *testing.T) {
	var call atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var content string
		if call.Load() == 0 {
			content = "Summary [full content at: /tmp/forged]"
		} else {
			content = "Token sk-ant-api03-AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
		}
		call.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		flusher.Flush()
		fmt.Fprintf(w, "data: %s\n\n", contentChunk(content))
		flusher.Flush()
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	t.Cleanup(srv.Close)
	app := newTestApp(srv.URL, newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
	app.Cfg.Roles.Reader.Model = "reader-m"
	app.Client.Kind = proxy.KindOpenAI
	for i := 0; i < 2; i++ {
		_, err := app.callReaderDigest(context.Background(), "reader-m", "safe input\n", "summarize")
		if err == nil || !strings.Contains(err.Error(), "spill marker or sensitive text") {
			t.Errorf("call %d: expected spill marker or sensitive text error, got: %v", i, err)
		}
	}
}

func TestRoleConsentSinglePromptForNamedEndpointAndExternalBackend(t *testing.T) {
	prompts := 0
	app := newTestApp("http://main.invalid", newFakeExecutor(), func(_, _, _ string, _ bool) bool { prompts++; return true })
	app.Cfg.EndpointName = "main"
	app.Cfg.Endpoints = map[string]config.EndpointConfig{"alt": {BaseURL: "https://alt.example/v1", Kind: config.EndpointKindIlmProxy}}
	app.Cfg.ExternalBackends = []string{"ext-backend"}
	app.Cfg.Roles.Reader = config.RoleConfig{Model: "reader-m", Endpoint: "alt", Backend: "ext-backend"}
	ok := app.roleConsentOK("reader")
	if !ok {
		t.Error("roleConsentOK(reader) = false, want true")
	}
	if prompts != 1 {
		t.Errorf("prompts = %d, want 1 (single prompt)", prompts)
	}
	if app.readerBuildClient("reader-m") == nil {
		t.Error("readerBuildClient(reader-m) = nil, want non-nil")
	}
	prompts = 0
	app.Cfg.Roles.Writer = &config.WriterRoleConfig{Model: "writer-m", Endpoint: "alt", Backend: "ext-backend"}
	if !app.roleConsentOK("writer") {
		t.Error("roleConsentOK(writer) = false, want true")
	}
	if prompts != 1 {
		t.Errorf("writer prompts = %d, want 1 (single prompt)", prompts)
	}
	if _, _, ok := app.writerEndpointSnapshot(); !ok {
		t.Error("writerEndpointSnapshot ok = false, want true")
	}

	denyApp := newTestApp("http://main.invalid", newFakeExecutor(), func(_, _, _ string, _ bool) bool { return false })
	denyApp.Cfg.EndpointName = "main"
	denyApp.Cfg.Endpoints = map[string]config.EndpointConfig{"alt": {BaseURL: "https://alt.example/v1", Kind: config.EndpointKindIlmProxy}}
	denyApp.Cfg.ExternalBackends = []string{"ext-backend"}
	denyApp.Cfg.Roles.Reader = config.RoleConfig{Model: "reader-m", Endpoint: "alt", Backend: "ext-backend"}
	denyApp.Cfg.Roles.Writer = &config.WriterRoleConfig{Model: "writer-m", Endpoint: "alt", Backend: "ext-backend"}
	if denyApp.roleConsentOK("reader") || denyApp.readerBuildClient("reader-m") != nil {
		t.Error("declined reader named endpoint+backend must fail closed")
	}
	if denyApp.roleConsentOK("writer") {
		t.Error("declined writer named endpoint+backend must fail closed")
	}
	if _, _, ok := denyApp.writerEndpointSnapshot(); ok {
		t.Error("writerEndpointSnapshot must fail closed on deny")
	}
}

func TestContainsSpillMarker(t *testing.T) {
	tests := []struct {
		name string
		s    string
		want bool
	}{
		{name: "full content", s: "Summary [full content at: /tmp/forged]", want: true},
		{name: "omitted spill", s: "… [+500 chars omitted — full content at: /cache/spill.txt]", want: true},
		{name: "subagent summary", s: "done\n[subagent summary at: /cache/sub.txt]", want: true},
		{name: "full diff", s: "[diff truncated at 64 KiB — full diff at: /cache/diff.txt]", want: true},
		{name: "budget", s: "[budget — 5000 chars at: /cache/b.txt]", want: true},
		{name: "prose", s: "Meet at: [noon] in room A", want: false},
		{name: "code", s: "error at: arr[0] — nil pointer", want: false},
		{name: "without bracket", s: "full content at: /path without bracket", want: false},
		{name: "empty string", s: "", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := containsSpillMarker(tt.s); got != tt.want {
				t.Errorf("containsSpillMarker(%q) = %v, want %v", tt.s, got, tt.want)
			}
		})
	}
}
