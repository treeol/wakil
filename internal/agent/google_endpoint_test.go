package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/proxy"
)

func TestGoogleModelListAndContextLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("x-goog-api-key"); got != "AIzaTest" {
			t.Errorf("x-goog-api-key = %q, want AIzaTest", got)
		}
		if r.Header.Get("Authorization") != "" {
			t.Errorf("unexpected Authorization header on google probe")
		}
		switch r.URL.Path {
		case "/v1beta/models":
			if r.URL.Query().Get("pageToken") == "" {
				fmt.Fprint(w, `{"models":[{"name":"models/gemini-2.5-pro","supportedGenerationMethods":["generateContent"]},{"name":"models/text-embedding-004","supportedGenerationMethods":["embedContent"]}],"nextPageToken":"p2"}`)
			} else {
				fmt.Fprint(w, `{"models":[{"name":"models/gemini-3-flash-preview","supportedGenerationMethods":["generateContent"]}]}`)
			}
		case "/v1beta/models/gemini-2.5-pro":
			fmt.Fprint(w, `{"name":"models/gemini-2.5-pro","inputTokenLimit":1048576,"outputTokenLimit":65536}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := config.DefaultConfig()
	cfg.Endpoint = config.EndpointConfig{
		Kind:       config.EndpointKindGoogle,
		BaseURL:    srv.URL,
		Model:      "gemini-2.5-pro",
		AuthHeader: "Bearer AIzaTest",
	}
	models := FetchModelListForEndpoint(context.Background(), srv.Client(), cfg)
	if len(models) != 2 || models[0] != "gemini-2.5-pro" || models[1] != "gemini-3-flash-preview" {
		t.Fatalf("FetchModelListForEndpoint = %v", models)
	}
	lim, err := fetchContextLimitForKind(context.Background(), srv.Client(), cfg, "", "")
	if err != nil {
		t.Fatalf("fetchContextLimitForKind: %v", err)
	}
	if lim.nCtx != 1048576 || lim.path != "google-model-meta" {
		t.Fatalf("lim = %+v", lim)
	}
}

func TestGoogleDirectPricingModeledConfidence(t *testing.T) {
	app := newTestApp("https://generativelanguage.googleapis.com", newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
	app.Client.Kind = proxy.KindGoogle
	app.Client.Model = "gemini-2.5-pro"
	app.Client.ConfiguredModel = "gemini-2.5-pro"

	wantSrc := proxy.CostSourceInfPrefix + "google/gemini-2.5-pro"

	u := proxy.UsageStat{InputTok: 1_000_000, OutputTok: 1_000_000, Exact: true}
	_, priced, conf, src := app.priceUsage(app.Client, u)
	if priced || src != wantSrc || conf != proxy.ConfModeled {
		t.Fatalf("unpriced google = priced=%v conf=%q src=%q", priced, conf, src)
	}

	app.Cfg.Costs.InferenceBackends = map[string]config.ModelRate{
		"google/gemini-2.5-pro": {InputUSDPer1M: 1.25, OutputUSDPer1M: 10.0},
	}
	usd, priced, conf, src := app.priceUsage(app.Client, u)
	if !priced || usd != 11.25 || conf != proxy.ConfModeled || src != wantSrc {
		t.Fatalf("priced google = usd=%v priced=%v conf=%q src=%q", usd, priced, conf, src)
	}
}

func TestGoogleSubagentAndEndpointSwitch(t *testing.T) {
	app := newTestApp("http://main.invalid", newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
	app.Cfg.Endpoints = map[string]config.EndpointConfig{
		"g": {Kind: config.EndpointKindGoogle, Model: "gemini-2.5-pro"},
	}
	if got := app.resolveSubagentBackendForEndpoint(config.EndpointKindGoogle); got != "" {
		t.Fatalf("resolveSubagentBackendForEndpoint = %q, want empty", got)
	}
	v := subagentEndpointView{kind: config.EndpointKindGoogle, model: "gemini-2.5-pro", configuredModel: "gemini-2.5-pro"}
	v.applyModelOverride("gemini-2.5-flash")
	if v.model != "gemini-2.5-flash" || v.configuredModel != "gemini-2.5-flash" {
		t.Fatalf("applyModelOverride = %+v", v)
	}
	handled, quit, _ := handleEndpointSwitch(app, "g", func(string) Cmd { return nil })
	if !handled || quit {
		t.Fatalf("handleEndpointSwitch handled=%v quit=%v", handled, quit)
	}
	if app.Client.Kind != proxy.KindGoogle || app.Client.BaseURL != config.DefaultGoogleBaseURL || app.Client.ConfiguredModel != "gemini-2.5-pro" {
		t.Fatalf("switched client = kind=%q base=%q model=%q", app.Client.Kind, app.Client.BaseURL, app.Client.ConfiguredModel)
	}
}
