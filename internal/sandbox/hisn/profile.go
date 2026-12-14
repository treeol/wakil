package hisn

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/BurntSushi/toml"

	"github.com/treeol/wakil/internal/sandbox"
)

// homePersistFor returns the [home] persist path for a session: the root when
// the mode is persist, or "" (no table) for tmpfs.
func homePersistFor(mode, root string) (string, error) {
	switch mode {
	case "", HomePersist:
		if root == "" {
			return "", nil
		}
		return root, nil
	case HomeTmpfs:
		return "", nil
	default:
		return "", fmt.Errorf("sandbox.hisn.home %q: want \"persist\" or \"tmpfs\"", mode)
	}
}

// KnownHostsMount is the in-session destination of the host ~/.ssh/known_hosts
// (read-only, "src:dst" form). It lives under /wakil/<purpose>/ — hisn 0.3.3
// refuses destinations under /run, and copying the file into the persistent
// home would make it writable from inside the sandbox. Future read-only host
// files Wakil exposes follow the same /wakil/<purpose>/<name> convention.
const KnownHostsMount = "/wakil/ssh/known_hosts"

// Home modes for sandbox.hisn.home and the project override.
const (
	HomePersist = "persist" // host dir as the session $HOME (default)
	HomeTmpfs   = "tmpfs"   // no persistent home: a fresh tmpfs $HOME
)

// SandboxHome is the in-sandbox mount point of the persistent home directory.
// hisn always mounts the [home] persist path (or the tmpfs home) at this path
// inside the sandbox, regardless of profile or policy mode. See hisn's own
// mounts.rs (SANDBOX_HOME = "/run/hisn/home").
const SandboxHome = "/run/hisn/home"

// ---- Surface: what a project asks for beyond the base policy ----

// Service is one in-sandbox [[services]] entry. The JSON form is the schema of
// .wakil/sandbox.json (hisn.services[]).
type Service struct {
	Name         string   `json:"name"`
	Exec         []string `json:"exec"`
	Socket       string   `json:"socket,omitempty"`
	ReadySocket  string   `json:"ready_socket,omitempty"`
	ReadyTimeout uint64   `json:"ready_timeout,omitempty"`
	StopSignal   string   `json:"stop_signal,omitempty"`
	StopGrace    uint64   `json:"stop_grace,omitempty"`
}

// Forward is one [[forward]] entry: an existing host socket exposed inside.
type Forward struct {
	Name   string `json:"name"`
	Socket string `json:"socket"`
	Expose string `json:"expose"`
	// Risk is hisn's explicit label for a socket it does not recognise.
	Risk string `json:"risk,omitempty"`
}

// HostService is one [[host_services]] entry: a host process whose socket is
// forwarded inside. It runs on the HOST as the user (label host-exec at least).
type HostService struct {
	Name         string   `json:"name"`
	Exec         []string `json:"exec"`
	Socket       string   `json:"socket"`
	Expose       string   `json:"expose"`
	ReadySocket  string   `json:"ready_socket,omitempty"`
	ReadyTimeout uint64   `json:"ready_timeout,omitempty"`
	StopSignal   string   `json:"stop_signal,omitempty"`
	StopGrace    uint64   `json:"stop_grace,omitempty"`
	Risk         string   `json:"risk,omitempty"`
}

// Surface is the per-project sandbox request. With Profile set it names a
// hisn profile (built-in or $HISN_PROFILES) used INSTEAD of generation; Wakil
// then only adds grants (MountsRO/MountsRW).
type Surface struct {
	Services     []Service
	Forward      []Forward
	HostServices []HostService
	EnvSet       map[string]string
	MountsRO     []string
	MountsRW     []string
	// Mask lists paths hidden inside the sandbox (generated profiles only).
	Mask []string
	// RiskAck is the user's acknowledgement string, copied verbatim into every
	// [[forward]]/[[host_services]] entry. Wakil never invents it.
	RiskAck string
	// Profile, when non-empty, is the name of a hisn profile to use as is.
	Profile string
	// Home is the project's home override ("persist" | "tmpfs"); "" means the
	// global sandbox.hisn.home decides (Options.Home).
	Home string
	// Rootfs names a hisn rootfs (store name) or an absolute path. Empty =
	// the host toolchain. Name form is the project-level value; path form is
	// global only (the project loader rejects it).
	Rootfs string
	// SSHAgent exposes the host ssh-agent to the session (hisn [ssh]). Global
	// only (sandbox.hisn.ssh_agent): a cloned repo must not switch it on.
	SSHAgent bool
	// SSHKeys are the public-key fingerprints the agent may use (hisn [ssh]
	// keys). Computed by Wakil from .pub files; never a private key.
	SSHKeys []string
	// Network is the session network mode: "open" narrows outbound to public
	// TCP only (hisn 0.6.0). A project may set "open" (it narrows); it may
	// never set "host" or widen a user setting that is narrower. "" = use
	// the global sandbox.hisn.network_mode.
	Network string
	// Limits is the project's [limits] request (hisn 0.7.0). Limits only
	// restrict; they need no approval beyond the file approval that every
	// non-empty project file goes through.
	Limits *Limits
	// GPU is the EFFECTIVE GPU request: the user's approved [gpu] request,
	// or nil when unapproved. Only this field ever reaches TOML.
	GPU *GPURequest
	// GPURequested records that the project file asks for GPU access, whether
	// or not it is approved. It drives the one-time approve hint; it never
	// reaches TOML.
	GPURequested *GPURequest
}

// Empty reports whether the surface asks for nothing.
func (s Surface) Empty() bool {
	return len(s.Services) == 0 && len(s.Forward) == 0 && len(s.HostServices) == 0 &&
		len(s.EnvSet) == 0 && len(s.MountsRO) == 0 && len(s.MountsRW) == 0 &&
		len(s.Mask) == 0 && s.Profile == "" && s.Home == "" && s.Rootfs == "" &&
		s.Network == "" && s.Limits == nil && s.GPURequested == nil
}

var (
	profileNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	envSetNameRe  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	entryNameRe   = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
)

// maxDurationSecs is hisn's upper bound for `grace` (stop) and readiness
// `timeout`: hisn 0.4.2 rejects values above it at profile load time, so
// Wakil validates them up front with a clear error naming the key.
const maxDurationSecs = 86400

// noNUL rejects a string containing a NUL byte, which hisn 0.4.2 rejects at
// load time in exec/argv/ready-command strings.
func noNUL(kind, field, name, s string) error {
	if strings.IndexByte(s, 0) >= 0 {
		return fmt.Errorf("%s: %s[%s]: %s contains a NUL byte (hisn rejects it)", kind, kind, name, field)
	}
	return nil
}

// checkExecNUL reports whether any element of argv contains a NUL byte.
func checkExecNUL(kind, name string, argv []string) error {
	for _, a := range argv {
		if err := noNUL(kind, "exec", name, a); err != nil {
			return err
		}
	}
	return nil
}

// checkTimeout reports whether v exceeds hisn's maximum duration.
func checkTimeout(kind, name, field string, v uint64) error {
	if v > maxDurationSecs {
		return fmt.Errorf("%s[%s]: %s %d exceeds the maximum of %d seconds", kind, name, field, v, maxDurationSecs)
	}
	return nil
}

// Normalize validates the surface and resolves relative service paths against
// cwd (hisn does not: it stats ready sockets with the path as written). It
// returns a copy; s is left untouched.
func (s Surface) Normalize(cwd string) (Surface, error) {
	out := s
	abs := func(p string) string {
		if filepath.IsAbs(p) {
			return filepath.Clean(p)
		}
		return filepath.Join(cwd, p)
	}
	if out.Profile != "" {
		if !profileNameRe.MatchString(out.Profile) {
			return out, fmt.Errorf("hisn.profile %q: want a profile NAME ([A-Za-z0-9._-]), not a path", out.Profile)
		}
		if len(out.Services)+len(out.Forward)+len(out.HostServices)+len(out.EnvSet) > 0 || len(out.Mask) > 0 {
			return out, fmt.Errorf("hisn.profile %q is used as is: Wakil only adds grants (hisn.mounts_ro/hisn.mounts_rw); remove hisn.services, hisn.forward, hisn.host_services and hisn.env_set", out.Profile)
		}
		// A named profile is never generated, so Wakil's [rootfs]/[home]/[ssh]
		// fragments cannot be added to it. Refuse, never drop silently.
		if out.Rootfs != "" {
			return out, fmt.Errorf("hisn.rootfs cannot be combined with hisn.profile %q: a named profile is used as is and cannot carry the rootfs; remove one of them", out.Profile)
		}
		if out.Home != "" && out.Home != HomePersist {
			return out, fmt.Errorf("sandbox.hisn.home %q cannot be combined with hisn.profile %q: a named profile is used as is; remove one of them", out.Home, out.Profile)
		}
		// A named profile is used as is: it cannot carry Wakil's [limits] or
		// [gpu]. Refuse, never drop silently.
		if !out.Limits.empty() {
			return out, fmt.Errorf("hisn.limits cannot be combined with hisn.profile %q: a named profile is used as is; remove one of them", out.Profile)
		}
		if out.GPURequested != nil {
			return out, fmt.Errorf("hisn.gpu cannot be combined with hisn.profile %q: a named profile is used as is; remove one of them", out.Profile)
		}
	}
	if err := ValidateLimits(out.Limits); err != nil {
		return out, err
	}
	if err := ValidateGPU(out.GPURequested); err != nil {
		return out, err
	}
	if err := ValidateGPU(out.GPU); err != nil {
		return out, err
	}
	seen := map[string]bool{}
	dup := func(kind, name string) error {
		if !entryNameRe.MatchString(name) {
			return fmt.Errorf("hisn.%s: invalid name %q (want [A-Za-z0-9._-]{1,64})", kind, name)
		}
		if seen[kind+"/"+name] {
			return fmt.Errorf("hisn.%s: duplicate name %q", kind, name)
		}
		seen[kind+"/"+name] = true
		return nil
	}
	out.Services = append([]Service(nil), s.Services...)
	for i := range out.Services {
		v := &out.Services[i]
		if err := dup("services", v.Name); err != nil {
			return out, err
		}
		if len(v.Exec) == 0 || v.Exec[0] == "" {
			return out, fmt.Errorf("hisn.services[%s]: exec must not be empty", v.Name)
		}
		if err := checkExecNUL("hisn.services", v.Name, v.Exec); err != nil {
			return out, err
		}
		if err := checkTimeout("hisn.services", v.Name, "ready_timeout", v.ReadyTimeout); err != nil {
			return out, err
		}
		if err := checkTimeout("hisn.services", v.Name, "stop_grace", v.StopGrace); err != nil {
			return out, err
		}
		if err := noNUL("hisn.services", "socket", v.Name, v.Socket); err != nil {
			return out, err
		}
		if err := noNUL("hisn.services", "ready_socket", v.Name, v.ReadySocket); err != nil {
			return out, err
		}
		if v.Socket != "" {
			v.Socket = abs(v.Socket)
		}
		if v.ReadySocket != "" {
			v.ReadySocket = abs(v.ReadySocket)
		}
	}
	out.Forward = append([]Forward(nil), s.Forward...)
	for i := range out.Forward {
		v := &out.Forward[i]
		if err := dup("forward", v.Name); err != nil {
			return out, err
		}
		if !filepath.IsAbs(v.Socket) || !filepath.IsAbs(v.Expose) {
			return out, fmt.Errorf("hisn.forward[%s]: socket and expose must be absolute paths", v.Name)
		}
	}
	out.HostServices = append([]HostService(nil), s.HostServices...)
	for i := range out.HostServices {
		v := &out.HostServices[i]
		if err := dup("host_services", v.Name); err != nil {
			return out, err
		}
		if len(v.Exec) == 0 || v.Exec[0] == "" {
			return out, fmt.Errorf("hisn.host_services[%s]: exec must not be empty", v.Name)
		}
		if err := checkExecNUL("hisn.host_services", v.Name, v.Exec); err != nil {
			return out, err
		}
		if err := checkTimeout("hisn.host_services", v.Name, "ready_timeout", v.ReadyTimeout); err != nil {
			return out, err
		}
		if err := checkTimeout("hisn.host_services", v.Name, "stop_grace", v.StopGrace); err != nil {
			return out, err
		}
		if !filepath.IsAbs(v.Socket) || !filepath.IsAbs(v.Expose) {
			return out, fmt.Errorf("hisn.host_services[%s]: socket and expose must be absolute paths", v.Name)
		}
		if v.ReadySocket != "" && !filepath.IsAbs(v.ReadySocket) {
			return out, fmt.Errorf("hisn.host_services[%s]: ready_socket must be an absolute path", v.Name)
		}
	}
	for k, v := range s.EnvSet {
		if !envSetNameRe.MatchString(k) || k == "HOME" {
			return out, fmt.Errorf("hisn.env_set: invalid or forbidden name %q", k)
		}
		if err := noNUL("hisn.env_set", "value", k, v); err != nil {
			return out, err
		}
		if err := noNUL("hisn.env_set", "name", k, k); err != nil {
			return out, err
		}
	}
	for _, list := range []struct {
		key string
		v   []string
	}{{"mounts_ro", s.MountsRO}, {"mounts_rw", s.MountsRW}} {
		for _, p := range list.v {
			if !filepath.IsAbs(p) || filepath.Clean(p) == "/" {
				return out, fmt.Errorf("hisn.%s: %q must be an absolute path other than /", list.key, p)
			}
		}
	}
	out.MountsRO = cleanPaths(s.MountsRO)
	out.MountsRW = cleanPaths(s.MountsRW)
	return out, nil
}

func cleanPaths(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	for i, p := range in {
		out[i] = filepath.Clean(p)
	}
	return out
}

// ---- hisn-profile/v1 TOML ----

type profileFile struct {
	Version      string            `toml:"version"`
	Policy       policyFile        `toml:"policy"`
	Services     []serviceTOML     `toml:"services,omitempty"`
	Forward      []forwardTOML     `toml:"forward,omitempty"`
	HostServices []hostServiceTOML `toml:"host_services,omitempty"`
	Home         *homeTOML         `toml:"home,omitempty"`
	Rootfs       *rootfsTOML       `toml:"rootfs,omitempty"`
	SSH          *sshTOML          `toml:"ssh,omitempty"`
	Limits       *limitsTOML       `toml:"limits,omitempty"`
	GPU          *gpuTOML          `toml:"gpu,omitempty"`
}

// sshTOML is hisn 0.3.3's [ssh] table. Emitted only when the agent is on AND
// at least one key fingerprint is allowed (plan D7): an agent with no allowed
// keys would forward every key the host agent holds.
type sshTOML struct {
	Agent bool     `toml:"agent"`
	Keys  []string `toml:"keys"`
}

// rootfsTOML is hisn 0.3.3's [rootfs] table: exactly one of name (a store
// rootfs) or path (an absolute directory). Never emitted empty.
type rootfsTOML struct {
	Name string `toml:"name,omitempty"`
	Path string `toml:"path,omitempty"`
}

// rootfsFor returns the [rootfs] table for a Rootfs value, or nil when unset.
// A path value must be absolute; the caller validates the form.
func rootfsFor(r string) *rootfsTOML {
	switch {
	case r == "":
		return nil
	case filepath.IsAbs(r):
		return &rootfsTOML{Path: filepath.Clean(r)}
	default:
		return &rootfsTOML{Name: r}
	}
}

// rootfsNameRe is the store-name form accepted for a rootfs.
var rootfsNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// ValidateRootfs checks a rootfs value: "" | a store name | an absolute path.
// allowPath is false for the project file (path form is global only).
func ValidateRootfs(r string, allowPath bool) error {
	switch {
	case r == "":
		return nil
	case filepath.IsAbs(r):
		if !allowPath {
			return errors.New("the rootfs path form is global only (sandbox.hisn.rootfs); the project file takes a store name")
		}
		return nil
	case rootfsNameRe.MatchString(r):
		return nil
	default:
		return fmt.Errorf("rootfs %q: want a store name ([A-Za-z0-9._-]{1,64}) or an absolute path", r)
	}
}

// homeTOML is hisn 0.3.3's [home] table: the host directory bind-mounted rw as
// the session $HOME (label home-persist, Data, medium).
type homeTOML struct {
	Persist string `toml:"persist"`
}

type readyTOML struct {
	Socket  string `toml:"socket,omitempty"`
	Timeout uint64 `toml:"timeout,omitempty"`
}

type stopTOML struct {
	Signal string `toml:"signal"`
	Grace  uint64 `toml:"grace"`
}

type serviceTOML struct {
	Name    string     `toml:"name"`
	Exec    []string   `toml:"exec"`
	Socket  string     `toml:"socket,omitempty"`
	Ready   *readyTOML `toml:"ready,omitempty"`
	Stop    *stopTOML  `toml:"stop,omitempty"`
	Restart string     `toml:"restart,omitempty"`
}

type forwardTOML struct {
	Name    string `toml:"name"`
	Socket  string `toml:"socket"`
	Expose  string `toml:"expose"`
	Risk    string `toml:"risk,omitempty"`
	RiskAck string `toml:"risk_ack,omitempty"`
}

type hostServiceTOML struct {
	Name    string     `toml:"name"`
	Exec    []string   `toml:"exec"`
	Socket  string     `toml:"socket"`
	Expose  string     `toml:"expose"`
	Ready   *readyTOML `toml:"ready,omitempty"`
	Stop    *stopTOML  `toml:"stop,omitempty"`
	Risk    string     `toml:"risk,omitempty"`
	RiskAck string     `toml:"risk_ack,omitempty"`
}

func readyFor(sock string, timeout uint64) *readyTOML {
	if sock == "" && timeout == 0 {
		return nil
	}
	return &readyTOML{Socket: sock, Timeout: timeout}
}

func stopFor(sig string, grace uint64) *stopTOML {
	if sig == "" && grace == 0 {
		return nil
	}
	if sig == "" {
		sig = "TERM"
	}
	if grace == 0 {
		grace = 5
	}
	return &stopTOML{Signal: sig, Grace: grace}
}

// profileFor builds the hisn-profile/v1 envelope: [policy] is the session
// policy (unchanged content), the 0.3 tables come from the surface. risk_ack
// is only ever copied from s.RiskAck.
func profileFor(pol policyFile, s Surface, homePersist string) profileFile {
	pf := profileFile{Version: "hisn-profile/v1", Policy: pol}
	if homePersist != "" {
		pf.Home = &homeTOML{Persist: homePersist}
	}
	pf.Rootfs = rootfsFor(s.Rootfs)
	if s.SSHAgent && len(s.SSHKeys) > 0 {
		pf.SSH = &sshTOML{Agent: true, Keys: append([]string(nil), s.SSHKeys...)}
	}
	pf.Limits = limitsFor(s.Limits)
	pf.GPU = gpuFor(s.GPU)
	for _, v := range s.Services {
		t := serviceTOML{Name: v.Name, Exec: v.Exec, Socket: v.Socket,
			Ready: readyFor(v.ReadySocket, v.ReadyTimeout), Stop: stopFor(v.StopSignal, v.StopGrace), Restart: "none"}
		if t.Ready != nil && t.Ready.Socket == "" {
			t.Ready.Socket = v.Socket
		}
		pf.Services = append(pf.Services, t)
	}
	for _, v := range s.Forward {
		pf.Forward = append(pf.Forward, forwardTOML{Name: v.Name, Socket: v.Socket, Expose: v.Expose, Risk: v.Risk, RiskAck: s.RiskAck})
	}
	for _, v := range s.HostServices {
		pf.HostServices = append(pf.HostServices, hostServiceTOML{Name: v.Name, Exec: v.Exec, Socket: v.Socket, Expose: v.Expose,
			Ready: readyFor(v.ReadySocket, v.ReadyTimeout), Stop: stopFor(v.StopSignal, v.StopGrace), Risk: v.Risk, RiskAck: s.RiskAck})
	}
	return pf
}

// buildProfile renders the profile for one session.
//
// homePersist is the [home] persist path ("" = no [home] table); see
// homePersistFor for how the caller decides it.
func buildProfile(p policyParams, s Surface, homePersist string) ([]byte, error) {
	p.EnvSet = s.EnvSet
	p.MountsRO, p.MountsRW = s.MountsRO, s.MountsRW
	// hisn 0.7.2 strict_masks fail-closes on any mask path that cannot be
	// bound. Filter absent optional masks via os.Lstat so absent default paths
	// do not trigger E_MASK_ABSENT while existing sensitive paths remain strictly
	// masked.
	var existingMasks []string
	for _, m := range s.Mask {
		target := m
		if !filepath.IsAbs(m) && p.Cwd != "" {
			target = filepath.Join(p.Cwd, m)
		}
		if _, err := os.Lstat(target); err == nil {
			existingMasks = append(existingMasks, m)
		} else if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return nil, fmt.Errorf("hisn mask check %s: %w", m, err)
		}
	}
	p.Mask = existingMasks
	// v0.8.23: inject ROCm env vars into GPU sessions with Image "rocm".
	// The rootfs tree is at a fixed path; the user's env values for these
	// four keys are overridden (the binary pins the path, not the user).
	// Non-ROCm user env vars are preserved. The clone prevents mutating
	// the caller's EnvSet (s.EnvSet is the caller's map).
	if s.GPU != nil && s.GPU.Image == GPUImageROCm {
		if p.EnvSet == nil {
			p.EnvSet = map[string]string{}
		} else {
			cloned := make(map[string]string, len(p.EnvSet)+4)
			for k, v := range p.EnvSet {
				cloned[k] = v
			}
			p.EnvSet = cloned
		}
		p.EnvSet["ROCM_PATH"] = rocmCorePath
		p.EnvSet["HIP_PATH"] = rocmCorePath
		p.EnvSet["CUBECL_ROCM_DEVICE_LIB_PATH"] = rocmBitcodePath
		p.EnvSet["HIP_DEVICE_LIB_PATH"] = rocmBitcodePath
	}
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(profileFor(policyFor(p), s, homePersist)); err != nil {
		return nil, fmt.Errorf("encoding hisn profile: %w", err)
	}
	return buf.Bytes(), nil
}

// profilePath is where the generated profile of chat id lives: Wakil's state
// dir, NEVER the project (hisn rejects a profile under the session cwd, a rw
// grant or the home with E_PROFILE_UNTRUSTED: the sandbox could rewrite it).
func (b *Backend) profilePath(id string) string {
	return filepath.Join(b.opts.StateDir, id+".profile.toml")
}

// procCwd is the neutral working directory of the supervisor process (hisn
// also checks the profile against ITS process cwd).
func (b *Backend) procCwd() string { return filepath.Join(b.opts.StateDir, "proc-cwd") }

// ErrProfileUntrusted marks a generated profile hisn would refuse with
// E_PROFILE_UNTRUSTED (the state directory lies under the workspace, the home
// or an rw mount).
var ErrProfileUntrusted = errors.New("E_PROFILE_UNTRUSTED")

// checkProfileTrust reproduces hisn's E_PROFILE_UNTRUSTED rule up front, so the
// error can say what to move instead of a bare hisn code.
func checkProfileTrust(profile, cwd, home string, rw []string) error {
	// The state dir may not exist yet (first run): resolve its deepest
	// EXISTING ancestor and re-join the rest, so the comparison is on real
	// paths either way.
	pdir := resolveDeepest(filepath.Dir(profile))
	p := filepath.Join(pdir, filepath.Base(profile))
	check := func(what, root string) error {
		if root == "" {
			return nil
		}
		r, err := filepath.EvalSymlinks(root)
		if err != nil {
			r = filepath.Clean(root)
		}
		if sandbox.Within(r, p) {
			return fmt.Errorf("%w: hisn would reject the generated profile: it lies under the %s %s, where the sandbox could rewrite it; the profile lives in Wakil's state directory, so move the workspace/home outside %s", ErrProfileUntrusted, what, r, pdir)
		}
		return nil
	}
	if err := check("session cwd", cwd); err != nil {
		return err
	}
	if err := check("persistent home (sandbox.hisn.home_root)", home); err != nil {
		return err
	}
	for _, m := range rw {
		if err := check("rw mount (hisn.mounts_rw)", m); err != nil {
			return err
		}
	}
	return nil
}

// CheckStateOutside reports (as an E_PROFILE_UNTRUSTED error) whether the
// profile directory state would lie under the workspace or an explicit home:
// the check the backend repeats per session, available before any backend
// exists (default-backend resolution).
func CheckStateOutside(state, cwd, home string) error {
	return checkProfileTrust(filepath.Join(state, "x.profile.toml"), cwd, home, nil)
}

// resolveDeepest resolves symlinks in the deepest existing ancestor of p and
// re-joins the missing tail.
func resolveDeepest(p string) string {
	p = filepath.Clean(p)
	rest := ""
	for dir := p; ; dir = filepath.Dir(dir) {
		if r, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(r, rest)
		}
		if filepath.Dir(dir) == dir {
			return p
		}
		rest = filepath.Join(filepath.Base(dir), rest)
	}
}

// ErrStateReachable means a writable surface (a grantable prefix, an rw mount
// or an rw grant) would contain Wakil's state directory. That directory holds
// the user's approval of .wakil/sandbox.json, generated profiles and owner
// records: it is the trust root and must never be writable from the sandbox.
var ErrStateReachable = errors.New("would make Wakil's state directory writable from the sandbox")

// guardStateNotWritable refuses an rw path (or grantable prefix) that is, lies
// under, or CONTAINS the state directory (symlinks resolved on both sides).
func (b *Backend) guardStateNotWritable(what, path string) error {
	return StateGuard(b.opts.StateDir, what, path)
}

// StateGuard is guardStateNotWritable for a given state directory (also used
// by config validation, before any backend exists).
func StateGuard(stateDir, what, path string) error {
	if stateDir == "" || path == "" {
		return nil
	}
	st := resolveDeepest(stateDir)
	p := resolveDeepest(path)
	if sandbox.Within(p, st) || sandbox.Within(st, p) {
		return fmt.Errorf("%w: %s %s overlaps %s (the user's approvals live there)", ErrStateReachable, what, path, stateDir)
	}
	return nil
}
