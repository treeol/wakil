package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/treeol/wakil/internal/config"
)

// TestMCPReconnectClosedNoPanicOrLeak exercises Reconnect racing with
// Close: when the manager is closed while a reconnect is connecting,
// phase 5 must not panic on a nil tmp.Session, must close the new
// handle/session outside m.mu, and must return the closed error.
func TestMCPReconnectClosedNoPanicOrLeak(t *testing.T) {
	run := func(t *testing.T, handleOnly bool) {
		t.Helper()
		sess := &fakeMCPSession{}
		srv := &MCPServer{
			Cfg:     config.MCPServerConfig{Name: "srv", Transport: "stdio", Command: "fake"},
			Session: &fakeMCPSession{},
			Status:  "connected",
		}
		m := newFakeMCPManager(srv)
		connectEntered := make(chan struct{})
		releaseConnect := make(chan struct{})
		m.connectFn = func(_ context.Context, tmp *MCPServer) error {
			if handleOnly {
				tmp.Session = nil
				tmp.handle = newMCPSessionHandle(sess)
			} else {
				tmp.Session = sess
				tmp.handle = nil
			}
			tmp.Status = "connected"
			close(connectEntered)
			<-releaseConnect
			return nil
		}

		reconnectErr := make(chan error, 1)
		go func() {
			reconnectErr <- m.Reconnect(context.Background(), "srv")
		}()

		<-connectEntered
		m.Close()
		close(releaseConnect)

		err := <-reconnectErr
		if err == nil {
			t.Fatal("Reconnect after Close returned nil error, want closed error")
		}
		if !strings.Contains(err.Error(), "closed") {
			t.Errorf("Reconnect error = %v, want is-closed error", err)
		}
		if got := sess.closeCount(); got != 1 {
			t.Errorf("new session Close count = %d, want 1 (closed, not leaked)", got)
		}
		m.mu.RLock()
		status := srv.Status
		m.mu.RUnlock()
		if status != "closed" {
			t.Errorf("server status = %q, want closed (not resurrected)", status)
		}
	}

	t.Run("handle with nil session", func(t *testing.T) { run(t, true) })
	t.Run("session without handle", func(t *testing.T) { run(t, false) })
}
