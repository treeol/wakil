package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/treeol/wakil/internal/browser"
	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/diag"
	"github.com/treeol/wakil/internal/lsp"
	"github.com/treeol/wakil/internal/proxy"
	"github.com/treeol/wakil/internal/safe"
	wtools "github.com/treeol/wakil/internal/tools"

	gosdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// mcpNS is the separator between server name and tool name in the OpenAI tool
// name field: "{server}__{tool}". Double underscore is unlikely in real names.
const mcpNS = "__"

// MCP lifecycle events for the context-modules registry. The manager notifies
// a consumer (the App's late-module announcer) after a server's status
// changes; the consumer reconciles the registry. Events are recorded under
// the manager lock and flushed on the agent goroutine — never from the
// background connect goroutine — so Conv is only appended from one place.
type mcpLifecycleEvent struct {
	name string
	kind string // "connected" | "failed" | "closed" | "tools-changed"
}

// mcpLifecycleHandler records lifecycle events for later flushing. It never
// touches the registry or Conv while the manager lock is held.
type mcpLifecycleHandler func(ev mcpLifecycleEvent)

// lifecyclePtr is the one atomic the manager may read from background
// connect goroutines and write from BuildApp with no lock involved: the
// App registers its consumer from BuildApp while NewMCPManager's connects
// are already in flight.
type lifecyclePtr struct {
	atomic.Pointer[mcpLifecycleHandler]
}

// mcpSession is the subset of *gosdkmcp.ClientSession that MCPManager uses.
// It exists so tests can inject fake sessions without spawning real MCP
// server processes. The concrete SDK type satisfies it (compile-time assert
// below); production behavior is unchanged.
type mcpSession interface {
	CallTool(ctx context.Context, params *gosdkmcp.CallToolParams) (*gosdkmcp.CallToolResult, error)
	Close() error
}

var _ mcpSession = (*gosdkmcp.ClientSession)(nil)

// MCPServer is one connected (or failed) MCP server.
type MCPServer struct {
	Cfg     config.MCPServerConfig
	Session mcpSession
	Tools   []*gosdkmcp.Tool // tools listed at connect time
	Status  string           // "connecting" | "connected" | "failed" | "closed"
	Err     error

	// readyCh/readyMu implement per-connection readiness. readyCh is closed
	// when the CURRENT connect attempt finishes (success, failure, or
	// shutdown); a fresh channel is installed at the start of every connect
	// (initial and Reconnect), so a call during a reconnect waits for that
	// reconnect rather than seeing a stale closed channel. waitReady blocks on
	// the current channel only. Guarded by readyMu.
	readyCh chan struct{}
	readyMu sync.Mutex

	// handle is the active per-session handle (guarded by manager mu for
	// publish/detach; the handle itself is immutable). Session is kept
	// populated for backward compatibility with tests that inspect/set it.
	handle *mcpSessionHandle

	// reconnectMu serializes concurrent Reconnect calls for the same server,
	// preventing overlapping connect attempts that would leak sessions.
	reconnectMu sync.Mutex
}

// mcpSessionHandle wraps one session so Close is idempotent via sync.Once,
// allowing Reconnect/Close to close asynchronously without racing CallTool.
type mcpSessionHandle struct {
	session   mcpSession
	ctx       context.Context
	cancel    context.CancelFunc
	closeOnce sync.Once
}

func newMCPSessionHandle(s mcpSession) *mcpSessionHandle {
	ctx, cancel := context.WithCancel(context.Background())
	return &mcpSessionHandle{session: s, ctx: ctx, cancel: cancel}
}

func (h *mcpSessionHandle) closeSession() {
	if h == nil {
		return
	}
	h.closeOnce.Do(func() {
		if h.cancel != nil {
			h.cancel()
		}
		if h.session != nil {
			_ = h.session.Close()
		}
	})
}

// activeHandleLocked must be called under m.mu.RLock() or m.mu.Lock(). It
// never allocates a handle: handles are cached by ensureHandleLocked under
// m.mu.Lock() (Reconnect/Close and publish paths), so a handle handed to
// CallTool is the same instance Close will cancel.
func (s *MCPServer) activeHandleLocked() *mcpSessionHandle {
	return s.handle
}

// ensureHandleLocked must be called under m.mu.Lock(). It caches a handle
// for a Session that was installed without one (e.g. hand-constructed test
// servers) so subsequent close/cancel wiring applies to the same handle.
func (s *MCPServer) ensureHandleLocked() *mcpSessionHandle {
	if s.handle == nil && s.Session != nil {
		s.handle = newMCPSessionHandle(s.Session)
	}
	return s.handle
}

// closeDrainTimeout bounds how long Close waits for wedged session closes.
const closeDrainTimeout = 5 * time.Second

// MCPManager owns all MCP server connections for the lifetime of the App that
// built it. Each stdio server is a child process, so Close is mandatory for
// every owner: the daemon releases it via CloseResources, and the TUI's
// wiringFacade.Close releases it on close/rotation. Skipping Close orphans the
// child process.
type MCPManager struct {
	mu        sync.RWMutex
	servers   []*MCPServer
	closingWg sync.WaitGroup
	// connectFn performs the actual connect+ListTools for a server. Defaults
	// to m.connect; tests override it to inject fake sessions. Reconnect and
	// NewMCPManager both route through it. Nil-safe: falls back to m.connect
	// so hand-constructed managers (tests) don't nil-panic.
	connectFn func(ctx context.Context, srv *MCPServer) error
	// lifecycle emits server status changes (connect/failed/closed) to the
	// registered handler after the manager lock is released, so a slow
	// consumer can never block the connect goroutine. nil = no consumer.
	lifecycle lifecyclePtr
}

// emitLifecycle notifies the registered handler, if any. Called with no
// manager lock held; the handler pointer is read through an atomic so the
// registration write in BuildApp cannot race the background connect
// goroutines' reads.
func (m *MCPManager) emitLifecycle(ev mcpLifecycleEvent) {
	if fn := m.lifecycle.Load(); fn != nil {
		(*fn)(ev)
	}
}

// SetLifecycleHandler registers the lifecycle consumer. Must be called once
// at App construction, before any connect event the consumer cares about —
// a connect that completes before registration is covered by the reconcile
// pass (refreshMCPModules), which is idempotent.
func (m *MCPManager) SetLifecycleHandler(fn mcpLifecycleHandler) {
	m.lifecycle.Store(&fn)
}

// currentReady returns the current readiness channel, or nil if none.
func (s *MCPServer) currentReady() chan struct{} {
	s.readyMu.Lock()
	defer s.readyMu.Unlock()
	return s.readyCh
}

// replaceReady installs a fresh readiness channel for a new connect attempt and
// returns it, closing any prior channel (releasing waiters on the superseded
// attempt so they re-check and wait on the new one).
func (s *MCPServer) replaceReady() chan struct{} {
	ch := make(chan struct{})
	s.readyMu.Lock()
	old := s.readyCh
	s.readyCh = ch
	s.readyMu.Unlock()
	if old != nil {
		safeCloseChan(old)
	}
	return ch
}

// finishReady closes the channel belonging to one connect attempt. If it is
// still the current channel it is cleared first, so a later CallTool sees nil
// (not connecting) rather than a closed channel. Closing the attempt's OWN
// channel (not "whatever is current") means a superseded attempt still releases
// its waiters.
func (s *MCPServer) finishReady(ch chan struct{}) {
	s.readyMu.Lock()
	if s.readyCh == ch {
		s.readyCh = nil
	}
	s.readyMu.Unlock()
	safeCloseChan(ch)
}

// signalReady closes the CURRENT channel and clears it (close/shutdown path).
func (s *MCPServer) signalReady() {
	s.readyMu.Lock()
	ch := s.readyCh
	s.readyCh = nil
	s.readyMu.Unlock()
	if ch != nil {
		safeCloseChan(ch)
	}
}

// safeCloseChan closes ch unless it is already closed (idempotent).
func safeCloseChan(ch chan struct{}) {
	select {
	case <-ch:
		// already closed
	default:
		close(ch)
	}
}

// connectOrDefault returns m.connectFn, defaulting to m.connect when unset.
func (m *MCPManager) connectOrDefault() func(ctx context.Context, srv *MCPServer) error {
	if m.connectFn != nil {
		return m.connectFn
	}
	return m.connect
}

// NewMCPManager connects to every configured MCP server. Failures are
// recorded per-server; they never crash wakil.
//
// Connections run in the BACKGROUND, concurrently, so startup and the first
// prompt are not blocked on a slow or unreachable server (a stdio spawn or an
// HTTP connect can take up to 30s each). Each server starts in "connecting";
// its ready channel closes when its connect finishes, and readers that need
// the server (CallTool, /mcp) wait on that channel only for the server they
// touch. Tools become visible to the model as each server connects
// (OpenAITools reads live Status/Tools under the manager lock each turn — see
// App.toolsForTurn).
//
// The caller must Close the manager to stop servers that are still connecting;
// Close marks them "closed" and a late successful connect is discarded.
func NewMCPManager(ctx context.Context, cfgs []config.MCPServerConfig) *MCPManager {
	m := &MCPManager{}
	m.connectFn = m.connect
	for _, cfg := range cfgs {
		srv := &MCPServer{Cfg: cfg, Status: "connecting"}
		ch := srv.replaceReady()
		m.servers = append(m.servers, srv)
		safe.Go("mcp-connect", func() {
			// Serialize with Reconnect (same per-server lock): the initial
			// connect and a user-triggered /mcp reconnect must not race, or
			// whichever finishes second clobbers/leaks the other's session.
			srv.reconnectMu.Lock()
			defer srv.reconnectMu.Unlock()
			// Connect into a TEMP server: connect() mutates the *MCPServer it
			// is given, and readers (OpenAITools, CallTool, Servers) run
			// concurrently once the manager is published. Publishing under
			// m.mu.Lock keeps every read under RLock race-free, exactly like
			// Reconnect's temp-server pattern.
			tmp := &MCPServer{Cfg: cfg, Status: "connecting"}
			err := m.connectOrDefault()(ctx, tmp)
			m.mu.Lock()
			if srv.Status == "closed" {
				// Close, or a Reconnect that already published, took over:
				// discard this session.
				if tmp.Session != nil {
					_ = tmp.Session.Close()
				}
				m.mu.Unlock()
				srv.finishReady(ch)
				return
			}
			// A Reconnect superseded this attempt (new channel installed):
			// don't overwrite its status or leave a stale session.
			if srv.currentReady() != ch {
				if tmp.Session != nil {
					_ = tmp.Session.Close()
				}
				m.mu.Unlock()
				srv.finishReady(ch)
				return
			}
			if err != nil {
				srv.Status = "failed"
				srv.Err = err
				name := srv.Cfg.Name
				m.mu.Unlock()
				srv.finishReady(ch)
				m.emitLifecycle(mcpLifecycleEvent{name: name, kind: "failed"})
				return
			}
			srv.Session = tmp.Session
			if tmp.Session != nil {
				srv.handle = newMCPSessionHandle(tmp.Session)
			}
			srv.Tools = tmp.Tools
			srv.Status = tmp.Status
			if srv.Status == "" {
				srv.Status = "connected"
			}
			srv.Err = nil
			name := srv.Cfg.Name
			m.mu.Unlock()
			srv.finishReady(ch)
			m.emitLifecycle(mcpLifecycleEvent{name: name, kind: "connected"})
		})
	}
	return m
}

func (m *MCPManager) connect(ctx context.Context, srv *MCPServer) error {
	impl := &gosdkmcp.Implementation{Name: "wakil", Version: "v0.1"}
	client := gosdkmcp.NewClient(impl, nil)

	tctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	transport, err := buildTransport(srv.Cfg)
	if err != nil {
		return fmt.Errorf("build transport: %w", err)
	}

	session, err := client.Connect(tctx, transport, nil)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}

	tools, err := listAllTools(tctx, session.ListTools)
	if err != nil {
		session.Close()
		return fmt.Errorf("list tools: %w", err)
	}

	srv.Session = session
	srv.handle = newMCPSessionHandle(session)
	srv.Tools = tools
	srv.Status = "connected"
	return nil
}

const maxListToolsPages = 32

func listAllTools(ctx context.Context, listFn func(context.Context, *gosdkmcp.ListToolsParams) (*gosdkmcp.ListToolsResult, error)) ([]*gosdkmcp.Tool, error) {
	var all []*gosdkmcp.Tool
	seenTools := map[string]bool{}
	seenCursors := map[string]bool{}
	cursor := ""
	for page := 0; page < maxListToolsPages; page++ {
		res, err := listFn(ctx, &gosdkmcp.ListToolsParams{Cursor: cursor})
		if err != nil {
			return nil, err
		}
		if res == nil {
			break
		}
		for _, tool := range res.Tools {
			if tool == nil || seenTools[tool.Name] {
				continue
			}
			seenTools[tool.Name] = true
			all = append(all, tool)
		}
		next := res.NextCursor
		if next == "" {
			break
		}
		if next == cursor || seenCursors[next] {
			diag.Printf("mcp: ListTools returned duplicate/repeating cursor %q; stopping pagination", next)
			break
		}
		seenCursors[next] = true
		cursor = next
		if page == maxListToolsPages-1 {
			diag.Printf("mcp: ListTools pagination exceeded %d pages; stopping", maxListToolsPages)
		}
	}
	return all, nil
}

// stdioMinimalEnvKeys is the minimal safe base environment inherited by stdio
// MCP servers when InheritEnv is explicitly false.
var stdioMinimalEnvKeys = map[string]bool{
	"PATH":           true,
	"HOME":           true,
	"USER":           true,
	"LOGNAME":        true,
	"TMPDIR":         true,
	"LANG":           true,
	"LC_ALL":         true,
	"LC_CTYPE":       true,
	"TERM":           true,
	"XDG_CACHE_HOME": true,
}

// buildStdioEnv constructs the child environment for a stdio MCP server.
// InheritEnv defaults to true when nil. When false, only stdioMinimalEnvKeys
// are carried from hostEnv. EnvDenylist strips matching inherited keys (exact
// names or filepath.Match globs) before explicit cfg.Env overrides are applied
// so explicit server-configured env vars always win.
func buildStdioEnv(cfg config.MCPServerConfig, hostEnv []string) []string {
	inherit := cfg.InheritEnv == nil || *cfg.InheritEnv
	out := make([]string, 0, len(hostEnv)+len(cfg.Env))
	for _, entry := range hostEnv {
		k, _, ok := strings.Cut(entry, "=")
		if !ok || k == "" {
			continue
		}
		if !inherit && !stdioMinimalEnvKeys[k] {
			continue
		}
		if matchesEnvDenylist(k, cfg.EnvDenylist) {
			continue
		}
		if _, overridden := cfg.Env[k]; overridden {
			continue
		}
		out = append(out, entry)
	}
	if len(cfg.Env) > 0 {
		keys := make([]string, 0, len(cfg.Env))
		for k := range cfg.Env {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			out = append(out, k+"="+cfg.Env[k])
		}
	}
	return out
}

func matchesEnvDenylist(key string, patterns []string) bool {
	for _, pat := range patterns {
		if matched, err := filepath.Match(pat, key); err == nil && matched {
			return true
		}
	}
	return false
}

func buildTransport(cfg config.MCPServerConfig) (gosdkmcp.Transport, error) {
	switch cfg.Transport {
	case "stdio":
		if cfg.Command == "" {
			return nil, fmt.Errorf("stdio transport requires command")
		}
		cmd := exec.Command(cfg.Command, cfg.Args...)
		cmd.Env = buildStdioEnv(cfg, os.Environ())
		return &gosdkmcp.CommandTransport{Command: cmd}, nil
	case "http", "https":
		httpClient := &http.Client{Timeout: 60 * time.Second}
		if len(cfg.Headers) > 0 {
			base := httpClient.Transport
			if base == nil {
				base = http.DefaultTransport
			}
			// Host-gate the headers: http.Client follows redirects
			// hop by hop, and a RoundTripper wrapper re-applies
			// headers on every hop — a redirect to a different
			// host or a different scheme would otherwise receive
			// the credentials.
			host, scheme := "", ""
			if u, err := url.Parse(cfg.URL); err == nil {
				host, scheme = u.Host, u.Scheme
			}
			httpClient.Transport = &headerInjectingTransport{
				base:    base,
				headers: cfg.Headers,
				host:    host,
				scheme:  scheme,
			}
		}
		return &gosdkmcp.StreamableClientTransport{
			Endpoint:             cfg.URL,
			HTTPClient:           httpClient,
			DisableStandaloneSSE: true,
		}, nil
	default:
		return nil, fmt.Errorf("unknown transport %q (want stdio|http)", cfg.Transport)
	}
}

// headerInjectingTransport wraps an http.RoundTripper and adds static headers
// to every outgoing request. It carries per-server Authorization/api-key
// headers for HTTP MCP servers that go-sdk's StreamableClientTransport does
// not expose directly (its only hook is an OAuthHandler). User config wins:
// the headers are set on the cloned request, overriding any same-named
// header the SDK set.
//
// Credentials are injected only for requests whose URL is the configured
// endpoint itself: same host AND same scheme. A same-host redirect to a
// different scheme (https→http) does not get them — a host-only check
// would leak them over plaintext.
type headerInjectingTransport struct {
	base    http.RoundTripper
	headers map[string]string
	host    string // apply headers only to this host ("" = any)
	scheme  string // apply headers only to this scheme ("" = any)
}

func (t *headerInjectingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	clone := req.Clone(req.Context())
	if clone.Header == nil {
		clone.Header = make(http.Header)
	}
	if t.host != "" && !strings.EqualFold(req.URL.Host, t.host) {
		// A redirect hopped to a different host: do not send the
		// configured credentials there.
		return base.RoundTrip(clone)
	}
	if t.scheme != "" && !strings.EqualFold(req.URL.Scheme, t.scheme) {
		// A redirect hopped to a different scheme (e.g. https→http):
		// do not send the configured credentials there.
		return base.RoundTrip(clone)
	}
	for k, v := range t.headers {
		clone.Header.Set(k, v)
	}
	return base.RoundTrip(clone)
}

// Servers returns the live server pointers (safe to copy the slice, NOT to
// read fields off the entries without the manager lock — background connects
// mutate Status/Tools/Err under m.mu). Prefer SnapshotServers for display.
func (m *MCPManager) Servers() []*MCPServer {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*MCPServer, len(m.servers))
	copy(out, m.servers)
	return out
}

// MCPServerSnapshot is a race-free copy of one server's display state, taken
// under the manager lock. Callers that render server status (the /mcp listing,
// the info panel) must use SnapshotServers rather than reading fields off the
// *MCPServer returned by Servers — background connects mutate Status/Tools/Err
// under m.mu, so an unlocked field read is a data race.
type MCPServerSnapshot struct {
	Name   string
	Status string
	Err    error
	Tools  []*gosdkmcp.Tool
}

// SnapshotServers returns a race-free copy of every server's display state.
func (m *MCPManager) SnapshotServers() []MCPServerSnapshot {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]MCPServerSnapshot, 0, len(m.servers))
	for _, s := range m.servers {
		out = append(out, MCPServerSnapshot{
			Name:   s.Cfg.Name,
			Status: s.Status,
			Err:    s.Err,
			Tools:  s.Tools,
		})
	}
	return out
}

// OpenAITools returns all MCP tools converted to OpenAI function-tool format,
// namespaced as "{server}__{tool}".
func (m *MCPManager) OpenAITools() []proxy.Tool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var tools []proxy.Tool
	for _, srv := range m.servers {
		if srv.Status != "connected" {
			continue
		}
		for _, t := range srv.Tools {
			tools = append(tools, MCPToolToOpenAI(srv.Cfg.Name, t))
		}
	}
	// Sort by name for cache-prefix stability.
	return SortToolsByName(tools)
}

// OpenAIToolsForServers returns MCP tools only from servers in the allowlist,
// converted to OpenAI function-tool format. Servers not in the allowlist are
// excluded entirely — the model never sees their tools. This is the security
// boundary for subagent MCP access: the user explicitly opts in each server
// by name via SubagentMCPServers in config. An empty allowlist yields no tools.
func (m *MCPManager) OpenAIToolsForServers(allowed map[string]bool) []proxy.Tool {
	if len(allowed) == 0 {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var tools []proxy.Tool
	for _, srv := range m.servers {
		if srv.Status != "connected" {
			continue
		}
		if !allowed[srv.Cfg.Name] {
			continue
		}
		for _, t := range srv.Tools {
			tools = append(tools, MCPToolToOpenAI(srv.Cfg.Name, t))
		}
	}
	// Sort by name for cache-prefix stability.
	return SortToolsByName(tools)
}

// MCP tool gating — read-allowlist with write-veto (policy decision
// 2026-07-19, Trello nAoZenva). History: the original write-keyword
// blacklist defaulted UNKNOWN tools to READ, so "drop_database" or
// "execute_command" auto-executed under AllowReads — a mutating call riding
// a consent the user gave for reads (L2). Under the allowlist, a
// misclassified READ tool costs one prompt; a misclassified WRITE tool can
// no longer auto-execute. Name heuristics remain friction, not a security
// boundary — but now they fail safe.
//
// mcpReadKeywords / mcpWriteKeywords are matched against WHOLE name segments
// (see IsMCPReadTool). A write segment vetoes a read segment, so
// "get_and_delete" confirms while "get_user" skips.
var mcpReadKeywords = []string{
	"search", "list", "get", "fetch", "query", "read", "resolve",
	"find", "show", "describe", "lookup", "check", "view", "inspect",
}

var mcpWriteKeywords = []string{
	"write", "create", "update", "delete", "remove", "insert",
	"put", "post", "set", "edit", "modify", "push", "send", "publish",
	"drop", "run", "execute", "truncate", "kill", "format", "apply",
	"submit", "upsert", "disable", "enable", "forget", "reset",
}

// isMCPReadTool returns true when a tool name looks read-only. Matching is
// word-boundary based: the name is lowercased and split on non-alphanumerics
// (underscores, hyphens, dots); any WRITE segment vetoes, otherwise one READ
// segment suffices — so "read_file" and "get-user" match, but
// "readonly_mode_disable", "get_and_delete", "checkpoint_create", and
// "spreadsheet_update" do not. Unknown names default to WRITE (confirm) —
// the AllowReads consent means reads, so a name must earn the skip, not
// inherit it.
func IsMCPReadTool(name string) bool {
	lower := strings.ToLower(name)
	segs := strings.FieldsFunc(lower, func(r rune) bool {
		return r < 'a' || r > 'z'
	})
	isRead := false
	for _, s := range segs {
		for _, kw := range mcpWriteKeywords {
			if s == kw {
				return false // write segment vetoes immediately
			}
		}
		for _, kw := range mcpReadKeywords {
			if s == kw {
				isRead = true
			}
		}
	}
	return isRead
}

// CallTool routes a namespaced tool call to the owning server, gates it,
// and returns the result string. allowReads mirrors App.AllowReads: when true,
// read-only MCP tools skip the confirm prompt automatically.
func (m *MCPManager) CallTool(ctx context.Context, name string, argsJSON string, confirm Confirmer, allowReads bool) string {
	serverName, toolName, ok := strings.Cut(name, mcpNS)
	if !ok {
		return fmt.Sprintf("ERROR: not an MCP tool name %q", name)
	}
	isRead := IsMCPReadTool(toolName)

	// Phase 1: brief read lock to find the server. We don't hold the session
	// lock yet — the confirm prompt may block indefinitely on user input, and
	// we don't want to block Reconnect.
	m.mu.RLock()
	var srv *MCPServer
	for _, s := range m.servers {
		if s.Cfg.Name == serverName {
			srv = s
			break
		}
	}
	m.mu.RUnlock()

	if srv == nil {
		return fmt.Sprintf("ERROR: no MCP server named %q", serverName)
	}

	// A server still connecting holds this tool call only for ITSELF: wait on
	// its CURRENT connect attempt's ready signal, never on the others. Because
	// Reconnect installs a fresh channel while connecting, a call during a
	// reconnect waits for that reconnect. Bounded by the call ctx (turn
	// cancellation) and by the connect's own 30s timeout.
	for {
		ch := srv.currentReady()
		if ch == nil {
			break // not connecting: check status below
		}
		select {
		case <-ch:
			// This attempt finished; loop to re-check (a new attempt may have
			// started a fresh channel).
			continue
		case <-ctx.Done():
			return fmt.Sprintf("ERROR: MCP server %q still connecting: %v", serverName, ctx.Err())
		}
	}

	m.mu.RLock()
	status, srvErrStr := srv.Status, ""
	if srv.Err != nil {
		srvErrStr = srv.Err.Error()
	}
	m.mu.RUnlock()
	if status != "connected" {
		return fmt.Sprintf("ERROR: MCP server %q is %s: %s", serverName, status, srvErrStr)
	}

	// Confirmation gate — no locks held, so Reconnect can proceed while
	// the user is at the prompt.
	if !(isRead && allowReads) {
		detail := fmt.Sprintf("server: %s\ntool:   %s\nargs:   %s", serverName, toolName, PrettyArgs(argsJSON))
		if !confirm(name, fmt.Sprintf("Call MCP tool %s?", toolName), detail, isRead) {
			return "[declined by user]"
		}
	}

	var arguments any
	if argsJSON != "" && argsJSON != "{}" {
		if err := json.Unmarshal([]byte(argsJSON), &arguments); err != nil {
			// Reject invalid args instead of falling back to a raw string.
			// A raw string bypasses schema validation and may cause the MCP
			// server to interpret the input unpredictably.
			return fmt.Sprintf("ERROR: MCP tool %q: invalid arguments JSON: %v", toolName, err)
		}
		// MCP tool arguments must be a JSON object (map). A bare string,
		// number, or array is not a valid tool call — reject it.
		if _, ok := arguments.(map[string]interface{}); !ok {
			return fmt.Sprintf("ERROR: MCP tool %q: arguments must be a JSON object, got %T", toolName, arguments)
		}
	}

	// Phase 2: grab the per-session handle under m.mu.RLock, then release
	// it and call WITHOUT holding any lock across the RPC, so Reconnect can
	// detach and asynchronously close a wedged session to unblock this call.
	m.mu.RLock()
	status, srvErrStr = srv.Status, ""
	if srv.Err != nil {
		srvErrStr = srv.Err.Error()
	}
	h := srv.activeHandleLocked()
	sess := srv.Session
	if h != nil {
		sess = h.session
	}
	if status != "connected" || sess == nil {
		m.mu.RUnlock()
		return fmt.Sprintf("ERROR: MCP server %q is %s: %s", serverName, status, srvErrStr)
	}
	timeoutSeconds := srv.Cfg.TimeoutSeconds
	m.mu.RUnlock()

	var callCtx context.Context
	var callCancel context.CancelFunc
	if timeoutSeconds > 0 {
		callCtx, callCancel = context.WithTimeout(ctx, time.Duration(timeoutSeconds)*time.Second)
	} else {
		callCtx, callCancel = context.WithCancel(ctx)
	}
	defer callCancel()
	if h != nil && h.ctx != nil {
		stop := context.AfterFunc(h.ctx, callCancel)
		defer stop()
	}
	res, err := sess.CallTool(callCtx, &gosdkmcp.CallToolParams{
		Name:      toolName,
		Arguments: arguments,
	})
	if err != nil {
		return "ERROR: " + err.Error()
	}
	return ExtractMCPResult(res)
}

// Reconnect closes and re-connects a named server. Used by /mcp reconnect.
// The connect runs outside the manager lock so readers (OpenAITools, CallTool,
// Servers) are not blocked for up to 30s. In-flight CallTool calls on the old
// session is detached and closed asynchronously (non-wedging).
// Concurrent Reconnect calls for the same server are serialized via
// reconnectMu to prevent overlapping connect attempts that would leak sessions.
// Returns an error if the server is closed (manager shutdown).
func (m *MCPManager) Reconnect(ctx context.Context, name string) error {
	// Phase 1: find server and acquire reconnectMu — short read lock + per-server lock.
	m.mu.RLock()
	var srv *MCPServer
	for _, s := range m.servers {
		if s.Cfg.Name == name {
			srv = s
			break
		}
	}
	m.mu.RUnlock()
	if srv == nil {
		return fmt.Errorf("no MCP server named %q", name)
	}

	srv.reconnectMu.Lock()
	defer srv.reconnectMu.Unlock()

	// Phase 2: detach old session, mark "connecting" — short write lock.
	// Bail out if the server/manager was closed.
	m.mu.Lock()
	if srv.Status == "closed" {
		m.mu.Unlock()
		return fmt.Errorf("MCP server %q is closed", name)
	}
	oldHandle := srv.ensureHandleLocked()
	if oldHandle != nil {
		m.closingWg.Add(1)
	}
	// Install the fresh readiness channel BEFORE making "connecting" visible,
	// so a CallTool that observes "connecting" always finds a channel to wait
	// on (no window where status is connecting but readyCh is nil).
	ch := srv.replaceReady()
	srv.Status = "connecting"
	srv.Err = nil
	srv.Tools = nil
	srv.Session = nil
	srv.handle = nil
	m.mu.Unlock()
	defer srv.finishReady(ch)

	// Phase 3: close old session asynchronously so a wedged in-flight call
	// (blocked in the old session) is unblocked by Close without blocking Reconnect.
	if oldHandle != nil {
		safe.Go("mcp-reconnect-close", func() { defer m.closingWg.Done(); oldHandle.closeSession() })
	}

	// Phase 4: build the new session into a temp MCPServer — outside m.mu.
	// connectFn mutates the *MCPServer it's given, so we use a temp to avoid
	// racing with readers that access the live srv.
	tmp := &MCPServer{Cfg: srv.Cfg, Status: "connecting"}
	if err := m.connectOrDefault()(ctx, tmp); err != nil {
		m.mu.Lock()
		// Do NOT resurrect a closed server by relabelling it "failed":
		// Close is permanent, and a later Reconnect only rejects "closed".
		// Close() can have run while we were connecting — leave the status
		// alone in that case so the manager stays shut down.
		if srv.Status != "closed" {
			srv.Status = "failed"
			srv.Err = err
		}
		m.mu.Unlock()
		return err
	}

	// Phase 5: publish the new session under a short write lock.
	// Re-check for closed: if Close() ran while we were connecting, don't
	// resurrect the server — close the new session instead.
	m.mu.Lock()
	if srv.Status == "closed" {
		closeHandle := tmp.handle
		closeSess := tmp.Session
		m.mu.Unlock()
		if closeHandle != nil {
			closeHandle.closeSession()
		} else if closeSess != nil {
			_ = closeSess.Close()
		}
		return fmt.Errorf("MCP server %q is closed", name)
	}
	srv.Session = tmp.Session
	if tmp.Session != nil {
		srv.handle = newMCPSessionHandle(tmp.Session)
	} else if tmp.handle != nil {
		srv.handle = tmp.handle
		srv.Session = tmp.handle.session
	}
	srv.Tools = tmp.Tools
	srv.Status = tmp.Status
	if srv.Status == "" {
		srv.Status = "connected"
	}
	srv.Err = nil
	srvName := srv.Cfg.Name
	m.mu.Unlock()
	m.emitLifecycle(mcpLifecycleEvent{name: srvName, kind: "tools-changed"})
	return nil
}

// Close shuts down all MCP server connections. Handles are collected under
// the lock and closed concurrently outside it with a bounded wait
// (closeDrainTimeout), so wedged sessions cannot hang teardown.
// After Close, Reconnect refuses to resurrect closed servers.
func (m *MCPManager) Close() {
	m.mu.Lock()
	var handles []*mcpSessionHandle
	var closedNames []string
	for _, srv := range m.servers {
		srv.Status = "closed"
		closedNames = append(closedNames, srv.Cfg.Name)
		srv.signalReady()
		if h := srv.ensureHandleLocked(); h != nil {
			handles = append(handles, h)
		}
		srv.Session = nil
		srv.handle = nil
	}
	m.mu.Unlock()
	for _, n := range closedNames {
		m.emitLifecycle(mcpLifecycleEvent{name: n, kind: "closed"})
	}

	// Close all collected handles concurrently with a bounded wait.
	var wg sync.WaitGroup
	for _, h := range handles {
		wg.Add(1)
		safe.Go("mcp-close", func() {
			defer wg.Done()
			h.closeSession()
		})
	}
	done := make(chan struct{})
	safe.Go("mcp-close-wait", func() {
		wg.Wait()
		m.closingWg.Wait()
		close(done)
	})
	select {
	case <-done:
	case <-time.After(closeDrainTimeout):
		diag.Printf("mcp: close timed out after %v; wedged sessions abandoned to background close", closeDrainTimeout)
	}
}

// --- helpers ---

func MCPToolToOpenAI(serverName string, t *gosdkmcp.Tool) proxy.Tool {
	params, _ := json.Marshal(t.InputSchema)
	return proxy.Tool{
		Type: "function",
		Function: proxy.ToolFunction{
			Name:        serverName + mcpNS + t.Name,
			Description: fmt.Sprintf("[%s] %s", serverName, t.Description),
			Parameters:  params,
		},
	}
}

const DefaultMaxMCPResultBytes = 4 << 20 // 4 MiB

func ExtractMCPResult(res *gosdkmcp.CallToolResult) string {
	return extractMCPResultWithCap(res, DefaultMaxMCPResultBytes)
}

func extractMCPResultWithCap(res *gosdkmcp.CallToolResult, maxBytes int) string {
	if res == nil {
		return "(no output)"
	}
	var parts []string
	for _, c := range res.Content {
		switch v := c.(type) {
		case *gosdkmcp.TextContent:
			if v != nil {
				parts = append(parts, v.Text)
			}
		case *gosdkmcp.ImageContent:
			if v == nil {
				parts = append(parts, fmt.Sprintf("[unsupported content: %T]", c))
				continue
			}
			mime := v.MIMEType
			if mime == "" {
				mime = "unknown"
			}
			parts = append(parts, fmt.Sprintf("[image: %s, %d bytes]", mime, len(v.Data)))
		case *gosdkmcp.AudioContent:
			if v == nil {
				parts = append(parts, fmt.Sprintf("[unsupported content: %T]", c))
				continue
			}
			mime := v.MIMEType
			if mime == "" {
				mime = "unknown"
			}
			parts = append(parts, fmt.Sprintf("[audio: %s, %d bytes]", mime, len(v.Data)))
		case *gosdkmcp.EmbeddedResource:
			if v == nil || v.Resource == nil {
				parts = append(parts, fmt.Sprintf("[unsupported content: %T]", c))
				continue
			}
			r := v.Resource
			if r.Text != "" {
				if r.URI != "" {
					parts = append(parts, fmt.Sprintf("[resource: %s]\n%s", r.URI, r.Text))
				} else {
					parts = append(parts, r.Text)
				}
			} else {
				mime := r.MIMEType
				if mime == "" {
					mime = "unknown"
				}
				parts = append(parts, fmt.Sprintf("[resource: %s (%s, %d bytes)]", r.URI, mime, len(r.Blob)))
			}
		case *gosdkmcp.ResourceLink:
			if v == nil {
				parts = append(parts, fmt.Sprintf("[unsupported content: %T]", c))
				continue
			}
			if v.Name != "" {
				parts = append(parts, fmt.Sprintf("[resource link: %s (%s)]", v.URI, v.Name))
			} else {
				parts = append(parts, fmt.Sprintf("[resource link: %s]", v.URI))
			}
		default:
			parts = append(parts, fmt.Sprintf("[unsupported content: %T]", c))
		}
	}
	// Build incrementally, stopping writes at maxBytes while still
	// counting omitted bytes across remaining parts.
	joinedLen := 0
	for i, part := range parts {
		if i > 0 {
			joinedLen++
		}
		joinedLen += len(part)
	}
	prefix := ""
	effectiveLen := joinedLen
	if res.IsError {
		if joinedLen == 0 {
			prefix = "ERROR: (no message)"
			effectiveLen = len(prefix)
		} else {
			prefix = "ERROR: "
			effectiveLen += len(prefix)
		}
	} else if joinedLen == 0 {
		return "(no output)"
	}
	limit := maxBytes
	var b strings.Builder
	if limit > 0 && limit < effectiveLen {
		b.Grow(limit)
	} else {
		b.Grow(effectiveLen)
	}
	write := func(s string) {
		if limit <= 0 || b.Len() >= limit {
			return
		}
		remaining := limit - b.Len()
		if len(s) > remaining {
			s = s[:remaining]
		}
		b.WriteString(s)
	}
	write(prefix)
	if !(res.IsError && joinedLen == 0) {
		for i, part := range parts {
			if i > 0 {
				write("\n")
			}
			write(part)
		}
	}
	text := b.String()
	if limit > 0 && effectiveLen > limit {
		cut := len(text)
		for cut > 0 && !utf8.ValidString(text[:cut]) {
			cut--
		}
		omitted := effectiveLen - cut
		text = text[:cut] + fmt.Sprintf("\n[... truncated %d bytes ...]", omitted)
	}
	return text
}

func PrettyArgs(raw string) string {
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return raw
	}
	b, _ := json.MarshalIndent(m, "        ", "  ")
	return string(b)
}

// checkPendingToolDef returns the check_pending tool definition:
// the read-only retrieval surface for async operation results.
func checkPendingToolDef() proxy.Tool {
	params, _ := json.Marshal(map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"id": map[string]interface{}{
				"type":        "string",
				"description": "Optional operation id (e.g. \"op-3\") to get the status/result of one async op. Omit to list all pending/completed ops.",
			},
		},
	})
	return proxy.Tool{Type: "function", Function: proxy.ToolFunction{
		Name: "check_pending",
		Description: "Check on async operations that are running in the background (Mashūra counsel calls, long shell commands). " +
			"Without arguments: list all ops with their state. With an id: get the status, or the full result once the op completed. " +
			"Read-only and cheap — but don't poll in a tight loop; async results are also injected into context automatically before the next model request.",
		Parameters: params,
	}}
}

// waitForCompletionToolDef is the Phase 2 tool: it lets the model
// hand control back and suspend the turn until an async completion arrives,
// removing the check_pending spin loop as the only option. Returns immediately
// with a token; the turn loop translates it into a Suspended outcome (the
// caller awaits a real completion via WaitForAsyncCompletion and resumes).
func waitForCompletionToolDef() proxy.Tool {
	params, _ := json.Marshal(map[string]interface{}{
		"type":       "object",
		"properties": map[string]interface{}{},
	})
	return proxy.Tool{Type: "function", Function: proxy.ToolFunction{
		Name: "wait_for_completion",
		Description: "Blockingly await the next async completion (Mashūra panel, detached shell job, discovery subagent) " +
			"instead of polling check_pending. If async work is pending, the turn suspends and is automatically resumed " +
			"when a completion arrives; if nothing is pending, returns immediately. Prefer this over looping check_pending.",
		Parameters: params,
	}}
}

// collapseContextToolDef returns the collapse_context tool definition: lets
// the model proactively collapse accumulated working-set messages mid-turn (or
// sweep deferred prior turns) in long-session mode when a sub-task finishes or
// a new task begins.
func collapseContextToolDef() proxy.Tool {
	params, _ := json.Marshal(map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"summary": map[string]interface{}{
				"type":        "string",
				"description": "Cumulative summary of key findings, decisions, files modified, and state from the completed work being collapsed. Required; if called more than once in a turn, include earlier collapsed findings so nothing is lost.",
			},
			"next_steps": map[string]interface{}{
				"type":        "string",
				"description": "Optional clean instructions or plan for how to proceed next after the context is collapsed.",
			},
			"memory_key": map[string]interface{}{
				"type":        "string",
				"description": "Optional: store the summary as a named memory entry and replace the raw context with a one-line pointer. Use when this distilled knowledge will be needed later in the session but not immediately — recall it with memory_get or memory_search. The key is a bare single-segment name (letters, digits, hyphens); it is namespaced under ctx/<this-chat>/ automatically. Qualified keys must be exactly ctx/<this-chat>/<name> with a non-empty single-segment name — foreign namespaces, empty/dot/dot-dot/multi-segment suffixes are refused.",
			},
			"description": map[string]interface{}{
				"type":        "string",
				"description": "Optional one-line description of the memory_key stash, shown in listings and the checkpoint pointer.",
			},
		},
		"required": []string{"summary"},
	})
	return proxy.Tool{Type: "function", Function: proxy.ToolFunction{
		Name: "collapse_context",
		Description: "Proactively collapse accumulated tool-call working sets in long-session mode without waiting for the turn to end. " +
			"Call this when a distinct sub-task or investigation phase is complete and you are transitioning to the next phase or a new task. " +
			"Archives earlier tool rounds of the current request (and any newly-eligible prior requests) to disk and replaces them in context with your summary, next_steps, and an archive file path you can read_file back if needed.",
		Parameters: params,
	}}
}

// toolsForTurn returns the tool list for one turn. MCP servers connect in the
// background, so their tools appear as each server becomes ready; this replaces
// the MCP group captured at construction with the live snapshot, keeping the
// MCP tools in their original slot (so the built-in / search / oracle / LSP /
// browser cache prefix is unchanged). When no MCP tools were present at
// construction (every server was still connecting), the live set is appended
// at the end.
//
// MCP membership is matched by the REAL server-name prefix ("<server>__tool"),
// NOT by the __ separator alone: built-in tools such as mashura__review
// also contain "__" and must never be mistaken for MCP.
func (a *App) toolsForTurn() []proxy.Tool {
	tools := a.toolsForTurnCore()
	// Reader role (0.8.24): the read_raw schema is advertised ONLY when
	// the reader is enabled or has produced a spill this session — so a
	// session with the reader off carries a byte-identical tools array
	// (golden), and /model reader off mid-session doesn't strand refs.
	if a.readerSchemaAdvertised() {
		tools = withReaderTool(tools)
	}
	// read_with_reader is advertised only when the reader role is on
	// (an explicit reader model), so reader-off sessions stay golden.
	if a.EffectiveReaderModel() != "" && !a.IsSubagent {
		tools = append(tools, readWithReaderToolDef())
	}
	// Writer role: when active on main, remove direct file-writing tools and
	// expose write + revise. When unset/off, untouched (byte-identical golden).
	if a.writerActive() {
		tools = a.withWriterTools(tools)
	}
	// Google native tool roles (search, maps, url_context): advertised only
	// when active on main, keeping unset sessions byte-identical.
	if defs := a.googleToolRoleDefs(); len(defs) > 0 {
		tools = append(tools, defs...)
	}
	return tools
}

// toolsForTurnCore is toolsForTurn without the reader schema injection.
// Kept as a separate method so the reader gate stays a pure, testable
// branch around the unchanged assembly.
func (a *App) toolsForTurnCore() []proxy.Tool {
	// When context modules are on, MCP tools live in modules, not in the
	// core tool array. toolsForTurn must NOT re-inject live MCP tools —
	// they are reached through load_module + call_tool. The core array
	// is frozen at session start and stays byte-stable for cache.
	if ContextModulesEnabled(a.Cfg) {
		return a.Tools
	}
	if a.MCP == nil || len(a.MCP.ServerNames()) == 0 {
		return a.Tools
	}
	servers := a.MCP.ServerNames()
	live := a.MCP.OpenAITools()
	// Find the construction-time MCP slot (first MCP tool).
	firstMCP := -1
	for i, t := range a.Tools {
		if isMCPToolName(t.Function.Name, servers) {
			firstMCP = i
			break
		}
	}
	if firstMCP < 0 {
		// No MCP tools at construction: append the live set.
		out := make([]proxy.Tool, 0, len(a.Tools)+len(live))
		out = append(out, a.Tools...)
		out = append(out, live...)
		return out
	}
	// Replace the contiguous MCP block starting at firstMCP.
	out := make([]proxy.Tool, 0, len(a.Tools)+len(live))
	out = append(out, a.Tools[:firstMCP]...)
	out = append(out, live...)
	for _, t := range a.Tools[firstMCP:] {
		if isMCPToolName(t.Function.Name, servers) {
			continue // drop the stale MCP block
		}
		out = append(out, t)
	}
	return out
}

// ServerNames returns the configured MCP server names. Used to identify MCP
// tools by their real "{server}__{tool}" prefix — a tool named "mashura__review"
// is a BUILT-IN that shares the __ separator and must not be mistaken for MCP.
func (m *MCPManager) ServerNames() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]string, 0, len(m.servers))
	for _, s := range m.servers {
		out = append(out, s.Cfg.Name)
	}
	return out
}

// isMCPToolName reports whether name belongs to one of the given MCP servers,
// i.e. starts with "<server><mcpNS>".
func isMCPToolName(name string, servers []string) bool {
	for _, s := range servers {
		if strings.HasPrefix(name, s+mcpNS) {
			return true
		}
	}
	return false
}

// BuildTools assembles the full tool list in stable groups: built-ins → searxng
// → google → MCP → oracle → LSP → browser.
// Within each group, tools are sorted by name for prompt-cache stability
// : tool schemas are part of the cache prefix, so non-deterministic
// ordering within a group (e.g., MCP servers returning tools in a different
// order on reconnect) would silently invalidate the prefix. Group order is
// preserved so toggling a conditional group only invalidates the suffix,
// not the entire prefix.
// repoLevel is the per-repo Mashūra level override ("" = use config). It
// threads through because cfg alone cannot see RepoState, which is restored
// after App construction — and /mcp reconnect rebuilds with app.Cfg.

// mashuraOffered is the single predicate that decides whether the Mashūra
// counsel tools are offered to the model (BuildTools) and whether they are
// available when called (App.mashuraAvailable). Three halves:
//
//   - level: with the new block, the effective level is not off; without it,
//     the legacy oracle_enabled flag is the level (off when false, i.e. when
//     absent — exactly as in v0.8.1).
//   - members: with the new block, an empty members list still counts because
//     the built-in fallback member resolves lazily (MashuraFallbackModel, else
//     OracleModel) — exactly what resolvePanel's fallback path yields. With no
//     block, the legacy default panel (or that same fallback) is the member
//     set, so members are always counted.
//   - key: the OpenRouter API key the panel will need at call time (named
//     by openrouter_api_key_env) is present. Every Mashūra member routes
//     through OpenRouter (mashuraPanelKeys); the direct Anthropic path was
//     removed in 0.8.0, so an Anthropic key alone never suffices. v0.8.1
//     and v0.8.2 advertised the tools for legacy configs with only an
//     Anthropic key (the tools then could not run); that was corrected
//     here — such configs now report not-offered AND not-available.
func mashuraOffered(cfg config.Config, repoLevel string) bool {
	if cfg.Mashura != nil {
		level, _, _ := cfg.ResolveEffective("review", repoLevel)
		if level == config.MashuraLevelOff {
			return false
		}
	} else if !cfg.OracleEnabled {
		return false
	}
	return keyPresentForMashura(cfg, repoLevel)
}

// mashuraNotOfferedReason names why mashuraOffered is false for cfg, for the
// session diag log, so a session that has no Mashūra tool can be explained
// afterwards. It returns "" when the tools are offered. It reads the same
// inputs as mashuraOffered and never includes a credential value.
func mashuraNotOfferedReason(cfg config.Config, repoLevel string) string {
	if mashuraOffered(cfg, repoLevel) {
		return ""
	}
	if cfg.Mashura != nil {
		if level, _, _ := cfg.ResolveEffective("review", repoLevel); level == config.MashuraLevelOff {
			return "effective mashura level is off"
		}
	} else if !cfg.OracleEnabled {
		return "no mashura block and oracle_enabled is false"
	}
	if _, err := cfg.ResolveOpenRouterCredential(); err != nil {
		if _, gErr := cfg.ResolveGoogleCredential(); gErr != nil {
			return "no OpenRouter credential (and no Google credential): " + err.Error()
		}
		return "no OpenRouter credential for configured panel: " + err.Error()
	}
	if _, gErr := cfg.ResolveGoogleCredential(); gErr != nil {
		return "no Google credential for configured panel: " + gErr.Error()
	}
	return "unknown"
}

// keyPresentForMashura reports whether the OpenRouter credential the panel
// needs is present, via the single ResolveOpenRouterCredential resolver. Every
// member routes through OpenRouter, so an Anthropic key alone never counts.
func keyPresentForMashura(cfg config.Config, repoLevel string) bool {
	var members []string
	if cfg.Mashura != nil {
		_, members, _ = cfg.ResolveEffective("review", repoLevel)
	} else if p, ok := cfg.MashuraPanels["default"]; ok {
		members = p.Models
	}
	return hasCredsForMembers(cfg, members)
}

// BuildTools assembles the full tool list in stable groups: built-ins → searxng
// → MCP → oracle → LSP → browser.
//
// When context_modules is "on" (config key context_modules, env
// WAKIL_CONTEXT_MODULES), the returned array is core-only (the deferred tools
// are reached through load_module + call_tool). When "off" (the default),
// the array is byte-identical to the pre-feature behaviour.
func BuildTools(cfg config.Config, cwd string, mcp *MCPManager, repoLevel string) []proxy.Tool {
	if ContextModulesEnabled(cfg) {
		core, _ := BuildToolsWithModules(cfg, cwd, mcp, repoLevel)
		return core
	}
	// Group 1: built-ins (DefaultTools already has a fixed order).
	t := wtools.DefaultTools(cwd)
	// check_pending is always available — it is the read-only
	// retrieval surface for async results (mashūra panels, detached shell
	// jobs). Cheap, ungated, and excluded from subagent toolsets.
	t = append(t, checkPendingToolDef())
	// Phase 2: wait_for_completion lets the model explicitly hand
	// control and suspend the turn until an async completion arrives, removing
	// the check_pending spin loop as the only option. Ungated and always
	// available (like check_pending).
	t = append(t, waitForCompletionToolDef())
	// collapse_context lets the model trigger mid-turn or task-boundary
	// working-set collapse in long-session mode. Ungated and excluded from
	// subagent toolsets.
	t = append(t, collapseContextToolDef())

	// Group 2: search (conditional — appended at the end to preserve the
	// built-in prefix when absent).
	if cfg.SearXngURL != "" {
		t = append(t, wtools.SearxngTools()...)
	}
	// Group 3: MCP (conditional). OpenAITools already sorts by name.
	if mcp != nil {
		t = append(t, mcp.OpenAITools()...)
	}
	// Group 4: oracle (conditional). One predicate shared with
	// mashuraAvailable (mashura.go): offered == available when called.
	if mashuraOffered(cfg, repoLevel) {
		t = append(t, mashuraToolDefs()...)
	}
	// Group 5: LSP (conditional).
	if cfg.LSPEnabled {
		t = append(t, lsp.LSPTools(cwd)...)
	}
	// Group 6: browser (conditional).
	if cfg.BrowserEnabled {
		t = append(t, browser.BrowserTools()...)
	}
	return t
}
