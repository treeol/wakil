package agent

import (
	"sync"
	"testing"
	"time"
)

// TestAnnounceShellStartPrecedesLiveTailProgress verifies that
// AsyncJobStartMsg is delivered before liveTailReady becomes true, so
// live-tail supervision (gated on liveTailReady) cannot emit an
// AsyncJobChunkMsg ahead of the start event. It also verifies that if
// tabDoneSent is set while sendEvent is in flight, liveTailReady stays
// false and supervision is not started for the finished entry.
func TestAnnounceShellStartPrecedesLiveTailProgress(t *testing.T) {
	t.Run("start precedes liveTailReady", func(t *testing.T) {
		app := newTestApp("http://unused.invalid", newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
		entry := &bgEntry{id: "bg1", cmdDigest: "echo hi", toolName: "run_shell", originChatID: "chat-1", startedAt: time.Now()}
		app.bgMu.Lock()
		app.bgProcs = map[string]*bgEntry{"bg1": entry}
		app.bgMu.Unlock()
		t.Cleanup(func() {
			app.bgMu.Lock()
			app.stopLiveTailSupervisionLocked()
			app.bgMu.Unlock()
		})

		col := &collectEvents{}
		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		app.SetEventSink(func(msg interface{}) {
			col.sink(msg)
			if _, ok := msg.(AsyncJobStartMsg); ok {
				once.Do(func() { close(entered) })
				<-release
			}
		})

		done := make(chan struct{})
		go func() {
			defer close(done)
			app.announceShellStart("bg1", entry)
		}()

		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("AsyncJobStartMsg sink was not entered")
		}

		// While sendEvent is in flight, supervision must not be able to
		// select this entry: liveTailReady is still false.
		app.bgMu.RLock()
		ready := entry.liveTailReady
		started := entry.tabStarted
		app.bgMu.RUnlock()
		if !started {
			t.Error("tabStarted = false while Start is in flight, want true")
		}
		if ready {
			t.Error("liveTailReady = true before AsyncJobStartMsg delivery completed, want false")
		}
		for _, e := range col.snapshot() {
			if _, ok := e.(AsyncJobChunkMsg); ok {
				t.Error("AsyncJobChunkMsg emitted before AsyncJobStartMsg completed")
			}
		}

		close(release)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("announceShellStart did not return")
		}

		app.bgMu.RLock()
		ready = entry.liveTailReady
		app.bgMu.RUnlock()
		if !ready {
			t.Error("liveTailReady = false after AsyncJobStartMsg delivery, want true")
		}
		events := col.snapshot()
		if len(events) == 0 {
			t.Fatal("no events recorded")
		}
		startIdx, chunkIdx := -1, -1
		for i, e := range events {
			switch e.(type) {
			case AsyncJobStartMsg:
				if startIdx < 0 {
					startIdx = i
				}
			case AsyncJobChunkMsg:
				if chunkIdx < 0 {
					chunkIdx = i
				}
			}
		}
		if startIdx < 0 {
			t.Fatal("AsyncJobStartMsg not recorded")
		}
		if chunkIdx >= 0 && chunkIdx < startIdx {
			t.Errorf("AsyncJobChunkMsg at %d precedes AsyncJobStartMsg at %d", chunkIdx, startIdx)
		}
	})

	t.Run("tabDoneSent during send keeps liveTailReady false", func(t *testing.T) {
		app := newTestApp("http://unused.invalid", newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
		entry := &bgEntry{id: "bg2", cmdDigest: "echo hi", toolName: "run_shell", originChatID: "chat-1", startedAt: time.Now()}
		app.bgMu.Lock()
		app.bgProcs = map[string]*bgEntry{"bg2": entry}
		app.bgMu.Unlock()
		t.Cleanup(func() {
			app.bgMu.Lock()
			app.stopLiveTailSupervisionLocked()
			app.bgMu.Unlock()
		})

		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		app.SetEventSink(func(msg interface{}) {
			if _, ok := msg.(AsyncJobStartMsg); ok {
				once.Do(func() { close(entered) })
				<-release
			}
		})

		done := make(chan struct{})
		go func() {
			defer close(done)
			app.announceShellStart("bg2", entry)
		}()

		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("AsyncJobStartMsg sink was not entered")
		}

		app.bgMu.Lock()
		entry.tabDoneSent = true
		app.bgMu.Unlock()

		close(release)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("announceShellStart did not return")
		}

		app.bgMu.RLock()
		ready := entry.liveTailReady
		app.bgMu.RUnlock()
		if ready {
			t.Error("liveTailReady = true after tabDoneSent during send, want false")
		}
	})
}
