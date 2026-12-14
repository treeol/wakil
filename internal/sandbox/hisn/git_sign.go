package hisn

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// gitSigningPlan carries the arguments to pass to hisn run for native
// zero-clobber SSH Git signing.
type gitSigningPlan struct {
	Args []string
}

// resolveGitSigning implements host-side resolution for native hisn 0.7.2
// zero-clobber SSH Git commit signing (--git-sign, --ssh-key, etc.).
//
// Rules:
//   - "false": disabled, returns empty plan without probing.
//   - "auto" (default when unset): probes effective agent socket and host repo git config.
//     If socket is live and signing is configured, passes --git-sign flags.
//     If socket or key is missing, degrades silently (returns empty plan, no error).
//   - "true": requires live agent socket and valid public signing key;
//     fails closed with an actionable error if unavailable.
//
// Safety:
//   - Never reads or lists ~/.ssh directory.
//   - Never reads private key files.
//   - If a signing key path lacks .pub suffix, only checks <path>.pub via os.Stat.
func resolveGitSigning(ctx context.Context, opts Options, cwd string) (gitSigningPlan, error) {
	mode := opts.GitSign
	if mode == "" {
		mode = "auto"
	}
	if mode == "false" {
		return gitSigningPlan{}, nil
	}
	if mode != "auto" && mode != "true" {
		return gitSigningPlan{}, fmt.Errorf("invalid git_sign mode %q (want auto|true|false)", mode)
	}

	// 1. Resolve effective SSH agent socket.
	sock := opts.SSHAgentSocket
	if sock == "" {
		sock = os.Getenv("SSH_AUTH_SOCK")
	}
	sockValid := false
	if sock != "" {
		if fi, err := os.Stat(sock); err == nil && fi.Mode()&os.ModeSocket != 0 {
			sockValid = true
		}
	}
	if !sockValid {
		if mode == "true" {
			return gitSigningPlan{}, fmt.Errorf("hisn git signing required (git_sign=true), but ssh-agent socket is unavailable (sock=%q)", sock)
		}
		return gitSigningPlan{}, nil
	}

	// 2. Query host git config in cwd for signing parameters and identity.
	qCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	gpgFormat := gitConfigGet(qCtx, cwd, "gpg.format")
	signingKey := gitConfigGet(qCtx, cwd, "user.signingkey")
	commitGpgSign := gitConfigGet(qCtx, cwd, "commit.gpgsign")
	userName := opts.GitName
	if userName == "" {
		userName = gitConfigGet(qCtx, cwd, "user.name")
	}
	userEmail := opts.GitEmail
	if userEmail == "" {
		userEmail = gitConfigGet(qCtx, cwd, "user.email")
	}

	// 3. Resolve signing key specification.
	spec := opts.SSHKey
	if spec == "" {
		if gpgFormat != "" && gpgFormat != "ssh" {
			if mode == "true" {
				return gitSigningPlan{}, fmt.Errorf("hisn git signing required (git_sign=true), but repo gpg.format is %q (only ssh signing supported)", gpgFormat)
			}
			return gitSigningPlan{}, nil
		}
		if signingKey == "" {
			if mode == "true" {
				return gitSigningPlan{}, fmt.Errorf("hisn git signing required (git_sign=true), but user.signingkey is unset in %s", cwd)
			}
			return gitSigningPlan{}, nil
		}
		if mode == "auto" && commitGpgSign != "true" {
			return gitSigningPlan{}, nil
		}

		resolved, err := normalizeSigningKeySpec(signingKey, cwd)
		if err != nil {
			if mode == "true" {
				return gitSigningPlan{}, fmt.Errorf("hisn git signing: %w", err)
			}
			return gitSigningPlan{}, nil
		}
		spec = resolved
	} else if spec != "" {
		resolved, err := normalizeSigningKeySpec(spec, cwd)
		if err != nil {
			if mode == "true" {
				return gitSigningPlan{}, fmt.Errorf("hisn git signing: %w", err)
			}
			return gitSigningPlan{}, nil
		}
		spec = resolved
	}

	// 4. Construct hisn run CLI flags.
	var args []string
	args = append(args, "--git-sign")
	if opts.SSHAgentSocket != "" {
		args = append(args, "--ssh-agent-socket", opts.SSHAgentSocket)
	}
	if spec != "" {
		args = append(args, "--ssh-key", spec)
	}
	if userName != "" {
		args = append(args, "--git-user-name", userName)
	}
	if userEmail != "" {
		args = append(args, "--git-user-email", userEmail)
	}

	return gitSigningPlan{Args: args}, nil
}

func normalizeSigningKeySpec(raw, cwd string) (string, error) {
	k := strings.TrimSpace(raw)
	if strings.Contains(k, "PRIVATE KEY") {
		return "", fmt.Errorf("cannot use private key as signing key: %s", k)
	}
	if strings.HasPrefix(k, "key::") {
		return strings.TrimPrefix(k, "key::"), nil
	}
	if strings.HasPrefix(k, "ssh-") || strings.HasPrefix(k, "sk-ssh-") || strings.HasPrefix(k, "ecdsa-") || strings.HasPrefix(k, "SHA256:") {
		return k, nil
	}

	path := k
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolving home for %s: %w", path, err)
		}
		path = filepath.Join(home, path[2:])
	} else if !filepath.IsAbs(path) {
		path = filepath.Join(cwd, path)
	}
	path = filepath.Clean(path)

	if strings.HasSuffix(path, ".pub") {
		if _, err := os.Stat(path); err != nil {
			return "", fmt.Errorf("public key file %s not found: %w", path, err)
		}
		return path, nil
	}

	pubPath := path + ".pub"
	if _, err := os.Stat(pubPath); err != nil {
		return "", fmt.Errorf("public key sibling %s not found for %s: %w", pubPath, path, err)
	}
	return pubPath, nil
}
