package agent

// Detached-exec registry helpers: the App-side store behind
// Session.DetachedExecs. All mutations happen under bgMu; SaveSession is
// the single serialized writer (saveMu) so a reaper terminal transition
// can never overwrite a newer Conv with a stale snapshot, and a turn save
// can never resurrect a terminal state.

import (
	"sort"
)

// detachedMaxRecords bounds the durable record list (the bgFinished bound).
const detachedMaxRecords = 32

// detachedSnapshotLocked copies the in-memory detached records for the
// session snapshot. Caller holds bgMu (write or read).
func (a *App) detachedSnapshotLocked() []DetachedExecRecord {
	if a.detachedRecs == nil {
		return nil
	}
	out := make([]DetachedExecRecord, 0, len(a.detachedRecs))
	for _, rec := range a.detachedRecs {
		if rec == nil {
			continue
		}
		out = append(out, *rec)
	}
	// Deterministic order for stable session JSON.
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// upsertDetachedLocked inserts or replaces the record for id. Caller holds bgMu.
func (a *App) upsertDetachedLocked(rec *DetachedExecRecord) {
	if a.detachedRecs == nil {
		a.detachedRecs = make(map[string]*DetachedExecRecord)
	}
	if existing, ok := a.detachedRecs[rec.ID]; ok {
		*existing = *rec
		return
	}
	a.detachedRecs[rec.ID] = rec
	// Bound the list: evict oldest terminal records first (by StartedAt).
	a.trimDetachedLocked()
}

// trimDetachedLocked enforces detachedMaxRecords by dropping the oldest
// terminal records. Non-terminal records are never dropped. Caller holds bgMu.
func (a *App) trimDetachedLocked() {
	if len(a.detachedRecs) <= detachedMaxRecords {
		return
	}
	var terminals []*DetachedExecRecord
	for _, rec := range a.detachedRecs {
		if isDetachedTerminal(rec.State) {
			terminals = append(terminals, rec)
		}
	}
	sort.Slice(terminals, func(i, j int) bool {
		return terminals[i].StartedAt.Before(terminals[j].StartedAt)
	})
	for _, rec := range terminals {
		if len(a.detachedRecs) <= detachedMaxRecords {
			break
		}
		delete(a.detachedRecs, rec.ID)
	}
}

// isDetachedTerminal reports whether a record state is terminal (reported).
func isDetachedTerminal(state string) bool {
	switch state {
	case "finished", "signalled", "lost":
		return true
	}
	return false
}

// markTerminal transitions a record to a terminal state exactly once.
// The caller then SaveSession() so the transition is durable.
func (a *App) markTerminal(id, state string) {
	a.bgMu.Lock()
	rec := a.detachedRecs[id]
	if rec != nil && !isDetachedTerminal(rec.State) {
		rec.State = state
	}
	a.bgMu.Unlock()
}

// detachedRecord returns a snapshot COPY of the record for id, or nil.
// The reaper mutates record fields under bgMu, so returning the live
// pointer would race with a reader. Callers that need the live record
// (the handlers, which hold bgMu) use detachedRecs directly.
func (a *App) detachedRecord(id string) *DetachedExecRecord {
	a.bgMu.RLock()
	defer a.bgMu.RUnlock()
	rec := a.detachedRecs[id]
	if rec == nil {
		return nil
	}
	cp := *rec
	return &cp
}

// installDetachedFromSession restores the detached records from a loaded
// session (InstallSession) and restores bgCounter to max+1 so resumed
// bgN ids cannot collide.
func (a *App) installDetachedFromSession(s *Session) {
	a.bgMu.Lock()
	defer a.bgMu.Unlock()
	if len(s.DetachedExecs) > 0 {
		if a.detachedRecs == nil {
			a.detachedRecs = make(map[string]*DetachedExecRecord, len(s.DetachedExecs))
		}
		maxN := a.bgCounter
		for i := range s.DetachedExecs {
			rec := s.DetachedExecs[i] // copy
			recCopy := rec
			a.detachedRecs[recCopy.ID] = &recCopy
			if n := bgNum(recCopy.ID); n > maxN {
				maxN = n
			}
		}
		a.bgCounter = maxN
	}
}

// bgNum parses the numeric suffix of a bgN id (0 when not a bgN id).
func bgNum(id string) int {
	n := 0
	for i := len(id) - 1; i >= 0; i-- {
		c := id[i]
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + int(c-'0')
	}
	return n
}
