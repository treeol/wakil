package hisn

import (
	"context"
	"net"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveGitSigningModeFalse(t *testing.T) {
	plan, err := resolveGitSigning(context.Background(), Options{GitSign: "false"}, t.TempDir())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(plan.Args) != 0 {
		t.Fatalf("want empty args, got %v", plan.Args)
	}
}

func TestResolveGitSigningAutoDegradesWithoutSocket(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", filepath.Join(t.TempDir(), "nonexistent.sock"))
	plan, err := resolveGitSigning(context.Background(), Options{GitSign: "auto"}, t.TempDir())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(plan.Args) != 0 {
		t.Fatalf("want empty args, got %v", plan.Args)
	}
}

func TestResolveGitSigningTrueFailsWithoutSocket(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", filepath.Join(t.TempDir(), "nonexistent.sock"))
	_, err := resolveGitSigning(context.Background(), Options{GitSign: "true"}, t.TempDir())
	if err == nil {
		t.Fatal("want error when git_sign=true and socket missing, got nil")
	}
	if !strings.Contains(err.Error(), "ssh-agent socket is unavailable") {
		t.Fatalf("unexpected error message: %v", err)
	}
}

func TestResolveGitSigningActiveWithMockSocketAndRepo(t *testing.T) {
	repo := t.TempDir()
	git := func(args ...string) {
		cmd := osexec.Command("git", append([]string{"-C", repo}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	git("init")
	git("config", "user.name", "Test User")
	git("config", "user.email", "test@example.com")
	git("config", "commit.gpgsign", "true")
	git("config", "gpg.format", "ssh")
	git("config", "user.signingkey", "key::ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITESTKEY")

	sockDir := t.TempDir()
	sockPath := filepath.Join(sockDir, "agent.sock")
	l, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	opts := Options{
		GitSign:        "auto",
		SSHAgentSocket: sockPath,
	}
	plan, err := resolveGitSigning(context.Background(), opts, repo)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	wantFlags := []string{
		"--git-sign",
		"--ssh-agent-socket", sockPath,
		"--ssh-key", "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITESTKEY",
		"--git-user-name", "Test User",
		"--git-user-email", "test@example.com",
	}
	argsStr := strings.Join(plan.Args, " ")
	for _, wf := range wantFlags {
		if !strings.Contains(argsStr, wf) {
			t.Errorf("args %v missing expected flag %q", plan.Args, wf)
		}
	}
}

func TestNormalizeSigningKeySpec(t *testing.T) {
	dir := t.TempDir()
	pubPath := filepath.Join(dir, "id_ed25519.pub")
	if err := os.WriteFile(pubPath, []byte("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAI..."), 0644); err != nil {
		t.Fatal(err)
	}
	privPath := filepath.Join(dir, "id_ed25519")

	tests := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"key::ssh-ed25519 AAAA...", "ssh-ed25519 AAAA...", false},
		{"ssh-ed25519 AAAA...", "ssh-ed25519 AAAA...", false},
		{"SHA256:abcd...", "SHA256:abcd...", false},
		{pubPath, pubPath, false},
		{privPath, pubPath, false},
		{filepath.Join(dir, "missing.pub"), "", true},
		{filepath.Join(dir, "missing_priv"), "", true},
	}

	for _, tc := range tests {
		got, err := normalizeSigningKeySpec(tc.in, dir)
		if (err != nil) != tc.wantErr {
			t.Errorf("normalizeSigningKeySpec(%q): err=%v, wantErr=%v", tc.in, err, tc.wantErr)
		}
		if got != tc.want {
			t.Errorf("normalizeSigningKeySpec(%q): got %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestNormalizeSigningKeySpecRejectsPrivateKeyContent(t *testing.T) {
	if _, err := normalizeSigningKeySpec("-----BEGIN OPENSSH PRIVATE KEY-----", t.TempDir()); err == nil {
		t.Fatal("normalizeSigningKeySpec must reject private key content")
	}
}
