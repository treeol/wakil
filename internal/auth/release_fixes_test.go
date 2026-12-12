package auth

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/config"
	"golang.org/x/oauth2"
)

type emptyTokenSource struct{}

func (emptyTokenSource) Token() (*oauth2.Token, error) {
	return &oauth2.Token{AccessToken: "", Expiry: time.Now().Add(time.Hour)}, nil
}

func TestPersistingTokenSource_HeaderRejectsEmptyAccessToken(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "auth")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	store := NewTokenStore(filepath.Join(dir, "auth.json"))
	src := NewPersistingTokenSource(store, "p", "google", nil, OAuthConfig{}, emptyTokenSource{}, Token{Expiry: time.Now().Add(-time.Minute)})
	if _, _, err := src.Header(context.Background()); err == nil {
		t.Fatal("Header returned nil error for empty access token, want error")
	}
}

func TestPersistingTokenSource_AdoptsRotatedRefreshTokenOnDisk(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		if r.FormValue("refresh_token") != "rotated-rt-2" {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "new-at",
			"token_type":    "Bearer",
			"expires_in":    3600,
			"refresh_token": "rotated-rt-3",
		})
	}))
	defer srv.Close()

	dir := filepath.Join(t.TempDir(), "auth")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	authPath := filepath.Join(dir, "auth.json")
	t.Setenv("WAKIL_AUTH", authPath)

	store := NewTokenStore(authPath)
	t0 := time.Now().Add(-2 * time.Minute)
	if err := store.Save("p", Token{
		AccessToken:  "old-at",
		RefreshToken: "old-rt-1",
		Expiry:       time.Now().Add(-time.Minute),
		UpdatedAt:    t0,
		ClientID:     "cid",
		AuthURL:      srv.URL + "/auth",
		TokenURL:     srv.URL,
	}); err != nil {
		t.Fatal(err)
	}

	cfg := config.Config{
		OAuthProfiles: map[string]config.OAuthProfileConfig{
			"p": {ClientID: "cid", AuthURL: srv.URL + "/auth", TokenURL: srv.URL},
		},
	}
	ep := config.EndpointConfig{AuthMode: config.AuthModeOAuth, OAuthProfile: "p"}
	src, err := NewTokenSourceForEndpoint(cfg, "ep", ep)
	if err != nil {
		t.Fatalf("NewTokenSourceForEndpoint: %v", err)
	}

	// Simulate another process rotating the refresh token before expiring again.
	if err := store.Save("p", Token{
		AccessToken:  "stale-at",
		RefreshToken: "rotated-rt-2",
		Expiry:       time.Now().Add(-time.Second),
		UpdatedAt:    time.Now(),
		ClientID:     "cid",
		AuthURL:      srv.URL + "/auth",
		TokenURL:     srv.URL,
	}); err != nil {
		t.Fatal(err)
	}

	tok, err := src.TokenContext(context.Background())
	if err != nil {
		t.Fatalf("TokenContext: %v", err)
	}
	if tok.AccessToken != "new-at" {
		t.Fatalf("AccessToken = %q, want new-at", tok.AccessToken)
	}
}

func TestPersistingTokenSource_TokenContextCancelsInFlightRefresh(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer srv.Close()

	dir := filepath.Join(t.TempDir(), "auth")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	authPath := filepath.Join(dir, "auth.json")
	t.Setenv("WAKIL_AUTH", authPath)

	store := NewTokenStore(authPath)
	if err := store.Save("p", Token{
		AccessToken:  "old-at",
		RefreshToken: "rt-1",
		Expiry:       time.Now().Add(-time.Minute),
		UpdatedAt:    time.Now().Add(-time.Minute),
		ClientID:     "cid",
		AuthURL:      srv.URL + "/auth",
		TokenURL:     srv.URL,
	}); err != nil {
		t.Fatal(err)
	}

	cfg := config.Config{
		OAuthProfiles: map[string]config.OAuthProfileConfig{
			"p": {ClientID: "cid", AuthURL: srv.URL + "/auth", TokenURL: srv.URL},
		},
	}
	ep := config.EndpointConfig{AuthMode: config.AuthModeOAuth, OAuthProfile: "p"}
	src, err := NewTokenSourceForEndpoint(cfg, "ep", ep)
	if err != nil {
		t.Fatalf("NewTokenSourceForEndpoint: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = src.TokenContext(ctx)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected cancellation error, got nil")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("TokenContext took %v, expected prompt cancellation", elapsed)
	}
}

func TestResolve_RejectsInsecureRemoteURL(t *testing.T) {
	t.Setenv("WAKIL_AUTH", filepath.Join(t.TempDir(), "auth.json"))
	cfg := config.Config{
		OAuthProfiles: map[string]config.OAuthProfileConfig{
			"p": {ClientID: "cid", AuthURL: "https://idp.example.com/auth", TokenURL: "http://idp.example.com/token"},
		},
	}
	if _, _, err := Resolve(cfg, "ep", config.EndpointConfig{OAuthProfile: "p"}); err == nil {
		t.Fatal("Resolve accepted insecure remote token_url")
	}

	badCfg := OAuthConfig{ClientID: "cid", AuthURL: "http://idp.example.com/auth", TokenURL: "http://idp.example.com/token"}
	if _, err := badCfg.Exchange(context.Background(), "c", "v", "http://127.0.0.1:1/callback"); err == nil {
		t.Fatal("Exchange accepted insecure remote token_url")
	}
	store := NewTokenStore(filepath.Join(t.TempDir(), "auth.json"))
	if _, err := LoopbackFlow(context.Background(), badCfg, store, "p", true, strings.NewReader(""), io.Discard, io.Discard); err == nil {
		t.Fatal("LoopbackFlow accepted insecure remote auth_url")
	}
}

func TestResolve_CustomURLsDoNotDefaultToGoogle(t *testing.T) {
	t.Setenv("WAKIL_AUTH", filepath.Join(t.TempDir(), "auth.json"))
	cfg := config.Config{
		OAuthProfiles: map[string]config.OAuthProfileConfig{
			"custom": {ClientID: "cid", AuthURL: "https://idp.example.com/auth", TokenURL: "https://idp.example.com/token"},
		},
	}
	res, _, err := Resolve(cfg, "ep", config.EndpointConfig{OAuthProfile: "custom"})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if res.Provider == "google" {
		t.Fatalf("Provider = %q, want non-google for custom URLs", res.Provider)
	}
	if got := res.AuthCodeURL("ch", "st", "http://127.0.0.1:9999/callback"); strings.Contains(got, "access_type=offline") {
		t.Fatalf("AuthCodeURL unexpectedly added Google-specific params: %s", got)
	}
}

func TestExchange_ScrubsRetrieveErrorBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"invalid_grant","detail":"Bearer supersecret_bearer_token_1234567890"}`)
	}))
	defer srv.Close()

	cfg := OAuthConfig{ClientID: "cid", AuthURL: srv.URL + "/auth", TokenURL: srv.URL}
	_, err := cfg.Exchange(context.Background(), "code", "verifier", "http://127.0.0.1:1234/callback")
	if err == nil {
		t.Fatal("expected error from 400 token endpoint")
	}
	if strings.Contains(err.Error(), "supersecret_bearer_token_1234567890") {
		t.Fatalf("Exchange error leaked raw bearer token: %v", err)
	}
}

func TestLoopbackFlow_HTTPListenerRejectsBadRequestsAndSucceeds(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "lb-at",
			"token_type":    "Bearer",
			"expires_in":    3600,
			"refresh_token": "lb-rt",
		})
	}))
	defer srv.Close()

	dir := filepath.Join(t.TempDir(), "auth")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	store := NewTokenStore(filepath.Join(dir, "auth.json"))
	t.Setenv("BROWSER", "/bin/true")

	pr, pw := io.Pipe()
	urlCh := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(pr)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if strings.HasPrefix(line, "http://") || strings.HasPrefix(line, "https://") {
				select {
				case urlCh <- line:
				default:
				}
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	type res struct {
		tok *Token
		err error
	}
	done := make(chan res, 1)
	cfg := OAuthConfig{ClientID: "cid", AuthURL: srv.URL + "/auth", TokenURL: srv.URL}
	go func() {
		tok, err := LoopbackFlow(ctx, cfg, store, "p", false, bytes.NewReader(nil), io.Discard, pw)
		_ = pw.Close()
		done <- res{tok, err}
	}()

	var authURLStr string
	select {
	case authURLStr = <-urlCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for auth URL")
	}

	u, err := url.Parse(authURLStr)
	if err != nil {
		t.Fatalf("parse authURL: %v", err)
	}
	redirectURI := u.Query().Get("redirect_uri")
	state := u.Query().Get("state")

	// 1. POST must be rejected with 405.
	resp, err := http.Post(redirectURI+"?state="+state+"&code=x", "text/plain", nil)
	if err != nil {
		t.Fatalf("POST callback: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d, want 405", resp.StatusCode)
	}

	// 2. Wrong state must be rejected with 400 and keep server alive.
	resp, err = http.Get(redirectURI + "?state=wrong&code=x")
	if err != nil {
		t.Fatalf("GET wrong state: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("wrong state status = %d, want 400", resp.StatusCode)
	}

	// 3. Valid GET must succeed with 200.
	resp, err = http.Get(redirectURI + "?state=" + state + "&code=good-code")
	if err != nil {
		t.Fatalf("GET valid callback: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid callback status = %d, want 200", resp.StatusCode)
	}

	r := <-done
	if r.err != nil {
		t.Fatalf("LoopbackFlow: %v", r.err)
	}
	if r.tok == nil || r.tok.AccessToken != "lb-at" {
		t.Fatalf("tok = %+v, want AccessToken lb-at", r.tok)
	}
}
