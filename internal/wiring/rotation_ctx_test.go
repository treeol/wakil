package wiring

import (
	"context"
	"errors"
	"testing"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/core"
)

// TestNewConversationUsableAfterRotationContextCanceled pins the rotation
// timeout contract: beginRotationWithTimeout cancels its context (defer
// cancel()) as soon as the rotation command returns, so a facade built
// under that context must not retain it. Canceling rotCtx after
// NewConversation returns must leave the facade fully usable.
func TestNewConversationUsableAfterRotationContextCanceled(t *testing.T) {
	cfg := config.Config{
		WorkDir: t.TempDir(),
		BaseURL: "http://127.0.0.1:1",
		Model:   "test-model",
	}
	exe := fakeExec{}
	mgr, err := NewConversationManager(cfg, exe, core.Principal{})
	if err != nil {
		t.Fatalf("NewConversationManager: %v", err)
	}
	principal := managerPrincipal()

	rotCtx, cancel := context.WithCancel(context.Background())
	f, err := mgr.NewConversation(rotCtx, principal, nil)
	if err != nil {
		t.Fatalf("NewConversation: %v", err)
	}
	defer func() { _ = mgr.Close(f) }()

	// Simulate beginRotationWithTimeout's defer cancel() on return.
	cancel()
	if !errors.Is(rotCtx.Err(), context.Canceled) {
		t.Fatalf("premise: rotCtx.Err() = %v, want context.Canceled", rotCtx.Err())
	}

	sid := f.Snapshot().SessionID
	if sid == "" {
		t.Fatal("SessionID empty after rotation-context cancel")
	}
	wf, ok := f.(*wiringFacade)
	if !ok {
		t.Fatalf("facade is %T, want *wiringFacade", f)
	}
	if wf.host == nil {
		t.Error("wf.host is nil after rotation-context cancel")
	}
	if wf.app == nil {
		t.Error("wf.app is nil after rotation-context cancel")
	}
	if wf.sessionID != sid {
		t.Errorf("wf.sessionID = %q, want snapshot SessionID %q", wf.sessionID, sid)
	}

	// A lightweight host read on a fresh context must succeed — the facade
	// must not be poisoned by the canceled rotation context.
	sess, err := wf.host.GetSession(context.Background(), principal, sid)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			t.Fatalf("GetSession after rotation-context cancel returned context.Canceled: %v", err)
		}
		t.Fatalf("GetSession after rotation-context cancel: %v", err)
	}
	if sess.ID != sid {
		t.Errorf("GetSession ID = %q, want %q", sess.ID, sid)
	}
}
