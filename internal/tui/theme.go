package tui

import (
	"strings"

	"github.com/charmbracelet/lipgloss"
)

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

// emojiFeather is the rich-terminal brand glyph (U+1FAB6, Unicode 13.0).
const emojiFeather = "🪶"

// nibFrames is the 6-frame calligraphic braille writing-nib sequence.
// Each frame is exactly 2 display columns: [0] is the left ink-stroke cell
// (tokenAmber), [1] is the right feather-vane cell (tokenSand).
var nibFrames = [6][2]rune{
	{'⡠', '⣴'},
	{'⠤', '⣴'},
	{'⠢', '⣤'},
	{'⢀', '⣴'},
	{'⡠', '⣦'},
	{'⠤', '⣦'},
}

// dotPhaseModulus is lcm(len(dotPulseShades), len(nibFrames)) = lcm(4, 6) = 12
// so both the 4-shade pulse dot and the 6-frame writing nib wrap seamlessly.
const dotPhaseModulus = 12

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

	styleState     = lipgloss.NewStyle().Foreground(tokenAmber)
	styleSand      = lipgloss.NewStyle().Foreground(tokenSand)
	styleHairline  = lipgloss.NewStyle().Foreground(tokenHairline)
	styleTextFaint = lipgloss.NewStyle().Foreground(tokenTextFaint)
	styleUserText  = lipgloss.NewStyle().Foreground(tokenUser)
	styleOKBase    = lipgloss.NewStyle().Foreground(tokenSuccess)
	styleErrBase   = lipgloss.NewStyle().Foreground(tokenClay)
	styleDimBase   = lipgloss.NewStyle().Foreground(tokenTextDim)
	styleClayBold  = lipgloss.NewStyle().Foreground(tokenClay).Bold(true)
)

func styleOK(s string) string {
	return styleOKBase.Render(s)
}

func styleErr(s string) string {
	return styleErrBase.Render(s)
}

func dim2(s string) string {
	return styleDimBase.Render(s)
}

// supportsEmojiFeather reports whether the terminal environment reliably
// supports the U+1FAB6 feather emoji (🪶). Pure and injectable for tests.
//
// Locale precedence follows POSIX: LC_ALL > LC_CTYPE > LANG. Absent or
// non-UTF-8 locales always return false. Known limited terminals (dumb, linux)
// and tmux sessions (which often carry stale wcwidth tables for Unicode 13)
// also fall back to the two-tone braille nib.
func supportsEmojiFeather(getenv func(string) string) bool {
	if getenv == nil {
		return false
	}
	term := strings.ToLower(strings.TrimSpace(getenv("TERM")))
	if term == "dumb" || term == "linux" {
		return false
	}
	if strings.TrimSpace(getenv("TMUX")) != "" {
		return false
	}
	locale := ""
	for _, k := range []string{"LC_ALL", "LC_CTYPE", "LANG"} {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			locale = v
			break
		}
	}
	lowerLoc := strings.ToLower(locale)
	if !strings.Contains(lowerLoc, "utf-8") && !strings.Contains(lowerLoc, "utf8") {
		return false
	}
	if getenv("WEZTERM_EXECUTABLE") != "" ||
		getenv("KITTY_WINDOW_ID") != "" ||
		getenv("GHOSTTY_RESOURCES_DIR") != "" {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(getenv("TERM_PROGRAM"))) {
	case "ghostty", "wezterm", "iterm.app", "apple_terminal", "vscode":
		return true
	}
	return false
}

// renderFeatherMark renders the brand mark: 🪶 on capable terminals, or the
// static two-tone 2-cell braille nib (⡠⣴) as the fallback.
func renderFeatherMark(emoji bool) string {
	if emoji {
		return emojiFeather
	}
	return styleState.Render("⡠") + styleSand.Render("⣴")
}

// renderNibProgress renders frame of the 2-cell calligraphic writing-nib
// animation with the left ink stroke in tokenAmber and the right vane in
// tokenSand.
func renderNibProgress(frame int) string {
	n := len(nibFrames)
	idx := frame % n
	if idx < 0 {
		idx += n
	}
	pair := nibFrames[idx]
	return styleState.Render(string(pair[0])) + styleSand.Render(string(pair[1]))
}
