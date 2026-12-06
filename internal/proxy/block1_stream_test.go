package proxy

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A length finish with no content at all is the empty case: ErrTokenLimitEmpty
// must ride on the error, and ErrTokenLimitEmpty's wrap of ErrBackendFatal must
// stay intact so main's existing fatal/retry classification is unchanged. A
// TokenLimitHint (reader subagent) replaces the endpoint-settings wording.
func TestStreamLengthEmptyIsTokenLimitEmpty(t *testing.T) {
	body := "data: {\"choices\":[{\"delta\":{},\"finish_reason\":null}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"length\"}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{},\"finish_reason\":null}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":0,\"cost\":0.001}}\n\n" +
		"data: [DONE]\n\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, body)
	}))
	defer srv.Close()

	newClient := func(hint string) *Client {
		return &Client{
			BaseURL:        srv.URL,
			Kind:           KindOpenAI,
			Model:          "m",
			MaxTokens:      intPtr(1024),
			TokenLimitHint: hint,
			HTTP:           &http.Client{},
		}
	}
	msgs := []Message{{Role: "user", Content: strPtr("hi")}}

	_, err := newClient("").Stream(t.Context(), msgs, nil, nil, nil)
	if err == nil {
		t.Fatal("length finish with no content: want an error, got nil")
	}
	if !errors.Is(err, ErrTokenLimitEmpty) {
		t.Fatalf("length finish with no content: want ErrTokenLimitEmpty, got %v", err)
	}
	if !errors.Is(err, ErrBackendFatal) {
		t.Fatalf("ErrTokenLimitEmpty must wrap ErrBackendFatal (main's retry classification unchanged), got %v", err)
	}

	_, err = newClient("roles.reader.max_tokens").Stream(t.Context(), msgs, nil, nil, nil)
	if err == nil {
		t.Fatal("length finish with hint: want an error, got nil")
	}
	if !errors.Is(err, ErrTokenLimitEmpty) {
		t.Fatalf("length finish with hint: want ErrTokenLimitEmpty, got %v", err)
	}
	if !strings.Contains(err.Error(), "roles.reader.max_tokens") {
		t.Fatalf("hint error must name roles.reader.max_tokens, got %v", err)
	}
	if strings.Contains(err.Error(), "(endpoints.<name>.max_tokens)") {
		t.Fatalf("hint error must not use the endpoint-settings wording, got %v", err)
	}
}
