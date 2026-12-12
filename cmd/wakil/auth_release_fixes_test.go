package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunAuthLogin_RejectsMalformedConfig(t *testing.T) {
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfgFile, []byte("{malformed json"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WAKIL_AUTH", filepath.Join(dir, "auth.json"))

	oldStdin := authStdin
	authStdin = strings.NewReader("")
	defer func() { authStdin = oldStdin }()

	var stdout, stderr bytes.Buffer
	code := runAuth(&stdout, &stderr, []string{
		"login", "--config", cfgFile, "--client-id", "cid", "--no-browser",
	}, osGetenv)
	if code == 0 {
		t.Fatal("runAuth login succeeded on malformed config, want non-zero")
	}
	if !strings.Contains(stderr.String(), "config") {
		t.Fatalf("stderr = %q, want config parse error", stderr.String())
	}
}

func TestRunAuthLogin_RejectsInvalidRedirectPort(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WAKIL_AUTH", filepath.Join(dir, "auth.json"))

	for _, port := range []string{"-1", "70000"} {
		var stdout, stderr bytes.Buffer
		code := runAuth(&stdout, &stderr, []string{
			"login", "--config", filepath.Join(dir, "missing.json"),
			"--client-id", "cid", "--redirect-port", port, "--no-browser",
		}, osGetenv)
		if code != 2 {
			t.Errorf("--redirect-port %s: exit = %d, want 2 (stderr: %s)", port, code, stderr.String())
		}
	}
}

func TestRunAuthLogin_RejectsInsecureRemoteURLFlag(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WAKIL_AUTH", filepath.Join(dir, "auth.json"))

	oldStdin := authStdin
	authStdin = strings.NewReader("")
	defer func() { authStdin = oldStdin }()

	var stdout, stderr bytes.Buffer
	code := runAuth(&stdout, &stderr, []string{
		"login", "--config", filepath.Join(dir, "missing.json"),
		"--client-id", "cid",
		"--auth-url", "https://idp.example.com/auth",
		"--token-url", "http://idp.example.com/token",
		"--no-browser",
	}, osGetenv)
	if code == 0 {
		t.Fatal("runAuth login accepted insecure remote --token-url")
	}
	if !strings.Contains(strings.ToLower(stderr.String()), "https") {
		t.Fatalf("stderr = %q, want https requirement error", stderr.String())
	}
}
