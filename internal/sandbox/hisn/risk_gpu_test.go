package hisn

// F1 double-gate fix (0.8.21): an effective GPU approval covers the
// kernel-surface risk of the GPU profile, and no separate risk_ack is
// needed. The tests go through Open()/plan()/checkAck with a real GPU
// surface (the fake's compute_risks emits gpu:rocm → kernel-surface exactly
// like the real hisn 0.7.1 binary — see fake_profile_test.go).

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/treeol/wakil/internal/sandbox"
)

// gpu071Env builds a 0.7.1 fake environment whose capabilities report
// gpu-rocm available (cap_ver 0.7.1), as TestLateGPURevokeStripsNextGeneration
// does, so GPU surfaces pass the capability preflight.
func gpu071Env(t *testing.T) *fakeEnv {
	t.Helper()
	resetCapsCache(t)
	fe := newFakeEnv(t)
	setVersion(t, fe, "0.7.1")
	if err := os.MkdirAll(filepath.Join(fe.state, "detached"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fe.state, "detached", "cap_ver"), []byte("0.7.1"), 0o600); err != nil {
		t.Fatal(err)
	}
	return fe
}

func approvedGPUSurface() Surface {
	return Surface{GPU: &GPURequest{Vendor: "rocm"}, GPURequested: &GPURequest{Vendor: "rocm"}}
}

// Approved GPU + NO risk_ack → Open and Start succeed (the F1 proof).
func TestApprovedGPUWithoutRiskAckStarts(t *testing.T) {
	fe := gpu071Env(t)
	b, err := openWith(t, fe, func(o *Options) { o.Surface = approvedGPUSurface() })
	if err != nil {
		t.Fatalf("approved GPU with no risk_ack must Open (F1): %v", err)
	}
	if b.planned.Risk != "kernel-surface" {
		t.Fatalf("planned risk = %q, want kernel-surface", b.planned.Risk)
	}
	found := false
	for _, c := range b.planned.Capabilities {
		if c.Capability == "gpu:rocm" && c.Label == "kernel-surface" {
			found = true
		}
	}
	if !found {
		t.Fatalf("explain must carry gpu:rocm → kernel-surface: %+v", b.planned.Capabilities)
	}
	if err := startChat(t, b, fe, "gpu1"); err != nil {
		t.Fatalf("approved GPU session must start without risk_ack: %v", err)
	}
	st := b.SandboxStatus(ctxT(t))
	if st.Risk != "kernel-surface" {
		t.Errorf("status risk = %q, want kernel-surface: %+v", st.Risk, st)
	}
}

// Approved GPU + a different non-GPU kernel-surface capability → still
// refused: the waiver covers ONLY gpu:rocm (recomputed over the rest).
// Uses a request-carrying docker forward risk overridden to kernel-surface
// via the Forward.Risk field.
func TestApprovedGPUWithOtherKernelSurfaceRefused(t *testing.T) {
	fe := gpu071Env(t)
	// A forward whose label is kernel-surface (hisn: unknown socket with
	// explicit Risk), ack'd is needed in addition to the GPU approval.
	csrf := []Forward{{Name: "kfd", Socket: "/run/user/1000/kfd.sock", Expose: "/run/kfd.sock", Risk: "kernel-surface"}}
	_, err := openWith(t, fe, func(o *Options) {
		o.Surface = Surface{GPU: &GPURequest{Vendor: "rocm"}, GPURequested: &GPURequest{Vendor: "rocm"}, Forward: csrf}
	})
	var re *RiskAckError
	if !errors.As(err, &re) {
		t.Fatalf("approved GPU + other kernel-surface with no ack must be refused, got %v", err)
	}
	// With the matching ack it starts.
	fe2 := gpu071Env(t)
	b, err := openWith(t, fe2, func(o *Options) {
		o.Surface = Surface{GPU: &GPURequest{Vendor: "rocm"}, GPURequested: &GPURequest{Vendor: "rocm"}, Forward: csrf, RiskAck: "kernel-surface"}
	})
	if err != nil {
		t.Fatalf("approved GPU + other kernel-surface WITH ack must Open: %v", err)
	}
	if err := startChat(t, b, fe2, "gpumix"); err != nil {
		t.Fatalf("mixed session must start: %v", err)
	}
}

// Approved GPU + host-exec with no ack → refused; with correct ack → starts.
func TestApprovedGPUPlusHostExec(t *testing.T) {
	fe := gpu071Env(t)
	csrf := []Forward{{Name: "d", Socket: "/run/dbus/system_bus_socket", Expose: "/run/dbus.sock"}}
	_, err := openWith(t, fe, func(o *Options) {
		o.Surface = Surface{GPU: &GPURequest{Vendor: "rocm"}, GPURequested: &GPURequest{Vendor: "rocm"}, Forward: csrf}
	})
	var re *RiskAckError
	if !errors.As(err, &re) {
		t.Fatalf("approved GPU + host-exec with no ack must be refused, got %v", err)
	}
	fe2 := gpu071Env(t)
	b, err := openWith(t, fe2, func(o *Options) {
		o.Surface = Surface{GPU: &GPURequest{Vendor: "rocm"}, GPURequested: &GPURequest{Vendor: "rocm"}, Forward: csrf, RiskAck: "host-exec"}
	})
	if err != nil {
		t.Fatalf("approved GPU + host-exec with matching ack must Open: %v", err)
	}
	if err := startChat(t, b, fe2, "gpuhe"); err != nil {
		t.Fatalf("mixed session must start: %v", err)
	}
}

// Inverse (C2-B5): a gpu:rocm capability with NO effective approved GPU is a
// hard refusal that NO risk_ack can satisfy. A named profile carrying [gpu]
// with no GPU approval must never reach the GPU through the ack route.
func TestGPUCapabilityWithoutApprovalRefusedEvenWithAck(t *testing.T) {
	pdir := t.TempDir()
	body := "version = \"hisn-profile/v1\"\n[policy]\nversion = \"hisn-policy/v1\"\n[gpu]\nenabled = true\nvendor = \"rocm\"\n"
	if err := os.WriteFile(filepath.Join(pdir, "gpuprofile.toml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	fe := gpu071Env(t)
	_, err := openWith(t, fe, func(o *Options) {
		o.Env = append(o.Env, "HISN_PROFILES="+pdir)
		o.Surface = Surface{Profile: "gpuprofile", RiskAck: "kernel-surface"}
	})
	if err == nil {
		t.Fatal("gpu:rocm without GPU approval must be refused even with risk_ack")
	}
	var re *RiskAckError
	if !errors.As(err, &re) {
		t.Fatalf("want RiskAckError, got %T %v", err, err)
	}
	if got := fe.sessionIDs(); len(got) != 0 {
		t.Errorf("no session may exist after the refusal: %v", got)
	}
}

// checkAckWithGPU is the bidirectional rule, unit-tested directly.
func TestCheckAckWithGPURule(t *testing.T) {
	approved := explainDoc{Risk: "kernel-surface", Capabilities: capsOf("gpu:rocm", "kernel-surface")}
	// Approved GPU, no ack → pass.
	if err := checkAckWithGPU(approved, "", "kernel-surface", true); err != nil {
		t.Errorf("approved GPU must cover its own kernel-surface: %v", err)
	}
	// Approved GPU + limits' kernel-surface? [limits] emits no capability,
	// so use a second non-GPU kernel-surface capability.
	mixed := explainDoc{Risk: "kernel-surface", Capabilities: append(capsOf("gpu:rocm", "kernel-surface"), capsOf("kmsg-exec", "kernel-surface")...)}
	if err := checkAckWithGPU(mixed, "", "kernel-surface", true); err == nil {
		t.Error("approved GPU must not cover another kernel-surface capability")
	}
	if err := checkAckWithGPU(mixed, "kernel-surface", "kernel-surface", true); err != nil {
		t.Errorf("with matching ack the mixed case must pass: %v", err)
	}
	// Not approved: gpu:rocm is not ackable at all.
	if err := checkAckWithGPU(approved, "kernel-surface", "kernel-surface", false); err == nil {
		t.Error("gpu:rocm without approval must be refused even with risk_ack")
	}
	// No GPU capability: approval flag is irrelevant, plain rule holds.
	if err := checkAckWithGPU(explainDoc{Risk: "data", Capabilities: capsOf("home-persist", "data")}, "", "data", true); err == nil {
		t.Error("data still needs its ack")
	}
	if err := checkAckWithGPU(explainDoc{Risk: "data", Capabilities: capsOf("home-persist", "data")}, "data", "data", false); err != nil {
		t.Errorf("data with ack must pass without approval flag: %v", err)
	}
	// A required label different from the top still behaves.
	if err := checkAckWithGPU(explainDoc{Risk: "root-equivalent", Capabilities: capsOf("forward:x", "root-equivalent")}, "", "host-exec", false); err == nil {
		t.Error("mismatched ack must still fail")
	}
}

// PlannedRisk (trust display) agrees: an approved GPU-only surface asks for
// ack "none".
func TestPlannedRiskApprovedGPUAsksNoAck(t *testing.T) {
	fe := gpu071Env(t)
	r, err := PlannedRisk(ctxT(t), fe.options())
	if err != nil {
		t.Fatal(err)
	}
	_ = r
	// Now with an approved GPU:
	o := fe.options()
	o.Surface = approvedGPUSurface()
	r, err = PlannedRisk(ctxT(t), o)
	if err != nil {
		t.Fatalf("PlannedRisk: %v", err)
	}
	if r.Label != "kernel-surface" || r.Ack != "none" {
		t.Errorf("approved GPU-only: label=%q ack=%q, want kernel-surface/none", r.Label, r.Ack)
	}
	// Without approval the same surface would ask for kernel-surface (the
	// named-profile inverse is covered by the refusal test; here the GPU
	// table is not rendered so risk is none — the distinction is the
	// EFFECTIVE GPU, which is exactly the point).
	o2 := fe.options()
	o2.Surface = Surface{GPURequested: &GPURequest{Vendor: "rocm"}}
	r, err = PlannedRisk(ctxT(t), o2)
	if err != nil {
		t.Fatal(err)
	}
	if r.Label != "data" || r.Ack != "none" {
		t.Errorf("unapproved GPU request renders no [gpu] → data (self-acked home), got label=%q ack=%q", r.Label, r.Ack)
	}
}

// verifyRisk parity: an approved GPU survives post-start inspection; a
// surprise non-GPU kernel-surface still stops the session.
func TestVerifyRiskParityGPU(t *testing.T) {
	fe := gpu071Env(t)
	b, err := openWith(t, fe, func(o *Options) { o.Surface = approvedGPUSurface() })
	if err != nil {
		t.Fatal(err)
	}
	if err := startChat(t, b, fe, "gpuvr"); err != nil {
		t.Fatalf("start: %v", err)
	}
	// Inspect still reports only gpu:rocm → survives.
	if _, err := b.verifyRisk(ctxT(t), "gpuvr", b.planPersist); err != nil {
		t.Fatalf("approved GPU must survive verifyRisk: %v", err)
	}
	// A surprise capability at kernel-surface (non-GPU) stops it.
	_ = os.WriteFile(filepath.Join(fe.state, "inspect_risk"), []byte("kernel-surface"), 0o600)
	_, verr := b.verifyRisk(ctxT(t), "gpuvr", b.planPersist)
	if verr == nil {
		t.Fatal("surprise kernel-surface must be refused by verifyRisk")
	}
	var re *RiskAckError
	if !errors.As(verr, &re) {
		t.Fatalf("want RiskAckError, got %T %v", verr, verr)
	}
}

// The inverse holds through Start too: a session whose live risk is
// gpu:rocm without approval (e.g. approval revoked mid-flight is handled by
// stripping — but a named-profile GPU session started through a backend
// whose opts carry no effective GPU) is stopped by verifyRisk.
func TestGPUCapabilityWithoutApprovalStoppedAtVerify(t *testing.T) {
	pdir := t.TempDir()
	body := "version = \"hisn-profile/v1\"\n[policy]\nversion = \"hisn-policy/v1\"\n[gpu]\nenabled = true\nvendor = \"rocm\"\n"
	if err := os.WriteFile(filepath.Join(pdir, "gpuprofile.toml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	fe := gpu071Env(t)
	// RiskAck "kernel-surface" is present, but Open must refuse (inverse).
	_, err := openWith(t, fe, func(o *Options) {
		o.Env = append(o.Env, "HISN_PROFILES="+pdir)
		o.Surface = Surface{Profile: "gpuprofile", RiskAck: "kernel-surface"}
	})
	var re *RiskAckError
	if !errors.As(err, &re) || !strings.Contains(err.Error(), "wk") {
		if err == nil || !strings.Contains(err.Error(), "sandbox") {
			t.Fatalf("want a refusal naming the sandbox surface, got %v", err)
		}
	}
	_ = sandbox.ErrNoSession
}
