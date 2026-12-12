package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/auth"
)

func TestAuth_Status(t *testing.T) {
	authDir := filepath.Join(t.TempDir(), "auth")
	authPath := filepath.Join(authDir, "auth.json")
	t.Setenv("WAKIL_AUTH", authPath)

	store := auth.NewTokenStore(authPath)
	tok := auth.Token{
		AccessToken:  "secret_access_token_123",
		TokenType:    "Bearer",
		RefreshToken: "secret_refresh_token_456",
		Expiry:       time.Now().Add(2 * time.Hour),
		Provider:     "google",
		Scopes:       []string{"https://www.googleapis.com/auth/generative-language"},
		UpdatedAt:    time.Now(),
	}
	if err := store.Save("google", tok); err != nil {
		t.Fatalf("Save: %v", err)
	}

	var stdout, stderr bytes.Buffer
	code := runAuth(&stdout, &stderr, []string{"status"}, osGetenv)
	if code != 0 {
		t.Fatalf("runAuth status exited %d, stderr: %s", code, stderr.String())
	}

	out := stdout.String()
	if !strings.Contains(out, "Profile: google") {
		t.Errorf("stdout = %q, want Profile: google", out)
	}
	if !strings.Contains(out, "Refresh token: yes") {
		t.Errorf("stdout = %q, want Refresh token: yes", out)
	}
	if strings.Contains(out, "secret_access_token_123") {
		t.Errorf("stdout leaked access token: %s", out)
	}
	if strings.Contains(out, "secret_refresh_token_456") {
		t.Errorf("stdout leaked refresh token: %s", out)
	}
}

func TestAuth_Logout(t *testing.T) {
	authDir := filepath.Join(t.TempDir(), "auth")
	authPath := filepath.Join(authDir, "auth.json")
	t.Setenv("WAKIL_AUTH", authPath)

	store := auth.NewTokenStore(authPath)
	tok := auth.Token{
		AccessToken: "test-token",
		Expiry:      time.Now().Add(1 * time.Hour),
		Provider:    "google",
		UpdatedAt:   time.Now(),
	}
	if err := store.Save("test-prof", tok); err != nil {
		t.Fatalf("Save: %v", err)
	}

	var stdout, stderr bytes.Buffer
	// Missing --profile -> usage error code 2
	code := runAuth(&stdout, &stderr, []string{"logout"}, osGetenv)
	if code != 2 {
		t.Errorf("runAuth logout without profile returned %d, want 2", code)
	}

	// Valid logout -> code 0
	stdout.Reset()
	stderr.Reset()
	code = runAuth(&stdout, &stderr, []string{"logout", "--profile", "test-prof"}, osGetenv)
	if code != 0 {
		t.Fatalf("runAuth logout test-prof returned %d, stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Removed profile \"test-prof\"") {
		t.Errorf("stdout = %s", stdout.String())
	}

	// Non-existent profile -> code 1
	stdout.Reset()
	stderr.Reset()
	code = runAuth(&stdout, &stderr, []string{"logout", "--profile", "non-existent"}, osGetenv)
	if code != 1 {
		t.Errorf("runAuth logout non-existent returned %d, want 1", code)
	}
}

func TestAuth_LoginNoBrowser(t *testing.T) {
	fakeTokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "secret_login_access_token_789",
			"token_type":    "Bearer",
			"refresh_token": "secret_login_refresh_token_012",
			"expires_in":    3600,
		})
	}))
	defer fakeTokenServer.Close()

	authDir := filepath.Join(t.TempDir(), "auth")
	authPath := filepath.Join(authDir, "auth.json")
	t.Setenv("WAKIL_AUTH", authPath)

	// In manual flow, wakil prompts for callback URL
	state := "state-test"
	codeVal := "code-test"
	callbackURL := fmt.Sprintf("http://127.0.0.1:8765/callback?code=%s&state=%s\n", codeVal, state)

	oldStdin := authStdin
	authStdin = strings.NewReader(callbackURL)
	defer func() { authStdin = oldStdin }()

	var stdout, stderr bytes.Buffer
	args := []string{
		"login",
		"--no-browser",
		"--profile", "my-profile",
		"--provider", "google",
		"--client-id", "test-client-id",
		"--redirect-port", "8765",
	}

	// We intercept auth.Preset or override token URL in cfg
	// Here we can run with config flag pointing to custom config with TokenURL
	cfgFile := filepath.Join(authDir, "config.json")
	cfgContent := fmt.Sprintf(`{
		"oauth_profiles": {
			"my-profile": {
				"provider": "google",
				"client_id": "test-client-id",
				"token_url": "%s",
				"auth_url": "%s/auth",
				"redirect_port": 8765
			}
		}
	}`, fakeTokenServer.URL, fakeTokenServer.URL)
	if err := os.MkdirAll(authDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(cfgFile, []byte(cfgContent), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	args = append(args, "--config", cfgFile)

	// Since NewState generates a random state, runManualFlow expects the state generated in LoopbackFlow.
	// For testing login CLI end-to-end, let's verify invalid state rejection if state doesn't match:
	exitCode := runAuth(&stdout, &stderr, args, osGetenv)
	// Because stdin had hardcoded state-test while runManualFlow generated a fresh state,
	// it must reject with exit 1 and report state mismatch!
	if exitCode != 1 {
		t.Errorf("runAuth login with mismatched state returned %d, want 1", exitCode)
	}
	if !strings.Contains(stderr.String(), "CSRF state mismatch") {
		t.Errorf("stderr = %s, want CSRF state mismatch", stderr.String())
	}
	if strings.Contains(stdout.String(), "secret_login_access_token_789") || strings.Contains(stderr.String(), "secret_login_access_token_789") {
		t.Errorf("leaked secret token in output")
	}
}

func osGetenv(k string) string {
	return os.Getenv(k)
}
