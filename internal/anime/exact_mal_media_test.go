package anime

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"tarragon-anime/internal/anilist"
	"tarragon-anime/internal/provider"
	"tarragon-anime/internal/provider/anipub"
	"tarragon-anime/internal/provider/megaplay/megaplaytest"
	"tarragon-anime/internal/provider/providertest"
)

func TestPlayRejectsAniPubRedirectToAnotherMALEpisode(t *testing.T) {
	const mediaID, malID = 195604, 61967
	const frame = "/stream/mal/61967/2/dub"
	const master = "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"audio\",NAME=\"English\",LANGUAGE=\"en\",URI=\"audio.m3u8\"\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=1000,AUDIO=\"audio\"\nvideo.m3u8\n"
	const media = "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:10,\nsegment.ts\n#EXT-X-ENDLIST\n"
	for _, stage := range []string{"player", "master.m3u8", "video.m3u8", "audio.m3u8", "matching"} {
		t.Run(stage, func(t *testing.T) {
			sources := map[string]string{
				"101": megaplaytest.Encrypt(t, megaplaytest.Key, megaplaytest.IV, `{"file":"/one/master.m3u8"}`),
				"102": megaplaytest.Encrypt(t, megaplaytest.Key, megaplaytest.IV, `{"file":"/two/master.m3u8"}`),
			}
			var segmentRedirect atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/two/"+stage || (r.URL.Path == "/two/segment.ts" && segmentRedirect.Load()) {
					http.Redirect(w, r, "/one/"+strings.TrimPrefix(r.URL.Path, "/two/"), http.StatusFound)
					return
				}
				switch r.URL.Path {
				case "/play/61967/2/dub":
					fmt.Fprintf(w, `<iframe src="%s"></iframe>`, frame)
				case frame:
					if stage == "player" {
						http.Redirect(w, r, "/stream/mal/61967/1/dub", http.StatusFound)
						return
					}
					io.WriteString(w, `<script src="/lib/newclient.min.js"></script><div id="megaplay-player" data-id="102"></div>`)
				case "/stream/mal/61967/1/dub":
					io.WriteString(w, `<script src="/lib/newclient.min.js"></script><div id="megaplay-player" data-id="101"></div>`)
				case "/lib/newclient.min.js":
					io.WriteString(w, megaplaytest.ClientScript)
				case "/stream/getSourcesNew":
					fmt.Fprintf(w, `{"enc":%q}`, sources[r.URL.Query().Get("id")])
				case "/one/master.m3u8", "/two/master.m3u8":
					io.WriteString(w, master)
				case "/one/video.m3u8", "/two/video.m3u8", "/one/audio.m3u8", "/two/audio.m3u8":
					io.WriteString(w, media)
				case "/one/segment.ts", "/two/segment.ts":
					io.WriteString(w, r.URL.Path)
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
			player := &stackTestPlayer{session: newFakeSession()}
			service := NewServiceWithProviders(metadata, map[string]provider.Client{"anipub": client}, player, nil, nil, nil, config, nil)
			defer service.Close()

			// Ordinary playback may follow these redirects and seed its own cache.
			ordinary := provider.Episode{ShowID: "61967", Number: 2, Value: "2"}
			streams, err := client.Streams(t.Context(), ordinary, config.Translation, config.PreferredQuality)
			if err != nil || len(streams) != 1 {
				t.Fatalf("fixture did not resolve ordinary playback: %+v, %v", streams, err)
			}
			err = service.Play(t.Context(), mediaID, 2, "")
			if stage != "matching" {
				if err == nil || !strings.Contains(err.Error(), "anipub: streams_failed") || player.stream.URL != "" {
					t.Fatalf("Play() = %v, launched stream = %q", err, player.stream.URL)
				}
				return
			}
			base, parseErr := url.Parse(player.stream.URL)
			if err != nil || parseErr != nil || base.Hostname() != "127.0.0.1" || base.Scheme != "http" {
				t.Fatalf("matching episode did not launch a local stream: %q, %v", player.stream.URL, err)
			}
			get := func(path string, wantStatus int, want string) {
				t.Helper()
				resp, err := http.Get(base.ResolveReference(&url.URL{Path: path}).String())
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				if err != nil || resp.StatusCode != wantStatus || !strings.Contains(string(body), want) {
					t.Fatalf("%s: status %d, body %q, err %v", path, resp.StatusCode, body, err)
				}
			}
			get("stream.m3u8", http.StatusOK, "audio.m3u8")
			get("video.m3u8", http.StatusOK, "0.ts")
			get("audio.m3u8", http.StatusOK, "a0.ts")
			get("0.ts", http.StatusOK, "/two/segment.ts")
			get("a0.ts", http.StatusOK, "/two/segment.ts")
			segmentRedirect.Store(true)
			get("0.ts", http.StatusBadGateway, "exact media resource URL changed")
			ordinaryBase, err := url.Parse(streams[0].URL)
			if err != nil || ordinaryBase.Hostname() != "127.0.0.1" || ordinaryBase.Scheme != "http" {
				t.Fatalf("ordinary stream is not local: %q", streams[0].URL)
			}
			base = ordinaryBase
			get("0.ts", http.StatusOK, "/one/segment.ts")
		})
	}
}
