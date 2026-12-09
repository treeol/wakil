package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/treeol/wakil/internal/exec"
)

func findWriterRecovery(workspace string) (string, error) {
	entries, err := os.ReadDir(workspace)
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".wakil-writer-stage-") {
			return entry.Name(), nil
		}
	}
	return "", nil
}

func (a *App) integrateWriterCandidate(ctx context.Context, plan *exec.PrivateWorkspacePlan, root *os.Root, job *parallelWriterJob, owned, changes writerTree) ([]writerCheckResult, writerTree, []string, error) {
	s := &a.parallelWriters
	if err := s.checks.lock(ctx); err != nil {
		return nil, nil, nil, err
	}
	defer s.checks.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}
	current, err := captureWriterOwned(root, job.files, job.masks...)
	if err != nil || !current.matches(owned, true) {
		return nil, nil, nil, fmt.Errorf("owned files changed since admission: %w", errors.Join(err, errors.New("stale candidate")))
	}
	var checks []writerCheckResult
	var outside []string
	var baseline writerTree
	if len(job.checks) != 0 {
		if err := s.mutation.lock(ctx); err != nil {
			return nil, nil, nil, err
		}
		baseline, err = readWriterTreeFiltered(ctx, root, job.masks)
		s.mutation.Unlock()
		if err != nil {
			return nil, nil, nil, err
		}
		c, err := newWriterCandidate(ctx, plan, job.sandboxID+"-checks")
		if err != nil {
			return nil, nil, nil, err
		}
		if err := writeWriterTree(ctx, c.root, baseline); err != nil {
			return nil, nil, nil, errors.Join(err, c.close())
		}
		checks, changes, outside, err = runParallelChecks(ctx, c, job, changes)
		if err := errors.Join(err, c.close()); err != nil {
			return checks, nil, outside, err
		}
	}
	if err := s.mutation.lock(ctx); err != nil {
		return checks, nil, outside, err
	}
	defer s.mutation.Unlock()
	if err := ctx.Err(); err != nil {
		return checks, nil, outside, err
	}
	s.mu.Lock()
	blocked := s.recovery != ""
	s.mu.Unlock()
	if blocked {
		return checks, nil, outside, errors.New("parallel writer apply blocked pending workspace recovery")
	}
	if baseline != nil {
		live, err := readWriterTreeFiltered(ctx, root, job.masks)
		if err != nil {
			return checks, nil, outside, err
		}
		if !live.matches(baseline, true) {
			return checks, nil, outside, errors.New("main workspace changed during checks; candidate not applied")
		}
	}
	current, err = captureWriterOwned(root, job.files, job.masks...)
	if err != nil || !current.matches(owned, true) {
		return checks, nil, outside, fmt.Errorf("owned files changed before apply: %w", errors.Join(err, errors.New("stale candidate")))
	}
	accepted, recovery, err := applyWriterChanges(root, job.files, owned, changes, job.masks...)
	if recovery != "" {
		s.mu.Lock()
		s.recovery = recovery
		s.mu.Unlock()
	}
	return checks, accepted, outside, err
}

func runParallelChecks(ctx context.Context, c *writerCandidate, job *parallelWriterJob, changes writerTree) ([]writerCheckResult, writerTree, []string, error) {
	for path, entry := range changes {
		if err := replaceWriterEntry(c.root, path, entry); err != nil {
			return nil, nil, nil, err
		}
	}
	baseline, err := readWriterTree(ctx, c.root)
	if err != nil {
		return nil, nil, nil, err
	}
	var checks []writerCheckResult
	for _, raw := range job.checks {
		cmd := strings.TrimSpace(raw)
		if cmd == "" {
			continue
		}
		res := executeWriterCheck(ctx, c.exe, cmd, false)
		checks = append(checks, res)
		if !res.Passed {
			return checks, nil, nil, fmt.Errorf("background writer check failed: %s", cmd)
		}
		if err := job.masks.checkAncestors(c.root, baseline); err != nil {
			return checks, nil, nil, err
		}
		if err := job.masks.checkAbsent(c.root); err != nil {
			return checks, nil, nil, err
		}
	}
	if err := c.stop(); err != nil {
		return checks, nil, nil, err
	}
	if err := job.masks.checkAncestors(c.root, baseline); err != nil {
		return checks, nil, nil, err
	}
	result, err := readWriterTreeWithMasks(ctx, c.root, job.masks, true)
	if err != nil {
		return checks, nil, nil, err
	}
	outside := filesOutsideListed(writerTreeChanges(baseline, result), job.files)
	for _, path := range job.files {
		e, err := writerOwnedEntry(result, path)
		if err != nil {
			return checks, nil, outside, err
		}
		if !e.sameContents(baseline[path]) {
			changes[path] = e
		}
	}
	return checks, changes, outside, nil
}

// applyWriterChanges pre-stages replacement files and copies before-images into
// a private journal in the same filesystem. It runs without cancellation once
// begun. Only staged owned paths are installed in the workspace.
func applyWriterChanges(root *os.Root, files []string, before, changes writerTree, masks ...string) (writerTree, string, error) {
	for path := range changes {
		if writerMasks(masks).intersects(path) {
			return nil, "", errWriterMaskedProposal
		}
	}
	journal := ".wakil-writer-stage-" + shortRandomHex(16)
	if err := root.Mkdir(journal, 0700); err != nil {
		return nil, "", err
	}
	keep := false
	defer func() {
		if !keep {
			_ = root.RemoveAll(journal)
		}
	}()
	type update struct {
		path, old, new string
		next           writerEntry
		parentInfo     os.FileInfo
	}
	var updates []update
	type recoveryEntry struct {
		Path, Before, Replacement, BeforeSHA256, AfterSHA256 string
	}
	var manifest []recoveryEntry
	accepted := make(writerTree, len(before))
	for path, entry := range before {
		accepted[path] = entry
	}
	for i, path := range files {
		next, ok := changes[path]
		if !ok || next.sameContents(before[path]) {
			continue
		}
		u := update{path: path, next: next}
		if before[path].info != nil {
			u.old = fmt.Sprintf("%s/%d.old", journal, i)
			if err := replaceWriterEntry(root, u.old, before[path]); err != nil {
				return nil, "", err
			}
		}
		if next.info != nil {
			u.new = fmt.Sprintf("%s/%d.new", journal, i)
			if err := replaceWriterEntry(root, u.new, next); err != nil {
				return nil, "", err
			}
			info, err := root.Lstat(u.new)
			if err != nil {
				return nil, "", err
			}
			u.next.info = info
		}
		updates = append(updates, u)
		manifest = append(manifest, recoveryEntry{path, u.old, u.new, fmt.Sprintf("%x", sha256.Sum256(before[path].data)), fmt.Sprintf("%x", sha256.Sum256(next.data))})
	}
	metadata, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, "", err
	}
	if err := root.WriteFile(journal+"/recovery.json", metadata, 0600); err != nil {
		return nil, "", err
	}
	current, err := captureWriterOwned(root, files, masks...)
	if err != nil || !current.matches(before, true) {
		return nil, "", fmt.Errorf("owned files changed during staging: %w", errors.Join(err, errors.New("stale candidate")))
	}
	masked := len(masks) != 0
	for i, u := range updates {
		if masked {
			updates[i].parentInfo = current[filepath.ToSlash(filepath.Dir(u.path))].info
		}
	}
	applyOne := func(u update, staged string) error {
		if masked {
			return writerMaskedUpdate(root, u.path, staged, u.parentInfo)
		}
		if staged != "" {
			return root.Rename(staged, u.path)
		}
		return root.Remove(u.path)
	}
	for i, u := range updates {
		err := applyOne(u, u.new)
		if err != nil {
			var undoErr error
			for j := i - 1; j >= 0; j-- {
				v := updates[j]
				info, statErr := root.Lstat(v.path)
				matches := v.new == "" && errors.Is(statErr, fs.ErrNotExist)
				if v.new != "" && statErr == nil && info.Mode() == v.next.info.Mode() && os.SameFile(info, v.next.info) {
					data, readErr := readWriterFileFiltered(root, v.path, info, int64(len(v.next.data)), masked)
					matches = readErr == nil && sha256.Sum256(data) == sha256.Sum256(v.next.data)
				}
				if !matches {
					undoErr = errors.Join(undoErr, fmt.Errorf("%s changed after apply; not overwritten", v.path))
					continue
				}
				if v.old != "" {
					undoErr = errors.Join(undoErr, applyOne(v, v.old))
				} else {
					undoErr = errors.Join(undoErr, applyOne(v, ""))
				}
			}
			if undoErr != nil {
				keep = true
				return nil, journal, fmt.Errorf("apply failed: %w; rollback failed: %w; before-images retained in %s", err, undoErr, journal)
			}
			return nil, "", fmt.Errorf("apply failed and was rolled back: %w", err)
		}
		accepted[u.path] = u.next
	}
	keep = true
	if rmErr := removeWriterJournal(root, journal); rmErr != nil {
		return accepted, journal, fmt.Errorf("changes applied, but failed to remove staging journal %s: %w", journal, rmErr)
	}
	return accepted, "", nil
}

// removeWriterJournal removes the staging journal after apply; overridden in tests.
var removeWriterJournal = func(root *os.Root, journal string) error {
	return root.RemoveAll(journal)
}
