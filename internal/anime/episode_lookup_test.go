package anime

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"sync/atomic"
	"testing"

	"tarragon-anime/internal/anilist"
	"tarragon-anime/internal/mpv"
	"tarragon-anime/internal/provider"
)

type lookupTestProvider struct {
	raceTestProvider
	lookup func(context.Context, provider.Anime, int, string) (provider.Episode, error)
}

func (p lookupTestProvider) LookupEpisode(ctx context.Context, anime provider.Anime, number int, translation string) (provider.Episode, error) {
	return p.lookup(ctx, anime, number, translation)
}

func TestProviderRaceLooksUpOnlyMissingEpisodes(t *testing.T) {
	for _, test := range []struct {
		name, reason string
		listed       bool
		episode      provider.Episode
		lookupErr    error
		streamErr    error
	}{
		{name: "stale catalogue", episode: provider.Episode{ShowID: "61316", Number: 19, Value: "19"}},
		{name: "already listed", listed: true},
		{name: "lookup unavailable", reason: "episode_unavailable", lookupErr: errors.New("secret upstream error")},
		{name: "wrong episode", reason: "episodes_failed", episode: provider.Episode{ShowID: "61316", Number: 9, Value: "9"}},
		{name: "missing show", reason: "episodes_failed", episode: provider.Episode{Number: 19, Value: "19"}},
		{name: "missing value", reason: "episodes_failed", episode: provider.Episode{ShowID: "61316", Number: 19}},
		{name: "unplayable route", reason: "streams_failed", episode: provider.Episode{ShowID: "61316", Number: 19, Value: "19"}, streamErr: errors.New("secret missing media")},
	} {
		t.Run(test.name, func(t *testing.T) {
			var matches, lookups, streams atomic.Int32
			client := lookupTestProvider{raceTestProvider: raceTestProvider{
				match: func(_ context.Context, id int, _ []string, translation string) (provider.Anime, error) {
					matches.Add(1)
					if id != 189046 || translation != "dub" {
						t.Errorf("match arguments: %d/%s", id, translation)
					}
					return provider.Anime{ID: "8327", AniListID: id}, nil
				},
				episodes: func(context.Context, provider.Anime, string) ([]provider.Episode, error) {
					if test.listed {
						return []provider.Episode{{ShowID: "61316", Number: 19, Value: "19"}}, nil
					}
					return []provider.Episode{{ShowID: "61316", Number: 1, Value: "1"}}, nil
				},
				streams: func(_ context.Context, episode provider.Episode, translation, quality string) ([]provider.Stream, error) {
					streams.Add(1)
					if episode != (provider.Episode{ShowID: "61316", Number: 19, Value: "19"}) || translation != "dub" || quality != "720p" {
						t.Errorf("stream arguments: %+v/%s/%s", episode, translation, quality)
					}
					return []provider.Stream{{URL: "https://video.test/19.m3u8"}}, test.streamErr
				},
			}, lookup: func(_ context.Context, anime provider.Anime, number int, translation string) (provider.Episode, error) {
				lookups.Add(1)
				if anime.ID != "8327" || anime.AniListID != 189046 || number != 19 || translation != "dub" {
					t.Errorf("lookup arguments: %+v/%d/%s", anime, number, translation)
				}
				return test.episode, test.lookupErr
			}}
			config := DefaultConfig()
			config.Providers, config.Translation, config.PreferredQuality = []string{"anipub"}, "dub", "720p"
			metadata := &cachingAniList{media: &anilist.Media{ID: 189046, Title: "Re:ZERO Season 4"}}
			var logs bytes.Buffer
			service := NewServiceWithProviders(metadata, map[string]provider.Client{"anipub": client}, nil, nil, nil, nil, config, log.New(&logs, "", 0))
			t.Cleanup(service.Close)
			stream, episode, err := service.resolveStream(t.Context(), Episode{MediaID: 189046, Number: 19})
			service.Close()
			if test.reason != "" {
				if err == nil || err.Error() != "resolve episode 19 stream: anipub: "+test.reason || stream.URL != "" {
					t.Fatalf("failure = %+v, %v", stream, err)
				}
			} else if err != nil || stream.URL != "https://video.test/19.m3u8" || episode != (Episode{
				MediaID: 189046, Number: 19, Title: "Re:ZERO Season 4 - Episode 19", Provider: "anipub", ProviderID: "61316", Value: "19",
			}) {
				t.Fatalf("resolution = %+v, %+v, %v", stream, episode, err)
			}
			wantLookups, wantStreams := int32(1), int32(1)
			if test.listed {
				wantLookups = 0
			}
			if test.reason != "" && test.reason != "streams_failed" {
				wantStreams = 0
			}
			if matches.Load() != 1 || lookups.Load() != wantLookups || streams.Load() != wantStreams {
				t.Fatalf("calls: matches=%d lookups=%d streams=%d", matches.Load(), lookups.Load(), streams.Load())
			}
			if strings.Contains(logs.String(), "secret") {
				t.Fatalf("unsafe lookup logs: %s", logs.String())
			}
		})
	}
}

func TestProviderRaceCancelsMissingEpisodeLookup(t *testing.T) {
	started := make(chan struct{})
	var streams atomic.Int32
	missing := lookupTestProvider{raceTestProvider: raceTestProvider{
		stackTestProvider: stackTestProvider{numbers: []int{1}},
		streams: func(context.Context, provider.Episode, string, string) ([]provider.Stream, error) {
			streams.Add(1)
			return []provider.Stream{{URL: "https://video.test/late"}}, nil
		},
	}, lookup: func(ctx context.Context, _ provider.Anime, number int, _ string) (provider.Episode, error) {
		close(started)
		<-ctx.Done()
		// A late result from an adapter that ignores cancellation must not play.
		return provider.Episode{ShowID: "61316", Number: number, Value: "19"}, nil
	}}
	quick := raceTestProvider{
		stackTestProvider: stackTestProvider{numbers: []int{19}},
		streams: func(ctx context.Context, _ provider.Episode, _, _ string) ([]provider.Stream, error) {
			select {
			case <-started:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return []provider.Stream{{URL: "https://video.test/quick"}}, nil
		},
	}
	config := DefaultConfig()
	config.Providers = []string{"missing", "quick"}
	service := NewServiceWithProviders(&cachingAniList{}, map[string]provider.Client{"missing": missing, "quick": quick}, nil, nil, nil, nil, config, nil)
	t.Cleanup(service.Close)
	result := awaitRace(t, resolveRaceAsync(service, t.Context(), Episode{MediaID: 189046, Number: 19}))
	service.Close()
	if result.err != nil || result.episode.Provider != "quick" || streams.Load() != 0 {
		t.Fatalf("cancelled lookup was used: %+v, streams=%d", result, streams.Load())
	}
}

type malLookupTestProvider struct {
	raceTestProvider
	lookup func(context.Context, int, int, string) (provider.Episode, error)
}

func (p malLookupTestProvider) LookupMALEpisode(ctx context.Context, malID, number int, translation string) (provider.Episode, error) {
	return p.lookup(ctx, malID, number, translation)
}

func (p malLookupTestProvider) LookupEpisode(context.Context, provider.Anime, int, string) (provider.Episode, error) {
	return provider.Episode{}, errors.New("no explicit episode route")
}

func TestPlayOutOfListRequiresExactMALAndPlayableMedia(t *testing.T) {
	const mediaID, malID, number = 195604, 61967, 2
	for _, tc := range []struct {
		name               string
		aired, mal         int
		noLookup, noMedia  bool
		lookupErr          error
		wrongShow, wrongEp bool
		wantPlay           bool
	}{
		{name: "zero count", aired: 0, mal: malID, wantPlay: true},
		{name: "unknown count", aired: -1, mal: malID, wantPlay: true},
		{name: "stale count", aired: 1, mal: malID, wantPlay: true},
		{name: "missing MAL ID", aired: 1},
		{name: "no exact capability", aired: 1, mal: malID, noLookup: true},
		{name: "exact route rejected", aired: 1, mal: malID, lookupErr: errors.New("wrong translation")},
		{name: "wrong show", aired: 1, mal: malID, wrongShow: true},
		{name: "wrong episode", aired: 1, mal: malID, wrongEp: true},
		{name: "no playable media", aired: 1, mal: malID, noMedia: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exact := provider.Episode{ShowID: "61967", Number: number, Value: "2"}
			var lookups, streams atomic.Int32
			catalogue := raceTestProvider{
				match: func(context.Context, int, []string, string) (provider.Anime, error) {
					t.Error("out-of-list playback tried a title match")
					return provider.Anime{ID: "similar-show"}, nil
				},
				episodes: func(context.Context, provider.Anime, string) ([]provider.Episode, error) {
					return []provider.Episode{{ShowID: "similar-show", Number: number, Value: "2"}}, nil
				},
				streams: func(_ context.Context, episode provider.Episode, translation, _ string) ([]provider.Stream, error) {
					streams.Add(1)
					if episode != exact || translation != "dub" {
						t.Errorf("Streams(%+v, %q) did not retain the exact request", episode, translation)
					}
					if tc.noMedia {
						return []provider.Stream{{URL: "not playable"}}, nil
					}
					return []provider.Stream{{URL: "https://video.test/2.m3u8"}}, nil
				},
			}
			var client provider.Client = catalogue
			if !tc.noLookup {
				client = malLookupTestProvider{raceTestProvider: catalogue, lookup: func(_ context.Context, id, episode int, translation string) (provider.Episode, error) {
					lookups.Add(1)
					if id != malID || episode != number || translation != "dub" {
						t.Errorf("LookupMALEpisode(%d, %d, %q)", id, episode, translation)
					}
					selected := exact
					if tc.wrongShow {
						selected.ShowID = "123"
					}
					if tc.wrongEp {
						selected.Number++
					}
					return selected, tc.lookupErr
				}}
			}
			config := DefaultConfig()
			config.Providers, config.Translation = []string{"player"}, "dub"
			metadata := &cachingAniList{media: &anilist.Media{ID: mediaID, IDMal: tc.mal, Title: "Season 2", AiredEpisodes: tc.aired}}
			player := &fakePlayer{session: newFakeSession()}
			service := NewServiceWithProviders(metadata, map[string]provider.Client{"player": client}, player, nil, nil, nil, config, nil)
			t.Cleanup(service.Close)

			if err := service.PlayEpisode(t.Context(), Episode{MediaID: mediaID, Number: number}); err == nil || lookups.Load() != 0 || streams.Load() != 0 {
				t.Fatalf("unlisted PlayEpisode resolved playback: %v", err)
			}
			err := service.Play(t.Context(), mediaID, number, "")
			if tc.wantPlay {
				if err != nil || player.plays != 1 {
					t.Fatalf("Play() = %v, launches = %d", err, player.plays)
				}
				player.session.events <- mpv.Event{Type: mpv.EventPrevious}
				player.session.events <- mpv.Event{Type: mpv.EventNext}
				waitFor(t, func() bool { return len(player.session.messagesCopy()) == 2 })
				if player.session.loadCount() != 0 {
					t.Fatal("one-off playback had adjacent episodes")
				}
			} else if err == nil || player.plays != 0 {
				t.Fatalf("Play() = %v, launches = %d", err, player.plays)
			}
			wantLookups, wantStreams := int32(0), int32(0)
			if tc.mal > 0 && !tc.noLookup {
				wantLookups = 1
			}
			if tc.wantPlay || tc.noMedia {
				wantStreams = 1
			}
			episodes, err := service.Episodes(t.Context(), mediaID)
			if len(episodes) != max(0, tc.aired) || (err != nil) != (tc.aired < 0) || episodeIndex(episodes, number) >= 0 {
				t.Fatalf("listing changed: %v, %v", episodes, err)
			}
			if lookups.Load() != wantLookups || streams.Load() != wantStreams {
				t.Fatalf("lookups and streams = %d/%d, want %d/%d", lookups.Load(), streams.Load(), wantLookups, wantStreams)
			}
		})
	}
}

func TestProviderRaceUsesMALForCatalogueMisses(t *testing.T) {
	for _, test := range []struct {
		name, reason      string
		mal, aired        int
		matched, playable bool
		lookupEpisode     provider.Episode
		lookupErr         error
	}{
		{name: "new season missing from catalogue", mal: 61967, aired: 1, playable: true},
		{name: "existing catalogue match", mal: 61967, aired: 1, matched: true, playable: true},
		{name: "missing MAL ID", aired: 1, reason: "match_failed"},
		{name: "stale unaired count", mal: 61967, aired: 0, playable: true},
		{name: "unknown airing count", mal: 61967, aired: -1, playable: true},
		{name: "unavailable player", mal: 61967, aired: 1, lookupErr: errors.New("not available"), reason: "episode_unavailable"},
		{name: "wrong episode", mal: 61967, aired: 1, lookupEpisode: provider.Episode{ShowID: "61967", Number: 2, Value: "2"}, reason: "episode_unavailable"},
		{name: "missing show", mal: 61967, aired: 1, lookupEpisode: provider.Episode{Number: 1, Value: "1"}, reason: "episode_unavailable"},
		{name: "missing value", mal: 61967, aired: 1, lookupEpisode: provider.Episode{ShowID: "61967", Number: 1}, reason: "episode_unavailable"},
		{name: "unplayable stream", mal: 61967, aired: 1, reason: "streams_failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var lookups, streams atomic.Int32
			selected := provider.Episode{ShowID: "61967", Number: 1, Value: "1"}
			client := malLookupTestProvider{raceTestProvider: raceTestProvider{
				match: func(context.Context, int, []string, string) (provider.Anime, error) {
					if test.matched {
						return provider.Anime{ID: "catalogue-id"}, nil
					}
					return provider.Anime{}, errors.New("no title match")
				},
				episodes: func(context.Context, provider.Anime, string) ([]provider.Episode, error) {
					if !test.matched {
						t.Error("MAL route was used as a catalogue ID")
					}
					return []provider.Episode{selected}, nil
				},
				streams: func(_ context.Context, episode provider.Episode, translation, quality string) ([]provider.Stream, error) {
					streams.Add(1)
					if episode != selected || translation != "sub" || quality != "best" {
						t.Errorf("stream arguments: %+v/%s/%s", episode, translation, quality)
					}
					if !test.playable {
						return nil, errors.New("no playable media")
					}
					return []provider.Stream{{URL: "https://video.test/premiere.m3u8"}}, nil
				},
			}, lookup: func(_ context.Context, malID, number int, translation string) (provider.Episode, error) {
				lookups.Add(1)
				if malID != 61967 || number != 1 || translation != "sub" {
					t.Errorf("MAL lookup arguments: %d/%d/%s", malID, number, translation)
				}
				if test.lookupEpisode != (provider.Episode{}) {
					return test.lookupEpisode, test.lookupErr
				}
				return selected, test.lookupErr
			}}
			config := DefaultConfig()
			config.Providers = []string{"anipub"}
			metadata := &cachingAniList{media: &anilist.Media{ID: 195604, IDMal: test.mal, Title: "Black Clover Season 2", AiredEpisodes: test.aired}}
			state := newMemoryState()
			service := NewServiceWithProviders(metadata, map[string]provider.Client{"anipub": client}, nil, state, nil, nil, config, nil)
			t.Cleanup(service.Close)
			stream, episode, err := service.resolveStream(t.Context(), Episode{MediaID: 195604, Number: 1})
			service.Close()
			if test.reason != "" {
				if err == nil || !strings.Contains(err.Error(), "anipub: "+test.reason) || stream.URL != "" {
					t.Fatalf("failure = %+v, %v", stream, err)
				}
			} else if err != nil || stream.URL == "" || episode.MediaID != 195604 || episode.Number != 1 || episode.ProviderID != "61967" {
				t.Fatalf("resolution = %+v, %+v, %v", stream, episode, err)
			}
			wantLookups := int32(1)
			if test.matched || test.mal <= 0 {
				wantLookups = 0
			}
			wantStreams := int32(0)
			if test.playable || test.reason == "streams_failed" {
				wantStreams = 1
			}
			if lookups.Load() != wantLookups || streams.Load() != wantStreams {
				t.Fatalf("calls: lookups=%d streams=%d", lookups.Load(), streams.Load())
			}
			mapping, found, err := state.ProviderMapping(t.Context(), 195604, "anipub")
			if err != nil || found != test.matched || (found && mapping != "catalogue-id") {
				t.Fatalf("MAL fallback corrupted title mapping: %q, %t, %v", mapping, found, err)
			}
		})
	}
}

func TestProviderRaceUsesMALForUnusableCatalogues(t *testing.T) {
	for _, test := range []struct {
		name, reason string
		episodes     []provider.Episode
		episodesErr  error
		lookupErr    error
	}{
		{name: "empty catalogue", episodesErr: errors.New("no episodes")},
		{name: "no listed episodes"},
		{name: "catalogue lacks requested route", episodes: []provider.Episode{{ShowID: "54492", Number: 1, Value: "1"}}},
		{name: "unavailable player", episodesErr: errors.New("no episodes"), lookupErr: errors.New("not available"), reason: "episodes_failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var lookups atomic.Int32
			selected := provider.Episode{ShowID: "54492", Number: 24, Value: "24"}
			client := malLookupTestProvider{raceTestProvider: raceTestProvider{
				match: func(context.Context, int, []string, string) (provider.Anime, error) {
					return provider.Anime{ID: "19"}, nil
				},
				episodes: func(context.Context, provider.Anime, string) ([]provider.Episode, error) {
					return test.episodes, test.episodesErr
				},
				streams: func(_ context.Context, episode provider.Episode, _, _ string) ([]provider.Stream, error) {
					if episode != selected {
						t.Errorf("stream episode: %+v", episode)
					}
					return []provider.Stream{{URL: "https://video.test/24.m3u8"}}, nil
				},
			}, lookup: func(_ context.Context, malID, number int, _ string) (provider.Episode, error) {
				lookups.Add(1)
				if malID != 54492 || number != 24 {
					t.Errorf("MAL lookup arguments: %d/%d", malID, number)
				}
				return selected, test.lookupErr
			}}
			config := DefaultConfig()
			config.Providers = []string{"anipub"}
			metadata := &cachingAniList{media: &anilist.Media{ID: 161645, IDMal: 54492, Title: "The Apothecary Diaries", AiredEpisodes: 24}}
			service := NewServiceWithProviders(metadata, map[string]provider.Client{"anipub": client}, nil, nil, nil, nil, config, nil)
			t.Cleanup(service.Close)
			stream, episode, err := service.resolveStream(t.Context(), Episode{MediaID: 161645, Number: 24})
			service.Close()
			if test.reason != "" {
				if err == nil || !strings.Contains(err.Error(), "anipub: "+test.reason) {
					t.Fatalf("failure = %+v, %v", stream, err)
				}
			} else if err != nil || stream.URL == "" || episode.ProviderID != "54492" || episode.Value != "24" {
				t.Fatalf("resolution = %+v, %+v, %v", stream, episode, err)
			}
			if lookups.Load() != 1 {
				t.Fatalf("lookups = %d", lookups.Load())
			}
		})
	}
}
