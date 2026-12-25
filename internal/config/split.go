package config

import (
	"sort"
	"strings"
)

// SplitEndpointModel splits "<endpoint>:<model>" only when the prefix
// before the first colon is a configured endpoint name or a known provider
// alias; otherwise the whole string is the model (model ids may contain
// colons, e.g. qwen2.5-coder:32b).
func SplitEndpointModel(cfg Config, s string) (string, string) {
	i := strings.Index(s, ":")
	if i <= 0 {
		return "", s
	}
	prefix, rest := s[:i], s[i+1:]
	if _, ok := cfg.Endpoints[prefix]; ok {
		return prefix, rest
	}
	if ep := ResolveProviderAliasEndpoint(cfg, prefix); ep != "" {
		return ep, rest
	}
	return "", s
}

// ResolveProviderAliasEndpoint maps provider aliases ("or", "openrouter", "google", "gemini", "openai")
// to the first deterministically matching endpoint name in cfg.Endpoints.
// For "openai", it uses a two-pass scan so that an actual OpenAI endpoint (api.openai.com or named "openai")
// is preferred over an arbitrary kind=openai endpoint (e.g. OpenRouter or local servers).
func ResolveProviderAliasEndpoint(cfg Config, alias string) string {
	names := make([]string, 0, len(cfg.Endpoints))
	for n := range cfg.Endpoints {
		names = append(names, n)
	}
	sort.Strings(names)
	a := strings.ToLower(alias)

	if a == "openai" {
		// Pass 1: exact host or name match
		for _, n := range names {
			ep := cfg.Endpoints[n]
			if strings.Contains(strings.ToLower(ep.BaseURL), "api.openai.com") || strings.EqualFold(n, "openai") {
				return n
			}
		}
		// Pass 2: any kind=openai endpoint
		for _, n := range names {
			if cfg.Endpoints[n].Kind == EndpointKindOpenAI {
				return n
			}
		}
		return ""
	}

	for _, n := range names {
		ep := cfg.Endpoints[n]
		if (a == "or" || a == "openrouter") && (IsOpenRouterHost(ep.BaseURL) || strings.EqualFold(n, "openrouter")) {
			return n
		}
		if (a == "google" || a == "gemini") && (ep.Kind == EndpointKindGoogle || strings.Contains(strings.ToLower(ep.BaseURL), "generativelanguage.googleapis.com")) {
			return n
		}
	}
	return ""
}
