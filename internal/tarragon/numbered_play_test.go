package tarragon

import (
	"context"
	"errors"
	"io"
	"log"
	"testing"

	"tarragon-anime/internal/anilist"
	"tarragon-anime/internal/anime"
	"tarragon-anime/internal/mpv"
	"tarragon-anime/internal/provider"
)

type numberedMetadata struct {
	aired int
}

func (m numberedMetadata) Search(context.Context, string) ([]anilist.Media, error) {
	return nil, nil
}

func (m numberedMetadata) Get(_ context.Context, id int) (anilist.Media, error) {
	return anilist.Media{ID: id, IDMal: 61967, Title: "New Season", AiredEpisodes: m.aired}, nil
}

type numberedProvider struct {
	provider.Client
	routeErr error
	noMedia  bool
}

func (p numberedProvider) LookupMALEpisode(_ context.Context, malID, episode int, translation string) (provider.Episode, error) {
	if malID != 61967 || episode != 2 || translation != "dub" {
		return provider.Episode{}, errors.New("wrong MAL lookup")
	}
	return provider.Episode{ShowID: "61967", Number: 2, Value: "2"}, p.routeErr
}

func (p numberedProvider) Streams(_ context.Context, episode provider.Episode, translation, _ string) ([]provider.Stream, error) {
	if p.noMedia || episode.ShowID != "61967" || episode.Number != 2 || episode.Value != "2" || translation != "dub" {
		return nil, errors.New("no playable media")
	}
	return []provider.Stream{{URL: "https://video.test/2.m3u8"}}, nil
}

type numberedPlayer struct {
	stream mpv.Stream
}

func (p *numberedPlayer) Play(_ context.Context, stream mpv.Stream, _ string, _ float64) (mpv.SessionController, error) {
	p.stream = stream
	return numberedSession{}, nil
}

type numberedSession struct {
	mpv.SessionController
}

func (numberedSession) Events() <-chan mpv.Event { return nil }
func (numberedSession) InitialEntryID() int64    { return 1 }
func (numberedSession) Close()                   {}

func TestPluginSelectResolvesUnlistedEpisodeWithExactMAL(t *testing.T) {
	for _, tc := range []struct {
		name     string
		aired    int
		client   provider.Client
		wantPlay bool
	}{
		{name: "zero count", client: numberedProvider{}, wantPlay: true},
		{name: "unknown count", aired: -1, client: numberedProvider{}, wantPlay: true},
		{name: "stale count", aired: 1, client: numberedProvider{}, wantPlay: true},
		{name: "wrong route", client: numberedProvider{routeErr: errors.New("wrong translation")}},
		{name: "no playable media", client: numberedProvider{noMedia: true}},
		{name: "no exact capability", client: struct{ provider.Client }{numberedProvider{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger := log.New(io.Discard, "", 0)
			config := anime.DefaultConfig()
			config.Providers, config.Translation = []string{"player"}, "dub"
			player := &numberedPlayer{}
			service := anime.NewServiceWithProviders(numberedMetadata{tc.aired}, map[string]provider.Client{"player": tc.client}, player, nil, nil, nil, config, logger)
			t.Cleanup(service.Close)
			plugin := NewPlugin(service, "anime", logger)

			payload := plugin.Request(t.Context(), "query", "play 195604 2")
			if len(payload.Results) != 1 || len(payload.Results[0].Actions) != 3 || player.stream.URL != "" {
				t.Fatalf("Request() results = %+v, launched stream = %+v", payload.Results, player.stream)
			}
			result := payload.Results[0]
			ok, message := selectFromPayload(t.Context(), plugin, payload, Message{QueryID: "query", ResultID: result.ID, Action: result.Actions[0].Name})
			wantURL := ""
			if tc.wantPlay {
				wantURL = "https://video.test/2.m3u8"
			}
			if ok != tc.wantPlay || player.stream.URL != wantURL {
				t.Fatalf("Select() = %t, %q, launched stream = %+v", ok, message, player.stream)
			}
		})
	}
}
