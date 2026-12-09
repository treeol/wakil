package proxy

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/treeol/wakil/internal/config"
)

// GoogleRequest is the request body for Gemini's generateContent /
// streamGenerateContent endpoints.
type GoogleRequest struct {
	SystemInstruction *GoogleContent          `json:"systemInstruction,omitempty"`
	Contents          []GoogleContent         `json:"contents"`
	Tools             []GoogleTool            `json:"tools,omitempty"`
	ToolConfig        *GoogleToolConfig       `json:"toolConfig,omitempty"`
	GenerationConfig  *GoogleGenerationConfig `json:"generationConfig,omitempty"`
}

// GoogleContent is one role-scoped turn in a Gemini conversation.
type GoogleContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []GooglePart `json:"parts"`
}

// GooglePart is a single multimodal/text/tool/thought element inside a turn.
type GooglePart struct {
	Text             string                  `json:"text,omitempty"`
	Thought          bool                    `json:"thought,omitempty"`
	ThoughtSignature string                  `json:"thoughtSignature,omitempty"`
	InlineData       *GoogleBlob             `json:"inlineData,omitempty"`
	FunctionCall     *GoogleFunctionCall     `json:"functionCall,omitempty"`
	FunctionResponse *GoogleFunctionResponse `json:"functionResponse,omitempty"`
}

// GoogleBlob carries inline base64 image data for Gemini vision requests.
type GoogleBlob struct {
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

// GoogleFunctionCall is a model-emitted tool call.
// Args omits omitempty so zero-argument tool calls always serialize "args": {}.
// RawMessage preserves >53-bit integer precision across tool-call round trips.
type GoogleFunctionCall struct {
	ID   string          `json:"id,omitempty"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

// GoogleFunctionResponse is a user-supplied tool result.
type GoogleFunctionResponse struct {
	ID       string         `json:"id,omitempty"`
	Name     string         `json:"name"`
	Response map[string]any `json:"response"`
}

// GoogleTool declares function tools for Gemini.
type GoogleTool struct {
	FunctionDeclarations []GoogleFunctionDecl `json:"functionDeclarations,omitempty"`
	GoogleSearch         *struct{}            `json:"googleSearch,omitempty"`
	GoogleMaps           *struct{}            `json:"googleMaps,omitempty"`
	URLContext           *struct{}            `json:"urlContext,omitempty"`
}

// GoogleFunctionDecl declares one callable tool using JSON Schema.
type GoogleFunctionDecl struct {
	Name                 string          `json:"name"`
	Description          string          `json:"description,omitempty"`
	ParametersJsonSchema json.RawMessage `json:"parametersJsonSchema,omitempty"`
}

// GoogleToolConfig controls Gemini function calling mode.
type GoogleToolConfig struct {
	FunctionCallingConfig *GoogleFunctionCallingConfig `json:"functionCallingConfig,omitempty"`
	RetrievalConfig       *GoogleRetrievalConfig       `json:"retrievalConfig,omitempty"`
}

// GoogleRetrievalConfig configures location context for Google Maps grounding.
type GoogleRetrievalConfig struct {
	LatLng *GoogleLatLng `json:"latLng,omitempty"`
}

// GoogleLatLng is a WGS84 latitude/longitude pair.
type GoogleLatLng struct {
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
}

// GoogleFunctionCallingConfig holds the Gemini calling mode ("AUTO", "NONE", "ANY").
type GoogleFunctionCallingConfig struct {
	Mode string `json:"mode"`
}

// GoogleGenerationConfig carries sampling, output token, and thinking settings.
type GoogleGenerationConfig struct {
	Temperature     *float64              `json:"temperature,omitempty"`
	TopP            *float64              `json:"topP,omitempty"`
	MaxOutputTokens *int                  `json:"maxOutputTokens,omitempty"`
	ThinkingConfig  *GoogleThinkingConfig `json:"thinkingConfig,omitempty"`
}

// GoogleThinkingConfig configures Gemini thinking. Callers must set at most
// one of ThinkingBudget (Gemini 2.5) or ThinkingLevel (Gemini 3+).
type GoogleThinkingConfig struct {
	IncludeThoughts bool   `json:"includeThoughts,omitempty"`
	ThinkingBudget  *int   `json:"thinkingBudget,omitempty"`
	ThinkingLevel   string `json:"thinkingLevel,omitempty"`
}

// GoogleStreamChunk is one SSE JSON payload from :streamGenerateContent?alt=sse.
type GoogleStreamChunk struct {
	Candidates     []GoogleCandidate     `json:"candidates"`
	UsageMetadata  *GoogleUsageMetadata  `json:"usageMetadata,omitempty"`
	PromptFeedback *GooglePromptFeedback `json:"promptFeedback,omitempty"`
	ModelVersion   string                `json:"modelVersion,omitempty"`
	Error          *GoogleAPIError       `json:"error,omitempty"`
}

// GoogleCandidate is one response candidate inside a Gemini stream chunk.
type GoogleCandidate struct {
	Content            *GoogleContent            `json:"content,omitempty"`
	FinishReason       string                    `json:"finishReason,omitempty"`
	FinishMessage      string                    `json:"finishMessage,omitempty"`
	GroundingMetadata  *GoogleGroundingMetadata  `json:"groundingMetadata,omitempty"`
	URLContextMetadata *GoogleURLContextMetadata `json:"urlContextMetadata,omitempty"`
}

// GoogleGroundingMetadata holds Google Search / Maps grounding sources and queries.
type GoogleGroundingMetadata struct {
	WebSearchQueries []string               `json:"webSearchQueries,omitempty"`
	GroundingChunks  []GoogleGroundingChunk `json:"groundingChunks,omitempty"`
}

// GoogleGroundingChunk is one cited web or maps source returned by Google grounding.
type GoogleGroundingChunk struct {
	Web  *GoogleGroundingWeb  `json:"web,omitempty"`
	Maps *GoogleGroundingMaps `json:"maps,omitempty"`
}

// GoogleGroundingWeb is a cited web source.
type GoogleGroundingWeb struct {
	URI   string `json:"uri,omitempty"`
	Title string `json:"title,omitempty"`
}

// GoogleGroundingMaps is a cited Google Maps place.
type GoogleGroundingMaps struct {
	URI     string `json:"uri,omitempty"`
	Title   string `json:"title,omitempty"`
	PlaceID string `json:"placeId,omitempty"`
}

// GoogleURLContextMetadata holds URL fetch outcomes for the urlContext tool.
type GoogleURLContextMetadata struct {
	URLMetadata []GoogleURLMetadata `json:"urlMetadata,omitempty"`
}

// GoogleURLMetadata records the retrieval status of one URL.
type GoogleURLMetadata struct {
	RetrievedURL       string `json:"retrievedUrl,omitempty"`
	URLRetrievalStatus string `json:"urlRetrievalStatus,omitempty"`
}

// GooglePromptFeedback reports prompt-level safety blocks.
type GooglePromptFeedback struct {
	BlockReason        string `json:"blockReason,omitempty"`
	BlockReasonMessage string `json:"blockReasonMessage,omitempty"`
}

// GoogleUsageMetadata carries token counts reported by Gemini.
type GoogleUsageMetadata struct {
	PromptTokenCount        int64 `json:"promptTokenCount"`
	CandidatesTokenCount    int64 `json:"candidatesTokenCount"`
	ThoughtsTokenCount      int64 `json:"thoughtsTokenCount"`
	CachedContentTokenCount int64 `json:"cachedContentTokenCount"`
	TotalTokenCount         int64 `json:"totalTokenCount"`
}

// GoogleAPIError is the error object returned by Gemini REST/SSE responses.
type GoogleAPIError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Status  string `json:"status"`
}

// GoogleStreamURL returns the SSE streamGenerateContent endpoint URL.
func GoogleStreamURL(baseURL, model string) string {
	base := strings.TrimRight(baseURL, "/")
	return base + "/v1beta/models/" + url.PathEscape(GoogleModelID(model)) + ":streamGenerateContent?alt=sse"
}

// GoogleModelsURL returns the paginated v1beta models listing URL.
func GoogleModelsURL(baseURL, pageToken string) string {
	base := strings.TrimRight(baseURL, "/")
	u := base + "/v1beta/models?pageSize=1000"
	if pageToken != "" {
		u += "&pageToken=" + url.QueryEscape(pageToken)
	}
	return u
}

// GoogleModelInfoURL returns the v1beta model metadata URL.
func GoogleModelInfoURL(baseURL, model string) string {
	base := strings.TrimRight(baseURL, "/")
	return base + "/v1beta/models/" + url.PathEscape(GoogleModelID(model))
}

// ParseGoogleErrorBody extracts a readable message from Gemini's object or
// array-wrapped error response bodies.
func ParseGoogleErrorBody(body []byte) string {
	type errEnv struct {
		Error *GoogleAPIError `json:"error"`
	}
	format := func(e *GoogleAPIError) string {
		if e == nil || strings.TrimSpace(e.Message) == "" {
			return ""
		}
		if e.Status != "" {
			return e.Status + ": " + strings.TrimSpace(e.Message)
		}
		return strings.TrimSpace(e.Message)
	}
	var single errEnv
	if json.Unmarshal(body, &single) == nil {
		if msg := format(single.Error); msg != "" {
			return msg
		}
	}
	var arr []errEnv
	if json.Unmarshal(body, &arr) == nil {
		for _, item := range arr {
			if msg := format(item.Error); msg != "" {
				return msg
			}
		}
	}
	return strings.TrimSpace(string(body))
}

// IsGemini3Model reports whether model uses Gemini 3+ thinkingLevel semantics
// instead of Gemini 2.5 thinkingBudget semantics.
func IsGemini3Model(model string) bool {
	id := strings.ToLower(GoogleModelID(model))
	return strings.HasPrefix(id, "gemini-3") ||
		strings.HasPrefix(id, "gemini-4") ||
		id == "gemini-flash-latest" ||
		id == "gemini-pro-latest" ||
		id == "gemini-flash-lite-latest"
}

// BuildGoogleThinkingConfig maps Wakil's ReasoningConfig onto Gemini's
// model-appropriate thinkingConfig (never setting both thinkingLevel and
// thinkingBudget).
func BuildGoogleThinkingConfig(model string, r *ReasoningConfig) *GoogleThinkingConfig {
	if r == nil {
		return nil
	}
	effort := strings.ToLower(strings.TrimSpace(r.Effort))
	if IsGemini3Model(model) {
		if r.MaxTokens > 0 {
			b := r.MaxTokens
			return &GoogleThinkingConfig{IncludeThoughts: !r.Exclude, ThinkingBudget: &b}
		}
		level := ""
		switch effort {
		case "none", "off", "minimal":
			level = "MINIMAL"
		case "low":
			level = "LOW"
		case "medium":
			level = "MEDIUM"
		case "high", "xhigh", "max":
			level = "HIGH"
		}
		include := !r.Exclude && effort != "none" && effort != "off"
		if level != "" {
			return &GoogleThinkingConfig{IncludeThoughts: include, ThinkingLevel: level}
		}
		if r.Enabled {
			return &GoogleThinkingConfig{IncludeThoughts: include}
		}
		return nil
	}

	if effort == "none" || effort == "off" {
		if strings.Contains(strings.ToLower(GoogleModelID(model)), "2.5-pro") {
			return nil
		}
		zero := 0
		return &GoogleThinkingConfig{ThinkingBudget: &zero}
	}
	budget := r.MaxTokens
	if budget <= 0 {
		budget = config.EffortToBudget[effort]
	}
	if budget > 0 {
		b := budget
		return &GoogleThinkingConfig{IncludeThoughts: !r.Exclude, ThinkingBudget: &b}
	}
	if r.Enabled {
		return &GoogleThinkingConfig{IncludeThoughts: !r.Exclude}
	}
	return nil
}

// BuildGoogleRequest translates Wakil's internal conversation messages, tool
// declarations, and sampling/thinking settings into a native Gemini request.
func BuildGoogleRequest(
	model string,
	messages []Message,
	tools []Tool,
	temp, topP *float64,
	maxTokens *int,
	toolChoice *string,
	reasoning *ReasoningConfig,
) (GoogleRequest, error) {
	var sysParts []string
	var contents []GoogleContent
	callNameByID := map[string]string{}
	syntheticByID := map[string]bool{}

	appendRole := func(role string, parts []GooglePart) {
		if len(parts) == 0 {
			return
		}
		if n := len(contents); n > 0 && contents[n-1].Role == role {
			contents[n-1].Parts = append(contents[n-1].Parts, parts...)
			return
		}
		contents = append(contents, GoogleContent{Role: role, Parts: parts})
	}

	for _, m := range messages {
		switch m.Role {
		case "system":
			if m.Content != nil && *m.Content != "" {
				sysParts = append(sysParts, *m.Content)
			}
		case "user":
			var parts []GooglePart
			if m.Content != nil && *m.Content != "" {
				parts = append(parts, GooglePart{Text: *m.Content})
			}
			for _, img := range m.Images {
				mime, b64, err := splitImageDataURL(img)
				if err != nil {
					return GoogleRequest{}, err
				}
				parts = append(parts, GooglePart{InlineData: &GoogleBlob{MimeType: mime, Data: b64}})
			}
			appendRole("user", parts)
		case "assistant":
			var parts []GooglePart
			if m.Content != nil && *m.Content != "" {
				sig := ""
				if m.ThoughtSignature != "" && (len(m.ToolCalls) == 0 || m.ToolCalls[0].ThoughtSignature == "") {
					sig = m.ThoughtSignature
				}
				parts = append(parts, GooglePart{Text: *m.Content, ThoughtSignature: sig})
			}
			carryMsgSig := m.ThoughtSignature != "" && (m.Content == nil || *m.Content == "") && len(m.ToolCalls) > 0 && m.ToolCalls[0].ThoughtSignature == ""
			for i, tc := range m.ToolCalls {
				callNameByID[tc.ID] = tc.Function.Name
				if tc.SyntheticID {
					syntheticByID[tc.ID] = true
				}
				args := json.RawMessage("{}")
				if s := strings.TrimSpace(tc.Function.Arguments); s != "" {
					var obj map[string]json.RawMessage
					if err := json.Unmarshal([]byte(s), &obj); err != nil {
						return GoogleRequest{}, fmt.Errorf("google request: invalid JSON object arguments for tool %q: %w", tc.Function.Name, err)
					}
					if obj == nil {
						return GoogleRequest{}, fmt.Errorf("google request: tool %q arguments must be a JSON object, got null", tc.Function.Name)
					}
					args = json.RawMessage(s)
				}
				fcID := tc.ID
				if tc.SyntheticID {
					fcID = ""
				}
				sig := tc.ThoughtSignature
				if i == 0 && carryMsgSig {
					sig = m.ThoughtSignature
				}
				parts = append(parts, GooglePart{
					FunctionCall: &GoogleFunctionCall{
						ID:   fcID,
						Name: tc.Function.Name,
						Args: args,
					},
					ThoughtSignature: sig,
				})
			}
			appendRole("model", parts)
		case "tool":
			fnName := m.Name
			if fnName == "" {
				fnName = callNameByID[m.ToolCallID]
			}
			if fnName == "" {
				return GoogleRequest{}, fmt.Errorf("google request: unresolved function name for tool_call_id %q", m.ToolCallID)
			}
			frID := m.ToolCallID
			if syntheticByID[m.ToolCallID] {
				frID = ""
			}
			outStr := ""
			if m.Content != nil {
				outStr = *m.Content
			}
			respPayload := map[string]any{"output": outStr}
			if strings.HasPrefix(outStr, "ERROR:") {
				respPayload = map[string]any{"error": outStr}
			}
			appendRole("user", []GooglePart{{
				FunctionResponse: &GoogleFunctionResponse{
					ID:       frID,
					Name:     fnName,
					Response: respPayload,
				},
			}})
		}
	}

	req := GoogleRequest{Contents: contents}
	if len(sysParts) > 0 {
		req.SystemInstruction = &GoogleContent{
			Parts: []GooglePart{{Text: strings.Join(sysParts, "\n\n")}},
		}
	}

	if len(tools) > 0 {
		decls := make([]GoogleFunctionDecl, 0, len(tools))
		for _, t := range tools {
			var params json.RawMessage
			trimmed := strings.TrimSpace(string(t.Function.Parameters))
			if trimmed != "" && trimmed != "null" {
				params = t.Function.Parameters
			}
			decls = append(decls, GoogleFunctionDecl{
				Name:                 t.Function.Name,
				Description:          t.Function.Description,
				ParametersJsonSchema: params,
			})
		}
		req.Tools = []GoogleTool{{FunctionDeclarations: decls}}

		if toolChoice != nil {
			mode := ""
			switch strings.ToLower(strings.TrimSpace(*toolChoice)) {
			case "auto":
				mode = "AUTO"
			case "none":
				mode = "NONE"
			case "required":
				mode = "ANY"
			}
			if mode != "" {
				req.ToolConfig = &GoogleToolConfig{
					FunctionCallingConfig: &GoogleFunctionCallingConfig{Mode: mode},
				}
			}
		}
	}

	if len(req.Contents) == 0 {
		return GoogleRequest{}, fmt.Errorf("%w: google request: cannot send request with no conversation contents", ErrBackendFatal)
	}

	maxOut := 32768
	if maxTokens != nil {
		maxOut = *maxTokens
	}
	baseMaxOut := maxOut
	tc := BuildGoogleThinkingConfig(model, reasoning)
	if tc != nil && tc.ThinkingBudget != nil && *tc.ThinkingBudget > 0 && maxOut < *tc.ThinkingBudget+baseMaxOut {
		maxOut = *tc.ThinkingBudget + baseMaxOut
	}
	req.GenerationConfig = &GoogleGenerationConfig{
		Temperature:     temp,
		TopP:            topP,
		MaxOutputTokens: &maxOut,
		ThinkingConfig:  tc,
	}

	return req, nil
}

// ApplyGoogleBuiltInTools appends Google native built-in tools to req when req
// has no existing tools.
func ApplyGoogleBuiltInTools(req *GoogleRequest, toolNames []string, loc *GoogleLatLng) {
	if req == nil || len(toolNames) == 0 || len(req.Tools) != 0 {
		return
	}
	seen := map[string]bool{}
	mapsEnabled := false
	for _, name := range toolNames {
		switch strings.TrimSpace(name) {
		case "google_search", "google:search":
			if seen["google_search"] {
				continue
			}
			seen["google_search"] = true
			req.Tools = append(req.Tools, GoogleTool{GoogleSearch: &struct{}{}})
		case "google_maps", "google:maps":
			if seen["google_maps"] {
				continue
			}
			seen["google_maps"] = true
			mapsEnabled = true
			req.Tools = append(req.Tools, GoogleTool{GoogleMaps: &struct{}{}})
		case "url_context", "google:url_context":
			if seen["url_context"] {
				continue
			}
			seen["url_context"] = true
			req.Tools = append(req.Tools, GoogleTool{URLContext: &struct{}{}})
		}
	}
	if loc != nil && mapsEnabled {
		if req.ToolConfig == nil {
			req.ToolConfig = &GoogleToolConfig{}
		}
		req.ToolConfig.RetrievalConfig = &GoogleRetrievalConfig{LatLng: &GoogleLatLng{Latitude: loc.Latitude, Longitude: loc.Longitude}}
	}
}

// ClampGoogleOutputTokens caps req.GenerationConfig.MaxOutputTokens against
// limit when limit > 0, and ensures ThinkingBudget stays strictly below limit.
func ClampGoogleOutputTokens(req *GoogleRequest, limit int) {
	if req == nil || req.GenerationConfig == nil || req.GenerationConfig.MaxOutputTokens == nil || limit <= 0 {
		return
	}
	if *req.GenerationConfig.MaxOutputTokens > limit {
		v := limit
		req.GenerationConfig.MaxOutputTokens = &v
	}
	if tc := req.GenerationConfig.ThinkingConfig; tc != nil && tc.ThinkingBudget != nil && *tc.ThinkingBudget >= limit {
		b := limit / 2
		tc.ThinkingBudget = &b
	}
}

func splitImageDataURL(img ImagePart) (mime, b64 string, err error) {
	mime = strings.TrimSpace(img.MIME)
	s := strings.TrimSpace(img.DataURL)
	if strings.HasPrefix(s, "data:") {
		if rest := s[len("data:"):]; rest != "" {
			if idx := strings.Index(rest, ";base64,"); idx >= 0 {
				if m := strings.TrimSpace(rest[:idx]); m != "" {
					mime = m
				}
				if b64 = strings.TrimSpace(rest[idx+len(";base64,"):]); mime != "" && b64 != "" {
					return mime, b64, nil
				}
			}
		}
	}
	return "", "", fmt.Errorf("google request: malformed image data URL")
}
