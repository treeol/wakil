package tui

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/core"
	"github.com/treeol/wakil/internal/core/sessionclient"
)

// rotationTimeoutFakeManager is a minimal sessionclient.ConversationManager
// fake for TestBeginRotationTimeout. It records the context it was called
// with and delegates to call when set; otherwise it returns a rotated fake
// facade immediately.
type rotationTimeoutFakeManager struct {
	gotCtx context.Context
	call   func(ctx context.Context) (sessionclient.Facade, error)
}

var _ sessionclient.ConversationManager = (*rotationTimeoutFakeManager)(nil)

func (m *rotationTimeoutFakeManager) invoke(ctx context.Context) (sessionclient.Facade, error) {
	m.gotCtx = ctx
	if m.call != nil {
		return m.call(ctx)
	}
	return rotatedFake(), nil
}

func (m *rotationTimeoutFakeManager) NewConversation(ctx context.Context, _ core.Principal, _ sessionclient.Facade) (sessionclient.Facade, error) {
	return m.invoke(ctx)
}

func (m *rotationTimeoutFakeManager) ResumeConversation(ctx context.Context, _ core.Principal, _ string) (sessionclient.Facade, error) {
	return m.invoke(ctx)
}

func (m *rotationTimeoutFakeManager) HandoffConversation(ctx context.Context, _ core.Principal, _ sessionclient.Facade, _ bool) (sessionclient.Facade, error) {
	return m.invoke(ctx)
}

func (m *rotationTimeoutFakeManager) Close(_ sessionclient.Facade) error { return nil }

func (m *rotationTimeoutFakeManager) SetAutoUserOverridden()  {}
func (m *rotationTimeoutFakeManager) SetModelUserOverridden() {}

// TestBeginRotationTimeout covers the context bounding for rotation commands:
// beginRotation uses rotationTimeout (120s) and cancels by return,
// beginRotationWithTimeout cancels a blocked context-aware manager at the
// deadline, and ordinary manager errors propagate with the context canceled.
func TestBeginRotationTimeout(t *testing.T) {
	t.Run("beginRotationDeadlineAndCancel", func(t *testing.T) {
		mgr := &rotationTimeoutFakeManager{}
		m := tuiModel{manager: mgr}
		cmd := m.beginRotation(rotationRequest{kind: rotateNew})
		if cmd == nil {
			t.Fatal("beginRotation returned nil cmd")
		}
		start := time.Now()
		raw := cmd()
		msg, ok := raw.(rotationMsg)
		if !ok {
			t.Fatalf("cmd returned %T, want rotationMsg", raw)
		}
		if msg.failed {
			t.Fatalf("rotation failed unexpectedly: %v", msg.err)
		}
		if msg.kind != rotateNew {
			t.Fatalf("msg.kind = %v, want %v", msg.kind, rotateNew)
		}
		if msg.facade == nil {
			t.Fatal("msg.facade is nil, want rotated fake facade")
		}
		if mgr.gotCtx == nil {
			t.Fatal("manager was not called")
		}
		deadline, hasDeadline := mgr.gotCtx.Deadline()
		if !hasDeadline {
			t.Fatal("manager context has no deadline, want approximately rotationTimeout")
		}
		if d := deadline.Sub(start); d < 110*time.Second || d > 121*time.Second {
			t.Fatalf("deadline is %v from invocation, want between 110s and 121s (rotationTimeout=%v)", d, rotationTimeout)
		}
		if err := mgr.gotCtx.Err(); err == nil {
			t.Fatal("manager context was not canceled by the time the command returned")
		}
	})

	t.Run("shortTimeoutCancelsBlockedManager", func(t *testing.T) {
		mgr := &rotationTimeoutFakeManager{call: func(ctx context.Context) (sessionclient.Facade, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}}
		m := tuiModel{manager: mgr}
		cmd := m.beginRotationWithTimeout(rotationRequest{kind: rotateHandoff}, 25*time.Millisecond)
		if cmd == nil {
			t.Fatal("beginRotationWithTimeout returned nil cmd")
		}
		start := time.Now()
		raw := cmd()
		elapsed := time.Since(start)
		msg, ok := raw.(rotationMsg)
		if !ok {
			t.Fatalf("cmd returned %T, want rotationMsg", raw)
		}
		if !msg.failed {
			t.Fatal("msg.failed = false, want true on deadline exceed")
		}
		if !errors.Is(msg.err, context.DeadlineExceeded) {
			t.Fatalf("msg.err = %v, want errors.Is(..., context.DeadlineExceeded)", msg.err)
		}
		if elapsed > 5*time.Second {
			t.Fatalf("blocked manager was not canceled promptly: elapsed %v", elapsed)
		}
		if mgr.gotCtx == nil {
			t.Fatal("manager was not called")
		}
		if err := mgr.gotCtx.Err(); err == nil {
			t.Fatal("manager context was not canceled after timeout")
		}
	})

	t.Run("normalErrorPropagatesAndCancels", func(t *testing.T) {
		wantErr := errors.New("synthetic rotation failure")
		mgr := &rotationTimeoutFakeManager{call: func(ctx context.Context) (sessionclient.Facade, error) {
			return nil, wantErr
		}}
		m := tuiModel{manager: mgr}
		// A long timeout proves cancellation comes from the deferred cancel,
		// not from the deadline firing.
		cmd := m.beginRotationWithTimeout(rotationRequest{kind: rotateResume, sessionID: "sess_x"}, time.Hour)
		if cmd == nil {
			t.Fatal("beginRotationWithTimeout returned nil cmd")
		}
		raw := cmd()
		msg, ok := raw.(rotationMsg)
		if !ok {
			t.Fatalf("cmd returned %T, want rotationMsg", raw)
		}
		if !msg.failed {
			t.Fatal("msg.failed = false, want true on manager error")
		}
		if !errors.Is(msg.err, wantErr) {
			t.Fatalf("msg.err = %v, want %v", msg.err, wantErr)
		}
		if mgr.gotCtx == nil {
			t.Fatal("manager was not called")
		}
		if err := mgr.gotCtx.Err(); err == nil {
			t.Fatal("manager context was not canceled by the time the command returned")
		}
	})
}
