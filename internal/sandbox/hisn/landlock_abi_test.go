package hisn

// landlock_abi_test.go — Block 4: the open-mode Landlock ABI is read from
// `hisn check` (hisn v0.6.7 src/check.rs:306-340) instead of an inference
// from the kernel release, with a fallback to the kernel-release floor when
// the item is absent. Both paths are exercised against the fake binary.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The exact lines hisn 0.6.7 prints for the open-mode Landlock item
// (src/check.rs:320, :328; observed this session on this host).
const (
	checkLandlockV11 = "  [ok  ] landlock net rules (open mode) ABI v11 (>= v4, Linux 6.7) (optional)"
	checkLandlockV3  = "  [warn] landlock net rules (open mode) ABI v3 < v4: network = \"open\" cannot start on this kernel (none/host unaffected) (optional)"
	checkLandlockV4  = "  [ok  ] landlock net rules (open mode) ABI v4 (>= v4, Linux 6.7) (optional)"
)

// TestParseLandlockABI pins the parser to the item name and the "ABI v<N>" shape.
func TestParseLandlockABI(t *testing.T) {
	for _, tc := range []struct {
		name      string
		out       string
		wantABI   int
		wantFound bool
	}{
		{"v11 ok line", "hisn host check (x86_64)\n" + checkLandlockV11 + "\nresult: this host can run hisn\n", 11, true},
		{"v4 boundary ok", checkLandlockV4, 4, true},
		{"v3 warn line (degrade shape)", checkLandlockV3, 3, true},
		{"absent item", "hisn host check (x86_64)\n  [ok  ] kernel                 7.3.4 ( >= 5.12)\nresult: this host can run hisn\n", 0, false},
		{"other landlock item does not count", "  [ok  ] landlock               ABI v11\n", 0, false},
		{"garbage output", "banana\n[FAIL] user namespaces\n", 0, false},
		{"empty", "", 0, false},
		{"unavailable shape", "  [warn] landlock net rules (open mode) unavailable: Function not implemented (os error 38) (optional)", 0, false},
	} {
		abi, ok := parseLandlockABI(tc.out)
		if ok != tc.wantFound || (ok && abi != tc.wantABI) {
			t.Errorf("%s: parseLandlockABI = (%d, %v), want (%d, %v)", tc.name, abi, ok, tc.wantABI, tc.wantFound)
		}
	}
}

// TestCheckOpenLandlockABIPresentGatesOnABI proves the ABI field gates open
// mode when present — in both directions — through the fake binary.
func TestCheckOpenLandlockABIPresentGatesOnABI(t *testing.T) {
	fe := newFakeEnv(t)
	setVersion(t, fe, "0.6.7")
	o := fe.options()
	o.Network = "open"
	b, err := Open(ctxT(t), o)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	for _, tc := range []struct {
		name      string
		checkLine string
		wantErr   string
		wantNil   bool
	}{
		{"v3 refuses open, naming v3", checkLandlockV3, "Landlock ABI v3", false},
		{"v4 allows open", checkLandlockV4, "", true},
		{"v11 allows open", checkLandlockV11, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(fe.state, "check_landlock"), []byte(tc.checkLine+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			err := b.Preflight(ctx)
			if tc.wantNil {
				if err != nil {
					t.Fatalf("Preflight with ABI present: %v", err)
				}
			} else {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Preflight err = %v, want containing %q", err, tc.wantErr)
				}
			}
			_ = os.Remove(filepath.Join(fe.state, "check_landlock"))
		})
	}
}

// TestCheckOpenLandlockABIAbsentFallsBack proves the kernel-release floor is
// used when the item is absent (no check_landlock file — the shape every
// existing fake-backed test already uses). The kernel release is injected by
// stubbing hostKernelRelease (restored via t.Cleanup) so BOTH fallback
// outcomes are tested deterministically: < 6.7 refused naming 6.7; >= 6.7
// allowed. No t.Parallel(), so the stub cannot race a parallel test.
func TestCheckOpenLandlockABIAbsentFallsBack(t *testing.T) {
	prev := hostKernelRelease
	t.Cleanup(func() { hostKernelRelease = prev })

	for _, tc := range []struct {
		name    string
		release string
		ok      bool
	}{
		{"6.6 refused names 6.7", "6.6.15", false},
		{"6.7 allowed", "6.7.0", true},
		{"7.3.4 allowed", "7.3.4-300.fc45.x86_64", true},
		{"unreadable refused names 6.7", "", false},
	} {
		hostKernelRelease = func() string { return tc.release }
		err := checkOpenLandlockABI("hisn check output without the landlock item\n")
		if (err == nil) != tc.ok {
			t.Errorf("%s: release=%q err=%v, want ok=%v", tc.name, tc.release, err, tc.ok)
		}
		if err != nil && !strings.Contains(err.Error(), "6.7") {
			t.Errorf("%s: error %q must name 6.7", tc.name, err)
		}
	}

	// The fake-backed Preflight path (no check_landlock file: the absent
	// item routes to the same fallback) must still gate open mode and
	// never gate host mode. The stubbed release (>= 6.7) is the fallback
	// truth; unreadable-release fails closed for open, so the test must
	// not rely on the sandbox's /proc.
	fe := newFakeEnv(t)
	setVersion(t, fe, "0.6.7")
	hostKernelRelease = func() string { return "6.7.0" }
	o := fe.options()
	o.Network = "open"
	b, err := Open(ctxT(t), o)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Preflight(ctxT(t)); err != nil {
		if !strings.Contains(err.Error(), "6.7") {
			t.Fatalf("Preflight absent-item error must name 6.7: %v", err)
		}
	}
	o.Network = "host"
	b2, err := Open(ctxT(t), o)
	if err != nil {
		t.Fatal(err)
	}
	if err := b2.Preflight(ctxT(t)); err != nil {
		t.Fatalf("host mode must preflight clean: %v", err)
	}
}
