package agent

import (
	"testing"

	"github.com/treeol/wakil/internal/config"
)

func TestRoleEndpointConsent_ConfiguredEndpointAuto(t *testing.T) {
	app := newTestApp("http://127.0.0.1:8080", newFakeExecutor(), func(_, _, _ string, _ bool) bool {
		t.Fatal("confirm should not be prompted for configured endpoint under auto")
		return false
	})
	app.Cfg.Endpoints = map[string]config.EndpointConfig{
		"writer-ep": {
			Kind:    config.EndpointKindOpenAI,
			BaseURL: "https://api.writer-ai.com/v1",
			Model:   "writer-model",
		},
	}

	view := subagentEndpointView{
		baseURL: "https://api.writer-ai.com/v1",
		kind:    config.EndpointKindOpenAI,
	}

	// 1. With AutoApprove = false and AllowDestructive = false -> prompts (Confirm is called and refuses)
	promptCalled := false
	app.Confirm = func(_, _, _ string, _ bool) bool {
		promptCalled = true
		return true
	}
	app.SetConsent(ConsentSnapshot{AutoApprove: false, AllowDestructive: false})
	if !app.roleEndpointConsent("writer", "writer-ep", "", view, true) {
		t.Error("roleEndpointConsent should succeed when user confirms")
	}
	if !promptCalled {
		t.Error("expected Confirm to be called without auto")
	}

	// Reset consent
	app.resetBackendConsent()

	// 2. With AutoApprove = true -> auto approved without calling Confirm
	app.Confirm = func(_, _, _ string, _ bool) bool {
		t.Fatal("Confirm should not be called when AutoApprove is true for configured endpoint")
		return false
	}
	app.SetConsent(ConsentSnapshot{AutoApprove: true, AllowDestructive: false})
	if !app.roleEndpointConsent("writer", "writer-ep", "", view, true) {
		t.Error("roleEndpointConsent should succeed under AutoApprove")
	}

	// Reset consent
	app.resetBackendConsent()

	// 3. With AllowDestructive = true (AUTO!) -> auto approved without calling Confirm
	app.SetConsent(ConsentSnapshot{AutoApprove: false, AllowDestructive: true})
	if !app.roleEndpointConsent("writer", "writer-ep", "", view, true) {
		t.Error("roleEndpointConsent should succeed under AllowDestructive")
	}
}

func TestMashuraEgressConsent_ConfiguredHostAuto(t *testing.T) {
	app := newTestApp("http://127.0.0.1:8080", newFakeExecutor(), func(_, _, _ string, _ bool) bool {
		t.Fatal("confirm should not be prompted for configured mashura host under auto")
		return false
	})
	app.Cfg.Endpoints = map[string]config.EndpointConfig{
		"openrouter": {
			Kind:    config.EndpointKindOpenAI,
			BaseURL: "https://openrouter.ai/api/v1",
			Model:   "m",
		},
	}
	app.Cfg.Mashura = &config.MashuraConfig{}

	// 1. Without auto -> prompts
	promptCalled := false
	app.Confirm = func(_, _, _ string, _ bool) bool {
		promptCalled = true
		return true
	}
	app.SetConsent(ConsentSnapshot{AutoApprove: false, AllowDestructive: false})
	if !app.mashuraEgressConsentForHost("openrouter") {
		t.Error("mashuraEgressConsentForHost should succeed when confirmed")
	}
	if !promptCalled {
		t.Error("expected Confirm to be called without auto")
	}

	// Reset consent
	app.resetBackendConsent()

	// 2. With AutoApprove = true -> auto approved
	app.Confirm = func(_, _, _ string, _ bool) bool {
		t.Fatal("Confirm should not be called under AutoApprove")
		return false
	}
	app.SetConsent(ConsentSnapshot{AutoApprove: true, AllowDestructive: false})
	if !app.mashuraEgressConsentForHost("openrouter") {
		t.Error("mashuraEgressConsentForHost should succeed under AutoApprove")
	}

	// Reset consent
	app.resetBackendConsent()

	// 3. With AllowDestructive = true -> auto approved
	app.SetConsent(ConsentSnapshot{AutoApprove: false, AllowDestructive: true})
	if !app.mashuraEgressConsentForHost("openrouter") {
		t.Error("mashuraEgressConsentForHost should succeed under AllowDestructive")
	}
}
