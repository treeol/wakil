package hisn

// Parser-parity test (Block 3): every flag combination Wakil passes to
// real hisn 0.6.7 must parse on the real binary. The test reuses the
// argv table from the plan (§6.4) and runs each against the real
// binary's argument parser via cheap dry invocations (empty-workspace
// --info, --wait 0 slices, nonexistent sessions), failing if the real
// binary rejects with a clap error. Skips cleanly without the 0.6.7
// binary at .tmp/hisn-0.6.7/hisn-x86_64-linux-gnu.

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// CLI-parity cases: (subcommand, argv) the detached path produces.
// Each is a real call shape modulo a nonexistent session/exec id,
// which fails at the runtime layer, not the parser — that's the point:
// we only assert the parser accepts.
type cliCase struct {
	name string
	args []string
	// rejectAtParse, when non-empty, is a substring that must NOT
	// appear (clap-style rejection). Runtime errors are fine.
}

func cliParityCases() []cliCase {
	return []cliCase{
		{"exec-detach", []string{"exec", "--session", "test-session-1", "--detach", "--client", "wakil", "--cwd", "/tmp", "--", "true"}},
		{"exec-status", []string{"exec-status", "--session", "test-session-1", "--exec", "e-1", "--incarnation", "1", "--json"}},
		{"exec-output", []string{"exec-output", "--session", "test-session-1", "--exec", "e-1", "--incarnation", "1", "--json"}},
		{"exec-output-offset", []string{"exec-output", "--session", "test-session-1", "--exec", "e-1", "--incarnation", "1", "--offset", "8", "--json"}},
		{"exec-signal", []string{"exec-signal", "--session", "test-session-1", "--exec", "e-1", "--incarnation", "1", "--signal", "TERM"}},
		{"journal-cursor", []string{"journal", "--info", "--workspace", "/tmp/wakil-parity-probe"}},
		{"journal-wait", []string{"journal", "--after-wseq", "0", "--wait", "0", "--session", "test-session-1", "--json"}},
		{"journal-wait-workspace", []string{"journal", "--after-wseq", "0", "--wait", "0", "--workspace", "/tmp/wakil-parity-probe", "--session", "test-session-1", "--json"}},
		{"journal-info-session", []string{"journal", "--info", "--session", "test-session-1"}},                                  // must be REJECTED by the parser
		{"journal-wait-no-wseq", []string{"journal", "--wait", "0"}},                                                            // must be REJECTED
		{"exec-json", []string{"exec", "--session", "test-session-1", "--detach", "--client", "wakil", "--json", "--", "true"}}, // must be REJECTED
		{"capabilities", []string{"capabilities", "--json"}},
	}
}

func TestCLIParity_RealHIsnParserAcceptsWakilCalls(t *testing.T) {
	var bin string
	if override := os.Getenv("WAKIL_HISN_BIN"); override != "" {
		bin = override
	} else {
		abs, err := filepath.Abs(filepath.Join("..", "..", "..", ".tmp", "hisn-0.6.7", "hisn-x86_64-linux-gnu"))
		if err != nil {
			t.Skip("cannot resolve binary path")
		}
		bin = abs
	}
	if _, err := os.Stat(bin); err != nil {
		t.Skip("0.6.7 binary not present (download into .tmp/hisn-0.6.7 to run the parity test)")
	}
	// Must be a real file (not a symlink into a fake).
	if st, err := os.Lstat(bin); err != nil || st.Size() < 1_000_000 {
		t.Skip("0.6.7 binary unavailable or too small to be the real hisn")
	}
	for _, tc := range cliParityCases() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		cmd := exec.CommandContext(ctx, bin, tc.args...)
		cmd.Dir = t.TempDir() // a first-class cwd; --workspace points at a fresh empty dir for info cases
		var out, serr bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &serr
		runErr := cmd.Run()
		cancel()
		combined := (out.String() + serr.String())
		// clap-style rejection: exit status 2 plus an error: prefix.
		exitCode := 0
		if ee := new(exec.ExitError); errors.As(runErr, &ee) {
			exitCode = ee.ExitCode()
		}
		rejected := exitCode == 2 &&
			(strings.HasPrefix(strings.TrimSpace(serr.String()), "error:") ||
				strings.Contains(serr.String(), "required arguments were not provided"))
		switch tc.name {
		case "journal-info-session", "journal-wait-no-wseq", "exec-json":
			if !rejected {
				t.Errorf("%s: real parser did NOT reject (should reject): %s", tc.name, combined)
			}
			continue
		}
		if rejected {
			t.Errorf("%s: real parser REJECTED a Wakil call shape: %s", tc.name, combined)
		}
	}
}
