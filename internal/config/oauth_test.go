package config

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// TestOAuth groups the OAuth config tests as subtests so the whole suite is
// selectable with `go test -run TestOAuth`. Each subtest is the same helper
// the corresponding top-level test below calls directly.
func TestOAuth(t *testing.T) {
	t.Run("DefaultAuthPath", testDefaultAuthPath)
	t.Run("EffectiveAuthMode", testEffectiveAuthMode)
	t.Run("AuthHeaderFor_OAuthModeReturnsEmpty", testAuthHeaderForOAuthModeReturnsEmpty)
	t.Run("ValidateOAuth", testValidateOAuth)
	t.Run("ConfigOAuthJSONRoundtrip", testConfigOAuthJSONRoundtrip)
}

// TestDefaultAuthPath pins DefaultAuthPath's resolution order:
// WAKIL_AUTH (absolute only) > $XDG_CONFIG_HOME/wakil/auth.json (absolute
// only) > ~/.config/wakil/auth.json. Relative WAKIL_AUTH and XDG_CONFIG_HOME
// values are ignored, mirroring TestDefaultConfigPathXDGOrder and
// TestDefaultConfigPathRelativeXDGIgnored in xdg_config_test.go.
func TestDefaultAuthPath(t *testing.T) { testDefaultAuthPath(t) }

// TestEffectiveAuthMode pins EffectiveAuthMode: "" -> "api_key",
// "api_key" -> "api_key", "oauth" -> "oauth".
func TestEffectiveAuthMode(t *testing.T) { testEffectiveAuthMode(t) }

// TestAuthHeaderFor_OAuthModeReturnsEmpty pins that an oauth-mode endpoint
// never produces a static Authorization header, even when static credentials
// are also configured — otherwise it would silently fall back to an API key
// instead of using the OAuth token.
func TestAuthHeaderFor_OAuthModeReturnsEmpty(t *testing.T) {
	testAuthHeaderForOAuthModeReturnsEmpty(t)
}

// TestValidateOAuth pins validateOAuth: valid auth modes and redirect ports
// pass, an invalid auth_mode error names the endpoint and the mode, and an
// invalid redirect_port error names the profile and the port.
func TestValidateOAuth(t *testing.T) { testValidateOAuth(t) }

// TestConfigOAuthJSONRoundtrip pins the JSON wire spelling of the endpoints
// and oauth_profiles blocks through an unmarshal -> marshal -> unmarshal
// roundtrip.
func TestConfigOAuthJSONRoundtrip(t *testing.T) { testConfigOAuthJSONRoundtrip(t) }

func testDefaultAuthPath(t *testing.T) {
	tests := []struct {
		name      string
		wakilAuth string
		xdg       string
		// want == "" means the legacy ~/.config/wakil/auth.json path under
		// the per-subtest HOME.
		want string
	}{
		{
			name:      "WAKIL_AUTH absolute wins over XDG and legacy",
			wakilAuth: "/elsewhere/auth.json",
			xdg:       "/xdg-config",
			want:      "/elsewhere/auth.json",
		},
		{
			name:      "WAKIL_AUTH absolute wins when XDG is unset",
			wakilAuth: "/elsewhere/auth.json",
			xdg:       "",
			want:      "/elsewhere/auth.json",
		},
		{
			name:      "WAKIL_AUTH relative ignored falls through to absolute XDG",
			wakilAuth: "relative/auth.json",
			xdg:       "/xdg-config",
			want:      filepath.Join("/xdg-config", "wakil", "auth.json"),
		},
		{
			name:      "WAKIL_AUTH relative ignored falls through to legacy",
			wakilAuth: "relative/auth.json",
			xdg:       "",
			want:      "",
		},
		{
			name:      "WAKIL_AUTH and XDG both relative ignored fall through to legacy",
			wakilAuth: "relative/auth.json",
			xdg:       "relative/xdg",
			want:      "",
		},
		{
			name:      "XDG_CONFIG_HOME absolute wins over legacy",
			wakilAuth: "",
			xdg:       "/xdg-config",
			want:      filepath.Join("/xdg-config", "wakil", "auth.json"),
		},
		{
			name:      "XDG_CONFIG_HOME relative ignored falls through to legacy",
			wakilAuth: "",
			xdg:       "relative/xdg",
			want:      "",
		},
		{
			name:      "neither set falls back to ~/.config/wakil/auth.json",
			wakilAuth: "",
			xdg:       "",
			want:      "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("WAKIL_AUTH", tc.wakilAuth)
			t.Setenv("XDG_CONFIG_HOME", tc.xdg)

			want := tc.want
			if want == "" {
				want = filepath.Join(home, ".config", "wakil", "auth.json")
			}
			if got := DefaultAuthPath(); got != want {
				t.Errorf("DefaultAuthPath() = %q, want %q (WAKIL_AUTH=%q XDG_CONFIG_HOME=%q HOME=%q)",
					got, want, tc.wakilAuth, tc.xdg, home)
			}
		})
	}
}

func testEffectiveAuthMode(t *testing.T) {
	if AuthModeAPIKey != "api_key" {
		t.Errorf("AuthModeAPIKey = %q, want %q", AuthModeAPIKey, "api_key")
	}
	if AuthModeOAuth != "oauth" {
		t.Errorf("AuthModeOAuth = %q, want %q", AuthModeOAuth, "oauth")
	}

	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "empty defaults to api_key", in: "", want: "api_key"},
		{name: "api_key stays api_key", in: "api_key", want: "api_key"},
		{name: "oauth stays oauth", in: "oauth", want: "oauth"},
		// EffectiveAuthMode passes unknown values through verbatim;
		// validateOAuth is what rejects them.
		{name: "unknown returned verbatim", in: "bogus", want: "bogus"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := EffectiveAuthMode(EndpointConfig{AuthMode: tc.in}); got != tc.want {
				t.Errorf("EffectiveAuthMode(AuthMode=%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func testAuthHeaderForOAuthModeReturnsEmpty(t *testing.T) {
	const envName = "WAKIL_TEST_OAUTH_API_KEY"
	tests := []struct {
		name      string
		ep        EndpointConfig
		cfgAPIKey string
		envValue  string
		want      string
	}{
		{
			name: "oauth ignores endpoint AuthHeader",
			ep: EndpointConfig{
				AuthMode:   AuthModeOAuth,
				AuthHeader: "Bearer ep-static",
			},
			want: "",
		},
		{
			name: "oauth ignores APIKeyEnv",
			ep: EndpointConfig{
				AuthMode:  AuthModeOAuth,
				APIKeyEnv: envName,
			},
			envValue: "env-secret",
			want:     "",
		},
		{
			name: "oauth ignores legacy Config APIKey",
			ep: EndpointConfig{
				AuthMode: AuthModeOAuth,
			},
			cfgAPIKey: "legacy-secret",
			want:      "",
		},
		{
			name: "oauth ignores AuthHeader and APIKeyEnv and legacy APIKey together",
			ep: EndpointConfig{
				AuthMode:   AuthModeOAuth,
				AuthHeader: "Bearer ep-static",
				APIKeyEnv:  envName,
			},
			cfgAPIKey: "legacy-secret",
			envValue:  "env-secret",
			want:      "",
		},
		{
			name: "oauth with literal mode string ignores all credentials",
			ep: EndpointConfig{
				AuthMode:   "oauth",
				AuthHeader: "Bearer ep-static",
				APIKeyEnv:  envName,
			},
			cfgAPIKey: "legacy-secret",
			envValue:  "env-secret",
			want:      "",
		},
		// Controls: the same credentials are returned when the endpoint is
		// not in oauth mode, so the oauth cases above are not vacuous.
		{
			name: "control explicit api_key returns AuthHeader",
			ep: EndpointConfig{
				AuthMode:   AuthModeAPIKey,
				AuthHeader: "Bearer ep-static",
				APIKeyEnv:  envName,
			},
			cfgAPIKey: "legacy-secret",
			envValue:  "env-secret",
			want:      "Bearer ep-static",
		},
		{
			name: "control empty AuthMode returns APIKeyEnv value",
			ep: EndpointConfig{
				APIKeyEnv: envName,
			},
			cfgAPIKey: "legacy-secret",
			envValue:  "env-secret",
			want:      "Bearer env-secret",
		},
		{
			name:      "control empty AuthMode falls back to legacy Config APIKey",
			ep:        EndpointConfig{},
			cfgAPIKey: "legacy-secret",
			want:      "Bearer legacy-secret",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envName, tc.envValue)
			cfg := Config{APIKey: tc.cfgAPIKey}
			if got := cfg.AuthHeaderFor(tc.ep); got != tc.want {
				t.Errorf("AuthHeaderFor(AuthMode=%q AuthHeader=%q APIKeyEnv=%q) with Config.APIKey=%q env %s=%q = %q, want %q",
					tc.ep.AuthMode, tc.ep.AuthHeader, tc.ep.APIKeyEnv, tc.cfgAPIKey, envName, tc.envValue, got, tc.want)
			}
		})
	}

	// The active-endpoint convenience path must be empty for oauth too:
	// AuthHeader delegates to AuthHeaderFor(c.Endpoint).
	t.Run("oauth active endpoint via AuthHeader returns empty", func(t *testing.T) {
		t.Setenv(envName, "env-secret")
		cfg := Config{
			APIKey: "legacy-secret",
			Endpoint: EndpointConfig{
				AuthMode:   AuthModeOAuth,
				AuthHeader: "Bearer ep-static",
				APIKeyEnv:  envName,
			},
			EndpointName: "e",
		}
		if got := cfg.AuthHeader(); got != "" {
			t.Errorf("AuthHeader() = %q, want %q for oauth endpoint", got, "")
		}
		if got := cfg.AuthHeaderFor(cfg.Endpoint); got != "" {
			t.Errorf("AuthHeaderFor(Endpoint) = %q, want %q for oauth endpoint", got, "")
		}
	})
}

func testValidateOAuth(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
		// wantErr lists substrings the error must contain; empty means the
		// config must validate.
		wantErr []string
	}{
		{
			name: "valid empty config",
			cfg:  Config{},
		},
		{
			name: "valid empty auth_mode on endpoint",
			cfg: Config{Endpoints: map[string]EndpointConfig{
				"e": {AuthMode: ""},
			}},
		},
		{
			name: "valid api_key auth_mode on endpoint",
			cfg: Config{Endpoints: map[string]EndpointConfig{
				"e": {AuthMode: AuthModeAPIKey},
			}},
		},
		{
			name: "valid oauth auth_mode on endpoint",
			cfg: Config{Endpoints: map[string]EndpointConfig{
				"e": {AuthMode: AuthModeOAuth, OAuthProfile: "google"},
			}},
		},
		{
			name: "valid oauth auth_mode on active endpoint",
			cfg: Config{
				Endpoint:     EndpointConfig{AuthMode: AuthModeOAuth},
				EndpointName: "e",
			},
		},
		{
			name: "valid redirect ports including 0 ephemeral and 65535 max",
			cfg: Config{OAuthProfiles: map[string]OAuthProfileConfig{
				"ephemeral": {RedirectPort: 0},
				"custom":    {RedirectPort: 8080},
				"max":       {RedirectPort: 65535},
			}},
		},
		{
			name: "valid combined endpoint and profile",
			cfg: Config{
				Endpoints: map[string]EndpointConfig{
					"oauth-ep": {AuthMode: AuthModeOAuth, OAuthProfile: "google"},
					"local-ep": {AuthMode: AuthModeAPIKey},
				},
				OAuthProfiles: map[string]OAuthProfileConfig{
					"google": {Provider: "google", RedirectPort: 8765},
				},
			},
		},
		{
			name: "invalid auth_mode on endpoints entry names endpoint and mode",
			cfg: Config{Endpoints: map[string]EndpointConfig{
				"bad-ep": {AuthMode: "bogus"},
			}},
			wantErr: []string{`"bad-ep"`, `"bogus"`, "auth_mode"},
		},
		{
			name: "invalid uppercase OAUTH auth_mode on endpoint",
			cfg: Config{Endpoints: map[string]EndpointConfig{
				"oauth-ep": {AuthMode: "OAUTH"},
			}},
			wantErr: []string{`"oauth-ep"`, `"OAUTH"`, "auth_mode"},
		},
		{
			name: "invalid auth_mode on active endpoint names EndpointName",
			cfg: Config{
				Endpoint:     EndpointConfig{AuthMode: "nope"},
				EndpointName: "active-ep",
			},
			wantErr: []string{`"active-ep"`, `"nope"`, "auth_mode"},
		},
		{
			name: "invalid auth_mode on active endpoint without name defaults to active",
			cfg: Config{
				Endpoint: EndpointConfig{AuthMode: "nope"},
			},
			wantErr: []string{`"active"`, `"nope"`, "auth_mode"},
		},
		{
			name: "invalid redirect_port above 65535 names profile and port",
			cfg: Config{OAuthProfiles: map[string]OAuthProfileConfig{
				"google": {Provider: "google", RedirectPort: 65536},
			}},
			wantErr: []string{"oauth_profiles.google.redirect_port", "65536"},
		},
		{
			name: "invalid redirect_port far above max names profile and port",
			cfg: Config{OAuthProfiles: map[string]OAuthProfileConfig{
				"custom": {RedirectPort: 70000},
			}},
			wantErr: []string{"oauth_profiles.custom.redirect_port", "70000"},
		},
		{
			name: "invalid negative redirect_port names profile and port",
			cfg: Config{OAuthProfiles: map[string]OAuthProfileConfig{
				"google": {Provider: "google", RedirectPort: -1},
			}},
			wantErr: []string{"oauth_profiles.google.redirect_port", "-1"},
		},
		{
			name: "invalid large negative redirect_port names profile and port",
			cfg: Config{OAuthProfiles: map[string]OAuthProfileConfig{
				"custom": {RedirectPort: -8080},
			}},
			wantErr: []string{"oauth_profiles.custom.redirect_port", "-8080"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateOAuth(tc.cfg)
			if len(tc.wantErr) == 0 {
				if err != nil {
					t.Errorf("validateOAuth() = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("validateOAuth() = nil, want error containing %q", tc.wantErr)
			}
			for _, sub := range tc.wantErr {
				if !strings.Contains(err.Error(), sub) {
					t.Errorf("validateOAuth() error = %q, want it to contain %q", err.Error(), sub)
				}
			}
		})
	}
}

func testConfigOAuthJSONRoundtrip(t *testing.T) {
	// client_secret_env carries the env var NAME only, never a secret value.
	const input = `{
		"default_endpoint": "google-ep",
		"endpoints": {
			"google-ep": {
				"kind": "openai",
				"base_url": "https://generativelanguage.googleapis.com",
				"model": "gemini-2.5-pro",
				"auth_mode": "oauth",
				"oauth_profile": "google"
			},
			"local": {
				"kind": "openai",
				"base_url": "http://localhost:11400",
				"model": "qwen3.6-35b",
				"api_key_env": "LOCAL_API_KEY"
			}
		},
		"oauth_profiles": {
			"google": {
				"provider": "google",
				"client_id": "123.apps.googleusercontent.com",
				"client_secret_env": "GOOGLE_OAUTH_CLIENT_SECRET",
				"auth_url": "https://accounts.google.com/o/oauth2/v2/auth",
				"token_url": "https://oauth2.googleapis.com/token",
				"scopes": ["openid", "https://www.googleapis.com/auth/generative-language"],
				"redirect_port": 8765
			},
			"custom": {
				"provider": "custom",
				"client_id": "custom-client",
				"client_secret_env": "CUSTOM_OAUTH_CLIENT_SECRET",
				"redirect_port": 0
			}
		}
	}`

	var cfg Config
	if err := json.Unmarshal([]byte(input), &cfg); err != nil {
		t.Fatalf("json.Unmarshal(input): %v", err)
	}

	if cfg.DefaultEndpoint != "google-ep" {
		t.Errorf("DefaultEndpoint = %q, want %q", cfg.DefaultEndpoint, "google-ep")
	}

	ep, ok := cfg.Endpoints["google-ep"]
	if !ok {
		t.Fatalf("Endpoints missing %q, got %v", "google-ep", cfg.Endpoints)
	}
	if ep.AuthMode != "oauth" {
		t.Errorf("google-ep AuthMode = %q, want %q", ep.AuthMode, "oauth")
	}
	if ep.OAuthProfile != "google" {
		t.Errorf("google-ep OAuthProfile = %q, want %q", ep.OAuthProfile, "google")
	}
	if ep.Kind != EndpointKindOpenAI {
		t.Errorf("google-ep Kind = %q, want %q", ep.Kind, EndpointKindOpenAI)
	}
	if ep.BaseURL != "https://generativelanguage.googleapis.com" {
		t.Errorf("google-ep BaseURL = %q, want %q", ep.BaseURL, "https://generativelanguage.googleapis.com")
	}
	if ep.Model != "gemini-2.5-pro" {
		t.Errorf("google-ep Model = %q, want %q", ep.Model, "gemini-2.5-pro")
	}

	local, ok := cfg.Endpoints["local"]
	if !ok {
		t.Fatalf("Endpoints missing %q, got %v", "local", cfg.Endpoints)
	}
	if local.AuthMode != "" {
		t.Errorf("local AuthMode = %q, want %q (unset)", local.AuthMode, "")
	}
	if local.APIKeyEnv != "LOCAL_API_KEY" {
		t.Errorf("local APIKeyEnv = %q, want %q", local.APIKeyEnv, "LOCAL_API_KEY")
	}

	profile, ok := cfg.OAuthProfiles["google"]
	if !ok {
		t.Fatalf("OAuthProfiles missing %q, got %v", "google", cfg.OAuthProfiles)
	}
	if profile.Provider != "google" {
		t.Errorf("google profile Provider = %q, want %q", profile.Provider, "google")
	}
	if profile.ClientID != "123.apps.googleusercontent.com" {
		t.Errorf("google profile ClientID = %q, want %q", profile.ClientID, "123.apps.googleusercontent.com")
	}
	if profile.ClientSecretEnv != "GOOGLE_OAUTH_CLIENT_SECRET" {
		t.Errorf("google profile ClientSecretEnv = %q, want %q", profile.ClientSecretEnv, "GOOGLE_OAUTH_CLIENT_SECRET")
	}
	if profile.AuthURL != "https://accounts.google.com/o/oauth2/v2/auth" {
		t.Errorf("google profile AuthURL = %q, want %q", profile.AuthURL, "https://accounts.google.com/o/oauth2/v2/auth")
	}
	if profile.TokenURL != "https://oauth2.googleapis.com/token" {
		t.Errorf("google profile TokenURL = %q, want %q", profile.TokenURL, "https://oauth2.googleapis.com/token")
	}
	wantScopes := []string{"openid", "https://www.googleapis.com/auth/generative-language"}
	if !slices.Equal(profile.Scopes, wantScopes) {
		t.Errorf("google profile Scopes = %q, want %q", profile.Scopes, wantScopes)
	}
	if profile.RedirectPort != 8765 {
		t.Errorf("google profile RedirectPort = %d, want %d", profile.RedirectPort, 8765)
	}

	custom, ok := cfg.OAuthProfiles["custom"]
	if !ok {
		t.Fatalf("OAuthProfiles missing %q, got %v", "custom", cfg.OAuthProfiles)
	}
	if custom.Provider != "custom" || custom.ClientID != "custom-client" {
		t.Errorf("custom profile = %+v, want provider %q client_id %q", custom, "custom", "custom-client")
	}
	if custom.ClientSecretEnv != "CUSTOM_OAUTH_CLIENT_SECRET" {
		t.Errorf("custom profile ClientSecretEnv = %q, want %q", custom.ClientSecretEnv, "CUSTOM_OAUTH_CLIENT_SECRET")
	}
	if custom.RedirectPort != 0 {
		t.Errorf("custom profile RedirectPort = %d, want %d (0 = ephemeral)", custom.RedirectPort, 0)
	}

	if err := validateOAuth(cfg); err != nil {
		t.Errorf("parsed config should validate: %v", err)
	}

	marshaled, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("json.Marshal(cfg): %v", err)
	}
	for _, sub := range []string{
		`"auth_mode":"oauth"`,
		`"oauth_profile":"google"`,
		`"oauth_profiles"`,
		`"provider":"google"`,
		`"client_id":"123.apps.googleusercontent.com"`,
		`"client_secret_env":"GOOGLE_OAUTH_CLIENT_SECRET"`,
		`"auth_url":"https://accounts.google.com/o/oauth2/v2/auth"`,
		`"token_url":"https://oauth2.googleapis.com/token"`,
		`"redirect_port":8765`,
		`"api_key_env":"LOCAL_API_KEY"`,
	} {
		if !strings.Contains(string(marshaled), sub) {
			t.Errorf("marshaled JSON %s does not contain %q", marshaled, sub)
		}
	}

	var cfg2 Config
	if err := json.Unmarshal(marshaled, &cfg2); err != nil {
		t.Fatalf("json.Unmarshal(marshaled): %v", err)
	}
	if cfg2.DefaultEndpoint != cfg.DefaultEndpoint {
		t.Errorf("roundtrip DefaultEndpoint = %q, want %q", cfg2.DefaultEndpoint, cfg.DefaultEndpoint)
	}
	if !reflect.DeepEqual(cfg2.Endpoints, cfg.Endpoints) {
		t.Errorf("roundtrip Endpoints mismatch:\n got %#v\nwant %#v", cfg2.Endpoints, cfg.Endpoints)
	}
	if !reflect.DeepEqual(cfg2.OAuthProfiles, cfg.OAuthProfiles) {
		t.Errorf("roundtrip OAuthProfiles mismatch:\n got %#v\nwant %#v", cfg2.OAuthProfiles, cfg.OAuthProfiles)
	}
	// Spot-check the roundtripped OAuth fields directly (not only DeepEqual,
	// so a pair of equally-wrong parses cannot pass).
	if got := cfg2.Endpoints["google-ep"].AuthMode; got != "oauth" {
		t.Errorf("roundtrip google-ep AuthMode = %q, want %q", got, "oauth")
	}
	if got := cfg2.Endpoints["google-ep"].OAuthProfile; got != "google" {
		t.Errorf("roundtrip google-ep OAuthProfile = %q, want %q", got, "google")
	}
	if got := cfg2.OAuthProfiles["google"].RedirectPort; got != 8765 {
		t.Errorf("roundtrip google RedirectPort = %d, want %d", got, 8765)
	}
	if got := cfg2.OAuthProfiles["google"].ClientSecretEnv; got != "GOOGLE_OAUTH_CLIENT_SECRET" {
		t.Errorf("roundtrip google ClientSecretEnv = %q, want %q", got, "GOOGLE_OAUTH_CLIENT_SECRET")
	}
	if err := validateOAuth(cfg2); err != nil {
		t.Errorf("roundtripped config should validate: %v", err)
	}
}
