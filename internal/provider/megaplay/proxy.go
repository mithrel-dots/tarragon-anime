package megaplay

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const maxProxyEntries = 32

type proxyEntry struct {
	playlists map[string]string // Local name to body; stream.m3u8 is the entry point.
	resources map[string]string
	headers   map[string]string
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
	relay := *client
	relay.Jar = nil
	p := &Proxy{client: &relay, baseURL: "http://" + listener.Addr().String(), entries: make(map[string]proxyEntry)}
	p.server = &http.Server{Handler: http.HandlerFunc(p.handle), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second, WriteTimeout: 45 * time.Second}
	go func() { _ = p.server.Serve(listener) }()
	return p, nil
}

// Publish adds a stream and returns its local entry point. Only the newest
// entries are kept. A cancelled lookup publishes nothing.
func (p *Proxy) Publish(ctx context.Context, playlists, resources, headers map[string]string) (string, error) {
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
	p.entries[token] = proxyEntry{maps.Clone(playlists), maps.Clone(resources), maps.Clone(headers)}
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
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, r.Method, endpoint, nil)
	if err != nil {
		http.Error(w, "invalid media request", http.StatusBadGateway)
		return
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
	if err != nil {
		http.Error(w, "media upstream unavailable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		http.Error(w, fmt.Sprintf("media upstream status %d", resp.StatusCode), http.StatusBadGateway)
		return
	}
	for _, key := range []string{"Content-Length", "Content-Range", "Accept-Ranges"} {
		if value := resp.Header.Get(key); value != "" {
			w.Header().Set(key, value)
		}
	}
	contentType := "video/mp2t"
	if strings.HasSuffix(parts[1], ".key") {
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
