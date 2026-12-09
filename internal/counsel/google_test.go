package counsel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/proxy"
)

func TestCallMemberGoogle(t *testing.T) {
	var gotPath, gotQuery, gotKey, gotAuth string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotKey = r.Header.Get("x-goog-api-key")
		gotAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"LGTM — no bugs.\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":200,\"candidatesTokenCount\":40,\"thoughtsTokenCount\":15,\"cachedContentTokenCount\":50},\"modelVersion\":\"gemini-2.5-pro-001\"}\n\n")
	}))
	defer srv.Close()

	ccfg := PanelCallConfig{
		MaxTokens:     4096,
		GoogleBaseURL: srv.URL,
		Reasoning:     &config.ReasoningSpec{Effort: "medium"},
	}
	ans, usage, err := callMember(context.Background(), "google", "gemini-2.5-pro", "review?", "briefing body", "", ccfg, map[string]string{"google": "AIzaGoogleKey"})
	if err != nil {
		t.Fatalf("callMember(google): %v", err)
	}
	if ans != "LGTM — no bugs." {
		t.Fatalf("ans = %q", ans)
	}
	if gotPath != "/v1beta/models/gemini-2.5-pro:streamGenerateContent" || gotQuery != "alt=sse" {
		t.Errorf("path=%q query=%q", gotPath, gotQuery)
	}
	if gotKey != "AIzaGoogleKey" || gotAuth != "" {
		t.Errorf("x-goog-api-key=%q Authorization=%q", gotKey, gotAuth)
	}
	if usage.InputTokens != 200 || usage.OutputTokens != 55 || usage.ReasoningTokens != 15 || usage.CachedTokens != 50 {
		t.Errorf("usage = %+v", usage)
	}
	gc, _ := gotBody["generationConfig"].(map[string]any)
	if gc == nil || gc["thinkingConfig"] == nil {
		t.Errorf("expected generationConfig.thinkingConfig in %v", gotBody)
	}
}

func TestCallMemberGoogleMissingKeyNeverFallsBackToOpenRouter(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	ccfg := PanelCallConfig{GoogleBaseURL: srv.URL, MaxTokens: 4096}
	_, _, err := callMember(context.Background(), "google", "gemini-2.5-pro", "q", "b", "", ccfg, map[string]string{"openrouter": "sk-or-secret"})
	if err == nil || !strings.Contains(err.Error(), "missing API key") {
		t.Fatalf("expected missing API key error, got %v", err)
	}
	if called {
		t.Fatal("HTTP request must not be sent when google key is missing")
	}
}

func TestCallMemberGooglePolicyRefused(t *testing.T) {
	ccfg := PanelCallConfig{
		GoogleBaseURL: "https://generativelanguage.googleapis.com",
		Transport:     &proxy.Client{ZDR: "on"},
		MaxTokens:     4096,
	}
	_, _, err := callMember(context.Background(), "google", "gemini-2.5-pro", "q", "b", "", ccfg, map[string]string{"google": "AIzaKey"})
	if err == nil {
		t.Fatal("expected ZDR policy refusal on google host, got nil")
	}
}

func TestCallMemberGoogleMaxTokensTruncation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"partial\"}]},\"finishReason\":\"MAX_TOKENS\"}],\"usageMetadata\":{\"promptTokenCount\":100,\"candidatesTokenCount\":50}}\n\n")
	}))
	defer srv.Close()

	ccfg := PanelCallConfig{GoogleBaseURL: srv.URL, MaxTokens: 4096}
	_, usage, err := callMember(context.Background(), "google", "gemini-2.5-pro", "q", "b", "", ccfg, map[string]string{"google": "AIzaKey"})
	var inc *IncompleteReplyError
	if !errors.As(err, &inc) || !inc.Length {
		t.Fatalf("expected IncompleteReplyError(Length=true), got %v", err)
	}
	if usage.InputTokens != 100 || usage.OutputTokens != 50 {
		t.Errorf("usage not preserved on truncation: %+v", usage)
	}
}

func TestRunPanelGoogleServerToolsSkippedNote(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Looks good.\"}]},\"finishReason\":\"STOP\"}]}\n\n")
	}))
	defer srv.Close()

	ccfg := PanelCallConfig{
		GoogleBaseURL: srv.URL,
		MaxTokens:     4096,
		ServerTools:   []string{"openrouter:web_search"},
	}
	res := RunPanel(context.Background(), []string{"google:gemini-2.5-pro"}, "panel", "check?", "briefing", ccfg, map[string]string{"google": "AIzaKey"})
	if len(res) != 1 || res[0].Err != nil {
		t.Fatalf("results = %+v", res)
	}
	if !strings.Contains(res[0].ServerToolsSkippedNote, "openrouter:web_search") {
		t.Errorf("ServerToolsSkippedNote = %q", res[0].ServerToolsSkippedNote)
	}
	formatted := FormatPanelResult(res)
	if !strings.Contains(formatted, "[note: OpenRouter server tools (openrouter:web_search) skipped for google:gemini-2.5-pro]") {
		t.Errorf("formatted missing skipped-tools note:\n%s", formatted)
	}
}

func TestParseModelPrefixGeminiAliasAndNoLeak(t *testing.T) {
	if prov, model := ParseModelPrefix("gemini:gemini-2.5-pro"); prov != "google" || model != "gemini-2.5-pro" {
		t.Fatalf("ParseModelPrefix = (%q, %q)", prov, model)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("Google API key leaked to non-Google Transport BaseURL")
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, _ = callGoogle(ctx, "gemini-2.5-pro", "AIzaSecret", "q", "b", "", PanelCallConfig{
		Transport: &proxy.Client{BaseURL: srv.URL, Kind: proxy.KindOpenAI, HTTP: srv.Client()},
		MaxTokens: 1024,
	})
}

func TestResolveContextLengthGoogle(t *testing.T) {
	if got := ResolveContextLength(context.Background(), "gemini-2.5-pro"); got != 1_048_576 {
		t.Fatalf("ResolveContextLength(gemini-2.5-pro) = %d, want 1048576", got)
	}
}

func TestGooglePanelDebugCapture(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WAKIL_DEBUG_REQUESTS", dir)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"LGTM — no bugs.\"}]},\"finishReason\":\"STOP\"}],\"modelVersion\":\"gemini-2.5-pro\"}\n\n")
	}))
	defer srv.Close()

	_, _, err := callGoogle(context.Background(), "gemini-2.5-pro", "AIzaSy-secret-key-test", "check this", "briefing", "", PanelCallConfig{GoogleBaseURL: srv.URL, Transport: &proxy.Client{HTTP: srv.Client()}})
	if err != nil {
		t.Fatalf("callGoogle: %v", err)
	}
	files, err := filepath.Glob(filepath.Join(dir, "panel-google-*.json"))
	if err != nil {
		t.Fatalf("Glob: %v", err)
	}
	if len(files) != 1 {
		t.Fatalf("Glob found %d files, want 1: %v", len(files), files)
	}
	info, err := os.Stat(files[0])
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 600", info.Mode().Perm())
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !strings.Contains(string(raw), `"http_status": 200`) {
		t.Errorf("capture missing http_status 200:\n%s", raw)
	}
	if !strings.Contains(string(raw), `"request_body"`) {
		t.Errorf("capture missing request_body:\n%s", raw)
	}
	if strings.Contains(string(raw), "AIzaSy-secret-key-test") {
		t.Errorf("capture leaks API key:\n%s", raw)
	}
}

func TestGoogleServerToolsPassedAndSourcesAppended(t *testing.T) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Checked docs.\"}]},\"finishReason\":\"STOP\",\"groundingMetadata\":{\"webSearchQueries\":[\"go 1.26\"],\"groundingChunks\":[{\"web\":{\"uri\":\"https://go.dev\",\"title\":\"Go\"}}]}}]}\n\n")
	}))
	defer srv.Close()

	text, usage, err := callGoogle(context.Background(), "gemini-2.5-pro", "AIzaKey", "check?", "briefing", "", PanelCallConfig{
		GoogleBaseURL: srv.URL,
		MaxTokens:     4096,
		ServerTools:   []string{"google:search", "google:url_context", "openrouter:web_search"},
	})
	if err != nil {
		t.Fatalf("callGoogle: %v", err)
	}
	if usage.WebSearchRequests != 1 {
		t.Errorf("usage.WebSearchRequests = %d, want 1", usage.WebSearchRequests)
	}
	if !strings.Contains(text, "Checked docs.") || !strings.Contains(text, "https://go.dev") {
		t.Errorf("text = %q, want Checked docs. and https://go.dev", text)
	}
	if len(bodies) != 1 {
		t.Fatalf("bodies = %d, want 1", len(bodies))
	}
	if !strings.Contains(bodies[0], `"googleSearch":{}`) {
		t.Errorf("request body missing \"googleSearch\":{}:\n%s", bodies[0])
	}
	if !strings.Contains(bodies[0], `"urlContext":{}`) {
		t.Errorf("request body missing \"urlContext\":{}:\n%s", bodies[0])
	}
	if strings.Contains(bodies[0], "openrouter:web_search") {
		t.Errorf("request body contains openrouter:web_search:\n%s", bodies[0])
	}

	res := RunPanel(context.Background(), []string{"google:gemini-2.5-pro"}, "panel", "check?", "briefing", PanelCallConfig{
		GoogleBaseURL: srv.URL,
		MaxTokens:     4096,
		ServerTools:   []string{"google:search"},
	}, map[string]string{"google": "AIzaKey"})
	if len(res) != 1 || res[0].Err != nil {
		t.Fatalf("results = %+v", res)
	}
	if res[0].ServerToolsSkippedNote != "" {
		t.Errorf("ServerToolsSkippedNote = %q, want empty", res[0].ServerToolsSkippedNote)
	}
}
