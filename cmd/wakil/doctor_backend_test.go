package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/treeol/wakil/internal/config"
)

func clearDoctorBackendEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"WAKIL_SANDBOX_BACKEND", "WAKIL_EXEC_MODE", "ILM_EXEC_MODE"} {
		t.Setenv(k, "")
	}
}

func writeDoctorCfg(t *testing.T, body string) string {
	t.Helper()
	cfgFile := filepath.Join(t.TempDir(), "c.json")
	if err := os.WriteFile(cfgFile, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfgFile
}

func addFakeDocker(t *testing.T, dir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func doctorSuccessRunner(ctx context.Context, _ string, args ...string) (string, error) {
	return "id", nil
}

func TestDoctorExplicitHisnNoDockerPasses(t *testing.T) {
	clearDoctorBackendEnv(t)
	t.Setenv("PATH", fakeHisnDir(t, config.MinHisnVersion, 0))
	cfgFile := writeDoctorCfg(t, `{"base_url":"http://x:1","sandbox":{"backend":"hisn"}}`)
	var b bytes.Buffer
	run := func(context.Context, string, ...string) (string, error) { return "", errors.New("unexpected") }
	if rc := runDoctor(&b, []string{"--config", cfgFile}, run); rc != 0 {
		t.Fatalf("explicit hisn with no docker: rc = %d, want 0:\n%s", rc, b.String())
	}
}

func TestDoctorExplicitHisnBrokenWithDockerFails(t *testing.T) {
	clearDoctorBackendEnv(t)
	dir := fakeHisnDir(t, config.MinHisnVersion, 1)
	addFakeDocker(t, dir)
	t.Setenv("PATH", dir)
	cfgFile := writeDoctorCfg(t, `{"base_url":"http://x:1","sandbox":{"backend":"hisn"}}`)
	var b bytes.Buffer
	if rc := runDoctor(&b, []string{"--config", cfgFile}, doctorSuccessRunner); rc != 1 {
		t.Fatalf("explicit broken hisn must fail even with docker: rc = %d, want 1:\n%s", rc, b.String())
	}
	if !strings.Contains(b.String(), "[FAIL] hisn configured as sandbox.backend") {
		t.Fatalf("output must contain %q:\n%s", "[FAIL] hisn configured as sandbox.backend", b.String())
	}
}

func TestDoctorExplicitDockerPassesWhenReachable(t *testing.T) {
	clearDoctorBackendEnv(t)
	dir := t.TempDir()
	addFakeDocker(t, dir)
	t.Setenv("PATH", dir)
	cfgFile := writeDoctorCfg(t, `{"base_url":"http://x:1","sandbox":{"backend":"docker"}}`)
	var b bytes.Buffer
	if rc := runDoctor(&b, []string{"--config", cfgFile}, doctorSuccessRunner); rc != 0 {
		t.Fatalf("explicit docker reachable: rc = %d, want 0:\n%s", rc, b.String())
	}
}

func TestDoctorExplicitDirectNeedsNoRuntime(t *testing.T) {
	clearDoctorBackendEnv(t)
	t.Setenv("PATH", t.TempDir())
	cfgFile := writeDoctorCfg(t, `{"base_url":"http://x:1","sandbox":{"backend":"direct"}}`)
	var b bytes.Buffer
	called := false
	run := func(context.Context, string, ...string) (string, error) {
		called = true
		return "", errors.New("unexpected runner call")
	}
	if rc := runDoctor(&b, []string{"--config", cfgFile}, run); rc != 0 {
		t.Fatalf("explicit direct needs no runtime: rc = %d, want 0:\n%s", rc, b.String())
	}
	if called {
		t.Fatalf("cmdRunner must not be called for explicit direct:\n%s", b.String())
	}
	if !strings.Contains(b.String(), "direct") {
		t.Fatalf("output must mention %q:\n%s", "direct", b.String())
	}
}

func TestDoctorDefaultedFallsBackToDockerWhenHisnBroken(t *testing.T) {
	clearDoctorBackendEnv(t)
	dir := fakeHisnDir(t, config.MinHisnVersion, 1)
	addFakeDocker(t, dir)
	t.Setenv("PATH", dir)
	cfgFile := writeDoctorCfg(t, `{"base_url":"http://x:1"}`)
	var b bytes.Buffer
	if rc := runDoctor(&b, []string{"--config", cfgFile}, doctorSuccessRunner); rc != 0 {
		t.Fatalf("defaulted backend with broken hisn should fall back to docker: rc = %d, want 0:\n%s", rc, b.String())
	}
}
