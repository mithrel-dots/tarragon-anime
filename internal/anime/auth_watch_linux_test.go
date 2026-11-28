package anime

import (
	"net/url"
	"path/filepath"
	"testing"

	"tarragon-anime/internal/auth"
)

type loginCapture struct{ consentURL string }

func (b *loginCapture) Open(url string) error {
	b.consentURL = url
	return nil
}

func TestWatchChangesAfterOAuthCallbackAndLogout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "not-yet-created", "token")
	browser := &loginCapture{}
	service := NewService(nil, nil, nil, nil, nil, nil, DefaultConfig(), nil).WithAuth(auth.NewStore(path), browser)
	defer service.Close()
	changes, stop := service.WatchChanges()
	defer stop()

	if err := service.StartLogin(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertNoChange(t, changes)
	consent, err := url.Parse(browser.consentURL)
	if err != nil {
		t.Fatal("invalid consent URL")
	}
	// A separate Store instance represents the OAuth URI handler.
	callback := auth.NewStore(path)
	if err := callback.CompleteAuthorization(auth.RedirectURI + "#access_token=example&state=invalid"); err == nil {
		t.Fatal("invalid callback was accepted")
	}
	assertNoChange(t, changes)
	state := url.QueryEscape(consent.Query().Get("state"))
	if err := callback.CompleteAuthorization(auth.RedirectURI + "#access_token=example&state=" + state); err != nil {
		t.Fatal(err)
	}
	awaitChange(t, changes)
	if !service.SignedIn() {
		t.Fatal("token was not visible after notification")
	}
	if err := service.Logout(t.Context()); err != nil {
		t.Fatal(err)
	}
	awaitChange(t, changes)
	if service.SignedIn() {
		t.Fatal("token was still visible after logout notification")
	}
	if err := service.Logout(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertNoChange(t, changes)
}
