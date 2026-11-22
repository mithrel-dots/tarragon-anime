package megaplay

import (
	"fmt"
	"strings"
	"testing"

	"tarragon-anime/internal/provider/megaplay/megaplaytest"
)

func TestPlaylistRewritesKeysMapsAndRejectsUnsupportedMedia(t *testing.T) {
	playlist := "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"key.bin\"\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:6,\nsegment.jpg\n#EXT-X-ENDLIST\n"
	body, resources, err := rewriteMediaPlaylist("https://cdn.test/media/index.m3u8", playlist, "", nil, true)
	if err != nil || resources["0.key"] != "https://cdn.test/media/key.bin" || resources["1.mp4"] != "https://cdn.test/media/init.mp4" || resources["2.m4s"] != "https://cdn.test/media/segment.jpg" {
		t.Fatalf("rewritten resources: %v, %v", resources, err)
	}
	if !strings.Contains(body, `URI="0.key"`) || !strings.Contains(body, `URI="1.mp4"`) {
		t.Fatalf("missing URI attributes: %s", body)
	}
	for _, directive := range []string{
		`#EXT-X-PART:DURATION=1,URI="https://cdn.test/part.ts"`,
		`#EXT-X-KEY:METHOD=AES-128,X-URI="key.bin",URI="key.bin"`,
	} {
		withDirective := strings.Replace(playlist, "#EXTINF:", directive+"\n#EXTINF:", 1)
		if _, _, err := rewriteMediaPlaylist("https://cdn.test/index.m3u8", withDirective, "", nil, true); err == nil {
			t.Fatalf("exact playback accepted an unrelayed resource directive: %s", directive)
		}
	}
	for _, invalid := range []string{
		"<html>temporarily unavailable</html>",
		"#EXTM3U\n#EXTINF:5,\nseg.jpg\n", // Live playlists must not be frozen.
		"#EXTM3U\n#EXT-X-ENDLIST\n",
		"#EXTM3U\n#EXTINF:5,\n/segment/encrypted\n#EXT-X-ENDLIST\n",
		"#EXTM3U\n#EXTINF:5,\nfile:///etc/passwd\n#EXT-X-ENDLIST\n",
		"#EXTM3U\nseg.jpg\n#EXT-X-ENDLIST\n",
	} {
		if _, _, err := rewriteMediaPlaylist("https://cdn.test/index.m3u8", invalid, "", nil, false); err == nil {
			t.Fatalf("accepted invalid media: %q", invalid)
		}
	}
	if _, err := selectPlaylist("https://cdn.test/master.m3u8", "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aac\",URI=\"audio.m3u8\"", "best", "sub"); err == nil {
		t.Fatal("silently dropped a separate audio rendition")
	}
}

func TestChooseVariantUsesResolutionAndQuality(t *testing.T) {
	const master = "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=200,RESOLUTION=1920x1080\n1080.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=100,RESOLUTION=1280x720\n720.m3u8\n" +
		"#EXT-X-I-FRAME-STREAM-INF:BANDWIDTH=40,RESOLUTION=480x360,URI=\"iframes.m3u8\"\n"
	for quality, want := range map[string]string{"best": "1080", "": "1080", "1080p": "1080", "worst": "720", "720p": "720", "900": "720", "480p": "720"} {
		selected, err := selectPlaylist("https://cdn.test/path/master.m3u8", master, quality, "sub")
		if err != nil || selected.video != "https://cdn.test/path/"+want+".m3u8" || selected.audio != "" {
			t.Fatalf("%q variant = %+v, %v; want %s", quality, selected, err, want)
		}
	}
	if selected, err := selectPlaylist("https://cdn.test/index.m3u8", "#EXTM3U\n#EXTINF:4,\nseg.ts\n#EXT-X-ENDLIST\n", "best", "sub"); err != nil || selected != (playlistSelection{}) {
		t.Fatalf("media playlist selection = %+v, %v", selected, err)
	}
}

func TestSelectPlaylistAudioRenditions(t *testing.T) {
	const base = "https://cdn.test/anime/master.m3u8"
	media := func(lang, name, def, uri string) string {
		return fmt.Sprintf("#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aac\",NAME=%q,DEFAULT=%s,LANGUAGE=%q,URI=%q\n", name, def, lang, uri)
	}
	const variant = "#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360,CODECS=\"avc1.4d401f,mp4a.40.2\",AUDIO=\"aac\"\nvideo.m3u8\n"
	for _, test := range []struct {
		name, master, translation, audio string
	}{
		{"sub ignores dub default", media("en", "English", "YES", "en.m3u8") + media("ja", "Japanese", "NO", "ja.m3u8") + variant, "sub", "ja.m3u8"},
		{"dub", media("ja", "Japanese", "YES", "ja.m3u8") + media("en", "English", "NO", "en.m3u8") + variant, "dub", "en.m3u8"},
		{"donghua original audio", media("zh", "Chinese", "YES", "zh.m3u8") + media("en", "English", "NO", "en.m3u8") + variant, "sub", "zh.m3u8"},
		{"Japanese before Chinese", media("zh", "Chinese", "YES", "zh.m3u8") + media("ja", "Japanese", "NO", "ja.m3u8") + variant, "sub", "ja.m3u8"},
		{"ISO 639-2 and regions", media("jpn", "Track 1", "NO", "ja.m3u8") + media("eng-US", "Track 2", "NO", "en.m3u8") + variant, "dub", "en.m3u8"},
		{"name without language", "#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aac\",NAME=\"Japanese 2.0\",URI=\"ja.m3u8\"\n" + variant, "sub", "ja.m3u8"},
		{"prefers default duplicate", media("en", "English", "NO", "en-1.m3u8") + media("en", "English 5.1", "YES", "en-2.m3u8") + variant, "dub", "en-2.m3u8"},
		{"first duplicate", media("ja", "Japanese", "NO", "ja-1.m3u8") + media("ja", "Japanese", "NO", "ja-2.m3u8") + variant, "sub", "ja-1.m3u8"},
	} {
		t.Run(test.name, func(t *testing.T) {
			selected, err := selectPlaylist(base, "#EXTM3U\n"+test.master, "best", test.translation)
			if err != nil || selected.video != "https://cdn.test/anime/video.m3u8" || selected.audio != "https://cdn.test/anime/"+test.audio || selected.bandwidth != 800000 {
				t.Fatalf("selected %+v, %v", selected, err)
			}
		})
	}

	groups := "#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"hi\",LANGUAGE=\"ja\",URI=\"hi/ja.m3u8\"\n" +
		"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"lo\",LANGUAGE=\"ja\",URI=\"lo/ja.m3u8\"\n" +
		"#EXT-X-STREAM-INF:RESOLUTION=1920x1080,AUDIO=\"hi\"\n1080.m3u8\n#EXT-X-STREAM-INF:RESOLUTION=640x360,AUDIO=\"lo\"\n360.m3u8\n"
	if selected, err := selectPlaylist(base, "#EXTM3U\n"+groups, "worst", "sub"); err != nil || selected.audio != "https://cdn.test/anime/lo/ja.m3u8" || selected.video != "https://cdn.test/anime/360.m3u8" {
		t.Fatalf("variant audio group: %+v, %v", selected, err)
	}
	if selected, err := selectPlaylist(base, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1,RESOLUTION=640x360\nmuxed.m3u8\n", "best", "dub"); err != nil || selected.audio != "" || selected.video != "https://cdn.test/anime/muxed.m3u8" {
		t.Fatalf("muxed rendition: %+v, %v", selected, err)
	}

	for _, test := range []struct{ name, master, translation string }{
		{"sub without original audio", media("en", "English", "YES", "en.m3u8") + media("de", "German", "NO", "de.m3u8") + variant, "sub"},
		{"dub without English audio", media("ja", "Japanese", "YES", "ja.m3u8") + variant, "dub"},
		{"missing audio group", "#EXT-X-STREAM-INF:BANDWIDTH=1,AUDIO=\"aac\"\nvideo.m3u8\n", "sub"},
		{"muxed audio rendition", "#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aac\",LANGUAGE=\"ja\"\n" + variant, "sub"},
		{"subtitle rendition", media("ja", "Japanese", "YES", "ja.m3u8") + "#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID=\"subs\",LANGUAGE=\"en\",URI=\"en.m3u8\"\n" + variant, "sub"},
		{"subtitle group", media("ja", "Japanese", "YES", "ja.m3u8") + "#EXT-X-STREAM-INF:BANDWIDTH=1,AUDIO=\"aac\",SUBTITLES=\"subs\"\nvideo.m3u8\n", "sub"},
		{"unterminated attribute", "#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aac\",LANGUAGE=\"ja\",URI=\"ja.m3u8\n" + variant, "sub"},
		{"duplicate attribute", "#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aac\",LANGUAGE=\"en\",LANGUAGE=\"ja\",URI=\"ja.m3u8\"\n" + variant, "sub"},
		{"unsafe audio URI", media("ja", "Japanese", "YES", "file:///etc/passwd") + variant, "sub"},
		{"session key", "#EXT-X-SESSION-KEY:METHOD=AES-128,URI=\"key\"\n" + media("ja", "Japanese", "YES", "ja.m3u8") + variant, "sub"},
		{"audio without video", media("ja", "Japanese", "YES", "ja.m3u8"), "sub"},
		{"missing rendition URL", "#EXT-X-STREAM-INF:BANDWIDTH=1\n", "sub"},
		{"not a playlist", "<html>gateway</html>", "sub"},
	} {
		t.Run(test.name, func(t *testing.T) {
			master := "#EXTM3U\n" + test.master
			if strings.HasPrefix(test.master, "<") {
				master = test.master
			}
			if selected, err := selectPlaylist(base, master, "best", test.translation); err == nil {
				t.Fatalf("accepted unsupported master: %+v", selected)
			}
		})
	}
}

func TestPrepareServesSelectedVideoAndAudio(t *testing.T) {
	codec, err := ParseCipher(megaplaytest.ClientScript)
	if err != nil {
		t.Fatal(err)
	}
	const master = "#EXTM3U\n" +
		"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aac\",NAME=\"Japanese\",DEFAULT=YES,LANGUAGE=\"ja\",URI=\"audio/ja.m3u8\"\n" +
		"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aac\",NAME=\"English\",DEFAULT=NO,LANGUAGE=\"en\",URI=\"audio/en.m3u8\"\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=900,RESOLUTION=1280x720,AUDIO=\"aac\"\nvideo.m3u8\n"
	media := func(name string) string {
		token := megaplaytest.Encrypt(t, megaplaytest.Key, megaplaytest.IV, "https://seg.test/"+name+".jpg")
		return "#EXTM3U\n#EXTINF:4,\n/segment/" + token + "\n#EXTINF:4,\n" + name + "-plain.html\n#EXT-X-ENDLIST\n"
	}
	upstream := &fakeUpstream{bodies: map[string]string{
		"https://cdn.test/a/master.m3u8":   master,
		"https://cdn.test/a/video.m3u8":    media("video"),
		"https://cdn.test/a/audio/en.m3u8": media("en"),
	}}
	headers := map[string]string{"Referer": "https://megaplay.test/"}
	playlists, resources, err := Prepare(t.Context(), upstream.fetch, "https://cdn.test/a/master.m3u8", headers, "best", "dub", codec, false)
	if err != nil {
		t.Fatal(err)
	}
	want := "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"audio\",NAME=\"en\",LANGUAGE=\"en\",DEFAULT=YES,AUTOSELECT=YES,URI=\"audio.m3u8\"\n#EXT-X-STREAM-INF:BANDWIDTH=900,AUDIO=\"audio\"\nvideo.m3u8\n"
	if playlists["stream.m3u8"] != want || !strings.Contains(playlists["video.m3u8"], "\n0.ts\n") || !strings.Contains(playlists["audio.m3u8"], "\na0.ts\n") {
		t.Fatalf("playlists = %#v", playlists)
	}
	for name, url := range map[string]string{
		"0.ts": "https://seg.test/video.jpg", "1.ts": "https://cdn.test/a/video-plain.html",
		"a0.ts": "https://seg.test/en.jpg", "a1.ts": "https://cdn.test/a/audio/en-plain.html",
	} {
		if resources[name] != url {
			t.Fatalf("resources[%s] = %q, want %q", name, resources[name], url)
		}
	}
	for endpoint, sent := range upstream.headers {
		if sent["Referer"] != "https://megaplay.test/" {
			t.Fatalf("%s fetched without playback context: %v", endpoint, sent)
		}
	}

	// A muxed media playlist is served directly, and nil cipher refuses encrypted segments.
	upstream.bodies["https://cdn.test/b/index.m3u8"] = "#EXTM3U\n#EXTINF:4,\nseg.jpg\n#EXT-X-ENDLIST\n"
	playlists, resources, err = Prepare(t.Context(), upstream.fetch, "https://cdn.test/b/index.m3u8", nil, "best", "sub", nil, false)
	if err != nil || len(playlists) != 1 || resources["0.ts"] != "https://cdn.test/b/seg.jpg" {
		t.Fatalf("media playlist = %#v, %#v, %v", playlists, resources, err)
	}
	if _, _, err := Prepare(t.Context(), upstream.fetch, "https://cdn.test/a/video.m3u8", nil, "best", "sub", nil, false); err == nil {
		t.Fatal("prepared encrypted segments without a cipher")
	}
	if _, _, err := Prepare(t.Context(), upstream.fetch, "https://cdn.test/a/master.m3u8", headers, "best", "sub", codec, false); err == nil {
		t.Fatal("prepared a missing Japanese audio playlist")
	}
}
