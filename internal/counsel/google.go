package counsel

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/proxy"
)

func isOpenRouterURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == "openrouter.ai" || strings.HasSuffix(h, ".openrouter.ai")
}

// callGoogle sends a Mashūra consultation directly to Google AI Studio's native
// Gemini API (:streamGenerateContent?alt=sse) through proxy.Client.
func callGoogle(ctx context.Context, model, apiKey, question, briefing, appendix string, ccfg PanelCallConfig) (string, OracleUsage, error) {
	userContent := buildUserMessage(briefing+appendix, question)

	baseURL := strings.TrimRight(ccfg.GoogleBaseURL, "/")
	if baseURL == "" {
		if ccfg.Transport != nil && ccfg.Transport.BaseURL != "" && !isOpenRouterURL(ccfg.Transport.BaseURL) {
			baseURL = strings.TrimRight(ccfg.Transport.BaseURL, "/")
		} else {
			baseURL = config.DefaultGoogleBaseURL
		}
	}

	var client *proxy.Client
	if ccfg.Transport != nil {
		client = ccfg.Transport.CloneForBaseURL(baseURL)
	} else {
		client = &proxy.Client{BaseURL: baseURL}
	}
	client.Kind = proxy.KindGoogle
	client.Model = model
	client.ConfiguredModel = model
	client.AuthHeader = apiKey
	client.Reasoning = nil
	if ccfg.Reasoning != nil && !ccfg.Reasoning.IsZero() {
		client.Reasoning = &proxy.ReasoningConfig{Effort: ccfg.Reasoning.Effort, MaxTokens: ccfg.Reasoning.MaxTokens}
	}
	client.StreamIdleTimeout = counselStreamIdleTimeout
	if ccfg.MaxTokens > 0 {
		mt := ccfg.MaxTokens
		client.MaxTokens = &mt
	}

	timeout := time.Duration(ccfg.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = counselStreamTotalCap
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	sysText := oracleSystemPrompt
	usrText := userContent
	msgs := []proxy.Message{
		{Role: "system", Content: &sysText},
		{Role: "user", Content: &usrText},
	}

	msg, err := client.Stream(callCtx, msgs, nil, nil, nil)
	u := client.LastUsage()
	usage := OracleUsage{
		InputTokens:      u.InputTok,
		OutputTokens:     u.OutputTok,
		ReasoningTokens:  u.ReasoningTok,
		CachedTokens:     u.CachedTok,
		CacheWriteTokens: u.CacheWriteTok,
		ProviderCostUSD:  u.ProviderCostUSD,
		HasProviderCost:  u.HasProviderCost,
		ServedModel:      u.ServedModel,
	}
	if err != nil {
		if errors.Is(err, proxy.ErrTokenLimitPartial) {
			usage.FinishReason = "length"
			return "", usage, &IncompleteReplyError{Length: true, Msg: "google: response truncated at max_tokens; raise max_tokens to avoid truncation"}
		}
		var pref *proxy.PolicyRefusedError
		if errors.As(err, &pref) {
			return "", OracleUsage{}, pref.Err
		}
		var hsErr *proxy.HTTPStatusError
		if errors.As(err, &hsErr) {
			return "", OracleUsage{}, &ProviderHTTPError{
				Label:  "google",
				Status: hsErr.StatusCode,
				Msg:    proxy.ParseGoogleErrorBody([]byte(hsErr.Body)),
			}
		}
		return "", usage, err
	}

	text := ""
	if msg.Content != nil {
		text = strings.TrimSpace(*msg.Content)
	}
	usage.FinishReason = "stop"
	if text == "" {
		return "", usage, &IncompleteReplyError{Msg: "google: empty response content"}
	}
	return text, usage, nil
}
