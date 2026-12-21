package agent

import (
	"testing"
	"time"
)

// requireEventually evaluates cond immediately and then polls every 10ms until
// it returns true or timeout elapses. Predicates must be race-safe and
// non-blocking.
func requireEventually(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	if cond() {
		return
	}
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for time.Now().Before(deadline) {
		<-ticker.C
		if cond() {
			return
		}
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, desc)
}
