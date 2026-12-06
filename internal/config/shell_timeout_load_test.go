package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadConfig_ShellTimeoutSecSemantics(t *testing.T) {
	cases := []struct {
		name          string
		body          string
		wantShell     int
		wantEffective int
	}{
		{"absent keeps default", `{"base_url":"http://unused"}`, 10, 10},
		{"zero stays zero (blocking)", `{"base_url":"http://unused","shell_timeout_sec":0}`, 0, 0},
		{"explicit five", `{"base_url":"http://unused","shell_timeout_sec":5}`, 5, 5},
		{"minus one means blocking", `{"base_url":"http://unused","shell_timeout_sec":-1}`, -1, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfig([]string{"--config", path, "--sandbox", "direct"})
			if err != nil {
				t.Fatalf("LoadConfig: %v", err)
			}
			if cfg.ShellTimeoutSec != tc.wantShell {
				t.Errorf("ShellTimeoutSec = %d, want %d", cfg.ShellTimeoutSec, tc.wantShell)
			}
			if got := cfg.EffectiveShellTimeoutSec(); got != tc.wantEffective {
				t.Errorf("EffectiveShellTimeoutSec() = %d, want %d", got, tc.wantEffective)
			}
			// The detach gate is EffectiveShellTimeoutSec() > 0: 0 means
			// always blocking, never detached. No load-time normalization
			// of an explicit 0: it stays 0 in ShellTimeoutSec itself.
			if got, want := cfg.EffectiveShellTimeoutSec() > 0, tc.wantEffective > 0; got != want {
				t.Errorf("detach gate (EffectiveShellTimeoutSec() > 0) = %v, want %v", got, want)
			}
		})
	}
}
