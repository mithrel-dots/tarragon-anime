package anineko

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"regexp"
	"strconv"

	"tarragon-anime/internal/provider/megaplay"
	"tarragon-anime/internal/provider/netguard"
)

var (
	iframeSourceRE   = regexp.MustCompile(`(?i)<iframe\b[^>]*\ssrc\s*=\s*["']([^"']+)["']`)
	canonicalRE      = regexp.MustCompile(`(?i)<link\b[^>]*\srel\s*=\s*["']canonical["'][^>]*>`)
	canonicalHrefRE  = regexp.MustCompile(`(?i)\shref\s*=\s*["']([^"']+)["']`)
	embedzEpisodeRE  = regexp.MustCompile(`(?i)-episode-(\d+)(?:[/?#]|$)`)
	videoSourceTagRE = regexp.MustCompile(`(?i)<source\b[^>]*>`)
	videoSourceSrcRE = regexp.MustCompile(`(?i)\ssrc\s*=\s*["']([^"']+)["']`)
	videoSourceMP4RE = regexp.MustCompile(`(?i)\stype\s*=\s*["']video/mp4["']`)
)

// resolveEmbedz reads the hard-subbed MP4 behind an Embedz page. Its
// canonical route names the episode; a different number is refused.
func (c *Client) resolveEmbedz(ctx context.Context, target embedTarget) (Stream, error) {
	page, embed, err := c.fetch(ctx, target.url, map[string]string{"Referer": target.referer})
	if err != nil {
		return Stream{}, fmt.Errorf("load Embedz page: %w", err)
	}
	if tag := canonicalRE.FindString(string(page)); tag != "" {
		if href := canonicalHrefRE.FindStringSubmatch(tag); href != nil {
			if match := embedzEpisodeRE.FindStringSubmatch(html.UnescapeString(href[1])); match != nil {
				if number, _ := strconv.Atoi(match[1]); number != target.episode {
					return Stream{}, fmt.Errorf("Embedz page is for episode %d, not %d", number, target.episode)
				}
			}
		}
	}
	frame := iframeSourceRE.FindStringSubmatch(string(page))
	if frame == nil {
		return Stream{}, errors.New("Embedz player frame not found")
	}
	playerURL, err := megaplay.ResourceURL(embed, html.UnescapeString(frame[1]))
	if err != nil {
		return Stream{}, err
	}
	player, playerURL, err := c.fetch(ctx, playerURL, map[string]string{"Referer": embed})
	if err != nil {
		return Stream{}, fmt.Errorf("load Embedz player: %w", err)
	}
	var mediaURL string
	for _, tag := range videoSourceTagRE.FindAllString(string(player), -1) {
		if src := videoSourceSrcRE.FindStringSubmatch(tag); src != nil && videoSourceMP4RE.MatchString(tag) {
			mediaURL, err = megaplay.ResourceURL(playerURL, html.UnescapeString(src[1]))
			if err != nil {
				return Stream{}, err
			}
			break
		}
	}
	if mediaURL == "" {
		return Stream{}, errors.New("unsupported Embedz player page")
	}
	headers := map[string]string{"Referer": playerURL, "User-Agent": userAgent}
	mediaURL, err = c.probeMP4(ctx, mediaURL, headers)
	if err != nil {
		return Stream{}, err
	}
	return Stream{URL: mediaURL, Headers: headers}, nil
}

// probeMP4 confirms that the player's file exists and is an MP4 before it can
// win the provider race. It returns the URL after redirects.
func (c *Client) probeMP4(ctx context.Context, endpoint string, headers map[string]string) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	setHeaders(request, headers)
	request.Header.Set("Range", "bytes=0-15")
	response, err := c.http.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusPartialContent {
		return "", fmt.Errorf("Embedz media HTTP status %d", response.StatusCode)
	}
	head := make([]byte, 8)
	if _, err := io.ReadFull(response.Body, head); err != nil || !bytes.Equal(head[4:8], []byte("ftyp")) {
		return "", errors.New("Embedz media is not an MP4 file")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	final := response.Request.URL.String()
	if !netguard.SafeHandoff(final) {
		return "", netguard.ErrDestination
	}
	return final, nil
}
