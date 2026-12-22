package tui

import (
	"os"
	"path/filepath"
	"regexp"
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
// Set WAKIL_ASCII_LOGO=1 (or true/yes) to force the two-tone braille nib.
// Locale precedence follows POSIX: LC_ALL > LC_CTYPE > LANG. Absent or
// non-UTF-8 locales always return false, as do dumb/linux TERM values.
// Modern UTF-8 terminals — including GNOME Terminal/VTE, Windows Terminal,
// Kitty, WezTerm, Ghostty, iTerm2, VS Code, truecolor sessions, and desktop
// tmux sessions — return true (even when TERM is unset, e.g. native Windows
// Terminal).
func supportsEmojiFeather(getenv func(string) string) bool {
	if getenv == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(getenv("WAKIL_ASCII_LOGO"))) {
	case "1", "true", "yes":
		return false
	}
	term := strings.ToLower(strings.TrimSpace(getenv("TERM")))
	if term == "dumb" || term == "linux" {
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
	switch strings.ToLower(strings.TrimSpace(getenv("COLORTERM"))) {
	case "truecolor", "24bit":
		return true
	}
	if strings.TrimSpace(getenv("VTE_VERSION")) != "" ||
		strings.TrimSpace(getenv("GNOME_TERMINAL_SCREEN")) != "" ||
		strings.TrimSpace(getenv("WT_SESSION")) != "" ||
		strings.TrimSpace(getenv("WEZTERM_EXECUTABLE")) != "" ||
		strings.TrimSpace(getenv("KITTY_WINDOW_ID")) != "" ||
		strings.TrimSpace(getenv("GHOSTTY_RESOURCES_DIR")) != "" {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(getenv("TERM_PROGRAM"))) {
	case "ghostty", "wezterm", "iterm.app", "apple_terminal", "vscode":
		return true
	}
	hasDesktop := strings.TrimSpace(getenv("COLORTERM")) != "" ||
		strings.TrimSpace(getenv("VTE_VERSION")) != "" ||
		strings.TrimSpace(getenv("WAYLAND_DISPLAY")) != "" ||
		strings.TrimSpace(getenv("DISPLAY")) != ""
	if hasDesktop {
		for _, tok := range []string{"kitty", "ghostty", "wezterm", "alacritty", "foot", "xterm-256color", "tmux-256color", "screen-256color"} {
			if strings.Contains(term, tok) {
				return true
			}
		}
	}
	return false
}

// renderFeatherMark renders the brand mark: 🪶 on capable terminals, or the
// static two-tone 2-cell braille nib (⡠⣴) as the fallback.
func renderFeatherMark(emoji bool) string {
	if emoji {
		return emojiFeather
	}
	return renderIdleNib(false)
}

// renderIdleNib renders the static 2-cell two-tone braille nib used when idle
// or awaiting confirmation in simple mode. Confirming shifts the ink stroke
// to clay and the vane to amber so the paused gate stays distinct at a glance.
func renderIdleNib(confirm bool) string {
	if confirm {
		return styleErrBase.Render("⡠") + styleState.Render("⣴")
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

// pseudoVersionRe matches Go module pseudo-versions like
// "v0.8.36-0.20261222101850-839c33bbc454" or "...+dirty".
var pseudoVersionRe = regexp.MustCompile(`^(v[0-9]+\.[0-9]+\.[0-9]+)-[0-9]+\.[0-9]{14}-([0-9a-f]{7})[0-9a-f]*(\+dirty)?$`)

// shortBuildVersion condenses Go pseudo-versions for the compact top header
// (e.g. "v0.8.36-0.20261222101850-839c33bbc454+dirty" -> "v0.8.36-839c33b*"),
// leaving clean release tags like "v0.8.35" and "dev" untouched.
func shortBuildVersion(ver string) string {
	if m := pseudoVersionRe.FindStringSubmatch(ver); m != nil {
		out := m[1] + "-" + m[2]
		if m[3] != "" {
			out += "*"
		}
		return out
	}
	return ver
}

// shortCwdLabel returns at most the last two path components of cwd for the
// quiet top header (e.g. "/home/valon/Coding/wakil" -> "Coding/wakil").
func shortCwdLabel(cwd string) string {
	cleaned := strings.TrimSpace(cwd)
	if cleaned == "" {
		return ""
	}
	cleaned = filepath.Clean(cleaned)
	if cleaned == "/" || cleaned == "." {
		return cleaned
	}
	base := filepath.Base(cleaned)
	parent := filepath.Base(filepath.Dir(cleaned))
	if parent == "" || parent == "/" || parent == "." {
		return base
	}
	return parent + "/" + base
}

// shortenHomePath replaces the current user's $HOME prefix with "~/" for
// compact display in the Ctrl+O / F2 info drawer.
func shortenHomePath(p string) string {
	if p == "" {
		return ""
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" || home == "/" {
		return p
	}
	home = filepath.Clean(home)
	cleaned := filepath.Clean(p)
	if cleaned == home {
		return "~"
	}
	if strings.HasPrefix(cleaned, home+string(filepath.Separator)) {
		return "~/" + cleaned[len(home)+1:]
	}
	return p
}
