package auth

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

// fastPathStubTokenSource records calls instead of contacting a provider.
type fastPathStubTokenSource struct {
	calls atomic.Int32
	token *oauth2.Token
	err   error
}

func (s *fastPathStubTokenSource) Token() (*oauth2.Token, error) {
	s.calls.Add(1)
	if s.err != nil {
		return nil, s.err
	}
	return s.token, nil
}

func TestPersistingTokenSource_FastPathValidToken(t *testing.T) {
	now := time.Now()
	valid := Token{
		AccessToken:  "valid-access-token",
		TokenType:    "Bearer",
		RefreshToken: "valid-refresh-token",
		Expiry:       now.Add(time.Hour),
		Provider:     "google",
		UpdatedAt:    now.Add(-time.Minute),
	}
	stub := &fastPathStubTokenSource{
		err: errors.New("underlying token source must not be called on the fast path"),
	}

	// Point the store at a directory that does not exist. Acquiring the
	// file lock would create it via MkdirAll and write storePath+".lock",
	// so a purely in-memory return leaves no trace under nonexistentDir.
	nonexistentDir := filepath.Join(t.TempDir(), "does-not-exist")
	storePath := filepath.Join(nonexistentDir, "auth.json")
	store := NewTokenStore(storePath)
	s := NewPersistingTokenSource(store, "google", "google", nil, OAuthConfig{Provider: "google"}, stub, valid)

	start := time.Now()
	tok, err := s.Token()
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Token() with valid token: %v", err)
	}
	if tok == nil {
		t.Fatalf("Token() with valid token: tok = nil, want the cached token")
	}
	if tok.AccessToken != valid.AccessToken {
		t.Errorf("AccessToken = %q, want %q", tok.AccessToken, valid.AccessToken)
	}
	if tok.RefreshToken != valid.RefreshToken {
		t.Errorf("RefreshToken = %q, want %q", tok.RefreshToken, valid.RefreshToken)
	}
	if !tok.Expiry.Equal(valid.Expiry) {
		t.Errorf("Expiry = %v, want %v", tok.Expiry, valid.Expiry)
	}
	if elapsed > 5*time.Second {
		t.Errorf("TokenContext() with valid token took %v, want an immediate in-memory return", elapsed)
	}
	if calls := stub.calls.Load(); calls != 0 {
		t.Errorf("underlying token source calls = %d, want 0 on the fast path", calls)
	}
	if _, err := os.Stat(nonexistentDir); !os.IsNotExist(err) {
		t.Errorf("Stat(%q) err = %v, want not-exist: fast path must not create the store dir or lock file under %q", nonexistentDir, err, storePath)
	}
}

func TestPersistingTokenSource_ContextCancellation(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "auth.json")
	store := NewTokenStore(storePath)
	store.lockWait = 20 * time.Second

	// Hold the cross-process lock so the expired-token path blocks in
	// lockFile's wait loop, where ctx cancellation is observed. With a free
	// lock, lockFile succeeds on its first attempt without ever consulting
	// ctx, so holding the lock makes cancellation deterministic.
	unlock, err := store.lockFile(context.Background())
	if err != nil {
		t.Fatalf("lockFile(): %v", err)
	}
	defer unlock()

	now := time.Now()
	expired := Token{
		AccessToken:  "expired-access-token",
		TokenType:    "Bearer",
		RefreshToken: "expired-refresh-token",
		Expiry:       now.Add(-time.Hour),
		Provider:     "google",
		UpdatedAt:    now.Add(-2 * time.Hour),
	}
	stub := &fastPathStubTokenSource{
		token: &oauth2.Token{
			AccessToken:  "refreshed-access-token",
			TokenType:    "Bearer",
			RefreshToken: "refreshed-refresh-token",
			Expiry:       now.Add(time.Hour),
		},
	}
	s := NewPersistingTokenSource(store, "google", "google", nil, OAuthConfig{Provider: "google"}, stub, expired)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Already cancelled before the call.

	type tokenResult struct {
		tok *oauth2.Token
		err error
	}
	resultCh := make(chan tokenResult, 1)
	go func() {
		tok, err := s.TokenContext(ctx)
		resultCh <- tokenResult{tok: tok, err: err}
	}()

	// The 20s lockWait bounds a ctx-ignoring implementation, so fail well
	// before that instead of hanging for the full lock wait.
	select {
	case res := <-resultCh:
		if res.tok != nil {
			t.Errorf("TokenContext() with cancelled ctx: tok = %+v, want nil", res.tok)
		}
		if !errors.Is(res.err, context.Canceled) {
			t.Errorf("TokenContext() with cancelled ctx: err = %v, want errors.Is(err, context.Canceled)", res.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("TokenContext() with cancelled ctx did not return within 5s, want prompt context.Canceled instead of hanging on the 20s lock wait")
	}
	if calls := stub.calls.Load(); calls != 0 {
		t.Errorf("underlying token source calls = %d, want 0 when ctx is cancelled before refresh", calls)
	}
}
