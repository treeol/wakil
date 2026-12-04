package hisn

import (
	"strings"
	"testing"
)

// TestBuildProfileGPUEnvInjected: an effective GPU with Image "rocm" causes
// buildProfile to inject ROCM_PATH, HIP_PATH, CUBECL_ROCM_DEVICE_LIB_PATH,
// and HIP_DEVICE_LIB_PATH into the profile's [policy.env.set].
func TestBuildProfileGPUEnvInjected(t *testing.T) {
	s := Surface{
		GPU: &GPURequest{Vendor: "rocm", Image: GPUImageROCm},
	}
	prof, err := buildProfile(policyParams{}, s, "")
	if err != nil {
		t.Fatal(err)
	}
	pp := profileFor(policyFor(policyParams{EnvSet: s.EnvSet}), s, "")
	_ = pp
	_ = prof
	// The profile TOML must contain the env vars. Parse the TOML output.
	// We check via the rendered TOML string since buildProfile returns bytes.
	body := string(prof)
	for _, key := range []string{"ROCM_PATH", "HIP_PATH", "CUBECL_ROCM_DEVICE_LIB_PATH", "HIP_DEVICE_LIB_PATH"} {
		if !containsKey(body, key) {
			t.Errorf("profile TOML missing env var %s:\n%s", key, body)
		}
	}
}

// TestBuildProfileGPUEnvNotInjectedImageless: a GPU without Image does not
// get ROCM_PATH (the rootfs tree may not exist).
func TestBuildProfileGPUEnvNotInjectedImageless(t *testing.T) {
	s := Surface{
		GPU: &GPURequest{Vendor: "rocm"},
	}
	prof, err := buildProfile(policyParams{}, s, "")
	if err != nil {
		t.Fatal(err)
	}
	if containsKey(string(prof), "ROCM_PATH") {
		t.Errorf("imageless GPU profile must not contain ROCM_PATH:\n%s", prof)
	}
}

// TestBuildProfileGPUEnvNotInjectedUnapproved: GPURequested (not approved)
// must not get ROCM_PATH.
func TestBuildProfileGPUEnvNotInjectedUnapproved(t *testing.T) {
	s := Surface{
		GPURequested: &GPURequest{Vendor: "rocm", Image: GPUImageROCm},
	}
	prof, err := buildProfile(policyParams{}, s, "")
	if err != nil {
		t.Fatal(err)
	}
	if containsKey(string(prof), "ROCM_PATH") {
		t.Errorf("unapproved GPU profile must not contain ROCM_PATH:\n%s", prof)
	}
}

// TestBuildProfileGPUEnvNotInjectedNonGPU: a surface with no GPU at all
// must not get ROCM_PATH.
func TestBuildProfileGPUEnvNotInjectedNonGPU(t *testing.T) {
	s := Surface{}
	prof, err := buildProfile(policyParams{}, s, "")
	if err != nil {
		t.Fatal(err)
	}
	if containsKey(string(prof), "ROCM_PATH") {
		t.Errorf("non-GPU profile must not contain ROCM_PATH:\n%s", prof)
	}
}

// TestBuildProfileGPUEnvDoesNotMutateSurface: after buildProfile, the
// surface's EnvSet must be unchanged (clone, not alias).
func TestBuildProfileGPUEnvDoesNotMutateSurface(t *testing.T) {
	s := Surface{
		GPU:    &GPURequest{Vendor: "rocm", Image: GPUImageROCm},
		EnvSet: map[string]string{"MY_VAR": "x"},
	}
	orig := map[string]string{"MY_VAR": "x"}
	_, err := buildProfile(policyParams{}, s, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(s.EnvSet) != len(orig) {
		t.Errorf("surface EnvSet mutated: got %v, want %v", s.EnvSet, orig)
	}
	for k, v := range orig {
		if s.EnvSet[k] != v {
			t.Errorf("surface EnvSet mutated: %s = %q, want %q", k, s.EnvSet[k], v)
		}
	}
}

// TestBuildProfileGPUEnvOverridesUser: Wakil's ROCM_PATH overrides a
// user-supplied value (the rootfs path is fixed by the binary, not the user).
func TestBuildProfileGPUEnvOverridesUser(t *testing.T) {
	s := Surface{
		GPU:    &GPURequest{Vendor: "rocm", Image: GPUImageROCm},
		EnvSet: map[string]string{"ROCM_PATH": "/wrong"},
	}
	prof, err := buildProfile(policyParams{}, s, "")
	if err != nil {
		t.Fatal(err)
	}
	body := string(prof)
	if !containsKey(body, "ROCM_PATH") {
		t.Errorf("profile must contain ROCM_PATH:\n%s", body)
	}
	// The value must be the correct path, not /wrong.
	// TOML: ROCM_PATH = "/opt/rocm/core-10.2" (or quoted variant)
	if !containsVal(body, rocmCorePath) {
		t.Errorf("ROCM_PATH must be %q, not /wrong:\n%s", rocmCorePath, body)
	}
}

// TestBuildProfileGPUEnvPreservesNonROCmUserEnv: non-ROCm user env vars
// are preserved alongside the injected ROCm vars.
func TestBuildProfileGPUEnvPreservesNonROCmUserEnv(t *testing.T) {
	s := Surface{
		GPU:    &GPURequest{Vendor: "rocm", Image: GPUImageROCm},
		EnvSet: map[string]string{"MY_VAR": "x"},
	}
	prof, err := buildProfile(policyParams{}, s, "")
	if err != nil {
		t.Fatal(err)
	}
	body := string(prof)
	if !containsKey(body, "MY_VAR") {
		t.Errorf("non-ROCm user env MY_VAR must be preserved:\n%s", body)
	}
}

// containsKey checks whether the TOML body contains a key assignment line
// for the given env var name (TOML: KEY = "value", possibly indented).
func containsKey(body, key string) bool {
	return strings.Contains(body, key+" = \"")
}

// containsVal checks whether the TOML body contains a value.
func containsVal(body, val string) bool {
	return strings.Contains(body, val)
}
