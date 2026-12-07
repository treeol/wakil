package agent

import (
	"errors"
	"os"
	"strings"
)

var errWriterMaskedProposal = errors.New("background writer proposed a masked path")

type writerMasks []string

func (m writerMasks) covers(path string) bool {
	for _, mask := range m {
		if writerMaskComponentPrefix(path, mask) {
			return true
		}
	}
	return false
}

func (m writerMasks) intersects(path string) bool {
	for _, mask := range m {
		if writerMaskComponentPrefix(path, mask) || writerMaskComponentPrefix(mask, path) {
			return true
		}
	}
	return false
}

// checkAncestors detects removal or substitution of a mask ancestor in a candidate.
func (m writerMasks) checkAncestors(root *os.Root, baseline writerTree) error {
	if len(m) == 0 {
		return nil
	}
	for path, entry := range baseline {
		if !entry.info.IsDir() || !m.intersects(path) {
			continue
		}
		info, err := root.Lstat(path)
		if err != nil || !info.IsDir() || !os.SameFile(info, entry.info) {
			return errWriterMaskedProposal
		}
	}
	return nil
}

func (m writerMasks) checkAbsent(root *os.Root) error {
	for _, path := range m {
		if _, err := root.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return errWriterMaskedProposal
		}
	}
	return nil
}

// writerMaskComponentPrefix reports whether prefix is at or an ancestor of
// path, comparing whole components with strings.EqualFold.
func writerMaskComponentPrefix(path, prefix string) bool {
	pathParts := writerMaskParts(path)
	prefixParts := writerMaskParts(prefix)
	if len(prefixParts) > len(pathParts) {
		return false
	}
	for i, part := range prefixParts {
		if !strings.EqualFold(pathParts[i], part) {
			return false
		}
	}
	return true
}

func writerMaskParts(path string) []string {
	path = strings.Trim(path, "/")
	if path == "" || path == "." {
		return nil
	}
	return strings.Split(path, "/")
}
