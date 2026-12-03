// GPU approval store tests (block 3): none / approved / changed / revoked /
// corrupted, and the effective-surface strip in wiring. Failing first.

package project

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/treeol/wakil/internal/sandbox/hisn"
)

func TestGPUApprovalLifecycle(t *testing.T) {
	dir := t.TempDir()
	g := &hisn.GPURequest{Vendor: "rocm", RenderNodes: []string{"renderD128", "renderD129"}}
	if GPUApproved(dir, "ws1", g) {
		t.Error("no approval yet must be false")
	}
	if err := ApproveGPU(dir, "ws1", g); err != nil {
		t.Fatal(err)
	}
	if !GPUApproved(dir, "ws1", g) {
		t.Error("approved must read true")
	}
	reordered := &hisn.GPURequest{Vendor: "rocm", RenderNodes: []string{"renderD129", "renderD128", "renderD128"}}
	if !GPUApproved(dir, "ws1", reordered) {
		t.Error("canonical form: node order and duplicates must not matter")
	}
	empt := &hisn.GPURequest{Vendor: "rocm"}
	if GPUApproved(dir, "ws1", empt) {
		t.Error("a different config (empty nodes != explicit nodes) must not match")
	}
	other := &hisn.GPURequest{Vendor: "rocm", RenderNodes: []string{"renderD130"}}
	if GPUApproved(dir, "ws1", other) {
		t.Error("a changed gpu config invalidates the approval")
	}
	if GPUApproved(dir, "ws2", g) {
		t.Error("approval must be keyed by workspace")
	}
	if err := RevokeGPU(dir, "ws1"); err != nil {
		t.Fatal(err)
	}
	if GPUApproved(dir, "ws1", g) {
		t.Error("revoked must behave as never approved")
	}
}

func TestGPUStoreCorruptFailsClosed(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, GPUApprovalsFile), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if GPUApproved(dir, "ws1", &hisn.GPURequest{Vendor: "rocm"}) {
		t.Error("a corrupt store must fail closed")
	}
	// And approving over a corrupt store must refuse, not wipe it.
	if err := ApproveGPU(dir, "ws1", &hisn.GPURequest{Vendor: "rocm"}); err == nil {
		t.Error("ApproveGPU over a corrupt store must refuse")
	}
	// The other workspace's records must survive a new approval.
	dir2 := t.TempDir()
	g := &hisn.GPURequest{Vendor: "rocm"}
	if err := ApproveGPU(dir2, "wsA", g); err != nil {
		t.Fatal(err)
	}
	if err := ApproveGPU(dir2, "wsB", g); err != nil {
		t.Fatal(err)
	}
	if !GPUApproved(dir2, "wsA", g) {
		t.Error("approving wsB must not drop wsA")
	}
}

func TestGPUApproveReplaces(t *testing.T) {
	// A workspace holds at most one approved GPU config: approving a new one
	// replaces the old, so a tightened-then-rewidened config can never
	// silently re-activate a stale approval.
	dir := t.TempDir()
	a := &hisn.GPURequest{Vendor: "rocm"}                                      // all renderD*
	b := &hisn.GPURequest{Vendor: "rocm", RenderNodes: []string{"renderD128"}} // tightened
	if err := ApproveGPU(dir, "ws1", a); err != nil {
		t.Fatal(err)
	}
	if err := ApproveGPU(dir, "ws1", b); err != nil {
		t.Fatal(err)
	}
	if GPUApproved(dir, "ws1", a) {
		t.Error("the replaced config A must no longer be approved")
	}
	if !GPUApproved(dir, "ws1", b) {
		t.Error("the new config B must be approved")
	}
}

func TestCanonicalGPU(t *testing.T) {
	a := CanonicalGPU(&hisn.GPURequest{Vendor: "rocm", RenderNodes: []string{"renderD1", "renderD2"}})
	b := CanonicalGPU(&hisn.GPURequest{Vendor: "rocm", RenderNodes: []string{"renderD2", "renderD1", "renderD2"}})
	if a != b {
		t.Errorf("canonical form must dedupe+sort: %q vs %q", a, b)
	}
	if CanonicalGPU(nil) != "" {
		t.Error("nil canonical must be empty")
	}
}

func TestGPUStoreConcurrentWriters(t *testing.T) {
	// Two writers (two `wakil sandbox trust` processes) must not lose a revoke:
	// the per-store flock serializes the read-modify-write, so approving wsB
	// after revoking wsA cannot resurrect wsA.
	dir := t.TempDir()
	g := &hisn.GPURequest{Vendor: "rocm"}
	if err := ApproveGPU(dir, "wsA", g); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 2)
	go func() { done <- RevokeGPU(dir, "wsA") }()
	go func() { done <- ApproveGPU(dir, "wsB", g) }()
	for i := 0; i < 2; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if GPUApproved(dir, "wsA", g) {
		t.Error("the revoke must not be resurrected by the concurrent approve")
	}
	if !GPUApproved(dir, "wsB", g) {
		t.Error("the concurrent approve must survive")
	}
}
