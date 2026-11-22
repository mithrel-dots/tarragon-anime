package anineko

import (
	"context"
	"errors"

	"tarragon-anime/internal/provider/megaplay"
)

// Publication belongs to the client, not to the lookup context. Cancelling
// losing provider lookups must not stop the selected stream's local server.
func (c *Client) publish(ctx context.Context, playlists, resources, headers map[string]string) (string, error) {
	c.proxyMu.Lock()
	defer c.proxyMu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if c.closed {
		return "", errors.New("AniNeko client is closed")
	}
	if c.proxy == nil {
		proxy, err := megaplay.StartProxy(c.http)
		if err != nil {
			return "", err
		}
		c.proxy = proxy
	}
	return c.proxy.Publish(ctx, playlists, resources, headers, false)
}

// Close releases the local media proxy. A closed client publishes no streams.
func (c *Client) Close() {
	c.proxyMu.Lock()
	c.closed = true
	proxy := c.proxy
	c.proxy = nil
	c.proxyMu.Unlock()
	if proxy != nil {
		proxy.Close()
	}
}
