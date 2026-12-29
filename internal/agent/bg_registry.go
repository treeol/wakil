package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/treeol/wakil/internal/exec"
)

// bgRegistry is the B3 background-process registry, extracted from the App god
// struct (WP-6.3). It groups the four fields that together track run_background
// processes for the session. Embedded in App, so selector access is unchanged
// (a.bgProcs, a.bgMu, ...). Composite literals that set these fields must use the
// nested form, e.g. App{bgRegistry: bgRegistry{bgProcs: ...}}.
//
// bgMu protects bgProcs and bgCounter. Written in turn handlers (run_background,
// kill_process, read_process_log), read in shutdown (StopAllBackgroundProcs).
// Do NOT hold the lock while waiting on process exit — copy references under
// lock, then signal/wait outside.
type bgRegistry struct {
	bgMu      sync.RWMutex
	bgProcs   map[string]*bgEntry
	bgCounter int
	bgLogDir  string // per-session temp dir for bg process logs; cleaned up in StopAllBackgroundProcs

	// bgFinished holds jobs that left bgProcs (natural exit, kill, abandon),
	// oldest first, so read_process_log keeps working for the rest of the chat.
	// bgEvicted records ids whose retained log was evicted, so the error can say
	// "evicted" instead of "no background process" (bgCounter cannot tell: it
	// also advances for declined and failed launches). Both guarded by bgMu.
	bgFinished []*bgEntry
	bgEvicted  map[string]struct{}

	// detachedRecs holds the durable detached-exec records by bgN id.
	// Guarded by bgMu; persisted via SaveSession into Session.DetachedExecs.
	detachedRecs map[string]*DetachedExecRecord

	// bgReservedSlots tracks atomically reserved background slots in flight
	// before an entry is registered in bgProcs (J7). Guarded by bgMu.
	bgReservedSlots int

	// bgSessionGen is an App-level background generation counter bumped on
	// session rotation (NewConversationTransition / InstallSession) to isolate
	// background processes and prevent prior-session completion callbacks and
	// notices from leaking into a rotated session (J8). Guarded by bgMu.
	bgSessionGen int

	// bgTailCancel stops the live tail supervision loop when rotation or shutdown occurs.
	bgTailCancel context.CancelFunc
}

// maxBgProcs is the hard limit on concurrent background jobs across
// run_background and auto-backgrounded run_shell (J7).
const maxBgProcs = 5

// Retention bounds for finished jobs (T2, 0.4.4). Variables so tests can shrink
// them.
var (
	bgFinishedMaxJobs        = 32
	bgFinishedMaxBytes int64 = 64 << 20
)

// retireBgLocked removes id from bgProcs and, if it was live there, appends the
// entry to bgFinished. Idempotent: an id that is not in bgProcs (already
// retired, evicted, or never present) is a no-op, so the several paths that
// delete a finished job can never double-insert. Caller holds bgMu (write).
// Callers invoke trimBgFinished after releasing the lock.
func (a *App) retireBgLocked(id string) {
	e := a.bgProcs[id]
	delete(a.bgProcs, id)
	if e == nil || e.retired {
		return
	}
	e.retired = true
	a.bgFinished = append(a.bgFinished, e)
}

// retireBgIfActiveLocked retires id only if entry is still the active,
// non-retired entry registered under id. Caller holds bgMu (write).
func (a *App) retireBgIfActiveLocked(id string, entry *bgEntry) bool {
	if a.bgProcs[id] != entry || entry.retired {
		return false
	}
	a.retireBgLocked(id)
	return true
}

// finishBgLocked is the reaper-side exit: jobs the model can only reach through
// read_process_log (run_background, or a run_shell detached at its deadline) are
// retained; a run_shell that finished inside its deadline already returned its
// output inline and is simply dropped. Caller holds bgMu (write).
func (a *App) finishBgLocked(e *bgEntry) {
	// A run_shell job that is not (yet) detached may still be waited on by its
	// own deadline branch, which reads the output inline. Retain it until that
	// branch has read it — it drops the entry itself on both paths — so a job
	// that completes exactly at the deadline is never reported as lost.
	if e.detached || e.toolName == "run_background" || e.toolName == "run_shell" {
		a.retireBgLocked(e.id)
		return
	}
	delete(a.bgProcs, e.id)
}

// dropFinishedLocked removes id from the retained list without marking it
// evicted: the entry was consumed by its own deadline branch, not evicted by the
// retention bound. Caller holds bgMu.
func (a *App) dropFinishedLocked(id string) {
	for i, e := range a.bgFinished {
		if e.id == id {
			a.bgFinished = append(a.bgFinished[:i:i], a.bgFinished[i+1:]...)
			return
		}
	}
}

// finishedBgLocked returns the retained entry for id, or nil. Caller holds bgMu.
func (a *App) finishedBgLocked(id string) *bgEntry {
	for _, e := range a.bgFinished {
		if e.id == id {
			return e
		}
	}
	return nil
}

// finishedBg is finishedBgLocked taking the lock itself.
func (a *App) finishedBg(id string) *bgEntry {
	a.bgMu.RLock()
	defer a.bgMu.RUnlock()
	return a.finishedBgLocked(id)
}

// pinBgLocked takes a read reference on the entry registered under id, whether
// it is still running (bgProcs) or retained (bgFinished). It returns nil when
// the id is unknown. Caller holds bgMu (write). The reference keeps the log
// from eviction until unpinBg releases it; it does not keep the entry in the
// registry, so a pinned entry can still be retired by its reaper. Every read of
// a log goes through here, so no read can outlive its log: the lookup and the
// reference are taken in one critical section.
func (a *App) pinBgLocked(id string) *bgEntry {
	e := a.bgProcs[id]
	if e == nil {
		e = a.finishedBgLocked(id)
	}
	if e != nil {
		e.readers++
	}
	return e
}

// unpinBg releases a reference taken by pinBgLocked. When the last reference
// goes, a retired entry may now be evicted, so the retention bounds are applied
// again.
func (a *App) unpinBg(e *bgEntry) {
	a.bgMu.Lock()
	if e.readers > 0 {
		e.readers--
	}
	a.bgMu.Unlock()
	a.trimBgFinished()
}

// trimBgFinished enforces the retention bounds: oldest-first eviction by job
// count and by total retained log bytes. An entry with active readers is never
// evicted (its log may be mid-read): eviction waits for it and happens at the
// next trim, so the order stays strictly oldest-first.
// A single retained log is never evicted by the byte bound alone. Log sizes are
// statted outside bgMu (the stat is an executor round-trip).
func (a *App) trimBgFinished() {
	ctx := context.Background()
	a.bgMu.RLock()
	var unknown []*bgEntry
	for _, e := range a.bgFinished {
		if !e.logSizeKnown {
			unknown = append(unknown, e)
		}
	}
	a.bgMu.RUnlock()
	sizes := make(map[*bgEntry]int64, len(unknown))
	for _, e := range unknown {
		if n, err := a.Exec.StatFile(ctx, e.logPath); err == nil {
			sizes[e] = n
		}
	}

	a.bgMu.Lock()
	for e, n := range sizes {
		e.logSize, e.logSizeKnown = n, true
	}
	var victims []*bgEntry
	for {
		var total int64
		for _, e := range a.bgFinished {
			total += e.logSize
		}
		if len(a.bgFinished) <= bgFinishedMaxJobs && (total <= bgFinishedMaxBytes || len(a.bgFinished) <= 1) {
			break
		}
		// Strictly oldest-first: if the oldest entry is mid-read, wait (the
		// bound is exceeded briefly) rather than evict a newer job instead.
		if a.bgFinished[0].readers > 0 {
			break
		}
		v := a.bgFinished[0]
		a.bgFinished = a.bgFinished[1:]
		if a.bgEvicted == nil {
			a.bgEvicted = make(map[string]struct{})
		}
		a.bgEvicted[v.id] = struct{}{}
		victims = append(victims, v)
	}
	a.bgMu.Unlock()
	for _, v := range victims {
		a.removeBgLog(v.logPath)
	}
}

// removeBgLog deletes a retained job log, best effort.
func (a *App) removeBgLog(path string) {
	if path == "" || a.Exec == nil {
		return
	}
	_, _ = a.Exec.RunShell(context.Background(), "rm -f -- "+shellQuote(path))
}

// removeFinishedBgLogs drops every retained log (shutdown).
func (a *App) removeFinishedBgLogs() {
	a.bgMu.Lock()
	logs := make([]string, 0, len(a.bgFinished))
	for _, e := range a.bgFinished {
		logs = append(logs, e.logPath)
	}
	a.bgFinished = nil
	a.bgMu.Unlock()
	for _, l := range logs {
		a.removeBgLog(l)
	}
}

// probeProcessGroupAlive performs a bounded liveness probe outside bgMu with a
// 2.5s timeout. If the probe context times out or fails repeatedly, it treats
// the process group as alive to fail closed against premature reaping (J1, J6).
func (a *App) probeProcessGroupAlive(ctx context.Context, pgid int) bool {
	if pgid <= 0 || a.Exec == nil {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()
	if a.Exec.IsProcessGroupAlive(probeCtx, pgid) {
		return true
	}
	// Fall back to IsProcessAlive on pgid (which equals pid when pgid wasn't set or in tests)
	return a.Exec.IsProcessAlive(probeCtx, pgid)
}

// bgCandidate holds a snapshot of a background entry for out-of-lock probing (J1).
type bgCandidate struct {
	id         string
	pgid       int
	generation int
	entry      *bgEntry
}

// reserveBgSlotLocked attempts to reserve one background process slot atomically.
// If the live count + reserved slots exceeds maxBgProcs, it returns false and candidates
// to probe outside bgMu. If reserved successfully, it returns true, reservation ID n,
// and a release function (J1, J7). Caller holds bgMu (write).
func (a *App) tryReserveBgSlotLocked() (reserved bool, n int, release func(), candidates []bgCandidate) {
	if a.bgProcs == nil {
		a.bgProcs = make(map[string]*bgEntry)
	}
	currGen := 0
	if a.Exec != nil {
		currGen = a.Exec.Generation()
	}
	liveKnown := a.bgReservedSlots
	for id, e := range a.bgProcs {
		if e.id == "" {
			e.id = id
		}
		if e.detachedExec != nil {
			if e.generation == currGen && !isDetachedTerminal(e.detachedState) {
				liveKnown++
			}
			continue
		}
		if e.generation == currGen {
			targetPgid := e.pgid
			if targetPgid == 0 && e.pid != 0 {
				targetPgid = e.pid
			}
			candidates = append(candidates, bgCandidate{
				id:         id,
				pgid:       targetPgid,
				generation: e.generation,
				entry:      e,
			})
		}
	}
	// If definitely at or over cap even without counting unknown pgid candidates:
	if liveKnown >= maxBgProcs {
		return false, 0, nil, nil
	}
	// If there are no candidate processes that need probing, we can reserve immediately.
	if liveKnown+len(candidates) < maxBgProcs {
		a.bgReservedSlots++
		a.bgCounter++
		idNum := a.bgCounter
		var once sync.Once
		gen := a.bgSessionGen
		rel := func() {
			once.Do(func() {
				a.bgMu.Lock()
				if a.bgSessionGen == gen && a.bgReservedSlots > 0 {
					a.bgReservedSlots--
				}
				a.bgMu.Unlock()
			})
		}
		return true, idNum, rel, nil
	}
	return false, 0, nil, candidates
}

// acquireBgSlot reserves one background process slot, performing any needed
// subprocess liveness probes strictly OUTSIDE a.bgMu (J1, J6, J7).
func (a *App) acquireBgSlot(ctx context.Context) (n int, release func(), err error) {
	a.bgMu.Lock()
	reserved, n, release, candidates := a.tryReserveBgSlotLocked()
	if reserved {
		a.bgMu.Unlock()
		return n, release, nil
	}
	if candidates == nil {
		a.bgMu.Unlock()
		return 0, nil, fmt.Errorf("limit reached")
	}
	a.bgMu.Unlock()

	// Probe candidates outside bgMu with bounded timeout (J1, J6).
	type probeResult struct {
		cand  bgCandidate
		alive bool
	}
	results := make([]probeResult, len(candidates))
	for i, c := range candidates {
		results[i] = probeResult{
			cand:  c,
			alive: a.probeProcessGroupAlive(ctx, c.pgid),
		}
	}

	// Reconcile under bgMu.Lock()
	a.bgMu.Lock()
	defer a.bgMu.Unlock()

	// Re-evaluate live count using probe results for entries that haven't changed identity/generation
	currGen := 0
	if a.Exec != nil {
		currGen = a.Exec.Generation()
	}
	probedAlive := make(map[string]bool, len(results))
	for _, r := range results {
		probedAlive[r.cand.id] = r.alive
	}

	live := a.bgReservedSlots
	for _, e := range a.bgProcs {
		if e.detachedExec != nil {
			if e.generation == currGen && !isDetachedTerminal(e.detachedState) {
				live++
			}
			continue
		}
		if e.generation != currGen {
			continue
		}
		if alive, ok := probedAlive[e.id]; ok {
			if alive {
				live++
			} else {
				// Entry was confirmed dead during probe: retire it cleanly
				a.finishBgLocked(e)
			}
		} else {
			// Entry was added during probe; count as live
			live++
		}
	}

	if live >= maxBgProcs {
		return 0, nil, fmt.Errorf("limit reached")
	}

	a.bgReservedSlots++
	a.bgCounter++
	idNum := a.bgCounter
	var once sync.Once
	gen := a.bgSessionGen
	rel := func() {
		once.Do(func() {
			a.bgMu.Lock()
			if a.bgSessionGen == gen && a.bgReservedSlots > 0 {
				a.bgReservedSlots--
			}
			a.bgMu.Unlock()
		})
	}
	return idNum, rel, nil
}

// bgLogPath generates a collision-resistant log path for a background process.
// Format: /tmp/wakil-bg-<pid>-<12hex>.log — the PID disambiguates concurrent
// sessions on the same host, and the 12 hex chars (6 random bytes) make
// same-PID collisions astronomically unlikely. This replaces the old
// /tmp/wakil-bg-%d.log scheme that used only a per-App counter, allowing two
// concurrent direct-mode sessions to clobber each other's logs and exit
// markers. On multi-user hosts the predictable name was also a symlink target.
//
// Docker mode is unaffected: /tmp is per-container tmpfs, so the PID+random
// suffix is sufficient (the shell redirect uses ">" which can't do O_EXCL).
func (a *App) bgLogPath(n int) string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return fmt.Sprintf("/tmp/wakil-bg-%d-%s-%d.log", os.Getpid(), hex.EncodeToString(b), n)
}

// CancelBackgroundJob stops a single background process (bgN) by ID. It does
// not prompt via Confirm: the caller (the TUI double-press arm) is the user's
// confirmation. It mirrors the teardown logic of the kill_process tool
// handler in tool_handlers.go (TERM, 5s wait, then KILL), for both detached
// entries and process-group entries. It is idempotent for jobs that have
// already exited (retained in bgFinished).
func (a *App) CancelBackgroundJob(ctx context.Context, id string) error {
	a.bgMu.RLock()
	entry, ok := a.bgProcs[id]
	var gen int
	var detachedRec *DetachedExecRecord
	var pgid int
	var asyncOp *asyncOp
	var tabStarted bool
	if ok {
		gen = entry.generation
		detachedRec = entry.detachedExec
		pgid = entry.pgid
		asyncOp = entry.asyncOp
		tabStarted = entry.tabStarted
	}
	a.bgMu.RUnlock()
	if !ok {
		if a.finishedBg(id) != nil {
			return nil
		}
		return fmt.Errorf("background job %s not found", id)
	}
	if gen != a.Exec.Generation() {
		a.bgMu.Lock()
		if a.bgProcs[id] == entry {
			delete(a.bgProcs, id) // logs died with the old executor: nothing to retain
		}
		a.bgMu.Unlock()
		if asyncOp != nil {
			a.cancelBgAsyncOp(asyncOp, id, "process lost (container restarted)")
		}
		if tabStarted {
			a.announceShellDone(id, entry, "process lost (container restarted)", "process lost (container restarted)")
		}
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// restoreNotifyLocked restores notifyOnExit under bgMu if not retired.
	restoreNotify := func(prevNotify bool) {
		a.bgMu.Lock()
		if !entry.retired {
			entry.notifyOnExit = prevNotify
		}
		a.bgMu.Unlock()
	}
	if detachedRec != nil {
		// Detached kill: exec-signal TERM, 5s poll of exec-status, then
		// exec-signal KILL — the same escalation as SIGTERM→SIGKILL.
		de, ok := a.Exec.(exec.DetachedExecer)
		if !ok {
			return fmt.Errorf("executor does not support detached stop for %s", id)
		}
		a.bgMu.Lock()
		prevNotify := entry.notifyOnExit
		entry.notifyOnExit = false
		entry.detachedSignalled = true
		a.bgMu.Unlock()
		_ = de.DetachedSignal(ctx, detachedRec.ExecID, detachedRec.Incarnation, "TERM")
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				restoreNotify(prevNotify)
				return ctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
			running, _, err := de.DetachedStatus(ctx, detachedRec.ExecID, detachedRec.Incarnation)
			if err == nil && !running {
				a.bgMu.Lock()
				won := a.retireBgIfActiveLocked(id, entry)
				a.bgMu.Unlock()
				if won {
					a.trimBgFinished()
					if asyncOp != nil {
						a.cancelBgAsyncOp(asyncOp, id, "killed (SIGTERM)")
					}
					if tabStarted {
						a.announceShellDone(id, entry, "terminated (SIGTERM)", "terminated (SIGTERM)")
					}
				}
				return nil
			}
		}
		_ = de.DetachedSignal(ctx, detachedRec.ExecID, detachedRec.Incarnation, "KILL")
		killDeadline := time.Now().Add(2 * time.Second)
		confirmed := false
		for time.Now().Before(killDeadline) {
			select {
			case <-ctx.Done():
				restoreNotify(prevNotify)
				return ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
			running, _, err := de.DetachedStatus(ctx, detachedRec.ExecID, detachedRec.Incarnation)
			if err == nil && !running {
				confirmed = true
				break
			}
		}
		if confirmed {
			a.bgMu.Lock()
			won := a.retireBgIfActiveLocked(id, entry)
			a.bgMu.Unlock()
			if won {
				a.trimBgFinished()
				if asyncOp != nil {
					a.cancelBgAsyncOp(asyncOp, id, "killed (SIGKILL after 5s timeout)")
				}
				if tabStarted {
					a.announceShellDone(id, entry, "killed (SIGKILL after 5s timeout)", "killed (SIGKILL after 5s timeout)")
				}
			}
			return nil
		}
		restoreNotify(prevNotify)
		return fmt.Errorf("background job %s did not exit after SIGKILL", id)
	}
	if !a.probeProcessGroupAlive(ctx, pgid) {
		a.bgMu.Lock()
		entry.notifyOnExit = false
		won := a.retireBgIfActiveLocked(id, entry)
		a.bgMu.Unlock()
		if won {
			a.trimBgFinished()
			if asyncOp != nil {
				a.cancelBgAsyncOp(asyncOp, id, "already exited")
			}
			if tabStarted {
				a.announceShellDone(id, entry, "already exited", "")
			}
		}
		return nil
	}
	// An intentional kill must not produce a completion notice — disarm
	// before signalling so the reaper (which races this path) stays silent.
	a.bgMu.Lock()
	prevNotify := entry.notifyOnExit
	entry.notifyOnExit = false
	a.bgMu.Unlock()
	_ = a.Exec.KillPgid(ctx, pgid, 15) // SIGTERM
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			restoreNotify(prevNotify)
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
		if !a.probeProcessGroupAlive(ctx, pgid) {
			a.bgMu.Lock()
			won := a.retireBgIfActiveLocked(id, entry)
			a.bgMu.Unlock()
			if won {
				a.trimBgFinished()
				if asyncOp != nil {
					a.cancelBgAsyncOp(asyncOp, id, "killed (SIGTERM)")
				}
				if tabStarted {
					a.announceShellDone(id, entry, "terminated (SIGTERM)", "terminated (SIGTERM)")
				}
			}
			return nil
		}
	}
	_ = a.Exec.KillPgid(ctx, pgid, 9) // SIGKILL
	killDeadline := time.Now().Add(2 * time.Second)
	confirmed := false
	for time.Now().Before(killDeadline) {
		select {
		case <-ctx.Done():
			restoreNotify(prevNotify)
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
		if !a.probeProcessGroupAlive(ctx, pgid) {
			confirmed = true
			break
		}
	}
	if confirmed {
		a.bgMu.Lock()
		won := a.retireBgIfActiveLocked(id, entry)
		a.bgMu.Unlock()
		if won {
			a.trimBgFinished()
			if asyncOp != nil {
				a.cancelBgAsyncOp(asyncOp, id, "killed (SIGKILL after 5s timeout)")
			}
			if tabStarted {
				a.announceShellDone(id, entry, "killed (SIGKILL after 5s timeout)", "killed (SIGKILL after 5s timeout)")
			}
		}
		return nil
	}
	restoreNotify(prevNotify)
	return fmt.Errorf("background job %s did not exit after SIGKILL", id)
}
