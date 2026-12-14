package hisn

import (
	"context"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func realHisn072(t *testing.T) string {
	t.Helper()
	bin := os.Getenv("WAKIL_HISN_BIN")
	if bin == "" {
		p, err := osexec.LookPath("hisn")
		if err != nil {
			t.Skip("hisn not found on PATH and WAKIL_HISN_BIN unset")
		}
		bin = p
	}
	out, err := osexec.Command(bin, "--version").Output()
	if err != nil {
		t.Skipf("hisn unusable: %v", err)
	}
	v, err := ParseVersion(string(out))
	if err != nil || !VersionAtLeast(v, [3]int{0, 7, 2}) {
		t.Skipf("hisn >= 0.7.2 required (got %q)", strings.TrimSpace(string(out)))
	}
	if err := osexec.Command(bin, "check").Run(); err != nil {
		t.Skipf("hisn check fails on this host: %v", err)
	}
	return bin
}

func TestIntegrationHisn072StableNameReuse(t *testing.T) {
	bin := realHisn072(t)
	d := realDirs(t, "ws", "home", "out")
	name := "wakil-it-name-reuse"

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cmd1 := osexec.CommandContext(ctx, bin, "run", "--detach", "-v", "--session-id", "wakil-it-s1", "--name", name, "--cwd", d[0])
	if out, err := cmd1.CombinedOutput(); err != nil {
		t.Fatalf("first run failed: %v\n%s", err, out)
	}
	defer func() {
		_ = osexec.Command(bin, "kill", "--session", "wakil-it-s1").Run()
	}()

	cmdStop := osexec.CommandContext(ctx, bin, "stop", "--session", "wakil-it-s1")
	if out, err := cmdStop.CombinedOutput(); err != nil {
		t.Fatalf("stop failed: %v\n%s", err, out)
	}

	cmd2 := osexec.CommandContext(ctx, bin, "run", "--detach", "-v", "--session-id", "wakil-it-s2", "--name", name, "--cwd", d[0])
	out2, err2 := cmd2.CombinedOutput()
	if err2 != nil {
		t.Fatalf("second run with identical name failed (hisn 0.7.2 must allow name reuse after stop): %v\n%s", err2, out2)
	}
	defer func() {
		_ = osexec.Command(bin, "kill", "--session", "wakil-it-s2").Run()
	}()
}

func TestIntegrationHisn072IncarnationMismatch(t *testing.T) {
	bin := realHisn072(t)
	d := realDirs(t, "ws", "home", "out")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cmd := osexec.CommandContext(ctx, bin, "run", "--detach", "-v", "--session-id", "wakil-it-inc", "--cwd", d[0])
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("run failed: %v\n%s", err, out)
	}
	defer func() {
		_ = osexec.Command(bin, "kill", "--session", "wakil-it-inc").Run()
	}()

	cmdStop := osexec.CommandContext(ctx, bin, "stop", "--session", "wakil-it-inc", "--incarnation", "bogus-incarnation-id")
	out, err := cmdStop.CombinedOutput()
	if err == nil {
		t.Fatal("stop with wrong incarnation must fail, got success")
	}
	if !strings.Contains(string(out), "E_INCARNATION_MISMATCH") && !strings.Contains(string(out), "incarnation") {
		t.Fatalf("expected E_INCARNATION_MISMATCH, got: %v\n%s", err, out)
	}

	if he, ok := parseHisnError(string(out)); ok && he.Code != "E_INCARNATION_MISMATCH" {
		t.Errorf("parseHisnError(%q) = %+v, want E_INCARNATION_MISMATCH", string(out), he)
	}
	if !isIncarnationMismatch(string(out), err) {
		t.Errorf("isIncarnationMismatch(%q, %v) = false, want E_INCARNATION_MISMATCH", string(out), err)
	}
}

func TestIntegrationHisn072ScopedPrune(t *testing.T) {
	bin := realHisn072(t)

	rtDir := filepath.Join(t.TempDir(), "rt")
	if err := os.MkdirAll(rtDir, 0700); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cmd := osexec.CommandContext(ctx, bin, "ls", "--prune", "--runtime-root", rtDir, "--name-prefix", "wakil-test-")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("scoped prune failed: %v\n%s", err, out)
	}
}
