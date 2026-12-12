package auth

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/oauth2"
)

// Token is one profile's persisted OAuth token and metadata.
type Token struct {
	AccessToken     string    `json:"access_token"`
	TokenType       string    `json:"token_type,omitempty"`
	RefreshToken    string    `json:"refresh_token,omitempty"`
	Expiry          time.Time `json:"expiry"`
	Provider        string    `json:"provider,omitempty"`
	Scopes          []string  `json:"scopes,omitempty"`
	ClientID        string    `json:"client_id,omitempty"`
	ClientSecretEnv string    `json:"client_secret_env,omitempty"`
	AuthURL         string    `json:"auth_url,omitempty"`
	TokenURL        string    `json:"token_url,omitempty"`
	UpdatedAt       time.Time `json:"updated_at"`
}

func (t Token) String() string {
	return fmt.Sprintf("auth.Token{provider:%q, expiry:%s, updated_at:%s}", t.Provider, t.Expiry.Format(time.RFC3339), t.UpdatedAt.Format(time.RFC3339))
}

func (t Token) GoString() string {
	return t.String()
}

func (t Token) OAuth2Token() *oauth2.Token {
	return &oauth2.Token{
		AccessToken:  t.AccessToken,
		TokenType:    t.TokenType,
		RefreshToken: t.RefreshToken,
		Expiry:       t.Expiry,
	}
}

func TokenFromOAuth2(ot *oauth2.Token, prev Token, provider, clientID, clientSecretEnv, authURL, tokenURL string, scopes []string, now time.Time) Token {
	rt := ot.RefreshToken
	if rt == "" {
		rt = prev.RefreshToken
	}
	tt := ot.TokenType
	if tt == "" {
		tt = "Bearer"
	}
	return Token{
		AccessToken:     ot.AccessToken,
		TokenType:       tt,
		RefreshToken:    rt,
		Expiry:          ot.Expiry,
		Provider:        provider,
		Scopes:          scopes,
		ClientID:        clientID,
		ClientSecretEnv: clientSecretEnv,
		AuthURL:         authURL,
		TokenURL:        tokenURL,
		UpdatedAt:       now,
	}
}

type ErrInsecurePermissions struct {
	Path   string
	Reason string
}

func (e *ErrInsecurePermissions) Error() string {
	return fmt.Sprintf("insecure permissions for %s: %s", e.Path, e.Reason)
}

type TokenStore struct {
	path     string
	mu       sync.RWMutex
	now      func() time.Time
	lockWait time.Duration
}

func NewTokenStore(path string) *TokenStore {
	return &TokenStore{
		path:     path,
		now:      time.Now,
		lockWait: 20 * time.Second,
	}
}

func (s *TokenStore) lockFile(ctx context.Context) (func(), error) {
	lockPath := s.path + ".lock"
	dir := filepath.Dir(lockPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create lock dir: %w", err)
	}

	nonceBytes := make([]byte, 16)
	if _, err := rand.Read(nonceBytes); err != nil {
		return nil, fmt.Errorf("random nonce: %w", err)
	}
	nonce := hex.EncodeToString(nonceBytes)
	pid := os.Getpid()
	payload := fmt.Sprintf("%d %s\n", pid, nonce)

	deadline := s.now().Add(s.lockWait)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}

	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			if _, werr := f.WriteString(payload); werr != nil {
				f.Close()
				_ = os.Remove(lockPath)
				return nil, fmt.Errorf("write lock payload: %w", werr)
			}
			_ = f.Sync()
			f.Close()

			var once sync.Once
			unlock := func() {
				once.Do(func() {
					content, rerr := os.ReadFile(lockPath)
					if rerr == nil && strings.TrimSpace(string(content)) == strings.TrimSpace(payload) {
						_ = os.Remove(lockPath)
					}
				})
			}
			return unlock, nil
		}

		if !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("acquire lock: %w", err)
		}

		fi, serr := os.Stat(lockPath)
		if serr == nil && time.Since(fi.ModTime()) > 30*time.Second {
			content, rerr := os.ReadFile(lockPath)
			if rerr == nil {
				// An old empty lock file means the writer crashed after
				// creating it but before writing its payload, so it is stale.
				if len(strings.TrimSpace(string(content))) == 0 {
					_ = os.Remove(lockPath)
					continue
				}
				parts := strings.Fields(string(content))
				if len(parts) > 0 {
					if oldPID, perr := strconv.Atoi(parts[0]); perr == nil {
						if kerr := syscall.Kill(oldPID, 0); errors.Is(kerr, syscall.ESRCH) {
							_ = os.Remove(lockPath)
							continue
						}
					}
				}
			}
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(10 * time.Millisecond):
			if time.Now().After(deadline) {
				return nil, fmt.Errorf("timeout waiting for lock on %s", lockPath)
			}
		}
	}
}

func (s *TokenStore) loadRaw() (map[string]Token, error) {
	data, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return make(map[string]Token), nil
		}
		return nil, fmt.Errorf("read auth store: %w", err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return make(map[string]Token), nil
	}
	var res map[string]Token
	if err := json.Unmarshal(data, &res); err != nil {
		return nil, fmt.Errorf("parse auth store %s: %w", s.path, err)
	}
	if res == nil {
		res = make(map[string]Token)
	}
	return res, nil
}

func (s *TokenStore) Load() (map[string]Token, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	fi, err := os.Lstat(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return make(map[string]Token), nil
		}
		return nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return nil, &ErrInsecurePermissions{Path: s.path, Reason: "symlinks are forbidden"}
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, &ErrInsecurePermissions{Path: s.path, Reason: fmt.Sprintf("file permissions %04o are too open (want 0600)", fi.Mode().Perm())}
	}

	dir := filepath.Dir(s.path)
	if dirFi, err := os.Stat(dir); err == nil {
		if dirFi.Mode().Perm()&0o077 != 0 {
			return nil, &ErrInsecurePermissions{Path: dir, Reason: fmt.Sprintf("directory permissions %04o are too open (want 0700)", dirFi.Mode().Perm())}
		}
	}

	return s.loadRaw()
}

func (s *TokenStore) Save(profile string, tok Token) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	unlock, err := s.lockFile(context.Background())
	if err != nil {
		return err
	}
	defer unlock()

	return s.saveLocked(profile, tok)
}

// saveLocked writes tok for profile without acquiring the file lock.
// Callers must already hold the file lock, which serializes writers.
func (s *TokenStore) saveLocked(profile string, tok Token) error {
	tokens, err := s.loadRaw()
	if err != nil {
		return err
	}
	tokens[profile] = tok

	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create auth dir: %w", err)
	}

	raw, err := json.MarshalIndent(tokens, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal tokens: %w", err)
	}
	raw = append(raw, '\n')

	tmpFile, err := os.CreateTemp(dir, "auth.json.tmp-*")
	if err != nil {
		return fmt.Errorf("create temp auth file: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer func() { _ = os.Remove(tmpPath) }()

	if err := os.Chmod(tmpPath, 0o600); err != nil {
		tmpFile.Close()
		return fmt.Errorf("chmod temp auth file: %w", err)
	}

	if _, err := tmpFile.Write(raw); err != nil {
		tmpFile.Close()
		return fmt.Errorf("write temp auth file: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		tmpFile.Close()
		return fmt.Errorf("sync temp auth file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp auth file: %w", err)
	}

	if err := os.Rename(tmpPath, s.path); err != nil {
		return fmt.Errorf("rename auth file: %w", err)
	}

	if df, err := os.Open(dir); err == nil {
		_ = df.Sync()
		df.Close()
	}

	return nil
}

func (s *TokenStore) Get(profile string) (Token, bool, error) {
	tokens, err := s.Load()
	if err != nil {
		return Token{}, false, err
	}
	tok, ok := tokens[profile]
	return tok, ok, nil
}

func (s *TokenStore) Profiles() ([]string, error) {
	tokens, err := s.Load()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(tokens))
	for k := range tokens {
		names = append(names, k)
	}
	slices.Sort(names)
	return names, nil
}

func (s *TokenStore) Delete(profile string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	unlock, err := s.lockFile(context.Background())
	if err != nil {
		return false, err
	}
	defer unlock()

	tokens, err := s.loadRaw()
	if err != nil {
		return false, err
	}
	if _, ok := tokens[profile]; !ok {
		return false, nil
	}

	delete(tokens, profile)

	if len(tokens) == 0 {
		if err := os.Remove(s.path); err != nil && !os.IsNotExist(err) {
			return false, fmt.Errorf("remove empty auth file: %w", err)
		}
		if df, err := os.Open(filepath.Dir(s.path)); err == nil {
			_ = df.Sync()
			df.Close()
		}
		return true, nil
	}

	dir := filepath.Dir(s.path)
	raw, err := json.MarshalIndent(tokens, "", "  ")
	if err != nil {
		return false, fmt.Errorf("marshal tokens: %w", err)
	}
	raw = append(raw, '\n')

	tmpFile, err := os.CreateTemp(dir, "auth.json.tmp-*")
	if err != nil {
		return false, fmt.Errorf("create temp auth file: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer func() { _ = os.Remove(tmpPath) }()

	if err := os.Chmod(tmpPath, 0o600); err != nil {
		tmpFile.Close()
		return false, fmt.Errorf("chmod temp auth file: %w", err)
	}
	if _, err := tmpFile.Write(raw); err != nil {
		tmpFile.Close()
		return false, fmt.Errorf("write temp auth file: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		tmpFile.Close()
		return false, fmt.Errorf("sync temp auth file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return false, fmt.Errorf("close temp auth file: %w", err)
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		return false, fmt.Errorf("rename auth file: %w", err)
	}
	if df, err := os.Open(dir); err == nil {
		_ = df.Sync()
		df.Close()
	}
	return true, nil
}
