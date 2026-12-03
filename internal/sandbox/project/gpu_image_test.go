// Block 3 (v0.8.21 F4): gpu.image in the project file — Parse rejections
// (image + rootfs / image + profile precedence, fail-closed at parse so an
// invalid file never reaches the trust prompt), summary naming the image,
// and store invalidation when the image changes. Failing first.

package project

import (
	"strings"
	"testing"

	"github.com/treeol/wakil/internal/sandbox/hisn"
)

func TestLoadGPUImageShape(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, `{"hisn":{"gpu":{"vendor":"rocm","image":"rocm","render_nodes":["renderD128"]}}}`)
	l, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	g := l.Surface.GPURequested
	if g == nil || g.Image != "rocm" {
		t.Errorf("image not decoded: %+v", g)
	}
	got := strings.Join(Summary(l), "\n")
	if !strings.Contains(got, "image") || !strings.Contains(got, "rocm") {
		t.Errorf("summary should name the image so trust shows it:\n%s", got)
	}
}

func TestLoadGPUImageRejects(t *testing.T) {
	for name, body := range map[string]string{
		"image ref":                      `{"hisn":{"gpu":{"vendor":"rocm","image":"ghcr.io/treeol/wakil-sandbox-rocm"}}}`,
		"image digest":                   `{"hisn":{"gpu":{"vendor":"rocm","image":"rocm@sha256:deadbeef"}}}`,
		"image tag":                      `{"hisn":{"gpu":{"vendor":"rocm","image":"rocm:latest"}}}`,
		"image case":                     `{"hisn":{"gpu":{"vendor":"rocm","image":"ROCM"}}}`,
		"image + rootfs":                 `{"hisn":{"gpu":{"vendor":"rocm","image":"rocm"},"rootfs":"wakil-dev"}}`,
		"image + profile":                `{"hisn":{"gpu":{"vendor":"rocm","image":"rocm"},"profile":"custom"}}`,
		"gpu + profile":                  `{"hisn":{"gpu":{"vendor":"rocm"},"profile":"custom"}}`,
		"gpu unknown image key spelling": `{"hisn":{"gpu":{"vendor":"rocm","image_name":"rocm"}}}`,
	} {
		dir := t.TempDir()
		write(t, dir, body)
		if _, err := Load(dir); err == nil {
			t.Errorf("%s: want a load error for %s", name, body)
		}
	}
}

// TestGPUImageChangeInvalidatesApproval: an approval for the imageless GPU
// config must not cover the same config with an image (and vice versa).
func TestGPUImageChangeInvalidatesApproval(t *testing.T) {
	dir := t.TempDir()
	plain := &hisn.GPURequest{Vendor: "rocm", RenderNodes: []string{"renderD128"}}
	withImage := &hisn.GPURequest{Vendor: "rocm", Image: "rocm", RenderNodes: []string{"renderD128"}}
	if err := ApproveGPU(dir, "ws1", plain); err != nil {
		t.Fatal(err)
	}
	if !GPUApproved(dir, "ws1", plain) {
		t.Error("approved plain config must read true")
	}
	if GPUApproved(dir, "ws1", withImage) {
		t.Error("the image variant must NOT be covered by the plain approval (re-approve after upgrade)")
	}
	if err := ApproveGPU(dir, "ws1", withImage); err != nil {
		t.Fatal(err)
	}
	if GPUApproved(dir, "ws1", plain) {
		t.Error("approving the image variant replaces the plain one")
	}
}
