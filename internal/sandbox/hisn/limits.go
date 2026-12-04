package hisn

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

// hisn 0.7.1 profile additions: [limits] (session cgroup limits, capability
// "session-limits") and [gpu] (ROCm passthrough, capability "gpu-rocm").
// The grammars below mirror hisn 0.7.1's limits.rs / gpu.rs exactly (quoted
// in docs/plans/hisn-0.7.1.md §1); they validate WHAT THE USER WROTE, never
// invent keys hisn does not have.

// Limits is the per-project [limits] request (hisn 0.7.0, limits.rs
// LimitsConfig). All keys optional; the empty request is refused by
// validation (ValidateLimits) and by hisn.
type Limits struct {
	Memory string  `json:"memory,omitempty"`
	Swap   string  `json:"swap,omitempty"`
	CPUs   float64 `json:"cpus,omitempty"`
	PIDs   uint64  `json:"pids,omitempty"`
}

// GPURequest is the per-project [gpu] request (hisn 0.7.1, gpu.rs
// GpuConfig). Only vendor "rocm" exists in 0.7.1; RenderNodes empty means
// "all renderD* present on the host" (hisn None/empty semantics).
// Image names the ROCm sandbox-image variant by NAME ONLY (v0.8.21 F4):
// "" (no image, host-toolchain rootfs) or "rocm" (the digested ROCm rootfs
// compiled into this binary). A repo file can never name an image
// reference or digest.
type GPURequest struct {
	Vendor      string   `json:"vendor"`
	Image       string   `json:"image,omitempty"`
	RenderNodes []string `json:"render_nodes,omitempty"`
}

// GPUImageROCm is the only known ROCm sandbox-image name (v0.8.21 F4).
const GPUImageROCm = "rocm"

// rocmCorePath is the path to the ROCm runtime tree inside the sandbox
// rootfs. It is hard-coded in Dockerfile.rocm and used here to inject
// env vars into GPU sessions (v0.8.23). The Dockerfile must use the same
// literal; a test ties them.
const rocmCorePath = "/opt/rocm/core-10.2"

// rocmBitcodePath is the path to the device bitcode directory inside the
// rootfs. cubecl-hip-sys finds ocml.bc via CUBECL_ROCM_DEVICE_LIB_PATH or
// HIP_DEVICE_LIB_PATH (verified from cubecl-hip-sys build.rs, version pinned
// by burn 0.22.1).
const rocmBitcodePath = rocmCorePath + "/lib/llvm/amdgcn/bitcode"

// ValidGPUImage reports whether img names the ROCm image variant. The
// empty string (host toolchain) is valid but not an image.
func ValidGPUImage(img string) bool { return img == GPUImageROCm }

// Capabilities for the two 0.7.x features (their `capabilities --json` names).
const (
	CapabilityLimits = "session-limits"
	CapabilityGPU    = "gpu-rocm"
)

// empty reports whether a limits request sets no key at all.
func (l *Limits) empty() bool {
	return l == nil || (l.Memory == "" && l.Swap == "" && l.CPUs == 0 && l.PIDs == 0)
}

var sizeRe = regexp.MustCompile(`^[0-9]+[KMGkmg]$`)

// parseSize validates hisn's size grammar (`<digits>K|M|G`, case-insensitive,
// 1024-based, suffix required) and returns bytes, or reports whether the
// value is inside [minBytes, 1TB]. Mirrors limits.rs parse_size: no spaces,
// no decimals, no bare bytes, checked multiply.
func parseSize(s string, minBytes uint64) (uint64, bool) {
	if !sizeRe.MatchString(s) {
		return 0, false
	}
	digits := s[:len(s)-1]
	n, err := strconv.ParseUint(digits, 10, 64)
	if err != nil {
		return 0, false
	}
	var mult uint64
	switch s[len(s)-1] {
	case 'K', 'k':
		mult = 1024
	case 'M', 'm':
		mult = 1024 * 1024
	case 'G', 'g':
		mult = 1024 * 1024 * 1024
	}
	if n > (1<<40)/mult {
		return 0, false
	}
	v := n * mult
	if v < minBytes || v > (1<<40) {
		return 0, false
	}
	return v, true
}

// ValidateLimits checks a limits request against hisn 0.7.1's ranges.
func ValidateLimits(l *Limits) error {
	if l == nil {
		return nil
	}
	if l.empty() {
		return errors.New(`hisn.limits: must set at least one of memory, swap, cpus, pids`)
	}
	if l.Memory != "" {
		if _, ok := parseSize(l.Memory, 64*1024*1024); !ok {
			return fmt.Errorf(`hisn.limits.memory %q: is not a valid memory size (expected <digits>K|M|G, 64M..1024G)`, l.Memory)
		}
	}
	if l.Swap != "" && l.Swap != "0" {
		if _, ok := parseSize(l.Swap, 1024); !ok {
			return fmt.Errorf(`hisn.limits.swap %q: is not a valid swap size (expected "0" or <digits>K|M|G, 1K..1024G)`, l.Swap)
		}
	}
	if l.CPUs != 0 && (math.IsNaN(l.CPUs) || math.IsInf(l.CPUs, 0) || l.CPUs < 0.01 || l.CPUs > 1024) {
		return fmt.Errorf(`hisn.limits.cpus %v: is not a valid cpu count (expected a finite number 0.01..1024)`, l.CPUs)
	}
	if l.PIDs != 0 && l.PIDs < 16 {
		return fmt.Errorf(`hisn.limits.pids %d: is not a valid pid limit (expected an integer >= 16)`, l.PIDs)
	}
	return nil
}

var renderNodeRe = regexp.MustCompile(`^renderD[0-9]+$`)

// ValidateGPU checks a GPU request against hisn 0.7.1 (gpu.rs
// validate_gpu_config): vendor must be "rocm", every render node must be
// exactly renderD<digits> (never a path component), and image must name
// the ROCm variant by NAME only (never a reference or digest).
func ValidateGPU(g *GPURequest) error {
	if g == nil {
		return nil
	}
	if g.Vendor == "" {
		return errors.New(`hisn.gpu.vendor: must be "rocm" (the only vendor in hisn 0.7.1)`)
	}
	if g.Vendor != "rocm" {
		return fmt.Errorf(`hisn.gpu.vendor %q: is not supported (only "rocm" is accepted in 0.7.1)`, g.Vendor)
	}
	if g.Image != "" && !ValidGPUImage(g.Image) {
		return fmt.Errorf(`hisn.gpu.image %q: must name the ROCm image variant by name only ("rocm"), never an image reference or digest`, g.Image)
	}
	// ROCm is amd64-only (AMD's repo ships `Architectures: amd64`);
	// arm64 never runs the rocm image — refuse at validation (fail-closed).
	if g.Image == GPUImageROCm && runtime.GOARCH != "amd64" {
		return fmt.Errorf(`hisn.gpu.image %q: the ROCm image is amd64-only (this binary is %s/%s)`, g.Image, runtime.GOOS, runtime.GOARCH)
	}
	for _, n := range g.RenderNodes {
		if !renderNodeRe.MatchString(n) {
			return fmt.Errorf(`hisn.gpu.render_nodes %q: must be a render node name (renderD<digits>)`, n)
		}
	}
	return nil
}

// ---- TOML ----

// limitsTOML is the [limits] table as emitted. Pointer fields: a zero numeric
// field must be OMITTED, not rendered as 0 (hisn rejects a `cpus` of 0). Do
// not make these values again.
type limitsTOML struct {
	Memory string   `toml:"memory,omitempty"`
	Swap   string   `toml:"swap,omitempty"`
	CPUs   *float64 `toml:"cpus,omitempty"`
	PIDs   *uint64  `toml:"pids,omitempty"`
}

type gpuTOML struct {
	Enabled     bool     `toml:"enabled"`
	Vendor      string   `toml:"vendor"`
	RenderNodes []string `toml:"render_nodes,omitempty"`
}

// limitsFor returns the [limits] table, or nil when no key is set (never
// emitted empty — hisn rejects an empty [limits] table).
func limitsFor(l *Limits) *limitsTOML {
	if l.empty() {
		return nil
	}
	out := &limitsTOML{}
	if l.Memory != "" {
		out.Memory = l.Memory
	}
	if l.Swap != "" {
		out.Swap = l.Swap
	}
	if l.CPUs != 0 {
		cpus := l.CPUs
		out.CPUs = &cpus
	}
	if l.PIDs != 0 {
		pids := l.PIDs
		out.PIDs = &pids
	}
	return out
}

// gpuFor returns the [gpu] table for the EFFECTIVE (approved) request, or
// nil when none. Enabled is always true for the effective request.
func gpuFor(g *GPURequest) *gpuTOML {
	if g == nil {
		return nil
	}
	return &gpuTOML{Enabled: true, Vendor: g.Vendor, RenderNodes: append([]string(nil), g.RenderNodes...)}
}

// canonicalGPU is the canonical form of a GPU config for the approval hash:
// vendor, then the image (omitted when empty), then deduped sorted render
// nodes (omitted when empty). Empty ≡ omitted for both image and nodes, so
// an image-less config's form is byte-identical to the pre-v0.8.21 form
// (vendor|nodes…). This is the single canonical form:
// internal/sandbox/project's CanonicalGPU delegates to it, so the store
// hash and the backend compare always agree.
func CanonicalGPU(g *GPURequest) string { return canonicalGPU(g) }

func canonicalGPU(g *GPURequest) string {
	if g == nil {
		return ""
	}
	nodes := append([]string(nil), g.RenderNodes...)
	seen := map[string]bool{}
	for _, n := range nodes {
		seen[n] = true
	}
	// dedupe + sort
	uniq := make([]string, 0, len(nodes))
	for n := range seen {
		uniq = append(uniq, n)
	}
	// small n: simple sort
	sort.Strings(uniq)
	// The image, when set, binds the approval to that image name: changing
	// the image (or adding/removing it) changes the form and therefore the
	// approval hash — a fresh approval is mandatory for a different image.
	out := g.Vendor
	if g.Image != "" {
		out += "|" + g.Image
	}
	if len(uniq) > 0 {
		out += "|" + strings.Join(uniq, ",")
	}
	return out
}
