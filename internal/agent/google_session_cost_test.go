package agent

import (
	"math"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/counsel"
	"github.com/treeol/wakil/internal/orregistry"
	"github.com/treeol/wakil/internal/proxy"
)

func TestGoogleSessionRoundTrip(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	now := time.Now()
	sess := &Session{
		ChatID:    "google-rt-test-1",
		Workspace: t.TempDir(),
		Created:   now,
		Updated:   now,
		Conv: []proxy.Message{
			{Role: "user", Content: StrPtr("hi")},
			{
				Role:             "assistant",
				ThoughtSignature: "sig-msg-1",
				ToolCalls: []proxy.ToolCall{
					{
						ID:               "call_google_1",
						Type:             "function",
						Function:         proxy.FunctionCall{Name: "read_file", Arguments: `{"path":"a.go"}`},
						ThoughtSignature: "sig-tc-1",
						SyntheticID:      true,
					},
				},
			},
			{Role: "tool", ToolCallID: "call_google_1", Name: "read_file", Content: StrPtr("ok")},
		},
	}
	if err := WriteSession(sess); err != nil {
		t.Fatalf("WriteSession: %v", err)
	}
	loaded, err := LoadSession(sess.ChatID)
	if err != nil {
		t.Fatalf("LoadSession: %v", err)
	}
	if got := loaded.Conv[1].ThoughtSignature; got != "sig-msg-1" {
		t.Errorf("ThoughtSignature = %q, want %q", got, "sig-msg-1")
	}
	if got := loaded.Conv[1].ToolCalls[0].ThoughtSignature; got != "sig-tc-1" {
		t.Errorf("ToolCalls[0].ThoughtSignature = %q, want %q", got, "sig-tc-1")
	}
	if got := loaded.Conv[1].ToolCalls[0].SyntheticID; got != true {
		t.Errorf("ToolCalls[0].SyntheticID = %v, want %v", got, true)
	}
}

func TestGoogleRegistryPricingFallback(t *testing.T) {
	orregistry.SetPricingForTest(map[string]orregistry.Pricing{"google/gemini-2.5-pro": {Prompt: 2.0, Completion: 10.0, CachedInput: 0.5, Valid: true}})
	t.Cleanup(func() { orregistry.SetPricingForTest(nil) })

	cfg := config.DefaultConfig()
	ep := config.EndpointConfig{Kind: config.EndpointKindGoogle, BaseURL: config.DefaultGoogleBaseURL, Model: "gemini-2.5-pro"}
	cfg.Endpoint = ep
	if cfg.Endpoints == nil {
		cfg.Endpoints = map[string]config.EndpointConfig{}
	}
	cfg.Endpoints["google"] = ep
	cfg.EndpointName = "google"

	app := &App{Cfg: cfg}

	usd, ok := app.externalInferenceCost("google", "models/gemini-2.5-pro", proxy.UsageStat{InputTok: 1_000_000, OutputTok: 1_000_000, CachedTok: 500_000})
	if !ok {
		t.Fatalf("externalInferenceCost ok = false, want true")
	}
	if usd <= 0 {
		t.Errorf("externalInferenceCost usd = %v, want > 0", usd)
	}
	if math.Abs(usd-11.25) >= 1e-6 {
		t.Errorf("externalInferenceCost usd = %v, want 11.25", usd)
	}

	app.Cfg.Endpoint.Kind = config.EndpointKindOpenAI
	app.Cfg.Endpoint.BaseURL = "http://localhost:8080"

	usd, ok = app.mashuraCostFor("gemini-2.5-pro", "google:gemini-2.5-pro", counsel.OracleUsage{InputTokens: 1_000_000, OutputTokens: 1_000_000, CachedTokens: 500_000})
	if !ok {
		t.Fatalf("mashuraCostFor ok = false, want true")
	}
	if math.Abs(usd-11.25) >= 1e-6 {
		t.Errorf("mashuraCostFor usd = %v, want 11.25", usd)
	}
}
