package tui

import "github.com/charmbracelet/lipgloss"

// Concept C ("Warm Obsidian & Sand Notebook") semantic color tokens.
// These tokens are the single source of truth for theme colors; callers
// should reference tokens rather than hard-coding hex or ANSI palette values.
const (
	tokenHairline  = lipgloss.Color("#3E362E") // box borders and hairlines
	tokenSand      = lipgloss.Color("#D9C7AC") // wordmarks, prompt symbol, accents
	tokenAmber     = lipgloss.Color("#E8A33D") // busy/state, running tools, amber accents
	tokenPaper     = lipgloss.Color("#EDE6DA") // assistant streaming text
	tokenTextDim   = lipgloss.Color("#8A7D6B") // dim metadata, inactive tabs, ledger lines
	tokenTextFaint = lipgloss.Color("#5C5348") // faint dividers and gutters
	tokenSuccess   = lipgloss.Color("#9DBE8C") // success badges, checks, ok
	tokenClay      = lipgloss.Color("#E06A4F") // errors, AUTO badge
	tokenUser      = lipgloss.Color("#E0B36A") // user prompt bar and accent
)

var (
	// styleTurnBox wraps each turn-pair (user prompt + assistant response +
	// intervening system/diagnostic notes) in a rounded border. The border
	// visually separates turns so the conversation reads as discrete blocks.
	// Note: mouse selection still drops styling viewport-wide via
	// highlightedContent(); the boxes provide visual separation, not
	// per-box selection isolation.
	styleTurnBox = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(tokenHairline)

	styleState = lipgloss.NewStyle().Foreground(tokenAmber)
)

func styleOK(s string) string {
	return lipgloss.NewStyle().Foreground(tokenSuccess).Render(s)
}

func styleErr(s string) string {
	return lipgloss.NewStyle().Foreground(tokenClay).Render(s)
}

func dim2(s string) string {
	return lipgloss.NewStyle().Foreground(tokenTextDim).Render(s)
}
