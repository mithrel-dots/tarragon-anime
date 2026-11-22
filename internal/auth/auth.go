// Package auth implements AniList OAuth sign-in for the plugin.
//
// AniList only issues implicit-grant tokens to a registered redirect, so the
// plugin registers a custom URI scheme and receives the token in the URL
// fragment that the browser hands to the scheme handler.
package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// Scheme must match the redirect URI registered with AniList.
	Scheme      = "tarragon-anime"
	RedirectURI = Scheme + "://auth"

	// DefaultClientID is the public AniList application registered for this
	// plugin. Client secrets are never needed for the implicit grant.
	DefaultClientID = "49699"

	authorizeEndpoint = "https://anilist.co/api/v2/oauth/authorize"
	authorizationTTL  = 10 * time.Minute
)

// AuthorizationURL persists a one-time state value and builds the AniList
// implicit-grant sign-in URL. The callback may be handled by another process.
func (s *Store) AuthorizationURL(clientID string) (string, error) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return "", errors.New("no AniList client ID is configured")
	}
	state, err := randomState()
	if err != nil {
		return "", fmt.Errorf("generate OAuth state: %w", err)
	}
	if err := s.saveAuthorizationState(state, time.Now().Add(authorizationTTL)); err != nil {
		return "", err
	}
	// AniList takes the redirect from the application settings; sending
	// redirect_uri here is rejected with unsupported_grant_type.
	query := url.Values{
		"client_id":     {clientID},
		"response_type": {"token"},
		"state":         {state},
	}
	return authorizeEndpoint + "?" + query.Encode(), nil
}

// CompleteAuthorization validates a callback, consumes its pending state, and
// saves the token under the same lock used by logout.
func (s *Store) CompleteAuthorization(raw string) error {
	lock, err := s.lockAuthorizationState()
	if err != nil {
		return err
	}
	defer unlockAuthorizationState(lock)

	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return errors.New("invalid callback URI")
	}
	if parsed.Scheme != Scheme {
		return errors.New("unexpected callback scheme")
	}
	if parsed.Host != "auth" || parsed.Path != "" || parsed.User != nil {
		return errors.New("unexpected callback authority or path")
	}
	// Some URI handlers deliver the fragment as query parameters.
	query, err := url.ParseQuery(parsed.RawQuery)
	if err != nil {
		return errors.New("invalid callback query")
	}
	fragment, err := url.ParseQuery(parsed.Fragment)
	if err != nil {
		return errors.New("invalid callback fragment")
	}
	returnedState, err := callbackValue(query, fragment, "state")
	if err != nil {
		return err
	}
	if returnedState == "" {
		return errors.New("callback did not contain OAuth state")
	}
	if err := s.consumeAuthorizationState(returnedState); err != nil {
		return err
	}

	if message, err := callbackValue(query, fragment, "error"); err != nil {
		return err
	} else if message != "" {
		if _, err := callbackValue(query, fragment, "error_description"); err != nil {
			return err
		}
		return errors.New("AniList denied authorization")
	}
	token, err := callbackValue(query, fragment, "access_token")
	if err != nil {
		return err
	}
	if token == "" {
		return errors.New("callback did not contain an access token")
	}
	return s.saveToken(token)
}

// Store persists the access token with owner-only permissions and reloads it
// when the file changes, so signing in does not require a plugin restart.
type Store struct {
	path string

	mu      sync.Mutex
	token   string
	modTime time.Time
	size    int64
	loaded  bool
}

func NewStore(path string) *Store {
	return &Store{path: path}
}

func randomState() (string, error) {
	data := make([]byte, 32)
	if _, err := rand.Read(data); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(data), nil
}

func callbackValue(query, fragment url.Values, name string) (string, error) {
	queryValue, fragmentValue := query.Get(name), fragment.Get(name)
	if queryValue != "" && fragmentValue != "" && queryValue != fragmentValue {
		return "", fmt.Errorf("callback contained conflicting %s values", name)
	}
	if fragmentValue != "" {
		return fragmentValue, nil
	}
	return queryValue, nil
}

func (s *Store) authorizationStatePath() string {
	return s.path + ".oauth-state"
}

func (s *Store) saveAuthorizationState(state string, expires time.Time) error {
	path := s.authorizationStatePath()
	lock, err := s.lockAuthorizationState()
	if err != nil {
		return err
	}
	defer unlockAuthorizationState(lock)
	temporary, err := os.CreateTemp(filepath.Dir(path), ".oauth-state-*")
	if err != nil {
		return fmt.Errorf("create OAuth state temporary file: %w", err)
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("secure OAuth state file: %w", err)
	}
	if _, err := fmt.Fprintf(temporary, "%d\n%s\n", expires.Unix(), state); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("write OAuth state: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("close OAuth state file: %w", err)
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		return fmt.Errorf("store OAuth state: %w", err)
	}
	return nil
}

func (s *Store) consumeAuthorizationState(returnedState string) error {
	statePath := s.authorizationStatePath()
	info, err := os.Stat(statePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return errors.New("no pending AniList login was found")
		}
		return fmt.Errorf("stat OAuth state: %w", err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("OAuth state file %s must use permissions 0600", statePath)
	}
	data, err := os.ReadFile(statePath)
	if err != nil {
		return fmt.Errorf("read OAuth state: %w", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 || lines[1] == "" {
		return errors.New("pending OAuth state is invalid")
	}
	expires, err := strconv.ParseInt(lines[0], 10, 64)
	if err != nil {
		return errors.New("pending OAuth state is invalid")
	}
	if time.Now().Unix() > expires {
		_ = os.Remove(statePath)
		return errors.New("pending AniList login has expired")
	}
	if subtle.ConstantTimeCompare([]byte(returnedState), []byte(lines[1])) != 1 {
		return errors.New("callback OAuth state did not match the pending login")
	}
	if err := os.Remove(statePath); err != nil {
		return fmt.Errorf("consume OAuth state: %w", err)
	}
	return nil
}

func (s *Store) lockAuthorizationState() (*os.File, error) {
	path := s.authorizationStatePath() + ".lock"
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create OAuth state directory: %w", err)
	}
	lock, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open OAuth state lock: %w", err)
	}
	if err := lock.Chmod(0o600); err != nil {
		_ = lock.Close()
		return nil, fmt.Errorf("secure OAuth state lock: %w", err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		_ = lock.Close()
		return nil, fmt.Errorf("lock OAuth state: %w", err)
	}
	return lock, nil
}

func unlockAuthorizationState(lock *os.File) {
	_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	_ = lock.Close()
}

func (s *Store) Path() string {
	return s.path
}

// Token returns the stored token, or an empty string when signed out.
func (s *Store) Token() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	info, err := os.Stat(s.path)
	if errors.Is(err, os.ErrNotExist) {
		s.token, s.loaded = "", true
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("stat AniList token: %w", err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("AniList token file %s must use permissions 0600", s.path)
	}
	if s.loaded && info.ModTime().Equal(s.modTime) && info.Size() == s.size {
		return s.token, nil
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		return "", fmt.Errorf("read AniList token: %w", err)
	}
	s.token = strings.TrimSpace(string(data))
	s.modTime, s.size, s.loaded = info.ModTime(), info.Size(), true
	return s.token, nil
}

func (s *Store) saveToken(token string) error {
	token = strings.TrimSpace(token)
	if token == "" {
		return errors.New("refusing to store an empty AniList token")
	}
	temporary, err := os.CreateTemp(filepath.Dir(s.path), ".token-*")
	if err != nil {
		return fmt.Errorf("create token temporary file: %w", err)
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("secure token file: %w", err)
	}
	if _, err := temporary.WriteString(token + "\n"); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("write token: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("close token file: %w", err)
	}
	if err := os.Rename(temporaryPath, s.path); err != nil {
		return fmt.Errorf("store token: %w", err)
	}
	s.mu.Lock()
	s.loaded = false
	s.mu.Unlock()
	return nil
}

// Delete cancels pending authorization and removes the stored token.
func (s *Store) Delete() error {
	lock, err := s.lockAuthorizationState()
	if err != nil {
		return err
	}
	defer unlockAuthorizationState(lock)

	// Remove state first so an old callback cannot recreate a deleted token.
	if err := os.Remove(s.authorizationStatePath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove pending OAuth state: %w", err)
	}
	if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove AniList token: %w", err)
	}
	s.mu.Lock()
	s.token, s.loaded = "", false
	s.mu.Unlock()
	return nil
}
