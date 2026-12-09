package initcmd

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/treeol/wakil/internal/proxy"
)

func TestInitGoogleNonInteractive(t *testing.T) {
	var gotKey, gotAuth, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("x-goog-api-key")
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		if r.URL.Path == "/v1beta/models" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"models":[{"name":"models/gemini-2.5-pro","inputTokenLimit":1048576,"supportedGenerationMethods":["generateContent"]}]}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, ":streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"functionCall\":{\"name\":\"ping\",\"args\":{}}}]},\"finishReason\":\"STOP\"}]}\n\n")
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	env, out, _ := newEnv(t, false, "")
	env.GoogleBase = srv.URL
	env.Getenv = func(k string) string {
		if k == "GEMINI_API_KEY" {
			return "AIzaTestInitKey"
		}
		return ""
	}
	code := Run(context.Background(), Options{
		Provider: ProviderGoogle,
		Model:    "gemini-2.5-pro",
		KeyEnv:   "GEMINI_API_KEY",
		Approval: "ask",
	}, env)
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if gotPath != "/v1beta/models/gemini-2.5-pro:streamGenerateContent" {
		t.Errorf("got path %q", gotPath)
	}
	if gotKey != "AIzaTestInitKey" || gotAuth != "" {
		t.Errorf("x-goog-api-key=%q Authorization=%q", gotKey, gotAuth)
	}
	txt, raw := readCfg(t, env)
	if strings.Contains(txt, "AIzaTestInitKey") {
		t.Fatalf("key leaked into config:\n%s", txt)
	}
	eps, _ := raw["endpoints"].(map[string]any)
	g, _ := eps["google"].(map[string]any)
	if g["kind"] != "google" || g["model"] != "gemini-2.5-pro" || g["api_key_env"] != "GEMINI_API_KEY" {
		b, _ := json.Marshal(g)
		t.Fatalf("unexpected google endpoint: %s", b)
	}
}

func TestInitGoogleWarnsActiveZDRRegionPolicy(t *testing.T) {
	cases := []struct {
		name   string
		zdr    string
		region string
		want   string
	}{
		{"zdr on", "on", "off", "warning: active data policy (zdr=on, region=off) refuses non-OpenRouter hosts including Google AI Studio; disable zdr/region to use this endpoint."},
		{"region eu", "off", "eu", "warning: active data policy (zdr=off, region=eu) refuses non-OpenRouter hosts including Google AI Studio; disable zdr/region to use this endpoint."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, ":streamGenerateContent") {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"functionCall\":{\"name\":\"ping\",\"args\":{}}}]},\"finishReason\":\"STOP\"}]}\n\n")
					return
				}
				w.WriteHeader(http.StatusNotFound)
			}))
			defer srv.Close()

			env, out, _ := newEnv(t, false, "")
			env.GoogleBase = srv.URL
			env.Getenv = func(k string) string {
				if k == "GEMINI_API_KEY" {
					return "AIzaTestInitKey"
				}
				return ""
			}
			// Existing config carrying the active policy (wire JSON keys are
			// "zdr" and "openrouter_region"); --force replaces it, and the
			// transport below is the policy the existing config would give
			// the init test call (Env.Transport is not loaded from ConfigPath
			// by init itself).
			if err := os.MkdirAll(filepath.Dir(env.ConfigPath), 0o700); err != nil {
				t.Fatal(err)
			}
			orig := fmt.Sprintf(`{"zdr":%q,"openrouter_region":%q,"endpoints":{"local":{"kind":"openai","base_url":"http://localhost:11434","model":"qwen3"}}}`, tc.zdr, tc.region)
			if err := os.WriteFile(env.ConfigPath, []byte(orig), 0o600); err != nil {
				t.Fatal(err)
			}
			env.Transport = &proxy.Client{HTTP: srv.Client(), ZDR: tc.zdr, Region: tc.region}

			code := Run(context.Background(), Options{
				Provider: ProviderGoogle,
				Model:    "gemini-2.5-pro",
				KeyEnv:   "GEMINI_API_KEY",
				Approval: "ask",
				Force:    true,
				Yes:      true,
			}, env)
			if code != 0 {
				t.Fatalf("exit %d\n%s", code, out)
			}
			if !strings.Contains(out.String(), tc.want) {
				t.Errorf("output lacks %q:\n%s", tc.want, out)
			}
		})
	}
}
