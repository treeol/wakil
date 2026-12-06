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
