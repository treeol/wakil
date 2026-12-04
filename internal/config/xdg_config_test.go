package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDefaultConfigPathXDGOrder pins the v0.8.21 F3 resolution order:
// WAKIL_CONFIG > $XDG_CONFIG_HOME/wakil/config.json > ~/.config/wakil/config.json.
func TestDefaultConfigPathXDGOrder(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	legacy := filepath.Join(home, ".config", "wakil", "config.json")
	if got := defaultConfigPath(); got != legacy {
		t.Errorf("no XDG, no WAKIL_CONFIG: default = %q, want legacy %q", got, legacy)
	}

	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	xdgPath := filepath.Join(xdg, "wakil", "config.json")
	if got := defaultConfigPath(); got != xdgPath {
		t.Errorf("XDG set: default = %q, want XDG path %q", got, xdgPath)
	}

	t.Setenv("WAKIL_CONFIG", "/elsewhere/wakil.json")
	if got := defaultConfigPath(); got != "/elsewhere/wakil.json" {
		t.Errorf("WAKIL_CONFIG set: default = %q, want it to win over XDG", got)
	}
}

// TestResolveXDGConfigPathKeepExisting: a config file still at the legacy
// path while XDG_CONFIG_HOME points elsewhere, with NO file at the XDG
// path, must keep being used — never silently switch away from it — and
// the one-time notice must name both paths.
func TestResolveXDGConfigPathKeepExisting(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)

	legacyPath := filepath.Join(home, ".config", "wakil", "config.json")
	if err := os.MkdirAll(filepath.Dir(legacyPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyPath, []byte(`{"base_url": "http://proxy:11400"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	xdgPath := filepath.Join(xdg, "wakil", "config.json")
	got, notice := resolveXDGConfigPath(xdgPath)
	if got != legacyPath {
		t.Errorf("resolved = %q, want legacy %q (existing config must keep being used)", got, legacyPath)
	}
	if !strings.Contains(notice, legacyPath) || !strings.Contains(notice, xdgPath) {
		t.Errorf("notice must name both paths, got %q", notice)
	}
	if !strings.Contains(notice, "move it yourself") {
		t.Errorf("notice must say the user moves it, got %q", notice)
	}
}

// TestResolveXDGConfigPathBothExist: when both the XDG path and the legacy
// path hold a config file, the XDG one wins (the resolution order) and the
// notice still warns about the now-ignored legacy file.
func TestResolveXDGConfigPathBothExist(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)

	legacyPath := filepath.Join(home, ".config", "wakil", "config.json")
	if err := os.MkdirAll(filepath.Dir(legacyPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyPath, []byte(`{"base_url": "http://proxy:11400"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	xdgPath := filepath.Join(xdg, "wakil", "config.json")
	if err := os.MkdirAll(filepath.Dir(xdgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(xdgPath, []byte(`{"base_url": "http://proxy:11400"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, notice := resolveXDGConfigPath(xdgPath)
	if got != xdgPath {
		t.Errorf("resolved = %q, want XDG path %q when it holds a file", got, xdgPath)
	}
	if !strings.Contains(notice, legacyPath) {
		t.Errorf("notice must name the ignored legacy path, got %q", notice)
	}
}

// TestResolveXDGConfigPathNoLegacyFile: no legacy file → no notice, the
// resolved path is unchanged — the notice fires only when a config file
// actually exists at the old path.
func TestResolveXDGConfigPathNoLegacyFile(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)

	xdgPath := filepath.Join(xdg, "wakil", "config.json")
	got, notice := resolveXDGConfigPath(xdgPath)
	if got != xdgPath || notice != "" {
		t.Errorf("resolved = %q notice = %q, want %q with no notice", got, notice, xdgPath)
	}
}

// TestResolveXDGConfigPathNoXDG: without XDG_CONFIG_HOME the legacy path is
// the default and the transition rule never fires.
func TestResolveXDGConfigPathNoXDG(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")

	legacyPath := filepath.Join(home, ".config", "wakil", "config.json")
	if err := os.MkdirAll(filepath.Dir(legacyPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyPath, []byte(`{"base_url": "http://proxy:11400"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, notice := resolveXDGConfigPath(legacyPath)
	if got != legacyPath || notice != "" {
		t.Errorf("resolved = %q notice = %q, want legacy %q with no notice", got, notice, legacyPath)
	}
}

// TestDefaultConfigPathRelativeXDGIgnored: a relative XDG_CONFIG_HOME is
// invalid per the XDG spec and must be ignored — the legacy path wins.
func TestDefaultConfigPathRelativeXDGIgnored(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "relative/xdg")
	t.Setenv("WAKIL_CONFIG", "")

	legacy := filepath.Join(home, ".config", "wakil", "config.json")
	if got := defaultConfigPath(); got != legacy {
		t.Errorf("relative XDG: default = %q, want legacy %q (relative XDG must be ignored)", got, legacy)
	}
}

// TestLoadConfigKeepsLegacyConfigUnderXDG: end-to-end (through LoadConfig,
// not only through the pure helper): a legacy-path config is still loaded
// when XDG_CONFIG_HOME points elsewhere and the XDG path is empty — the
// endpoint comes from the legacy file.
func TestLoadConfigKeepsLegacyConfigUnderXDG(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("WAKIL_CONFIG", "")

	legacyPath := filepath.Join(home, ".config", "wakil", "config.json")
	if err := os.MkdirAll(filepath.Dir(legacyPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyPath, []byte(`{"base_url": "http://legacy:11400"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	clearEndpointEnv(t)
	cfg, err := LoadConfig([]string{"--sandbox", "direct"})
	if err != nil {
		t.Fatalf("legacy config under XDG must still load: %v", err)
	}
	if cfg.Endpoint.BaseURL != "http://legacy:11400" {
		t.Errorf("endpoint = %q, want the legacy file's base_url", cfg.Endpoint.BaseURL)
	}
	if cfg.AgentPromptPath != filepath.Join(filepath.Dir(legacyPath), "agent.txt") {
		t.Errorf("agent prompt path = %q, want it beside the legacy config", cfg.AgentPromptPath)
	}
}
