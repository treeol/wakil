package initcmd

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
