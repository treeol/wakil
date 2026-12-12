package config

import (
	"strings"
	"testing"
)

// TestValidateOAuth_InsecureRemoteURL pins that validateOAuth rejects plain
// http OAuth URLs on remote hosts, while allowing https URLs and http URLs
// on loopback hosts (a local test provider).
func TestValidateOAuth_InsecureRemoteURL(t *testing.T) {
	tests := []struct {
		name    string
		profile OAuthProfileConfig
		// wantErr lists substrings the error must contain; empty means the
		// profile must validate.
		wantErr []string
	}{
		{
			name: "insecure http AuthURL rejected",
			profile: OAuthProfileConfig{
				AuthURL:  "http://insecure.example.com/auth",
				TokenURL: "https://secure.example.com/token",
			},
			wantErr: []string{"oauth_profiles.test.auth_url", "http://insecure.example.com/auth"},
		},
		{
			name: "insecure http TokenURL rejected",
			profile: OAuthProfileConfig{
				AuthURL:  "https://secure.example.com/auth",
				TokenURL: "http://insecure.example.com/token",
			},
			wantErr: []string{"oauth_profiles.test.token_url", "http://insecure.example.com/token"},
		},
		{
			name: "secure https URLs accepted",
			profile: OAuthProfileConfig{
				AuthURL:  "https://secure.example.com/auth",
				TokenURL: "https://secure.example.com/token",
			},
		},
		{
			name: "loopback http 127.0.0.1 URLs accepted",
			profile: OAuthProfileConfig{
				AuthURL:  "http://127.0.0.1/auth",
				TokenURL: "http://127.0.0.1/token",
			},
		},
		{
			name: "loopback http localhost URLs accepted",
			profile: OAuthProfileConfig{
				AuthURL:  "http://localhost/auth",
				TokenURL: "http://localhost/token",
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{OAuthProfiles: map[string]OAuthProfileConfig{
				"test": tc.profile,
			}}
			err := validateOAuth(cfg)
			if len(tc.wantErr) == 0 {
				if err != nil {
					t.Errorf("validateOAuth(AuthURL=%q TokenURL=%q) = %v, want nil",
						tc.profile.AuthURL, tc.profile.TokenURL, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("validateOAuth(AuthURL=%q TokenURL=%q) = nil, want error containing %q",
					tc.profile.AuthURL, tc.profile.TokenURL, tc.wantErr)
			}
			for _, sub := range tc.wantErr {
				if !strings.Contains(err.Error(), sub) {
					t.Errorf("validateOAuth() error = %q, want it to contain %q", err.Error(), sub)
				}
			}
		})
	}
}
