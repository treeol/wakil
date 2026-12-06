package exec

import (
	"strings"
	"testing"
)

// TestTmpdirUnderSessionHome verifies TMPDIR and CARGO_TARGET_DIR point at
// the disk-backed session home (/home/user/tmp) rather than the 4g /tmp
// tmpfs, and that the /tmp tmpfs flag itself is unchanged.
func TestTmpdirUnderSessionHome(t *testing.T) {
	homeArgs := sandboxHomeArgs("/home/test/.wakil/sandbox-home", 1000, 1000)
	// Compose the full docker run args the way NewDockerExecutor does, so the
	// /tmp tmpfs check covers the same flag set.
	args := append([]string{"run", "-d"}, dockerHardeningArgs(DockerOpts{})...)
	args = append(args, homeArgs...)

	// Assert TMPDIR / CARGO_TARGET_DIR appear as "-e <pair>" pairs.
	wantEnv := []string{
		"TMPDIR=/home/user/tmp",
		"CARGO_TARGET_DIR=/home/user/tmp/cargo-target",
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

	// The /tmp tmpfs (dockerHardeningArgs) is unchanged behavior.
	if joined := strings.Join(args, " "); !strings.Contains(joined, "--tmpfs=/tmp:rw,exec,nosuid,nodev,size=4g") {
		t.Errorf("expected /tmp tmpfs flag unchanged\ngot: %s", joined)
	}
}
