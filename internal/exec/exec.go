package exec

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/treeol/wakil/internal/buildinfo"
	"github.com/treeol/wakil/internal/safe"
)

// ErrFileNotFound is a typed sentinel returned by executor methods when a file
// or directory does not exist. Callers use errors.Is(err, ErrFileNotFound) to
// reliably distinguish "not found" from other errors (permission denied,
// transport failure, cancellation) without relying on fragile string matching.
//
// DirectExecutor wraps os.IsNotExist errors with this sentinel.
// DockerExecutor wraps its shell-level "No such file or directory" / "No such
// container" errors with this sentinel.
var ErrFileNotFound = errors.New("file not found")

// DefaultShellOutputCap bounds how much of a shell command's combined output
// RunShell retains in host memory (H4). Generous default; per-executor
// override via ShellOutputCap. Normal (completed) output is bounded by this
// cap only; the agent layer's tool_result_cap applies on top of it.
const DefaultShellOutputCap = 1 << 20 // 1 MB

// TimeoutOutputTail is how much of a shell command's output RunShell returns
// when the call was cut short (its context expired or was cancelled and the
// command did not finish normally): the LAST TimeoutOutputTail bytes, with the
// truncation notice. It never affects a command that completed.
const TimeoutOutputTail = 16 << 10 // 16 KB

// shellResult renders RunShell's output. out is the retained tail (at most the
// executor's cap), omitted the bytes already dropped before it. When timedOut,
// the tail is cut further to the last TimeoutOutputTail bytes. A notice
// "[truncated, N bytes total — showing last M]" is prepended whenever any
// bytes were dropped (N = dropped + shown). Shared by every RunShell so the
// docker, direct, worktree and backend executors cannot drift.
func shellResult(out string, omitted int64, timedOut bool) string {
	if timedOut && len(out) > TimeoutOutputTail {
		tail := out[len(out)-TimeoutOutputTail:]
		// Do not start mid-rune: drop up to 3 leading continuation bytes.
		for i := 0; i < 3 && len(tail) > 0 && !utf8.RuneStart(tail[0]); i++ {
			tail = tail[1:]
		}
		omitted += int64(len(out) - len(tail))
		out = tail
	}
	if omitted > 0 {
		out = fmt.Sprintf("[truncated, %d bytes total — showing last %d]\n", omitted+int64(len(out)), len(out)) + out
	}
	return strings.TrimRight(out, "\r\n")
}

// Executor abstracts where tool_calls actually run. Commands always execute
// from the workspace root; in-command directory changes (cd sub && …) affect
// only that command. Closing tears the backend down.
type Executor interface {
	RunShell(ctx context.Context, command string) (string, error)
	ReadFile(ctx context.Context, path string) (string, error)
	ListDir(ctx context.Context, path string) (string, error)
	WriteFile(ctx context.Context, path, content string) (string, error)
	// WriteFileBytes writes raw bytes to path. Used by write_binary_file for
	// binary data that cannot be represented as a JSON string (base64-decoded
	// attachments, executables, images, etc.). Creates parent directories.
	WriteFileBytes(ctx context.Context, path string, content []byte) (string, error)
	Cwd() string
	Describe() string
	Close() error

	// A2: one-line sandbox tool inventory, lazy-probed and cached per instance.
	// Returns empty string on probe failure; never panics.
	SandboxTools() string
	// WorkspaceRoot returns the immutable workspace root used for path confinement.
	WorkspaceRoot() string
	// ConfinePath resolves path (relative paths resolved against WorkspaceRoot) and
	// verifies it lies within WorkspaceRoot after symlink resolution. Returns the
	// canonical absolute path or an error describing the violation.
	ConfinePath(ctx context.Context, path string) (string, error)

	// B1: delete a file or empty directory; returns a descriptive error for
	// non-empty directories so the model knows to use run_shell rm -r.
	DeletePath(ctx context.Context, path string) error
	// B2: rename/move src to dst; fails if dst already exists.
	MovePath(ctx context.Context, src, dst string) error

	// StartInteractive spawns a long-running process with stdin/stdout/stderr
	// pipes for bidirectional communication (e.g., an LSP server speaking JSON-RPC).
	// The caller owns the pipes and must close them on completion. In docker mode
	// the process runs inside the container (correct filesystem, toolchain,
	// module cache); the pipes are on the host.
	StartInteractive(ctx context.Context, command string) (
		stdin io.WriteCloser,
		stdout io.ReadCloser,
		stderr io.ReadCloser,
		pid int,
		err error,
	)

	// HostPathToURI translates a host filesystem path to a file:// URI in the
	// namespace the LSP server sees. In docker mode this maps hostMount/<rel>
	// to workspaceRoot/<rel> (container-visible). In direct mode it's identity.
	// This is the ONLY sanctioned way to produce a URI for gopls — never
	// hand-build file:// URIs from host paths.
	HostPathToURI(hostPath string) (uri string, err error)

	// URIToHostPath translates a file:// URI returned by the LSP server back to
	// a host filesystem path. In docker mode this maps workspaceRoot/<rel>
	// (container) back to hostMount/<rel> (host). URIs outside workspaceRoot
	// (e.g. GOROOT /usr/local/go/src/...) return an error — they have no host
	// mapping and must be handled by explicit policy, not silently mapped.
	URIToHostPath(uri string) (hostPath string, err error)

	// B3: start command detached in the background; returns pid and pgid.
	// logPath is where stdout/stderr are redirected.
	StartBackground(ctx context.Context, command, logPath string) (pid, pgid int, err error)
	// KillPgid sends signal sig (15=SIGTERM, 9=SIGKILL) to the entire process group.
	KillPgid(ctx context.Context, pgid, sig int) error
	// IsProcessAlive returns true if pid is still running (kill -0 check).
	IsProcessAlive(ctx context.Context, pid int) bool
	// IsProcessGroupAlive returns true if ANY live process in the group exists
	// (direct mode: kill -0 on -pgid, zombies count; docker mode: ps scan
	// excluding Z-state, consistent with IsProcessAlive). Required for correct
	// kill_process/shutdown/reaper semantics after  exit-marker
	// wrapping: the group leader is the wrapper shell, which can die to
	// SIGTERM while a signal-ignoring child (e.g. `trap '' TERM; sleep 300`)
	// survives — polling only the leader pid would then report a successful
	// SIGTERM kill.
	IsProcessGroupAlive(ctx context.Context, pgid int) bool
	// ReadFileTail returns the last maxBytes of path; enforces the cap internally.
	// maxBytes must be > 0; callers passing zero or negative get an error.
	ReadFileTail(ctx context.Context, path string, maxBytes int64) (string, error)
	// ReadFileBounded reads AT MOST maxBytes bytes from the START of the file,
	// returning content plus a truncation flag. Unlike ReadFile it bounds
	// host-side allocation by maxBytes regardless of file size — the guard
	// for reads where the size is unknown or the caller may be windowing a
	// huge file. maxBytes must be > 0.
	ReadFileBounded(ctx context.Context, path string, maxBytes int64) (string, bool, error)
	// StatFile returns the byte size of the file at path without reading it.
	// Returns an error if the path does not exist or is not accessible.
	StatFile(ctx context.Context, path string) (int64, error)
	// Generation returns a counter that increments when the executor backend is
	// restarted (e.g. container recreated). Background process entries from an
	// older generation are stale.
	Generation() int

	// KVRSocketPath returns the host-side path to the kvr UDS socket, or ""
	// if kvr is not available (disabled, direct mode, or failed to start).
	// The Go staging client connects to this path directly.
	KVRSocketPath() string
	// KVRAvailable reports whether the kvr staging store started successfully
	// and is ready to serve requests.
	KVRAvailable() bool

	// ContainerName returns the Docker container name for docker exec mode,
	// or "" for direct mode (no container). Used by the browser manager to
	// decide whether to launch Chromium inside the container (docker mode)
	// or on the host (direct mode).
	ContainerName() string
}

// SandboxTmpReader is an optional capability of executors whose /tmp is the
// sandbox's own (a container tmpfs, a backend sandbox) and not the host's. The
// read tools use it to decide whether /tmp may be read outside the workspace:
// DirectExecutor deliberately does not implement it, because there /tmp is the
// host's and read_file is ungated.
type SandboxTmpReader interface {
	SandboxTmpReadable() bool
}

// SigningEnforcer is an optional capability of executors whose session
// carries a signing gitconfig (SSH commit signing). When SigningEnforced()
// returns true, the agent's shell and git tool paths refuse commands that
// would disable or bypass signing — a signing failure is reported to the
// user, not worked around (F6).
type SigningEnforcer interface {
	SigningEnforced() bool
}

// runFromRoot starts a shell command from root (the workspace root).
// In-command directory changes work normally but are not tracked between calls.
// A trailing newline after the command body prevents a trailing # comment from
// swallowing the closing brace.
func runFromRoot(root, command string) string {
	return fmt.Sprintf("cd %s && { %s\n}", shQuote(root), command)
}

func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// randSuffix returns 2*n hex characters of randomness (n random bytes, hex-encoded)
// for unique-naming purposes (container names, etc.). Uses crypto/rand so the result
// is not predictable. e.g. randSuffix(6) returns 12 hex chars.
func randSuffix(n int) string {
	b := make([]byte, n)
	if _, err := crand.Read(b); err != nil {
		// crypto/rand failure means the system is fundamentally broken (entropy
		// source unavailable). Log so it's diagnosable; the zeroed b still
		// produces a valid (if predictable) hex suffix so naming doesn't fail.
		log.Printf("randSuffix: crypto/rand.Read failed: %v", err)
	}
	return hex.EncodeToString(b)
}

// ---------------- Docker executor (default) ----------------

// DockerExecutor runs everything inside one persistent container that lives for
// the process lifetime. If hostMount is set, that host path is bind-mounted to
// workdir so files written inside the container appear on the host filesystem.
type DockerExecutor struct {
	userShell     userShellCache // bash-or-sh probe for user commands (T4)
	container     string
	image         string
	workspaceRoot string    // project root; immutable; all commands and file ops start here
	hostMount     string    // host path mounted at workspaceRoot, empty = no mount
	dockerSock    bool      // host docker socket bind-mounted in
	signing       bool      // SSH signing passthrough active (agent socket mounted)
	sandboxTools  string    // cached probe result (empty = not yet probed or probe failed)
	toolsOnce     sync.Once // guards the probe: executor is shared with concurrent subagents
	generation    int       // increments on container restart; 1 for initial container
	// kvr staging store
	stagingMount string // host path of the staging mount; empty = no kvr
	kvrSocket    string // host-side path to the kvr UDS socket; empty if unavailable
	// ShellOutputCap bounds RunShell's retained combined output in host
	// memory (H4); <= 0 means DefaultShellOutputCap.
	ShellOutputCap int64
	kvrAvailable   bool // kvr started and PING succeeded
	// iouring tracks whether the custom seccomp profile allowing io_uring
	// was applied to this container.
	iouring bool
	// seccompProfilePath is the host path to the temporary seccomp profile
	// file, if one was created. Cleaned up in Close().
	seccompProfilePath string
	// stopTimeoutSec is the per-command teardown deadline (H5). 0 = default 30s.
	stopTimeoutSec int
	// sessionTmpDir is the host path of the per-session TMPDIR subdirectory
	// under sandbox-home/tmp/. Removed in Close() so temp files from one
	// session do not persist (F14). Empty when TMPDIR fallback to /tmp tmpfs.
	sessionTmpDir string
}

// dockerSocketPath is the host docker socket bind-mounted into the sandbox when
// docker_socket is enabled, so the in-container docker CLI drives the host daemon.
const dockerSocketPath = "/var/run/docker.sock"

// DockerOpts bundles the DockerExecutor constructor parameters. Introduced
// when the positional list hit four and SSH signing added more.
type DockerOpts struct {
	Image      string
	Workdir    string // in-container workspace root
	HostMount  string // host path mounted at Workdir; empty = no mount
	DockerSock bool   // bind-mount the host docker socket
	// Signing carries the host-resolved SSH commit-signing setup (agent
	// socket + literal public key). Zero value = signing disabled.
	Signing SigningSetup
	// StagingMount is the host path mounted at /run/kvr-staging inside the
	// container. The kvr UDS socket and snapshot file both live on this
	// mount so the host-side Go client can reach the socket. Empty = no
	// kvr staging store.
	StagingMount string
	// KVREnabled controls whether kvr-server is started. When false, no
	// staging mount is added, no entrypoint is used, and KVRSocketPath()
	// returns "".
	KVREnabled bool
	// KVR config (read from Wakil config, passed as env vars to the container).
	KVRMaxEntries           int
	KVRSweepIntervalSecs    int
	KVRSnapshotIntervalSecs int
	// Docker hardening flags (defense-in-depth). See Config.DockerCaps etc.
	DockerCaps      []string
	DockerMemory    string
	DockerPidsLimit int
	DockerTmpfsSize string // /tmp tmpfs size (e.g. "4g"); empty → defaultDockerTmpfsSize
	// DockerIOUring enables io_uring in the sandbox via a custom seccomp
	// profile. When true, NewDockerExecutor materializes the profile to a temp
	// file and sets IOUringProfilePath. Docker-only; ignored in direct mode.
	DockerIOUring bool
	// DockerAllowUserns makes unprivileged user namespaces work inside the
	// sandbox (hisn development): a seccomp variant allowing the namespace
	// and mount syscalls (see buildSeccompProfile) plus
	// apparmor=unconfined and systempaths=unconfined. no-new-privileges and
	// cap-drop=ALL stay. Default false — it WEAKENS the container's isolation.
	DockerAllowUserns bool
	// IOUringProfilePath is the host path to Wakil's custom seccomp profile
	// (io_uring and/or allow_userns variant). When non-empty,
	// dockerHardeningArgs emits --security-opt=seccomp=<path>. Set by
	// NewDockerExecutor when DockerIOUring or DockerAllowUserns is true; the
	// temp file is stored on DockerExecutor and cleaned up in Close().
	IOUringProfilePath string
	// DockerStartTimeout bounds the docker run command. Default 120s.
	DockerStartTimeout int // seconds; 0 = default
	// DockerStopTimeout bounds each teardown command (stop, rm). Default 30s.
	DockerStopTimeout int // seconds; 0 = default
}

// waitForKVR polls the kvr UDS socket with PING until it responds or the
// timeout elapses. PING frame: 4B BE length (1) + opcode 0x03 (PING).
// Expected response: 4B BE length (1) + 0x10 (RESP_OK).
func waitForKVR(socketPath string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	pingFrame := []byte{0x00, 0x00, 0x00, 0x01, 0x03} // len=1, PING
	var lastErr error

	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("unix", socketPath, 500*time.Millisecond)
		if err != nil {
			lastErr = err
			time.Sleep(100 * time.Millisecond)
			continue
		}
		_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
		if _, err := conn.Write(pingFrame); err != nil {
			lastErr = err
			conn.Close()
			time.Sleep(100 * time.Millisecond)
			continue
		}
		// Read response: 4B length + payload.
		var lenBuf [4]byte
		if _, err := io.ReadFull(conn, lenBuf[:]); err != nil {
			lastErr = err
			conn.Close()
			time.Sleep(100 * time.Millisecond)
			continue
		}
		respLen := binary.BigEndian.Uint32(lenBuf[:])
		if respLen == 0 || respLen > 1<<20 {
			lastErr = fmt.Errorf("invalid response length %d", respLen)
			conn.Close()
			time.Sleep(100 * time.Millisecond)
			continue
		}
		resp := make([]byte, respLen)
		if _, err := io.ReadFull(conn, resp); err != nil {
			lastErr = err
			conn.Close()
			time.Sleep(100 * time.Millisecond)
			continue
		}
		conn.Close()
		if len(resp) >= 1 && resp[0] == 0x10 { // RESP_OK
			return nil
		}
		lastErr = fmt.Errorf("unexpected response opcode 0x%02x", resp[0])
		time.Sleep(100 * time.Millisecond)
	}
	if lastErr != nil {
		return fmt.Errorf("kvr did not become ready within %s (last error: %w)", timeout, lastErr)
	}
	return fmt.Errorf("kvr did not become ready within %s", timeout)
}

// systemPath is the in-container PATH for the sandbox, with user bin dirs
// prepended to the system PATH baked into the Dockerfile.
const systemPath = "/usr/local/go/bin:/usr/local/go-workspace/bin" +
	":/usr/local/cargo/bin" +
	":/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// sandboxHomeArgs builds the docker args for the sandbox-home bind mount.
// Extracted from NewDockerExecutor for testability (H3).
//
// H3: --tmpfs overlays on go/bin and .cargo/bin shadow the persistent bind
// mount at those executable dirs. Installed binaries (go install, cargo
// install) work within the session but do not persist into the next one.
// Cache dirs (go/pkg/mod, .cargo/registry) persist via the bind mount.
//
// Docker's tmpfs option parser defaults to noexec; `exec` is explicit so
// go install / cargo install binaries are actually executable (H5).
//
// TMPDIR points at a disk-backed dir under the bind mount so Rust builds
// filling /tmp don't hit the 4g /tmp tmpfs cap (dockerHardeningArgs).
// A host TMPDIR is deliberately NOT passed through: host paths do not
// exist inside the container. CARGO_TARGET_DIR is deliberately NOT
// redirected: the bind mount is shared across workspaces, so a shared
// cargo target dir would mix artifacts between projects (addendum
// decision 3).
// F14: tmpDir is a per-session subdirectory under /home/user/tmp/ (e.g.
// "/home/user/tmp/a1b2c3"). An empty string omits TMPDIR entirely (the
// container /tmp tmpfs remains the fallback). Each session gets its own
// tmpDir so temp files from one session do not leak into another.
func sandboxHomeArgs(sandboxHome string, uid, gid int, tmpDir string) []string {
	args := []string{
		"--user", fmt.Sprintf("%d:%d", uid, gid),
		"-v", sandboxHome + ":/home/user:z",
		// H3: tmpfs overlay shadows the persistent bind mount at the
		// two executable bin dirs. 64m is generous for tool binaries.
		"--tmpfs", "/home/user/go/bin:rw,exec,nosuid,nodev,size=64m",
		"--tmpfs", "/home/user/.cargo/bin:rw,exec,nosuid,nodev,size=64m",
		"-e", "HOME=/home/user",
		"-e", "GOPATH=/home/user/go",
		"-e", "CARGO_HOME=/home/user/.cargo",
		"-e", "PATH=/home/user/go/bin:/home/user/.cargo/bin:" + systemPath,
	}
	// TMPDIR is emitted only when the per-session disk-backed tmp dir was
	// created; on failure the container /tmp tmpfs remains the fallback and
	// every other home arg stays (v0.8.25 shape).
	if tmpDir != "" {
		args = append(args, "-e", "TMPDIR="+tmpDir)
	}
	return args
}

// defaultDockerTmpfsSize is the /tmp tmpfs size used when DockerTmpfsSize is
// unset. /tmp must stay writable under --read-only, so the flag is always
// emitted — empty never means "omit". Must be coherent with DockerMemory
// (tmpfs pages count against the container memory cgroup).
const defaultDockerTmpfsSize = "4g"

// dockerHardeningArgs returns the sandbox hardening flags appended to every
// docker run command. Core flags (--cap-drop, --read-only, etc.) are always
// applied; resource limits and cap re-additions are configurable via DockerOpts.
//
// The workspace mount (-v hostMount:workdir, added separately) is RW so the
// agent can write files. /tmp gets a writable, exec-permitted tmpfs — Docker
// defaults tmpfs mounts to noexec, which breaks cargo/go build scripts and
// test binaries that compile-then-exec from $TMPDIR (and spawns confusing
// host-side systemd-coredump/SELinux notifications when execve is denied).
// The sandbox-home mount (added separately) is also RW for Go/Cargo caches. /etc gets a writable
// tmpfs overlay so ensurePasswdEntry can append the mapped uid (needed for
// ssh-keygen, whoami, git commit signing) under the read-only rootfs.
//
// The /etc tmpfs replaces the ENTIRE directory with an empty filesystem,
// which also wipes /etc/ssl/certs/ca-certificates.crt, /etc/chromium.d/*,
// and /etc/alternatives/* (all baked in at image build time).
// restoreEtcBackups (called right after container start, alongside
// ensurePasswdEntry) restores these from build-time backups outside /etc —
// otherwise TLS clients fail cert verification, Chromium's launcher aborts,
// and /usr/bin/cc, c++, awk (etc.) dangle as broken symlinks.
func dockerHardeningArgs(opts DockerOpts) []string {
	tmpSize := opts.DockerTmpfsSize
	if tmpSize == "" {
		tmpSize = defaultDockerTmpfsSize
	}
	args := []string{
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges",
		"--read-only",
		"--tmpfs=/tmp:rw,exec,nosuid,nodev,size=" + tmpSize,
		"--tmpfs=/etc:rw,nosuid,nodev,size=1m",
	}
	// Re-add specific capabilities if configured (e.g. CHOWN for go build).
	for _, cap := range opts.DockerCaps {
		args = append(args, "--cap-add="+cap)
	}
	if opts.DockerMemory != "" {
		args = append(args, "--memory="+opts.DockerMemory)
	}
	if opts.DockerPidsLimit > 0 {
		args = append(args, fmt.Sprintf("--pids-limit=%d", opts.DockerPidsLimit))
	}
	// Custom seccomp profile for io_uring support. The profile is a full
	// replacement for Docker's default (Docker has no incremental allow flag).
	// It is Docker's default + io_uring_setup/enter/register — all other
	// baseline denials (keyctl, bpf, mount, etc.) remain in effect.
	if opts.IOUringProfilePath != "" {
		args = append(args, "--security-opt=seccomp="+opts.IOUringProfilePath)
	}
	// User namespaces inside the sandbox (hisn development). The seccomp side
	// is the allow_userns variant profile emitted above (IOUringProfilePath
	// carries it; NOT seccomp=unconfined). AppArmor is unconfined (its
	// default docker profile denies mount) and /proc is unmasked
	// (systempaths=unconfined) so procfs can be mounted inside the userns.
	// no-new-privileges and cap-drop=ALL stay. Only ever on explicit config;
	// startup warns once.
	if opts.DockerAllowUserns {
		args = append(args,
			"--security-opt=apparmor=unconfined",
			"--security-opt=systempaths=unconfined")
	}
	return args
}

// selinuxEnforceFile is the kernel-provided file that reports the current
// SELinux mode: "1" = Enforcing, "0" = Permissive. Absent on non-SELinux
// kernels. Overridable in tests via selinuxEnforceReader.
const selinuxEnforceFile = "/sys/fs/selinux/enforce"

// selinuxEnforceReader is the function used to read the SELinux enforce
// state. Overridable in tests; defaults to reading selinuxEnforceFile.
var selinuxEnforceReader = defaultSelinuxEnforceReader

// defaultSelinuxEnforceReader reads /sys/fs/selinux/enforce and returns true
// when SELinux is in Enforcing mode. Returns false (not an error) when the
// file doesn't exist — this is the normal state on non-SELinux kernels
// (Debian/Ubuntu, Arch, etc.).
func defaultSelinuxEnforceReader() bool {
	b, err := os.ReadFile(selinuxEnforceFile)
	if err != nil {
		return false // no SELinux, or no read permission → not Enforcing
	}
	return strings.TrimSpace(string(b)) == "1"
}

// selinuxDockerHint returns a suffix for docker "permission denied" error
// messages. When SELinux is Enforcing, it appends a note suggesting the user
// check SELinux audit logs, since the denial may be a host MAC policy issue
// rather than (or in addition to) a DAC group/permissions problem.
//
// Returns an empty string on non-SELinux hosts so existing error messages are
// unchanged.
//
// This generic hint is used on the host-side preflight path (dockerPreflight),
// where the failure is typically DAC (docker group). The more specific
// container_t → container_runtime_t hint is emitted by
// checkInContainerDockerSocket, which runs after the container starts and can
// detect the actual SELinux socket-connect denial.
func selinuxDockerHint() string {
	if !selinuxEnforceReader() {
		return "" // not Enforcing → no SELinux hint
	}
	return "\n\nSELinux is Enforcing — if Docker group membership is correct, " +
		"check audit logs for an AVC denial:\n" +
		"  sudo ausearch -m avc -ts recent"
}

// selinuxDockerSocketHint returns the specific, actionable guidance for the
// in-container docker socket SELinux denial (container_t → container_runtime_t
// connectto). This is the denial that occurs when a process inside the sandbox
// container tries to connect to the bind-mounted host docker socket and SELinux
// MAC policy denies the connectto operation.
//
// Returns an empty string on non-SELinux hosts.
//
// The fix is a host-side policy module (not a wakil docker-args change):
//
//	sudo ausearch -m avc -ts recent | grep connectto | audit2allow -M wakil_dockersock
//	sudo semodule -i wakil_dockersock.pp
//
// Or run wakil with --sandbox direct on SELinux hosts.
func selinuxDockerSocketHint() string {
	if !selinuxEnforceReader() {
		return "" // not Enforcing → no SELinux hint
	}
	return "SELinux is Enforcing — this is likely a host MAC policy denial " +
		"(container_t → container_runtime_t connectto), not a permissions/`:z` issue. " +
		"Fix on host:\n" +
		"  sudo ausearch -m avc -ts recent | grep connectto | audit2allow -M wakil_dockersock\n" +
		"  sudo semodule -i wakil_dockersock.pp\n" +
		"Or run wakil with --sandbox direct on SELinux hosts."
}

// dockerCmd runs a docker CLI command with a bounded context. It replaces bare
// exec.Command calls in the Docker lifecycle (constructor, Close, post-start
// helpers) with a deadline + WaitDelay + actionable error on timeout. Returns
// combined output, whether the deadline was exceeded, and the error.
//
// The timeout is per-command — callers must use fresh contexts for independent
// commands (e.g. stop and rm in Close must NOT share a context, so a slow stop
// cannot starve rm). WaitDelay (2s) ensures the command's Wait() does not hang
// past the deadline if a child process holds the stdout pipe.
//
// On deadline: the error message names the operation and suggests checking the
// host container runtime, so the user sees "docker run timed out (120s) — is the Docker
// responsive? Check: docker ps" instead of "signal: killed".
func dockerCmd(timeout time.Duration, args ...string) (out string, timedOut bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.WaitDelay = 2 * time.Second
	raw, runErr := cmd.CombinedOutput()
	out = string(raw)
	if ctx.Err() == context.DeadlineExceeded {
		op := args[0]
		if len(args) > 1 {
			op += " " + args[1]
		}
		return out, true, fmt.Errorf("docker %s timed out (%s) — is the Docker daemon responsive? Check: docker ps", op, timeout)
	}
	return out, false, runErr
}

// dockerCmdRun is like dockerCmd but uses Run() instead of CombinedOutput —
// for commands where output is not needed (e.g. docker rm -f in cleanup paths).
func dockerCmdRun(timeout time.Duration, args ...string) (timedOut bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.WaitDelay = 2 * time.Second
	runErr := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		op := args[0]
		if len(args) > 1 {
			op += " " + args[1]
		}
		return true, fmt.Errorf("docker %s timed out (%s) — is the Docker daemon responsive? Check: docker ps", op, timeout)
	}
	return false, runErr
}

// dockerPreflight checks that the Docker CLI binary exists and the daemon is
// reachable. Returns a clear, actionable error for each failure mode instead
// of letting the first docker command fail with a confusing message.
//
// Layer 1: exec.LookPath("docker") — binary not installed.
// Layer 2: docker info with a 5s timeout — daemon not running, permission
// denied, or DOCKER_HOST unreachable.
func dockerPreflight() error {
	if _, err := exec.LookPath("docker"); err != nil {
		return fmt.Errorf("docker not found — install Docker or use --sandbox direct for bare-metal execution")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "info").CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		// Distinguish "daemon not running" from "permission denied" by checking
		// the output. Docker's error messages include these substrings on the
		// respective failure modes. We don't parse the output structure — just
		// check for known substrings and fall back to a generic message.
		if ctx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("docker daemon not responding (timed out after 5s) — is the Docker daemon running?")
		}
		if strings.Contains(msg, "Cannot connect to the Docker daemon") || strings.Contains(msg, "Is the docker daemon running") {
			return fmt.Errorf("docker daemon is not running — start it (e.g. systemctl start docker) or use --sandbox direct")
		}
		if strings.Contains(msg, "permission denied") || strings.Contains(msg, "Got permission denied") {
			return fmt.Errorf("docker permission denied — add your user to the docker group (sudo usermod -aG docker $USER) or use --sandbox direct%s", selinuxDockerHint())
		}
		if msg == "" {
			return fmt.Errorf("docker info failed: %w (is the Docker daemon running?)", err)
		}
		return fmt.Errorf("docker info failed: %s: %w", msg, err)
	}
	return nil
}

// checkDockerImage verifies that the named image exists locally. A missing
// image normally triggers a registry pull attempt by docker run, which for a
// locally-built image like "wakil-dev" produces a confusing "pull access
// denied" error. This check surfaces a clear message with build instructions.
//
// Uses `docker image inspect` (exit status only, output discarded) rather than
// parsing `docker images` — simpler and more reliable across Docker versions.
//
// For images that look like registry references (contain "/" — e.g.
// "ghcr.io/org/img:tag" or "ubuntu:24.04"), the error message suggests pulling
// instead of building, since those are meant to be fetched from a registry.
func checkDockerImage(image string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "image", "inspect", image).CombinedOutput()
	if err == nil {
		return nil // image exists
	}
	// Distinguish timeout from actual "image not found".
	if ctx.Err() == context.DeadlineExceeded {
		return fmt.Errorf("docker image inspect timed out for %q — is the Docker daemon responding?", image)
	}
	// Check the Docker output for "No such image" to distinguish a genuinely
	// missing image from other failures (daemon crash, permission, etc.).
	dockerOut := strings.TrimSpace(string(out))
	if dockerOut != "" && !strings.Contains(dockerOut, "No such image") && !strings.Contains(dockerOut, "no such image") {
		// The failure is NOT "image not found" — could be daemon, permission, etc.
		return fmt.Errorf("docker image inspect failed for %q: %s", image, dockerOut)
	}
	// Image is genuinely not present locally. Tailor the message based on
	// whether this looks like a registry image or a locally-built one.
	if strings.Contains(image, "/") {
		return fmt.Errorf("docker image %q not found locally — pull it with:\n"+
			"    docker pull %s\n"+
			"Alternatively, use --sandbox direct for bare-metal execution (no Docker needed).", image, image)
	}
	return fmt.Errorf("docker image %q not found locally — build it with:\n"+
		"    docker build -t %s .\n"+
		"Run from the wakil repository root where the Dockerfile lives.\n"+
		"Alternatively, use --sandbox direct for bare-metal execution (no Docker needed).", image, image)
}

// pullPinnedImage pulls a digest-pinned sandbox image. Progress goes to
// stderr. Only called for the exact image reference baked into the release
// binary, never for user-configured images.
func pullPinnedImage(image string) error {
	fmt.Fprintf(os.Stderr, "sandbox image not found locally — pulling %s (first run only)\n", image)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "pull", image)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker pull %s failed: %w — fix connectivity, or pull it manually, or use --sandbox direct", image, err)
	}
	return nil
}

// isImageNotFound reports whether err is a "genuinely missing image" error
// from checkDockerImage (as opposed to a daemon-level failure). The error
// messages from checkDockerImage for missing images always contain "not found
// locally", while daemon/permission/timeout failures have different text.
func isImageNotFound(err error) bool {
	return err != nil && strings.Contains(err.Error(), "not found locally")
}

func NewDockerExecutor(opts DockerOpts) (*DockerExecutor, error) {
	image, workdir, hostMount, dockerSock := opts.Image, opts.Workdir, opts.HostMount, opts.DockerSock
	if workdir == "" {
		workdir = "/work"
	}

	// Quick binary check first (no Docker CLI round-trip — just PATH lookup).
	// This catches "docker not installed" before checkDockerImage, which
	// would misclassify an empty-output exec failure as "image not found".
	if _, err := exec.LookPath("docker"); err != nil {
		return nil, fmt.Errorf("docker not found — install Docker or use --sandbox direct for bare-metal execution")
	}

	// Check the image exists locally. A missing image produces a confusing
	// "pull access denied" error from docker run (it tries to pull from a
	// registry). This check also proves the Docker daemon is reachable (image
	// inspect requires a working daemon), so dockerPreflight is redundant on
	// the happy path. We keep dockerPreflight as a fallback to produce a
	// clearer error message when inspect fails with a daemon-level error.
	err := checkDockerImage(image)
	if err != nil && isImageNotFound(err) && buildinfo.SandboxImage != "" && image == buildinfo.SandboxImage {
		// First run of a release binary: the digest-pinned sandbox image it
		// shipped with is not local yet. Packages never download anything at
		// install time, so wakil pulls it here, once, on first use.
		if pErr := pullPinnedImage(image); pErr != nil {
			return nil, pErr
		}
		err = checkDockerImage(image)
	}
	if err != nil {
		// If the failure looks like a daemon problem (not just "image not
		// found"), run dockerPreflight for a clearer error message.
		if !isImageNotFound(err) {
			if pErr := dockerPreflight(); pErr != nil {
				return nil, pErr // preflight has better daemon/permission messages
			}
		}
		return nil, err
	}

	name := "wakil-session-" + fmt.Sprint(os.Getpid()) + "-" + randSuffix(6)
	var sessionTmpHost string
	// The container name embeds os.Getpid() + 6 random hex chars, so a name
	// collision with a prior run is essentially impossible. The previous
	// pre-create `docker rm -f` was dropped: it failed with "No such container"
	// on virtually every run (wasted CLI round-trip). If a stale container
	// truly existed, docker run --name would fail immediately with a
	// name-conflict error that surfaces clearly.

	// io_uring: if enabled, materialize the custom seccomp profile to a temp
	// file and set IOUringProfilePath so dockerHardeningArgs emits it. Docker
	// CLI reads and inlines the profile at container-create time (verified via
	// docker inspect — the full JSON blob appears in HostConfig.SecurityOpt).
	// The temp file is stored on DockerExecutor and cleaned up in Close().
	// allow_userns uses the same mechanism with a variant profile (namespace
	// and mount syscalls allowed for the unprivileged uid) — never
	// seccomp=unconfined.
	if profile, err := buildSeccompProfile(opts.DockerIOUring, opts.DockerAllowUserns); err != nil {
		return nil, err
	} else if profile != nil {
		tf, err := os.CreateTemp("", "wakil-seccomp-*.json")
		if err != nil {
			return nil, fmt.Errorf("sandbox seccomp: failed to create profile temp file: %w", err)
		}
		if _, err := tf.Write(profile); err != nil {
			_ = tf.Close()
			_ = os.Remove(tf.Name())
			return nil, fmt.Errorf("sandbox seccomp: failed to write profile: %w", err)
		}
		if err := tf.Close(); err != nil {
			_ = os.Remove(tf.Name())
			return nil, fmt.Errorf("sandbox seccomp: failed to close profile: %w", err)
		}
		opts.IOUringProfilePath = tf.Name()
		if opts.DockerIOUring {
			fmt.Fprintf(os.Stderr, "warning: docker_io_uring: io_uring enabled in sandbox seccomp profile — increases host-kernel attack surface\n")
		}
	}

	// cleanupProfile removes the seccomp profile temp file on constructor
	// failure. On success, the path is transferred to DockerExecutor (which
	// owns cleanup via Close()), and the closure is nilled.
	var cleanupProfile func()
	if opts.IOUringProfilePath != "" {
		path := opts.IOUringProfilePath
		cleanupProfile = func() { _ = os.Remove(path) }
	}
	cleanupTmp := func() {
		if sessionTmpHost != "" {
			_ = os.RemoveAll(sessionTmpHost)
		}
	}

	args := []string{"run", "-d", "--name", name, "-w", workdir}
	args = append(args, dockerHardeningArgs(opts)...)
	if hostMount != "" {
		if err := os.MkdirAll(hostMount, 0o755); err != nil {
			if cleanupProfile != nil {
				cleanupProfile()
			}
			cleanupTmp()
			return nil, fmt.Errorf("creating host workdir %s: %w", hostMount, err)
		}
		args = append(args, "-v", hostMount+":"+workdir+":z")
	}
	if dockerSock {
		args = append(args, "-v", dockerSocketPath+":"+dockerSocketPath)
		// --user (below) drops supplementary groups, so the in-container
		// user loses the host docker-group membership that made the socket
		// accessible. Re-grant the socket's owning group explicitly.
		if gid, ok := fileGid(dockerSocketPath); ok {
			args = append(args, "--group-add", fmt.Sprint(gid))
		}
	}
	// SSH commit signing: mount the host agent socket at a fixed neutral path
	// and inject git config via GIT_CONFIG_* env ("command" scope). The
	// private key never enters the container — signatures are requested
	// through the agent socket. See internal/exec/signing.go.
	args = append(args, signingEnv(opts.Signing)...)

	// kvr staging mount + env vars. The staging mount is host-side at
	// opts.StagingMount, in-container at /run/kvr-staging. Both the UDS
	// socket and the snapshot file live on this mount so the host-side
	// Go client can reach the socket and the snapshot persists across
	// container restarts.
	kvrEnabled := opts.KVREnabled && opts.StagingMount != ""
	const stagingContainerPath = "/run/kvr-staging"
	if kvrEnabled {
		if err := os.MkdirAll(opts.StagingMount, 0o700); err != nil {
			if cleanupProfile != nil {
				cleanupProfile()
			}
			cleanupTmp()
			return nil, fmt.Errorf("creating staging dir %s: %w", opts.StagingMount, err)
		}
		args = append(args, "-v", opts.StagingMount+":"+stagingContainerPath+":z")
		args = append(args,
			"-e", "KVR_SOCKET_PATH="+stagingContainerPath+"/kvr.sock",
			"-e", "KVR_SNAPSHOT_PATH="+stagingContainerPath+"/staging.kvr",
			"-e", "KVR_SNAPSHOT_ON_SHUTDOWN=true",
			"-e", fmt.Sprintf("KVR_MAX_ENTRIES=%d", opts.KVRMaxEntries),
			"-e", fmt.Sprintf("KVR_SWEEP_INTERVAL_SECS=%d", opts.KVRSweepIntervalSecs),
			"-e", fmt.Sprintf("KVR_SNAPSHOT_INTERVAL_SECS=%d", opts.KVRSnapshotIntervalSecs),
		)
	}

	// Run as the current host user so files written to the mounted workspace
	// are owned correctly. A persistent directory on the host serves as HOME
	// so Go/Cargo module caches survive across sessions.
	//
	// H3: sandbox-home persistence hole. The bind mount makes go/bin and
	// .cargo/bin persistent and PATH-first, so a shim dropped there in one
	// session shadows system binaries in every future session and project.
	// Fix: tmpfs overlay on those two executable dirs — they become ephemeral
	// (container-lifetime), while cache dirs (go/pkg/mod, .cargo/registry)
	// persist via the bind mount. A shim installed in session A does not
	// survive into session B.
	if uid := os.Getuid(); uid > 0 {
		if hostHome, err := os.UserHomeDir(); err == nil {
			sandboxHome := filepath.Join(hostHome, ".wakil", "sandbox-home")
			if os.MkdirAll(sandboxHome, 0o700) == nil {
				// F14: per-session TMPDIR subdirectory under sandbox-home/tmp/.
				// Each session gets its own dir so temp files do not leak
				// across sessions. The container path is /home/user/tmp/<id>;
				// the host path is sandboxHome/tmp/<id> (cleaned up in Close).
				// On failure the container /tmp tmpfs remains the fallback.
				sessionID := randSuffix(6)
				hostTmpDir := filepath.Join(sandboxHome, "tmp", sessionID)
				tmpDir := ""
				if os.MkdirAll(hostTmpDir, 0o700) == nil {
					tmpDir = "/home/user/tmp/" + sessionID
					sessionTmpHost = hostTmpDir
				}
				args = append(args, sandboxHomeArgs(sandboxHome, uid, os.Getgid(), tmpDir)...)
			}
		}
	}

	// Container command: when kvr is enabled, use the entrypoint script
	// (which starts kvr-server in the background, then runs the main command
	// and traps SIGTERM for graceful kvr shutdown). Otherwise, use the
	// plain "sleep infinity" as before.
	if kvrEnabled {
		args = append(args, image, "/usr/local/bin/wakil-entrypoint.sh", "sleep", "infinity")
	} else {
		args = append(args, image, "sleep", "infinity")
	}

	startTimeout := opts.DockerStartTimeout
	if startTimeout <= 0 {
		startTimeout = 120
	}
	out, timedOut, err := dockerCmd(time.Duration(startTimeout)*time.Second, args...)
	if timedOut || err != nil {
		if timedOut {
			// The container may or may not have been created — attempt
			// cleanup with the generated name so the user is not left
			// with a zombie container.
			_, rmErr := dockerCmdRun(15*time.Second, "rm", "-f", name)
			if cleanupProfile != nil {
				cleanupProfile()
			}
			cleanupTmp()
			if rmErr != nil {
				return nil, fmt.Errorf("%w (container name: %s — manual cleanup: docker rm -f %s)", err, name, name)
			}
			return nil, err
		}
		if cleanupProfile != nil {
			cleanupProfile()
		}
		cleanupTmp()
		msg := strings.TrimSpace(out)
		if msg == "" {
			return nil, fmt.Errorf("docker run failed: %w", err)
		}
		return nil, fmt.Errorf("docker run failed: %s: %w", msg, err)
	}
	d := &DockerExecutor{
		container: name, image: image, workspaceRoot: workdir, hostMount: hostMount,
		dockerSock: dockerSock, signing: opts.Signing.Enabled, generation: 1,
		stagingMount: opts.StagingMount, iouring: opts.DockerIOUring,
		seccompProfilePath: opts.IOUringProfilePath,
		stopTimeoutSec:     opts.DockerStopTimeout,
		sessionTmpDir:      sessionTmpHost,
	}

	// Container health check: docker run -d returns success even if the
	// container exits immediately (entrypoint not found, binary crash). If
	// the container has already exited, surface the logs and return an error
	// — every subsequent command would fail against a dead container.
	if exited, logs := checkContainerExited(name); exited {
		if _, rmErr := dockerCmdRun(15*time.Second, "rm", "-f", name); rmErr != nil {
			log.Printf("docker rm -f %s (after early exit): %v", name, rmErr)
		}
		if cleanupProfile != nil {
			cleanupProfile()
		}
		cleanupTmp()
		return nil, fmt.Errorf("container exited immediately after startup. Logs:\n%s", logs)
	}
	// cleanupProfile ownership has been transferred: either it was called in
	// the early-exit path above, or the container is alive and DockerExecutor.Close()
	// will call it. No assignment needed here — the variable is not read again.

	if hostMount == "" {
		// Docker auto-creates the -w workdir at container start even under
		// --read-only, so this mkdir is a safety net that detects a missing
		// workdir. It can't remediate (rootfs is read-only), but the warning
		// surfaces the problem early — every subsequent command would fail
		// with a cd error anyway.
		mkdirCtx, mkdirCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer mkdirCancel()
		out, err := d.execCtx(mkdirCtx, false, "sh", "-c", "mkdir -p "+shQuote(workdir))
		if err != nil {
			fmt.Fprintf(os.Stderr, "warning: mkdir workdir %s: %s: %v\n", workdir, strings.TrimSpace(out), err)
		}
	}

	// ensurePasswdEntry runs before the parallel block. The /etc tmpfs is
	// size-limited (1 MiB); running passwd concurrently with restoreEtcBackups
	// could convert a benign ENOSPC ordering (restore fails → warning) into a
	// nondeterministic fatal (passwd fails → teardown under signing). Keeping
	// passwd sequential preserves the existing failure semantics.
	if uid := os.Getuid(); uid > 0 {
		if err := ensurePasswdEntry(name, uid, os.Getgid()); err != nil {
			if opts.Signing.Enabled {
				if _, rmErr := dockerCmdRun(15*time.Second, "rm", "-f", name); rmErr != nil {
					log.Printf("docker rm -f %s (passwd setup fail): %v", name, rmErr)
				}
				if cleanupProfile != nil {
					cleanupProfile()
				}
				cleanupTmp()
				return nil, fmt.Errorf("passwd entry setup for signing: %w", err)
			}
			fmt.Fprintf(os.Stderr, "warning: %v\n", err)
		}
	}

	// Parallelize the remaining independent startup probes. Each goroutine
	// writes only its own result variable; warnings are printed by the parent
	// in a fixed order after wg.Wait() to keep output deterministic.
	//
	// Goroutine A: restoreEtcBackups — docker exec -u 0, writes /etc/ssl/certs,
	//   /etc/chromium.d, /etc/alternatives. Independent of passwd (already done)
	//   and of ensureDockerCLI (which uses docker cp from the host, not TLS).
	// Goroutine B: ensureDockerCLI → checkInContainerDockerSocket (chained:
	//   the socket check runs `docker info` inside the container and needs the
	//   docker binary that ensureDockerCLI installs). The socket check runs
	//   even if ensureDockerCLI fails — it may still succeed if docker was
	//   pre-installed in the image.
	// Goroutine C: waitForKVR — host-side UDS socket ping (not a docker exec).
	//   Overlapping the kvr polling window with the exec calls is the primary
	//   latency win. Note: kvr's 5s window now starts from container start
	//   rather than after exec calls complete — a narrow edge case where the
	//   server takes 5–5.2s to bind could flip from success to timeout.
	const kvrTimeout = 5 * time.Second

	var (
		restoreErr     error
		dockerCLIErr   error
		dockerSockWarn string
		kvrErr         error
		kvrLogs        string
	)
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		restoreErr = restoreEtcBackups(name)
	}()

	if dockerSock {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dockerCLIErr = ensureDockerCLI(name)
			// checkInContainerDockerSocket runs regardless of ensureDockerCLI
			// failure — the docker binary may already be present in the image.
			dockerSockWarn = checkInContainerDockerSocket(name)
		}()
	}

	if kvrEnabled {
		wg.Add(1)
		go func() {
			defer wg.Done()
			kvrErr = waitForKVR(filepath.Join(opts.StagingMount, "kvr.sock"), kvrTimeout)
			if kvrErr != nil {
				// Fetch container logs inside the goroutine to help diagnose
				// why kvr-server didn't start — the entrypoint.sh has no error
				// checking, so a crash is only visible in docker logs.
				kvrLogs = getContainerLogs(name, 20)
			}
		}()
	}

	wg.Wait()

	// Process results in fixed order for deterministic warning output.
	if restoreErr != nil {
		fmt.Fprintf(os.Stderr, "warning: %v\n", restoreErr)
	}
	if dockerSock {
		if dockerCLIErr != nil {
			fmt.Fprintf(os.Stderr, "warning: %v (docker socket mounted but CLI unavailable)\n", dockerCLIErr)
		}
		// Check that the in-container docker CLI can actually reach the host
		// daemon via the bind-mounted socket. On SELinux-Enforcing hosts, the
		// socket connectto may be denied by MAC policy (container_t →
		// container_runtime_t) even though DAC (group-add) is correct. This
		// surfaces the denial as an actionable warning instead of a silent
		// failure when the agent first tries to use docker.
		if dockerSockWarn != "" {
			fmt.Fprintf(os.Stderr, "warning: %s\n", dockerSockWarn)
		}
	}

	// Host-side kvr readiness check: PING the UDS socket. On success, wire
	// the socket path. On failure, warn and continue (kvr is an enhancement,
	// not a hard dependency — staging tools report "staging unavailable").
	if kvrEnabled {
		d.kvrSocket = filepath.Join(opts.StagingMount, "kvr.sock")
		if kvrErr != nil {
			msg := fmt.Sprintf("kvr: staging store not ready after %s — staging tools disabled. KVR requires the wakil Docker image with entrypoint.sh and kvr-server. Set kvr_disabled:true or sandbox.backend:\"direct\" if running outside Docker. Error: %v", kvrTimeout, kvrErr)
			if kvrLogs != "" {
				msg += "\nContainer logs (last 20 lines):\n" + kvrLogs
			}
			fmt.Fprintf(os.Stderr, "%s\n", msg)
			d.kvrSocket = ""
			d.kvrAvailable = false
		} else {
			d.kvrAvailable = true
		}
	}

	return d, nil
}

// checkContainerExited checks whether the container has already exited (which
// docker run -d does NOT report as an error). If it has exited, returns true
// and the container's logs (up to 2KB) to help diagnose why. The container may
// exit immediately if the entrypoint script is missing, kvr-server crashes, or
// the image is broken.
func checkContainerExited(name string) (exited bool, logs string) {
	out, _, err := dockerCmd(10*time.Second, "inspect",
		"--format", "{{.State.Status}}", name)
	if err != nil {
		return false, "" // inspect failed — can't determine state, proceed
	}
	status := strings.TrimSpace(out)
	if status != "exited" && status != "dead" {
		return false, ""
	}
	// Container has exited — fetch logs to help diagnose.
	logOut, _, _ := dockerCmd(10*time.Second, "logs", "--tail", "20", name)
	return true, strings.TrimSpace(logOut)
}

// getContainerLogs returns the last `lines` lines from the container's stdout/
// stderr. Used for diagnostics when kvr-server or other container processes
// fail to start.
func getContainerLogs(name string, lines int) string {
	out, _, err := dockerCmd(10*time.Second, "logs", "--tail", fmt.Sprint(lines), name)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// ensurePasswdEntry appends an /etc/passwd entry for the mapped host uid if
// none exists. Images have no user for arbitrary --user uids; tools that
// resolve the current user (ssh-keygen -Y sign, whoami, git commit signing)
// fail with "No user exists for uid N" otherwise. Runs as root via docker
// exec -u 0. Returns an error if the docker exec fails so the caller can
// decide whether it's fatal (signing enabled) or a warning.
func ensurePasswdEntry(container string, uid, gid int) error {
	script := fmt.Sprintf(
		"getent passwd %d >/dev/null 2>&1 || echo 'user:x:%d:%d:sandbox user:/home/user:/bin/sh' >> /etc/passwd",
		uid, uid, gid)
	out, _, err := dockerCmd(10*time.Second, "exec", "-u", "0", container, "sh", "-c", script)
	if err != nil {
		return fmt.Errorf("ensurePasswdEntry: %s: %w", strings.TrimSpace(out), err)
	}
	return nil
}

// restoreEtcBackups restores files that the --tmpfs=/etc mount
// (dockerHardeningArgs) wipes when it replaces the entire directory with an
// empty filesystem. The tmpfs is needed for a writable /etc/passwd (see
// ensurePasswdEntry), but it also silently erases everything apt installed
// under /etc at image-build time:
//
//   - /etc/ssl/certs/ca-certificates.crt: every TLS client in the container
//     (curl, git, the headless browser) fails certificate verification
//     post-start — curl reports "error setting certificate file" (exit 77),
//     chromedp reports "context canceled" on navigation.
//   - /etc/chromium.d/*: the chromium launcher script sources every file in
//     this directory; on an empty tmpfs the glob doesn't expand and the
//     literal string is passed to `.` (source), which fails and aborts the
//     launcher before Chromium even starts.
//   - /etc/alternatives/*: Debian manages compiler/utility symlinks
//     (/usr/bin/cc, /usr/bin/c++, /usr/bin/awk, c89, c99) via
//     /usr/bin/<name> -> /etc/alternatives/<name> -> real binary. On an
//     empty tmpfs these all dangle, breaking cc/c++/awk and any build
//     system (cargo, node-gyp, configure) that defaults to cc. cp -a
//     preserves the symlinks (plain cp would dereference and copy the
//     multi-megabyte binaries into the 1m tmpfs).
//
// The Dockerfile backs up all three to /usr/local/share/wakil-etc-backup
// (outside /etc, so they survive the tmpfs mount) at build time. This
// function copies them back into the fresh tmpfs after the container starts.
// Runs as root via docker exec -u 0. Returns an error if docker exec fails
// or if any copy step fails (the script uses set -e for partial-failure
// detection). A missing backup directory is a silent no-op (custom images
// without this Dockerfile) — the if-guards prevent set -e from aborting.
func restoreEtcBackups(container string) error {
	script := "set -e; " +
		"if [ -f /usr/local/share/wakil-etc-backup/ssl-certs/ca-certificates.crt ]; then " +
		"  mkdir -p /etc/ssl/certs && " +
		"  cp /usr/local/share/wakil-etc-backup/ssl-certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt; " +
		"fi; " +
		"if [ -d /usr/local/share/wakil-etc-backup/chromium.d ]; then " +
		"  mkdir -p /etc/chromium.d && " +
		"  cp -a /usr/local/share/wakil-etc-backup/chromium.d/. /etc/chromium.d/; " +
		"fi; " +
		"if [ -d /usr/local/share/wakil-etc-backup/alternatives ]; then " +
		"  mkdir -p /etc/alternatives && " +
		"  cp -a /usr/local/share/wakil-etc-backup/alternatives/. /etc/alternatives/; " +
		"fi"
	out, _, err := dockerCmd(10*time.Second, "exec", "-u", "0", container, "sh", "-c", script)
	if err != nil {
		return fmt.Errorf("restoreEtcBackups: %s: %w", strings.TrimSpace(out), err)
	}
	return nil
}

// ensureDockerCLI is a fallback for images that don't ship a docker binary:
// it copies the host docker binary into the container. The wakil-dev image
// (Dockerfile) ships docker-cli from the official Docker apt repo, so this is
// normally a no-op — it exists so older or custom images without a baked-in
// CLI still get a working `docker` when the socket is mounted. Copying from
// the host is instant, needs no network, and is version-matched to the
// running daemon. Returns an error if the docker cp fails; the caller logs
// a warning (docker CLI is a convenience, not a hard dependency — the socket
// mount itself succeeds regardless).
//
// Note: the container rootfs is --read-only, so docker cp to /usr/local/bin
// may fail on images where /usr/local/bin is not on a writable layer. The
// wakil-dev image has docker-cli pre-installed from apt, so this fallback
// path is rarely exercised and the warning is the right response.
func ensureDockerCLI(container string) error {
	hostBin, err := exec.LookPath("docker")
	if err != nil {
		return fmt.Errorf("ensureDockerCLI: host docker binary not found: %w", err)
	}
	// Check if the container already has a docker binary. On exec failure the
	// output won't be "yes", so we fall through to docker cp below — the
	// error from the existence check itself is intentionally ignored because
	// the fall-through path handles it.
	out, _, _ := dockerCmd(10*time.Second, "exec", container, "sh", "-c",
		"command -v docker >/dev/null 2>&1 && echo yes")
	if strings.TrimSpace(out) == "yes" {
		return nil
	}
	out, _, err = dockerCmd(10*time.Second, "cp", hostBin, container+":/usr/local/bin/docker")
	if err != nil {
		return fmt.Errorf("ensureDockerCLI: docker cp: %s: %w", strings.TrimSpace(out), err)
	}
	return nil
}

// checkInContainerDockerSocket verifies that the in-container docker CLI can
// reach the host daemon through the bind-mounted /var/run/docker.sock. On
// SELinux-Enforcing hosts, this connection may be denied by MAC policy
// (container_t → container_runtime_t connectto) even though DAC permissions
// (group-add) are correct. When that happens, this function returns the
// specific, actionable SELinux guidance. On non-SELinux hosts, a permission
// denial here is unexpected (group-add should have handled it), so the generic
// docker-group message is returned instead. Returns an empty string when the
// socket is reachable (no problem to report).
func checkInContainerDockerSocket(container string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", dockerExecArgv(container, false, true,
		[]string{"docker", "info"})...).CombinedOutput()
	if err == nil {
		return "" // socket reachable, no problem
	}
	msg := strings.TrimSpace(string(out))
	if !strings.Contains(msg, "permission denied") && !strings.Contains(msg, "Permission denied") {
		// Not a permission denial — could be daemon not running, socket missing, etc.
		// Don't emit a SELinux hint for unrelated failures.
		return ""
	}
	hint := selinuxDockerSocketHint()
	if hint == "" {
		// Non-SELinux host: permission denied is unexpected after group-add.
		// Fall back to the standard group-membership guidance.
		return "in-container docker socket access denied — " +
			"add your user to the docker group (sudo usermod -aG docker $USER) " +
			"or use --sandbox direct"
	}
	return "in-container docker socket access denied — " + hint
}

// call is cancelled when ctx is. All DockerExecutor methods that shell into
// the container go through this helper.
func (d *DockerExecutor) execCtx(ctx context.Context, interactive bool, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", dockerExecArgv(d.container, interactive, true, args)...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// execUser is execCtx for commands that carry the MODEL's own command (the
// background start): same plumbing, but the container's/user's locale is left
// alone — only helpers Wakil parses run under LC_ALL=C.
func (d *DockerExecutor) execUser(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", dockerExecArgv(d.container, false, false, args)...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// dockerExecArgv builds the `docker exec` argv. helper=true pins LC_ALL=C and
// LANG=C for the exec: executors match and parse the text of helper commands
// (cat/stat/readlink/ls/...), which must not depend on the user's locale
// (a German "Datei oder Verzeichnis nicht gefunden" is not "No such file").
func dockerExecArgv(container string, interactive, helper bool, args []string) []string {
	argv := []string{"exec"}
	if interactive {
		argv = append(argv, "-i")
	}
	if helper {
		argv = append(argv, "-e", "LC_ALL=C", "-e", "LANG=C")
	}
	argv = append(argv, container)
	return append(argv, args...)
}

// SandboxTmpReadable reports that /tmp is the container's own tmpfs.
func (d *DockerExecutor) SandboxTmpReadable() bool { return true }

func (d *DockerExecutor) RunShell(ctx context.Context, command string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", "exec", d.container, "sh", "-c", runFromRoot(d.workspaceRoot, command))
	// H4: host-side bounded capture — a chatty command can no longer buffer
	// unbounded output in agent memory. Tail-keeping: the last ShellCap bytes
	// are retained; the child always drains (no pipe deadlock); exit error
	// semantics unchanged. ErrWaitDelay (grandchild outliving the leader)
	// surfaces as success with the captured tail — the command itself exited.
	out, omitted, err := runShellCapped(cmd, capOr(d.ShellOutputCap))
	return shellResult(out, omitted, ctx.Err() != nil && err != nil), err
}

// capOr returns v if positive, else the default shell output cap.
func capOr(v int64) int64 {
	if v > 0 {
		return v
	}
	return DefaultShellOutputCap
}

func (d *DockerExecutor) ReadFile(ctx context.Context, path string) (string, error) {
	// cd into workspaceRoot first so relative paths resolve from the project root.
	out, err := d.execCtx(ctx, false, "sh", "-c", "cd "+shQuote(d.workspaceRoot)+` && cat -- "$1"`, "sh", path)
	if err != nil {
		msg := strings.TrimSpace(out)
		if isShellNotFound(msg) || d.entryMissing(ctx, d.workspaceRoot, path) {
			return "", fmt.Errorf("%w: %s", ErrFileNotFound, path)
		}
		return "", fmt.Errorf("%s", msg)
	}
	return out, nil
}

// ReadFileBounded reads at most maxBytes bytes from the start of the file.
// The cap is enforced on the HOST side of the pipe (bounded buffer), not just
// in the container: the container `head -c` is an optimization; even if the
// container ignored it, host-side capture cannot exceed the cap. Error
// semantics mirror ReadFile (isShellNotFound → ErrFileNotFound; directory
// reads surface "Is a directory").
func (d *DockerExecutor) ReadFileBounded(ctx context.Context, path string, maxBytes int64) (string, bool, error) {
	if maxBytes <= 0 {
		return "", false, fmt.Errorf("ReadFileBounded: maxBytes must be > 0, got %d", maxBytes)
	}
	out, err := d.execCtx(ctx, false, "sh", "-c",
		fmt.Sprintf("cd %s && head -c %d -- \"$1\"", shQuote(d.workspaceRoot), maxBytes+1), "sh", path)
	if err != nil {
		msg := strings.TrimSpace(out)
		if isShellNotFound(msg) || d.entryMissing(ctx, d.workspaceRoot, path) {
			return "", false, fmt.Errorf("%w: %s", ErrFileNotFound, path)
		}
		return "", false, fmt.Errorf("%s", msg)
	}
	truncated := int64(len(out)) > maxBytes
	if truncated {
		out = truncateInvalidUTF8Suffix(out[:maxBytes])
	}
	return out, truncated, nil
}

func (d *DockerExecutor) StatFile(ctx context.Context, path string) (int64, error) {
	out, err := d.execCtx(ctx, false, "sh", "-c", "cd "+shQuote(d.workspaceRoot)+` && stat -c %s -- "$1"`, "sh", path)
	if err != nil {
		msg := strings.TrimSpace(out)
		if isShellNotFound(msg) || d.entryMissing(ctx, d.workspaceRoot, path) {
			return 0, fmt.Errorf("%w: %s", ErrFileNotFound, path)
		}
		if msg != "" {
			return 0, fmt.Errorf("%s", msg)
		}
		return 0, err
	}
	var size int64
	if _, scanErr := fmt.Sscan(strings.TrimSpace(out), &size); scanErr != nil {
		return 0, fmt.Errorf("unexpected stat output: %q", strings.TrimSpace(out))
	}
	return size, nil
}

func (d *DockerExecutor) ListDir(ctx context.Context, path string) (string, error) {
	if path == "" {
		path = "."
	}
	// ls -Ap: all entries except . and .., with a trailing / on directories.
	out, err := d.execCtx(ctx, false, "sh", "-c", "cd "+shQuote(d.workspaceRoot)+` && ls -Ap -- "$1"`, "sh", path)
	if err != nil {
		return "", fmt.Errorf("%s", strings.TrimSpace(out))
	}
	return out, nil
}

func (d *DockerExecutor) WriteFile(ctx context.Context, path, content string) (string, error) {
	if err := guardWrite(d.workspaceRoot, path); err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, "docker", "exec", "-i", d.container, "sh", "-c",
		"cd "+shQuote(d.workspaceRoot)+` && mkdir -p "$(dirname -- "$1")" && cat > "$1"`, "sh", path)
	cmd.Stdin = strings.NewReader(content)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s: %w", strings.TrimSpace(string(out)), err)
	}
	return fmt.Sprintf("wrote %d bytes to %s", len(content), path), nil
}

// WriteFileBytes writes raw bytes to a file inside the container via stdin pipe.
// Binary-safe: the bytes are streamed through docker exec -i, not interpolated
// into a shell command. Creates parent directories.
func (d *DockerExecutor) WriteFileBytes(ctx context.Context, path string, content []byte) (string, error) {
	if err := guardWrite(d.workspaceRoot, path); err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, "docker", "exec", "-i", d.container, "sh", "-c",
		"cd "+shQuote(d.workspaceRoot)+` && mkdir -p "$(dirname -- "$1")" && cat > "$1"`, "sh", path)
	cmd.Stdin = bytes.NewReader(content)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s: %w", strings.TrimSpace(string(out)), err)
	}
	return fmt.Sprintf("wrote %d bytes to %s", len(content), path), nil
}

func (d *DockerExecutor) Cwd() string           { return d.workspaceRoot }
func (d *DockerExecutor) WorkspaceRoot() string { return d.workspaceRoot }
func (d *DockerExecutor) Generation() int       { return d.generation }
func (d *DockerExecutor) KVRSocketPath() string { return d.kvrSocket }
func (d *DockerExecutor) KVRAvailable() bool    { return d.kvrAvailable }
func (d *DockerExecutor) ContainerName() string { return d.container }

// SigningEnforced reports whether the docker executor carries SSH signing
// (F6). When true, the agent's shell and git tool paths refuse commands that
// would disable or bypass signing.
func (d *DockerExecutor) SigningEnforced() bool { return d.signing }

// stopTimeout returns the per-command teardown deadline in seconds (H5).
// Enforces a minimum of 15s — the docker stop -t 10 grace period needs the
// host-side deadline to exceed it, otherwise the CLI is killed before kvr
// finishes its snapshot.
func (d *DockerExecutor) stopTimeout() int {
	if d.stopTimeoutSec >= 15 {
		return d.stopTimeoutSec
	}
	return 30
}
func (d *DockerExecutor) Describe() string {
	sock := ""
	if d.dockerSock {
		sock = " +docker"
	}
	if d.signing {
		sock += " +sign"
	}
	if d.kvrAvailable {
		sock += " +kvr"
	} else if d.stagingMount != "" {
		sock += " +kvr(off)"
	}
	if d.seccompProfilePath != "" {
		sock += " +iouring"
	}
	if d.hostMount != "" {
		return fmt.Sprintf("docker[%s → %s]%s", d.image, d.hostMount, sock)
	}
	return fmt.Sprintf("docker[%s]%s", d.image, sock)
}
func (d *DockerExecutor) Close() error {
	// Graceful teardown: docker stop sends SIGTERM to PID 1 (the entrypoint),
	// which traps it and signals kvr-server for shutdown (snapshot save).
	// -t 10 gives kvr up to 10s to finish the snapshot before SIGKILL.
	// Always run stop (even if kvr readiness failed) because the entrypoint
	// may have started kvr-server regardless — the graceful window is a
	// ceiling, docker stop returns when PID 1 exits. If stop fails (e.g.
	// container already exited), the kvr graceful snapshot window is lost,
	// but rm -f below is still attempted to clean up the container.
	//
	// H5: Each teardown command gets its own bounded context — a slow stop
	// cannot starve rm (fresh deadline per command). The host-side deadline
	// must exceed the docker stop -t grace (10s) so the CLI is not killed
	// before the graceful window expires. Default 30s = 10s grace + 20s slack.
	stopTimeout := time.Duration(d.stopTimeout()) * time.Second
	if _, err := dockerCmdRun(stopTimeout, "stop", "-t", "10", d.container); err != nil {
		log.Printf("docker stop %s (Close): %v", d.container, err)
	}
	rmTimeout := time.Duration(d.stopTimeout()) * time.Second
	_, rmErr := dockerCmdRun(rmTimeout, "rm", "-f", d.container)
	// Clean up the seccomp profile temp file if one was created.
	if d.seccompProfilePath != "" {
		_ = os.Remove(d.seccompProfilePath)
	}
	// F14: remove the per-session TMPDIR subdirectory so temp files from
	// this session do not persist for the next one.
	if d.sessionTmpDir != "" {
		_ = os.RemoveAll(d.sessionTmpDir)
	}
	if rmErr != nil {
		return fmt.Errorf("docker rm -f %s (Close): %w (manual cleanup: docker rm -f %s)", d.container, rmErr, d.container)
	}
	return nil
}

// StartInteractive spawns a long-running process inside the container with
// stdin/stdout/stderr pipes for bidirectional JSON-RPC communication (e.g. gopls).
// The -i flag keeps stdin open. The caller owns the pipes.
//
// Shutdown contract (R1): the caller (Manager) must send the LSP shutdown
// request, await its response, send the exit notification, THEN close stdin.
// Closing stdin alone causes gopls to exit via the error path (noisy, non-zero
// exit). In docker mode, closing the host-side docker exec stdin may not
// reliably reap the in-container gopls child — the proper shutdown sequence
// is the reliable path. The spawn command should use 'exec gopls' so sh does
// not linger as a separate parent.
func (d *DockerExecutor) StartInteractive(_ context.Context, command string) (
	stdin io.WriteCloser, stdout io.ReadCloser, stderr io.ReadCloser, pid int, err error,
) {
	cmd := exec.Command("docker", "exec", "-i", d.container, "sh", "-c", command)
	stdin, err = cmd.StdinPipe()
	if err != nil {
		return nil, nil, nil, 0, fmt.Errorf("stdin pipe: %w", err)
	}
	stdout, err = cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return nil, nil, nil, 0, fmt.Errorf("stdout pipe: %w", err)
	}
	stderr, err = cmd.StderrPipe()
	if err != nil {
		stdin.Close()
		stdout.Close()
		return nil, nil, nil, 0, fmt.Errorf("stderr pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		stdin.Close()
		stdout.Close()
		stderr.Close()
		return nil, nil, nil, 0, fmt.Errorf("starting interactive process: %w", err)
	}
	// Reap the child when it exits so it doesn't become a zombie.
	safe.Go("docker/reaper:exec", func() { _ = cmd.Wait() })
	return stdin, stdout, stderr, cmd.Process.Pid, nil
}

// HostPathToURI translates a host filesystem path to a container-visible
// file:// URI for gopls. In docker mode this maps hostMount/<rel> →
// workspaceRoot/<rel>. The input may be relative (resolved against hostMount)
// or absolute (must be under hostMount).
// Returns an error if the path is not under hostMount (the leak guard: a host
// path sent to in-container gopls would silently return empty results).
func (d *DockerExecutor) HostPathToURI(hostPath string) (string, error) {
	// Resolve relative paths against hostMount (the host-side mount point).
	if !filepath.IsAbs(hostPath) {
		hostPath = filepath.Join(d.hostMount, hostPath)
	}
	rel, err := filepath.Rel(d.hostMount, hostPath)
	if err != nil {
		return "", fmt.Errorf("rel path: %w", err)
	}
	if strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("path %q is outside host mount %q — cannot translate to container URI", hostPath, d.hostMount)
	}
	containerPath := filepath.Join(d.workspaceRoot, rel)
	return pathToURI(containerPath), nil
}

// URIToHostPath translates a container-visible file:// URI back to a host
// filesystem path. URIs outside workspaceRoot (e.g. GOROOT paths) return
// an error — they have no host mapping.
func (d *DockerExecutor) URIToHostPath(uri string) (string, error) {
	containerPath, err := uriToPath(uri)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(d.workspaceRoot, containerPath)
	if err != nil {
		return "", fmt.Errorf("rel path: %w", err)
	}
	if strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("URI %q (container path %q) is outside workspace root %q — no host mapping (e.g. GOROOT path)", uri, containerPath, d.workspaceRoot)
	}
	return filepath.Join(d.hostMount, rel), nil
}

// ---------------- Direct executor (opt-in) ----------------

// DirectExecutor runs commands directly on the host. Still fully gated.
type DirectExecutor struct {
	userShell    userShellCache // bash-or-sh probe for user commands (T4)
	root         string         // project root; immutable; all commands and file ops start here
	sandboxTools string
	toolsOnce    sync.Once // guards the probe: executor is shared with concurrent subagents
	generation   int
	// ShellOutputCap bounds RunShell's retained combined output in host
	// memory (H4); <= 0 means DefaultShellOutputCap.
	ShellOutputCap int64
}

func NewDirectExecutor(workdir string) (*DirectExecutor, error) {
	if workdir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		workdir = wd
	}
	abs, err := filepath.Abs(workdir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, err
	}
	// Resolve the root once. ConfinePath compares the SYMLINK-RESOLVED
	// candidate against this root, so an unresolved root (e.g. ~/coding when
	// ~/coding -> ~/Coding) rejects every in-workspace path. Keep the resolved
	// form as the single containment root.
	root := abs
	if resolved, rerr := filepath.EvalSymlinks(abs); rerr == nil {
		root = resolved
	}
	return &DirectExecutor{root: root, generation: 1}, nil
}

// filterDirectShellEnv strips WAKIL_* and ILM_* host environment variables so
// host-side credentials and config knobs do not leak into DirectExecutor.RunShell
// child processes while preserving PATH, HOME, SSH_AUTH_SOCK, and toolchain vars.
func filterDirectShellEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if strings.HasPrefix(kv, "WAKIL_") || strings.HasPrefix(kv, "ILM_") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func (e *DirectExecutor) RunShell(ctx context.Context, command string) (string, error) {
	cmd := exec.CommandContext(ctx, "sh", "-c", runFromRoot(e.root, command))
	cmd.Env = filterDirectShellEnv(os.Environ())
	// The agent's command must not inherit Wakil's terminal. runShellCapped
	// sets Stdout/Stderr to the capture buffer (not os.Stdout), and Stdin is
	// left nil: with a nil Stdin, os/exec connects the child's stdin to
	// /dev/null, so a command the agent runs cannot read from the user's
	// terminal or write to the foreground session. (Part 4, item 5: this is
	// the unset-default guarantee — no field to set, so it cannot drift
	// between call sites; the StartInteractive pipe path sets StdinPipe
	// explicitly for the LSP case.)
	// Run the shell in its own process group and, on ctx cancellation, kill
	// the WHOLE group — not just `sh`. Without this a timed-out or cancelled
	// command's children (e.g. `sleep 600 &`, a hung test binary) survive
	// the cancel and keep running on the host. Descendants that escape the
	// group themselves (setsid/nohup daemonizing) are out of reach; that is
	// an accepted limitation. Docker mode is not covered here: killing the
	// host-side `docker exec` client does not reach in-container processes.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return cmd.Process.Kill()
		}
		return nil
	}
	// H4: host-side bounded capture (tail-keeping) — see DockerExecutor.RunShell.
	out, omitted, err := runShellCapped(cmd, capOr(e.ShellOutputCap))
	return shellResult(out, omitted, ctx.Err() != nil && err != nil), err
}

func (e *DirectExecutor) resolve(path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(e.root, path)
}

func (e *DirectExecutor) StatFile(_ context.Context, path string) (int64, error) {
	info, err := os.Stat(e.resolve(path))
	if err != nil {
		if os.IsNotExist(err) {
			return 0, fmt.Errorf("%w: %s", ErrFileNotFound, path)
		}
		return 0, err
	}
	return info.Size(), nil
}

func (e *DirectExecutor) ReadFile(_ context.Context, path string) (string, error) {
	b, err := os.ReadFile(e.resolve(path))
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("%w: %s", ErrFileNotFound, path)
		}
		return "", err
	}
	return string(b), nil
}

// ReadFileBounded reads at most maxBytes bytes from the start of the file.
// Allocation is bounded by maxBytes regardless of file size; truncated
// reports whether the file continued past the cap. Error semantics mirror
// ReadFile (ErrFileNotFound wrapping, EISDIR surfaces as "is a directory").
func (e *DirectExecutor) ReadFileBounded(_ context.Context, path string, maxBytes int64) (string, bool, error) {
	if maxBytes <= 0 {
		return "", false, fmt.Errorf("ReadFileBounded: maxBytes must be > 0, got %d", maxBytes)
	}
	f, err := os.Open(e.resolve(path))
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, fmt.Errorf("%w: %s", ErrFileNotFound, path)
		}
		return "", false, err
	}
	defer f.Close()
	buf := make([]byte, maxBytes+1) // +1 to detect continuation
	n, rerr := io.ReadFull(f, buf)
	if rerr != nil && rerr != io.ErrUnexpectedEOF && rerr != io.EOF {
		return "", false, rerr
	}
	truncated := int64(n) > maxBytes
	content := string(buf[:min(int64(n), maxBytes)])
	// Don't split a UTF-8 rune at the cut.
	content = truncateInvalidUTF8Suffix(content)
	return content, truncated, nil
}

// truncateInvalidUTF8Suffix drops an incomplete trailing rune (up to 3 bytes)
// so a byte-capped cut doesn't emit a broken sequence.
func truncateInvalidUTF8Suffix(s string) string {
	for i := 0; i < 3 && len(s) > 0; i++ {
		r, size := utf8.DecodeLastRuneInString(s)
		if r != utf8.RuneError || size > 1 {
			return s
		}
		s = s[:len(s)-1]
	}
	return s
}

func (e *DirectExecutor) ListDir(_ context.Context, path string) (string, error) {
	if path == "" {
		path = "."
	}
	entries, err := os.ReadDir(e.resolve(path))
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, en := range entries {
		name := en.Name()
		if en.IsDir() {
			name += "/"
		}
		b.WriteString(name)
		b.WriteByte('\n')
	}
	return b.String(), nil
}

func (e *DirectExecutor) WriteFile(_ context.Context, path, content string) (string, error) {
	full := e.resolve(path)
	if err := resolvedGuard(e.root, false, full); err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("wrote %d bytes to %s", len(content), path), nil
}

// WriteFileBytes writes raw bytes to a file on the host filesystem.
// Binary-safe: uses os.WriteFile directly, no string conversion.
func (e *DirectExecutor) WriteFileBytes(_ context.Context, path string, content []byte) (string, error) {
	full := e.resolve(path)
	if err := resolvedGuard(e.root, false, full); err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(full, content, 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("wrote %d bytes to %s", len(content), path), nil
}

func (e *DirectExecutor) Cwd() string           { return e.root }
func (e *DirectExecutor) WorkspaceRoot() string { return e.root }
func (e *DirectExecutor) Generation() int       { return e.generation }
func (e *DirectExecutor) KVRSocketPath() string { return "" }
func (e *DirectExecutor) KVRAvailable() bool    { return false }
func (e *DirectExecutor) ContainerName() string { return "" }
func (e *DirectExecutor) Describe() string      { return "direct[" + e.root + "]" }
func (e *DirectExecutor) Close() error          { return nil }

// StartInteractive spawns a long-running process on the host with stdin/stdout/
// stderr pipes for bidirectional JSON-RPC communication (e.g. gopls in direct mode).
// The caller owns the pipes and must close stdin to terminate the server.
func (e *DirectExecutor) StartInteractive(_ context.Context, command string) (
	stdin io.WriteCloser, stdout io.ReadCloser, stderr io.ReadCloser, pid int, err error,
) {
	cmd := exec.Command("sh", "-c", command)
	cmd.Dir = e.root
	stdin, err = cmd.StdinPipe()
	if err != nil {
		return nil, nil, nil, 0, fmt.Errorf("stdin pipe: %w", err)
	}
	stdout, err = cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return nil, nil, nil, 0, fmt.Errorf("stdout pipe: %w", err)
	}
	stderr, err = cmd.StderrPipe()
	if err != nil {
		stdin.Close()
		stdout.Close()
		return nil, nil, nil, 0, fmt.Errorf("stderr pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		stdin.Close()
		stdout.Close()
		stderr.Close()
		return nil, nil, nil, 0, fmt.Errorf("starting interactive process: %w", err)
	}
	safe.Go("docker/reaper:direct", func() { _ = cmd.Wait() })
	return stdin, stdout, stderr, cmd.Process.Pid, nil
}

// HostPathToURI in direct mode: identity (host path == LSP path).
// Resolves relative paths against the workspace root.
func (e *DirectExecutor) HostPathToURI(hostPath string) (string, error) {
	if !filepath.IsAbs(hostPath) {
		hostPath = filepath.Join(e.root, hostPath)
	}
	return pathToURI(hostPath), nil
}

// URIToHostPath in direct mode: identity.
func (e *DirectExecutor) URIToHostPath(uri string) (string, error) {
	return uriToPath(uri)
}

// pathToURI converts a filesystem path to a file:// URI with proper percent-encoding.
func pathToURI(path string) string {
	u := url.URL{Scheme: "file", Path: path}
	return u.String()
}

// uriToPath extracts the filesystem path from a file:// URI, decoding
// percent-encoding.
func uriToPath(uri string) (string, error) {
	u, err := url.Parse(uri)
	if err != nil {
		return "", fmt.Errorf("parsing URI %q: %w", uri, err)
	}
	if u.Scheme != "file" {
		return "", fmt.Errorf("not a file:// URI: %q", uri)
	}
	return u.Path, nil
}
