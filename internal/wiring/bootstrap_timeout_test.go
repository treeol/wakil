package wiring

import (
	"net/http"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/config"
)

func responseHeaderTimeout(t *testing.T, client *http.Client) time.Duration {
	t.Helper()
	if client == nil {
		t.Fatal("client is nil")
	}
	tr, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("client.Transport is %T, want *http.Transport", client.Transport)
	}
	return tr.ResponseHeaderTimeout
}

func TestNewHTTPClientForEndpoint(t *testing.T) {
	tests := []struct {
		name string
		ep   config.EndpointConfig
		cfg  config.Config
		want time.Duration
	}{
		{
			name: "google endpoint",
			ep:   config.EndpointConfig{Kind: config.EndpointKindGoogle, Model: "gemini-2.5-pro"},
			want: 90 * time.Second,
		},
		{
			name: "reasoning model r1",
			ep:   config.EndpointConfig{Kind: config.EndpointKindOpenAI, Model: "deepseek-r1"},
			want: 90 * time.Second,
		},
		{
			name: "reasoning model o3-mini",
			ep:   config.EndpointConfig{Kind: config.EndpointKindOpenAI, Model: "o3-mini"},
			want: 90 * time.Second,
		},
		{
			name: "reasoning model claude-3-7-sonnet thinking",
			ep:   config.EndpointConfig{Kind: config.EndpointKindOpenAI, Model: "claude-3-7-sonnet:thinking"},
			want: 90 * time.Second,
		},
		{
			name: "reasoning model case insensitive",
			ep:   config.EndpointConfig{Kind: config.EndpointKindOpenAI, Model: "DeepSeek-R1"},
			want: 90 * time.Second,
		},
		{
			name: "reasoning budget tokens",
			ep:   config.EndpointConfig{Kind: config.EndpointKindOpenAI, Model: "gpt-4o"},
			cfg:  config.Config{ReasoningBudgetTokens: 4096},
			want: 90 * time.Second,
		},
		{
			name: "reasoning effort medium",
			ep:   config.EndpointConfig{Kind: config.EndpointKindOpenAI, Model: "gpt-4o"},
			cfg:  config.Config{ThinkEffort: "medium"},
			want: 90 * time.Second,
		},
		{
			name: "reasoning model o4-mini",
			ep:   config.EndpointConfig{Kind: config.EndpointKindOpenAI, Model: "openai/o4-mini"},
			want: 90 * time.Second,
		},
		{
			name: "reasoning model qwq",
			ep:   config.EndpointConfig{Kind: config.EndpointKindOpenAI, Model: "qwen/qwq-32b"},
			want: 90 * time.Second,
		},
		{
			name: "think flag without effort",
			ep:   config.EndpointConfig{Kind: config.EndpointKindOpenAI, Model: "gpt-4o"},
			cfg:  config.Config{ThinkExplicit: true},
			want: 90 * time.Second,
		},
		{
			name: "think flag with effort",
			ep:   config.EndpointConfig{Kind: config.EndpointKindOpenAI, Model: "gpt-4o"},
			cfg:  config.Config{ThinkExplicit: true, ThinkEffort: "high"},
			want: 90 * time.Second,
		},
		{
			name: "standard openai endpoint",
			ep:   config.EndpointConfig{Kind: config.EndpointKindOpenAI, Model: "gpt-4o"},
			want: 30 * time.Second,
		},
		{
			name: "standard ilm-proxy endpoint",
			ep:   config.EndpointConfig{Kind: config.EndpointKindIlmProxy, Model: "ilm"},
			want: 30 * time.Second,
		},
		{
			name: "reasoning effort off",
			ep:   config.EndpointConfig{Kind: config.EndpointKindOpenAI, Model: "gpt-4o"},
			cfg:  config.Config{ThinkExplicit: true, ThinkEffort: "off"},
			want: 30 * time.Second,
		},
		{
			name: "reasoning effort none",
			ep:   config.EndpointConfig{Kind: config.EndpointKindOpenAI, Model: "gpt-4o"},
			cfg:  config.Config{ThinkExplicit: true, ThinkEffort: "none"},
			want: 30 * time.Second,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := responseHeaderTimeout(t, newHTTPClientForEndpoint(tc.ep, tc.cfg))
			if got != tc.want {
				t.Errorf("newHTTPClientForEndpoint(%+v, %+v) ResponseHeaderTimeout = %v, want %v",
					tc.ep, tc.cfg, got, tc.want)
			}
		})
	}
}

func TestNewHTTPClientForKind(t *testing.T) {
	tests := []struct {
		kind string
		want time.Duration
	}{
		{kind: config.EndpointKindGoogle, want: 90 * time.Second},
		{kind: config.EndpointKindOpenAI, want: 30 * time.Second},
		{kind: config.EndpointKindIlmProxy, want: 30 * time.Second},
		{kind: "", want: 30 * time.Second},
	}

	for _, tc := range tests {
		t.Run("kind="+tc.kind, func(t *testing.T) {
			got := responseHeaderTimeout(t, newHTTPClientForKind(tc.kind))
			if got != tc.want {
				t.Errorf("newHTTPClientForKind(%q) ResponseHeaderTimeout = %v, want %v",
					tc.kind, got, tc.want)
			}
		})
	}
}
