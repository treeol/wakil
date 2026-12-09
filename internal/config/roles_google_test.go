package config

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func googleEndpointConfig() map[string]EndpointConfig {
	return map[string]EndpointConfig{
		"google-main": {Kind: EndpointKindGoogle},
	}
}

func TestGoogleToolRoles(t *testing.T) {
	maxTokens := 1024
	t.Run("valid roles pass", func(t *testing.T) {
		cfg := &Config{
			Endpoints: googleEndpointConfig(),
			Roles: RolesConfig{
				Search: &GoogleToolRoleConfig{
					Model:     "gemini-search",
					Endpoint:  "google-main",
					MaxTokens: &maxTokens,
				},
				Maps: &GoogleToolRoleConfig{
					Model:           "gemini-maps",
					Endpoint:        "google-main",
					DefaultLocation: &LatLngConfig{Lat: 37.7749, Lng: -122.4194},
				},
				URLContext: &GoogleToolRoleConfig{
					Model:    "gemini-url",
					Endpoint: "google-main",
				},
			},
		}
		if err := validateRolesConfig(cfg); err != nil {
			t.Fatalf("validateRolesConfig() error = %v, want nil", err)
		}
	})

	t.Run("unset roles omitted from JSON", func(t *testing.T) {
		cfg := &Config{Endpoints: googleEndpointConfig()}
		data, err := json.Marshal(cfg.Roles)
		if err != nil {
			t.Fatalf("json.Marshal() error = %v", err)
		}
		for _, key := range []string{`"search"`, `"maps"`, `"url_context"`} {
			if strings.Contains(string(data), key) {
				t.Errorf("marshaled roles %s contains %s, want omitted", data, key)
			}
		}
	})

	t.Run("non-Google endpoint rejected", func(t *testing.T) {
		cfg := &Config{
			Endpoints: map[string]EndpointConfig{
				"openai-main": {Kind: "openai"},
			},
			Roles: RolesConfig{
				Search: &GoogleToolRoleConfig{Model: "model", Endpoint: "openai-main"},
			},
		}
		err := validateRolesConfig(cfg)
		if err == nil {
			t.Fatal("validateRolesConfig() error = nil, want non-Google endpoint rejection")
		}
		if !strings.Contains(err.Error(), `kind "google"`) {
			t.Errorf("validateRolesConfig() error = %q, want substring %q", err, `kind "google"`)
		}
	})

	t.Run("unknown endpoint rejected", func(t *testing.T) {
		cfg := &Config{
			Endpoints: googleEndpointConfig(),
			Roles: RolesConfig{
				Search: &GoogleToolRoleConfig{Model: "model", Endpoint: "missing"},
			},
		}
		err := validateRolesConfig(cfg)
		if err == nil {
			t.Fatal("validateRolesConfig() error = nil, want unknown endpoint rejection")
		}
		if !strings.Contains(err.Error(), "not found") {
			t.Errorf("validateRolesConfig() error = %q, want substring %q", err, "not found")
		}
	})

	t.Run("out-of-bounds default_location rejected", func(t *testing.T) {
		tests := []struct {
			name string
			loc  LatLngConfig
		}{
			{name: "lat too high", loc: LatLngConfig{Lat: 91}},
			{name: "lng too low", loc: LatLngConfig{Lng: -181}},
			{name: "lat NaN", loc: LatLngConfig{Lat: math.NaN()}},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				loc := tt.loc
				cfg := &Config{
					Endpoints: googleEndpointConfig(),
					Roles: RolesConfig{
						Maps: &GoogleToolRoleConfig{
							Model:           "model",
							Endpoint:        "google-main",
							DefaultLocation: &loc,
						},
					},
				}
				if err := validateRolesConfig(cfg); err == nil {
					t.Errorf("validateRolesConfig() error = nil, want out-of-bounds default_location rejection for %+v", tt.loc)
				}
			})
		}
	})

	t.Run("invalid timeout and max_tokens rejected", func(t *testing.T) {
		zero := 0
		negative := -1
		tests := []struct {
			name string
			role *GoogleToolRoleConfig
		}{
			{
				name: "negative timeout_seconds",
				role: &GoogleToolRoleConfig{Model: "model", Endpoint: "google-main", TimeoutSeconds: -1},
			},
			{
				name: "zero max_tokens",
				role: &GoogleToolRoleConfig{Model: "model", Endpoint: "google-main", MaxTokens: &zero},
			},
			{
				name: "negative max_tokens",
				role: &GoogleToolRoleConfig{Model: "model", Endpoint: "google-main", MaxTokens: &negative},
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				cfg := &Config{
					Endpoints: googleEndpointConfig(),
					Roles:     RolesConfig{Search: tt.role},
				}
				if err := validateRolesConfig(cfg); err == nil {
					t.Errorf("validateRolesConfig() error = nil, want rejection for %s", tt.name)
				}
			})
		}
	})
}
