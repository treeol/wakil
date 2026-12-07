package exec

import (
	"strings"
	"testing"
)

// TestTmpdirUnderSessionHome verifies TMPDIR points at the disk-backed
// session home (/home/user/tmp) rather than the 4g /tmp tmpfs, that
// CARGO_TARGET_DIR is deliberately NOT redirected (addendum decision 3 —
// the bind mount is shared across workspaces), and a host-set TMPDIR is
// NOT passed through (host paths do not exist inside the container).
func TestTmpdirUnderSessionHome(t *testing.T) {
	homeArgs := sandboxHomeArgs("/home/test/.wakil/sandbox-home", 1000, 1000, "/home/user/tmp")
	// Compose the full docker run args the way NewDockerExecutor does, so the
	// /tmp tmpfs check covers the same flag set.
	args := append([]string{"run", "-d"}, dockerHardeningArgs(DockerOpts{})...)
	args = append(args, homeArgs...)

	// Assert TMPDIR appears as a "-e <pair>" pair; CARGO_TARGET_DIR
	// must NOT appear (addendum decision 3).
	wantEnv := []string{
		"TMPDIR=/home/user/tmp",
	}
	for _, want := range wantEnv {
		found := false
		for i, a := range args {
			if a == "-e" && i+1 < len(args) && args[i+1] == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing -e %s pair\ngot: %s", want, strings.Join(args, " "))
		}
	}

	// CARGO_TARGET_DIR must not be redirected (addendum decision 3).
	if joined := strings.Join(args, " "); strings.Contains(joined, "CARGO_TARGET_DIR") {
		t.Errorf("CARGO_TARGET_DIR must not be set\ngot: %s", joined)
	}

	// A host-set TMPDIR must NOT leak into the container (host paths
	// do not exist in-container); the disk-backed path always wins.
	t.Setenv("TMPDIR", "/run/user/1000/host-only")
	hostArgs := sandboxHomeArgs("/home/test/.wakil/sandbox-home", 1000, 1000, "/home/user/tmp")
	joined := strings.Join(hostArgs, " ")
	if strings.Contains(joined, "host-only") {
		t.Errorf("host TMPDIR must not leak into the container args\ngot: %s", joined)
	}
	if !strings.Contains(joined, "-e TMPDIR=/home/user/tmp") {
		t.Errorf("expected -e TMPDIR=/home/user/tmp\ngot: %s", joined)
	}

	// The /tmp tmpfs (dockerHardeningArgs) is unchanged behavior.
	if joined := strings.Join(args, " "); !strings.Contains(joined, "--tmpfs=/tmp:rw,exec,nosuid,nodev,size=4g") {
		t.Errorf("expected /tmp tmpfs flag unchanged\ngot: %s", joined)
	}
}

// TestTmpdirFallbackKeepsHomeArgs pins that a failed tmp-dir creation drops
// only the TMPDIR redirect: the user, home bind mount and env stay exactly
// as v0.8.25 (which appended them whenever sandboxHome itself existed).
func TestTmpdirFallbackKeepsHomeArgs(t *testing.T) {
	args := sandboxHomeArgs("/home/test/.wakil/sandbox-home", 1000, 1000, "")
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"--user 1000:1000",
		"/home/test/.wakil/sandbox-home:/home/user:z",
		"HOME=/home/user",
		"GOPATH=/home/user/go",
		"CARGO_HOME=/home/user/.cargo",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("fallback args missing %q\ngot: %s", want, joined)
		}
	}
	if strings.Contains(joined, "TMPDIR=") {
		t.Errorf("fallback args must not set TMPDIR\ngot: %s", joined)
	}
}
