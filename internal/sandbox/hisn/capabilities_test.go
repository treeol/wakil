// Block 2: capability cache + stderr-code 125 mapping. Failing first.

package hisn

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func resetCapsCache(t *testing.T) {
	t.Helper()
	capsCache = capsCacheEmpty()
}

func TestCheckCapabilitiesRefusesOldHisnForLimits(t *testing.T) {
	resetCapsCache(t)
	fe := newFakeEnv(t)
	setVersion(t, fe, "0.6.7")
	// The fake's capabilities never list session-limits/gpu-rocm. The check
	// runs at Open (Preflight, before plan()), so Open itself refuses.
	_, err := openWith(t, fe, func(o *Options) {
		o.MinVersion = "0.6.7"
		o.Surface.Limits = &Limits{Memory: "512M"}
	})
	if err == nil {
		t.Fatal("limits on hisn 0.6.7 (no session-limits) must be refused at Open")
	}
	assertCapabilityError(t, err, "limits", CapabilityLimits, "0.6.7")
}

func assertCapabilityError(t *testing.T, err error, feature, capability, hisnVer string) {
	t.Helper()
	var ce *CapabilityError
	if !errors.As(err, &ce) {
		t.Fatalf("want CapabilityError, got %T %v", err, err)
	}
	if ce.Capability != capability || ce.Feature != feature || ce.Hisn != hisnVer {
		t.Errorf("capability error must name feature, capability and hisn version: %+v", ce)
	}
	// The floor version is per-feature: limits is 0.7.0, gpu-rocm 0.7.1.
	wantFloor := "0.7.0"
	if feature == "gpu" {
		wantFloor = "0.7.1"
	}
	if !strings.Contains(err.Error(), "needs hisn >= "+wantFloor) {
		t.Errorf("error must point at %s: %v", wantFloor, err)
	}
}

func TestCheckCapabilitiesSkippedWithoutLimitsOrGPU(t *testing.T) {
	resetCapsCache(t)
	fe := newFakeEnv(t)
	setVersion(t, fe, "0.7.2")
	b, err := openWith(t, fe, nil)
	if err != nil {
		t.Fatal(err)
	}
	// A plain surface must never invoke `capabilities --json` at all: a 0.8.19
	// project behaves exactly as before (lazy gate).
	before := calls(t, fe)
	if err := b.checkCapabilities(ctxT(t), fe.bin); err != nil {
		t.Fatal(err)
	}
	if calls(t, fe) != before {
		t.Error("capabilities must not be probed without limits/gpu")
	}
}

func TestCheckCapabilitiesBothFeatures(t *testing.T) {
	// When both limits and GPU are requested, both are checked (the first
	// missing one is named).
	resetCapsCache(t)
	fe := newFakeEnv(t)
	setVersion(t, fe, "0.6.7")
	_, err := openWith(t, fe, func(o *Options) {
		o.MinVersion = "0.6.7"
		o.Surface.Limits = &Limits{Memory: "512M"}
		o.Surface.GPU = &GPURequest{Vendor: "rocm"}
	})
	if err == nil {
		t.Fatal("limits+gpu on 0.6.7 must be refused at Open")
	}
	assertCapabilityError(t, err, "gpu", CapabilityGPU, "0.6.7")
}

func TestParseCapabilitiesTolerant(t *testing.T) {
	doc := `{"schema":"hisn-capabilities/v1","version":"0.7.1","protocol_revision":4,"declared_protocol_version":3,
		"features":[{"name":"session-limits","available":true,"extra":"x"},{"name":"gpu-rocm","available":false,"reason":"no kfd"},
		            {"name":"detached-exec","available":true}], "future_field": 1}`
	avail, err := parseCapabilities([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if !avail[CapabilityLimits] || avail[CapabilityGPU] {
		t.Errorf("tolerant parse wrong: %v", avail)
	}
	if _, err := parseCapabilities([]byte(`{"schema":"other/v9","features":[]}`)); err == nil {
		t.Error("an unknown schema must be refused")
	}
}

func TestMapSupervisorErrorByCode(t *testing.T) {
	gpu := mapSupervisorError("hisn: session failed to start: E_GPU_UNAVAILABLE: kfd-exists /dev/kfd: No such file or directory (os error 2)", "")
	var ge *GPUError
	if !errors.As(gpu, &ge) {
		t.Fatalf("E_GPU_UNAVAILABLE must map to GPUError, got %T %v", gpu, gpu)
	}
	lim := mapSupervisorError("hisn: E_LIMITS_UNAVAILABLE: systemd-run exited before the session was ready: Failed to connect to user scope bus", "")
	var le *LimitsError
	if !errors.As(lim, &le) {
		t.Fatalf("E_LIMITS_UNAVAILABLE must map to LimitsError, got %T %v", lim, lim)
	}
	if strings.Contains(lim.Error(), "needs hisn >=") {
		t.Errorf("a bus failure must name the bus, not a version: %v", lim)
	}
	// Negative: a name collision is also exit 125 but must NOT become a GPU error.
	name := mapSupervisorError(`hisn: session failed to start: name "x" is already in use`, "")
	if name != nil {
		t.Errorf("an unrelated 125 must not be mapped, got %v", name)
	}
	// Negative: the token OUTSIDE a hisn: diagnostic line must not map (a repo
	// service printing E_GPU_UNAVAILABLE, or the code inside a path, must not
	// relabel an unrelated start failure).
	leak := mapSupervisorError("/work/E_GPU_UNAVAILABLE-report.txt: service line\nwakil: starting hisn\nservice: E_GPU_UNAVAILABLE\n", "")
	if leak != nil {
		t.Errorf("an unanchored token must not map, got %v", leak)
	}
	// Negative: the token on a wakila-prefixed note is not a hisn diagnostic.
	notes := mapSupervisorError("wakil: E_GPU_UNAVAILABLE noted\n", "")
	if notes != nil {
		t.Errorf("a wakil: note must not map, got %v", notes)
	}
}

func TestCapabilityErrorNaming(t *testing.T) {
	e := &CapabilityError{Feature: "limits", Capability: CapabilityLimits, Hisn: "0.6.7"}
	if e.Error() == "" {
		t.Error("empty capability error")
	}
	var _ = os.Getenv
	var _ = filepath.Join
}
