package main

import (
	"slices"
	"strconv"
	"strings"

	"github.com/treeol/wakil/internal/config"
)

func addOAuthShowRows(add func(string, string, string), cfg config.Config, getenv func(string) string) {
	if cfg.Endpoint.AuthMode == config.AuthModeOAuth {
		add("endpoint.auth_mode", cfg.Endpoint.AuthMode, "file")
	}
	if cfg.Endpoint.OAuthProfile != "" {
		add("endpoint.oauth_profile", cfg.Endpoint.OAuthProfile, "file")
	}
	if len(cfg.OAuthProfiles) == 0 {
		return
	}
	var profNames []string
	for name := range cfg.OAuthProfiles {
		profNames = append(profNames, name)
	}
	slices.Sort(profNames)
	for _, name := range profNames {
		prof := cfg.OAuthProfiles[name]
		if prof.Provider != "" {
			add("oauth_profiles."+name+".provider", prof.Provider, "file")
		}
		if prof.ClientID != "" {
			add("oauth_profiles."+name+".client_id", prof.ClientID, "file")
		}
		if prof.ClientSecretEnv != "" {
			set := "not set in this environment"
			if strings.TrimSpace(getenv(prof.ClientSecretEnv)) != "" {
				set = "set"
			}
			add("oauth_profiles."+name+".client_secret_env", prof.ClientSecretEnv+" ("+set+")", "file")
		}
		if prof.AuthURL != "" {
			add("oauth_profiles."+name+".auth_url", prof.AuthURL, "file")
		}
		if prof.TokenURL != "" {
			add("oauth_profiles."+name+".token_url", prof.TokenURL, "file")
		}
		if len(prof.Scopes) > 0 {
			add("oauth_profiles."+name+".scopes", strings.Join(prof.Scopes, ", "), "file")
		}
		if prof.RedirectPort > 0 {
			add("oauth_profiles."+name+".redirect_port", strconv.Itoa(prof.RedirectPort), "file")
		}
	}
}
