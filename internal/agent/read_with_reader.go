package agent

// read_with_reader (roles follow-ups Block 3): main asks the reader role
// to read specific targets (file paths, or one read-only shell command)
// and answer a question over them. Unlike the condensation gate there is
// no size threshold: the request is explicit. The raw text is spilled to
// the toolcache so read_raw can fetch exact passages afterwards, and the
// result returned to main is the reader's digest plus the spill ref.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/treeol/wakil/internal/proxy"
	wtools "github.com/treeol/wakil/internal/tools"
)

// readWithReaderToolDef is advertised only when the reader role is on.
func readWithReaderToolDef() proxy.Tool {
	return proxy.Tool{
		Type: "function",
		Function: proxy.ToolFunction{
			Name: "read_with_reader",
			Description: "Have the reader model read targets and answer a question about them. " +
				"Give either targets (workspace file paths) or one read-only shell command — not both. " +
				"Returns the reader's digest with line pointers plus a spill ref usable with read_raw. " +
				"Use this instead of reading many files yourself when you only need the answer to a question.",
			Parameters: wtools.SchemaObj(map[string]interface{}{
				"targets": map[string]interface{}{
					"type":        "array",
					"items":       map[string]interface{}{"type": "string"},
					"description": "Workspace-relative file paths for the reader to read.",
				},
				"command":  wtools.StrProp("One read-only shell command whose output the reader should read (instead of targets)."),
				"question": wtools.StrProp("The question the reader should answer from the targets."),
			}, "question"),
		},
	}
}

// handleReadWithReader runs one explicit reader read. Errors are returned
// as text (never condensed, never failing the turn beyond the tool call).
func (a *App) handleReadWithReader(ctx context.Context, tc proxy.ToolCall) string {
	if a.IsSubagent {
		return "ERROR: read_with_reader is not available to subagents"
	}
	readerModel := a.EffectiveReaderModel()
	if readerModel == "" {
		return "ERROR: reader role is off — read the files directly or enable it with /model reader <model>"
	}
	a.stateMu.RLock()
	latched := a.readerLatched
	a.stateMu.RUnlock()
	if latched {
		return "ERROR: reader circuit breaker is open after repeated failures — read the files directly"
	}
	if a.checkBudgetExhausted() {
		return "ERROR: session budget exhausted — reader not called"
	}
	var args struct {
		Targets  []string `json:"targets"`
		Command  string   `json:"command"`
		Question string   `json:"question"`
	}
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		return fmt.Sprintf("ERROR: could not parse read_with_reader arguments: %v", err)
	}
	if strings.TrimSpace(args.Question) == "" {
		return "ERROR: question is required"
	}
	hasTargets := len(args.Targets) > 0
	hasCommand := strings.TrimSpace(args.Command) != ""
	if hasTargets == hasCommand {
		return "ERROR: give either targets or command, not both (and not neither)"
	}
	if !a.roleConsentOK("reader") {
		return "ERROR: reader endpoint consent not granted — reader not called"
	}

	var raw string
	if hasCommand {
		cmd := strings.TrimSpace(args.Command)
		if readerSensitivePath.MatchString(cmd) || readerSensitiveContent.MatchString(cmd) {
			return "ERROR: command touches a sensitive path — reader not called"
		}
		if !IsReadOnlyShell(cmd) {
			return "ERROR: command is not read-only — read_with_reader only runs read-only commands"
		}
		a.stateMu.RLock()
		callsThisTurn := a.readerCallsThisTurn
		a.stateMu.RUnlock()
		maxCalls := a.Cfg.EffectiveReaderMaxCallsPerTurn()
		if callsThisTurn >= maxCalls {
			return fmt.Sprintf("reader per-turn call cap reached (%d); raw text not included — run the command directly or narrow the targets", maxCalls)
		}
		synthArgs, err := json.Marshal(struct {
			Command string `json:"command"`
		}{cmd})
		if err != nil {
			return fmt.Sprintf("ERROR: could not build shell arguments: %v", err)
		}
		synth := proxy.ToolCall{Function: proxy.FunctionCall{Name: "run_shell", Arguments: string(synthArgs)}}
		out := a.handleRunShell(ctx, synth)
		if strings.HasPrefix(out, "ERROR:") || strings.HasPrefix(out, "[declined") {
			return "ERROR: command failed: " + out
		}
		raw = "## command: " + cmd + "\n" + out
	} else {
		var sections []string
		for _, target := range args.Targets {
			target = strings.TrimSpace(target)
			if target == "" {
				continue
			}
			if readerSensitivePath.MatchString(target) {
				sections = append(sections, fmt.Sprintf("## %s\nERROR: target %q is a sensitive path — reader not called", target, target))
				continue
			}
			content, err := a.Exec.ReadFile(ctx, target)
			if err != nil {
				sections = append(sections, fmt.Sprintf("## %s\nERROR: could not read target %q: %v", target, target, err))
				continue
			}
			targetRaw := "## file: " + target + "\n" + content
			if len(targetRaw) > readerMaxInputChars {
				sections = append(sections, fmt.Sprintf("## %s\nERROR: target %q exceeds the reader input limit (%d chars); the raw text was not sent — narrow the targets", target, target, readerMaxInputChars))
				continue
			}
			if readerSensitiveContent.MatchString(targetRaw) || traceScrubber.Scrub(targetRaw) != targetRaw {
				sections = append(sections, fmt.Sprintf("## %s\nERROR: target content looks sensitive — reader not called", target))
				continue
			}
			a.stateMu.RLock()
			callsThisTurn := a.readerCallsThisTurn
			a.stateMu.RUnlock()
			maxCalls := a.Cfg.EffectiveReaderMaxCallsPerTurn()
			if callsThisTurn >= maxCalls {
				// No existing reader cap notice exists in the codebase
				// (the gate only records the "per_turn_cap" decision);
				// this notice is newly introduced and carries no raw text.
				sections = append(sections, fmt.Sprintf("## %s\nreader per-turn call cap reached (%d); raw text not included below — read the file directly or narrow the targets", target, maxCalls))
				continue
			}
			sections = append(sections, fmt.Sprintf("## %s\n%s", target, a.readWithReaderOne(ctx, readerModel, targetRaw, args.Question)))
		}
		if len(sections) == 0 {
			return "ERROR: no targets to read"
		}
		return strings.Join(sections, "\n\n")
	}
	if len(raw) > readerMaxInputChars {
		return fmt.Sprintf("ERROR: input exceeds the reader input limit (%d chars); the raw text was not sent — narrow the targets", readerMaxInputChars)
	}
	if readerSensitiveContent.MatchString(raw) || traceScrubber.Scrub(raw) != raw {
		return "ERROR: target content looks sensitive — reader not called"
	}
	return a.readWithReaderOne(ctx, readerModel, raw, args.Question)
}

// errReaderEmptyDigest marks a reader call that produced no digest text.
// It is matched with errors.Is in readWithReaderOne's fallback trigger
// table; callReaderDigest returns it bare, so no string matching is needed.
var errReaderEmptyDigest = errors.New("empty digest")

// readWithReaderOne runs one reader call over raw and renders the per-target
// result: the digest plus spill ref on success, or the capped raw text with a
// one-line "reader failed" notice on length/empty (v0.8.26 fallback). Other
// errors stay as today's ERROR line.
//
// Fallback trigger table (all matched with errors.Is):
//   - proxy.ErrTokenLimitPartial — "reader failed (digest hit the output limit); raw result below"
//   - proxy.ErrTokenLimitEmpty — same output-limit notice (it wraps
//     ErrBackendFatal, so it must be tested before any ErrBackendFatal check)
//   - errReaderEmptyDigest — "reader failed (empty digest); raw result below"
//
// Every other error keeps today's ERROR line.
func (a *App) readWithReaderOne(ctx context.Context, readerModel, raw, question string) string {
	spillPath := wtools.SpillToCache(a.chatID(), "read_with_reader", raw)
	digest, err := a.callReaderDigest(ctx, readerModel, raw, question)
	if err != nil {
		if errors.Is(err, proxy.ErrTokenLimitPartial) || errors.Is(err, proxy.ErrTokenLimitEmpty) || errors.Is(err, errReaderEmptyDigest) {
			notice := "reader failed (digest hit the output limit); raw result below"
			if errors.Is(err, errReaderEmptyDigest) {
				notice = "reader failed (empty digest); raw result below"
			}
			// There is no wtools.CapOrStub; CapToolResult is the
			// helper App.CapOrStub delegates to (with the cap and
			// chatID it adds), so use it directly here — a.CapOrStub
			// would exempt read_with_reader and return raw uncapped.
			capped := wtools.CapToolResult(raw, "read_with_reader", a.chatID(), a.Cfg.ToolResultCap)
			if spillPath != "" {
				return notice + "\n" + capped + "\n[full content at: " + spillPath + "]"
			}
			return notice + "\n" + capped
		}
		if spillPath != "" {
			return fmt.Sprintf("ERROR: reader call failed (%v)\n[full content at: %s]", err, spillPath)
		}
		return fmt.Sprintf("ERROR: reader call failed (%v)", err)
	}
	if spillPath == "" {
		return digest + "\n[spill unavailable — digest only]"
	}
	return fmt.Sprintf("%s\nReader digest, not exact file text. Line references are relative to the spill. Use read_raw with the reference below for exact source.\n[full content at: %s]", digest, spillPath)
}

// callReaderDigest performs one reader-model call over raw with an
// explicit question, recording cost under the reader category. It is the
// read_with_reader counterpart of tryReader (which serves the
// condensation gate and its fallback/breaker contract).
func (a *App) callReaderDigest(ctx context.Context, readerModel, raw, question string) (string, error) {
	client := a.readerBuildClient(readerModel)
	if client == nil {
		return "", errors.New("reader endpoint consent not granted")
	}
	a.stateMu.Lock()
	a.readerCalls++
	a.readerCallsThisTurn++
	a.stateMu.Unlock()

	callCtx, cancel := context.WithTimeout(ctx, a.Cfg.EffectiveReaderTimeout())
	defer cancel()

	payload, _ := json.Marshal(struct {
		Tool     string `json:"tool"`
		Question string `json:"question"`
		Result   string `json:"result"`
	}{"read_with_reader", question, raw})
	msgs := []proxy.Message{
		{Role: "system", Content: StrPtr(readerSystemPrompt + "\nAnswer the question in the JSON payload from the decoded result; keep every claim pointed at its line numbers.")},
		{Role: "user", Content: StrPtr(string(payload))},
	}
	msg, err := client.Stream(callCtx, msgs, nil, nil, nil)
	a.RecordReaderInferenceCost(client, err)
	if err != nil {
		if errors.Is(err, proxy.ErrTokenLimitPartial) {
			return "", fmt.Errorf("%w: digest hit the output limit", proxy.ErrTokenLimitPartial)
		}
		if errors.Is(err, proxy.ErrTokenLimitEmpty) {
			return "", fmt.Errorf("%w: output limit reached with no content", proxy.ErrTokenLimitEmpty)
		}
		return "", err
	}
	digest := strings.TrimSpace(DerefStr(msg.Content))
	if digest == "" {
		return "", errReaderEmptyDigest
	}
	if (strings.Contains(digest, " at: ") && strings.Contains(digest, "[")) ||
		readerSensitiveContent.MatchString(digest) || traceScrubber.Scrub(digest) != digest {
		return "", fmt.Errorf("reader digest contained a spill marker or sensitive text")
	}
	if len(digest) > readerMaxDigestChars*2 {
		// Truncate on a rune boundary so we never split a multi-byte
		// UTF-8 sequence. Step back at most 3 bytes to find a rune
		// start (UTF-8 sequences are 1-4 bytes). The notice may push
		// the result past the byte budget — this is intended (the cap
		// applies to reader text before the notice).
		cut := readerMaxDigestChars * 2
		for i := 0; i < 3 && cut > 0 && !utf8.RuneStart(digest[cut]); i++ {
			cut--
		}
		runes := utf8.RuneCountInString(digest[:cut])
		digest = digest[:cut] + fmt.Sprintf("\n[reader digest truncated to %d runes]", runes)
	}
	a.stateMu.Lock()
	a.readerRawBytes += int64(len(raw))
	a.readerDigestBytes += int64(len(digest))
	a.stateMu.Unlock()
	return digest, nil
}
