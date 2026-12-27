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

// newGoogleMockServer records every request path and answers with a minimal
// valid Google Gemini SSE response.
func newGoogleMockServer(t *testing.T) (*httptest.Server, *[]string) {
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
	return srv, &paths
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

func snapshotPaths(paths *[]string) []string {
	return append([]string(nil), (*paths)...)
}

func assertWireModel(t *testing.T, paths *[]string, since int) {
	t.Helper()
	got := snapshotPaths(paths)
	if since < 0 || since > len(got) {
		since = 0
	}
	recent := got[since:]
	want := "/models/gemini-4-neon:streamGenerateContent"
	for _, p := range recent {
		if strings.Contains(p, want) {
			return
		}
	}
	t.Fatalf("no wire request to %s since index %d; all paths=%v recent=%v", want, since, got, recent)
}

func sendAndAssertWireModel(t *testing.T, app *agent.App, paths *[]string) {
	t.Helper()
	if got := app.EffectiveModel(); got != "gemini-4-neon" {
		t.Fatalf("EffectiveModel() = %q, want gemini-4-neon", got)
	}
	since := len(snapshotPaths(paths))
	if _, err := app.Send(context.Background(), "hi"); err != nil {
		t.Logf("Send returned error (path assertion still applies): %v", err)
	}
	assertWireModel(t, paths, since)
}

func TestFreshStartupRepoStateModelMatchesWireRequest(t *testing.T) {
	t.Setenv("WAKIL_SESSIONS_DIR", t.TempDir())
	t.Setenv("WAKIL_REPO_STATE_DIR", t.TempDir())
	srv, paths := newGoogleMockServer(t)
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

	// Manager startup restore applies RepoState; also exercise the explicit
	// exported apply path idempotently before sending.
	st, err := agent.LoadRepoState(ws)
	if err != nil {
		t.Fatalf("LoadRepoState: %v", err)
	}
	agent.RestoreRepoStateApply(wf.app, st)

	if got := wf.app.EffectiveModel(); got != "gemini-4-neon" {
		t.Fatalf("EffectiveModel() = %q, want gemini-4-neon", got)
	}
	since := len(snapshotPaths(paths))
	if _, err := wf.app.Send(ctx, "hi"); err != nil {
		t.Logf("Send returned error (path assertion still applies): %v", err)
	}
	assertWireModel(t, paths, since)
	for _, p := range snapshotPaths(paths) {
		if strings.Contains(p, "/models/gemini-flash-latest:streamGenerateContent") {
			t.Fatalf("wire hit configured flash model, paths=%v", snapshotPaths(paths))
		}
	}
}

func TestNewAndHandoffPreserveActiveWireModel(t *testing.T) {
	t.Setenv("WAKIL_SESSIONS_DIR", t.TempDir())
	t.Setenv("WAKIL_REPO_STATE_DIR", t.TempDir())
	srv, paths := newGoogleMockServer(t)
	ws := t.TempDir()
	saveGoogleRepoState(t, ws, false)

	cm := setupGoogleManager(t, googleTestConfig(ws, srv))
	ctx := context.Background()

	f1, err := cm.NewConversation(ctx, managerPrincipal(), nil)
	if err != nil {
		t.Fatalf("first NewConversation: %v", err)
	}
	defer func() { _ = cm.Close(f1) }()
	sendAndAssertWireModel(t, f1.(*wiringFacade).app, paths)

	// /new rotation.
	f2, err := cm.NewConversation(ctx, managerPrincipal(), f1)
	if err != nil {
		t.Fatalf("rotated NewConversation (/new): %v", err)
	}
	defer func() { _ = cm.Close(f2) }()
	sendAndAssertWireModel(t, f2.(*wiringFacade).app, paths)

	// /handoff rotation.
	f3, err := cm.HandoffConversation(ctx, managerPrincipal(), f2, false)
	if err != nil {
		t.Fatalf("HandoffConversation: %v", err)
	}
	defer func() { _ = cm.Close(f3) }()
	sendAndAssertWireModel(t, f3.(*wiringFacade).app, paths)
}

func TestAutoModeDisplayedModelMatchesDispatchedWireModel(t *testing.T) {
	t.Setenv("WAKIL_SESSIONS_DIR", t.TempDir())
	t.Setenv("WAKIL_REPO_STATE_DIR", t.TempDir())
	srv, paths := newGoogleMockServer(t)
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

	if wf.app.Consent().AutoApprove != true {
		// Fallback explicitly sanctioned by the spec if restore did not apply it.
		wf.app.SetAutoApprove(true)
	}
	if !f.Consent().AutoApprove {
		t.Fatalf("facade Consent().AutoApprove = false, want true")
	}
	if got := f.Info().EffectiveModel; got != "gemini-4-neon" {
		t.Fatalf("facade Info().EffectiveModel = %q, want gemini-4-neon", got)
	}
	sendAndAssertWireModel(t, wf.app, paths)
}
