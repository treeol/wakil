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
