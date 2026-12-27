package agent

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
)

const (
	// duplicateSoftInterceptThreshold is the call count where identical read/search
	// tool calls in the same non-mutating epoch are intercepted locally and returned
	// as a synthetic warning/guidance result rather than re-executing or aborting.
	duplicateSoftInterceptThreshold = 3

	// duplicateLoopThreshold is the number of identical read/search tool calls
	// within a single non-mutating epoch of a turn before the loop circuit
	// breaker forces a wrap-up on the next iteration.
	duplicateLoopThreshold = 6

	// parentReadStagnationLimit is the default limit of consecutive read-only
	// tool iterations before the stagnation backstop forces a clean wrap-up
	// when no new progress is observed.
	parentReadStagnationLimit = 60

	// parentReadStagnationHardCeiling is the absolute hard ceiling of read-only
	// iterations allowed in an unlimited turn (MaxToolIterations == 0) even when
	// continually discovering distinct targets, preventing unbounded discovery spirals.
	parentReadStagnationHardCeiling = 180

	// duplicateReadInterveningDistinctResetThreshold is the number of distinct
	// intervening read/search targets that must be seen since a key was last queried
	// before that key's repeat counter resets, allowing legitimate re-reads much later
	// in a long turn after broad exploration while still trapping 2-file ping-pong loops.
	duplicateReadInterveningDistinctResetThreshold = 10

	// duplicateReadAdvisoryNote is appended on the 2nd identical read/search
	// call within the same non-mutating epoch.
	duplicateReadAdvisoryNote = "\n[note: identical tool call already executed earlier in this turn — avoid repeating the same query; read the needed file range directly or proceed]"

	// duplicateLoopPromptPrefix opens duplicateLoopBreakerPrompt; registered in
	// syntheticUserPrefixes so session title extraction ignores it.
	duplicateLoopPromptPrefix = "Repeated identical read/search tool loop detected"

	// readStagnationPromptPrefix opens readStagnationBreakerPrompt; registered
	// in syntheticUserPrefixes so session title extraction ignores it.
	readStagnationPromptPrefix = "Read-only exploration limit reached"
)

// duplicateReadSuppressedMessage returns the synthetic local result returned when
// a duplicate read/search tool call is soft-intercepted on calls 3 to 5.
func duplicateReadSuppressedMessage(toolName string) string {
	return fmt.Sprintf("[duplicate read/search suppressed: identical %s call with the same arguments already ran in this turn and no files changed since. Use the earlier result in context or read a specific new line range / proceed with your next edit or step.]", toolName)
}

// readLoopOutputStamp stores a fixed-size SHA-256 fingerprint of a tool result
// so duplicate detection never retains raw multi-megabyte search/read outputs
// across a 60-iteration epoch.
type readLoopOutputStamp struct {
	hash    [sha256.Size]byte
	isError bool
}

func makeReadLoopOutputStamp(text string) readLoopOutputStamp {
	return readLoopOutputStamp{
		hash:    sha256.Sum256([]byte(text)),
		isError: strings.HasPrefix(text, "ERROR:"),
	}
}

// isTrackedReadLoopTool reports whether a tool is a pure read/search tool
// tracked for duplicate-call loop detection within a non-mutating epoch.
func isTrackedReadLoopTool(name string) bool {
	switch name {
	case "search_files", "find_files", "list_dir", "read_file", "read_file_full",
		"git_status", "git_diff", "git_log", "git_show", "git_blame",
		"recall_episodes",
		"lsp_definition", "lsp_references", "lsp_hover", "lsp_symbols":
		return true
	}
	return false
}

// isPureReadStagnationTool reports whether a tool call belongs to a read-only
// exploration iteration (zero mutations, zero user choices, zero async/subagent
// dispatches). Control/suspension tools like wait_for_completion are excluded.
func isPureReadStagnationTool(name string) bool {
	if isTrackedReadLoopTool(name) {
		return true
	}
	switch name {
	case "list_skills", "load_skill", "skill_search", "skill_history", "check_skill_template",
		"memory_get", "memory_search", "memory_list",
		"staging_get", "staging_list", "staging_get_many",
		"read_raw", "read_with_reader", "math_eval":
		return true
	}
	return false
}

// isEpochResetTool reports whether executing tc with result advances workspace,
// execution, user-interaction, or delegated state and therefore starts a fresh
// read/search epoch (resetting readCallCounts and consecutiveReadOnlyIters).
//
// Declined calls never reset the epoch because user refusal leaves state
// unchanged. For shell, background, and MCP execution, any non-declined run
// resets the epoch even on non-zero exit because commands can mutate disk state
// before failing (e.g. "gofmt -w . && go test ./..."). For file-edit, writer,
// projection, subagent, and store-mutation tools, reset requires a non-error
// execution result.
func isEpochResetTool(name string, result toolResult) bool {
	if toolResultStatus(result) == "declined" || result.dedupRefusal {
		return false
	}
	switch name {
	case "run_shell", "run_background", "kill_process":
		if !result.ok && strings.HasPrefix(result.text, "ERROR:") {
			return false
		}
		return true
	case "wait_for_completion":
		return true
	case "edit_file", "write_file", "write_binary_file", "delete_file", "move_file",
		"write", "revise",
		"dispatch_subagent", "dispatch_subagents",
		"mashura__review", "mashura__debug", "mashura__decide", "mashura__check",
		"apply_skill_template", "capture_skill_template", "save_skill", "update_skill", "forget_skill",
		"memory_put", "memory_promote", "memory_reject", "memory_forget", "memory_promote_from_staging",
		"staging_put", "staging_delete",
		"collapse_context", "load_module", "open_url":
		return result.ok && !strings.HasPrefix(result.text, "ERROR:")
	}
	return strings.Contains(name, mcpNS)
}

// canonicalReadLoopKey builds the canonical `(toolName + "\x00" + canonicalJSONArgs)`
// map key for duplicate read/search detection. JSON object keys are sorted by
// encoding/json, number tokens are preserved verbatim via UseNumber, and string
// "path"/"file" fields (defaulting omitted/empty "." path on directory tools)
// are normalized via normPath so "./foo.go" and "foo.go" share one key.
func (a *App) canonicalReadLoopKey(name, argsJSON string) string {
	trimmed := strings.TrimSpace(argsJSON)
	var m map[string]any
	if trimmed != "" && trimmed != "{}" {
		dec := json.NewDecoder(strings.NewReader(trimmed))
		dec.UseNumber()
		if err := dec.Decode(&m); err != nil || m == nil {
			return name + "\x00" + trimmed
		}
	} else {
		m = map[string]any{}
	}
	delete(m, "prev")
	switch name {
	case "search_files", "find_files", "list_dir":
		if p, ok := m["path"].(string); !ok || strings.TrimSpace(p) == "" {
			m["path"] = a.normPath(".")
		}
	}
	for _, k := range []string{"path", "file"} {
		if p, ok := m[k].(string); ok && p != "" {
			m[k] = a.normPath(p)
		}
	}
	if len(m) == 0 {
		return name + "\x00{}"
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		return name + "\x00" + trimmed
	}
	return name + "\x00" + strings.TrimSuffix(buf.String(), "\n")
}

// formatReadLoopCallSummary formats a concise, readable summary of a repeated
// read/search call for the circuit-breaker wrap-up prompt.
func formatReadLoopCallSummary(name, argsJSON string) string {
	trimmed := strings.TrimSpace(argsJSON)
	if len(trimmed) > 160 {
		trimmed = truncateUTF8(trimmed, 160) + "…"
	}
	if trimmed == "" {
		return name + "()"
	}
	return fmt.Sprintf("%s(%s)", name, trimmed)
}

func duplicateLoopBreakerPrompt(callSummary string, count int) string {
	return fmt.Sprintf(
		"%s: %s was called %d times with identical arguments and unchanged state in this turn. "+
			"Stop repeating read/search queries. Summarize what you have found so far, state any remaining uncertainty plainly, or ask the user before continuing.",
		duplicateLoopPromptPrefix, callSummary, count,
	)
}

func readStagnationBreakerPrompt(limit int) string {
	return fmt.Sprintf(
		"%s (%d consecutive read-only tool iterations without edits, shell verification, or user report). "+
			"Stop searching now and summarize your findings, concrete file:line evidence gathered so far, and recommended next steps or ask the user before continuing.",
		readStagnationPromptPrefix, limit,
	)
}

func readStagnationWarningNote(done, remaining int) string {
	return fmt.Sprintf(
		"\n[warning: %d consecutive read-only iterations without edits or user report — %d read-only steps remaining before automatic wrap-up; proceed to edits or summarize findings]",
		done, remaining,
	)
}

func (a *App) effectiveReadStagnationLimit() int {
	if a.readStagnationLimitOverride < 0 {
		return 0
	}
	if a.readStagnationLimitOverride > 0 {
		return a.readStagnationLimitOverride
	}
	return parentReadStagnationLimit
}

func readStagnationWarnThreshold(limit int) int {
	if limit <= 1 {
		return 0
	}
	if limit > 20 {
		return limit - 15
	}
	w := limit * 3 / 4
	if w < 1 {
		w = 1
	}
	if w >= limit {
		w = limit - 1
	}
	return w
}
