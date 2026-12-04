package wiring

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Failing-first for the gzip fix: the release tarball is *.tar.gz but
// hisn's `rootfs import --from-tar` expects a PLAIN tar (it opens the file
// directly, no decompression). resolvePlainTar must map the .tar.gz to a
// unique temp .tar path (C3 B6: no fixed name — two concurrent resolves must
// not overwrite each other's file), decompressing the pinned tarball bytes.
// A plain .tar resolves to itself.
func TestResolvePlainTarDecompressesGzip(t *testing.T) {
	gz := filepath.Join(t.TempDir(), "wakil-sandbox-rocm.tar.gz")
	writeGzipTar(t, gz)
	outPath, err := resolvePlainTar(gz)
	if err != nil {
		t.Fatal(err)
	}
	// The output is a unique temp file in the same dir, with .rocm-plain-*.tar
	// shape — NOT a fixed sibling of the .tar.gz (C3 B6).
	dir := filepath.Dir(gz)
	if !strings.HasPrefix(filepath.Base(outPath), ".rocm-plain-") {
		t.Errorf("resolvePlainTar(.tar.gz) = %q, want a .rocm-plain-*.tar temp in %q", outPath, dir)
	}
	if filepath.Dir(outPath) != dir {
		t.Errorf("resolvePlainTar(.tar.gz) = %q, want it in %q", outPath, dir)
	}
	b, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) == 0 || string(b[:2]) == "\x1f\x8b" {
		t.Errorf("resolved file should be a plain tar, not gzip")
	}
	// Idempotent: a plain .tar resolves to itself.
	out2, err := resolvePlainTar(outPath)
	if err != nil || out2 != outPath {
		t.Errorf("resolvePlainTar(.tar) = %q, want %q (err %v)", out2, outPath, err)
	}
}

func TestResolvePlainTarRejectsUnknownExtension(t *testing.T) {
	for _, p := range []string{"x.zip", "x.bin"} {
		if _, err := resolvePlainTar(p); err == nil {
			t.Errorf("extension %q: want an error", p)
		}
	}
}
