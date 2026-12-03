// Block 3 wiring: the effective-surface GPU strip + one-time hint.

package wiring

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/treeol/wakil/internal/agent"
	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/sandbox/hisn"
	"github.com/treeol/wakil/internal/sandbox/project"
)

func gpuCfg(ws string) config.Config {
	cfg := config.Config{}
	cfg.HostWorkDir = ws
	cfg.WorkDir = ws
	return cfg
}

func TestApplyGPUApprovalStripsUnapproved(t *testing.T) {
	gpuHintOnce.Delete(filepath.Join(os.Getenv("XDG_DATA_HOME"), "wakil", "hisn") + "|" + agent.WorkspaceKey(t.TempDir()))
	ws := t.TempDir()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	s := &hisn.Surface{GPURequested: &hisn.GPURequest{Vendor: "rocm", RenderNodes: []string{"renderD128"}}}
	applyGPUApproval(s, config.Config{HostWorkDir: ws, WorkDir: ws})
	if s.GPU != nil {
		t.Errorf("unapproved GPU must be stripped: %+v", s.GPU)
	}
	// The state dir used by applyGPUApproval is XDG_DATA_HOME/wakil/hisn (via
	// hisnStateDir); the strip must hold whatever the hint state is.
	if strings.Contains(t.Name(), "") && s.GPU != nil {
		t.Error("unapproved must strip")
	}
}

func TestApplyGPUApprovalKeepsApproved(t *testing.T) {
	ws := t.TempDir()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	g := &hisn.GPURequest{Vendor: "rocm", RenderNodes: []string{"renderD128"}}
	key := agent.WorkspaceKey(ws)
	stateDir := filepath.Join(os.Getenv("XDG_DATA_HOME"), "wakil", "hisn")
	if key == "" {
		t.Skip("no workspace key on this host layout")
	}
	if err := project.ApproveGPU(stateDir, key, g); err != nil {
		t.Fatal(err)
	}
	s := &hisn.Surface{GPURequested: g}
	applyGPUApproval(s, config.Config{HostWorkDir: ws, WorkDir: ws})
	if s.GPU == nil || s.GPU.Vendor != "rocm" {
		t.Errorf("approved GPU must be effective: %+v", s.GPU)
	}
	// The plain file approval never sets GPU: a different workspace key must be false.
	if project.GPUApproved(filepath.Join(os.Getenv("XDG_DATA_HOME"), "wakil", "hisn"), "other-ws", g) {
		t.Error("an approval for one workspace must not cover another")
	}
}

func TestApplyGPUApprovalNoRequest(t *testing.T) {
	s := &hisn.Surface{}
	applyGPUApproval(s, config.Config{})
	if s.GPU != nil || s.GPURequested != nil {
		t.Error("no request: nothing effective")
	}
}

// The /auto hardening: auto-approval never touches the GPU store. ApproveGPU
// is only reachable through the /dev/tty interactive prompt in sandbox
// trust; the approved sandbox.json hash alone never implies GPU approval.
func TestFileApprovalNeverImpliesGPU(t *testing.T) {
	ws := t.TempDir()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	g := &hisn.GPURequest{Vendor: "rocm", RenderNodes: []string{"renderD128"}}
	key := agent.WorkspaceKey(ws)
	if key == "" {
		t.Skip("no workspace key on this host layout")
	}
	stateDir := filepath.Join(os.Getenv("XDG_DATA_HOME"), "wakil", "hisn")
	// Simulate a file approval only: approve the file hash, never ApproveGPU.
	if err := project.Approve(stateDir, key, "abc123"); err != nil {
		t.Fatal(err)
	}
	if project.GPUApproved(stateDir, key, g) {
		t.Error("a file approval must never approve GPU")
	}
	s := &hisn.Surface{GPURequested: g}
	applyGPUApproval(s, config.Config{HostWorkDir: ws, WorkDir: ws})
	if s.GPU != nil {
		t.Error("the file approval alone must not make GPU effective")
	}
}
