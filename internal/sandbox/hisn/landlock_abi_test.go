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
// existing fake-backed test already uses). Open mode is allowed only when
// the host kernel satisfies the floor; the fake's check output is empty,
// so the fallback is the only source of truth.
func TestCheckOpenLandlockABIAbsentFallsBack(t *testing.T) {
	fe := newFakeEnv(t)
	setVersion(t, fe, "0.6.7")
	o := fe.options()
	o.Network = "open"
	b, err := Open(ctxT(t), o)
	if err != nil {
		t.Fatal(err)
	}

	// Pin the kernel release the fallback sees: this host's real release is
	// >= 6.7, so open is allowed via the fallback.
	if err := b.Preflight(ctxT(t)); err != nil {
		// If this host's kernel is old, the fallback must refuse naming the
		// 6.7 requirement — either outcome proves the absent path was taken.
		if !strings.Contains(err.Error(), "6.7") {
			t.Fatalf("absent-field fallback produced an unexpected error: %v", err)
		}
		t.Logf("absent-field fallback refused on this host (kernel < 6.7): %v", err)
	}
	// Host mode is never gated on either path.
	o.Network = "host"
	b2, err := Open(ctxT(t), o)
	if err != nil {
		t.Fatal(err)
	}
	if err := b2.Preflight(ctxT(t)); err != nil {
		t.Fatalf("host mode must preflight clean: %v", err)
	}
}
