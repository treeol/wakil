package lsp

import (
	"context"
	"fmt"
	"sync"
)

// ─── File synchronization (Decision 3, R3) ────────────────────────────────────
//
// File-sync discipline (panel-folded):
//   - didOpen on first touch of a file (before any query).
//   - didChange (full sync) after every edit_file/write_file.
//   - run_shell lazy invalidation (R3): after a non-read-only shell command,
//     mark all open files dirty (a flag, no I/O). On the NEXT query touching a
//     dirty file, read it and compare against the last-synced content. If
//     different, send didChange from disk before issuing the request. If
//     identical, clear the flag.
//   - For unopened files the shell created/deleted: one batched
//     workspace/didChangeWatchedFiles after the non-read-only shell.
//
// INVARIANT (panel-folded): the byte sequence used for offset computation is
// identical to the byte sequence sent in didOpen/didChange. didChange reads
// the file via the executor (same filesystem gopls sees) and sends the exact
// bytes — no normalization, no BOM-stripping, no CRLF conversion.

// fileSyncState tracks one open document's sync state.
type fileSyncState struct {
	version    int32
	content    string // last-synced content (for didChange full sync)
	languageID string
}

// fileSyncManager tracks open documents and dirty flags for one server.
type fileSyncManager struct {
	mu       sync.Mutex
	docs     map[string]*fileSyncState // keyed by container URI
	dirty    map[string]bool           // container URI → dirty flag (run_shell resync)
	dirtyGen map[string]uint64         // container URI → dirty generation (run_shell resync)
	uriLocks map[string]*sync.Mutex    // per-URI serialization
}

func newFileSyncManager() *fileSyncManager {
	return &fileSyncManager{
		docs:     make(map[string]*fileSyncState),
		dirty:    make(map[string]bool),
		dirtyGen: make(map[string]uint64),
		uriLocks: make(map[string]*sync.Mutex),
	}
}

// lockURI serializes operations on a single URI. f.mu guards only the
// uriLocks lookup and is released before the URI mutex is taken.
func (f *fileSyncManager) lockURI(uri string) func() {
	f.mu.Lock()
	if f.uriLocks == nil {
		f.uriLocks = make(map[string]*sync.Mutex)
	}
	m, ok := f.uriLocks[uri]
	if !ok {
		m = &sync.Mutex{}
		f.uriLocks[uri] = m
	}
	f.mu.Unlock()
	m.Lock()
	return m.Unlock
}

// clearDirtyIfGen deletes the dirty flag only if no markDirty arrived
// since gen was snapshot. Caller must hold f.mu.
func (f *fileSyncManager) clearDirtyIfGen(uri string, gen uint64) {
	if f.dirtyGen[uri] == gen {
		delete(f.dirty, uri)
	}
}

// ensureOpen sends didOpen if the file hasn't been opened yet, reading content
// via the executor. Returns the container URI and the synchronized content.
func (f *fileSyncManager) ensureOpen(ctx context.Context, srv *Server, hostPath, languageID string) (string, string, error) {
	uri, err := srv.mgr.exec.HostPathToURI(hostPath)
	if err != nil {
		return "", "", fmt.Errorf("URI translation: %w", err)
	}
	unlock := f.lockURI(uri)
	defer unlock()
	return f.ensureOpenLocked(ctx, srv, hostPath, languageID, uri)
}

// ensureOpenLocked is ensureOpen with the per-URI lock already held.
func (f *fileSyncManager) ensureOpenLocked(ctx context.Context, srv *Server, hostPath, languageID, uri string) (string, string, error) {
	f.mu.Lock()
	if doc, ok := f.docs[uri]; ok {
		content := doc.content
		f.mu.Unlock()
		return uri, content, nil
	}
	f.mu.Unlock()

	// Read file content via the executor (same filesystem gopls sees).
	// Read outside f.mu (but under the per-URI lock).
	content, err := srv.mgr.exec.ReadFile(ctx, hostPath)
	if err != nil {
		return "", "", fmt.Errorf("reading file for didOpen: %w", err)
	}

	version := int32(1)
	doc := &fileSyncState{
		version:    version,
		content:    content,
		languageID: languageID,
	}

	// Send didOpen before storing, so no concurrent caller (even one not
	// holding the URI lock for a direct docs lookup) observes an un-opened doc.
	if err := srv.didOpenVersioned(ctx, uri, languageID, content, version); err != nil {
		return "", "", fmt.Errorf("didOpen: %w", err)
	}

	f.mu.Lock()
	if existing, ok := f.docs[uri]; ok {
		existingContent := existing.content
		f.mu.Unlock()
		return uri, existingContent, nil
	}
	f.docs[uri] = doc
	f.mu.Unlock()
	return uri, content, nil
}

// notifyChange sends didChange with the current disk content (full sync).
// Called after edit_file/write_file succeeds.
func (f *fileSyncManager) notifyChange(ctx context.Context, srv *Server, hostPath string) error {
	uri, err := srv.mgr.exec.HostPathToURI(hostPath)
	if err != nil {
		return fmt.Errorf("URI translation: %w", err)
	}
	unlock := f.lockURI(uri)
	defer unlock()

	f.mu.Lock()
	_, ok := f.docs[uri]
	gen := f.dirtyGen[uri]
	f.mu.Unlock()
	if !ok {
		// File wasn't open — open it first, then no didChange needed.
		// Use the Locked helper: we already hold the per-URI lock.
		_, _, err := f.ensureOpenLocked(ctx, srv, hostPath, "", uri)
		return err
	}

	// Read the current disk content outside f.mu (same bytes gopls will see).
	content, err := srv.mgr.exec.ReadFile(ctx, hostPath)
	if err != nil {
		return fmt.Errorf("reading file for didChange: %w", err)
	}

	f.mu.Lock()
	doc, ok := f.docs[uri]
	if !ok {
		f.mu.Unlock()
		_, _, err := f.ensureOpenLocked(ctx, srv, hostPath, "", uri)
		return err
	}
	nextVer := doc.version + 1
	f.mu.Unlock()

	if err := srv.didChangeVersioned(ctx, uri, content, nextVer); err != nil {
		f.mu.Lock()
		f.dirty[uri] = true
		f.mu.Unlock()
		return err
	}

	f.mu.Lock()
	if d, ok := f.docs[uri]; ok {
		d.version = nextVer
		d.content = content
	}
	f.clearDirtyIfGen(uri, gen)
	f.mu.Unlock()
	return nil
}

// markDirty marks all open files dirty (after a non-read-only run_shell).
// No I/O — just sets flags.
func (f *fileSyncManager) markDirty() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for uri := range f.docs {
		f.dirty[uri] = true
		f.dirtyGen[uri]++
	}
}

// syncIfDirty checks if a file is dirty and re-syncs it if the content
// changed since the last sync. Called before issuing a query on that file.
// Returns whether a resync happened and the current synchronized content.
func (f *fileSyncManager) syncIfDirty(ctx context.Context, srv *Server, uri string) (bool, string, error) {
	unlock := f.lockURI(uri)
	defer unlock()
	return f.syncIfDirtyLocked(ctx, srv, uri)
}

// syncIfDirtyLocked is syncIfDirty with the per-URI lock already held.
func (f *fileSyncManager) syncIfDirtyLocked(ctx context.Context, srv *Server, uri string) (bool, string, error) {
	f.mu.Lock()
	doc, ok := f.docs[uri]
	if !ok {
		// File was deleted from our tracking — clear dirty and skip.
		delete(f.dirty, uri)
		f.mu.Unlock()
		return false, "", nil
	}
	if !f.dirty[uri] {
		content := doc.content
		f.mu.Unlock()
		return false, content, nil
	}
	// Snapshot generation BEFORE ReadFile so a markDirty racing the read
	// is never lost.
	gen := f.dirtyGen[uri]

	// Translate URI back to host path to read the file.
	hostPath, err := srv.mgr.exec.URIToHostPath(uri)
	if err != nil {
		// Can't translate (e.g. GOROOT path) — clear dirty, skip.
		content := doc.content
		f.clearDirtyIfGen(uri, gen)
		f.mu.Unlock()
		return false, content, nil
	}

	// Capture version for concurrent-write guard.
	version := doc.version
	f.mu.Unlock()

	// Read the file on disk (outside f.mu, under the per-URI lock).
	content, err := srv.mgr.exec.ReadFile(ctx, hostPath)
	if err != nil {
		// File may have been deleted — clear dirty, skip.
		f.mu.Lock()
		f.clearDirtyIfGen(uri, gen)
		var prev string
		if d, ok := f.docs[uri]; ok {
			prev = d.content
		}
		f.mu.Unlock()
		return false, prev, nil
	}

	// Re-check state under f.mu.
	f.mu.Lock()
	doc, ok = f.docs[uri]
	if !ok {
		f.clearDirtyIfGen(uri, gen)
		f.mu.Unlock()
		return false, "", nil
	}

	// Version guard: if another sync already updated the content,
	// our read is stale — skip to avoid regressing content.
	if doc.version != version {
		latest := doc.content
		f.clearDirtyIfGen(uri, gen)
		f.mu.Unlock()
		return false, latest, nil
	}

	if content == doc.content {
		// File unchanged since last sync — clear dirty, skip.
		f.clearDirtyIfGen(uri, gen)
		f.mu.Unlock()
		return false, content, nil
	}

	// File changed — send didChange (outside f.mu) BEFORE committing
	// doc.version/doc.content. On error leave content unchanged and
	// keep dirty set so the next query retries.
	nextVer := doc.version + 1
	prevContent := doc.content
	f.mu.Unlock()

	if err := srv.didChangeVersioned(ctx, uri, content, nextVer); err != nil {
		f.mu.Lock()
		f.dirty[uri] = true
		f.mu.Unlock()
		return false, prevContent, err
	}

	f.mu.Lock()
	if d, ok := f.docs[uri]; ok {
		d.version = nextVer
		d.content = content
	}
	f.clearDirtyIfGen(uri, gen)
	f.mu.Unlock()

	return true, content, nil
}

// syncSnapshot ensures hostPath is open and up to date in the server, returning
// the container URI and the exact synchronized content bytes.
func (f *fileSyncManager) syncSnapshot(ctx context.Context, srv *Server, hostPath, languageID string) (string, string, error) {
	uri, content, err := f.ensureOpen(ctx, srv, hostPath, languageID)
	if err != nil {
		return "", "", err
	}
	_, syncedContent, err := f.syncIfDirty(ctx, srv, uri)
	if err != nil {
		return "", "", err
	}
	// If syncIfDirty succeeded, syncedContent is authoritative whenever
	// uri is tracked — even when it is "" (file truncated to empty).
	f.mu.Lock()
	_, tracked := f.docs[uri]
	f.mu.Unlock()
	if tracked {
		content = syncedContent
	}
	return uri, content, nil
}

// batchNotifyWatchedFiles sends workspace/didChangeWatchedFiles for unopened
// files that may have been created/deleted/modified by run_shell.
// This is fire-and-forget — gopls invalidates its disk-cached snapshot.
func (f *fileSyncManager) batchNotifyWatchedFiles(ctx context.Context, srv *Server) error {
	// We don't know which files the shell touched, so we send a broad
	// notification for the workspace root. gopls re-stats everything.
	// This is infrequent (only after non-read-only shells) and the server
	// handles it efficiently.
	rootURI := srv.mgr.rootURI
	params := DidChangeWatchedFilesParams{
		Changes: []FileEvent{
			{URI: rootURI, Type: FileChanged},
		},
	}
	// Lock to safely read srv.conn (matching DidOpen/DidChange pattern).
	// spawn/markDead replace srv.conn under srv.mu, so we must capture it
	// under the lock to avoid a data race.
	srv.mu.Lock()
	conn := srv.conn
	state := srv.state
	srv.mu.Unlock()

	if conn == nil || state == StateDead || state == StateDraining {
		return nil // server not running — fire-and-forget, skip silently
	}
	return conn.notify("workspace/didChangeWatchedFiles", params)
}

// ─── Language detection ─────────────────────────────────────────────────────

// detectLanguage returns the LSP language ID for a file extension.
func detectLanguage(path string) string {
	ext := ext(path)
	switch ext {
	case ".go":
		return "go"
	case ".rs":
		return "rust"
	case ".ts", ".tsx":
		return "typescript"
	case ".js", ".jsx":
		return "javascript"
	case ".py":
		return "python"
	case ".c", ".h":
		return "c"
	case ".cpp", ".hpp", ".cc":
		return "cpp"
	case ".java":
		return "java"
	}
	return ""
}

func ext(path string) string {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '.' {
			return path[i:]
		}
		if path[i] == '/' {
			break
		}
	}
	return ""
}

// resolveToPosition is the high-level resolution entry point used by the LSP tools.
// It takes a host path, 1-based line, and optional symbol name, and returns
// the LSP Position (or an ambiguous candidate list).
func (m *Manager) resolveToPosition(ctx context.Context, srv *Server, hostPath string, line int, symbol string) (Position, *ResolveResult, error) {
	// Ensure the file is open and up to date, reusing the exact synchronized
	// snapshot bytes for offset computation (eliminates redundant ReadFile + TOCTOU).
	languageID := detectLanguage(hostPath)
	_, content, err := srv.fileSync().syncSnapshot(ctx, srv, hostPath, languageID)
	if err != nil {
		return Position{}, nil, err
	}

	// Split into lines and get the target line (0-based).
	lines := splitLines(content)
	lineIdx := line - 1 // 1-based → 0-based
	if lineIdx < 0 || lineIdx >= len(lines) {
		return Position{}, nil, fmt.Errorf("line %d out of range (file has %d lines)", line, len(lines))
	}
	lineContent := lines[lineIdx]

	// If no symbol provided, return the start of the line.
	if symbol == "" {
		return Position{Line: uint32(lineIdx), Character: 0}, nil, nil
	}

	// Resolve the symbol on the line.
	res := resolvePosition(lineContent, uint32(lineIdx), symbol, srv.Encoding())
	if res.Ambiguous {
		return Position{}, &res, nil
	}
	return res.Position, nil, nil
}

func splitLines(content string) []string {
	return splitOnNewlines(content)
}

// splitOnNewlines splits on \n (handling \r\n by stripping \r).
func splitOnNewlines(content string) []string {
	lines := []string{}
	start := 0
	for i := 0; i < len(content); i++ {
		if content[i] == '\n' {
			line := content[start:i]
			// Strip trailing \r for CRLF files.
			if len(line) > 0 && line[len(line)-1] == '\r' {
				line = line[:len(line)-1]
			}
			lines = append(lines, line)
			start = i + 1
		}
	}
	if start < len(content) {
		line := content[start:]
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		lines = append(lines, line)
	}
	return lines
}

// ─── Manager file-sync wiring ───────────────────────────────────────────────

// EnsureManagerForFile ensures the LSP server for the file's language is running,
// and returns the server + the file's container URI. Used by the LSP tools.
func (m *Manager) EnsureManagerForFile(ctx context.Context, hostPath string) (*Server, string, error) {
	lang := detectLanguage(hostPath)
	if lang == "" {
		return nil, "", fmt.Errorf("unsupported file type: %s", hostPath)
	}
	srv, err := m.EnsureServer(ctx, lang)
	if err != nil {
		return nil, "", err
	}
	return srv, "", nil
}

// NotifyChange is called after edit_file/write_file to sync the file to gopls.
func (m *Manager) NotifyChange(ctx context.Context, hostPath string) {
	srv, _, err := m.EnsureManagerForFile(ctx, hostPath)
	if err != nil || srv == nil {
		return
	}
	_ = srv.fileSync().notifyChange(ctx, srv, hostPath)
}

// MarkOpenFilesDirty is called after a non-read-only run_shell (R3 lazy invalidation).
func (m *Manager) MarkOpenFilesDirty() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, srv := range m.servers {
		srv.fileSync().markDirty()
	}
}

// BatchNotifyWatchedFiles sends didChangeWatchedFiles for all servers.
func (m *Manager) BatchNotifyWatchedFiles(ctx context.Context) {
	m.mu.Lock()
	servers := make([]*Server, 0, len(m.servers))
	for _, srv := range m.servers {
		servers = append(servers, srv)
	}
	m.mu.Unlock()

	for _, srv := range servers {
		_ = srv.fileSync().batchNotifyWatchedFiles(ctx, srv)
	}
}

// ─── Server fileSync field ──────────────────────────────────────────────────
//
// The fileSync manager is per-server. We initialize it lazily in newServerLocked.

// fileSync returns the server's file-sync manager, initializing it lazily.
func (s *Server) fileSync() *fileSyncManager {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fs == nil {
		s.fs = newFileSyncManager()
	}
	return s.fs
}
