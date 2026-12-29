package proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/treeol/wakil/internal/diag"
)

var (
	googleSynthSeq    atomic.Uint64
	googleSynthPrefix = fmt.Sprintf("call_google_%x_", time.Now().UnixNano())
)

// streamGoogle executes one native Gemini :streamGenerateContent?alt=sse call
// and assembles the assistant Message with full parity to Client.Stream.
func (c *Client) streamGoogle(ctx context.Context, messages []Message, tools []Tool, sink Sink, reasoningSink Sink) (Message, error) {
	model := c.Model
	if c.ConfiguredModel != "" {
		model = c.ConfiguredModel
	}
	apiModel := GoogleModelID(model)
	if apiModel == "" {
		return Message{}, fmt.Errorf("%w: google endpoint requires a non-empty model", ErrBackendFatal)
	}
	var apiKey string
	if c.AuthSource == nil {
		var err error
		apiKey, err = GoogleAPIKey(c.AuthHeader)
		if err != nil {
			return Message{}, fmt.Errorf("%w: %w", ErrBackendFatal, err)
		}
	}

	greq, err := BuildGoogleRequest(apiModel, messages, tools, c.Temperature, c.TopP, c.MaxTokens, c.ToolChoice, c.Reasoning)
	if err != nil {
		return Message{}, err
	}
	ClampGoogleOutputTokens(&greq, c.GetOutputTokenLimit())
	ApplyGoogleBuiltInTools(&greq, c.GoogleTools, c.GoogleLocation)
	raw, err := json.Marshal(greq)
	if err != nil {
		return Message{}, err
	}

	// Pre-send byte guard: trim the largest tool results to fit MaxRequestBytes.
	trimmedRequest := false
	if c.MaxRequestBytes > 0 && len(raw) > c.MaxRequestBytes {
		trimmedRequest = true
		trimmed := trimToolResults(messages, len(raw), c.MaxRequestBytes)
		if trimmed == nil {
			return Message{}, fmt.Errorf("%w: request %d B exceeds byte limit %d B and no large tool results to trim",
				ErrBackendFatal, len(raw), c.MaxRequestBytes)
		}
		greq, err = BuildGoogleRequest(apiModel, trimmed, tools, c.Temperature, c.TopP, c.MaxTokens, c.ToolChoice, c.Reasoning)
		if err != nil {
			return Message{}, err
		}
		ClampGoogleOutputTokens(&greq, c.GetOutputTokenLimit())
		ApplyGoogleBuiltInTools(&greq, c.GoogleTools, c.GoogleLocation)
		raw, err = json.Marshal(greq)
		if err != nil {
			return Message{}, err
		}
		if len(raw) > c.MaxRequestBytes {
			return Message{}, fmt.Errorf("%w: request %d B still exceeds byte limit %d B after trimming tool results",
				ErrBackendFatal, len(raw), c.MaxRequestBytes)
		}
	}

	pol, effectiveBase := c.applyStreamPolicy(apiModel, raw)
	if pol.EnforcementErr != nil {
		return Message{}, pol.EnforcementErr
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, GoogleStreamURL(effectiveBase, apiModel), bytes.NewReader(raw))
	if err != nil {
		return Message{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if c.AuthSource != nil {
		authName, authVal, authErr := c.AuthSource(ctx)
		if authErr != nil {
			return Message{}, fmt.Errorf("%w: %w: %w", ErrPreStreamStatus, ErrBackendFatal, authErr)
		}
		if authVal == "" && (c.BaseURL == "" || strings.Contains(strings.ToLower(c.BaseURL), "googleapis.com")) {
			return Message{}, fmt.Errorf("%w: %w: empty OAuth token for Google endpoint", ErrPreStreamStatus, ErrBackendFatal)
		}
		if authVal != "" {
			req.Header.Set(authName, authVal)
		}
	} else {
		if apiKey == "" && (c.BaseURL == "" || strings.Contains(strings.ToLower(c.BaseURL), "googleapis.com")) {
			return Message{}, fmt.Errorf("%w: %w: missing Google API key (set GEMINI_API_KEY, GOOGLE_API_KEY, or endpoint auth_header/api_key_env)", ErrPreStreamStatus, ErrBackendFatal)
		}
		if apiKey != "" {
			req.Header.Set("x-goog-api-key", apiKey)
		}
	}

	promptTok := estimatePromptTokens(len(raw), hasImages(messages), c.calibratedTokensPerByte())
	c.setUsageForRequest(UsageStat{InputTok: promptTok}, true)

	requestStart := time.Now()
	var firstByteRecorded bool

	httpc := c.HTTP
	if httpc == nil {
		httpc = http.DefaultClient
	}
	resp, err := httpc.Do(req)
	if err != nil {
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return Message{}, ctx.Err()
		}
		diag.Printf("proxy: google stream error phase=do_request model=%s elapsed_ms=%d err=%v\n",
			apiModel, time.Since(requestStart).Milliseconds(), err)
		return Message{}, wrapStreamErr(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		msg := ParseGoogleErrorBody(body)
		statusErr := &HTTPStatusError{StatusCode: resp.StatusCode, Body: string(body), RetryAfter: ParseRetryAfter(resp.Header.Get("Retry-After"))}
		if isFatalStatus(resp.StatusCode) {
			return Message{}, fmt.Errorf("%w: %w: %w: %s", ErrPreStreamStatus, ErrBackendFatal, statusErr, msg)
		}
		return Message{}, fmt.Errorf("%w: %w: %w: %s", ErrPreStreamStatus, ErrBackendStream, statusErr, msg)
	}

	c.SetGrounding(false, 0, nil)
	c.SetGoogleGrounding(nil, nil)
	c.SetLastUsedBackend("")

	var (
		content          strings.Builder
		toolCalls        []ToolCall
		textThoughtSig   string
		usageSeen        bool
		usage            UsageStat
		reasoningChars   int
		finishReason     string
		finishMessage    string
		blockReason      string
		sawFinish        bool
		bytesRead        int
		chunks           int
		dataLines        []string
		accumulatedBytes int
		lastGrounding    *GoogleGroundingMetadata
		lastURLContext   *GoogleURLContextMetadata
	)

	const maxSSELineSize = 10 * 1024 * 1024
	idleTimeout := c.StreamIdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = 120 * time.Second
	}
	bodyReader := newIdleReader(resp.Body, idleTimeout)
	defer bodyReader.Close()
	maxBytes := c.effectiveMaxStreamBytes()
	exceededErr := func() error {
		if usageSeen {
			usage.Exact = true
			c.setUsageForRequest(usage, false)
		}
		return fmt.Errorf("%w: Google stream response exceeded maximum aggregate size of %d bytes", ErrBackendFatal, maxBytes)
	}

	processEvent := func(payload string) error {
		payload = strings.TrimSpace(payload)
		if payload == "" || payload == "[DONE]" {
			return nil
		}
		accumulatedBytes += len(payload)
		if accumulatedBytes > maxBytes {
			return exceededErr()
		}
		var chunk GoogleStreamChunk
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			atomic.AddInt64(&c.malformedChunks, 1)
			diag.Printf("proxy: google malformed SSE chunk at ~%d bytes: %v (data: %.120q)\n", bytesRead, err, payload)
			return wrapStreamErr(fmt.Errorf("malformed Google SSE chunk at ~%d bytes: %w", bytesRead, err))
		}
		chunks++
		if !firstByteRecorded {
			firstByteRecorded = true
			c.setLastLatencyMs(time.Since(requestStart).Milliseconds())
		}
		if chunk.Error != nil {
			msg := strings.TrimSpace(chunk.Error.Message)
			if chunk.Error.Status != "" {
				msg = chunk.Error.Status + ": " + msg
			}
			if chunk.Error.Code > 0 && isFatalStatus(chunk.Error.Code) {
				return fmt.Errorf("%w: Google stream error (%d): %s", ErrBackendFatal, chunk.Error.Code, msg)
			}
			return wrapStreamErr(fmt.Errorf("Google stream error (%d): %s", chunk.Error.Code, msg))
		}
		if chunk.ModelVersion != "" {
			usage.ServedModel = chunk.ModelVersion
		}
		if chunk.UsageMetadata != nil {
			usageSeen = true
			usage.InputTok = chunk.UsageMetadata.PromptTokenCount
			usage.ReasoningTok = chunk.UsageMetadata.ThoughtsTokenCount
			// Gemini's candidatesTokenCount excludes thoughtsTokenCount, while
			// billing charges thinking tokens at the output rate. Combining
			// them matches OpenAI/OpenRouter completion_tokens semantics.
			usage.OutputTok = chunk.UsageMetadata.CandidatesTokenCount + chunk.UsageMetadata.ThoughtsTokenCount
			usage.CachedTok = chunk.UsageMetadata.CachedContentTokenCount
		}
		if chunk.PromptFeedback != nil && chunk.PromptFeedback.BlockReason != "" {
			blockReason = chunk.PromptFeedback.BlockReason
		}
		if len(chunk.Candidates) == 0 {
			return nil
		}
		cand := chunk.Candidates[0]
		if cand.GroundingMetadata != nil && (len(cand.GroundingMetadata.WebSearchQueries) > 0 || len(cand.GroundingMetadata.GroundingChunks) > 0) {
			lastGrounding = cand.GroundingMetadata
		}
		if cand.URLContextMetadata != nil && len(cand.URLContextMetadata.URLMetadata) > 0 {
			lastURLContext = cand.URLContextMetadata
		}
		if cand.FinishReason != "" {
			finishReason = cand.FinishReason
			finishMessage = cand.FinishMessage
			sawFinish = true
		}
		if cand.Content == nil {
			return nil
		}
		for _, part := range cand.Content.Parts {
			if part.Thought {
				accumulatedBytes += len(part.Text)
				if accumulatedBytes > maxBytes {
					return exceededErr()
				}
				reasoningChars += len(part.Text)
				if reasoningSink != nil && part.Text != "" {
					reasoningSink(part.Text)
				}
				if part.ThoughtSignature != "" {
					textThoughtSig = part.ThoughtSignature
				}
				continue
			}
			if part.FunctionCall != nil {
				accumulatedBytes += len(part.FunctionCall.Name) + len(part.FunctionCall.Args)
				if accumulatedBytes > maxBytes {
					return exceededErr()
				}
				argsJSON := "{}"
				if trimmed := bytes.TrimSpace(part.FunctionCall.Args); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
					argsJSON = string(trimmed)
				}
				id := part.FunctionCall.ID
				synthetic := false
				if id == "" {
					synthetic = true
					id = fmt.Sprintf("%s%d", googleSynthPrefix, googleSynthSeq.Add(1))
				}
				toolCalls = append(toolCalls, ToolCall{
					ID:               id,
					Type:             "function",
					Function:         FunctionCall{Name: part.FunctionCall.Name, Arguments: argsJSON},
					ThoughtSignature: part.ThoughtSignature,
					SyntheticID:      synthetic,
				})
				continue
			}
			if part.Text != "" {
				accumulatedBytes += len(part.Text)
				if accumulatedBytes > maxBytes {
					return exceededErr()
				}
				content.WriteString(part.Text)
				if sink != nil {
					sink(part.Text)
				}
			}
			if part.ThoughtSignature != "" {
				textThoughtSig = part.ThoughtSignature
			}
		}
		return nil
	}

	flushEvent := func() error {
		if len(dataLines) == 0 {
			return nil
		}
		joined := strings.Join(dataLines, "\n")
		dataLines = dataLines[:0]
		return processEvent(joined)
	}

	scanner := bufio.NewScanner(bodyReader)
	scanner.Buffer(make([]byte, 0, 64*1024), maxSSELineSize)
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		bytesRead += len(line) + 1
		if line == "" {
			if err := flushEvent(); err != nil {
				return Message{}, err
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(line[len("data:"):]))
		}
	}
	if err := scanner.Err(); err != nil {
		if ctx.Err() != nil {
			return Message{}, ctx.Err()
		}
		diag.Printf("proxy: google stream error phase=scanner_err model=%s elapsed_ms=%d chunks=%d bytes=%d err=%v\n",
			apiModel, time.Since(requestStart).Milliseconds(), chunks, bytesRead, err)
		return Message{}, wrapStreamErr(fmt.Errorf("Google SSE stream: %w", err))
	}
	if ctx.Err() != nil {
		return Message{}, ctx.Err()
	}
	if err := flushEvent(); err != nil {
		return Message{}, err
	}

	if blockReason != "" && content.Len() == 0 && len(toolCalls) == 0 {
		return Message{}, fmt.Errorf("%w: Google prompt blocked (%s)", ErrBackendFatal, blockReason)
	}
	if !sawFinish {
		diag.Printf("proxy: google stream error phase=no_finish_reason model=%s elapsed_ms=%d chunks=%d bytes=%d\n",
			apiModel, time.Since(requestStart).Milliseconds(), chunks, bytesRead)
		return Message{}, wrapStreamErr(fmt.Errorf("Google SSE stream ended without finishReason — response truncated after ~%d bytes", bytesRead))
	}

	if usageSeen {
		usage.Exact = true
	} else {
		usage = UsageStat{InputTok: ApproxTokens(len(raw)), OutputTok: ApproxTokens(content.Len() + reasoningChars), ServedModel: usage.ServedModel}
	}
	c.setUsageForRequest(usage, false)
	c.SetGoogleGrounding(lastGrounding, lastURLContext)
	c.learnCalibration(usage, len(raw), messages, trimmedRequest)

	switch finishReason {
	case "STOP":
	case "MALFORMED_FUNCTION_CALL", "UNEXPECTED_TOOL_CALL":
		detail := finishReason
		if finishMessage != "" {
			detail += ": " + finishMessage
		}
		return Message{}, fmt.Errorf("%w: Google stream finished with %s", ErrBackendFatal, detail)
	case "SAFETY", "RECITATION", "PROHIBITED_CONTENT", "BLOCKLIST", "SPII":
		return Message{}, fmt.Errorf("%w: Google response blocked (%s)", ErrBackendFatal, finishReason)
	case "MAX_TOKENS":
		if content.Len() == 0 && len(toolCalls) == 0 {
			hint := "increase max_tokens for this endpoint in config.json (endpoints.<name>.max_tokens)"
			if c.TokenLimitHint != "" {
				hint = "increase the token limit for this request (" + c.TokenLimitHint + ")"
			}
			return Message{}, fmt.Errorf("%w: model hit token limit (finishReason=MAX_TOKENS) — %s; /model only changes the model name, not the token budget",
				ErrTokenLimitEmpty, hint)
		}
	default:
		detail := finishReason
		if finishMessage != "" {
			detail += ": " + finishMessage
		}
		return Message{}, fmt.Errorf("%w: Google stream finished with unexpected finishReason %s", ErrBackendFatal, detail)
	}

	msg := Message{
		Role:             "assistant",
		ToolCalls:        toolCalls,
		ThoughtSignature: textThoughtSig,
	}
	if content.Len() > 0 {
		s := content.String()
		msg.Content = &s
	}

	var cutNames []string
	if finishReason == "MAX_TOKENS" {
		kept := msg.ToolCalls[:0]
		for _, tc := range msg.ToolCalls {
			if strings.TrimSpace(tc.Function.Arguments) != "" && argsAreValidObject(tc.Function.Arguments) {
				kept = append(kept, tc)
			} else if tc.Function.Name != "" {
				cutNames = append(cutNames, tc.Function.Name)
			}
		}
		msg.ToolCalls = kept
	}

	for i := range msg.ToolCalls {
		tc := &msg.ToolCalls[i]
		if tc.Function.Name == "" {
			return Message{}, wrapStreamErr(fmt.Errorf("tool call %d arrived without a function name", i))
		}
		if !argsAreValidObject(tc.Function.Arguments) {
			return Message{}, wrapStreamErr(fmt.Errorf("tool call %q has invalid or non-object JSON arguments", tc.Function.Name))
		}
	}

	if finishReason == "MAX_TOKENS" {
		if len(cutNames) > 0 {
			return msg, &TokenLimitPartialError{CutToolCalls: cutNames}
		}
		return msg, ErrTokenLimitPartial
	}
	return msg, nil
}
