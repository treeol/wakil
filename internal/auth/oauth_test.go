package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/config"
)

func TestOAuth_PresetsAndResolve(t *testing.T) {
	// Keep Resolve hermetic: it consults the default token store for stored
	// metadata, so point that store at an empty temp file.
	t.Setenv("WAKIL_AUTH", filepath.Join(t.TempDir(), "auth.json"))

	preset, ok := Preset("google")
	if !ok {
		t.Fatal("Preset(google) returned ok=false")
	}
	if preset.AuthURL != "https://accounts.google.com/o/oauth2/v2/auth" {
		t.Errorf("Preset AuthURL = %q", preset.AuthURL)
	}
	if preset.TokenURL != "https://oauth2.googleapis.com/token" {
		t.Errorf("Preset TokenURL = %q", preset.TokenURL)
	}

	cfg := config.Config{
		OAuthProfiles: map[string]config.OAuthProfileConfig{
			"custom": {
				Provider:        "google",
				ClientID:        "client-123",
				ClientSecretEnv: "CUSTOM_SECRET_ENV",
				RedirectPort:    8089,
			},
		},
	}
	t.Setenv("CUSTOM_SECRET_ENV", "secret-value")

	res, profileName, err := Resolve(cfg, "ep1", config.EndpointConfig{OAuthProfile: "custom"})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if profileName != "custom" {
		t.Errorf("profileName = %q, want custom", profileName)
	}
	if res.ClientID != "client-123" {
		t.Errorf("ClientID = %q, want client-123", res.ClientID)
	}
	if res.ClientSecret != "secret-value" {
		t.Errorf("ClientSecret = %q, want secret-value", res.ClientSecret)
	}
	if res.RedirectPort != 8089 {
		t.Errorf("RedirectPort = %d, want 8089", res.RedirectPort)
	}
}

func TestOAuth_LoopbackExchange(t *testing.T) {
	fakeTokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if r.Form.Get("grant_type") != "authorization_code" {
			http.Error(w, "invalid grant_type", 400)
			return
		}
		if r.Form.Get("code") != "valid-auth-code" {
			http.Error(w, "invalid code", 400)
			return
		}
		if r.Form.Get("code_verifier") == "" {
			http.Error(w, "missing code_verifier", 400)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "granted-access-token",
			"token_type":    "Bearer",
			"refresh_token": "granted-refresh-token",
			"expires_in":    3600,
		})
	}))
	defer fakeTokenServer.Close()

	cfg := OAuthConfig{
		Provider: "test",
		ClientID: "test-client",
		TokenURL: fakeTokenServer.URL,
		AuthURL:  fakeTokenServer.URL + "/auth",
	}

	tok, err := cfg.Exchange(context.Background(), "valid-auth-code", "test-verifier", "http://127.0.0.1:8080/callback")
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if tok.AccessToken != "granted-access-token" {
		t.Errorf("AccessToken = %q, want granted-access-token", tok.AccessToken)
	}
	if tok.RefreshToken != "granted-refresh-token" {
		t.Errorf("RefreshToken = %q, want granted-refresh-token", tok.RefreshToken)
	}
}

func TestOAuth_ManualFlow(t *testing.T) {
	fakeTokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "manual-access-token",
			"token_type":    "Bearer",
			"refresh_token": "manual-refresh-token",
			"expires_in":    3600,
		})
	}))
	defer fakeTokenServer.Close()

	authDir := filepath.Join(t.TempDir(), "auth")
	storePath := filepath.Join(authDir, "auth.json")
	store := NewTokenStore(storePath)

	cfg := OAuthConfig{
		Provider:     "google",
		ClientID:     "client-id",
		AuthURL:      fakeTokenServer.URL + "/auth",
		TokenURL:     fakeTokenServer.URL + "/token",
		RedirectPort: 8765,
	}

	verifier := "verifier-1234567890123456789012345678901234567890"
	challenge := CodeChallengeS256(verifier)
	state := "state-1234567890123456789012345678901234567890"

	callbackURL := fmt.Sprintf("http://127.0.0.1:8765/callback?code=test-code&state=%s", state)
	stdin := strings.NewReader(callbackURL + "\n")

	tok, err := runManualFlow(context.Background(), cfg, store, "default", verifier, challenge, state, stdin, ioDiscard{}, ioDiscard{})
	if err != nil {
		t.Fatalf("runManualFlow: %v", err)
	}
	if tok.AccessToken != "manual-access-token" {
		t.Errorf("AccessToken = %q, want manual-access-token", tok.AccessToken)
	}

	saved, ok, err := store.Get("default")
	if err != nil || !ok {
		t.Fatalf("Get(default): ok=%v, err=%v", ok, err)
	}
	if saved.AccessToken != "manual-access-token" {
		t.Errorf("Saved AccessToken = %q", saved.AccessToken)
	}

	// Verify state mismatch rejects:
	badCallbackURL := "http://127.0.0.1:8765/callback?code=test-code&state=wrong-state\n"
	_, err = runManualFlow(context.Background(), cfg, store, "default", verifier, challenge, state, strings.NewReader(badCallbackURL), ioDiscard{}, ioDiscard{})
	if err == nil {
		t.Error("runManualFlow with wrong state: got nil err, want CSRF error")
	}

	// Verify bare code rejects:
	bareCodeInput := "test-code\n"
	_, err = runManualFlow(context.Background(), cfg, store, "default", verifier, challenge, state, strings.NewReader(bareCodeInput), ioDiscard{}, ioDiscard{})
	if err == nil {
		t.Error("runManualFlow with bare code: got nil err, want rejection")
	}
}

func TestOAuth_PersistingTokenSourceConcurrentRefresh(t *testing.T) {
	var refreshCount atomic.Int32
	fakeTokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshCount.Add(1)
		time.Sleep(20 * time.Millisecond) // simulate network delay
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "refreshed-token",
			"token_type":    "Bearer",
			"refresh_token": "rotated-refresh-token",
			"expires_in":    3600,
		})
	}))
	defer fakeTokenServer.Close()

	authDir := filepath.Join(t.TempDir(), "auth")
	storePath := filepath.Join(authDir, "auth.json")
	store := NewTokenStore(storePath)

	initialTok := Token{
		AccessToken:  "stale-access",
		RefreshToken: "initial-refresh",
		Expiry:       time.Now().Add(-10 * time.Minute), // expired!
		Provider:     "google",
		UpdatedAt:    time.Now().Add(-15 * time.Minute),
	}
	if err := store.Save("google", initialTok); err != nil {
		t.Fatalf("Save: %v", err)
	}

	cfg := OAuthConfig{
		Provider: "google",
		ClientID: "test-client",
		TokenURL: fakeTokenServer.URL,
	}

	o2Conf := cfg.OAuth2Config("http://127.0.0.1/callback")
	underlyingSource := o2Conf.TokenSource(context.Background(), initialTok.OAuth2Token())

	pts := NewPersistingTokenSource(store, "google", "google", nil, cfg, underlyingSource, initialTok)

	const callers = 15
	var wg sync.WaitGroup
	errCh := make(chan error, callers)

	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			headerName, headerVal, err := pts.Header(context.Background())
			if err != nil {
				errCh <- err
				return
			}
			if headerName != "Authorization" {
				errCh <- fmt.Errorf("headerName = %q", headerName)
				return
			}
			if headerVal != "Bearer refreshed-token" {
				errCh <- fmt.Errorf("headerVal = %q", headerVal)
				return
			}
		}()
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Errorf("concurrent Header(): %v", err)
	}

	if rc := refreshCount.Load(); rc != 1 {
		t.Errorf("refreshCount = %d, want exactly 1 HTTP refresh call", rc)
	}

	saved, ok, err := store.Get("google")
	if err != nil || !ok {
		t.Fatalf("store.Get(google): %v", err)
	}
	if saved.AccessToken != "refreshed-token" {
		t.Errorf("persisted AccessToken = %q, want refreshed-token", saved.AccessToken)
	}
	if saved.RefreshToken != "rotated-refresh-token" {
		t.Errorf("persisted RefreshToken = %q, want rotated-refresh-token", saved.RefreshToken)
	}
}

type ioDiscard struct{}

func (ioDiscard) Write(p []byte) (int, error) {
	return len(p), nil
}
