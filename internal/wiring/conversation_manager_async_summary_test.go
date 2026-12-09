package wiring

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/agent"
	"github.com/treeol/wakil/internal/proxy"
	"github.com/treeol/wakil/internal/sessionhistory"
)

func TestNewConversationAsyncSummary(t *testing.T) {
	t.Run("non_blocking_and_persists", func(t *testing.T) {
		srv := sseServer(t, []string{contentChunk("ok")})
		defer srv.Close()
		mgr, err := NewConversationManager(testManagerConfig(t, srv.URL), fakeExec{}, managerPrincipal())
		if err != nil {
			t.Fatalf("NewConversationManager: %v", err)
		}
		ctx := context.Background()
		f1, err := mgr.NewConversation(ctx, managerPrincipal(), nil)
		if err != nil {
			t.Fatalf("NewConversation: %v", err)
		}
		defer func() { _ = mgr.Close(f1) }()
		wf1 := f1.(*wiringFacade)

		dbPath := filepath.Join(t.TempDir(), "sh.db")
		st, err := sessionhistory.Open(dbPath)
		if err != nil {
			t.Fatalf("sessionhistory.Open: %v", err)
		}
		defer st.Close()
		wf1.app.SessionHistory = st
		ws := wf1.app.SessionWorkspace()
		wf1.app.Session.Workspace = ws
		oldChatID := wf1.app.Session.ChatID
		wf1.app.Session.Conv = []proxy.Message{
			{Role: "user", Content: agent.StrPtr("first question")},
			{Role: "assistant", Content: agent.StrPtr("first answer")},
			{Role: "user", Content: agent.StrPtr("second question")},
			{Role: "assistant", Content: agent.StrPtr("second answer")},
			{Role: "user", Content: agent.StrPtr("third question")},
			{Role: "assistant", Content: agent.StrPtr("third answer")},
		}
		started := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		wf1.app.Summarize = func(ctx context.Context, text string) (string, error) {
			once.Do(func() { close(started) })
			select {
			case <-release:
				return "async summary from test", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		t0 := time.Now()
		f2, err := mgr.NewConversation(ctx, managerPrincipal(), f1)
		if err != nil {
			t.Fatalf("NewConversation rotate: %v", err)
		}
		defer func() { _ = mgr.Close(f2) }()
		if elapsed := time.Since(t0); elapsed >= 500*time.Millisecond {
			t.Fatalf("NewConversation took %v, want < 500ms (non-blocking)", elapsed)
		}
		wf1.app.Session.Conv = append(wf1.app.Session.Conv, proxy.Message{Role: "user", Content: agent.StrPtr("mutated after rotate")})
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("summarize did not start within 5s")
		}
		close(release)
		waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := mgr.(*conversationManager).WaitBackgroundSummaries(waitCtx); err != nil {
			t.Fatalf("WaitBackgroundSummaries: %v", err)
		}
		st2, err := sessionhistory.Open(dbPath)
		if err != nil {
			t.Fatalf("sessionhistory.Open second: %v", err)
		}
		defer st2.Close()
		summary, gen, err := st2.GetSummary(ctx, oldChatID)
		if err != nil {
			t.Fatalf("GetSummary: %v", err)
		}
		if summary != "async summary from test" || !gen {
			t.Fatalf("GetSummary = (%q, %v), want (%q, true)", summary, gen, "async summary from test")
		}
		hits, err := st2.Search(ctx, "async summary", ws, "", 5)
		if err != nil {
			t.Fatalf("Search: %v", err)
		}
		if len(hits) != 1 || hits[0].ChatID != oldChatID {
			t.Fatalf("Search hits = %+v, want 1 hit with ChatID %q", hits, oldChatID)
		}
	})

	t.Run("stale_hash_does_not_overwrite", func(t *testing.T) {
		srv := sseServer(t, []string{contentChunk("ok")})
		defer srv.Close()
		mgr, err := NewConversationManager(testManagerConfig(t, srv.URL), fakeExec{}, managerPrincipal())
		if err != nil {
			t.Fatalf("NewConversationManager: %v", err)
		}
		ctx := context.Background()
		f1, err := mgr.NewConversation(ctx, managerPrincipal(), nil)
		if err != nil {
			t.Fatalf("NewConversation: %v", err)
		}
		defer func() { _ = mgr.Close(f1) }()
		wf1 := f1.(*wiringFacade)

		dbPath := filepath.Join(t.TempDir(), "sh.db")
		st, err := sessionhistory.Open(dbPath)
		if err != nil {
			t.Fatalf("sessionhistory.Open: %v", err)
		}
		defer st.Close()
		wf1.app.SessionHistory = st
		ws := wf1.app.SessionWorkspace()
		wf1.app.Session.Workspace = ws
		oldChatID := wf1.app.Session.ChatID
		wf1.app.Session.Conv = []proxy.Message{
			{Role: "user", Content: agent.StrPtr("first question")},
			{Role: "assistant", Content: agent.StrPtr("first answer")},
			{Role: "user", Content: agent.StrPtr("second question")},
			{Role: "assistant", Content: agent.StrPtr("second answer")},
			{Role: "user", Content: agent.StrPtr("third question")},
			{Role: "assistant", Content: agent.StrPtr("third answer")},
		}
		started := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		wf1.app.Summarize = func(ctx context.Context, text string) (string, error) {
			once.Do(func() { close(started) })
			select {
			case <-release:
				return "stale async summary", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		f2, err := mgr.NewConversation(ctx, managerPrincipal(), f1)
		if err != nil {
			t.Fatalf("NewConversation rotate: %v", err)
		}
		defer func() { _ = mgr.Close(f2) }()
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("summarize did not start within 5s")
		}
		stTmp, err := sessionhistory.Open(dbPath)
		if err != nil {
			t.Fatalf("sessionhistory.Open newer: %v", err)
		}
		indexErr := stTmp.Index(ctx, sessionhistory.IndexInput{
			ChatID:           oldChatID,
			Workspace:        ws,
			Created:          time.Now(),
			Updated:          time.Now(),
			SourceHash:       "newer-hash-v2",
			Summary:          "newer manual summary",
			SummaryGenerated: true,
			Turns: []sessionhistory.Turn{
				{Ordinal: 0, Role: "user", Text: "resumed session"},
			},
		})
		stTmp.Close()
		if indexErr != nil {
			t.Fatalf("Index newer: %v", indexErr)
		}
		close(release)
		waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := mgr.(*conversationManager).WaitBackgroundSummaries(waitCtx); err != nil {
			t.Fatalf("WaitBackgroundSummaries: %v", err)
		}
		st2, err := sessionhistory.Open(dbPath)
		if err != nil {
			t.Fatalf("sessionhistory.Open second: %v", err)
		}
		defer st2.Close()
		summary, gen, err := st2.GetSummary(ctx, oldChatID)
		if err != nil {
			t.Fatalf("GetSummary: %v", err)
		}
		if summary != "newer manual summary" || !gen {
			t.Fatalf("GetSummary = (%q, %v), want (%q, true)", summary, gen, "newer manual summary")
		}
	})
}
