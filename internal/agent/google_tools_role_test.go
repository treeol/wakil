package agent

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/memory"
	"github.com/treeol/wakil/internal/proxy"
)

func googleRoleApp(srv *httptest.Server, mutate func(*config.Config)) *App {
	cfg := config.DefaultConfig()
	cfg.Endpoints = map[string]config.EndpointConfig{
		"google": {Kind: config.EndpointKindGoogle, BaseURL: srv.URL, Model: "gemini-2.5-flash", AuthHeader: "AIzaTest"},
	}
	if mutate != nil {
		mutate(&cfg)
	}
	return &App{
		Cfg: cfg,
		Client: &proxy.Client{
			HTTP:    srv.Client(),
			BaseURL: "http://other",
			Kind:    config.EndpointKindOpenAI,
		},
		costState: costState{Costs: proxy.NewCostTracker()},
		Confirm:   func(kind, title, detail string, allow bool) bool { return true },
	}
}

func TestGoogleToolRole(t *testing.T) {
	t.Run("search_success_and_taint", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			s := string(body)
			if !strings.Contains(s, `"googleSearch":{}`) || strings.Contains(s, `"functionDeclarations"`) {
				t.Errorf("request body = %s, want googleSearch tool and no functionDeclarations", s)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Sunny 22C"}]},"finishReason":"STOP","groundingMetadata":{"webSearchQueries":["zurich weather"],"groundingChunks":[{"web":{"uri":"https://weather.example","title":"Weather"}}]}}]}`+"\n\n")
		}))
		defer srv.Close()

		app := googleRoleApp(srv, func(cfg *config.Config) {
			cfg.Roles.Search = &config.GoogleToolRoleConfig{Endpoint: "google", Model: "gemini-2.5-flash"}
		})

		defs := app.googleToolRoleDefs()
		if len(defs) != 1 || defs[0].Function.Name != "google_search" {
			t.Fatalf("googleToolRoleDefs() = %+v, want 1 tool named google_search", defs)
		}
		if hint := app.rolesActiveHint(); !strings.Contains(hint, "google_search") {
			t.Fatalf("rolesActiveHint() = %q, want mention of google_search", hint)
		}

		out := app.handleGoogleToolRole(context.Background(), proxy.ToolCall{Function: proxy.FunctionCall{Name: "google_search", Arguments: `{"query":"zurich weather"}`}})
		for _, want := range []string{"Sunny 22C", "https://weather.example", "Search queries: 1"} {
			if !strings.Contains(out, want) {
				t.Errorf("handleGoogleToolRole() = %q, want substring %q", out, want)
			}
		}
		if got := app.computeTainted(); got != memory.TaintTrue {
			t.Errorf("computeTainted() = %d, want %d (TaintTrue)", got, memory.TaintTrue)
		}
	})

	t.Run("maps_uses_default_location_and_override", func(t *testing.T) {
		bodies := make([]string, 0, 2)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			bodies = append(bodies, string(body))
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Found places"}]},"finishReason":"STOP","groundingMetadata":{"groundingChunks":[{"maps":{"uri":"https://maps.example/place","title":"Central Cafe","placeId":"ChIJtestPlaceId123"}}]}}]}`+"\n\n")
		}))
		defer srv.Close()

		app := googleRoleApp(srv, func(cfg *config.Config) {
			cfg.Roles.Maps = &config.GoogleToolRoleConfig{
				Endpoint:        "google",
				Model:           "gemini-2.5-flash",
				DefaultLocation: &config.LatLngConfig{Lat: 47.37, Lng: 8.54},
			}
		})

		out := app.handleGoogleToolRole(context.Background(), proxy.ToolCall{Function: proxy.FunctionCall{Name: "google_maps", Arguments: `{"query":"coffee shops"}`}})
		if len(bodies) != 1 {
			t.Fatalf("server received %d requests, want 1", len(bodies))
		}
		for _, want := range []string{`"googleMaps":{}`, `"retrievalConfig":{"latLng":{"latitude":47.37,"longitude":8.54}}`} {
			if !strings.Contains(bodies[0], want) {
				t.Errorf("first request body = %s, want %s", bodies[0], want)
			}
		}
		for _, want := range []string{"Central Cafe", "https://maps.example/place", "ChIJtestPlaceId123"} {
			if !strings.Contains(out, want) {
				t.Errorf("first handleGoogleToolRole() = %q, want substring %q", out, want)
			}
		}

		out = app.handleGoogleToolRole(context.Background(), proxy.ToolCall{Function: proxy.FunctionCall{Name: "google_maps", Arguments: `{"query":"pizza","lat":40.71,"lng":-74.0}`}})
		if len(bodies) != 2 {
			t.Fatalf("server received %d requests, want 2", len(bodies))
		}
		for _, want := range []string{`"googleMaps":{}`, `"retrievalConfig":{"latLng":{"latitude":40.71,"longitude":-74}}`} {
			if !strings.Contains(bodies[1], want) {
				t.Errorf("second request body = %s, want %s", bodies[1], want)
			}
		}
		for _, want := range []string{"Central Cafe", "https://maps.example/place", "ChIJtestPlaceId123"} {
			if !strings.Contains(out, want) {
				t.Errorf("second handleGoogleToolRole() = %q, want substring %q", out, want)
			}
		}
	})

	t.Run("url_context_requires_confirm_and_rejects_bad_scheme", func(t *testing.T) {
		hits := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits++
			body, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(body), `"urlContext":{}`) {
				t.Errorf("request body = %s, want urlContext tool", string(body))
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Example is an example page."}]},"finishReason":"STOP","urlContextMetadata":{"urlMetadata":[{"retrievedUrl":"https://example.com","urlRetrievalStatus":"URL_RETRIEVAL_STATUS_SUCCESS"}]}}]}`+"\n\n")
		}))
		defer srv.Close()

		call := proxy.ToolCall{Function: proxy.FunctionCall{Name: "google_url_context", Arguments: `{"urls":["https://example.com"],"question":"What is this?"}`}}

		app := googleRoleApp(srv, func(cfg *config.Config) {
			cfg.Roles.URLContext = &config.GoogleToolRoleConfig{Endpoint: "google", Model: "gemini-2.5-flash"}
		})
		app.Confirm = func(kind, title, detail string, allow bool) bool { return false }
		if out := app.handleGoogleToolRole(context.Background(), call); !strings.Contains(out, "declined by user") {
			t.Errorf("declined handleGoogleToolRole() = %q, want %q", out, "declined by user")
		}
		if hits != 0 {
			t.Fatalf("declined case: server hits = %d, want 0", hits)
		}

		app = googleRoleApp(srv, func(cfg *config.Config) {
			cfg.Roles.URLContext = &config.GoogleToolRoleConfig{Endpoint: "google", Model: "gemini-2.5-flash"}
		})
		bad := proxy.ToolCall{Function: proxy.FunctionCall{Name: "google_url_context", Arguments: `{"urls":["file:///etc/passwd"],"question":"What is this?"}`}}
		if out := app.handleGoogleToolRole(context.Background(), bad); !strings.Contains(out, "must be an http:// or https:// URL") {
			t.Errorf("bad-scheme handleGoogleToolRole() = %q, want %q", out, "must be an http:// or https:// URL")
		}
		if hits != 0 {
			t.Fatalf("bad-scheme case: server hits = %d, want 0", hits)
		}

		out := app.handleGoogleToolRole(context.Background(), call)
		if hits != 1 {
			t.Fatalf("success case: server hits = %d, want 1", hits)
		}
		if !strings.Contains(out, "Retrieved URLs:") {
			t.Errorf("success handleGoogleToolRole() = %q, want %q", out, "Retrieved URLs:")
		}
		if got := app.computeTainted(); got != memory.TaintTrue {
			t.Errorf("computeTainted() = %d, want %d (TaintTrue)", got, memory.TaintTrue)
		}
	})

	t.Run("subagent_blocked", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("subagent must not make HTTP calls")
		}))
		defer srv.Close()

		app := googleRoleApp(srv, func(cfg *config.Config) {
			cfg.Roles.Search = &config.GoogleToolRoleConfig{Endpoint: "google", Model: "gemini-2.5-flash"}
		})
		app.IsSubagent = true

		if defs := app.googleToolRoleDefs(); len(defs) != 0 {
			t.Fatalf("googleToolRoleDefs() = %+v, want empty for subagents", defs)
		}
		out := app.handleGoogleToolRole(context.Background(), proxy.ToolCall{Function: proxy.FunctionCall{Name: "google_search", Arguments: `{"query":"zurich weather"}`}})
		if !strings.Contains(out, "not available to subagents") {
			t.Errorf("handleGoogleToolRole() = %q, want %q", out, "not available to subagents")
		}
	})

	t.Run("taint_on_error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, `{"error":{"code":500,"message":"boom","status":"INTERNAL"}}`, http.StatusInternalServerError)
		}))
		defer srv.Close()

		app := googleRoleApp(srv, func(cfg *config.Config) {
			cfg.Roles.Search = &config.GoogleToolRoleConfig{Endpoint: "google", Model: "gemini-2.5-flash"}
		})

		out := app.handleGoogleToolRole(context.Background(), proxy.ToolCall{Function: proxy.FunctionCall{Name: "google_search", Arguments: `{"query":"zurich weather"}`}})
		if !strings.Contains(out, "ERROR:") {
			t.Errorf("handleGoogleToolRole() = %q, want %q", out, "ERROR:")
		}
		if got := app.computeTainted(); got != memory.TaintTrue {
			t.Errorf("computeTainted() = %d, want %d (TaintTrue)", got, memory.TaintTrue)
		}
	})
}
