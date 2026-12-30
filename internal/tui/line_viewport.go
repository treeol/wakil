package tui

import (
	"math"
	"strings"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
)

// lineViewport is a minimal line-slice-backed viewport compatible with the
// subset of github.com/charmbracelet/bubbles/viewport.Model used in this
// package. Unlike viewport.Model it does not truncate lines to its width;
// callers are responsible for wrapping content passed to it.
type lineViewport struct {
	Width             int
	Height            int
	KeyMap            viewport.KeyMap
	MouseWheelEnabled bool
	MouseWheelDelta   int
	YOffset           int

	lines []string
}

// newLineViewport returns a viewport with the given dimensions and the
// default keybindings and mouse-wheel behavior of viewport.New.
func newLineViewport(width, height int) lineViewport {
	return lineViewport{
		Width:             width,
		Height:            height,
		KeyMap:            viewport.DefaultKeyMap(),
		MouseWheelEnabled: true,
		MouseWheelDelta:   3,
	}
}

// clampInt returns v clamped to the inclusive range [lo, hi].
func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// SetContent sets the viewport's content, splitting content into lines.
func (m *lineViewport) SetContent(content string) {
	content = strings.ReplaceAll(content, "\r\n", "\n")
	m.lines = strings.Split(content, "\n")
	if m.YOffset > m.maxYOffset() {
		m.GotoBottom()
	}
}

// SetContentLines sets the viewport's content from pre-split lines. The
// caller retains ownership of lines and must not mutate it afterwards.
// An empty slice is stored as a single empty line, matching
// strings.Split("", "\n").
func (m *lineViewport) SetContentLines(lines []string) {
	if len(lines) == 0 {
		lines = []string{""}
	}
	m.lines = lines
	if m.YOffset > m.maxYOffset() {
		m.GotoBottom()
	}
}

// maxYOffset returns the largest valid YOffset for the current content.
func (m lineViewport) maxYOffset() int {
	return max(0, len(m.lines)-m.Height)
}

// AtTop reports whether the viewport is scrolled to the very top.
func (m lineViewport) AtTop() bool {
	return m.YOffset <= 0
}

// AtBottom reports whether the viewport is scrolled to (or past) the bottom.
func (m lineViewport) AtBottom() bool {
	return m.YOffset >= m.maxYOffset()
}

// PastBottom reports whether the viewport is scrolled beyond the last line.
func (m lineViewport) PastBottom() bool {
	return m.YOffset > m.maxYOffset()
}

// TotalLineCount returns the total number of lines in the content.
func (m lineViewport) TotalLineCount() int {
	return len(m.lines)
}

// VisibleLineCount returns the number of lines currently visible.
func (m lineViewport) VisibleLineCount() int {
	return len(m.visibleLines())
}

// ScrollPercent returns the amount scrolled as a float between 0 and 1.
func (m lineViewport) ScrollPercent() float64 {
	if m.Height >= len(m.lines) {
		return 1.0
	}
	offset := float64(m.YOffset)
	height := float64(m.Height)
	total := float64(len(m.lines))
	percent := offset / (total - height)
	return math.Max(0.0, math.Min(1.0, percent))
}

// SetYOffset sets the vertical scroll position, clamped to the valid range.
func (m *lineViewport) SetYOffset(n int) {
	m.YOffset = clampInt(n, 0, m.maxYOffset())
}

// visibleLines returns the slice of lines within the current view window,
// or nil when there is no content or no vertical space.
func (m lineViewport) visibleLines() []string {
	if len(m.lines) == 0 || m.Height <= 0 {
		return nil
	}
	top := max(0, m.YOffset)
	bottom := clampInt(m.YOffset+m.Height, top, len(m.lines))
	return m.lines[top:bottom]
}

// ViewDown moves the view down by one page height.
func (m *lineViewport) ViewDown() []string {
	if m.AtBottom() {
		return nil
	}
	m.SetYOffset(m.YOffset + m.Height)
	return m.visibleLines()
}

// ViewUp moves the view up by one page height.
func (m *lineViewport) ViewUp() []string {
	if m.AtTop() {
		return nil
	}
	m.SetYOffset(m.YOffset - m.Height)
	return m.visibleLines()
}

// HalfViewDown moves the view down by half a page height.
func (m *lineViewport) HalfViewDown() []string {
	if m.AtBottom() {
		return nil
	}
	m.SetYOffset(m.YOffset + m.Height/2)
	return m.visibleLines()
}

// HalfViewUp moves the view up by half a page height.
func (m *lineViewport) HalfViewUp() []string {
	if m.AtTop() {
		return nil
	}
	m.SetYOffset(m.YOffset - m.Height/2)
	return m.visibleLines()
}

// LineDown moves the view down by n lines.
func (m *lineViewport) LineDown(n int) []string {
	if m.AtBottom() || n == 0 || len(m.lines) == 0 {
		return nil
	}
	m.SetYOffset(m.YOffset + n)
	return m.visibleLines()
}

// LineUp moves the view up by n lines.
func (m *lineViewport) LineUp(n int) []string {
	if m.AtTop() || n == 0 || len(m.lines) == 0 {
		return nil
	}
	m.SetYOffset(m.YOffset - n)
	return m.visibleLines()
}

// GotoTop scrolls the view to the very top.
func (m *lineViewport) GotoTop() []string {
	if m.AtTop() {
		return nil
	}
	m.SetYOffset(0)
	return m.visibleLines()
}

// GotoBottom scrolls the view to the very bottom.
func (m *lineViewport) GotoBottom() []string {
	m.SetYOffset(m.maxYOffset())
	return m.visibleLines()
}

// Update handles key and mouse messages, scrolling the viewport as
// viewport.Model.Update does for the supported keybindings.
func (m lineViewport) Update(msg tea.Msg) (lineViewport, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyMsg:
		switch {
		case key.Matches(msg, m.KeyMap.PageDown):
			m.ViewDown()
		case key.Matches(msg, m.KeyMap.PageUp):
			m.ViewUp()
		case key.Matches(msg, m.KeyMap.HalfPageDown):
			m.HalfViewDown()
		case key.Matches(msg, m.KeyMap.HalfPageUp):
			m.HalfViewUp()
		case key.Matches(msg, m.KeyMap.Down):
			m.LineDown(1)
		case key.Matches(msg, m.KeyMap.Up):
			m.LineUp(1)
		}
	case tea.MouseMsg:
		if !m.MouseWheelEnabled || msg.Action != tea.MouseActionPress {
			break
		}
		switch msg.Button {
		case tea.MouseButtonWheelUp:
			m.LineUp(m.MouseWheelDelta)
		case tea.MouseButtonWheelDown:
			m.LineDown(m.MouseWheelDelta)
		}
	}
	return m, nil
}

// View renders the visible lines, padded with empty lines so the result
// always has exactly Height lines.
func (m lineViewport) View() string {
	if m.Height <= 0 {
		return ""
	}
	visible := m.visibleLines()

	size := m.Height - 1
	for _, line := range visible {
		size += len(line)
	}
	var builder strings.Builder
	builder.Grow(size)

	for i, line := range visible {
		if i > 0 {
			builder.WriteByte('\n')
		}
		builder.WriteString(line)
	}
	// Pad with newlines so the output has exactly m.Height lines:
	// len(visible) lines are already written (or one empty line when
	// visible is empty), and each additional '\n' adds one more line.
	written := len(visible)
	if written == 0 {
		written = 1
	}
	for range m.Height - written {
		builder.WriteByte('\n')
	}
	return builder.String()
}
