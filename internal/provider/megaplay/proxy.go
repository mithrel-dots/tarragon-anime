package megaplay

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"tarragon-anime/internal/provider/netguard"
)

const maxProxyEntries = 32

type proxyEntry struct {
	playlists map[string]string // Local name to body; stream.m3u8 is the entry point.
	resources map[string]string
	headers   map[string]string
	exact     bool
}

// Proxy serves published playlists from loopback and relays only the media
// they name, with the correct MIME types and the stream's playback context.
type Proxy struct {
	client  *http.Client
	server  *http.Server
	baseURL string
	mu      sync.RWMutex
	entries map[string]proxyEntry
	order   []string
}

// StartProxy listens on a loopback port. Media requests use a copy of client
// without its cookie jar: playback never needs catalogue or player cookies.
func StartProxy(client *http.Client) (*Proxy, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	relay := netguard.NewClient(client)
	relay.Jar = nil
	p := &Proxy{client: relay, baseURL: "http://" + listener.Addr().String(), entries: make(map[string]proxyEntry)}
	p.server = &http.Server{Handler: http.HandlerFunc(p.handle), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second, WriteTimeout: 45 * time.Second}
	go func() { _ = p.server.Serve(listener) }()
	return p, nil
}

// Publish adds a stream and returns its local entry point. Only the newest
// entries are kept. A cancelled lookup publishes nothing. Exact entries reject
// upstream changes to the requested resource URL.
func (p *Proxy) Publish(ctx context.Context, playlists, resources, headers map[string]string, exact bool) (string, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	token := hex.EncodeToString(random[:])
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	p.entries[token] = proxyEntry{maps.Clone(playlists), maps.Clone(resources), maps.Clone(headers), exact}
	p.order = append(p.order, token)
	for len(p.order) > maxProxyEntries {
		delete(p.entries, p.order[0])
		p.order = p.order[1:]
	}
	return p.baseURL + "/" + token + "/stream.m3u8", nil
}

// Close stops serving every published stream.
func (p *Proxy) Close() {
	_ = p.server.Close()
}

func (p *Proxy) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if len(parts) != 2 {
		http.NotFound(w, r)
		return
	}
	p.mu.RLock()
	entry, ok := p.entries[parts[0]]
	p.mu.RUnlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	if playlist, ok := entry.playlists[parts[1]]; ok {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Cache-Control", "no-store")
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, playlist)
		}
		return
	}
	endpoint := entry.resources[parts[1]]
	if endpoint == "" {
		http.NotFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	resp, err := p.fetch(ctx, r, endpoint, entry)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for _, key := range []string{"Content-Length", "Content-Range", "Accept-Ranges"} {
		if value := resp.Header.Get(key); value != "" {
			w.Header().Set(key, value)
		}
	}
	contentType := "video/mp2t"
	if strings.HasSuffix(parts[1], ".key") || parts[1] == "subtitle" {
		contentType = "application/octet-stream"
	} else if strings.HasSuffix(parts[1], ".mp4") || strings.HasSuffix(parts[1], ".m4s") {
		contentType = "video/mp4"
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(resp.StatusCode)
	if r.Method == http.MethodGet {
		_, _ = io.Copy(w, resp.Body)
	}
}

// retryDelays space out retries of a failed segment. MegaPlay's CDN refuses
// bursts of requests, and FFmpeg skips a segment that keeps failing, so a
// player prefetching ahead would otherwise reach a premature end of file.
var retryDelays = []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}

func (p *Proxy) fetch(ctx context.Context, r *http.Request, endpoint string, entry proxyEntry) (*http.Response, error) {
	var last error
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, r.Method, endpoint, nil)
		if err != nil {
			return nil, fmt.Errorf("invalid media request")
		}
		for _, key := range []string{"Referer", "Origin", "User-Agent"} {
			if value := entry.headers[key]; value != "" {
				req.Header.Set(key, value)
			}
		}
		if value := r.Header.Get("Range"); value != "" {
			req.Header.Set("Range", value)
		}
		resp, err := p.client.Do(req)
		switch {
		case errors.Is(err, netguard.ErrDestination):
			return nil, netguard.ErrDestination
		case err != nil:
			last = fmt.Errorf("media upstream unavailable")
		case entry.exact && (resp.Request == nil || resp.Request.URL.String() != endpoint):
			resp.Body.Close()
			return nil, errors.New("exact media resource URL changed")
		case resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent:
			return resp, nil
		default:
			resp.Body.Close()
			last = fmt.Errorf("media upstream status %d", resp.StatusCode)
			if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
				return nil, last
			}
		}
		if attempt >= len(retryDelays) {
			return nil, last
		}
		select {
		case <-ctx.Done():
			return nil, last
		case <-time.After(retryDelays[attempt]):
		}
	}
}
