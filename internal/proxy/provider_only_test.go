package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

// TestProviderOnlyWire verifies Client.ProviderOnly is serialized as the
// OpenRouter "provider":{"only":[...]} field only on an OpenRouter host, and
// omitted entirely when unset or on a non-OpenRouter host.
func TestProviderOnlyWire(t *testing.T) {
	cases := []struct {
		name         string
		providerOnly []string
		openRouter   bool
		want         string
		wantAbsent   bool
	}{
		{
			name:         "provider only set on OpenRouter host",
			providerOnly: []string{"deepseek", "z-ai"},
			openRouter:   true,
			want:         `"provider":{"only":["deepseek","z-ai"]}`,
		},
		{
			name:         "provider only set on non-OpenRouter host is omitted",
			providerOnly: []string{"deepseek", "z-ai"},
			wantAbsent:   true,
		},
		{
			name:         "provider only unset",
			providerOnly: nil,
			openRouter:   true,
			wantAbsent:   true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var captured string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				captured = string(body)
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":null}]}\n\n")
				fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":1}}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer srv.Close()

			baseURL := srv.URL
			httpClient := srv.Client()
			if tc.openRouter {
				baseURL = "https://openrouter.ai/api"
				httpClient = &http.Client{Transport: &captureTransport{srvURL: srv.URL, base: http.DefaultTransport}}
			}

			c := &Client{
				BaseURL:         baseURL,
				Kind:            KindOpenAI,
				ConfiguredModel: "m",
				Model:           "m",
				HTTP:            httpClient,
				ProviderOnly:    tc.providerOnly,
			}
			msg, err := c.Stream(t.Context(), []Message{{Role: "user", Content: strPtr("hi")}}, nil, nil, nil)
			if err != nil {
				t.Fatalf("Stream: %v", err)
			}
			if msg.Content == nil || *msg.Content != "ok" {
				t.Fatalf("content = %v, want %q", msg.Content, "ok")
			}
			if tc.wantAbsent {
				if strings.Contains(captured, `"provider"`) {
					t.Errorf("body must not contain \"provider\": %s", captured)
				}
			} else if !strings.Contains(captured, tc.want) {
				t.Errorf("body missing %s: %s", tc.want, captured)
			}
		})
	}
}

// TestProviderOnlyZDRCoexistence verifies provider.only (Client.ProviderOnly,
// serialized in Stream) and the ZDR fields (Client.ZDR, merged by
// ApplyPolicy via withZDRFields inside Stream) coexist in the provider
// object, that withoutZDRFields keeps only, and that ZDR on without a
// provider.only still emits the ZDR fields with no only key.
func TestProviderOnlyZDRCoexistence(t *testing.T) {
	stream := func(t *testing.T, providerOnly []string, zdr string) string {
		t.Helper()
		var captured string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			captured = string(body)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":null}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":1}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		defer srv.Close()

		c := &Client{
			BaseURL:         "https://openrouter.ai/api",
			Kind:            KindOpenAI,
			ConfiguredModel: "m",
			Model:           "m",
			HTTP:            &http.Client{Transport: &captureTransport{srvURL: srv.URL, base: http.DefaultTransport}},
			ProviderOnly:    providerOnly,
			ZDR:             zdr,
		}
		msg, err := c.Stream(t.Context(), []Message{{Role: "user", Content: strPtr("hi")}}, nil, nil, nil)
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		if msg.Content == nil || *msg.Content != "ok" {
			t.Fatalf("content = %v, want %q", msg.Content, "ok")
		}
		return captured
	}
	providerOf := func(t *testing.T, body string) map[string]json.RawMessage {
		t.Helper()
		var top map[string]json.RawMessage
		if err := json.Unmarshal([]byte(body), &top); err != nil {
			t.Fatalf("parse body: %v (%s)", err, body)
		}
		raw, ok := top["provider"]
		if !ok {
			t.Fatalf("body missing provider: %s", body)
		}
		var provider map[string]json.RawMessage
		if err := json.Unmarshal(raw, &provider); err != nil {
			t.Fatalf("parse provider: %v (%s)", err, raw)
		}
		return provider
	}

	t.Run("provider_only and ZDR on coexist", func(t *testing.T) {
		body := stream(t, []string{"anthropic"}, "on")
		provider := providerOf(t, body)

		var only []string
		if err := json.Unmarshal(provider["only"], &only); err != nil {
			t.Fatalf("only: %v (%s)", err, provider["only"])
		}
		if !reflect.DeepEqual(only, []string{"anthropic"}) {
			t.Errorf("provider.only = %v, want [anthropic] (body %s)", only, body)
		}
		var zdr bool
		if err := json.Unmarshal(provider["zdr"], &zdr); err != nil || !zdr {
			t.Errorf("provider.zdr = %s (err %v), want true (body %s)", provider["zdr"], err, body)
		}
		var dataCollection string
		if err := json.Unmarshal(provider["data_collection"], &dataCollection); err != nil || dataCollection != "deny" {
			t.Errorf("provider.data_collection = %s (err %v), want deny (body %s)", provider["data_collection"], err, body)
		}
	})

	t.Run("withoutZDRFields keeps only", func(t *testing.T) {
		body := stream(t, []string{"anthropic"}, "on")
		provider := providerOf(t, string(withoutZDRFields([]byte(body))))

		var only []string
		if err := json.Unmarshal(provider["only"], &only); err != nil {
			t.Fatalf("only: %v (%s)", err, provider["only"])
		}
		if !reflect.DeepEqual(only, []string{"anthropic"}) {
			t.Errorf("provider.only = %v, want [anthropic]", only)
		}
		if _, ok := provider["zdr"]; ok {
			t.Errorf("provider.zdr must be absent after withoutZDRFields: %v", provider)
		}
		if _, ok := provider["data_collection"]; ok {
			t.Errorf("provider.data_collection must be absent after withoutZDRFields: %v", provider)
		}
	})

	t.Run("ZDR on without provider_only", func(t *testing.T) {
		body := stream(t, nil, "on")
		provider := providerOf(t, body)

		if _, ok := provider["only"]; ok {
			t.Errorf("provider.only must be absent: %v (body %s)", provider, body)
		}
		var zdr bool
		if err := json.Unmarshal(provider["zdr"], &zdr); err != nil || !zdr {
			t.Errorf("provider.zdr = %s (err %v), want true (body %s)", provider["zdr"], err, body)
		}
		var dataCollection string
		if err := json.Unmarshal(provider["data_collection"], &dataCollection); err != nil || dataCollection != "deny" {
			t.Errorf("provider.data_collection = %s (err %v), want deny (body %s)", provider["data_collection"], err, body)
		}
	})
}
