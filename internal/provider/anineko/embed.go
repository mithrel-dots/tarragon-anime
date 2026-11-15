package anineko

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var (
	streamInfRE  = regexp.MustCompile(`(?m)^#EXT-X-STREAM-INF:([^\r\n]*)\r?\n([^\r\n#]+)`)
	nameRE       = regexp.MustCompile(`(?i)(?:^|,)NAME="([^"]+)"`)
	resolutionRE = regexp.MustCompile(`(?i)(?:^|,)RESOLUTION=(\d+)x(\d+)`)
	bandwidthRE  = regexp.MustCompile(`(?i)(?:^|,)BANDWIDTH=(\d+)`)
	uriRE        = regexp.MustCompile(`\bURI="([^"]+)"`)
)

type variant struct {
	name      string
	URL       string
	height    int
	bandwidth int
	order     int
}

// prepareHLS selects the requested rendition and publishes a normalized VOD
// playlist through the local proxy.
func (c *Client) prepareHLS(ctx context.Context, stream Stream, quality string, codec *sourceCipher) (Stream, error) {
	body, base, err := c.fetch(ctx, stream.URL, stream.Headers)
	if err != nil {
		return Stream{}, fmt.Errorf("load HLS playlist: %w", err)
	}
	selected, err := selectPlaylist(base, string(body), quality)
	if err != nil {
		return Stream{}, err
	}
	if selected != "" {
		body, base, err = c.fetch(ctx, selected, stream.Headers)
		if err != nil {
			return Stream{}, fmt.Errorf("load HLS rendition: %w", err)
		}
	}
	playlist, resources, err := rewriteMediaPlaylist(base, string(body), codec)
	if err != nil {
		return Stream{}, err
	}
	stream.URL, err = c.publish(ctx, playlist, resources, stream.Headers)
	if err != nil {
		return Stream{}, err
	}
	return stream, nil
}

// selectPlaylist chooses a muxed rendition, preserving the user's quality
// preference. Separate audio renditions would need a different master
// rewrite, rather than silently dropping the audio. An empty result means the
// body is already a media playlist.
func selectPlaylist(base, body, quality string) (string, error) {
	if !strings.HasPrefix(strings.TrimSpace(body), "#EXTM3U") {
		return "", errors.New("AniNeko response is not an HLS playlist")
	}
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#EXT-X-MEDIA:") || strings.HasPrefix(line, "#EXT-X-SESSION-KEY:") || strings.HasPrefix(line, "#EXT-X-DEFINE:") {
			return "", errors.New("AniNeko playlist uses unsupported alternate tracks or session parameters")
		}
	}
	if !strings.Contains(body, "#EXT-X-STREAM-INF:") {
		return "", nil
	}
	variants := parseVariants(base, body)
	if len(variants) == 0 {
		return "", errors.New("AniNeko master has a missing rendition URL")
	}
	selected := chooseVariant(variants, quality).URL
	if _, err := resourceURL(base, selected); err != nil {
		return "", err
	}
	return selected, nil
}

func parseVariants(masterURL, playlist string) []variant {
	matches := streamInfRE.FindAllStringSubmatch(strings.ReplaceAll(playlist, "\r\n", "\n"), -1)
	variants := make([]variant, 0, len(matches))
	for index, match := range matches {
		if len(match) < 3 {
			continue
		}
		attributes := match[1]
		entry := strings.TrimSpace(match[2])
		if entry == "" {
			continue
		}
		item := variant{URL: resolvePlaylistURL(masterURL, entry), order: index}
		if value := nameRE.FindStringSubmatch(attributes); len(value) >= 2 {
			item.name = strings.TrimSpace(value[1])
		}
		if value := resolutionRE.FindStringSubmatch(attributes); len(value) >= 3 {
			item.height, _ = strconv.Atoi(value[2])
		}
		if value := bandwidthRE.FindStringSubmatch(attributes); len(value) >= 2 {
			item.bandwidth, _ = strconv.Atoi(value[1])
		}
		if item.height == 0 {
			item.height = qualityNumber(item.name)
		}
		variants = append(variants, item)
	}
	return variants
}

func chooseVariant(variants []variant, quality string) variant {
	if len(variants) == 0 {
		return variant{}
	}
	ordered := append([]variant(nil), variants...)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].height != ordered[j].height {
			return ordered[i].height > ordered[j].height
		}
		if ordered[i].bandwidth != ordered[j].bandwidth {
			return ordered[i].bandwidth > ordered[j].bandwidth
		}
		return ordered[i].order < ordered[j].order
	})
	quality = strings.ToLower(strings.TrimSpace(quality))
	if quality == "worst" {
		return ordered[len(ordered)-1]
	}
	if wanted, err := strconv.Atoi(strings.TrimSuffix(quality, "p")); err == nil && wanted > 0 {
		for _, item := range ordered {
			if item.height <= wanted {
				return item
			}
		}
		return ordered[len(ordered)-1]
	}
	return ordered[0]
}

func qualityNumber(name string) int {
	for _, part := range strings.FieldsFunc(strings.ToLower(name), func(r rune) bool {
		return r < '0' || r > '9'
	}) {
		if number, err := strconv.Atoi(part); err == nil {
			return number
		}
	}
	return 0
}

// Local segment names carry their actual media type. MegaPlay's CDN serves TS
// bytes from .jpg/.html/.js URLs; FFmpeg rejects those extensions. Only
// resources named by this VOD playlist are proxied.
func rewriteMediaPlaylist(base, body string, codec *sourceCipher) (string, map[string]string, error) {
	if !strings.HasPrefix(strings.TrimSpace(body), "#EXTM3U") || !strings.Contains(body, "#EXT-X-ENDLIST") {
		return "", nil, errors.New("AniNeko source is not a complete VOD playlist")
	}
	resources := make(map[string]string)
	add := func(raw, extension string) (string, error) {
		resolved, err := resourceURL(base, raw)
		if err != nil {
			return "", err
		}
		parsed, _ := url.Parse(resolved)
		if strings.HasPrefix(parsed.Path, "/segment/") {
			plain, err := codec.decrypt(strings.TrimPrefix(parsed.Path, "/segment/"))
			if err != nil {
				return "", err
			}
			resolved, err = resourceURL(base, string(plain))
			if err != nil {
				return "", err
			}
		}
		name := fmt.Sprintf("%d.%s", len(resources), extension)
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
	for index, line := range lines {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"), strings.HasPrefix(line, "#EXT-X-DEFINE:"), strings.HasPrefix(line, "#EXT-X-MEDIA:"), strings.HasPrefix(line, "#EXT-X-SESSION-KEY:"):
			return "", nil, errors.New("unsupported AniNeko media playlist")
		case strings.HasPrefix(line, "#EXTINF:"):
			pending = true
		case strings.HasPrefix(line, "#EXT-X-MAP:"), strings.HasPrefix(line, "#EXT-X-KEY:"):
			extension := "key"
			if strings.HasPrefix(line, "#EXT-X-MAP:") {
				extension = "mp4"
			}
			if match := uriRE.FindStringSubmatch(line); match != nil {
				name, err := add(match[1], extension)
				if err != nil {
					return "", nil, err
				}
				lines[index] = strings.Replace(line, match[0], `URI="`+name+`"`, 1)
			}
		case line != "" && !strings.HasPrefix(line, "#"):
			if !pending {
				return "", nil, errors.New("AniNeko segment has no duration")
			}
			name, err := add(line, segmentExtension)
			if err != nil {
				return "", nil, err
			}
			lines[index] = name
			segments++
			pending = false
		}
	}
	if pending || segments == 0 {
		return "", nil, errors.New("AniNeko playlist has no complete media segments")
	}
	return strings.Join(lines, "\n"), resources, nil
}

func resolvePlaylistURL(rawBase, entry string) string {
	base, err := url.Parse(rawBase)
	if err != nil {
		return entry
	}
	reference, err := url.Parse(strings.TrimSpace(entry))
	if err != nil {
		return entry
	}
	return base.ResolveReference(reference).String()
}

// resourceURL resolves a player reference and refuses anything but a plain
// HTTP(S) URL, so a hostile page cannot point playback at local files.
func resourceURL(base, reference string) (string, error) {
	if strings.TrimSpace(reference) == "" || strings.ContainsAny(reference, "\r\n\t") {
		return "", errors.New("empty or invalid AniNeko resource URL")
	}
	parsedBase, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	parsed, err := url.Parse(strings.TrimSpace(reference))
	if err != nil {
		return "", err
	}
	parsed = parsedBase.ResolveReference(parsed)
	if (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Hostname() == "" || parsed.User != nil {
		return "", errors.New("unsupported AniNeko resource URL")
	}
	return parsed.String(), nil
}
