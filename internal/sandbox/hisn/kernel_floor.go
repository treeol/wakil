package hisn

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// The open-mode kernel floor. Hisn 0.6.2+ enforces open-mode network policy at
// the supervisor (every listen and INET connect/bind goes through it) via
// Landlock TCP rules, which need ABI v4 — kernel 6.7+. Wakil checks the host
// kernel release at Preflight when the session selects network = "open" and
// names the requirement here, instead of letting the supervisor refuse the
// session at Start. HOST mode is never gated: only open needs ABI v4.

// openMinKernel is the lowest kernel release whose Landlock implements ABI v4.
var openMinKernel = [2]int{6, 7}

// hostKernelRelease returns the host kernel release string (the same text
// `uname -r` prints), or "" when it cannot be read. It is a variable so
// tests can stub the release deterministically (see
// TestCheckOpenLandlockABIAbsentFallsBack): the fallback tests must not
// depend on the host's real kernel. Restored via t.Cleanup in the test.
var hostKernelRelease = func() string {
	b, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// parseKernelRelease parses a kernel release string ("7.3.4-300.fc45.x86_64",
// "6.7.0") into its leading major.minor. ok is false when the string does not
// start with "<major>.<minor>".
func parseKernelRelease(release string) (major, minor int, ok bool) {
	s := strings.TrimSpace(release)
	// Major is the digits before the first dot.
	dot := strings.IndexByte(s, '.')
	if dot < 0 {
		return 0, 0, false
	}
	majStr := s[:dot]
	if majStr == "" || !allDigits(majStr) {
		return 0, 0, false
	}
	rest := s[dot+1:]
	// Minor is the digits at the start of rest.
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0, 0, false
	}
	major, _ = strconv.Atoi(majStr)
	minor, _ = strconv.Atoi(rest[:end])
	return major, minor, true
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// checkOpenKernelFloor gates network = "open" on the kernel floor. It returns
// nil for every non-open mode (including "") and for a host kernel >= 6.7. An
// unparseable or unreadable release fails CLOSED for open (Wakil never starts
// an open session it cannot prove satisfies the floor) and names what it
// found; the error always names the 6.7 / Landlock ABI v4 requirement.
func checkOpenKernelFloor(release, mode string) error {
	if mode != "open" {
		return nil
	}
	major, minor, ok := parseKernelRelease(release)
	if !ok {
		if strings.TrimSpace(release) == "" {
			return fmt.Errorf("sandbox backend hisn: host kernel release is unreadable; network = \"open\" needs kernel 6.7+ (Landlock ABI v4) — switch back with /network host or sandbox.hisn.network_mode = \"host\"")
		}
		return fmt.Errorf("sandbox backend hisn: cannot parse host kernel release %q; network = \"open\" needs kernel 6.7+ (Landlock ABI v4) — switch back with /network host or sandbox.hisn.network_mode = \"host\"", release)
	}
	if major > openMinKernel[0] || (major == openMinKernel[0] && minor >= openMinKernel[1]) {
		return nil
	}
	return fmt.Errorf("sandbox backend hisn: host kernel %s is too old for network = \"open\" (needs kernel 6.7+, Landlock ABI v4) — switch back with /network host or sandbox.hisn.network_mode = \"host\"", release)
}

// landlockNetItem is the exact `hisn check` item name for the open-mode
// Landlock probe. hisn v0.6.7 src/check.rs:306-340 (check_landlock_net)
// emits item("landlock net rules (open mode)", false, …) with detail
// "ABI v{r} (>= v4, Linux 6.7)" — the exact ABI hisn enforces for open mode.
const landlockNetItem = "landlock net rules (open mode)"

// openMinLandlockABI is the lowest ABI carrying Landlock TCP network rules
// (hisn v0.6.7 src/landlock.rs:23-27: MIN_NET_ABI = V4, Linux 6.7).
const openMinLandlockABI = 4

// parseLandlockABI extracts the Landlock ABI from `hisn check` output. It
// looks for the "landlock net rules (open mode)" item and reads the leading
// "ABI v<N>" of its detail — the format hisn v0.6.7 uses at src/check.rs:320
// and :328. The second result is false when the item is absent (an older
// hisn than the build that added it, or unrecognisable output), so the
// caller can fall back to the kernel-release probe; the field is never
// guessed.
func parseLandlockABI(checkOut string) (int, bool) {
	for _, line := range strings.Split(checkOut, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "[") {
			continue // not a check item line (e.g. a problem line)
		}
		close := strings.IndexByte(trimmed, ']')
		if close < 0 {
			continue
		}
		rest := strings.TrimSpace(trimmed[close+1:])
		if rest != landlockNetItem && !strings.HasPrefix(rest, landlockNetItem) {
			continue
		}
		// Detail starts after the item name; its leading token is "ABI".
		detail := strings.TrimSpace(strings.TrimPrefix(rest, landlockNetItem))
		// Strip the trailing " (optional)" marker hisn appends to
		// non-required items before parsing (it sits after the detail).
		if i := strings.Index(detail, " (optional)"); i >= 0 {
			detail = detail[:i]
		}
		return parseABIv(detail)
	}
	return 0, false
}

// parseABIv parses a leading "ABI v<N>" token. ok is false when the detail
// does not start with that shape.
func parseABIv(detail string) (int, bool) {
	if !strings.HasPrefix(detail, "ABI v") {
		return 0, false
	}
	rest := detail[len("ABI v"):]
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0, false
	}
	n, err := strconv.Atoi(rest[:end])
	if err != nil {
		return 0, false
	}
	return n, true
}

// checkOpenLandlockABI gates network = "open" on the Landlock ABI hisn
// reports in its `hisn check` output. When the open-mode item is present,
// ABI >= 4 is required and the found ABI is named; when it is absent (an
// older hisn than the build that added the item, or unrecognisable output)
// the kernel-release floor is used as a fallback.
func checkOpenLandlockABI(checkOut string) error {
	abi, ok := parseLandlockABI(checkOut)
	if !ok {
		return checkOpenKernelFloor(hostKernelRelease(), "open")
	}
	if abi >= openMinLandlockABI {
		return nil
	}
	return fmt.Errorf("sandbox backend hisn: hisn reports Landlock ABI v%d for network = \"open\" (needs ABI v4, kernel 6.7+) — switch back with /network host or sandbox.hisn.network_mode = \"host\"", abi)
}
