package auth

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAuthorizeURL(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "token"))
	raw, err := store.AuthorizationURL(DefaultClientID)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	if query.Get("client_id") != DefaultClientID || query.Get("response_type") != "token" || len(query.Get("state")) < 32 {
		t.Fatal("authorize query lacked required parameters")
	}
	// AniList rejects the request when a redirect is supplied explicitly.
	if _, ok := query["redirect_uri"]; ok {
		t.Fatal("authorize query included redirect_uri")
	}
	info, err := os.Stat(store.authorizationStatePath())
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("OAuth state permissions = %v", info.Mode().Perm())
	}
	secondRaw, err := store.AuthorizationURL(DefaultClientID)
	if err != nil {
		t.Fatal(err)
	}
	second, err := url.Parse(secondRaw)
	if err != nil {
		t.Fatal(err)
	}
	if second.Query().Get("state") == query.Get("state") {
		t.Fatal("AuthorizationURL() reused OAuth state")
	}
	if _, err := store.AuthorizationURL(" "); err == nil {
		t.Fatal("AuthorizeURL() accepted an empty client ID")
	}
}

func pendingState(t *testing.T, store *Store) string {
	t.Helper()
	raw, err := store.AuthorizationURL(DefaultClientID)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal("could not parse authorization URL")
	}
	return url.QueryEscape(parsed.Query().Get("state"))
}

func TestCompleteAuthorization(t *testing.T) {
	tests := []struct {
		name string
		uri  string
		want string
		err  bool
	}{
		{
			name: "fragment token",
			uri:  "tarragon-anime://auth#access_token=abc123&state=%s&token_type=Bearer&expires_in=31536000",
			want: "abc123",
		},
		{
			name: "query token",
			uri:  "tarragon-anime://auth?access_token=xyz789&state=%s",
			want: "xyz789",
		},
		{
			name: "denied",
			uri:  "tarragon-anime://auth?error=access_denied&error_description=User+denied&state=%s",
			err:  true,
		},
		{name: "missing token", uri: "tarragon-anime://auth?state=%s", err: true},
		{name: "blank token", uri: "tarragon-anime://auth?access_token=++&state=%s", err: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "token")
			state := pendingState(t, NewStore(path))
			err := NewStore(path).CompleteAuthorization(fmt.Sprintf(test.uri, state))
			if (err != nil) != test.err {
				t.Fatalf("CompleteAuthorization() error = %v, want error %v", err, test.err)
			}
			if token, err := NewStore(path).Token(); err != nil || token != test.want {
				t.Fatalf("Token() did not match expected value: %v", err)
			}
		})
	}
}

func TestCompleteAuthorizationRequiresExactRedirectAndMatchingState(t *testing.T) {
	tests := []string{
		"https://auth#access_token=abc&state=%s",
		"tarragon-anime://other#access_token=abc&state=%s",
		"tarragon-anime://auth/#access_token=abc&state=%s",
		"tarragon-anime://auth:123#access_token=abc&state=%s",
		"tarragon-anime://user@auth#access_token=abc&state=%s",
	}
	for _, callback := range tests {
		t.Run(callback, func(t *testing.T) {
			store := NewStore(filepath.Join(t.TempDir(), "token"))
			if err := store.CompleteAuthorization(fmt.Sprintf(callback, pendingState(t, store))); err == nil {
				t.Fatal("CompleteAuthorization() accepted an unexpected redirect")
			}
		})
	}

	path := filepath.Join(t.TempDir(), "token")
	store := NewStore(path)
	state := pendingState(t, store)
	if err := NewStore(path).CompleteAuthorization("tarragon-anime://auth#access_token=attacker&state=wrong"); err == nil || !strings.Contains(err.Error(), "did not match") {
		t.Fatalf("CompleteAuthorization() mismatched state error = %v", err)
	}
	if err := NewStore(path).CompleteAuthorization("tarragon-anime://auth#access_token=legitimate&state=" + state); err != nil {
		t.Fatalf("CompleteAuthorization() after mismatch: %v", err)
	}
}

func TestOAuthStateWorksAcrossStoresAndIsOneTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	callback := "tarragon-anime://auth#access_token=abc&state=" + pendingState(t, NewStore(path))
	if err := NewStore(path).CompleteAuthorization(callback); err != nil {
		t.Fatal(err)
	}
	if err := NewStore(path).CompleteAuthorization(callback); err == nil {
		t.Fatal("CompleteAuthorization() accepted a replayed callback")
	}
}

func TestOAuthStateMatchingCallbackIsAtomicallyOneTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	callback := "tarragon-anime://auth#access_token=abc&state=" + pendingState(t, NewStore(path))
	start := make(chan struct{})
	results := make(chan error, 2)
	for range 2 {
		go func() {
			<-start
			results <- NewStore(path).CompleteAuthorization(callback)
		}()
	}
	close(start)
	successes := 0
	for range 2 {
		if err := <-results; err == nil {
			successes++
		}
	}
	if successes != 1 {
		t.Fatalf("matching callback successes = %d, want 1", successes)
	}
}

func TestCompleteAuthorizationRejectsExpiredState(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "token"))
	if err := os.WriteFile(store.authorizationStatePath(), []byte(fmt.Sprintf("%d\nexpired\n", time.Now().Add(-time.Minute).Unix())), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteAuthorization("tarragon-anime://auth#access_token=abc&state=expired"); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("CompleteAuthorization() expired state error = %v", err)
	}
}

func TestCompleteAuthorizationRedactsCallbackErrors(t *testing.T) {
	for _, test := range []struct{ uri, want string }{
		{"tarragon-anime://auth/%%ZZ#access_token=private&state=%s", "invalid callback URI"},
		{"tarragon-anime://auth?access_token=private%%ZZ&state=%s", "invalid callback query"},
		{"tarragon-anime://auth#access_token=private%%25ZZ&state=%s", "invalid callback fragment"},
		{"tarragon-anime://auth/private#state=%s", "unexpected callback authority or path"},
		{"tarragon-anime://auth?error=private&error_description=%s", "callback did not contain OAuth state"},
		{"tarragon-anime://auth?error=private&error_description=private&state=%s", "AniList denied authorization"},
	} {
		store := NewStore(filepath.Join(t.TempDir(), "token"))
		if err := store.CompleteAuthorization(fmt.Sprintf(test.uri, pendingState(t, store))); err == nil || err.Error() != test.want {
			t.Errorf("CompleteAuthorization() did not return sanitized error %q", test.want)
		}
	}
}

func TestDeleteCancelsPendingAuthorization(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	store := NewStore(path)
	if err := store.CompleteAuthorization("tarragon-anime://auth#access_token=old&state=" + pendingState(t, store)); err != nil {
		t.Fatal(err)
	}
	callback := "tarragon-anime://auth#access_token=late&state=" + pendingState(t, store)
	if err := NewStore(path).Delete(); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteAuthorization(callback); err == nil || err.Error() != "no pending AniList login was found" {
		t.Fatal("late callback was not rejected for missing state")
	}
	if token, err := store.Token(); err != nil || token != "" {
		t.Fatalf("Token() was not empty after logout and late callback: %v", err)
	}
}

func TestDeleteRacesWithCompleteAuthorization(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	for range 32 {
		store := NewStore(path)
		callback := "tarragon-anime://auth#access_token=racing&state=" + pendingState(t, store)
		start := make(chan struct{})
		result := make(chan error, 1)
		go func() {
			<-start
			result <- NewStore(path).CompleteAuthorization(callback)
		}()
		close(start)
		logoutErr := store.Delete()
		callbackErr := <-result
		if logoutErr != nil {
			t.Fatal(logoutErr)
		}
		if callbackErr != nil && callbackErr.Error() != "no pending AniList login was found" {
			t.Fatalf("unexpected callback error: %v", callbackErr)
		}
		if token, err := store.Token(); err != nil || token != "" {
			t.Fatalf("Token() was not empty after logout raced with callback: %v", err)
		}
	}
}

func TestDeleteRemovesStateBeforeToken(t *testing.T) {
	for _, blocked := range []string{"state", "token"} {
		t.Run(blocked, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "token")
			store := NewStore(path)
			pendingState(t, store)
			if err := os.WriteFile(path, []byte("old\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			blockedPath, wantError := store.authorizationStatePath(), "remove pending OAuth state"
			if blocked == "token" {
				blockedPath, wantError = path, "remove AniList token"
			}
			if err := os.Remove(blockedPath); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(blockedPath, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(blockedPath, "block-removal"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := store.Delete(); err == nil || !strings.Contains(err.Error(), wantError) {
				t.Fatalf("Delete() = %v, want %q error", err, wantError)
			}
			if blocked == "state" {
				if _, err := os.Stat(path); err != nil {
					t.Fatalf("token should survive failed state removal: %v", err)
				}
			} else if _, err := os.Stat(store.authorizationStatePath()); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("state should be gone despite failed token removal: %v", err)
			}
		})
	}
}

func TestStoreSaveReloadAndDelete(t *testing.T) {
	path := filepath.Join(t.TempDir(), "anime", "token")
	store := NewStore(path)

	token, err := store.Token()
	if err != nil || token != "" {
		t.Fatalf("Token() was not empty before login: %v", err)
	}
	if err := NewStore(path).CompleteAuthorization("tarragon-anime://auth#access_token=first&state=" + pendingState(t, store)); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("token permissions = %v", info.Mode().Perm())
	}
	if token, err = store.Token(); err != nil || token != "first" {
		t.Fatalf("Token() did not load first token: %v", err)
	}

	// A token replaced on disk must be picked up without a restart.
	if err := NewStore(path).CompleteAuthorization("tarragon-anime://auth#access_token=second&state=" + pendingState(t, store)); err != nil {
		t.Fatal(err)
	}
	if token, err = store.Token(); err != nil || token != "second" {
		t.Fatalf("Token() did not reload second token: %v", err)
	}

	if err := store.Delete(); err != nil {
		t.Fatal(err)
	}
	if token, err = store.Token(); err != nil || token != "" {
		t.Fatalf("Token() was not empty after delete: %v", err)
	}
	if err := store.Delete(); err != nil {
		t.Fatalf("Delete() on missing token = %v", err)
	}
}

func TestStoreRejectsWorldReadableToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStore(path).Token(); err == nil {
		t.Fatal("Token() accepted world-readable permissions")
	}
}
