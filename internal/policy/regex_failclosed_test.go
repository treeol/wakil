package policy

import "testing"

func TestLoadRejectsInvalidCommandRegex(t *testing.T) {
	data := []byte(`{"default":"allow","rules":[{"name":"bad-deny","command_regex":"[unclosed","decision":"deny"}]}`)
	if _, err := Load(data); err == nil {
		t.Fatal("Load with invalid command_regex succeeded, want error")
	}
}

func TestEvaluateFailsClosedOnInvalidRegex(t *testing.T) {
	p := &Policy{
		Default: "allow",
		Rules: []Rule{
			{Name: "bad-deny", CommandRegex: "[unclosed", Decision: "deny"},
		},
	}
	res := p.Evaluate(EvalInput{ToolName: "run_shell", Command: "rm -rf /"})
	if res.Decision != Deny {
		t.Fatalf("Evaluate decision = %q, want %q (reason: %s)", res.Decision, Deny, res.Reason)
	}
}
