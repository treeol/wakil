package config

import (
	"strings"
	"testing"
)

// TestGoogleIsDirectKind pins IsDirectKind: only the direct provider kinds
// ("openai", "google") are direct; the proxy kind and anything else is not.
func TestGoogleIsDirectKind(t *testing.T) {
	cases := []struct {
		kind string
		want bool
	}{
		{EndpointKindOpenAI, true},
		{EndpointKindGoogle, true},
		{EndpointKindIlmProxy, false},
		{"", false},
		{"unknown", false},
		{"OpenAI", false},
		{"GOOGLE", false},
	}
	for _, tc := range cases {
		if got := IsDirectKind(tc.kind); got != tc.want {
			t.Errorf("IsDirectKind(%q) = %v, want %v", tc.kind, got, tc.want)
		}
	}
}

// TestGoogleLoadConfig covers LoadConfig with kind "google".
func TestGoogleLoadConfig(t *testing.T) {
	t.Run("missing model fails", func(t *testing.T) {
		clearIlmEnv(t)
		p := writeCfg(t, `{
			"endpoints": {"g": {"kind": "google"}},
			"default_endpoint": "g"
		}`)
		_, err := LoadConfig([]string{"--config", p, "--exec", "direct"})
		if err == nil {
			t.Fatal("want validation error for google endpoint without model, got nil")
		}
		if !strings.Contains(err.Error(), "g") || !strings.Contains(err.Error(), "model is required") {
			t.Errorf("error should name the endpoint and the missing model, got: %v", err)
		}
	})

	t.Run("empty base_url defaults to DefaultGoogleBaseURL", func(t *testing.T) {
		clearIlmEnv(t)
		p := writeCfg(t, `{
			"endpoints": {"g": {"kind": "google", "model": "gemini-2.5-pro"}},
			"default_endpoint": "g"
		}`)
		cfg, err := LoadConfig([]string{"--config", p, "--exec", "direct"})
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		ep := cfg.ActiveEndpoint()
		if ep.Kind != EndpointKindGoogle {
			t.Errorf("Kind = %q, want %q", ep.Kind, EndpointKindGoogle)
		}
		if ep.BaseURL != DefaultGoogleBaseURL {
			t.Errorf("BaseURL = %q, want default %q", ep.BaseURL, DefaultGoogleBaseURL)
		}
		if cfg.BaseURL != DefaultGoogleBaseURL {
			t.Errorf("mirrored BaseURL = %q, want %q", cfg.BaseURL, DefaultGoogleBaseURL)
		}
		if ep.Model != "gemini-2.5-pro" {
			t.Errorf("Model = %q, want gemini-2.5-pro", ep.Model)
		}
	})

	t.Run("explicit base_url kept", func(t *testing.T) {
		clearIlmEnv(t)
		p := writeCfg(t, `{
			"endpoints": {"g": {"kind": "google", "base_url": "https://example.com/google", "model": "gemini-2.5-pro"}},
			"default_endpoint": "g"
		}`)
		cfg, err := LoadConfig([]string{"--config", p, "--exec", "direct"})
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		if got := cfg.ActiveEndpoint().BaseURL; got != "https://example.com/google" {
			t.Errorf("BaseURL = %q, want explicit https://example.com/google", got)
		}
	})

	t.Run("WAKIL_BASE_URL overrides default", func(t *testing.T) {
		clearIlmEnv(t)
		t.Setenv("WAKIL_BASE_URL", "https://override.example/google")
		p := writeCfg(t, `{
			"endpoints": {"g": {"kind": "google", "model": "gemini-2.5-pro"}},
			"default_endpoint": "g"
		}`)
		cfg, err := LoadConfig([]string{"--config", p, "--exec", "direct"})
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		if got := cfg.ActiveEndpoint().BaseURL; got != "https://override.example/google" {
			t.Errorf("BaseURL = %q, want WAKIL_BASE_URL override https://override.example/google", got)
		}
	})

	t.Run("models/gemini-2.5-pro accepted", func(t *testing.T) {
		clearIlmEnv(t)
		p := writeCfg(t, `{
			"endpoints": {"g": {"kind": "google", "model": "models/gemini-2.5-pro"}},
			"default_endpoint": "g"
		}`)
		cfg, err := LoadConfig([]string{"--config", p, "--exec", "direct"})
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		if got := cfg.ActiveEndpoint().Model; got != "models/gemini-2.5-pro" {
			t.Errorf("Model = %q, want models/gemini-2.5-pro", got)
		}
		if got := cfg.ActiveEndpoint().BaseURL; got != DefaultGoogleBaseURL {
			t.Errorf("BaseURL = %q, want default %q", got, DefaultGoogleBaseURL)
		}
	})

	t.Run("google_api_key_env does not trigger legacy google_api_key notice", func(t *testing.T) {
		clearIlmEnv(t)
		p := writeCfg(t, `{
			"google_api_key_env": "MY_GEMINI_KEY",
			"endpoints": {"g": {"kind": "google", "model": "gemini-2.5-pro"}},
			"default_endpoint": "g"
		}`)
		var cfg Config
		var loadErr error
		out, _ := captureStderr(t, func() {
			cfg, loadErr = LoadConfig([]string{"--config", p, "--exec", "direct"})
		})
		if loadErr != nil {
			t.Fatalf("LoadConfig: %v", loadErr)
		}
		if cfg.GoogleAPIKeyEnv != "MY_GEMINI_KEY" {
			t.Errorf("GoogleAPIKeyEnv = %q, want MY_GEMINI_KEY", cfg.GoogleAPIKeyEnv)
		}
		if strings.Contains(out, "google_api_key / google_cx were removed") {
			t.Errorf("google_api_key_env must not trigger the legacy google_api_key notice, stderr: %q", out)
		}
	})

	t.Run("google_api_key_env defaults to GEMINI_API_KEY", func(t *testing.T) {
		if got := DefaultConfig().EffectiveGoogleAPIKeyEnv(); got != "GEMINI_API_KEY" {
			t.Errorf("DefaultConfig().EffectiveGoogleAPIKeyEnv() = %q, want GEMINI_API_KEY", got)
		}
		clearIlmEnv(t)
		p := writeCfg(t, `{
			"endpoints": {"g": {"kind": "google", "model": "gemini-2.5-pro"}},
			"default_endpoint": "g"
		}`)
		cfg, err := LoadConfig([]string{"--config", p, "--exec", "direct"})
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		if got := cfg.EffectiveGoogleAPIKeyEnv(); got != "GEMINI_API_KEY" {
			t.Errorf("EffectiveGoogleAPIKeyEnv() = %q, want GEMINI_API_KEY", got)
		}
	})

	t.Run("unknown kind lists all three kinds", func(t *testing.T) {
		clearIlmEnv(t)
		p := writeCfg(t, `{
			"endpoints": {"g": {"kind": "bogus", "base_url": "http://h:1", "model": "m"}},
			"default_endpoint": "g"
		}`)
		_, err := LoadConfig([]string{"--config", p, "--exec", "direct"})
		if err == nil || !strings.Contains(err.Error(), "unknown kind") {
			t.Fatalf("want unknown-kind error, got: %v", err)
		}
		for _, want := range []string{`"openai"`, `"google"`, `"ilm-proxy"`} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error should list %s, got: %v", want, err)
			}
		}
	})
}

// TestGoogleNormalizeEndpoint covers NormalizeEndpoint with kind "google".
func TestGoogleNormalizeEndpoint(t *testing.T) {
	t.Run("missing model fails", func(t *testing.T) {
		cfg := Config{Endpoints: map[string]EndpointConfig{
			"g": {Kind: EndpointKindGoogle},
		}}
		_, err := cfg.NormalizeEndpoint("g")
		if err == nil || !strings.Contains(err.Error(), "model is required") {
			t.Errorf("want model-required error, got: %v", err)
		}
	})

	t.Run("empty base_url defaults to DefaultGoogleBaseURL", func(t *testing.T) {
		cfg := Config{Endpoints: map[string]EndpointConfig{
			"g": {Kind: EndpointKindGoogle, Model: "gemini-2.5-pro"},
		}}
		ep, err := cfg.NormalizeEndpoint("g")
		if err != nil {
			t.Fatalf("NormalizeEndpoint: %v", err)
		}
		if ep.BaseURL != DefaultGoogleBaseURL {
			t.Errorf("BaseURL = %q, want default %q", ep.BaseURL, DefaultGoogleBaseURL)
		}
	})

	t.Run("explicit base_url kept", func(t *testing.T) {
		cfg := Config{Endpoints: map[string]EndpointConfig{
			"g": {Kind: EndpointKindGoogle, BaseURL: "https://example.com/google", Model: "gemini-2.5-pro"},
		}}
		ep, err := cfg.NormalizeEndpoint("g")
		if err != nil {
			t.Fatalf("NormalizeEndpoint: %v", err)
		}
		if ep.BaseURL != "https://example.com/google" {
			t.Errorf("BaseURL = %q, want explicit https://example.com/google", ep.BaseURL)
		}
	})

	t.Run("models/gemini-2.5-pro accepted", func(t *testing.T) {
		cfg := Config{Endpoints: map[string]EndpointConfig{
			"g": {Kind: EndpointKindGoogle, Model: "models/gemini-2.5-pro"},
		}}
		ep, err := cfg.NormalizeEndpoint("g")
		if err != nil {
			t.Fatalf("NormalizeEndpoint: %v", err)
		}
		if ep.Model != "models/gemini-2.5-pro" {
			t.Errorf("Model = %q, want models/gemini-2.5-pro", ep.Model)
		}
	})

	t.Run("unknown kind lists all three kinds", func(t *testing.T) {
		cfg := Config{Endpoints: map[string]EndpointConfig{
			"g": {Kind: "bogus", BaseURL: "http://h:1", Model: "m"},
		}}
		_, err := cfg.NormalizeEndpoint("g")
		if err == nil || !strings.Contains(err.Error(), "unknown kind") {
			t.Fatalf("want unknown-kind error, got: %v", err)
		}
		for _, want := range []string{`"openai"`, `"google"`, `"ilm-proxy"`} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error should list %s, got: %v", want, err)
			}
		}
	})
}

// TestGoogleResolveCredential covers ResolveGoogleCredential.
func TestGoogleResolveCredential(t *testing.T) {
	googleEP := func(authHeader string) EndpointConfig {
		return EndpointConfig{Kind: EndpointKindGoogle, BaseURL: DefaultGoogleBaseURL, Model: "gemini-2.5-pro", AuthHeader: authHeader}
	}
	localEP := func() EndpointConfig {
		return EndpointConfig{Kind: EndpointKindOpenAI, BaseURL: "http://127.0.0.1:11400", Model: "local"}
	}

	t.Run("active endpoint wins", func(t *testing.T) {
		t.Setenv("GEMINI_API_KEY", "gem-env-should-not-win")
		t.Setenv("G_EP_KEY", "gem-active-ep")
		cfg := Config{
			EndpointName: "g-main",
			Endpoint: EndpointConfig{
				Kind:      EndpointKindGoogle,
				BaseURL:   DefaultGoogleBaseURL,
				Model:     "gemini-2.5-pro",
				APIKeyEnv: "G_EP_KEY",
			},
			Endpoints: map[string]EndpointConfig{
				"a-other-g": googleEP("Bearer gem-other-ep"),
			},
			GoogleAPIKeyEnv: "GEMINI_API_KEY",
		}
		cred, err := cfg.ResolveGoogleCredential()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cred.AuthHeader != "Bearer gem-active-ep" {
			t.Errorf("AuthHeader = %q, want Bearer gem-active-ep", cred.AuthHeader)
		}
		if cred.Source != OpenRouterSourceBackendConfig || cred.EndpointName != "g-main" {
			t.Errorf("source = %q (%q), want backend config (g-main)", cred.Source, cred.EndpointName)
		}
		if cred.BaseURL != DefaultGoogleBaseURL {
			t.Errorf("BaseURL = %q, want %q", cred.BaseURL, DefaultGoogleBaseURL)
		}
		if got := cred.SourceLabel(); got != "backend config (g-main)" {
			t.Errorf("SourceLabel = %q, want backend config (g-main)", got)
		}
	})

	t.Run("active endpoint uses global api_key like a main request", func(t *testing.T) {
		t.Setenv("GEMINI_API_KEY", "")
		cfg := Config{
			EndpointName:    "g-main",
			Endpoint:        googleEP(""),
			APIKey:          "global-key",
			GoogleAPIKeyEnv: "GEMINI_API_KEY",
		}
		cred, err := cfg.ResolveGoogleCredential()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cred.AuthHeader != "Bearer global-key" {
			t.Errorf("AuthHeader = %q, want Bearer global-key (AuthHeaderFor fallback)", cred.AuthHeader)
		}
	})

	t.Run("active endpoint defaults endpoint name to active", func(t *testing.T) {
		cfg := Config{
			Endpoint:        googleEP("Bearer gem-active"),
			GoogleAPIKeyEnv: "GEMINI_API_KEY",
		}
		cred, err := cfg.ResolveGoogleCredential()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cred.EndpointName != "active" {
			t.Errorf("EndpointName = %q, want active", cred.EndpointName)
		}
		if got := cred.SourceLabel(); got != "backend config (active)" {
			t.Errorf("SourceLabel = %q, want backend config (active)", got)
		}
	})

	t.Run("active endpoint fails closed without credential", func(t *testing.T) {
		t.Setenv("GEMINI_API_KEY", "gem-env-must-not-be-used")
		cfg := Config{
			EndpointName: "g-empty",
			Endpoint:     googleEP(""),
			Endpoints: map[string]EndpointConfig{
				"b-g": googleEP("Bearer gem-b"),
			},
			GoogleAPIKeyEnv: "GEMINI_API_KEY",
		}
		cred, err := cfg.ResolveGoogleCredential()
		if err == nil {
			t.Fatalf("expected fail-closed error, got cred=%+v", cred)
		}
		if !strings.Contains(err.Error(), "no credential on endpoint g-empty") {
			t.Errorf("error = %q, want 'no credential on endpoint g-empty'", err.Error())
		}
		if cred.AuthHeader != "" {
			t.Errorf("AuthHeader must be empty on error, got %q", cred.AuthHeader)
		}
	})

	t.Run("sorted non-active fallback skips global api_key", func(t *testing.T) {
		t.Setenv("GEMINI_API_KEY", "gem-env-must-not-be-used")
		cfg := Config{
			EndpointName: "local",
			Endpoint:     localEP(),
			APIKey:       "global-key-must-not-leak",
			Endpoints: map[string]EndpointConfig{
				"local": localEP(),
				"a-g":   googleEP(""),
				"z-g":   googleEP("Bearer gem-z"),
				"b-g":   googleEP("Bearer gem-b"),
			},
			GoogleAPIKeyEnv: "GEMINI_API_KEY",
		}
		cred, err := cfg.ResolveGoogleCredential()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cred.AuthHeader != "Bearer gem-b" {
			t.Errorf("AuthHeader = %q, want Bearer gem-b (first sorted with a credential, not global)", cred.AuthHeader)
		}
		if got := cred.SourceLabel(); got != "backend config (b-g)" {
			t.Errorf("SourceLabel = %q, want backend config (b-g)", got)
		}
	})

	t.Run("non-active fallback never uses global api_key", func(t *testing.T) {
		t.Setenv("GEMINI_API_KEY", "gem-env-must-not-be-used")
		cfg := Config{
			EndpointName: "local",
			Endpoint:     localEP(),
			APIKey:       "global-key-must-not-leak",
			Endpoints: map[string]EndpointConfig{
				"local": localEP(),
				"a-g":   googleEP(""),
			},
			GoogleAPIKeyEnv: "GEMINI_API_KEY",
		}
		cred, err := cfg.ResolveGoogleCredential()
		if err == nil {
			t.Fatalf("expected fail-closed error, got cred=%+v", cred)
		}
		if !strings.Contains(err.Error(), "no credential on endpoint a-g") {
			t.Errorf("error = %q, want 'no credential on endpoint a-g'", err.Error())
		}
		if cred.AuthHeader != "" {
			t.Errorf("AuthHeader must be empty on error, got %q", cred.AuthHeader)
		}
	})

	t.Run("all missing fails closed without env fallback", func(t *testing.T) {
		t.Setenv("GEMINI_API_KEY", "gem-env-must-not-be-used")
		t.Setenv("UNSET_G_KEY", "")
		cfg := Config{
			EndpointName: "local",
			Endpoint:     localEP(),
			Endpoints: map[string]EndpointConfig{
				"local": localEP(),
				"b-g":   {Kind: EndpointKindGoogle, Model: "gemini-2.5-pro", APIKeyEnv: "UNSET_G_KEY"},
				"a-g":   googleEP(""),
			},
			GoogleAPIKeyEnv: "GEMINI_API_KEY",
		}
		cred, err := cfg.ResolveGoogleCredential()
		if err == nil {
			t.Fatalf("expected fail-closed error, got cred=%+v", cred)
		}
		if !strings.Contains(err.Error(), "no credential on endpoint a-g, b-g") {
			t.Errorf("error = %q, want 'no credential on endpoint a-g, b-g'", err.Error())
		}
		if cred.AuthHeader != "" {
			t.Errorf("AuthHeader must be empty on error, got %q", cred.AuthHeader)
		}
	})

	t.Run("custom base_url preserved on active credential", func(t *testing.T) {
		cfg := Config{
			EndpointName: "g-custom",
			Endpoint: EndpointConfig{
				Kind:       EndpointKindGoogle,
				BaseURL:    "https://example.com/custom-google",
				Model:      "gemini-2.5-pro",
				AuthHeader: "Bearer gem-custom",
			},
			GoogleAPIKeyEnv: "GEMINI_API_KEY",
		}
		cred, err := cfg.ResolveGoogleCredential()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cred.BaseURL != "https://example.com/custom-google" {
			t.Errorf("BaseURL = %q, want custom https://example.com/custom-google", cred.BaseURL)
		}
	})

	t.Run("custom base_url preserved on non-active credential and empty defaults", func(t *testing.T) {
		cfg := Config{
			EndpointName: "local",
			Endpoint:     localEP(),
			Endpoints: map[string]EndpointConfig{
				"local": localEP(),
				"a-g": {
					Kind:       EndpointKindGoogle,
					BaseURL:    "https://example.com/custom-google",
					Model:      "gemini-2.5-pro",
					AuthHeader: "Bearer gem-a",
				},
			},
			GoogleAPIKeyEnv: "GEMINI_API_KEY",
		}
		cred, err := cfg.ResolveGoogleCredential()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cred.BaseURL != "https://example.com/custom-google" {
			t.Errorf("BaseURL = %q, want custom https://example.com/custom-google", cred.BaseURL)
		}

		empty := Config{
			EndpointName: "local",
			Endpoint:     localEP(),
			Endpoints: map[string]EndpointConfig{
				"local": localEP(),
				"a-g":   {Kind: EndpointKindGoogle, Model: "gemini-2.5-pro", AuthHeader: "Bearer gem-a"},
			},
			GoogleAPIKeyEnv: "GEMINI_API_KEY",
		}
		cred2, err := empty.ResolveGoogleCredential()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cred2.BaseURL != DefaultGoogleBaseURL {
			t.Errorf("BaseURL = %q, want default %q for empty base_url", cred2.BaseURL, DefaultGoogleBaseURL)
		}
	})

	t.Run("env fallback when no Google endpoints exist", func(t *testing.T) {
		t.Setenv("WAKIL_TEST_GEMINI_KEY", "  gem-env-key  ")
		cfg := Config{
			EndpointName:    "local",
			Endpoint:        localEP(),
			Endpoints:       map[string]EndpointConfig{"local": localEP()},
			GoogleAPIKeyEnv: "WAKIL_TEST_GEMINI_KEY",
		}
		cred, err := cfg.ResolveGoogleCredential()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cred.AuthHeader != "Bearer gem-env-key" {
			t.Errorf("AuthHeader = %q, want Bearer gem-env-key (trimmed)", cred.AuthHeader)
		}
		if cred.BaseURL != DefaultGoogleBaseURL {
			t.Errorf("BaseURL = %q, want default %q", cred.BaseURL, DefaultGoogleBaseURL)
		}
		if cred.Source != OpenRouterSourceEnvironment || cred.EnvVar != "WAKIL_TEST_GEMINI_KEY" {
			t.Errorf("source = %q (%q), want environment (WAKIL_TEST_GEMINI_KEY)", cred.Source, cred.EnvVar)
		}
		if got := cred.SourceLabel(); got != "environment (WAKIL_TEST_GEMINI_KEY)" {
			t.Errorf("SourceLabel = %q, want environment (WAKIL_TEST_GEMINI_KEY)", got)
		}
	})

	t.Run("env fallback fails when env var not set", func(t *testing.T) {
		t.Setenv("WAKIL_TEST_GEMINI_KEY", "")
		cfg := Config{
			EndpointName:    "local",
			Endpoint:        localEP(),
			Endpoints:       map[string]EndpointConfig{"local": localEP()},
			GoogleAPIKeyEnv: "WAKIL_TEST_GEMINI_KEY",
		}
		_, err := cfg.ResolveGoogleCredential()
		if err == nil || !strings.Contains(err.Error(), "google API key not set (WAKIL_TEST_GEMINI_KEY)") {
			t.Errorf("want google API key not set error, got: %v", err)
		}
	})
}

// TestGoogleCredentialSourceLabel pins SourceLabel and its no-leak guarantee.
func TestGoogleCredentialSourceLabel(t *testing.T) {
	cases := []struct {
		name string
		cred GoogleCredential
		want string
	}{
		{"backend with name", GoogleCredential{Source: OpenRouterSourceBackendConfig, EndpointName: "g-main"}, "backend config (g-main)"},
		{"backend without name", GoogleCredential{Source: OpenRouterSourceBackendConfig}, "backend config"},
		{"environment with var", GoogleCredential{Source: OpenRouterSourceEnvironment, EnvVar: "GEMINI_API_KEY"}, "environment (GEMINI_API_KEY)"},
		{"environment without var", GoogleCredential{Source: OpenRouterSourceEnvironment}, "environment"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cred.SourceLabel(); got != tc.want {
				t.Errorf("SourceLabel = %q, want %q", got, tc.want)
			}
		})
	}

	t.Run("SourceLabel never leaks credential value", func(t *testing.T) {
		const secret = "gem-super-secret-value-xyz"
		cfg := Config{
			EndpointName:    "g-main",
			Endpoint:        EndpointConfig{Kind: EndpointKindGoogle, BaseURL: DefaultGoogleBaseURL, Model: "gemini-2.5-pro", AuthHeader: "Bearer " + secret},
			GoogleAPIKeyEnv: "GEMINI_API_KEY",
		}
		cred, err := cfg.ResolveGoogleCredential()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if strings.Contains(cred.SourceLabel(), secret) {
			t.Errorf("SourceLabel leaked secret: %q", cred.SourceLabel())
		}
	})

	t.Run("GEMINI_API_KEY default falls back to GOOGLE_API_KEY", func(t *testing.T) {
		t.Setenv("GEMINI_API_KEY", "")
		t.Setenv("GOOGLE_API_KEY", "AIzaFallbackKey")
		cfg := Config{GoogleAPIKeyEnv: "GEMINI_API_KEY"}
		cred, err := cfg.ResolveGoogleCredential()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cred.AuthHeader != "Bearer AIzaFallbackKey" || cred.EnvVar != "GOOGLE_API_KEY" {
			t.Fatalf("got AuthHeader=%q EnvVar=%q", cred.AuthHeader, cred.EnvVar)
		}
	})
}
