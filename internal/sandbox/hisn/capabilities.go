// Hisn 0.7.x capability preflight and start-error mapping. The `E_*` codes and
// the `session-limits` / `gpu-rocm` capability names come from the 0.7.1
// binary and source (docs/plans/hisn-0.7.1.md §1): they are static binary
// facts, not host probes, so the preflight catches old-hisn (with the clear
// "needs hisn >= 0.7.1" wording) while the runtime device/bus failures map
// on stderr codes.
package hisn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
)

// ErrCapability marks a start refused before any session because the hisn
// binary does not report a requested feature.
var ErrCapability = errors.New("hisn: capability unavailable")

// CapabilityError names the feature, the missing capability and the hisn
// version found, so the user knows what to upgrade.
type CapabilityError struct {
	Feature    string // the .wakil/sandbox.json key ("limits" | "gpu")
	Capability string // the `capabilities --json` name
	Hisn       string // the hisn version found ("0.6.7")
}

func (e *CapabilityError) Error() string {
	// Floor per feature: limits is a 0.7.0 capability, gpu-rocm a 0.7.1 one,
	// so "needs hisn >= <floor>" names the real first version that has it.
	floor := "0.7.1"
	if e.Capability == CapabilityLimits {
		floor = "0.7.0"
	}
	if !VersionAtLeast(mustParseVersion(e.Hisn), [3]int{0, 7, 0}) {
		return fmt.Sprintf("%s: %s needs hisn >= %s with %s (found hisn %s)", ErrCapability, e.Feature, floor, e.Capability, e.Hisn)
	}
	return fmt.Sprintf("%s: %s needs %s (found hisn %s)", ErrCapability, e.Feature, e.Capability, e.Hisn)
}

func (e *CapabilityError) Is(target error) bool { return target == ErrCapability }

func mustParseVersion(s string) [3]int {
	v, err := ParseVersion(s)
	if err != nil {
		return [3]int{}
	}
	return v
}

// ErrGPU / ErrGPUUndefined mark a start that failed because the GPU could not
// be exposed on this host (E_GPU_UNAVAILABLE, e.g. /dev/kfd absent).
var ErrGPU = errors.New("hisn: GPU unavailable")

// GPUError preserves hisn's failed-step text so the clear error still names it.
type GPUError struct{ Detail string }

func (e *GPUError) Error() string {
	return fmt.Sprintf("%s: %s (the session was not started without the GPU; fix the host or drop hisn.gpu)", ErrGPU, e.Detail)
}

func (e *GPUError) Is(target error) bool { return target == ErrGPU }

// ErrLimits marks a start that failed because hisn could not apply the
// [limits] (E_LIMITS_UNAVAILABLE — most often the user bus is unreachable).
var ErrLimits = errors.New("hisn: limits unavailable")

// LimitsError preserves hisn's detail; a bus failure names the bus, not a
// version.
type LimitsError struct{ Detail string }

func (e *LimitsError) Error() string {
	if strings.Contains(e.Detail, "scope bus") || strings.Contains(e.Detail, "user bus") || strings.Contains(e.Detail, "systemd-run") {
		return fmt.Sprintf("%s: %s (systemd-run could not reach the user bus; run Wakil in a login session where $XDG_RUNTIME_DIR points at the user runtime dir)", ErrLimits, e.Detail)
	}
	return fmt.Sprintf("%s: %s", ErrLimits, e.Detail)
}

func (e *LimitsError) Is(target error) bool { return target == ErrLimits }

// capsCache is the per-process capabilities cache, keyed by binary identity
// (path + mtime + size): a binary replaced mid-process re-probes. Failures
// are never cached as available — a miss simply re-runs.
type capsCacheEntry struct {
	mtime int64
	size  int64
	avail map[string]bool
	ver   string
}

var (
	capsMu    sync.Mutex
	capsCache = map[string]*capsCacheEntry{}
)

func capsCacheEmpty() map[string]*capsCacheEntry { return map[string]*capsCacheEntry{} }

// parseCapabilities parses `hisn capabilities --json` (hisn-capabilities/v1).
// Additive future fields are tolerated; an unknown schema is refused.
func parseCapabilities(doc []byte) (map[string]bool, error) {
	var d struct {
		Schema   string `json:"schema"`
		Version  string `json:"version"`
		Features []struct {
			Name      string `json:"name"`
			Available bool   `json:"available"`
		} `json:"features"`
	}
	if err := json.Unmarshal(doc, &d); err != nil {
		return nil, fmt.Errorf("hisn capabilities: unparseable reply: %w", err)
	}
	if d.Schema != "hisn-capabilities/v1" {
		return nil, fmt.Errorf("hisn capabilities: unsupported schema %q", d.Schema)
	}
	avail := map[string]bool{}
	for _, f := range d.Features {
		avail[f.Name] = f.Available
	}
	return avail, nil
}

// capabilitiesOf returns the feature map for binary, from the cache.
func (b *Backend) capabilitiesOf(ctx context.Context) (map[string]bool, string, error) {
	binary := b.opts.Binary
	fi, _ := os.Stat(binary)
	var mtime, size int64
	if fi != nil {
		mtime = fi.ModTime().UnixNano()
		size = fi.Size()
	}
	capsMu.Lock()
	if e, ok := capsCache[binary]; ok && e.mtime == mtime && e.size == size {
		avail, ver := e.avail, e.ver
		capsMu.Unlock()
		return avail, ver, nil
	}
	capsMu.Unlock()
	out, err := b.output(ctx, false, "capabilities", "--json")
	if err != nil {
		return nil, "", fmt.Errorf("hisn capabilities: %w: %s", err, strings.TrimSpace(out))
	}
	avail, err := parseCapabilities([]byte(strings.TrimSpace(out)))
	if err != nil {
		return nil, "", err
	}
	// Version for the error message: best-effort from --version.
	ver := ""
	if vout, verr := b.output(ctx, false, "--version"); verr == nil {
		if got, gerr := ParseVersion(vout); gerr == nil {
			ver = fmt.Sprintf("%d.%d.%d", got[0], got[1], got[2])
		}
	}
	capsMu.Lock()
	capsCache[binary] = &capsCacheEntry{mtime: mtime, size: size, avail: avail, ver: ver}
	capsMu.Unlock()
	return avail, ver, nil
}

// checkCapabilities verifies that the effective surface's requested features
// are reported available. Lazy: when nothing is requested this is a no-op —
// a 0.8.19 project never invokes `capabilities --json`, so it behaves exactly
// as before. When both limits and GPU are requested, both are checked.
func (b *Backend) checkCapabilities(ctx context.Context, bin string) error {
	s := b.opts.Surface
	var wants []struct{ feature, capability string }
	if s.GPU != nil {
		wants = append(wants, struct{ feature, capability string }{"gpu", CapabilityGPU})
	}
	if !s.Limits.empty() {
		wants = append(wants, struct{ feature, capability string }{"limits", CapabilityLimits})
	}
	if len(wants) == 0 {
		return nil
	}
	avail, ver, err := b.capabilitiesOf(ctx)
	if err != nil {
		return err
	}
	for _, w := range wants {
		if !avail[w.capability] {
			return &CapabilityError{Feature: w.feature, Capability: w.capability, Hisn: ver}
		}
	}
	return nil
}

// surfaceRequests reports whether the mapped feature is in the effective
// surface (GPU: an approved GPU is in the profile; limits: a non-empty limits
// request). A capability failure for a feature nobody asked for is never
// mapped.
func (b *Backend) surfaceRequests(mapped error) bool {
	var ge *GPUError
	var le *LimitsError
	switch {
	case errors.As(mapped, &ge):
		return b.opts.Surface.GPU != nil
	case errors.As(mapped, &le):
		return b.opts.Surface.Limits != nil && !b.opts.Surface.Limits.empty()
	}
	return false
}

// mapSupervisorError maps a supervisor stderr to a typed error when it carries
// an E_GPU_UNAVAILABLE / E_LIMITS_UNAVAILABLE code ON A `hisn:` diagnostic line
// (hisn prints `hisn: session failed to start: E_X: ...`). A token inside a
// path or a repo service's own line must not map: an unanchored substring could
// relabel any start failure (Mashūra C3 blocking 2). Everything else (including
// the exit-125 name collision) is nil.
func mapSupervisorError(msg, _ string) error {
	for _, l := range strings.Split(msg, "\n") {
		trimmed := strings.TrimSpace(l)
		if !strings.HasPrefix(trimmed, "hisn:") {
			continue
		}
		switch {
		case strings.Contains(trimmed, "E_GPU_UNAVAILABLE"):
			return &GPUError{Detail: strings.TrimSpace(strings.TrimPrefix(trimmed, "hisn:"))}
		case strings.Contains(trimmed, "E_LIMITS_UNAVAILABLE"):
			return &LimitsError{Detail: strings.TrimSpace(strings.TrimPrefix(trimmed, "hisn:"))}
		}
	}
	return nil
}

// supervisorDetail extracts the first E_* `hisn:` line from a multi-line
// stderr for the typed errors (hisn prints the code with the failed step on
// one line). Earlier non-`hisn:` lines are never included.
func supervisorDetail(msg string) string {
	for _, l := range strings.Split(msg, "\n") {
		trimmed := strings.TrimSpace(l)
		if strings.Contains(trimmed, "E_GPU_UNAVAILABLE") || strings.Contains(trimmed, "E_LIMITS_UNAVAILABLE") {
			return strings.TrimSpace(strings.TrimPrefix(trimmed, "hisn:"))
		}
	}
	return strings.TrimSpace(msg)
}
