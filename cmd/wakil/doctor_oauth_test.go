package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/auth"
	"github.com/treeol/wakil/internal/config"
)

func TestDoctorOAuth(t *testing.T) {
	tempDir := t.TempDir()
	authDir := filepath.Join(tempDir, "auth")
	if err := os.MkdirAll(authDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	authPath := filepath.Join(authDir, "auth.json")

	oauthCfg := config.Config{
		Endpoint: config.EndpointConfig{
			AuthMode:     config.AuthModeOAuth,
			OAuthProfile: "google",
		},
		EndpointName: "google-ep",
	}

	t.Run("missing auth.json", func(t *testing.T) {
		var buf bytes.Buffer
		ok := checkDoctorOAuth(&buf, oauthCfg, authPath)
		if ok {
			t.Error("checkDoctorOAuth returned true, want false")
		}
		if !strings.Contains(buf.String(), "[FAIL]") || !strings.Contains(buf.String(), "not found") {
			t.Errorf("output = %q, want [FAIL] not found", buf.String())
		}
	})

	t.Run("missing profile", func(t *testing.T) {
		store := auth.NewTokenStore(authPath)
		_ = store.Save("other-profile", auth.Token{AccessToken: "tok", Expiry: time.Now().Add(time.Hour), UpdatedAt: time.Now()})

		var buf bytes.Buffer
		ok := checkDoctorOAuth(&buf, oauthCfg, authPath)
		if ok {
			t.Error("checkDoctorOAuth returned true, want false")
		}
		if !strings.Contains(buf.String(), "[FAIL]") || !strings.Contains(buf.String(), "not found") {
			t.Errorf("output = %q, want [FAIL] profile not found", buf.String())
		}
	})

	t.Run("valid profile", func(t *testing.T) {
		store := auth.NewTokenStore(authPath)
		_ = store.Save("google", auth.Token{
			AccessToken:  "valid-tok",
			RefreshToken: "refresh-tok",
			Expiry:       time.Now().Add(time.Hour),
			Provider:     "google",
			UpdatedAt:    time.Now(),
		})

		var buf bytes.Buffer
		ok := checkDoctorOAuth(&buf, oauthCfg, authPath)
		if !ok {
			t.Errorf("checkDoctorOAuth returned false, want true: %s", buf.String())
		}
		if !strings.Contains(buf.String(), "[ ok ]") || !strings.Contains(buf.String(), "valid") {
			t.Errorf("output = %q, want [ ok ] valid", buf.String())
		}
	})

	t.Run("expired with refresh token", func(t *testing.T) {
		store := auth.NewTokenStore(authPath)
		_ = store.Save("google", auth.Token{
			AccessToken:  "expired-tok",
			RefreshToken: "refresh-tok",
			Expiry:       time.Now().Add(-10 * time.Minute),
			Provider:     "google",
			UpdatedAt:    time.Now(),
		})

		var buf bytes.Buffer
		ok := checkDoctorOAuth(&buf, oauthCfg, authPath)
		if !ok {
			t.Errorf("checkDoctorOAuth returned false, want true for refreshable token: %s", buf.String())
		}
		if !strings.Contains(buf.String(), "[info]") || !strings.Contains(buf.String(), "will refresh") {
			t.Errorf("output = %q, want [info] will refresh", buf.String())
		}
	})

	t.Run("expired without refresh token", func(t *testing.T) {
		store := auth.NewTokenStore(authPath)
		_ = store.Save("google", auth.Token{
			AccessToken: "expired-tok",
			Expiry:      time.Now().Add(-10 * time.Minute),
			Provider:    "google",
			UpdatedAt:   time.Now(),
		})

		var buf bytes.Buffer
		ok := checkDoctorOAuth(&buf, oauthCfg, authPath)
		if ok {
			t.Error("checkDoctorOAuth returned true, want false for expired token without refresh")
		}
		if !strings.Contains(buf.String(), "[FAIL]") || !strings.Contains(buf.String(), "no refresh token") {
			t.Errorf("output = %q, want [FAIL] no refresh token", buf.String())
		}
	})

	t.Run("insecure permissions", func(t *testing.T) {
		_ = os.Chmod(authPath, 0o644)
		var buf bytes.Buffer
		ok := checkDoctorOAuth(&buf, oauthCfg, authPath)
		if ok {
			t.Error("checkDoctorOAuth returned true, want false for 0644 mode")
		}
		if !strings.Contains(buf.String(), "[FAIL]") || !strings.Contains(buf.String(), "chmod 600") {
			t.Errorf("output = %q, want [FAIL] chmod 600", buf.String())
		}
	})
}
