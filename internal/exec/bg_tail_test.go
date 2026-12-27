package exec

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestSanitizeLiveJobTail_ProgressBars(t *testing.T) {
	tests := []struct{ in, want string }{
		{"10%\r20%\r100%\ndone\n", "100%\ndone\n"},
		{"processing 12345\r\x1b[Kdone\n", "done\n"},
		{"long line here\rshort\n", "shortline here\n"},
		{"a\r\nb\r\n", "a\nb\n"},
		{"line\r\nnext\n", "line\nnext\n"},
	}
	for _, tc := range tests {
		if got := SanitizeLiveJobTail(tc.in, ""); got != tc.want {
			t.Errorf("SanitizeLiveJobTail(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestSanitizeLiveJobTail_ControlSequences(t *testing.T) {
	tests := []struct{ in, want string }{
		{"\x1b[32mPASS\x1b[0m\n", "\x1b[32mPASS\x1b[0m\n"},
		{"\x1b[2J\x1b[H\x1b[?1049hHello\x1b[?1049l\n", "Hello\n"},
		{"\x1b]52;c;c2VjcmV0\x07hello\x1b]0;my title\x1b\\world\n", "helloworld\n"},
		{"hello\x00\x07\x08world\n", "helloworld\n"},
		{"\x1bPz\x1b\\ok\x1b_ignored\x1b\\!\n", "ok!\n"},
		{"up\x1b[2Adown\x1b[1;2Hend\n", "updownend\n"},
	}
	for _, tc := range tests {
		if got := SanitizeLiveJobTail(tc.in, ""); got != tc.want {
			t.Errorf("SanitizeLiveJobTail(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	// Tab expansion to 8-space stops.
	got := SanitizeLiveJobTail("col1\tcol2\n", "")
	want := "col1    col2\n"
	if got != want {
		t.Errorf("tab expansion = %q, want %q", got, want)
	}
	if strings.Contains(got, "\t") {
		t.Errorf("tab expansion left a tab: %q", got)
	}
}

func TestSanitizeLiveJobTail_ExitMarker(t *testing.T) {
	tests := []struct{ in, nonce, want string }{
		{"some output\n\n[wakil-exit:0:abcd1234efgh5678]\n", "", "some output\n"},
		{"some output\n\n[wakil-exit:0:abcd1234efgh5678]\n", "abcd1234efgh5678", "some output\n"},
		{"some output\n[wakil-exit:0:ab", "", "some output\n"},
		{"some output\n\n[wakil-exit:", "", "some output\n"},
		{"some output\n[wakil-ex", "", "some output\n"},
		{"[info] starting server [port 8080]\n", "", "[info] starting server [port 8080]\n"},
		{"some output\n[wakil-exit:0:deadbeef]\n", "abcd1234efgh5678", "some output\n[wakil-exit:0:deadbeef]\n"},
	}
	for _, tc := range tests {
		if got := SanitizeLiveJobTail(tc.in, tc.nonce); got != tc.want {
			t.Errorf("SanitizeLiveJobTail(%q, %q) = %q, want %q", tc.in, tc.nonce, got, tc.want)
		}
	}
}

func TestHealLeadingUTF8(t *testing.T) {
	// "é" (0xC3 0xA9) cut mid-rune: leading continuation stripped.
	in := []byte{0xA9}
	in = append(in, []byte("hello")...)
	if got := string(healLeadingUTF8(in)); got != "hello" {
		t.Errorf("healLeadingUTF8 continuation = %q, want %q", got, "hello")
	}
	// Two continuation bytes of a 3-byte rune cut off.
	in = append([]byte{0x82, 0xAC}, []byte("x")...)
	if got := string(healLeadingUTF8(in)); got != "x" {
		t.Errorf("healLeadingUTF8 3-byte cut = %q, want %q", got, "x")
	}
	// Valid leading rune preserved.
	in = []byte("héllo")
	if got := string(healLeadingUTF8(in)); got != "héllo" {
		t.Errorf("healLeadingUTF8 valid = %q, want %q", got, "héllo")
	}
	if !utf8.ValidString(string(healLeadingUTF8(in))) {
		t.Error("healLeadingUTF8 output not valid UTF-8")
	}
	if got := healLeadingUTF8(nil); len(got) != 0 {
		t.Errorf("healLeadingUTF8(nil) = %q", got)
	}
}

func testReadLiveJobTailDirect(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	exe, err := NewDirectExecutor(dir)
	if err != nil {
		t.Fatalf("NewDirectExecutor: %v", err)
	}
	defer exe.Close()
	path := filepath.Join(dir, "bg.log")
	content := strings.Repeat("a", BgLiveTailMaxBytes+10000)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write log: %v", err)
	}
	ctx := context.Background()
	tail, size, modTime, truncated, unchanged, err := ReadLiveJobTail(ctx, exe, path, 0, time.Time{}, nil)
	if err != nil {
		t.Fatalf("ReadLiveJobTail: %v", err)
	}
	if unchanged {
		t.Error("first read reported unchanged")
	}
	if !truncated {
		t.Error("expected truncated=true for >64KiB file")
	}
	if size != int64(len(content)) {
		t.Errorf("size = %d, want %d", size, len(content))
	}
	if len(tail) != BgLiveTailMaxBytes {
		t.Errorf("len(tail) = %d, want %d", len(tail), BgLiveTailMaxBytes)
	}
	if tail != content[len(content)-BgLiveTailMaxBytes:] {
		t.Error("tail is not the last BgLiveTailMaxBytes bytes")
	}
	if modTime.IsZero() {
		t.Error("modTime is zero")
	}
	// Identical re-read reports unchanged.
	tail2, size2, modTime2, truncated2, unchanged2, err := ReadLiveJobTail(ctx, exe, path, size, modTime, nil)
	if err != nil {
		t.Fatalf("ReadLiveJobTail re-read: %v", err)
	}
	if !unchanged2 {
		t.Error("re-read with same size/modTime: unchanged = false, want true")
	}
	if tail2 != "" || size2 != size || !modTime2.Equal(modTime) || !truncated2 {
		t.Errorf("unchanged re-read = (%q, %d, %v, %v), want empty tail, same size/modTime, truncated", tail2, size2, modTime2, truncated2)
	}
	// Relative path resolved against the executor root also works.
	relTail, _, _, _, _, err := ReadLiveJobTail(ctx, exe, "bg.log", 0, time.Time{}, nil)
	if err != nil {
		t.Fatalf("ReadLiveJobTail relative: %v", err)
	}
	if len(relTail) != BgLiveTailMaxBytes {
		t.Errorf("relative tail len = %d, want %d", len(relTail), BgLiveTailMaxBytes)
	}
}

func TestReadLiveJobTail_Direct(t *testing.T) { testReadLiveJobTailDirect(t) }

// TestTailReader_Direct is an alias so the TailReader-filtered runs exercise
// the direct tail path too.
func TestTailReader_Direct(t *testing.T) { testReadLiveJobTailDirect(t) }
