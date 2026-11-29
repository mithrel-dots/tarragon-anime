package mpv

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type Stream struct {
	URL      string
	Headers  map[string]string
	Subtitle string
}

type EventType int

const (
	EventFileLoaded EventType = iota
	EventEndFile
	EventShutdown
	EventNext
	EventPrevious
	EventPosition
	EventDuration
	EventSkip
	EventStartFile
)

type Event struct {
	Type        EventType
	EntryID     int64
	InsertID    int64
	InsertCount int
	Reason      string
	Error       string
	Value       float64
}

type Player struct {
	args      []string
	configDir string
	logger    *log.Logger
	timeout   time.Duration
}

type SessionController interface {
	Events() <-chan Event
	InitialEntryID() int64
	Load(context.Context, Stream, string, float64) (int64, error)
	ShowText(context.Context, string) error
	Close()
}

func New(args []string, logger *log.Logger) *Player {
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	return &Player{
		args: append([]string(nil), args...), configDir: standardConfigDir(),
		logger: logger, timeout: 12 * time.Second,
	}
}

func (p *Player) Play(ctx context.Context, stream Stream, title string, start float64) (SessionController, error) {
	socket, err := socketPath()
	if err != nil {
		return nil, fmt.Errorf("create mpv IPC path: %w", err)
	}
	args := append([]string(nil), p.args...)
	args = append(args,
		"--config=yes",
		"--config-dir="+p.configDir,
		"--no-terminal",
		"--idle=yes",
		// Forcing the window before the first video crashes gpu-next under
		// Wayland colour management ("CM Surface already exists"), so it is
		// enabled after the first file loads; see keepWindow.
		"--force-window=no",
		"--input-ipc-server="+socket,
	)

	cmd := exec.Command("mpv", args...)
	cmd.Stdout = io.Discard
	cmd.Stderr = p.logger.Writer()
	startupCtx, cancelStartup := context.WithTimeout(ctx, p.timeout)
	defer cancelStartup()
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start mpv: %w", err)
	}
	p.logger.Printf("mpv launched pid=%d config_dir=%q title=%q", cmd.Process.Pid, p.configDir, title)
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	conn, err := connectIPC(startupCtx, socket, exited)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = os.Remove(socket)
		return nil, fmt.Errorf("connect mpv IPC: %w", err)
	}
	session := newSession(conn, cmd, socket, p.logger)
	session.windowPending = true
	go session.dispatchEvents()
	go session.readIPC()
	go session.wait(exited)
	started := false
	defer func() {
		if !started {
			session.kill()
			session.Close()
		}
	}()

	if _, err := session.command(startupCtx, "get_property", "mpv-version"); err != nil {
		return nil, fmt.Errorf("initialize mpv IPC: %w", err)
	}
	commands := [][]any{
		{"observe_property", 1, "time-pos"},
		{"observe_property", 2, "duration"},
		{"define-section", "tarragon-anime", "Shift+N script-message tarragon-next\nShift+P script-message tarragon-previous\nShift+S script-message tarragon-skip", "force"},
		{"enable-section", "tarragon-anime"},
	}
	for _, command := range commands {
		if _, err := session.command(startupCtx, command...); err != nil {
			return nil, fmt.Errorf("configure mpv IPC: %w", err)
		}
	}
	session.initialEntryID, err = session.Load(startupCtx, stream, title, start)
	if err != nil {
		return nil, fmt.Errorf("load initial file: %w", err)
	}
	started = true
	return session, nil
}

func connectIPC(ctx context.Context, socket string, exited <-chan error) (net.Conn, error) {
	dialer := net.Dialer{Timeout: 100 * time.Millisecond}
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		conn, err := dialer.DialContext(ctx, "unix", socket)
		if err == nil {
			return conn, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for socket %s: %w", socket, ctx.Err())
		case err := <-exited:
			if err == nil {
				return nil, fmt.Errorf("mpv exited before opening its IPC socket")
			}
			return nil, err
		case <-ticker.C:
		}
	}
}

type Session struct {
	conn       net.Conn
	cmd        *exec.Cmd
	socket     string
	logger     *log.Logger
	events     chan Event
	done       chan struct{}
	exited     chan struct{}
	readerDone chan struct{}
	eventDone  chan struct{}

	initialEntryID int64
	// These describe the file currently being read from the IPC stream.
	readingEntryID int64
	fileLoaded     bool
	windowPending  bool

	writeMu chan struct{}
	mu      sync.Mutex
	nextID  int
	pending map[int]chan ipcResponse

	eventMu     sync.Mutex
	eventQueue  []Event
	eventNotify chan struct{}
	eventStop   chan struct{}
	eventClosed bool
	overflowed  bool

	finishOnce    sync.Once
	closeOnce     sync.Once
	eventStopOnce sync.Once
	closeTimeout  time.Duration
}

// eventQueueLimit bounds events waiting behind a blocked consumer. Telemetry
// is dropped first; exhausting the limit with reliable events ends the session.
const eventQueueLimit = 64

type ipcResponse struct {
	data json.RawMessage
	err  error
}

type ipcMessage struct {
	Event       string          `json:"event"`
	Error       string          `json:"error"`
	FileError   string          `json:"file_error"`
	RequestID   int             `json:"request_id"`
	Data        json.RawMessage `json:"data"`
	Name        string          `json:"name"`
	Reason      string          `json:"reason"`
	Args        []string        `json:"args"`
	EntryID     int64           `json:"playlist_entry_id"`
	InsertID    int64           `json:"playlist_insert_id"`
	InsertCount int             `json:"playlist_insert_num_entries"`
}

func newSession(conn net.Conn, cmd *exec.Cmd, socket string, logger *log.Logger) *Session {
	return &Session{
		conn: conn, cmd: cmd, socket: socket, logger: logger,
		events: make(chan Event), done: make(chan struct{}), exited: make(chan struct{}),
		readerDone: make(chan struct{}), eventDone: make(chan struct{}),
		writeMu: make(chan struct{}, 1), pending: make(map[int]chan ipcResponse),
		eventNotify: make(chan struct{}, 1), eventStop: make(chan struct{}), closeTimeout: time.Second,
	}
}

func (s *Session) Events() <-chan Event {
	return s.events
}

func (s *Session) InitialEntryID() int64 {
	return s.initialEntryID
}

func (s *Session) Load(ctx context.Context, stream Stream, title string, start float64) (int64, error) {
	options := map[string]string{"force-media-title": title, "start": fmt.Sprintf("%.3f", start)}
	if len(stream.Headers) == 0 {
		options["http-header-fields-clr"] = ""
	} else {
		options["http-header-fields"] = headerFields(stream.Headers)
	}
	if stream.Subtitle != "" {
		options["sub-file"] = stream.Subtitle
	}
	// Named arguments avoid the insertion-index slot added in mpv 0.38.
	data, err := s.request(ctx, map[string]any{
		"name": "loadfile", "url": stream.URL, "flags": "replace", "options": options,
	})
	if err != nil {
		return 0, err
	}
	var loaded struct {
		EntryID int64 `json:"playlist_entry_id"`
	}
	if json.Unmarshal(data, &loaded) == nil && loaded.EntryID > 0 {
		return loaded.EntryID, nil
	}
	// Older mpv releases do not return the ID from loadfile.
	data, err = s.command(ctx, "get_property", "playlist")
	if err != nil {
		return 0, err
	}
	var playlist []struct {
		ID       int64  `json:"id"`
		Filename string `json:"filename"`
	}
	if json.Unmarshal(data, &playlist) == nil && len(playlist) == 1 &&
		playlist[0].Filename == stream.URL && playlist[0].ID > 0 {
		return playlist[0].ID, nil
	}
	return 0, fmt.Errorf("mpv did not identify the replaced playlist entry")
}

func (s *Session) ShowText(ctx context.Context, message string) error {
	_, err := s.command(ctx, "show-text", message, 3000)
	return err
}

func (s *Session) Seek(ctx context.Context, position float64) error {
	_, err := s.command(ctx, "seek", position, "absolute+exact")
	return err
}

func (s *Session) Close() {
	s.closeOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), s.closeTimeout)
		defer cancel()

		_, _ = s.command(ctx, "quit")
		select {
		case <-s.exited:
		case <-ctx.Done():
			s.kill()
			// Process.Kill unblocks Wait, which must complete to release OS resources.
			<-s.exited
		}
		<-s.readerDone
		// The caller is tearing the session down and may itself be the event
		// consumer, so release the dispatcher rather than waiting for a read
		// that will never come.
		s.stopEvents()
		<-s.eventDone
	})
}

func (s *Session) command(ctx context.Context, args ...any) (json.RawMessage, error) {
	return s.request(ctx, args)
}

func (s *Session) request(ctx context.Context, command any) (json.RawMessage, error) {
	s.mu.Lock()
	s.nextID++
	id := s.nextID
	response := make(chan ipcResponse, 1)
	s.pending[id] = response
	s.mu.Unlock()

	message := map[string]any{"command": command, "request_id": id}
	select {
	case s.writeMu <- struct{}{}:
	case <-s.done:
		s.removePending(id)
		return nil, fmt.Errorf("mpv IPC closed")
	case <-ctx.Done():
		s.removePending(id)
		return nil, ctx.Err()
	}
	err := s.write(ctx, message)
	<-s.writeMu
	if err != nil {
		s.removePending(id)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
			return nil, context.DeadlineExceeded
		}
		return nil, err
	}
	select {
	case result := <-response:
		return result.data, result.err
	case <-s.done:
		s.removePending(id)
		return nil, fmt.Errorf("mpv IPC closed")
	case <-ctx.Done():
		s.removePending(id)
		return nil, ctx.Err()
	}
}

func (s *Session) write(ctx context.Context, message any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok {
		if err := s.conn.SetWriteDeadline(deadline); err != nil {
			return err
		}
	}
	canceled := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = s.conn.SetWriteDeadline(time.Now())
		close(canceled)
	})
	err := json.NewEncoder(s.conn).Encode(message)
	if !stop() {
		<-canceled
	}
	_ = s.conn.SetWriteDeadline(time.Time{})
	return err
}

func (s *Session) readIPC() {
	defer close(s.readerDone)
	scanner := bufio.NewScanner(s.conn)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	for scanner.Scan() {
		var message ipcMessage
		if err := json.Unmarshal(scanner.Bytes(), &message); err != nil {
			continue
		}
		if message.RequestID != 0 {
			s.mu.Lock()
			response := s.pending[message.RequestID]
			delete(s.pending, message.RequestID)
			s.mu.Unlock()
			if response != nil {
				var err error
				if message.Error != "success" {
					err = fmt.Errorf("mpv command failed: %s", message.Error)
				}
				response <- ipcResponse{data: message.Data, err: err}
			}
		}
		s.handleEvent(message)
	}
	s.finish()
}

func (s *Session) handleEvent(message ipcMessage) {
	switch message.Event {
	case "start-file":
		s.readingEntryID, s.fileLoaded = message.EntryID, false
		s.emit(Event{Type: EventStartFile, EntryID: message.EntryID})
	case "file-loaded":
		s.logger.Printf("mpv event=file-loaded")
		s.fileLoaded = true
		if s.windowPending {
			s.windowPending = false
			go s.keepWindow()
		}
		s.emit(Event{Type: EventFileLoaded, EntryID: s.readingEntryID})
	case "end-file":
		if message.FileError == "" {
			message.FileError = message.Error
		}
		s.logger.Printf("mpv event=end-file reason=%s error=%q", message.Reason, message.FileError)
		s.emit(Event{
			Type: EventEndFile, EntryID: message.EntryID, Reason: message.Reason, Error: message.FileError,
			InsertID: message.InsertID, InsertCount: message.InsertCount,
		})
		if message.EntryID == s.readingEntryID {
			s.readingEntryID, s.fileLoaded = 0, false
		}
	case "shutdown":
		s.logger.Printf("mpv event=shutdown")
		s.emit(Event{Type: EventShutdown})
	case "client-message":
		if len(message.Args) == 0 {
			return
		}
		switch message.Args[0] {
		case "tarragon-next":
			s.emit(Event{Type: EventNext})
		case "tarragon-previous":
			s.emit(Event{Type: EventPrevious})
		case "tarragon-skip":
			s.emit(Event{Type: EventSkip, EntryID: s.readingEntryID})
		}
	case "property-change":
		// These notifications have no ID. Only accept values between
		// file-loaded and end-file for the entry announced by start-file.
		var value *float64
		if !s.fileLoaded || s.readingEntryID == 0 || json.Unmarshal(message.Data, &value) != nil || value == nil {
			return
		}
		switch message.Name {
		case "time-pos":
			s.emit(Event{Type: EventPosition, EntryID: s.readingEntryID, Value: *value})
		case "duration":
			s.emit(Event{Type: EventDuration, EntryID: s.readingEntryID, Value: *value})
		}
	}
}

// keepWindow keeps the window open while idle between episodes. At file-loaded
// the video chain exists, so mpv does not create a placeholder window first.
func (s *Session) keepWindow() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := s.command(ctx, "set_property", "force-window", "yes"); err != nil {
		s.logger.Printf("mpv keep window: %v", err)
	}
}

func (s *Session) emit(event Event) {
	s.eventMu.Lock()
	if s.eventClosed || s.overflowed {
		s.eventMu.Unlock()
		return
	}
	if isTelemetry(event) {
		// Keep only the latest property values between reliable events.
		for index := len(s.eventQueue) - 1; index >= 0 && isTelemetry(s.eventQueue[index]); index-- {
			if queued := s.eventQueue[index]; queued.Type == event.Type && queued.EntryID == event.EntryID {
				// The new sample belongs after the other surviving samples.
				copy(s.eventQueue[index:], s.eventQueue[index+1:])
				s.eventQueue = s.eventQueue[:len(s.eventQueue)-1]
				break
			}
		}
		if len(s.eventQueue) >= eventQueueLimit {
			s.eventMu.Unlock()
			return
		}
		s.eventQueue = append(s.eventQueue, event)
	} else {
		if len(s.eventQueue) >= eventQueueLimit && !s.dropTelemetryLocked() {
			s.overflowed = true
			s.eventMu.Unlock()
			s.logger.Printf("mpv reliable event queue overflow limit=%d; terminating session", eventQueueLimit)
			// The consumer has stopped reading, so the backlog can never be
			// delivered: end the session instead of growing without bound.
			s.kill()
			s.stopEvents()
			return
		}
		s.eventQueue = append(s.eventQueue, event)
	}
	s.eventMu.Unlock()
	s.notifyEvents()
}

func (s *Session) dispatchEvents() {
	defer close(s.eventDone)
	defer close(s.events)
	for {
		s.eventMu.Lock()
		if len(s.eventQueue) == 0 {
			// The queue is drained: once IPC has ended there is nothing left
			// to deliver, so the consumer can observe the closed channel.
			if s.eventClosed {
				s.eventMu.Unlock()
				return
			}
			s.eventMu.Unlock()
			select {
			case <-s.eventNotify:
			case <-s.eventStop:
				s.eventMu.Lock()
				dropped := s.discardEventsLocked(nil)
				s.eventMu.Unlock()
				s.logDiscardedEvents(dropped)
				return
			}
			continue
		}
		event := s.eventQueue[0]
		s.eventQueue = s.eventQueue[1:]
		s.eventMu.Unlock()

		select {
		case s.events <- event:
		case <-s.eventStop:
			s.eventMu.Lock()
			dropped := s.discardEventsLocked(&event)
			s.eventMu.Unlock()
			s.logDiscardedEvents(dropped)
			return
		}
	}
}

func (s *Session) dropTelemetryLocked() bool {
	for index := len(s.eventQueue) - 1; index >= 0; index-- {
		if isTelemetry(s.eventQueue[index]) {
			s.eventQueue = append(s.eventQueue[:index], s.eventQueue[index+1:]...)
			return true
		}
	}
	return false
}

func (s *Session) discardEventsLocked(inFlight *Event) int {
	dropped := 0
	if inFlight != nil && !isTelemetry(*inFlight) {
		dropped++
	}
	for _, event := range s.eventQueue {
		if !isTelemetry(event) {
			dropped++
		}
	}
	s.eventQueue = nil
	return dropped
}

func (s *Session) logDiscardedEvents(count int) {
	if count > 0 {
		s.logger.Printf("mpv event dispatcher stopped with %d undelivered reliable events", count)
	}
}

// stopEvents abandons events the consumer has not taken yet. Undelivered
// reliable events are reported, because dropping one is a loss of control or
// lifecycle information rather than of replaceable telemetry.
func (s *Session) stopEvents() {
	s.eventStopOnce.Do(func() { close(s.eventStop) })
}

func (s *Session) notifyEvents() {
	select {
	case s.eventNotify <- struct{}{}:
	default:
	}
}

func isTelemetry(event Event) bool {
	return event.Type == EventPosition || event.Type == EventDuration
}

func (s *Session) wait(exited <-chan error) {
	err := <-exited
	if err != nil {
		s.logger.Printf("mpv exited: %v", err)
	}
	_ = s.conn.Close()
	_ = os.Remove(s.socket)
	close(s.exited)
}

func (s *Session) finish() {
	s.finishOnce.Do(func() {
		close(s.done)
		s.mu.Lock()
		for id, response := range s.pending {
			response <- ipcResponse{err: fmt.Errorf("mpv IPC closed")}
			delete(s.pending, id)
		}
		s.mu.Unlock()
		s.eventMu.Lock()
		s.eventClosed = true
		s.eventMu.Unlock()
		// Wake the dispatcher so it can drain what is already queued. Only
		// Close abandons undelivered events, because the consumer usually
		// keeps reading until the event channel is closed.
		s.notifyEvents()
	})
}

func (s *Session) kill() {
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
	_ = s.conn.Close()
}

func (s *Session) removePending(id int) {
	s.mu.Lock()
	delete(s.pending, id)
	s.mu.Unlock()
}

func headerFields(headers map[string]string) string {
	keys := make([]string, 0, len(headers))
	for key := range headers {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	fields := make([]string, 0, len(keys))
	for i, key := range keys {
		field := strings.ReplaceAll(key+": "+headers[key], ",", `\,`)
		// mpv treats any backslash before a comma as an escape. HTTP allows trailing whitespace.
		if i < len(keys)-1 && strings.HasSuffix(field, `\`) {
			field += " "
		}
		fields = append(fields, field)
	}
	return strings.Join(fields, ",")
}

func socketPath() (string, error) {
	random := make([]byte, 8)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	return filepath.Join(os.TempDir(), "tarragon-anime-mpv-"+hex.EncodeToString(random)+".sock"), nil
}

func standardConfigDir() string {
	if configHome := os.Getenv("XDG_CONFIG_HOME"); configHome != "" {
		return filepath.Join(configHome, "mpv")
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".config", "mpv")
	}
	return ""
}
