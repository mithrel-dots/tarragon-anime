package megaplay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"tarragon-anime/internal/provider/netguard"
)

var (
	playerRE    = regexp.MustCompile(`(?i)<div\b[^>]*\bid=["']megaplay-player["'][^>]*>`)
	fileIDRE    = regexp.MustCompile(`(?i)\bdata-id=["'](\d+)["']`)
	clientRE    = regexp.MustCompile(`(?i)<script\b[^>]*\bsrc=["']([^"']*/newclient\.min\.js[^"']*)["']`)
	cdnChoiceRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)
)

// Fetch retrieves a bounded resource with the given request headers. It
// returns the URL after redirects, which relative references resolve against.
type Fetch func(ctx context.Context, endpoint string, headers map[string]string) ([]byte, string, error)

// Source is a resolved master playlist and the context needed to play it.
type Source struct {
	URL      string
	Subtitle string // Full English track, for subbed playback only.
	Headers  map[string]string
	Cipher   *Cipher
}

// Track is a text track listed by the player's source response.
type Track struct {
	File    string `json:"file"`
	Label   string `json:"label"`
	Kind    string `json:"kind"`
	Default bool   `json:"default"`
}

// ResolveSource follows the player's own source request for an embed page
// that was fetched from embed. Subbed playback requires a full English track.
// Like the player, a "s" server choice in the embed URL is forwarded to the
// source request, where it selects that server's CDN.
func ResolveSource(ctx context.Context, fetch Fetch, page []byte, embed, translation, userAgent string) (Source, error) {
	id := fileIDRE.FindStringSubmatch(playerRE.FindString(string(page)))
	script := clientRE.FindStringSubmatch(string(page))
	if id == nil || script == nil {
		return Source{}, errors.New("unsupported MegaPlay player page")
	}
	if strings.Contains(string(page), "MegaPlayClientConfig") || strings.Contains(string(page), "MEGAPLAY_CLIENT_CONFIG") {
		return Source{}, errors.New("unsupported MegaPlay cipher configuration override")
	}
	scriptURL, err := ResourceURL(embed, html.UnescapeString(script[1]))
	if err != nil {
		return Source{}, err
	}
	params, _, err := fetch(ctx, scriptURL, map[string]string{"Referer": embed})
	if err != nil {
		return Source{}, err
	}
	codec, err := ParseCipher(string(params))
	if err != nil {
		return Source{}, err
	}
	query := url.Values{"id": {id[1]}}
	if origin, err := url.Parse(embed); err == nil && cdnChoiceRE.MatchString(origin.Query().Get("s")) {
		query.Set("s", origin.Query().Get("s"))
	}
	endpoint, err := ResourceURL(embed, codec.sourcesPath+"?"+query.Encode())
	if err != nil {
		return Source{}, err
	}
	body, _, err := fetch(ctx, endpoint, map[string]string{"Referer": embed, "X-Requested-With": "XMLHttpRequest"})
	if err != nil {
		return Source{}, err
	}
	var response struct {
		Encrypted string  `json:"enc"`
		Tracks    []Track `json:"tracks"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return Source{}, fmt.Errorf("decode MegaPlay source: %w", err)
	}
	plain, err := codec.Decrypt(response.Encrypted)
	if err != nil {
		return Source{}, err
	}
	var source struct {
		File string `json:"file"`
	}
	if err := json.Unmarshal(plain, &source); err != nil {
		return Source{}, errors.New("invalid decrypted MegaPlay source")
	}
	media, err := ResourceURL(embed, source.File)
	if err != nil {
		return Source{}, err
	}
	origin, _ := url.Parse(embed)
	resolved := Source{
		URL:     media,
		Headers: map[string]string{"Referer": origin.Scheme + "://" + origin.Host + "/", "User-Agent": userAgent},
		Cipher:  codec,
	}
	if translation == "sub" {
		file, ok := FullEnglishSubtitle(response.Tracks)
		if !ok {
			return Source{}, errors.New("MegaPlay source has no full English subtitle track")
		}
		resolved.Subtitle, err = ResourceURL(embed, file)
		if err != nil {
			return Source{}, err
		}
		if !netguard.SafeHandoff(resolved.Subtitle) {
			return Source{}, netguard.ErrDestination
		}
	}
	return resolved, nil
}

// partialSubtitleWords mark English tracks that only cover signs and songs, or
// that follow the English dub's script instead of the original audio.
var partialSubtitleWords = []string{"sign", "song", "forced", "karaoke", "lyric", "dub", "commentary"}

// FullEnglishSubtitle picks a full English caption track. Releases with
// several tracks label them "Language (track title)", such as "English
// (English 5.1 [Group])". A bare "English" label is preferred; otherwise use
// the player's default full English track, then the first one.
func FullEnglishSubtitle(tracks []Track) (string, bool) {
	var full []Track
	for _, track := range tracks {
		label := strings.ToLower(strings.TrimSpace(track.Label))
		if track.Kind != "captions" || strings.TrimSpace(track.File) == "" {
			continue
		}
		if label == "english" {
			return track.File, true
		}
		title, ok := strings.CutPrefix(label, "english (")
		if !ok || !strings.HasSuffix(title, ")") {
			continue
		}
		if !slices.ContainsFunc(partialSubtitleWords, func(word string) bool { return strings.Contains(title, word) }) {
			full = append(full, track)
		}
	}
	if len(full) == 0 {
		return "", false
	}
	if index := slices.IndexFunc(full, func(track Track) bool { return track.Default }); index >= 0 {
		return full[index].File, true
	}
	return full[0].File, true
}

// ResourceURL resolves a player or playlist reference and refuses anything
// but a plain HTTP(S) URL, so a hostile page cannot point playback elsewhere.
func ResourceURL(base, reference string) (string, error) {
	if strings.TrimSpace(reference) == "" || strings.ContainsAny(reference, "\r\n\t") {
		return "", errors.New("empty or invalid MegaPlay resource URL")
	}
	b, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(strings.TrimSpace(reference))
	if err != nil {
		return "", err
	}
	u = b.ResolveReference(u)
	if (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil {
		return "", errors.New("unsupported MegaPlay resource URL")
	}
	return u.String(), nil
}
