package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// BgLiveTailMaxBytes bounds how much of a background job's log tail a live
// poll reads at a time.
const BgLiveTailMaxBytes = 64 * 1024

// DetachedTarget identifies a detached exec whose output window is read
// instead of a log file.
type DetachedTarget struct {
	ExecID, Incarnation string
}

const bgLiveTailTimeout = 2500 * time.Millisecond

// healLeadingUTF8 strips leading bytes that cannot start a valid rune:
// continuation bytes left behind when a byte window cuts mid-rune, and any
// leading lead bytes whose continuations were cut away. It stops at the
// first valid rune (a genuine U+FFFD is preserved).
func healLeadingUTF8(b []byte) []byte {
	for len(b) > 0 {
		r, size := utf8.DecodeRune(b)
		if r == utf8.RuneError && size <= 1 {
			b = b[1:]
			continue
		}
		break
	}
	return b
}

// ReadLiveJobTail returns the last BgLiveTailMaxBytes of a background job's
// log, plus its current size/modTime so the next poll can report unchanged
// without re-reading. truncated reports the window dropped earlier bytes.
// unchanged reports size (and mtime, for files) identical to the previous
// poll, in which case tail is empty.
func ReadLiveJobTail(ctx context.Context, exe Executor, logPath string, prevSize int64, prevModTime time.Time, detached *DetachedTarget) (tail string, size int64, modTime time.Time, truncated bool, unchanged bool, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if detached != nil {
		de, ok := exe.(DetachedExecer)
		if !ok {
			return "", 0, time.Time{}, false, false, fmt.Errorf("ReadLiveJobTail: executor does not support detached output")
		}
		rctx, cancel := context.WithTimeout(ctx, bgLiveTailTimeout)
		defer cancel()
		data, _, base, total, _, derr := de.DetachedOutputWindow(rctx, detached.ExecID, detached.Incarnation, -BgLiveTailMaxBytes, BgLiveTailMaxBytes)
		if derr != nil {
			return "", 0, time.Time{}, false, false, derr
		}
		truncated = total > BgLiveTailMaxBytes || base > 0
		if total == prevSize && prevSize > 0 {
			return "", total, prevModTime, truncated, true, nil
		}
		if truncated {
			data = string(healLeadingUTF8([]byte(data)))
		}
		return data, total, prevModTime, truncated, false, nil
	}

	// Host-accessible file: direct executor (resolve relative against its
	// root) or a path os.Stat can see.
	hostPath := ""
	if de, ok := exe.(*DirectExecutor); ok {
		hostPath = de.resolve(logPath)
	} else {
		hostPath = logPath
	}
	if st, serr := os.Stat(hostPath); serr == nil && !st.IsDir() {
		size = st.Size()
		modTime = st.ModTime()
		truncated = size > BgLiveTailMaxBytes
		if size == prevSize && modTime.Equal(prevModTime) {
			return "", size, modTime, truncated, true, nil
		}
		f, oerr := os.Open(hostPath)
		if oerr != nil {
			return "", 0, time.Time{}, false, false, oerr
		}
		defer f.Close()
		start := size - BgLiveTailMaxBytes
		if start < 0 {
			start = 0
		}
		buf := make([]byte, size-start)
		n, rerr := f.ReadAt(buf, start)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return "", 0, time.Time{}, false, false, rerr
		}
		raw := buf[:n]
		if truncated {
			raw = healLeadingUTF8(raw)
		}
		return string(raw), size, modTime, truncated, false, nil
	}

	// Remote file (inside a sandbox): stat first for the unchanged check,
	// then read the bounded tail, each with a fresh bounded context.
	rctx, cancel := context.WithTimeout(ctx, bgLiveTailTimeout)
	size, serr := exe.StatFile(rctx, logPath)
	cancel()
	if serr == nil && size == prevSize && prevSize > 0 {
		return "", size, prevModTime, size > BgLiveTailMaxBytes, true, nil
	}
	rctx, cancel = context.WithTimeout(ctx, bgLiveTailTimeout)
	defer cancel()
	out, rerr := exe.ReadFileTail(rctx, logPath, BgLiveTailMaxBytes)
	if rerr != nil {
		return "", 0, time.Time{}, false, false, rerr
	}
	truncated = int64(len(out)) >= BgLiveTailMaxBytes || (serr == nil && size > BgLiveTailMaxBytes)
	raw := []byte(out)
	if truncated {
		raw = healLeadingUTF8(raw)
	}
	if serr != nil {
		size = int64(len(out))
	}
	return string(raw), size, prevModTime, truncated, false, nil
}

// --- terminal-safe sanitizer ---

var (
	completeMarkerLineRe = regexp.MustCompile(`(^|\n)[ \t]*\[wakil-exit:(\d+):([^\]\n]*)\][ \t]*(?:\n|$)`)
	tailCompleteMarkerRe = regexp.MustCompile(`(^|\n)[ \t]*\[wakil-exit:\d+:[^\]\n]*\][ \t]*\n?\z`)
	tailPartialMarkerRe  = regexp.MustCompile(`(^|\n)[ \t]*\[wakil-exit:[^\]\n]*\z`)
)

const exitMarkerLiteral = "[wakil-exit:"

// stripExitMarkers removes complete marker lines and a trailing partial
// marker (complete-looking prefix or a cut-off literal). When exitNonce is
// non-empty only markers carrying it (or a prefix of it, for partials) go.
func stripExitMarkers(s string, exitNonce string) string {
	matchesNonce := func(nonce string) bool {
		return exitNonce == "" || nonce == exitNonce
	}
	// Trailing complete/partial marker: drop it and collapse the preceding
	// newline run to a single newline, matching ParseExitMarker's shape
	// for the common wrapper output.
	if loc := tailCompleteMarkerRe.FindStringSubmatchIndex(s); loc != nil {
		full := s[loc[0]:loc[1]]
		nonce := ""
		if sub := regexp.MustCompile(`\[wakil-exit:\d+:([^\]\n]*)\]`).FindStringSubmatch(full); len(sub) == 2 {
			nonce = sub[1]
		}
		if matchesNonce(nonce) {
			start := loc[0]
			hadNL := start < len(s) && s[start] == '\n'
			body := s[:start]
			if hadNL {
				body = strings.TrimRight(body, "\n")
				if body != "" {
					body += "\n"
				} else if start > 0 {
					body = "\n"
				}
			}
			s = body
		}
	} else if loc := tailPartialMarkerRe.FindStringSubmatchIndex(s); loc != nil {
		full := s[loc[0]:loc[1]]
		nonce := ""
		colonCount := strings.Count(full, ":")
		if colonCount >= 2 {
			if idx := strings.LastIndex(full, ":"); idx >= 0 {
				nonce = strings.TrimSuffix(full[idx+1:], "]")
			}
		}
		// If at least two colons are present, verify that the partial nonce matches exitNonce.
		// If fewer than two colons are present (e.g. "[wakil-exit:0"), it is an in-progress marker before the nonce.
		if colonCount < 2 || exitNonce == "" || nonce == exitNonce || strings.HasPrefix(exitNonce, nonce) {
			start := loc[0]
			hadNL := start < len(s) && s[start] == '\n'
			body := s[:start]
			if hadNL {
				body = strings.TrimRight(body, "\n")
				if body != "" {
					body += "\n"
				} else if start > 0 {
					body = "\n"
				}
			}
			s = body
		}
	} else {
		// Trailing cut-off literal: last line is a non-empty prefix of
		// "[wakil-exit:" (e.g. "[wakil-ex" split by the tail window).
		idx := strings.LastIndexByte(s, '\n')
		lineStart := 0
		if idx >= 0 {
			lineStart = idx + 1
		}
		last := strings.TrimLeft(s[lineStart:], " \t")
		if len(last) > 0 && len(last) < len(exitMarkerLiteral) && strings.HasPrefix(exitMarkerLiteral, last) {
			if idx >= 0 {
				body := strings.TrimRight(s[:idx], "\n")
				if body != "" {
					s = body + "\n"
				} else {
					s = "\n"
				}
			} else {
				s = ""
			}
		}
	}
	// Complete markers elsewhere (mid-log): remove the whole line.
	s = completeMarkerLineRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := completeMarkerLineRe.FindStringSubmatch(m)
		if len(sub) == 4 && !matchesNonce(sub[3]) {
			return m
		}
		if len(sub) == 4 {
			return sub[1]
		}
		return m
	})
	return s
}

type tailCell struct {
	text string // SGR prefix (if any) + one rune, or spaces for padding
}

// SanitizeLiveJobTail renders a raw log tail safe to emit in a terminal:
// internal exit-marker lines are hidden, \r progress overwrites are
// simulated, tabs expanded, screen-control/OSC/DCS sequences and C0/C1
// controls stripped, and SGR colour preserved. Output is valid UTF-8.
func SanitizeLiveJobTail(raw string, exitNonce string) string {
	s := stripExitMarkers(raw, exitNonce)

	var out strings.Builder
	var line []tailCell
	cursor := 0
	var pendingSGR strings.Builder

	flushLine := func(newline bool) {
		for _, c := range line {
			out.WriteString(c.text)
		}
		out.WriteString(pendingSGR.String())
		pendingSGR.Reset()
		if newline {
			out.WriteByte('\n')
		}
		line = nil
		cursor = 0
	}
	putCell := func(text string) {
		prefix := pendingSGR.String()
		pendingSGR.Reset()
		cell := prefix + text
		if cursor < len(line) {
			line[cursor] = tailCell{text: cell}
		} else {
			for len(line) < cursor {
				line = append(line, tailCell{text: " "})
			}
			line = append(line, tailCell{text: cell})
		}
		cursor++
	}
	putRune := func(r rune) {
		// Tab: expand to the next multiple-of-8 stop.
		if r == '\t' {
			n := 8 - (cursor % 8)
			for i := 0; i < n; i++ {
				putCell(" ")
			}
			return
		}
		putCell(string(r))
	}

	i := 0
	for i < len(s) {
		c := s[i]
		if c == 0x1b {
			// Escape sequence handling.
			if i+1 >= len(s) {
				break
			}
			switch s[i+1] {
			case '[': // CSI
				j := i + 2
				for j < len(s) && s[j] >= 0x30 && s[j] <= 0x3f {
					j++
				}
				params := ""
				if j > i+2 {
					params = s[i+2 : j]
				}
				for j < len(s) && s[j] >= 0x20 && s[j] <= 0x2f {
					j++
				}
				if j >= len(s) {
					i = len(s)
					continue
				}
				final := s[j]
				seq := s[i : j+1]
				i = j + 1
				switch {
				case final == 'm':
					pendingSGR.WriteString(seq)
				case final == 'K':
					switch params {
					case "", "0":
						if cursor < len(line) {
							line = line[:cursor]
						}
					case "1":
						for k := 0; k <= cursor && k < len(line); k++ {
							line[k] = tailCell{text: " "}
						}
					case "2":
						line = nil
					}
				default:
					// Cursor movement, erase screen, modes, scroll
					// regions, etc.: drop.
				}
			case ']': // OSC: BEL- or ST-terminated; strip all.
				j := i + 2
				consumed := len(s)
				for j < len(s) {
					if s[j] == 0x07 {
						consumed = j + 1
						break
					}
					if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
						consumed = j + 2
						break
					}
					j++
				}
				i = consumed
			case 'P', '_', '^': // DCS / APC / PM: ST-terminated.
				j := i + 2
				consumed := len(s)
				for j < len(s) {
					if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
						consumed = j + 2
						break
					}
					j++
				}
				i = consumed
			default:
				// Two/three-byte escape (charset selection ESC ( B,
				// ESC 7, ...): drop. A following intermediate byte is
				// consumed with its final byte below.
				j := i + 1
				for j < len(s) && s[j] >= 0x20 && s[j] <= 0x2f {
					j++
				}
				if j < len(s) {
					j++
				}
				i = j
			}
			continue
		}
		if c == '\r' {
			if i+1 < len(s) && s[i+1] == '\n' {
				i++ // consume \r; \n handled next iteration
				continue
			}
			cursor = 0
			i++
			continue
		}
		if c == '\n' {
			flushLine(true)
			i++
			continue
		}
		if c == '\t' {
			putRune('\t')
			i++
			continue
		}
		if c < 0x20 || c == 0x7f {
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size <= 1 {
			i++
			continue
		}
		if r >= 0x80 && r <= 0x9f { // C1 controls
			i += size
			continue
		}
		putRune(r)
		i += size
	}
	flushLine(false)

	res := out.String()
	if !utf8.ValidString(res) {
		res = string(healLeadingUTF8([]byte(res)))
		// Drop any remaining invalid bytes.
		var b strings.Builder
		for _, r := range res {
			if r == utf8.RuneError {
				continue
			}
			b.WriteRune(r)
		}
		res = b.String()
	}
	return res
}
