package config

// Roles config tests (0.8.24, Block 1). The roles block binds optional
// per-role models (reader today; writer reserved). Off by default: an
// absent roles block is byte-identical behavior to pre-0.8.24.

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRolesConfig_DefaultsOff(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Roles.Reader.Model != "" {
		t.Errorf("default reader model = %q, want empty (off)", cfg.Roles.Reader.Model)
	}
	if got := cfg.Roles.Reader.ThresholdTokens; got != 0 {
		t.Errorf("default reader threshold = %d, want 0 (meaning default 8000 after validation)", got)
	}
	if cfg.Roles.Writer != nil {
		t.Error("default writer must be absent (nil pointer)")
	}
}

func TestRolesConfig_ReaderRoundTrip(t *testing.T) {
	raw := `{"roles":{"reader":{"model":"gpt-4o-mini","threshold_tokens":5000}}}`
	cfg := DefaultConfig()
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Roles.Reader.Model != "gpt-4o-mini" {
		t.Errorf("reader model = %q, want gpt-4o-mini", cfg.Roles.Reader.Model)
	}
	if cfg.Roles.Reader.ThresholdTokens != 5000 {
		t.Errorf("reader threshold = %d, want 5000", cfg.Roles.Reader.ThresholdTokens)
	}
}

func TestRolesConfig_ThresholdZeroMeansDefault(t *testing.T) {
	// threshold_tokens: 0 means "use default", never "always condense".
	// EffectiveReaderThreshold applies the default at read time so the
	// reader trigger never special-cases zero.
	raw := `{"roles":{"reader":{"model":"cheap-model"}}}`
	cfg := DefaultConfig()
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	if got := cfg.EffectiveReaderThreshold(); got != 8000 {
		t.Errorf("EffectiveReaderThreshold = %d, want 8000", got)
	}
}

func TestRolesConfig_NegativeThresholdRejected(t *testing.T) {
	raw := `{"roles":{"reader":{"model":"cheap","threshold_tokens":-1}}}`
	cfg := DefaultConfig()
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	if err := validateRolesConfig(&cfg); err == nil {
		t.Fatal("negative threshold must be rejected")
	} else if !strings.Contains(err.Error(), "threshold_tokens") {
		t.Errorf("error should name threshold_tokens, got: %v", err)
	}
}

func TestRolesConfig_WriterRejectedWhenPresent(t *testing.T) {
	// Any writer block (even empty) is a load-time error: the writer role
	// is reserved, not implemented. The pointer shape is what makes an
	// empty `{}` detectable — a value struct could not tell "absent" from
	// "present but empty".
	for _, raw := range []string{
		`{"roles":{"writer":{"model":"x"}}}`,
		`{"roles":{"writer":{}}}`,
		`{"roles":{"writer":{"threshold_tokens":1}}}`,
	} {
		cfg := DefaultConfig()
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			t.Fatal(err)
		}
		if cfg.Roles.Writer == nil {
			t.Fatalf("writer block %s must be non-nil after unmarshal", raw)
		}
		if err := validateRolesConfig(&cfg); err == nil {
			t.Fatalf("writer block %s must be rejected", raw)
		} else if !strings.Contains(err.Error(), "roles.writer") {
			t.Errorf("writer error should name roles.writer, got: %v", err)
		}
	}
}

func TestRolesConfig_WriterAbsentIsFine(t *testing.T) {
	cfg := DefaultConfig()
	if err := validateRolesConfig(&cfg); err != nil {
		t.Fatalf("absent writer must validate: %v", err)
	}
	raw := `{"roles":{"reader":{"model":"cheap"}}}`
	cfg2 := DefaultConfig()
	if err := json.Unmarshal([]byte(raw), &cfg2); err != nil {
		t.Fatal(err)
	}
	if err := validateRolesConfig(&cfg2); err != nil {
		t.Fatalf("reader-only config must validate: %v", err)
	}
}

func TestRolesConfig_ThresholdOnlyStaysOff(t *testing.T) {
	// A threshold without a model keeps the reader off (no error) —
	// forgiving of partial hand-written config.
	raw := `{"roles":{"reader":{"threshold_tokens":1234}}}`
	cfg := DefaultConfig()
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	if err := validateRolesConfig(&cfg); err != nil {
		t.Fatalf("threshold-only must validate: %v", err)
	}
	if cfg.Roles.Reader.Model != "" {
		t.Errorf("threshold-only config must keep reader model empty, got %q", cfg.Roles.Reader.Model)
	}
}

func TestRolesEffectiveReaderThreshold(t *testing.T) {
	cfg := DefaultConfig()
	if got := cfg.EffectiveReaderThreshold(); got != 8000 {
		t.Errorf("EffectiveReaderThreshold unset = %d, want 8000", got)
	}
	cfg.Roles.Reader.ThresholdTokens = 5000
	if got := cfg.EffectiveReaderThreshold(); got != 5000 {
		t.Errorf("EffectiveReaderThreshold set = %d, want 5000", got)
	}
	// Model whitespace is trimmed at load.
	cfg2 := DefaultConfig()
	if err := json.Unmarshal([]byte(`{"roles":{"reader":{"model":"  cheap  "}}}`), &cfg2); err != nil {
		t.Fatal(err)
	}
	if err := validateRolesConfig(&cfg2); err != nil {
		t.Fatal(err)
	}
	if cfg2.Roles.Reader.Model != "cheap" {
		t.Errorf("reader model after trim = %q, want cheap", cfg2.Roles.Reader.Model)
	}
}

func TestReaderToolSelection(t *testing.T) {
	for _, tool := range []string{"list_dir", "find_files", "git_log", "git_status"} {
		if (RoleConfig{}).ReaderToolEnabled(tool) || !(RoleConfig{Tools: []string{tool}}).ReaderToolEnabled(tool) {
			t.Errorf("%s should be opt-in", tool)
		}
	}
	if (RoleConfig{Tools: []string{}}).ReaderToolEnabled("read_file") {
		t.Fatal("explicit empty tool list must select none")
	}
	for _, tool := range []string{"edit_file", "write_file", "git_diff", "read_raw", "read_file_full"} {
		cfg := DefaultConfig()
		cfg.Roles.Reader.Tools = []string{tool}
		if validateRolesConfig(&cfg) == nil || cfg.Roles.Reader.ReaderToolEnabled(tool) {
			t.Errorf("%s must never be selectable", tool)
		}
	}
}
