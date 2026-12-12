package auth

import (
	"bufio"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// LoopbackFlow executes the interactive authorization-code flow using a local
// loopback HTTP listener or manual prompt fallback.
func LoopbackFlow(ctx context.Context, cfg OAuthConfig, store *TokenStore, profile string, noBrowser bool, stdin io.Reader, stdout, stderr io.Writer) (*Token, error) {
	if err := ValidateOAuthURL("auth_url", cfg.AuthURL); err != nil {
		return nil, err
	}
	if err := ValidateOAuthURL("token_url", cfg.TokenURL); err != nil {
		return nil, err
	}
	verifier, err := NewCodeVerifier()
	if err != nil {
		return nil, fmt.Errorf("create code verifier: %w", err)
	}
	challenge := CodeChallengeS256(verifier)
	state, err := NewState()
	if err != nil {
		return nil, fmt.Errorf("create state: %w", err)
	}

	if noBrowser {
		return runManualFlow(ctx, cfg, store, profile, verifier, challenge, state, stdin, stdout, stderr)
	}

	listenAddr := fmt.Sprintf("127.0.0.1:%d", cfg.RedirectPort)
	listener, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return nil, fmt.Errorf("listen on loopback %s: %w", listenAddr, err)
	}
	defer listener.Close()

	port := listener.Addr().(*net.TCPAddr).Port
	redirectURI := fmt.Sprintf("http://127.0.0.1:%d/callback", port)
	authURL := cfg.AuthCodeURL(challenge, state, redirectURI)

	type flowResult struct {
		token *Token
		err   error
	}
	resCh := make(chan flowResult, 1)

	var once sync.Once
	mux := http.NewServeMux()
	server := &http.Server{
		Handler:      mux,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
	}

	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		host := r.Host
		if !strings.HasPrefix(host, "127.0.0.1:") && !strings.HasPrefix(host, "localhost:") && host != "127.0.0.1" && host != "localhost" {
			http.Error(w, "Invalid Host header", http.StatusBadRequest)
			return
		}

		q := r.URL.Query()
		gotState := q.Get("state")
		if subtle.ConstantTimeCompare([]byte(gotState), []byte(state)) != 1 {
			http.Error(w, "CSRF state mismatch", http.StatusBadRequest)
			return
		}

		once.Do(func() {
			if errParam := q.Get("error"); errParam != "" {
				desc := q.Get("error_description")
				errMsg := fmt.Sprintf("oauth provider error: %s (%s)", errParam, desc)
				http.Error(w, "Authentication failed: "+errParam, http.StatusBadRequest)
				resCh <- flowResult{err: errors.New(errMsg)}
				return
			}

			code := q.Get("code")
			if code == "" {
				http.Error(w, "Missing authorization code", http.StatusBadRequest)
				resCh <- flowResult{err: errors.New("missing authorization code")}
				return
			}

			ot, err := cfg.Exchange(ctx, code, verifier, redirectURI)
			if err != nil {
				http.Error(w, "Token exchange failed", http.StatusInternalServerError)
				resCh <- flowResult{err: fmt.Errorf("token exchange: %w", err)}
				return
			}

			tok := TokenFromOAuth2(ot, Token{}, cfg.Provider, cfg.ClientID, cfg.ClientSecretEnv, cfg.AuthURL, cfg.TokenURL, cfg.Scopes, time.Now())
			if err := store.Save(profile, tok); err != nil {
				http.Error(w, "Failed to save token", http.StatusInternalServerError)
				resCh <- flowResult{err: fmt.Errorf("save token: %w", err)}
				return
			}

			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "<!DOCTYPE html><html><body><h1>Signed in successfully</h1><p>Wakil is now authenticated. You may close this tab.</p></body></html>")
			resCh <- flowResult{token: &tok}
		})
	})

	go func() {
		_ = server.Serve(listener)
	}()

	fmt.Fprintf(stderr, "Opening authorization URL in browser:\n%s\n", authURL)
	if berr := OpenBrowser(authURL); berr != nil {
		fmt.Fprintf(stderr, "Note: could not open browser automatically: %v\nPlease open the URL manually.\n", berr)
	}

	select {
	case <-ctx.Done():
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer shutCancel()
		_ = server.Shutdown(shutCtx)
		return nil, ctx.Err()
	case res := <-resCh:
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer shutCancel()
		_ = server.Shutdown(shutCtx)
		return res.token, res.err
	}
}

func runManualFlow(ctx context.Context, cfg OAuthConfig, store *TokenStore, profile, verifier, challenge, state string, stdin io.Reader, stdout, stderr io.Writer) (*Token, error) {
	port := cfg.RedirectPort
	if port == 0 {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, fmt.Errorf("allocate redirect port: %w", err)
		}
		port = l.Addr().(*net.TCPAddr).Port
		_ = l.Close()
	}
	redirectURI := fmt.Sprintf("http://127.0.0.1:%d/callback", port)
	authURL := cfg.AuthCodeURL(challenge, state, redirectURI)

	fmt.Fprintln(stderr, "1. Open the following URL in your browser to sign in:")
	fmt.Fprintln(stderr, authURL)
	fmt.Fprintln(stderr, "\n2. After completing sign-in, your browser will redirect to a loopback URL.")
	fmt.Fprintln(stderr, "   Copy the FULL redirect URL from your browser's address bar and paste it below.")
	fmt.Fprint(stderr, "\nEnter full callback URL: ")

	scanner := bufio.NewScanner(stdin)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return nil, fmt.Errorf("read callback URL: %w", err)
		}
		return nil, errors.New("canceled: no URL provided")
	}
	rawInput := strings.TrimSpace(scanner.Text())
	if rawInput == "" {
		return nil, errors.New("empty callback URL provided")
	}

	u, err := url.Parse(rawInput)
	if err != nil {
		return nil, fmt.Errorf("parse pasted callback URL: %w", err)
	}
	q := u.Query()
	if errParam := q.Get("error"); errParam != "" {
		desc := q.Get("error_description")
		return nil, fmt.Errorf("oauth provider error: %s (%s)", errParam, desc)
	}

	gotState := q.Get("state")
	if gotState == "" {
		return nil, errors.New("state parameter missing from pasted URL (bare authorization codes are rejected for security)")
	}
	if subtle.ConstantTimeCompare([]byte(gotState), []byte(state)) != 1 {
		return nil, errors.New("CSRF state mismatch: the pasted callback URL does not match this login session")
	}

	code := q.Get("code")
	if code == "" {
		return nil, errors.New("no authorization code found in pasted URL")
	}

	ot, err := cfg.Exchange(ctx, code, verifier, redirectURI)
	if err != nil {
		return nil, fmt.Errorf("token exchange: %w", err)
	}

	tok := TokenFromOAuth2(ot, Token{}, cfg.Provider, cfg.ClientID, cfg.ClientSecretEnv, cfg.AuthURL, cfg.TokenURL, cfg.Scopes, time.Now())
	if err := store.Save(profile, tok); err != nil {
		return nil, fmt.Errorf("save token: %w", err)
	}
	return &tok, nil
}
