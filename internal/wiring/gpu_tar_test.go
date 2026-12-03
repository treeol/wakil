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
// plain .tar path, decompressing the pinned tarball bytes, and leave a
// plain tar untouched.
func TestResolvePlainTarDecompressesGzip(t *testing.T) {
	gz := filepath.Join(t.TempDir(), "wakil-sandbox-rocm.tar.gz")
	// The resolved plain tar lives beside the .tar.gz file.
	plain := strings.TrimSuffix(gz, ".gz")
	// The test tarball: two plain-tar entries in a gzip envelope.
	writeGzipTar(t, gz)
	outPath, err := resolvePlainTar(gz)
	if err != nil {
		t.Fatal(err)
	}
	if outPath != plain {
		t.Errorf("resolvePlainTar(.tar.gz) = %q, want %q", outPath, plain)
	}
	b, err := os.ReadFile(plain)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) == 0 || string(b[:2]) == "\x1f\x8b" {
		t.Errorf("resolved file should be a plain tar, not gzip")
	}
	// Idempotent: the plain tar resolves to itself.
	out2, err := resolvePlainTar(plain)
	if err != nil || out2 != plain {
		t.Errorf("resolvePlainTar(.tar) = %q, want %q (err %v)", out2, plain, err)
	}
}

func TestResolvePlainTarRejectsUnknownExtension(t *testing.T) {
	for _, p := range []string{"x.zip", "x.bin"} {
		if _, err := resolvePlainTar(p); err == nil {
			t.Errorf("extension %q: want an error", p)
		}
	}
}
