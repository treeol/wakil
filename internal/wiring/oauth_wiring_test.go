package wiring

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/auth"
	"github.com/treeol/wakil/internal/config"
)

func TestBuildApp_OAuthWiring(t *testing.T) {
	srv := sseServer(t, []string{contentChunk("done")})
	defer srv.Close()

	dir := filepath.Join(t.TempDir(), "auth")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	authPath := filepath.Join(dir, "auth.json")
	t.Setenv("WAKIL_AUTH", authPath)

	store := auth.NewTokenStore(authPath)
	if err := store.Save("oauth-prof", auth.Token{
		AccessToken:  "valid-oauth-at",
		RefreshToken: "valid-oauth-rt",
		Expiry:       time.Now().Add(time.Hour),
		UpdatedAt:    time.Now(),
		Provider:     "google",
		ClientID:     "test-client-id",
		AuthURL:      "https://accounts.google.com/o/oauth2/v2/auth",
		TokenURL:     "https://oauth2.googleapis.com/token",
	}); err != nil {
		t.Fatal(err)
	}

	cfg := testManagerConfig(t, srv.URL)
	cfg.WorkDir = t.TempDir()
	cfg.HostWorkDir = cfg.WorkDir
	cfg.EndpointName = "oauth-ep"
	cfg.Endpoints = map[string]config.EndpointConfig{
		"oauth-ep": {
			Kind:         "openai",
			BaseURL:      srv.URL,
			Model:        "test-model",
			AuthMode:     config.AuthModeOAuth,
			OAuthProfile: "oauth-prof",
		},
	}
	cfg.Endpoint = cfg.Endpoints["oauth-ep"]
	cfg.OAuthProfiles = map[string]config.OAuthProfileConfig{
		"oauth-prof": {
			Provider: "google",
			ClientID: "test-client-id",
		},
	}

	app, res, err := BuildApp(cfg, fakeExec{}, BuildAppOpts{IsHeadless: true, NoMemory: true})
	if err != nil {
		t.Fatalf("BuildApp(oauth): %v", err)
	}
	defer func() {
		app.StopAllBackgroundProcs()
		CloseResources(app, res)
	}()

	if app.Client.AuthSource == nil {
		t.Fatal("Client.AuthSource = nil, want non-nil for auth_mode=oauth")
	}
	if app.Client.AuthHeader != "" {
		t.Fatalf("Client.AuthHeader = %q, want empty for auth_mode=oauth", app.Client.AuthHeader)
	}
}

func TestBuildApp_OAuthMissingLoginFails(t *testing.T) {
	srv := sseServer(t, []string{contentChunk("done")})
	defer srv.Close()

	t.Setenv("WAKIL_AUTH", filepath.Join(t.TempDir(), "missing-auth.json"))

	cfg := testManagerConfig(t, srv.URL)
	cfg.WorkDir = t.TempDir()
	cfg.HostWorkDir = cfg.WorkDir
	cfg.EndpointName = "oauth-ep"
	cfg.Endpoints = map[string]config.EndpointConfig{
		"oauth-ep": {
			Kind:         "openai",
			BaseURL:      srv.URL,
			Model:        "test-model",
			AuthMode:     config.AuthModeOAuth,
			OAuthProfile: "missing-prof",
		},
	}
	cfg.Endpoint = cfg.Endpoints["oauth-ep"]
	cfg.OAuthProfiles = map[string]config.OAuthProfileConfig{
		"missing-prof": {
			Provider: "google",
			ClientID: "test-client-id",
		},
	}

	_, _, err := BuildApp(cfg, fakeExec{}, BuildAppOpts{IsHeadless: true, NoMemory: true})
	if err == nil || !strings.Contains(err.Error(), "oauth initialization") {
		t.Fatalf("BuildApp(missing oauth token) err = %v, want oauth initialization error", err)
	}
}

func TestBuildApp_APIKeyModeLeavesAuthSourceNil(t *testing.T) {
	srv := sseServer(t, []string{contentChunk("done")})
	defer srv.Close()

	cfg := testManagerConfig(t, srv.URL)
	cfg.WorkDir = t.TempDir()
	cfg.HostWorkDir = cfg.WorkDir

	app, res, err := BuildApp(cfg, fakeExec{}, BuildAppOpts{IsHeadless: true, NoMemory: true})
	if err != nil {
		t.Fatalf("BuildApp(api_key): %v", err)
	}
	defer func() {
		app.StopAllBackgroundProcs()
		CloseResources(app, res)
	}()

	if app.Client.AuthSource != nil {
		t.Fatal("Client.AuthSource != nil, want nil for api_key endpoint")
	}
}
