package tui

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	// maxHistoryLineBytes caps any single history entry read on startup so a
	// corrupted or accidental binary file cannot OOM the TUI, while still
	// allowing multi-megabyte pasted prompts (far above bufio.Scanner's 64 KiB).
	maxHistoryLineBytes = 4 << 20 // 4 MiB
	// maxHistoryFileBytes caps total bytes read from the history file on startup.
	maxHistoryFileBytes = 32 << 20 // 32 MiB
)

// historyPath returns the path to the shared input history file:
// $WAKIL_HISTORY_FILE, else $XDG_DATA_HOME/wakil/input_history, else
// ~/.local/share/wakil/input_history.
func historyPath() string {
	if x := os.Getenv("WAKIL_HISTORY_FILE"); x != "" {
		return x
	}
	if x := os.Getenv("XDG_DATA_HOME"); x != "" {
		return filepath.Join(x, "wakil", "input_history")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "share", "wakil", "input_history")
}

// loadHistory reads the history file and returns entries most-recent-first
// (the file is stored oldest-first, one entry per line).
func loadHistory() []string {
	path := historyPath()
	if path == "" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil // file doesn't exist yet — fine
	}
	defer f.Close()

	return loadHistoryFromFile(f, maxHistoryLineBytes, maxHistoryFileBytes)
}

// loadHistoryFromFile loads history from f. If the file exceeds
// maxTotalBytes, it seeks to the tail (fi.Size()-maxTotalBytes) so the
// newest maxTotalBytes are retained, discarding the first partial line.
func loadHistoryFromFile(f *os.File, maxLineBytes, maxTotalBytes int) []string {
	if maxTotalBytes > 0 {
		if fi, err := f.Stat(); err == nil && fi.Size() > int64(maxTotalBytes) {
			offset := fi.Size() - int64(maxTotalBytes)
			if _, err := f.Seek(offset, io.SeekStart); err == nil {
				// If the byte before offset is not '\n', the seek landed
				// mid-line: discard up to and including the next '\n'.
				aligned := false
				if offset > 0 {
					var prev [1]byte
					if _, err := f.ReadAt(prev[:], offset-1); err == nil && prev[0] == '\n' {
						aligned = true
					}
				}
				br := bufio.NewReader(f)
				if !aligned {
					// Discard the first partial line. If there is no
					// newline, this consumes the rest (returned as an
					// incomplete fragment) and nothing remains to load.
					_, _ = br.ReadBytes('\n')
				}
				return loadHistoryFromReader(br, maxLineBytes, maxTotalBytes)
			}
		}
	}
	return loadHistoryFromReader(f, maxLineBytes, maxTotalBytes)
}

func loadHistoryFromReader(r io.Reader, maxLineBytes, maxTotalBytes int) []string {
	var src io.Reader = r
	if maxTotalBytes > 0 {
		src = io.LimitReader(r, int64(maxTotalBytes))
	}
	br := bufio.NewReader(src)
	var lines []string
	var buf bytes.Buffer
	for {
		buf.Reset()
		oversized := false
		var readErr error
		for {
			frag, err := br.ReadSlice('\n')
			if !oversized {
				if maxLineBytes > 0 && buf.Len()+len(frag) > maxLineBytes {
					oversized = true
					buf.Reset()
				} else {
					buf.Write(frag)
				}
			}
			if errors.Is(err, bufio.ErrBufferFull) {
				continue
			}
			readErr = err
			break
		}
		// Only flush a non-newline-terminated final buffer when readErr
		// is nil (line ended with \n) or EOF. On a non-EOF I/O error the
		// trailing buffer may be partial — do not flush it.
		if !oversized && buf.Len() > 0 && (readErr == nil || errors.Is(readErr, io.EOF)) {
			if line := strings.TrimSpace(buf.String()); line != "" {
				lines = append(lines, line)
			}
		}
		if readErr != nil {
			// io.EOF or I/O error: stop reading, keeping all entries loaded so far.
			break
		}
	}
	// Reverse so [0] is most recent.
	for i, j := 0, len(lines)-1; i < j; i, j = i+1, j-1 {
		lines[i], lines[j] = lines[j], lines[i]
	}
	return lines
}

// searchHistory finds the first index >= startIdx in history (most-recent-first)
// whose entry contains query (case-insensitive substring). Returns -1 if none.
// An empty query matches every entry (like bash, where empty Ctrl+R steps
// backward through all history).
func searchHistory(history []string, query string, startIdx int) int {
	if startIdx < 0 {
		startIdx = 0
	}
	q := strings.ToLower(query)
	for i := startIdx; i < len(history); i++ {
		if strings.Contains(strings.ToLower(history[i]), q) {
			return i
		}
	}
	return -1
}

// appendHistory appends entry to the history file (oldest-first on disk).
// It is a best-effort write: errors are silently ignored.
//
// History lines are stored ONE ENTRY PER LINE, and multi-line entries are
// flattened to a single line (ONLY newlines/tabs are replaced by spaces —
// the rest of the line is preserved exactly, including intentional double
// spaces and indented code: strings.Fields would collapse all whitespace
// runs and corrupt single-line entries, Mashūra 0.8.4 review finding 5).
// Prompts that are multi-line in the textarea therefore appear in history
// as their single-line rendering — interior line breaks are not preserved
// on recall (the textarea's first line is shown, so the recall matches
// what the user typed at a glance).
func appendHistory(entry string) {
	entry = strings.ReplaceAll(entry, "\r", " ")
	entry = strings.ReplaceAll(entry, "\n", " ")
	entry = strings.ReplaceAll(entry, "\t", " ")
	path := historyPath()
	if path == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(entry + "\n")
}
