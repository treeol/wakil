package agent

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/auth"
	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/proxy"
)

func hardeningTransport(t *testing.T, c *proxy.Client) *http.Transport {
	t.Helper()
	if c == nil || c.HTTP == nil {
		t.Fatal("client HTTP is nil")
	}
	tr, ok := c.HTTP.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("HTTP transport = %T, want *http.Transport", c.HTTP.Transport)
	}
	return tr
}

func hardeningBoolPtr(b bool) *bool { return &b }

func hardeningStrPtr(s string) *string { return &s }

func TestN1_RestoreEndpointRehydratesClientBothAuthDirections(t *testing.T) {
	// Part 1: OAuth -> API key.
	{
		ws := t.TempDir()
		t.Setenv("WAKIL_REPO_STATE_DIR", t.TempDir())
		epAPI := config.EndpointConfig{
			Kind:         config.EndpointKindOpenAI,
			BaseURL:      "https://api.example.com/v1",
			Model:        "gpt-4o",
			AuthHeader:   "Bearer sk-restored",
			CacheControl: nil,
			ProviderOnly: []string{"openai"},
			AppTitle:     hardeningStrPtr("restored-app"),
			ToolChoice:   hardeningStrPtr("auto"),
			CachePrompt:  hardeningBoolPtr(true),
		}
		initialCfg := config.Config{
			ExecMode:     "direct",
			WorkDir:      ws,
			EndpointName: "ep/oauth",
			Endpoint:     config.EndpointConfig{Kind: config.EndpointKindOpenAI, BaseURL: "https://old.example.com/v1", Model: "old-model"},
			Endpoints: map[string]config.EndpointConfig{
				"ep/oauth": {Kind: config.EndpointKindOpenAI, BaseURL: "https://old.example.com/v1", Model: "old-model"},
				"ep-api":   epAPI,
			},
		}
		app := &App{
			Cfg: initialCfg,
			Client: &proxy.Client{
				AuthSource: func(context.Context) (string, string, error) {
					return "Authorization", "Bearer stale-oauth", nil
				},
				AuthHeader:   "Bearer stale-oauth",
				CacheControl: hardeningBoolPtr(true),
				ProviderOnly: []string{"old"},
				HTTP:         &http.Client{Transport: &http.Transport{ResponseHeaderTimeout: 90 * time.Second}},
			},
		}
		// rebindClientForEndpoint derives the bearer header from the
		// restored endpoint (AuthHeaderFor via nextCfg). nextCfg.Endpoint
		// is epAPI, whose APIKey is carried on the endpoint; AuthHeaderFor
		// falls back to c.APIKey (legacy). Set it on the app cfg so the
		// restored header is "Bearer sk-restored" through the real path,
		// mirroring a loaded config where APIKey is the legacy field.
		// (nextCfg is copied from app.Cfg in RestoreRepoStateApply.)
		app.Cfg.APIKey = "sk-restored"

		RestoreRepoStateApply(app, &RepoState{SchemaVersion: 1, EndpointName: "ep-api", Model: "gpt-4o"})

		if app.Client.AuthSource != nil {
			t.Errorf("AuthSource = %v, want nil after OAuth->API-key restore", app.Client.AuthSource)
		}
		if app.Client.AuthHeader != "Bearer sk-restored" {
			t.Errorf("AuthHeader = %q, want %q", app.Client.AuthHeader, "Bearer sk-restored")
		}
		if app.Client.CacheControl != nil {
			t.Errorf("CacheControl = %v, want nil", *app.Client.CacheControl)
		}
		if len(app.Client.ProviderOnly) != 1 || app.Client.ProviderOnly[0] != "openai" {
			t.Errorf("ProviderOnly = %v, want [openai]", app.Client.ProviderOnly)
		}
		if app.Client.AppTitle == nil || *app.Client.AppTitle != "restored-app" {
			t.Errorf("AppTitle = %v, want restored-app", app.Client.AppTitle)
		}
		if app.Client.ToolChoice == nil || *app.Client.ToolChoice != "auto" {
			t.Errorf("ToolChoice = %v, want auto", app.Client.ToolChoice)
		}
		if app.Client.CachePrompt == nil || !*app.Client.CachePrompt {
			t.Errorf("CachePrompt = %v, want true", app.Client.CachePrompt)
		}
		if got := hardeningTransport(t, app.Client).ResponseHeaderTimeout; got != 30*time.Second {
			t.Errorf("ResponseHeaderTimeout = %v, want 30s", got)
		}
	}

	// Part 2: API key -> OAuth.
	{
		ws := t.TempDir()
		cfgHome := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", cfgHome)
		t.Setenv("XDG_DATA_HOME", t.TempDir())
		t.Setenv("WAKIL_REPO_STATE_DIR", t.TempDir())
		authPath := config.DefaultAuthPath()
		t.Setenv("WAKIL_AUTH", authPath)

		store := auth.NewTokenStore(authPath)
		if err := store.Save("ep-oauth", auth.Token{
			AccessToken: "oauth-tok-123",
			TokenType:   "Bearer",
			Expiry:      time.Now().Add(time.Hour),
			UpdatedAt:   time.Now(),
			Provider:    "google",
			ClientID:    "test-client",
			TokenURL:    "https://oauth2.googleapis.com/token",
		}); err != nil {
			t.Fatalf("seed oauth token: %v", err)
		}

		epOAuth := config.EndpointConfig{
			Kind:         config.EndpointKindGoogle,
			BaseURL:      "https://generativelanguage.googleapis.com/v1beta",
			Model:        "gemini-2.5-pro",
			AuthMode:     config.AuthModeOAuth,
			OAuthProfile: "ep-oauth",
		}
		cfg := config.Config{
			ExecMode:     "direct",
			WorkDir:      ws,
			EndpointName: "ep-api",
			Endpoint:     config.EndpointConfig{Kind: config.EndpointKindOpenAI, BaseURL: "https://api.example.com/v1", Model: "gpt-4o"},
			Endpoints: map[string]config.EndpointConfig{
				"ep-api":   {Kind: config.EndpointKindOpenAI, BaseURL: "https://api.example.com/v1", Model: "gpt-4o"},
				"ep-oauth": epOAuth,
			},
			OAuthProfiles: map[string]config.OAuthProfileConfig{
				"ep-oauth": {Provider: "google", ClientID: "test-client", TokenURL: "https://oauth2.googleapis.com/token"},
			},
		}
		app := &App{
			Cfg: cfg,
			Client: &proxy.Client{
				AuthSource: nil,
				AuthHeader: "Bearer sk-old",
				HTTP:       &http.Client{Transport: &http.Transport{ResponseHeaderTimeout: 30 * time.Second}},
			},
		}

		RestoreRepoStateApply(app, &RepoState{SchemaVersion: 1, EndpointName: "ep-oauth", Model: "gemini-2.5-pro"})

		if app.Client.AuthSource == nil {
			t.Error("AuthSource = nil, want non-nil after API-key->OAuth restore")
		}
		if app.Client.AuthHeader != "" {
			t.Errorf("AuthHeader = %q, want empty for OAuth", app.Client.AuthHeader)
		}
		if got := hardeningTransport(t, app.Client).ResponseHeaderTimeout; got != 90*time.Second {
			t.Errorf("ResponseHeaderTimeout = %v, want 90s (google)", got)
		}
	}
}

func TestN1_EffectiveModelDrivesTimeout(t *testing.T) {
	ws := t.TempDir()
	t.Setenv("WAKIL_REPO_STATE_DIR", t.TempDir())

	ep := config.EndpointConfig{
		Kind:    config.EndpointKindOpenAI,
		BaseURL: "https://api.example.com/v1",
		Model:   "gpt-4o",
	}
	cfg := config.Config{
		ExecMode:     "direct",
		WorkDir:      ws,
		EndpointName: "ep-other",
		Endpoint:     config.EndpointConfig{Kind: config.EndpointKindOpenAI, BaseURL: "https://old.example.com/v1", Model: "old-model"},
		Endpoints: map[string]config.EndpointConfig{
			"ep-other": {Kind: config.EndpointKindOpenAI, BaseURL: "https://old.example.com/v1", Model: "old-model"},
			"ep":       ep,
		},
	}
	app := &App{
		Cfg: cfg,
		Client: &proxy.Client{
			HTTP: &http.Client{Transport: &http.Transport{ResponseHeaderTimeout: 30 * time.Second}},
		},
	}

	RestoreRepoStateApply(app, &RepoState{SchemaVersion: 1, EndpointName: "ep", Model: "o3"})

	if got := hardeningTransport(t, app.Client).ResponseHeaderTimeout; got != 90*time.Second {
		t.Errorf("ResponseHeaderTimeout = %v, want 90s for restored reasoning model o3 (endpoint default gpt-4o)", got)
	}
	if app.Client.Model != "o3" {
		t.Errorf("Client.Model = %q, want o3", app.Client.Model)
	}
}

func hardeningHasTool(tools []proxy.Tool, name string) bool {
	for _, tool := range tools {
		if tool.Function.Name == name {
			return true
		}
	}
	return false
}

func hardeningAssertSortedTools(t *testing.T, tools []proxy.Tool) {
	t.Helper()
	names := make([]string, len(tools))
	for i, tool := range tools {
		names[i] = tool.Function.Name
	}
	if !slices.IsSorted(names) {
		t.Errorf("tools not strictly sorted by name: %v", names)
	}
	for i := 1; i < len(names); i++ {
		if names[i] == names[i-1] {
			t.Errorf("duplicate tool name %q in %v", names[i], names)
		}
	}
}

func hardeningAssertNoMemoryTools(t *testing.T, tools []proxy.Tool) {
	t.Helper()
	for _, tool := range tools {
		if strings.HasPrefix(tool.Function.Name, "memory_") {
			t.Errorf("memory tool %q present despite --no-memory", tool.Function.Name)
		}
	}
}

func TestH2_RestoreMashuraLevelReconcilesToolsAndModules(t *testing.T) {
	ws := t.TempDir()
	t.Setenv("WAKIL_REPO_STATE_DIR", t.TempDir())
	t.Setenv("OPENROUTER_API_KEY", "sk-or-test")

	cfg := config.Config{
		ExecMode:            "direct",
		WorkDir:             ws,
		ContextModules:      "on",
		OpenRouterAPIKeyEnv: "OPENROUTER_API_KEY",
		Mashura:             &config.MashuraConfig{Level: config.MashuraLevelMedium, Members: []string{"openrouter:openai/gpt-4o"}},
		MashuraPanels:       map[string]config.MashuraPanelConfig{"default": {Models: []string{"openrouter:openai/gpt-4o"}}},
	}
	if !mashuraOffered(cfg, config.MashuraLevelMedium) {
		t.Fatal("premise: mashura should be offered at medium with OpenRouter key")
	}
	if mashuraOffered(cfg, config.MashuraLevelOff) {
		t.Fatal("premise: mashura should not be offered at off")
	}

	tools, reg := BuildToolsWithModules(cfg, "/work", nil, config.MashuraLevelOff)
	app := &App{
		Cfg:     cfg,
		Client:  &proxy.Client{},
		Exec:    newFakeExecutor(),
		Tools:   filterNoMemoryTools(tools, true),
		Modules: reg,
	}
	app.ApplyOptions(WithNoMemory(true))

	if hardeningHasTool(app.Tools, "mashura__review") {
		t.Fatal("premise: initial tools at off should have no mashura__review")
	}

	RestoreRepoStateApply(app, &RepoState{SchemaVersion: 1, MashuraLevel: config.MashuraLevelMedium})

	if app.MashuraLevelOverride != config.MashuraLevelMedium {
		t.Errorf("MashuraLevelOverride = %q, want %q", app.MashuraLevelOverride, config.MashuraLevelMedium)
	}
	if !hardeningHasTool(app.Tools, "mashura__review") {
		t.Error("Tools missing mashura__review after restore to medium")
	}
	hardeningAssertNoMemoryTools(t, app.Tools)
	hardeningAssertSortedTools(t, app.Tools)
	if app.Modules == nil {
		t.Error("Modules = nil, want non-nil with context_modules on")
	}

	// Live /mashura off reconciles tools/modules.
	handled, _, _ := HandleTUICommand("/mashura off", app)
	if !handled {
		t.Fatal("/mashura off not handled")
	}
	if hardeningHasTool(app.Tools, "mashura__review") {
		t.Error("Tools still contain mashura__review after /mashura off")
	}
	hardeningAssertNoMemoryTools(t, app.Tools)
	hardeningAssertSortedTools(t, app.Tools)
	if app.Modules == nil {
		t.Error("Modules = nil after /mashura off, want non-nil (context_modules on)")
	}

	// Live /mashura medium reconciles back.
	handled, _, _ = HandleTUICommand("/mashura medium", app)
	if !handled {
		t.Fatal("/mashura medium not handled")
	}
	if !hardeningHasTool(app.Tools, "mashura__review") {
		t.Error("Tools missing mashura__review after /mashura medium")
	}
	hardeningAssertNoMemoryTools(t, app.Tools)
	hardeningAssertSortedTools(t, app.Tools)
	if app.Modules == nil {
		t.Error("Modules = nil after /mashura medium, want non-nil")
	}
}

func TestF4F5_AtomicRoleEndpointModelPairs(t *testing.T) {
	ws := t.TempDir()
	t.Setenv("WAKIL_REPO_STATE_DIR", t.TempDir())

	epA := config.EndpointConfig{Kind: config.EndpointKindOpenAI, BaseURL: "https://a.example.com/v1", Model: "a-model"}
	epB := config.EndpointConfig{Kind: config.EndpointKindOpenAI, BaseURL: "https://b.example.com/v1", Model: "b-model"}
	cfg := config.Config{
		ExecMode:     "direct",
		WorkDir:      ws,
		EndpointName: "epA",
		Endpoint:     epA,
		Endpoints:    map[string]config.EndpointConfig{"epA": epA, "epB": epB},
	}
	app := &App{
		Cfg:     cfg,
		Client:  &proxy.Client{},
		Session: &Session{Workspace: ws},
	}
	wsKey := app.SessionWorkspace()
	load := func() *RepoState {
		t.Helper()
		st, err := LoadRepoState(wsKey)
		if err != nil {
			t.Fatalf("LoadRepoState: %v", err)
		}
		if st == nil {
			t.Fatal("expected persisted repo-state, got nil")
		}
		return st
	}
	run := func(line string) {
		t.Helper()
		handled, _, _ := HandleTUICommand(line, app)
		if !handled {
			t.Fatalf("%q not handled", line)
		}
	}

	// Reader: endpoint:model then bare model clears endpoint.
	run("/model reader epA:m1")
	if app.ReaderEndpointOverride != "epA" || app.ReaderModelOverride != "m1" {
		t.Errorf("reader after epA:m1 = %q/%q, want epA/m1", app.ReaderEndpointOverride, app.ReaderModelOverride)
	}
	if st := load(); st.ReaderEndpoint != "epA" || st.ReaderModel != "m1" {
		t.Errorf("persisted reader = %q/%q, want epA/m1", st.ReaderEndpoint, st.ReaderModel)
	}
	run("/model reader m2")
	if app.ReaderEndpointOverride != "" || app.ReaderModelOverride != "m2" {
		t.Errorf("reader after m2 = %q/%q, want \"\"/m2", app.ReaderEndpointOverride, app.ReaderModelOverride)
	}
	if st := load(); st.ReaderEndpoint != "" || st.ReaderModel != "m2" {
		t.Errorf("persisted reader after m2 = %q/%q, want \"\"/m2", st.ReaderEndpoint, st.ReaderModel)
	}

	// Writer: same atomicity.
	run("/model writer epA:w1")
	if app.WriterEndpointOverride != "epA" || app.WriterModelOverride != "w1" {
		t.Errorf("writer after epA:w1 = %q/%q, want epA/w1", app.WriterEndpointOverride, app.WriterModelOverride)
	}
	if st := load(); st.WriterEndpoint != "epA" || st.WriterModel != "w1" {
		t.Errorf("persisted writer = %q/%q, want epA/w1", st.WriterEndpoint, st.WriterModel)
	}
	run("/model writer w2")
	if app.WriterEndpointOverride != "" || app.WriterModelOverride != "w2" {
		t.Errorf("writer after w2 = %q/%q, want \"\"/w2", app.WriterEndpointOverride, app.WriterModelOverride)
	}
	if st := load(); st.WriterEndpoint != "" || st.WriterModel != "w2" {
		t.Errorf("persisted writer after w2 = %q/%q, want \"\"/w2", st.WriterEndpoint, st.WriterModel)
	}

	// Submodel: endpoint:model, bare model, then inherit clears both.
	run("/submodel epA:s1")
	if app.SubagentEndpointOverride != "epA" || app.SubagentModelOverride != "s1" {
		t.Errorf("submodel after epA:s1 = %q/%q, want epA/s1", app.SubagentEndpointOverride, app.SubagentModelOverride)
	}
	if st := load(); st.SubagentEndpoint != "epA" || st.SubagentModel != "s1" {
		t.Errorf("persisted submodel = %q/%q, want epA/s1", st.SubagentEndpoint, st.SubagentModel)
	}
	run("/submodel s2")
	if app.SubagentEndpointOverride != "" || app.SubagentModelOverride != "s2" {
		t.Errorf("submodel after s2 = %q/%q, want \"\"/s2", app.SubagentEndpointOverride, app.SubagentModelOverride)
	}
	if st := load(); st.SubagentEndpoint != "" || st.SubagentModel != "s2" {
		t.Errorf("persisted submodel after s2 = %q/%q, want \"\"/s2", st.SubagentEndpoint, st.SubagentModel)
	}
	run("/submodel inherit")
	if app.SubagentEndpointOverride != "" || app.SubagentModelOverride != "" {
		t.Errorf("submodel after inherit = %q/%q, want both empty", app.SubagentEndpointOverride, app.SubagentModelOverride)
	}
	if st := load(); st.SubagentEndpoint != "" || st.SubagentModel != "" {
		t.Errorf("persisted submodel after inherit = %q/%q, want both empty", st.SubagentEndpoint, st.SubagentModel)
	}

	// Restore: unknown endpoints discard their paired models atomically.
	fresh := &App{
		Cfg:     cfg,
		Client:  &proxy.Client{},
		Session: &Session{Workspace: ws},
	}
	result := RestoreRepoStateApply(fresh, &RepoState{
		SchemaVersion:    1,
		ReaderEndpoint:   "deleted-ep",
		ReaderModel:      "foreign-model",
		WriterEndpoint:   "deleted-ep",
		WriterModel:      "foreign-writer",
		SubagentEndpoint: "deleted-ep",
		SubagentModel:    "foreign-sub",
	})
	if fresh.ReaderEndpointOverride != "" || fresh.ReaderModelOverride != "" {
		t.Errorf("reader restore = %q/%q, want both empty", fresh.ReaderEndpointOverride, fresh.ReaderModelOverride)
	}
	if fresh.WriterEndpointOverride != "" || fresh.WriterModelOverride != "" {
		t.Errorf("writer restore = %q/%q, want both empty", fresh.WriterEndpointOverride, fresh.WriterModelOverride)
	}
	if fresh.SubagentEndpointOverride != "" || fresh.SubagentModelOverride != "" {
		t.Errorf("submodel restore = %q/%q, want both empty", fresh.SubagentEndpointOverride, fresh.SubagentModelOverride)
	}
	if !strings.Contains(result.Note, "skipped") || !strings.Contains(result.Note, "unknown endpoint") {
		t.Errorf("result.Note = %q, want mention of skipped unknown endpoint", result.Note)
	}
}

func TestF6_ThinkingZeroPersistsAndRestoresAndDescribeRepoState(t *testing.T) {
	ws := t.TempDir()
	t.Setenv("WAKIL_REPO_STATE_DIR", t.TempDir())

	app := &App{
		Cfg:     config.Config{ExecMode: "direct", WorkDir: ws},
		Client:  &proxy.Client{},
		Session: &Session{Workspace: ws},
	}
	handled, _, _ := HandleTUICommand("/thinking 0", app)
	if !handled {
		t.Fatal("/thinking 0 not handled")
	}
	if app.ReasoningEffort != "none" {
		t.Errorf("ReasoningEffort = %q, want none", app.ReasoningEffort)
	}
	if app.Client.Reasoning != nil {
		t.Errorf("Client.Reasoning = %+v, want nil", app.Client.Reasoning)
	}
	wsKey := app.SessionWorkspace()
	st, err := LoadRepoState(wsKey)
	if err != nil || st == nil {
		t.Fatalf("LoadRepoState = %+v, %v", st, err)
	}
	if st.ReasoningEffort != "none" {
		t.Errorf("persisted ReasoningEffort = %q, want none", st.ReasoningEffort)
	}

	// Restore into a fresh app whose client starts with high reasoning.
	app2 := &App{
		Cfg:    config.Config{ExecMode: "direct", WorkDir: ws},
		Client: &proxy.Client{Reasoning: &proxy.ReasoningConfig{Effort: "high"}},
	}
	RestoreRepoStateApply(app2, st)
	if app2.ReasoningEffort != "none" {
		t.Errorf("restored ReasoningEffort = %q, want none", app2.ReasoningEffort)
	}
	if app2.Client.Reasoning != nil {
		t.Errorf("restored Client.Reasoning = %+v, want nil", app2.Client.Reasoning)
	}

	// N3: DescribeRepoState surfaces every active override.
	maxCtx := 12345
	if err := updateRepoState(wsKey, func(s *RepoState) {
		s.ReaderEndpoint = "epA"
		s.ReaderModel = "reader-model-x"
		s.WriterEndpoint = "epB"
		s.WriterModel = "writer-model-x"
		s.SubagentEndpoint = "epA"
		s.SubagentModel = "sub-model-x"
		s.EffectiveCtxMaxChars = &maxCtx
		s.MashuraLevel = config.MashuraLevelMedium
		s.MashuraPanels = map[string]config.MashuraPanelConfig{"default": {Models: []string{"openrouter:openai/gpt-4o"}}}
		s.MashuraToolPanels = map[string]string{"review": "default"}
		s.MashuraDefaultModel = "openai/gpt-4o"
		s.MashuraMaxTokens = 777
		s.MashuraTimeoutSeconds = 42
		s.CounselMode = "suggest"
		s.MaxCounsel = 3
		s.MaxCounselCapSet = true
		s.Network = "open"
		s.ReasoningEffort = "none"
	}); err != nil {
		t.Fatalf("updateRepoState: %v", err)
	}
	descApp := &App{Cfg: config.Config{ExecMode: "direct", WorkDir: ws}}
	desc := DescribeRepoState(descApp)
	wants := []string{
		"reader endpoint: epA",
		"reader model: reader-model-x",
		"writer endpoint: epB",
		"writer model: writer-model-x",
		"subagent endpoint: epA",
		"subagent model: sub-model-x",
		"maxctx: 12345",
		"mashura level: medium",
		"mashura panels: 1",
		"mashura tool panels: 1",
		"mashura model: openai/gpt-4o",
		"mashura max tokens: 777",
		"mashura timeout: 42s",
		"counsel: suggest",
		"counsel cap: 3",
		"network: open",
		"effort=none",
	}
	for _, want := range wants {
		if !strings.Contains(desc, want) {
			t.Errorf("DescribeRepoState missing %q\n---\n%s", want, desc)
		}
	}
}
