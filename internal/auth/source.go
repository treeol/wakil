package auth

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/treeol/wakil/internal/config"
	"golang.org/x/oauth2"
)

// PersistingTokenSource wraps an oauth2.TokenSource and automatically persists
// any refreshed token to TokenStore before returning it to callers.
// Concurrent calls within the process serialize on mu, and cross-process
// refreshes synchronize via store's file lock.
type PersistingTokenSource struct {
	mu       sync.Mutex
	source   oauth2.TokenSource
	store    *TokenStore
	profile  string
	provider string
	scopes   []string
	cfg      OAuthConfig
	last     Token
}

// NewPersistingTokenSource constructs a PersistingTokenSource.
func NewPersistingTokenSource(store *TokenStore, profile, provider string, scopes []string, cfg OAuthConfig, src oauth2.TokenSource, initial Token) *PersistingTokenSource {
	return &PersistingTokenSource{
		store:    store,
		profile:  profile,
		provider: provider,
		scopes:   scopes,
		cfg:      cfg,
		source:   src,
		last:     initial,
	}
}

// Token returns a valid OAuth 2.0 token, refreshing and persisting it if needed.
func (s *PersistingTokenSource) Token() (*oauth2.Token, error) {
	return s.TokenContext(context.Background())
}

// TokenContext returns a valid OAuth 2.0 token respecting ctx cancellation.
func (s *PersistingTokenSource) TokenContext(ctx context.Context) (*oauth2.Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// In-memory fast path: if current token is valid, avoid disk lock and read.
	if s.last.AccessToken != "" && (s.last.Expiry.IsZero() || s.last.Expiry.After(time.Now().Add(10*time.Second))) {
		return s.last.OAuth2Token(), nil
	}

	// Acquire cross-process file lock before checking or refreshing.
	unlock, lockErr := s.store.lockFile(ctx)
	if lockErr != nil {
		return nil, fmt.Errorf("acquire token store lock: %w", lockErr)
	}
	defer unlock()

	// Check if another process refreshed the token on disk while we waited.
	tokens, loadErr := s.store.loadRaw()
	if loadErr == nil {
		if diskTok, ok := tokens[s.profile]; ok && diskTok.UpdatedAt.After(s.last.UpdatedAt) {
			if diskTok.AccessToken != "" && (diskTok.Expiry.IsZero() || diskTok.Expiry.After(time.Now().Add(10*time.Second))) {
				s.last = diskTok
				return diskTok.OAuth2Token(), nil
			} else if diskTok.RefreshToken != "" {
				s.last = diskTok
			}
		}
	}

	var (
		newTok *oauth2.Token
		err    error
	)
	if s.source != nil {
		newTok, err = s.source.Token()
	} else {
		refreshClient := &http.Client{Timeout: 15 * time.Second}
		refreshCtx := context.WithValue(ctx, oauth2.HTTPClient, refreshClient)
		o2Conf := s.cfg.OAuth2Config("http://127.0.0.1/callback")
		newTok, err = o2Conf.TokenSource(refreshCtx, s.last.OAuth2Token()).Token()
	}
	if err != nil {
		return nil, fmt.Errorf("refresh oauth token: %w", scrubOAuthError(err))
	}

	// Persist the refreshed token if it changed.
	if newTok.AccessToken != s.last.AccessToken || !newTok.Expiry.Equal(s.last.Expiry) || (newTok.RefreshToken != "" && newTok.RefreshToken != s.last.RefreshToken) {
		updated := TokenFromOAuth2(newTok, s.last, s.provider, s.cfg.ClientID, s.cfg.ClientSecretEnv, s.cfg.AuthURL, s.cfg.TokenURL, s.scopes, time.Now())
		if err := s.store.saveLocked(s.profile, updated); err != nil {
			return nil, fmt.Errorf("persist refreshed token: %w", err)
		}
		s.last = updated
	}

	return newTok, nil
}

// Header returns ("Authorization", "Bearer <access_token>", nil) per request,
// refreshing and persisting the token when expired.
func (s *PersistingTokenSource) Header(ctx context.Context) (string, string, error) {
	tok, err := s.TokenContext(ctx)
	if err != nil {
		return "", "", fmt.Errorf("resolve oauth token for profile %q: %w (run \"wakil auth login --profile %s\")", s.profile, err, s.profile)
	}
	if tok == nil || tok.AccessToken == "" {
		return "", "", fmt.Errorf("oauth token for profile %q has empty access token (run \"wakil auth login --profile %s\")", s.profile, s.profile)
	}
	return "Authorization", "Bearer " + tok.AccessToken, nil
}

// NewTokenSourceForEndpoint builds a PersistingTokenSource for the active endpoint.
func NewTokenSourceForEndpoint(cfg config.Config, epName string, ep config.EndpointConfig) (*PersistingTokenSource, error) {
	authCfg, profileName, err := Resolve(cfg, epName, ep)
	if err != nil {
		return nil, err
	}

	store := NewTokenStore(config.DefaultAuthPath())
	tok, ok, err := store.Get(profileName)
	if err != nil {
		return nil, fmt.Errorf("load oauth tokens: %w", err)
	}
	if !ok || tok.AccessToken == "" {
		return nil, fmt.Errorf("no oauth token found for profile %q: run \"wakil auth login --profile %s\"", profileName, profileName)
	}

	// If token is expired and there is no refresh token, fail closed immediately.
	if !tok.Expiry.IsZero() && time.Now().After(tok.Expiry) && tok.RefreshToken == "" {
		return nil, fmt.Errorf("oauth token for profile %q is expired and has no refresh token: run \"wakil auth login --profile %s\"", profileName, profileName)
	}

	return NewPersistingTokenSource(store, profileName, authCfg.Provider, authCfg.Scopes, authCfg, nil, tok), nil
}
