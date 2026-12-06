package agent

import (
	"testing"

	"github.com/treeol/wakil/internal/config"
)

// TestNamedEndpointCredentialNoGlobalFallback pins the v0.8.25 rule: the
// named-endpoint view in resolveSubagentEndpointView uses only the
// endpoint's own credential (config.EndpointCredentialHeader) — its
// auth_header verbatim, else "Bearer " + api_key_env — and never falls back
// to the global api_key. The inherit view (epName == "") is main's own
// client and keeps a.Client.AuthHeader.
func TestNamedEndpointCredentialNoGlobalFallback(t *testing.T) {
	// Base endpoint; NormalizeEndpoint requires a model for kind openai.
	base := config.EndpointConfig{
		Kind:    config.EndpointKindOpenAI,
		BaseURL: "http://named/",
		Model:   "m",
	}

	newApp := func(ep config.EndpointConfig) *App {
		app := newTestApp("http://unused", newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
		app.Cfg.APIKey = "global-key"
		app.Cfg.EndpointName = "named"
		app.Cfg.Endpoints = map[string]config.EndpointConfig{"named": ep}
		app.Client.AuthHeader = "Bearer main-key"
		return app
	}

	t.Run("named endpoint without own credential gets no global fallback", func(t *testing.T) {
		app := newApp(base)
		view, inherited := app.resolveSubagentEndpointView("named")
		if inherited {
			t.Fatal("expected named-endpoint view, got inherited=true")
		}
		if view.authHeader != "" {
			t.Errorf("authHeader = %q, want \"\" (named endpoint must not inherit global api_key)", view.authHeader)
		}
	})

	t.Run("named endpoint auth_header is used verbatim", func(t *testing.T) {
		ep := base
		ep.AuthHeader = "Bearer own"
		app := newApp(ep)
		view, _ := app.resolveSubagentEndpointView("named")
		if view.authHeader != "Bearer own" {
			t.Errorf("authHeader = %q, want %q", view.authHeader, "Bearer own")
		}
	})

	t.Run("named endpoint APIKeyEnv adds Bearer prefix", func(t *testing.T) {
		t.Setenv("WAKIL_TEST_NAMED_KEY", "env-key")
		ep := base
		ep.APIKeyEnv = "WAKIL_TEST_NAMED_KEY"
		app := newApp(ep)
		view, _ := app.resolveSubagentEndpointView("named")
		if view.authHeader != "Bearer env-key" {
			t.Errorf("authHeader = %q, want %q", view.authHeader, "Bearer env-key")
		}
	})

	t.Run("inherit view keeps main client auth header", func(t *testing.T) {
		app := newApp(base)
		view, inherited := app.resolveSubagentEndpointView("")
		if !inherited {
			t.Fatal("expected inherited=true")
		}
		if view.authHeader != "Bearer main-key" {
			t.Errorf("authHeader = %q, want %q (inherit copies a.Client.AuthHeader)", view.authHeader, "Bearer main-key")
		}
	})
}

// TestRaterClientCredentialNoGlobalFallback pins the same v0.8.25 rule for
// the context-prune rater: raterClient builds a named endpoint from its own
// credential only (config.EndpointCredentialHeader) and never falls back to
// the global api_key — except when the named endpoint IS the live main
// target, which keeps AuthHeaderFor (the main fallback).
func TestRaterClientCredentialNoGlobalFallback(t *testing.T) {
	base := config.EndpointConfig{
		Kind:    config.EndpointKindOpenAI,
		BaseURL: "http://rater.example",
		Model:   "m",
	}

	newApp := func(ep config.EndpointConfig) *App {
		app := newTestApp("http://unused", newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
		app.Cfg.APIKey = "global-test-value"
		app.Client.AuthHeader = "Bearer global-test-value"
		app.Cfg.ContextPruneRater = "rater-ep"
		app.Cfg.Endpoints = map[string]config.EndpointConfig{"rater-ep": ep}
		return app
	}

	t.Run("named endpoint without own credential gets no global fallback", func(t *testing.T) {
		app := newApp(base)
		client := app.raterClient()
		if client == nil {
			t.Fatal("raterClient returned nil")
		}
		if client.AuthHeader != "" {
			t.Errorf("AuthHeader = %q, want \"\" (named rater must not inherit global api_key)", client.AuthHeader)
		}
	})

	t.Run("named endpoint auth_header is used verbatim", func(t *testing.T) {
		ep := base
		ep.AuthHeader = "Bearer own"
		app := newApp(ep)
		client := app.raterClient()
		if client == nil {
			t.Fatal("raterClient returned nil")
		}
		if client.AuthHeader != "Bearer own" {
			t.Errorf("AuthHeader = %q, want %q", client.AuthHeader, "Bearer own")
		}
	})

	t.Run("named endpoint that is the live main target keeps main fallback", func(t *testing.T) {
		app := newApp(base)
		// Make "rater-ep" the live main target: the name matches
		// Cfg.EndpointName, and its base URL and kind match the live
		// client's (isMainRoleEndpoint).
		app.Cfg.EndpointName = "rater-ep"
		app.Client.BaseURL = "http://rater.example"
		app.Client.Kind = config.EndpointKindOpenAI
		client := app.raterClient()
		if client == nil {
			t.Fatal("raterClient returned nil")
		}
		if client.AuthHeader != "Bearer global-test-value" {
			t.Errorf("AuthHeader = %q, want %q (live main target keeps AuthHeaderFor)", client.AuthHeader, "Bearer global-test-value")
		}
	})
}
