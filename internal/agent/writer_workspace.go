package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/treeol/wakil/internal/exec"
)

// A parallel writer's filesystem view is an independent byte copy, not a Git
// worktree. Directory entries and unsupported entries are tracked separately so
// an unlisted symlink or empty directory can't disappear from the change report.
const (
	writerWorkspaceMaxEntries = 40_000
	writerWorkspaceMaxBytes   = 128 << 20
)

type writerEntry struct {
	info fs.FileInfo
	data []byte
	link string
}

type writerTree map[string]writerEntry

func (e writerEntry) sameContents(other writerEntry) bool {
	if e.info == nil || other.info == nil {
		return e.info == nil && other.info == nil
	}
	return e.info.Mode() == other.info.Mode() && e.link == other.link && bytes.Equal(e.data, other.data)
}

// Restrict declarations to ASCII bytes, avoiding filesystem-specific Unicode
// fold/normalization aliases. Workspace copies may contain Unicode names.
func validWriterDeclaration(path string) bool {
	for _, r := range path {
		if r < ' ' || r >= 127 {
			return false
		}
	}
	return validWriterPath(path)
}

func validWriterPath(path string) bool {
	if path == "." || !fs.ValidPath(path) || strings.ContainsAny(path, "\\\x00\x1b\r\n") {
		return false
	}
	for part := range strings.SplitSeq(path, "/") {
		if strings.EqualFold(part, ".git") {
			return false
		}
	}
	return true
}

// readWriterTree reads only via a root handle. Special files and symlinks are
// never opened for reading. A symlink is metadata only and is not copied.
func readWriterTree(ctx context.Context, root *os.Root) (writerTree, error) {
	return readWriterTreeFiltered(ctx, root, nil)
}

func readWriterTreeFiltered(ctx context.Context, root *os.Root, masks writerMasks) (writerTree, error) {
	return readWriterTreeWithMasks(ctx, root, masks, false)
}

func readWriterTreeWithMasks(ctx context.Context, root *os.Root, masks writerMasks, reject bool) (writerTree, error) {
	masked := len(masks) > 0
	tree := make(writerTree)
	remaining := int64(writerWorkspaceMaxBytes)
	err := fs.WalkDir(root.FS(), ".", func(path string, dirent fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if path == "." {
			return nil
		}
		if masked && masks.covers(path) {
			if reject {
				return errWriterMaskedProposal
			}
			if dirent.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if masked && masks.intersects(path) && !dirent.IsDir() {
			if reject {
				return errWriterMaskedProposal
			}
			return errors.New("background writer found an unsafe mask ancestor")
		}
		if strings.EqualFold(path, exec.ProtectedSandboxFile) {
			if dirent.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !validWriterPath(path) {
			if strings.EqualFold(filepath.Base(path), ".git") {
				info, err := root.Lstat(path)
				if err != nil {
					return err
				}
				if info.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			return fmt.Errorf("unsupported workspace path %q", path)
		}
		if len(tree) >= writerWorkspaceMaxEntries {
			return fmt.Errorf("workspace exceeds %d entries", writerWorkspaceMaxEntries)
		}
		info, err := root.Lstat(path)
		if err != nil {
			return err
		}
		entry := writerEntry{info: info}
		switch {
		case info.Mode().IsRegular():
			if masked && !writerSingleLink(info) {
				return fmt.Errorf("%q is not a regular single-link file", path)
			}
			if info.Size() > remaining {
				return fmt.Errorf("workspace exceeds %d bytes", writerWorkspaceMaxBytes)
			}
			entry.data, err = readWriterFileFiltered(root, path, info, remaining, masked)
			remaining -= int64(len(entry.data))
		case info.Mode()&os.ModeSymlink != 0:
			entry.link, err = root.Readlink(path)
		}
		if err != nil {
			return err
		}
		tree[path] = entry
		return nil
	})
	return tree, err
}

func readWriterFile(root *os.Root, path string, expected fs.FileInfo, limit int64) ([]byte, error) {
	return readWriterFileFiltered(root, path, expected, limit, false)
}

func readWriterFileFiltered(root *os.Root, path string, expected fs.FileInfo, limit int64, checkSingleLink bool) ([]byte, error) {
	var f *os.File
	var err error
	if checkSingleLink {
		f, err = openWriterMaskedPath(root, path, os.O_RDONLY|writerNonblock)
	} else {
		f, err = openWriterFile(root, path)
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || !os.SameFile(info, expected) {
		return nil, fmt.Errorf("%q changed while opening", path)
	}
	if checkSingleLink && !writerSingleLink(info) {
		return nil, fmt.Errorf("%q is not a regular single-link file", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	info, err = f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() != int64(len(data)) || info.ModTime() != expected.ModTime() || int64(len(data)) > limit {
		return nil, fmt.Errorf("%q changed during snapshot or exceeded copy limit", path)
	}
	return data, nil
}

func writeWriterTree(ctx context.Context, root *os.Root, tree writerTree) error {
	for path, entry := range tree {
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.info.IsDir() {
			if err := root.MkdirAll(path, 0700); err != nil {
				return err
			}
		}
	}
	for path, entry := range tree {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !entry.info.Mode().IsRegular() {
			continue
		}
		if err := root.WriteFile(path, entry.data, entry.info.Mode().Perm()); err != nil {
			return err
		}
		if err := root.Chmod(path, entry.info.Mode().Perm()); err != nil {
			return err
		}
	}
	return nil
}

func writerOwnedEntry(tree writerTree, path string) (writerEntry, error) {
	for parent := filepath.ToSlash(filepath.Dir(path)); parent != "."; parent = filepath.ToSlash(filepath.Dir(parent)) {
		if e := tree[parent]; e.info == nil || !e.info.IsDir() {
			return writerEntry{}, fmt.Errorf("%q has an absent or unsafe parent %q", path, parent)
		}
	}
	e := tree[path]
	if e.info != nil && (!e.info.Mode().IsRegular() || !writerSingleLink(e.info)) {
		return writerEntry{}, fmt.Errorf("%q is not a regular single-link file", path)
	}
	return e, nil
}

func exactWriterPath(root *os.Root, path string) error {
	dir := filepath.ToSlash(filepath.Dir(path))
	entries, err := fs.ReadDir(root.FS(), dir)
	if err != nil {
		return err
	}
	base := filepath.Base(path)
	for _, entry := range entries {
		if entry.Name() == base {
			return nil
		}
		if strings.EqualFold(entry.Name(), base) {
			return fmt.Errorf("%q aliases existing path %q", path, entry.Name())
		}
	}
	return fs.ErrNotExist
}

func captureWriterOwned(root *os.Root, files []string, masks ...string) (writerTree, error) {
	tree := make(writerTree, len(files))
	remaining := int64(writerWorkspaceMaxBytes)
	for _, path := range files {
		if writerMasks(masks).intersects(path) {
			return nil, errWriterMaskedProposal
		}
		for parent := filepath.ToSlash(filepath.Dir(path)); parent != "."; parent = filepath.ToSlash(filepath.Dir(parent)) {
			if len(masks) != 0 {
				f, err := openWriterMaskedPath(root, parent, os.O_RDONLY|writerNonblock)
				if err != nil {
					return nil, fmt.Errorf("cannot safely resolve background writer path: %w", err)
				}
				_ = f.Close()
			}
			if err := exactWriterPath(root, parent); err != nil {
				return nil, err
			}
			info, err := root.Lstat(parent)
			if err != nil || !info.IsDir() {
				return nil, fmt.Errorf("%q has an absent or unsafe parent %q", path, parent)
			}
			tree[parent] = writerEntry{info: info}
		}
		info, err := root.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			tree[path] = writerEntry{}
			continue
		}
		if err != nil {
			return nil, err
		}
		if err := exactWriterPath(root, path); err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() || !writerSingleLink(info) {
			return nil, fmt.Errorf("%q is not a regular single-link file", path)
		}
		data, err := readWriterFileFiltered(root, path, info, remaining, len(masks) != 0)
		if err != nil {
			return nil, err
		}
		remaining -= int64(len(data))
		tree[path] = writerEntry{info: info, data: data}
	}
	return tree, nil
}

func (tree writerTree) matches(other writerTree, identity bool) bool {
	if len(tree) != len(other) {
		return false
	}
	for path, entry := range tree {
		x, ok := other[path]
		if !ok || !entry.sameContents(x) || (identity && entry.info != nil && !os.SameFile(entry.info, x.info)) {
			return false
		}
	}
	return true
}

func writerTreeChanges(before, after writerTree) []string {
	var result []string
	for path, entry := range before {
		if !entry.sameContents(after[path]) {
			result = append(result, path)
		}
	}
	for path := range after {
		if _, ok := before[path]; !ok {
			result = append(result, path)
		}
	}
	slices.Sort(result)
	return result
}

// replaceWriterEntry operates only on a private candidate. Live updates stage
// and journal their writes separately.
func replaceWriterEntry(root *os.Root, path string, entry writerEntry) error {
	if entry.info == nil {
		if err := root.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := root.WriteFile(path, entry.data, entry.info.Mode().Perm()); err != nil {
		return err
	}
	return root.Chmod(path, entry.info.Mode().Perm())
}
