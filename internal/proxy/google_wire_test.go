package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGoogleFunctionCallArgsPrecision(t *testing.T) {
	const bigID = "9007199254740993"
	const roundedID = "9007199254740992"
	const argsJSON = `{"id":9007199254740993}`

	req, err := BuildGoogleRequest("gemini-2.5-pro", []Message{
		{Role: "user", Content: strPtr("hi")},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "call1", Type: "function", Function: FunctionCall{Name: "f", Arguments: argsJSON}}}},
	}, nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("BuildGoogleRequest: %v", err)
	}
	var fc *GoogleFunctionCall
	for _, c := range req.Contents {
		for _, p := range c.Parts {
			if p.FunctionCall != nil {
				fc = p.FunctionCall
			}
		}
	}
	if fc == nil {
		t.Fatal("BuildGoogleRequest produced no functionCall")
	}
	if string(fc.Args) != argsJSON {
		t.Errorf("Args = %s, want %s", string(fc.Args), argsJSON)
	}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	if !strings.Contains(string(raw), bigID) || strings.Contains(string(raw), roundedID) {
		t.Errorf("marshaled request = %s, want %s without %s", string(raw), bigID, roundedID)
	}
	var rt GoogleRequest
	if err := json.Unmarshal(raw, &rt); err != nil {
		t.Fatalf("unmarshal round-trip: %v", err)
	}
	var rtFC *GoogleFunctionCall
	for _, c := range rt.Contents {
		for _, p := range c.Parts {
			if p.FunctionCall != nil {
				rtFC = p.FunctionCall
			}
		}
	}
	if rtFC == nil || string(rtFC.Args) != argsJSON {
		t.Errorf("round-tripped Args = %v, want %s", rtFC, argsJSON)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"f","args":{"id":9007199254740993}}}]},"finishReason":"STOP"}]}`+"\n\n")
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, Kind: KindGoogle, ConfiguredModel: "gemini-2.5-pro", HTTP: srv.Client()}
	msg, err := c.streamGoogle(context.Background(), []Message{{Role: "user", Content: strPtr("hi")}}, nil, nil, nil)
	if err != nil {
		t.Fatalf("streamGoogle: %v", err)
	}
	if len(msg.ToolCalls) != 1 {
		t.Fatalf("len(ToolCalls) = %d, want 1", len(msg.ToolCalls))
	}
	got := msg.ToolCalls[0].Function.Arguments
	if !strings.Contains(got, bigID) || strings.Contains(got, roundedID) {
		t.Errorf("streamed Arguments = %s, want %s without %s", got, bigID, roundedID)
	}
}

func TestGoogleMaxOutputTokensBumpAndClamp(t *testing.T) {
	maxTokens := 10000
	req, err := BuildGoogleRequest("gemini-2.5-pro", []Message{{Role: "user", Content: strPtr("hi")}}, nil, nil, nil, &maxTokens, nil, &ReasoningConfig{MaxTokens: 8192})
	if err != nil {
		t.Fatalf("BuildGoogleRequest: %v", err)
	}
	if req.GenerationConfig == nil || req.GenerationConfig.MaxOutputTokens == nil || *req.GenerationConfig.MaxOutputTokens != 18192 {
		t.Fatalf("MaxOutputTokens = %v, want 18192", req.GenerationConfig)
	}
	c := &Client{OutputTokenLimit: 8192}
	ClampGoogleOutputTokens(&req, c.GetOutputTokenLimit())
	if *req.GenerationConfig.MaxOutputTokens != 8192 {
		t.Fatalf("after clamp MaxOutputTokens = %d, want 8192", *req.GenerationConfig.MaxOutputTokens)
	}
}

func TestGoogleEmptyContentsRejected(t *testing.T) {
	_, err := BuildGoogleRequest("gemini-2.5-pro", []Message{{Role: "system", Content: strPtr("sys")}}, nil, nil, nil, nil, nil, nil)
	if err == nil {
		t.Fatal("system-only request must fail")
	}
	if !strings.Contains(err.Error(), "no conversation contents") {
		t.Fatalf("err = %q, want mention of %q", err.Error(), "no conversation contents")
	}
}

func TestGoogleBuiltInToolsAndGroundingMetadata(t *testing.T) {
	loc := &GoogleLatLng{Latitude: 47.37, Longitude: 8.54}
	req := &GoogleRequest{}
	ApplyGoogleBuiltInTools(req, []string{"google_search", "google_maps", "url_context"}, loc)
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	for _, want := range []string{`"googleSearch":{}`, `"googleMaps":{}`, `"urlContext":{}`, `"retrievalConfig":{"latLng":{"latitude":47.37,"longitude":8.54}}`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("ApplyGoogleBuiltInTools body = %s, want %s", string(raw), want)
		}
	}
	if req.ToolConfig == nil || req.ToolConfig.RetrievalConfig == nil || req.ToolConfig.RetrievalConfig.LatLng == nil ||
		req.ToolConfig.RetrievalConfig.LatLng.Latitude != 47.37 || req.ToolConfig.RetrievalConfig.LatLng.Longitude != 8.54 {
		t.Errorf("toolConfig.retrievalConfig.latLng = %+v, want latitude 47.37 longitude 8.54", req.ToolConfig)
	}

	custom := &GoogleRequest{Tools: []GoogleTool{{FunctionDeclarations: []GoogleFunctionDecl{{Name: "custom"}}}}}
	ApplyGoogleBuiltInTools(custom, []string{"google_search", "google_maps", "url_context"}, loc)
	if len(custom.Tools) != 1 || custom.Tools[0].GoogleSearch != nil || custom.Tools[0].GoogleMaps != nil || custom.Tools[0].URLContext != nil || custom.ToolConfig != nil {
		t.Errorf("ApplyGoogleBuiltInTools with custom functionDeclarations = %+v, want no-op", custom)
	}

	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Hello "}]}}]}`+"\n\n")
		fmt.Fprint(w, `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"world"}]},"finishReason":"STOP","groundingMetadata":{"webSearchQueries":["zurich weather"],"groundingChunks":[{"web":{"uri":"https://example.com","title":"Example"}}]},"urlContextMetadata":{"urlMetadata":[{"retrievedUrl":"https://example.com","urlRetrievalStatus":"URL_RETRIEVAL_STATUS_SUCCESS"}]}}]}`+"\n\n")
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, Kind: KindGoogle, ConfiguredModel: "gemini-2.5-flash", HTTP: srv.Client(), GoogleTools: []string{"google_maps", "google_search"}, GoogleLocation: &GoogleLatLng{Latitude: 47.37, Longitude: 8.54}}
	msg, err := c.streamGoogle(context.Background(), []Message{{Role: "user", Content: strPtr("hi")}}, nil, nil, nil)
	if err != nil {
		t.Fatalf("streamGoogle: %v", err)
	}
	if msg.Content == nil || *msg.Content != "Hello world" {
		t.Errorf("msg.Content = %v, want %q", msg.Content, "Hello world")
	}
	for _, want := range []string{`"googleSearch":{}`, `"googleMaps":{}`, `"retrievalConfig":{"latLng":{"latitude":47.37,"longitude":8.54}}`} {
		if !strings.Contains(string(gotBody), want) {
			t.Errorf("request body = %s, want %s", string(gotBody), want)
		}
	}

	gm, um := c.LastGoogleGrounding()
	if gm == nil {
		t.Fatal("LastGoogleGrounding groundingMetadata = nil")
	}
	if len(gm.WebSearchQueries) != 1 || gm.WebSearchQueries[0] != "zurich weather" {
		t.Errorf("WebSearchQueries = %v, want [zurich weather]", gm.WebSearchQueries)
	}
	if len(gm.GroundingChunks) != 1 || gm.GroundingChunks[0].Web == nil || gm.GroundingChunks[0].Web.URI != "https://example.com" || gm.GroundingChunks[0].Web.Title != "Example" {
		t.Errorf("GroundingChunks = %+v, want 1 web chunk https://example.com Example", gm.GroundingChunks)
	}
	if um == nil {
		t.Fatal("LastGoogleGrounding urlContextMetadata = nil")
	}
	if len(um.URLMetadata) != 1 || um.URLMetadata[0].RetrievedURL != "https://example.com" || um.URLMetadata[0].URLRetrievalStatus != "URL_RETRIEVAL_STATUS_SUCCESS" {
		t.Errorf("URLMetadata = %+v, want 1 entry https://example.com URL_RETRIEVAL_STATUS_SUCCESS", um.URLMetadata)
	}
}

func TestGoogleFunctionResponseErrorKey(t *testing.T) {
	req, err := BuildGoogleRequest("gemini-2.5-pro", []Message{
		{Role: "user", Content: strPtr("run")},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "c1", Type: "function", Function: FunctionCall{Name: "run_shell", Arguments: `{}`}}, {ID: "c2", Type: "function", Function: FunctionCall{Name: "read_file", Arguments: `{}`}}}},
		{Role: "tool", ToolCallID: "c1", Name: "run_shell", Content: strPtr("ERROR: permission denied")},
		{Role: "tool", ToolCallID: "c2", Name: "read_file", Content: strPtr("ok")},
	}, nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("BuildGoogleRequest: %v", err)
	}
	parts := req.Contents[len(req.Contents)-1].Parts
	if parts[0].FunctionResponse.Response["error"] != "ERROR: permission denied" || parts[1].FunctionResponse.Response["output"] != "ok" {
		t.Fatalf("unexpected responses: %#v / %#v", parts[0].FunctionResponse.Response, parts[1].FunctionResponse.Response)
	}
}
