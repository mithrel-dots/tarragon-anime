package megaplay

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"tarragon-anime/internal/provider/netguard"
	"tarragon-anime/internal/provider/providertest"
)

func TestProxyRelaysOnlyPublishedMediaWithPlaybackContext(t *testing.T) {
	payload := bytes.Repeat([]byte{0x47}, 188*2)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Referer") != "https://megaplay.test/" || r.Header.Get("User-Agent") != "fixture-agent" || r.Header.Get("Origin") != "" {
			t.Errorf("playback context = %v", r.Header)
		}
		if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
			t.Error("playback leaked credentials")
		}
		if r.URL.Path == "/gone.jpg" {
			http.Error(w, "gone", http.StatusGone)
			return
		}
		if r.URL.Path == "/captions.vtt" {
			io.WriteString(w, "WEBVTT\n")
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		http.ServeContent(w, r, "segment.jpg", time.Time{}, bytes.NewReader(payload))
	}))
	defer upstream.Close()
	client := providertest.LocalClient(upstream)
	client.Jar, _ = cookiejar.New(nil)
	origin, _ := url.Parse(upstream.URL)
	client.Jar.SetCookies(origin, []*http.Cookie{{Name: "player", Value: "private"}})
	proxy, err := StartProxy(client)
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	if client.Jar == nil {
		t.Fatal("proxy changed the caller's client")
	}
	stream, err := proxy.Publish(t.Context(),
		map[string]string{"stream.m3u8": "master", "video.m3u8": "video"},
		map[string]string{"0.ts": upstream.URL + "/0.jpg", "1.key": upstream.URL + "/1.html", "2.mp4": upstream.URL + "/2.js", "3.ts": upstream.URL + "/gone.jpg", "subtitle": upstream.URL + "/captions.vtt"},
		map[string]string{"Referer": "https://megaplay.test/", "User-Agent": "fixture-agent", "Cookie": "private"}, true)
	if err != nil {
		t.Fatal(err)
	}
	local := strings.TrimSuffix(stream, "stream.m3u8")
	for _, test := range []struct {
		method, name, rangeHeader string
		status                    int
		contentType, body         string
	}{
		{http.MethodGet, "stream.m3u8", "", http.StatusOK, "application/vnd.apple.mpegurl", "master"},
		{http.MethodGet, "video.m3u8", "", http.StatusOK, "application/vnd.apple.mpegurl", "video"},
		{http.MethodGet, "0.ts", "bytes=0-187", http.StatusPartialContent, "video/mp2t", string(payload[:188])},
		{http.MethodHead, "0.ts", "", http.StatusOK, "video/mp2t", ""},
		{http.MethodGet, "1.key", "", http.StatusOK, "application/octet-stream", string(payload)},
		{http.MethodGet, "2.mp4", "", http.StatusOK, "video/mp4", string(payload)},
		{http.MethodGet, "subtitle", "", http.StatusOK, "application/octet-stream", "WEBVTT\n"},
		{http.MethodGet, "3.ts", "", http.StatusBadGateway, "", ""},
		{http.MethodGet, "4.ts", "", http.StatusNotFound, "", ""},
		{http.MethodPost, "0.ts", "", http.StatusMethodNotAllowed, "", ""},
		{http.MethodGet, "0.ts/extra", "", http.StatusNotFound, "", ""},
	} {
		req, _ := http.NewRequest(test.method, local+test.name, nil)
		if test.rangeHeader != "" {
			req.Header.Set("Range", test.rangeHeader)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != test.status || (test.contentType != "" && resp.Header.Get("Content-Type") != test.contentType) || (test.body != "" && string(body) != test.body) {
			t.Fatalf("%s %s: status=%d type=%q body=%d bytes", test.method, test.name, resp.StatusCode, resp.Header.Get("Content-Type"), len(body))
		}
	}
}

func TestProxyBoundsEntriesAndClose(t *testing.T) {
	proxy, err := StartProxy(http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	playlists := map[string]string{"stream.m3u8": "playlist"}
	resources := map[string]string{"segment.ts": proxy.baseURL + "/unknown"}
	var first, last string
	for i := 0; i <= maxProxyEntries; i++ {
		last, err = proxy.Publish(t.Context(), playlists, resources, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = last
		}
	}
	for _, test := range []struct {
		url    string
		status int
	}{{first, 404}, {last, 200}, {strings.TrimSuffix(last, "stream.m3u8") + "unknown.ts", 404}} {
		resp, err := http.Get(test.url)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != test.status {
			t.Fatalf("%s status=%d want=%d", test.url, resp.StatusCode, test.status)
		}
	}
	resp, err := http.Get(strings.TrimSuffix(last, "stream.m3u8") + "segment.ts")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusBadGateway || strings.TrimSpace(string(body)) != netguard.ErrDestination.Error() {
		t.Fatalf("blocked relay status=%d body=%q err=%v", resp.StatusCode, body, err)
	}
	proxy.Close()
	if _, err := http.Get(last); err == nil {
		t.Fatal("closed proxy kept serving")
	}
}

func TestPublishRechecksCancellationAfterLocking(t *testing.T) {
	proxy, err := StartProxy(http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	if _, err := proxy.Publish(t.Context(), map[string]string{"stream.m3u8": "winner"}, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	proxy.mu.Lock()
	done := make(chan error, 1)
	go func() {
		_, err := proxy.Publish(ctx, map[string]string{"stream.m3u8": "loser"}, nil, nil, false)
		done <- err
	}()
	cancel()
	proxy.mu.Unlock()
	if err := <-done; !errors.Is(err, context.Canceled) || len(proxy.entries) != 1 {
		t.Fatalf("cancelled publication changed the winner's entries: %v", err)
	}
}
