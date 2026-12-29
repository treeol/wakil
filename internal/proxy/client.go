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
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/diag"
)

// DefaultMaxStreamBytes is the default aggregate ceiling, in bytes, for a
// single streamed or non-streamed backend response.
const DefaultMaxStreamBytes = 64 << 20

// ErrBackendStream marks a retryable transport failure: connection reset,
// truncated SSE body, timeout, or a 5xx response. Callers match with
// errors.Is to render a tidy ⚠ and to enter the retry loop in unattended runs.
// The underlying cause is preserved as text.
var ErrBackendStream = errors.New("backend stream error")

// ErrBackendFatal marks a non-retryable request error (4xx: bad request, auth
// failure, etc.). Retrying a malformed request fails identically every time.
var ErrBackendFatal = errors.New("backend fatal error")

// ErrTokenLimitPartial marks a finish_reason="length" stream that produced
// usable output (text and/or complete tool calls) before the token budget
// ran out. Stream returns the partial message together with this error:
// the caller keeps the text, drops nothing that is complete, and retries
// once with a continuation prompt. A tool call whose arguments were cut
// never survives. It is deliberately not ErrBackendFatal (the turn is not
// dead) and not ErrBackendStream (resending the identical request hits the
// same budget).
var ErrTokenLimitPartial = errors.New("model hit token limit (finish_reason=length) — partial output kept; continue from where it stopped or raise max_tokens")

// ErrTokenLimitEmpty reports finish_reason=length with NO content produced:
// the entire budget was consumed without an answer. It wraps
// ErrBackendFatal so existing errors.Is(err, ErrBackendFatal) handling
// (resilience, sessionhost, hostturn) is preserved; matchers that need the
// empty case must test ErrTokenLimitEmpty BEFORE ErrBackendFatal.
var ErrTokenLimitEmpty = fmt.Errorf("%w: output limit reached with no content", ErrBackendFatal)

// TokenLimitPartialError carries the names of tool calls dropped by the
// length filter so the caller's recovery can name them. It wraps
// ErrTokenLimitPartial; errors.Is matches both.
type TokenLimitPartialError struct {
	CutToolCalls []string
}

func (e *TokenLimitPartialError) Error() string {
	return ErrTokenLimitPartial.Error() + " (dropped incomplete tool call(s): " + strings.Join(e.CutToolCalls, ", ") + ")"
}

func (e *TokenLimitPartialError) Unwrap() error { return ErrTokenLimitPartial }

// PrivacyPolicyMarker is the ineligibility reason OpenRouter reports (inside a
// 404 body) when the account's privacy settings exclude every provider of a
// model, typically a free one whose provider may train on prompts.
const PrivacyPolicyMarker = "free-model-training-violation"

// PrivacySettingsURL is where the user can allow such providers.
const PrivacySettingsURL = "https://openrouter.ai/settings/privacy"

// PrivacyPolicyMessage is the one-line replacement for the raw 404 JSON.
const PrivacyPolicyMessage = "your OpenRouter privacy settings exclude this model's only provider (it may train on prompts). " +
	"Allow it at " + PrivacySettingsURL + " or pick another model"

// IsPrivacyPolicyError reports whether an HTTP status and body are
// OpenRouter's privacy-settings 404.
func IsPrivacyPolicyError(status int, body string) bool {
	return status == http.StatusNotFound && strings.Contains(body, PrivacyPolicyMarker)
}

// wrapStreamErr tags cause as a retryable backend stream error.
func wrapStreamErr(cause error) error {
	return fmt.Errorf("%w: %w", ErrBackendStream, cause)
}

// RetryAfterError carries a Retry-After duration from a failed request
// without shared mutable client state.
type RetryAfterError struct {
	Duration time.Duration
	Err      error
}

func (e *RetryAfterError) Error() string { return e.Err.Error() }
func (e *RetryAfterError) Unwrap() error { return e.Err }

// RetryAfterFromError extracts a Retry-After duration from err, if any.
func RetryAfterFromError(err error) time.Duration {
	if err == nil {
		return 0
	}
	var raErr *RetryAfterError
	if errors.As(err, &raErr) && raErr.Duration > 0 {
		return raErr.Duration
	}
	var hsErr *HTTPStatusError
	if errors.As(err, &hsErr) && hsErr.RetryAfter > 0 {
		return hsErr.RetryAfter
	}
	return 0
}

// ParseRetryAfter parses a Retry-After header value (whole seconds only);
// anything else returns 0. Negative values are rejected.
func ParseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0
	}
	return time.Duration(n) * time.Second
}

// ErrPreStreamStatus marks an HTTP status error returned before any stream
// data arrived (a non-200 response, including an unretried 404). Such a
// request was refused, not billed: callers matching it with errors.Is must
// record no cost for the attempt. It wraps ErrBackendFatal (4xx) or
// ErrBackendStream (5xx/429/408/529) so the existing retry classification is
// unchanged.
var ErrPreStreamStatus = errors.New("HTTP status before stream data")

// IsPreStreamStatus reports whether err is an HTTP status error returned
// before any stream data arrived.
func IsPreStreamStatus(err error) bool {
	return errors.Is(err, ErrPreStreamStatus)
}

// IsRetryableStatus is the single retry-classification predicate shared by
// the main loop (isFatalStatus below) and the Mashūra panel call
// (counsel.ProviderHTTPError.Retryable): 408 (request timeout), 429 (rate
// limited), 529 (provider overloaded — Anthropic/OpenRouter convention)
// and 5xx are retryable; everything else (3xx, other 4xx) is final.
func IsRetryableStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests, http.StatusRequestTimeout, 529:
		return true
	}
	return code >= 500 && code < 600
}

// isFatalStatus classifies a non-200 status as fatal (never retry). 3xx
// redirects are fatal: the Go HTTP client follows redirects by default, so a
// 3xx reaching this function means either a non-GET redirect, a redirect loop,
// or max-redirects exceeded — retrying the same URL is pointless. 4xx are
// fatal except the transient retryable set (IsRetryableStatus). Everything not
// otherwise covered marks the status final.
func isFatalStatus(code int) bool {
	if IsRetryableStatus(code) {
		return false
	}
	return code >= 300 && code < 500
}

// --- OpenAI-compatible wire types ---

// Message is one entry in the conversation sent to / received from the proxy.
// Content is *string so null round-trips faithfully: llama-server emits
// "content":null on tool-call turns; omitempty would elide it to no field,
// causing a chat-template rendering difference and KV-cache divergence.
type Message struct {
	Role       string     `json:"role"`
	Content    *string    `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Name       string     `json:"name,omitempty"`

	// Images holds images attached to this message (vision input). They are
	// serialized at wire-encoding time as OpenAI-compatible image_url content
	// parts alongside the text content. This field is deliberately NOT
	// serialized directly (no json tag) — marshalWireMessages converts it to
	// the wire shape when building the request body. When nil/empty, the
	// message serializes exactly as before (string or null content), preserving
	// the golden no-op guarantee for text-only traffic.
	Images []ImagePart `json:"-"`

	// Pinned marks a message as exempt from compaction summarization and
	// hard-max dropping. Pinned messages are never folded into the lossy prose
	// summary that Compact produces, and never removed by enforceHardMax's
	// drop-oldest-turn loop. They still count toward TranscriptSize (so the
	// drop loop can detect an all-pinned-exceeds-max state and terminate).
	//
	// Used for the subagent's system prompt + task instruction (so the
	// subagent never forgets its own task mid-run) and for durable subagent
	// summary breadcrumbs in the parent's transcript (so the parent can
	// recover findings that were dissolved by its own compaction).
	//
	// This field is deliberately NOT serialized (no json tag) — it is a
	// local-only marker that must never leak into the proxy's request body,
	// because the proxy/memory layer has no concept of pinning and would
	// silently ignore it (or, worse, persist it as a stale marker).
	Pinned bool `json:"-"`

	// Turn is the wakil request number this message belongs to (0 = none:
	// preamble, summary, handoff seed, legacy). Local bookkeeping for
	// long-session mode. Persisted in session JSON; MUST NOT reach the wire
	// (marshalWireMessages builds wireMessage field by field and never
	// includes Turn).
	Turn int `json:"wakil_turn,omitempty"`

	// ThoughtSignature carries Gemini's thoughtSignature on text-only turns.
	// Persisted in session JSON; never emitted on OpenAI/ilm-proxy wire bodies.
	ThoughtSignature string `json:"wakil_thought_signature,omitempty"`
}

type ToolCall struct {
	ID               string       `json:"id"`
	Type             string       `json:"type"`
	Function         FunctionCall `json:"function"`
	ThoughtSignature string       `json:"wakil_thought_signature,omitempty"`
	SyntheticID      bool         `json:"wakil_synthetic_id,omitempty"`
}

type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Tool is an OpenAI function-tool advertised to the proxy.
type Tool struct {
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}

type ToolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// wireMessage is the serialization-time wire shape for one message. It mirrors
// Message's JSON fields exactly, but allows content to be either a plain JSON
// string/null (unmarked, byte-identical to today) or an array of content parts
// (marked, for Anthropic cache_control). The input messages slice is never
// mutated — wireMessage values are built fresh per request from the Message
// slice. Pinned is excluded (no json tag, same as Message).
//
// When cacheControl is off, marshalWireMessages produces JSON byte-identical
// to json.Marshal of []Message — the golden no-op guarantee.
type wireToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

type wireMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCalls  []wireToolCall  `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	Name       string          `json:"name,omitempty"`
}

// contentPart is one element of the parts-shaped content array used for
// cache_control decoration and image_url content blocks. Each part is either
// a text block (Type "text") or an image_url block (Type "image_url").
type contentPart struct {
	Type         string                 `json:"type"`
	Text         string                 `json:"text,omitempty"`
	CacheControl *cacheControlDirective `json:"cache_control,omitempty"`
	// ImageURL is set when Type == "image_url". The URL is a data URI
	// (data:image/png;base64,...) — the standard OpenAI Chat Completions
	// format for inline image input.
	ImageURL *imageURLPart `json:"image_url,omitempty"`
}

// imageURLPart is the inner object of an image_url content part.
type imageURLPart struct {
	URL string `json:"url"`
}

// cacheControlDirective is the Anthropic ephemeral cache breakpoint.
type cacheControlDirective struct {
	Type string `json:"type"`
}

// marshalWireMessages builds a []wireMessage from messages, decorating marked
// indices with cache_control content parts and appending image_url parts for
// messages with attached images. Unmarked messages without images get content
// as a plain JSON string (or null) — byte-identical to json.Marshal of
// []Message. The input slice is never mutated.
func marshalWireMessages(messages []Message, marked map[int]bool) ([]wireMessage, error) {
	out := make([]wireMessage, len(messages))
	for i, m := range messages {
		var wtc []wireToolCall
		if len(m.ToolCalls) > 0 {
			wtc = make([]wireToolCall, len(m.ToolCalls))
			for j, tc := range m.ToolCalls {
				wtc[j] = wireToolCall{ID: tc.ID, Type: tc.Type, Function: tc.Function}
			}
		}
		wm := wireMessage{
			Role:       m.Role,
			ToolCalls:  wtc,
			ToolCallID: m.ToolCallID,
			Name:       m.Name,
		}
		hasImages := len(m.Images) > 0
		if hasImages {
			// Images present: always emit a parts-shaped content array with
			// text (if any) followed by image_url parts. When marked for
			// cache_control, the text part gets the ephemeral breakpoint.
			var parts []contentPart
			if m.Content != nil && *m.Content != "" {
				p := contentPart{
					Type:         "text",
					Text:         *m.Content,
					CacheControl: nil,
				}
				if marked[i] {
					p.CacheControl = &cacheControlDirective{Type: "ephemeral"}
				}
				parts = append(parts, p)
			}
			for _, img := range m.Images {
				parts = append(parts, contentPart{
					Type:     "image_url",
					ImageURL: &imageURLPart{URL: img.DataURL},
				})
			}
			b, err := json.Marshal(parts)
			if err != nil {
				return nil, err
			}
			wm.Content = b
		} else if marked[i] && m.Content != nil {
			// Marked message with non-null content: emit parts-shaped content
			// with an ephemeral cache_control breakpoint.
			part := contentPart{
				Type:         "text",
				Text:         *m.Content,
				CacheControl: &cacheControlDirective{Type: "ephemeral"},
			}
			b, err := json.Marshal([]contentPart{part})
			if err != nil {
				return nil, err
			}
			wm.Content = b
		} else {
			// Unmarked or null content: plain JSON string or null, matching
			// json.Marshal of *string exactly.
			b, err := json.Marshal(m.Content)
			if err != nil {
				return nil, err
			}
			wm.Content = b
		}
		out[i] = wm
	}
	return out, nil
}

// computeCacheBreakpoints returns the set of message indices to mark with
// cache_control. At most 2 breakpoints: messages[0] (static preamble) and
// the last message with non-null content (moving breakpoint). If both point
// to the same message, only one mark is set. Null-content messages are never
// marked. Returns nil (empty) when the slice is empty.
func computeCacheBreakpoints(messages []Message) map[int]bool {
	marked := map[int]bool{}
	if len(messages) == 0 {
		return marked
	}
	// Static: messages[0], but only if it has non-null content.
	if messages[0].Content != nil {
		marked[0] = true
	}
	// Moving: last message with non-null content, scanning backward.
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Content != nil {
			marked[i] = true // idempotent if already set (single-message case)
			break
		}
	}
	return marked
}

// anthropicCacheHeuristic decides whether to inject cache_control breakpoints
// for this request. Three states:
//
//   - flag explicitly *true  → on (user opted in)
//   - flag explicitly *false → off (user opted out — overrides the heuristic)
//   - flag nil (unset)       → heuristic: on when model looks like an Anthropic
//     model routed through OpenRouter ("anthropic/claude-*" or "claude-*").
//
// The heuristic makes caching work out-of-the-box for OpenRouter/Anthropic
// endpoints without requiring a config opt-in, while local llama.cpp/vLLM
// endpoints (model strings like "qwen3.6-35b") stay untouched — their requests
// are byte-identical to the pre-cache_control shape.
//
// Setting cache_control: false in the config is the explicit override that
// disables the heuristic for a model that would otherwise match.
func anthropicCacheHeuristic(flag *bool, model string) bool {
	if flag != nil {
		return *flag
	}
	lower := strings.ToLower(model)
	return strings.Contains(lower, "anthropic/claude") ||
		strings.HasPrefix(lower, "claude-")
}

// streamOptions asks the proxy to emit a trailing usage chunk (OpenAI-standard).
// Proxies that don't honour it simply omit usage, and Stream falls back to a
// length-based estimate marked approximate.
type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// ReasoningConfig is the OpenRouter "reasoning" parameter for models that support
// extended thinking. When non-nil, it is sent verbatim in the request body as the
// "reasoning" field. nil = omit entirely (the model's default behavior applies).
//
// The OpenRouter API accepts either "effort" (a qualitative level: "max",
// "xhigh", "high", "medium", "low", "minimal", "none") or "max_tokens" (a
// specific token budget). Both may be set together; "effort" alone for
// OpenAI-style reasoning models, "max_tokens" for Anthropic-style. "enabled"
// can be set to true to enable reasoning with default parameters. "exclude"
// hides reasoning from the response (the model still thinks, just doesn't
// return the tokens).
//
// Empty Effort and zero MaxTokens with Enabled=false produces an empty object —
// callers should set at least one field to get meaningful behavior.
type ReasoningConfig struct {
	Effort    string `json:"effort,omitempty"`     // "max"|"xhigh"|"high"|"medium"|"low"|"minimal"|"none"
	MaxTokens int    `json:"max_tokens,omitempty"` // reasoning token budget (Anthropic-style)
	Enabled   bool   `json:"enabled,omitempty"`    // enable with defaults (no effort/max_tokens)
	Exclude   bool   `json:"exclude,omitempty"`    // hide reasoning from response
}

// streamChunk mirrors a single SSE chat.completion.chunk. Tolerant of the
// extra fields the proxy's two backends emit (function_call, refusal, timings…).
type streamChunk struct {
	Model   string `json:"model"`
	Choices []struct {
		Delta struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"` // extended thinking (llama.cpp / DeepSeek style; never stored in history)
			Reasoning        string `json:"reasoning"`         // extended thinking (OpenRouter style; never stored in history)
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	// Usage arrives on a trailing chunk (whose Choices is empty) when the proxy
	// honours stream_options.include_usage. Pointer so absence is distinguishable
	// from a zero-token report.
	Usage *struct {
		PromptTokens            int64 `json:"prompt_tokens"`
		CompletionTokens        int64 `json:"completion_tokens"`
		TotalTokens             int64 `json:"total_tokens"`
		CompletionTokensDetails *struct {
			ReasoningTokens int64 `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
		// PromptTokensDetails carries cache-hit accounting (OpenAI-shaped
		// convention adopted by llama.cpp/vLLM/OpenRouter alike). Pointer so a
		// backend that never emits it (proxy, older servers) leaves CachedTok
		// at zero rather than a decode error.
		PromptTokensDetails *struct {
			CachedTokens     int64 `json:"cached_tokens"`
			CacheWriteTokens int64 `json:"cache_write_tokens"`
		} `json:"prompt_tokens_details"`
		// CacheCreationInputTokens is Anthropic's cache-write token count,
		// surfaced by OpenRouter as a top-level usage field for Anthropic
		// models. Zero when absent (non-Anthropic models, older servers).
		CacheCreationInputTokens int64    `json:"cache_creation_input_tokens"`
		Cost                     *float64 `json:"cost,omitempty"`
		// ServerToolUse carries server-side tool accounting (OpenRouter
		// server tools): web_search_requests counts billed search calls.
		ServerToolUse *struct {
			WebSearchRequests int64 `json:"web_search_requests"`
		} `json:"server_tool_use,omitempty"`
	} `json:"usage"`
	// Error is OpenRouter's mid-stream error shape: a chunk carrying
	// {"error": {...}} instead of choices. Surfacing it beats letting the
	// stream end without [DONE] and reporting a generic truncation.
	Error *struct {
		Message string `json:"message"`
		Code    any    `json:"code"` // int or string depending on provider
	} `json:"error"`
}

// UsageStat is the token usage for the most recent Stream call. Exact is true
// when the proxy reported usage; false when counts were estimated from payload
// length (which downgrades the cost confidence from modeled to approx).
type UsageStat struct {
	InputTok           int64
	OutputTok          int64
	ReasoningTok       int64
	CachedTok          int64
	CacheWriteTok      int64
	CacheWriteInPrompt bool // CacheWriteTok came from nested prompt_tokens_details.cache_write_tokens (subset of InputTok); false = additive top-level cache_creation_input_tokens
	Exact              bool
	// ProviderCostUSD is the provider-reported cost when the proxy/backend
	// reports it (usage.cost). 0 / HasProviderCost=false = absent.
	ProviderCostUSD float64
	HasProviderCost bool
	// ServedModel is the model the backend reports it actually served (the
	// chunk "model" field). Empty when the backend did not report one.
	ServedModel string
	// WebSearchRequests is the number of OpenRouter server-side web-search
	// requests. 0 when server tools were not used or not reported.
	WebSearchRequests int64
}

// GroundingEntry is one provenance record attached to a turn. Proxy-sourced
// entries arrive via X-Ilm-Grounding headers; client-sourced entries (web,
// oracle) are appended by executeToolCall on successful tool execution.
type GroundingEntry struct {
	Type  string // "corpus","zdb","learned","memory","web","oracle"
	Label string
	Score float64 // 0 if absent
}

// Endpoint kinds understood by the client. Mirrors config.EndpointKind*.
const (
	KindOpenAI   = "openai"
	KindIlmProxy = "ilm-proxy"
	KindGoogle   = "google"
)

// GoogleModelID normalizes model identifiers for Google AI Studio endpoints
// by stripping any leading "models/" and "google/" path prefixes (in any order).
func GoogleModelID(model string) string {
	s := strings.TrimSpace(model)
	for {
		switch {
		case strings.HasPrefix(s, "models/"):
			s = strings.TrimPrefix(s, "models/")
		case strings.HasPrefix(s, "google/"):
			s = strings.TrimPrefix(s, "google/")
		default:
			return s
		}
	}
}

// GoogleAPIKey extracts the raw key for x-goog-api-key from "Bearer <key>" or
// a bare key; unsupported auth schemes or whitespace fail closed.
func GoogleAPIKey(authHeader string) (string, error) {
	if authHeader == "" {
		return "", nil
	}
	raw := strings.TrimPrefix(authHeader, "Bearer ")
	if raw == "" || strings.ContainsAny(raw, " \t\r\n") {
		return "", fmt.Errorf("google auth_header must be a bare API key or \"Bearer <key>\"")
	}
	return raw, nil
}

const (
	defaultAppReferer    = "https://wakiil.pro"
	defaultAppTitle      = "wakil"
	defaultAppCategories = "cli-agent"
)

// appAttributionHeaders resolves the OpenRouter attribution headers for this
// client. HTTP-Referer and X-OpenRouter-Categories are always the hardcoded
// project defaults for openrouter.ai hosts (never user-configurable, so wakil
// always identifies itself). AppTitle defaults for openrouter.ai hosts but can
// be overridden via config (nil = default, non-nil = verbatim including empty
// string to opt out). For non-openrouter hosts with nil AppTitle, no X-Title
// header is sent.
func (c *Client) appAttributionHeaders() (referer, title, categories string) {
	isOR := isOpenRouterHost(c.BaseURL)

	if isOR {
		referer = defaultAppReferer
		categories = defaultAppCategories
	}

	if c.AppTitle != nil {
		title = *c.AppTitle
	} else if isOR {
		title = defaultAppTitle
	}

	return referer, title, categories
}

// IsOpenRouterHost delegates to config.IsOpenRouterHost — the exact three-host
// list (openrouter.ai, eu.openrouter.ai, us.openrouter.ai) shared across
// attribution headers, context limits, cost pricing, credential resolution,
// and the data policy.
func IsOpenRouterHost(baseURL string) bool {
	return config.IsOpenRouterHost(baseURL)
}

// isOpenRouterHost is the package-local alias for IsOpenRouterHost.
func isOpenRouterHost(baseURL string) bool { return IsOpenRouterHost(baseURL) }

// ResolveCwd returns the session's working directory as the value for
// Client.Cwd: the path the agent's own tools operate on, which is the
// executor's root (internal/exec.NewDirectExecutor uses cfg.WorkDir) rather
// than the process launch directory.
//
// The distinction matters. os.Getwd() is where|wakil was launched, which
// diverges from the tool root whenever a workspace is pinned — a positional
// workspace argument, --workdir, ILM_WORKDIR/WAKIL_WORKDIR, or the docker
// host→in-container path derivation in config.LoadConfig. In docker mode
// cfg.WorkDir is the in-container /mnt/<basename>; in direct mode it is the
// host path. Either way it is what run_shell, read_file and friends resolve
// against, so it is the directory an answer must be scoped to. Sending the
// launch directory instead would silently mis-scope every request.
//
// Resolved once per client, never per request: the session's workspace is fixed
// for its lifetime, and a per-request Getwd would both cost a syscall on every
// turn and let a mid-session chdir silently repoint the workspace.
//
// A relative or symlinked workdir is resolved to its absolute form; the store
// maps the path to a workspace by directory basename.
//
// An empty workdir falls back to the process cwd, matching NewDirectExecutor's
// own fallback (direct mode leaves WorkDir unset when no workspace was given),
// so the field is never empty on a live session. An empty result is still
// accepted on the wire — only the production construction paths in
// internal/wiring call this, so an empty Cwd means a hand-built test client.
func ResolveCwd(workdir string) (string, error) {
	if workdir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("proxy: resolve working directory: %w", err)
		}
		workdir = wd
	}
	abs, err := filepath.Abs(workdir)
	if err != nil {
		return "", fmt.Errorf("proxy: absolutize working directory %q: %w", workdir, err)
	}
	return abs, nil
}

// orWirePlugin is one OpenRouter plugin entry (id + enabled flag). We send
// context-compression disabled to prevent OpenRouter from silently dropping
// middle messages mid-session (Part B item 4). The struct is intentionally
// minimal: openrouter ignores unknown plugin fields, but we emit exactly what
// the API expects.
type orWirePlugin struct {
	ID      string `json:"id"`
	Enabled bool   `json:"enabled"`
}

// AuthSource resolves the authorization header per request.
type AuthSource func(ctx context.Context) (headerName, headerValue string, err error)

func (c *Client) resolveAuth(ctx context.Context) (name, value string, err error) {
	if c != nil && c.AuthSource != nil {
		return c.AuthSource(ctx)
	}
	if c == nil {
		return "Authorization", "", nil
	}
	return "Authorization", c.AuthHeader, nil
}

// Client is a thin HTTP client of an OpenAI-compatible chat endpoint —
// either the remote ilm proxy (Kind "ilm-proxy") or a plain server
// (Kind "openai": llama.cpp server, OpenRouter, vLLM…).
type Client struct {
	BaseURL       string
	Model         string
	ChatID        string
	AuthHeader    string // full "Authorization" value, e.g. "Bearer sk-…"; empty = none
	AuthSource    AuthSource
	NoMemoryWrite bool // when true: tell the proxy not to write this traffic to memory/learn stores
	HTTP          *http.Client

	// Kind gates the proxy-specific request shape. "" is treated as
	// KindIlmProxy — every pre-endpoints construction site (tests, subagents,
	// hand-built clients) gets the exact historical behavior.
	// When KindOpenAI: no X-Ilm-* request headers, no metadata body field
	// (entirely absent, not empty — strict servers 400 on unknown fields),
	// and the model field is always ConfiguredModel.
	Kind string

	// Cwd is the session's absolute working directory, sent as the top-level
	// "cwd" field on every chat-completions request body. The workspace store
	// (ilmql) reads it to scope an answer to the directory the request came
	// from; OpenAI-compatible servers ignore unknown top-level fields, so it is
	// sent unconditionally — deliberately NOT gated by the proxyShape/Metadata
	// guard, which exists for ilm-proxy-only fields.
	//
	// Resolved once via ResolveCwd at client construction (never per request).
	Cwd string

	// ConfiguredModel is the endpoint's literal model string, sent as the
	// model field on every request when Kind is KindOpenAI — session model
	// overrides and the proxy's name/model prefix-routing trick do not apply
	// to plain endpoints. Ignored for KindIlmProxy.
	ConfiguredModel string

	// Sampling overrides from the endpoint config. nil = omit from the
	// request body (server defaults stay authoritative).
	Temperature *float64
	TopP        *float64
	MaxTokens   *int
	// ProviderOnly restricts OpenRouter routing to the listed provider slugs (provider.only); empty = no provider field.
	ProviderOnly []string
	// TokenLimitHint overrides the endpoint-settings wording in the token-limit fatal hint when non-empty.
	TokenLimitHint string
	// OutputTokenLimit caps maxOutputTokens for backends like Google when > 0.
	// Guarded by policyMu when updated concurrently via SetOutputTokenLimit.
	OutputTokenLimit int
	// GoogleTools enables native Gemini built-in tools ("google_search",
	// "google_maps", "url_context") on single-shot Google requests with no
	// custom functionDeclarations.
	GoogleTools []string
	// GoogleLocation supplies optional lat/lng context for google_maps grounding.
	GoogleLocation *GoogleLatLng

	// Reasoning is the OpenRouter "reasoning" parameter for extended-thinking
	// models. nil = omit from the request body (the model's default behavior
	// applies). Set by /thinking to control reasoning effort or token budget.
	// Only meaningful for KindOpenAI endpoints targeting OpenRouter or a
	// reasoning-capable local server; other endpoints ignore it.
	Reasoning *ReasoningConfig

	// CachePrompt mirrors EndpointConfig.CachePrompt: llama.cpp's non-standard
	// cache_prompt hint. nil = omit from the request body entirely (server
	// default / no opinion); set only for endpoints that explicitly opt in.
	CachePrompt *bool

	// ToolChoice mirrors EndpointConfig.ToolChoice: the OpenAI
	// "tool_choice" request field, sent verbatim when set. nil = omit
	// from the request body entirely (the server's default applies).
	// Only sent when the request carries tools, per the Chat Completions
	// contract (tool_choice is only valid alongside tools).
	ToolChoice *string

	// CacheControl mirrors EndpointConfig.CacheControl: Anthropic-style
	// prompt-caching breakpoints injected on the wire copy at serialization
	// time. nil = no decoration (byte-identical to today); set only for
	// endpoints that explicitly opt in. The stored transcript is never
	// modified — breakpoints are computed per-request from the message slice.
	CacheControl *bool

	// AppTitle is the OpenRouter app attribution header sent as "X-Title" (plus
	// its prefixed alias "X-OpenRouter-Title") on chat completion requests.
	// nil = apply default for openrouter.ai hosts; non-nil = use verbatim (empty
	// string opts the header out). Only sent for KindOpenAI.
	//
	// HTTP-Referer and X-OpenRouter-Categories are NOT user-configurable: they
	// are always the hardcoded defaults for OpenRouter hosts, so wakil
	// identifies itself consistently.
	AppTitle *string

	// Backend is the requested backend name sent as X-Ilm-Backend. Empty = don't
	// send the header (proxy uses its own default). Set by App.Send before each
	// Stream call — read at request build time, not captured at client creation.
	Backend string

	// AuxModel is sent as X-Ilm-Aux-Model to tell the proxy which model to use
	// for auxiliary (memory/compose) calls on this request. Empty = don't send
	// (proxy falls back to ILM_OR_AUX_MODEL env, or follows main when that is
	// also empty). Defaults to the effective main model so aux always tracks
	// main unless an explicit override is configured.
	AuxModel string

	// Retrieval telemetry for the most recent Stream call. groundingAttempted is
	// the X-Ilm-Retrieval sentinel ("attempted"); grounding accumulates both
	// proxy-sourced entries (from X-Ilm-Grounding headers) and client-sourced
	// entries (web/oracle) appended during tool execution.
	// Written by the agent goroutine, read by the TUI render loop → mutex-guarded.
	groundingMu        sync.Mutex
	grounding          []GroundingEntry
	groundingAttempted bool
	groundingMaxScore  float64
	googleGrounding    *GoogleGroundingMetadata
	googleURLContext   *GoogleURLContextMetadata

	// Token usage of the most recent Stream call. Written by the agent goroutine,
	// read by the cost tracker after each call → mutex-guarded.
	usageMu   sync.Mutex
	lastUsage UsageStat

	// lastExactInputTok retains the most recent authoritative prompt-token count
	// (Exact usage with a positive count). Unlike lastUsage — which the
	// provisional pre-send estimate overwrites at the start of every stream —
	// this keeps the last REAL measurement so diagnostics that must not cry wolf
	// on a guess (near-limit stream-error annotations) can still fire after a
	// failed stream clobbers the provisional slot. 0 = none reported yet.
	lastExactInputTok int64

	// usageReqStamp identifies which Stream request the published lastUsage
	// belongs to.
	usageReqStamp uint64

	maxStreamBytes int

	// requestsSent counts HTTP requests actually dispatched by Stream over
	// this client's lifetime. B5 uses the cumulative count to tell whether a
	// session has already sent anything; B1's per-request decision uses
	// usageReqStamp instead, so a refusal before sending never looks "sent".
	// The provisional estimate is published — and the counter incremented —
	// just before HTTP.Do; a request refused at the transport layer (DNS,
	// connect, TLS) is still counted, which is fine for B5's "has the session
	// sent anything" question and irrelevant to B1 (B1 keys on the stamp).
	// Guarded by usageMu alongside lastUsage.
	requestsSent uint64

	// Calibration for the provisional prompt-token estimate (see
	// estimatePromptTokens / learnCalibration), keyed by effective endpoint
	// identity so a /model or /backend switch never reuses another tokenizer's
	// learned ratio. Written by the agent goroutine after each authoritative
	// usage chunk, read at the next request build → mutex-guarded.
	calibMu     sync.Mutex
	calibration map[string]*usageCalibration

	// lastUsedBackend stores the X-Ilm-Backend-Used response header from the most
	// recent Stream call. Written by the agent goroutine, read by the TUI render
	// loop → mutex-guarded.
	lastUsedBackendMu sync.Mutex
	lastUsedBackend   string

	// lastLatencyMs stores the time-to-first-byte latency (in milliseconds) from
	// the most recent Stream call — measured from the HTTP request to the first
	// SSE data chunk. 0 = no measurement yet (or the stream errored before any
	// data arrived). Written by the agent goroutine, read by the TUI render
	// loop → mutex-guarded.
	lastLatencyMu sync.Mutex
	lastLatencyMs int64

	// MaxRequestBytes is the pre-send byte-size guard. When > 0 and the
	// serialised request exceeds this limit, the largest tool-role messages are
	// stubbed to fit before sending. 0 = disabled.
	MaxRequestBytes int

	// StreamIdleTimeout is the maximum duration to wait between SSE bytes
	// before declaring a stall. A silent upstream beyond this threshold
	// returns a retryable ErrBackendStream (wrapStreamErr). 0 = use default
	// (120s). Set by the wiring layer from config.StreamIdleTimeoutSeconds.
	StreamIdleTimeout time.Duration

	// ZDR is the zero-data-retention switch for OpenRouter traffic:
	// "off" (default, send unchanged), "auto" (try to enforce, fall back to
	// an unenforced send when the provider has no ZDR endpoint for the model),
	// or "on" (enforce or fail before sending). Set at construction (user
	// config) or per-repo via /zdr; the per-repo override wins. Guarded by
	// policyMu — mutate only through SetDataPolicy.
	ZDR string

	// Region pins OpenRouter traffic to a regional host: "off" (default),
	// "eu" → eu.openrouter.ai, "us" → us.openrouter.ai. Only applies when the
	// configured host is exactly openrouter.ai; never falls back to the
	// global host. Guarded by policyMu.
	Region string

	// TrustedLocalHosts lists non-IP host names treated as local for data
	// policy classification (in addition to loopback/RFC 1918/link-local/ULA
	// literals). No DNS lookup is made. Empty (default) = only literals.
	// Guarded by policyMu.
	TrustedLocalHosts []string

	// malformedChunks counts SSE data chunks that failed to parse as JSON.
	// Each one aborts its stream as ErrBackendStream and is logged to stderr
	// with its byte offset (fail-fast — a lost chunk corrupts the accumulated
	// tool-call arguments). Atomic — written from the stream loop, readable
	// for diagnostics.
	malformedChunks int64

	// Policy state for the data-policy layer (policy.go + transport.go).
	// mu guards lastDecision, noZDRModels and noticedNoZDR. Records are
	// per-client, which for a live session is per-endpoint; a per-repo switch
	// change replaces the client (see the TUI switch handlers), so stale
	// records never leak across repos or endpoints.
	policyMu      sync.Mutex
	lastDecision  string
	lastModel     string
	noZDRModels   map[string]bool
	noticedNoZDR  map[string]bool
	onNoZDRNotice func(model string)
}

func (c *Client) effectiveMaxStreamBytes() int {
	if c != nil && c.maxStreamBytes > 0 {
		return c.maxStreamBytes
	}
	return DefaultMaxStreamBytes
}

// SetNoZDRNoticeHook registers the callback fired once per model per session
// when zdr auto falls back to an unenforced send. The callback must be fast
// and must not block; a nil hook disables the notice.
func (c *Client) SetNoZDRNoticeHook(fn func(model string)) {
	c.policyMu.Lock()
	defer c.policyMu.Unlock()
	c.onNoZDRNotice = fn
}

// LastPolicyDecision returns the decision recorded for the most recent
// outgoing request, and the model it was taken for. Empty before the first
// request or when both switches are off.
func (c *Client) LastPolicyDecision() (decision, model string) {
	c.policyMu.Lock()
	defer c.policyMu.Unlock()
	return c.lastDecision, c.lastModel
}

// ResetPolicyState clears the recorded decision and the learned no-ZDR model
// set. Used when the effective switches change mid-session.
func (c *Client) ResetPolicyState() {
	c.policyMu.Lock()
	defer c.policyMu.Unlock()
	c.lastDecision = ""
	c.lastModel = ""
	c.noZDRModels = nil
	c.noticedNoZDR = nil
}

func (c *Client) recordDecision(decision, model string) {
	c.policyMu.Lock()
	defer c.policyMu.Unlock()
	c.lastDecision = decision
	c.lastModel = model
}

func (c *Client) hasNoZDR(model string) bool {
	c.policyMu.Lock()
	defer c.policyMu.Unlock()
	return c.noZDRModels[model]
}

func (c *Client) markNoZDR(model string) (firstNotice bool) {
	c.policyMu.Lock()
	defer c.policyMu.Unlock()
	if c.noZDRModels == nil {
		c.noZDRModels = map[string]bool{}
	}
	c.noZDRModels[model] = true
	if c.noticedNoZDR == nil {
		c.noticedNoZDR = map[string]bool{}
	}
	if !c.noticedNoZDR[model] {
		c.noticedNoZDR[model] = true
		return true
	}
	return false
}

func (c *Client) noZDRNoticeHook() func(model string) {
	c.policyMu.Lock()
	defer c.policyMu.Unlock()
	return c.onNoZDRNotice
}

// DataPolicy returns the current data-policy switches.
func (c *Client) DataPolicy() (zdr, region string, trusted []string) {
	c.policyMu.Lock()
	defer c.policyMu.Unlock()
	return c.ZDR, c.Region, append([]string(nil), c.TrustedLocalHosts...)
}

// SetDataPolicy atomically replaces the data-policy switches under policyMu
// and resets the learned no-ZDR model set. All policy reads go through
// DataPolicy, so a /zdr change mid-flight is race-free.
func (c *Client) SetDataPolicy(zdr, region string, trusted []string) {
	c.policyMu.Lock()
	defer c.policyMu.Unlock()
	c.ZDR, c.Region, c.TrustedLocalHosts = zdr, region, trusted
	c.lastDecision = ""
	c.lastModel = ""
	c.noZDRModels = nil
	c.noticedNoZDR = nil
}

// applyStreamPolicy applies the data policy for one Stream request and
// returns the (possibly rewritten) output plus the effective base URL the
// request must target.
func (c *Client) applyStreamPolicy(model string, raw []byte) (PolicyOutput, string) {
	effectiveBase := c.BaseURL
	zdr, region, trusted := c.DataPolicy()
	pol := ApplyPolicy(PolicyInput{
		Host:              hostOfBaseURL(c.BaseURL),
		Model:             model,
		ZDR:               zdr,
		Region:            region,
		TrustedLocalHosts: trusted,
	}, raw)
	if pol.Host != hostOfBaseURL(c.BaseURL) {
		effectiveBase = withHost(c.BaseURL, pol.Host)
	}
	if pol.Decision != "" {
		c.recordDecision(pol.Decision, model)
	}
	return pol, effectiveBase
}

// CloneForBaseURL returns a shallow copy of the client pointing at
// baseURL, sharing the HTTP transport and policy settings. It is the one
// sanctioned way to re-target a client without copying its locks by value.
func (c *Client) CloneForBaseURL(baseURL string) *Client {
	n := &Client{
		BaseURL:           baseURL,
		Model:             c.Model,
		ChatID:            c.ChatID,
		AuthHeader:        c.AuthHeader,
		AuthSource:        c.AuthSource,
		NoMemoryWrite:     c.NoMemoryWrite,
		HTTP:              c.HTTP,
		Kind:              c.Kind,
		Cwd:               c.Cwd,
		ConfiguredModel:   c.ConfiguredModel,
		Temperature:       c.Temperature,
		TopP:              c.TopP,
		MaxTokens:         c.MaxTokens,
		OutputTokenLimit:  c.OutputTokenLimit,
		Reasoning:         c.Reasoning,
		CachePrompt:       c.CachePrompt,
		ToolChoice:        c.ToolChoice,
		CacheControl:      c.CacheControl,
		AppTitle:          c.AppTitle,
		Backend:           c.Backend,
		AuxModel:          c.AuxModel,
		MaxRequestBytes:   c.MaxRequestBytes,
		StreamIdleTimeout: c.StreamIdleTimeout,
		maxStreamBytes:    c.maxStreamBytes,
	}
	zdr, region, trusted := c.DataPolicy()
	n.SetDataPolicy(zdr, region, trusted)
	n.policyMu.Lock()
	n.onNoZDRNotice = c.onNoZDRNotice
	n.policyMu.Unlock()
	return n
}

// SetOutputTokenLimit updates OutputTokenLimit safely for concurrent readers.
func (c *Client) SetOutputTokenLimit(limit int) {
	if c == nil {
		return
	}
	c.policyMu.Lock()
	c.OutputTokenLimit = limit
	c.policyMu.Unlock()
}

// GetOutputTokenLimit returns OutputTokenLimit safely.
func (c *Client) GetOutputTokenLimit() int {
	if c == nil {
		return 0
	}
	c.policyMu.Lock()
	defer c.policyMu.Unlock()
	return c.OutputTokenLimit
}

// CloneForAux returns an isolated client for auxiliary background calls. It
// copies immutable/config fields and snapshots the data-policy switches
// under policyMu, while leaving all mutexes, maps, and stats
// zero-initialized so the clone can run concurrently in a background
// goroutine with zero races against c.
func (c *Client) CloneForAux() *Client {
	if c == nil {
		return nil
	}
	c.policyMu.Lock()
	zdr := c.ZDR
	region := c.Region
	trusted := append([]string(nil), c.TrustedLocalHosts...)
	c.policyMu.Unlock()
	providerOnly := append([]string(nil), c.ProviderOnly...)
	return &Client{
		BaseURL:           c.BaseURL,
		Model:             c.Model,
		ChatID:            c.ChatID,
		AuthHeader:        c.AuthHeader,
		AuthSource:        c.AuthSource,
		NoMemoryWrite:     true,
		HTTP:              c.HTTP,
		Kind:              c.Kind,
		Cwd:               c.Cwd,
		ConfiguredModel:   c.ConfiguredModel,
		Temperature:       c.Temperature,
		TopP:              c.TopP,
		MaxTokens:         c.MaxTokens,
		ProviderOnly:      providerOnly,
		TokenLimitHint:    c.TokenLimitHint,
		OutputTokenLimit:  c.OutputTokenLimit,
		Reasoning:         nil,
		CachePrompt:       c.CachePrompt,
		ToolChoice:        c.ToolChoice,
		CacheControl:      c.CacheControl,
		AppTitle:          c.AppTitle,
		Backend:           c.Backend,
		AuxModel:          c.AuxModel,
		MaxRequestBytes:   c.MaxRequestBytes,
		StreamIdleTimeout: c.StreamIdleTimeout,
		maxStreamBytes:    c.maxStreamBytes,
		ZDR:               zdr,
		Region:            region,
		TrustedLocalHosts: trusted,
	}
}

// LastUsage returns the token usage recorded by the most recent Stream call.
func (c *Client) LastUsage() UsageStat {
	c.usageMu.Lock()
	defer c.usageMu.Unlock()
	return c.lastUsage
}

// UsageStamp returns the stamp identifying the Stream request that produced
// the currently published usage. A caller that captures the stamp before a
// Stream call and compares it afterwards can tell whether the usage it reads
// belongs to that call (stamp changed) or is stale from an earlier request
// (stamp unchanged). Two consecutive calls never share a stamp.
func (c *Client) UsageStamp() uint64 {
	c.usageMu.Lock()
	defer c.usageMu.Unlock()
	return c.usageReqStamp
}

// RequestsSent returns the number of HTTP requests Stream has dispatched
// over this client's lifetime. It only grows; it never resets.
func (c *Client) RequestsSent() uint64 {
	c.usageMu.Lock()
	defer c.usageMu.Unlock()
	return c.requestsSent
}

func (c *Client) SetUsage(u UsageStat) {
	c.usageMu.Lock()
	defer c.usageMu.Unlock()
	c.lastUsage = u
	if u.Exact && u.InputTok > 0 {
		c.lastExactInputTok = u.InputTok
	}
}

// setUsageForRequest publishes u as this request's usage: it stamps the
// publication with a fresh request id and, when sent is true, counts the
// dispatched request. Stream calls it once for its provisional pre-send
// estimate (sent=true) and once for its authoritative final usage
// (sent=false), so a failed stream always leaves this request's best-known
// usage — stamped identically — for the cost recorder to pick up.
func (c *Client) setUsageForRequest(u UsageStat, sent bool) {
	c.usageMu.Lock()
	defer c.usageMu.Unlock()
	c.usageReqStamp++
	c.lastUsage = u
	if u.Exact && u.InputTok > 0 {
		c.lastExactInputTok = u.InputTok
	}
	if sent {
		c.requestsSent++
	}
}

// SetUsageForRequestForTest is the test-only twin of setUsageForRequest: it
// lets tests drive the cumulative sent counter without a full Stream call.
func (c *Client) SetUsageForRequestForTest(u UsageStat, sent bool) {
	c.setUsageForRequest(u, sent)
}

// LastExactInputTokens returns the most recent authoritative prompt-token count
// (positive InputTok with Exact=true), or 0 if none has been reported yet. This
// survives the provisional-estimate overwrite of LastUsage, so a caller can
// still reference the last real measurement after a stream failed mid-turn.
func (c *Client) LastExactInputTokens() int64 {
	c.usageMu.Lock()
	defer c.usageMu.Unlock()
	return c.lastExactInputTok
}

// LastUsedBackend returns the X-Ilm-Backend-Used header value from the most
// recent Stream call. Empty when the proxy did not send the header.
func (c *Client) LastUsedBackend() string {
	c.lastUsedBackendMu.Lock()
	defer c.lastUsedBackendMu.Unlock()
	return c.lastUsedBackend
}

func (c *Client) SetLastUsedBackend(s string) {
	c.lastUsedBackendMu.Lock()
	defer c.lastUsedBackendMu.Unlock()
	c.lastUsedBackend = s
}

// LastLatencyMs returns the time-to-first-byte latency (milliseconds) from the
// most recent Stream call. 0 = no measurement yet.
func (c *Client) LastLatencyMs() int64 {
	c.lastLatencyMu.Lock()
	defer c.lastLatencyMu.Unlock()
	return c.lastLatencyMs
}

func (c *Client) setLastLatencyMs(ms int64) {
	c.lastLatencyMu.Lock()
	defer c.lastLatencyMu.Unlock()
	c.lastLatencyMs = ms
}

// Grounding returns the accumulated grounding entries for the current turn.
// A copy is returned so callers cannot mutate the internal slice.
func (c *Client) Grounding() []GroundingEntry {
	c.groundingMu.Lock()
	defer c.groundingMu.Unlock()
	return append([]GroundingEntry(nil), c.grounding...)
}

// GroundingState returns whether retrieval was attempted, the max proxy chunk
// score, and the accumulated grounding entries from the current turn.
// A copy of the entries slice is returned so callers cannot mutate internal state.
func (c *Client) GroundingState() (attempted bool, maxScore float64, entries []GroundingEntry) {
	c.groundingMu.Lock()
	defer c.groundingMu.Unlock()
	return c.groundingAttempted, c.groundingMaxScore, append([]GroundingEntry(nil), c.grounding...)
}

// isProxyGroundingType reports whether t is a proxy-sourced grounding type
// (corpus, zdb, learned, memory). Client-sourced types (web, oracle) return false.
func isProxyGroundingType(t string) bool {
	switch t {
	case "corpus", "zdb", "learned", "memory":
		return true
	}
	return false
}

// SetGrounding is called by Stream on each response. It replaces proxy-sourced
// entries (corpus/zdb/learned/memory) with the freshly parsed header entries,
// while preserving client-sourced entries (web/oracle) accumulated during the
// turn. Identical entries are deduped. maxScore is proxy-only (used by the
// learn-candidate gate in learn.go — do not include client entry scores here).
func (c *Client) SetGrounding(attempted bool, maxScore float64, entries []GroundingEntry) {
	c.groundingMu.Lock()
	defer c.groundingMu.Unlock()
	c.groundingAttempted = attempted
	c.groundingMaxScore = maxScore
	// Preserve client-sourced entries from the current turn.
	var kept []GroundingEntry
	seen := map[string]bool{}
	for _, e := range c.grounding {
		if !isProxyGroundingType(e.Type) {
			kept = append(kept, e)
			seen[e.Type+"\x00"+e.Label] = true
		}
	}
	// Append new proxy entries, deduping against each other and the kept set.
	for _, e := range entries {
		k := e.Type + "\x00" + e.Label
		if !seen[k] {
			kept = append(kept, e)
			seen[k] = true
		}
	}
	c.grounding = kept
}

// SetGoogleGrounding stores the latest Google grounding and URL-context metadata.
func (c *Client) SetGoogleGrounding(gm *GoogleGroundingMetadata, um *GoogleURLContextMetadata) {
	c.groundingMu.Lock()
	c.googleGrounding = gm
	c.googleURLContext = um
	c.groundingMu.Unlock()
}

// LastGoogleGrounding returns the Google grounding and URL-context metadata
// recorded by the most recent Google stream call.
func (c *Client) LastGoogleGrounding() (*GoogleGroundingMetadata, *GoogleURLContextMetadata) {
	c.groundingMu.Lock()
	defer c.groundingMu.Unlock()
	return c.googleGrounding, c.googleURLContext
}

// AddGrounding appends a client-sourced grounding entry (web, oracle). Identical
// entries (same type+label) are silently dropped. Safe to call concurrently.
//
// IMPORTANT: production code in internal/agent/ MUST go through
// App.addExternalGrounding() instead of calling this directly. The wrapper
// eagerly sets the sticky taint flag (a.touchedExternal) at exposure time.
// Calling AddGrounding directly bypasses the latch and causes taint to
// undercount — a trust-model violation (A1). A lint-style test
// (TestNoDirectAddGroundingInProductionCode) enforces this convention.
func (c *Client) AddGrounding(e GroundingEntry) {
	c.groundingMu.Lock()
	defer c.groundingMu.Unlock()
	key := e.Type + "\x00" + e.Label
	for _, ex := range c.grounding {
		if ex.Type+"\x00"+ex.Label == key {
			return
		}
	}
	c.grounding = append(c.grounding, e)
}

// ResetGrounding clears all grounding entries and resets telemetry flags. Called
// at the start of each user turn so stale entries never bleed across turns.
func (c *Client) ResetGrounding() {
	c.groundingMu.Lock()
	defer c.groundingMu.Unlock()
	c.grounding = nil
	c.groundingAttempted = false
	c.groundingMaxScore = 0
}

// parseGroundingHeader parses the X-Ilm-Grounding header.
// Format: "<type>|<label>[:<score>],…"  (type field is new; entries without "|"
// default to Type "corpus" for back-compat with old proxy versions).
// Returns the typed entries and the max numeric score present (0.0 if none).
func parseGroundingHeader(header string) ([]GroundingEntry, float64) {
	var entries []GroundingEntry
	var maxScore float64
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		var e GroundingEntry
		// Split on first "|" to extract the type prefix.
		if i := strings.IndexByte(part, '|'); i >= 0 {
			e.Type = strings.TrimSpace(part[:i])
			part = strings.TrimSpace(part[i+1:])
		} else {
			e.Type = "corpus" // back-compat: untyped entries are corpus chunks
		}
		// Trailing ":score" on the remainder.
		e.Label = part
		if j := strings.LastIndex(part, ":"); j >= 0 {
			if s, err := strconv.ParseFloat(strings.TrimSpace(part[j+1:]), 64); err == nil {
				e.Label = strings.TrimSpace(part[:j])
				e.Score = s
				if s > maxScore {
					maxScore = s
				}
			}
		}
		entries = append(entries, e)
	}
	return entries, maxScore
}

// Sink receives streamed assistant content as it arrives (nil = discard).
type Sink func(string)

// Stream performs one chat-completions call and assembles the full assistant
// message from the SSE deltas. It handles BOTH response shapes the proxy uses:
// plain text (memory/learn/meta acks short-circuited server-side) and
// tool_calls (whose arguments arrive incrementally and are concatenated).
// The assistant turn may legitimately contain content AND tool_calls together.
//
// reasoningSink, when non-nil, receives reasoning_content/reasoning (extended
// thinking) deltas — llama.cpp/DeepSeek use "reasoning_content", OpenRouter uses
// "reasoning". Reasoning is NEVER written into the returned Message — the stored
// assistant turn is always final-answer content only.
func (c *Client) Stream(ctx context.Context, messages []Message, tools []Tool, sink Sink, reasoningSink Sink) (Message, error) {
	// Reset usage at entry so a pre-publication failure (e.g., marshal error,
	// request-build error) does not leave stale usage from the previous call.
	// RecordInferenceCost no-ops on zero usage, preventing double-recording
	//.
	c.SetUsage(UsageStat{})
	if c.Kind == KindGoogle {
		return c.streamGoogle(ctx, messages, tools, sink, reasoningSink)
	}
	// proxyShape gates every ilm-proxy-specific request element. Kind ""
	// means an old construction site that predates endpoint kinds — treat as
	// the proxy so existing behavior is untouched.
	proxyShape := c.Kind == "" || c.Kind == KindIlmProxy

	model := c.Model
	if !proxyShape && c.ConfiguredModel != "" {
		// Plain endpoints get the endpoint's literal model string. Session
		// state may hold the proxy alias ("ilm") or a backend-prefixed
		// "name/model" routing string — neither means anything to a plain
		// server, so the configured model always wins.
		model = c.ConfiguredModel
	}

	// Build the request body. Messages are encoded via wireMessage to allow
	// cache_control decoration when the endpoint opts in. When cache_control is
	// off, encoding is byte-identical to json.Marshal of []Message — the golden
	// no-op guarantee. The input messages slice is never mutated.
	//
	// cacheOn has two paths:
	//   1. Explicit: CacheControl is set to *true on the endpoint config.
	//   2. Heuristic: CacheControl is nil (unset) AND the model string looks
	//      like an Anthropic model routed through OpenRouter. This makes
	//      caching work out-of-the-box for "anthropic/claude-*" models without
	//      requiring a config opt-in, while local llama.cpp/vLLM endpoints
	//      (whose model strings are like "qwen3.6-35b") stay untouched.
	//      Setting CacheControl to *false explicitly disables the heuristic.
	cacheOn := anthropicCacheHeuristic(c.CacheControl, model)

	marked := map[int]bool{}
	if cacheOn {
		marked = computeCacheBreakpoints(messages)
	}

	wireMsgs, err := marshalWireMessages(messages, marked)
	if err != nil {
		return Message{}, err
	}

	type orProvider struct {
		Only []string `json:"only,omitempty"`
	}

	type wireBody struct {
		Model         string            `json:"model"`
		Cwd           string            `json:"cwd"`
		Stream        bool              `json:"stream"`
		StreamOptions *streamOptions    `json:"stream_options,omitempty"`
		Messages      []wireMessage     `json:"messages"`
		Tools         []Tool            `json:"tools,omitempty"`
		Metadata      map[string]string `json:"metadata,omitempty"`
		Temperature   *float64          `json:"temperature,omitempty"`
		TopP          *float64          `json:"top_p,omitempty"`
		MaxTokens     *int              `json:"max_tokens,omitempty"`
		CachePrompt   *bool             `json:"cache_prompt,omitempty"`
		ToolChoice    *string           `json:"tool_choice,omitempty"`
		Reasoning     *ReasoningConfig  `json:"reasoning,omitempty"`
		SessionID     string            `json:"session_id,omitempty"`
		Plugins       []orWirePlugin    `json:"plugins,omitempty"`
		Provider      *orProvider       `json:"provider,omitempty"`
	}

	// MaxTokens: use the configured value if set; otherwise apply a default
	// for OpenAI-compatible endpoints so the server doesn't apply its own
	// (often too-low) default. This is critical for reasoning models (e.g.
	// kimi-k3, or Claude via OpenRouter with extended thinking) where
	// reasoning tokens count against the budget — without enough max_tokens,
	// the model exhausts the budget on thinking and produces no content.
	// 32768 leaves headroom for both a local reasoning model's thinking pass
	// and a hosted model's extended-thinking + response; endpoints that need
	// more (or less, e.g. a small-context local server) should set max_tokens
	// explicitly. The ilm-proxy path manages its own limits and does not need
	// this default.
	maxTokens := c.MaxTokens
	if maxTokens == nil && c.Kind == KindOpenAI {
		defaultMax := 32768
		maxTokens = &defaultMax
	}

	// ToolChoice is only valid alongside tools (the Chat Completions
	// contract ties the two); drop it on tool-less requests so strict
	// servers don't 400 on a dangling tool_choice.
	toolChoice := c.ToolChoice
	if len(tools) == 0 {
		toolChoice = nil
	}

	body := wireBody{
		Model:         model,
		Cwd:           c.Cwd,
		Stream:        true,
		StreamOptions: &streamOptions{IncludeUsage: true},
		Messages:      wireMsgs,
		Tools:         tools,
		Temperature:   c.Temperature,
		TopP:          c.TopP,
		MaxTokens:     maxTokens,
		CachePrompt:   c.CachePrompt,
		ToolChoice:    toolChoice,
		Reasoning:     c.Reasoning,
	}
	// provider.only is an OpenRouter field: never send it to a
	// non-OpenRouter host (strict OpenAI-compatible servers reject
	// unknown fields).
	if len(c.ProviderOnly) > 0 && isOpenRouterHost(c.BaseURL) {
		body.Provider = &orProvider{Only: append([]string(nil), c.ProviderOnly...)}
	}
	if proxyShape {
		metadata := map[string]string{}
		if c.ChatID != "" && !c.NoMemoryWrite {
			// Subagent clients (NoMemoryWrite=true) never send chat_id — they stay
			// outside the session's pending/confirmation mechanics (defence in depth
			// on top of NoMemoryWrite).
			metadata["chat_id"] = c.ChatID
		}
		if c.NoMemoryWrite {
			metadata["ilm-no-memory-write"] = "true"
		}
		if len(metadata) > 0 {
			body.Metadata = metadata
		}
	}
	// OpenRouter stickiness + compression-off (B1/B4). Gate: same host check as
	// appAttributionHeaders. Non-OpenRouter stays byte-identical.
	if isOpenRouterHost(c.BaseURL) {
		if c.ChatID != "" {
			body.SessionID = c.ChatID
		}
		// Add context-compression disabled; merge with any existing plugins
		// (none on this path today, but keep the rule for future callers).
		hasCompression := false
		for _, p := range body.Plugins {
			if p.ID == "context-compression" {
				hasCompression = true
				break
			}
		}
		if !hasCompression {
			body.Plugins = append(body.Plugins, orWirePlugin{ID: "context-compression", Enabled: false})
		}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return Message{}, err
	}

	// Pre-send byte guard: trim the largest tool results to fit within MaxRequestBytes
	// rather than letting an oversized request reach the proxy and get a 400.
	trimmedRequest := false
	if c.MaxRequestBytes > 0 && len(raw) > c.MaxRequestBytes {
		trimmedRequest = true
		trimmed := trimToolResults(messages, len(raw), c.MaxRequestBytes)
		if trimmed == nil {
			return Message{}, fmt.Errorf("%w: request %d B exceeds byte limit %d B and no large tool results to trim",
				ErrBackendFatal, len(raw), c.MaxRequestBytes)
		}
		// Recompute breakpoints on the trimmed slice (positions may have
		// changed — trim replaces content, not indices, but correctness
		// demands we recompute from the actual data we'll send).
		marked = map[int]bool{}
		if cacheOn {
			marked = computeCacheBreakpoints(trimmed)
		}
		wireMsgs, err = marshalWireMessages(trimmed, marked)
		if err != nil {
			return Message{}, err
		}
		body.Messages = wireMsgs
		raw, err = json.Marshal(body)
		if err != nil {
			return Message{}, err
		}
		if len(raw) > c.MaxRequestBytes {
			return Message{}, fmt.Errorf("%w: request %d B still exceeds byte limit %d B after trimming tool results",
				ErrBackendFatal, len(raw), c.MaxRequestBytes)
		}
	}

	// Data policy, applied right before the request is built: the exact
	// model as sent on the wire is the classification unit (an
	// openrouter/auto-routed call is classified by the requested id, which
	// is the id the user picked). With both switches off ApplyPolicy is a
	// pass-through and raw is used verbatim, so the wire bytes are identical
	// to the unguarded path. Applied AFTER the byte guard so the provider
	// fields are always present on the sent bytes.
	pol, effectiveBase := c.applyStreamPolicy(model, raw)
	if pol.EnforcementErr != nil {
		return Message{}, pol.EnforcementErr
	}
	raw = pol.Body

	// zdr auto with a learned no-ZDR model: send without the fields from the
	// start (same rule as Exec).
	zdr, _, _ := c.DataPolicy()
	if zdr == "auto" && pol.WithZDRFields && model != "" && c.hasNoZDR(model) {
		raw = withoutZDRFields(raw)
		pol.WithZDRFields = false
		c.recordDecision("sent without ZDR (not available)", model)
	}

	authName, authVal, authErr := c.resolveAuth(ctx)
	if authErr != nil {
		return Message{}, fmt.Errorf("%w: %w: %w", ErrPreStreamStatus, ErrBackendFatal, authErr)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, effectiveBase+"/v1/chat/completions", bytes.NewReader(raw))
	if err != nil {
		return Message{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if authVal != "" {
		req.Header.Set(authName, authVal)
	}
	if proxyShape {
		if c.NoMemoryWrite {
			req.Header.Set("X-Ilm-No-Memory-Write", "true")
		}
		if c.Backend != "" {
			req.Header.Set("X-Ilm-Backend", c.Backend)
		}
		if c.AuxModel != "" {
			req.Header.Set("X-Ilm-Aux-Model", c.AuxModel)
		}
	}

	// OpenRouter app attribution headers (openai-kind endpoints only).
	// nil = apply defaults for openrouter.ai hosts; non-nil = verbatim
	// (empty string opts the header out entirely).
	if !proxyShape {
		referer, title, categories := c.appAttributionHeaders()
		if referer != "" {
			req.Header.Set("HTTP-Referer", referer)
		}
		if title != "" {
			req.Header.Set("X-Title", title)
			// Newer prefixed form of the display-name header; carries the
			// same resolved value as X-Title so both conventions attribute
			// the app identically.
			req.Header.Set("X-OpenRouter-Title", title)
		}
		if categories != "" {
			req.Header.Set("X-OpenRouter-Categories", categories)
		}
	}

	// Provisional usage: the serialised request payload is a faithful proxy for
	// prompt occupancy and is known before the backend answers. Publishing an
	// estimate here lets the TUI's ctx meter move at the *start* of every inner
	// stream — mid-turn, as tool results grow the transcript — instead of only
	// when the trailing usage chunk lands. Exact=false marks it an estimate;
	// the authoritative figure overwrites it at stream end (SetUsage below).
	// Output fields are zeroed: this call's output is genuinely unknown yet.
	//
	// The estimate uses a learned tokens-per-byte ratio over the FULL payload
	// (including tool schemas — the backend's prompt_tokens counts them too),
	// falling back to ~4 bytes/token until an authoritative sample is learned
	// for this endpoint identity. Image turns never use the learned ratio:
	// vision tokens are counted by the provider under a completely different
	// accounting than base64 payload bytes, so either basis would be wrong.
	promptTok := estimatePromptTokens(len(raw), hasImages(messages), c.calibratedTokensPerByte())
	c.setUsageForRequest(UsageStat{InputTok: promptTok}, true)

	// Track TTFB for the latency display in the status line.
	requestStart := time.Now()
	var firstByteRecorded bool

	resp, err := c.HTTP.Do(req)

	// zdr auto: a 404 before any stream data retries once without the
	// provider fields, exactly like Exec. Any other status keeps the
	// original (fatal/retryable) classification below.
	if err == nil && resp.StatusCode == http.StatusNotFound && pol.WithZDRFields && zdr == "auto" {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		retryRaw := withoutZDRFields(raw)
		first := c.markNoZDR(model)
		c.recordDecision("sent without ZDR (not available)", model)
		if first {
			if hook := c.noZDRNoticeHook(); hook != nil {
				hook(model)
			}
		}
		req2, err2 := http.NewRequestWithContext(ctx, http.MethodPost, effectiveBase+"/v1/chat/completions", bytes.NewReader(retryRaw))
		if err2 != nil {
			return Message{}, err2
		}
		req2.Header.Set("Content-Type", "application/json")
		req2.Header.Set("Accept", "text/event-stream")
		if authVal != "" {
			req2.Header.Set(authName, authVal)
		}
		if proxyShape {
			if c.NoMemoryWrite {
				req2.Header.Set("X-Ilm-No-Memory-Write", "true")
			}
			if c.Backend != "" {
				req2.Header.Set("X-Ilm-Backend", c.Backend)
			}
			if c.AuxModel != "" {
				req2.Header.Set("X-Ilm-Aux-Model", c.AuxModel)
			}
		}
		if !proxyShape {
			referer, title, categories := c.appAttributionHeaders()
			if referer != "" {
				req2.Header.Set("HTTP-Referer", referer)
			}
			if title != "" {
				req2.Header.Set("X-Title", title)
				req2.Header.Set("X-OpenRouter-Title", title)
			}
			if categories != "" {
				req2.Header.Set("X-OpenRouter-Categories", categories)
			}
		}
		resp, err = c.HTTP.Do(req2)
	}
	if err != nil {
		// A cancelled context surfaces from Do as a wrapped ctx.Err() — the
		// user aborted before any response arrived. Never wrap it retryable:
		// the retry loop would re-issue a turn the user deliberately killed.
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return Message{}, ctx.Err()
		}
		// All other pre-response transport errors (timeout, reset, connection
		// refused) are retryable — wrap uniformly so the retry loop catches them.
		return Message{}, wrapStreamErr(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		ra := ParseRetryAfter(resp.Header.Get("Retry-After"))
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		msg := strings.TrimSpace(string(body))
		var err error
		if isFatalStatus(resp.StatusCode) {
			if IsPrivacyPolicyError(resp.StatusCode, msg) {
				diag.Printf("proxy: %s: %s\n", resp.Status, msg)
				err = fmt.Errorf("%w: %w: %s: %s", ErrPreStreamStatus, ErrBackendFatal, resp.Status, PrivacyPolicyMessage)
			} else {
				err = fmt.Errorf("%w: %w: %s: %s", ErrPreStreamStatus, ErrBackendFatal, resp.Status, msg)
			}
		} else {
			err = fmt.Errorf("%w: %w: %s: %s", ErrPreStreamStatus, ErrBackendStream, resp.Status, msg)
		}
		if ra > 0 {
			return Message{}, &RetryAfterError{Duration: ra, Err: err}
		}
		return Message{}, err
	}

	// Retrieval telemetry. X-Ilm-Retrieval=="attempted" is the sentinel that the
	// retriever ran; X-Ilm-Grounding carries the per-chunk titles and scores.
	attempted := resp.Header.Get("X-Ilm-Retrieval") == "attempted"
	entries, maxScore := parseGroundingHeader(resp.Header.Get("X-Ilm-Grounding"))
	c.SetGrounding(attempted, maxScore, entries)

	// Record which backend actually handled this request. Present on both
	// streaming and non-streaming responses; empty when the proxy doesn't send it.
	c.SetLastUsedBackend(strings.TrimSpace(resp.Header.Get("X-Ilm-Backend-Used")))

	var content strings.Builder
	acc := map[int]*ToolCall{}
	var order []int

	// Usage accumulation. usageSeen flips when the proxy emits a usage chunk;
	// reasoningChars feeds the length-based fallback when it does not.
	var usageSeen bool
	var usage UsageStat
	var reasoningChars int

	// Track finish_reason from the last chunk that carries it. Reasoning models
	// (e.g. kimi-k3) that exhaust their token budget on thinking send
	// finish_reason="length" with empty content — without this check, the model
	// appears to produce an empty response and the error is misdiagnosed.
	var finishReason string

	// sawDone records whether the stream's terminal [DONE] marker arrived.
	// Without it, a connection that closes cleanly mid-stream (EOF without a
	// transport error) is indistinguishable from a completed stream — the
	// truncated partial message would be returned as success.
	var sawDone bool

	// Bounded SSE line reader: a malformed/malicious stream sending a line
	// larger than maxSSELineSize is rejected with an error instead of
	// causing unbounded memory growth.
	const maxSSELineSize = 10 * 1024 * 1024 // 10 MB
	// Wrap the response body with an idle-deadline reader. If no bytes
	// arrive within StreamIdleTimeout, the reader returns a timeout error,
	// unblocking the scanner and feeding the existing retry loop.
	idleTimeout := c.StreamIdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = 120 * time.Second
	}
	bodyReader := newIdleReader(resp.Body, idleTimeout)
	defer bodyReader.Close()
	scanner := bufio.NewScanner(bodyReader)
	scanner.Buffer(make([]byte, 0, 64*1024), maxSSELineSize)
	var bytesRead int // approximate SSE bytes consumed, for error offsets
	var accumulatedBytes int
	maxBytes := c.effectiveMaxStreamBytes()
	for scanner.Scan() {
		s := strings.TrimRight(scanner.Text(), "\r")
		bytesRead += len(s) + 1 // +1 for the consumed newline
		if !strings.HasPrefix(s, "data:") {
			continue
		}
		data := strings.TrimSpace(s[len("data:"):])
		if data == "[DONE]" {
			sawDone = true
			break
		}
		if data == "" {
			// Empty data: frames are keepalives (some proxies send them to
			// hold the connection open during long generations). They carry
			// no payload — skip instead of failing JSON parsing.
			continue
		}
		// Record TTFB on the first real data chunk.
		if !firstByteRecorded {
			c.setLastLatencyMs(time.Since(requestStart).Milliseconds())
			firstByteRecorded = true
		}
		var chunk streamChunk
		if jerr := json.Unmarshal([]byte(data), &chunk); jerr != nil {
			// A malformed data chunk means the accumulated message is
			// incomplete: tool-call arguments arrive fragmented across chunks
			// and are concatenated — a lost fragment leaves a hole in the JSON
			// (or loses the tool name, which travels only in the first chunk
			// per index). Abort as retryable instead of returning corrupted
			// tool calls as success. Safe to fail unconditionally: only data:
			// lines reach this point (comments/keepalives/event lines are
			// skipped above) and [DONE] is handled before the parse.
			atomic.AddInt64(&c.malformedChunks, 1)
			diag.Printf("proxy: malformed SSE chunk at byte %d: %v — aborting stream\n", bytesRead, jerr)
			return Message{}, wrapStreamErr(fmt.Errorf("malformed SSE chunk at byte %d: %w", bytesRead, jerr))
		}
		// OpenRouter-style mid-stream error chunk: {"error": {...}}. Surface
		// its message instead of letting the stream fizzle into a generic
		// "ended without [DONE]" truncation error. Retryable: these are
		// typically provider-rate-limit or upstream failures.
		if chunk.Error != nil {
			return Message{}, wrapStreamErr(fmt.Errorf("backend sent mid-stream error: %s (code %v)", chunk.Error.Message, chunk.Error.Code))
		}
		// Usage may arrive on a trailing chunk whose Choices is empty, so
		// it is read independently of the delta below.
		if chunk.Usage != nil {
			usageSeen = true
			usage.InputTok = chunk.Usage.PromptTokens
			usage.OutputTok = chunk.Usage.CompletionTokens
			if d := chunk.Usage.CompletionTokensDetails; d != nil {
				usage.ReasoningTok = d.ReasoningTokens
			}
			if d := chunk.Usage.PromptTokensDetails; d != nil {
				usage.CachedTok = d.CachedTokens
			}
			usage.CacheWriteInPrompt = false
			usage.CacheWriteTok = chunk.Usage.CacheCreationInputTokens
			if usage.CacheWriteTok == 0 {
				if d := chunk.Usage.PromptTokensDetails; d != nil && d.CacheWriteTokens > 0 {
					usage.CacheWriteTok = d.CacheWriteTokens
					// InputTok stays the provider's prompt count; subset handling lives in config.ModelRateCost via the flag; top-level Anthropic field stays additive.
					usage.CacheWriteInPrompt = true
				}
			}
			if chunk.Usage.Cost != nil {
				usage.ProviderCostUSD = *chunk.Usage.Cost
				usage.HasProviderCost = true
			}
			if chunk.Usage.ServerToolUse != nil {
				usage.WebSearchRequests = int64(chunk.Usage.ServerToolUse.WebSearchRequests)
			}
		}
		if len(chunk.Choices) > 0 {
			choice := chunk.Choices[0]
			if choice.FinishReason != "" {
				finishReason = choice.FinishReason
			}
			d := choice.Delta
			if d.ReasoningContent != "" || d.Reasoning != "" {
				// Merge both reasoning fields — llama.cpp/DeepSeek use
				// "reasoning_content", OpenRouter uses "reasoning". A chunk
				// should carry one or the other, never both, but concatenating
				// is safe either way.
				rc := d.ReasoningContent
				if rc == "" {
					rc = d.Reasoning
				}
				accumulatedBytes += len(rc)
				if accumulatedBytes > maxBytes {
					if usageSeen {
						usage.Exact = true
						c.setUsageForRequest(usage, false)
					}
					return Message{}, fmt.Errorf("%w: stream response exceeded maximum aggregate size of %d bytes", ErrBackendFatal, maxBytes)
				}
				reasoningChars += len(rc)
				if reasoningSink != nil {
					reasoningSink(rc)
					// Reasoning is intentionally NOT written to content — it
					// must never appear in the Message or the Conv history.
				}
			}
			if d.Content != "" {
				accumulatedBytes += len(d.Content)
				if accumulatedBytes > maxBytes {
					if usageSeen {
						usage.Exact = true
						c.setUsageForRequest(usage, false)
					}
					return Message{}, fmt.Errorf("%w: stream response exceeded maximum aggregate size of %d bytes", ErrBackendFatal, maxBytes)
				}
				content.WriteString(d.Content)
				if sink != nil {
					sink(d.Content)
				}
			}
			for _, tc := range d.ToolCalls {
				accumulatedBytes += len(tc.ID) + len(tc.Function.Name) + len(tc.Function.Arguments)
				if accumulatedBytes > maxBytes {
					if usageSeen {
						usage.Exact = true
						c.setUsageForRequest(usage, false)
					}
					return Message{}, fmt.Errorf("%w: stream response exceeded maximum aggregate size of %d bytes", ErrBackendFatal, maxBytes)
				}
				e, ok := acc[tc.Index]
				if !ok {
					e = &ToolCall{Type: "function"}
					acc[tc.Index] = e
					order = append(order, tc.Index)
				}
				if tc.ID != "" {
					e.ID = tc.ID
				}
				if tc.Type != "" {
					e.Type = tc.Type
				}
				if tc.Function.Name != "" {
					e.Function.Name = tc.Function.Name
				}
				e.Function.Arguments += tc.Function.Arguments
			}
		}
	}
	if err := scanner.Err(); err != nil {
		// Cancellation can surface here as the read error itself (real
		// transports wrap context.Canceled; custom bodies return their own
		// teardown error). Classify via errors.Is against the context's own
		// error — accurate cause, no timing guess. A cancel that arrives
		// AFTER a genuine stream error leaves err unrelated to ctx.Err() and
		// the real error wins below (no masking).
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return Message{}, ctx.Err()
		}
		// The scanner error is NOT the context's error. Two cases:
		//  (a) a custom/non-standard body returned an opaque teardown error
		//      on cancel ("read on closed response body") — indistinguishable
		//      here from a genuine mid-stream read failure. Since the context
		//      IS done, cancellation is the more useful classification, and
		//      the cost of being wrong is nil: a stream whose connection
		//      died anyway has nothing accurate left to report.
		//  (b) a REAL stream error (oversize line, transport failure) with a
		//      live context — reported accurately.
		if ctx.Err() != nil {
			return Message{}, ctx.Err()
		}
		// bufio.ErrTooLong means a line exceeded maxSSELineSize — abort
		// the stream rather than allowing unbounded memory growth.
		return Message{}, wrapStreamErr(fmt.Errorf("SSE stream: %w", err))
	}

	// The loop exited without a scanner error. If the context was cancelled
	// (or hit its deadline), THAT is the cause — classify it as cancellation,
	// never as a retryable ErrBackendStream, so a deliberate user cancel is
	// never auto-retried. The cancel may surface as a clean EOF (!sawDone)
	// or at a stream boundary, both of which would otherwise misreport as
	// backend truncation.
	if ctx.Err() != nil {
		return Message{}, ctx.Err()
	}

	// A stream that ends without [DONE] was truncated: the connection closed
	// cleanly mid-generation (no transport error), so the loop above exited
	// normally with a partial message. Returning it as success would hand
	// corrupted tool-call arguments (or truncated content) to the caller —
	// fail as retryable instead. All OpenAI-compatible servers terminate
	// streams with data: [DONE].
	if !sawDone {
		return Message{}, wrapStreamErr(fmt.Errorf("SSE stream ended without [DONE] marker — response truncated after ~%d bytes", bytesRead))
	}

	// Check finish_reason: if the model hit the token limit ("length") and
	// produced no content (typical for reasoning models that exhaust the budget
	// on thinking), surface a clear, actionable error instead of returning an
	// empty message that triggers a generic "empty response" path downstream.
	// NOT retryable: resending the same request hits the same budget. The
	// empty case stays fatal — there is nothing to keep — while output that
	// did arrive (text, complete tool calls) is returned with
	// ErrTokenLimitPartial so the caller can ask for a continuation.
	if finishReason == "length" && content.Len() == 0 && len(order) == 0 {
		hint := "increase max_tokens for this endpoint in config.json (endpoints.<name>.max_tokens)"
		if c.TokenLimitHint != "" {
			hint = "increase the token limit for this request (" + c.TokenLimitHint + ")"
		}
		return Message{}, fmt.Errorf("%w: model hit token limit (finish_reason=length) — %s; /model only changes the model name, not the token budget",
			ErrTokenLimitEmpty, hint)
	}

	// Resolve usage: exact when the proxy reported a usage chunk, otherwise a
	// ~4-chars/token estimate over the request payload and streamed output,
	// marked inexact so the cost tracker downgrades it from modeled to approx.
	if usageSeen {
		usage.Exact = true
	} else {
		usage = UsageStat{
			InputTok:  ApproxTokens(len(raw)),
			OutputTok: ApproxTokens(content.Len() + reasoningChars),
		}
	}
	// Stream end: the authoritative usage (exact when the provider reported
	// it, otherwise the estimate-doc fallback computed above) is republished
	// under a fresh stamp, so the cost recorder's per-request stamp check
	// still fires while the usage itself is the final account.
	c.setUsageForRequest(usage, false)

	// Learn the tokens-per-byte calibration from authoritative usage so the
	// NEXT turn's provisional estimate converges on the real prompt_tokens
	// instead of the flat ~4 bytes/token guess. Only text-only, untrimmed,
	// reported-usage turns are eligible (images and trimmed payloads would
	// poison the ratio; estimates teach nothing).
	c.learnCalibration(usage, len(raw), messages, trimmedRequest)

	msg := Message{Role: "assistant"}
	if content.Len() > 0 {
		s := content.String()
		msg.Content = &s // non-nil only when text was actually streamed
	}
	// Content stays nil (→ "content":null) when the turn is tool-calls only,
	// matching the null llama-server emitted and preserving the KV-cache prefix.
	for _, i := range order {
		msg.ToolCalls = append(msg.ToolCalls, *acc[i])
	}

	// Token-budget exhaustion while tool calls were streaming: keep the
	// complete calls and the text, drop every call whose arguments were
	// cut, and return the partial message with ErrTokenLimitPartial. A cut
	// tool call never survives this filter, so it is never executed.
	// cutNames records tool calls dropped by the length filter below so
	// the ErrTokenLimitPartial return can name them.
	var cutNames []string
	if finishReason == "length" {
		kept := msg.ToolCalls[:0]
		for _, tc := range msg.ToolCalls {
			// An empty argument string is tolerated for zero-argument calls
			// in a normal finish, but under a length cut it cannot be told
			// apart from a call whose arguments never started: drop it.
			if strings.TrimSpace(tc.Function.Arguments) != "" && argsAreValidObject(tc.Function.Arguments) {
				kept = append(kept, tc)
			} else if tc.Function.Name != "" {
				cutNames = append(cutNames, tc.Function.Name)
			}
		}
		msg.ToolCalls = kept
	}

	// Final integrity check: defense in depth against any corruption path the
	// guards above missed (e.g. a provider that omits [DONE] after a complete
	// message, or backend-side generation glitches). Every tool call must have
	// a name (it travels only in the first chunk per index — its loss means a
	// lost chunk) and object-shaped JSON arguments (empty string is tolerated:
	// some models emit it for zero-argument tools). Note the explicit opening
	// brace: json.Unmarshal of "null" into a map SUCCEEDS (nil map), so a
	// bare Unmarshal check would wave through a truncated-to-"null" payload.
	// Tool handlers unmarshal arguments downstream, so anything invalid here
	// would surface there as a confusing per-tool error; failing the stream
	// lets the retry machinery resend the whole turn instead.
	for i := range msg.ToolCalls {
		tc := &msg.ToolCalls[i]
		if tc.Function.Name == "" {
			return Message{}, wrapStreamErr(fmt.Errorf("tool call %d arrived without a function name (lost stream chunk?)", i))
		}
		if !argsAreValidObject(tc.Function.Arguments) {
			return Message{}, wrapStreamErr(fmt.Errorf("tool call %q has invalid or non-object JSON arguments", tc.Function.Name))
		}
	}

	// Budget exhaustion with output to keep (text and/or complete tool
	// calls): the turn is incomplete but recoverable — return the partial
	// message with the marker so the caller can ask the model to continue
	// from where it stopped.
	if finishReason == "length" {
		if len(cutNames) > 0 {
			return msg, &TokenLimitPartialError{CutToolCalls: cutNames}
		}
		return msg, ErrTokenLimitPartial
	}
	return msg, nil
}

// argsAreValidObject reports whether s is empty (tolerated: some models emit
// it for zero-argument tools) or a valid JSON object.
func argsAreValidObject(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return true
	}
	if !strings.HasPrefix(s, "{") {
		return false
	}
	var obj map[string]json.RawMessage
	return json.Unmarshal([]byte(s), &obj) == nil
}

// trimToolResults replaces the content of the largest tool-role messages with
// stub strings until the estimated request size fits within maxBytes. Returns
// the modified message slice, or nil if there are no large tool results to trim.
// Tool results of the current (newest) turn are exempt.
//
// The size estimate is heuristic (subtracts content bytes, adds stub bytes)
// rather than re-marshalling each iteration; the caller re-marshals once after
// to verify the result fits.
func trimToolResults(msgs []Message, currentSize, maxBytes int) []Message {
	type entry struct{ idx, size int }
	var large []entry
	// The newest request number (Message.Turn) is the CURRENT turn: its tool
	// results are never trimmed. If they alone exceed the limit the caller gets
	// the loud error below rather than a request with stubbed current content.
	// Turn==0 everywhere (no stamps: subagents, tests) protects nothing.
	curTurn := 0
	for _, m := range msgs {
		curTurn = max(curTurn, m.Turn)
	}
	for i, m := range msgs {
		if curTurn > 0 && m.Turn == curTurn {
			continue
		}
		if m.Role == "tool" && m.Content != nil && len(*m.Content) > 200 {
			large = append(large, entry{i, len(*m.Content)})
		}
	}
	if len(large) == 0 {
		return nil
	}
	sort.Slice(large, func(a, b int) bool { return large[a].size > large[b].size })

	out := make([]Message, len(msgs))
	copy(out, msgs)
	cur := currentSize
	for _, e := range large {
		if cur <= maxBytes {
			break
		}
		// Preserve any embedded spill path (from CapToolResult, StubToolResult,
		// or SpillFullResult) so the model can recover the full content after
		// trimming. The marker format is "... at: PATH]" — extract it before
		// replacing the content.
		var stub string
		if path := extractSpillPath(*out[e.idx].Content); path != "" {
			stub = fmt.Sprintf("[pre-send trim — %d bytes — full content at: %s]", e.size, path)
		} else {
			stub = fmt.Sprintf("[pre-send trim — %d bytes — exceeded request byte limit; retrieve with read_file if needed]", e.size)
		}
		s := stub
		out[e.idx].Content = &s
		cur -= e.size - len(stub)
	}
	return out
}

// estimatePromptTokens converts a request payload byte count into a provisional
// prompt-token estimate. When the caller has learned a tokens-per-byte ratio
// for this endpoint identity, that ratio is used (it absorbs the systematic
// difference between JSON payload bytes and the backend's real prompt_tokens,
// including tool schemas, the chat template, and proxy-side injections). Before
// any sample is learned, falls back to ~4 bytes/token (ApproxTokens). Image
// turns always use the fallback: vision tokens follow provider image-token
// accounting, not a byte/char ratio, so a learned text ratio would be wrong.
func estimatePromptTokens(payloadBytes int, hasImages bool, learnedTokensPerByte float64) int64 {
	if payloadBytes <= 0 {
		return 0
	}
	if hasImages || learnedTokensPerByte <= 0 {
		return ApproxTokens(payloadBytes)
	}
	tok := int64(float64(payloadBytes) * learnedTokensPerByte)
	if tok < 1 {
		return 1
	}
	return tok
}

// hasImages reports whether any message carries a vision image (the wire body
// then inlines base64 data URIs, whose bytes must not feed the text-token ratio).
func hasImages(messages []Message) bool {
	for _, m := range messages {
		if len(m.Images) > 0 {
			return true
		}
	}
	return false
}

// usageCalibration accumulates tokens-per-byte evidence for one endpoint
// identity. The ratio is totalTokens/totalBytes — a cumulative mean, so a
// single small or atypical turn cannot dominate (it only shifts the mean
// proportionally to its size). Sampling guards reject images, trimmed
// payloads, and unreported usage before any accumulation happens.
type usageCalibration struct {
	TotalBytes  int64
	TotalTokens int64
}

// calibrationKey identities an effective endpoint/tokenizer. BaseURL captures
// the server, Kind the request shape, and Model+Backend the tokenizer in use —
// changing any of them (via /model, /backend, or an endpoint switch) yields a
// fresh key, so a ratio learned under one tokenizer is never reused for another.
func calibrationKey(baseURL, kind, model, backend string) string {
	return kind + "\x00" + baseURL + "\x00" + model + "\x00" + backend
}

// calibrationKeyFor derives the calibration key from the client's current
// effective identity, mirroring Stream's model selection: OpenAI-kind endpoints
// send ConfiguredModel on the wire (c.Model is ignored), while the proxy kind
// sends c.Model. Both the estimate and the learn paths must use this same
// canonical identity so a ratio is filed and read under the tokenizer actually
// in use.
func (c *Client) calibrationKeyFor() string {
	model := c.Model
	if (c.Kind == KindOpenAI || c.Kind == KindGoogle) && c.ConfiguredModel != "" {
		model = c.ConfiguredModel
	}
	return calibrationKey(c.BaseURL, c.Kind, model, c.Backend)
}

// calibratedTokensPerByte returns the learned tokens-per-byte ratio for the
// client's current effective endpoint identity, or 0 when no sample is stored
// (callers fall back to the ~4 bytes/token default).
func (c *Client) calibratedTokensPerByte() float64 {
	key := c.calibrationKeyFor()
	c.calibMu.Lock()
	defer c.calibMu.Unlock()
	if c.calibration == nil {
		return 0
	}
	cal := c.calibration[key]
	if cal == nil || cal.TotalBytes <= 0 || cal.TotalTokens <= 0 {
		return 0
	}
	return float64(cal.TotalTokens) / float64(cal.TotalBytes)
}

// learnCalibration folds one authoritative usage sample into the calibration
// store. It is deliberately conservative: only Exact usage with a positive
// prompt count is evidence, and image-bearing or pre-send-trimmed requests are
// skipped because their payload bytes are not representative of prompt tokens.
func (c *Client) learnCalibration(u UsageStat, payloadBytes int, messages []Message, trimmed bool) {
	if !u.Exact || u.InputTok <= 0 || payloadBytes <= 0 {
		return
	}
	if hasImages(messages) || trimmed {
		return
	}
	key := c.calibrationKeyFor()
	c.calibMu.Lock()
	defer c.calibMu.Unlock()
	if c.calibration == nil {
		c.calibration = make(map[string]*usageCalibration)
	}
	cal := c.calibration[key]
	if cal == nil {
		cal = &usageCalibration{}
		c.calibration[key] = cal
	}
	cal.TotalBytes += int64(payloadBytes)
	cal.TotalTokens += u.InputTok
}

// extractSpillPath returns the disk path embedded in a tool result's trailing
// "… at: PATH]" note, or "". This mirrors tools.ExtractSpillPath — duplicated
// here to avoid a circular import (tools imports proxy). Matches only when a
// known marker prefix sits inside the final bracketed segment of the string
// to prevent false positives from file content.
func extractSpillPath(content string) string {
	trimmed := strings.TrimRight(content, " \t\r\n")
	if !strings.HasSuffix(trimmed, "]") {
		return ""
	}
	closeIdx := len(trimmed) - 1
	openIdx := strings.LastIndex(trimmed[:closeIdx], "[")
	if openIdx < 0 {
		return ""
	}
	segment := trimmed[openIdx+1 : closeIdx]

	knownPrefixes := []string{
		"full content at: ",
		"budget — ",
		"+",
		"evicted — ",
		"pre-send trim — ",
		"subagent summary at: ",
	}
	matched := false
	for _, p := range knownPrefixes {
		if strings.HasPrefix(segment, p) {
			matched = true
			break
		}
	}
	if !matched {
		return ""
	}

	atIdx := strings.LastIndex(segment, " at: ")
	if atIdx < 0 {
		return ""
	}
	path := segment[atIdx+len(" at: "):]
	if path == "" {
		return ""
	}
	return path
}

// idleReader wraps an io.ReadCloser and returns a timeout error if no bytes
// are read within the idle timeout. Each successful Read resets the deadline.
// This catches mid-stream stalls where the upstream connection is alive but
// silent (no data flowing) — ResponseHeaderTimeout only covers the first
// response byte, not idle gaps during streaming.
//
// The timer fires in a goroutine; on timeout it closes the underlying body,
// which unblocks any in-progress Read with a read-on-closed-body error. The
// error is wrapped as ErrBackendStream so the retry loop in resilience.go
// handles it like any other transient failure.
type idleReader struct {
	src     io.ReadCloser
	timeout time.Duration
	timer   *time.Timer
	mu      sync.Mutex
	closed  bool
	gen     uint64
}

// idleTimeoutErr is returned by idleReader.Read when the idle deadline fires.
type idleTimeoutErr struct{ d time.Duration }

func (e *idleTimeoutErr) Error() string {
	return fmt.Sprintf("SSE stream idle for %s — upstream stall", e.d)
}

func (e *idleTimeoutErr) Unwrap() error { return ErrBackendStream }

func newIdleReader(src io.ReadCloser, timeout time.Duration) *idleReader {
	r := &idleReader{src: src, timeout: timeout}
	r.resetTimer()
	return r
}

func (r *idleReader) resetTimer() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	if r.timer != nil {
		r.timer.Stop()
	}
	r.gen++
	myGen := r.gen
	r.timer = time.AfterFunc(r.timeout, func() {
		r.mu.Lock()
		if r.closed || r.gen != myGen {
			r.mu.Unlock()
			return
		}
		r.closed = true
		r.mu.Unlock()
		_ = r.src.Close() // unblock any in-progress Read
	})
}

func (r *idleReader) Read(p []byte) (int, error) {
	n, err := r.src.Read(p)
	if n > 0 {
		r.resetTimer() // got bytes — reset the idle deadline
	}
	if err != nil {
		// If the body was closed by our timer, classify as a stall.
		r.mu.Lock()
		closed := r.closed
		r.mu.Unlock()
		if closed {
			return n, &idleTimeoutErr{d: r.timeout}
		}
	}
	return n, err
}

func (r *idleReader) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	if r.timer != nil {
		r.timer.Stop()
	}
	r.mu.Unlock()
	return r.src.Close()
}
