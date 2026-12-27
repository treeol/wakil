package wiring

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/treeol/wakil/internal/agent"
	"github.com/treeol/wakil/internal/config"
)

// newGoogleMockServer records every request path under a mutex and answers
// with a minimal valid Google Gemini SSE response.
func newGoogleMockServer(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	paths := []string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}\n\n")
	}))
	t.Cleanup(srv.Close)
	snapshot := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), paths...)
	}
	return srv, snapshot
}

func googleTestConfig(ws string, srv *httptest.Server) config.Config {
	cfg := config.DefaultConfig()
	ep := config.EndpointConfig{Kind: config.EndpointKindGoogle, BaseURL: srv.URL, Model: "gemini-flash-latest", AuthHeader: "Bearer test-key"}
	cfg.EndpointName = "google"
	cfg.Endpoint = ep
	cfg.Endpoints = map[string]config.EndpointConfig{"google": ep}
	cfg.BaseURL = srv.URL
	cfg.Model = "gemini-flash-latest"
	cfg.APIKey = "test-key"
	cfg.ExecMode = "direct"
	cfg.WorkDir = ws
	cfg.HostWorkDir = ws
	return cfg
}

func saveGoogleRepoState(t *testing.T, ws string, auto bool) {
	t.Helper()
	app := &agent.App{Cfg: config.Config{WorkDir: ws, HostWorkDir: ws, ExecMode: "direct"}}
	app.SaveRepoState(func(s *agent.RepoState) {
		s.EndpointName = "google"
		s.Model = "gemini-4-neon"
		s.AutoApprove = auto
	})
	st, err := agent.LoadRepoState(ws)
	if err != nil || st == nil || st.Model != "gemini-4-neon" || st.EndpointName != "google" {
		t.Fatalf("saved RepoState = %+v, err=%v", st, err)
	}
}

func setupGoogleManager(t *testing.T, cfg config.Config) *conversationManager {
	t.Helper()
	mgr, err := NewConversationManager(cfg, fakeExec{}, managerPrincipal())
	if err != nil {
		t.Fatalf("NewConversationManager: %v", err)
	}
	cm, ok := mgr.(*conversationManager)
	if !ok {
		t.Fatalf("manager type %T, want *conversationManager", mgr)
	}
	return cm
}

func assertWireModel(t *testing.T, snapshot func() []string, since int) {
	t.Helper()
	got := snapshot()
	if since < 0 || since > len(got) {
		since = 0
	}
	recent := got[since:]
	want := "/models/gemini-4-neon:streamGenerateContent"
	matched := 0
	for _, p := range recent {
		if !strings.Contains(p, ":streamGenerateContent") {
			continue
		}
		if !strings.HasSuffix(p, want) {
			t.Fatalf("unexpected streamGenerateContent wire path %q (want suffix %q); all paths=%v", p, want, got)
		}
		matched++
	}
	if matched == 0 {
		t.Fatalf("no wire request to %s since index %d; all paths=%v recent=%v", want, since, got, recent)
	}
}

func sendAndAssertWireModel(t *testing.T, app *agent.App, snapshot func() []string) {
	t.Helper()
	if got := app.EffectiveModel(); got != "gemini-4-neon" {
		t.Fatalf("EffectiveModel() = %q, want gemini-4-neon", got)
	}
	since := len(snapshot())
	ans, err := app.Send(context.Background(), "hi")
	if err != nil {
		t.Fatalf("Send failed: %v", err)
	}
	if strings.TrimSpace(ans) != "ok" {
		t.Fatalf("Send answer = %q, want %q", ans, "ok")
	}
	assertWireModel(t, snapshot, since)
}

func TestFreshStartupRepoStateModelMatchesWireRequest(t *testing.T) {
	t.Setenv("WAKIL_SESSIONS_DIR", t.TempDir())
	t.Setenv("WAKIL_REPO_STATE_DIR", t.TempDir())
	srv, snapshot := newGoogleMockServer(t)
	ws := t.TempDir()
	saveGoogleRepoState(t, ws, false)

	cm := setupGoogleManager(t, googleTestConfig(ws, srv))
	ctx := context.Background()
	f, err := cm.NewConversation(ctx, managerPrincipal(), nil)
	if err != nil {
		t.Fatalf("NewConversation: %v", err)
	}
	defer func() { _ = cm.Close(f) }()
	wf := f.(*wiringFacade)

	if got := f.Info().EffectiveModel; got != "gemini-4-neon" {
		t.Fatalf("facade Info().EffectiveModel = %q, want gemini-4-neon", got)
	}
	sendAndAssertWireModel(t, wf.app, snapshot)
}

func TestNewAndHandoffPreserveActiveWireModel(t *testing.T) {
	t.Setenv("WAKIL_SESSIONS_DIR", t.TempDir())
	t.Setenv("WAKIL_REPO_STATE_DIR", t.TempDir())
	srv, snapshot := newGoogleMockServer(t)
	ws := t.TempDir()
	saveGoogleRepoState(t, ws, false)

	cm := setupGoogleManager(t, googleTestConfig(ws, srv))
	ctx := context.Background()

	f1, err := cm.NewConversation(ctx, managerPrincipal(), nil)
	if err != nil {
		t.Fatalf("first NewConversation: %v", err)
	}
	defer func() { _ = cm.Close(f1) }()
	sendAndAssertWireModel(t, f1.(*wiringFacade).app, snapshot)

	// /new rotation.
	f2, err := cm.NewConversation(ctx, managerPrincipal(), f1)
	if err != nil {
		t.Fatalf("rotated NewConversation (/new): %v", err)
	}
	defer func() { _ = cm.Close(f2) }()
	sendAndAssertWireModel(t, f2.(*wiringFacade).app, snapshot)

	// /handoff rotation.
	f3, err := cm.HandoffConversation(ctx, managerPrincipal(), f2, false)
	if err != nil {
		t.Fatalf("HandoffConversation: %v", err)
	}
	defer func() { _ = cm.Close(f3) }()
	sendAndAssertWireModel(t, f3.(*wiringFacade).app, snapshot)
}

func TestAutoModeDisplayedModelMatchesDispatchedWireModel(t *testing.T) {
	t.Setenv("WAKIL_SESSIONS_DIR", t.TempDir())
	t.Setenv("WAKIL_REPO_STATE_DIR", t.TempDir())
	srv, snapshot := newGoogleMockServer(t)
	ws := t.TempDir()
	saveGoogleRepoState(t, ws, true)

	cm := setupGoogleManager(t, googleTestConfig(ws, srv))
	ctx := context.Background()
	f, err := cm.NewConversation(ctx, managerPrincipal(), nil)
	if err != nil {
		t.Fatalf("NewConversation: %v", err)
	}
	defer func() { _ = cm.Close(f) }()
	wf := f.(*wiringFacade)

	if !f.Consent().AutoApprove {
		t.Fatalf("facade Consent().AutoApprove = false, want true (restored from RepoState)")
	}
	if got := f.Info().EffectiveModel; got != "gemini-4-neon" {
		t.Fatalf("facade Info().EffectiveModel = %q, want gemini-4-neon", got)
	}
	sendAndAssertWireModel(t, wf.app, snapshot)
}
