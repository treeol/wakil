package auth

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestStore_SaveGetDelete(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth", "auth.json")
	store := NewTokenStore(path)
	expiry := time.Date(2031, time.January, 2, 3, 4, 5, 0, time.UTC)
	updatedAt := time.Date(2030, time.December, 1, 2, 3, 4, 0, time.UTC)

	googleToken := Token{
		AccessToken:  "google-access-token",
		TokenType:    "Bearer",
		RefreshToken: "google-refresh-token",
		Expiry:       expiry,
		Provider:     "google",
		Scopes:       []string{"openid", "email"},
		UpdatedAt:    updatedAt,
	}
	if err := store.Save("google", googleToken); err != nil {
		t.Fatalf("Save(google): %v", err)
	}

	got, ok, err := store.Get("google")
	if err != nil {
		t.Fatalf("Get(google): %v", err)
	}
	if !ok {
		t.Fatalf("Get(google): ok = false, want true")
	}
	if !reflect.DeepEqual(got, googleToken) {
		t.Errorf("Get(google) = %#v, want %#v", got, googleToken)
	}

	customToken := Token{
		AccessToken:  "custom-access-token",
		TokenType:    "Bearer",
		RefreshToken: "custom-refresh-token",
		Expiry:       expiry,
		Provider:     "custom",
		Scopes:       []string{"openid"},
		UpdatedAt:    updatedAt,
	}
	if err := store.Save("custom", customToken); err != nil {
		t.Fatalf("Save(custom): %v", err)
	}

	profiles, err := store.Profiles()
	if err != nil {
		t.Fatalf("Profiles(): %v", err)
	}
	if want := []string{"custom", "google"}; !slices.Equal(profiles, want) {
		t.Errorf("Profiles() = [%s], want [%s]", strings.Join(profiles, " "), strings.Join(want, " "))
	}

	if deleted, err := store.Delete("google"); err != nil {
		t.Fatalf("Delete(google): %v", err)
	} else if !deleted {
		t.Errorf("Delete(google) = false, want true")
	}

	if _, ok, err := store.Get("google"); err != nil {
		t.Fatalf("Get(google) after Delete: %v", err)
	} else if ok {
		t.Errorf("Get(google) after Delete: ok = true, want false")
	}

	if deleted, err := store.Delete("custom"); err != nil {
		t.Fatalf("Delete(custom): %v", err)
	} else if !deleted {
		t.Errorf("Delete(custom) = false, want true")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("Stat(%q) after deleting last profile: err = %v, want not exist", path, err)
	}
}

func TestStore_Permissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "auth")
	path := filepath.Join(dir, "auth.json")
	store := NewTokenStore(path)
	tok := Token{
		AccessToken:  "google-access-token",
		TokenType:    "Bearer",
		RefreshToken: "google-refresh-token",
		Expiry:       time.Date(2031, time.January, 2, 3, 4, 5, 0, time.UTC),
		Provider:     "google",
		UpdatedAt:    time.Date(2030, time.December, 1, 2, 3, 4, 0, time.UTC),
	}
	if err := store.Save("google", tok); err != nil {
		t.Fatalf("Save(google): %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat(%q): %v", path, err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("file mode = %04o, want 0600", mode)
	}

	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("Stat(%q): %v", dir, err)
	}
	if mode := dirInfo.Mode().Perm(); mode != 0o700 {
		t.Errorf("dir mode = %04o, want 0700", mode)
	}

	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatalf("Chmod(%q, 0644): %v", path, err)
	}
	if _, err := store.Load(); err == nil {
		t.Fatalf("Load() with 0644 file: err = nil, want ErrInsecurePermissions")
	} else {
		var insecure *ErrInsecurePermissions
		if !errors.As(err, &insecure) {
			t.Fatalf("Load() with 0644 file: err = %T (%v), want *ErrInsecurePermissions", err, err)
		}
	}

	// Replace the regular file with a symlink; Load must reject it.
	target := filepath.Join(t.TempDir(), "real-auth.json")
	if err := os.WriteFile(target, []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(%q): %v", target, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatalf("Remove(%q): %v", path, err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatalf("Symlink(%q, %q): %v", target, path, err)
	}
	if _, err := store.Load(); err == nil {
		t.Fatalf("Load() via symlink: err = nil, want ErrInsecurePermissions")
	} else {
		var insecure *ErrInsecurePermissions
		if !errors.As(err, &insecure) {
			t.Fatalf("Load() via symlink: err = %T (%v), want *ErrInsecurePermissions", err, err)
		}
	}
}

func TestStore_SaveMergesProfiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth", "auth.json")
	store1 := NewTokenStore(path)
	store2 := NewTokenStore(path)
	expiry := time.Date(2031, time.January, 2, 3, 4, 5, 0, time.UTC)
	updatedAt := time.Date(2030, time.December, 1, 2, 3, 4, 0, time.UTC)

	tok1 := Token{
		AccessToken:  "access-token-one",
		TokenType:    "Bearer",
		RefreshToken: "refresh-token-one",
		Expiry:       expiry,
		Provider:     "google",
		UpdatedAt:    updatedAt,
	}
	tok2 := Token{
		AccessToken:  "access-token-two",
		TokenType:    "Bearer",
		RefreshToken: "refresh-token-two",
		Expiry:       expiry,
		Provider:     "google",
		UpdatedAt:    updatedAt,
	}

	if err := store1.Save("p1", tok1); err != nil {
		t.Fatalf("store1.Save(p1): %v", err)
	}
	if err := store2.Save("p2", tok2); err != nil {
		t.Fatalf("store2.Save(p2): %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", path, err)
	}
	content := string(data)
	for _, profile := range []string{"p1", "p2"} {
		if !strings.Contains(content, `"`+profile+`"`) {
			t.Errorf("file content = %s, want it to contain profile %q", content, profile)
		}
	}

	profiles, err := store1.Profiles()
	if err != nil {
		t.Fatalf("Profiles(): %v", err)
	}
	if want := []string{"p1", "p2"}; !slices.Equal(profiles, want) {
		t.Errorf("Profiles() = [%s], want [%s]", strings.Join(profiles, " "), strings.Join(want, " "))
	}
}

func TestStore_ConcurrentAccess(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	path := filepath.Join(t.TempDir(), "auth", "auth.json")
	store := NewTokenStore(path)
	expiry := time.Date(2031, time.January, 2, 3, 4, 5, 0, time.UTC)
	updatedAt := time.Date(2030, time.December, 1, 2, 3, 4, 0, time.UTC)
	wantProfiles := []string{
		"profile-0", "profile-1", "profile-2", "profile-3", "profile-4",
		"profile-5", "profile-6", "profile-7", "profile-8", "profile-9",
	}

	errCh := make(chan string, len(wantProfiles))
	var wg sync.WaitGroup
	for _, profile := range wantProfiles {
		wg.Add(1)
		go func(profile string) {
			defer wg.Done()

			if err := ctx.Err(); err != nil {
				errCh <- profile + ": context: " + err.Error()
				return
			}

			tok := Token{
				AccessToken:  "access-token-for-" + profile,
				TokenType:    "Bearer",
				RefreshToken: "refresh-token-for-" + profile,
				Expiry:       expiry,
				Provider:     "google",
				UpdatedAt:    updatedAt,
			}
			if err := store.Save(profile, tok); err != nil {
				errCh <- profile + ": Save: " + err.Error()
				return
			}

			got, ok, err := store.Get(profile)
			if err != nil {
				errCh <- profile + ": Get: " + err.Error()
				return
			}
			if !ok {
				errCh <- profile + ": Get ok = false after Save, want true"
				return
			}
			if !reflect.DeepEqual(got, tok) {
				errCh <- profile + ": Get returned a different token after Save"
				return
			}

			if _, err := store.Profiles(); err != nil {
				errCh <- profile + ": Profiles: " + err.Error()
				return
			}
			if _, err := store.Load(); err != nil {
				errCh <- profile + ": Load: " + err.Error()
			}
		}(profile)
	}
	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Error(msg)
	}

	profiles, err := store.Profiles()
	if err != nil {
		t.Fatalf("Profiles() after concurrent access: %v", err)
	}
	if !slices.Equal(profiles, wantProfiles) {
		t.Errorf("Profiles() after concurrent access = [%s], want [%s]",
			strings.Join(profiles, " "), strings.Join(wantProfiles, " "))
	}
}

func TestToken_RedactedString(t *testing.T) {
	expiry := time.Date(2031, time.January, 2, 3, 4, 5, 0, time.UTC)
	tok := Token{
		AccessToken:  "secret_access_token_123",
		TokenType:    "Bearer",
		RefreshToken: "secret_refresh_token_456",
		Expiry:       expiry,
		Provider:     "google",
		Scopes:       []string{"openid", "email"},
		UpdatedAt:    time.Date(2030, time.December, 1, 2, 3, 4, 0, time.UTC),
	}

	cases := []struct {
		name string
		got  string
	}{
		{name: "String", got: tok.String()},
		{name: "GoString", got: tok.GoString()},
	}
	for _, tc := range cases {
		if !strings.Contains(tc.got, "google") {
			t.Errorf("%s() = %q, want it to contain provider %q", tc.name, tc.got, "google")
		}
		if want := expiry.Format(time.RFC3339); !strings.Contains(tc.got, want) {
			t.Errorf("%s() = %q, want it to contain expiry %q", tc.name, tc.got, want)
		}
		if strings.Contains(tc.got, "secret_access_token_123") {
			t.Errorf("%s() = %q, must not contain the access token", tc.name, tc.got)
		}
		if strings.Contains(tc.got, "secret_refresh_token_456") {
			t.Errorf("%s() = %q, must not contain the refresh token", tc.name, tc.got)
		}
	}
}
