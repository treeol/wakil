package proxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestProviderOnlyWire verifies Client.ProviderOnly is serialized as the
// OpenRouter "provider":{"only":[...]} field only on an OpenRouter host, and
// omitted entirely when unset or on a non-OpenRouter host.
func TestProviderOnlyWire(t *testing.T) {
	cases := []struct {
		name         string
		providerOnly []string
		openRouter   bool
		want         string
		wantAbsent   bool
	}{
		{
			name:         "provider only set on OpenRouter host",
			providerOnly: []string{"deepseek", "z-ai"},
			openRouter:   true,
			want:         `"provider":{"only":["deepseek","z-ai"]}`,
		},
		{
			name:         "provider only set on non-OpenRouter host is omitted",
			providerOnly: []string{"deepseek", "z-ai"},
			wantAbsent:   true,
		},
		{
			name:         "provider only unset",
			providerOnly: nil,
			openRouter:   true,
			wantAbsent:   true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var captured string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				captured = string(body)
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":null}]}\n\n")
				fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":1}}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer srv.Close()

			baseURL := srv.URL
			httpClient := srv.Client()
			if tc.openRouter {
				baseURL = "https://openrouter.ai/api"
				httpClient = &http.Client{Transport: &captureTransport{srvURL: srv.URL, base: http.DefaultTransport}}
			}

			c := &Client{
				BaseURL:         baseURL,
				Kind:            KindOpenAI,
				ConfiguredModel: "m",
				Model:           "m",
				HTTP:            httpClient,
				ProviderOnly:    tc.providerOnly,
			}
			msg, err := c.Stream(t.Context(), []Message{{Role: "user", Content: strPtr("hi")}}, nil, nil, nil)
			if err != nil {
				t.Fatalf("Stream: %v", err)
			}
			if msg.Content == nil || *msg.Content != "ok" {
				t.Fatalf("content = %v, want %q", msg.Content, "ok")
			}
			if tc.wantAbsent {
				if strings.Contains(captured, `"provider"`) {
					t.Errorf("body must not contain \"provider\": %s", captured)
				}
			} else if !strings.Contains(captured, tc.want) {
				t.Errorf("body missing %s: %s", tc.want, captured)
			}
		})
	}
}
