package tools

import (
	"fmt"
	"strings"

	"github.com/treeol/wakil/internal/proxy"
)

// DefaultTools returns the built-in tool set with descriptions that include
// the current working directory so the model prefers relative paths.
func DefaultTools(cwd string) []proxy.Tool {
	cwdNote := fmt.Sprintf("Working directory: %s — prefer relative paths (e.g. 'report.txt') unless an absolute path is explicitly needed.", cwd)
	tools := []proxy.Tool{
		{Type: "function", Function: proxy.ToolFunction{
			Name: "dispatch_subagent",
			Description: "Dispatch a subagent for a bounded, single-objective task. " +
				"capability \"discovery\" (default) is read-only: navigate and read code, return a structured " +
				"JSON summary (findings with file:line locations, checked/skipped files, uncertainty). " +
				"capability \"edit\" adds write_file, write_binary_file, edit_file, delete_file, and move_file for delegated " +
				"bounded implementation; requires session write consent (/auto or --auto). " +
				"capability \"tools\" adds MCP tools (from configured allowlist), LSP tools, and web search " +
				"for research and external tool access; requires /auto or --auto. " +
				"Multiple independent dispatch_subagent calls emitted in the same turn run in parallel (bounded); " +
				"for several related tasks prefer dispatch_subagents (plural) which runs them concurrently by design. " +
				"model optionally overrides the subagent's LLM for this dispatch only (per-call wins over " +
				"/submodel and the resolved endpoint's model); omit to use the session-global routing.",
			Parameters: SchemaObj(map[string]interface{}{
				"task":       StrProp("Specific discovery objective, e.g. 'find where ToolResultCap is configured across the repo'."),
				"capability": EnumProp("Capability tier: \"discovery\" (default, read-only), \"edit\" (adds file mutation tools; requires /auto or --auto), or \"tools\" (adds MCP/LSP/web search; requires /auto or --auto).", CapabilityDiscovery, CapabilityEdit, CapabilityTools),
				"model":      StrProp("Optional per-dispatch model override. Accepts short names (e.g. \"fable\" matches \"anthropic/claude-fable-5\" via substring). Overrides /submodel and the endpoint's model for this one dispatch. Omit or empty = use session-global routing."),
				"class":      EnumProp("Task class for budget sizing: \"read\" (code reading), \"search\" (pattern/location search), \"edit\" (file mutation), \"verify\" (build/test/lint). Determines the subagent's token budget. Required.", SubagentClassRead, SubagentClassSearch, SubagentClassEdit, SubagentClassVerify),
				"files":      ArrProp("Explicit file list for the dispatch. The harness records which listed files were actually read and rejects off-task dispatches (zero listed files read)."),
			}, "task", "class"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name: "dispatch_subagents",
			Description: "Dispatch several subagents CONCURRENTLY, one per task (bounded by config). " +
				"Each task is a bounded, single-objective job, independent of the others. Returns a JSON " +
				"array of structured summaries in task order. Use for 2+ independent objectives — faster " +
				"than sequential dispatch_subagent calls. All tasks share the same capability tier. " +
				"model optionally overrides the subagent LLM for all tasks in this batch (per-call wins over " +
				"/submodel and the resolved endpoint's model); omit to use the session-global routing.",
			Parameters: SchemaObj(map[string]interface{}{
				"tasks": map[string]interface{}{
					"type":        "array",
					"items":       StrProp("One discovery objective."),
					"description": "Independent objectives (1–8), each handled by its own subagent.",
				},
				"capability": EnumProp("Capability tier for all tasks: \"discovery\" (default, read-only), \"edit\" (adds file mutation tools; requires /auto or --auto), or \"tools\" (adds MCP/LSP/web search; requires /auto or --auto).", CapabilityDiscovery, CapabilityEdit, CapabilityTools),
				"model":      StrProp("Optional per-batch model override. Accepts short names (e.g. \"fable\" matches \"anthropic/claude-fable-5\" via substring). Overrides /submodel and the endpoint's model for all tasks in this batch. Omit or empty = use session-global routing."),
				"class":      EnumProp("Task class for budget sizing: \"read\" (code reading), \"search\" (pattern/location search), \"edit\" (file mutation), \"verify\" (build/test/lint). Determines the subagent's token budget. Required.", SubagentClassRead, SubagentClassSearch, SubagentClassEdit, SubagentClassVerify),
				"files":      ArrProp("Explicit file list shared by all tasks in this batch. The harness records which listed files were actually read and rejects off-task dispatches (zero listed files read)."),
			}, "tasks", "class"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name: "run_shell",
			Description: "Run a shell command in the working directory and return combined stdout/stderr. Requires user confirmation. " +
				"Long-running commands (exceeding shell_timeout_sec, default 10s) are automatically backgrounded — " +
				"the tool returns 'still running as bgN' and you get a notification injected into context when the command " +
				"finishes; you can also poll read_process_log(bgN) for output at any time. " +
				"Runs under bash when the sandbox has bash, otherwise sh. " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"command": StrProp("The shell command to run"),
			}, "command"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name: "read_file",
			Description: "Read a file and return its contents with line numbers. Reads the whole file by default; " +
				"pass offset/limit to read only a line range (cheaper for large files). " +
				"Files that look generated or noisy (minified, very long lines, .git/, node_modules/, vendor/) " +
				"return a warn-prefixed preview instead of full content — pass limit to override. " +
				"In a sandboxed backend (docker, hisn), absolute paths under the sandbox's own /tmp are also readable (read-only; writes stay confined to the workspace). " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"path":   StrProp("Path to the file to read (relative paths resolve from the working directory)"),
				"offset": IntProp("Optional 1-based line number to start reading from."),
				"limit":  IntProp("Optional maximum number of lines to read from offset."),
			}, "path"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name: "read_file_full",
			Description: "Read an entire file in one call and return its complete contents with line numbers. " +
				"Use read_file_full when you need the complete contents of a normal source file (up to ~256 KB); " +
				"use read_file for large files or targeted ranges (offset/limit). " +
				"Prefer read_file_full over repeated read_file calls with different offsets on the same file. " +
				"In a sandboxed backend (docker, hisn), absolute paths under the sandbox's own /tmp are also readable (read-only). " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"path": StrProp("Path to the file to read (relative paths resolve from the working directory)"),
			}, "path"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name: "search_files",
			Description: "Search file contents for a pattern and return matching lines with file:line context. " +
				"Equivalent to grep -rn. " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"pattern":          StrProp("Search pattern (literal string or basic regex)."),
				"path":             StrProp("File or directory to search (defaults to the working directory)."),
				"file_pattern":     StrProp("Optional glob to restrict which files are searched, e.g. '*.go'."),
				"case_insensitive": BoolProp("Case-insensitive search (default false)."),
			}, "pattern"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name: "find_files",
			Description: "Find files by name recursively under a path. Equivalent to find -type f -name. " +
				"Use to locate files when you don't know where they live. " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"pattern": StrProp("Filename glob, e.g. '*.go' or 'config.*'."),
				"path":    StrProp("Directory to search under (defaults to the working directory)."),
			}, "pattern"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name: "list_dir",
			Description: "List the entries of a directory (names, with a trailing / on subdirectories). Use this to discover what exists before reading files. " +
				"Pass include_stats=true to also show file sizes and directory file counts + aggregate sizes (capped at 200 entries, .git/ and node_modules/ excluded from aggregation). " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"path":          StrProp("Directory to list (defaults to the working directory)"),
				"include_stats": BoolProp("When true, include file sizes and directory aggregate stats (file count + total size). Capped at 200 entries."),
			}),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name: "edit_file",
			Description: "Replace an exact substring in a file. old_string must match the file's raw text " +
				"verbatim (including whitespace, and WITHOUT the line-number gutter that read_file shows) and " +
				"must be unique unless replace_all is set. Prefer this over write_file for changes to existing " +
				"files. Requires user confirmation. " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"path":        StrProp("Path to the file to edit (relative paths resolve from the working directory)"),
				"old_string":  StrProp("Exact text to replace, copied verbatim from the file (no line-number prefix)."),
				"new_string":  StrProp("Replacement text."),
				"replace_all": BoolProp("Replace every occurrence instead of requiring a unique match (default false)."),
			}, "path", "old_string", "new_string"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name:        "open_url",
			Description: "Open a URL (or local file path) in the user's default browser/application on their HOST machine. Use this instead of running xdg-open/open via run_shell — shell commands may run inside a headless sandbox that cannot reach the host's desktop, whereas this always runs on the host.",
			Parameters: SchemaObj(map[string]interface{}{
				"url": StrProp("The URL (e.g. http://localhost:23000) or file path to open"),
			}, "url"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name:        "write_file",
			Description: "Write content to a file, overwriting it if it exists. Requires user confirmation. " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"path":    StrProp("Path to the file to write (relative paths resolve from the working directory)"),
				"content": StrProp("The full content to write to the file"),
			}, "path", "content"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name: "write_binary_file",
			Description: "Decode a base64-encoded string to raw bytes and write them to a file. " +
				"Use this for binary data (images, PDFs, .xlsx, executables) that cannot be written via write_file. " +
				"The base64 string is the standard padded encoding (whitespace/newlines are stripped automatically). " +
				"To make a file executable, follow with run_shell 'chmod +x <path>'. " +
				"Requires user confirmation. " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"path":           StrProp("Path to the file to write (relative paths resolve from the working directory)"),
				"content_base64": StrProp("Base64-encoded content to decode and write as raw bytes."),
			}, "path", "content_base64"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name: "delete_file",
			Description: "Delete a file or empty directory. " +
				"Does NOT delete non-empty directories — use run_shell rm -r explicitly for that. " +
				"Path must be inside the workspace; traversal and symlink escapes outside the workspace are rejected. " +
				"Requires user confirmation. " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"path": StrProp("Path to the file or empty directory to delete."),
			}, "path"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name: "move_file",
			Description: "Rename or move a file or directory within the workspace. " +
				"Both src and dst must be inside the workspace. " +
				"Fails if dst already exists — delete it first if you intend to overwrite. " +
				"Does not create parent directories of dst — use run_shell mkdir first if needed. " +
				"Requires user confirmation. " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"src": StrProp("Source path (file or directory to move)."),
				"dst": StrProp("Destination path. Must not already exist."),
			}, "src", "dst"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name: "run_background",
			Description: "Start a command in the background, detached from the current shell. " +
				"Returns an id and log path; use read_process_log to check output and kill_process to stop it. " +
				"Maximum 5 concurrent background processes. " +
				"Runs under bash when the sandbox has bash, otherwise sh. " +
				"Requires user confirmation.",
			Parameters: SchemaObj(map[string]interface{}{
				"command":        StrProp("Shell command to run in the background."),
				"label":          StrProp("Short human-readable label, e.g. 'dev-server'. Shown in status messages."),
				"notify_on_exit": BoolProp("When true, the turn suspends and resumes automatically when the job completes — no polling needed. Use for finite jobs (builds, tests, scripts). Leave false for long-running servers/daemons that never exit (default false)."),
			}, "command", "label"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name: "kill_process",
			Description: "Stop a background process started with run_background. " +
				"Sends SIGTERM to the entire process group, then SIGKILL after 5 seconds if still alive. " +
				"Requires user confirmation.",
			Parameters: SchemaObj(map[string]interface{}{
				"id": StrProp("Process id returned by run_background, e.g. 'bg1'."),
			}, "id"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name: "read_process_log",
			Description: "Read the tail of a background process's log (last 8 KB, hard cap). " +
				"Also reports whether the process is still running. " +
				"Does not require user confirmation.",
			Parameters: SchemaObj(map[string]interface{}{
				"id": StrProp("Process id returned by run_background, e.g. 'bg1'."),
			}, "id"),
		}},
	}
	// math_eval: pure Go arithmetic evaluator, all tiers, not gated.
	tools = append(tools, mathEvalToolDef())
	// Staging, memory, and skill tools are appended to every tier.
	// Staging is ungated by design; memory and skill tier-gating is at dispatch time.
	tools = append(append(append(tools, StagingTools()...), MemoryTools()...), SkillTools()...)
	// Structured read-only git tools: parent + discovery tiers.
	tools = append(tools, GitTools()...)
	return tools
}

// mathEvalToolDef returns the math_eval tool definition. Shared across all tiers.
func mathEvalToolDef() proxy.Tool {
	return proxy.Tool{Type: "function", Function: proxy.ToolFunction{
		Name: "math_eval",
		Description: "Evaluate a mathematical expression and return the result. " +
			"Supports + - * / % ^, parentheses, and functions: sqrt, pow, abs, floor, ceil, min, max. " +
			"Constants: pi, e. No variables or assignment. Max 256 characters, max 10 nesting levels. " +
			"Runs in-process — no shell, no side effects.",
		Parameters: SchemaObj(map[string]interface{}{
			"expression": StrProp("Mathematical expression to evaluate (e.g. '2 + 3 * 4', 'sqrt(144)', 'pow(2, 10)')."),
		}, "expression"),
	}}
}

// DiscoveryTools is the read-only tool set for the subagent.
//
// run_shell is deliberately absent: isReadOnlyShell is defence-in-depth for
// the parent's UX (a human is still in the loop there), but the subagent has
// no confirm gate, which would make isReadOnlyShell the sole security wall —
// and the audit found that enumerate-the-bad never converges. Removing the
// capability is safer than trying to classify it correctly under all inputs.
//
// grep-style search is provided via the constrained search_files tool whose
// handler builds the shell command from structured JSON arguments rather than
// accepting a raw shell string from the model.
func DiscoveryTools(cwd string) []proxy.Tool {
	cwdNote := fmt.Sprintf("Working directory: %s — prefer relative paths.", cwd)
	tools := []proxy.Tool{
		{Type: "function", Function: proxy.ToolFunction{
			Name: "read_file",
			Description: "Read a file and return its contents with line numbers. Reads the whole file by default; " +
				"pass offset/limit to read only a line range. " +
				"Files that look generated or noisy (minified, very long lines, .git/, node_modules/, vendor/) " +
				"return a warn-prefixed preview instead of full content — pass limit to override. " +
				"In a sandboxed backend (docker, hisn), absolute paths under the sandbox's own /tmp are also readable (read-only; writes stay confined to the workspace). " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"path":   StrProp("Path to the file to read."),
				"offset": IntProp("Optional 1-based line number to start reading from."),
				"limit":  IntProp("Optional maximum number of lines to read from offset."),
			}, "path"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name: "read_file_full",
			Description: "Read an entire file in one call and return its complete contents with line numbers. " +
				"Use read_file_full when you need the complete contents of a normal source file (up to ~256 KB); " +
				"use read_file for large files or targeted ranges (offset/limit). " +
				"Prefer read_file_full over repeated read_file calls with different offsets on the same file. " +
				"In a sandboxed backend (docker, hisn), absolute paths under the sandbox's own /tmp are also readable (read-only). " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"path": StrProp("Path to the file to read."),
			}, "path"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name: "search_files",
			Description: "Search for a pattern in files and return matching lines with file:line context. " +
				"Equivalent to grep -rn. " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"pattern":          StrProp("Search pattern (literal string or basic regex)."),
				"path":             StrProp("File or directory to search (defaults to the working directory)."),
				"file_pattern":     StrProp("Optional glob to restrict which files are searched, e.g. '*.go'."),
				"case_insensitive": BoolProp("Case-insensitive search (default false)."),
			}, "pattern"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name: "find_files",
			Description: "Find files by name recursively under a path. Equivalent to find -type f -name. " +
				"Use to locate files when you don't know where they live. " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"pattern": StrProp("Filename glob, e.g. '*.go' or 'config.*'."),
				"path":    StrProp("Directory to search under (defaults to the working directory)."),
			}, "pattern"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name: "list_dir",
			Description: "List the entries of a directory (names, with a trailing / on subdirectories). " +
				"Use this to discover what files exist before reading them. " +
				"Pass include_stats=true to also show file sizes and directory file counts + aggregate sizes (capped at 200 entries, .git/ and node_modules/ excluded from aggregation). " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"path":          StrProp("Directory to list (defaults to the working directory)."),
				"include_stats": BoolProp("When true, include file sizes and directory aggregate stats (file count + total size). Capped at 200 entries."),
			}),
		}},
	}
	// math_eval: pure Go arithmetic evaluator, all tiers, not gated.
	tools = append(tools, mathEvalToolDef())
	// Staging, memory, and skill tools are appended to every tier.
	tools = append(append(append(tools, StagingTools()...), MemoryTools()...), SkillTools()...)
	// Structured read-only git tools: discovery subagents get
	// structured git access without a raw run_shell escape hatch.
	tools = append(tools, GitTools()...)
	return tools
}

// SubagentClass* are task-class values for budget sizing on dispatch_subagent(s).
// The class determines the subagent's token budget as a percentage of its context
// window (see subagents.budget.* config keys). Required on every dispatch.
const (
	SubagentClassRead   = "read"
	SubagentClassSearch = "search"
	SubagentClassEdit   = "edit"
	SubagentClassVerify = "verify"
)

// validSubagentClasses is the exhaustive set of accepted class values.
var validSubagentClasses = map[string]bool{
	SubagentClassRead:   true,
	SubagentClassSearch: true,
	SubagentClassEdit:   true,
	SubagentClassVerify: true,
}

// ValidSubagentClass reports whether class is a recognized subagent task class.
func ValidSubagentClass(class string) bool {
	return validSubagentClasses[class]
}

// CapabilityDiscovery is the default read-only subagent capability.
const CapabilityDiscovery = "discovery"

// CapabilityEdit adds file mutation tools (write_file, write_binary_file, edit_file,
// delete_file, move_file) to the discovery set. Requires session write consent at dispatch time.
// exec tools (run_shell, run_background, kill_process) are deliberately excluded:
// run_shell has no path confinement by design, the shared Executor is read-safe
// only, and child bgProcs would orphan on child completion.
//
// In a git repo, edit children run in isolated git worktrees —
// each child gets its own working directory, and changes are applied back as
// patches. This allows parallel edit dispatch. In a non-git directory, edit
// children are serialized by subagentWriterMu (one at a time).
const CapabilityEdit = "edit"

// CapabilityTools adds MCP tools (from an explicit allowlist), LSP tools, and web
// search to the discovery set. Designed for headless/trusted operation: the user
// configures which MCP servers are exposed (SubagentMCPServers), and a toolsConfirmer
// auto-approves everything in the tier. Mutating MCP calls are serialized via a
// per-server mutex to prevent parallel children from racing on the same API.
// Still excludes run_shell, run_background, kill_process, dispatch_subagent(s),
// open_url, and mashura__* — those stay parent-only.
const CapabilityTools = "tools"

// validCapabilities is the exhaustive set of accepted capability values.
var validCapabilities = map[string]bool{
	CapabilityDiscovery: true,
	CapabilityEdit:      true,
	CapabilityTools:     true,
}

// ValidCapability reports whether capability is a recognized value.
func ValidCapability(capability string) bool {
	return validCapabilities[capability]
}

// EditTools returns the edit-tier tool set: DiscoveryTools' 5 read-only tools
// plus the 5 edit tools (write_file, write_binary_file, edit_file, delete_file, move_file). Same
// deterministic-schema construction as DiscoveryTools — no interpolation, so
// all edit-tier dispatches share a byte-identical tool-schema prefix.
func EditTools(cwd string) []proxy.Tool {
	cwdNote := fmt.Sprintf("Working directory: %s — prefer relative paths.", cwd)
	tools := []proxy.Tool{
		{Type: "function", Function: proxy.ToolFunction{
			Name: "read_file",
			Description: "Read a file and return its contents with line numbers. Reads the whole file by default; " +
				"pass offset/limit to read only a line range. " +
				"Files that look generated or noisy (minified, very long lines, .git/, node_modules/, vendor/) " +
				"return a warn-prefixed preview instead of full content — pass limit to override. " +
				"In a sandboxed backend (docker, hisn), absolute paths under the sandbox's own /tmp are also readable (read-only; writes stay confined to the workspace). " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"path":   StrProp("Path to the file to read."),
				"offset": IntProp("Optional 1-based line number to start reading from."),
				"limit":  IntProp("Optional maximum number of lines to read from offset."),
			}, "path"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name: "read_file_full",
			Description: "Read an entire file in one call and return its complete contents with line numbers. " +
				"Use read_file_full when you need the complete contents of a normal source file (up to ~256 KB); " +
				"use read_file for large files or targeted ranges (offset/limit). " +
				"Prefer read_file_full over repeated read_file calls with different offsets on the same file. " +
				"In a sandboxed backend (docker, hisn), absolute paths under the sandbox's own /tmp are also readable (read-only). " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"path": StrProp("Path to the file to read."),
			}, "path"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name: "search_files",
			Description: "Search for a pattern in files and return matching lines with file:line context. " +
				"Equivalent to grep -rn. " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"pattern":          StrProp("Search pattern (literal string or basic regex)."),
				"path":             StrProp("File or directory to search (defaults to the working directory)."),
				"file_pattern":     StrProp("Optional glob to restrict which files are searched, e.g. '*.go'."),
				"case_insensitive": BoolProp("Case-insensitive search (default false)."),
			}, "pattern"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name: "find_files",
			Description: "Find files by name recursively under a path. Equivalent to find -type f -name. " +
				"Use to locate files when you don't know where they live. " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"pattern": StrProp("Filename glob, e.g. '*.go' or 'config.*'."),
				"path":    StrProp("Directory to search under (defaults to the working directory)."),
			}, "pattern"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name: "list_dir",
			Description: "List the entries of a directory (names, with a trailing / on subdirectories). " +
				"Use this to discover what files exist before reading them. " +
				"Pass include_stats=true to also show file sizes and directory file counts + aggregate sizes (capped at 200 entries, .git/ and node_modules/ excluded from aggregation). " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"path":          StrProp("Directory to list (defaults to the working directory)."),
				"include_stats": BoolProp("When true, include file sizes and directory aggregate stats (file count + total size). Capped at 200 entries."),
			}),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name: "edit_file",
			Description: "Replace an exact substring in a file. old_string must match the file's raw text " +
				"verbatim (including whitespace, and WITHOUT the line-number gutter that read_file shows) and " +
				"must be unique unless replace_all is set. Prefer this over write_file for changes to existing " +
				"files. " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"path":        StrProp("Path to the file to edit."),
				"old_string":  StrProp("Exact text to replace, copied verbatim from the file (no line-number prefix)."),
				"new_string":  StrProp("Replacement text."),
				"replace_all": BoolProp("Replace every occurrence instead of requiring a unique match (default false)."),
			}, "path", "old_string", "new_string"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name: "write_file",
			Description: "Write content to a file, overwriting it if it exists (parent directories are created). " +
				"Prefer edit_file for changes to existing files. " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"path":    StrProp("Path to the file to write."),
				"content": StrProp("The full content to write to the file"),
			}, "path", "content"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name: "write_binary_file",
			Description: "Decode a base64-encoded string to raw bytes and write them to a file. " +
				"Use this for binary data (images, PDFs, .xlsx, executables) that cannot be written via write_file. " +
				"The base64 string is the standard padded encoding (whitespace/newlines are stripped automatically). " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"path":           StrProp("Path to the file to write."),
				"content_base64": StrProp("Base64-encoded content to decode and write as raw bytes."),
			}, "path", "content_base64"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name: "delete_file",
			Description: "Delete a file or empty directory. " +
				"Does NOT delete non-empty directories — delete their contents first. " +
				"Path must be inside the workspace; traversal and symlink escapes outside the workspace are rejected. " +
				cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"path": StrProp("Path to the file or empty directory to delete."),
			}, "path"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name: "move_file",
			Description: "Rename or move a file or directory within the workspace. " +
				"Both src and dst must be inside the workspace. " +
				"Fails if dst already exists — delete it first if you intend to overwrite. " +
				"Does not create parent directories of dst — write a file into the target directory first if needed. " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"src": StrProp("Source path (file or directory to move)."),
				"dst": StrProp("Destination path. Must not already exist."),
			}, "src", "dst"),
		}},
	}
	// math_eval: pure Go arithmetic evaluator, all tiers, not gated.
	tools = append(tools, mathEvalToolDef())
	// Staging, memory, and skill tools are appended to every tier.
	return append(append(append(tools, StagingTools()...), MemoryTools()...), SkillTools()...)
}

// WriterTools returns the writer-role tool set: read files, write/edit files,
// and run_shell. It intentionally omits write/revise, Mashura, subagents,
// memory, staging, skills, math_eval, git_*, open_url, background/kill, MCP,
// and LSP tools.
func WriterTools(cwd string) []proxy.Tool {
	cwdNote := fmt.Sprintf("Working directory: %s — prefer relative paths.", cwd)
	return []proxy.Tool{
		{Type: "function", Function: proxy.ToolFunction{
			Name: "read_file",
			Description: "Read a file and return its contents with line numbers. Reads the whole file by default; " +
				"pass offset/limit to read only a line range. " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"path":   StrProp("Path to the file to read."),
				"offset": IntProp("Optional 1-based line number to start reading from."),
				"limit":  IntProp("Optional maximum number of lines to read from offset."),
			}, "path"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name:        "read_file_full",
			Description: "Read an entire file in one call and return its complete contents with line numbers. " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"path": StrProp("Path to the file to read."),
			}, "path"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name:        "search_files",
			Description: "Search for a pattern in files and return matching lines with file:line context. " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"pattern":          StrProp("Search pattern (literal string or basic regex)."),
				"path":             StrProp("File or directory to search (defaults to the working directory)."),
				"file_pattern":     StrProp("Optional glob to restrict which files are searched, e.g. '*.go'."),
				"case_insensitive": BoolProp("Case-insensitive search (default false)."),
			}, "pattern"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name:        "find_files",
			Description: "Find files by name recursively under a path. " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"pattern": StrProp("Filename glob, e.g. '*.go' or 'config.*'."),
				"path":    StrProp("Directory to search under (defaults to the working directory)."),
			}, "pattern"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name:        "list_dir",
			Description: "List the entries of a directory. " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"path":          StrProp("Directory to list (defaults to the working directory)."),
				"include_stats": BoolProp("When true, include file sizes and directory aggregate stats."),
			}),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name: "edit_file",
			Description: "Replace an exact substring in a file. old_string must match the file's raw text verbatim " +
				"(including whitespace, without line-number gutter) and must be unique unless replace_all is set. " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"path":        StrProp("Path to the file to edit."),
				"old_string":  StrProp("Exact text to replace."),
				"new_string":  StrProp("Replacement text."),
				"replace_all": BoolProp("Replace every occurrence instead of requiring a unique match (default false)."),
			}, "path", "old_string", "new_string"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name:        "write_file",
			Description: "Write content to a file, overwriting it if it exists (parent directories are created). " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"path":    StrProp("Path to the file to write."),
				"content": StrProp("The full content to write to the file."),
			}, "path", "content"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name:        "write_binary_file",
			Description: "Decode a base64-encoded string to raw bytes and write them to a file. " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"path":           StrProp("Path to the file to write."),
				"content_base64": StrProp("Base64-encoded content to decode and write as raw bytes."),
			}, "path", "content_base64"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name:        "delete_file",
			Description: "Delete a file or empty directory inside the workspace. " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"path": StrProp("Path to the file or empty directory to delete."),
			}, "path"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name:        "move_file",
			Description: "Rename or move a file or directory within the workspace. " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"src": StrProp("Source path (file or directory to move)."),
				"dst": StrProp("Destination path. Must not already exist."),
			}, "src", "dst"),
		}},
		{Type: "function", Function: proxy.ToolFunction{
			Name:        "run_shell",
			Description: "Run a shell command in the working directory and return combined stdout/stderr. " + cwdNote,
			Parameters: SchemaObj(map[string]interface{}{
				"command": StrProp("The shell command to run."),
			}, "command"),
		}},
	}
}

// IsEditTool reports whether name is one of the edit-category tools that mutate
// files (write_file, write_binary_file, edit_file, delete_file, move_file). Used by the files_changed
// recorder to decide which tool calls to track.
func IsEditTool(name string) bool {
	switch name {
	case "write_file", "write_binary_file", "edit_file", "delete_file", "move_file":
		return true
	}
	return false
}

// IsMashuraTool reports whether name is one of the mashūra counsel tools
// (the mashura__* family). Every such tool goes through the confirm gate
// (auto-approved in /auto mode with a visible ⚡ auto note), and its response
// is kept in full (capOrStub never truncates it). The short-name check is
// config.IsMashuraTool.
func IsMashuraTool(name string) bool {
	short, found := strings.CutPrefix(name, "mashura__")
	if !found {
		return false
	}
	switch short {
	case "review", "debug", "decide", "check":
		return true
	}
	return false
}

// IsSubagentResult reports whether name is the dispatch_subagent tool or its
// batch variant dispatch_subagents. Their results are already structured JSON
// digests of dozens of internal tool iterations — re-truncating or stubbing a
// digest discards the work. Protected from cap/stub the same way mashūra
// responses are, for the same reason.
func IsSubagentResult(name string) bool {
	return name == "dispatch_subagent" || name == "dispatch_subagents"
}

// The mashūra counsel tools (mashura__review / debug / decide / check) are
// defined in mashura.go via mashuraToolDefs.

// gatedToolList is the single production source for which built-in tools require
// human confirmation (a.Confirm) before running. The tool handlers in
// internal/agent/tool_handlers.go, skill_handlers.go, skill_template_handlers.go,
// and app.go call a.Confirm with these tool names. The docs parity test
// (internal/tools/toolsmd_parity_test.go) reads this map to keep the
// user-facing tools.md table honest. IsGatedTool only checks gatedToolList
// (built-in tools); MCP tools are gated dynamically by the MCP manager at
// dispatch time, so they are not listed here.
var gatedToolList = map[string]bool{
	"run_shell":              true,
	"write_file":             true,
	"write_binary_file":      true,
	"edit_file":              true,
	"delete_file":            true,
	"move_file":              true,
	"run_background":         true,
	"kill_process":           true,
	"save_skill":             true,
	"update_skill":           true,
	"forget_skill":           true,
	"apply_skill_template":   true,
	"capture_skill_template": true,
	// open_url opens a URL on the host desktop; the query string can carry
	// data out, and every other outbound path needs consent.
	"open_url": true,
	// google_url_context hands arbitrary URLs to Google for retrieval; gated to
	// prevent silent URL-query exfiltration.
	"google_url_context": true,
}

// IsGatedTool reports whether a built-in tool requires human confirmation.
// The docs parity test reads this map via IsGatedTool to verify the
// tools.md table matches the production gate.
func IsGatedTool(name string) bool { return gatedToolList[name] }
