package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/treeol/wakil/internal/safe"
	"github.com/treeol/wakil/internal/sandbox"
)

// validateReadFileTailMaxBytes checks the maxBytes parameter for ReadFileTail
// implementations. Shared to avoid message drift across the three
// implementations (DirectExecutor, DockerExecutor, dockerWorktreeExecutor).
func validateReadFileTailMaxBytes(maxBytes int64) error {
	if maxBytes <= 0 {
		return fmt.Errorf("ReadFileTail: maxBytes must be > 0, got %d", maxBytes)
	}
	return nil
}

// ── A2: sandbox tool probe ────────────────────────────────────────────────────

var versionRe = regexp.MustCompile(`\d+\.\d+[\d.]*`)

// probeScriptFor returns the tool-probe script for the given backend label.
// When backend != "docker", docker probes are omitted: under hisn they
// trigger SELinux nosuid_transition denials, and under direct they probe the
// host's docker (not the sandbox's). The rest of the tool list is unchanged.
func probeScriptFor(backend string) string {
	const base = `_ver() {
  case "$1" in
    go) "$1" version 2>&1 | head -1 ;;
    %s
    *)  "$1" --version 2>&1 | head -1 ;;
  esac
}
for t in git curl jq make gcc python3 node npm go rustc%s; do
  if command -v "$t" > /dev/null 2>&1; then
    v=$(_ver "$t")
    echo "$t:$v"
  fi
done%s`

	dockerCase := `docker) "$1" version --format '{{.Client.Version}}' 2>&1 | head -1 ;;`
	dockerTool := " docker"
	dockerDaemon := `
if command -v docker > /dev/null 2>&1; then
  if docker info > /dev/null 2>&1; then echo "docker-daemon:up"; else echo "docker-daemon:down"; fi
fi`

	if backend != "docker" {
		dockerCase = ""
		dockerTool = ""
		dockerDaemon = ""
	}

	return fmt.Sprintf(base, dockerCase, dockerTool, dockerDaemon)
}

// probeTools runs the probe via the supplied runner and returns the formatted
// "Sandbox tools: …" line, or empty string on failure / all absent.
// backend is the sandbox backend label ("docker", "hisn", "direct"); when
// non-"docker", docker probes are skipped.
func probeTools(backend string, run func(string) string) string {
	out := strings.TrimSpace(run(probeScriptFor(backend)))
	if out == "" {
		return ""
	}

	order := []string{"git", "curl", "jq", "make", "gcc", "python3", "node", "npm", "go", "rustc"}
	if backend == "docker" {
		order = append(order, "docker")
	}
	versions := make(map[string]string, len(order))
	daemonDown := false

	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		idx := strings.Index(line, ":")
		if idx < 1 {
			continue
		}
		tool := strings.TrimSpace(line[:idx])
		rest := strings.TrimSpace(line[idx+1:])
		if tool == "docker-daemon" {
			// docker CLI present but daemon unreachable (socket not mounted
			// or daemon down) — report the CLI as unavailable.
			daemonDown = rest != "up"
			continue
		}
		m := versionRe.FindString(rest)
		if m != "" {
			versions[tool] = m
		} else {
			versions[tool] = "?" // present but version unparseable
		}
	}
	if daemonDown {
		delete(versions, "docker")
	}

	var present, absent []string
	for _, t := range order {
		if v, ok := versions[t]; ok {
			present = append(present, t+" "+v)
		} else {
			absent = append(absent, t)
		}
	}

	if len(present) == 0 {
		return ""
	}
	result := "Sandbox tools: " + strings.Join(present, ", ")
	if len(absent) > 0 {
		result += " — unavailable: " + strings.Join(absent, ", ")
	}
	return result
}

// SandboxTools is guarded by sync.Once: executors are shared with concurrent
// subagent workers, so the lazy probe cache must not be written racily.
func (d *DockerExecutor) SandboxTools() string {
	d.toolsOnce.Do(func() {
		d.sandboxTools = probeTools("docker", func(script string) string {
			out, _ := d.execCtx(context.Background(), false, "sh", "-c", script)
			return out
		})
	})
	return d.sandboxTools
}

func (e *DirectExecutor) SandboxTools() string {
	e.toolsOnce.Do(func() {
		e.sandboxTools = probeTools("direct", func(script string) string {
			cmd := exec.Command("sh", "-c", script)
			cmd.Env = append(os.Environ(), "LC_ALL=C", "LANG=C") // helper probe: parsed output
			out, _ := cmd.CombinedOutput()
			return string(out)
		})
	})
	return e.sandboxTools
}

// ── B1/B2: path confinement ───────────────────────────────────────────────────

// resolvePathError builds the error returned when readlink -f fails for path.
// readlink normally reports the cause on stdout (it is captured with 2>&1), but
// when it writes nothing the exit status alone used to produce a message ending
// in a dangling colon. Fall back to the exec error so the cause is never lost.
func resolvePathError(path, out string, err error) error {
	if cause := strings.TrimSpace(out); cause != "" {
		return fmt.Errorf("resolving path %q: %s", path, cause)
	}
	if err != nil {
		return fmt.Errorf("resolving path %q: %w", path, err)
	}
	return fmt.Errorf("resolving path %q: no output from readlink", path)
}

// isInsideWorkspace returns true if p equals root or is directly nested inside it.
func isInsideWorkspace(p, root string) bool {
	return sandbox.WithinLexical(root, p)
}

func (d *DockerExecutor) ConfinePath(ctx context.Context, path string) (string, error) {
	if !strings.HasPrefix(path, "/") {
		path = d.workspaceRoot + "/" + path
	}
	// readlink -f canonicalises the path and resolves symlinks. On GNU
	// coreutils only the LAST component may be missing; a path with a missing
	// parent fails (callers that create nested paths use the agent's
	// confineForCreate fallback).
	out, err := d.execCtx(ctx, false, "sh", "-c", "readlink -f "+shQuote(path)+" 2>&1")
	if err != nil {
		return "", resolvePathError(path, out, err)
	}
	canonical := strings.TrimSpace(out)
	if canonical == "" {
		return "", fmt.Errorf("could not resolve path %q", path)
	}
	if !isInsideWorkspace(canonical, d.workspaceRoot) {
		return "", fmt.Errorf("path %q (→ %s) is outside workspace %q — traversal not allowed", path, canonical, d.workspaceRoot)
	}
	return canonical, nil
}

// resolveExistingAncestor is the exec-layer wrapper over sandbox
// ResolveExistingAncestor: it keeps the exec-layer error wrapping
// ("resolving path %q") so no caller-visible error string changes.
func resolveExistingAncestor(path string) (string, error) {
	resolved, err := sandbox.ResolveExistingAncestor(path)
	if err != nil {
		return "", fmt.Errorf("resolving path %q: %w", path, err)
	}
	return resolved, nil
}

func (e *DirectExecutor) ConfinePath(_ context.Context, path string) (string, error) {
	if !filepath.IsAbs(path) {
		path = filepath.Join(e.root, path)
	}
	path = filepath.Clean(path)
	// Resolve symlinks for existing paths. For a non-existent path (write
	// target, move dst) resolve the deepest EXISTING ancestor and re-join the
	// missing tail — otherwise a symlinked parent directory (ws/link → /etc)
	// would pass the lexical check for ws/link/new/file.
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	} else if resolved, rerr := resolveExistingAncestor(path); rerr == nil {
		path = resolved
	} else {
		return "", rerr
	}
	if !isInsideWorkspace(path, e.root) {
		return "", fmt.Errorf("path %q is outside workspace %q — traversal not allowed", path, e.root)
	}
	return path, nil
}

// ── B1: delete ────────────────────────────────────────────────────────────────

// helperLocaleEnv is prepended to helper scripts run through a plain `sh -c`
// (backend executors, where the per-exec env map is the backend's allowlist,
// not ours): helper output/stderr is parsed, so it must not be localized.
const helperLocaleEnv = "export LC_ALL=C LANG=C; "

// entryMissingScript exits 1 iff path (relative to root, or absolute) has no
// directory entry; 2 if root itself cannot be entered; 0 if it exists. Decided
// by exit status only — no stderr text, so it holds under any locale.
func entryMissingScript(root string) string {
	return "cd " + shQuote(root) + ` 2>/dev/null || exit 2; [ -e "$1" ] || [ -L "$1" ]`
}

// entryMissing reports whether path provably does not exist, by the exit
// status of a test(1) probe — the locale-independent complement to
// isShellNotFound's text match, consulted only after a read already failed.
func (d *DockerExecutor) entryMissing(ctx context.Context, root, path string) bool {
	out, err := d.execCtx(ctx, false, "sh", "-c", entryMissingScript(root), "sh", path)
	var ee interface{ ExitCode() int }
	if err == nil || !errors.As(err, &ee) || ee.ExitCode() != 1 {
		return false
	}
	// `docker exec` itself also exits 1 when the container is gone ("Error
	// response from daemon: No such container") — that is a transport failure,
	// not a missing file. Only the probe's own exit (no daemon/CLI text in the
	// output) counts as "missing".
	return !isDockerExecError(out)
}

// isDockerExecError reports whether a `docker exec` output is the CLI/daemon
// speaking rather than the container's shell.
func isDockerExecError(out string) bool {
	return strings.Contains(out, "Error response from daemon") ||
		strings.Contains(out, "No such container") ||
		strings.Contains(out, "Cannot connect to the Docker daemon") ||
		strings.Contains(out, "is not running")
}

// isShellNotFound reports whether msg is a shell-level "No such file or
// directory" error from cat, rm, rmdir, or stat inside the container. This is
// used to classify DockerExecutor errors as ErrFileNotFound.
//
// We match "No such file or directory" (cat/rm/rmdir) and "No such file"
// (stat) case-insensitively. Other Docker errors like "container does not
// exist" are NOT matched — those indicate a dead container, not a missing
// workspace file.
func isShellNotFound(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "no such file or directory") ||
		strings.Contains(lower, "no such file")
}

func (d *DockerExecutor) DeletePath(ctx context.Context, path string) error {
	if err := guardRemove(d.workspaceRoot, path); err != nil {
		return err
	}
	// For directories use rmdir (fails on non-empty); for files/symlinks use rm.
	script := fmt.Sprintf(
		`if [ -d %[1]s ] && [ ! -L %[1]s ]; then rmdir -- %[1]s 2>&1; else rm -- %[1]s 2>&1; fi`,
		shQuote(path))
	out, err := d.execCtx(ctx, false, "sh", "-c", script)
	if err != nil {
		msg := strings.TrimSpace(out)
		if strings.Contains(msg, "not empty") || strings.Contains(strings.ToLower(msg), "directory not empty") {
			return fmt.Errorf("directory is not empty — use run_shell rm -r to remove recursively")
		}
		if isShellNotFound(msg) {
			return fmt.Errorf("%w: %s", ErrFileNotFound, path)
		}
		if msg != "" {
			return fmt.Errorf("%s", msg)
		}
		return err
	}
	return nil
}

func (e *DirectExecutor) DeletePath(_ context.Context, path string) error {
	full := e.resolve(path)
	if err := resolvedGuard(e.root, true, full); err != nil {
		return err
	}
	if err := os.Remove(full); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("%w: %s", ErrFileNotFound, path)
		}
		var pe *os.PathError
		if errors.As(err, &pe) && errors.Is(pe.Err, syscall.ENOTEMPTY) {
			return fmt.Errorf("directory is not empty — use run_shell rm -r to remove recursively")
		}
		return err
	}
	return nil
}

// ── B2: move/rename ───────────────────────────────────────────────────────────

func (d *DockerExecutor) MovePath(ctx context.Context, src, dst string) error {
	if err := guardRemove(d.workspaceRoot, src, dst); err != nil {
		return err
	}
	// Explicit existence check before mv so the error message is actionable.
	checkOut, checkErr := d.execCtx(ctx, false, "sh", "-c",
		fmt.Sprintf(`[ ! -e %[1]s ] && [ ! -L %[1]s ] && echo ok || echo exists`, shQuote(dst)))
	if checkErr == nil && strings.TrimSpace(checkOut) == "exists" {
		return fmt.Errorf("destination already exists: %s — delete it first if you intended to overwrite", dst)
	}
	out, err := d.execCtx(ctx, false, "sh", "-c",
		fmt.Sprintf("mv -n -- %s %s 2>&1", shQuote(src), shQuote(dst)))
	if err != nil {
		return fmt.Errorf("%s", strings.TrimSpace(out))
	}
	return nil
}

func (e *DirectExecutor) MovePath(_ context.Context, src, dst string) error {
	if err := resolvedGuard(e.root, true, src, dst); err != nil {
		return err
	}
	if _, err := os.Lstat(dst); err == nil {
		return fmt.Errorf("destination already exists: %s — delete it first if you intended to overwrite", dst)
	}
	if err := os.Rename(src, dst); err != nil {
		var linkErr *os.LinkError
		if errors.As(err, &linkErr) && errors.Is(linkErr.Err, syscall.EXDEV) {
			return crossDeviceCopy(src, dst)
		}
		return err
	}
	return nil
}

// crossDeviceCopy copies src to dst then removes src for cross-filesystem moves.
func crossDeviceCopy(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, info.Mode())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		_ = os.Remove(dst)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(dst)
		return err
	}
	return os.Remove(src)
}

// ── B3: background processes ──────────────────────────────────────────────────

func (d *DockerExecutor) StartBackground(ctx context.Context, command, logPath string) (pid, pgid int, err error) {
	// setsid creates a new session so PGID == PID of the setsid process.
	// The & sends it to the background; echo $! captures its PID.
	cdPrefix := ""
	if d.workspaceRoot != "" {
		cdPrefix = fmt.Sprintf("cd %s || exit 1; ", shQuote(d.workspaceRoot))
	}
	script := fmt.Sprintf(
		`%ssetsid nohup sh -c %s > %s 2>&1 & echo $!`,
		cdPrefix, shQuote(command), shQuote(logPath))
	out, execErr := d.execUser(ctx, "sh", "-c", script) // carries the model's command: user locale
	if execErr != nil {
		trimOut := strings.TrimSpace(out)
		if trimOut != "" {
			return 0, 0, fmt.Errorf("starting background process: %s: %w", trimOut, execErr)
		}
		return 0, 0, fmt.Errorf("starting background process: %w", execErr)
	}
	if n, _ := fmt.Sscan(strings.TrimSpace(out), &pid); n != 1 || pid <= 0 {
		return 0, 0, fmt.Errorf("unexpected PID output from background start: %q", strings.TrimSpace(out))
	}
	pgid = pid // setsid guarantees PGID == PID
	return pid, pgid, nil
}

func (e *DirectExecutor) StartBackground(_ context.Context, command, logPath string) (pid, pgid int, err error) {
	cmd := exec.Command("sh", "-c", command)
	cmd.Dir = e.root
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return 0, 0, fmt.Errorf("creating log file: %w", err)
	}
	defer logFile.Close()
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		return 0, 0, fmt.Errorf("starting process: %w", err)
	}
	pid = cmd.Process.Pid
	// Reap the child when it exits so it doesn't become a zombie.
	safe.Go("direct/reaper:startbg", func() { _ = cmd.Wait() })
	return pid, pid, nil // Setpgid: PGID == PID
}

func (d *DockerExecutor) KillPgid(ctx context.Context, pgid, sig int) error {
	if pgid <= 0 {
		return fmt.Errorf("kill pgid: invalid pgid %d", pgid)
	}
	// POSIX/dash/busybox-safe kill with true ESRCH parity:
	// Runs under LC_ALL=C so diagnostic messages are deterministic.
	// If kill succeeds -> exit 0.
	// If kill fails, check stderr: if it matches "No such process" (ESRCH), exit 0.
	// Otherwise (EPERM, invalid signal, transport error), print stderr and exit 1.
	script := fmt.Sprintf(`err=$(LC_ALL=C kill -%[1]d -%[2]d 2>&1) || {
case "$err" in
  *[Nn]"o such process"*) exit 0;;
  *) printf '%%s\n' "$err" >&2; exit 1;;
esac
}`, sig, pgid)
	out, err := d.execCtx(ctx, false, "sh", "-c", script)
	if err != nil {
		trimOut := strings.TrimSpace(out)
		if trimOut != "" {
			return fmt.Errorf("kill pgid %d: %s: %w", pgid, trimOut, err)
		}
		return fmt.Errorf("kill pgid %d: %w", pgid, err)
	}
	return nil
}

func (e *DirectExecutor) KillPgid(_ context.Context, pgid, sig int) error {
	if pgid <= 0 {
		return fmt.Errorf("kill pgid: invalid pgid %d", pgid)
	}
	err := syscall.Kill(-pgid, syscall.Signal(sig))
	if err != nil && errors.Is(err, syscall.ESRCH) {
		return nil // already gone
	}
	return err
}

func (d *DockerExecutor) IsProcessAlive(ctx context.Context, pid int) bool {
	// Read /proc/<pid>/stat directly instead of `ps -o stat=` — busybox ps
	// does not reliably support -o and would make live processes look dead
	// (same hazard class the group probe avoids). Strip comm (${s##*) }),
	// then $1 is the state. A zombie (state Z) has exited — treat as not
	// alive, matching the pre-existing ps-based semantics.
	//
	// if cat fails (e.g., permission denied under hidepid or an
	// LSM policy), distinguish "process directory gone" (dead) from
	// "directory exists but stat unreadable" (conservatively alive, mirroring
	// processAliveFromErr's EPERM→alive from ). Under hidepid=2 the
	// directory itself is invisible and this procfs probe cannot distinguish
	// hidden from dead — that is a documented limitation, not fixable from
	// userspace.
	//
	// The script outputs a state char on success, "?" when the process is
	// alive but its state is unreadable, and exits non-zero (empty output)
	// when the process is gone or docker exec failed.
	out, err := d.execCtx(ctx, false, "sh", "-c", procPIDAliveScript(pid))
	if err != nil {
		return false // docker exec failed (container may be gone)
	}
	state := strings.TrimSpace(out)
	if state == "?" {
		// Process directory exists but /proc/<pid>/stat is unreadable —
		// conservatively treat as alive (cannot confirm it's dead).
		return true
	}
	return state != "" && !strings.HasPrefix(state, "Z")
}

// procPIDAliveScript builds the POSIX-sh probe that reports the process state
// char from /proc/<pid>/stat, or "?" if the process directory exists but the
// stat file is unreadable. Exported-shape for a host-side test:
// it is the EXACT script the docker executor runs, and it is also valid on any
// Linux host with /proc.
func procPIDAliveScript(pid int) string {
	return fmt.Sprintf(`s=$(cat /proc/%d/stat 2>/dev/null) || { [ -d /proc/%d ] && printf '?' && exit 0; exit 1; }; rest=${s##*) }; set -f; set -- $rest; set +f; [ "$#" -ge 1 ] || exit 1; printf '%%s' "$1"`, pid, pid)
}

// processAliveFromErr classifies a kill(2) existence-probe error. nil means the
// probe succeeded (process exists and we could signal it). EPERM means
// permission was denied — the process is present but we cannot signal it — so
// treat it as alive (parity with  processAliveImpl). ESRCH means no
// such process. Any other error also returns false, preserving prior behavior;
// note that such an error does not by itself establish absence.
//
// The API cannot represent "unknown": a security filter that synthesizes EPERM
// is indistinguishable from a genuine permission denial, so EPERM is
// interpreted conservatively as "present".
func processAliveFromErr(err error) bool {
	return err == nil || errors.Is(err, syscall.EPERM)
}

func (e *DirectExecutor) IsProcessAlive(_ context.Context, pid int) bool {
	return processAliveFromErr(syscall.Kill(pid, 0))
}

// IsProcessGroupAlive reports whether any process in the group is alive
// (kill -0 on the negated pgid). See the Executor interface doc for why
// kill_process/shutdown must check the GROUP, not the leader pid.
//
// This one-line form is left as-is by only the PID probe changed.
// Success-only is retained because the auto-bg reaper polls this in an
// unbounded loop until it returns false, so treating an unsignalable group as
// alive would strand the background slot. This is deliberately narrower than
// the PID probe (which now counts EPERM as alive); it is not a claim that EPERM
// proves the group is gone — a setuid child (e.g. `sudo`) can be unsignalable
// by its launcher, and under a filter that synthesizes EPERM the two probes
// fail in opposite directions. Note this asymmetry is Direct-only: the Docker
// PID probe now treats an unreadable /proc/<pid>/stat as
// conservatively alive, while the Docker group probe below skips unreadable
// /proc entries (treating them as not-alive). The group probe's skip is
// deliberate — counting an unreadable entry as alive would keep finished
// groups "alive" forever under a hidepid mount. This means the Docker PID
// and group probes can disagree for an unsignalable process, mirroring the
// Direct asymmetry but for a different reason (procfs visibility vs kill
// permission).
func (e *DirectExecutor) IsProcessGroupAlive(_ context.Context, pgid int) bool {
	return syscall.Kill(-pgid, 0) == nil
}

// IsProcessGroupAlive for the container: scans /proc directly — no ps or awk
// dependency (busybox `ps -o` support is build-dependent and `stat` is not a
// POSIX column; a ps-based probe would FAIL OPEN on alpine-style images and
// make every live process look dead). For each /proc/<pid>/stat: strip the
// comm field (everything up to the last ")" — comm may contain spaces/parens),
// then field 3 of the remainder is pgrp and field 1 is state. A non-zombie
// member of the group counts as alive. Zombies are excluded (consistent with
// IsProcessAlive) — nobody inside the container reaps them, so counting them
// would keep finished groups "alive" forever and the reaper would never fire.
// A docker-exec failure returns false (parity with IsProcessAlive — the
// container being gone means the processes are gone too).
// procGroupAliveScript builds the POSIX-sh probe that reports "yes" iff the
// process group pgid has a live (non-zombie) member. Exported-shape for a
// host-side test: it is the EXACT script the docker executor runs, and it is
// also valid on any Linux host with /proc.
//
// Hardening (review): `set -f` around `set --` disables pathname expansion of
// the parsed fields (post-comm fields are numeric/state chars today, but the
// guard is explicit); `[ "$#" -ge 3 ]` rejects truncated reads instead of
// comparing an empty $3. Glob expansion in the for-header happens before the
// body's `set -f`, so the /proc scan itself still works.
func procGroupAliveScript(pgid int) string {
	return fmt.Sprintf(`for f in /proc/[0-9]*/stat; do s=$(cat "$f" 2>/dev/null) || continue; rest=${s##*) }; set -f; set -- $rest; set +f; [ "$#" -ge 3 ] || continue; [ "$3" = "%d" ] || continue; case "$1" in Z) ;; *) echo yes; exit 0;; esac; done`, pgid)
}

// IsProcessGroupAlive for the container: scans /proc directly — no ps or awk
// dependency (busybox `ps -o` support is build-dependent and `stat` is not a
// POSIX column; a ps-based probe would FAIL OPEN on alpine-style images and
// make every live process look dead). For each /proc/<pid>/stat: strip the
// comm field (${s##*) } cuts through the LAST ") " — comm is the only string
// field; later fields are numeric/single-char), then $1=state, $3=pgrp. A
// non-zombie member of the group counts as alive. Zombies are excluded
// (consistent with IsProcessAlive) — inside many containers nothing reaps
// them, so counting them would keep finished groups "alive" forever and the
// reaper would never fire. A docker-exec failure returns false (parity with
// IsProcessAlive — the container being gone means the processes are gone too).
func (d *DockerExecutor) IsProcessGroupAlive(ctx context.Context, pgid int) bool {
	out, err := d.execCtx(ctx, false, "sh", "-c", procGroupAliveScript(pgid))
	return err == nil && strings.TrimSpace(out) == "yes"
}

func (d *DockerExecutor) ReadFileTail(ctx context.Context, path string, maxBytes int64) (string, error) {
	if err := validateReadFileTailMaxBytes(maxBytes); err != nil {
		return "", err
	}
	out, err := d.execCtx(ctx, false, "sh", "-c",
		fmt.Sprintf("tail -c %d %s 2>&1", maxBytes, shQuote(path)))
	if err != nil {
		return "", fmt.Errorf("reading log: %s", strings.TrimSpace(out))
	}
	return out, nil
}

func (e *DirectExecutor) ReadFileTail(_ context.Context, path string, maxBytes int64) (string, error) {
	if err := validateReadFileTailMaxBytes(maxBytes); err != nil {
		return "", err
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		return "", err
	}
	size := stat.Size()
	start := size - maxBytes
	if start < 0 {
		start = 0
	}
	buf := make([]byte, size-start)
	n, err := f.ReadAt(buf, start)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	// Use buf[:n] — a short read (file truncated between Stat and ReadAt)
	// would otherwise return trailing NUL bytes from the zero-initialised buffer.
	return string(buf[:n]), nil
}
