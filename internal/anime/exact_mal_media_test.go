package anime

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"tarragon-anime/internal/anilist"
	"tarragon-anime/internal/provider"
	"tarragon-anime/internal/provider/anipub"
	"tarragon-anime/internal/provider/megaplay/megaplaytest"
	"tarragon-anime/internal/provider/providertest"
)

func TestPlayRejectsAniPubRedirectToAnotherMALEpisode(t *testing.T) {
	const mediaID, malID = 195604, 61967
	const requested = "/stream/mal/61967/2/dub"
	const redirected = "/stream/mal/61967/1/dub"
	source := megaplaytest.Encrypt(t, megaplaytest.Key, megaplaytest.IV, `{"file":"/episode-one.m3u8"}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/play/61967/2/dub":
			fmt.Fprintf(w, `<iframe src="%s"></iframe>`, requested)
		case requested:
			http.Redirect(w, r, redirected, http.StatusFound)
		case redirected:
			io.WriteString(w, `<script src="/lib/newclient.min.js"></script><div id="megaplay-player" data-id="101"></div>`)
		case "/lib/newclient.min.js":
			io.WriteString(w, megaplaytest.ClientScript)
		case "/stream/getSourcesNew":
			fmt.Fprintf(w, `{"enc":%q}`, source)
		case "/episode-one.m3u8":
			io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:10,\n/episode-one.ts\n#EXT-X-ENDLIST\n")
		default:
			t.Errorf("unexpected request: %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := anipub.NewClientWithBaseURL(providertest.LocalClient(server), server.URL)
	config := DefaultConfig()
	config.Providers, config.Translation = []string{"anipub"}, "dub"
	metadata := &cachingAniList{media: &anilist.Media{ID: mediaID, IDMal: malID, Title: "Season 2", AiredEpisodes: 1}}
	player := &fakePlayer{session: newFakeSession()}
	service := NewServiceWithProviders(metadata, map[string]provider.Client{"anipub": client}, player, nil, nil, nil, config, nil)
	defer service.Close()

	// Ordinary playback may follow this redirect, so it can leave a stale cache entry.
	ordinary := provider.Episode{ShowID: "61967", Number: 2, Value: "2"}
	if streams, err := client.Streams(t.Context(), ordinary, config.Translation, config.PreferredQuality); err != nil || len(streams) != 1 {
		t.Fatalf("fixture did not resolve ordinary playback: %+v, %v", streams, err)
	}
	if err := service.Play(t.Context(), mediaID, 2); err == nil || !strings.Contains(err.Error(), "anipub: streams_failed") || player.plays != 0 {
		t.Fatalf("Play() = %v, launches = %d", err, player.plays)
	}
}
