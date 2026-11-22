package anipub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"tarragon-anime/internal/browser"
	"tarragon-anime/internal/provider/megaplay/megaplaytest"
	"tarragon-anime/internal/provider/providertest"
)

func TestMALLookupRequiresExactPlayerIdentity(t *testing.T) {
	for _, test := range []struct {
		name, embed string
		status      int
		want        bool
	}{
		{"exact release", "/stream/mal/61967/1/sub", 200, true},
		{"original series", "/stream/mal/34572/1/sub", 200, false},
		{"wrong episode", "/stream/mal/61967/2/sub", 200, false},
		{"wrong translation", "/stream/mal/61967/1/dub", 200, false},
		{"opaque video ID", "/stream/s-2/180105/sub", 200, false},
		{"missing player", "", 200, false},
		{"unavailable", "/stream/mal/61967/1/sub", 404, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/play/61967/1/sub" {
					t.Errorf("unexpected catalogue request: %s", r.URL)
				}
				w.WriteHeader(test.status)
				if test.embed != "" {
					fmt.Fprintf(w, `<iframe src="%s"></iframe>`, test.embed)
				}
			}))
			defer server.Close()
			client := NewClientWithBaseURL(providertest.LocalClient(server), server.URL)
			defer client.Close()
			episode, err := client.LookupMALEpisode(t.Context(), 61967, 1, "sub")
			if !test.want {
				if err == nil || episode != (Episode{}) {
					t.Fatalf("accepted mismatched player: %+v, %v", episode, err)
				}
			} else if err != nil || episode != (Episode{ShowID: "61967", Number: 1, Value: "mal:sub:1"}) {
				t.Fatalf("MAL lookup = %+v, %v", episode, err)
			}
		})
	}
}

func TestMALStreamsKeepPlayerIdentityThroughResolution(t *testing.T) {
	const exact = "/stream/mal/61967/1/sub"
	const wrong = "/stream/mal/61967/2/sub"
	for _, tc := range []struct {
		name, redirect, translation string
		changedFrame, playable      bool
		sourceRedirect              bool
	}{
		{name: "matching redirect", redirect: exact + "?s=fixture", translation: "sub", playable: true},
		{name: "different episode redirect", redirect: wrong, translation: "sub"},
		{name: "unverified query override", redirect: exact + "?episode=2", translation: "sub"},
		{name: "different source ID redirect", redirect: exact + "?s=fixture", translation: "sub", sourceRedirect: true},
		{name: "iframe changes after lookup", translation: "sub", changedFrame: true},
		{name: "translation changes after lookup", translation: "dub"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := encryptFixture(t, `{"file":"/media.m3u8"}`)
			var watch, sources, media atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/play/61967/1/sub":
					frame := exact
					if watch.Add(1) > 1 && tc.changedFrame {
						frame = wrong
					}
					fmt.Fprintf(w, `<iframe src="%s"></iframe>`, frame)
				case exact, wrong:
					if r.URL.Path == exact && r.URL.RawQuery == "" && tc.redirect != "" {
						http.Redirect(w, r, tc.redirect, http.StatusFound)
						return
					}
					io.WriteString(w, `<script src="/lib/newclient.min.js"></script><div id="megaplay-player" data-id="123"></div>`)
				case "/lib/newclient.min.js":
					io.WriteString(w, megaplaytest.ClientScript)
				case "/stream/getSourcesNew":
					sources.Add(1)
					id := r.URL.Query().Get("id")
					if tc.sourceRedirect && id == "123" {
						http.Redirect(w, r, "/stream/getSourcesNew?id=456&s=fixture", http.StatusFound)
						return
					}
					if !tc.sourceRedirect && (id != "123" || r.URL.Query().Get("s") != "fixture") {
						t.Errorf("source request did not use the verified player: %s", r.URL)
					}
					json.NewEncoder(w).Encode(map[string]any{
						"enc":    source,
						"tracks": []map[string]string{{"file": "https://subs.test/episode-one.vtt", "label": "English", "kind": "captions"}},
					})
				case "/media.m3u8":
					media.Add(1)
					io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:10,\n/media.ts\n#EXT-X-ENDLIST\n")
				default:
					t.Errorf("unexpected request: %s", r.URL)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			client := NewClientWithBaseURL(providertest.LocalClient(server), server.URL)
			defer client.Close()
			client.UseBrowser(captureFunc(func(context.Context, browser.Request) ([]browser.Candidate, error) {
				t.Error("exact MAL resolution tried unverified browser fallback")
				return nil, errors.New("unexpected browser capture")
			}))
			ordinary := Episode{ShowID: "61967", Number: 1, Value: "1"}
			stale := "https://video.test/episode-two.m3u8"
			if err := client.cacheStreams(t.Context(), ordinary, tc.translation, "best", []Stream{{URL: stale, Source: "native"}}); err != nil {
				t.Fatal(err)
			}
			episode, err := client.LookupMALEpisode(t.Context(), 61967, 1, "sub")
			if err != nil {
				t.Fatalf("initial exact iframe should pass lookup: %v", err)
			}
			streams, err := client.Streams(t.Context(), episode, tc.translation, "best")
			if !tc.playable {
				if !errors.Is(err, errMALIdentity) || len(streams) != 0 || media.Load() != 0 {
					t.Fatalf("unverified player reached media resolution: %+v, %v (media=%d)", streams, err, media.Load())
				}
				if !tc.sourceRedirect && sources.Load() != 0 {
					t.Fatalf("unverified player requested %d sources", sources.Load())
				}
			} else {
				if err != nil || len(streams) != 1 || streams[0].URL == stale || sources.Load() != 1 {
					t.Fatalf("exact resolution = %+v, %v (sources=%d)", streams, err, sources.Load())
				}
				if !strings.HasPrefix(streams[0].Subtitle, strings.TrimSuffix(streams[0].URL, "stream.m3u8")) {
					t.Fatalf("subtitle did not use the exact stream relay: %q", streams[0].Subtitle)
				}
				resp, err := http.Get(streams[0].URL)
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("episode relay returned %d", resp.StatusCode)
				}
				cached, err := client.Streams(t.Context(), episode, tc.translation, "best")
				if err != nil || len(cached) != 1 || cached[0].URL != streams[0].URL || sources.Load() != 1 {
					t.Fatalf("verified cache miss: %+v, %v", cached, err)
				}
				client.InvalidateStreams(episode, tc.translation, "best")
				if _, ok := client.cachedStreams(episode, tc.translation, "best"); ok {
					t.Fatal("exact stream survived invalidation")
				}
			}
			normal, err := client.Streams(t.Context(), ordinary, tc.translation, "best")
			if err != nil || len(normal) != 1 || normal[0].URL != stale {
				t.Fatalf("ordinary playback cache was modified: %+v, %v", normal, err)
			}
		})
	}
}

func TestMALLookupRejectsInvalidAndCancelledRequests(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
	}))
	defer server.Close()
	client := NewClientWithBaseURL(providertest.LocalClient(server), server.URL)
	defer client.Close()
	for _, test := range []struct {
		mal, number int
		translation string
	}{
		{0, 1, "sub"}, {-1, 1, "sub"}, {61967, 0, "sub"}, {61967, 1, "raw"},
	} {
		if _, err := client.LookupMALEpisode(t.Context(), test.mal, test.number, test.translation); err == nil {
			t.Fatalf("accepted invalid request: %+v", test)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := client.LookupMALEpisode(ctx, 61967, 1, "sub"); err != context.Canceled {
		t.Fatalf("cancelled lookup: %v", err)
	}
	if requests.Load() != 0 {
		t.Fatalf("invalid requests reached the network: %d", requests.Load())
	}
}
