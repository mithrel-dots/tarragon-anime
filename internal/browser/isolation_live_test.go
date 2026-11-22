//go:build live

package browser

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/proto"
)

func TestLiveLocalIsolatedFrameCapture(t *testing.T) {
	var middle, local string
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/watch":
			fmt.Fprintf(w, `<iframe id="embed" src="%s/middle"></iframe>`, middle)
		case "/middle":
			fmt.Fprintf(w, `<iframe id="player" src="%s/player"></iframe>`, local)
		case "/player":
			io.WriteString(w, `<script>fetch('/redirect', {headers:{Authorization:'fixture'}})</script>`)
		case "/redirect":
			http.Redirect(w, r, "/episode.m3u8", http.StatusFound)
		case "/episode.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			io.WriteString(w, "#EXTM3U\n#EXTINF:1.0,\nepisode.ts\n#EXT-X-ENDLIST\n")
		default:
			http.NotFound(w, r)
		}
	}))
	middle = "http://" + server.Listener.Addr().String()
	local = strings.Replace(middle, "127.0.0.1", "localhost", 1)
	server.Start()
	t.Cleanup(server.Close)
	watch := local + "/watch"
	eng := localFallbackEngine(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	page, err := eng.browser.Context(ctx).Page(proto.TargetCreateTarget{URL: watch})
	if err != nil {
		t.Fatal(err)
	}
	if err := page.WaitLoad(); err != nil {
		t.Fatal(err)
	}
	targets, err := (proto.TargetGetTargets{Filter: proto.TargetTargetFilter{{Type: "iframe"}, {Exclude: true}}}).Call(eng.browser.Context(ctx))
	if err != nil {
		t.Fatal(err)
	}
	var isolatedMiddle, isolatedPlayer bool
	for _, info := range targets.TargetInfos {
		isolatedMiddle = isolatedMiddle || info.URL == middle+"/middle"
		isolatedPlayer = isolatedPlayer || info.URL == local+"/player"
	}
	if !isolatedMiddle || !isolatedPlayer {
		t.Fatalf("missing isolated iframe target: embed=%t player=%t", isolatedMiddle, isolatedPlayer)
	}
	if err := page.Close(); err != nil {
		t.Fatal(err)
	}
	found, err := eng.capture(ctx, Request{
		PageURL: watch,
		Accept:  func(c Candidate) bool { return strings.HasSuffix(c.URL, "/episode.m3u8") },
		Settle:  100 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].Status != http.StatusOK || found[0].Bytes == 0 ||
		found[0].MIME != "application/vnd.apple.mpegurl" || found[0].Headers["Authorization"] != "fixture" {
		t.Fatalf("unexpected isolated frame capture: %+v", found)
	}
}
