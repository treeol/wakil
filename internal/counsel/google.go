package counsel

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/proxy"
)

// callGoogle sends a Mashūra consultation directly to Google AI Studio's native
// Gemini API (:streamGenerateContent?alt=sse) through proxy.Client.
func callGoogle(ctx context.Context, model, apiKey, question, briefing, appendix string, ccfg PanelCallConfig) (string, OracleUsage, error) {
	userContent := buildUserMessage(briefing+appendix, question)

	baseURL := strings.TrimRight(ccfg.GoogleBaseURL, "/")
	if baseURL == "" {
		if ccfg.Transport != nil && ccfg.Transport.Kind == proxy.KindGoogle && ccfg.Transport.BaseURL != "" {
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
	client.OutputTokenLimit = 0
	client.Temperature = nil
	client.TopP = nil
	client.ToolChoice = nil
	client.Reasoning = nil
	if ccfg.Reasoning != nil && !ccfg.Reasoning.IsZero() {
		client.Reasoning = &proxy.ReasoningConfig{
			Effort:    ccfg.Reasoning.Effort,
			MaxTokens: ccfg.Reasoning.MaxTokens,
		}
	}
	client.StreamIdleTimeout = counselStreamIdleTimeout
	if ccfg.MaxTokens > 0 {
		mt := ccfg.MaxTokens
		client.MaxTokens = &mt
	}
	for _, st := range ccfg.ServerTools {
		if strings.HasPrefix(st, "google:") {
			client.GoogleTools = append(client.GoogleTools, st)
		}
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

	var cap *panelCapture
	if strings.TrimSpace(os.Getenv(panelDebugEnvVar)) != "" {
		if greq, berr := proxy.BuildGoogleRequest(proxy.GoogleModelID(model), msgs, nil, nil, nil, client.MaxTokens, nil, client.Reasoning); berr == nil {
			proxy.ApplyGoogleBuiltInTools(&greq, client.GoogleTools, nil)
			if rawReq, merr := json.Marshal(greq); merr == nil {
				cap = newPanelCapture("google-"+proxy.GoogleModelID(model), rawReq)
			}
		}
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
		status := 0
		var hsErr *proxy.HTTPStatusError
		if errors.As(err, &hsErr) {
			status = hsErr.StatusCode
		}
		cap.write(status, usage.ServedModel, err)
		if errors.Is(err, proxy.ErrTokenLimitPartial) || errors.Is(err, proxy.ErrTokenLimitEmpty) {
			usage.FinishReason = "length"
			return "", usage, &IncompleteReplyError{Length: true, Msg: "google: response truncated at max_tokens; raise max_tokens to avoid truncation"}
		}
		var pref *proxy.PolicyRefusedError
		if errors.As(err, &pref) {
			return "", OracleUsage{}, pref.Err
		}
		if errors.As(err, &hsErr) {
			return "", OracleUsage{}, &ProviderHTTPError{
				Label:  "google",
				Status: hsErr.StatusCode,
				Msg:    proxy.ParseGoogleErrorBody([]byte(hsErr.Body)),
			}
		}
		return "", usage, err
	}
	cap.write(http.StatusOK, usage.ServedModel, nil)

	text := ""
	if msg.Content != nil {
		text = strings.TrimSpace(*msg.Content)
	}
	usage.FinishReason = "stop"
	if text == "" {
		return "", usage, &IncompleteReplyError{Msg: "google: empty response content"}
	}
	if gm, um := client.LastGoogleGrounding(); gm != nil || um != nil {
		var sb strings.Builder
		sb.WriteString(text)
		if gm != nil {
			usage.WebSearchRequests = int64(len(gm.WebSearchQueries))
			var srcs []string
			for _, ch := range gm.GroundingChunks {
				if ch.Web != nil && ch.Web.URI != "" {
					srcs = append(srcs, "- "+ch.Web.Title+" ("+ch.Web.URI+")")
				} else if ch.Maps != nil && ch.Maps.URI != "" {
					srcs = append(srcs, "- "+ch.Maps.Title+" ("+ch.Maps.URI+")")
				}
			}
			if len(srcs) > 0 {
				sb.WriteString("\n\nSources:\n")
				sb.WriteString(strings.Join(srcs, "\n"))
			}
		}
		if um != nil && len(um.URLMetadata) > 0 {
			var urls []string
			for _, u := range um.URLMetadata {
				if u.RetrievedURL != "" {
					urls = append(urls, "- "+u.RetrievedURL+" ("+u.URLRetrievalStatus+")")
				}
			}
			if len(urls) > 0 {
				sb.WriteString("\n\nRetrieved URLs:\n")
				sb.WriteString(strings.Join(urls, "\n"))
			}
		}
		text = sb.String()
	}
	return text, usage, nil
}
