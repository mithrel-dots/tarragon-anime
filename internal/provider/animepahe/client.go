package animepahe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/launcher"

	"tarragon-anime/internal/provider"
	"tarragon-anime/internal/provider/netguard"
	"tarragon-anime/internal/streamlog"
)

const (
	defaultBaseURL   = "https://animepahe.pw"
	userAgent        = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36"
	challengeTimeout = 20 * time.Second
)

var (
	buttonRE  = regexp.MustCompile(`(?is)<button\b[^>]*>`)
	attrRE    = regexp.MustCompile(`(?i)(data-src|data-audio|data-resolution)\s*=\s*["']([^"']*)["']`)
	packerRE  = regexp.MustCompile(`(?is)eval\(function\(p,a,c,k,e,d\).*?\}\('([^']*)',([0-9]+),([0-9]+),'([^']*)'`)
	m3u8RE    = regexp.MustCompile(`https?://[^\s"'\\]+\.m3u8[^\s"'\\]*`)
	kwikHosts = map[string]bool{"kwik.cx": true, "kwik.si": true, "kwik.click": true}
)

type Client struct {
	http *http.Client
	base string

	accessMu       chan struct{}
	solver         func(context.Context, string) ([]*http.Cookie, error)
	browserEnabled bool
}

var _ provider.Client = (*Client)(nil)

func NewClient(httpClient *http.Client) *Client {
	return NewClientWithBaseURL(httpClient, defaultBaseURL)
}

func NewClientWithBaseURL(httpClient *http.Client, baseURL string) *Client {
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	client := netguard.NewClient(httpClient)
	if client.Jar == nil {
		client.Jar, _ = cookiejar.New(nil)
	}
	return &Client{
		http:           client,
		base:           strings.TrimRight(baseURL, "/"),
		accessMu:       make(chan struct{}, 1),
		solver:         func(ctx context.Context, origin string) ([]*http.Cookie, error) { return solveChallenge(ctx, origin) },
		browserEnabled: true,
	}
}

// WithBrowser controls the optional challenge solver. Configure it before use;
// HTTP-only operation reports challenges without launching a separate Chromium.
func (c *Client) WithBrowser(enabled bool) *Client {
	c.browserEnabled = enabled
	return c
}

type searchResponse struct {
	Data []struct {
		ID      int    `json:"id"`
		Title   string `json:"title"`
		Session string `json:"session"`
	} `json:"data"`
}

type releaseResponse struct {
	CurrentPage int `json:"current_page"`
	LastPage    int `json:"last_page"`
	Data        []struct {
		Episode json.Number `json:"episode"`
		Session string      `json:"session"`
	} `json:"data"`
}

type searchItem struct {
	ID      int
	Title   string
	Session string
}

type animeRef struct {
	releaseID string
	session   string
}

func parseAnimeID(value string) animeRef {
	value = strings.TrimSpace(value)
	parts := strings.SplitN(value, ":", 2)
	if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
		if _, err := strconv.Atoi(parts[0]); err == nil {
			return animeRef{releaseID: parts[0], session: parts[1]}
		}
	}
	if _, err := strconv.Atoi(value); err == nil {
		return animeRef{releaseID: value}
	}
	return animeRef{session: value}
}

func (r animeRef) apiID() string {
	if r.session != "" {
		return r.session
	}
	return r.releaseID
}

func formatAnimeID(id int, session string) string {
	if id > 0 && session != "" {
		return fmt.Sprintf("%d:%s", id, session)
	}
	if session != "" {
		return session
	}
	return strconv.Itoa(id)
}

func (c *Client) Match(ctx context.Context, mediaID int, aliases []string, _ string) (provider.Anime, error) {
	matches := make(map[string]provider.Anime)
	for _, query := range uniqueTitles(aliases) {
		items, err := c.search(ctx, query)
		if err != nil {
			return provider.Anime{}, err
		}
		for _, item := range items {
			candidate := provider.Anime{ID: formatAnimeID(item.ID, item.Session), Name: item.Title, AniListID: mediaID}
			if candidate.ID != "" && normalizeTitle(candidate.Name) == normalizeTitle(query) {
				matches[candidate.ID] = candidate
			}
		}
		if len(matches) > 0 {
			break
		}
	}
	if len(matches) == 1 {
		for _, match := range matches {
			return match, nil
		}
	}
	if len(matches) > 1 {
		return provider.Anime{}, fmt.Errorf("AnimePahe match is ambiguous for AniList %d", mediaID)
	}
	return provider.Anime{}, fmt.Errorf("no conservative AnimePahe match for AniList %d", mediaID)
}

func (c *Client) search(ctx context.Context, query string) ([]searchItem, error) {
	body, err := c.get(ctx, c.base+"/api?m=search&q="+url.QueryEscape(query), false)
	if err != nil {
		return nil, fmt.Errorf("search AnimePahe: %w", err)
	}
	var payload searchResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("parse AnimePahe search: %w", err)
	}
	result := make([]searchItem, 0, len(payload.Data))
	for _, item := range payload.Data {
		result = append(result, searchItem{ID: item.ID, Title: item.Title, Session: item.Session})
	}
	return result, nil
}

func (c *Client) Episodes(ctx context.Context, anime provider.Anime, _ string) ([]provider.Episode, error) {
	ref := parseAnimeID(anime.ID)
	if ref.apiID() == "" {
		return nil, fmt.Errorf("AnimePahe provider id %q is invalid", anime.ID)
	}
	var result []provider.Episode
	seen := make(map[int]string)
	for page := 1; ; page++ {
		endpoint := fmt.Sprintf("%s/api?m=release&id=%s&sort=episode_asc&page=%d", c.base, url.QueryEscape(ref.apiID()), page)
		body, err := c.get(ctx, endpoint, false)
		if err != nil {
			return nil, fmt.Errorf("list AnimePahe episodes: %w", err)
		}
		var payload releaseResponse
		if err := json.Unmarshal(body, &payload); err != nil {
			return nil, fmt.Errorf("parse AnimePahe episodes: %w", err)
		}
		for _, item := range payload.Data {
			number, err := strconv.Atoi(item.Episode.String())
			if err != nil || number <= 0 || item.Session == "" {
				continue
			}
			if prior, found := seen[number]; found {
				if prior != item.Session {
					return nil, fmt.Errorf("AnimePahe episode %d has conflicting session ids", number)
				}
				continue
			}
			seen[number] = item.Session
			result = append(result, provider.Episode{ShowID: anime.ID, Number: number, Value: item.Session})
		}
		if payload.LastPage > 0 && payload.CurrentPage != page {
			return nil, fmt.Errorf("AnimePahe returned release page %d instead of %d", payload.CurrentPage, page)
		}
		if payload.LastPage == 0 || payload.CurrentPage >= payload.LastPage {
			break
		}
	}
	sort.SliceStable(result, func(i, j int) bool { return result[i].Number < result[j].Number })
	if len(result) == 0 {
		return nil, fmt.Errorf("AnimePahe returned no episodes")
	}
	return result, nil
}

func (c *Client) Streams(ctx context.Context, episode provider.Episode, translation, quality string) ([]provider.Stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ref := parseAnimeID(episode.ShowID)
	if ref.session == "" {
		return nil, fmt.Errorf("AnimePahe provider id %q is missing a session id", episode.ShowID)
	}
	if episode.Value == "" {
		return nil, fmt.Errorf("AnimePahe episode %d is missing a session id", episode.Number)
	}
	body, err := c.get(ctx, fmt.Sprintf("%s/play/%s/%s", c.base, ref.session, episode.Value), true)
	if err != nil {
		return nil, fmt.Errorf("load AnimePahe player page: %w", err)
	}
	links := parsePlayerLinks(string(body), translation, quality)
	if len(links) == 0 {
		return nil, fmt.Errorf("AnimePahe returned no %s streams for episode %d", translation, episode.Number)
	}
	seen := make(map[string]bool)
	var failures []error
	for _, link := range links {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if seen[link] {
			continue
		}
		seen[link] = true
		if !isKwikURL(link) {
			finish := streamlog.Start(ctx, fmt.Sprintf("source-%d", len(seen)), "resolve")
			finish("unavailable", "unsupported_source")
			continue
		}
		id := fmt.Sprintf("kwik-%d", len(seen))
		finish := streamlog.Start(ctx, id, "resolve")
		streamURL, err := c.extractKwik(ctx, link)
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		finish(streamlog.Outcome(ctx, err))
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err == nil {
			return []provider.Stream{{URL: streamURL, Headers: map[string]string{"Referer": kwikOrigin(link)}, Source: id}}, nil
		}
		failures = append(failures, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(failures) > 0 {
		return nil, fmt.Errorf("extract AnimePahe streams from Kwik: %w", errors.Join(failures...))
	}
	return nil, fmt.Errorf("AnimePahe returned no supported Kwik sources")
}

type playerLink struct {
	url string
	res int
}

func parsePlayerLinks(html, translation, quality string) []string {
	var sub, dub []playerLink
	for _, button := range buttonRE.FindAllString(html, -1) {
		attributes := make(map[string]string)
		for _, match := range attrRE.FindAllStringSubmatch(button, -1) {
			attributes[strings.ToLower(match[1])] = match[2]
		}
		// Keep unsupported URLs in preference order so Streams can log their
		// rejection without fetching them or reporting alternatives after a win.
		if strings.TrimSpace(attributes["data-src"]) == "" {
			continue
		}
		item := playerLink{url: attributes["data-src"]}
		item.res, _ = strconv.Atoi(attributes["data-resolution"])
		if strings.EqualFold(attributes["data-audio"], "eng") {
			dub = append(dub, item)
		} else {
			sub = append(sub, item)
		}
	}
	sort.SliceStable(sub, func(i, j int) bool { return sub[i].res > sub[j].res })
	sort.SliceStable(dub, func(i, j int) bool { return dub[i].res > dub[j].res })
	if strings.EqualFold(strings.TrimSpace(quality), "worst") {
		sort.SliceStable(sub, func(i, j int) bool { return sub[i].res < sub[j].res })
		sort.SliceStable(dub, func(i, j int) bool { return dub[i].res < dub[j].res })
	}
	selected := sub
	if strings.EqualFold(translation, "dub") {
		selected = dub
	}
	if wanted, err := strconv.Atoi(strings.TrimSuffix(strings.ToLower(strings.TrimSpace(quality)), "p")); err == nil && wanted > 0 && len(selected) > 0 {
		preferred := len(selected) - 1
		for i, link := range selected {
			if link.res <= wanted {
				preferred = i
				break
			}
		}
		selected = append(append([]playerLink(nil), selected[preferred:]...), selected[:preferred]...)
	}
	result := make([]string, 0, len(selected))
	for _, link := range selected {
		result = append(result, link.url)
	}
	return result
}

func isKwikURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || !strings.HasPrefix(parsed.Path, "/e/") {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	if kwikHosts[host] {
		return true
	}
	for known := range kwikHosts {
		if strings.HasSuffix(host, "."+known) {
			return true
		}
	}
	return false
}

func kwikOrigin(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return parsed.Scheme + "://" + parsed.Host + "/"
}

func (c *Client) extractKwik(ctx context.Context, link string) (string, error) {
	body, err := c.get(ctx, link, true)
	if err != nil {
		return "", err
	}
	for _, match := range packerRE.FindAllStringSubmatch(string(body), -1) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		base, _ := strconv.Atoi(match[2])
		count, _ := strconv.Atoi(match[3])
		words := strings.Split(match[4], "|")
		if base < 2 || base > 62 || count <= 0 || count > len(words) {
			continue
		}
		if streamURL := m3u8RE.FindString(unpackPacker(match[1], base, count, words)); streamURL != "" {
			if !netguard.SafeHandoff(streamURL) {
				return "", netguard.ErrDestination
			}
			return streamURL, nil
		}
	}
	return "", fmt.Errorf("m3u8 link not found in Kwik page")
}

func unpackPacker(value string, base, count int, words []string) string {
	if base < 2 || base > 62 || count <= 0 || count > len(words) {
		return ""
	}
	encode := func(value int) string {
		if value == 0 {
			return "0"
		}
		var result string
		for value > 0 {
			digit := value % base
			if digit > 35 {
				result = string(rune(digit+29)) + result
			} else {
				result = strconv.FormatInt(int64(digit), 36) + result
			}
			value /= base
		}
		return result
	}
	replacements := make(map[string]string, count)
	for index := count - 1; index >= 0; index-- {
		word := words[index]
		if word == "" {
			word = encode(index)
		}
		replacements[encode(index)] = word
	}
	return regexp.MustCompile(`[A-Za-z0-9_]+`).ReplaceAllStringFunc(value, func(word string) string {
		if replacement := replacements[word]; replacement != "" {
			return replacement
		}
		return word
	})
}

func (c *Client) get(ctx context.Context, endpoint string, page bool) ([]byte, error) {
	for attempt := 0; attempt < 2; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", userAgent)
		req.Header.Set("Referer", c.base+"/")
		if page {
			req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
		} else {
			req.Header.Set("Accept", "application/json, text/javascript, */*; q=0.01")
			req.Header.Set("X-Requested-With", "XMLHttpRequest")
		}
		resp, err := c.http.Do(req)
		if err != nil {
			return nil, err
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if isChallenge(resp, body) {
			if attempt == 1 {
				return nil, fmt.Errorf("AnimePahe request remains blocked by Cloudflare/DDoS challenge")
			}
			if err := c.bypass(ctx, endpoint); err != nil {
				return nil, err
			}
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("AnimePahe HTTP status %s", resp.Status)
		}
		return body, nil
	}
	return nil, fmt.Errorf("AnimePahe request failed")
}

func (c *Client) bypass(ctx context.Context, endpoint string) error {
	select {
	case c.accessMu <- struct{}{}:
		defer func() { <-c.accessMu }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !c.browserEnabled || c.solver == nil {
		return fmt.Errorf("AnimePahe Cloudflare/DDoS challenge requires browser clearance")
	}
	parsedEndpoint, err := url.Parse(endpoint)
	if err != nil || parsedEndpoint.Scheme == "" || parsedEndpoint.Host == "" {
		return fmt.Errorf("solve AnimePahe challenge: invalid challenged URL")
	}
	origin := parsedEndpoint.Scheme + "://" + parsedEndpoint.Host
	cookies, err := c.solver(ctx, origin)
	if err != nil {
		return fmt.Errorf("solve AnimePahe browser challenge: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(cookies) == 0 {
		return fmt.Errorf("solve AnimePahe browser challenge: no clearance cookies returned")
	}
	c.http.Jar.SetCookies(parsedEndpoint, cookies)
	return nil
}

func solveChallenge(ctx context.Context, baseURL string) ([]*http.Cookie, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var result []*http.Cookie
	ctx, cancel := context.WithTimeout(ctx, challengeTimeout)
	defer cancel()
	binary, ok := launcher.LookPath()
	if !ok {
		return nil, fmt.Errorf("Chromium executable not found; refusing managed browser download")
	}
	err := rod.Try(func() {
		browserLauncher := launcher.New().Bin(binary).Headless(true).Context(ctx).
			Set("user-agent", userAgent).
			Set("disable-features", "TranslateUI").
			Delete("disable-site-isolation-trials")
		defer func() {
			browserLauncher.Kill()
			browserLauncher.Cleanup()
		}()
		browser := rod.New().Context(ctx).ControlURL(browserLauncher.MustLaunch()).MustConnect()
		defer func() {
			closeCtx, stop := context.WithTimeout(context.Background(), 2*time.Second)
			defer stop()
			_ = browser.Context(closeCtx).Close()
		}()
		page := browser.Timeout(challengeTimeout).MustPage(strings.TrimRight(baseURL, "/") + "/")
		page.MustWaitLoad()
		for range 30 {
			info, err := page.Info()
			if err == nil && info.Title != "DDoS-Guard" && info.Title != "Just a moment..." && info.Title != "" {
				break
			}
			select {
			case <-ctx.Done():
				panic(ctx.Err())
			case <-time.After(500 * time.Millisecond):
			}
		}
		cookies, err := page.Cookies(nil)
		if err != nil {
			panic(err)
		}
		for _, cookie := range cookies {
			var expires time.Time
			if cookie.Expires > 0 {
				expires = time.Unix(int64(cookie.Expires), 0)
			}
			result = append(result, &http.Cookie{
				Name: cookie.Name, Value: cookie.Value, Domain: cookie.Domain, Path: cookie.Path,
				Secure: cookie.Secure, HttpOnly: cookie.HTTPOnly, Expires: expires,
			})
		}
	})
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return result, err
}

func isChallenge(resp *http.Response, body []byte) bool {
	value := strings.ToLower(string(body))
	server := strings.ToLower(resp.Header.Get("Server"))
	return strings.Contains(value, "ddos-guard") || strings.Contains(value, "checking your browser") ||
		strings.Contains(value, "just a moment") || strings.Contains(value, "/cdn-cgi/challenge-platform/") ||
		(resp.StatusCode == http.StatusForbidden && (strings.Contains(server, "ddos-guard") || strings.Contains(server, "cloudflare")))
}

func uniqueTitles(values []string) []string {
	seen := make(map[string]bool)
	var result []string
	for _, value := range values {
		normalized := normalizeTitle(value)
		if normalized == "" || seen[normalized] {
			continue
		}
		seen[normalized] = true
		result = append(result, strings.TrimSpace(value))
	}
	return result
}

func normalizeTitle(value string) string {
	var words []string
	var word strings.Builder
	flush := func() {
		if word.Len() > 0 {
			words = append(words, word.String())
			word.Reset()
		}
	}
	for _, r := range strings.ToLower(value) {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			word.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return strings.Join(words, " ")
}
