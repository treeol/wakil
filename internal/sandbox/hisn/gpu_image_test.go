// Block 3 (v0.8.21 F4): the GPU image name is part of the canonical GPU
// form and is validated name-only. Failing first: they reference
// GPURequest.Image which does not exist yet.

package hisn

import (
	"encoding/json"
	"testing"
)

// TestCanonicalGPUImageGoldens pins the canonical GPU form byte-exactly:
// image omitted when empty (same "empty ≡ omitted" rule as nodes), the
// old form (vendor|nodes…) is byte-identical for image-less configs, and
// the image form is vendor|image|nodes….
func TestCanonicalGPUImageGoldens(t *testing.T) {
	cases := map[string]string{
		`{"vendor":"rocm"}`:                                              "rocm",
		`{"vendor":"rocm","render_nodes":["renderD128"]}`:                "rocm|renderD128",
		`{"vendor":"rocm","image":"rocm"}`:                                "rocm|rocm",
		`{"vendor":"rocm","image":"rocm","render_nodes":["renderD129"]}`: "rocm|rocm|renderD129",
		// empty image is indistinguishable from absent (empty ≡ omitted).
		`{"vendor":"rocm","image":"","render_nodes":["renderD128"]}`: "rocm|renderD128",
	}
	for in, want := range cases {
		g := mustParseGPU(t, in)
		if got := CanonicalGPU(g); got != want {
			t.Errorf("CanonicalGPU(%s) = %q, want %q", in, got, want)
		}
	}
	// Image change invalidates the approval: different image ⇒ different form.
	a := CanonicalGPU(&GPURequest{Vendor: "rocm", Image: "rocm"})
	b := CanonicalGPU(&GPURequest{Vendor: "rocm"})
	if a == b {
		t.Errorf("an image config must not share an approval with an imageless one: %q", a)
	}
}

func mustParseGPU(t *testing.T, in string) *GPURequest {
	t.Helper()
	var g GPURequest
	if err := json.Unmarshal([]byte(in), &g); err != nil {
		t.Fatalf("unmarshal %s: %v", in, err)
	}
	return &g
}

// TestValidateGPUImageNames: only "" and "rocm" are accepted; everything
// that could name an arbitrary image reference, registry, tag or digest
// is rejected (a repo file must never select an image by reference).
func TestValidateGPUImageNames(t *testing.T) {
	for _, img := range []string{"", "rocm"} {
		if err := ValidateGPU(&GPURequest{Vendor: "rocm", Image: img}); err != nil {
			t.Errorf("image %q: unexpected error: %v", img, err)
		}
	}
	for _, img := range []string{
		"rocm@sha256:deadbeef", "ghcr.io/treeol/wakil-sandbox-rocm", "rocm:latest",
		"ROCM", "Rocm", " rocm", "rocm ", "rocm/sandbox", "wakil-dev-rocm", "latest",
		"auto", "default",
	} {
		if err := ValidateGPU(&GPURequest{Vendor: "rocm", Image: img}); err == nil {
			t.Errorf("image %q: want a validation error", img)
		}
	}
}
