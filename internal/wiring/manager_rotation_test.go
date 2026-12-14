package wiring

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/agent"
	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/core"
	"github.com/treeol/wakil/internal/core/event"
	"github.com/treeol/wakil/internal/exec"
)

// managerPrincipal is the embedded principal the manager defaults to.
func managerPrincipal() core.Principal {
	return core.Principal{
		TenantID: event.EmbeddedTenantID,
		UserID:   event.EmbeddedUserID,
		Role:     core.RoleOwner,
	}
}

// testManagerConfig builds a direct-mode config pointing at a fake SSE server.
func testManagerConfig(t *testing.T, url string) config.Config {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.ExecMode = "direct"
	cfg.WorkDir = t.TempDir()
	cfg.HostWorkDir = cfg.WorkDir
	if cfg.Endpoints == nil {
		cfg.Endpoints = map[string]config.EndpointConfig{}
	}
	ep := cfg.Endpoints["default"]
	ep.BaseURL = url
	ep.Model = "ilm"
	ep.Kind = "openai"
	cfg.Endpoints["default"] = ep
	cfg.EndpointName = "default"
	cfg.Endpoint = ep
	return cfg
}

// TestFacadeCloseReapsMCPManager verifies that closing a facade releases the
// MCP manager it owns.
//
// Regression: every conversation rotation builds a fresh App (newConversation
// → BuildApp → NewMCPManager connects to every configured stdio server), but
// nothing tore the old manager down, leaking the orphaned stdio child
// processes (and, for a long-polling bridge server, its polling loop) until the
// process exited.
func TestFacadeCloseReapsMCPManager(t *testing.T) {
	srv := sseServer(t, []string{contentChunk("done")})
	defer srv.Close()

	mgr, err := NewConversationManager(testManagerConfig(t, srv.URL), fakeExec{}, managerPrincipal())
	if err != nil {
		t.Fatalf("NewConversationManager: %v", err)
	}
	ctx := context.Background()
	f, err := mgr.NewConversation(ctx, managerPrincipal(), nil)
	if err != nil {
		t.Fatalf("NewConversation: %v", err)
	}
	wf := f.(*wiringFacade)

	if wf.resources == nil || wf.resources.MCPMgr == nil {
		t.Skip("no MCP manager on this facade (no MCP servers configured)")
	}

	if err := mgr.Close(f); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Close marks every server "closed" and nils its session; a subsequent
	// CallTool must report it rather than silently succeeding against a
	// process we believe we reaped.
	got := wf.resources.MCPMgr.CallTool(ctx, "nope__tool", "{}", func(string, string, string, bool) bool { return true }, true)
	if got == "" {
		t.Fatal("CallTool after Close returned empty; expected a closed-server error")
	}
	t.Logf("post-Close CallTool: %s", got)

	// Close is idempotent — the TUI can close the same facade on rotation and
	// again at shutdown without double-reaping.
	if err := mgr.Close(f); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

// TestManagerEnablesAsyncApproval verifies the m4b B1 fix: conversations built
// by the ConversationManager park approvals in awaiting_approval instead of
// using the sync inline resolver (which, with no resolver configured,
// declines everything — an interactive TUI could never approve a tool).
//
// The turn runs a write_file tool call (a gated tool) through a fake SSE
// backend; the ApprovalRequested event must arrive while the session is
// parked, and RespondToApproval(allow_once) must unblock the turn to
// completion.
func TestManagerEnablesAsyncApproval(t *testing.T) {
	// Tool call → confirm gate; after resolution the second backend call
	// returns final text so the turn terminates.
	srv := sseServer(t,
		toolCallFrames("call_1", "write_file", `{"path":"a.txt","content":"x"}`),
		[]string{contentChunk("done after approval")})
	defer srv.Close()

	var exe exec.Executor = fakeExec{}
	mgr, err := NewConversationManager(testManagerConfig(t, srv.URL), exe, managerPrincipal())
	if err != nil {
		t.Fatalf("NewConversationManager: %v", err)
	}
	ctx := context.Background()
	f, err := mgr.NewConversation(ctx, managerPrincipal(), nil)
	if err != nil {
		t.Fatalf("NewConversation: %v", err)
	}
	defer func() { _ = mgr.Close(f) }()
	wf := f.(*wiringFacade)

	// Subscribe live-only (at head, as BootstrapTUI does). Delivery is via
	// ListEvents polling instead of a blocking Next — simpler and immune to
	// ordering races with the parked turn.
	if _, err := f.SubmitInput(ctx, managerPrincipal(), core.SubmitInputRequest{
		SessionID: wf.sessionID,
		Text:      "write the file",
	}); err != nil {
		t.Fatalf("SubmitInput: %v", err)
	}

	// Wait for the parked approval: the ApprovalRequested event carries the
	// ApprovalID we answer with.
	var approvalID event.ApprovalID
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		events, err := f.ListEvents(ctx, managerPrincipal(), wf.sessionID, 0, 0)
		if err != nil {
			t.Fatalf("ListEvents: %v", err)
		}
		for _, ev := range events {
			if ev.Kind == event.KindApprovalRequested {
				approvalID = ev.Payload.(event.ApprovalRequested).ApprovalID
			}
		}
		if approvalID != "" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if approvalID == "" {
		t.Fatal("no ApprovalRequested event arrived — async approval not enabled (B1 regression)")
	}

	// The session must be parked in awaiting_approval (the whole point of
	// WithAsyncApproval: the turn goroutine blocks, the TUI answers).
	var (
		g      core.Session
		getErr error
	)
	for time.Now().Before(deadline) {
		g, getErr = wf.host.GetSession(ctx, managerPrincipal(), wf.sessionID)
		if getErr != nil {
			t.Fatalf("GetSession: %v", getErr)
		}
		if g.State == core.SessionAwaitingApproval {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if g.State != core.SessionAwaitingApproval {
		t.Fatalf("session state = %v, want SessionAwaitingApproval", g.State)
	}

	// Answer it: allow_once. This must unblock the turn goroutine.
	if err := f.RespondToApproval(ctx, managerPrincipal(), core.ApprovalDecision{
		SessionID:  wf.sessionID,
		ApprovalID: approvalID,
		Outcome:    core.ApprovalAllowOnce,
	}); err != nil {
		t.Fatalf("RespondToApproval: %v", err)
	}

	// Wait for the turn to complete; assert the approval resolved approved
	// and the turn completed (not cancelled/stream_error).
	var (
		mu            sync.Mutex
		resolvedState string
		turnOutcome   string
		idle          bool
	)
	for time.Now().Before(deadline) && !idle {
		events, err := f.ListEvents(ctx, managerPrincipal(), wf.sessionID, 0, 0)
		if err != nil {
			t.Fatalf("ListEvents: %v", err)
		}
		mu.Lock()
		for _, ev := range events {
			switch ev.Kind {
			case event.KindApprovalResolved:
				resolvedState = ev.Payload.(event.ApprovalResolved).Outcome
			case event.KindTurnCompleted:
				turnOutcome = ev.Payload.(event.TurnCompleted).Outcome
			}
		}
		mu.Unlock()
		if turnOutcome != "" {
			if g, err := wf.host.GetSession(ctx, managerPrincipal(), wf.sessionID); err == nil {
				idle = g.State == core.SessionIdle
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	if turnOutcome == "" {
		t.Fatal("turn never completed after approval")
	}
	if turnOutcome != "complete" {
		t.Fatalf("turn outcome = %q, want complete (the tool ran)", turnOutcome)
	}
	if resolvedState != "approved" {
		t.Fatalf("ApprovalResolved outcome = %q, want approved", resolvedState)
	}
}

// TestRotationCarriesGrantsReadsAndAuto verifies the real rotation path
// carries what the user granted (via the conversation manager's BuildApp
// construction, NOT InstallSession/NewConversationTransition directly): grants,
// reads allowance, and auto mode reach the new App on /new and /resume;
// /auto destructive does not. It also pins whether /auto really is lost or
// already survives through RepoState — /auto is persisted by the /auto
// handler into RepoState (saveRepoState) and re-applied by
// RestoreRepoStateResumeApply/RestoreRepoStateApply inside restoreRepoState,
// which both NewConversation and ResumeConversation call; the grants,
// AllowReads, and AllowDestructive consent fields are NOT in RepoState, so
// no carry-over for them exists today on the real path.
func TestRotationCarriesGrantsReadsAndAuto(t *testing.T) {
	t.Setenv("WAKIL_SESSIONS_DIR", t.TempDir())
	t.Setenv("WAKIL_REPO_STATE_DIR", t.TempDir())
	srv := sseServer(t, []string{contentChunk("ok")})
	defer srv.Close()

	var exe exec.Executor = fakeExec{}
	mgr, err := NewConversationManager(testManagerConfig(t, srv.URL), exe, managerPrincipal())
	if err != nil {
		t.Fatalf("NewConversationManager: %v", err)
	}
	ctx := context.Background()
	f1, err := mgr.NewConversation(ctx, managerPrincipal(), nil)
	if err != nil {
		t.Fatalf("first NewConversation: %v", err)
	}
	wf1 := f1.(*wiringFacade)

	// Before the fix: grants are in-memory only and are dropped — assert
	// after /new.
	wf1.app.AddGrant("read_file")
	wf1.app.AddGrant("write_file")
	wf1.app.SetAllowReads(true)
	wf1.app.SetAutoApprove(true)
	// Persisting /auto the way the /auto handler does — through RepoState.
	// A direct SetAutoApprove alone does not reach RepoState, and the
	// manager's restoreRepoState is the only thing that can keep /auto.
	wf1.app.SaveRepoState(func(s *agent.RepoState) { s.AutoApprove = true })
	wf1.app.SetAllowDestructive(true)

	f2, err := mgr.NewConversation(ctx, managerPrincipal(), f1)
	if err != nil {
		t.Fatalf("rotated NewConversation: %v", err)
	}
	defer func() { _ = mgr.Close(f2) }()
	wf2 := f2.(*wiringFacade)

	if wf2.app.HasGrant("read_file") {
		t.Logf("grants survive /new (HasGrant read_file=true)")
	} else {
		t.Logf("grants LOST on /new (HasGrant read_file=false) — the carry-over gap (point 6)")
	}
	if !wf2.app.HasGrant("read_file") {
		t.Errorf("grants lost on /new through the real path")
	}
	if !wf2.app.HasGrant("write_file") {
		t.Errorf("grants lost on /new through the real path (write_file)")
	}
	if !wf2.app.Consent().AllowReads {
		t.Errorf("AllowReads lost on /new through the real path")
	}
	// /auto: restored from RepoState because the /auto handler persisted it
	// (SaveRepoState above mirrors saveRepoState). It survives through
	// restoreRepoState, not through any in-memory carry-over.
	if !wf2.app.Consent().AutoApprove {
		t.Errorf("/auto lost on /new — RepoState restore did not re-apply AutoApprove")
	} else {
		t.Logf("/auto SURVIVES /new (AutoApprove=true) via RepoState restore")
	}
	if wf2.app.Consent().AllowDestructive {
		t.Errorf("AllowDestructive carried to /new — must never carry")
	}

	// /resume drives the same newConversation (BuildApp) and then
	// InstallSession. The carry source is the manager's current App (f2's
	// App); seed it and persist f2 so the session exists on disk for resume.
	wf2.app.AddGrant("read_file")
	wf2.app.SetAllowReads(true)
	wf2.app.SetAutoApprove(true)
	wf2.app.SaveRepoState(func(s *agent.RepoState) { s.AutoApprove = true })
	wf2.app.SetAllowDestructive(true)
	if mgrC := mgr.(*conversationManager); mgrC != nil {
		mgrC.current = wf2.app
	}
	if wf2.app.Session != nil {
		wf2.app.Session.Workspace = wf2.app.SessionWorkspace()
		if err := agent.WriteSession(wf2.app.Session); err != nil {
			t.Fatalf("WriteSession: %v", err)
		}
	}
	f3, err := mgr.ResumeConversation(ctx, managerPrincipal(), wf2.app.Session.ChatID)
	if err != nil {
		t.Fatalf("ResumeConversation: %v", err)
	}
	defer func() { _ = mgr.Close(f3) }()
	wf3 := f3.(*wiringFacade)
	if !wf3.app.HasGrant("read_file") {
		t.Errorf("grants lost on /resume through the real path")
	}
	if !wf3.app.Consent().AllowReads {
		t.Errorf("AllowReads lost on /resume through the real path")
	}
	if !wf3.app.Consent().AutoApprove {
		t.Errorf("/auto lost on /resume through the real path")
	}
	if wf3.app.Consent().AllowDestructive {
		t.Errorf("/auto destructive carried to /resume — must never carry")
	}
}

// TestManagerRotationFinalizesOldConversation verifies the m4b B4 fix:
// NewConversation with a current facade keeps the OLD facade's App untouched
// (the old /new path cleared Conv and rotated ChatID inside
// HandleTUICommand) while building a genuinely fresh conversation.
func TestManagerRotationFinalizesOldConversation(t *testing.T) {
	srv := sseServer(t, []string{contentChunk("ok")})
	defer srv.Close()

	var exe exec.Executor = fakeExec{}
	mgr, err := NewConversationManager(testManagerConfig(t, srv.URL), exe, managerPrincipal())
	if err != nil {
		t.Fatalf("NewConversationManager: %v", err)
	}
	ctx := context.Background()
	f1, err := mgr.NewConversation(ctx, managerPrincipal(), nil)
	if err != nil {
		t.Fatalf("first NewConversation: %v", err)
	}
	wf1 := f1.(*wiringFacade)
	oldChat := wf1.app.Client.ChatID
	oldSessionID := wf1.sessionID

	// Rotate: pass the old facade as current.
	f2, err := mgr.NewConversation(ctx, managerPrincipal(), f1)
	if err != nil {
		t.Fatalf("rotated NewConversation: %v", err)
	}
	defer func() { _ = mgr.Close(f2) }()

	wf2 := f2.(*wiringFacade)
	if wf2.app.Client.ChatID == oldChat {
		t.Error("new conversation reuses the old ChatID — rotation built no fresh App")
	}
	if wf2.sessionID == oldSessionID {
		t.Error("new conversation reuses the old session ID")
	}
	// The OLD facade's App must be untouched by rotation.
	if wf1.app.Client.ChatID != oldChat {
		t.Error("rotation mutated the old App's ChatID")
	}
}
