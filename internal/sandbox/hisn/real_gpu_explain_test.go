package hisn

// F1 namespace pin (0.8.21, C2-B5/B2): the REAL hisn 0.7.1 binary's
// `profile explain` output for a [gpu] profile must carry the capability
// "gpu:rocm" with label "kernel-surface", so the fake's compute_risks
// (fake_profile_test.go) and Wakil's waiver key (gpuExplainCapability) are
// pinned to the real vocabulary — not to the `capabilities --json` feature
// name "gpu-rocm" (CapabilityGPU), a DIFFERENT namespace used only by the
// capability preflight. Skips (never fails) when no hisn >= 0.7.1 is
// available — the skip is stated, so a silent skip is visible in CI logs.

import (
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// realHisn071 returns a real hisn >= 0.7.1 with gpu-rocm available, or skips.
// WAKIL_HISN_BIN may point at the sha-checked 0.7.1 binary.
func realHisn071(t *testing.T) string {
	t.Helper()
	bin := os.Getenv("WAKIL_HISN_BIN")
	if bin == "" {
		bin = filepath.Join(".tmp", "hisn-0.7.1", "hisn-x86_64-linux-gnu")
		if _, err := os.Stat(bin); err != nil {
			t.Skip("no WAKIL_HISN_BIN and no .tmp/hisn-0.7.1 binary")
		}
	}
	out, err := osexec.Command(bin, "--version").Output()
	v, perr := ParseVersion(string(out))
	if err != nil || perr != nil || !VersionAtLeast(v, [3]int{0, 7, 1}) {
		t.Skipf("need real hisn >= 0.7.1 (got %q %v)", strings.TrimSpace(string(out)), err)
	}
	// gpu-rocm must be listed as available (capabilities --json is the
	// PREFLIGHT namespace — asserted separately as present, not conflated
	// with the explain capability name).
	cout, err := osexec.Command(bin, "capabilities", "--json").Output()
	if err != nil || !strings.Contains(string(cout), `"gpu-rocm"`) {
		t.Skipf("gpu-rocm not in this hisn's capabilities: %v", err)
	}
	// gpu-rocm present in capabilities --json (feature namespace), but the
	// explain capability must be gpu:rocm (different namespace) — the pin.
	return bin
}

func TestRealHisnGPUExplainCapabilityName(t *testing.T) {
	bin := realHisn071(t)
	d := realDirs(t, "ws", "home", "out")
	surf := Surface{GPU: &GPURequest{Vendor: "rocm"}, GPURequested: &GPURequest{Vendor: "rocm"}}
	// renderForReal normalizes + builds the profile the same way production does.
	p := renderForReal(t, d[0], d[1], d[2], surf)
	if out, err := hisnRun(t, bin, "profile", "explain", p); err != nil {
		t.Fatalf("explain of a GPU profile: %v\n%s\n--- profile\n%s", err, out, mustRead(t, p))
	} else {
		doc, perr := parseExplain(out)
		if perr != nil {
			t.Fatalf("parseExplain: %v\n%s", perr, out)
		}
		if doc.Risk != "kernel-surface" {
			t.Errorf("explain risk = %q, want kernel-surface\n%s", doc.Risk, out)
		}
		found := false
		for _, c := range doc.Capabilities {
			if c.Capability == gpuExplainCapability && c.Label == "kernel-surface" {
				found = true
			}
		}
		if !found {
			t.Fatalf("explain must carry %q → kernel-surface:\n%s", gpuExplainCapability, out)
		}
		// The two namespaces must stay distinct.
		if gpuExplainCapability == CapabilityGPU {
			t.Error("explain capability and capabilities-feature must stay distinct namespaces")
		}
	}
	// A [limits]-only profile emits NO such capability (risk none) — the
	// fact the plan's mixed case rests on (measured). Pin it too.
	p2 := renderForReal(t, d[0], d[1], d[2], Surface{Limits: &Limits{Memory: "1G"}})
	if out, err := hisnRun(t, bin, "profile", "explain", p2); err != nil {
		t.Fatalf("explain of a limits profile: %v\n%s", err, out)
	} else if doc, perr := parseExplain(out); perr != nil || doc.Risk != "none" {
		t.Errorf("limits-only explain risk = %+v (%v), want none (limits emit no capability)\n%s", doc, perr, out)
	}
}

func TestRealHisnGPUExplainNoAckNeeded(t *testing.T) {
	// hisn itself never demands an ack for kernel-surface: `profile validate`
	// of a GPU profile with NO risk_ack anywhere must pass (verified
	// empirically against the 0.7.1 binary — Wakil's F1 premise).
	bin := realHisn071(t)
	d := realDirs(t, "ws", "home", "out")
	p := renderForReal(t, d[0], d[1], d[2], Surface{GPU: &GPURequest{Vendor: "rocm"}, GPURequested: &GPURequest{Vendor: "rocm"}})
	if out, err := hisnRun(t, bin, "profile", "validate", p); err != nil {
		t.Fatalf("hisn must accept a GPU profile without risk_ack: %v\n%s\n--- profile\n%s", err, out, mustRead(t, p))
	}
}
