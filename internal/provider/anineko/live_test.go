//go:build live

package anineko

import (
	"context"
	"net/http"
	"testing"
	"time"

	"tarragon-anime/internal/provider/providertest"
)

func TestLiveMatchAndEpisodes(t *testing.T) {
	client := NewClient(&http.Client{Timeout: 20 * time.Second})
	defer client.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	anime, err := client.Match(ctx, 21, []string{"One Piece"}, "sub")
	if err != nil {
		t.Fatalf("Match() error = %v", err)
	}
	t.Logf("matched id=%s name=%q", anime.ID, anime.Name)

	episodes, err := client.Episodes(ctx, anime, "sub")
	if err != nil {
		t.Fatalf("Episodes() error = %v", err)
	}
	if len(episodes) == 0 {
		t.Fatal("Episodes() returned nothing")
	}
	if episodes[0].Number != 1 {
		t.Fatalf("episodes[0].Number = %d, want the first episode", episodes[0].Number)
	}
	t.Logf("episodes=%d first=%+v last=%+v", len(episodes), episodes[0], episodes[len(episodes)-1])
}

// The first episodes use MegaPlay (soft subtitles, sub and dub). The newest
// subbed episode currently uses Embedz's hard-subbed MP4 instead.
func TestLiveStreams(t *testing.T) {
	client := NewClient(&http.Client{Timeout: 20 * time.Second})
	defer client.Close()
	const onePiece, slime = "One Piece", "That Time I Got Reincarnated as a Slime Season 4"
	for _, test := range []struct {
		id     int
		title  string
		mode   string
		latest bool
	}{
		{21, onePiece, "sub", false},
		{21, onePiece, "dub", false},
		{182205, slime, "sub", false},
		{182205, slime, "dub", false},
		{182205, slime, "sub", true},
	} {
		name := test.title + "/" + test.mode
		if test.latest {
			name += "/latest"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			show, err := client.Match(ctx, test.id, []string{test.title}, test.mode)
			if err != nil {
				t.Fatal(err)
			}
			episodes, err := client.Episodes(ctx, show, test.mode)
			if err != nil || len(episodes) == 0 {
				t.Fatalf("episodes=%d error=%v", len(episodes), err)
			}
			episode := episodes[0]
			if test.latest {
				episode = episodes[len(episodes)-1]
			}
			streams, err := client.Streams(ctx, episode, test.mode, "worst")
			if err != nil || len(streams) == 0 {
				t.Fatalf("streams=%d error=%v", len(streams), err)
			}
			if test.mode == "sub" && !test.latest && streams[0].Subtitle == "" {
				t.Fatal("MegaPlay sub stream has no subtitle track")
			}
			t.Logf("episode=%d source=%s subtitle=%t", episode.Number, streams[0].Source, streams[0].Subtitle != "")
			providertest.CheckMedia(t, ctx, streams[0])
		})
	}
}
