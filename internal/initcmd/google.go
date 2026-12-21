package initcmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/orregistry"
	"github.com/treeol/wakil/internal/proxy"
)

type googleModelsResp struct {
	Models []struct {
		Name                       string   `json:"name"`
		InputTokenLimit            int      `json:"inputTokenLimit"`
		SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
	} `json:"models"`
	NextPageToken string `json:"nextPageToken"`
}

func listGoogleModels(ctx context.Context, httpc *http.Client, baseURL, authHeader string) ([]orregistry.Model, error) {
	apiKey, err := proxy.GoogleAPIKey(authHeader)
	if err != nil {
		return nil, err
	}
	if httpc == nil {
		httpc = http.DefaultClient
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	var out []orregistry.Model
	pageToken := ""
	for page := 0; page < 5; page++ {
		req, err := http.NewRequestWithContext(cctx, http.MethodGet, proxy.GoogleModelsURL(baseURL, pageToken), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/json")
		if apiKey != "" {
			req.Header.Set("x-goog-api-key", apiKey)
		}
		resp, err := httpc.Do(req)
		if err != nil {
			return nil, err
		}
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		_ = resp.Body.Close() // read error and status handled below
		if rerr != nil {
			return nil, rerr
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, proxy.ParseGoogleErrorBody(body))
		}
		var parsed googleModelsResp
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, err
		}
		for _, m := range parsed.Models {
			supported := len(m.SupportedGenerationMethods) == 0
			for _, meth := range m.SupportedGenerationMethods {
				if meth == "generateContent" || meth == "streamGenerateContent" {
					supported = true
					break
				}
			}
			if !supported {
				continue
			}
			id := proxy.GoogleModelID(m.Name)
			if id == "" {
				continue
			}
			out = append(out, orregistry.Model{
				ID:            id,
				ContextLength: m.InputTokenLimit,
				Tools:         strings.HasPrefix(id, "gemini-"),
				ToolsKnown:    strings.HasPrefix(id, "gemini-"),
			})
		}
		if parsed.NextPageToken == "" {
			break
		}
		pageToken = parsed.NextPageToken
	}
	return out, nil
}

func testCallForKind(ctx context.Context, client *proxy.Client, kind, baseURL, model, authHeader string) (bool, string) {
	if kind == config.EndpointKindGoogle {
		return testCallGoogle(ctx, client, baseURL, model, authHeader)
	}
	return testCall(ctx, client, baseURL, model, authHeader)
}

func testCallGoogle(ctx context.Context, transport *proxy.Client, baseURL, model, authHeader string) (bool, string) {
	key, err := proxy.GoogleAPIKey(authHeader)
	if err != nil {
		return false, err.Error()
	}
	c := &proxy.Client{
		BaseURL:           strings.TrimRight(baseURL, "/"),
		Kind:              proxy.KindGoogle,
		Model:             model,
		ConfiguredModel:   model,
		AuthHeader:        authHeader,
		HTTP:              transport.HTTP,
		ZDR:               transport.ZDR,
		Region:            transport.Region,
		TrustedLocalHosts: transport.TrustedLocalHosts,
	}
	maxTok := 2048
	c.MaxTokens = &maxTok
	prompt := "Call the ping tool now. Do not answer in text."
	tools := []proxy.Tool{{
		Type: "function",
		Function: proxy.ToolFunction{
			Name:        "ping",
			Description: "Health check. Always call this tool.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{}}`),
		},
	}}
	tctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	msg, err := c.Stream(tctx, []proxy.Message{{Role: "user", Content: &prompt}}, tools, nil, nil)
	if err != nil {
		var pref *proxy.PolicyRefusedError
		if errors.As(err, &pref) {
			return false, "the data policy refused the request: " + pref.Err.Error()
		}
		return false, oneLine(scrub(err.Error(), key), 200)
	}
	if len(msg.ToolCalls) > 0 {
		return true, ""
	}
	return false, "model did not call the tool; tool calling may be unsupported"
}
