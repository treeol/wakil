package wiring

// resultjson.go implements the --result-json summary file for `wakil run`.
//
// The bench harness needs per-run tokens, cost and counts in a stable
// machine-readable form. The JSONL transcript already carries tokens and
// cost, but tool/collapse/mashura counts live behind App state the
// transcript does not expose, so a single JSON object at exit is the
// canonical source.

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/treeol/wakil/internal/agent"
	"github.com/treeol/wakil/internal/buildinfo"
	"github.com/treeol/wakil/internal/proxy"
	wtools "github.com/treeol/wakil/internal/tools"
)

// ResultJSON is the machine-readable summary written at exit when
// HeadlessOptions.ResultJSON is set. Pointer fields stay nil (JSON null)
// when the run did not observe the value (e.g. a binary built without
// cost tracking, or counts unavailable).
type ResultJSON struct {
	Version    string `json:"wakil_version"`
	Model      string `json:"model"`
	ExitReason string `json:"exit_reason"`
	Workdir    string `json:"workdir,omitempty"`
	// SandboxBackend is the resolved sandbox backend ("hisn", "docker",
	// "direct"). Workdir is the executor's own view of the workspace: a host
	// path for hisn and direct, a container path for docker, so a reader that
	// compares it with a host folder needs to know which one it is.
	SandboxBackend   string   `json:"sandbox_backend,omitempty"`
	Seconds          float64  `json:"seconds"`
	TokensIn         *int64   `json:"tokens_in"`
	TokensOut        *int64   `json:"tokens_out"`
	TokensCached     *int64   `json:"tokens_cached,omitempty"`
	CostUSD          *float64 `json:"cost_usd"`
	ToolCalls        *int     `json:"tool_calls"`
	Collapses        *int     `json:"collapses"`
	CollapsesTurnEnd *int     `json:"collapses_turn_end"`
	MashuraRounds    *int     `json:"mashura_rounds"`
	DeclinedCalls    *int     `json:"declined_calls"`
	// ContextModules is the context-modules switch state ("on" or "off") for
	// this run. Omitted when the run did not observe it (nil app).
	ContextModules string `json:"context_modules,omitempty"`
	// ModulesLoaded is the semicolon-joined list of module names loaded
	// during the session. Semicolons (not commas) so CSV readers that split
	// on commas are not broken. Omitted when the switch is off or no modules
	// were loaded.
	ModulesLoaded string `json:"modules_loaded,omitempty"`
	// Per-role attribution (0.8.24, Block 2): cost and tokens split by the
	// model role that spent them, so an A/B run can compare main vs reader
	// arms. Omitted when no role spend was recorded.
	CostByRole map[string]float64 `json:"cost_by_role,omitempty"`
	// UnpricedByRole lists roles whose calls had no configured price
	// (tokens recorded, $0 cost). Omitted when every role was priced.
	UnpricedByRole []string `json:"unpriced_by_role,omitempty"`
	TokensByRole   map[string]struct {
		In         int64 `json:"in"`
		Out        int64 `json:"out"`
		Cached     int64 `json:"cached,omitempty"`
		CacheWrite int64 `json:"cache_write,omitempty"`
	} `json:"tokens_by_role,omitempty"`
	ReaderCalls          *int `json:"reader_calls,omitempty"`
	ReaderFallbacks      *int `json:"reader_fallbacks,omitempty"`
	ReadRawCalls         *int `json:"read_raw_calls,omitempty"`
	WriterCalls          *int `json:"writer_calls,omitempty"`
	BackgroundWriterJobs *int `json:"background_writer_jobs,omitempty"`
	WriterRevisions      *int `json:"writer_revisions,omitempty"`
	DirectEdits          int  `json:"direct_edits,omitempty"`
	// ReaderToolsResolved is the condensation allowlist the binary
	// actually used (the resolved default when roles.reader.tools is
	// unset) — never the raw config value, so "null" never reads as "no
	// tools". Omitted only for a nil app (bootstrap failure).
	ReaderToolsResolved []string `json:"reader_tools_resolved,omitempty"`

	// BudgetUSD is the per-run spending ceiling (--budget). BudgetExhausted
	// is true when the run stopped because it breached that ceiling.
	// Omitted when no budget was set — the A/B harness classifies
	// budget_stopped from these (a run far below its cap must never be
	// counted as budget-stopped).
	BudgetUSD       *float64 `json:"budget_usd,omitempty"`
	BudgetExhausted *bool    `json:"budget_exhausted,omitempty"`

	ReaderLastDecision *string `json:"reader_last_decision,omitempty"`
	// ReaderRawBytes/ReaderDigestBytes: cumulative raw/digest byte
	// counts of condensed results (0 when the reader never fired).
	ReaderRawBytes    *int64 `json:"reader_raw_bytes,omitempty"`
	ReaderDigestBytes *int64 `json:"reader_digest_bytes,omitempty"`
}

// exitReasonName maps a headless exit code to the bench-facing reason
// string. The terminal JSONL records use the same outcome vocabulary
// ("pass"/"declined"/"backend_failure"); ExitGaps and ExitError keep
// their code names so callers can branch on them. A token-limit terminal
// (ExitIncomplete with outcome "token_limit") keeps its own reason so a
// bench harness can tell a budget stop from a bounded-run stop.
func exitReasonName(code int, outcome string) string {
	switch code {
	case ExitOK:
		return "pass"
	case ExitDeclined:
		return "declined"
	case ExitBackendFailure:
		return "backend_failure"
	case ExitGaps:
		return "gaps"
	case ExitError:
		return "error"
	case ExitIncomplete:
		if outcome == "token_limit" {
			return "token_limit"
		}
		return "incomplete"
	default:
		return fmt.Sprintf("exit_%d", code)
	}
}

// writeResultJSON assembles the summary for app after the run produced
// code and writes it as one JSON object to path. Tool/collapse/mashura
// counts come from the live conversation and collapse records, not the
// saved session snapshot (which only exists with --transcript).
//
// workdir is the resolved workspace folder the session actually ran in;
// empty when unknown (e.g. bootstrap failure before resolution). backend is
// the resolved sandbox backend name, empty when unknown.
func writeResultJSON(path string, app *agent.App, code int, outcome string, started time.Time, workdir, backend string) error {
	res := ResultJSON{
		Version:        buildinfo.ResolvedVersion(),
		ExitReason:     exitReasonName(code, outcome),
		Workdir:        workdir,
		SandboxBackend: backend,
		Seconds:        time.Since(started).Seconds(),
	}
	if app != nil && app.Client != nil {
		res.Model = app.Client.Model
		// The resolved reader allowlist (the binary's effective list,
		// not the raw config value).
		res.ReaderToolsResolved = app.Cfg.Roles.Reader.EffectiveReaderTools()
		// Budget: report the cap and whether the run breached it (the
		// harness classifies budget_stopped from these; nil when unset).
		if app.BudgetUSD > 0 {
			b := app.BudgetUSD
			res.BudgetUSD = &b
			be := app.BudgetExhausted()
			res.BudgetExhausted = &be
		}
		// Tokens, cost stay null when the run made no model call, so the
		// caller can distinguish "not observed" from a true 0 (unpriced
		// model or zero-cost backend). The sum over rows is the
		// authoritative total; a run that spent money has rows.
		if app.Costs != nil {
			total, rows := app.Costs.Snapshot()
			if len(rows) > 0 {
				var inTok, outTok, cachedTok int64
				roleCost := map[string]float64{}
				roleTok := map[string]struct {
					In         int64 `json:"in"`
					Out        int64 `json:"out"`
					Cached     int64 `json:"cached,omitempty"`
					CacheWrite int64 `json:"cache_write,omitempty"`
				}{}
				unpricedRoles := map[string]bool{}
				for _, r := range rows {
					inTok += r.InputTok
					outTok += r.OutputTok
					cachedTok += r.CachedTok
					for c, v := range r.CatUSD {
						roleCost[c] += v
					}
					// Roles with only unpriced calls still show their
					// tokens (never a fake $0): tokens_by_role tracks
					// every record, priced or not.
					for c, v := range r.CatInTok {
						t := roleTok[c]
						t.In += v
						roleTok[c] = t
					}
					for c, v := range r.CatOutTok {
						t := roleTok[c]
						t.Out += v
						roleTok[c] = t
					}
					for c, v := range r.CatCachedTok {
						t := roleTok[c]
						t.Cached += v
						roleTok[c] = t
					}
					for c, v := range r.CatCacheWriteTok {
						t := roleTok[c]
						t.CacheWrite += v
						roleTok[c] = t
					}
				}
				res.TokensIn = &inTok
				res.TokensOut = &outTok
				if cachedTok > 0 {
					res.TokensCached = &cachedTok
				}
				res.CostUSD = &total
				if len(roleCost) > 0 {
					res.CostByRole = roleCost
				}
				if len(roleTok) > 0 {
					res.TokensByRole = roleTok
				}
				// A role is unpriced when it recorded tokens but no
				// priced cost on a row that saw unpriced calls (rows
				// merge sources across roles, so row.Priced alone
				// cannot decide this).
				for _, r := range rows {
					if r.UnpricedCalls == 0 {
						continue
					}
					for c := range r.CatInTok {
						if _, priced := roleCost[c]; !priced {
							unpricedRoles[c] = true
						}
					}
				}
				for c := range unpricedRoles {
					res.UnpricedByRole = append(res.UnpricedByRole, c)
				}
				if len(res.UnpricedByRole) > 1 {
					sort.Strings(res.UnpricedByRole)
				}
			}
			// Reader counters (session-scoped; zero when the reader never
			// fired, which is the common case — the fields stay absent).
			if c := app.ReaderCallCount(); c > 0 {
				res.ReaderCalls = &c
			}
			if f := app.ReaderFallbackCount(); f > 0 {
				res.ReaderFallbacks = &f
			}
			if rc := app.ReadRawCallCount(); rc > 0 {
				res.ReadRawCalls = &rc
			}
			res.DirectEdits = app.DirectEditCount()
			if n := app.BackgroundWriterJobs(); n > 0 {
				res.BackgroundWriterJobs = &n
			}
			if wc, wr := app.WriterCallCounts(); wc > 0 || wr > 0 {
				if wc > 0 {
					res.WriterCalls = &wc
				}
				if wr > 0 {
					res.WriterRevisions = &wr
				}
			}
			if d := app.ReaderLastDecision(); d != "" {
				res.ReaderLastDecision = &d
			}
			if rb, db := app.ReaderBytes(); rb > 0 || db > 0 {
				res.ReaderRawBytes = &rb
				res.ReaderDigestBytes = &db
			}
		}
		toolCalls := 0
		for _, m := range app.Conv {
			toolCalls += len(m.ToolCalls)
		}
		res.ToolCalls = &toolCalls
		midTurn, turnEnd := app.CollapseCounts()
		res.Collapses = &midTurn
		res.CollapsesTurnEnd = &turnEnd
		// Mashura rounds = explicit mashura__* tool calls in the conversation
		// plus automatic rounds fired by Wakil itself (countAutoRounds rule).
		rounds := resultMashuraRounds(app.Conv)
		res.MashuraRounds = &rounds
		// Declined calls: count of tool calls whose result was declined by the
		// user or by policy. Uses a dedicated counter on App (not Conv scanning
		// — collapsed/compacted turns would undercount).
		declined := app.DeclinedCallCount()
		res.DeclinedCalls = &declined
		// Context modules: report the switch state and loaded module names.
		// With the switch off, ContextModules stays "" (omitted by omitempty)
		// and ModulesLoaded stays "". With the switch on, the state is "on"
		// and the loaded names are semicolon-joined (not comma, which would
		// break the bench CSV).
		if app.Modules != nil {
			res.ContextModules = "on"
			loaded := app.Modules.LoadedNames()
			if len(loaded) > 0 {
				res.ModulesLoaded = strings.Join(loaded, ";")
			}
		} else if app.Cfg.ContextModules == "on" {
			res.ContextModules = "on"
		}
	}
	b, err := json.Marshal(res)
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

// resultMashuraRounds counts the Mashūra rounds of a conversation: the
// model's own mashura__* calls plus the automatic rounds Wakil started
// (agent.AutoRoundsInConv). A legacy synthetic call carries a mashura tool
// name and an automatic-round id; it is counted once, as automatic.
func resultMashuraRounds(conv []proxy.Message) int {
	modelCalls := 0
	for _, m := range conv {
		for _, tc := range m.ToolCalls {
			if !agent.IsAutoRoundCallID(tc.ID) && wtools.IsMashuraTool(tc.Function.Name) {
				modelCalls++
			}
		}
	}
	return modelCalls + agent.AutoRoundsInConv(conv)
}
