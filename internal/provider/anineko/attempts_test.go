package anineko

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"tarragon-anime/internal/streamlog"
)

type attemptTransport func(*http.Request) (*http.Response, error)

func (f attemptTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestStreamsAttemptLogsAndWinnerLifetime(t *testing.T) {
	for host, embeds := range map[string][2]string{
		"megaplay": {"https://megaplay.test/stream/s-2/9/sub?token=failure-secret", "https://megaplay.test/stream/s-2/7/sub?token=query-secret"},
		"embedz":   {"https://embedz.test/watch?v=1&token=failure-secret", "https://embedz.test/watch?v=1&token=query-secret"},
	} {
		t.Run(host, func(t *testing.T) {
			failure, winner := embeds[0], embeds[1]
			var server *httptest.Server
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/watch/show/ep-1" {
					io.WriteString(w, episodePage(1, serverGroup{"sub", []string{
						"https://unknown.test/secret?token=unsupported-secret", "https://unknown.test/secret?token=unsupported-secret",
						failure, failure, winner,
						"https://megaplay.test/stream/s-2/8/sub?never-attempted", "https://unknown.test/never-attempted",
					}}))
					return
				}
				if r.URL.Query().Get("token") == "failure-secret" {
					if r.Header.Get("Cookie") != "session=cookie-secret" {
						t.Errorf("missing fixture cookie: %q", r.Header.Get("Cookie"))
					}
					http.Error(w, "https://secret.test/?token=body-secret Authorization: Bearer header-secret Cookie: cookie-secret", http.StatusBadGateway)
					return
				}
				if strings.Contains(r.URL.RawQuery, "never-attempted") || (!serveMegaPlay(t, server, w, r) && !serveEmbedz(t, w, r)) {
					t.Errorf("unexpected request: %s", r.URL)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			jar, _ := cookiejar.New(nil)
			for _, origin := range []string{"https://megaplay.test", "https://embedz.test"} {
				cookieURL, _ := url.Parse(origin)
				jar.SetCookies(cookieURL, []*http.Cookie{{Name: "session", Value: "cookie-secret"}})
			}
			httpClient := &http.Client{Jar: jar, Transport: hostTransport{target: server.URL}}
			var logs bytes.Buffer
			logger := log.New(&logs, "", 0)
			client := NewClientWithBaseURL(httpClient, server.URL).WithLogger(logger)
			defer client.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx = streamlog.WithProvider(streamlog.WithResolution(ctx, logger, 123, 1, "sub"), "anineko")
			streams, err := client.Streams(ctx, Episode{ShowID: "show", Number: 1}, "sub", "best")
			if err != nil || len(streams) != 1 {
				t.Fatalf("Streams = %#v, %v", streams, err)
			}
			cancel()
			stream := streams[0]
			if stream.Source != "source-3" {
				t.Fatalf("unexpected winning metadata: %#v", stream)
			}
			for source, outcome := range map[string]string{
				"source-1": "unavailable reason=unsupported_source",
				"source-2": "failed reason=resolution_failed",
				"source-3": "resolved reason=-",
			} {
				prefix := "provider=anineko source=" + source + " stage=resolve status="
				if strings.Count(logs.String(), prefix+"started ") != 1 || strings.Count(logs.String(), prefix+outcome+" ") != 1 {
					t.Fatalf("missing or duplicate outcome for %s: %s", source, logs.String())
				}
			}
			if strings.Count(logs.String(), "stream_attempt ") != 6 {
				t.Fatalf("unexpected attempt logs: %s", logs.String())
			}
			for _, secret := range []string{"http://", "https://", "query-secret", "unsupported-secret", "failure-secret", "body-secret", "header-secret", "cookie-secret", "token=", "Authorization", "Cookie", userAgent} {
				if strings.Contains(logs.String(), secret) {
					t.Fatalf("logs leaked %q: %s", secret, logs.String())
				}
			}
			get := func(endpoint string) []byte {
				t.Helper()
				req, _ := http.NewRequest(http.MethodGet, endpoint, nil)
				for name, value := range stream.Headers {
					req.Header.Set(name, value)
				}
				resp, err := (&http.Client{Transport: hostTransport{target: server.URL}}).Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				if err != nil || resp.StatusCode != http.StatusOK {
					t.Fatalf("winner playback after lookup cancellation: status=%d err=%v", resp.StatusCode, err)
				}
				return body
			}
			if host == "megaplay" {
				if stream.Subtitle != "https://subs.test/71.vtt" {
					t.Fatalf("subtitle = %q", stream.Subtitle)
				}
				playlist := strings.Fields(string(get(stream.URL)))
				segmentURL := resolvePlaylistURL(stream.URL, playlist[len(playlist)-2])
				if body := get(segmentURL); !bytes.Equal(body, segmentPayload) {
					t.Fatalf("segment payload = %d bytes", len(body))
				}
			} else if body := get(stream.URL); !bytes.HasSuffix(body, segmentPayload) {
				t.Fatalf("media payload = %d bytes", len(body))
			}
			repeated, err := client.Streams(t.Context(), Episode{ShowID: "show", Number: 1}, "sub", "best")
			if err != nil || len(repeated) != 1 || repeated[0].Source != stream.Source {
				t.Fatalf("unstable winning Source: %#v, %v", repeated, err)
			}
		})
	}
}

func TestAttemptCancellationAndTimeout(t *testing.T) {
	for _, phase := range []string{"before", "source", "publish", "timeout"} {
		t.Run(phase, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			if phase == "timeout" {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, 250*time.Millisecond)
				defer stop()
			}
			var logs bytes.Buffer
			logger := log.New(&logs, "", 0)
			ctx = streamlog.WithProvider(streamlog.WithResolution(ctx, logger, 123, 1, "sub"), "anineko")
			calls := 0
			httpClient := &http.Client{Transport: attemptTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				body := ""
				switch r.URL.Path {
				case "/watch/show/ep-1":
					body = episodePage(1, serverGroup{"sub", []string{"https://megaplay.test/stream/s-2/1/sub?token=query-secret", "https://megaplay.test/stream/s-2/2/sub?never-attempted"}})
				case "/stream/s-2/1/sub":
					if phase == "timeout" {
						<-ctx.Done()
						return nil, ctx.Err()
					}
					if phase == "source" {
						cancel(streamlog.ErrWinnerSelected)
						return nil, errors.New("https://secret.test/?token=query-secret Cookie: cookie-secret")
					}
					body = `<script src="/lib/newclient.min.js"></script><div id="megaplay-player" data-id="11">`
				case "/lib/newclient.min.js":
					body = megaPlayScript
				case "/stream/getSourcesNew":
					file, _ := json.Marshal(map[string]string{"file": "https://media.test/secret/master.m3u8"})
					encoded, _ := json.Marshal(map[string]any{
						"enc":    encryptFixture(t, fixtureCipher(), string(file)),
						"tracks": []map[string]string{{"file": "https://subs.test/a.vtt", "label": "English", "kind": "captions"}},
					})
					body = string(encoded)
				case "/secret/master.m3u8":
					// Cancellation after the final upstream response must still
					// prevent a losing lookup from publishing a proxy entry.
					cancel(nil)
					body = "#EXTM3U\n#EXTINF:10,\nsegment.ts\n#EXT-X-ENDLIST\n"
				default:
					t.Errorf("unexpected request: %s", r.URL)
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})}
			client := NewClientWithBaseURL(httpClient, "https://anineko.test").WithLogger(logger)
			defer client.Close()
			if phase == "before" {
				cancel(nil)
			}
			streams, err := client.Streams(ctx, Episode{ShowID: "show", Number: 1}, "sub", "best")
			if len(streams) != 0 || !errors.Is(err, ctx.Err()) || ctx.Err() == nil {
				t.Fatalf("Streams = %#v, %v; ctx = %v", streams, err, ctx.Err())
			}
			if client.proxy != nil {
				t.Fatal("cancelled lookup created a proxy")
			}
			if phase == "before" {
				if calls != 0 || logs.Len() != 0 {
					t.Fatalf("pre-cancelled lookup did work: calls=%d logs=%s", calls, logs.String())
				}
				return
			}
			outcome := "cancelled reason=request_cancelled"
			if phase == "source" {
				outcome = "cancelled reason=winner_selected"
			} else if phase == "timeout" {
				outcome = "timeout reason=deadline_exceeded"
			}
			prefix := "source=source-1 stage=resolve status="
			if strings.Count(logs.String(), "stream_attempt ") != 2 || strings.Count(logs.String(), prefix+"started ") != 1 || strings.Count(logs.String(), prefix+outcome+" ") != 1 {
				t.Fatalf("expected exactly one terminal outcome: %s", logs.String())
			}
			for _, secret := range []string{"https://", "query-secret", "Cookie", "cookie-secret"} {
				if strings.Contains(logs.String(), secret) {
					t.Fatalf("logs leaked %q: %s", secret, logs.String())
				}
			}
		})
	}
}

func TestProxyRejectsCancelledPublicationWithoutAffectingWinner(t *testing.T) {
	client := NewClient(nil)
	defer client.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := client.publish(ctx, "playlist", nil, nil); !errors.Is(err, context.Canceled) || client.proxy != nil {
		t.Fatalf("cancelled lookup created a proxy: %v", err)
	}
	if _, err := client.publish(t.Context(), "winner", nil, nil); err != nil {
		t.Fatal(err)
	}
	proxy := client.proxy
	if _, err := client.publish(ctx, "cancelled", nil, nil); !errors.Is(err, context.Canceled) || len(proxy.entries) != 1 || client.proxy != proxy {
		t.Fatalf("cancelled lookup changed winner entries: %v", err)
	}
	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	proxy.mu.Lock()
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		close(started)
		_, err := client.publish(ctx, "cancelled", nil, nil)
		done <- err
	}()
	<-started
	cancel()
	proxy.mu.Unlock()
	if err := <-done; !errors.Is(err, context.Canceled) || len(proxy.entries) != 1 {
		t.Fatalf("publish did not recheck cancellation after locking: %v", err)
	}
}
