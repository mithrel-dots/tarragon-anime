// Package anineko resolves anime from anineko.cc. The catalogue and episode
// pages are ordinary HTTP, while the MegaPlay and Embedz players need small,
// provider-local adapters before their media can be handed to mpv.
package anineko

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"

	"tarragon-anime/internal/provider"
	"tarragon-anime/internal/provider/megaplay"
	"tarragon-anime/internal/streamlog"
)

const (
	defaultBaseURL = "https://anineko.cc"
	userAgent      = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/153.0.0.0 Safari/537.36"
	maxBody        = 8 << 20
)

type (
	Anime   = provider.Anime
	Episode = provider.Episode
	Stream  = provider.Stream
)

var _ provider.Client = (*Client)(nil)

// Client talks to AniNeko's native pages and embed hosts.
type Client struct {
	http    *http.Client
	base    string
	logger  *log.Logger
	proxyMu sync.Mutex
	proxy   *megaplay.Proxy
	closed  bool
}

// NewClient returns a client using the public AniNeko origin.
func NewClient(httpClient *http.Client) *Client {
	return NewClientWithBaseURL(httpClient, defaultBaseURL)
}

// NewClientWithBaseURL points the client at an alternate origin, which keeps
// the metadata and page-scrape tests independent of the live site.
func NewClientWithBaseURL(httpClient *http.Client, baseURL string) *Client {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	return &Client{
		http:   httpClient,
		base:   strings.TrimRight(baseURL, "/"),
		logger: log.New(io.Discard, "", 0),
	}
}

// WithLogger attaches diagnostics for embed attempts. A failed subtitle or
// alternate embed should not hide a playable stream from the fallback stack.
func (c *Client) WithLogger(logger *log.Logger) *Client {
	if logger != nil {
		c.logger = logger
	}
	return c
}

type searchResponse struct {
	Success bool   `json:"success"`
	HTML    string `json:"html"`
}

// Match finds a conservative exact title match. AniNeko uses slugs as ids and
// does not expose AniList ids, so aliases from AniList are tried in order and
// compared with the displayed and Japanese titles of each result.
func (c *Client) Match(ctx context.Context, mediaID int, aliases []string, _ string) (Anime, error) {
	for _, query := range uniqueTitles(aliases) {
		results, err := c.search(ctx, query)
		if err != nil {
			return Anime{}, err
		}
		matches := map[string]searchResult{}
		for _, result := range results {
			slug := slugFromWatchURL(result.URL)
			if slug == "" || !result.matches(query) {
				continue
			}
			matches[slug] = result
		}
		switch len(matches) {
		case 0:
			continue
		case 1:
			for slug, result := range matches {
				return Anime{
					ID:        slug,
					Name:      result.Title,
					English:   result.Title,
					AniListID: mediaID,
				}, nil
			}
		default:
			return Anime{}, fmt.Errorf("AniNeko match is ambiguous for AniList %d", mediaID)
		}
	}
	return Anime{}, fmt.Errorf("no conservative AniNeko match for AniList %d", mediaID)
}

func (c *Client) search(ctx context.Context, query string) ([]searchResult, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, errors.New("AniNeko search query is empty")
	}
	endpoint := c.base + "/wp-json/v1/aniwaves/search/suggestions?keyword=" + url.QueryEscape(query)
	body, _, err := c.fetch(ctx, endpoint, map[string]string{"Referer": c.base + "/"})
	if err != nil {
		return nil, fmt.Errorf("search AniNeko: %w", err)
	}
	var payload searchResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("search AniNeko: decode response: %w: %s", err, compactBody(body))
	}
	if !payload.Success {
		return nil, errors.New("AniNeko search failed")
	}
	return parseSearchResults(payload.HTML), nil
}

// Episodes extracts episode numbers from the show's watch page. The page is
// the source of truth because AniNeko does not expose a separate episode API.
// Episodes marked unavailable for the requested translation are omitted.
func (c *Client) Episodes(ctx context.Context, anime Anime, translation string) ([]Episode, error) {
	slug := strings.TrimSpace(anime.ID)
	if slug == "" {
		return nil, errors.New("AniNeko episodes: show id is required")
	}
	page, _, err := c.fetch(ctx, c.watchURL(slug, 0), map[string]string{"Referer": c.base + "/"})
	if err != nil {
		return nil, fmt.Errorf("list AniNeko episodes: %w", err)
	}
	numbers := parseEpisodeNumbers(string(page), slug, normalizeTranslation(translation))
	if len(numbers) == 0 {
		return nil, fmt.Errorf("AniNeko returned no %s episodes for %q", normalizeTranslation(translation), slug)
	}
	sort.Ints(numbers)
	episodes := make([]Episode, 0, len(numbers))
	for _, number := range numbers {
		episodes = append(episodes, Episode{
			ShowID: slug,
			Number: number,
			Value:  strconv.Itoa(number),
		})
	}
	return episodes, nil
}

// Streams resolves the first playable embed for the requested translation, in
// the site's server order. MegaPlay subtitles are soft; Embedz video is
// hard-subbed.
func (c *Client) Streams(ctx context.Context, episode Episode, translation, quality string) ([]Stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	slug := strings.TrimSpace(episode.ShowID)
	if slug == "" {
		return nil, errors.New("AniNeko streams: show id is required")
	}
	if episode.Number <= 0 {
		return nil, fmt.Errorf("AniNeko streams: invalid episode number %d", episode.Number)
	}
	translation = normalizeTranslation(translation)
	pageURL := c.watchURL(slug, episode.Number)
	page, _, err := c.fetch(ctx, pageURL, map[string]string{"Referer": c.watchURL(slug, 0)})
	if err != nil {
		return nil, fmt.Errorf("load AniNeko episode %d: %w", episode.Number, err)
	}
	if number, ok := pageEpisodeNumber(string(page)); !ok || number != episode.Number {
		return nil, fmt.Errorf("AniNeko page does not confirm episode %d", episode.Number)
	}
	embedURLs := extractServerGroups(string(page))[translation]
	if len(embedURLs) == 0 {
		return nil, fmt.Errorf("no AniNeko %s streams for episode %d", translation, episode.Number)
	}

	var failures []error
	seen := make(map[string]bool)
	for _, embedURL := range embedURLs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if seen[embedURL] {
			continue
		}
		seen[embedURL] = true
		id := fmt.Sprintf("source-%d", len(seen))
		finish := streamlog.Start(ctx, id, "resolve")
		host := resolveEmbedHost(embedURL)
		if host == "" {
			finish("unavailable", "unsupported_source")
			continue
		}
		stream, resolveErr := c.resolveEmbed(ctx, host, embedTarget{
			url: embedURL, referer: pageURL, episode: episode.Number,
			translation: translation, quality: quality,
		})
		if ctx.Err() != nil {
			resolveErr = ctx.Err()
		}
		finish(streamlog.Outcome(ctx, resolveErr))
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if resolveErr != nil {
			failures = append(failures, fmt.Errorf("%s %s: %w", id, host, resolveErr))
			continue
		}
		stream.Source = id
		return []Stream{stream}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(failures) == 0 {
		return nil, fmt.Errorf("no playable AniNeko streams for episode %d", episode.Number)
	}
	return nil, fmt.Errorf("no playable AniNeko streams for episode %d: %w", episode.Number, errors.Join(failures...))
}

type embedTarget struct {
	url         string
	referer     string
	episode     int
	translation string
	quality     string
}

func (c *Client) resolveEmbed(ctx context.Context, host string, target embedTarget) (Stream, error) {
	if err := ctx.Err(); err != nil {
		return Stream{}, err
	}
	switch host {
	case "megaplay":
		return c.resolveMegaPlay(ctx, target)
	case "embedz":
		return c.resolveEmbedz(ctx, target)
	default:
		return Stream{}, errors.New("unsupported AniNeko embed host")
	}
}

// fetch returns a bounded 2xx response body and the final URL after redirects,
// which relative player resources must be resolved against.
func (c *Client) fetch(ctx context.Context, endpoint string, headers map[string]string) ([]byte, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, "", err
	}
	setHeaders(request, headers)
	response, err := c.http.Do(request)
	if err != nil {
		return nil, "", err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, maxBody+1))
	if err != nil {
		return nil, "", err
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return nil, "", fmt.Errorf("HTTP status %s: %s", response.Status, compactBody(body))
	}
	if len(body) > maxBody {
		return nil, "", errors.New("AniNeko response exceeds size limit")
	}
	return body, response.Request.URL.String(), nil
}

func setHeaders(request *http.Request, headers map[string]string) {
	request.Header.Set("User-Agent", userAgent)
	request.Header.Set("Accept", "text/html,application/json;q=0.9,*/*;q=0.8")
	for key, value := range headers {
		if value != "" {
			request.Header.Set(key, value)
		}
	}
}

func compactBody(body []byte) string {
	value := strings.Join(strings.Fields(string(body)), " ")
	if len(value) > 240 {
		return value[:240] + "..."
	}
	return value
}

func (c *Client) watchURL(slug string, number int) string {
	if number > 0 {
		return fmt.Sprintf("%s/watch/%s/ep-%d", c.base, url.PathEscape(slug), number)
	}
	return fmt.Sprintf("%s/watch/%s", c.base, url.PathEscape(slug))
}

func uniqueTitles(aliases []string) []string {
	seen := map[string]bool{}
	result := make([]string, 0, len(aliases))
	for _, alias := range aliases {
		alias = strings.TrimSpace(alias)
		key := normalizeTitle(alias)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		result = append(result, alias)
	}
	return result
}

func normalizeTitle(value string) string {
	var builder strings.Builder
	space := false
	for _, r := range strings.ToLower(value) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			if space && builder.Len() > 0 {
				builder.WriteByte(' ')
			}
			space = false
			builder.WriteRune(r)
		default:
			space = true
		}
	}
	return builder.String()
}
