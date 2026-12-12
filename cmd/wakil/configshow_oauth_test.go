package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestConfigShowOAuth(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ILM_BASE_URL", "")
	t.Setenv("WAKIL_BASE_URL", "")

	cfgContent := `{
		"endpoints": {
			"oauth-ep": {
				"kind": "google",
				"model": "gemini-2.5-pro",
				"auth_mode": "oauth",
				"oauth_profile": "google"
			}
		},
		"default_endpoint": "oauth-ep",
		"oauth_profiles": {
			"google": {
				"provider": "google",
				"client_id": "google-client-id-123.apps.googleusercontent.com",
				"client_secret_env": "GOOGLE_OAUTH_CLIENT_SECRET",
				"scopes": ["https://www.googleapis.com/auth/generative-language"]
			}
		}
	}`

	cfgPath := writeTestCfg(t, cfgContent)
	var out, errb bytes.Buffer
	getenv := envOf(map[string]string{
		"GOOGLE_OAUTH_CLIENT_SECRET": "secret_secret_12345",
	})

	code := runConfigShow(&out, &errb, []string{"--config", cfgPath, "--sandbox", "direct"}, getenv)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}

	s := out.String()
	if strings.Contains(s, "secret_secret_12345") {
		t.Fatalf("leaked client secret in config show:\n%s", s)
	}

	expectedRows := []string{
		"endpoint.auth_mode", "oauth",
		"endpoint.oauth_profile", "google",
		"oauth_profiles.google.provider", "google",
		"oauth_profiles.google.client_id", "google-client-id-123.apps.googleusercontent.com",
		"oauth_profiles.google.client_secret_env", "GOOGLE_OAUTH_CLIENT_SECRET (set)",
		"oauth_profiles.google.scopes", "https://www.googleapis.com/auth/generative-language",
	}
	for i := 0; i < len(expectedRows); i += 2 {
		k := expectedRows[i]
		v := expectedRows[i+1]
		if !strings.Contains(s, k) || !strings.Contains(s, v) {
			t.Errorf("expected row %s with value %s in:\n%s", k, v, s)
		}
	}
}
