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
