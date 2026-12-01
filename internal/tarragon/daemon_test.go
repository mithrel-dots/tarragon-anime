package tarragon

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tarragon-anime/internal/anime"
)

type daemonHandler struct{}

func (daemonHandler) Request(_ context.Context, _, text string) Payload {
	return Payload{Results: []Result{{ID: "result", Label: text, Actions: []Action{{Name: "play"}}}}}
}

func (daemonHandler) Select(context.Context, Message) (bool, string) {
	return true, "Started playback"
}

func TestDaemonNDJSONContract(t *testing.T) {
	endpoint := filepath.Join(t.TempDir(), "plugins.sock")
	listener, err := net.Listen("unix", endpoint)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	ctx, cancel := context.WithCancel(t.Context())
	daemon := NewDaemon(endpoint, "anime", daemonHandler{}, log.New(io.Discard, "", 0))
	done := make(chan error, 1)
	go func() { done <- daemon.Run(ctx) }()
	conn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	scanner := bufio.NewScanner(conn)
	if !scanner.Scan() {
		t.Fatal("missing hello")
	}
	var hello Message
	if err := json.Unmarshal(scanner.Bytes(), &hello); err != nil {
		t.Fatal(err)
	}
	if hello.Type != "hello" || hello.Name != "anime" {
		t.Fatalf("hello = %#v", hello)
	}

	encoder := json.NewEncoder(conn)
	if err := encoder.Encode(Message{Type: "request", QueryID: "q1", Text: "frieren"}); err != nil {
		t.Fatal(err)
	}
	if !scanner.Scan() {
		t.Fatal("missing response")
	}
	var response struct {
		Type    string  `json:"type"`
		QueryID string  `json:"query_id"`
		Data    Payload `json:"data"`
	}
	if err := json.Unmarshal(scanner.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Type != "response" || response.QueryID != "q1" || response.Data.Results[0].Label != "frieren" {
		t.Fatalf("response = %#v", response)
	}

	if err := encoder.Encode(Message{Type: "select", QueryID: "q1", ResultID: "result", Action: "play", ActionID: "a1"}); err != nil {
		t.Fatal(err)
	}
	if !scanner.Scan() {
		t.Fatal("missing select_response")
	}
	var selected selectResponse
	if err := json.Unmarshal(scanner.Bytes(), &selected); err != nil {
		t.Fatal(err)
	}
	if selected.Type != "select_response" || selected.ActionID != "a1" || !selected.Success {
		t.Fatalf("select response = %#v", selected)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run() = %v", err)
	}
}

const daemonTestTimeout = 5 * time.Second

type daemonTestClient struct {
	conn    net.Conn
	scanner *bufio.Scanner
	encoder *json.Encoder
}

type daemonWireMessage struct {
	Type     string      `json:"type"`
	QueryID  string      `json:"query_id"`
	Data     Payload     `json:"data"`
	Live     bool        `json:"live"`
	Final    bool        `json:"final"`
	ActionID string      `json:"action_id"`
	Success  bool        `json:"success"`
	Message  string      `json:"message"`
	Next     *actionNext `json:"next"`
}

func startDaemonTestClient(t *testing.T, handler Handler) *daemonTestClient {
	t.Helper()
	endpoint := filepath.Join(t.TempDir(), "plugins.sock")
	listener, err := net.Listen("unix", endpoint)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	daemon := NewDaemon(endpoint, "anime", handler, log.New(io.Discard, "", 0))
	done := make(chan error, 1)
	go func() { done <- daemon.Run(ctx) }()
	conn, err := listener.Accept()
	if err != nil {
		cancel()
		listener.Close()
		t.Fatal(err)
	}
	if err := listener.Close(); err != nil {
		cancel()
		conn.Close()
		t.Fatal(err)
	}
	client := &daemonTestClient{conn: conn, scanner: bufio.NewScanner(conn), encoder: json.NewEncoder(conn)}
	if hello := readDaemonMessage(t, client); hello.Type != "hello" {
		t.Fatalf("hello type = %q", hello.Type)
	}
	t.Cleanup(func() {
		cancel()
		_ = conn.Close()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run() = %v", err)
			}
		case <-time.After(daemonTestTimeout):
			t.Error("Run() did not stop")
		}
	})
	return client
}

func sendDaemonMessage(t *testing.T, client *daemonTestClient, message Message) {
	t.Helper()
	if err := client.encoder.Encode(message); err != nil {
		t.Fatal(err)
	}
}

func readDaemonMessage(t *testing.T, client *daemonTestClient) daemonWireMessage {
	t.Helper()
	if err := client.conn.SetReadDeadline(time.Now().Add(daemonTestTimeout)); err != nil {
		t.Fatal(err)
	}
	if !client.scanner.Scan() {
		t.Fatalf("read daemon message: %v", client.scanner.Err())
	}
	var message daemonWireMessage
	if err := json.Unmarshal(client.scanner.Bytes(), &message); err != nil {
		t.Fatal(err)
	}
	return message
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(daemonTestTimeout):
		t.Fatal("timed out waiting for synchronization")
		var zero T
		return zero
	}
}

type rapidRequestHandler struct {
	started       chan string
	canceled      chan string
	releaseLatest chan struct{}
}

func (h *rapidRequestHandler) Request(ctx context.Context, _, text string) Payload {
	h.started <- text
	if text == "latest" {
		<-h.releaseLatest
	} else {
		<-ctx.Done()
		h.canceled <- text
	}
	return Payload{Results: []Result{{ID: text, Label: text, Actions: []Action{{Name: "play"}}}}}
}

func (*rapidRequestHandler) Select(context.Context, Message) (bool, string) {
	return true, "selected"
}

func TestDaemonEndCancelsOnlyNamedQuery(t *testing.T) {
	handler := &rapidRequestHandler{
		started:       make(chan string, 2),
		canceled:      make(chan string, 2),
		releaseLatest: make(chan struct{}),
	}
	release := sync.OnceFunc(func() { close(handler.releaseLatest) })
	defer release()
	client := startDaemonTestClient(t, handler)

	sendDaemonMessage(t, client, Message{Type: "request", QueryID: "first", Text: "first"})
	if started := receive(t, handler.started); started != "first" {
		t.Fatalf("first started request = %q", started)
	}
	sendDaemonMessage(t, client, Message{Type: "request", QueryID: "query-latest", Text: "latest"})
	if started := receive(t, handler.started); started != "latest" {
		t.Fatalf("second started request = %q", started)
	}
	sendDaemonMessage(t, client, Message{Type: "end", QueryID: "first"})
	if canceled := receive(t, handler.canceled); canceled != "first" {
		t.Fatalf("canceled request = %q", canceled)
	}
	release()
	response := readDaemonMessage(t, client)
	if response.Type != "response" || response.QueryID != "query-latest" || response.Data.Results[0].Label != "latest" {
		t.Fatalf("response = %#v", response)
	}

	sendDaemonMessage(t, client, Message{Type: "select", QueryID: "query-latest", ResultID: "latest", Action: "play"})
	if selected := readDaemonMessage(t, client); selected.Type != "select_response" || !selected.Success {
		t.Fatalf("message after latest response = %#v", selected)
	}
}

type boundedRequestHandler struct {
	active  atomic.Int32
	maximum atomic.Int32
	started chan struct{}
	release <-chan struct{}
	exited  chan string
}

func (h *boundedRequestHandler) Request(_ context.Context, _, text string) Payload {
	active := h.active.Add(1)
	for maximum := h.maximum.Load(); active > maximum && !h.maximum.CompareAndSwap(maximum, active); maximum = h.maximum.Load() {
	}
	h.started <- struct{}{}
	<-h.release
	h.active.Add(-1)
	h.exited <- text
	return Payload{Results: []Result{{ID: text, Label: text}}}
}

func (*boundedRequestHandler) Select(context.Context, Message) (bool, string) {
	return true, "selected"
}

func TestDaemonBoundsActiveRequests(t *testing.T) {
	const requestCount = maxConcurrentRequests * 3
	release := make(chan struct{})
	handler := &boundedRequestHandler{
		started: make(chan struct{}, requestCount),
		release: release,
		exited:  make(chan string, requestCount),
	}
	client := startDaemonTestClient(t, handler)
	for i := range maxConcurrentRequests {
		text := fmt.Sprintf("request-%d", i)
		sendDaemonMessage(t, client, Message{Type: "request", QueryID: text, Text: text})
		receive(t, handler.started)
	}
	for i := maxConcurrentRequests; i < requestCount; i++ {
		text := fmt.Sprintf("request-%d", i)
		sendDaemonMessage(t, client, Message{Type: "request", QueryID: text, Text: text})
	}
	select {
	case <-handler.started:
		t.Fatalf("more than %d request handlers started", maxConcurrentRequests)
	default:
	}
	if active := handler.active.Load(); active != maxConcurrentRequests {
		t.Fatalf("active handlers = %d, want %d", active, maxConcurrentRequests)
	}
	if maximum := handler.maximum.Load(); maximum != maxConcurrentRequests {
		t.Fatalf("maximum active handlers = %d, want %d", maximum, maxConcurrentRequests)
	}
	close(release)
	for {
		if exited := receive(t, handler.exited); exited == fmt.Sprintf("request-%d", requestCount-1) {
			break
		}
	}
	if maximum := handler.maximum.Load(); maximum > maxConcurrentRequests {
		t.Fatalf("maximum active handlers = %d, limit %d", maximum, maxConcurrentRequests)
	}
}

func TestDaemonKeepsReadingWhileWorkersAreSaturated(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	handler := &boundedRequestHandler{
		started: make(chan struct{}, maxTrackedQueries),
		release: release,
		exited:  make(chan string, maxTrackedQueries),
	}
	client := startDaemonTestClient(t, handler)
	for i := range maxConcurrentRequests {
		text := fmt.Sprintf("blocked-%d", i)
		sendDaemonMessage(t, client, Message{Type: "request", QueryID: text, Text: text})
		receive(t, handler.started)
	}
	// Every worker is now stuck inside a handler, so further requests must not
	// back up into the socket reader.
	for i := range maxTrackedQueries - maxConcurrentRequests {
		text := fmt.Sprintf("flood-%d", i)
		sendDaemonMessage(t, client, Message{Type: "request", QueryID: text, Text: text})
	}
	sendDaemonMessage(t, client, Message{Type: "request", QueryID: "overflow"})
	if reply := readDaemonMessage(t, client); reply.Type != "response" || reply.QueryID != "overflow" || len(reply.Data.Results) != 1 || reply.Data.Results[0].ID != "error" {
		t.Fatalf("overflow response = %#v", reply)
	}

	sendDaemonMessage(t, client, Message{Type: "select", QueryID: "flood-0", ResultID: "result"})
	if selection := readDaemonMessage(t, client); selection.Type != "select_response" || selection.Success {
		t.Fatalf("select response = %#v", selection)
	}
}

type queuedSelectionHandler struct {
	*Plugin
	blocked  chan struct{}
	release  chan struct{}
	selected chan Message
}

func (h *queuedSelectionHandler) Request(ctx context.Context, queryID, text string) Payload {
	if text == "hold" {
		h.blocked <- struct{}{}
		<-h.release
		return Payload{}
	}
	return h.Plugin.Request(ctx, queryID, text)
}

func (h *queuedSelectionHandler) Select(ctx context.Context, message Message) (bool, string) {
	h.selected <- message
	return h.Plugin.Select(ctx, message)
}

func TestDaemonRetainsAdvertisedActionsAcrossOverlappingQueries(t *testing.T) {
	logger := log.New(io.Discard, "", 0)
	handler := &queuedSelectionHandler{
		Plugin:   NewPlugin(&fakeAnimeService{}, "anime", logger),
		blocked:  make(chan struct{}, maxConcurrentRequests),
		release:  make(chan struct{}),
		selected: make(chan Message, 16),
	}
	client := startDaemonTestClient(t, handler)
	release := sync.OnceFunc(func() { close(handler.release) })
	defer release()

	request := func(queryID, text string) {
		t.Helper()
		sendDaemonMessage(t, client, Message{Type: "request", QueryID: queryID, Text: text})
	}
	readResponse := func(queryID string) {
		t.Helper()
		if reply := readDaemonMessage(t, client); reply.Type != "response" || reply.QueryID != queryID {
			t.Fatalf("response for %s = %#v", queryID, reply)
		}
	}
	selectResult := func(queryID, resultID, action string, success bool) {
		t.Helper()
		message := Message{Type: "select", QueryID: queryID, ResultID: resultID, Action: action}
		sendDaemonMessage(t, client, message)
		if reply := readDaemonMessage(t, client); reply.Type != "select_response" || reply.Success != success {
			t.Fatalf("selection %+v = %#v, want success %t", message, reply, success)
		}
		if success {
			selected := receive(t, handler.selected)
			selected.admitted, selected.target = false, selection{}
			if selected != message {
				t.Fatalf("dispatched %+v, want %+v", selected, message)
			}
		} else {
			select {
			case selected := <-handler.selected:
				t.Fatalf("rejected selection reached the plugin: %+v", selected)
			default:
			}
		}
	}

	request("q1", "play 154587 4")
	readResponse("q1")
	for i := range maxConcurrentRequests {
		request(fmt.Sprintf("held-%d", i), "hold")
		receive(t, handler.blocked)
	}
	request("q2", "play 154587 5")
	selectResult("q1", "episode:154587:4", "play", true)
	selectResult("q2", "episode:154587:5", "play", false)
	release()
	seen := make(map[string]bool)
	for range maxConcurrentRequests + 1 {
		reply := readDaemonMessage(t, client)
		if reply.Type != "response" || seen[reply.QueryID] {
			t.Fatalf("unexpected reply: %+v", reply)
		}
		seen[reply.QueryID] = true
	}
	if !seen["q2"] {
		t.Fatal("missing queued q2 response")
	}
	selectResult("q2", "episode:154587:4", "play", false)
	selectResult("q2", "episode:154587:5", "login", false)
	selectResult("q2", "episode:154587:5", "play", true)

	request("browse", "episodes 154587")
	readResponse("browse")
	selectResult("browse", "episode:154587:4", "play", true)
	request("search", "frieren")
	readResponse("search")
	selectResult("search", "media:154587", "resume", true)
	selectResult("search", "media:154587", "Episodes", false)
	request("account", "login")
	readResponse("account")
	selectResult("account", "auth:login", "login", true)
}

type orderedRequestHandler struct {
	started chan string
	first   chan struct{}
	second  chan struct{}
	exited  chan string
}

func (h *orderedRequestHandler) Request(_ context.Context, queryID, _ string) Payload {
	h.started <- queryID
	if queryID == "first" {
		<-h.first
	} else {
		<-h.second
	}
	h.exited <- queryID
	return Payload{Results: []Result{{ID: queryID, Label: queryID}}}
}

func (*orderedRequestHandler) Select(context.Context, Message) (bool, string) {
	return true, "selected"
}

func TestDaemonSendsOutOfOrderResponsesForOverlappingQueries(t *testing.T) {
	handler := &orderedRequestHandler{
		started: make(chan string, 2),
		first:   make(chan struct{}),
		second:  make(chan struct{}),
		exited:  make(chan string, 2),
	}
	client := startDaemonTestClient(t, handler)
	sendDaemonMessage(t, client, Message{Type: "request", QueryID: "first"})
	if started := receive(t, handler.started); started != "first" {
		t.Fatalf("first started request = %q", started)
	}
	sendDaemonMessage(t, client, Message{Type: "request", QueryID: "second"})
	if started := receive(t, handler.started); started != "second" {
		t.Fatalf("second started request = %q", started)
	}

	close(handler.second)
	if response := readDaemonMessage(t, client); response.Type != "response" || response.QueryID != "second" {
		t.Fatalf("latest response = %#v", response)
	}
	close(handler.first)
	for range 2 {
		receive(t, handler.exited)
	}
	if response := readDaemonMessage(t, client); response.Type != "response" || response.QueryID != "first" {
		t.Fatalf("first response = %#v", response)
	}
}

type concurrentResponseHandler struct {
	requestStarted chan struct{}
	release        chan struct{}
}

func (h *concurrentResponseHandler) Request(context.Context, string, string) Payload {
	close(h.requestStarted)
	<-h.release
	return Payload{Results: []Result{{ID: "result", Label: "result", Actions: []Action{{Name: "play"}}}}}
}

func (h *concurrentResponseHandler) Select(context.Context, Message) (bool, string) {
	return true, "selected"
}

func TestDaemonRejectsSelectionBeforeResponse(t *testing.T) {
	handler := &concurrentResponseHandler{
		requestStarted: make(chan struct{}),
		release:        make(chan struct{}),
	}
	client := startDaemonTestClient(t, handler)
	release := sync.OnceFunc(func() { close(handler.release) })
	defer release()
	sendDaemonMessage(t, client, Message{Type: "request", QueryID: "query"})
	receive(t, handler.requestStarted)
	selectResult := Message{Type: "select", QueryID: "query", ResultID: "result", Action: "play"}
	sendDaemonMessage(t, client, selectResult)
	if reply := readDaemonMessage(t, client); reply.Type != "select_response" || reply.Success {
		t.Fatalf("unpublished selection = %#v", reply)
	}
	release()

	if reply := readDaemonMessage(t, client); reply.Type != "response" || reply.QueryID != "query" {
		t.Fatalf("published response = %#v", reply)
	}
	sendDaemonMessage(t, client, selectResult)
	if reply := readDaemonMessage(t, client); reply.Type != "select_response" || !reply.Success {
		t.Fatalf("published selection = %#v", reply)
	}
}

type synchronousSelectHandler struct {
	selectStarted  chan struct{}
	releaseSelect  chan struct{}
	requestStarted chan struct{}
}

func (h *synchronousSelectHandler) Request(_ context.Context, queryID, _ string) Payload {
	if queryID == "query" {
		return Payload{Results: []Result{{ID: "result", Actions: []Action{{Name: "play"}}}}}
	}
	close(h.requestStarted)
	return Payload{Results: []Result{}}
}

func (h *synchronousSelectHandler) Select(context.Context, Message) (bool, string) {
	close(h.selectStarted)
	<-h.releaseSelect
	return true, "selected"
}

func TestDaemonProcessesQueriesDuringTaggedSelection(t *testing.T) {
	handler := &synchronousSelectHandler{
		selectStarted:  make(chan struct{}),
		releaseSelect:  make(chan struct{}),
		requestStarted: make(chan struct{}),
	}
	client := startDaemonTestClient(t, handler)
	release := sync.OnceFunc(func() { close(handler.releaseSelect) })
	defer release()
	sendDaemonMessage(t, client, Message{Type: "request", QueryID: "query"})
	if response := readDaemonMessage(t, client); response.Type != "response" || response.QueryID != "query" {
		t.Fatalf("request response = %#v", response)
	}
	sendDaemonMessage(t, client, Message{Type: "select", QueryID: "query", ResultID: "result", Action: "play", ActionID: "in-flight"})
	receive(t, handler.selectStarted)
	sendDaemonMessage(t, client, Message{Type: "request", QueryID: "next"})
	receive(t, handler.requestStarted)
	if response := readDaemonMessage(t, client); response.Type != "response" || response.QueryID != "next" {
		t.Fatalf("request response = %#v", response)
	}
	for range 2 {
		if progress := readDaemonMessage(t, client); progress.Type != "action_progress" || progress.ActionID != "in-flight" || progress.Message == "" {
			t.Fatalf("playback heartbeat = %#v", progress)
		}
	}
	release()
	if response := readDaemonMessage(t, client); response.Type != "select_response" || response.ActionID != "in-flight" || !response.Success {
		t.Fatalf("selection response = %#v", response)
	}
}

type playbackAdmissionHandler struct {
	started chan Message
	release chan struct{}
}

func (*playbackAdmissionHandler) Request(context.Context, string, string) Payload {
	return Payload{Results: []Result{{ID: "row", Actions: []Action{{Name: "play"}, {Name: "resume"}, {Name: "open"}}}}}
}

func (h *playbackAdmissionHandler) Select(ctx context.Context, message Message) (bool, string) {
	h.started <- message
	if message.ActionID != "first" {
		return true, "Done"
	}
	select {
	case <-h.release:
	case <-ctx.Done():
	}
	return false, "Playback failed"
}

func TestDaemonRejectsOverlappingPlaybackWhileOtherActionsRun(t *testing.T) {
	handler := &playbackAdmissionHandler{started: make(chan Message, 6), release: make(chan struct{})}
	client := startDaemonTestClient(t, handler)
	for _, id := range []string{"first-view", "other-view"} {
		sendDaemonMessage(t, client, Message{Type: "request", QueryID: id})
		if reply := readDaemonMessage(t, client); reply.Type != "response" || reply.QueryID != id {
			t.Fatalf("query response = %#v", reply)
		}
	}
	click := func(queryID, actionID, action string) {
		t.Helper()
		sendDaemonMessage(t, client, Message{Type: "select", QueryID: queryID, ResultID: "row", Action: action, ActionID: actionID})
	}
	final := func(id string, success bool) daemonWireMessage {
		t.Helper()
		for {
			reply := readDaemonMessage(t, client)
			if reply.Type == "action_progress" && reply.ActionID == "first" {
				continue
			}
			if reply.Type != "select_response" || reply.ActionID != id || reply.Success != success {
				t.Fatalf("outcome for %s = %#v", id, reply)
			}
			return reply
		}
	}
	click("first-view", "first", "play")
	if started := receive(t, handler.started); started.ActionID != "first" {
		t.Fatalf("started action = %#v", started)
	}
	click("other-view", "second", "resume")
	if reply := final("second", false); reply.Message != "Another playback is starting; try again" {
		t.Fatalf("overlapping playback response = %#v", reply)
	}
	click("other-view", "non-playback", "open")
	if started := receive(t, handler.started); started.ActionID != "non-playback" {
		t.Fatalf("started action = %#v", started)
	}
	final("non-playback", true)

	click("other-view", "default-play", "")
	final("default-play", false)
	close(handler.release)
	final("first", false)

	click("other-view", "retry", "resume")
	if started := receive(t, handler.started); started.ActionID != "retry" {
		t.Fatalf("started action = %#v", started)
	}
	final("retry", true)
}

type mutationHandler struct {
	daemonHandler
	started chan Message
	release map[string]chan struct{}
}

func (h *mutationHandler) Request(context.Context, string, string) Payload {
	return Payload{Results: []Result{{ID: "row", Actions: []Action{{Name: "watching", Type: "keep_open"}}}}}
}

func (h *mutationHandler) Select(ctx context.Context, message Message) (bool, string) {
	h.started <- message
	select {
	case <-ctx.Done():
	case <-h.release[message.ActionID]:
	}
	return message.ActionID != "a0", "Done"
}

func TestDaemonBoundsTaggedActionsAndRefreshesSuccessfulMutations(t *testing.T) {
	handler := &mutationHandler{started: make(chan Message, maxConcurrentActions), release: make(map[string]chan struct{})}
	for i := range maxConcurrentActions {
		handler.release[fmt.Sprintf("a%d", i)] = make(chan struct{})
	}
	client := startDaemonTestClient(t, handler)
	sendDaemonMessage(t, client, Message{Type: "request", QueryID: "list", Text: "watching"})
	if reply := readDaemonMessage(t, client); reply.Type != "response" {
		t.Fatalf("query response = %#v", reply)
	}
	for i := range maxConcurrentActions + 1 {
		id := fmt.Sprintf("a%d", i)
		sendDaemonMessage(t, client, Message{Type: "select", QueryID: "list", ResultID: "row", Action: "watching", ActionID: id})
		if i < maxConcurrentActions {
			if started := receive(t, handler.started); started.ActionID != id {
				t.Fatalf("started action = %#v", started)
			}
		}
	}
	if reply := readDaemonMessage(t, client); reply.Type != "select_response" || reply.ActionID != fmt.Sprintf("a%d", maxConcurrentActions) || reply.Success || reply.Next != nil {
		t.Fatalf("overflow action = %#v", reply)
	}
	sendDaemonMessage(t, client, Message{Type: "end", QueryID: "list"})
	for i := maxConcurrentActions - 1; i >= 0; i-- {
		id := fmt.Sprintf("a%d", i)
		close(handler.release[id])
		reply := readDaemonMessage(t, client)
		if reply.Type != "select_response" || reply.ActionID != id || reply.Success != (i != 0) {
			t.Fatalf("outcome for %s = %#v", id, reply)
		}
		if i != 0 && (reply.Next == nil || reply.Next.Type != "refresh") || i == 0 && reply.Next != nil {
			t.Fatalf("continuation for %s = %#v", id, reply.Next)
		}
	}
	sendDaemonMessage(t, client, Message{Type: "select", QueryID: "list", ResultID: "row", Action: "watching", ActionID: "ended"})
	if reply := readDaemonMessage(t, client); reply.Type != "select_response" || reply.ActionID != "ended" || reply.Success {
		t.Fatalf("ended action = %#v", reply)
	}
}

type liveHandler struct {
	daemonHandler
	changes chan struct{}
	stopped chan struct{}
	next    atomic.Int32
}

func (h *liveHandler) WatchChanges() (<-chan struct{}, func()) {
	return h.changes, func() { close(h.stopped) }
}

func (h *liveHandler) Request(_ context.Context, _, text string) Payload {
	if text != "" {
		return Payload{}
	}
	label := fmt.Sprintf("snapshot-%d", h.next.Add(1))
	return Payload{Results: []Result{{ID: "row", Label: label}}}
}

func TestDaemonLiveUpdatesEndPerQueryAndKeepCapacityBounded(t *testing.T) {
	handler := &liveHandler{changes: make(chan struct{}, 1), stopped: make(chan struct{})}
	client := startDaemonTestClient(t, handler)
	for i := range maxLiveQueries + 1 {
		id := fmt.Sprintf("live-%d", i)
		sendDaemonMessage(t, client, Message{Type: "request", QueryID: id})
		if reply := readDaemonMessage(t, client); reply.Type != "response" || reply.QueryID != id || reply.Live != (i < maxLiveQueries) {
			t.Fatalf("initial response = %#v", reply)
		}
	}
	sendDaemonMessage(t, client, Message{Type: "request", QueryID: "search", Text: "frieren"})
	if reply := readDaemonMessage(t, client); reply.Type != "response" || reply.Live {
		t.Fatalf("non-empty response = %#v", reply)
	}
	for i := 1; i < maxLiveQueries; i++ {
		sendDaemonMessage(t, client, Message{Type: "end", QueryID: fmt.Sprintf("live-%d", i)})
	}
	sendDaemonMessage(t, client, Message{Type: "request", QueryID: "live-0"})
	refresh := readDaemonMessage(t, client)
	if refresh.Type != "response" || refresh.QueryID != "live-0" || !refresh.Live {
		t.Fatalf("solicited refresh = %#v", refresh)
	}
	handler.changes <- struct{}{}
	if reply := readDaemonMessage(t, client); reply.Type != "live_update" || reply.QueryID != "live-0" || reply.Final ||
		reply.Data.Results[0].Label == refresh.Data.Results[0].Label {
		t.Fatalf("unpinned result replacement = %#v", reply)
	}
	sendDaemonMessage(t, client, Message{Type: "end", QueryID: "live-0"})
	receive(t, handler.stopped)
	sendDaemonMessage(t, client, Message{Type: "select", QueryID: "live-0", ResultID: "row", ActionID: "ended"})
	if reply := readDaemonMessage(t, client); reply.Type != "select_response" || reply.ActionID != "ended" || reply.Success {
		t.Fatalf("reply after ending live feed = %#v", reply)
	}
}

type refreshingLiveHandler struct {
	*liveHandler
	canceled chan struct{}
	release  chan struct{}
	started  chan struct{}
	count    atomic.Int32
}

func (h *refreshingLiveHandler) Request(ctx context.Context, queryID, text string) Payload {
	if h.count.Add(1) == 2 {
		close(h.started)
		<-ctx.Done()
		close(h.canceled)
		<-h.release
	}
	return h.liveHandler.Request(ctx, queryID, text)
}

func TestDaemonRefreshSupersedesInFlightLiveRebuild(t *testing.T) {
	handler := &refreshingLiveHandler{
		liveHandler: &liveHandler{changes: make(chan struct{}, 1), stopped: make(chan struct{})},
		canceled:    make(chan struct{}), release: make(chan struct{}), started: make(chan struct{}),
	}
	client := startDaemonTestClient(t, handler)
	release := sync.OnceFunc(func() { close(handler.release) })
	defer release()
	sendDaemonMessage(t, client, Message{Type: "request", QueryID: "live"})
	if reply := readDaemonMessage(t, client); reply.Type != "response" || !reply.Live {
		t.Fatalf("initial reply = %#v", reply)
	}
	handler.changes <- struct{}{}
	receive(t, handler.started)
	sendDaemonMessage(t, client, Message{Type: "request", QueryID: "live"})
	receive(t, handler.canceled)
	if count := handler.count.Load(); count != 2 {
		t.Fatalf("refresh raced with canceled rebuild; requests = %d", count)
	}
	release()
	if reply := readDaemonMessage(t, client); reply.Type != "response" || reply.QueryID != "live" || !reply.Live || reply.Data.Results[0].Label != "snapshot-3" {
		t.Fatalf("replayed reply = %#v", reply)
	}
}

type liveResumeService struct {
	fakeAnimeService
	changes        chan struct{}
	stopped        chan struct{}
	rebuilding     chan struct{}
	releaseRebuild chan struct{}
	resumedMedia   chan int
	snapshots      atomic.Int32
}

func (s *liveResumeService) WatchChanges() (<-chan struct{}, func()) {
	return s.changes, func() { close(s.stopped) }
}

func (s *liveResumeService) ContinueWatching(ctx context.Context, limit int) ([]anime.Resume, error) {
	if s.snapshots.Add(1) == 1 {
		return s.fakeAnimeService.ContinueWatching(ctx, limit)
	}
	close(s.rebuilding)
	<-s.releaseRebuild
	return nil, nil
}

func (s *liveResumeService) ResumeMedia(_ context.Context, mediaID int, _ string) error {
	s.resumedMedia <- mediaID
	return nil
}

type delayedResumeHandler struct {
	*Plugin
	started chan struct{}
	release chan struct{}
}

func (h *delayedResumeHandler) Select(ctx context.Context, message Message) (bool, string) {
	h.started <- struct{}{}
	<-h.release
	return h.Plugin.Select(ctx, message)
}

func TestDaemonAdmittedResumeSurvivesLiveReplacementAndEnd(t *testing.T) {
	service := &liveResumeService{
		changes: make(chan struct{}, 1), stopped: make(chan struct{}),
		rebuilding: make(chan struct{}), releaseRebuild: make(chan struct{}), resumedMedia: make(chan int, 1),
	}
	handler := &delayedResumeHandler{
		Plugin:  NewPlugin(service, "anime", log.New(io.Discard, "", 0)),
		started: make(chan struct{}, 2), release: make(chan struct{}),
	}
	client := startDaemonTestClient(t, handler)
	finishRebuild := sync.OnceFunc(func() { close(service.releaseRebuild) })
	finishResume := sync.OnceFunc(func() { close(handler.release) })
	defer finishRebuild()
	defer finishResume()

	sendDaemonMessage(t, client, Message{Type: "request", QueryID: "live"})
	const oldRow = "media:154587"
	if reply := readDaemonMessage(t, client); reply.Type != "response" || !reply.Live ||
		len(reply.Data.Results) != 2 || reply.Data.Results[0].ID != oldRow {
		t.Fatalf("initial snapshot = %#v", reply)
	}
	service.changes <- struct{}{}
	receive(t, service.rebuilding)
	resume := Message{Type: "select", QueryID: "live", ResultID: oldRow, Action: "resume"}
	sendDaemonMessage(t, client, resume)
	receive(t, handler.started)

	finishRebuild()
	if reply := readDaemonMessage(t, client); reply.Type != "live_update" || reply.QueryID != "live" ||
		len(reply.Data.Results) != 1 || reply.Data.Results[0].ID != "auth:login" {
		t.Fatalf("replacement snapshot = %#v", reply)
	}
	resume.ActionID = "stale"
	sendDaemonMessage(t, client, resume)
	if reply := readDaemonMessage(t, client); reply.Type != "select_response" || reply.ActionID != "stale" || reply.Success {
		t.Fatalf("selection from replacement snapshot = %#v", reply)
	}
	sendDaemonMessage(t, client, Message{Type: "end", QueryID: "live"})
	receive(t, service.stopped)

	finishResume()
	if reply := readDaemonMessage(t, client); reply.Type != "select_response" || !reply.Success {
		t.Fatalf("previously admitted selection = %#v", reply)
	}
	if mediaID := receive(t, service.resumedMedia); mediaID != 154587 {
		t.Fatalf("resumed AniList ID %d, want 154587", mediaID)
	}
}

type shutdownHandler struct {
	started  chan struct{}
	canceled chan struct{}
	release  <-chan struct{}
	exited   chan struct{}
}

func (h *shutdownHandler) Request(ctx context.Context, _, _ string) Payload {
	close(h.started)
	if h.release == nil {
		<-ctx.Done()
		close(h.canceled)
	} else {
		<-h.release
	}
	close(h.exited)
	return Payload{Results: []Result{}}
}

func (*shutdownHandler) Select(context.Context, Message) (bool, string) {
	return true, "selected"
}

func TestDaemonShutdownCancelsRequestsWithoutWaiting(t *testing.T) {
	t.Run("cancellable handler", func(t *testing.T) {
		handler := &shutdownHandler{
			started:  make(chan struct{}),
			canceled: make(chan struct{}),
			exited:   make(chan struct{}),
		}
		client, done := startShutdownDaemon(t, handler)
		sendDaemonMessage(t, client, Message{Type: "request", QueryID: "query"})
		receive(t, handler.started)
		if err := client.conn.Close(); err != nil {
			t.Fatal(err)
		}
		receive(t, handler.canceled)
		receive(t, handler.exited)
		if err := receive(t, done); err != nil {
			t.Fatalf("Run() = %v", err)
		}
	})

	t.Run("non-cooperative handler", func(t *testing.T) {
		release := make(chan struct{})
		handler := &shutdownHandler{
			started: make(chan struct{}),
			release: release,
			exited:  make(chan struct{}),
		}
		client, done := startShutdownDaemon(t, handler)
		sendDaemonMessage(t, client, Message{Type: "request", QueryID: "query"})
		receive(t, handler.started)
		if err := client.conn.Close(); err != nil {
			t.Fatal(err)
		}
		if err := receive(t, done); err != nil {
			t.Fatalf("Run() = %v", err)
		}
		close(release)
		receive(t, handler.exited)
	})
}

func startShutdownDaemon(t *testing.T, handler Handler) (*daemonTestClient, <-chan error) {
	t.Helper()
	endpoint := filepath.Join(t.TempDir(), "plugins.sock")
	listener, err := net.Listen("unix", endpoint)
	if err != nil {
		t.Fatal(err)
	}
	daemon := NewDaemon(endpoint, "anime", handler, log.New(io.Discard, "", 0))
	done := make(chan error, 1)
	go func() { done <- daemon.Run(context.Background()) }()
	conn, err := listener.Accept()
	if err != nil {
		listener.Close()
		t.Fatal(err)
	}
	if err := listener.Close(); err != nil {
		conn.Close()
		t.Fatal(err)
	}
	client := &daemonTestClient{conn: conn, scanner: bufio.NewScanner(conn), encoder: json.NewEncoder(conn)}
	if hello := readDaemonMessage(t, client); hello.Type != "hello" {
		t.Fatalf("hello type = %q", hello.Type)
	}
	return client, done
}
func TestInformationalAccountRowAllowsOnlyUnnamedSelection(t *testing.T) {
	payload := Payload{Results: []Result{{ID: "auth:status"}}}
	for _, action := range []string{"", "logout"} {
		_, offered := selectableAction(payload, Message{ResultID: "auth:status", Action: action})
		if offered != (action == "") {
			t.Errorf("action %q offered = %t", action, offered)
		}
	}
}
