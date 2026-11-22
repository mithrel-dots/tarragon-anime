//go:build live

package browser

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/proto"
)

func TestLiveLocalIsolatedFrameCapture(t *testing.T) {
	var middle, local string
	var coveredClicks atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		mode := r.URL.Query().Get("mode")
		switch r.URL.Path {
		case "/watch":
			fmt.Fprintf(w, `<!doctype html><iframe id="wrapper" style="margin:20px;width:560px;height:410px" src="/wrapper?mode=%s"></iframe>`, mode)
			if mode == "covered" {
				io.WriteString(w, `<div style="position:fixed;inset:0;z-index:1" onclick="fetch('/unexpected')"></div>`)
			}
		case "/wrapper":
			fmt.Fprintf(w, `<!doctype html><iframe id="embed" style="margin:50px;width:400px;height:260px" src="%s/middle?mode=%s"></iframe>`, middle, mode)
		case "/middle":
			fmt.Fprintf(w, `<iframe id="player" style="margin:20px" src="%s/player?mode=%s"></iframe>`, local, mode)
		case "/player":
			fmt.Fprintf(w, `<!doctype html><video hidden></video>
<button id="play" onclick="if (event.isTrusted) media()">Play</button>
<script>
const mode = %q;
function media() {
  if (mode === 'covered') fetch('/unexpected');
  return fetch('/redirect', {headers:{Authorization:'fixture'}});
}
if (!mode) media();
</script>`, mode)
		case "/unexpected":
			coveredClicks.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case "/redirect":
			http.Redirect(w, r, "/episode.m3u8", http.StatusFound)
		case "/episode.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:1\n#EXTINF:1.0,\nepisode.ts\n#EXT-X-ENDLIST\n")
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
		isolatedMiddle = isolatedMiddle || info.URL == middle+"/middle?mode="
		isolatedPlayer = isolatedPlayer || info.URL == local+"/player?mode="
	}
	if !isolatedMiddle || !isolatedPlayer {
		t.Fatalf("missing isolated iframe target: embed=%t player=%t", isolatedMiddle, isolatedPlayer)
	}
	if err := page.Close(); err != nil {
		t.Fatal(err)
	}
	req := Request{
		PageURL: watch,
		Accept:  func(c Candidate) bool { return strings.HasSuffix(c.URL, "/episode.m3u8") },
		Settle:  100 * time.Millisecond,
	}
	for _, mode := range []string{"", "click", "covered"} {
		t.Run("mode="+mode, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), noMediaGrace+8*time.Second)
			defer cancel()
			req := req
			if mode != "" {
				req.PageURL += "?mode=" + mode
				req.PlayButtonPath = []string{"iframe#wrapper", "iframe#embed", "iframe#player", "button#play"}
			}
			found, err := eng.capture(ctx, req)
			if mode == "covered" {
				if !errors.Is(err, ErrClickFailed) || len(found) != 0 || coveredClicks.Load() != 0 {
					t.Fatalf("covered frame: found=%+v err=%v clicks=%d", found, err, coveredClicks.Load())
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(found) != 1 || found[0].Status != http.StatusOK || found[0].Bytes == 0 ||
				found[0].MIME != "application/vnd.apple.mpegurl" || found[0].Headers["Authorization"] != "fixture" {
				t.Fatalf("unexpected isolated frame capture: %+v", found)
			}
		})
	}
}
