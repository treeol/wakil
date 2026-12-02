package exec

// The agent's detached start calls EnsureSession before its first backend
// call (the journal cursor). This test pins the real wiring: a
// DetachedExecer wrapping a BackendExecutor must reach the backend's Start
// for the bound chat, and an error from that start must propagate (it is
// the "sandbox session could not be started" text in the tool result).

import (
	"context"
	"testing"
)

func TestDetachedExecutorEnsureSessionStartsTheSession(t *testing.T) {
	ex, sb := newTestBackendExec(t)
	wrapped := WrapDetachedExecer(ex, nil)
	de, ok := wrapped.(DetachedExecer)
	if !ok {
		t.Fatal("the wrapper does not implement DetachedExecer")
	}
	se, ok := de.(interface {
		EnsureSession(ctx context.Context) error
	})
	if !ok {
		t.Fatal("the wrapper does not offer the session hook the agent calls")
	}
	if err := se.EnsureSession(context.Background()); err == nil {
		t.Fatal("EnsureSession with no chat bound must fail, never start a session")
	}
	if err := ex.BindChat(context.Background(), "chat-ensure"); err != nil {
		t.Fatal(err)
	}
	if err := se.EnsureSession(context.Background()); err != nil {
		t.Fatalf("EnsureSession with the chat bound: %v", err)
	}
	sb.mu.Lock()
	defer sb.mu.Unlock()
	if len(sb.started) != 1 || sb.started[0] != "chat-ensure" {
		t.Fatalf("backend Start calls = %v, want [chat-ensure]", sb.started)
	}
}

// A wrapped executor that does not implement the hook: EnsureSession is a
// no-op (the detached start then behaves as before), never a panic.
func TestDetachedExecutorEnsureSessionNoOp(t *testing.T) {
	// A real executor over a fake backend satisfies SessionEnsurer, so pick
	// a plain Executor product that does not: WrapDetachedExecer wraps any
	// Executor, and the hook must be a silent no-op over one.
	notS := &plainExecutor{}
	wrapped := WrapDetachedExecer(notS, nil)
	se, ok := wrapped.(interface {
		EnsureSession(ctx context.Context) error
	})
	if !ok {
		t.Fatal("the wrapper must offer the hook even over a non-implementing executor")
	}
	if err := se.EnsureSession(context.Background()); err != nil {
		t.Fatalf("EnsureSession over an executor without the method: %v", err)
	}
}

// plainExecutor implements Executor without the SessionEnsurer method.
type plainExecutor struct{ Executor }

func (p *plainExecutor) RunShell(ctx context.Context, command string) (string, error) {
	return "", nil
}

func (p *plainExecutor) WorkspaceRoot() string { return "/tmp" }
