package agent

import (
	"context"
	"time"

	"github.com/treeol/wakil/internal/exec"
	"github.com/treeol/wakil/internal/safe"
)

const bgLiveTailPollInterval = 1250 * time.Millisecond

// HasObserver reports whether the agent has an EventSink attached (e.g. TUI or consumer).
func (a *App) HasObserver() bool {
	a.callbackMu.Lock()
	has := a.EventSink != nil
	a.callbackMu.Unlock()
	return has
}

// ensureLiveTailSupervisionLocked starts the background live-tail polling
// goroutine if not already running. Caller holds a.bgMu.
func (a *App) ensureLiveTailSupervisionLocked() {
	if a.bgTailCancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.bgTailCancel = cancel
	gen := a.bgSessionGen
	safe.Go("bg-live-tail-supervision", func() {
		a.runLiveTailSupervision(ctx, gen)
	})
}

// stopLiveTailSupervisionLocked cancels the active live-tail supervision loop if running.
// Caller holds a.bgMu.
func (a *App) stopLiveTailSupervisionLocked() {
	if a.bgTailCancel != nil {
		a.bgTailCancel()
		a.bgTailCancel = nil
	}
}

// runLiveTailSupervision periodically polls live background jobs and emits
// sanitized tail snapshots via AsyncJobChunkMsg.
func (a *App) runLiveTailSupervision(ctx context.Context, sessionGen int) {
	ticker := time.NewTicker(bgLiveTailPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !a.HasObserver() {
				continue
			}
			// Snapshot live jobs under bgMu.
			a.bgMu.RLock()
			if a.bgSessionGen != sessionGen {
				a.bgMu.RUnlock()
				return
			}
			type target struct {
				id    string
				entry *bgEntry
			}
			targets := make([]target, 0, len(a.bgProcs))
			for id, entry := range a.bgProcs {
				if entry != nil && entry.liveTailReady && !entry.retired && !entry.tabDoneSent && entry.sessionGen == sessionGen {
					targets = append(targets, target{id: id, entry: entry})
				}
			}
			a.bgMu.RUnlock()

			for _, tgt := range targets {
				if ctx.Err() != nil {
					return
				}
				a.emitLiveJobTailSnapshot(tgt.id, tgt.entry)
			}
		}
	}
}

// emitLiveJobTailSnapshot polls one job's tail and emits a chunk if changed.
// Never holds bgMu across exec/file operations!
func (a *App) emitLiveJobTailSnapshot(bgID string, e *bgEntry) {
	if !a.HasObserver() || e == nil {
		return
	}

	a.bgMu.RLock()
	if e.tabDoneSent || e.retired {
		a.bgMu.RUnlock()
		return
	}
	prevSize := e.lastTailSize
	prevMod := e.lastTailMod
	prevTrunc := e.lastTailTrunc
	logPath := e.logPath
	exitNonce := e.exitNonce
	var detached *exec.DetachedTarget
	if e.detachedExec != nil {
		detached = &exec.DetachedTarget{
			ExecID:      e.detachedExec.ExecID,
			Incarnation: e.detachedExec.Incarnation,
		}
	}
	a.bgMu.RUnlock()

	if a.Exec == nil {
		return
	}

	tail, size, modTime, truncated, unchanged, err := exec.ReadLiveJobTail(context.Background(), a.Exec, logPath, prevSize, prevMod, detached)
	if err != nil || unchanged {
		return
	}

	sanitized := exec.SanitizeLiveJobTail(tail, exitNonce)

	a.bgMu.Lock()
	if e.tabDoneSent {
		a.bgMu.Unlock()
		return
	}
	if sanitized == e.lastTailText && truncated == prevTrunc && size == prevSize {
		e.lastTailMod = modTime
		a.bgMu.Unlock()
		return
	}
	e.tailRevision++
	rev := e.tailRevision
	e.lastTailText = sanitized
	e.lastTailSize = size
	e.lastTailMod = modTime
	e.lastTailTrunc = truncated
	origin := e.originChatID
	a.bgMu.Unlock()

	a.sendEvent(AsyncJobChunkMsg{
		OpID:           "job-" + bgID,
		OriginChatID:   origin,
		Text:           "",
		Revision:       rev,
		TailText:       sanitized,
		Truncated:      truncated,
		IsTailSnapshot: true,
	})
}

// flushLiveJobTailFinal emits one final tail snapshot upon job exit right before
// announceShellDone, so fast jobs (<1s) have their complete output available.
func (a *App) flushLiveJobTailFinal(bgID string, e *bgEntry) {
	if !a.HasObserver() || e == nil {
		return
	}
	a.emitLiveJobTailSnapshot(bgID, e)
}
