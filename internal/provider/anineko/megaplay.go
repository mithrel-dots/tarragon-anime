package anineko

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path"

	"tarragon-anime/internal/provider/megaplay"
)

// resolveMegaPlay follows the player's own source request. MegaPlay's stream
// routes end in the translation; a server listed under the wrong language is
// refused rather than played.
func (c *Client) resolveMegaPlay(ctx context.Context, target embedTarget) (Stream, error) {
	embedURL, err := url.Parse(target.url)
	if err != nil || path.Base(embedURL.Path) != target.translation {
		return Stream{}, errors.New("MegaPlay embed does not match the requested translation")
	}
	page, embed, err := c.fetch(ctx, target.url, map[string]string{"Referer": target.referer})
	if err != nil {
		return Stream{}, fmt.Errorf("load MegaPlay embed: %w", err)
	}
	source, err := megaplay.ResolveSource(ctx, c.fetch, page, embed, target.translation, userAgent)
	if err != nil {
		return Stream{}, err
	}
	playlists, resources, err := megaplay.Prepare(ctx, c.fetch, source.URL, source.Headers, target.quality, target.translation, source.Cipher, false)
	if err != nil {
		return Stream{}, err
	}
	local, err := c.publish(ctx, playlists, resources, source.Headers)
	if err != nil {
		return Stream{}, err
	}
	return Stream{URL: local, Headers: source.Headers, Subtitle: source.Subtitle}, nil
}
