package wiring

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/treeol/wakil/internal/sandbox/hisn"
)

// privateHisnWorkspaceMasks validates a masked Hisn configuration and returns
// the workspace mask plan as paths relative to opts.HostCwd. It uses only
// path validation and no-follow metadata (Lstat, plus EvalSymlinks on the
// root only); it never reads masked file contents and never resolves mask
// targets. Error messages are generic and contain no paths.
func privateHisnWorkspaceMasks(opts hisn.Options) ([]string, error) {
	if opts.Surface.Profile != "" {
		return nil, errors.New("background writer cannot verify masks in a named profile")
	}
	masks := opts.Surface.Mask
	if len(masks) == 0 {
		return nil, nil
	}
	if opts.SigningKey != "" {
		return nil, errors.New("masked workspace cannot use signing")
	}
	if opts.Surface.Rootfs != "" || opts.Rootfs != "" {
		return nil, errors.New("masked workspace cannot use a custom rootfs")
	}
	if !isCanonicalAbsPath(opts.HostCwd) {
		return nil, errors.New("masked workspace requires an absolute workspace path")
	}
	hostInfo, err := os.Lstat(opts.HostCwd)
	if err != nil {
		return nil, errors.New("masked workspace root is unavailable")
	}
	if hostInfo.Mode()&os.ModeSymlink != 0 || !hostInfo.IsDir() {
		return nil, errors.New("masked workspace root is not a safe directory")
	}
	canonicalRoot, err := filepath.EvalSymlinks(opts.HostCwd)
	if err != nil {
		return nil, errors.New("masked workspace root cannot be resolved")
	}
	if canonicalRoot != filepath.Clean(opts.HostCwd) {
		return nil, errors.New("masked workspace root is not canonical")
	}
	// The private profile has no inherited RO/RW mounts, grants or persistent
	// home. Its only explicit bind is the fresh private checkout, not this root.
	// Bound default sources conservatively as whole trees: hisn v0.6.7
	// mounts the toolchain recursively and binds individual entries under /etc.
	binds := []string{"/usr", "/bin", "/sbin", "/lib", "/lib32", "/lib64", "/opt", "/nix", "/etc"}
	for _, bind := range binds {
		resolved, err := filepath.EvalSymlinks(bind)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("background writer cannot resolve host bind %s", bind)
		}
		if overlapsHisnBind(canonicalRoot, bind) || (err == nil && overlapsHisnBind(canonicalRoot, resolved)) {
			return nil, fmt.Errorf("background writer cannot isolate masked workspace from host bind %s", bind)
		}
	}
	hostCwd := canonicalRoot
	relative := make([]string, 0, len(masks))
	for _, m := range masks {
		if !isCanonicalAbsPath(m) {
			return nil, errors.New("masked workspace contains a non-canonical mask path")
		}
		if m == string(filepath.Separator) || m == "/" {
			return nil, errors.New("masked workspace cannot mask the filesystem root")
		}
		if !isInsideDir(m, hostCwd) {
			return nil, errors.New("masked workspace mask lies outside the workspace")
		}
		// hostCwd itself is not a maskable entry; masks must be strictly inside it.
		if m == hostCwd {
			return nil, errors.New("masked workspace cannot mask the workspace root")
		}
		rel, err := filepath.Rel(hostCwd, m)
		if err != nil || rel == "." || rel == "" || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil, errors.New("masked workspace mask lies outside the workspace")
		}
		if err := validateMaskPathMetadata(hostCwd, rel); err != nil {
			return nil, err
		}
		relative = append(relative, rel)
	}
	return relative, nil
}

// overlapsHisnBind also rejects a workspace containing a bind source: a
// masked file or subtree inside that workspace could overlap the source.
func overlapsHisnBind(root, bind string) bool {
	return root == bind || isInsideDir(root, bind) || isInsideDir(bind, root)
}

// validateMaskPathMetadata rejects symlinks and nonsafe types on every
// in-workspace ancestor and on the target itself, using Lstat only. A
// nonexistent target (or ancestor) is allowed; creation is rejected later
// at apply time.
func validateMaskPathMetadata(root, rel string) error {
	parts := strings.Split(rel, string(filepath.Separator))
	cur := root
	for i, part := range parts {
		if part == "" || part == "." || part == ".." {
			return errors.New("masked workspace contains a non-canonical mask path")
		}
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return errors.New("masked workspace path cannot be checked")
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return errors.New("masked workspace path is a symlink")
		}
		if i == len(parts)-1 {
			if !info.IsDir() && !info.Mode().IsRegular() {
				return errors.New("masked workspace path is not a safe file or directory")
			}
		} else if !info.IsDir() {
			return errors.New("masked workspace ancestor is not a safe directory")
		}
	}
	return nil
}

// isCanonicalAbsPath reports whether p is an absolute, clean path. It rejects
// relative, uncleaned, or otherwise non-canonical forms.
func isCanonicalAbsPath(p string) bool {
	if p == "" || !filepath.IsAbs(p) {
		return false
	}
	if filepath.Clean(p) != p {
		return false
	}
	// filepath.Clean preserves a trailing slash only for root; reject it explicitly.
	if len(p) > 1 && strings.HasSuffix(p, string(filepath.Separator)) {
		return false
	}
	return true
}

// isInsideDir reports whether p is inside dir (dir itself is not inside dir).
func isInsideDir(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	if err != nil {
		return false
	}
	if rel == "." || rel == "" {
		return false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}
