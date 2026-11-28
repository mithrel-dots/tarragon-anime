package tarragon

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"time"

	"tarragon-anime/internal/streamlog"
)

const (
	maxNDJSONLineSize     = 1 << 20
	maxConcurrentRequests = 4
	maxConcurrentActions  = 4
	maxTrackedQueries     = 128
	maxLiveQueries        = 32
	maxPendingReplies     = 64
	playbackProgressEvery = time.Second // Tarragon expires idle actions after 3 seconds.
)

type Handler interface {
	// Handlers must honor ctx cancellation for prompt resource release.
	// Run returns without waiting for non-cooperative handlers.
	Request(context.Context, string, string) Payload
	Select(context.Context, Message) (bool, string)
}

type changeWatcher interface {
	WatchChanges() (<-chan struct{}, func())
}

type queryForgetter interface {
	Forget(queryID string)
}

type Daemon struct {
	endpoint string
	name     string
	handler  Handler
	logger   *log.Logger
}

type queryState struct {
	message Message
	order   uint64
	pending bool // A solicited request is queued.
	live    bool
	dirty   bool
	hasFeed bool
	results Payload
}

type requestJob struct {
	query  *queryState
	cancel context.CancelFunc
	push   bool
}

type requestResult struct {
	job     *requestJob
	payload Payload
}

type actionEvent struct {
	progress *actionProgress
	final    selectResponse
	queryID  string
	playback bool
}

// The Run loop owns all connection state. Workers report completions without
// holding up the reader, and a single writer preserves the order of replies.
type daemonRun struct {
	*Daemon
	ctx    context.Context
	cancel context.CancelCauseFunc

	queries      map[string]*queryState
	active       map[string]*requestJob
	order        uint64
	requests     chan requestResult
	actions      chan actionEvent
	actionCount  int
	queryActions map[string]int

	playbackInFlight bool

	watch     <-chan struct{}
	stopWatch func()
	out       chan any
}

func NewDaemon(endpoint, name string, handler Handler, logger *log.Logger) *Daemon {
	return &Daemon{endpoint: endpoint, name: name, handler: handler, logger: logger}
}

func (d *Daemon) Run(ctx context.Context) error {
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", d.endpoint)
	if err != nil {
		return fmt.Errorf("connect Tarragon endpoint %s: %w", d.endpoint, err)
	}
	defer conn.Close()
	runCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stopClose := context.AfterFunc(runCtx, func() { _ = conn.Close() })
	defer stopClose()

	encoder := json.NewEncoder(conn)
	if err := encoder.Encode(Message{Type: "hello", Name: d.name}); err != nil {
		return fmt.Errorf("send Tarragon hello: %w", err)
	}
	d.logger.Printf("connected to %s", d.endpoint)

	run := daemonRun{
		Daemon: d, ctx: runCtx, cancel: cancel,
		queries: make(map[string]*queryState), active: make(map[string]*requestJob),
		requests:     make(chan requestResult, maxConcurrentRequests),
		actions:      make(chan actionEvent, maxPendingReplies),
		queryActions: make(map[string]int),
		out:          make(chan any, maxPendingReplies),
	}
	defer run.closeWatch()

	go func() {
		for {
			select {
			case <-runCtx.Done():
				return
			case reply := <-run.out:
				if err := encoder.Encode(reply); err != nil {
					cancel(fmt.Errorf("write Tarragon reply: %w", err))
					return
				}
			}
		}
	}()
	messages := make(chan Message)
	readErr := make(chan error, 1)
	go d.read(runCtx, conn, messages, readErr)

	for runCtx.Err() == nil {
		select {
		case <-runCtx.Done():
		case err := <-readErr:
			if runCtx.Err() == nil {
				return err
			}
		case message := <-messages:
			run.handle(message)
		case result := <-run.requests:
			run.complete(result)
		case event := <-run.actions:
			if event.progress != nil {
				if len(run.out) < cap(run.out)/2 {
					run.emit(*event.progress)
				}
			} else {
				run.actionCount--
				if event.playback {
					run.playbackInFlight = false
				}
				run.queryActions[event.queryID]--
				if run.queryActions[event.queryID] == 0 {
					delete(run.queryActions, event.queryID)
					if run.queries[event.queryID] == nil {
						run.forget(event.queryID)
					}
				}
				run.emit(event.final)
			}
		case _, open := <-run.watch:
			run.invalidate(open)
		}
		run.startRequests()
	}
	if ctx.Err() != nil {
		return nil
	}
	return context.Cause(runCtx)
}

func (r *daemonRun) emit(reply any) {
	select {
	case r.out <- reply:
	default:
		// A peer that stops draining replies must not block the reader.
		r.cancel(fmt.Errorf("Tarragon reply queue is full"))
	}
}

func (d *Daemon) read(ctx context.Context, conn net.Conn, messages chan<- Message, done chan<- error) {
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 64<<10), maxNDJSONLineSize)
	for scanner.Scan() {
		var message Message
		if err := json.Unmarshal(scanner.Bytes(), &message); err != nil {
			d.logger.Printf("invalid Tarragon message: %v", err)
			continue
		}
		select {
		case messages <- message:
		case <-ctx.Done():
			return
		}
	}
	var err error
	if scanner.Err() != nil {
		err = fmt.Errorf("read Tarragon messages: %w", scanner.Err())
	}
	done <- err
}

func (r *daemonRun) handle(message Message) {
	switch message.Type {
	case "request":
		if message.QueryID != "" {
			r.request(message)
		}
	case "end":
		r.end(message.QueryID)
	case "select":
		r.selectResult(message)
	default:
		r.logger.Printf("unsupported Tarragon message type=%q", message.Type)
	}
}

func (r *daemonRun) request(message Message) {
	id := message.QueryID
	query := r.queries[id]
	if query == nil && len(r.queries) == maxTrackedQueries {
		var oldest *queryState
		for _, candidate := range r.queries {
			if candidate.live || candidate.pending || r.active[candidate.message.QueryID] != nil {
				continue
			}
			if oldest == nil || candidate.order < oldest.order {
				oldest = candidate
			}
		}
		if oldest == nil {
			r.emit(response{Type: "response", QueryID: id, Data: errorPayload(fmt.Errorf("too many active anime queries; try again"))})
			return
		}
		r.end(oldest.message.QueryID)
	}
	if job := r.active[id]; job != nil {
		job.cancel()
	}
	if query != nil && query.message.Text != message.Text {
		r.end(id)
		query = nil
	}
	if query == nil {
		query = &queryState{}
		r.queries[id] = query
	}
	r.order++
	query.message, query.order = message, r.order
	query.pending, query.dirty = true, false
	if !query.live && strings.TrimSpace(message.Text) == "" {
		r.admitLive(query)
	}
}

func (r *daemonRun) end(id string) {
	if r.queries[id] == nil {
		return
	}
	delete(r.queries, id)
	if job := r.active[id]; job != nil {
		job.cancel()
	}
	if r.queryActions[id] == 0 {
		r.forget(id)
	}
	for _, query := range r.queries {
		if query.live {
			return
		}
	}
	r.closeWatch()
}

func (r *daemonRun) forget(id string) {
	if handler, ok := r.handler.(queryForgetter); ok {
		handler.Forget(id)
	}
}

func (r *daemonRun) startRequests() {
	for len(r.active) < maxConcurrentRequests && r.ctx.Err() == nil {
		var next *queryState
		for id, query := range r.queries {
			if r.active[id] != nil || (!query.pending && !query.dirty) {
				continue
			}
			if next == nil || query.pending && !next.pending || query.pending == next.pending && query.order < next.order {
				next = query
			}
		}
		if next == nil {
			return
		}
		ctx, cancel := context.WithCancel(r.ctx)
		job := &requestJob{query: next, cancel: cancel, push: !next.pending}
		message := next.message
		next.pending, next.dirty = false, false
		// Keep this slot until the worker returns, even after cancellation.
		// Successive rounds must not race to update the handler's query cache.
		r.active[message.QueryID] = job
		go func() {
			var payload Payload
			if ctx.Err() == nil {
				r.logger.Printf("request qid=%s: %s", message.QueryID, message.Text)
				payload = r.handler.Request(ctx, message.QueryID, message.Text)
			}
			select {
			case r.requests <- requestResult{job: job, payload: payload}:
			case <-r.ctx.Done():
			}
		}()
	}
}

func (r *daemonRun) complete(result requestResult) {
	job, payload := result.job, result.payload
	query := job.query
	id := query.message.QueryID
	delete(r.active, id)
	job.cancel()
	if r.queries[id] != query || query.pending || (job.push && !query.live) {
		return
	}
	if payload.Results == nil {
		payload.Results = []Result{}
	}
	query.results = payload
	if job.push {
		r.emit(response{Type: "live_update", QueryID: id, Data: payload})
	} else {
		query.hasFeed = query.live
		r.emit(response{Type: "response", QueryID: id, Live: query.live, Data: payload})
	}
	r.logger.Printf("response queued qid=%s", id)
}

func (r *daemonRun) admitLive(query *queryState) {
	watcher, ok := r.handler.(changeWatcher)
	if !ok {
		return
	}
	count := 0
	for _, candidate := range r.queries {
		if candidate.live {
			count++
		}
	}
	if count >= maxLiveQueries {
		return
	}
	if r.watch == nil {
		r.watch, r.stopWatch = watcher.WatchChanges()
		if r.watch == nil {
			r.closeWatch()
			return
		}
	}
	query.live = true
}

func (r *daemonRun) closeWatch() {
	if r.stopWatch != nil {
		r.stopWatch()
	}
	r.watch, r.stopWatch = nil, nil
}

func (r *daemonRun) invalidate(open bool) {
	if !open {
		r.closeWatch()
	}
	for id, query := range r.queries {
		if !query.live {
			continue
		}
		query.dirty = open
		if !open {
			query.live = false
			if job := r.active[id]; job != nil && job.push {
				job.cancel()
			}
			if query.hasFeed {
				query.hasFeed = false
				r.emit(response{Type: "live_update", QueryID: id, Final: true, Data: query.results})
			}
		}
	}
}

func (r *daemonRun) selectResult(message Message) {
	reply := selectResponse{Type: "select_response", ActionID: message.ActionID}
	action, offered := "", false
	if query := r.queries[message.QueryID]; query != nil && (message.Plugin == "" || message.Plugin == r.name) {
		action, offered = selectableAction(query.results, message)
	}
	playback := action == "play" || action == "resume"
	switch {
	case !offered:
		reply.Message = "Selection is stale or unavailable; search again"
	case playback && r.playbackInFlight:
		reply.Message = "Another playback is starting; try again"
	case r.actionCount >= maxConcurrentActions:
		reply.Message = "Too many anime actions in progress; try again"
	default:
		message.Action = action
		if playback {
			r.playbackInFlight = true
		}
		r.actionCount++
		r.queryActions[message.QueryID]++
		go r.runAction(message, reply)
		return
	}
	r.emit(reply)
}

func selectableAction(payload Payload, message Message) (string, bool) {
	for _, result := range payload.Results {
		if result.ID != message.ResultID || message.ResultID == "" {
			continue
		}
		if len(result.Actions) == 0 && message.Action == "" {
			return "", true
		}
		for index, action := range result.Actions {
			if (message.Action == action.Name || message.Action == "" && index == 0) &&
				(action.Type == "" || action.Type == "keep_open") {
				return action.Name, true
			}
		}
	}
	return "", false
}

func (r *daemonRun) runAction(message Message, reply selectResponse) {
	if r.ctx.Err() != nil {
		return
	}
	var mu sync.Mutex
	finished := false
	last := "Preparing playback…"
	report := func(text string) {
		mu.Lock()
		defer mu.Unlock()
		if finished || message.ActionID == "" {
			return
		}
		if text != "" {
			last = text
		}
		select {
		case r.actions <- actionEvent{progress: &actionProgress{Type: "action_progress", ActionID: message.ActionID, Message: last}}:
		default: // Progress is optional; leave room for the final.
		}
	}
	ctx, stopProgress := context.WithCancel(r.ctx)
	defer stopProgress()
	playback := message.Action == "play" || message.Action == "resume"
	if message.ActionID != "" && playback {
		go func() {
			ticker := time.NewTicker(playbackProgressEvery)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					report("")
				}
			}
		}()
	}
	success, text := r.handler.Select(streamlog.WithActionProgress(ctx, report), message)
	mu.Lock()
	finished = true
	mu.Unlock()

	reply.Success, reply.Message = success, text
	switch message.Action {
	case "watching", "planning", "completed":
		if success {
			reply.Next = &actionNext{Type: "refresh"}
		}
	}
	select {
	case r.actions <- actionEvent{final: reply, queryID: message.QueryID, playback: playback}:
	case <-r.ctx.Done():
	}
}
