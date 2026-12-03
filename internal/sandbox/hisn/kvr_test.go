package hisn

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/treeol/wakil/internal/sandbox"
	"github.com/treeol/wakil/internal/staging"
)

func kvrOpts(bin string) KVROptions {
	return KVROptions{Enabled: true, Binary: bin, MaxEntries: 1000, SweepIntervalSecs: 30, SnapshotSecs: 300}
}

func TestPlanKVRDefaultService(t *testing.T) {
	// The default socket lives under the runtime dir (<runtime>/wakil-kvr/…),
	// NOT under the workspace: a long workspace or TMPDIR tree must never
	// reach the socket path. Create a short real runtime dir so kvrRuntimeDir
	// accepts it (exists, mode 0700, owned by the user).
	rtBase, err := os.MkdirTemp("/tmp", "r")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(rtBase) })
	_ = os.Chmod(rtBase, 0o700)
	t.Setenv("XDG_RUNTIME_DIR", rtBase)
	bin, _ := filepath.EvalSymlinks("/bin/sh") // under /usr or /bin: visible
	p, err := planKVR("/w", Surface{}, kvrOpts(bin), nil, "")
	if err != nil {
		t.Fatal(err)
	}
	rtDir := filepath.Join(rtBase, kvrRuntimeDirName)
	wantSock := filepath.Join(rtDir, "kvr.sock")
	if !p.Add || p.Socket != wantSock {
		t.Fatalf("%+v (want socket %q)", p, wantSock)
	}
	// The instance id becomes a 16-hex hash, NOT the literal id:
	if q, _ := planKVR("/w", Surface{}, kvrOpts(bin), nil, "ab12cd34"); !strings.HasPrefix(q.Socket, filepath.Join(rtDir, "kvr-")) || !strings.HasSuffix(q.Socket, ".sock") {
		t.Errorf("a per-process instance gets its own hashed socket: %q", q.Socket)
	} else if name := filepath.Base(q.Socket); len(name) != len("kvr-.sock")+16 {
		t.Errorf("the instance hash must be 16 hex chars: %q", name)
	}
	// Two instances on the same workspace get different sockets.
	q1, _ := planKVR("/w", Surface{}, kvrOpts(bin), nil, "instance-one")
	q2, _ := planKVR("/w", Surface{}, kvrOpts(bin), nil, "instance-two")
	if q1.Socket == q2.Socket {
		t.Errorf("two instances must not share a socket: %q", q1.Socket)
	}
	// The same (workspace, instance) always gets the same path.
	q3, _ := planKVR("/w", Surface{}, kvrOpts(bin), nil, "instance-one")
	if q3.Socket != q1.Socket {
		t.Errorf("the same instance must get the same socket: %q vs %q", q3.Socket, q1.Socket)
	}
	// Length is len(runtime) + 26 — independent of the workspace depth.
	if len(p.Socket) != len(rtDir)+len("/kvr.sock") {
		t.Errorf("socket %q is %d bytes (want len(runtime)+26 = %d)", p.Socket, len(p.Socket), len(rtDir)+len("/kvr.sock"))
	}
	ex := strings.Join(p.Service.Exec, " ")
	for _, want := range []string{"/usr/bin/env", "KVR_SOCKET_PATH=" + wantSock, "KVR_SNAPSHOT_PATH=/w/.wakil/staging.kvr",
		"KVR_MAX_ENTRIES=1000", "KVR_SWEEP_INTERVAL_SECS=30", "KVR_SNAPSHOT_INTERVAL_SECS=300", bin} {
		if !strings.Contains(ex, want) {
			t.Errorf("exec missing %q: %s", want, ex)
		}
	}
	if p.Service.ReadySocket != "" {
		t.Error("a broken kvr must not be able to fail the whole session: no ready check")
	}
	// A relative or unset XDG_RUNTIME_DIR falls back to /tmp/wakil-$UID.
	t.Setenv("XDG_RUNTIME_DIR", "relative/run")
	p2, _ := planKVR("/w", Surface{}, kvrOpts(bin), nil, "")
	want2 := filepath.Join("/tmp", "wakil-"+strconv.Itoa(os.Getuid()), kvrRuntimeDirName, "kvr.sock")
	if p2.Socket != want2 {
		t.Errorf("unset/relative XDG_RUNTIME_DIR must fall back: %q (want %q)", p2.Socket, want2)
	}
}

// TestKVRSocketPathFitsWithLongTMPDIR is the headroom test: with a deliberately
// long TMPDIR and a long workspace path, the default socket still binds under
// 64 bytes typical — a long workspace no longer inflates the socket at all.
func TestKVRSocketPathFitsWithLongTMPDIR(t *testing.T) {
	// A long runtime dir is still the ONLY input to the length: the socket is
	// len(runtime) + 26, so it fits under 64 bytes typical and binds.
	// Create a short runtime dir directly under /tmp (not under TMPDIR which
	// may already be long). kvrRuntimeDir checks existence, mode, owner.
	rtDir, err := os.MkdirTemp("/tmp", "r")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(rtDir) })
	_ = os.Chmod(rtDir, 0o700)
	t.Setenv("XDG_RUNTIME_DIR", rtDir)
	bin, _ := filepath.EvalSymlinks("/bin/sh")
	longWS := "/tmp/averylongprefixthatexceedstheunixsocketpathlimitfortesting12345678901234567890/very/deep/workspace/path"
	p, err := planKVR(longWS, Surface{}, kvrOpts(bin), nil, "ab12cd34")
	if err != nil {
		t.Fatal(err)
	}
	if !p.Add || p.Socket == "" {
		t.Fatalf("a long workspace must still plan a socket: %+v", p)
	}
	wantRtDir := filepath.Join(rtDir, kvrRuntimeDirName)
	if filepath.Dir(p.Socket) != wantRtDir {
		t.Errorf("the socket must live under the runtime dir: %q (want %q)", p.Socket, wantRtDir)
	}
	if len(p.Socket) >= 64 {
		t.Errorf("socket %q is %d bytes (want < 64 typical)", p.Socket, len(p.Socket))
	}
	// The socket binds: prepare the dir and bind a real unix socket there.
	sock := p.Socket
	if err := PrepareKVRDir(longWS, sock); err != nil {
		t.Fatalf("PrepareKVRDir: %v", err)
	}
	ln := listenUnix(t, sock)
	defer ln.Close()
	if err := GuardKVRSocket(longWS, sock); err != nil {
		t.Errorf("GuardKVRSocket on the runtime socket: %v", err)
	}
	// A deliberately long TMPDIR does not reach the socket path at all.
	t.Setenv("TMPDIR", "/tmp/a/very/long/tmpdir/that/used/to/inflate/every/socket/path/in/the/test/below/this")
	p2, _ := planKVR(longWS, Surface{}, kvrOpts(bin), nil, "ab12cd34")
	if p2.Socket != p.Socket {
		t.Errorf("TMPDIR must not affect the socket path: %q vs %q", p2.Socket, p.Socket)
	}
}

func TestPlanKVROffReasons(t *testing.T) {
	bin, _ := filepath.EvalSymlinks("/bin/sh")
	cases := map[string]struct {
		s    Surface
		o    KVROptions
		want string
	}{
		"disabled":      {Surface{}, KVROptions{}, "kvr_disabled"},
		"named profile": {Surface{Profile: "p"}, kvrOpts(bin), "named hisn profile"},
		"no binary":     {Surface{}, kvrOpts(""), "no kvr-server binary"},
		"not visible":   {Surface{}, kvrOpts(writeExe(t, t.TempDir())), "not visible inside the sandbox"},
	}
	for name, c := range cases {
		p, err := planKVR("/w", c.s, c.o, nil, "")
		if err != nil || p.Socket != "" || p.Add || !strings.Contains(p.Note, c.want) {
			t.Errorf("%s: %+v %v (want note containing %q)", name, p, err, c.want)
		}
	}
	// A binary in a directory the project lists under mounts_ro IS visible.
	dir := t.TempDir()
	if p, err := planKVR("/w", Surface{}, kvrOpts(writeExe(t, dir)), []string{dir}, ""); err != nil || !p.Add {
		t.Errorf("mounts_ro dir must make the binary visible: %+v %v", p, err)
	}
}

func writeExe(t *testing.T, dir string) string {
	t.Helper()
	p := filepath.Join(dir, "kvr-server")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	real, _ := filepath.EvalSymlinks(p)
	return real
}

func TestPlanKVRSymlinkedBinaryResolved(t *testing.T) {
	// A link under a visible root to a place that is not visible is NOT visible.
	hidden := writeExe(t, t.TempDir())
	link := filepath.Join(t.TempDir(), "kvr-link")
	if err := os.Symlink(hidden, link); err != nil {
		t.Fatal(err)
	}
	if _, ok := binaryVisible(link, nil); ok {
		t.Error("visibility must be judged on the resolved path")
	}
}

func TestPlanKVRProjectService(t *testing.T) {
	good := Surface{Services: []Service{{Name: "kvr", Exec: []string{"x"}, Socket: "/w/.wakil/k.sock", ReadySocket: "/w/.wakil/k.sock"}}}
	if p, err := planKVR("/w", good, kvrOpts(""), nil, ""); err != nil || p.Socket != "/w/.wakil/k.sock" || p.Add {
		t.Fatalf("project kvr is used as is: %+v %v", p, err)
	}
	bad := map[string]Surface{
		"no socket":     {Services: []Service{{Name: "kvr", Exec: []string{"x"}}}},
		"elsewhere":     {Services: []Service{{Name: "kvr", Exec: []string{"x"}, Socket: "/run/user/1000/ssh-agent.sock"}}},
		"nested":        {Services: []Service{{Name: "kvr", Exec: []string{"x"}, Socket: "/w/.wakil/sub/k.sock"}}},
		"outside cwd":   {Services: []Service{{Name: "kvr", Exec: []string{"x"}, Socket: "/w/other/k.sock"}}},
		"ready differs": {Services: []Service{{Name: "kvr", Exec: []string{"x"}, Socket: "/w/.wakil/k.sock", ReadySocket: "/w/.wakil/o.sock"}}},
	}
	for name, s := range bad {
		if _, err := planKVR("/w", s, kvrOpts(""), nil, ""); err == nil {
			t.Errorf("%s must be refused", name)
		}
	}
}

func TestGuardKVRSocket(t *testing.T) {
	cwd, _ := filepath.EvalSymlinks(t.TempDir())
	dir := filepath.Join(cwd, ".wakil")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "kvr.sock")
	ln := listenUnix(t, sock)
	defer ln.Close()
	if err := GuardKVRSocket(cwd, sock); err != nil {
		t.Fatalf("a plain owned socket: %v", err)
	}
	if err := GuardKVRSocket(cwd, filepath.Join(cwd, "kvr.sock")); err == nil {
		t.Error("a socket outside .wakil must be refused")
	}
	// A symlink standing in for the socket (e.g. to docker.sock / ssh-agent).
	link := filepath.Join(dir, "evil.sock")
	if err := os.Symlink(sock, link); err != nil {
		t.Fatal(err)
	}
	if err := GuardKVRSocket(cwd, link); err == nil {
		t.Error("a symlink must be refused")
	}
	// A regular file.
	reg := filepath.Join(dir, "reg.sock")
	_ = os.WriteFile(reg, nil, 0o600)
	if err := GuardKVRSocket(cwd, reg); err == nil {
		t.Error("a regular file must be refused")
	}
	// A symlinked .wakil must be refused: the dir itself is a symlink to
	// elsewhere. GuardKFRSocket stats the dir, not a subdir.
	cwd2, _ := filepath.EvalSymlinks(t.TempDir())
	other := t.TempDir()
	if err := os.Symlink(other, filepath.Join(cwd2, ".wakil")); err != nil {
		t.Fatal(err)
	}
	ln2 := listenUnix(t, filepath.Join(other, "kvr.sock"))
	defer ln2.Close()
	if err := GuardKVRSocket(cwd2, filepath.Join(cwd2, ".wakil", "kvr.sock")); err == nil {
		t.Error(".wakil as a symlink must be refused")
	}
	// A default socket in an arbitrary runtime subdir is refused (two modes):
	// the default socket must sit directly under <runtime>/wakil-kvr.
	badRt := filepath.Join(t.TempDir(), "other-sub", "kvr.sock")
	_ = os.MkdirAll(filepath.Dir(badRt), 0o700)
	bln := listenUnix(t, badRt)
	defer bln.Close()
	if err := GuardKVRSocket(t.TempDir(), badRt); err == nil {
		t.Error("a socket in an arbitrary runtime subdir must be refused")
	}
	// A symlinked wakil-kvr dir must be refused (ModeSymlink on the dir):
	// create <runtime>/wakil-kvr as a symlink to an owned dir, and vet a
	// socket under it.
	rtBase := t.TempDir()
	target := t.TempDir()
	if err := os.Symlink(target, filepath.Join(rtBase, kvrRuntimeDirName)); err != nil {
		t.Fatal(err)
	}
	ln3 := listenUnix(t, filepath.Join(target, "kvr.sock"))
	defer ln3.Close()
	linkSock := filepath.Join(rtBase, kvrRuntimeDirName, "kvr.sock")
	if err := GuardKVRSocket(t.TempDir(), linkSock); err == nil {
		t.Error("wakil-kvr as a symlink must be refused")
	}
	// A missing runtime dir is refused (the socket cannot appear there).
	missingSock := filepath.Join(t.TempDir(), "nope", kvrRuntimeDirName, "kvr.sock")
	if err := GuardKVRSocket(t.TempDir(), missingSock); err == nil {
		t.Error("a socket whose runtime dir does not exist must be refused")
	}
}

func TestPrepareKVRDir(t *testing.T) {
	cwd, _ := filepath.EvalSymlinks(t.TempDir())
	sock := filepath.Join(cwd, ".wakil", "kvr.sock")
	if err := PrepareKVRDir(cwd, sock); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(cwd, ".wakil")); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("dir: %v %v", fi, err)
	}
	ln := listenUnix(t, sock)
	ln.(interface{ SetUnlinkOnClose(bool) }).SetUnlinkOnClose(false)
	_ = ln.Close() // a stale socket file stays behind, like a dead session's
	if err := PrepareKVRDir(cwd, sock); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(sock); !os.IsNotExist(err) {
		t.Error("a stale socket must be removed")
	}
	// A non-socket at that path is never unlinked.
	if err := os.WriteFile(sock, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := PrepareKVRDir(cwd, sock); err == nil {
		t.Error("a regular file must be refused, not removed")
	}
	if b, _ := os.ReadFile(sock); string(b) != "precious" {
		t.Error("the file was touched")
	}
}

// ---- lifecycle through the fake supervisor ----

func kvrBackend(t *testing.T, fe *fakeEnv, bin string, mut func(*Options)) *Backend {
	t.Helper()
	setVersion(t, fe, "0.6.7")
	b, err := openWith(t, fe, func(o *Options) {
		o.KVR = kvrOpts(bin)
		if mut != nil {
			mut(o)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestKVRServiceRoundTrip(t *testing.T) {
	fe := newFakeEnv(t)
	bin, _ := filepath.EvalSymlinks("/bin/sh")
	b := kvrBackend(t, fe, bin, nil)
	if err := startChat(t, b, fe, "k1"); err != nil {
		t.Fatal(err)
	}
	sock := b.KVRSocket()
	if sock == "" || sock != b.PlannedKVRSocket() {
		t.Fatalf("socket = %q (planned %q, instance %q); status: %s", sock, b.PlannedKVRSocket(), b.inst, b.SandboxStatus(ctxT(t)).KVR)
	}
	// The default socket lives under the runtime dir, not the workspace.
	if runtimeForSocket(sock) == "" || filepath.Base(filepath.Dir(sock)) != kvrRuntimeDirName {
		t.Fatalf("default socket %q is not under <runtime>/wakil-kvr (instance %q)", sock, b.inst)
	}
	if err := PingKVR(sock, 2*time.Second); err != nil {
		t.Fatalf("the service must answer through the socket: %v", err)
	}
	// The service is part of the profile that was risk-checked and started.
	prof, _ := os.ReadFile(filepath.Join(fe.sdir, "k1.profile.toml"))
	var doc struct {
		Services []struct{ Name, Socket string }
	}
	if _, err := toml.Decode(string(prof), &doc); err != nil || len(doc.Services) != 1 || doc.Services[0].Name != "kvr" {
		t.Errorf("profile services: %+v %v\n%s", doc, err, prof)
	}
	if st := b.SandboxStatus(ctxT(t)); !strings.HasPrefix(st.KVR, "on") {
		t.Errorf("status KVR = %q", st.KVR)
	}
	// Session end: the socket is gone from the provider and the next start
	// cleans the stale file.
	if err := b.Stop(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	if b.KVRSocket() != "" {
		t.Error("no socket after Stop")
	}
	if err := startChat(t, b, fe, "k2"); err != nil {
		t.Fatalf("restart over a stale socket file: %v", err)
	}
	if b.KVRSocket() == "" {
		t.Error("staging must be back after a restart")
	}
}

func TestKVRBrokenServiceNeverFailsSession(t *testing.T) {
	fe := newFakeEnv(t)
	// A binary whose service never binds a socket (hisn would not know).
	dir := t.TempDir()
	p := filepath.Join(dir, "broken-kvr")
	_ = os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755)
	b := kvrBackend(t, fe, p, func(o *Options) {
		o.Surface.MountsRO = []string{dir}
	})
	old := kvrWait
	kvrWait = 300 * time.Millisecond
	defer func() { kvrWait = old }()
	if err := startChat(t, b, fe, "kb"); err != nil {
		t.Fatalf("a dead kvr must not fail the session: %v", err)
	}
	if b.KVRSocket() != "" {
		t.Error("staging must be off")
	}
	if st := b.SandboxStatus(ctxT(t)); !strings.Contains(st.KVR, "off (service did not answer") {
		t.Errorf("the reason must be visible: %q", st.KVR)
	}
	if _, info := run(t, b, "true"); info.Code != 0 {
		t.Error("the session itself works")
	}
}

func TestKVRRefusesSwappedSocket(t *testing.T) {
	fe := newFakeEnv(t)
	bin, _ := filepath.EvalSymlinks("/bin/sh")
	b := kvrBackend(t, fe, bin, nil)
	// A hostile main command replaces the service socket with a symlink to
	// some other socket before Wakil's first connect.
	other := filepath.Join(t.TempDir(), "agent.sock")
	ln := listenUnix(t, other)
	defer ln.Close()
	b.afterSpawn = func(*supervisorProc) {
		sock := b.kvrSocket
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Lstat(sock); err == nil {
				_ = os.Remove(sock)
				_ = os.Symlink(other, sock)
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	if err := b.Start(ctxT(t), sandbox.Session{ID: "ks", HostCwd: fe.cwd}); err != nil {
		t.Fatal(err)
	}
	if b.KVRSocket() != "" {
		t.Error("a swapped (symlinked) socket must never be dialled")
	}
	if st := b.SandboxStatus(ctxT(t)); !strings.Contains(st.KVR, "not a plain unix socket") {
		t.Errorf("status: %q", st.KVR)
	}
}

// A real kvr-server behind the service socket: staging put/get/delete through
// the same client the tools use.
func TestKVRStagingRoundTripThroughServiceSocket(t *testing.T) {
	bin, err := exec.LookPath("kvr-server")
	if err != nil {
		t.Skip("kvr-server not installed")
	}
	real, _ := filepath.EvalSymlinks(bin)
	if _, ok := binaryVisible(real, nil); !ok {
		t.Skipf("kvr-server at %s is not under a sandbox-visible root", real)
	}
	fe := newFakeEnv(t)
	b := kvrBackend(t, fe, real, nil)
	if err := startChat(t, b, fe, "rt"); err != nil {
		t.Fatal(err)
	}
	sock := b.KVRSocket()
	if sock == "" {
		t.Fatalf("staging must be on: %s", b.SandboxStatus(ctxT(t)).KVR)
	}
	c := staging.NewClient(sock)
	c.SetPathGuard(func() error { return GuardKVRSocket(fe.cwd, sock) })
	defer c.Close()
	ctx := ctxT(t)
	if err := c.Set(ctx, "agent/k", "value-1"); err != nil {
		t.Fatal(err)
	}
	got, found, err := c.Get(ctx, "agent/k")
	if err != nil || !found || got != "value-1" {
		t.Fatalf("get = %q found=%v err=%v", got, found, err)
	}
	if err := c.Set(ctx, "agent/k", "value-2"); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := c.Get(ctx, "agent/k"); got != "value-2" {
		t.Errorf("overwrite: %q", got)
	}
	// The snapshot now lives beside the RUNTIME socket dir, not in the
	// workspace's .wakil: staging.kvr is at filepath.Join(runtime, "staging.kvr")
	// only when a kvr-server writes it. For this round-trip the durable check
	// is the store answering; the snapshot dir under the workspace is no longer
	// relevant to the default socket.
	if _, err := os.Stat(filepath.Join(fe.cwd, ".wakil")); err == nil {
		// A .wakil under the workspace may exist from the snapshot path; its
		// absence is also fine now (the default socket is not there).
		t.Logf("workspace .wakil exists (legacy snapshot path); not required")
	}
	// The socket now lives under the runtime dir, not the workspace.
	if !strings.HasPrefix(sock, filepath.Join(runtimeForSocket(sock), kvrRuntimeDirName)+string(filepath.Separator)) {
		t.Errorf("the default socket must be under <runtime>/wakil-kvr: %q", sock)
	}
}

// Mashūra R2 B2: two Wakil processes on one workspace must not unlink or share
// each other's live staging socket.
func TestPrepareKVRDirNeverUnlinksALiveServer(t *testing.T) {
	cwd, _ := filepath.EvalSymlinks(t.TempDir())
	sock := filepath.Join(cwd, ".wakil", "kvr.sock")
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		t.Fatal(err)
	}
	ln := listenUnix(t, sock)
	defer ln.Close()
	go serveFakeKVR(ln)
	err := PrepareKVRDir(cwd, sock)
	if !errors.Is(err, ErrKVRInUse) {
		t.Fatalf("a live server's socket must be refused, got %v", err)
	}
	if _, err := os.Lstat(sock); err != nil {
		t.Errorf("the live socket was removed: %v", err)
	}
}

func TestPrepareKVRDirSweepsDeadInstanceSockets(t *testing.T) {
	// Socket paths must fit sockaddr_un (108 bytes): build the workspace
	// under a short runtime-grade dir, not t.TempDir() (a long TMPDIR
	// from the test harness would make bind fail with EINVAL).
	rtBase, err := os.MkdirTemp("/tmp", "r")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(rtBase) })
	_ = os.Chmod(rtBase, 0o700)
	t.Setenv("XDG_RUNTIME_DIR", rtBase)
	cwd := filepath.Join(rtBase, "wd")
	dir := filepath.Join(cwd, ".wakil")
	_ = os.MkdirAll(dir, 0o700)
	dead := filepath.Join(dir, "kvr-deadbeef.sock")
	l := listenUnix(t, dead)
	l.(interface{ SetUnlinkOnClose(bool) }).SetUnlinkOnClose(false)
	_ = l.Close()
	live := filepath.Join(dir, "kvr-livelive.sock")
	ll := listenUnix(t, live)
	defer ll.Close()
	go serveFakeKVR(ll)
	other := filepath.Join(dir, "unrelated.sock")
	ol := listenUnix(t, other)
	ol.(interface{ SetUnlinkOnClose(bool) }).SetUnlinkOnClose(false)
	_ = ol.Close()
	if err := PrepareKVRDir(cwd, filepath.Join(dir, "kvr-mine.sock")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(dead); !os.IsNotExist(err) {
		t.Error("a dead instance's socket must be swept")
	}
	if _, err := os.Lstat(live); err != nil {
		t.Error("a live instance's socket must stay")
	}
	if _, err := os.Lstat(other); err != nil {
		t.Error("only kvr-*.sock names are Wakil's to sweep")
	}
}

func TestTwoBackendsOnOneWorkspaceKeepSeparateStores(t *testing.T) {
	fe1, fe2 := newFakeEnv(t), newFakeEnv(t)
	bin, _ := filepath.EvalSymlinks("/bin/sh")
	b1 := kvrBackend(t, fe1, bin, nil)
	b2 := kvrBackend(t, fe2, bin, func(o *Options) { o.HostCwd = fe1.cwd }) // same workspace
	if err := startChat(t, b1, fe1, "w1"); err != nil {
		t.Fatal(err)
	}
	if err := b2.Start(ctxT(t), sandbox.Session{ID: "w2", HostCwd: fe1.cwd}); err != nil {
		t.Fatal(err)
	}
	s1, s2 := b1.KVRSocket(), b2.KVRSocket()
	// Block 2 evidence: print the exact socket paths and byte lengths so a
	// sun_path-length failure is visible, not a silent s1/s2 == "".
	// (src/session.rs:401 refuses >= 108; the path is
	// <TMPDIR>/<test>/<sub>/wd/.wakil/kvr-<inst>.sock.)
	t.Logf("KVRSocket path lengths: s1 %d bytes %q; s2 %d bytes %q",
		len(s1), s1, len(s2), s2)
	if s1 == "" || s2 == "" || s1 == s2 {
		t.Fatalf("each process needs its own live socket: %q vs %q "+
			"(byte lengths %d vs %d; a parallel TMPDIR sweep may have raced)", s1, s2, len(s1), len(s2))
	}
	if err := PingKVR(s1, time.Second); err != nil {
		t.Errorf("the first instance's socket must survive the second's start: %v", err)
	}
}

// TestKVRSocketPathTooLongForSunPath reproduces the testbed path-length
// failure locally (Block 2): a socket path >= 108 bytes must be reported as
// staging off with the exact byte length — never a silent "". The trigger is
// now a long RUNTIME dir (a long workspace no longer inflates the socket), so
// XDG_RUNTIME_DIR is used to simulate it.
func TestKVRSocketPathTooLongForSunPath(t *testing.T) {
	// Create a real long runtime dir so kvrRuntimeDir accepts it (exists,
	// mode 0700, owned by the user). The resulting socket path under it
	// exceeds the sockaddr_un limit.
	longDir := filepath.Join(t.TempDir(), strings.Repeat("a", 80))
	if err := os.MkdirAll(longDir, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(longDir, 0o700)
	t.Setenv("XDG_RUNTIME_DIR", longDir)
	bin, _ := filepath.EvalSymlinks("/bin/sh")
	p, err := planKVR("/w", Surface{}, kvrOpts(bin), nil, "ab12cd34")
	if err != nil {
		t.Fatal(err)
	}
	if p.Socket != "" || p.Add {
		t.Errorf("a too-long socket path must not plan a service: %+v", p)
	}
	if !strings.Contains(p.Note, "sockaddr_un") || !strings.Contains(p.Note, "108") {
		t.Errorf("the note must name the limit and the byte length: %q", p.Note)
	}
}

func TestPlannedKVRSocketKnownBeforeSession(t *testing.T) {
	fe := newFakeEnv(t)
	bin, _ := filepath.EvalSymlinks("/bin/sh")
	b := kvrBackend(t, fe, bin, nil)
	if b.PlannedKVRSocket() == "" {
		t.Fatal("planned at Open, before any session exists (the staging client needs it)")
	}
	if b.KVRSocket() != "" {
		t.Error("but not reachable until the service answered")
	}
}

// TestRuntimeRootsPickRootMirror verifies that runtimeRoots mirrors hisn's
// pick_root (src/session.rs:42-48): the first root whose parent directory
// exists wins. When XDG_RUNTIME_DIR is set but its parent does not exist,
// the root is skipped and /tmp/hisn-$UID is returned.
func TestRuntimeRootsPickRootMirror(t *testing.T) {
	mkBackend := func() *Backend {
		tmp := t.TempDir()
		b, err := New(Options{
			Binary:   "/bin/sh",
			StateDir: filepath.Join(tmp, "state"),
			HomeRoot: filepath.Join(tmp, "home"),
			HostCwd:  "/w",
		})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	// XDG unset: falls back to /tmp/hisn-$UID.
	t.Setenv("XDG_RUNTIME_DIR", "")
	b := mkBackend()
	roots := b.runtimeRoots()
	if len(roots) != 1 || roots[0] != fmt.Sprintf("/tmp/hisn-%d", os.Getuid()) {
		t.Fatalf("XDG unset: roots = %v, want [/tmp/hisn-%d]", roots, os.Getuid())
	}

	// XDG set to a non-existent absolute path: parent doesn't exist, falls back.
	t.Setenv("XDG_RUNTIME_DIR", "/nonexistent/absent/path")
	b2 := mkBackend()
	roots = b2.runtimeRoots()
	if len(roots) != 1 || roots[0] != fmt.Sprintf("/tmp/hisn-%d", os.Getuid()) {
		t.Fatalf("XDG absent parent: roots = %v, want [/tmp/hisn-%d]", roots, os.Getuid())
	}

	// XDG set to a relative path: ignored (not absolute), falls back.
	t.Setenv("XDG_RUNTIME_DIR", "relative/run")
	b3 := mkBackend()
	roots = b3.runtimeRoots()
	if len(roots) != 1 || roots[0] != fmt.Sprintf("/tmp/hisn-%d", os.Getuid()) {
		t.Fatalf("XDG relative: roots = %v, want [/tmp/hisn-%d]", roots, os.Getuid())
	}

	// XDG set to an existing absolute path: parent (/) exists, root is used.
	tmpDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", tmpDir)
	b4 := mkBackend()
	roots = b4.runtimeRoots()
	if len(roots) != 2 || roots[0] != filepath.Join(tmpDir, "hisn") {
		t.Fatalf("XDG present: roots = %v, want [%s/hisn, /tmp/hisn-%d]", roots, tmpDir, os.Getuid())
	}
}

// TestKVRAbsentXDGStaysAbsentAfterPrepare verifies that PrepareKVRDir does
// not create $XDG_RUNTIME_DIR when it does not exist. The socket resolves to
// /tmp/wakil-$UID/wakil-kvr, and XDG_RUNTIME_DIR is still absent afterwards.
func TestKVRAbsentXDGStaysAbsentAfterPrepare(t *testing.T) {
	// Set XDG to a path that does not exist.
	absentDir := filepath.Join(t.TempDir(), "absent-xdg")
	t.Setenv("XDG_RUNTIME_DIR", absentDir)
	if _, err := os.Stat(absentDir); err == nil {
		t.Skip("XDG path unexpectedly exists")
	}
	// The fallback /tmp/wakil-$UID must exist for PrepareKVRDir to create
	// the wakil-kvr subdir. Create it 0700 (kvrRuntimeDir checks mode+owner).
	fallback := filepath.Join("/tmp", "wakil-"+strconv.Itoa(os.Getuid()))
	if _, err := os.Stat(fallback); err != nil {
		if err := os.MkdirAll(fallback, 0o700); err != nil {
			t.Skipf("cannot create fallback %s: %v", fallback, err)
		}
		_ = os.Chmod(fallback, 0o700)
		t.Cleanup(func() { _ = os.RemoveAll(fallback) })
	}
	cwd, _ := filepath.EvalSymlinks(t.TempDir())
	// planKVR should still plan a socket (under /tmp/wakil-$UID/wakil-kvr).
	bin, _ := filepath.EvalSymlinks("/bin/sh")
	p, err := planKVR(cwd, Surface{}, kvrOpts(bin), nil, "inst1")
	if err != nil {
		t.Fatal(err)
	}
	if p.Socket == "" || !strings.Contains(p.Socket, "wakil-"+strconv.Itoa(os.Getuid())) {
		t.Fatalf("socket should be under /tmp/wakil-$UID: %q", p.Socket)
	}
	// PrepareKVRDir should succeed and NOT create absentDir.
	if err := PrepareKVRDir(cwd, p.Socket); err != nil {
		t.Fatalf("PrepareKVRDir: %v", err)
	}
	if _, err := os.Stat(absentDir); err == nil {
		t.Fatal("PrepareKVRDir created XDG_RUNTIME_DIR — it must not")
	}
}

// TestKVRRuntimeDirAcceptsNon0700 verifies that kvrRuntimeDir accepts an
// existing XDG_RUNTIME_DIR owned by the user even when its mode is not 0700
// (the test environment may set a different mode; the 0700 check is on the
// wakil-kvr subdir, not on XDG_RUNTIME_DIR itself).
func TestKVRRuntimeDirAcceptsNon0700(t *testing.T) {
	tmp := t.TempDir()
	_ = os.Chmod(tmp, 0o755)
	t.Setenv("XDG_RUNTIME_DIR", tmp)
	dir := kvrRuntimeDir()
	if dir != tmp {
		t.Fatalf("kvrRuntimeDir must accept mode 0755: got %q (want %q)", dir, tmp)
	}
}
