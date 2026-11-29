package hisn

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/treeol/wakil/internal/sandbox"
)

// KVRService names the in-sandbox staging service in .wakil/sandbox.json
// (hisn.services) and in Wakil's own default.
const KVRService = "kvr"

// KVROptions configures the in-sandbox kvr (staging) service. Zero = off.
type KVROptions struct {
	// Enabled is false when staging is switched off (kvr_disabled).
	Enabled bool
	// Binary is the kvr-server executable on the HOST (sandbox.hisn.kvr_binary
	// or the one found in PATH). The sandbox sees it at the same path, so it
	// must live under a directory hisn exposes (/usr, /opt, /nix, ...).
	Binary                          string
	MaxEntries                      int
	SweepIntervalSecs, SnapshotSecs int
}

// kvrDirName is the directory (under the workspace) holding the snapshot and
// any project-declared socket. It is the ONLY place a project-declared socket
// may sit and the only place the host client may dial for one.
const kvrDirName = ".wakil"

// kvrRuntimeDirName is the directory under the runtime dir holding the DEFAULT
// socket: <runtime>/wakil-kvr/<hash>.sock. A default socket cannot live under
// the workspace (its path grows with the workspace depth and, in tests, with
// the TMPDIR tree); it lives under the runtime dir instead, which is short.
const kvrRuntimeDirName = "wakil-kvr"

// kvrSocketDeclared reports whether a planned/declared socket is the default
// runtime one (two-mode guard: default vs project-declared).
func kvrSocketDeclared(sock, cwd string) bool {
	return filepath.Dir(filepath.Clean(sock)) == filepath.Join(cwd, kvrDirName)
}

// runtimeForSocket is the runtime dir a socket path sits in (the default
// socket's <runtime>). It lets callers that only have the socket path (e.g.
// the staging client's path guard) locate the mode.
func runtimeForSocket(sock string) string {
	// sock = <runtime>/wakil-kvr/<name>.sock; return <runtime>.
	return filepath.Dir(filepath.Dir(filepath.Clean(sock)))
}

// socketDirFor returns the directory the socket itself lives in, for both
// modes: <runtime>/wakil-kvr for a default socket, <cwd>/.wakil for a
// project-declared one.
func socketDirFor(cwd, sock string) string {
	clean := filepath.Clean(sock)
	if kvrSocketDeclared(clean, cwd) {
		return filepath.Join(cwd, kvrDirName)
	}
	return filepath.Join(runtimeForSocket(clean), kvrRuntimeDirName)
}

// kvrRuntimeDir is the runtime dir for the default socket: $XDG_RUNTIME_DIR
// when it is set, absolute, and already exists as a directory owned by the
// current user with mode 0700; otherwise /tmp/wakil-$UID. The kvr socket
// lives under <runtime>/wakil-kvr. Wakil never creates $XDG_RUNTIME_DIR
// itself — creating it would flip which root hisn's pick_root chooses
// (src/session.rs:42-48), causing Wakil and hisn to disagree on where
// session.json lives.
func kvrRuntimeDir() string {
	return kvrRuntimeDirForEnv(os.Environ())
}

// kvrRuntimeDirForEnv is kvrRuntimeDir with an explicit env slice (for tests
// that set Options.Env instead of os.Environ).
func kvrRuntimeDirForEnv(env []string) string {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "XDG_RUNTIME_DIR="); ok && filepath.IsAbs(v) {
			if fi, err := os.Stat(v); err == nil && fi.IsDir() {
				if stat, ok := fi.Sys().(*syscall.Stat_t); ok && stat.Uid == uint32(os.Getuid()) {
					return filepath.Clean(v)
				}
			}
			break
		}
	}
	return filepath.Join("/tmp", "wakil-"+strconv.Itoa(os.Getuid()))
}

// kvrRuntimeSockDir is the directory a default socket lives in
// (<runtime>/wakil-kvr).
func kvrRuntimeSockDir() string {
	return filepath.Join(kvrRuntimeDir(), kvrRuntimeDirName)
}

func kvrRuntimeSockDirForEnv(env []string) string {
	return filepath.Join(kvrRuntimeDirForEnv(env), kvrRuntimeDirName)
}

// kvrInstanceFile is the default socket file name for an instance id: the
// shared "kvr.sock" when inst == "" (preserving the inst == "" fallback), else
// "kvr-<16-hex>.sock" where the hash is the first 16 hex chars of
// sha256(cwd + "\x00" + inst). Two Wakil processes on one workspace get
// different stores; the same (workspace, process) always gets the same path.
func kvrInstanceFile(cwd, inst string) string {
	if inst == "" {
		return "kvr.sock"
	}
	h := sha256.Sum256([]byte(cwd + "\x00" + inst))
	return "kvr-" + hex.EncodeToString(h[:])[:16] + ".sock"
}

// visibleRoots are the host trees every hisn session binds read-only (DESIGN
// §4.1: the toolchain dirs, when they exist) — a binary has to live under one
// of them (or under a project mounts_ro) to be runnable inside.
var visibleRoots = []string{"/usr", "/bin", "/sbin", "/lib", "/lib32", "/lib64", "/opt", "/nix"}

// binaryVisible reports whether the sandbox can run bin: its canonical
// (symlink-resolved) path lies under a toolchain root or a project ro/rw mount.
func binaryVisible(bin string, extra []string) (string, bool) {
	real, err := filepath.EvalSymlinks(bin)
	if err != nil {
		return bin, false
	}
	for _, r := range append(append([]string(nil), visibleRoots...), extra...) {
		if sandbox.Within(r, real) {
			return real, true
		}
	}
	return real, false
}

// kvrPlan is what Wakil decided about the staging service.
type kvrPlan struct {
	Socket  string  // host == sandbox path of the socket ("" = staging off)
	Service Service // the service to add (zero when the project declared its own)
	Add     bool    // add Service to the surface
	Note    string  // one line for the banner / /sandbox
}

// planKVR decides how staging runs. There is NO fallback to a host-side kvr:
// without a runnable in-sandbox binary, staging stays off with the reason.
//
// inst is this Wakil process's instance id: the default socket is
// <runtime>/wakil-kvr/kvr-<16-hex>.sock (hash of cwd + "\x00" + inst), so two
// Wakil processes on one workspace never share (or unlink) each other's
// socket. A project-declared socket is the user's choice and used as written.
func planKVR(cwd string, s Surface, o KVROptions, extraVisible []string, inst string) (kvrPlan, error) {
	off := func(why string) (kvrPlan, error) { return kvrPlan{Note: "off (" + why + ")"}, nil }
	if !o.Enabled {
		return off("kvr_disabled")
	}
	if s.Profile != "" {
		return off("a named hisn profile is used as is; declare a kvr service in it and Wakil cannot reach its socket")
	}
	dir := filepath.Join(cwd, kvrDirName)
	// The project may declare its own kvr service.
	for _, v := range s.Services {
		if v.Name != KVRService {
			continue
		}
		if v.Socket == "" {
			return kvrPlan{}, errors.New(`hisn.services[kvr]: "socket" is required (the staging client dials it)`)
		}
		sock := filepath.Clean(v.Socket)
		if filepath.Dir(sock) != dir {
			return kvrPlan{}, fmt.Errorf("hisn.services[kvr]: socket %s must be directly under %s (the host client only dials there)", sock, dir)
		}
		if v.ReadySocket != "" && filepath.Clean(v.ReadySocket) != sock {
			return kvrPlan{}, fmt.Errorf("hisn.services[kvr]: ready_socket must equal socket (%s)", sock)
		}
		return kvrPlan{Socket: sock, Note: "on (project-declared service, socket " + sock + ")"}, nil
	}
	if o.Binary == "" {
		return off("no kvr-server binary: set sandbox.hisn.kvr_binary or put kvr-server in PATH")
	}
	real, ok := binaryVisible(o.Binary, extraVisible)
	if !ok {
		return off(fmt.Sprintf("kvr binary %s is not visible inside the sandbox: install it under /usr or /opt, or list its directory in hisn.mounts_ro", real))
	}
	sock := filepath.Join(kvrRuntimeSockDir(), kvrInstanceFile(cwd, inst))
	// The socket path must fit sockaddr_un.sun_path (107 usable bytes +
	// NUL; src/session.rs:401). A default socket now lives under the runtime
	// dir (<runtime>/wakil-kvr/<16hex>.sock = len(runtime) + 26), so a long
	// workspace or a long TMPDIR tree no longer reaches the socket path at
	// all. If the runtime itself is long enough to push it over the limit,
	// staging stays off with the exact byte length; the instance name is NOT
	// truncated (truncating it would weaken per-process uniqueness, which is
	// the point of the per-instance socket).
	if sock != "" && len(sock) >= 108 {
		return off(fmt.Sprintf("kvr socket path %q is %d bytes (>= 108; sockaddr_un limit)", sock, len(sock)))
	}
	args := []string{"/usr/bin/env",
		"KVR_SOCKET_PATH=" + sock,
		"KVR_SNAPSHOT_PATH=" + filepath.Join(dir, "staging.kvr"),
		"KVR_SNAPSHOT_ON_SHUTDOWN=true",
		"KVR_MAX_ENTRIES=" + strconv.Itoa(o.MaxEntries),
		"KVR_SWEEP_INTERVAL_SECS=" + strconv.Itoa(o.SweepIntervalSecs),
		"KVR_SNAPSHOT_INTERVAL_SECS=" + strconv.Itoa(o.SnapshotSecs),
		real,
	}
	// No `ready`: hisn fails the WHOLE session closed on a readiness timeout, a
	// broken kvr must not be able to do that. Wakil PINGs the socket itself.
	return kvrPlan{
		Socket:  sock,
		Service: Service{Name: KVRService, Exec: args, Socket: sock, StopSignal: "TERM", StopGrace: 5},
		Add:     true,
		Note:    "on (in-sandbox service, socket " + sock + ")",
	}, nil
}

// ---- host-side socket safety (Mashūra R1 B2 / N8 / N10) ----

// GuardKVRSocket refuses a socket path the host client must not dial: the
// socket's directory and the socket itself may not be symlinks (a link to
// docker.sock or an ssh-agent would make the host speak to it), the socket
// must be a unix socket owned by the current user, and it must sit directly in
// <cwd>/.wakil (project-declared) or directly in <runtime>/wakil-kvr (the
// default socket).
func GuardKVRSocket(cwd, sock string) error {
	clean := filepath.Clean(sock)
	declared := kvrSocketDeclared(clean, cwd)
	dir := socketDirFor(cwd, clean)
	if !declared {
		// The default socket must sit directly under the runtime dir's
		// wakil-kvr directory: refuse any other subdir of the runtime dir
		// (and any re-pointed "runtime" that is not the agreed shape).
		if filepath.Base(dir) != kvrRuntimeDirName || dir != kvrRuntimeSockDir() {
			return fmt.Errorf("kvr socket %s is not directly under %s", sock, dir)
		}
		if err := checkRuntimeDir(runtimeForSocket(clean)); err != nil {
			return err
		}
	}
	di, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("kvr dir: %w", err)
	}
	if !di.IsDir() {
		return fmt.Errorf("%s is not a plain directory (symlink?)", dir)
	}
	si, err := os.Lstat(clean)
	if err != nil {
		return fmt.Errorf("kvr socket: %w", err)
	}
	if si.Mode()&os.ModeSymlink != 0 || si.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("%s is not a plain unix socket (symlink or other file type)", sock)
	}
	return checkOwner(si)
}

// checkRuntimeDir vets the runtime dir a default socket lives in: it must be
// a plain directory owned by the current user. Missing is an error (the socket
// cannot appear in a dir that does not exist).
func checkRuntimeDir(runtime string) error {
	di, err := os.Lstat(runtime)
	if err != nil {
		return fmt.Errorf("kvr runtime dir: %w", err)
	}
	if !di.IsDir() {
		return fmt.Errorf("%s is not a plain directory (symlink?)", runtime)
	}
	return checkOwner(di)
}

// ErrKVRInUse means another process answers on the staging socket: it is not
// stale and must not be unlinked.
var ErrKVRInUse = errors.New("another process is serving this staging socket")

// PrepareKVRDir creates the socket's directory and removes a STALE socket file
// left by a previous session — hisn does not (WAKIL-INTEGRATION §5). The
// directory is <cwd>/.wakil for a project-declared socket and
// <runtime>/wakil-kvr for the default socket; it is created 0700 with its owner
// and mode checked before first use (including the symlinked-wakil-kvr case).
// A socket that still answers a PING is a live server of another Wakil process
// and is never unlinked (ErrKVRInUse); a path that is not a socket is refused.
// Stale per-process sockets (kvr-*.sock) of dead Wakil processes are swept as
// well — for one release this also sweeps the legacy <cwd>/.wakil/kvr-*.sock
// names so old sockets migrate.
//
// Wakil never creates $XDG_RUNTIME_DIR itself (see kvrRuntimeDir): creating
// it would flip which root hisn's pick_root chooses, causing a session.json
// mismatch. The runtime dir is used as-is or refused.
func PrepareKVRDir(cwd, sock string) error {
	clean := filepath.Clean(sock)
	dir := socketDirFor(cwd, clean)
	declared := kvrSocketDeclared(clean, cwd)
	if !declared {
		// The runtime dir for a default socket must already exist (it is
		// NOT created here — see kvrRuntimeDir). Verify it before the
		// wakil-kvr subdir.
		rt := runtimeForSocket(clean)
		if err := checkRuntimeDir(rt); err != nil {
			return err
		}
	}
	if fi, err := os.Lstat(dir); err == nil {
		if !fi.IsDir() {
			return fmt.Errorf("%s exists and is not a plain directory", dir)
		}
		if err := checkOwner(fi); err != nil {
			return err
		}
		if fi.Mode().Perm() != 0o700 {
			return fmt.Errorf("%s must be mode 0700 (got %o)", dir, fi.Mode().Perm())
		}
	} else if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("creating %s: %w", dir, err)
		}
		if fi, err := os.Lstat(dir); err != nil {
			return err
		} else if fi.Mode().Perm() != 0o700 {
			return fmt.Errorf("%s must be mode 0700 (got %o)", dir, fi.Mode().Perm())
		}
	} else {
		return err
	}
	fi, err := os.Lstat(clean)
	switch {
	case errors.Is(err, os.ErrNotExist):
		sweepStaleKVR(dir, clean)
		sweepLegacyKVR(filepath.Join(cwd, kvrDirName), clean)
		return nil
	case err != nil:
		return err
	case fi.Mode()&os.ModeSymlink != 0 || fi.Mode()&os.ModeSocket == 0:
		return fmt.Errorf("%s exists and is not a unix socket; not removing it", clean)
	}
	if pingOnce(clean) == nil {
		return fmt.Errorf("%w: %s", ErrKVRInUse, clean)
	}
	if err := os.Remove(clean); err != nil {
		return fmt.Errorf("removing stale kvr socket: %w", err)
	}
	sweepStaleKVR(dir, clean)
	sweepLegacyKVR(filepath.Join(cwd, kvrDirName), clean)
	return nil
}

// sweepStaleKVR removes dead per-process sockets (kvr-*.sock that no longer
// answer) next to keep. Best effort; live ones and non-sockets are left alone.
func sweepStaleKVR(dir, keep string) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range ents {
		n := e.Name()
		p := filepath.Join(dir, n)
		if p == keep || !strings.HasPrefix(n, "kvr-") || !strings.HasSuffix(n, ".sock") {
			continue
		}
		if fi, err := os.Lstat(p); err != nil || fi.Mode()&os.ModeSymlink != 0 || fi.Mode()&os.ModeSocket == 0 {
			continue
		}
		if pingOnce(p) != nil {
			_ = os.Remove(p)
		}
	}
}

// sweepLegacyKVR sweeps the legacy <cwd>/.wakil/kvr-*.sock names (one release
// for migration). Best effort with the same rules as sweepStaleKVR.
func sweepLegacyKVR(dir, keep string) {
	if dir == "" {
		return
	}
	sweepStaleKVR(dir, keep)
}

// planKVR decides, once, whether the staging service runs and adds it to the
// surface so the risk check sees exactly the profile that will start.
func (b *Backend) planKVR() error {
	p, err := planKVR(b.opts.HostCwd, b.opts.Surface, b.opts.KVR, b.opts.Surface.MountsRO, b.inst)
	if err != nil {
		return err
	}
	b.kvrNote, b.kvrSocket = p.Note, p.Socket
	if p.Add {
		b.opts.Surface.Services = append(append([]Service(nil), b.opts.Surface.Services...), p.Service)
	}
	return nil
}

// PlannedKVRSocket implements sandbox.KVRPlanner: the staging socket this
// backend will run, known at Open (before any session). "" = staging is off.
func (b *Backend) PlannedKVRSocket() string { return b.kvrSocket }

// KVRSocket returns the host path of the staging socket once the session is
// running and the service answered a PING, else "". The path is the same
// inside and outside the sandbox (cwd is bound at its identical path).
func (b *Backend) KVRSocket() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.cur == nil || b.cur.kvr == "" {
		return ""
	}
	return b.cur.kvr
}

// awaitKVR runs after the session is ready (the socket directory was prepared
// BEFORE the service bound, see prepareLaunch): it waits for the service to
// answer a PING. A broken kvr never fails the session: staging is
// switched off for this session with a visible note.
func (b *Backend) awaitKVR(l *live) {
	if b.kvrSocket == "" {
		return
	}
	if err := GuardKVRSocket(b.opts.HostCwd, b.kvrSocket); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// The service never bound its socket (broken binary, crashed).
			b.setKVRNote("off (service did not answer: socket never appeared)")
		} else {
			b.setKVRNote("off (" + err.Error() + ")")
		}
		return
	}
	if err := PingKVR(b.kvrSocket, kvrWait); err != nil {
		b.setKVRNote("off (service did not answer: " + err.Error() + ")")
		return
	}
	l.kvr = b.kvrSocket
}

func (b *Backend) setKVRNote(n string) {
	fmt.Fprintf(errWriter, "hisn: staging (kvr) %s\n", n)
	b.kvrNote = n
}

var _ sandbox.KVRProvider = (*Backend)(nil)

var _ sandbox.KVRPlanner = (*Backend)(nil)

// dropKVRService removes the kvr service from this session's surface and turns
// staging off (the socket belongs to another live process).
func (b *Backend) dropKVRService() {
	var keep []Service
	for _, v := range b.opts.Surface.Services {
		if v.Name != KVRService {
			keep = append(keep, v)
		}
	}
	b.opts.Surface.Services = keep
	b.kvrSocket = ""
}
