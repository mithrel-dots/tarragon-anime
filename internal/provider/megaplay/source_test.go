package megaplay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"tarragon-anime/internal/provider/megaplay/megaplaytest"
)

// fakeUpstream serves fixed bodies by URL and records the request headers.
type fakeUpstream struct {
	bodies  map[string]string
	headers map[string]map[string]string
}

func (f *fakeUpstream) fetch(_ context.Context, endpoint string, headers map[string]string) ([]byte, string, error) {
	if f.headers == nil {
		f.headers = map[string]map[string]string{}
	}
	f.headers[endpoint] = headers
	body, ok := f.bodies[endpoint]
	if !ok {
		return nil, "", fmt.Errorf("HTTP status 404 for %s", endpoint)
	}
	return []byte(body), endpoint, nil
}

func playerPage(id string) string {
	return fmt.Sprintf(`<script src="https://megaplay.test/lib/newclient.min.js?v=1"></script>
		<div class="fix-area" id="megaplay-player"
			data-id="%s"
			data-realid="2142"
			data-mediaid="1774">`, id)
}

func sourceResponse(t *testing.T, file string, tracks ...Track) string {
	t.Helper()
	plain, _ := json.Marshal(map[string]string{"file": file})
	body, _ := json.Marshal(map[string]any{"enc": megaplaytest.Encrypt(t, megaplaytest.Key, megaplaytest.IV, string(plain)), "tracks": tracks, "server": 4})
	return string(body)
}

func TestResolveSourceFollowsThePlayer(t *testing.T) {
	const embed = "https://megaplay.test/stream/s-2/2142/sub?s=tcdn"
	upstream := &fakeUpstream{bodies: map[string]string{
		"https://megaplay.test/lib/newclient.min.js?v=1": megaplaytest.ClientScript,
		"https://megaplay.test/stream/getSourcesNew?id=36396&s=tcdn": sourceResponse(t, "/anime/x/master.m3u8",
			Track{File: "https://subs.test/thumbnails.vtt", Kind: "thumbnails"},
			Track{File: "https://subs.test/signs.vtt", Label: "English (Signs & Songs)", Kind: "captions", Default: true},
			Track{File: "https://subs.test/full.vtt", Label: "English (English 5.1 [Group])", Kind: "captions"}),
	}}
	source, err := ResolveSource(t.Context(), upstream.fetch, []byte(playerPage("36396")), embed, "sub", "fixture-agent")
	if err != nil {
		t.Fatal(err)
	}
	if source.URL != "https://megaplay.test/anime/x/master.m3u8" || source.Subtitle != "https://subs.test/full.vtt" || source.Cipher == nil {
		t.Fatalf("source = %+v", source)
	}
	if source.Headers["Referer"] != "https://megaplay.test/" || source.Headers["User-Agent"] != "fixture-agent" {
		t.Fatalf("playback headers = %v", source.Headers)
	}
	request := upstream.headers["https://megaplay.test/stream/getSourcesNew?id=36396&s=tcdn"]
	if request["Referer"] != embed || request["X-Requested-With"] != "XMLHttpRequest" {
		t.Fatalf("source request headers = %v", request)
	}

	// Dub needs no subtitle, and an unusual server choice is not forwarded.
	upstream.bodies["https://megaplay.test/stream/getSourcesNew?id=36382"] = sourceResponse(t, "https://cdn.test/dub/master.m3u8")
	source, err = ResolveSource(t.Context(), upstream.fetch, []byte(playerPage("36382")), "https://megaplay.test/stream/s-2/2142/dub?s=bad/value", "dub", "fixture-agent")
	if err != nil || source.URL != "https://cdn.test/dub/master.m3u8" || source.Subtitle != "" {
		t.Fatalf("dub source = %+v, %v", source, err)
	}
}

func TestResolveSourceRefusesUnfamiliarPlayersAndSources(t *testing.T) {
	const embed = "https://megaplay.test/stream/s-2/1/sub"
	const script = "https://megaplay.test/lib/newclient.min.js?v=1"
	const endpoint = "https://megaplay.test/stream/getSourcesNew?id=7"
	for _, test := range []struct {
		name, page, source, want string
	}{
		{"no player", `<script src="/lib/newclient.min.js"></script>`, "", "unsupported MegaPlay player page"},
		{"no client", `<div id="megaplay-player" data-id="7">`, "", "unsupported MegaPlay player page"},
		{"override", `<script>window.MegaPlayClientConfig={}</script>` + playerPage("7"), "", "configuration override"},
		{"unavailable source", playerPage("7"), "", "HTTP status 404"},
		{"invalid source", playerPage("7"), `{"enc":"not+base64"}`, "invalid MegaPlay encrypted URL"},
		{"invalid file", playerPage("7"), `{"enc":"` + megaplaytest.Encrypt(t, megaplaytest.Key, megaplaytest.IV, "not json") + `"}`, "invalid decrypted MegaPlay source"},
		{"unsafe file", playerPage("7"), sourceResponse(t, "file:///etc/passwd", Track{File: "https://subs.test/en.vtt", Label: "English", Kind: "captions"}), "unsupported MegaPlay resource URL"},
		{"no full subtitle", playerPage("7"), sourceResponse(t, "/master.m3u8", Track{File: "https://subs.test/forced.vtt", Label: "English (Forced)", Kind: "captions"}), "no full English subtitle track"},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &fakeUpstream{bodies: map[string]string{script: megaplaytest.ClientScript}}
			if test.source != "" {
				upstream.bodies[endpoint] = test.source
			}
			_, err := ResolveSource(t.Context(), upstream.fetch, []byte(test.page), embed, "sub", "agent")
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("ResolveSource() error = %v, want %q", err, test.want)
			}
			if test.name == "override" && len(upstream.headers) != 0 {
				t.Fatal("fetched the client script despite a cipher override")
			}
		})
	}
	failing := func(context.Context, string, map[string]string) ([]byte, string, error) {
		return nil, "", errors.New("upstream down")
	}
	if _, err := ResolveSource(t.Context(), failing, []byte(playerPage("7")), embed, "sub", "agent"); err == nil || err.Error() != "upstream down" {
		t.Fatalf("client script failure = %v", err)
	}
}

func TestFullEnglishSubtitle(t *testing.T) {
	track := func(file, label string, def bool) Track {
		return Track{File: file, Label: label, Kind: "captions", Default: def}
	}
	for _, test := range []struct {
		name   string
		tracks []Track
		want   string
	}{
		{"bare English", []Track{track("full.vtt", "English", false)}, "full.vtt"},
		{"bare English beats titled default", []Track{track("titled.vtt", "English (Full [Group])", true), track("bare.vtt", "english", false)}, "bare.vtt"},
		{"default full track", []Track{track("stereo.vtt", "English (English 2.0 [Group])", false), track("surround.vtt", "English (English 5.1 [Group])", true)}, "surround.vtt"},
		{"first full track", []Track{track("signs.vtt", "English (Signs & Songs)", true), track("first.vtt", "English (English 5.1)", false), track("second.vtt", "English (English 2.0)", false)}, "first.vtt"},
		{"partial tracks only", []Track{
			track("signs.vtt", "English (English Signs & Songs 5.1 [Group])", true),
			track("songs.vtt", "English (Songs)", false),
			track("forced.vtt", "English (Forced)", false),
			track("dub.vtt", "English (English Dubtitles [Group])", false),
			track("german.vtt", "German (German [Group])", false),
			track("other.vtt", "Englishish", false),
			{File: "thumbs.vtt", Label: "English", Kind: "thumbnails"},
			{Label: "English", Kind: "captions"},
		}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, ok := FullEnglishSubtitle(test.tracks)
			if got != test.want || ok != (test.want != "") {
				t.Fatalf("FullEnglishSubtitle() = %q, %t; want %q", got, ok, test.want)
			}
		})
	}
}

func TestResourceURLRefusesNonHTTPReferences(t *testing.T) {
	for reference, want := range map[string]string{
		"/a/b.m3u8":                   "https://megaplay.test/a/b.m3u8",
		"//cdn.test/c.vtt":            "https://cdn.test/c.vtt",
		"http://cdn.test/plain.m3u8":  "http://cdn.test/plain.m3u8",
		"file:///etc/passwd":          "",
		"https://user:pass@cdn.test/": "",
		"javascript:alert(1)":         "",
		"":                            "",
		"https://cdn.test/a\nb":       "",
	} {
		got, err := ResourceURL("https://megaplay.test/stream/s-2/1/sub", reference)
		if got != want || (err == nil) != (want != "") {
			t.Fatalf("ResourceURL(%q) = %q, %v; want %q", reference, got, err, want)
		}
	}
}
