package tui

import (
	"fmt"
	"strings"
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

func renderLedger(ledger *turnLedger, w int) string {
	if ledger == nil || len(ledger.entries) == 0 {
		return ""
	}

	var exploreEntries []completedToolLine
	var editEntries []completedToolLine
	var shellEntries []completedToolLine

	for _, e := range ledger.entries {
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

	// 1. Explore group
	if len(exploreEntries) > 0 {
		fileSeen := make(map[string]bool)
		searchCount := 0
		var totalDur int64

		for _, e := range exploreEntries {
			totalDur += e.durationMs
			switch e.name {
			case "search_files", "find_files", "searxng_search", "google_search":
				searchCount++
			default:
				target := e.target
				if target == "" {
					target = e.name
				}
				fileSeen[target] = true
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
		lines = append(lines, dim2(line))
	}

	// 2. Edit group
	if len(editEntries) > 0 {
		type fileDelta struct {
			path    string
			added   int
			removed int
		}
		var orderedFiles []string
		fileDeltas := make(map[string]*fileDelta)

		for _, e := range editEntries {
			target := e.target
			if target == "" {
				target = e.name
			}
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

		lines = append(lines, dim2("✎ "+strings.Join(fileStrs, ", ")))
	}

	// 3. Shell / check / other group
	for _, e := range shellEntries {
		icon := "✓"
		if !e.ok {
			icon = "✗"
		}
		target := e.target
		if target == "" {
			target = e.name
		}
		durStr := ""
		if e.durationMs > 0 {
			durStr = fmt.Sprintf(" (%s)", formatDuration(e.durationMs))
		}
		head := fmt.Sprintf("%s %s%s", icon, target, durStr)
		lines = append(lines, dim2(head))

		if !e.ok && e.errSnippet != "" {
			errLines := strings.Split(e.errSnippet, "\n")
			for _, el := range errLines {
				if strings.TrimSpace(el) != "" {
					lines = append(lines, dim2("  "+el))
				}
			}
		}
	}

	result := strings.Join(lines, "\n")
	return wrapAnsi(result, w)
}

func renderLiveLedgerTail(trail []completedToolLine, w int) string {
	if len(trail) == 0 {
		return ""
	}
	// For mid-turn streaming live tail: render the same compact lines without error snippets
	ledger := &turnLedger{entries: make([]completedToolLine, len(trail))}
	for i, e := range trail {
		ledger.entries[i] = e
		ledger.entries[i].errSnippet = ""
	}
	return renderLedger(ledger, w)
}
