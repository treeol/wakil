package agent

// /model reader subcommand tests (0.8.24, Block 1). The roles block binds
// an optional reader model; /model reader <model> / /model reader off set
// a session override. Plain /model lists main + reader + writer lines.

import (
	"strings"
	"testing"

	"github.com/treeol/wakil/internal/config"
)

// runModelCmd executes a /model command and returns (handled, noteText).
func runModelCmd(t *testing.T, line string, app *App) (bool, string) {
	t.Helper()
	handled, _, cmd := HandleTUICommand(line, app)
	if !handled {
		return false, ""
	}
	if cmd == nil {
		return true, ""
	}
	msg := cmd()
	if sn, ok := msg.(SysNoteMsg); ok {
		return true, sn.Text
	}
	if bm, ok := msg.(BatchMsg); ok {
		// Batch (model set path): concatenate sub-note texts.
		var out []string
		for _, c := range bm.Cmds {
			if c == nil {
				continue
			}
			if sn, ok := c().(SysNoteMsg); ok {
				out = append(out, sn.Text)
			}
		}
		return true, strings.Join(out, "\n")
	}
	return true, ""
}

func TestModelReader_SetOverride(t *testing.T) {
	app := newTestApp("http://unused", newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
	handled, res := runModelCmd(t, "/model reader gpt-4o-mini", app)
	if !handled {
		t.Fatal("/model reader was not handled")
	}
	if !strings.Contains(res, "gpt-4o-mini") {
		t.Errorf("reader set output = %q, want it to name the model", res)
	}
	if got := app.EffectiveReaderModel(); got != "gpt-4o-mini" {
		t.Errorf("EffectiveReaderModel = %q, want gpt-4o-mini", got)
	}
}

func TestModelReader_OffDisablesSession(t *testing.T) {
	app := newTestApp("http://unused", newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
	app.Cfg.Roles.Reader.Model = "cfg-model"
	if got := app.EffectiveReaderModel(); got != "cfg-model" {
		t.Fatalf("pre: EffectiveReaderModel = %q, want cfg-model", got)
	}
	_, res := runModelCmd(t, "/model reader off", app)
	if !strings.Contains(res, "off") {
		t.Errorf("reader off output = %q, want off notice", res)
	}
	if got := app.EffectiveReaderModel(); got != "" {
		t.Errorf("after off: EffectiveReaderModel = %q, want empty", got)
	}
	// Setting a model after off re-enables.
	_, _ = runModelCmd(t, "/model reader cheap", app)
	if got := app.EffectiveReaderModel(); got != "cheap" {
		t.Errorf("after re-enable: EffectiveReaderModel = %q, want cheap", got)
	}
}

func TestModelReader_ShowLine(t *testing.T) {
	app := newTestApp("http://unused", newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
	_, res := runModelCmd(t, "/model reader", app)
	if !strings.Contains(res, "reader:") {
		t.Errorf("/model reader output = %q, want a reader line", res)
	}
	if !strings.Contains(res, "off") {
		t.Errorf("/model reader output = %q, want off when unset", res)
	}
}

func TestModelReader_PlainListsRoles(t *testing.T) {
	app := newTestApp("http://unused", newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
	_, res := runModelCmd(t, "/model", app)
	if !strings.Contains(res, "model:") {
		t.Errorf("plain /model = %q, want model line", res)
	}
	if !strings.Contains(res, "reader:") {
		t.Errorf("plain /model = %q, want reader line", res)
	}
	if !strings.Contains(res, "writer: off") {
		t.Errorf("plain /model = %q, want writer: off line", res)
	}
}

func TestModelWriter_SetOffShowAndRepoState(t *testing.T) {
	withRepoStateDir(t)
	ws := t.TempDir()
	app := newTestApp("http://unused", newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
	app.Cfg.HostWorkDir = ws
	app.Cfg.ExecMode = "direct"
	app.Cfg.WorkDir = ws
	app.Cfg.Roles.Writer = &config.WriterRoleConfig{Model: "cfg-writer"}

	// Config fallback works.
	if got := app.EffectiveWriterModel(); got != "cfg-writer" {
		t.Fatalf("config fallback EffectiveWriterModel = %q, want cfg-writer", got)
	}
	// Plain /model lists main, reader, writer.
	_, plain := runModelCmd(t, "/model", app)
	if !strings.Contains(plain, "writer: cfg-writer") {
		t.Errorf("plain /model = %q, want writer: cfg-writer", plain)
	}
	// /model writer shows current writer model.
	_, show := runModelCmd(t, "/model writer", app)
	if !strings.Contains(show, "writer: cfg-writer") {
		t.Errorf("/model writer = %q, want writer: cfg-writer", show)
	}
	// /model writer <model> overrides config and persists.
	handled, setOut := runModelCmd(t, "/model writer claude-sonnet", app)
	if !handled || !strings.Contains(setOut, "claude-sonnet") {
		t.Errorf("/model writer set = (%v, %q)", handled, setOut)
	}
	if got := app.EffectiveWriterModel(); got != "claude-sonnet" {
		t.Errorf("after set EffectiveWriterModel = %q, want claude-sonnet", got)
	}
	st, err := LoadRepoState(ws)
	if err != nil || st == nil || st.WriterModel != "claude-sonnet" || st.WriterDisabled {
		t.Fatalf("RepoState after set = %+v, err=%v", st, err)
	}
	// /model writer off disables even when config has a writer model, and persists.
	_, offOut := runModelCmd(t, "/model writer off", app)
	if !strings.Contains(offOut, "off") {
		t.Errorf("/model writer off = %q, want off", offOut)
	}
	if got := app.EffectiveWriterModel(); got != "" {
		t.Errorf("after off EffectiveWriterModel = %q, want empty", got)
	}
	app2 := &App{Cfg: config.DefaultConfig()}
	app2.Cfg.HostWorkDir = ws
	app2.Cfg.ExecMode = "direct"
	app2.Cfg.WorkDir = ws
	app2.Cfg.Roles.Writer = &config.WriterRoleConfig{Model: "cfg-writer"}
	RestoreRepoStateApply(app2, mustLoadRepoState(t, ws))
	if got := app2.EffectiveWriterModel(); got != "" {
		t.Errorf("restored off writer must stay off, got %q", got)
	}
}

func TestFormatCostSummary_WriterTail(t *testing.T) {
	app := newBudgetApp(0, ioForRolesTest())
	app.Costs.RecordCategorized("src-main", "main", 1000, 500, 0.10, true, "exact", config.TokenDetail{})
	app.Costs.RecordCategorized("src-writer", "writer", 4000, 1200, 0.04, true, "exact", config.TokenDetail{})
	summary := app.FormatCostSummary()
	if !strings.Contains(summary, "main $") || !strings.Contains(summary, "writer $") {
		t.Errorf("summary with writer spend must split by role, got: %s", summary)
	}
}

func TestModelReader_ConfigFallback(t *testing.T) {
	app := newTestApp("http://unused", newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
	cfg := config.DefaultConfig()
	cfg.Roles.Reader.Model = "config-reader"
	app.Cfg = cfg
	if got := app.EffectiveReaderModel(); got != "config-reader" {
		t.Errorf("config fallback = %q, want config-reader", got)
	}
	// Override beats config.
	_, _ = runModelCmd(t, "/model reader session-reader", app)
	if got := app.EffectiveReaderModel(); got != "session-reader" {
		t.Errorf("override = %q, want session-reader", got)
	}
}

func TestModelReader_PersistedInRepoState(t *testing.T) {
	withRepoStateDir(t)
	ws := t.TempDir()
	app := newTestApp("http://unused", newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
	app.Cfg.HostWorkDir = ws
	app.Cfg.ExecMode = "direct"
	app.Cfg.WorkDir = ws

	_, _ = runModelCmd(t, "/model reader persisted-model", app)
	st, err := LoadRepoState(ws)
	if err != nil || st == nil {
		t.Fatalf("expected saved repo-state, got %+v, %v", st, err)
	}
	if st.ReaderModel != "persisted-model" {
		t.Errorf("RepoState.ReaderModel = %q, want persisted-model", st.ReaderModel)
	}
	if st.ReaderDisabled {
		t.Error("RepoState.ReaderDisabled must be false after a set")
	}
	// off persists the disabled flag.
	_, _ = runModelCmd(t, "/model reader off", app)
	st2, err := LoadRepoState(ws)
	if err != nil || st2 == nil {
		t.Fatalf("expected saved repo-state after off, got %+v, %v", st2, err)
	}
	if !st2.ReaderDisabled {
		t.Error("RepoState.ReaderDisabled must be true after off")
	}
	// After "off" the override is CLEARED, so the restore yields ""
	// for the model but ReaderDisabled=true — the reader stays off
	// (the C3 fix: "off" must not leave a stale override that survives
	// a restart).
	app2 := &App{Cfg: config.DefaultConfig()}
	app2.Cfg.HostWorkDir = ws
	app2.Cfg.ExecMode = "direct"
	app2.Cfg.WorkDir = ws
	RestoreRepoStateApply(app2, mustLoadRepoState(t, ws))
	if app2.ReaderModelOverride != "" {
		t.Errorf("restored ReaderModelOverride after off = %q, want cleared", app2.ReaderModelOverride)
	}
	if !app2.ReaderDisabled {
		t.Error("restored ReaderDisabled must be true")
	}
	// And a set → off → set cycle clears the disabled flag again.
	_, _ = runModelCmd(t, "/model reader re-enabled", app)
	st3, err := LoadRepoState(ws)
	if err != nil || st3 == nil {
		t.Fatalf("expected saved repo-state after re-set, got %+v, %v", st3, err)
	}
	if st3.ReaderDisabled || st3.ReaderModel != "re-enabled" {
		t.Errorf("re-set must clear ReaderDisabled and store the model, got %+v", st3)
	}
}

func TestModelReader_ResetBreakerOnSet(t *testing.T) {
	app := newTestApp("http://unused", newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
	app.Cfg.Roles.Reader.Model = "m"
	app.readerFallbackStreak = 3
	app.readerLatched = true
	_, _ = runModelCmd(t, "/model reader new-model", app)
	if app.readerLatched {
		t.Error("/model reader <model> must clear the breaker latch")
	}
	if app.readerFallbackStreak != 0 {
		t.Errorf("breaker streak = %d, want 0 after re-set", app.readerFallbackStreak)
	}
}

func TestFormatCostSummary_RolesTail(t *testing.T) {
	app := newBudgetApp(0, ioForRolesTest())
	app.Costs.RecordCategorized("src-main", "main", 1000, 500, 0.10, true, "exact", config.TokenDetail{})
	app.Costs.RecordCategorized("src-reader", "reader", 2000, 300, 0.02, true, "exact", config.TokenDetail{})
	summary := app.FormatCostSummary()
	if !strings.Contains(summary, "main $") || !strings.Contains(summary, "reader $") {
		t.Errorf("summary with reader spend must split by role, got: %s", summary)
	}
	// Without any reader record the summary is the single-line form (golden).
	app2 := newBudgetApp(0, ioForRolesTest())
	app2.Costs.RecordCategorized("src-main", "main", 1000, 500, 0.10, true, "exact", config.TokenDetail{})
	plain := app2.FormatCostSummary()
	if strings.Contains(plain, "reader $") {
		t.Errorf("summary without reader spend must not show a role tail, got: %s", plain)
	}
}

// ioForRolesTest returns a discard writer without importing io at every use.
func ioForRolesTest() discardW { return discardW{} }

type discardW struct{}

func (discardW) Write(p []byte) (int, error) { return len(p), nil }

func TestModelWriter_EndpointModelParsing(t *testing.T) {
	app := newTestApp("http://unused", newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
	app.Cfg.Endpoints = map[string]config.EndpointConfig{
		"cloud": {Kind: config.EndpointKindOpenAI, BaseURL: "http://127.0.0.1:9", Model: "m"},
	}
	handled, res := runModelCmd(t, "/model writer cloud:writer-x", app)
	if !handled || !strings.Contains(res, "cloud:writer-x") {
		t.Fatalf("handled=%v res=%q", handled, res)
	}
	if got := app.EffectiveWriterEndpoint(); got != "cloud" {
		t.Errorf("EffectiveWriterEndpoint = %q, want cloud", got)
	}
	if got := app.EffectiveWriterModel(); got != "writer-x" {
		t.Errorf("EffectiveWriterModel = %q, want writer-x", got)
	}
	// Plain model clears any stale role endpoint.
	_, res = runModelCmd(t, "/model writer writer-y", app)
	if !strings.Contains(res, "writer-y") {
		t.Errorf("res=%q", res)
	}
	if got := app.EffectiveWriterEndpoint(); got != "" {
		t.Errorf("plain <model> must clear endpoint, got %q", got)
	}
	// Colon model ids are not split when prefix is not an endpoint.
	_, _ = runModelCmd(t, "/model writer qwen2.5-coder:32b", app)
	if got := app.EffectiveWriterModel(); got != "qwen2.5-coder:32b" {
		t.Errorf("colon model must stay whole, got %q", got)
	}
	if got := app.EffectiveWriterEndpoint(); got != "" {
		t.Errorf("plain colon model must clear endpoint, got %q", got)
	}
	// Explicit endpoint + colon model id keeps both and appears in /model listing.
	_, _ = runModelCmd(t, "/model writer cloud:qwen2.5-coder:32b", app)
	_, res = runModelCmd(t, "/model", app)
	if !strings.Contains(res, "writer: cloud:qwen2.5-coder:32b") {
		t.Errorf("listing missing writer endpoint:model: %q", res)
	}
	// Off clears endpoint too.
	_, _ = runModelCmd(t, "/model writer off", app)
	if got := app.EffectiveWriterEndpoint(); got != "" {
		t.Errorf("off must clear endpoint, got %q", got)
	}
}

func TestModelReader_EndpointModelParsing(t *testing.T) {
	app := newTestApp("http://unused", newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
	app.Cfg.Endpoints = map[string]config.EndpointConfig{
		"local": {Kind: config.EndpointKindOpenAI, BaseURL: "http://127.0.0.1:9", Model: "m"},
	}
	_, res := runModelCmd(t, "/model reader local:cheap-x", app)
	if !strings.Contains(res, "local:cheap-x") {
		t.Errorf("res=%q", res)
	}
	if app.EffectiveReaderEndpoint() != "local" || app.EffectiveReaderModel() != "cheap-x" {
		t.Errorf("reader ep/model = %q/%q", app.EffectiveReaderEndpoint(), app.EffectiveReaderModel())
	}
	_, res = runModelCmd(t, "/model", app)
	if !strings.Contains(res, "reader: local:cheap-x") {
		t.Errorf("listing missing reader endpoint:model: %q", res)
	}
	// Local openai endpoint with no prices is marked unpriced.
	if !strings.Contains(res, "unpriced") {
		t.Errorf("listing must mark unpriced local endpoint: %q", res)
	}
}

func TestModelMain_EndpointModelAtomicSwitch(t *testing.T) {
	app := newTestApp("http://unused", newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
	app.Cfg.Endpoints = map[string]config.EndpointConfig{
		"openrouter": {Kind: config.EndpointKindOpenAI, BaseURL: "https://openrouter.ai/api", Model: "default-or"},
		"google-ep":  {Kind: config.EndpointKindGoogle, BaseURL: "https://generativelanguage.googleapis.com", Model: "default-google"},
	}

	// 1. Switch using alias or:meta/muse-ember-1.1
	handled, res := runModelCmd(t, "/model or:meta/muse-ember-1.1", app)
	if !handled {
		t.Fatal("/model with alias was not handled")
	}
	if !strings.Contains(res, "meta/muse-ember-1.1") {
		t.Errorf("expected res to name target model, got %q", res)
	}
	if app.Cfg.EndpointName != "openrouter" {
		t.Errorf("expected EndpointName to be openrouter, got %q", app.Cfg.EndpointName)
	}
	if app.EffectiveModel() != "meta/muse-ember-1.1" {
		t.Errorf("expected EffectiveModel to be meta/muse-ember-1.1, got %q", app.EffectiveModel())
	}

	// 2. Direct /backend with endpoint:model
	handled, _ = runModelCmd(t, "/backend google-ep:gemini-2.5-flash", app)
	if !handled {
		t.Fatal("/backend with ep:model was not handled")
	}
	if app.Cfg.EndpointName != "google-ep" {
		t.Errorf("expected EndpointName to be google-ep, got %q", app.Cfg.EndpointName)
	}
	if app.EffectiveModel() != "gemini-2.5-flash" {
		t.Errorf("expected EffectiveModel to be gemini-2.5-flash, got %q", app.EffectiveModel())
	}
}
