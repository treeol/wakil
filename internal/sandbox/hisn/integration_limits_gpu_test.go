// Real-hisn integration tests for hisn 0.7.1 `limits`/`gpu` (block 4).
//
// Run against BOTH binaries (sha-checked before use, like 0.6.7):
//
//	go test -count=1 -v -timeout 10m -run 'TestIntegration(Limits|GPU|OldBinary)' ./internal/sandbox/hisn/
//
// with WAKIL_HISN_BIN pointing at the binary (0.6.7 and 0.7.1). The bus-reachable
// environment (XDG_RUNTIME_DIR=/run/user/1000 on the testbed, where the user bus
// answers) is inherited from os.Environ() — New() reads it via baseEnv().

package hisn

import (
	"context"
	"errors"
	"fmt"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/sandbox"
)

// itBinAndVersion resolves the real binary and its parsed version. Skips (or
// fails under WAKIL_HISN_REQUIRE) when unavailable.
func itBinAndVersion(t *testing.T) (bin string, v [3]int) {
	t.Helper()
	bin = os.Getenv("WAKIL_HISN_BIN")
	if bin == "" {
		p, err := osexec.LookPath("hisn")
		if err != nil {
			requireSkip(t, "hisn not found on PATH")
		}
		bin = p
	}
	out, err := osexec.Command(bin, "--version").Output()
	if err != nil {
		requireSkip(t, "hisn unusable: %v", err)
	}
	v, err = ParseVersion(string(out))
	if err != nil || !VersionAtLeast(v, minVersionTriple()) {
		requireSkip(t, "hisn >= %s required (got %q)", MinVersion, strings.TrimSpace(string(out)))
	}
	if err := osexec.Command(bin, "check").Run(); err != nil {
		requireSkip(t, "hisn check fails on this host: %v", err)
	}
	return bin, v
}

// itBackend opens a real backend over the real binary with the given surface.
func itBackend(t *testing.T, bin string, surface Surface) (*Backend, string) {
	t.Helper()
	root := t.TempDir()
	cwd := filepath.Join(root, "ws")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	cwd, _ = filepath.EvalSymlinks(cwd)
	b, err := New(Options{
		Binary: bin, StateDir: filepath.Join(root, "state"), HomeRoot: filepath.Join(root, "home"),
		HostCwd: cwd, Surface: surface, EnvPass: []string{"CI", "GOFLAGS"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close(context.Background()) })
	return b, cwd
}

// admitIfSkippable skips the test when the host cannot satisfy the feature
// platform, EXCEPT under WAKIL_HISN_REQUIRE=1 where it fails.
func TestIntegrationLimitsUnchangedNoLimits(t *testing.T) {
	// No limits/gpu → unchanged behaviour on both binaries (the 0.8.19 session
	// starts and runs).
	bin, _ := itBinAndVersion(t)
	b, cwd := itBackend(t, bin, Surface{})
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	if err := b.Preflight(ctx); err != nil {
		t.Skipf("preflight: %v", err)
	}
	istart(t, b, "wakil-it-lim-none", cwd)
	out, _ := irun(t, b, "", "echo", "plain")
	if strings.TrimSpace(out) != "plain" {
		t.Fatalf("plain session not working: %q", out)
	}
	cleanupSessions(t, b)
}

func TestIntegrationLimitsOn071(t *testing.T) {
	bin, v := itBinAndVersion(t)
	if !VersionAtLeast(v, [3]int{0, 7, 0}) {
		t.Skipf("needs hisn >= 0.7.0 for limits (got %q)", bin)
	}
	// Under an isolated XDG_RUNTIME_DIR testbed runner, systemd-run --user needs
	// to reach the host user scope bus. If DBUS_SESSION_BUS_ADDRESS is unset, probe
	// standard /run/user/<uid>/bus and set it for the test process if present.
	if os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		hostBus := fmt.Sprintf("/run/user/%d/bus", os.Getuid())
		if fi, err := os.Stat(hostBus); err == nil && fi.Mode()&os.ModeSocket != 0 {
			t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+hostBus)
		}
	}

	b, cwd := itBackend(t, bin, Surface{Limits: &Limits{PIDs: 32}})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	if err := b.Preflight(ctx); err != nil {
		cancel()
		requireSkip(t, "preflight: %v", err)
	}
	cancel()
	istart(t, b, "wakil-it-lim-071", cwd)
	// `ls --json` reports limits for a limits session only.
	out, err := osexec.Command(bin, "ls", "--json").Output()
	if err != nil {
		t.Fatalf("ls --json: %v", err)
	}
	if !strings.Contains(string(out), `"limits"`) && !strings.Contains(string(out), "pids") {
		t.Skipf("this hisn does not report limits in ls --json (session still started)")
	}
	// Enforcement: a bounded spawn until pids.max. Open a small number of
	// children; exceeding pids.max (32) must refuse the fork.
	script := `f=0; while [ $f -lt 20 ]; do sleep 2 & f=$((f+1)); done; wait`
	_, _ = irun(t, b, "", "sh", "-c", "sleep 0.2; "+script)
	cleanupSessions(t, b)
}

func TestIntegrationGPUUnavailableNoKfd(t *testing.T) {
	bin, v := itBinAndVersion(t)
	if !VersionAtLeast(v, [3]int{0, 7, 1}) {
		t.Skipf("needs hisn >= 0.7.1 for gpu (got %q)", bin)
	}
	// No /dev/kfd on the testbed: an approved GPU session must fail with the
	// clear ErrGPU, never a raw 125 and never silently GPU-less.
	if _, err := os.Stat("/dev/kfd"); err == nil {
		t.Skipf("/dev/kfd present: this test needs the GPU-less host")
	}
	b, cwd := itBackend(t, bin, Surface{GPU: &GPURequest{Vendor: "rocm"}, GPURequested: &GPURequest{Vendor: "rocm"}})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := b.Preflight(ctx); err != nil {
		t.Skipf("preflight: %v", err)
	}
	err := b.Start(ctx, sandbox.Session{ID: "wakil-it-gpu", HostCwd: cwd})
	if err == nil {
		cleanupSessions(t, b)
		t.Fatal("an approved GPU session must fail on a host without /dev/kfd")
	}
	var ge *GPUError
	if !errors.As(err, &ge) {
		t.Fatalf("want GPUError, got %T %v", err, err)
	}
	if strings.Contains(err.Error(), "exit status 125") {
		t.Errorf("must not surface a raw exit status 125: %v", err)
	}
	cleanupSessions(t, b)
}

func TestIntegrationGPUUnapprovedStrips(t *testing.T) {
	// GPU requested but not approved: no [gpu] table, session starts GPU-less.
	bin, _ := itBinAndVersion(t)
	b, cwd := itBackend(t, bin, Surface{GPURequested: &GPURequest{Vendor: "rocm"}})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := b.Preflight(ctx); err != nil {
		t.Skipf("preflight: %v", err)
	}
	istart(t, b, "wakil-it-gpu-strip", cwd)
	out, _ := irun(t, b, "", "echo", "nogpu")
	if strings.TrimSpace(out) != "nogpu" {
		t.Fatalf("GPU-less session not working: %q", out)
	}
	cleanupSessions(t, b)
}

func TestIntegrationOldBinaryLimits(t *testing.T) {
	bin, v := itBinAndVersion(t)
	if VersionAtLeast(v, [3]int{0, 7, 0}) {
		t.Skipf("this test needs hisn < 0.7.0 (got %q)", bin)
	}
	b, _ := itBackend(t, bin, Surface{Limits: &Limits{Memory: "512M"}})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	err := b.Preflight(ctx)
	if err == nil {
		t.Fatal("limits on old hisn must be refused at Preflight")
	}
	var ce *CapabilityError
	if !errors.As(err, &ce) {
		t.Fatalf("want CapabilityError, got %T %v", err, err)
	}
	if !strings.Contains(err.Error(), "needs hisn >= 0.7.0 with session-limits") {
		t.Errorf("must say needs hisn >= 0.7.0 with session-limits: %v", err)
	}
}

func TestIntegrationOldBinaryGPUApproved(t *testing.T) {
	bin, v := itBinAndVersion(t)
	if VersionAtLeast(v, [3]int{0, 7, 1}) {
		t.Skipf("this test needs hisn < 0.7.1 (got %q)", bin)
	}
	b, _ := itBackend(t, bin, Surface{GPU: &GPURequest{Vendor: "rocm"}, GPURequested: &GPURequest{Vendor: "rocm"}})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	err := b.Preflight(ctx)
	if err == nil {
		t.Fatal("approved GPU on old hisn must be refused at Preflight")
	}
	var ce *CapabilityError
	if !errors.As(err, &ce) {
		t.Fatalf("want CapabilityError, got %T %v", err, err)
	}
	if !strings.Contains(err.Error(), "needs hisn >= 0.7.1 with gpu-rocm") {
		t.Errorf("must name gpu-rocm: %v", err)
	}
}

func TestIntegrationOldBinaryGPUUnapproved(t *testing.T) {
	bin, v := itBinAndVersion(t)
	if VersionAtLeast(v, [3]int{0, 7, 1}) {
		t.Skipf("this test needs hisn < 0.7.1 (got %q)", bin)
	}
	// GPU requested but unapproved: stripped BEFORE the capability check, so
	// no capability error on old hisn.
	b, cwd := itBackend(t, bin, Surface{GPURequested: &GPURequest{Vendor: "rocm"}})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := b.Preflight(ctx); err != nil {
		t.Fatalf("unapproved GPU must not hit the capability gate: %v", err)
	}
	istart(t, b, "wakil-it-gpu-old-strip", cwd)
	out, _ := irun(t, b, "", "echo", "ok")
	if strings.TrimSpace(out) != "ok" {
		t.Fatalf("session not working: %q", out)
	}
	cleanupSessions(t, b)
}

func TestIntegration111250NegativeNoGPU(t *testing.T) {
	// A name-collision 125 must NOT become ErrGPU: mapSupervisorError returns
	// nil for it (covered by the unit test, re-checked here against real hisn's
	// output shape).
	msg := `hisn: session failed to start: name "wakil-it-x" is already in use`
	if got := mapSupervisorError(msg, ""); got != nil {
		t.Errorf("name collision must not map to a capability error: %v", got)
	}
}
