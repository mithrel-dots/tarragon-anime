package anime

import (
	"context"
	"path/filepath"
	"testing"

	"tarragon-anime/internal/anilist"
	"tarragon-anime/internal/store"
)

type summaryAniList struct {
	*cachingAniList
	items []anilist.Media
}

func (c summaryAniList) Search(context.Context, string) ([]anilist.Media, error) {
	return c.items, nil
}

type previewFunc func(context.Context, int, string) (string, error)

func (f previewFunc) Get(ctx context.Context, id int, url string) (string, error) {
	return f(ctx, id, url)
}

func TestMediaSummariesPreserveAiredCount(t *testing.T) {
	const id = 182205
	path := filepath.Join(t.TempDir(), "anime.db")
	state, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	detail := anilist.Media{ID: id, Title: "Slime Season 4", Episodes: 24, AiredEpisodes: 23}
	summary := detail
	summary.AiredEpisodes = -1
	client := summaryAniList{&cachingAniList{media: &detail}, []anilist.Media{summary}}
	syncer := &fakeSync{listItems: []anilist.ListItem{{Media: summary, Progress: 4}}}
	newService := func() *Service {
		service := NewService(client, nil, nil, state, nil, syncer, DefaultConfig(), nil)
		t.Cleanup(service.Close)
		return service
	}
	assertCount := func(service *Service, want int) {
		t.Helper()
		cached, found, err := state.CachedMedia(t.Context(), id)
		if err != nil || !found || cached.AiredEpisodes != want {
			t.Fatalf("SQLite media = %+v, found=%v, err=%v; want aired count %d", cached, found, err, want)
		}
		service.anilist = offlineAniList{}
		episodes, err := service.Episodes(t.Context(), id)
		service.anilist = client
		if want >= 0 && (err != nil || len(episodes) != want) || want < 0 && err == nil {
			t.Fatalf("offline Episodes() = %d, %v; want aired count %d", len(episodes), err, want)
		}
	}

	service := newService()
	if _, err := service.Episodes(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Search(t.Context(), "slime"); err != nil {
		t.Fatal(err)
	}
	assertCount(service, 23)

	service.Close()
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}
	state, err = store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	service = newService()
	if _, err := service.List(t.Context(), "CURRENT"); err != nil {
		t.Fatal(err)
	}
	assertCount(service, 23)

	detail.AiredEpisodes = 0
	if _, err := service.Episodes(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	service.PullSync(t.Context())
	assertCount(service, 0)

	detail.AiredEpisodes = -1
	if _, err := service.Episodes(t.Context(), id); err == nil {
		t.Fatal("detail with unknown aired count should invalidate the old count")
	}
	assertCount(service, -1)
}

func TestSlowSummaryPreservesOverlappingDetailSave(t *testing.T) {
	state, err := store.Open(filepath.Join(t.TempDir(), "anime.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()

	detail := anilist.Media{ID: 182205, Title: "Slime Season 4", Episodes: 24, AiredEpisodes: 23}
	summary := detail
	summary.AiredEpisodes, summary.CoverURL = -1, "https://image.test/cover.jpg"
	coversStarted, coversReady := make(chan struct{}), make(chan struct{})
	service := NewService(summaryAniList{&cachingAniList{media: &detail}, []anilist.Media{summary}},
		nil, nil, state, previewFunc(func(ctx context.Context, _ int, _ string) (string, error) {
			close(coversStarted)
			select {
			case <-coversReady:
				return "/tmp/slime.jpg", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}), nil, DefaultConfig(), nil)
	defer service.Close()
	if _, err := service.Episodes(t.Context(), detail.ID); err != nil {
		t.Fatal(err)
	}
	searchDone := make(chan error, 1)
	go func() {
		_, err := service.Search(t.Context(), "slime")
		searchDone <- err
	}()
	select {
	case <-coversStarted:
	case err := <-searchDone:
		t.Fatalf("search finished before fetching the cover: %v", err)
	}
	updated := detail
	updated.AiredEpisodes = 9
	other := NewService(&cachingAniList{media: &updated}, nil, nil, state, nil, nil, DefaultConfig(), nil)
	defer other.Close()
	_, detailErr := other.Episodes(t.Context(), detail.ID)
	close(coversReady)
	if err := <-searchDone; err != nil || detailErr != nil {
		t.Fatalf("search = %v, detail = %v", err, detailErr)
	}

	cached, found, err := state.CachedMedia(t.Context(), detail.ID)
	if err != nil || !found || cached.AiredEpisodes != 9 {
		t.Fatalf("SQLite media = %+v, found=%v, err=%v; want 9 aired episodes", cached, found, err)
	}
	service.anilist = offlineAniList{}
	episodes, err := service.Episodes(t.Context(), detail.ID)
	if err != nil || len(episodes) != 9 {
		t.Fatalf("offline Episodes() = %d, %v; want 9", len(episodes), err)
	}
}
