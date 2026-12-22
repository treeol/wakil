package tui

import (
	"time"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
)

const (
	streamPaceInterval       = 30 * time.Millisecond
	streamPaceBaseRunes      = 6
	streamPaceScaleThreshold = 60
	streamPaceScaleDiv       = 10
)

type streamPaceTickMsg struct {
	seq uint64
}

type streamPacerState struct {
	buf   []byte
	rpos  int
	armed bool
	seq   uint64
}

// streamPacer holds its state behind a pointer so that value copies share
// the same pending text, arming flag, and tick sequence.
type streamPacer struct {
	s *streamPacerState
}

func newStreamPacer() streamPacer {
	return streamPacer{s: &streamPacerState{}}
}

func (p *streamPacer) ensure() *streamPacerState {
	if p.s == nil {
		p.s = &streamPacerState{}
	}
	return p.s
}

func (p streamPacer) pendingLen() int {
	if p.s == nil || p.s.rpos < 0 || p.s.rpos >= len(p.s.buf) {
		return 0
	}
	return len(p.s.buf) - p.s.rpos
}

func (p streamPacer) armed() bool {
	return p.s != nil && p.s.armed
}

func (p *streamPacer) enqueue(text string) {
	if text == "" {
		return
	}
	state := p.ensure()
	state.buf = append(state.buf, text...)
}

func (p *streamPacer) compact() {
	if p.s == nil {
		return
	}
	state := p.s
	if state.rpos <= 0 {
		state.rpos = 0
		return
	}
	if state.rpos >= len(state.buf) {
		state.buf = state.buf[:0]
		state.rpos = 0
		return
	}
	copy(state.buf, state.buf[state.rpos:])
	state.buf = state.buf[:len(state.buf)-state.rpos]
	state.rpos = 0
}

// hasEmitReady reports whether the pending bytes start with a complete rune
// that can be emitted now. A lone trailing '\r' is held back because the
// following byte, once it arrives, may complete a "\r\n" pair.
func (p streamPacer) hasEmitReady() bool {
	if p.s == nil || p.s.rpos < 0 || p.s.rpos >= len(p.s.buf) {
		return false
	}
	pending := p.s.buf[p.s.rpos:]
	if !utf8.FullRune(pending) {
		return false
	}
	firstRune, firstRuneSize := utf8.DecodeRune(pending)
	return !(firstRune == '\r' && firstRuneSize == len(pending))
}

func (p *streamPacer) step() (chunk string, hasMore bool) {
	state := p.ensure()
	if state.rpos < 0 || state.rpos > len(state.buf) {
		return "", false
	}
	pending := state.buf[state.rpos:]
	if len(pending) == 0 {
		return "", false
	}

	targetRunes := streamPaceBaseRunes
	if pendingRunes := utf8.RuneCount(pending); pendingRunes > streamPaceScaleThreshold {
		if scaledRunes := pendingRunes / streamPaceScaleDiv; scaledRunes > targetRunes {
			targetRunes = scaledRunes
		}
	}

	emittedBytes := 0
	emittedRunes := 0
	for emittedRunes < targetRunes && emittedBytes < len(pending) {
		if !utf8.FullRune(pending[emittedBytes:]) {
			break
		}
		currentRune, runeSize := utf8.DecodeRune(pending[emittedBytes:])
		if currentRune == '\r' {
			if emittedBytes+runeSize == len(pending) {
				break
			}
			if pending[emittedBytes+runeSize] == '\n' {
				runeSize++ // "\r\n" is emitted as a single unit.
			}
		}
		emittedBytes += runeSize
		emittedRunes++
	}
	if emittedBytes == 0 {
		return "", false
	}
	chunk = string(pending[:emittedBytes])
	state.rpos += emittedBytes
	p.compact()
	return chunk, p.hasEmitReady()
}

func (p *streamPacer) drainAll() string {
	state := p.ensure()
	remaining := ""
	if state.rpos >= 0 && state.rpos <= len(state.buf) {
		remaining = string(state.buf[state.rpos:])
	}
	state.buf = state.buf[:0]
	state.rpos = 0
	state.armed = false
	state.seq++
	return remaining
}

func (p *streamPacer) reset() {
	state := p.ensure()
	state.buf = state.buf[:0]
	state.rpos = 0
	state.armed = false
	state.seq++
}

func (p *streamPacer) arm() tea.Cmd {
	if p.s == nil || p.s.armed || !p.hasEmitReady() {
		return nil
	}
	state := p.s
	state.seq++
	tickSeq := state.seq
	state.armed = true
	return tea.Tick(streamPaceInterval, func(time.Time) tea.Msg {
		return streamPaceTickMsg{seq: tickSeq}
	})
}

func (p *streamPacer) acceptTick(seq uint64) (chunk string, next tea.Cmd) {
	if p.s == nil || seq != p.s.seq {
		return "", nil
	}
	p.s.armed = false
	chunk, hasMore := p.step()
	if !hasMore {
		return chunk, nil
	}
	return chunk, p.arm()
}
