package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/proxy"
)

// backendListTimeout bounds the model-list fetch. It aliases the shared
// backend/model list timeout in backends.go.
const backendListTimeout = backendsTimeout

type googleModelListJSON struct {
	Models []struct {
		Name                       string   `json:"name"`
		InputTokenLimit            int      `json:"inputTokenLimit"`
		OutputTokenLimit           int      `json:"outputTokenLimit"`
		SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
	} `json:"models"`
	NextPageToken string `json:"nextPageToken"`
}

type googleModelMetaJSON struct {
	Name             string `json:"name"`
	InputTokenLimit  int    `json:"inputTokenLimit"`
	OutputTokenLimit int    `json:"outputTokenLimit"`
}

// fetchGoogleModelList fetches generateContent-capable models via
// GET /v1beta/models?pageSize=1000 (paginated, capped at 5 pages).
func fetchGoogleModelList(ctx context.Context, httpc *http.Client, baseURL, auth string) ([]string, bool) {
	if baseURL == "" {
		return nil, false
	}
	apiKey, err := proxy.GoogleAPIKey(auth)
	if err != nil {
		return nil, false
	}
	if httpc == nil {
		httpc = http.DefaultClient
	}
	cctx, cancel := context.WithTimeout(ctx, backendListTimeout)
	defer cancel()

	var out []string
	pageToken := ""
	for page := 0; page < 5; page++ {
		req, err := http.NewRequestWithContext(cctx, http.MethodGet, proxy.GoogleModelsURL(baseURL, pageToken), nil)
		if err != nil {
			return nil, false
		}
		req.Header.Set("Accept", "application/json")
		if apiKey != "" {
			req.Header.Set("x-goog-api-key", apiKey)
		}
		resp, err := httpc.Do(req)
		if err != nil {
			return nil, false
		}
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		_ = resp.Body.Close() // read error and status handled below
		if rerr != nil || resp.StatusCode != http.StatusOK {
			return nil, false
		}
		var parsed googleModelListJSON
		if json.Unmarshal(body, &parsed) != nil {
			return nil, false
		}
		for _, m := range parsed.Models {
			if !googleSupportsGenerate(m.SupportedGenerationMethods) {
				continue
			}
			if id := proxy.GoogleModelID(m.Name); id != "" {
				out = append(out, id)
			}
		}
		if parsed.NextPageToken == "" {
			break
		}
		pageToken = parsed.NextPageToken
	}
	return out, len(out) > 0
}

func googleSupportsGenerate(methods []string) bool {
	if len(methods) == 0 {
		return true
	}
	for _, m := range methods {
		if m == "generateContent" || m == "streamGenerateContent" {
			return true
		}
	}
	return false
}

// fetchContextLimitGoogle resolves the model's inputTokenLimit via
// GET /v1beta/models/<model> with x-goog-api-key authentication.
func fetchContextLimitGoogle(ctx context.Context, httpc *http.Client, cfg config.Config, ep config.EndpointConfig, model string) (limitsResult, error) {
	m := model
	if m == "" {
		m = ep.Model
	}
	apiModel := proxy.GoogleModelID(m)
	if apiModel == "" {
		return limitsResult{}, fmt.Errorf("google context limit: model is empty")
	}
	apiKey, err := proxy.GoogleAPIKey(cfg.AuthHeader())
	if err != nil {
		return limitsResult{}, err
	}
	if httpc == nil {
		httpc = http.DefaultClient
	}
	cctx, cancel := context.WithTimeout(ctx, limitsTimeout)
	defer cancel()

	u := proxy.GoogleModelInfoURL(ep.BaseURL, apiModel)
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, u, nil)
	if err != nil {
		return limitsResult{}, err
	}
	req.Header.Set("Accept", "application/json")
	if apiKey != "" {
		req.Header.Set("x-goog-api-key", apiKey)
	}
	resp, err := httpc.Do(req)
	if err != nil {
		return limitsResult{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return limitsResult{}, fmt.Errorf("%s: %s", u, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return limitsResult{}, err
	}
	var meta googleModelMetaJSON
	if err := json.Unmarshal(body, &meta); err != nil {
		return limitsResult{}, fmt.Errorf("google model metadata: %w", err)
	}
	if meta.InputTokenLimit <= 0 {
		return limitsResult{}, fmt.Errorf("google model %q returned no inputTokenLimit", apiModel)
	}
	return limitsResult{
		nCtx:             meta.InputTokenLimit,
		outputTokenLimit: meta.OutputTokenLimit,
		contextSource:    "model_meta",
		path:             "google-model-meta",
		model:            apiModel,
	}, nil
}
