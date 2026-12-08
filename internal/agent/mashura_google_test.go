package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/proxy"
)

func TestMashuraGooglePanelKeysAndOffer(t *testing.T) {
	t.Setenv("TEST_OR_KEY_G", "")
	t.Setenv("TEST_GEMINI_KEY_G", "AIzaTestKey123")
	cfg := config.DefaultConfig()
	cfg.OpenRouterAPIKeyEnv = "TEST_OR_KEY_G"
	cfg.GoogleAPIKeyEnv = "TEST_GEMINI_KEY_G"
	cfg.Mashura = &config.MashuraConfig{Level: "medium", Members: []string{"google:gemini-2.5-pro"}}

	app := &App{Cfg: cfg, Exec: newFakeExecutor(), Out: &strings.Builder{}}
	keys, err := app.mashuraPanelKeys(config.MashuraPanelConfig{Models: []string{"google:gemini-2.5-pro"}})
	if err != nil {
		t.Fatalf("google-only mashuraPanelKeys: %v", err)
	}
	if keys["google"] == "" || keys["openrouter"] != "" {
		t.Fatalf("keys = %+v", keys)
	}
	if !mashuraOffered(cfg, "") {
		t.Error("mashuraOffered should be true when Google credential is set")
	}
	if got := app.fallbackModel(); got != "google:gemini-2.5-pro" {
		t.Errorf("fallbackModel() = %q, want google:gemini-2.5-pro", got)
	}

	// Mixed panel must fail closed when OpenRouter key is missing.
	if _, err := app.mashuraPanelKeys(config.MashuraPanelConfig{Models: []string{"openrouter:anthropic/claude-sonnet-4", "google:gemini-2.5-pro"}}); err == nil {
		t.Error("mixed panel must fail when OpenRouter key is missing")
	}

	// Google-only panel must fail closed when only OpenRouter key is set (no fallback).
	t.Setenv("TEST_OR_KEY_G", "sk-or-only")
	t.Setenv("TEST_GEMINI_KEY_G", "")
	if _, err := app.mashuraPanelKeys(config.MashuraPanelConfig{Models: []string{"google:gemini-2.5-pro"}}); err == nil {
		t.Error("google panel must fail closed when only OpenRouter key is set")
	}
}

func TestMashuraGooglePerHostConsentAndSubagentInheritance(t *testing.T) {
	mixed := config.MashuraPanelConfig{Models: []string{"openrouter:m1", "google:gemini-2.5-pro"}}
	asked := []string{}
	app := &App{
		Cfg:  config.DefaultConfig(),
		Exec: newFakeExecutor(),
		Out:  &strings.Builder{},
		Confirm: func(_, title, _ string, _ bool) bool {
			asked = append(asked, title)
			return strings.Contains(title, "google") // approve google, decline openrouter
		},
	}
	declined, ok := app.mashuraEgressConsentForPanel(mixed)
	if ok || declined != "openrouter" {
		t.Fatalf("mixed consent = (%q, %v), want (openrouter, false)", declined, ok)
	}
	if len(asked) != 2 {
		t.Fatalf("asked = %v, want 2 prompts", asked)
	}

	// Approve remaining; subsequent call must ask 0 times.
	asks := 0
	app.Confirm = func(_, _, _ string, _ bool) bool { asks++; return true }
	if declined, ok := app.mashuraEgressConsentForPanel(mixed); !ok || declined != "" {
		t.Fatalf("expected both hosts consented, got (%q, %v)", declined, ok)
	}
	if asks != 1 {
		t.Fatalf("asks = %d, want 1", asks)
	}
	if _, ok := app.mashuraEgressConsentForPanel(mixed); !ok {
		t.Fatal("cached consent should pass")
	}
	if asks != 1 {
		t.Fatalf("cached consent re-prompted: asks = %d", asks)
	}

	// Subagent inherits parent's consentedBackends per host (no blanket bypass).
	subAsks := 0
	sub := &App{
		Cfg:               config.DefaultConfig(),
		Exec:              newFakeExecutor(),
		Out:               &strings.Builder{},
		IsSubagent:        true,
		consentedBackends: map[string]bool{"google": true},
		Confirm:           func(_, _, _ string, _ bool) bool { subAsks++; return true },
	}
	if _, ok := sub.mashuraEgressConsentForPanel(config.MashuraPanelConfig{Models: []string{"google:gemini-2.5-pro"}}); !ok {
		t.Error("subagent with inherited google consent should be allowed for google panel")
	}
	if declined, ok := sub.mashuraEgressConsentForPanel(config.MashuraPanelConfig{Models: []string{"openrouter:m1"}}); ok || declined != "openrouter" {
		t.Errorf("subagent without openrouter consent must fail closed, got (%q, %v)", declined, ok)
	}
	if subAsks != 0 {
		t.Errorf("subagent must never prompt, got %d asks", subAsks)
	}
}

func TestMashuraGoogleEndToEndRun(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"CONFIRMED: claim matches.\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":500,\"candidatesTokenCount\":100,\"thoughtsTokenCount\":20}}\n\n")
	}))
	defer srv.Close()
	SetOracleEndpointHook(srv.URL)
	t.Cleanup(func() { SetOracleEndpointHook("") })

	t.Setenv("TEST_GEMINI_E2E_KEY", "AIzaE2EKey")
	cfg := config.DefaultConfig()
	cfg.GoogleAPIKeyEnv = "TEST_GEMINI_E2E_KEY"
	cfg.OracleMaxTokens = 4096
	cfg.Mashura = &config.MashuraConfig{Level: "medium", Members: []string{"google:gemini-2.5-pro"}}
	cfg.Costs.InferenceBackends = map[string]config.ModelRate{
		"google/gemini-2.5-pro": {InputUSDPer1M: 1.25, OutputUSDPer1M: 10.0},
	}

	app := &App{
		Cfg:     cfg,
		Exec:    newFakeExecutor(),
		Client:  &proxy.Client{HTTP: srv.Client()},
		Costs:   proxy.NewCostTracker(),
		Out:     &strings.Builder{},
		Confirm: func(_, _, _ string, _ bool) bool { return true },
	}
	app.grantBackendConsent("google")

	tc := proxy.ToolCall{Function: proxy.FunctionCall{
		Name:      "mashura__check",
		Arguments: `{"claim":"it works","text_under_review":"sample text"}`,
	}}
	out := app.runMashuraCore(context.Background(), "mashura__check", tc, true)
	if !strings.Contains(out, "CONFIRMED: claim matches.") {
		t.Fatalf("unexpected mashura output: %s", out)
	}
	tot, _ := app.Costs.SnapshotDetail()
	if tot.Total <= 0 {
		t.Errorf("expected positive configured USD cost for google mashura call, got %+v", tot)
	}
}
