package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAuthSource_OpenAIEndpoint(t *testing.T) {
	var receivedAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer server.Close()

	client := &Client{
		BaseURL:    server.URL,
		Model:      "test-model",
		AuthHeader: "Bearer static-token",
		AuthSource: func(ctx context.Context) (string, string, error) {
			return "Authorization", "Bearer dynamic-oauth-token", nil
		},
		Kind: KindOpenAI,
		HTTP: server.Client(),
	}

	_, err := client.Stream(context.Background(), []Message{{Role: "user", Content: strPtr("hi")}}, nil, nil, nil)
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if receivedAuth != "Bearer dynamic-oauth-token" {
		t.Errorf("received Authorization = %q, want Bearer dynamic-oauth-token", receivedAuth)
	}
}

func TestAuthSource_GoogleEndpoint(t *testing.T) {
	var receivedAuth string
	var receivedAPIKey string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedAuth = r.Header.Get("Authorization")
		receivedAPIKey = r.Header.Get("x-goog-api-key")
		w.Header().Set("Content-Type", "text/event-stream")
		// Google streams terminate with a candidate carrying finishReason
		// "STOP", not OpenAI's [DONE]-only framing.
		_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}\n\n")
	}))
	defer server.Close()

	// With AuthSource returning Authorization: Bearer, no x-goog-api-key should be sent,
	// and missing API key error should not trigger.
	client := &Client{
		BaseURL: server.URL,
		Model:   "gemini-2.5-pro",
		AuthSource: func(ctx context.Context) (string, string, error) {
			return "Authorization", "Bearer google-oauth-token", nil
		},
		Kind: KindGoogle,
		HTTP: server.Client(),
	}

	_, err := client.Stream(context.Background(), []Message{{Role: "user", Content: strPtr("hi")}}, nil, nil, nil)
	if err != nil {
		t.Fatalf("Stream with AuthSource: %v", err)
	}
	if receivedAuth != "Bearer google-oauth-token" {
		t.Errorf("received Authorization = %q, want Bearer google-oauth-token", receivedAuth)
	}
	if receivedAPIKey != "" {
		t.Errorf("received x-goog-api-key = %q, want empty", receivedAPIKey)
	}
}

func TestAuthSource_ErrorAbortsBeforeRequest(t *testing.T) {
	var serverHit bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverHit = true
		w.WriteHeader(200)
	}))
	defer server.Close()

	expectedErr := errors.New("token resolution failure")
	client := &Client{
		BaseURL: server.URL,
		Model:   "test-model",
		AuthSource: func(ctx context.Context) (string, string, error) {
			return "", "", expectedErr
		},
		Kind: KindOpenAI,
		HTTP: server.Client(),
	}

	_, err := client.Stream(context.Background(), []Message{{Role: "user", Content: strPtr("hi")}}, nil, nil, nil)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !errors.Is(err, expectedErr) {
		t.Errorf("got error %v, want errors.Is expectedErr", err)
	}
	if !errors.Is(err, ErrBackendFatal) {
		t.Errorf("got error %v, want errors.Is ErrBackendFatal", err)
	}
	if serverHit {
		t.Error("server was hit despite AuthSource error")
	}
}

func TestAuthSource_ClonePropagation(t *testing.T) {
	called := false
	source := func(ctx context.Context) (string, string, error) {
		called = true
		return "Authorization", "Bearer cloned-token", nil
	}

	orig := &Client{
		BaseURL:    "http://example.com",
		Model:      "test-model",
		AuthSource: source,
	}

	cloneBase := orig.CloneForBaseURL("http://other.example.com")
	if cloneBase.AuthSource == nil {
		t.Error("CloneForBaseURL did not propagate AuthSource")
	}

	cloneAux := orig.CloneForAux()
	if cloneAux.AuthSource == nil {
		t.Error("CloneForAux did not propagate AuthSource")
	}

	_, val, err := cloneAux.resolveAuth(context.Background())
	if err != nil || val != "Bearer cloned-token" || !called {
		t.Errorf("cloneAux resolveAuth: err=%v val=%q called=%v", err, val, called)
	}
}
