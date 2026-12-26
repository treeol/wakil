package tui

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/treeol/wakil/internal/core/sessionclient"

	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// Autocomplete picker for two contexts:
//
//   - "@token" file/dir mention: activates when the cursor is inside an @token;
//     Tab or Enter accept, arrows navigate, Esc dismisses.
//
//   - "/command" and "/command <arg>": activates when the line starts with "/";
//     Tab accepts (Enter falls through to handleKey so the command executes).

const compMaxVisible = 8     // suggestion rows shown at once
const compMaxCandidates = 60 // hard cap on candidates considered

// compKind distinguishes the two picker families. The distinction matters for
// Enter: @-file accepts (to avoid sending a message with a partial @mention);
// /command falls through so Enter executes the command directly.
type compKind int

const (
	compKindFile    compKind = iota // @token file/dir mention
	compKindCommand                 // /command or /command <arg>
)

type candidate struct {
	name    string
	isDir   bool // @file: appends "/" on accept and drills in
	hasArgs bool // /cmd: appends " " on accept and re-opens picker for the argument
}

// completionState is the live picker; zero value = inactive.
type completionState struct {
	active  bool
	kind    compKind
	leafLen int // rune count of the leaf being typed (chars to delete on accept)
	cands   []candidate
	sel     int
}

// compSources bundles the data sources for all completion types. The sessions
// field may be nil — fetchSessionShortIDs() (a model method on the wiring
// path) reads them on demand.
type compSources struct {
	mentionBase string
	backends    []string // from app.BackendList (names only)
	models      []string // from app.ModelList (fetched from /v1/ilm/models)
	sessions    []string // short session IDs; nil = read from disk when needed
	endpoints   []string // from app.Cfg.Endpoints (keys) + "inherit", for /subagent
	catalog     []string // multi-endpoint model candidates from Info().Catalog
}

// allTUICommands is the authoritative command list for "/" picker completion.
// hasArgs marks commands that take a following argument — Tab appends " " and
// re-opens the picker to complete that argument.
//
// Keep in sync with agent.HandleTUICommand and the TUI-local commands in
// tui.go (/info, /queue, /ask); TestAllTUICommandsMatchDispatcher enforces it.
var allTUICommands = []candidate{
	{name: "/ask", hasArgs: true},
	{name: "/auto", hasArgs: true},
	{name: "/compact", hasArgs: true},
	{name: "/counsel", hasArgs: true},
	{name: "/cwd"},
	{name: "/grants", hasArgs: true},
	{name: "/handoff", hasArgs: true},
	{name: "/exit"},
	{name: "/help"},
	{name: "/history"},
	{name: "/image", hasArgs: true},
	{name: "/info"},
	{name: "/init"},
	{name: "/keep", hasArgs: true},
	{name: "/learn"},
	{name: "/mashura", hasArgs: true},
	{name: "/maxpar", hasArgs: true},
	{name: "/maxctx", hasArgs: true},
	{name: "/mcp", hasArgs: true},
	{name: "/mode", hasArgs: true},
	{name: "/network", hasArgs: true},
	{name: "/prune", hasArgs: true},
	{name: "/model", hasArgs: true},
	{name: "/new"},
	{name: "/output", hasArgs: true},
	{name: "/plan", hasArgs: true},
	{name: "/prompt", hasArgs: true},
	{name: "/queue", hasArgs: true},
	{name: "/quit"},
	{name: "/rawtools"},
	{name: "/recall", hasArgs: true},
	{name: "/region", hasArgs: true},
	{name: "/remember", hasArgs: true},
	{name: "/repostate", hasArgs: true},
	{name: "/repomap", hasArgs: true},
	{name: "/review", hasArgs: true},
	{name: "/reset"},
	{name: "/resume", hasArgs: true},
	{name: "/rewind", hasArgs: true},
	{name: "/session", hasArgs: true},
	{name: "/sessions", hasArgs: true},
	{name: "/skill-creation", hasArgs: true},
	{name: "/skill-create", hasArgs: true},
	{name: "/skills", hasArgs: true},
	{name: "/subagent", hasArgs: true},
	{name: "/submodel", hasArgs: true},
	{name: "/styles", hasArgs: true},
	{name: "/sandbox"},
	{name: "/taint"},
	{name: "/thinking", hasArgs: true},
	{name: "/think", hasArgs: true},
	{name: "/verify"},
	{name: "/zdr", hasArgs: true},
}

// freeFormArgCommands take either a keyword or free text (a task, a path, a
// number). Their keyword picker closes instead of showing "no matches".
var freeFormArgCommands = map[string]bool{
	"/plan":  true,
	"/image": true,
	"/keep":  true,
	// Model lists come from the server and may be incomplete; a typed
	// "backend/model" or unlisted model ID is still valid input.
	"/backend":  true,
	"/model":    true,
	"/submodel": true,
}

// compSources builds a compSources from the facade snapshot: backends/models
// from Snapshot(), endpoints + mention base from Info(). Sessions are left
// nil and fetched lazily only when the /resume picker is open.
func (m tuiModel) compSources() compSources {
	snap := m.facade.Snapshot()
	backends := make([]string, len(snap.BackendList))
	for i, b := range snap.BackendList {
		backends[i] = b.Name
	}
	info := m.facade.Info()
	return compSources{
		mentionBase: info.MentionBase,
		backends:    backends,
		models:      snap.ModelList,
		endpoints:   info.Endpoints,
		catalog:     info.Catalog,
	}
}

// mentionBase returns the @-mention root directory from Info().
func (m tuiModel) mentionBase() string {
	return m.facade.Info().MentionBase
}

// Hidden border: keeps the picker's footprint (matches completionHeight's +2)
// without drawing visible lines, consistent with the other panes.
var styleCompletionBorder = lipgloss.NewStyle().
	Border(lipgloss.HiddenBorder())

// cursorColInLine returns the cursor's rune index within its logical line.
func cursorColInLine(ta textarea.Model) int {
	li := ta.LineInfo()
	return li.StartColumn + li.ColumnOffset
}

// computeCompletion returns the picker state for the current textarea cursor.
// It tries @-file completion first; if that doesn't match, it tries /command.
// fetchSessions (nil = skip) lazily reads the session list for /resume
// argument completion — injected so computeSlashCompletion stays a pure
// function over its arguments.
func computeCompletion(ta textarea.Model, src compSources, fetchSessions func() []string) completionState {
	if st := computeAtCompletion(ta, src.mentionBase); st.active {
		return st
	}
	return computeSlashCompletion(ta, src, fetchSessions)
}

// computeCompletionNonBlocking is the Bubble Tea Update-goroutine variant of
// computeCompletion: on a cold or expired @-mention file index, it returns
// immediately with whatever cached entries exist (stale-while-revalidate, or
// empty on first cold hit) and a single-flight tea.Cmd that refreshes the index
// in the background and delivers fileIndexReadyMsg.
func computeCompletionNonBlocking(ta textarea.Model, src compSources, fetchSessions func() []string) (completionState, tea.Cmd) {
	if st, cmd := computeAtCompletionNonBlocking(ta, src.mentionBase); st.active {
		return st, cmd
	}
	return computeSlashCompletion(ta, src, fetchSessions), nil
}

// computeAtCompletion handles "@token" file-mention completion. When the query
// has no "/" (bare leaf like "@store"), it uses recursive repo-wide matching to
// surface files in subdirectories. When the query contains a "/" (like
// "@src/app"), it drills into the specified subdirectory with the original
// single-level behavior. The cursor must be inside a whitespace-bounded
// @token for this to activate.
func computeAtCompletion(ta textarea.Model, base string) completionState {
	st, _ := computeAtCompletionWithMode(ta, base, false)
	return st
}

func computeAtCompletionNonBlocking(ta textarea.Model, base string) (completionState, tea.Cmd) {
	return computeAtCompletionWithMode(ta, base, true)
}

func computeAtCompletionWithMode(ta textarea.Model, base string, nonBlocking bool) (completionState, tea.Cmd) {
	lines := strings.Split(ta.Value(), "\n")
	row := ta.Line()
	if row < 0 || row >= len(lines) {
		return completionState{}, nil
	}
	runes := []rune(lines[row])
	col := cursorColInLine(ta)
	if col > len(runes) {
		col = len(runes)
	}

	// Walk back from the cursor to an '@', stopping at whitespace.
	start := -1
	for i := col - 1; i >= 0; i-- {
		if runes[i] == '@' {
			start = i
			break
		}
		if runes[i] == ' ' || runes[i] == '\t' {
			break
		}
	}
	if start < 0 {
		return completionState{}, nil
	}
	// '@' must begin a token (start of line or after whitespace) — avoids emails.
	if start > 0 {
		if p := runes[start-1]; p != ' ' && p != '\t' {
			return completionState{}, nil
		}
	}

	query := string(runes[start+1 : col])
	dirPrefix, leaf := SplitMentionQuery(query)
	var cands []candidate
	var cmd tea.Cmd
	if dirPrefix == "" {
		// No explicit directory prefix → recursive repo-wide fuzzy match so
		// typing "@store" surfaces internal/memory/store.go without drilling.
		if nonBlocking {
			var entries []indexEntry
			entries, cmd = getFileIndexNonBlocking(base)
			cands = matchCandidatesRecursive(entries, leaf)
		} else {
			cands = listCandidatesRecursive(base, leaf)
		}
	} else {
		// User typed a "/" → drill into the specified subdirectory (existing behavior).
		dir := dirPrefix
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(base, dirPrefix)
		}
		cands = listCandidates(dir, leaf)
	}
	return completionState{
		active:  true,
		kind:    compKindFile,
		leafLen: len([]rune(leaf)),
		cands:   cands,
	}, cmd
}

// computeSlashCompletion handles "/" command and argument completion. It
// activates when the current logical line starts with "/" and the cursor is
// on that line. Two sub-contexts:
//
//   - No space before cursor ("/ba"): command picker. The leaf is the full
//     textBeforeCursor (including "/") so that accepting deletes it and
//     inserts the chosen "/command" name in one step.
//
//   - Space before cursor ("/backend op"): argument picker for the command
//     before the space. Commands with a case in the switch below (dynamic
//     lists such as /backend, /model, /resume, or fixed keywords such as
//     /mode, /prompt, /plan) get argument completion; other commands are not
//     completed past the space.
func computeSlashCompletion(ta textarea.Model, src compSources, fetchSessions func() []string) completionState {
	lines := strings.Split(ta.Value(), "\n")
	row := ta.Line()
	if row < 0 || row >= len(lines) {
		return completionState{}
	}
	line := lines[row]
	if len(line) == 0 || line[0] != '/' {
		return completionState{}
	}

	col := cursorColInLine(ta)
	runes := []rune(line)
	if col > len(runes) {
		col = len(runes)
	}
	textBeforeCursor := string(runes[:col])

	spaceIdx := strings.Index(textBeforeCursor, " ")
	if spaceIdx < 0 {
		// Command picker: leaf = full textBeforeCursor (e.g. "/ba").
		return completionState{
			active:  true,
			kind:    compKindCommand,
			leafLen: len([]rune(textBeforeCursor)),
			cands:   listCommandCandidates(textBeforeCursor),
		}
	}

	// Argument picker.
	cmdWord := textBeforeCursor[:spaceIdx] // e.g. "/backend"
	argRest := textBeforeCursor[spaceIdx+1:]

	// Tokenize arguments while preserving trailing whitespace state.
	tokens := strings.Fields(argRest)
	hasTrailingSpace := strings.HasSuffix(textBeforeCursor, " ") || strings.HasSuffix(textBeforeCursor, "\t")

	// Determine argIdx (0-based) and argLeaf (token being completed).
	var argIdx int
	var argLeaf string
	if len(tokens) == 0 {
		argIdx = 0
		argLeaf = ""
	} else if hasTrailingSpace {
		argIdx = len(tokens)
		argLeaf = ""
	} else {
		argIdx = len(tokens) - 1
		argLeaf = tokens[len(tokens)-1]
	}
	leafLen := len([]rune(argLeaf))

	// By default, commands only complete the 1st argument (argIdx == 0).
	// Exception: /model reader|writer completes a 2nd argument (argIdx == 1).
	isModelRole2ndArg := cmdWord == "/model" && argIdx == 1 && len(tokens) > 0 &&
		(strings.EqualFold(tokens[0], "reader") || strings.EqualFold(tokens[0], "writer"))

	if argIdx > 0 && !isModelRole2ndArg {
		// Past completed arguments the user is typing free text.
		return completionState{}
	}
	if argIdx > 1 {
		return completionState{}
	}

	modelPool := src.models
	if len(src.catalog) > 0 {
		seen := make(map[string]bool, len(src.models)+len(src.catalog))
		modelPool = make([]string, 0, len(src.models)+len(src.catalog))
		for _, m := range src.models {
			if !seen[m] {
				seen[m] = true
				modelPool = append(modelPool, m)
			}
		}
		for _, m := range src.catalog {
			if !seen[m] {
				seen[m] = true
				modelPool = append(modelPool, m)
			}
		}
		sort.Strings(modelPool)
	}

	backendPool := src.backends
	if len(backendPool) == 0 && len(src.endpoints) > 0 {
		for _, ep := range src.endpoints {
			if ep != "inherit" {
				backendPool = append(backendPool, ep)
			}
		}
	}

	var cands []candidate
	if isModelRole2ndArg {
		cands = listNameCandidates(argLeaf, append([]string{"off"}, modelPool...))
		return completionState{
			active:  true,
			kind:    compKindCommand,
			leafLen: leafLen,
			cands:   cands,
		}
	}

	switch cmdWord {
	case "/auto":
		cands = listNameCandidates(argLeaf, []string{"destructive"})
	case "/repostate":
		cands = listNameCandidates(argLeaf, []string{"clear"})
	case "/backend":
		cands = listNameCandidates(argLeaf, backendPool)
	case "/model":
		cands = listNameCandidates(argLeaf, append([]string{"reader", "writer"}, modelPool...))
	case "/resume":
		sessions := src.sessions
		if sessions == nil && fetchSessions != nil {
			sessions = fetchSessions()
		}
		cands = listNameCandidates(argLeaf, append([]string{"all"}, sessions...))
	case "/subagent":
		cands = listNameCandidates(argLeaf, src.endpoints)
	case "/submodel":
		cands = listNameCandidates(argLeaf, append([]string{"inherit"}, modelPool...))
	case "/styles":
		cands = listNameCandidates(argLeaf, []string{"enable", "disable"})
	case "/handoff":
		cands = listNameCandidates(argLeaf, []string{"proceed", "stop"})
	case "/counsel":
		cands = listNameCandidates(argLeaf, []string{"auto", "suggest", "off"})
	case "/skill-creation":
		cands = listNameCandidates(argLeaf, []string{"off", "on", "auto", "auto-mashura", "now", "default", "session"})
	case "/skills":
		cands = listNameCandidates(argLeaf, []string{"review", "show", "approve", "reject", "recent", "undo", "confirm"})
	case "/thinking", "/think":
		cands = listNameCandidates(argLeaf, []string{"off", "max", "xhigh", "high", "medium", "low", "minimal", "none"})
	case "/mashura":
		cands = listNameCandidates(argLeaf, []string{"panel", "map", "model", "maxtokens", "timeout"})
	case "/prompt":
		cands = listNameCandidates(argLeaf, []string{"full", "core", "status"})
	case "/mode":
		cands = listNameCandidates(argLeaf, []string{"standard", "long-session", "long", "status"})
	case "/grants":
		cands = listNameCandidates(argLeaf, []string{"clear"})
	case "/sessions":
		cands = listNameCandidates(argLeaf, []string{"all"})
	case "/repomap":
		cands = listNameCandidates(argLeaf, []string{"--symbols"})
	case "/plan":
		cands = listNameCandidates(argLeaf, []string{"status", "approve", "review", "verify", "abort"})
	case "/keep":
		cands = listNameCandidates(argLeaf, []string{"off"})
	case "/compact":
		cands = listNameCandidates(argLeaf, []string{"force"})
	case "/queue":
		cands = listNameCandidates(argLeaf, []string{"clear", "drop"})
	case "/image":
		cands = listNameCandidates(argLeaf, []string{"clipboard"})
	case "/output":
		cands = listNameCandidates(argLeaf, []string{"debug", "simple"})
	case "/network":
		cands = listNameCandidates(argLeaf, []string{"host", "open", "reset"})
	case "/region":
		cands = listNameCandidates(argLeaf, []string{"eu", "us", "off", "reset"})
	case "/zdr":
		cands = listNameCandidates(argLeaf, []string{"on", "off", "auto", "reset"})
	case "/prune":
		cands = listNameCandidates(argLeaf, []string{"on", "off", "status"})
	case "/mcp":
		cands = listNameCandidates(argLeaf, []string{"list", "reconnect"})
	default:
		return completionState{} // no argument completion for other commands
	}
	if len(cands) == 0 && freeFormArgCommands[cmdWord] {
		// Keywords are optional suggestions here; a non-matching argument is
		// a task/path, so don't show a "no matches" box over it.
		return completionState{}
	}
	return completionState{
		active:  true,
		kind:    compKindCommand,
		leafLen: leafLen,
		cands:   cands,
	}
}

// SplitMentionQuery splits "src/ma" into ("src/", "ma"); a bare "ma" → ("", "ma").
func SplitMentionQuery(q string) (dirPrefix, leaf string) {
	if i := strings.LastIndex(q, "/"); i >= 0 {
		return q[:i+1], q[i+1:]
	}
	return "", q
}

// skipDirs are directories never descended into during recursive file indexing.
var skipDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	".tmp-gocache": true,
	"vendor":       true,
	".cache":       true,
	"__pycache__":  true,
	".idea":        true,
	".vscode":      true,
	"dist":         true,
	"build":        true,
	"target":       true,
	".next":        true,
	".turbo":       true,
}

// repoFileIndex caches the list of repo-relative file paths to avoid re-walking
// the filesystem on every keystroke. The index is per-mentionBase and expires
// after fileIndexTTL. A zero-value fileIndex is ready to use.
type repoFileIndex struct {
	entries []indexEntry
	base    string
	expires time.Time
}

type indexEntry struct {
	relPath  string // workspace-relative path (e.g. "internal/memory/store.go")
	baseName string // last path component (e.g. "store.go")
	isDir    bool
}

const fileIndexTTL = 30 * time.Second

// fileIndexReadyMsg is delivered to Bubble Tea Update when a background
// file-index refresh completes for base.
type fileIndexReadyMsg struct {
	base string
}

// repoFileIndexCache caches repo-relative file paths keyed by base directory
// with single-flight in-flight deduplication so rapid keystrokes never spawn
// concurrent git ls-files processes or block the Bubble Tea Update goroutine.
type repoFileIndexCache struct {
	mu       sync.Mutex
	entries  map[string]repoFileIndex
	inFlight map[string]bool
	builder  func(string) []indexEntry // defaults to buildFileIndex; injectable in tests
}

func newRepoFileIndexCache() *repoFileIndexCache {
	return &repoFileIndexCache{
		entries:  make(map[string]repoFileIndex),
		inFlight: make(map[string]bool),
		builder:  buildFileIndex,
	}
}

func (c *repoFileIndexCache) get(base string) (entries []indexEntry, fresh bool, hasCached bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if rec, ok := c.entries[base]; ok {
		return rec.entries, time.Now().Before(rec.expires), true
	}
	return nil, false, false
}

// startRefresh claims the single-flight slot for base and returns a tea.Cmd
// that rebuilds the index in the background and delivers fileIndexReadyMsg.
// Returns nil if a refresh for base is already in flight or the cache is fresh.
func (c *repoFileIndexCache) startRefresh(base string) tea.Cmd {
	if base == "" {
		return nil
	}
	c.mu.Lock()
	if rec, ok := c.entries[base]; ok && time.Now().Before(rec.expires) {
		c.mu.Unlock()
		return nil
	}
	if c.inFlight[base] {
		c.mu.Unlock()
		return nil
	}
	c.inFlight[base] = true
	build := c.builder
	c.mu.Unlock()

	return func() tea.Msg {
		entries := build(base)
		c.mu.Lock()
		c.entries[base] = repoFileIndex{
			entries: entries,
			base:    base,
			expires: time.Now().Add(fileIndexTTL),
		}
		delete(c.inFlight, base)
		c.mu.Unlock()
		return fileIndexReadyMsg{base: base}
	}
}

// getOrBuildSync returns cached entries if fresh, otherwise builds synchronously
// and populates the cache. Used by direct/synchronous callers and tests.
func (c *repoFileIndexCache) getOrBuildSync(base string) []indexEntry {
	if entries, fresh, _ := c.get(base); fresh {
		return entries
	}
	c.mu.Lock()
	build := c.builder
	c.mu.Unlock()
	entries := build(base)
	c.mu.Lock()
	c.entries[base] = repoFileIndex{
		entries: entries,
		base:    base,
		expires: time.Now().Add(fileIndexTTL),
	}
	c.mu.Unlock()
	return entries
}

var globalFileIndexCache = newRepoFileIndexCache()

// buildFileIndex walks the base directory and returns a sorted list of
// workspace-relative paths. Skips skipDirs entries, dotfiles, and respects a
// max depth of 12 to bound traversal. Uses git ls-files when available (faster,
// respects .gitignore, includes untracked files), falls back to filepath.WalkDir.
func buildFileIndex(base string) []indexEntry {
	// Try git ls-files first — it respects .gitignore and is much faster than
	// a full tree walk on large repos. We run it with a 2s timeout so it
	// doesn't block the TUI on slow/network filesystems.
	if entries := buildFileIndexGit(base); entries != nil {
		return entries
	}
	return buildFileIndexWalk(base)
}

// buildFileIndexGit uses `git ls-files --cached --others --exclude-standard -z`
// to list tracked + untracked (non-ignored) files. Falls back to walk on any
// error. Also synthesizes parent directories from the file paths so the
// recursive picker can match directory names. Returns nil if git is unavailable
// or fails.
//
// -z uses NUL-separated output to handle filenames with spaces, newlines, and
// non-ASCII characters correctly (avoids core.quotepath C-quoting).
// --cached includes tracked files; --others adds untracked files;
// --exclude-standard applies .gitignore rules.
func buildFileIndexGit(base string) []indexEntry {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", base, "ls-files",
		"--cached", "--others", "--exclude-standard", "-z")
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	var entries []indexEntry
	seenDirs := make(map[string]bool)
	// -z output is NUL-separated; split on \x00, not newline.
	for _, line := range strings.Split(string(out), "\x00") {
		if line == "" {
			continue
		}
		// Apply the same filtering as the walk fallback: skip dotfiles and
		// skipDirs so the git path and walk path are consistent.
		name := filepath.Base(line)
		if shouldSkipIndexEntry(name) {
			continue
		}
		entry := indexEntry{
			relPath:  line,
			baseName: name,
		}
		entries = append(entries, entry)
		// Track parent dirs so the recursive picker can also match directory names.
		dir := filepath.Dir(line)
		for dir != "." && dir != "/" && dir != "" {
			dirName := filepath.Base(dir)
			if !seenDirs[dir] && !shouldSkipIndexEntry(dirName) {
				seenDirs[dir] = true
				entries = append(entries, indexEntry{
					relPath:  dir + "/",
					baseName: dirName,
					isDir:    true,
				})
			}
			dir = filepath.Dir(dir)
		}
	}
	return entries
}

// shouldSkipIndexEntry returns true if a file/directory name should be excluded
// from the recursive index. Applies the same rules as the walk fallback: skip
// dotfiles (unless the user explicitly types a dot prefix — handled by the
// caller's leaf filtering) and skipDirs entries.
func shouldSkipIndexEntry(name string) bool {
	if strings.HasPrefix(name, ".") {
		return true
	}
	return skipDirs[name]
}

// buildFileIndexWalk is the fallback filesystem walker when git is not available.
func buildFileIndexWalk(base string) []indexEntry {
	var entries []indexEntry
	const maxDepth = 12
	_ = filepath.WalkDir(base, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return filepath.SkipDir
		}
		rel, _ := filepath.Rel(base, path)
		if rel == "." {
			return nil
		}
		name := d.Name()
		// Skip hidden dirs/files and skipDirs.
		if strings.HasPrefix(name, ".") || skipDirs[name] {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		// Depth check.
		depth := strings.Count(rel, string(filepath.Separator))
		if depth > maxDepth {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		entry := indexEntry{
			relPath:  rel,
			baseName: name,
			isDir:    d.IsDir(),
		}
		if entry.isDir {
			entry.relPath = rel + "/"
		}
		entries = append(entries, entry)
		return nil
	})
	return entries
}

// getFileIndex returns a cached file index for base, rebuilding synchronously
// when stale or absent. Used by direct/synchronous callers and tests.
func getFileIndex(base string) []indexEntry {
	return globalFileIndexCache.getOrBuildSync(base)
}

// getFileIndexNonBlocking returns whatever cached entries exist for base
// (stale-while-revalidate, or nil on cold miss) without blocking, plus a
// background refresh tea.Cmd if the cache is absent or expired (single-flight).
func getFileIndexNonBlocking(base string) ([]indexEntry, tea.Cmd) {
	entries, fresh, _ := globalFileIndexCache.get(base)
	if fresh {
		return entries, nil
	}
	return entries, globalFileIndexCache.startRefresh(base)
}

// listCandidatesRecursive lists files/dirs across the entire repo whose basename
// or path contains leaf (case-insensitive). Ranked: basename-prefix first,
// then path-substring, then alphabetical. When a candidate is a file in a
// subdirectory, the candidate name is the workspace-relative path (e.g.
// "internal/memory/store.go") so the user can disambiguate. On accept, the
// full relative path is inserted.
//
// The candidate.isDir flag is preserved so accepting a directory still drills
// in with "/" appended.
func listCandidatesRecursive(base, leaf string) []candidate {
	entries := getFileIndex(base)
	return matchCandidatesRecursive(entries, leaf)
}

func matchCandidatesRecursive(entries []indexEntry, leaf string) []candidate {
	leafLower := strings.ToLower(leaf)
	var cands []candidate
	for _, e := range entries {
		if leaf != "" {
			// Match against both basename and full relative path.
			if !strings.Contains(strings.ToLower(e.baseName), leafLower) &&
				!strings.Contains(strings.ToLower(e.relPath), leafLower) {
				continue
			}
		}
		cands = append(cands, candidate{name: strings.TrimSuffix(e.relPath, "/"), isDir: e.isDir})
	}
	// Rank: basename-prefix first, then dirs-first, then shorter path
	// (shallower = more relevant), then alphabetical.
	sort.SliceStable(cands, func(i, j int) bool {
		ci, cj := cands[i], cands[j]
		bi := strings.HasPrefix(strings.ToLower(filepath.Base(ci.name)), leafLower)
		bj := strings.HasPrefix(strings.ToLower(filepath.Base(cj.name)), leafLower)
		if bi != bj {
			return bi
		}
		// Within same basename-prefix tier, dirs first.
		if ci.isDir != cj.isDir {
			return ci.isDir
		}
		// Shorter paths first (shallower = more relevant).
		if len(ci.name) != len(cj.name) {
			return len(ci.name) < len(cj.name)
		}
		return ci.name < cj.name
	})
	if len(cands) > compMaxCandidates {
		cands = cands[:compMaxCandidates]
	}
	return cands
}

// listCandidates lists entries in dir matching leaf (case-insensitive
// substring), ranked prefix-first, directories first, then alphabetical.
func listCandidates(dir, leaf string) []candidate {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	leafLower := strings.ToLower(leaf)
	var cands []candidate
	for _, e := range entries {
		name := e.Name()
		// Hide dotfiles unless the user is explicitly typing a dot prefix.
		if strings.HasPrefix(name, ".") && !strings.HasPrefix(leaf, ".") {
			continue
		}
		if leaf != "" && !strings.Contains(strings.ToLower(name), leafLower) {
			continue
		}
		cands = append(cands, candidate{name: name, isDir: e.IsDir()})
	}
	sort.SliceStable(cands, func(i, j int) bool {
		pi := strings.HasPrefix(strings.ToLower(cands[i].name), leafLower)
		pj := strings.HasPrefix(strings.ToLower(cands[j].name), leafLower)
		if pi != pj {
			return pi
		}
		if cands[i].isDir != cands[j].isDir {
			return cands[i].isDir
		}
		return cands[i].name < cands[j].name
	})
	if len(cands) > compMaxCandidates {
		cands = cands[:compMaxCandidates]
	}
	return cands
}

// listCommandCandidates filters allTUICommands by prefix match against leaf
// (the full textBeforeCursor including "/"). An empty or sole "/" matches all.
func listCommandCandidates(leaf string) []candidate {
	leafLower := strings.ToLower(leaf)
	var cands []candidate
	for _, cmd := range allTUICommands {
		if !strings.HasPrefix(strings.ToLower(cmd.name), leafLower) {
			continue
		}
		cands = append(cands, cmd)
	}
	return cands
}

// listNameCandidates filters names by case-insensitive substring match against
// leaf, ranked by relevance:
//  1. Exact prefix match on full string
//  2. Prefix match on model part after ":" or basename after "/"
//  3. General substring match
//
// Within each tier, candidates are sorted alphabetically.
func listNameCandidates(leaf string, names []string) []candidate {
	leafLower := strings.ToLower(leaf)
	var cands []candidate
	for _, name := range names {
		if leaf != "" && !strings.Contains(strings.ToLower(name), leafLower) {
			continue
		}
		cands = append(cands, candidate{name: name})
	}

	score := func(name string) int {
		nLower := strings.ToLower(name)
		if leafLower == "" {
			return 3
		}
		if strings.HasPrefix(nLower, leafLower) {
			return 0
		}
		// Prefix match on model part after ":"
		if colon := strings.Index(nLower, ":"); colon >= 0 && strings.HasPrefix(nLower[colon+1:], leafLower) {
			return 1
		}
		// Prefix match on basename after "/"
		if slash := strings.LastIndex(nLower, "/"); slash >= 0 && strings.HasPrefix(nLower[slash+1:], leafLower) {
			return 2
		}
		return 3
	}

	sort.SliceStable(cands, func(i, j int) bool {
		si := score(cands[i].name)
		sj := score(cands[j].name)
		if si != sj {
			return si < sj
		}
		return cands[i].name < cands[j].name
	})
	return cands
}

// fetchSessionShortIDs reads the local session store through the facade and
// returns short IDs for all saved sessions, most-recent first. Returns nil on
// failure.
func (m tuiModel) fetchSessionShortIDs() []string {
	// Index only: completion runs on the UI goroutine, so it never waits for
	// a reconcile. Sessions the index does not know yet appear after the next
	// reconcile (picker open, /sessions, resume).
	sessions, _, err := m.facade.ListSessions(sessionclient.SessionScope{All: true}, false)
	if err != nil || len(sessions) == 0 {
		return nil
	}
	ids := make([]string, len(sessions))
	for i, s := range sessions {
		ids[i] = formatShortID(s.ChatID)
	}
	return ids
}

// handleCompletionKey processes picker navigation while it is open with results.
// Returns the updated model and whether the key was consumed.
// For /command completions, Enter is NOT consumed so it falls through to
// handleKey and executes the command directly; Tab always accepts.
func (m tuiModel) handleCompletionKey(msg tea.KeyMsg) (tuiModel, bool) {
	if !m.comp.active {
		return m, false
	}
	if msg.String() == "esc" {
		m.comp = completionState{}
		return m, true
	}
	if len(m.comp.cands) == 0 {
		return m, false
	}
	switch msg.String() {
	case "up", "ctrl+p":
		m.comp.sel = (m.comp.sel - 1 + len(m.comp.cands)) % len(m.comp.cands)
		return m, true
	case "down", "ctrl+n":
		m.comp.sel = (m.comp.sel + 1) % len(m.comp.cands)
		return m, true
	case "tab":
		return m.acceptCompletion(), true
	case "enter":
		// @file: Enter accepts (avoids sending a message with a partial @mention).
		// /command: Enter falls through so handleKey can execute the command.
		if m.comp.kind == compKindCommand {
			return m, false
		}
		return m.acceptCompletion(), true
	case "esc":
		m.comp = completionState{}
		return m, true
	}
	return m, false
}

// acceptCompletion replaces the typed leaf with the selected candidate.
// For @-file dirs and /commands-with-args it inserts a trailing separator
// ("/" or " " respectively) and re-opens the picker; otherwise it closes it.
func (m tuiModel) acceptCompletion() tuiModel {
	if m.comp.sel < 0 || m.comp.sel >= len(m.comp.cands) {
		return m
	}
	c := m.comp.cands[m.comp.sel]
	for i := 0; i < m.comp.leafLen; i++ {
		m.ta, _ = m.ta.Update(tea.KeyMsg{Type: tea.KeyBackspace})
	}
	ins := c.name
	reopen := false
	switch {
	case c.isDir:
		ins += "/"
		reopen = true
	case c.hasArgs:
		ins += " "
		reopen = true
	}
	m.ta.InsertString(ins)
	if reopen {
		m.comp = computeCompletion(m.ta, m.compSources(), m.fetchSessionShortIDs)
	} else {
		m.comp = completionState{}
	}
	return m
}

// completionHeight is the outer (bordered) height of the picker, 0 when closed.
// Must agree with renderCompletion so the layout reserves the right space.
func (m tuiModel) completionHeight() int {
	if !m.comp.active {
		return 0
	}
	if len(m.comp.cands) == 0 {
		return 1 + 2 // "no matches" + border
	}
	rows := len(m.comp.cands)
	if rows > compMaxVisible {
		rows = compMaxVisible + 1 // extra row for the "+N more" line
	}
	return rows + 2
}

// renderCompletion draws the picker box (width matches the input pane).
func (m tuiModel) renderCompletion() string {
	cs := m.comp.cands
	var b strings.Builder
	if len(cs) == 0 {
		b.WriteString(dim2("  no matches"))
	} else {
		start := 0
		if m.comp.sel >= compMaxVisible {
			start = m.comp.sel - compMaxVisible + 1
		}
		end := start + compMaxVisible
		if end > len(cs) {
			end = len(cs)
		}
		for i := start; i < end; i++ {
			name := cs[i].name
			if cs[i].isDir {
				name += "/"
			}
			var row string
			switch {
			case i == m.comp.sel:
				row = lipgloss.NewStyle().Reverse(true).Render(" " + name + " ")
			case cs[i].isDir:
				row = "  " + lipgloss.NewStyle().Foreground(lipgloss.Color("33")).Render(name)
			default:
				row = "  " + lipgloss.NewStyle().Foreground(lipgloss.Color("252")).Render(name)
			}
			b.WriteString(row)
			if i < end-1 {
				b.WriteByte('\n')
			}
		}
		if len(cs) > compMaxVisible {
			b.WriteString("\n" + dim2(sprint("  +%d more", len(cs)-compMaxVisible)))
		}
	}
	return styleCompletionBorder.Width(m.width - 2).Render(b.String())
}
