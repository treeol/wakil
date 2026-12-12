package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/treeol/wakil/internal/auth"
	"github.com/treeol/wakil/internal/config"
)

var (
	authStdin io.Reader = os.Stdin
)

func runAuth(w, errw io.Writer, argv []string, getenv func(string) string) int {
	if len(argv) == 0 {
		printAuthUsage(errw)
		return 2
	}

	switch argv[0] {
	case "login":
		return runAuthLogin(w, errw, argv[1:], getenv)
	case "status":
		return runAuthStatus(w, errw, argv[1:], getenv)
	case "logout":
		return runAuthLogout(w, errw, argv[1:], getenv)
	case "help", "-h", "--help":
		printAuthUsage(w)
		return 0
	default:
		fmt.Fprintf(errw, "unknown auth command: %q\n", argv[0])
		printAuthUsage(errw)
		return 2
	}
}

func printAuthUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: wakil auth <command> [options]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Commands:")
	fmt.Fprintln(w, "  login    Authenticate with an OAuth 2.0 provider")
	fmt.Fprintln(w, "  status   Show status of stored OAuth profiles (never prints tokens)")
	fmt.Fprintln(w, "  logout   Remove a stored OAuth profile")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Run 'wakil auth <command> --help' for details on a command.")
}

func runAuthLogin(w, errw io.Writer, argv []string, getenv func(string) string) int {
	fs := flag.NewFlagSet("auth login", flag.ContinueOnError)
	fs.SetOutput(errw)
	profile := fs.String("profile", "default", "OAuth profile name")
	provider := fs.String("provider", "", "OAuth provider preset (e.g. google)")
	clientID := fs.String("client-id", "", "OAuth client ID")
	clientSecretEnv := fs.String("client-secret-env", "", "Environment variable holding client secret")
	authURL := fs.String("auth-url", "", "OAuth authorization URL")
	tokenURL := fs.String("token-url", "", "OAuth token URL")
	scopesFlag := fs.String("scopes", "", "Comma-separated list of OAuth scopes")
	redirectPort := fs.Int("redirect-port", 0, "Loopback redirect port (0 = ephemeral)")
	noBrowser := fs.Bool("no-browser", false, "Manual authorization-code flow without browser launch")
	cfgPath := fs.String("config", config.DefaultConfigPath(), "Config file path")

	if err := fs.Parse(argv); err != nil {
		return 2
	}

	var cfg config.Config
	if raw, rerr := os.ReadFile(*cfgPath); rerr == nil {
		if jerr := json.Unmarshal(raw, &cfg); jerr != nil {
			fmt.Fprintf(errw, "login error: parse config %s: %v\n", *cfgPath, jerr)
			return 1
		}
	} else if !errors.Is(rerr, os.ErrNotExist) {
		fmt.Fprintf(errw, "login error: read config %s: %v\n", *cfgPath, rerr)
		return 1
	}

	if *redirectPort < 0 || *redirectPort > 65535 {
		fmt.Fprintf(errw, "login error: --redirect-port must be between 0 and 65535 (got %d)\n", *redirectPort)
		return 2
	}

	ep := config.EndpointConfig{OAuthProfile: *profile}
	authCfg, resolvedProfile, err := auth.Resolve(cfg, *profile, ep)
	// If resolve failed only because client_id is missing, let command flags supply it.
	if err != nil && *clientID == "" {
		fmt.Fprintf(errw, "login error: %v\n", err)
		return 1
	}

	if *provider != "" {
		authCfg.Provider = *provider
		if preset, ok := auth.Preset(*provider); ok {
			if authCfg.AuthURL == "" {
				authCfg.AuthURL = preset.AuthURL
			}
			if authCfg.TokenURL == "" {
				authCfg.TokenURL = preset.TokenURL
			}
			if len(authCfg.Scopes) == 0 {
				authCfg.Scopes = preset.Scopes
			}
		}
	}
	if *authURL != "" {
		authCfg.AuthURL = *authURL
	}
	if *tokenURL != "" {
		authCfg.TokenURL = *tokenURL
	}
	if *clientID != "" {
		authCfg.ClientID = *clientID
	}
	if *clientSecretEnv != "" {
		authCfg.ClientSecretEnv = *clientSecretEnv
		authCfg.ClientSecret = strings.TrimSpace(getenv(*clientSecretEnv))
	}
	if *scopesFlag != "" {
		var sc []string
		for _, s := range strings.Split(*scopesFlag, ",") {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				sc = append(sc, trimmed)
			}
		}
		if len(sc) > 0 {
			authCfg.Scopes = sc
		}
	}
	if *redirectPort > 0 {
		authCfg.RedirectPort = *redirectPort
	}

	if authCfg.ClientID == "" {
		fmt.Fprintf(errw, "login error: client ID is required (pass --client-id or configure oauth_profiles.%s.client_id)\n", resolvedProfile)
		return 2
	}

	store := auth.NewTokenStore(config.DefaultAuthPath())
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	tok, err := auth.LoopbackFlow(ctx, authCfg, store, resolvedProfile, *noBrowser, authStdin, w, errw)
	if err != nil {
		fmt.Fprintf(errw, "login failed: %v\n", err)
		return 1
	}

	fmt.Fprintf(w, "[ ok ] Successfully logged in profile %q (provider: %s, expires: %s)\n",
		resolvedProfile, tok.Provider, tok.Expiry.Local().Format(time.RFC3339))
	return 0
}

func runAuthStatus(w, errw io.Writer, argv []string, getenv func(string) string) int {
	fs := flag.NewFlagSet("auth status", flag.ContinueOnError)
	fs.SetOutput(errw)
	profile := fs.String("profile", "", "Inspect specific profile (empty = active endpoint profile or all)")
	cfgPath := fs.String("config", config.DefaultConfigPath(), "Config file path")

	if err := fs.Parse(argv); err != nil {
		return 2
	}

	authPath := config.DefaultAuthPath()
	store := auth.NewTokenStore(authPath)
	tokens, err := store.Load()
	if err != nil {
		var perr *auth.ErrInsecurePermissions
		if errors.As(err, &perr) {
			fmt.Fprintf(errw, "[FAIL] auth store permissions: %v\n", perr)
			return 1
		}
		fmt.Fprintf(errw, "[FAIL] load auth store: %v\n", err)
		return 1
	}

	fmt.Fprintf(w, "Auth store: %s\n\n", authPath)
	if len(tokens) == 0 {
		fmt.Fprintln(w, "No OAuth profiles stored.")
		return 0
	}

	targetProfile := *profile
	if targetProfile == "" {
		if cfg, lerr := config.LoadConfig([]string{"--config", *cfgPath}); lerr == nil {
			if cfg.Endpoint.AuthMode == config.AuthModeOAuth && cfg.Endpoint.OAuthProfile != "" {
				targetProfile = cfg.Endpoint.OAuthProfile
			}
		}
	}

	names := make([]string, 0, len(tokens))
	if targetProfile != "" {
		if _, ok := tokens[targetProfile]; ok {
			names = append(names, targetProfile)
		} else {
			fmt.Fprintf(errw, "Profile %q not found in %s\n", targetProfile, authPath)
			return 1
		}
	} else {
		for k := range tokens {
			names = append(names, k)
		}
		slices.Sort(names)
	}

	now := time.Now()
	for _, name := range names {
		tok := tokens[name]
		hasRefresh := tok.RefreshToken != ""
		refreshStr := "no"
		if hasRefresh {
			refreshStr = "yes"
		}

		var expiryStatus string
		if tok.Expiry.IsZero() {
			expiryStatus = "never"
		} else if now.Before(tok.Expiry) {
			remaining := tok.Expiry.Sub(now).Round(time.Minute)
			expiryStatus = fmt.Sprintf("valid (%s, expires in %s)", tok.Expiry.Local().Format(time.RFC3339), remaining)
		} else {
			if hasRefresh {
				expiryStatus = fmt.Sprintf("expired (%s, will refresh automatically on next request)", tok.Expiry.Local().Format(time.RFC3339))
			} else {
				expiryStatus = fmt.Sprintf("expired (%s, no refresh token — run 'wakil auth login --profile %s')", tok.Expiry.Local().Format(time.RFC3339), name)
			}
		}

		fmt.Fprintf(w, "Profile: %s\n", name)
		fmt.Fprintf(w, "  Provider:      %s\n", tok.Provider)
		fmt.Fprintf(w, "  Expiry:        %s\n", expiryStatus)
		fmt.Fprintf(w, "  Refresh token: %s\n", refreshStr)
		if len(tok.Scopes) > 0 {
			fmt.Fprintf(w, "  Scopes:        %s\n", strings.Join(tok.Scopes, ", "))
		}
		fmt.Fprintln(w)
	}

	return 0
}

func runAuthLogout(w, errw io.Writer, argv []string, getenv func(string) string) int {
	fs := flag.NewFlagSet("auth logout", flag.ContinueOnError)
	fs.SetOutput(errw)
	profile := fs.String("profile", "", "Profile to remove (required)")

	if err := fs.Parse(argv); err != nil {
		return 2
	}
	if *profile == "" {
		fmt.Fprintln(errw, "error: --profile <name> is required for auth logout")
		return 2
	}

	authPath := config.DefaultAuthPath()
	store := auth.NewTokenStore(authPath)
	deleted, err := store.Delete(*profile)
	if err != nil {
		fmt.Fprintf(errw, "logout error: %v\n", err)
		return 1
	}
	if !deleted {
		fmt.Fprintf(errw, "profile %q not found in %s\n", *profile, authPath)
		return 1
	}

	fmt.Fprintf(w, "[ ok ] Removed profile %q from %s\n", *profile, authPath)
	return 0
}
