package exec

import (
	"strings"
	"testing"
)

// TestSandboxHomeArgs_PerSessionTmpdir verifies that each session gets its
// own TMPDIR subdirectory under /home/user/tmp/, so temp files from one
// session do not leak into another (F14).
func TestSandboxHomeArgs_PerSessionTmpdir(t *testing.T) {
	args1 := sandboxHomeArgs("/home/test/.wakil/sandbox-home", 1000, 1000, "/home/user/tmp/abc123")
	args2 := sandboxHomeArgs("/home/test/.wakil/sandbox-home", 1000, 1000, "/home/user/tmp/def456")

	tmp1 := findTmpdirEnv(args1)
	tmp2 := findTmpdirEnv(args2)

	if tmp1 != "/home/user/tmp/abc123" {
		t.Errorf("session 1 TMPDIR = %q, want /home/user/tmp/abc123", tmp1)
	}
	if tmp2 != "/home/user/tmp/def456" {
		t.Errorf("session 2 TMPDIR = %q, want /home/user/tmp/def456", tmp2)
	}
	if tmp1 == tmp2 {
		t.Errorf("sessions should have different TMPDIR paths, both = %q", tmp1)
	}
}

// TestSandboxHomeArgs_EmptyTmpdirOmitted verifies that an empty tmpDir string
// omits the TMPDIR env var entirely (fallback to container /tmp tmpfs).
func TestSandboxHomeArgs_EmptyTmpdirOmitted(t *testing.T) {
	args := sandboxHomeArgs("/home/test/.wakil/sandbox-home", 1000, 1000, "")
	joined := strings.Join(args, " ")
	if strings.Contains(joined, "TMPDIR=") {
		t.Errorf("empty tmpDir must not set TMPDIR\ngot: %s", joined)
	}
}

// findTmpdirEnv extracts the TMPDIR value from docker args (the string after
// "-e TMPDIR=...").
func findTmpdirEnv(args []string) string {
	for i, a := range args {
		if a == "-e" && i+1 < len(args) {
			val := args[i+1]
			if strings.HasPrefix(val, "TMPDIR=") {
				return strings.TrimPrefix(val, "TMPDIR=")
			}
		}
	}
	return ""
}
