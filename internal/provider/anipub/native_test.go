package anipub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tarragon-anime/internal/browser"
	"tarragon-anime/internal/provider/megaplay"
	"tarragon-anime/internal/provider/megaplay/megaplaytest"
	"tarragon-anime/internal/provider/providertest"
)

func encryptFixture(t *testing.T, value string) string {
	t.Helper()
	return megaplaytest.Encrypt(t, megaplaytest.Key, megaplaytest.IV, value)
}

func TestNativeStreamsQualityTranslationAndPlaybackLifetime(t *testing.T) {
	for _, current := range []bool{false, true} {
		t.Run(fmt.Sprintf("current=%t", current), func(t *testing.T) {
			testNativeStreamsQualityTranslationAndPlaybackLifetime(t, current)
		})
	}
}

func testNativeStreamsQualityTranslationAndPlaybackLifetime(t *testing.T, current bool) {
	t.Helper()
	var sources atomic.Int32
	var servedMu sync.Mutex
	var served string // Rendition of the last relayed segment.
	payload := bytes.Repeat([]byte{0x47}, 188*3)
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/play/59970/1/sub", "/play/59970/1/dub":
			mode := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			fmt.Fprintf(w, `<iframe src=/embed/%s></iframe>`, mode)
		case "/embed/sub", "/embed/dub":
			id := "101"
			if r.URL.Path == "/embed/dub" {
				id = "102"
			}
			fmt.Fprintf(w, `<script src="/lib/newclient.min.js?v=rotating"></script><div class="player" id="megaplay-player" data-id="%s"></div>`, id)
		case "/lib/newclient.min.js":
			if current {
				fmt.Fprint(w, megaplaytest.ClientScript)
			} else {
				fmt.Fprint(w, `key=(new TextEncoder).encode("fixture-key"); mode="AES-CBC"; iv=(new TextEncoder).encode("0123456789abcdef")`)
			}
		case "/stream/getSources", "/stream/getSourcesNew":
			if (r.URL.Path == "/stream/getSourcesNew") != current {
				t.Errorf("wrong source endpoint for current=%t: %s", current, r.URL.Path)
			}
			sources.Add(1)
			id := r.URL.Query().Get("id")
			if id != "101" && id != "102" || r.Header.Get("X-Requested-With") != "XMLHttpRequest" {
				t.Errorf("wrong source request: %s", r.URL)
			}
			file, _ := json.Marshal(map[string]string{"file": server.URL + "/media/" + id + "/master.m3u8"})
			json.NewEncoder(w).Encode(map[string]any{
				"enc":    encryptFixture(t, string(file)),
				"tracks": []map[string]string{{"file": "https://subs.test/subs.vtt", "label": "English", "kind": "captions"}},
			})
		case "/media/101/master.m3u8", "/media/102/master.m3u8":
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-STREAM-INF:RESOLUTION=1920x1080\n1080.m3u8\n#EXT-X-STREAM-INF:RESOLUTION=1280x720\n720.m3u8\n#EXT-X-STREAM-INF:RESOLUTION=640x360\n360.m3u8\n")
		case "/media/101/720.m3u8", "/media/101/1080.m3u8", "/media/102/360.m3u8":
			// Test the encrypted segment form as well as the live plaintext form.
			token := encryptFixture(t, server.URL+"/segment.jpg?quality="+url.QueryEscape(r.URL.Path))
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:10,\n/segment/%s\n#EXT-X-ENDLIST\n", token)
		case "/segment.jpg":
			if r.Header.Get("Referer") != server.URL+"/" || r.Header.Get("User-Agent") != userAgent {
				t.Errorf("playback context missing: %v", r.Header)
			}
			if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
				t.Error("playback leaked credentials")
			}
			servedMu.Lock()
			served = r.URL.Query().Get("quality")
			servedMu.Unlock()
			w.Header().Set("Content-Type", "image/jpeg")
			http.ServeContent(w, r, "segment.jpg", time.Time{}, bytes.NewReader(payload))
		default:
			t.Errorf("unexpected request %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	httpClient := providertest.LocalClient(server)
	httpClient.Jar, _ = cookiejar.New(nil)
	origin, _ := url.Parse(server.URL)
	httpClient.Jar.SetCookies(origin, []*http.Cookie{{Name: "player", Value: "private", Path: "/"}})
	c := NewClientWithBaseURL(httpClient, server.URL)
	defer c.Close()
	c.UseBrowser(captureFunc(func(context.Context, browser.Request) ([]browser.Candidate, error) {
		t.Error("working native source launched Chromium")
		return nil, errors.New("unexpected browser")
	}))
	ep := Episode{ShowID: "59970", Number: 1}
	for _, test := range []struct{ mode, quality, want string }{
		{"sub", "720p", "/media/101/720.m3u8"},
		{"sub", "best", "/media/101/1080.m3u8"},
		{"dub", "worst", "/media/102/360.m3u8"},
	} {
		t.Run(test.mode+"/"+test.quality, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			streams, err := c.Streams(ctx, ep, test.mode, test.quality)
			if err != nil || len(streams) != 1 {
				t.Fatalf("Streams: %v, %v", streams, err)
			}
			cancel() // The service cancels all lookup contexts after selecting a winner.
			stream := streams[0]
			if stream.Source != "native" || (stream.Subtitle != "") != (test.mode == "sub") {
				t.Fatalf("incorrect translation or source: %+v", stream)
			}
			resp, err := http.Get(stream.URL)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if !strings.Contains(string(body), "0.ts") || strings.Contains(string(body), "segment/") {
				t.Fatalf("playlist wasn't normalized: %s", body)
			}
			segment := mustResolve(t, stream.URL, "0.ts")
			req, _ := http.NewRequest(http.MethodGet, segment, nil)
			req.Header.Set("Range", "bytes=0-187")
			req.Header.Set("Cookie", "unrelated=private")
			resp, err = http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusPartialContent || resp.Header.Get("Content-Type") != "video/mp2t" || !bytes.Equal(body, payload[:188]) {
				t.Fatalf("segment: status=%d headers=%v bytes=%d", resp.StatusCode, resp.Header, len(body))
			}
			servedMu.Lock()
			rendition := served
			servedMu.Unlock()
			if rendition != test.want {
				t.Fatalf("wrong rendition selected: %s, want %s", rendition, test.want)
			}
			before := sources.Load()
			cached, err := c.Streams(t.Context(), ep, test.mode, test.quality)
			if err != nil || cached[0].URL != stream.URL || before != sources.Load() {
				t.Fatalf("native stream cache miss: %v", err)
			}
			c.InvalidateStreams(ep, test.mode, test.quality)
			if _, ok := c.cachedStreams(ep, test.mode, test.quality); ok {
				t.Fatal("invalidation missed the default episode value")
			}
		})
	}
}

func TestNativeSourceCipherRefusesPageOverrides(t *testing.T) {
	for _, name := range []string{"MegaPlayClientConfig", "MEGAPLAY_CLIENT_CONFIG"} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/play/61316/19/sub":
					io.WriteString(w, `<iframe src="/embed"></iframe>`)
				case "/embed":
					fmt.Fprintf(w, `<script>window.%s={trustAesKey:"override"};</script><script src="/lib/newclient.min.js"></script><div id="megaplay-player" data-id="179970"></div>`, name)
				default:
					t.Errorf("unexpected request after cipher override: %s", r.URL)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			c := NewClientWithBaseURL(providertest.LocalClient(server), server.URL)
			defer c.Close()
			_, err := c.Streams(t.Context(), Episode{ShowID: "61316", Number: 19}, "sub", "best")
			if err == nil || !strings.Contains(err.Error(), "configuration override") {
				t.Fatalf("ignored page cipher override: %v", err)
			}
		})
	}
}

// The shape MegaPlay serves for multi-audio releases such as Cowboy Bebop: one
// master shared by the sub and dub players, with separate audio renditions.
const multiAudioMaster = `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aac",NAME="Japanese",DEFAULT=YES,AUTOSELECT=YES,LANGUAGE="ja",CHANNELS="2",URI="audio/ja/index.m3u8"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aac",NAME="English",DEFAULT=NO,AUTOSELECT=NO,LANGUAGE="en",CHANNELS="2",URI="audio/en/index.m3u8"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aac",NAME="German",DEFAULT=NO,AUTOSELECT=NO,LANGUAGE="de",CHANNELS="2",URI="audio/de/index.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=5500000,RESOLUTION=1920x1080,CODECS="avc1.4d401f,mp4a.40.2",AUDIO="aac",NAME="1080p"
index-f1.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=2800000,RESOLUTION=1280x720,CODECS="avc1.4d401f,mp4a.40.2",AUDIO="aac",NAME="720p"
index-f2.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360,CODECS="avc1.4d401f,mp4a.40.2",AUDIO="aac",NAME="480p"
index-f3.m3u8
`

func TestNativeStreamsSelectAudioFromSharedMultiAudioMaster(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch path := r.URL.Path; {
		case path == "/video/849/sub", path == "/video/849/dub":
			fmt.Fprintf(w, `<iframe src=/stream/s-2/849/%s></iframe>`, path[len(path)-3:])
		case path == "/stream/s-2/849/sub", path == "/stream/s-2/849/dub":
			id := map[string]string{"sub": "41019", "dub": "41006"}[path[len(path)-3:]]
			fmt.Fprintf(w, "<script src=\"/lib/newclient.min.js?v=1\"></script><div class=\"fix-area\" id=\"megaplay-player\"\n data-id=\"%s\"\n data-realid=\"849\"></div>", id)
		case path == "/lib/newclient.min.js":
			fmt.Fprint(w, `"stream/getSources";"stream/getSourcesNew";"AES-CBC";
				e.pick(["trustAesKey","TRUST_AES_KEY"],"fixture-key");e.pick(["trustAesIv","TRUST_AES_IV"],"0123456789abcdef");`)
		case path == "/stream/getSourcesNew":
			if id := r.URL.Query().Get("id"); id != "41019" && id != "41006" {
				t.Errorf("wrong source id: %s", id)
			}
			file, _ := json.Marshal(map[string]string{"file": server.URL + "/anime/fixture/master.m3u8"})
			subs := "https://subs.test/subtitles/"
			json.NewEncoder(w).Encode(map[string]any{
				"enc": encryptFixture(t, string(file)),
				"tracks": []map[string]any{
					{"file": subs + "signs.vtt", "label": "English (English Signs & Songs 5.1 [Fixture])", "kind": "captions"},
					{"file": subs + "stereo.vtt", "label": "English (English 2.0 [Fixture])", "kind": "captions"},
					{"file": subs + "full.vtt", "label": "English (English 5.1 [Fixture])", "kind": "captions", "default": true},
					{"file": subs + "dubtitles.vtt", "label": "English (English Dubtitles [Fixture])", "kind": "captions"},
					{"file": subs + "german.vtt", "label": "German (German [Fixture])", "kind": "captions"},
					{"file": server.URL + "/preview/thumbnails.vtt", "kind": "thumbnails"},
				},
				"server": 4,
			})
		case path == "/anime/fixture/master.m3u8":
			fmt.Fprint(w, multiAudioMaster)
		case path == "/anime/fixture/index-f1.m3u8", path == "/anime/fixture/index-f3.m3u8",
			path == "/anime/fixture/audio/ja/index.m3u8", path == "/anime/fixture/audio/en/index.m3u8":
			name := strings.NewReplacer("/anime/fixture/", "", "/index.m3u8", "", ".m3u8", "", "/", "-").Replace(path)
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXTINF:4.0,\n%s/seg/%s-0.jpg\n#EXTINF:4.0,\n%s/seg/%s-1.html\n#EXT-X-ENDLIST\n", server.URL, name, server.URL, name)
		case strings.HasPrefix(path, "/seg/"):
			w.Header().Set("Content-Type", "image/jpeg")
			io.WriteString(w, strings.TrimPrefix(path, "/seg/"))
		default:
			t.Errorf("unexpected request %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	c := NewClientWithBaseURL(providertest.LocalClient(server), server.URL)
	defer c.Close()
	get := func(t *testing.T, raw string) string {
		t.Helper()
		resp, err := http.Get(raw)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: %d", raw, resp.StatusCode)
		}
		return string(body)
	}
	ep := Episode{ShowID: "8270", Number: 1, Value: "video:849"}
	for _, test := range []struct{ mode, quality, language, video, audio, subtitle string }{
		{"sub", "best", "ja", "index-f1", "audio-ja", "/subtitles/full.vtt"},
		{"dub", "worst", "en", "index-f3", "audio-en", ""},
	} {
		t.Run(test.mode, func(t *testing.T) {
			streams, err := c.Streams(t.Context(), ep, test.mode, test.quality)
			if err != nil || len(streams) != 1 {
				t.Fatalf("Streams: %v, %v", streams, err)
			}
			stream := streams[0]
			if want := map[bool]string{true: "https://subs.test" + test.subtitle, false: ""}[test.subtitle != ""]; stream.Subtitle != want {
				t.Fatalf("subtitle = %q, want %q", stream.Subtitle, want)
			}
			master := get(t, stream.URL)
			want := fmt.Sprintf("#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"audio\",NAME=%q,LANGUAGE=%q,DEFAULT=YES,AUTOSELECT=YES,URI=\"audio.m3u8\"\n", test.language, test.language)
			if !strings.HasPrefix(master, want) || strings.Contains(master, server.URL) || strings.Count(master, "#EXT-X-MEDIA:") != 1 || !strings.HasSuffix(master, ",AUDIO=\"audio\"\nvideo.m3u8\n") {
				t.Fatalf("local master:\n%s", master)
			}
			video, audio := get(t, mustResolve(t, stream.URL, "video.m3u8")), get(t, mustResolve(t, stream.URL, "audio.m3u8"))
			if !strings.Contains(video, "\n0.ts\n") || !strings.Contains(audio, "\na0.ts\n") || strings.Contains(video+audio, server.URL) {
				t.Fatalf("media playlists weren't normalized:\n%s\n%s", video, audio)
			}
			for name, wanted := range map[string]string{"0.ts": test.video + "-0.jpg", "1.ts": test.video + "-1.html", "a0.ts": test.audio + "-0.jpg", "a1.ts": test.audio + "-1.html"} {
				if got := get(t, mustResolve(t, stream.URL, name)); got != wanted {
					t.Fatalf("%s served %q, want %q", name, got, wanted)
				}
			}
		})
	}
}

func mustResolve(t *testing.T, base, reference string) string {
	t.Helper()
	resolved, err := megaplay.ResourceURL(base, reference)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

// Entry bounds and relaying are covered by the megaplay package; this checks
// the client's ownership of its proxy.
func TestProxyCancellationAndClose(t *testing.T) {
	c := NewClient(nil)
	defer c.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	playlists := map[string]string{"stream.m3u8": "playlist"}
	if _, err := c.publish(ctx, playlists, nil, nil, false); !errors.Is(err, context.Canceled) || c.proxy != nil {
		t.Fatalf("cancelled publication created a proxy: %v", err)
	}
	published, err := c.publish(t.Context(), playlists, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(published)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("published playlist status=%d", resp.StatusCode)
	}
	c.Close()
	if _, err := http.Get(published); err == nil {
		t.Fatal("closed client kept serving its proxy")
	}
	if _, err := c.publish(t.Context(), playlists, nil, nil, false); err == nil {
		t.Fatal("closed client reopened the proxy")
	}
}
