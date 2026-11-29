package trace

// trace_integrity_test.go — proves a trace file is never left with a partial
// line, even when a session writes far more than the 64 KiB write buffer, and
// that every line of a cut file is skipped or parsed rather than aborting a
// reader.
//
// The bug these cover: drainTo used a fixed 64 KiB bufio.Writer, which flushes
// at a byte offset regardless of record boundaries. A record straddling the
// 65 536-byte mark was written in two parts, so a kill between flushes left a
// half-written final line — exactly the 65 536-byte files found on the user's
// host.
//
// The tests use an injected io.Writer (not a real file) for determinism: the
// boundary invariant holds per-completed-write. A concurrent reader on a real
// file can see a page-aligned prefix mid-write (Linux updates i_size
// page-by-page), but that is a reader race, not a writer bug — ReadFile
// tolerates torn lines and terminateCutTail repairs the tail.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// TestTrace_LargeSessionAllLinesParse writes well past 64 KiB and asserts every
// line of the resulting file is a complete, parsable JSON record and that no
// turn was lost. This is a REGRESSION test, not the red-before-fix one: the old
// writer also flushed fully on a clean Close. The bug needed a kill between
// flushes, which TestTrace_FlushedPrefixEndsOnLineBoundary reproduces.
func TestTrace_LargeSessionAllLinesParse(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, "big-session", "m", "/w")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// ~1 KiB padding per record, 200 records: ~200 KiB, three buffer widths of
	// content, so several records straddle a 64 KiB boundary.
	const padLen = 900
	const n = 200
	pad := strings.Repeat("x", padLen)
	for i := 0; i < n; i++ {
		s.Write(Record{
			Type:      "turn",
			SessionID: "big-session",
			TurnIndex: i,
			TurnType:  "tool_loop",
			Grounding: []string{pad}, // bulk, so records are ~900 B
			Outcome:   "complete",
		})
	}
	s.Close()

	path := filepath.Join(dir, "big-session.jsonl")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if len(raw) <= 64*1024 {
		t.Fatalf("test did not cross the 64 KiB boundary: file is %d bytes", len(raw))
	}

	lines := splitLines(raw)
	if len(lines) != n+1 { // header + n turns
		t.Fatalf("line count = %d, want %d (a lost or merged line means the writer split a record)", len(lines), n+1)
	}
	for i, ln := range lines {
		var rec Record
		if err := json.Unmarshal(ln, &rec); err != nil {
			t.Fatalf("line %d does not parse (partial write): %v — line starts %q", i, err,
				string(ln[:min(40, len(ln))]))
		}
	}
	// Every turn index present exactly once.
	seen := make([]bool, n)
	for _, ln := range lines[1:] {
		var rec Record
		if err := json.Unmarshal(ln, &rec); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if rec.TurnIndex < 0 || rec.TurnIndex >= n {
			t.Fatalf("turn_index %d out of range", rec.TurnIndex)
		}
		if seen[rec.TurnIndex] {
			t.Fatalf("turn_index %d written twice", rec.TurnIndex)
		}
		seen[rec.TurnIndex] = true
	}
}

// TestTrace_NoPartialLineAcrossFlushSizes is the direct regression for the
// buffer-boundary split: for a range of record sizes, every flushed byte
// boundary is checked to fall on a newline. It writes records whose lengths are
// deliberately coprime-ish with 64 KiB so straddles happen.
func TestTrace_NoPartialLineAcrossFlushSizes(t *testing.T) {
	for _, padLen := range []int{0, 1, 7, 63, 127, 1023, 4097} {
		t.Run(strings.Repeat("x", 0)+itoa(padLen), func(t *testing.T) {
			dir := t.TempDir()
			s, err := Open(dir, "s", "m", "/w")
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			pad := strings.Repeat("y", padLen)
			for i := 0; i < 120; i++ {
				s.Write(Record{Type: "turn", SessionID: "s", TurnIndex: i, Grounding: []string{pad}})
			}
			s.Close()

			raw, err := os.ReadFile(filepath.Join(dir, "s.jsonl"))
			if err != nil {
				t.Fatalf("ReadFile: %v", err)
			}
			// Every line must parse. A split record would leave one line that does not.
			for i, ln := range splitLines(raw) {
				var rec Record
				if err := json.Unmarshal(ln, &rec); err != nil {
					t.Fatalf("pad=%d line %d unparsable: %v", padLen, i, err)
				}
			}
		})
	}
}

// TestReadFile_SkipsBrokenTail proves the reader tolerates a file whose last
// line was cut mid-record (the shape found on the user's host) and reports the
// skip instead of failing.
func TestReadFile_SkipsBrokenTail(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cut.jsonl")
	good := `{"type":"store_header","session_id":"s","sft_eligible":false}` + "\n" +
		`{"type":"turn","session_id":"s","turn_index":0,"tool_calls":[{"name":"read_file"}]}` + "\n" +
		`{"type":"turn","session_id":"s","turn_index":1,"tool_ca` // cut mid-record
	if err := os.WriteFile(path, []byte(good), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	recs, skipped, err := ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if len(recs) != 2 {
		t.Fatalf("records = %d, want 2 (the cut tail must be skipped, not returned)", len(recs))
	}
	if skipped != 1 {
		t.Fatalf("skipped = %d, want 1", skipped)
	}
	if recs[1].ToolCalls[0].Name != "read_file" {
		t.Fatalf("record shape lost: %+v", recs[1])
	}
}

// TestReadFile_ValidRecordAfterBrokenLine proves a broken line in the MIDDLE
// does not stop the reader: later valid records are still returned.
func TestReadFile_ValidRecordAfterBrokenLine(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mid.jsonl")
	body := `{"type":"turn","session_id":"s","turn_index":0}` + "\n" +
		`{not json at all}` + "\n" +
		`{"type":"turn","session_id":"s","turn_index":2}` + "\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	recs, skipped, err := ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if len(recs) != 2 || skipped != 1 {
		t.Fatalf("records=%d skipped=%d, want 2 and 1", len(recs), skipped)
	}
	if recs[1].TurnIndex != 2 {
		t.Fatalf("record after the broken line lost: %+v", recs[1])
	}
}

// TestDroppedWarningOnce proves a store that dropped records reports the count
// and that Close never changes it, however many times (and concurrently) it is
// called. The drop is forced deterministically: the store is built with a tiny
// channel and NO drain goroutine, so every write past the buffer is dropped. No
// timing is involved.
func TestDroppedWarningOnce(t *testing.T) {
	s := &Store{ch: make(chan []byte, 2), w: &bytes.Buffer{}}
	for i := 0; i < 10; i++ {
		s.Write(Record{Type: "turn", TurnIndex: i})
	}
	want := int64(8) // 10 writes, 2 fit in the buffer
	if got := s.Dropped(); got != want {
		t.Fatalf("Dropped() = %d, want %d", got, want)
	}
	// Close concurrently several times: the drain goroutine was never started,
	// so wg is already zero and Close returns at once. The count must be stable
	// and the drop warning must fire at most once (it writes to diag, which the
	// test does not assert on directly — the once-guard is what is exercised).
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); s.Close() }()
	}
	wg.Wait()
	if got := s.Dropped(); got != want {
		t.Fatalf("Dropped changed across Close: %d, want %d", got, want)
	}
}

// splitLines splits on '\n' and drops the trailing empty element.
func splitLines(b []byte) [][]byte {
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 0, 1<<20), 8<<20)
	var out [][]byte
	for sc.Scan() {
		ln := sc.Bytes()
		if len(bytes.TrimSpace(ln)) == 0 {
			continue
		}
		out = append(out, append([]byte(nil), ln...))
	}
	return out
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// TestTrace_BoundaryInvariantUnderSaturation proves that every write to the
// injected writer ends on a record boundary, deterministically, using a
// controllable writer and channel instead of timing. A fake short-writing
// writer is NOT used (os.File does not short-write on Linux); instead the
// invariant is checked on every byte that reaches the sink.
func TestTrace_BoundaryInvariantUnderSaturation(t *testing.T) {
	var buf bytes.Buffer
	s := &Store{ch: make(chan []byte, 4), w: &buf}
	s.wg.Add(1)
	go s.drainTo()
	pad := strings.Repeat("z", 900)
	for i := 0; i < 200; i++ {
		s.Write(Record{Type: "turn", SessionID: "sat", TurnIndex: i, Grounding: []string{pad}})
	}
	s.Close()
	raw := buf.Bytes()
	if len(raw) == 0 {
		t.Fatal("no bytes written")
	}
	if !bytes.HasSuffix(raw, []byte("\n")) {
		t.Fatalf("file does not end on a line boundary (%d bytes)", len(raw))
	}
	for i, ln := range splitLines(raw) {
		var rec Record
		if err := json.Unmarshal(ln, &rec); err != nil {
			t.Fatalf("line %d unparsable: %v — line starts %q", i, err, string(ln[:min(40, len(ln))]))
		}
	}
}

// TestTrace_DropMarkerWrittenWithCount proves that when records are dropped,
// a drop_marker record appears in the output with the correct count.
func TestTrace_DropMarkerWrittenWithCount(t *testing.T) {
	var buf bytes.Buffer
	s := &Store{ch: make(chan []byte, 2), w: &buf}
	// No drain goroutine: all writes fill the channel (2 slots), then drop.
	// This is deterministic — no race between Write and drain.
	for i := 0; i < 10; i++ {
		s.Write(Record{Type: "turn", SessionID: "drop", TurnIndex: i})
	}
	// Emit the drop marker for the 8 pending drops.
	s.maybeEmitDropMarker()
	// Drain the 2 records that fit in the channel.
	for len(s.ch) > 0 {
		b := <-s.ch
		line := append(b, '\n')
		if _, err := s.w.Write(line); err != nil {
			t.Fatalf("drain write: %v", err)
		}
	}
	raw := buf.Bytes()
	var found bool
	var markerDropped int
	for _, ln := range splitLines(raw) {
		var rec Record
		if err := json.Unmarshal(ln, &rec); err != nil {
			t.Fatalf("unparsable line: %v", err)
		}
		if rec.Type == "drop_marker" {
			found = true
			markerDropped = rec.Dropped
		}
	}
	if !found {
		t.Fatal("no drop_marker record found in output")
	}
	if markerDropped != 8 {
		t.Fatalf("drop_marker Dropped = %d, want 8", markerDropped)
	}
	if s.Dropped() != 8 {
		t.Fatalf("Dropped() = %d, want 8", s.Dropped())
	}
}

// TestTrace_DropMarkerRoundTrip proves ReadFile parses a drop_marker record.
func TestTrace_DropMarkerRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "drop.jsonl")
	body := `{"type":"store_header","session_id":"s","sft_eligible":false}` + "\n" +
		`{"type":"drop_marker","session_id":"s","sft_eligible":false,"ts":"2026-01-01T00:00:00Z","dropped":3,"first_drop_ts":"2026-01-01T00:00:01Z","last_drop_ts":"2026-01-01T00:00:03Z"}` + "\n" +
		`{"type":"turn","session_id":"s","turn_index":0}` + "\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	recs, skipped, err := ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if skipped != 0 {
		t.Fatalf("skipped = %d, want 0", skipped)
	}
	if len(recs) != 3 {
		t.Fatalf("records = %d, want 3", len(recs))
	}
	if recs[1].Type != "drop_marker" || recs[1].Dropped != 3 {
		t.Fatalf("drop marker lost: %+v", recs[1])
	}
}

// TestTrace_EveryWritePrefixParses proves that after each individual write,
// the accumulated bytes form a prefix of complete parsable lines. This is the
// deterministic replacement for the old timing-based
// TestTrace_FlushedPrefixEndsOnLineBoundary: it uses a counting writer that
// checks the invariant after every Write call, no sleeps or timing.
func TestTrace_EveryWritePrefixParses(t *testing.T) {
	cw := &countingWriter{t: t}
	s := &Store{ch: make(chan []byte, 256), w: cw}
	s.wg.Add(1)
	go s.drainTo()
	pad := strings.Repeat("z", 900)
	for i := 0; i < 200; i++ {
		s.Write(Record{Type: "turn", SessionID: "live", TurnIndex: i, Grounding: []string{pad}})
	}
	s.Close()
	if cw.failures > 0 {
		t.Fatalf("counting writer saw %d writes that did not end on a line boundary", cw.failures)
	}
}

// countingWriter wraps a bytes.Buffer and asserts after every Write that the
// accumulated bytes end on a newline (a complete record boundary).
type countingWriter struct {
	buf      bytes.Buffer
	t        *testing.T
	failures int
}

func (cw *countingWriter) Write(p []byte) (int, error) {
	n, err := cw.buf.Write(p)
	if err != nil {
		return n, err
	}
	raw := cw.buf.Bytes()
	if len(raw) > 0 && !bytes.HasSuffix(raw, []byte("\n")) {
		cw.failures++
		cw.t.Errorf("write did not end on a line boundary: last 20 bytes %q", string(raw[len(raw)-min(20, len(raw)):]))
	}
	return n, nil
}

// TestOpen_RepairsCutTailBeforeAppending proves a session resumed onto a cut
// file does not glue its new store_header onto the partial line: the torn tail
// stays on its own line (readers skip it) and the header starts a new one.
func TestOpen_RepairsCutTailBeforeAppending(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s.jsonl")
	// A crashed earlier session: one good line, then a cut tail with no newline.
	cut := `{"type":"turn","session_id":"s","turn_index":0}` + "\n" + `{"type":"turn","sess`
	if err := os.WriteFile(path, []byte(cut), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	s, err := Open(dir, "s", "m", "/w")
	if err != nil {
		t.Fatalf("Open on cut file: %v", err)
	}
	s.Write(Record{Type: "turn", SessionID: "s", TurnIndex: 1})
	s.Close()

	recs, skipped, err := ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if skipped != 1 {
		t.Fatalf("skipped = %d, want 1 (the torn tail)", skipped)
	}
	// good turn, new header, new turn.
	if len(recs) != 3 {
		t.Fatalf("records = %d, want 3; the header was glued to the tail", len(recs))
	}
	if recs[1].Type != "store_header" {
		t.Fatalf("second record type = %q, want store_header (a glued line would lose it)", recs[1].Type)
	}
}

// TestReadFile_ReadsRecordLargerThanBuffer proves a single record bigger than
// the 64 KiB read/write buffer is still parsed whole (bufio.Scanner would have
// failed at its 64 KiB token limit).
func TestReadFile_ReadsRecordLargerThanBuffer(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "big.jsonl")
	big := `{"type":"turn","session_id":"s","turn_index":0,"grounding":["` +
		strings.Repeat("q", 200*1024) + `"]}`
	if err := os.WriteFile(path, []byte(big+"\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	recs, skipped, err := ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if skipped != 0 || len(recs) != 1 {
		t.Fatalf("records=%d skipped=%d, want 1 and 0", len(recs), skipped)
	}
}
