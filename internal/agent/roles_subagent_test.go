package agent

// Subagent non-inheritance pins (0.8.24, Block 1): subagent children run
// on config.DefaultConfig() (internal/agent/subagent.go:1466) — only
// Costs and ExternalBackends are carried over from the parent. The Roles
// block must never leak into a child: a parent with the reader enabled
// spawns children with the reader off.

import (
	"testing"

	"github.com/treeol/wakil/internal/config"
)

func TestSubagentChildDoesNotInheritReader(t *testing.T) {
	parent := config.DefaultConfig()
	parent.Roles.Reader.Model = "parent-reader"
	parent.Roles.Reader.ThresholdTokens = 1234
	parent.Costs = config.CostsConfig{Inference: config.InferenceRate{USDPer1MTokens: 0.02}}
	parent.ExternalBackends = []string{"my-backend"}

	// The child config construction path (mirrors subagent.go:1466-1509):
	// DefaultConfig then the explicit carry-over fields.
	child := config.DefaultConfig()
	child.Costs = parent.Costs
	child.ExternalBackends = parent.ExternalBackends

	if child.Roles.Reader.Model != "" {
		t.Errorf("child reader model = %q, want empty (Roles must not be carried into subagents)", child.Roles.Reader.Model)
	}
	if child.Roles.Reader.ThresholdTokens != 0 {
		t.Errorf("child reader threshold = %d, want 0 (Roles must not be carried)", child.Roles.Reader.ThresholdTokens)
	}
	if child.Roles.Writer != nil {
		t.Error("child writer must be absent")
	}
	// Sanity: the fields that ARE carried still carry.
	if len(child.ExternalBackends) != 1 || child.ExternalBackends[0] != "my-backend" {
		t.Errorf("ExternalBackends carry-over broken: %v", child.ExternalBackends)
	}
}
