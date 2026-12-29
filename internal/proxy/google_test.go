package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBuildGoogleThinkingConfig(t *testing.T) {
	// Gemini 2.5 uses thinkingBudget only.
	tc25 := BuildGoogleThinkingConfig("gemini-2.5-pro", &ReasoningConfig{Effort: "medium"})
	if tc25 == nil || tc25.ThinkingBudget == nil || *tc25.ThinkingBudget != 4096 || tc25.ThinkingLevel != "" || !tc25.IncludeThoughts {
		t.Fatalf("gemini-2.5 medium = %+v", tc25)
	}
	tc25Off := BuildGoogleThinkingConfig("gemini-2.5-flash", &ReasoningConfig{Effort: "none"})
	if tc25Off == nil || tc25Off.ThinkingBudget == nil || *tc25Off.ThinkingBudget != 0 || tc25Off.IncludeThoughts {
		t.Fatalf("gemini-2.5 off = %+v", tc25Off)
	}
	tc25ProOff := BuildGoogleThinkingConfig("gemini-2.5-pro", &ReasoningConfig{Effort: "none"})
	if tc25ProOff != nil {
		t.Fatalf("gemini-2.5-pro off = %+v, want nil (no thinkingBudget:0)", tc25ProOff)
	}
	// Gemini 3+ uses thinkingLevel for effort, and thinkingBudget when explicit numeric budget is set (never both).
	tc3 := BuildGoogleThinkingConfig("gemini-3.0-pro", &ReasoningConfig{Effort: "high"})
	if tc3 == nil || tc3.ThinkingLevel != "HIGH" || tc3.ThinkingBudget != nil || !tc3.IncludeThoughts {
		t.Fatalf("gemini-3 high = %+v", tc3)
	}
	tc3Budget := BuildGoogleThinkingConfig("models/gemini-3.5-flash", &ReasoningConfig{MaxTokens: 2048})
	if tc3Budget == nil || tc3Budget.ThinkingBudget == nil || *tc3Budget.ThinkingBudget != 2048 || tc3Budget.ThinkingLevel != "" {
		t.Fatalf("gemini-3 explicit budget = %+v", tc3Budget)
	}
}

func TestBuildGoogleRequest_ParallelToolsSignaturesImagesAndBudgetBump(t *testing.T) {
	toolChoice := "required"
	maxTok := 2048
	msgs := []Message{
		{Role: "system", Content: strPtr("sys1")},
		{Role: "system", Content: strPtr("sys2")},
		{Role: "user", Content: strPtr("look"), Images: []ImagePart{{MIME: "image/png", DataURL: "data:image/png;base64,QUJD"}}},
		{
			Role:             "assistant",
			Content:          strPtr("calling"),
			ThoughtSignature: "text-sig",
			ToolCalls: []ToolCall{
				{ID: "srv-1", Type: "function", Function: FunctionCall{Name: "read_file", Arguments: `{"path":"a.go"}`}, ThoughtSignature: "sig-1"},
				{ID: "call_google_1", Type: "function", Function: FunctionCall{Name: "list_dir", Arguments: `{}`}, ThoughtSignature: "sig-2", SyntheticID: true},
			},
		},
		{Role: "tool", ToolCallID: "srv-1", Content: strPtr("content-a")},
		{Role: "tool", ToolCallID: "call_google_1", Content: strPtr("entries")},
		{Role: "assistant", Content: strPtr("done"), ThoughtSignature: "final-sig"},
	}
	tools := []Tool{{
		Type: "function",
		Function: ToolFunction{
			Name:        "read_file",
			Description: "read a file",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
		},
	}}
	greq, err := BuildGoogleRequest("gemini-2.5-pro", msgs, tools, nil, nil, &maxTok, &toolChoice, &ReasoningConfig{Effort: "medium"})
	if err != nil {
		t.Fatal(err)
	}
	if greq.SystemInstruction == nil || greq.SystemInstruction.Parts[0].Text != "sys1\n\nsys2" {
		t.Fatalf("systemInstruction = %+v", greq.SystemInstruction)
	}
	if len(greq.Contents) != 4 {
		t.Fatalf("len(Contents) = %d, want 4: %+v", len(greq.Contents), greq.Contents)
	}
	// Turn 0: user text + inline image.
	if len(greq.Contents[0].Parts) != 2 || greq.Contents[0].Parts[1].InlineData == nil || greq.Contents[0].Parts[1].InlineData.Data != "QUJD" {
		t.Fatalf("user parts = %+v", greq.Contents[0].Parts)
	}
	// Turn 1: model with 2 functionCalls; synthetic ID omitted, real ID + signatures preserved.
	mp := greq.Contents[1].Parts
	if len(mp) != 3 || mp[1].FunctionCall.ID != "srv-1" || mp[1].ThoughtSignature != "sig-1" || mp[2].FunctionCall.ID != "" || mp[2].ThoughtSignature != "sig-2" {
		t.Fatalf("model parts = %+v", mp)
	}
	// Turn 2: parallel tool responses merged into single user turn, names resolved, synthetic ID omitted.
	tp := greq.Contents[2].Parts
	if greq.Contents[2].Role != "user" || len(tp) != 2 {
		t.Fatalf("tool response turn = %+v", greq.Contents[2])
	}
	if tp[0].FunctionResponse.Name != "read_file" || tp[0].FunctionResponse.ID != "srv-1" {
		t.Fatalf("tool resp 0 = %+v", tp[0].FunctionResponse)
	}
	if tp[1].FunctionResponse.Name != "list_dir" || tp[1].FunctionResponse.ID != "" {
		t.Fatalf("tool resp 1 = %+v", tp[1].FunctionResponse)
	}
	// Turn 3: text-only assistant keeps ThoughtSignature.
	if greq.Contents[3].Parts[0].ThoughtSignature != "final-sig" {
		t.Fatalf("final text sig = %+v", greq.Contents[3].Parts[0])
	}
	// ToolConfig mapped required -> ANY.
	if greq.ToolConfig == nil || greq.ToolConfig.FunctionCallingConfig.Mode != "ANY" {
		t.Fatalf("toolConfig = %+v", greq.ToolConfig)
	}
	// ThinkingBudget 4096 >= maxTokens 2048 -> MaxOutputTokens bumped to 2048+4096.
	if greq.GenerationConfig == nil || greq.GenerationConfig.MaxOutputTokens == nil || *greq.GenerationConfig.MaxOutputTokens != 6144 {
		t.Fatalf("generationConfig = %+v", greq.GenerationConfig)
	}
}

func TestMarshalWireMessagesStripsGoogleFields(t *testing.T) {
	msgs := []Message{{
		Role:             "assistant",
		Content:          strPtr("hi"),
		ThoughtSignature: "secret-sig",
		ToolCalls:        []ToolCall{{ID: "id1", Type: "function", Function: FunctionCall{Name: "f", Arguments: `{}`}, ThoughtSignature: "tc-sig", SyntheticID: true}},
	}}
	wm, err := marshalWireMessages(msgs, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(wm)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, forbidden := range []string{"thought_signature", "synthetic_id", "secret-sig", "tc-sig"} {
		if strings.Contains(s, forbidden) {
			t.Errorf("OpenAI wire JSON leaked %q: %s", forbidden, s)
		}
	}
}

func TestStreamGoogle_SuccessThoughtsToolCallsAndUsage(t *testing.T) {
	var gotPath, gotQuery, gotKey, gotAuth string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotKey = r.Header.Get("x-goog-api-key")
		gotAuth = r.Header.Get("Authorization")
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"thinking...\",\"thought\":true}]}}],\"modelVersion\":\"gemini-2.5-pro-001\"}\n\n")
		fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"hello \"},{\"functionCall\":{\"name\":\"read_file\",\"args\":{\"path\":\"x.go\"}},\"thoughtSignature\":\"sig-fc\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":100,\"candidatesTokenCount\":20,\"thoughtsTokenCount\":30,\"cachedContentTokenCount\":40,\"totalTokenCount\":150}}\n\n")
	}))
	defer srv.Close()

	c := &Client{
		BaseURL:         srv.URL,
		Kind:            KindGoogle,
		ConfiguredModel: "models/gemini-2.5-pro",
		AuthHeader:      "Bearer AIzaTestKey",
		HTTP:            srv.Client(),
	}
	var streamed, reasoned strings.Builder
	msg, err := c.Stream(context.Background(), []Message{{Role: "user", Content: strPtr("hi")}}, nil,
		func(s string) { streamed.WriteString(s) },
		func(s string) { reasoned.WriteString(s) },
	)
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if gotPath != "/v1beta/models/gemini-2.5-pro:streamGenerateContent" || gotQuery != "alt=sse" {
		t.Errorf("request URL = %s?%s", gotPath, gotQuery)
	}
	if gotKey != "AIzaTestKey" || gotAuth != "" {
		t.Errorf("headers x-goog-api-key=%q Authorization=%q", gotKey, gotAuth)
	}
	if strings.Contains(string(gotBody), `"cwd"`) {
		t.Errorf("Google body must not include cwd: %s", string(gotBody))
	}
	if streamed.String() != "hello " || reasoned.String() != "thinking..." {
		t.Errorf("streamed=%q reasoned=%q", streamed.String(), reasoned.String())
	}
	if msg.Content == nil || *msg.Content != "hello " || len(msg.ToolCalls) != 1 {
		t.Fatalf("msg = %+v", msg)
	}
	tc := msg.ToolCalls[0]
	if tc.Function.Name != "read_file" || tc.ThoughtSignature != "sig-fc" || !tc.SyntheticID || tc.ID == "" {
		t.Errorf("toolCall = %+v", tc)
	}
	u := c.LastUsage()
	if !u.Exact || u.InputTok != 100 || u.OutputTok != 50 || u.ReasoningTok != 30 || u.CachedTok != 40 || u.ServedModel != "gemini-2.5-pro-001" {
		t.Errorf("usage = %+v", u)
	}
}

func TestStreamGoogle_ErrorAndTruncationCases(t *testing.T) {
	t.Run("truncation_without_finishReason", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"partial\"}]}}]}\n\n")
		}))
		defer srv.Close()
		c := &Client{BaseURL: srv.URL, Kind: KindGoogle, ConfiguredModel: "gemini-2.5-pro", HTTP: srv.Client()}
		_, err := c.Stream(context.Background(), []Message{{Role: "user", Content: strPtr("hi")}}, nil, nil, nil)
		if !errors.Is(err, ErrBackendStream) {
			t.Fatalf("got %v, want ErrBackendStream", err)
		}
	})

	t.Run("prompt_blocked_fatal", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"promptFeedback\":{\"blockReason\":\"SAFETY\"}}\n\n")
		}))
		defer srv.Close()
		c := &Client{BaseURL: srv.URL, Kind: KindGoogle, ConfiguredModel: "gemini-2.5-pro", HTTP: srv.Client()}
		_, err := c.Stream(context.Background(), []Message{{Role: "user", Content: strPtr("hi")}}, nil, nil, nil)
		if !errors.Is(err, ErrBackendFatal) {
			t.Fatalf("got %v, want ErrBackendFatal", err)
		}
	})

	t.Run("max_tokens_empty_and_partial", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"thought\",\"thought\":true}]},\"finishReason\":\"MAX_TOKENS\"}]}\n\n")
		}))
		defer srv.Close()
		c := &Client{BaseURL: srv.URL, Kind: KindGoogle, ConfiguredModel: "gemini-2.5-pro", HTTP: srv.Client()}
		_, err := c.Stream(context.Background(), []Message{{Role: "user", Content: strPtr("hi")}}, nil, nil, nil)
		if !errors.Is(err, ErrTokenLimitEmpty) {
			t.Fatalf("got %v, want ErrTokenLimitEmpty", err)
		}
	})

	t.Run("array_wrapped_400_fatal_prestream", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `[{"error":{"code":400,"message":"bad field","status":"INVALID_ARGUMENT"}}]`)
		}))
		defer srv.Close()
		c := &Client{BaseURL: srv.URL, Kind: KindGoogle, ConfiguredModel: "gemini-2.5-pro", HTTP: srv.Client()}
		_, err := c.Stream(context.Background(), []Message{{Role: "user", Content: strPtr("hi")}}, nil, nil, nil)
		if !errors.Is(err, ErrBackendFatal) || !errors.Is(err, ErrPreStreamStatus) || !strings.Contains(err.Error(), "INVALID_ARGUMENT: bad field") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("429_retryable_with_retry_after", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error":{"code":429,"message":"quota exceeded","status":"RESOURCE_EXHAUSTED"}}`)
		}))
		defer srv.Close()
		c := &Client{BaseURL: srv.URL, Kind: KindGoogle, ConfiguredModel: "gemini-2.5-pro", HTTP: srv.Client()}
		_, err := c.Stream(context.Background(), []Message{{Role: "user", Content: strPtr("hi")}}, nil, nil, nil)
		var hs *HTTPStatusError
		if !errors.Is(err, ErrBackendStream) || !errors.Is(err, ErrPreStreamStatus) || !errors.As(err, &hs) || hs.StatusCode != 429 || RetryAfterFromError(err).Seconds() != 7 {
			t.Fatalf("err=%v hs=%+v retryAfter=%v", err, hs, RetryAfterFromError(err))
		}
	})

	t.Run("partial_safety_fails_closed_and_records_usage", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"partial\"}]},\"finishReason\":\"SAFETY\"}],\"usageMetadata\":{\"promptTokenCount\":40,\"candidatesTokenCount\":5}}\n\n")
		}))
		defer srv.Close()
		c := &Client{BaseURL: srv.URL, Kind: KindGoogle, ConfiguredModel: "gemini-2.5-pro", HTTP: srv.Client()}
		_, err := c.Stream(context.Background(), []Message{{Role: "user", Content: strPtr("hi")}}, nil, nil, nil)
		if !errors.Is(err, ErrBackendFatal) || c.LastUsage().InputTok != 40 {
			t.Fatalf("err=%v usage=%+v", err, c.LastUsage())
		}
	})
}

func TestBuildGoogleRequest_StrictValidationAndZeroArgs(t *testing.T) {
	if _, err := BuildGoogleRequest("gemini-2.5-pro", []Message{{Role: "user", Images: []ImagePart{{DataURL: "not-a-data-url"}}}}, nil, nil, nil, nil, nil, nil); err == nil {
		t.Error("malformed image data URL must fail")
	}
	if _, err := BuildGoogleRequest("gemini-2.5-pro", []Message{{Role: "assistant", ToolCalls: []ToolCall{{ID: "1", Function: FunctionCall{Name: "f", Arguments: "{bad"}}}}}, nil, nil, nil, nil, nil, nil); err == nil {
		t.Error("invalid tool call JSON must fail")
	}
	if _, err := BuildGoogleRequest("gemini-2.5-pro", []Message{{Role: "tool", ToolCallID: "unknown", Content: strPtr("ok")}}, nil, nil, nil, nil, nil, nil); err == nil {
		t.Error("unresolved tool name must fail")
	}
	req, err := BuildGoogleRequest("gemini-2.5-pro", []Message{{Role: "user", Content: strPtr("")}, {Role: "assistant", ThoughtSignature: "ts", ToolCalls: []ToolCall{{ID: "1", Function: FunctionCall{Name: "ping", Arguments: "{}"}}}}}, nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("valid zero-arg request failed: %v", err)
	}
	b, _ := json.Marshal(req)
	if !strings.Contains(string(b), `"args":{}`) || !strings.Contains(string(b), `"thoughtSignature":"ts"`) || strings.Contains(string(b), `{}`+",") {
		t.Fatalf("unexpected marshaled request: %s", string(b))
	}
}

func TestIsGemini3Model_LatestAliasesAndMissingKeyGuard(t *testing.T) {
	for _, m := range []string{"gemini-4-neon", "gemini-3.8-flash", "gemini-flash-latest", "models/gemini-pro-latest", "gemini-flash-lite-latest"} {
		if !IsGemini3Model(m) {
			t.Errorf("IsGemini3Model(%q) = false, want true", m)
		}
	}
	if IsGemini3Model("gemini-2.5-pro") {
		t.Error("IsGemini3Model(gemini-2.5-pro) = true, want false")
	}
	c := &Client{BaseURL: "https://generativelanguage.googleapis.com", Kind: KindGoogle, ConfiguredModel: "gemini-4-neon"}
	_, err := c.Stream(context.Background(), []Message{{Role: "user", Content: strPtr("hi")}}, nil, nil, nil)
	if !errors.Is(err, ErrPreStreamStatus) || !errors.Is(err, ErrBackendFatal) || !strings.Contains(err.Error(), "missing Google API key") {
		t.Fatalf("missing key err = %v, want ErrPreStreamStatus+ErrBackendFatal mentioning missing Google API key", err)
	}
	if _, err := BuildGoogleRequest("gemini-4-neon", []Message{{Role: "assistant", ToolCalls: []ToolCall{{ID: "1", Function: FunctionCall{Name: "f", Arguments: "null"}}}}}, nil, nil, nil, nil, nil, nil); err == nil || strings.Contains(err.Error(), "%!w") {
		t.Fatalf("null args err = %v, want clean non-%%!w error", err)
	}
	tc := BuildGoogleThinkingConfig("gemini-4-neon", &ReasoningConfig{Effort: "medium", MaxTokens: 2048})
	if tc == nil || tc.ThinkingBudget == nil || *tc.ThinkingBudget != 2048 || tc.ThinkingLevel != "" {
		t.Fatalf("explicit MaxTokens on Gemini 3+ got %+v, want ThinkingBudget=2048 without ThinkingLevel", tc)
	}
}
