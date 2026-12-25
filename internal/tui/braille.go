package tui

import (
	"math/bits"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// The field is a 4x4 grid stored in a uint16: bit y*brailleWidth+x
// holds the dot at (x, y). Columns 0-1 form the left Braille cell
// and columns 2-3 form the right cell, so the field renders as two
// Braille runes.
const (
	brailleWidth            = 4
	brailleHeight           = 4
	brailleCellWidth        = 2      // columns per Braille cell
	brailleLeftMask  uint16 = 0x3333 // x in 0..1
	brailleRightMask uint16 = 0xCCCC // x in 2..3
	brailleAllMask   uint16 = 0xFFFF
	brailleMinDots          = 4
	brailleMaxDots          = 9
)

// brailleDotBits maps local cell coordinates (x, y) to Braille dot
// bits. The bottom dots (0x40, 0x80) sit apart from the first three
// in Braille dot numbering.
var brailleDotBits = [brailleCellWidth][brailleHeight]uint16{
	{0x01, 0x02, 0x04, 0x40},
	{0x08, 0x10, 0x20, 0x80},
}

// brailleDotBit returns the Braille dot bit at local cell
// coordinates (x, y), for x in 0..1 and y in 0..3, or 0 out of range.
func brailleDotBit(x, y int) uint16 {
	if x < 0 || x >= brailleCellWidth || y < 0 || y >= brailleHeight {
		return 0
	}
	return brailleDotBits[x][y]
}

// brailleCellMaskForIndex returns the mask of the cell containing
// bit position i (y*brailleWidth+x).
func brailleCellMaskForIndex(i int) uint16 {
	if i%brailleWidth >= brailleCellWidth {
		return brailleRightMask
	}
	return brailleLeftMask
}

// brailleGridBit returns the grid bit for position (x, y).
func brailleGridBit(x, y int) uint16 {
	return 1 << uint(y*brailleWidth+x)
}

// gridToRunes converts a 4x4 grid into its left and right Braille
// runes, based at U+2800.
func gridToRunes(grid uint16) (rune, rune) {
	const brailleBase = 0x2800
	var left, right uint16
	for y := 0; y < brailleHeight; y++ {
		for localX := 0; localX < brailleCellWidth; localX++ {
			if grid&brailleGridBit(localX, y) != 0 {
				left |= brailleDotBit(localX, y)
			}
			if grid&brailleGridBit(brailleCellWidth+localX, y) != 0 {
				right |= brailleDotBit(localX, y)
			}
		}
	}
	return rune(brailleBase | left), rune(brailleBase | right)
}

// prng64 advances *state with splitmix64 and returns the next value.
// A nil state returns a fixed value without advancing anything.
func prng64(state *uint64) uint64 {
	if state == nil {
		return 0x9E3779B97F4A7C15
	}
	*state += 0x9E3779B97F4A7C15
	z := *state
	z = (z ^ (z >> 30)) * 0xBF58476D1CE4E5B9
	z = (z ^ (z >> 27)) * 0x94D049BB133111EB
	return z ^ (z >> 31)
}

// brailleBitIndices returns the bit positions (y*brailleWidth+x)
// within mask that are set in grid when wantSet is true, or clear
// when false.
func brailleBitIndices(grid, mask uint16, wantSet bool) []int {
	var indices []int
	for i := 0; i < brailleWidth*brailleHeight; i++ {
		bit := uint16(1 << uint(i))
		if mask&bit == 0 {
			continue
		}
		if (grid&bit != 0) == wantSet {
			indices = append(indices, i)
		}
	}
	return indices
}

// braillePick returns a random element of indices, which must be
// non-empty.
func braillePick(state *uint64, indices []int) int {
	return indices[prng64(state)%uint64(len(indices))]
}

// brailleAddRandom sets a random clear bit within mask, or returns
// grid unchanged when mask has no clear bit.
func brailleAddRandom(grid uint16, state *uint64, mask uint16) uint16 {
	empty := brailleBitIndices(grid, mask, false)
	if len(empty) == 0 {
		return grid
	}
	return grid | (1 << uint(braillePick(state, empty)))
}

// brailleRemoveRandom clears a random set bit. When preserveCells is
// true, it avoids clearing a cell's sole dot when another dot can be
// cleared instead.
func brailleRemoveRandom(grid uint16, state *uint64, preserveCells bool) uint16 {
	candidates := brailleBitIndices(grid, brailleAllMask, true)
	if len(candidates) == 0 {
		return grid
	}
	if preserveCells {
		var keep []int
		for _, i := range candidates {
			if bits.OnesCount16(grid&brailleCellMaskForIndex(i)) > 1 {
				keep = append(keep, i)
			}
		}
		if len(keep) > 0 {
			candidates = keep
		}
	}
	return grid &^ (1 << uint(braillePick(state, candidates)))
}

// brailleNormalize enforces the field invariants: at least one dot
// per cell and between brailleMinDots and brailleMaxDots dots total.
//
// Order matters. Blank cells are filled first, capping then avoids
// sole-cell dots, and raising the floor last can only add dots, so
// no invariant broken by an earlier step needs re-checking.
func brailleNormalize(grid uint16, state *uint64) uint16 {
	for _, cell := range []uint16{brailleLeftMask, brailleRightMask} {
		if grid&cell == 0 {
			if bits.OnesCount16(grid) >= brailleMaxDots {
				grid = brailleRemoveRandom(grid, state, true)
			}
			grid = brailleAddRandom(grid, state, cell)
		}
	}
	for bits.OnesCount16(grid) > brailleMaxDots {
		grid = brailleRemoveRandom(grid, state, true)
	}
	for bits.OnesCount16(grid) < brailleMinDots {
		grid = brailleAddRandom(grid, state, brailleAllMask)
	}
	return grid
}

// brailleMoveRandom moves a random dot to a random empty position in
// the same cell when one exists, else anywhere. Moving within a cell
// preserves the dot count and cell occupancy; the anywhere fallback
// only runs when the source cell is full, so it cannot blank a cell
// either.
func brailleMoveRandom(grid uint16, state *uint64) uint16 {
	active := brailleBitIndices(grid, brailleAllMask, true)
	if len(active) == 0 {
		return brailleAddRandom(grid, state, brailleAllMask)
	}
	from := braillePick(state, active)
	empty := brailleBitIndices(grid, brailleCellMaskForIndex(from), false)
	if len(empty) == 0 {
		empty = brailleBitIndices(grid, brailleAllMask, false)
	}
	if len(empty) == 0 {
		return grid
	}
	to := braillePick(state, empty)
	return (grid &^ (1 << uint(from))) | (1 << uint(to))
}

// stepBrailleGrid advances the field by one organic tick: 2-3 dots
// drift by dx, dy in -1..+1 (x wraps within 0..3, y clamps within
// 0..3), one dot randomly sparks or is extinguished, and the
// invariants are restored. The result always differs from grid.
func stepBrailleGrid(grid uint16, prngState *uint64) uint16 {
	state := prngState
	if state == nil {
		seed := 0x2545F4914F6CDD1D ^ uint64(grid)
		state = &seed
	}
	next := grid

	// Drift 2-3 distinct dots.
	if active := brailleBitIndices(next, brailleAllMask, true); len(active) > 0 {
		count := min(2+int(prng64(state)%2), len(active))
		// Partial Fisher-Yates shuffle picks the drifting dots.
		for i := 0; i < count; i++ {
			j := i + int(prng64(state)%uint64(len(active)-i))
			active[i], active[j] = active[j], active[i]
		}
		// Clear first so dots cannot drift into a vacated origin
		// and mask each other's movement.
		for _, from := range active[:count] {
			next &^= 1 << uint(from)
		}
		for _, from := range active[:count] {
			x, y := from%brailleWidth, from/brailleWidth
			dx := int(prng64(state)%3) - 1
			dy := int(prng64(state)%3) - 1
			nx := (x + dx + brailleWidth) % brailleWidth
			ny := max(0, min(brailleHeight-1, y+dy))
			next |= brailleGridBit(nx, ny)
		}
	}

	// Randomly spark or extinguish one dot.
	if prng64(state)%2 == 0 {
		next = brailleAddRandom(next, state, brailleAllMask)
	} else {
		next = brailleRemoveRandom(next, state, false)
	}
	next = brailleNormalize(next, state)

	// The steps above can occasionally undo each other. Moving one
	// dot preserves every invariant (see brailleMoveRandom), and a
	// normalized field with at most 9 dots always has a clear
	// position, so the move always changes the field.
	if next == grid {
		next = brailleMoveRandom(next, state)
	}
	return next
}

// renderBrailleField renders the two cells: the left cell in
// styleState (tokenAmber) and the right cell in styleSand
// (tokenSand) when active, or an idle sand pair otherwise.
func renderBrailleField(grid uint16, active bool) string {
	if !active {
		return styleSand.Render("⣀⣀")
	}
	left, right := gridToRunes(grid)
	return styleState.Render(string(left)) + styleSand.Render(string(right))
}

// defaultBrailleGrid returns a well-formed starting field: the
// central 2x2 block (0x0660), with dots in both cells.
func defaultBrailleGrid() uint16 {
	return 0x0660
}

// statusCapsuleWidth is the fixed visible width of the centered
// Braille meter capsule: Braille wings flank the centered status word
// so the whole capsule always occupies exactly this many columns.
const statusCapsuleWidth = 17

// brailleVerticalAnchorBit is the full-height vertical bar on the left
// column of cell 0: dots 1, 2, 3, 7 (0x01 | 0x02 | 0x04 | 0x40). Cell 0
// always carries these dots, anchoring the capsule's left edge.
const brailleVerticalAnchorBit uint16 = 0x47

// brailleCapsuleSubColumnBits maps a sub-column side (0 = left,
// 1 = right) to its four Braille dot bits, top to bottom.
var brailleCapsuleSubColumnBits = [2][brailleHeight]uint16{
	{0x01, 0x02, 0x04, 0x40},
	{0x08, 0x10, 0x20, 0x80},
}

// brailleCapsuleLatticeBits is the subtle background lattice shown in
// unfilled and idle cells: dots 3 and 6 (0x04 | 0x20, ⣀).
const brailleCapsuleLatticeBits uint16 = 0x24

var (
	// styleBrailleCool is the cool cyan/teal used for the
	// input/context/prefill/execution kinds.
	styleBrailleCool = lipgloss.NewStyle().Foreground(lipgloss.Color("39"))
	// styleBrailleAmber is the warm amber used for the output kind.
	styleBrailleAmber = lipgloss.NewStyle().Foreground(tokenAmber)
	// styleBrailleDim is the dim lattice background for unfilled and
	// idle cells.
	styleBrailleDim = lipgloss.NewStyle().Foreground(lipgloss.Color("237"))
)

// capsuleKind classifies the meter by its state word first (so
// "executing" stays cool even while the agent state is streaming),
// then by agent state.
type capsuleKind int

const (
	capsuleIdle capsuleKind = iota
	capsuleCool
	capsuleAmber
)

func capsuleKindFor(word string, state agentState, rotating bool) capsuleKind {
	// Prefix matching on the original word keeps classification stable
	// for labels that are later truncated to 11 columns (e.g.
	// "awaiting input", "executing …").
	lowered := strings.ToLower(strings.TrimSpace(word))
	hasPrefix := func(prefixes ...string) bool {
		for _, prefix := range prefixes {
			if strings.HasPrefix(lowered, prefix) {
				return true
			}
		}
		return false
	}
	switch {
	case hasPrefix("idle", "awaiting", "ready"):
		if rotating {
			return capsuleCool
		}
		return capsuleIdle
	case hasPrefix("streaming", "stream", "output",
		"generating", "responding", "writing"):
		return capsuleAmber
	case hasPrefix("thinking", "think", "reasoning",
		"executing", "execution", "execut",
		"waiting", "confirming", "confirm",
		"compacting", "compact", "rotating",
		"input", "context", "prefill"):
		return capsuleCool
	}
	if rotating {
		return capsuleCool
	}
	switch state {
	case stateIdle:
		return capsuleIdle
	case stateStreaming:
		return capsuleAmber
	default:
		return capsuleCool
	}
}

// brailleCapsuleLatticeSubColumn returns the lattice dot bits for one
// sub-column side (dot 3 on the left, dot 6 on the right).
func brailleCapsuleLatticeSubColumn(side int) uint16 {
	return brailleCapsuleSubColumnBits[side][2]
}

// brailleCapsuleFullSubColumn returns all four dot bits of a sub-column.
func brailleCapsuleFullSubColumn(side int) uint16 {
	var dots uint16
	for _, dot := range brailleCapsuleSubColumnBits[side] {
		dots |= dot
	}
	return dots
}

// brailleCapsuleOrganicSubColumn derives organic dot bits for the
// active front sub-column from the 4x4 brailleGrid: column col of the
// grid (col cycles 0..3 as the front advances) maps onto this
// sub-column's side. An empty grid column falls back to the lattice
// dot so the front is never blank.
func brailleCapsuleOrganicSubColumn(grid uint16, col, side int) uint16 {
	var dots uint16
	for y := 0; y < brailleHeight; y++ {
		if grid&brailleGridBit(col, y) != 0 {
			dots |= brailleDotBit(side, y)
		}
	}
	if dots == 0 {
		dots = brailleCapsuleLatticeSubColumn(side)
	}
	return dots
}

// renderBrailleCapsule renders the 17-cell centered Braille meter
// capsule: left Braille wing, centered status word, right Braille wing.
//
// The word is truncated to 11 visible columns; the remaining cells
// split into a left wing of (total+1)/2 cells and a right wing with
// the rest. Sub-columns fill left to right: cool cyan (39) for
// input/execution kinds, warm amber for output, while unfilled
// sub-columns (and every cell at idle) keep the dim 0x24 lattice.
// Cell 0's left sub-column always carries brailleVerticalAnchorBit,
// and every wing rune is a non-empty Braille pattern in
// U+2800..U+28FF. The result is exactly statusCapsuleWidth columns.
func renderBrailleCapsule(
	word string,
	state agentState,
	rotating bool,
	dotPhase int,
	brailleGrid uint16,
	tps float64,
) string {
	// Classify on the original word so truncation cannot change kind
	// (e.g. "awaiting input" truncates to "awaiting in").
	kind := capsuleKindFor(word, state, rotating)

	truncated := word
	if ansi.StringWidth(truncated) > 11 {
		truncated = ansi.Truncate(truncated, 11, "")
	}
	wLen := ansi.StringWidth(truncated)

	brailleTotal := statusCapsuleWidth - (wLen + 2)
	leftCells := (brailleTotal + 1) / 2
	rightCells := brailleTotal - leftCells
	totalCells := leftCells + rightCells
	subColumns := 2 * totalCells

	// Active fill length in sub-columns, sweeping 0..subColumns and
	// wrapping at subColumns+1 so the front (at index fill) shimmers
	// with organic bits before the meter resets.
	fill := 0
	if kind != capsuleIdle {
		period := subColumns + 1
		phase := dotPhase
		if kind == capsuleAmber && tps > 0 {
			phase += int(tps)
		}
		fill = ((phase % period) + period) % period
	}

	// cellDots returns the Braille dot mask for wing cell idx.
	cellDots := func(idx int) uint16 {
		var dots uint16
		for side := 0; side < 2; side++ {
			sub := 2*idx + side
			var subDots uint16
			switch {
			case kind == capsuleIdle:
				subDots = brailleCapsuleLatticeSubColumn(side)
			case sub < fill:
				subDots = brailleCapsuleFullSubColumn(side)
			case sub == fill:
				subDots = brailleCapsuleOrganicSubColumn(
					brailleGrid, sub%brailleWidth, side)
			default:
				subDots = brailleCapsuleLatticeSubColumn(side)
			}
			if sub == 0 {
				subDots |= brailleVerticalAnchorBit
			}
			dots |= subDots
		}
		if dots == 0 {
			dots = brailleCapsuleLatticeBits
		}
		return dots
	}

	// cellActive reports whether any sub-column of wing cell idx is
	// filled or is the active front.
	cellActive := func(idx int) bool {
		return kind != capsuleIdle && 2*idx <= fill
	}

	activeStyle := styleBrailleCool
	if kind == capsuleAmber {
		activeStyle = styleBrailleAmber
	}

	renderWing := func(start, count int) string {
		var sb strings.Builder
		for i := 0; i < count; i++ {
			idx := start + i
			r := rune(0x2800 | cellDots(idx))
			style := styleBrailleDim
			if cellActive(idx) {
				style = activeStyle
			}
			sb.WriteString(style.Render(string(r)))
		}
		return sb.String()
	}
	leftBraille := renderWing(0, leftCells)
	rightBraille := renderWing(leftCells, rightCells)

	label := " " + truncated + " "
	var styledWord string
	switch kind {
	case capsuleIdle:
		styledWord = styleDimBase.Render(label)
	default:
		// Active kinds (cool meter fill and amber output alike) keep the
		// centered label in the amber state style.
		styledWord = styleState.Render(label)
	}

	return leftBraille + styledWord + rightBraille
}
