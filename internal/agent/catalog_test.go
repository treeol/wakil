package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/config"
)

func catalogTestConfig() config.Config {
	return config.Config{
		DefaultEndpoint: "openrouter",
		Endpoints: map[string]config.EndpointConfig{
			"local": {
				Kind:    config.EndpointKindOpenAI,
				BaseURL: "http://localhost:11434",
				Model:   "qwen2.5-coder:32b",
			},
			"openrouter": {
				Kind:    config.EndpointKindOpenAI,
				BaseURL: "https://openrouter.ai/api",
				Model:   "anthropic/claude-sonnet-4-6",
			},
			"google-ep": {
				Kind:    config.EndpointKindGoogle,
				BaseURL: "https://generativelanguage.googleapis.com",
				Model:   "gemini-2.5-pro",
			},
			"fast-openai": {
				Kind:    config.EndpointKindOpenAI,
				BaseURL: "https://api.openai.com/v1",
				Model:   "gpt-4o-mini",
			},
			"empty-model": {
				Kind:    config.EndpointKindOpenAI,
				BaseURL: "http://localhost:9999",
			},
		},
	}
}

func assertContains(t *testing.T, got []string, wants ...string) {
	t.Helper()
	set := make(map[string]bool, len(got))
	for _, g := range got {
		set[g] = true
	}
	for _, want := range wants {
		if !set[want] {
			t.Errorf("candidates %v missing %q", got, want)
		}
	}
}

func assertNotContains(t *testing.T, got []string, unwanted ...string) {
	t.Helper()
	set := make(map[string]bool, len(got))
	for _, g := range got {
		set[g] = true
	}
	for _, bad := range unwanted {
		if set[bad] {
			t.Errorf("candidates %v unexpectedly contain %q", got, bad)
		}
	}
}

func assertSortedDeduped(t *testing.T, got []string) {
	t.Helper()
	if !slices.IsSorted(got) {
		t.Errorf("candidates not sorted: %v", got)
	}
	for i := 1; i < len(got); i++ {
		if got[i] == got[i-1] {
			t.Errorf("candidates contain duplicate %q: %v", got[i], got)
		}
	}
}

func TestSeedFromConfigSeedsAllEndpointsAndAliases(t *testing.T) {
	c := NewModelCatalog()
	c.SeedFromConfig(catalogTestConfig())

	got := c.CandidateModels("openrouter", "")
	assertSortedDeduped(t, got)
	assertContains(t, got,
		// Bare model for the active (default) endpoint.
		"anthropic/claude-sonnet-4-6",
		// Per-endpoint qualified entries.
		"local:qwen2.5-coder:32b",
		// Canonical alias entries.
		"or:anthropic/claude-sonnet-4-6",
		"google:gemini-2.5-pro",
		"openai:gpt-4o-mini",
		// Role keywords.
		"reader", "writer",
	)
	// Raw endpoint names with canonical aliases are suppressed from general candidate list unless prefix matches raw name.
	assertNotContains(t, got,
		"openrouter:anthropic/claude-sonnet-4-6", "google-ep:gemini-2.5-pro", "fast-openai:gpt-4o-mini",
	)
	// Bare stump insertions must be completely eliminated.
	assertNotContains(t, got,
		"local:", "openrouter:", "google-ep:", "fast-openai:", "empty-model:",
		"or:", "google:", "openai:",
	)
	if slices.Contains(got, "empty-model") {
		t.Errorf("candidates %v unexpectedly contain bare %q", got, "empty-model")
	}
}

func TestSeedFromConfigBareModelFollowsActiveEndpointArgument(t *testing.T) {
	c := NewModelCatalog()
	c.SeedFromConfig(catalogTestConfig())

	assertContains(t, c.CandidateModels("local", ""), "qwen2.5-coder:32b")
	assertContains(t, c.CandidateModels("google-ep", ""), "gemini-2.5-pro")
	assertContains(t, c.CandidateModels("fast-openai", ""), "gpt-4o-mini")
	// Bare candidates are scoped to the requested active endpoint.
	assertNotContains(t, c.CandidateModels("local", "anthropic"), "anthropic/claude-sonnet-4-6")
	// Empty active endpoint falls back to the seeded default endpoint.
	assertContains(t, c.CandidateModels("", ""), "anthropic/claude-sonnet-4-6")
	// An alias as the active endpoint resolves to its endpoint.
	assertContains(t, c.CandidateModels("or", ""), "anthropic/claude-sonnet-4-6")
	assertContains(t, c.CandidateModels("google", ""), "gemini-2.5-pro")
}

func TestCandidateModelsWithEndpointPrefix(t *testing.T) {
	c := NewModelCatalog()
	c.SeedFromConfig(catalogTestConfig())

	tests := []struct {
		name   string
		prefix string
		want   []string
	}{
		{"endpoint prefix only", "local:", []string{"local:qwen2.5-coder:32b"}},
		{"endpoint with model fragment", "openrouter:anthropic", []string{"openrouter:anthropic/claude-sonnet-4-6"}},
		{"empty model endpoint prefix", "empty-model:", nil},
		{"unknown endpoint prefix", "nope:", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := c.CandidateModels("openrouter", tt.prefix)
			assertSortedDeduped(t, got)
			if tt.want == nil {
				if len(got) != 0 {
					t.Errorf("CandidateModels(prefix=%q) = %v, want empty", tt.prefix, got)
				}
				return
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("CandidateModels(prefix=%q) = %v, want %v", tt.prefix, got, tt.want)
			}
		})
	}
}

func TestCandidateModelsWithAliasPrefixes(t *testing.T) {
	c := NewModelCatalog()
	c.SeedFromConfig(catalogTestConfig())

	tests := []struct {
		name   string
		prefix string
		want   []string
	}{
		{"openrouter alias", "or:", []string{"or:anthropic/claude-sonnet-4-6"}},
		{"google alias", "google:", []string{"google:gemini-2.5-pro"}},
		{"openai alias", "openai:", []string{"openai:gpt-4o-mini"}},
		{"alias fragment", "or:anthropic", []string{"or:anthropic/claude-sonnet-4-6"}},
		{"google fragment", "google:gemini", []string{"google:gemini-2.5-pro"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := c.CandidateModels("openrouter", tt.prefix)
			assertSortedDeduped(t, got)
			if !slices.Equal(got, tt.want) {
				t.Errorf("CandidateModels(prefix=%q) = %v, want %v", tt.prefix, got, tt.want)
			}
		})
	}
}

func TestCandidateModelsWithoutColonFiltersByPrefix(t *testing.T) {
	c := NewModelCatalog()
	c.SeedFromConfig(catalogTestConfig())

	// "or" (no colon) surfaces the qualified alias entries.
	assertContains(t, c.CandidateModels("openrouter", "or"), "or:anthropic/claude-sonnet-4-6")
	// Role keywords surface when the prefix matches them.
	if got := c.CandidateModels("openrouter", "rea"); !slices.Equal(got, []string{"reader"}) {
		t.Errorf("prefix rea = %v, want [reader]", got)
	}
	if got := c.CandidateModels("openrouter", "wri"); !slices.Equal(got, []string{"writer"}) {
		t.Errorf("prefix wri = %v, want [writer]", got)
	}
	// Bare model fragment for the active endpoint.
	assertContains(t, c.CandidateModels("openrouter", "anthropic"), "anthropic/claude-sonnet-4-6")
	// Non-matching prefix yields nothing.
	if got := c.CandidateModels("openrouter", "zzz-no-match"); len(got) != 0 {
		t.Errorf("non-matching prefix = %v, want empty", got)
	}
}

func TestCandidateModelsNoAliasesWhenProvidersAbsent(t *testing.T) {
	cfg := config.Config{
		DefaultEndpoint: "only",
		Endpoints: map[string]config.EndpointConfig{
			"only": {Kind: config.EndpointKindIlmProxy, BaseURL: "http://localhost:11400", Model: "ilm"},
		},
	}
	c := NewModelCatalog()
	c.SeedFromConfig(cfg)
	got := c.CandidateModels("only", "")
	assertContains(t, got, "ilm", "only:ilm")
	assertNotContains(t, got, "only:", "or:", "google:", "openai:")
	if got := c.CandidateModels("only", "or:"); len(got) != 0 {
		t.Errorf("or: with no OpenRouter endpoint = %v, want empty", got)
	}
}

func TestSeedFromConfigLegacyConfigWithoutEndpointsBlock(t *testing.T) {
	cfg := config.Config{
		BaseURL: "http://localhost:11400",
		Model:   "legacy-model",
		Endpoint: config.EndpointConfig{
			Kind:    config.EndpointKindOpenAI,
			BaseURL: "https://api.openai.com/v1",
			Model:   "legacy-model",
		},
		EndpointName: "legacy",
	}
	// No Endpoints block: the active endpoint is synthesized.
	cfg.Endpoints = nil
	c := NewModelCatalog()
	c.SeedFromConfig(cfg)
	got := c.CandidateModels("legacy", "")
	assertContains(t, got, "legacy-model", "openai:legacy-model")
	assertNotContains(t, got, "legacy:")
}

func TestModelCatalogZeroValueUsable(t *testing.T) {
	var c ModelCatalog
	c.SeedFromConfig(catalogTestConfig())
	assertContains(t, c.CandidateModels("openrouter", ""), "anthropic/claude-sonnet-4-6", "or:anthropic/claude-sonnet-4-6")
	assertNotContains(t, c.CandidateModels("openrouter", ""), "or:")

	var empty ModelCatalog
	got := empty.CandidateModels("", "")
	assertContains(t, got, "reader", "writer")
}

func TestSeedFromConfigReseedReplacesPrevious(t *testing.T) {
	c := NewModelCatalog()
	c.SeedFromConfig(catalogTestConfig())
	assertContains(t, c.CandidateModels("openrouter", ""), "or:anthropic/claude-sonnet-4-6")
	assertNotContains(t, c.CandidateModels("openrouter", ""), "or:")

	c.SeedFromConfig(config.Config{
		DefaultEndpoint: "only",
		Endpoints: map[string]config.EndpointConfig{
			"only": {Kind: config.EndpointKindIlmProxy, BaseURL: "http://localhost:11400", Model: "ilm"},
		},
	})
	got := c.CandidateModels("only", "")
	assertContains(t, got, "only:ilm")
	assertNotContains(t, got, "only:", "or:", "openrouter:anthropic/claude-sonnet-4-6")
}

// openAIListServer serves the OpenAI /v1/models shape.
func openAIListServer(t *testing.T, ids ...string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var sb []byte
		sb = append(sb, []byte(`{"data":[`)...)
		for i, id := range ids {
			if i > 0 {
				sb = append(sb, ',')
			}
			sb = fmt.Appendf(sb, `{"id":%q}`, id)
		}
		sb = append(sb, []byte(`]}`)...)
		_, _ = w.Write(sb)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func waitForCatalog(t *testing.T, c *ModelCatalog, active, prefix, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if slices.Contains(c.CandidateModels(active, prefix), want) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %q in prefix %q candidates %v", want, prefix, c.CandidateModels(active, prefix))
}

func TestAsyncRefreshMergesFetchedModelsAndCallsOnUpdate(t *testing.T) {
	srv := openAIListServer(t, "fetched-a", "fetched-b")
	cfg := config.Config{
		DefaultEndpoint: "local",
		Endpoints: map[string]config.EndpointConfig{
			"local": {Kind: config.EndpointKindOpenAI, BaseURL: srv.URL, Model: "configured-model"},
		},
	}
	c := NewModelCatalog()
	c.SeedFromConfig(cfg)

	updated := make(chan struct{}, 1)
	c.AsyncRefresh(context.Background(), cfg, srv.Client(), func() {
		select {
		case updated <- struct{}{}:
		default:
		}
	})

	waitForCatalog(t, c, "local", "local:", "local:fetched-a")
	waitForCatalog(t, c, "local", "local:", "local:fetched-b")
	// Fetched models also surface bare for the active endpoint and keep the seed.
	assertContains(t, c.CandidateModels("local", ""), "fetched-a", "fetched-b", "configured-model", "local:fetched-a")

	select {
	case <-updated:
	case <-time.After(2 * time.Second):
		t.Fatal("onUpdate was not called after merge")
	}
}

func TestAsyncRefreshGoogleEndpoint(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"models":[{"name":"models/gemini-fetched","supportedGenerationMethods":["generateContent"]},{"name":"models/embed-only","supportedGenerationMethods":["embedContent"]}]}`))
	}))
	defer srv.Close()

	cfg := config.Config{
		DefaultEndpoint: "google-ep",
		Endpoints: map[string]config.EndpointConfig{
			"google-ep": {
				Kind:       config.EndpointKindGoogle,
				BaseURL:    srv.URL,
				Model:      "gemini-2.5-pro",
				AuthHeader: "Bearer test-google-key",
			},
		},
	}
	c := NewModelCatalog()
	c.SeedFromConfig(cfg)
	c.AsyncRefresh(context.Background(), cfg, srv.Client(), nil)

	waitForCatalog(t, c, "google-ep", "google-ep:", "google-ep:gemini-fetched")
	waitForCatalog(t, c, "google-ep", "google:", "google:gemini-fetched")
	assertNotContains(t, c.CandidateModels("google-ep", ""), "embed-only", "google-ep:embed-only")
}

func TestAsyncRefreshContextCancellation(t *testing.T) {
	// A server that blocks until the request context is cancelled.
	started := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	cfg := config.Config{
		DefaultEndpoint: "local",
		Endpoints: map[string]config.EndpointConfig{
			"local": {Kind: config.EndpointKindOpenAI, BaseURL: srv.URL, Model: "seeded"},
		},
	}
	c := NewModelCatalog()
	c.SeedFromConfig(cfg)

	ctx, cancel := context.WithCancel(context.Background())
	var updateCount atomic.Int32
	c.AsyncRefresh(ctx, cfg, srv.Client(), func() { updateCount.Add(1) })

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("fetch request never reached the server")
	}
	cancel()

	// The catalog stays readable and keeps the seed after cancellation.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if updateCount.Load() != 0 {
			t.Fatalf("onUpdate called %d times after cancellation, want 0", updateCount.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
	got := c.CandidateModels("local", "")
	assertContains(t, got, "seeded", "local:seeded")
}

func TestAsyncRefreshAlreadyCancelledContextMakesNoRequest(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"data":[{"id":"never"}]}`))
	}))
	defer srv.Close()

	cfg := config.Config{
		DefaultEndpoint: "local",
		Endpoints: map[string]config.EndpointConfig{
			"local": {Kind: config.EndpointKindOpenAI, BaseURL: srv.URL, Model: "seeded"},
		},
	}
	c := NewModelCatalog()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c.AsyncRefresh(ctx, cfg, srv.Client(), nil)

	time.Sleep(150 * time.Millisecond)
	if n := hits.Load(); n != 0 {
		t.Errorf("server received %d requests with a cancelled context, want 0", n)
	}
	assertNotContains(t, c.CandidateModels("local", ""), "never")
}

func TestAsyncRefreshSkipsRemoteEndpointWithoutCredentials(t *testing.T) {
	// No credential resolves for this remote https endpoint, so the
	// catalog must not spend a request on it. The dial would fail fast
	// anyway; the assertion is that no fetched model appears and the
	// seed survives.
	cfg := config.Config{
		DefaultEndpoint: "remote",
		Endpoints: map[string]config.EndpointConfig{
			"remote": {Kind: config.EndpointKindOpenAI, BaseURL: "https://api.openai.com/v1", Model: "gpt-seeded"},
		},
	}
	c := NewModelCatalog()
	c.SeedFromConfig(cfg)
	done := make(chan struct{})
	c.AsyncRefresh(context.Background(), cfg, http.DefaultClient, func() { close(done) })

	select {
	case <-done:
		t.Fatal("onUpdate called for a skipped endpoint")
	case <-time.After(300 * time.Millisecond):
	}
	got := c.CandidateModels("remote", "")
	assertContains(t, got, "gpt-seeded", "openai:gpt-seeded")
}

func TestModelCatalogConcurrentAccess(t *testing.T) {
	srv := openAIListServer(t, "fetched-a", "fetched-b", "fetched-c")
	cfg := catalogTestConfig()
	cfg.Endpoints["local"] = config.EndpointConfig{
		Kind:    config.EndpointKindOpenAI,
		BaseURL: srv.URL,
		Model:   "local-model",
	}

	c := NewModelCatalog()
	c.SeedFromConfig(cfg)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				// Concurrent readers with varied prefixes.
				_ = c.CandidateModels("openrouter", "")
				_ = c.CandidateModels("local", "local:")
				_ = c.CandidateModels("google-ep", "google:")
				_ = c.CandidateModels("", "or")
				// Concurrent reseeds and refreshes.
				c.SeedFromConfig(cfg)
				c.AsyncRefresh(context.Background(), cfg, srv.Client(), nil)
			}
		}(i)
	}
	wg.Wait()

	// The catalog remains consistent after the storm.
	got := c.CandidateModels("local", "")
	assertSortedDeduped(t, got)
	assertContains(t, got, "local-model")
}

func TestFetchCatalogOpenAIModelsURLNormalization(t *testing.T) {
	var requestedPaths []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requestedPaths = append(requestedPaths, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"m1"}]}`))
	}))
	t.Cleanup(srv.Close)

	ctx := context.Background()
	// Test base ending in /v1
	models := fetchCatalogOpenAIModels(ctx, srv.Client(), srv.URL+"/v1", "")
	if !slices.Equal(models, []string{"m1"}) {
		t.Errorf("expected [m1], got %v", models)
	}
	// Test base ending in /api/v1/
	models = fetchCatalogOpenAIModels(ctx, srv.Client(), srv.URL+"/api/v1/", "")
	if !slices.Equal(models, []string{"m1"}) {
		t.Errorf("expected [m1], got %v", models)
	}
	// Test base without /v1
	models = fetchCatalogOpenAIModels(ctx, srv.Client(), srv.URL+"/custom", "")
	if !slices.Equal(models, []string{"m1"}) {
		t.Errorf("expected [m1], got %v", models)
	}

	mu.Lock()
	defer mu.Unlock()
	wantPaths := []string{"/v1/models", "/api/v1/models", "/custom/v1/models"}
	if !slices.Equal(requestedPaths, wantPaths) {
		t.Errorf("requested paths = %v, want %v", requestedPaths, wantPaths)
	}
}

func TestCatalogGoogleAuthHeaderSelection(t *testing.T) {
	var capturedAuth, capturedKey string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		capturedAuth = r.Header.Get("Authorization")
		capturedKey = r.Header.Get("x-goog-api-key")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"models":[{"name":"models/gemini-2.5-pro","supportedGenerationMethods":["generateContent"]}]}`))
	}))
	t.Cleanup(srv.Close)

	ctx := context.Background()
	// 1. OAuth bearer token -> sends Authorization header
	_ = fetchCatalogGoogleModels(ctx, srv.Client(), srv.URL, "Bearer ya29.oauth-token")
	mu.Lock()
	if capturedAuth != "Bearer ya29.oauth-token" || capturedKey != "" {
		t.Errorf("OAuth: capturedAuth=%q, capturedKey=%q, want Auth='Bearer ya29.oauth-token', Key=''", capturedAuth, capturedKey)
	}
	mu.Unlock()

	// 2. Raw API key -> sends x-goog-api-key
	_ = fetchCatalogGoogleModels(ctx, srv.Client(), srv.URL, "AIzaSyRawAPIKey")
	mu.Lock()
	if capturedKey != "AIzaSyRawAPIKey" || capturedAuth != "" {
		t.Errorf("Raw key: capturedKey=%q, capturedAuth=%q, want Key='AIzaSyRawAPIKey', Auth=''", capturedKey, capturedAuth)
	}
	mu.Unlock()

	// 3. Bearer-wrapped API key (Bearer AIza...) -> strips Bearer and sends x-goog-api-key
	_ = fetchCatalogGoogleModels(ctx, srv.Client(), srv.URL, "Bearer AIzaSyBearerWrappedKey")
	mu.Lock()
	if capturedKey != "AIzaSyBearerWrappedKey" || capturedAuth != "" {
		t.Errorf("Bearer-wrapped API key: capturedKey=%q, capturedAuth=%q, want Key='AIzaSyBearerWrappedKey', Auth=''", capturedKey, capturedAuth)
	}
	mu.Unlock()
}

func TestAsyncRefreshGoogleEndpointInactiveWithAmbientKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta/models" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("x-goog-api-key") != "ambient-gemini-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"models":[{"name":"models/gemini-2.5-flash","supportedGenerationMethods":["generateContent"]}]}`))
	}))
	t.Cleanup(srv.Close)

	t.Setenv("GEMINI_API_KEY", "ambient-gemini-key")

	// Config where "google-ai" is NOT the active endpoint (active is "local-ep")
	// and has no explicit AuthHeader or APIKeyEnv on the endpoint block, testing the
	// ambient GEMINI_API_KEY fallback for inactive endpoints during catalog refresh.
	cfg := config.Config{
		DefaultEndpoint: "local-ep",
		Endpoints: map[string]config.EndpointConfig{
			"local-ep": {
				Kind:    config.EndpointKindOpenAI,
				BaseURL: "http://127.0.0.1:11400",
				Model:   "local-model",
			},
			"google-ai": {
				Kind:    config.EndpointKindGoogle,
				BaseURL: srv.URL + "/v1beta/", // test trailing /v1beta/ base URL normalization
				Model:   "gemini-2.5-pro",
			},
		},
	}

	c := NewModelCatalog()
	c.SeedFromConfig(cfg)
	c.AsyncRefresh(context.Background(), cfg, srv.Client(), nil)

	waitForCatalog(t, c, "local-ep", "google:", "google:gemini-2.5-flash")
}
