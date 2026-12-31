package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strings"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/proxy"
	wtools "github.com/treeol/wakil/internal/tools"
)

// google_tools_role.go implements the lightweight Google native tool roles
// (roles.search, roles.maps, roles.url_context). Each active role is
// advertised to the main model as a single lightweight function tool
// (google_search, google_maps, google_url_context) whose execution performs
// one isolated, single-shot Google request carrying only the matching
// Gemini built-in tool. The isolated client runs with NoMemoryWrite so the
// grounding call never pollutes the session transcript or the memory layer.
//
// The roles are main-agent-only: subagents never receive the schemas (see
// googleToolRoleDefs) and the dispatcher rejects them (see
// handleGoogleToolRole), mirroring the other main-only gated tools. Every
// call is charged to the aux cost category under the google inference
// source, so the spend is visible in the session cost split.

// googleToolRoleDefs returns the OpenAI tool definitions for the active
// Google native tool roles. It returns nil for subagents and when no role
// is active, so the advertised tools array stays byte-identical to the
// pre-role baseline in those cases.
func (a *App) googleToolRoleUsable(rc *config.GoogleToolRoleConfig) bool {
	if !rc.IsActive() {
		return false
	}
	view, ok := a.resolveRoleEndpointView(rc.Endpoint)
	return ok && view.kind == config.EndpointKindGoogle
}

func (a *App) googleToolRoleDefs() []proxy.Tool {
	if a.IsSubagent {
		return nil
	}
	var out []proxy.Tool
	if a.googleToolRoleUsable(a.Cfg.Roles.Search) {
		out = append(out, proxy.Tool{
			Type: "function",
			Function: proxy.ToolFunction{
				Name:        "google_search",
				Description: "Search the web via Google Search grounding. Returns an answer grounded in current web results with cited sources.",
				Parameters: wtools.SchemaObj(map[string]interface{}{
					"query": wtools.StrProp("The search query."),
				}, "query"),
			},
		})
	}
	if a.googleToolRoleUsable(a.Cfg.Roles.Maps) {
		out = append(out, proxy.Tool{
			Type: "function",
			Function: proxy.ToolFunction{
				Name:        "google_maps",
				Description: "Find places, addresses, and local information via Google Maps grounding. Optionally pass a lat/lng to bias results to a location.",
				Parameters: wtools.SchemaObj(map[string]interface{}{
					"query": wtools.StrProp("The place or location query, e.g. 'coffee shops near central station'."),
					"lat":   map[string]interface{}{"type": "number", "description": "Optional latitude in [-90, 90]. Must be passed together with lng."},
					"lng":   map[string]interface{}{"type": "number", "description": "Optional longitude in [-180, 180]. Must be passed together with lat."},
				}, "query"),
			},
		})
	}
	if a.googleToolRoleUsable(a.Cfg.Roles.URLContext) {
		out = append(out, proxy.Tool{
			Type: "function",
			Function: proxy.ToolFunction{
				Name:        "google_url_context",
				Description: "Read and answer questions about specific web URLs via Google URL Context. Asks the model to retrieve the given URLs and cite what they say.",
				Parameters: wtools.SchemaObj(map[string]interface{}{
					"urls":     wtools.ArrProp("The http:// or https:// URLs to read."),
					"question": wtools.StrProp("The question to answer from the contents of the URLs."),
				}, "urls", "question"),
			},
		})
	}
	return out
}

// googleToolRolesHintLines returns one prompt hint line per active Google
// tool role, for the system prompt. It returns nil for subagents and when
// no role is active.
func (a *App) googleToolRolesHintLines() []string {
	if a.IsSubagent {
		return nil
	}
	var lines []string
	if a.googleToolRoleUsable(a.Cfg.Roles.Search) {
		lines = append(lines, fmt.Sprintf("- search (%s): web search grounded via Google Search. Call google_search(query) for up-to-date web information.", a.Cfg.Roles.Search.Model))
	}
	if a.googleToolRoleUsable(a.Cfg.Roles.Maps) {
		lines = append(lines, fmt.Sprintf("- maps (%s): place/location search grounded via Google Maps. Call google_maps(query, lat?, lng?) for local places and directions.", a.Cfg.Roles.Maps.Model))
	}
	if a.googleToolRoleUsable(a.Cfg.Roles.URLContext) {
		lines = append(lines, fmt.Sprintf("- url_context (%s): reads and answers questions about specific web URLs. Call google_url_context(urls, question).", a.Cfg.Roles.URLContext.Model))
	}
	return lines
}

// handleGoogleToolRole dispatches one google_search, google_maps, or
// google_url_context tool call. The result is a plain string: the grounded
// answer with a Sources/Retrieved URLs appendix, or an "ERROR: ..." /
// "... declined by user" refusal.
func (a *App) handleGoogleToolRole(ctx context.Context, tc proxy.ToolCall) string {
	if a.IsSubagent {
		return "ERROR: " + tc.Function.Name + " is not available to subagents"
	}

	var roleName, builtIn string
	var rc *config.GoogleToolRoleConfig
	switch tc.Function.Name {
	case "google_search":
		roleName, builtIn, rc = "search", "google_search", a.Cfg.Roles.Search
	case "google_maps":
		roleName, builtIn, rc = "maps", "google_maps", a.Cfg.Roles.Maps
	case "google_url_context":
		roleName, builtIn, rc = "url_context", "url_context", a.Cfg.Roles.URLContext
	default:
		return "ERROR: unknown Google tool role " + tc.Function.Name
	}
	if !rc.IsActive() {
		return "ERROR: role " + roleName + " is not configured"
	}

	// Parse the arguments for the selected tool.
	var prompt, summaryLabel, urlDetail string
	var loc *proxy.GoogleLatLng
	switch tc.Function.Name {
	case "google_search":
		var args struct {
			Query string `json:"query"`
		}
		if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
			return fmt.Sprintf("ERROR: could not parse arguments: %v", err)
		}
		query := strings.TrimSpace(args.Query)
		if query == "" {
			return "ERROR: query is required"
		}
		prompt = "Search the web for: " + query
		summaryLabel = query
	case "google_maps":
		var args struct {
			Query string   `json:"query"`
			Lat   *float64 `json:"lat"`
			Lng   *float64 `json:"lng"`
		}
		if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
			return fmt.Sprintf("ERROR: could not parse arguments: %v", err)
		}
		query := strings.TrimSpace(args.Query)
		if query == "" {
			return "ERROR: query is required"
		}
		if (args.Lat == nil) != (args.Lng == nil) {
			return "ERROR: lat and lng must be provided together"
		}
		lat, lng := 0.0, 0.0
		hasLoc := false
		if args.Lat != nil {
			lat, lng, hasLoc = *args.Lat, *args.Lng, true
			if math.IsNaN(lat) || math.IsInf(lat, 0) || lat < -90 || lat > 90 {
				return "ERROR: lat must be in [-90, 90]"
			}
			if math.IsNaN(lng) || math.IsInf(lng, 0) || lng < -180 || lng > 180 {
				return "ERROR: lng must be in [-180, 180]"
			}
		} else if rc.DefaultLocation != nil {
			lat, lng, hasLoc = rc.DefaultLocation.Lat, rc.DefaultLocation.Lng, true
		}
		if hasLoc {
			loc = &proxy.GoogleLatLng{Latitude: lat, Longitude: lng}
		}
		prompt = "Find places for: " + query
		if loc != nil {
			prompt += fmt.Sprintf(" (near lat %.6f, lng %.6f)", lat, lng)
		}
		summaryLabel = query
	case "google_url_context":
		var args struct {
			URLs     []string `json:"urls"`
			Question string   `json:"question"`
		}
		if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
			return fmt.Sprintf("ERROR: could not parse arguments: %v", err)
		}
		question := strings.TrimSpace(args.Question)
		if question == "" {
			return "ERROR: question is required"
		}
		if len(args.URLs) == 0 {
			return "ERROR: urls is required"
		}
		if len(args.URLs) > 10 {
			return "ERROR: at most 10 urls may be passed per google_url_context call"
		}
		urls := make([]string, 0, len(args.URLs))
		for _, raw := range args.URLs {
			u := strings.TrimSpace(raw)
			if u == "" {
				return "ERROR: urls must not contain empty entries"
			}
			parsed, err := url.Parse(u)
			if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
				return fmt.Sprintf("ERROR: url %q must be an http:// or https:// URL", u)
			}
			if parsed.User != nil {
				return "ERROR: urls must not contain embedded credentials"
			}
			urls = append(urls, u)
		}
		urlDetail = stripControl("URLs:\n" + strings.Join(urls, "\n") + "\n\nQuestion: " + question)
		prompt = urlDetail
		summaryLabel = Truncate(question, 79)
	}

	// Resolve and validate the endpoint.
	view, ok := a.resolveRoleEndpointView(rc.Endpoint)
	if !ok || view.kind != config.EndpointKindGoogle {
		return "ERROR: roles." + roleName + " requires a kind \"google\" endpoint"
	}

	// Egress consent for the role's endpoint.
	if !a.roleEndpointConsent(roleName, rc.Endpoint, "", view, true) {
		return "ERROR: " + tc.Function.Name + " declined by user"
	}

	// Exfiltration approval for URL context: fail closed if Confirm is unset.
	if tc.Function.Name == "google_url_context" {
		if a.Confirm == nil || !a.Confirm("google_url_context", "Fetch URLs via Google URL Context?", urlDetail, false) {
			return "ERROR: google_url_context declined by user"
		}
	}

	// Taint the session BEFORE the external fetch, so even a partial or
	// errored grounding call marks the session as externally exposed.
	a.addExternalGrounding(proxy.GroundingEntry{Type: "web", Label: tc.Function.Name + ": " + summaryLabel})

	var client *proxy.Client
	if a.Client != nil {
		client = a.Client.CloneForAux()
	}
	if client == nil {
		client = &proxy.Client{}
	}
	client.BaseURL = view.baseURL
	client.Kind = proxy.KindGoogle
	client.Model = rc.Model
	client.ConfiguredModel = rc.Model
	client.AuthHeader = view.authHeader
	client.AuthSource = view.authSource
	client.NoMemoryWrite = true
	client.OutputTokenLimit = 0
	client.Temperature = nil
	client.TopP = nil
	client.ToolChoice = nil
	client.MaxTokens = rc.MaxTokens
	client.Reasoning = roleReasoning(rc.Reasoning)
	client.GoogleTools = []string{builtIn}
	client.GoogleLocation = loc

	callCtx, cancel := context.WithTimeout(ctx, rc.EffectiveTimeout())
	defer cancel()
	msgs := []proxy.Message{{Role: "user", Content: StrPtr(prompt)}}
	msg, err := client.Stream(callCtx, msgs, nil, nil, nil)

	// Record usage even on failure: a failed call may still have published
	// tokens. A nil tracker is a no-op inside RecordCategorized. A user
	// cancellation or an HTTP error status before stream data is refused,
	// not billed (same rule as RecordFailedStreamCost).
	skipCost := err != nil && (errors.Is(err, context.Canceled) || proxy.IsPreStreamStatus(err))
	gm, um := client.LastGoogleGrounding()
	u := client.LastUsage()
	if !skipCost && (u.InputTok != 0 || u.OutputTok != 0 || (gm != nil && len(gm.WebSearchQueries) > 0)) {
		usd, priced := a.externalInferenceCost("google", rc.Model, u)
		if gm != nil && len(gm.WebSearchQueries) > 0 {
			// Grounding queries incur per-query surcharges beyond token pricing;
			// mark unpriced rather than silently under-reporting as token-only USD.
			usd = 0
			priced = false
		}
		conf := proxy.ConfExact
		if !u.Exact {
			conf = proxy.ConfApprox
		}
		a.Costs.RecordCategorized(
			proxy.CostSourceInfPrefix+"google/"+proxy.GoogleModelID(rc.Model),
			proxy.CostCatAux, u.InputTok, u.OutputTok, usd, priced, conf,
			config.TokenDetail{CachedTok: u.CachedTok, CacheWriteTok: u.CacheWriteTok, CacheWriteInPrompt: u.CacheWriteInPrompt})
		// Grounding queries are billed by Google beyond the token price and are
		// never included in externalInferenceCost. When no rate covers them the
		// recorded row stays unpriced (priced=false from externalInferenceCost),
		// so the query count is never silently read as $0; the count is always
		// echoed once in the result below.
	}

	if err != nil {
		return "ERROR: " + tc.Function.Name + ": " + err.Error()
	}

	var b strings.Builder
	b.WriteString(strings.TrimSpace(DerefStr(msg.Content)))

	if gm != nil {
		sources := make([]string, 0, len(gm.GroundingChunks))
		for _, chunk := range gm.GroundingChunks {
			switch {
			case chunk.Web != nil:
				sources = append(sources, fmt.Sprintf("%s — %s", chunk.Web.Title, chunk.Web.URI))
			case chunk.Maps != nil:
				line := fmt.Sprintf("%s — %s", chunk.Maps.Title, chunk.Maps.URI)
				if chunk.Maps.PlaceID != "" {
					line += " (" + chunk.Maps.PlaceID + ")"
				}
				sources = append(sources, line)
			}
		}
		if len(sources) > 0 {
			b.WriteString("\n\nSources:\n")
			b.WriteString(strings.Join(sources, "\n"))
		}
		if len(gm.WebSearchQueries) > 0 {
			fmt.Fprintf(&b, "\n\nSearch queries: %d", len(gm.WebSearchQueries))
		}
	}
	if um != nil && len(um.URLMetadata) > 0 {
		lines := make([]string, 0, len(um.URLMetadata))
		for _, meta := range um.URLMetadata {
			lines = append(lines, fmt.Sprintf("%s (%s)", meta.RetrievedURL, meta.URLRetrievalStatus))
		}
		b.WriteString("\n\nRetrieved URLs:\n")
		b.WriteString(strings.Join(lines, "\n"))
	}
	return b.String()
}
