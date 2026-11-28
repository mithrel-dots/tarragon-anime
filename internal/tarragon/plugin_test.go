package tarragon

import (
	"context"
	"io"
	"log"
	"strconv"
	"sync"
	"testing"

	"tarragon-anime/internal/anime"
)

type fakeAnimeService struct {
	played    anime.Episode
	numbered  anime.Episode
	resumed   int
	signedIn  bool
	loggedIn  bool
	loggedOut bool
	list      []anime.ListItem
	status    string
	opened    int
}

func (f *fakeAnimeService) SignedIn() bool { return f.signedIn }

func (f *fakeAnimeService) Account(context.Context) string {
	if f.signedIn {
		return "mithrel"
	}
	return ""
}

func (f *fakeAnimeService) StartLogin(context.Context) error {
	f.loggedIn = true
	return nil
}

func (f *fakeAnimeService) Logout(context.Context) error {
	f.loggedOut = true
	return nil
}

func (f *fakeAnimeService) ContinueWatching(context.Context, int) ([]anime.Resume, error) {
	return []anime.Resume{{
		MediaID: 154587, Title: "Frieren", Episode: 5, TotalEpisodes: 28, Continues: false,
	}}, nil
}

func (f *fakeAnimeService) ResumeMedia(_ context.Context, mediaID int) error {
	f.resumed = mediaID
	return nil
}

func (f *fakeAnimeService) List(context.Context, string) ([]anime.ListItem, error) {
	return f.list, nil
}

func (f *fakeAnimeService) SetListStatus(_ context.Context, _ int, status string) error {
	f.status = status
	return nil
}

func (f *fakeAnimeService) OpenMedia(_ context.Context, mediaID int) error {
	f.opened = mediaID
	return nil
}

func (f *fakeAnimeService) Search(context.Context, string) ([]anime.Media, error) {
	return []anime.Media{{ID: 154587, Title: "Frieren", Format: "TV", Episodes: 28}}, nil
}

func (f *fakeAnimeService) Episodes(context.Context, int) ([]anime.Episode, error) {
	return []anime.Episode{
		{MediaID: 154587, Number: 4, Title: "Frieren - Episode 4"},
		{MediaID: 154587, Number: 10, Title: "Frieren - Episode 10"},
	}, nil
}

func (f *fakeAnimeService) Play(_ context.Context, mediaID, number int) error {
	f.numbered = anime.Episode{MediaID: mediaID, Number: number}
	return nil
}

func (f *fakeAnimeService) PlayEpisode(_ context.Context, episode anime.Episode) error {
	f.played = episode
	return nil
}

func TestPluginOpensOrderedEpisodesAndRetainsParentSelection(t *testing.T) {
	service := &fakeAnimeService{}
	plugin := NewPlugin(service, "custom-plugin", log.New(io.Discard, "", 0))
	search := plugin.Request(t.Context(), "search-query", "frieren")
	if search.Ordered || len(search.Results) != 1 {
		t.Fatalf("search payload = %#v", search)
	}
	action := search.Results[0].Actions[1]
	if action.Name != "Episodes" || action.Type != "open" || action.Title != "Episodes" ||
		action.Destination == nil || *action.Destination != (Destination{Plugin: "custom-plugin", Text: "episodes 154587"}) {
		t.Fatalf("episodes action = %#v", action)
	}

	episodes := plugin.Request(t.Context(), "episodes-query", action.Destination.Text)
	if !episodes.Ordered || len(episodes.Results) != 2 || episodes.Results[0].ID != "episode:154587:4" ||
		episodes.Results[1].ID != "episode:154587:10" || episodes.Results[0].Actions[0].Name != "play" ||
		episodes.Results[0].Ref != nil {
		t.Fatalf("episode payload = %#v", episodes)
	}
	success, message := plugin.Select(t.Context(), Message{
		Type: "select", QueryID: "episodes-query", ResultID: "episode:154587:4", Action: "play", Plugin: "custom-plugin",
	})
	if !success || message != "Started playback" || service.played.Number != 4 {
		t.Fatalf("Select() = %v, %q, played %#v", success, message, service.played)
	}
	success, message = plugin.Select(t.Context(), Message{
		QueryID: "search-query", ResultID: "media:154587", Action: "resume",
	})
	if !success || service.resumed != 154587 {
		t.Fatalf("parent Select() = %v, %q, resumed %d", success, message, service.resumed)
	}
	if success, _ := plugin.Select(t.Context(), Message{
		QueryID: "episodes-query", ResultID: "media:154587", Action: "resume",
	}); success {
		t.Fatal("accepted a result from a different query")
	}
}

func TestPluginRejectsStaleSelection(t *testing.T) {
	plugin := NewPlugin(&fakeAnimeService{}, "custom-plugin", log.New(io.Discard, "", 0))
	success, _ := plugin.Select(t.Context(), Message{QueryID: "old", ResultID: "episode:1:1", Action: "play"})
	if success {
		t.Fatal("Select() accepted stale selection")
	}
}

func TestPluginPlaysNumberedRequestOnlyOnRegisteredSelection(t *testing.T) {
	service := &fakeAnimeService{}
	plugin := NewPlugin(service, "anime", log.New(io.Discard, "", 0))
	payload := plugin.Request(t.Context(), "current", "play 154587 4")
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	plugin.Request(cancelled, "cancelled", "play 154587 4")
	if payload.Ordered || len(payload.Results) != 1 || payload.Results[0].ID != "episode:154587:4" ||
		len(payload.Results[0].Actions) != 1 || payload.Results[0].Actions[0].Name != "play" {
		t.Fatalf("numbered suggestion = %#v", payload.Results)
	}
	for _, message := range []Message{
		{QueryID: "cancelled", ResultID: "episode:154587:4", Action: "play"},
		{QueryID: "current", ResultID: "episode:154587:5", Action: "play"},
		{QueryID: "current", ResultID: "episode:154587:4", Action: "resume"},
		{QueryID: "current", ResultID: "episode:154587:4", Action: "play", Plugin: "other"},
	} {
		if success, _ := plugin.Select(t.Context(), message); success {
			t.Errorf("accepted invalid selection: %+v", message)
		}
	}
	if service.numbered.Number != 0 || service.played.Number != 0 || service.resumed != 0 {
		t.Fatal("request or invalid selection triggered playback")
	}
	message := Message{QueryID: "current", ResultID: payload.Results[0].ID, Action: "play"}
	if success, text := plugin.Select(t.Context(), message); !success || text != "Started playback" {
		t.Fatalf("Select() = %t, %q", success, text)
	}
	if service.numbered.MediaID != 154587 || service.numbered.Number != 4 || service.played.Number != 0 {
		t.Fatalf("unexpected playback: numbered=%+v listed=%+v", service.numbered, service.played)
	}
	service.numbered = anime.Episode{}
	plugin.Request(t.Context(), "current", "play 154587 0")
	if success, _ := plugin.Select(t.Context(), message); success || service.numbered.Number != 0 {
		t.Fatal("invalid replacement left the old playback selection available")
	}
}

func TestPluginKeepsBoundedSelections(t *testing.T) {
	plugin := NewPlugin(&fakeAnimeService{}, "anime", log.New(io.Discard, "", 0))
	for i := 0; i <= maxSelectionQueries; i++ {
		plugin.Request(t.Context(), strconv.Itoa(i), "play 154587 4")
	}
	for queryID, want := range map[string]bool{"0": false, "1": true, strconv.Itoa(maxSelectionQueries): true} {
		if success, _ := plugin.Select(t.Context(), Message{QueryID: queryID, ResultID: "episode:154587:4", Action: "play"}); success != want {
			t.Errorf("query %s selection success = %v, want %v", queryID, success, want)
		}
	}
	plugin.Forget("1")
	if success, _ := plugin.Select(t.Context(), Message{QueryID: "1", ResultID: "episode:154587:4", Action: "play"}); success {
		t.Fatal("selected a forgotten query")
	}
}

type blockedSearchService struct {
	fakeAnimeService
	started chan struct{}
	release chan struct{}
}

func (s *blockedSearchService) Search(ctx context.Context, text string) ([]anime.Media, error) {
	close(s.started)
	<-s.release
	return s.fakeAnimeService.Search(ctx, text)
}

func TestPluginRetainsSelectionsUntilRefreshReplacesThem(t *testing.T) {
	for _, operation := range []string{"complete", "forget", "cancel", "supersede"} {
		t.Run(operation, func(t *testing.T) {
			service := &blockedSearchService{started: make(chan struct{}), release: make(chan struct{})}
			release := sync.OnceFunc(func() { close(service.release) })
			defer release()
			plugin := NewPlugin(service, "anime", log.New(io.Discard, "", 0))
			old := Message{QueryID: "query", ResultID: "episode:154587:4", Action: "play"}
			rebuild := Message{QueryID: "query", ResultID: "media:154587", Action: "resume"}
			replacement := Message{QueryID: "query", ResultID: "episode:154587:5", Action: "play"}
			assertSelectable := func(message Message, want bool) {
				t.Helper()
				if success, text := plugin.Select(t.Context(), message); success != want {
					t.Errorf("select %s = %t, %q, want success %t", message.ResultID, success, text, want)
				}
			}

			plugin.Request(t.Context(), "query", "play 154587 4")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan Payload, 1)
			go func() { done <- plugin.Request(ctx, "query", "frieren") }()
			receive(t, service.started)

			assertSelectable(old, true)
			assertSelectable(rebuild, false)
			switch operation {
			case "forget":
				plugin.Forget("query")
				assertSelectable(old, false)
			case "cancel":
				cancel()
			case "supersede":
				plugin.Request(t.Context(), "query", "play 154587 5")
			}
			release()
			receive(t, done)

			assertSelectable(old, operation == "cancel")
			assertSelectable(rebuild, operation == "complete")
			assertSelectable(replacement, operation == "supersede")
		})
	}
}

func TestPluginContinueWatchingIsDefaultForEmptyQuery(t *testing.T) {
	service := &fakeAnimeService{}
	plugin := NewPlugin(service, "anime", log.New(io.Discard, "", 0))
	payload := plugin.Request(t.Context(), "empty-query", "")
	if len(payload.Results) != 2 {
		t.Fatalf("results = %#v", payload.Results)
	}
	if signIn := payload.Results[1]; signIn.ID != "auth:login" || signIn.Actions[0].Name != "login" || signIn.Ref != nil {
		t.Fatalf("sign-in result = %#v", signIn)
	}
	result := payload.Results[0]
	if result.ID != "media:154587" || result.Description != "Next episode 5 of 28" {
		t.Fatalf("result = %#v", result)
	}
	if result.Actions[0].Name != "resume" || result.Actions[1].Type != "open" {
		t.Fatalf("actions = %#v", result.Actions)
	}
	requireAniListRef(t, result)
	success, message := plugin.Select(t.Context(), Message{
		QueryID: "empty-query", ResultID: "media:154587", Action: "resume", Plugin: "anime",
	})
	if !success || message != "Resumed playback" || service.resumed != 154587 {
		t.Fatalf("Select() = %v, %q, resumed %d", success, message, service.resumed)
	}
}

func TestPluginSearchExposesResumeAction(t *testing.T) {
	service := &fakeAnimeService{}
	plugin := NewPlugin(service, "anime", log.New(io.Discard, "", 0))
	payload := plugin.Request(t.Context(), "search-query", "frieren")
	requireAniListRef(t, payload.Results[0])
	if payload.Results[0].Actions[0].Name != "resume" {
		t.Fatalf("actions = %#v", payload.Results[0].Actions)
	}
	if payload.Results[0].Actions[len(payload.Results[0].Actions)-1].Name != "open" {
		t.Fatalf("actions = %#v", payload.Results[0].Actions)
	}
	success, _ := plugin.Select(t.Context(), Message{
		QueryID: "search-query", ResultID: "media:154587", Action: "resume", Plugin: "anime",
	})
	if !success || service.resumed != 154587 {
		t.Fatalf("Select() = %v, resumed %d", success, service.resumed)
	}
}

func TestPluginAuthenticatedMediaActions(t *testing.T) {
	service := &fakeAnimeService{signedIn: true}
	plugin := NewPlugin(service, "anime", log.New(io.Discard, "", 0))
	payload := plugin.Request(t.Context(), "search-query", "frieren")
	if len(payload.Results[0].Actions) != 6 {
		t.Fatalf("actions = %#v", payload.Results[0].Actions)
	}
	for index, action := range []string{"watching", "planning", "completed"} {
		resultAction := payload.Results[0].Actions[index+2]
		if resultAction.Name != action || resultAction.Type != "keep_open" {
			t.Fatalf("action = %#v, want %s keep_open", resultAction, action)
		}
	}
	for _, action := range []string{"watching", "planning", "completed", "open"} {
		success, _ := plugin.Select(t.Context(), Message{
			QueryID: "search-query", ResultID: "media:154587", Action: action, Plugin: "anime",
		})
		if !success {
			t.Fatalf("%s action failed", action)
		}
	}
	if service.status != "COMPLETED" || service.opened != 154587 {
		t.Fatalf("status=%q opened=%d", service.status, service.opened)
	}
}

func TestPluginListQuery(t *testing.T) {
	service := &fakeAnimeService{
		signedIn: true,
		list: []anime.ListItem{{
			Media:  anime.Media{ID: 154587, Title: "Frieren", Episodes: 28},
			Status: "CURRENT", Progress: 4,
		}},
	}
	plugin := NewPlugin(service, "anime", log.New(io.Discard, "", 0))
	payload := plugin.Request(t.Context(), "list-query", "list watching")
	if len(payload.Results) != 1 || payload.Results[0].Description != "watching | episode 4 of 28" {
		t.Fatalf("list payload = %#v", payload.Results)
	}
	requireAniListRef(t, payload.Results[0])
}

func requireAniListRef(t *testing.T, result Result) {
	t.Helper()
	if result.Ref == nil || *result.Ref != (ResultRef{Type: "url", Value: "https://anilist.co/anime/154587"}) {
		t.Fatalf("AniList URL ref = %+v", result.Ref)
	}
}

func TestPluginLoginAndLogoutActions(t *testing.T) {
	service := &fakeAnimeService{}
	plugin := NewPlugin(service, "anime", log.New(io.Discard, "", 0))

	login := plugin.Request(t.Context(), "login-query", "login")
	if login.Results[0].ID != "auth:login" || login.Results[0].Actions[0].Name != "login" {
		t.Fatalf("login payload = %#v", login.Results)
	}
	success, message := plugin.Select(t.Context(), Message{
		QueryID: "login-query", ResultID: "auth:login", Action: "login", Plugin: "anime",
	})
	if !success || message != "Opened AniList sign-in" || !service.loggedIn {
		t.Fatalf("login select = %v, %q, started %v", success, message, service.loggedIn)
	}

	if payload := plugin.Request(t.Context(), "logout-query", "logout"); len(payload.Results[0].Actions) != 0 {
		t.Fatalf("signed-out logout payload = %#v", payload.Results)
	}
	service.signedIn = true
	logout := plugin.Request(t.Context(), "logout-query", "logout")
	if logout.Results[0].Actions[0].Name != "logout" {
		t.Fatalf("logout payload = %#v", logout.Results)
	}
	success, _ = plugin.Select(t.Context(), Message{
		QueryID: "logout-query", ResultID: "auth:logout", Action: "logout", Plugin: "anime",
	})
	if !success || !service.loggedOut {
		t.Fatalf("logout select = %v, signed out %v", success, service.loggedOut)
	}
}

func TestPluginHidesSignInWhenAuthenticated(t *testing.T) {
	service := &fakeAnimeService{signedIn: true}
	plugin := NewPlugin(service, "anime", log.New(io.Discard, "", 0))
	payload := plugin.Request(t.Context(), "empty-query", "")
	if len(payload.Results) != 2 || payload.Results[0].ID != "media:154587" {
		t.Fatalf("results = %#v", payload.Results)
	}
	status := payload.Results[1]
	if status.ID != "auth:status" || len(status.Actions) != 0 || status.Description != "Signed in as mithrel" {
		t.Fatalf("status result = %#v", status)
	}
	success, message := plugin.Select(t.Context(), Message{
		QueryID: "empty-query", ResultID: "auth:status", Action: "", Plugin: "anime",
	})
	if !success || message != "Already signed in to AniList" {
		t.Fatalf("Select() = %v, %q", success, message)
	}
	if service.loggedIn || service.loggedOut {
		t.Fatal("status selection changed authentication state")
	}
}

func TestPluginSignInFromEmptyQueryStartsLogin(t *testing.T) {
	service := &fakeAnimeService{}
	plugin := NewPlugin(service, "anime", log.New(io.Discard, "", 0))
	plugin.Request(t.Context(), "empty-query", "")
	success, message := plugin.Select(t.Context(), Message{
		QueryID: "empty-query", ResultID: "auth:login", Action: "login", Plugin: "anime",
	})
	if !success || message != "Opened AniList sign-in" || !service.loggedIn {
		t.Fatalf("Select() = %v, %q, started %v", success, message, service.loggedIn)
	}
}
