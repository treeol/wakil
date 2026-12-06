package counsel

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestCallOpenRouterCacheMarkers verifies that Anthropic-class models get
// explicit ephemeral cache markers while non-Anthropic models keep the
// plain-string message form, and that cached-token usage reported by the
// backend is recorded on OracleUsage.
func TestCallOpenRouterCacheMarkers(t *testing.T) {
	cases := []struct {
		name       string
		model      string
		wantMarker bool
	}{
		{name: "anthropic claude", model: "anthropic/claude-sonnet-4", wantMarker: true},
		{name: "qwen3", model: "qwen3", wantMarker: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var reqBody []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reqBody, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":null}]}\n\n")
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
				fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":10,\"prompt_tokens_details\":{\"cached_tokens\":42},\"cache_creation_input_tokens\":7}}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer srv.Close()

			ccfg := PanelCallConfig{MaxTokens: 256, TimeoutSeconds: 5, Transport: transportForTest(srv)}
			answer, usage, err := callOpenRouter(context.Background(), tc.model, "key", "the question?", "the context", "", ccfg)
			if err != nil {
				t.Fatalf("callOpenRouter: %v", err)
			}
			if answer != "ok" {
				t.Errorf("answer = %q, want %q", answer, "ok")
			}
			if got := strings.Contains(string(reqBody), "cache_control"); got != tc.wantMarker {
				t.Errorf("body contains cache_control = %v, want %v; body: %s", got, tc.wantMarker, reqBody)
			}
			if usage.CachedTokens != 42 {
				t.Errorf("CachedTokens = %d, want 42 (usage: %+v)", usage.CachedTokens, usage)
			}
			if usage.CacheWriteTokens != 7 {
				t.Errorf("CacheWriteTokens = %d, want 7 (usage: %+v)", usage.CacheWriteTokens, usage)
			}
		})
	}
}

// TestCacheMarkerBreakpointBound reuses TestCallOpenRouterCacheMarkers's
// server/harness pattern to pin the number of cache_control breakpoints on
// the wire for a long briefing. Anthropic models currently get exactly two
// markers — one on the system message and one on the user message (see
// callOpenRouter's anthropicCacheOn branch) — so the count is 2. The plan
// invariant is <= 4 breakpoints: any future additional markers (e.g. a
// moving breakpoint on later user turns) must stay within the provider's
// breakpoint budget. Non-Anthropic models get no markers at all.
func TestCacheMarkerBreakpointBound(t *testing.T) {
	cases := []struct {
		name      string
		model     string
		wantCount int
	}{
		{name: "anthropic claude", model: "anthropic/claude-sonnet-4", wantCount: 2},
		{name: "glm", model: "z-ai/glm-5.2", wantCount: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var reqBody []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reqBody, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":null}]}\n\n")
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
				fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":10,\"prompt_tokens_details\":{\"cached_tokens\":42},\"cache_creation_input_tokens\":7}}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer srv.Close()

			briefing := strings.Repeat("This is a long briefing paragraph with context. ", 100)
			ccfg := PanelCallConfig{MaxTokens: 256, TimeoutSeconds: 5, Transport: transportForTest(srv)}
			answer, _, err := callOpenRouter(context.Background(), tc.model, "key", "the question?", briefing, "", ccfg)
			if err != nil {
				t.Fatalf("callOpenRouter: %v", err)
			}
			if answer != "ok" {
				t.Errorf("answer = %q, want %q", answer, "ok")
			}
			count := strings.Count(string(reqBody), "cache_control")
			if count != tc.wantCount {
				t.Errorf("cache_control count = %d, want %d; body: %s", count, tc.wantCount, reqBody)
			}
			// Plan invariant: never exceed 4 breakpoints on one request.
			if count > 4 {
				t.Errorf("cache_control count = %d, exceeds plan invariant of 4; body: %s", count, reqBody)
			}
		})
	}
}
