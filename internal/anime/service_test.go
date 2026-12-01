package anime

import (
	"context"
	"errors"
	"strings"
	"testing"

	"tarragon-anime/internal/anilist"
	"tarragon-anime/internal/mpv"
	"tarragon-anime/internal/provider"
	"tarragon-anime/internal/provider/allanime"
	"tarragon-anime/internal/store"
)

type cachingAniList struct {
	getCalls int
	media    *anilist.Media
}

type invalidationCall struct {
	episode              provider.Episode
	translation, quality string
}

type invalidatingProvider struct {
	stackTestProvider
	invalidations []invalidationCall
}

func (p *invalidatingProvider) InvalidateStreams(episode provider.Episode, translation, quality string) {
	p.invalidations = append(p.invalidations, invalidationCall{episode, translation, quality})
}

func TestPlayInvalidatesResolvedProviderOnFailure(t *testing.T) {
	for _, reason := range []string{"play-error", "error", "eof", "stop", "quit"} {
		t.Run(reason, func(t *testing.T) {
			primary := &invalidatingProvider{stackTestProvider: stackTestProvider{name: "allanime", streamErr: errors.New("unavailable")}}
			fallback := &invalidatingProvider{stackTestProvider: stackTestProvider{name: "animepahe", streamURL: "https://video.test/expired"}}
			session := newFakeSession()
			player := &fakePlayer{session: session}
			if reason == "play-error" {
				player.err = errors.New("play failed")
			}
			config := DefaultConfig()
			config.Providers = []string{"allanime", "animepahe"}
			config.AutoNext = false
			config.Translation, config.PreferredQuality = "dub", "worst"
			service := NewServiceWithProviders(&cachingAniList{}, map[string]provider.Client{
				"allanime": primary, "animepahe": fallback,
			}, player, nil, nil, nil, config, nil)
			defer service.Close()
			err := service.Play(t.Context(), 154587, 1, "")
			if !errors.Is(err, player.err) {
				t.Fatalf("Play() error = %v, want %v", err, player.err)
			}
			if err == nil {
				session.events <- mpv.Event{Type: mpv.EventEndFile, EntryID: session.InitialEntryID(), Reason: reason}
				close(session.events)
				service.workers.Wait()
			}
			want := 0
			if reason == "play-error" || reason == "error" {
				want = 1
			}
			if len(primary.invalidations) != 0 || len(fallback.invalidations) != want {
				t.Fatalf("invalidations: primary=%v fallback=%v, want 0/%d", primary.invalidations, fallback.invalidations, want)
			}
			if want == 1 {
				expected := invalidationCall{provider.Episode{ShowID: "animepahe-show", Number: 1, Value: "animepahe-episode"}, "dub", "worst"}
				if fallback.invalidations[0] != expected {
					t.Fatalf("invalidation = %#v, want %#v", fallback.invalidations[0], expected)
				}
			}
			if player.plays != 1 || session.loadCount() != 0 {
				t.Fatalf("unexpected retry: plays=%d loads=%d", player.plays, session.loadCount())
			}
		})
	}
}

type offlineAniList struct{}

func (offlineAniList) Search(context.Context, string) ([]anilist.Media, error) {
	return nil, errors.New("AniList unavailable")
}

func (offlineAniList) Get(context.Context, int) (anilist.Media, error) {
	return anilist.Media{}, errors.New("AniList unavailable")
}

func (c *cachingAniList) Search(context.Context, string) ([]anilist.Media, error) {
	return []anilist.Media{{ID: 154587, IDMal: 52991, Title: "Frieren", English: "Frieren", Episodes: 28, AiredEpisodes: 28, CoverURL: "https://image.test/cover.jpg"}}, nil
}

func (c *cachingAniList) Get(context.Context, int) (anilist.Media, error) {
	c.getCalls++
	if c.media != nil {
		return *c.media, nil
	}
	return anilist.Media{ID: 154587, IDMal: 52991, Title: "Frieren", English: "Frieren", Episodes: 28, AiredEpisodes: 28, CoverURL: "https://image.test/cover.jpg"}, nil
}

type cachingProvider struct{}

func (cachingProvider) Match(_ context.Context, id int, _ []string, _ string) (allanime.Anime, error) {
	return allanime.Anime{ID: "show", Name: "Frieren", AniListID: id}, nil
}

func (cachingProvider) Episodes(context.Context, allanime.Anime, string) ([]allanime.Episode, error) {
	return []allanime.Episode{{ShowID: "show", Number: 1, Value: "1"}}, nil
}

func (cachingProvider) Streams(context.Context, allanime.Episode, string, string) ([]allanime.Stream, error) {
	return nil, nil
}

type unusedPlayer struct{}

func (unusedPlayer) Play(context.Context, mpv.Stream, string, float64) (mpv.SessionController, error) {
	return nil, nil
}

type fakePreviewCache struct{}

func (fakePreviewCache) Get(context.Context, int, string) (string, error) {
	return "/tmp/tarragon-anime-cover.jpg", nil
}

func TestEpisodesRefreshesMediaCachedBySearch(t *testing.T) {
	client := &cachingAniList{}
	service := NewService(client, cachingProvider{}, unusedPlayer{}, nil, nil, nil, DefaultConfig(), nil)
	if _, err := service.Search(t.Context(), "frieren"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Episodes(t.Context(), 154587); err != nil {
		t.Fatal(err)
	}
	if client.getCalls != 1 {
		t.Fatalf("AniList Get() calls = %d, want 1", client.getCalls)
	}
}

func TestEpisodesCachesAiredCountForOfflineListing(t *testing.T) {
	state := newMemoryState()
	if err := state.SaveMedia(t.Context(), store.MediaInfo{
		ID: 182205, Title: "Slime Season 4", PreviewPath: "/tmp/slime.jpg", Episodes: 24, AiredEpisodes: -1,
	}); err != nil {
		t.Fatal(err)
	}
	metadata := &cachingAniList{media: &anilist.Media{ID: 182205, Title: "Slime Season 4", Episodes: 24, AiredEpisodes: 23}}
	service := NewServiceWithProviders(metadata, nil, unusedPlayer{}, state, nil, nil, DefaultConfig(), nil)
	defer service.Close()
	if _, err := service.Episodes(t.Context(), 182205); err != nil {
		t.Fatal(err)
	}
	cached, found, err := state.CachedMedia(t.Context(), 182205)
	if err != nil || !found || cached.AiredEpisodes != 23 || cached.Episodes != 24 || cached.PreviewPath != "/tmp/slime.jpg" {
		t.Fatalf("cached metadata = %#v, %v, %v", cached, found, err)
	}
	offline := NewServiceWithProviders(offlineAniList{}, nil, unusedPlayer{}, state, nil, nil, DefaultConfig(), nil)
	defer offline.Close()
	episodes, err := offline.Episodes(t.Context(), 182205)
	if err != nil || len(episodes) != 23 {
		t.Fatalf("offline episodes = %d, %v; want 23", len(episodes), err)
	}
}

func TestEpisodesUnknownAiringCountDoesNotUsePlannedTotal(t *testing.T) {
	metadata := &cachingAniList{media: &anilist.Media{ID: 182205, Title: "Slime Season 4", Episodes: 24, AiredEpisodes: -1}}
	service := NewServiceWithProviders(metadata, nil, unusedPlayer{}, nil, nil, nil, DefaultConfig(), nil)
	defer service.Close()
	service.episodes[182205] = []Episode{{MediaID: 182205, Number: 1}}
	_, err := service.Episodes(t.Context(), 182205)
	if err == nil || !strings.Contains(err.Error(), "AniList has no aired episode count") {
		t.Fatalf("Episodes() error = %v", err)
	}
	if len(service.episodes[182205]) != 0 {
		t.Fatal("unknown metadata left stale episodes in the cache")
	}
}

func TestSearchUsesLocalPreviewPath(t *testing.T) {
	client := &cachingAniList{}
	service := NewService(client, cachingProvider{}, unusedPlayer{}, nil, fakePreviewCache{}, nil, DefaultConfig(), nil)
	results, err := service.Search(t.Context(), "frieren")
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].CoverURL != "/tmp/tarragon-anime-cover.jpg" {
		t.Fatalf("Search() = %#v", results)
	}
}

func TestOfflineAniListUsesCachedMedia(t *testing.T) {
	state := newMemoryState()
	if err := state.SaveMedia(t.Context(), store.MediaInfo{
		ID: 154587, Title: "Frieren", PreviewPath: "/tmp/frieren.jpg", Episodes: 28, AiredEpisodes: 28,
	}); err != nil {
		t.Fatal(err)
	}
	player := &fakePlayer{session: newFakeSession()}
	service := NewService(offlineAniList{}, &episodeValueProvider{}, player, state, nil, nil, DefaultConfig(), nil)
	defer service.Close()

	results, err := service.Search(t.Context(), "frieren")
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].ID != 154587 || results[0].Title != "Frieren" {
		t.Fatalf("cached Search() = %#v", results)
	}
	if _, err := service.Episodes(t.Context(), 154587); err != nil {
		t.Fatalf("cached Episodes() error = %v", err)
	}
	if err := service.ResumeMedia(t.Context(), 154587, ""); err != nil {
		t.Fatalf("cached ResumeMedia() error = %v", err)
	}
	if player.plays != 1 {
		t.Fatalf("cached ResumeMedia() plays = %d, want 1", player.plays)
	}
}

func TestResumeMediaRejectsUnlistedSavedEpisode(t *testing.T) {
	const mediaID, episode = 154587, 2
	for _, complete := range []bool{false, true} {
		name := "in progress"
		if complete {
			name = "completed"
		}
		t.Run(name, func(t *testing.T) {
			state := newMemoryState()
			if err := state.SaveProgress(t.Context(), store.Progress{
				MediaID: mediaID, Episode: episode, Position: 90, Complete: complete,
			}); err != nil {
				t.Fatal(err)
			}
			metadata := &cachingAniList{media: &anilist.Media{ID: mediaID, IDMal: 52991, Title: "Frieren", AiredEpisodes: 1}}
			player := &fakePlayer{session: newFakeSession()}
			service := NewService(metadata, &episodeValueProvider{}, player, state, nil, nil, DefaultConfig(), nil)
			t.Cleanup(service.Close)

			err := service.ResumeMedia(t.Context(), mediaID, "")
			if err == nil || !strings.Contains(err.Error(), "saved episode 2 is not listed") || player.plays != 0 {
				t.Fatalf("ResumeMedia() = %v; playback calls = %d", err, player.plays)
			}
		})
	}
}

type episodeValueProvider struct {
	value string
}

func (p *episodeValueProvider) Match(_ context.Context, id int, _ []string, _ string) (allanime.Anime, error) {
	return allanime.Anime{ID: "show", Name: "Frieren", AniListID: id}, nil
}

func (p *episodeValueProvider) Episodes(context.Context, allanime.Anime, string) ([]allanime.Episode, error) {
	return []allanime.Episode{{ShowID: "show", Number: 1, Value: "provider-episode-key"}}, nil
}

func (p *episodeValueProvider) Streams(_ context.Context, episode allanime.Episode, _, _ string) ([]allanime.Stream, error) {
	p.value = episode.Value
	return []allanime.Stream{{URL: "https://video.test/1.m3u8"}}, nil
}

func TestPlaybackPreservesProviderEpisodeValue(t *testing.T) {
	provider := &episodeValueProvider{}
	service := NewService(&cachingAniList{}, provider, &fakePlayer{session: newFakeSession()}, nil, nil, nil, DefaultConfig(), nil)
	defer service.Close()
	episodes, err := service.Episodes(t.Context(), 154587)
	if err != nil {
		t.Fatal(err)
	}
	if len(episodes) != 28 || episodes[0].Value != "" {
		t.Fatalf("Episodes() = %#v", episodes)
	}
	if err := service.PlayEpisode(t.Context(), episodes[0]); err != nil {
		t.Fatal(err)
	}
	if provider.value != "provider-episode-key" {
		t.Fatalf("provider stream episode value = %q", provider.value)
	}
}
