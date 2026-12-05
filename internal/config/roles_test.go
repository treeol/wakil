package config

// Roles config tests (0.8.24, Block 1). The roles block binds optional
// per-role models (reader today; writer reserved). Off by default: an
// absent roles block is byte-identical behavior to pre-0.8.24.

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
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

func TestRolesConfig_WriterRoundTripAndDefaults(t *testing.T) {
	raw := `{"roles":{"writer":{"model":"claude-sonnet","max_rounds":5,"timeout_seconds":180}}}`
	cfg := DefaultConfig()
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	if err := validateRolesConfig(&cfg); err != nil {
		t.Fatalf("valid writer config rejected: %v", err)
	}
	if cfg.EffectiveWriterModel() != "claude-sonnet" {
		t.Errorf("EffectiveWriterModel = %q, want claude-sonnet", cfg.EffectiveWriterModel())
	}
	if cfg.EffectiveWriterMaxRounds() != 5 {
		t.Errorf("EffectiveWriterMaxRounds = %d, want 5", cfg.EffectiveWriterMaxRounds())
	}
	if cfg.EffectiveWriterTimeout() != 180*time.Second {
		t.Errorf("EffectiveWriterTimeout = %v, want 180s", cfg.EffectiveWriterTimeout())
	}

	// Defaults when fields are omitted or zero.
	cfg2 := DefaultConfig()
	if err := json.Unmarshal([]byte(`{"roles":{"writer":{"model":"  writer-m  "}}}`), &cfg2); err != nil {
		t.Fatal(err)
	}
	if err := validateRolesConfig(&cfg2); err != nil {
		t.Fatalf("writer config with defaults rejected: %v", err)
	}
	if cfg2.EffectiveWriterModel() != "writer-m" {
		t.Errorf("EffectiveWriterModel after trim = %q, want writer-m", cfg2.EffectiveWriterModel())
	}
	if cfg2.EffectiveWriterMaxRounds() != DefaultWriterMaxRounds {
		t.Errorf("default max_rounds = %d, want %d", cfg2.EffectiveWriterMaxRounds(), DefaultWriterMaxRounds)
	}
	if cfg2.EffectiveWriterTimeout() != DefaultWriterTimeoutSeconds*time.Second {
		t.Errorf("default timeout = %v, want %ds", cfg2.EffectiveWriterTimeout(), DefaultWriterTimeoutSeconds)
	}

	// Empty writer block parses cleanly and stays off.
	cfg3 := DefaultConfig()
	if err := json.Unmarshal([]byte(`{"roles":{"writer":{}}}`), &cfg3); err != nil {
		t.Fatal(err)
	}
	if err := validateRolesConfig(&cfg3); err != nil {
		t.Fatalf("empty writer block rejected: %v", err)
	}
	if cfg3.EffectiveWriterModel() != "" {
		t.Errorf("empty writer block model = %q, want empty", cfg3.EffectiveWriterModel())
	}
}

func TestRolesConfig_WriterValidationRejectsNegative(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{`{"roles":{"writer":{"model":"x","max_rounds":-1}}}`, "max_rounds"},
		{`{"roles":{"writer":{"model":"x","timeout_seconds":-5}}}`, "timeout_seconds"},
	} {
		cfg := DefaultConfig()
		if err := json.Unmarshal([]byte(tc.raw), &cfg); err != nil {
			t.Fatal(err)
		}
		if err := validateRolesConfig(&cfg); err == nil {
			t.Fatalf("config %s must be rejected", tc.raw)
		} else if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("error %v must mention %q", err, tc.want)
		}
	}
}

func TestRolesConfig_WriterUnsetOmittedInJSON(t *testing.T) {
	cfg := DefaultConfig()
	raw, err := json.Marshal(cfg.Roles)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"writer"`) {
		t.Errorf("unset writer must be omitted from marshaled JSON, got: %s", string(raw))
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

func TestRolesConfig_WriterMaxSteps(t *testing.T) {
	var cfg Config
	if err := json.Unmarshal([]byte(`{"roles":{"writer":{"model":"x","max_steps":7}}}`), &cfg); err != nil {
		t.Fatal(err)
	}
	if got := cfg.EffectiveWriterMaxSteps(); got != 7 {
		t.Errorf("EffectiveWriterMaxSteps()=%d want 7", got)
	}
	cfg = Config{}
	// DefaultConfig path: use DefaultConfig then unmarshal overwrite check
	d := DefaultConfig()
	if err := json.Unmarshal([]byte(`{"roles":{"writer":{"model":"x"}}}`), &d); err != nil {
		t.Fatal(err)
	}
	if got := d.EffectiveWriterMaxSteps(); got != 120 {
		t.Errorf("default EffectiveWriterMaxSteps()=%d want 120", got)
	}
	_ = cfg
	d2 := DefaultConfig()
	if err := json.Unmarshal([]byte(`{"roles":{"writer":{"model":"x","max_steps":-1}}}`), &d2); err != nil {
		t.Fatal(err)
	}
	if err := validateRolesConfig(&d2); err == nil || !strings.Contains(err.Error(), "max_steps") {
		t.Errorf("validateRolesConfig()=%v want error containing max_steps", err)
	}
	// Also direct DefaultConfig should give 120
	if got := DefaultConfig().EffectiveWriterMaxSteps(); got != 120 {
		t.Errorf("DefaultConfig EffectiveWriterMaxSteps()=%d want 120", got)
	}
}

func TestRolesConfig_RoleEndpointBackend(t *testing.T) {
	raw := `{"endpoints":{"local":{"kind":"openai","base_url":"http://127.0.0.1:9","model":"m"},"cloud":{"kind":"openai","base_url":"http://127.0.0.1:8","model":"m"}},"roles":{"reader":{"model":"r","endpoint":"local","backend":"ollama"},"writer":{"model":"w","endpoint":"cloud","backend":"openrouter"}}}`
	cfg := DefaultConfig()
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	if got := cfg.EffectiveReaderEndpoint(); got != "local" {
		t.Errorf("EffectiveReaderEndpoint()=%q want %q", got, "local")
	}
	if got := cfg.EffectiveReaderBackend(); got != "ollama" {
		t.Errorf("EffectiveReaderBackend()=%q want %q", got, "ollama")
	}
	if got := cfg.EffectiveWriterEndpoint(); got != "cloud" {
		t.Errorf("EffectiveWriterEndpoint()=%q want %q", got, "cloud")
	}
	if got := cfg.EffectiveWriterBackend(); got != "openrouter" {
		t.Errorf("EffectiveWriterBackend()=%q want %q", got, "openrouter")
	}
	d := DefaultConfig()
	if got := d.EffectiveReaderEndpoint(); got != "" {
		t.Errorf("default EffectiveReaderEndpoint()=%q want %q", got, "")
	}
	if got := d.EffectiveReaderBackend(); got != "" {
		t.Errorf("default EffectiveReaderBackend()=%q want %q", got, "")
	}
	if got := d.EffectiveWriterEndpoint(); got != "" {
		t.Errorf("default EffectiveWriterEndpoint()=%q want %q", got, "")
	}
	if got := d.EffectiveWriterBackend(); got != "" {
		t.Errorf("default EffectiveWriterBackend()=%q want %q", got, "")
	}
}

func TestRolesConfig_UnknownRoleEndpoint(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"writer", `{"endpoints":{"local":{"kind":"openai","base_url":"http://127.0.0.1:9","model":"m"}},"roles":{"writer":{"model":"w","endpoint":"nope"}}}`},
		{"reader", `{"endpoints":{"local":{"kind":"openai","base_url":"http://127.0.0.1:9","model":"m"}},"roles":{"reader":{"model":"r","endpoint":"nope"}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			if err := json.Unmarshal([]byte(tc.raw), &cfg); err != nil {
				t.Fatal(err)
			}
			if err := validateRolesConfig(&cfg); err == nil {
				t.Fatalf("endpoint %q must be rejected", "nope")
			} else if !strings.Contains(err.Error(), "nope") {
				t.Errorf("error %v must mention %q", err, "nope")
			}
		})
	}
}

func TestRolesConfig_WriterDirectEditMaxLines(t *testing.T) {
	d := DefaultConfig()
	if got := d.EffectiveWriterDirectEditMaxLines(); got != 20 {
		t.Errorf("default = %d, want 20", got)
	}
	cfg := DefaultConfig()
	if err := json.Unmarshal([]byte(`{"roles":{"writer":{"model":"x","direct_edit_max_lines":0}}}`), &cfg); err != nil {
		t.Fatal(err)
	}
	if got := cfg.EffectiveWriterDirectEditMaxLines(); got != 0 {
		t.Errorf("explicit 0 = %d, want 0 (no direct edits)", got)
	}
	cfg2 := DefaultConfig()
	if err := json.Unmarshal([]byte(`{"roles":{"writer":{"model":"x","direct_edit_max_lines":-2}}}`), &cfg2); err != nil {
		t.Fatal(err)
	}
	if err := validateRolesConfig(&cfg2); err == nil || !strings.Contains(err.Error(), "direct_edit_max_lines") {
		t.Errorf("negative must be rejected naming direct_edit_max_lines, got %v", err)
	}
}

func TestRolesConfig_ReaderTurnThresholdAndSubagents(t *testing.T) {
	d := DefaultConfig()
	if got := d.EffectiveReaderTurnThreshold(); got != 24000 {
		t.Errorf("default turn threshold = %d, want 24000", got)
	}
	if !d.EffectiveReaderSubagents() {
		t.Error("reader subagents must default to true")
	}
	cfg := DefaultConfig()
	if err := json.Unmarshal([]byte(`{"roles":{"reader":{"model":"r","turn_threshold_tokens":5000,"subagents":false}}}`), &cfg); err != nil {
		t.Fatal(err)
	}
	if got := cfg.EffectiveReaderTurnThreshold(); got != 5000 {
		t.Errorf("turn threshold = %d, want 5000", got)
	}
	if cfg.EffectiveReaderSubagents() {
		t.Error("subagents:false must be honored")
	}
	cfg2 := DefaultConfig()
	if err := json.Unmarshal([]byte(`{"roles":{"reader":{"model":"r","turn_threshold_tokens":-1}}}`), &cfg2); err != nil {
		t.Fatal(err)
	}
	if err := validateRolesConfig(&cfg2); err == nil || !strings.Contains(err.Error(), "turn_threshold_tokens") {
		t.Errorf("negative turn threshold must be rejected, got %v", err)
	}
}
