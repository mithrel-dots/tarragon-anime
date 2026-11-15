package anineko

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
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
	"testing"
	"time"
)

const megaPlayScript = `old="stream/getSources"; next="stream/getSourcesNew"; mode="AES-CBC";
	key=String(e.pick(["trustAesKey","TRUST_AES_KEY"],"fixture-key"));
	iv=String(e.pick(["trustAesIv","TRUST_AES_IV"],"0123456789abcdef"));
	noise=new TextEncoder().encode(String(t));`

var segmentPayload = bytes.Repeat([]byte{0x47}, 188*2)

func fixtureCipher() *sourceCipher {
	var codec sourceCipher
	copy(codec.key[:], "fixture-key")
	copy(codec.iv[:], "0123456789abcdef")
	return &codec
}

func encryptFixture(t *testing.T, codec *sourceCipher, value string) string {
	t.Helper()
	block, err := aes.NewCipher(codec.key[:])
	if err != nil {
		t.Fatal(err)
	}
	padding := aes.BlockSize - len(value)%aes.BlockSize
	body := append([]byte(value), bytes.Repeat([]byte{byte(padding)}, padding)...)
	cipher.NewCBCEncrypter(block, codec.iv[:]).CryptBlocks(body, body)
	return base64.RawURLEncoding.EncodeToString(body)
}

// hostTransport sends every *.test host to the fixture server while keeping
// the original URL as the response's request, as a real redirect chain would.
type hostTransport struct {
	target string
}

func (h hostTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if !strings.HasSuffix(request.URL.Hostname(), ".test") {
		return http.DefaultTransport.RoundTrip(request)
	}
	target, err := url.Parse(h.target)
	if err != nil {
		return nil, err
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

// serveMegaPlay answers a minimal current MegaPlay player. The file id is the
// route id followed by 1 for sub or 2 for dub; only sub has captions.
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
		io.WriteString(w, megaPlayScript)
	case r.URL.Path == "/stream/getSourcesNew":
		id := r.URL.Query().Get("id")
		if r.Header.Get("X-Requested-With") != "XMLHttpRequest" || !strings.HasPrefix(r.Header.Get("Referer"), "https://megaplay.test/") {
			t.Errorf("source request lacks player context: %v", r.Header)
		}
		file, _ := json.Marshal(map[string]string{"file": server.URL + "/media/" + id + "/master.m3u8"})
		var tracks []map[string]string
		if strings.HasSuffix(id, "1") {
			tracks = append(tracks,
				map[string]string{"file": "https://subs.test/thumbnails.vtt", "kind": "thumbnails"},
				map[string]string{"file": "https://subs.test/" + id + ".vtt", "label": "English", "kind": "captions"})
		}
		json.NewEncoder(w).Encode(map[string]any{"enc": encryptFixture(t, fixtureCipher(), string(file)), "tracks": tracks, "server": r.URL.Query().Get("s")})
	case strings.HasPrefix(r.URL.Path, "/media/") && strings.HasSuffix(r.URL.Path, "/master.m3u8"):
		io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2,RESOLUTION=1920x1080\n1080.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1,RESOLUTION=1280x720\n720.m3u8\n#EXT-X-I-FRAME-STREAM-INF:BANDWIDTH=1,URI=\"iframes.m3u8\"\n")
	case strings.HasPrefix(r.URL.Path, "/media/") && strings.HasSuffix(r.URL.Path, "0.m3u8"):
		// Test the encrypted segment form as well as the plaintext form.
		token := encryptFixture(t, fixtureCipher(), server.URL+"/segment.jpg?rendition="+url.QueryEscape(r.URL.Path))
		fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:10,\n/segment/%s\n#EXTINF:10,\n%s/segment.html\n#EXT-X-ENDLIST\n", token, server.URL)
	case r.URL.Path == "/segment.jpg", r.URL.Path == "/segment.html":
		if r.Header.Get("Referer") != "https://megaplay.test/" || r.Header.Get("User-Agent") != userAgent {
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
		fmt.Fprintf(w, `<html><title>Test Show Episode %s</title><head><link rel="canonical" href="https://embedz.test/test-show-episode-%s" /></head>
			<body><div class="pembed"><iframe src="https://embedz.test/play/tok-%s" frameborder="0" allowfullscreen></iframe></div></body></html>`, v, v, v)
	case strings.HasPrefix(r.URL.Path, "/play/"):
		if !strings.Contains(r.Header.Get("Referer"), "embedz.test/watch?v=") {
			t.Errorf("Embedz player Referer = %q", r.Header.Get("Referer"))
		}
		token := strings.TrimPrefix(r.URL.Path, "/play/")
		fmt.Fprintf(w, `<div id="player-wrap"><video id="player" playsinline><source src="https://embedz.test/stream/%s" type="video/mp4"></video></div>`, token)
	case strings.HasPrefix(r.URL.Path, "/stream/"):
		token := strings.TrimPrefix(r.URL.Path, "/stream/")
		if r.Header.Get("Referer") != "https://embedz.test/play/"+token {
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
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("User-Agent"); got != userAgent {
			t.Errorf("User-Agent = %q, want %q", got, userAgent)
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
				serverGroup{"sub", []string{"https://megaplay.test/stream/s-2/77/sub", "//megaplay.test/stream/s-2/77/sub?s=tcdn"}},
				serverGroup{"dub", []string{"https://megaplay.test/stream/s-2/77/dub"}}))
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
			if stream.Source != "source-1" || stream.Subtitle != test.subtitle || stream.Headers["Referer"] != "https://megaplay.test/" {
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
			segment, _ := resourceURL(stream.URL, "0.ts")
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
			token := strings.Split(strings.TrimPrefix(stream.URL, client.proxy.baseURL+"/"), "/")[0]
			client.proxy.mu.RLock()
			defer client.proxy.mu.RUnlock()
			if got := client.proxy.entries[token].resources["0.ts"]; !strings.Contains(got, url.QueryEscape(test.rendition)) {
				t.Fatalf("selected segment %q, want rendition %s", got, test.rendition)
			}
		})
	}
}

func TestMegaPlayForwardsServerChoice(t *testing.T) {
	var server *httptest.Server
	var servers []string
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stream/getSourcesNew" {
			servers = append(servers, r.URL.Query().Get("s"))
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
		"https://megaplay.test/stream/s-2/5/sub?s=tcdn",
		"https://megaplay.test/stream/s-2/5/sub?s=bad%2Fvalue",
		"https://megaplay.test/stream/s-2/5/sub",
	} {
		target := embedTarget{url: embed, referer: server.URL + "/watch/show/ep-1", episode: 1, translation: "sub", quality: "best"}
		if _, err := client.resolveMegaPlay(t.Context(), target); err != nil {
			t.Fatalf("resolveMegaPlay(%s) error = %v", embed, err)
		}
	}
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

	client := NewClientWithBaseURL(server.Client(), server.URL)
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
		client := NewClientWithBaseURL(server.Client(), server.URL)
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
		serverGroup{"sub", []string{"https://megaplay.test/stream/s-2/1/sub", "//en.embedz.test/watch?v=1", "https://megaplay.test/stream/s-2/1/sub", "file:///etc/passwd", "javascript:alert(1)"}},
		serverGroup{"raw", []string{"https://megaplay.test/stream/s-2/1/raw"}},
		serverGroup{"dub", []string{"https://megaplay.test/stream/s-2/1/dub"}},
	) + `<div class="type" data-type="dub"><li data-link-id="https://plain.test/embed"></li><li data-link-id="!!!"></li></div>`
	groups := extractServerGroups(page)
	want := map[string][]string{
		"sub": {"https://megaplay.test/stream/s-2/1/sub", "https://en.embedz.test/watch?v=1"},
		"dub": {"https://megaplay.test/stream/s-2/1/dub", "https://plain.test/embed"},
	}
	for kind, links := range want {
		if !slices.Equal(groups[kind], links) {
			t.Fatalf("groups[%s] = %q, want %q", kind, groups[kind], links)
		}
	}
	if number, ok := pageEpisodeNumber(page); !ok || number != 3 {
		t.Fatalf("pageEpisodeNumber() = %d, %t", number, ok)
	}
	for embed, host := range map[string]string{
		"https://megaplay.buzz/stream/s-2/1/sub": "megaplay",
		"https://en.embedz.net/watch?v=8104":     "embedz",
		"https://unknown.test/x":                 "",
		"://bad":                                 "",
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
		{"episode", episodePage(2, serverGroup{"sub", []string{"https://megaplay.test/stream/s-2/1/sub"}}), "does not confirm episode 1"},
		{"missing number", `<div class="type" data-type="sub"><li data-link-id="aHR0cHM6Ly9tZWdhcGxheS50ZXN0L3N0cmVhbS9zLTIvMS9zdWI="></li></div>`, "does not confirm episode 1"},
		{"translation", episodePage(1, serverGroup{"dub", []string{"https://megaplay.test/stream/s-2/1/sub"}}), "does not match the requested translation"},
		{"empty", episodePage(1, serverGroup{"sub", []string{"https://megaplay.test/stream/s-2/1/sub"}}), "no AniNeko dub streams"},
		{"unsupported", episodePage(1, serverGroup{"dub", []string{"https://unknown.test/embed"}}), "no playable AniNeko streams for episode 1"},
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
			io.WriteString(w, episodePage(3, serverGroup{"sub", []string{"//en.embedz.test/watch?v=3"}}))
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
	if stream.URL != "https://embedz.test/videos/tok-3.mp4" || stream.Headers["Referer"] != "https://embedz.test/play/tok-3" || stream.Subtitle != "" || client.proxy != nil {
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
		{"https://embedz.test/watch?v=4", "episode 4, not 3"},
		{"https://embedz.test/watch?v=html", "not an MP4"},
	} {
		_, err := client.resolveEmbedz(t.Context(), embedTarget{url: test.embed, referer: server.URL, episode: 3, translation: "sub"})
		if err == nil || !strings.Contains(err.Error(), test.want) {
			t.Fatalf("resolveEmbedz(%s) error = %v, want %q", test.embed, err, test.want)
		}
	}
}

func TestSourceCipherRejectsDriftAndMalformedTokens(t *testing.T) {
	for _, script := range []string{"", `"AES-CBC"; x.encode("key"); x.encode("short")`, `"AES-CBC"; x.encode("key"); x.encode("0123456789abcdef"); x.encode("extra")`} {
		if _, err := parseSourceCipher(script); err == nil {
			t.Fatalf("accepted unsupported cipher: %s", script)
		}
	}
	codec, err := parseSourceCipher(`"AES-CBC"; x.encode("rotated-key"); x.encode("0123456789abcdef")`)
	if err != nil {
		t.Fatal(err)
	}
	if codec.sourcesPath != "/stream/getSources" {
		t.Fatalf("legacy source endpoint = %s", codec.sourcesPath)
	}
	for _, token := range []string{"", "not+base64", "YQ", strings.Repeat("A", 22)} {
		if _, err := codec.decrypt(token); err == nil {
			t.Fatalf("accepted malformed token %q", token)
		}
	}
	plain, err := codec.decrypt(encryptFixture(t, codec, "https://cdn.test/rotated.m3u8"))
	if err != nil || string(plain) != "https://cdn.test/rotated.m3u8" {
		t.Fatalf("rotated cipher: %q, %v", plain, err)
	}
	var missing *sourceCipher
	if _, err := missing.decrypt("token"); err == nil {
		t.Fatal("decrypted without a cipher")
	}
}

func TestCurrentSourceCipherRotatesAndRejectsAmbiguousDefaults(t *testing.T) {
	codec, err := parseSourceCipher(megaPlayScript)
	if err != nil {
		t.Fatal(err)
	}
	if codec.sourcesPath != "/stream/getSourcesNew" || codec.key != fixtureCipher().key || codec.iv != fixtureCipher().iv {
		t.Fatalf("current cipher = %+v", codec)
	}
	for _, invalid := range []string{
		strings.ReplaceAll(megaPlayScript, "AES-CBC", "AES-GCM"),
		strings.ReplaceAll(megaPlayScript, "trustAesKey", "unrecognizedKey"),
		strings.ReplaceAll(megaPlayScript, "trustAesIv", "unrecognizedIV"),
		strings.ReplaceAll(megaPlayScript, "0123456789abcdef", "short"),
		strings.ReplaceAll(megaPlayScript, "fixture-key", strings.Repeat("a", 33)),
		megaPlayScript + `other=e.pick(["trustAesKey","TRUST_AES_KEY"],"ambiguous");`,
		megaPlayScript + `other=e.pick(["trustAesIv","TRUST_AES_IV"],"fedcba9876543210");`,
	} {
		if _, err := parseSourceCipher(invalid); err == nil {
			t.Fatalf("accepted unsupported named cipher: %s", invalid)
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
			_, err := client.resolveMegaPlay(t.Context(), embedTarget{url: "https://megaplay.test/stream/s-2/1/sub", translation: "sub"})
			if err == nil || !strings.Contains(err.Error(), "configuration override") {
				t.Fatalf("ignored page cipher override: %v", err)
			}
		})
	}
}

func TestPlaylistRewritesKeysMapsAndRejectsUnsupportedMedia(t *testing.T) {
	playlist := "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"key.bin\"\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:6,\nsegment.jpg\n#EXT-X-ENDLIST\n"
	body, resources, err := rewriteMediaPlaylist("https://cdn.test/media/index.m3u8", playlist, nil)
	if err != nil || resources["0.key"] != "https://cdn.test/media/key.bin" || resources["1.mp4"] != "https://cdn.test/media/init.mp4" || resources["2.m4s"] != "https://cdn.test/media/segment.jpg" {
		t.Fatalf("rewritten resources: %v, %v", resources, err)
	}
	if !strings.Contains(body, `URI="0.key"`) || !strings.Contains(body, `URI="1.mp4"`) {
		t.Fatalf("missing URI attributes: %s", body)
	}
	for _, invalid := range []string{
		"<html>temporarily unavailable</html>",
		"#EXTM3U\n#EXTINF:5,\nseg.jpg\n", // Live playlists must not be frozen.
		"#EXTM3U\n#EXT-X-ENDLIST\n",
		"#EXTM3U\n#EXTINF:5,\n/segment/encrypted\n#EXT-X-ENDLIST\n",
		"#EXTM3U\n#EXTINF:5,\nfile:///etc/passwd\n#EXT-X-ENDLIST\n",
		"#EXTM3U\nseg.jpg\n#EXT-X-ENDLIST\n",
	} {
		if _, _, err := rewriteMediaPlaylist("https://cdn.test/index.m3u8", invalid, nil); err == nil {
			t.Fatalf("accepted invalid media: %q", invalid)
		}
	}
	for _, invalid := range []string{
		"<html>gateway</html>",
		"#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,URI=\"audio.m3u8\"\n#EXT-X-STREAM-INF:RESOLUTION=1280x720\nvideo.m3u8\n",
		"#EXTM3U\n#EXT-X-STREAM-INF:RESOLUTION=1280x720\n#EXT-X-ENDLIST\n",
		"#EXTM3U\n#EXT-X-STREAM-INF:RESOLUTION=1280x720\nfile:///etc/passwd\n",
	} {
		if _, err := selectPlaylist("https://cdn.test/master.m3u8", invalid, "best"); err == nil {
			t.Fatalf("accepted invalid master: %q", invalid)
		}
	}
	if selected, err := selectPlaylist("https://cdn.test/master.m3u8", playlist, "best"); err != nil || selected != "" {
		t.Fatalf("media playlist selection = %q, %v", selected, err)
	}
}

func TestChooseVariantUsesResolutionAndQuality(t *testing.T) {
	variants := parseVariants("https://cdn.test/path/master.m3u8", "#EXTM3U\r\n#EXT-X-STREAM-INF:BANDWIDTH=100,RESOLUTION=1280x720\r\n720.m3u8\r\n#EXT-X-STREAM-INF:BANDWIDTH=200,NAME=\"1080p\"\r\n1080.m3u8\r\n")
	if got := chooseVariant(variants, "best").URL; got != "https://cdn.test/path/1080.m3u8" {
		t.Fatalf("best variant = %q", got)
	}
	if got := chooseVariant(variants, "worst").URL; !strings.HasSuffix(got, "/720.m3u8") {
		t.Fatalf("worst variant = %q", got)
	}
	for _, quality := range []string{"720p", "900", "480p"} {
		if got := chooseVariant(variants, quality).URL; !strings.HasSuffix(got, "/720.m3u8") {
			t.Fatalf("%s variant = %q, want 720p", quality, got)
		}
	}
}

func TestProxyBoundsCancellationAndClose(t *testing.T) {
	c := NewClient(nil)
	defer c.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.publish(ctx, "playlist", nil, nil); !errors.Is(err, context.Canceled) || c.proxy != nil {
		t.Fatalf("cancelled publication created a proxy: %v", err)
	}
	var first, last string
	for i := 0; i <= maxProxyEntries; i++ {
		var err error
		last, err = c.publish(t.Context(), "playlist", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = last
		}
	}
	for _, test := range []struct {
		method, url string
		status      int
	}{
		{http.MethodGet, first, http.StatusNotFound},
		{http.MethodGet, last, http.StatusOK},
		{http.MethodGet, strings.TrimSuffix(last, "stream.m3u8") + "unknown.ts", http.StatusNotFound},
		{http.MethodPost, last, http.StatusMethodNotAllowed},
	} {
		resp, err := http.DefaultClient.Do(must(http.NewRequest(test.method, test.url, nil)))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != test.status {
			t.Fatalf("%s %s status=%d want=%d", test.method, test.url, resp.StatusCode, test.status)
		}
	}
	c.Close()
	if _, err := c.publish(t.Context(), "playlist", nil, nil); err == nil {
		t.Fatal("closed client reopened the proxy")
	}
}

func must[T any](value T, err error) T {
	if err != nil {
		panic(err)
	}
	return value
}

func TestClientSatisfiesProviderContract(t *testing.T) {
	var _ interface {
		Match(context.Context, int, []string, string) (Anime, error)
		Episodes(context.Context, Anime, string) ([]Episode, error)
		Streams(context.Context, Episode, string, string) ([]Stream, error)
	} = NewClient(nil)
}
