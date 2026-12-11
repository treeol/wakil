package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// Auth modes for an endpoint. AuthModeAPIKey is the default static-credential
// flow (auth_header / api_key_env / legacy api_key). AuthModeOAuth selects a
// dynamic Bearer token from the OAuth token store (see internal/auth and
// DefaultAuthPath).
const (
	AuthModeAPIKey = "api_key"
	AuthModeOAuth  = "oauth"
)

// OAuthProfileConfig describes one OAuth client. It contains no secret values:
// the client secret, when the provider requires one, is named via
// ClientSecretEnv and read from the host environment only.
type OAuthProfileConfig struct {
	Provider        string   `json:"provider,omitempty"`          // preset name, e.g. "google"
	ClientID        string   `json:"client_id,omitempty"`         // OAuth client ID (public identifier)
	ClientSecretEnv string   `json:"client_secret_env,omitempty"` // env var NAME holding the client secret, never the value
	AuthURL         string   `json:"auth_url,omitempty"`          // authorization endpoint; empty = provider preset
	TokenURL        string   `json:"token_url,omitempty"`         // token endpoint; empty = provider preset
	Scopes          []string `json:"scopes,omitempty"`            // empty = provider preset defaults
	RedirectPort    int      `json:"redirect_port,omitempty"`     // loopback redirect port; 0 = ephemeral
}

// EffectiveAuthMode resolves an endpoint's auth mode: an unset AuthMode means
// the default static API-key flow, preserving byte-for-byte the pre-OAuth
// behaviour for existing configs.
func EffectiveAuthMode(ep EndpointConfig) string {
	if ep.AuthMode == "" {
		return AuthModeAPIKey
	}
	return ep.AuthMode
}

// DefaultAuthPath returns the OAuth token store path used when no location is
// given (WAKIL_AUTH, else $XDG_CONFIG_HOME/wakil/auth.json, else
// ~/.config/wakil/auth.json). Mirrors DefaultConfigPath: an absolute
// XDG_CONFIG_HOME only; a relative one is invalid per the XDG spec and is
// ignored.
func DefaultAuthPath() string { return defaultAuthPath() }

func defaultAuthPath() string {
	if x := os.Getenv("WAKIL_AUTH"); x != "" {
		if filepath.IsAbs(x) {
			return x
		}
	}
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" && filepath.IsAbs(x) {
		return filepath.Join(x, "wakil", "auth.json")
	}
	return legacyAuthPath()
}

func legacyAuthPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "wakil", "auth.json")
}

// validateOAuth checks the OAuth surface of a loaded config: every endpoint's
// AuthMode must be unset, "api_key", or "oauth", every named profile's
// RedirectPort must be a valid TCP port (0 = ephemeral loopback port), and
// every non-empty AuthURL/TokenURL must use https, or http on a loopback host
// (a local test provider); empty URLs fall back to the provider preset.
// Referenced-profile existence is deliberately not checked here: it is
// resolved at OAuth use time (internal/auth), so `wakil auth login` can run
// against a config whose profile entry it creates on first login.
func validateOAuth(cfg Config) error {
	for name, ep := range cfg.Endpoints {
		switch ep.AuthMode {
		case "", AuthModeAPIKey, AuthModeOAuth:
		default:
			return fmt.Errorf("endpoint %q: auth_mode must be %q or %q (got %q)", name, AuthModeAPIKey, AuthModeOAuth, ep.AuthMode)
		}
	}
	// The resolved active endpoint is validated too: hand-built configs and
	// legacy-synthesized endpoints carry their AuthMode on Endpoint, not in
	// the Endpoints map.
	switch cfg.Endpoint.AuthMode {
	case "", AuthModeAPIKey, AuthModeOAuth:
	default:
		name := cfg.EndpointName
		if name == "" {
			name = "active"
		}
		return fmt.Errorf("endpoint %q: auth_mode must be %q or %q (got %q)", name, AuthModeAPIKey, AuthModeOAuth, cfg.Endpoint.AuthMode)
	}
	for name, p := range cfg.OAuthProfiles {
		if p.RedirectPort < 0 || p.RedirectPort > 65535 {
			return fmt.Errorf("oauth_profiles.%s.redirect_port must be in range 0-65535 (got %d; 0 = ephemeral loopback port)", name, p.RedirectPort)
		}
		if err := validateOAuthURL(p.AuthURL, "oauth_profiles."+name+".auth_url"); err != nil {
			return err
		}
		if err := validateOAuthURL(p.TokenURL, "oauth_profiles."+name+".token_url"); err != nil {
			return err
		}
	}
	return nil
}

// validateOAuthURL checks one OAuth endpoint URL: empty means the provider
// preset supplies it, https is always accepted, and plain http is accepted
// only for a loopback host (localhost or a loopback IP literal such as
// 127.0.0.1), where a local test provider can serve it without exposing
// tokens on the wire. Any other http host is rejected as insecure.
func validateOAuthURL(raw, field string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%s: invalid URL %q: %w", field, raw, err)
	}
	if u.Host == "" {
		return fmt.Errorf("%s: URL must have a host (got %q)", field, raw)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return nil
	case "http":
		if isLoopbackHost(u.Hostname()) {
			return nil
		}
		return fmt.Errorf("%s: insecure URL %q must use https (http is allowed only for loopback hosts)", field, raw)
	default:
		return fmt.Errorf("%s: must be https URL (got %q)", field, raw)
	}
}

// isLoopbackHost reports whether host names this machine: "localhost" or a
// loopback IP literal. No DNS lookup is made, so a remote name that merely
// resolves to a loopback address does not qualify.
func isLoopbackHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
