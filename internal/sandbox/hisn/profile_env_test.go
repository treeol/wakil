package hisn

import (
	"os"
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
	if strings.Contains(body, "/wrong") {
		t.Errorf("ROCM_PATH must be overridden to %q, not /wrong:\n%s", rocmCorePath, body)
	}
	if !strings.Contains(body, rocmCorePath) {
		t.Errorf("ROCM_PATH must be %q:\n%s", rocmCorePath, body)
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

// TestRocmCorePathTiesToDockerfile: the Go constant rocmCorePath must match
// the literal in Dockerfile.rocm (the FROM/COPY paths). A drift between
// the Go constant and the Dockerfile would silently break env injection.
func TestRocmCorePathTiesToDockerfile(t *testing.T) {
	dockerfile, err := os.ReadFile("../../../Dockerfile.rocm")
	if err != nil {
		t.Skip("Dockerfile.rocm not readable (not in a checkout?): ", err)
	}
	body := string(dockerfile)
	// The Dockerfile must contain the rocmCorePath literal as a path.
	if !strings.Contains(body, rocmCorePath) {
		t.Errorf("Dockerfile.rocm does not contain rocmCorePath %q", rocmCorePath)
	}
	// The bitcode path must also appear (COPY destination).
	if !strings.Contains(body, rocmBitcodePath) {
		t.Errorf("Dockerfile.rocm does not contain rocmBitcodePath %q", rocmBitcodePath)
	}
}
