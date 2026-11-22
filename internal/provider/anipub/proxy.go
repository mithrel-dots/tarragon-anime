package anipub

import (
	"context"
	"errors"

	"tarragon-anime/internal/provider/megaplay"
)

// Publication belongs to the client, not to the lookup context. Cancelling
// losing provider lookups must not stop the selected stream's local server.
func (c *Client) publish(ctx context.Context, playlists, resources, headers map[string]string, exact bool) (string, error) {
	c.proxyMu.Lock()
	defer c.proxyMu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if c.closed {
		return "", errors.New("AniPub client is closed")
	}
	if c.proxy == nil {
		proxy, err := megaplay.StartProxy(c.http)
		if err != nil {
			return "", err
		}
		c.proxy = proxy
	}
	return c.proxy.Publish(ctx, playlists, resources, headers, exact)
}

func (c *Client) Close() {
	c.proxyMu.Lock()
	c.closed = true
	p := c.proxy
	c.proxy = nil
	c.proxyMu.Unlock()
	if p != nil {
		p.Close()
	}
}
