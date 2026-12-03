// Block 1 (hisn 0.7.1): [limits] / [gpu] TOML generation. Failing first:
// Surface.Limits / Surface.GPU do not exist yet.

package hisn

import (
	"strings"
	"testing"
)

func TestBuildProfileLimitsAndGPULines(t *testing.T) {
	s := Surface{
		Limits: &Limits{Memory: "512M", Swap: "128M", CPUs: 2.5, PIDs: 64},
		GPU:    &GPURequest{Vendor: "rocm", RenderNodes: []string{"renderD128"}},
	}
	out, err := buildProfile(policyParams{Cwd: "/work", Home: "/h", Hostname: "wakil-x", ShmSize: 64, TmpSize: 1024}, s, "")
	if err != nil {
		t.Fatal(err)
	}
	body := string(out)
	for _, want := range []string{"[limits]", `memory = "512M"`, `swap = "128M"`, "cpus = 2.5", "pids = 64", "[gpu]", "enabled = true", `vendor = "rocm"`, `render_nodes = ["renderD128"]`} {
		if !strings.Contains(body, want) {
			t.Errorf("profile missing %q:\n%s", want, body)
		}
	}
	// Order: [limits] and [gpu] come after [ssh] so the existing tables keep
	// their order (BurntSushi encodes struct order).
	li, gi := strings.Index(body, "[limits]"), strings.Index(body, "[gpu]")
	if li < 0 || gi < 0 || li > gi {
		t.Errorf("[limits] must precede [gpu]:\n%s", body)
	}
}

func TestBuildProfileNoGPUWhenUnapproved(t *testing.T) {
	// GPURequested is only a record for the hint: the effective, approved
	// GPU is what reaches the profile. An unapproved request must not leak.
	s := Surface{GPURequested: &GPURequest{Vendor: "rocm"}}
	out, err := buildProfile(policyParams{Cwd: "/work", Home: "/h", Hostname: "wakil-x", ShmSize: 64, TmpSize: 1024}, s, "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "[gpu]") || strings.Contains(string(out), "kfd") {
		t.Errorf("unapproved GPU must not reach the profile:\n%s", out)
	}
}

func TestSurfaceEmptyWithLimits(t *testing.T) {
	if (Surface{Limits: &Limits{Memory: "512M"}}).Empty() {
		t.Error("limits make the surface non-empty (file trust applies)")
	}
	if (Surface{GPURequested: &GPURequest{Vendor: "rocm"}}).Empty() {
		t.Error("an unapproved GPU request still asks for something")
	}
}

func TestBuildProfileLimitsOmitsUnset(t *testing.T) {
	// Unset numeric fields must be OMITTED, not rendered as 0 (hisn rejects a
	// `cpus` of 0 with E_PROFILE_PARSE).
	s := Surface{Limits: &Limits{PIDs: 32}}
	out, err := buildProfile(policyParams{Cwd: "/work", Home: "/h", Hostname: "wakil-x", ShmSize: 64, TmpSize: 1024}, s, "")
	if err != nil {
		t.Fatal(err)
	}
	body := string(out)
	for _, want := range []string{"[limits]", "pids = 32"} {
		if !strings.Contains(body, want) {
			t.Errorf("profile missing %q:\n%s", want, body)
		}
	}
	for _, bad := range []string{"cpus = 0", "memory = \"\"", "swap = \"\""} {
		if strings.Contains(body, bad) {
			t.Errorf("profile must not contain %q:\n%s", bad, body)
		}
	}
}

func TestNormalizeRefusesLimitsWithNamedProfile(t *testing.T) {
	_, err := (Surface{Profile: "p", Limits: &Limits{Memory: "512M"}}).Normalize("/work")
	if err == nil {
		t.Error("limits with a named profile must be refused")
	}
}

func TestNormalizeValidatesGPU(t *testing.T) {
	if _, err := (Surface{GPU: &GPURequest{Vendor: "nvidia"}}).Normalize("/work"); err == nil {
		t.Error("a non-rocm vendor must be refused at normalize")
	}
	if _, err := (Surface{Limits: &Limits{Memory: "banana"}}).Normalize("/work"); err == nil {
		t.Error("an invalid limits memory must be refused at normalize")
	}
}
