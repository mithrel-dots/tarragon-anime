//go:build live

package providertest

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// ReadPlaybackAsset reads a published file from the caller's own loopback
// listener. The origin must come from the listener, not the stream URL.
func ReadPlaybackAsset(ctx context.Context, origin, endpoint, filename string) ([]byte, error) {
	path, owned := strings.CutPrefix(endpoint, origin+"/")
	token, named := strings.CutSuffix(path, "/"+filename)
	if !owned || !named || len(token) != 32 {
		return nil, errors.New("URL does not name this listener's playback asset")
	}
	if _, err := hex.DecodeString(token); err != nil {
		return nil, errors.New("invalid playback token")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if req.URL.Scheme != "http" || req.URL.Hostname() != "127.0.0.1" || req.URL.User != nil {
		return nil, errors.New("playback listener is not local HTTP")
	}
	client := &http.Client{
		Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("playback asset HTTP status %d", resp.StatusCode)
	}
	const maxBody = 4 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxBody {
		return nil, errors.New("playback asset exceeds size limit")
	}
	return body, ctx.Err()
}
