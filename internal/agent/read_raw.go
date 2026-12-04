package agent

// read_raw (0.8.24, Block 2): fetch exact passages of a condensed tool
// result by line range, so digest pointers resolve. The raw result is
// stored in the toolcache spill (today's spill IS the ref); read_raw
// reads it back through the existing host-cache confinement — NOT
// through read_file, whose toolcache intercept exists for full reads
// but whose windowed executor path is the wrong primitive for a
// 400-line bounded window.
//
// read_raw is gated advertisement: the schema is included in the
// outgoing tools array ONLY when the reader is enabled OR has produced a
// spill this session (see readerSchemaAdvertised). The handler itself is
// unconditional — a model that calls read_raw with a valid own-toolcache
// ref always gets the window.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/treeol/wakil/internal/proxy"
	wtools "github.com/treeol/wakil/internal/tools"
)

// reader schema bounds.
const (
	// readRawMaxLines caps one read_raw window (server-side, not
	// prompt-side).
	readRawMaxLines = 400
	// readRawMaxBytes caps one read_raw window in bytes (line-safe cut).
	readRawMaxBytes = 32 * 1024
)

// readRawToolDef is the OpenAI tool definition for read_raw. Kept in this
// file (not in the static catalog) because it is advertised dynamically:
// only when the reader is enabled or has produced a spill this session.
func readRawToolDef() proxy.Tool {
	return proxy.Tool{
		Type: "function",
		Function: proxy.ToolFunction{
			Name:        "read_raw",
			Description: "Read a line window of a condensed tool result's raw spill. Use when a digest's line pointers are not enough — fetch the exact passage before acting on it.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"ref":{"type":"string","description":"Absolute toolcache spill path (from the [full content at: PATH] ref in the condensed result)."},"start_line":{"type":"integer","description":"1-based line to start from (default 1)."},"end_line":{"type":"integer","description":"1-based inclusive line to end at (default start_line+399)."}}}`),
		},
	}
}

// readerSchemaAdvertised reports whether the read_raw schema should be in
// the outgoing tools array. The ref stays reachable after
// /model reader off (spills already produced), and a session with the
// reader off carries a byte-identical tools array (golden).
func (a *App) readerSchemaAdvertised() bool {
	if a.EffectiveReaderModel() != "" {
		return true
	}
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	return a.readerCalls > 0 || a.readerRawBytes > 0
}

// withReaderTool returns tools with the read_raw schema appended (copy —
// never mutates the underlying slice, which is shared across turns).
func withReaderTool(tools []proxy.Tool) []proxy.Tool {
	out := make([]proxy.Tool, 0, len(tools)+1)
	out = append(out, tools...)
	out = append(out, readRawToolDef())
	return out
}

// handleReadRaw fetches a bounded line window of a toolcache spill.
// Args: ref (absolute spill path), start_line (1-based, default 1),
// end_line (1-based inclusive, default start_line+399 — no whole-file
// mode). Bounds, enforced server-side: 400 lines max per call, 32 KiB max
// per call (line-safe cut, marker notes the cut); end < start /
// start < 1 rejected. Confinement is OwnToolCachePath (this session's
// chat dir only) PLUS the os.Root read in ReadHostCacheFile — the same
// two-layer confinement search_files uses. A dangling ref (pruned or
// expired spill) is a clean ERROR, never a panic. Results carry line
// numbers, so digest pointers resolve exactly.
func (a *App) handleReadRaw(tc proxy.ToolCall) string {
	var args struct {
		Ref       string `json:"ref"`
		StartLine int    `json:"start_line"`
		EndLine   int    `json:"end_line"`
	}
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		return fmt.Sprintf("ERROR: could not parse arguments: %v", err)
	}
	if args.Ref == "" {
		return "ERROR: ref is required"
	}
	start := args.StartLine
	if start < 0 {
		return "ERROR: start_line must be >= 1"
	}
	if start == 0 {
		// 0/absent = default 1. An explicit start_line of 0 is
		// indistinguishable from absent in JSON arg parsing — the same
		// rule read_file uses (Limit==0 means no window).
		start = 1
	}
	end := args.EndLine
	if end == 0 {
		end = start + readRawMaxLines - 1
	}
	// start > end. (start<1 is handled by the default-1 rule above;
	// negatives are rejected before that.)
	if end < start {
		return "ERROR: end_line must be >= start_line"
	}
	if end-start+1 > readRawMaxLines {
		return fmt.Sprintf("ERROR: window is %d lines, max is %d — narrow the range", end-start+1, readRawMaxLines)
	}
	// Own-toolcache confinement (this session's chat dir only).
	chatID := a.chatID()
	if !wtools.OwnToolCachePath(chatID, args.Ref) {
		return "ERROR: ref is not in this session's tool cache — copy the path verbatim from the condensed result's [full content at: PATH] ref"
	}
	// Bounded read, hard-capped at readRawMaxBytes.
	content, _, err := wtools.ReadHostCacheFileBounded(args.Ref, readRawMaxBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "ERROR: spill no longer available (pruned or expired) — the raw result cannot be recovered"
		}
		return "ERROR: " + err.Error()
	}
	// Line window.
	lines := strings.Split(content, "\n")
	// Trailing-newline element is not a real line.
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	total := len(lines)
	if start > total {
		return fmt.Sprintf("ERROR: start_line %d is past end of spill (%d lines)", start, total)
	}
	if end > total {
		end = total
	}
	window := lines[start-1 : end]
	body := formatFileViewOffset(window, start)
	if len(body) > readRawMaxBytes {
		// The read was capped, so this is defence in depth: enforce the
		// byte cap line-safely anyway.
		var kept []string
		used := 0
		for _, l := range window {
			if used+len(l)+8 > readRawMaxBytes { // +digits+tab+newline slack
				kept = append(kept, fmt.Sprintf("[... window cut at %d bytes — narrow the range ...]", readRawMaxBytes))
				break
			}
			kept = append(kept, l)
			used += len(l) + 1
		}
		body = formatFileViewOffset(kept, start)
	}
	a.stateMu.Lock()
	a.readRawCalls++
	a.stateMu.Unlock()
	return body
}

// formatFileViewOffset renders window lines with their true spill line
// numbers (first line = start). Mirrors formatFileView's cat -n style
// but with an explicit starting line.
func formatFileViewOffset(window []string, start int) string {
	var b strings.Builder
	for i, line := range window {
		fmt.Fprintf(&b, "%6d\t%s\n", start+i, line)
	}
	return strings.TrimRight(b.String(), "\n")
}
