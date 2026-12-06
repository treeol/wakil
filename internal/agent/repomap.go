package agent

// repomap.go — Repo map: lightweight file-tree outline.
//
// Builds a compact directory-tree outline of the workspace so the agent
// knows the repo layout on the first turn without burning discovery
// subagents. The outline is:
//
//   - Built on each preamble refresh (once per session start or day rollover).
//     v1 does NOT cache on disk or do incremental mtime-based refresh — it
//     rebuilds each time the preamble is rebuilt, which is at most once per
//     day. This is acceptable because the walk is fast (bounded depth, bounded
//     visit count, 5s timeout).
//   - Injected into the preamble as a day-stable summary line (like the
//     memory digest) — a one-line "Repo map: N files, M dirs" pointer,
//     NOT the full outline (which would bloat the prefix).
//   - The full outline is spilled to the tool cache so the agent can
//     read_file it on demand for detail.
//   - Bounded: depth-limited (4 levels: depth 0–3), noise directories skipped
//     (.git, node_modules, vendor, etc.), byte-capped at 32KB, visit-capped
//     at 500 directory listings. Preamble injection uses a 5s timeout;
//     the /repomap command uses a longer 30s timeout for manual rebuilds.
//
// Design decision: directory-tree outline for v1. Symbol-level indexing
// was originally proposed but cut for assumed speed. A spike test
// (spike_document_symbol_test.go) showed gopls cold-index at 353ms on the
// wakil repo — the "too slow" assumption was wrong for Go. Symbol-level
// enrichment is now available via /repomap --symbols (see symbolmap.go).
// The file-tree outline remains the default for broad coverage across
// languages without LSP dependency.

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	wtools "github.com/treeol/wakil/internal/tools"
)

// repoMapMaxDepth is the maximum directory depth to walk (root = depth 0).
const repoMapMaxDepth = 3

// repoMapMaxBytes caps the full outline size. 32KB is enough for a 50k-LOC
// repo's directory tree at depth 3 without flooding context.
const repoMapMaxBytes = 32 * 1024

// repoMapMaxVisits caps the total number of ListDir calls. This bounds the
// traversal work even on a monorepo with thousands of directories.
const repoMapMaxVisits = 500

// repoMapMaxEntriesPerDir caps the number of entries parsed from a single
// ListDir response. A directory with tens of thousands of files (e.g. a
// cache dir, node_modules contents) would otherwise be fully ingested into
// memory before the display cap kicks in. The cap is generous (1000) —
// beyond this, the display cap (maxShow=8) means extra entries only affect
// the "… N more" count, not the actual outline.
const repoMapMaxEntriesPerDir = 1000

// repoMapNoiseDirs are directories that are never included in the outline.
// Dot-prefixed directories are excluded separately by the HasPrefix check
// in walkLevel, so only non-dot noise directories are listed here.
var repoMapNoiseDirs = map[string]bool{
	"node_modules": true, "vendor": true, "__pycache__": true,
	"dist": true, "build": true, "target": true,
	"tmp": true, "coverage": true,
}

// repoMapNoiseSuffixes are file suffixes skipped in the outline.
var repoMapNoiseSuffixes = []string{
	".pyc", ".pyo", ".class", ".o", ".a", ".so", ".dylib", ".dll",
	".exe", ".bin", ".dat", ".db", ".sqlite", ".lock",
}

// RepoMapResult holds the built repo map.
type RepoMapResult struct {
	Outline   string // full outline (spilled to cache for read_file access)
	DirCount  int
	FileCount int
	Partial   bool // true if the walk was cut short by timeout or visit cap
}

// BuildRepoMap walks the workspace directory tree and builds a compact
// outline. Uses the executor for sandbox-safe directory listing.
//
// The outline is a tree of directory names with file names, e.g.:
//
//	cmd/
//	  wakil/
//	    main.go, app_builder.go, …
//	internal/
//	  agent/
//	    app.go, commands.go, …
//	  config/
//	README.md, go.mod, Makefile
func BuildRepoMap(ctx context.Context, exe fileLister) (*RepoMapResult, error) {
	if exe == nil {
		return nil, fmt.Errorf("no executor available")
	}

	var outline strings.Builder
	dirCount := 0
	fileCount := 0
	visits := 0
	partial := false

	err := walkLevel(ctx, exe, ".", 0, &outline, &dirCount, &fileCount, &visits, &partial)
	if err != nil {
		return nil, fmt.Errorf("walk repo: %w", err)
	}

	// Check if context was cancelled during the walk.
	if ctxErr := ctx.Err(); ctxErr != nil {
		partial = true
	}

	// Cap the outline at repoMapMaxBytes.
	outlineStr := outline.String()
	if len(outlineStr) > repoMapMaxBytes {
		outlineStr = truncateUTF8(outlineStr[:repoMapMaxBytes], repoMapMaxBytes)
		outlineStr += fmt.Sprintf("\n… [repo map truncated at %d bytes]", repoMapMaxBytes)
	}

	return &RepoMapResult{
		Outline:   outlineStr,
		DirCount:  dirCount,
		FileCount: fileCount,
		Partial:   partial,
	}, nil
}

// walkLevel lists one directory, writes its files, and recurses into subdirs.
// Depth 0 = root. Stops when depth exceeds repoMapMaxDepth, visit cap is
// reached, or context is cancelled.
func walkLevel(ctx context.Context, exe fileLister, dirPath string, depth int, out *strings.Builder, dirCount, fileCount, visits *int, partial *bool) error {
	if depth > repoMapMaxDepth {
		return nil
	}
	if *visits >= repoMapMaxVisits {
		*partial = true
		return nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		*partial = true
		return nil
	}

	*visits++
	listing, err := exe.ListDir(ctx, dirPath)
	if err != nil {
		if depth == 0 {
			return fmt.Errorf("list root: %w", err)
		}
		return nil // skip directories we can't read (non-root)
	}

	// Parse the listing into dirs and files.
	// Cap the number of entries parsed to avoid ingesting unbounded output
	// from a directory with tens of thousands of files. Beyond the cap, the
	// display cap (maxShow) means extra entries only affect the "… N more"
	// count — we approximate the total via the raw line count.
	var dirs, files []string
	rawLines := strings.Split(listing, "\n")
	totalEntries := 0
	for _, line := range rawLines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		totalEntries++
		if totalEntries > repoMapMaxEntriesPerDir {
			continue // stop parsing, but totalEntries tracks the raw count
		}
		if strings.HasSuffix(line, "/") {
			name := strings.TrimSuffix(line, "/")
			if !repoMapNoiseDirs[name] && !strings.HasPrefix(name, ".") {
				dirs = append(dirs, name)
			}
		} else {
			if !isNoiseFile(line) {
				files = append(files, line)
			}
		}
	}
	sort.Strings(dirs)
	sort.Strings(files)

	indent := strings.Repeat("  ", depth)

	// Write files at this level.
	if len(files) > 0 {
		maxShow := 8
		if depth > 0 {
			maxShow = 6
		}
		shown := files
		if len(shown) > maxShow {
			shown = shown[:maxShow]
		}
		out.WriteString(indent + strings.Join(shown, ", "))
		if len(files) > maxShow {
			out.WriteString(fmt.Sprintf(", … %d more", len(files)-maxShow))
		}
		if totalEntries > repoMapMaxEntriesPerDir {
			out.WriteString(fmt.Sprintf(" (listing capped at %d entries)", repoMapMaxEntriesPerDir))
		}
		out.WriteString("\n")
		*fileCount += len(files)
	}

	// Recurse into subdirectories.
	for _, dir := range dirs {
		*dirCount++
		out.WriteString(indent + dir + "/\n")
		subPath := dir
		if dirPath != "." {
			subPath = dirPath + "/" + dir
		}
		if err := walkLevel(ctx, exe, subPath, depth+1, out, dirCount, fileCount, visits, partial); err != nil {
			return err
		}
	}

	return nil
}

// isNoiseFile returns true for files that should be excluded from the outline.
func isNoiseFile(name string) bool {
	if strings.HasPrefix(name, ".") {
		return true
	}
	for _, suffix := range repoMapNoiseSuffixes {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return false
}

// repoMapStablePath returns a stable toolcache path for a repo-map outline.
// The name is derived from the workspace and a short hash of the outline
// content, so the same repo state in the same directory always yields the
// same path (unlike SpillToCache's random suffix, which would make
// messages[0] differ per session and break the prompt-cache prefix).
// Empty when the toolcache dir is unavailable.
func repoMapStablePath(toolCacheDir string, exe fileLister, outline string) string {
	if strings.TrimSpace(outline) == "" || toolCacheDir == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(repoMapWorkspace(exe) + "\x00" + outline))
	return filepath.Join(toolCacheDir, fmt.Sprintf("repo-map-%x.txt", sum[:8]))
}

// repoMapToolCacheDir resolves the stable-spill directory for injectRepoMap.
// wtools.ToolCacheRoot is the exported root; the stable file lives directly
// under it (a chat-scoped dir would embed the per-session chatID and break
// cache byte-identity). Empty when unavailable.
func repoMapToolCacheDir() string {
	return wtools.ToolCacheRoot()
}

// repoMapWorkspace returns the workspace string hashed into the stable path.
// fileLister has no Cwd method, so prefer the Executor's Cwd when available.
func repoMapWorkspace(exe fileLister) string {
	if c, ok := exe.(interface{ Cwd() string }); ok {
		return c.Cwd()
	}
	return ""
}

// injectRepoMap builds the repo map and injects a summary line into the
// preamble parts. The full outline is spilled to cache at a stable path.
// Returns the summary line (or "" if no map could be built).
func injectRepoMap(ctx context.Context, exe fileLister, chatID string) string {
	result, err := BuildRepoMap(ctx, exe)
	if err != nil || result == nil {
		return ""
	}

	// Spill the full outline to a stable path (workspace+content hash, no
	// chatID and no random suffix) and name that path in the preamble line.
	// Unlike SpillToCache's per-chat random suffix, the stable path depends
	// only on workspace and outline content, so the line stays byte-identical
	// for two sessions started in the same directory with the same repo
	// state (v0.8.26 Block 3) while the model can still reach the outline
	// via read_file (served by the toolcache host intercept). Writing is
	// best-effort and atomic via temp+rename: on failure the path is not
	// advertised.
	stablePath := repoMapStablePath(repoMapToolCacheDir(), exe, result.Outline)
	if stablePath != "" {
		if err := os.MkdirAll(filepath.Dir(stablePath), 0o700); err != nil {
			stablePath = ""
		} else if tmp, err := os.CreateTemp(filepath.Dir(stablePath), ".repo-map-*.tmp"); err != nil {
			stablePath = ""
		} else {
			tmpName := tmp.Name()
			if _, err := tmp.Write([]byte(result.Outline)); err != nil {
				_ = tmp.Close()
				_ = os.Remove(tmpName)
				stablePath = ""
			} else if err := tmp.Close(); err != nil {
				_ = os.Remove(tmpName)
				stablePath = ""
			} else if err := os.Rename(tmpName, stablePath); err != nil {
				_ = os.Remove(tmpName)
				stablePath = ""
			}
		}
	}

	line := fmt.Sprintf("Repo map: %d files in %d directories (depth ≤%d).",
		result.FileCount, result.DirCount, repoMapMaxDepth)
	if result.Partial {
		line += " (partial — some directories skipped)"
	}
	if stablePath != "" {
		line += " Full outline at: " + stablePath
	}
	return line
}

// handleRepoMapCommand handles the /repomap slash command. It rebuilds the
// repo map and returns a summary with a preview.
func handleRepoMapCommand(ctx context.Context, app *App) (string, error) {
	if app == nil || app.Exec == nil {
		return "", fmt.Errorf("no executor available")
	}

	repoCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	result, err := BuildRepoMap(repoCtx, app.Exec)
	if err != nil {
		return "", fmt.Errorf("build repo map: %w", err)
	}

	spillPath := wtools.SpillToCache(app.chatID(), "repo_map", result.Outline)

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Repo map: %d files in %d directories (depth ≤%d).",
		result.FileCount, result.DirCount, repoMapMaxDepth))
	if result.Partial {
		sb.WriteString(" (partial — some directories skipped)")
	}
	sb.WriteString("\n\n")
	if spillPath != "" {
		sb.WriteString(fmt.Sprintf("Full outline at: %s\n\n", spillPath))
	}
	// Show the first 2KB of the outline as a preview.
	preview := result.Outline
	if len(preview) > 2048 {
		preview = truncateUTF8(preview[:2048], 2048) + "…"
	}
	sb.WriteString(preview)
	return sb.String(), nil
}
