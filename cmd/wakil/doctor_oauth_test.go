package main

import (
	"bytes"
	"context"
	"net"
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

func TestDoctorHisnGitSign(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), "agent.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("net.Listen unix: %v", err)
	}
	defer ln.Close()

	emptyGetenv := func(string) string { return "" }
	liveGetenv := func(string) string { return sockPath }

	// Hermetic HOME for the ~/ cases: a temp dir holding one public key, so
	// no case ever stats the real ~/.ssh.
	homeDir := t.TempDir()
	sshDir := filepath.Join(homeDir, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "id_test.pub"), []byte("ssh-ed25519 AAAA test\n"), 0o600); err != nil {
		t.Fatalf("WriteFile .pub: %v", err)
	}
	homeGetenv := func(key string) string {
		if key == "HOME" {
			return homeDir
		}
		return ""
	}

	tests := []struct {
		name         string
		cfg          config.HisnConfig
		getenv       func(string) string
		want         bool
		wantContains string
	}{
		{
			name:         "false mode disabled",
			cfg:          config.HisnConfig{GitSign: "false"},
			getenv:       emptyGetenv,
			want:         true,
			wantContains: "disabled",
		},
		{
			name:         "auto mode without socket dormant",
			cfg:          config.HisnConfig{GitSign: "auto"},
			getenv:       emptyGetenv,
			want:         true,
			wantContains: "dormant",
		},
		{
			name:         "auto mode with live socket",
			cfg:          config.HisnConfig{GitSign: "auto"},
			getenv:       liveGetenv,
			want:         true,
			wantContains: "[ ok ]",
		},
		{
			name:         "true mode without socket fails",
			cfg:          config.HisnConfig{GitSign: "true"},
			getenv:       emptyGetenv,
			want:         false,
			wantContains: "[FAIL]",
		},
		{
			name: "true mode with live socket and missing public key fails",
			cfg: config.HisnConfig{
				GitSign:        "true",
				SSHAgentSocket: sockPath,
				SSHKey:         filepath.Join(t.TempDir(), "id_test"),
			},
			getenv:       emptyGetenv,
			want:         false,
			wantContains: "[FAIL]",
		},
		{
			name:         "bogus mode fails",
			cfg:          config.HisnConfig{GitSign: "bogus"},
			getenv:       emptyGetenv,
			want:         false,
			wantContains: "[FAIL]",
		},
		{
			name: "auto mode with ~/ missing .pub is dormant",
			cfg: config.HisnConfig{
				GitSign:        "auto",
				SSHAgentSocket: sockPath,
				SSHKey:         "~/.ssh/id_missing",
			},
			getenv:       homeGetenv,
			want:         true,
			wantContains: "dormant",
		},
		{
			name: "true mode with ~/ existing .pub succeeds",
			cfg: config.HisnConfig{
				GitSign:        "true",
				SSHAgentSocket: sockPath,
				SSHKey:         "~/.ssh/id_test",
			},
			getenv:       homeGetenv,
			want:         true,
			wantContains: "[ ok ]",
		},
		{
			name: "true mode with ~/ missing .pub fails",
			cfg: config.HisnConfig{
				GitSign:        "true",
				SSHAgentSocket: sockPath,
				SSHKey:         "~/.ssh/id_missing",
			},
			getenv:       homeGetenv,
			want:         false,
			wantContains: "[FAIL]",
		},
		{
			name: "auto mode with PRIVATE KEY marker is dormant",
			cfg: config.HisnConfig{
				GitSign:        "auto",
				SSHAgentSocket: sockPath,
				SSHKey:         "-----BEGIN OPENSSH PRIVATE KEY-----\nAAAA\n-----END OPENSSH PRIVATE KEY-----",
			},
			getenv:       emptyGetenv,
			want:         true,
			wantContains: "dormant",
		},
		{
			name: "true mode with PRIVATE KEY marker fails",
			cfg: config.HisnConfig{
				GitSign:        "true",
				SSHAgentSocket: sockPath,
				SSHKey:         "-----BEGIN OPENSSH PRIVATE KEY-----\nAAAA\n-----END OPENSSH PRIVATE KEY-----",
			},
			getenv:       emptyGetenv,
			want:         false,
			wantContains: "[FAIL]",
		},
		{
			name: "auto mode with SHA256 fingerprint and live socket succeeds",
			cfg: config.HisnConfig{
				GitSign:        "auto",
				SSHAgentSocket: sockPath,
				SSHKey:         "SHA256:1a2b3c4d5e6f",
			},
			getenv:       emptyGetenv,
			want:         true,
			wantContains: "[ ok ]",
		},
		{
			name: "true mode with key:: inline spec and live socket succeeds",
			cfg: config.HisnConfig{
				GitSign:        "true",
				SSHAgentSocket: sockPath,
				SSHKey:         "key::ssh-ed25519 AAAA test",
			},
			getenv:       emptyGetenv,
			want:         true,
			wantContains: "[ ok ]",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			got := checkDoctorHisnGitSign(&buf, tc.cfg, tc.getenv)
			if got != tc.want {
				t.Errorf("checkDoctorHisnGitSign(cfg=%+v) = %v, want %v; output = %q", tc.cfg, got, tc.want, buf.String())
			}
			if !strings.Contains(buf.String(), tc.wantContains) {
				t.Errorf("output = %q, want containing %q", buf.String(), tc.wantContains)
			}
		})
	}
}

func TestRunDoctorExplicitDockerIgnoresHisnGitSign(t *testing.T) {
	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "docker"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("WriteFile docker stub: %v", err)
	}
	t.Setenv("PATH", binDir)
	for _, k := range []string{"WAKIL_SANDBOX_BACKEND", "WAKIL_EXEC_MODE", "ILM_EXEC_MODE"} {
		t.Setenv(k, "")
	}
	t.Setenv("SSH_AUTH_SOCK", "")

	cfgFile := filepath.Join(t.TempDir(), "c.json")
	cfgBody := []byte(`{"base_url":"http://x:1","sandbox":{"backend":"docker","hisn":{"git_sign":"true"}}}`)
	if err := os.WriteFile(cfgFile, cfgBody, 0o600); err != nil {
		t.Fatalf("WriteFile config: %v", err)
	}

	var buf bytes.Buffer
	run := func(context.Context, string, ...string) (string, error) { return "id", nil }
	if rc := runDoctor(&buf, []string{"--config", cfgFile}, run); rc != 0 {
		t.Fatalf("explicit docker backend must ignore hisn git_sign, rc=%d:\n%s", rc, buf.String())
	}
	if strings.Contains(buf.String(), "hisn git signing") {
		t.Errorf("explicit docker backend must not run the hisn git-sign check:\n%s", buf.String())
	}
}

func TestDoctorGoogleRoles(t *testing.T) {
	t.Run("configured roles in deterministic order", func(t *testing.T) {
		cfg := config.Config{
			Roles: config.RolesConfig{
				Search:     &config.GoogleToolRoleConfig{Model: "search-model"},
				Maps:       &config.GoogleToolRoleConfig{Model: "maps-model"},
				URLContext: &config.GoogleToolRoleConfig{Model: "url-model"},
			},
		}

		var buf bytes.Buffer
		checkDoctorGoogleRoles(&buf, cfg)

		want := "[info] google grounding role search: search-model\n" +
			"[info] google grounding role maps: maps-model\n" +
			"[info] google grounding role url_context: url-model\n"
		if buf.String() != want {
			t.Errorf("checkDoctorGoogleRoles output = %q, want %q", buf.String(), want)
		}
	})

	t.Run("unset config prints nothing", func(t *testing.T) {
		var buf bytes.Buffer
		checkDoctorGoogleRoles(&buf, config.Config{})
		if buf.Len() != 0 {
			t.Errorf("checkDoctorGoogleRoles output = %q, want empty", buf.String())
		}
	})
}
