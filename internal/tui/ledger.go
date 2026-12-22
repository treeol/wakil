package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/x/ansi"
)

var toolClassByName = map[string]string{
	// Explore tools
	"read_file":              "explore",
	"read_file_full":         "explore",
	"read_raw":               "explore",
	"read_with_reader":       "explore",
	"search_files":           "explore",
	"find_files":             "explore",
	"list_dir":               "explore",
	"git_status":             "explore",
	"git_diff":               "explore",
	"git_log":                "explore",
	"git_show":               "explore",
	"git_blame":              "explore",
	"open_url":               "explore",
	"google_search":          "explore",
	"google_maps":            "explore",
	"google_url_context":     "explore",
	"searxng_search":         "explore",
	"searxng_url_read":       "explore",
	"lsp_definition":         "explore",
	"lsp_references":         "explore",
	"lsp_hover":              "explore",
	"lsp_symbols":            "explore",
	"browser_navigate":       "explore",
	"browser_screenshot":     "explore",
	"browser_viewport":       "explore",
	"browser_click":          "explore",
	"browser_eval":           "explore",
	"browser_text":           "explore",
	"browser_html":           "explore",
	"browser_reduced_motion": "explore",

	// Edit tools
	"write_file":        "edit",
	"write_binary_file": "edit",
	"edit_file":         "edit",
	"delete_file":       "edit",
	"move_file":         "edit",
	"write":             "edit",
	"revise":            "edit",

	// Shell tools
	"run_shell":        "shell",
	"run_background":   "shell",
	"kill_process":     "shell",
	"read_process_log": "shell",
}

func classifyTool(name string) string {
	if cls, ok := toolClassByName[name]; ok {
		return cls
	}
	return "other"
}

func formatDuration(ms int64) string {
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	return fmt.Sprintf("%.1fs", float64(ms)/1000)
}

func plural(n int, singular, plural string) string {
	if n == 1 {
		return singular
	}
	return plural
}

func sanitizeErrorSnippet(raw string) []string {
	stripped := ansi.Strip(raw)
	normalized := strings.ReplaceAll(stripped, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	rawLines := strings.Split(normalized, "\n")
	var cleaned []string
	for _, l := range rawLines {
		t := strings.TrimRight(l, " \t")
		if t != "" {
			cleaned = append(cleaned, t)
		}
	}
	if len(cleaned) == 0 {
		return []string{"(no detail)"}
	}
	if len(cleaned) > 6 {
		cleaned = cleaned[len(cleaned)-6:]
	}
	return cleaned
}

func toolEntryLabel(e completedToolLine) string {
	if e.target != "" {
		return e.target
	}
	if e.line != "" {
		return strings.TrimPrefix(e.line, "· ")
	}
	return e.name
}

// isExploratoryMiss reports whether a failed tool call represents an exploratory
// "file/directory not found" miss (e.g. speculative read_file or list_dir probe)
// rather than an operational failure (permission denied, syntax error, etc.).
func isExploratoryMiss(e completedToolLine) bool {
	switch e.name {
	case "read_file", "read_file_full", "list_dir":
		s := strings.ToLower(e.errSnippet)
		if strings.HasPrefix(s, "error: file not found:") ||
			strings.HasPrefix(s, "file not found:") ||
			strings.HasPrefix(s, "error: no such file or directory") ||
			strings.HasPrefix(s, "no such file or directory") {
			return true
		}
	}
	return false
}

func isNonFatalOtherMiss(e completedToolLine) bool {
	if e.name == "memory_forget" {
		s := strings.ToLower(e.errSnippet)
		if strings.Contains(s, "not found") {
			return true
		}
	}
	return false
}

func renderLedger(ledger *turnLedger, w int) string {
	if ledger == nil || len(ledger.entries) == 0 {
		return ""
	}

	var exploreOk, exploreMiss, exploreFail []completedToolLine
	var editEntries []completedToolLine
	var shellEntries []completedToolLine
	var otherOk, otherFail []completedToolLine

	for _, e := range ledger.entries {
		switch e.class {
		case "explore":
			if e.ok {
				exploreOk = append(exploreOk, e)
			} else if isExploratoryMiss(e) {
				exploreMiss = append(exploreMiss, e)
			} else {
				exploreFail = append(exploreFail, e)
			}
		case "edit":
			editEntries = append(editEntries, e)
		case "shell":
			shellEntries = append(shellEntries, e)
		default: // "other"
			if e.name == "wait_for_completion" || e.name == "check_pending" {
				if !e.ok {
					otherFail = append(otherFail, e)
				}
				// Successful wait_for_completion / check_pending is zero-op noise; drop completely
				continue
			}
			if isNonFatalOtherMiss(e) {
				// Speculative memory_forget not found is non-fatal noise; drop completely
				continue
			}
			if e.ok {
				otherOk = append(otherOk, e)
			} else {
				otherFail = append(otherFail, e)
			}
		}
	}

	var lines []string

	// 1. Explore group (successes and exploratory misses grouped, genuine failures shown with ✗ and snippet)
	if len(exploreOk) > 0 {
		fileSeen := make(map[string]bool)
		searchCount := 0
		var totalDur int64

		for _, e := range exploreOk {
			totalDur += e.durationMs
			switch e.name {
			case "search_files", "find_files", "searxng_search", "google_search":
				searchCount++
			default:
				target := toolEntryLabel(e)
				fileSeen[target] = true
			}
		}
		for _, e := range exploreMiss {
			totalDur += e.durationMs
		}

		var parts []string
		if len(fileSeen) > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", len(fileSeen), plural(len(fileSeen), "file", "files")))
		}
		if searchCount > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", searchCount, plural(searchCount, "search", "searches")))
		}
		if len(parts) == 0 {
			parts = append(parts, fmt.Sprintf("%d %s", len(exploreOk), plural(len(exploreOk), "call", "calls")))
		}

		line := "· explored " + strings.Join(parts, ", ")
		if len(exploreMiss) > 0 {
			durStr := ""
			if totalDur > 0 {
				durStr = ", " + formatDuration(totalDur)
			}
			line += fmt.Sprintf(" (%d not found%s)", len(exploreMiss), durStr)
		} else if totalDur > 0 {
			line += fmt.Sprintf(" (%s)", formatDuration(totalDur))
		}
		lines = append(lines, dim2(line))
	} else if len(exploreMiss) > 0 {
		var totalDur int64
		for _, e := range exploreMiss {
			totalDur += e.durationMs
		}
		durStr := ""
		if totalDur > 0 {
			durStr = ", " + formatDuration(totalDur)
		}
		line := fmt.Sprintf("· probed %d %s (none found%s)", len(exploreMiss), plural(len(exploreMiss), "path", "paths"), durStr)
		lines = append(lines, dim2(line))
	}

	for _, e := range exploreFail {
		label := toolEntryLabel(e)
		durStr := ""
		if e.durationMs > 0 {
			durStr = fmt.Sprintf(" (%s)", formatDuration(e.durationMs))
		}
		lines = append(lines, dim2(fmt.Sprintf("✗ %s%s", label, durStr)))
		for _, el := range sanitizeErrorSnippet(e.errSnippet) {
			lines = append(lines, dim2("  "+el))
		}
	}

	// 2. Edit group (target-correlated recoveries quieted, unresolved failures visible)
	type editState struct {
		lastOk    bool
		hadFail   bool
		failCount int
		lastFail  completedToolLine
	}
	targetEditState := make(map[string]*editState)
	var editTargetOrder []string
	var editOk []completedToolLine

	for _, e := range editEntries {
		target := toolEntryLabel(e)
		st, exists := targetEditState[target]
		if !exists {
			st = &editState{}
			targetEditState[target] = st
			editTargetOrder = append(editTargetOrder, target)
		}
		if e.ok {
			st.lastOk = true
			editOk = append(editOk, e)
		} else {
			st.lastOk = false
			st.hadFail = true
			st.failCount++
			st.lastFail = e
		}
	}

	editRecovered := 0
	var unresolvedEditFails []completedToolLine
	for _, target := range editTargetOrder {
		st := targetEditState[target]
		if st.hadFail && st.lastOk {
			editRecovered += st.failCount
		} else if !st.lastOk {
			unresolvedEditFails = append(unresolvedEditFails, st.lastFail)
		}
	}

	if len(editOk) > 0 {
		type fileDelta struct {
			path    string
			added   int
			removed int
		}
		var orderedFiles []string
		fileDeltas := make(map[string]*fileDelta)

		for _, e := range editOk {
			target := toolEntryLabel(e)
			fd, exists := fileDeltas[target]
			if !exists {
				orderedFiles = append(orderedFiles, target)
				fd = &fileDelta{path: target}
				fileDeltas[target] = fd
			}
			fd.added += e.addedLines
			fd.removed += e.removedLines
		}

		var fileStrs []string
		for i, path := range orderedFiles {
			if i >= 3 {
				more := len(orderedFiles) - 3
				fileStrs = append(fileStrs, fmt.Sprintf("+%d more", more))
				break
			}
			fd := fileDeltas[path]
			var deltaStr string
			if fd.added > 0 && fd.removed > 0 {
				deltaStr = fmt.Sprintf(" (+%d -%d)", fd.added, fd.removed)
			} else if fd.added > 0 {
				deltaStr = fmt.Sprintf(" (+%d)", fd.added)
			} else if fd.removed > 0 {
				deltaStr = fmt.Sprintf(" (-%d)", fd.removed)
			}
			fileStrs = append(fileStrs, fd.path+deltaStr)
		}

		line := "✎ " + strings.Join(fileStrs, ", ")
		if editRecovered > 0 && len(unresolvedEditFails) == 0 {
			line += fmt.Sprintf(" (%d %s recovered)", editRecovered, plural(editRecovered, "retry", "retries"))
		}
		lines = append(lines, dim2(line))
	}
	for _, e := range unresolvedEditFails {
		label := toolEntryLabel(e)
		durStr := ""
		if e.durationMs > 0 {
			durStr = fmt.Sprintf(" (%s)", formatDuration(e.durationMs))
		}
		lines = append(lines, dim2(fmt.Sprintf("✗ %s%s", label, durStr)))
		for _, el := range sanitizeErrorSnippet(e.errSnippet) {
			lines = append(lines, dim2("  "+el))
		}
	}

	// 3. Shell group (target-correlated recoveries quieted, unresolved failures visible)
	if len(shellEntries) > 0 {
		type shellState struct {
			lastOk    bool
			hadFail   bool
			failCount int
			lastFail  completedToolLine
		}
		targetShellState := make(map[string]*shellState)
		var shellTargetOrder []string
		var shellOk []completedToolLine
		var totalDur int64

		for _, e := range shellEntries {
			totalDur += e.durationMs
			target := toolEntryLabel(e)
			st, exists := targetShellState[target]
			if !exists {
				st = &shellState{}
				targetShellState[target] = st
				shellTargetOrder = append(shellTargetOrder, target)
			}
			if e.ok {
				st.lastOk = true
				shellOk = append(shellOk, e)
			} else {
				st.lastOk = false
				st.hadFail = true
				st.failCount++
				st.lastFail = e
			}
		}

		shellRecovered := 0
		var unresolvedShellFails []completedToolLine
		for _, target := range shellTargetOrder {
			st := targetShellState[target]
			if st.hadFail && st.lastOk {
				shellRecovered += st.failCount
			} else if !st.lastOk {
				unresolvedShellFails = append(unresolvedShellFails, st.lastFail)
			}
		}

		durStr := ""
		if totalDur > 0 {
			durStr = formatDuration(totalDur)
		}

		if len(shellOk) > 0 {
			if len(shellOk) == 1 {
				target := toolEntryLabel(shellOk[0])
				var noteParts []string
				if shellRecovered > 0 {
					noteParts = append(noteParts, fmt.Sprintf("%d %s recovered", shellRecovered, plural(shellRecovered, "retry", "retries")))
				}
				cmdDur := shellOk[0].durationMs
				if shellRecovered > 0 && totalDur > 0 {
					cmdDur = totalDur
				}
				if cmdDur > 0 {
					noteParts = append(noteParts, formatDuration(cmdDur))
				}
				note := ""
				if len(noteParts) > 0 {
					note = " (" + strings.Join(noteParts, ", ") + ")"
				}
				lines = append(lines, dim2(fmt.Sprintf("✓ %s%s", target, note)))
			} else {
				lastTarget := toolEntryLabel(shellOk[len(shellOk)-1])
				var items []string
				if shellRecovered > 0 {
					items = append(items, fmt.Sprintf("%d %s recovered", shellRecovered, plural(shellRecovered, "retry", "retries")))
				}
				items = append(items, "last: "+lastTarget)
				if durStr != "" {
					items = append(items, durStr)
				}
				lines = append(lines, dim2(fmt.Sprintf("✓ ran %d shell commands (%s)", len(shellOk), strings.Join(items, ", "))))
			}
		}
		for _, e := range unresolvedShellFails {
			label := toolEntryLabel(e)
			dStr := ""
			if e.durationMs > 0 {
				dStr = fmt.Sprintf(" (%s)", formatDuration(e.durationMs))
			}
			lines = append(lines, dim2(fmt.Sprintf("✗ %s%s", label, dStr)))
			for _, el := range sanitizeErrorSnippet(e.errSnippet) {
				lines = append(lines, dim2("  "+el))
			}
		}
	}

	// 4. Other / internal orchestration group (mashura, memory, modules, etc.)
	if len(otherOk) > 0 {
		var totalDur int64
		var mashuraCalls []string
		memoryCalls := 0
		stagingCalls := 0
		moduleCalls := 0
		otherCalls := 0

		for _, e := range otherOk {
			totalDur += e.durationMs
			if strings.HasPrefix(e.name, "mashura__") {
				mashuraCalls = append(mashuraCalls, e.name)
			} else if strings.HasPrefix(e.name, "memory_") {
				memoryCalls++
			} else if strings.HasPrefix(e.name, "staging_") {
				stagingCalls++
			} else if e.name == "load_module" {
				moduleCalls++
			} else {
				otherCalls++
			}
		}

		var parts []string
		if len(mashuraCalls) == 1 {
			parts = append(parts, mashuraCalls[0])
		} else if len(mashuraCalls) > 1 {
			parts = append(parts, fmt.Sprintf("%d mashura ops", len(mashuraCalls)))
		}
		if memoryCalls > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", memoryCalls, plural(memoryCalls, "memory op", "memory ops")))
		}
		if stagingCalls > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", stagingCalls, plural(stagingCalls, "staging op", "staging ops")))
		}
		if moduleCalls > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", moduleCalls, plural(moduleCalls, "module", "modules")))
		}
		if otherCalls > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", otherCalls, plural(otherCalls, "tool op", "tool ops")))
		}

		if len(parts) > 0 {
			line := "· ran " + strings.Join(parts, ", ")
			if totalDur > 0 {
				line += fmt.Sprintf(" (%s)", formatDuration(totalDur))
			}
			lines = append(lines, dim2(line))
		}
	}
	for _, e := range otherFail {
		label := toolEntryLabel(e)
		durStr := ""
		if e.durationMs > 0 {
			durStr = fmt.Sprintf(" (%s)", formatDuration(e.durationMs))
		}
		lines = append(lines, dim2(fmt.Sprintf("✗ %s%s", label, durStr)))
		for _, el := range sanitizeErrorSnippet(e.errSnippet) {
			lines = append(lines, dim2("  "+el))
		}
	}

	result := strings.Join(lines, "\n")
	return wrapAnsi(result, w)
}

func renderLiveLedgerTail(trail []completedToolLine, w int) string {
	if len(trail) == 0 {
		return ""
	}

	var exploreEntries []completedToolLine
	var editEntries []completedToolLine
	var shellEntries []completedToolLine

	for _, e := range trail {
		switch e.class {
		case "explore":
			exploreEntries = append(exploreEntries, e)
		case "edit":
			editEntries = append(editEntries, e)
		default:
			shellEntries = append(shellEntries, e)
		}
	}

	var lines []string

	// 1. Live explore line (at most 1 line)
	if len(exploreEntries) > 0 {
		fileSeen := make(map[string]bool)
		searchCount := 0
		failed := 0
		var totalDur int64
		for _, e := range exploreEntries {
			totalDur += e.durationMs
			if !e.ok {
				failed++
			}
			switch e.name {
			case "search_files", "find_files", "searxng_search", "google_search":
				searchCount++
			default:
				fileSeen[toolEntryLabel(e)] = true
			}
		}
		var parts []string
		if len(fileSeen) > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", len(fileSeen), plural(len(fileSeen), "file", "files")))
		}
		if searchCount > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", searchCount, plural(searchCount, "search", "searches")))
		}
		if len(parts) == 0 {
			parts = append(parts, fmt.Sprintf("%d %s", len(exploreEntries), plural(len(exploreEntries), "call", "calls")))
		}
		line := "· explored " + strings.Join(parts, ", ")
		if totalDur > 0 {
			line += fmt.Sprintf(" (%s)", formatDuration(totalDur))
		}
		if failed > 0 {
			line += fmt.Sprintf(" — %d failed", failed)
		}
		lines = append(lines, dim2(line))
	}

	// 2. Live edit line (at most 1 line)
	if len(editEntries) > 0 {
		type fileDelta struct {
			path    string
			added   int
			removed int
		}
		var orderedFiles []string
		fileDeltas := make(map[string]*fileDelta)
		failed := 0
		for _, e := range editEntries {
			if !e.ok {
				failed++
			}
			target := toolEntryLabel(e)
			fd, exists := fileDeltas[target]
			if !exists {
				orderedFiles = append(orderedFiles, target)
				fd = &fileDelta{path: target}
				fileDeltas[target] = fd
			}
			fd.added += e.addedLines
			fd.removed += e.removedLines
		}
		var fileStrs []string
		for i, path := range orderedFiles {
			if i >= 3 {
				more := len(orderedFiles) - 3
				fileStrs = append(fileStrs, fmt.Sprintf("+%d more", more))
				break
			}
			fd := fileDeltas[path]
			var deltaStr string
			if fd.added > 0 && fd.removed > 0 {
				deltaStr = fmt.Sprintf(" (+%d -%d)", fd.added, fd.removed)
			} else if fd.added > 0 {
				deltaStr = fmt.Sprintf(" (+%d)", fd.added)
			} else if fd.removed > 0 {
				deltaStr = fmt.Sprintf(" (-%d)", fd.removed)
			}
			fileStrs = append(fileStrs, fd.path+deltaStr)
		}
		line := "✎ " + strings.Join(fileStrs, ", ")
		if failed > 0 {
			line += fmt.Sprintf(" — %d failed", failed)
		}
		lines = append(lines, dim2(line))
	}

	// 3. Live shell line (at most 1 line)
	if len(shellEntries) > 0 {
		failed := 0
		var totalDur int64
		for _, e := range shellEntries {
			totalDur += e.durationMs
			if !e.ok {
				failed++
			}
		}
		durStr := ""
		if totalDur > 0 {
			durStr = fmt.Sprintf(" (%s)", formatDuration(totalDur))
		}
		var line string
		if failed == 0 {
			if len(shellEntries) == 1 {
				line = fmt.Sprintf("✓ %s%s", toolEntryLabel(shellEntries[0]), durStr)
			} else {
				line = fmt.Sprintf("✓ %d checks%s", len(shellEntries), durStr)
			}
		} else if failed == len(shellEntries) {
			if len(shellEntries) == 1 {
				line = fmt.Sprintf("✗ %s%s", toolEntryLabel(shellEntries[0]), durStr)
			} else {
				line = fmt.Sprintf("✗ %d checks failed%s", failed, durStr)
			}
		} else {
			line = fmt.Sprintf("✓ %d ok, ✗ %d failed%s", len(shellEntries)-failed, failed, durStr)
		}
		lines = append(lines, dim2(line))
	}

	result := strings.Join(lines, "\n")
	return wrapAnsi(result, w)
}
