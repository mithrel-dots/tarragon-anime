package browser

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/cdp"
	"github.com/go-rod/rod/lib/proto"
)

func TestObserverDropsDetachedFrameWithoutRodState(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	client := captureEventCDP{events: make(chan *cdp.Event, 6)}
	defer close(client.events)
	var setup []string
	client.call = func(_ context.Context, method string, _ interface{}) ([]byte, error) {
		if method != "Target.setDiscoverTargets" {
			setup = append(setup, method)
		}
		return []byte(`{}`), nil
	}
	b := rod.New().Context(ctx).Client(client)
	if err := b.Connect(); err != nil {
		t.Fatal(err)
	}
	rootSeen := make(chan struct{}, 1)
	col := newCollector(Request{Accept: func(c Candidate) bool {
		if c.URL == "http://localhost/root.mp4" {
			rootSeen <- struct{}{}
		}
		return true
	}})
	errs := make(chan error, 1)
	done := make(chan struct{})
	events := b.Event()
	go func() {
		defer close(done)
		observeNetwork(ctx, client, "root", events, col, errs)
	}()
	for _, ev := range []*cdp.Event{
		{SessionID: "root", Method: "Target.attachedToTarget", Params: []byte(`{"sessionId":"child","waitingForDebugger":true}`)},
		{SessionID: "root", Method: "Target.detachedFromTarget", Params: []byte(`{"sessionId":"child"}`)},
		{SessionID: "child", Method: "Network.requestWillBeSent", Params: []byte(`{"requestId":"1","request":{"url":"http://localhost/detached.mp4"}}`)},
		{SessionID: "child", Method: "Network.responseReceived", Params: []byte(`{"requestId":"1","response":{"status":200}}`)},
		{SessionID: "root", Method: "Network.requestWillBeSent", Params: []byte(`{"requestId":"1","request":{"url":"http://localhost/root.mp4"}}`)},
		{SessionID: "root", Method: "Network.responseReceived", Params: []byte(`{"requestId":"1","response":{"status":200}}`)},
	} {
		client.events <- ev
	}
	select {
	case err := <-errs:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	case <-rootSeen:
	}
	cancel()
	<-done
	want := []string{"Network.enable", "Target.setAutoAttach", "Runtime.runIfWaitingForDebugger"}
	if !slices.Equal(setup, want) {
		t.Fatalf("child setup=%v, want %v", setup, want)
	}
	if len(col.pending) != 1 {
		t.Fatalf("observed %d requests, want only the root request", len(col.pending))
	}
	for _, req := range []proto.Request{&proto.NetworkEnable{}, &proto.TargetSetAutoAttach{}, &proto.RuntimeRunIfWaitingForDebugger{}} {
		if b.LoadState("child", req) {
			t.Errorf("Rod retained %s for detached session", req.ProtoReq())
		}
	}
}
