// Block 4 (v0.8.21 F4): the ROCm image resolver — name → digest-derived
// store entry, tarball resolution order (store entry → state-dir tarball
// → release download), sha256 verification, fail-closed on empty digest.
// Failing first.

package wiring

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// digest12 returns the digest-extra for tests.
func testDigest() string {
	sum := sha256.Sum256([]byte("wakil-sandbox-rocm-test-tarball"))
	return hex.EncodeToString(sum[:])
}

func TestROCmRootfsName(t *testing.T) {
	name, err := rocmRootfsName(testDigest())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(name, "wakil-rocm-") || len(name) != len("wakil-rocm-")+12 {
		t.Errorf("store name must be digest-derived: %q", name)
	}
	// Empty/blank digest ⇒ fail-closed ([C2-B2]: no dev fallback).
	for _, bad := range []string{"", "  ", "not-hex", "sha256:abc"} {
		if _, err := rocmRootfsName(bad); err == nil {
			t.Errorf("digest %q: want a fail-closed error", bad)
		}
	}
}

func TestROCmTarballURL(t *testing.T) {
	u, err := rocmTarballURL("v0.8.21")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(u, "treeol/wakil/releases/download/v0.8.21/") || !strings.HasSuffix(u, ".tar.gz") {
		t.Errorf("unexpected URL: %q", u)
	}
	// Dev/snapshot versions never produce a URL (never an unpinned download).
	for _, bad := range []string{"", "dev", "v0.8.21-42-gabc", "main"} {
		if _, err := rocmTarballURL(bad); err == nil {
			t.Errorf("version %q: want an error", bad)
		}
	}
}

// fakeHisn is a scripted hisn binary for resolver tests: it records the
// argv of every call and answers `rootfs path` per a fixed rc.
func writeFakeHisn(t *testing.T, pathRc int, importRc int) (bin, callsPath string) {
	t.Helper()
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls.log")
	script := `#!/bin/sh
echo "$@" >> "` + calls + `"
case "$1:$2" in
  rootfs:path) exit ` + itoa(pathRc) + ` ;;
  rootfs:import) exit ` + itoa(importRc) + ` ;;
esac
exit 0
`
	bin = filepath.Join(dir, "hisn-fake")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, calls
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	return string(rune('0' + n))
}

func TestResolveROCmStoreEntryExists(t *testing.T) {
	bin, _ := writeFakeHisn(t, 0, 0) // rootfs path succeeds
	got, err := resolveROCmRootfs(context.Background(), bin, t.TempDir(), testDigest(), "v0.8.21")
	if err != nil {
		t.Fatal(err)
	}
	want, _ := rocmRootfsName(testDigest())
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestResolveROCmImportsStateDirTarball(t *testing.T) {
	bin, calls := writeFakeHisn(t, 1, 0) // not in store; import succeeds
	state := t.TempDir()
	tarball := filepath.Join(state, "wakil-sandbox-rocm.tar.gz")
	digest := writeGzipTar(t, tarball)
	got, err := resolveROCmRootfs(context.Background(), bin, state, digest, "v0.8.21")
	if err != nil {
		t.Fatal(err)
	}
	want, _ := rocmRootfsName(digest)
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	log, _ := os.ReadFile(calls)
	// hisn imports a PLAIN tar: the .tar.gz is unwrapped to a sibling
	// .tar before the --from-tar call.
	plain := tarball[:len(tarball)-len(".gz")]
	if !strings.Contains(string(log), "rootfs import "+want+" --from-tar "+plain) {
		t.Errorf("want the digest-named import of the state-dir tarball (plain .tar), calls:\n%s", log)
	}
}

func TestResolveROCmWrongDigestTarballRefused(t *testing.T) {
	bin, _ := writeFakeHisn(t, 1, 0)
	state := t.TempDir()
	tarball := filepath.Join(state, "wakil-sandbox-rocm.tar.gz")
	if err := os.WriteFile(tarball, []byte("attacker-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveROCmRootfs(context.Background(), bin, state, testDigest(), "v0.8.21"); err == nil {
		t.Error("a tarball whose sha256 does not match the pinned digest must be refused")
	}
}

func TestResolveROCmEmptyDigestRefused(t *testing.T) {
	bin, _ := writeFakeHisn(t, 0, 0)
	if _, err := resolveROCmRootfs(context.Background(), bin, t.TempDir(), "", "v0.8.21"); err == nil {
		t.Error("empty compiled-in digest must be fail-closed (no dev fallback)")
	}
}
