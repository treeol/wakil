package wiring

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/treeol/wakil/internal/buildinfo"
	"github.com/treeol/wakil/internal/timeline"
)

// rocmStoreNameRe pins the digest form compiled into release binaries
// (a bare sha256 hex string, no "sha256:" prefix).
var sha256HexRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// rocmRootfsName derives the hisn rootfs store entry name from the
// tarball sha256 compiled into this binary: `wakil-rocm-<sha256[:12]>`
// [C2-B1]. The digest binds the name, so a pre-existing or stale store
// entry can never satisfy a different binary — an upgrade to a binary
// with a new digest never reuses a previous rootfs. The name is only a
// store key: the user approves the NAME "rocm"; the name's meaning is
// fixed by this binary's digest.
//
// An empty or malformed digest is fail-closed ([C2-B2]): dev/snapshot
// binaries carry no digest and `image:"rocm"` must be refused — there is
// no unpinned fallback, ever.
func rocmRootfsName(digest string) (string, error) {
	if !sha256HexRe.MatchString(digest) {
		return "", fmt.Errorf("this binary carries no pinned ROCm rootfs digest (empty compiled-in SandboxImageROCm); gpu.image \"rocm\" is refused — use a release build")
	}
	return "wakil-rocm-" + digest[:12], nil
}

// rocmTarballURL derives the pinned tarball's download URL from the
// binary's version and the release host — never from file content. Only
// a real release tag resolves; dev/snapshot binaries never download.
func rocmTarballURL(version string) (string, error) {
	v := buildinfo.ResolvedVersion()
	if version != "" {
		v = version
	}
	if !validReleaseTag(v) {
		return "", fmt.Errorf("no release tag (%q): cannot locate the pinned ROCm rootfs tarball for this binary", v)
	}
	return "https://github.com/treeol/wakil/releases/download/" + v + "/wakil-sandbox-rocm-" + v + "-linux-amd64.tar.gz", nil
}

// validReleaseTag reports whether v is a vMAJOR.MINOR.PATCH[-prerelease]
// tag (the only form the release workflow publishes). GoReleaser snapshot
// versions ("v0.8.21-42-gabcdef123…", i.e. a numeric count then "-g" and a
// hex commit) are rejected: no such release exists, so the download URL
// would 404 anyway — fail here instead, before any network call.
func validReleaseTag(v string) bool {
	if len(v) < 6 || v[0] != 'v' {
		return false
	}
	// Strictly digits.digits.digits with optional pre-release suffix.
	body := v[1:]
	parts := 0
	for i := 0; i < len(body); i++ {
		c := body[i]
		if c == '.' {
			parts++
			continue
		}
		if c == '-' && parts == 2 {
			// Pre-release suffix (semver: dotted identifiers). Reject
			// the goreleaser snapshot shape "-<count>-g<hex>".
			suffix := body[i+1:]
			if !regexp.MustCompile(`^[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*$`).MatchString(suffix) {
				return false
			}
			return !regexp.MustCompile(`^[0-9]+-g[0-9a-f]+$`).MatchString(suffix)
		}
		if c < '0' || c > '9' {
			return false
		}
	}
	return parts == 2
}

// resolveROCmRootfs ensures the ROCm rootfs store entry for THIS binary
// exists and returns its store name. It is called only AFTER file+GPU
// approval (a caller with an unapproved GPU never reaches it), so an
// unapproved project never triggers a download.
//
// Resolution order (plan §"Tarball resolution order"), every tarball
// step sha256-verified against the pinned digest before use:
//  1. `hisn rootfs path <name>` succeeds → the digest-named entry exists → use it.
//  2. A tarball at the Wakil state dir (user-owned 0700 dir, same trust
//     as the approval store) → verify → `hisn rootfs import --from-tar`.
//  3. Download from the release host (URL derived from the binary's
//     version, never from file content) → verify → import.
func resolveROCmRootfs(ctx context.Context, hisnBinary, stateDir, digest, version string) (string, error) {
	name, err := rocmRootfsName(digest)
	if err != nil {
		return "", err
	}
	if err := hisnRootfsExists(ctx, hisnBinary, name); err == nil {
		return name, nil
	}
	tarball := filepath.Join(stateDir, "wakil-sandbox-rocm.tar.gz")
	if _, err := os.Stat(tarball); err == nil {
		if err := verifyTarball(tarball, digest); err != nil {
			// Stale tarball from a previous version: delete it and fall
			// through to download. A wrong-digest tarball must not brick
			// upgrades — the user cannot manually delete it from inside a
			// sandboxed session.
			_ = os.Remove(tarball)
		} else {
			return importTarball(ctx, hisnBinary, name, tarball)
		}
	}
	url, err := rocmTarballURL(version)
	if err != nil {
		return "", err
	}
	end := timeline.Begin("download pinned ROCm rootfs tarball")
	if err := downloadTarball(ctx, url, tarball, digest); err != nil {
		end()
		return "", err
	}
	end()
	if err := verifyTarball(tarball, digest); err != nil {
		return "", err
	}
	return importTarball(ctx, hisnBinary, name, tarball)
}

func hisnRootfsExists(ctx context.Context, hisnBinary, name string) error {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return exec.CommandContext(cctx, hisnBinary, "rootfs", "path", name).Run()
}

// verifyTarball streams the file and compares its sha256 to the pinned
// digest. It is the acceptance criterion for every tarball source.
func verifyTarball(path, digest string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("wakil-sandbox-rocm tarball: %w", err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("wakil-sandbox-rocm tarball: %w", err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != digest {
		return fmt.Errorf("wakil-sandbox-rocm tarball sha256 %s does not match the pinned digest %s — refusing to import", got, digest)
	}
	return nil
}

func importTarball(ctx context.Context, hisnBinary, name, tarball string) (string, error) {
	plain, err := resolvePlainTar(tarball)
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(plain) }()
	cctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(cctx, hisnBinary, "rootfs", "import", name, "--from-tar", plain).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("hisn rootfs import %s --from-tar %s: %w: %s", name, plain, err, string(out))
	}
	return name, nil
}

// resolvePlainTar maps the pinned *.tar.gz to the plain tar hisn's
// `rootfs import --from-tar` expects: hisn opens the file directly
// (tar::Archive::new) and does NOT decompress gzip (verified 2026-12-03 on
// smaragd with hisn 0.7.1: every .tar.gz fails "numeric field did not have
// utf-8 text" / "failed to read entire block"). The release workflow
// publishes *.tar.gz (`docker export | gzip`); this unwraps it to a unique
// temp file beside the pinned file (same uid, 0600, same dir — never into a
// store position hisn walks). A plain tar resolves to itself.
// The digest still pins the .tar.gz bytes; the .tar is a derived
// decompression of verified bytes, removed on the import's success by the
// caller when the store entry now exists. Unknown extensions fail closed.
//
// The temp file name is unique (os.CreateTemp), so two concurrent
// `resolveROCmRootfs` calls do not overwrite each other's plain tar
// (C3 review B6: the old fixed-name `wakil-sandbox-rocm.tar` could race).
func resolvePlainTar(tarball string) (string, error) {
	if strings.HasSuffix(tarball, ".tar") {
		return tarball, nil
	}
	if !strings.HasSuffix(tarball, ".tar.gz") {
		return "", fmt.Errorf("wakil-sandbox-rocm tarball: unexpected extension in %s (want .tar.gz or .tar)", tarball)
	}
	f, err := os.Open(tarball)
	if err != nil {
		return "", fmt.Errorf("wakil-sandbox-rocm tarball: %w", err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return "", fmt.Errorf("wakil-sandbox-rocm tarball: decompress: %w", err)
	}
	defer gz.Close()
	tmp, err := os.CreateTemp(filepath.Dir(tarball), ".rocm-plain-*.tar")
	if err != nil {
		return "", fmt.Errorf("wakil-sandbox-rocm plain tar: %w", err)
	}
	tmpName := tmp.Name()
	// Clean up the temp file ONLY on error — the caller (importTarball)
	// owns the returned file and defers its own os.Remove.
	success := false
	defer func() {
		if !success {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := io.Copy(tmp, gz); err != nil {
		tmp.Close()
		return "", fmt.Errorf("wakil-sandbox-rocm plain tar: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("wakil-sandbox-rocm plain tar: %w", err)
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return "", fmt.Errorf("wakil-sandbox-rocm plain tar: %w", err)
	}
	success = true
	return tmpName, nil
}

// downloadTarball fetches the pinned tarball to a temp file beside the
// destination and renames it into place only on success. The caller
// verifies the digest before importing.
func downloadTarball(ctx context.Context, url, dest, digest string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("download ROCm rootfs tarball: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("download ROCm rootfs tarball %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download ROCm rootfs tarball %s: HTTP %d", url, resp.StatusCode)
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".wakil-sandbox-rocm-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), resp.Body); err != nil {
		tmp.Close()
		return fmt.Errorf("download ROCm rootfs tarball: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	// Verify BEFORE the file lands at its final name: a wrong-digest
	// download must never be readable as a valid tarball by another
	// step (hisn rootfs import --from-tar would extract attacker bytes).
	if got := hex.EncodeToString(h.Sum(nil)); got != digest {
		return fmt.Errorf("downloaded ROCm rootfs tarball sha256 %s does not match the pinned digest %s — refusing", got, digest)
	}
	return os.Rename(tmpName, dest)
}
