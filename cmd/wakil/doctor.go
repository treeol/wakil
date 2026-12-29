package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/treeol/wakil/internal/auth"
	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/sandbox/hisn"
)

// cmdRunner runs a container-runtime CLI command and returns its combined
// output. Injected so tests don't need a real container runtime.
type cmdRunner func(ctx context.Context, name string, args ...string) (string, error)

func execRunner(ctx context.Context, name string, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// runDoctor implements `wakil doctor`. It only talks to the local container
// runtime (CLI → local daemon socket); no other network access. Returns the
// process exit code: 1 when no usable container runtime is found or a required
// component fails, else 0.
func runDoctor(w io.Writer, argv []string, run cmdRunner) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(w)
	cfgPath := fs.String("config", config.DefaultConfigPath(), "config file path")
	if err := fs.Parse(argv); err != nil {
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()

	// 0. Config file: load once up front to determine the effective sandbox backend.
	image := config.DefaultSandboxImage()
	var activeCfg config.Config
	hasCfg := false
	if _, err := os.Stat(*cfgPath); err != nil {
		fmt.Fprintf(w, "[info] config: %s not found (built-in defaults; created on first run)\n", *cfgPath)
		if cfg, lerr := config.LoadConfig([]string{"--config", *cfgPath}); lerr == nil {
			activeCfg = cfg
			image = cfg.Image
		} else {
			activeCfg.Sandbox.BackendDefaulted = true
		}
	} else if cfg, err := config.LoadConfig([]string{"--config", *cfgPath}); err != nil {
		fmt.Fprintf(w, "[warn] config: %s failed to load: %v\n", *cfgPath, err)
		activeCfg.Sandbox.BackendDefaulted = true
	} else {
		fmt.Fprintf(w, "[ ok ] config: %s loaded\n", *cfgPath)
		image = cfg.Image
		activeCfg = cfg
		hasCfg = true
	}

	// 1. Effective sandbox backend and runtime prerequisites.
	// - Defaulted: hisn when usable, else docker.
	// - Explicit hisn: requires usable hisn (Docker not required; Docker cannot mask broken hisn).
	// - Explicit docker: requires usable container runtime (docker/podman).
	// - Explicit direct: neither hisn nor container runtime required.
	var effectiveBackend string
	hisnUsable := false
	backendOK := true

	switch {
	case activeCfg.Sandbox.BackendDefaulted:
		ctxH, cancelH := context.WithTimeout(ctx, 30*time.Second)
		hv, hwhy := hisn.Probe(ctxH, "", config.MinHisnDefaultVersion)
		cancelH()
		hisnUsable = hwhy == ""
		if hisnUsable {
			fmt.Fprintf(w, "[ ok ] hisn %s: `hisn check` passes — the default sandbox backend (set sandbox.backend: docker to opt out)\n", hv)
			effectiveBackend = config.SandboxBackendHisn
		} else {
			fmt.Fprintf(w, "[info] hisn is not the default sandbox backend: %s\n", hwhy)
			effectiveBackend = config.SandboxBackendDocker
		}
	case activeCfg.Sandbox.Backend == config.SandboxBackendHisn:
		effectiveBackend = config.SandboxBackendHisn
		ctxH, cancelH := context.WithTimeout(ctx, 30*time.Second)
		hv, hwhy := hisn.Probe(ctxH, "", config.MinHisnDefaultVersion)
		cancelH()
		hisnUsable = hwhy == ""
		if hisnUsable {
			fmt.Fprintf(w, "[ ok ] hisn %s: `hisn check` passes (configured sandbox.backend: hisn)\n", hv)
		} else {
			fmt.Fprintf(w, "[FAIL] hisn configured as sandbox.backend, but not usable: %s\n", hwhy)
			backendOK = false
		}
	case activeCfg.Sandbox.Backend == config.SandboxBackendDirect:
		effectiveBackend = config.SandboxBackendDirect
		fmt.Fprintln(w, "[info] sandbox backend: direct (no sandbox runtime required; hisn and container runtime probes skipped)")
	default:
		effectiveBackend = config.SandboxBackendDocker
	}

	// 2. Container runtime: docker or podman, binary + reachable daemon.
	runtime := ""
	if effectiveBackend != config.SandboxBackendDirect {
		for _, bin := range []string{"docker", "podman"} {
			path, err := exec.LookPath(bin)
			if err != nil {
				continue
			}
			if _, err := run(ctx, bin, "info", "--format", "{{.ID}}"); err != nil {
				fmt.Fprintf(w, "[warn] %s found at %s but daemon not reachable: %v\n", bin, path, err)
				continue
			}
			fmt.Fprintf(w, "[ ok ] container runtime: %s (%s), daemon reachable\n", bin, path)
			runtime = bin
			break
		}
		if runtime == "" {
			if effectiveBackend == config.SandboxBackendHisn {
				fmt.Fprintln(w, "[warn] no usable container runtime — not needed while hisn is the sandbox (docker is only used with sandbox.backend: docker)")
			} else {
				fmt.Fprintln(w, "[FAIL] no usable container runtime (install docker or podman and start its daemon, or run wakil with --sandbox hisn|direct)")
				backendOK = false
			}
		}
	}

	gitSignOK := true
	if effectiveBackend == config.SandboxBackendHisn && hisnUsable {
		gitSignOK = checkDoctorHisnGitSign(w, activeCfg.Sandbox.Hisn, os.Getenv)
	}
	if hasCfg {
		checkDoctorGoogleRoles(w, activeCfg)
	}

	// Non-destructive OAuth check when the active endpoint selects auth_mode: "oauth".
	oauthOK := true
	if hasCfg && activeCfg.Endpoint.AuthMode == config.AuthModeOAuth {
		oauthOK = checkDoctorOAuth(w, activeCfg, config.DefaultAuthPath())
	}

	// 3. Sandbox image present locally (never pulls; prints the command).
	if runtime != "" {
		if _, err := run(ctx, runtime, "image", "inspect", image); err != nil {
			fmt.Fprintf(w, "[warn] sandbox image not present locally: %s\n  pull it with: %s pull %s\n", image, runtime, image)
		} else {
			fmt.Fprintf(w, "[ ok ] sandbox image present: %s\n", image)
		}
	}
	if !backendOK || !oauthOK || !gitSignOK {
		return 1
	}
	return 0
}

// expandDoctorHome expands a leading "~/" (or a bare "~") in path using
// getenv("HOME") when non-empty, falling back to os.UserHomeDir(). Paths
// without a leading "~" are returned unchanged.
func expandDoctorHome(path string, getenv func(string) string) (string, error) {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path, nil
	}
	home := ""
	if getenv != nil {
		home = getenv("HOME")
	}
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return path, err
		}
	}
	if home == "" {
		return path, nil
	}
	if path == "~" {
		return home, nil
	}
	return filepath.Join(home, path[len("~/"):]), nil
}

// checkDoctorHisnGitSign reports the hisn SSH git-signing state. It only stats
// the agent socket and, for a file-path ssh_key, its .pub sibling; it never
// reads or lists ~/.ssh and never opens a private key file.
func checkDoctorHisnGitSign(w io.Writer, cfg config.HisnConfig, getenv func(string) string) bool {
	mode := cfg.GitSign
	if mode == "" {
		mode = "auto"
	}
	if mode == "false" {
		fmt.Fprintln(w, "[info] hisn git signing: disabled (sandbox.hisn.git_sign=false)")
		return true
	}
	if mode != "auto" && mode != "true" {
		fmt.Fprintf(w, "[FAIL] hisn git signing: invalid sandbox.hisn.git_sign=%q (want auto|true|false)\n", mode)
		return false
	}
	sock := cfg.SSHAgentSocket
	if sock == "" && getenv != nil {
		sock = getenv("SSH_AUTH_SOCK")
	}
	if expanded, err := expandDoctorHome(sock, getenv); err == nil {
		sock = expanded
	}
	if sshKey := strings.TrimSpace(cfg.SSHKey); sshKey != "" {
		if strings.Contains(sshKey, "PRIVATE KEY") {
			if mode == "true" {
				fmt.Fprintln(w, "[FAIL] hisn git signing required (git_sign=true), but configured ssh_key contains a private key")
				return false
			}
			fmt.Fprintln(w, "[info] hisn git signing: dormant (configured ssh_key contains a private key)")
			return true
		}
		if !strings.HasPrefix(sshKey, "key::") &&
			!strings.HasPrefix(sshKey, "SHA256:") &&
			!strings.HasPrefix(sshKey, "ssh-") &&
			!strings.HasPrefix(sshKey, "sk-ssh-") &&
			!strings.HasPrefix(sshKey, "ecdsa-") {
			keyPath, err := expandDoctorHome(sshKey, getenv)
			if err != nil {
				keyPath = sshKey
			}
			pubPath := filepath.Clean(keyPath)
			if !strings.HasSuffix(pubPath, ".pub") {
				pubPath += ".pub"
			}
			if _, err := os.Stat(pubPath); err != nil {
				if mode == "true" {
					fmt.Fprintln(w, "[FAIL] hisn git signing required (git_sign=true), but configured public key file is not found")
					return false
				}
				fmt.Fprintln(w, "[info] hisn git signing: dormant (configured public key file not found)")
				return true
			}
		}
	}
	sockLive := false
	if sock != "" {
		if fi, err := os.Stat(sock); err == nil && fi.Mode()&os.ModeSocket != 0 {
			sockLive = true
		}
	}
	if !sockLive {
		if mode == "true" {
			fmt.Fprintln(w, "[FAIL] hisn git signing required (git_sign=true), but ssh-agent socket is unavailable")
			return false
		}
		fmt.Fprintln(w, "[info] hisn git signing: dormant (no active ssh-agent socket)")
		return true
	}
	fmt.Fprintln(w, "[ ok ] ssh-agent socket detected (available for hisn git signing)")
	return true
}

// checkDoctorGoogleRoles reports configured Google grounding roles in
// deterministic order. It is silent when no role is configured and makes no
// network calls.
func checkDoctorGoogleRoles(w io.Writer, cfg config.Config) {
	roles := []struct {
		name string
		role *config.GoogleToolRoleConfig
	}{
		{"search", cfg.Roles.Search},
		{"maps", cfg.Roles.Maps},
		{"url_context", cfg.Roles.URLContext},
	}
	for _, entry := range roles {
		if entry.role != nil && entry.role.Model != "" {
			fmt.Fprintf(w, "[info] google grounding role %s: %s\n", entry.name, entry.role.Model)
		}
	}
}

// checkDoctorOAuth inspects the OAuth store without mutating state.
func checkDoctorOAuth(w io.Writer, cfg config.Config, authPath string) bool {
	profile := cfg.Endpoint.OAuthProfile
	if profile == "" {
		profile = cfg.EndpointName
	}
	if profile == "" {
		profile = "default"
	}

	if _, err := os.Lstat(authPath); err != nil {
		if os.IsNotExist(err) {
			fmt.Fprintf(w, "[FAIL] auth: %s not found (run 'wakil auth login --profile %s')\n", authPath, profile)
			return false
		}
		fmt.Fprintf(w, "[FAIL] auth: check store: %v\n", err)
		return false
	}

	store := auth.NewTokenStore(authPath)
	tokens, err := store.Load()
	if err != nil {
		var perr *auth.ErrInsecurePermissions
		if errors.As(err, &perr) {
			fmt.Fprintf(w, "[FAIL] auth: %v (run 'chmod 600 %s')\n", perr, authPath)
			return false
		}
		fmt.Fprintf(w, "[FAIL] auth: load store: %v\n", err)
		return false
	}

	tok, ok := tokens[profile]
	if !ok || tok.AccessToken == "" {
		fmt.Fprintf(w, "[FAIL] auth: profile %q not found in %s (run 'wakil auth login --profile %s')\n", profile, authPath, profile)
		return false
	}

	now := time.Now()
	if !tok.Expiry.IsZero() && now.After(tok.Expiry) {
		if tok.RefreshToken != "" {
			fmt.Fprintf(w, "[info] auth: profile %q access token expired (will refresh on next request)\n", profile)
			return true
		}
		fmt.Fprintf(w, "[FAIL] auth: profile %q access token expired with no refresh token (run 'wakil auth login --profile %s')\n", profile, profile)
		return false
	}

	expiryStr := "never"
	if !tok.Expiry.IsZero() {
		expiryStr = tok.Expiry.Local().Format(time.RFC3339)
	}
	fmt.Fprintf(w, "[ ok ] auth: profile %q valid (expires %s)\n", profile, expiryStr)
	return true
}
