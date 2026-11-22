package allanime

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"tarragon-anime/internal/browser"
	"tarragon-anime/internal/provider/netguard"
	"tarragon-anime/internal/streamlog"
)

// Resolver captures the requests a real browser session makes while the
// provider's own player loads an episode.
type Resolver interface {
	Capture(context.Context, browser.Request) ([]browser.Candidate, error)
}

// browserSettle is how long the capture keeps observing after the first media match,
// so a subtitle track or a second quality variant requested moments later is
// still picked up.
const browserSettle = 2 * time.Second

// UseBrowser configures the browser session used to resolve streams.
func (c *Client) UseBrowser(resolver Resolver) {
	c.browser = resolver
}

// watchURL builds the site's episode page URL. The slug shape is part of the
// site's routing contract rather than of its JavaScript, so it survives bundle
// changes.
func watchURL(origin, showID, episodeValue, translation string) string {
	return fmt.Sprintf("%s/anime/%s/p-%s-%s",
		strings.TrimRight(origin, "/"),
		url.PathEscape(showID),
		url.PathEscape(episodeValue),
		url.PathEscape(strings.ToLower(translation)),
	)
}

func (c *Client) browserStreams(ctx context.Context, episode Episode, translation, quality string) ([]Stream, error) {
	candidates, err := c.browser.Capture(ctx, browser.Request{
		PageURL: watchURL(c.origin, episode.ShowID, episode.Value, translation),
		Settle:  browserSettle,
		Accept:  acceptMedia(episode.ShowID, episode.Value, translation),
		Ready: func(candidate browser.Candidate) bool {
			class := classify(candidate, episode.ShowID, episode.Value, translation)
			return class != mediaNone && class != mediaSubtitle
		},
		FallbackSelector: "button.episode-page__source-btn:not(.episode-page__source-btn--warn)",
		PlayButtonPath: []string{
			`iframe[title="Episode player"]`,
			`iframe[src^="https://mp4upload.com/embed-"], iframe[src^="https://www.mp4upload.com/embed-"]`,
			`button.vjs-big-play-button, button.vjs-play-control:not(.vjs-playing)`,
		},
	})
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	source := "default"
	if len(candidates) > 0 {
		source = browser.SourceID(candidates[0].Source)
	}
	finish := streamlog.Start(ctx, source, "validation")
	streams, err := streamsFromCandidates(candidates, episode, translation, c.origin, quality)
	switch {
	case errors.Is(err, errCredentials):
		finish("unavailable", "credentials_required")
	case errors.Is(err, errSplitTracks):
		finish("unavailable", "unsupported_tracks")
	case err != nil:
		finish("unavailable", "no_playable_media")
	default:
		finish("resolved", "validated_media")
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return streams, err
}

var (
	errCredentials = errors.New("browser media requires Cookie or Authorization headers; use browser playback until an origin-scoped credential handoff is available")
	errSplitTracks = errors.New("separate adaptive tracks with no manifest")
)

type mediaClass int

const (
	mediaNone mediaClass = iota
	mediaSubtitle
	// mediaTrack is one half of a split-track source: a whole video or audio
	// stream in its own file. It is recognised but deliberately never
	// playable. Such an origin publishes every quality as its own file and
	// names none of them, so choosing between them from the network alone
	// means guessing, and a wrong guess is silent video or the worst quality
	// on offer rather than an honest failure. See splitTrackError.
	mediaTrack
	mediaProgressive
	mediaPlaylist
	// mediaPlayed is the request the player actually fed to the video
	// element, which is the strongest evidence that a URL is the episode.
	mediaPlayed
)

// adHosts are the third party embeds the page loads alongside the player. They
// serve their own media, so they are rejected before any other rule.
var adHosts = []string{
	"doubleclick.net",
	"googlesyndication.com",
	"google-analytics.com",
	"googletagmanager.com",
	"imasdk.googleapis.com",
	"2mdn.net",
	"adservice.google.com",
	"mc.yandex.ru",
	"mc.yandex.com",
	"mail.ru",
	"scorecardresearch.com",
	"moatads.com",
}

// segmentSuffixes identify individual HLS or DASH chunks. A chunk plays for a
// few seconds on its own and is never the answer to "where is this episode".
var segmentSuffixes = []string{".ts", ".aac", ".key", ".init", ".cmfv", ".cmfa"}

// trackSuffixes are the fragmented-MP4 extensions an adaptive origin uses for
// a whole stream rather than for a chunk of one. Such a stream is recognised
// only so the failure can name itself; see mediaTrack for why one is never
// offered for playback.
var trackSuffixes = []string{".m4s"}

// trackMinBytes separates a real track from the initialisation segment the
// player fetches for every quality before committing to one. Those probes are
// a few kilobytes and identical in shape to the track they describe; the track
// that is actually being played keeps growing well past this.
const trackMinBytes = 64 << 10

var playlistSuffixes = []string{".m3u8", ".mpd"}

var subtitleSuffixes = []string{".vtt", ".srt", ".ass", ".ssa"}

var progressiveSuffixes = []string{".mp4", ".mkv", ".webm", ".m4v"}

// imageSuffixes cover the covers, icons and animated emoji the page loads.
// Some of them are fetched through a media element, so Chromium reports them
// as "Media" and only their type tells them apart from an episode.
var imageSuffixes = []string{".gif", ".png", ".jpg", ".jpeg", ".webp", ".svg", ".ico", ".avif", ".bmp"}

// acceptMedia builds the predicate handed to the browser. It is deliberately
// permissive about which of the episode's own URLs it lets through and strict
// about everything else; ranking happens later, on the full candidate set.
func acceptMedia(showID, episodeValue, translation string) func(browser.Candidate) bool {
	return func(candidate browser.Candidate) bool {
		return classify(candidate, showID, episodeValue, translation) != mediaNone
	}
}

// classify rejects explicit identity mismatches even for played media and
// manifests. Opaque URLs remain eligible: capture timing and request kind are
// evidence, not proof that they belong to the requested episode.
func classify(candidate browser.Candidate, showID, episodeValue, translation string) mediaClass {
	parsed, kind := shapeOf(candidate)
	if kind == mediaNone || mismatches(parsed, showID, episodeValue, translation) {
		return mediaNone
	}
	switch kind {
	case mediaNone, mediaSubtitle, mediaPlaylist, mediaPlayed, mediaTrack:
		// A track is held to the same standard as played media: the volume
		// already transferred is the evidence. Split-track CDNs address
		// streams by opaque identifiers that carry no show or episode, so
		// demanding correlation here would reject every one of them.
		return kind
	}
	// A progressive URL that the player never loaded is only the episode when
	// the URL itself says so; otherwise it is a trailer, a preview, or the
	// next episode being prefetched by the page.
	if correlates(parsed, showID, episodeValue, translation) {
		return kind
	}
	return mediaNone
}

func shapeOf(candidate browser.Candidate) (*url.URL, mediaClass) {
	if candidate.Status < 200 || candidate.Status >= 300 {
		return nil, mediaNone
	}
	parsed, err := url.Parse(candidate.URL)
	// blob: and data: URLs only exist inside the browser and cannot be handed
	// to an external player, so they are dropped here.
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, mediaNone
	}
	if isAdHost(parsed.Host) {
		return parsed, mediaNone
	}
	path := strings.ToLower(parsed.Path)
	mime := strings.ToLower(strings.TrimSpace(strings.SplitN(candidate.MIME, ";", 2)[0]))
	// The page fetches animated emoji through a media element, so Chromium
	// reports them as "Media" exactly like the episode. Their type is what
	// keeps a three second emoji loop from being handed to the player.
	if strings.HasPrefix(mime, "image/") || hasAnySuffix(path, imageSuffixes) {
		return parsed, mediaNone
	}
	switch {
	case hasAnySuffix(path, segmentSuffixes):
		// A chunk plays for a few seconds on its own and is never the answer
		// to "where is this episode".
		return parsed, mediaNone
	case hasAnySuffix(path, trackSuffixes):
		// Same extension whether it is a whole stream or a chunk of one. Only
		// the volume actually transferred distinguishes the track being played
		// from the initialisation segment fetched for every other quality.
		if candidate.Bytes < trackMinBytes {
			return parsed, mediaNone
		}
		return parsed, mediaTrack
	case hasAnySuffix(path, subtitleSuffixes):
		return parsed, mediaSubtitle
	case hasAnySuffix(path, playlistSuffixes), mime == "application/vnd.apple.mpegurl",
		mime == "application/x-mpegurl", mime == "audio/mpegurl", mime == "audio/x-mpegurl",
		mime == "application/dash+xml":
		return parsed, mediaPlaylist
	case candidate.Kind == "Media":
		return parsed, mediaPlayed
	case hasAnySuffix(path, progressiveSuffixes):
		return parsed, mediaProgressive
	}
	return parsed, mediaNone
}

// Only the known show/translation/episode path layout gives us an explicit
// identity. Arbitrary CDN paths and query tokens cannot be reliably decoded.
func mismatches(parsed *url.URL, showID, episodeValue, translation string) bool {
	segments := strings.Split(strings.ToLower(parsed.Path), "/")
	for i, segment := range segments {
		if (segment != "sub" && segment != "dub") || i < 2 || i+1 >= len(segments) || segments[i+1] == "" {
			continue
		}
		if (showID != "" && segments[i-1] != strings.ToLower(showID)) ||
			(translation != "" && segment != strings.ToLower(translation)) ||
			(episodeValue != "" && !namesEpisode(segments[i+1], episodeValue)) {
			return true
		}
	}
	return false
}

// correlates reports whether a URL names the episode that was requested. It is
// what keeps a stale player, a preview of the next episode, or an unrelated
// autoplay from being returned as the answer.
func correlates(parsed *url.URL, showID, episodeValue, translation string) bool {
	path := strings.ToLower(parsed.Path)
	if showID != "" && !strings.Contains(path, "/"+strings.ToLower(showID)+"/") {
		return false
	}
	if translation != "" && !strings.Contains(path, "/"+strings.ToLower(translation)+"/") {
		return false
	}
	if episodeValue == "" {
		return true
	}
	for _, segment := range strings.Split(path, "/") {
		if namesEpisode(segment, episodeValue) {
			return true
		}
	}
	return false
}

// namesEpisode reports whether a path segment names the requested episode.
// Upstreams write the episode as a bare segment, as a file, or with a
// cache-busting suffix, so "16", "16.mp4" and "16_1788962900147-dbdw4nn0" all
// identify episode 16. The separator is required so "160" never matches "16".
func namesEpisode(segment, episodeValue string) bool {
	segment, episodeValue = strings.ToLower(segment), strings.ToLower(episodeValue)
	if episodeValue == "" {
		return false
	}
	if segment == episodeValue {
		return true
	}
	rest, ok := strings.CutPrefix(segment, episodeValue)
	if !ok || rest == "" {
		return false
	}
	return rest[0] == '_' || rest[0] == '-' || rest[0] == '.'
}

func isAdHost(host string) bool {
	host = strings.ToLower(host)
	if index := strings.LastIndex(host, ":"); index > 0 {
		host = host[:index]
	}
	for _, blocked := range adHosts {
		if host == blocked || strings.HasSuffix(host, "."+blocked) {
			return true
		}
	}
	return false
}

func hasAnySuffix(value string, suffixes []string) bool {
	for _, suffix := range suffixes {
		if strings.HasSuffix(value, suffix) {
			return true
		}
	}
	return false
}

// streamsFromCandidates ranks the captured requests and converts the playable
// ones into provider streams, attaching any subtitle track that was captured
// alongside them.
func streamsFromCandidates(candidates []browser.Candidate, episode Episode, translation, origin, quality string) ([]Stream, error) {
	type ranked struct {
		candidate  browser.Candidate
		class      mediaClass
		correlated bool
		height     int
	}
	var playable []ranked
	var subtitle string
	credentialsRejected := false
	for _, candidate := range candidates {
		if !netguard.SafeHandoff(candidate.URL) {
			continue
		}
		class := classify(candidate, episode.ShowID, episode.Value, translation)
		if class == mediaNone {
			continue
		}
		if hasCredentials(candidate) {
			credentialsRejected = true
			continue
		}
		parsed, _ := url.Parse(candidate.URL)
		switch class {
		case mediaNone:
			continue
		case mediaSubtitle:
			if subtitle == "" {
				subtitle = candidate.URL
			}
			continue
		}
		playable = append(playable, ranked{
			candidate:  candidate,
			class:      class,
			correlated: correlates(parsed, episode.ShowID, episode.Value, translation),
			height:     resolutionHint(candidate.URL),
		})
	}
	if len(playable) == 0 {
		if credentialsRejected {
			return nil, errors.Join(browser.ErrNoMedia, errCredentials)
		}
		return nil, fmt.Errorf("%w: browser session captured no playable media", browser.ErrNoMedia)
	}

	worst := strings.EqualFold(quality, "worst")
	wanted, qualityErr := strconv.Atoi(strings.TrimSuffix(strings.ToLower(strings.TrimSpace(quality)), "p"))
	numeric := qualityErr == nil && wanted > 0
	sort.SliceStable(playable, func(i, j int) bool {
		// Correlated Media is strongest. Otherwise manifests beat speculative
		// MP4 requests, which may be initialization or media fragments.
		iPlayed := playable[i].class == mediaPlayed && playable[i].correlated
		jPlayed := playable[j].class == mediaPlayed && playable[j].correlated
		if iPlayed != jPlayed {
			return iPlayed
		}
		iManifest := playable[i].class == mediaPlaylist
		jManifest := playable[j].class == mediaPlaylist
		if iManifest != jManifest {
			return iManifest
		}
		if playable[i].correlated != playable[j].correlated {
			return playable[i].correlated
		}
		if playable[i].class != playable[j].class {
			return playable[i].class > playable[j].class
		}
		iHeight, jHeight := playable[i].height, playable[j].height
		if iHeight != jHeight {
			if numeric {
				switch {
				case iHeight == 0 || jHeight == 0:
					return iHeight > jHeight
				case iHeight > wanted && jHeight > wanted:
					return iHeight < jHeight
				case iHeight > wanted || jHeight > wanted:
					return iHeight <= wanted
				}
			}
			if worst {
				return iHeight < jHeight
			}
			return iHeight > jHeight
		}
		return playable[i].candidate.Observed < playable[j].candidate.Observed
	})

	streams := make([]Stream, 0, len(playable))
	for _, item := range playable {
		if item.class == mediaTrack {
			continue
		}
		streams = append(streams, Stream{
			Source:   browser.SourceID(item.candidate.Source),
			URL:      item.candidate.URL,
			Headers:  playbackHeaders(item.candidate, origin),
			Subtitle: subtitle,
		})
	}
	if len(streams) == 0 {
		return nil, splitTrackError(len(playable))
	}
	return streams, nil
}

// splitTrackError reports a source whose only media is adaptive tracks. It is
// a refusal, not a fallback: handing over one of them plays the episode
// silently or at whichever quality happened to be observed, and both look like
// a broken player rather than an unsupported source.
func splitTrackError(tracks int) error {
	return fmt.Errorf("%w: origin serves the episode as %d %w; "+
		"picking one would play silently or at an arbitrary quality, so this source needs a provider that publishes a playlist", browser.ErrNoMedia, tracks, errSplitTracks)
}

func hasCredentials(candidate browser.Candidate) bool {
	for key := range candidate.Headers {
		if strings.EqualFold(key, "Cookie") || strings.EqualFold(key, "Authorization") {
			return true
		}
	}
	return false
}

// playbackHeaders forwards only non-credential playback context. Global player
// headers are not origin-scoped and may reach redirects or manifest children.
func playbackHeaders(candidate browser.Candidate, origin string) map[string]string {
	wanted := map[string]string{"referer": "Referer", "user-agent": "User-Agent", "origin": "Origin"}
	headers := make(map[string]string, len(wanted))
	for key, value := range candidate.Headers {
		if canonical, ok := wanted[strings.ToLower(key)]; ok && value != "" {
			headers[canonical] = value
		}
	}
	// Never invent a Referer the browser did not send. A media CDN that signs
	// its URLs validates the referrer against what it issued the token for,
	// and a fabricated one is rejected outright: origins whose player fetches
	// media with no referrer answer 403 to exactly the header added to help
	// them. If the browser needed one, it is already in the captured headers.
	if headers["User-Agent"] == "" {
		headers["User-Agent"] = browser.UserAgent
	}
	return headers
}

// resolutionHint reads a vertical resolution out of a URL when the upstream
// encodes one, which is how quality preference is honoured for playlist and
// per-quality progressive sources.
func resolutionHint(raw string) int {
	best := 0
	for _, field := range strings.FieldsFunc(strings.ToLower(raw), func(r rune) bool {
		return r < '0' || (r > '9' && r < 'a') || r > 'z'
	}) {
		if !strings.HasSuffix(field, "p") {
			continue
		}
		value, err := strconv.Atoi(strings.TrimSuffix(field, "p"))
		if err != nil || value < 144 || value > 4320 {
			continue
		}
		if value > best {
			best = value
		}
	}
	return best
}
