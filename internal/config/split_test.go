package config

import (
	"testing"
)

func TestSplitEndpointModel(t *testing.T) {
	cfg := Config{
		Endpoints: map[string]EndpointConfig{
			"router-primary": {
				BaseURL: "https://openrouter.ai/api/v1",
				Kind:    EndpointKindOpenAI,
			},
			"fast-openai": {
				BaseURL: "https://api.openai.com/v1",
				Kind:    EndpointKindOpenAI,
			},
			"gemini-cloud": {
				BaseURL: "https://generativelanguage.googleapis.com",
				Kind:    EndpointKindGoogle,
			},
		},
	}

	tests := []struct {
		name         string
		spec         string
		wantEndpoint string
		wantModel    string
	}{
		{
			name:         "empty",
			spec:         "",
			wantEndpoint: "",
			wantModel:    "",
		},
		{
			name:         "plain_model_no_colon",
			spec:         "gpt-4o",
			wantEndpoint: "",
			wantModel:    "gpt-4o",
		},
		{
			name:         "configured_endpoint_name",
			spec:         "fast-openai:gpt-4o-mini",
			wantEndpoint: "fast-openai",
			wantModel:    "gpt-4o-mini",
		},
		{
			name:         "provider_alias_or",
			spec:         "or:meta/muse-ember-1.1:free",
			wantEndpoint: "router-primary",
			wantModel:    "meta/muse-ember-1.1:free",
		},
		{
			name:         "provider_alias_openrouter",
			spec:         "openrouter:anthropic/claude-3.5-sonnet",
			wantEndpoint: "router-primary",
			wantModel:    "anthropic/claude-3.5-sonnet",
		},
		{
			name:         "provider_alias_openai",
			spec:         "openai:gpt-4o",
			wantEndpoint: "fast-openai",
			wantModel:    "gpt-4o",
		},
		{
			name:         "provider_alias_google",
			spec:         "google:gemini-2.5-flash",
			wantEndpoint: "gemini-cloud",
			wantModel:    "gemini-2.5-flash",
		},
		{
			name:         "provider_alias_gemini",
			spec:         "gemini:gemini-2.5-pro",
			wantEndpoint: "gemini-cloud",
			wantModel:    "gemini-2.5-pro",
		},
		{
			name:         "colon_in_model_tag_unknown_prefix",
			spec:         "qwen2.5-coder:32b",
			wantEndpoint: "",
			wantModel:    "qwen2.5-coder:32b",
		},
		{
			name:         "multiple_colons_with_configured_endpoint",
			spec:         "fast-openai:org:custom-model:v1",
			wantEndpoint: "fast-openai",
			wantModel:    "org:custom-model:v1",
		},
		{
			name:         "multiple_colons_with_unknown_prefix",
			spec:         "unknown:model:tag:latest",
			wantEndpoint: "",
			wantModel:    "unknown:model:tag:latest",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotEp, gotModel := SplitEndpointModel(cfg, tc.spec)
			if gotEp != tc.wantEndpoint {
				t.Errorf("SplitEndpointModel(%q) gotEndpoint = %q, want %q", tc.spec, gotEp, tc.wantEndpoint)
			}
			if gotModel != tc.wantModel {
				t.Errorf("SplitEndpointModel(%q) gotModel = %q, want %q", tc.spec, gotModel, tc.wantModel)
			}
		})
	}
}

func TestValidateRolesConfig_EndpointModelNormalization(t *testing.T) {
	cfg := Config{
		Endpoints: map[string]EndpointConfig{
			"fast-openai": {
				BaseURL: "https://api.openai.com/v1",
				Kind:    EndpointKindOpenAI,
			},
			"gemini-cloud": {
				BaseURL: "https://generativelanguage.googleapis.com",
				Kind:    EndpointKindGoogle,
			},
		},
		Roles: RolesConfig{
			Reader: RoleConfig{
				Model: "fast-openai:  gpt-4o-mini",
			},
			Writer: &WriterRoleConfig{
				Model: "fast-openai: gpt-4o",
			},
			Search: &GoogleToolRoleConfig{
				Model: "gemini-cloud:gemini-2.5-flash",
			},
			Maps: &GoogleToolRoleConfig{
				Model: "gemini-cloud:gemini-2.5-flash",
			},
			URLContext: &GoogleToolRoleConfig{
				Model: "gemini-cloud:gemini-2.5-flash",
			},
		},
	}

	if err := validateRolesConfig(&cfg); err != nil {
		t.Fatalf("validateRolesConfig failed: %v", err)
	}

	if cfg.Roles.Reader.Endpoint != "fast-openai" || cfg.Roles.Reader.Model != "gpt-4o-mini" {
		t.Errorf("Reader normalized = (%q, %q), want (fast-openai, gpt-4o-mini)", cfg.Roles.Reader.Endpoint, cfg.Roles.Reader.Model)
	}
	if cfg.Roles.Writer.Endpoint != "fast-openai" || cfg.Roles.Writer.Model != "gpt-4o" {
		t.Errorf("Writer normalized = (%q, %q), want (fast-openai, gpt-4o)", cfg.Roles.Writer.Endpoint, cfg.Roles.Writer.Model)
	}
	if cfg.Roles.Search.Endpoint != "gemini-cloud" || cfg.Roles.Search.Model != "gemini-2.5-flash" {
		t.Errorf("Search normalized = (%q, %q), want (gemini-cloud, gemini-2.5-flash)", cfg.Roles.Search.Endpoint, cfg.Roles.Search.Model)
	}
	if cfg.Roles.Maps.Endpoint != "gemini-cloud" || cfg.Roles.Maps.Model != "gemini-2.5-flash" {
		t.Errorf("Maps normalized = (%q, %q), want (gemini-cloud, gemini-2.5-flash)", cfg.Roles.Maps.Endpoint, cfg.Roles.Maps.Model)
	}
	if cfg.Roles.URLContext.Endpoint != "gemini-cloud" || cfg.Roles.URLContext.Model != "gemini-2.5-flash" {
		t.Errorf("URLContext normalized = (%q, %q), want (gemini-cloud, gemini-2.5-flash)", cfg.Roles.URLContext.Endpoint, cfg.Roles.URLContext.Model)
	}

	// Idempotency: validate again, ensure values do not change.
	if err := validateRolesConfig(&cfg); err != nil {
		t.Fatalf("second validateRolesConfig failed: %v", err)
	}
	if cfg.Roles.Reader.Endpoint != "fast-openai" || cfg.Roles.Reader.Model != "gpt-4o-mini" {
		t.Errorf("Reader after second validation = (%q, %q), want (fast-openai, gpt-4o-mini)", cfg.Roles.Reader.Endpoint, cfg.Roles.Reader.Model)
	}
}
