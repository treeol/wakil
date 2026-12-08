package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/exec"
)

const parallelWriterHistoryLimit = 12

type parallelWriterState struct {
	mu       sync.Mutex // Reservations, cancellation and revision history.
	mutation writerGate // Main managed writes and final compare/apply.
	checks   writerGate // Check candidates run serially, including their apply.
	stopping bool
	epoch    uint64
	recovery string
	active   map[string]*parallelWriterJob
	history  map[string]*parallelWriterRevision
	order    []string
}

// writerGate lets a cancelled worker leave a managed lock queue before apply.
// This also prevents /model writer off from waiting on an unrelated approval.
type writerGate struct {
	once sync.Once
	slot chan struct{}
}

func (g *writerGate) lock(ctx context.Context) error {
	g.once.Do(func() { g.slot = make(chan struct{}, 1) })
	select {
	case g.slot <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *writerGate) Lock()   { _ = g.lock(context.Background()) }
func (g *writerGate) Unlock() { <-g.slot }

type parallelWriterJob struct {
	op          *asyncOp
	cancel      context.CancelFunc
	files       []string
	checks      []string
	masks       writerMasks
	model, spec string
	round       int
	maxRounds   int
	sandboxID   string
	prior       *parallelWriterRevision
	child       *App
}

type parallelWriterRevision struct {
	files, checks []string
	model, spec   string
	round         int
	maxRounds     int
	accepted      writerTree
}

// RunningWriterLabels returns a sorted snapshot for the session status bar.
func (a *App) RunningWriterLabels() []string {
	s := &a.parallelWriters
	s.mu.Lock()
	defer s.mu.Unlock()
	var labels []string
	for _, job := range s.active {
		labels = append(labels, job.op.id+": "+strings.Join(job.files, ", "))
	}
	slices.Sort(labels)
	return labels
}

// BackgroundWriterJobs returns the admitted write and revision job count.
func (a *App) BackgroundWriterJobs() int {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	return a.backgroundWriterJobs
}

func (a *App) hasParallelWriters() bool {
	s := &a.parallelWriters
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.active) != 0 || s.recovery != ""
}

func (a *App) clearStaleWriterRecovery(rootPath string) {
	if rootPath == "" {
		return
	}
	s := &a.parallelWriters
	s.mu.Lock()
	rec := s.recovery
	s.mu.Unlock()
	if rec == "" {
		return
	}
	if _, err := os.Stat(filepath.Join(rootPath, rec)); errors.Is(err, fs.ErrNotExist) {
		s.mu.Lock()
		if s.recovery == rec {
			s.recovery = ""
		}
		s.mu.Unlock()
	}
}

func (a *App) stopParallelWriters() {
	s := &a.parallelWriters
	s.mu.Lock()
	s.stopping = true
	s.epoch++
	jobs := make([]*parallelWriterJob, 0, len(s.active))
	for _, job := range s.active {
		job.cancel()
		jobs = append(jobs, job)
	}
	s.mu.Unlock()
	for _, job := range jobs {
		<-job.op.done
	}
	if a.Exec != nil {
		if _, ok := a.Exec.(exec.PrivateWorkspaceHost); ok {
			a.clearStaleWriterRecovery(a.Exec.WorkspaceRoot())
		}
	}
	s.mu.Lock()
	s.history, s.order = nil, nil
	s.stopping = false
	s.mu.Unlock()
}

func writerPathsOverlap(a, b string) bool {
	// Treat case variants as aliases even on case-sensitive workspaces.
	a, b = strings.ToLower(a), strings.ToLower(b)
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func (s *parallelWriterState) conflictLocked(paths []string) string {
	for _, job := range s.active {
		for _, held := range job.files {
			for _, path := range paths {
				if path == "." || writerPathsOverlap(held, path) {
					return fmt.Sprintf("%q conflicts with %q held by %s", path, held, job.op.id)
				}
			}
		}
	}
	return ""
}

func writerManagedMutation(name, raw string) ([]string, bool) {
	var args struct {
		Path string `json:"path"`
		Src  string `json:"src"`
		Dst  string `json:"dst"`
	}
	switch name {
	case "apply_skill_template":
		return nil, true // Unknown effect set; do not overlap reserved files.
	case "write_file", "write_binary_file", "edit_file", "delete_file", "move_file":
		if json.Unmarshal([]byte(raw), &args) != nil {
			return nil, true
		}
		if name == "move_file" {
			return []string{args.Src, args.Dst}, true
		}
		return []string{args.Path}, true
	default:
		return nil, false
	}
}

// writerMutationConflict is called under the managed mutation gate.
func (a *App) writerMutationConflict(ctx context.Context, paths []string) string {
	if a.Exec != nil {
		if _, ok := a.Exec.(exec.PrivateWorkspaceHost); ok {
			a.clearStaleWriterRecovery(a.Exec.WorkspaceRoot())
		}
	}
	s := &a.parallelWriters
	s.mu.Lock()
	if s.recovery != "" {
		s.mu.Unlock()
		return "ERROR: workspace mutation blocked pending writer recovery"
	}
	if len(s.active) == 0 {
		s.mu.Unlock()
		return ""
	}
	// The mutation lock prevents a final apply throughout this check and
	// the subsequent tool mutation. Keep path-resolution I/O off s.mu.
	conflict := func(path string) string {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.conflictLocked([]string{path})
	}
	s.mu.Unlock()
	if len(paths) == 0 || a.Exec == nil {
		return "ERROR: mutation has no known paths while a background writer holds files"
	}
	root := a.Exec.WorkspaceRoot()
	for _, raw := range paths {
		lexical := raw
		if !filepath.IsAbs(lexical) {
			lexical = filepath.Join(root, lexical)
		}
		if rel, err := filepath.Rel(root, lexical); err == nil {
			if msg := conflict(filepath.ToSlash(rel)); msg != "" {
				return "ERROR: " + msg
			}
		}
		canon, err := a.Exec.ConfinePath(ctx, raw)
		if err != nil {
			return "ERROR: cannot resolve mutation path while background writers are active: " + err.Error()
		}
		if rel, err := filepath.Rel(root, canon); err == nil {
			if msg := conflict(filepath.ToSlash(rel)); msg != "" {
				return "ERROR: " + msg
			}
		}
	}
	return ""
}

func (a *App) startParallelWriter(ctx context.Context, model, spec string, files, checks []string, previous string) string {
	host, ok := a.Exec.(exec.PrivateWorkspaceHost)
	if !ok {
		return "ERROR: background write requires an independent writer sandbox; shared workspace fallback is disabled; run the writer in the foreground"
	}
	if !a.writerMu.TryLock() {
		return "ERROR: a synchronous writer is running"
	}
	defer a.writerMu.Unlock()
	if a.ConfirmBackgroundWriter == nil {
		return "ERROR: background writers require a noninteractive session approval gate"
	}
	if a.Exec != nil {
		if _, ok := a.Exec.(exec.PrivateWorkspaceHost); ok {
			a.clearStaleWriterRecovery(a.Exec.WorkspaceRoot())
		}
	}
	s := &a.parallelWriters
	job := &parallelWriterJob{model: model, spec: spec, files: slices.Clone(files), checks: slices.Clone(checks), round: 1, maxRounds: a.Cfg.EffectiveWriterMaxRounds()}
	s.mu.Lock()
	epoch := s.epoch
	if previous != "" {
		job.prior = s.history[previous]
		if job.prior == nil {
			s.mu.Unlock()
			return fmt.Sprintf("ERROR: no successful background writer job %q available to revise", previous)
		}
		p := job.prior
		job.files, job.checks, job.round, job.maxRounds = p.files, p.checks, p.round+1, p.maxRounds
		if job.round > job.maxRounds {
			s.mu.Unlock()
			return fmt.Sprintf("ERROR: background writer %s reached its round cap (%d)", previous, job.maxRounds)
		}
		job.spec = fmt.Sprintf("Revise successful background job %s. Original task: %s\nRevision notes: %s", previous, p.spec, spec)
	}
	s.mu.Unlock()
	if len(job.files) == 0 {
		return "ERROR: background write requires a nonempty list of workspace-relative files"
	}
	for i, path := range job.files {
		if writerPathsOverlap(exec.ProtectedSandboxFile, path) {
			return fmt.Sprintf("ERROR: %q is protected sandbox configuration", path)
		}
		if !validWriterDeclaration(path) || strings.HasPrefix(path, ".wakil-writer-stage-") {
			return fmt.Sprintf("ERROR: invalid owned file path %q", path)
		}
		for _, other := range job.files[:i] {
			if writerPathsOverlap(path, other) {
				return fmt.Sprintf("ERROR: owned paths %q and %q conflict", path, other)
			}
		}
	}
	refuse := func() string {
		if s.stopping || s.recovery != "" {
			return "ERROR: parallel writer is stopping or blocked pending workspace recovery"
		}
		if s.epoch != epoch {
			return "ERROR: parallel writer was reset during admission"
		}
		if conflict := s.conflictLocked(job.files); conflict != "" {
			return "ERROR: " + conflict
		}
		if len(s.active) >= a.Cfg.EffectiveWriterMaxParallel() {
			return "ERROR: roles.writer.max_parallel reached"
		}
		if previous != "" && s.history[previous] != job.prior {
			return "ERROR: previous writer job is no longer revisable"
		}
		return ""
	}
	s.mu.Lock()
	msg := refuse()
	s.mu.Unlock()
	if msg != "" {
		return msg
	}
	plan, err := host.PlanPrivateWorkspace()
	if err != nil {
		return "ERROR: " + err.Error() + "; run the writer in the foreground"
	}
	if plan == nil {
		return "ERROR: background writer requires an independent writer sandbox; shared workspace fallback is disabled; run the writer in the foreground"
	}
	rootPath := a.Exec.WorkspaceRoot()
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return fmt.Sprintf("ERROR: open background writer workspace: %v; run the writer in the foreground", err)
	}
	defer root.Close()
	if err := plan.ValidateSource(root); err != nil {
		return "ERROR: " + err.Error() + "; run the writer in the foreground"
	}
	job.masks = plan.Masks()
	if len(job.masks) != 0 {
		probe, err := openWriterMaskedPath(root, ".", os.O_RDONLY)
		if err != nil {
			return "ERROR: background writer requires safe path resolution (Linux openat2); run the writer in the foreground"
		}
		_ = probe.Close()
	}
	for _, mask := range job.masks {
		if !validWriterPath(mask) {
			return "ERROR: background writer cannot validate workspace masks"
		}
	}
	for _, path := range job.files {
		if job.masks.intersects(path) {
			return "ERROR: background writer owned files overlap a masked path"
		}
	}
	s.mutation.Lock()
	journal, err := findWriterRecovery(rootPath)
	s.mutation.Unlock()
	if err != nil {
		return "ERROR: " + err.Error()
	}
	if journal != "" {
		return "ERROR: a background writer recovery journal requires inspection: " + journal
	}
	owned, err := captureWriterOwned(root, job.files, job.masks...)
	if err != nil {
		return "ERROR: " + err.Error()
	}
	if job.prior != nil && !owned.matches(job.prior.accepted, true) {
		return "ERROR: background writer revision has stale files"
	}

	if a.Client != nil && a.Client.Kind == config.EndpointKindIlmProxy && a.EffectiveWriterEndpoint() == "" {
		a.stateMu.RLock()
		selected := a.SelectedBackend
		a.stateMu.RUnlock()
		if !a.ensureSubagentConsent(selected) {
			return "ERROR: writer call declined (external backend consent not granted)"
		}
	}
	if !a.roleConsentOK("writer") {
		return "ERROR: writer call declined (external backend consent not granted)"
	}
	for _, raw := range job.checks {
		cmd := strings.TrimSpace(raw)
		if cmd == "" {
			continue
		}
		if msg := a.signingBypassMsg(cmd); msg != "" {
			return "ERROR: " + msg
		}
		read := IsReadOnlyShell(cmd)
		detail := fmt.Sprintf("$ %s\n  (isolated background writer check)", cmd)
		if !(read && a.Consent().AllowReads) && (a.Confirm == nil || !a.Confirm("run_shell", "Run background writer check?", detail, read)) {
			return fmt.Sprintf("ERROR: background writer check declined: %s", cmd)
		}
	}
	if err := ctx.Err(); err != nil {
		return "ERROR: " + err.Error()
	}
	if a.EffectiveWriterModel() != model {
		return "ERROR: writer configuration changed during admission"
	}
	view, backend, ok := a.writerEndpointSnapshot()
	if !ok {
		return "ERROR: writer call declined (external backend consent not granted)"
	}
	s.mutation.Lock()
	defer s.mutation.Unlock()
	s.mu.Lock()
	if msg := refuse(); msg != "" {
		s.mu.Unlock()
		return msg
	}
	tool := "write"
	if previous != "" {
		tool = "revise"
	}
	op, why := a.registerAsyncOp(tool, "writer: "+strings.Join(job.files, ", "))
	if op == nil {
		s.mu.Unlock()
		return "ERROR: background writer async queue " + why
	}
	jobCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.Cfg.EffectiveWriterTimeout())
	job.op, job.cancel = op, cancel
	job.sandboxID = NewChatID()
	if s.active == nil {
		s.active = make(map[string]*parallelWriterJob)
	}
	s.active[op.id] = job
	a.stateMu.Lock()
	if previous == "" {
		a.writerCalls++
	} else {
		a.writerRevisions++
	}
	a.backgroundWriterJobs++
	a.stateMu.Unlock()
	s.mu.Unlock()
	job.child = a.buildWriterChildWithExecutor(ctx, job.model, job.files, op.id, nil, a.ConfirmBackgroundWriter, view, backend)
	go a.runParallelWriter(jobCtx, plan, rootPath, job, owned)
	return fmt.Sprintf("queued as %s (background writer: %s) — collect with wait_for_completion or check_pending", op.id, strings.Join(job.files, ", "))
}

func (a *App) runParallelWriter(ctx context.Context, plan *exec.PrivateWorkspacePlan, rootPath string, job *parallelWriterJob, owned writerTree) {
	defer job.cancel()
	op := job.op
	op.mu.Lock()
	op.startedAt = time.Now()
	op.mu.Unlock()
	result, revision, err := a.parallelWriterCandidate(ctx, plan, rootPath, job, owned)
	s := &a.parallelWriters
	s.mu.Lock()
	delete(s.active, op.id)
	if revision != nil && !s.stopping && err == nil {
		if s.history == nil {
			s.history = make(map[string]*parallelWriterRevision)
		}
		s.history[op.id] = revision
		s.order = append(s.order, op.id)
		if len(s.order) > parallelWriterHistoryLimit {
			delete(s.history, s.order[0])
			s.order = s.order[1:]
		}
	}
	s.mu.Unlock()
	op.mu.Lock()
	op.terminal, op.finishedAt, op.result, op.err = true, time.Now(), result, err
	op.mu.Unlock()
	a.publishAsyncOp(op)
	a.closeOpDone(op)
}

type writerCandidate struct {
	dir  string
	root *os.Root
	exe  exec.Executor
}

func newWriterCandidate(ctx context.Context, plan *exec.PrivateWorkspacePlan, id string) (*writerCandidate, error) {
	dir, err := os.MkdirTemp("", "wakil-parallel-writer-")
	if err != nil {
		return nil, err
	}
	c := &writerCandidate{dir: dir}
	workspace := filepath.Join(dir, "workspace")
	if err = os.Mkdir(workspace, 0700); err == nil {
		c.root, err = os.OpenRoot(workspace)
	}
	if err == nil {
		// Open the executor first: unsupported surfaces must not receive a
		// populated candidate, even if their normal workspace is readable.
		c.exe, err = plan.NewPrivateWorkspace(ctx, workspace, id)
	}
	if err != nil {
		return nil, errors.Join(err, c.close())
	}
	return c, nil
}

func (c *writerCandidate) stop() error {
	if c.exe == nil {
		return nil
	}
	if err := c.exe.Close(); err != nil {
		return fmt.Errorf("close private sandbox (checkout retained at %s): %w", c.dir, err)
	}
	c.exe = nil
	return nil
}

func (c *writerCandidate) close() error {
	stopErr := c.stop()
	if c.root != nil {
		_ = c.root.Close()
	}
	if stopErr != nil {
		return stopErr
	}
	return os.RemoveAll(c.dir)
}

func (a *App) parallelWriterCandidate(ctx context.Context, plan *exec.PrivateWorkspacePlan, rootPath string, job *parallelWriterJob, owned writerTree) (result string, revision *parallelWriterRevision, retErr error) {
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return "", nil, err
	}
	defer root.Close()
	if err := plan.ValidateSource(root); err != nil {
		return "", nil, err
	}
	candidate, err := newWriterCandidate(ctx, plan, job.sandboxID+"-writer")
	if err != nil {
		return "", nil, err
	}
	defer func() {
		if candidate != nil {
			retErr = errors.Join(retErr, candidate.close())
		}
	}()
	s := &a.parallelWriters
	if err := s.mutation.lock(ctx); err != nil {
		return "", nil, err
	}
	base, err := readWriterTreeFiltered(ctx, root, job.masks)
	s.mutation.Unlock()
	if err != nil {
		return "", nil, err
	}
	if err := writeWriterTree(ctx, candidate.root, base); err != nil {
		return "", nil, err
	}
	initial, err := readWriterTree(ctx, candidate.root)
	if err != nil {
		return "", nil, err
	}
	child := job.child
	attachWriterExecutor(child, candidate.exe)
	// Do not cache AllowReads on a worker that may survive a consent change.
	child.SetConsent(ConsentSnapshot{})
	a.emitWriterStart(job.op.id, "background writer: "+strings.Join(job.files, ", "), job.model, child.Tools)
	var failed string
	var changed []string
	defer func() {
		if retErr != nil {
			failed = retErr.Error()
		}
		cost := foldWriterCost(a.Costs, child.Costs)
		if child.touchedExternal.Load() {
			a.touchedExternal.Store(true)
		}
		a.emitWriterDone(job.op.id, cost, changed, failed)
	}()
	prompt := buildWriterInitialPrompt(job.spec, job.files, job.checks)
	note, err := a.runWriterRound(ctx, child, prompt, a.Cfg.EffectiveWriterTimeout(), job.op.id)
	if err != nil {
		return "", nil, err
	}
	if err := candidate.stop(); err != nil {
		return "", nil, err
	}
	if err := job.masks.checkAncestors(candidate.root, initial); err != nil {
		return "", nil, err
	}
	proposed, err := readWriterTreeWithMasks(ctx, candidate.root, job.masks, true)
	if err != nil {
		return "", nil, err
	}
	closeErr := candidate.close()
	candidate = nil
	if closeErr != nil {
		return "", nil, closeErr
	}
	changes := make(writerTree, len(job.files))
	for _, path := range job.files {
		entry, err := writerOwnedEntry(proposed, path)
		if err != nil {
			return "", nil, err
		}
		if !entry.sameContents(initial[path]) {
			changes[path] = entry
		}
	}
	outside := filesOutsideListed(writerTreeChanges(initial, proposed), job.files)
	if len(changes) == 0 && len(outside) == 0 && note == "" {
		return "", nil, errors.New("writer returned an empty result")
	}
	checks, accepted, checkOutside, err := a.integrateWriterCandidate(ctx, plan, root, job, owned, changes)
	outside = append(outside, checkOutside...)
	slices.Sort(outside)
	outside = slices.Compact(outside)
	run := &writerRun{round: job.round, maxRounds: job.maxRounds, model: job.model, lastNote: note, lastOutside: outside, lastChecks: checks}
	if accepted != nil {
		changed, run.lastDiff = buildParallelWriterDiff(job.files, owned, accepted)
		run.lastChanged = changed
	}
	if err != nil {
		a.emitWriterActivitySummary(job.op.id, changed, checks)
		detail := a.formatWriterReturn(run, false)
		if marker := strings.Index(detail, "\nAll checks passed. Review the diff"); marker >= 0 {
			detail = detail[:marker]
		}
		return detail, nil, err
	}
	a.emitWriterActivitySummary(job.op.id, changed, checks)
	return a.formatWriterReturn(run, false), &parallelWriterRevision{files: job.files, checks: job.checks, model: job.model, spec: job.spec, round: job.round, maxRounds: job.maxRounds, accepted: accepted}, nil
}

func buildParallelWriterDiff(files []string, owned, accepted writerTree) ([]string, string) {
	var changed []string
	var diff strings.Builder
	for _, path := range files {
		before, after := owned[path], accepted[path]
		if !before.sameContents(after) {
			changed = append(changed, path)
			if before.info != nil && after.info != nil && before.info.Mode().Perm() != after.info.Mode().Perm() {
				fmt.Fprintf(&diff, "diff --git a/%s b/%s\nold mode %06o\nnew mode %06o\n", path, path, 0100000|before.info.Mode().Perm(), 0100000|after.info.Mode().Perm())
			}
			diff.WriteString(unifiedDiffBytes(path, before.data, before.info != nil, after.data, after.info != nil))
		}
	}
	return changed, diff.String()
}
