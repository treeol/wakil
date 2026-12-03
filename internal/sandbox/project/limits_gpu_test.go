// Block 1 (hisn 0.7.1): project-file schema for `hisn.limits` and `hisn.gpu`.
// Failing first: these tests reference Surface fields that do not exist yet.

package project

import (
	"strings"
	"testing"
)

func TestLoadLimitsValidValues(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, `{"hisn":{"limits":{"memory":"512M","swap":"128M","cpus":2.5,"pids":64}}}`)
	l, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	lim := l.Surface.Limits
	if lim == nil || lim.Memory != "512M" || lim.Swap != "128M" || lim.CPUs != 2.5 || lim.PIDs != 64 {
		t.Errorf("limits not decoded: %+v", lim)
	}
	if l.Surface.Empty() {
		t.Error("a limits-only file is not empty: it needs the file approval")
	}
	if !l.Needs() {
		t.Error("a limits-only file needs the file approval (like every non-empty file)")
	}
	got := strings.Join(Summary(l), "\n")
	if !strings.Contains(got, "limits") || !strings.Contains(got, "512M") {
		t.Errorf("summary should name the limits:\n%s", got)
	}
}

func TestLoadLimitsInvalidValues(t *testing.T) {
	for name, body := range map[string]string{
		"bad memory":         `{"hisn":{"limits":{"memory":"banana"}}}`,
		"memory no suffix":   `{"hisn":{"limits":{"memory":"512"}}}`,
		"memory below floor": `{"hisn":{"limits":{"memory":"32M"}}}`,
		"bad swap":           `{"hisn":{"limits":{"swap":"banana"}}}`,
		"cpus too small":     `{"hisn":{"limits":{"cpus":0.001}}}`,
		"cpus too big":       `{"hisn":{"limits":{"cpus":2048}}}`,
		"cpus nonfinite":     `{"hisn":{"limits":{"cpus":1e999}}}`,
		"pids zero":          `{"hisn":{"limits":{"pids":0}}}`,
		"pids below floor":   `{"hisn":{"limits":{"pids":8}}}`,
		"pids fractional":    `{"hisn":{"limits":{"pids":16.5}}}`,
		"unknown limits key": `{"hisn":{"limits":{"memory":"512M","bogus":1}}}`,
		"empty limits":       `{"hisn":{"limits":{}}}`,
	} {
		dir := t.TempDir()
		write(t, dir, body)
		if _, err := Load(dir); err == nil {
			t.Errorf("%s: want a load error for %s", name, body)
		}
	}
}

func TestLoadGPUShape(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, `{"hisn":{"gpu":{"vendor":"rocm","render_nodes":["renderD128"]}}}`)
	l, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	g := l.Surface.GPURequested
	if g == nil || g.Vendor != "rocm" || len(g.RenderNodes) != 1 || g.RenderNodes[0] != "renderD128" {
		t.Errorf("gpu request not decoded: %+v", g)
	}
	if l.Surface.GPU != nil {
		t.Errorf("the surface must carry the request separately from the effective (approved) GPU: %+v", l.Surface.GPU)
	}
	got := strings.Join(Summary(l), "\n")
	if !strings.Contains(got, "GPU") || !strings.Contains(got, "rocm") {
		t.Errorf("summary should name the GPU request:\n%s", got)
	}
}

func TestLoadGPUInvalid(t *testing.T) {
	for name, body := range map[string]string{
		"bad vendor":      `{"hisn":{"gpu":{"vendor":"nvidia"}}}`,
		"no vendor":       `{"hisn":{"gpu":{"render_nodes":["renderD128"]}}}`,
		"bad node":        `{"hisn":{"gpu":{"vendor":"rocm","render_nodes":["../dev"]}}}`,
		"node no D":       `{"hisn":{"gpu":{"vendor":"rocm","render_nodes":["render128"]}}}`,
		"unknown gpu key": `{"hisn":{"gpu":{"vendor":"rocm","enabled":true}}}`,
		"empty gpu":       `{"hisn":{"gpu":{}}}`,
	} {
		dir := t.TempDir()
		write(t, dir, body)
		if _, err := Load(dir); err == nil {
			t.Errorf("%s: want a load error for %s", name, body)
		}
	}
}

func TestParseLimitsGPURoundTrip(t *testing.T) {
	f, err := Parse([]byte(`{"hisn":{"limits":{"memory":"1G"},"gpu":{"vendor":"rocm"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if f.Hisn.Limits == nil || f.Hisn.GPU == nil {
		t.Fatalf("parse missing: %+v", f.Hisn)
	}
	// GPURequested is set and the effective GPU is not: no approval was
	// consulted, so the request is recorded but nothing is effective.
	if f.Hisn.GPU.Vendor != "rocm" {
		t.Fatalf("unexpected vendor: %+v", f.Hisn.GPU)
	}
}
