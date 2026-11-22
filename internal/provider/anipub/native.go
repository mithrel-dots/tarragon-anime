package anipub

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"tarragon-anime/internal/provider/megaplay"
)

var embedRE = regexp.MustCompile(`(?i)<iframe\b[^>]*\bsrc\s*=\s*["']?([^\s"'<>]+)`)

var errMALIdentity = errors.New("AniPub player does not confirm the requested MAL episode")

func malPlayerURL(raw string, episode Episode, translation string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.EscapedPath() != fmt.Sprintf("/stream/mal/%s/%d/%s", episode.ShowID, episode.Number, translation) {
		return nil, errMALIdentity
	}
	// The player uses s to select a CDN; other parameters may change identity.
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(query) > 0 && (len(query) != 1 || len(query["s"]) != 1) {
		return nil, errMALIdentity
	}
	return u, nil
}

func (c *Client) playerEmbed(ctx context.Context, episode Episode, translation string) (embed, referer string, err error) {
	value := episode.Value
	exactMAL := strings.HasPrefix(value, "mal:")
	if exactMAL {
		value = strconv.Itoa(episode.Number)
	}
	watch := watchURL(c.base, episode.ShowID, value, translation)
	page, pageURL, err := c.resource(ctx, watch, map[string]string{"Referer": c.base + "/"})
	if err != nil {
		return "", "", fmt.Errorf("load AniPub player: %w", err)
	}
	if exactMAL && pageURL != watch {
		return "", "", errMALIdentity
	}
	match := embedRE.FindStringSubmatch(string(page))
	if match == nil {
		return "", "", errors.New("AniPub player iframe not found")
	}
	embed, err = megaplay.ResourceURL(pageURL, html.UnescapeString(match[1]))
	if err == nil && exactMAL {
		_, err = malPlayerURL(embed, episode, translation)
	}
	return embed, pageURL, err
}

// MegaPlay publishes its source cipher in the player's current JavaScript; the
// shared adapter refuses an unfamiliar player, and the optional browser
// fallback can still resolve the site's own player.
func (c *Client) nativeStreams(ctx context.Context, episode Episode, translation, quality string) ([]Stream, error) {
	embed, referer, err := c.playerEmbed(ctx, episode, translation)
	if err != nil {
		return nil, err
	}
	page, finalEmbed, err := c.resource(ctx, embed, map[string]string{"Referer": referer})
	if err != nil {
		return nil, fmt.Errorf("load MegaPlay embed: %w", err)
	}
	fetch := c.resource
	exact := strings.HasPrefix(episode.Value, "mal:")
	if exact {
		initial, _ := url.Parse(embed) // playerEmbed already validated this URL.
		final, err := malPlayerURL(finalEmbed, episode, translation)
		if err != nil || initial.Scheme != final.Scheme || !strings.EqualFold(initial.Host, final.Host) {
			return nil, errMALIdentity
		}
		fetch = c.exactResource
	}
	source, err := megaplay.ResolveSource(ctx, fetch, page, finalEmbed, translation, userAgent)
	if err != nil {
		return nil, err
	}
	stream := Stream{URL: source.URL, Source: "native", Headers: source.Headers, Subtitle: source.Subtitle}
	stream, err = c.prepareStream(ctx, stream, quality, translation, source.Cipher, exact)
	if err != nil {
		return nil, err
	}
	return []Stream{stream}, nil
}

// prepareStream selects the requested rendition and audio, then publishes the
// normalized playlists through the client's loopback proxy.
func (c *Client) prepareStream(ctx context.Context, stream Stream, quality, translation string, codec *megaplay.Cipher, exact bool) (Stream, error) {
	fetch := c.resource
	if exact {
		fetch = c.exactResource
	}
	playlists, resources, err := megaplay.Prepare(ctx, fetch, stream.URL, stream.Headers, quality, translation, codec, exact)
	if err != nil {
		return Stream{}, err
	}
	if exact && stream.Subtitle != "" {
		resources["subtitle"] = stream.Subtitle
	}
	stream.URL, err = c.publish(ctx, playlists, resources, stream.Headers, exact)
	if err == nil && exact && stream.Subtitle != "" {
		stream.Subtitle = strings.TrimSuffix(stream.URL, "stream.m3u8") + "subtitle"
	}
	return stream, err
}

// A source request or media playlist redirect can replace the episode chosen by the verified player.
func (c *Client) exactResource(ctx context.Context, endpoint string, headers map[string]string) ([]byte, string, error) {
	body, finalURL, err := c.resource(ctx, endpoint, headers)
	if err == nil && finalURL != endpoint {
		return nil, "", errMALIdentity
	}
	return body, finalURL, err
}

func (c *Client) resource(ctx context.Context, endpoint string, headers map[string]string) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", userAgent)
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("AniPub resource HTTP status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, "", err
	}
	if len(body) > maxBody {
		return nil, "", errors.New("AniPub resource exceeds size limit")
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	return body, resp.Request.URL.String(), nil
}
