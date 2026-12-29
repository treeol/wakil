package auth

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

type stalledSource struct{ release chan struct{} }

func (s *stalledSource) Token() (*oauth2.Token, error) {
	<-s.release
	return &oauth2.Token{AccessToken: "x", Expiry: time.Now().Add(time.Hour)}, nil
}

type delayedSource struct {
	delay time.Duration
	tok   *oauth2.Token
	calls atomic.Int32
}

func (s *delayedSource) Token() (*oauth2.Token, error) {
	s.calls.Add(1)
	time.Sleep(s.delay)
	return s.tok, nil
}

func TestPersistingTokenSource_StalledRefreshTimesOut(t *testing.T) {
	store := NewTokenStore(filepath.Join(t.TempDir(), "auth.json"))
	now := time.Now()
	expired := Token{AccessToken: "expired", RefreshToken: "r", Expiry: now.Add(-time.Hour), Provider: "google", UpdatedAt: now.Add(-2 * time.Hour)}
	stub := &stalledSource{release: make(chan struct{})}
	defer close(stub.release)
	s := NewPersistingTokenSource(store, "google", "google", nil, OAuthConfig{Provider: "google"}, stub, expired)
	s.refreshTimeout = 50 * time.Millisecond
	start := time.Now()
	_, err := s.TokenContext(context.Background())
	if err == nil {
		t.Fatal("want timeout error")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("took %v, want prompt timeout", elapsed)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err=%v want DeadlineExceeded", err)
	}
}

func TestPersistingTokenSource_WaiterCancelDoesNotPoisonLiveWaiter(t *testing.T) {
	store := NewTokenStore(filepath.Join(t.TempDir(), "auth.json"))
	now := time.Now()
	expired := Token{AccessToken: "expired", RefreshToken: "r", Expiry: now.Add(-time.Hour), Provider: "google", UpdatedAt: now.Add(-2 * time.Hour)}
	newTok := &oauth2.Token{AccessToken: "refreshed", RefreshToken: "r2", TokenType: "Bearer", Expiry: now.Add(time.Hour)}
	stub := &delayedSource{delay: 200 * time.Millisecond, tok: newTok}
	s := NewPersistingTokenSource(store, "google", "google", nil, OAuthConfig{Provider: "google"}, stub, expired)
	s.refreshTimeout = 5 * time.Second

	ctx1, cancel1 := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel1()
	}()
	type res struct {
		tok *oauth2.Token
		err error
	}
	ch1 := make(chan res, 1)
	ch2 := make(chan res, 1)
	go func() { tok, err := s.TokenContext(ctx1); ch1 <- res{tok, err} }()
	go func() { tok, err := s.TokenContext(context.Background()); ch2 <- res{tok, err} }()

	r1 := <-ch1
	if !errors.Is(r1.err, context.Canceled) {
		t.Fatalf("caller1 err=%v tok=%v want Canceled", r1.err, r1.tok)
	}
	select {
	case r2 := <-ch2:
		if r2.err != nil || r2.tok == nil || r2.tok.AccessToken != "refreshed" {
			t.Fatalf("caller2 err=%v tok=%v want refreshed token", r2.err, r2.tok)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("caller2 did not receive refreshed token")
	}
	if got := stub.calls.Load(); got != 1 {
		t.Fatalf("refresh calls = %d, want 1", got)
	}
}
