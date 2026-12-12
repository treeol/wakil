package auth

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/scrub"
	"golang.org/x/oauth2"
)

var oauthScrubber = scrub.New(scrub.LevelAggressive)

// ValidateOAuthURL validates that raw, if set, uses https://, or http://
// only for loopback hosts.
func ValidateOAuthURL(field, raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid %s: %w", field, err)
	}
	if u.Scheme == "https" {
		return nil
	}
	if u.Scheme == "http" {
		switch u.Hostname() {
		case "127.0.0.1", "localhost", "::1":
			return nil
		}
	}
	return fmt.Errorf("%s must use https:// (http:// is allowed only for loopback)", field)
}

func scrubOAuthError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return errors.New(oauthScrubber.Scrub(err.Error()))
}

// OAuthConfig is the runtime configuration for an OAuth 2.0 client.
type OAuthConfig struct {
	Provider        string
	ClientID        string
	ClientSecret    string
	ClientSecretEnv string
	AuthURL         string
	TokenURL        string
	Scopes          []string
	RedirectPort    int
}

// Preset returns the built-in OAuthConfig preset for name if recognized.
func Preset(name string) (OAuthConfig, bool) {
	switch name {
	case "google":
		return OAuthConfig{
			Provider:     "google",
			AuthURL:      "https://accounts.google.com/o/oauth2/v2/auth",
			TokenURL:     "https://oauth2.googleapis.com/token",
			Scopes:       []string{"https://www.googleapis.com/auth/generative-language"},
			RedirectPort: 0,
		}, true
	default:
		return OAuthConfig{}, false
	}
}

// Resolve resolves the effective OAuthConfig for the specified endpoint.
// Profile name precedence: ep.OAuthProfile -> epName -> "default".
// Field precedence: cfg.OAuthProfiles[profile] -> stored token metadata (if any) -> preset defaults.
func Resolve(cfg config.Config, epName string, ep config.EndpointConfig) (OAuthConfig, string, error) {
	profileName := ep.OAuthProfile
	if profileName == "" {
		profileName = epName
	}
	if profileName == "" {
		profileName = "default"
	}

	res := OAuthConfig{}
	profCfg, hasProf := cfg.OAuthProfiles[profileName]
	provider := profCfg.Provider
	if provider == "" && profCfg.AuthURL == "" && profCfg.TokenURL == "" {
		provider = "google"
	}

	if preset, ok := Preset(provider); ok {
		res = preset
	}

	// Adopt stored token metadata if present (supports flags-only login without config.json entry).
	authPath := config.DefaultAuthPath()
	store := NewTokenStore(authPath)
	if tok, ok, err := store.Get(profileName); err == nil && ok {
		if tok.Provider != "" {
			res.Provider = tok.Provider
		}
		if tok.ClientID != "" {
			res.ClientID = tok.ClientID
		}
		if tok.ClientSecretEnv != "" {
			res.ClientSecretEnv = tok.ClientSecretEnv
		}
		if tok.AuthURL != "" {
			res.AuthURL = tok.AuthURL
		}
		if tok.TokenURL != "" {
			res.TokenURL = tok.TokenURL
		}
		if len(tok.Scopes) > 0 {
			res.Scopes = tok.Scopes
		}
	}

	if hasProf {
		if profCfg.Provider != "" {
			res.Provider = profCfg.Provider
		}
		if profCfg.ClientID != "" {
			res.ClientID = profCfg.ClientID
		}
		if profCfg.ClientSecretEnv != "" {
			res.ClientSecretEnv = profCfg.ClientSecretEnv
		}
		if profCfg.AuthURL != "" {
			res.AuthURL = profCfg.AuthURL
		}
		if profCfg.TokenURL != "" {
			res.TokenURL = profCfg.TokenURL
		}
		if len(profCfg.Scopes) > 0 {
			res.Scopes = profCfg.Scopes
		}
		if profCfg.RedirectPort > 0 {
			res.RedirectPort = profCfg.RedirectPort
		}
	}

	if res.ClientSecretEnv != "" {
		res.ClientSecret = strings.TrimSpace(os.Getenv(res.ClientSecretEnv))
	}

	if res.ClientID == "" {
		return res, profileName, fmt.Errorf("oauth profile %q: client_id is required (configure oauth_profiles.%s.client_id or run wakil auth login --client-id ...)", profileName, profileName)
	}

	if err := ValidateOAuthURL("auth_url", res.AuthURL); err != nil {
		return res, profileName, err
	}
	if err := ValidateOAuthURL("token_url", res.TokenURL); err != nil {
		return res, profileName, err
	}

	return res, profileName, nil
}

// OAuth2Config creates an *oauth2.Config for this OAuthConfig and redirect URI.
func (c OAuthConfig) OAuth2Config(redirectURI string) *oauth2.Config {
	return &oauth2.Config{
		ClientID:     c.ClientID,
		ClientSecret: c.ClientSecret,
		Endpoint: oauth2.Endpoint{
			AuthURL:  c.AuthURL,
			TokenURL: c.TokenURL,
		},
		RedirectURL: redirectURI,
		Scopes:      c.Scopes,
	}
}

// AuthCodeURL constructs the authorization URL with PKCE S256 challenge.
func (c OAuthConfig) AuthCodeURL(verifierChallenge, state, redirectURI string) string {
	conf := c.OAuth2Config(redirectURI)
	opts := []oauth2.AuthCodeOption{
		oauth2.SetAuthURLParam("code_challenge", verifierChallenge),
		oauth2.SetAuthURLParam("code_challenge_method", "S256"),
	}
	if c.Provider == "google" || strings.Contains(c.AuthURL, "google") {
		opts = append(opts,
			oauth2.SetAuthURLParam("access_type", "offline"),
			oauth2.SetAuthURLParam("prompt", "consent"),
		)
	}
	return conf.AuthCodeURL(state, opts...)
}

// Exchange exchanges an authorization code for an OAuth 2.0 token using the PKCE verifier.
func (c OAuthConfig) Exchange(ctx context.Context, code, verifier, redirectURI string) (*oauth2.Token, error) {
	if err := ValidateOAuthURL("token_url", c.TokenURL); err != nil {
		return nil, err
	}
	conf := c.OAuth2Config(redirectURI)
	opts := []oauth2.AuthCodeOption{
		oauth2.SetAuthURLParam("code_verifier", verifier),
	}
	tok, err := conf.Exchange(ctx, code, opts...)
	if err != nil {
		return nil, scrubOAuthError(err)
	}
	return tok, nil
}
