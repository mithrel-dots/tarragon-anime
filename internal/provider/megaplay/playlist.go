package megaplay

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var (
	resolutionRE   = regexp.MustCompile(`^\d+x(\d+)$`)
	uriRE          = regexp.MustCompile(`\bURI="([^"]+)"`)
	resourceAttrRE = regexp.MustCompile(`(?i)\b(?:URI|X-ASSET-LIST)\s*=`)
)

type rendition struct {
	height    int
	bandwidth int
	url       string
	audio     string // GROUP-ID of the rendition's separate audio tracks.
}

type audioRendition struct {
	code, url string
	isDefault bool
}

// playlistSelection names the media playlists to normalize. An empty video URL
// means the fetched body is already a media playlist; an empty audio URL means
// the selected video rendition carries its own audio.
type playlistSelection struct {
	video, audio, language string
	bandwidth              int
}

// Prepare selects the requested rendition of a master playlist and normalizes
// the media playlists for the loopback proxy. playlists always holds the entry
// point, stream.m3u8; resources maps local names to upstream media URLs. A nil
// cipher refuses encrypted segment URLs. Exact playlists refuse resource
// directives they cannot rewrite to the relay.
func Prepare(ctx context.Context, fetch Fetch, master string, headers map[string]string, quality, translation string, codec *Cipher, exact bool) (playlists, resources map[string]string, err error) {
	body, base, err := fetch(ctx, master, headers)
	if err != nil {
		return nil, nil, err
	}
	selected, err := selectPlaylist(base, string(body), quality, translation)
	if err != nil {
		return nil, nil, err
	}
	if selected.video != "" {
		body, base, err = fetch(ctx, selected.video, headers)
		if err != nil {
			return nil, nil, err
		}
	}
	playlist, resources, err := rewriteMediaPlaylist(base, string(body), "", codec, exact)
	if err != nil {
		return nil, nil, err
	}
	playlists = map[string]string{"stream.m3u8": playlist}
	if selected.audio != "" {
		body, base, err = fetch(ctx, selected.audio, headers)
		if err != nil {
			return nil, nil, err
		}
		audio, audioResources, err := rewriteMediaPlaylist(base, string(body), "a", codec, exact)
		if err != nil {
			return nil, nil, err
		}
		maps.Copy(resources, audioResources)
		playlists = map[string]string{"stream.m3u8": selected.localMaster(), "video.m3u8": playlist, "audio.m3u8": audio}
	}
	return playlists, resources, nil
}

// Select a rendition, preserving the user's quality preference. Releases with
// several dubs list each language as a separate audio rendition; choose the
// one for the requested translation, rather than silently dropping the audio
// by handing over a video-only playlist.
func selectPlaylist(base, body, quality, translation string) (playlistSelection, error) {
	if !strings.HasPrefix(strings.TrimSpace(body), "#EXTM3U") {
		return playlistSelection{}, errors.New("MegaPlay response is not an HLS playlist")
	}
	unsupported := errors.New("MegaPlay playlist uses unsupported alternate tracks or session parameters")
	var variants []rendition
	audio := map[string][]audioRendition{}
	var pending *rendition
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "#EXT-X-SESSION-KEY:"), strings.HasPrefix(line, "#EXT-X-DEFINE:"):
			return playlistSelection{}, unsupported
		case strings.HasPrefix(line, "#EXT-X-MEDIA:"):
			attrs, err := parseAttributes(strings.TrimPrefix(line, "#EXT-X-MEDIA:"))
			if err != nil {
				return playlistSelection{}, err
			}
			// Audio muxed into a video rendition can't be told apart from the
			// selected track, so every audio rendition must be separate.
			if attrs["TYPE"] != "AUDIO" || attrs["GROUP-ID"] == "" || attrs["URI"] == "" {
				return playlistSelection{}, unsupported
			}
			track := audioRendition{code: audioCode(attrs["LANGUAGE"], attrs["NAME"]), isDefault: attrs["DEFAULT"] == "YES"}
			if track.url, err = ResourceURL(base, attrs["URI"]); err != nil {
				return playlistSelection{}, err
			}
			audio[attrs["GROUP-ID"]] = append(audio[attrs["GROUP-ID"]], track)
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			attrs, err := parseAttributes(strings.TrimPrefix(line, "#EXT-X-STREAM-INF:"))
			if err != nil {
				return playlistSelection{}, err
			}
			if attrs["VIDEO"] != "" || attrs["SUBTITLES"] != "" {
				return playlistSelection{}, unsupported
			}
			pending = &rendition{audio: attrs["AUDIO"]}
			if match := resolutionRE.FindStringSubmatch(attrs["RESOLUTION"]); match != nil {
				pending.height, _ = strconv.Atoi(match[1])
			}
			pending.bandwidth, _ = strconv.Atoi(attrs["BANDWIDTH"])
		case pending != nil && line != "" && !strings.HasPrefix(line, "#"):
			resolved, err := ResourceURL(base, line)
			if err != nil {
				return playlistSelection{}, err
			}
			pending.url = resolved
			variants = append(variants, *pending)
			pending = nil
		}
	}
	if pending != nil {
		return playlistSelection{}, errors.New("MegaPlay master has a missing rendition URL")
	}
	if len(variants) == 0 {
		if len(audio) > 0 {
			return playlistSelection{}, errors.New("MegaPlay master has audio tracks but no video rendition")
		}
		return playlistSelection{}, nil // Already a media playlist.
	}
	variant := chooseVariant(variants, quality)
	selected := playlistSelection{video: variant.url, bandwidth: variant.bandwidth}
	if variant.audio == "" {
		return selected, nil
	}
	track, err := chooseAudio(audio[variant.audio], translation)
	if err != nil {
		return playlistSelection{}, err
	}
	selected.audio, selected.language = track.url, track.code
	return selected, nil
}

func chooseVariant(variants []rendition, quality string) rendition {
	sort.SliceStable(variants, func(i, j int) bool { return variants[i].height > variants[j].height })
	quality = strings.ToLower(strings.TrimSpace(quality))
	if quality == "worst" {
		return variants[len(variants)-1]
	}
	if wanted, err := strconv.Atoi(strings.TrimSuffix(quality, "p")); err == nil && wanted > 0 {
		for _, variant := range variants {
			if variant.height <= wanted {
				return variant
			}
		}
		return variants[len(variants)-1]
	}
	return variants[0]
}

// MegaPlay serves some releases through one master for both translations.
// Follow its player: dub plays English audio; sub plays the original Japanese
// audio, or Chinese audio when there is no Japanese track. Never fall back to
// another language: subbed playback must not quietly play a dub.
func chooseAudio(group []audioRendition, translation string) (audioRendition, error) {
	if len(group) == 0 {
		return audioRendition{}, errors.New("MegaPlay master references a missing audio group")
	}
	wanted := []string{"en"}
	if translation != "dub" {
		wanted = []string{"ja", "zh"}
	}
	for _, code := range wanted {
		var match *audioRendition
		for i, track := range group {
			if track.code == code && (match == nil || (track.isDefault && !match.isDefault)) {
				match = &group[i]
			}
		}
		if match != nil {
			return *match, nil
		}
	}
	return audioRendition{}, fmt.Errorf("MegaPlay master has no %s audio track for %s playback", strings.Join(wanted, "/"), translation)
}

// audioCode mirrors the MegaPlay player's own language normalization.
func audioCode(language, name string) string {
	code := strings.ToLower(strings.TrimSpace(language))
	if code == "" {
		name = strings.ToLower(strings.TrimSpace(name))
		switch {
		case strings.HasPrefix(name, "japan"):
			return "ja"
		case strings.HasPrefix(name, "english"):
			return "en"
		case strings.HasPrefix(name, "chinese"):
			return "zh"
		}
	}
	code, _, _ = strings.Cut(code, "-")
	code, _, _ = strings.Cut(code, "_")
	switch code {
	case "jpn", "jap":
		return "ja"
	case "eng":
		return "en"
	case "chi", "zho", "cmn":
		return "zh"
	}
	return code
}

// parseAttributes reads an HLS attribute list. Quoted values, such as CODECS,
// may contain commas.
func parseAttributes(list string) (map[string]string, error) {
	invalid := errors.New("invalid MegaPlay playlist attributes")
	attrs := make(map[string]string)
	for list != "" {
		key, rest, ok := strings.Cut(list, "=")
		key = strings.TrimSpace(key)
		if _, duplicate := attrs[key]; !ok || key == "" || duplicate {
			return nil, invalid
		}
		var value string
		if quoted, ok := strings.CutPrefix(rest, `"`); ok {
			end := strings.IndexByte(quoted, '"')
			if end < 0 {
				return nil, invalid
			}
			value, rest = quoted[:end], quoted[end+1:]
			if rest != "" && rest[0] != ',' {
				return nil, invalid
			}
		} else if end := strings.IndexByte(rest, ','); end >= 0 {
			value, rest = rest[:end], rest[end:]
		} else {
			value, rest = rest, ""
		}
		attrs[key] = strings.TrimSpace(value)
		list = strings.TrimPrefix(rest, ",")
	}
	return attrs, nil
}

// localMaster lets mpv play the selected video and audio renditions together.
// It carries only the two local playlists, never upstream attributes.
func (s playlistSelection) localMaster() string {
	stream := "#EXT-X-STREAM-INF:AUDIO=\"audio\""
	if s.bandwidth > 0 {
		stream = fmt.Sprintf("#EXT-X-STREAM-INF:BANDWIDTH=%d,AUDIO=\"audio\"", s.bandwidth)
	}
	return "#EXTM3U\n" +
		fmt.Sprintf("#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"audio\",NAME=%q,LANGUAGE=%q,DEFAULT=YES,AUTOSELECT=YES,URI=\"audio.m3u8\"\n", s.language, s.language) +
		stream + "\nvideo.m3u8\n"
}

// Local segment names carry their actual media type. MegaPlay's CDN serves TS
// bytes from .jpg/.html/.js URLs; FFmpeg rejects those extensions even though
// Chromium accepts them. Only resources named by this VOD playlist are proxied.
func rewriteMediaPlaylist(base, body, prefix string, codec *Cipher, exact bool) (string, map[string]string, error) {
	if !strings.HasPrefix(strings.TrimSpace(body), "#EXTM3U") || !strings.Contains(body, "#EXT-X-ENDLIST") {
		return "", nil, errors.New("MegaPlay source is not a complete VOD playlist")
	}
	resources := make(map[string]string)
	add := func(raw, extension string) (string, error) {
		resolved, err := ResourceURL(base, raw)
		if err != nil {
			return "", err
		}
		u, _ := url.Parse(resolved)
		if strings.HasPrefix(u.Path, "/segment/") {
			plain, err := codec.Decrypt(strings.TrimPrefix(u.Path, "/segment/"))
			if err != nil {
				return "", err
			}
			resolved, err = ResourceURL(base, string(plain))
			if err != nil {
				return "", err
			}
		}
		name := fmt.Sprintf("%s%d.%s", prefix, len(resources), extension)
		resources[name] = resolved
		return name, nil
	}
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	segmentExtension := "ts"
	if strings.Contains(body, "#EXT-X-MAP:") {
		segmentExtension = "m4s"
	}
	segments := 0
	pending := false
	for i, line := range lines {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"), strings.HasPrefix(line, "#EXT-X-DEFINE:"), strings.HasPrefix(line, "#EXT-X-MEDIA:"), strings.HasPrefix(line, "#EXT-X-SESSION-KEY:"):
			return "", nil, errors.New("unsupported MegaPlay media playlist")
		case strings.HasPrefix(line, "#EXTINF:"):
			pending = true
		case strings.HasPrefix(line, "#EXT-X-MAP:"), strings.HasPrefix(line, "#EXT-X-KEY:"):
			extension := "key"
			if strings.HasPrefix(line, "#EXT-X-MAP:") {
				extension = "mp4"
			}
			match := uriRE.FindStringSubmatch(line)
			if exact {
				_, attrs, _ := strings.Cut(line, ":")
				parsed, err := parseAttributes(attrs)
				valid := match != nil && parsed["URI"] == match[1] && len(resourceAttrRE.FindAllString(attrs, 2)) == 1
				noKey := match == nil && extension == "key" && parsed["METHOD"] == "NONE" && !resourceAttrRE.MatchString(attrs)
				if err != nil || (!valid && !noKey) {
					return "", nil, errors.New("unsupported MegaPlay media resource directive")
				}
			}
			if match != nil {
				name, err := add(match[1], extension)
				if err != nil {
					return "", nil, err
				}
				lines[i] = strings.Replace(line, match[0], `URI="`+name+`"`, 1)
			}
		case exact && strings.HasPrefix(line, "#EXT") && resourceAttrRE.MatchString(line):
			return "", nil, errors.New("unsupported MegaPlay media resource directive")
		case line != "" && !strings.HasPrefix(line, "#"):
			if !pending {
				return "", nil, errors.New("MegaPlay segment has no duration")
			}
			name, err := add(line, segmentExtension)
			if err != nil {
				return "", nil, err
			}
			lines[i] = name
			segments++
			pending = false
		}
	}
	if pending || segments == 0 {
		return "", nil, errors.New("MegaPlay playlist has no complete media segments")
	}
	return strings.Join(lines, "\n"), resources, nil
}
