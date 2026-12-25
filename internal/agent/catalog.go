package agent

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/treeol/wakil/internal/config"
)

// catalogFetchTimeout bounds the model-list fetch for one endpoint.
const catalogFetchTimeout = 5 * time.Second

// catalogBodyLimit caps a model-list response body at 4 MiB.
const catalogBodyLimit = 4 << 20

// canonical provider aliases seeded into the catalog.
const (
	catalogAliasOpenRouter = "or"
	catalogAliasGoogle     = "google"
	catalogAliasOpenAI     = "openai"
)

// ModelCatalog is a thread-safe registry of candidate completion models
// across every configured endpoint. It is seeded synchronously from the
// config (zero latency, no network) and optionally enriched by an
// asynchronous refresh that fetches each endpoint's model list.
//
// The zero value is ready to use; NewModelCatalog is provided for callers
// that prefer an explicit constructor.
type ModelCatalog struct {
	mu sync.RWMutex

	// endpoints records the configured endpoint names (from the last seed).
	endpoints map[string]bool
	// configModels records each endpoint's configured model, if any.
	configModels map[string]string
	// fetchedModels records models learned from AsyncRefresh, per endpoint.
	fetchedModels map[string]map[string]bool
	// aliasToEndpoint maps a canonical provider alias ("or", "google",
	// "openai") to the first (sorted) endpoint name that provides it.
	aliasToEndpoint map[string]string
	// activeEndpoint is the endpoint considered active at seed time. It is
	// the fallback bare-model source when CandidateModels is called with an
	// empty or unknown active endpoint.
	activeEndpoint string
	hasActive      bool
}

// NewModelCatalog returns an empty, ready-to-use ModelCatalog.
func NewModelCatalog() *ModelCatalog {
	return &ModelCatalog{
		endpoints:       make(map[string]bool),
		configModels:    make(map[string]string),
		fetchedModels:   make(map[string]map[string]bool),
		aliasToEndpoint: make(map[string]string),
	}
}

// ensureInitLocked lazily initializes the maps so the zero value is usable.
// The caller must hold c.mu for writing.
func (c *ModelCatalog) ensureInitLocked() {
	if c.endpoints == nil {
		c.endpoints = make(map[string]bool)
	}
	if c.configModels == nil {
		c.configModels = make(map[string]string)
	}
	if c.fetchedModels == nil {
		c.fetchedModels = make(map[string]map[string]bool)
	}
	if c.aliasToEndpoint == nil {
		c.aliasToEndpoint = make(map[string]string)
	}
}

// catalogEndpoints resolves the effective endpoint set from cfg. When cfg
// carries an explicit endpoints block it is used as-is. Otherwise a single
// endpoint is synthesized from the legacy/active fields so hand-built and
// pre-endpoints configs still seed sensibly.
func catalogEndpoints(cfg config.Config) map[string]config.EndpointConfig {
	if len(cfg.Endpoints) > 0 {
		return cfg.Endpoints
	}
	active := cfg.ActiveEndpoint()
	if active.BaseURL == "" && active.Model == "" && cfg.BaseURL == "" && cfg.Model == "" {
		return nil
	}
	name := cfg.EndpointName
	if name == "" {
		name = cfg.DefaultEndpoint
	}
	if name == "" {
		name = "ilm-proxy"
	}
	return map[string]config.EndpointConfig{name: active}
}

// catalogActiveName determines which endpoint in eps is active.
func catalogActiveName(cfg config.Config, eps map[string]config.EndpointConfig) (string, bool) {
	if cfg.EndpointName != "" {
		if _, ok := eps[cfg.EndpointName]; ok {
			return cfg.EndpointName, true
		}
		if len(eps) == 0 {
			return cfg.EndpointName, true
		}
	}
	if cfg.DefaultEndpoint != "" {
		if _, ok := eps[cfg.DefaultEndpoint]; ok {
			return cfg.DefaultEndpoint, true
		}
	}
	if len(eps) == 1 {
		for name := range eps {
			return name, true
		}
	}
	// Fall back to an endpoint whose configured model matches the resolved
	// active model, then to the first endpoint name in sorted order.
	activeModel := cfg.ActiveEndpoint().Model
	names := catalogSortedNames(eps)
	if activeModel != "" {
		for _, name := range names {
			if eps[name].Model == activeModel {
				return name, true
			}
		}
	}
	if cfg.EndpointName != "" {
		return cfg.EndpointName, true
	}
	if cfg.DefaultEndpoint != "" {
		return cfg.DefaultEndpoint, true
	}
	if len(names) > 0 {
		// No unambiguous active endpoint: report none so bare-model
		// fallback does not arbitrarily pick one. CandidateModels still
		// resolves bare models from its own activeEndpoint argument.
		return "", false
	}
	return "", false
}

func catalogSortedNames(eps map[string]config.EndpointConfig) []string {
	names := make([]string, 0, len(eps))
	for name := range eps {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// catalogAliasEndpoint returns the first endpoint (in sorted order) that
// provides the canonical alias, or "" when none does. It follows the same
// classification as config.ResolveProviderAliasEndpoint, additionally
// accepting endpoint names that literally are the provider for hand-built
// configs where kind/base_url markers are absent.
func catalogAliasEndpoint(cfg config.Config, eps map[string]config.EndpointConfig, alias string) string {
	if alias == catalogAliasOpenAI {
		// Prefer the api.openai.com endpoint or an endpoint named "openai".
		// Fall back to a kind=openai endpoint ONLY if its host is api.openai.com or name is "openai"
		// so local/arbitrary kind=openai servers (like local Ollama/vLLM) are not erroneously aliased as "openai:".
		names := catalogSortedNames(eps)
		for _, name := range names {
			ep := eps[name]
			if strings.Contains(strings.ToLower(ep.BaseURL), "api.openai.com") || strings.EqualFold(name, "openai") {
				return name
			}
		}
		return ""
	}
	if epName := config.ResolveProviderAliasEndpoint(cfg, alias); epName != "" {
		if _, ok := eps[epName]; ok {
			return epName
		}
	}
	names := catalogSortedNames(eps)
	for _, name := range names {
		ep := eps[name]
		lowerName := strings.ToLower(name)
		lowerURL := strings.ToLower(ep.BaseURL)
		switch alias {
		case catalogAliasOpenRouter:
			if config.IsOpenRouterHost(ep.BaseURL) || lowerName == "openrouter" || lowerName == catalogAliasOpenRouter {
				return name
			}
		case catalogAliasGoogle:
			if ep.Kind == config.EndpointKindGoogle || lowerName == "google" || lowerName == "gemini" ||
				strings.Contains(lowerURL, "generativelanguage.googleapis.com") {
				return name
			}
		case catalogAliasOpenAI:
			if ep.Kind == config.EndpointKindOpenAI || lowerName == "openai" ||
				strings.Contains(lowerURL, "api.openai.com") {
				return name
			}
		}
	}
	return ""
}

// SeedFromConfig synchronously seeds the catalog from cfg with no network
// I/O. For each endpoint it records `<ep>:<model>` (when a model is set) and
// the `<ep>:` prefix; for provider endpoints it also records the canonical
// alias prefix (`or:`, `google:`, `openai:`) and `<alias>:<model>`. The
// active endpoint's model is available bare via CandidateModels.
//
// Seeding replaces the config-derived state; models previously fetched via
// AsyncRefresh for endpoints that remain configured are kept.
func (c *ModelCatalog) SeedFromConfig(cfg config.Config) {
	if c == nil {
		return
	}
	eps := catalogEndpoints(cfg)
	activeName, hasActive := catalogActiveName(cfg, eps)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitLocked()

	c.endpoints = make(map[string]bool, len(eps))
	c.configModels = make(map[string]string, len(eps))
	for name, ep := range eps {
		c.endpoints[name] = true
		if ep.Model != "" {
			c.configModels[name] = ep.Model
		}
	}
	// Drop fetched models for endpoints that are no longer configured.
	for name := range c.fetchedModels {
		if !c.endpoints[name] {
			delete(c.fetchedModels, name)
		}
	}
	c.aliasToEndpoint = make(map[string]string)
	for _, alias := range []string{catalogAliasOpenRouter, catalogAliasGoogle, catalogAliasOpenAI} {
		if epName := catalogAliasEndpoint(cfg, eps, alias); epName != "" {
			c.aliasToEndpoint[alias] = epName
		}
	}
	c.activeEndpoint = activeName
	c.hasActive = hasActive
}

// modelsForLocked returns the union of configured and fetched models for an
// endpoint. The caller must hold c.mu (read or write).
func (c *ModelCatalog) modelsForLocked(ep string) map[string]bool {
	out := make(map[string]bool)
	if m := c.configModels[ep]; m != "" {
		out[m] = true
	}
	for m := range c.fetchedModels[ep] {
		out[m] = true
	}
	return out
}

// resolveEndpointLocked maps an activeEndpoint argument (which may be an
// endpoint name, a canonical alias, or empty) to a configured endpoint name.
// The caller must hold c.mu.
func (c *ModelCatalog) resolveEndpointLocked(activeEndpoint string) (string, bool) {
	if activeEndpoint != "" {
		if c.endpoints[activeEndpoint] {
			return activeEndpoint, true
		}
		if _, ok := c.fetchedModels[activeEndpoint]; ok {
			return activeEndpoint, true
		}
		if ep, ok := c.aliasToEndpoint[activeEndpoint]; ok {
			return ep, true
		}
		// An alias spelling known to the config layer ("openrouter",
		// "gemini") resolves through its canonical alias.
		switch strings.ToLower(activeEndpoint) {
		case "openrouter":
			if ep, ok := c.aliasToEndpoint[catalogAliasOpenRouter]; ok {
				return ep, true
			}
		case "gemini":
			if ep, ok := c.aliasToEndpoint[catalogAliasGoogle]; ok {
				return ep, true
			}
		}
		return "", false
	}
	if c.hasActive {
		return c.activeEndpoint, true
	}
	return "", false
}

// CandidateModels returns the sorted, deduplicated completion candidates for
// the given typed prefix.
//
//   - When prefix contains a colon (an alias prefix such as "or:" or an
//     endpoint prefix such as "<ep>:"), only candidates starting with that
//     prefix are returned.
//   - When prefix has no colon, the candidates starting with prefix are
//     drawn from: bare models of the active endpoint, the role keywords
//     "reader" and "writer", configured endpoint prefixes ("<ep>:"),
//     configured alias prefixes ("or:", "google:", "openai:"), and the
//     qualified "<ep>:<model>" / "<alias>:<model>" entries.
func (c *ModelCatalog) CandidateModels(activeEndpoint string, prefix string) []string {
	if c == nil {
		return []string{}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()

	pool := make(map[string]bool)

	// Bare models from the active endpoint (allowed when prefix has no colon or matches the bare model).
	if ep, ok := c.resolveEndpointLocked(activeEndpoint); ok {
		for m := range c.modelsForLocked(ep) {
			pool[m] = true
		}
	} else if activeEndpoint == "" && c.hasActive {
		for m := range c.modelsForLocked(c.activeEndpoint) {
			pool[m] = true
		}
	}

	// Build reverse mapping of endpoint -> canonical alias ("or", "google", "openai")
	epToAlias := make(map[string]string, len(c.aliasToEndpoint))
	// Sort canonical aliases so the endpoint-to-alias mapping is deterministic.
	for _, alias := range []string{catalogAliasOpenRouter, catalogAliasGoogle, catalogAliasOpenAI} {
		if ep, ok := c.aliasToEndpoint[alias]; ok {
			if _, exists := epToAlias[ep]; !exists {
				epToAlias[ep] = alias
			}
		}
	}

	// Qualified endpoint entries.
	// When an endpoint has a canonical alias (e.g. "or"), emit only the canonical
	// <alias>:<model> entries unless the user explicitly typed the raw endpoint prefix.
	for name := range c.endpoints {
		alias, hasAlias := epToAlias[name]
		userTypedRaw := prefix != "" && strings.HasPrefix(prefix, name+":")
		if !hasAlias || userTypedRaw {
			for m := range c.modelsForLocked(name) {
				pool[name+":"+m] = true
			}
		} else if hasAlias {
			for m := range c.modelsForLocked(name) {
				pool[alias+":"+m] = true
			}
		}
	}
	// Fetched-only endpoints (AsyncRefresh before any seed).
	for name := range c.fetchedModels {
		if c.endpoints[name] {
			continue
		}
		alias, hasAlias := epToAlias[name]
		userTypedRaw := prefix != "" && strings.HasPrefix(prefix, name+":")
		if !hasAlias || userTypedRaw {
			for m := range c.modelsForLocked(name) {
				pool[name+":"+m] = true
			}
		} else if hasAlias {
			for m := range c.modelsForLocked(name) {
				pool[alias+":"+m] = true
			}
		}
	}

	// Qualified alias entries.
	for alias, ep := range c.aliasToEndpoint {
		for m := range c.modelsForLocked(ep) {
			pool[alias+":"+m] = true
		}
	}

	// Role keywords offered by the /model completion.
	pool["reader"] = true
	pool["writer"] = true

	out := make([]string, 0, len(pool))
	for cand := range pool {
		if prefix != "" && !strings.HasPrefix(cand, prefix) {
			continue
		}
		out = append(out, cand)
	}
	sort.Strings(out)
	return out
}

// AsyncRefresh fetches the model list for every endpoint in cfg that has a
// usable route and, where the route requires one, valid credentials. It
// runs in its own goroutine and returns immediately; fetched models are
// merged into the catalog and onUpdate (when non-nil) is called once after
// a merge that added at least one new model.
//
// Each endpoint fetch is bounded by a 5s timeout derived from ctx, and a
// cancelled ctx aborts in-flight requests and prevents further fetches.
func (c *ModelCatalog) AsyncRefresh(ctx context.Context, cfg config.Config, httpc *http.Client, onUpdate func()) {
	if c == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if httpc == nil {
		httpc = http.DefaultClient
	}
	go c.asyncRefresh(ctx, cfg, httpc, onUpdate)
}

func (c *ModelCatalog) asyncRefresh(ctx context.Context, cfg config.Config, httpc *http.Client, onUpdate func()) {
	eps := catalogEndpoints(cfg)
	if len(eps) == 0 {
		return
	}
	// Register the endpoint set synchronously-derived state (without
	// discarding previously fetched models) so qualified candidates for
	// fetched models resolve even if seeding has not happened yet.
	c.seedFromConfigForRefresh(cfg)

	activeName, _ := catalogActiveName(cfg, eps)
	added := 0
	for _, name := range catalogSortedNames(eps) {
		if ctx.Err() != nil {
			return
		}
		ep := eps[name]
		auth, ok := catalogEndpointAuth(cfg, name, ep, name == activeName)
		if !ok {
			continue
		}
		ectx, cancel := context.WithTimeout(ctx, catalogFetchTimeout)
		models := fetchCatalogEndpointModels(ectx, httpc, ep, auth)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if len(models) == 0 {
			continue
		}
		added += c.mergeFetched(name, models)
	}
	if added > 0 && onUpdate != nil {
		onUpdate()
	}
}

// seedFromConfigForRefresh merges cfg's endpoint/alias registration into the
// catalog without dropping fetched models.
func (c *ModelCatalog) seedFromConfigForRefresh(cfg config.Config) {
	eps := catalogEndpoints(cfg)
	activeName, hasActive := catalogActiveName(cfg, eps)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitLocked()
	for name, ep := range eps {
		c.endpoints[name] = true
		if ep.Model != "" {
			c.configModels[name] = ep.Model
		}
	}
	for _, alias := range []string{catalogAliasOpenRouter, catalogAliasGoogle, catalogAliasOpenAI} {
		if _, exists := c.aliasToEndpoint[alias]; exists {
			continue
		}
		if epName := catalogAliasEndpoint(cfg, eps, alias); epName != "" {
			c.aliasToEndpoint[alias] = epName
		}
	}
	if hasActive && !c.hasActive {
		c.activeEndpoint = activeName
		c.hasActive = true
	}
}

// mergeFetched records fetched models for an endpoint and returns how many
// were newly added.
func (c *ModelCatalog) mergeFetched(endpoint string, models []string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitLocked()
	set := c.fetchedModels[endpoint]
	if set == nil {
		set = make(map[string]bool)
		c.fetchedModels[endpoint] = set
	}
	added := 0
	for _, m := range models {
		m = strings.TrimSpace(m)
		if m == "" || set[m] {
			continue
		}
		set[m] = true
		added++
	}
	return added
}

// catalogEndpointAuth resolves the Authorization value for an endpoint
// fetch. The second result reports whether a fetch should be attempted: it
// is false only when the endpoint is a remote (non-loopback https) route
// that requires credentials and none resolve. Local endpoints (including
// loopback test servers) are fetched without credentials, mirroring local
// OpenAI-compatible servers that serve /v1/models unauthenticated.
func catalogEndpointAuth(cfg config.Config, epName string, ep config.EndpointConfig, isActive bool) (string, bool) {
	auth := config.EndpointCredentialHeader(ep)
	if auth == "" {
		if isActive {
			auth = cfg.AuthHeaderFor(ep)
		} else {
			// Inactive endpoint: fallback to provider-specific ambient credentials
			// so background catalog refresh populates autocomplete for all configured providers.
			switch {
			case googleCatalogEndpoint(ep):
				// If ep has no own credential, check ambient GEMINI_API_KEY / GOOGLE_API_KEY
				envName := cfg.EffectiveGoogleAPIKeyEnv()
				if envName != "" {
					if v := strings.TrimSpace(os.Getenv(envName)); v != "" {
						auth = "Bearer " + v
					} else if envName == "GEMINI_API_KEY" {
						if v := strings.TrimSpace(os.Getenv("GOOGLE_API_KEY")); v != "" {
							auth = "Bearer " + v
						}
					}
				}
				if auth == "" {
					auth = cfg.AuthHeaderFor(ep)
				}
			case config.IsOpenRouterHost(ep.BaseURL):
				envName := cfg.OpenRouterAPIKeyEnv
				if envName == "" {
					envName = "OPENROUTER_API_KEY"
				}
				if v := strings.TrimSpace(os.Getenv(envName)); v != "" {
					auth = "Bearer " + v
				} else {
					auth = cfg.AuthHeaderFor(ep)
				}
			case strings.Contains(strings.ToLower(ep.BaseURL), "api.openai.com") || strings.EqualFold(epName, "openai"):
				if v := strings.TrimSpace(os.Getenv("OPENAI_API_KEY")); v != "" {
					auth = "Bearer " + v
				} else {
					auth = cfg.AuthHeaderFor(ep)
				}
			default:
				// For inactive endpoints without ambient provider match, resolve only if endpoint has its own APIKeyEnv
				if ep.APIKeyEnv != "" {
					if v := strings.TrimSpace(os.Getenv(ep.APIKeyEnv)); v != "" {
						auth = "Bearer " + v
					}
				}
			}
		}
	}
	if auth == "" && catalogRequiresAuth(ep.BaseURL) {
		return "", false
	}
	return auth, true
}

// catalogRequiresAuth reports whether baseURL denotes a remote https route
// for which a missing credential should skip the fetch.
func catalogRequiresAuth(baseURL string) bool {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.Scheme != "https" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" || strings.HasSuffix(host, ".local") {
		return false
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return false
	}
	return true
}

// fetchCatalogEndpointModels fetches the model list appropriate to the
// endpoint kind, falling back to the other list shapes when the primary
// route yields nothing. Any failure yields nil (the fetch is best-effort).
func fetchCatalogEndpointModels(ctx context.Context, httpc *http.Client, ep config.EndpointConfig, auth string) []string {
	kind := ep.Kind
	if kind == "" {
		switch {
		case googleCatalogEndpoint(ep):
			kind = config.EndpointKindGoogle
		case strings.EqualFold(ep.BaseURL, ""):
			kind = config.EndpointKindOpenAI
		default:
			kind = config.EndpointKindOpenAI
		}
	}
	base := strings.TrimRight(ep.BaseURL, "/")
	if base == "" {
		return nil
	}
	switch kind {
	case config.EndpointKindGoogle:
		if models := fetchCatalogGoogleModels(ctx, httpc, base, auth); len(models) > 0 {
			return models
		}
		// Fall through to the OpenAI shape for Google-fronted test doubles
		// and proxies that expose /v1/models instead.
		return fetchCatalogOpenAIModels(ctx, httpc, base, auth)
	case config.EndpointKindIlmProxy:
		if models := fetchCatalogIlmModels(ctx, httpc, base, auth); len(models) > 0 {
			return models
		}
		return fetchCatalogOpenAIModels(ctx, httpc, base, auth)
	default:
		if models := fetchCatalogOpenAIModels(ctx, httpc, base, auth); len(models) > 0 {
			return models
		}
		return fetchCatalogIlmModels(ctx, httpc, base, auth)
	}
}

func googleCatalogEndpoint(ep config.EndpointConfig) bool {
	return ep.Kind == config.EndpointKindGoogle ||
		strings.Contains(strings.ToLower(ep.BaseURL), "generativelanguage.googleapis.com")
}

// catalogGet performs one GET and returns the body on a 200 response.
func catalogGet(ctx context.Context, httpc *http.Client, rawURL, auth string, googleKey bool) ([]byte, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, false
	}
	req.Header.Set("Accept", "application/json")
	if googleKey {
		trimmed := strings.TrimSpace(auth)
		rawKey := strings.TrimSpace(strings.TrimPrefix(trimmed, "Bearer "))
		if strings.HasPrefix(trimmed, "Bearer ") && !strings.HasPrefix(rawKey, "AIza") && strings.HasPrefix(rawKey, "ya29.") {
			req.Header.Set("Authorization", trimmed)
		} else if key := catalogGoogleKey(auth); key != "" {
			req.Header.Set("x-goog-api-key", key)
		}
	} else if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := httpc.Do(req)
	if err != nil {
		return nil, false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, catalogBodyLimit))
	if err != nil {
		return nil, false
	}
	return body, true
}

func catalogGoogleKey(auth string) string {
	key := strings.TrimSpace(auth)
	key = strings.TrimPrefix(key, "Bearer ")
	key = strings.TrimSpace(key)
	if strings.Contains(key, " ") || strings.Contains(key, ":") {
		return ""
	}
	return key
}

type catalogOpenAIModelList struct {
	Data []struct {
		ID string `json:"id"`
	} `json:"data"`
}

func fetchCatalogOpenAIModels(ctx context.Context, httpc *http.Client, base, auth string) []string {
	cleanBase := strings.TrimRight(base, "/")
	modelsURL := cleanBase + "/v1/models"
	if strings.HasSuffix(cleanBase, "/v1") {
		modelsURL = cleanBase + "/models"
	}
	body, ok := catalogGet(ctx, httpc, modelsURL, auth, false)
	if !ok {
		return nil
	}
	var parsed catalogOpenAIModelList
	if json.Unmarshal(body, &parsed) != nil {
		return nil
	}
	out := make([]string, 0, len(parsed.Data))
	for _, m := range parsed.Data {
		if id := strings.TrimSpace(m.ID); id != "" {
			out = append(out, id)
		}
	}
	return out
}

type catalogIlmModelList struct {
	Models []struct {
		Name string `json:"name"`
	} `json:"models"`
}

func fetchCatalogIlmModels(ctx context.Context, httpc *http.Client, base, auth string) []string {
	body, ok := catalogGet(ctx, httpc, base+"/v1/ilm/models", auth, false)
	if !ok {
		return nil
	}
	var parsed catalogIlmModelList
	if json.Unmarshal(body, &parsed) != nil {
		return nil
	}
	out := make([]string, 0, len(parsed.Models))
	for _, m := range parsed.Models {
		if name := strings.TrimSpace(m.Name); name != "" {
			out = append(out, name)
		}
	}
	return out
}

type catalogGoogleModelList struct {
	Models []struct {
		Name                       string   `json:"name"`
		SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
	} `json:"models"`
	NextPageToken string `json:"nextPageToken"`
}

func fetchCatalogGoogleModels(ctx context.Context, httpc *http.Client, base, auth string) []string {
	cleanBase := strings.TrimRight(base, "/")
	cleanBase = strings.TrimSuffix(cleanBase, "/v1beta")
	cleanBase = strings.TrimSuffix(cleanBase, "/v1")
	cleanBase = strings.TrimRight(cleanBase, "/")

	var out []string
	pageToken := ""
	for page := 0; page < 5; page++ {
		if ctx.Err() != nil {
			return nil
		}
		u := cleanBase + "/v1beta/models?pageSize=1000"
		if pageToken != "" {
			u += "&pageToken=" + url.QueryEscape(pageToken)
		}
		body, ok := catalogGet(ctx, httpc, u, auth, true)
		if !ok {
			return nil
		}
		var parsed catalogGoogleModelList
		if json.Unmarshal(body, &parsed) != nil {
			return nil
		}
		for _, m := range parsed.Models {
			if !catalogGoogleSupportsGenerate(m.SupportedGenerationMethods) {
				continue
			}
			id := strings.TrimSpace(m.Name)
			id = strings.TrimPrefix(id, "models/")
			if id != "" {
				out = append(out, id)
			}
		}
		if parsed.NextPageToken == "" {
			break
		}
		pageToken = parsed.NextPageToken
	}
	return out
}

func catalogGoogleSupportsGenerate(methods []string) bool {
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
