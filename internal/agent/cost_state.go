package agent

import (
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/treeol/wakil/internal/proxy"
)

// cost_state.go: cost-tracking state for App. Embedded in App so all field
// access (a.Costs, etc.) is unchanged via Go's promoted-field access.

type costState struct {
	// Costs accumulates per-source cost estimates for the session, rendered in the
	// sidebar. Nil disables tracking (subagents, headless runs, tests) — every
	// CostTracker method is nil-safe, so call sites need no guard.
	Costs *proxy.CostTracker

	// BudgetUSD is the per-session spending ceiling. When > 0, the agent checks
	// after each *main-turn* inference call whether the session's total priced
	// cost has reached this amount; auxiliary inference calls (compaction
	// summarization/condensation) evaluate it explicitly via
	// checkBudgetExhausted after recording their cost. If breached,
	// the current turn is force-finished (no further
	// tool calls) and budgetExhausted is set to prevent subsequent turns from
	// issuing more inference calls. This is a SOFT cutoff: the check runs after
	// RecordInferenceCost, so the call that breaches the budget has already
	// incurred its cost. Overshoot is bounded by one turn's inference spend.
	// Zero (default) = no budget enforcement.
	BudgetUSD float64

	// budgetExhausted is a sticky session-scoped flag set when the budget is
	// breached. Once set, streamTurn force-finishes every subsequent turn
	// immediately (no inference, no tools) and prints a budget warning. It is
	// NOT reset by prepareTurn (it's session-scoped, not per-turn). Atomic
	// for concurrent read access from the TUI sidebar rendering.
	budgetExhausted atomic.Bool
}

// checkBudgetExhausted returns true if the session budget has been breached.
// When the budget is set (BudgetUSD > 0) and the session's total priced cost
// exceeds it, the budgetExhausted flag is set (sticky, session-scoped) and
// a visible warning is printed. Subsequent turns are force-finished by the
// early check in streamTurn.
func (a *App) checkBudgetExhausted() bool {
	if a.BudgetUSD <= 0 || a.Costs == nil {
		return false
	}
	if a.budgetExhausted.Load() {
		return true
	}
	total, _ := a.Costs.Snapshot()
	if total >= a.BudgetUSD {
		a.budgetExhausted.Store(true)
		// Notice path (0.8.11): checkBudgetExhausted runs mid-stream (from
		// streamTurn and from cost-completion paths).
		a.emitNotice(Yellow(fmt.Sprintf(
			"⚠ session budget exhausted: $%.4f spent (budget $%.2f) — further inference will be blocked",
			total, a.BudgetUSD)))
		return true
	}
	return false
}

// BudgetExhausted returns whether the session budget has been breached.
// Exported for the TUI/sidebar and headless exit summary. Thread-safe.
func (a *App) BudgetExhausted() bool {
	return a.budgetExhausted.Load()
}

// SessionCostTotal returns the session's total priced cost in USD.
// Returns 0 when cost tracking is disabled. Thread-safe.
func (a *App) SessionCostTotal() float64 {
	if a.Costs == nil {
		return 0
	}
	total, _ := a.Costs.Snapshot()
	return total
}

// SessionTokenTotals returns the session's total input and output tokens
// across all sources. Thread-safe.
func (a *App) SessionTokenTotals() (input, output int64) {
	if a.Costs == nil {
		return 0, 0
	}
	_, rows := a.Costs.Snapshot()
	return sumTokenTotals(rows)
}

// sumTokenTotals sums InputTok and OutputTok across all snapshot rows.
func sumTokenTotals(rows []proxy.CostRow) (input, output int64) {
	for _, r := range rows {
		input += r.InputTok
		output += r.OutputTok
	}
	return
}

// FormatCostSummary returns a human-readable session cost summary string
// suitable for end-of-session output (headless terminal record or TUI quit
// message). Includes total tokens and priced cost; notes unpriced sources
// and budget status.
func (a *App) FormatCostSummary() string {
	if a.Costs == nil {
		return ""
	}
	total, rows := a.Costs.Snapshot()
	var hasUnpriced bool
	for _, r := range rows {
		if !r.Priced {
			hasUnpriced = true
		}
	}
	inTok, outTok := sumTokenTotals(rows)

	var b strings.Builder
	fmt.Fprintf(&b, "session cost: %s", proxy.FmtUSDCompact(total))
	if a.BudgetUSD > 0 {
		fmt.Fprintf(&b, " / $%.2f budget", a.BudgetUSD)
		if a.budgetExhausted.Load() {
			b.WriteString(" (exhausted)")
		}
	}
	fmt.Fprintf(&b, " | tokens: %dk in, %dk out", inTok/1000, outTok/1000)
	// Per-role tail: shown whenever the reader or writer role has EVER
	// been on this session or has spend, so the tail always sums to the
	// total. When roles are unused the summary is byte-identical to
	// pre-0.8.24 (golden).
	if a.EffectiveReaderModel() != "" || a.EffectiveWriterModel() != "" ||
		anyRowHasCategory(rows, proxy.CostCatReader) || anyRowHasCategory(rows, proxy.CostCatWriter) {
		catUSD := map[string]float64{}
		for _, r := range rows {
			for c, v := range r.CatUSD {
				catUSD[c] += v
			}
			if len(r.CatUSD) == 0 && r.Priced {
				catUSD[r.Category] += r.CostUSD
			}
		}
		// Fixed display order so the tail is stable and sums to the total.
		order := []string{proxy.CostCatMain, proxy.CostCatReader, proxy.CostCatWriter, proxy.CostCatMashura, proxy.CostCatSubagent, proxy.CostCatAux}
		labels := map[string]string{
			proxy.CostCatMain: "main", proxy.CostCatReader: "reader",
			proxy.CostCatWriter: "writer", proxy.CostCatMashura: "mashura",
			proxy.CostCatSubagent: "subagent", proxy.CostCatAux: "aux",
		}
		var parts []string
		for _, c := range order {
			if v, ok := catUSD[c]; ok && v != 0 {
				parts = append(parts, fmt.Sprintf("%s %s", labels[c], proxy.FmtUSDCompact(v)))
			}
		}
		if len(parts) > 0 {
			b.WriteString(" (")
			for i, p := range parts {
				if i > 0 {
					b.WriteString(" · ")
				}
				b.WriteString(p)
			}
			b.WriteString(")")
		}
	}
	if hasUnpriced {
		b.WriteString(" (some sources unpriced — actual cost may be higher)")
	}
	return b.String()
}

// anyRowHasCategory reports whether any snapshot row carries spend in the
// given cost category.
func anyRowHasCategory(rows []proxy.CostRow, cat string) bool {
	for _, r := range rows {
		if v, ok := r.CatUSD[cat]; ok && v != 0 {
			return true
		}
	}
	return false
}
