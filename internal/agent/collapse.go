package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/treeol/wakil/internal/memory"
	"github.com/treeol/wakil/internal/proxy"
	wtools "github.com/treeol/wakil/internal/tools"
)

// appendConv appends msgs to a.Conv under convMu, stamping Turn=a.curTurn on
// any message that has Turn==0. All in-turn appends go through here so every
// message of a request carries the same turn number.
//
// When context pruning is enabled, the copies stored in Conv have every
// rating tag stripped from assistant content, and prune bookkeeping is
// recorded against the appended messages (round ids, ratings, bytes). When
// pruning is off, the append is exactly the master append: content verbatim,
// no bookkeeping.
func (a *App) appendConv(msgs ...proxy.Message) {
	raw := msgs
	if a.pruneEnabled() {
		a.stateMu.RLock()
		priorMax := a.roundSeq
		a.stateMu.RUnlock()
		// Parse ratings from the ORIGINAL content, then strip for storage.
		a.recordRoundRating(raw, priorMax)
		msgs = stripAssistantTags(msgs)
	}
	for i := range msgs {
		if msgs[i].Turn == 0 {
			msgs[i].Turn = a.curTurn
		}
	}
	// The synthetic pre-load pair is marked Turn:-1 by SendOutcome (it
	// must stay out of turn spans so it never becomes the "U" of turn
	// 1). Normalise it to Turn 0 here, after stamping, so the message
	// keeps a Turn the projection skips and provider code reads
	// as preamble-adjacent.
	for i := range msgs {
		if msgs[i].Turn == -1 {
			msgs[i].Turn = 0
		}
	}
	a.convMu.Lock()
	convIdx := len(a.Conv)
	a.Conv = append(a.Conv, msgs...)
	a.convMu.Unlock()
	if a.pruneEnabled() {
		a.recordAssistantRound(msgs, convIdx)
		a.recordToolResultBytes(msgs)
		a.recordReread(msgs)
	}
}

// recordReread counts reads (read_file/read_file_full) whose path was
// already read in a pruned round of the same chat and logs a TUI line. A
// read whose path was pruned by a MODEL mark becomes locked; a Wakil-only
// prune (superseded, emergency, auto) does not lock.
func (a *App) recordReread(msgs []proxy.Message) {
	a.stateMu.RLock()
	pruned := map[string]int{} // path -> round id (model-marked rounds only)
	for id, rec := range a.pruneRounds {
		if rec.Pruned && modelMarkedPruned(rec) {
			for _, p := range rec.ReadPaths {
				pruned[p] = id
			}
		}
	}
	a.stateMu.RUnlock()
	if len(pruned) == 0 {
		return
	}
	locked := false
	for _, m := range msgs {
		for _, tc := range m.ToolCalls {
			if !readToolNames[tc.Function.Name] {
				continue
			}
			for _, p := range extractPaths(tc.Function.Arguments) {
				if roundID, ok := pruned[p]; ok {
					a.stateMu.Lock()
					a.pruneReread++
					a.stateMu.Unlock()
					fmt.Fprintln(a.Out, Dim(fmt.Sprintf("· reread %s (was pruned in r%d)", p, roundID)))
					// A second reread of an already locked path is an
					// ordinary reread: the lock already exists, so it
					// prints no line and no new TUI entry.
					if a.lockPath(p, roundID) {
						locked = true
					}
				}
			}
		}
	}
	if locked {
		fmt.Fprintln(a.Out, Dim("· locked (reread after prune — round stays in context)"))
	}
}

// stripAssistantTags removes every rating tag from assistant content so tags
// never reach Conv or the wire. Only tool-call rounds' assistant text is
// affected; the call itself is untouched.
func stripAssistantTags(msgs []proxy.Message) []proxy.Message {
	if len(msgs) == 0 {
		return msgs
	}
	out := make([]proxy.Message, len(msgs))
	copy(out, msgs)
	for i := range out {
		if out[i].Role != "assistant" || out[i].Content == nil || *out[i].Content == "" {
			continue
		}
		stripped := stripPruneTags(*out[i].Content)
		if stripped != *out[i].Content {
			c := stripped
			out[i].Content = &c
		}
	}
	return out
}

// CollapseRecord records that a finished request's working set (or a mid-turn
// prefix of the active request) was archived to disk and replaced in the
// projection by a note pointing to the archive.
type CollapseRecord struct {
	Turn    int    `json:"turn"`
	Archive string `json:"archive"` // spill path of the full W render
	WBytes  int    `json:"w_bytes"` // size of the working set (W)
	Note    string `json:"note"`    // deterministic note appended to A (or U when Partial)
	// Findings is the "Findings so far" part (buildFindings): files read with
	// requested line ranges, files written, failed command names with exit
	// status, the agent's own last notes, and the archive search hint. Built
	// by code from the archived range; never holds tool-result content.
	Findings       string    `json:"findings,omitempty"`
	At             time.Time `json:"at"`                         // when the collapse happened
	Partial        bool      `json:"partial,omitempty"`          // true = mid-turn prefix collapse; false = full finished turn
	BoundaryCallID string    `json:"boundary_call_id,omitempty"` // tool_call ID of the first kept assistant message; both writers archive w = s.first+1 .. tailStart-1 so the projection elides exactly w.
	Summary        string    `json:"summary,omitempty"`          // model-supplied checkpoint summary
	NextSteps      string    `json:"next_steps,omitempty"`       // model-supplied continuation plan
	MemoryKey      string    `json:"memory_key,omitempty"`       // mid-tier memory index entry for this archive (auto)
	StashKey       string    `json:"stash_key,omitempty"`        // model-named memory stash for this collapse (optional)
	StashDesc      string    `json:"stash_desc,omitempty"`       // one-line description of the model-named stash
	// AnswerExcerpt is a deterministic excerpt (≤ answerExcerptBytes, UTF-8
	// safe) of the turn's FINAL clean assistant message — the "what did this
	// request conclude" recall target. Provenance: pipeline-extracted at
	// collapse time, never model-authored (the model's Summary stays a
	// separate field; the two are never merged or overwritten into each
	// other). Used by degraded pointers and the memory index; NOT repeated in
	// tail notes because the tail projection already carries the answer
	// itself. Empty for partial records (no final answer exists mid-turn)
	// and for old records persisted before the field existed.
	AnswerExcerpt string `json:"answer_excerpt,omitempty"`
	// IndexRefreshFailed: the last re-put of MemoryKey failed; the retained
	// entry may be stale (older archive reference, no latest summary).
	IndexRefreshFailed bool `json:"index_refresh_failed,omitempty"`
	// Stash outcome flags for the LAST stash attempt on this record:
	// StashRefused — requested memory_key refused by namespacing.
	// StashWriteFailed — requested memory_key failed to write (store
	// unavailable or PutActive error). Mutually exclusive with success.
	StashRefused     bool `json:"stash_refused,omitempty"`
	StashWriteFailed bool `json:"stash_write_failed,omitempty"`
	// StashKeptFromPrior: the last attempt refused/failed, so StashKey
	// points at an EARLIER stash on this turn (not the requested one).
	StashKeptFromPrior bool `json:"stash_kept_from_prior,omitempty"`
}

// span is the first and last index in a.Conv for messages of a given turn.
type span struct {
	first, last int
}

// turnSpansFromSlice computes the first/last index in conv for each turn > 0.
// Messages with Turn==0 (preamble, summary, handoff seed, legacy) are not in
// the map. Callers must hold convMu (RLock or Lock) or pass an owned snapshot.
func turnSpansFromSlice(conv []proxy.Message) map[int]span {
	spans := map[int]span{}
	for i, m := range conv {
		if m.Turn > 0 {
			s, ok := spans[m.Turn]
			if !ok {
				spans[m.Turn] = span{first: i, last: i}
			} else {
				s.last = i
				spans[m.Turn] = s
			}
		}
	}
	return spans
}

// renderWorkingSet renders the full working set (W) of a turn as a string
// for archiving to disk. The rendering includes tool-call arguments and tool
// results verbatim — it is the complete record the model can read_file back.
func renderWorkingSet(w []proxy.Message) string {
	var b strings.Builder
	for _, m := range w {
		b.WriteString("--- ")
		b.WriteString(m.Role)
		if m.Name != "" {
			b.WriteString(" (")
			b.WriteString(m.Name)
			b.WriteString(")")
		}
		b.WriteString(" ---\n")
		if m.Content != nil && *m.Content != "" {
			b.WriteString(*m.Content)
			b.WriteString("\n")
		}
		if len(m.ToolCalls) > 0 {
			for _, tc := range m.ToolCalls {
				b.WriteString("tool_call: ")
				b.WriteString(tc.Function.Name)
				b.WriteString("\n")
				b.WriteString("arguments: ")
				b.WriteString(tc.Function.Arguments)
				b.WriteString("\n")
			}
		}
		if m.ToolCallID != "" {
			b.WriteString("tool_call_id: ")
			b.WriteString(m.ToolCallID)
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}
	return b.String()
}

// maxNotePaths is the SHARED path budget across the "write targets:" and
// "read:" lines with WRITE PRIORITY — write targets are always kept first
// (a read-heavy turn cannot crowd them out; the converse CAN happen when
// writes alone fill the budget). One budget, not one per category.
const maxNotePaths = 12

// countAutoRounds counts automatic Mashura rounds in msgs: a user-role
// message carrying the auto-counsel header, or a legacy tool call whose id
// carries the magic or auto-counsel prefix.
func countAutoRounds(w []proxy.Message) int {
	autoRounds := 0
	for _, m := range w {
		if m.Role == "user" && m.Content != nil && strings.Contains(*m.Content, autoCounselResultHeader) {
			autoRounds++
		}
		for _, tc := range m.ToolCalls {
			if IsAutoRoundCallID(tc.ID) {
				autoRounds++
			}
		}
	}
	return autoRounds
}

// IsAutoRoundCallID reports whether a tool-call id marks a call injected by
// Wakil itself for an automatic Mashūra round: the current prefix, or the
// "auto-counsel-" id of sessions saved before 0.8.3.
func IsAutoRoundCallID(id string) bool {
	return strings.HasPrefix(id, magicToolCallPrefix) || strings.HasPrefix(id, "auto-counsel-")
}

// buildCollapseNote builds the deterministic note appended to A in the
// projection. It reports tool counts and paths, split into "write targets:"
// (calls to write-class file tools — evidence of intent, not of a completed
// change) and "read:" (everything else), under a shared path budget.
//
// Cap policy (priority order — see capCollapseNote): (1) the archive-path
// recovery line ALWAYS survives, uncapped; (2) summary/answer content holds
// its own allocation (rec.Note is the tail carrier here); (3) path lists and
// tool counts shrink first. The note itself is capped at noteCapBytes; the
// deterministic AnswerExcerpt is NOT inlined into tail notes because the tail
// projection already carries the final answer verbatim — duplicating it would
// spend bytes exactly where the cap is trying to save them.
func buildCollapseNote(turn int, w []proxy.Message, archive string) string {
	toolCounts := map[string]int{}
	autoRounds := countAutoRounds(w)
	loadedMods := []string{}
	seenMods := map[string]bool{}
	for _, m := range w {
		if name, ok := moduleSchemaName(m); ok && !seenMods[name] {
			seenMods[name] = true
			loadedMods = append(loadedMods, name)
		}
	}
	writeTargets := []string{}
	reads := []string{}
	searches := []string{}
	seenWrite, seenRead, seenSearch := map[string]bool{}, map[string]bool{}, map[string]bool{}

	for _, m := range w {
		for _, tc := range m.ToolCalls {
			name := tc.Function.Name
			// Sessions resumed from before 0.8.3 may still carry a
			// synthetic auto-counsel tool call ("auto-counsel-N"): do not
			// hand it back to the model as its own tool call.
			if strings.HasPrefix(tc.ID, magicToolCallPrefix) || strings.HasPrefix(tc.ID, "auto-counsel-") {
				continue
			}
			toolCounts[name]++
			if name == "search_files" || name == "find_files" {
				if st := extractSearchTarget(tc.Function.Arguments); st != "" && !seenSearch[st] {
					seenSearch[st] = true
					searches = append(searches, st)
				}
			}
			isWrite := writeTargetTools[name]
			seen := seenWrite
			bucket := &writeTargets
			if !isWrite {
				seen = seenRead
				bucket = &reads
			}
			for _, p := range extractPaths(tc.Function.Arguments) {
				if p == "" {
					continue
				}
				if !seen[p] {
					seen[p] = true
					*bucket = append(*bucket, p)
				}
			}
		}
	}

	var toolParts []string
	for name := range toolCounts {
		toolParts = append(toolParts, name)
	}
	// Sort by count descending, then by name for ties.
	sort.Slice(toolParts, func(i, j int) bool {
		if toolCounts[toolParts[i]] != toolCounts[toolParts[j]] {
			return toolCounts[toolParts[i]] > toolCounts[toolParts[j]]
		}
		return toolParts[i] < toolParts[j]
	})
	var parts []string
	for _, name := range toolParts {
		parts = append(parts, fmt.Sprintf("%s×%d", name, toolCounts[name]))
	}
	toolSummary := strings.Join(parts, ", ")

	var b strings.Builder
	fmt.Fprintf(&b, "[request %d working set collapsed — %d tool calls: %s · %dkb]\n",
		turn, sumCounts(toolCounts), toolSummary, renderWorkingSetBytes(w)/1024)
	if len(loadedMods) > 0 {
		fmt.Fprintf(&b, "modules loaded and preserved: %s (schemas kept in context)\n", strings.Join(loadedMods, ", "))
	}
	if autoRounds > 0 {
		fmt.Fprintf(&b, "automatic mashura rounds (started by wakil): %d\n", autoRounds)
	}
	writeTargets, reads, hiddenWrite, hiddenRead := fitNotePaths(writeTargets, reads)
	if len(writeTargets) > 0 {
		b.WriteString("write targets: ")
		b.WriteString(strings.Join(writeTargets, ", "))
		if hiddenWrite > 0 {
			fmt.Fprintf(&b, " (+%d more)", hiddenWrite)
		}
		b.WriteString("\n")
	} else if hiddenWrite > 0 {
		// The whole bucket was suppressed — its size is still reported so
		// the model knows writes happened it can't see.
		fmt.Fprintf(&b, "write targets: (+%d more — see archive)\n", hiddenWrite)
	}
	if len(reads) > 0 {
		b.WriteString("read: ")
		b.WriteString(strings.Join(reads, ", "))
		if hiddenRead > 0 {
			fmt.Fprintf(&b, " (+%d more)", hiddenRead)
		}
		b.WriteString("\n")
	} else if hiddenRead > 0 {
		b.WriteString(fmt.Sprintf("read: (+%d more — see archive)\n", hiddenRead))
	}
	var tail strings.Builder
	fmt.Fprintf(&tail, "full record: %s (read_file with offset/limit — host-side path: shell cannot see it)\n", archive)
	tail.WriteString(collapseIndexLine(archive))
	tailStr := tail.String()
	if searchLine := fitSearchTargetsLine(searches, noteCapBytes-b.Len()-len(tailStr)); searchLine != "" {
		b.WriteString(searchLine)
	}
	b.WriteString(tailStr)
	note := b.String()
	if len(note) > noteCapBytes {
		// Rebuild a minimal note: header + archive path only.
		var mb strings.Builder
		fmt.Fprintf(&mb, "[request %d working set collapsed — %d tool calls · %dkb]\n",
			turn, sumCounts(toolCounts), renderWorkingSetBytes(w)/1024)
		if len(loadedMods) > 0 {
			fmt.Fprintf(&mb, "modules loaded and preserved: %s (schemas kept in context)\n", strings.Join(loadedMods, ", "))
		}
		if autoRounds > 0 {
			fmt.Fprintf(&mb, "automatic mashura rounds (started by wakil): %d\n", autoRounds)
		}
		fmt.Fprintf(&mb, "full record: %s (read_file with offset/limit — host-side path: shell cannot see it)\n", archive)
		mb.WriteString(collapseIndexLine(archive))
		note = mb.String()
		// If even the minimal note exceeds the cap (very long archive path),
		// leave it as-is — the path is essential and must not be truncated.
	}
	return note
}

// collapseIndexLine renders the constant per-chat index pointer every
// collapse note carries. The path is the index file in the SAME chat
// dir as the archive (the index is written into the chat dir alongside
// the spill), so it derives from the archive path — no signature churn.
// Emitted UNCONDITIONALLY (never skipped when the index is missing or
// failed) so re-rendered projections never change mid-chat. Constant
// per chat: no counts, no per-spill content — the prompt-cache-safe
// recovery reference.
func collapseIndexLine(archive string) string {
	if archive == "" {
		return ""
	}
	dir := filepath.Dir(archive)
	if dir == "" || dir == "." {
		return ""
	}
	return "archive index: " + filepath.Join(dir, wtools.ArchiveIndexName) + " (read_file with offset/limit — one line per archived result: kind, path, label)\n"
}

// warnIndexAppendFailure surfaces the first archive-index append failure
// of the session ONCE (mirroring pruneArchiveFailed): spills that failed
// to index still have their in-context markers until the next collapse,
// so a single warning — not a per-spill nag — is the honest signal.
func (a *App) warnIndexAppendFailure() {
	if a == nil || a.indexAppendWarned {
		return
	}
	if wtools.IndexAppendFailures() == 0 {
		return
	}
	a.indexAppendWarned = true
	a.emitNotice(Yellow("⚠ archive index: some spills could not be indexed — their in-context markers stay valid until the next collapse; see the archive index for everything else"))
}

// WRITE PRIORITY: write targets are kept first (up to the full budget), reads
// get the remainder. Both overflow counts are returned — no shared state.
// The OLDEST entries are dropped (later tool calls reflect the turn's end
// state more closely; dedup keeps first occurrence, so a path used both early
// and late keeps its early slot — recency is by first use, a documented
// simplification). A path appearing in both buckets (e.g. read then edited)
// consumes a slot in each — the buckets answer different questions
// ("what did I touch" vs "what did I intend to change").
func fitNotePaths(writeTargets, reads []string) (w, r []string, hiddenWrite, hiddenRead int) {
	budget := maxNotePaths
	w = writeTargets
	if len(w) > budget {
		hiddenWrite = len(w) - budget
		w = w[len(w)-budget:]
	}
	budget -= len(w)
	r = reads
	if len(r) > budget {
		hiddenRead = len(r) - budget
		r = r[len(r)-budget:]
	}
	return w, r, hiddenWrite, hiddenRead
}

// answerExcerptBytes caps AnswerExcerpt: enough to name the outcome and key
// facts, small enough to stay negligible per degraded turn (the value is
// carried in pointers and the memory index, both multiplied by turn count).
const answerExcerptBytes = 400

// noteCapBytes caps the deterministic collapse note (soft cap with the
// documented recovery-reference exception: the archive-path line is never
// truncated — see buildCollapseNote's cap-policy comment).
const noteCapBytes = 1200

// extractAnswerExcerpt derives the deterministic AnswerExcerpt from the turn's
// final clean assistant message (callers must pass the VALIDATED lastMsg, not
// a slice that may hold intermediate observations — collapseFinishedTurns
// checks isCleanAnswer before calling). Code-first or empty answers yield ""
// (intentionally — a code-only "answer" excerpts poorly; the archive remains
// the record). Fenced blocks are skipped: excerpt up to the first fence so a
// code-heavy answer still yields its prose lead-in.
func extractAnswerExcerpt(lastMsg proxy.Message) string {
	if lastMsg.Content == nil || *lastMsg.Content == "" {
		return ""
	}
	text := strings.TrimSpace(*lastMsg.Content)
	if i := strings.Index(text, "```"); i >= 0 {
		text = strings.TrimSpace(text[:i])
	}
	return truncateBytes(text, answerExcerptBytes)
}

// writeTargetTools: file tools whose arguments identify paths they intend to
// modify. Presence of a call does NOT prove a change (failed, rejected, or
// no-op writes are indistinguishable from arguments alone) — hence "write
// targets", never "changed".
var writeTargetTools = map[string]bool{
	"edit_file": true, "write_file": true, "write_binary_file": true,
	"delete_file": true, "move_file": true,
}

// extractPaths parses path-like values from a tool-call JSON arguments string.
// Looks for "path", "file" keys plus "src"/"dst" (move_file) and the "paths"
// array. Errors are silently ignored.
func extractPaths(args string) []string {
	var obj map[string]any
	if err := json.Unmarshal([]byte(args), &obj); err != nil {
		return nil
	}
	var paths []string
	for _, key := range []string{"path", "file", "src", "dst"} {
		if v, ok := obj[key]; ok {
			if s, ok := v.(string); ok {
				paths = append(paths, s)
			}
		}
	}
	if v, ok := obj["paths"]; ok {
		if arr, ok := v.([]any); ok {
			for _, item := range arr {
				if s, ok := item.(string); ok {
					paths = append(paths, s)
				}
			}
		}
	}
	return paths
}

const (
	maxNoteSearches     = 6
	maxSearchPatternLen = 36
)

// extractSearchTarget formats a single search_files / find_files target
// concisely (e.g. `internal/agent/app_test.go ("custom-override-id")` or
// `. ("*.go")`), sanitizing whitespace and truncating long patterns on a UTF-8
// boundary so collapsed notes retain search query memory without bloat.
func extractSearchTarget(args string) string {
	var obj map[string]any
	if err := json.Unmarshal([]byte(args), &obj); err != nil {
		return ""
	}
	pat, _ := obj["pattern"].(string)
	path, _ := obj["path"].(string)
	filePat, _ := obj["file_pattern"].(string)
	pat = sanitizeSearchSnippet(pat, maxSearchPatternLen)
	path = sanitizeSearchSnippet(path, 64)
	filePat = sanitizeSearchSnippet(filePat, 24)
	if pat == "" && path == "" {
		return ""
	}
	if path == "" {
		path = "."
	}
	if filePat != "" {
		if path == "." {
			path = filePat
		} else {
			path = path + "/" + filePat
		}
	}
	if pat == "" {
		return path
	}
	return fmt.Sprintf("%s (%q)", path, pat)
}

func sanitizeSearchSnippet(s string, maxBytes int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > maxBytes {
		return truncateUTF8(s, maxBytes) + "…"
	}
	return s
}

// fitSearchTargetsLine renders the optional `searched: ...\n` line only within
// availBytes so adding search targets can never push a valid note past
// noteCapBytes and trigger the minimal-note fallback that drops writeTargets
// and reads. Drops oldest search entries first when space is tight.
func fitSearchTargetsLine(searches []string, availBytes int) string {
	if len(searches) == 0 || availBytes <= len("searched: \n") {
		return ""
	}
	keep := searches
	hidden := 0
	if len(keep) > maxNoteSearches {
		hidden = len(keep) - maxNoteSearches
		keep = keep[len(keep)-maxNoteSearches:]
	}
	for len(keep) > 0 {
		var line strings.Builder
		line.WriteString("searched: ")
		line.WriteString(strings.Join(keep, ", "))
		if hidden > 0 {
			fmt.Fprintf(&line, " (+%d more)", hidden)
		}
		line.WriteString("\n")
		if line.Len() <= availBytes {
			return line.String()
		}
		keep = keep[1:]
		hidden++
	}
	return ""
}

func sumCounts(m map[string]int) int {
	total := 0
	for _, c := range m {
		total += c
	}
	return total
}

func renderWorkingSetBytes(w []proxy.Message) int {
	return len(renderWorkingSet(w))
}

// findBoundaryAssistantIdx returns the index in conv (within [s.first+1, s.last])
// of the assistant message whose ToolCalls contains callID. Returns -1 if not
// found or if callID is empty.
func findBoundaryAssistantIdx(conv []proxy.Message, s span, callID string) int {
	if callID == "" {
		return -1
	}
	for i := s.first + 1; i <= s.last && i < len(conv); i++ {
		m := conv[i]
		if m.Role != "assistant" {
			continue
		}
		for _, tc := range m.ToolCalls {
			if tc.ID == callID {
				return i
			}
		}
	}
	return -1
}

// buildPartialCheckpointBlock formats the checkpoint block contextProjection
// emits as its own user-role message (right after the verbatim task message)
// when a turn has a mid-turn partial collapse record. Explicitly labeled as
// an assistant checkpoint so the model does not confuse its own summary with
// user instructions.
func buildPartialCheckpointBlock(rec CollapseRecord) string {
	var b strings.Builder
	b.WriteString("[assistant checkpoint — earlier working set in this request collapsed]\n")
	if rec.StashKey != "" {
		fmt.Fprintf(&b, "memory: %s — %s\n", rec.StashKey, rec.StashDesc)
	}
	if rec.Summary != "" {
		b.WriteString("Summary: ")
		b.WriteString(rec.Summary)
		b.WriteString("\n")
	}
	if rec.NextSteps != "" {
		b.WriteString("Next steps: ")
		b.WriteString(rec.NextSteps)
		b.WriteString("\n")
	}
	b.WriteString(withFindings(rec.Note, rec.Findings))
	return b.String()
}

// indexCollapsedInMemory writes a mid-tier memory entry for a collapse archive
// (the auto-index). Memory is the recall/discovery layer; the on-disk archive
// is the durable record. Best-effort: failure never blocks the collapse and is
// only surfaced once per session. Key: ctx/<chatID>/<archive basename> — the
// basename is a CreateTemp unique name, stable across rewinds (turn numbers
// are reused after rewind, so they are never part of the key).
func (a *App) indexCollapsedInMemory(rec CollapseRecord, value string) string {
	if a.MemoryStore == nil {
		return ""
	}
	var key string
	if rec.MemoryKey != "" {
		key = rec.MemoryKey // refresh the same entry (cumulative re-put)
	} else {
		base := archiveBaseName(rec.Archive)
		if base == "" {
			return ""
		}
		key = "ctx/" + a.chatID() + "/" + base
	}
	expires := time.Now().Add(7 * 24 * time.Hour).UnixMilli()
	_, err := a.MemoryStore.PutActive(context.Background(), key, value, "collapse",
		memory.TierMid, a.AgentPrefix, a.chatID(), a.computeTainted(), &expires, nil,
		"auto-index of collapsed request working set (archive is the durable copy)")
	if err != nil {
		// Separate flag from collapseArchiveFailed: a memory-index failure
		// must not swallow the one-time warning for a later archive failure
		// (and vice versa) — different failure modes, different consequences.
		if !a.collapseMemoryFailed {
			a.collapseMemoryFailed = true
			fmt.Fprintln(a.Out, Yellow("⚠ collapse: memory index write failed — archive on disk is still the recovery path"))
		}
		return ""
	}
	return key
}

// stashCollapse writes the model-named memory stash for an explicit
// collapse_context call with memory_key: the distilled result of the
// just-completed work, stored under the model's chosen key with its
// description. This is the "distill and stash" loop — the raw chunk leaves
// context, one pointer stays, memory_get/memory_search recall it on demand.
// Keys are namespaced under ctx/<chatID>/ so parallel sessions don't collide.
// Mid-tier with a 7d TTL by default — durable writes are a promotion-policy
// decision and are never bypassed here. Best-effort: on failure the collapse
// itself stays intact (the on-disk archive is the durable copy).
func (a *App) stashCollapse(rec CollapseRecord, key, description string) (keyOut, descOut string, refused bool) {
	if a.MemoryStore == nil {
		fmt.Fprintln(a.Out, Yellow("⚠ stash: memory store unavailable — archive is still written"))
		return "", "", false
	}
	// Namespace enforcement: caller-supplied keys may only live under
	// ctx/<this-chatID>/. A bare key is auto-qualified; a qualified key must
	// be exactly this session's namespace — anything else (another ctx/
	// prefix, a foreign top-level key) could overwrite unrelated memory
	// (project notes, handoff records, promoted corrections) via a TierMid
	// re-put. Refusal is non-destructive: the caller keeps its prior key.
	ns := "ctx/" + a.chatID() + "/"
	suffix := ""
	if i := strings.Index(key, "/"); i >= 0 {
		if !strings.HasPrefix(key, ns) {
			fmt.Fprintln(a.Out, Yellow("⚠ stash: memory_key must live under "+ns+" (namespacing refused) — archive is still written"))
			return "", "", true
		}
		suffix = strings.TrimPrefix(key, ns)
	} else {
		suffix = key
		key = ns + key
	}
	// The key suffix must be a non-empty single path segment: no "..", no
	// ".", no slashes or backslashes, no path-like content — memory keys are
	// opaque to the store, so the caller must guarantee lexical sanity here.
	if suffix == "" || suffix == "." || suffix == ".." ||
		strings.ContainsAny(suffix, "/\\") {
		fmt.Fprintln(a.Out, Yellow("⚠ stash: memory_key suffix invalid (empty or path-like) — archive is still written"))
		return "", "", true
	}
	if description == "" {
		description = "model stash of collapsed working set (request " + fmt.Sprint(rec.Turn) + ")"
	}
	value := buildPartialCheckpointBlock(rec)
	if rec.StashDesc != "" && rec.StashDesc != description {
		value = rec.StashDesc + "\n\n" + value
	}
	expires := time.Now().Add(7 * 24 * time.Hour).UnixMilli()
	if _, err := a.MemoryStore.PutActive(context.Background(), key, value, "stash",
		memory.TierMid, a.AgentPrefix, a.chatID(), a.computeTainted(), &expires, nil,
		"model-named stash via collapse_context (archive is the durable copy)"); err != nil {
		fmt.Fprintln(a.Out, Yellow("⚠ stash: memory write failed — archive is still written at "+rec.Archive))
		return "", "", false
	}
	return key, description, false
}

// indexValueForTurn builds the auto-index memory value for a finished turn:
// truncated user text + final answer excerpt + preserved summary + note.
// Tool counts alone are a weak search target; including U, the answer, and
// Summary makes "what did we decide in request N" discoverable via
// memory_search even when the query is phrased from the answer (recall
// fixture finding — the answer is often the only distinctive text).
func (a *App) indexValueForTurn(t int, rec CollapseRecord) string {
	uText, aText := "", ""
	a.convMu.RLock()
	spans := turnSpansFromSlice(a.Conv)
	if s, ok := spans[t]; ok && s.first < len(a.Conv) {
		uText = strings.TrimSpace(DerefStr(a.Conv[s.first].Content))
		// Final answer = the last clean assistant message of the turn.
		for i := s.last; i > s.first; i-- {
			if isCleanAnswer(a.Conv[i]) {
				aText = strings.TrimSpace(DerefStr(a.Conv[i].Content))
				break
			}
		}
	}
	a.convMu.RUnlock()
	var b strings.Builder
	if uText != "" {
		fmt.Fprintf(&b, "request %d: %s\n", t, Truncate(uText, 200))
	}
	if aText != "" {
		fmt.Fprintf(&b, "answer: %s\n", Truncate(aText, 200))
	} else if rec.AnswerExcerpt != "" {
		// Conv-derived text unavailable (e.g. materialized/rewound) — the
		// record's deterministic excerpt is the same content, not a duplicate.
		fmt.Fprintf(&b, "answer: %s\n", Truncate(rec.AnswerExcerpt, 200))
	}
	if rec.Summary != "" {
		fmt.Fprintf(&b, "summary: %s\n", rec.Summary)
	}
	if rec.StashKey != "" {
		fmt.Fprintf(&b, "stash: %s — %s\n", rec.StashKey, rec.StashDesc)
	}
	b.WriteString(withFindings(rec.Note, rec.Findings))
	return b.String()
}

// archiveBaseName returns the final path element of a spill path.
func archiveBaseName(path string) string {
	if path == "" {
		return ""
	}
	if i := strings.LastIndexAny(path, "/\\"); i >= 0 {
		return path[i+1:]
	}
	return path
}

// capTailAnswer caps a tail answer to at most capBytes TOTAL (rune-safe,
// never splitting a multi-byte character), including the truncation
// marker; the archive recovery reference is NOT repeated here because the
// collapse note appended right after the answer already carries
// "full record: <archive> (read_file with offset/limit)" — duplicating the
// path per turn would waste the very bytes the cap exists to save.
// Returns "" when no capping is needed (answer fits, is empty, or the cap
// is too small to hold any content plus the marker) — callers skip the
// rewrite in that case.
//
// Edge semantics: capBytes must be at least len("…")+1 rune; smaller caps
// are treated as disabled (the answer passes through uncapped) because a
// marker-only answer carries no information. Capping never grows the
// message: an answer is only rewritten when it strictly exceeds capBytes.
func capTailAnswer(answer string, capBytes int, archive string) string {
	_ = archive                // recovery pointer intentionally omitted — see doc comment
	if capBytes < len("…")+2 { // too small for any content + marker
		return ""
	}
	if len(answer) <= capBytes {
		return ""
	}
	capped := truncateUTF8(answer, capBytes-len("…")) + "…"
	// truncateUTF8 never returns more than its argument; with the marker
	// the result is at most capBytes. A pathological answer whose first
	// runes are wider than the budget yields an empty prefix + marker,
	// still within capBytes.
	if len(capped) > capBytes {
		capped = "…" // marker-only fallback, still ≤ capBytes
	}
	return capped
}

// degradePointerLine renders the compact projection of an old collapsed
// turn after it ages out of the tail: a truncated echo of the user request
// plus the preserved summary and the archive/memory recovery pointers.
// NOT byte-capped: the archive path and keys are the recovery references and
// are never truncated (spill paths are bounded by the OS path limit in
// practice); the truncated parts (U echo, summary, stash desc) are the only
// variable-size components.
func degradePointerLine(rec CollapseRecord, u []proxy.Message) string {
	var uText string
	for _, m := range u {
		if m.Role == "user" {
			uText = strings.TrimSpace(DerefStr(m.Content))
			break
		}
	}
	var b strings.Builder
	b.WriteString("[older request ")
	fmt.Fprintf(&b, "%d", rec.Turn)
	b.WriteString(" — details archived. ")
	b.WriteString(Truncate(uText, 80))
	b.WriteString("]\n")
	if rec.Summary != "" {
		b.WriteString("summary: ")
		b.WriteString(Truncate(rec.Summary, 200))
		b.WriteString("\n")
	}
	if rec.AnswerExcerpt != "" {
		b.WriteString("answer: ")
		b.WriteString(Truncate(rec.AnswerExcerpt, 200))
		b.WriteString("\n")
	}
	b.WriteString("full record: ")
	b.WriteString(rec.Archive)
	b.WriteString(" (read_file with offset/limit — host-side path: shell cannot see it)\n")
	b.WriteString(collapseIndexLine(rec.Archive))
	if rec.MemoryKey != "" {
		b.WriteString("memory index: ")
		b.WriteString(rec.MemoryKey)
		b.WriteString("\n")
	}
	if rec.StashKey != "" {
		b.WriteString("stash: ")
		b.WriteString(rec.StashKey)
		b.WriteString(" — ")
		b.WriteString(Truncate(rec.StashDesc, 120))
		b.WriteString("\n")
	}
	return b.String()
}

// contextProjection returns the messages that should be sent to the model.
// In standard mode, or when no collapse records exist, this is a.Conv itself.
// In long-session mode with collapse records, finished collapsed turns are
// replaced by their U + A + note, and mid-turn partially-collapsed turns emit
// the task message verbatim, then one checkpoint as its own message, elide
// the archived prefix (s.first+1 .. tailStart-1), and pass through the
// kept tail (tailStart .. s.last) verbatim. The returned slice is a
// fresh copy when records exist; otherwise it is a.Conv (zero cost,
// byte-identical).
//
// Round pruning (prune.go) composes on top: after collapse, the projection
// replaces tool-result CONTENT of pruned rounds with a one-line stub. When
// pruning is off (or nothing is pruned), the result is byte-identical to
// the pre-prune projection.
func (a *App) contextProjection() []proxy.Message {
	a.convMu.RLock()
	conv := append([]proxy.Message(nil), a.Conv...)
	a.convMu.RUnlock()
	if !a.IsLongSession() {
		return a.pruneProjection(conv)
	}
	return a.pruneProjection(a.collapseProjection(conv))
}

// collapseProjection is the master collapse logic: in standard mode or when
// no collapse records exist it returns conv; otherwise it builds the
// collapsed view. Factored out so contextProjection can layer pruning on
// top without changing collapse's behaviour when pruning is off.
func (a *App) collapseProjection(conv []proxy.Message) []proxy.Message {
	if !a.IsLongSession() {
		return conv
	}
	// Copy collapse records under stateMu so we can iterate them without
	// holding the lock during the projection build.
	a.stateMu.RLock()
	collapsedCopy := make(map[int]CollapseRecord, len(a.collapsed))
	for t, rec := range a.collapsed {
		collapsedCopy[t] = rec
	}
	a.stateMu.RUnlock()
	if len(collapsedCopy) == 0 {
		return conv
	}

	spans := turnSpansFromSlice(conv)
	// Build a set of collapsed turn numbers for fast lookup.
	collapsedSet := collapsedCopy

	// Preserved schema messages per collapsed turn (Block 1, Stage 1
	// fixes round 2): a loaded module's schemas (role tool,
	// name load_module, pinned) plus that message's parent tool call
	// and its sibling results, by index, over the turn's elidable span.
	// Built once per projection so every collapse site — turn-end,
	// mid-turn and explicit — and materialiseCollapsed, which bakes
	// this same projection into Conv, agree on what survives.
	schemaPreserve := map[int]map[int]bool{}
	for t, s := range spans {
		if _, ok := collapsedSet[t]; !ok {
			continue
		}
		keep := preservedSchemaMessages(conv, s.first+1, s.last)
		if len(keep) == 0 {
			continue
		}
		schemaPreserve[t] = keep
	}

	// Precompute resolved boundary indices for partial records. A partial
	// record is only active if its BoundaryCallID still resolves to an
	// assistant message after s.first+1 (so at least one message is elided).
	// Records written by collapseMidTurnPrefix anchor at the first kept
	// assistant message of the verbatim tail; those resolve directly.
	partialBoundary := map[int]int{}
	hasCollapsed := false
	for _, m := range conv {
		rec, ok := collapsedSet[m.Turn]
		if !ok || m.Turn == 0 {
			continue
		}
		if rec.Partial {
			if _, checked := partialBoundary[m.Turn]; !checked {
				s, sok := spans[m.Turn]
				if sok {
					bIdx := findBoundaryAssistantIdx(conv, s, rec.BoundaryCallID)
					// A record anchored at the collapse_context call keeps
					// that call plus its result as the kept tail. Resolving
					// tailStart directly is correct for new records; the
					// fallback below only sees old ones.
					if bIdx > s.first+1 && bIdx <= s.last {
						partialBoundary[m.Turn] = bIdx
						hasCollapsed = true
					} else {
						partialBoundary[m.Turn] = -1
					}
				}
			}
		} else {
			hasCollapsed = true
		}
	}
	if !hasCollapsed {
		return conv
	}

	var out []proxy.Message
	emittedTurn := map[int]bool{}
	// checkpointEmitted tracks, per turn, whether the partial checkpoint
	// has already been emitted as its own message — it is emitted ONCE,
	// right after the verbatim task message.
	checkpointEmitted := map[int]bool{}
	// Tier-2 degrade: in long-session mode, the ContextTailTurns most recent
	// collapsed turns stay at full size (U + A + note); older collapsed turns
	// degrade to a pointer line. Ranking is among collapsed turns only —
	// /keep, unfinished, and never-collapsed turns don't consume tail slots
	// (they're sent at full size regardless, by design: a kept or uncollapsed
	// turn is content the model should see verbatim). 0 disables (v1).
	tailTurns := a.Cfg.ContextTailTurns
	degradedTurn := map[int]bool{}
	if tailTurns > 0 {
		for t := range collapsedCopy {
			newer := 0
			for t2 := range collapsedCopy {
				if t2 > t && !collapsedCopy[t2].Partial {
					newer++
				}
			}
			if newer >= tailTurns {
				degradedTurn[t] = true
			}
		}
	}
	for idx, m := range conv {
		rec, isCollapsed := collapsedSet[m.Turn]
		if !isCollapsed || m.Turn == 0 {
			// Not collapsed, or legacy — pass through unchanged.
			out = append(out, m)
			continue
		}
		s, ok := spans[m.Turn]
		if !ok {
			// No span found (shouldn't happen) — pass through.
			out = append(out, m)
			continue
		}
		if rec.Partial {
			bIdx := partialBoundary[m.Turn]
			if bIdx <= s.first+1 {
				// Boundary not found or nothing before boundary — pass through.
				out = append(out, m)
				continue
			}
			// The task message is sent verbatim and never altered; the
			// checkpoint is emitted ONCE as its own user-role message
			// immediately after it. Any later user-role message in the
			// elided prefix (another automatic round's diagnosis, or the
			// system's own injected user prompts) is elided like the rest
			// of the prefix — never re-emitted with a second checkpoint.
			if m.Role == "user" {
				if strings.Contains(DerefStr(m.Content), autoCounselResultHeader) {
					// An automatic round's diagnosis inside the
					// elided prefix: drop it like the rest of the
					// prefix; the checkpoint already carries the
					// archived working set.
					if idx >= s.first+1 && idx < bIdx {
						continue
					}
					out = append(out, m)
					continue
				}
				if idx == s.first && m.Role != "user" {
					out = append(out, m)
					continue
				}
				// The task message passes through byte-identical. The
				// first user-role message of the turn that is not an
				// auto-counsel injection is emitted verbatim, then the
				// checkpoint follows as its own message. Subsequent
				// user messages inside the elided prefix are dropped
				// below via the boundary check.
				if !checkpointEmitted[m.Turn] {
					out = append(out, m)
					cpBlock := buildPartialCheckpointBlock(rec)
					cpMsg := proxy.Message{Role: "user", Turn: m.Turn, Content: &cpBlock}
					out = append(out, cpMsg)
					checkpointEmitted[m.Turn] = true
					continue
				}
				if idx > s.first && idx < bIdx {
					continue
				}
				out = append(out, m)
				continue
			}
			if idx > s.first && idx < bIdx {
				// Elide the archived mid-turn prefix — but never a loaded
				// module's schemas: a pinned load_module result (with its
				// parent tool call and siblings) survives the collapse, so
				// the model keeps the schemas for every module the registry
				// still reports as loaded.
				if schemaPreserve[m.Turn] != nil && schemaPreserve[m.Turn][idx] {
					out = append(out, m)
				}
				continue
			}
			// idx >= bIdx: pass through the first kept assistant batch
			// and any subsequent messages in this turn verbatim.
			out = append(out, m)
			continue
		}
		// Full collapsed turn: emit only U (first message) and A (last message + note).
		if emittedTurn[m.Turn] {
			continue // already emitted U and A for this turn
		}
		if degradedTurn[m.Turn] {
			// Tier-2 degrade: one pointer line as a user-role message keeps
			// the projection schema-valid (no leading orphan assistant turn).
			pointer := degradePointerLine(rec, conv[s.first:s.first+1])
			content := pointer
			out = append(out, proxy.Message{Role: "user", Turn: m.Turn, Content: &content})
			emittedTurn[m.Turn] = true
			continue
		}
		// Emit U (first message of the turn).
		out = append(out, conv[s.first])
		// A loaded module's schemas survive the collapse: its messages
		// (result, parent tool call, siblings) are emitted in place,
		// right after U, so the model keeps the schemas for every
		// module the registry still reports as loaded.
		if schemaPreserve[m.Turn] != nil {
			for i := s.first + 1; i < s.last; i++ {
				if schemaPreserve[m.Turn][i] {
					out = append(out, conv[i])
				}
			}
		}
		// Emit A (last message) with the note appended to its content.
		lastMsg := conv[s.last]
		lastMsg.Content = projectTailAnswerContent(lastMsg.Content, rec, a.Cfg.ContextTailAnswerBytes)
		out = append(out, lastMsg)
		emittedTurn[m.Turn] = true
	}
	return out
}

// projectTailAnswerContent renders the final-answer content a collapsed
// tail turn projects: the answer (capped per ContextTailAnswerBytes — see
// capTailAnswer) joined to the note (with the optional checkpoint-summary
// wrapper). Shared by contextProjection and the collapse-notice arithmetic
// so the notice reports EXACTLY what the projection sends, not a parallel
// computation that can drift. content may be nil (note becomes the content);
// the returned pointer is always non-nil.
func projectTailAnswerContent(content *string, rec CollapseRecord, capBytes int) *string {
	// Tail-answer cap: A dominates the tail's byte weight. Cap it so the
	// long-session floor stays bounded; the question, note, and recovery
	// references (the note carries the archive path) are never capped.
	// Applies only to turns in the tail (degraded turns are already pointer
	// lines; /keep and uncollapsed turns don't pass through here).
	// 0 (or a too-small-to-be-useful value) disables (full answer kept).
	if content != nil {
		if capped := capTailAnswer(*content, capBytes, rec.Archive); capped != "" {
			c := capped
			content = &c
		}
	}
	noteText := withFindings(rec.Note, rec.Findings)
	if rec.Summary != "" {
		noteText = "[checkpoint summary: " + rec.Summary + "]\n" + noteText
	}
	if content != nil && *content != "" {
		joined := *content + "\n\n" + noteText
		return &joined
	}
	// A has nil or empty content — use the note as the content.
	return &noteText
}

// reconcileArchiveIndexes is the bounded, idempotent lifecycle reconciliation
// (auto-index reconciliation): auto-index entries whose owned archive is CONFIRMED absent
// are tombstoned (Store.Forget) so memory_search no longer surfaces dead
// pointers. Runs once per session, triggered from the first collapse sweep.
//
// Safety rules:
//   - Auto-index entries only, identified by record ownership (a.MemoryKey of
//     a collapsed turn in THIS session), never by prefix prose-parsing.
//   - CONFIRMED absence only: stat says not-exist. I/O errors, permission
//     failures, or an unusable path → keep the entry (never delete on doubt).
//   - Stash entries are NEVER pruned here: they hold distilled value beyond
//     the archive (panel direction). Their archive references may go stale —
//     acceptable; the stash content itself is the recall target.
//   - Concurrent refresh safety: entries re-put since the stat are unaffected
//     (we only Forget keys whose archive is confirmed gone; a refresh targets
//     the same key, and a live archive is never confirmed gone).
//   - Legacy/foreign entries (no owning record in this session) are left
//     untouched — this pass has no provenance authority over them.
func (a *App) reconcileArchiveIndexes() {
	if a.MemoryStore == nil || a.indexReconciled {
		return
	}
	a.indexReconciled = true // once per session, even on partial failure

	a.stateMu.RLock()
	keys := make([][2]string, 0, len(a.collapsed)) // [memoryKey, archive]
	for _, rec := range a.collapsed {
		if rec.MemoryKey != "" && rec.Archive != "" {
			keys = append(keys, [2]string{rec.MemoryKey, rec.Archive})
		}
	}
	a.stateMu.RUnlock()

	for _, pair := range keys {
		key, archive := pair[0], pair[1]
		// Confirmed absence = stat fails with fs.ErrNotExist. Any other
		// error (or success) → keep the entry. Paths outside the toolcache
		// root return ErrHostCacheEscape — an error, not confirmed absence →
		// keep (conservative).
		if _, err := wtools.StatHostCacheFile(archive); err == nil {
			continue // archive alive
		} else if !errors.Is(err, fs.ErrNotExist) {
			continue // unknown → never prune on doubt
		}
		// Re-check ownership: the record may have been refreshed (rewound,
		// re-collapsed) between the snapshot and now. Only Forget the key
		// if some record still claims it AND that record's archive is the
		// confirmed-absent one. A refreshed entry pointing at a live archive
		// must survive.
		owned := false
		a.stateMu.RLock()
		for _, rec := range a.collapsed {
			if rec.MemoryKey == key && rec.Archive == archive {
				owned = true
				break
			}
		}
		a.stateMu.RUnlock()
		if !owned {
			continue
		}
		if err := a.MemoryStore.Forget(context.Background(), key); err != nil {
			// Best-effort: a failed tombstone is a stale entry, not data
			// loss. Warn once via the collapse-memory flag.
			if !a.collapseMemoryFailed {
				a.collapseMemoryFailed = true
				fmt.Fprintln(a.Out, Yellow("⚠ reconcile: failed to tombstone index entry for missing archive "+archive+" — entry may surface a dead pointer"))
			}
			continue
		}
		fmt.Fprintln(a.Out, Dim("· pruned index entry for missing archive "+archiveBaseName(archive)))
	}
}

// collapseFinishedTurns runs the collapse rules (§4) on all not-yet-collapsed
// turns. Called at the start of finalizeTurn (before eviction and Compact) and
// at the start of SendOutcome (before fitConvToWindow). Idempotent — already
// collapsed turns are skipped.
func (a *App) collapseFinishedTurns() {
	if !a.IsLongSession() {
		return
	}
	// Bounded lifecycle trigger (auto-index reconciliation): once per session, before the
	// sweep, prune index entries whose archives are confirmed gone.
	a.reconcileArchiveIndexes()
	a.convMu.RLock()
	spans := turnSpansFromSlice(a.Conv)
	convSnap := a.Conv
	a.convMu.RUnlock()
	if len(spans) == 0 {
		return
	}

	a.stateMu.Lock()
	if a.collapsed == nil {
		a.collapsed = map[int]CollapseRecord{}
	}
	suspended := a.lastOutcomeSuspended
	a.stateMu.Unlock()

	// Sort turn numbers for deterministic processing.
	turnNums := make([]int, 0, len(spans))
	for t := range spans {
		turnNums = append(turnNums, t)
	}
	sort.Ints(turnNums)

	// The most recent turn is the last in sorted order.
	mostRecent := turnNums[len(turnNums)-1]

	asyncPending := a.countActiveAsyncOps() > 0
	inboxHas := a.hasInboxContent()

	for _, t := range turnNums {
		// Already collapsed? If it's a partial (mid-turn) collapse, allow
		// upgrading to a full collapse once the turn finishes with a clean answer.
		a.stateMu.RLock()
		existingRec, alreadyCollapsed := a.collapsed[t]
		_, kept := a.keep[t]
		a.stateMu.RUnlock()
		if alreadyCollapsed && !existingRec.Partial {
			continue
		}
		if kept {
			continue
		}

		s := spans[t]

		// Rule 1: Turn > 0 (already guaranteed by turnSpans).
		// Rule 2: finished — last message is an assistant with non-empty text and no tool calls.
		lastMsg := convSnap[s.last]
		if !isCleanAnswer(lastMsg) {
			continue
		}

		// Rule 3: |W| >= context_collapse_min_bytes (W = all messages except U and A).
		// If this turn already has a mid-turn partial collapse record, upgrade it
		// unconditionally so the turn ends in a clean U+A full collapse rather
		// than staying stuck in partial state.
		wSize := 0
		for i := s.first + 1; i < s.last; i++ {
			wSize += messageSize(convSnap[i])
		}
		if !existingRec.Partial && wSize < a.Cfg.ContextCollapseMinBytes {
			continue
		}

		// Rule 5: not a subagent (IsLongSession already checks this).
		// Rule 6: for the most recent turn only, check async/inbox/suspended.
		if t == mostRecent {
			if asyncPending || inboxHas || suspended {
				continue
			}
		}

		// T5: size of the turn as it stands (U + W + A). A turn already found
		// not to shrink at exactly this size is not re-archived on every sweep.
		origBytes := messageSize(convSnap[s.first]) + wSize + messageSize(convSnap[s.last])
		a.stateMu.RLock()
		skippedAt, wasSkipped := a.collapseSkipped[t]
		a.stateMu.RUnlock()
		if wasSkipped && skippedAt == origBytes {
			continue
		}

		// Rule 7: archive to disk. On failure, skip this turn (one warning per session);
		// if upgrading from a partial collapse, the existing partial record is retained.
		// The archive carries the FULL turn (U + W + A): the tier-2 degrade later
		// replaces even U and A with a pointer line, so the archive is then the
		// only durable copy of the question and answer. The note still describes
		// W only — that's what left the context.
		var w []proxy.Message
		for i := s.first; i <= s.last; i++ {
			w = append(w, convSnap[i])
		}
		var wOnly []proxy.Message
		for i := s.first + 1; i < s.last; i++ {
			wOnly = append(wOnly, convSnap[i])
		}
		archive := wtools.SpillToCache(a.chatID(), fmt.Sprintf("turn-%d", t), renderWorkingSet(w))
		if archive == "" {
			if !a.collapseArchiveFailed {
				a.collapseArchiveFailed = true
				fmt.Fprintln(a.Out, Yellow("⚠ collapse: archive write failed for turn "+fmt.Sprint(t)+" — working set kept in context"))
			}
			continue
		}

		note := buildCollapseNote(t, wOnly, archive)
		a.warnIndexAppendFailure()
		rec := CollapseRecord{
			Turn:      t,
			Archive:   archive,
			WBytes:    wSize,
			Note:      note,
			Findings:  buildFindings(wOnly, archive),
			At:        time.Now(),
			Summary:   existingRec.Summary,
			NextSteps: existingRec.NextSteps,
			// Deterministic excerpt of the validated final answer (lastMsg
			// passed isCleanAnswer above). Never overwrites Summary — the
			// model-authored field stays separate.
			AnswerExcerpt: extractAnswerExcerpt(lastMsg),
		}
		// T5: a collapse must never inflate the request. Compare the exact
		// projected form (the SAME rendering contextProjection uses) with the
		// original BEFORE any side effect (memory index, record). If it is not
		// smaller, keep the original turn, drop the archive just written, say so
		// once, and remember the size so the sweep does not retry it.
		projectedContent := projectTailAnswerContent(convSnap[s.last].Content, rec, a.Cfg.ContextTailAnswerBytes)
		projected := messageSize(convSnap[s.first]) + len(*projectedContent)
		// The form this collapse REPLACES: for a full collapse, the original
		// turn; for a partial upgrade, the partial form the projection sends
		// now (the first mid-turn record's elided span is already out of the
		// request). Measuring a partial upgrade against the original turn let an
		// upgrade grow the request (review T5/fable).
		baseline := origBytes
		if existingRec.Partial {
			baseline = projectedTurnBytes(a.contextProjection(), t)
		}
		if projected >= baseline {
			_ = os.Remove(archive)
			a.stateMu.Lock()
			if a.collapseSkipped == nil {
				a.collapseSkipped = map[int]int{}
			}
			a.collapseSkipped[t] = origBytes
			a.stateMu.Unlock()
			fmt.Fprintln(a.Out, Dim(formatCollapseSkipNotice(t, projected, baseline)))
			continue
		}
		// Upgrading from a mid-turn partial collapse: preserve the model's
		// checkpoint metadata (stash pointer, next steps) and the existing
		// auto-index key — a finished turn must not silently lose the
		// "one pointer stays" promise made by collapse_context memory_key.
		// (A fresh record on a non-partial turn has none of these set.)
		// Stash-attempt flags carry over too: the upgrade performs no new
		// stash attempt, so the record must keep reporting the LAST attempt's
		// outcome, not silently claim a clean state.
		rec.NextSteps = existingRec.NextSteps
		rec.StashKey = existingRec.StashKey
		rec.StashDesc = existingRec.StashDesc
		rec.StashRefused = existingRec.StashRefused
		rec.StashWriteFailed = existingRec.StashWriteFailed
		rec.StashKeptFromPrior = existingRec.StashKeptFromPrior
		rec.MemoryKey = existingRec.MemoryKey
		// Auto-index into memory (best-effort): the value carries the user
		// request, the preserved summary, and the note so memory_search can
		// find the turn by its content, with the archive path as the
		// verbatim recovery reference. Always attempt a re-put on upgrade
		// from partial: the entry must gain indexValueForTurn content and
		// point at the FINISHED archive, not the stale partial one. Keep the
		// prior key on failure (entry may be stale — flagged, not dropped).
		newKey := a.indexCollapsedInMemory(rec, a.indexValueForTurn(t, rec))
		if newKey == "" && rec.MemoryKey != "" {
			rec.IndexRefreshFailed = true
		} else {
			rec.MemoryKey = newKey
			rec.IndexRefreshFailed = false
		}

		a.stateMu.Lock()
		a.collapsed[t] = rec
		a.stateMu.Unlock()

		// Report the true projected size via the SAME rendering the
		// projection uses (projectTailAnswerContent) — a parallel
		// arithmetic here would drift from what the model actually sees
		// (tail-answer cap, checkpoint-summary wrapper, note join). The
		// old hardcoded "0.4k sent" overstated the shrink; so did the
		// first fix, which counted the uncapped answer.
		// A.7: unified one-line format: prior tokens, sent tokens, archive
		// path, and what was dropped (msgs range + tool results) in one line.
		a.emitCollapseNotice(formatCollapseNotice(t, wSize, projected, wOnly, s.first+1, archive))
	}
}

// aggregateToolResults counts tool results by tool name from a slice of
// dropped messages. Tool-role messages carry the tool name in m.Name. Returns
// a map[name]count and a stable ordering slice (sorted by count desc, then name).
func aggregateToolResults(msgs []proxy.Message) map[string]int {
	counts := map[string]int{}
	for _, m := range msgs {
		if m.Role == "tool" && m.Name != "" {
			if strings.HasPrefix(m.ToolCallID, magicToolCallPrefix) || strings.HasPrefix(m.ToolCallID, "auto-counsel-") {
				continue
			}
			counts[m.Name]++
		}
	}
	return counts
}

// emitCollapseNotice sends a collapse notice through the notice path
// (SysNoteMsg → KindSessionNote in the TUI, rendered as a dim system note)
// rather than the assistant stream. When no event sink is attached (headless
// mode, tests), it falls back to a.Out so the notice is not lost.
func (a *App) emitCollapseNotice(text string) {
	a.emitNotice(text)
}

// emitNotice is the one path for a status line that must not land in the
// assistant or reasoning stream: SysNoteMsg when an event sink is attached,
// otherwise a line on a.Out (headless mode, tests). Callers pass PLAIN text:
// styled (Yellow/Dim) notices go through the sink path verbatim and the TUI
// renders them; the zero-sink fallback adds Dim only when a.Out is a
// terminal and NO_COLOR is unset, so a non-terminal fallback carries no
// escape sequence. A nil a or a nil/outless a.Out drops the notice
// (printMashuraPanelOutcome dropped its a.Out==nil guard, so nil-safety is
// here, not at the call site).
//
// STATUS-LINE WRITERS (audit, 0.8.11): every fmt.Fprintln(a.Out, …) status
// or cost writer that can fire WHILE output is on screen goes through this
// path. Moved to emitNotice: printMashuraPanelOutcome (mashura.go), the
// same outcome printer in the skill-creation review
// (skill_creation_pipeline.go), the async-subagent warning block
// (async_ops.go commitAsyncSubagentEffects), printSubagentNotice
// (subagent_guard.go), warnSubagentIncomplete (subagent_parallel.go), the
// registry-full fallback note, read-receipt, struggle suggest and
// auto-counsel lines (mashura.go), checkBudgetExhausted (cost_state.go),
// the BindChat sandbox warning and the context-pressure warning (app.go).
// Stayed on a.Out (idle point, no screen race): prune/collapse warnings
// (prune.go, collapse.go — turn-end paths), compact.go summaries,
// styleguides, tool_handlers, subagent progress (before any stream),
// turn_phases tool lines (main goroutine at idle).
func (a *App) emitNotice(text string) {
	if a == nil {
		// A nil App is a test-harness artifact; there is nothing to write to.
		return
	}
	a.callbackMu.Lock()
	sink := a.EventSink
	a.callbackMu.Unlock()
	if sink != nil {
		sink(SysNoteMsg{Text: text, Notice: true})
		return
	}
	if a.Out == nil {
		// No sink and no writer (closed headless pipe): drop rather than panic.
		return
	}
	if noticeStyled(a.Out) {
		text = Dim(text)
	}
	fmt.Fprintln(a.Out, text)
}

// isTerminalFile reports whether f is a terminal. A variable so tests can
// exercise the styled branch without a pty.
var isTerminalFile = func(f *os.File) bool { return term.IsTerminal(int(f.Fd())) }

// noticeStyled reports whether a notice written to w may carry ANSI styling.
func noticeStyled(w io.Writer) bool {
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	f, ok := w.(*os.File)
	return ok && isTerminalFile(f)
}

// formatToolAggregation renders a tool-name → count map as a sorted, capped
// summary string: top 4 tools by count desc, then "… (+N more tools)".
// Example: "read_file ×40, run_shell ×20, grep ×9, … (+2 more tools)".
func formatToolAggregation(counts map[string]int) string {
	type toolCount struct {
		Name  string
		Count int
	}
	var entries []toolCount
	for name, c := range counts {
		entries = append(entries, toolCount{name, c})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Count != entries[j].Count {
			return entries[i].Count > entries[j].Count
		}
		return entries[i].Name < entries[j].Name
	})
	const maxAggTools = 4
	var parts []string
	shown := 0
	for _, e := range entries {
		if shown >= maxAggTools {
			break
		}
		parts = append(parts, fmt.Sprintf("%s ×%d", e.Name, e.Count))
		shown++
	}
	summary := strings.Join(parts, ", ")
	if remaining := len(entries) - shown; remaining > 0 {
		summary += fmt.Sprintf(", … (+%d more tools)", remaining)
	}
	return summary
}

// formatCollapseNotice renders the A.7 unified collapse notice: one line
// with prior tokens, sent tokens, archive path, and what was dropped (msgs
// range + tool results aggregated by tool name, never call_ ids).
func formatCollapseNotice(turn, priorBytes, sentBytes int, dropped []proxy.Message, first int, archive string) string {
	priorTokens := priorBytes / charsPerToken
	sentTokens := sentBytes / charsPerToken
	var b strings.Builder
	fmt.Fprintf(&b, "· collapsed request %d: %d tokens → %d sent", turn, priorTokens, sentTokens)
	if len(dropped) > 0 {
		fmt.Fprintf(&b, " (msgs %d–%d", first, first+len(dropped)-1)
		toolAgg := aggregateToolResults(dropped)
		if len(toolAgg) > 0 {
			fmt.Fprintf(&b, ", %s", formatToolAggregation(toolAgg))
		}
		if n := countAutoRounds(dropped); n > 0 {
			fmt.Fprintf(&b, ", automatic mashura rounds (started by wakil): %d", n)
		}
		b.WriteString(")")
	}
	if archive != "" {
		fmt.Fprintf(&b, " → %s", archive)
	}
	return b.String()
}

// formatCollapseSkipNotice is the one-line notice printed when a collapse is
// skipped because the collapsed form would not be smaller than the original
// (T5): the original is sent unchanged.
func formatCollapseSkipNotice(turn, collapsedBytes, origBytes int) string {
	return fmt.Sprintf("· collapse skipped for request %d: collapsed form would be %d bytes, not smaller than the %d-byte original — original kept",
		turn, collapsedBytes, origBytes)
}

// stashFailureReason describes why the requested stash was not written, for
// the result caveat. Caller must not call it on a successful stash.
func stashFailureReason(rec CollapseRecord) string {
	switch {
	case rec.StashRefused:
		return "refused by namespacing"
	case rec.StashWriteFailed:
		return "write failed"
	default:
		return "unavailable"
	}
}

// collapseTailStart returns the start index of the kept tail of whole tool
// rounds immediately before before: the most recent assistant batch before
// before plus earlier batches kept while their combined size stays within
// 30 percent of the mid-turn ceiling, but no more than 30 percent of hardMax
// (whichever is smaller). It returns before when there is no completed round
// before before. hardMax is passed in (already computed before any locking)
// to avoid a lock-ordering hazard. At least the most recent round is always
// kept, even if it alone exceeds the cap.
func (a *App) collapseTailStart(s span, taskIdx, before, hardMax int) int {
	boundaryIdx := -1
	for i := before - 1; i > taskIdx; i-- {
		if a.Conv[i].Role == "assistant" && len(a.Conv[i].ToolCalls) > 0 {
			boundaryIdx = i
			break
		}
	}
	if boundaryIdx < 0 {
		return before
	}
	roundEnd := func(idx int) int {
		end := idx
		for j := idx + 1; j <= s.last && j < len(a.Conv) && a.Conv[j].Role == "tool"; j++ {
			end = j
		}
		return end
	}
	roundSize := func(from, to int) int {
		n := 0
		for i := from; i <= to; i++ {
			n += messageSize(a.Conv[i])
		}
		return n
	}
	tailStart := boundaryIdx
	// A zero ceiling disables the size walk: tailCap would be 0 and the
	// first round alone would exceed it. Return the first kept round
	// itself when it leaves a non-empty archive, else the legacy anchor at
	// before so the working set stays archived.
	if a.midTurnCollapseCeiling() <= 0 {
		if boundaryIdx <= taskIdx+1 {
			return before
		}
		return boundaryIdx
	}
	tailCap := a.midTurnCollapseCeiling() * 30 / 100
	// K3: the ceiling can exceed hardMax, so 30% of the ceiling can exceed
	// hardMax alone. Clamp the tail to 30% of hardMax (when > 0) so the
	// kept tail never dominates the request. At least the most recent
	// round is always kept — the walk starts from it and only adds earlier
	// rounds while they fit, so the clamp never drops it.
	if hardMax > 0 {
		hardCap := hardMax * 30 / 100
		// The findings part of the checkpoint (up to maxFindingsBytes) lives
		// next to the tail: reserve its room, but never more than half the
		// cap, and never below the one round the walk always keeps.
		reserve := maxFindingsBytes
		if reserve > hardCap/2 {
			reserve = hardCap / 2
		}
		hardCap -= reserve
		if hardCap < tailCap {
			tailCap = hardCap
		}
	}
	tailBytes := roundSize(boundaryIdx, roundEnd(boundaryIdx))
	for i := boundaryIdx - 1; i > taskIdx; i-- {
		if a.Conv[i].Role != "assistant" || len(a.Conv[i].ToolCalls) == 0 {
			continue
		}
		gs := roundSize(i, roundEnd(i))
		if tailBytes+gs > tailCap {
			break
		}
		tailStart = i
		tailBytes += gs
	}
	return tailStart
}

// handleCollapseContext implements the collapse_context tool: sweeps any
// newly-eligible finished prior turns via collapseFinishedTurns(), then
// archives and collapses the completed prefix of the current turn into a
// partial CollapseRecord. Explicit selection, distinct from the automatic
// writer (collapseMidTurnPrefix): this path archives the model's own
// completed work w = s.first+1 .. curAsstIdx-1, keeps the tail anchored at
// the collapse_context call itself (tailStart := curAsstIdx,
// boundaryCallID := tc.ID), and does NOT apply the automatic retention
// budget (collapseTailStart) — an explicit user/model collapse need not
// retain recent rounds for the automatic ceiling. Both writers anchor the
// record at the first kept assistant message, so the projection elides
// exactly the archived range and the task text is never modified. The
// collapse_context assistant message itself is never archived: it sits at
// tailStart, and its result follows it, so call and result stay paired in
// the kept tail.
func (a *App) handleCollapseContext(tc proxy.ToolCall) string {
	if !a.IsLongSession() {
		return "collapse_context: no-op in standard mode (use /mode long-session to enable context collapse)"
	}

	var args struct {
		Summary     string `json:"summary"`
		NextSteps   string `json:"next_steps"`
		MemoryKey   string `json:"memory_key"`
		Description string `json:"description"`
	}
	if tc.Function.Arguments != "" {
		if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
			return "ERROR: invalid arguments for collapse_context: " + err.Error()
		}
	}
	args.Summary = strings.TrimSpace(args.Summary)
	args.NextSteps = strings.TrimSpace(args.NextSteps)
	args.MemoryKey = strings.TrimSpace(args.MemoryKey)
	args.Description = strings.TrimSpace(args.Description)
	if args.Summary == "" {
		return "ERROR: collapse_context requires a non-empty 'summary' of the completed work"
	}

	// Step 1: sweep any finished prior turns that became eligible since the
	// start of the turn (e.g. deferred by Rule 6 while async work was active).
	a.stateMu.RLock()
	beforeCount := 0
	for _, r := range a.collapsed {
		if !r.Partial {
			beforeCount++
		}
	}
	a.stateMu.RUnlock()
	a.collapseFinishedTurns()
	a.stateMu.RLock()
	afterPriorCount := 0
	for _, r := range a.collapsed {
		if !r.Partial {
			afterPriorCount++
		}
	}
	// curTurn is read once, under the lock, and used for the rest of the
	// call: a /new on another goroutine resets it under stateMu.Lock.
	turn := a.curTurn
	_, curKept := a.keep[turn]
	existingCur, hasExistingCur := a.collapsed[turn]
	a.stateMu.RUnlock()
	priorCollapsed := afterPriorCount - beforeCount

	if turn <= 0 {
		if priorCollapsed > 0 {
			return fmt.Sprintf("collapsed %d prior request(s); no active request prefix to collapse", priorCollapsed)
		}
		return "collapse_context: no active request prefix to collapse"
	}
	if curKept {
		if priorCollapsed > 0 {
			return fmt.Sprintf("collapsed %d prior request(s); current request %d is exempted by /keep", priorCollapsed, turn)
		}
		return fmt.Sprintf("collapse_context: request %d is exempted from collapse by /keep", turn)
	}

	// Guard: if async work is actively running or sitting in the inbox,
	// defer collapsing the current turn's prefix so async op handles and
	// correlation context stay visible until delivery.
	if a.countActiveAsyncOps() > 0 || a.hasInboxContent() {
		if priorCollapsed > 0 {
			return fmt.Sprintf("collapsed %d prior request(s); current request prefix deferred while async operations are pending", priorCollapsed)
		}
		return "collapse_context: deferred for current request while async operations or inbox deliveries are pending"
	}

	a.convMu.RLock()
	spans := turnSpansFromSlice(a.Conv)
	s, ok := spans[turn]
	if !ok {
		a.convMu.RUnlock()
		if priorCollapsed > 0 {
			return fmt.Sprintf("collapsed %d prior request(s)", priorCollapsed)
		}
		return "collapse_context: nothing in current request to collapse yet"
	}

	// Invariant: collapse_context reduces only the MODEL's own earlier work in
	// the turn (tool calls/results/assistant text AFTER the user's message). The
	// user's message — its text, @-attached file contents and images — is the
	// first message of the turn and is never part of the collapsed range or
	// elided by the projection. If the turn does not start with the user's
	// message we cannot tell the brief from the working set: refuse.
	if a.Conv[s.first].Role != "user" {
		a.convMu.RUnlock()
		return "collapse_context: refused — the current request does not start with the user's message, so its brief cannot be told apart from the working set; nothing was collapsed"
	}
	curAsstIdx := findBoundaryAssistantIdx(a.Conv, s, tc.ID)
	if curAsstIdx <= s.first+1 {
		a.convMu.RUnlock()
		if priorCollapsed > 0 {
			res := fmt.Sprintf("collapsed %d prior request(s); no completed tool rounds in current request %d to collapse yet", priorCollapsed, turn)
			if args.NextSteps != "" {
				res += "\nNext steps: " + args.NextSteps
			}
			return res
		}
		return "collapse_context: no completed tool rounds in the current request to collapse yet (call after completing at least one tool round)"
	}

	// If collapse_context was already called in the SAME assistant tool batch,
	// curAsstIdx matches the existing partial record's boundary assistant index.
	if hasExistingCur && existingCur.Partial {
		prevIdx := findBoundaryAssistantIdx(a.Conv, s, existingCur.BoundaryCallID)
		if prevIdx == curAsstIdx {
			a.convMu.RUnlock()
			res := fmt.Sprintf("collapse_context: current prefix up to this tool batch is already collapsed (archive: %s)", existingCur.Archive)
			if args.MemoryKey != "" {
				res += "\nNOTE: a new memory_key is ignored for an already-collapsed prefix — the earlier stash pointer is unchanged."
			}
			return res
		}
	}

	// Explicit selection: archive everything the model completed before
	// the collapse_context call itself (s.first+1 .. curAsstIdx-1) and keep
	// the tail from curAsstIdx on. Unlike collapseMidTurnPrefix, this
	// path does not consult collapseTailStart / the automatic 30%-of-
	// ceiling retention budget — keeping all earlier rounds would leave
	// nothing to archive.
	tailStart := curAsstIdx
	boundaryCallID := tc.ID
	// Extract the completed prefix of the current turn: s.first+1 .. tailStart-1.
	w := make([]proxy.Message, 0, tailStart-(s.first+1))
	wSize := 0
	for i := s.first + 1; i < tailStart; i++ {
		w = append(w, a.Conv[i])
		wSize += messageSize(a.Conv[i])
	}
	a.convMu.RUnlock()

	// Minimum threshold for explicit mid-turn collapse: min(ContextCollapseMinBytes, 512)
	// when ContextCollapseMinBytes > 0.
	minBytes := a.Cfg.ContextCollapseMinBytes
	if minBytes > 512 {
		minBytes = 512
	}
	if wSize < minBytes {
		if priorCollapsed > 0 {
			return fmt.Sprintf("collapsed %d prior request(s); current request prefix (%d chars) is below minimum collapse threshold (%d chars)", priorCollapsed, wSize, minBytes)
		}
		return fmt.Sprintf("collapse_context: current request working set (%d chars) is below minimum collapse threshold (%d chars)", wSize, minBytes)
	}

	archive := wtools.SpillToCache(a.chatID(), fmt.Sprintf("turn-%d-part", turn), renderWorkingSet(w))
	if archive == "" {
		if !a.collapseArchiveFailed {
			a.collapseArchiveFailed = true
			fmt.Fprintln(a.Out, Yellow("⚠ collapse: archive write failed for turn "+fmt.Sprint(turn)+" — working set kept in context"))
		}
		return "collapse_context: archive write failed — working set kept in context"
	}

	note := buildCollapseNote(turn, w, archive)
	a.warnIndexAppendFailure()
	rec := CollapseRecord{
		Turn:           turn,
		Archive:        archive,
		WBytes:         wSize,
		Note:           note,
		Findings:       buildFindings(w, archive),
		At:             time.Now(),
		Partial:        true,
		BoundaryCallID: boundaryCallID,
		Summary:        args.Summary,
		NextSteps:      args.NextSteps,
	}
	// T5: never inflate. The checkpoint block replaces the working set in the
	// projection; if it (plus the stash line it would gain) is not smaller than
	// the working set, keep the original, remove the archive just written, and
	// say so — before the stash/index side effects.
	// Measure what would actually be stored and projected: the qualified stash
	// key and the default description that stashCollapse applies, and the
	// "\n\n" separator contextProjection puts before the checkpoint. The working
	// set compared against is the span still VISIBLE in the projection — an
	// earlier partial record may already have elided its head.
	cpEstimate := len(projectedCheckpointForGate(rec, a.chatID(), args.MemoryKey, args.Description))
	visible := a.visibleWorkingSetBytes(s, tailStart, boundaryCallID)
	if cpEstimate >= visible {
		_ = os.Remove(archive)
		res := fmt.Sprintf("collapse_context: skipped — the checkpoint would be %d bytes, not smaller than the %d-byte working set still in context, so the original was kept unchanged", cpEstimate, visible)
		if priorCollapsed > 0 {
			res = fmt.Sprintf("collapsed %d prior request(s); ", priorCollapsed) + res
		}
		if args.NextSteps != "" {
			res += "\nNext steps: " + args.NextSteps
		}
		return res
	}
	if args.MemoryKey != "" {
		key, desc, refused := a.stashCollapse(rec, args.MemoryKey, args.Description)
		switch {
		case key != "":
			rec.StashKey, rec.StashDesc = key, desc
		case refused:
			rec.StashRefused = true
		default:
			rec.StashWriteFailed = true
		}
		// Non-destructive on EVERY failure mode: a refused, failed, or
		// unavailable replacement must not silently drop the "one pointer
		// stays" promise of an earlier stash on a partial record.
		if rec.StashKey == "" && existingCur.Partial && existingCur.StashKey != "" {
			rec.StashKey, rec.StashDesc = existingCur.StashKey, existingCur.StashDesc
			rec.StashKeptFromPrior = true
		}
	} else if existingCur.Partial {
		// Repeated collapse without a new memory_key: keep the earlier
		// stash pointer — a later collapse must not silently drop the
		// "one pointer stays" promise of the first one.
		rec.StashKey, rec.StashDesc = existingCur.StashKey, existingCur.StashDesc
	}
	// Auto-index (mid-tier, 7d) — discovery layer on top of the archive.
	// Carry forward the existing key and refresh the same entry (the
	// checkpoint block is cumulative across repeated collapses). On refresh
	// failure the prior key is RETAINED — the entry may be stale, but the
	// pointer must not silently vanish from the collapse record.
	prevKey := existingCur.MemoryKey
	rec.MemoryKey = prevKey
	if newKey := a.indexCollapsedInMemory(rec, buildPartialCheckpointBlock(rec)); newKey != "" {
		rec.MemoryKey = newKey
	} else if prevKey != "" {
		rec.IndexRefreshFailed = true
	}
	cpLen := len(buildPartialCheckpointBlock(rec))

	a.stateMu.Lock()
	if a.curTurn != turn {
		// The session was reset (/new) after the turn was read: the record
		// would land in the wrong conversation. Drop the archive and stop.
		a.stateMu.Unlock()
		_ = os.Remove(archive)
		return "collapse_context: the session changed while collapsing — this request was not collapsed"
	}
	if a.collapsed == nil {
		a.collapsed = map[int]CollapseRecord{}
	}
	a.collapsed[turn] = rec
	a.midTurnCollapses++
	a.stateMu.Unlock()

	a.emitCollapseNotice(formatCollapseNotice(turn, wSize, cpLen, w, s.first+1, archive))

	var b strings.Builder
	fmt.Fprintf(&b, "collapsed request %d working set (%d bytes → %d bytes checkpoint; full record at %s — host-side path: read it with read_file, a sandbox-shell \"not found\" does not mean it is gone)",
		turn, wSize, cpLen, archive)
	if priorCollapsed > 0 {
		fmt.Fprintf(&b, " + %d prior request(s)", priorCollapsed)
	}
	// Operation-specific memory caveats (1.4): the model must know which
	// recall paths are usable, not just "something failed".
	switch {
	case a.MemoryStore == nil:
		b.WriteString("\nNOTE: no memory store — recall is archive-read only (read_file the path above).")
	case rec.StashKeptFromPrior:
		fmt.Fprintf(&b, "\nNOTE: requested memory_key was not written (%s) — retained earlier stash %s; archive is the durable copy.",
			stashFailureReason(rec), rec.StashKey)
	case rec.StashRefused:
		fmt.Fprintf(&b, "\nNOTE: memory_key refused (must live under ctx/%s/); archive is the durable copy — recall via read_file %s.", a.chatID(), archive)
	case rec.StashWriteFailed:
		fmt.Fprintf(&b, "\nNOTE: memory stash write failed — archive is the durable copy; recall via read_file %s.", archive)
	case rec.IndexRefreshFailed:
		fmt.Fprintf(&b, "\nNOTE: memory index refresh failed — entry %s may be stale (older archive reference); archive is current at %s.", rec.MemoryKey, archive)
	}
	return b.String()
}

// midTurnCollapseCeiling returns the absolute ceiling (chars) for the
// mid-turn collapse of the current turn's completed prefix. It is the
// new config key ContextCollapseCeilingTokens converted with the codebase
// token estimate (chars per token); 0 disables the absolute ceiling. A
// mid-turn collapse never alters the task message, appends at most one
// checkpoint, and keeps recent rounds verbatim up to 30 percent of the
// ceiling (see collapseMidTurnPrefix).
func (a *App) midTurnCollapseCeiling() int {
	if a.Cfg.ContextCollapseCeilingTokens <= 0 {
		return 0
	}
	return a.Cfg.ContextCollapseCeilingTokens * charsPerToken
}

// collapseMidTurnPrefix collapses the completed prefix of the current
// turn when the projected request exceeds the ceiling.
//
// It is evaluated between tool calls inside streamTurn (besides the
// in-loop pruneCheck) — the only automatic mid-turn collapse there ever
// is. The task message is never altered: the projection sends it verbatim,
// then at most one checkpoint as its own message, then the recent rounds
// verbatim. The archived range is everything between the task message and
// a recent tail of whole rounds (one assistant message with tool calls
// plus the tool messages that follow it, matched by ToolCallID), kept up
// to 30 percent of the ceiling with at least the most recent round always
// kept. The record's BoundaryCallID anchors at the first kept assistant
// message, so tool-call/tool-result pairs stay intact, and the record is a
// partial CollapseRecord with the same semantics as the model's own
// collapse_context call. Surfaced with the same "collapsed request"
// line, marked mid-turn.
func (a *App) collapseMidTurnPrefix() {
	if !a.IsLongSession() || a.curTurn <= 0 {
		return
	}
	a.stateMu.RLock()
	_, kept := a.keep[a.curTurn]
	a.stateMu.RUnlock()
	if kept {
		return
	}

	_, _, hardMax := a.activeThresholds()
	ceiling := a.midTurnCollapseCeiling()
	// Already partially collapsed at this boundary? Do not re-archive,
	// re-index or reprint for the same boundary (rule E-f).
	a.stateMu.RLock()
	existingRec, existingOk := a.collapsed[a.curTurn]
	a.stateMu.RUnlock()
	existing := existingOk && existingRec.Partial
	// Either threshold crossing fires; whichever comes first. The
	// projection is the measure: after a partial collapse it already
	// excludes the archived prefix, so a call that left the request
	// still over the threshold advances the boundary instead of
	// re-collapsing the same prefix.
	projected := a.sentSize(a.contextProjection())
	if projected <= hardMax && (ceiling <= 0 || projected <= ceiling) {
		return
	}

	a.convMu.RLock()
	spans := turnSpansFromSlice(a.Conv)
	s, ok := spans[a.curTurn]
	if !ok {
		a.convMu.RUnlock()
		return
	}
	// s.first may be the system preamble (which also carries this turn's
	// Turn number, stamped by appendConv). The task message is the first
	// user-role message of the turn: find it and never remove it (or
	// anything before it) — rule f.
	taskIdx := s.first
	for taskIdx <= s.last && a.Conv[taskIdx].Role != "user" {
		taskIdx++
	}
	if taskIdx > s.last {
		a.convMu.RUnlock()
		return
	}
	// The boundary is the most recent assistant message with tool calls
	// in the current turn: the batch that started the round which has
	// just completed. From it, walk backwards by whole rounds — one
	// assistant message with tool calls plus the consecutive tool
	// messages that follow it, matched by ToolCallID — keeping groups
	// until their sizes would exceed 30 percent of the absolute ceiling.
	// At least the single most recent group is always kept.
	boundaryIdx := -1
	for i := s.last; i > taskIdx; i-- {
		if a.Conv[i].Role == "assistant" && len(a.Conv[i].ToolCalls) > 0 {
			boundaryIdx = i
			break
		}
	}
	if boundaryIdx <= taskIdx+1 {
		a.convMu.RUnlock()
		return
	}
	// Derive the kept tail of whole rounds before the boundary exactly as
	// the model-initiated writer does, so both writers share one walk.
	tailStart := a.collapseTailStart(s, taskIdx, boundaryIdx+1, hardMax)
	// Already collapsed up to this tail? The previous record anchors at
	// the first kept batch (its BoundaryCallID). If that anchor is at or
	// before the tail this pass would keep, the range [taskIdx+1,
	// tailStart) is already elided: re-archiving, re-indexing or
	// reprinting would repeat the same collapse. A boundary that has not
	// advanced never moves backward either, so an explicit or earlier
	// record is never shrunk.
	if existing {
		prevIdx := findBoundaryAssistantIdx(a.Conv, s, existingRec.BoundaryCallID)
		if prevIdx >= 0 && prevIdx >= tailStart {
			a.convMu.RUnlock()
			return
		}
	}
	// The range (taskIdx+1 .. tailStart-1) is what is archived; the tail
	// is the retained latest whole rounds (see collapseTailStart). The
	// immutable task/system messages can exceed the ceiling on their
	// own: never sacrifice the retained latest pairs to force the
	// request under the ceiling, and never move tailStart after w and
	// the archive are built — that would silently elide rounds that
	// were never archived and drop the latest work.
	w := make([]proxy.Message, 0, tailStart-(taskIdx+1))
	wSize := 0
	for i := taskIdx + 1; i < tailStart; i++ {
		w = append(w, a.Conv[i])
		wSize += messageSize(a.Conv[i])
	}
	// Snapshot under lock so the anchor read below uses consistent conv
	// state; convSnap is the pre-collapse transcript.
	convSnap := append([]proxy.Message(nil), a.Conv...)
	a.convMu.RUnlock()
	minBytes := a.Cfg.ContextCollapseMinBytes
	if minBytes > 512 {
		minBytes = 512
	}
	if wSize < minBytes {
		return
	}
	archive := wtools.SpillToCache(a.chatID(), fmt.Sprintf("turn-%d-part", a.curTurn), renderWorkingSet(w))
	if archive == "" {
		if !a.collapseArchiveFailed {
			a.collapseArchiveFailed = true
			fmt.Fprintln(a.Out, Yellow("⚠ collapse: archive write failed for turn "+fmt.Sprint(a.curTurn)+" — working set kept in context"))
		}
		return
	}
	note := buildCollapseNote(a.curTurn, w, archive)
	a.warnIndexAppendFailure()
	// The record anchors at the first kept assistant message, so the
	// verbatim tail passes through the projection unchanged.
	tailCallID := ""
	if len(convSnap[tailStart].ToolCalls) > 0 {
		tailCallID = convSnap[tailStart].ToolCalls[0].ID
	}
	rec := CollapseRecord{
		Turn:           a.curTurn,
		Archive:        archive,
		WBytes:         wSize,
		Note:           note,
		Findings:       buildFindings(w, archive),
		At:             time.Now(),
		Partial:        true,
		BoundaryCallID: tailCallID,
	}
	// Advancing an automatic boundary must preserve the model's explicit
	// checkpoint and recall pointer from an earlier collapse in this turn.
	if existing {
		rec.Summary, rec.NextSteps = existingRec.Summary, existingRec.NextSteps
		rec.StashKey, rec.StashDesc = existingRec.StashKey, existingRec.StashDesc
		rec.StashRefused = existingRec.StashRefused
		rec.StashWriteFailed = existingRec.StashWriteFailed
		rec.StashKeptFromPrior = existingRec.StashKeptFromPrior
	}
	// T5 never-inflate: a checkpoint that is not smaller than the
	// working set it replaces is not worth recording.
	cpEstimate := len(buildPartialCheckpointBlock(rec))
	if cpEstimate >= wSize {
		_ = os.Remove(archive)
		return
	}
	a.stateMu.RLock()
	prevKey := a.collapsed[a.curTurn].MemoryKey
	a.stateMu.RUnlock()
	rec.MemoryKey = prevKey
	if newKey := a.indexCollapsedInMemory(rec, buildPartialCheckpointBlock(rec)); newKey != "" {
		rec.MemoryKey = newKey
	} else if prevKey != "" {
		rec.IndexRefreshFailed = true
	}
	a.stateMu.Lock()
	if a.collapsed == nil {
		a.collapsed = map[int]CollapseRecord{}
	}
	a.collapsed[a.curTurn] = rec
	a.midTurnCollapses++
	a.stateMu.Unlock()

	// The notice reports the actual archived size and the actual
	// checkpoint size (cpEstimate is measured above from the stored
	// record, before any stash/index side effects).
	a.emitCollapseNotice(formatCollapseNotice(a.curTurn, wSize, cpEstimate, w, taskIdx+1, archive) + " [mid-turn]")
}

// isCleanAnswer reports whether m is a finished assistant message: role
// "assistant", non-empty text content, and no tool calls.
func isCleanAnswer(m proxy.Message) bool {
	return m.Role == "assistant" &&
		m.Content != nil && *m.Content != "" &&
		len(m.ToolCalls) == 0
}

// messageSize returns the approximate size (bytes) of a message's content +
// tool-call arguments.
func messageSize(m proxy.Message) int {
	n := 0
	if m.Content != nil {
		n += len(*m.Content)
	}
	for _, tc := range m.ToolCalls {
		n += len(tc.Function.Arguments)
	}
	return n
}

// collapseArchiveFailed is declared on App (app.go) — this comment is the
// field doc. Turn goroutine only — no lock needed.

// isLoadModuleSchemas reports whether m is a loaded module's schemas
// carrying message (identity: role tool, name load_module, pinned). This
// is the one verdict Block 1 of the Stage 1 fixes round 2 uses
// everywhere a collapse could drop it: presence is a boolean over the
// projected payload by identity, never a content search, never the
// registry flag alone.
func isLoadModuleSchemas(m proxy.Message) bool {
	if m.Role != "tool" || m.Name != "load_module" || !m.Pinned {
		return false
	}
	// A schemas message carries the harness-rendered
	// `Module "name" loaded:` header. Error results of load_module are
	// pinned too (finalizeToolResult pins the name), but they are NOT
	// schemas and are never preserved across collapse.
	_, ok := moduleSchemaName(m)
	return ok
}

// moduleSchemaName extracts the module name from a schemas message's
// content ("Module %q loaded:"). The content is harness-rendered, so the
// name is safe to compare exactly; a message whose header does not
// parse is not a schemas message.
func moduleSchemaName(m proxy.Message) (string, bool) {
	if m.Role != "tool" || m.Name != "load_module" {
		return "", false
	}
	c := DerefStr(m.Content)
	rest, ok := strings.CutPrefix(c, `Module "`)
	if !ok {
		return "", false
	}
	name, _, ok := strings.Cut(rest, `" loaded`)
	if !ok {
		return "", false
	}
	return name, true
}

// preservedSchemaMessages returns the indices of every message in
// msgs[from:to] that must survive a collapse: load_module schema
// messages (by identity), plus their parent assistant tool-call
// message and the sibling tool results of that message — never orphaned
// in either direction (the Compact rule, compact.go:427-530). A pinned
// result that is not a load_module schema message (a subagent result
// is pinned too) is NOT preserved: only load_module schemas are exempt
// from collapse.
func preservedSchemaMessages(msgs []proxy.Message, from, to int) map[int]bool {
	keep := map[int]bool{}
	for i := from; i < to; i++ {
		if !isLoadModuleSchemas(msgs[i]) {
			continue
		}
		keep[i] = true
		if msgs[i].ToolCallID == "" {
			continue
		}
		// Parent: nearest preceding assistant message whose tool_calls
		// carry this ToolCallID, bounded by the previous user message.
		parent := -1
		for j := i - 1; j >= from; j-- {
			if msgs[j].Role == "user" {
				break
			}
			if msgs[j].Role != "assistant" {
				continue
			}
			for _, tc := range msgs[j].ToolCalls {
				if tc.ID == msgs[i].ToolCallID {
					parent = j
					break
				}
			}
			if parent >= 0 {
				break
			}
		}
		if parent < 0 {
			continue
		}
		keep[parent] = true
		// All sibling results of that assistant message, bounded by the
		// next assistant or user message (mirrors compact.go:483-494).
		ids := map[string]bool{}
		for _, tc := range msgs[parent].ToolCalls {
			ids[tc.ID] = true
		}
		for k := parent + 1; k < to; k++ {
			if msgs[k].Role == "assistant" || msgs[k].Role == "user" {
				break
			}
			if msgs[k].Role == "tool" && ids[msgs[k].ToolCallID] {
				keep[k] = true
			}
		}
	}
	return keep
}

// materializeCollapsed replaces collapsed turns in a.Conv with their
// U + A + note (the projection content), then clears all collapse records.
// This is the fallback path when compaction or hard-max must operate on
// the real slice the model sees. After materialisation, a.Conv IS the
// projection — no more filtering needed until new turns are collapsed.
func (a *App) materializeCollapsed() {
	a.stateMu.RLock()
	if len(a.collapsed) == 0 {
		a.stateMu.RUnlock()
		return
	}
	a.stateMu.RUnlock()

	// Materialize from the collapse projection only: the prune layer
	// stays a pure projection on top of Conv (a.Conv keeps originals;
	// pruning stubs never bake into Conv).
	proj := a.collapseProjection(a.Conv)
	// Clear checkpoints before restructuring a.Conv so early returns in
	// Compact() never leave stale ConvLen indices pointing into a shortened Conv.
	// Lock order: clearCheckpoints acquires cpMu (before convMu).
	a.clearCheckpoints()
	a.convMu.Lock()
	a.Conv = proj
	a.convMu.Unlock()

	a.stateMu.Lock()
	a.collapsed = nil
	a.stateMu.Unlock()
}

// pruneCollapseOnRewind removes collapse/keep entries for turns that no longer
// exist in a.Conv after a rewind truncation, or that exist but no longer end
// with a clean answer (for full records) or whose BoundaryCallID no longer
// resolves (for partial records). Resets turnSeq to the max remaining Turn.
func (a *App) pruneCollapseOnRewind() {
	a.convMu.RLock()
	spans := turnSpansFromSlice(a.Conv)
	maxTurn := 0
	// For each remaining turn, check if it still ends with a clean answer.
	turnLastMsg := map[int]proxy.Message{}
	for _, m := range a.Conv {
		if m.Turn > 0 {
			turnLastMsg[m.Turn] = m
			if m.Turn > maxTurn {
				maxTurn = m.Turn
			}
		}
	}
	convSnap := a.Conv
	a.convMu.RUnlock()

	a.stateMu.Lock()
	if a.collapsed != nil {
		for t, rec := range a.collapsed {
			lastMsg, exists := turnLastMsg[t]
			if !exists {
				delete(a.collapsed, t)
				continue
			}
			if rec.Partial {
				s, sok := spans[t]
				if !sok || findBoundaryAssistantIdx(convSnap, s, rec.BoundaryCallID) <= s.first+1 {
					delete(a.collapsed, t)
				}
				continue
			}
			if !isCleanAnswer(lastMsg) {
				delete(a.collapsed, t)
			}
		}
	}
	if a.keep != nil {
		for t := range a.keep {
			if _, exists := turnLastMsg[t]; !exists {
				delete(a.keep, t)
			}
		}
	}
	// Rewind: records of removed rounds are deleted by presence in Conv
	// (the surviving messages), never by the stored ConvIdx — that index
	// is stale across rewind/compaction and must not let a surviving round
	// lose its record.
	if a.pruneRounds != nil {
		present := make(map[string]bool, len(convSnap))
		for _, m := range convSnap {
			for _, tc := range m.ToolCalls {
				present[tc.ID] = true
			}
		}
		for id, rec := range a.pruneRounds {
			if rec.FirstCall != "" && !present[rec.FirstCall] {
				delete(a.pruneRounds, id)
				delete(a.prunedRounds, id)
			}
		}
		for path, lock := range a.pruneLocked {
			if _, ok := a.pruneRounds[lock.MarkedRound]; !ok {
				delete(a.pruneLocked, path)
			}
		}
	}
	a.turnSeq = maxTurn
	a.stateMu.Unlock()
}

// collapsedRecords returns the collapse records as a slice for session
// persistence. Under stateMu.RLock.
func (a *App) collapsedRecords() []CollapseRecord {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	if len(a.collapsed) == 0 {
		return nil
	}
	out := make([]CollapseRecord, 0, len(a.collapsed))
	for _, rec := range a.collapsed {
		out = append(out, rec)
	}
	return out
}

// CollapsedRecords is the exported form of collapsedRecords for
// cross-package callers (the bench --result-json summary needs the count).
func (a *App) CollapsedRecords() []CollapseRecord { return a.collapsedRecords() }

// CollapseCounts returns (midTurn, turnEnd):
//   - midTurn: count of mid-turn collapses (automatic ceiling collapses and
//     model-invoked collapse_context), preserved even when a turn later
//     upgrades to a full turn-end collapse. Falls back to counting Partial
//     records in a.collapsed if a caller populated records directly.
//   - turnEnd: count of full turn-end collapses (!rec.Partial) in a.collapsed.
func (a *App) CollapseCounts() (midTurn, turnEnd int) {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	partialCount := 0
	for _, rec := range a.collapsed {
		if rec.Partial {
			partialCount++
		} else {
			turnEnd++
		}
	}
	midTurn = a.midTurnCollapses
	if partialCount > midTurn {
		midTurn = partialCount
	}
	return midTurn, turnEnd
}

// DeclinedCallCount returns the session-cumulative count of tool calls whose
// result was declined by the user or by policy (the "[declined by user]"
// marker). Guarded by stateMu to match the increment in finalizeToolResult.
func (a *App) DeclinedCallCount() int {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	return a.declinedCalls
}

// ReaderCallCount returns the session-cumulative number of reader calls
// made (0.8.24). Used by the headless ResultJSON writer.
// addReaderCalls folds reader calls made inside subagents into the
// session counter (Block 5), mutex-guarded for parallel join points.
func (a *App) addReaderCalls(n int) {
	if n == 0 {
		return
	}
	a.stateMu.Lock()
	a.readerCalls += n
	a.stateMu.Unlock()
}

func (a *App) ReaderCallCount() int {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	return a.readerCalls
}

// ReaderFallbackCount returns the session-cumulative number of reader
// fallbacks (error/timeout/empty/length/no-benefit). Used by ResultJSON.
func (a *App) ReaderFallbackCount() int {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	return a.readerFallbacks
}

// ReaderBytes returns the session-cumulative (rawBytes, digestBytes) the
// reader has condensed. Used by the headless ResultJSON writer so the
// A/B harness can compare compressed sizes without re-reading spills.
func (a *App) ReaderBytes() (int64, int64) {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	return a.readerRawBytes, a.readerDigestBytes
}

// ReadRawCallCount returns the session-cumulative number of read_raw
// calls served. Used by ResultJSON.
func (a *App) ReadRawCallCount() int {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	return a.readRawCalls
}

// ReaderLastDecision returns the eligibility-gate outcome of the last
// gate check ("fired" or the rejection reason). Empty when no check ran.
// Observability only: the A/B harness surfaces it so a silent
// reader_calls:0 names the gate that refused.
func (a *App) ReaderLastDecision() string {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	return a.readerDecision
}

// recordReaderDecision stores the last gate outcome (observability only).
func (a *App) recordReaderDecision(d string) {
	a.stateMu.Lock()
	a.readerDecision = d
	a.stateMu.Unlock()
}

// SetDeclinedCallCount sets the declined-call counter. Test helper for
// wiring-package tests that cannot access the unexported field directly.
func (a *App) SetDeclinedCallCount(n int) {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	a.declinedCalls = n
}

// AutoRoundsInConv counts automatic Mashura rounds in a conversation
// (same rule as countAutoRounds): a user-role message carrying the
// auto-counsel header, or a legacy auto-counsel tool call id.
func AutoRoundsInConv(conv []proxy.Message) int { return countAutoRounds(conv) }

// keepSlice returns the keep set as a slice for session persistence.
func (a *App) keepSlice() []int {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	if len(a.keep) == 0 {
		return nil
	}
	out := make([]int, 0, len(a.keep))
	for t := range a.keep {
		out = append(out, t)
	}
	return out
}

// AddKeep exempts turn n from collapse. If the turn is already collapsed,
// the collapse record is deleted so the turn is sent in full again.
func (a *App) AddKeep(n int) error {
	if n <= 0 {
		return fmt.Errorf("invalid request number %d (must be > 0)", n)
	}
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	if a.keep == nil {
		a.keep = map[int]bool{}
	}
	a.keep[n] = true
	// If already collapsed, remove the record so it's sent in full again.
	if a.collapsed != nil {
		delete(a.collapsed, n)
	}
	return nil
}

// RemoveKeep removes the keep exemption for turn n, allowing it to be
// collapsed again at the next request.
func (a *App) RemoveKeep(n int) {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	if a.keep != nil {
		delete(a.keep, n)
	}
}

// RestoreTurnState rebuilds the collapsed/keep maps from a saved Session and
// resets turnSeq to the max Turn in a.Conv. Called from LoadSession,
// ResumeConversation, and SetConv (daemon resume paths).
func (a *App) RestoreTurnState(s *Session) {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	a.restoreTurnStateLocked(s)
}

// restoreTurnStateLocked restores collapse and turn numbering while the caller
// holds stateMu. InstallSession uses this to keep transcript installation and
// restoration atomic without recursively acquiring the non-reentrant mutex.
func (a *App) restoreTurnStateLocked(s *Session) {
	// Always reset: an empty/legacy session should clear any prior state.
	a.collapsed = map[int]CollapseRecord{}
	a.midTurnCollapses = 0
	for _, rec := range s.Collapsed {
		a.collapsed[rec.Turn] = rec
	}
	a.keep = map[int]bool{}
	for _, t := range s.Keep {
		a.keep[t] = true
	}
	a.lastOutcomeSuspended = false

	// Reset turnSeq to the max Turn in a.Conv so new turns continue
	// numbering after the restored history. Lock order is stateMu → convMu.
	a.convMu.RLock()
	maxTurn := 0
	for _, m := range a.Conv {
		if m.Turn > maxTurn {
			maxTurn = m.Turn
		}
	}
	a.convMu.RUnlock()
	a.turnSeq = maxTurn

	// Layer 5: restore the per-chat /prune override (persists with
	// the session; no config write).
	a.setPruneOverride(s.PruneOverride)
	// Resume: pruned state and round ids restored.
	a.restorePruneState(s)
}

// projectedCheckpointForGate returns the checkpoint text the projection would
// carry for rec once stored under the given stash key and description: the
// key is namespaced the way stashCollapse namespaces it, an empty description
// takes stashCollapse's default, and the block is joined to the user message
// with the "\n\n" separator contextProjection uses. Used only to decide
// whether a collapse shrinks the request; it writes nothing.
func projectedCheckpointForGate(rec CollapseRecord, chatID, memoryKey, description string) string {
	if memoryKey != "" {
		key := memoryKey
		if !strings.Contains(key, "/") {
			key = "ctx/" + chatID + "/" + key
		}
		if description == "" {
			description = "model stash of collapsed working set (request " + fmt.Sprint(rec.Turn) + ")"
		}
		rec.StashKey, rec.StashDesc = key, description
	}
	return "\n\n" + buildPartialCheckpointBlock(rec)
}

// visibleWorkingSetBytes is the size of the current turn's working set that the
// projection still sends: messages after the turn's user message up to the
// boundary, minus anything an existing partial record for this turn already
// elided (its head up to that record's boundary is not in the projection).
func (a *App) visibleWorkingSetBytes(s span, curAsstIdx int, _ string) int {
	from := s.first + 1
	a.stateMu.RLock()
	prior, hadPrior := a.collapsed[a.curTurn]
	a.stateMu.RUnlock()
	if hadPrior && prior.Partial && prior.BoundaryCallID != "" {
		if b := findBoundaryAssistantIdx(a.Conv, s, prior.BoundaryCallID); b > from {
			from = b
		}
	}
	n := 0
	for i := from; i < curAsstIdx; i++ {
		n += messageSize(a.Conv[i])
	}
	return n
}

// projectedTurnBytes is the size turn t carries in the projection proj: the
// bytes of the messages the request would send for it. The gate for a partial
// upgrade uses this so the comparison is against what is actually sent now.
func projectedTurnBytes(proj []proxy.Message, t int) int {
	n := 0
	for _, m := range proj {
		if m.Turn == t {
			n += messageSize(m)
		}
	}
	return n
}
