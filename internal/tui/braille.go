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

// brailleActionHue identifies the action color captured when a Braille
// cell first ignites. A cell retains its original birth hue as it gradually
// dims and sheds dots to rest (never abruptly recoloring in place).
type brailleActionHue uint8

const (
	hueNone      brailleActionHue = iota
	hueThinking                   // cool cyan / sky-blue
	hueStreaming                  // warm amber / gold
	hueExecuting                  // crisp emerald / mint-teal
	hueWaiting                    // soft sand / warm yellow
)

// brailleCellState tracks the birth-color and phosphor decay energy of a
// single cell in the 17-cell capsule.
type brailleCellState struct {
	dots   uint8            // active Braille dot mask 0x01..0xFF
	hue    brailleActionHue // action color at ignition
	energy uint8            // 0 = resting lattice; 1..4 = brightness
}

// brailleCapsuleState holds the phosphor spark field across the 17 cells.
type brailleCapsuleState [statusCapsuleWidth]brailleCellState

// brailleHueRamp maps an action hue and energy level (1..4) to its lipgloss.Style.
func brailleHueStyle(hue brailleActionHue, energy uint8) lipgloss.Style {
	if energy == 0 {
		return styleBrailleDim
	}
	switch hue {
	case hueThinking:
		// Cool cyan / sky-blue ramp: bright -> medium -> deep -> dark muted
		switch energy {
		case 4:
			return lipgloss.NewStyle().Foreground(lipgloss.Color("51"))
		case 3:
			return lipgloss.NewStyle().Foreground(lipgloss.Color("39"))
		case 2:
			return lipgloss.NewStyle().Foreground(lipgloss.Color("31"))
		default:
			return lipgloss.NewStyle().Foreground(lipgloss.Color("24"))
		}
	case hueStreaming:
		// Warm amber / gold ramp: bright gold -> warm amber -> deep burnt orange -> dark warm
		switch energy {
		case 4:
			return lipgloss.NewStyle().Foreground(lipgloss.Color("220"))
		case 3:
			return lipgloss.NewStyle().Foreground(tokenAmber)
		case 2:
			return lipgloss.NewStyle().Foreground(lipgloss.Color("172"))
		default:
			return lipgloss.NewStyle().Foreground(lipgloss.Color("130"))
		}
	case hueExecuting:
		// Crisp emerald / mint-teal ramp
		switch energy {
		case 4:
			return lipgloss.NewStyle().Foreground(lipgloss.Color("48"))
		case 3:
			return lipgloss.NewStyle().Foreground(lipgloss.Color("35"))
		case 2:
			return lipgloss.NewStyle().Foreground(lipgloss.Color("29"))
		default:
			return lipgloss.NewStyle().Foreground(lipgloss.Color("23"))
		}
	case hueWaiting:
		// Soft sand / warm yellow ramp
		switch energy {
		case 4:
			return lipgloss.NewStyle().Foreground(lipgloss.Color("228"))
		case 3:
			return lipgloss.NewStyle().Foreground(tokenSand)
		case 2:
			return lipgloss.NewStyle().Foreground(lipgloss.Color("137"))
		default:
			return lipgloss.NewStyle().Foreground(lipgloss.Color("94"))
		}
	default:
		return styleBrailleDim
	}
}

// hasActiveEnergy reports whether any cell in the capsule has phosphor energy > 0.
func (cs *brailleCapsuleState) hasActiveEnergy() bool {
	if cs == nil {
		return false
	}
	for i := 0; i < len(cs); i++ {
		if cs[i].energy > 0 {
			return true
		}
	}
	return false
}

// actionHueFor returns the current action hue based on status word and agentState.
func actionHueFor(word string, state agentState, rotating bool) brailleActionHue {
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
			return hueWaiting
		}
		return hueNone
	case hasPrefix("streaming", "stream", "output", "generating", "responding", "writing"):
		return hueStreaming
	case hasPrefix("executing", "execution", "execut"):
		return hueExecuting
	case hasPrefix("thinking", "think", "reasoning", "input", "context", "prefill"):
		return hueThinking
	case hasPrefix("waiting", "confirming", "confirm", "compacting", "compact", "rotating"):
		return hueWaiting
	}
	if rotating {
		return hueWaiting
	}
	switch state {
	case stateIdle:
		return hueNone
	case stateStreaming:
		return hueStreaming
	default:
		return hueThinking
	}
}

// randomSparkDots generates an organic random 3..6-dot Braille mask.
func randomSparkDots(prng *uint64) uint8 {
	var m uint8
	target := 3 + int(prng64(prng)%4) // 3..6 dots
	for bits.OnesCount8(m) < target {
		bit := uint8(1) << (prng64(prng) % 8)
		m |= bit
	}
	return m
}

// stepBrailleCapsule steps the phosphor decay physics:
// 1. Decays existing energized cells, keeping their original birth hue!
// 2. Ignites new random sparks across left and right wings when active.
// 3. Occasionally drifts dots into adjacent cells.
func stepBrailleCapsule(cs *brailleCapsuleState, prng *uint64, currentHue brailleActionHue, tps float64) {
	if cs == nil {
		return
	}
	state := prng
	if state == nil {
		seed := uint64(0x2545F4914F6CDD1D)
		state = &seed
	}

	// 1. Decay existing energized cells (preserving their original birth hue!)
	for i := 0; i < len(cs); i++ {
		cell := &cs[i]
		if cell.energy > 0 {
			// Stochastic or steady decay: decrement energy
			cell.energy--
			if cell.energy == 0 {
				cell.hue = hueNone
				cell.dots = uint8(brailleCapsuleLatticeBits)
			} else {
				// Randomly clear 1-2 bits as energy drops, keeping at least 2 dots
				if bits.OnesCount8(cell.dots) > 2 && prng64(state)%2 == 0 {
					for tries := 0; tries < 4; tries++ {
						bit := uint8(1) << (prng64(state) % 8)
						if cell.dots&bit != 0 && bits.OnesCount8(cell.dots&^bit) >= 2 {
							cell.dots &^= bit
							break
						}
					}
				}
			}
		} else {
			cell.dots = uint8(brailleCapsuleLatticeBits)
			cell.hue = hueNone
		}
	}

	// 2. Ignite new sparks if an action is active
	if currentHue != hueNone {
		sparks := 1 + int(prng64(state)%2) // 1-2 sparks
		if currentHue == hueStreaming && tps > 30 {
			sparks++
		}
		for s := 0; s < sparks; s++ {
			// Pick random index across capsule
			targetIdx := int(prng64(state) % uint64(len(cs)))
			// Prefer cells with energy <= 1 so older sparks fade naturally
			if cs[targetIdx].energy > 1 && prng64(state)%3 != 0 {
				for retry := 0; retry < 3; retry++ {
					candidate := int(prng64(state) % uint64(len(cs)))
					if cs[candidate].energy <= 1 {
						targetIdx = candidate
						break
					}
				}
			}
			cell := &cs[targetIdx]
			cell.hue = currentHue
			cell.energy = 4
			cell.dots = randomSparkDots(state)
		}

		// 3. Occasionally drift spark dots into a neighbor
		if prng64(state)%4 == 0 {
			src := int(prng64(state) % uint64(len(cs)))
			if cs[src].energy > 1 {
				dir := -1
				if prng64(state)%2 == 0 {
					dir = 1
				}
				dst := src + dir
				if dst >= 0 && dst < len(cs) && cs[dst].energy < cs[src].energy {
					cs[dst].hue = cs[src].hue
					cs[dst].energy = cs[src].energy - 1
					cs[dst].dots = cs[src].dots
				}
			}
		}
	}
}

// renderBrailleCapsule renders the 17-cell centered Braille meter capsule:
// left Braille wing, centered status word, right Braille wing.
// Each cell renders according to its stored phosphor energy and birth hue.
func renderBrailleCapsule(
	word string,
	state agentState,
	rotating bool,
	cs *brailleCapsuleState,
) string {
	truncated := word
	if ansi.StringWidth(truncated) > 11 {
		truncated = ansi.Truncate(truncated, 11, "")
	}
	wLen := ansi.StringWidth(truncated)

	brailleTotal := statusCapsuleWidth - (wLen + 2)
	leftCells := (brailleTotal + 1) / 2
	rightCells := brailleTotal - leftCells

	renderCell := func(idx int) string {
		dots := uint16(brailleCapsuleLatticeBits)
		style := styleBrailleDim
		if cs != nil && idx < len(cs) {
			cell := cs[idx]
			if cell.dots != 0 {
				dots = uint16(cell.dots)
			}
			if cell.energy > 0 {
				style = brailleHueStyle(cell.hue, cell.energy)
			}
		}
		// Cell 0 always carries the full-height vertical anchor
		if idx == 0 {
			dots |= brailleVerticalAnchorBit
		}
		r := rune(0x2800 | dots)
		return style.Render(string(r))
	}

	var leftBraille strings.Builder
	for i := 0; i < leftCells; i++ {
		leftBraille.WriteString(renderCell(i))
	}

	var rightBraille strings.Builder
	for i := 0; i < rightCells; i++ {
		rightBraille.WriteString(renderCell(leftCells + i))
	}

	label := " " + truncated + " "
	var styledWord string
	active := state != stateIdle || rotating || (cs != nil && cs.hasActiveEnergy())
	if !active {
		styledWord = styleDimBase.Render(label)
	} else {
		styledWord = styleState.Render(label)
	}

	return leftBraille.String() + styledWord + rightBraille.String()
}
