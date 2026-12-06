package agent

// writer_block1_test.go: Block 1 precedence tests for the writer child
// client built by buildWriterChildWithExecutor (writer.go). There is no
// existing agent-package writer test helper that builds a writer child, so
// this uses the lightest construction that reaches the client literal: a
// parent App from newTestApp (testhelpers_test.go) with a fake executor,
// and a hand-built subagentEndpointView — the same builder the wiring
// integration tests exercise end-to-end (writer_integration_test.go) and
// the same shape writer_background.go uses with a nil executor. The view
// model matches the parent's effective model ("ilm") so
// resolveChildCtxLimit takes the inherited path and no network probe fires.

import (
	"context"
	"strconv"
	"testing"

	"github.com/treeol/wakil/internal/config"
)

func TestWriterChildMaxTokensPrecedence(t *testing.T) {
	intPtr := func(v int) *int { return &v }
	tests := []struct {
		name                string
		writer              *config.WriterRoleConfig
		viewMaxTokens       *int
		wantMaxTokens       *int
		wantReasoningNil    bool
		wantReasoningEffort string
	}{
		{
			name:             "writer_max_nil_view_nil",
			writer:           &config.WriterRoleConfig{},
			viewMaxTokens:    nil,
			wantMaxTokens:    nil,
			wantReasoningNil: true,
		},
		{
			name:             "writer_nil_view_16384",
			writer:           nil,
			viewMaxTokens:    intPtr(16384),
			wantMaxTokens:    intPtr(16384),
			wantReasoningNil: true,
		},
		{
			name:             "writer_4096_view_16384",
			writer:           &config.WriterRoleConfig{MaxTokens: intPtr(4096)},
			viewMaxTokens:    intPtr(16384),
			wantMaxTokens:    intPtr(4096),
			wantReasoningNil: true,
		},
		{
			// Roles nil + endpoint view zero value (nil) → nil, unchanged today.
			name:             "writer_nil_view_zero_nil",
			writer:           nil,
			viewMaxTokens:    nil,
			wantMaxTokens:    nil,
			wantReasoningNil: true,
		},
		{
			name: "writer_reasoning_none",
			writer: &config.WriterRoleConfig{
				Reasoning: &config.ReasoningSpec{Effort: "none"},
			},
			viewMaxTokens:       intPtr(16384),
			wantMaxTokens:       intPtr(16384),
			wantReasoningNil:    false,
			wantReasoningEffort: "none",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			app := newTestApp("http://unused", newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
			app.Cfg.Roles.Writer = tc.writer
			view := subagentEndpointView{
				kind:      config.EndpointKindOpenAI,
				baseURL:   "http://unused",
				model:     "ilm",
				maxTokens: tc.viewMaxTokens,
			}
			child := app.buildWriterChildWithExecutor(context.Background(), "ilm", nil, "writer-test", newFakeExecutor(), app.writerConfirmer(), view, "")
			if child == nil || child.Client == nil {
				t.Fatal("buildWriterChildWithExecutor returned nil child or client")
			}
			if tc.wantMaxTokens == nil {
				if child.Client.MaxTokens != nil {
					t.Errorf("MaxTokens = %d, want nil", *child.Client.MaxTokens)
				}
			} else if child.Client.MaxTokens == nil || *child.Client.MaxTokens != *tc.wantMaxTokens {
				got := "<nil>"
				if child.Client.MaxTokens != nil {
					got = strconv.Itoa(*child.Client.MaxTokens)
				}
				t.Errorf("MaxTokens = %s, want %d", got, *tc.wantMaxTokens)
			}
			if child.Client.TokenLimitHint != "roles.writer.max_tokens" {
				t.Errorf("TokenLimitHint = %q, want %q", child.Client.TokenLimitHint, "roles.writer.max_tokens")
			}
			if tc.wantReasoningNil {
				if child.Client.Reasoning != nil {
					t.Errorf("Reasoning = %+v, want nil", child.Client.Reasoning)
				}
			} else {
				if child.Client.Reasoning == nil {
					t.Errorf("Reasoning = nil, want non-nil with Effort %q", tc.wantReasoningEffort)
				} else if child.Client.Reasoning.Effort != tc.wantReasoningEffort {
					t.Errorf("Reasoning.Effort = %q, want %q", child.Client.Reasoning.Effort, tc.wantReasoningEffort)
				}
			}
		})
	}
}
