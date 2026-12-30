package agent

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/proxy"
)

const derivedOAuthWant = "Bearer oauth-token"

func derivedOAuthSource() proxy.AuthSource {
	return func(context.Context) (string, string, error) {
		return "Authorization", derivedOAuthWant, nil
	}
}

type derivedAuthCapture struct {
	mu   sync.Mutex
	auth string
}

func (c *derivedAuthCapture) handler(w http.ResponseWriter, r *http.Request) {
	if !strings.HasSuffix(r.URL.Path, "/v1/chat/completions") {
		http.NotFound(w, r)
		return
	}
	_, _ = io.Copy(io.Discard, r.Body)
	c.mu.Lock()
	c.auth = r.Header.Get("Authorization")
	c.mu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	summary := `{"objective":"check","findings":[{"summary":"done","location":"","kind":"fact","weight":"low"}]}`
	fmt.Fprint(w, "data: "+contentChunk(summary)+"\n\ndata: [DONE]\n\n")
}

func (c *derivedAuthCapture) get() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.auth
}

func derivedOAuthApp(t *testing.T, srv *httptest.Server) *App {
	t.Helper()
	app := newTestApp(srv.URL, newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
	app.Client.Kind = proxy.KindOpenAI
	app.Client.Model = "parent-model"
	app.Client.ConfiguredModel = "parent-model"
	app.Client.AuthHeader = ""
	app.Client.AuthSource = derivedOAuthSource()
	app.Client.HTTP = srv.Client()
	app.CtxLimit = ContextLimit{NCtx: 99999, Source: "backend"}
	return app
}

func derivedStream(t *testing.T, client *proxy.Client) {
	t.Helper()
	if client == nil {
		t.Fatal("derived client is nil")
	}
	_, err := client.Stream(context.Background(), []proxy.Message{{Role: "user", Content: StrPtr("hi")}}, nil, nil, nil)
	if err != nil {
		t.Fatalf("derived client Stream: %v", err)
	}
}

func TestDerivedOAuthInheritedSubagent(t *testing.T) {
	cap := &derivedAuthCapture{}
	srv := httptest.NewServer(http.HandlerFunc(cap.handler))
	defer srv.Close()
	app := derivedOAuthApp(t, srv)

	if view, inherited := app.resolveSubagentEndpointView(""); !inherited || view.authSource == nil {
		t.Fatalf("inherit view: inherited=%v authSource nil=%v, want true/non-nil", inherited, view.authSource == nil)
	}
	app.dispatchSubagent(context.Background(), "check", io.Discard, "", "", "", "", nil)
	if got := cap.get(); got != derivedOAuthWant {
		t.Errorf("subagent Authorization = %q, want %q", got, derivedOAuthWant)
	}
}

func TestDerivedOAuthInheritedReader(t *testing.T) {
	cap := &derivedAuthCapture{}
	srv := httptest.NewServer(http.HandlerFunc(cap.handler))
	defer srv.Close()
	app := derivedOAuthApp(t, srv)

	client := app.readerBuildClient("reader-model")
	if client == nil {
		t.Fatal("readerBuildClient returned nil")
	}
	if client.AuthSource == nil {
		t.Fatal("reader client AuthSource = nil, want inherited OAuth source")
	}
	derivedStream(t, client)
	if got := cap.get(); got != derivedOAuthWant {
		t.Errorf("reader Authorization = %q, want %q", got, derivedOAuthWant)
	}
}

func TestDerivedOAuthInheritedWriter(t *testing.T) {
	cap := &derivedAuthCapture{}
	srv := httptest.NewServer(http.HandlerFunc(cap.handler))
	defer srv.Close()
	app := derivedOAuthApp(t, srv)
	app.Cfg.Roles.Writer = &config.WriterRoleConfig{Model: "ilm"}

	view, backend, ok := app.writerEndpointSnapshot()
	if !ok {
		t.Fatal("writerEndpointSnapshot not ok for inherit")
	}
	if view.authSource == nil {
		t.Fatal("writer view authSource = nil, want inherited OAuth source")
	}
	child := app.buildWriterChildWithExecutor(context.Background(), "ilm", nil, "writer-oauth", nil, nil, view, backend)
	if child == nil || child.Client == nil {
		t.Fatal("writer child/client nil")
	}
	derivedStream(t, child.Client)
	if got := cap.get(); got != derivedOAuthWant {
		t.Errorf("writer Authorization = %q, want %q", got, derivedOAuthWant)
	}
}

func TestDerivedOAuthInheritedSideQuestion(t *testing.T) {
	cap := &derivedAuthCapture{}
	srv := httptest.NewServer(http.HandlerFunc(cap.handler))
	defer srv.Close()
	app := derivedOAuthApp(t, srv)

	client := app.cloneClientForSideQuestion()
	if client == nil {
		t.Fatal("cloneClientForSideQuestion returned nil")
	}
	if client.AuthSource == nil {
		t.Fatal("side-question client AuthSource = nil, want inherited OAuth source")
	}
	derivedStream(t, client)
	if got := cap.get(); got != derivedOAuthWant {
		t.Errorf("side_question Authorization = %q, want %q", got, derivedOAuthWant)
	}
}

func derivedDistinctSetup(t *testing.T) (*App, *derivedAuthCapture, *httptest.Server) {
	t.Helper()
	altCap := &derivedAuthCapture{}
	altSrv := httptest.NewServer(http.HandlerFunc(altCap.handler))
	t.Cleanup(altSrv.Close)
	mainSrv := httptest.NewServer(http.HandlerFunc((&derivedAuthCapture{}).handler))
	t.Cleanup(mainSrv.Close)

	app := derivedOAuthApp(t, mainSrv)
	app.Cfg.Endpoints = map[string]config.EndpointConfig{
		"alt": {Kind: config.EndpointKindOpenAI, BaseURL: altSrv.URL, Model: "alt-model", AuthHeader: "Bearer alt-key"},
	}
	return app, altCap, altSrv
}

func TestDerivedOAuthDistinctSubagentEndpointNoLeak(t *testing.T) {
	app, altCap, _ := derivedDistinctSetup(t)
	app.Cfg.SubagentEndpoint = "alt"

	view, inherited := app.resolveSubagentEndpointView("alt")
	if inherited {
		t.Fatal("distinct endpoint view reported inherited=true")
	}
	if view.authSource != nil {
		t.Fatal("distinct endpoint view authSource non-nil: main OAuth token would leak")
	}
	app.dispatchSubagent(context.Background(), "check", io.Discard, "", "", "", "", nil)
	if got := altCap.get(); got != "Bearer alt-key" {
		t.Errorf("distinct subagent Authorization = %q, want Bearer alt-key", got)
	}
}

func TestDerivedOAuthDistinctReaderEndpointNoLeak(t *testing.T) {
	app, altCap, altSrv := derivedDistinctSetup(t)
	app.Cfg.Roles.Reader.Endpoint = "alt"
	app.grantBackendConsent(fmt.Sprintf("%q|%q|%q|%q", "reader", "alt", altSrv.URL, ""))

	client := app.readerBuildClient("reader-model")
	if client == nil {
		t.Fatal("readerBuildClient for distinct endpoint returned nil")
	}
	if client.AuthSource != nil {
		t.Fatal("distinct reader client AuthSource non-nil: main OAuth token would leak")
	}
	derivedStream(t, client)
	if got := altCap.get(); got != "Bearer alt-key" {
		t.Errorf("distinct reader Authorization = %q, want Bearer alt-key", got)
	}
}

func TestDerivedOAuthDistinctWriterEndpointNoLeak(t *testing.T) {
	app, altCap, altSrv := derivedDistinctSetup(t)
	app.Cfg.Roles.Writer = &config.WriterRoleConfig{Model: "alt-model", Endpoint: "alt"}
	app.grantBackendConsent(fmt.Sprintf("%q|%q|%q|%q", "writer", "alt", altSrv.URL, ""))

	view, backend, ok := app.writerEndpointSnapshot()
	if !ok {
		t.Fatal("writerEndpointSnapshot not ok for distinct endpoint")
	}
	if view.authSource != nil {
		t.Fatal("distinct writer view authSource non-nil: main OAuth token would leak")
	}
	child := app.buildWriterChildWithExecutor(context.Background(), "alt-model", nil, "writer-alt", nil, nil, view, backend)
	if child == nil || child.Client == nil {
		t.Fatal("writer child/client nil")
	}
	if child.Client.AuthSource != nil {
		t.Fatal("distinct writer client AuthSource non-nil: main OAuth token would leak")
	}
	derivedStream(t, child.Client)
	if got := altCap.get(); got != "Bearer alt-key" {
		t.Errorf("distinct writer Authorization = %q, want Bearer alt-key", got)
	}
}

// setupNamedMainOAuthApp configures the "main" named endpoint to match the
// live client exactly (URL and kind), so it is the live main target under
// a named-endpoint lookup.
func setupNamedMainOAuthApp(t *testing.T, srv *httptest.Server) *App {
	t.Helper()
	app := derivedOAuthApp(t, srv)
	app.Cfg.EndpointName = "main"
	if app.Cfg.Endpoints == nil {
		app.Cfg.Endpoints = map[string]config.EndpointConfig{}
	}
	app.Cfg.Endpoints["main"] = config.EndpointConfig{
		Kind:    config.EndpointKindOpenAI,
		BaseURL: app.Client.BaseURL,
		Model:   app.Client.Model,
	}
	return app
}

func TestDerivedOAuthNamedMainSubagentEndpoint(t *testing.T) {
	cap := &derivedAuthCapture{}
	srv := httptest.NewServer(http.HandlerFunc(cap.handler))
	defer srv.Close()
	app := setupNamedMainOAuthApp(t, srv)
	app.Cfg.SubagentEndpoint = "main"

	view, inherited := app.resolveSubagentEndpointView("main")
	if inherited {
		t.Fatal("named-main endpoint view reported inherited=true")
	}
	if view.authSource == nil {
		t.Fatal("named-main endpoint view authSource = nil, want inherited OAuth source")
	}
	app.dispatchSubagent(context.Background(), "check", io.Discard, "", "", "", "", nil)
	if got := cap.get(); got != derivedOAuthWant {
		t.Errorf("named-main subagent Authorization = %q, want %q", got, derivedOAuthWant)
	}
}

func TestDerivedOAuthNamedMainRaterClient(t *testing.T) {
	cap := &derivedAuthCapture{}
	srv := httptest.NewServer(http.HandlerFunc(cap.handler))
	defer srv.Close()
	app := setupNamedMainOAuthApp(t, srv)
	app.Cfg.ContextPruneRater = "main"

	client := app.raterClient()
	if client == nil {
		t.Fatal("raterClient for named-main returned nil")
	}
	if client.AuthSource == nil {
		t.Fatal("named-main rater client AuthSource = nil, want inherited OAuth source")
	}
	derivedStream(t, client)
	if got := cap.get(); got != derivedOAuthWant {
		t.Errorf("named-main rater Authorization = %q, want %q", got, derivedOAuthWant)
	}
}

func TestDerivedOAuthDistinctRaterEndpointNoLeak(t *testing.T) {
	app, altCap, _ := derivedDistinctSetup(t)
	app.Cfg.ContextPruneRater = "alt"

	client := app.raterClient()
	if client == nil {
		t.Fatal("raterClient for distinct endpoint returned nil")
	}
	if client.AuthSource != nil {
		t.Fatal("distinct rater client AuthSource non-nil: main OAuth token would leak")
	}
	derivedStream(t, client)
	if got := altCap.get(); got != "Bearer alt-key" {
		t.Errorf("distinct rater Authorization = %q, want Bearer alt-key", got)
	}
}
