package exec

import (
	"context"
	"reflect"
	"testing"

	"github.com/treeol/wakil/internal/sandbox"
)

// fakeDetachedBackend is a DetachedBackend test double recording starts.
type fakeDetachedBackend struct {
	spec *sandbox.ExecSpec
	argv []string
}

func (f *fakeDetachedBackend) StartDetached(_ context.Context, _ string, argv []string) (string, string, error) {
	f.argv = argv
	return "ex-1", "1", nil
}
func (f *fakeDetachedBackend) DetachedStatus(context.Context, string, string, string) (bool, int, error) {
	return false, 0, nil
}
func (f *fakeDetachedBackend) DetachedOutput(context.Context, string, string, string, int64, int64) (string, int64, error) {
	return "", 0, nil
}
func (f *fakeDetachedBackend) SignalDetached(context.Context, string, string, string, string) error {
	return nil
}
func (f *fakeDetachedBackend) WaitDetached(context.Context, string, string, string, int64, int) (int, int64, error) {
	return 0, 0, nil
}

// fakeSpecBackend additionally implements DetachedSpecBackend.
type fakeSpecBackend struct {
	fakeDetachedBackend
	spec sandbox.ExecSpec
}

func (f *fakeSpecBackend) StartDetachedSpec(_ context.Context, _ string, spec sandbox.ExecSpec) (string, string, error) {
	f.spec = spec
	return "ex-spec", "2", nil
}

func TestDetachedStartForwardsRootAndSigningEnv(t *testing.T) {
	sb := &shBackend{root: t.TempDir()}
	ex := NewBackendExecutor(sb, BackendOptions{
		Label:              "test",
		SigningKey:         "ssh-ed25519 AAAATEST test@example",
		AllowedSignersPath: "/run/hisn/home/.wakil-allowed-signers",
	})
	defer ex.Close()
	be := &fakeSpecBackend{}
	w := &detachedExecutor{Executor: ex, backend: be, root: "/work/root"}
	id, inc, err := w.DetachedStart(context.Background(), []string{"sh", "-c", "echo hi"})
	if err != nil {
		t.Fatal(err)
	}
	if id != "ex-spec" || inc != "2" {
		t.Fatalf("got %q/%q, want ex-spec/2", id, inc)
	}
	if be.spec.Cwd != "/work/root" {
		t.Errorf("Cwd = %q, want %q", be.spec.Cwd, "/work/root")
	}
	if !reflect.DeepEqual(be.spec.Argv, []string{"sh", "-c", "echo hi"}) {
		t.Errorf("Argv = %v", be.spec.Argv)
	}
	wantEnv := ex.signingEnv()
	if len(wantEnv) == 0 {
		t.Fatal("signingEnv unexpectedly empty")
	}
	if !reflect.DeepEqual(be.spec.Env, wantEnv) {
		t.Errorf("Env = %v, want %v", be.spec.Env, wantEnv)
	}
	if be.argv != nil {
		t.Errorf("plain StartDetached must not be called when spec backend present, argv=%v", be.argv)
	}
}

func TestDetachedStartFailsClosedWithoutSpecBackend(t *testing.T) {
	sb := &shBackend{root: t.TempDir()}
	ex := NewBackendExecutor(sb, BackendOptions{
		Label:              "test",
		SigningKey:         "ssh-ed25519 AAAATEST test@example",
		AllowedSignersPath: "/run/hisn/home/.wakil-allowed-signers",
	})
	defer ex.Close()
	be := &fakeDetachedBackend{}
	w := &detachedExecutor{Executor: ex, backend: be, root: "/work/root"}
	_, _, err := w.DetachedStart(context.Background(), []string{"sh", "-c", "echo hi"})
	if err == nil {
		t.Fatal("want fail-closed error, got nil")
	}
	if err.Error() != "detached exec backend does not support signing environment enforcement" {
		t.Errorf("err = %q", err)
	}
	if be.argv != nil {
		t.Errorf("StartDetached must not be called when failing closed, argv=%v", be.argv)
	}
}
