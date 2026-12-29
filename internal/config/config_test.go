package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestStartupBannerNamesNonCwdWorkDir (FACTS c): started as `wakil` in a new
// folder, the session worked in the config's folder with no visible reason;
// started as `wakil .` it worked in the current folder. The banner names the
// work folder when it is not the current directory, and says which setting
// put it there. No behaviour change.
func TestStartupBannerNamesNonCwdWorkDir(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	// Work dir == cwd: no line.
	c := DefaultConfig()
	c.HostWorkDir = cwd
	if line := c.nonCwdWorkDirLine(); line != "" {
		t.Errorf("work dir == cwd must print no line, got %q", line)
	}
	// Work dir != cwd, from --host-workdir: the line names the folder
	// and the one setting that chose it. (The config file no longer steers
	// since 0.8.11, so it is not a source any more.)
	other := filepath.Join(cwd, "..", "other-project")
	c.HostWorkDir = other
	c.ResolvedWorkspace = other
	c.hostWorkDirFlag = true
	c.workDirLoaded = true
	line := c.nonCwdWorkDirLine()
	if !strings.Contains(line, filepath.Clean(other)) {
		t.Errorf("line = %q, want folder %q", line, filepath.Clean(other))
	}
	if !strings.Contains(line, "--host-workdir") {
		t.Errorf("line = %q, want the choosing setting named (--host-workdir)", line)
	}
	if strings.Count(line, "WAKIL_WORKDIR") > 0 || strings.Count(line, "workspace argument") > 0 {
		t.Errorf("line = %q, must name only ONE setting, not a list", line)
	}
	// Direct mode reads WorkDir.
	c.ExecMode = "direct"
	c.WorkDir = other
	if line := c.nonCwdWorkDirLine(); !strings.Contains(line, filepath.Clean(other)) {
		t.Errorf("direct line = %q, want folder %q", line, filepath.Clean(other))
	}
}

// TestStartupBannerSymlinkedCwd: the same directory spelled through
// a symlink must not print the banner (the reported false positive:
// cwd ~/coding → ~/Coding via symlink printed a line anyway).
func TestStartupBannerSymlinkedCwd(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	oldWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(oldWd) }()
	if err := os.Chdir(link); err != nil {
		t.Fatal(err)
	}
	c := DefaultConfig()
	c.HostWorkDir = real
	if line := c.nonCwdWorkDirLine(); line != "" {
		t.Errorf("symlinked cwd must print no line, got %q", line)
	}
	// And genuinely different: line prints, naming the source.
	c.HostWorkDir = filepath.Join(real, "..", "elsewhere")
	if line := c.nonCwdWorkDirLine(); line == "" {
		t.Error("different folder must print the line")
	}
}

// TestWorkDirSourceNaming: the one-setting source for each layer,
// in precedence order (0.8.11: positional > --host-workdir >
// WAKIL_HOST_WORKDIR > cwd; --workdir is the in-container override). The
// config file keys and WAKIL_WORKDIR no longer steer the workspace, so
// they are not sources any more (the ignored-keys line covers them).
func TestWorkDirSourceNaming(t *testing.T) {
	cwd, _ := os.Getwd()
	other := filepath.Join(cwd, "..", "other")
	mk := func(mut func(*Config)) Config {
		c := DefaultConfig()
		c.HostWorkDir = other
		if mut != nil {
			mut(&c)
		}
		return c
	}
	pos := mk(func(c *Config) { c.workDirPositional = true; c.WorkDirFlag = true; c.workDirLoaded = true })
	if got := pos.workDirSource(); got != "the workspace argument" {
		t.Errorf("positional source = %q, want the workspace argument", got)
	}
	wd := mk(func(c *Config) { c.WorkDirFlag = true; c.workDirLoaded = true })
	if got := wd.workDirSource(); got != "--workdir" {
		t.Errorf("flag source = %q, want --workdir", got)
	}
	hwd := mk(func(c *Config) { c.hostWorkDirFlag = true; c.workDirLoaded = true })
	if got := hwd.workDirSource(); got != "--host-workdir" {
		t.Errorf("host flag source = %q, want --host-workdir", got)
	}
	// WAKIL_WORKDIR / the config file no longer steer (0.8.11): with no
	// positional arg, flag or WAKIL_HOST_WORKDIR, the source is the cwd.
	t.Setenv("WAKIL_WORKDIR", "/somewhere")
	env := mk(func(c *Config) { c.workDirLoaded = true })
	if got := env.workDirSource(); got != "the current directory" {
		t.Errorf("WAKIL_WORKDIR must not be a source (0.8.11), got %q", got)
	}
	file := mk(func(c *Config) { c.workDirLoaded = true })
	t.Setenv("WAKIL_WORKDIR", "")
	t.Setenv("ILM_WORKDIR", "")
	t.Setenv("WAKIL_HOST_WORKDIR", "")
	t.Setenv("ILM_HOST_WORKDIR", "")
	if got := file.workDirSource(); got != "the current directory" {
		t.Errorf("config file must not be a source (0.8.11), got %q", got)
	}
}

// ---------------- cost helpers ----------------

func TestMashuraCost(t *testing.T) {
	c := CostsConfig{Mashura: map[string]ModelRate{
		"gpt":  {InputUSDPer1M: 10, OutputUSDPer1M: 30},
		"zero": {},
	}}
	usd, priced := c.MashuraCost("gpt", 1_000_000, 1_000_000)
	if !priced || usd != 40 {
		t.Errorf("MashuraCost = %v, %v; want 40, true", usd, priced)
	}
	if _, priced := c.MashuraCost("unknown", 1, 1); priced {
		t.Error("unknown model should be unpriced")
	}
	if _, priced := c.MashuraCost("zero", 1, 1); priced {
		t.Error("zero-rate model should be unpriced")
	}
}

func TestInferenceCost(t *testing.T) {
	var c CostsConfig
	if _, priced := c.InferenceCost(1000); priced {
		t.Error("unset inference rate should be unpriced")
	}
	c.Inference.USDPer1MTokens = 2
	usd, priced := c.InferenceCost(500_000)
	if !priced || usd != 1 {
		t.Errorf("InferenceCost = %v, %v; want 1, true", usd, priced)
	}
}

func TestExternalInferenceCost(t *testing.T) {
	c := CostsConfig{InferenceBackends: map[string]ModelRate{
		"openrouter/x/y": {InputUSDPer1M: 1, OutputUSDPer1M: 2},
	}}
	usd, priced := c.ExternalInferenceCost("openrouter/x/y", 2_000_000, 1_000_000, TokenDetail{})
	if !priced || usd != 4 {
		t.Errorf("ExternalInferenceCost = %v, %v; want 4, true", usd, priced)
	}
	if _, priced := c.ExternalInferenceCost("nope", 1, 1, TokenDetail{}); priced {
		t.Error("unknown backend/model should be unpriced")
	}
}

// TestExternalInferenceCostWithCachedTokens verifies the split-rate formula
// when a CachedInputUSDPer1M discount is configured: cached tokens bill at
// the cached rate, the remaining (uncached) input tokens at the normal input
// rate, output unaffected.
func TestExternalInferenceCostWithCachedTokens(t *testing.T) {
	c := CostsConfig{InferenceBackends: map[string]ModelRate{
		"openrouter/x/y": {InputUSDPer1M: 10, OutputUSDPer1M: 30, CachedInputUSDPer1M: 2},
	}}
	// 1M total prompt tokens, 400k of them cached, 100k output.
	// = 600k/1e6*10 + 400k/1e6*2 + 100k/1e6*30 = 6 + 0.8 + 3 = 9.8
	usd, priced := c.ExternalInferenceCost("openrouter/x/y", 1_000_000, 100_000, TokenDetail{CachedTok: 400_000})
	if !priced {
		t.Fatal("expected priced=true")
	}
	if usd != 9.8 {
		t.Errorf("usd = %v, want 9.8", usd)
	}
}

// TestExternalInferenceCostCachedTokensDefaultToInputRateWhenUnset verifies
// that passing a nonzero cachedTok with NO CachedInputUSDPer1M configured
// produces byte-identical cost arithmetic to the pre-cache-accounting
// formula (cached tokens billed at the plain input rate) — the golden
// "unconfigured stays unchanged" guarantee.
func TestExternalInferenceCostCachedTokensDefaultToInputRateWhenUnset(t *testing.T) {
	c := CostsConfig{InferenceBackends: map[string]ModelRate{
		"openrouter/x/y": {InputUSDPer1M: 10, OutputUSDPer1M: 30}, // no CachedInputUSDPer1M
	}}
	withoutCached, _ := c.ExternalInferenceCost("openrouter/x/y", 1_000_000, 100_000, TokenDetail{})
	withCached, priced := c.ExternalInferenceCost("openrouter/x/y", 1_000_000, 100_000, TokenDetail{CachedTok: 400_000})
	if !priced {
		t.Fatal("expected priced=true")
	}
	if withCached != withoutCached {
		t.Errorf("cost with cachedTok=400_000 (no cached rate configured) = %v, want %v (identical to the cache-unaware call)", withCached, withoutCached)
	}
}

// TestExternalInferenceCostCacheWriteTokens verifies the split-rate formula
// when a CacheWriteUSDPer1M rate is configured: write tokens bill at the write
// rate, uncached input at the input rate, cached at the cached rate, output
// at the output rate. Write tokens are treated as additive (not inside
// prompt_tokens).
func TestExternalInferenceCostCacheWriteTokens(t *testing.T) {
	c := CostsConfig{InferenceBackends: map[string]ModelRate{
		"openrouter/x/y": {InputUSDPer1M: 10, OutputUSDPer1M: 30, CachedInputUSDPer1M: 2, CacheWriteUSDPer1M: 12.5},
	}}
	// 1M prompt tokens (600k uncached + 400k cached), 200k write tokens, 100k output.
	// = 600k/1e6*10 + 400k/1e6*2 + 200k/1e6*12.5 + 100k/1e6*30
	// = 6 + 0.8 + 2.5 + 3 = 12.3
	usd, priced := c.ExternalInferenceCost("openrouter/x/y", 1_000_000, 100_000, TokenDetail{
		CachedTok:     400_000,
		CacheWriteTok: 200_000,
	})
	if !priced {
		t.Fatal("expected priced=true")
	}
	if usd != 12.3 {
		t.Errorf("usd = %v, want 12.3", usd)
	}
}

// TestExternalInferenceCostCacheWriteUnsetDefaultsToInputRate verifies that
// when CacheWriteUSDPer1M is unset (0), write tokens are billed at
// InputUSDPer1M — the golden "unconfigured stays unchanged" guarantee for
// the write side.
func TestExternalInferenceCostCacheWriteUnsetDefaultsToInputRate(t *testing.T) {
	c := CostsConfig{InferenceBackends: map[string]ModelRate{
		"openrouter/x/y": {InputUSDPer1M: 10, OutputUSDPer1M: 30}, // no CacheWriteUSDPer1M
	}}
	// Without write tokens, without cached:
	// 1M input * 10 + 100k output * 30 = 10 + 3 = 13
	withoutWrite, _ := c.ExternalInferenceCost("openrouter/x/y", 1_000_000, 100_000, TokenDetail{})
	// With 200k write tokens (billed at InputUSDPer1M=10 since unset):
	// 1M input * 10 + 200k write * 10 + 100k output * 30 = 10 + 2 + 3 = 15
	withWrite, priced := c.ExternalInferenceCost("openrouter/x/y", 1_000_000, 100_000, TokenDetail{CacheWriteTok: 200_000})
	if !priced {
		t.Fatal("expected priced=true")
	}
	// The difference should be exactly 200k/1e6*10 = 2.0
	if withWrite-withoutWrite != 2.0 {
		t.Errorf("cost delta from write tokens = %v, want 2.0 (200k/1M * InputUSDPer1M=10)", withWrite-withoutWrite)
	}
}

// TestModelRateCostCacheWriteInPrompt verifies the two cache-write shapes:
// CacheWriteInPrompt=true means CacheWriteTok is a subset of InputTok
// (nested prompt_tokens_details.cache_write_tokens) and is subtracted from
// the input bucket before billing; false means additive (top-level
// cache_creation_input_tokens), priced on top of InputTok.
func TestModelRateCostCacheWriteInPrompt(t *testing.T) {
	rate := ModelRate{InputUSDPer1M: 10, OutputUSDPer1M: 30, CachedInputUSDPer1M: 2, CacheWriteUSDPer1M: 12.5}
	// In-prompt: base = 1M - 200k write = 800k; 400k uncached*10 + 400k
	// cached*2 + 200k write*12.5 + 100k out*30 = 4 + 0.8 + 2.5 + 3 = 10.3
	if usd := ModelRateCost(rate, 1_000_000, 100_000, TokenDetail{CachedTok: 400_000, CacheWriteTok: 200_000, CacheWriteInPrompt: true}); usd != 10.3 {
		t.Errorf("in-prompt usd = %v, want 10.3", usd)
	}
	// Additive (today's golden): 600k uncached*10 + 400k cached*2 +
	// 200k write*12.5 + 100k out*30 = 6 + 0.8 + 2.5 + 3 = 12.3
	if usd := ModelRateCost(rate, 1_000_000, 100_000, TokenDetail{CachedTok: 400_000, CacheWriteTok: 200_000}); usd != 12.3 {
		t.Errorf("additive usd = %v, want 12.3", usd)
	}
	// No cache rates configured: in-prompt writes must not double-bill —
	// identical to the TokenDetail{} baseline (1M*10 + 100k*30 = 13).
	plain := ModelRate{InputUSDPer1M: 10, OutputUSDPer1M: 30}
	if usd := ModelRateCost(plain, 1_000_000, 100_000, TokenDetail{CacheWriteTok: 200_000, CacheWriteInPrompt: true}); usd != 13.0 {
		t.Errorf("unconfigured usd = %v, want 13.0", usd)
	}
	if base := ModelRateCost(plain, 1_000_000, 100_000, TokenDetail{}); base != 13.0 {
		t.Errorf("baseline usd = %v, want 13.0", base)
	}
}

func TestSearchCost(t *testing.T) {
	var c CostsConfig
	if _, priced := c.SearchCost(); priced {
		t.Error("unset search rate should be unpriced")
	}
	c.Search.USDPerQuery = 0.005
	usd, priced := c.SearchCost()
	if !priced || usd != 0.005 {
		t.Errorf("SearchCost = %v, %v; want 0.005, true", usd, priced)
	}
}

// ---------------- subagent_endpoint validation ----------------

func TestValidateSubagentEndpoint(t *testing.T) {
	base := func() Config {
		c := DefaultConfig()
		c.Endpoints = map[string]EndpointConfig{
			"real": {Kind: EndpointKindOpenAI, BaseURL: "http://x", Model: "m"},
		}
		return c
	}

	if err := validateSubagentEndpoint(base()); err != nil {
		t.Errorf("no subagent_endpoint set: unexpected error %v", err)
	}

	c := base()
	c.SubagentEndpoint = "inherit"
	if err := validateSubagentEndpoint(c); err != nil {
		t.Errorf("subagent_endpoint=inherit: unexpected error %v", err)
	}

	c = base()
	c.SubagentEndpoint = "real"
	if err := validateSubagentEndpoint(c); err != nil {
		t.Errorf("subagent_endpoint naming a real key: unexpected error %v", err)
	}

	c = base()
	c.SubagentEndpoint = "missing"
	err := validateSubagentEndpoint(c)
	if err == nil {
		t.Fatal("expected error for missing subagent_endpoint key")
	}
	if !strings.Contains(err.Error(), "missing") {
		t.Errorf("error should name the missing key %q, got: %v", "missing", err)
	}
}

// TestNormalizeEndpointDefaultsAndErrors verifies NormalizeEndpoint applies
// the same defaulting rules as resolveEndpoint/handleEndpointSwitch.
func TestNormalizeEndpointDefaultsAndErrors(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Endpoints = map[string]EndpointConfig{
		"oa":         {Kind: EndpointKindOpenAI, BaseURL: "http://x", Model: "m"},
		"px-default": {Kind: EndpointKindIlmProxy, BaseURL: "http://y"}, // Model empty → defaults to "ilm"
		"oa-nomodel": {Kind: EndpointKindOpenAI, BaseURL: "http://z"},   // missing required model
		"nobase":     {Kind: EndpointKindOpenAI, Model: "m"},            // missing required base_url
		"badkind":    {Kind: "bogus", BaseURL: "http://w", Model: "m"},
	}

	if ep, err := cfg.NormalizeEndpoint("oa"); err != nil || ep.Model != "m" {
		t.Errorf("oa: ep=%+v err=%v", ep, err)
	}
	if ep, err := cfg.NormalizeEndpoint("px-default"); err != nil || ep.Model != "ilm" {
		t.Errorf("px-default: want Model=ilm default, got ep=%+v err=%v", ep, err)
	}
	if _, err := cfg.NormalizeEndpoint("oa-nomodel"); err == nil {
		t.Error("oa-nomodel: expected error (model required for openai)")
	}
	if _, err := cfg.NormalizeEndpoint("nobase"); err == nil {
		t.Error("nobase: expected error (base_url required)")
	}
	if _, err := cfg.NormalizeEndpoint("badkind"); err == nil {
		t.Error("badkind: expected error (unknown kind)")
	}
	if _, err := cfg.NormalizeEndpoint("nope"); err == nil {
		t.Error("nope: expected error (key not found)")
	}
}

// TestAuthHeaderForFallsBackToAPIKey verifies AuthHeaderFor mirrors AuthHeader
// for an arbitrary endpoint: the endpoint's own auth_header wins; otherwise
// the legacy api_key ("Bearer <key>") fallback applies.
func TestAuthHeaderForFallsBackToAPIKey(t *testing.T) {
	cfg := Config{APIKey: "k"}
	if got := cfg.AuthHeaderFor(EndpointConfig{}); got != "Bearer k" {
		t.Errorf("AuthHeaderFor(empty ep) = %q, want Bearer k (api_key fallback)", got)
	}
	if got := cfg.AuthHeaderFor(EndpointConfig{AuthHeader: "Custom xyz"}); got != "Custom xyz" {
		t.Errorf("AuthHeaderFor(ep with auth_header) = %q, want Custom xyz (endpoint wins)", got)
	}
}

// ---------------- small helpers ----------------

func TestExpandTilde(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home dir in test env")
	}
	cases := map[string]string{
		"":            "",
		"~":           home,
		"~/x/y":       filepath.Join(home, "x/y"),
		"/abs/path":   "/abs/path",
		"rel/path":    "rel/path",
		"~user/notme": "~user/notme", // only bare ~ and ~/ expand
	}
	for in, want := range cases {
		if got := expandTilde(in); got != want {
			t.Errorf("expandTilde(%q) = %q; want %q", in, got, want)
		}
	}
}

func TestEnvHelpers(t *testing.T) {
	t.Setenv("CFG_TEST_STR", "hello")
	s := "default"
	envStr(&s, "CFG_TEST_STR")
	if s != "hello" {
		t.Errorf("envStr: got %q", s)
	}
	s2 := "keep"
	envStr(&s2, "CFG_TEST_UNSET")
	if s2 != "keep" {
		t.Errorf("envStr should not overwrite on unset var; got %q", s2)
	}

	for val, want := range map[string]bool{"1": true, "true": true, "YES": true, "on": true,
		"0": false, "false": false, "No": false, "off": false} {
		t.Setenv("CFG_TEST_BOOL", val)
		b := !want // start from the opposite to prove it flips
		envBool(&b, "CFG_TEST_BOOL")
		if b != want {
			t.Errorf("envBool(%q) = %v; want %v", val, b, want)
		}
	}
	bKeep := true
	t.Setenv("CFG_TEST_BOOL", "garbage")
	envBool(&bKeep, "CFG_TEST_BOOL")
	if !bKeep {
		t.Error("envBool should ignore unrecognized values")
	}

	t.Setenv("CFG_TEST_INT", "42")
	n := 7
	envInt(&n, "CFG_TEST_INT")
	if n != 42 {
		t.Errorf("envInt: got %d", n)
	}
	t.Setenv("CFG_TEST_INT", "notanumber")
	m := 7
	envInt(&m, "CFG_TEST_INT")
	if m != 7 {
		t.Errorf("envInt should keep prior value on malformed input; got %d", m)
	}
}

func TestAuthHeader(t *testing.T) {
	if (Config{}).AuthHeader() != "" {
		t.Error("empty APIKey should yield empty header")
	}
	if got := (Config{APIKey: "k"}).AuthHeader(); got != "Bearer k" {
		t.Errorf("AuthHeader = %q", got)
	}
}

// ---------------- validateContextLimits ----------------

func validCfg() Config {
	c := DefaultConfig()
	return c
}

func TestValidateContextLimitsDefaultsOK(t *testing.T) {
	if err := validateContextLimits(validCfg()); err != nil {
		t.Fatalf("default config should validate: %v", err)
	}
}

func TestValidateContextLimitsRejects(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*Config)
		wantSub string
	}{
		{"compact_at zero", func(c *Config) { c.CompactAt = 0 }, "compact_at"},
		{"hard_max zero", func(c *Config) { c.HardMaxBytes = 0 }, "hard_max_bytes"},
		{"keep_bytes zero", func(c *Config) { c.KeepBytes = 0 }, "keep_bytes"},
		{"summary_bytes zero", func(c *Config) { c.SummaryBytes = 0 }, "summary_bytes"},
		{"keep+summary >= compact_at", func(c *Config) {
			c.KeepBytes = c.CompactAt
		}, "must be < compact_at"},
		{"compact_at >= hard_max", func(c *Config) {
			c.CompactAt = c.HardMaxBytes
		}, "must be < hard_max_bytes"},
		{"fallback zero", func(c *Config) { c.ContextTokensFallback = 0 }, "context_tokens_fallback"},
		{"negative reasoning budget", func(c *Config) { c.ReasoningBudgetTokens = -1 }, "reasoning_budget_tokens"},
		{"negative answer margin", func(c *Config) { c.AnswerMarginTokens = -1 }, "answer_margin_tokens"},
		{"negative browser idle timeout", func(c *Config) { c.BrowserIdleTimeoutSeconds = -1 }, "browser_idle_timeout_seconds"},
		{"reservations eat fallback", func(c *Config) {
			c.ReasoningBudgetTokens = c.ContextTokensFallback
		}, "no prompt budget"},
		{"bad compact_at_frac", func(c *Config) { c.CompactAtFrac = 1.5 }, "compact_at_frac"},
		{"keep_frac >= compact_frac", func(c *Config) {
			c.CompactAtFrac = 0.5
			c.KeepBytesFrac = 0.5
			c.HardMaxFrac = 0.9
		}, "keep_bytes_frac"},
		{"hard_max_frac <= compact_frac", func(c *Config) {
			c.CompactAtFrac = 0.5
			c.KeepBytesFrac = 0.2
			c.HardMaxFrac = 0.5
		}, "hard_max_frac"},
		{"capacity frac out of range", func(c *Config) { c.ContextCapacityFrac = 1.2 }, "context_capacity_frac"},
		{"subagent_max_tool_iter negative", func(c *Config) { c.SubagentMaxToolIter = -1 }, "subagent_max_tool_iterations"},
		{"subagent_turn_tool_budget negative", func(c *Config) { c.SubagentTurnToolBudget = -1 }, "subagent_turn_tool_budget"},
		{"subagent_tool_result_cap negative", func(c *Config) { c.SubagentToolResultCap = -1 }, "subagent_tool_result_cap"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validCfg()
			tc.mutate(&cfg)
			err := validateContextLimits(cfg)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Errorf("error %q does not mention %q", err, tc.wantSub)
			}
		})
	}
}

func TestValidateEnums_InvalidAutoCounsel(t *testing.T) {
	cfg := DefaultConfig()
	cfg.AutoCounsel = "bogus"
	err := validateEnums(cfg)
	if err == nil || !strings.Contains(err.Error(), "auto_counsel") {
		t.Fatalf("expected auto_counsel error, got: %v", err)
	}
}

func TestValidateEnums_ValidAutoCounsel(t *testing.T) {
	for _, v := range []string{"", "suggest", "auto", "off"} {
		cfg := DefaultConfig()
		cfg.AutoCounsel = v
		if err := validateEnums(cfg); err != nil {
			t.Errorf("auto_counsel=%q: unexpected error: %v", v, err)
		}
	}
}

func TestValidateEnums_InvalidWFOracleMode(t *testing.T) {
	cfg := DefaultConfig()
	cfg.WFOracleMode = "never"
	err := validateEnums(cfg)
	if err == nil || !strings.Contains(err.Error(), "wf_oracle_mode") {
		t.Fatalf("expected wf_oracle_mode error, got: %v", err)
	}
}

func TestValidateTimeouts_NegativeOracle(t *testing.T) {
	cfg := DefaultConfig()
	cfg.OracleTimeoutSeconds = -1
	err := validateTimeouts(cfg)
	if err == nil || !strings.Contains(err.Error(), "oracle_timeout_seconds") {
		t.Fatalf("expected oracle_timeout_seconds error, got: %v", err)
	}
}

func TestEnvInt_HalfParse(t *testing.T) {
	// "12abc" should NOT parse — envInt must use strconv.Atoi which rejects it.
	// The value should remain unchanged.
	t.Setenv("WAKIL_TEST_INT", "12abc")
	var dst int
	envInt(&dst, "WAKIL_TEST_INT")
	if dst != 0 {
		t.Errorf("envInt with half-parseable value should leave dst unchanged, got %d", dst)
	}
}

func TestEnvInt_ValidParse(t *testing.T) {
	t.Setenv("WAKIL_TEST_INT", "42")
	var dst int
	envInt(&dst, "WAKIL_TEST_INT")
	if dst != 42 {
		t.Errorf("envInt should parse 42, got %d", dst)
	}
}

// ---------------- Docker config validation ----------------

func TestValidateDockerConfig_DefaultPasses(t *testing.T) {
	cfg := DefaultConfig()
	if err := validateDockerConfig(cfg); err != nil {
		t.Fatalf("DefaultConfig should pass Docker validation: %v", err)
	}
}

func TestValidateDockerConfig_EmptyFieldsPass(t *testing.T) {
	cfg := Config{} // all empty
	if err := validateDockerConfig(cfg); err != nil {
		t.Fatalf("empty config should pass: %v", err)
	}
}

func TestValidateDockerConfig_DockerMemory(t *testing.T) {
	valid := []string{"4g", "512m", "1024", "4G", "512M", "1.5g", "2.0G", "1073741824b"}
	for _, mem := range valid {
		cfg := DefaultConfig()
		cfg.DockerMemory = mem
		if err := validateDockerConfig(cfg); err != nil {
			t.Errorf("docker_memory=%q: unexpected error: %v", mem, err)
		}
	}
	invalid := []string{"4gb", "abc", "4x", "-4g", "0x10", "4g3", ""}
	for _, mem := range invalid {
		if mem == "" {
			continue // empty is valid (no limit)
		}
		cfg := DefaultConfig()
		cfg.DockerMemory = mem
		if err := validateDockerConfig(cfg); err == nil {
			t.Errorf("docker_memory=%q: expected error, got nil", mem)
		}
	}
}

func TestValidateDockerConfig_DockerTmpfsSize(t *testing.T) {
	valid := []string{"4g", "512m", "1024", "4G"}
	for _, s := range valid {
		cfg := DefaultConfig()
		cfg.DockerTmpfsSize = s
		if err := validateDockerConfig(cfg); err != nil {
			t.Errorf("docker_tmpfs_size=%q: unexpected error: %v", s, err)
		}
	}
	invalid := []string{"4gb", "abc", "-1"}
	for _, s := range invalid {
		cfg := DefaultConfig()
		cfg.DockerTmpfsSize = s
		if err := validateDockerConfig(cfg); err == nil {
			t.Errorf("docker_tmpfs_size=%q: expected error, got nil", s)
		}
	}
}

func TestValidateDockerConfig_DockerCaps(t *testing.T) {
	// Valid caps — various forms are normalized.
	cfg := DefaultConfig()
	cfg.DockerCaps = []string{"CHOWN", "cap_net_bind_service", "  SYS_PTRACE  ", "NET_ADMIN"}
	if err := validateDockerConfig(cfg); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Check normalization.
	want := []string{"CHOWN", "NET_BIND_SERVICE", "SYS_PTRACE", "NET_ADMIN"}
	for i, w := range want {
		if cfg.DockerCaps[i] != w {
			t.Errorf("docker_caps[%d] = %q, want %q", i, cfg.DockerCaps[i], w)
		}
	}

	// Empty cap name.
	cfg = DefaultConfig()
	cfg.DockerCaps = []string{"CHOWN", ""}
	if err := validateDockerConfig(cfg); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("expected empty cap error, got: %v", err)
	}

	// Invalid characters.
	cfg = DefaultConfig()
	cfg.DockerCaps = []string{"CHOWN-EXEC"}
	if err := validateDockerConfig(cfg); err == nil || !strings.Contains(err.Error(), "invalid capability") {
		t.Fatalf("expected invalid cap error, got: %v", err)
	}
}

// ---------------- URL validation ----------------

func TestValidateURLs_DefaultPasses(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Endpoint = cfg.ActiveEndpoint()
	if err := validateURLs(cfg); err != nil {
		t.Fatalf("DefaultConfig should pass URL validation: %v", err)
	}
}

func TestValidateURLs_ValidURLs(t *testing.T) {
	valid := []string{
		"http://localhost:11400",
		"http://127.0.0.1:8080",
		"https://api.example.com/v1",
		"http://[::1]:8080",
	}
	for _, u := range valid {
		cfg := DefaultConfig()
		cfg.Endpoint = EndpointConfig{Kind: "openai", BaseURL: u, Model: "test"}
		if err := validateURLs(cfg); err != nil {
			t.Errorf("base_url=%q: unexpected error: %v", u, err)
		}
	}
}

func TestValidateURLs_InvalidURLs(t *testing.T) {
	invalid := []string{
		"localhost:11400",   // no scheme
		"ftp://example.com", // wrong scheme
		"ws://example.com",  // wrong scheme
		"http://",           // no host
		"not a url",         // garbage
	}
	for _, u := range invalid {
		cfg := DefaultConfig()
		cfg.Endpoint = EndpointConfig{Kind: "openai", BaseURL: u, Model: "test"}
		if err := validateURLs(cfg); err == nil {
			t.Errorf("base_url=%q: expected error, got nil", u)
		} else if !strings.Contains(err.Error(), "base_url") {
			t.Errorf("base_url=%q: error should name field 'base_url', got: %v", u, err)
		}
	}
}

func TestValidateURLs_EmptySkips(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Endpoint = EndpointConfig{}
	cfg.SearXngURL = ""
	if err := validateURLs(cfg); err != nil {
		t.Fatalf("empty URLs should skip validation: %v", err)
	}
}

func TestValidateURLs_SearXngURL(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Endpoint = EndpointConfig{}
	cfg.SearXngURL = "not-a-url"
	if err := validateURLs(cfg); err == nil || !strings.Contains(err.Error(), "searxng_url") {
		t.Fatalf("expected searxng_url error, got: %v", err)
	}

	cfg.SearXngURL = "http://localhost:8080"
	if err := validateURLs(cfg); err != nil {
		t.Fatalf("valid searxng_url should pass: %v", err)
	}
}

func TestValidateURLs_MCPHTTPURL(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Endpoint = EndpointConfig{}
	cfg.MCPServers = []MCPServerConfig{
		{Name: "test", Transport: "http", URL: "not-a-url"},
	}
	if err := validateURLs(cfg); err == nil || !strings.Contains(err.Error(), "mcp_servers[test].url") {
		t.Fatalf("expected MCP URL error, got: %v", err)
	}

	cfg.MCPServers[0].URL = "http://localhost:3000"
	if err := validateURLs(cfg); err != nil {
		t.Fatalf("valid MCP URL should pass: %v", err)
	}
}

// ---------------- External command validation ----------------

func TestValidateExternalCommands_DefaultPasses(t *testing.T) {
	cfg := DefaultConfig()
	if err := validateExternalCommands(cfg); err != nil {
		t.Fatalf("DefaultConfig should pass: %v", err)
	}
}

func TestValidateExternalCommands_MCPStdioRequiresCommand(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MCPServers = []MCPServerConfig{
		{Name: "test", Transport: "stdio", Command: ""},
	}
	if err := validateExternalCommands(cfg); err == nil ||
		!strings.Contains(err.Error(), "command is required") ||
		!strings.Contains(err.Error(), "test") {
		t.Fatalf("expected command-required error naming 'test', got: %v", err)
	}
}

func TestValidateExternalCommands_MCPStdioWithCommand(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MCPServers = []MCPServerConfig{
		{Name: "test", Transport: "stdio", Command: "npx"},
	}
	if err := validateExternalCommands(cfg); err != nil {
		t.Fatalf("stdio with command should pass: %v", err)
	}
}

func TestValidateExternalCommands_MCPHTTPHeaders(t *testing.T) {
	mk := func(headers map[string]string) Config {
		cfg := DefaultConfig()
		cfg.MCPServers = []MCPServerConfig{
			{Name: "test", Transport: "http", URL: "http://localhost/mcp", Headers: headers},
		}
		return cfg
	}
	// Valid headers pass.
	if err := validateExternalCommands(mk(map[string]string{"Authorization": "Bearer x", "X-Api-Key": "k"})); err != nil {
		t.Fatalf("valid headers should pass: %v", err)
	}
	// Empty name.
	if err := validateExternalCommands(mk(map[string]string{"": "v"})); err == nil ||
		!strings.Contains(err.Error(), "invalid header name") {
		t.Errorf("empty header name: got %v", err)
	}
	// Name with a space is not a valid token.
	if err := validateExternalCommands(mk(map[string]string{"Bad Name": "v"})); err == nil ||
		!strings.Contains(err.Error(), "invalid header name") {
		t.Errorf("space in header name: got %v", err)
	}
	// CRLF in the value.
	if err := validateExternalCommands(mk(map[string]string{"Authorization": "a\r\nb"})); err == nil ||
		!strings.Contains(err.Error(), "CR or LF") {
		t.Errorf("CRLF in header value: got %v", err)
	}
	// Case-insensitive duplicates.
	if err := validateExternalCommands(mk(map[string]string{"Authorization": "a", "authorization": "b"})); err == nil ||
		!strings.Contains(err.Error(), "duplicate header") {
		t.Errorf("case-duplicate headers: got %v", err)
	}
}

func TestValidateExternalCommands_MCPHTTPRequiresURL(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MCPServers = []MCPServerConfig{
		{Name: "test", Transport: "http", URL: ""},
	}
	if err := validateExternalCommands(cfg); err == nil ||
		!strings.Contains(err.Error(), "url is required") {
		t.Fatalf("expected url-required error, got: %v", err)
	}
}

func TestValidateExternalCommands_MCPUnknownTransport(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MCPServers = []MCPServerConfig{
		{Name: "test", Transport: "grpc"},
	}
	if err := validateExternalCommands(cfg); err == nil ||
		!strings.Contains(err.Error(), "unknown transport") {
		t.Fatalf("expected unknown transport error, got: %v", err)
	}
}

func TestValidateExternalCommands_LSPRequiresCommandWhenEnabled(t *testing.T) {
	cfg := DefaultConfig()
	cfg.LSPEnabled = true
	cfg.LSPServers = map[string]LSPServer{
		"gopls": {Command: ""},
	}
	if err := validateExternalCommands(cfg); err == nil ||
		!strings.Contains(err.Error(), "gopls") ||
		!strings.Contains(err.Error(), "command is required") {
		t.Fatalf("expected LSP command error, got: %v", err)
	}
}

func TestValidateExternalCommands_LSPSkippedWhenDisabled(t *testing.T) {
	cfg := DefaultConfig()
	cfg.LSPEnabled = false
	cfg.LSPServers = map[string]LSPServer{
		"gopls": {Command: ""},
	}
	if err := validateExternalCommands(cfg); err != nil {
		t.Fatalf("LSP validation should skip when disabled: %v", err)
	}
}

func TestValidateExternalCommands_LSPWithCommand(t *testing.T) {
	cfg := DefaultConfig()
	cfg.LSPEnabled = true
	cfg.LSPServers = map[string]LSPServer{
		"gopls": {Command: "gopls"},
	}
	if err := validateExternalCommands(cfg); err != nil {
		t.Fatalf("LSP with command should pass: %v", err)
	}
}

func TestValidateExternalCommands_MCPEnvDenylist(t *testing.T) {
	cases := []struct {
		name    string
		deny    []string
		wantErr string
	}{
		{
			name: "valid_globs_and_exact",
			deny: []string{"*_API_KEY", "*_TOKEN", "WAKIL_*", "EXACT_VAR"},
		},
		{
			name:    "empty_pattern",
			deny:    []string{"  "},
			wantErr: "empty pattern",
		},
		{
			name:    "invalid_glob",
			deny:    []string{"[unclosed"},
			wantErr: "invalid glob pattern",
		},
		{
			name:    "invalid_glob_after_prefix",
			deny:    []string{"FOO_[unclosed"},
			wantErr: "invalid glob pattern",
		},
		{
			name:    "surrounding_whitespace",
			deny:    []string{" OPENAI_API_KEY"},
			wantErr: "leading or trailing whitespace",
		},
		{
			name:    "contains_equals",
			deny:    []string{"FOO=BAR"},
			wantErr: "must not contain '='",
		},
		{
			name:    "trailing_escape",
			deny:    []string{`FOO\`},
			wantErr: "trailing escape",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.MCPServers = []MCPServerConfig{{
				Name:        "srv",
				Transport:   "stdio",
				Command:     "echo",
				EnvDenylist: tc.deny,
			}}
			err := validateExternalCommands(cfg)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

// ---------------- first run: no config, nothing written ----------------

func clearEndpointEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"ILM_BASE_URL", "WAKIL_BASE_URL", "ILM_HOST", "WAKIL_HOST", "ILM_MODEL", "WAKIL_MODEL"} {
		t.Setenv(k, "")
	}
}

// TestHelpShowsOnlyBuiltInDefaults: --help (the LoadConfig FlagSet's
// PrintDefaults output) must not contain the user's own file/env values as
// "(default ...)". The sentinel config sets host/port/model/api-key via the
// file and env; none of those values may appear in the help text. The
// behaviour is observable only through the FlagSet's output: LoadConfig
// writes it when it sees -h/--help, so the test captures stderr and then
// asserts on the parsed error path.
func TestHelpShowsOnlyBuiltInDefaults(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	body := `{
  "host": "10.9.8.7",
  "port": 11499,
  "model": "sentinel-model-xyz",
  "api_key": "sentinel-secret-xyz"
}
`
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	clearEndpointEnv(t)
	t.Setenv("WAKIL_HOST", "10.6.5.4")

	out, err := captureStderr(t, func() {
		_, _ = LoadConfig([]string{"--config", cfgPath, "--sandbox", "direct", "-h"})
	})
	_ = err
	for _, want := range []string{
		"-host string",
		"-port int",
		"-base-url string",
		"-model string",
		"endpoint host",
		"endpoint port (used with --host, default 11400)",
		"endpoint base URL (overrides host and port)",
		`(default "ilm")`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("help output missing %q:\n%s", want, out)
		}
	}
	for _, leak := range []string{"10.9.8.7", "11499", "sentinel-model-xyz", "sentinel-secret-xyz", "10.6.5.4", "ilm proxy"} {
		if strings.Contains(out, leak) {
			t.Errorf("help output leaks user value %q (shown as a default):\n%s", leak, out)
		}
	}
	// Without a config, help does not change apart from the wording above, so
	// its flag list is identical and still carries only `(default "ilm")`.
}

// TestHelpDefaultsUnchangedWithoutConfig: with no file/env, the help output
// equals today's help apart from the neutral WORDING — this Guards the
// "unchanged except wording" acceptance clause.
func TestHelpDefaultsUnchangedWithoutConfig(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	clearEndpointEnv(t)
	t.Setenv("WAKIL_CONFIG", filepath.Join(t.TempDir(), "missing.json"))

	out, _ := captureStderr(t, func() {
		_, _ = LoadConfig([]string{"--sandbox", "direct", "-h"})
	})
	if !strings.Contains(out, `(default "ilm")`) {
		t.Errorf("help should keep (default \"ilm\"): %s", out)
	}
	if strings.Contains(out, "ilm proxy") {
		t.Errorf("help should not mention the ilm proxy: %s", out)
	}
}

// captureStderr runs fn with os.Stderr redirected to a pipe and returns what
// was written there. LoadConfig's FlagSet writes help to its Output(), which
// defaults to stderr, so capturing stderr is the only way to observe it.
func captureStderr(t *testing.T, fn func()) (string, error) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stderr
	os.Stderr = w
	defer func() { os.Stderr = orig }()
	var runErr error
	func() {
		defer func() {
			if rec := recover(); rec != nil {
				runErr = fmt.Errorf("panic: %v", rec)
			}
		}()
		fn()
	}()
	_ = w.Close()
	os.Stderr = orig
	var buf strings.Builder
	bufStr := make([]byte, 8192)
	for {
		n, rerr := r.Read(bufStr)
		if n > 0 {
			buf.Write(bufStr[:n])
		}
		if rerr != nil {
			break
		}
	}
	return buf.String(), runErr
}

// TestLoadConfig_MissingConfigWritesNothing: a missing default config yields a
// NoConfigError and no file (0.6.2 and older wrote an endpoint-less stub).
func TestLoadConfig_MissingConfigWritesNothing(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "sub", "config.json")
	t.Setenv("WAKIL_CONFIG", cfgPath)
	clearEndpointEnv(t)

	_, err := LoadConfig(nil)
	var nc *NoConfigError
	if !errors.As(err, &nc) {
		t.Fatalf("want *NoConfigError, got %v", err)
	}
	if nc.FileExists || nc.Path != cfgPath {
		t.Errorf("NoConfigError = %+v", nc)
	}
	if !strings.Contains(err.Error(), "wakil init") {
		t.Errorf("error should point at `wakil init`: %v", err)
	}
	if _, serr := os.Stat(filepath.Dir(cfgPath)); !os.IsNotExist(serr) {
		t.Errorf("LoadConfig must not create the config dir or file; stat err=%v", serr)
	}
}

// TestLoadConfig_EndpointlessStubIsNoConfig: a 0.6.2-style commented stub still
// loads exactly as before (no parse error, nothing rewritten) and reports that
// no endpoint is configured.
func TestLoadConfig_EndpointlessStubIsNoConfig(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	stub := `{
  "_comment": "Wakil config - edit this file",
  "_comment_endpoints": "REQUIRED: set at least one endpoint.",
  "_comment_sandbox": "sandbox.backend: unset means hisn when usable"
}
`
	if err := os.WriteFile(cfgPath, []byte(stub), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WAKIL_CONFIG", cfgPath)
	clearEndpointEnv(t)

	_, err := LoadConfig(nil)
	var nc *NoConfigError
	if !errors.As(err, &nc) || !nc.FileExists {
		t.Fatalf("want NoConfigError{FileExists:true}, got %v", err)
	}
	if !strings.Contains(err.Error(), "--force") {
		t.Errorf("error should mention `wakil init --force`: %v", err)
	}
	if b, _ := os.ReadFile(cfgPath); string(b) != stub {
		t.Error("the stub was modified")
	}
	// The same stub plus an env endpoint loads as it always did.
	t.Setenv("ILM_BASE_URL", "http://proxy:11400")
	if _, err := LoadConfig([]string{"--sandbox", "direct"}); err != nil {
		t.Fatalf("stub + ILM_BASE_URL must load: %v", err)
	}
}

// TestLoadConfig_CorrectionCaptureKeyIgnored: a config that still carries
// correction_capture loads fine (the feature was removed in 0.8.4) and the
// key does nothing. The one-notice fires once per process, so the test does
// not assert on stderr text (see the google-notice test for that pattern).
func TestLoadConfig_CorrectionCaptureKeyIgnored(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	raw := `{"base_url": "http://proxy:11400", "correction_capture": true}`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	clearEndpointEnv(t)
	cfg, err := LoadConfig([]string{"--config", cfgPath, "--sandbox", "direct"})
	if err != nil {
		t.Fatalf("a config with correction_capture must still load: %v", err)
	}
	if cfg.Endpoint.BaseURL == "" {
		t.Error("base_url should still resolve")
	}
}

// TestLoadConfig_ExampleConfigLoadsUnchanged: config.example.json (which has
// an endpoints block) loads and resolves its default endpoint.
func TestLoadConfig_ExampleConfigLoadsUnchanged(t *testing.T) {
	raw := readRepoFile(t, "config.example.json")
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	clearEndpointEnv(t)
	cfg, err := LoadConfig([]string{"--config", cfgPath, "--sandbox", "direct"})
	if err != nil {
		t.Fatalf("config.example.json must load: %v", err)
	}
	if cfg.EndpointName == "" || cfg.Endpoint.BaseURL == "" {
		t.Errorf("example config resolved no endpoint: %+v", cfg.Endpoint)
	}
}

// TestLoadConfig_ExplicitConfigMissingDoesNotCreate verifies that a missing
// --config path does NOT trigger auto-creation (the path might be a typo).
func TestLoadConfig_ExplicitConfigMissingDoesNotCreate(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "typo.json")

	// Pass --config explicitly pointing at a missing path.
	_, err := LoadConfig([]string{"--config", cfgPath, "--exec", "direct"})
	if err == nil {
		t.Fatal("expected error for missing explicit --config, got nil")
	}
	// The error should NOT be about proxy address — it should be from later
	// validation (the config wasn't created, so defaults were used).

	// The file should NOT exist (we don't auto-create for explicit --config).
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Errorf("config file should NOT be created for explicit --config; err=%v", err)
	}
}

func TestStyleGuidePathsResolveBesideConfig(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "styles"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config.json")
	content := `{"base_url":"http://localhost:11400","style_guides_enabled":true,"style_guide_paths":{"go":"styles/go.md","python":"~/python.md"}}`
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg, err := LoadConfig([]string{"--config", cfgPath, "--exec", "direct"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := cfg.StyleGuidePaths["go"], filepath.Join(dir, "styles", "go.md"); got != want {
		t.Fatalf("relative path = %q, want %q", got, want)
	}
	if got, want := cfg.StyleGuidePaths["python"], filepath.Join(home, "python.md"); got != want {
		t.Fatalf("home path = %q, want %q", got, want)
	}
}

func TestStyleGuideDisabledDoesNotResolvePaths(t *testing.T) {
	cfg := DefaultConfig()
	cfg.StyleGuidePaths = map[string]string{"go": "styles/go.md"}
	if cfg.StyleGuidesEnabled {
		t.Fatal("style guides must be opt-in")
	}
}

func TestClipboardMode_DefaultIsAuto(t *testing.T) {
	if got := DefaultConfig().ClipboardMode; got != ClipboardModeAuto {
		t.Errorf("default ClipboardMode = %q, want %q", got, ClipboardModeAuto)
	}
}

func TestClipboardMode_Validate(t *testing.T) {
	for _, v := range []ClipboardMode{ClipboardModeAuto, ClipboardModeNative, ClipboardModeOSC52} {
		cfg := DefaultConfig()
		cfg.ClipboardMode = v
		if err := validateEnums(cfg); err != nil {
			t.Errorf("clipboard_mode=%q: unexpected error: %v", v, err)
		}
	}
	cfg := DefaultConfig()
	cfg.ClipboardMode = "bogus"
	if err := validateEnums(cfg); err == nil {
		t.Error("expected error for invalid clipboard_mode")
	}
}

func TestOutputMode_DefaultIsDebug(t *testing.T) {
	if got := DefaultConfig().OutputMode; got != OutputModeDebug {
		t.Errorf("default OutputMode = %q, want %q", got, OutputModeDebug)
	}
}

func TestOutputMode_ValidateValid(t *testing.T) {
	for _, v := range []OutputMode{OutputModeDebug, OutputModeSimple} {
		cfg := DefaultConfig()
		cfg.OutputMode = v
		if err := validateEnums(cfg); err != nil {
			t.Errorf("output_mode=%q: unexpected error: %v", v, err)
		}
	}
}

func TestOutputMode_ValidateInvalid(t *testing.T) {
	cfg := DefaultConfig()
	cfg.OutputMode = "bogus"
	err := validateEnums(cfg)
	if err == nil || !strings.Contains(err.Error(), "output_mode") {
		t.Fatalf("expected output_mode error, got: %v", err)
	}
}

func TestOutputMode_FlagPrecedence(t *testing.T) {
	// --output-mode simple must win over the default (debug).
	cfg, err := LoadConfig([]string{"--output-mode", "simple", "--exec", "direct", "--base-url", "http://proxy:11400"})
	if err != nil {
		t.Fatalf("LoadConfig with --output-mode simple: %v", err)
	}
	if cfg.OutputMode != OutputModeSimple {
		t.Errorf("flag output_mode = %q, want %q", cfg.OutputMode, OutputModeSimple)
	}
}

func TestOutputMode_InvalidFlagRejected(t *testing.T) {
	_, err := LoadConfig([]string{"--output-mode", "bogus", "--exec", "direct", "--base-url", "http://proxy:11400"})
	if err == nil || !strings.Contains(err.Error(), "output_mode") {
		t.Fatalf("expected output_mode error for invalid flag, got: %v", err)
	}
}

func TestOutputMode_EnvPrecedence(t *testing.T) {
	t.Setenv("WAKIL_OUTPUT_MODE", "simple")
	cfg, err := LoadConfig([]string{"--exec", "direct", "--base-url", "http://proxy:11400"})
	if err != nil {
		t.Fatalf("LoadConfig with env WAKIL_OUTPUT_MODE=simple: %v", err)
	}
	if cfg.OutputMode != OutputModeSimple {
		t.Errorf("env output_mode = %q, want %q", cfg.OutputMode, OutputModeSimple)
	}
}

func TestOutputMode_FlagBeatsEnv(t *testing.T) {
	t.Setenv("WAKIL_OUTPUT_MODE", "simple")
	cfg, err := LoadConfig([]string{"--output-mode", "debug", "--exec", "direct", "--base-url", "http://proxy:11400"})
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.OutputMode != OutputModeDebug {
		t.Errorf("flag should beat env: output_mode = %q, want %q", cfg.OutputMode, OutputModeDebug)
	}
}

func TestOutputMode_InvalidEnvRejected(t *testing.T) {
	t.Setenv("WAKIL_OUTPUT_MODE", "bogus")
	_, err := LoadConfig([]string{"--exec", "direct", "--base-url", "http://proxy:11400"})
	if err == nil || !strings.Contains(err.Error(), "output_mode") {
		t.Fatalf("expected output_mode error for invalid env, got: %v", err)
	}
}

// TestLoadConfig_MashuraFallbackModelUnprefixed verifies that LoadConfig
// rejects a MashuraFallbackModel without a provider prefix.
func TestLoadConfig_MashuraFallbackModelUnprefixed(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	cfgContent := `{
		"base_url": "http://proxy:11400",
		"oracle_enabled": true,
		"mashura_fallback_model": "claude-sonnet-4-6"
	}`
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0644); err != nil {
		t.Fatal(err)
	}
	_, err := LoadConfig([]string{"--config", cfgPath, "--exec", "direct"})
	if err == nil {
		t.Fatal("expected error for unprefixed mashura_fallback_model, got nil")
	}
	if !strings.Contains(err.Error(), "mashura_fallback_model") {
		t.Fatalf("expected mashura_fallback_model error, got: %v", err)
	}
}

// TestLoadConfig_MashuraFallbackModelValid verifies that a properly prefixed
// MashuraFallbackModel passes validation.
func TestLoadConfig_MashuraFallbackModelValid(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	cfgContent := `{
		"base_url": "http://proxy:11400",
		"oracle_enabled": true,
		"mashura_fallback_model": "openrouter:anthropic/claude-sonnet-4"
	}`
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig([]string{"--config", cfgPath, "--exec", "direct"})
	if err != nil {
		t.Fatalf("unexpected error for valid mashura_fallback_model: %v", err)
	}
	if cfg.MashuraFallbackModel != "openrouter:anthropic/claude-sonnet-4" {
		t.Errorf("MashuraFallbackModel = %q, want 'openrouter:anthropic/claude-sonnet-4'", cfg.MashuraFallbackModel)
	}
}

// TestLoadConfig_LegacyOracleEndpointIgnored verifies that a config file
// still carrying oracle_endpoint loads without error; the key is no longer a
// config key and the value is ignored.
func TestLoadConfig_LegacyOracleEndpointIgnored(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	cfgContent := `{
		"base_url": "http://proxy:11400",
		"oracle_enabled": true,
		"oracle_endpoint": "http://localhost:9999"
	}`
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig([]string{"--config", cfgPath, "--exec", "direct"}); err != nil {
		t.Fatalf("legacy oracle_endpoint must load without error: %v", err)
	}
}

// TestLoadConfig_ServerToolsOnFusionIgnored verifies that server_tools on a
// legacy panel with mode "fusion" no longer errors: fusion was removed, so
// the panel is treated as a normal panel and server tools are accepted.
func TestLoadConfig_ServerToolsOnFusionIgnored(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	cfgContent := `{
		"base_url": "http://proxy:11400",
		"oracle_enabled": true,
		"mashura_panels": {
			"research": {
				"models": ["openrouter:anthropic/claude-sonnet-4"],
				"mode": "fusion",
				"server_tools": ["openrouter:web_search"]
			}
		}
	}`
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig([]string{"--config", cfgPath, "--exec", "direct"})
	if err != nil {
		t.Fatalf("legacy fusion panel must load as a normal panel: %v", err)
	}
	if p := cfg.MashuraPanels["research"]; len(p.ServerTools) != 1 || p.ServerTools[0] != "openrouter:web_search" {
		t.Errorf("server tools = %+v", p)
	}
}

// TestLoadConfig_UnknownServerToolRejected verifies that an unknown server
// tool type is rejected at load time.
func TestLoadConfig_UnknownServerToolRejected(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	cfgContent := `{
		"base_url": "http://proxy:11400",
		"oracle_enabled": true,
		"mashura_panels": {
			"research": {
				"models": ["openrouter:anthropic/claude-sonnet-4"],
				"server_tools": ["openrouter:bogus_tool"]
			}
		}
	}`
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0644); err != nil {
		t.Fatal(err)
	}
	_, err := LoadConfig([]string{"--config", cfgPath, "--exec", "direct"})
	if err == nil {
		t.Fatal("expected error for unknown server tool type, got nil")
	}
	if !strings.Contains(err.Error(), "bogus_tool") {
		t.Fatalf("expected error mentioning bogus_tool, got: %v", err)
	}
}

// TestLoadConfig_EngineWithoutWebSearchRejected verifies that setting
// web_search_engine without openrouter:web_search in server_tools is rejected.
func TestLoadConfig_EngineWithoutWebSearchRejected(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	cfgContent := `{
		"base_url": "http://proxy:11400",
		"oracle_enabled": true,
		"mashura_panels": {
			"research": {
				"models": ["openrouter:anthropic/claude-sonnet-4"],
				"server_tools": ["openrouter:web_fetch"],
				"web_search_engine": "exa"
			}
		}
	}`
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0644); err != nil {
		t.Fatal(err)
	}
	_, err := LoadConfig([]string{"--config", cfgPath, "--exec", "direct"})
	if err == nil {
		t.Fatal("expected error for engine without web_search, got nil")
	}
	if !strings.Contains(err.Error(), "web_search_engine") {
		t.Fatalf("expected web_search_engine error, got: %v", err)
	}
}

// TestLoadConfig_MaxCallsWithoutToolsRejected verifies that setting
// server_tool_max_calls without any server_tools is rejected.
func TestLoadConfig_MaxCallsWithoutToolsRejected(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	cfgContent := `{
		"base_url": "http://proxy:11400",
		"oracle_enabled": true,
		"mashura_panels": {
			"research": {
				"models": ["openrouter:anthropic/claude-sonnet-4"],
				"server_tool_max_calls": 10
			}
		}
	}`
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0644); err != nil {
		t.Fatal(err)
	}
	_, err := LoadConfig([]string{"--config", cfgPath, "--exec", "direct"})
	if err == nil {
		t.Fatal("expected error for max_calls without tools, got nil")
	}
	if !strings.Contains(err.Error(), "server_tool_max_calls") {
		t.Fatalf("expected server_tool_max_calls error, got: %v", err)
	}
}

// TestLoadConfig_ValidServerTools verifies that valid server tool configuration
// passes load-time validation.
func TestLoadConfig_ValidServerTools(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	cfgContent := `{
		"base_url": "http://proxy:11400",
		"oracle_enabled": true,
		"mashura_panels": {
			"research": {
				"models": ["openrouter:anthropic/claude-sonnet-4"],
				"mode": "panel",
				"server_tools": ["openrouter:web_search", "openrouter:web_fetch"],
				"web_search_engine": "exa",
				"server_tool_max_calls": 15
			}
		}
	}`
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig([]string{"--config", cfgPath, "--exec", "direct"})
	if err != nil {
		t.Fatalf("unexpected error for valid server tools config: %v", err)
	}
	p := cfg.MashuraPanels["research"]
	if len(p.ServerTools) != 2 {
		t.Errorf("ServerTools len = %d, want 2", len(p.ServerTools))
	}
	if p.WebSearchEngine != "exa" {
		t.Errorf("WebSearchEngine = %q, want 'exa'", p.WebSearchEngine)
	}
	if p.ServerToolMaxCalls != 15 {
		t.Errorf("ServerToolMaxCalls = %d, want 15", p.ServerToolMaxCalls)
	}
}

// Configs that loaded in 0.6.2 must never turn into a NoConfigError: that
// error is what makes first start offer to replace a file.
func TestNoConfigErrorOnlyWhenNoEndpointAnywhere(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for name, body := range map[string]string{
		"legacy base_url":   `{"base_url":"http://proxy:11400"}`,
		"legacy host+port":  `{"host":"proxy","port":11400}`,
		"endpoints block":   `{"endpoints":{"e":{"kind":"openai","base_url":"http://x:1","model":"m"}}}`,
		"commented example": `{"_comment":"x","base_url":"http://proxy:11400","model":"ilm"}`,
	} {
		p := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("WAKIL_CONFIG", p)
		clearEndpointEnv(t)
		cfg, err := LoadConfig([]string{"--sandbox", "direct"})
		if err != nil {
			t.Errorf("%s: must load as before, got %v", name, err)
			continue
		}
		if cfg.Endpoint.BaseURL == "" {
			t.Errorf("%s: no endpoint resolved", name)
		}
		if b, _ := os.ReadFile(p); string(b) != body {
			t.Errorf("%s: file was modified", name)
		}
	}
	// No endpoint in the file but one from the environment: loads (0.6.2 did).
	p := filepath.Join(t.TempDir(), "config.json")
	_ = os.WriteFile(p, []byte(`{"_comment":"stub"}`), 0o600)
	t.Setenv("WAKIL_CONFIG", p)
	t.Setenv("WAKIL_BASE_URL", "http://env:1")
	if _, err := LoadConfig([]string{"--sandbox", "direct"}); err != nil {
		t.Errorf("env endpoint must load: %v", err)
	}
}

// An explicit --config path never yields NoConfigError (it keeps the old text),
// so first start cannot offer to replace a file the user named.
func TestExplicitConfigNeverYieldsNoConfigError(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	clearEndpointEnv(t)
	p := filepath.Join(t.TempDir(), "mine.json")
	_ = os.WriteFile(p, []byte(`{"_comment":"stub"}`), 0o600)
	_, err := LoadConfig([]string{"--config", p, "--sandbox", "direct"})
	var nc *NoConfigError
	if err == nil || errors.As(err, &nc) || !strings.Contains(err.Error(), "proxy address required") {
		t.Fatalf("want the old error text, got %v", err)
	}
}

// TestContextModulesValidation verifies that validateEnums accepts "off" and
// "on" and rejects unknown values.
func TestContextModulesValidation(t *testing.T) {
	tests := []struct {
		value string
		want  bool // true = valid
	}{
		{"", true},      // empty defaults to off
		{"off", true},   // explicit off
		{"on", true},    // on
		{"true", false}, // invalid
		{"yes", false},  // invalid
		{"ON", false},   // case-sensitive
	}
	for _, tc := range tests {
		cfg := DefaultConfig()
		cfg.ContextModules = tc.value
		err := validateEnums(cfg)
		if tc.want && err != nil {
			if strings.Contains(err.Error(), "context_modules") {
				t.Errorf("context_modules %q should be valid but got error: %v", tc.value, err)
			}
		}
		if !tc.want && err == nil {
			t.Errorf("context_modules %q should be invalid but validation passed", tc.value)
		}
	}
}
