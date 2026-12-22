package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"
)

// themeTokenCase pairs a Concept C semantic token name with its color so
// failures identify the token that regressed.
type themeTokenCase struct {
	name  string
	color lipgloss.Color
}

// conceptCTokens lists every Concept C semantic token defined in theme.go.
func conceptCTokens() []themeTokenCase {
	return []themeTokenCase{
		{name: "tokenHairline", color: tokenHairline},
		{name: "tokenSand", color: tokenSand},
		{name: "tokenAmber", color: tokenAmber},
		{name: "tokenPaper", color: tokenPaper},
		{name: "tokenTextDim", color: tokenTextDim},
		{name: "tokenTextFaint", color: tokenTextFaint},
		{name: "tokenSuccess", color: tokenSuccess},
		{name: "tokenClay", color: tokenClay},
		{name: "tokenUser", color: tokenUser},
	}
}

func TestThemeTokensNonEmpty(t *testing.T) {
	for _, tok := range conceptCTokens() {
		t.Run(tok.name, func(t *testing.T) {
			if strings.TrimSpace(string(tok.color)) == "" {
				t.Errorf("%s = %q, want a non-empty color", tok.name, string(tok.color))
			}
		})
	}
}

func TestThemeStyleHelpersRenderNonEmpty(t *testing.T) {
	forceColors(t)

	cases := []struct {
		name string
		fn   func(string) string
	}{
		{name: "styleOK", fn: styleOK},
		{name: "styleErr", fn: styleErr},
		{name: "dim2", fn: dim2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const input = "styled"
			got := tc.fn(input)
			if got == "" {
				t.Fatalf("%s(%q) rendered empty output", tc.name, input)
			}
			if !strings.Contains(got, input) {
				t.Errorf("%s(%q) = %q, want output containing the input text", tc.name, input, got)
			}
			if !strings.Contains(got, "\x1b[") {
				t.Errorf("%s(%q) = %q, want styled output containing an ANSI escape", tc.name, input, got)
			}
		})
	}
}

func TestThemeTokensDegradeToANSI256(t *testing.T) {
	profile := termenv.ANSI256

	// Direct termenv conversion: each hex token must degrade to a non-empty
	// ANSI-256 color.
	for _, tok := range conceptCTokens() {
		t.Run(tok.name, func(t *testing.T) {
			converted := profile.Color(string(tok.color))
			if converted == nil {
				t.Fatalf("%s (%q) converted to nil under %s", tok.name, string(tok.color), profile.Name())
			}
			ansi256Color, ok := converted.(termenv.ANSI256Color)
			if !ok {
				t.Errorf("%s (%q) converted to %T under %s, want termenv.ANSI256Color",
					tok.name, string(tok.color), converted, profile.Name())
			} else if s := ansi256Color.String(); strings.TrimSpace(s) == "" {
				t.Errorf("%s (%q) degraded to an empty ANSI-256 string", tok.name, string(tok.color))
			}
			if seq := converted.Sequence(false); !strings.HasPrefix(seq, "38;5;") {
				t.Errorf("%s (%q) degraded to foreground sequence %q, want a 38;5; ANSI-256 sequence",
					tok.name, string(tok.color), seq)
			}
		})
	}

	// End to end through lipgloss: rendering with each token under the
	// ANSI-256 profile must still produce a 256-color escape.
	forceColors(t)
	for _, tok := range conceptCTokens() {
		t.Run(tok.name+"/lipgloss", func(t *testing.T) {
			got := lipgloss.NewStyle().Foreground(tok.color).Render("x")
			if got == "" {
				t.Fatalf("%s rendered empty output under ANSI256", tok.name)
			}
			if !strings.Contains(got, "\x1b[38;5;") {
				t.Errorf("%s rendered %q under ANSI256, want a 38;5; ANSI-256 escape", tok.name, got)
			}
		})
	}
}

func TestSupportsEmojiFeather(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want bool
	}{
		{
			name: "ghostty utf8",
			env:  map[string]string{"LANG": "en_US.UTF-8", "TERM_PROGRAM": "ghostty", "TERM": "xterm-ghostty"},
			want: true,
		},
		{
			name: "kitty env utf8",
			env:  map[string]string{"LC_CTYPE": "C.UTF-8", "KITTY_WINDOW_ID": "1", "TERM": "xterm-kitty"},
			want: true,
		},
		{
			name: "wezterm env utf8",
			env:  map[string]string{"LANG": "de_DE.utf8", "WEZTERM_EXECUTABLE": "/usr/bin/wezterm"},
			want: true,
		},
		{
			name: "iterm utf8",
			env:  map[string]string{"LANG": "en_US.UTF-8", "TERM_PROGRAM": "iTerm.app"},
			want: true,
		},
		{
			name: "vscode utf8",
			env:  map[string]string{"LANG": "en_US.UTF-8", "TERM_PROGRAM": "vscode"},
			want: true,
		},
		{
			name: "tmux with ghostty utf8 allowed",
			env:  map[string]string{"LANG": "en_US.UTF-8", "TERM_PROGRAM": "ghostty", "TMUX": "/tmp/tmux-1000/default,1,0"},
			want: true,
		},
		{
			name: "gnome terminal vte utf8",
			env:  map[string]string{"LANG": "en_US.UTF-8", "TERM": "xterm-256color", "VTE_VERSION": "7600"},
			want: true,
		},
		{
			name: "tmux with truecolor utf8 allowed",
			env:  map[string]string{"LANG": "en_US.UTF-8", "COLORTERM": "truecolor", "TERM": "tmux-256color", "TMUX": "/tmp/tmux-1000/default,123,0"},
			want: true,
		},
		{
			name: "windows terminal utf8",
			env:  map[string]string{"LANG": "en_US.UTF-8", "WT_SESSION": "abc-123"},
			want: true,
		},
		{
			name: "WAKIL_ASCII_LOGO opt-out",
			env:  map[string]string{"LANG": "en_US.UTF-8", "TERM_PROGRAM": "ghostty", "WAKIL_ASCII_LOGO": "1"},
			want: false,
		},
		{
			name: "term dumb excluded",
			env:  map[string]string{"LANG": "en_US.UTF-8", "TERM_PROGRAM": "ghostty", "TERM": "dumb"},
			want: false,
		},
		{
			name: "term linux excluded",
			env:  map[string]string{"LANG": "en_US.UTF-8", "GHOSTTY_RESOURCES_DIR": "/x", "TERM": "linux"},
			want: false,
		},
		{
			name: "LC_ALL C overrides LANG utf8",
			env:  map[string]string{"LC_ALL": "C", "LANG": "en_US.UTF-8", "TERM_PROGRAM": "ghostty"},
			want: false,
		},
		{
			name: "POSIX locale excluded",
			env:  map[string]string{"LANG": "POSIX", "TERM_PROGRAM": "vscode"},
			want: false,
		},
		{
			name: "COLORTERM truecolor enables emoji",
			env:  map[string]string{"LANG": "en_US.UTF-8", "COLORTERM": "truecolor", "TERM": "xterm-256color"},
			want: true,
		},
		{
			name: "empty env",
			env:  map[string]string{},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := supportsEmojiFeather(func(k string) string { return tc.env[k] })
			if got != tc.want {
				t.Errorf("supportsEmojiFeather(%v) = %v, want %v", tc.env, got, tc.want)
			}
		})
	}
}

func TestRenderFeatherMarkAndNibProgress(t *testing.T) {
	forceColors(t)

	if got := renderFeatherMark(true); got != emojiFeather {
		t.Errorf("renderFeatherMark(true) = %q, want %q", got, emojiFeather)
	}
	fallback := renderFeatherMark(false)
	if w := lipgloss.Width(fallback); w != 2 {
		t.Errorf("renderFeatherMark(false) width = %d, want 2 (%q)", w, fallback)
	}

	seen := make(map[string]bool)
	for f := 0; f < len(nibFrames); f++ {
		s := renderNibProgress(f)
		if w := lipgloss.Width(s); w != 2 {
			t.Errorf("renderNibProgress(%d) width = %d, want 2 (%q)", f, w, s)
		}
		seen[s] = true
	}
	if len(seen) != len(nibFrames) {
		t.Errorf("renderNibProgress produced %d distinct frames, want %d", len(seen), len(nibFrames))
	}
	// Wraparound check including negative frame.
	if renderNibProgress(len(nibFrames)) != renderNibProgress(0) {
		t.Errorf("renderNibProgress(%d) did not wrap to frame 0", len(nibFrames))
	}
	if renderNibProgress(-1) != renderNibProgress(len(nibFrames)-1) {
		t.Errorf("renderNibProgress(-1) did not wrap to last frame")
	}
}

func TestRenderStatusIndicatorConstantWidth(t *testing.T) {
	forceColors(t)
	cases := []struct {
		name  string
		state agentState
		phase int
		pulse bool
	}{
		{"idle", stateIdle, 0, false},
		{"confirm", stateConfirm, 0, false},
		{"streaming-0", stateStreaming, 0, false},
		{"streaming-3", stateStreaming, 3, false},
		{"waiting", stateWaiting, 2, false},
		{"rotating", stateIdle, 4, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := renderStatusIndicator(tc.state, tc.phase, tc.pulse)
			if w := lipgloss.Width(got); w != 2 {
				t.Errorf("renderStatusIndicator(%v, %d, %v) width = %d, want 2 (%q)",
					tc.state, tc.phase, tc.pulse, w, got)
			}
		})
	}
}
