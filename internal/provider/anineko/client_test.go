package anineko

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"tarragon-anime/internal/provider/megaplay"
	"tarragon-anime/internal/provider/megaplay/megaplaytest"
	"tarragon-anime/internal/provider/providertest"
)

var segmentPayload = bytes.Repeat([]byte{0x47}, 188*2)

func encryptFixture(t *testing.T, value string) string {
	t.Helper()
	return megaplaytest.Encrypt(t, megaplaytest.Key, megaplaytest.IV, value)
}

// hostTransport sends every non-loopback request to the fixture server, so
// fixtures can use the real allowlisted player hosts without reaching them.
// The original URL is kept as the response's request, as a real redirect chain
// would report. Loopback requests reach the fixture server or local proxy.
type hostTransport struct {
	target string
}

func (h hostTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	target, err := url.Parse(h.target)
	if err != nil {
		return nil, err
	}
	if request.URL.Hostname() == "127.0.0.1" {
		return http.DefaultTransport.RoundTrip(request)
	}
	clone := request.Clone(request.Context())
	clone.URL.Scheme, clone.URL.Host = target.Scheme, target.Host
	response, err := http.DefaultTransport.RoundTrip(clone)
	if response != nil {
		response.Request = request
	}
	return response, err
}

type serverGroup struct {
	kind  string
	links []string
}

func episodePage(number int, groups ...serverGroup) string {
	var page strings.Builder
	fmt.Fprintf(&page, `<div id="watch-main" data-id="5"><div id="ani_detail" data-anime-id="5" data-id="9" data-episode-id="9" data-episode-number="%d">`, number)
	page.WriteString(`<div class="servers">`)
	for _, group := range groups {
		fmt.Fprintf(&page, `<div class="type" data-type="%s"><label>%s</label><ul>`, group.kind, strings.ToUpper(group.kind))
		for index, link := range group.links {
			fmt.Fprintf(&page, `<li class="ep-server-item server-item" role="button"
				data-ep-id="9" data-server-name="Server %d"
				data-link-id="%s"><span>Server %d</span></li>`, index, base64.StdEncoding.EncodeToString([]byte(link)), index)
		}
		page.WriteString(`</ul></div>`)
	}
	page.WriteString(`</div></div></div><div class="rating" data-type="anime" data-link-id="aHR0cHM6Ly9sZWFrLnRlc3Qv"></div>`)
	return page.String()
}

// The shape MegaPlay serves for multi-audio releases: one master for both
// translations, with separate audio renditions.
const multiAudioMaster = `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aac",NAME="Japanese",DEFAULT=YES,AUTOSELECT=YES,LANGUAGE="ja",URI="audio/ja.m3u8"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aac",NAME="English",DEFAULT=NO,AUTOSELECT=NO,LANGUAGE="en",URI="audio/en.m3u8"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aac",NAME="German",DEFAULT=NO,AUTOSELECT=NO,LANGUAGE="de",URI="audio/de.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=5500000,RESOLUTION=1920x1080,CODECS="avc1.4d401f,mp4a.40.2",AUDIO="aac"
index-f1.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360,CODECS="avc1.4d401f,mp4a.40.2",AUDIO="aac"
index-f3.m3u8
`

// serveMegaPlay answers a minimal current MegaPlay player. The file id is the
// route id followed by 1 for sub or 2 for dub; only sub has captions. Route
// ids starting with 88 use a shared multi-audio master and titled captions.
func serveMegaPlay(t *testing.T, server *httptest.Server, w http.ResponseWriter, r *http.Request) bool {
	t.Helper()
	switch {
	case strings.HasPrefix(r.URL.Path, "/stream/s-2/"):
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/stream/s-2/"), "/")
		suffix := map[string]string{"sub": "1", "dub": "2"}[parts[len(parts)-1]]
		if len(parts) != 2 || suffix == "" {
			return false
		}
		if !strings.Contains(r.Header.Get("Referer"), "/watch/") {
			t.Errorf("MegaPlay embed Referer = %q", r.Header.Get("Referer"))
		}
		fmt.Fprintf(w, `<script src="/lib/newclient.min.js?v=rotating"></script>
			<div class="fix-area" id="megaplay-player"
				data-id="%s%s" data-realid="%s" data-fileversion="0">`, parts[0], suffix, parts[0])
	case r.URL.Path == "/lib/newclient.min.js":
		io.WriteString(w, megaplaytest.ClientScript)
	case r.URL.Path == "/stream/getSourcesNew":
		id := r.URL.Query().Get("id")
		if r.Header.Get("X-Requested-With") != "XMLHttpRequest" || !strings.HasPrefix(r.Header.Get("Referer"), "https://megaplay.buzz/") {
			t.Errorf("source request lacks player context: %v", r.Header)
		}
		master := server.URL + "/media/" + id + "/master.m3u8"
		var tracks []map[string]any
		if strings.HasPrefix(id, "88") {
			master = server.URL + "/multi/master.m3u8"
			if strings.HasSuffix(id, "1") {
				tracks = []map[string]any{
					{"file": "https://subs.test/signs.vtt", "label": "English (English Signs & Songs [Group])", "kind": "captions", "default": true},
					{"file": "https://subs.test/full.vtt", "label": "English (English 5.1 [Group])", "kind": "captions"},
					{"file": "https://subs.test/dubtitles.vtt", "label": "English (English Dubtitles [Group])", "kind": "captions"},
				}
			}
		} else if strings.HasSuffix(id, "1") {
			tracks = []map[string]any{
				{"file": "https://subs.test/thumbnails.vtt", "kind": "thumbnails"},
				{"file": "https://subs.test/" + id + ".vtt", "label": "English", "kind": "captions"},
			}
		}
		file, _ := json.Marshal(map[string]string{"file": master})
		json.NewEncoder(w).Encode(map[string]any{"enc": encryptFixture(t, string(file)), "tracks": tracks, "server": r.URL.Query().Get("s")})
	case r.URL.Path == "/multi/master.m3u8":
		io.WriteString(w, multiAudioMaster)
	case strings.HasPrefix(r.URL.Path, "/multi/") && strings.HasSuffix(r.URL.Path, ".m3u8"):
		name := strings.NewReplacer("/multi/", "", ".m3u8", "", "/", "-").Replace(r.URL.Path)
		fmt.Fprintf(w, "#EXTM3U\n#EXTINF:4,\n%s/multi/seg/%s.jpg\n#EXT-X-ENDLIST\n", server.URL, name)
	case strings.HasPrefix(r.URL.Path, "/multi/seg/"):
		io.WriteString(w, strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/multi/seg/"), ".jpg"))
	case strings.HasPrefix(r.URL.Path, "/media/") && strings.HasSuffix(r.URL.Path, "/master.m3u8"):
		io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2,RESOLUTION=1920x1080\n1080.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1,RESOLUTION=1280x720\n720.m3u8\n#EXT-X-I-FRAME-STREAM-INF:BANDWIDTH=1,URI=\"iframes.m3u8\"\n")
	case strings.HasPrefix(r.URL.Path, "/media/") && strings.HasSuffix(r.URL.Path, "0.m3u8"):
		// Test the encrypted segment form as well as the plaintext form.
		token := encryptFixture(t, server.URL+"/segment.jpg?rendition="+url.QueryEscape(r.URL.Path))
		fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:10,\n/segment/%s\n#EXTINF:10,\n%s/segment.html\n#EXT-X-ENDLIST\n", token, server.URL)
	case r.URL.Path == "/segment.jpg", r.URL.Path == "/segment.html":
		if r.Header.Get("Referer") != "https://megaplay.buzz/" || r.Header.Get("User-Agent") != userAgent {
			t.Errorf("playback context missing: %v", r.Header)
		}
		if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
			t.Error("playback leaked credentials")
		}
		w.Header().Set("Content-Type", "image/jpeg")
		http.ServeContent(w, r, "segment.jpg", time.Time{}, bytes.NewReader(segmentPayload))
	default:
		return false
	}
	return true
}

// serveEmbedz answers an Embedz page whose canonical route names episode v,
// and a player whose MP4 redirects only when the player is the Referer.
func serveEmbedz(t *testing.T, w http.ResponseWriter, r *http.Request) bool {
	t.Helper()
	switch {
	case r.URL.Path == "/watch":
		v := r.URL.Query().Get("v")
		fmt.Fprintf(w, `<html><title>Test Show Episode %s</title><head><link rel="canonical" href="https://en.embedz.net/test-show-episode-%s" /></head>
			<body><div class="pembed"><iframe src="https://player.test/play/tok-%s" frameborder="0" allowfullscreen></iframe></div></body></html>`, v, v, v)
	case strings.HasPrefix(r.URL.Path, "/play/"):
		if !strings.HasPrefix(r.Header.Get("Referer"), "https://en.embedz.net/watch?v=") {
			t.Errorf("Embedz player Referer = %q", r.Header.Get("Referer"))
		}
		token := strings.TrimPrefix(r.URL.Path, "/play/")
		fmt.Fprintf(w, `<div id="player-wrap"><video id="player" playsinline><source src="https://player.test/stream/%s" type="video/mp4"></video></div>`, token)
	case strings.HasPrefix(r.URL.Path, "/stream/"):
		token := strings.TrimPrefix(r.URL.Path, "/stream/")
		if r.Header.Get("Referer") != "https://player.test/play/"+token {
			http.Error(w, "forbidden", http.StatusForbidden)
			return true
		}
		http.Redirect(w, r, "/videos/"+token+".mp4", http.StatusFound)
	case strings.HasPrefix(r.URL.Path, "/videos/"):
		if strings.Contains(r.URL.Path, "html") {
			io.WriteString(w, "<html>We're Sorry!</html>")
			return true
		}
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "episode.mp4", time.Time{}, bytes.NewReader(append([]byte("\x00\x00\x00\x20ftypisom"), segmentPayload...)))
	default:
		return false
	}
	return true
}

func TestMatchEpisodesAndMegaPlayStreams(t *testing.T) {
	var server *httptest.Server
	var servedMu sync.Mutex
	var served string // Rendition of the last relayed segment.
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("User-Agent"); got != userAgent {
			t.Errorf("User-Agent = %q, want %q", got, userAgent)
		}
		if r.URL.Path == "/segment.jpg" {
			servedMu.Lock()
			served = r.URL.Query().Get("rendition")
			servedMu.Unlock()
		}
		if serveMegaPlay(t, server, w, r) {
			return
		}
		switch r.URL.Path {
		case "/wp-json/v1/aniwaves/search/suggestions":
			if r.Header.Get("Referer") == "" {
				t.Error("Referer was not sent")
			}
			html, _ := json.Marshal(`<div class="ak-search-results">
				<a class="ak-search-row item" href="` + server.URL + `/watch/test-show/ep-3"><div class="ak-search-details info">
					<div class="ak-search-title name d-title dynamic-name" data-jp="Tesuto" data-jname="Tesuto">Test Show</div></div></a>
				<a class="ak-search-row item" href="` + server.URL + `/watch/test-show-season-2/ep-12">
					<div class="ak-search-thumb poster"><img src="/x.jpg" alt="Test Show Season 2"></div>
					<div class="ak-search-details info">
					<div class="ak-search-title name d-title dynamic-name" data-jp="Tesuto 2nd Season" data-jname="Tesuto 2nd Season">Test Show Season 2</div>
					<div class="ak-search-episodes">Episodes - 12</div></div></a></div>
				<script type="application/json" id="aw-search-more" data-url="` + server.URL + `/browse?keyword=x"></script>`)
			fmt.Fprintf(w, `{"success":true,"html":%s,"cached":false}`, html)
		case "/watch/test-show-season-2":
			io.WriteString(w, `<a class="ak-button" href="`+server.URL+`/watch/test-show-season-2/ep-1">Watch Now</a>
				<a href="`+server.URL+`/watch/test-show-season-2/ep-12" class="ep-item" data-num="12" data-sub="1" data-dub="0">12</a>
				<a href="`+server.URL+`/watch/test-show-season-2/ep-1" class="ep-item active" data-num="1" data-sub="1" data-dub="1">1</a>
				<a class="ak-card" href="`+server.URL+`/watch/other-show/ep-7">Other</a>`)
		case "/watch/test-show-season-2/ep-1":
			io.WriteString(w, episodePage(1,
				serverGroup{"sub", []string{"https://megaplay.buzz/stream/s-2/77/sub", "//megaplay.buzz/stream/s-2/77/sub?s=tcdn"}},
				serverGroup{"dub", []string{"https://megaplay.buzz/stream/s-2/77/dub"}}))
		default:
			t.Errorf("unexpected request: %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := NewClientWithBaseURL(&http.Client{Transport: hostTransport{target: server.URL}}, server.URL)
	defer client.Close()
	for _, alias := range []string{"Test Show Season 2", "Tesuto 2nd Season"} {
		show, err := client.Match(t.Context(), 123, []string{alias}, "sub")
		if err != nil {
			t.Fatalf("Match(%q) error = %v", alias, err)
		}
		if show.ID != "test-show-season-2" || show.Name != "Test Show Season 2" || show.AniListID != 123 {
			t.Fatalf("Match(%q) = %+v", alias, show)
		}
	}

	show := Anime{ID: "test-show-season-2"}
	for mode, want := range map[string][]int{"sub": {1, 12}, "dub": {1}} {
		episodes, err := client.Episodes(t.Context(), show, mode)
		if err != nil {
			t.Fatalf("Episodes(%s) error = %v", mode, err)
		}
		var numbers []int
		for _, episode := range episodes {
			numbers = append(numbers, episode.Number)
		}
		if !slices.Equal(numbers, want) || episodes[0].ShowID != show.ID || episodes[0].Value != "1" {
			t.Fatalf("Episodes(%s) = %#v, want %v", mode, episodes, want)
		}
	}

	episode := Episode{ShowID: show.ID, Number: 1}
	for _, test := range []struct{ mode, quality, rendition, subtitle string }{
		{"sub", "best", "/media/771/1080.m3u8", "https://subs.test/771.vtt"},
		{"sub", "720p", "/media/771/720.m3u8", "https://subs.test/771.vtt"},
		{"dub", "worst", "/media/772/720.m3u8", ""},
	} {
		t.Run(test.mode+"/"+test.quality, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			streams, err := client.Streams(ctx, episode, test.mode, test.quality)
			if err != nil || len(streams) != 1 {
				t.Fatalf("Streams() = %#v, %v", streams, err)
			}
			cancel() // The service cancels all lookup contexts after selecting a winner.
			stream := streams[0]
			if stream.Source != "source-1" || stream.Subtitle != test.subtitle || stream.Headers["Referer"] != "https://megaplay.buzz/" {
				t.Fatalf("stream metadata = %#v", stream)
			}
			resp, err := http.Get(stream.URL)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if !strings.Contains(string(body), "0.ts") || !strings.Contains(string(body), "1.ts") || strings.Contains(string(body), "segment") {
				t.Fatalf("playlist wasn't normalized: %s", body)
			}
			segment, _ := megaplay.ResourceURL(stream.URL, "0.ts")
			req, _ := http.NewRequest(http.MethodGet, segment, nil)
			req.Header.Set("Range", "bytes=0-187")
			req.Header.Set("Cookie", "unrelated=private")
			resp, err = http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusPartialContent || resp.Header.Get("Content-Type") != "video/mp2t" || !bytes.Equal(body, segmentPayload[:188]) {
				t.Fatalf("segment: status=%d headers=%v bytes=%d", resp.StatusCode, resp.Header, len(body))
			}
			servedMu.Lock()
			defer servedMu.Unlock()
			if served != test.rendition {
				t.Fatalf("relayed rendition %s, want %s", served, test.rendition)
			}
		})
	}
}

func TestMegaPlayMultiAudioAndTitledSubtitles(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/watch/show/ep-1" {
			io.WriteString(w, episodePage(1,
				serverGroup{"sub", []string{"https://megaplay.buzz/stream/s-2/88/sub"}},
				serverGroup{"dub", []string{"https://megaplay.buzz/stream/s-2/88/dub"}}))
			return
		}
		if !serveMegaPlay(t, server, w, r) {
			t.Errorf("unexpected request: %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := NewClientWithBaseURL(&http.Client{Transport: hostTransport{target: server.URL}}, server.URL)
	defer client.Close()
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
	for _, test := range []struct{ mode, quality, language, video, subtitle string }{
		{"sub", "best", "ja", "index-f1", "https://subs.test/full.vtt"},
		{"dub", "worst", "en", "index-f3", ""},
	} {
		t.Run(test.mode, func(t *testing.T) {
			streams, err := client.Streams(t.Context(), Episode{ShowID: "show", Number: 1}, test.mode, test.quality)
			if err != nil || len(streams) != 1 {
				t.Fatalf("Streams() = %#v, %v", streams, err)
			}
			stream := streams[0]
			if stream.Subtitle != test.subtitle {
				t.Fatalf("subtitle = %q, want %q", stream.Subtitle, test.subtitle)
			}
			master := get(t, stream.URL)
			if !strings.Contains(master, `LANGUAGE="`+test.language+`"`) || strings.Count(master, "#EXT-X-MEDIA:") != 1 || strings.Contains(master, server.URL) {
				t.Fatalf("local master:\n%s", master)
			}
			for name, want := range map[string]string{"video.m3u8": "0.ts", "audio.m3u8": "a0.ts"} {
				if playlist := get(t, mustResolve(t, stream.URL, name)); !strings.Contains(playlist, "\n"+want+"\n") {
					t.Fatalf("%s:\n%s", name, playlist)
				}
			}
			if got := get(t, mustResolve(t, stream.URL, "0.ts")); got != test.video {
				t.Fatalf("video segment = %q, want %q", got, test.video)
			}
			if got := get(t, mustResolve(t, stream.URL, "a0.ts")); got != "audio-"+test.language {
				t.Fatalf("audio segment = %q, want audio-%s", got, test.language)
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

func TestMegaPlayForwardsServerChoice(t *testing.T) {
	var server *httptest.Server
	var serversMu sync.Mutex
	var servers []string
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stream/getSourcesNew" {
			serversMu.Lock()
			servers = append(servers, r.URL.Query().Get("s"))
			serversMu.Unlock()
		}
		if !serveMegaPlay(t, server, w, r) {
			t.Errorf("unexpected request: %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := NewClientWithBaseURL(&http.Client{Transport: hostTransport{target: server.URL}}, server.URL)
	defer client.Close()
	for _, embed := range []string{
		"https://megaplay.buzz/stream/s-2/5/sub?s=tcdn",
		"https://megaplay.buzz/stream/s-2/5/sub?s=bad%2Fvalue",
		"https://megaplay.buzz/stream/s-2/5/sub",
	} {
		target := embedTarget{url: embed, referer: server.URL + "/watch/show/ep-1", episode: 1, translation: "sub", quality: "best"}
		if _, err := client.resolveMegaPlay(t.Context(), target); err != nil {
			t.Fatalf("resolveMegaPlay(%s) error = %v", embed, err)
		}
	}
	serversMu.Lock()
	defer serversMu.Unlock()
	if !slices.Equal(servers, []string{"tcdn", "", ""}) {
		t.Fatalf("forwarded servers = %q", servers)
	}
}

func TestMatchTriesTheNextAliasAfterAnEmptySearch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/wp-json/v1/aniwaves/search/suggestions" {
			t.Errorf("unexpected request: %s", r.URL)
		}
		if r.URL.Query().Get("keyword") == "missing alias" {
			io.WriteString(w, `{"success":true,"html":"<div class=\"no-results\">No results</div>"}`)
			return
		}
		io.WriteString(w, `{"success":true,"html":"<a class=\"ak-search-row item\" href=\"/watch/found-show/ep-2\"><div class=\"ak-search-title name\">Found &amp; Show</div></a>"}`)
	}))
	defer server.Close()

	client := NewClientWithBaseURL(providertest.LocalClient(server), server.URL)
	got, err := client.Match(t.Context(), 456, []string{"missing alias", "Found & Show"}, "sub")
	if err != nil {
		t.Fatalf("Match() error = %v", err)
	}
	if got.ID != "found-show" || got.Name != "Found & Show" || got.AniListID != 456 {
		t.Fatalf("Match() = %+v", got)
	}
}

func TestMatchRejectsAmbiguousAndFailedSearches(t *testing.T) {
	for _, test := range []struct{ body, want string }{
		{`{"success":true,"html":"<a class=\"ak-search-row\" href=\"/watch/show-a/ep-1\"><div class=\"ak-search-title\">Show</div></a><a class=\"ak-search-row\" href=\"/watch/show-b\"><div class=\"ak-search-title\">Show</div></a>"}`, "ambiguous"},
		{`{"success":true,"html":"<a class=\"ak-search-row\" href=\"/watch/show-a/ep-1\"><div class=\"ak-search-title\">Show Season 2</div></a>"}`, "no conservative"},
		{`{"success":false}`, "search failed"},
		{`<html>maintenance</html>`, "decode response"},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, test.body)
		}))
		client := NewClientWithBaseURL(providertest.LocalClient(server), server.URL)
		_, err := client.Match(t.Context(), 1, []string{"Show"}, "sub")
		server.Close()
		if err == nil || !strings.Contains(err.Error(), test.want) {
			t.Fatalf("Match(%s) error = %v, want %q", test.body, err, test.want)
		}
	}
}

func TestParseEpisodeNumbersUsesOnlyTheShowsRoutes(t *testing.T) {
	page := `<a href="https://anineko.test/watch/magical%e2%98%85explorer/ep-2" class="ep-item" data-sub="1" data-dub="0">2</a>
		<a href='/watch/magical%E2%98%85explorer/ep-1' class="ep-item" data-sub="1" data-dub="1">1</a>
		<a href="/watch/magical%e2%98%85explorer/ep-1">Watch now</a>
		<a href="/watch/magical%e2%98%85explorer/ep-3">no availability flags</a>
		<a href="/watch/magical%e2%98%85explorer/ep-0">0</a>
		<a href="/watch/magical%e2%98%85explorer-2/ep-9">sequel</a>
		<a href="/watch/other/ep-12" class="ep-item" data-sub="1" data-dub="1">other show</a>
		<link href="/watch/magical%e2%98%85explorer/ep-4">`
	slug := slugFromWatchURL("https://anineko.test/watch/magical%e2%98%85explorer/ep-8")
	if slug != "magical★explorer" {
		t.Fatalf("slug = %q", slug)
	}
	for mode, want := range map[string][]int{"sub": {1, 2, 3}, "dub": {1, 3}} {
		got := parseEpisodeNumbers(page, slug, mode)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("parseEpisodeNumbers(%s) = %v, want %v", mode, got, want)
		}
	}
	client := NewClientWithBaseURL(nil, "https://anineko.test")
	if got := client.watchURL(slug, 8); got != "https://anineko.test/watch/magical%E2%98%85explorer/ep-8" {
		t.Fatalf("watchURL() = %q", got)
	}
}

func TestExtractServerGroups(t *testing.T) {
	page := episodePage(3,
		serverGroup{"sub", []string{"https://megaplay.buzz/stream/s-2/1/sub", "//en.embedz.net/watch?v=1", "https://megaplay.buzz/stream/s-2/1/sub", "file:///etc/passwd", "javascript:alert(1)"}},
		serverGroup{"raw", []string{"https://megaplay.buzz/stream/s-2/1/raw"}},
		serverGroup{"dub", []string{"https://megaplay.buzz/stream/s-2/1/dub"}},
	) + `<div class="type" data-type="dub"><li data-link-id="https://plain.test/embed"></li><li data-link-id="!!!"></li></div>`
	groups := extractServerGroups(page)
	want := map[string][]string{
		"sub": {"https://megaplay.buzz/stream/s-2/1/sub", "https://en.embedz.net/watch?v=1"},
		"dub": {"https://megaplay.buzz/stream/s-2/1/dub", "https://plain.test/embed"},
	}
	for kind, links := range want {
		if !slices.Equal(groups[kind], links) {
			t.Fatalf("groups[%s] = %q, want %q", kind, groups[kind], links)
		}
	}
	if number, ok := pageEpisodeNumber(page); !ok || number != 3 {
		t.Fatalf("pageEpisodeNumber() = %d, %t", number, ok)
	}
}

func TestResolveEmbedHostAcceptsOnlyObservedPlayers(t *testing.T) {
	for embed, host := range map[string]string{
		"https://megaplay.buzz/stream/s-2/1/sub":     "megaplay",
		"https://MegaPlay.Buzz/stream/s-2/1/sub":     "megaplay",
		"https://en.embedz.net/watch?v=8104":         "embedz",
		"https://megaplay.buzz.evil.test/stream":     "",
		"https://evilmegaplay.buzz/stream":           "",
		"https://notmegaplay.x/stream":               "",
		"https://megaplay.evil.test/stream":          "",
		"https://cdn.megaplay.buzz/stream":           "",
		"https://megaplay-1.buzz/stream":             "",
		"https://embedz.net/watch?v=1":               "",
		"https://fr.embedz.net/watch?v=1":            "",
		"https://en.embedz.net.evil.test/watch?v=1":  "",
		"http://megaplay.buzz/stream/s-2/1/sub":      "",
		"https://user@megaplay.buzz/stream/s-2/1/su": "",
		"https://megaplay.buzz:8443/stream/s-2/1/su": "",
		"https://unknown.test/x":                     "",
		"://bad":                                     "",
	} {
		if got := resolveEmbedHost(embed); got != host {
			t.Fatalf("resolveEmbedHost(%q) = %q, want %q", embed, got, host)
		}
	}
}

func TestStreamsRefuseMismatchedPagesAndTranslations(t *testing.T) {
	for _, test := range []struct {
		name, page, want string
	}{
		{"episode", episodePage(2, serverGroup{"sub", []string{"https://megaplay.buzz/stream/s-2/1/sub"}}), "does not confirm episode 1"},
		{"missing number", `<div class="type" data-type="sub"><li data-link-id="aHR0cHM6Ly9tZWdhcGxheS5idXp6L3N0cmVhbS9zLTIvMS9zdWI="></li></div>`, "does not confirm episode 1"},
		{"translation", episodePage(1, serverGroup{"dub", []string{"https://megaplay.buzz/stream/s-2/1/sub"}}), "does not match the requested translation"},
		{"empty", episodePage(1, serverGroup{"sub", []string{"https://megaplay.buzz/stream/s-2/1/sub"}}), "no AniNeko dub streams"},
		{"unsupported", episodePage(1, serverGroup{"dub", []string{"https://unknown.test/embed"}}), "no playable AniNeko streams for episode 1"},
		{"look-alike host", episodePage(1, serverGroup{"dub", []string{"https://megaplay.buzz.evil.test/stream/s-2/1/dub", "https://en.embedz.net.evil.test/watch?v=1"}}), "no playable AniNeko streams for episode 1"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/watch/show/ep-1" {
					t.Errorf("unexpected request: %s", r.URL)
				}
				io.WriteString(w, test.page)
			}))
			defer server.Close()
			client := NewClientWithBaseURL(&http.Client{Transport: hostTransport{target: server.URL}}, server.URL)
			defer client.Close()
			streams, err := client.Streams(t.Context(), Episode{ShowID: "show", Number: 1}, "dub", "best")
			if err == nil || len(streams) != 0 || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Streams() = %#v, %v; want %q", streams, err, test.want)
			}
			if client.proxy != nil {
				t.Fatal("refused stream started a proxy")
			}
		})
	}
}

func TestEmbedzStreamsUseTheValidatedMP4(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/watch/show/ep-3" {
			io.WriteString(w, episodePage(3, serverGroup{"sub", []string{"//en.embedz.net/watch?v=3"}}))
			return
		}
		if !serveEmbedz(t, w, r) {
			t.Errorf("unexpected request: %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	httpClient := &http.Client{Transport: hostTransport{target: server.URL}}
	client := NewClientWithBaseURL(httpClient, server.URL)
	defer client.Close()
	streams, err := client.Streams(t.Context(), Episode{ShowID: "show", Number: 3}, "sub", "best")
	if err != nil || len(streams) != 1 {
		t.Fatalf("Streams() = %#v, %v", streams, err)
	}
	stream := streams[0]
	if stream.URL != "https://player.test/videos/tok-3.mp4" || stream.Headers["Referer"] != "https://player.test/play/tok-3" || stream.Subtitle != "" || client.proxy != nil {
		t.Fatalf("stream = %#v", stream)
	}
	req, _ := http.NewRequest(http.MethodGet, stream.URL, nil)
	for key, value := range stream.Headers {
		req.Header.Set(key, value)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.HasSuffix(body, segmentPayload) {
		t.Fatalf("media body = %d bytes", len(body))
	}

	for _, test := range []struct{ embed, want string }{
		{"https://en.embedz.net/watch?v=4", "episode 4, not 3"},
		{"https://en.embedz.net/watch?v=html", "not an MP4"},
	} {
		_, err := client.resolveEmbedz(t.Context(), embedTarget{url: test.embed, referer: server.URL, episode: 3, translation: "sub"})
		if err == nil || !strings.Contains(err.Error(), test.want) {
			t.Fatalf("resolveEmbedz(%s) error = %v, want %q", test.embed, err, test.want)
		}
	}
}

func TestMegaPlayRefusesPageCipherOverrides(t *testing.T) {
	for _, name := range []string{"MegaPlayClientConfig", "MEGAPLAY_CLIENT_CONFIG"} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/stream/s-2/1/sub" {
					t.Errorf("unexpected request after cipher override: %s", r.URL)
				}
				fmt.Fprintf(w, `<script>window.%s={trustAesKey:"override"};</script><script src="/lib/newclient.min.js"></script><div id="megaplay-player" data-id="179970"></div>`, name)
			}))
			defer server.Close()
			client := NewClientWithBaseURL(&http.Client{Transport: hostTransport{target: server.URL}}, server.URL)
			defer client.Close()
			_, err := client.resolveMegaPlay(t.Context(), embedTarget{url: "https://megaplay.buzz/stream/s-2/1/sub", translation: "sub"})
			if err == nil || !strings.Contains(err.Error(), "configuration override") {
				t.Fatalf("ignored page cipher override: %v", err)
			}
		})
	}
}

// Entry bounds and relaying are covered by the megaplay package; this checks
// the client's ownership of its proxy.
func TestProxyCancellationAndClose(t *testing.T) {
	c := NewClient(nil)
	defer c.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	playlists := map[string]string{"stream.m3u8": "playlist"}
	if _, err := c.publish(ctx, playlists, nil, nil); !errors.Is(err, context.Canceled) || c.proxy != nil {
		t.Fatalf("cancelled publication created a proxy: %v", err)
	}
	winner, err := c.publish(t.Context(), playlists, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	proxy := c.proxy
	if _, err := c.publish(ctx, playlists, nil, nil); !errors.Is(err, context.Canceled) || c.proxy != proxy {
		t.Fatalf("cancelled publication replaced the winner's proxy: %v", err)
	}
	resp, err := http.Get(winner)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("winner status=%d", resp.StatusCode)
	}
	c.Close()
	if _, err := http.Get(winner); err == nil {
		t.Fatal("closed client kept serving its proxy")
	}
	if _, err := c.publish(t.Context(), playlists, nil, nil); err == nil {
		t.Fatal("closed client reopened the proxy")
	}
}

func TestClientSatisfiesProviderContract(t *testing.T) {
	var _ interface {
		Match(context.Context, int, []string, string) (Anime, error)
		Episodes(context.Context, Anime, string) ([]Episode, error)
		Streams(context.Context, Episode, string, string) ([]Stream, error)
	} = NewClient(nil)
}
