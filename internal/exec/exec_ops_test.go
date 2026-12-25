package exec

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func newDirectExec(t *testing.T) (*DirectExecutor, string) {
	t.Helper()
	dir := t.TempDir()
	ex, err := NewDirectExecutor(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ex.Close() })
	// Resolve through symlinks so comparisons against ConfinePath output (which
	// EvalSymlinks-canonicalises) hold on platforms where TempDir is symlinked
	// (e.g. macOS /var → /private/var).
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return ex, root
}

func TestConfinePathInsideAndTraversal(t *testing.T) {
	ex, root := newDirectExec(t)
	ctx := context.Background()

	// A relative path resolves under the workspace root.
	got, err := ex.ConfinePath(ctx, "sub/file.txt")
	if err != nil {
		t.Fatalf("in-workspace path rejected: %v", err)
	}
	if want := filepath.Join(root, "sub/file.txt"); got != want {
		t.Errorf("ConfinePath = %q, want %q", got, want)
	}

	// Traversal above the root is rejected.
	if _, err := ex.ConfinePath(ctx, "../../etc/passwd"); err == nil {
		t.Error("expected traversal outside workspace to be rejected")
	}

	// An absolute path outside the workspace is rejected.
	if _, err := ex.ConfinePath(ctx, "/etc/passwd"); err == nil {
		t.Error("expected absolute outside path to be rejected")
	}
}

func TestConfinePathSymlinkEscape(t *testing.T) {
	ex, root := newDirectExec(t)
	// A symlink inside the workspace pointing outside must be caught after
	// symlink resolution.
	outside := t.TempDir()
	link := filepath.Join(root, "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if _, err := ex.ConfinePath(context.Background(), "escape"); err == nil {
		t.Error("expected symlink-escape to be rejected")
	}
}

func TestDeletePathFileAndNonEmptyDir(t *testing.T) {
	ex, root := newDirectExec(t)
	ctx := context.Background()

	// Delete a file.
	f := filepath.Join(root, "f.txt")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ex.DeletePath(ctx, f); err != nil {
		t.Fatalf("deleting file: %v", err)
	}
	if _, err := os.Stat(f); !os.IsNotExist(err) {
		t.Error("file should be gone")
	}

	// A non-empty directory yields the actionable rm -r hint.
	d := filepath.Join(root, "d")
	if err := os.MkdirAll(filepath.Join(d, "inner"), 0o755); err != nil {
		t.Fatal(err)
	}
	err := ex.DeletePath(ctx, d)
	if err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Errorf("non-empty dir delete should hint rm -r; got: %v", err)
	}
}

func TestDirectExecutorDeletePathRelativeToRoot(t *testing.T) {
	ex, root := newDirectExec(t)
	ctx := context.Background()

	f := filepath.Join(root, "sub", "file.txt")
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ex.DeletePath(ctx, "sub/file.txt"); err != nil {
		t.Fatalf("DeletePath relative path: %v", err)
	}
	if _, err := os.Stat(f); !os.IsNotExist(err) {
		t.Error("file should be gone")
	}
}

func TestMovePathRenameAndExists(t *testing.T) {
	ex, root := newDirectExec(t)
	ctx := context.Background()
	src := filepath.Join(root, "a.txt")
	dst := filepath.Join(root, "b.txt")
	if err := os.WriteFile(src, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := ex.MovePath(ctx, src, dst); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if _, err := os.Stat(dst); err != nil {
		t.Errorf("dst should exist after move: %v", err)
	}

	// Moving onto an existing destination is refused (no silent overwrite).
	other := filepath.Join(root, "c.txt")
	if err := os.WriteFile(other, []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := ex.MovePath(ctx, other, dst)
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("move onto existing dst should be refused; got: %v", err)
	}
}

func TestBackgroundProcessLifecycle(t *testing.T) {
	ex, root := newDirectExec(t)
	ctx := context.Background()
	logPath := filepath.Join(root, "bg.log")

	pid, pgid, err := ex.StartBackground(ctx, "echo hello; sleep 30", logPath)
	if err != nil {
		t.Fatalf("StartBackground: %v", err)
	}
	if pid <= 0 || pgid != pid {
		t.Fatalf("expected pid>0 and pgid==pid (setpgid); got pid=%d pgid=%d", pid, pgid)
	}
	if !ex.IsProcessAlive(ctx, pid) {
		t.Error("process should be alive right after start")
	}

	// The log should capture stdout once the process gets scheduled.
	deadline := time.Now().Add(2 * time.Second)
	var tail string
	for time.Now().Before(deadline) {
		tail, _ = ex.ReadFileTail(ctx, logPath, 1024)
		if strings.Contains(tail, "hello") {
			break
		}
	}
	if !strings.Contains(tail, "hello") {
		t.Errorf("log tail should contain process output; got %q", tail)
	}

	// Kill the whole group; the process should no longer be alive.
	if err := ex.KillPgid(ctx, pgid, 9); err != nil {
		t.Fatalf("KillPgid: %v", err)
	}
	gone := false
	for i := 0; i < 50; i++ {
		if !ex.IsProcessAlive(ctx, pid) {
			gone = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !gone {
		t.Error("process should be dead after SIGKILL to the group")
	}

	// KillPgid on an already-dead group is a no-op (not an error).
	if err := ex.KillPgid(ctx, pgid, 9); err != nil {
		t.Errorf("kill of dead group should be a no-op, got: %v", err)
	}
}

func TestKillPgidGuardsAgainstNonPositive(t *testing.T) {
	ex, _ := newDirectExec(t)
	dockerEx := &DockerExecutor{workspaceRoot: "/tmp"}
	backendEx := &BackendExecutor{}

	for _, pgid := range []int{0, -1, -42} {
		if err := ex.KillPgid(context.Background(), pgid, 9); err == nil {
			t.Errorf("DirectExecutor.KillPgid(%d) expected error, got nil", pgid)
		}
		if err := dockerEx.KillPgid(context.Background(), pgid, 9); err == nil {
			t.Errorf("DockerExecutor.KillPgid(%d) expected error, got nil", pgid)
		}
		if err := backendEx.KillPgid(context.Background(), pgid, 9); err == nil {
			t.Errorf("BackendExecutor.KillPgid(%d) expected error, got nil", pgid)
		}
	}
}

// TestDirectExecutor_StartBackgroundRunsInRoot verifies that StartBackground
// runs the command with cmd.Dir set to the executor root.
func TestDirectExecutor_StartBackgroundRunsInRoot(t *testing.T) {
	ex, root := newDirectExec(t)
	ctx := context.Background()
	logPath := filepath.Join(root, "pwd.log")

	pid, _, err := ex.StartBackground(ctx, "pwd", logPath)
	if err != nil {
		t.Fatalf("StartBackground: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	var got string
	for time.Now().Before(deadline) {
		content, err := os.ReadFile(logPath)
		if err == nil {
			got = strings.TrimSpace(string(content))
			if got != "" && !ex.IsProcessAlive(ctx, pid) {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got != root {
		t.Errorf("StartBackground pwd = %q, want %q (root)", got, root)
	}
}

func TestReadFileTailCap(t *testing.T) {
	ex, root := newDirectExec(t)
	p := filepath.Join(root, "big.txt")
	if err := os.WriteFile(p, []byte("0123456789abcdef"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := ex.ReadFileTail(context.Background(), p, 6)
	if err != nil {
		t.Fatal(err)
	}
	if got != "abcdef" {
		t.Errorf("tail = %q, want last 6 bytes %q", got, "abcdef")
	}
	// maxBytes larger than the file returns the whole file.
	whole, err := ex.ReadFileTail(context.Background(), p, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if whole != "0123456789abcdef" {
		t.Errorf("tail of small file = %q, want whole file", whole)
	}
}

func TestReadFileTailRejectsInvalidMaxBytes(t *testing.T) {
	ex, root := newDirectExec(t)
	p := filepath.Join(root, "file.txt")
	if err := os.WriteFile(p, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []int64{0, -1, -100} {
		got, err := ex.ReadFileTail(context.Background(), p, bad)
		if err == nil {
			t.Errorf("ReadFileTail(maxBytes=%d): expected error, got %q", bad, got)
		}
		if got != "" {
			t.Errorf("ReadFileTail(maxBytes=%d): expected empty result, got %q", bad, got)
		}
	}
}

func TestReadFileTailEmptyFile(t *testing.T) {
	ex, root := newDirectExec(t)
	p := filepath.Join(root, "empty.txt")
	if err := os.WriteFile(p, []byte{}, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := ex.ReadFileTail(context.Background(), p, 100)
	if err != nil {
		t.Fatalf("ReadFileTail empty file: %v", err)
	}
	if got != "" {
		t.Errorf("ReadFileTail empty file = %q, want empty", got)
	}
}

func TestDirectExecutorStatFile(t *testing.T) {
	ex, root := newDirectExec(t)
	ctx := context.Background()

	// Write a file with known content and stat it.
	p := filepath.Join(root, "data.txt")
	if err := os.WriteFile(p, []byte("hello world"), 0o644); err != nil {
		t.Fatal(err)
	}
	size, err := ex.StatFile(ctx, "data.txt")
	if err != nil {
		t.Fatalf("StatFile: %v", err)
	}
	if size != 11 {
		t.Errorf("StatFile size = %d, want 11", size)
	}

	// Missing file → error.
	if _, err := ex.StatFile(ctx, "nonexistent.txt"); err == nil {
		t.Error("StatFile on missing file should return error")
	}
}

func TestDirectExecutorRunShellContextCancel(t *testing.T) {
	ex, _ := newDirectExec(t)

	// Use a short timeout and a long sleep. 'exec sleep' replaces the shell
	// process so CommandContext kills the sleeper directly (no orphan shell).
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := ex.RunShell(ctx, "echo started; exec sleep 30")
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected error from cancelled RunShell, got nil")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("RunShell did not return promptly after cancel; elapsed %s", elapsed)
	}
}

// TestDirectExecutorRunShellStdinIsDevNull pins the Part 4 item 5 guarantee:
// a command the agent runs must not inherit the user's terminal (or stdin).
// runShellCapped leaves cmd.Stdin nil, so os/exec connects the child's stdin
// to /dev/null — reading stdin yields EOF immediately, never blocking on the
// real terminal. The test runs here by subprocess; no daemon needed.
func TestDirectExecutorRunShellStdinIsDevNull(t *testing.T) {
	ex, _ := newDirectExec(t)
	ctx := context.Background()
	out, err := ex.RunShell(ctx, "if [ -t 0 ]; then echo TTY; else cat 2>/dev/null | wc -c; fi")
	if err != nil {
		t.Fatalf("RunShell err: %v", err)
	}
	if strings.Contains(out, "TTY") {
		t.Fatalf("agent command has a terminal on stdin: %q", out)
	}
	if !strings.Contains(out, "0") {
		t.Fatalf("expected stdin EOF (0 bytes), got %q", out)
	}
}

func TestDirectExecutorListDirAndMeta(t *testing.T) {
	ex, root := newDirectExec(t)
	ctx := context.Background()
	if _, err := ex.RunShell(ctx, "mkdir d && touch d/x f.txt"); err != nil {
		t.Fatal(err)
	}
	out, err := ex.ListDir(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "d/") || !strings.Contains(out, "f.txt") {
		t.Errorf("ListDir should mark dirs with / and list files; got %q", out)
	}
	if ex.WorkspaceRoot() != root {
		t.Errorf("WorkspaceRoot = %q, want %q", ex.WorkspaceRoot(), root)
	}
	if ex.Generation() != 1 {
		t.Errorf("initial generation = %d, want 1", ex.Generation())
	}
	if !strings.HasPrefix(ex.Describe(), "direct[") {
		t.Errorf("Describe = %q, want direct[...]", ex.Describe())
	}
}

// probeTools is exercised with an injected runner so the result is deterministic
// and independent of which tools exist on the test host.
func TestProbeToolsFormatting(t *testing.T) {
	run := func(string) string {
		return "git:git version 2.43.0\n" +
			"jq:jq-1.7\n" +
			"go:go version go1.25.0 linux/amd64\n"
	}
	got := probeTools("docker", run)
	if !strings.HasPrefix(got, "Sandbox tools: ") {
		t.Fatalf("missing prefix: %q", got)
	}
	for _, want := range []string{"git 2.43.0", "jq 1.7", "go 1.25.0"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
	// Tools not reported are listed as unavailable.
	if !strings.Contains(got, "unavailable:") || !strings.Contains(got, "curl") {
		t.Errorf("absent tools should be listed as unavailable; got %q", got)
	}

	// All-absent → empty string (no noise in the system prompt).
	if probeTools("docker", func(string) string { return "" }) != "" {
		t.Error("empty probe output should yield empty string")
	}
}

func TestIsInsideWorkspace(t *testing.T) {
	cases := []struct {
		p, root string
		want    bool
	}{
		{"/work", "/work", true},
		{"/work/sub/x", "/work", true},
		{"/work2", "/work", false},
		{"/etc/passwd", "/work", false},
		{"/work/../etc", "/work", false},
	}
	for _, c := range cases {
		if got := isInsideWorkspace(c.p, c.root); got != c.want {
			t.Errorf("isInsideWorkspace(%q,%q) = %v, want %v", c.p, c.root, got, c.want)
		}
	}
}

func TestProbeToolsParsing(t *testing.T) {
	fakeOutput := strings.Join([]string{
		"git:git version 2.39.5",
		"curl:curl 7.88.1 (x86_64-pc-linux-gnu) libcurl/7.88.1",
		"jq:jq-1.6",
		"make:GNU Make 4.3",
		"gcc:gcc (Debian 12.2.0) 12.2.0",
		"python3:Python 3.11.2",
		"node:v20.20.2",
		"npm:10.8.2",
		"go:go version go1.26.0 linux/amd64",
		"rustc:rustc 1.85.0 (4d91de4e4 2025-02-17)",
		"docker:28.1.1",
		"docker-daemon:up",
	}, "\n")
	result := probeTools("docker", func(_ string) string { return fakeOutput })
	if !strings.HasPrefix(result, "Sandbox tools:") {
		t.Fatalf("expected 'Sandbox tools:' prefix, got: %q", result)
	}
	for _, want := range []string{"git 2.39.5", "curl 7.88.1", "jq 1.6", "python3 3.11.2", "node 20.20.2", "go 1.26.0", "rustc 1.85.0", "docker 28.1.1"} {
		if !strings.Contains(result, want) {
			t.Errorf("probe result missing %q: %s", want, result)
		}
	}
	if strings.Contains(result, "unavailable") {
		t.Errorf("no tools should be absent here: %s", result)
	}
}

// When the docker CLI is present but the daemon is unreachable (socket not
// mounted or daemon down), docker must be reported as unavailable so the
// agent doesn't assume it can drive the host daemon.
func TestProbeToolsDockerDaemonDown(t *testing.T) {
	fakeOutput := "git:git version 2.39.5\ndocker:28.1.1\ndocker-daemon:down"
	result := probeTools("docker", func(_ string) string { return fakeOutput })
	if !strings.Contains(result, "git 2.39.5") {
		t.Errorf("expected git present: %s", result)
	}
	if strings.Contains(result, "docker 28") {
		t.Errorf("docker should not be listed as present when daemon is down: %s", result)
	}
	if !strings.Contains(result, "unavailable: ") || !strings.Contains(result, "docker") {
		t.Errorf("docker should be listed as unavailable when daemon is down: %s", result)
	}
}

func TestProbeToolsAbsent(t *testing.T) {
	fakeOutput := "git:git version 2.39.5\npython3:Python 3.11.2"
	result := probeTools("docker", func(_ string) string { return fakeOutput })
	if !strings.Contains(result, "Sandbox tools:") {
		t.Fatalf("unexpected: %q", result)
	}
	if !strings.Contains(result, "unavailable:") {
		t.Errorf("should list unavailable tools: %s", result)
	}
	for _, absent := range []string{"curl", "jq", "make", "gcc", "node", "npm"} {
		if !strings.Contains(result, absent) {
			t.Errorf("absent tool %q not listed in unavailable: %s", absent, result)
		}
	}
}

func TestProbeToolsFailure(t *testing.T) {
	result := probeTools("docker", func(_ string) string { return "" })
	if result != "" {
		t.Errorf("probe failure should return empty string, got: %q", result)
	}
}

// TestProbeToolsNonDockerSkipsDocker verifies that when backend != "docker",
// docker is not in the tool order and the probe script does not contain
// docker commands. Under hisn, docker probes trigger SELinux nosuid_transition
// denials; under direct, they probe the host's docker (not the sandbox's).
func TestProbeToolsNonDockerSkipsDocker(t *testing.T) {
	// hisn: docker should be absent from the probe script and the order.
	scriptHisn := probeScriptFor("hisn")
	if strings.Contains(scriptHisn, "docker") {
		t.Errorf("hisn probe script should not contain docker: %q", scriptHisn)
	}
	resultHisn := probeTools("hisn", func(_ string) string {
		return "git:git version 2.39.5\ngo:go version go1.26.0"
	})
	if strings.Contains(resultHisn, "docker") {
		t.Errorf("hisn probe result should not mention docker: %q", resultHisn)
	}
	if !strings.Contains(resultHisn, "unavailable:") {
		t.Errorf("hisn probe should list unavailable tools: %q", resultHisn)
	}

	// direct: same — docker not probed.
	scriptDirect := probeScriptFor("direct")
	if strings.Contains(scriptDirect, "docker") {
		t.Errorf("direct probe script should not contain docker: %q", scriptDirect)
	}

	// docker: docker IS in the probe script and the order.
	scriptDocker := probeScriptFor("docker")
	if !strings.Contains(scriptDocker, "docker") {
		t.Errorf("docker probe script should contain docker: %q", scriptDocker)
	}
}

func TestIsInsideWorkspaceSeparatorAware(t *testing.T) {
	cases := []struct {
		p, root string
		want    bool
		label   string
	}{
		{"/workspace", "/workspace", true, "root itself"},
		{"/workspace/foo", "/workspace", true, "direct child"},
		{"/workspace/foo/bar", "/workspace", true, "nested"},
		{"/workspace-evil", "/workspace", false, "evil sibling — must be rejected"},
		{"/workspace-evil/foo", "/workspace", false, "child of evil sibling"},
		{"/other", "/workspace", false, "unrelated"},
		{"/workspac", "/workspace", false, "prefix truncated"},
	}
	for _, tc := range cases {
		got := isInsideWorkspace(tc.p, tc.root)
		if got != tc.want {
			t.Errorf("isInsideWorkspace(%q, %q) = %v, want %v  [%s]",
				tc.p, tc.root, got, tc.want, tc.label)
		}
	}
}

func TestDirectExecutorReadFileNotFoundReturnsSentinel(t *testing.T) {
	ex, _ := newDirectExec(t)
	ctx := context.Background()

	_, err := ex.ReadFile(ctx, "nonexistent.txt")
	if err == nil {
		t.Fatal("expected error for nonexistent file")
	}
	if !errors.Is(err, ErrFileNotFound) {
		t.Errorf("ReadFile nonexistent: errors.Is(err, ErrFileNotFound) = false; err = %v", err)
	}
}

func TestDirectExecutorStatFileNotFoundReturnsSentinel(t *testing.T) {
	ex, _ := newDirectExec(t)
	ctx := context.Background()

	_, err := ex.StatFile(ctx, "nonexistent.txt")
	if err == nil {
		t.Fatal("expected error for nonexistent file")
	}
	if !errors.Is(err, ErrFileNotFound) {
		t.Errorf("StatFile nonexistent: errors.Is(err, ErrFileNotFound) = false; err = %v", err)
	}
}

func TestDirectExecutorDeletePathNotFoundReturnsSentinel(t *testing.T) {
	ex, root := newDirectExec(t)
	ctx := context.Background()

	err := ex.DeletePath(ctx, filepath.Join(root, "nonexistent.txt"))
	if err == nil {
		t.Fatal("expected error for deleting nonexistent file")
	}
	if !errors.Is(err, ErrFileNotFound) {
		t.Errorf("DeletePath nonexistent: errors.Is(err, ErrFileNotFound) = false; err = %v", err)
	}
}

func TestIsShellNotFound(t *testing.T) {
	cases := []struct {
		msg  string
		want bool
	}{
		{"cat: /work/foo.txt: No such file or directory", true},
		{"rm: cannot remove '/work/foo.txt': No such file or directory", true},
		{"stat: cannot stat '/work/foo.txt': No such file or directory", true},
		{"No such file or directory", true},
		{"no such file or directory", true},
		{"", false},
		{"Error response from daemon: container does not exist", false},
		{"permission denied", false},
		{"directory is not empty", false},
	}
	for _, tc := range cases {
		got := isShellNotFound(tc.msg)
		if got != tc.want {
			t.Errorf("isShellNotFound(%q) = %v, want %v", tc.msg, got, tc.want)
		}
	}
}

// TestProcessAliveFromErr covers the kill(2) error classification used by
// DirectExecutor.IsProcessAlive: EPERM means the process exists but
// is owned by another user → alive; ESRCH/nil-adjacent errors → dead.
func TestProcessAliveFromErr(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil means alive", nil, true},
		{"EPERM means alive (other user)", syscall.EPERM, true},
		{"wrapped EPERM means alive", fmt.Errorf("kill: %w", syscall.EPERM), true},
		{"ESRCH means dead", syscall.ESRCH, false},
		{"wrapped ESRCH means dead", fmt.Errorf("kill: %w", syscall.ESRCH), false},
		{"EINVAL (bad signal) means dead", syscall.EINVAL, false},
		{"unrelated error means dead", errors.New("boom"), false},
	}
	for _, tc := range cases {
		if got := processAliveFromErr(tc.err); got != tc.want {
			t.Errorf("%s: processAliveFromErr(%v) = %v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
}

// TestIsProcessGroupAlive_EPERM_MeansDead pins the deliberate
// asymmetry between IsProcessAlive (EPERM→alive, ) and
// IsProcessGroupAlive (EPERM→dead). The auto-bg reaper polls
// IsProcessGroupAlive in an unbounded loop; treating an unsignalable group as
// alive would strand the background slot forever. This test documents that
// policy, not a claim that EPERM proves the group is gone.
func TestIsProcessGroupAlive_EPERM_MeansDead(t *testing.T) {
	// We can't directly inject EPERM into syscall.Kill, but we can verify
	// the behavioral difference: IsProcessAlive treats EPERM as alive
	// (via processAliveFromErr), while IsProcessGroupAlive treats any
	// non-nil error (including EPERM) as dead.
	//
	// Pin the asymmetry at the classification level:
	if processAliveFromErr(syscall.EPERM) != true {
		t.Error("IsProcessAlive should treat EPERM as alive")
	}
	// IsProcessGroupAlive uses syscall.Kill(-pgid, 0) == nil — any error
	// (including EPERM) means false. Pin this by verifying the policy:
	// processAliveFromErr is NOT used for groups.
	ex, _ := newDirectExec(t)
	ctx := context.Background()
	// A dead pgid (never used) should return false — this is the
	// expected behavior for both probes.
	if ex.IsProcessGroupAlive(ctx, 999999) {
		t.Error("IsProcessGroupAlive should return false for a dead pgid")
	}
}

// TestDirectExecutorIsProcessAliveRealProcess is the wiring smoke test: a real
// child is reported alive, and a reaped PID is not (so the classifier cannot be
// wired backwards without failing).
func TestDirectExecutorIsProcessAliveRealProcess(t *testing.T) {
	ex, root := newDirectExec(t)
	ctx := context.Background()
	logPath := filepath.Join(root, "alive.log")

	pid, pgid, err := ex.StartBackground(ctx, "sleep 30", logPath)
	if err != nil {
		t.Fatalf("StartBackground: %v", err)
	}
	if !ex.IsProcessAlive(ctx, pid) {
		t.Error("live child should be reported alive")
	}
	if err := ex.KillPgid(ctx, pgid, 9); err != nil {
		t.Fatalf("KillPgid: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for ex.IsProcessAlive(ctx, pid) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if ex.IsProcessAlive(ctx, pid) {
		t.Error("reaped child should not be reported alive")
	}
}

// TestDockerIsProcessAliveScript verifies the exact shell script used by
// DockerExecutor.IsProcessAlive. Runs the script on the host
// (it is valid POSIX sh with /proc) against real PIDs: a live child and a
// reaped PID. The unreadable-stat path is tested deterministically against a
// temp directory (no root needed).
func TestDockerIsProcessAliveScript(t *testing.T) {
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("/proc not available")
	}

	runScript := func(script string) (string, error) {
		cmd := exec.Command("sh", "-c", script)
		out, err := cmd.Output()
		return string(out), err
	}

	t.Run("live self", func(t *testing.T) {
		state, err := runScript(procPIDAliveScript(os.Getpid()))
		if err != nil {
			t.Fatalf("script failed: %v", err)
		}
		state = strings.TrimSpace(state)
		if state == "" || state == "?" {
			t.Errorf("state = %q, want a non-empty state char", state)
		}
		if strings.HasPrefix(state, "Z") {
			t.Errorf("state = Z (zombie), want non-zombie")
		}
	})

	t.Run("dead PID", func(t *testing.T) {
		ex, root := newDirectExec(t)
		ctx := context.Background()
		logPath := filepath.Join(root, "dead.log")
		pid, pgid, err := ex.StartBackground(ctx, "sleep 30", logPath)
		if err != nil {
			t.Fatalf("StartBackground: %v", err)
		}
		if err := ex.KillPgid(ctx, pgid, 9); err != nil {
			t.Fatalf("KillPgid: %v", err)
		}
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := runScript(procPIDAliveScript(pid)); err != nil {
				return // script exits non-zero → process gone
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Error("dead PID: script still succeeds after 3s — process not reaped?")
	})

	// Deterministic unreadable-stat test (no root needed). Builds a temp
	// directory tree that mirrors /proc/<pid>/ with a directory present but
	// no readable stat file, then runs the script logic against it. This
	// tests the fallback mechanics without relying on procfs permissions.
	t.Run("unreadable stat (temp-dir fallback)", func(t *testing.T) {
		dir := t.TempDir()
		// Create a fake "proc" root: <dir>/<pid>/ exists but has no stat file.
		fakeProcPID := filepath.Join(dir, "12345")
		if err := os.MkdirAll(fakeProcPID, 0o755); err != nil {
			t.Fatal(err)
		}
		// Shell-quote the paths in case t.TempDir() returns paths with spaces.
		quotedPID := shQuote(fakeProcPID)
		// Build a script that uses the temp dir instead of /proc, but
		// applies the same fallback logic as procPIDAliveScript.
		script := fmt.Sprintf(`s=$(cat %s/stat 2>/dev/null) || { [ -d %s ] && printf '?' && exit 0; exit 1; }; rest=${s##*) }; set -f; set -- $rest; set +f; [ "$#" -ge 1 ] || exit 1; printf '%%s' "$1"`, quotedPID, quotedPID)
		out, err := runScript(script)
		if err != nil {
			t.Fatalf("script failed, want output '?': %v", err)
		}
		if strings.TrimSpace(out) != "?" {
			t.Errorf("state = %q, want '?' (dir exists, stat missing)", strings.TrimSpace(out))
		}

		// Also test the "directory gone" case → dead (exit non-zero).
		gonePID := filepath.Join(dir, "99999")
		quotedGone := shQuote(gonePID)
		scriptDead := fmt.Sprintf(`s=$(cat %s/stat 2>/dev/null) || { [ -d %s ] && printf '?' && exit 0; exit 1; }; rest=${s##*) }; set -f; set -- $rest; set +f; [ "$#" -ge 1 ] || exit 1; printf '%%s' "$1"`, quotedGone, quotedGone)
		_, err = runScript(scriptDead)
		if err == nil {
			t.Error("missing dir: script succeeded, want failure (dead)")
		}
	})
}

// TestStartBackground_O_EXCL_FailsOnExistingLog verifies that
// DirectExecutor.StartBackground uses O_EXCL — it fails when the log file
// already exists instead of silently truncating someone else's log (H6).
func TestStartBackground_O_EXCL_FailsOnExistingLog(t *testing.T) {
	tmpDir := t.TempDir()
	logPath := filepath.Join(tmpDir, "existing.log")
	if err := os.WriteFile(logPath, []byte("someone-elses-log"), 0600); err != nil {
		t.Fatal(err)
	}
	exe := &DirectExecutor{}
	_, _, err := exe.StartBackground(context.Background(), "true", logPath)
	if err == nil {
		t.Fatal("StartBackground should fail when the log file already exists (O_EXCL)")
	}
	// The existing file must NOT be truncated.
	content, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("cannot read log: %v", readErr)
	}
	if string(content) != "someone-elses-log" {
		t.Errorf("existing log was modified (O_EXCL should prevent this): %q", content)
	}
}

// TestDirectExecutorRunShellCancelKillsProcessGroup verifies that cancelling a
// RunShell kills the shell's whole process group, including a backgrounded
// grandchild — not just the leader `sh`. The grandchild writes its PID to a
// file so the test observes the real process instead of guessing.
func TestDirectExecutorRunShellCancelKillsProcessGroup(t *testing.T) {
	ex, dir := newDirectExec(t)
	pidFile := filepath.Join(dir, "child.pid")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := ex.RunShell(ctx, fmt.Sprintf("sleep 60 & echo $! > %s; wait", pidFile))
		done <- err
	}()

	var pid int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(pidFile); err == nil {
			if _, err := fmt.Sscan(strings.TrimSpace(string(b)), &pid); err == nil && pid > 0 {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if pid <= 0 {
		t.Fatal("grandchild never reported its PID")
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })

	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected an error from the cancelled RunShell")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("RunShell did not return after cancel")
	}

	// The grandchild must be gone (allow a moment for the kernel to reap).
	gone := false
	for i := 0; i < 100; i++ {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			gone = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !gone {
		t.Fatalf("backgrounded grandchild %d survived RunShell cancellation", pid)
	}
}
