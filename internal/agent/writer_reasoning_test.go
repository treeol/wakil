package agent

import (
	"context"
	"testing"

	"github.com/treeol/wakil/internal/config"
)

func TestWriterReasoningNotClobberedByParentSession(t *testing.T) {
	tests := []struct {
		name                string
		writerReasoning     *config.ReasoningSpec
		parentEffort        string
		parentMaxTokens     int
		wantReasoningNil    bool
		wantReasoningEffort string
		wantReasoningMaxTok int
	}{
		{
			name: "writer_role_reasoning_authoritative_over_parent_high",
			writerReasoning: &config.ReasoningSpec{
				Effort:    "low",
				MaxTokens: 2048,
			},
			parentEffort:        "high",
			parentMaxTokens:     8192,
			wantReasoningNil:    false,
			wantReasoningEffort: "low",
			wantReasoningMaxTok: 2048,
		},
		{
			name: "writer_reasoning_none_not_overwritten_by_parent_high",
			writerReasoning: &config.ReasoningSpec{
				Effort: "none",
			},
			parentEffort:     "high",
			parentMaxTokens:  8192,
			wantReasoningNil: true,
		},
		{
			name: "writer_reasoning_off_not_overwritten_by_parent_high",
			writerReasoning: &config.ReasoningSpec{
				Effort: "off",
			},
			parentEffort:     "high",
			parentMaxTokens:  8192,
			wantReasoningNil: true,
		},
		{
			name: "writer_reasoning_tokens_only_preserves_tokens",
			writerReasoning: &config.ReasoningSpec{
				MaxTokens: 4096,
			},
			parentEffort:        "high",
			parentMaxTokens:     8192,
			wantReasoningNil:    false,
			wantReasoningEffort: "",
			wantReasoningMaxTok: 4096,
		},
		{
			name:                "writer_reasoning_nil_inherits_parent_high",
			writerReasoning:     nil,
			parentEffort:        "high",
			parentMaxTokens:     8192,
			wantReasoningNil:    false,
			wantReasoningEffort: "high",
			wantReasoningMaxTok: 8192,
		},
		{
			name:                "writer_reasoning_nil_and_parent_unset_defaults_to_medium",
			writerReasoning:     nil,
			parentEffort:        "",
			parentMaxTokens:     0,
			wantReasoningNil:    false,
			wantReasoningEffort: "medium",
			wantReasoningMaxTok: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			app := newTestApp("http://unused", newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
			if tc.writerReasoning != nil {
				app.Cfg.Roles.Writer = &config.WriterRoleConfig{
					Model:     "ilm",
					Reasoning: tc.writerReasoning,
				}
			} else {
				app.Cfg.Roles.Writer = &config.WriterRoleConfig{
					Model: "ilm",
				}
			}
			app.ReasoningEffort = tc.parentEffort
			app.ReasoningMaxTokens = tc.parentMaxTokens

			view := subagentEndpointView{
				kind:    config.EndpointKindOpenAI,
				baseURL: "http://unused",
				model:   "ilm",
			}
			child := app.buildWriterChildWithExecutor(context.Background(), "ilm", nil, "writer-test", newFakeExecutor(), app.writerConfirmer(), view, "")
			if child == nil || child.Client == nil {
				t.Fatal("buildWriterChildWithExecutor returned nil child or client")
			}

			// Simulate turn preparation (which runs on child.Send / SendOutcome).
			child.prepareTurn()

			if tc.wantReasoningNil {
				if child.Client.Reasoning != nil {
					t.Fatalf("prepareTurn() set child.Client.Reasoning = %+v, want nil", child.Client.Reasoning)
				}
				return
			}
			if child.Client.Reasoning == nil {
				t.Fatalf("prepareTurn() child.Client.Reasoning = nil, want Effort=%q MaxTokens=%d", tc.wantReasoningEffort, tc.wantReasoningMaxTok)
			}
			if child.Client.Reasoning.Effort != tc.wantReasoningEffort {
				t.Errorf("child.Client.Reasoning.Effort = %q, want %q", child.Client.Reasoning.Effort, tc.wantReasoningEffort)
			}
			if child.Client.Reasoning.MaxTokens != tc.wantReasoningMaxTok {
				t.Errorf("child.Client.Reasoning.MaxTokens = %d, want %d", child.Client.Reasoning.MaxTokens, tc.wantReasoningMaxTok)
			}
		})
	}
}

func TestReaderReasoningIndependentOfParentThinking(t *testing.T) {
	app := newTestApp("http://unused", newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
	app.Cfg.Roles.Reader.Reasoning = &config.ReasoningSpec{
		Effort:    "low",
		MaxTokens: 1024,
	}
	app.ReasoningEffort = "high"
	app.ReasoningMaxTokens = 8192

	client := app.readerBuildClient("reader-model")
	if client == nil || client.Reasoning == nil {
		t.Fatal("readerBuildClient returned nil client or nil reasoning")
	}
	if client.Reasoning.Effort != "low" || client.Reasoning.MaxTokens != 1024 {
		t.Errorf("reader client reasoning = %+v, want effort:low, max_tokens:1024", client.Reasoning)
	}
	// Verify parent session reasoning was not mutated.
	if app.ReasoningEffort != "high" || app.ReasoningMaxTokens != 8192 {
		t.Errorf("parent reasoning mutated: %s, %d", app.ReasoningEffort, app.ReasoningMaxTokens)
	}
}
